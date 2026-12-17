package compile_test

import (
	"context"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/compile"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/source"
	"github.com/Hebi8/hebi8-spine/internal/store"
)

func TestStage0FastRescueQuotedWriteFromStalePrimarySession(t *testing.T) {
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
		OpID:       "op_fast_rescue_rule",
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

func TestStage0CrossCandidateReconcilesPoisonedNoteScope(t *testing.T) {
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
			Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n22", NodeName: "desk", SessionKey: "codex:real-repo-b"},
			CreatedAtMs: nowMs - 15*60*1000, UpdatedAtMs: nowMs - 2000, MessageCount: 1,
		},
	}
	fs.messages["n22/antigravity:wrong-repo-a"] = []source.RawMessage{
		{ID: 1, Seq: 0, Role: "user", Time: nowMs - 18*3600*1000, Text: "旧仓库昨日会话内容。", Anchor: "h8c://desk/antigravity:wrong-repo-a#id1"},
	}
	fs.messages["n22/antigravity:real-general"] = []source.RawMessage{
		{ID: 21, Seq: 0, Role: "user", Time: nowMs - 12000, Text: "把通用发版结论记一条便签，另外那条指定三号仓的便签也一并记下。", Anchor: "h8c://desk/antigravity:real-general#id21"},
	}
	fs.messages["n22/codex:real-repo-b"] = []source.RawMessage{
		{ID: 31, Seq: 0, Role: "user", Time: nowMs - 10000, Text: "二号仓已经切换只读快照句柄并验收通过，记入本仓定论。", Anchor: "h8c://desk/codex:real-repo-b#id31"},
	}

	writeNote := func(opID, title, scope, quote string, createdAt int64) {
		p, err := outbox.MarshalPayload(outbox.NotePayload{
			OccurredAt:      createdAt,
			DayLocal:        "2026-12-16",
			Scope:           scope,
			Domain:          "work",
			Kind:            "milestone",
			StatusTag:       "decided",
			ActorKind:       "main_agent",
			NodeID:          "n22",
			Title:           title,
			Decision:        title + "已完成确认",
			HumanQuote:      quote,
			Anchors:         []string{"h8c://desk/antigravity:wrong-repo-a@t1797409995000"},
			AuthorityAnchor: "h8c://desk/antigravity:wrong-repo-a@t1797409995000",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := outbox.WriteInboxOp(paths.InboxDir(), outbox.Op{
			V:          1,
			OpID:       opID,
			Kind:       outbox.KindNote,
			Origin:     outbox.OriginMCP,
			NodeID:     "n22",
			SessionKey: "antigravity:wrong-repo-a",
			CreatedAt:  createdAt,
			HumanQuote: quote,
			Payload:    p,
		}, createdAt+500); err != nil {
			t.Fatal(err)
		}
	}

	// Case 1: Poisoned repo:acme/repo-a -> rescued to antigravity:real-general -> Scope corrected to workspace:general.
	writeNote("op_rebind_to_general", "通用发版定论", "repo:acme/repo-a", "把通用发版结论记一条便签", nowMs-6000)
	// Case 2: Poisoned repo:acme/repo-a -> rescued to codex:real-repo-b -> Scope corrected to repo:acme/repo-b.
	writeNote("op_rebind_to_repob", "二号仓快照定论", "repo:acme/repo-a", "二号仓已经切换只读快照句柄并验收通过", nowMs-5000)
	// Case 3: Explicit third scope repo:acme/explicit-third (!= origBoundScope) -> preserved untouched!
	writeNote("op_keep_explicit_third", "三号仓显式指定定论", "repo:acme/explicit-third", "另外那条指定三号仓的便签也一并记下", nowMs-4000)

	res, err := compile.Run(ctx, paths, cfg, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
	if err != nil {
		t.Fatalf("stage0 scope reconciliation run: %v", err)
	}
	if res.Stage0Applied != 3 || res.Stage0Backbound != 3 || res.Stage0Rejected != 0 {
		t.Fatalf("expected all 3 notes rescued and applied, got %+v", res)
	}

	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	for _, want := range []struct {
		title  string
		scope  string
		anchor string
	}{
		{"通用发版定论", "workspace:general", "h8c://desk/antigravity:real-general#id21"},
		{"二号仓快照定论", "repo:acme/repo-b", "h8c://desk/codex:real-repo-b#id31"},
		{"三号仓显式指定定论", "repo:acme/explicit-third", "h8c://desk/antigravity:real-general#id21"},
	} {
		var gotScope, gotAuth string
		if err := w.DB().QueryRowContext(ctx, `SELECT scope, authority_anchor FROM event_notes WHERE title = ?`, want.title).Scan(&gotScope, &gotAuth); err != nil {
			t.Fatalf("query %s: %v", want.title, err)
		}
		if gotScope != want.scope || gotAuth != want.anchor {
			t.Fatalf("%s: expected (scope=%q, anchor=%q), got (scope=%q, anchor=%q)", want.title, want.scope, want.anchor, gotScope, gotAuth)
		}
	}
}
