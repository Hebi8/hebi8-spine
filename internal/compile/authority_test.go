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
	t.Parallel()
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
}

func TestAuthorityUnquotedShortToolCallAndUIActionConfirm(t *testing.T) {
	t.Parallel()
	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.EnvelopeRules.AgentMessageRegexes = []string{"^Relay:"}
	const key = "antigravity:primary-ui"
	const denied = "missing_human_authority"

	type msg = source.RawMessage
	stamp := func(msgs []msg) []msg {
		out := append([]msg(nil), msgs...)
		for i := range out {
			out[i].ID = int64(i + 1)
			out[i].Seq = int64(i)
			out[i].Time = int64(1796510000000 + (i+1)*1000)
			out[i].Anchor = fmt.Sprintf("h8c://desk/%s#id%d", key, out[i].ID)
		}
		return out
	}

	makeOp := func(kind, verdict, opSessionKey, callerMode string) (outbox.Op, queuedRecord) {
		t.Helper()
		pending := fmt.Sprintf("h8c://desk/%s@t99", opSessionKey)
		var raw json.RawMessage
		var err error
		switch kind {
		case outbox.KindProposal:
			raw, err = outbox.MarshalPayload(outbox.ProposalPayload{
				TargetID: "prop_20261205_01", Verdict: verdict, ExpectedCreatedAt: 100, ResolutionAnchor: pending,
			})
		case outbox.KindRule:
			raw, err = outbox.MarshalPayload(outbox.RulePayload{
				SlotKey: "pref:snapshot-path", Domain: "work", Category: "preference", ScopeFilter: "*",
				Statement: "保留只读快照路径", AuthorityAnchor: pending,
			})
		case outbox.KindNote:
			raw, err = outbox.MarshalPayload(outbox.NotePayload{
				Title: "单写者锁策略", Decision: "仅编译进程写库", StatusTag: "decided",
				Anchors: []string{pending}, AuthorityAnchor: pending,
			})
		default:
			t.Fatalf("unsupported kind %q", kind)
		}
		if err != nil {
			t.Fatal(err)
		}
		op := outbox.Op{
			Origin: outbox.OriginMCP, Kind: kind, SessionKey: opSessionKey, NodeID: "desk",
			Payload: raw,
			Caller:  &outbox.Caller{Scope: "workspace:general", Domain: "work", PersonaMode: callerMode},
		}
		p, ok := readQueuedRecord(op)
		if !ok {
			t.Fatalf("invalid queued record for %s", kind)
		}
		return op, p
	}

	prevCallProp := msg{Role: "assistant", Text: "Done.", Calls: []source.ToolCall{{Tool: "bus_say", Input: `{"detail":"待审批提案 prop_20261205_01，请确认"}`}}}
	prevCallNote := msg{Role: "assistant", Text: "", Calls: []source.ToolCall{{Tool: "bus_say", Input: `{"detail":"建议定稿：单写者锁策略（仅编译进程写库）"}`}}}
	prevTextProp := msg{Role: "assistant", Text: "请确认是否执行提案 prop_20261205_01。"}
	prevUnrelated := msg{Role: "assistant", Text: "今天构构建脚本跑完了。"}
	relay := msg{Role: "user", Text: "Relay: async worker callback"}

	cases := []struct {
		name         string
		kind         string
		verdict      string
		opSessionKey string
		callerMode   string
		prior        []msg
		wantReason   string
		wantDualNote bool
	}{
		{"short-unquoted-bound-toolcall-proposal", outbox.KindProposal, "approve", key, "interactive", []msg{prevCallProp, {Role: "user", Text: "同意"}}, "", false},
		{"short-unquoted-bound-toolcall-plan-a", outbox.KindProposal, "approve", key, "interactive", []msg{prevCallProp, {Role: "user", Text: "按A"}}, "", false},
		{"short-unquoted-negated-plan-a-denied", outbox.KindProposal, "approve", key, "interactive", []msg{prevCallProp, {Role: "user", Text: "不要按A执行"}}, denied, false},
		{"short-unquoted-approve-cannot-reject", outbox.KindProposal, "reject", key, "interactive", []msg{prevCallProp, {Role: "user", Text: "好"}}, denied, false},
		{"short-unquoted-reject-verdict-allowed", outbox.KindProposal, "reject", key, "interactive", []msg{prevCallProp, {Role: "user", Text: "驳回"}}, "", false},
		{"short-unquoted-bound-toolcall-note", outbox.KindNote, "", key, "interactive", []msg{prevCallNote, {Role: "user", Text: "好"}}, "", true},
		{"short-unquoted-toolcall-truncated-pending", outbox.KindProposal, "approve", key, "interactive", []msg{{Role: "assistant", Text: "", Calls: []source.ToolCall{{Tool: "bus_say", Truncated: true}}}, {Role: "user", Text: "同意"}}, pendingSource, false},
		{"short-unquoted-unbound-toolcall-denied", outbox.KindProposal, "approve", "mcp:default", "interactive", []msg{prevCallProp, {Role: "user", Text: "同意"}}, denied, false},
		{"ui-action-bound-proposal-from-prev-call", outbox.KindProposal, "approve", key, "interactive", []msg{prevCallProp, {Role: "user", Text: "[界面交互操作] 确认按上述勾选落盘规则并执行本仓改动\n- 先把刚才确认的提案落盘: 开启"}}, "", false},
		{"ui-action-toggle-off-denied", outbox.KindProposal, "approve", key, "interactive", []msg{prevCallProp, {Role: "user", Text: "[界面交互操作] 确认按上述勾选落盘规则并执行\n- 落盘提案与规则: 关闭"}}, denied, false},
		{"ui-action-fullwidth-colon-toggle-off-denied", outbox.KindProposal, "approve", key, "interactive", []msg{prevCallProp, {Role: "user", Text: "[界面交互操作] 确认按上述勾选落盘规则并执行\n- 落盘提案与规则：关闭"}}, denied, false},
		{"ui-action-reject-header-switch-on-allows-reject", outbox.KindProposal, "reject", key, "interactive", []msg{prevTextProp, {Role: "user", Text: "[界面交互操作] 驳回所选提案\n- prop_20261205_01: 开启"}}, "", false},
		{"ui-action-reject-header-switch-on-denies-approve", outbox.KindProposal, "approve", key, "interactive", []msg{prevTextProp, {Role: "user", Text: "[界面交互操作] 驳回所选提案\n- prop_20261205_01: 开启"}}, denied, false},
		{"ui-action-anon-defer-denied", outbox.KindProposal, "approve", key, "interactive", []msg{prevCallProp, {Role: "user", Text: "[界面交互操作] 确认提交\n- 落盘提案与规则: 暂缓讨论"}}, denied, false},
		{"ui-action-anon-unrecognized-ledger-val-denied", outbox.KindProposal, "approve", key, "interactive", []msg{prevCallProp, {Role: "user", Text: "[界面交互操作] 确认提交\n- 落盘提案与规则: 再看看"}}, denied, false},
		{"ui-action-neutral-header-switch-on-denied", outbox.KindProposal, "approve", key, "interactive", []msg{prevCallProp, {Role: "user", Text: "[界面交互操作] 提交表单\n- 调试开关: 开启"}}, denied, false},
		{"ui-action-view-details-denied", outbox.KindProposal, "approve", key, "interactive", []msg{prevCallProp, {Role: "user", Text: "[界面交互操作] 查看详情"}}, denied, false},
		{"ui-action-neutral-unrecognized-denied", outbox.KindProposal, "approve", key, "interactive", []msg{prevCallProp, {Role: "user", Text: "[界面交互操作] 展开更多信息"}}, denied, false},
		{"ui-action-bound-rule-from-self-text", outbox.KindRule, "", key, "interactive", []msg{{Role: "user", Text: "[界面交互操作] 确认落盘规则 pref:snapshot-path\n- 写入账本: 开启"}}, "", false},
		{"ui-action-bound-note-dual-anchor", outbox.KindNote, "", key, "interactive", []msg{prevCallNote, {Role: "user", Text: "[界面交互操作] 按此落盘"}}, "", true},
		{"ui-action-bound-short-11-runes", outbox.KindProposal, "approve", key, "interactive", []msg{prevTextProp, {Role: "user", Text: "[界面交互操作] 批准"}}, "", false},
		{"ui-action-reject-verdict-allowed", outbox.KindProposal, "reject", key, "interactive", []msg{prevTextProp, {Role: "user", Text: "[界面交互操作] 驳回提案 prop_20261205_01"}}, "", false},
		{"ui-action-approve-click-cannot-authorize-reject-verdict", outbox.KindProposal, "reject", key, "interactive", []msg{prevTextProp, {Role: "user", Text: "[界面交互操作] 批准提案 prop_20261205_01"}}, denied, false},
		{"ui-action-reject-on-approve-denied", outbox.KindProposal, "approve", key, "interactive", []msg{prevTextProp, {Role: "user", Text: "[界面交互操作] 驳回提案 prop_20261205_01"}}, denied, false},
		{"ui-action-cancel-denied", outbox.KindProposal, "approve", key, "interactive", []msg{prevTextProp, {Role: "user", Text: "[界面交互操作] 取消本次操作"}}, denied, false},
		{"ui-action-bullet-reject-on-approve-denied", outbox.KindProposal, "approve", key, "interactive", []msg{prevTextProp, {Role: "user", Text: "[界面交互操作] 执行提案裁决\n- prop_20261205_01: 驳回"}}, denied, false},
		{"ui-action-mixed-per-target-approve-allowed", outbox.KindProposal, "approve", key, "interactive", []msg{prevTextProp, {Role: "user", Text: "[界面交互操作] 执行提案裁决\n- prop_20261205_01: 批准\n- prop_20261205_02: 驳回"}}, "", false},
		{"ui-action-mixed-per-target-reject-allowed", outbox.KindProposal, "reject", key, "interactive", []msg{prevTextProp, {Role: "user", Text: "[界面交互操作] 执行提案裁决\n- prop_20261205_01: 驳回\n- prop_20261205_02: 批准"}}, "", false},
		{"ui-action-mixed-per-target-no-cross-reject", outbox.KindProposal, "reject", key, "interactive", []msg{prevTextProp, {Role: "user", Text: "[界面交互操作] 执行提案裁决\n- prop_20261205_01: 批准\n- prop_20261205_02: 驳回"}}, denied, false},
		{"ui-action-mixed-same-line-multi-id-denied", outbox.KindProposal, "approve", key, "interactive", []msg{prevTextProp, {Role: "user", Text: "[界面交互操作] 执行提案裁决\n- 批量选择: 批准 prop_20261205_01、驳回 prop_20261205_02"}}, denied, false},
		{"ui-action-other-target-only-reject-denied", outbox.KindProposal, "reject", key, "interactive", []msg{prevTextProp, {Role: "user", Text: "[界面交互操作] 执行提案裁决\n- prop_20261205_02: 驳回"}}, denied, false},
		{"ui-action-other-target-header-approve-denied", outbox.KindProposal, "approve", key, "interactive", []msg{prevTextProp, {Role: "user", Text: "[界面交互操作] 批准提案 prop_20261205_02"}}, denied, false},
		{"ui-action-mixed-anonymous-bullets-denied", outbox.KindProposal, "approve", key, "interactive", []msg{prevTextProp, {Role: "user", Text: "[界面交互操作] 执行提案裁决\n- 提案 ①: 批准\n- 提案 ②: 驳回"}}, denied, false},
		{"ui-action-target-bullet-off-denied", outbox.KindProposal, "approve", key, "interactive", []msg{prevTextProp, {Role: "user", Text: "[界面交互操作] 确认执行\n- prop_20261205_01: 关闭"}}, denied, false},
		{"ui-action-target-bullet-ambiguous-denied", outbox.KindProposal, "approve", key, "interactive", []msg{prevTextProp, {Role: "user", Text: "[界面交互操作] 确认执行\n- prop_20261205_01: 暂缓讨论"}}, denied, false},
		{"ui-action-bullet-prose-mentioning-cancel-allowed", outbox.KindProposal, "approve", key, "interactive", []msg{prevTextProp, {Role: "user", Text: "[界面交互操作] 确认按上述勾选落盘\n- 本仓修复项: A. 修复取消按钮焦点"}}, "", false},
		{"ui-action-unbound-denied", outbox.KindProposal, "approve", "mcp:default", "interactive", []msg{prevCallProp, {Role: "user", Text: "[界面交互操作] 按此落盘"}}, denied, false},
		{"ui-action-across-callback-denied", outbox.KindProposal, "approve", key, "interactive", []msg{prevCallProp, {Role: "user", Text: "[界面交互操作] 按此落盘"}, relay}, denied, false},
		{"ui-action-worker-denied", outbox.KindProposal, "approve", key, "worker", []msg{prevCallProp, {Role: "user", Text: "[界面交互操作] 按此落盘"}}, denied, false},
		{"ui-action-unrelated-target-denied", outbox.KindProposal, "approve", key, "interactive", []msg{prevUnrelated, {Role: "user", Text: "[界面交互操作] 按此落盘"}}, denied, false},
		{"ui-action-prev-truncated-pending", outbox.KindProposal, "approve", key, "interactive", []msg{{Role: "assistant", Text: "请确认", Truncated: true}, {Role: "user", Text: "[界面交互操作] 按此落盘"}}, pendingSource, false},
		{"ui-action-prev-calls-dropped-pending", outbox.KindProposal, "approve", key, "interactive", []msg{{Role: "assistant", Text: "Done.", CallsDropped: 1}, {Role: "user", Text: "[界面交互操作] 按此落盘"}}, pendingSource, false},
		{"ordinary-long-prose-empty-quote-denied", outbox.KindRule, "", key, "interactive", []msg{{Role: "assistant", Text: "建议写入 pref:snapshot-path"}, {Role: "user", Text: "先别管那个，帮我查一下今天的构建日志为什么超时了。"}}, denied, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stamped := stamp(tc.prior)
			op, p := makeOp(tc.kind, tc.verdict, tc.opSessionKey, tc.callerMode)
			prior := envelope.ProcessSession(stamped, cfg, envelope.SessionOptions{}).Messages
			got, why := authorize(op, p, prior, key, cfg)
			if why != tc.wantReason {
				t.Fatalf("got reason %q, want %q", why, tc.wantReason)
			}
			if why != "" {
				return
			}
			hAnchor := stamped[len(stamped)-1].Anchor
			switch tc.kind {
			case outbox.KindNote:
				var note outbox.NotePayload
				if err := json.Unmarshal(got.Payload, &note); err != nil {
					t.Fatal(err)
				}
				wantAnchors := []string{hAnchor}
				if tc.wantDualNote {
					wantAnchors = []string{stamped[0].Anchor, hAnchor}
				}
				if !slices.Equal(note.Anchors, wantAnchors) || note.AuthorityAnchor != hAnchor || note.HumanQuote != "" || got.HumanQuote != "" {
					t.Fatalf("unexpected note anchors: %+v (want %v)", note, wantAnchors)
				}
			case outbox.KindRule:
				var rule outbox.RulePayload
				if err := json.Unmarshal(got.Payload, &rule); err != nil {
					t.Fatal(err)
				}
				if rule.AuthorityAnchor != hAnchor || got.HumanQuote != "" {
					t.Fatalf("unexpected rule payload: %+v", rule)
				}
			case outbox.KindProposal:
				var prop outbox.ProposalPayload
				if err := json.Unmarshal(got.Payload, &prop); err != nil {
					t.Fatal(err)
				}
				if prop.ResolutionAnchor != hAnchor || got.HumanQuote != "" {
					t.Fatalf("unexpected proposal payload: %+v", prop)
				}
			}
		})
	}
}
