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
