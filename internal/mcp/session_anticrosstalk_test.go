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

	// Now a new top-level Codex conversation starts in otherDir while both its own CODEX_THREAD_ID
	// and the daemon's leaked ANTIGRAVITY_CONVERSATION_ID=leakedID are present in the environment.
	hookEnv := func(k string) string {
		switch k {
		case "ANTIGRAVITY_CONVERSATION_ID":
			return leakedID
		case "CODEX_THREAD_ID":
			return activeID
		default:
			return ""
		}
	}
	stdinJSON := `{"session_id":"` + activeID + `","cwd":` + mustJSONString(t, otherDir) + `}`
	var hookOut bytes.Buffer
	outcome, err := hook.Run(ctx, paths, cfg, reader, hook.Options{
		Host:             hook.HostCodex,
		Stdin:            strings.NewReader(stdinJSON),
		Stdout:           &hookOut,
		Getenv:           hookEnv,
		Now:              now,
		DisableSpawnSync: true,
	})
	if err != nil {
		t.Fatalf("hook.Run: %v", err)
	}
	if outcome.SessionKey != "codex:"+activeID || outcome.Scope != "workspace:general" {
		t.Fatalf("unexpected hook outcome: %+v", outcome)
	}

	recent, err := outbox.ReadRecentSessions(paths.RecentSessionsFile())
	if err != nil {
		t.Fatal(err)
	}
	foundAmbient := false
	for _, r := range recent {
		if r.SessionKey == "codex:"+activeID && r.AmbientNativeKey == "antigravity:"+leakedID {
			foundAmbient = true
		}
	}
	if !foundAmbient {
		t.Fatalf("expected hook to record AmbientNativeKey=antigravity:%s, got %+v", leakedID, recent)
	}

	// Spawn h8s mcp in generalDir with ONLY the leaked ANTIGRAVITY_CONVERSATION_ID=leakedID.
	// Even though leakedID is the sole binding in generalDir, neither h8s_record nor h8s_recall
	// may re-select leakedID via Priority 5b CWD fallback or borrow repo:acme/repo-a!
	leakedOnlyEnv := func(k string) string {
		if k == "ANTIGRAVITY_CONVERSATION_ID" {
			return leakedID
		}
		return ""
	}
	srv := mcp.NewServer(paths, cfg, reader, mcp.Options{
		Cwd:              generalDir,
		Getenv:           leakedOnlyEnv,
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
	if recRes.Scope != "workspace:general" {
		t.Fatalf("expected scope workspace:general (not poisoned repo:acme/repo-a), got %q", recRes.Scope)
	}

	recallTxt, isErr := callMCPToolJSONL(t, srv, "h8s_recall", map[string]any{
		"query": "发版",
	})
	if isErr {
		t.Fatalf("h8s_recall failed: %s", recallTxt)
	}
	var recallRes spine.RecallResult
	if err := json.Unmarshal([]byte(recallTxt), &recallRes); err != nil {
		t.Fatal(err)
	}
	// In companion profile, workspace:general exposes ["work", "life"], whereas repo:acme/repo-a exposes only ["work"].
	wantDomains := []string{"work", "life"}
	if !reflect.DeepEqual(recallRes.VisibleDomains, wantDomains) {
		t.Fatalf("expected recall workspace scope to remain workspace:general (domains=%v), got %v", wantDomains, recallRes.VisibleDomains)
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
	// MUST be honored instead of being displaced by olderConv!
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
	if !strings.Contains(res.Anchor, "codex:"+freshThread) {
		t.Fatalf("expected fresh unbound native session codex:%s to win, got %+v", freshThread, res)
	}
	if res.Scope != "repo:acme/repo-a" {
		t.Fatalf("expected scope repo:acme/repo-a, got %q", res.Scope)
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
	if !strings.Contains(resExpired.Anchor, "mcp:default") || resExpired.Scope != "workspace:general" {
		t.Fatalf("expected >24h expired CODEX_THREAD_ID to fall back to mcp:default + workspace:general, got %+v", resExpired)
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
	if !strings.Contains(resConflictSameDir.Anchor, "mcp:default") || resConflictSameDir.Scope != "repo:acme/repo-c" {
		t.Fatalf("expected scope-conflicted key in repoCDir to fall back to mcp:default + repo:acme/repo-c, got %+v", resConflictSameDir)
	}

	// 2b. Active (<24h) session bound to repo:acme/repo-a while MCP server runs in repo:acme/repo-b
	// with a valid repo-b active session -> rejects repoAConv and resolves to codex:repoBConv!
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
		"summary":  "验证跨仓库环境变量冲突时自动回退到当前工作区真实活跃会话",
	})
	if isErr {
		t.Fatalf("conflict handoff failed: %s", txt)
	}
	var resConflict record.Result
	_ = json.Unmarshal([]byte(txt), &resConflict)
	if !strings.Contains(resConflict.Anchor, "codex:"+repoBConv) || resConflict.Scope != "repo:acme/repo-b" {
		t.Fatalf("expected repo-b active binding codex:%s with scope repo:acme/repo-b, got %+v", repoBConv, resConflict)
	}

	// 3. Active PersonaMode == "off" native session env var must immediately hard-block to mcp:default (no scope borrow, no CWD fallthrough).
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
	if isErr {
		t.Fatalf("off handoff failed: %s", txt)
	}
	var resOff record.Result
	_ = json.Unmarshal([]byte(txt), &resOff)
	if !strings.Contains(resOff.Anchor, "mcp:default") || resOff.Scope != "workspace:general" {
		t.Fatalf("expected off native session to block to mcp:default + workspace:general, got %+v", resOff)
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
	var recordDesc string
	for _, td := range tools {
		if td.Name == "h8s_record" {
			recordDesc = td.Description
		}
	}
	for _, want := range []string{"statement<=140", "premise<=90", "title<=60", "decision<=180", "human_quote<=90", "summary<=160", "next_step<=140", "reason<=120"} {
		if !strings.Contains(recordDesc, want) {
			t.Fatalf("missing rune cap %q in h8s_record description %q", want, recordDesc)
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
