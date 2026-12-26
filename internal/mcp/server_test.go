package mcp_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/internal/mcp"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/store"
)

func TestMCPToolSchemaBudgetUnder450Tokens(t *testing.T) {
	t.Parallel()

	tools := mcp.ToolDefinitions()
	if len(tools) != 2 {
		t.Fatalf("expected exactly 2 MCP tools, got %d", len(tools))
	}
	raw, err := json.Marshal(tools)
	if err != nil {
		t.Fatal(err)
	}
	if toks := guard.EstimateTokens(string(raw)); toks >= 450 {
		t.Fatalf("MCP tool definitions exceed 450 tokens: got %d tokens", toks)
	}

	var recordTool mcp.ToolDefinition
	for _, td := range tools {
		if strings.TrimSpace(td.Description) == "" {
			t.Fatalf("tool %q missing description", td.Name)
		}
		if td.Name == "h8s_record" {
			recordTool = td
		}
	}
	if !strings.Contains(string(recordTool.InputSchema), `"session_key":{"type":"string"}`) {
		t.Fatalf("h8s_record schema missing session_key property: %s", string(recordTool.InputSchema))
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

func TestMCPToolsListAnnotations(t *testing.T) {
	t.Parallel()

	h := newMCPHarness(t)
	srv := h.server(mcp.Options{})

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
		"h8s_recall": {"readOnlyHint": true, "destructiveHint": false, "openWorldHint": false},
		"h8s_record": {"readOnlyHint": false, "destructiveHint": false, "openWorldHint": false},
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
			if got, exists := tool.Annotations[k]; !exists || got != v {
				t.Errorf("tool %q annotation %q = (%v, exists=%v), want %v", tool.Name, k, got, exists, v)
			}
		}
	}
}

func TestMCPJSONRPCBothFramingsAndAll5Actions(t *testing.T) {
	t.Parallel()

	propCreated := defaultMCPNowMs - 60_000
	var propID string
	h := newMCPHarnessSeed(t, func(tx *sql.Tx, cfg *config.Config) {
		var err error
		propID, err = store.InsertProposal(t.Context(), tx, cfg, store.ProposalInput{
			ID: "prop_20261204_01", Domain: "work", Kind: "manual_tune", Reason: "stable_pattern",
			TargetKey: "cfg:quiet", Summary: "test proposal", Anchors: []string{"cli://desk@t1796382000000"}, CreatedAt: propCreated,
		})
		if err != nil {
			t.Fatal(err)
		}
	})

	srv := h.server(mcp.Options{
		Scope:      "repo:acme/sync-bus",
		Domain:     "work",
		SessionKey: "claude-code:mcp123",
	})

	// 1. Content-Length framing (initialize + notification + tools/list).
	var framedIn bytes.Buffer
	for _, m := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
	} {
		fmt.Fprintf(&framedIn, "Content-Length: %d\r\n\r\n%s", len(m), m)
	}
	var framedOut bytes.Buffer
	if err := srv.Serve(t.Context(), &framedIn, &framedOut); err != nil {
		t.Fatalf("Serve framed: %v", err)
	}
	framedText := framedOut.String()
	if !strings.Contains(framedText, "Content-Length:") ||
		!strings.Contains(framedText, "h8s_recall") ||
		!strings.Contains(framedText, "h8s_record") ||
		!strings.Contains(framedText, `"serverInfo":{"name":"h8s","version":"0.1.0"}`) {
		t.Fatalf("unexpected framed response: %s", framedText)
	}

	// 2. JSONL framing covering all 5 record actions, secret guard rejection, and immediate linearizable recall.
	jsonlMsgs := []string{
		`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"h8s_record","arguments":{"action":"rule","slot_key":"rl:mcp-test","category":"redline","statement":"never call network on hot path"}}}`,
		`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"h8s_record","arguments":{"action":"note","title":"snapshot contract","decision":"export ten snapshot tables atomically","human_quote":"keep ten tables"}}}`,
		`{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"h8s_record","arguments":{"action":"handoff","work_key":"wk:mcp","summary":"mcp verification","next_step":"finish"}}}`,
		`{"jsonrpc":"2.0","id":13,"method":"tools/call","params":{"name":"h8s_record","arguments":{"action":"retract","target_id":"slot:rl:mcp-test","reason":"retire rule"}}}`,
		fmt.Sprintf(`{"jsonrpc":"2.0","id":14,"method":"tools/call","params":{"name":"h8s_record","arguments":{"action":"proposal","target_id":%q,"verdict":"approve","expected_created_at":%d}}}`, propID, propCreated),
		`{"jsonrpc":"2.0","id":15,"method":"tools/call","params":{"name":"h8s_record","arguments":{"action":"note","title":"leak","decision":"api key sk-` + `1234567890abcdefghijklmnop"}}}`,
		`{"jsonrpc":"2.0","id":16,"method":"tools/call","params":{"name":"h8s_recall","arguments":{"query":"ten snapshot tables"}}}`,
	}

	var jsonlOut bytes.Buffer
	if err := srv.Serve(t.Context(), strings.NewReader(strings.Join(jsonlMsgs, "\n")+"\n"), &jsonlOut); err != nil {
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
		r := mustDecodeJSON[toolResp](t, line)
		text := r.Result.Content[0].Text
		switch r.ID {
		case 10, 11, 12, 13, 14:
			if r.Result.IsError || !strings.Contains(text, "h8c://laptop-pro/claude-code:mcp123@t") {
				t.Errorf("call id=%d unexpected result: isErr=%v text=%s", r.ID, r.Result.IsError, text)
			}
		case 15:
			if !r.Result.IsError || !strings.Contains(text, "secret guard") {
				t.Errorf("call id=15 should reject secret: isErr=%v text=%s", r.Result.IsError, text)
			}
		case 16:
			if r.Result.IsError || !strings.Contains(text, "export ten snapshot tables atomically") || !strings.Contains(text, `"pending_verify":true`) {
				t.Errorf("call id=16 recall missed pending note overlay: %s", text)
			}
		}
	}

	ops, err := outbox.ReadAll(h.paths.OutboxFile())
	if err != nil || len(ops) != 5 {
		t.Fatalf("expected 5 valid ops in outbox.jsonl, got %d err=%v", len(ops), err)
	}

	// 3. JSON-RPC 2.0 parse error (-32700) explicitly emits "id":null.
	var parseErrOut bytes.Buffer
	if err := srv.Serve(t.Context(), strings.NewReader("{malformed-json\n"), &parseErrOut); err != nil {
		t.Fatalf("Serve malformed json: %v", err)
	}
	if !strings.Contains(parseErrOut.String(), `"id":null`) || !strings.Contains(parseErrOut.String(), `-32700`) {
		t.Fatalf("parse error missing id:null or -32700: %s", parseErrOut.String())
	}
}

func TestMCPRecordInputGuards(t *testing.T) {
	t.Parallel()

	t.Run("rejects_anchor_override_and_invalid_or_mismatched_session_key", func(t *testing.T) {
		t.Parallel()
		h := newMCPHarness(t)
		srv := h.server(mcp.Options{
			Scope:      "repo:acme/sync-bus",
			Domain:     "work",
			SessionKey: "claude-code:flag-bound",
			Cwd:        h.root,
		})

		anchorRes := callTool(t, srv, "h8s_record", map[string]any{
			"action": "note", "title": "override", "decision": "must fail", "anchor": "cli://desk@t1797100000000",
		})
		if !anchorRes.IsError || !strings.Contains(anchorRes.Text, "anchor override is only supported by CLI h8s record") {
			t.Fatalf("expected anchor override rejection, got: %+v", anchorRes)
		}

		for _, bad := range []string{"antigravity:other", "nocolon", "claude-code:bad/slash", "claude-code:bad space", "claude-code:123#id1", "   "} {
			badRes := callTool(t, srv, "h8s_record", map[string]any{
				"action": "note", "session_key": bad, "title": "bad key", "decision": "must not persist",
			})
			if !badRes.IsError {
				t.Fatalf("session_key=%q must fail with isError=true, got: %+v", bad, badRes)
			}
		}

		okRes := callTool(t, srv, "h8s_record", map[string]any{
			"action": "note", "session_key": "claude-code:flag-bound", "title": "matching key", "decision": "accepted", "human_quote": "confirm",
		})
		if okRes.IsError || !strings.Contains(okRes.Text, "h8c://laptop-pro/claude-code:flag-bound@t") || !strings.Contains(okRes.Text, `"pending_verify":true`) {
			t.Fatalf("unexpected matching session_key result: %+v", okRes)
		}
		ops, err := outbox.ReadAll(h.paths.OutboxFile())
		if err != nil || len(ops) != 1 || ops[0].SessionKey != "claude-code:flag-bound" {
			t.Fatalf("expected strictly 1 outbox op, got %+v err=%v", ops, err)
		}
	})

	t.Run("spine_db_session_bindings_never_read_by_mcp", func(t *testing.T) {
		t.Parallel()
		h := newMCPHarnessSeed(t, func(tx *sql.Tx, cfg *config.Config) {
			if err := store.UpsertSessionBinding(t.Context(), tx, cfg, store.SessionBindingInput{
				NodeID: cfg.NodeID, NodeName: cfg.NodeName, SessionKey: "claude-code:spine-internal-only",
				Host: "claude", Scope: "repo:acme/spine-internal", Domain: "work", PersonaMode: "interactive", BoundAt: defaultMCPNowMs - 5000,
			}); err != nil {
				t.Fatal(err)
			}
		})
		srv := h.server(mcp.Options{Scope: "repo:acme/spine-internal", Cwd: h.root})
		res := callTool(t, srv, "h8s_record", map[string]any{
			"action": "handoff", "work_key": "wk:no-spine-db", "summary": "never read spine.db",
		})
		if res.IsError || !strings.Contains(res.Text, "h8c://laptop-pro/mcp:default@t") {
			t.Fatalf("MCP hot path must not read spine.db session_bindings, got: %+v", res)
		}
	})
}
