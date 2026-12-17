package compile

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/source"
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
