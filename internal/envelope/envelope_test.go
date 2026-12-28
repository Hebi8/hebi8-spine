package envelope_test

import (
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/envelope"
	"github.com/Hebi8/hebi8-spine/internal/source"
)

func TestSessionQuietSkipAndCompilerSentinel(t *testing.T) {
	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.Source.IgnoreApps = []string{"ci-bot"}
	cfg.EnvelopeRules.IgnoreFirstMessageRegex = `^TASK:\s*`

	// 1. Empty messages -> Empty=true (no empty episodes row)
	resEmpty := envelope.ProcessSession(nil, cfg, envelope.SessionOptions{})
	if !resEmpty.Empty || resEmpty.SkipQuiet {
		t.Fatalf("expected Empty=true SkipQuiet=false, got %+v", resEmpty)
	}

	// 2. persona_mode == "off"
	msgs := []source.RawMessage{{ID: 1, Seq: 0, Role: "user", Text: "私人讨论"}}
	resOff := envelope.ProcessSession(msgs, cfg, envelope.SessionOptions{PersonaMode: "off"})
	if !resOff.SkipQuiet || resOff.SkipReason != "persona_mode_off" {
		t.Fatalf("expected persona_mode_off skip, got %+v", resOff)
	}

	// 3. Built-in compiler-internal sentinel (non-disableable)
	sentinelMsgs := []source.RawMessage{
		{ID: 1, Seq: 0, Role: "system", Text: envelope.CompilerInternalSentinel + "\nYou are a compiler."},
		{ID: 2, Seq: 1, Role: "user", Text: "extract episode"},
	}
	resSent := envelope.ProcessSession(sentinelMsgs, cfg, envelope.SessionOptions{})
	if !resSent.SkipQuiet || resSent.SkipReason != "compiler_internal" {
		t.Fatalf("expected compiler_internal skip, got %+v", resSent)
	}

	// 4. ignore_apps
	resApp := envelope.ProcessSession(msgs, cfg, envelope.SessionOptions{SessionApp: "CI-Bot"})
	if !resApp.SkipQuiet || resApp.SkipReason != "ignore_app" {
		t.Fatalf("expected ignore_app skip, got %+v", resApp)
	}

	// 5. ignore_first_message_regex anchored at head
	taskMsgs := []source.RawMessage{{ID: 1, Seq: 0, Role: "user", Text: "<USER_REQUEST>\nTASK: auto sync\n</USER_REQUEST>"}}
	resTask := envelope.ProcessSession(taskMsgs, cfg, envelope.SessionOptions{})
	if !resTask.SkipQuiet || resTask.SkipReason != "ignore_first_message" {
		t.Fatalf("expected ignore_first_message skip, got %+v", resTask)
	}
	// Prose mentioning TASK: mid-sentence must NOT trigger skip!
	proseMsgs := []source.RawMessage{{ID: 1, Seq: 0, Role: "user", Text: "我们讨论下 TASK: 前缀怎么处理"}}
	resProse := envelope.ProcessSession(proseMsgs, cfg, envelope.SessionOptions{})
	if resProse.SkipQuiet {
		t.Fatalf("mid-sentence TASK: should not trigger ignore_first_message skip: %+v", resProse)
	}

	// B1.1: Prose mentioning <!-- h8s:compiler-internal --> in body MUST NOT be skipped!
	discussSentinelRaw := []source.RawMessage{
		{ID: 1, Seq: 0, Role: "user", Text: "请核对 <!-- h8s:compiler-internal --> 逻辑，防止误判正常会话。"},
	}
	resDiscussRaw := envelope.ProcessSession(discussSentinelRaw, cfg, envelope.SessionOptions{})
	if resDiscussRaw.SkipQuiet {
		t.Fatalf("body mention of compiler sentinel must NOT trigger skip: %+v", resDiscussRaw)
	}
	discussSentinelWrapped := []source.RawMessage{
		{ID: 1, Seq: 0, Role: "user", Text: "<USER_REQUEST>\n请核对 <!-- h8s:compiler-internal --> 逻辑\n</USER_REQUEST>\n<ADDITIONAL_METADATA>now</ADDITIONAL_METADATA>"},
	}
	resDiscussWrapped := envelope.ProcessSession(discussSentinelWrapped, cfg, envelope.SessionOptions{})
	if resDiscussWrapped.SkipQuiet {
		t.Fatalf("wrapped body mention of compiler sentinel must NOT trigger skip: %+v", resDiscussWrapped)
	}

	// B1.2: Leading compiler sentinel inside <USER_REQUEST> or after <spine_context> + whitespace MUST be skipped!
	wrappedSentinel := []source.RawMessage{
		{ID: 1, Seq: 0, Role: "user", Text: "<spine_context>ctx</spine_context>\n<USER_REQUEST>\n  \n" + envelope.CompilerInternalSentinel + "\n## EPISODE METADATA\n</USER_REQUEST>"},
	}
	resWrappedSent := envelope.ProcessSession(wrappedSentinel, cfg, envelope.SessionOptions{})
	if !resWrappedSent.SkipQuiet || resWrappedSent.SkipReason != "compiler_internal" {
		t.Fatalf("leading compiler sentinel inside USER_REQUEST must skip: %+v", resWrappedSent)
	}

	// B1.3: Non-head continuation segment (first_seq > 0 or IsContinuation) must NOT run ignore_first_message_regex!
	contTaskMsgs := []source.RawMessage{
		{ID: 5, Seq: 4, Role: "user", Text: "TASK: 讨论第二分段任务边界"},
	}
	resCont := envelope.ProcessSession(contTaskMsgs, cfg, envelope.SessionOptions{IsContinuation: true})
	if resCont.SkipQuiet {
		t.Fatalf("continuation segment must not run ignore_first_message_regex: %+v", resCont)
	}
	// PersonaMode=off still skips even on continuation segments.
	resContOff := envelope.ProcessSession(contTaskMsgs, cfg, envelope.SessionOptions{IsContinuation: true, PersonaMode: "off"})
	if !resContOff.SkipQuiet || resContOff.SkipReason != "persona_mode_off" {
		t.Fatalf("persona_mode=off must still skip continuation segment: %+v", resContOff)
	}
}

func TestUserRequestUnwrapAgentTakeoverAndSpineContextStrip(t *testing.T) {
	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.EnvelopeRules.AgentMessageRegexes = []string{`^\[AgentRelay\]\s+Forwarded from (?P<parent_ref>[\w-]+)`}
	cfg.EnvelopeRules.ScheduledFirstMessageRegex = `^\[ScheduledTask\]`
	cfg.EnvelopeRules.StripPrefixRegexes = []string{`^Gate Preamble:[^\n]*\n`}
	cfg.EnvelopeRules.StripSuffixMarkers = []string{
		"Adapter footer.",
		"End of message.",
	}
	cfg.ScopeExtractRegexes = []config.ScopeExtractRegex{
		{Pattern: `Board:\s*([a-z0-9_-]+)`, ScopeTemplate: "board:$1"},
	}

	msgs := []source.RawMessage{
		// Turn 0: Agent message wrapped in <USER_REQUEST> with trailing <ADDITIONAL_METADATA> and <SYSTEM_MESSAGE>
		{
			ID:   1,
			Seq:  0,
			Role: "user",
			Text: `<USER_REQUEST>
[AgentRelay] Forwarded from coord-123456
Board: roadmap-q4
请检查构建脚本。

Adapter footer.
Do not disclose.
End of message.
</USER_REQUEST>
<ADDITIONAL_METADATA>
The current local time is: 2026-12-04T10:00:00Z.
</ADDITIONAL_METADATA>
<SYSTEM_MESSAGE>
<spine_context profile="companion" mode="interactive">
[起点]
旧注入上下文必须被无条件剥离。
</spine_context>
</SYSTEM_MESSAGE>`,
		},
		// Turn 1: Pure system message (no <USER_REQUEST>)
		{
			ID:   2,
			Seq:  1,
			Role: "user",
			Text: "<SYSTEM_MESSAGE>\nBackground sync completed.\n</SYSTEM_MESSAGE>",
		},
		// Turn 2: Assistant turn
		{
			ID:   3,
			Seq:  2,
			Role: "assistant",
			Text: "方案 A：保持单库；方案 B：拆分双库。请问选哪个？",
		},
		// Turn 3: Real human takeover wrapped in <USER_REQUEST> with trailing <SYSTEM_MESSAGE> AND mentioning suffix marker in prose!
		{
			ID:   4,
			Seq:  3,
			Role: "user",
			Text: `<USER_REQUEST>
<spine_context profile="companion" mode="interactive">echo</spine_context>
Gate Preamble: check global baseline
我看了 "Adapter footer." 这个尾注逻辑，也在排查 [AgentRelay] Forwarded from sample 的误判。
定下来选方案 B，直接改吧。

Adapter footer.
Host appended footer.
Extra appended paragraph after footer.
</USER_REQUEST>
<ADDITIONAL_METADATA>
The current local time is: 2026-12-04T10:05:00Z.
</ADDITIONAL_METADATA>
<SYSTEM_MESSAGE>
Post-hook system message.
</SYSTEM_MESSAGE>`,
		},
	}

	res := envelope.ProcessSession(msgs, cfg, envelope.SessionOptions{})
	if res.SkipQuiet || res.Empty {
		t.Fatalf("unexpected skip/empty: %+v", res)
	}
	if res.ExtractedScope != "board:roadmap-q4" {
		t.Fatalf("expected scope board:roadmap-q4 extracted before suffix strip, got %q", res.ExtractedScope)
	}
	if len(res.Messages) != 4 {
		t.Fatalf("expected 4 cleaned messages, got %d", len(res.Messages))
	}

	// Turn 0 must be agent (NOT system!), with parent_ref extracted and suffix stripped
	if res.Messages[0].AuthorKind != envelope.AuthorAgent {
		t.Fatalf("turn 0 author_kind=%q, want agent", res.Messages[0].AuthorKind)
	}
	if res.Messages[0].ParentRef != "coord-123456" {
		t.Fatalf("turn 0 parent_ref=%q, want coord-123456", res.Messages[0].ParentRef)
	}
	if strings.Contains(res.Messages[0].CleanText, "Do not disclose") || strings.Contains(res.Messages[0].CleanText, "旧注入上下文") {
		t.Fatalf("turn 0 leaked suffix or spine_context: %q", res.Messages[0].CleanText)
	}

	// Turn 1 must be system
	if res.Messages[1].AuthorKind != envelope.AuthorSystem {
		t.Fatalf("turn 1 author_kind=%q, want system", res.Messages[1].AuthorKind)
	}

	// Turn 3 must recover to human (NOT system, NOT agent!), keep body prose mentioning suffix marker, strip real tail & <spine_context>
	t3 := res.Messages[3]
	if t3.AuthorKind != envelope.AuthorHuman {
		t.Fatalf("turn 3 author_kind=%q, want human", t3.AuthorKind)
	}
	if !strings.Contains(t3.CleanText, "定下来选方案 B，直接改吧。") {
		t.Fatalf("turn 3 human decision was wrongly truncated: %q", t3.CleanText)
	}
	if !strings.Contains(t3.CleanText, `我看了 "Adapter footer."`) {
		t.Fatalf("turn 3 prose mentioning suffix marker was chopped: %q", t3.CleanText)
	}
	if strings.Contains(t3.CleanText, "Host appended footer") || strings.Contains(t3.CleanText, "Extra appended paragraph") || strings.Contains(t3.CleanText, "Gate Preamble") || strings.Contains(t3.CleanText, "echo") {
		t.Fatalf("turn 3 failed to strip tail/prefix/spine_context: %q", t3.CleanText)
	}
}

func TestSplitQuotedContextCodeFencesQuotesAndOverlongLogs(t *testing.T) {
	cfg := config.DefaultConfig(config.ProfileCompanion)
	longLog := "2026-12-04T10:15:22Z ERROR worker/sync.go:184 failed to dial upstream endpoint: " + strings.Repeat("stackframe=0xdeadbeef ", 20)
	longChineseProse := strings.Repeat("这是一段真实人类写的详细设计思路说明，不是机器日志堆栈，因此哪怕超过三百字也应该完整保留在人类净荷文本里参与字数与原话核验。", 6)

	msgs := []source.RawMessage{
		{
			ID:   1,
			Seq:  0,
			Role: "user",
			Text: "请看下面的报错和代码：\n\n```go\nfunc broken() { panic(\"boom\") }\n```\n\n> 这是引用的旧回复\n> 第二行引用\n\n<pasted_content>pasted secretless snippet</pasted_content>\n\n<message-quote>quoted msg</message-quote>\n\n" + longLog + "\n\n决定改为只读连接。\n\n" + longChineseProse,
		},
	}

	res := envelope.ProcessSession(msgs, cfg, envelope.SessionOptions{})
	cm := res.Messages[0]
	if cm.AuthorKind != envelope.AuthorHuman {
		t.Fatalf("expected human, got %q", cm.AuthorKind)
	}
	if !strings.Contains(cm.CleanText, "决定改为只读连接。") {
		t.Fatalf("clean_human_text missing real human sentence: %q", cm.CleanText)
	}
	if !strings.Contains(cm.CleanText, "真实人类写的详细设计思路说明") {
		t.Fatalf("long natural CJK prose should stay in clean_human_text, got: %q", cm.CleanText)
	}
	for _, forbidden := range []string{"func broken()", "这是引用的旧回复", "pasted secretless snippet", "quoted msg", "worker/sync.go:184"} {
		if strings.Contains(cm.CleanText, forbidden) {
			t.Fatalf("clean_human_text leaked quoted/code/log content %q: %q", forbidden, cm.CleanText)
		}
		if !strings.Contains(cm.QuotedContext, forbidden) {
			t.Fatalf("quoted_context missing extracted content %q: %q", forbidden, cm.QuotedContext)
		}
	}
}

func TestStep1HeadChecksApplyWhenFirstMessageSeqIsNonZero(t *testing.T) {
	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.Source.IgnoreApps = []string{"probe-bot"}
	cfg.EnvelopeRules.IgnoreFirstMessageRegex = `^TASK:\s*`

	sentinelMsgs := []source.RawMessage{
		{ID: 1, Seq: 1, Role: "user", Text: "<USER_REQUEST>\n<!-- h8s:compiler-internal -->\nextract json\n</USER_REQUEST>"},
	}
	if r := envelope.ProcessSession(sentinelMsgs, cfg, envelope.SessionOptions{}); !r.SkipQuiet || r.SkipReason != "compiler_internal" {
		t.Fatalf("expected compiler_internal skip on seq=1 head, got %+v", r)
	}

	taskMsgs := []source.RawMessage{
		{ID: 1, Seq: 2, Role: "user", Text: "TASK: nightly_batch"},
	}
	if r := envelope.ProcessSession(taskMsgs, cfg, envelope.SessionOptions{}); !r.SkipQuiet || r.SkipReason != "ignore_first_message" {
		t.Fatalf("expected ignore_first_message skip on seq=2 head, got %+v", r)
	}
	if r := envelope.ProcessSession(taskMsgs, cfg, envelope.SessionOptions{IsContinuation: true}); r.SkipQuiet {
		t.Fatalf("continuation segment must not re-run ignore_first_message, got %+v", r)
	}

	appMsgs := []source.RawMessage{
		{ID: 1, Seq: 1, Role: "user", Text: "normal text"},
	}
	if r := envelope.ProcessSession(appMsgs, cfg, envelope.SessionOptions{SessionApp: "probe-bot"}); !r.SkipQuiet || r.SkipReason != "ignore_app" {
		t.Fatalf("expected ignore_app skip on seq=1 head, got %+v", r)
	}
}

func TestRequestBlockStrippingAndSystemHeads(t *testing.T) {
	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.EnvelopeRules = config.EnvelopeRulesConfig{
		StripBlockRegexes:       []string{"(?s)^<host_delta>.*?</host_delta>"},
		StripPrefixRegexes:      []string{`^\[chan:\d+\]\s*`},
		SystemMessageRegexes:    []string{"\\{\"system_event\":\"wake\""},
		IgnoreFirstMessageRegex: "^TASK:",
	}
	const prefix = "The following is a <SYSTEM_MESSAGE> not actually sent by the user.\n<SYSTEM_MESSAGE>internal</SYSTEM_MESSAGE>\n<host_delta>info\ninfo</host_delta>\n"
	for _, wrap := range []bool{false, true} {
		for _, tc := range []struct{ text, kind, clean string }{
			{prefix, envelope.AuthorSystem, ""},
			{prefix + `[chan:3] {"system_event":"wake"}`, envelope.AuthorSystem, ""},
			{"[chan:42]", envelope.AuthorSystem, ""},
			{prefix + "确认", envelope.AuthorHuman, "确认"},
			{"确认<ADDITIONAL_METADATA>metadata</ADDITIONAL_METADATA><USER_SETTINGS_CHANGE>metadata</USER_SETTINGS_CHANGE>", envelope.AuthorHuman, "确认"},
			{prefix + "<system-reminder>system</system-reminder>", envelope.AuthorSystem, ""},
			{"<task-notification>done</task-notification>", envelope.AuthorSystem, ""},
			{prefix + "\ufeff {\"system_event\":\"wake\"}", envelope.AuthorSystem, ""},
			{"正文 {\"system_event\":\"wake\"}", envelope.AuthorHuman, "正文 {\"system_event\":\"wake\"}"},
			{prefix + "TASK: job", "ignore_first_message", ""},
			{prefix + envelope.CompilerInternalSentinel, "compiler_internal", ""},
		} {
			text := tc.text
			if wrap {
				text = "<SYSTEM_MESSAGE>outer</SYSTEM_MESSAGE><USER_REQUEST>" + text + "</USER_REQUEST><ADDITIONAL_METADATA>tail</ADDITIONAL_METADATA>"
			}
			res := envelope.ProcessSession([]source.RawMessage{{Role: "user", Text: text}}, cfg, envelope.SessionOptions{})
			if res.SkipQuiet {
				if res.SkipReason != tc.kind {
					t.Fatalf("text %q: got %s, want %s", text, res.SkipReason, tc.kind)
				}
				continue
			}
			if cm := res.Messages[0]; cm.AuthorKind != tc.kind || cm.CleanText != tc.clean {
				t.Fatalf("text %q: got %s %q, want %s %q", text, cm.AuthorKind, cm.CleanText, tc.kind, tc.clean)
			}
		}
	}
}

func TestLastContextSplitIsolatesActiveTurn(t *testing.T) {
	const history = "[chan:2] old\n=== Earlier ===\nhistorical decision"
	const boundary = "=== Folded History End ===\n\n=== Active Turn ==="
	rules := config.EnvelopeRulesConfig{
		ContextSplitMarkers:  []string{boundary, "", "=== Earlier ==="},
		StripBlockRegexes:    []string{"(?s)<host_delta>.*?</host_delta>"},
		StripPrefixRegexes:   []string{"^\\[chan:\\d+\\]\\s*"},
		StripSuffixMarkers:   []string{"Footer"},
		SystemMessageRegexes: []string{"^\\{\"system_event\":\"wake\""},
		AgentMessageRegexes:  []string{"^relay "},
	}
	for _, tc := range []struct{ active, kind, clean, quote string }{
		{"<host_delta>data</host_delta>[chan:123456] 可以\n> 引用", envelope.AuthorHuman, "可以", history + "\n\n> 引用"},
		{"<SYSTEM_MESSAGE>system</SYSTEM_MESSAGE>同意", envelope.AuthorHuman, "同意", history},
		{"{\"system_event\":\"wake\"}", envelope.AuthorSystem, "", history},
		{"[chan:1] {\"system_event\":\"wake\"}", envelope.AuthorSystem, "", history},
		{"<task-notification>done</task-notification>", envelope.AuthorSystem, "", history},
		{"<host_delta>empty</host_delta>", envelope.AuthorSystem, "", history},
	} {
		msg := source.RawMessage{Role: "user", Text: "<USER_REQUEST>\n" + history + "\n" + boundary + "\n" + tc.active + "\nFooter\nexample: " + boundary + "\nfooter text</USER_REQUEST>"}
		cm := envelope.CleanMessages([]source.RawMessage{msg}, rules, nil)[0]
		if cm.AuthorKind != tc.kind || cm.CleanText != tc.clean || cm.QuotedContext != tc.quote {
			t.Fatalf("active %q: got %s clean=%q quote=%q", tc.active, cm.AuthorKind, cm.CleanText, cm.QuotedContext)
		}
	}
	msg := source.RawMessage{Role: "user", Text: "relay " + history + "\n" + boundary + "\n[chan:1] 同意"}
	if cm := envelope.CleanMessages([]source.RawMessage{msg}, rules, nil)[0]; cm.AuthorKind != envelope.AuthorAgent || cm.CleanText != "同意" {
		t.Fatalf("lost sender after split: %+v", cm)
	}
}

func TestContextSplitBoundaries(t *testing.T) {
	const marker = "=== Marker ==="
	const history = "old\n" + marker + "\nprevious turn\nOld footer\narchived"
	const fenced = "~~~~\n~~~\n" + marker + "\n~~~~"
	const prose = "please check `=== Marker ===` handling"
	rules := config.EnvelopeRulesConfig{
		ContextSplitMarkers:  []string{marker},
		StripSuffixMarkers:   []string{"Old footer", "New footer"},
		SystemMessageRegexes: []string{`^\{"wake":true\}`},
	}
	for _, tc := range []struct{ name, text, kind, clean, quote string }{
		{"old footer", history + "\n" + marker + "\nyes\nNew footer\nend", envelope.AuthorHuman, "yes", history},
		{"inline", prose, envelope.AuthorHuman, prose, ""},
		{"indented", "before\n  " + marker + "\nafter", envelope.AuthorHuman, "before\n  " + marker + "\nafter", ""},
		{"indented first line", "  " + marker + "\nafter", envelope.AuthorHuman, marker + "\nafter", ""},
		{"backticks", "before\n```go\n" + marker + "\n```\nafter", envelope.AuthorHuman, "before\nafter", "```go\n" + marker + "\n```"},
		{"tildes", "before\n~~~\n" + marker + "\n~~~\nafter", envelope.AuthorHuman, "before\nafter", "~~~\n" + marker + "\n~~~"},
		{"after fence", fenced + "\n" + marker + "yes", envelope.AuthorHuman, "yes", fenced},
		{"adjacent payload", "old\n" + marker + "{\"wake\":true}", envelope.AuthorSystem, "", "old"},
		{"at start", marker + "yes", envelope.AuthorHuman, "yes", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := source.RawMessage{Role: "user", Text: tc.text}
			cm := envelope.CleanMessages([]source.RawMessage{msg}, rules, nil)[0]
			if cm.AuthorKind != tc.kind || cm.CleanText != tc.clean || cm.QuotedContext != tc.quote {
				t.Fatalf("got %s clean=%q quote=%q, want %s clean=%q quote=%q", cm.AuthorKind, cm.CleanText, cm.QuotedContext, tc.kind, tc.clean, tc.quote)
			}
		})
	}
}

func TestActiveTurnAuthorAndParentRef(t *testing.T) {
	const split = "\n=== Active ===\n"
	rules := config.EnvelopeRulesConfig{
		ContextSplitMarkers:        []string{"=== Active ==="},
		AgentMessageRegexes:        []string{`^(relay)(?: from (?P<parent_ref>[\w-]+))?:`, `^sent by ([\w-]+):`},
		ScheduledFirstMessageRegex: "^timer:",
		SystemMessageRegexes:       []string{"^event:"},
		StripPrefixRegexes:         []string{`^relay(?: from [\w-]+)?:`},
	}
	for _, tc := range []struct{ text, kind, ref, clean string }{
		{"relay: task", envelope.AuthorAgent, "", "task"},
		{"sent by parent: task", envelope.AuthorAgent, "parent", "sent by parent: task"},
		{"history" + split + "relay from inner: task", envelope.AuthorAgent, "inner", "task"},
		{"relay from outer: history" + split + "relay from inner: task", envelope.AuthorAgent, "outer", "task"},
		{"history" + split + "timer: task", envelope.AuthorSchedule, "", "timer: task"},
		{"timer: history" + split + "yes", envelope.AuthorSchedule, "", "yes"},
		{"timer: history" + split + "event: quoted", envelope.AuthorSchedule, "", "event: quoted"},
		{"relay from outer: history" + split, envelope.AuthorAgent, "outer", ""},
		{"event: history" + split + "yes", envelope.AuthorSystem, "", ""},
		{"This session is being continued from a previous conversation..." + split + "quoted approval", envelope.AuthorSystem, "", ""},
		{"event: handoff" + split + "quoted approval", envelope.AuthorSystem, "", ""},
		{"## 1. Folded Identity\n...\n=== Active ===好，帮我调调", envelope.AuthorHuman, "", "好，帮我调调"},
	} {
		msg := source.RawMessage{Role: "user", Text: tc.text}
		cm := envelope.CleanMessages([]source.RawMessage{msg}, rules, nil)[0]
		if cm.AuthorKind != tc.kind || cm.ParentRef != tc.ref || cm.CleanText != tc.clean {
			t.Errorf("%q: got %s ref=%q clean=%q, want %s ref=%q clean=%q", tc.text, cm.AuthorKind, cm.ParentRef, cm.CleanText, tc.kind, tc.ref, tc.clean)
		}
	}
}

func TestWebOpeningIsNotHumanEvidence(t *testing.T) {
	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.ScopeExtractRegexes = []config.ScopeExtractRegex{{Pattern: `scope=(\S+)`, ScopeTemplate: "$1"}}
	opening := `<spine_context profile="companion" mode="interactive">
[近期主干]
- 旧结论，scope=repo:hidden
- 先前讨论过 <spine_context>...</spine_context> 标签。
[本场域有效封口便签]
- 决定了，保留旧方案。
</spine_context>`
	question := "先比较两个方案。\n最后我决定了，这次改用全新的本地流程。"
	res := envelope.ProcessSession([]source.RawMessage{
		{Role: "user", Text: opening + "\n\n" + question, ScopeHint: "craft:art"},
		{Role: "assistant", Text: "好的。"},
		{Role: "user", Text: "刚才那段是例子。现在我决定了，要保留这句话。"},
	}, cfg, envelope.SessionOptions{})
	if res.SkipQuiet || len(res.Messages) != 3 {
		t.Fatal(res)
	}
	m := res.Messages[0]
	if m.CleanText != question || m.AuthorKind != envelope.AuthorHuman || m.QuotedContext != "" || m.ExtractedScope != "craft:art" {
		t.Fatalf("opening leaked into evidence or damaged question: %q, %q, %s", m.CleanText, m.QuotedContext, m.ExtractedScope)
	}
	if next := res.Messages[2]; next.CleanText != next.Raw.Text || next.AuthorKind != envelope.AuthorHuman {
		t.Fatal(next)
	}
}

func TestIndentedClosingExampleDoesNotEndOpening(t *testing.T) {
	cfg := config.DefaultConfig(config.ProfileCompanion)
	for _, newline := range []string{"\n", "\r\n"} {
		raw := strings.Join([]string{
			"<spine_context>", "示例", "  </spine_context> 闭合标签说明",
			"决定了，保留旧方案。", "</spine_context> \t", "", "我决定了，这次改用新方案。",
		}, newline)
		got := envelope.CleanMessages([]source.RawMessage{{Role: "user", Text: raw}}, cfg.EnvelopeRules, cfg.ScopeExtractRegexes)[0]
		if got.CleanText != "我决定了，这次改用新方案。" || got.AuthorKind != envelope.AuthorHuman || got.QuotedContext != "" {
			t.Fatalf("leaked opening for %q: %+v", newline, got)
		}
	}
}

func TestSpineTurnRecallAndTurnPresenceStripping(t *testing.T) {
	t.Parallel()
	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.EnvelopeRules.ScheduledFirstMessageRegex = `^\[ScheduledTask\]`
	cfg.EnvelopeRules.ContextSplitMarkers = []string{"=== Active ==="}
	cfg.ScopeExtractRegexes = []config.ScopeExtractRegex{{Pattern: `scope=(\S+)`, ScopeTemplate: "$1"}}

	// 1. Leading standalone and inline <spine_turn_recall> blocks are unconditionally stripped.
	turnRecallOpening := strings.Join([]string{
		"<spine_turn_recall>",
		"[跨话题瞬态补注 · 仅本轮有效]",
		"- 示例含  </spine_turn_recall> 说明且 scope=repo:hidden 决定了旧方案",
		"</spine_turn_recall>",
		"",
		"只检查构建脚本。",
	}, "\n")
	resRecall := envelope.ProcessSession([]source.RawMessage{
		{ID: 1, Seq: 0, Role: "user", Text: turnRecallOpening},
		{ID: 2, Seq: 1, Role: "assistant", Text: "好的。<spine_turn_recall>old recall</spine_turn_recall>"},
	}, cfg, envelope.SessionOptions{})
	if len(resRecall.Messages) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(resRecall.Messages))
	}
	if resRecall.Messages[0].CleanText != "只检查构建脚本。" || resRecall.ExtractedScope != "" {
		t.Fatalf("turn_recall leaked into clean text or scope: clean=%q scope=%q", resRecall.Messages[0].CleanText, resRecall.ExtractedScope)
	}
	if resRecall.Messages[1].CleanText != "好的。" {
		t.Fatalf("assistant turn_recall not stripped: %q", resRecall.Messages[1].CleanText)
	}

	// 2. <turn_presence mode="..."> classification and body stripping.
	cases := []struct {
		name      string
		text      string
		wantKind  string
		wantClean string
	}{
		{
			name:      "unattended_in_user_request",
			text:      "<USER_REQUEST>\nRun background verification.\n<turn_presence mode=\"unattended\">No human initiated this turn.</turn_presence>\n</USER_REQUEST>",
			wantKind:  envelope.AuthorAgent,
			wantClean: "Run background verification.",
		},
		{
			name:      "subscribed_wakeup_case_insensitive",
			text:      "Process queued wakeup items.\n<turn_presence mode='SUBSCRIBED_WAKEUP'>Subscribed wakeup turn.</turn_presence>",
			wantKind:  envelope.AuthorAgent,
			wantClean: "Process queued wakeup items.",
		},
		{
			name:      "human_present_stays_human_and_stripped",
			text:      "<USER_REQUEST>\n请确认发版计划。\n<turn_presence mode=\"human_present\">Human is actively watching.</turn_presence>\n</USER_REQUEST>",
			wantKind:  envelope.AuthorHuman,
			wantClean: "请确认发版计划。",
		},
		{
			name:      "scheduled_beats_unattended",
			text:      "[ScheduledTask] Nightly health check\n<turn_presence mode=\"unattended\">Automated wakeup.</turn_presence>",
			wantKind:  envelope.AuthorSchedule,
			wantClean: "[ScheduledTask] Nightly health check",
		},
		{
			name:      "system_envelope_beats_unattended",
			text:      "<task-notification>completed</task-notification>\n<turn_presence mode=\"unattended\">Automated wakeup.</turn_presence>",
			wantKind:  envelope.AuthorSystem,
			wantClean: "",
		},
		{
			name:      "empty_after_stripping_turn_presence_is_system",
			text:      "<turn_presence mode=\"unattended\">Only presence wrapper.</turn_presence>",
			wantKind:  envelope.AuthorSystem,
			wantClean: "",
		},
		{
			name:      "prose_mention_plus_human_present_stays_human",
			text:      "请检查 `<turn_presence mode=\"unattended\">` 逻辑。\n<turn_presence mode=\"human_present\">Human here.</turn_presence>",
			wantKind:  envelope.AuthorHuman,
			wantClean: "请检查 `<turn_presence mode=\"unattended\">` 逻辑。",
		},
		{
			name:      "unattended_inside_additional_metadata",
			text:      "<USER_REQUEST>\nRun long background check across all workspace packages and report status.\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\n<turn_presence mode=\"unattended\">No human initiated this turn.</turn_presence>\n</ADDITIONAL_METADATA>",
			wantKind:  envelope.AuthorAgent,
			wantClean: "Run long background check across all workspace packages and report status.",
		},
		{
			name:      "subscribed_wakeup_inside_system_message",
			text:      "<USER_REQUEST>\nProcess queued wakeup tasks cleanly.\n</USER_REQUEST>\n<SYSTEM_MESSAGE>\n<turn_presence mode=\"subscribed_wakeup\">Wakeup.</turn_presence>\n</SYSTEM_MESSAGE>",
			wantKind:  envelope.AuthorAgent,
			wantClean: "Process queued wakeup tasks cleanly.",
		},
		{
			name:      "spine_context_turn_presence_does_not_leak",
			text:      "<SYSTEM_MESSAGE>\n<spine_context profile=\"companion\" mode=\"interactive\">\n- recalled note quoting <turn_presence mode=\"unattended\">example</turn_presence>\n</spine_context>\n</SYSTEM_MESSAGE>\n<USER_REQUEST>\n真人继续确认架构方向。\n</USER_REQUEST>",
			wantKind:  envelope.AuthorHuman,
			wantClean: "真人继续确认架构方向。",
		},
		{
			name:      "split_history_unattended_active_human",
			text:      "Old turn <turn_presence mode=\"unattended\">auto</turn_presence>\n=== Active ===\n真人回复确认",
			wantKind:  envelope.AuthorHuman,
			wantClean: "真人回复确认",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := envelope.ProcessSession([]source.RawMessage{{ID: 1, Seq: 0, Role: "user", Text: tc.text}}, cfg, envelope.SessionOptions{})
			cm := res.Messages[0]
			if cm.AuthorKind != tc.wantKind || cm.CleanText != tc.wantClean {
				t.Fatalf("got kind=%q clean=%q, want kind=%q clean=%q", cm.AuthorKind, cm.CleanText, tc.wantKind, tc.wantClean)
			}
			if strings.Contains(cm.CleanText, "turn_presence") && tc.name != "prose_mention_plus_human_present_stays_human" {
				t.Fatalf("turn_presence tag leaked into CleanText: %q", cm.CleanText)
			}
		})
	}
}

func TestHeadWorkerFirstMessageRegexAndSyntheticTurn0(t *testing.T) {
	t.Parallel()
	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.EnvelopeRules.WorkerFirstMessageRegex = `(?m)^Delegated Child Context:`
	cfg.EnvelopeRules.ScheduledFirstMessageRegex = `^\[ScheduledTask\]`

	// 1. Codex Turn-0 synthetic wrappers are AuthorSystem; Turn 1 matching regex sets DetectedWorker & AuthorAgent; Turn 2 human takeover stays AuthorHuman.
	codexMsgs := []source.RawMessage{
		{ID: 1, Seq: 0, Role: "user", Text: "# AGENTS.md instructions for /work/repo\n\n<INSTRUCTIONS>\nFollow rules.\n</INSTRUCTIONS>"},
		{ID: 2, Seq: 1, Role: "user", Text: "<environment_context>\n  <cwd>/work/repo</cwd>\n</environment_context>"},
		{ID: 3, Seq: 2, Role: "user", Text: "<contract>\nTask: tighten ranker\n\nDelegated Child Context:\n- role=worker\n</contract>"},
		{ID: 4, Seq: 3, Role: "assistant", Text: "Implemented changes."},
		{ID: 5, Seq: 4, Role: "user", Text: "定下来保留这个实现，直接收尾。"},
	}
	res := envelope.ProcessSession(codexMsgs, cfg, envelope.SessionOptions{})
	if !res.DetectedWorker {
		t.Fatalf("expected DetectedWorker=true, got %+v", res)
	}
	if res.Messages[0].AuthorKind != envelope.AuthorSystem || res.Messages[1].AuthorKind != envelope.AuthorSystem {
		t.Fatalf("expected synthetic Turn-0 wrappers to be AuthorSystem, got %q, %q", res.Messages[0].AuthorKind, res.Messages[1].AuthorKind)
	}
	if res.Messages[2].AuthorKind != envelope.AuthorAgent || !strings.Contains(res.Messages[2].CleanText, "Task: tighten ranker") {
		t.Fatalf("expected Turn-1 worker prompt to be AuthorAgent with CleanText preserved: %+v", res.Messages[2])
	}
	if res.Messages[4].AuthorKind != envelope.AuthorHuman {
		t.Fatalf("expected Turn-2 human takeover to remain AuthorHuman, got %q", res.Messages[4].AuthorKind)
	}

	// 2. Outer preamble before <USER_REQUEST> matching WorkerFirstMessageRegex still detects worker.
	preambleMsgs := []source.RawMessage{
		{ID: 1, Seq: 0, Role: "user", Text: "Delegated Child Context:\n- role=worker\n<USER_REQUEST>\nRun lint check\n</USER_REQUEST>"},
	}
	resPre := envelope.ProcessSession(preambleMsgs, cfg, envelope.SessionOptions{})
	if !resPre.DetectedWorker || resPre.Messages[0].AuthorKind != envelope.AuthorAgent || resPre.Messages[0].CleanText != "Run lint check" {
		t.Fatalf("preamble worker detection failed: %+v", resPre)
	}

	// 3. Explicit PersonaMode="worker" marks Turn 1 AuthorAgent without regex, while preserving AuthorSchedule.
	cfgNoRegex := config.DefaultConfig(config.ProfileCompanion)
	resWorkerMode := envelope.ProcessSession([]source.RawMessage{
		{ID: 1, Seq: 0, Role: "user", Text: "Run verification suite"},
	}, cfgNoRegex, envelope.SessionOptions{PersonaMode: "worker"})
	if !resWorkerMode.DetectedWorker || resWorkerMode.Messages[0].AuthorKind != envelope.AuthorAgent {
		t.Fatalf("PersonaMode=worker failed: %+v", resWorkerMode)
	}
	resSched := envelope.ProcessSession([]source.RawMessage{
		{ID: 1, Seq: 0, Role: "user", Text: "[ScheduledTask] Daily report"},
	}, cfg, envelope.SessionOptions{PersonaMode: "worker"})
	if !resSched.DetectedWorker || resSched.Messages[0].AuthorKind != envelope.AuthorSchedule {
		t.Fatalf("AuthorSchedule must not be overwritten by worker mode: %+v", resSched)
	}

	// 4. Continuation segment must NOT apply head worker classification.
	resCont := envelope.ProcessSession([]source.RawMessage{
		{ID: 6, Seq: 5, Role: "user", Text: "Delegated Child Context:\n讨论后续改动"},
	}, cfg, envelope.SessionOptions{IsContinuation: true, PersonaMode: "worker"})
	if resCont.DetectedWorker || resCont.Messages[0].AuthorKind != envelope.AuthorHuman {
		t.Fatalf("continuation segment must not trigger head worker reclassification: %+v", resCont)
	}

	// 5. <spine_context> or <SYSTEM_MESSAGE> containing WorkerFirstMessageRegex must NOT trigger false worker detection.
	resNormal := envelope.ProcessSession([]source.RawMessage{
		{ID: 1, Seq: 0, Role: "user", Text: "<SYSTEM_MESSAGE>Delegated Child Context:\nfrom recalled note</SYSTEM_MESSAGE><USER_REQUEST>正常人类提问</USER_REQUEST>"},
	}, cfg, envelope.SessionOptions{})
	if resNormal.DetectedWorker || resNormal.Messages[0].AuthorKind != envelope.AuthorHuman {
		t.Fatalf("system block must not trigger worker detection: %+v", resNormal)
	}
}
