package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
)

// Stage0Summary summarizes a Stage 0 local outbox application pass.
type Stage0Summary struct {
	AcceptedOps int
	Applied     int
	Rejected    int
	Deferred    int
	Skipped     int
	Expired     bool
	NewRev      int64
}

// ApplyOutboxOps runs deterministic 0-LLM Stage 0 reconciliation of outbox ops onto spine.db.
// - Skips ops already present in processed_ops.
// - Defers all MCP operations for source verification by compile.
// - Applies ready session_bind, handoff, CLI rule/note/retract/proposal/core_edit ops and records terminal processed_ops status.
// - Runs ExpireDynamicTables and bumps meta['rev'] when state changed.
func (w *Writer) ApplyOutboxOps(ctx context.Context, cfg *config.Config, ops []outbox.Op, nowMs int64) (Stage0Summary, error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	var sum Stage0Summary

	tx, err := w.db.BeginTx(ctx, nil)
	if err != nil {
		return sum, err
	}
	defer tx.Rollback()

	stateChanged := false

	for _, op := range ops {
		if op.OpID == "" {
			continue
		}
		var existingStatus string
		err := tx.QueryRowContext(ctx, `SELECT status FROM processed_ops WHERE op_id = ?`, op.OpID).Scan(&existingStatus)
		if err == nil {
			sum.Skipped++
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return sum, err
		}

		// The batch can predate our acquisition of compile.lock. Publish an
		// inbox item only after checking the authoritative terminal ledger.
		if op.Origin == outbox.OriginMCP {
			written, err := outbox.WriteInboxOp(w.paths.InboxDir(), op, nowMs)
			if err != nil {
				return sum, err
			}
			if written {
				sum.AcceptedOps++
			}
			sum.Deferred++
			continue
		}

		// Use savepoint so a single rejected op rolls back only its own partial writes while still recording processed_ops(rejected).
		if _, err := tx.ExecContext(ctx, `SAVEPOINT apply_op;`); err != nil {
			return sum, err
		}
		applyErr := ApplySingleOp(ctx, tx, cfg, op, nowMs)
		if applyErr != nil {
			if _, rbErr := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT apply_op; RELEASE SAVEPOINT apply_op;`); rbErr != nil {
				return sum, rbErr
			}
			if recErr := RecordProcessedOp(ctx, tx, op.OpID, op.Kind, "rejected", applyErr.Error(), nowMs); recErr != nil {
				return sum, recErr
			}
			sum.Rejected++
			stateChanged = true
			continue
		}
		if _, err := tx.ExecContext(ctx, `RELEASE SAVEPOINT apply_op;`); err != nil {
			return sum, err
		}
		if err := RecordProcessedOp(ctx, tx, op.OpID, op.Kind, "applied", "", nowMs); err != nil {
			return sum, err
		}
		sum.Applied++
		stateChanged = true
	}

	expired, err := ExpireDynamicTables(ctx, tx, cfg, nowMs)
	if err != nil {
		return sum, err
	}
	sum.Expired = expired
	if expired {
		stateChanged = true
	}

	if stateChanged {
		rev, err := BumpRev(ctx, tx)
		if err != nil {
			return sum, err
		}
		sum.NewRev = rev
	}
	if err := tx.Commit(); err != nil {
		return sum, err
	}
	return sum, nil
}

// ApplySingleOp executes a single validated outbox.Op inside tx.
func ApplySingleOp(ctx context.Context, tx *sql.Tx, cfg *config.Config, op outbox.Op, nowMs int64) error {
	switch op.Kind {
	case outbox.KindSessionBind:
		_, err := ApplySessionBindWithLateCorrection(ctx, tx, cfg, op, nowMs)
		return err

	case outbox.KindRule:
		var p outbox.RulePayload
		if err := json.Unmarshal(op.Payload, &p); err != nil {
			return fmt.Errorf("decode rule payload: %w", err)
		}
		if tombstoned, err := isAnyAnchorTombstonedTx(ctx, tx, p.AuthorityAnchor); err != nil {
			return err
		} else if tombstoned {
			return fmt.Errorf("tombstoned_source_anchor")
		}
		if p.DecidedAt <= 0 {
			p.DecidedAt = op.CreatedAt
		}
		applied, err := UpsertSlotRule(ctx, tx, cfg, SlotRuleInput{
			SlotKey:         p.SlotKey,
			Domain:          p.Domain,
			Category:        p.Category,
			ScopeFilter:     p.ScopeFilter,
			Statement:       p.Statement,
			Premise:         p.Premise,
			AuthorityAnchor: p.AuthorityAnchor,
			DecidedAt:       p.DecidedAt,
		})
		if err != nil {
			return err
		}
		if !applied {
			return fmt.Errorf("stale_decided_at")
		}
		return nil

	case outbox.KindNote:
		var p outbox.NotePayload
		if err := json.Unmarshal(op.Payload, &p); err != nil {
			return fmt.Errorf("decode note payload: %w", err)
		}
		if tombstoned, err := isAnyAnchorTombstonedTx(ctx, tx, append([]string{p.AuthorityAnchor}, p.Anchors...)...); err != nil {
			return err
		} else if tombstoned {
			return fmt.Errorf("tombstoned_source_anchor")
		}
		if p.OccurredAt <= 0 {
			p.OccurredAt = op.CreatedAt
		}
		if p.ActorKind == "" {
			p.ActorKind = "human"
		}
		if p.Kind == "" {
			p.Kind = "decision"
		}
		if p.StatusTag == "" {
			p.StatusTag = "decided"
		}
		_, err := InsertEventNote(ctx, tx, cfg, EventNoteInput{
			ID:              p.ID,
			OccurredAt:      p.OccurredAt,
			DayLocal:        p.DayLocal,
			SealedAt:        nowMs,
			Scope:           p.Scope,
			Domain:          p.Domain,
			Kind:            p.Kind,
			StatusTag:       p.StatusTag,
			ActorKind:       p.ActorKind,
			NodeID:          p.NodeID,
			AuthorModel:     p.AuthorModel,
			Title:           p.Title,
			Decision:        p.Decision,
			TechWhy:         p.TechWhy,
			HumanQuote:      p.HumanQuote,
			Premise:         p.Premise,
			PainSummary:     p.PainSummary,
			Anchors:         p.Anchors,
			AuthorityAnchor: p.AuthorityAnchor,
			SupersedesID:    p.SupersedesID,
		})
		return err

	case outbox.KindHandoff:
		var p outbox.HandoffPayload
		if err := json.Unmarshal(op.Payload, &p); err != nil {
			return fmt.Errorf("decode handoff payload: %w", err)
		}
		if p.UpdatedAt <= 0 {
			p.UpdatedAt = op.CreatedAt
		}
		return UpsertOpenWork(ctx, tx, cfg, OpenWorkInput{
			WorkKey:   p.WorkKey,
			Scope:     p.Scope,
			Domain:    p.Domain,
			NodeID:    p.NodeID,
			Actor:     p.Actor,
			Summary:   p.Summary,
			NextStep:  p.NextStep,
			Anchor:    p.Anchor,
			UpdatedAt: p.UpdatedAt,
			Status:    p.Status,
		})

	case outbox.KindRetract:
		var p outbox.RetractPayload
		if err := json.Unmarshal(op.Payload, &p); err != nil {
			return fmt.Errorf("decode retract payload: %w", err)
		}
		if p.DecidedAt <= 0 {
			p.DecidedAt = op.CreatedAt
		}
		if strings.HasPrefix(p.TargetID, "slot:") {
			ok, err := RetractSlotRule(ctx, tx, p.TargetID, p.AuthorityAnchor, p.DecidedAt)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("retract target %q not found or stale_decided_at", p.TargetID)
			}
			return nil
		}
		if err := guard.ValidateAuthorityAnchor(p.AuthorityAnchor, false); err != nil {
			return err
		}
		ok, err := RetractEventNote(ctx, tx, cfg, p.TargetID, p.Reason)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("retract note %q not found or already redacted", p.TargetID)
		}
		return nil

	case outbox.KindProposal:
		var p outbox.ProposalPayload
		if err := json.Unmarshal(op.Payload, &p); err != nil {
			return fmt.Errorf("decode proposal payload: %w", err)
		}
		if p.ResolvedAt <= 0 {
			p.ResolvedAt = op.CreatedAt
		}
		return ResolveProposal(ctx, tx, cfg, p.TargetID, p.Verdict, p.ExpectedCreatedAt, p.Reason, p.ResolutionAnchor, p.ResolvedAt)

	case outbox.KindCoreEdit:
		var p outbox.CoreEditPayload
		if err := json.Unmarshal(op.Payload, &p); err != nil {
			return fmt.Errorf("decode core_edit payload: %w", err)
		}
		if p.UpdatedAt <= 0 {
			p.UpdatedAt = op.CreatedAt
		}
		_, err := UpsertCoreFile(ctx, tx, cfg, p.TargetFile, p.Content, p.EvidenceAnchors, p.AuthorModel, p.UpdatedAt)
		return err

	default:
		return fmt.Errorf("unsupported outbox op kind %q", op.Kind)
	}
}

func isAnyAnchorTombstonedTx(ctx context.Context, tx *sql.Tx, anchors ...string) (bool, error) {
	var h8cAnchors []string
	for _, a := range anchors {
		a = strings.TrimSpace(a)
		if strings.HasPrefix(a, "h8c://") {
			h8cAnchors = append(h8cAnchors, a)
		}
	}
	if len(h8cAnchors) == 0 {
		return false, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT source_anchor FROM tombstones`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var prefix string
		if err := rows.Scan(&prefix); err != nil {
			return false, err
		}
		prefix = strings.TrimSpace(prefix)
		if prefix == "" {
			continue
		}
		ps := []string{prefix}
		for _, a := range h8cAnchors {
			if anchorMatchesSources(a, ps) {
				return true, nil
			}
		}
	}
	return false, rows.Err()
}

// ApplySessionBindWithLateCorrection applies session_bind monotonically on bound_at and performs
// doc 02 §I.2 late correction/redaction when a new or updated authoritative binding changes
// (scope, domain, persona_mode) relative to prior fallback episodes or previous binding.
// Shared identically by local sync (ApplyOutboxOps) and Hub compile Stage 0.
func ApplySessionBindWithLateCorrection(ctx context.Context, tx *sql.Tx, cfg *config.Config, op outbox.Op, nowMs int64) (bool, error) {
	var p outbox.SessionBindPayload
	if err := json.Unmarshal(op.Payload, &p); err != nil {
		return false, fmt.Errorf("decode session_bind payload: %w", err)
	}
	if p.BoundAt <= 0 {
		p.BoundAt = op.CreatedAt
	}
	if p.BoundAt <= 0 {
		p.BoundAt = nowMs
	}

	// Capture existing binding before monotonic upsert so stale bound_at or unchanged attributes never trigger correction.
	var prevExists bool
	var prevNodeName, prevScope, prevDomain, prevMode string
	var prevBoundAt int64
	qErr := tx.QueryRowContext(ctx, `
SELECT node_name, scope, domain, persona_mode, bound_at
FROM session_bindings
WHERE node_id = ? AND session_key = ?;`, p.NodeID, p.SessionKey).Scan(
		&prevNodeName, &prevScope, &prevDomain, &prevMode, &prevBoundAt,
	)
	if qErr == nil {
		prevExists = true
	} else if !errors.Is(qErr, sql.ErrNoRows) {
		return false, qErr
	}

	if err := UpsertSessionBinding(ctx, tx, cfg, SessionBindingInput{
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

	if p.PersonaMode == "off" && p.BoundAt > 0 && p.NodeID != "" && p.SessionKey != "" {
		metaKey := "session_off_at:" + p.NodeID + ":" + p.SessionKey
		var curVal string
		mErr := tx.QueryRowContext(ctx, `SELECT v FROM meta WHERE k = ?`, metaKey).Scan(&curVal)
		var curAt int64
		if mErr == nil {
			fmt.Sscanf(curVal, "%d", &curAt)
		} else if !errors.Is(mErr, sql.ErrNoRows) {
			return false, mErr
		}
		if p.BoundAt > curAt {
			if err := SetMeta(ctx, tx, metaKey, fmt.Sprintf("%d", p.BoundAt)); err != nil {
				return false, err
			}
		}
	}
	if prevExists {
		// Stale out-of-order session_bind did not update stored binding; never trigger late correction or redaction.
		if p.BoundAt < prevBoundAt || p.BoundAt == prevBoundAt && prevMode == "off" {
			return false, nil
		}
		// Authoritative attribution (scope, domain, persona_mode) did not change.
		if prevScope == p.Scope && prevDomain == p.Domain && prevMode == p.PersonaMode {
			return false, nil
		}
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

	var extraNames []string
	if prevNodeName != "" && prevNodeName != p.NodeName && prevNodeName != p.NodeID {
		extraNames = append(extraNames, prevNodeName)
	}
	prefixes := SessionAnchorPrefixes(p.NodeID, p.NodeName, p.SessionKey, extraNames...)

	if p.PersonaMode == "off" {
		needRedact := false
		for _, e := range existing {
			if e.mode != "off" || e.status != "skipped_quiet" {
				needRedact = true
				break
			}
		}
		// Also redact even if notes/rules exist for this session without episodes yet.
		if !needRedact && hasSessionContent(ctx, tx, prefixes) {
			needRedact = true
		}
		if !needRedact {
			return false, nil
		}
		if _, err := RedactByAnchors(ctx, tx, []RedactionSource{{
			NodeID:         p.NodeID,
			NodeName:       p.NodeName,
			ExtraNodeNames: extraNames,
			SessionKey:     p.SessionKey,
			Reason:         "session_bound_off",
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

	// Mismatch covers scope/domain changes as well as any mode mismatch (including fallback
	// worker/automated/scheduled/off upgrading to authoritative interactive, or interactive -> worker).
	mismatch := false
	for _, e := range existing {
		if e.scope != p.Scope || e.domain != p.Domain || e.mode != p.PersonaMode {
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
	if err := RetractUnreferencedSessionNotes(ctx, tx, prefixes, "session_rebound"); err != nil {
		return false, err
	}

	// Reset episode watermarks so Stage 1 re-extracts under authoritative scope/domain/mode.
	if _, err := tx.ExecContext(ctx, `DELETE FROM episodes WHERE node_id = ? AND session_key = ?;`, p.NodeID, p.SessionKey); err != nil {
		return false, err
	}
	return true, nil
}

// SessionAnchorPrefixes constructs all canonical h8c:// session prefixes for nodeID, nodeName, and optional historical names.
func SessionAnchorPrefixes(nodeID, nodeName, sessionKey string, extraNodeNames ...string) []string {
	if sessionKey == "" {
		return nil
	}
	var out []string
	add := func(node string) {
		node = strings.TrimSpace(node)
		if node == "" {
			return
		}
		p := fmt.Sprintf("h8c://%s/%s", node, sessionKey)
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	add(nodeID)
	add(nodeName)
	for _, n := range extraNodeNames {
		add(n)
	}
	return out
}

func hasSessionContent(ctx context.Context, tx *sql.Tx, prefixes []string) bool {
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
			if anchorMatchesSources(auth, prefixes) || jsonAnchorsMatch(anchorsStr, prefixes) {
				return true
			}
		}
	}
	owRows, err := tx.QueryContext(ctx, `SELECT anchor FROM open_works
UNION ALL SELECT authority_anchor FROM slot_rules
UNION ALL SELECT v FROM meta WHERE k GLOB 'slot_stmt_anchor:*' OR k GLOB 'slot_prev_anchor:*'
UNION ALL SELECT resolution_anchor FROM proposals WHERE resolution_anchor IS NOT NULL`)
	if err == nil {
		defer owRows.Close()
		for owRows.Next() {
			var a string
			if err := owRows.Scan(&a); err != nil {
				break
			}
			if anchorMatchesSources(a, prefixes) {
				return true
			}
		}
	}
	return false
}

func rebindSessionOpenWorks(ctx context.Context, tx *sql.Tx, prefixes []string, scope, domain string) error {
	keys, err := matchingOpenWorkKeys(ctx, tx, prefixes)
	if err != nil {
		return err
	}
	for _, k := range keys {
		if _, err := tx.ExecContext(ctx, `UPDATE open_works SET scope = ?, domain = ? WHERE work_key = ?;`, scope, domain, k); err != nil {
			return err
		}
	}
	return nil
}

// RetractableNote describes an active non-CLI event_note candidate evaluated during session/tail retraction.
type RetractableNote struct {
	ID              string
	OccurredAt      int64
	HumanQuote      string
	Anchors         []string
	AuthorityAnchor string
}

// RetractUnreferencedSessionNotes retracts un-redacted event_notes matching any session anchor prefix,
// while leaving notes externally cited via note://<id> in core_files, open threads, pending proposals,
// or active superseding notes intact.
func RetractUnreferencedSessionNotes(ctx context.Context, tx *sql.Tx, prefixes []string, reason string) error {
	if len(prefixes) == 0 {
		return nil
	}
	return RetractUnreferencedNotesWhere(ctx, tx, reason, func(n RetractableNote) bool {
		if anchorMatchesSources(n.AuthorityAnchor, prefixes) {
			return true
		}
		return slices.ContainsFunc(n.Anchors, func(a string) bool { return anchorMatchesSources(a, prefixes) })
	})
}

// RetractUnreferencedNotesWhere retracts active, non-CLI event_notes selected by matchFn,
// preserving notes cited by core_files, open threads, pending proposals, or active superseding notes.
func RetractUnreferencedNotesWhere(ctx context.Context, tx *sql.Tx, reason string, matchFn func(RetractableNote) bool) error {
	if matchFn == nil {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `
SELECT id, occurred_at, COALESCE(human_quote, ''), anchors_json, COALESCE(authority_anchor, '')
FROM event_notes
WHERE retracted = 0 AND redacted = 0
  AND COALESCE(authority_anchor, '') NOT LIKE 'cli://%';`)
	if err != nil {
		return err
	}
	var matchedIDs []string
	matchedSet := make(map[string]bool)
	for rows.Next() {
		var n RetractableNote
		var anchorsStr string
		if err := rows.Scan(&n.ID, &n.OccurredAt, &n.HumanQuote, &anchorsStr, &n.AuthorityAnchor); err != nil {
			rows.Close()
			return err
		}
		n.AuthorityAnchor = strings.TrimSpace(n.AuthorityAnchor)
		if strings.HasPrefix(n.AuthorityAnchor, "cli://") {
			continue
		}
		_ = json.Unmarshal([]byte(anchorsStr), &n.Anchors)
		isCLI := false
		for i, a := range n.Anchors {
			a = strings.TrimSpace(a)
			n.Anchors[i] = a
			if strings.HasPrefix(a, "cli://") {
				isCLI = true
				break
			}
		}
		if isCLI {
			continue
		}
		if matchFn(n) {
			matchedIDs = append(matchedIDs, n.ID)
			matchedSet[n.ID] = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(matchedIDs) == 0 {
		return nil
	}

	extRefTexts := make([]string, 0, 16)
	for _, q := range []string{
		`SELECT content FROM core_files`,
		`SELECT anchors_json FROM threads WHERE status = 'open'`,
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
		if err := r.Err(); err != nil {
			return err
		}
	}

	protected := make(map[string]bool)
	for _, id := range matchedIDs {
		ref := "note://" + id
		for _, txt := range extRefTexts {
			if strings.Contains(txt, ref) {
				protected[id] = true
				break
			}
		}
	}

	supersededBy := make(map[string][]string)
	sRows, err := tx.QueryContext(ctx, `
SELECT id, supersedes_id
FROM event_notes
WHERE supersedes_id IS NOT NULL AND retracted = 0 AND redacted = 0;`)
	if err != nil {
		return err
	}
	for sRows.Next() {
		var citingID, targetID string
		if err := sRows.Scan(&citingID, &targetID); err != nil {
			sRows.Close()
			return err
		}
		supersededBy[targetID] = append(supersededBy[targetID], citingID)
	}
	sRows.Close()
	if err := sRows.Err(); err != nil {
		return err
	}

	for changed := true; changed; {
		changed = false
		for _, id := range matchedIDs {
			if protected[id] {
				continue
			}
			for _, citingID := range supersededBy[id] {
				if !matchedSet[citingID] || protected[citingID] {
					protected[id] = true
					changed = true
					break
				}
			}
		}
	}

	for _, id := range matchedIDs {
		if protected[id] {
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

// ReadProcessedOps loads all terminal reconciliation records from processed_ops.
func (w *Writer) ReadProcessedOps(ctx context.Context) (map[string]outbox.ProcessedEntry, error) {
	rows, err := w.db.QueryContext(ctx, `SELECT op_id, kind, status, reason, processed_at FROM processed_ops`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]outbox.ProcessedEntry)
	for rows.Next() {
		var e outbox.ProcessedEntry
		if err := rows.Scan(&e.OpID, &e.Kind, &e.Status, &e.Reason, &e.ProcessedAt); err != nil {
			return nil, err
		}
		out[e.OpID] = e
	}
	return out, rows.Err()
}

// InternalStats reports compiler-internal diagnostics for h8s status when local spine.db exists.
type InternalStats struct {
	QuarantinedEpisodes int      `json:"quarantined_episodes"`
	SessionBindings     int      `json:"session_bindings"`
	LastIterationAt     int64    `json:"last_iteration_at"`
	CoreWarnings        []string `json:"core_warnings,omitempty"`
}

// ReadInternalStats opens spine.db read-only (no compile.lock needed) for status diagnostics.
func ReadInternalStats(ctx context.Context, spineDBPath string) (*InternalStats, error) {
	u := &url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(spineDBPath),
		RawQuery: "mode=ro&_pragma=busy_timeout(1000)",
	}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	defer db.Close()

	var st InternalStats
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM episodes WHERE status = 'quarantined'`).Scan(&st.QuarantinedEpisodes); err != nil {
		return nil, err
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_bindings`).Scan(&st.SessionBindings); err != nil {
		return nil, err
	}
	var lastIter string
	if err := db.QueryRowContext(ctx, `SELECT COALESCE((SELECT v FROM meta WHERE k = 'last_iteration_at'), '0')`).Scan(&lastIter); err == nil {
		_, _ = fmt.Sscanf(lastIter, "%d", &st.LastIterationAt)
	}
	wRows, err := db.QueryContext(ctx, `SELECT v FROM meta WHERE k LIKE 'core_taint:%' ORDER BY k ASC`)
	if err == nil {
		for wRows.Next() {
			var warn string
			if scanErr := wRows.Scan(&warn); scanErr == nil && warn != "" {
				st.CoreWarnings = append(st.CoreWarnings, warn)
			}
		}
		wRows.Close()
	}
	return &st, nil
}
