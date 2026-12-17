package mcp_test

import (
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
	"github.com/Hebi8/hebi8-spine/internal/syncer"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

func TestCallerFollowsOnlyItsHook(t *testing.T) {
	now := time.UnixMilli(1800000000000)
	paths, cfg, dir := setupMCPTestWorkspace(t, now.UnixMilli())
	cfg.HostSessionIDEnvs = []string{"EXAMPLE_SESSION"}
	cfg.HostInstanceIDEnvs = []string{"EXAMPLE_INSTANCE"}
	cfg.Domains = append(cfg.Domains, "design")
	cfg.ScopeVisibility["repo:example/art"] = []string{"work", "design"}
	r := spine.NewReader(paths, cfg)
	defer r.Close()
	env := func(instance string) func(string) string {
		return func(k string) string {
			return map[string]string{
				"EXAMPLE_SESSION": "shared", "EXAMPLE_INSTANCE": instance,
				"ANTIGRAVITY_CONVERSATION_ID": "stale", "H8S_SESSION_KEY": "antigravity:stale",
			}[k]
		}
	}
	bind := func(instance, client, key, scope, domain string) {
		t.Helper()
		now = now.Add(time.Second)
		_, err := hook.Run(t.Context(), paths, cfg, r, hook.Options{
			Host: client, Stdin: strings.NewReader(fmt.Sprintf(`{"session_id":%q,"conversationId":%q,"cwd":%q}`, key, key, dir)),
			ScopeFlag: scope, Now: now, DisableSpawnSync: true, Getenv: func(k string) string {
				if k == "H8S_DOMAIN" {
					return domain
				}
				return env(instance)(k)
			},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	bind("other", hook.HostAntigravity, "stale", "workspace:general", "life")
	srv := mcp.NewServer(paths, cfg, r, mcp.Options{Cwd: dir, DisableSpawnSync: true, Getenv: env("launch-nonce"), NowFn: func() time.Time { return now }})
	sendMCPHandshakeJSONL(t, srv)
	if res := invokeMCPTool(t, srv, "h8s_recall", map[string]any{"scope": "workspace:general", "domain": "all"}); !res.IsError {
		t.Fatalf("inherited a caller: %s", res.Text)
	}
	bind("launch-nonce", hook.HostCodex, "alpha", "repo:example/art", "design")
	bind("other", hook.HostCodex, "sibling", "workspace:general", "life")
	if raw, err := os.ReadFile(paths.RecentSessionsFile()); err != nil || strings.Contains(string(raw), "launch-nonce") {
		t.Fatal("instance nonce leaked to local cache or cache not written")
	}
	invoke := func(args map[string]any, key, scope, domain string) {
		t.Helper()
		res := invokeMCPTool(t, srv, "h8s_record", args)
		var got record.Result
		if res.IsError || json.Unmarshal([]byte(res.Text), &got) != nil || !strings.Contains(got.Anchor, "/"+key+"@t") || got.Scope != scope || got.Domain != domain || !got.PendingVerify || got.PendingSource || got.Status != "queued" {
			t.Fatalf("wrong caller or receipt: %s", res.Text)
		}
	}
	for _, args := range []map[string]any{
		{"action": "rule", "slot_key": "pref:style", "statement": "prefer vector", "category": "preference"},
		{"action": "note", "title": "style", "decision": "prefer vector"},
		{"action": "handoff", "work_key": "art", "summary": "ready"},
	} {
		invoke(args, "codex:alpha", "repo:example/art", "design")
	}
	invoke(map[string]any{"action": "note", "title": "target", "decision": "explicit", "scope": "repo:example/tools", "domain": "work"}, "codex:alpha", "repo:example/tools", "work")
	for _, args := range []map[string]any{
		{"session_key": "codex:sibling"}, {"domain": "life", "scope": "workspace:general"}, {"scope": "repo:example/tools"},
	} {
		args["action"] = "note"
		args["title"] = "test"
		args["decision"] = "invalid"
		if res := invokeMCPTool(t, srv, "h8s_record", args); !res.IsError {
			t.Fatalf("accepted conflicting target: %s", res.Text)
		}
	}
	ops, err := outbox.ReadAll(paths.OutboxFile())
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
			t.Fatalf("bad inference fields: %s", op.Payload)
		}
	}
	// An operator may supply an explicit destination independently of
	// the source Hook, but cannot expand the Hook's visibility.
	manualTarget := mcp.NewServer(paths, cfg, r, mcp.Options{Scope: "repo:example/tools", Domain: "work", DisableSpawnSync: true, Getenv: env("launch-nonce"), NowFn: func() time.Time { return now }})
	got := invokeMCPTool(t, manualTarget, "h8s_record", map[string]any{"action": "note", "title": "flags", "decision": "operator target"})
	if got.IsError || !strings.Contains(got.Text, `"scope":"repo:example/tools"`) || !strings.Contains(got.Text, "codex:alpha@t") {
		t.Fatalf("lost explicit launch target: %s", got.Text)
	}
	if got := invokeMCPTool(t, manualTarget, "h8s_recall", map[string]any{"domain": "design"}); !got.IsError {
		t.Fatal("launch cap was bypassed")
	}
	if _, err := record.Execute(t.Context(), paths, cfg, r, record.Request{Action: "note", Origin: "cli", NodeName: "desk", Scope: "workspace:general", Domain: "life", Title: "private", Decision: "private"}); err != nil {
		t.Fatal(err)
	}
	check := func(want []string) {
		t.Helper()
		for _, q := range []map[string]any{{}, {"domain": "all"}, {"scope": "workspace:general"}, {"domain": "life"}} {
			res := invokeMCPTool(t, srv, "h8s_recall", q)
			if q["domain"] == "life" && res.IsError {
				continue
			}
			var got spine.RecallResult
			if res.IsError || json.Unmarshal([]byte(res.Text), &got) != nil || !slices.Equal(got.VisibleDomains, want) || strings.Contains(res.Text, "private") {
				t.Fatalf("bad grant %v: %s", q, res.Text)
			}
		}
	}
	check([]string{"work", "design"})
	// Same logical host + instance, no native ID change in the environment.
	bind("launch-nonce", hook.HostClaude, "intermediate", "repo:example/tools", "work")
	bind("launch-nonce", hook.HostClaude, "beta", "repo:example/tools", "work")
	invoke(map[string]any{"action": "handoff", "work_key": "tools", "summary": "ready"}, "claude-code:beta", "repo:example/tools", "work")
	idle := mcp.NewServer(paths, cfg, r, mcp.Options{Cwd: dir, DisableSpawnSync: true, Getenv: env("launch-nonce"), NowFn: func() time.Time { return now }})
	sendMCPHandshakeJSONL(t, idle)
	bind("launch-nonce", hook.HostClaude, "gamma", "workspace:general", "work")
	if resp := invokeMCPTool(t, idle, "h8s_recall", map[string]any{"domain": "all"}); resp.IsError || !strings.Contains(resp.Text, `"visible_domains":["work"]`) {
		t.Fatalf("rotation widened idle connection: %s", resp.Text)
	}
	check([]string{"work"})
	manual, err := r.Recall(t.Context(), spine.RecallRequest{WorkspaceScope: "repo:example/tools", Domain: "all", Query: "private"})
	if err != nil || len(manual.Notes) != 1 {
		t.Fatalf("manual CLI lost access: %+v %v", manual, err)
	}
	if _, err = r.Recall(t.Context(), spine.RecallRequest{Domain: "all", AllowedDomains: []string{}}); err == nil {
		t.Fatal("empty ceiling became unrestricted")
	}
	// Evict the launch association. A remaining uncorrelated outbox bind is not proof.
	if err = os.Remove(paths.RecentSessionsFile()); err != nil {
		t.Fatal(err)
	}
	bind("other", hook.HostCodex, "another", "workspace:general", "life")
	if got := invokeMCPTool(t, srv, "h8s_recall", map[string]any{"domain": "all"}); !got.IsError {
		t.Fatalf("cache loss redirected the caller: %s", got.Text)
	}
}

func TestUnboundWritesNeverProjectOrApplyOnLocalSync(t *testing.T) {
	now := time.UnixMilli(1800000000000)
	paths, cfg, dir := setupMCPTestWorkspace(t, now.UnixMilli())
	cfg.Sync.Transport = config.SyncTransportLocal
	r := spine.NewReader(paths, cfg)
	defer r.Close()
	srv := mcp.NewServer(paths, cfg, r, mcp.Options{Cwd: dir, DisableSpawnSync: true, Getenv: func(string) string { return "" }, NowFn: func() time.Time { return now }})
	for _, args := range []map[string]any{
		{"action": "rule", "slot_key": "test", "statement": "pending", "category": "preference"},
		{"action": "note", "title": "test", "decision": "pending"},
		{"action": "handoff", "work_key": "test", "summary": "pending"},
	} {
		got := invokeMCPTool(t, srv, "h8s_record", args)
		var rec record.Result
		if got.IsError || json.Unmarshal([]byte(got.Text), &rec) != nil || !rec.PendingSource || !rec.PendingVerify || rec.Domain != "" || rec.Scope != "" {
			t.Fatalf("guessed a destination: %s", got.Text)
		}
	}
	for i := range 2 {
		st, err := r.LoadState(t.Context(), now.UnixMilli())
		if err != nil || len(st.OpenWorks)+len(st.SlotRules)+len(st.EventNotes) != 0 || st.PendingOutboxCount != 3 {
			t.Fatalf("pending projection leaked: %+v %v", st, err)
		}
		if i == 0 {
			res, err := syncer.RunWithOptions(t.Context(), paths, cfg, syncer.RunOptions{NowMs: now.UnixMilli()})
			if err != nil || res.Applied != 0 || res.Deferred != 3 {
				t.Fatalf("local applied pending operations: %+v %v", res, err)
			}
		}
	}
}

func TestOffRevokesPendingProjectionBeforeAndAfterPrune(t *testing.T) {
	now := time.UnixMilli(1800000000000)
	paths, cfg, _ := setupMCPTestWorkspace(t, now.UnixMilli())
	cfg.Sync.Transport = config.SyncTransportLocal
	r := spine.NewReader(paths, cfg)
	defer r.Close()
	const scope = "repo:example/off"
	const launcher = "process:private"
	bind := func(mode string) {
		t.Helper()
		_, err := hook.Run(t.Context(), paths, cfg, r, hook.Options{Host: hook.HostCodex, LauncherID: launcher, ScopeFlag: scope,
			Getenv: func(k string) string {
				if k == "H8S_MODE" {
					return mode
				}
				return ""
			},
			Stdin: strings.NewReader(`{"session_id":"sample"}`), Now: now, DisableSpawnSync: true})
		if err != nil {
			t.Fatal(err)
		}
	}
	bind("interactive")
	srv := mcp.NewServer(paths, cfg, r, mcp.Options{LauncherID: launcher, NowFn: func() time.Time { return now }, DisableSpawnSync: true, Getenv: func(string) string { return "" }})
	note := map[string]any{"action": "note", "title": "private", "decision": "hide after closing"}
	if res := invokeMCPTool(t, srv, "h8s_record", note); res.IsError {
		t.Fatal(res.Text)
	}
	assertCount := func(n int) {
		t.Helper()
		got, err := r.Recall(t.Context(), spine.RecallRequest{WorkspaceScope: scope, Query: "private"})
		if err != nil || len(got.Notes) != n {
			t.Fatalf("recall: %+v %v", got, err)
		}
		st, err := r.LoadOpeningState(t.Context(), now.UnixMilli(), scope)
		if err != nil || len(st.EventNotes) != n {
			t.Fatalf("opening: %+v %v", st, err)
		}
	}
	assertCount(1)
	now = now.Add(time.Minute)
	bind("off")
	assertCount(0)
	if res := invokeMCPTool(t, srv, "h8s_recall", map[string]any{"scope": "workspace:general", "domain": "all"}); !res.IsError {
		t.Fatal("off read succeeded")
	}
	note["session_key"] = "mcp:default"
	if res := invokeMCPTool(t, srv, "h8s_record", note); !res.IsError {
		t.Fatal("off write succeeded")
	}
	res, err := syncer.RunWithOptions(t.Context(), paths, cfg, syncer.RunOptions{NowMs: now.UnixMilli()})
	if err != nil || res.Deferred != 1 || res.Remaining != 1 {
		t.Fatal(res, err)
	}
	assertCount(0)
}

func TestWorkerUsesOwnBoundContext(t *testing.T) {
	now := time.UnixMilli(1800000000000)
	paths, cfg, _ := setupMCPTestWorkspace(t, now.UnixMilli())
	cfg.HostSessionIDEnvs = []string{"EXAMPLE_SESSION"}
	r := spine.NewReader(paths, cfg)
	defer r.Close()
	env := func(k string) string {
		return map[string]string{"EXAMPLE_SESSION": "one", "CODEX_THREAD_ID": "agent-child"}[k]
	}
	for _, h := range []struct{ scope, input string }{
		{"workspace:general", `{"session_id":"main"}`},
		{"repo:example/child", `{"session_id":"main","agent_id":"child","hook_event_name":"SubagentStart"}`},
	} {
		if _, err := hook.Run(t.Context(), paths, cfg, r, hook.Options{
			Host: hook.HostCodex, ScopeFlag: h.scope, Stdin: strings.NewReader(h.input), Getenv: func(k string) string {
				if k == "CODEX_THREAD_ID" && h.scope == "workspace:general" {
					return "main"
				}
				return env(k)
			}, Now: now, DisableSpawnSync: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	srv := mcp.NewServer(paths, cfg, r, mcp.Options{Getenv: env, NowFn: func() time.Time { return now }, DisableSpawnSync: true})
	if got := invokeMCPTool(t, srv, "h8s_recall", map[string]any{"domain": "all"}); got.IsError || !strings.Contains(got.Text, `"visible_domains":["work"]`) {
		t.Fatalf("wrong worker grant: %s", got.Text)
	}
	if got := invokeMCPTool(t, srv, "h8s_record", map[string]any{"action": "note", "title": "worker", "decision": "test"}); !got.IsError {
		t.Fatalf("worker issued a decision: %s", got.Text)
	}
	if got := invokeMCPTool(t, srv, "h8s_record", map[string]any{"action": "handoff", "work_key": "worker", "actor": "human", "summary": "done"}); got.IsError || !strings.Contains(got.Text, "codex:agent-child@t") {
		t.Fatalf("worker handoff: %s", got.Text)
	}
	ops, err := outbox.ReadAll(paths.OutboxFile())
	if err != nil || len(ops) != 3 || !strings.Contains(string(ops[2].Payload), `"actor":"worker"`) {
		t.Fatalf("incorrect actor: %+v %v", ops, err)
	}

	// An interactive Hook carrying the same dirty child variable cannot be
	// used as a fallback for the child, even before a first tool call.
	if _, err := hook.Run(t.Context(), paths, cfg, r, hook.Options{
		Host: hook.HostCodex, ScopeFlag: "workspace:general", Stdin: strings.NewReader(`{"session_id":"main"}`),
		Getenv: env, Now: now.Add(time.Second), DisableSpawnSync: true,
	}); err != nil {
		t.Fatal(err)
	}
	ambiguous := mcp.NewServer(paths, cfg, r, mcp.Options{Getenv: env, NowFn: func() time.Time { return now.Add(time.Second) }, DisableSpawnSync: true})
	if got := invokeMCPTool(t, ambiguous, "h8s_recall", map[string]any{"domain": "all"}); !got.IsError {
		t.Fatal("ambiguous worker adopted the main session")
	}
}
