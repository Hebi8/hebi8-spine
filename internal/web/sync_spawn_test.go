package web

import (
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/store"
	"github.com/Hebi8/hebi8-spine/internal/syncer"
)

func TestWebRemoteSyncSpawnRespectsTransportAndIsolation(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("HEBI8XC_DIR", filepath.Join(dir, "external"))
	t.Setenv("H8S_SYNC_URL", "")

	paths := config.Paths{
		ConfigDir: filepath.Join(dir, "config"),
		DataDir:   filepath.Join(dir, "data"),
		CacheDir:  filepath.Join(dir, "cache"),
	}
	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.NodeID, cfg.NodeName = "test-edge", "test-edge"

	nowMs := time.Now().UnixMilli()
	propCreated := nowMs - 60000

	w, err := store.OpenWriter(t.Context(), paths)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Init(t.Context(), cfg, "起点", nowMs-120000); err != nil {
		t.Fatal(err)
	}
	tx, err := w.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if _, err := store.InsertProposal(t.Context(), tx, cfg, store.ProposalInput{
			ID:        fmt.Sprintf("prop_web_sync_%d", i+1),
			Domain:    "work",
			Kind:      "manual_tune",
			Reason:    "stable_pattern",
			TargetKey: fmt.Sprintf("cfg:item-%d", i+1),
			Summary:   "测试网页端后台同步触发",
			Anchors:   []string{"cli://desk@t1797000000000"},
			CreatedAt: propCreated,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	initSnap, err := w.ExportSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_ = w.Close()

	if err := config.Save(paths.ConfigFile(), cfg); err != nil {
		t.Fatal(err)
	}
	token, err := PairingToken(paths.WebTokenFile())
	if err != nil {
		t.Fatal(err)
	}

	var spawned atomic.Int32
	ts := httptest.NewUnstartedServer(nil)
	s := newServer(paths, cfg, ts.Listener.Addr().String(), token)
	s.getenv = func(string) string { return "" }
	s.spawnSyncFn = func() error {
		spawned.Add(1)
		// Simulate the exact child `h8s sync --quiet --remote-only` reloading config.json from disk!
		diskCfg, lerr := config.Load(paths.ConfigFile())
		if lerr != nil {
			return lerr
		}
		_, rerr := syncer.RunWithOptions(t.Context(), paths, diskCfg, syncer.RunOptions{
			Quiet:      true,
			RemoteOnly: true,
		})
		return rerr
	}
	ts.Config.Handler = s
	ts.Start()
	t.Cleanup(func() { ts.Close(); s.reader.Close() })
	f := fixture{ts, cfg, paths, token}

	// 1. Under TopologyLocal (SyncTransportLocal), web endpoints must NEVER spawn sync (preserving single-writer spine.db isolation).
	f.request(t, "GET", "open", "", 200)
	f.request(t, "PUT", "core", `{"target_file":"self.md","content":"本地拓扑不触发后台写库同步"}`, 200)
	f.request(t, "POST", "proposals/verdict", fmt.Sprintf(`{"target_id":"prop_web_sync_1","expected_created_at":%d,"verdict":"reject","reason":"本地模式校验"}`, propCreated), 200)
	if got := spawned.Load(); got != 0 {
		t.Fatalf("expected 0 background sync spawns on local transport, got %d", got)
	}

	// 2. Switch cached server config to hub-edge remote HTTP transport while config.json on disk is STILL TopologyLocal / SyncTransportLocal!
	// Even when the web handler spawns `h8s sync --quiet --remote-only`, the child reloads disk config (`local`)
	// and RemoteOnly MUST refuse to touch local spine.db or prune outbox.jsonl!
	s.mu.Lock()
	remoteCfg := *s.cfg
	remoteCfg.Topology = config.TopologyHubEdge
	remoteCfg.Sync.Transport = config.SyncTransportHTTP
	remoteCfg.Sync.URL = "https://hub.example.invalid"
	s.cfg = &remoteCfg
	s.mu.Unlock()

	f.request(t, "GET", "open", "", 200)
	if got := spawned.Load(); got != 1 {
		t.Fatalf("expected 1 background sync spawn on stale remote open, got %d", got)
	}

	// Fresh sync.state.json (<= 5m) must NOT spawn redundant sync on GET /api/v1/open.
	freshNow := time.Now().UnixMilli()
	if err := syncer.WriteState(paths.SyncStateFile(), syncer.SyncState{
		LastSyncedAt:    freshNow,
		LastAttemptedAt: freshNow,
	}); err != nil {
		t.Fatal(err)
	}
	f.request(t, "GET", "open", "", 200)
	if got := spawned.Load(); got != 1 {
		t.Fatalf("expected fresh sync.state.json to suppress open sync spawn, got %d", got)
	}

	// Immediate writes (PUT /api/v1/core and POST /api/v1/proposals/verdict) MUST spawn even when sync.state.json is fresh,
	// AND because disk config is local, RemoteOnly must keep spine.db untouched and outbox.jsonl queued!
	f.request(t, "PUT", "core", `{"target_file":"counterpart.md","content":"远程边缘节点修改心核立即推送同步"}`, 200)
	if got := spawned.Load(); got != 2 {
		t.Fatalf("expected core edit to trigger immediate remote sync (2), got %d", got)
	}
	f.request(t, "POST", "proposals/verdict", fmt.Sprintf(`{"target_id":"prop_web_sync_2","expected_created_at":%d,"verdict":"approve","reason":"远程边缘节点裁决立即同步"}`, propCreated), 200)
	if got := spawned.Load(); got != 3 {
		t.Fatalf("expected proposal verdict to trigger immediate remote sync (3), got %d", got)
	}

	installedSnap, err := store.VerifySnapshotFile(t.Context(), paths.SnapshotDB())
	if err != nil {
		t.Fatal(err)
	}
	if installedSnap.Rev != initSnap.Rev {
		t.Fatalf("expected RemoteOnly sync child not to mutate local spine.db/snapshot.db (init rev=%d, got rev=%d)", initSnap.Rev, installedSnap.Rev)
	}
	pendingOps, err := outbox.ReadAll(paths.OutboxFile())
	if err != nil {
		t.Fatal(err)
	}
	if len(pendingOps) < 4 {
		t.Fatalf("expected queued web ops to remain in outbox.jsonl when disk config is local under --remote-only, got %d ops", len(pendingOps))
	}
}
