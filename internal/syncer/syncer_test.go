package syncer_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/compile"
	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/spinetest"
	"github.com/Hebi8/hebi8-spine/internal/store"
	"github.com/Hebi8/hebi8-spine/internal/syncer"
)

func TestLocalSyncHealsStaleSnapshotBeforePruningOutbox(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	nowMs := time.Now().UnixMilli()
	env := spinetest.NewEnv(t, spinetest.WithNowMs(nowMs))
	env.Config.Topology = config.TopologyLocal
	env.Config.Sync.Transport = config.SyncTransportLocal

	// 1. Initialize spine.db and export rev=1 snapshot.db.
	meta1 := env.SeedAndExport(nil)
	if meta1.Rev != 1 {
		t.Fatalf("expected initial rev=1, got %d", meta1.Rev)
	}

	// 2. Append handoff op to outbox.jsonl, simulate crash after ApplyOutboxOps before ExportSnapshot.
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
	if err := outbox.Append(env.Paths.OutboxLock(), env.Paths.OutboxFile(), op, true); err != nil {
		t.Fatal(err)
	}

	ops, err := outbox.ReadAll(env.Paths.OutboxFile())
	if err != nil {
		t.Fatal(err)
	}
	env.WithWriter(func(w *store.Writer) {
		sum, err := w.ApplyOutboxOps(ctx, env.Config, ops, nowMs+1)
		if err != nil {
			t.Fatal(err)
		}
		if sum.Applied != 1 || sum.NewRev != 2 {
			t.Fatalf("expected ApplyOutboxOps applied=1 rev=2, got %+v", sum)
		}
	})

	reader := env.Reader()
	stBefore, err := reader.LoadState(ctx, nowMs+2)
	if err != nil {
		t.Fatal(err)
	}
	if stBefore.Rev != 1 || stBefore.PendingOutboxCount != 1 {
		t.Fatalf("expected stale rev=1 with 1 pending outbox before sync, got rev=%d pending=%d", stBefore.Rev, stBefore.PendingOutboxCount)
	}

	// 3. Run local sync: detects snapshot lag, auto-exports rev=2, reconciles outbox.jsonl.
	res, err := syncer.Run(ctx, env.Paths, env.Config, "")
	if err != nil {
		t.Fatalf("syncer.Run: %v", err)
	}
	if res.Rev != 2 || res.Pruned != 1 || res.Remaining != 0 {
		t.Fatalf("expected healed rev=2 pruned=1 remaining=0, got %+v", res)
	}

	stAfter, err := reader.LoadState(ctx, nowMs+3)
	if err != nil {
		t.Fatal(err)
	}
	if stAfter.Rev != 2 || stAfter.PendingOutboxCount != 0 {
		t.Fatalf("expected rev=2 pending=0 after heal sync, got rev=%d pending=%d", stAfter.Rev, stAfter.PendingOutboxCount)
	}
}

func TestEndToEndHubHTTPAndEdgeSyncWithOverrideReconcileAndBackoff(t *testing.T) {
	ctx := t.Context()
	nowMs := int64(1796410000000)

	hub := spinetest.NewEnv(t, spinetest.WithRoot("跨机同步单写者起点。"), spinetest.WithNowMs(nowMs))
	hub.Config.Topology = config.TopologyHubEdge

	// Edge configured with transport="none" (isolated passive node), overridden via H8S_SYNC_URL.
	edge := spinetest.NewEnv(t, spinetest.WithNowMs(nowMs))
	edge.Config.Topology = config.TopologyHubEdge
	edge.Config.Sync.Transport = config.SyncTransportNone

	// 1. Initialize Hub spine.db and export initial rev=1 snapshot.
	hub.SeedAndExport(nil)

	// 2. Start Hub serve-sync HTTP server with Bearer token auth.
	const syncToken = "super-secret-sync-token-12345"
	if err := os.WriteFile(edge.Paths.SyncTokenFile(), []byte(syncToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("H8S_SYNC_TOKEN", "")
	srv := httptest.NewServer(syncer.NewHTTPHandler(hub.Paths, syncToken))
	defer srv.Close()

	// Verify /v1/healthz returns 200 OK.
	hResp, err := http.Get(srv.URL + "/v1/healthz")
	if err != nil || hResp.StatusCode != http.StatusOK {
		t.Fatalf("healthz failed: resp=%v err=%v", hResp, err)
	}
	_ = hResp.Body.Close()

	// Verify unauthorized request is rejected (401).
	unauthReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/sync", strings.NewReader(`{}`))
	unauthResp, err := http.DefaultClient.Do(unauthReq)
	if err != nil || unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got resp=%v err=%v", unauthResp, err)
	}
	_ = unauthResp.Body.Close()

	// Verify non-loopback ServeHTTP without token refuses to start.
	if err := syncer.ServeHTTP(ctx, hub.Paths, hub.Config, syncer.ServeHTTPOptions{ListenAddr: "0.0.0.0:19999"}); err == nil {
		t.Fatalf("expected ServeHTTP on 0.0.0.0 without token to refuse starting")
	}

	// 3. Edge appends 2 ops: 1 valid CLI rule + 1 poison CLI rule (contains secret -> will be rejected by Hub Stage 0).
	goodPayload, _ := outbox.MarshalPayload(outbox.RulePayload{
		SlotKey: "pref:edge-sync", Domain: "work", Category: "preference", ScopeFilter: "*",
		Statement: "边缘提交偏好", AuthorityAnchor: "cli://laptop@t1796410000100", DecidedAt: nowMs + 100,
	})
	goodOp := outbox.Op{
		V: 1, OpID: "op_edge_good", Kind: outbox.KindRule, Origin: outbox.OriginCLI,
		NodeID: "edge01", CreatedAt: nowMs + 100, Payload: goodPayload,
	}
	poisonPayload, _ := outbox.MarshalPayload(outbox.RulePayload{
		SlotKey: "pref:poison-op", Domain: "work", Category: "preference", ScopeFilter: "*",
		Statement: "包含密钥 sk-" + "1234567890abcdefghijklmnop 的毒操作", AuthorityAnchor: "cli://laptop@t1796410000200", DecidedAt: nowMs + 200,
	})
	poisonOp := outbox.Op{
		V: 1, OpID: "op_edge_poison", Kind: outbox.KindRule, Origin: outbox.OriginCLI,
		NodeID: "edge01", CreatedAt: nowMs + 200, Payload: poisonPayload,
	}
	if err := outbox.Append(edge.Paths.OutboxLock(), edge.Paths.OutboxFile(), goodOp, true); err != nil {
		t.Fatal(err)
	}
	if err := outbox.Append(edge.Paths.OutboxLock(), edge.Paths.OutboxFile(), poisonOp, true); err != nil {
		t.Fatal(err)
	}

	// 4. First Edge sync (transport="none" overridden via EnvSyncURL):
	//    uploads both ops, downloads & verifies rev=1 snapshot.db, keeps ops until compiled.
	res1, err := syncer.RunWithOptions(ctx, edge.Paths, edge.Config, syncer.RunOptions{
		EnvSyncURL: srv.URL,
		NowMs:      nowMs + 500,
	})
	if err != nil {
		t.Fatalf("edge sync 1: %v", err)
	}
	if res1.Transport != config.SyncTransportHTTP || !res1.Updated || res1.AcceptedOps != 2 || res1.Pruned != 0 || res1.Remaining != 2 || res1.Rev != 1 {
		t.Fatalf("unexpected edge sync 1 result: %+v", res1)
	}

	// 5. Hub runs Stage 0 compile: applies op_edge_good, rejects op_edge_poison, exports rev=2 snapshot.
	cRes, err := compile.Run(ctx, hub.Paths, hub.Config, compile.Options{Stage0Only: true, NowMs: nowMs + 1000})
	if err != nil {
		t.Fatalf("hub compile stage0: %v", err)
	}
	if cRes.Stage0Applied != 1 || cRes.Stage0Rejected != 1 || cRes.NewRev != 2 {
		t.Fatalf("unexpected hub compile result: %+v", cRes)
	}

	// 6. Second Edge sync: downloads rev=2 snapshot.db, verifies all 5 steps, prunes both applied & rejected ops.
	res2, err := syncer.RunWithOptions(ctx, edge.Paths, edge.Config, syncer.RunOptions{
		EnvSyncURL: srv.URL,
		NowMs:      nowMs + 2000,
	})
	if err != nil {
		t.Fatalf("edge sync 2: %v", err)
	}
	if !res2.Updated || res2.Rev != 2 || res2.Pruned != 2 || res2.Remaining != 0 {
		t.Fatalf("unexpected edge sync 2 result: %+v", res2)
	}

	// Verify Edge reader sees pref:edge-sync in installed snapshot.db with 0 pending outbox.
	st, err := edge.Reader().LoadState(ctx, nowMs+3000)
	if err != nil {
		t.Fatal(err)
	}
	if st.Rev != 2 || st.PendingOutboxCount != 0 || len(st.SlotRules) != 1 || st.SlotRules[0].SlotKey != "pref:edge-sync" {
		t.Fatalf("unexpected edge state after sync 2: rev=%d pending=%d rules=%+v", st.Rev, st.PendingOutboxCount, st.SlotRules)
	}

	// 7. Test failure preserves outbox & old snapshot.db and triggers 2m quiet backoff.
	if err := outbox.Append(edge.Paths.OutboxLock(), edge.Paths.OutboxFile(), outbox.Op{
		V: 1, OpID: "op_offline_keep", Kind: outbox.KindHandoff, Origin: outbox.OriginCLI,
		NodeID: "edge01", CreatedAt: nowMs + 4000, Payload: json.RawMessage(`{}`),
	}, true); err != nil {
		t.Fatal(err)
	}
	badURL := "http://127.0.0.1:1"
	if _, err := syncer.RunWithOptions(ctx, edge.Paths, edge.Config, syncer.RunOptions{
		EnvSyncURL: badURL,
		Quiet:      true,
		NowMs:      nowMs + 5000,
	}); err == nil {
		t.Fatalf("expected failure against closed port")
	}
	keptOps, _ := outbox.ReadAll(edge.Paths.OutboxFile())
	if len(keptOps) != 1 || keptOps[0].OpID != "op_offline_keep" {
		t.Fatalf("failed sync clobbered outbox: %+v", keptOps)
	}
	backRes, err := syncer.RunWithOptions(ctx, edge.Paths, edge.Config, syncer.RunOptions{
		EnvSyncURL: badURL,
		Quiet:      true,
		NowMs:      nowMs + 5000 + 30_000, // only 30s later (< 2m)
	})
	if err != nil || !backRes.BackedOff {
		t.Fatalf("expected quiet 2m backoff, got res=%+v err=%v", backRes, err)
	}
}

func TestStdioSyncAndEdgeFiveStepVerificationGuards(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	nowMs := int64(1796420000000)

	hub := spinetest.NewEnv(t, spinetest.WithNowMs(nowMs))
	edge := spinetest.NewEnv(t, spinetest.WithNowMs(nowMs))
	edge.Config.Topology = config.TopologyHubEdge
	edge.Config.Sync.Transport = config.SyncTransportSSH
	edge.Config.Sync.SSHTarget = "hub-box"
	edge.Config.Sync.RemoteCommand = "h8s stdio-sync"

	// Init Hub at rev=1, capture archive, then bump to rev=2.
	meta1 := hub.SeedAndExport(nil)
	zstRev1, err := os.ReadFile(hub.Paths.LatestSnapshotZst())
	if err != nil {
		t.Fatal(err)
	}
	meta2 := hub.SeedAndExport(func(tx *sql.Tx) {
		if _, err := store.BumpRev(ctx, tx); err != nil {
			t.Fatal(err)
		}
	})

	// 1. Edge syncs over SSH -> ServeStdio in-process runner -> installs rev=2.
	res, err := syncer.RunWithOptions(ctx, edge.Paths, edge.Config, syncer.RunOptions{
		NowMs: nowMs + 1000,
		SSHRunner: func(ctx context.Context, sshTarget, remoteCommand string, reqJSON []byte) ([]byte, error) {
			if sshTarget != "hub-box" || remoteCommand != "h8s stdio-sync" {
				t.Errorf("unexpected ssh args: target=%q cmd=%q", sshTarget, remoteCommand)
			}
			var out bytes.Buffer
			if err := syncer.ServeStdio(ctx, hub.Paths, bytes.NewReader(reqJSON), &out); err != nil {
				return nil, err
			}
			return out.Bytes(), nil
		},
	})
	if err != nil {
		t.Fatalf("ssh stdio-sync: %v", err)
	}
	if !res.Updated || res.Rev != meta2.Rev {
		t.Fatalf("expected updated rev=%d, got %+v", meta2.Rev, res)
	}

	// 2. Rollback attack (same epoch, older rev=1 < local rev=2) must be rejected and preserve rev=2.
	_, err = syncer.RunWithOptions(ctx, edge.Paths, edge.Config, syncer.RunOptions{
		NowMs: nowMs + 2000,
		SSHRunner: func(ctx context.Context, sshTarget, remoteCommand string, reqJSON []byte) ([]byte, error) {
			return json.Marshal(syncer.SyncResponse{
				Meta:           meta1,
				HasUpdate:      true,
				SnapshotZstB64: base64.StdEncoding.EncodeToString(zstRev1),
			})
		},
	})
	if err == nil || !strings.Contains(err.Error(), "rollback rejected") {
		t.Fatalf("expected rollback rejection error, got: %v", err)
	}

	// 3. Tampered SHA-256 must be rejected and preserve rev=2.
	badMeta := meta2
	badMeta.Rev = 99
	badMeta.SHA256 = strings.Repeat("0", 64)
	_, err = syncer.RunWithOptions(ctx, edge.Paths, edge.Config, syncer.RunOptions{
		NowMs: nowMs + 3000,
		SSHRunner: func(ctx context.Context, sshTarget, remoteCommand string, reqJSON []byte) ([]byte, error) {
			return json.Marshal(syncer.SyncResponse{
				Meta:           badMeta,
				HasUpdate:      true,
				SnapshotZstB64: base64.StdEncoding.EncodeToString(zstRev1),
			})
		},
	})
	if err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("expected sha256 mismatch rejection, got: %v", err)
	}

	// Verify installed snapshot.db is still intact at rev=2.
	verified, err := store.VerifySnapshotFile(ctx, edge.Paths.SnapshotDB())
	if err != nil || verified.Rev != meta2.Rev {
		t.Fatalf("edge snapshot.db corrupted after rejected attacks: meta=%+v err=%v", verified, err)
	}
}

func TestLocalSyncAppliesLateSessionBindCorrectionAndGuardsStaleBoundAt(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	nowMs := int64(1796430000000)

	env := spinetest.NewEnv(t, spinetest.WithNowMs(nowMs-10000))
	env.Config.Topology = config.TopologyLocal
	env.Config.Sync.Transport = config.SyncTransportLocal

	// 1. Seed spine.db with a fallback worker episode, note, and open_work (no session_bindings yet).
	var noteID string
	env.SeedAndExport(func(tx *sql.Tx) {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO episodes (source_id, node_id, session_key, first_seq, last_seq, first_msg_id, last_msg_id, last_msg_time, content_rev, prefix_hash, scope, domain, mode, status, retry_count, tool_calls, has_human_redirect, occurred_at, updated_at)
VALUES ('h8c', 'nloc', 'claude-code:local-rebind', 0, 1, 1, 2, ?, 1, 'ph1', 'workspace:general', 'life', 'worker', 'compiled', 0, 0, 0, ?, ?);`,
			nowMs-5000, nowMs-5000, nowMs-5000); err != nil {
			t.Fatal(err)
		}
		var err error
		noteID, err = store.InsertEventNote(ctx, tx, env.Config, store.EventNoteInput{
			OccurredAt: nowMs - 5000, Scope: "workspace:general", Domain: "life", Kind: "decision",
			StatusTag: "decided", ActorKind: "human", Title: "本地兜底便签", Decision: "将在本地同步晚到绑定后撤回",
			Anchors: []string{"h8c://desk/claude-code:local-rebind#id1"}, AuthorityAnchor: "h8c://desk/claude-code:local-rebind#id1",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertOpenWork(ctx, tx, env.Config, store.OpenWorkInput{
			WorkKey: "wk:local-rebind", Scope: "workspace:general", Domain: "life", NodeID: "desk",
			Actor: "human", Summary: "交接项", Anchor: "h8c://desk/claude-code:local-rebind#id2", UpdatedAt: nowMs - 4000, Status: "open",
		}); err != nil {
			t.Fatal(err)
		}
	})

	// 2. Append authoritative session_bind (upgrade fallback worker -> interactive + repo/work) at bound_at=nowMs-1000,
	//    followed by a stale out-of-order session_bind (persona_mode="off", bound_at=nowMs-9000) which must not redact.
	authPayload, _ := outbox.MarshalPayload(outbox.SessionBindPayload{
		NodeID: "nloc", NodeName: "desk", SessionKey: "claude-code:local-rebind",
		Host: "claude", Scope: "repo:acme/sync-bus", Domain: "work", PersonaMode: "interactive", BoundAt: nowMs - 1000,
	})
	staleOffPayload, _ := outbox.MarshalPayload(outbox.SessionBindPayload{
		NodeID: "nloc", NodeName: "desk", SessionKey: "claude-code:local-rebind",
		Host: "claude", Scope: "workspace:general", Domain: "life", PersonaMode: "off", BoundAt: nowMs - 9000,
	})
	if err := outbox.Append(env.Paths.OutboxLock(), env.Paths.OutboxFile(), outbox.Op{
		V: 1, OpID: "op_local_rebind_1", Kind: outbox.KindSessionBind, Origin: outbox.OriginHook,
		NodeID: "nloc", SessionKey: "claude-code:local-rebind", CreatedAt: nowMs - 1000, Payload: authPayload,
	}, true); err != nil {
		t.Fatal(err)
	}
	if err := outbox.Append(env.Paths.OutboxLock(), env.Paths.OutboxFile(), outbox.Op{
		V: 1, OpID: "op_local_rebind_stale_off", Kind: outbox.KindSessionBind, Origin: outbox.OriginHook,
		NodeID: "nloc", SessionKey: "claude-code:local-rebind", CreatedAt: nowMs - 500, Payload: staleOffPayload,
	}, true); err != nil {
		t.Fatal(err)
	}

	// 3. Run local sync: must apply late correction for auth bind and ignore stale off bind.
	res, err := syncer.RunWithOptions(ctx, env.Paths, env.Config, syncer.RunOptions{NowMs: nowMs})
	if err != nil {
		t.Fatalf("local sync: %v", err)
	}
	if res.Applied != 2 || res.Pruned != 2 {
		t.Fatalf("unexpected local sync result: %+v", res)
	}

	env.WithWriter(func(w2 *store.Writer) {
		// Note should be retracted (session_rebound), not redacted by the stale off bind.
		var retracted, redacted int
		var reason, title string
		if err := w2.DB().QueryRowContext(ctx, `SELECT retracted, redacted, retracted_reason, title FROM event_notes WHERE id = ?`, noteID).Scan(&retracted, &redacted, &reason, &title); err != nil {
			t.Fatal(err)
		}
		if retracted != 1 || redacted != 0 || reason != "session_rebound" || title != "本地兜底便签" {
			t.Fatalf("expected retracted=1 redacted=0 reason=session_rebound (stale off ignored), got retracted=%d redacted=%d reason=%q title=%q", retracted, redacted, reason, title)
		}

		// Episode must be cleared for re-extraction and open_work rebound to repo:acme/sync-bus / work.
		var epCnt int
		_ = w2.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM episodes WHERE session_key = 'claude-code:local-rebind'`).Scan(&epCnt)
		if epCnt != 0 {
			t.Fatalf("expected fallback episode deleted by local sync late rebind, got %d", epCnt)
		}
		var owScope, owDom string
		if err := w2.DB().QueryRowContext(ctx, `SELECT scope, domain FROM open_works WHERE work_key = 'wk:local-rebind'`).Scan(&owScope, &owDom); err != nil {
			t.Fatal(err)
		}
		if owScope != "repo:acme/sync-bus" || owDom != "work" {
			t.Fatalf("expected open_work rebound to repo:acme/sync-bus/work, got %s/%s", owScope, owDom)
		}

		// Verify session_bindings kept authoritative interactive mode (not overwritten by stale off).
		var pm string
		if err := w2.DB().QueryRowContext(ctx, `SELECT persona_mode FROM session_bindings WHERE node_id = 'nloc' AND session_key = 'claude-code:local-rebind'`).Scan(&pm); err != nil {
			t.Fatal(err)
		}
		if pm != "interactive" {
			t.Fatalf("expected persona_mode=interactive preserved against stale off bind, got %q", pm)
		}
	})
}

func TestShouldSpawnBackgroundSync(t *testing.T) {
	t.Parallel()
	env := spinetest.NewEnv(t)
	env.Config.Topology = config.TopologyHubEdge
	env.Config.Sync.Transport = config.SyncTransportHTTP

	nowMs := int64(1_700_000_000_000)

	// No sync state yet -> should spawn.
	if !syncer.ShouldSpawnBackgroundSync(env.Paths, env.Config, "", false, nowMs) {
		t.Fatalf("expected spawn when sync.state.json missing")
	}

	// Fresh sync, empty outbox -> should not spawn.
	if err := syncer.WriteState(env.Paths.SyncStateFile(), syncer.SyncState{
		LastSyncedAt:    nowMs - 60_000,
		LastAttemptedAt: nowMs - syncer.SyncBackoffIntervalMs - 1_000,
	}); err != nil {
		t.Fatal(err)
	}
	if syncer.ShouldSpawnBackgroundSync(env.Paths, env.Config, "", false, nowMs) {
		t.Fatalf("expected no spawn when fresh and outbox empty")
	}

	// Stale (>5m) and past backoff -> should spawn.
	if err := syncer.WriteState(env.Paths.SyncStateFile(), syncer.SyncState{
		LastSyncedAt:    nowMs - syncer.SyncStaleIntervalMs - 1_000,
		LastAttemptedAt: nowMs - syncer.SyncBackoffIntervalMs - 1_000,
	}); err != nil {
		t.Fatal(err)
	}
	if !syncer.ShouldSpawnBackgroundSync(env.Paths, env.Config, "", false, nowMs) {
		t.Fatalf("expected spawn when LastSyncedAt > 5m old")
	}

	// Within backoff -> must not spawn even when stale or outbox non-empty.
	if err := os.MkdirAll(filepath.Dir(env.Paths.OutboxFile()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(env.Paths.OutboxFile(), []byte(`{"op_id":"op1"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := syncer.WriteState(env.Paths.SyncStateFile(), syncer.SyncState{
		LastSyncedAt:    nowMs - syncer.SyncStaleIntervalMs - 1_000,
		LastAttemptedAt: nowMs - 30_000,
	}); err != nil {
		t.Fatal(err)
	}
	if syncer.ShouldSpawnBackgroundSync(env.Paths, env.Config, "", false, nowMs) {
		t.Fatalf("expected backoff to suppress spawn even with stale state and non-empty outbox")
	}

	// Fresh sync, past backoff, non-empty outbox -> should spawn.
	if err := syncer.WriteState(env.Paths.SyncStateFile(), syncer.SyncState{
		LastSyncedAt:    nowMs - 60_000,
		LastAttemptedAt: nowMs - syncer.SyncBackoffIntervalMs - 1_000,
	}); err != nil {
		t.Fatal(err)
	}
	if !syncer.ShouldSpawnBackgroundSync(env.Paths, env.Config, "", false, nowMs) {
		t.Fatalf("expected spawn when outbox.jsonl is non-empty and past backoff")
	}
}

func TestHandleSyncRequestRejectsMismatchedMetaAndArchive(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	nowMs := int64(1796450000000)
	hub := spinetest.NewEnv(t, spinetest.WithNowMs(nowMs))

	hub.SeedAndExport(nil)
	metaRev1Bytes, err := os.ReadFile(hub.Paths.LatestSnapshotMeta())
	if err != nil {
		t.Fatal(err)
	}

	// Export rev 2 (updates latest.db.zst), then restore rev 1 latest.meta.json to simulate
	// the torn export window between latest.db.zst rename and latest.meta.json rename.
	hub.SeedAndExport(func(tx *sql.Tx) {
		if _, err := store.BumpRev(ctx, tx); err != nil {
			t.Fatal(err)
		}
	})

	if err := os.WriteFile(hub.Paths.LatestSnapshotMeta(), metaRev1Bytes, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := syncer.HandleSyncRequest(ctx, hub.Paths, syncer.SyncRequest{}, nowMs+1000); err == nil || !strings.Contains(err.Error(), "mismatched") {
		t.Fatalf("expected HandleSyncRequest to reject mismatched meta+archive, got: %v", err)
	}
}

func TestRunLocalSyncFailsOnUnwritableStateFile(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	nowMs := int64(1796450000000)
	env := spinetest.NewEnv(t, spinetest.WithNowMs(nowMs))
	env.Config.Sync.Transport = config.SyncTransportLocal

	// Place a directory at SyncStateFile() so atomic rename over it fails deterministically.
	if err := os.MkdirAll(env.Paths.SyncStateFile(), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := syncer.RunWithOptions(ctx, env.Paths, env.Config, syncer.RunOptions{NowMs: nowMs}); err == nil {
		t.Fatal("expected local sync to return error when SyncStateFile is unwritable")
	}
}
