package compile

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/source"
	"github.com/Hebi8/hebi8-spine/internal/store"
)

func TestRecordCallRequiresSuccessfulDirectReceipt(t *testing.T) {
	const opID = "op_1234567890abcdef12345678"
	const input = `{"action":"rule","category":"preference","statement":"example","slot_key":"pref:format","human_quote":"exact phrase"}`
	const output = `{"op_id":"op_1234567890abcdef12345678","action":"rule","anchor":"h8c://desk/mcp:default@t123","domain":"work","scope":"workspace:general","pending_verify":true}`
	op := outbox.Op{OpID: opID, Kind: "rule", SessionKey: "mcp:default", NodeID: "desk", HumanQuote: "exact phrase",
		Payload: json.RawMessage(`{"slot_key":"pref:format","category":"preference","statement":"example","scope_filter":"*","domain":"work","authority_anchor":"h8c://desk/mcp:default@t123"}`)}
	p, ok := readQueuedRecord(op)
	if !ok {
		t.Fatal("invalid fixture")
	}
	text, _ := json.Marshal(output)
	content := `[{"type":"text","text":` + string(text) + `}]`
	c := source.ToolCall{Tool: "h8s_record", Input: input, Output: output}
	wrapped := source.ToolCall{Tool: "call_mcp_tool", Input: `{"tool_name":"h8s_record","arguments":` + input + `}`, Output: "Tool complete\n" + output}
	for _, v := range []source.ToolCall{
		c, wrapped,
		{Tool: "mcp:example/h8s_record", Input: input, Output: content},
		{Tool: "mcp__example__h8s_record", Input: input, Output: `{"content":` + content + `,"isError":false}`},
		{Tool: "h8s_record", Input: input, Output: `{"jsonrpc":"2.0","result":{"content":` + content + `}}`},
	} {
		if ok, conflict := p.matchesCall(op, v); !ok || conflict {
			t.Errorf("did not recognize %s: %s", v.Tool, v.Output)
		}
	}
	for name, change := range map[string]func(*source.ToolCall){
		"recall":           func(c *source.ToolCall) { c.Tool = "mcp__test__h8s_recall" },
		"suffix":           func(c *source.ToolCall) { c.Tool = "other_h8s_record" },
		"shell":            func(c *source.ToolCall) { c.Tool = "exec_command" },
		"error":            func(c *source.ToolCall) { c.Error = true },
		"truncated":        func(c *source.ToolCall) { c.Truncated = true },
		"wrong id":         func(c *source.ToolCall) { c.Output = strings.ReplaceAll(output, opID, opID+"0") },
		"wrong action":     func(c *source.ToolCall) { c.Output = strings.ReplaceAll(output, "rule", "note") },
		"wrong request":    func(c *source.ToolCall) { c.Input = strings.ReplaceAll(input, "rule", "note") },
		"wrong target":     func(c *source.ToolCall) { c.Input = strings.ReplaceAll(input, "format", "other") },
		"wrong quote":      func(c *source.ToolCall) { c.Input = strings.ReplaceAll(input, "exact", "changed") },
		"wrong anchor":     func(c *source.ToolCall) { c.Output = strings.ReplaceAll(output, "@t123", "@t987") },
		"partial object":   func(c *source.ToolCall) { c.Output = strings.TrimSuffix(output, `,"pending_verify":true}`) + "}" },
		"error envelope":   func(c *source.ToolCall) { c.Output = `{"isError":true,"content":` + content + `}` },
		"history":          func(c *source.ToolCall) { c.Output = `{"history":[` + output + `]}` },
		"quoted text":      func(c *source.ToolCall) { c.Output = "old receipt\n" + output },
		"failed bridge":    func(c *source.ToolCall) { *c = wrapped; c.Output = "Error\n" + output },
		"trailing output":  func(c *source.ToolCall) { *c = wrapped; c.Output += "\n" + output },
		"unrelated bridge": func(c *source.ToolCall) { *c = wrapped; c.Input = strings.ReplaceAll(c.Input, "record", "recall") },
	} {
		bad := c
		change(&bad)
		if ok, _ := p.matchesCall(op, bad); ok {
			t.Errorf("%s claimed the operation", name)
		}
	}
}

func TestHasPreReopenOffBindingAcrossGenerations(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const (
		nodeID = "0000000000000022"
		key    = "codex:reopen-gen"
	)

	newDB := func(t *testing.T) *store.Writer {
		t.Helper()
		base := t.TempDir()
		paths := config.Paths{
			ConfigDir: filepath.Join(base, "config"),
			DataDir:   filepath.Join(base, "data"),
			CacheDir:  filepath.Join(base, "cache"),
		}
		if err := paths.EnsureDirs(); err != nil {
			t.Fatal(err)
		}
		cfg := config.DefaultConfig(config.ProfileCompanion)
		w, err := store.OpenWriter(ctx, paths)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = w.Close() })
		if err := w.Init(ctx, cfg, "", 1000); err != nil {
			t.Fatal(err)
		}
		return w
	}

	for _, tc := range []struct {
		name      string
		boundAt   int64
		createdAt int64
		ops       []struct {
			mode, status string
			gen          int
		}
		want bool
	}{
		{
			name:      "gen1-off-without-gen0-blocks-pre-reopen",
			boundAt:   5000,
			createdAt: 4000,
			ops: []struct {
				mode, status string
				gen          int
			}{
				{"interactive", "applied", 0},
				{"off", "applied", 1},
				{"interactive", "applied", 2},
			},
			want: true,
		},
		{
			name:      "gen2-off-blocks-pre-reopen",
			boundAt:   5000,
			createdAt: 5000,
			ops: []struct {
				mode, status string
				gen          int
			}{
				{"interactive", "applied", 0},
				{"worker", "applied", 1},
				{"off", "applied", 2},
			},
			want: true,
		},
		{
			name:      "post-reopen-created-after-bound-at-allowed",
			boundAt:   5000,
			createdAt: 5001,
			ops: []struct {
				mode, status string
				gen          int
			}{
				{"off", "applied", 1},
			},
			want: false,
		},
		{
			name:      "rejected-gen1-off-does-not-block",
			boundAt:   5000,
			createdAt: 4000,
			ops: []struct {
				mode, status string
				gen          int
			}{
				{"off", "rejected", 1},
			},
			want: false,
		},
		{
			name:      "no-off-binding-allowed",
			boundAt:   5000,
			createdAt: 4000,
			ops: []struct {
				mode, status string
				gen          int
			}{
				{"interactive", "applied", 0},
			},
			want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newDB(t)
			tx, err := w.DB().BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()

			if _, err := tx.ExecContext(ctx, `
INSERT INTO session_bindings (node_id, node_name, session_key, host, scope, domain, persona_mode, bound_at)
VALUES (?, 'desk', ?, 'codex', 'repo:example/app', 'work', 'interactive', ?);`,
				nodeID, key, tc.boundAt); err != nil {
				t.Fatal(err)
			}
			for i, op := range tc.ops {
				opID := outbox.BindingID(nodeID, key, op.mode, op.gen)
				if err := store.RecordProcessedOp(ctx, tx, opID, outbox.KindSessionBind, op.status, "", int64(2000+i)); err != nil {
					t.Fatal(err)
				}
			}

			got, err := hasPreReopenOffBinding(ctx, tx, nodeID, key, tc.createdAt)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("hasPreReopenOffBinding() = %v, want %v", got, tc.want)
			}
		})
	}
}
