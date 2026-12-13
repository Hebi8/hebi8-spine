package opening_test

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/internal/store"
	"github.com/Hebi8/hebi8-spine/pkg/opening"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

func largeScope(tb testing.TB) (*config.Config, *spine.State, opening.Options, *spine.Reader) {
	tb.Helper()
	ctx := tb.Context()
	base := tb.TempDir()
	paths := config.Paths{ConfigDir: filepath.Join(base, "config"), DataDir: filepath.Join(base, "data"), CacheDir: filepath.Join(base, "cache")}
	cfg := config.DefaultConfig(config.ProfileCompanion)
	opts := opening.Options{Scope: "repo:example/demo", Domain: "work", StackTokens: []string{"go"}, Now: time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)}
	now := opts.Now.UnixMilli()
	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		tb.Fatal(err)
	}
	defer w.Close()
	if err := w.Init(ctx, cfg, "起点 α😀", now); err != nil {
		tb.Fatal(err)
	}
	tx, err := w.DB().BeginTx(ctx, nil)
	if err != nil {
		tb.Fatal(err)
	}
	defer tx.Rollback()
	for i := range 80 {
		anchors := make([]string, 20)
		for j := range anchors {
			anchors[j] = fmt.Sprintf("h8c://desk/codex:session-%d#id%d", i, j+1)
		}
		anchors[19] = fmt.Sprintf("git://example/demo@%07x", i+1)
		at := now - int64(i)*3600000
		nid, err := store.InsertEventNote(ctx, tx, cfg, store.EventNoteInput{
			OccurredAt: at, SealedAt: now, Domain: "work", Scope: opts.Scope, ActorKind: "human", StatusTag: "decided", Kind: "decision",
			Title: fmt.Sprintf("决策 %02d", i), Decision: "确定读写分离，保留完整的回溯记录。", Premise: "离线模式",
			AuthorityAnchor: anchors[17], Anchors: anchors,
		})
		if err != nil {
			tb.Fatal(err)
		}
		if _, err := store.InsertTrunkNode(ctx, tx, cfg, store.TrunkNodeInput{
			ID: fmt.Sprintf("t_%02d", i), OccurredAt: at, Domain: "work", SummaryText: "按域完整导出快照，并校验版本与校验和。", Anchors: anchors, CoveredIDs: []string{nid},
		}); err != nil {
			tb.Fatal(err)
		}
		if i < 40 {
			_, err = store.UpsertMark(ctx, tx, cfg, store.MarkInput{
				TriggerKey: fmt.Sprintf("mech:probe-%d", i), MatchTokens: fmt.Sprintf("go,topic%d", i), Valence: -0.8, HitCount: 3, LastHitAt: now, Lesson: "检查连接是否释放", Anchors: anchors,
			})
			if err != nil {
				tb.Fatal(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		tb.Fatal(err)
	}
	if _, err := w.ExportSnapshot(ctx); err != nil {
		tb.Fatal(err)
	}
	reader := spine.NewReader(paths, cfg)
	tb.Cleanup(func() { reader.Close() })
	st, err := reader.LoadState(ctx, now)
	if err != nil {
		tb.Fatal(err)
	}
	if len(st.TrunkNodes) != 80 || len(st.EventNotes) != 80 || len(st.Marks) != 40 {
		tb.Fatalf("fixture size %d/%d/%d", len(st.TrunkNodes), len(st.EventNotes), len(st.Marks))
	}
	return cfg, st, opts, reader
}

func TestLargeScopeOpeningUnder15ms(t *testing.T) {
	cfg, st, opts, reader := largeScope(t)
	var elapsed [11]time.Duration
	var res opening.Rendered
	for i := range elapsed {
		start := time.Now()
		res = opening.Render(cfg, st, opts)
		elapsed[i] = time.Since(start)
	}
	slices.Sort(elapsed[:])
	median := elapsed[len(elapsed)/2]
	t.Logf("median %s, tokens %d, sections %+v", median, res.EstimatedTokens, res.Sections)
	if median >= 15*time.Millisecond {
		t.Fatalf("median Render took %v", median)
	}
	if res.EstimatedTokens > 2000 || res.EstimatedTokens != guard.EstimateTokens(res.XML) || res.Sections.TrunkIncluded == 0 || res.Sections.NotesIncluded == 0 || res.Sections.MarksIncluded == 0 {
		t.Fatal(res.XML)
	}
	for _, want := range []string{"[h8c://desk/codex:session-0#id18, git://example/demo@0000001]", "[h8c://desk/codex:session-0#id1, git://example/demo@0000001]", "决策 00", fmt.Sprintf("… 另有 %d 条本场域早期便签", res.Sections.NotesFolded)} {
		if !strings.Contains(res.XML, want) {
			t.Errorf("missing %q in %s", want, res.XML)
		}
	}
	recall, err := reader.Recall(t.Context(), spine.RecallRequest{Scope: opts.Scope, Query: "决策", NowMs: opts.Now.UnixMilli()})
	if err != nil || len(recall.Notes) != 80 {
		t.Fatalf("recall returned %d notes, err=%v", len(recall.Notes), err)
	}
	for _, n := range recall.Notes {
		if len(n.Anchors) != 20 {
			t.Fatalf("recall returned %d anchors for %s", len(n.Anchors), n.ID)
		}
	}
	if len(st.TrunkNodes[0].Anchors) != 20 || len(st.Marks[0].Anchors) != 20 || len(st.EventNotes[0].Anchors) != 20 {
		t.Fatal("Render mutated source anchors")
	}
}

func BenchmarkRenderLargeScope(b *testing.B) {
	cfg, st, opts, _ := largeScope(b)
	b.ReportAllocs()
	for b.Loop() {
		opening.Render(cfg, st, opts)
	}
}

func BenchmarkLoadAndRenderLargeScope(b *testing.B) {
	cfg, _, opts, reader := largeScope(b)
	b.ReportAllocs()
	for b.Loop() {
		st, err := reader.LoadOpeningState(b.Context(), opts.Now.UnixMilli(), opts.Scope)
		if err != nil {
			b.Fatal(err)
		}
		opening.Render(cfg, st, opts)
	}
}

func TestNewestScopeNotesOutrankGlobalPreferences(t *testing.T) {
	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.Budgets.Section2Max = 850
	opts := opening.Options{Scope: "repo:example/demo", Domain: "work", Now: time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)}
	const anchor = "h8c://desk/codex:example-00000000-1111-2222-3333#id1"
	st := &spine.State{}
	for i := range 6 {
		st.SlotRules = append(st.SlotRules, spine.SlotRule{
			Active: true, Domain: "work", ScopeFilter: "*", Category: "redline", AuthorityAnchor: anchor,
			Statement: fmt.Sprintf("约束%d：执行变更之前先核对目标范围并检查可回滚性，公开内容不得包含凭据", i),
		})
	}
	st.SlotRules[5].Category = "intentional"
	st.SlotRules = append(st.SlotRules, spine.SlotRule{
		Active: true, Domain: "work", ScopeFilter: "*", Category: "lexicon", Statement: "快照=只读副本|本地视图",
	})
	for i := range 8 {
		st.SlotRules = append(st.SlotRules, spine.SlotRule{
			Active: true, Domain: "work", ScopeFilter: "*", Category: "preference", AuthorityAnchor: anchor,
			Statement: fmt.Sprintf("偏好%d：提交变更时在描述中写明影响范围、验证步骤和预期结果，保留必要的上下文", i),
		})
	}
	for i := range 10 {
		st.EventNotes = append(st.EventNotes, spine.EventNote{
			ID: fmt.Sprint(i), Domain: "work", Scope: opts.Scope, DayLocal: "2026-12-05", StatusTag: "decided",
			OccurredAt: opts.Now.UnixMilli() + int64(i), AuthorityAnchor: anchor, Anchors: []string{anchor},
			Title: fmt.Sprintf("决策%d", i), Decision: "保留原始证据的完整引用，在读取时按当前工作区裁剪呈现内容。",
		})
	}
	opts.StackTokens = []string{"go"}
	matches := []spine.Mark{
		{MatchTokens: "go", EffectiveW: 0.8, Lesson: "检查快照版本", Anchors: []string{anchor}},
		{MatchTokens: "go", EffectiveW: 0.3, Lesson: "核对路径", Anchors: []string{anchor}},
	}
	for marks := range 3 {
		st.Marks = matches[:marks]
		res := opening.Render(cfg, st, opts)
		if res.Sections.NotesIncluded != 2 || !strings.Contains(res.XML, "决策9") || !strings.Contains(res.XML, "决策8") || strings.Contains(res.XML, "偏好7") {
			t.Fatalf("marks=%d: tail preference displaced current notes: %+v", marks, res.Sections)
		}
		if res.Sections.MarksIncluded != min(marks, 1) || strings.Contains(res.XML, "核对路径") || res.Sections.RedlinesIncluded != 6 || !strings.Contains(res.XML, "[常用简称] 快照=只读副本|本地视图") {
			t.Fatalf("marks=%d: missing protected content: %s", marks, res.XML)
		}
		for _, rule := range st.SlotRules[:6] {
			if !strings.Contains(res.XML, rule.Statement) {
				t.Fatalf("missing %q", rule.Statement)
			}
		}
		if got := guard.EstimateTokens(res.XML); res.EstimatedTokens != got {
			t.Fatalf("reported %d tokens, measured %d", res.EstimatedTokens, got)
		}
		_, body, _ := strings.Cut(res.XML, "\n")
		section2, _, ok := strings.Cut(body, "\n\n[当下坐标]")
		if !ok || guard.EstimateTokens(section2) > cfg.Budgets.Section2Max {
			t.Fatalf("section 2 exceeds budget: %s", section2)
		}
	}
	// With no room for even one note, pending redlines and the lexicon still take priority.
	cfg.Budgets.Section2Max = 440
	st.SlotRules = append(st.SlotRules, spine.SlotRule{
		Active: true, Domain: "work", ScopeFilter: "*", Category: "redline", PendingVerify: true,
		Statement: "待核的约束", AuthorityAnchor: anchor,
	})
	res := opening.Render(cfg, st, opts)
	if res.Sections.NotesIncluded != 0 || res.Sections.SoftRulesIncluded != 2 || !strings.Contains(res.XML, "待核的约束") || !strings.Contains(res.XML, "[常用简称]") {
		t.Fatalf("tight budget discarded a protected rule: %s", res.XML)
	}
}

func TestInlineAnchorsAndExactBudgetBoundaries(t *testing.T) {
	const source = "h8c://desk/codex:sample#id1"
	const other = "legacy://archive#L3"
	const commit = "git://example/demo@abc1234"
	const scope = "repo:example/demo"
	anchors := []string{source, source, other, commit, commit}
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	st := &spine.State{
		CoreFiles:  map[string]spine.CoreFile{"self.md": {Content: "保持独立判断\nかな 한국어 🚀"}},
		SlotRules:  []spine.SlotRule{{Domain: "work", Active: true, ScopeFilter: "*", Category: "preference", Statement: "abc"}},
		TrunkNodes: []spine.TrunkNode{{Domain: "work", OccurredAt: now.UnixMilli(), SummaryText: "主干", Anchors: anchors}},
		Threads:    []spine.Thread{{Domain: "work", Status: "open", Curiosity: "观察", Anchors: anchors}},
		Marks:      []spine.Mark{{MatchTokens: "go", EffectiveW: 1, Lesson: "检查", Anchors: anchors}},
		OpenWorks:  []spine.OpenWork{{Domain: "work", Scope: scope, Status: "open", Summary: "测试", Anchor: source}},
		EventNotes: []spine.EventNote{{Domain: "work", Scope: scope, StatusTag: "decided", Decision: "决定", Anchors: anchors, AuthorityAnchor: other}},
		Proposals:  []spine.Proposal{{Domain: "work", Status: "pending", Summary: "提案", Anchors: anchors}},
	}
	opts := opening.Options{Scope: scope, StackTokens: []string{"go"}, Now: now}
	cfg := config.DefaultConfig(config.ProfileCompanion)
	xml := opening.Render(cfg, st, opts).XML
	if strings.Count(xml, "["+source+", "+commit+"]") != 4 || !strings.Contains(xml, "["+other+", "+commit+"]") {
		t.Fatal(xml)
	}
	st.EventNotes[0].AuthorityAnchor = ""
	if xml := opening.Render(cfg, st, opts).XML; !strings.Contains(xml, "["+commit+", "+source+"]") {
		t.Fatal(xml)
	}
	st.EventNotes[0].AuthorityAnchor = other
	st.EventNotes[0].Anchors = []string{other, other, source}
	if xml := opening.Render(cfg, st, opts).XML; !strings.Contains(xml, "["+other+", "+source+"]") {
		t.Fatal(xml)
	}
	cfg.Budgets.Section1Max = 1
	cfg.Budgets.Section2Max = 1
	tiny := opening.Render(cfg, st, opts)
	if tiny.Sections.NotesIncluded != 0 || tiny.Sections.TrunkIncluded != 0 || strings.Contains(tiny.XML, "[近期主干") || strings.Contains(tiny.XML, "[本场域有效封口便签") || strings.Contains(tiny.XML, "另有") {
		t.Fatal(tiny.XML)
	}

	for i := 1; i < 108; i++ {
		n := st.EventNotes[0]
		n.ID = fmt.Sprint(i)
		st.EventNotes = append(st.EventNotes, n)
		st.TrunkNodes = append(st.TrunkNodes, st.TrunkNodes[0])
	}
	for _, profile := range []string{config.ProfileCompanion, config.ProfileCraft} {
		cfg := config.DefaultConfig(profile)
		for _, mode := range []string{"interactive", "worker"} {
			opts.Mode = mode
			for _, limit := range []int{100, 214, 400, 711, 850, 999, 1453, 2000, 5000, 9000, 17000} {
				cfg.Budgets.Section1Max = limit / 2
				cfg.Budgets.Section2Max = limit / 2
				cfg.Budgets.Section3Max = limit / 4
				cfg.Budgets.CompanionTotal, cfg.Budgets.CraftTotal, cfg.Budgets.WorkerTotal = limit, limit, limit
				res := opening.Render(cfg, st, opts)
				if got := guard.EstimateTokens(res.XML); got != res.EstimatedTokens || (limit >= 214 && got > limit) {
					t.Fatalf("profile %s mode %s limit %d: measured=%d reported=%d sections=%+v", profile, mode, limit, got, res.EstimatedTokens, res.Sections)
				}
			}
		}
	}
}
