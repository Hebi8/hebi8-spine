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
				"ANTIGRAVITY_CONVERSATION_ID": "stale",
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
	bind("launch-nonce", hook.HostClaude, "beta", "repo:example/tools", "work")
	invoke(map[string]any{"action": "handoff", "work_key": "tools", "summary": "ready"}, "claude-code:beta", "repo:example/tools", "work")
	bind("launch-nonce", hook.HostClaude, "gamma", "workspace:general", "work")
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
