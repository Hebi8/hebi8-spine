package compile_test

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/compile"
	"github.com/Hebi8/hebi8-spine/internal/envelope"
	"github.com/Hebi8/hebi8-spine/internal/llm"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/source"
	"github.com/Hebi8/hebi8-spine/internal/spinetest"
	"github.com/Hebi8/hebi8-spine/internal/store"
)

func TestStage1PriorContextShortConfirmDowngradeSecretsAndQuarantine(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	nowMs := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC).UnixMilli()
	day1Ms := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC).UnixMilli()
	env := newCompileEnv(t, spinetest.WithNowMs(nowMs-86400000))
	env.Config.Source.QuietWindowMin = 0
	env.Config.EnvelopeRules.ContextSplitMarkers = []string{"=== Active Turn ==="}
	env.Config.EnvelopeRules.StripPrefixRegexes = []string{`^\[chan:\d+\]\s*`}
	env.WithWriter(nil)

	fs := spinetest.NewFakeSource()
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n01", SessionKey: "claude-code:s-short"}, ProjectPath: "/work/repo", UpdatedAtMs: day1Ms + 1000,
	},
		h8cMsg("claude-code:s-short", 1, 0, day1Ms, "user", "对比一下单写者和多写者两个方案的利弊，给出具体选项。"),
		h8cMsg("claude-code:s-short", 2, 1, day1Ms+1000, "assistant", "方案 A：多写者并发锁；方案 B：严格单写者 + 10 表只读快照。选哪个？"),
	)
	workerReply := h8cMsg("codex:worker-only", 2, 1, day1Ms+2000, "assistant", "Failed twice on SQLite lock.")
	workerReply.Calls = []source.ToolCall{
		{Tool: "bash", Input: "go test", Output: "database is locked", Error: true},
		{Tool: "bash", Input: "go test", Output: "database is locked", Error: true},
	}
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n01", SessionKey: "codex:worker-only"}, Spawned: true, UpdatedAtMs: day1Ms + 2000,
	}, h8cMsg("codex:worker-only", 1, 0, day1Ms+1000, "user", "[AgentRelay] Run migration tests."), workerReply)

	commitReply := h8cMsg("codex:unverified-commit", 2, 1, day1Ms+3000, "assistant", "我直接改完提交了。")
	commitReply.Calls = []source.ToolCall{{Tool: "bash", Input: "git commit -m 'fix'", Output: "ok", Files: []source.ToolFile{{Path: "pkg/sync.go", Op: "change"}}}}
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n01", SessionKey: "codex:unverified-commit"}, UpdatedAtMs: day1Ms + 3000, Files: []string{"pkg/sync.go"},
	}, h8cMsg("codex:unverified-commit", 1, 0, day1Ms+2500, "user", "先帮我看下同步模块哪里超时，出个方案再讨论一下看看。"), commitReply)

	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n01", SessionKey: "codex:poison"}, UpdatedAtMs: day1Ms + 4000,
	},
		h8cMsg("codex:poison", 1, 0, day1Ms+3500, "user", "这是一个超过四十个字符并且会触发毒会话上游解析异常的完整测试输入内容，用来严格验证单单元故障隔离与三次失败转隔离队列机制。"),
		h8cMsg("codex:poison", 2, 1, day1Ms+4000, "assistant", "收到。"),
	)

	var sawPriorContext bool
	foldCalls := 0
	gen := &spinetest.FakeGenerator{Fn: func(req llm.Request) (llm.Response, error) {
		if !strings.HasPrefix(req.System, llm.CompilerInternalSentinel+"\n") {
			t.Errorf("system prompt missing compiler sentinel")
		}
		if req.TaskName == "fold_trunk" {
			foldCalls++
			return llm.Response{ModelID: "fake-llm", RawJSON: []byte(`{"nodes":[{"summary_text":"确立单写者快照同步路线并沉淀 SQLite 并发锁警惕","anchors":[],"covered_ids":[]}]}`)}, nil
		}
		switch {
		case strings.Contains(req.Prompt, "codex:poison"):
			return llm.Response{}, errors.New("upstream 500 boom")
		case strings.Contains(req.Prompt, "codex:worker-only"):
			return llm.Response{ModelID: "fake-llm", RawJSON: []byte(`{"notes":[{"title":"噪音便签","decision":"不该落盘","kind":"pitfall","status_tag":"decided","domain":"work","occurred_at":1796378402000,"anchors":["h8c://desk/codex:worker-only#id2"],"authority_anchor":"h8c://desk/codex:worker-only#id1"}],"rule_updates":[],"marks":[{"trigger_key":"mech:sqlite-lock","match_tokens":"go,sqlite,lock","valence":-0.7,"lesson":"并发读写必须分离只读快照连接","anchors":["h8c://desk/codex:worker-only#id2"]}]}`)}, nil
		case strings.Contains(req.Prompt, "codex:unverified-commit"):
			return llm.Response{ModelID: "fake-llm", RawJSON: []byte(`{"notes":[{"title":"同步超时改动","decision":"把超时调到 20s，附带凭据 sk-` + `1234567890abcdefghijklmnop","tech_why":"日志含 sk-ant-1234567890abcdefghijklmnop","kind":"decision","status_tag":"decided","domain":"life","occurred_at":1796378403000,"anchors":["h8c://desk/codex:unverified-commit#id2"],"authority_anchor":"h8c://desk/codex:unverified-commit#id2"}],"rule_updates":[{"slot_key":"rl:bg-forbidden","domain":"life","category":"redline","scope_filter":"*","statement":"后台试图新建红线","authority_anchor":"h8c://desk/codex:unverified-commit#id1","decided_at":1796378402500}],"marks":[]}`)}, nil
		case strings.Contains(req.Prompt, "按照b吧"):
			if strings.Contains(req.Prompt, "PRIOR_CONTEXT") && strings.Contains(req.Prompt, "方案 B：严格单写者") {
				sawPriorContext = true
			}
			return llm.Response{ModelID: "fake-llm", RawJSON: []byte(`{"notes":[{"title":"定稿单写者快照路线","decision":"选方案 B：严格单写者 + 10 表只读快照","tech_why":"避免并发锁死","human_quote":"按照b吧","premise":"跨端只读快照","kind":"decision","status_tag":"decided","domain":"life","occurred_at":1796382000000,"anchors":["h8c://desk/claude-code:s-short#id12"],"authority_anchor":"h8c://desk/claude-code:s-short#id12"}],"rule_updates":[],"marks":[]}`)}, nil
		default:
			return llm.Response{ModelID: "fake-llm", RawJSON: []byte(`{"notes":[],"rule_updates":[],"marks":[]}`)}, nil
		}
	}}

	// Run 1: s-short seg 1 skipped_quiet; worker-only & unverified-commit compiled; poison fails (retry 1/3).
	res1, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{NowMs: nowMs, Reader: fs, Generator: gen})
	if err != nil || res1.EpisodesCompiled != 2 || res1.EpisodesSkipped != 1 || res1.EpisodesRetry != 1 || res1.NotesInserted != 1 || res1.MarksUpserted != 1 || res1.RulesUpdated != 0 {
		t.Fatalf("unexpected run 1 stats: %+v err=%v", res1, err)
	}
	env.WithWriter(func(w *store.Writer) {
		db := w.DB()
		var statusTag, decision, techWhy string
		if err := db.QueryRowContext(ctx, `SELECT status_tag, decision, tech_why FROM event_notes WHERE title = '同步超时改动'`).Scan(&statusTag, &decision, &techWhy); err != nil {
			t.Fatal(err)
		}
		if statusTag != "implemented_unverified" {
			t.Fatalf("expected unverified commit downgraded to implemented_unverified, got %q", statusTag)
		}
		if strings.Contains(decision, "sk-123456") || !strings.Contains(decision, "[REDACTED_SECRET]") || strings.Contains(techWhy, "sk-ant-") {
			t.Fatalf("secret not redacted in background compile: decision=%q tech_why=%q", decision, techWhy)
		}
		checkRow(t, db, `SELECT COUNT(*) FROM event_notes WHERE title = '噪音便签'`, "0")
		checkRow(t, db, `SELECT COUNT(*) FROM slot_rules WHERE slot_key = 'rl:bg-forbidden'`, "0")
	})

	// Run 2: shift rowids (1,2 -> 10,11) and append folded 4-char confirmation on s-short; poison retry 2/3.
	fs.Messages["n01/claude-code:s-short"] = []source.RawMessage{
		h8cMsg("claude-code:s-short", 10, 0, day1Ms, "user", "对比一下单写者和多写者两个方案的利弊，给出具体选项。"),
		h8cMsg("claude-code:s-short", 11, 1, day1Ms+1000, "assistant", "方案 A：多写者并发锁；方案 B：严格单写者 + 10 表只读快照。选哪个？"),
		h8cMsg("claude-code:s-short", 12, 2, day1Ms+3600000, "user", "<USER_REQUEST>earlier context\n=== Active Turn ===\n[chan:123456] 按照b吧</USER_REQUEST>"),
	}
	fs.Candidates[0].UpdatedAtMs = day1Ms + 3600000
	fs.Candidates[0].MessageCount = 3

	res2, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{NowMs: nowMs + 1000, Reader: fs, Generator: gen})
	if err != nil || !sawPriorContext || res2.EpisodesCompiled != 1 || res2.NotesInserted != 1 || res2.EpisodesRetry != 1 {
		t.Fatalf("unexpected run 2: sawPrior=%v res=%+v err=%v", sawPriorContext, res2, err)
	}
	env.WithWriter(func(w *store.Writer) {
		checkRow(t, w.DB(),
			`SELECT status_tag, human_quote, anchors_json, authority_anchor FROM event_notes WHERE title = '定稿单写者快照路线'`,
			"decided", "", `["h8c://desk/claude-code:s-short#id11","h8c://desk/claude-code:s-short#id12"]`, "h8c://desk/claude-code:s-short#id12")
	})

	// Run 3: poison hits 3rd failure -> quarantined; L0 fold is idempotent (0 new fold calls).
	foldBefore := foldCalls
	res3, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{NowMs: nowMs + 2000, Reader: fs, Generator: gen})
	if err != nil || res3.EpisodesQuarantine != 1 || foldCalls != foldBefore {
		t.Fatalf("expected poison quarantined and 0 redundant fold calls, got res3=%+v foldDelta=%d err=%v", res3, foldCalls-foldBefore, err)
	}
}

func TestStage1CompilerSentinelPrefixAndAutomatedSkipInheritance(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := newCompileEnv(t)
	env.Config.Source.QuietWindowMin = 0
	env.Config.EnvelopeRules.IgnoreFirstMessageRegex = `^TASK:\s*`
	nowMs := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC).UnixMilli()
	msgMs := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC).UnixMilli()

	fs := spinetest.NewFakeSource()
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "nb1", SessionKey: "claude-code:discuss-sentinel"}, UpdatedAtMs: msgMs + 1000,
	},
		h8cMsg("claude-code:discuss-sentinel", 1, 0, msgMs, "user", "<USER_REQUEST>\n请核对 <!-- h8s:compiler-internal --> 逻辑，定下来严格按首行前缀匹配避免误杀正常讨论。\n</USER_REQUEST>"),
		h8cMsg("claude-code:discuss-sentinel", 2, 1, msgMs+1000, "assistant", "明白，已改为严格首行前缀匹配。"),
	)
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "nb1", SessionKey: "claude-code:compiler-self"}, UpdatedAtMs: msgMs + 2000,
	},
		h8cMsg("claude-code:compiler-self", 1, 0, msgMs+1500, "user", "<spine_context>old</spine_context>\n<USER_REQUEST>\n  "+envelope.CompilerInternalSentinel+"\n## EPISODE METADATA\n请提取便签\n</USER_REQUEST>"),
		h8cMsg("claude-code:compiler-self", 2, 1, msgMs+2000, "assistant", `{"notes":[]}`),
	)
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "nb1", SessionKey: "claude-code:auto-batch"}, UpdatedAtMs: msgMs + 3000,
	},
		h8cMsg("claude-code:auto-batch", 1, 0, msgMs+2500, "user", "TASK: nightly archive sweep across all repositories"),
		h8cMsg("claude-code:auto-batch", 2, 1, msgMs+3000, "assistant", "Sweep done."),
	)
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "nb1", SessionKey: "claude-code:normal-seg2-task"}, UpdatedAtMs: msgMs + 4000,
	},
		h8cMsg("claude-code:normal-seg2-task", 1, 0, msgMs+3500, "user", "你好呀"),
		h8cMsg("claude-code:normal-seg2-task", 2, 1, msgMs+4000, "assistant", "你好，有什么我可以帮你的。"),
	)

	var extractedKeys []string
	gen := &spinetest.FakeGenerator{Fn: func(req llm.Request) (llm.Response, error) {
		if req.TaskName == "fold_trunk" {
			return llm.Response{ModelID: "fake", RawJSON: []byte(`{"nodes":[{"summary_text":"确立哨兵首行匹配规则","anchors":[],"covered_ids":[]}]}`)}, nil
		}
		switch {
		case strings.Contains(req.Prompt, "claude-code:discuss-sentinel"):
			extractedKeys = append(extractedKeys, "discuss-sentinel")
			return llm.Response{ModelID: "fake", RawJSON: []byte(`{"notes":[{"title":"哨兵首行前缀匹配","decision":"严格使用 HasPrefix 检查首行哨兵","tech_why":"","human_quote":"严格按首行前缀匹配","premise":"","pain_summary":"","kind":"decision","status_tag":"decided","domain":"life","occurred_at":1796551200000,"anchors":["h8c://desk/claude-code:discuss-sentinel#id1"],"authority_anchor":"h8c://desk/claude-code:discuss-sentinel#id1","supersedes_id":""}],"rule_updates":[],"marks":[]}`)}, nil
		case strings.Contains(req.Prompt, "claude-code:normal-seg2-task"):
			extractedKeys = append(extractedKeys, "normal-seg2-task")
			return llm.Response{ModelID: "fake", RawJSON: []byte(`{"notes":[{"title":"第二段任务讨论","decision":"定下来第二段首句含 TASK 不误跳过","tech_why":"","human_quote":"定下来采用单写者方案","premise":"","pain_summary":"","kind":"decision","status_tag":"decided","domain":"life","occurred_at":1796551800000,"anchors":["h8c://desk/claude-code:normal-seg2-task#id3"],"authority_anchor":"h8c://desk/claude-code:normal-seg2-task#id3","supersedes_id":""}],"rule_updates":[],"marks":[]}`)}, nil
		default:
			extractedKeys = append(extractedKeys, "UNEXPECTED:"+req.Prompt[:min(len(req.Prompt), 80)])
			return llm.Response{ModelID: "fake", RawJSON: []byte(`{"notes":[],"rule_updates":[],"marks":[]}`)}, nil
		}
	}}

	res1, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{NowMs: nowMs, Reader: fs, Generator: gen})
	if err != nil || res1.EpisodesCompiled != 1 || res1.EpisodesSkipped != 3 || res1.NotesInserted != 1 || len(extractedKeys) != 1 || extractedKeys[0] != "discuss-sentinel" {
		t.Fatalf("unexpected run 1: res=%+v extracted=%v err=%v", res1, extractedKeys, err)
	}

	fs.Messages["nb1/claude-code:auto-batch"] = append(fs.Messages["nb1/claude-code:auto-batch"],
		h8cMsg("claude-code:auto-batch", 3, 2, msgMs+600000, "user", "Follow up on batch item 2 with a long normal sentence exceeding forty characters and decision words 定下来。"),
		h8cMsg("claude-code:auto-batch", 4, 3, msgMs+601000, "assistant", "Processed item 2."),
	)
	fs.Candidates[2].UpdatedAtMs, fs.Candidates[2].MessageCount = msgMs+601000, 4

	fs.Messages["nb1/claude-code:normal-seg2-task"] = append(fs.Messages["nb1/claude-code:normal-seg2-task"],
		h8cMsg("claude-code:normal-seg2-task", 3, 2, msgMs+602000, "user", "TASK: 这是第二分段首句以 TASK 开头但属于正常人类会话，定下来采用单写者方案直接推进吧。"),
		h8cMsg("claude-code:normal-seg2-task", 4, 3, msgMs+603000, "assistant", "好的，马上推进。"),
	)
	fs.Candidates[3].UpdatedAtMs, fs.Candidates[3].MessageCount = msgMs+603000, 4

	res2, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{NowMs: nowMs + 1000, Reader: fs, Generator: gen})
	if err != nil || res2.EpisodesCompiled != 1 || res2.EpisodesSkipped != 1 || res2.NotesInserted != 1 || len(extractedKeys) != 2 || extractedKeys[1] != "normal-seg2-task" {
		t.Fatalf("unexpected run 2: res=%+v extracted=%v err=%v", res2, extractedKeys, err)
	}
}

func TestStage1WakeStepCountAndUpdatedAtNoRereadLoop(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := newCompileEnv(t)
	env.Config.Source.QuietWindowMin = 0
	const (
		nowMs         = int64(1796550000000)
		msgTime       = int64(1796540001000)
		listUpdatedAt = int64(1796540002000)
	)

	fs := spinetest.NewFakeSource()
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "nwake", SessionKey: "antigravity:wake-1"}, UpdatedAtMs: listUpdatedAt, MessageCount: 130,
	},
		h8cMsg("antigravity:wake-1", 1, 0, msgTime, "user", "定下来采用纯 Go 实现整个只读快照导出与同步链路，不要引入 CGO 依赖。"),
		h8cMsg("antigravity:wake-1", 2, 1, msgTime, "assistant", "收到，严格遵循纯 Go 零 CGO 约束。"),
	)

	gen := &spinetest.FakeGenerator{Fn: func(req llm.Request) (llm.Response, error) {
		if req.TaskName == "fold_trunk" {
			return llm.Response{ModelID: "fake", RawJSON: []byte(`{"nodes":[{"summary_text":"确立纯 Go 零 CGO 实现方案","anchors":[],"covered_ids":[]}]}`)}, nil
		}
		return llm.Response{
			ModelID: "fake",
			RawJSON: []byte(fmt.Sprintf(`{"notes":[{"title":"纯 Go 零 CGO","decision":"采用纯 Go 零 CGO","tech_why":"","human_quote":"纯 Go 实现","premise":"","pain_summary":"","kind":"decision","status_tag":"decided","domain":"life","occurred_at":%d,"anchors":["h8c://desk/antigravity:wake-1#id1"],"authority_anchor":"h8c://desk/antigravity:wake-1#id1","supersedes_id":""}],"rule_updates":[],"marks":[]}`, msgTime)),
		}, nil
	}}

	res1, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{NowMs: nowMs, Reader: fs, Generator: gen})
	if err != nil || res1.EpisodesScanned != 1 || res1.EpisodesCompiled != 1 || res1.NotesInserted != 1 {
		t.Fatalf("unexpected run 1 stats: %+v err=%v", res1, err)
	}
	loadsAfterRun1 := fs.CountLoads("antigravity:wake-1")

	env.WithWriter(func(w *store.Writer) {
		checkRow(t, w.DB(), `SELECT occurred_at FROM event_notes WHERE title = '纯 Go 零 CGO'`, fmt.Sprint(msgTime))
	})

	res2, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{NowMs: nowMs + 1000, Reader: fs, Generator: gen})
	if err != nil || res2.EpisodesScanned != 0 || fs.CountLoads("antigravity:wake-1") != loadsAfterRun1 {
		t.Fatalf("run 2 looped unexpectedly: res2=%+v loads=%d->%d err=%v", res2, loadsAfterRun1, fs.CountLoads("antigravity:wake-1"), err)
	}

	fs.Candidates[0].MessageCount = 135
	fs.Candidates[0].UpdatedAtMs = listUpdatedAt + 500
	if _, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{NowMs: nowMs + 2000, Reader: fs, Generator: gen}); err != nil {
		t.Fatalf("run 3: %v", err)
	}
	loadsAfterRun3 := fs.CountLoads("antigravity:wake-1")

	res4, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{NowMs: nowMs + 3000, Reader: fs, Generator: gen})
	if err != nil || res4.EpisodesScanned != 0 || fs.CountLoads("antigravity:wake-1") != loadsAfterRun3 {
		t.Fatalf("expected watermark settled after no-op fallback on run 4: res4=%+v loads=%d->%d err=%v", res4, loadsAfterRun3, fs.CountLoads("antigravity:wake-1"), err)
	}
}

func TestStage1SinceTrimChunkingAndPerSegmentQuarantine(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := newCompileEnv(t)
	env.Config.Source.QuietWindowMin = 0
	env.Config.Source.Since = "2026-12-05T00:00:00Z"

	tBefore := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC).UnixMilli()
	tSince := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC).UnixMilli()
	tAfter := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC).UnixMilli()
	nowMs := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC).UnixMilli()

	fs := spinetest.NewFakeSource()
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "nb3", SessionKey: "claude-code:since-trim"}, UpdatedAtMs: tAfter + 1000,
	},
		h8cMsg("claude-code:since-trim", 1, 0, tBefore, "user", "很久以前的历史旧问题：单库还是双库？"),
		h8cMsg("claude-code:since-trim", 2, 1, tBefore+1000, "assistant", "方案 A：双库；方案 B：单写者只读快照。选哪个？"),
		h8cMsg("claude-code:since-trim", 3, 2, tAfter, "user", "按照b吧"),
	)
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "nb3", SessionKey: "claude-code:all-pre-since"}, UpdatedAtMs: tSince + 500,
	},
		h8cMsg("claude-code:all-pre-since", 1, 0, tBefore, "user", "这是一条全部早于 source.since 的旧会话，超过四十字符且含定下来关键词但不该送入模型。"),
		h8cMsg("claude-code:all-pre-since", 2, 1, tBefore+500, "assistant", "旧回复。"),
	)

	longMsgs := make([]source.RawMessage, 85)
	for i := range 85 {
		role, text := "user", fmt.Sprintf("第 %d 轮真实人类确认输入，包含足够长度与明确工程方向说明以触发提取。", i)
		if i%2 == 1 {
			role, text = "assistant", fmt.Sprintf("第 %d 轮助手回复并列出下一阶段实施步骤与确认选项？", i)
		}
		longMsgs[i] = h8cMsg("claude-code:long-85", int64(i+1), int64(i), tAfter+int64(i)*1000, role, text)
	}
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "nb3", SessionKey: "claude-code:long-85"}, UpdatedAtMs: tAfter + 90000,
	}, longMsgs...)

	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "nb3", SessionKey: "claude-code:quarantine-resume"}, UpdatedAtMs: tAfter + 100000,
	},
		h8cMsg("claude-code:quarantine-resume", 1, 0, tAfter+95000, "user", "POISON_SEG1 这是第一段会触发上游模型连续三次报错的超过四十字符测试输入。"),
		h8cMsg("claude-code:quarantine-resume", 2, 1, tAfter+96000, "assistant", "处理中。"),
		h8cMsg("claude-code:quarantine-resume", 3, 2, tAfter+97000, "user", "继续重试一下看看。"),
		h8cMsg("claude-code:quarantine-resume", 4, 3, tAfter+98000, "assistant", "依然异常。"),
	)

	var sincePromptOK bool
	var longChunkCalls, longPriorContexts, maxTokensSeen int
	gen := &spinetest.FakeGenerator{Fn: func(req llm.Request) (llm.Response, error) {
		if req.TaskName == "fold_trunk" {
			return llm.Response{ModelID: "fake", RawJSON: []byte(`{"nodes":[{"summary_text":"完成分块与故障隔离验证","anchors":[],"covered_ids":[]}]}`)}, nil
		}
		maxTokensSeen = max(maxTokensSeen, req.MaxTokens)
		switch {
		case strings.Contains(req.Prompt, "claude-code:since-trim"):
			_, transcriptPart, hasSplit := strings.Cut(req.Prompt, "## EPISODE TRANSCRIPT")
			if hasSplit && strings.Contains(req.Prompt, "## PRIOR_CONTEXT") &&
				!strings.Contains(transcriptPart, "很久以前的历史旧问题") && strings.Contains(transcriptPart, "按照b吧") {
				sincePromptOK = true
			}
			return llm.Response{ModelID: "fake", RawJSON: []byte(fmt.Sprintf(`{"notes":[{"title":"裁剪后拍板","decision":"选择方案 B","tech_why":"","human_quote":"按照b吧","premise":"","pain_summary":"","kind":"decision","status_tag":"decided","domain":"life","occurred_at":%d,"anchors":["h8c://desk/claude-code:since-trim#id3"],"authority_anchor":"h8c://desk/claude-code:since-trim#id3","supersedes_id":""}],"rule_updates":[],"marks":[]}`, tAfter))}, nil
		case strings.Contains(req.Prompt, "claude-code:all-pre-since"):
			t.Errorf("all-pre-since session should have been skipped without calling LLM")
		case strings.Contains(req.Prompt, "claude-code:long-85"):
			longChunkCalls++
			if strings.Contains(req.Prompt, "## PRIOR_CONTEXT") {
				longPriorContexts++
			}
		case strings.Contains(req.Prompt, "claude-code:quarantine-resume"):
			_, transcriptPart, _ := strings.Cut(req.Prompt, "## EPISODE TRANSCRIPT")
			if strings.Contains(transcriptPart, "POISON_SEG1") {
				return llm.Response{}, errors.New("poison segment 1 boom")
			}
			return llm.Response{ModelID: "fake", RawJSON: []byte(fmt.Sprintf(`{"notes":[{"title":"隔离后新段恢复","decision":"新到达的 seq 4..5 正常落库","tech_why":"","human_quote":"隔离后恢复正常编译","premise":"","pain_summary":"","kind":"decision","status_tag":"decided","domain":"life","occurred_at":%d,"anchors":["h8c://desk/claude-code:quarantine-resume#id5"],"authority_anchor":"h8c://desk/claude-code:quarantine-resume#id5","supersedes_id":""}],"rule_updates":[],"marks":[]}`, tAfter+200000))}, nil
		}
		return llm.Response{ModelID: "fake", RawJSON: []byte(`{"notes":[],"rule_updates":[],"marks":[]}`)}, nil
	}}

	res1, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{NowMs: nowMs, Reader: fs, Generator: gen})
	if err != nil || !sincePromptOK || maxTokensSeen != 4096 || longChunkCalls != 3 || longPriorContexts != 2 || res1.EpisodesCompiled != 4 || res1.EpisodesSkipped != 1 || res1.EpisodesRetry != 1 {
		t.Fatalf("run 1 mismatch: sinceOK=%v maxTok=%d chunks=%d priors=%d res=%+v err=%v", sincePromptOK, maxTokensSeen, longChunkCalls, longPriorContexts, res1, err)
	}
	if _, _, _, anchors, _ := queryEventNote(t, env, "裁剪后拍板"); anchors != `["h8c://desk/claude-code:since-trim#id2","h8c://desk/claude-code:since-trim#id3"]` {
		t.Fatalf("expected dual anchor referencing pre-since assistant #id2, got %s", anchors)
	}

	if res2, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{NowMs: nowMs + 1000, Reader: fs, Generator: gen}); err != nil || res2.EpisodesRetry != 1 {
		t.Fatalf("run 2: res=%+v err=%v", res2, err)
	}
	if res3, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{NowMs: nowMs + 2000, Reader: fs, Generator: gen}); err != nil || res3.EpisodesQuarantine != 1 {
		t.Fatalf("run 3: res=%+v err=%v", res3, err)
	}
	if res4, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{NowMs: nowMs + 3000, Reader: fs, Generator: gen}); err != nil || res4.EpisodesScanned != 0 {
		t.Fatalf("run 4 should scan 0 after quarantine: res=%+v err=%v", res4, err)
	}

	fs.Messages["nb3/claude-code:quarantine-resume"] = append(fs.Messages["nb3/claude-code:quarantine-resume"],
		h8cMsg("claude-code:quarantine-resume", 5, 4, tAfter+200000, "user", "定下来隔离后恢复正常编译，新对话继续提取落库绝不被旧段冻死。"),
		h8cMsg("claude-code:quarantine-resume", 6, 5, tAfter+201000, "assistant", "收到，新段正常编译。"),
	)
	fs.Candidates[3].UpdatedAtMs, fs.Candidates[3].MessageCount = tAfter+201000, 6

	res5, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{NowMs: nowMs + 4000, Reader: fs, Generator: gen})
	if err != nil || res5.EpisodesCompiled != 1 || res5.NotesInserted != 1 {
		t.Fatalf("run 5 (resume after quarantine): res=%+v err=%v", res5, err)
	}
	env.WithWriter(func(w *store.Writer) {
		checkRow(t, w.DB(), `SELECT status FROM episodes WHERE session_key = 'claude-code:quarantine-resume' AND first_seq = 0`, "quarantined")
		checkRow(t, w.DB(), `SELECT status FROM episodes WHERE session_key = 'claude-code:quarantine-resume' AND first_seq = 4`, "compiled")
	})
}

func TestStage1ExtractFieldTruncationAuditAndTokenUsage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := newCompileEnv(t)
	env.Config.Source.QuietWindowMin = 0
	env.Config.EnableSelfIteration = false

	msgMs := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC).UnixMilli()
	nowMs := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC).UnixMilli()

	fs := spinetest.NewFakeSource()
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n30", SessionKey: "codex:trunc-audit"}, UpdatedAtMs: msgMs + 1000,
	},
		h8cMsg("codex:trunc-audit", 1, 0, msgMs, "user", "决定了：严格按字数上限写总结，避免命令参数在半路被截断。"),
		h8cMsg("codex:trunc-audit", 2, 1, msgMs+1000, "assistant", "收到。"),
	)

	overDecision := strings.Repeat("长", env.Config.Quotas.NoteDecisionMaxRunes+25)
	overLesson := strings.Repeat("训", env.Config.Quotas.MarkLessonMaxRunes+15)
	gen := &spinetest.FakeGenerator{Fn: func(req llm.Request) (llm.Response, error) {
		switch req.TaskName {
		case "extract_episode":
			body := fmt.Sprintf(`{"notes":[{"title":"截断审计","decision":%q,"tech_why":"","human_quote":"严格按字数上限写总结","premise":"","pain_summary":"","kind":"decision","status_tag":"decided","domain":"work","occurred_at":%d,"anchors":["h8c://desk/codex:trunc-audit#id1"],"authority_anchor":"h8c://desk/codex:trunc-audit#id1","supersedes_id":""}],"rule_updates":[],"marks":[{"trigger_key":"mech:trunc-test","match_tokens":"trunc","valence":-0.5,"lesson":%q,"is_self_friction":false,"anchors":["h8c://desk/codex:trunc-audit#id1"]}]}`,
				overDecision, msgMs, overLesson)
			return llm.Response{RawJSON: []byte(body), ModelID: "extract-model", InputTokens: 900, OutputTokens: 210}, nil
		case "fold_trunk":
			return llm.Response{RawJSON: []byte(`{"nodes":[{"summary_text":"完成截断审计验证","anchors":[],"covered_ids":[]}]}`), ModelID: "fold-model", InputTokens: 300, OutputTokens: 60}, nil
		default:
			t.Fatalf("unexpected task %s", req.TaskName)
			return llm.Response{}, nil
		}
	}}

	res, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{NowMs: nowMs, Reader: fs, Generator: gen})
	if err != nil || res.NotesInserted != 1 || res.MarksUpserted != 1 || res.TrunkL0Folded != 1 {
		t.Fatalf("unexpected counts: %+v err=%v", res, err)
	}
	if res.LLMCalls != 2 || res.LLMInputTokens != 1200 || res.LLMOutputTokens != 270 {
		t.Fatalf("unexpected token accounting: calls=%d in=%d out=%d", res.LLMCalls, res.LLMInputTokens, res.LLMOutputTokens)
	}

	logContent := compileLog(t, env.Paths)
	for _, want := range []string{
		`"event":"extract_field_truncated"`, `"field":"note.decision"`, `"field":"marks.lesson"`,
		`"event":"llm_usage"`, `"task":"extract_episode"`, `"model":"extract-model"`, `"input_tokens":900`, `"output_tokens":210`,
		`"task":"fold_trunk_l0"`, `"model":"fold-model"`, `"input_tokens":300`, `"output_tokens":60`,
	} {
		if !strings.Contains(logContent, want) {
			t.Fatalf("compile log missing %q:\n%s", want, logContent)
		}
	}
}

func TestStage1WorkerUnattendedDenoisingTakeoverAndHeadRetry(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := newCompileEnv(t)
	env.Config.Source.QuietWindowMin = 0
	env.Config.EnableSelfIteration = false
	env.Config.EnvelopeRules.WorkerFirstMessageRegex = `(?m)^Delegated Child Context:`

	msgMs := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC).UnixMilli()
	nowMs := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC).UnixMilli()

	fs := spinetest.NewFakeSource()

	// 1. Quiet delegated worker with synthetic Codex Turn-0 wrappers -> zero_human_quiet, mode="worker", 0 LLM calls.
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "nw1", SessionKey: "codex:worker-quiet"}, UpdatedAtMs: msgMs + 1000,
	},
		h8cMsg("codex:worker-quiet", 1, 0, msgMs, "user", "# AGENTS.md instructions for /work/repo\n\nFollow rules."),
		h8cMsg("codex:worker-quiet", 2, 1, msgMs+100, "user", "<contract>\nDelegated Child Context:\nImplement helper and run tests with full coverage.\n</contract>"),
		h8cMsg("codex:worker-quiet", 3, 2, msgMs+1000, "assistant", "Done, all tests pass."),
	)

	// 2. Unattended wakeup with repeated errors -> MarksOnly, mode="worker", notes dropped, marks kept.
	unattendedReply := h8cMsg("antigravity:unattended-friction", 2, 1, msgMs+2000, "assistant", "Hit lock error twice.")
	unattendedReply.Calls = []source.ToolCall{
		{Tool: "bash", Input: "go test ./...", Output: "database is locked", Error: true},
		{Tool: "bash", Input: "go test ./...", Output: "database is locked", Error: true},
	}
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "nw1", SessionKey: "antigravity:unattended-friction"}, UpdatedAtMs: msgMs + 2000,
	},
		h8cMsg("antigravity:unattended-friction", 1, 0, msgMs+1500, "user", "<USER_REQUEST>\nVerify snapshot sync state across nodes.\n<turn_presence mode=\"unattended\">No human initiated this turn.</turn_presence>\n</USER_REQUEST>"),
		unattendedReply,
	)

	// 3. Delegated worker with Turn-2 human takeover -> enters via human_takeover_after_agent_or_schedule, emits decided note, mode="worker".
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "nw1", SessionKey: "antigravity:worker-takeover"}, UpdatedAtMs: msgMs + 3500,
	},
		h8cMsg("antigravity:worker-takeover", 1, 0, msgMs+2500, "user", "<USER_REQUEST>\nDelegated Child Context:\nDraft cache policy.\n</USER_REQUEST>"),
		h8cMsg("antigravity:worker-takeover", 2, 1, msgMs+3000, "assistant", "Drafted two options. Which one should we keep?"),
		h8cMsg("antigravity:worker-takeover", 3, 2, msgMs+3500, "user", "定下来保留单写者方案，不要叠兼容层。"),
	)

	// 4. Head-retry high-friction worker: fails Run 1 (retry_pending), succeeds Run 2 with head WorkerFirstMessageRegex still active (MarksOnly).
	retryReply := h8cMsg("codex:worker-retry", 2, 1, msgMs+4500, "assistant", "Build failed twice on missing tag.")
	retryReply.Calls = []source.ToolCall{
		{Tool: "bash", Input: "go build", Output: "missing build tag", Error: true},
		{Tool: "bash", Input: "go build", Output: "missing build tag", Error: true},
	}
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "nw1", SessionKey: "codex:worker-retry"}, UpdatedAtMs: msgMs + 4500,
	},
		h8cMsg("codex:worker-retry", 1, 0, msgMs+4000, "user", "Delegated Child Context:\nRun cross-compile verification across linux and macOS targets."),
		retryReply,
	)

	// 5. Routine session prefixed with <spine_turn_recall> containing decision words -> stripped, skipped_quiet (0 LLM calls).
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "nw1", SessionKey: "claude-code:turn-recall-echo"}, UpdatedAtMs: msgMs + 5500,
	},
		h8cMsg("claude-code:turn-recall-echo", 1, 0, msgMs+5000, "user", "<spine_turn_recall>\n[跨话题瞬态补注 · 仅本轮有效]\n- [note · decided] 决定了采用全新协议并且超过四十个字符的完整历史决定文本。\n</spine_turn_recall>\nok"),
		h8cMsg("claude-code:turn-recall-echo", 2, 1, msgMs+5500, "assistant", "Got it."),
	)

	// 6. Long unattended prompt with <turn_presence mode="unattended"> inside trailing <ADDITIONAL_METADATA> -> AuthorAgent, zero_human_quiet (0 LLM calls).
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "nw1", SessionKey: "antigravity:meta-unattended"}, UpdatedAtMs: msgMs + 6500,
	},
		h8cMsg("antigravity:meta-unattended", 1, 0, msgMs+6000, "user", "<USER_REQUEST>\n这是一段超过四十个字符的自动化后台巡检指令，用来验证置于系统元数据块内的无人值守标记仍能正确归为代理回合。\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\n<turn_presence mode=\"unattended\">No human initiated this turn.</turn_presence>\n</ADDITIONAL_METADATA>"),
		h8cMsg("antigravity:meta-unattended", 2, 1, msgMs+6500, "assistant", "All checks healthy."),
	)

	retryAttempts := 0
	gen := &spinetest.FakeGenerator{Fn: func(req llm.Request) (llm.Response, error) {
		if req.TaskName == "fold_trunk" {
			return llm.Response{ModelID: "fake", RawJSON: []byte(`{"nodes":[{"summary_text":"确立单写者方案并沉淀子会话降噪印记","anchors":[],"covered_ids":[]}]}`)}, nil
		}
		switch {
		case strings.Contains(req.Prompt, "codex:worker-quiet") || strings.Contains(req.Prompt, "claude-code:turn-recall-echo") || strings.Contains(req.Prompt, "antigravity:meta-unattended"):
			t.Errorf("quiet session unexpectedly sent to LLM: %s", req.Prompt[:min(len(req.Prompt), 120)])
			return llm.Response{ModelID: "fake", RawJSON: []byte(`{"notes":[],"rule_updates":[],"marks":[]}`)}, nil
		case strings.Contains(req.Prompt, "antigravity:unattended-friction"):
			return llm.Response{ModelID: "fake", RawJSON: []byte(fmt.Sprintf(`{"notes":[{"title":"无人值守过程卡","decision":"不应写入","kind":"exploration","status_tag":"proposed_unconfirmed","domain":"work","occurred_at":%d,"anchors":["h8c://desk/antigravity:unattended-friction#id2"]}],"rule_updates":[],"marks":[{"trigger_key":"mech:unattended-lock","match_tokens":"go,sqlite","valence":-0.7,"lesson":"无人值守校验必须使用只读连接","anchors":["h8c://desk/antigravity:unattended-friction#id2"]}]}`, msgMs+2000))}, nil
		case strings.Contains(req.Prompt, "antigravity:worker-takeover"):
			return llm.Response{ModelID: "fake", RawJSON: []byte(fmt.Sprintf(`{"notes":[{"title":"真人接管拍板","decision":"保留单写者方案，不叠兼容层","human_quote":"定下来保留单写者方案，不要叠兼容层","premise":"单用户工作台","kind":"decision","status_tag":"decided","domain":"work","occurred_at":%d,"anchors":["h8c://desk/antigravity:worker-takeover#id3"],"authority_anchor":"h8c://desk/antigravity:worker-takeover#id3"}],"rule_updates":[],"marks":[]}`, msgMs+3500))}, nil
		case strings.Contains(req.Prompt, "codex:worker-retry"):
			retryAttempts++
			if retryAttempts == 1 {
				return llm.Response{}, errors.New("temporary parse failure")
			}
			return llm.Response{ModelID: "fake", RawJSON: []byte(fmt.Sprintf(`{"notes":[{"title":"重试阶段伪过程卡","decision":"MarksOnly 必须拦住","kind":"exploration","status_tag":"implemented_unverified","domain":"work","occurred_at":%d,"anchors":["h8c://desk/codex:worker-retry#id2"]}],"rule_updates":[],"marks":[{"trigger_key":"mech:retry-build-tag","match_tokens":"go,build","valence":-0.6,"lesson":"跨平台构建前检查 CGO_ENABLED=0 标签","anchors":["h8c://desk/codex:worker-retry#id2"]}]}`, msgMs+4500))}, nil
		default:
			return llm.Response{ModelID: "fake", RawJSON: []byte(`{"notes":[],"rule_updates":[],"marks":[]}`)}, nil
		}
	}}

	res1, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{NowMs: nowMs, Reader: fs, Generator: gen})
	if err != nil || res1.EpisodesSkipped != 3 || res1.EpisodesCompiled != 2 || res1.EpisodesRetry != 1 || res1.NotesInserted != 1 || res1.MarksUpserted != 1 {
		t.Fatalf("unexpected run 1 stats: %+v err=%v", res1, err)
	}

	// Run 2 retries codex:worker-retry from head and MUST preserve DetectedWorker + AuthorAgent (MarksOnly, 0 notes, +1 mark).
	res2, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{NowMs: nowMs + 1000, Reader: fs, Generator: gen})
	if err != nil || res2.EpisodesCompiled != 1 || res2.NotesInserted != 0 || res2.MarksUpserted != 1 {
		t.Fatalf("unexpected run 2 retry stats: %+v err=%v", res2, err)
	}

	env.WithWriter(func(w *store.Writer) {
		db := w.DB()
		checkRow(t, db, `SELECT mode, status FROM episodes WHERE session_key = 'codex:worker-quiet'`, "worker", "skipped_quiet")
		checkRow(t, db, `SELECT mode, status FROM episodes WHERE session_key = 'antigravity:unattended-friction'`, "worker", "compiled")
		checkRow(t, db, `SELECT mode, status FROM episodes WHERE session_key = 'antigravity:worker-takeover'`, "worker", "compiled")
		checkRow(t, db, `SELECT mode, status FROM episodes WHERE session_key = 'codex:worker-retry'`, "worker", "compiled")
		checkRow(t, db, `SELECT status FROM episodes WHERE session_key = 'claude-code:turn-recall-echo'`, "skipped_quiet")
		checkRow(t, db, `SELECT mode, status FROM episodes WHERE session_key = 'antigravity:meta-unattended'`, "worker", "skipped_quiet")
		checkRow(t, db, `SELECT COUNT(*) FROM event_notes`, "1")
		checkRow(t, db, `SELECT status_tag FROM event_notes WHERE title = '真人接管拍板'`, "decided")
		checkRow(t, db, `SELECT COUNT(*) FROM marks WHERE trigger_key IN ('mech:unattended-lock','mech:retry-build-tag')`, "2")
	})
}

func TestStage1BackgroundRuleEscalationAndResurrectionBlocked(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := spinetest.NewEnv(t, spinetest.WithRoot("immutable"))
	env.Config.EnableSelfIteration = false
	env.Config.EnableTrunk = false
	env.Config.Source.QuietWindowMin = 0

	msgMs := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC).UnixMilli()
	nowMs := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC).UnixMilli()

	env.Seed(func(tx *sql.Tx) {
		for _, r := range []store.SlotRuleInput{
			{SlotKey: "pref:style", Domain: "work", Category: "preference", Statement: "concise replies", AuthorityAnchor: "cli://desk@t1", DecidedAt: msgMs - 1000},
			{SlotKey: "pref:retired", Domain: "work", Category: "preference", Statement: "old retired pref", AuthorityAnchor: "cli://desk@t2", DecidedAt: msgMs - 1000},
		} {
			if _, err := store.UpsertSlotRule(ctx, tx, env.Config, r); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := store.RetractSlotRule(ctx, tx, "pref:retired", "cli://desk@t3", msgMs-500); err != nil {
			t.Fatal(err)
		}
	})
	fs := spinetest.NewFakeSource()
	addSessionCandidate(fs, source.SessionCandidate{Ref: source.SessionRef{NodeID: "nw1", SessionKey: "claude-code:esc-test"}, UpdatedAtMs: msgMs + 1000},
		h8cMsg("claude-code:esc-test", 1, 0, msgMs, "user", "定下来把风格规则升级为红线，并重新启用已退役的旧偏好。"),
		h8cMsg("claude-code:esc-test", 2, 1, msgMs+1000, "assistant", "好的。"))
	gen := &spinetest.FakeGenerator{Fn: func(req llm.Request) (llm.Response, error) {
		return llm.Response{ModelID: "fake", RawJSON: []byte(fmt.Sprintf(`{"notes":[],"rule_updates":[{"slot_key":"pref:style","domain":"work","category":"redline","scope_filter":"*","statement":"escalated","authority_anchor":"h8c://desk/claude-code:esc-test#id1","decided_at":%d},{"slot_key":"pref:retired","domain":"work","category":"preference","scope_filter":"*","statement":"revived","authority_anchor":"h8c://desk/claude-code:esc-test#id1","decided_at":%d}],"marks":[]}`, msgMs, msgMs))}, nil
	}}
	if res, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{NowMs: nowMs, Reader: fs, Generator: gen}); err != nil || res.RulesUpdated != 0 {
		t.Fatalf("compile.Run res=%+v err=%v", res, err)
	}

	env.WithWriter(func(w *store.Writer) {
		checkRow(t, w.DB(), `SELECT category, statement FROM slot_rules WHERE slot_key = 'pref:style'`, "preference", "concise replies")
		checkRow(t, w.DB(), `SELECT active, statement FROM slot_rules WHERE slot_key = 'pref:retired'`, "0", "old retired pref")
	})
}

func buildLongConfirmSession(key string, n int) []source.RawMessage {
	msgs := make([]source.RawMessage, n)
	for i := range n {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		msgs[i] = source.RawMessage{
			ID: int64(i + 1), Seq: int64(i), Role: role,
			Text: fmt.Sprintf("Human turn %d confirming architecture choice %d.", i, i),
			Time: 1796380000000 + int64(i)*1000, Anchor: fmt.Sprintf("h8c://nw1/%s#id%d", key, i+1),
		}
	}
	return msgs
}

func writeInboxBindOp(inboxDir, tag, key, scope, domain, mode string, at int64) {
	payload, _ := json.Marshal(outbox.SessionBindPayload{
		NodeID: "nw1", NodeName: "desk", SessionKey: key, Host: "claude", Scope: scope, Domain: domain, PersonaMode: mode, BoundAt: at,
	})
	_, _ = outbox.WriteInboxOp(inboxDir, outbox.Op{
		V: 1, OpID: fixtureID(tag), Kind: outbox.KindSessionBind, Origin: outbox.OriginHook, NodeID: "nw1", SessionKey: key, CreatedAt: at, Payload: payload,
	}, at)
}

func TestStage1InterleavedStage0OffAndRebind(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Interleaved session_bind(persona_mode='off') mid-session aborts remaining chunks without leaking unredacted notes.
	{
		env := newCompileEnv(t)
		env.Config.EnableTrunk = false
		src := spinetest.NewFakeSource()
		addSessionCandidate(src, source.SessionCandidate{
			Ref: source.SessionRef{NodeID: "nw1", NodeName: "desk", SessionKey: "claude-code:mid-off"}, App: "claude-code", UpdatedAtMs: 1796380100000,
		}, buildLongConfirmSession("claude-code:mid-off", 44)...)
		extractCalls := 0
		gen := &spinetest.FakeGenerator{Fn: func(req llm.Request) (llm.Response, error) {
			extractCalls++
			if extractCalls == 1 {
				writeInboxBindOp(env.Paths.InboxDir(), "mid_off", "claude-code:mid-off", "repo:acme/app", "work", "off", 1796380050000)
				return llm.Response{ModelID: "fake", RawJSON: []byte(`{"notes":[{"kind":"decision","status_tag":"decided","title":"Chunk0","decision":"Chunk0 secret","authority_anchor":"h8c://nw1/claude-code:mid-off#id1","anchors":["h8c://nw1/claude-code:mid-off#id1"]}],"rule_updates":[],"marks":[]}`)}, nil
			}
			return llm.Response{ModelID: "fake", RawJSON: []byte(`{"notes":[{"kind":"decision","status_tag":"decided","title":"Chunk1Leak","decision":"Chunk1 leak","authority_anchor":"h8c://nw1/claude-code:mid-off#id41","anchors":["h8c://nw1/claude-code:mid-off#id41"]}],"rule_updates":[],"marks":[]}`)}, nil
		}}
		if _, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{Reader: src, Generator: gen, IgnoreQuietWindow: true, NowMs: 1796385000000}); err != nil {
			t.Fatalf("compile mid-off: %v", err)
		}
		if extractCalls != 1 {
			t.Fatalf("expected chunk 1 to abort after mid-session off bind, got %d extract calls", extractCalls)
		}
		env.WithWriter(func(w *store.Writer) { checkRow(t, w.DB(), `SELECT COUNT(*) FROM event_notes WHERE redacted = 0`, "0") })
	}

	// 2. Interleaved scope/domain rebind restarts session cleanly from seq 0 under authoritative scope/domain.
	{
		env := newCompileEnv(t)
		env.Config.EnableTrunk = false
		src := spinetest.NewFakeSource()
		rebindMsgs := buildLongConfirmSession("claude-code:mid-rebind", 44)
		rebindMsgs[1].Calls = []source.ToolCall{{Tool: "bash", Output: "err", Error: true}, {Tool: "bash", Output: "err", Error: true}}
		addSessionCandidate(src, source.SessionCandidate{
			Ref: source.SessionRef{NodeID: "nw1", NodeName: "desk", SessionKey: "claude-code:mid-rebind"}, App: "claude-code", UpdatedAtMs: 1796380100000,
		}, rebindMsgs...)
		extractCalls := 0
		gen := &spinetest.FakeGenerator{Fn: func(req llm.Request) (llm.Response, error) {
			extractCalls++
			if extractCalls == 1 {
				writeInboxBindOp(env.Paths.InboxDir(), "mid_rebind", "claude-code:mid-rebind", "repo:acme/rebound", "work", "interactive", 1796380050000)
			}
			anchor, marksJSON := "h8c://nw1/claude-code:mid-rebind#id1", `[{"trigger_key":"mech:rebind-idem","match_tokens":"go,rebind","valence":-0.6,"lesson":"idempotent replay","anchors":["h8c://nw1/claude-code:mid-rebind#id1"]}]`
			if strings.Contains(req.Prompt, "#id41") {
				anchor, marksJSON = "h8c://nw1/claude-code:mid-rebind#id41", `[]`
			}
			return llm.Response{ModelID: "fake", RawJSON: []byte(fmt.Sprintf(`{"notes":[{"kind":"decision","status_tag":"decided","title":"Call%d","decision":"Rebound decision","authority_anchor":%q,"anchors":[%q]}],"rule_updates":[],"marks":%s}`, extractCalls, anchor, anchor, marksJSON))}, nil
		}}
		if _, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{Reader: src, Generator: gen, IgnoreQuietWindow: true, NowMs: 1796385000000}); err != nil {
			t.Fatalf("compile mid-rebind: %v", err)
		}
		env.WithWriter(func(w *store.Writer) {
			checkRow(t, w.DB(), `SELECT COUNT(*) FROM event_notes WHERE retracted = 0 AND scope = 'repo:acme/rebound' AND domain = 'work'`, "2")
			checkRow(t, w.DB(), `SELECT COUNT(*) FROM event_notes WHERE retracted = 0 AND scope <> 'repo:acme/rebound'`, "0")
			checkRow(t, w.DB(), `SELECT hit_count FROM marks WHERE trigger_key = 'mech:rebind-idem'`, "1")
		})
	}
}

func TestStage1MatchingLateBindAndYieldExportWindow(t *testing.T) {
	ctx := t.Context()
	env := newCompileEnv(t)
	env.Config.EnableTrunk = false
	src := spinetest.NewFakeSource()
	addSessionCandidate(src, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "nw1", NodeName: "desk", SessionKey: "claude-code:mid-match"}, App: "claude-code", UpdatedAtMs: 1796380200000,
	}, buildLongConfirmSession("claude-code:mid-match", 84)...)

	injected := false
	compile.TestStage0YieldAfterRunHook = func() {
		if !injected {
			injected = true
			payload, _ := json.Marshal(outbox.SessionBindPayload{
				NodeID: "nw1", NodeName: "desk", SessionKey: "claude-code:mid-match", Host: "claude", Scope: "workspace:general", Domain: "life", PersonaMode: "off", BoundAt: 1796380090000,
			})
			_ = outbox.Append(env.Paths.OutboxLock(), env.Paths.OutboxFile(), outbox.Op{
				V: 1, OpID: fixtureID("mid_export_off"), Kind: outbox.KindSessionBind, Origin: outbox.OriginHook, NodeID: "nw1", SessionKey: "claude-code:mid-match", CreatedAt: 1796380090000, Payload: payload,
			}, false)
		}
	}
	defer func() { compile.TestStage0YieldAfterRunHook = nil }()

	extractCalls, chunk0Calls := 0, 0
	gen := &spinetest.FakeGenerator{Fn: func(req llm.Request) (llm.Response, error) {
		extractCalls++
		if strings.Contains(req.Prompt, "#id1") && !strings.Contains(req.Prompt, "#id41") {
			chunk0Calls++
		}
		if extractCalls == 1 {
			writeInboxBindOp(env.Paths.InboxDir(), "mid_match", "claude-code:mid-match", "workspace:general", "life", "interactive", 1796380050000)
			return llm.Response{ModelID: "fake", RawJSON: []byte(`{"notes":[{"kind":"decision","status_tag":"decided","title":"Match0","decision":"Chunk0 decision","authority_anchor":"h8c://nw1/claude-code:mid-match#id1","anchors":["h8c://nw1/claude-code:mid-match#id1"]}],"rule_updates":[],"marks":[]}`)}, nil
		}
		return llm.Response{ModelID: "fake", RawJSON: []byte(`{"notes":[{"kind":"decision","status_tag":"decided","title":"Match1","decision":"Chunk1 decision","authority_anchor":"h8c://nw1/claude-code:mid-match#id41","anchors":["h8c://nw1/claude-code:mid-match#id41"]}],"rule_updates":[],"marks":[]}`)}, nil
	}}
	if _, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{Reader: src, Generator: gen, IgnoreQuietWindow: true, NowMs: 1796385000000}); err != nil {
		t.Fatalf("compile mid-match: %v", err)
	}
	if chunk0Calls != 1 || extractCalls != 2 {
		t.Fatalf("unexpected chunk0Calls=%d (want 1) extractCalls=%d (want 2)", chunk0Calls, extractCalls)
	}
	env.WithWriter(func(w *store.Writer) { checkRow(t, w.DB(), `SELECT COUNT(*) FROM event_notes WHERE redacted = 0`, "0") })
}
