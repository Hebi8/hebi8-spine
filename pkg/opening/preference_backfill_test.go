package opening_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/pkg/opening"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

func TestPreferenceOrderingScopeAndRecencyBeatAlphabeticalSlotKey(t *testing.T) {
	t.Parallel()
	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.Budgets.Section2Max = 540
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	const anchor = "h8c://desk/codex:example-00000000-1111-2222-3333#id1"

	st := &spine.State{Rev: 12}
	for i := range 5 {
		st.SlotRules = append(st.SlotRules, spine.SlotRule{
			SlotKey:         fmt.Sprintf("redline:%02d", i),
			Active:          true,
			Domain:          "work",
			ScopeFilter:     "*",
			Category:        "redline",
			Statement:       fmt.Sprintf("红线约束%d：未获确认不得推送远端分支或发布生产构建产物", i),
			AuthorityAnchor: anchor,
			DecidedAt:       now.Add(-72 * time.Hour).UnixMilli(),
		})
	}
	st.SlotRules = append(st.SlotRules, spine.SlotRule{
		SlotKey:   "lexicon:core",
		Active:    true,
		Domain:    "work",
		Category:  "lexicon",
		Statement: "h8s=主体结构层",
		DecidedAt: now.Add(-72 * time.Hour).UnixMilli(),
	})

	// Eight older global preferences with alphabetically early slot_keys ("pref:aaa-*").
	for i := range 8 {
		st.SlotRules = append(st.SlotRules, spine.SlotRule{
			SlotKey:         fmt.Sprintf("pref:aaa-old-habit-%02d", i),
			Active:          true,
			Domain:          "work",
			ScopeFilter:     "*",
			Category:        "preference",
			Statement:       fmt.Sprintf("早期全局习惯%d：整理提交记录时附带完整模块影响说明与验证摘要", i),
			AuthorityAnchor: anchor,
			DecidedAt:       now.Add(-120 * time.Hour).UnixMilli(),
		})
	}

	// Newer global preference with alphabetically late slot_key ("pref:worker-*") plus scope-specific preference.
	st.SlotRules = append(st.SlotRules,
		spine.SlotRule{
			SlotKey:         "pref:worker-default-executor",
			Active:          true,
			Domain:          "work",
			ScopeFilter:     "*",
			Category:        "preference",
			Statement:       "最新全局派单分工：本月工程执行统一优先派持久化高阶执行模型",
			AuthorityAnchor: anchor,
			DecidedAt:       now.Add(-2 * time.Hour).UnixMilli(),
		},
		spine.SlotRule{
			SlotKey:         "pref:zzz-repo-specific",
			Active:          true,
			Domain:          "work",
			ScopeFilter:     "repo:acme/app",
			Category:        "preference",
			Statement:       "本仓专属偏好：优先保持单写者快照导出零副作用",
			AuthorityAnchor: anchor,
			DecidedAt:       now.Add(-48 * time.Hour).UnixMilli(),
		},
	)

	res := opening.Render(cfg, st, opening.Options{
		Scope: "repo:acme/app",
		Now:   now,
	})
	if !strings.Contains(res.XML, "本仓专属偏好") {
		t.Fatalf("expected exact-scope preference to survive first: %s", res.XML)
	}
	if !strings.Contains(res.XML, "最新全局派单分工") {
		t.Fatalf("expected newest global preference with 'w' slot_key to survive ahead of older 'a' keys: %s", res.XML)
	}
	if strings.Index(res.XML, "本仓专属偏好") > strings.Index(res.XML, "最新全局派单分工") {
		t.Fatalf("expected exact-scope preference ordered before global preference: %s", res.XML)
	}
	if got := guard.EstimateTokens(res.XML); res.EstimatedTokens != got {
		t.Fatalf("token mismatch: reported=%d measured=%d", res.EstimatedTokens, got)
	}

	// Verify static tier also prioritizes scope specificity and recency over alphabetical slot_key.
	staticRes := opening.Render(cfg, st, opening.Options{
		Tier:  opening.TierStatic,
		Scope: "repo:acme/app",
		Now:   now,
	})
	if !strings.Contains(staticRes.XML, "本仓专属偏好") || !strings.Contains(staticRes.XML, "最新全局派单分工") {
		t.Fatalf("expected static tier to include top scope/recent preferences within 1400 UTF-16 budget: %s", staticRes.XML)
	}
}

func TestWorkspaceGeneralFoldsCatchAllNotesAndBackfillsPreferences(t *testing.T) {
	t.Parallel()
	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.Budgets.Section2Max = 850
	now := time.Date(2026, 12, 16, 15, 0, 0, 0, time.UTC)
	const anchor = "h8c://desk/antigravity:example-11111111-2222-3333-4444#id9"

	st := &spine.State{Rev: 48}
	for i := range 7 {
		cat := "redline"
		if i < 2 {
			cat = "intentional"
		}
		st.SlotRules = append(st.SlotRules, spine.SlotRule{
			SlotKey:         fmt.Sprintf("hard:%02d", i),
			Active:          true,
			Domain:          "work",
			ScopeFilter:     "*",
			Category:        cat,
			Statement:       fmt.Sprintf("硬性基线%d：未经本人明确指令不得执行远端推送、发版打标或修改生产实例配置", i),
			AuthorityAnchor: anchor,
			DecidedAt:       now.Add(-96 * time.Hour).UnixMilli(),
		})
	}
	st.SlotRules = append(st.SlotRules,
		spine.SlotRule{
			SlotKey:   "lexicon:short",
			Active:    true,
			Domain:    "work",
			Category:  "lexicon",
			Statement: "h8c=原片归档 | h8s=主体结构层",
			DecidedAt: now.Add(-96 * time.Hour).UnixMilli(),
		},
		spine.SlotRule{
			SlotKey:         "pref:worker-default-executor",
			Active:          true,
			Domain:          "work",
			ScopeFilter:     "*",
			Category:        "preference",
			Statement:       "派单默认模型：本月工程实现与审查循环统一优先使用高阶持久化执行模型",
			AuthorityAnchor: anchor,
			DecidedAt:       now.Add(-1 * time.Hour).UnixMilli(),
		},
		spine.SlotRule{
			SlotKey:         "pref:todo-atomic-today",
			Active:          true,
			Domain:          "life",
			ScopeFilter:     "*",
			Category:        "preference",
			Statement:       "待办粒度：当日列表只放今天能独立闭环勾掉的原子单件，跨天规划留文档",
			AuthorityAnchor: anchor,
			DecidedAt:       now.Add(-3 * time.Hour).UnixMilli(),
		},
		spine.SlotRule{
			SlotKey:         "pref:compact-backfill",
			Active:          true,
			Domain:          "work",
			ScopeFilter:     "*",
			Category:        "preference",
			Statement:       "简短偏好：排障直追根因",
			AuthorityAnchor: anchor,
			DecidedAt:       now.Add(-5 * time.Hour).UnixMilli(),
		},
	)

	// Two bulky active handoffs plus two catch-all workspace:general notes that used to wipe out all preferences.
	for i := range 2 {
		st.OpenWorks = append(st.OpenWorks, spine.OpenWork{
			WorkKey:   fmt.Sprintf("wk:pipeline-phase-%d", i+1),
			Scope:     "workspace:general",
			Domain:    "work",
			NodeID:    "desk",
			Status:    "open",
			UpdatedAt: now.Add(-time.Duration(i+1) * time.Hour).UnixMilli(),
			Summary:   "已完成全量单元测试与隐私门禁核验，完成多节点配置对齐并清理遗留缓存状态，保持主分支干净可随时切流",
			NextStep:  "唤醒其余边缘节点后切换正式守护进程并按需确认是否打发版标签",
			Anchor:    anchor,
		})
	}
	for i := range 2 {
		noteAnchor := fmt.Sprintf("h8c://desk/antigravity:note-%d#id9", i+1)
		st.EventNotes = append(st.EventNotes, spine.EventNote{
			ID:              fmt.Sprintf("n_20261216_%02d", i+1),
			Domain:          "work",
			Scope:           "workspace:general",
			DayLocal:        "2026-12-16",
			StatusTag:       "decided",
			OccurredAt:      now.Add(-time.Duration(i+1) * 30 * time.Minute).UnixMilli(),
			Title:           fmt.Sprintf("通用场域杂项便签%d", i+1),
			Decision:        "这条杂项决定已经在近期主干中完整覆盖，在通用场域预算紧张时应当优先折叠让位给行为偏好与活跃交接",
			Premise:         "通用工作区无特定代码仓绑定",
			AuthorityAnchor: noteAnchor,
			Anchors:         []string{noteAnchor},
		})
	}

	res := opening.Render(cfg, st, opening.Options{
		Scope: "workspace:general",
		Now:   now,
	})
	if res.Sections.NotesIncluded != 0 || res.Sections.NotesFolded != 2 {
		t.Fatalf("expected workspace:general catch-all notes folded first under tight Section 2 budget, got %+v\n%s", res.Sections, res.XML)
	}
	if !strings.Contains(res.XML, "派单默认模型") || !strings.Contains(res.XML, "待办粒度") {
		t.Fatalf("expected top-2 behavioral preferences preserved in workspace:general opening:\n%s", res.XML)
	}
	if res.Sections.OpenWorksIncluded != 2 || res.Sections.OpenWorksCompact != 0 || res.Sections.RedlinesIncluded != 7 {
		t.Fatalf("expected seven hard rules and two complete handoffs: %+v", res.Sections)
	}
	for _, work := range st.OpenWorks {
		if !strings.Contains(res.XML, work.WorkKey) {
			t.Fatalf("lost %s: %s", work.WorkKey, res.XML)
		}
	}
	if got := guard.EstimateTokens(res.XML); res.EstimatedTokens != got {
		t.Fatalf("token estimate mismatch: reported=%d measured=%d", res.EstimatedTokens, got)
	}

	// Also verify post-trimming backfill in repo:* when an oversized note is evicted after preferences.
	repoSt := &spine.State{Rev: 49}
	repoSt.SlotRules = append(repoSt.SlotRules, st.SlotRules...)
	repoNoteAnchor := "h8c://desk/antigravity:repo-huge#id22"
	repoSt.EventNotes = []spine.EventNote{
		{
			ID:              "n_repo_huge",
			Domain:          "work",
			Scope:           "repo:acme/app",
			DayLocal:        "2026-12-16",
			StatusTag:       "decided",
			OccurredAt:      now.UnixMilli(),
			Title:           "超长架构便签标题用于触发预算回退后再检验剩余空位回填机制是否正常生效",
			Decision:        strings.Repeat("这是一段较长的本场域封口便签正文，用来占用超出单节剩余预算的令牌额度并在最后一步被整条折叠。", 3),
			Premise:         strings.Repeat("前提条件同样占用了较多令牌预算以复现空位浪费场景。", 2),
			HumanQuote:      strings.Repeat("把这段长决策记下来作为压测样本。", 2),
			AuthorityAnchor: repoNoteAnchor,
			Anchors:         []string{repoNoteAnchor},
		},
	}
	tightCfg := *cfg
	tightCfg.Budgets.Section2Max = 470
	repoRes := opening.Render(&tightCfg, repoSt, opening.Options{
		Scope: "repo:acme/app",
		Now:   now,
	})
	if repoRes.Sections.NotesIncluded != 0 {
		t.Fatalf("expected oversized repo note to exceed remaining Section2Max=610 and fold, got %+v", repoRes.Sections)
	}
	if !strings.Contains(repoRes.XML, "派单默认模型") {
		t.Fatalf("expected backfillUpTo to restore evicted preference into freed note headroom:\n%s", repoRes.XML)
	}
	if got := guard.EstimateTokens(repoRes.XML); repoRes.EstimatedTokens != got {
		t.Fatalf("repoRes token estimate mismatch: reported=%d measured=%d", repoRes.EstimatedTokens, got)
	}
}

func TestBalancedLensUnderPressure(t *testing.T) {
	t.Parallel()
	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.Budgets.Section2Max = 620
	now := time.UnixMilli(1800000000000)
	const repo = "repo:example/engine"
	const anchor = "h8c://desk/codex:session-12345678901234567890#id10"
	const noteAnchor = "h8c://desk/codex:note-12345678901234567890#id11"
	st := &spine.State{
		Marks: []spine.Mark{{TriggerKey: "check", MatchTokens: "go", EffectiveW: 0.9, Lesson: "核对平台要求", Anchors: []string{anchor}}},
		EventNotes: []spine.EventNote{
			{ID: "local", Scope: repo, Domain: "work", StatusTag: "decided", Decision: "当前仓库定论", DayLocal: "2026-12-01", AuthorityAnchor: noteAnchor, Anchors: []string{noteAnchor}},
			{ID: "draft", Scope: repo, Domain: "work", StatusTag: "proposed_unconfirmed", Decision: "Draft that should yield", OccurredAt: 1},
			{ID: "later", Scope: repo, Domain: "work", StatusTag: "proposed_unconfirmed", Decision: strings.Repeat("等待讨论", 38), OccurredAt: now.UnixMilli()},
		},
	}
	for i := range 7 {
		cat := "redline"
		if i == 0 {
			cat = "intentional"
		}
		st.SlotRules = append(st.SlotRules, spine.SlotRule{SlotKey: fmt.Sprint(i), Category: cat, Active: true, Domain: "work", ScopeFilter: "*", Statement: fmt.Sprintf("守则%d%s", i, strings.Repeat("文", 28)), AuthorityAnchor: anchor})
	}
	for i := range 8 {
		st.SlotRules = append(st.SlotRules, spine.SlotRule{SlotKey: fmt.Sprintf("p%d", i), Category: "preference", Active: true, Domain: "work", ScopeFilter: "*", DecidedAt: now.UnixMilli() + int64(i), Statement: fmt.Sprintf("偏好%d%s", i, strings.Repeat("例", 32)), AuthorityAnchor: anchor})
	}
	for i := range 2 {
		st.OpenWorks = append(st.OpenWorks, spine.OpenWork{WorkKey: fmt.Sprintf("task-%d", i), Domain: "work", Scope: repo, UpdatedAt: now.Add(-time.Duration(i+1) * time.Hour).UnixMilli(), Status: "open", Anchor: fmt.Sprintf("h8c://desk/codex:incoming-%d#id1", i), Summary: strings.Repeat("正文", 76), NextStep: strings.Repeat("下步", 64)})
	}
	st.OpenWorks = append(st.OpenWorks, spine.OpenWork{WorkKey: "hidden", Domain: "life", Scope: repo, Status: "open", UpdatedAt: now.UnixMilli(), Summary: "hidden"})
	opts := opening.Options{Scope: repo, StackTokens: []string{"go"}, Now: now}
	full := opening.Render(cfg, st, opts)
	if full.Sections.OpenWorksCompact != 2 || full.Sections.RedlinesIncluded != 7 || full.Sections.MarksIncluded != 1 || full.Sections.NotesIncluded < 1 || strings.Contains(full.XML, "Draft that should yield") {
		t.Fatalf("lost lens: %+v\n%s", full.Sections, full.XML)
	}
	for _, want := range []string{"偏好7", "偏好6", "当前仓库定论", "task-0 · work · 1h 前", "task-1 · work · 2h 前"} {
		if !strings.Contains(full.XML, want) {
			t.Fatalf("missing %q: %s", want, full.XML)
		}
	}
	if strings.Contains(full.XML, "hidden") || strings.Contains(full.XML, "正文") || strings.Contains(full.XML, "下步") || strings.Contains(full.XML, "h8c://") {
		t.Fatal("truncated, cross-domain, or inline-anchor handoff")
	}
	// Exercise exact rounding and heading costs through both compression and
	// restoration as the available space increases.
	for _, budget := range []int{520, 570, 640, 712, 800, 834, 849, 850, 920, 1130, 1600} {
		cfg.Budgets.Section2Max = budget
		res := opening.Render(cfg, st, opts)
		_, body, _ := strings.Cut(res.XML, "\n")
		section, _, ok := strings.Cut(body, "\n\n[当下坐标]")
		if !ok || guard.EstimateTokens(section) > budget || res.EstimatedTokens != guard.EstimateTokens(res.XML) || res.EstimatedTokens > cfg.Budgets.CompanionTotal || res.Sections.RedlinesIncluded != 7 {
			t.Fatalf("bad budget %d: %+v", budget, res.Sections)
		}
		if again := opening.Render(cfg, st, opts); again.XML != res.XML {
			t.Fatal("not deterministic")
		}
	}
	opts.Mode = "worker"
	if got := opening.Render(cfg, st, opts); strings.Contains(got.XML, "[偏好]") || got.Sections.OpenWorksCompact != 0 {
		t.Fatal("worker inherited interactive content")
	}
	opts.Mode = "interactive"
	for _, tier := range []string{opening.TierStatic, opening.TierDelta} {
		opts.Tier = tier
		got := opening.Render(cfg, st, opts)
		if got.Sections.OpenWorksCompact != 0 || strings.Contains(got.XML, "h8c://") {
			t.Fatalf("local references in %s", tier)
		}
	}
}
func TestGeneralNotesYieldBeforeHandoffAtTotalCap(t *testing.T) {
	t.Parallel()
	cfg := config.DefaultConfig(config.ProfileCraft)
	cfg.Budgets.CraftTotal = 1100
	now := time.UnixMilli(1800000000000)
	opts := opening.Options{Scope: "workspace:general", Query: "sync_daemon_check", Now: now}
	const anchor = "h8c://desk/codex:brief#id7"
	st := &spine.State{OpenWorks: []spine.OpenWork{{WorkKey: "wk:transfer", Scope: opts.Scope, Domain: "work", NodeID: "desk", Summary: strings.Repeat("进度", 77), NextStep: strings.Repeat("下一步", 44), Status: "open", UpdatedAt: now.UnixMilli(), Anchor: anchor}}}
	for i := range 7 {
		st.TrunkNodes = append(st.TrunkNodes, spine.TrunkNode{ID: fmt.Sprint(i), Domain: "work", DayLocal: "2027-01-15", OccurredAt: now.UnixMilli() - int64(i), SummaryText: strings.Repeat("主干", 45), Anchors: []string{anchor}})
	}
	base := opening.Render(cfg, st, opts)
	st.EventNotes = []spine.EventNote{{ID: "catchall", Scope: opts.Scope, Domain: "work", Title: "sync_daemon_check", StatusTag: "decided", Decision: strings.Repeat("决定", 80), Premise: strings.Repeat("前提", 45), Anchors: []string{anchor}}}
	roomy := *cfg
	roomy.Budgets.CraftTotal = 2000
	raw := opening.Render(&roomy, st, opts)
	if raw.EstimatedTokens <= cfg.Budgets.CraftTotal || raw.Sections.NotesIncluded != 1 || raw.Sections.OpenWorksCompact != 0 {
		t.Fatalf("fixture must exceed only the total cap: %d %+v", raw.EstimatedTokens, raw.Sections)
	}
	got := opening.Render(cfg, st, opts)
	if got.XML != base.XML || got.Sections.NotesFolded != 1 || got.Sections.OpenWorksCompact != 0 || got.EstimatedTokens != guard.EstimateTokens(got.XML) || got.EstimatedTokens > cfg.Budgets.CraftTotal {
		t.Fatalf("total cap folded the wrong block: %+v", got.Sections)
	}
}

func TestScopedPreferencesYieldBoundedFloorToL2Radar(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	nowMs := now.UnixMilli()
	const scope = "repo:acme/radar-floor"
	const anchor = "h8c://desk/codex:radar-floor#id1"

	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.Budgets.Section2Max = 1280

	buildState := func(noteCount int) *spine.State {
		st := &spine.State{Rev: 120}
		for i := range 5 {
			st.SlotRules = append(st.SlotRules, spine.SlotRule{
				SlotKey: fmt.Sprintf("rl:hard-%02d", i), Active: true, Domain: "work", ScopeFilter: "*", Category: "redline",
				Statement:       fmt.Sprintf("硬红线%d：未经明确授权不得推送远端或改动线上生产实例", i),
				AuthorityAnchor: anchor, DecidedAt: nowMs - int64(i+1)*86400000,
			})
		}
		st.SlotRules = append(st.SlotRules, spine.SlotRule{
			SlotKey: "lex:core", Active: true, Domain: "work", ScopeFilter: "*", Category: "lexicon",
			Statement: "h8s=主体结构层 | h8c=原片归档", AuthorityAnchor: anchor, DecidedAt: nowMs - 86400000,
		})
		for i := range 14 {
			st.SlotRules = append(st.SlotRules, spine.SlotRule{
				SlotKey: fmt.Sprintf("pref:scoped-%02d", i), Active: true, Domain: "work", ScopeFilter: scope, Category: "preference",
				Statement:       fmt.Sprintf("本仓工作流约束%02d：优先保持单写者快照导出幂等、先做原语扣除并核查真实运行态边界后再合并", i),
				AuthorityAnchor: anchor, DecidedAt: nowMs - int64(i+1)*3600000,
			})
		}
		for i := range 3 {
			st.SlotRules = append(st.SlotRules, spine.SlotRule{
				SlotKey: fmt.Sprintf("pref:global-%02d", i), Active: true, Domain: "work", ScopeFilter: "*", Category: "preference",
				Statement:       fmt.Sprintf("全局习惯%02d：提交前运行完整测试与隐私扫描并保持增量收敛", i),
				AuthorityAnchor: anchor, DecidedAt: nowMs - int64(i+20)*3600000,
			})
		}
		for i := range noteCount {
			st.EventNotes = append(st.EventNotes, spine.EventNote{
				ID: fmt.Sprintf("n_202612%02d_%02d", 28-(i%20), i), Scope: scope, Domain: "work",
				DayLocal: "2026-12-28", StatusTag: "decided", OccurredAt: nowMs - int64(i+1)*3600000,
				Title:           fmt.Sprintf("历史架构定论%02d：快照与预算分层收敛策略", i),
				Decision:        fmt.Sprintf("定论正文%02d：保持只读快照热路径确定性并保留历史定论索引", i),
				Premise:         "单用户本地优先工作台",
				AuthorityAnchor: fmt.Sprintf("h8c://desk/codex:n%02d#id1", i),
			})
		}
		return st
	}

	// 1. Heavy scoped preferences + 25 historical decided notes: L2 radar gets >= 5 items without starving redlines or most scoped preferences.
	res := opening.Render(cfg, buildState(25), opening.Options{Scope: scope, Now: now})
	if res.EstimatedTokens != guard.EstimateTokens(res.XML) || res.EstimatedTokens > cfg.Budgets.CompanionTotal {
		t.Fatalf("token invariant failed: est=%d measured=%d cap=%d", res.EstimatedTokens, guard.EstimateTokens(res.XML), cfg.Budgets.CompanionTotal)
	}
	_, body, _ := strings.Cut(res.XML, "\n")
	sec2, _, ok := strings.Cut(body, "\n\n[当下坐标]")
	if !ok || guard.EstimateTokens(sec2) > cfg.Budgets.Section2Max {
		t.Fatalf("section 2 exceeded budget %d: got %d", cfg.Budgets.Section2Max, guard.EstimateTokens(sec2))
	}
	if res.Sections.RedlinesIncluded != 5 || !strings.Contains(res.XML, "[常用简称]") {
		t.Fatalf("redlines or lexicon lost: %+v\n%s", res.Sections, res.XML)
	}
	if res.Sections.NotesRadarIncluded < 5 {
		t.Fatalf("expected >= 5 L2 radar items under heavy scoped preferences, got %+v\n%s", res.Sections, res.XML)
	}
	scopedKept := strings.Count(res.XML, "[slot:pref:scoped-")
	if scopedKept < 8 {
		t.Fatalf("radar greedily evicted too many scoped preferences: kept=%d/14 (%+v)\n%s", scopedKept, res.Sections, res.XML)
	}
	if again := opening.Render(cfg, buildState(25), opening.Options{Scope: scope, Now: now}); again.XML != res.XML {
		t.Fatal("render is not deterministic")
	}

	// 2. Sparse radar (only 7 notes = 5 L1 + 2 radar): both radar lines appear and yielded scoped preferences reclaim leftover headroom.
	sparse := opening.Render(cfg, buildState(7), opening.Options{Scope: scope, Now: now})
	sparseScopedKept := strings.Count(sparse.XML, "[slot:pref:scoped-")
	if sparse.Sections.NotesRadarIncluded != 2 || sparseScopedKept <= scopedKept {
		t.Fatalf("expected 2 sparse radar items and scoped preference backfill above %d, got kept=%d (%+v)", scopedKept, sparseScopedKept, sparse.Sections)
	}
	if sparse.EstimatedTokens != guard.EstimateTokens(sparse.XML) {
		t.Fatalf("sparse token mismatch: est=%d measured=%d", sparse.EstimatedTokens, guard.EstimateTokens(sparse.XML))
	}
}
