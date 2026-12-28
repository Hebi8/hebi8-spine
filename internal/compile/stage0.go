package compile

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/source"
	"github.com/Hebi8/hebi8-spine/internal/store"
)

const mcpBackbindTimeoutMs = 6 * 3600 * 1000 // measured from Hub receipt

type stage0Stats struct {
	Applied       int
	Rejected      int
	Deferred      int
	Rebound       int
	Backbound     int
	Expired       bool
	StateDirty    bool
	SeenOutboxOps map[string]struct{}
}

// runStage0 consumes inbox/*.json and local outbox.jsonl in deterministic order,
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
	st.SeenOutboxOps = make(map[string]struct{}, len(localOps))
	for _, op := range localOps {
		if op.OpID == "" {
			continue
		}
		st.SeenOutboxOps[op.OpID] = struct{}{}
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
		// Even a late off/worker Hook in this batch must constrain verification.
		a, b := items[i].Op.Kind == outbox.KindSessionBind, items[j].Op.Kind == outbox.KindSessionBind
		if a != b {
			return a
		}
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
	verifier := newRecordVerifier(ctx, reader, cfg)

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

		if isDeferredMCPKind(op) {
			// Persist first receipt before doing any fallible source work.
			if !inInbox[op.OpID] {
				if _, err := outbox.WriteInboxOp(paths.InboxDir(), op, it.ReceivedAt); err != nil {
					return st, err
				}
				inInbox[op.OpID] = true
			}
			verified, reason, err := verifier.verify(ctx, tx, it, nowMs)
			if err != nil {
				return st, err
			}
			if reason == pendingSource {
				st.Deferred++
				continue
			}
			if reason != "" {
				if err := store.RecordProcessedOp(ctx, tx, op.OpID, op.Kind, "rejected", reason, nowMs); err != nil {
					return st, err
				}
				appendCompileLog(paths, nowMs, "mcp_op_rejected", map[string]any{"op_id": op.OpID, "kind": op.Kind, "reason": reason})
				inboxToRemove = append(inboxToRemove, op.OpID)
				st.Rejected++
				st.StateDirty = true
				continue
			}
			op = verified
		}

		// Execute ready op inside savepoint so rejection records processed_ops(rejected) cleanly.
		if _, err := tx.ExecContext(ctx, `SAVEPOINT stage0_op;`); err != nil {
			return st, err
		}

		rebound := false
		var applyErr error
		if op.Kind == outbox.KindSessionBind {
			rebound, applyErr = store.ApplySessionBindWithLateCorrection(ctx, tx, cfg, op, nowMs)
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
	return st, nil
}

func isDeferredMCPKind(op outbox.Op) bool { return op.Origin == outbox.OriginMCP }

func containsString(list []string, target string) bool { return slices.Contains(list, target) }
