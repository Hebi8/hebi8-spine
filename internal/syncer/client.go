package syncer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/schema"
	"github.com/Hebi8/hebi8-spine/internal/store"
)

// SSHRunner invokes the remote Hub stdio-sync command over SSH (overrideable in unit tests).
type SSHRunner func(ctx context.Context, sshTarget, remoteCommand string, reqJSON []byte) ([]byte, error)

func defaultSSHRunner(ctx context.Context, sshTarget, remoteCommand string, reqJSON []byte) ([]byte, error) {
	cmd := exec.CommandContext(ctx,
		"ssh",
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=5",
		"-o", "ControlMaster=no",
		sshTarget,
		remoteCommand,
	)
	cmd.Stdin = bytes.NewReader(reqJSON)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		errMsg := strings.TrimSpace(stderr.String())
		if len(errMsg) > 1024 {
			errMsg = errMsg[:1024] + "...(truncated)"
		}
		return nil, fmt.Errorf("ssh %s %q failed: %w (stderr: %s)", sshTarget, remoteCommand, err, errMsg)
	}
	return stdout.Bytes(), nil
}

func runRemoteSync(
	ctx context.Context,
	paths config.Paths,
	cfg *config.Config,
	transport string,
	opts RunOptions,
	nowMs int64,
) (Result, error) {
	prevState, hasPrevState, _ := ReadState(paths.SyncStateFile())
	localEpoch := prevState.Epoch
	localRev := prevState.Rev

	// If sync.state.json is absent but snapshot.db exists, inspect installed snapshot.db for (epoch, rev).
	if localEpoch == "" {
		if installed, err := store.VerifySnapshotFile(ctx, paths.SnapshotDB()); err == nil {
			localEpoch = installed.Epoch
			localRev = installed.Rev
		}
	}

	recordAttemptFailure := func(syncErr error) (Result, error) {
		st := prevState
		st.LastAttemptedAt = nowMs
		_ = WriteState(paths.SyncStateFile(), st)
		return Result{
			Transport: transport,
			Rev:       localRev,
			Message:   "sync failed; local outbox and snapshot preserved",
		}, syncErr
	}

	ops, err := outbox.ReadAll(paths.OutboxFile())
	if err != nil {
		return recordAttemptFailure(err)
	}

	req := SyncRequest{
		ClientEpoch: localEpoch,
		ClientRev:   localRev,
		Ops:         ops,
	}

	var resp SyncResponse
	switch transport {
	case config.SyncTransportHTTP:
		targetURL := strings.TrimSpace(opts.EnvSyncURL)
		if targetURL == "" {
			targetURL = strings.TrimSpace(cfg.Sync.URL)
		}
		if targetURL == "" {
			return recordAttemptFailure(fmt.Errorf("http sync requires sync.url or H8S_SYNC_URL"))
		}
		token, terr := ResolveSyncToken(paths, cfg, "", "")
		if terr != nil {
			return recordAttemptFailure(terr)
		}
		resp, err = callHTTPSync(ctx, targetURL, token, req, opts.HTTPClient)
		if err != nil {
			return recordAttemptFailure(err)
		}

	case config.SyncTransportSSH:
		sshTarget := strings.TrimSpace(cfg.Sync.SSHTarget)
		if sshTarget == "" {
			return recordAttemptFailure(fmt.Errorf("ssh sync requires sync.ssh_target"))
		}
		remoteCmd := strings.TrimSpace(cfg.Sync.RemoteCommand)
		if remoteCmd == "" {
			remoteCmd = "h8s stdio-sync"
		}
		reqBytes, merr := json.Marshal(req)
		if merr != nil {
			return recordAttemptFailure(merr)
		}
		runner := opts.SSHRunner
		if runner == nil {
			runner = defaultSSHRunner
		}
		respBytes, serr := runner(ctx, sshTarget, remoteCmd, reqBytes)
		if serr != nil {
			return recordAttemptFailure(serr)
		}
		if uerr := json.Unmarshal(bytes.TrimSpace(respBytes), &resp); uerr != nil {
			return recordAttemptFailure(fmt.Errorf("decode ssh stdio-sync response: %w", uerr))
		}

	default:
		return recordAttemptFailure(fmt.Errorf("unsupported remote transport %q", transport))
	}

	// Edge 5-step verified atomic snapshot installation (doc 03 §IV.2.B).
	finalState := prevState
	if resp.HasUpdate {
		if err := installRemoteSnapshot(ctx, paths, localEpoch, localRev, resp); err != nil {
			return recordAttemptFailure(err)
		}
		finalState = SyncState{
			SchemaVersion:   resp.Meta.SchemaVersion,
			Epoch:           resp.Meta.Epoch,
			Rev:             resp.Meta.Rev,
			SHA256:          resp.Meta.SHA256,
			LastSyncedAt:    nowMs,
			LastAttemptedAt: nowMs,
		}
	} else {
		// Monotonic anti-rollback guard even on no-update responses.
		if localEpoch != "" && resp.Meta.Epoch != "" && resp.Meta.Epoch == localEpoch && resp.Meta.Rev < localRev {
			return recordAttemptFailure(fmt.Errorf("remote rev rollback rejected: remote rev %d < local rev %d in epoch %q", resp.Meta.Rev, localRev, localEpoch))
		}
		if !hasPrevState && resp.Meta.Epoch != "" {
			finalState = SyncState{
				SchemaVersion: resp.Meta.SchemaVersion,
				Epoch:         resp.Meta.Epoch,
				Rev:           resp.Meta.Rev,
				SHA256:        resp.Meta.SHA256,
			}
		}
		finalState.LastSyncedAt = nowMs
		finalState.LastAttemptedAt = nowMs
	}

	if err := WriteState(paths.SyncStateFile(), finalState); err != nil {
		return Result{Transport: transport}, err
	}

	// Step 5: Reconcile outbox.jsonl strictly against the INSTALLED $H8S_CACHE_DIR/snapshot.db processed_ops.
	pruned := 0
	remaining := len(ops)
	if _, statErr := os.Stat(paths.SnapshotDB()); statErr == nil {
		processed, perr := readInstalledSnapshotProcessedOps(ctx, paths.SnapshotDB())
		if perr != nil {
			return Result{Transport: transport, Rev: finalState.Rev}, perr
		}
		pruned, remaining, err = outbox.Prune(paths.OutboxLock(), paths.OutboxFile(), processed, func(op outbox.Op, entry outbox.ProcessedEntry) {
			appendRejectLog(paths, op, entry)
		})
		if err != nil {
			return Result{Transport: transport, Rev: finalState.Rev}, err
		}
	}

	return Result{
		Transport:   transport,
		AcceptedOps: resp.AcceptedOps,
		Updated:     resp.HasUpdate,
		Pruned:      pruned,
		Remaining:   remaining,
		Rev:         finalState.Rev,
		Message:     fmt.Sprintf("%s sync completed", transport),
	}, nil
}

// installRemoteSnapshot enforces the 5-step verified atomic install contract:
//  1. Decompress zstd stream into os.CreateTemp(cacheDir, "snapshot-*.db.tmp") (0600)
//  2. Enforce monotonic version anti-rollback (same epoch requires remote.Rev >= localRev; epoch change allows reset)
//  3. Verify SHA-256 == meta.SHA256, schema_version/min_reader_version compatibility, exact 10 contract tables,
//     journal_mode == delete, quick_check == ok, foreign_key_check == 0, and DB meta matching sidecar meta
//  4. fsync temp file and os.Rename(tmpPath, paths.SnapshotDB()).
func installRemoteSnapshot(ctx context.Context, paths config.Paths, localEpoch string, localRev int64, resp SyncResponse) error {
	meta := resp.Meta
	// Step 2 (early check): Monotonic anti-rollback & version compatibility.
	if localEpoch != "" && meta.Epoch == localEpoch && meta.Rev < localRev {
		return fmt.Errorf("snapshot rollback rejected: remote rev %d < local rev %d (epoch=%s)", meta.Rev, localRev, meta.Epoch)
	}
	if meta.SchemaVersion <= 0 || meta.SchemaVersion > schema.SchemaVersion {
		return fmt.Errorf("snapshot schema_version %d unsupported (binary supports <= %d)", meta.SchemaVersion, schema.SchemaVersion)
	}
	if meta.MinReaderVersion > schema.SchemaVersion {
		return fmt.Errorf("snapshot requires reader version >= %d (binary supports %d)", meta.MinReaderVersion, schema.SchemaVersion)
	}
	if strings.TrimSpace(meta.SHA256) == "" {
		return fmt.Errorf("snapshot metadata missing sha256")
	}
	if strings.TrimSpace(resp.SnapshotZstB64) == "" {
		return fmt.Errorf("sync response has_update=true but empty snapshot_zst_b64")
	}

	compressed, err := base64.StdEncoding.DecodeString(resp.SnapshotZstB64)
	if err != nil {
		return fmt.Errorf("decode snapshot_zst_b64: %w", err)
	}

	dec, err := zstd.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return fmt.Errorf("init zstd decoder: %w", err)
	}
	defer dec.Close()

	if err := os.MkdirAll(paths.CacheDir, 0o700); err != nil {
		return fmt.Errorf("mkdir cache dir: %w", err)
	}

	// Step 1: Unique temp file in same directory so immutable=1 open handles are never torn.
	tmp, err := os.CreateTemp(paths.CacheDir, "snapshot-*.db.tmp")
	if err != nil {
		return fmt.Errorf("create temp snapshot: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}

	hasher := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, hasher), dec); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("decompress snapshot zstd: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("fsync temp snapshot: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return err
	}

	// Step 3: Hash + physical 10-table + journal_mode=delete + quick_check=ok + DB meta cross-check.
	gotSHA := hex.EncodeToString(hasher.Sum(nil))
	if !strings.EqualFold(gotSHA, strings.TrimSpace(meta.SHA256)) {
		return fmt.Errorf("snapshot sha256 mismatch: got %s, want %s", gotSHA, meta.SHA256)
	}

	verifiedMeta, err := store.VerifySnapshotFile(ctx, tmpPath)
	if err != nil {
		return fmt.Errorf("verify downloaded snapshot: %w", err)
	}
	if verifiedMeta.Epoch != meta.Epoch || verifiedMeta.Rev != meta.Rev ||
		verifiedMeta.SchemaVersion != meta.SchemaVersion || verifiedMeta.MinReaderVersion != meta.MinReaderVersion {
		return fmt.Errorf("snapshot DB meta (%+v) does not match sidecar meta (%+v)", verifiedMeta, meta)
	}

	// Step 4: Atomic rename into $H8S_CACHE_DIR/snapshot.db.
	if err := os.Rename(tmpPath, paths.SnapshotDB()); err != nil {
		return fmt.Errorf("atomic install snapshot.db: %w", err)
	}
	cleanup = false
	return nil
}

func callHTTPSync(ctx context.Context, rawURL, token string, req SyncRequest, client *http.Client) (SyncResponse, error) {
	endpoint, err := resolveSyncEndpointURL(rawURL)
	if err != nil {
		return SyncResponse{}, err
	}
	reqBytes, err := json.Marshal(req)
	if err != nil {
		return SyncResponse{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(reqBytes))
	if err != nil {
		return SyncResponse{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if token != "" {
		httpReq.Header.Set("Authorization", "Bearer "+token)
	}

	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return SyncResponse{}, fmt.Errorf("http sync %s: %w", endpoint, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSyncResponseBytes))
	if err != nil {
		return SyncResponse{}, fmt.Errorf("read http sync response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(body))
		if len(msg) > 512 {
			msg = msg[:512]
		}
		return SyncResponse{}, fmt.Errorf("http sync returned HTTP %d: %s", resp.StatusCode, msg)
	}
	var out SyncResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return SyncResponse{}, fmt.Errorf("decode http sync response: %w", err)
	}
	return out, nil
}

func resolveSyncEndpointURL(rawURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return "", fmt.Errorf("invalid sync URL %q: %w", rawURL, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("invalid sync URL scheme %q (expected http|https)", u.Scheme)
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = "/v1/sync"
	}
	return u.String(), nil
}
