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
	var collapsedLine string
	for _, line := range strings.Split(res.XML, "\n") {
		if strings.Contains(line, "prop_other_org_sibling") {
			collapsedLine = line
			break
		}
	}
	if collapsedLine == "" || !strings.Contains(collapsedLine, "prop_unrelated") || !strings.Contains(collapsedLine, "h8s_recall") {
		t.Fatalf("expected cross-scope proposals collapsed into a single h8s_recall summary line:\n%s", res.XML)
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
	if !strings.Contains(workerRes.XML, "h8s_recall") || !strings.Contains(workerRes.XML, "n_reg_11") || !slices.Contains(workerRes.ShownIDs, "n_query_hit") {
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
			{ID: "n_seen", Scope: "repo:acme/app", Domain: "work", DayLocal: "2026-12-27", StatusTag: "decided", OccurredAt: nowMs - 1000, Title: "Seen sqlite", Decision: "pkg/spine/reader.go busy_timeout seen", Premise: "local", AuthorityAnchor: "h8c://desk/codex:s1#id1"},
			{ID: "n_unseen_work", Scope: "repo:acme/other", Domain: "work", DayLocal: "2026-12-26", StatusTag: "decided", OccurredAt: nowMs - 2000, Title: "Cross-repo sqlite", Decision: "pkg/spine/reader.go uses mode=ro&immutable=1", Premise: "macOS & Linux", AuthorityAnchor: "h8c://desk/codex:s2#id9"},
			{ID: "n_secret_life", Scope: "workspace:notes", Domain: "life", DayLocal: "2026-12-26", StatusTag: "decided", OccurredAt: nowMs - 1500, Title: "Private life note", Decision: "pkg/spine/reader.go private life detail", Premise: "personal", AuthorityAnchor: "h8c://desk/codex:life#id3"},
		},
		Marks: []spine.Mark{{TriggerKey: "mech:reader-lock", MatchTokens: "go,sqlite", EffectiveW: 0.9, LastHitAt: nowMs - 500, Lesson: "Never share writer conn in pkg/spine/reader.go", Anchors: []string{"h8c://desk/codex:s3#id4"}}},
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

func TestRenderTurnRecallSuppressesSyntheticAndEnvelopeNonHumanTurns(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	nowMs := now.UnixMilli()
	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.EnvelopeRules.AgentMessageRegexes = []string{`^Relay:`}
	cfg.EnvelopeRules.SystemMessageRegexes = []string{`^\[SYS-NOTICE\]`}
	cfg.EnvelopeRules.ScheduledFirstMessageRegex = `^Cron:`
	cfg.EnvelopeRules.StripBlockRegexes = []string{`(?is)<custom_meta>.*?</custom_meta>`}

	st := &spine.State{
		EventNotes: []spine.EventNote{
			{ID: "n_reader", Scope: "repo:acme/other", Domain: "work", DayLocal: "2026-12-26", StatusTag: "decided", OccurredAt: nowMs - 2000, Title: "SQLite 只读连接", Decision: "pkg/spine/reader.go uses mode=ro&immutable=1", AuthorityAnchor: "h8c://desk/codex:s2#id9"},
		},
	}

	suppressed := []struct {
		name  string
		query string
	}{
		{"voice_prewarm", "[Voice Prewarm Standby]\ninspect pkg/spine/reader.go"},
		{"bus_wakeup", "<session_fold_opening>pkg/spine/reader.go</session_fold_opening>\n[Bus Wakeup · id=1] inspect pkg/spine/reader.go"},
		{"system_prefix", "[来自 system: scheduler] inspect pkg/spine/reader.go"},
		{"envelope_agent", "Relay: inspect pkg/spine/reader.go"},
		{"envelope_agent_after_synthetic_wrapper", "<session_fold_opening>old</session_fold_opening>\n<inbound_message id=\"m2\" />Relay: inspect pkg/spine/reader.go"},
		{"envelope_system", "[SYS-NOTICE] inspect pkg/spine/reader.go"},
		{"envelope_schedule", "Cron: inspect pkg/spine/reader.go"},
		{"unattended_presence", "inspect pkg/spine/reader.go\n<turn_presence mode=\"unattended\">idle</turn_presence>"},
		{"stripped_block_routine_tail", "<custom_meta>pkg/spine/reader.go</custom_meta>\n好的，跑一下测试"},
	}
	for _, tc := range suppressed {
		t.Run("suppress_"+tc.name, func(t *testing.T) {
			if got := opening.RenderTurnRecall(cfg, st, opening.TurnRecallOptions{
				Scope: "repo:acme/app", Query: tc.query, Now: now,
			}); got.XML != "" || len(got.IncludedIDs) != 0 {
				t.Fatalf("%s must suppress TurnRecall, got %+v", tc.name, got)
			}
		})
	}

	allowed := []struct {
		name  string
		query string
	}{
		{"inbound_and_voice_hint", `<inbound_message id="u1" />[Voice Mode active: duplex] inspect pkg/spine/reader.go`},
		{"prose_discussing_prewarm", "排查 [Voice Prewarm Standby] 为什么会误命中 pkg/spine/reader.go"},
	}
	for _, tc := range allowed {
		t.Run("allow_"+tc.name, func(t *testing.T) {
			got := opening.RenderTurnRecall(cfg, st, opening.TurnRecallOptions{
				Scope: "repo:acme/app", Query: tc.query, Now: now,
			})
			if !strings.Contains(got.XML, "id=n_reader") {
				t.Fatalf("%s expected n_reader recall, got %+v", tc.name, got)
			}
		})
	}
}

func TestPendingAndNonDecidedNotesExcludedFromRadarAndTurnRecall(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	nowMs := now.UnixMilli()
	cfg := config.DefaultConfig(config.ProfileCompanion)
	const scope = "repo:acme/pending-check"

	st := &spine.State{
		Rev: 20,
		EventNotes: []spine.EventNote{
			{ID: "n_pending_verify", Scope: scope, Domain: "work", DayLocal: "2026-12-20", StatusTag: "decided", PendingVerify: true, OccurredAt: nowMs - 10*86400000, Title: "未核定决定", Decision: "pkg/opening/turn_recall.go pending verify rule", Premise: "MCP overlay", AuthorityAnchor: "mcp:pending"},
			{ID: "n_pending_retract", Scope: scope, Domain: "work", DayLocal: "2026-12-21", StatusTag: "decided", PendingRetract: true, OccurredAt: nowMs - 9*86400000, Title: "拟撤回决定", Decision: "pkg/opening/turn_recall.go pending retract rule", Premise: "old", AuthorityAnchor: "h8c://desk/codex:s1#id9"},
			{ID: "n_proposed_draft", Scope: scope, Domain: "work", DayLocal: "2026-12-22", StatusTag: "proposed_unconfirmed", OccurredAt: nowMs - 8*86400000, Title: "未确认草案", Decision: "pkg/opening/turn_recall.go proposed draft"},
			{ID: "n_impl_unverified", Scope: scope, Domain: "work", DayLocal: "2026-12-23", StatusTag: "implemented_unverified", OccurredAt: nowMs - 7*86400000, Title: "未核验实现", Decision: "pkg/opening/turn_recall.go unverified impl"},
			{ID: "n_paused", Scope: scope, Domain: "work", DayLocal: "2026-12-24", StatusTag: "paused_by_context", OccurredAt: nowMs - 6*86400000, Title: "暂停项", Decision: "pkg/opening/turn_recall.go paused work"},
			{ID: "n_abandoned", Scope: scope, Domain: "work", DayLocal: "2026-12-25", StatusTag: "abandoned_dead_end", OccurredAt: nowMs - 5*86400000, Title: "废弃路线", Decision: "pkg/opening/turn_recall.go dead end"},
		},
	}
	// Add 6 verified decided notes newer than the pending/draft ones so only verified notes fill L1 (5) + L2 (1).
	for i := range 6 {
		st.EventNotes = append(st.EventNotes, spine.EventNote{
			ID: fmt.Sprintf("n_ver_%02d", i), Scope: scope, Domain: "work", DayLocal: "2026-12-28",
			StatusTag: "decided", OccurredAt: nowMs - int64(i+1)*3600000,
			Title: fmt.Sprintf("已核定决定 %02d", i), Decision: fmt.Sprintf("已确认决策 %02d", i),
			AuthorityAnchor: fmt.Sprintf("h8c://desk/codex:v%d#id1", i),
		})
	}

	// L2 Radar must exclude PendingVerify, PendingRetract, and all non-decided notes (only n_ver_05 enters radar).
	res := opening.Render(cfg, st, opening.Options{Scope: scope, Now: now})
	if res.Sections.NotesIncluded != 5 || res.Sections.NotesRadarIncluded != 1 || res.Sections.NotesFolded != 6 {
		t.Fatalf("expected 5 L1, 1 verified radar, 6 folded non-decided/pending notes; got %+v\n%s", res.Sections, res.XML)
	}
	for _, excluded := range []string{"n_pending_verify", "n_pending_retract", "n_proposed_draft", "n_impl_unverified", "n_paused", "n_abandoned"} {
		if strings.Contains(res.XML, excluded) {
			t.Fatalf("%s must not appear in L1/L2:\n%s", excluded, res.XML)
		}
	}

	// RenderTurnRecall must exclude pending and non-decided drafts in ALL modes (interactive and worker).
	for _, mode := range []string{"interactive", "worker"} {
		got := opening.RenderTurnRecall(cfg, st, opening.TurnRecallOptions{
			Mode: mode, Scope: scope, Query: "check pkg/opening/turn_recall.go", Now: now,
		})
		if got.XML != "" {
			t.Fatalf("%s TurnRecall must exclude pending and non-decided notes, got:\n%s", mode, got.XML)
		}
	}

	// Adding a verified decided note matching the query surfaces cleanly in both interactive and worker TurnRecall.
	st.EventNotes = append(st.EventNotes, spine.EventNote{
		ID: "n_ver_turn_recall", Scope: scope, Domain: "work", DayLocal: "2026-12-27",
		StatusTag: "decided", OccurredAt: nowMs - 24*3600000,
		Title: "瞬态补注定论", Decision: "pkg/opening/turn_recall.go 仅投送已核定 decided 便签",
		AuthorityAnchor: "h8c://desk/codex:tr#id5",
	})
	for _, mode := range []string{"interactive", "worker"} {
		got := opening.RenderTurnRecall(cfg, st, opening.TurnRecallOptions{
			Mode: mode, Scope: scope, Query: "check pkg/opening/turn_recall.go", Now: now,
		})
		if !strings.Contains(got.XML, "id=n_ver_turn_recall") {
			t.Fatalf("%s TurnRecall failed to surface verified decided note:\n%s", mode, got.XML)
		}
		for _, excluded := range []string{"n_pending_verify", "n_pending_retract", "n_proposed_draft", "n_impl_unverified", "n_paused", "n_abandoned"} {
			if strings.Contains(got.XML, excluded) {
				t.Fatalf("%s TurnRecall leaked %s:\n%s", mode, excluded, got.XML)
			}
		}
	}
}

func TestOpeningL1CapsRecentInFlightAndProtectsDecided(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	nowMs := now.UnixMilli()
	cfg := config.DefaultConfig(config.ProfileCompanion)
	const scope = "repo:acme/l1-guard"

	// Newest verified decided is 24h ago; add 5 verified decided notes total,
	// plus older/stale query-matching drafts, plus 3 recent post-decision drafts, plus a PendingRetract draft.
	st := &spine.State{
		Rev: 30,
		EventNotes: []spine.EventNote{
			// 5 verified decided notes (newest at now-24h).
			{ID: "n_dec_0", Scope: scope, Domain: "work", DayLocal: "2026-12-27", StatusTag: "decided", OccurredAt: nowMs - 24*3600000, Title: "定论零", Decision: "核心架构定论零", AuthorityAnchor: "h8c://desk/c:0#id1"},
			{ID: "n_dec_1", Scope: scope, Domain: "work", DayLocal: "2026-12-26", StatusTag: "decided", OccurredAt: nowMs - 48*3600000, Title: "定论一", Decision: "核心架构定论一", AuthorityAnchor: "h8c://desk/c:1#id1"},
			{ID: "n_dec_2", Scope: scope, Domain: "work", DayLocal: "2026-12-25", StatusTag: "decided", OccurredAt: nowMs - 72*3600000, Title: "定论二", Decision: "核心架构定论二", AuthorityAnchor: "h8c://desk/c:2#id1"},
			{ID: "n_dec_3", Scope: scope, Domain: "work", DayLocal: "2026-12-24", StatusTag: "decided", OccurredAt: nowMs - 96*3600000, Title: "定论三", Decision: "pkg/opening/opening.go 定论三", AuthorityAnchor: "h8c://desk/c:3#id1"},
			{ID: "n_dec_4", Scope: scope, Domain: "work", DayLocal: "2026-12-23", StatusTag: "decided", OccurredAt: nowMs - 120*3600000, Title: "定论四", Decision: "核心架构定论四", AuthorityAnchor: "h8c://desk/c:4#id1"},
			// Older query-matching process cards (<= newestDecidedAt or > 72h): must NEVER enter L1.
			{ID: "n_old_draft_a", Scope: scope, Domain: "work", DayLocal: "2026-12-26", StatusTag: "proposed_unconfirmed", OccurredAt: nowMs - 30*3600000, Title: "旧过程卡 A", Decision: "pkg/opening/opening.go 旧过程草案 A"},
			{ID: "n_old_draft_b", Scope: scope, Domain: "work", DayLocal: "2026-12-24", StatusTag: "implemented_unverified", OccurredAt: nowMs - 80*3600000, Title: "超期过程卡 B", Decision: "pkg/opening/opening.go 超期未核实现 B"},
			// PendingRetract recent draft (> newestDecidedAt, <= 72h): must NEVER enter L1.
			{ID: "n_retract_draft", Scope: scope, Domain: "work", DayLocal: "2026-12-28", StatusTag: "implemented_unverified", PendingRetract: true, OccurredAt: nowMs - 10*60000, Title: "拟撤回过程卡", Decision: "pkg/opening/opening.go 拟撤回草稿"},
			// 3 recent post-decision in-flight drafts (> newestDecidedAt, <= 72h): at most 1 slot total in interactive L1.
			{ID: "n_inflight_1", Scope: scope, Domain: "work", DayLocal: "2026-12-28", StatusTag: "implemented_unverified", OccurredAt: nowMs - 1*3600000, Title: "在途进展一", Decision: "最新在途实现一"},
			{ID: "n_inflight_2", Scope: scope, Domain: "work", DayLocal: "2026-12-28", StatusTag: "proposed_unconfirmed", OccurredAt: nowMs - 2*3600000, Title: "在途进展二", Decision: "pkg/opening/opening.go 在途进展二"},
			{ID: "n_inflight_3", Scope: scope, Domain: "work", DayLocal: "2026-12-28", StatusTag: "paused_by_context", OccurredAt: nowMs - 3*3600000, Title: "在途进展三", Decision: "pkg/opening/opening.go 在途进展三"},
		},
	}

	// 1. Scoped interactive without query: 4 decided + at most 1 newest post-decision in-flight (n_inflight_1), 1 remaining decided in radar.
	noQuery := opening.Render(cfg, st, opening.Options{Scope: scope, Now: now})
	if noQuery.Sections.NotesIncluded != 5 || noQuery.Sections.NotesRadarIncluded != 1 {
		t.Fatalf("no-query interactive expected 5 L1 + 1 radar, got %+v\n%s", noQuery.Sections, noQuery.XML)
	}
	if !slices.Contains(noQuery.ShownIDs, "n_inflight_1") {
		t.Fatalf("expected newest post-decision in-flight note in L1: %v", noQuery.ShownIDs)
	}
	for _, blocked := range []string{"n_old_draft_a", "n_old_draft_b", "n_retract_draft", "n_inflight_2", "n_inflight_3"} {
		if strings.Contains(noQuery.XML, blocked) {
			t.Fatalf("no-query opening leaked %s:\n%s", blocked, noQuery.XML)
		}
	}

	// 2. Scoped interactive WITH query matching older drafts & multiple in-flight drafts:
	// old/retract drafts stay excluded, at most 1 in-flight slot used, decided hit n_dec_3 promoted into L1.
	withQuery := opening.Render(cfg, st, opening.Options{Scope: scope, Query: "inspect pkg/opening/opening.go", Now: now})
	if withQuery.Sections.NotesIncluded != 5 || withQuery.Sections.NotesRadarIncluded != 1 {
		t.Fatalf("query interactive expected 5 L1 + 1 radar, got %+v\n%s", withQuery.Sections, withQuery.XML)
	}
	if !slices.Contains(withQuery.ShownIDs, "n_dec_3") {
		t.Fatalf("expected query-matched decided n_dec_3 in L1: %v", withQuery.ShownIDs)
	}
	inFlightShown := 0
	for _, id := range []string{"n_inflight_1", "n_inflight_2", "n_inflight_3"} {
		if slices.Contains(withQuery.ShownIDs, id) {
			inFlightShown++
		}
	}
	if inFlightShown > 1 {
		t.Fatalf("expected at most 1 in-flight note in L1, got %d (%v)", inFlightShown, withQuery.ShownIDs)
	}
	for _, blocked := range []string{"n_old_draft_a", "n_old_draft_b", "n_retract_draft"} {
		if strings.Contains(withQuery.XML, blocked) {
			t.Fatalf("query opening leaked %s:\n%s", blocked, withQuery.XML)
		}
	}

	// 3. PendingVerify and PendingRetract decided notes must NOT crowd out 5 confirmed decided notes (with or without query),
	// while an authoritative PendingRetract decided note still backfills unused L1 capacity when confirmed slots are open.
	pendingSt := &spine.State{
		Rev: 32,
		EventNotes: []spine.EventNote{
			{ID: "n_c0", Scope: scope, Domain: "work", DayLocal: "2026-12-27", StatusTag: "decided", OccurredAt: nowMs - 24*3600000, Title: "已确认零", Decision: "已确认决定零", AuthorityAnchor: "h8c://desk/c:0#id1"},
			{ID: "n_c1", Scope: scope, Domain: "work", DayLocal: "2026-12-26", StatusTag: "decided", OccurredAt: nowMs - 48*3600000, Title: "已确认一", Decision: "已确认决定一", AuthorityAnchor: "h8c://desk/c:1#id1"},
			{ID: "n_c2", Scope: scope, Domain: "work", DayLocal: "2026-12-25", StatusTag: "decided", OccurredAt: nowMs - 72*3600000, Title: "已确认二", Decision: "已确认决定二", AuthorityAnchor: "h8c://desk/c:2#id1"},
			{ID: "n_c3", Scope: scope, Domain: "work", DayLocal: "2026-12-24", StatusTag: "decided", OccurredAt: nowMs - 96*3600000, Title: "已确认三", Decision: "已确认决定三", AuthorityAnchor: "h8c://desk/c:3#id1"},
			{ID: "n_c4", Scope: scope, Domain: "work", DayLocal: "2026-12-23", StatusTag: "decided", OccurredAt: nowMs - 120*3600000, Title: "已确认四", Decision: "已确认决定四", AuthorityAnchor: "h8c://desk/c:4#id1"},
			{ID: "n_pv_newer", Scope: scope, Domain: "work", DayLocal: "2026-12-28", StatusTag: "decided", PendingVerify: true, OccurredAt: nowMs - 1*3600000, Title: "待核新决定", Decision: "pkg/opening/opening.go 待核 MCP 决定"},
			{ID: "n_pr_newer", Scope: scope, Domain: "work", DayLocal: "2026-12-28", StatusTag: "decided", PendingRetract: true, OccurredAt: nowMs - 2*3600000, Title: "拟撤回新决定", Decision: "pkg/opening/opening.go 拟撤回权威决定", AuthorityAnchor: "h8c://desk/c:9#id1"},
		},
	}
	for _, q := range []string{"", "inspect pkg/opening/opening.go"} {
		got := opening.Render(cfg, pendingSt, opening.Options{Scope: scope, Query: q, Now: now})
		if got.Sections.NotesIncluded != 5 || got.Sections.NotesRadarIncluded != 0 {
			t.Fatalf("query=%q expected all 5 confirmed decided in L1, got %+v\n%s", q, got.Sections, got.XML)
		}
		for _, want := range []string{"n_c0", "n_c1", "n_c2", "n_c3", "n_c4"} {
			if !slices.Contains(got.ShownIDs, want) {
				t.Fatalf("query=%q confirmed decided %s displaced by pending note: %v", q, want, got.ShownIDs)
			}
		}
		for _, blocked := range []string{"n_pv_newer", "n_pr_newer"} {
			if strings.Contains(got.XML, blocked) {
				t.Fatalf("query=%q pending decided %s crowded out confirmed L1 slots:\n%s", q, blocked, got.XML)
			}
		}
	}
	// With fewer than 5 confirmed notes, authoritative PendingRetract still backfills unused L1 slots (anti-hiding), while PendingVerify stays excluded.
	sparseSt := &spine.State{
		Rev: 33,
		EventNotes: []spine.EventNote{
			pendingSt.EventNotes[0], // 1 confirmed
			pendingSt.EventNotes[5], // PendingVerify
			pendingSt.EventNotes[6], // PendingRetract authoritative
		},
	}
	sparseRes := opening.Render(cfg, sparseSt, opening.Options{Scope: scope, Now: now})
	if !slices.Contains(sparseRes.ShownIDs, "n_c0") || !slices.Contains(sparseRes.ShownIDs, "n_pr_newer") || slices.Contains(sparseRes.ShownIDs, "n_pv_newer") {
		t.Fatalf("expected confirmed + authoritative PendingRetract backfill without PendingVerify, got %v", sparseRes.ShownIDs)
	}

	// 4. workspace:general query-matched L1 must require confirmed decided (!PendingVerify && !PendingRetract).
	genSt := &spine.State{
		Rev: 31,
		EventNotes: []spine.EventNote{
			{ID: "n_gen_draft", Scope: "workspace:general", Domain: "work", DayLocal: "2026-12-28", StatusTag: "proposed_unconfirmed", OccurredAt: nowMs - 1000, Title: "通用草案", Decision: "pkg/opening/opening.go draft"},
			{ID: "n_gen_pv", Scope: "workspace:general", Domain: "work", DayLocal: "2026-12-28", StatusTag: "decided", PendingVerify: true, OccurredAt: nowMs - 2000, Title: "通用待核", Decision: "pkg/opening/opening.go pending"},
			{ID: "n_gen_pr", Scope: "workspace:general", Domain: "work", DayLocal: "2026-12-28", StatusTag: "decided", PendingRetract: true, OccurredAt: nowMs - 3000, Title: "通用拟撤", Decision: "pkg/opening/opening.go retract"},
			{ID: "n_gen_ok", Scope: "workspace:general", Domain: "work", DayLocal: "2026-12-28", StatusTag: "decided", OccurredAt: nowMs - 4000, Title: "通用定论", Decision: "pkg/opening/opening.go confirmed"},
		},
	}
	genRes := opening.Render(cfg, genSt, opening.Options{Scope: "workspace:general", Query: "inspect pkg/opening/opening.go", Now: now})
	if genRes.Sections.NotesIncluded != 1 || !slices.Contains(genRes.ShownIDs, "n_gen_ok") {
		t.Fatalf("workspace:general expected only confirmed decided n_gen_ok in L1, got %+v shown=%v", genRes.Sections, genRes.ShownIDs)
	}
	for _, excluded := range []string{"n_gen_draft", "n_gen_pv", "n_gen_pr"} {
		if strings.Contains(genRes.XML, excluded) {
			t.Fatalf("workspace:general leaked %s:\n%s", excluded, genRes.XML)
		}
	}
}

func TestRenderTurnRecallLargeCorpusNoiseAndCrossTopicHits(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	nowMs := now.UnixMilli()
	cfg := config.DefaultConfig(config.ProfileCompanion)
	const scope = "repo:acme/app"

	st := &spine.State{
		Rev: 400,
		SlotRules: []spine.SlotRule{
			{SlotKey: "lex:h8c", Active: true, Domain: "work", Category: "lexicon", Statement: "h8c=hebi8xc|原片归档"},
		},
		EventNotes: []spine.EventNote{
			{ID: "n_oauth", Scope: "repo:acme/auth", Domain: "work", DayLocal: "2026-12-26", StatusTag: "decided", OccurredAt: nowMs - 2*86400000, Title: "OAuth 令牌续期", Decision: "oauth 令牌续期采用旋转刷新并撤销重放授权", AuthorityAnchor: "h8c://desk/c:o#id1"},
			{ID: "n_sqlite", Scope: "repo:acme/db", Domain: "work", DayLocal: "2026-12-25", StatusTag: "decided", OccurredAt: nowMs - 3*86400000, Title: "SQLite 触发器死锁", Decision: "sqlite 触发器死锁排查与 pkg/spine/reader.go busy_timeout 约束", AuthorityAnchor: "h8c://desk/c:s#id1"},
			{ID: "n_archive", Scope: "repo:acme/archive", Domain: "work", DayLocal: "2026-12-24", StatusTag: "decided", OccurredAt: nowMs - 4*86400000, Title: "hebi8xc 墓碑清理", Decision: "原片归档 tombstone 清理与单调水位线", AuthorityAnchor: "h8c://desk/c:a#id1"},
			{ID: "n_scatter", Scope: "repo:acme/misc", Domain: "work", DayLocal: "2026-12-23", StatusTag: "decided", OccurredAt: nowMs - 5*86400000, Title: "通用周报摘要", Decision: "今天顺手提到了量子纠缠与星际航行还有面板对齐和按钮渲染", AuthorityAnchor: "h8c://desk/c:m#id1"},
		},
		Marks: []spine.Mark{
			{TriggerKey: "mech:sqlite-lock", MatchTokens: "go,sqlite", EffectiveW: 0.9, LastHitAt: nowMs - 500, Lesson: "并发读取禁止复用写连接", Anchors: []string{"h8c://desk/c:lk#id1"}},
			{TriggerKey: "tool:ui-generic", MatchTokens: "canvas,webpack,sidebar", EffectiveW: 0.8, LastHitAt: nowMs - 500, Lesson: "常规前端构建日志提示", Anchors: []string{"h8c://desk/c:ui#id1"}},
		},
	}
	for i := range 410 {
		dec := "常规工程迭代与构建脚本维护 follow-up check"
		if i < 30 {
			dec += " 面板对齐 按钮渲染 样式调整"
		}
		st.EventNotes = append(st.EventNotes, spine.EventNote{
			ID:              fmt.Sprintf("n_bg_%03d", i),
			Scope:           scope,
			Domain:          "work",
			DayLocal:        "2026-12-20",
			StatusTag:       "decided",
			OccurredAt:      nowMs - int64(i+10)*3600000,
			Title:           fmt.Sprintf("常规日志 %03d", i),
			Decision:        dec,
			AuthorityAnchor: fmt.Sprintf("h8c://desk/c:bg%03d#id1", i),
		})
	}

	for _, noise := range []string{
		"先把刚才聊的那个页面布局改顺一点然后顺便帮我看看按钮渲染和面板对齐有没有歪掉",
		"can you double check the sidebar alignment and make sure follow-up notes read cleanly after refreshing",
		"ちょっと画面のレイアウトとボタンの表示を確認してもらえますか",
		"关于量子纠缠和星际航行这两个词只是顺手举例聊聊看今天要不要继续做前端",
		"帮我顺手看看 canvas 相关的显示问题是不是又出什么小毛病了",
	} {
		if got := opening.RenderTurnRecall(cfg, st, opening.TurnRecallOptions{Scope: scope, Query: noise, Now: now}); got.XML != "" {
			t.Errorf("noise query %q unexpectedly rendered TurnRecall:\n%s", noise, got.XML)
		}
	}

	for _, tc := range []struct {
		query  string
		wantID string
	}{
		{"OAuth 令牌续期", "id=n_oauth"},
		{"SQLite 触发器死锁", "id=n_sqlite"},
		{"pkg/spine/reader.go", "id=n_sqlite"},
		{"busy_timeout", "id=n_sqlite"},
		{"mech:sqlite-lock", "id=mark:mech:sqlite-lock"},
		{"h8c tombstone 清理", "id=n_archive"},
	} {
		got := opening.RenderTurnRecall(cfg, st, opening.TurnRecallOptions{Scope: scope, Query: tc.query, Now: now})
		if got.XML == "" || !strings.Contains(got.XML, tc.wantID) {
			t.Errorf("query %q: expected %s in TurnRecall, got:\n%s", tc.query, tc.wantID, got.XML)
		}
		if got.EstimatedTokens > 350 || got.EstimatedTokens != guard.EstimateTokens(got.XML) {
			t.Errorf("query %q: token budget violated (%d, xml=%d)", tc.query, got.EstimatedTokens, guard.EstimateTokens(got.XML))
		}
	}
}
