package compile

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/envelope"
	"github.com/Hebi8/hebi8-spine/internal/source"
)

func TestMCPPreviewAndGate(t *testing.T) {
	calls := []source.ToolCall{
		{Tool: " CALL_MCP_TOOL ", Input: `{"ServerName":"test","ToolName":"mcp_tool_alpha","Arguments":{ "value":  42 }}`},
		{Tool: "call_mcp_tool", Input: `{"tool_name":"h8s_record","arguments":{"action":"note"}}`},
		{Tool: "call_mcp_tool", Input: `{"ToolName":"h8s_recall","Arguments":{"query":"git commit"}}`},
		{Tool: "call_mcp_tool", Input: `{"tool_name":"h8c_search"}`, Error: true},
		{Tool: "call_mcp_tool", Input: `{"tool_name":"h8c_show","server_name":"test"}`, Error: true},
	}
	cfg := config.DefaultConfig(config.ProfileCompanion)
	msgs := envelope.CleanMessages([]source.RawMessage{{Role: "user", Text: "test"}, {Role: "assistant", Calls: calls}}, cfg.EnvelopeRules, nil)
	gate := EvaluateGate(cfg, source.SessionCandidate{}, nil, msgs)
	if !gate.Enter || !gate.HasExplicitRecord || gate.HasSubstantiveChange || gate.UniqueErrors != 0 || gate.ToolCallCount != 5 {
		t.Fatalf("unexpected gate %+v", gate)
	}
	var b strings.Builder
	writeCleanedMsg(&b, msgs[1])
	for _, want := range []string{`tool=mcp:test/mcp_tool_alpha status=ok input="{\"value\":42}"`, "tool=mcp:h8s_record", "tool=mcp:test/h8c_show"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("missing %q in %q", want, b.String())
		}
	}
	if strings.Contains(b.String(), "ToolName") || calls[1].Tool != "call_mcp_tool" {
		t.Fatal("wrapper leaked into prompt or raw calls modified")
	}
	for _, input := range []string{"{", `{"Arguments":{}}`, `["tool"]`} {
		c := source.ToolCall{Tool: "call_mcp_tool", Input: input}
		if got := unpackMCPTool(c); got.Tool != c.Tool || got.Input != input {
			t.Errorf("malformed wrapper should stay raw: %+v", got)
		}
	}
}

func TestRepresentativeToolBudget(t *testing.T) {
	calls := make([]source.ToolCall, 180)
	for i := range calls {
		calls[i] = source.ToolCall{Tool: "probe", Input: fmt.Sprintf("probe-%03d", i)}
	}
	calls[90].Error = true
	calls[91].Tool = "apply_patch"
	calls[100].Files = []source.ToolFile{{Op: "delete"}}
	calls[101] = source.ToolCall{Tool: "call_mcp_tool", Input: `{"ToolName":"mcp_tool_alpha","Arguments":{"field":true}}`}
	calls[145].Error = true
	msg := envelope.CleanedMessage{Raw: source.RawMessage{Role: "assistant", Calls: calls}}
	var b, again strings.Builder
	writeCleanedMsg(&b, msg)
	writeCleanedMsg(&again, msg)
	if b.String() != again.String() || strings.Count(b.String(), "  tool=") != 24 || !strings.Contains(b.String(), "(156 additional tool calls omitted)") {
		t.Fatal(b.String())
	}
	remaining := b.String()
	for _, want := range []string{"probe-000", "probe-090", "probe-091", "probe-100", "mcp:mcp_tool_alpha", "probe-145", "probe-179"} {
		var found bool
		_, remaining, found = strings.Cut(remaining, want)
		if !found {
			t.Fatalf("missing or reordered %q in %s", want, b.String())
		}
	}
}

func TestSplitEpisodeRenderedByteBudget(t *testing.T) {
	for _, text := range []string{"测", "😀", "\U000e0001"} {
		calls := make([]source.ToolCall, 160)
		for i := range calls {
			calls[i] = source.ToolCall{Tool: "read", Input: strings.Repeat(text, 180), Output: strings.Repeat(text, 260)}
		}
		raw := make([]source.RawMessage, 9)
		for i := range raw {
			raw[i] = source.RawMessage{ID: int64(i + 1), Seq: int64(i), Role: "assistant", Calls: calls, Text: strings.Repeat(text, 1200)}
		}
		cleaned := envelope.CleanMessages(raw, config.EnvelopeRulesConfig{}, nil)
		chunks := splitEpisodeChunks(raw, cleaned, 0, 0)
		if len(chunks) < 2 {
			t.Fatalf("tool bytes did not cause a split")
		}
		count := 0
		cfg := config.DefaultConfig(config.ProfileCompanion)
		for _, chunk := range chunks {
			prior := cleaned[max(0, count-2):count]
			req := buildExtractEpisodeRequest(cfg, source.SessionCandidate{}, "repo:example/demo", "work", "interactive", false, prior, chunk.Cleaned, GateResult{}, nil, nil, nil)
			if before, _, ok := strings.Cut(req.Prompt, "## EPISODE TRANSCRIPT"); !ok || strings.Contains(before, "  tool=") || len(req.Prompt) > maxEpisodeChunkBytes+2*5*1024 {
				t.Fatalf("tool previews repeated across boundary (%d bytes)", len(req.Prompt))
			}
			if len(prior) > 0 && (len(prior[0].Raw.Calls) != 160 || !strings.Contains(req.Prompt, "calls_dropped=160")) {
				t.Fatal("prior context lost its tool count")
			}
			var b strings.Builder
			for _, cm := range chunk.Cleaned {
				if cm.Raw.Seq != int64(count) {
					t.Fatalf("message lost at %d", count)
				}
				writeCleanedMsg(&b, cm)
				count++
			}
			if b.Len() > 60*1024 {
				t.Fatalf("chunk has %d bytes", b.Len())
			}
		}
		if count != len(raw) {
			t.Fatalf("got %d messages, want %d", count, len(raw))
		}
	}
}

func TestFoldedShortConfirmationGate(t *testing.T) {
	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.EnvelopeRules.ContextSplitMarkers = []string{"=== Active Turn ==="}
	cfg.EnvelopeRules.StripPrefixRegexes = []string{`^\[chan:\d+\]\s*`}
	cfg.EnvelopeRules.SystemMessageRegexes = []string{`^\{"system_event":"wake"`}
	msgs := envelope.CleanMessages([]source.RawMessage{
		{Role: "user", Text: "history\n=== Active Turn ===\n{\"system_event\":\"wake\"}"},
		{Role: "user", Text: "history\n=== Active Turn ===\n[chan:123456] 同意"},
	}, cfg.EnvelopeRules, nil)
	gate := EvaluateGate(cfg, source.SessionCandidate{}, nil, msgs)
	if gate.Reason != "ultra_short_decision_cue" || gate.HumanTurns != 1 || gate.TotalHumanRunes != 2 {
		t.Fatalf("expected one short confirmation, got %+v", gate)
	}
}
