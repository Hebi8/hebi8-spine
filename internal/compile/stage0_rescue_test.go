package compile_test

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/compile"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/source"
	"github.com/Hebi8/hebi8-spine/internal/spinetest"
	"github.com/Hebi8/hebi8-spine/internal/store"
)

func TestStage0StalePrimaryRequiresTheOriginalReceipt(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	nowMs := int64(1797400000000)
	env := newCompileEnv(t, spinetest.WithNowMs(nowMs-48*3600*1000))
	seedSessionBindings(t, env,
		store.SessionBindingInput{NodeID: "n21", SessionKey: "antigravity:stale-daemon", Host: "antigravity", Scope: "repo:acme/repo-a", BoundAt: nowMs - 20*3600*1000},
		store.SessionBindingInput{NodeID: "n21", SessionKey: "antigravity:today-active", Host: "antigravity", Scope: "workspace:general", BoundAt: nowMs - 10*60*1000},
	)

	fs := spinetest.NewFakeSource()
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n21", SessionKey: "antigravity:stale-daemon"}, CreatedAtMs: nowMs - 22*3600*1000, UpdatedAtMs: nowMs - 20*3600*1000,
	},
		h8cMsg("antigravity:stale-daemon", 1, 0, nowMs-20*3600*1000, "user", "昨天在旧仓库里查一下构建缓存问题。"),
		h8cMsg("antigravity:stale-daemon", 2, 1, nowMs-20*3600*1000+1000, "assistant", "已排查完毕。"),
	)
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n21", SessionKey: "antigravity:today-active"}, CreatedAtMs: nowMs - 10*60*1000, UpdatedAtMs: nowMs - 2000,
	},
		h8cMsg("antigravity:today-active", 10, 0, nowMs-15000, "user", "记住：本月工程派单统一优先用持久化高阶执行模型，不要再退回旧模型。"),
		h8cMsg("antigravity:today-active", 11, 1, nowMs-5000, "assistant", "好的，这就写入长期偏好规则。"),
	)

	enqueueRuleOp(t, env, outbox.Op{
		OpID: fixtureID("op_fast_rescue_rule"), NodeID: "n21", SessionKey: "antigravity:stale-daemon", CreatedAt: nowMs - 5000, HumanQuote: "本月工程派单统一优先用持久化高阶执行模型",
	}, outbox.RulePayload{SlotKey: "pref:worker-default-executor", Statement: "本月工程派单统一优先用持久化高阶执行模型"}, nowMs-4000)

	before, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
	if err != nil || before.Stage0Deferred != 1 || before.Stage0Applied != 0 {
		t.Fatalf("quote without a receipt claimed the op: %+v %v", before, err)
	}
	addRecordCall(t, env.Paths, fs, "op_fast_rescue_rule", "antigravity:today-active")
	res, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
	if err != nil || res.Stage0Applied != 1 || res.Stage0Backbound != 1 || res.Stage0Deferred != 0 || res.Stage0Rejected != 0 {
		t.Fatalf("expected immediate Stage 0 rescue without 6h wait, got %+v err=%v", res, err)
	}
	if got := querySlotRule(t, env, "pref:worker-default-executor"); got != "h8c://desk/antigravity:today-active#id10" {
		t.Fatalf("expected rescued authority anchor h8c://desk/antigravity:today-active#id10, got %q", got)
	}
}

func TestStage0FreshAndOffUnquotedNotesNeverHijackOtherSessions(t *testing.T) {
	t.Parallel()

	t.Run("fresh_session_defer_never_hijacked_or_ambiguous", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		env := newCompileEnv(t)
		nowMs := int64(1796750000000)

		fs := spinetest.NewFakeSource()
		for _, sk := range []string{"codex:other-1", "codex:other-2"} {
			addSessionCandidate(fs, source.SessionCandidate{
				Ref: source.SessionRef{NodeID: "n15", SessionKey: sk}, CreatedAtMs: nowMs - 20000, UpdatedAtMs: nowMs - 500,
			},
				h8cMsg(sk, 1, 0, nowMs-2000, "user", "这边正在跑另一套无关任务，继续把日志整理完发给我。"),
				h8cMsg(sk, 2, 1, nowMs-1000, "assistant", "好的正在整理。"),
			)
		}

		enqueueNoteOp(t, env, outbox.Op{
			OpID: fixtureID("op_fresh_unquoted"), Caller: fixtureCaller(), NodeID: "n15", SessionKey: "claude-code:fresh", CreatedAt: nowMs - 1500,
		}, outbox.NotePayload{StatusTag: "implemented_unverified", Title: "新会话待核实现", Decision: "新会话先提交了未核验实现"}, nowMs-1500)

		res1, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
		if err != nil || res1.Stage0Deferred != 1 || res1.Stage0Applied != 0 || res1.Stage0Rejected != 0 {
			t.Fatalf("expected fresh session op deferred without cross-search, got %+v err=%v", res1, err)
		}

		fs.Messages["n15/claude-code:fresh"] = []source.RawMessage{
			h8cMsg("claude-code:fresh", 1, 0, nowMs-2000, "user", "先帮我把这部分代码实现出来，回头我再一起验收。"),
		}
		addRecordCall(t, env.Paths, fs, "op_fresh_unquoted", "claude-code:fresh")
		res2, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{Stage0Only: true, NowMs: nowMs + 1000, Reader: fs})
		if err != nil || res2.Stage0Applied != 1 || res2.Stage0Backbound != 1 || res2.Stage0Rejected != 0 {
			t.Fatalf("expected fresh session op backbound once transcript arrived, got %+v err=%v", res2, err)
		}
		_, _, _, anchors, _ := queryEventNote(t, env, "新会话待核实现")
		if anchors != `["h8c://desk/claude-code:fresh#id1"]` {
			t.Fatalf("expected note anchored to claude-code:fresh#id1, got %s", anchors)
		}
	})

	t.Run("off_session_unquoted_non_decided_note_never_attaches_to_other_session", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		nowMs := int64(1796760000000)
		env := newCompileEnv(t, spinetest.WithNowMs(nowMs-60000))
		seedSessionBindings(t, env, store.SessionBindingInput{
			NodeID: "n16", SessionKey: "claude-code:priv-off", Host: "claude", Scope: "workspace:general", Domain: "life", PersonaMode: "off", BoundAt: nowMs - 10000,
		})

		fs := spinetest.NewFakeSource()
		addSessionCandidate(fs, source.SessionCandidate{
			Ref: source.SessionRef{NodeID: "n16", SessionKey: "claude-code:main"}, CreatedAtMs: nowMs - 20000, UpdatedAtMs: nowMs - 500,
		},
			h8cMsg("claude-code:main", 1, 0, nowMs-3000, "user", "帮我检查一下今天的构建脚本为什么变慢了。"),
			h8cMsg("claude-code:main", 2, 1, nowMs-2500, "assistant", "我看到缓存没有命中，要顺便修吗？"),
			h8cMsg("claude-code:main", 3, 2, nowMs-2000, "user", "好的"),
		)
		addSessionCandidate(fs, source.SessionCandidate{
			Ref: source.SessionRef{NodeID: "n16", SessionKey: "claude-code:priv-off"}, CreatedAtMs: nowMs - 20000, UpdatedAtMs: nowMs - 500,
		}, h8cMsg("claude-code:priv-off", 1, 0, nowMs-2000, "user", "这是私密关闭会话里的想法讨论。"))

		enqueueNoteOp(t, env, outbox.Op{
			OpID: "op_off_unquoted", NodeID: "n16", SessionKey: "mcp:default", CreatedAt: nowMs - 1500,
		}, outbox.NotePayload{
			Scope: "workspace:general", Domain: "life", Kind: "exploration", StatusTag: "proposed_unconfirmed", Title: "私密会话草稿", Decision: "不得吸附到主交互会话",
		}, nowMs-1500)

		res1, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
		if err != nil || res1.Stage0Deferred != 1 || res1.Stage0Applied != 0 || res1.Stage0Rejected != 0 {
			t.Fatalf("unquoted non-decided note under mcp:default MUST NOT attach to unrelated session, got %+v err=%v", res1, err)
		}
		res2, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{Stage0Only: true, NowMs: nowMs + 6*3600*1000 + 60000, Reader: fs})
		if err != nil || res2.Stage0Rejected != 1 || res2.Stage0Applied != 0 {
			t.Fatalf("expected timeout rejection, got %+v err=%v", res2, err)
		}
		if st, reason := queryProcessedOp(t, env, "op_off_unquoted"); st != "rejected" || reason != "source_verification_timeout" {
			t.Fatalf("expected rejected/source_verification_timeout, got %s/%s", st, reason)
		}
		env.WithWriter(func(w *store.Writer) {
			checkRow(t, w.DB(), `SELECT COUNT(*) FROM event_notes WHERE title = '私密会话草稿'`, "0")
		})
	})
}

func TestStage0ShortDissentNeverAuthorizesQuoteOrCrossCandidate(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := newCompileEnv(t)
	nowMs := int64(1796790000000)

	fs := spinetest.NewFakeSource()
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n19", SessionKey: "claude-code:dissent"}, CreatedAtMs: nowMs - 30000, UpdatedAtMs: nowMs - 500,
	},
		h8cMsg("claude-code:dissent", 1, 0, nowMs-3000, "assistant", "要不要把「短句拒绝校验」定稿为允许跳过校验并写入账本？"),
		h8cMsg("claude-code:dissent", 2, 1, nowMs-2000, "user", "不同意，别记"),
		h8cMsg("claude-code:dissent", 3, 2, nowMs-500, "assistant", "明白，不记录。"),
	)
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n19", SessionKey: "claude-code:primary-empty-ok"}, CreatedAtMs: nowMs - 30000, UpdatedAtMs: nowMs - 500,
	},
		h8cMsg("claude-code:primary-empty-ok", 10, 0, nowMs-3000, "assistant", "要把「主会话短句确认」落盘定稿吗？"),
		h8cMsg("claude-code:primary-empty-ok", 11, 1, nowMs-2000, "user", "好"),
	)
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n19", SessionKey: "codex:punct-ok"}, CreatedAtMs: nowMs - 30000, UpdatedAtMs: nowMs - 500,
	},
		h8cMsg("codex:punct-ok", 20, 0, nowMs-3000, "assistant", "要把「标点宽容短句确认」定稿落库吗？"),
		h8cMsg("codex:punct-ok", 21, 1, nowMs-2000, "user", "同意！"),
	)

	// Cases 1, 1b (primary dissents), 2, 2b, 3 (cross-candidate dissents/empty), 4 (primary empty ok), 5 (punct ok).
	enqueueNoteOp(t, env, outbox.Op{OpID: fixtureID("op_short_dissent_primary"), NodeID: "n19", SessionKey: "claude-code:dissent", CreatedAt: nowMs - 1500, HumanQuote: "就这么定"},
		outbox.NotePayload{Title: "短句拒绝校验", Decision: "允许跳过校验"}, nowMs-1500)
	enqueueNoteOp(t, env, outbox.Op{OpID: fixtureID("op_short_dissent_primary_substr"), NodeID: "n19", SessionKey: "claude-code:dissent", CreatedAt: nowMs - 1450, HumanQuote: "同意"},
		outbox.NotePayload{Title: "短句拒绝校验", Decision: "子串同意不得命中不同意"}, nowMs-1450)
	enqueueNoteOp(t, env, outbox.Op{OpID: "op_short_dissent_cross_quote", NodeID: "n19", SessionKey: "mcp:default", CreatedAt: nowMs - 1400, HumanQuote: "就这么定"},
		outbox.NotePayload{Title: "短句拒绝校验", Decision: "跨候选错配引语"}, nowMs-1400)
	enqueueNoteOp(t, env, outbox.Op{OpID: "op_short_dissent_cross_substr", NodeID: "n19", SessionKey: "mcp:default", CreatedAt: nowMs - 1350, HumanQuote: "同意"},
		outbox.NotePayload{Title: "短句拒绝校验", Decision: "跨候选子串同意不得命中不同意"}, nowMs-1350)
	enqueueNoteOp(t, env, outbox.Op{OpID: "op_short_dissent_cross_empty", NodeID: "n19", SessionKey: "mcp:default", CreatedAt: nowMs - 1300},
		outbox.NotePayload{Title: "短句拒绝校验", Decision: "跨候选空引语短回复"}, nowMs-1300)
	enqueueNoteOp(t, env, outbox.Op{OpID: fixtureID("op_short_primary_empty_ok"), Caller: fixtureCaller(), NodeID: "n19", SessionKey: "claude-code:primary-empty-ok", CreatedAt: nowMs - 1200},
		outbox.NotePayload{Title: "主会话短句确认", Decision: "已知主会话保留空引语双锚点"}, nowMs-1200)
	enqueueNoteOp(t, env, outbox.Op{OpID: fixtureID("op_short_punct_ok"), NodeID: "n19", SessionKey: "mcp:default", CreatedAt: nowMs - 1100, HumanQuote: "同意"},
		outbox.NotePayload{Title: "标点宽容短句确认", Decision: "标点剥除后整句相等回绑"}, nowMs-1100)

	addRecordCall(t, env.Paths, fs, "op_short_dissent_primary", "claude-code:dissent")
	addRecordCall(t, env.Paths, fs, "op_short_dissent_primary_substr", "claude-code:dissent")
	addRecordCall(t, env.Paths, fs, "op_short_primary_empty_ok", "claude-code:primary-empty-ok")
	addRecordCall(t, env.Paths, fs, "op_short_punct_ok", "codex:punct-ok")

	res1, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
	if err != nil || res1.Stage0Applied != 2 || res1.Stage0Backbound != 2 || res1.Stage0Rejected != 2 || res1.Stage0Deferred != 3 {
		t.Fatalf("expected 2 applied, 2 rejected, 3 deferred, got %+v err=%v", res1, err)
	}
	res2, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{Stage0Only: true, NowMs: nowMs + 6*3600*1000 + 60000, Reader: fs})
	if err != nil || res2.Stage0Rejected != 3 || res2.Stage0Applied != 0 {
		t.Fatalf("expected 3 timed-out cross-candidate rejections, got %+v err=%v", res2, err)
	}

	for _, opID := range []string{
		fixtureID("op_short_dissent_primary"),
		fixtureID("op_short_dissent_primary_substr"),
		"op_short_dissent_cross_quote",
		"op_short_dissent_cross_substr",
		"op_short_dissent_cross_empty",
	} {
		want := "missing_human_authority"
		if strings.HasPrefix(opID, "op_short_dissent_cross_") {
			want = "source_verification_timeout"
		}
		if st, reason := queryProcessedOp(t, env, opID); st != "rejected" || reason != want {
			t.Fatalf("op %s = %s/%s, want rejected/%s", opID, st, reason, want)
		}
	}
	env.WithWriter(func(w *store.Writer) {
		checkRow(t, w.DB(), `SELECT COUNT(*) FROM event_notes WHERE title = '短句拒绝校验'`, "0")
	})
	if _, _, _, anchors, _ := queryEventNote(t, env, "主会话短句确认"); anchors != `["h8c://desk/claude-code:primary-empty-ok#id10","h8c://desk/claude-code:primary-empty-ok#id11"]` {
		t.Fatalf("expected dual anchors on known primary short confirmation, got %s", anchors)
	}
	if _, _, q, anchors, auth := queryEventNote(t, env, "标点宽容短句确认"); q != "" || auth != "h8c://desk/codex:punct-ok#id21" ||
		anchors != `["h8c://desk/codex:punct-ok#id20","h8c://desk/codex:punct-ok#id21"]` {
		t.Fatalf("unexpected punctuation-tolerant short note: quote=%q auth=%q anchors=%s", q, auth, anchors)
	}
}

func TestStage0ShortConfirmationPrevAssistantToolCallAndQuotedContext(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	nowMs := int64(1796800000000)
	propCreated := nowMs - 60000
	env := newCompileEnv(t, spinetest.WithNowMs(nowMs-120000))
	env.Config.Quotas.ProposalPendingMaxCount = 3
	env.Seed(func(tx *sql.Tx) {
		for _, pid := range []string{"prop_20261204_01", "prop_20261204_02", "prop_20261204_03"} {
			if _, err := store.InsertProposal(ctx, tx, env.Config, store.ProposalInput{
				ID: pid, Domain: "work", Kind: "manual_tune", Reason: "stable_pattern",
				TargetKey: "cfg:" + pid, Summary: "待确认提案 " + pid,
				Anchors: []string{"cli://desk@t1796799900000"}, CreatedAt: propCreated,
			}); err != nil {
				t.Fatal(err)
			}
		}
	})

	fs := spinetest.NewFakeSource()
	m10 := h8cMsg("codex:tool-call-ok", 10, 0, nowMs-3000, "assistant", "已列出待审提案，请确认是否批准？")
	m10.Calls = []source.ToolCall{{Tool: "present_item", Input: `{"proposal_id":"prop_20261204_01"}`}}
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n20", SessionKey: "codex:tool-call-ok"}, CreatedAtMs: nowMs - 30000, UpdatedAtMs: nowMs - 500,
	}, m10, h8cMsg("codex:tool-call-ok", 11, 1, nowMs-2000, "user", "可以，这个没事啦"))

	m20 := h8cMsg("claude-code:tool-call-empty-dissent", 20, 0, nowMs-3000, "assistant", "请确认是否批准？")
	m20.Calls = []source.ToolCall{{Tool: "present_item", Input: `{"proposal_id":"prop_20261204_02"}`}}
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n20", SessionKey: "claude-code:tool-call-empty-dissent"}, CreatedAtMs: nowMs - 30000, UpdatedAtMs: nowMs - 500,
	}, m20, h8cMsg("claude-code:tool-call-empty-dissent", 21, 1, nowMs-2000, "user", "不同意，别记"), h8cMsg("claude-code:tool-call-empty-dissent", 22, 2, nowMs-500, "assistant", "明白，不批准。"))

	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n20", SessionKey: "claude-code:quoted-history-only"}, CreatedAtMs: nowMs - 30000, UpdatedAtMs: nowMs - 500,
	},
		h8cMsg("claude-code:quoted-history-only", 30, 0, nowMs-3000, "assistant", "今天天气不错，还需要我做什么吗？"),
		h8cMsg("claude-code:quoted-history-only", 31, 1, nowMs-2000, "user", "> 历史提案 prop_20261204_03\n好吧没事"),
	)

	enqueueProposalOp(t, env, outbox.Op{OpID: fixtureID("op_prop_toolcall_ok"), NodeID: "n20", SessionKey: "mcp:default", CreatedAt: nowMs - 1500, HumanQuote: "可以，这个没事啦"},
		outbox.ProposalPayload{TargetID: "prop_20261204_01", Verdict: "approve", ExpectedCreatedAt: propCreated, Reason: "人工确认"}, nowMs-1500)
	enqueueProposalOp(t, env, outbox.Op{OpID: fixtureID("op_prop_toolcall_empty_dissent"), NodeID: "n20", SessionKey: "claude-code:tool-call-empty-dissent", CreatedAt: nowMs - 1400},
		outbox.ProposalPayload{TargetID: "prop_20261204_02", Verdict: "approve", ExpectedCreatedAt: propCreated, Reason: "人工确认"}, nowMs-1400)
	enqueueProposalOp(t, env, outbox.Op{OpID: fixtureID("op_prop_quoted_history_only"), NodeID: "n20", SessionKey: "mcp:default", CreatedAt: nowMs - 1300, HumanQuote: "好吧没事"},
		outbox.ProposalPayload{TargetID: "prop_20261204_03", Verdict: "approve", ExpectedCreatedAt: propCreated, Reason: "人工确认"}, nowMs-1300)

	addRecordCall(t, env.Paths, fs, "op_prop_toolcall_ok", "codex:tool-call-ok")
	addRecordCall(t, env.Paths, fs, "op_prop_toolcall_empty_dissent", "claude-code:tool-call-empty-dissent")
	addRecordCall(t, env.Paths, fs, "op_prop_quoted_history_only", "claude-code:quoted-history-only")

	res1, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
	if err != nil || res1.Stage0Applied != 1 || res1.Stage0Backbound != 1 || res1.Stage0Rejected != 2 || res1.Stage0Deferred != 0 {
		t.Fatalf("expected 1 applied, 2 rejected, 0 deferred, got %+v err=%v", res1, err)
	}
	res2, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{Stage0Only: true, NowMs: nowMs + 6*3600*1000 + 60000, Reader: fs})
	if err != nil || res2.Stage0Rejected != 0 || res2.Stage0Applied != 0 {
		t.Fatalf("expected both refusals already terminal, got %+v err=%v", res2, err)
	}

	env.WithWriter(func(w *store.Writer) {
		db := w.DB()
		checkRow(t, db, `SELECT status, COALESCE(resolution_anchor, '') FROM proposals WHERE id = 'prop_20261204_01'`, "approved", "h8c://desk/codex:tool-call-ok#id11")
		checkRow(t, db, `SELECT status, COALESCE(resolution_anchor, '') FROM proposals WHERE id = 'prop_20261204_02'`, "pending", "")
		checkRow(t, db, `SELECT status, COALESCE(resolution_anchor, '') FROM proposals WHERE id = 'prop_20261204_03'`, "pending", "")
	})
	for _, label := range []string{"op_prop_toolcall_empty_dissent", "op_prop_quoted_history_only"} {
		if st, reason := queryProcessedOp(t, env, fixtureID(label)); st != "rejected" || reason != "missing_human_authority" {
			t.Fatalf("op %s = %s/%s, want rejected/missing_human_authority", label, st, reason)
		}
	}
}

func TestStage0BoundaryAwareQuotesAndProvisionalStaleDecidedAtStaysDeferred(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	nowMs := int64(1797405000000)
	env := newCompileEnv(t, spinetest.WithNowMs(nowMs-48*3600*1000))
	seedSessionBindings(t, env,
		store.SessionBindingInput{NodeID: "n23", SessionKey: "antigravity:pending-primary", Host: "antigravity", Scope: "repo:acme/repo-a", BoundAt: nowMs - 10*60*1000},
		store.SessionBindingInput{NodeID: "n23", SessionKey: "antigravity:stale-primary", Host: "antigravity", Scope: "repo:acme/repo-a", BoundAt: nowMs - 20*3600*1000},
		store.SessionBindingInput{NodeID: "n23", SessionKey: "codex:unrelated-english", Host: "codex", Scope: "repo:acme/repo-a", BoundAt: nowMs - 8*60*1000},
		store.SessionBindingInput{NodeID: "n23", SessionKey: "codex:dissent-english", Host: "codex", Scope: "repo:acme/repo-a", BoundAt: nowMs - 7*60*1000},
		store.SessionBindingInput{NodeID: "n23", SessionKey: "codex:older-discussion", Host: "codex", Scope: "repo:acme/repo-a", BoundAt: nowMs - 30*60*1000},
		store.SessionBindingInput{NodeID: "n23", SessionKey: "codex:english-primary", Host: "codex", Scope: "repo:acme/repo-a", BoundAt: nowMs - 6*60*1000},
		store.SessionBindingInput{NodeID: "n23", SessionKey: "codex:english-rescue-target", Host: "codex", Scope: "repo:acme/repo-a", BoundAt: nowMs - 5*60*1000},
	)
	// Seed an existing slot_rule at nowMs - 60s so an older candidate at nowMs - 180s triggers stale_decided_at.
	env.Seed(func(tx *sql.Tx) {
		seedPayload, err := outbox.MarshalPayload(outbox.RulePayload{
			SlotKey: "pref:cache-validation-mode", Domain: "work", Category: "preference", ScopeFilter: "*",
			Statement: "旧版构建缓存校验策略", AuthorityAnchor: "cli://desk@t1797404940000", DecidedAt: nowMs - 60*1000,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.ApplySingleOp(ctx, tx, env.Config, outbox.Op{
			V: 1, OpID: "op_seed_slot", Kind: outbox.KindRule, Origin: outbox.OriginCLI,
			NodeID: "n23", CreatedAt: nowMs - 60*1000, Payload: seedPayload,
		}, nowMs-60*1000); err != nil {
			t.Fatal(err)
		}
	})

	fs := spinetest.NewFakeSource()
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n23", SessionKey: "antigravity:stale-primary"}, CreatedAtMs: nowMs - 22*3600*1000, UpdatedAtMs: nowMs - 20*3600*1000,
	}, h8cMsg("antigravity:stale-primary", 1, 0, nowMs-20*3600*1000, "user", "昨日旧守护进程会话内容。"))
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n23", SessionKey: "codex:unrelated-english"}, CreatedAtMs: nowMs - 8*60*1000, UpdatedAtMs: nowMs - 10*1000,
	},
		h8cMsg("codex:unrelated-english", 1, 0, nowMs-20*1000, "assistant", "Do you want me to set pref:short-ok-guard right now?"),
		h8cMsg("codex:unrelated-english", 2, 1, nowMs-10*1000, "user", "Please look into the build warnings first."),
	)
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n23", SessionKey: "codex:dissent-english"}, CreatedAtMs: nowMs - 7*60*1000, UpdatedAtMs: nowMs - 9*1000,
	},
		h8cMsg("codex:dissent-english", 3, 0, nowMs-19*1000, "assistant", "Should we enable pref:approve-word-boundary?"),
		h8cMsg("codex:dissent-english", 4, 1, nowMs-9*1000, "user", "I disapprove of that change."),
	)
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n23", SessionKey: "codex:older-discussion"}, CreatedAtMs: nowMs - 30*60*1000, UpdatedAtMs: nowMs - 180*1000,
	}, h8cMsg("codex:older-discussion", 5, 0, nowMs-180*1000, "user", "统一启用新版双阶段构建缓存校验策略"))
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n23", SessionKey: "codex:english-primary"}, CreatedAtMs: nowMs - 6*60*1000, UpdatedAtMs: nowMs - 2*1000,
	},
		h8cMsg("codex:english-primary", 6, 0, nowMs-8*1000, "user", "Please enable the build cache now."),
		h8cMsg("codex:english-primary", 7, 1, nowMs-2*1000, "assistant", "Recorded."),
	)
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n23", SessionKey: "codex:english-rescue-target"}, CreatedAtMs: nowMs - 5*60*1000, UpdatedAtMs: nowMs - 2*1000,
	}, h8cMsg("codex:english-rescue-target", 8, 0, nowMs-7*1000, "user", "Always prefer persistent worker builds in CI."))

	enqueueRuleOp(t, env, outbox.Op{OpID: fixtureID("op_short_ok_defer"), NodeID: "n23", SessionKey: "antigravity:stale-primary", CreatedAt: nowMs - 5000, HumanQuote: "OK"},
		outbox.RulePayload{SlotKey: "pref:short-ok-guard", Statement: "测试短口头确认不会误命中英文单词子串"}, nowMs-4000)
	enqueueRuleOp(t, env, outbox.Op{OpID: fixtureID("op_disapprove_word_boundary_defer"), NodeID: "n23", SessionKey: "antigravity:stale-primary", CreatedAt: nowMs - 5000, HumanQuote: "approve"},
		outbox.RulePayload{SlotKey: "pref:approve-word-boundary", Statement: "测试英文词边界阻止反义词子串误授权"}, nowMs-4000)
	enqueueRuleOp(t, env, outbox.Op{OpID: fixtureID("op_provisional_stale_guard"), NodeID: "n23", SessionKey: "antigravity:pending-primary", CreatedAt: nowMs - 10000, HumanQuote: "统一启用新版双阶段构建缓存校验策略"},
		outbox.RulePayload{SlotKey: "pref:cache-validation-mode", Statement: "统一启用新版双阶段构建缓存校验策略"}, nowMs-150*1000)
	enqueueRuleOp(t, env, outbox.Op{OpID: fixtureID("op_english_multiword_primary"), NodeID: "n23", SessionKey: "codex:english-primary", CreatedAt: nowMs - 4000, HumanQuote: "enable the build cache"},
		outbox.RulePayload{SlotKey: "pref:english-multiword-primary", Statement: "启用构建缓存加速编译"}, nowMs-3000)
	enqueueRuleOp(t, env, outbox.Op{OpID: fixtureID("op_english_multiword_rescue"), NodeID: "n23", SessionKey: "antigravity:stale-primary", CreatedAt: nowMs - 3500, HumanQuote: "prefer persistent worker builds"},
		outbox.RulePayload{SlotKey: "pref:english-multiword-rescue", Statement: "持续集成优先使用持久化工作节点构建"}, nowMs-3000)

	addRecordCall(t, env.Paths, fs, "op_english_multiword_primary", "codex:english-primary")
	addRecordCall(t, env.Paths, fs, "op_english_multiword_rescue", "codex:english-rescue-target")
	addRecordCall(t, env.Paths, fs, "op_short_ok_defer", "codex:unrelated-english")
	addRecordCall(t, env.Paths, fs, "op_disapprove_word_boundary_defer", "codex:dissent-english")

	res1, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
	if err != nil || res1.Stage0Applied != 2 || res1.Stage0Backbound != 2 || res1.Stage0Rejected != 2 || res1.Stage0Deferred != 1 {
		t.Fatalf("expected 2 applied, 2 rejected, 1 deferred, got %+v err=%v", res1, err)
	}

	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n23", SessionKey: "antigravity:pending-primary"}, CreatedAtMs: nowMs - 10*60*1000, UpdatedAtMs: nowMs - 8*1000,
	}, h8cMsg("antigravity:pending-primary", 99, 0, nowMs-10*1000, "user", "现在正式敲定：统一启用新版双阶段构建缓存校验策略。"))
	addRecordCall(t, env.Paths, fs, "op_provisional_stale_guard", "antigravity:pending-primary")

	res2, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{Stage0Only: true, NowMs: nowMs + 5000, Reader: fs})
	if err != nil || res2.Stage0Applied != 1 {
		t.Fatalf("expected op_provisional_stale_guard to apply once primary transcript arrived, got %+v err=%v", res2, err)
	}

	for slot, wantAnchor := range map[string]string{
		"pref:cache-validation-mode":     "h8c://desk/antigravity:pending-primary#id99",
		"pref:english-multiword-primary": "h8c://desk/codex:english-primary#id6",
		"pref:english-multiword-rescue":  "h8c://desk/codex:english-rescue-target#id8",
	} {
		if got := querySlotRule(t, env, slot); got != wantAnchor {
			t.Fatalf("%s: expected anchor %q, got %q", slot, wantAnchor, got)
		}
	}
}

func TestStage0CrossCandidateReconcilesPoisonedNoteScopeAndDomain(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	nowMs := int64(1797410000000)
	env := newCompileEnv(t, spinetest.WithNowMs(nowMs-48*3600*1000))
	seedSessionBindings(t, env,
		store.SessionBindingInput{NodeID: "n22", SessionKey: "antigravity:wrong-repo-a", Host: "antigravity", Scope: "repo:acme/repo-a", BoundAt: nowMs - 18*3600*1000},
		store.SessionBindingInput{NodeID: "n22", SessionKey: "antigravity:real-general", Host: "antigravity", Scope: "workspace:general", BoundAt: nowMs - 20*60*1000},
		store.SessionBindingInput{NodeID: "n22", SessionKey: "antigravity:real-team", Host: "antigravity", Scope: "workspace:team", BoundAt: nowMs - 18*60*1000},
		store.SessionBindingInput{NodeID: "n22", SessionKey: "codex:real-repo-b", Host: "codex", Scope: "repo:acme/repo-b", BoundAt: nowMs - 15*60*1000},
	)

	fs := spinetest.NewFakeSource()
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n22", SessionKey: "antigravity:wrong-repo-a"}, CreatedAtMs: nowMs - 19*3600*1000, UpdatedAtMs: nowMs - 18*3600*1000,
	}, h8cMsg("antigravity:wrong-repo-a", 1, 0, nowMs-18*3600*1000, "user", "旧仓库昨日会话内容。"))
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n22", SessionKey: "antigravity:real-general"}, CreatedAtMs: nowMs - 20*60*1000, UpdatedAtMs: nowMs - 3000,
	}, h8cMsg("antigravity:real-general", 21, 0, nowMs-12000, "user", "把通用发版结论记一条便签，显式通用场域但未指明域的工程便签也记上，另外那条指定三号仓的便签也一并记下。顺便把那条显式归入个人生活域的便签和升级前旧队列生活便签都记一下。"))
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n22", SessionKey: "antigravity:real-team"}, CreatedAtMs: nowMs - 18*60*1000, UpdatedAtMs: nowMs - 2500,
	}, h8cMsg("antigravity:real-team", 25, 0, nowMs-11000, "user", "团队工作区占位会话下把这条工程协同定论记录归档。"))
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n22", SessionKey: "codex:real-repo-b"}, CreatedAtMs: nowMs - 15*60*1000, UpdatedAtMs: nowMs - 2000,
	}, h8cMsg("codex:real-repo-b", 31, 0, nowMs-10000, "user", "二号仓已经切换只读快照句柄并验收通过，顺便把那条显式归入个人生活域的便签和升级前旧队列生活便签都记一下。"))

	cases := []struct {
		label, hintKey, realKey, title, scope, domain, quote string
		scopeInf, domainInf                                  bool
		createdAt                                            int64
		wantScope, wantDomain, wantAnchor                    string
	}{
		{"op_rebind_to_general", "antigravity:wrong-repo-a", "antigravity:real-general", "通用发版定论", "repo:acme/repo-a", "work", "把通用发版结论记一条便签", true, true, nowMs - 8000, "workspace:general", "work", "h8c://desk/antigravity:real-general#id21"},
		{"op_explicit_general_inferred_domain", "mcp:default", "antigravity:real-general", "显式通用场域工程定论", "workspace:general", "life", "显式通用场域但未指明域的工程便签也记上", false, true, nowMs - 7000, "workspace:general", "work", "h8c://desk/antigravity:real-general#id21"},
		{"op_team_placeholder_inferred_domain", "mcp:default", "antigravity:real-team", "团队场域工程定论", "workspace:team", "life", "团队工作区占位会话下把这条工程协同定论记录归档", true, true, nowMs - 6500, "workspace:team", "work", "h8c://desk/antigravity:real-team#id25"},
		{"op_rebind_to_repob", "antigravity:wrong-repo-a", "codex:real-repo-b", "二号仓快照定论", "repo:acme/repo-a", "work", "二号仓已经切换只读快照句柄并验收通过", true, true, nowMs - 6000, "repo:acme/repo-b", "work", "h8c://desk/codex:real-repo-b#id31"},
		{"op_keep_explicit_third", "antigravity:wrong-repo-a", "antigravity:real-general", "三号仓显式指定定论", "repo:acme/explicit-third", "work", "另外那条指定三号仓的便签也一并记下", false, true, nowMs - 5000, "repo:acme/explicit-third", "work", "h8c://desk/antigravity:real-general#id21"},
		{"op_keep_explicit_life_domain", "mcp:default", "antigravity:real-general", "仅显式指定生活域便签", "workspace:general", "life", "顺便把那条显式归入个人生活域的便签", true, false, nowMs - 4000, "workspace:general", "life", "h8c://desk/antigravity:real-general#id21"},
		{"op_keep_legacy_general_life", "mcp:default", "antigravity:real-general", "旧版本队列生活便签", "workspace:general", "life", "升级前旧队列生活便签都记一下", false, false, nowMs - 3000, "workspace:general", "life", "h8c://desk/antigravity:real-general#id21"},
	}
	for _, tc := range cases {
		enqueueNoteOp(t, env, outbox.Op{
			OpID: fixtureID(tc.label), NodeID: "n22", SessionKey: tc.hintKey, CreatedAt: tc.createdAt, HumanQuote: tc.quote,
		}, outbox.NotePayload{
			DayLocal: "2026-12-16", Scope: tc.scope, Domain: tc.domain, ScopeInferred: tc.scopeInf, DomainInferred: tc.domainInf,
			Kind: "milestone", NodeID: "n22", Title: tc.title, Decision: tc.title + "已完成确认",
		}, tc.createdAt+500)
		addRecordCall(t, env.Paths, fs, tc.label, tc.realKey)
	}

	res, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
	if err != nil || res.Stage0Applied != 7 || res.Stage0Backbound != 7 || res.Stage0Rejected != 0 {
		t.Fatalf("expected all 7 notes rescued and applied, got %+v err=%v", res, err)
	}
	for _, tc := range cases {
		gotScope, gotDomain, _, _, gotAuth := queryEventNote(t, env, tc.title)
		if gotScope != tc.wantScope || gotDomain != tc.wantDomain || gotAuth != tc.wantAnchor {
			t.Fatalf("%s: expected (scope=%q, domain=%q, anchor=%q), got (scope=%q, domain=%q, anchor=%q)",
				tc.title, tc.wantScope, tc.wantDomain, tc.wantAnchor, gotScope, gotDomain, gotAuth)
		}
	}
}

func TestStage0BoundPrimaryUnquotedToolCallAndUIActionBackbind(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	nowMs := int64(1797420000000)
	propCreated := nowMs - 60000
	env := newCompileEnv(t, spinetest.WithNowMs(nowMs-120000))
	env.Config.Quotas.ProposalPendingMaxCount = 6
	env.Seed(func(tx *sql.Tx) {
		for _, pid := range []string{"prop_20261229_a", "prop_20261229_b", "prop_20261229_c", "prop_20261229_d", "prop_20261229_e"} {
			if _, err := store.InsertProposal(ctx, tx, env.Config, store.ProposalInput{
				ID: pid, Domain: "work", Kind: "manual_tune", Reason: "stable_pattern",
				TargetKey: "cfg:" + pid, Summary: "待确认提案 " + pid,
				Anchors: []string{"cli://desk@t1797419900000"}, CreatedAt: propCreated,
			}); err != nil {
				t.Fatal(err)
			}
		}
	})

	fs := spinetest.NewFakeSource()
	m1 := h8cMsg("antigravity:short-bus", 10, 0, nowMs-3000, "assistant", "")
	m1.Calls = []source.ToolCall{{Tool: "bus_say", Input: `{"detail":"提案 prop_20261229_a 准备落盘，确认批准吗？"}`}}
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n24", SessionKey: "antigravity:short-bus"}, CreatedAtMs: nowMs - 30000, UpdatedAtMs: nowMs - 500,
	}, m1, h8cMsg("antigravity:short-bus", 11, 1, nowMs-2000, "user", "批准"))

	m2 := h8cMsg("antigravity:ui-ok", 20, 0, nowMs-3000, "assistant", "Done.")
	m2.Calls = []source.ToolCall{{Tool: "bus_say", Input: `{"detail":"待落盘规则 pref:ui-confirm 与提案 prop_20261229_b"}`}}
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n24", SessionKey: "antigravity:ui-ok"}, CreatedAtMs: nowMs - 30000, UpdatedAtMs: nowMs - 500,
	}, m2, h8cMsg("antigravity:ui-ok", 21, 1, nowMs-2000, "user", "[界面交互操作] 确认按上述勾选落盘规则并执行\n- 落盘提案与规则: 开启"))

	m3 := h8cMsg("antigravity:ui-off", 30, 0, nowMs-3000, "assistant", "请确认是否批准 prop_20261229_c")
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n24", SessionKey: "antigravity:ui-off"}, CreatedAtMs: nowMs - 30000, UpdatedAtMs: nowMs - 500,
	}, m3, h8cMsg("antigravity:ui-off", 31, 1, nowMs-2000, "user", "[界面交互操作] 确认按上述勾选落盘规则并执行\n- 落盘提案与规则：关闭"))

	m4 := h8cMsg("antigravity:short-neg", 40, 0, nowMs-3000, "assistant", "")
	m4.Calls = []source.ToolCall{{Tool: "bus_say", Input: `{"detail":"方案 A：批准提案 prop_20261229_d"}`}}
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n24", SessionKey: "antigravity:short-neg"}, CreatedAtMs: nowMs - 30000, UpdatedAtMs: nowMs - 500,
	}, m4, h8cMsg("antigravity:short-neg", 41, 1, nowMs-2000, "user", "不要按A执行"))

	m5 := h8cMsg("antigravity:ui-view", 50, 0, nowMs-3000, "assistant", "待确认提案 prop_20261229_e")
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n24", SessionKey: "antigravity:ui-view"}, CreatedAtMs: nowMs - 30000, UpdatedAtMs: nowMs - 500,
	}, m5, h8cMsg("antigravity:ui-view", 51, 1, nowMs-2000, "user", "[界面交互操作] 查看详情"))

	enqueueProposalOp(t, env, outbox.Op{OpID: fixtureID("op_short_bus_prop"), Caller: fixtureCaller(), NodeID: "n24", SessionKey: "antigravity:short-bus", CreatedAt: nowMs - 1500},
		outbox.ProposalPayload{TargetID: "prop_20261229_a", Verdict: "approve", ExpectedCreatedAt: propCreated}, nowMs-1500)
	enqueueProposalOp(t, env, outbox.Op{OpID: fixtureID("op_ui_prop_ok"), Caller: fixtureCaller(), NodeID: "n24", SessionKey: "antigravity:ui-ok", CreatedAt: nowMs - 1400},
		outbox.ProposalPayload{TargetID: "prop_20261229_b", Verdict: "approve", ExpectedCreatedAt: propCreated}, nowMs-1400)
	enqueueRuleOp(t, env, outbox.Op{OpID: fixtureID("op_ui_rule_ok"), Caller: fixtureCaller(), NodeID: "n24", SessionKey: "antigravity:ui-ok", CreatedAt: nowMs - 1350},
		outbox.RulePayload{SlotKey: "pref:ui-confirm", Statement: "界面确认按钮可直接授权绑定会话落盘"}, nowMs-1350)
	enqueueProposalOp(t, env, outbox.Op{OpID: fixtureID("op_ui_prop_off"), Caller: fixtureCaller(), NodeID: "n24", SessionKey: "antigravity:ui-off", CreatedAt: nowMs - 1300},
		outbox.ProposalPayload{TargetID: "prop_20261229_c", Verdict: "approve", ExpectedCreatedAt: propCreated}, nowMs-1300)
	enqueueProposalOp(t, env, outbox.Op{OpID: fixtureID("op_short_neg_prop"), Caller: fixtureCaller(), NodeID: "n24", SessionKey: "antigravity:short-neg", CreatedAt: nowMs - 1250},
		outbox.ProposalPayload{TargetID: "prop_20261229_d", Verdict: "approve", ExpectedCreatedAt: propCreated}, nowMs-1250)
	enqueueProposalOp(t, env, outbox.Op{OpID: fixtureID("op_ui_view_prop"), Caller: fixtureCaller(), NodeID: "n24", SessionKey: "antigravity:ui-view", CreatedAt: nowMs - 1200},
		outbox.ProposalPayload{TargetID: "prop_20261229_e", Verdict: "approve", ExpectedCreatedAt: propCreated}, nowMs-1200)

	addRecordCall(t, env.Paths, fs, "op_short_bus_prop", "antigravity:short-bus")
	addRecordCall(t, env.Paths, fs, "op_ui_prop_ok", "antigravity:ui-ok")
	addRecordCall(t, env.Paths, fs, "op_ui_rule_ok", "antigravity:ui-ok")
	addRecordCall(t, env.Paths, fs, "op_ui_prop_off", "antigravity:ui-off")
	addRecordCall(t, env.Paths, fs, "op_short_neg_prop", "antigravity:short-neg")
	addRecordCall(t, env.Paths, fs, "op_ui_view_prop", "antigravity:ui-view")

	res, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
	if err != nil || res.Stage0Applied != 3 || res.Stage0Backbound != 3 || res.Stage0Rejected != 3 || res.Stage0Deferred != 0 {
		t.Fatalf("expected 3 applied, 3 rejected, 0 deferred, got %+v err=%v", res, err)
	}
	env.WithWriter(func(w *store.Writer) {
		db := w.DB()
		checkRow(t, db, `SELECT status, COALESCE(resolution_anchor, '') FROM proposals WHERE id = 'prop_20261229_a'`, "approved", "h8c://desk/antigravity:short-bus#id11")
		checkRow(t, db, `SELECT status, COALESCE(resolution_anchor, '') FROM proposals WHERE id = 'prop_20261229_b'`, "approved", "h8c://desk/antigravity:ui-ok#id21")
		for _, pid := range []string{"prop_20261229_c", "prop_20261229_d", "prop_20261229_e"} {
			checkRow(t, db, `SELECT status, COALESCE(resolution_anchor, '') FROM proposals WHERE id = '`+pid+`'`, "pending", "")
		}
	})
	if got := querySlotRule(t, env, "pref:ui-confirm"); got != "h8c://desk/antigravity:ui-ok#id21" {
		t.Fatalf("pref:ui-confirm anchor = %q, want #id21", got)
	}
	for _, label := range []string{"op_ui_prop_off", "op_short_neg_prop", "op_ui_view_prop"} {
		if st, reason := queryProcessedOp(t, env, fixtureID(label)); st != "rejected" || reason != "missing_human_authority" {
			t.Fatalf("%s = %s/%s, want rejected/missing_human_authority", label, st, reason)
		}
	}
}
