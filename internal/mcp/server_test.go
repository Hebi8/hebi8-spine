package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/guard"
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
		`{"jsonrpc":"2.0","id":15,"method":"tools/call","params":{"name":"h8s_record","arguments":{"action":"note","title":"泄露","decision":"api key sk-1234567890abcdefghijklmnop"}}}`,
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
