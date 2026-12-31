package syncer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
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
	SyncHardTimeout       = 20 * time.Second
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

// RunOptions configures a single `h8s sync` execution.
type RunOptions struct {
	EnvSyncURL string
	Quiet      bool
	RemoteOnly bool
	NowMs      int64        // Optional test clock override
	HTTPClient *http.Client // Optional custom HTTP client for tests
	SSHRunner  SSHRunner    // Optional SSH runner override for tests
}

// Result reports the outcome of a sync execution.
type Result struct {
	Transport   string
	Locked      bool
	BackedOff   bool
	Applied     int
	Rejected    int
	Deferred    int
	AcceptedOps int
	Updated     bool
	Pruned      int
	Remaining   int
	Rev         int64
	Message     string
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

// OnlineStatus derives the opening coordinate from local sync state only.
func OnlineStatus(paths config.Paths, cfg *config.Config, nowMs int64) string {
	if cfg.Topology != config.TopologyHubEdge {
		return "local"
	}
	if st, ok, _ := ReadState(paths.SyncStateFile()); ok && nowMs-st.LastSyncedAt <= SyncStaleIntervalMs {
		return "online"
	}
	return "offline-cache"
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

// Run executes unidirectional sync with default interactive options.
func Run(ctx context.Context, paths config.Paths, cfg *config.Config, envSyncURL string) (Result, error) {
	return RunWithOptions(ctx, paths, cfg, RunOptions{EnvSyncURL: envSyncURL})
}

// RunWithOptions executes unidirectional Client -> Hub sync with:
// - H8S_SYNC_URL override (forces http even when cfg.Sync.Transport == "none")
// - Optional RemoteOnly guard (enforced after reloading disk config so h8s web never touches local spine.db)
// - Non-blocking sync.lock (returns Locked=true, nil if another sync is running)
// - 20s hard timeout
// - 2-minute failure backoff in --quiet mode (bypassed on manual non-quiet runs)
// - Full local, http, and ssh transports + 5-step verified atomic snapshot install + processed_ops pruning.
func RunWithOptions(ctx context.Context, paths config.Paths, cfg *config.Config, opts RunOptions) (Result, error) {
	transport := cfg.EffectiveSyncTransport(opts.EnvSyncURL)
	if transport == config.SyncTransportNone {
		return Result{Transport: transport, Message: "sync transport is none; skipping"}, nil
	}
	if opts.RemoteOnly && transport != config.SyncTransportHTTP && transport != config.SyncTransportSSH {
		return Result{Transport: transport, Message: "sync transport is non-remote; skipping remote-only sync"}, nil
	}

	nowMs := opts.NowMs
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}

	// Enforce 2-minute failure backoff ONLY in --quiet mode.
	if opts.Quiet {
		if st, ok, err := ReadState(paths.SyncStateFile()); err == nil && ok {
			if st.LastAttemptedAt > st.LastSyncedAt && nowMs-st.LastAttemptedAt < SyncBackoffIntervalMs {
				return Result{
					Transport: transport,
					BackedOff: true,
					Rev:       st.Rev,
					Message:   "in 2m failure backoff; skipping quiet sync",
				}, nil
			}
		}
	}

	ctx, cancel := context.WithTimeout(ctx, SyncHardTimeout)
	defer cancel()
	return syncBatches(ctx, paths, transport, outbox.ReadAll, func(ops []outbox.Op) (Result, error) {
		if opts.NowMs <= 0 {
			nowMs = time.Now().UnixMilli()
		}
		switch transport {
		case config.SyncTransportLocal:
			return runLocalSync(ctx, paths, cfg, nowMs, ops)
		case config.SyncTransportHTTP, config.SyncTransportSSH:
			return runRemoteSync(ctx, paths, cfg, transport, opts, nowMs, ops)
		default:
			return Result{Transport: transport}, fmt.Errorf("unsupported sync transport %q", transport)
		}
	})
}

// The append side always kicks a nonblocking sync. If it loses the lock,
// the owner must see its append after unlocking. If it wins, that new owner
// reads the queue under the same lock. No marker file or polling is needed.
func syncBatches(ctx context.Context, paths config.Paths, transport string, read func(string) ([]outbox.Op, error), send func([]outbox.Op) (Result, error)) (Result, error) {
	total := Result{Transport: transport}
	sent := make(map[string]bool)
	for first := true; ; first = false {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		fl, ok, err := lock.TryAcquireExclusive(paths.SyncLock())
		if err != nil {
			return total, err
		}
		if !ok {
			if first {
				total.Locked = true
				total.Message = "another sync is in progress"
			}
			return total, nil
		}
		ops, err := read(paths.OutboxFile())
		var batch Result
		if err == nil {
			ops = slices.DeleteFunc(ops, func(op outbox.Op) bool { return sent[op.OpID] })
			// An empty initial request still checks for snapshot updates.
			if first || len(ops) > 0 {
				batch, err = send(ops)
				total.Applied += batch.Applied
				total.Rejected += batch.Rejected
				total.Deferred += batch.Deferred
				total.AcceptedOps += batch.AcceptedOps
				total.Pruned += batch.Pruned
				total.Updated = total.Updated || batch.Updated
				total.Rev, total.Message = batch.Rev, batch.Message
			}
		}
		unlockErr := fl.Close()
		if err != nil {
			return total, err
		}
		if unlockErr != nil {
			return total, unlockErr
		}
		for _, op := range ops {
			sent[op.OpID] = true
		}
		// Check the real IDs in the queue *after* release. Already delivered ops
		// may be present for hours until a snapshot contains a terminal receipt.
		queued, err := read(paths.OutboxFile())
		if err != nil {
			return total, err
		}
		total.Remaining = len(queued)
		if !slices.ContainsFunc(queued, func(op outbox.Op) bool { return !sent[op.OpID] }) {
			return total, nil
		}
	}
}

func runLocalSync(ctx context.Context, paths config.Paths, cfg *config.Config, nowMs int64, ops []outbox.Op) (Result, error) {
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

	if err := WriteState(paths.SyncStateFile(), SyncState{
		SchemaVersion:   snapMeta.SchemaVersion,
		Epoch:           snapMeta.Epoch,
		Rev:             snapMeta.Rev,
		SHA256:          snapMeta.SHA256,
		LastSyncedAt:    nowMs,
		LastAttemptedAt: nowMs,
	}); err != nil {
		return Result{}, fmt.Errorf("persist sync state: %w", err)
	}

	return Result{
		Transport:   config.SyncTransportLocal,
		AcceptedOps: sum.AcceptedOps,
		Applied:     sum.Applied,
		Rejected:    sum.Rejected,
		Deferred:    sum.Deferred,
		Updated:     needExport,
		Pruned:      pruned,
		Remaining:   remaining,
		Rev:         snapMeta.Rev,
		Message:     "local sync completed",
	}, nil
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
	if fi, err := os.Stat(paths.OutboxFile()); err == nil && fi.Size() > 0 {
		return true
	}
	return nowMs-st.LastSyncedAt > SyncStaleIntervalMs
}

// MaybeSpawnRemoteReadSync spawns a detached `--remote-only` background sync on short-lived CLI read entrypoints
// only when configured for a remote Hub transport (http or ssh).
func MaybeSpawnRemoteReadSync(paths config.Paths, cfg *config.Config, envSyncURL string, nowMs int64) {
	transport := cfg.EffectiveSyncTransport(envSyncURL)
	if transport != config.SyncTransportHTTP && transport != config.SyncTransportSSH {
		return
	}
	if ShouldSpawnBackgroundSync(paths, cfg, envSyncURL, false, nowMs) {
		_ = startBackgroundSync(false, "sync", "--quiet", "--remote-only")
	}
}

// MaybeSpawnRemoteReadSyncReaped spawns a detached, asynchronously reaped `--remote-only` background sync
// for long-lived server read entrypoints (like `h8s mcp`) so zombie children never accumulate.
func MaybeSpawnRemoteReadSyncReaped(paths config.Paths, cfg *config.Config, envSyncURL string, nowMs int64) {
	transport := cfg.EffectiveSyncTransport(envSyncURL)
	if transport != config.SyncTransportHTTP && transport != config.SyncTransportSSH {
		return
	}
	if ShouldSpawnBackgroundSync(paths, cfg, envSyncURL, false, nowMs) {
		_ = SpawnRemoteBackgroundSyncReaped()
	}
}

// SpawnBackgroundSync detaches a background `h8s sync --quiet` process for short-lived CLI commands.
func SpawnBackgroundSync() error {
	return startBackgroundSync(false, "sync", "--quiet")
}

// SpawnBackgroundSyncReaped detaches a background `h8s sync --quiet` process and reaps it asynchronously
// so long-lived servers (like `h8s mcp`) never accumulate zombie child entries.
func SpawnBackgroundSyncReaped() error {
	return startBackgroundSync(true, "sync", "--quiet")
}

// SpawnRemoteBackgroundSyncReaped detaches `h8s sync --quiet --remote-only` and reaps it asynchronously
// so `h8s web` never leaves zombie children and never touches local spine.db even if disk config reloads as local.
func SpawnRemoteBackgroundSyncReaped() error {
	return startBackgroundSync(true, "sync", "--quiet", "--remote-only")
}

func startBackgroundSync(reap bool, args ...string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer devNull.Close()

	cmd := exec.Command(exe, args...)
	cmd.Stdin = devNull
	cmd.Stdout = devNull
	cmd.Stderr = devNull
	cmd.SysProcAttr = detachedProcess()
	if err := cmd.Start(); err != nil {
		return err
	}
	if reap {
		go func() {
			_ = cmd.Wait()
		}()
		return nil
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
