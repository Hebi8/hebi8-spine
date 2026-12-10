package syncer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	_ "modernc.org/sqlite"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/lock"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/store"
)

const (
	SyncStaleIntervalMs   = 5 * 60 * 1000
	SyncBackoffIntervalMs = 2 * 60 * 1000
)

// SyncState is persisted at $H8S_CACHE_DIR/sync.state.json.
type SyncState struct {
	SchemaVersion   int    `json:"schema_version"`
	Epoch           string `json:"epoch"`
	Rev             int64  `json:"rev"`
	SHA256          string `json:"sha256"`
	LastSyncedAt    int64  `json:"last_synced_at"`
	LastAttemptedAt int64  `json:"last_attempted_at"`
}

// Result reports the outcome of a sync execution.
type Result struct {
	Transport string
	Locked    bool
	Applied   int
	Rejected  int
	Deferred  int
	Pruned    int
	Remaining int
	Rev       int64
	Message   string
}

// ReadState reads sync.state.json if present.
func ReadState(path string) (SyncState, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return SyncState{}, false, nil
		}
		return SyncState{}, false, err
	}
	var st SyncState
	if err := json.Unmarshal(data, &st); err != nil {
		return SyncState{}, false, err
	}
	return st, true, nil
}

// WriteState atomically persists sync.state.json with 0600 permissions.
func WriteState(path string, st SyncState) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(path), "sync-state-*.json.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// Run executes unidirectional sync with non-blocking sync.lock acquisition.
// In M1:
// - "none": clean no-op
// - "local": Stage 0 local apply of outbox.jsonl -> spine.db -> 10-table ExportSnapshot -> outbox.Prune
// - "http" / "ssh": clean M1 placeholder returning exit 0 while preserving outbox (M2 adds full network transport)
func Run(ctx context.Context, paths config.Paths, cfg *config.Config, envSyncURL string) (Result, error) {
	transport := cfg.EffectiveSyncTransport(envSyncURL)
	if transport == config.SyncTransportNone {
		return Result{Transport: transport, Message: "sync transport is none; skipping"}, nil
	}

	fl, ok, err := lock.TryAcquireExclusive(paths.SyncLock())
	if err != nil {
		return Result{}, err
	}
	if !ok {
		return Result{Transport: transport, Locked: true, Message: "another sync is in progress"}, nil
	}
	defer fl.Close()

	nowMs := time.Now().UnixMilli()

	switch transport {
	case config.SyncTransportLocal:
		ops, err := outbox.ReadAll(paths.OutboxFile())
		if err != nil {
			return Result{}, err
		}

		w, err := store.OpenWriter(ctx, paths)
		if err != nil {
			return Result{}, err
		}
		defer w.Close()

		// Ensure schema exists even if sync runs right after minimal setup.
		if initialized, err := w.IsInitialized(ctx); err != nil {
			return Result{}, err
		} else if !initialized {
			if err := w.Init(ctx, cfg, "", nowMs); err != nil {
				return Result{}, err
			}
		}

		sum, err := w.ApplyOutboxOps(ctx, cfg, ops, nowMs)
		if err != nil {
			return Result{}, err
		}

		// Compare spine.db (epoch, rev) against installed snapshot.db (epoch, rev) so a prior crash
		// between ApplyOutboxOps commit and ExportSnapshot is automatically healed before pruning.
		spineEpoch, _, err := w.GetMeta(ctx, "epoch")
		if err != nil {
			return Result{}, err
		}
		spineRevStr, _, err := w.GetMeta(ctx, "rev")
		if err != nil {
			return Result{}, err
		}
		spineRev, _ := strconv.ParseInt(spineRevStr, 10, 64)

		needExport := sum.Applied > 0 || sum.Rejected > 0 || sum.Expired
		var snapMeta store.SnapshotMeta
		if !needExport {
			installedMeta, verr := store.VerifySnapshotFile(ctx, paths.SnapshotDB())
			if verr != nil || installedMeta.Epoch != spineEpoch || installedMeta.Rev != spineRev {
				needExport = true
			} else {
				snapMeta = installedMeta
				if prev, exists, _ := ReadState(paths.SyncStateFile()); exists && prev.Epoch == snapMeta.Epoch && prev.Rev == snapMeta.Rev {
					snapMeta.SHA256 = prev.SHA256
				}
			}
		}

		if needExport {
			snapMeta, err = w.ExportSnapshot(ctx)
			if err != nil {
				return Result{}, err
			}
		}
		_ = w.Close()

		// Strictly read processed_ops from the INSTALLED $H8S_CACHE_DIR/snapshot.db (never spine.db)
		// to guarantee zero visibility gap when pruning outbox.jsonl.
		processed, err := readInstalledSnapshotProcessedOps(ctx, paths.SnapshotDB())
		if err != nil {
			return Result{}, err
		}

		pruned, remaining, err := outbox.Prune(paths.OutboxLock(), paths.OutboxFile(), processed, func(op outbox.Op, entry outbox.ProcessedEntry) {
			appendRejectLog(paths, op, entry)
		})
		if err != nil {
			return Result{}, err
		}

		_ = WriteState(paths.SyncStateFile(), SyncState{
			SchemaVersion:   snapMeta.SchemaVersion,
			Epoch:           snapMeta.Epoch,
			Rev:             snapMeta.Rev,
			SHA256:          snapMeta.SHA256,
			LastSyncedAt:    nowMs,
			LastAttemptedAt: nowMs,
		})

		return Result{
			Transport: transport,
			Applied:   sum.Applied,
			Rejected:  sum.Rejected,
			Deferred:  sum.Deferred,
			Pruned:    pruned,
			Remaining: remaining,
			Rev:       snapMeta.Rev,
			Message:   "local sync completed",
		}, nil

	case config.SyncTransportHTTP, config.SyncTransportSSH:
		return Result{
			Transport: transport,
			Message:   fmt.Sprintf("remote sync transport %q is not enabled in Phase 1 M1; local outbox preserved", transport),
		}, nil

	default:
		return Result{Transport: transport}, fmt.Errorf("unsupported sync transport %q", transport)
	}
}

// ShouldSpawnBackgroundSync returns true when hook/record should spawn `h8s sync --quiet`.
func ShouldSpawnBackgroundSync(paths config.Paths, cfg *config.Config, envSyncURL string, immediate bool, nowMs int64) bool {
	if cfg.EffectiveSyncTransport(envSyncURL) == config.SyncTransportNone {
		return false
	}
	if immediate {
		return true
	}
	st, ok, err := ReadState(paths.SyncStateFile())
	if err != nil || !ok {
		return true
	}
	if nowMs-st.LastAttemptedAt < SyncBackoffIntervalMs {
		return false
	}
	return nowMs-st.LastSyncedAt > SyncStaleIntervalMs
}

// SpawnBackgroundSync detaches a background `h8s sync --quiet` process in its own session (Setsid: true).
func SpawnBackgroundSync() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer devNull.Close()

	cmd := exec.Command(exe, "sync", "--quiet")
	cmd.Stdin = devNull
	cmd.Stdout = devNull
	cmd.Stderr = devNull
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

func readInstalledSnapshotProcessedOps(ctx context.Context, snapshotPath string) (map[string]outbox.ProcessedEntry, error) {
	u := &url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(snapshotPath),
		RawQuery: "mode=ro&immutable=1",
	}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, fmt.Errorf("open installed snapshot.db for reconcile: %w", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	rows, err := db.QueryContext(ctx, `SELECT op_id, kind, status, reason, processed_at FROM processed_ops`)
	if err != nil {
		return nil, fmt.Errorf("query snapshot.db processed_ops: %w", err)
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

func appendRejectLog(paths config.Paths, op outbox.Op, entry outbox.ProcessedEntry) {
	_ = os.MkdirAll(paths.LogsDir(), 0o700)
	logPath := filepath.Join(paths.LogsDir(), fmt.Sprintf("compile-%s.jsonl", time.Now().UTC().Format("2006-01")))
	rec := map[string]any{
		"ts":     time.Now().UnixMilli(),
		"event":  "outbox_op_rejected",
		"op_id":  op.OpID,
		"kind":   op.Kind,
		"reason": entry.Reason,
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return
	}
	b = append(b, '\n')
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_, _ = f.Write(b)
	_ = f.Close()
}
