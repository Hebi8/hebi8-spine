package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/internal/hook"
	"github.com/Hebi8/hebi8-spine/internal/mcp"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/record"
	"github.com/Hebi8/hebi8-spine/internal/store"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

func callMCPToolJSONL(t *testing.T, srv *mcp.Server, toolName string, args map[string]any) (string, bool) {
	t.Helper()
	reqBytes, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      toolName,
			"arguments": args,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := srv.Serve(context.Background(), bytes.NewReader(append(reqBytes, '\n')), &out); err != nil {
		t.Fatalf("mcp Serve: %v", err)
	}
	var resp struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &resp); err != nil {
		t.Fatalf("decode rpc response %q: %v", out.String(), err)
	}
	if len(resp.Result.Content) == 0 {
		t.Fatalf("empty tool content in %q", out.String())
	}
	return resp.Result.Content[0].Text, resp.Result.IsError
}

func sendMCPHandshakeJSONL(t *testing.T, srv *mcp.Server) {
	t.Helper()
	var in bytes.Buffer
	for i, method := range []string{"initialize", "tools/list"} {
		b, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      i + 1,
			"method":  method,
		})
		if err != nil {
			t.Fatal(err)
		}
		in.Write(b)
		in.WriteByte('\n')
	}
	var out bytes.Buffer
	if err := srv.Serve(context.Background(), &in, &out); err != nil {
		t.Fatalf("mcp handshake Serve: %v", err)
	}
}

func TestLeakedDaemonNativeEnvRejectedViaHookAmbientDetection(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "xdg-cfg"))
	t.Setenv("HEBI8XC_DIR", filepath.Join(base, "no-h8c"))
	t.Setenv("H8S_SYNC_URL", "")

	paths := config.Paths{
		ConfigDir: filepath.Join(base, "config"),
		DataDir:   filepath.Join(base, "data"),
		CacheDir:  filepath.Join(base, "cache"),
	}
	repoADir := filepath.Join(base, "work", "repo-a")
	generalDir := filepath.Join(base, "work", "general")
	otherDir := filepath.Join(base, "work", "other-general")
	for _, d := range []string{repoADir, generalDir, otherDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.NodeID = "node-desk-01"
	cfg.NodeName = "desk"
	cfg.Sync.Transport = config.SyncTransportNone
	cfg.PathRules = []config.PathRule{
		{Path: repoADir, Scope: "repo:acme/repo-a"},
	}

	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	nowMs := now.UnixMilli()

	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Init(ctx, cfg, "", nowMs-3600000); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ExportSnapshot(ctx); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()

	reader := spine.NewReader(paths, cfg)
	defer reader.Close()

	// Seed an active (<24h) binding for the old daemon session in generalDir that was explicitly bound
	// to repo:acme/repo-a, making it the SOLE binding in generalDir so Priority 5b CWD match would
	// re-select it unless rejected Priority 4 keys are excluded downstream!
	const leakedID = "11111111-2222-3333-4444-555555555555"
	const activeID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	if err := outbox.UpsertRecentSession(paths.RecentSessionsLock(), paths.RecentSessionsFile(), outbox.RecentSession{
		NodeID:      cfg.NodeID,
		NodeName:    cfg.NodeName,
		SessionKey:  "antigravity:" + leakedID,
		Host:        hook.HostAntigravity,
		Cwd:         generalDir,
		Scope:       "repo:acme/repo-a",
		Domain:      "work",
		PersonaMode: "interactive",
		BoundAt:     nowMs - 3*3600*1000,
		UpdatedAt:   nowMs - 3*3600*1000,
	}); err != nil {
		t.Fatal(err)
	}

	// A new top-level Antigravity conversation starts in otherDir while the daemon's leaked
	// single native env var ANTIGRAVITY_CONVERSATION_ID=leakedID is still present in the environment.
	inheritedEnv := func(k string) string {
		if k == "ANTIGRAVITY_CONVERSATION_ID" {
			return leakedID
		}
		return ""
	}
	stdinJSON := `{"conversationId":"` + activeID + `","isSubagent":false,"cwd":` + mustJSONString(t, otherDir) + `}`
	var hookOut bytes.Buffer
	outcome, err := hook.Run(ctx, paths, cfg, reader, hook.Options{
		Host:             hook.HostAntigravity,
		Stdin:            strings.NewReader(stdinJSON),
		Stdout:           &hookOut,
		Getenv:           inheritedEnv,
		Now:              now,
		DisableSpawnSync: true,
	})
	if err != nil {
		t.Fatalf("hook.Run: %v", err)
	}
	if outcome.SessionKey != "antigravity:"+activeID || outcome.Scope != "workspace:general" {
		t.Fatalf("unexpected hook outcome: %+v", outcome)
	}

	recent, err := outbox.ReadRecentSessions(paths.RecentSessionsFile())
	if err != nil {
		t.Fatal(err)
	}
	foundAmbient := false
	for _, r := range recent {
		if r.SessionKey == "antigravity:"+activeID && r.AmbientNativeKey == "antigravity:"+leakedID {
			foundAmbient = true
		}
	}
	if !foundAmbient {
		t.Fatalf("expected hook to record AmbientNativeKey=antigravity:%s, got %+v", leakedID, recent)
	}

	// Spawn h8s mcp in generalDir with the same leaked ANTIGRAVITY_CONVERSATION_ID=leakedID.
	// Even though leakedID is the sole binding in generalDir, neither h8s_record nor h8s_recall
	// may re-select leakedID via Priority 5b CWD fallback or borrow repo:acme/repo-a!
	srv := mcp.NewServer(paths, cfg, reader, mcp.Options{
		Cwd:              generalDir,
		Getenv:           inheritedEnv,
		ParentCwdFn:      func() string { return generalDir },
		NowFn:            func() time.Time { return now.Add(10 * time.Second) },
		DisableSpawnSync: true,
	})
	txt, isErr := callMCPToolJSONL(t, srv, "h8s_record", map[string]any{
		"action":      "note",
		"title":       "通用会话发版记录",
		"decision":    "确认被四级优先级拒绝的遗留会话不会被五级工作目录匹配重新捡回",
		"human_quote": "把这次发版结论记下来",
	})
	if isErr {
		t.Fatalf("h8s_record failed: %s", txt)
	}
	var recRes record.Result
	if err := json.Unmarshal([]byte(txt), &recRes); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(recRes.Anchor, leakedID) {
		t.Fatalf("leaked native env var hijacked anchor via Step 5 reselection: %+v", recRes)
	}
	if !strings.Contains(recRes.Anchor, "mcp:default") {
		t.Fatalf("expected mcp:default when sole CWD binding was rejected as leaked, got %+v", recRes)
	}
	if recRes.Scope != "" || recRes.Domain != "" || !recRes.PendingSource {
		t.Fatalf("unbound source acquired defaults: %+v", recRes)
	}
	if txt, denied := callMCPToolJSONL(t, srv, "h8s_recall", map[string]any{"query": "发版"}); !denied {
		t.Fatalf("unbound caller got unrestricted recall: %s", txt)
	}
}

func TestNestedCLISpawningInsideActiveParentPreservesParentIdentityAndDomainIsolation(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "xdg-cfg"))
	t.Setenv("HEBI8XC_DIR", filepath.Join(base, "no-h8c"))
	t.Setenv("H8S_SYNC_URL", "")

	paths := config.Paths{
		ConfigDir: filepath.Join(base, "config"),
		DataDir:   filepath.Join(base, "data"),
		CacheDir:  filepath.Join(base, "cache"),
	}
	boundDir := filepath.Join(base, "workspace", "bound-sub")
	mcpDir := filepath.Join(base, "workspace", "mcp-root")
	for _, d := range []string{boundDir, mcpDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.NodeID = "node-desk-nested"
	cfg.NodeName = "desk"
	cfg.Sync.Transport = config.SyncTransportNone

	t0 := time.Date(2026, 12, 16, 11, 0, 0, 0, time.UTC)
	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Init(ctx, cfg, "", t0.UnixMilli()-3600000); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ExportSnapshot(ctx); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()

	reader := spine.NewReader(paths, cfg)
	defer reader.Close()

	// Seed a life-domain note in workspace:general that MUST stay hidden from work-only repo:acme/app!
	if _, err := record.Execute(ctx, paths, cfg, reader, record.Request{
		Action:   outbox.KindNote,
		Origin:   outbox.OriginCLI,
		NodeID:   cfg.NodeID,
		NodeName: cfg.NodeName,
		Scope:    "workspace:general",
		Domain:   "life",
		Title:    "个人隐私备忘",
		Decision: "仅限个人生活域可见的记录",
		NowMs:    t0.UnixMilli() - 10000,
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Parent Codex sessionA hooks in boundDir with H8S_SCOPE=repo:acme/app.
	const parentThread = "session-parent-codex"
	var outA bytes.Buffer
	if _, err := hook.Run(ctx, paths, cfg, reader, hook.Options{LauncherID: "process:parent",
		Host:   hook.HostCodex,
		Stdin:  strings.NewReader(`{"session_id":"` + parentThread + `","cwd":` + mustJSONString(t, boundDir) + `}`),
		Stdout: &outA,
		Getenv: func(k string) string {
			switch k {
			case "CODEX_THREAD_ID":
				return parentThread
			case "H8S_SCOPE":
				return "repo:acme/app"
			default:
				return ""
			}
		},
		Now:              t0,
		DisableSpawnSync: true,
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Parent MCP server starts in mcpDir (bound.Cwd != s.cwd!) and completes ONLY initialize + tools/list
	// (ZERO prior tools/call before nested cross-host children start!).
	nowCur := t0.Add(2 * time.Second)
	parentSrv := mcp.NewServer(paths, cfg, reader, mcp.Options{LauncherID: "process:parent",
		Cwd: mcpDir,
		Getenv: func(k string) string {
			if k == "CODEX_THREAD_ID" {
				return parentThread
			}
			return ""
		},
		ParentCwdFn:      func() string { return mcpDir },
		NowFn:            func() time.Time { return nowCur },
		DisableSpawnSync: true,
	})
	sendMCPHandshakeJSONL(t, parentSrv)

	// 3. Before parentSrv makes its first tools/call, BOTH single-env (only inherited CODEX_THREAD_ID)
	// and multi-env (CLAUDE_CODE_SESSION_ID + CODEX_THREAD_ID) nested Claude children hook in mcpDir!
	for i, envFn := range []func(string) string{
		func(k string) string {
			if k == "CODEX_THREAD_ID" {
				return parentThread
			}
			return ""
		},
		func(k string) string {
			switch k {
			case "CLAUDE_CODE_SESSION_ID":
				return "nested-claude-multi"
			case "CODEX_THREAD_ID":
				return parentThread
			default:
				return ""
			}
		},
	} {
		sid := "nested-claude-single"
		if i == 1 {
			sid = "nested-claude-multi"
		}
		var outChild bytes.Buffer
		if _, err := hook.Run(ctx, paths, cfg, reader, hook.Options{
			Host:             hook.HostClaude,
			Stdin:            strings.NewReader(`{"session_id":"` + sid + `","cwd":` + mustJSONString(t, mcpDir) + `}`),
			Stdout:           &outChild,
			Getenv:           envFn,
			Now:              t0.Add(time.Duration(5+i) * time.Second),
			DisableSpawnSync: true,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// 4. Parent parentSrv MUST preserve its own codex:parentThread identity and work-only repo:acme/app scope
	// even though it had made no prior tool calls and its MCP CWD differs from boundDir!
	nowCur = t0.Add(10 * time.Second)
	txt2, isErr := callMCPToolJSONL(t, parentSrv, "h8s_record", map[string]any{
		"action":   "handoff",
		"work_key": "wk:parent-after-nested",
		"summary":  "父会话在首次工具调用前启动跨目录嵌套子会话后仍保持自身身份与工程域隔离",
	})
	if isErr {
		t.Fatalf("parent post-nested handoff failed: %s", txt2)
	}
	var res2 record.Result
	_ = json.Unmarshal([]byte(txt2), &res2)
	if !strings.Contains(res2.Anchor, "codex:"+parentThread) || res2.Scope != "repo:acme/app" || res2.Domain != "work" {
		t.Fatalf("running parent MCP session was hijacked by nested child CLI: %+v", res2)
	}

	recallTxt, isErr := callMCPToolJSONL(t, parentSrv, "h8s_recall", map[string]any{
		"query": "个人隐私备忘",
	})
	if isErr {
		t.Fatalf("parent h8s_recall failed: %s", recallTxt)
	}
	var recallRes spine.RecallResult
	_ = json.Unmarshal([]byte(recallTxt), &recallRes)
	if !reflect.DeepEqual(recallRes.VisibleDomains, []string{"work"}) || len(recallRes.Notes) != 0 {
		t.Fatalf("parent work-only MCP session leaked life domain after nested CLI hook: %+v", recallRes)
	}

	// 5. Meanwhile, if the established parent itself transitions to PersonaMode == "off", off-blocking MUST still take effect!
	if err := outbox.UpsertRecentSession(paths.RecentSessionsLock(), paths.RecentSessionsFile(), outbox.RecentSession{
		NodeID: cfg.NodeID, NodeName: cfg.NodeName, SessionKey: "codex:" + parentThread,
		Host: hook.HostCodex, Cwd: boundDir, Scope: "repo:acme/app", Domain: "work",
		PersonaMode: "off", BoundAt: t0.UnixMilli(), UpdatedAt: t0.Add(12 * time.Second).UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	nowCur = t0.Add(15 * time.Second)
	txtOff, isErr := callMCPToolJSONL(t, parentSrv, "h8s_record", map[string]any{
		"action":   "handoff",
		"work_key": "wk:parent-turned-off",
		"summary":  "验证已建立父会话切为隐私关闭态后拒绝记录",
	})
	if !isErr || !strings.Contains(txtOff, "off") {
		t.Fatalf("expected off to reject writes: %s", txtOff)
	}
	if txt, denied := callMCPToolJSONL(t, parentSrv, "h8s_recall", map[string]any{"domain": "all"}); !denied {
		t.Fatalf("off session could read: %s", txt)
	}
}

func TestFreshUnboundNativeSessionWinsOverOlderSameDirBinding(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "xdg-cfg"))
	t.Setenv("HEBI8XC_DIR", filepath.Join(base, "no-h8c"))
	t.Setenv("H8S_SYNC_URL", "")

	paths := config.Paths{
		ConfigDir: filepath.Join(base, "config"),
		DataDir:   filepath.Join(base, "data"),
		CacheDir:  filepath.Join(base, "cache"),
	}
	repoADir := filepath.Join(base, "work", "repo-a")
	if err := os.MkdirAll(repoADir, 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.NodeID = "node-desk-fresh"
	cfg.NodeName = "desk"
	cfg.Sync.Transport = config.SyncTransportNone
	cfg.PathRules = []config.PathRule{
		{Path: repoADir, Scope: "repo:acme/repo-a"},
	}

	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	nowMs := now.UnixMilli()

	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Init(ctx, cfg, "", nowMs-3600000); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ExportSnapshot(ctx); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()

	reader := spine.NewReader(paths, cfg)
	defer reader.Close()

	// Seed an older active binding in repoADir from an earlier conversation 10 minutes ago.
	const olderConv = "44444444-5555-6666-7777-888888888888"
	if err := outbox.UpsertRecentSession(paths.RecentSessionsLock(), paths.RecentSessionsFile(), outbox.RecentSession{
		NodeID:      cfg.NodeID,
		NodeName:    cfg.NodeName,
		SessionKey:  "antigravity:" + olderConv,
		Host:        hook.HostAntigravity,
		Cwd:         repoADir,
		Scope:       "repo:acme/repo-a",
		Domain:      "work",
		PersonaMode: "interactive",
		BoundAt:     nowMs - 10*60*1000,
		UpdatedAt:   nowMs - 10*60*1000,
	}); err != nil {
		t.Fatal(err)
	}

	// A brand-new legitimate Codex session starts in repoADir with CODEX_THREAD_ID=freshThread
	// before any hook binding exists for freshThread. It has zero leakage/expiry evidence and
	// MUST NOT be displaced by olderConv. Wait for its own Hook.
	const freshThread = "019a0000-bbbb-7ccc-8ddd-eeeeeeeeeeee"
	srv := mcp.NewServer(paths, cfg, reader, mcp.Options{
		Cwd: repoADir,
		Getenv: func(k string) string {
			if k == "CODEX_THREAD_ID" {
				return freshThread
			}
			return ""
		},
		ParentCwdFn:      func() string { return repoADir },
		NowFn:            func() time.Time { return now },
		DisableSpawnSync: true,
	})
	txt, isErr := callMCPToolJSONL(t, srv, "h8s_record", map[string]any{
		"action":   "handoff",
		"work_key": "wk:fresh-unbound-codex",
		"summary":  "验证尚未写入本地绑定的全新原生会话不会被同目录旧会话挤掉",
	})
	if isErr {
		t.Fatalf("fresh session handoff failed: %s", txt)
	}
	var res record.Result
	if err := json.Unmarshal([]byte(txt), &res); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Anchor, "mcp:default") || res.Domain != "" || !res.PendingSource {
		t.Fatalf("unbound session misattributed: %+v", res)
	}
	if _, err := hook.Run(ctx, paths, cfg, reader, hook.Options{
		Host: hook.HostCodex, Stdin: strings.NewReader(`{"session_id":"` + freshThread + `","cwd":` + mustJSONString(t, repoADir) + `}`), Now: now, DisableSpawnSync: true,
		Getenv: func(k string) string {
			if k == "CODEX_THREAD_ID" {
				return freshThread
			}
			return ""
		},
	}); err != nil {
		t.Fatal(err)
	}
	txt, isErr = callMCPToolJSONL(t, srv, "h8s_record", map[string]any{"action": "handoff", "work_key": "wk:fresh", "summary": "ready"})
	if isErr || json.Unmarshal([]byte(txt), &res) != nil || !strings.Contains(res.Anchor, "codex:"+freshThread) || res.Scope != "repo:acme/repo-a" || res.Domain != "work" {
		t.Fatalf("fresh hook not adopted: %s", txt)
	}
}

func TestNativeEnvExpiredOver24HoursScopeConflictAndOffBlocking(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "xdg-cfg"))
	t.Setenv("HEBI8XC_DIR", filepath.Join(base, "no-h8c"))
	t.Setenv("H8S_SYNC_URL", "")

	paths := config.Paths{
		ConfigDir: filepath.Join(base, "config"),
		DataDir:   filepath.Join(base, "data"),
		CacheDir:  filepath.Join(base, "cache"),
	}
	repoADir := filepath.Join(base, "work", "repo-a")
	repoBDir := filepath.Join(base, "work", "repo-b")
	repoCDir := filepath.Join(base, "work", "repo-c")
	generalDir := filepath.Join(base, "work", "general")
	for _, d := range []string{repoADir, repoBDir, repoCDir, generalDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.NodeID = "node-desk-02"
	cfg.NodeName = "desk"
	cfg.Sync.Transport = config.SyncTransportNone
	cfg.PathRules = []config.PathRule{
		{Path: repoADir, Scope: "repo:acme/repo-a"},
		{Path: repoBDir, Scope: "repo:acme/repo-b"},
		{Path: repoCDir, Scope: "repo:acme/repo-c"},
	}

	now := time.Date(2026, 12, 16, 14, 0, 0, 0, time.UTC)
	nowMs := now.UnixMilli()

	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Init(ctx, cfg, "", nowMs-3600000); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ExportSnapshot(ctx); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()

	reader := spine.NewReader(paths, cfg)
	defer reader.Close()

	// 1. Seed a >24h expired session in recent_sessions.json -> must be rejected as stale daemon env.
	const expiredThread = "01900000-1111-7222-8333-444444444444"
	if err := outbox.UpsertRecentSession(paths.RecentSessionsLock(), paths.RecentSessionsFile(), outbox.RecentSession{
		NodeID:      cfg.NodeID,
		NodeName:    cfg.NodeName,
		SessionKey:  "codex:" + expiredThread,
		Host:        hook.HostCodex,
		Cwd:         repoADir,
		Scope:       "repo:acme/repo-a",
		Domain:      "work",
		PersonaMode: "interactive",
		BoundAt:     nowMs - 30*3600*1000,
		UpdatedAt:   nowMs - 30*3600*1000,
	}); err != nil {
		t.Fatal(err)
	}

	srvExpired := mcp.NewServer(paths, cfg, reader, mcp.Options{
		Cwd: generalDir,
		Getenv: func(k string) string {
			if k == "CODEX_THREAD_ID" {
				return expiredThread
			}
			return ""
		},
		ParentCwdFn:      func() string { return generalDir },
		NowFn:            func() time.Time { return now },
		DisableSpawnSync: true,
	})
	txt, isErr := callMCPToolJSONL(t, srvExpired, "h8s_record", map[string]any{
		"action":   "handoff",
		"work_key": "wk:expired-env-check",
		"summary":  "验证超过二十四小时的遗留环境变量不会抢占会话归属",
	})
	if isErr {
		t.Fatalf("handoff failed: %s", txt)
	}
	var resExpired record.Result
	_ = json.Unmarshal([]byte(txt), &resExpired)
	if !strings.Contains(resExpired.Anchor, "mcp:default") || resExpired.Scope != "" || resExpired.Domain != "" || !resExpired.PendingSource {
		t.Fatalf("expected >24h expired CODEX_THREAD_ID to stay unbound, got %+v", resExpired)
	}

	// 2a. Scope-conflicting native key whose CWD happens to equal repoCDir (e.g. previously bound with
	// explicit --scope repo:acme/repo-a in repoCDir) must NOT be re-selected by Priority 5b CWD match!
	const repoCWrongScopeConv = "33333333-4444-5555-6666-777777777777"
	if err := outbox.UpsertRecentSession(paths.RecentSessionsLock(), paths.RecentSessionsFile(), outbox.RecentSession{
		NodeID: cfg.NodeID, NodeName: cfg.NodeName, SessionKey: "antigravity:" + repoCWrongScopeConv,
		Host: hook.HostAntigravity, Cwd: repoCDir, Scope: "repo:acme/repo-a", Domain: "work",
		PersonaMode: "interactive", BoundAt: nowMs - 20*60*1000, UpdatedAt: nowMs - 20*60*1000,
	}); err != nil {
		t.Fatal(err)
	}
	srvConflictSameDir := mcp.NewServer(paths, cfg, reader, mcp.Options{
		Cwd: repoCDir,
		Getenv: func(k string) string {
			if k == "ANTIGRAVITY_CONVERSATION_ID" {
				return repoCWrongScopeConv
			}
			return ""
		},
		ParentCwdFn:      func() string { return repoCDir },
		NowFn:            func() time.Time { return now },
		DisableSpawnSync: true,
	})
	txt, isErr = callMCPToolJSONL(t, srvConflictSameDir, "h8s_record", map[string]any{
		"action":   "handoff",
		"work_key": "wk:repo-c-no-reselect",
		"summary":  "验证因场域冲突被拒的原生键不会被同目录回退再次选中",
	})
	if isErr {
		t.Fatalf("repo-c handoff failed: %s", txt)
	}
	var resConflictSameDir record.Result
	_ = json.Unmarshal([]byte(txt), &resConflictSameDir)
	if !strings.Contains(resConflictSameDir.Anchor, "mcp:default") || resConflictSameDir.Scope != "" || !resConflictSameDir.PendingSource {
		t.Fatalf("expected scope-conflicted key in repoCDir to stay unbound, got %+v", resConflictSameDir)
	}

	// 2b. Active (<24h) session bound to repo:acme/repo-a while MCP server runs in repo:acme/repo-b
	// with a valid repo-b active session -> neither directory nor environment is proof.
	const repoAConv = "22222222-3333-4444-5555-666666666666"
	const repoBConv = "77777777-8888-9999-aaaa-bbbbbbbbbbbb"
	for _, entry := range []outbox.RecentSession{
		{
			NodeID: cfg.NodeID, NodeName: cfg.NodeName, SessionKey: "antigravity:" + repoAConv,
			Host: hook.HostAntigravity, Cwd: repoADir, Scope: "repo:acme/repo-a", Domain: "work",
			PersonaMode: "interactive", BoundAt: nowMs - 30*60*1000, UpdatedAt: nowMs - 30*60*1000,
		},
		{
			NodeID: cfg.NodeID, NodeName: cfg.NodeName, SessionKey: "codex:" + repoBConv,
			Host: hook.HostCodex, Cwd: repoBDir, Scope: "repo:acme/repo-b", Domain: "work",
			PersonaMode: "interactive", BoundAt: nowMs - 5*60*1000, UpdatedAt: nowMs - 5*60*1000,
		},
	} {
		if err := outbox.UpsertRecentSession(paths.RecentSessionsLock(), paths.RecentSessionsFile(), entry); err != nil {
			t.Fatal(err)
		}
	}

	srvConflict := mcp.NewServer(paths, cfg, reader, mcp.Options{
		Cwd: repoBDir,
		Getenv: func(k string) string {
			if k == "ANTIGRAVITY_CONVERSATION_ID" {
				return repoAConv
			}
			return ""
		},
		ParentCwdFn:      func() string { return repoBDir },
		NowFn:            func() time.Time { return now },
		DisableSpawnSync: true,
	})
	txt, isErr = callMCPToolJSONL(t, srvConflict, "h8s_record", map[string]any{
		"action":   "handoff",
		"work_key": "wk:repo-b-handoff",
		"summary":  "验证跨仓库环境变量冲突时不自动认领任何会话",
	})
	if isErr {
		t.Fatalf("conflict handoff failed: %s", txt)
	}
	var resConflict record.Result
	_ = json.Unmarshal([]byte(txt), &resConflict)
	if !strings.Contains(resConflict.Anchor, "mcp:default") || resConflict.Scope != "" || !resConflict.PendingSource {
		t.Fatalf("expected neither ambient session, got %+v", resConflict)
	}

	// 3. Active PersonaMode == "off" session MUST immediately block
	// BOTH via native env var AND via explicit arguments.session_key / --session-key!
	const offSid = "off-session-9999"
	if err := outbox.UpsertRecentSession(paths.RecentSessionsLock(), paths.RecentSessionsFile(), outbox.RecentSession{
		NodeID: cfg.NodeID, NodeName: cfg.NodeName, SessionKey: "claude-code:" + offSid,
		Host: hook.HostClaude, Cwd: repoBDir, Scope: "repo:acme/repo-b", Domain: "work",
		PersonaMode: "off", BoundAt: nowMs - 10*1000, UpdatedAt: nowMs - 10*1000,
	}); err != nil {
		t.Fatal(err)
	}
	srvOff := mcp.NewServer(paths, cfg, reader, mcp.Options{
		Cwd: generalDir,
		Getenv: func(k string) string {
			if k == "CLAUDE_CODE_SESSION_ID" {
				return offSid
			}
			return ""
		},
		ParentCwdFn:      func() string { return repoBDir },
		NowFn:            func() time.Time { return now },
		DisableSpawnSync: true,
	})
	txt, isErr = callMCPToolJSONL(t, srvOff, "h8s_record", map[string]any{
		"action":   "handoff",
		"work_key": "wk:off-check",
		"summary":  "验证隐私关闭态原生会话禁止回退猜其他会话或借用场域",
	})
	if !isErr || !strings.Contains(txt, "off") {
		t.Fatalf("off handoff was not blocked: %s", txt)
	}
	txtExplicitOff, isErr := callMCPToolJSONL(t, srvOff, "h8s_record", map[string]any{
		"action":      "handoff",
		"session_key": "claude-code:" + offSid,
		"work_key":    "wk:off-explicit-check",
		"summary":     "验证显式传入已处于隐私关闭态的会话键同样阻止写入",
	})
	if !isErr || !strings.Contains(txtExplicitOff, "off") {
		t.Fatalf("explicit off handoff was not blocked: %s", txtExplicitOff)
	}
}

func TestRecordToolSchemaIncludesRuneCapsWithin450TokenBudget(t *testing.T) {
	tools := mcp.ToolDefinitions()
	raw, err := json.Marshal(tools)
	if err != nil {
		t.Fatal(err)
	}
	if toks := guard.EstimateTokens(string(raw)); toks >= 450 {
		t.Fatalf("expected MCP tool definitions < 450 tokens, got %d", toks)
	}
	var recordTool mcp.ToolDefinition
	for _, td := range tools {
		if td.Name == "h8s_record" {
			recordTool = td
		}
	}
	for _, want := range []string{"premise<=90", "pending_verify", "op_id", "h8s_recall"} {
		if !strings.Contains(recordTool.Description, want) {
			t.Fatalf("missing %q in h8s_record description %q", want, recordTool.Description)
		}
	}
	var schema struct {
		Properties map[string]struct {
			Type      string `json:"type"`
			MaxLength int    `json:"maxLength"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(recordTool.InputSchema, &schema); err != nil {
		t.Fatalf("unmarshal h8s_record inputSchema: %v", err)
	}
	wantCaps := map[string]int{
		"statement":    140,
		"premise":      100,
		"title":        60,
		"decision":     180,
		"tech_why":     180,
		"human_quote":  90,
		"pain_summary": 120,
		"summary":      160,
		"next_step":    140,
		"reason":       120,
	}
	for field, capVal := range wantCaps {
		prop, ok := schema.Properties[field]
		if !ok || prop.Type != "string" || prop.MaxLength != capVal {
			t.Fatalf("h8s_record schema property %q = %+v, want string with maxLength=%d", field, prop, capVal)
		}
	}
}

func mustJSONString(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
