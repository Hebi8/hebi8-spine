package syncer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/store"
)

// HandleSyncRequest implements Hub-side zero-lock-contention sync ingestion (doc 03 §IV.2.B):
//  1. Validates each incoming op and atomically writes $H8S_DATA_DIR/inbox/<op_id>.json
//     if not already in inbox/ or installed snapshot.db(processed_ops). NEVER acquires compile.lock.
//  2. Reads $H8S_DATA_DIR/snapshots/latest.meta.json; when meta.Epoch != req.ClientEpoch or
//     meta.Rev > req.ClientRev, returns latest.db.zst base64-encoded alongside meta.
func HandleSyncRequest(ctx context.Context, paths config.Paths, req SyncRequest, nowMs int64) (SyncResponse, error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}

	// Optional fast skip of ops already finalized in Hub's read-only snapshot.db (lock-free).
	var alreadyProcessed map[string]outbox.ProcessedEntry
	if _, err := os.Stat(paths.SnapshotDB()); err == nil {
		if m, perr := readInstalledSnapshotProcessedOps(ctx, paths.SnapshotDB()); perr == nil {
			alreadyProcessed = m
		}
	}

	accepted := 0
	for _, op := range req.Ops {
		if err := outbox.ValidateOpID(op.OpID); err != nil {
			continue
		}
		if strings.TrimSpace(op.Kind) == "" {
			continue
		}
		if op.V != 0 && op.V != outbox.EnvelopeVersion {
			continue
		}
		if op.V == 0 {
			op.V = outbox.EnvelopeVersion
		}
		if alreadyProcessed != nil {
			if _, done := alreadyProcessed[op.OpID]; done {
				continue
			}
		}
		written, err := outbox.WriteInboxOp(paths.InboxDir(), op, nowMs)
		if err != nil {
			return SyncResponse{}, fmt.Errorf("write inbox op %q: %w", op.OpID, err)
		}
		if written {
			accepted++
		}
	}

	var meta store.SnapshotMeta
	var zstBytes []byte
	var err error
	matched := false
	for attempt := 0; attempt < 3; attempt++ {
		var ok bool
		meta, ok, err = readLatestSnapshotMeta(paths.LatestSnapshotMeta())
		if err != nil {
			return SyncResponse{}, err
		}
		if !ok {
			return SyncResponse{
				HasUpdate:   false,
				AcceptedOps: accepted,
			}, nil
		}

		needUpdate := meta.Epoch != req.ClientEpoch || meta.Rev > req.ClientRev
		if !needUpdate {
			return SyncResponse{
				Meta:        meta,
				HasUpdate:   false,
				AcceptedOps: accepted,
			}, nil
		}

		zstBytes, err = os.ReadFile(paths.LatestSnapshotZst())
		if err != nil {
			return SyncResponse{}, fmt.Errorf("read latest.db.zst: %w", err)
		}
		// Verify zst uncompressed SHA-256 against meta AND re-check meta to rule out
		// a torn export between latest.db.zst rename and latest.meta.json rename.
		metaAfter, okAfter, errAfter := readLatestSnapshotMeta(paths.LatestSnapshotMeta())
		if errAfter == nil && okAfter &&
			metaAfter.SHA256 == meta.SHA256 && metaAfter.Rev == meta.Rev && metaAfter.Epoch == meta.Epoch &&
			verifyZstSHA256(zstBytes, meta.SHA256) {
			matched = true
			break
		}
	}
	if !matched {
		return SyncResponse{}, fmt.Errorf("snapshot metadata and archive mismatched during sync read")
	}

	return SyncResponse{
		Meta:           meta,
		HasUpdate:      true,
		SnapshotZstB64: base64.StdEncoding.EncodeToString(zstBytes),
		AcceptedOps:    accepted,
	}, nil
}

// ServeStdio handles a single `h8s stdio-sync` JSON request/response exchange on stdin/stdout.
func ServeStdio(ctx context.Context, paths config.Paths, stdin io.Reader, stdout io.Writer) error {
	raw, err := io.ReadAll(io.LimitReader(stdin, maxSyncRequestBytes))
	if err != nil {
		return fmt.Errorf("read stdio-sync request: %w", err)
	}
	var req SyncRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return fmt.Errorf("decode stdio-sync request: %w", err)
	}
	resp, err := HandleSyncRequest(ctx, paths, req, time.Now().UnixMilli())
	if err != nil {
		return err
	}
	enc := json.NewEncoder(stdout)
	return enc.Encode(resp)
}

// ServeHTTPOptions configures `h8s serve-sync`.
type ServeHTTPOptions struct {
	ListenAddr string
	Token      string
	TokenFile  string
}

// NewHTTPHandler builds the standard-library HTTP handler for `h8s serve-sync`:
// - GET /v1/healthz
// - POST /v1/sync (with constant-time Bearer token authentication when token != "")
func NewHTTPHandler(paths config.Paths, token string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/healthz", func(w http.ResponseWriter, r *http.Request) {
		payload := map[string]any{"status": "ok"}
		if meta, ok, err := readLatestSnapshotMeta(paths.LatestSnapshotMeta()); err == nil && ok {
			payload["epoch"] = meta.Epoch
			payload["rev"] = meta.Rev
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(payload)
	})

	mux.HandleFunc("POST /v1/sync", func(w http.ResponseWriter, r *http.Request) {
		if token != "" && !validBearerToken(r.Header.Get("Authorization"), token) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxSyncRequestBytes)
		defer r.Body.Close()

		var req SyncRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
			return
		}
		resp, err := HandleSyncRequest(r.Context(), paths, req, time.Now().UnixMilli())
		if err != nil {
			http.Error(w, "internal error: "+err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	})
	return mux
}

// ServeHTTP starts the standard-library `h8s serve-sync` HTTP server until ctx is cancelled.
// Refuses to bind to any non-loopback address unless a non-empty auth token is configured!
func ServeHTTP(ctx context.Context, paths config.Paths, cfg *config.Config, opts ServeHTTPOptions) error {
	listenAddr := strings.TrimSpace(opts.ListenAddr)
	if listenAddr == "" {
		listenAddr = "127.0.0.1:8789"
	}
	token, err := ResolveSyncToken(paths, cfg, opts.Token, opts.TokenFile)
	if err != nil {
		return err
	}
	if !isLoopbackListenAddr(listenAddr) && token == "" {
		return fmt.Errorf("refusing to bind serve-sync on non-loopback address %q without a non-empty sync token (set H8S_SYNC_TOKEN, --token-file, or %s)", listenAddr, paths.SyncTokenFile())
	}

	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", listenAddr, err)
	}
	srv := &http.Server{
		Handler:           NewHTTPHandler(paths, token),
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		return nil
	case err := <-errCh:
		return err
	}
}

// ResolveSyncToken loads the Bearer token using precedence:
// explicitToken -> explicitTokenFile -> H8S_SYNC_TOKEN -> cfg.Sync.TokenFile -> $H8S_DATA_DIR/secrets/sync.token.
func ResolveSyncToken(paths config.Paths, cfg *config.Config, explicitToken, explicitTokenFile string) (string, error) {
	if t := strings.TrimSpace(explicitToken); t != "" {
		return t, nil
	}
	if tf := strings.TrimSpace(explicitTokenFile); tf != "" {
		b, err := os.ReadFile(config.ExpandHome(tf))
		if err != nil {
			return "", fmt.Errorf("read --token-file %s: %w", tf, err)
		}
		return strings.TrimSpace(string(b)), nil
	}
	if t := strings.TrimSpace(os.Getenv("H8S_SYNC_TOKEN")); t != "" {
		return t, nil
	}
	if cfg != nil && strings.TrimSpace(cfg.Sync.TokenFile) != "" {
		if b, err := os.ReadFile(config.ExpandHome(cfg.Sync.TokenFile)); err == nil {
			if t := strings.TrimSpace(string(b)); t != "" {
				return t, nil
			}
		}
	}
	if b, err := os.ReadFile(paths.SyncTokenFile()); err == nil {
		return strings.TrimSpace(string(b)), nil
	}
	return "", nil
}

func validBearerToken(authHeader, expected string) bool {
	if expected == "" {
		return true
	}
	const prefix = "Bearer "
	if !strings.HasPrefix(authHeader, prefix) {
		return false
	}
	got := strings.TrimSpace(authHeader[len(prefix):])
	return subtle.ConstantTimeCompare([]byte(got), []byte(expected)) == 1
}

func isLoopbackListenAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	host = strings.Trim(strings.TrimSpace(host), "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func readLatestSnapshotMeta(path string) (store.SnapshotMeta, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return store.SnapshotMeta{}, false, nil
		}
		return store.SnapshotMeta{}, false, fmt.Errorf("read latest.meta.json: %w", err)
	}
	var meta store.SnapshotMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return store.SnapshotMeta{}, false, fmt.Errorf("decode latest.meta.json: %w", err)
	}
	return meta, true, nil
}

func verifyZstSHA256(zstBytes []byte, wantSHA string) bool {
	wantSHA = strings.TrimSpace(wantSHA)
	if wantSHA == "" {
		return false
	}
	dec, err := zstd.NewReader(bytes.NewReader(zstBytes))
	if err != nil {
		return false
	}
	defer dec.Close()
	hasher := sha256.New()
	if _, err := io.Copy(hasher, dec); err != nil {
		return false
	}
	return strings.EqualFold(hex.EncodeToString(hasher.Sum(nil)), wantSHA)
}
