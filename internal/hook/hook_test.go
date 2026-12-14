package hook_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/hook"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/store"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

func setupHookEnv(t *testing.T) (config.Paths, *config.Config, string) {
	t.Helper()
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "xdg-cfg"))
	t.Setenv("HEBI8XC_DIR", filepath.Join(base, "no-h8c"))
	t.Setenv("H8S_MODE", "")
	t.Setenv("H8S_SCOPE", "")
	t.Setenv("H8S_DOMAIN", "")
	t.Setenv("H8S_SYNC_URL", "")
	paths := config.Paths{
		ConfigDir: filepath.Join(base, "config"),
		DataDir:   filepath.Join(base, "data"),
		CacheDir:  filepath.Join(base, "cache"),
	}
	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.NodeID = "abcdef0123456789"
	cfg.NodeName = "laptop-pro"
	cfg.Sync.Transport = config.SyncTransportNone
	cfg.ParentSessionIDEnvs = []string{"PARENT_SESSION_TRACE_ID"}

	w, err := store.OpenWriter(context.Background(), paths)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Init(context.Background(), cfg, "起点不变。", 1796382000000); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ExportSnapshot(context.Background()); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()

	repoDir := filepath.Join(base, "sync-bus")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(repoDir, ".git", "config"), []byte("[remote \"origin\"]\n\turl = https://github.com/acme/sync-bus.git\n"), 0o600)
	return paths, cfg, repoDir
}

func TestThreeHostEnvelopesAndStrictCodexSchema(t *testing.T) {
	ctx := context.Background()
	paths, cfg, repoDir := setupHookEnv(t)
	reader := spine.NewReader(paths, cfg)
	defer reader.Close()

	// 1. Claude SessionStart + ParentSessionIDEnv MUST NOT downgrade interactive to worker!
	var claudeOut bytes.Buffer
	res, err := hook.Run(ctx, paths, cfg, reader, hook.Options{
		Host:   hook.HostClaude,
		Stdin:  strings.NewReader(`{"hook_event_name":"SessionStart","session_id":"9cfd2ab1","cwd":"` + repoDir + `"}`),
		Stdout: &claudeOut,
		Getenv: func(k string) string {
			if k == "PARENT_SESSION_TRACE_ID" {
				return "parent-coord-123"
			}
			return ""
		},
		DisableSpawnSync: true,
	})
	if err != nil {
		t.Fatalf("claude SessionStart: %v", err)
	}
	if res.SessionKey != "claude-code:9cfd2ab1" || res.PersonaMode != "interactive" || res.Scope != "repo:acme/sync-bus" || !res.BindWritten {
		t.Fatalf("unexpected claude outcome: %+v", res)
	}
	var claudeEnv map[string]any
	if err := json.Unmarshal(claudeOut.Bytes(), &claudeEnv); err != nil {
		t.Fatalf("parse claude stdout: %v", err)
	}
	hso := claudeEnv["hookSpecificOutput"].(map[string]any)
	if hso["hookEventName"] != "SessionStart" || !strings.Contains(hso["additionalContext"].(string), `mode="interactive"`) {
		t.Fatalf("unexpected claude envelope: %+v", claudeEnv)
	}

	// 2. Claude SubagentStart with agent_id -> claude-code:agent-<agent_id> and worker mode
	var claudeSubOut bytes.Buffer
	resSub, err := hook.Run(ctx, paths, cfg, reader, hook.Options{
		Host:             hook.HostClaude,
		Stdin:            strings.NewReader(`{"hook_event_name":"SubagentStart","session_id":"9cfd2ab1","agent_id":"sub42","cwd":"` + repoDir + `"}`),
		Stdout:           &claudeSubOut,
		DisableSpawnSync: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resSub.SessionKey != "claude-code:agent-sub42" || resSub.PersonaMode != "worker" {
		t.Fatalf("unexpected claude subagent outcome: %+v", resSub)
	}

	// 3. Codex strict additionalProperties: false schema + verbatim hookEventName echo
	for _, evName := range []string{"SessionStart", "SubagentStart"} {
		var codexOut bytes.Buffer
		_, err := hook.Run(ctx, paths, cfg, reader, hook.Options{
			Host:             hook.HostCodex,
			Stdin:            strings.NewReader(`{"hook_event_name":"` + evName + `","session_id":"3503b3","cwd":"` + repoDir + `"}`),
			Stdout:           &codexOut,
			DisableSpawnSync: true,
		})
		if err != nil {
			t.Fatalf("codex %s: %v", evName, err)
		}
		var top map[string]any
		if err := json.Unmarshal(codexOut.Bytes(), &top); err != nil {
			t.Fatalf("parse codex stdout: %v", err)
		}
		// Exact top-level key set check: continue, suppressOutput, hookSpecificOutput ONLY
		if len(top) != 3 || top["continue"] != true || top["suppressOutput"] != true {
			t.Fatalf("codex top-level schema violation: %+v", top)
		}
		inner := top["hookSpecificOutput"].(map[string]any)
		if len(inner) != 2 || inner["hookEventName"] != evName || inner["additionalContext"] == "" {
			t.Fatalf("codex hookSpecificOutput schema violation: %+v", inner)
		}
	}

	// 4. Antigravity injectSteps + workspacePaths[0] CWD resolution
	var agyOut bytes.Buffer
	resAgy, err := hook.Run(ctx, paths, cfg, reader, hook.Options{
		Host:             hook.HostAntigravity,
		Stdin:            strings.NewReader(`{"conversationId":"551e70","workspacePaths":["` + repoDir + `"]}`),
		Stdout:           &agyOut,
		DisableSpawnSync: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resAgy.SessionKey != "antigravity:551e70" || resAgy.Scope != "repo:acme/sync-bus" {
		t.Fatalf("unexpected antigravity outcome: %+v", resAgy)
	}
	var agyEnv struct {
		InjectSteps []struct {
			SystemMessage struct {
				SystemMessage string `json:"systemMessage"`
			} `json:"systemMessage"`
		} `json:"injectSteps"`
	}
	if err := json.Unmarshal(agyOut.Bytes(), &agyEnv); err != nil {
		t.Fatalf("parse antigravity stdout: %v", err)
	}
	if len(agyEnv.InjectSteps) != 1 || !strings.Contains(agyEnv.InjectSteps[0].SystemMessage.SystemMessage, "<spine_context") {
		t.Fatalf("unexpected antigravity envelope: %+v", agyEnv)
	}
}

func TestPersonaModeOffSilentAndLockFreeDedup(t *testing.T) {
	ctx := context.Background()
	paths, cfg, repoDir := setupHookEnv(t)
	reader := spine.NewReader(paths, cfg)
	defer reader.Close()

	// 1. H8S_MODE=off writes session_bind(persona_mode='off') and emits 0 stdout bytes
	var offOut bytes.Buffer
	resOff, err := hook.Run(ctx, paths, cfg, reader, hook.Options{
		Host:   hook.HostClaude,
		Stdin:  strings.NewReader(`{"hook_event_name":"SessionStart","session_id":"priv01","cwd":"` + repoDir + `"}`),
		Stdout: &offOut,
		Getenv: func(k string) string {
			if k == "H8S_MODE" {
				return "off"
			}
			return ""
		},
		DisableSpawnSync: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if offOut.Len() != 0 || resOff.OutputBytes != 0 {
		t.Fatalf("persona_mode=off MUST write 0 bytes to stdout, got %q", offOut.String())
	}
	if !resOff.BindWritten || resOff.PersonaMode != "off" {
		t.Fatalf("expected session_bind written in off mode: %+v", resOff)
	}

	// 2. Second invocation with same session -> 0 disk writes (deduped lock-free against outbox.jsonl)
	info1, err := os.Stat(paths.OutboxFile())
	if err != nil {
		t.Fatal(err)
	}
	resOff2, err := hook.Run(ctx, paths, cfg, reader, hook.Options{
		Host:   hook.HostClaude,
		Stdin:  strings.NewReader(`{"hook_event_name":"SessionStart","session_id":"priv01","cwd":"` + repoDir + `"}`),
		Stdout: &offOut,
		Getenv: func(k string) string {
			if k == "H8S_MODE" {
				return "off"
			}
			return ""
		},
		DisableSpawnSync: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resOff2.BindWritten {
		t.Fatalf("2nd hook call must NOT rewrite duplicate session_bind")
	}
	info2, err := os.Stat(paths.OutboxFile())
	if err != nil {
		t.Fatal(err)
	}
	if info1.Size() != info2.Size() {
		t.Fatalf("outbox.jsonl size changed on duplicate bind: %d -> %d", info1.Size(), info2.Size())
	}

	// 3. After applying to spine.db, exporting snapshot, and pruning outbox.jsonl -> 3rd call STILL 0 disk writes (deduped against processed_ops!)
	ops, err := outbox.ReadAll(paths.OutboxFile())
	if err != nil {
		t.Fatal(err)
	}
	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.ApplyOutboxOps(ctx, cfg, ops, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ExportSnapshot(ctx); err != nil {
		t.Fatal(err)
	}
	processed, err := w.ReadProcessedOps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	if _, _, err := outbox.Prune(paths.OutboxLock(), paths.OutboxFile(), processed, nil); err != nil {
		t.Fatal(err)
	}

	resOff3, err := hook.Run(ctx, paths, cfg, reader, hook.Options{
		Host:   hook.HostClaude,
		Stdin:  strings.NewReader(`{"hook_event_name":"SessionStart","session_id":"priv01","cwd":"` + repoDir + `"}`),
		Stdout: &offOut,
		Getenv: func(k string) string {
			if k == "H8S_MODE" {
				return "off"
			}
			return ""
		},
		DisableSpawnSync: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resOff3.BindWritten {
		t.Fatalf("3rd hook call must dedup against snapshot processed_ops with 0 disk writes")
	}
}

func TestConcurrent20HooksOpenAndPruneRace(t *testing.T) {
	ctx := context.Background()
	paths, cfg, repoDir := setupHookEnv(t)
	reader := spine.NewReader(paths, cfg)
	defer reader.Close()

	// Seed a dummy op that will be pruned concurrently while 20 subagent hooks fan out.
	seedPayload, _ := outbox.MarshalPayload(outbox.HandoffPayload{
		WorkKey: "wk:prune", Scope: "repo:acme/sync-bus", Domain: "work", NodeID: "laptop-pro",
		Actor: "human", Summary: "seed", Anchor: "cli://laptop-pro@t1796382000001", UpdatedAt: 1796382000001, Status: "open",
	})
	if err := outbox.Append(paths.OutboxLock(), paths.OutboxFile(), outbox.Op{
		V: 1, OpID: "op_to_prune", Kind: outbox.KindHandoff, Origin: outbox.OriginCLI,
		NodeID: cfg.NodeID, CreatedAt: 1796382000001, Payload: seedPayload,
	}, true); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 30)

	// 20 concurrent hook invocations (simulating massive subagent fan-out)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			var buf bytes.Buffer
			stdin := fmt.Sprintf(`{"hook_event_name":"SubagentStart","session_id":"main","agent_id":"sub%02d","cwd":%q}`, idx, repoDir)
			_, err := hook.Run(ctx, paths, cfg, reader, hook.Options{
				Host:             hook.HostClaude,
				Subagent:         true,
				Stdin:            strings.NewReader(stdin),
				Stdout:           &buf,
				DisableSpawnSync: true,
			})
			if err != nil {
				errCh <- fmt.Errorf("hook %d: %w", idx, err)
				return
			}
			if !strings.Contains(buf.String(), `<spine_context`) {
				errCh <- fmt.Errorf("hook %d missing spine_context", idx)
			}
		}(i)
	}

	// Concurrent readers (simulating h8s open)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				if _, err := reader.LoadState(ctx, time.Now().UnixMilli()); err != nil {
					errCh <- fmt.Errorf("open %d/%d: %w", idx, j, err)
					return
				}
			}
		}(i)
	}

	// Concurrent Prune removing op_to_prune (tests outbox.lock protecting against orphaned inode loss!)
	wg.Add(1)
	go func() {
		defer wg.Done()
		processed := map[string]outbox.ProcessedEntry{
			"op_to_prune": {OpID: "op_to_prune", Kind: outbox.KindHandoff, Status: "applied", ProcessedAt: 1796382000002},
		}
		if _, _, err := outbox.Prune(paths.OutboxLock(), paths.OutboxFile(), processed, nil); err != nil {
			errCh <- fmt.Errorf("prune: %w", err)
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// ALL 20 unique subagent session_bind ops must be intact in outbox.jsonl (ZERO lost during concurrent Prune rename)!
	ops, err := outbox.ReadAll(paths.OutboxFile())
	if err != nil {
		t.Fatal(err)
	}
	seen := make(map[string]bool)
	for _, op := range ops {
		if op.OpID == "op_to_prune" {
			t.Errorf("op_to_prune should have been pruned")
		}
		if op.Kind == outbox.KindSessionBind {
			seen[op.SessionKey] = true
		}
	}
	if len(seen) != 20 {
		t.Fatalf("expected all 20 concurrent session_bind ops preserved across Prune rename, got %d", len(seen))
	}
}

func TestSubagentStartNeverOverwritesParentSessionBinding(t *testing.T) {
	ctx := context.Background()
	paths, cfg, repoDir := setupHookEnv(t)
	reader := spine.NewReader(paths, cfg)
	defer reader.Close()

	for _, tc := range []struct {
		host        string
		parentKey   string
		subagentKey string
	}{
		{hook.HostClaude, "claude-code:parent-1", "claude-code:agent-child-1"},
		{hook.HostCodex, "codex:parent-1", "codex:agent-child-1"},
	} {
		// 1. Parent SessionStart writes interactive binding
		var parentOut bytes.Buffer
		resParent, err := hook.Run(ctx, paths, cfg, reader, hook.Options{
			Host:             tc.host,
			Stdin:            strings.NewReader(`{"hook_event_name":"SessionStart","session_id":"parent-1","cwd":"` + repoDir + `"}`),
			Stdout:           &parentOut,
			DisableSpawnSync: true,
		})
		if err != nil {
			t.Fatalf("%s parent SessionStart: %v", tc.host, err)
		}
		if resParent.SessionKey != tc.parentKey || resParent.PersonaMode != "interactive" || !resParent.BindWritten {
			t.Fatalf("%s unexpected parent outcome: %+v", tc.host, resParent)
		}

		// 2. SubagentStart WITH agent_id -> independent agent-<id> key with worker mode
		var subWithIDOut bytes.Buffer
		resSubID, err := hook.Run(ctx, paths, cfg, reader, hook.Options{
			Host:             tc.host,
			Stdin:            strings.NewReader(`{"hook_event_name":"SubagentStart","session_id":"parent-1","agent_id":"child-1","cwd":"` + repoDir + `"}`),
			Stdout:           &subWithIDOut,
			DisableSpawnSync: true,
		})
		if err != nil {
			t.Fatalf("%s SubagentStart with agent_id: %v", tc.host, err)
		}
		if resSubID.SessionKey != tc.subagentKey || resSubID.PersonaMode != "worker" || !resSubID.BindWritten {
			t.Fatalf("%s unexpected subagent-with-id outcome: %+v", tc.host, resSubID)
		}

		// 3. SubagentStart WITHOUT agent_id (only parent session_id) -> outputs worker opening, SKIPS session_bind!
		var subNoIDOut bytes.Buffer
		resSubNoID, err := hook.Run(ctx, paths, cfg, reader, hook.Options{
			Host:             tc.host,
			Subagent:         true,
			Stdin:            strings.NewReader(`{"hook_event_name":"SubagentStart","session_id":"parent-1","cwd":"` + repoDir + `"}`),
			Stdout:           &subNoIDOut,
			DisableSpawnSync: true,
		})
		if err != nil {
			t.Fatalf("%s SubagentStart without agent_id: %v", tc.host, err)
		}
		if resSubNoID.PersonaMode != "worker" || resSubNoID.BindWritten || resSubNoID.SessionKey != "" {
			t.Fatalf("%s subagent without agent_id MUST skip session_bind: %+v", tc.host, resSubNoID)
		}
		var subEnv struct {
			HookSpecificOutput struct {
				HookEventName     string `json:"hookEventName"`
				AdditionalContext string `json:"additionalContext"`
			} `json:"hookSpecificOutput"`
		}
		if err := json.Unmarshal(subNoIDOut.Bytes(), &subEnv); err != nil {
			t.Fatalf("%s subagent stdout invalid json: %v (%s)", tc.host, err, subNoIDOut.String())
		}
		if !strings.Contains(subEnv.HookSpecificOutput.AdditionalContext, `mode="worker"`) {
			t.Fatalf("%s subagent without agent_id must still output worker opening: %s", tc.host, subEnv.HookSpecificOutput.AdditionalContext)
		}
	}

	// Apply all outbox ops to spine.db and assert parent session_bindings remain 'interactive' for both hosts!
	ops, err := outbox.ReadAll(paths.OutboxFile())
	if err != nil {
		t.Fatal(err)
	}
	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if _, err := w.ApplyOutboxOps(ctx, cfg, ops, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}

	for _, want := range []struct {
		key  string
		mode string
	}{
		{"claude-code:parent-1", "interactive"},
		{"claude-code:agent-child-1", "worker"},
		{"codex:parent-1", "interactive"},
		{"codex:agent-child-1", "worker"},
	} {
		var gotMode string
		if err := w.DB().QueryRowContext(ctx, `SELECT persona_mode FROM session_bindings WHERE node_id = ? AND session_key = ?`, cfg.NodeID, want.key).Scan(&gotMode); err != nil {
			t.Fatalf("query session_bindings for %s: %v", want.key, err)
		}
		if gotMode != want.mode {
			t.Fatalf("session_bindings[%s] persona_mode = %q, want %q", want.key, gotMode, want.mode)
		}
	}
}

func TestHookRecentSessionsCacheRefreshOffOverwriteAndCap(t *testing.T) {
	ctx := context.Background()
	paths, cfg, repoDir := setupHookEnv(t)
	cfg.HostSessionIDEnvs = []string{"TEST_HOST_SID"}
	reader := spine.NewReader(paths, cfg)
	defer reader.Close()

	t1 := time.UnixMilli(1796500001000)
	t2 := time.UnixMilli(1796500005000)
	t3 := time.UnixMilli(1796500009000)

	// 1. First interactive hook writes outbox + recent_sessions.json.
	var out1 bytes.Buffer
	res1, err := hook.Run(ctx, paths, cfg, reader, hook.Options{
		Host:   hook.HostClaude,
		Stdin:  strings.NewReader(`{"hook_event_name":"SessionStart","session_id":"rec-01","cwd":"` + repoDir + `"}`),
		Stdout: &out1,
		Getenv: func(k string) string {
			if k == "TEST_HOST_SID" {
				return "host-conv-1"
			}
			return ""
		},
		Now:              t1,
		DisableSpawnSync: true,
	})
	if err != nil || !res1.BindWritten {
		t.Fatalf("first hook failed: res=%+v err=%v", res1, err)
	}

	// 2. Second hook on same session: outbox deduped (BindWritten=false), yet recent_sessions.json updated_at refreshes!
	var out2 bytes.Buffer
	res2, err := hook.Run(ctx, paths, cfg, reader, hook.Options{
		Host:   hook.HostClaude,
		Stdin:  strings.NewReader(`{"hook_event_name":"SessionStart","session_id":"rec-01","cwd":"` + repoDir + `"}`),
		Stdout: &out2,
		Getenv: func(k string) string {
			if k == "TEST_HOST_SID" {
				return "host-conv-1"
			}
			return ""
		},
		Now:              t2,
		DisableSpawnSync: true,
	})
	if err != nil || res2.BindWritten {
		t.Fatalf("second hook expected BindWritten=false: res=%+v err=%v", res2, err)
	}
	entries, err := outbox.ReadRecentSessions(paths.RecentSessionsFile())
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 recent session, got %+v (err=%v)", entries, err)
	}
	if entries[0].SessionKey != "claude-code:rec-01" ||
		entries[0].HostSessionID != "host-conv-1" ||
		entries[0].Cwd != filepath.Clean(repoDir) ||
		entries[0].Scope != "repo:acme/sync-bus" ||
		entries[0].PersonaMode != "interactive" ||
		entries[0].BoundAt != t1.UnixMilli() ||
		entries[0].UpdatedAt != t2.UnixMilli() {
		t.Fatalf("unexpected refreshed recent session entry: %+v", entries[0])
	}

	// 3. Late persona_mode="off" on same session MUST overwrite cached entry to "off" before early return.
	var out3 bytes.Buffer
	res3, err := hook.Run(ctx, paths, cfg, reader, hook.Options{
		Host:   hook.HostClaude,
		Stdin:  strings.NewReader(`{"hook_event_name":"SessionStart","session_id":"rec-01","cwd":"` + repoDir + `"}`),
		Stdout: &out3,
		Getenv: func(k string) string {
			if k == "H8S_MODE" {
				return "off"
			}
			return ""
		},
		Now:              t3,
		DisableSpawnSync: true,
	})
	if err != nil || out3.Len() != 0 || res3.PersonaMode != "off" {
		t.Fatalf("off hook failed: res=%+v out=%q err=%v", res3, out3.String(), err)
	}
	entries, err = outbox.ReadRecentSessions(paths.RecentSessionsFile())
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 entry after off overwrite, got %+v (err=%v)", entries, err)
	}
	if entries[0].PersonaMode != "off" || entries[0].UpdatedAt != t3.UnixMilli() {
		t.Fatalf("expected persona_mode='off' overwrite in recent_sessions.json, got %+v", entries[0])
	}

	// 4. Verify 64-entry retention cap ordered by updated_at DESC.
	for i := 0; i < 70; i++ {
		if err := outbox.UpsertRecentSession(paths.RecentSessionsLock(), paths.RecentSessionsFile(), outbox.RecentSession{
			NodeID:      cfg.NodeID,
			SessionKey:  fmt.Sprintf("codex:cap-%02d", i),
			PersonaMode: "interactive",
			BoundAt:     t3.UnixMilli() + int64(i+1)*1000,
			UpdatedAt:   t3.UnixMilli() + int64(i+1)*1000,
		}); err != nil {
			t.Fatalf("upsert cap %d: %v", i, err)
		}
	}
	entries, err = outbox.ReadRecentSessions(paths.RecentSessionsFile())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 64 {
		t.Fatalf("expected recent_sessions.json capped at 64 entries, got %d", len(entries))
	}
	if entries[0].SessionKey != "codex:cap-69" || entries[63].SessionKey != "codex:cap-06" {
		t.Fatalf("unexpected cap ordering: first=%s last=%s", entries[0].SessionKey, entries[63].SessionKey)
	}
}
