package spinetest

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/store"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

// DefaultNowMs is a fixed deterministic timestamp (2026-12-04T20:00:00Z) for repeatable tests.
const DefaultNowMs = int64(1796400000000)

// Env holds an isolated filesystem, deterministic Config, and SQLite helpers without mutating process env.
type Env struct {
	TB       testing.TB
	Root     string
	Paths    config.Paths
	Config   *config.Config
	NowMs    int64
	RootText string
	profile  string
	nodeID   string
	nodeName string
}

// Option customizes a test Env before directories and defaults are finalized.
type Option func(*Env)

// WithProfile selects the preset profile ("companion", "craft", "custom") used for DefaultConfig.
func WithProfile(profile string) Option {
	return func(e *Env) { e.profile = profile }
}

// WithNowMs overrides the initial timestamp used when auto-initializing spine.db.
func WithNowMs(nowMs int64) Option {
	return func(e *Env) { e.NowMs = nowMs }
}

// WithRoot sets the initial root.md text written when spine.db is initialized.
func WithRoot(rootText string) Option {
	return func(e *Env) { e.RootText = rootText }
}

// WithNode overrides NodeID and NodeName on the generated Config.
func WithNode(nodeID, nodeName string) Option {
	return func(e *Env) {
		e.nodeID = nodeID
		e.nodeName = nodeName
		if e.Config != nil {
			e.Config.NodeID = nodeID
			e.Config.NodeName = nodeName
		}
	}
}

// NewEnv constructs a parallel-safe isolated workspace (zero t.Setenv calls) with symlink-normalized paths.
func NewEnv(tb testing.TB, opts ...Option) *Env {
	tb.Helper()
	raw := tb.TempDir()
	root := raw
	if resolved, err := filepath.EvalSymlinks(raw); err == nil && resolved != "" {
		root = resolved
	}

	e := &Env{
		TB:       tb,
		Root:     root,
		NowMs:    DefaultNowMs,
		profile:  config.ProfileCompanion,
		nodeID:   "abcdef0123456789",
		nodeName: "desk",
		Paths: config.Paths{
			ConfigDir: filepath.Join(root, "config"),
			DataDir:   filepath.Join(root, "data"),
			CacheDir:  filepath.Join(root, "cache"),
		},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}
	if err := e.Paths.EnsureDirs(); err != nil {
		tb.Fatalf("spinetest EnsureDirs: %v", err)
	}
	cfg := config.DefaultConfig(e.profile)
	cfg.Timezone = "UTC"
	cfg.NodeID = e.nodeID
	cfg.NodeName = e.nodeName
	cfg.Sync.Transport = config.SyncTransportNone
	cfg.Source.QuietWindowMin = 45
	cfg.Source.ControlSock = filepath.Join(root, "no-h8c.sock")
	e.Config = cfg
	return e
}

// WithWriter opens spine.db under compile.lock, auto-initializes schema if empty, runs fn, and closes cleanly.
func (e *Env) WithWriter(fn func(w *store.Writer)) {
	e.TB.Helper()
	ctx := e.TB.Context()
	w, err := store.OpenWriter(ctx, e.Paths)
	if err != nil {
		e.TB.Fatalf("spinetest OpenWriter: %v", err)
	}
	defer func() {
		if cerr := w.Close(); cerr != nil {
			e.TB.Fatalf("spinetest Close writer: %v", cerr)
		}
	}()
	initOK, err := w.IsInitialized(ctx)
	if err != nil {
		e.TB.Fatalf("spinetest IsInitialized: %v", err)
	}
	if !initOK {
		if err := w.Init(ctx, e.Config, e.RootText, e.NowMs); err != nil {
			e.TB.Fatalf("spinetest Init: %v", err)
		}
	}
	if fn != nil {
		fn(w)
	}
}

// Seed runs fn inside a single SQLite write transaction on an initialized spine.db.
func (e *Env) Seed(fn func(tx *sql.Tx)) {
	e.TB.Helper()
	e.WithWriter(func(w *store.Writer) {
		if fn == nil {
			return
		}
		tx, err := w.DB().BeginTx(e.TB.Context(), nil)
		if err != nil {
			e.TB.Fatalf("spinetest BeginTx: %v", err)
		}
		defer tx.Rollback()
		fn(tx)
		if err := tx.Commit(); err != nil {
			e.TB.Fatalf("spinetest Commit: %v", err)
		}
	})
}

// SeedAndExport runs fn inside a write transaction (if non-nil) and immediately publishes snapshot.db.
func (e *Env) SeedAndExport(fn func(tx *sql.Tx)) store.SnapshotMeta {
	e.TB.Helper()
	var meta store.SnapshotMeta
	e.WithWriter(func(w *store.Writer) {
		if fn != nil {
			tx, err := w.DB().BeginTx(e.TB.Context(), nil)
			if err != nil {
				e.TB.Fatalf("spinetest BeginTx: %v", err)
			}
			defer tx.Rollback()
			fn(tx)
			if err := tx.Commit(); err != nil {
				e.TB.Fatalf("spinetest Commit: %v", err)
			}
		}
		var err error
		meta, err = w.ExportSnapshot(e.TB.Context())
		if err != nil {
			e.TB.Fatalf("spinetest ExportSnapshot: %v", err)
		}
	})
	return meta
}

// Reader opens a read-only spine.Reader bound to Env.Paths and Env.Config and closes it during test cleanup.
func (e *Env) Reader() *spine.Reader {
	e.TB.Helper()
	r := spine.NewReader(e.Paths, e.Config)
	e.TB.Cleanup(func() { _ = r.Close() })
	return r
}

// MakeGitRepo creates a minimal .git/config directory under Root/relDir and returns its directory path.
// Pass an empty remoteSlug to create a local-only repository without an origin remote.
func (e *Env) MakeGitRepo(relDir, remoteSlug string) string {
	e.TB.Helper()
	dir := filepath.Join(e.Root, relDir)
	gitDir := filepath.Join(dir, ".git")
	if err := os.MkdirAll(gitDir, 0o700); err != nil {
		e.TB.Fatalf("spinetest MkdirAll %s: %v", gitDir, err)
	}
	cfgText := "[core]\n\trepositoryformatversion = 0\n"
	if remoteSlug != "" {
		cfgText += "[remote \"origin\"]\n\turl = git@github.com:" + remoteSlug + ".git\n"
	}
	if err := os.WriteFile(filepath.Join(gitDir, "config"), []byte(cfgText), 0o600); err != nil {
		e.TB.Fatalf("spinetest WriteFile git config: %v", err)
	}
	return dir
}
