package compile

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/internal/llm"
	"github.com/Hebi8/hebi8-spine/internal/store"
)

const (
	maxIterationNewNotes = 32
	maxIterationMarks    = 32
)

// runStage2 is called under compile.lock. No transaction is held across generation.
func runStage2(ctx context.Context, w *store.Writer, cfg *config.Config, gen llm.Generator, nowMs int64, nowFn func() int64, res *Result) (bool, error) {
	db := w.DB()
	var last int64
	err := db.QueryRowContext(ctx, `SELECT
  COALESCE((SELECT v FROM meta WHERE k='last_iteration_at'), '0'),
  COALESCE((SELECT v FROM meta WHERE k='stage2_fail_streak'), '0'),
  COALESCE((SELECT v FROM meta WHERE k='stage2_backoff_until'), '0')`).
		Scan(&last, &res.Stage2FailStreak, &res.Stage2BackoffUntil)
	if err != nil || res.Stage2BackoffUntil > nowMs {
		return false, err
	}

	cutoff := nowMs - int64(cfg.Quotas.ProposalRejectCooldownDays)*86400000
	res.Stage2Triggered, err = hasCollision(ctx, db, last, cutoff)
	if err != nil || !res.Stage2Triggered || res.DryRun {
		return false, err
	}

	in, err := loadIterationInput(ctx, db, cfg, last, nowMs, cutoff)
	if err != nil {
		return false, err
	}
	if !in.selfEditAllowed && !in.counterpartEditAllowed &&
		in.openThreads == 0 && in.remainingThreadSlots == 0 &&
		in.remainingProposalSlots == 0 && (!cfg.EnableMarks || in.markCount == 0) {
		res.Stage2Triggered = false
		appendCompileLog(w.Paths(), nowMs, "stage2_skipped_no_writable_exit", map[string]any{
			"open_threads":             in.openThreads,
			"remaining_thread_slots":   in.remainingThreadSlots,
			"remaining_proposal_slots": in.remainingProposalSlots,
			"mark_count":               in.markCount,
		})
		return false, nil
	}
	if gen == nil {
		return false, errors.New("stage 2 iterate_subject requires configured llm.Generator")
	}

	resp, err := gen.GenerateJSON(ctx, buildIterateSubjectRequest(cfg, in))
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if err == nil || resp.InputTokens > 0 || resp.OutputTokens > 0 {
		recordLLMUsage(w.Paths(), nowMs, "iterate_subject", cfg.LLM.Model, resp, res)
	}
	var out iterationOutput
	if err == nil {
		err = json.Unmarshal(resp.RawJSON, &out)
		if err == nil && (out.ThreadUpdates == nil || out.NewThreads == nil || out.CoreEdits == nil || out.MarkUpgrades == nil || out.Proposals == nil) {
			err = errors.New("iterate_subject response must contain all five arrays")
		}
	}
	if err != nil {
		return false, recordIterationFailure(ctx, w, max(nowMs, nowFn()), err, res)
	}
	model := resp.ModelID
	if model == "" {
		model = cfg.LLM.Model
	}
	if model == "" {
		model = "compiler"
	}
	return applyIteration(ctx, w, cfg, in, out, model, nowMs, res)
}

func hasCollision(ctx context.Context, db *sql.DB, last, cutoff int64) (bool, error) {
	var hit bool
	err := db.QueryRowContext(ctx, `SELECT
  (SELECT count(*) FROM event_notes WHERE sealed_at > ? AND retracted=0 AND redacted=0
     AND (status_tag='decided' OR kind='pitfall')) >= 4
  OR (SELECT count(*) FROM episodes WHERE updated_at > ? AND status='compiled' AND has_human_redirect=1) >= 2`, last, last).Scan(&hit)
	if err != nil || hit {
		return hit, err
	}
	rows, err := db.QueryContext(ctx, `SELECT m.last_hit_at,
  COALESCE((SELECT max(created_at) FROM proposals WHERE target_key=m.trigger_key),0),
  EXISTS(SELECT 1 FROM proposals WHERE target_key=m.trigger_key AND status='rejected' AND resolved_at>?)
FROM marks m WHERE m.last_hit_at>? AND m.is_self_friction=1 AND m.hit_count>=3`, cutoff, last)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var lastHit, lastProposal int64
		var cooling bool
		if err := rows.Scan(&lastHit, &lastProposal, &cooling); err != nil {
			return false, err
		}
		if lastHit > lastProposal && !cooling {
			return true, nil
		}
	}
	return false, rows.Err()
}

func loadIterationInput(ctx context.Context, db *sql.DB, cfg *config.Config, last, nowMs, cutoff int64) (iterationInput, error) {
	var in iterationInput
	persona := cfg.PersonaCore && cfg.Profile != config.ProfileCraft
	in.selfEditAllowed, in.counterpartEditAllowed = persona, persona
	in.coreFiles = make(map[string]string)
	rows, err := db.QueryContext(ctx, `SELECT name, content, updated_at FROM core_files WHERE name='root.md' OR ?`, persona)
	if err != nil {
		return in, err
	}
	for rows.Next() {
		var name, content string
		var updated int64
		if err := rows.Scan(&name, &content, &updated); err != nil {
			rows.Close()
			return in, err
		}
		in.coreFiles[name] = content
		switch name {
		case "self.md":
			in.selfEditAllowed = nowMs-updated >= int64(cfg.Quotas.SelfCooldownHours)*3600000
		case "counterpart.md":
			in.counterpartEditAllowed = nowMs-updated >= int64(cfg.Quotas.CounterpartCooldownHours)*3600000
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return in, err
	}

	// On a backfill, unselected new notes can still supply prior-day evidence.
	// Rank within each day so one busy day cannot crowd out other dates.
	today := time.UnixMilli(nowMs).In(cfg.Location()).Format("2006-01-02")
	err = db.QueryRowContext(ctx, `WITH selected AS (
  SELECT * FROM event_notes WHERE retracted=0 AND redacted=0 AND sealed_at>?
  ORDER BY (status_tag='decided' OR kind='pitfall') DESC,sealed_at DESC,id DESC LIMIT ?
), prior AS (
  SELECT id,day_local,domain,kind,status_tag,title,decision,
         row_number() OVER (PARTITION BY day_local ORDER BY occurred_at DESC,id) AS day_rank
  FROM event_notes WHERE retracted=0 AND redacted=0 AND day_local<?
    AND (status_tag='decided' OR kind='pitfall') AND id NOT IN (SELECT id FROM selected)
  ORDER BY day_rank,day_local DESC,id LIMIT 30
)
SELECT
  (SELECT json_group_array(json_object(
    'anchor','note://'||id,'day_local',day_local,'scope',scope,'domain',domain,
    'kind',kind,'status_tag',status_tag,'title',title,'decision',decision,'premise',premise,
    'tech_why',tech_why,'pain_summary',pain_summary,'authority_anchor',authority_anchor,
    'anchors',(SELECT json_group_array(value) FROM (SELECT value FROM json_each(anchors_json) LIMIT 2))))
   FROM (SELECT * FROM selected ORDER BY sealed_at,id)),
  (SELECT json_group_array(json_object(
    'anchor','note://'||id,'day_local',day_local,'domain',domain,'kind',kind,
    'status_tag',status_tag,'title',title,'decision',decision))
   FROM prior)`, last, maxIterationNewNotes, today).Scan(&in.newNotes, &in.priorNotes)
	if err != nil {
		return in, err
	}
	err = db.QueryRowContext(ctx, `SELECT
  (SELECT count(*) FROM threads WHERE status='open'),
  (SELECT json_group_array(json_object(
    'id',id,'domain',domain,'curiosity',curiosity,'expectation',expectation,'falsify_if',falsify_if,
    'heat',heat,'anchors',json(anchors_json)))
   FROM (SELECT * FROM threads WHERE status='open' ORDER BY heat DESC,id LIMIT 5))`).Scan(&in.openThreads, &in.threads)
	if err != nil {
		return in, err
	}
	in.remainingThreadSlots = max(0, cfg.Quotas.ThreadOpenMaxCount-in.openThreads)
	err = db.QueryRowContext(ctx, `SELECT json_group_array(json_object(
  'slot_key',slot_key,'domain',domain,'category',category,'scope_filter',scope_filter,
  'statement',statement,'premise',premise,'authority_anchor',authority_anchor))
FROM (SELECT * FROM slot_rules WHERE active=1 ORDER BY slot_key LIMIT 80)`).Scan(&in.rules)
	if err != nil {
		return in, err
	}
	err = db.QueryRowContext(ctx, `SELECT
  (SELECT count(*) FROM marks),
  (SELECT json_group_array(json_object(
    'trigger_key',trigger_key,'match_tokens',match_tokens,'lesson',lesson,'hit_count',hit_count,
    'half_life_days',half_life_days,'is_self_friction',is_self_friction,'last_hit_at',last_hit_at,
    'anchors',(SELECT json_group_array(value) FROM (SELECT value FROM json_each(anchors_json) LIMIT 2))))
   FROM (SELECT * FROM marks ORDER BY (is_self_friction=1 AND hit_count>=3) DESC,last_hit_at DESC,trigger_key
         LIMIT ?))`, maxIterationMarks).Scan(&in.markCount, &in.marks)
	if err != nil {
		return in, err
	}
	var pending int
	err = db.QueryRowContext(ctx, `SELECT count(*),json_group_array(json_object(
  'id',id,'domain',domain,'kind',kind,'reason',reason,'target_key',target_key,
  'summary',summary,'payload',json(payload_json),'anchors',json(anchors_json),'created_at',created_at))
FROM (SELECT * FROM proposals WHERE status='pending' ORDER BY created_at,id)`).Scan(&pending, &in.pending)
	if err != nil {
		return in, err
	}
	in.remainingProposalSlots = max(0, cfg.Quotas.ProposalPendingMaxCount-pending)
	err = db.QueryRowContext(ctx, `SELECT json_group_array(target_key)
FROM (SELECT DISTINCT target_key FROM proposals WHERE status='rejected' AND resolved_at>? ORDER BY target_key)`, cutoff).Scan(&in.rejected)
	return in, err
}

func recordIterationFailure(ctx context.Context, w *store.Writer, nowMs int64, cause error, res *Result) error {
	streak := res.Stage2FailStreak + 1
	delayMinutes := [...]int64{5, 15, 30, 60}
	until := nowMs + delayMinutes[min(streak-1, len(delayMinutes)-1)]*60000
	tx, err := w.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := store.SetMeta(ctx, tx, "stage2_fail_streak", strconv.Itoa(streak)); err != nil {
		return err
	}
	if err := store.SetMeta(ctx, tx, "stage2_backoff_until", strconv.FormatInt(until, 10)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	res.Stage2FailStreak = streak
	res.Stage2BackoffUntil = until
	detail, _ := guard.RedactSecrets(cause.Error())
	appendCompileLog(w.Paths(), nowMs, "stage2_error", map[string]any{"error": detail, "fail_streak": streak, "backoff_until": until})
	res.Warnings = append(res.Warnings, "stage2_error: "+truncateRunes(detail, 180))
	return nil
}

// Each item runs in its own savepoint inside the single revision transaction.
type iterationWriter struct {
	tx    *sql.Tx
	paths config.Paths
	cfg   *config.Config
	in    iterationInput
	model string
	nowMs int64
}

func applyIteration(ctx context.Context, w *store.Writer, cfg *config.Config, in iterationInput, out iterationOutput, model string, nowMs int64, res *Result) (bool, error) {
	tx, err := w.DB().BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	writer := iterationWriter{tx: tx, paths: w.Paths(), cfg: cfg, in: in, model: model, nowMs: nowMs}
	var updated, opened, edited, upgraded, proposed, stripped int
	groups := []struct {
		name  string
		items []json.RawMessage
		apply func(context.Context, json.RawMessage) error
		count *int
	}{
		{"thread_updates", out.ThreadUpdates, writer.updateThread, &updated},
		{"new_threads", out.NewThreads, writer.openThread, &opened},
		{"core_edits", out.CoreEdits, writer.editCore, &edited},
		{"mark_upgrades", out.MarkUpgrades, writer.upgradeMark, &upgraded},
		{"proposals", out.Proposals, writer.propose, &proposed},
	}
	for _, group := range groups {
		for i, item := range group.items {
			if _, err := tx.ExecContext(ctx, "SAVEPOINT stage2_item"); err != nil {
				return false, err
			}
			if itemErr := group.apply(ctx, item); itemErr != nil {
				// A storage failure must abort the transaction and preserve the watermark.
				var dbErr *sqlite.Error
				if errors.As(itemErr, &dbErr) && dbErr.Code()&0xff != sqlite3.SQLITE_CONSTRAINT {
					return false, itemErr
				}
				if _, err := tx.ExecContext(ctx, "ROLLBACK TO stage2_item"); err != nil {
					return false, err
				}
				stripped++
				reason, _ := guard.RedactSecrets(itemErr.Error())
				appendCompileLog(w.Paths(), nowMs, "stage2_item_stripped", map[string]any{"group": group.name, "index": i, "reason": truncateRunes(reason, 240)})
			} else {
				*group.count++
			}
			if _, err := tx.ExecContext(ctx, "RELEASE stage2_item"); err != nil {
				return false, err
			}
		}
	}
	if err := store.SetMeta(ctx, tx, "last_iteration_at", strconv.FormatInt(nowMs, 10)); err != nil {
		return false, err
	}
	if err := store.SetMeta(ctx, tx, "stage2_fail_streak", "0"); err != nil {
		return false, err
	}
	if err := store.SetMeta(ctx, tx, "stage2_backoff_until", "0"); err != nil {
		return false, err
	}
	changed := updated+opened+edited+upgraded+proposed > 0
	if changed {
		if _, err := store.BumpRev(ctx, tx); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	res.Stage2FailStreak, res.Stage2BackoffUntil = 0, 0
	res.Stage2ThreadsUpdated, res.Stage2ThreadsOpened = updated, opened
	res.Stage2CoreEdits, res.Stage2MarksUpgraded = edited, upgraded
	res.Stage2ProposalsCreated, res.Stage2ItemsStripped = proposed, stripped
	return changed, nil
}

// A note reference must point directly to a live note. For leaf references,
// require an exact JSON array member or authority anchor, never a substring.
func (w *iterationWriter) validateEvidence(ctx context.Context, anchors []string) error {
	if len(anchors) == 0 {
		return errors.New("missing evidence anchors")
	}
	for _, a := range anchors {
		if err := guard.ValidateAnchor(a, false); err != nil {
			return err
		}
		if err := guard.ValidateNoSecrets("anchor", a); err != nil {
			return err
		}
		var found bool
		var err error
		if id, ok := strings.CutPrefix(a, "note://"); ok {
			err = w.tx.QueryRowContext(ctx, `SELECT EXISTS(
  SELECT 1 FROM event_notes WHERE id=? AND redacted=0 AND retracted=0)`, id).Scan(&found)
		} else {
			err = w.tx.QueryRowContext(ctx, `WITH sources(anchors) AS (
  SELECT anchors_json FROM event_notes WHERE retracted=0 AND redacted=0
  UNION ALL SELECT anchors_json FROM marks
  UNION ALL SELECT anchors_json FROM threads
  UNION ALL SELECT anchors_json FROM proposals WHERE status='pending'
  UNION ALL SELECT anchors_json FROM trunk_nodes WHERE redacted=0 AND superseded_by IS NULL
)
SELECT EXISTS(SELECT 1 FROM sources,json_each(sources.anchors) WHERE value=?1)
  OR EXISTS(SELECT 1 FROM event_notes WHERE retracted=0 AND redacted=0 AND authority_anchor=?1)
  OR EXISTS(SELECT 1 FROM slot_rules WHERE active=1 AND authority_anchor=?1)
  OR EXISTS(SELECT 1 FROM open_works WHERE status='open' AND anchor=?1)`, a).Scan(&found)
		}
		if err != nil {
			return err
		}
		if !found {
			return errors.New("unknown or inactive evidence anchor")
		}
	}
	return nil
}

func (w *iterationWriter) updateThread(ctx context.Context, raw json.RawMessage) error {
	var item struct {
		ID, Status     string
		Heat           *float64
		ResolutionNote string `json:"resolution_note"`
		Anchors        []string
	}
	if err := json.Unmarshal(raw, &item); err != nil {
		return err
	}
	if item.Heat == nil {
		return errors.New("thread requires heat")
	}
	if err := w.validateEvidence(ctx, item.Anchors); err != nil {
		return err
	}
	return store.UpdateThread(ctx, w.tx, w.cfg, store.ThreadUpdateInput{
		ID: item.ID, Status: item.Status, Heat: *item.Heat, ResolutionNote: item.ResolutionNote, Anchors: item.Anchors, UpdatedAt: w.nowMs,
	})
}

func (w *iterationWriter) openThread(ctx context.Context, raw json.RawMessage) error {
	var item struct {
		Domain, Curiosity, Expectation string
		FalsifyIf                      string `json:"falsify_if"`
		Heat                           *float64
		Anchors                        []string
	}
	if err := json.Unmarshal(raw, &item); err != nil {
		return err
	}
	if item.Heat == nil {
		return errors.New("thread requires heat")
	}
	if err := w.validateEvidence(ctx, item.Anchors); err != nil {
		return err
	}
	for _, field := range []*string{&item.Curiosity, &item.Expectation, &item.FalsifyIf} {
		cleaned, n := guard.RedactSecrets(*field)
		if n > 0 {
			*field = cleaned
			appendCompileLog(w.paths, w.nowMs, "secret_redacted", map[string]any{
				"stage": "iterate_subject", "field": "new_threads", "count": n,
			})
		}
	}
	_, err := store.InsertThread(ctx, w.tx, w.cfg, store.ThreadInput{
		Domain: item.Domain, Curiosity: item.Curiosity, Expectation: item.Expectation, FalsifyIf: item.FalsifyIf,
		Heat: *item.Heat, Anchors: item.Anchors, OpenedAt: w.nowMs,
	})
	return err
}

func (w *iterationWriter) editCore(ctx context.Context, raw json.RawMessage) error {
	var item struct {
		Target   string   `json:"target_file"`
		Content  string   `json:"new_content"`
		Evidence []string `json:"evidence_anchors"`
	}
	if err := json.Unmarshal(raw, &item); err != nil {
		return err
	}
	var allowed *bool
	var maxLines int
	switch item.Target {
	case "self.md":
		allowed = &w.in.selfEditAllowed
		maxLines = w.cfg.Quotas.SelfMaxChangedLines
	case "counterpart.md":
		allowed = &w.in.counterpartEditAllowed
		maxLines = w.cfg.Quotas.CounterpartMaxChangedLines
	default:
		return errors.New("invalid core edit target")
	}
	if !*allowed {
		return errors.New("core edit disabled or in cooldown")
	}
	changed, added := guard.LineChanges(w.in.coreFiles[item.Target], item.Content)
	if changed == 0 || changed > maxLines {
		return fmt.Errorf("core edit changed %d lines, allowed 1..%d", changed, maxLines)
	}
	var notes []string
	for _, anchor := range item.Evidence {
		if strings.HasPrefix(anchor, "note://") {
			notes = append(notes, anchor)
		}
	}
	if len(guard.ExtractNoteAnchorDates(strings.Join(notes, " "))) < 2 {
		return errors.New("core evidence needs notes from at least two days")
	}
	for _, line := range added {
		if !strings.HasPrefix(line, "#") && len(guard.ExtractNoteAnchorDates(line)) < 2 {
			return errors.New("each changed core line needs notes from at least two days")
		}
		// Keep the audit evidence complete even if the model omitted a line's
		// citations from evidence_anchors. Redaction uses this union.
		for _, a := range guard.NoteCitations(line) {
			if !slices.Contains(item.Evidence, a) {
				item.Evidence = append(item.Evidence, a)
			}
		}
	}
	if err := w.validateEvidence(ctx, item.Evidence); err != nil {
		return err
	}
	_, err := store.UpsertCoreFile(ctx, w.tx, w.cfg, item.Target, item.Content, item.Evidence, w.model, w.nowMs)
	if err == nil {
		*allowed = false
	}
	return err
}

func (w *iterationWriter) upgradeMark(ctx context.Context, raw json.RawMessage) error {
	if !w.cfg.EnableMarks {
		return errors.New("marks disabled")
	}
	var item struct {
		TriggerKey     string `json:"trigger_key"`
		MatchTokens    string `json:"match_tokens"`
		Lesson         string
		HalfLifeDays   float64 `json:"half_life_days"`
		IsSelfFriction *bool   `json:"is_self_friction"`
		Anchors        []string
	}
	if err := json.Unmarshal(raw, &item); err != nil {
		return err
	}
	if item.IsSelfFriction == nil {
		return errors.New("mark upgrade requires is_self_friction")
	}
	if err := w.validateEvidence(ctx, item.Anchors); err != nil {
		return err
	}
	return store.UpgradeMark(ctx, w.tx, w.cfg, store.MarkInput{
		TriggerKey: item.TriggerKey, MatchTokens: item.MatchTokens, Lesson: item.Lesson, HalfLifeDays: item.HalfLifeDays,
		IsSelfFriction: *item.IsSelfFriction, Anchors: item.Anchors,
	})
}

func (w *iterationWriter) propose(ctx context.Context, raw json.RawMessage) error {
	if w.in.remainingProposalSlots <= 0 {
		return errors.New("no remaining proposal slots")
	}
	var item struct {
		Domain, Kind, Reason, Summary string
		TargetKey                     string `json:"target_key"`
		Anchors                       []string
		Payload                       struct {
			store.RulePayload
			RetireReason    string `json:"retire_reason"`
			TargetSurface   string `json:"target_surface"`
			SuggestedChange string `json:"suggested_change"`
		}
	}
	if err := json.Unmarshal(raw, &item); err != nil {
		return err
	}
	item.TargetKey = strings.TrimSpace(item.TargetKey)
	if item.TargetKey == "" || strings.TrimSpace(item.Summary) == "" {
		return errors.New("proposal requires target_key and summary")
	}
	if err := guard.ValidateNoSecrets("proposals.target_key", item.TargetKey); err != nil {
		return err
	}
	switch item.Reason {
	case "premise_falsified", "stable_pattern", "self_friction":
	default:
		return errors.New("invalid proposal reason")
	}
	if err := w.validateEvidence(ctx, item.Anchors); err != nil {
		return err
	}
	if err := store.ValidateProposalTarget(ctx, w.tx, item.Kind, item.TargetKey, item.Domain, w.nowMs); err != nil {
		return err
	}

	p := item.Payload
	var payload any
	switch item.Kind {
	case "rule_add", "rule_update":
		if strings.TrimSpace(p.Statement) == "" || strings.TrimSpace(p.ScopeFilter) == "" {
			return errors.New("rule proposal requires statement and scope_filter")
		}
		if err := store.ValidateSlotRuleContent(ctx, w.tx, w.cfg, store.SlotRuleInput{
			SlotKey: item.TargetKey, Domain: item.Domain, Category: p.Category, ScopeFilter: p.ScopeFilter, Statement: p.Statement, Premise: p.Premise,
		}); err != nil {
			return err
		}
		payload = p.RulePayload
	case "rule_retire":
		if strings.TrimSpace(p.RetireReason) == "" {
			return errors.New("rule_retire requires retire_reason")
		}
		payload = map[string]string{"retire_reason": p.RetireReason}
	case "manual_tune":
		switch p.TargetSurface {
		case "config", "envelope", "hook", "core":
		default:
			return errors.New("invalid manual_tune target_surface")
		}
		if strings.TrimSpace(p.SuggestedChange) == "" {
			return errors.New("manual_tune requires suggested_change")
		}
		payload = map[string]string{"target_surface": p.TargetSurface, "suggested_change": p.SuggestedChange}
	default:
		return errors.New("invalid proposal kind")
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = store.InsertProposal(ctx, w.tx, w.cfg, store.ProposalInput{
		Domain: item.Domain, Kind: item.Kind, Reason: item.Reason, TargetKey: item.TargetKey,
		Summary: item.Summary, PayloadJSON: string(encoded), Anchors: item.Anchors, CreatedAt: w.nowMs,
	})
	if err == nil {
		w.in.remainingProposalSlots--
	}
	return err
}
