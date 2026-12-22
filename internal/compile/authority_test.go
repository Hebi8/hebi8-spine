package compile

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/envelope"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/source"
)

func TestAuthorityTurnBoundaries(t *testing.T) {
	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.EnvelopeRules.AgentMessageRegexes = []string{"^Relay:"}
	cfg.EnvelopeRules.ScheduledFirstMessageRegex = "^Automated:"
	const key = "codex:approval"
	const anchor = "h8c://desk/codex:approval@t9"
	const denied = "missing_human_authority"
	type msg = source.RawMessage
	proposal := msg{Role: "assistant", Text: "可以记录「表格约定」吗？"}
	yes := msg{Role: "user", Text: "同意"}
	relay := msg{Role: "user", Text: "Relay: sender"}
	auto := msg{Role: "user", Text: "Automated: schedule"}
	for _, c := range []struct {
		name, status, quote string
		prior               []msg
		reason              string
	}{
		{"skip-transport", "decided", "同意", []msg{proposal, {Role: "system"}, {Role: "tool"}, {Role: "user", Kind: "meta"}, {Role: "assistant", Kind: "meta"}, {Role: "assistant", Sidechain: "child"}, {Role: "user", Text: "<system-reminder>metadata</system-reminder>"}, yes}, ""},
		{"other-human", "decided", "同意", []msg{proposal, {Role: "user", Text: "等等"}, yes}, denied},
		{"relay", "decided", "同意", []msg{proposal, relay, yes}, denied},
		{"scheduled", "decided", "同意", []msg{proposal, auto, yes}, denied},
		{"late-relay", "decided", "同意", []msg{proposal, yes, relay}, denied},
		{"late-schedule", "decided", "同意", []msg{proposal, yes, auto}, denied},
		{"other-proposal", "decided", "同意", []msg{proposal, {Role: "assistant", Text: "改成另一件事吗？"}, yes}, denied},
		{"truncated-proposal", "decided", "同意", []msg{{Role: "assistant", Text: proposal.Text, Truncated: true}, yes}, pendingSource},
		{"truncated-human", "decided", "同意", []msg{proposal, {Role: "user", Text: yes.Text, Truncated: true}}, pendingSource},
		{"unverified", "implemented_unverified", "", []msg{{Role: "user", Text: "跑一下测试"}}, ""},
		{"unconfirmed", "proposed_unconfirmed", "", []msg{{Role: "user", Text: "跑一下测试"}}, ""},
		{"no-human", "implemented_unverified", "", []msg{relay}, denied},
		{"still-needs-approval", "decided", "", []msg{{Role: "user", Text: "跑一下测试"}}, denied},
	} {
		t.Run(c.name, func(t *testing.T) {
			for i := range c.prior {
				m := &c.prior[i]
				m.ID, m.Seq, m.Time = int64(i+1), int64(i), int64(i+1)
				m.Anchor = fmt.Sprintf("h8c://desk/%s#id%d", key, m.ID)
			}
			raw, err := outbox.MarshalPayload(outbox.NotePayload{Title: "表格约定", Decision: "export", StatusTag: c.status, HumanQuote: c.quote, Anchors: []string{anchor}})
			if err != nil {
				t.Fatal(err)
			}
			op := outbox.Op{Origin: outbox.OriginMCP, Kind: "note", SessionKey: key, NodeID: "desk", Payload: raw, HumanQuote: c.quote, Caller: &outbox.Caller{Scope: "workspace:general", Domain: "work"}}
			p, ok := readQueuedRecord(op)
			if !ok {
				t.Fatal("invalid fixture")
			}
			prior := envelope.ProcessSession(c.prior, cfg, envelope.SessionOptions{}).Messages
			got, why := authorize(op, p, prior, key, cfg)
			if why != c.reason {
				t.Fatalf("got %q want %q", why, c.reason)
			}
			if why != "" {
				return
			}
			var note outbox.NotePayload
			if err := json.Unmarshal(got.Payload, &note); err != nil {
				t.Fatal(err)
			}
			h := c.prior[len(c.prior)-1].Anchor
			anchors := []string{h}
			authority := ""
			if c.status == "decided" {
				anchors = []string{c.prior[0].Anchor, h}
				authority = h
			}
			if !slices.Equal(note.Anchors, anchors) || note.AuthorityAnchor != authority || note.HumanQuote != "" {
				t.Fatalf("wrong anchors: %+v", note)
			}
		})
	}
}
