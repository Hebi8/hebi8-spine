package spine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
)

var reOpIDToken = regexp.MustCompile(`^op_[0-9a-f]{16,64}$`)

// OpReceipt reports the reconciliation status of an explicitly queried op_id.
type OpReceipt struct {
	OpID        string `json:"op_id"`
	Kind        string `json:"kind"`
	Status      string `json:"status"`
	Reason      string `json:"reason,omitempty"`
	ProcessedAt int64  `json:"processed_at,omitempty"`
}

// RecallRequest specifies parameters for zero-FTS5 read-only recall (doc 03 §IV.1 / §IV.3).
type RecallRequest struct {
	AllowedDomains    []string `json:"-"` // optional caller ceiling, nil keeps manual CLI semantics
	Query             string   `json:"query,omitempty"`
	WorkspaceScope    string   `json:"workspace_scope,omitempty"` // Current workspace scope for scope_visibility isolation
	Scope             string   `json:"scope,omitempty"`           // Explicit scope filter (--scope / MCP scope param)
	Domain            string   `json:"domain,omitempty"`          // Explicit domain slug or "all"
	IncludeSuperseded bool     `json:"include_superseded,omitempty"`
	IncludeRetracted  bool     `json:"include_retracted,omitempty"`
	NowMs             int64    `json:"-"`
}

// RecallResult contains matched active rules, open works, trunk nodes, marks, event notes, and optional op receipts.
type RecallResult struct {
	Query            string      `json:"query,omitempty"`
	VisibleDomains   []string    `json:"visible_domains"`
	ExpandedTerms    [][]string  `json:"expanded_terms,omitempty"`
	Rules            []SlotRule  `json:"rules"`
	OpenWorks        []OpenWork  `json:"open_works"`
	Trunk            []TrunkNode `json:"trunk,omitempty"`
	Marks            []Mark      `json:"marks"`
	Notes            []EventNote `json:"notes"`
	Receipts         []OpReceipt `json:"receipts,omitempty"`
	RelaxedMinGroups int         `json:"relaxed_min_groups,omitempty"`
	SnapshotRev      int64       `json:"snapshot_rev"`
}

// Recall performs pure read-only, zero-FTS5 substring search across snapshot.db + outbox.jsonl
// following the 3-step linearizable read order, domain visibility isolation, lexicon expansion,
// and supersedes_id authority gating.
func (r *Reader) Recall(ctx context.Context, req RecallRequest) (RecallResult, error) {
	nowMs := req.NowMs
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}

	// Step 1: Read outbox.jsonl into memory FIRST.
	ops, err := r.readOutbox()
	if err != nil {
		return RecallResult{}, err
	}

	// Step 2: os.Stat(snapshot.db) (dev, ino) refresh.
	if err := r.refreshHandle(); err != nil {
		return RecallResult{}, err
	}

	visibleDomains := r.resolveRecallDomains(req)
	if req.AllowedDomains != nil {
		visibleDomains = slices.DeleteFunc(visibleDomains, func(d string) bool {
			return !slices.Contains(req.AllowedDomains, d) || req.Scope != "" && !r.cfg.IsDomainVisible(req.Scope, d)
		})
		// domainMatches treats an absent filter as unrestricted.
		if len(visibleDomains) == 0 {
			return RecallResult{}, fmt.Errorf("domain not visible to this caller")
		}
	}

	// Step 3: Query snapshot.db (lexicon + trunk + processed_ops + supersedes + parameterized LIKE/instr search).
	st := &State{
		CoreFiles:    make(map[string]CoreFile),
		ProcessedOps: make(map[string]outbox.ProcessedEntry),
	}
	queriedOpIDs := extractQueriedOpIDs(req.Query)

	// Keep the lexicon, supersession graph and text matches on one inode.
	restricted := r.cfg != nil && slices.ContainsFunc(r.cfg.Domains, func(d string) bool { return !domainMatches(d, visibleDomains) })
	r.mu.RLock()
	defer r.mu.RUnlock()
	db := r.db
	if db != nil {
		st.HasSnapshot = true
		err = r.querySnapshotForRecall(ctx, db, st, nowMs, restricted, queriedOpIDs)
	}
	if err != nil {
		return RecallResult{}, err
	}

	// Overlay un-reconciled outbox ops (so outbox items participate in lexicon expansion, supersedes, and visibility filtering).
	applyOutboxOverlay(st, ops, r.cfg)

	// Build lexicon expansion map strictly from active lexicon rules in visibleDomains.
	lexMap := buildLexiconMap(st.SlotRules, visibleDomains)
	termGroups := buildExpandedTermGroups(req.Query, lexMap)

	// Build supersedes authority gate set (ONLY non-retracted, non-redacted decided notes can supersede).
	superseded := SupersededNoteIDs(st.EventNotes)

	// Execute parameterized SQL instr(lower(...), lower(?)) filtering on DB notes when query is non-empty,
	// while still seamlessly merging un-reconciled outbox overlay notes.
	var matchedNotes []EventNote
	if len(termGroups) > 0 && db != nil {
		sqlMatchedIDs, err := queryMatchingNoteIDsSQL(ctx, db, termGroups, visibleDomains, req)
		if err != nil {
			return RecallResult{}, err
		}
		// Keep notes that matched SQL OR came from pending outbox overlay and match termGroups in Go.
		for _, n := range st.EventNotes {
			if n.Redacted {
				continue
			}
			if !req.IncludeRetracted && n.Retracted {
				continue
			}
			if !req.IncludeSuperseded && superseded[n.ID] {
				continue
			}
			if !domainMatches(n.Domain, visibleDomains) {
				continue
			}
			if req.Scope != "" && n.Scope != req.Scope {
				continue
			}
			if sqlMatchedIDs[n.ID] || matchTermGroups(noteHaystack(n), termGroups) {
				matchedNotes = append(matchedNotes, n)
			}
		}
	} else {
		for _, n := range st.EventNotes {
			if n.Redacted {
				continue
			}
			if !req.IncludeRetracted && n.Retracted {
				continue
			}
			if !req.IncludeSuperseded && superseded[n.ID] {
				continue
			}
			if !domainMatches(n.Domain, visibleDomains) {
				continue
			}
			if req.Scope != "" && n.Scope != req.Scope {
				continue
			}
			if len(termGroups) == 0 || matchTermGroups(noteHaystack(n), termGroups) {
				matchedNotes = append(matchedNotes, n)
			}
		}
	}

	var matchedTrunk []TrunkNode
	for _, tn := range st.TrunkNodes {
		if tn.Redacted || tn.SupersededBy != "" {
			continue
		}
		if !domainMatches(tn.Domain, visibleDomains) {
			continue
		}
		if len(termGroups) == 0 || matchTermGroups(trunkHaystack(tn), termGroups) {
			matchedTrunk = append(matchedTrunk, tn)
		}
	}

	// Graceful relaxation for 3+ term queries when strict AND yields zero notes and zero trunk hits.
	// Since strict N-group matches are empty, every candidate meeting >= N-1 hits exactly N-1 groups.
	var relaxedMinGroups int
	if len(termGroups) >= 3 && len(matchedNotes) == 0 && len(matchedTrunk) == 0 {
		minGroups := max(2, len(termGroups)-1)

		for _, n := range st.EventNotes {
			if n.Redacted {
				continue
			}
			if !req.IncludeRetracted && n.Retracted {
				continue
			}
			if !req.IncludeSuperseded && superseded[n.ID] {
				continue
			}
			if !domainMatches(n.Domain, visibleDomains) {
				continue
			}
			if req.Scope != "" && n.Scope != req.Scope {
				continue
			}
			if countMatchedTermGroups(noteHaystack(n), termGroups) >= minGroups {
				matchedNotes = append(matchedNotes, n)
			}
		}
		sort.SliceStable(matchedNotes, func(i, j int) bool {
			if matchedNotes[i].OccurredAt != matchedNotes[j].OccurredAt {
				return matchedNotes[i].OccurredAt > matchedNotes[j].OccurredAt
			}
			return matchedNotes[i].ID < matchedNotes[j].ID
		})
		if len(matchedNotes) > 12 {
			matchedNotes = matchedNotes[:12]
		}

		for _, tn := range st.TrunkNodes {
			if tn.Redacted || tn.SupersededBy != "" {
				continue
			}
			if !domainMatches(tn.Domain, visibleDomains) {
				continue
			}
			if countMatchedTermGroups(trunkHaystack(tn), termGroups) >= minGroups {
				matchedTrunk = append(matchedTrunk, tn)
			}
		}
		sort.SliceStable(matchedTrunk, func(i, j int) bool {
			if matchedTrunk[i].OccurredAt != matchedTrunk[j].OccurredAt {
				return matchedTrunk[i].OccurredAt > matchedTrunk[j].OccurredAt
			}
			return matchedTrunk[i].ID < matchedTrunk[j].ID
		})
		if len(matchedTrunk) > 8 {
			matchedTrunk = matchedTrunk[:8]
		}

		if len(matchedNotes) > 0 || len(matchedTrunk) > 0 {
			relaxedMinGroups = minGroups
		}
	}

	var matchedRules []SlotRule
	for _, sr := range st.SlotRules {
		if !sr.Active {
			continue
		}
		if !domainMatches(sr.Domain, visibleDomains) {
			continue
		}
		if req.Scope != "" && sr.ScopeFilter != "" && !config.MatchScopePattern(sr.ScopeFilter, req.Scope) {
			continue
		}
		if len(termGroups) == 0 || matchTermGroups(ruleHaystack(sr), termGroups) {
			matchedRules = append(matchedRules, sr)
		}
	}

	var matchedWorks []OpenWork
	for _, ow := range st.OpenWorks {
		if ow.Status != "open" {
			continue
		}
		if !domainMatches(ow.Domain, visibleDomains) {
			continue
		}
		if req.Scope != "" && ow.Scope != req.Scope {
			continue
		}
		if len(termGroups) == 0 || matchTermGroups(workHaystack(ow), termGroups) {
			matchedWorks = append(matchedWorks, ow)
		}
	}

	// Marks have no domain tags.
	if req.AllowedDomains != nil && len(req.AllowedDomains) < len(r.cfg.Domains) {
		st.Marks = nil
	}
	var matchedMarks []Mark
	for _, m := range st.Marks {
		if len(termGroups) == 0 || matchTermGroups(markHaystack(m), termGroups) {
			matchedMarks = append(matchedMarks, m)
		}
	}

	// Exact op_id receipt lookup (only for explicitly named op_id tokens; never enumerate processed_ops).
	// For restricted callers, hide queued ops from hidden domains and strip raw terminal reason
	// when the op's domain cannot be proven to lie inside visibleDomains.
	var receipts []OpReceipt
	for _, opID := range queriedOpIDs {
		var localOp *outbox.Op
		for i := range ops {
			if ops[i].OpID == opID {
				localOp = &ops[i]
				break
			}
		}
		if e, ok := st.ProcessedOps[opID]; ok {
			if restricted {
				if localOp != nil {
					if !outboxOpVisible(ctx, db, *localOp, st, visibleDomains) {
						continue
					}
					receipts = append(receipts, OpReceipt{
						OpID:        e.OpID,
						Kind:        e.Kind,
						Status:      e.Status,
						Reason:      e.Reason,
						ProcessedAt: e.ProcessedAt,
					})
					continue
				}
				// Terminal row after prune carries no domain column: return safe status only, never raw reason.
				receipts = append(receipts, OpReceipt{
					OpID:        e.OpID,
					Kind:        e.Kind,
					Status:      e.Status,
					ProcessedAt: e.ProcessedAt,
				})
				continue
			}
			receipts = append(receipts, OpReceipt{
				OpID:        e.OpID,
				Kind:        e.Kind,
				Status:      e.Status,
				Reason:      e.Reason,
				ProcessedAt: e.ProcessedAt,
			})
			continue
		}
		if localOp != nil && (!restricted || outboxOpVisible(ctx, db, *localOp, st, visibleDomains)) {
			receipts = append(receipts, OpReceipt{
				OpID:   localOp.OpID,
				Kind:   localOp.Kind,
				Status: "queued",
			})
		}
	}

	return RecallResult{
		Query:            req.Query,
		VisibleDomains:   visibleDomains,
		ExpandedTerms:    termGroups,
		Rules:            nonNilSlice(matchedRules),
		OpenWorks:        nonNilSlice(matchedWorks),
		Trunk:            matchedTrunk,
		Marks:            nonNilSlice(matchedMarks),
		Notes:            nonNilSlice(matchedNotes),
		Receipts:         receipts,
		RelaxedMinGroups: relaxedMinGroups,
		SnapshotRev:      st.Rev,
	}, nil
}

func (r *Reader) resolveRecallDomains(req RecallRequest) []string {
	if req.Domain == "all" {
		if r.cfg != nil {
			return append([]string(nil), r.cfg.Domains...)
		}
		return nil
	}
	if req.Domain != "" {
		return []string{req.Domain}
	}
	if r.cfg != nil {
		// Always anchor domain visibility on the caller's WorkspaceScope so passing an explicit
		// cross-scope filter (e.g. scope="workspace:notes") from inside a restricted repo:* session
		// cannot bypass scope_visibility to read hidden domains.
		if req.WorkspaceScope != "" {
			return r.cfg.VisibleDomains(req.WorkspaceScope)
		}
		return r.cfg.VisibleDomains(req.Scope)
	}
	return nil
}

// querySnapshotForRecall queries only the subset of the 10 snapshot contract tables needed for recall.
func (r *Reader) querySnapshotForRecall(ctx context.Context, db *sql.DB, st *State, nowMs int64, restricted bool, queriedOpIDs []string) error {
	// meta rev
	var revStr string
	if err := db.QueryRowContext(ctx, `SELECT COALESCE((SELECT v FROM meta WHERE k = 'rev'), '0')`).Scan(&revStr); err == nil {
		_, _ = fmt.Sscanf(revStr, "%d", &st.Rev)
	}
	// slot_rules
	if rows, err := db.QueryContext(ctx, `
SELECT slot_key, domain, category, scope_filter, statement, premise,
       COALESCE(previous_statement, ''), authority_anchor, decided_at, active,
       COALESCE((SELECT v FROM meta WHERE k='slot_history:' || slot_rules.slot_key), '')
FROM slot_rules ORDER BY slot_key ASC`); err == nil {
		for rows.Next() {
			var sr SlotRule
			var act int
			var proof string
			if err := rows.Scan(&sr.SlotKey, &sr.Domain, &sr.Category, &sr.ScopeFilter, &sr.Statement,
				&sr.Premise, &sr.PreviousStatement, &sr.AuthorityAnchor, &sr.DecidedAt, &act, &proof); err != nil {
				rows.Close()
				return err
			}
			// Hide unproven history before both matching and projection.
			if restricted && sr.PreviousStatement != "" && proof != guard.RuleHistoryDigest(sr.Domain, sr.PreviousStatement) {
				sr.PreviousStatement = ""
			}
			sr.Active = act == 1
			st.SlotRules = append(st.SlotRules, sr)
		}
		rows.Close()
	} else {
		return err
	}
	// open_works
	if rows, err := db.QueryContext(ctx, `
SELECT work_key, scope, domain, node_id, actor, summary, next_step, anchor, updated_at, status
FROM open_works ORDER BY updated_at DESC, work_key ASC`); err == nil {
		for rows.Next() {
			var ow OpenWork
			if err := rows.Scan(&ow.WorkKey, &ow.Scope, &ow.Domain, &ow.NodeID, &ow.Actor,
				&ow.Summary, &ow.NextStep, &ow.Anchor, &ow.UpdatedAt, &ow.Status); err != nil {
				rows.Close()
				return err
			}
			st.OpenWorks = append(st.OpenWorks, ow)
		}
		rows.Close()
	} else {
		return err
	}
	// trunk_nodes (active and folded early trunk nodes remain searchable; exclude redacted and superseded)
	if rows, err := db.QueryContext(ctx, `
SELECT id, level, kind, domain, day_local, occurred_at, covers_from, covers_to,
       summary_text, anchors_json, covered_ids_json, pinned,
       COALESCE(folded_into, ''), COALESCE(superseded_by, ''), redacted, author_model, created_at
FROM trunk_nodes
WHERE redacted = 0 AND COALESCE(superseded_by, '') = ''
ORDER BY occurred_at DESC, id ASC`); err == nil {
		for rows.Next() {
			var tn TrunkNode
			var anchorsStr, coveredStr string
			var pinnedInt, redactedInt int
			if err := rows.Scan(
				&tn.ID, &tn.Level, &tn.Kind, &tn.Domain, &tn.DayLocal, &tn.OccurredAt,
				&tn.CoversFrom, &tn.CoversTo, &tn.SummaryText, &anchorsStr, &coveredStr,
				&pinnedInt, &tn.FoldedInto, &tn.SupersededBy, &redactedInt, &tn.AuthorModel, &tn.CreatedAt,
			); err != nil {
				rows.Close()
				return err
			}
			tn.Pinned = pinnedInt == 1
			tn.Redacted = redactedInt == 1
			tn.Anchors = parseStringArrayJSON(anchorsStr)
			tn.CoveredIDs = parseStringArrayJSON(coveredStr)
			st.TrunkNodes = append(st.TrunkNodes, tn)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	} else {
		return err
	}
	// event_notes
	if rows, err := db.QueryContext(ctx, `
SELECT id, occurred_at, day_local, sealed_at, scope, domain, kind, status_tag,
       actor_kind, node_id, author_model, title, decision, tech_why, human_quote,
       premise, pain_summary, friction_score, anchors_json,
       COALESCE(authority_anchor, ''), COALESCE(supersedes_id, ''),
       retracted, retracted_reason, redacted
FROM event_notes ORDER BY occurred_at DESC, id ASC`); err == nil {
		for rows.Next() {
			var n EventNote
			var anchorsStr string
			var retInt, redInt int
			if err := rows.Scan(
				&n.ID, &n.OccurredAt, &n.DayLocal, &n.SealedAt, &n.Scope, &n.Domain, &n.Kind, &n.StatusTag,
				&n.ActorKind, &n.NodeID, &n.AuthorModel, &n.Title, &n.Decision, &n.TechWhy, &n.HumanQuote,
				&n.Premise, &n.PainSummary, &n.FrictionScore, &anchorsStr,
				&n.AuthorityAnchor, &n.SupersedesID, &retInt, &n.RetractedReason, &redInt,
			); err != nil {
				rows.Close()
				return err
			}
			n.Retracted = retInt == 1
			n.Redacted = redInt == 1
			_ = json.Unmarshal([]byte(anchorsStr), &n.Anchors)
			st.EventNotes = append(st.EventNotes, n)
		}
		rows.Close()
	} else {
		return err
	}
	// marks
	if rows, err := db.QueryContext(ctx, `
SELECT trigger_key, match_tokens, valence, hit_count, half_life_days, lesson,
       is_self_friction, last_hit_at, anchors_json
FROM marks ORDER BY last_hit_at DESC, trigger_key ASC`); err == nil {
		for rows.Next() {
			var m Mark
			var selfInt int
			var anchorsStr string
			if err := rows.Scan(&m.TriggerKey, &m.MatchTokens, &m.Valence, &m.HitCount, &m.HalfLifeDays,
				&m.Lesson, &selfInt, &m.LastHitAt, &anchorsStr); err != nil {
				rows.Close()
				return err
			}
			m.IsSelfFriction = selfInt == 1
			_ = json.Unmarshal([]byte(anchorsStr), &m.Anchors)
			m.EffectiveW = ComputeEffectiveWeight(m.Valence, m.LastHitAt, m.HalfLifeDays, nowMs)
			st.Marks = append(st.Marks, m)
		}
		rows.Close()
	} else {
		return err
	}
	// A snapshot-only reader has no outbox to reconcile; only look up explicitly queried op_ids when unrestricted.
	if r.outboxPath == "" {
		if restricted || len(queriedOpIDs) == 0 {
			return nil
		}
		for _, opID := range queriedOpIDs {
			var e outbox.ProcessedEntry
			err := db.QueryRowContext(ctx, `SELECT op_id, kind, status, reason, processed_at FROM processed_ops WHERE op_id = ?`, opID).
				Scan(&e.OpID, &e.Kind, &e.Status, &e.Reason, &e.ProcessedAt)
			if err == nil {
				st.ProcessedOps[e.OpID] = e
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		return nil
	}
	// processed_ops
	if rows, err := db.QueryContext(ctx, `SELECT op_id, kind, status, reason, processed_at FROM processed_ops`); err == nil {
		for rows.Next() {
			var e outbox.ProcessedEntry
			if err := rows.Scan(&e.OpID, &e.Kind, &e.Status, &e.Reason, &e.ProcessedAt); err != nil {
				rows.Close()
				return err
			}
			st.ProcessedOps[e.OpID] = e
		}
		rows.Close()
	} else {
		return err
	}
	return nil
}

// queryMatchingNoteIDsSQL runs parameterized SQLite instr(lower(...), lower(?)) multi-term substring filtering.
func queryMatchingNoteIDsSQL(ctx context.Context, db *sql.DB, termGroups [][]string, visibleDomains []string, req RecallRequest) (map[string]bool, error) {
	var where []string
	var args []any

	where = append(where, "redacted = 0")
	if !req.IncludeRetracted {
		where = append(where, "retracted = 0")
	}
	if req.Scope != "" {
		where = append(where, "scope = ?")
		args = append(args, req.Scope)
	}
	if len(visibleDomains) > 0 {
		ph := make([]string, len(visibleDomains))
		for i, d := range visibleDomains {
			ph[i] = "?"
			args = append(args, d)
		}
		where = append(where, "domain IN ("+strings.Join(ph, ",")+")")
	}

	hayExpr := "lower(title || ' ' || decision || ' ' || tech_why || ' ' || human_quote || ' ' || premise || ' ' || pain_summary || ' ' || scope || ' ' || id || ' ' || day_local)"
	for _, group := range termGroups {
		var orParts []string
		for _, term := range group {
			orParts = append(orParts, fmt.Sprintf("instr(%s, lower(?)) > 0", hayExpr))
			args = append(args, term)
		}
		where = append(where, "("+strings.Join(orParts, " OR ")+")")
	}

	q := "SELECT id FROM event_notes WHERE " + strings.Join(where, " AND ")
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	matched := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		matched[id] = true
	}
	return matched, rows.Err()
}

func extractQueriedOpIDs(query string) []string {
	var out []string
	for _, tok := range strings.Fields(strings.TrimSpace(query)) {
		if reOpIDToken.MatchString(tok) && !slices.Contains(out, tok) {
			out = append(out, tok)
		}
	}
	return out
}

// outboxOpVisible reports whether op can be proven to belong within visibleDomains.
func outboxOpVisible(ctx context.Context, db *sql.DB, op outbox.Op, st *State, visibleDomains []string) bool {
	if op.Caller != nil && op.Caller.Domain != "" && !domainMatches(op.Caller.Domain, visibleDomains) {
		return false
	}
	checkDomainOrCaller := func(dom string) bool {
		if dom != "" {
			return domainMatches(dom, visibleDomains)
		}
		if op.Caller != nil && len(op.Caller.VisibleDomains) > 0 {
			for _, d := range op.Caller.VisibleDomains {
				if !domainMatches(d, visibleDomains) {
					return false
				}
			}
			return true
		}
		return false
	}
	switch op.Kind {
	case outbox.KindRule:
		var p outbox.RulePayload
		if json.Unmarshal(op.Payload, &p) != nil {
			return false
		}
		return checkDomainOrCaller(p.Domain)
	case outbox.KindNote:
		var p outbox.NotePayload
		if json.Unmarshal(op.Payload, &p) != nil {
			return false
		}
		return checkDomainOrCaller(p.Domain)
	case outbox.KindHandoff:
		var p outbox.HandoffPayload
		if json.Unmarshal(op.Payload, &p) != nil {
			return false
		}
		return checkDomainOrCaller(p.Domain)
	case outbox.KindSessionBind:
		var p outbox.SessionBindPayload
		if json.Unmarshal(op.Payload, &p) != nil {
			return false
		}
		return checkDomainOrCaller(p.Domain)
	case outbox.KindRetract:
		var p outbox.RetractPayload
		if json.Unmarshal(op.Payload, &p) != nil {
			return false
		}
		if strings.HasPrefix(p.TargetID, "slot:") {
			key := strings.TrimPrefix(p.TargetID, "slot:")
			for _, sr := range st.SlotRules {
				if sr.SlotKey == key {
					return domainMatches(sr.Domain, visibleDomains)
				}
			}
		} else {
			for _, n := range st.EventNotes {
				if n.ID == p.TargetID {
					return domainMatches(n.Domain, visibleDomains)
				}
			}
		}
		if op.Caller != nil && op.Caller.Domain != "" {
			return domainMatches(op.Caller.Domain, visibleDomains)
		}
		return false
	case outbox.KindProposal:
		var p outbox.ProposalPayload
		if json.Unmarshal(op.Payload, &p) != nil {
			return false
		}
		if db != nil && p.TargetID != "" {
			var dom string
			if err := db.QueryRowContext(ctx, `SELECT domain FROM proposals WHERE id = ?`, p.TargetID).Scan(&dom); err == nil {
				return domainMatches(dom, visibleDomains)
			}
		}
		if op.Caller != nil && op.Caller.Domain != "" {
			return domainMatches(op.Caller.Domain, visibleDomains)
		}
		return false
	case outbox.KindCoreEdit:
		return false
	default:
		return false
	}
}

func buildLexiconMap(rules []SlotRule, visibleDomains []string) map[string][]string {
	lex := make(map[string][]string)
	for _, r := range rules {
		if !r.Active || r.Category != "lexicon" || !domainMatches(r.Domain, visibleDomains) {
			continue
		}
		lhs, rhs, ok := strings.Cut(r.Statement, "=")
		if !ok {
			continue
		}
		var terms []string
		addTerm := func(raw string) {
			t := strings.TrimSpace(raw)
			if t == "" {
				return
			}
			if !slices.ContainsFunc(terms, func(existing string) bool { return strings.EqualFold(existing, t) }) {
				terms = append(terms, t)
			}
		}
		addTerm(lhs)
		for _, part := range strings.Split(rhs, "|") {
			addTerm(part)
		}
		if len(terms) < 2 {
			continue
		}
		for _, t := range terms {
			key := strings.ToLower(t)
			for _, other := range terms {
				if strings.EqualFold(other, t) {
					continue
				}
				if !slices.ContainsFunc(lex[key], func(existing string) bool { return strings.EqualFold(existing, other) }) {
					lex[key] = append(lex[key], other)
				}
			}
		}
	}
	return lex
}

func buildExpandedTermGroups(query string, lex map[string][]string) [][]string {
	tokens := strings.Fields(strings.TrimSpace(query))
	if len(tokens) == 0 {
		return nil
	}
	lexKeys := make([]string, 0, len(lex))
	for k := range lex {
		lexKeys = append(lexKeys, k)
	}
	sort.Strings(lexKeys)

	groups := make([][]string, 0, len(tokens))
	for _, tok := range tokens {
		group := []string{tok}
		appendUnique := func(e string) {
			if !slices.ContainsFunc(group, func(existing string) bool { return strings.EqualFold(existing, e) }) {
				group = append(group, e)
			}
		}
		lowerTok := strings.ToLower(tok)
		if exps, ok := lex[lowerTok]; ok {
			for _, e := range exps {
				appendUnique(e)
			}
		}
		// Also expand if a lexicon key appears inside a compound query token (e.g. CJK without spaces).
		for _, k := range lexKeys {
			if k != lowerTok && len([]rune(k)) >= 2 && strings.Contains(lowerTok, k) {
				for _, e := range lex[k] {
					appendUnique(e)
				}
			}
		}
		groups = append(groups, group)
	}
	return groups
}

func countMatchedTermGroups(haystack string, groups [][]string) int {
	lowerHay := strings.ToLower(haystack)
	hits := 0
	for _, group := range groups {
		for _, term := range group {
			if strings.Contains(lowerHay, strings.ToLower(term)) {
				hits++
				break
			}
		}
	}
	return hits
}

func matchTermGroups(haystack string, groups [][]string) bool {
	return countMatchedTermGroups(haystack, groups) == len(groups)
}

func noteHaystack(n EventNote) string {
	return strings.Join([]string{n.ID, n.DayLocal, n.Scope, n.Title, n.Decision, n.TechWhy, n.HumanQuote, n.Premise, n.PainSummary}, " ")
}

func trunkHaystack(t TrunkNode) string {
	return strings.Join([]string{t.ID, t.DayLocal, t.CoversFrom, t.CoversTo, t.SummaryText}, " ")
}

func ruleHaystack(r SlotRule) string {
	return strings.Join([]string{r.SlotKey, r.Category, r.ScopeFilter, r.Statement, r.Premise, r.PreviousStatement}, " ")
}

func workHaystack(w OpenWork) string {
	return strings.Join([]string{w.WorkKey, w.Scope, w.Actor, w.Summary, w.NextStep}, " ")
}

func markHaystack(m Mark) string {
	return strings.Join([]string{m.TriggerKey, m.MatchTokens, m.Lesson}, " ")
}

func nonNilSlice[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
