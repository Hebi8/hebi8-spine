package compile

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/envelope"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/source"
	"github.com/Hebi8/hebi8-spine/internal/store"
)

const (
	mcpBackbindTimeoutMs   = 6 * 3600 * 1000 // 6 hours from Hub inbox received_at (doc 02 §IV.3)
	mcpTurnSkewToleranceMs = 2 * 60 * 1000   // 2 minutes write-skew tolerance
)

type stage0Stats struct {
	Applied    int
	Rejected   int
	Deferred   int
	Rebound    int
	Backbound  int
	Expired    bool
	StateDirty bool
}

// runStage0 consumes inbox/*.json and local outbox.jsonl in deterministic (CreatedAt, OpID) order,
// handles late session_bind corrections and MCP @t 6-hour deferred human authority back-binding,
// and runs ExpireDynamicTables. Must be called while holding compile.lock via w.
func runStage0(
	ctx context.Context,
	w *store.Writer,
	paths config.Paths,
	cfg *config.Config,
	reader source.Reader,
	nowMs int64,
	dryRun bool,
) (stage0Stats, error) {
	var st stage0Stats

	// 1. Collect inbox/*.json + local outbox.jsonl ops (dedup by op_id, preserve inbox received_at).
	inboxItems, err := outbox.ReadInbox(paths.InboxDir())
	if err != nil {
		return st, fmt.Errorf("read inbox: %w", err)
	}
	byOpID := make(map[string]outbox.InboxItem, len(inboxItems))
	inInbox := make(map[string]bool, len(inboxItems))
	for _, it := range inboxItems {
		if it.Op.OpID == "" {
			continue
		}
		if it.ReceivedAt <= 0 {
			it.ReceivedAt = nowMs
		}
		byOpID[it.Op.OpID] = it
		inInbox[it.Op.OpID] = true
	}

	localOps, err := outbox.ReadAll(paths.OutboxFile())
	if err != nil {
		return st, fmt.Errorf("read local outbox: %w", err)
	}
	for _, op := range localOps {
		if op.OpID == "" {
			continue
		}
		if _, exists := byOpID[op.OpID]; exists {
			continue
		}
		byOpID[op.OpID] = outbox.InboxItem{
			ReceivedAt: nowMs,
			Op:         op,
		}
	}

	items := make([]outbox.InboxItem, 0, len(byOpID))
	for _, it := range byOpID {
		items = append(items, it)
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].Op.CreatedAt != items[j].Op.CreatedAt {
			return items[i].Op.CreatedAt < items[j].Op.CreatedAt
		}
		return items[i].Op.OpID < items[j].Op.OpID
	})

	if dryRun {
		// Inspect without mutating DB or files.
		processed, err := w.ReadProcessedOps(ctx)
		if err != nil {
			return st, err
		}
		for _, it := range items {
			if _, done := processed[it.Op.OpID]; done {
				continue
			}
			if isDeferredMCPKind(it.Op) {
				st.Deferred++
			} else {
				st.Applied++
			}
		}
		return st, nil
	}

	tx, err := w.DB().BeginTx(ctx, nil)
	if err != nil {
		return st, err
	}
	defer tx.Rollback()

	var inboxToRemove []string
	var localMCPToPersist []outbox.InboxItem

	// Cache loaded transcripts within a single Stage 0 pass to avoid redundant socket reads.
	type sessionLoadResult struct {
		batch   source.MessageBatch
		cleaned []envelope.CleanedMessage
		err     error
	}
	sessionCache := make(map[string]sessionLoadResult)

	for _, it := range items {
		op := it.Op
		if op.OpID == "" {
			continue
		}

		// Idempotent skip for ops already recorded in processed_ops.
		var existingStatus string
		err := tx.QueryRowContext(ctx, `SELECT status FROM processed_ops WHERE op_id = ?`, op.OpID).Scan(&existingStatus)
		if err == nil {
			if inInbox[op.OpID] {
				inboxToRemove = append(inboxToRemove, op.OpID)
			}
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return st, err
		}

		// Handle MCP deferred authority back-binding ops (rule | note | retract | proposal).
		if isDeferredMCPKind(op) {
			nodeID, nodeName, sessionKey := extractSessionFromMCPOp(op)
			if isSessionTombstonedTx(ctx, tx, nodeID, nodeName, sessionKey) {
				if err := store.RecordProcessedOp(ctx, tx, op.OpID, op.Kind, "rejected", "missing_human_authority", nowMs); err != nil {
					return st, err
				}
				if inInbox[op.OpID] {
					inboxToRemove = append(inboxToRemove, op.OpID)
				}
				st.Rejected++
				st.StateDirty = true
				continue
			}
			cacheKey := nodeID + "\x00" + nodeName + "\x00" + sessionKey

			var loaded sessionLoadResult
			if cached, ok := sessionCache[cacheKey]; ok {
				loaded = cached
			} else if reader == nil || sessionKey == "" {
				loaded = sessionLoadResult{err: source.ErrSessionUnavailable}
			} else {
				batch, lerr := reader.LoadMessages(ctx, source.SessionRef{
					SourceID:   reader.SourceID(),
					NodeID:     nodeID,
					NodeName:   nodeName,
					SessionKey: sessionKey,
				}, 0, 0)
				if lerr == nil {
					loaded = sessionLoadResult{
						batch:   batch,
						cleaned: envelope.CleanMessages(batch.Messages, cfg.EnvelopeRules, cfg.ScopeExtractRegexes),
					}
				} else {
					loaded = sessionLoadResult{batch: batch, err: lerr}
				}
				sessionCache[cacheKey] = loaded
			}

			decision, rewrittenOp := tryBackbindMCPOp(op, it.ReceivedAt, nowMs, cfg, loaded.batch, loaded.cleaned, loaded.err)
			switch decision {
			case backbindDefer:
				st.Deferred++
				if !inInbox[op.OpID] {
					localMCPToPersist = append(localMCPToPersist, it)
				}
				continue

			case backbindRejectMissingAuthority:
				if err := store.RecordProcessedOp(ctx, tx, op.OpID, op.Kind, "rejected", "missing_human_authority", nowMs); err != nil {
					return st, err
				}
				appendCompileLog(paths, nowMs, "mcp_op_rejected", map[string]any{
					"op_id":  op.OpID,
					"kind":   op.Kind,
					"reason": "missing_human_authority",
				})
				if inInbox[op.OpID] {
					inboxToRemove = append(inboxToRemove, op.OpID)
				}
				st.Rejected++
				st.StateDirty = true
				continue

			case backbindReady:
				op = rewrittenOp
			}
		}

		// Execute ready op inside savepoint so rejection records processed_ops(rejected) cleanly.
		if _, err := tx.ExecContext(ctx, `SAVEPOINT stage0_op;`); err != nil {
			return st, err
		}

		rebound := false
		var applyErr error
		if op.Kind == outbox.KindSessionBind {
			rebound, applyErr = applySessionBindWithLateCorrection(ctx, tx, cfg, op, nowMs)
		} else {
			applyErr = store.ApplySingleOp(ctx, tx, cfg, op, nowMs)
		}

		if applyErr != nil {
			if _, rbErr := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT stage0_op; RELEASE SAVEPOINT stage0_op;`); rbErr != nil {
				return st, rbErr
			}
			if recErr := store.RecordProcessedOp(ctx, tx, op.OpID, op.Kind, "rejected", applyErr.Error(), nowMs); recErr != nil {
				return st, recErr
			}
			appendCompileLog(paths, nowMs, "stage0_op_rejected", map[string]any{
				"op_id":  op.OpID,
				"kind":   op.Kind,
				"reason": applyErr.Error(),
			})
			if inInbox[op.OpID] {
				inboxToRemove = append(inboxToRemove, op.OpID)
			}
			st.Rejected++
			st.StateDirty = true
			continue
		}

		if _, err := tx.ExecContext(ctx, `RELEASE SAVEPOINT stage0_op;`); err != nil {
			return st, err
		}
		if err := store.RecordProcessedOp(ctx, tx, op.OpID, op.Kind, "applied", "", nowMs); err != nil {
			return st, err
		}
		if inInbox[op.OpID] {
			inboxToRemove = append(inboxToRemove, op.OpID)
		}
		st.Applied++
		if isDeferredMCPKind(it.Op) {
			st.Backbound++
		}
		if rebound {
			st.Rebound++
		}
		st.StateDirty = true
	}

	expired, err := store.ExpireDynamicTables(ctx, tx, cfg, nowMs)
	if err != nil {
		return st, err
	}
	st.Expired = expired
	if expired {
		st.StateDirty = true
	}

	if st.StateDirty {
		if _, err := store.BumpRev(ctx, tx); err != nil {
			return st, err
		}
	}

	if err := tx.Commit(); err != nil {
		return st, err
	}

	// Post-commit inbox housekeeping.
	for _, opID := range inboxToRemove {
		_ = outbox.RemoveInboxOp(paths.InboxDir(), opID)
	}
	for _, it := range localMCPToPersist {
		_, _ = outbox.WriteInboxOp(paths.InboxDir(), it.Op, it.ReceivedAt)
	}

	return st, nil
}

func isDeferredMCPKind(op outbox.Op) bool {
	if op.Origin != outbox.OriginMCP {
		return false
	}
	switch op.Kind {
	case outbox.KindRule, outbox.KindNote, outbox.KindRetract, outbox.KindProposal:
		return true
	default:
		return false
	}
}

// applySessionBindWithLateCorrection applies session_bind and performs doc 02 §I.2 late correction
// when an authoritative binding arrives after fallback episodes were already compiled.
func applySessionBindWithLateCorrection(ctx context.Context, tx *sql.Tx, cfg *config.Config, op outbox.Op, nowMs int64) (bool, error) {
	var p outbox.SessionBindPayload
	if err := json.Unmarshal(op.Payload, &p); err != nil {
		return false, fmt.Errorf("decode session_bind payload: %w", err)
	}
	if p.BoundAt <= 0 {
		p.BoundAt = op.CreatedAt
	}
	if err := store.UpsertSessionBinding(ctx, tx, cfg, store.SessionBindingInput{
		NodeID:        p.NodeID,
		NodeName:      p.NodeName,
		SessionKey:    p.SessionKey,
		Host:          p.Host,
		HostSessionID: p.HostSessionID,
		Scope:         p.Scope,
		Domain:        p.Domain,
		ParentRef:     p.ParentRef,
		PersonaMode:   p.PersonaMode,
		BoundAt:       p.BoundAt,
	}); err != nil {
		return false, err
	}

	// Inspect existing episodes for (node_id, session_key).
	rows, err := tx.QueryContext(ctx, `
SELECT scope, domain, mode, status
FROM episodes
WHERE node_id = ? AND session_key = ?;`, p.NodeID, p.SessionKey)
	if err != nil {
		return false, err
	}
	type epInfo struct {
		scope, domain, mode, status string
	}
	var existing []epInfo
	for rows.Next() {
		var e epInfo
		if err := rows.Scan(&e.scope, &e.domain, &e.mode, &e.status); err != nil {
			rows.Close()
			return false, err
		}
		existing = append(existing, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}

	prefixes := sessionAnchorPrefixes(p.NodeID, p.NodeName, p.SessionKey)

	if p.PersonaMode == "off" {
		needRedact := false
		for _, e := range existing {
			if e.mode != "off" || e.status != "skipped_quiet" {
				needRedact = true
				break
			}
		}
		// Also redact even if notes/rules exist for this session without episodes yet.
		if !needRedact && hasSessionNotesOrOpenWorks(ctx, tx, prefixes) {
			needRedact = true
		}
		if !needRedact {
			return false, nil
		}
		if _, err := store.RedactByAnchors(ctx, tx, []store.RedactionSource{{
			NodeID:     p.NodeID,
			NodeName:   p.NodeName,
			SessionKey: p.SessionKey,
			Reason:     "session_bound_off",
		}}, nowMs); err != nil {
			return false, fmt.Errorf("late session_bind off redaction: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
UPDATE episodes
SET scope = ?, domain = ?, mode = 'off', status = 'skipped_quiet', updated_at = ?
WHERE node_id = ? AND session_key = ?;`, p.Scope, p.Domain, nowMs, p.NodeID, p.SessionKey); err != nil {
			return false, err
		}
		return true, nil
	}

	if len(existing) == 0 {
		return false, nil
	}

	mismatch := false
	for _, e := range existing {
		if e.scope != p.Scope || e.domain != p.Domain {
			mismatch = true
			break
		}
		if p.PersonaMode == "worker" && e.mode != "worker" {
			mismatch = true
			break
		}
		if p.PersonaMode == "interactive" && e.mode == "off" {
			mismatch = true
			break
		}
	}
	if !mismatch {
		return false, nil
	}

	// Update open_works belonging to this session to authoritative scope/domain.
	if err := rebindSessionOpenWorks(ctx, tx, prefixes, p.Scope, p.Domain); err != nil {
		return false, err
	}

	// Retract unreferenced fallback event_notes from this session so L0 becomes dirty and re-folds.
	if err := retractUnreferencedSessionNotes(ctx, tx, prefixes, "session_rebound"); err != nil {
		return false, err
	}

	// Reset episode watermarks so Stage 1 re-extracts under authoritative scope/domain/mode.
	if _, err := tx.ExecContext(ctx, `DELETE FROM episodes WHERE node_id = ? AND session_key = ?;`, p.NodeID, p.SessionKey); err != nil {
		return false, err
	}
	return true, nil
}

func sessionAnchorPrefixes(nodeID, nodeName, sessionKey string) []string {
	var out []string
	if sessionKey == "" {
		return nil
	}
	if nodeID != "" {
		out = append(out, fmt.Sprintf("h8c://%s/%s", nodeID, sessionKey))
	}
	if nodeName != "" && nodeName != nodeID {
		out = append(out, fmt.Sprintf("h8c://%s/%s", nodeName, sessionKey))
	}
	return out
}

func anchorMatchesAnyPrefix(anchor string, prefixes []string) bool {
	for _, p := range prefixes {
		if anchor == p {
			return true
		}
		if strings.HasPrefix(anchor, p) {
			rest := anchor[len(p):]
			if rest == "" || rest[0] == '#' || rest[0] == '@' {
				return true
			}
		}
	}
	return false
}

func hasSessionNotesOrOpenWorks(ctx context.Context, tx *sql.Tx, prefixes []string) bool {
	if len(prefixes) == 0 {
		return false
	}
	rows, err := tx.QueryContext(ctx, `SELECT anchors_json, COALESCE(authority_anchor, '') FROM event_notes WHERE redacted = 0`)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var anchorsStr, auth string
			if err := rows.Scan(&anchorsStr, &auth); err != nil {
				break
			}
			if anchorMatchesAnyPrefix(auth, prefixes) {
				return true
			}
			var anchors []string
			_ = json.Unmarshal([]byte(anchorsStr), &anchors)
			for _, a := range anchors {
				if anchorMatchesAnyPrefix(a, prefixes) {
					return true
				}
			}
		}
	}
	owRows, err := tx.QueryContext(ctx, `SELECT anchor FROM open_works`)
	if err == nil {
		defer owRows.Close()
		for owRows.Next() {
			var a string
			if err := owRows.Scan(&a); err != nil {
				break
			}
			if anchorMatchesAnyPrefix(a, prefixes) {
				return true
			}
		}
	}
	return false
}

func rebindSessionOpenWorks(ctx context.Context, tx *sql.Tx, prefixes []string, scope, domain string) error {
	rows, err := tx.QueryContext(ctx, `SELECT work_key, anchor FROM open_works`)
	if err != nil {
		return err
	}
	var keys []string
	for rows.Next() {
		var k, a string
		if err := rows.Scan(&k, &a); err != nil {
			rows.Close()
			return err
		}
		if anchorMatchesAnyPrefix(a, prefixes) {
			keys = append(keys, k)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, k := range keys {
		if _, err := tx.ExecContext(ctx, `UPDATE open_works SET scope = ?, domain = ? WHERE work_key = ?;`, scope, domain, k); err != nil {
			return err
		}
	}
	return nil
}

func retractUnreferencedSessionNotes(ctx context.Context, tx *sql.Tx, prefixes []string, reason string) error {
	if len(prefixes) == 0 {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `
SELECT id, anchors_json, COALESCE(authority_anchor, '')
FROM event_notes
WHERE retracted = 0 AND redacted = 0;`)
	if err != nil {
		return err
	}
	var matchedIDs []string
	for rows.Next() {
		var id, anchorsStr, auth string
		if err := rows.Scan(&id, &anchorsStr, &auth); err != nil {
			rows.Close()
			return err
		}
		hit := anchorMatchesAnyPrefix(auth, prefixes)
		if !hit {
			var anchors []string
			_ = json.Unmarshal([]byte(anchorsStr), &anchors)
			for _, a := range anchors {
				if anchorMatchesAnyPrefix(a, prefixes) {
					hit = true
					break
				}
			}
		}
		if hit {
			matchedIDs = append(matchedIDs, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(matchedIDs) == 0 {
		return nil
	}

	// Collect external note:// references from core_files, threads, proposals so externally cited notes stay intact.
	extRefTexts := make([]string, 0, 16)
	for _, q := range []string{
		`SELECT content FROM core_files`,
		`SELECT anchors_json FROM threads`,
		`SELECT anchors_json FROM proposals WHERE status = 'pending'`,
	} {
		r, qerr := tx.QueryContext(ctx, q)
		if qerr != nil {
			return qerr
		}
		for r.Next() {
			var s string
			if err := r.Scan(&s); err != nil {
				r.Close()
				return err
			}
			extRefTexts = append(extRefTexts, s)
		}
		r.Close()
	}

	for _, id := range matchedIDs {
		ref := "note://" + id
		externallyCited := false
		for _, txt := range extRefTexts {
			if strings.Contains(txt, ref) {
				externallyCited = true
				break
			}
		}
		if externallyCited {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
UPDATE event_notes
SET retracted = 1, retracted_reason = ?
WHERE id = ? AND redacted = 0;`, reason, id); err != nil {
			return err
		}
	}
	return nil
}

type backbindDecision int

const (
	backbindDefer backbindDecision = iota
	backbindReady
	backbindRejectMissingAuthority
)

func extractSessionFromMCPOp(op outbox.Op) (nodeID, nodeName, sessionKey string) {
	nodeID = strings.TrimSpace(op.NodeID)
	sessionKey = strings.TrimSpace(op.SessionKey)

	// Extract fallback nodeName / sessionKey from @t anchor inside payload.
	var anchor string
	switch op.Kind {
	case outbox.KindRule:
		var p outbox.RulePayload
		if json.Unmarshal(op.Payload, &p) == nil {
			anchor = p.AuthorityAnchor
		}
	case outbox.KindNote:
		var p outbox.NotePayload
		if json.Unmarshal(op.Payload, &p) == nil {
			anchor = p.AuthorityAnchor
			if anchor == "" && len(p.Anchors) > 0 {
				anchor = p.Anchors[0]
			}
		}
	case outbox.KindRetract:
		var p outbox.RetractPayload
		if json.Unmarshal(op.Payload, &p) == nil {
			anchor = p.AuthorityAnchor
		}
	case outbox.KindProposal:
		var p outbox.ProposalPayload
		if json.Unmarshal(op.Payload, &p) == nil {
			anchor = p.ResolutionAnchor
		}
	}

	if strings.HasPrefix(anchor, "h8c://") {
		rest := strings.TrimPrefix(anchor, "h8c://")
		if nodePart, afterNode, ok := strings.Cut(rest, "/"); ok {
			nodeName = nodePart
			if idx := strings.IndexAny(afterNode, "@#"); idx > 0 {
				if sessionKey == "" {
					sessionKey = afterNode[:idx]
				}
			}
		}
	}
	return nodeID, nodeName, sessionKey
}

func tryBackbindMCPOp(
	op outbox.Op,
	receivedAtMs int64,
	nowMs int64,
	cfg *config.Config,
	batch source.MessageBatch,
	cleaned []envelope.CleanedMessage,
	loadErr error,
) (backbindDecision, outbox.Op) {
	timedOut := nowMs-receivedAtMs > mcpBackbindTimeoutMs

	if loadErr != nil {
		if timedOut {
			return backbindRejectMissingAuthority, op
		}
		return backbindDefer, op
	}

	// Extract target identifiers and quote from op payload.
	var targets []string
	quote := strings.TrimSpace(op.HumanQuote)
	isNonDecidedNote := false

	switch op.Kind {
	case outbox.KindRule:
		var p outbox.RulePayload
		if json.Unmarshal(op.Payload, &p) == nil {
			targets = appendNonEmpty(targets, p.SlotKey, p.Statement)
		}
	case outbox.KindNote:
		var p outbox.NotePayload
		if json.Unmarshal(op.Payload, &p) == nil {
			if quote == "" {
				quote = strings.TrimSpace(p.HumanQuote)
			}
			isNonDecidedNote = p.StatusTag != "" && p.StatusTag != "decided"
			targets = appendNonEmpty(targets, p.Title, p.Decision, p.SupersedesID)
		}
	case outbox.KindRetract:
		var p outbox.RetractPayload
		if json.Unmarshal(op.Payload, &p) == nil {
			targets = appendNonEmpty(targets, p.TargetID, strings.TrimPrefix(p.TargetID, "slot:"))
		}
	case outbox.KindProposal:
		var p outbox.ProposalPayload
		if json.Unmarshal(op.Payload, &p) == nil {
			targets = appendNonEmpty(targets, p.TargetID)
		}
	}

	// Find max message timestamp in transcript to determine if transcript has already covered op.CreatedAt.
	var maxMsgTime int64
	for _, cm := range cleaned {
		if cm.Raw.Time > maxMsgTime {
			maxMsgTime = cm.Raw.Time
		}
	}

	// Find nearest human turn at or before op.CreatedAt + 2m (checking contiguous trailing human messages).
	maxAllowedTime := op.CreatedAt + mcpTurnSkewToleranceMs
	matchedHumanIdx := -1
	var matchedPrevAsst *envelope.CleanedMessage
	matchedShort := false

	// Walk backward to locate the last human turn <= maxAllowedTime (and any consecutive human turns in the same burst).
	foundAnyHuman := false
	for i := len(cleaned) - 1; i >= 0; i-- {
		cm := cleaned[i]
		if cm.Raw.Time > 0 && cm.Raw.Time > maxAllowedTime {
			continue
		}
		if cm.AuthorKind == envelope.AuthorAssistant {
			if foundAnyHuman {
				break // Stop before earlier turns
			}
			continue
		}
		if cm.AuthorKind != envelope.AuthorHuman {
			continue
		}
		foundAnyHuman = true
		cleanText := strings.TrimSpace(cm.CleanText)
		if cleanText == "" {
			continue
		}

		// Find immediately preceding assistant message before index i.
		var prevAsst *envelope.CleanedMessage
		for j := i - 1; j >= 0; j-- {
			if cleaned[j].AuthorKind == envelope.AuthorAssistant {
				p := cleaned[j]
				prevAsst = &p
				break
			}
		}

		cleanRunes := utf8.RuneCountInString(cleanText)
		authorized := false
		if cleanRunes >= 12 {
			if quote != "" {
				normText := guard.NormalizeQuote(cleanText)
				normQuote := guard.NormalizeQuote(quote)
				authorized = normQuote != "" && strings.Contains(normText, normQuote)
			} else if isNonDecidedNote {
				authorized = true
			} else if prevAsst != nil && textMentionsAnyTarget(prevAsst.CleanText, targets) {
				authorized = true
			}
		} else {
			// Ultra-short (< 12 runes): require preceding assistant message explicitly mentioning target (or non-decided note).
			if isNonDecidedNote || (prevAsst != nil && textMentionsAnyTarget(prevAsst.CleanText, targets)) {
				authorized = true
				matchedShort = true
			}
		}

		if authorized {
			matchedHumanIdx = i
			matchedPrevAsst = prevAsst
			break
		}
	}

	if matchedHumanIdx >= 0 {
		hMsg := cleaned[matchedHumanIdx]
		rewritten, err := rewriteMCPOpAnchors(op, hMsg, matchedPrevAsst, matchedShort)
		if err != nil {
			return backbindRejectMissingAuthority, op
		}
		return backbindReady, rewritten
	}

	// Not authorized yet: decide whether to reject immediately or keep waiting in inbox/.
	quietMs := int64(cfg.Source.QuietWindowMin) * 60 * 1000
	transcriptCovered := maxMsgTime >= op.CreatedAt ||
		(batch.Session != nil && batch.Session.UpdatedAtMs >= op.CreatedAt && quietMs > 0 && nowMs-batch.Session.UpdatedAtMs >= quietMs)

	if timedOut || transcriptCovered {
		return backbindRejectMissingAuthority, op
	}
	return backbindDefer, op
}

func rewriteMCPOpAnchors(op outbox.Op, hMsg envelope.CleanedMessage, prevAsst *envelope.CleanedMessage, shortConfirm bool) (outbox.Op, error) {
	if hMsg.Raw.Anchor == "" {
		return op, fmt.Errorf("human message missing anchor")
	}
	out := op
	if shortConfirm {
		out.HumanQuote = ""
	}

	switch op.Kind {
	case outbox.KindRule:
		var p outbox.RulePayload
		if err := json.Unmarshal(op.Payload, &p); err != nil {
			return op, err
		}
		p.AuthorityAnchor = hMsg.Raw.Anchor
		if hMsg.Raw.Time > 0 {
			p.DecidedAt = hMsg.Raw.Time
		}
		b, err := outbox.MarshalPayload(p)
		if err != nil {
			return op, err
		}
		out.Payload = b

	case outbox.KindNote:
		var p outbox.NotePayload
		if err := json.Unmarshal(op.Payload, &p); err != nil {
			return op, err
		}
		var newAnchors []string
		if shortConfirm && prevAsst != nil && prevAsst.Raw.Anchor != "" {
			newAnchors = append(newAnchors, prevAsst.Raw.Anchor)
		}
		newAnchors = append(newAnchors, hMsg.Raw.Anchor)
		for _, a := range p.Anchors {
			if a == "" || guard.IsPendingMCPAnchor(a) {
				continue
			}
			if !containsString(newAnchors, a) {
				newAnchors = append(newAnchors, a)
			}
		}
		p.Anchors = newAnchors
		if p.StatusTag == "" || p.StatusTag == "decided" {
			p.AuthorityAnchor = hMsg.Raw.Anchor
		} else if guard.IsPendingMCPAnchor(p.AuthorityAnchor) {
			p.AuthorityAnchor = ""
		}
		if shortConfirm {
			p.HumanQuote = ""
		}
		if hMsg.Raw.Time > 0 {
			p.OccurredAt = hMsg.Raw.Time
		}
		b, err := outbox.MarshalPayload(p)
		if err != nil {
			return op, err
		}
		out.Payload = b

	case outbox.KindRetract:
		var p outbox.RetractPayload
		if err := json.Unmarshal(op.Payload, &p); err != nil {
			return op, err
		}
		p.AuthorityAnchor = hMsg.Raw.Anchor
		if hMsg.Raw.Time > 0 {
			p.DecidedAt = hMsg.Raw.Time
		}
		b, err := outbox.MarshalPayload(p)
		if err != nil {
			return op, err
		}
		out.Payload = b

	case outbox.KindProposal:
		var p outbox.ProposalPayload
		if err := json.Unmarshal(op.Payload, &p); err != nil {
			return op, err
		}
		p.ResolutionAnchor = hMsg.Raw.Anchor
		if hMsg.Raw.Time > 0 {
			p.ResolvedAt = hMsg.Raw.Time
		}
		b, err := outbox.MarshalPayload(p)
		if err != nil {
			return op, err
		}
		out.Payload = b
	}
	return out, nil
}

func textMentionsAnyTarget(text string, targets []string) bool {
	normText := guard.NormalizeQuote(text)
	if normText == "" {
		return false
	}
	for _, tgt := range targets {
		nt := guard.NormalizeQuote(tgt)
		if len(nt) < 2 {
			continue
		}
		if strings.Contains(normText, nt) {
			return true
		}
	}
	return false
}

func appendNonEmpty(dst []string, vals ...string) []string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			dst = append(dst, t)
		}
	}
	return dst
}

func isSessionTombstonedTx(ctx context.Context, tx *sql.Tx, nodeID, nodeName, sessionKey string) bool {
	for _, p := range sessionAnchorPrefixes(nodeID, nodeName, sessionKey) {
		var one int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM tombstones WHERE source_anchor = ?`, p).Scan(&one); err == nil {
			return true
		}
	}
	return false
}

func containsString(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}
