package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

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

		needExport := sum.Applied > 0 || sum.Rejected > 0 || sum.Expired
		if _, err := os.Stat(paths.SnapshotDB()); errors.Is(err, os.ErrNotExist) {
			needExport = true
		}

		var snapMeta store.SnapshotMeta
		if needExport {
			snapMeta, err = w.ExportSnapshot(ctx)
			if err != nil {
				return Result{}, err
			}
		} else {
			if prev, exists, _ := ReadState(paths.SyncStateFile()); exists {
				snapMeta.SchemaVersion = prev.SchemaVersion
				snapMeta.Epoch = prev.Epoch
				snapMeta.Rev = prev.Rev
				snapMeta.SHA256 = prev.SHA256
			}
		}

		processed, err := w.ReadProcessedOps(ctx)
		if err != nil {
			return Result{}, err
		}
		_ = w.Close()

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
