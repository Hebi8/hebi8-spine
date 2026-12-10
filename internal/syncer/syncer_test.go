package syncer_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/store"
	"github.com/Hebi8/hebi8-spine/internal/syncer"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

func TestLocalSyncHealsStaleSnapshotBeforePruningOutbox(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	paths := config.Paths{
		ConfigDir: filepath.Join(base, "config"),
		DataDir:   filepath.Join(base, "data"),
		CacheDir:  filepath.Join(base, "cache"),
	}
	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.Topology = config.TopologyLocal
	cfg.Sync.Transport = config.SyncTransportLocal

	nowMs := time.Now().UnixMilli()

	// 1. Initialize spine.db and export rev=1 snapshot.db.
	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Init(ctx, cfg, "", nowMs); err != nil {
		t.Fatal(err)
	}
	meta1, err := w.ExportSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if meta1.Rev != 1 {
		t.Fatalf("expected initial rev=1, got %d", meta1.Rev)
	}

	// 2. Append handoff op to outbox.jsonl, then simulate a crash AFTER ApplyOutboxOps commits
	// to spine.db (rev=2 + processed_ops written in spine.db) BEFORE ExportSnapshot refreshes snapshot.db!
	payload, err := outbox.MarshalPayload(outbox.HandoffPayload{
		WorkKey: "wk:heal-gap", Scope: "repo:acme/sync-bus", Domain: "work",
		NodeID: "desk", Actor: "human", Summary: "崩溃恢复自愈验证", NextStep: "核对零空洞",
		Anchor: "cli://desk@t1796382000010", UpdatedAt: nowMs, Status: "open",
	})
	if err != nil {
		t.Fatal(err)
	}
	op := outbox.Op{
		V: 1, OpID: "op_heal_gap_1", Kind: outbox.KindHandoff, Origin: outbox.OriginCLI,
		NodeID: "desk", CreatedAt: nowMs, Payload: payload,
	}
	if err := outbox.Append(paths.OutboxLock(), paths.OutboxFile(), op, true); err != nil {
		t.Fatal(err)
	}

	ops, err := outbox.ReadAll(paths.OutboxFile())
	if err != nil {
		t.Fatal(err)
	}
	sum, err := w.ApplyOutboxOps(ctx, cfg, ops, nowMs+1)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Applied != 1 || sum.NewRev != 2 {
		t.Fatalf("expected ApplyOutboxOps applied=1 rev=2, got %+v", sum)
	}
	// Intentionally DO NOT call w.ExportSnapshot(ctx): snapshot.db stays stale at rev=1!
	_ = w.Close()

	// Verify open sees wk:heal-gap from outbox while snapshot.db is still at rev=1.
	reader := spine.NewReader(paths, cfg)
	defer reader.Close()
	stBefore, err := reader.LoadState(ctx, nowMs+2)
	if err != nil {
		t.Fatal(err)
	}
	if stBefore.Rev != 1 || stBefore.PendingOutboxCount != 1 {
		t.Fatalf("expected stale rev=1 with 1 pending outbox before sync, got rev=%d pending=%d", stBefore.Rev, stBefore.PendingOutboxCount)
	}

	// 3. Run local sync: ApplyOutboxOps skips op_heal_gap_1 (already in spine.db processed_ops),
	// BUT syncer detects snapshot.db(rev=1) < spine.db(rev=2), auto-exports rev=2 snapshot.db,
	// reads processed_ops strictly from installed snapshot.db, and only then prunes outbox.jsonl!
	res, err := syncer.Run(ctx, paths, cfg, "")
	if err != nil {
		t.Fatalf("syncer.Run: %v", err)
	}
	if res.Rev != 2 || res.Pruned != 1 || res.Remaining != 0 {
		t.Fatalf("expected healed rev=2 pruned=1 remaining=0, got %+v", res)
	}

	// Verify open now reads wk:heal-gap purely from rev=2 snapshot.db with 0 pending outbox (zero sync hole!).
	stAfter, err := reader.LoadState(ctx, nowMs+3)
	if err != nil {
		t.Fatal(err)
	}
	if stAfter.Rev != 2 || stAfter.PendingOutboxCount != 0 {
		t.Fatalf("expected rev=2 pending=0 after heal sync, got rev=%d pending=%d", stAfter.Rev, stAfter.PendingOutboxCount)
	}
	found := false
	for _, ow := range stAfter.OpenWorks {
		if ow.WorkKey == "wk:heal-gap" {
			found = true
		}
	}
	if !found {
		t.Fatalf("wk:heal-gap missing from healed rev=2 snapshot.db!")
	}
}
