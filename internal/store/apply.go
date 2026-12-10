package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
)

// Stage0Summary summarizes a Stage 0 local outbox application pass.
type Stage0Summary struct {
	Applied  int
	Rejected int
	Deferred int
	Skipped  int
	Expired  bool
	NewRev   int64
}

// ApplyOutboxOps runs deterministic 0-LLM Stage 0 reconciliation of outbox ops onto spine.db.
// - Skips ops already present in processed_ops.
// - Defers MCP non-handoff ops (rule|note|retract|proposal) carrying pending @t anchors so M2 back-binding handles them.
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

		// MCP ops other than handoff wait for raw transcript back-binding (M2) when carrying @t anchor.
		if op.Origin == outbox.OriginMCP && op.Kind != outbox.KindHandoff && op.Kind != outbox.KindSessionBind {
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
		var p outbox.SessionBindPayload
		if err := json.Unmarshal(op.Payload, &p); err != nil {
			return fmt.Errorf("decode session_bind payload: %w", err)
		}
		if p.BoundAt <= 0 {
			p.BoundAt = op.CreatedAt
		}
		return UpsertSessionBinding(ctx, tx, cfg, SessionBindingInput{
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
		})

	case outbox.KindRule:
		var p outbox.RulePayload
		if err := json.Unmarshal(op.Payload, &p); err != nil {
			return fmt.Errorf("decode rule payload: %w", err)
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
	QuarantinedEpisodes int   `json:"quarantined_episodes"`
	SessionBindings     int   `json:"session_bindings"`
	LastIterationAt     int64 `json:"last_iteration_at"`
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
	return &st, nil
}
