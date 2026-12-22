package compile_test

import (
	"context"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/compile"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/source"
	"github.com/Hebi8/hebi8-spine/internal/store"
)

func TestStage0StalePrimaryRequiresTheOriginalReceipt(t *testing.T) {
	ctx := context.Background()
	paths, cfg := setupTestEnv(t)
	nowMs := int64(1797400000000)

	w0, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	if err := w0.Init(ctx, cfg, "", nowMs-48*3600*1000); err != nil {
		t.Fatal(err)
	}
	tx0, err := w0.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Yesterday's daemon session and today's real interactive session are both bound on node n21.
	for _, b := range []store.SessionBindingInput{
		{
			NodeID: "n21", NodeName: "desk", SessionKey: "antigravity:stale-daemon",
			Host: "antigravity", Scope: "repo:acme/repo-a", Domain: "work", PersonaMode: "interactive",
			BoundAt: nowMs - 20*3600*1000,
		},
		{
			NodeID: "n21", NodeName: "desk", SessionKey: "antigravity:today-active",
			Host: "antigravity", Scope: "workspace:general", Domain: "work", PersonaMode: "interactive",
			BoundAt: nowMs - 10*60*1000,
		},
	} {
		if err := store.UpsertSessionBinding(ctx, tx0, cfg, b); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx0.Commit(); err != nil {
		t.Fatal(err)
	}
	_ = w0.Close()

	fs := newFakeSource()
	// Stale primary session exists in source, but its last message was 20 hours ago (< op.CreatedAt - 2m),
	// which previously returned backbindDefer and waited 6 hours before attempting cross-candidate rescue.
	fs.candidates = []source.SessionCandidate{
		{
			Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n21", NodeName: "desk", SessionKey: "antigravity:stale-daemon"},
			CreatedAtMs: nowMs - 22*3600*1000, UpdatedAtMs: nowMs - 20*3600*1000, MessageCount: 2,
		},
		{
			Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n21", NodeName: "desk", SessionKey: "antigravity:today-active"},
			CreatedAtMs: nowMs - 10*60*1000, UpdatedAtMs: nowMs - 2000, MessageCount: 2,
		},
	}
	fs.messages["n21/antigravity:stale-daemon"] = []source.RawMessage{
		{ID: 1, Seq: 0, Role: "user", Time: nowMs - 20*3600*1000, Text: "昨天在旧仓库里查一下构建缓存问题。", Anchor: "h8c://desk/antigravity:stale-daemon#id1"},
		{ID: 2, Seq: 1, Role: "assistant", Time: nowMs - 20*3600*1000 + 1000, Text: "已排查完毕。", Anchor: "h8c://desk/antigravity:stale-daemon#id2"},
	}
	fs.messages["n21/antigravity:today-active"] = []source.RawMessage{
		{ID: 10, Seq: 0, Role: "user", Time: nowMs - 15000, Text: "记住：本月工程派单统一优先用持久化高阶执行模型，不要再退回旧模型。", Anchor: "h8c://desk/antigravity:today-active#id10"},
		{ID: 11, Seq: 1, Role: "assistant", Time: nowMs - 5000, Text: "好的，这就写入长期偏好规则。", Anchor: "h8c://desk/antigravity:today-active#id11"},
	}

	rulePayload, err := outbox.MarshalPayload(outbox.RulePayload{
		SlotKey:         "pref:worker-default-executor",
		Domain:          "work",
		Category:        "preference",
		ScopeFilter:     "*",
		Statement:       "本月工程派单统一优先用持久化高阶执行模型",
		AuthorityAnchor: "h8c://desk/antigravity:stale-daemon@t1797399995000",
		DecidedAt:       nowMs - 5000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := outbox.WriteInboxOp(paths.InboxDir(), outbox.Op{
		V:          1,
		OpID:       fixtureID("op_fast_rescue_rule"),
		Kind:       outbox.KindRule,
		Origin:     outbox.OriginMCP,
		NodeID:     "n21",
		SessionKey: "antigravity:stale-daemon",
		CreatedAt:  nowMs - 5000,
		HumanQuote: "本月工程派单统一优先用持久化高阶执行模型",
		Payload:    rulePayload,
	}, nowMs-4000); err != nil {
		t.Fatal(err)
	}

	// First Stage 0 pass (only 4s after ReceivedAt, not 6h!) must immediately rescue and apply the rule!
	before, err := compile.Run(ctx, paths, cfg, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
	if err != nil || before.Stage0Deferred != 1 || before.Stage0Applied != 0 {
		t.Fatalf("quote without a receipt claimed the op: %+v %v", before, err)
	}
	addRecordCall(t, paths, fs, "op_fast_rescue_rule", "antigravity:today-active")
	res, err := compile.Run(ctx, paths, cfg, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
	if err != nil {
		t.Fatalf("stage0 fast rescue: %v", err)
	}
	if res.Stage0Applied != 1 || res.Stage0Backbound != 1 || res.Stage0Deferred != 0 || res.Stage0Rejected != 0 {
		t.Fatalf("expected immediate Stage 0 rescue without 6h wait, got %+v", res)
	}

	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	var authAnchor string
	if err := w.DB().QueryRowContext(ctx, `SELECT authority_anchor FROM slot_rules WHERE slot_key = 'pref:worker-default-executor'`).Scan(&authAnchor); err != nil {
		t.Fatal(err)
	}
	if authAnchor != "h8c://desk/antigravity:today-active#id10" {
		t.Fatalf("expected rescued authority anchor h8c://desk/antigravity:today-active#id10, got %q", authAnchor)
	}
}

func TestStage0BoundaryAwareQuotesAndProvisionalStaleDecidedAtStaysDeferred(t *testing.T) {
	ctx := context.Background()
	paths, cfg := setupTestEnv(t)
	nowMs := int64(1797405000000)

	w0, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	if err := w0.Init(ctx, cfg, "", nowMs-48*3600*1000); err != nil {
		t.Fatal(err)
	}
	tx0, err := w0.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range []store.SessionBindingInput{
		{
			NodeID: "n23", NodeName: "desk", SessionKey: "antigravity:pending-primary",
			Host: "antigravity", Scope: "repo:acme/repo-a", Domain: "work", PersonaMode: "interactive",
			BoundAt: nowMs - 10*60*1000,
		},
		{
			NodeID: "n23", NodeName: "desk", SessionKey: "antigravity:stale-primary",
			Host: "antigravity", Scope: "repo:acme/repo-a", Domain: "work", PersonaMode: "interactive",
			BoundAt: nowMs - 20*3600*1000,
		},
		{
			NodeID: "n23", NodeName: "desk", SessionKey: "codex:unrelated-english",
			Host: "codex", Scope: "repo:acme/repo-a", Domain: "work", PersonaMode: "interactive",
			BoundAt: nowMs - 8*60*1000,
		},
		{
			NodeID: "n23", NodeName: "desk", SessionKey: "codex:dissent-english",
			Host: "codex", Scope: "repo:acme/repo-a", Domain: "work", PersonaMode: "interactive",
			BoundAt: nowMs - 7*60*1000,
		},
		{
			NodeID: "n23", NodeName: "desk", SessionKey: "codex:older-discussion",
			Host: "codex", Scope: "repo:acme/repo-a", Domain: "work", PersonaMode: "interactive",
			BoundAt: nowMs - 30*60*1000,
		},
		{
			NodeID: "n23", NodeName: "desk", SessionKey: "codex:english-primary",
			Host: "codex", Scope: "repo:acme/repo-a", Domain: "work", PersonaMode: "interactive",
			BoundAt: nowMs - 6*60*1000,
		},
		{
			NodeID: "n23", NodeName: "desk", SessionKey: "codex:english-rescue-target",
			Host: "codex", Scope: "repo:acme/repo-a", Domain: "work", PersonaMode: "interactive",
			BoundAt: nowMs - 5*60*1000,
		},
	} {
		if err := store.UpsertSessionBinding(ctx, tx0, cfg, b); err != nil {
			t.Fatal(err)
		}
	}
	// Seed an existing slot_rule at nowMs - 60s so an older candidate at nowMs - 180s triggers stale_decided_at.
	seedPayload, err := outbox.MarshalPayload(outbox.RulePayload{
		SlotKey:         "pref:cache-validation-mode",
		Domain:          "work",
		Category:        "preference",
		ScopeFilter:     "*",
		Statement:       "旧版构建缓存校验策略",
		AuthorityAnchor: "cli://desk@t1797404940000",
		DecidedAt:       nowMs - 60*1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ApplySingleOp(ctx, tx0, cfg, outbox.Op{
		V: 1, OpID: "op_seed_slot", Kind: outbox.KindRule, Origin: outbox.OriginCLI,
		NodeID: "n23", CreatedAt: nowMs - 60*1000, Payload: seedPayload,
	}, nowMs-60*1000); err != nil {
		t.Fatal(err)
	}
	if err := tx0.Commit(); err != nil {
		t.Fatal(err)
	}
	_ = w0.Close()

	fs := newFakeSource()
	fs.candidates = []source.SessionCandidate{
		{
			Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n23", NodeName: "desk", SessionKey: "antigravity:stale-primary"},
			CreatedAtMs: nowMs - 22*3600*1000, UpdatedAtMs: nowMs - 20*3600*1000, MessageCount: 1,
		},
		{
			Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n23", NodeName: "desk", SessionKey: "codex:unrelated-english"},
			CreatedAtMs: nowMs - 8*60*1000, UpdatedAtMs: nowMs - 10*1000, MessageCount: 2,
		},
		{
			Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n23", NodeName: "desk", SessionKey: "codex:dissent-english"},
			CreatedAtMs: nowMs - 7*60*1000, UpdatedAtMs: nowMs - 9*1000, MessageCount: 2,
		},
		{
			Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n23", NodeName: "desk", SessionKey: "codex:older-discussion"},
			CreatedAtMs: nowMs - 30*60*1000, UpdatedAtMs: nowMs - 180*1000, MessageCount: 1,
		},
		{
			Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n23", NodeName: "desk", SessionKey: "codex:english-primary"},
			CreatedAtMs: nowMs - 6*60*1000, UpdatedAtMs: nowMs - 2*1000, MessageCount: 2,
		},
		{
			Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n23", NodeName: "desk", SessionKey: "codex:english-rescue-target"},
			CreatedAtMs: nowMs - 5*60*1000, UpdatedAtMs: nowMs - 2*1000, MessageCount: 1,
		},
	}
	fs.messages["n23/antigravity:stale-primary"] = []source.RawMessage{
		{ID: 1, Seq: 0, Role: "user", Time: nowMs - 20*3600*1000, Text: "昨日旧守护进程会话内容。", Anchor: "h8c://desk/antigravity:stale-primary#id1"},
	}
	// Preceding assistant EVEN mentions pref:short-ok-guard, yet user says "Please look into..." ("ok" inside "look")!
	fs.messages["n23/codex:unrelated-english"] = []source.RawMessage{
		{ID: 1, Seq: 0, Role: "assistant", Time: nowMs - 20*1000, Text: "Do you want me to set pref:short-ok-guard right now?", Anchor: "h8c://desk/codex:unrelated-english#id1"},
		{ID: 2, Seq: 1, Role: "user", Time: nowMs - 10*1000, Text: "Please look into the build warnings first.", Anchor: "h8c://desk/codex:unrelated-english#id2"},
	}
	// User says "I disapprove of that change." ("approve" inside "disapprove")!
	fs.messages["n23/codex:dissent-english"] = []source.RawMessage{
		{ID: 3, Seq: 0, Role: "assistant", Time: nowMs - 19*1000, Text: "Should we enable pref:approve-word-boundary?", Anchor: "h8c://desk/codex:dissent-english#id3"},
		{ID: 4, Seq: 1, Role: "user", Time: nowMs - 9*1000, Text: "I disapprove of that change.", Anchor: "h8c://desk/codex:dissent-english#id4"},
	}
	// Older candidate has the exact long quote at nowMs - 180s (older than current slot decided_at nowMs - 60s).
	fs.messages["n23/codex:older-discussion"] = []source.RawMessage{
		{ID: 5, Seq: 0, Role: "user", Time: nowMs - 180*1000, Text: "统一启用新版双阶段构建缓存校验策略", Anchor: "h8c://desk/codex:older-discussion#id5"},
	}
	// Primary session with a valid multi-word English phrase quote inside a longer sentence.
	fs.messages["n23/codex:english-primary"] = []source.RawMessage{
		{ID: 6, Seq: 0, Role: "user", Time: nowMs - 8*1000, Text: "Please enable the build cache now.", Anchor: "h8c://desk/codex:english-primary#id6"},
		{ID: 7, Seq: 1, Role: "assistant", Time: nowMs - 2*1000, Text: "Recorded.", Anchor: "h8c://desk/codex:english-primary#id7"},
	}
	// Cross-candidate session with another valid multi-word English phrase quote inside a longer sentence.
	fs.messages["n23/codex:english-rescue-target"] = []source.RawMessage{
		{ID: 8, Seq: 0, Role: "user", Time: nowMs - 7*1000, Text: "Always prefer persistent worker builds in CI.", Anchor: "h8c://desk/codex:english-rescue-target#id8"},
	}

	// Op 1: Stale primary + HumanQuote="OK" + assistant mentioning pref:short-ok-guard -> MUST NOT match "look"!
	shortRulePayload, err := outbox.MarshalPayload(outbox.RulePayload{
		SlotKey:         "pref:short-ok-guard",
		Domain:          "work",
		Category:        "preference",
		ScopeFilter:     "*",
		Statement:       "测试短口头确认不会误命中英文单词子串",
		AuthorityAnchor: "h8c://desk/antigravity:stale-primary@t1797404995000",
		DecidedAt:       nowMs - 5*1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := outbox.WriteInboxOp(paths.InboxDir(), outbox.Op{
		V: 1, OpID: fixtureID("op_short_ok_defer"), Kind: outbox.KindRule, Origin: outbox.OriginMCP,
		NodeID: "n23", SessionKey: "antigravity:stale-primary", CreatedAt: nowMs - 5*1000,
		HumanQuote: "OK", Payload: shortRulePayload,
	}, nowMs-4*1000); err != nil {
		t.Fatal(err)
	}

	// Op 2: Stale primary + HumanQuote="approve" -> MUST NOT match "disapprove"!
	approvePayload, err := outbox.MarshalPayload(outbox.RulePayload{
		SlotKey:         "pref:approve-word-boundary",
		Domain:          "work",
		Category:        "preference",
		ScopeFilter:     "*",
		Statement:       "测试英文词边界阻止反义词子串误授权",
		AuthorityAnchor: "h8c://desk/antigravity:stale-primary@t1797404995000",
		DecidedAt:       nowMs - 5*1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := outbox.WriteInboxOp(paths.InboxDir(), outbox.Op{
		V: 1, OpID: fixtureID("op_disapprove_word_boundary_defer"), Kind: outbox.KindRule, Origin: outbox.OriginMCP,
		NodeID: "n23", SessionKey: "antigravity:stale-primary", CreatedAt: nowMs - 5*1000,
		HumanQuote: "approve", Payload: approvePayload,
	}, nowMs-4*1000); err != nil {
		t.Fatal(err)
	}

	// Op 3: Unavailable primary + 3m inbox wait + substantive quote matching codex:older-discussion (Time < existing DecidedAt).
	// Provisional rescue hits stale_decided_at and MUST roll back to deferred instead of permanently rejecting!
	staleRescuePayload, err := outbox.MarshalPayload(outbox.RulePayload{
		SlotKey:         "pref:cache-validation-mode",
		Domain:          "work",
		Category:        "preference",
		ScopeFilter:     "*",
		Statement:       "统一启用新版双阶段构建缓存校验策略",
		AuthorityAnchor: "h8c://desk/antigravity:pending-primary@t1797404990000",
		DecidedAt:       nowMs - 10*1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := outbox.WriteInboxOp(paths.InboxDir(), outbox.Op{
		V: 1, OpID: fixtureID("op_provisional_stale_guard"), Kind: outbox.KindRule, Origin: outbox.OriginMCP,
		NodeID: "n23", SessionKey: "antigravity:pending-primary", CreatedAt: nowMs - 10*1000,
		HumanQuote: "统一启用新版双阶段构建缓存校验策略", Payload: staleRescuePayload,
	}, nowMs-150*1000); err != nil {
		t.Fatal(err)
	}

	// Op 4: Primary session with valid multi-word English phrase quote ("enable the build cache" in "Please enable the build cache now.") -> MUST apply!
	engPrimaryPayload, err := outbox.MarshalPayload(outbox.RulePayload{
		SlotKey:         "pref:english-multiword-primary",
		Domain:          "work",
		Category:        "preference",
		ScopeFilter:     "*",
		Statement:       "启用构建缓存加速编译",
		AuthorityAnchor: "h8c://desk/codex:english-primary@t1797404996000",
		DecidedAt:       nowMs - 4*1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := outbox.WriteInboxOp(paths.InboxDir(), outbox.Op{
		V: 1, OpID: fixtureID("op_english_multiword_primary"), Kind: outbox.KindRule, Origin: outbox.OriginMCP,
		NodeID: "n23", SessionKey: "codex:english-primary", CreatedAt: nowMs - 4*1000,
		HumanQuote: "enable the build cache", Payload: engPrimaryPayload,
	}, nowMs-3*1000); err != nil {
		t.Fatal(err)
	}

	// Op 5: Stale primary + valid multi-word English phrase quote ("prefer persistent worker builds") -> MUST rescue from codex:english-rescue-target!
	engRescuePayload, err := outbox.MarshalPayload(outbox.RulePayload{
		SlotKey:         "pref:english-multiword-rescue",
		Domain:          "work",
		Category:        "preference",
		ScopeFilter:     "*",
		Statement:       "持续集成优先使用持久化工作节点构建",
		AuthorityAnchor: "h8c://desk/antigravity:stale-primary@t1797404996500",
		DecidedAt:       nowMs - 3500,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := outbox.WriteInboxOp(paths.InboxDir(), outbox.Op{
		V: 1, OpID: fixtureID("op_english_multiword_rescue"), Kind: outbox.KindRule, Origin: outbox.OriginMCP,
		NodeID: "n23", SessionKey: "antigravity:stale-primary", CreatedAt: nowMs - 3500,
		HumanQuote: "prefer persistent worker builds", Payload: engRescuePayload,
	}, nowMs-3*1000); err != nil {
		t.Fatal(err)
	}

	addRecordCall(t, paths, fs, "op_english_multiword_primary", "codex:english-primary")
	addRecordCall(t, paths, fs, "op_english_multiword_rescue", "codex:english-rescue-target")
	addRecordCall(t, paths, fs, "op_short_ok_defer", "codex:unrelated-english")
	addRecordCall(t, paths, fs, "op_disapprove_word_boundary_defer", "codex:dissent-english")
	res1, err := compile.Run(ctx, paths, cfg, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
	if err != nil {
		t.Fatalf("stage0 pass 1: %v", err)
	}
	if res1.Stage0Applied != 2 || res1.Stage0Backbound != 2 || res1.Stage0Rejected != 2 || res1.Stage0Deferred != 1 {
		t.Fatalf("expected 2 multi-word English ops applied and 2 bad quotes rejected, 1 receipt missing, got %+v", res1)
	}

	// Now antigravity:pending-primary transcript arrives at nowMs - 10s (> existing decided_at nowMs - 60s):
	// Op 3 must now apply cleanly from its real primary transcript!
	fs.candidates = append(fs.candidates, source.SessionCandidate{
		Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n23", NodeName: "desk", SessionKey: "antigravity:pending-primary"},
		CreatedAtMs: nowMs - 10*60*1000, UpdatedAtMs: nowMs - 8*1000, MessageCount: 1,
	})
	fs.messages["n23/antigravity:pending-primary"] = []source.RawMessage{
		{ID: 99, Seq: 0, Role: "user", Time: nowMs - 10*1000, Text: "现在正式敲定：统一启用新版双阶段构建缓存校验策略。", Anchor: "h8c://desk/antigravity:pending-primary#id99"},
	}

	addRecordCall(t, paths, fs, "op_provisional_stale_guard", "antigravity:pending-primary")
	res2, err := compile.Run(ctx, paths, cfg, compile.Options{Stage0Only: true, NowMs: nowMs + 5000, Reader: fs})
	if err != nil {
		t.Fatalf("stage0 pass 2 after primary arrives: %v", err)
	}
	if res2.Stage0Applied != 1 {
		t.Fatalf("expected op_provisional_stale_guard to apply once primary transcript arrived, got %+v", res2)
	}

	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	for _, want := range []struct {
		slot   string
		anchor string
	}{
		{"pref:cache-validation-mode", "h8c://desk/antigravity:pending-primary#id99"},
		{"pref:english-multiword-primary", "h8c://desk/codex:english-primary#id6"},
		{"pref:english-multiword-rescue", "h8c://desk/codex:english-rescue-target#id8"},
	} {
		var anchor string
		if err := w.DB().QueryRowContext(ctx, `SELECT authority_anchor FROM slot_rules WHERE slot_key = ?`, want.slot).Scan(&anchor); err != nil {
			t.Fatalf("query %s: %v", want.slot, err)
		}
		if anchor != want.anchor {
			t.Fatalf("%s: expected anchor %q, got %q", want.slot, want.anchor, anchor)
		}
	}
}

func TestStage0CrossCandidateReconcilesPoisonedNoteScopeAndDomain(t *testing.T) {
	ctx := context.Background()
	paths, cfg := setupTestEnv(t)
	nowMs := int64(1797410000000)

	w0, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	if err := w0.Init(ctx, cfg, "", nowMs-48*3600*1000); err != nil {
		t.Fatal(err)
	}
	tx0, err := w0.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range []store.SessionBindingInput{
		{
			NodeID: "n22", NodeName: "desk", SessionKey: "antigravity:wrong-repo-a",
			Host: "antigravity", Scope: "repo:acme/repo-a", Domain: "work", PersonaMode: "interactive",
			BoundAt: nowMs - 18*3600*1000,
		},
		{
			NodeID: "n22", NodeName: "desk", SessionKey: "antigravity:real-general",
			Host: "antigravity", Scope: "workspace:general", Domain: "work", PersonaMode: "interactive",
			BoundAt: nowMs - 20*60*1000,
		},
		{
			NodeID: "n22", NodeName: "desk", SessionKey: "antigravity:real-team",
			Host: "antigravity", Scope: "workspace:team", Domain: "work", PersonaMode: "interactive",
			BoundAt: nowMs - 18*60*1000,
		},
		{
			NodeID: "n22", NodeName: "desk", SessionKey: "codex:real-repo-b",
			Host: "codex", Scope: "repo:acme/repo-b", Domain: "work", PersonaMode: "interactive",
			BoundAt: nowMs - 15*60*1000,
		},
	} {
		if err := store.UpsertSessionBinding(ctx, tx0, cfg, b); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx0.Commit(); err != nil {
		t.Fatal(err)
	}
	_ = w0.Close()

	fs := newFakeSource()
	fs.candidates = []source.SessionCandidate{
		{
			Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n22", NodeName: "desk", SessionKey: "antigravity:wrong-repo-a"},
			CreatedAtMs: nowMs - 19*3600*1000, UpdatedAtMs: nowMs - 18*3600*1000, MessageCount: 1,
		},
		{
			Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n22", NodeName: "desk", SessionKey: "antigravity:real-general"},
			CreatedAtMs: nowMs - 20*60*1000, UpdatedAtMs: nowMs - 3000, MessageCount: 1,
		},
		{
			Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n22", NodeName: "desk", SessionKey: "antigravity:real-team"},
			CreatedAtMs: nowMs - 18*60*1000, UpdatedAtMs: nowMs - 2500, MessageCount: 1,
		},
		{
			Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n22", NodeName: "desk", SessionKey: "codex:real-repo-b"},
			CreatedAtMs: nowMs - 15*60*1000, UpdatedAtMs: nowMs - 2000, MessageCount: 1,
		},
	}
	fs.messages["n22/antigravity:wrong-repo-a"] = []source.RawMessage{
		{ID: 1, Seq: 0, Role: "user", Time: nowMs - 18*3600*1000, Text: "旧仓库昨日会话内容。", Anchor: "h8c://desk/antigravity:wrong-repo-a#id1"},
	}
	fs.messages["n22/antigravity:real-general"] = []source.RawMessage{
		{ID: 21, Seq: 0, Role: "user", Time: nowMs - 12000, Text: "把通用发版结论记一条便签，显式通用场域但未指明域的工程便签也记上，另外那条指定三号仓的便签也一并记下。顺便把那条显式归入个人生活域的便签和升级前旧队列生活便签都记一下。", Anchor: "h8c://desk/antigravity:real-general#id21"},
	}
	fs.messages["n22/antigravity:real-team"] = []source.RawMessage{
		{ID: 25, Seq: 0, Role: "user", Time: nowMs - 11000, Text: "团队工作区占位会话下把这条工程协同定论记录归档。", Anchor: "h8c://desk/antigravity:real-team#id25"},
	}
	fs.messages["n22/codex:real-repo-b"] = []source.RawMessage{
		{ID: 31, Seq: 0, Role: "user", Time: nowMs - 10000, Text: "二号仓已经切换只读快照句柄并验收通过，顺便把那条显式归入个人生活域的便签和升级前旧队列生活便签都记一下。", Anchor: "h8c://desk/codex:real-repo-b#id31"},
	}

	writeNote := func(opID, sessionKey, title, scope, domain string, scopeInferred, domainInferred bool, quote string, createdAt int64) {
		anchor := "h8c://desk/" + sessionKey + "@t1797409995000"
		p, err := outbox.MarshalPayload(outbox.NotePayload{
			OccurredAt:      createdAt,
			DayLocal:        "2026-12-16",
			Scope:           scope,
			Domain:          domain,
			ScopeInferred:   scopeInferred,
			DomainInferred:  domainInferred,
			Kind:            "milestone",
			StatusTag:       "decided",
			ActorKind:       "main_agent",
			NodeID:          "n22",
			Title:           title,
			Decision:        title + "已完成确认",
			HumanQuote:      quote,
			Anchors:         []string{anchor},
			AuthorityAnchor: anchor,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := outbox.WriteInboxOp(paths.InboxDir(), outbox.Op{
			V:          1,
			OpID:       fixtureID(opID),
			Kind:       outbox.KindNote,
			Origin:     outbox.OriginMCP,
			NodeID:     "n22",
			SessionKey: sessionKey,
			CreatedAt:  createdAt,
			HumanQuote: quote,
			Payload:    p,
		}, createdAt+500); err != nil {
			t.Fatal(err)
		}
	}

	// Case 1: Poisoned repo:acme/repo-a (both inferred) -> rescued to real-general (bound to work) -> workspace:general + work!
	writeNote("op_rebind_to_general", "antigravity:wrong-repo-a", "通用发版定论", "repo:acme/repo-a", "work", true, true, "把通用发版结论记一条便签", nowMs-8000)
	// Case 2: Explicit scope="workspace:general" (!scopeInferred) + inferred domain="life" (domainInferred) -> rescued to real-general (work) -> workspace:general + work!
	writeNote("op_explicit_general_inferred_domain", "mcp:default", "显式通用场域工程定论", "workspace:general", "life", false, true, "显式通用场域但未指明域的工程便签也记上", nowMs-7000)
	// Case 3: Non-general placeholder scope="workspace:team" + inferred domain="life" -> rescued to real-team (work) -> workspace:team + work!
	writeNote("op_team_placeholder_inferred_domain", "mcp:default", "团队场域工程定论", "workspace:team", "life", true, true, "团队工作区占位会话下把这条工程协同定论记录归档", nowMs-6500)
	// Case 4: Poisoned repo:acme/repo-a -> rescued to codex:real-repo-b -> repo:acme/repo-b + work!
	writeNote("op_rebind_to_repob", "antigravity:wrong-repo-a", "二号仓快照定论", "repo:acme/repo-a", "work", true, true, "二号仓已经切换只读快照句柄并验收通过", nowMs-6000)
	// Case 5: Explicit third scope repo:acme/explicit-third (!scopeInferred, domainInferred) -> keeps repo:acme/explicit-third + work!
	writeNote("op_keep_explicit_third", "antigravity:wrong-repo-a", "三号仓显式指定定论", "repo:acme/explicit-third", "work", false, true, "另外那条指定三号仓的便签也一并记下", nowMs-5000)
	// Case 6: Inferred scope="workspace:general" (scopeInferred=true) + EXPLICIT domain="life" (!domainInferred) from inside a permitted general workspace -> MUST retain workspace:general + life!
	writeNote("op_keep_explicit_life_domain", "mcp:default", "仅显式指定生活域便签", "workspace:general", "life", true, false, "顺便把那条显式归入个人生活域的便签", nowMs-4000)
	// Case 7: Pre-upgrade legacy queued note omitting both provenance flags (false, false) -> MUST retain workspace:general + life!
	writeNote("op_keep_legacy_general_life", "mcp:default", "旧版本队列生活便签", "workspace:general", "life", false, false, "升级前旧队列生活便签都记一下", nowMs-3000)

	addRecordCall(t, paths, fs, "op_rebind_to_general", "antigravity:real-general")
	addRecordCall(t, paths, fs, "op_explicit_general_inferred_domain", "antigravity:real-general")
	addRecordCall(t, paths, fs, "op_keep_explicit_third", "antigravity:real-general")
	addRecordCall(t, paths, fs, "op_keep_explicit_life_domain", "antigravity:real-general")
	addRecordCall(t, paths, fs, "op_keep_legacy_general_life", "antigravity:real-general")
	addRecordCall(t, paths, fs, "op_team_placeholder_inferred_domain", "antigravity:real-team")
	addRecordCall(t, paths, fs, "op_rebind_to_repob", "codex:real-repo-b")
	res, err := compile.Run(ctx, paths, cfg, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
	if err != nil {
		t.Fatalf("stage0 scope reconciliation run: %v", err)
	}
	if res.Stage0Applied != 7 || res.Stage0Backbound != 7 || res.Stage0Rejected != 0 {
		t.Fatalf("expected all 7 notes rescued and applied, got %+v", res)
	}

	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	for _, want := range []struct {
		title  string
		scope  string
		domain string
		anchor string
	}{
		{"通用发版定论", "workspace:general", "work", "h8c://desk/antigravity:real-general#id21"},
		{"显式通用场域工程定论", "workspace:general", "work", "h8c://desk/antigravity:real-general#id21"},
		{"团队场域工程定论", "workspace:team", "work", "h8c://desk/antigravity:real-team#id25"},
		{"二号仓快照定论", "repo:acme/repo-b", "work", "h8c://desk/codex:real-repo-b#id31"},
		{"三号仓显式指定定论", "repo:acme/explicit-third", "work", "h8c://desk/antigravity:real-general#id21"},
		{"仅显式指定生活域便签", "workspace:general", "life", "h8c://desk/antigravity:real-general#id21"},
		{"旧版本队列生活便签", "workspace:general", "life", "h8c://desk/antigravity:real-general#id21"},
	} {
		var gotScope, gotDomain, gotAuth string
		if err := w.DB().QueryRowContext(ctx, `SELECT scope, domain, authority_anchor FROM event_notes WHERE title = ?`, want.title).Scan(&gotScope, &gotDomain, &gotAuth); err != nil {
			t.Fatalf("query %s: %v", want.title, err)
		}
		if gotScope != want.scope || gotDomain != want.domain || gotAuth != want.anchor {
			t.Fatalf("%s: expected (scope=%q, domain=%q, anchor=%q), got (scope=%q, domain=%q, anchor=%q)", want.title, want.scope, want.domain, want.anchor, gotScope, gotDomain, gotAuth)
		}
	}
}
