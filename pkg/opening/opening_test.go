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

func TestBudgetFoldingNeverTrimsRedlinesOrCutsMidSentence(t *testing.T) {
	t.Parallel()
	cfg := config.DefaultConfig(config.ProfileCompanion)
	// Tighten budgets so folding definitely activates.
	cfg.Budgets.Section1Max = 200
	cfg.Budgets.Section2Max = 300
	cfg.Budgets.CompanionTotal = 700

	now := time.Date(2026, 12, 5, 15, 0, 0, 0, time.UTC)
	nowMs := now.UnixMilli()

	st := &spine.State{
		Rev: 12,
		CoreFiles: map[string]spine.CoreFile{
			"root.md": {Name: "root.md", Content: "起点测试文案。"},
			"self.md": {Name: "self.md", Content: "- 保持直接、清晰、克制。"},
		},
		SlotRules: []spine.SlotRule{
			{
				SlotKey:         "rl:critical-1",
				Domain:          "work",
				Category:        "redline",
				ScopeFilter:     "*",
				Statement:       "REDLINE_MUST_SURVIVE_1_未经确认禁止推送生产",
				AuthorityAnchor: "cli://desk@t1796382000000",
				DecidedAt:       nowMs - 1000,
				Active:          true,
			},
			{
				SlotKey:         "int:critical-2",
				Domain:          "work",
				Category:        "intentional",
				ScopeFilter:     "repo:acme/sync-bus",
				Statement:       "INTENTIONAL_MUST_SURVIVE_2_测试沙箱刻意不装脚手架",
				AuthorityAnchor: "cli://desk@t1796382000001",
				DecidedAt:       nowMs - 1000,
				Active:          true,
			},
		},
	}

	// Add 10 trunk nodes and 12 notes to force folding.
	for i := 0; i < 10; i++ {
		st.TrunkNodes = append(st.TrunkNodes, spine.TrunkNode{
			ID:          fmt.Sprintf("t_20261204_%02d", i),
			Level:       0,
			Kind:        "entry",
			Domain:      "work",
			DayLocal:    "2026-12-04",
			OccurredAt:  nowMs - int64(10-i)*3600000,
			SummaryText: fmt.Sprintf("第 %d 条主干经历，完整记录当日工程收敛进度与单写者验证结论", i),
			Anchors:     []string{fmt.Sprintf("h8c://desk/claude-code:t1#id%d", i+1)},
		})
	}
	for i := 0; i < 12; i++ {
		st.EventNotes = append(st.EventNotes, spine.EventNote{
			ID:              fmt.Sprintf("n_20261204_%04d", i),
			OccurredAt:      nowMs - int64(12-i)*3600000,
			DayLocal:        "2026-12-04",
			Scope:           "repo:acme/sync-bus",
			Domain:          "work",
			Kind:            "decision",
			StatusTag:       "decided",
			Title:           fmt.Sprintf("决策编号 %02d", i),
			Decision:        fmt.Sprintf("完整保留第 %02d 条技术决策和边界条件，绝不半句截断", i),
			Anchors:         []string{fmt.Sprintf("h8c://desk/claude-code:n1#id%d", i+1)},
			AuthorityAnchor: fmt.Sprintf("h8c://desk/claude-code:n1#id%d", i+1),
		})
	}

	res := opening.Render(cfg, st, opening.Options{
		Mode:   "interactive",
		Scope:  "repo:acme/sync-bus",
		Domain: "work",
		Now:    now,
	})

	// Redline + intentional MUST both survive intact!
	if !strings.Contains(res.XML, "REDLINE_MUST_SURVIVE_1_未经确认禁止推送生产") {
		t.Fatalf("redline was trimmed!\n%s", res.XML)
	}
	if !strings.Contains(res.XML, "INTENTIONAL_MUST_SURVIVE_2_测试沙箱刻意不装脚手架") {
		t.Fatalf("intentional rule was trimmed!\n%s", res.XML)
	}
	if res.Sections.NotesFolded == 0 || !strings.Contains(res.XML, "另有") {
		t.Fatalf("expected oldest notes to fold into single summary notice; counts=%+v\n%s", res.Sections, res.XML)
	}
	// Verify newest note (11) kept while oldest note (00) folded out cleanly.
	if !strings.Contains(res.XML, "决策编号 11") {
		t.Errorf("expected newest note 11 to survive folding")
	}
	if strings.Contains(res.XML, "决策编号 00") {
		t.Errorf("expected oldest note 00 to be folded first")
	}
	// Verify every rendered L1 note line keeps its complete decision text and compact ID (no mid-sentence cut or verbose h8c:// anchor).
	if strings.Contains(res.XML, "h8c://") || strings.Contains(res.XML, "cli://") {
		t.Errorf("opening full tier should omit inline provenance URIs:\n%s", res.XML)
	}
	for _, line := range strings.Split(res.XML, "\n") {
		if strings.HasPrefix(line, "1. [") || strings.HasPrefix(line, "2. [") {
			if !strings.Contains(line, "id=n_20261204_") || !strings.HasSuffix(line, "绝不半句截断") {
				t.Errorf("note line appears mid-sentence truncated or missing id: %q", line)
			}
		}
	}
	// Verify deterministic token count matches guard.EstimateTokens.
	if res.EstimatedTokens != guard.EstimateTokens(res.XML) {
		t.Fatalf("EstimatedTokens mismatch: %d vs %d", res.EstimatedTokens, guard.EstimateTokens(res.XML))
	}
}

func TestCraftProfileProjectionSkipsCoreAndThreads(t *testing.T) {
	t.Parallel()
	cfg := config.DefaultConfig(config.ProfileCraft)
	now := time.Date(2026, 12, 5, 15, 0, 0, 0, time.UTC)
	st := &spine.State{
		Rev: 5,
		CoreFiles: map[string]spine.CoreFile{
			"self.md":        {Name: "self.md", Content: "SHOULD_NOT_APPEAR_IN_CRAFT"},
			"counterpart.md": {Name: "counterpart.md", Content: "SHOULD_NOT_APPEAR_COUNTERPART"},
		},
		TrunkNodes: []spine.TrunkNode{
			{
				ID: "t_20261204_01", Level: 0, Kind: "entry", Domain: "work", DayLocal: "2026-12-04",
				OccurredAt: now.UnixMilli() - 3600000, SummaryText: "完成零人格主干复用验证",
				Anchors: []string{"h8c://desk/codex:1#id1"},
			},
		},
		Threads: []spine.Thread{
			{
				ID: "th_1", Domain: "work", Status: "open", Curiosity: "SHOULD_NOT_APPEAR_THREAD",
				Expectation: "e", FalsifyIf: "f", Anchors: []string{"h8c://desk/codex:1#id1"},
			},
		},
	}

	res := opening.Render(cfg, st, opening.Options{
		Mode:   "interactive",
		Scope:  "repo:acme/sync-bus",
		Domain: "work",
		Now:    now,
	})
	if strings.Contains(res.XML, "[起点]") ||
		strings.Contains(res.XML, "SHOULD_NOT_APPEAR_IN_CRAFT") ||
		strings.Contains(res.XML, "SHOULD_NOT_APPEAR_COUNTERPART") ||
		strings.Contains(res.XML, "SHOULD_NOT_APPEAR_THREAD") {
		t.Fatalf("craft profile leaked core/root/threads:\n%s", res.XML)
	}
	if !strings.Contains(res.XML, "[近期全局工程折线 · trunk") || !strings.Contains(res.XML, "完成零人格主干复用验证") {
		t.Fatalf("craft profile should reuse subjectless trunk:\n%s", res.XML)
	}
}

func buildRecallBenchFixture(n int, nowMs int64) (*config.Config, *spine.State, []opening.RankCandidate, []spine.SlotRule) {
	cfg := config.DefaultConfig(config.ProfileCompanion)
	lex := []spine.SlotRule{
		{SlotKey: "lex:h8c", Domain: "work", Category: "lexicon", ScopeFilter: "*", Statement: "h8c=hebi8xc|原片归档", Active: true},
	}
	notes := make([]spine.EventNote, n)
	cands := make([]opening.RankCandidate, n)
	for i := range n {
		id := fmt.Sprintf("n_%04d", i)
		scope := "repo:acme/sync-bus"
		title := fmt.Sprintf("决策记录 %04d", i)
		body := "常规模块构建与接口校验决策，保持纯 Go 零 CGO 与本地离线确定性。"
		switch i {
		case n / 3:
			scope = "repo:acme/auth-svc"
			title = "OAuth PKCE 轮换"
			body = "internal/remotemcp/oauth.go 强制 S256 校验并在重放时撤销授权"
		case n / 2:
			scope = "repo:acme/hebi8xc"
			title = "hebi8xc tombstone 清理"
			body = "原片归档删除后同步清理 tombstone 记录，避免重复回填"
		case (2 * n) / 3:
			scope = "repo:acme/sync-bus"
			title = "SQLite 读写隔离"
			body = "pkg/spine/reader.go 使用 mode=ro&immutable=1 与 busy_timeout"
		}
		ts := nowMs - int64(i+1)*600000
		notes[i] = spine.EventNote{
			ID: id, Domain: "work", Scope: scope, DayLocal: "2026-12-20",
			StatusTag: "decided", OccurredAt: ts, Title: title, Decision: body,
			AuthorityAnchor: "h8c://desk/codex:b#id1", Anchors: []string{"h8c://desk/codex:b#id1"},
		}
		cands[i] = opening.RankCandidate{ID: id, Kind: "note", Title: title, Body: body, Timestamp: ts, Scope: scope}
	}
	st := &spine.State{
		Rev:        42,
		SlotRules:  lex,
		EventNotes: notes,
		Marks: []spine.Mark{
			{
				TriggerKey: "mech:sqlite-busy-timeout", MatchTokens: "sqlite,busy_timeout,immutable",
				EffectiveW: 0.85, LastHitAt: nowMs - 86400000,
				Lesson: "SQLite 只读连接必须设置 busy_timeout", Anchors: []string{"h8c://desk/codex:m#id1"},
			},
		},
	}
	return cfg, st, cands, lex
}

func BenchmarkDeterministicRankerMatrix(b *testing.B) {
	nowMs := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC).UnixMilli()
	ranker := opening.DeterministicRanker{}
	queries := []struct {
		name  string
		query string
	}{
		{"short_symbol", "busy_timeout"},
		{"code_path", "internal/remotemcp/oauth.go"},
		{"lexicon_plus_cjk", "h8c tombstone 清理"},
		{"long_conversational_40tok", "please take a careful look at the current conversation and let me know if there is anything else we should verify or adjust before wrapping up this task and moving forward to the next step in our plan today thanks"},
	}
	for _, n := range []int{30, 781, 5000} {
		_, _, cands, lex := buildRecallBenchFixture(n, nowMs)
		for _, q := range queries {
			req := opening.RankRequest{Query: q.query, Scope: "repo:acme/sync-bus", Lexicon: lex, NowMs: nowMs}
			b.Run(fmt.Sprintf("N=%d/%s", n, q.name), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					_ = ranker.Rank(req, cands)
				}
			})
		}
	}
}

func BenchmarkRenderTurnRecallMatrix(b *testing.B) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name  string
		query string
	}{
		{"silent_conversational", "Please run the tests and check the current status before proceeding with anything else"},
		{"anchor_hit", "inspect internal/remotemcp/oauth.go"},
	}
	for _, n := range []int{30, 781, 5000} {
		cfg, st, _, _ := buildRecallBenchFixture(n, now.UnixMilli())
		exclude := []string{"n_0000", "n_0001", "n_0002", "n_0003"}
		for _, tc := range cases {
			opts := opening.TurnRecallOptions{
				Mode: "interactive", Scope: "repo:acme/sync-bus",
				Query: tc.query, ExcludeIDs: exclude, Now: now,
			}
			b.Run(fmt.Sprintf("N=%d/%s", n, tc.name), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					_ = opening.RenderTurnRecall(cfg, st, opts)
				}
			})
		}
	}
}
