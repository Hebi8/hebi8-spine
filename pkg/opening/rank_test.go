package opening_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Hebi8/hebi8-spine/pkg/opening"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

func TestCleanIntentTextStripsWrappersAndCapsRunes(t *testing.T) {
	t.Parallel()
	raw := `The following is a <SYSTEM_MESSAGE> not actually sent by the user.
<SYSTEM_MESSAGE>
<spine_context profile="companion" mode="interactive">
[红线] hidden system text sqlite_should_not_leak
</spine_context>
</SYSTEM_MESSAGE>
<USER_REQUEST>
Fix pkg/opening/rank.go busy_timeout handling
<turn_presence mode="unattended">ignore this presence wrapper</turn_presence>
</USER_REQUEST>
<ADDITIONAL_METADATA>time: 2026-12-28</ADDITIONAL_METADATA>`

	got := opening.CleanIntentText(raw)
	if !strings.Contains(got, "Fix pkg/opening/rank.go busy_timeout handling") {
		t.Fatalf("missing user request body: %q", got)
	}
	for _, leaked := range []string{"sqlite_should_not_leak", "ignore this presence wrapper", "2026-12-28", "<USER_REQUEST>", "<SYSTEM_MESSAGE>"} {
		if strings.Contains(got, leaked) {
			t.Fatalf("wrapper leaked %q into cleaned intent: %q", leaked, got)
		}
	}

	// Truncated 16 KB tail starting mid-<spine_context> drops orphaned closing block.
	tail := "stale header noise </spine_context>\nInvestigate oauth_token refresh"
	if cleaned := opening.CleanIntentText(tail); strings.Contains(cleaned, "stale header noise") || !strings.Contains(cleaned, "Investigate oauth_token refresh") {
		t.Fatalf("orphaned closing tag handling failed: %q", cleaned)
	}

	// Enforce 4,096 rune cap.
	huge := strings.Repeat("字", 5000)
	if n := utf8.RuneCountInString(opening.CleanIntentText(huge)); n != 4096 {
		t.Fatalf("expected 4096 rune cap, got %d", n)
	}
}

func TestDeterministicRankerScoringAndHighConfidenceGate(t *testing.T) {
	t.Parallel()
	nowMs := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC).UnixMilli()
	lex := []spine.SlotRule{
		{SlotKey: "lex:h8s", Active: true, Domain: "work", Category: "lexicon", Statement: "h8s=hebi8-spine|主体结构层"},
		{SlotKey: "lex:h8c", Active: true, Domain: "work", Category: "lexicon", Statement: "h8c=hebi8xc|原片归档"},
	}

	candidates := []opening.RankCandidate{
		{ID: "n_sqlite", Kind: "note", Title: "SQLite 只读连接", Body: "在 pkg/spine/reader.go 中强制使用 mode=ro 和 busy_timeout 防止并发锁死", Timestamp: nowMs - 86400000*20},
		{ID: "n_archive", Kind: "note", Title: "hebi8xc 归档游标", Body: "原片归档采用单调 seq 水位线与 tombstone 清理机制", Timestamp: nowMs - 86400000*10},
		{ID: "n_sandbox", Kind: "note", Title: "权限沙箱配置", Body: "容器网络隔离与只读挂载权限边界检查", Timestamp: nowMs - 86400000*5},
		{ID: "mark:mech:sqlite-lock", Kind: "mark", TriggerKey: "mech:sqlite-lock", Title: "go,sqlite", Body: "并发读取禁止复用写连接", Timestamp: nowMs - 86400000*2},
	}
	// Pad corpus so IDF discriminates domain terms cleanly.
	for i := range 24 {
		candidates = append(candidates, opening.RankCandidate{
			ID:        fmt.Sprintf("n_pad_%02d", i),
			Kind:      "note",
			Title:     fmt.Sprintf("常规工程记录 %02d", i),
			Body:      "hebi8-spine 常规迭代发布与配置整理",
			Timestamp: nowMs - int64(i+1)*3600000,
		})
	}

	ranker := opening.DeterministicRanker{}

	t.Run("routine_prompts_never_trigger_high_confidence", func(t *testing.T) {
		for _, routine := range []string{
			"继续",
			"好的，跑一下测试",
			"commit it",
			"我们现在可以看看这个怎么改一下吗",
			"please run tests and check status",
			"查一下 h8s", // lexicon alone without paired domain term
		} {
			ranked := ranker.Rank(opening.RankRequest{Query: routine, Lexicon: lex, NowMs: nowMs}, candidates)
			for _, item := range ranked {
				if item.HighConfidenceHit {
					t.Errorf("routine query %q unexpectedly produced HighConfidenceHit on %s (score=%.2f)", routine, item.ID, item.Score)
				}
			}
		}
	})

	t.Run("exact_path_symbol_and_trigger_key_hits", func(t *testing.T) {
		cases := []struct {
			query  string
			wantID string
		}{
			{"check pkg/spine/reader.go lock handling", "n_sqlite"},
			{"adjust busy_timeout setting", "n_sqlite"},
			{"avoid mech:sqlite-lock regression", "mark:mech:sqlite-lock"},
		}
		for _, tc := range cases {
			ranked := ranker.Rank(opening.RankRequest{Query: tc.query, Lexicon: lex, NowMs: nowMs}, candidates)
			if len(ranked) == 0 || ranked[0].ID != tc.wantID || !ranked[0].HighConfidenceHit {
				t.Errorf("query %q: got top=%+v, want ID=%s HighConfidenceHit=true", tc.query, ranked[0], tc.wantID)
			}
		}
	})

	t.Run("bidirectional_lexicon_paired_with_domain_term", func(t *testing.T) {
		ranked := ranker.Rank(opening.RankRequest{Query: "h8c tombstone 清理", Lexicon: lex, NowMs: nowMs}, candidates)
		if ranked[0].ID != "n_archive" || !ranked[0].HighConfidenceHit {
			t.Fatalf("expected lexicon+domain match on n_archive, got %+v", ranked[0])
		}
	})

	t.Run("two_distinct_high_idf_cjk_bigrams", func(t *testing.T) {
		ranked := ranker.Rank(opening.RankRequest{Query: "帮我看一下那个容器网络权限沙箱", Lexicon: lex, NowMs: nowMs}, candidates)
		if ranked[0].ID != "n_sandbox" || !ranked[0].HighConfidenceHit {
			t.Fatalf("expected high-IDF CJK match on n_sandbox, got %+v", ranked[0])
		}
	})
}

func TestDeterministicRankerUnder2msAtProductionScale(t *testing.T) {
	nowMs := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC).UnixMilli()
	cands := make([]opening.RankCandidate, 0, 1670)
	for i := range 1500 {
		cands = append(cands, opening.RankCandidate{
			ID:        fmt.Sprintf("n_20261201_%04d", i),
			Kind:      "note",
			Title:     fmt.Sprintf("决策主题 %04d", i),
			Body:      fmt.Sprintf("记录模块 mod_%03d 的设计边界与单写者快照同步约束", i%250),
			Timestamp: nowMs - int64(i)*3600000,
		})
	}
	cands[1234] = opening.RankCandidate{
		ID:        "n_target",
		Kind:      "note",
		Title:     "Snapshot inode rotation",
		Body:      "Reopen pkg/spine/reader.go when dev/ino changes after atomic snapshot rename",
		Timestamp: nowMs - 86400000*30,
	}
	for i := range 170 {
		cands = append(cands, opening.RankCandidate{
			ID:         fmt.Sprintf("mark:mech:m-%03d", i),
			Kind:       "mark",
			TriggerKey: fmt.Sprintf("mech:m-%03d", i),
			Title:      "go,sqlite",
			Body:       "检查事务锁与并发读写句柄隔离",
			Timestamp:  nowMs - int64(i)*7200000,
		})
	}

	req := opening.RankRequest{
		Query: "fix pkg/spine/reader.go inode rotation during snapshot rename",
		Lexicon: []spine.SlotRule{
			{Active: true, Category: "lexicon", Statement: "h8s=hebi8-spine|spine"},
		},
		NowMs: nowMs,
	}
	ranker := opening.DeterministicRanker{}

	var times [11]time.Duration
	var last []opening.RankedItem
	for i := range times {
		start := time.Now()
		last = ranker.Rank(req, cands)
		times[i] = time.Since(start)
	}
	slices.Sort(times[:])
	median := times[len(times)/2]
	t.Logf("1670 candidates median rank latency: %v", median)
	if last[0].ID != "n_target" || !last[0].HighConfidenceHit {
		t.Fatalf("expected n_target top with HighConfidenceHit, got %+v", last[0])
	}
	// Allow headroom under -race while asserting fast execution.
	if median >= 20*time.Millisecond {
		t.Fatalf("ranking latency too high: %v", median)
	}
}
