package opening_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/pkg/opening"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

func TestMacroArcFloorProtectionAndGracefulShedding(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	nowMs := now.UnixMilli()

	st := &spine.State{
		Rev: 10,
		CoreFiles: map[string]spine.CoreFile{
			"root.md": {Content: "保持直接判断。"},
		},
		Threads: []spine.Thread{
			{ID: "th_1", Domain: "work", Status: "open", Heat: 0.9, Curiosity: "线程一：单写者延迟", Expectation: "稳定", FalsifyIf: "抖动", UpdatedAt: nowMs - 1000},
			{ID: "th_2", Domain: "work", Status: "open", Heat: 0.8, Curiosity: "线程二：雷达命中率", Expectation: "提升", FalsifyIf: "漏检", UpdatedAt: nowMs - 2000},
			{ID: "th_3", Domain: "work", Status: "open", Heat: 0.4, Curiosity: "线程三：次要挂念", Expectation: "观察", FalsifyIf: "无变化", UpdatedAt: nowMs - 3000},
		},
		TrunkNodes: []spine.TrunkNode{
			{ID: "f_202610", Level: 2, Domain: "work", DayLocal: "2026-10-31", OccurredAt: nowMs - 60*86400000, SummaryText: "十月旧月折内容"},
			{ID: "f_202611", Level: 2, Domain: "work", DayLocal: "2026-11-30", OccurredAt: nowMs - 28*86400000, SummaryText: "十一月最新月折必须保留"},
			{ID: "w_01", Level: 1, Domain: "work", DayLocal: "2026-12-07", OccurredAt: nowMs - 21*86400000, SummaryText: "第一周旧周折"},
			{ID: "w_02", Level: 1, Domain: "work", DayLocal: "2026-12-14", OccurredAt: nowMs - 14*86400000, SummaryText: "第二周周折保留"},
			{ID: "w_03", Level: 1, Domain: "work", DayLocal: "2026-12-21", OccurredAt: nowMs - 7*86400000, SummaryText: "第三周周折保留"},
		},
	}
	for i := range 12 {
		st.TrunkNodes = append(st.TrunkNodes, spine.TrunkNode{
			ID:          fmt.Sprintf("t_l0_%02d", i),
			Level:       0,
			Domain:      "work",
			DayLocal:    "2026-12-27",
			OccurredAt:  nowMs - int64(12-i)*3600000,
			SummaryText: fmt.Sprintf("日常节点 %02d：%s", i, strings.Repeat("记录当日构建与测试进度", 4)),
		})
	}

	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.Budgets.Section1Max = 380
	opts := opening.Options{Scope: "repo:acme/app", Domain: "work", Now: now}
	res := opening.Render(cfg, st, opts)

	if res.EstimatedTokens != guard.EstimateTokens(res.XML) {
		t.Fatalf("token mismatch: %d vs %d", res.EstimatedTokens, guard.EstimateTokens(res.XML))
	}
	// Protected 2 threads, newest 1 L2 month fold, and newest 2 L1 week folds MUST survive while old L0s fold.
	for _, want := range []string{"th_1", "th_2", "f_202611", "w_02", "w_03", "t_l0_11"} {
		if !strings.Contains(res.XML, want) {
			t.Fatalf("macro arc floor lost %q:\n%s", want, res.XML)
		}
	}
	if strings.Contains(res.XML, "t_l0_00") || res.Sections.TrunkFolded == 0 {
		t.Fatalf("expected oldest L0 nodes to fold before protected arc: sections=%+v\n%s", res.Sections, res.XML)
	}

	// Extreme tight budget gracefully sheds threads -> L1 -> L2 -> last L0 while staying within budget.
	for _, tiny := range []int{220, 150, 90, 40} {
		cfg.Budgets.Section1Max = tiny
		cfg.Budgets.CompanionTotal = max(tiny+120, 220)
		got := opening.Render(cfg, st, opts)
		if got.EstimatedTokens != guard.EstimateTokens(got.XML) {
			t.Fatalf("tiny=%d token mismatch", tiny)
		}
		if got.EstimatedTokens > cfg.Budgets.CompanionTotal {
			t.Fatalf("tiny=%d exceeded total budget: %d > %d", tiny, got.EstimatedTokens, cfg.Budgets.CompanionTotal)
		}
	}
}

func TestMarksSignalCleaningRanksEngineeringOverGenericTools(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	cfg := config.DefaultConfig(config.ProfileCompanion)
	st := &spine.State{
		Marks: []spine.Mark{
			{TriggerKey: "tool:generic-a", MatchTokens: "*", EffectiveW: 1.0, HitCount: 40, Lesson: "通用工具报错 A"},
			{TriggerKey: "tool:generic-b", MatchTokens: "mcp,schema", EffectiveW: 0.99, HitCount: 30, Lesson: "通用工具报错 B"},
			{TriggerKey: "tool:repo-bound", MatchTokens: "sync-bus,go", EffectiveW: 0.70, HitCount: 5, Lesson: "本仓特定工具提示"},
			{TriggerKey: "mech:sqlite-lock", MatchTokens: "go", EffectiveW: 0.65, HitCount: 3, Lesson: "工程坑一：SQLite 并发锁"},
			{TriggerKey: "mech:inode-swap", MatchTokens: "go", EffectiveW: 0.55, HitCount: 2, Lesson: "工程坑二：快照 inode 切换"},
		},
	}

	res := opening.Render(cfg, st, opening.Options{
		Scope:       "repo:acme/sync-bus",
		StackTokens: []string{"go", "mcp"},
		Now:         now,
	})
	// Generic tool marks capped to at most 1 and ranked AFTER engineering/domain marks.
	if strings.Contains(res.XML, "tool:generic-b") {
		t.Fatalf("expected at most 1 generic tool:* mark:\n%s", res.XML)
	}
	idxEng1 := strings.Index(res.XML, "mech:sqlite-lock")
	idxEng2 := strings.Index(res.XML, "mech:inode-swap")
	idxRepoTool := strings.Index(res.XML, "tool:repo-bound")
	idxGenTool := strings.Index(res.XML, "tool:generic-a")
	if idxEng1 < 0 || idxEng2 < 0 || idxRepoTool < 0 || idxGenTool < 0 {
		t.Fatalf("missing expected marks:\n%s", res.XML)
	}
	if idxGenTool < idxEng1 || idxGenTool < idxEng2 || idxGenTool < idxRepoTool {
		t.Fatalf("generic tool:* mark ranked ahead of engineering/scope marks:\n%s", res.XML)
	}

	// Under tight Section 2 budget, generic tool:* yields while up to 2 engineering marks stay protected.
	cfg.Budgets.Section2Max = 70
	tight := opening.Render(cfg, st, opening.Options{
		Scope:       "repo:acme/sync-bus",
		StackTokens: []string{"go", "mcp"},
		Now:         now,
	})
	if strings.Contains(tight.XML, "tool:generic-a") {
		t.Fatalf("expected generic tool mark dropped under tight budget:\n%s", tight.XML)
	}
	if !strings.Contains(tight.XML, "tool:repo-bound") || !strings.Contains(tight.XML, "mech:sqlite-lock") {
		t.Fatalf("expected top 2 engineering marks protected:\n%s", tight.XML)
	}
}

func TestPreferenceDedupL1L2RadarAndScopeAwareProposals(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	nowMs := now.UnixMilli()
	cfg := config.DefaultConfig(config.ProfileCompanion)
	const scope = "repo:acme/sync-bus"

	st := &spine.State{
		Rev: 99,
		SlotRules: []spine.SlotRule{
			{SlotKey: "lex:sb", Active: true, Domain: "work", Category: "lexicon", Statement: "同步层=sync-bus|acme/sync-bus"},
			{SlotKey: "pref:dup-anchor", Active: true, Domain: "work", Category: "preference", Statement: "偏好一：优先单写者串行落盘", AuthorityAnchor: "h8c://n/s#id10", DecidedAt: nowMs - 1000},
			{SlotKey: "pref:dup-text", Active: true, Domain: "work", Category: "preference", Statement: "偏好二：热路径严格禁止网络请求和阻塞调用", AuthorityAnchor: "h8c://n/s#id11", DecidedAt: nowMs - 2000},
		},
		EventNotes: []spine.EventNote{
			// Duplicate by AuthorityAnchor -> skipped in interactive, kept in worker (where prefs are omitted).
			{ID: "n_dup_anchor", Scope: scope, Domain: "work", DayLocal: "2026-12-28", StatusTag: "decided", OccurredAt: nowMs - 1000, Title: "重复锚点", Decision: "单写者落盘规范", AuthorityAnchor: "h8c://n/s#id10"},
			// Duplicate by normalized Decision substring -> skipped in interactive.
			{ID: "n_dup_text", Scope: scope, Domain: "work", DayLocal: "2026-12-28", StatusTag: "decided", OccurredAt: nowMs - 2000, Title: "重复正文", Decision: "热路径严格禁止网络请求和阻塞调用", AuthorityAnchor: "h8c://n/s#id99"},
			// Older query-matching note that should jump into L1 when queried.
			{ID: "n_query_hit", Scope: scope, Domain: "work", DayLocal: "2026-12-01", StatusTag: "decided", OccurredAt: nowMs - 20*86400000, Title: "", Decision: "在 pkg/opening/rank.go 中保留纯 Go 确定性排序并在两毫秒内完成全部候选评分", AuthorityAnchor: "h8c://n/s#id200"},
		},
		Proposals: []spine.Proposal{
			{ID: "prop_match_lex", Domain: "work", Status: "pending", Kind: "rule_update", CreatedAt: nowMs - 100, Summary: "更新同步层快照校验策略", Anchors: []string{"h8c://n/s#id1"}},
			{ID: "prop_other_org_sibling", Domain: "work", Status: "pending", Kind: "rule_update", CreatedAt: nowMs - 200, Summary: "调整 acme-console 前端快捷键", Anchors: []string{"h8c://n/s#id2"}},
			{ID: "prop_unrelated", Domain: "work", Status: "pending", Kind: "rule_update", CreatedAt: nowMs - 300, Summary: "调整浏览器扩展默认配置", Anchors: []string{"h8c://n/s#id3"}},
		},
	}
	for i := range 12 {
		st.EventNotes = append(st.EventNotes, spine.EventNote{
			ID:              fmt.Sprintf("n_reg_%02d", i),
			Scope:           scope,
			Domain:          "work",
			DayLocal:        "2026-12-27",
			StatusTag:       "decided",
			OccurredAt:      nowMs - int64(i+1)*3600000,
			Title:           fmt.Sprintf("常规决定 %02d", i),
			Decision:        fmt.Sprintf("常规工程决定内容 %02d", i),
			AuthorityAnchor: fmt.Sprintf("h8c://n/s#id3%02d", i),
		})
	}

	// Interactive render with query.
	res := opening.Render(cfg, st, opening.Options{
		Scope: scope,
		Query: "check pkg/opening/rank.go",
		Now:   now,
	})
	if strings.Contains(res.XML, "n_dup_anchor") || strings.Contains(res.XML, "n_dup_text") {
		t.Fatalf("duplicate preference notes leaked into interactive opening:\n%s", res.XML)
	}
	if res.Sections.NotesIncluded != 5 || res.Sections.NotesRadarIncluded != 8 || res.Sections.NotesFolded != 0 {
		t.Fatalf("expected 5 L1 + 8 L2 radar + 0 folded, got %+v\n%s", res.Sections, res.XML)
	}
	// Newest 2 verified decided notes (n_reg_00, n_reg_01) AND query hit (n_query_hit) must be in L1 & ShownIDs.
	for _, id := range []string{"n_reg_00", "n_reg_01", "n_query_hit"} {
		if !slices.Contains(res.ShownIDs, id) {
			t.Fatalf("expected %s in ShownIDs %v", id, res.ShownIDs)
		}
	}
	// Radar-only note must NOT appear in ShownIDs so mid-epoch TurnRecall can expand it.
	if slices.Contains(res.ShownIDs, "n_reg_11") {
		t.Fatalf("radar-only note n_reg_11 must not be in ShownIDs: %v", res.ShownIDs)
	}
	// Scope-aware proposals: lexicon-matched renders full (without inline h8c://), sibling/unrelated collapse cleanly.
	if !strings.Contains(res.XML, "prop_match_lex") || !strings.Contains(res.XML, "更新同步层快照校验策略") {
		t.Fatalf("expected lexicon-matched proposal rendered full:\n%s", res.XML)
	}
	wantCollapse := "- 另有 2 条跨场域待批提案 (prop_other_org_sibling, prop_unrelated)，闲时可调 h8s_recall 审阅。"
	if !strings.Contains(res.XML, wantCollapse) {
		t.Fatalf("expected cross-scope proposals collapsed as %q:\n%s", wantCollapse, res.XML)
	}
	if strings.Contains(res.XML, "h8c://") {
		t.Fatalf("unexpected inline provenance URI in opening:\n%s", res.XML)
	}

	// Worker render: 3 L1 + remaining in worker radar (<=25), keeps newest 1 + query hit, no pref dedup.
	workerRes := opening.Render(cfg, st, opening.Options{
		Mode:  "worker",
		Scope: scope,
		Query: "check pkg/opening/rank.go",
		Now:   now,
	})
	if workerRes.Sections.NotesIncluded != 3 || workerRes.Sections.NotesRadarIncluded != 12 {
		t.Fatalf("worker expected 3 L1 + 12 radar, got %+v", workerRes.Sections)
	}
	if !strings.Contains(workerRes.XML, `[本场域历史定论雷达 · 调 h8s_recall("<id>") 展开]`) || !slices.Contains(workerRes.ShownIDs, "n_query_hit") {
		t.Fatalf("worker radar or query hit missing:\n%s", workerRes.XML)
	}
	if workerRes.EstimatedTokens != guard.EstimateTokens(workerRes.XML) || workerRes.EstimatedTokens > cfg.Budgets.WorkerTotal {
		t.Fatalf("worker token invariant failed: %d vs %d (budget %d)", workerRes.EstimatedTokens, guard.EstimateTokens(workerRes.XML), cfg.Budgets.WorkerTotal)
	}
}

func TestRenderTurnRecallBoundedUnseenAndDomainIsolated(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	nowMs := now.UnixMilli()
	cfg := config.DefaultConfig(config.ProfileCompanion)

	st := &spine.State{
		EventNotes: []spine.EventNote{
			{
				ID: "n_seen", Scope: "repo:acme/app", Domain: "work", DayLocal: "2026-12-27", StatusTag: "decided",
				OccurredAt: nowMs - 1000, Title: "Seen sqlite", Decision: "pkg/spine/reader.go busy_timeout seen", Premise: "local",
				AuthorityAnchor: "h8c://desk/codex:s1#id1",
			},
			{
				ID: "n_unseen_work", Scope: "repo:acme/other", Domain: "work", DayLocal: "2026-12-26", StatusTag: "decided",
				OccurredAt: nowMs - 2000, Title: "Cross-repo sqlite", Decision: "pkg/spine/reader.go uses mode=ro&immutable=1", Premise: "macOS & Linux",
				AuthorityAnchor: "h8c://desk/codex:s2#id9",
			},
			{
				ID: "n_secret_life", Scope: "workspace:notes", Domain: "life", DayLocal: "2026-12-26", StatusTag: "decided",
				OccurredAt: nowMs - 1500, Title: "Private life note", Decision: "pkg/spine/reader.go private life detail", Premise: "personal",
				AuthorityAnchor: "h8c://desk/codex:life#id3",
			},
		},
		Marks: []spine.Mark{
			{
				TriggerKey: "mech:reader-lock", MatchTokens: "go,sqlite", EffectiveW: 0.9, LastHitAt: nowMs - 500,
				Lesson: "Never share writer conn in pkg/spine/reader.go", Anchors: []string{"h8c://desk/codex:s3#id4"},
			},
		},
	}

	// Routine prompt returns empty.
	if empty := opening.RenderTurnRecall(cfg, st, opening.TurnRecallOptions{
		Scope: "repo:acme/app", Query: "好的，跑一下测试", Now: now,
	}); empty.XML != "" || len(empty.IncludedIDs) != 0 {
		t.Fatalf("routine prompt must return empty TurnRecall, got %+v", empty)
	}

	// High-confidence query excludes seen IDs, isolates life domain in repo:*, includes anchor & premise.
	got := opening.RenderTurnRecall(cfg, st, opening.TurnRecallOptions{
		Scope:      "repo:acme/app",
		Query:      "inspect pkg/spine/reader.go",
		ExcludeIDs: []string{"n_seen"},
		Now:        now,
	})
	if got.XML == "" || got.EstimatedTokens != guard.EstimateTokens(got.XML) || got.EstimatedTokens > cfg.Budgets.TailRecallMax {
		t.Fatalf("invalid TurnRecall result: %+v", got)
	}
	for _, want := range []string{"<spine_turn_recall>", "id=n_unseen_work", "前提：macOS & Linux", "h8c://desk/codex:s2#id9", "id=mark:mech:reader-lock", "h8c://desk/codex:s3#id4"} {
		if !strings.Contains(got.XML, want) {
			t.Fatalf("missing %q in TurnRecall:\n%s", want, got.XML)
		}
	}
	for _, absent := range []string{"n_seen", "n_secret_life", "private life detail"} {
		if strings.Contains(got.XML, absent) {
			t.Fatalf("unexpected %q in TurnRecall:\n%s", absent, got.XML)
		}
	}

	// Disabling via TailRecallMax == 0 returns empty.
	cfgZero := *cfg
	cfgZero.Budgets.TailRecallMax = 0
	if disabled := opening.RenderTurnRecall(&cfgZero, st, opening.TurnRecallOptions{
		Scope: "repo:acme/app", Query: "inspect pkg/spine/reader.go", Now: now,
	}); disabled.XML != "" {
		t.Fatalf("TailRecallMax=0 must disable TurnRecall, got %q", disabled.XML)
	}
}

func TestPendingNotesExcludedFromRadarAndTaggedInTurnRecall(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	nowMs := now.UnixMilli()
	cfg := config.DefaultConfig(config.ProfileCompanion)
	const scope = "repo:acme/pending-check"

	st := &spine.State{
		Rev: 20,
		EventNotes: []spine.EventNote{
			{
				ID: "n_pending_verify", Scope: scope, Domain: "work", DayLocal: "2026-12-20", StatusTag: "decided",
				PendingVerify: true, OccurredAt: nowMs - 10*86400000,
				Title: "未核定决定", Decision: "pkg/opening/turn_recall.go pending verify rule", Premise: "MCP overlay",
				AuthorityAnchor: "mcp:pending",
			},
			{
				ID: "n_pending_retract", Scope: scope, Domain: "work", DayLocal: "2026-12-21", StatusTag: "decided",
				PendingRetract: true, OccurredAt: nowMs - 9*86400000,
				Title: "拟撤回决定", Decision: "pkg/opening/turn_recall.go pending retract rule", Premise: "old",
				AuthorityAnchor: "h8c://desk/codex:s1#id9",
			},
		},
	}
	// Add 6 verified decided notes newer than the pending ones so pending notes fall beyond L1 (5).
	for i := range 6 {
		st.EventNotes = append(st.EventNotes, spine.EventNote{
			ID: fmt.Sprintf("n_ver_%02d", i), Scope: scope, Domain: "work", DayLocal: "2026-12-28",
			StatusTag: "decided", OccurredAt: nowMs - int64(i+1)*3600000,
			Title: fmt.Sprintf("已核定决定 %02d", i), Decision: fmt.Sprintf("已确认决策 %02d", i),
			AuthorityAnchor: fmt.Sprintf("h8c://desk/codex:v%d#id1", i),
		})
	}

	// L2 Radar must exclude PendingVerify and PendingRetract notes (only n_ver_05 enters radar).
	res := opening.Render(cfg, st, opening.Options{Scope: scope, Now: now})
	if res.Sections.NotesIncluded != 5 || res.Sections.NotesRadarIncluded != 1 || res.Sections.NotesFolded != 2 {
		t.Fatalf("expected 5 L1, 1 verified radar, 2 folded pending notes; got %+v\n%s", res.Sections, res.XML)
	}
	if strings.Contains(res.XML, "n_pending_verify") || strings.Contains(res.XML, "n_pending_retract") {
		t.Fatalf("pending notes must not appear in L2 radar as confirmed decisions:\n%s", res.XML)
	}

	// TurnRecall in interactive mode preserves 待核 / 待核·拟撤回 tags; worker mode excludes them.
	inter := opening.RenderTurnRecall(cfg, st, opening.TurnRecallOptions{
		Mode: "interactive", Scope: scope, Query: "check pkg/opening/turn_recall.go", Now: now,
	})
	if !strings.Contains(inter.XML, "id=n_pending_verify · 待核") || !strings.Contains(inter.XML, "id=n_pending_retract · 待核·拟撤回") {
		t.Fatalf("interactive TurnRecall must preserve pending authority tags:\n%s", inter.XML)
	}
	worker := opening.RenderTurnRecall(cfg, st, opening.TurnRecallOptions{
		Mode: "worker", Scope: scope, Query: "check pkg/opening/turn_recall.go", Now: now,
	})
	if worker.XML != "" {
		t.Fatalf("worker TurnRecall must exclude PendingVerify/PendingRetract notes, got:\n%s", worker.XML)
	}
}
