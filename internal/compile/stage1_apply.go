package compile

import (
	"context"
	"database/sql"
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/envelope"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/source"
	"github.com/Hebi8/hebi8-spine/internal/store"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

// applyExtractedEpisode enforces all Go single-writer constitutional guards on LLM output:
// - Candidate anchor pool membership
// - Deterministic domain clamping to visible domains
// - Zero-human worker noise ban (marksOnly)
// - Per-note human authority hard lock (<12 rune dual anchor + empty human_quote, NFKC quote tolerance)
// - Unverified worker commit downgrade to implemented_unverified / proposed_unconfirmed
// - Ban on background creation of new redline / intentional slot_rules
// - Secret redaction to [REDACTED_SECRET] across all text columns
func applyExtractedEpisode(
	ctx context.Context,
	tx *sql.Tx,
	paths config.Paths,
	cfg *config.Config,
	cand source.SessionCandidate,
	scope, sessionDomain, mode, authorModel string,
	priorCleaned, unitCleaned []envelope.CleanedMessage,
	gateRes GateResult,
	out extractOutput,
	nowMs int64,
) (notesInserted, rulesUpdated, marksUpserted int, err error) {
	if authorModel == "" {
		authorModel = cfg.LLM.Model
	}
	if authorModel == "" {
		authorModel = "compiler"
	}

	visibleDomains := cfg.VisibleDomains(scope)
	clampDomain := func(dom string) string {
		if cand.Web != nil && cand.Web.ExplicitDomain {
			return resolveVisibleDomain(cfg, scope, sessionDomain)
		}
		dom = strings.TrimSpace(dom)
		if dom != "" && cfg.HasDomain(dom) && slices.Contains(visibleDomains, dom) {
			return dom
		}
		return sessionDomain
	}

	// Build candidate anchor pool and prev-assistant lookup across priorContext + unitCleaned.
	candidateAnchors := make(map[string]envelope.CleanedMessage, len(priorCleaned)+len(unitCleaned))
	humanAnchors := make(map[string]envelope.CleanedMessage, len(unitCleaned))
	prevAssistantByAnchor := make(map[string]string, len(unitCleaned))

	lastAssistantAnchor := ""
	for _, cm := range priorCleaned {
		if cm.Raw.Anchor != "" {
			candidateAnchors[cm.Raw.Anchor] = cm
		}
		if cm.AuthorKind == envelope.AuthorAssistant && cm.Raw.Anchor != "" {
			lastAssistantAnchor = cm.Raw.Anchor
		}
	}
	var fallbackUnitAnchor string
	var lastUnitTime int64
	for _, cm := range unitCleaned {
		if cm.Raw.Anchor != "" {
			candidateAnchors[cm.Raw.Anchor] = cm
			if fallbackUnitAnchor == "" {
				fallbackUnitAnchor = cm.Raw.Anchor
			}
		}
		if cm.Raw.Time > lastUnitTime {
			lastUnitTime = cm.Raw.Time
		}
		if cm.AuthorKind == envelope.AuthorAssistant && cm.Raw.Anchor != "" {
			lastAssistantAnchor = cm.Raw.Anchor
		} else if cm.AuthorKind == envelope.AuthorHuman && cm.Raw.Anchor != "" && cm.CleanText != "" {
			humanAnchors[cm.Raw.Anchor] = cm
			if lastAssistantAnchor != "" {
				prevAssistantByAnchor[cm.Raw.Anchor] = lastAssistantAnchor
			}
		}
	}

	redactAndCount := func(field, s string) string {
		cleaned, n := guard.RedactSecrets(s)
		if n > 0 {
			appendCompileLog(paths, nowMs, "secret_redacted", map[string]any{
				"stage": "extract_episode", "field": field, "count": n, "session_key": cand.Ref.SessionKey,
			})
		}
		return cleaned
	}

	truncateAndAudit := func(field, s string, limit int) string {
		if limit <= 0 {
			return s
		}
		origRunes := utf8.RuneCountInString(s)
		if origRunes <= limit {
			return s
		}
		appendCompileLog(paths, nowMs, "extract_field_truncated", map[string]any{
			"field":       field,
			"orig_runes":  origRunes,
			"limit":       limit,
			"session_key": cand.Ref.SessionKey,
		})
		return truncateRunes(s, limit)
	}

	// 1. Notes (strictly forbidden when gateRes.MarksOnly == true / zero human turns!).
	if !gateRes.MarksOnly {
		for _, n := range out.Notes {
			title := truncateAndAudit("note.title", strings.TrimSpace(redactAndCount("note.title", n.Title)), cfg.Quotas.NoteTitleMaxRunes)
			decision := truncateAndAudit("note.decision", strings.TrimSpace(redactAndCount("note.decision", n.Decision)), cfg.Quotas.NoteDecisionMaxRunes)
			if title == "" || decision == "" {
				continue
			}
			techWhy := truncateAndAudit("note.tech_why", strings.TrimSpace(redactAndCount("note.tech_why", n.TechWhy)), cfg.Quotas.NoteTechWhyMaxRunes)
			premise := truncateAndAudit("note.premise", strings.TrimSpace(redactAndCount("note.premise", n.Premise)), cfg.Quotas.NotePremiseMaxRunes)
			painSummary := truncateAndAudit("note.pain_summary", strings.TrimSpace(redactAndCount("note.pain_summary", n.PainSummary)), cfg.Quotas.NotePainSummaryMaxRunes)
			humanQuote := strings.TrimSpace(redactAndCount("note.human_quote", n.HumanQuote))

			kind := strings.TrimSpace(n.Kind)
			switch kind {
			case "decision", "pitfall", "exploration", "milestone":
			default:
				kind = "decision"
			}
			statusTag := strings.TrimSpace(n.StatusTag)
			switch statusTag {
			case "decided", "implemented_unverified", "proposed_unconfirmed", "abandoned_dead_end", "paused_by_context":
			default:
				statusTag = "proposed_unconfirmed"
			}

			// Filter anchors strictly against candidate pool (plus valid git:// anchors).
			var anchors []string
			for _, a := range n.Anchors {
				a = strings.TrimSpace(a)
				if a == "" {
					continue
				}
				if _, ok := candidateAnchors[a]; ok {
					if !containsString(anchors, a) {
						anchors = append(anchors, a)
					}
					continue
				}
				if ak, aerr := guard.ClassifyAnchor(a); aerr == nil && ak == guard.AnchorGit {
					if !containsString(anchors, a) {
						anchors = append(anchors, a)
					}
				}
			}

			// Per-note Human Authority Hard Lock (doc 02 §II Step 4).
			authAnchor := strings.TrimSpace(n.AuthorityAnchor)
			hMsg, hasHumanAuth := humanAnchors[authAnchor]
			actorKind := "human"

			if hasHumanAuth {
				if !containsString(anchors, hMsg.Raw.Anchor) {
					anchors = append(anchors, hMsg.Raw.Anchor)
				}
				cleanLen := utf8.RuneCountInString(strings.TrimSpace(hMsg.CleanText))
				if cleanLen < 12 {
					// Ultra-short confirmation: force empty human_quote + dual anchor [prev_assistant, human].
					humanQuote = ""
					if prevAsst := prevAssistantByAnchor[hMsg.Raw.Anchor]; prevAsst != "" {
						// Place preceding assistant anchor before human anchor cleanly.
						dual := []string{prevAsst, hMsg.Raw.Anchor}
						for _, a := range anchors {
							if !containsString(dual, a) {
								dual = append(dual, a)
							}
						}
						anchors = dual
					}
				} else if humanQuote != "" {
					// Tolerant NFKC + whitespace/quote-stripped verification: mismatch clears quote & warns without downgrading decided.
					normText := guard.NormalizeQuote(hMsg.CleanText)
					normQuote := guard.NormalizeQuote(humanQuote)
					if normQuote == "" || !strings.Contains(normText, normQuote) {
						appendCompileLog(paths, nowMs, "human_quote_mismatch_cleared", map[string]any{
							"session_key": cand.Ref.SessionKey, "authority_anchor": authAnchor,
						})
						humanQuote = ""
					}
				}
			} else {
				// No valid human authority anchor: strip bogus authority_anchor & quote, downgrade decided!
				authAnchor = ""
				humanQuote = ""
				if mode == "worker" {
					actorKind = "worker"
				} else {
					actorKind = "main_agent"
				}
				if statusTag == "decided" {
					if gateRes.HasSubstantiveChange {
						statusTag = "implemented_unverified"
					} else {
						statusTag = "proposed_unconfirmed"
					}
				}
			}

			humanQuote = truncateAndAudit("note.human_quote", humanQuote, cfg.Quotas.NoteHumanQuoteMaxRunes)
			if len(anchors) == 0 && fallbackUnitAnchor != "" {
				anchors = []string{fallbackUnitAnchor}
			}
			if len(anchors) == 0 {
				continue
			}

			// Business timestamp from real transcript message (NEVER time.Now()).
			occ := n.OccurredAt
			if hasHumanAuth && hMsg.Raw.Time > 0 {
				occ = hMsg.Raw.Time
			} else if len(anchors) > 0 {
				if cm, ok := candidateAnchors[anchors[0]]; ok && cm.Raw.Time > 0 {
					occ = cm.Raw.Time
				}
			}
			if occ <= 0 {
				occ = lastUnitTime
			}
			if occ <= 0 {
				occ = cand.UpdatedAtMs
			}
			if occ <= 0 {
				occ = nowMs
			}

			// Validate supersedes_id existence before insert.
			supersedesID := strings.TrimSpace(n.SupersedesID)
			if supersedesID != "" {
				var exists int
				if qerr := tx.QueryRowContext(ctx, `SELECT 1 FROM event_notes WHERE id = ?`, supersedesID).Scan(&exists); qerr != nil {
					supersedesID = ""
				}
			}

			_, ierr := store.InsertEventNote(ctx, tx, cfg, store.EventNoteInput{
				OccurredAt:      occ,
				SealedAt:        nowMs,
				Scope:           scope,
				Domain:          clampDomain(n.Domain),
				Kind:            kind,
				StatusTag:       statusTag,
				ActorKind:       actorKind,
				NodeID:          cand.Ref.NodeID,
				AuthorModel:     authorModel,
				Title:           title,
				Decision:        decision,
				TechWhy:         techWhy,
				HumanQuote:      humanQuote,
				Premise:         premise,
				PainSummary:     painSummary,
				FrictionScore:   gateRes.FrictionScore,
				Anchors:         anchors,
				AuthorityAnchor: authAnchor,
				SupersedesID:    supersedesID,
			})
			if ierr != nil {
				return notesInserted, rulesUpdated, marksUpserted, ierr
			}
			notesInserted++
		}

		// 2. Rule updates (require valid human authority_anchor; FORBID creating new redline/intentional in background).
		for _, ru := range out.RuleUpdates {
			slotKey := strings.TrimSpace(ru.SlotKey)
			if slotKey == "" {
				continue
			}
			hMsg, hasHumanAuth := humanAnchors[strings.TrimSpace(ru.AuthorityAnchor)]
			if !hasHumanAuth {
				appendCompileLog(paths, nowMs, "rule_update_skipped_no_human_authority", map[string]any{
					"slot_key": slotKey, "session_key": cand.Ref.SessionKey,
				})
				continue
			}
			cat := strings.TrimSpace(ru.Category)
			var existingCat string
			var existingActive int
			qerr := tx.QueryRowContext(ctx, `SELECT category, active FROM slot_rules WHERE slot_key = ?`, slotKey).Scan(&existingCat, &existingActive)
			if qerr == nil && existingActive == 0 {
				appendCompileLog(paths, nowMs, "background_retired_rule_resurrection_forbidden", map[string]any{
					"slot_key": slotKey, "category": cat, "session_key": cand.Ref.SessionKey,
				})
				continue
			}
			if cat == "redline" || cat == "intentional" {
				if qerr != nil || existingActive != 1 || existingCat != cat {
					appendCompileLog(paths, nowMs, "background_new_redline_forbidden", map[string]any{
						"slot_key": slotKey, "category": cat, "session_key": cand.Ref.SessionKey,
					})
					continue
				}
			}

			stmt := truncateAndAudit("rule_updates.statement", strings.TrimSpace(redactAndCount("rule.statement", ru.Statement)), cfg.Quotas.SlotStatementMaxRunes)
			prem := truncateAndAudit("rule_updates.premise", strings.TrimSpace(redactAndCount("rule.premise", ru.Premise)), cfg.Quotas.SlotPremiseMaxRunes)
			if stmt == "" {
				continue
			}
			decidedAt := hMsg.Raw.Time
			if decidedAt <= 0 {
				decidedAt = ru.DecidedAt
			}
			if decidedAt <= 0 {
				decidedAt = lastUnitTime
			}
			if decidedAt <= 0 {
				decidedAt = nowMs
			}

			applied, uerr := store.UpsertSlotRule(ctx, tx, cfg, store.SlotRuleInput{
				SlotKey:         slotKey,
				Domain:          clampDomain(ru.Domain),
				Category:        cat,
				ScopeFilter:     strings.TrimSpace(ru.ScopeFilter),
				Statement:       stmt,
				Premise:         prem,
				AuthorityAnchor: hMsg.Raw.Anchor,
				DecidedAt:       decidedAt,
			})
			if uerr != nil {
				appendCompileLog(paths, nowMs, "rule_update_rejected", map[string]any{
					"slot_key": slotKey, "error": uerr.Error(),
				})
				continue
			}
			if applied {
				rulesUpdated++
			}
		}
	}

	// 3. Marks (allowed for both human-participated and high-friction zero-human worker units).
	if cfg.EnableMarks {
		for _, mk := range out.Marks {
			tkey := guard.NormalizeTriggerKey(mk.TriggerKey)
			lesson := truncateAndAudit("marks.lesson", strings.TrimSpace(redactAndCount("mark.lesson", mk.Lesson)), cfg.Quotas.MarkLessonMaxRunes)
			tokens := strings.TrimSpace(redactAndCount("mark.match_tokens", mk.MatchTokens))
			if tkey == "" || lesson == "" {
				continue
			}
			var anchors []string
			for _, a := range mk.Anchors {
				a = strings.TrimSpace(a)
				if _, ok := candidateAnchors[a]; ok && !containsString(anchors, a) {
					anchors = append(anchors, a)
				}
			}
			if len(anchors) == 0 && fallbackUnitAnchor != "" {
				anchors = []string{fallbackUnitAnchor}
			}
			if len(anchors) == 0 {
				continue
			}

			val := mk.Valence
			if val == 0 {
				val = -math.Min(1.0, 0.3+0.15*float64(gateRes.UniqueErrors)+0.2*float64(gateRes.ErrorStreaks))
			}
			if val < -1.0 {
				val = -1.0
			} else if val > 1.0 {
				val = 1.0
			}
			lastHit := lastUnitTime
			if lastHit <= 0 {
				lastHit = nowMs
			}

			if _, merr := store.UpsertMark(ctx, tx, cfg, store.MarkInput{
				TriggerKey:     tkey,
				MatchTokens:    tokens,
				Valence:        val,
				HitCount:       1,
				HalfLifeDays:   45.0,
				Lesson:         lesson,
				IsSelfFriction: mk.IsSelfFriction,
				LastHitAt:      lastHit,
				Anchors:        anchors,
			}); merr != nil {
				appendCompileLog(paths, nowMs, "mark_upsert_skipped", map[string]any{
					"trigger_key": tkey, "error": merr.Error(),
				})
				continue
			}
			marksUpserted++
		}
	}

	return notesInserted, rulesUpdated, marksUpserted, nil
}

func recordEpisodeFailure(
	ctx context.Context,
	w *store.Writer,
	paths config.Paths,
	sourceID string,
	ref source.SessionRef,
	firstSeq, lastSeq, firstMsgID, lastMsgID, lastMsgTime, contentRev int64,
	prefixHash, scope, domain, mode string,
	prev prevEpisodeState,
	hasPrev bool,
	occurredAt, nowMs int64,
	cleanup *rewriteCleanup,
	cause error,
	res *Result,
) (string, bool, error) {
	retryCount := 1
	if hasPrev && prev.FirstSeq == firstSeq && prev.Status == "retry_pending" {
		retryCount = prev.RetryCount + 1
	}
	status := "retry_pending"
	if retryCount >= maxEpisodeRetries {
		status = "quarantined"
	}

	tx, err := w.DB().BeginTx(ctx, nil)
	if err != nil {
		return status, false, err
	}
	defer tx.Rollback()

	if err := applyRewriteCleanup(ctx, tx, sourceID, ref, cleanup); err != nil {
		return status, false, err
	}

	if err := upsertEpisodeRow(ctx, tx, sourceID, ref.NodeID, ref.SessionKey,
		firstSeq, lastSeq, firstMsgID, lastMsgID, lastMsgTime, contentRev, prefixHash,
		scope, domain, mode, status, retryCount, 0, 0, occurredAt, nowMs); err != nil {
		return status, false, err
	}
	if cleanup != nil {
		if _, err := store.BumpRev(ctx, tx); err != nil {
			return status, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return status, false, err
	}

	sanitizedErr, _ := guard.RedactSecrets(cause.Error())
	eventName := "episode_retry_pending"
	if status == "quarantined" {
		eventName = "episode_quarantined"
		res.EpisodesQuarantine++
	} else {
		res.EpisodesRetry++
	}
	appendCompileLog(paths, nowMs, eventName, map[string]any{
		"source_id":   sourceID,
		"node_id":     ref.NodeID,
		"session_key": ref.SessionKey,
		"first_seq":   firstSeq,
		"retry_count": retryCount,
		"error":       sanitizedErr,
	})
	return status, cleanup != nil, nil
}

func episodeSpanAndTimes(msgs []source.RawMessage, candUpdatedAt int64, useCandMax bool, nowMs int64) (firstSeq, lastSeq, firstMsgID, lastMsgID, occurredAt, epLastMsgTime int64) {
	firstSeq, lastSeq = msgs[0].Seq, msgs[len(msgs)-1].Seq
	firstMsgID, lastMsgID = max(1, msgs[0].ID), max(1, msgs[len(msgs)-1].ID)
	if lastMsgID < firstMsgID {
		lastMsgID = firstMsgID
	}
	mx := maxMessageTime(msgs)
	occurredAt = mx
	if occurredAt <= 0 {
		occurredAt = candUpdatedAt
	}
	if occurredAt <= 0 {
		occurredAt = nowMs
	}
	epLastMsgTime = mx
	if useCandMax && candUpdatedAt > epLastMsgTime {
		epLastMsgTime = candUpdatedAt
	}
	if epLastMsgTime <= 0 {
		epLastMsgTime = occurredAt
	}
	return
}

func upsertSkippedRange(ctx context.Context, w *store.Writer, sourceID string, cand source.SessionCandidate, msgs []source.RawMessage, basePrefixHash string, contentRev int64, scope, domain, mode string, nowMs int64, cleanup *rewriteCleanup) (bool, error) {
	firstSeq, lastSeq, firstMsgID, lastMsgID, occurredAt, epLastMsgTime := episodeSpanAndTimes(msgs, cand.UpdatedAtMs, true, nowMs)
	return upsertSkippedEpisode(ctx, w, sourceID, cand.Ref, firstSeq, lastSeq, firstMsgID, lastMsgID, epLastMsgTime, contentRev, chainPrefixHash(basePrefixHash, msgs), scope, domain, mode, occurredAt, nowMs, cleanup)
}

func upsertSkippedEpisode(
	ctx context.Context,
	w *store.Writer,
	sourceID string,
	ref source.SessionRef,
	firstSeq, lastSeq, firstMsgID, lastMsgID, lastMsgTime, contentRev int64,
	prefixHash, scope, domain, mode string,
	occurredAt, nowMs int64,
	cleanup *rewriteCleanup,
) (bool, error) {
	tx, err := w.DB().BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	if err := applyRewriteCleanup(ctx, tx, sourceID, ref, cleanup); err != nil {
		return false, err
	}
	if err := upsertEpisodeRow(ctx, tx, sourceID, ref.NodeID, ref.SessionKey,
		firstSeq, lastSeq, firstMsgID, lastMsgID, lastMsgTime, contentRev, prefixHash,
		scope, domain, mode, "skipped_quiet", 0, 0, 0, occurredAt, nowMs); err != nil {
		return false, err
	}
	if cleanup != nil {
		if _, err := store.BumpRev(ctx, tx); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return cleanup != nil, nil
}

func advanceEpisodeMetadata(ctx context.Context, w *store.Writer, sourceID, nodeID, sessionKey string, firstSeq, newLastMsgTime, rev int64) error {
	_, err := w.DB().ExecContext(ctx, `
UPDATE episodes
SET last_msg_time = max(last_msg_time, ?), content_rev = ?
WHERE source_id = ? AND node_id = ? AND session_key = ? AND first_seq = ?;`,
		newLastMsgTime, rev, sourceID, nodeID, sessionKey, firstSeq)
	return err
}

func findSinceCutoff(msgs []source.RawMessage, sinceMs int64) (cutIdx int, hasAnyTimestamp bool) {
	cutIdx = -1
	for i, m := range msgs {
		if m.Time > 0 {
			hasAnyTimestamp = true
			if m.Time >= sinceMs {
				cutIdx = i
				break
			}
		}
	}
	return cutIdx, hasAnyTimestamp
}

func splitEpisodeChunks(raw []source.RawMessage, cleaned []envelope.CleanedMessage, maxMsgs, maxRunes int) []episodeChunk {
	if len(raw) == 0 {
		return nil
	}
	if maxMsgs <= 0 {
		maxMsgs = maxEpisodeChunkMessages
	}
	if maxRunes <= 0 {
		maxRunes = maxEpisodeChunkRunes
	}
	var chunks []episodeChunk
	start := 0
	curRunes, curBytes := 0, 0
	for i, msg := range cleaned {
		msgRunes := utf8.RuneCountInString(msg.CleanText)
		var rendered strings.Builder
		writeCleanedMsg(&rendered, msg)
		if i > start && (i-start >= maxMsgs || curRunes+msgRunes > maxRunes || curBytes+rendered.Len() > maxEpisodeChunkBytes) {
			chunks = append(chunks, episodeChunk{
				Raw:     raw[start:i],
				Cleaned: cleaned[start:i],
			})
			start = i
			curRunes, curBytes = 0, 0
		}
		curRunes += msgRunes
		curBytes += rendered.Len()
	}
	if start < len(raw) {
		chunks = append(chunks, episodeChunk{
			Raw:     raw[start:],
			Cleaned: cleaned[start:],
		})
	}
	return chunks
}

func maxMessageTime(msgs []source.RawMessage) int64 {
	var mx int64
	for _, m := range msgs {
		if m.Time > mx {
			mx = m.Time
		}
	}
	return mx
}

func firstExtractedScope(cleaned []envelope.CleanedMessage) string {
	fallback := ""
	for _, cm := range cleaned {
		if cm.ExtractedScope == "" {
			continue
		}
		if cm.ExtractedScope != "workspace:general" {
			return cm.ExtractedScope
		}
		if fallback == "" {
			fallback = cm.ExtractedScope
		}
	}
	return fallback
}

func inheritedSkipAttribution(
	cfg *config.Config,
	cand source.SessionCandidate,
	binding sessionBindingRow,
	hasBinding bool,
	firstEp firstEpisodeState,
	hasFirst bool,
) (scope, domain, mode string) {
	if hasBinding {
		scope = binding.Scope
		domain = binding.Domain
		if !cfg.HasDomain(domain) {
			domain, _ = cfg.ResolveDomain(scope, "")
		}
		if binding.PersonaMode == "off" {
			return scope, domain, "off"
		}
	} else if hasFirst {
		scope = firstEp.Scope
		domain = firstEp.Domain
		if !cfg.HasDomain(domain) {
			domain, _ = cfg.ResolveDomain(scope, "")
		}
	} else {
		scopeInfo := spine.ResolveScope(cfg, cand.ProjectPath, "", "", "")
		scope = scopeInfo.Scope
		domain, _ = cfg.ResolveDomain(scope, "")
	}
	if hasFirst && (firstEp.Mode == "automated" || firstEp.Mode == "off") {
		return scope, domain, firstEp.Mode
	}
	return scope, domain, "automated"
}

func upsertEpisodeRow(
	ctx context.Context,
	tx *sql.Tx,
	sourceID, nodeID, sessionKey string,
	firstSeq, lastSeq, firstMsgID, lastMsgID, lastMsgTime, contentRev int64,
	prefixHash, scope, domain, mode, status string,
	retryCount, toolCalls, hasHumanRedirect int,
	occurredAt, updatedAt int64,
) error {
	_, err := tx.ExecContext(ctx, `
INSERT INTO episodes (
  source_id, node_id, session_key, first_seq, last_seq, first_msg_id, last_msg_id,
  last_msg_time, content_rev, prefix_hash, scope, domain, mode, status, retry_count,
  tool_calls, has_human_redirect, occurred_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(source_id, node_id, session_key, first_seq) DO UPDATE SET
  last_seq           = excluded.last_seq,
  first_msg_id       = excluded.first_msg_id,
  last_msg_id        = excluded.last_msg_id,
  last_msg_time      = excluded.last_msg_time,
  content_rev        = excluded.content_rev,
  prefix_hash        = excluded.prefix_hash,
  scope              = excluded.scope,
  domain             = excluded.domain,
  mode               = excluded.mode,
  status             = excluded.status,
  retry_count        = excluded.retry_count,
  tool_calls         = excluded.tool_calls,
  has_human_redirect = excluded.has_human_redirect,
  occurred_at        = excluded.occurred_at,
  updated_at         = excluded.updated_at;`,
		sourceID, nodeID, sessionKey, firstSeq, lastSeq, firstMsgID, lastMsgID,
		lastMsgTime, contentRev, prefixHash, scope, domain, mode, status, retryCount,
		toolCalls, hasHumanRedirect, occurredAt, updatedAt,
	)
	return err
}

// TestStage0YieldAfterRunHook is an optional test-only hook invoked right after runStage0
// and before snapshot export/prune to exercise arrivals inside the export window.
var TestStage0YieldAfterRunHook func()

func yieldStage0IfInputsChanged(
	ctx context.Context,
	w *store.Writer,
	paths config.Paths,
	cfg *config.Config,
	reader source.Reader,
	nowMs int64,
	lastFP *stage0InputFingerprint,
	res *Result,
) (bool, error) {
	preFP := captureStage0InputFingerprint(paths)
	if lastFP != nil && !preFP.hasNewInputSince(*lastFP) {
		return false, nil
	}
	st, err := runStage0(ctx, w, paths, cfg, reader, nowMs, false)
	if err != nil {
		return false, err
	}
	if TestStage0YieldAfterRunHook != nil {
		TestStage0YieldAfterRunHook()
	}
	res.Stage0Applied += st.Applied
	res.Stage0Rejected += st.Rejected
	res.Stage0Deferred += st.Deferred
	res.Stage0Rebound += st.Rebound
	res.Stage0Backbound += st.Backbound
	if st.StateDirty {
		meta, err := w.ExportSnapshot(ctx)
		if err != nil {
			appendCompileLog(paths, nowMs, "stage0_yield_export_failed", map[string]any{"error": err.Error()})
			res.Warnings = append(res.Warnings, "stage0 yield export snapshot: "+err.Error())
			return st.StateDirty, err
		}
		res.NewRev = meta.Rev
		res.SnapshotExported = true
		if perr := pruneLocalOutboxFromInstalledSnapshot(ctx, paths); perr != nil {
			appendCompileLog(paths, nowMs, "stage0_yield_prune_failed", map[string]any{"error": perr.Error()})
			res.Warnings = append(res.Warnings, "stage0 yield prune outbox: "+perr.Error())
		}
	}
	if lastFP != nil {
		nextFP := preFP
		postFP := captureStage0InputFingerprint(paths)
		if remOps, rerr := outbox.ReadAll(paths.OutboxFile()); rerr == nil {
			hasUnseen := false
			for _, op := range remOps {
				if op.OpID != "" {
					if _, ok := st.SeenOutboxOps[op.OpID]; !ok {
						hasUnseen = true
						break
					}
				}
			}
			if hasUnseen {
				nextFP.outboxMtime = -1
			} else {
				nextFP.outboxExist = postFP.outboxExist
				nextFP.outboxSize = postFP.outboxSize
				nextFP.outboxMtime = postFP.outboxMtime
			}
		}
		*lastFP = nextFP
	}
	return st.StateDirty, nil
}
