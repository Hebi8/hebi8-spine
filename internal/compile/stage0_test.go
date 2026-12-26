package compile_test

import (
	"database/sql"
	"fmt"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/compile"
	"github.com/Hebi8/hebi8-spine/internal/envelope"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/source"
	"github.com/Hebi8/hebi8-spine/internal/spinetest"
	"github.com/Hebi8/hebi8-spine/internal/store"
)

func TestStage0CLIOpsLateSessionBindAndMCPBackbind(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	nowMs := int64(1796400000000)
	env := newCompileEnv(t, spinetest.WithRoot("从真实碰撞中沉淀判断。"), spinetest.WithNowMs(nowMs-10000))

	var reboundNoteID, offNoteID string
	env.Seed(func(tx *sql.Tx) {
		execSeed(t, tx, `
INSERT INTO episodes (source_id, node_id, session_key, first_seq, last_seq, first_msg_id, last_msg_id, last_msg_time, content_rev, prefix_hash, scope, domain, mode, status, retry_count, tool_calls, has_human_redirect, occurred_at, updated_at)
VALUES
  ('h8c', 'node01', 'claude-code:rebind-work', 0, 1, 1, 2, ?, 1, 'h1', 'workspace:general', 'life', 'interactive', 'compiled', 0, 0, 0, ?, ?),
  ('h8c', 'node01', 'claude-code:rebind-off', 0, 1, 1, 2, ?, 1, 'h2', 'workspace:general', 'life', 'interactive', 'compiled', 0, 0, 0, ?, ?);`,
			nowMs-5000, nowMs-5000, nowMs-5000, nowMs-5000, nowMs-5000, nowMs-5000)
		var err error
		reboundNoteID, err = store.InsertEventNote(ctx, tx, env.Config, store.EventNoteInput{
			OccurredAt: nowMs - 5000, Scope: "workspace:general", Domain: "life", Kind: "decision",
			StatusTag: "decided", ActorKind: "human", Title: "兜底域旧便签", Decision: "将在绑定后撤回",
			Anchors: []string{"h8c://desk/claude-code:rebind-work#id1"}, AuthorityAnchor: "h8c://desk/claude-code:rebind-work#id1",
		})
		if err != nil {
			t.Fatal(err)
		}
		offNoteID, err = store.InsertEventNote(ctx, tx, env.Config, store.EventNoteInput{
			OccurredAt: nowMs - 5000, Scope: "workspace:general", Domain: "life", Kind: "decision",
			StatusTag: "decided", ActorKind: "human", Title: "私密敏感内容XYZ", Decision: "绝不可留存明文XYZ",
			Anchors: []string{"h8c://desk/claude-code:rebind-off#id1"}, AuthorityAnchor: "h8c://desk/claude-code:rebind-off#id1",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertOpenWork(ctx, tx, env.Config, store.OpenWorkInput{
			WorkKey: "wk:rebind", Scope: "workspace:general", Domain: "life", NodeID: "desk",
			Actor: "human", Summary: "交接项", Anchor: "h8c://desk/claude-code:rebind-work#id2", UpdatedAt: nowMs - 4000, Status: "open",
		}); err != nil {
			t.Fatal(err)
		}
	})

	fs := spinetest.NewFakeSource()
	fs.Messages["node01/claude-code:mcp-quote"] = []source.RawMessage{
		h8cMsg("claude-code:mcp-quote", 1, 0, nowMs-2000, "user", "以后未经我明确确认绝对禁止强制推送远端分支，记成红线规则。"),
		h8cMsg("claude-code:mcp-quote", 2, 1, nowMs-1000, "assistant", "已记录红线规则。"),
	}
	fs.Messages["node01/claude-code:mcp-short"] = []source.RawMessage{
		h8cMsg("claude-code:mcp-short", 10, 0, nowMs-3000, "assistant", "我建议将决策「双锚点回绑方案」定稿为采用严格单写者模式，确认吗？"),
		h8cMsg("claude-code:mcp-short", 11, 1, nowMs-2000, "user", "同意"),
	}
	fs.Messages["node01/claude-code:mcp-unauth"] = []source.RawMessage{
		h8cMsg("claude-code:mcp-unauth", 20, 0, nowMs-3000, "user", "继续跑一下构建脚本吧"),
		h8cMsg("claude-code:mcp-unauth", 21, 1, nowMs-500, "assistant", "好的，顺便我擅自改了条红线。"),
	}

	// CLI rule op + late session_bind (work/repo and off).
	enqueueRuleOp(t, env, outbox.Op{OpID: "op_cli_1", Origin: outbox.OriginCLI, NodeID: "node01", CreatedAt: nowMs - 1000}, outbox.RulePayload{
		SlotKey: "pref:cli-fast", Category: "preference", Statement: "CLI 直写偏好立即生效", AuthorityAnchor: "cli://desk@t1796399999000",
	}, nowMs-1000)
	enqueueBindOp(t, env, "bind_work_1", outbox.SessionBindPayload{
		NodeID: "node01", SessionKey: "claude-code:rebind-work", Host: "claude", Scope: "repo:acme/sync-bus", Domain: "work", PersonaMode: "interactive", BoundAt: nowMs - 900,
	}, nowMs-900)
	enqueueBindOp(t, env, "bind_off_1", outbox.SessionBindPayload{
		NodeID: "node01", SessionKey: "claude-code:rebind-off", Host: "claude", Scope: "workspace:general", Domain: "life", PersonaMode: "off", BoundAt: nowMs - 800,
	}, nowMs-800)

	// MCP ops: >=12-rune quote, <12-rune short confirm, unauthorized, and >6h expired.
	enqueueRuleOp(t, env, outbox.Op{
		OpID: fixtureID("op_mcp_quote"), NodeID: "node01", SessionKey: "claude-code:mcp-quote", CreatedAt: nowMs - 1500, HumanQuote: "绝对禁止强制推送远端分支",
	}, outbox.RulePayload{SlotKey: "rl:no-force-push", Category: "redline", Statement: "未经明确确认禁止强推远端分支"}, nowMs-1500)
	enqueueNoteOp(t, env, outbox.Op{
		OpID: fixtureID("op_mcp_short"), NodeID: "node01", SessionKey: "claude-code:mcp-short", CreatedAt: nowMs - 1500, HumanQuote: "同意",
	}, outbox.NotePayload{Title: "双锚点回绑方案", Decision: "采用严格单写者模式"}, nowMs-1500)
	enqueueRuleOp(t, env, outbox.Op{
		OpID: fixtureID("op_mcp_unauth"), NodeID: "node01", SessionKey: "claude-code:mcp-unauth", CreatedAt: nowMs - 1000, HumanQuote: "我批准这条红线",
	}, outbox.RulePayload{SlotKey: "rl:rogue-rule", Category: "redline", Statement: "未经授权擅自添加规则"}, nowMs-1000)
	enqueueRuleOp(t, env, outbox.Op{
		OpID: "op_mcp_expired", NodeID: "node01", SessionKey: "claude-code:missing", CreatedAt: nowMs - 7*3600*1000, HumanQuote: "确认",
	}, outbox.RulePayload{SlotKey: "rl:expired-rule", Category: "redline", Statement: "超六小时无原片规则"}, nowMs-7*3600*1000)

	addRecordCall(t, env.Paths, fs, "op_mcp_quote", "claude-code:mcp-quote")
	addRecordCall(t, env.Paths, fs, "op_mcp_short", "claude-code:mcp-short")
	addRecordCall(t, env.Paths, fs, "op_mcp_unauth", "claude-code:mcp-unauth")

	res, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
	if err != nil {
		t.Fatalf("compile Stage0Only: %v", err)
	}
	if res.Stage0Applied != 5 || res.Stage0Rejected != 2 || res.Stage0Backbound != 2 || res.Stage0Rebound != 2 || !res.SnapshotExported {
		t.Fatalf("unexpected stage0 result: %+v", res)
	}

	env.WithWriter(func(w *store.Writer) {
		db := w.DB()
		checkRow(t, db, fmt.Sprintf(`SELECT retracted, retracted_reason FROM event_notes WHERE id = '%s'`, reboundNoteID), "1", "session_rebound")
		checkRow(t, db, `SELECT scope, domain FROM open_works WHERE work_key = 'wk:rebind'`, "repo:acme/sync-bus", "work")
		checkRow(t, db, `SELECT COUNT(*) FROM episodes WHERE session_key = 'claude-code:rebind-work'`, "0")
		checkRow(t, db, fmt.Sprintf(`SELECT redacted, title FROM event_notes WHERE id = '%s'`, offNoteID), "1", "[redacted]")
		checkRow(t, db, `SELECT mode, status FROM episodes WHERE session_key = 'claude-code:rebind-off'`, "off", "skipped_quiet")
	})

	if got := querySlotRule(t, env, "rl:no-force-push"); got != "h8c://desk/claude-code:mcp-quote#id1" {
		t.Fatalf("expected backbound rule anchor #id1, got %q", got)
	}
	_, _, noteQuote, noteAnchors, noteAuth := queryEventNote(t, env, "双锚点回绑方案")
	if noteQuote != "" || noteAuth != "h8c://desk/claude-code:mcp-short#id11" ||
		noteAnchors != `["h8c://desk/claude-code:mcp-short#id10","h8c://desk/claude-code:mcp-short#id11"]` {
		t.Fatalf("unexpected short backbound note: quote=%q auth=%q anchors=%s", noteQuote, noteAuth, noteAnchors)
	}

	for opID, wantReason := range map[string]string{
		fixtureID("op_mcp_unauth"): "missing_human_authority",
		"op_mcp_expired":           "source_verification_timeout",
	} {
		if st, reason := queryProcessedOp(t, env, opID); st != "rejected" || reason != wantReason {
			t.Fatalf("expected %s rejected/%s, got %s/%s", opID, wantReason, st, reason)
		}
	}
}

func TestStage0MCPBackbindRejectsEmptyQuoteOnLongHumanTurn(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := newCompileEnv(t)
	nowMs := int64(1796600000000)

	fs := spinetest.NewFakeSource()
	fs.Messages["nb4/claude-code:mcp-long-empty"] = []source.RawMessage{
		h8cMsg("claude-code:mcp-long-empty", 1, 0, nowMs-3000, "assistant", "我准备顺便加上规则 rl:no-auto-merge 限制自动合并。"),
		h8cMsg("claude-code:mcp-long-empty", 2, 1, nowMs-2000, "user", "先别管那个，帮我查一下今天的构建日志为什么超时了。"),
		h8cMsg("claude-code:mcp-long-empty", 3, 2, nowMs-500, "assistant", "好的我去查构建日志。"),
	}

	enqueueRuleOp(t, env, outbox.Op{
		OpID: fixtureID("op_mcp_empty_quote_long"), NodeID: "nb4", SessionKey: "claude-code:mcp-long-empty", CreatedAt: nowMs - 1000,
	}, outbox.RulePayload{SlotKey: "rl:no-auto-merge", Category: "redline", Statement: "禁止自动合并"}, nowMs-1000)

	addRecordCall(t, env.Paths, fs, "op_mcp_empty_quote_long", "claude-code:mcp-long-empty")
	res, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
	if err != nil {
		t.Fatalf("stage0: %v", err)
	}
	if res.Stage0Rejected != 1 || res.Stage0Applied != 0 {
		t.Fatalf("expected MCP rule with empty human_quote on >=12-rune turn rejected, got %+v", res)
	}

	if st, reason := queryProcessedOp(t, env, fixtureID("op_mcp_empty_quote_long")); st != "rejected" || reason != "missing_human_authority" {
		t.Fatalf("expected rejected/missing_human_authority, got %s/%s", st, reason)
	}
	env.WithWriter(func(w *store.Writer) {
		checkRow(t, w.DB(), `SELECT COUNT(*) FROM slot_rules WHERE slot_key = 'rl:no-auto-merge'`, "0")
	})
}

func TestStage0CrossCandidatePlaceholderAndWrongGuessRecovery(t *testing.T) {
	t.Parallel()

	t.Run("placeholder_unique_receipt_and_short_dual_anchor", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		env := newCompileEnv(t)
		nowMs := int64(1796700000000)

		fs := spinetest.NewFakeSource()
		addSessionCandidate(fs, source.SessionCandidate{
			Ref: source.SessionRef{NodeID: "n10", SessionKey: "claude-code:real-quote"}, CreatedAtMs: nowMs - 30000, UpdatedAtMs: nowMs - 500,
		},
			h8cMsg("claude-code:real-quote", 1, 0, nowMs-2000, "user", "定下来热路径绝对禁止发起任何远端网络请求，写进红线吧。"),
			h8cMsg("claude-code:real-quote", 2, 1, nowMs-1000, "assistant", "已记录红线。"),
		)
		addSessionCandidate(fs, source.SessionCandidate{
			Ref: source.SessionRef{NodeID: "n10", SessionKey: "codex:real-short"}, CreatedAtMs: nowMs - 30000, UpdatedAtMs: nowMs - 500,
		},
			h8cMsg("codex:real-short", 10, 0, nowMs-3000, "assistant", "建议将「双层回绑架构」定稿为 MCP 动态解析加单写者唯一性回绑，确认吗？"),
			h8cMsg("codex:real-short", 11, 1, nowMs-2000, "user", "就这么定"),
		)

		enqueueRuleOp(t, env, outbox.Op{
			OpID: fixtureID("op_ph_rule"), NodeID: "n10", SessionKey: "mcp:default", CreatedAt: nowMs - 1500, HumanQuote: "热路径绝对禁止发起任何远端网络请求",
		}, outbox.RulePayload{SlotKey: "rl:hot-no-net", Category: "redline", Statement: "热路径绝对禁止发起远端网络请求"}, nowMs-1500)
		enqueueNoteOp(t, env, outbox.Op{
			OpID: fixtureID("op_ph_short_note"), NodeID: "n10", SessionKey: "mcp:default", CreatedAt: nowMs - 1400, HumanQuote: "就这么定",
		}, outbox.NotePayload{Title: "双层回绑架构", Decision: "MCP 动态解析加单写者唯一性回绑"}, nowMs-1400)

		addRecordCall(t, env.Paths, fs, "op_ph_rule", "claude-code:real-quote")
		addRecordCall(t, env.Paths, fs, "op_ph_short_note", "codex:real-short")
		res, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
		if err != nil {
			t.Fatalf("stage0: %v", err)
		}
		if res.Stage0Applied != 2 || res.Stage0Backbound != 2 || res.Stage0Rejected != 0 {
			t.Fatalf("expected 2 backbound placeholder ops, got %+v", res)
		}
		if got := querySlotRule(t, env, "rl:hot-no-net"); got != "h8c://desk/claude-code:real-quote#id1" {
			t.Fatalf("rule authority_anchor = %q, want h8c://desk/claude-code:real-quote#id1", got)
		}
		_, _, noteQuote, noteAnchors, noteAuth := queryEventNote(t, env, "双层回绑架构")
		if noteQuote != "" || noteAuth != "h8c://desk/codex:real-short#id11" ||
			noteAnchors != `["h8c://desk/codex:real-short#id10","h8c://desk/codex:real-short#id11"]` {
			t.Fatalf("unexpected short placeholder backbound note: quote=%q auth=%q anchors=%s", noteQuote, noteAuth, noteAnchors)
		}
	})

	t.Run("same_cwd_concurrent_wrong_guess_recovers_to_real_session", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		nowMs := int64(1796710000000)
		env := newCompileEnv(t, spinetest.WithNowMs(nowMs-60000))
		seedSessionBindings(t, env,
			store.SessionBindingInput{NodeID: "n11", SessionKey: "claude-code:sessA", Host: "claude", Scope: "repo:acme/sync-bus", BoundAt: nowMs - 20000},
			store.SessionBindingInput{NodeID: "n11", SessionKey: "claude-code:sessB", Host: "claude", Scope: "repo:acme/sync-bus", BoundAt: nowMs - 10000},
		)

		fs := spinetest.NewFakeSource()
		fs.Messages["n11/claude-code:sessB"] = []source.RawMessage{
			h8cMsg("claude-code:sessB", 1, 0, nowMs-3000, "user", "帮我看看测试报告里有哪些警告信息需要顺手整理。"),
			h8cMsg("claude-code:sessB", 2, 1, nowMs-500, "assistant", "好的我来看看测试报告。"),
		}
		fs.Messages["n11/claude-code:sessA"] = []source.RawMessage{
			h8cMsg("claude-code:sessA", 1, 0, nowMs-2000, "user", "以后导出快照前必须校验十表清单与外键完整性，写进红线。"),
			h8cMsg("claude-code:sessA", 2, 1, nowMs-1000, "assistant", "收到，已写入红线。"),
		}

		enqueueRuleOp(t, env, outbox.Op{
			OpID: fixtureID("op_wrong_guess"), NodeID: "n11", SessionKey: "claude-code:sessB", CreatedAt: nowMs - 1500, HumanQuote: "导出快照前必须校验十表清单与外键完整性",
		}, outbox.RulePayload{SlotKey: "rl:verify-10-tables", Category: "redline", Statement: "导出快照前必须校验十表清单与外键完整性"}, nowMs-1500)

		addRecordCall(t, env.Paths, fs, "op_wrong_guess", "claude-code:sessA")
		res, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
		if err != nil {
			t.Fatalf("stage0: %v", err)
		}
		if res.Stage0Applied != 1 || res.Stage0Backbound != 1 || res.Stage0Rejected != 0 {
			t.Fatalf("expected recovery from wrong guess sessB -> sessA, got %+v", res)
		}
		if got := querySlotRule(t, env, "rl:verify-10-tables"); got != "h8c://desk/claude-code:sessA#id1" {
			t.Fatalf("expected rule anchored to real sessA#id1, got %q", got)
		}
	})
}

func TestStage0CrossCandidateTimeoutAndAmbiguityRejection(t *testing.T) {
	t.Parallel()

	t.Run("placeholder_defer_then_timeout_reject", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		env := newCompileEnv(t)
		nowMs := int64(1796720000000)

		fs := spinetest.NewFakeSource()
		rulePayload, err := outbox.MarshalPayload(outbox.RulePayload{
			SlotKey: "rl:wait-timeout", Domain: "work", Category: "redline", ScopeFilter: "*",
			Statement: "等待原片超时的规则", AuthorityAnchor: "h8c://desk/mcp:default@t1796719999000", DecidedAt: nowMs - 1000,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := outbox.Append(env.Paths.OutboxLock(), env.Paths.OutboxFile(), outbox.Op{
			V: 1, OpID: "op_ph_timeout", Kind: outbox.KindRule, Origin: outbox.OriginMCP,
			NodeID: "n12", SessionKey: "mcp:default", CreatedAt: nowMs - 1000,
			HumanQuote: "确认这条超时规则", Payload: rulePayload,
		}, true); err != nil {
			t.Fatal(err)
		}

		res1, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
		if err != nil || res1.Stage0Deferred != 1 || res1.Stage0Rejected != 0 || res1.Stage0Applied != 0 {
			t.Fatalf("expected deferred=1 within 6h window, got %+v err=%v", res1, err)
		}
		res2, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{Stage0Only: true, NowMs: nowMs + 6*3600*1000 + 60000, Reader: fs})
		if err != nil || res2.Stage0Rejected != 1 || res2.Stage0Deferred != 0 {
			t.Fatalf("expected rejected=1 after 6h timeout, got %+v err=%v", res2, err)
		}
		if st, reason := queryProcessedOp(t, env, "op_ph_timeout"); st != "rejected" || reason != "source_verification_timeout" {
			t.Fatalf("expected rejected/source_verification_timeout, got %s/%s", st, reason)
		}
	})

	t.Run("ambiguous_two_sessions_rejected", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		env := newCompileEnv(t)
		nowMs := int64(1796730000000)

		fs := spinetest.NewFakeSource()
		for _, sk := range []string{"claude-code:dup-1", "codex:dup-2"} {
			addSessionCandidate(fs, source.SessionCandidate{
				Ref: source.SessionRef{NodeID: "n13", SessionKey: sk}, CreatedAtMs: nowMs - 20000, UpdatedAtMs: nowMs - 500,
			},
				h8cMsg(sk, 1, 0, nowMs-2000, "user", "定下来全局禁止未经确认直接修改生产库配置，写进红线。"),
				h8cMsg(sk, 2, 1, nowMs-1000, "assistant", "已记录。"),
			)
		}

		enqueueRuleOp(t, env, outbox.Op{
			OpID: fixtureID("op_ambiguous"), NodeID: "n13", SessionKey: "mcp:default", CreatedAt: nowMs - 1500, HumanQuote: "全局禁止未经确认直接修改生产库配置",
		}, outbox.RulePayload{SlotKey: "rl:ambiguous", Category: "redline", Statement: "禁止未经确认修改生产库配置"}, nowMs-1500)

		addRecordCall(t, env.Paths, fs, "op_ambiguous", "claude-code:dup-1")
		addRecordCall(t, env.Paths, fs, "op_ambiguous", "codex:dup-2")
		res, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
		if err != nil || res.Stage0Rejected != 1 || res.Stage0Applied != 0 || res.Stage0Backbound != 0 {
			t.Fatalf("expected ambiguous op rejected cleanly, got %+v err=%v", res, err)
		}
		if st, reason := queryProcessedOp(t, env, fixtureID("op_ambiguous")); st != "rejected" || reason != "ambiguous_record_receipt" {
			t.Fatalf("expected rejected/ambiguous_record_receipt, got %s/%s", st, reason)
		}
		env.WithWriter(func(w *store.Writer) {
			checkRow(t, w.DB(), `SELECT COUNT(*) FROM slot_rules WHERE slot_key = 'rl:ambiguous'`, "0")
		})
	})
}

func TestStage0CrossCandidateExcludesOffTombstonedStaleAndWorkerSessions(t *testing.T) {
	t.Parallel()

	t.Run("off_mode_tombstoned_and_stale_sessions_skipped", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		nowMs := int64(1796740000000)
		env := newCompileEnv(t, spinetest.WithNowMs(nowMs-60000))
		env.Seed(func(tx *sql.Tx) {
			if err := store.UpsertSessionBinding(ctx, tx, env.Config, store.SessionBindingInput{
				NodeID: "n14", NodeName: "desk", SessionKey: "claude-code:sess-off",
				Host: "claude", Scope: "workspace:general", Domain: "life", PersonaMode: "off", BoundAt: nowMs - 10000,
			}); err != nil {
				t.Fatal(err)
			}
			execSeed(t, tx, `INSERT INTO tombstones (source_anchor, reason, created_at) VALUES (?, 'purged', ?)`, "h8c://n14/claude-code:sess-forgot", nowMs-10000)
		})

		const sharedQuote = "严格跳过隐私关闭或已遗忘及超期旧会话"
		fs := spinetest.NewFakeSource()
		addSessionCandidate(fs, source.SessionCandidate{
			Ref: source.SessionRef{NodeID: "n14", SessionKey: "claude-code:sess-off"}, CreatedAtMs: nowMs - 20000, UpdatedAtMs: nowMs - 500, MessageCount: 2,
		}, h8cMsg("claude-code:sess-off", 1, 0, nowMs-2000, "user", "定下来"+sharedQuote+"。"))
		addSessionCandidate(fs, source.SessionCandidate{
			Ref: source.SessionRef{NodeID: "n14", SessionKey: "claude-code:sess-forgot"}, CreatedAtMs: nowMs - 20000, UpdatedAtMs: nowMs - 500, MessageCount: 2,
		}, h8cMsg("claude-code:sess-forgot", 1, 0, nowMs-2000, "user", "定下来"+sharedQuote+"。"))
		addSessionCandidate(fs, source.SessionCandidate{
			Ref: source.SessionRef{NodeID: "n14", SessionKey: "claude-code:sess-stale"}, CreatedAtMs: nowMs - 5*3600*1000, UpdatedAtMs: nowMs - 3*3600*1000, MessageCount: 2,
		}, h8cMsg("claude-code:sess-stale", 1, 0, nowMs-4*3600*1000, "user", "定下来"+sharedQuote+"。"))

		enqueueRuleOp(t, env, outbox.Op{
			OpID: fixtureID("op_skip_check"), NodeID: "n14", SessionKey: "mcp:default", CreatedAt: nowMs - 1500, HumanQuote: sharedQuote,
		}, outbox.RulePayload{SlotKey: "rl:skip-ineligible", Category: "redline", Statement: "候选搜索跳过 off、遗忘与超期会话"}, nowMs-1500)

		res1, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
		if err != nil || res1.Stage0Deferred != 1 || res1.Stage0Applied != 0 || res1.Stage0Rejected != 0 {
			t.Fatalf("ineligible off/tombstoned/stale sessions MUST NOT match, got %+v err=%v", res1, err)
		}

		addSessionCandidate(fs, source.SessionCandidate{
			Ref: source.SessionRef{NodeID: "n14", SessionKey: "codex:sess-valid"}, CreatedAtMs: nowMs - 15000, UpdatedAtMs: nowMs - 500, MessageCount: 2,
		}, h8cMsg("codex:sess-valid", 7, 0, nowMs-2000, "user", "定下来"+sharedQuote+"。"))
		addRecordCall(t, env.Paths, fs, "op_skip_check", "codex:sess-valid")
		res2, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{Stage0Only: true, NowMs: nowMs + 1000, Reader: fs})
		if err != nil || res2.Stage0Applied != 1 || res2.Stage0Backbound != 1 || res2.Stage0Rejected != 0 {
			t.Fatalf("expected unique match to codex:sess-valid, got %+v err=%v", res2, err)
		}
		if got := querySlotRule(t, env, "rl:skip-ineligible"); got != "h8c://desk/codex:sess-valid#id7" {
			t.Fatalf("expected rule anchored to codex:sess-valid#id7, got %q", got)
		}
	})

	t.Run("worker_and_spawned_sessions_quoting_human_are_skipped", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		nowMs := int64(1796770000000)
		env := newCompileEnv(t, spinetest.WithNowMs(nowMs-60000))
		seedSessionBindings(t, env, store.SessionBindingInput{
			NodeID: "n17", SessionKey: "claude-code:agent-sub1", Host: "claude", Scope: "repo:acme/sync-bus", PersonaMode: "worker", BoundAt: nowMs - 10000,
		})

		const humanSentence = "严格禁止在只读热路径直接打开编译器内部数据库表"
		fs := spinetest.NewFakeSource()
		addSessionCandidate(fs, source.SessionCandidate{
			Ref: source.SessionRef{NodeID: "n17", SessionKey: "claude-code:human-main"}, CreatedAtMs: nowMs - 20000, UpdatedAtMs: nowMs - 500, MessageCount: 2,
		}, h8cMsg("claude-code:human-main", 1, 0, nowMs-2000, "user", "定下来"+humanSentence+"，记成红线。"))
		addSessionCandidate(fs, source.SessionCandidate{
			Ref: source.SessionRef{NodeID: "n17", SessionKey: "claude-code:agent-sub1"}, CreatedAtMs: nowMs - 15000, UpdatedAtMs: nowMs - 400, MessageCount: 2,
		}, h8cMsg("claude-code:agent-sub1", 1, 0, nowMs-1800, "user", "请落实以下要求："+humanSentence+"。"))
		addSessionCandidate(fs, source.SessionCandidate{
			Ref: source.SessionRef{NodeID: "n17", SessionKey: "codex:spawned-sub2"}, Spawned: true, CreatedAtMs: nowMs - 15000, UpdatedAtMs: nowMs - 300, MessageCount: 2,
		}, h8cMsg("codex:spawned-sub2", 1, 0, nowMs-1700, "user", "请审查以下要求："+humanSentence+"。"))

		enqueueRuleOp(t, env, outbox.Op{
			OpID: fixtureID("op_skip_workers"), NodeID: "n17", SessionKey: "mcp:default", CreatedAt: nowMs - 1500, HumanQuote: humanSentence,
		}, outbox.RulePayload{SlotKey: "rl:no-internal-db-hotpath", Category: "redline", Statement: "只读热路径禁止打开编译器内部表"}, nowMs-1500)

		addRecordCall(t, env.Paths, fs, "op_skip_workers", "claude-code:human-main")
		res, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
		if err != nil || res.Stage0Applied != 1 || res.Stage0Backbound != 1 || res.Stage0Rejected != 0 {
			t.Fatalf("expected worker & spawned sessions skipped, got %+v err=%v", res, err)
		}
		if got := querySlotRule(t, env, "rl:no-internal-db-hotpath"); got != "h8c://desk/claude-code:human-main#id1" {
			t.Fatalf("expected rule anchored to human-main#id1, got %q", got)
		}
	})

	t.Run("spawned_session_bound_as_interactive_still_excluded_from_candidates", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		nowMs := int64(1796780000000)
		env := newCompileEnv(t, spinetest.WithNowMs(nowMs-60000))
		seedSessionBindings(t, env, store.SessionBindingInput{
			NodeID: "n18", SessionKey: "codex:spawned-misbound", Host: "codex", Scope: "repo:acme/sync-bus", PersonaMode: "interactive", BoundAt: nowMs - 10000,
		})

		const humanSentence = "跨候选回绑必须按扫描结果剔除派生子会话"
		fs := spinetest.NewFakeSource()
		addSessionCandidate(fs, source.SessionCandidate{
			Ref: source.SessionRef{NodeID: "n18", SessionKey: "codex:spawned-misbound"}, Spawned: true, CreatedAtMs: nowMs - 15000, UpdatedAtMs: nowMs - 300,
		}, h8cMsg("codex:spawned-misbound", 1, 0, nowMs-1800, "user", "请核对要求："+humanSentence+"。"))

		enqueueRuleOp(t, env, outbox.Op{
			OpID: fixtureID("op_spawned_bound"), NodeID: "n18", SessionKey: "mcp:default", CreatedAt: nowMs - 1500, HumanQuote: humanSentence,
		}, outbox.RulePayload{SlotKey: "rl:exclude-spawned-even-if-bound", Category: "redline", Statement: "跨候选回绑剔除已绑定但标记为 Spawned 的子会话"}, nowMs-1500)

		res1, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
		if err != nil || res1.Stage0Deferred != 1 || res1.Stage0Applied != 0 || res1.Stage0Rejected != 0 {
			t.Fatalf("spawned session bound as interactive MUST be excluded, got %+v err=%v", res1, err)
		}

		addSessionCandidate(fs, source.SessionCandidate{
			Ref: source.SessionRef{NodeID: "n18", SessionKey: "claude-code:human-real"}, CreatedAtMs: nowMs - 20000, UpdatedAtMs: nowMs - 400,
		}, h8cMsg("claude-code:human-real", 5, 0, nowMs-2000, "user", "定下来"+humanSentence+"，记成红线。"))
		addRecordCall(t, env.Paths, fs, "op_spawned_bound", "claude-code:human-real")
		res2, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{Stage0Only: true, NowMs: nowMs + 1000, Reader: fs})
		if err != nil || res2.Stage0Applied != 1 || res2.Stage0Backbound != 1 || res2.Stage0Rejected != 0 {
			t.Fatalf("expected unique backbind to human-real, got %+v err=%v", res2, err)
		}
		if got := querySlotRule(t, env, "rl:exclude-spawned-even-if-bound"); got != "h8c://desk/claude-code:human-real#id5" {
			t.Fatalf("expected rule anchored to human-real#id5, got %q", got)
		}
	})
}

func TestStage0CrossCandidateExcludesCompilerInternalAndIgnoredSessions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	nowMs := int64(1796810000000)
	env := newCompileEnv(t, spinetest.WithNowMs(nowMs-60000))
	env.Config.Source.IgnoreApps = []string{"probe-bot"}
	env.Config.EnvelopeRules.IgnoreFirstMessageRegex = `^TASK:\s*`
	seedSessionBindings(t, env, store.SessionBindingInput{
		NodeID: "n21", SessionKey: "claude-code:ignored-app", Host: "claude", Scope: "repo:acme/sync-bus", BoundAt: nowMs - 10000,
	})

	const humanQuote = "编译内部会话复述历史原话绝不可触发伪碰撞"
	fs := spinetest.NewFakeSource()
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n21", SessionKey: "codex:compiler-fold"}, CreatedAtMs: nowMs - 20000, UpdatedAtMs: nowMs - 300,
	},
		h8cMsg("codex:compiler-fold", 1, 0, nowMs-1800, "user", envelope.CompilerInternalSentinel+"\n## EPISODE\n历史便签（原话："+humanQuote+"）"),
		h8cMsg("codex:compiler-fold", 2, 1, nowMs-1000, "assistant", `{"nodes":[]}`),
	)
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n21", SessionKey: "claude-code:ignored-app"}, App: "probe-bot", CreatedAtMs: nowMs - 20000, UpdatedAtMs: nowMs - 300,
	}, h8cMsg("claude-code:ignored-app", 1, 0, nowMs-1800, "user", "定下来"+humanQuote+"。"))
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n21", SessionKey: "claude-code:auto-task"}, CreatedAtMs: nowMs - 20000, UpdatedAtMs: nowMs - 300,
	}, h8cMsg("claude-code:auto-task", 1, 0, nowMs-1800, "user", "TASK: 巡检复述 "+humanQuote+"。"))

	enqueueRuleOp(t, env, outbox.Op{
		OpID: fixtureID("op_skip_internal"), NodeID: "n21", SessionKey: "mcp:default", CreatedAt: nowMs - 1500, HumanQuote: humanQuote,
	}, outbox.RulePayload{SlotKey: "rl:skip-compiler-internal", Category: "redline", Statement: "Stage 0 回绑跳过编译器内部与静默会话"}, nowMs-1500)
	enqueueRuleOp(t, env, outbox.Op{
		OpID: fixtureID("op_direct_internal"), NodeID: "n21", SessionKey: "codex:compiler-fold", CreatedAt: nowMs - 1400, HumanQuote: "历史便签（原话：",
	}, outbox.RulePayload{SlotKey: "rl:direct-compiler-internal", Category: "redline", Statement: "主会话命中编译器内部哨兵必拒绝"}, nowMs-1400)

	addRecordCall(t, env.Paths, fs, "op_direct_internal", "codex:compiler-fold")
	res1, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
	if err != nil || res1.Stage0Deferred != 1 || res1.Stage0Rejected != 1 || res1.Stage0Applied != 0 {
		t.Fatalf("internal/ignored sessions MUST NOT authorize: want deferred=1 rejected=1 applied=0, got %+v err=%v", res1, err)
	}

	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n21", SessionKey: "claude-code:human-main"}, CreatedAtMs: nowMs - 20000, UpdatedAtMs: nowMs - 400,
	}, h8cMsg("claude-code:human-main", 9, 0, nowMs-2000, "user", "定下来"+humanQuote+"，记成红线。"))
	addRecordCall(t, env.Paths, fs, "op_skip_internal", "claude-code:human-main")
	res2, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{Stage0Only: true, NowMs: nowMs + 1000, Reader: fs})
	if err != nil || res2.Stage0Applied != 1 || res2.Stage0Backbound != 1 || res2.Stage0Rejected != 0 {
		t.Fatalf("expected unique backbind to human-main, got %+v err=%v", res2, err)
	}
	if got := querySlotRule(t, env, "rl:skip-compiler-internal"); got != "h8c://desk/claude-code:human-main#id9" {
		t.Fatalf("expected rule anchored to human-main#id9, got %q", got)
	}
	if st, reason := queryProcessedOp(t, env, fixtureID("op_direct_internal")); st != "rejected" || reason != "source_not_allowed" {
		t.Fatalf("direct internal op = %s/%s, want rejected/source_not_allowed", st, reason)
	}
}
