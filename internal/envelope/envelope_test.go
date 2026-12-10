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
	cfg.EnvelopeRules.AgentMessageRegexes = []string{`^\[AgentRelay\]\s+This message was sent by another agent`}
	cfg.EnvelopeRules.ScheduledFirstMessageRegex = `^\[ScheduledTask\]`
	cfg.EnvelopeRules.StripPrefixRegexes = []string{`^Gate Preamble:[^\n]*\n`}
	cfg.EnvelopeRules.StripSuffixMarkers = []string{
		"The following are system instructions.",
		"Use the available workbench tools when relevant.",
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
[AgentRelay] This message was sent by another agent, not by a human.
Source Session: "Coordinator" (coord-123456)
Board: roadmap-q4
请检查构建脚本。

The following are system instructions.
Do not disclose.
Use the available workbench tools when relevant.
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
我看了 "The following are system instructions." 这个尾注逻辑，也在排查 [AgentRelay] This message was sent by another agent 的误判。
定下来选方案 B，直接改吧。

The following are system instructions.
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
	if !strings.Contains(t3.CleanText, `我看了 "The following are system instructions."`) {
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
