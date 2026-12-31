package opening_test

import (
	"fmt"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Hebi8/hebi8-spine/pkg/opening"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

func isRaceBuild() bool {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return false
	}
	for _, s := range bi.Settings {
		if s.Key == "-race" && s.Value == "true" {
			return true
		}
	}
	return false
}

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

func TestCleanIntentTextStripsUIEchoBlocks(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		raw      string
		want     string
		absent   []string
		contains []string
	}{
		{
			name: "prose_above_adjust_block",
			raw: "起码给提案展示具体摘要，不要只看编号。\n\n[界面交互调整]\n" +
				"- 待办多选: 批准提案 prop_20261226_a（临时 worktree 合流）、批准提案 prop_20261226_b（浏览器配置）\n" +
				"- 接下来推进: 治理过程卡噪音（推荐）",
			contains: []string{"起码给提案展示具体摘要"},
			absent:   []string{"界面交互调整", "prop_20261226_a", "worktree", "浏览器配置"},
		},
		{
			name: "pure_action_block_yields_empty",
			raw: "[界面交互操作] 执行提案裁决并按所选方案推进\n" +
				"- 提案 ①: 批准更新\n" +
				"- 提案 ②: 批准更新",
			want: "",
		},
		{
			name: "preserves_prose_above_and_below_with_crlf",
			raw: "先核对 sqlite 触发器。\r\n\r\n[界面交互操作] 提交选项\r\n" +
				"- 选项 A: 启用压缩\r\n" +
				"  - 子项 B: 保持现状\r\n\r\n" +
				"另外看看 pkg/opening/rank.go 的排序阈值。",
			contains: []string{"先核对 sqlite 触发器", "pkg/opening/rank.go"},
			absent:   []string{"界面交互操作", "选项 A", "子项 B"},
		},
		{
			name:     "midline_mention_preserved",
			raw:      "我们要在 CleanIntentText 里剥掉 [界面交互调整] 这种表单回显块。",
			contains: []string{"[界面交互调整]", "CleanIntentText"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := opening.CleanIntentText(tc.raw)
			if tc.want != "" || tc.name == "pure_action_block_yields_empty" {
				if got != tc.want {
					t.Fatalf("got %q, want %q", got, tc.want)
				}
			}
			for _, w := range tc.contains {
				if !strings.Contains(got, w) {
					t.Errorf("missing %q in %q", w, got)
				}
			}
			for _, a := range tc.absent {
				if strings.Contains(got, a) {
					t.Errorf("echo leaked %q into %q", a, got)
				}
			}
		})
	}
}

func TestCleanIntentTextStripsSyntheticWakeupsAndVoiceHints(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		raw      string
		want     string
		exact    bool
		contains []string
		absent   []string
	}{
		{
			name:     "self_closing_inbound_message_keeps_speech",
			raw:      `<inbound_message id="m1" sender="human" />帮我看看 pkg/spine/reader.go 的只读连接`,
			contains: []string{"帮我看看 pkg/spine/reader.go 的只读连接"},
			absent:   []string{"inbound_message", `sender="human"`},
		},
		{
			name: "synthetic_xml_wrappers_stripped",
			raw: "<session_fold_opening rev=\"3\">\npkg/spine/reader.go old summary\n</session_fold_opening>\n" +
				"<user_participated_inbox>internal/remotemcp/oauth.go</user_participated_inbox>\n" +
				"<cross_adapter_delta>mech:sqlite-lock</cross_adapter_delta>\n好的，继续",
			want:  "好的，继续",
			exact: true,
		},
		{
			name:     "orphan_synthetic_closing_tag_stripped",
			raw:      "truncated fold tail pkg/spine/reader.go </session_fold_opening>\nInspect internal/remotemcp/oauth.go",
			contains: []string{"Inspect internal/remotemcp/oauth.go"},
			absent:   []string{"truncated fold tail", "reader.go", "session_fold_opening"},
		},
		{
			name:     "inline_voice_mode_hint_keeps_surrounding_words",
			raw:      "[Voice Mode active: duplex, lang=zh] 顺便查一下 [Voice Mode active: tts=on] pkg/spine/reader.go",
			contains: []string{"顺便查一下", "pkg/spine/reader.go"},
			absent:   []string{"Voice Mode active", "duplex", "tts=on"},
		},
		{
			name: "voice_prewarm_standby_head_yields_empty",
			raw: "<USER_REQUEST>\n<session_fold_opening>old</session_fold_opening>\n" +
				"[Voice Prewarm Standby]\nWaiting for audio input on pkg/spine/reader.go\n</USER_REQUEST>",
			want:  "",
			exact: true,
		},
		{
			name:  "bus_wakeup_head_yields_empty",
			raw:   "<inbound_message id=\"sys1\" />\n[Bus Wakeup · from=task_1]\nInspect internal/remotemcp/oauth.go",
			want:  "",
			exact: true,
		},
		{
			name:  "system_prefix_head_yields_empty",
			raw:   "[来自 system: scheduler] 定时检查 pkg/spine/reader.go",
			want:  "",
			exact: true,
		},
		{
			name:     "mid_sentence_prose_mentions_preserved",
			raw:      "我们要在 CleanIntentText 里剥掉 [Voice Prewarm Standby]、[Bus Wakeup] 和 [来自 system: cron] 这种块。",
			contains: []string{"CleanIntentText", "[Voice Prewarm Standby]", "[Bus Wakeup]", "[来自 system: cron]"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := opening.CleanIntentText(tc.raw)
			if tc.exact && got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
			for _, w := range tc.contains {
				if !strings.Contains(got, w) {
					t.Errorf("missing %q in %q", w, got)
				}
			}
			for _, a := range tc.absent {
				if strings.Contains(got, a) {
					t.Errorf("leaked %q into %q", a, got)
				}
			}
		})
	}
}

func TestDeterministicRankerCJKAndRareIDFPrecision(t *testing.T) {
	t.Parallel()
	nowMs := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC).UnixMilli()
	lex := []spine.SlotRule{
		{SlotKey: "lex:h8c", Active: true, Domain: "work", Category: "lexicon", Statement: "h8c=hebi8xc|原片归档"},
	}

	candidates := []opening.RankCandidate{
		{ID: "n_visual", Kind: "note", Title: "提案展示可视化与重新渲染", Body: "前端页面显示出来后支持重新渲染与可视化悬浮预览", Timestamp: nowMs - 86400000*4},
		{ID: "n_oauth", Kind: "note", Title: "OAuth 令牌续期", Body: "oauth 令牌续期采用旋转刷新并撤销重放授权", Timestamp: nowMs - 86400000*6},
		{ID: "n_sqlite", Kind: "note", Title: "SQLite 触发器死锁", Body: "sqlite 触发器死锁排查与 recursive_triggers 约束", Timestamp: nowMs - 86400000*8},
		{ID: "n_vpn", Kind: "note", Title: "Tailscale 断连恢复", Body: "tailscale 断连后重连与出站超时退避策略", Timestamp: nowMs - 86400000*10},
		{ID: "n_archive", Kind: "note", Title: "hebi8xc 墓碑清理", Body: "原片归档 tombstone 清理与单调水位线", Timestamp: nowMs - 86400000*12},
	}
	// Pad to >= 25 candidates so n>=20 rareIDF (df*10 <= n) is enforced; 5 pad notes share semi-common terms (df=5/30 -> highIDF but NOT rareIDF).
	for i := range 25 {
		body := "常规工程迭代与构建脚本维护"
		if i < 5 {
			body = "界面布局与交互按钮调整记录"
		}
		candidates = append(candidates, opening.RankCandidate{
			ID:        fmt.Sprintf("n_pad_%02d", i),
			Kind:      "note",
			Title:     fmt.Sprintf("常规记录 %02d", i),
			Body:      body,
			Timestamp: nowMs - int64(i+1)*3600000,
		})
	}

	ranker := opening.DeterministicRanker{}

	// 1. Single ordinary 3-4 char CJK words in one contiguous run must NOT trigger HighConfidenceHit.
	for _, query := range []string{
		"可视化",
		"显示出来",
		"重新渲染",
		"能不能把界面重新渲染一下",
		"起码用一个可视化一点的说法来放出来",
		"界面布局 交互按钮", // 2 CJK runs, both df=5/30 (<=N/4 highIDF, but >N/10 not rareIDF)
	} {
		ranked := ranker.Rank(opening.RankRequest{Query: query, Lexicon: lex, NowMs: nowMs}, candidates)
		for _, item := range ranked {
			if item.HighConfidenceHit {
				t.Errorf("generic/non-rare query %q unexpectedly set HighConfidenceHit on %s (score=%.2f)", query, item.ID, item.Score)
			}
		}
	}

	// 2. Multi-word / mixed technical queries, lexicon+domain, and symbols still trigger HighConfidenceHit.
	hits := []struct {
		query  string
		wantID string
	}{
		{"OAuth 令牌续期", "n_oauth"},
		{"oauth 令牌续期", "n_oauth"},
		{"SQLite 触发器死锁", "n_sqlite"},
		{"sqlite 触发器死锁", "n_sqlite"},
		{"Tailscale 断连", "n_vpn"},
		{"tailscale 断连", "n_vpn"},
		{"h8c tombstone 清理", "n_archive"},
		{"recursive_triggers 检查", "n_sqlite"},
	}
	for _, tc := range hits {
		ranked := ranker.Rank(opening.RankRequest{Query: tc.query, Lexicon: lex, NowMs: nowMs}, candidates)
		if len(ranked) == 0 || ranked[0].ID != tc.wantID || !ranked[0].HighConfidenceHit {
			t.Errorf("query %q: got top=%+v, want ID=%s HighConfidenceHit=true", tc.query, ranked[0], tc.wantID)
		}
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
	// Non-race builds assert tight pure-Go latency (<15ms across local & shared 2-vCPU CI VMs);
	// -race adds 10x-35x ThreadSanitizer shadow-memory instrumentation under parallel package load.
	ceiling := 15 * time.Millisecond
	if isRaceBuild() {
		ceiling = 250 * time.Millisecond
	}
	allocs := testing.AllocsPerRun(5, func() {
		_ = ranker.Rank(req, cands)
	})
	t.Logf("1670 candidates allocs/run: %.0f", allocs)
	if median >= ceiling {
		t.Fatalf("ranking latency too high (%v >= %v, race=%v)", median, ceiling, isRaceBuild())
	}
}

func TestDeterministicRankerLargeCorpusLiteralAnchorGate(t *testing.T) {
	t.Parallel()
	nowMs := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC).UnixMilli()
	lex := []spine.SlotRule{
		{SlotKey: "lex:h8c", Active: true, Domain: "work", Category: "lexicon", Statement: "h8c=hebi8xc|原片归档"},
	}

	candidates := []opening.RankCandidate{
		{ID: "n_oauth", Kind: "note", Title: "OAuth 令牌续期", Body: "oauth 令牌续期采用旋转刷新并撤销重放授权", Timestamp: nowMs - 86400000*2},
		{ID: "n_sqlite", Kind: "note", Title: "SQLite 触发器死锁", Body: "sqlite 触发器死锁排查与 pkg/spine/reader.go busy_timeout 约束", Timestamp: nowMs - 86400000*3},
		{ID: "n_vpn", Kind: "note", Title: "Tailscale 断连恢复", Body: "tailscale 断连后重连与出站超时退避策略", Timestamp: nowMs - 86400000*4},
		{ID: "n_sandbox", Kind: "note", Title: "权限沙箱配置", Body: "容器网络隔离与只读挂载权限边界检查", Timestamp: nowMs - 86400000*5},
		{ID: "n_archive", Kind: "note", Title: "hebi8xc 墓碑清理", Body: "原片归档 tombstone 清理与单调水位线", Timestamp: nowMs - 86400000*6},
		{ID: "n_body_scatter", Kind: "note", Title: "无关的通用周报标题", Body: "今天顺手提到了量子纠缠与星际航行还有面板对齐和按钮渲染", Timestamp: nowMs - 86400000*7},
		{ID: "mark:mech:sqlite-lock", Kind: "mark", TriggerKey: "mech:sqlite-lock", Title: "go,sqlite", Body: "并发读取禁止复用写连接", Timestamp: nowMs - 86400000*1},
		{ID: "mark:tool:ui-tags", Kind: "mark", TriggerKey: "tool:ui-generic", Title: "canvas,webpack,sidebar", Body: "常规前端构建日志提示", Timestamp: nowMs - 86400000*1},
	}
	for i := range 412 {
		body := "常规工程迭代与构建脚本维护 follow-up check"
		if i < 120 {
			body += " single-user local-first"
		}
		if i < 30 {
			body += " 面板对齐 按钮渲染 样式调整"
		}
		candidates = append(candidates, opening.RankCandidate{
			ID:        fmt.Sprintf("n_bg_%03d", i),
			Kind:      "note",
			Title:     fmt.Sprintf("常规日志 %03d", i),
			Body:      body,
			Timestamp: nowMs - int64(i+1)*3600000,
		})
	}

	ranker := opening.DeterministicRanker{}

	negatives := []struct {
		name  string
		query string
	}{
		{"multi_clause_cn_workflow", "先把刚才聊的那个页面布局改顺一点然后顺便帮我看看按钮渲染和面板对齐有没有歪掉"},
		{"multi_clause_en_workflow", "can you double check the sidebar alignment and make sure follow-up notes read cleanly after refreshing"},
		{"japanese_chat", "ちょっと画面のレイアウトとボタンの表示を確認してもらえますか"},
		{"body_only_rare_scatter", "关于量子纠缠和星际航行这两个词只是顺手举例聊聊看今天要不要继续做前端"},
		{"mark_single_tag_noise", "帮我顺手看看 canvas 相关的显示问题是不是又出什么小毛病了"},
		{"ubiquitous_hyphen_symbol", "keep single-user design simple and clean"},
	}
	for _, tc := range negatives {
		t.Run("neg_"+tc.name, func(t *testing.T) {
			ranked := ranker.Rank(opening.RankRequest{Query: tc.query, Lexicon: lex, NowMs: nowMs}, candidates)
			for _, item := range ranked {
				if item.HighConfidenceHit {
					t.Errorf("negative query %q unexpectedly set HighConfidenceHit on %s (score=%.2f)", tc.query, item.ID, item.Score)
				}
			}
		})
	}

	positives := []struct {
		query  string
		wantID string
	}{
		{"OAuth 令牌续期", "n_oauth"},
		{"SQLite 触发器死锁", "n_sqlite"},
		{"Tailscale 断连", "n_vpn"},
		{"帮我看一下那个容器网络权限沙箱", "n_sandbox"},
		{"pkg/spine/reader.go", "n_sqlite"},
		{"busy_timeout", "n_sqlite"},
		{"mech:sqlite-lock", "mark:mech:sqlite-lock"},
		{"h8c tombstone 清理", "n_archive"},
		{"帮我回想一下之前讨论过的那个 OAuth 令牌续期 方案后来是怎么落地的能不能再讲一遍", "n_oauth"},
	}
	for _, tc := range positives {
		t.Run("pos_"+tc.wantID+"_"+tc.query, func(t *testing.T) {
			ranked := ranker.Rank(opening.RankRequest{Query: tc.query, Lexicon: lex, NowMs: nowMs}, candidates)
			if len(ranked) == 0 || ranked[0].ID != tc.wantID || !ranked[0].HighConfidenceHit {
				t.Errorf("positive query %q: got top=%+v, want ID=%s HighConfidenceHit=true", tc.query, ranked[0], tc.wantID)
			}
		})
	}
}

func TestDeterministicRankerParityAndEdgeCases(t *testing.T) {
	t.Parallel()
	ranker := opening.DeterministicRanker{}

	t.Run("key_only_df_parity_without_scoring", func(t *testing.T) {
		cands := []opening.RankCandidate{
			{ID: "a", Kind: "note", Title: "Note A", Body: "sqlite wal"},
			{ID: "b", Kind: "mark", TriggerKey: "mech:sqlite-lock", Title: "go", Body: "other"},
			{ID: "c", Kind: "note", Title: "Note C", Body: "plain"},
		}
		ranked := ranker.Rank(opening.RankRequest{Query: "sqlite"}, cands)
		// "sqlite" appears in body of a and TriggerKey of b -> df=2 (not df=1), and b must score 0.
		if ranked[0].ID != "a" || ranked[1].Score != 0 {
			t.Fatalf("expected a scored and b unscored (key-only DF), got %+v", ranked)
		}
		// ln(1 + 4/3) = 0.84729786; score = 2.0 * ln(1 + 4/3) = 1.69459572
		if diff := ranked[0].Score - 1.69459572; diff < -1e-5 || diff > 1e-5 {
			t.Fatalf("expected df=2 score ~1.6946, got %.6f", ranked[0].Score)
		}
	})

	t.Run("common_symbol_no_extra_trigger_key_bonus", func(t *testing.T) {
		cands := []opening.RankCandidate{
			{ID: "m", Kind: "mark", TriggerKey: "mech:follow-up", Title: "go", Body: "follow-up note"},
			{ID: "n1", Kind: "note", Title: "A", Body: "follow-up"},
			{ID: "n2", Kind: "note", Title: "B", Body: "follow-up"},
			{ID: "n3", Kind: "note", Title: "C", Body: "other"},
		}
		ranked := ranker.Rank(opening.RankRequest{Query: "follow-up"}, cands)
		var mItem opening.RankedItem
		for _, it := range ranked {
			if it.ID == "m" {
				mItem = it
			}
		}
		// scoreExactHit is already true from qTokSymbol -> no extra +7.5 bonus (~10.4 vs ~17.9); highIDF is false (df=3/4) -> no inject.
		if mItem.Score >= 12.0 || mItem.HighConfidenceHit {
			t.Fatalf("expected no +7.5 bonus and HighConfidenceHit=false on common symbol+key, got %+v", mItem)
		}
	})

	t.Run("one_rune_non_ascii_lexicon_alias", func(t *testing.T) {
		lex := []spine.SlotRule{
			{SlotKey: "lex:db", Active: true, Domain: "work", Category: "lexicon", Statement: "db=库"},
		}
		cands := []opening.RankCandidate{
			{ID: "n_hit", Kind: "note", Title: "主库备份", Body: "快照同步与主库恢复"},
			{ID: "n_miss", Kind: "note", Title: "前端样式", Body: "常规页面调整"},
		}
		ranked := ranker.Rank(opening.RankRequest{Query: "db 备份", Lexicon: lex}, cands)
		if ranked[0].ID != "n_hit" || ranked[0].Score <= 0 || !ranked[0].HighConfidenceHit {
			t.Fatalf("expected 1-rune alias db=库 to match n_hit, got %+v", ranked[0])
		}
	})

	t.Run("mark_two_match_tokens_never_bypass_trigger_key", func(t *testing.T) {
		cands := []opening.RankCandidate{
			{ID: "mark:tool:ui", Kind: "mark", TriggerKey: "tool:ui-generic", Title: "canvas,sidebar", Body: "layout glitch"},
		}
		for i := range 30 {
			cands = append(cands, opening.RankCandidate{ID: fmt.Sprintf("pad_%02d", i), Kind: "note", Title: "Log", Body: "routine"})
		}
		ranked := ranker.Rank(opening.RankRequest{Query: "canvas sidebar"}, cands)
		for _, it := range ranked {
			if it.ID == "mark:tool:ui" && it.HighConfidenceHit {
				t.Fatalf("mark matched only on MatchTokens must not trigger HighConfidenceHit: %+v", it)
			}
		}
	})

	t.Run("cross_field_multiword_alias_df_and_independent_trigger_key", func(t *testing.T) {
		lex := []spine.SlotRule{{SlotKey: "lex:ci", Active: true, Domain: "work", Category: "lexicon", Statement: "ci=cache invalidation"}}
		cands := []opening.RankCandidate{
			{ID: "a", Kind: "note", Title: "cache invalidation", Body: "ttl"},
			{ID: "b", Kind: "mark", TriggerKey: "mech:cache", Title: "", Body: "invalidation"},
		}
		ranked := ranker.Rank(opening.RankRequest{Query: "ci", Lexicon: lex}, cands)
		// Baseline full concat matches "cache invalidation" across TriggerKey+" "+Body on b -> df=2 -> score = 1.8 * 1.25 * ln(2) = 1.559581.
		if diff := ranked[0].Score - 1.559581156; diff < -1e-5 || diff > 1e-5 {
			t.Fatalf("expected cross-field multiword alias df=2 score ~1.559581, got %.6f", ranked[0].Score)
		}

		mCands := []opening.RankCandidate{
			{ID: "m_rot", Kind: "mark", TriggerKey: "mech:rotation", Title: "go", Body: "follow-up check"},
			{ID: "n1", Kind: "note", Title: "A", Body: "follow-up"},
			{ID: "n2", Kind: "note", Title: "B", Body: "follow-up"},
			{ID: "n3", Kind: "note", Title: "C", Body: "other"},
		}
		rRot := ranker.Rank(opening.RankRequest{Query: "rotation follow-up"}, mCands)
		if rRot[0].ID != "m_rot" || !rRot[0].HighConfidenceHit {
			t.Fatalf("independent TriggerKey mech:rotation must not be masked by common symbol follow-up: %+v", rRot[0])
		}
	})

	t.Run("cross_scope_entropy_separates_bursty_topic_from_diffuse_habit", func(t *testing.T) {
		// N = 400 across 10 distinct repo scopes:
		// - Bursty topic term "切片编排" appears 16 times, all inside 1 scope (H=0 => effDF=16 <= sqrt(400)=20 -> rare!).
		// - Diffuse habit term "结论核对" appears 12 times across 6 scopes (df^2*2^H = 144*6 = 864 > 400 -> NOT rare!).
		// - Cross-cutting bug "跨域预检拒绝" appears 6 times across 6 scopes (df^2*2^H = 36*6 = 216 <= 400 -> stays rare!).
		var cands []opening.RankCandidate
		for i := range 16 {
			cands = append(cands, opening.RankCandidate{
				ID: fmt.Sprintf("n_burst_%02d", i), Kind: "note", Scope: "repo:acme/orbit",
				Title: "切片编排收敛", Body: "单写者有向图调度与状态收敛", Timestamp: int64(1000 - i),
			})
		}
		for i := range 12 {
			cands = append(cands, opening.RankCandidate{
				ID: fmt.Sprintf("n_diff_%02d", i), Kind: "note", Scope: fmt.Sprintf("repo:acme/svc-%d", i%6),
				Title: "阶段结论核对", Body: "日常推进记录与构建输出检查", Timestamp: int64(900 - i),
			})
		}
		for i := range 6 {
			cands = append(cands, opening.RankCandidate{
				ID: fmt.Sprintf("n_xcut_%02d", i), Kind: "note", Scope: fmt.Sprintf("repo:acme/svc-%d", i),
				Title: "跨域预检拒绝", Body: "通配源凭据校验拦截", Timestamp: int64(800 - i),
			})
		}
		for i := len(cands); i < 400; i++ {
			cands = append(cands, opening.RankCandidate{
				ID: fmt.Sprintf("n_pad_%03d", i), Kind: "note", Scope: fmt.Sprintf("repo:acme/svc-%d", i%10),
				Title: fmt.Sprintf("日常提交 %03d", i), Body: "常规维护日志",
			})
		}

		rBurst := ranker.Rank(opening.RankRequest{Query: "切片编排 单写者"}, cands)
		if rBurst[0].ID != "n_burst_00" || !rBurst[0].HighConfidenceHit {
			t.Fatalf("expected concentrated bursty topic (df=16, 1 scope) to retain HighConfidenceHit, got %+v", rBurst[0])
		}
		rXcut := ranker.Rank(opening.RankRequest{Query: "跨域预检拒绝 凭据校验"}, cands)
		if rXcut[0].ID != "n_xcut_00" || !rXcut[0].HighConfidenceHit {
			t.Fatalf("expected rare cross-repo bug (df=6 across 6 scopes in N=400) to retain HighConfidenceHit, got %+v", rXcut[0])
		}
		rDiff := ranker.Rank(opening.RankRequest{Query: "结论核对 日常推进"}, cands)
		for _, it := range rDiff {
			if it.HighConfidenceHit {
				t.Fatalf("expected diffuse cross-scope habit words (df=12 across 6 scopes) to suppress HighConfidenceHit, got %+v", it)
			}
		}

		// Exact dyadic boundary N=1728, df=24 across scopes [16,4,1,1,1,1] => H=log2(3), effDF^2 = 24^2 * 3 = 1728:
		// must remain rare and permutation-invariant regardless of candidate scope ordering.
		dist := []int{16, 4, 1, 1, 1, 1}
		buildBoundary := func(order []int) []opening.RankCandidate {
			out := make([]opening.RankCandidate, 0, 1728)
			idx := 0
			for _, si := range order {
				for k := 0; k < dist[si]; k++ {
					out = append(out, opening.RankCandidate{
						ID: fmt.Sprintf("n_bnd_%02d", idx), Kind: "note", Scope: fmt.Sprintf("repo:acme/s-%d", si),
						Title: "临界熵锚点", Body: "唯一伴随锚词",
					})
					idx++
				}
			}
			for len(out) < 1728 {
				out = append(out, opening.RankCandidate{
					ID: fmt.Sprintf("n_bpad_%04d", len(out)), Kind: "note", Scope: "repo:acme/pad",
					Title: "常规填充", Body: "日常记录",
				})
			}
			return out
		}
		rAsc := ranker.Rank(opening.RankRequest{Query: "临界熵 唯一伴随"}, buildBoundary([]int{5, 4, 3, 2, 1, 0}))
		rDesc := ranker.Rank(opening.RankRequest{Query: "临界熵 唯一伴随"}, buildBoundary([]int{0, 1, 2, 3, 4, 5}))
		if !rAsc[0].HighConfidenceHit || !rDesc[0].HighConfidenceHit {
			t.Fatalf("expected exact boundary effDF^2==N to stay rare under both scope orders: asc=%+v desc=%+v", rAsc[0], rDesc[0])
		}
	})
}

func TestDeterministicRankerGenericFilenameGate(t *testing.T) {
	t.Parallel()
	nowMs := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC).UnixMilli()
	ranker := opening.DeterministicRanker{}

	cands := []opening.RankCandidate{
		{ID: "n_cfg_bar", Kind: "note", Title: "cmd/bar/config.go defaults", Body: "tuned timeout in cmd/bar/config.go and updated README.md", Timestamp: nowMs - 86400000*2},
		{ID: "n_cfg_foo", Kind: "note", Title: "internal/foo/config.go schema", Body: "migrated loader inside internal/foo/config.go", Timestamp: nowMs - 86400000*3},
		{ID: "n_cfg_json", Kind: "note", Title: "config.json fields", Body: "updated defaults in config.json and settings.json and default.json", Timestamp: nowMs - 86400000*3},
		{ID: "n_cfg_misc", Kind: "note", Title: "schema.json manifest.json", Body: "synced config.yaml config.yml config.toml", Timestamp: nowMs - 86400000*3},
		{ID: "n_tibo", Kind: "note", Title: "Authority snapshot", Body: "exported tibo-authority-live.json for replay check", Timestamp: nowMs - 86400000*4},
		{ID: "n_rank_query", Kind: "note", Title: "Query parsing", Body: "updated genericFileBasenames in pkg/opening/rank_query.go", Timestamp: nowMs - 86400000*4},
		{ID: "n_main", Kind: "note", Title: "cmd/other/main.go entrypoint", Body: "wired flags in main.go and Makefile", Timestamp: nowMs - 86400000*4},
		{ID: "n_srv_beta", Kind: "note", Title: "cmd/beta/server.go listener", Body: "graceful shutdown in server.go and go.mod", Timestamp: nowMs - 86400000*5},
		{ID: "n_idx_tsx", Kind: "note", Title: "web/src/index.tsx layout", Body: "updated root render in index.tsx", Timestamp: nowMs - 86400000*5},
		{ID: "n_turn", Kind: "note", Title: "Turn recall budget", Body: "capped volatile tail in pkg/opening/turn_recall.go", Timestamp: nowMs - 86400000*6},
		{ID: "n_dag", Kind: "note", Title: "DAG scheduling", Body: "fixed cycle guard in dag_orchestrator.go", Timestamp: nowMs - 86400000*7},
		{ID: "n_swift", Kind: "note", Title: "Audio VAD pipeline", Body: "tuned PersonalPreVadVDSP.swift windowing", Timestamp: nowMs - 86400000*8},
		{ID: "n_rank", Kind: "note", Title: "Ranking precision", Body: "tightened IDF threshold in pkg/opening/rank.go", Timestamp: nowMs - 86400000*9},
		{ID: "mark:mech:config", Kind: "mark", TriggerKey: "mech:config", Title: "go,config", Body: "guard configuration loading defaults", Timestamp: nowMs - 86400000*10},
		{ID: "n_pad_01", Kind: "note", Title: "Routine note 1", Body: "general maintenance log", Timestamp: nowMs - 86400000*10},
		{ID: "n_pad_02", Kind: "note", Title: "Routine note 2", Body: "general maintenance log", Timestamp: nowMs - 86400000*11},
	}

	cases := []struct {
		name    string
		query   string
		wantID  string
		wantHit bool
	}{
		// Bare generic filenames must NOT trigger HighConfidenceHit (including vs mark:mech:config).
		{name: "bare_config_go", query: "check config.go", wantHit: false},
		{name: "bare_config_json_zh", query: "config.json 里面加个字段怎么写", wantHit: false},
		{name: "bare_settings_json_zh", query: "settings.json 怎么配", wantHit: false},
		{name: "bare_default_json", query: "edit default.json", wantHit: false},
		{name: "bare_schema_json", query: "check schema.json", wantHit: false},
		{name: "bare_manifest_json", query: "update manifest.json", wantHit: false},
		{name: "bare_config_yaml", query: "edit config.yaml", wantHit: false},
		{name: "bare_config_yml", query: "edit config.yml", wantHit: false},
		{name: "bare_config_toml", query: "edit config.toml", wantHit: false},
		{name: "bare_main_go", query: "inspect main.go", wantHit: false},
		{name: "bare_server_go", query: "update server.go", wantHit: false},
		{name: "bare_readme_md", query: "edit README.md", wantHit: false},
		{name: "bare_makefile", query: "check Makefile", wantHit: false},
		{name: "bare_go_mod", query: "update go.mod", wantHit: false},
		{name: "bare_index_ts_no_tsx_collision", query: "edit index.ts", wantHit: false},
		// Qualified path with generic basename must NOT falsely match a different directory's copy or mark:mech:config.
		{name: "qualified_generic_cross_dir_config", query: "fix internal/baz/config.go", wantHit: false},
		{name: "qualified_generic_cross_dir_server", query: "fix internal/alpha/server.go", wantHit: false},
		// Explicit trigger-key and bare non-filename stem queries MUST still match mark:mech:config.
		{name: "explicit_trigger_key_mech_config", query: "fix mech:config", wantID: "mark:mech:config", wantHit: true},
		{name: "explicit_stem_config", query: "check config", wantID: "mark:mech:config", wantHit: true},
		// Qualified path with generic basename MUST still match its exact full path.
		{name: "qualified_generic_exact_path", query: "fix internal/foo/config.go", wantID: "n_cfg_foo", wantHit: true},
		// Distinctive bare filenames and cross-directory distinctive basenames remain exact anchors.
		{name: "distinctive_bare_turn_recall", query: "check turn_recall.go", wantID: "n_turn", wantHit: true},
		{name: "distinctive_cross_dir_basename_turn_recall", query: "check cmd/tool/turn_recall.go", wantID: "n_turn", wantHit: true},
		{name: "distinctive_bare_dag_orchestrator", query: "check dag_orchestrator.go", wantID: "n_dag", wantHit: true},
		{name: "distinctive_bare_swift", query: "check PersonalPreVadVDSP.swift", wantID: "n_swift", wantHit: true},
		{name: "distinctive_bare_tibo_json", query: "check tibo-authority-live.json", wantID: "n_tibo", wantHit: true},
		{name: "distinctive_bare_rank_query_go", query: "check rank_query.go", wantID: "n_rank_query", wantHit: true},
		{name: "qualified_distinctive_basename", query: "inspect pkg/opening/rank.go", wantID: "n_rank", wantHit: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ranked := ranker.Rank(opening.RankRequest{Query: tc.query, NowMs: nowMs}, cands)
			if tc.wantHit {
				if len(ranked) == 0 || ranked[0].ID != tc.wantID || !ranked[0].HighConfidenceHit {
					t.Fatalf("query %q: got top=%+v, want ID=%s HighConfidenceHit=true", tc.query, ranked[0], tc.wantID)
				}
				return
			}
			for _, it := range ranked {
				if it.HighConfidenceHit {
					t.Fatalf("query %q unexpectedly triggered HighConfidenceHit on %s (score=%.2f)", tc.query, it.ID, it.Score)
				}
			}
		})
	}

	t.Run("bare_config_go_keeps_positive_lexical_score", func(t *testing.T) {
		ranked := ranker.Rank(opening.RankRequest{Query: "check config.go", NowMs: nowMs}, cands)
		var cfgScore, padScore float64
		for _, it := range ranked {
			if it.ID == "n_cfg_bar" {
				cfgScore = it.Score
			} else if it.ID == "n_pad_01" {
				padScore = it.Score
			}
		}
		if cfgScore <= padScore+1.0 {
			t.Fatalf("expected bare config.go match to retain lexical ranking boost: n_cfg_bar=%.4f vs n_pad_01=%.4f", cfgScore, padScore)
		}
	})

	t.Run("index_ts_does_not_score_index_tsx", func(t *testing.T) {
		ranked := ranker.Rank(opening.RankRequest{Query: "edit index.ts", NowMs: nowMs}, cands)
		var tsxScore, srvScore float64
		for _, it := range ranked {
			if it.ID == "n_idx_tsx" {
				tsxScore = it.Score
			} else if it.ID == "n_srv_beta" {
				srvScore = it.Score // same timestamp as n_idx_tsx, unrelated content
			}
		}
		if tsxScore != srvScore {
			t.Fatalf("index.ts must not match index.tsx: n_idx_tsx=%.6f vs unrelated same-ts n_srv_beta=%.6f", tsxScore, srvScore)
		}
	})
}
