package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/internal/hook"
	"github.com/Hebi8/hebi8-spine/internal/mcp"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/store"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

func TestMCPToolSchemaBudgetUnder450Tokens(t *testing.T) {
	tools := mcp.ToolDefinitions()
	if len(tools) != 2 {
		t.Fatalf("expected exactly 2 MCP tools, got %d", len(tools))
	}
	raw, err := json.Marshal(tools)
	if err != nil {
		t.Fatal(err)
	}
	toks := guard.EstimateTokens(string(raw))
	if toks >= 450 {
		t.Fatalf("MCP tool definitions exceed 450 tokens: got %d tokens", toks)
	}
}

func TestMCPToolsListAnnotations(t *testing.T) {
	paths, cfg, _ := setupMCPTestWorkspace(t, time.Now().UnixMilli())
	reader := spine.NewReader(paths, cfg)
	defer reader.Close()
	srv := mcp.NewServer(paths, cfg, reader, mcp.Options{DisableSpawnSync: true})

	var out bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`+"\n"), &out); err != nil {
		t.Fatalf("Serve tools/list: %v", err)
	}

	var resp struct {
		Result struct {
			Tools []struct {
				Name        string          `json:"name"`
				Annotations map[string]bool `json:"annotations"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &resp); err != nil {
		t.Fatalf("decode tools/list response %q: %v", out.String(), err)
	}

	want := map[string]map[string]bool{
		"h8s_recall": {
			"readOnlyHint":    true,
			"destructiveHint": false,
			"openWorldHint":   false,
		},
		"h8s_record": {
			"readOnlyHint":    false,
			"destructiveHint": false,
			"openWorldHint":   false,
		},
	}

	if len(resp.Result.Tools) != len(want) {
		t.Fatalf("expected %d tools, got %d", len(want), len(resp.Result.Tools))
	}
	for _, tool := range resp.Result.Tools {
		expected, ok := want[tool.Name]
		if !ok {
			t.Fatalf("unexpected tool %q", tool.Name)
		}
		if len(tool.Annotations) != len(expected) {
			t.Fatalf("tool %q annotations = %v, want %v", tool.Name, tool.Annotations, expected)
		}
		for k, v := range expected {
			got, exists := tool.Annotations[k]
			if !exists || got != v {
				t.Errorf("tool %q annotation %q = (%v, exists=%v), want %v", tool.Name, k, got, exists, v)
			}
		}
	}
}

func TestMCPJSONRPCBothFramingsAndAll5Actions(t *testing.T) {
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
	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.NodeID = "abcdef0123456789"
	cfg.NodeName = "laptop-pro"
	cfg.Sync.Transport = config.SyncTransportNone

	nowMs := time.Now().UnixMilli()
	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Init(ctx, cfg, "", nowMs); err != nil {
		t.Fatal(err)
	}
	tx, err := w.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	propCreated := nowMs - 60000
	propID, err := store.InsertProposal(ctx, tx, cfg, store.ProposalInput{
		ID: "prop_20261204_01", Domain: "work", Kind: "manual_tune", Reason: "stable_pattern",
		TargetKey: "cfg:quiet", Summary: "测试提案", Anchors: []string{"cli://desk@t1796382000000"}, CreatedAt: propCreated,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ExportSnapshot(ctx); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()

	reader := spine.NewReader(paths, cfg)
	defer reader.Close()
	srv := mcp.NewServer(paths, cfg, reader, mcp.Options{
		Scope:            "repo:acme/sync-bus",
		Domain:           "work",
		SessionKey:       "claude-code:mcp123",
		DisableSpawnSync: true,
	})

	// ---- Test 1: Content-Length framing (initialize + tools/list) ----
	reqInit := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`
	reqNotif := `{"jsonrpc":"2.0","method":"notifications/initialized"}`
	reqList := `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`
	var framedIn bytes.Buffer
	for _, m := range []string{reqInit, reqNotif, reqList} {
		fmt.Fprintf(&framedIn, "Content-Length: %d\r\n\r\n%s", len(m), m)
	}
	var framedOut bytes.Buffer
	if err := srv.Serve(ctx, &framedIn, &framedOut); err != nil {
		t.Fatalf("Serve framed: %v", err)
	}
	if !strings.Contains(framedOut.String(), "Content-Length:") || !strings.Contains(framedOut.String(), "h8s_recall") || !strings.Contains(framedOut.String(), "h8s_record") {
		t.Fatalf("unexpected framed response: %s", framedOut.String())
	}
	if !strings.Contains(framedOut.String(), `"serverInfo":{"name":"h8s","version":"0.1.0"}`) {
		t.Fatalf("unexpected server version: %s", framedOut.String())
	}

	// ---- Test 2: JSONL framing covering all 5 record actions, secret rejection, and immediate linearizable recall ----
	jsonlMsgs := []string{
		// 1. h8s_record rule
		`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"h8s_record","arguments":{"action":"rule","slot_key":"rl:mcp-test","category":"redline","statement":"禁止在热路径调用网络"}}}`,
		// 2. h8s_record note
		`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"h8s_record","arguments":{"action":"note","title":"快照协议","decision":"统一导出物理十表快照","human_quote":"就导十张表"}}}`,
		// 3. h8s_record handoff
		`{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"h8s_record","arguments":{"action":"handoff","work_key":"wk:mcp","summary":"MCP 验证中","next_step":"完成收尾"}}}`,
		// 4. h8s_record retract
		`{"jsonrpc":"2.0","id":13,"method":"tools/call","params":{"name":"h8s_record","arguments":{"action":"retract","target_id":"slot:rl:mcp-test","reason":"测试退役"}}}`,
		// 5. h8s_record proposal (valid expected_created_at)
		fmt.Sprintf(`{"jsonrpc":"2.0","id":14,"method":"tools/call","params":{"name":"h8s_record","arguments":{"action":"proposal","target_id":%q,"verdict":"approve","expected_created_at":%d}}}`, propID, propCreated),
		// 6. h8s_record secret rejection
		`{"jsonrpc":"2.0","id":15,"method":"tools/call","params":{"name":"h8s_record","arguments":{"action":"note","title":"泄露","decision":"api key sk-` + `1234567890abcdefghijklmnop"}}}`,
		// 7. h8s_recall immediately sees pending note and handoff via 3-step read order!
		`{"jsonrpc":"2.0","id":16,"method":"tools/call","params":{"name":"h8s_recall","arguments":{"query":"物理十表"}}}`,
	}

	var jsonlOut bytes.Buffer
	if err := srv.Serve(ctx, strings.NewReader(strings.Join(jsonlMsgs, "\n")+"\n"), &jsonlOut); err != nil {
		t.Fatalf("Serve jsonl: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(jsonlOut.String()), "\n")
	if len(lines) != len(jsonlMsgs) {
		t.Fatalf("expected %d responses, got %d:\n%s", len(jsonlMsgs), len(lines), jsonlOut.String())
	}

	type toolResp struct {
		ID     int `json:"id"`
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}

	for _, line := range lines {
		var r toolResp
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("decode response line %q: %v", line, err)
		}
		text := r.Result.Content[0].Text
		switch r.ID {
		case 10, 11, 12, 13, 14:
			if r.Result.IsError {
				t.Errorf("call id=%d unexpectedly errored: %s", r.ID, text)
			}
			if !strings.Contains(text, "h8c://laptop-pro/claude-code:mcp123@t") {
				t.Errorf("call id=%d missing expected MCP @t anchor: %s", r.ID, text)
			}
		case 15:
			if !r.Result.IsError || !strings.Contains(text, "secret guard") {
				t.Errorf("call id=15 should reject secret: isErr=%v text=%s", r.Result.IsError, text)
			}
		case 16:
			if r.Result.IsError || !strings.Contains(text, "统一导出物理十表快照") || !strings.Contains(text, `"pending_verify":true`) {
				t.Errorf("call id=16 recall failed to see pending MCP note overlay: %s", text)
			}
		}
	}

	// Verify 5 ops persisted in outbox.jsonl with origin=mcp
	ops, err := outbox.ReadAll(paths.OutboxFile())
	if err != nil {
		t.Fatal(err)
	}
	if len(ops) != 5 {
		t.Fatalf("expected 5 valid ops in outbox.jsonl, got %d", len(ops))
	}

	// Verify JSON-RPC 2.0 parse error (-32700) explicitly emits "id":null.
	var parseErrOut bytes.Buffer
	if err := srv.Serve(ctx, strings.NewReader("{malformed-json\n"), &parseErrOut); err != nil {
		t.Fatalf("Serve malformed json: %v", err)
	}
	if !strings.Contains(parseErrOut.String(), `"id":null`) || !strings.Contains(parseErrOut.String(), `-32700`) {
		t.Fatalf("JSON-RPC parse error must include explicit \"id\":null and code -32700, got: %s", parseErrOut.String())
	}
}

type mcpToolCallResult struct {
	IsError bool
	Text    string
}

func invokeMCPTool(t *testing.T, srv *mcp.Server, name string, args map[string]any) mcpToolCallResult {
	t.Helper()
	reqObj := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": args,
		},
	}
	rawReq, err := json.Marshal(reqObj)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(string(rawReq)+"\n"), &out); err != nil {
		t.Fatalf("Serve %s: %v", name, err)
	}
	var resp struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &resp); err != nil {
		t.Fatalf("decode response %q: %v", out.String(), err)
	}
	text := ""
	if len(resp.Result.Content) > 0 {
		text = resp.Result.Content[0].Text
	}
	return mcpToolCallResult{IsError: resp.Result.IsError, Text: text}
}

func setupMCPTestWorkspace(t *testing.T, nowMs int64) (config.Paths, *config.Config, string) {
	t.Helper()
	ctx := context.Background()
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "xdg-cfg"))
	t.Setenv("HEBI8XC_DIR", filepath.Join(base, "no-h8c"))
	t.Setenv("H8S_SYNC_URL", "")
	t.Setenv("H8S_SCOPE", "")
	t.Setenv("H8S_MODE", "")
	t.Setenv("H8S_SESSION_KEY", "")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("CODEX_THREAD_ID", "")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "")

	paths := config.Paths{
		ConfigDir: filepath.Join(base, "config"),
		DataDir:   filepath.Join(base, "data"),
		CacheDir:  filepath.Join(base, "cache"),
	}
	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.NodeID = "node0123456789ab"
	cfg.NodeName = "laptop-pro"
	cfg.Sync.Transport = config.SyncTransportNone

	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Init(ctx, cfg, "", nowMs); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ExportSnapshot(ctx); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	return paths, cfg, base
}

func makeFakeGitRepo(t *testing.T, dir, remoteSlug string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	content := fmt.Sprintf("[remote \"origin\"]\n\turl = https://github.com/%s.git\n", remoteSlug)
	if err := os.WriteFile(filepath.Join(dir, ".git", "config"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestMCPSessionKeyPriorityAndValidation(t *testing.T) {
	now := time.UnixMilli(1796500000000)

	// Verify tools/list exposes session_key on h8s_record.
	tools := mcp.ToolDefinitions()
	if !strings.Contains(string(tools[1].InputSchema), `"session_key":{"type":"string"}`) {
		t.Fatalf("h8s_record schema missing session_key property: %s", string(tools[1].InputSchema))
	}

	t.Run("arguments_session_key_valid_and_invalid_no_fallback", func(t *testing.T) {
		paths, cfg, base := setupMCPTestWorkspace(t, now.UnixMilli())
		reader := spine.NewReader(paths, cfg)
		defer reader.Close()

		srv := mcp.NewServer(paths, cfg, reader, mcp.Options{
			Scope:            "repo:acme/sync-bus",
			SessionKey:       "claude-code:flag-fallback",
			Cwd:              base,
			DisableSpawnSync: true,
			Getenv: func(k string) string {
				if k == "H8S_SESSION_KEY" {
					return "codex:env-fallback"
				}
				return ""
			},
			ParentCwdFn: func() string { return "" },
			NowFn:       func() time.Time { return now },
		})

		// A key supplied by the tool can confirm the operator binding, never replace it.
		mismatch := invokeMCPTool(t, srv, "h8s_record", map[string]any{
			"action": "note", "session_key": "antigravity:arg-explicit", "title": "different", "decision": "must fail",
		})
		if !mismatch.IsError {
			t.Fatalf("tool changed caller: %+v", mismatch)
		}
		okRes := invokeMCPTool(t, srv, "h8s_record", map[string]any{
			"action":      "note",
			"session_key": "claude-code:flag-fallback",
			"title":       "显式会话参数",
			"decision":    "采用入参 session_key",
			"human_quote": "就用这个会话键记录下来",
		})
		if okRes.IsError || !strings.Contains(okRes.Text, "h8c://laptop-pro/claude-code:flag-fallback@t") || !strings.Contains(okRes.Text, `"pending_verify":true`) {
			t.Fatalf("unexpected valid arguments.session_key result: %+v", okRes)
		}

		// Invalid arguments.session_key MUST return isError=true without silently falling back.
		for _, bad := range []string{"nocolon", "claude-code:bad/slash", "claude-code:bad space", "claude-code:123#id1", "   "} {
			badRes := invokeMCPTool(t, srv, "h8s_record", map[string]any{
				"action":      "note",
				"session_key": bad,
				"title":       "非法键",
				"decision":    "不应落盘",
			})
			if !badRes.IsError {
				t.Fatalf("arguments.session_key=%q must fail with isError=true, got: %+v", bad, badRes)
			}
		}

		ops, err := outbox.ReadAll(paths.OutboxFile())
		if err != nil {
			t.Fatal(err)
		}
		if len(ops) != 1 || ops[0].SessionKey != "claude-code:flag-fallback" {
			t.Fatalf("expected exactly 1 valid op in outbox, got %+v", ops)
		}
	})

	t.Run("h8s_session_key_env_valid_and_invalid", func(t *testing.T) {
		paths, cfg, base := setupMCPTestWorkspace(t, now.UnixMilli())
		reader := spine.NewReader(paths, cfg)
		defer reader.Close()

		envVal := "codex:env-007"
		if err := outbox.UpsertRecentSession(paths.RecentSessionsLock(), paths.RecentSessionsFile(), outbox.RecentSession{
			NodeID: cfg.NodeID, SessionKey: envVal, Scope: "repo:acme/sync-bus", Domain: "work", PersonaMode: "interactive", NativeConfirmed: true, BoundAt: now.UnixMilli(),
		}); err != nil {
			t.Fatal(err)
		}
		srv := mcp.NewServer(paths, cfg, reader, mcp.Options{
			Scope:            "repo:acme/sync-bus",
			Cwd:              base,
			DisableSpawnSync: true,
			Getenv: func(k string) string {
				switch k {
				case "H8S_SESSION_KEY":
					return envVal
				case "CLAUDE_CODE_SESSION_ID":
					return "native-ignored"
				default:
					return ""
				}
			},
			ParentCwdFn: func() string { return "" },
			NowFn:       func() time.Time { return now },
		})

		okRes := invokeMCPTool(t, srv, "h8s_record", map[string]any{
			"action":   "handoff",
			"work_key": "wk:env-key",
			"summary":  "验证 H8S_SESSION_KEY",
		})
		if okRes.IsError || !strings.Contains(okRes.Text, "h8c://laptop-pro/codex:env-007@t") {
			t.Fatalf("unexpected H8S_SESSION_KEY result: %+v", okRes)
		}

		envVal = "bad/env/key"
		badRes := invokeMCPTool(t, srv, "h8s_record", map[string]any{
			"action":   "handoff",
			"work_key": "wk:env-bad",
			"summary":  "非法 H8S_SESSION_KEY 必须报错",
		})
		if !badRes.IsError {
			t.Fatalf("invalid H8S_SESSION_KEY must return isError=true, got: %+v", badRes)
		}
	})

	t.Run("native_cli_session_envs_and_placeholder_fallback", func(t *testing.T) {
		cases := []struct {
			name    string
			envKey  string
			envVal  string
			wantKey string
		}{
			{"claude", "CLAUDE_CODE_SESSION_ID", "cc-abc123", "claude-code:cc-abc123"},
			{"codex", "CODEX_THREAD_ID", "cx-def456", "codex:cx-def456"},
			{"antigravity", "ANTIGRAVITY_CONVERSATION_ID", "ag-ghi789", "antigravity:ag-ghi789"},
			{"placeholder", "", "", "mcp:default"},
		}
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				paths, cfg, base := setupMCPTestWorkspace(t, now.UnixMilli())
				reader := spine.NewReader(paths, cfg)
				defer reader.Close()

				srv := mcp.NewServer(paths, cfg, reader, mcp.Options{
					Cwd:              base,
					DisableSpawnSync: true,
					Getenv: func(k string) string {
						if tc.envKey != "" && k == tc.envKey {
							return tc.envVal
						}
						return ""
					},
					ParentCwdFn: func() string { return "" },
					NowFn:       func() time.Time { return now },
				})

				res := invokeMCPTool(t, srv, "h8s_record", map[string]any{
					"action":      "note",
					"title":       "原生环境变量测试",
					"decision":    "按优先级自动解析会话键",
					"human_quote": "定下来按三端环境变量解析",
				})
				if res.IsError || !strings.Contains(res.Text, "mcp:default@t") || !strings.Contains(res.Text, `"pending_source":true`) {
					t.Fatalf("unbound native variable treated as proof: %+v", res)
				}
				if tc.envKey != "" {
					if err := outbox.UpsertRecentSession(paths.RecentSessionsLock(), paths.RecentSessionsFile(), outbox.RecentSession{
						NodeID: cfg.NodeID, SessionKey: tc.wantKey, Scope: "workspace:general", Domain: "work", PersonaMode: "interactive", NativeConfirmed: true, BoundAt: now.UnixMilli(),
					}); err != nil {
						t.Fatal(err)
					}
					res = invokeMCPTool(t, srv, "h8s_record", map[string]any{"action": "note", "title": "bound", "decision": "use stdin"})
				}
				wantAnchor := fmt.Sprintf("h8c://laptop-pro/%s@t", tc.wantKey)
				if res.IsError || !strings.Contains(res.Text, wantAnchor) {
					t.Fatalf("case %s expected anchor %q, got: %+v", tc.name, wantAnchor, res)
				}
			})
		}
	})
}

func TestMCPHostSessionRotationAndScopeRecovery(t *testing.T) {
	ctx := context.Background()
	nowMs := int64(1796510000000)
	paths, cfg, base := setupMCPTestWorkspace(t, nowMs)
	cfg.HostSessionIDEnvs = []string{"TEST_HOST_SESSION_ID"}

	// Seed one work note and one life note into snapshot.db so h8s_recall verifies domain visibility isolation.
	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := w.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.InsertEventNote(ctx, tx, cfg, store.EventNoteInput{
		OccurredAt: nowMs - 90000, Scope: "repo:acme/repo-b", Domain: "work", Kind: "decision",
		StatusTag: "decided", ActorKind: "human", Title: "共享关键词工程记录", Decision: "共享关键词仅工作域可见",
		Anchors: []string{"cli://laptop-pro@t1796509910000"}, AuthorityAnchor: "cli://laptop-pro@t1796509910000",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.InsertEventNote(ctx, tx, cfg, store.EventNoteInput{
		OccurredAt: nowMs - 90000, Scope: "workspace:general", Domain: "life", Kind: "decision",
		StatusTag: "decided", ActorKind: "human", Title: "共享关键词生活记录", Decision: "共享关键词属于生活域应隔离",
		Anchors: []string{"cli://laptop-pro@t1796509910001"}, AuthorityAnchor: "cli://laptop-pro@t1796509910001",
	}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ExportSnapshot(ctx); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()

	pluginDir := filepath.Join(base, "plugin-dir")
	if err := os.MkdirAll(pluginDir, 0o700); err != nil {
		t.Fatal(err)
	}
	repoA := makeFakeGitRepo(t, filepath.Join(base, "repo-a"), "acme/repo-a")
	repoB := makeFakeGitRepo(t, filepath.Join(base, "repo-b"), "acme/repo-b")

	reader := spine.NewReader(paths, cfg)
	defer reader.Close()

	hostEnv := func(k string) string {
		switch k {
		case "TEST_HOST_SESSION_ID":
			return "host-sess-42"
		case "CLAUDE_PROJECT_DIR":
			return pluginDir
		default:
			return ""
		}
	}

	// Start long-lived MCP server from non-git pluginDir (initial scope = workspace:general).
	curNow := time.UnixMilli(nowMs)
	srv := mcp.NewServer(paths, cfg, reader, mcp.Options{
		DisableSpawnSync: true,
		Getenv:           hostEnv,
		ParentCwdFn:      func() string { return "" },
		NowFn:            func() time.Time { return curNow },
	})

	// Generation 1 hook bind on repo-a.
	var hookOut bytes.Buffer
	if _, err := hook.Run(ctx, paths, cfg, reader, hook.Options{
		Host:             hook.HostClaude,
		Stdin:            strings.NewReader(`{"hook_event_name":"SessionStart","session_id":"gen1","cwd":"` + repoA + `"}`),
		Stdout:           &hookOut,
		Getenv:           hostEnv,
		Now:              time.UnixMilli(nowMs - 60000),
		DisableSpawnSync: true,
	}); err != nil {
		t.Fatal(err)
	}

	res1 := invokeMCPTool(t, srv, "h8s_record", map[string]any{
		"action":   "handoff",
		"work_key": "wk:gen1",
		"summary":  "一代会话记录",
	})
	if res1.IsError ||
		!strings.Contains(res1.Text, "h8c://laptop-pro/claude-code:gen1@t") ||
		!strings.Contains(res1.Text, `"scope":"repo:acme/repo-a"`) ||
		!strings.Contains(res1.Text, `"domain":"work"`) {
		t.Fatalf("generation 1 failed to match HostSessionID or recover repo-a scope: %+v", res1)
	}

	// Generation 2 rotation on the SAME host session ID, now bound to repo-b.
	hookOut.Reset()
	if _, err := hook.Run(ctx, paths, cfg, reader, hook.Options{
		Host:             hook.HostCodex,
		Stdin:            strings.NewReader(`{"hook_event_name":"SessionStart","session_id":"gen2","cwd":"` + repoB + `"}`),
		Stdout:           &hookOut,
		Getenv:           hostEnv,
		Now:              time.UnixMilli(nowMs - 10000),
		DisableSpawnSync: true,
	}); err != nil {
		t.Fatal(err)
	}

	// Same long-lived MCP server dynamically follows rotation to codex:gen2 and recovers repo:acme/repo-b!
	res2 := invokeMCPTool(t, srv, "h8s_record", map[string]any{
		"action":   "handoff",
		"work_key": "wk:gen2",
		"summary":  "二代会话换代记录",
	})
	if res2.IsError ||
		!strings.Contains(res2.Text, "h8c://laptop-pro/codex:gen2@t") ||
		!strings.Contains(res2.Text, `"scope":"repo:acme/repo-b"`) ||
		!strings.Contains(res2.Text, `"domain":"work"`) {
		t.Fatalf("generation 2 rotation failed to pick latest binding or recover repo-b scope: %+v", res2)
	}

	// h8s_recall without explicit scope ALSO recovers WorkspaceScope=repo:acme/repo-b, isolating life domain!
	recRes := invokeMCPTool(t, srv, "h8s_recall", map[string]any{
		"query": "共享关键词",
	})
	if recRes.IsError ||
		!strings.Contains(recRes.Text, "共享关键词工程记录") ||
		strings.Contains(recRes.Text, "共享关键词生活记录") {
		t.Fatalf("h8s_recall failed to recover repo-b workspace visibility isolation: %+v", recRes)
	}
}

func TestMCPRecentSessionsAfterPruneParentCwdAndOffExclusion(t *testing.T) {
	ctx := context.Background()
	nowMs := int64(1796520000000)
	paths, cfg, base := setupMCPTestWorkspace(t, nowMs)

	pluginDir := filepath.Join(base, "plugin-dir")
	if err := os.MkdirAll(pluginDir, 0o700); err != nil {
		t.Fatal(err)
	}
	repoDir := makeFakeGitRepo(t, filepath.Join(base, "sync-bus"), "acme/sync-bus")

	reader := spine.NewReader(paths, cfg)
	defer reader.Close()

	// 1. Run interactive hook + newer worker subagent hook in repoDir.
	var hookOut bytes.Buffer
	if _, err := hook.Run(ctx, paths, cfg, reader, hook.Options{LauncherID: "process:main",
		Host:             hook.HostClaude,
		Stdin:            strings.NewReader(`{"hook_event_name":"SessionStart","session_id":"main-01","cwd":"` + repoDir + `"}`),
		Stdout:           &hookOut,
		Now:              time.UnixMilli(nowMs - 20000),
		DisableSpawnSync: true,
	}); err != nil {
		t.Fatal(err)
	}
	hookOut.Reset()
	if _, err := hook.Run(ctx, paths, cfg, reader, hook.Options{LauncherID: "process:main",
		Host:             hook.HostClaude,
		Subagent:         true,
		Stdin:            strings.NewReader(`{"hook_event_name":"SubagentStart","session_id":"main-01","agent_id":"sub01","cwd":"` + repoDir + `"}`),
		Stdout:           &hookOut,
		Now:              time.UnixMilli(nowMs - 10000),
		DisableSpawnSync: true,
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Apply & prune outbox.jsonl completely AND delete spine.db to simulate an edge node
	//    holding ONLY snapshot.db + local transient recent_sessions.json!
	ops, err := outbox.ReadAll(paths.OutboxFile())
	if err != nil {
		t.Fatal(err)
	}
	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.ApplyOutboxOps(ctx, cfg, ops, nowMs-5000); err != nil {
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

	if _, rem, err := outbox.Prune(paths.OutboxLock(), paths.OutboxFile(), processed, nil); err != nil || rem != 0 {
		t.Fatalf("expected outbox pruned to 0 remaining, got rem=%d err=%v", rem, err)
	}
	if err := os.Remove(paths.SpineDB()); err != nil {
		t.Fatal(err)
	}

	// 3. Start MCP server from pluginDir with ParentCwdFn returning repoDir.
	//    Must recover repoDir + scope="repo:acme/sync-bus" AND prefer interactive main-01 over newer worker sub01!
	srv := mcp.NewServer(paths, cfg, reader, mcp.Options{LauncherID: "process:main",
		DisableSpawnSync: true,
		Getenv: func(k string) string {
			if k == "CLAUDE_PROJECT_DIR" {
				return pluginDir
			}
			return ""
		},
		ParentCwdFn: func() string { return repoDir },
		NowFn:       func() time.Time { return time.UnixMilli(nowMs) },
	})

	res1 := invokeMCPTool(t, srv, "h8s_record", map[string]any{
		"action":   "handoff",
		"work_key": "wk:edge-parent-cwd",
		"summary":  "边缘节点清空 outbox 后仍通过 recent_sessions 与父进程 cwd 解析",
	})
	if res1.IsError ||
		!strings.Contains(res1.Text, "h8c://laptop-pro/claude-code:main-01@t") ||
		!strings.Contains(res1.Text, `"scope":"repo:acme/sync-bus"`) ||
		!strings.Contains(res1.Text, `"domain":"work"`) {
		t.Fatalf("expected interactive main-01 via recent_sessions + launcher, got: %+v", res1)
	}

	// 4. Late persona_mode="off" for main-01 alone (while sub01 worker is still active in same cwd)
	//    MUST immediately prevent guessing any session in that cwd and refuse writes!
	hookOut.Reset()
	if _, err := hook.Run(ctx, paths, cfg, reader, hook.Options{LauncherID: "process:main",
		Host:   hook.HostClaude,
		Stdin:  strings.NewReader(`{"hook_event_name":"SessionStart","session_id":"main-01","cwd":"` + repoDir + `"}`),
		Stdout: &hookOut,
		Getenv: func(k string) string {
			if k == "H8S_MODE" {
				return "off"
			}
			return ""
		},
		Now:              time.UnixMilli(nowMs - 2000),
		DisableSpawnSync: true,
	}); err != nil {
		t.Fatal(err)
	}

	resAfterOff := invokeMCPTool(t, srv, "h8s_record", map[string]any{
		"action":   "handoff",
		"work_key": "wk:after-off",
		"summary":  "已绑定实例切换为 off 后拒绝写入",
	})
	if !resAfterOff.IsError || !strings.Contains(resAfterOff.Text, "off") {
		t.Fatalf("expected explicit refusal after the instance switched off, got: %+v", resAfterOff)
	}

	// 5. Launcher matching recent_sessions.json when hook arrives AFTER NewServer started.
	plainWorkDir := filepath.Join(base, "plain-notes")
	if err := os.MkdirAll(plainWorkDir, 0o700); err != nil {
		t.Fatal(err)
	}
	srvLate := mcp.NewServer(paths, cfg, reader, mcp.Options{LauncherID: "process:late",
		DisableSpawnSync: true,
		Getenv: func(k string) string {
			if k == "CLAUDE_PROJECT_DIR" {
				return pluginDir
			}
			return ""
		},
		ParentCwdFn: func() string { return plainWorkDir },
		NowFn:       func() time.Time { return time.UnixMilli(nowMs + 5000) },
	})
	hookOut.Reset()
	if _, err := hook.Run(ctx, paths, cfg, reader, hook.Options{LauncherID: "process:late",
		Host:             hook.HostCodex,
		Stdin:            strings.NewReader(`{"hook_event_name":"SessionStart","session_id":"plain-late-1","cwd":"` + plainWorkDir + `"}`),
		Stdout:           &hookOut,
		Now:              time.UnixMilli(nowMs + 4000),
		DisableSpawnSync: true,
	}); err != nil {
		t.Fatal(err)
	}
	resLate := invokeMCPTool(t, srvLate, "h8s_record", map[string]any{
		"action":   "handoff",
		"work_key": "wk:plain-parent",
		"summary":  "非 git 父目录通过 recent_sessions 动态匹配",
	})
	if resLate.IsError || !strings.Contains(resLate.Text, "h8c://laptop-pro/codex:plain-late-1@t") {
		t.Fatalf("expected late parent-cwd match codex:plain-late-1, got: %+v", resLate)
	}
}

func TestMCPNativeEnvRecoversScopeFromRecentSessionsWithoutSpineDB(t *testing.T) {
	ctx := context.Background()
	nowMs := int64(1796530000000)
	paths, cfg, base := setupMCPTestWorkspace(t, nowMs)

	pluginDir := filepath.Join(base, "plugin-dir")
	if err := os.MkdirAll(pluginDir, 0o700); err != nil {
		t.Fatal(err)
	}
	repoDir := makeFakeGitRepo(t, filepath.Join(base, "recent-only"), "acme/recent-only")

	// Seed work and life notes so h8s_recall verifies recovered WorkspaceScope isolation too.
	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := w.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.InsertEventNote(ctx, tx, cfg, store.EventNoteInput{
		OccurredAt: nowMs - 80000, Scope: "repo:acme/recent-only", Domain: "work", Kind: "decision",
		StatusTag: "decided", ActorKind: "human", Title: "边缘原生恢复工作卡", Decision: "边缘原生恢复仅工作域可见",
		Anchors: []string{"cli://laptop-pro@t1796529920000"}, AuthorityAnchor: "cli://laptop-pro@t1796529920000",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.InsertEventNote(ctx, tx, cfg, store.EventNoteInput{
		OccurredAt: nowMs - 80000, Scope: "workspace:general", Domain: "life", Kind: "decision",
		StatusTag: "decided", ActorKind: "human", Title: "边缘原生恢复生活卡", Decision: "边缘原生恢复生活域应被隔离",
		Anchors: []string{"cli://laptop-pro@t1796529920001"}, AuthorityAnchor: "cli://laptop-pro@t1796529920001",
	}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ExportSnapshot(ctx); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()

	reader := spine.NewReader(paths, cfg)
	defer reader.Close()

	// Run hook to populate outbox.jsonl + recent_sessions.json, then apply, prune outbox, AND remove spine.db!
	var hookOut bytes.Buffer
	if _, err := hook.Run(ctx, paths, cfg, reader, hook.Options{Getenv: func(k string) string {
		if k == "CLAUDE_CODE_SESSION_ID" {
			return "recent-only-1"
		}
		return ""
	},
		Host:             hook.HostClaude,
		Stdin:            strings.NewReader(`{"hook_event_name":"SessionStart","session_id":"recent-only-1","cwd":"` + repoDir + `"}`),
		Stdout:           &hookOut,
		Now:              time.UnixMilli(nowMs - 5000),
		DisableSpawnSync: true,
	}); err != nil {
		t.Fatal(err)
	}
	ops, err := outbox.ReadAll(paths.OutboxFile())
	if err != nil {
		t.Fatal(err)
	}
	w2, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w2.ApplyOutboxOps(ctx, cfg, ops, nowMs-4000); err != nil {
		t.Fatal(err)
	}
	if _, err := w2.ExportSnapshot(ctx); err != nil {
		t.Fatal(err)
	}
	processed, err := w2.ReadProcessedOps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = w2.Close()
	if _, rem, err := outbox.Prune(paths.OutboxLock(), paths.OutboxFile(), processed, nil); err != nil || rem != 0 {
		t.Fatalf("expected outbox pruned to 0 remaining, got rem=%d err=%v", rem, err)
	}
	if err := os.Remove(paths.SpineDB()); err != nil {
		t.Fatal(err)
	}

	srv := mcp.NewServer(paths, cfg, reader, mcp.Options{
		DisableSpawnSync: true,
		Getenv: func(k string) string {
			switch k {
			case "CLAUDE_PROJECT_DIR":
				return pluginDir
			case "CLAUDE_CODE_SESSION_ID":
				return "recent-only-1"
			default:
				return ""
			}
		},
		ParentCwdFn: func() string { return "" },
		NowFn:       func() time.Time { return time.UnixMilli(nowMs) },
	})

	res := invokeMCPTool(t, srv, "h8s_record", map[string]any{
		"action":   "handoff",
		"work_key": "wk:recent-scope",
		"summary":  "清空 outbox 且无 spine.db 时仍从 recent_sessions 恢复原生会话 scope",
	})
	if res.IsError ||
		!strings.Contains(res.Text, "h8c://laptop-pro/claude-code:recent-only-1@t") ||
		!strings.Contains(res.Text, `"scope":"repo:acme/recent-only"`) ||
		!strings.Contains(res.Text, `"domain":"work"`) {
		t.Fatalf("expected native env to recover scope from recent_sessions.json, got: %+v", res)
	}

	recRes := invokeMCPTool(t, srv, "h8s_recall", map[string]any{"query": "边缘原生恢复"})
	if recRes.IsError ||
		!strings.Contains(recRes.Text, "边缘原生恢复工作卡") ||
		strings.Contains(recRes.Text, "边缘原生恢复生活卡") {
		t.Fatalf("expected h8s_recall to recover repo:acme/recent-only visibility from recent_sessions.json, got: %+v", recRes)
	}
}

func TestMCPAmbiguityAndOffGuards(t *testing.T) {
	ctx := context.Background()
	nowMs := int64(1796540000000)

	t.Run("multiple_native_cli_envs_treated_as_ambiguous", func(t *testing.T) {
		paths, cfg, base := setupMCPTestWorkspace(t, nowMs)
		reader := spine.NewReader(paths, cfg)
		defer reader.Close()

		// Seed a binding for parent CLAUDE_CODE_SESSION_ID to verify neither key nor scope is mis-selected.
		if err := outbox.UpsertRecentSession(paths.RecentSessionsLock(), paths.RecentSessionsFile(), outbox.RecentSession{
			NodeID: cfg.NodeID, NodeName: cfg.NodeName, SessionKey: "claude-code:parent-cc",
			Host: "claude", Cwd: filepath.Join(base, "other"), Scope: "repo:acme/parent-repo",
			Domain: "work", PersonaMode: "interactive", BoundAt: nowMs - 5000, UpdatedAt: nowMs - 5000,
		}); err != nil {
			t.Fatal(err)
		}

		srv := mcp.NewServer(paths, cfg, reader, mcp.Options{
			DisableSpawnSync: true,
			Getenv: func(k string) string {
				switch k {
				case "CLAUDE_PROJECT_DIR":
					return base
				case "CLAUDE_CODE_SESSION_ID":
					return "parent-cc"
				case "CODEX_THREAD_ID":
					return "nested-cx"
				default:
					return ""
				}
			},
			ParentCwdFn: func() string { return "" },
			NowFn:       func() time.Time { return time.UnixMilli(nowMs) },
		})

		res := invokeMCPTool(t, srv, "h8s_record", map[string]any{
			"action":   "handoff",
			"work_key": "wk:ambig-env",
			"summary":  "同时存在两个原生环境变量时必须视为歧义",
		})
		if res.IsError ||
			!strings.Contains(res.Text, "h8c://laptop-pro/mcp:default@t") ||
			!strings.Contains(res.Text, `"pending_source":true`) {
			t.Fatalf("expected ambiguous native envs to stay pending, got: %+v", res)
		}
	})

	t.Run("explicit_session_key_does_not_borrow_other_host_session_scope", func(t *testing.T) {
		paths, cfg, base := setupMCPTestWorkspace(t, nowMs)
		cfg.HostSessionIDEnvs = []string{"TEST_HOST_SESSION_ID"}
		reader := spine.NewReader(paths, cfg)
		defer reader.Close()

		// Host session points to codex:host-other in repo:acme/other-repo.
		if err := outbox.UpsertRecentSession(paths.RecentSessionsLock(), paths.RecentSessionsFile(), outbox.RecentSession{
			NodeID: cfg.NodeID, NodeName: cfg.NodeName, SessionKey: "codex:host-other",
			Host: "codex", HostSessionID: "host-99", Cwd: filepath.Join(base, "other"),
			Scope: "repo:acme/other-repo", Domain: "work", PersonaMode: "interactive",
			BoundAt: nowMs - 5000, UpdatedAt: nowMs - 5000,
		}); err != nil {
			t.Fatal(err)
		}
		// Another explicit session has its own distinct repo scope.
		if err := outbox.UpsertRecentSession(paths.RecentSessionsLock(), paths.RecentSessionsFile(), outbox.RecentSession{
			NodeID: cfg.NodeID, NodeName: cfg.NodeName, SessionKey: "claude-code:explicit-own",
			Host: "claude", Cwd: filepath.Join(base, "own"), Scope: "repo:acme/own-repo",
			Domain: "work", PersonaMode: "interactive", BoundAt: nowMs - 4000, UpdatedAt: nowMs - 4000,
		}); err != nil {
			t.Fatal(err)
		}

		srv := mcp.NewServer(paths, cfg, reader, mcp.Options{
			DisableSpawnSync: true,
			Getenv: func(k string) string {
				switch k {
				case "CLAUDE_PROJECT_DIR":
					return base
				case "TEST_HOST_SESSION_ID":
					return "host-99"
				default:
					return ""
				}
			},
			ParentCwdFn: func() string { return "" },
			NowFn:       func() time.Time { return time.UnixMilli(nowMs) },
		})

		// Explicit unbound session_key MUST NOT borrow repo:acme/other-repo from host-99!
		resUnbound := invokeMCPTool(t, srv, "h8s_record", map[string]any{
			"action":      "handoff",
			"session_key": "claude-code:explicit-unbound",
			"work_key":    "wk:explicit-unbound",
			"summary":     "显式未绑定会话不得串用 host_session_id 的 scope",
		})
		if !resUnbound.IsError {
			t.Fatalf("unbound argument key swapped the caller: %+v", resUnbound)
		}

		// Even a key with a real binding cannot replace the caller.
		resOwn := invokeMCPTool(t, srv, "h8s_record", map[string]any{
			"action":      "handoff",
			"session_key": "claude-code:explicit-own",
			"work_key":    "wk:explicit-own",
			"summary":     "显式已绑定会话仅恢复自身 scope",
		})
		if !resOwn.IsError {
			t.Fatalf("argument borrowed another binding: %+v", resOwn)
		}
		ok := invokeMCPTool(t, srv, "h8s_record", map[string]any{"action": "handoff", "work_key": "wk:other", "summary": "bound"})
		if ok.IsError || !strings.Contains(ok.Text, "codex:host-other@") || !strings.Contains(ok.Text, "repo:acme/other-repo") {
			t.Fatalf("lost original caller: %+v", ok)
		}
	})

	t.Run("two_concurrent_interactive_same_cwd_falls_back_to_placeholder", func(t *testing.T) {
		paths, cfg, base := setupMCPTestWorkspace(t, nowMs)
		repoDir := makeFakeGitRepo(t, filepath.Join(base, "sync-bus"), "acme/sync-bus")
		reader := spine.NewReader(paths, cfg)
		defer reader.Close()

		for _, tc := range []struct {
			key string
			ts  int64
		}{
			{"claude-code:conc-1", nowMs - 10000},
			{"codex:conc-2", nowMs - 5000},
		} {
			if err := outbox.UpsertRecentSession(paths.RecentSessionsLock(), paths.RecentSessionsFile(), outbox.RecentSession{
				NodeID: cfg.NodeID, NodeName: cfg.NodeName, SessionKey: tc.key,
				Cwd: repoDir, Scope: "repo:acme/sync-bus", Domain: "work",
				PersonaMode: "interactive", BoundAt: tc.ts, UpdatedAt: tc.ts,
			}); err != nil {
				t.Fatal(err)
			}
		}

		srv := mcp.NewServer(paths, cfg, reader, mcp.Options{
			Cwd:              repoDir,
			DisableSpawnSync: true,
			ParentCwdFn:      func() string { return "" },
			NowFn:            func() time.Time { return time.UnixMilli(nowMs) },
		})

		res := invokeMCPTool(t, srv, "h8s_record", map[string]any{
			"action":   "handoff",
			"work_key": "wk:two-interactive",
			"summary":  "同目录双并发交互会话不瞎猜直接回退占位符",
		})
		if res.IsError || !strings.Contains(res.Text, "h8c://laptop-pro/mcp:default@t") {
			t.Fatalf("expected two concurrent interactive sessions in same cwd to fall back to mcp:default, got: %+v", res)
		}
	})

	t.Run("interactive_plus_active_off_same_cwd_falls_back_to_placeholder", func(t *testing.T) {
		paths, cfg, base := setupMCPTestWorkspace(t, nowMs)
		repoDir := makeFakeGitRepo(t, filepath.Join(base, "sync-bus"), "acme/sync-bus")
		reader := spine.NewReader(paths, cfg)
		defer reader.Close()

		if err := outbox.UpsertRecentSession(paths.RecentSessionsLock(), paths.RecentSessionsFile(), outbox.RecentSession{
			NodeID: cfg.NodeID, NodeName: cfg.NodeName, SessionKey: "claude-code:active-1",
			Cwd: repoDir, Scope: "repo:acme/sync-bus", Domain: "work",
			PersonaMode: "interactive", BoundAt: nowMs - 10000, UpdatedAt: nowMs - 10000,
		}); err != nil {
			t.Fatal(err)
		}
		if err := outbox.UpsertRecentSession(paths.RecentSessionsLock(), paths.RecentSessionsFile(), outbox.RecentSession{
			NodeID: cfg.NodeID, NodeName: cfg.NodeName, SessionKey: "codex:priv-off-2",
			Cwd: repoDir, Scope: "repo:acme/sync-bus", Domain: "work",
			PersonaMode: "off", BoundAt: nowMs - 5000, UpdatedAt: nowMs - 5000,
		}); err != nil {
			t.Fatal(err)
		}

		srv := mcp.NewServer(paths, cfg, reader, mcp.Options{
			Cwd:              repoDir,
			DisableSpawnSync: true,
			ParentCwdFn:      func() string { return "" },
			NowFn:            func() time.Time { return time.UnixMilli(nowMs) },
		})

		res := invokeMCPTool(t, srv, "h8s_record", map[string]any{
			"action":   "handoff",
			"work_key": "wk:cwd-with-off",
			"summary":  "同目录存在活跃 off 会话不得嫁接到另一交互会话",
		})
		if res.IsError || !strings.Contains(res.Text, "h8c://laptop-pro/mcp:default@t") {
			t.Fatalf("expected active off session in same cwd to force mcp:default, got: %+v", res)
		}
	})

	t.Run("host_session_switched_to_off_blocks_step5b_fallback", func(t *testing.T) {
		paths, cfg, base := setupMCPTestWorkspace(t, nowMs)
		cfg.HostSessionIDEnvs = []string{"TEST_HOST_SESSION_ID"}
		repoDir := makeFakeGitRepo(t, filepath.Join(base, "sync-bus"), "acme/sync-bus")
		pluginDir := filepath.Join(base, "plugin")
		if err := os.MkdirAll(pluginDir, 0o700); err != nil {
			t.Fatal(err)
		}
		reader := spine.NewReader(paths, cfg)
		defer reader.Close()

		// Host session host-off-1 was interactive earlier, then latest binding turned "off".
		if err := outbox.UpsertRecentSession(paths.RecentSessionsLock(), paths.RecentSessionsFile(), outbox.RecentSession{
			NodeID: cfg.NodeID, NodeName: cfg.NodeName, SessionKey: "claude-code:host-gen1",
			Host: "claude", HostSessionID: "host-off-1", Cwd: repoDir, Scope: "repo:acme/sync-bus",
			Domain: "work", PersonaMode: "interactive", BoundAt: nowMs - 20000, UpdatedAt: nowMs - 20000,
		}); err != nil {
			t.Fatal(err)
		}
		if err := outbox.UpsertRecentSession(paths.RecentSessionsLock(), paths.RecentSessionsFile(), outbox.RecentSession{
			NodeID: cfg.NodeID, NodeName: cfg.NodeName, SessionKey: "codex:host-gen2-off",
			Host: "codex", HostSessionID: "host-off-1", Cwd: repoDir, Scope: "repo:acme/sync-bus",
			Domain: "work", PersonaMode: "off", BoundAt: nowMs - 5000, UpdatedAt: nowMs - 5000,
		}); err != nil {
			t.Fatal(err)
		}
		// Another unrelated interactive session lives in pluginDir (same server cwd) to verify step 5b is NOT reached!
		if err := outbox.UpsertRecentSession(paths.RecentSessionsLock(), paths.RecentSessionsFile(), outbox.RecentSession{
			NodeID: cfg.NodeID, NodeName: cfg.NodeName, SessionKey: "claude-code:unrelated-same-cwd",
			Host: "claude", Cwd: pluginDir, Scope: "workspace:general",
			Domain: "life", PersonaMode: "interactive", BoundAt: nowMs - 3000, UpdatedAt: nowMs - 3000,
		}); err != nil {
			t.Fatal(err)
		}

		srv := mcp.NewServer(paths, cfg, reader, mcp.Options{
			Cwd:              pluginDir,
			DisableSpawnSync: true,
			Getenv: func(k string) string {
				if k == "TEST_HOST_SESSION_ID" {
					return "host-off-1"
				}
				return ""
			},
			ParentCwdFn: func() string { return "" },
			NowFn:       func() time.Time { return time.UnixMilli(nowMs) },
		})

		res := invokeMCPTool(t, srv, "h8s_record", map[string]any{
			"action":   "handoff",
			"work_key": "wk:host-off",
			"summary":  "宿主会话切 off 后拒绝写入",
		})
		if !res.IsError || !strings.Contains(res.Text, "off") {
			t.Fatalf("off host must not enqueue: %+v", res)
		}
	})

	t.Run("spine_db_session_bindings_never_read_by_mcp", func(t *testing.T) {
		paths, cfg, base := setupMCPTestWorkspace(t, nowMs)
		reader := spine.NewReader(paths, cfg)
		defer reader.Close()

		// Seed binding ONLY in spine.db (outbox.jsonl and recent_sessions.json have nothing).
		w, err := store.OpenWriter(ctx, paths)
		if err != nil {
			t.Fatal(err)
		}
		tx, err := w.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertSessionBinding(ctx, tx, cfg, store.SessionBindingInput{
			NodeID: cfg.NodeID, NodeName: cfg.NodeName, SessionKey: "claude-code:spine-internal-only",
			Host: "claude", Scope: "repo:acme/spine-internal", Domain: "work", PersonaMode: "interactive", BoundAt: nowMs - 5000,
		}); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		_ = w.Close()

		srv := mcp.NewServer(paths, cfg, reader, mcp.Options{
			Scope:            "repo:acme/spine-internal",
			Cwd:              base,
			DisableSpawnSync: true,
			ParentCwdFn:      func() string { return "" },
			NowFn:            func() time.Time { return time.UnixMilli(nowMs) },
		})
		res := invokeMCPTool(t, srv, "h8s_record", map[string]any{
			"action":   "handoff",
			"work_key": "wk:no-spine-db-read",
			"summary":  "验证 MCP 热路径绝不直读 spine.db 内部表",
		})
		if res.IsError || !strings.Contains(res.Text, "h8c://laptop-pro/mcp:default@t") {
			t.Fatalf("MCP hot path must NOT read spine.db session_bindings, got: %+v", res)
		}
	})

	t.Run("subagent_worker_sharing_host_session_id_does_not_hijack_interactive_main", func(t *testing.T) {
		paths, cfg, base := setupMCPTestWorkspace(t, nowMs)
		cfg.HostSessionIDEnvs = []string{"TEST_HOST_SESSION_ID"}
		pluginDir := filepath.Join(base, "plugin")
		if err := os.MkdirAll(pluginDir, 0o700); err != nil {
			t.Fatal(err)
		}
		repoMain := makeFakeGitRepo(t, filepath.Join(base, "repo-main"), "acme/repo-main")
		repoSub := makeFakeGitRepo(t, filepath.Join(base, "repo-sub"), "acme/repo-sub")
		reader := spine.NewReader(paths, cfg)
		defer reader.Close()

		hostEnv := func(k string) string {
			switch k {
			case "TEST_HOST_SESSION_ID":
				return "host-shared-sub"
			case "CLAUDE_PROJECT_DIR":
				return pluginDir
			default:
				return ""
			}
		}

		// Interactive gen1 -> gen2 rotation, followed by a newer SubagentStart worker sharing host_session_id.
		for _, rec := range []outbox.RecentSession{
			{
				NodeID: cfg.NodeID, NodeName: cfg.NodeName, SessionKey: "codex:gen1",
				Host: "codex", HostSessionID: "host-shared-sub", Cwd: repoMain, Scope: "repo:acme/repo-old",
				Domain: "work", PersonaMode: "interactive", BoundAt: nowMs - 30000, UpdatedAt: nowMs - 30000,
			},
			{
				NodeID: cfg.NodeID, NodeName: cfg.NodeName, SessionKey: "codex:gen2",
				Host: "codex", HostSessionID: "host-shared-sub", Cwd: repoMain, Scope: "repo:acme/repo-main",
				Domain: "work", PersonaMode: "interactive", BoundAt: nowMs - 20000, UpdatedAt: nowMs - 20000,
			},
			{
				NodeID: cfg.NodeID, NodeName: cfg.NodeName, SessionKey: "codex:agent-sub02",
				Host: "codex", HostSessionID: "host-shared-sub", Cwd: repoSub, Scope: "repo:acme/repo-sub",
				Domain: "work", PersonaMode: "worker", BoundAt: nowMs - 5000, UpdatedAt: nowMs - 5000,
			},
		} {
			if err := outbox.UpsertRecentSession(paths.RecentSessionsLock(), paths.RecentSessionsFile(), rec); err != nil {
				t.Fatal(err)
			}
		}

		srv := mcp.NewServer(paths, cfg, reader, mcp.Options{
			DisableSpawnSync: true,
			Getenv:           hostEnv,
			ParentCwdFn:      func() string { return "" },
			NowFn:            func() time.Time { return time.UnixMilli(nowMs) },
		})

		// Interactive codex:gen2 must win over newer worker codex:agent-sub02 and recover repo-main!
		resMain := invokeMCPTool(t, srv, "h8s_record", map[string]any{
			"action":   "handoff",
			"work_key": "wk:sub-no-hijack",
			"summary":  "同 host_session_id 后启动子代理不得抢占交互主会话",
		})
		if resMain.IsError ||
			!strings.Contains(resMain.Text, "h8c://laptop-pro/codex:gen2@t") ||
			!strings.Contains(resMain.Text, `"scope":"repo:acme/repo-main"`) {
			t.Fatalf("expected interactive codex:gen2 (not worker sub02), got: %+v", resMain)
		}

		// Switching the host session to latest persona_mode="off" MUST still block immediately!
		if err := outbox.UpsertRecentSession(paths.RecentSessionsLock(), paths.RecentSessionsFile(), outbox.RecentSession{
			NodeID: cfg.NodeID, NodeName: cfg.NodeName, SessionKey: "codex:gen3-off",
			Host: "codex", HostSessionID: "host-shared-sub", Cwd: repoMain, Scope: "repo:acme/repo-main",
			Domain: "work", PersonaMode: "off", BoundAt: nowMs - 1000, UpdatedAt: nowMs - 1000,
		}); err != nil {
			t.Fatal(err)
		}

		resOff := invokeMCPTool(t, srv, "h8s_record", map[string]any{
			"action":   "handoff",
			"work_key": "wk:sub-then-off",
			"summary":  "最新 off 绑定仍必须阻断宿主会话匹配",
		})
		if !resOff.IsError || !strings.Contains(resOff.Text, "off") {
			t.Fatalf("off generation must block: %+v", resOff)
		}
	})

	t.Run("non_git_parent_cwd_does_not_pin_other_session_scope_for_explicit_session_key", func(t *testing.T) {
		paths, cfg, base := setupMCPTestWorkspace(t, nowMs)
		pluginDir := filepath.Join(base, "plugin")
		sharedNonGitParent := filepath.Join(base, "shared-parent")
		ownDir := filepath.Join(base, "own-dir")
		for _, d := range []string{pluginDir, sharedNonGitParent, ownDir} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}

		// Seed work and life notes to verify deferred h8s_recall scope recovery too.
		w, err := store.OpenWriter(ctx, paths)
		if err != nil {
			t.Fatal(err)
		}
		tx, err := w.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.InsertEventNote(ctx, tx, cfg, store.EventNoteInput{
			OccurredAt: nowMs - 90000, Scope: "repo:acme/other-repo", Domain: "work", Kind: "decision",
			StatusTag: "decided", ActorKind: "human", Title: "延迟作用域工程卡", Decision: "延迟作用域仅工作域可见",
			Anchors: []string{"cli://laptop-pro@t1796539910000"}, AuthorityAnchor: "cli://laptop-pro@t1796539910000",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.InsertEventNote(ctx, tx, cfg, store.EventNoteInput{
			OccurredAt: nowMs - 90000, Scope: "workspace:general", Domain: "life", Kind: "decision",
			StatusTag: "decided", ActorKind: "human", Title: "延迟作用域生活卡", Decision: "延迟作用域生活域应隔离",
			Anchors: []string{"cli://laptop-pro@t1796539910001"}, AuthorityAnchor: "cli://laptop-pro@t1796539910001",
		}); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if _, err := w.ExportSnapshot(ctx); err != nil {
			t.Fatal(err)
		}
		_ = w.Close()

		// Cache holds another session at sharedNonGitParent with other-repo, plus explicit-own with own-repo.
		if err := outbox.UpsertRecentSession(paths.RecentSessionsLock(), paths.RecentSessionsFile(), outbox.RecentSession{
			NodeID: cfg.NodeID, NodeName: cfg.NodeName, SessionKey: "codex:other-in-parent",
			Host: "codex", Cwd: sharedNonGitParent, Scope: "repo:acme/other-repo",
			Domain: "work", PersonaMode: "interactive", BoundAt: nowMs - 8000, UpdatedAt: nowMs - 8000,
		}); err != nil {
			t.Fatal(err)
		}
		if err := outbox.UpsertRecentSession(paths.RecentSessionsLock(), paths.RecentSessionsFile(), outbox.RecentSession{
			NodeID: cfg.NodeID, NodeName: cfg.NodeName, SessionKey: "claude-code:explicit-own",
			Host: "claude", InstanceID: "process:own", Cwd: ownDir, Scope: "repo:acme/own-repo",
			Domain: "work", PersonaMode: "interactive", BoundAt: nowMs - 5000, UpdatedAt: nowMs - 5000,
		}); err != nil {
			t.Fatal(err)
		}

		reader := spine.NewReader(paths, cfg)
		defer reader.Close()
		srv := mcp.NewServer(paths, cfg, reader, mcp.Options{LauncherID: "process:own",
			DisableSpawnSync: true,
			Getenv: func(k string) string {
				if k == "CLAUDE_PROJECT_DIR" {
					return pluginDir
				}
				return ""
			},
			ParentCwdFn: func() string { return sharedNonGitParent },
			NowFn:       func() time.Time { return time.UnixMilli(nowMs) },
		})

		// 1. An argument that agrees with the launcher is accepted.
		resOwn := invokeMCPTool(t, srv, "h8s_record", map[string]any{
			"action":      "handoff",
			"session_key": "claude-code:explicit-own",
			"work_key":    "wk:b4-explicit-own",
			"summary":     "显式传入 session_key 必须恢复自身 own-repo 而不串用父目录缓存 other-repo",
		})
		if resOwn.IsError ||
			!strings.Contains(resOwn.Text, "h8c://laptop-pro/claude-code:explicit-own@t") ||
			!strings.Contains(resOwn.Text, `"scope":"repo:acme/own-repo"`) {
			t.Fatalf("explicit session_key failed to recover own-repo (or leaked other-repo): %+v", resOwn)
		}

		// 2. An argument that conflicts with the launcher must fail.
		resUnbound := invokeMCPTool(t, srv, "h8s_record", map[string]any{
			"action":      "handoff",
			"session_key": "claude-code:explicit-unbound",
			"work_key":    "wk:b4-explicit-unbound",
			"summary":     "显式未绑定会话不得串用父目录缓存 scope",
		})
		if !resUnbound.IsError {
			t.Fatalf("argument changed caller: %+v", resUnbound)
		}

		// 3. Parent cwd does not displace the launcher after a rejected request.
		resImplicit := invokeMCPTool(t, srv, "h8s_record", map[string]any{
			"action":   "handoff",
			"work_key": "wk:b4-implicit-parent",
			"summary":  "未传 session_key 时使用已确认实例",
		})
		if resImplicit.IsError ||
			!strings.Contains(resImplicit.Text, "h8c://laptop-pro/claude-code:explicit-own@t") ||
			!strings.Contains(resImplicit.Text, `"scope":"repo:acme/own-repo"`) {
			t.Fatalf("implicit call lost own binding: %+v", resImplicit)
		}

		// 4. h8s_recall without explicit scope ALSO recovers own-repo from unique parent-cwd binding!
		recRes := invokeMCPTool(t, srv, "h8s_recall", map[string]any{"query": "延迟作用域"})
		if recRes.IsError ||
			!strings.Contains(recRes.Text, "延迟作用域工程卡") ||
			strings.Contains(recRes.Text, "延迟作用域生活卡") {
			t.Fatalf("h8s_recall failed to recover own-repo visibility isolation: %+v", recRes)
		}
	})
}
