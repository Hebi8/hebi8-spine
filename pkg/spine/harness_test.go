package spine_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/spinetest"
	"github.com/Hebi8/hebi8-spine/internal/store"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

const (
	recallOpApplied      = "op_aaaaaaaaaaaaaaaaaaaaaaaa"
	recallOpRejected     = "op_bbbbbbbbbbbbbbbbbbbbbbbb"
	recallOpUnnamed      = "op_cccccccccccccccccccccccc"
	recallOpQueued       = "op_dddddddddddddddddddddddd"
	recallOpMissing      = "op_eeeeeeeeeeeeeeeeeeeeeeee"
	recallOpQueuedLife   = "op_ffffffffffffffffffffffff"
	recallOpUnprunedWork = "op_111111111111111111111111"
	recallOpUnprunedLife = "op_222222222222222222222222"
)

func appendOutboxOp(t *testing.T, paths config.Paths, op outbox.Op) {
	t.Helper()
	if err := outbox.Append(paths.OutboxLock(), paths.OutboxFile(), op, true); err != nil {
		t.Fatal(err)
	}
}

func hasWorkKey(works []spine.OpenWork, key string) bool {
	for _, w := range works {
		if w.WorkKey == key {
			return true
		}
	}
	return false
}

func seedRecallFixture(t *testing.T) (*spinetest.Env, *spine.Reader, int64) {
	t.Helper()
	ctx := t.Context()
	nowMs := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC).UnixMilli()
	env := spinetest.NewEnv(t, spinetest.WithNowMs(nowMs))
	cfg := env.Config

	const anchor = "h8c://desk/codex:recall1#id1"
	env.SeedAndExport(func(tx *sql.Tx) {
		// 1. Bidirectional lexicon rule: h8s=hebi8-spine|spine|主体结构层
		if _, err := store.UpsertSlotRule(ctx, tx, cfg, store.SlotRuleInput{
			SlotKey: "lex:h8s", Domain: "work", Category: "lexicon", ScopeFilter: "*",
			Statement: "h8s=hebi8-spine|spine|主体结构层", AuthorityAnchor: anchor, DecidedAt: nowMs - 1000,
		}); err != nil {
			t.Fatal(err)
		}

		// 2. Trunk nodes: active, folded (must be recalled), life-domain (isolated), superseded, redacted.
		for _, tn := range []store.TrunkNodeInput{
			{
				ID: "t_20261201_folded", Level: 0, Kind: "entry", Domain: "work", DayLocal: "2026-12-01",
				OccurredAt: nowMs - 25*86400000, CoversFrom: "2026-12-01", CoversTo: "2026-12-01",
				SummaryText: "早期主干记录 hebi8-spine 初版骨架", Anchors: []string{anchor}, AuthorModel: "m",
			},
			{
				ID: "t_20261210_active", Level: 1, Kind: "fold", Domain: "work", DayLocal: "2026-12-10",
				OccurredAt: nowMs - 16*86400000, CoversFrom: "2026-12-01", CoversTo: "2026-12-07",
				SummaryText: "alpha beta 周度主干汇总", Anchors: []string{anchor}, AuthorModel: "m",
			},
			{
				ID: "t_20261211_life", Level: 0, Kind: "entry", Domain: "life", DayLocal: "2026-12-11",
				OccurredAt: nowMs - 15*86400000, CoversFrom: "2026-12-11", CoversTo: "2026-12-11",
				SummaryText: "生活域主干 hebi8-spine 隔离检验", Anchors: []string{anchor}, AuthorModel: "m",
			},
			{
				ID: "t_20261212_sup", Level: 0, Kind: "entry", Domain: "work", DayLocal: "2026-12-12",
				OccurredAt: nowMs - 14*86400000, CoversFrom: "2026-12-12", CoversTo: "2026-12-12",
				SummaryText: "已被取代的主干 hebi8-spine", Anchors: []string{anchor}, AuthorModel: "m",
			},
			{
				ID: "t_20261213_red", Level: 0, Kind: "entry", Domain: "work", DayLocal: "2026-12-13",
				OccurredAt: nowMs - 13*86400000, CoversFrom: "2026-12-13", CoversTo: "2026-12-13",
				SummaryText: "待涂黑主干", Anchors: []string{anchor}, AuthorModel: "m",
			},
		} {
			if _, err := store.InsertTrunkNode(ctx, tx, cfg, tn); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE trunk_nodes SET folded_into = 't_20261210_active' WHERE id = 't_20261201_folded'`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE trunk_nodes SET superseded_by = 't_20261210_active' WHERE id = 't_20261212_sup'`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE trunk_nodes SET summary_text = '[redacted]', anchors_json = '[]', redacted = 1 WHERE id = 't_20261213_red'`); err != nil {
			t.Fatal(err)
		}

		// 3. Notes for day_local, bidirectional lexicon, and 3+/4+ relaxation.
		for _, n := range []store.EventNoteInput{
			{
				ID: "n_20261203_lex1", OccurredAt: nowMs - 23*86400000, DayLocal: "2026-12-03",
				Scope: "repo:acme/app", Domain: "work", Kind: "decision", StatusTag: "decided", ActorKind: "human",
				Title: "简写决策", Decision: "仅写了 h8s 简写的记录", Anchors: []string{anchor}, AuthorityAnchor: anchor,
			},
			{
				ID: "n_20261204_rel1", OccurredAt: nowMs - 22*86400000, DayLocal: "2026-12-04",
				Scope: "repo:acme/app", Domain: "work", Kind: "decision", StatusTag: "decided", ActorKind: "human",
				Title: "较旧双命中", Decision: "包含 alpha beta 两个词", Anchors: []string{anchor}, AuthorityAnchor: anchor,
			},
			{
				ID: "n_20261205_rel2", OccurredAt: nowMs - 21*86400000, DayLocal: "2026-12-05",
				Scope: "repo:acme/app", Domain: "work", Kind: "decision", StatusTag: "decided", ActorKind: "human",
				Title: "较新三命中", Decision: "包含 alpha beta gamma 三个词", Anchors: []string{anchor}, AuthorityAnchor: anchor,
			},
			{
				ID: "n_20261206_rel3", OccurredAt: nowMs - 20*86400000, DayLocal: "2026-12-06",
				Scope: "repo:acme/app", Domain: "work", Kind: "decision", StatusTag: "decided", ActorKind: "human",
				Title: "仅单命中", Decision: "只包含 alpha 一个词", Anchors: []string{anchor}, AuthorityAnchor: anchor,
			},
		} {
			if _, err := store.InsertEventNote(ctx, tx, cfg, n); err != nil {
				t.Fatal(err)
			}
		}

		// 4. Processed ops receipts.
		for _, rec := range []struct {
			id, kind, status, reason string
			at                       int64
		}{
			{recallOpApplied, outbox.KindNote, "applied", "", nowMs - 3000},
			{recallOpRejected, outbox.KindRule, "rejected", "slot:pref:life-secret redline budget exceeded", nowMs - 2000},
			{recallOpUnnamed, outbox.KindHandoff, "applied", "", nowMs - 1000},
			{recallOpUnprunedWork, outbox.KindRule, "rejected", "work quota exceeded", nowMs - 1500},
			{recallOpUnprunedLife, outbox.KindRule, "rejected", "life private slot rejected", nowMs - 1400},
		} {
			if err := store.RecordProcessedOp(ctx, tx, rec.id, rec.kind, rec.status, rec.reason, rec.at); err != nil {
				t.Fatal(err)
			}
		}
	})

	queuedWorkPayload, _ := outbox.MarshalPayload(outbox.NotePayload{
		OccurredAt: nowMs, DayLocal: "2026-12-26", Scope: "repo:acme/app", Domain: "work",
		Kind: "decision", StatusTag: "decided", ActorKind: "human", Title: "排队中的记录", Decision: "等待编译",
		Anchors: []string{"cli://desk@t1798286400000"}, AuthorityAnchor: "cli://desk@t1798286400000",
	})
	queuedLifePayload, _ := outbox.MarshalPayload(outbox.NotePayload{
		OccurredAt: nowMs, DayLocal: "2026-12-26", Scope: "workspace:general", Domain: "life",
		Kind: "decision", StatusTag: "decided", ActorKind: "human", Title: "生活域排队记录", Decision: "私密内容",
		Anchors: []string{"cli://desk@t1798286400001"}, AuthorityAnchor: "cli://desk@t1798286400001",
	})
	unprunedWorkPayload, _ := outbox.MarshalPayload(outbox.RulePayload{
		SlotKey: "rl:work-unpruned", Domain: "work", Category: "redline", ScopeFilter: "*",
		Statement: "work rule", AuthorityAnchor: "cli://desk@t1798286400002", DecidedAt: nowMs,
	})
	unprunedLifePayload, _ := outbox.MarshalPayload(outbox.RulePayload{
		SlotKey: "rl:life-unpruned", Domain: "life", Category: "redline", ScopeFilter: "*",
		Statement: "life rule", AuthorityAnchor: "cli://desk@t1798286400003", DecidedAt: nowMs,
	})
	for _, op := range []outbox.Op{
		{V: 1, OpID: recallOpQueued, Kind: outbox.KindNote, Origin: outbox.OriginCLI, NodeID: "desk", CreatedAt: nowMs, Payload: queuedWorkPayload},
		{V: 1, OpID: recallOpQueuedLife, Kind: outbox.KindNote, Origin: outbox.OriginCLI, NodeID: "desk", CreatedAt: nowMs, Payload: queuedLifePayload},
		{V: 1, OpID: recallOpUnprunedWork, Kind: outbox.KindRule, Origin: outbox.OriginCLI, NodeID: "desk", CreatedAt: nowMs, Payload: unprunedWorkPayload},
		{V: 1, OpID: recallOpUnprunedLife, Kind: outbox.KindRule, Origin: outbox.OriginCLI, NodeID: "desk", CreatedAt: nowMs, Payload: unprunedLifePayload},
	} {
		appendOutboxOp(t, env.Paths, op)
	}

	return env, env.Reader(), nowMs
}

func seedDomainIsolationFixture(t *testing.T) (*spinetest.Env, *spine.Reader, time.Time, string, string) {
	t.Helper()
	ctx := t.Context()
	env := spinetest.NewEnv(t,
		spinetest.WithRoot("在每次真实碰撞中形成判断。"),
		spinetest.WithNode("abcdef0123456789", "laptop-pro"),
	)
	cfg := env.Config
	cfg.Timezone = "Asia/Tokyo"
	now := time.Date(2026, 12, 5, 15, 30, 0, 0, cfg.Location())
	nowMs := now.UnixMilli()
	env.NowMs = nowMs

	var oldID, old2ID string
	env.SeedAndExport(func(tx *sql.Tx) {
		if _, err := store.UpsertCoreFile(ctx, tx, cfg, "self.md", "- 直接说清结构与取舍 [note://n_20261204_work01]。", []string{"cli://desk@t1796382000000"}, "human", nowMs); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpsertCoreFile(ctx, tx, cfg, "counterpart.md", "- 当天能闭环的事倾向当天收口。", []string{"cli://desk@t1796382000000"}, "human", nowMs); err != nil {
			t.Fatal(err)
		}
		for _, r := range []store.SlotRuleInput{
			{
				SlotKey: "rl:no-push", Domain: "work", Category: "redline", ScopeFilter: "*",
				Statement: "未经明确确认禁止 git push", AuthorityAnchor: "h8c://desk/claude-code:r1#id1", DecidedAt: nowMs - 1000,
			},
			{
				SlotKey: "lex:sync", Domain: "work", Category: "lexicon", ScopeFilter: "*",
				Statement: "同步层=acme/sync-bus|feed_epoch", AuthorityAnchor: "h8c://desk/claude-code:r1#id2", DecidedAt: nowMs - 1000,
			},
			{
				SlotKey: "pref:life-secret", Domain: "life", Category: "preference", ScopeFilter: "*",
				Statement: "LIFE_ONLY_PREF_CAMPING", AuthorityAnchor: "h8c://desk/claude-code:r1#id3", DecidedAt: nowMs - 1000,
			},
		} {
			if _, err := store.UpsertSlotRule(ctx, tx, cfg, r); err != nil {
				t.Fatal(err)
			}
		}

		for _, tn := range []store.TrunkNodeInput{
			{
				ID: "t_20261204_w", Level: 0, Kind: "entry", Domain: "work", DayLocal: "2026-12-04",
				OccurredAt: nowMs - 86400000, SummaryText: "完成同步层单写者骨架",
				Anchors: []string{"h8c://desk/claude-code:r1#id4"}, AuthorModel: "m",
			},
			{
				ID: "t_20261204_l", Level: 0, Kind: "entry", Domain: "life", DayLocal: "2026-12-04",
				OccurredAt: nowMs - 86400000, SummaryText: "LIFE_ONLY_TRUNK_BIKE_TRIP",
				Anchors: []string{"h8c://desk/claude-code:r1#id5"}, AuthorModel: "m",
			},
		} {
			if _, err := store.InsertTrunkNode(ctx, tx, cfg, tn); err != nil {
				t.Fatal(err)
			}
		}

		if _, err := store.InsertThread(ctx, tx, cfg, store.ThreadInput{
			ID: "th_life1", Domain: "life", Curiosity: "LIFE_ONLY_THREAD", Expectation: "exp", FalsifyIf: "fal",
			Anchors: []string{"h8c://desk/claude-code:r1#id6"}, OpenedAt: nowMs - 86400000,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.InsertProposal(ctx, tx, cfg, store.ProposalInput{
			ID: "prop_life1", Domain: "life", Kind: "rule_retire", Reason: "premise_falsified",
			TargetKey: "pref:life-secret", Summary: "LIFE_ONLY_PROPOSAL",
			Anchors: []string{"h8c://desk/claude-code:r1#id7"}, CreatedAt: nowMs - 3600000,
		}); err != nil {
			t.Fatal(err)
		}

		for _, ow := range []store.OpenWorkInput{
			{
				WorkKey: "wk:fresh", Scope: "repo:acme/sync-bus", Domain: "work", NodeID: "desk", Actor: "human",
				Summary: "验证断线重连幂等补推", NextStep: "跑压测", Anchor: "h8c://desk/codex:1#id1", UpdatedAt: nowMs - 2*3600000, Status: "open",
			},
			{
				WorkKey: "wk:stale", Scope: "repo:acme/sync-bus", Domain: "work", NodeID: "desk", Actor: "human",
				Summary: "旧交接任务", NextStep: "待确认", Anchor: "h8c://desk/codex:1#id2", UpdatedAt: nowMs - 96*3600000, Status: "open",
			},
			{
				WorkKey: "wk:life", Scope: "workspace:notes", Domain: "life", NodeID: "desk", Actor: "human",
				Summary: "LIFE_ONLY_HANDOFF", Anchor: "h8c://desk/codex:1#id3", UpdatedAt: nowMs - 3600000, Status: "open",
			},
		} {
			if err := store.UpsertOpenWork(ctx, tx, cfg, ow); err != nil {
				t.Fatal(err)
			}
		}

		var err error
		oldID, err = store.InsertEventNote(ctx, tx, cfg, store.EventNoteInput{
			ID: "n_20261201_old01", OccurredAt: nowMs - 4*86400000, Scope: "repo:acme/sync-bus", Domain: "work",
			Kind: "decision", StatusTag: "decided", ActorKind: "human",
			Title: "归档策略旧版", Decision: "保留旧版同步模式",
			Anchors: []string{"h8c://desk/claude-code:a1#id1"}, AuthorityAnchor: "h8c://desk/claude-code:a1#id1",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.InsertEventNote(ctx, tx, cfg, store.EventNoteInput{
			ID: "n_20261203_prop1", OccurredAt: nowMs - 2*86400000, Scope: "repo:acme/sync-bus", Domain: "work",
			Kind: "decision", StatusTag: "proposed_unconfirmed", ActorKind: "main_agent",
			Title: "未拍板草案", Decision: "提议换掉旧版同步模式",
			Anchors: []string{"h8c://desk/claude-code:a1#id2"}, SupersedesID: oldID,
		}); err != nil {
			t.Fatal(err)
		}
		old2ID, err = store.InsertEventNote(ctx, tx, cfg, store.EventNoteInput{
			ID: "n_20261202_old02", OccurredAt: nowMs - 3*86400000, Scope: "repo:acme/sync-bus", Domain: "work",
			Kind: "decision", StatusTag: "decided", ActorKind: "human",
			Title: "旧游标方案", Decision: "共用本地 epoch",
			Anchors: []string{"h8c://desk/claude-code:a1#id3"}, AuthorityAnchor: "h8c://desk/claude-code:a1#id3",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.InsertEventNote(ctx, tx, cfg, store.EventNoteInput{
			ID: "n_20261204_new02", OccurredAt: nowMs - 86400000, Scope: "repo:acme/sync-bus", Domain: "work",
			Kind: "decision", StatusTag: "decided", ActorKind: "human",
			Title: "独立 feed_epoch", Decision: "备份恢复旋转独立 feed_epoch 处理 acme/sync-bus 回退",
			Anchors:         []string{"h8c://desk/claude-code:a1#id4", "git://acme/sync-bus@59398ea"},
			AuthorityAnchor: "h8c://desk/claude-code:a1#id4", SupersedesID: old2ID,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.InsertEventNote(ctx, tx, cfg, store.EventNoteInput{
			ID: "n_20261204_life1", OccurredAt: nowMs - 86400000, Scope: "workspace:notes", Domain: "life",
			Kind: "decision", StatusTag: "decided", ActorKind: "human",
			Title: "LIFE_ONLY_NOTE", Decision: "LIFE_ONLY_NOTE_DECISION",
			Anchors: []string{"h8c://desk/claude-code:a1#id5"}, AuthorityAnchor: "h8c://desk/claude-code:a1#id5",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpsertMark(ctx, tx, cfg, store.MarkInput{
			TriggerKey: "mech:sqlite-lock", MatchTokens: "go,sqlite", Valence: -0.85, HitCount: 3,
			Lesson: "读路径单开 mode=ro 只读句柄", LastHitAt: nowMs - 3600000, Anchors: []string{"h8c://desk/codex:1#id9"},
		}); err != nil {
			t.Fatal(err)
		}
	})

	// Append a life-domain rule into local outbox.jsonl to verify outbox overlay is also domain-isolated in repo:*.
	lifeOutboxPayload, _ := outbox.MarshalPayload(outbox.RulePayload{
		SlotKey: "pref:life-outbox", Domain: "life", Category: "preference", ScopeFilter: "*",
		Statement: "LIFE_ONLY_OUTBOX_LEAK_CHECK", AuthorityAnchor: "h8c://desk/claude-code:x1@t1796382000000", DecidedAt: nowMs,
	})
	appendOutboxOp(t, env.Paths, outbox.Op{
		V: 1, OpID: "op_life_overlay",
		Caller:     &outbox.Caller{Scope: "workspace:general", Domain: "life", PersonaMode: "interactive", VisibleDomains: cfg.Domains},
		Kind:       outbox.KindRule,
		Origin:     outbox.OriginMCP,
		NodeID:     "desk",
		SessionKey: "claude-code:x1",
		CreatedAt:  nowMs,
		Payload:    lifeOutboxPayload,
	})

	return env, env.Reader(), now, oldID, old2ID
}
