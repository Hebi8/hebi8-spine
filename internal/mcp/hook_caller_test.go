package mcp_test

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/hook"
	"github.com/Hebi8/hebi8-spine/internal/mcp"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/record"
	"github.com/Hebi8/hebi8-spine/internal/store"
	"github.com/Hebi8/hebi8-spine/internal/syncer"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

func TestCallerFollowsOnlyItsHook(t *testing.T) {
	t.Parallel()

	h := newMCPHarness(t)
	h.cfg.HostSessionIDEnvs = []string{"EXAMPLE_SESSION"}
	h.cfg.HostInstanceIDEnvs = []string{"EXAMPLE_INSTANCE"}
	h.cfg.Domains = append(h.cfg.Domains, "design")
	h.cfg.ScopeVisibility["repo:example/art"] = []string{"work", "design"}

	envFor := func(instance, domain string) func(string) string {
		m := map[string]string{
			"EXAMPLE_SESSION": "shared", "EXAMPLE_INSTANCE": instance,
			"ANTIGRAVITY_CONVERSATION_ID": "stale", "H8S_SESSION_KEY": "antigravity:stale",
		}
		if domain != "" {
			m["H8S_DOMAIN"] = domain
		}
		return envMap(m)
	}
	bind := func(instance, client, key, scope, domain string) {
		t.Helper()
		h.now = h.now.Add(time.Second)
		h.runHook(hook.Options{
			Host:      client,
			ScopeFlag: scope,
			Stdin:     strings.NewReader(fmt.Sprintf(`{"session_id":%q,"conversationId":%q,"cwd":%q}`, key, key, h.root)),
			Getenv:    envFor(instance, domain),
		})
	}

	bind("other", hook.HostAntigravity, "stale", "workspace:general", "life")
	srv := h.server(mcp.Options{Cwd: h.root, Getenv: envFor("launch-nonce", "")})
	sendHandshake(t, srv)
	if res := callTool(t, srv, "h8s_recall", map[string]any{"scope": "workspace:general", "domain": "all"}); !res.IsError {
		t.Fatalf("inherited a caller: %s", res.Text)
	}

	bind("launch-nonce", hook.HostCodex, "alpha", "repo:example/art", "design")
	bind("other", hook.HostCodex, "sibling", "workspace:general", "life")
	if raw, err := os.ReadFile(h.paths.RecentSessionsFile()); err != nil || strings.Contains(string(raw), "launch-nonce") {
		t.Fatal("instance nonce leaked to local cache or cache not written")
	}

	assertRecord := func(args map[string]any, key, scope, domain string) {
		t.Helper()
		res := callTool(t, srv, "h8s_record", args)
		var got record.Result
		if res.IsError || json.Unmarshal([]byte(res.Text), &got) != nil ||
			!strings.Contains(got.Anchor, "/"+key+"@t") || got.Scope != scope || got.Domain != domain ||
			!got.PendingVerify || got.PendingSource || got.Status != "queued" {
			t.Fatalf("wrong caller or receipt: %s", res.Text)
		}
	}
	for _, args := range []map[string]any{
		{"action": "rule", "slot_key": "pref:style", "statement": "prefer vector", "category": "preference"},
		{"action": "note", "title": "style", "decision": "prefer vector"},
		{"action": "handoff", "work_key": "art", "summary": "ready"},
	} {
		assertRecord(args, "codex:alpha", "repo:example/art", "design")
	}
	assertRecord(map[string]any{"action": "note", "title": "target", "decision": "explicit", "scope": "repo:example/tools", "domain": "work"}, "codex:alpha", "repo:example/tools", "work")

	for _, args := range []map[string]any{
		{"session_key": "codex:sibling"}, {"domain": "life", "scope": "workspace:general"}, {"scope": "repo:example/tools"},
	} {
		args["action"], args["title"], args["decision"] = "note", "test", "invalid"
		if res := callTool(t, srv, "h8s_record", args); !res.IsError {
			t.Fatalf("accepted conflicting target: %s", res.Text)
		}
	}

	ops, err := outbox.ReadAll(h.paths.OutboxFile())
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range ops {
		if op.Origin != outbox.OriginMCP {
			continue
		}
		var data struct {
			DomainInferred bool   `json:"domain_inferred"`
			ScopeInferred  bool   `json:"scope_inferred"`
			Title          string `json:"title"`
		}
		if err := json.Unmarshal(op.Payload, &data); err != nil {
			t.Fatal(err)
		}
		inferred := data.Title != "target"
		if data.DomainInferred != inferred || op.Kind != "rule" && data.ScopeInferred != inferred || !op.BoundCaller() || strings.Contains(string(op.Payload), "launch-nonce") {
			t.Fatalf("bad inference fields or nonce leak: %s", op.Payload)
		}
	}

	// Operator launch flags may narrow destination without widening Hook visibility.
	manualTarget := h.server(mcp.Options{Scope: "repo:example/tools", Domain: "work", Getenv: envFor("launch-nonce", "")})
	if got := callTool(t, manualTarget, "h8s_record", map[string]any{"action": "note", "title": "flags", "decision": "operator target"}); got.IsError || !strings.Contains(got.Text, `"scope":"repo:example/tools"`) || !strings.Contains(got.Text, "codex:alpha@t") {
		t.Fatalf("lost explicit launch target: %s", got.Text)
	}
	if got := callTool(t, manualTarget, "h8s_recall", map[string]any{"domain": "design"}); !got.IsError {
		t.Fatal("launch cap was bypassed")
	}

	if _, err := record.Execute(t.Context(), h.paths, h.cfg, h.reader, record.Request{
		Action: "note", Origin: "cli", NodeName: "desk", Scope: "workspace:general", Domain: "life", Title: "private", Decision: "private",
	}); err != nil {
		t.Fatal(err)
	}
	checkGrant := func(want []string) {
		t.Helper()
		for _, q := range []map[string]any{{}, {"domain": "all"}, {"scope": "workspace:general"}, {"domain": "life"}} {
			res := callTool(t, srv, "h8s_recall", q)
			if q["domain"] == "life" && res.IsError {
				continue
			}
			var got spine.RecallResult
			if res.IsError || json.Unmarshal([]byte(res.Text), &got) != nil || !slices.Equal(got.VisibleDomains, want) || strings.Contains(res.Text, "private") {
				t.Fatalf("bad grant %v: %s", q, res.Text)
			}
		}
	}
	checkGrant([]string{"work", "design"})

	// Multi-generation rotation narrows ceiling and never widens an idle connection.
	bind("launch-nonce", hook.HostClaude, "intermediate", "repo:example/tools", "work")
	bind("launch-nonce", hook.HostClaude, "beta", "repo:example/tools", "work")
	assertRecord(map[string]any{"action": "handoff", "work_key": "tools", "summary": "ready"}, "claude-code:beta", "repo:example/tools", "work")
	idle := h.server(mcp.Options{Cwd: h.root, Getenv: envFor("launch-nonce", "")})
	sendHandshake(t, idle)
	bind("launch-nonce", hook.HostClaude, "gamma", "workspace:general", "work")
	if resp := callTool(t, idle, "h8s_recall", map[string]any{"domain": "all"}); resp.IsError || !strings.Contains(resp.Text, `"visible_domains":["work"]`) {
		t.Fatalf("rotation widened idle connection: %s", resp.Text)
	}
	checkGrant([]string{"work"})

	if manual, err := h.reader.Recall(t.Context(), spine.RecallRequest{WorkspaceScope: "repo:example/tools", Domain: "all", Query: "private"}); err != nil || len(manual.Notes) != 1 {
		t.Fatalf("manual CLI lost access: %+v %v", manual, err)
	}
	if _, err := h.reader.Recall(t.Context(), spine.RecallRequest{Domain: "all", AllowedDomains: []string{}}); err == nil {
		t.Fatal("empty ceiling became unrestricted")
	}

	// Evicting recent_sessions.json must fail closed rather than falling back to uncorrelated outbox bind.
	if err := os.Remove(h.paths.RecentSessionsFile()); err != nil {
		t.Fatal(err)
	}
	bind("other", hook.HostCodex, "another", "workspace:general", "life")
	if got := callTool(t, srv, "h8s_recall", map[string]any{"domain": "all"}); !got.IsError {
		t.Fatalf("cache loss redirected the caller: %s", got.Text)
	}
}

func TestUnboundWritesAndCeilings(t *testing.T) {
	t.Parallel()

	t.Run("never_project_or_apply_on_local_sync", func(t *testing.T) {
		t.Parallel()
		h := newMCPHarness(t)
		h.cfg.Sync.Transport = config.SyncTransportLocal
		srv := h.server(mcp.Options{Cwd: h.root})

		for _, args := range []map[string]any{
			{"action": "rule", "slot_key": "test", "statement": "pending", "category": "preference"},
			{"action": "note", "title": "test", "decision": "pending"},
			{"action": "handoff", "work_key": "test", "summary": "pending"},
		} {
			got := callTool(t, srv, "h8s_record", args)
			rec := mustDecodeJSON[record.Result](t, got.Text)
			if got.IsError || !rec.PendingSource || !rec.PendingVerify || rec.Domain != "" || rec.Scope != "" {
				t.Fatalf("guessed a destination: %s", got.Text)
			}
		}
		for i := range 2 {
			st, err := h.reader.LoadState(t.Context(), h.now.UnixMilli())
			if err != nil || len(st.OpenWorks)+len(st.SlotRules)+len(st.EventNotes) != 0 || st.PendingOutboxCount != 3 {
				t.Fatalf("pending projection leaked: %+v %v", st, err)
			}
			if i == 0 {
				res, err := syncer.RunWithOptions(t.Context(), h.paths, h.cfg, syncer.RunOptions{NowMs: h.now.UnixMilli()})
				if err != nil || res.Applied != 0 || res.Deferred != 3 {
					t.Fatalf("local sync applied pending ops: %+v %v", res, err)
				}
			}
		}
	})

	for _, mode := range []string{"cwd", "scope", "domain", "eviction"} {
		t.Run("ceiling_"+mode, func(t *testing.T) {
			t.Parallel()
			h := newMCPHarness(t)
			h.cfg.HostSessionIDEnvs = []string{"EXAMPLE_SESSION"}
			const repo = "repo:example/team"
			env := map[string]string{}
			switch mode {
			case "cwd":
				h.cfg.PathRules = []config.PathRule{{Path: h.root, Scope: repo}}
			case "scope":
				env["H8S_SCOPE"] = repo
			case "domain":
				env["H8S_DOMAIN"] = "work"
			case "eviction":
				h.bindCodex("shared", "logical", "one", repo, "interactive", "startup")
			}
			srv := h.server(mcp.Options{LauncherID: "shared", Cwd: h.root, Getenv: envMap(env)})
			if mode == "eviction" {
				if err := os.Remove(h.paths.RecentSessionsFile()); err != nil {
					t.Fatal(err)
				}
			}
			if got := callTool(t, srv, "h8s_recall", map[string]any{"domain": "work"}); !got.IsError {
				t.Fatal("write ceiling authorized a read")
			}
			if got := callTool(t, srv, "h8s_record", map[string]any{"action": "note", "title": "bad", "decision": "bad", "scope": "workspace:general", "domain": "life"}); !got.IsError {
				t.Fatal("lost launch ceiling")
			}
			got := callTool(t, srv, "h8s_record", map[string]any{"action": "note", "title": "pending", "decision": "pending"})
			if got.IsError || !strings.Contains(got.Text, `"pending_source":true`) {
				t.Fatal(got.Text)
			}
			ops, err := outbox.ReadAll(h.paths.OutboxFile())
			if err != nil {
				t.Fatal(err)
			}
			op := ops[len(ops)-1]
			if op.BoundCaller() || op.Caller == nil || !slices.Equal(op.Caller.VisibleDomains, []string{"work"}) {
				t.Fatalf("lost queued limits: %+v", op)
			}
			if st, err := h.reader.LoadState(t.Context(), h.now.UnixMilli()); err != nil || len(st.EventNotes) != 0 {
				t.Fatalf("pending projection leaked: %+v %v", st, err)
			}
		})
	}
}

func TestHostRotationPrunedOutboxAndEdgeRecovery(t *testing.T) {
	t.Parallel()

	t.Run("host_session_rotation_recovers_scope_and_recall_isolation", func(t *testing.T) {
		t.Parallel()
		h := newMCPHarnessSeed(t, func(tx *sql.Tx, cfg *config.Config) {
			seedWorkAndLifeNotes(t, tx, cfg, defaultMCPNowMs, "repo:acme/repo-b", "shared-keyword")
		})
		h.cfg.HostSessionIDEnvs = []string{"TEST_HOST_SESSION_ID"}
		pluginDir := h.mkdir("plugin-dir")
		repoA := h.env.MakeGitRepo("repo-a", "acme/repo-a")
		repoB := h.env.MakeGitRepo("repo-b", "acme/repo-b")
		hostEnv := envMap(map[string]string{"TEST_HOST_SESSION_ID": "host-sess-42", "CLAUDE_PROJECT_DIR": pluginDir})

		srv := h.server(mcp.Options{Getenv: hostEnv})
		h.runHook(hook.Options{
			Host: hook.HostClaude, Getenv: hostEnv, Now: h.now.Add(-60 * time.Second),
			Stdin: h.hookStdin(map[string]any{"hook_event_name": "SessionStart", "session_id": "gen1", "cwd": repoA}),
		})
		if res := h.recordHandoff(srv, "wk:g1", "gen1"); res.IsError ||
			!strings.Contains(res.Text, "claude-code:gen1@t") || !strings.Contains(res.Text, `"scope":"repo:acme/repo-a"`) {
			t.Fatalf("gen1 mismatch: %+v", res)
		}

		h.runHook(hook.Options{
			Host: hook.HostCodex, Getenv: hostEnv, Now: h.now.Add(-10 * time.Second),
			Stdin: h.hookStdin(map[string]any{"hook_event_name": "SessionStart", "session_id": "gen2", "cwd": repoB}),
		})
		if res := h.recordHandoff(srv, "wk:g2", "gen2"); res.IsError ||
			!strings.Contains(res.Text, "codex:gen2@t") || !strings.Contains(res.Text, `"scope":"repo:acme/repo-b"`) {
			t.Fatalf("gen2 rotation mismatch: %+v", res)
		}
		if rec := callTool(t, srv, "h8s_recall", map[string]any{"query": "shared-keyword"}); rec.IsError ||
			!strings.Contains(rec.Text, "shared-keyword work note") || strings.Contains(rec.Text, "shared-keyword life note") {
			t.Fatalf("recall domain isolation failed after rotation: %+v", rec)
		}
	})

	t.Run("pruned_outbox_without_spine_db_prefers_interactive_and_blocks_off", func(t *testing.T) {
		t.Parallel()
		h := newMCPHarness(t)
		pluginDir := h.mkdir("plugin-dir")
		repoDir := h.env.MakeGitRepo("sync-bus", "acme/sync-bus")
		plainDir := h.mkdir("plain-notes")

		h.runHook(hook.Options{
			Host: hook.HostClaude, LauncherID: "process:main", Now: h.now.Add(-20 * time.Second),
			Stdin: h.hookStdin(map[string]any{"hook_event_name": "SessionStart", "session_id": "main-01", "cwd": repoDir}),
		})
		h.runHook(hook.Options{
			Host: hook.HostClaude, LauncherID: "process:main", Subagent: true, Now: h.now.Add(-10 * time.Second),
			Stdin: h.hookStdin(map[string]any{"hook_event_name": "SubagentStart", "session_id": "main-01", "agent_id": "sub01", "cwd": repoDir}),
		})
		h.syncAndPrune(true)

		srv := h.server(mcp.Options{
			LauncherID: "process:main", Getenv: envMap(map[string]string{"CLAUDE_PROJECT_DIR": pluginDir}),
			ParentCwdFn: func() string { return repoDir },
		})
		if res := h.recordHandoff(srv, "wk:edge", "edge"); res.IsError ||
			!strings.Contains(res.Text, "claude-code:main-01@t") || !strings.Contains(res.Text, `"scope":"repo:acme/sync-bus"`) {
			t.Fatalf("expected interactive main-01 over worker sub01: %+v", res)
		}

		h.runHook(hook.Options{
			Host: hook.HostClaude, LauncherID: "process:main", Now: h.now.Add(-2 * time.Second),
			Getenv: envMap(map[string]string{"H8S_MODE": "off"}),
			Stdin:  h.hookStdin(map[string]any{"hook_event_name": "SessionStart", "session_id": "main-01", "cwd": repoDir}),
		})
		if res := h.recordHandoff(srv, "wk:off", "blocked"); !res.IsError || !strings.Contains(res.Text, "off") {
			t.Fatalf("expected refusal after off: %+v", res)
		}

		srvLate := h.server(mcp.Options{
			LauncherID: "process:late", Getenv: envMap(map[string]string{"CLAUDE_PROJECT_DIR": pluginDir}),
			NowFn: func() time.Time { return h.now.Add(5 * time.Second) },
		})
		h.runHook(hook.Options{
			Host: hook.HostCodex, LauncherID: "process:late", Now: h.now.Add(4 * time.Second),
			Stdin: h.hookStdin(map[string]any{"hook_event_name": "SessionStart", "session_id": "plain-late-1", "cwd": plainDir}),
		})
		if res := h.recordHandoff(srvLate, "wk:late", "late"); res.IsError || !strings.Contains(res.Text, "codex:plain-late-1@t") {
			t.Fatalf("expected late launcher match: %+v", res)
		}
	})

	t.Run("native_env_recovers_scope_without_spine_db", func(t *testing.T) {
		t.Parallel()
		h := newMCPHarnessSeed(t, func(tx *sql.Tx, cfg *config.Config) {
			seedWorkAndLifeNotes(t, tx, cfg, defaultMCPNowMs, "repo:acme/recent-only", "edge-native")
		})
		pluginDir := h.mkdir("plugin-dir")
		repoDir := h.env.MakeGitRepo("recent-only", "acme/recent-only")
		nativeEnv := envMap(map[string]string{"CLAUDE_CODE_SESSION_ID": "recent-only-1", "CLAUDE_PROJECT_DIR": pluginDir})

		h.runHook(hook.Options{
			Host: hook.HostClaude, Getenv: nativeEnv, Now: h.now.Add(-5 * time.Second),
			Stdin: h.hookStdin(map[string]any{"hook_event_name": "SessionStart", "session_id": "recent-only-1", "cwd": repoDir}),
		})
		h.syncAndPrune(true)

		srv := h.server(mcp.Options{Getenv: nativeEnv})
		if res := h.recordHandoff(srv, "wk:edge-native", "recover"); res.IsError ||
			!strings.Contains(res.Text, "claude-code:recent-only-1@t") || !strings.Contains(res.Text, `"scope":"repo:acme/recent-only"`) {
			t.Fatalf("failed native scope recovery from recent_sessions: %+v", res)
		}
		if rec := callTool(t, srv, "h8s_recall", map[string]any{"query": "edge-native"}); rec.IsError ||
			!strings.Contains(rec.Text, "edge-native work note") || strings.Contains(rec.Text, "edge-native life note") {
			t.Fatalf("failed recall visibility recovery: %+v", rec)
		}
	})
}

func TestWorkerAndAntiCrosstalkHookFlows(t *testing.T) {
	t.Parallel()

	t.Run("worker_uses_own_bound_context", func(t *testing.T) {
		t.Parallel()
		h := newMCPHarness(t)
		h.cfg.HostSessionIDEnvs = []string{"EXAMPLE_SESSION"}
		childEnv := envMap(map[string]string{"EXAMPLE_SESSION": "one", "CODEX_THREAD_ID": "agent-child"})

		h.runHook(hook.Options{
			Host: hook.HostCodex, ScopeFlag: "workspace:general", Stdin: strings.NewReader(`{"session_id":"main"}`),
			Getenv: envMap(map[string]string{"EXAMPLE_SESSION": "one", "CODEX_THREAD_ID": "main"}),
		})
		h.runHook(hook.Options{
			Host: hook.HostCodex, ScopeFlag: "repo:example/child",
			Stdin:  strings.NewReader(`{"session_id":"main","agent_id":"child","hook_event_name":"SubagentStart"}`),
			Getenv: childEnv,
		})

		srv := h.server(mcp.Options{Getenv: childEnv})
		if got := callTool(t, srv, "h8s_recall", map[string]any{"domain": "all"}); got.IsError || !strings.Contains(got.Text, `"visible_domains":["work"]`) {
			t.Fatalf("wrong worker grant: %s", got.Text)
		}
		if got := callTool(t, srv, "h8s_record", map[string]any{"action": "note", "title": "worker", "decision": "test"}); !got.IsError {
			t.Fatalf("worker issued a decision: %s", got.Text)
		}
		if got := callTool(t, srv, "h8s_record", map[string]any{"action": "handoff", "work_key": "worker", "actor": "human", "summary": "done"}); got.IsError || !strings.Contains(got.Text, "codex:agent-child@t") {
			t.Fatalf("worker handoff failed: %s", got.Text)
		}
		ops, err := outbox.ReadAll(h.paths.OutboxFile())
		if err != nil || len(ops) != 3 || !strings.Contains(string(ops[2].Payload), `"actor":"worker"`) {
			t.Fatalf("incorrect worker actor: %+v %v", ops, err)
		}

		// Dirty child env observed in interactive hook prevents ambiguous worker from adopting main.
		h.now = h.now.Add(time.Second)
		h.runHook(hook.Options{
			Host: hook.HostCodex, ScopeFlag: "workspace:general", Stdin: strings.NewReader(`{"session_id":"main"}`), Getenv: childEnv,
		})
		ambiguous := h.server(mcp.Options{Getenv: childEnv})
		if got := callTool(t, ambiguous, "h8s_recall", map[string]any{"domain": "all"}); !got.IsError {
			t.Fatal("ambiguous worker adopted the main session")
		}
	})

	t.Run("leaked_daemon_native_env_rejected_via_hook_ambient_detection", func(t *testing.T) {
		t.Parallel()
		h := newMCPHarness(t)
		generalDir, otherDir := h.mkdir("work", "general"), h.mkdir("work", "other-general")
		const leakedID, activeID = "11111111-2222-3333-4444-555555555555", "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"

		h.seedRecent(outbox.RecentSession{
			SessionKey: "antigravity:" + leakedID, Host: hook.HostAntigravity, Cwd: generalDir,
			Scope: "repo:acme/repo-a", Domain: "work", PersonaMode: "interactive", NativeConfirmed: true,
			BoundAt: h.now.UnixMilli() - 3*3600*1000, UpdatedAt: h.now.UnixMilli() - 3*3600*1000,
		})
		leakedEnv := envMap(map[string]string{"ANTIGRAVITY_CONVERSATION_ID": leakedID})
		outcome := h.runHook(hook.Options{
			Host: hook.HostAntigravity, Getenv: leakedEnv,
			Stdin: h.hookStdin(map[string]any{"conversationId": activeID, "isSubagent": false, "cwd": otherDir}),
		})
		if outcome.SessionKey != "antigravity:"+activeID || outcome.Scope != "workspace:general" {
			t.Fatalf("unexpected hook outcome: %+v", outcome)
		}
		srv := h.server(mcp.Options{Cwd: generalDir, Getenv: leakedEnv, ParentCwdFn: func() string { return generalDir }})
		recRes := callTool(t, srv, "h8s_record", map[string]any{"action": "note", "title": "release", "decision": "keep isolated"})
		if got := mustDecodeJSON[record.Result](t, recRes.Text); recRes.IsError || strings.Contains(got.Anchor, leakedID) || !strings.Contains(got.Anchor, "mcp:default") || !got.PendingSource || got.Scope != "" || got.Domain != "" {
			t.Fatalf("leaked native env hijacked caller: %+v", got)
		}
		if res := callTool(t, srv, "h8s_recall", map[string]any{"query": "release"}); !res.IsError {
			t.Fatalf("unbound caller got recall access: %s", res.Text)
		}
	})

	t.Run("nested_cli_preserves_parent_identity_and_domain_isolation", func(t *testing.T) {
		t.Parallel()
		h := newMCPHarness(t)
		boundDir, mcpDir := h.mkdir("workspace", "bound-sub"), h.mkdir("workspace", "mcp-root")
		if _, err := record.Execute(t.Context(), h.paths, h.cfg, h.reader, record.Request{
			Action: outbox.KindNote, Origin: outbox.OriginCLI, NodeID: h.cfg.NodeID, NodeName: h.cfg.NodeName,
			Scope: "workspace:general", Domain: "life", Title: "private life memo", Decision: "life-only", NowMs: h.now.UnixMilli() - 10_000,
		}); err != nil {
			t.Fatal(err)
		}

		const parentThread = "session-parent-codex"
		h.runHook(hook.Options{
			Host: hook.HostCodex, LauncherID: "process:parent",
			Stdin:  h.hookStdin(map[string]any{"session_id": parentThread, "cwd": boundDir}),
			Getenv: envMap(map[string]string{"CODEX_THREAD_ID": parentThread, "H8S_SCOPE": "repo:acme/app"}),
		})
		parentSrv := h.server(mcp.Options{
			LauncherID: "process:parent", Cwd: mcpDir, ParentCwdFn: func() string { return mcpDir },
			Getenv: envMap(map[string]string{"CODEX_THREAD_ID": parentThread}),
		})
		sendHandshake(t, parentSrv)

		for i, c := range []struct {
			sid string
			env map[string]string
		}{
			{"nested-claude-single", map[string]string{"CODEX_THREAD_ID": parentThread}},
			{"nested-claude-multi", map[string]string{"CLAUDE_CODE_SESSION_ID": "nested-claude-multi", "CODEX_THREAD_ID": parentThread}},
		} {
			h.runHook(hook.Options{
				Host: hook.HostClaude, Now: h.now.Add(time.Duration(5+i) * time.Second),
				Stdin: h.hookStdin(map[string]any{"session_id": c.sid, "cwd": mcpDir}), Getenv: envMap(c.env),
			})
		}

		h.now = h.now.Add(10 * time.Second)
		res := h.recordHandoff(parentSrv, "wk:parent", "still parent")
		if got := mustDecodeJSON[record.Result](t, res.Text); res.IsError || !strings.Contains(got.Anchor, "codex:"+parentThread) || got.Scope != "repo:acme/app" || got.Domain != "work" {
			t.Fatalf("parent session hijacked by nested child: %+v", got)
		}
		recallRes := callTool(t, parentSrv, "h8s_recall", map[string]any{"query": "private life memo"})
		if recall := mustDecodeJSON[spine.RecallResult](t, recallRes.Text); recallRes.IsError || !slices.Equal(recall.VisibleDomains, []string{"work"}) || len(recall.Notes) != 0 {
			t.Fatalf("parent leaked life domain: %+v", recall)
		}

		h.runHook(hook.Options{
			Host: hook.HostCodex, LauncherID: "process:parent", Now: h.now.Add(2 * time.Second),
			Stdin:  h.hookStdin(map[string]any{"session_id": parentThread, "cwd": boundDir}),
			Getenv: envMap(map[string]string{"CODEX_THREAD_ID": parentThread, "H8S_SCOPE": "repo:acme/app", "H8S_MODE": "off"}),
		})
		if offRes := h.recordHandoff(parentSrv, "wk:off", "no"); !offRes.IsError || !strings.Contains(offRes.Text, "off") {
			t.Fatalf("off parent allowed write: %+v", offRes)
		}
		if offRead := callTool(t, parentSrv, "h8s_recall", map[string]any{"domain": "all"}); !offRead.IsError {
			t.Fatalf("off parent allowed read: %+v", offRead)
		}
	})

	t.Run("fresh_unbound_native_session_waits_for_own_hook", func(t *testing.T) {
		t.Parallel()
		h := newMCPHarness(t)
		repoDir := h.mkdir("work", "repo-a")
		h.cfg.PathRules = []config.PathRule{{Path: repoDir, Scope: "repo:acme/repo-a"}}
		h.seedRecent(outbox.RecentSession{
			SessionKey: "antigravity:older-conv", Cwd: repoDir, Scope: "repo:acme/repo-a", Domain: "work",
			PersonaMode: "interactive", BoundAt: h.now.UnixMilli() - 600_000, UpdatedAt: h.now.UnixMilli() - 600_000,
		})
		const freshThread = "019a0000-bbbb-7ccc-8ddd-eeeeeeeeeeee"
		freshEnv := envMap(map[string]string{"CODEX_THREAD_ID": freshThread})
		srv := h.server(mcp.Options{Cwd: repoDir, Getenv: freshEnv})

		pre := h.recordHandoff(srv, "wk:pre", "before hook")
		if got := mustDecodeJSON[record.Result](t, pre.Text); pre.IsError || !strings.Contains(got.Anchor, "mcp:default") || got.Domain != "" || !got.PendingSource {
			t.Fatalf("unbound fresh session misattributed: %+v", got)
		}
		h.runHook(hook.Options{Host: hook.HostCodex, Getenv: freshEnv, Stdin: h.hookStdin(map[string]any{"session_id": freshThread, "cwd": repoDir})})
		post := h.recordHandoff(srv, "wk:post", "after hook")
		if got := mustDecodeJSON[record.Result](t, post.Text); post.IsError || !strings.Contains(got.Anchor, "codex:"+freshThread) || got.Scope != "repo:acme/repo-a" || got.Domain != "work" {
			t.Fatalf("fresh hook not adopted: %+v", got)
		}
	})
}

func TestAsymmetricLauncherResumeAndKeepalive(t *testing.T) {
	t.Parallel()

	for _, mcpFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("asymmetric_resume_mcp_first_%t", mcpFirst), func(t *testing.T) {
			t.Parallel()
			h := newMCPHarness(t)
			h.cfg.HostSessionIDEnvs = []string{"EXAMPLE_SESSION"}
			const repo = "repo:example/team"
			checkCaller := func(s *mcp.Server, key, scope string) {
				t.Helper()
				rec := callTool(t, s, "h8s_recall", map[string]any{"domain": "all", "scope": "workspace:general"})
				if got := mustDecodeJSON[spine.RecallResult](t, rec.Text); rec.IsError || !slices.Equal(got.VisibleDomains, []string{"work"}) {
					t.Fatalf("wrong visibility: %s", rec.Text)
				}
				wr := callTool(t, s, "h8s_record", map[string]any{"action": "handoff", "work_key": "launch", "summary": "ready"})
				if got := mustDecodeJSON[record.Result](t, wr.Text); wr.IsError || got.PendingSource || !strings.Contains(got.Anchor, "/codex:"+key+"@t") || got.Scope != scope || got.Domain != "work" {
					t.Fatalf("wrong caller: %s", wr.Text)
				}
			}

			var srv *mcp.Server
			if mcpFirst {
				srv = h.server(mcp.Options{LauncherID: "launcher", Cwd: h.root})
				sendHandshake(t, srv)
				if r := callTool(t, srv, "h8s_recall", nil); !r.IsError {
					t.Fatal("unbound read succeeded")
				}
			}
			h.bindCodex("launcher", "logical", "A", repo, "interactive", "startup")
			if !mcpFirst {
				srv = h.server(mcp.Options{LauncherID: "launcher", Cwd: h.root})
			}
			h.bindCodex("other", "logical", "sibling", "workspace:general", "interactive", "startup")
			checkCaller(srv, "A", repo)
			h.bindCodex("launcher", "logical", "B", "workspace:general", "interactive", "startup")
			checkCaller(srv, "B", "workspace:general")
			// Delayed compact lacks explicit resume signal; explicit resume reactivates A.
			h.bindCodex("launcher", "logical", "A", repo, "interactive", "compact")
			checkCaller(srv, "B", "workspace:general")
			h.bindCodex("launcher", "logical", "A", repo, "interactive", "resume")
			checkCaller(srv, "A", repo)
			checkCaller(h.server(mcp.Options{LauncherID: "launcher", Cwd: h.root}), "A", repo)
		})
	}

	t.Run("dead_process_resume_and_ambient_hook_block", func(t *testing.T) {
		t.Parallel()
		const deadLauncher, newLauncher, scope = "process:2147483000:11111", "process:2147483001:22222", "repo:acme/sync-bus"
		h := newMCPHarness(t)
		env := envMap(map[string]string{"CLAUDE_CODE_SESSION_ID": "resume-dead-1"})
		h.runHook(hook.Options{
			Host: hook.HostClaude, LauncherID: deadLauncher, ScopeFlag: scope, Getenv: env,
			Stdin: h.hookStdin(map[string]any{"hook_event_name": "SessionStart", "session_id": "resume-dead-1", "cwd": h.root}),
		})
		resumedAt := h.now.Add(10 * time.Second)
		srv := h.server(mcp.Options{LauncherID: newLauncher, Cwd: h.root, Getenv: env, NowFn: func() time.Time { return resumedAt }})
		if rec := callTool(t, srv, "h8s_recall", map[string]any{"query": "test"}); rec.IsError {
			t.Fatalf("resumed recall failed: %s", rec.Text)
		}
		wr := h.recordHandoff(srv, "wk:resumed", "resumed")
		if got := mustDecodeJSON[record.Result](t, wr.Text); wr.IsError || !strings.Contains(got.Anchor, "/claude-code:resume-dead-1@t") || got.Scope != scope || got.Domain != "work" || got.PendingSource {
			t.Fatalf("resumed record mismatch: %+v", wr)
		}
		recent, err := outbox.ReadRecentSessions(h.paths.RecentSessionsFile())
		if err != nil || len(recent) != 1 || recent[0].InstanceID != newLauncher ||
			recent[0].BoundAt != h.now.UnixMilli() || recent[0].UpdatedAt != resumedAt.UnixMilli() ||
			!recent[0].NativeConfirmed || recent[0].Scope != scope || recent[0].Domain != "work" || recent[0].PersonaMode != "interactive" {
			t.Fatalf("unexpected migrated recent session: %+v err=%v", recent, err)
		}

		leakedEnv := envMap(map[string]string{"CLAUDE_CODE_SESSION_ID": "leaked-dead-2"})
		h.runHook(hook.Options{
			Host: hook.HostClaude, LauncherID: deadLauncher, ScopeFlag: scope, Getenv: leakedEnv,
			Stdin: h.hookStdin(map[string]any{"hook_event_name": "SessionStart", "session_id": "leaked-dead-2", "cwd": h.root}),
		})
		h.runHook(hook.Options{
			Host: hook.HostClaude, LauncherID: "process:2147483002:33333", ScopeFlag: "workspace:general", Getenv: leakedEnv, Now: h.now.Add(time.Second),
			Stdin: h.hookStdin(map[string]any{"hook_event_name": "SessionStart", "session_id": "unrelated-2", "cwd": h.root}),
		})
		blocked := h.server(mcp.Options{LauncherID: "process:2147483003:44444", Cwd: h.root, Getenv: leakedEnv, NowFn: func() time.Time { return h.now.Add(5 * time.Second) }})
		if res := callTool(t, blocked, "h8s_recall", map[string]any{"query": "test"}); !res.IsError {
			t.Fatalf("ambient-leaked native key was adopted: %s", res.Text)
		}
	})

	t.Run("active_keepalive_past_24h_and_idle_expiry", func(t *testing.T) {
		t.Parallel()
		h := newMCPHarness(t)
		t0 := h.now
		env := envMap(map[string]string{"CODEX_THREAD_ID": "long-lived-1"})
		h.runHook(hook.Options{
			Host: hook.HostCodex, LauncherID: "process:2147483001:22222", ScopeFlag: "repo:acme/sync-bus", Getenv: env,
			Stdin: h.hookStdin(map[string]any{"hook_event_name": "SessionStart", "session_id": "long-lived-1", "cwd": h.root}),
		})
		srv := h.server(mcp.Options{LauncherID: "process:2147483001:22222", Cwd: h.root, Getenv: env})
		for _, off := range []time.Duration{12 * time.Hour, 23 * time.Hour, 25 * time.Hour, 36 * time.Hour} {
			h.now = t0.Add(off)
			if res := callTool(t, srv, "h8s_recall", map[string]any{"query": "keepalive"}); res.IsError {
				t.Fatalf("active session dropped at +%v: %s", off, res.Text)
			}
		}
		recent, err := outbox.ReadRecentSessions(h.paths.RecentSessionsFile())
		if err != nil || len(recent) != 1 || recent[0].BoundAt != t0.UnixMilli() || recent[0].UpdatedAt != t0.Add(36*time.Hour).UnixMilli() {
			t.Fatalf("keepalive timestamps mismatch: %+v err=%v", recent, err)
		}
		h.now = t0.Add(61 * time.Hour)
		if res := callTool(t, srv, "h8s_recall", map[string]any{"query": "expired"}); !res.IsError {
			t.Fatalf("session idle >24h should expire: %s", res.Text)
		}
	})
}

func TestOffRevocationAndPerGenerationClosingReceipts(t *testing.T) {
	t.Parallel()

	t.Run("off_revokes_pending_projection_before_and_after_prune", func(t *testing.T) {
		t.Parallel()
		h := newMCPHarness(t)
		h.cfg.Sync.Transport = config.SyncTransportLocal
		const scope, launcher = "repo:example/off", "process:private"
		bind := func(mode string) {
			t.Helper()
			h.runHook(hook.Options{
				Host: hook.HostCodex, LauncherID: launcher, ScopeFlag: scope,
				Getenv: envMap(map[string]string{"H8S_MODE": mode}), Stdin: strings.NewReader(`{"session_id":"sample"}`),
			})
		}
		assertCount := func(n int) {
			t.Helper()
			if got, err := h.reader.Recall(t.Context(), spine.RecallRequest{WorkspaceScope: scope, Query: "private"}); err != nil || len(got.Notes) != n {
				t.Fatalf("recall count = %d, want %d (err=%v)", len(got.Notes), n, err)
			}
			if st, err := h.reader.LoadOpeningState(t.Context(), h.now.UnixMilli(), scope); err != nil || len(st.EventNotes) != n {
				t.Fatalf("opening count = %d, want %d (err=%v)", len(st.EventNotes), n, err)
			}
		}

		bind("interactive")
		srv := h.server(mcp.Options{LauncherID: launcher})
		note := map[string]any{"action": "note", "title": "private", "decision": "hide after closing"}
		if res := callTool(t, srv, "h8s_record", note); res.IsError {
			t.Fatal(res.Text)
		}
		assertCount(1)

		h.now = h.now.Add(time.Minute)
		bind("off")
		assertCount(0)
		if res := callTool(t, srv, "h8s_recall", map[string]any{"scope": "workspace:general", "domain": "all"}); !res.IsError {
			t.Fatal("off read succeeded")
		}
		note["session_key"] = "mcp:default"
		if res := callTool(t, srv, "h8s_record", note); !res.IsError {
			t.Fatal("off write succeeded")
		}
		if res, err := syncer.RunWithOptions(t.Context(), h.paths, h.cfg, syncer.RunOptions{NowMs: h.now.UnixMilli()}); err != nil || res.Deferred != 1 || res.Remaining != 1 {
			t.Fatalf("unexpected sync result after off: %+v %v", res, err)
		}
		assertCount(0)
	})

	for _, syncEach := range []bool{false, true} {
		t.Run(fmt.Sprintf("closing_receipts_prune_each_%t", syncEach), func(t *testing.T) {
			t.Parallel()
			h := newMCPHarness(t)
			h.cfg.Sync.Transport = config.SyncTransportLocal
			h.cfg.HostSessionIDEnvs = []string{"EXAMPLE_SESSION"}
			const instance, sid, scope = "instance", "logical", "repo:example/team"
			launch := func() *mcp.Server { return h.server(mcp.Options{LauncherID: instance, Cwd: h.root}) }
			current := launch()

			checkProjection := func(want string) {
				t.Helper()
				got, err := h.reader.Recall(t.Context(), spine.RecallRequest{WorkspaceScope: scope})
				if err != nil {
					t.Fatal(err)
				}
				st, err := h.reader.LoadOpeningState(t.Context(), h.now.UnixMilli(), scope)
				if err != nil {
					t.Fatal(err)
				}
				for _, notes := range [][]spine.EventNote{st.EventNotes, got.Notes} {
					if want == "" && len(notes) != 0 || want != "" && (len(notes) != 1 || notes[0].Title != want) {
						t.Fatalf("want %q only, found %+v", want, notes)
					}
				}
			}
			doSync := func(want string) {
				t.Helper()
				res, err := syncer.RunWithOptions(t.Context(), h.paths, h.cfg, syncer.RunOptions{NowMs: h.now.UnixMilli()})
				if err != nil || res.Rejected != 0 {
					t.Fatal(res, err)
				}
				h.env.WithWriter(func(w *store.Writer) {
					var mode string
					if err := w.DB().QueryRow("SELECT persona_mode FROM session_bindings WHERE session_key='codex:key'").Scan(&mode); err != nil || mode != want {
						t.Fatalf("mode %q expected %q: %v", mode, want, err)
					}
				})
			}

			seen := map[string]bool{}
			for i := range 3 {
				if i == 2 {
					if err := os.Remove(h.paths.RecentSessionsFile()); err != nil {
						t.Fatal(err)
					}
				}
				on := h.bindCodex(instance, sid, "key", scope, "interactive", "startup")
				if !on.BindWritten || seen[on.BindOpID] {
					t.Fatal("missing active generation", on)
				}
				seen[on.BindOpID] = true
				if dup := h.bindCodex(instance, sid, "key", scope, "interactive", "compact"); dup.BindWritten {
					t.Fatal("duplicate active bind", dup)
				}
				if syncEach {
					doSync("interactive")
				}
				checkProjection("")

				name := fmt.Sprintf("pending-%d", i)
				if res := callTool(t, current, "h8s_record", map[string]any{"action": "note", "title": name, "decision": "test"}); res.IsError || strings.Contains(res.Text, "mcp:default") {
					t.Fatal(res.Text)
				}
				checkProjection(name)

				idle := launch()
				off := h.bindCodex(instance, sid, "key", scope, "off", "startup")
				if !off.BindWritten || seen[off.BindOpID] {
					t.Fatal("lost off generation", off)
				}
				seen[off.BindOpID] = true
				for _, srv := range []*mcp.Server{idle, current, launch()} {
					if res := callTool(t, srv, "h8s_record", map[string]any{"action": "handoff", "work_key": "off", "summary": "blocked"}); !res.IsError || !strings.Contains(res.Text, "session is off") {
						t.Fatalf("off entered placeholder path: %s", res.Text)
					}
					if res := callTool(t, srv, "h8s_recall", nil); !res.IsError || !strings.Contains(res.Text, "session is off") {
						t.Fatalf("off read succeeded: %s", res.Text)
					}
				}
				if repeat := h.bindCodex(instance, sid, "key", scope, "off", "compact"); repeat.BindWritten || repeat.BindOpID != off.BindOpID {
					t.Fatal("duplicate off bind", repeat)
				}
				checkProjection("")
				if syncEach || i == 2 {
					doSync("off")
					checkProjection("")
				}
			}

			ops, err := outbox.ReadAll(h.paths.OutboxFile())
			if err != nil || len(ops) != 3 {
				t.Fatalf("expected 3 pending ops, got %d err=%v", len(ops), err)
			}
			closingSeen := map[string]bool{}
			for i, op := range ops {
				cid := op.ClosingID()
				if !op.BoundCaller() || !seen[cid] || closingSeen[cid] {
					t.Fatalf("op %d: %+v", i, op)
				}
				if (!syncEach || i < 2) && op.Caller.Generation != i {
					t.Fatalf("op %d generation=%d want %d", i, op.Caller.Generation, i)
				}
				if syncEach && i == 2 && op.Caller.BindNonce == "" {
					t.Fatalf("op %d missing bind_nonce after cache+outbox eviction: %+v", i, op.Caller)
				}
				closingSeen[cid] = true
			}
		})
	}
}
