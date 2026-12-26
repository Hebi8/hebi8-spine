package compile

import (
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/source"
)

func TestLocateEpisodePrefixForkAndIntactAnchors(t *testing.T) {
	t.Parallel()
	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.EnvelopeRules.AgentMessageRegexes = []string{`^\[AgentRelay\]`}

	const (
		key         = "codex:fork-unit"
		t0          = int64(1796500000000)
		t1          = t0 + 1000
		t2          = t0 + 3600_000
		t3          = t0 + 86400_000
		prefixQuote = "保留只读快照单写者主线不动"
		tailQuote   = "尾段临时开关稍后撤掉"
	)

	// Generation 1 messages (seq 0..2 intact prefix, seq 3 later rewritten).
	m0 := source.RawMessage{ID: 30, Seq: 0, Role: "user", Time: t0, Text: prefixQuote + "，请记入账本。", Anchor: "h8c://desk/" + key + "#id30"}
	m1 := source.RawMessage{ID: 31, Seq: 1, Role: "assistant", Time: t1, Text: "方案 A 或方案 B？", Anchor: "h8c://desk/" + key + "#id31"}
	m2 := source.RawMessage{ID: 32, Seq: 2, Role: "user", Time: t2, Text: "按照b吧", Anchor: "h8c://desk/" + key + "#id32"}
	m3Old := source.RawMessage{ID: 13, Seq: 3, Role: "user", Time: t3, Text: tailQuote, Anchor: "h8c://desk/" + key + "#id13"}
	m3Silent := source.RawMessage{ID: 33, Seq: 3, Role: "user", Time: t3 + 5000, Text: "[AgentRelay] tick", Anchor: "h8c://desk/" + key + "#id33"}

	h01 := chainPrefixHash("", []source.RawMessage{m0, m1})
	h02 := chainPrefixHash(h01, []source.RawMessage{m2})
	h03Old := chainPrefixHash(h02, []source.RawMessage{m3Old})

	// Stored episodes from earlier rowid generations (ep0 recorded at id 1..2, ep1 at id 12..12, ep2 at id 13..13).
	eps := []storedEpisodeSegment{
		{FirstSeq: 0, LastSeq: 1, FirstMsgID: 1, LastMsgID: 2, PrefixHash: h01, Scope: "repo:acme/app"},
		{FirstSeq: 2, LastSeq: 2, FirstMsgID: 12, LastMsgID: 12, PrefixHash: h02, Scope: "repo:acme/app"},
		{FirstSeq: 3, LastSeq: 3, FirstMsgID: 13, LastMsgID: 13, PrefixHash: h03Old, Scope: "repo:acme/app"},
	}

	// 1. Partial tail rewrite locates intact prefix seq 0..2 even after multiple rowid shifts.
	fork := locateEpisodePrefixFork(eps, []source.RawMessage{m0, m1, m2, m3Silent})
	if !fork.HasIntactPrefix || fork.IntactLastSeq != 2 || len(fork.IntactEps) != 2 || len(fork.TailMsgs) != 1 || fork.LastIntactScope != "repo:acme/app" {
		t.Fatalf("unexpected partial fork: %+v", fork)
	}

	// 2. Full-head rewrite (seq 0 mutated) yields HasIntactPrefix == false.
	m0Mut := m0
	m0Mut.Text = "改写了首条消息"
	if headFork := locateEpisodePrefixFork(eps, []source.RawMessage{m0Mut, m1, m2, m3Silent}); headFork.HasIntactPrefix {
		t.Fatalf("expected full-head rewrite to report HasIntactPrefix=false, got %+v", headFork)
	}

	// 3. Tail truncation yields empty TailMsgs while keeping seq 0..2 intact.
	if truncFork := locateEpisodePrefixFork(eps, []source.RawMessage{m0, m1, m2}); !truncFork.HasIntactPrefix || len(truncFork.TailMsgs) != 0 {
		t.Fatalf("unexpected truncated-tail fork: %+v", truncFork)
	}

	// 4. Table-driven H8C anchor classification across multi-generation shifts, dual anchors, and quiet-window Stage 0 notes.
	cleanup := newPartialRewriteCleanup(cfg, "h8c", "", "interactive", fork)
	for _, tc := range []struct {
		name        string
		anchor      string
		isAuthority bool
		occurredAt  int64
		quote       string
		wantIntact  bool
	}{
		{"current-intact-anchor", "h8c://desk/" + key + "#id30", true, t0, prefixQuote, true},
		{"shifted-dual-anchor-authority-in-ep1", "h8c://desk/" + key + "#id12", true, t2, "", true},
		{"shifted-stage0-prefix-quote-unrecorded-id", "h8c://desk/" + key + "#id9", true, t0, prefixQuote, true},
		{"shifted-stage0-prefix-short-unrecorded-id", "h8c://desk/" + key + "#id19", true, t2, "", true},
		{"current-rewritten-tail-anchor", "h8c://desk/" + key + "#id33", true, t3 + 5000, "", false},
		{"dropped-episode-tail-anchor", "h8c://desk/" + key + "#id13", true, t3, tailQuote, false},
		{"quiet-window-shifted-stage0-tail-anchor", "h8c://desk/" + key + "#id3", true, t3, tailQuote, false},
		{"unquoted-tail-observation-anchor", "h8c://desk/" + key + "#id13", false, t3, "", false},
		{"unquoted-prefix-observation-anchor", "h8c://desk/" + key + "#id11", false, t1, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := cleanup.isIntactSessionAnchor(tc.anchor, tc.isAuthority, tc.occurredAt, tc.quote); got != tc.wantIntact {
				t.Fatalf("isIntactSessionAnchor(%s) = %v, want %v", tc.anchor, got, tc.wantIntact)
			}
		})
	}

	// 5. JSONL physical #L anchors compare exact physical line anchors regardless of logical seq ordering.
	j0 := source.RawMessage{ID: 1, Seq: 0, Role: "user", Time: t0, Text: "backfilled prefix", Anchor: "jsonl://chatgpt/main/c.jsonl#L2"}
	jTail := source.RawMessage{ID: 2, Seq: 40, Role: "user", Time: t3, Text: "rewritten first physical line", Anchor: "jsonl://chatgpt/main/c.jsonl#L1"}
	jCleanup := newPartialRewriteCleanup(cfg, "jsonl", "", "interactive", prefixForkResult{
		HasIntactPrefix: true,
		IntactLastSeq:   0,
		IntactMsgs:      []source.RawMessage{j0},
		TailMsgs:        []source.RawMessage{jTail},
	})
	if !jCleanup.isIntactSessionAnchor("jsonl://chatgpt/main/c.jsonl#L2", true, t0, "") {
		t.Fatalf("expected JSONL intact physical line #L2 to stay intact")
	}
	if jCleanup.isIntactSessionAnchor("jsonl://chatgpt/main/c.jsonl#L1", true, t3, "") {
		t.Fatalf("expected JSONL rewritten physical line #L1 to be marked non-intact")
	}
}
