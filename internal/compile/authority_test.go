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

func TestAuthorityCrossCallbackSubstantiveQuote(t *testing.T) {
	t.Parallel()
	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.EnvelopeRules.AgentMessageRegexes = []string{"^Relay:"}
	cfg.EnvelopeRules.ScheduledFirstMessageRegex = "^Automated:"
	const key = "codex:approval"
	const pendingAnchor = "h8c://desk/codex:approval@t99"
	const denied = "missing_human_authority"
	const longQuote = "统一保留只读快照路径并禁止回写旧索引"

	type msg = source.RawMessage
	humanDecision := msg{Role: "user", Text: "好，拍板：" + longQuote + "，就这样执行。"}
	humanShort := msg{Role: "user", Text: "同意"}
	humanRedirect := msg{Role: "user", Text: "先等等，换个方向再讨论一下。"}
	proposal := msg{Role: "assistant", Text: "可以记录「快照路径」吗？"}
	relay := msg{Role: "user", Text: "Relay: async worker finished"}
	auto := msg{Role: "user", Text: "Automated: periodic check"}

	stamp := func(msgs []msg) []msg {
		out := append([]msg(nil), msgs...)
		for i := range out {
			out[i].ID = int64(i + 1)
			out[i].Seq = int64(i)
			out[i].Time = int64(1796500000000 + (i+1)*1000)
			out[i].Anchor = fmt.Sprintf("h8c://desk/%s#id%d", key, out[i].ID)
		}
		return out
	}

	makeOp := func(kind, statusTag, quote, opSessionKey, callerMode string) (outbox.Op, queuedRecord) {
		t.Helper()
		pending := fmt.Sprintf("h8c://desk/%s@t99", opSessionKey)
		var raw json.RawMessage
		var err error
		switch kind {
		case outbox.KindNote:
			raw, err = outbox.MarshalPayload(outbox.NotePayload{
				Title: "快照路径", Decision: "keep snapshot", StatusTag: statusTag, HumanQuote: quote,
				Anchors: []string{pending}, AuthorityAnchor: pending,
			})
		case outbox.KindRule:
			raw, err = outbox.MarshalPayload(outbox.RulePayload{
				SlotKey: "pref:snapshot-path", Domain: "work", Category: "preference", ScopeFilter: "*",
				Statement: longQuote, AuthorityAnchor: pending,
			})
		case outbox.KindRetract:
			raw, err = outbox.MarshalPayload(outbox.RetractPayload{
				TargetID: "slot:pref:old", Reason: "superseded", AuthorityAnchor: pending,
			})
		case outbox.KindProposal:
			raw, err = outbox.MarshalPayload(outbox.ProposalPayload{
				TargetID: "prop_20261205_01", Verdict: "approve", ExpectedCreatedAt: 100, ResolutionAnchor: pending,
			})
		default:
			t.Fatalf("unsupported kind %q", kind)
		}
		if err != nil {
			t.Fatal(err)
		}
		op := outbox.Op{
			Origin: outbox.OriginMCP, Kind: kind, SessionKey: opSessionKey, NodeID: "desk",
			Payload: raw, HumanQuote: quote,
			Caller: &outbox.Caller{Scope: "workspace:general", Domain: "work", PersonaMode: callerMode},
		}
		p, ok := readQueuedRecord(op)
		if !ok {
			t.Fatalf("invalid queued record fixture for %s", kind)
		}
		return op, p
	}

	// 1. Substantive >=12-rune quotes authorize note, rule, retract, and proposal across
	// AuthorAgent and AuthorSchedule callbacks (including stacked callbacks and cross-session hints).
	for _, tc := range []struct {
		name         string
		kind         string
		statusTag    string
		quote        string
		opSessionKey string
		prior        []msg
		wantHumanIdx int
	}{
		{"note-across-relay", outbox.KindNote, "decided", longQuote, key, []msg{humanDecision, relay}, 0},
		{"note-across-schedule", outbox.KindNote, "decided", longQuote, key, []msg{humanDecision, auto}, 0},
		{"rule-across-stacked-callbacks", outbox.KindRule, "", longQuote, key, []msg{humanDecision, relay, auto}, 0},
		{"retract-across-relay", outbox.KindRetract, "", longQuote, key, []msg{humanDecision, relay}, 0},
		{"proposal-across-schedule", outbox.KindProposal, "", longQuote, key, []msg{humanDecision, auto}, 0},
		{"cross-session-across-relay", outbox.KindRule, "", longQuote, "mcp:default", []msg{humanDecision, relay}, 0},
		{"unquoted-note-across-relay", outbox.KindNote, "implemented_unverified", "", key, []msg{humanShort, relay}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stamped := stamp(tc.prior)
			op, p := makeOp(tc.kind, tc.statusTag, tc.quote, tc.opSessionKey, "interactive")
			prior := envelope.ProcessSession(stamped, cfg, envelope.SessionOptions{}).Messages
			got, why := authorize(op, p, prior, key, cfg)
			if why != "" {
				t.Fatalf("got reason %q, want empty", why)
			}
			wantAnchor := stamped[tc.wantHumanIdx].Anchor
			wantTime := stamped[tc.wantHumanIdx].Time
			if got.SessionKey != key {
				t.Fatalf("got session key %q, want %q", got.SessionKey, key)
			}
			switch tc.kind {
			case outbox.KindNote:
				var note outbox.NotePayload
				if err := json.Unmarshal(got.Payload, &note); err != nil {
					t.Fatal(err)
				}
				wantAuth := wantAnchor
				if tc.statusTag != "decided" {
					wantAuth = ""
				}
				if !slices.Equal(note.Anchors, []string{wantAnchor}) || note.AuthorityAnchor != wantAuth || note.OccurredAt != wantTime {
					t.Fatalf("unexpected note payload: %+v (want anchor=%s time=%d)", note, wantAnchor, wantTime)
				}
			case outbox.KindRule:
				var rule outbox.RulePayload
				if err := json.Unmarshal(got.Payload, &rule); err != nil {
					t.Fatal(err)
				}
				if rule.AuthorityAnchor != wantAnchor || rule.DecidedAt != wantTime {
					t.Fatalf("unexpected rule payload: %+v", rule)
				}
			case outbox.KindRetract:
				var ret outbox.RetractPayload
				if err := json.Unmarshal(got.Payload, &ret); err != nil {
					t.Fatal(err)
				}
				if ret.AuthorityAnchor != wantAnchor || ret.DecidedAt != wantTime {
					t.Fatalf("unexpected retract payload: %+v", ret)
				}
			case outbox.KindProposal:
				var prop outbox.ProposalPayload
				if err := json.Unmarshal(got.Payload, &prop); err != nil {
					t.Fatal(err)
				}
				if prop.ResolutionAnchor != wantAnchor || prop.ResolvedAt != wantTime {
					t.Fatalf("unexpected proposal payload: %+v", prop)
				}
			}
		})
	}

	// 2. Rejections across callbacks: short replies, short quotes (<12 normalized runes),
	// newer AuthorHuman redirects (never skip past newer human turns), worker persona, and truncated human turns.
	for _, tc := range []struct {
		name       string
		kind       string
		statusTag  string
		quote      string
		callerMode string
		prior      []msg
		wantReason string
	}{
		{"short-human-reply-across-relay", outbox.KindNote, "decided", "同意", "interactive", []msg{proposal, humanShort, relay}, denied},
		{"short-quote-in-long-human-across-relay", outbox.KindRule, "", "保留只读快照路径", "interactive", []msg{humanDecision, relay}, denied},
		{"whitespace-padded-short-quote-across-relay", outbox.KindRule, "", "  \"只读快照路径\"  ", "interactive", []msg{humanDecision, relay}, denied},
		{"empty-quote-decided-across-relay", outbox.KindNote, "decided", "", "interactive", []msg{humanDecision, relay}, denied},
		{"newer-human-redirect-blocks-older-human", outbox.KindNote, "decided", longQuote, "interactive", []msg{humanDecision, humanRedirect, relay}, denied},
		{"newer-human-redirect-blocks-older-rule", outbox.KindRule, "", longQuote, "interactive", []msg{humanDecision, humanRedirect, auto}, denied},
		{"worker-caller-denied-decided", outbox.KindNote, "decided", longQuote, "worker", []msg{humanDecision, relay}, denied},
		{"worker-caller-denied-unquoted-note", outbox.KindNote, "implemented_unverified", "", "worker", []msg{humanDecision, relay}, denied},
		{"truncated-human-behind-callback", outbox.KindRule, "", longQuote, "interactive", []msg{{Role: "user", Text: humanDecision.Text, Truncated: true}, relay}, pendingSource},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stamped := stamp(tc.prior)
			op, p := makeOp(tc.kind, tc.statusTag, tc.quote, key, tc.callerMode)
			prior := envelope.ProcessSession(stamped, cfg, envelope.SessionOptions{}).Messages
			_, why := authorize(op, p, prior, key, cfg)
			if why != tc.wantReason {
				t.Fatalf("got reason %q, want %q", why, tc.wantReason)
			}
		})
	}
	_ = pendingAnchor
}
