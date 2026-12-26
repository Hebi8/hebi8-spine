package spine_test

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/spinetest"
	"github.com/Hebi8/hebi8-spine/internal/store"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

func TestRecallBidirectionalLexiconAndDayLocal(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	_, reader, nowMs := seedRecallFixture(t)

	// Bidirectional lexicon: querying "spine" hits "h8s" note and folded "hebi8-spine" trunk, while isolating life/superseded/redacted.
	resLex, err := reader.Recall(ctx, spine.RecallRequest{
		Query: "spine", WorkspaceScope: "repo:acme/app", NowMs: nowMs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resLex.Notes) != 1 || resLex.Notes[0].ID != "n_20261203_lex1" {
		t.Fatalf("bidirectional lexicon query('spine') notes = %+v, want n_20261203_lex1", resLex.Notes)
	}
	if len(resLex.Trunk) != 1 || resLex.Trunk[0].ID != "t_20261201_folded" {
		t.Fatalf("bidirectional lexicon query('spine') trunk = %+v, want only t_20261201_folded", resLex.Trunk)
	}
	if len(resLex.Receipts) != 0 {
		t.Fatalf("query without op_id must never enumerate processed_ops, got %+v", resLex.Receipts)
	}

	// day_local search hits event_notes and trunk_nodes on exact date even when date is absent from text.
	resDay, err := reader.Recall(ctx, spine.RecallRequest{
		Query: "2026-12-03", WorkspaceScope: "repo:acme/app", NowMs: nowMs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resDay.Notes) != 1 || resDay.Notes[0].ID != "n_20261203_lex1" {
		t.Fatalf("day_local recall('2026-12-03') expected n_20261203_lex1, got %+v", resDay.Notes)
	}
	resCovers, err := reader.Recall(ctx, spine.RecallRequest{
		Query: "2026-12-07", WorkspaceScope: "repo:acme/app", NowMs: nowMs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resCovers.Trunk) != 1 || resCovers.Trunk[0].ID != "t_20261210_active" {
		t.Fatalf("trunk covers_to recall('2026-12-07') expected t_20261210_active, got %+v", resCovers.Trunk)
	}
}

func TestRecallQueryRelaxationThresholds(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	_, reader, nowMs := seedRecallFixture(t)

	// 3-term query with zero strict AND hits relaxes to >= 2, sorted by hit count DESC then OccurredAt DESC.
	resRelax3, err := reader.Recall(ctx, spine.RecallRequest{
		Query: "alpha beta nonexistent", WorkspaceScope: "repo:acme/app", NowMs: nowMs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resRelax3.RelaxedMinGroups != 2 {
		t.Fatalf("expected RelaxedMinGroups=2, got %d", resRelax3.RelaxedMinGroups)
	}
	if len(resRelax3.Notes) != 2 || resRelax3.Notes[0].ID != "n_20261205_rel2" || resRelax3.Notes[1].ID != "n_20261204_rel1" {
		t.Fatalf("expected [rel2, rel1] in relaxed 3-term recall, got %+v", resRelax3.Notes)
	}
	if len(resRelax3.Trunk) != 1 || resRelax3.Trunk[0].ID != "t_20261210_active" {
		t.Fatalf("expected t_20261210_active in relaxed 3-term trunk recall, got %+v", resRelax3.Trunk)
	}

	// 4-term query relaxes to >= max(2, 4-1) = 3 (only rel2 hits 3 groups).
	resRelax4, err := reader.Recall(ctx, spine.RecallRequest{
		Query: "alpha beta gamma delta", WorkspaceScope: "repo:acme/app", NowMs: nowMs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resRelax4.RelaxedMinGroups != 3 || len(resRelax4.Notes) != 1 || resRelax4.Notes[0].ID != "n_20261205_rel2" {
		t.Fatalf("expected RelaxedMinGroups=3 with only rel2, got min=%d notes=%+v", resRelax4.RelaxedMinGroups, resRelax4.Notes)
	}

	// 2-term query stays strict AND (never relaxes).
	resStrict2, err := reader.Recall(ctx, spine.RecallRequest{
		Query: "alpha nonexistent", WorkspaceScope: "repo:acme/app", NowMs: nowMs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resStrict2.RelaxedMinGroups != 0 || len(resStrict2.Notes) != 0 || len(resStrict2.Trunk) != 0 {
		t.Fatalf("2-term query must stay strict AND, got min=%d notes=%d trunk=%d", resStrict2.RelaxedMinGroups, len(resStrict2.Notes), len(resStrict2.Trunk))
	}
}

func TestRecallReceiptVisibilityAndCrossDomainAccess(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env, reader, nowMs := seedRecallFixture(t)

	// 1. Exact op_id receipt lookup under restricted work-only caller:
	// - hides queued and unpruned terminal ops from hidden life domain
	// - strips raw terminal reason when domain cannot be proven (pruned processed_ops row)
	// - preserves full reason when proven within visibleDomains
	resRcptRestricted, err := reader.Recall(ctx, spine.RecallRequest{
		Query:          strings.Join([]string{recallOpApplied, recallOpRejected, recallOpQueued, recallOpQueuedLife, recallOpUnprunedWork, recallOpUnprunedLife, recallOpMissing}, " "),
		WorkspaceScope: "repo:acme/app",
		NowMs:          nowMs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resRcptRestricted.Receipts) != 4 {
		t.Fatalf("restricted recall expected 4 receipts (hiding life queued/unpruned and missing), got %+v", resRcptRestricted.Receipts)
	}
	if resRcptRestricted.Receipts[0].OpID != recallOpApplied || resRcptRestricted.Receipts[0].Status != "applied" {
		t.Fatalf("unexpected applied receipt: %+v", resRcptRestricted.Receipts[0])
	}
	if resRcptRestricted.Receipts[1].OpID != recallOpRejected || resRcptRestricted.Receipts[1].Status != "rejected" || resRcptRestricted.Receipts[1].Reason != "" {
		t.Fatalf("restricted recall must redact unproven terminal reason, got %+v", resRcptRestricted.Receipts[1])
	}
	if resRcptRestricted.Receipts[2].OpID != recallOpQueued || resRcptRestricted.Receipts[2].Status != "queued" || resRcptRestricted.Receipts[2].Kind != outbox.KindNote {
		t.Fatalf("unexpected queued work receipt: %+v", resRcptRestricted.Receipts[2])
	}
	if resRcptRestricted.Receipts[3].OpID != recallOpUnprunedWork || resRcptRestricted.Receipts[3].Status != "rejected" || resRcptRestricted.Receipts[3].Reason != "work quota exceeded" {
		t.Fatalf("proven work-domain unpruned terminal receipt should retain reason, got %+v", resRcptRestricted.Receipts[3])
	}

	// 2. Unrestricted caller (workspace:general seeing all domains) receives full reason and life queued receipt.
	resRcptAll, err := reader.Recall(ctx, spine.RecallRequest{
		Query:          strings.Join([]string{recallOpRejected, recallOpQueuedLife}, " "),
		WorkspaceScope: "workspace:general",
		NowMs:          nowMs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resRcptAll.Receipts) != 2 ||
		resRcptAll.Receipts[0].OpID != recallOpRejected || resRcptAll.Receipts[0].Reason != "slot:pref:life-secret redline budget exceeded" ||
		resRcptAll.Receipts[1].OpID != recallOpQueuedLife || resRcptAll.Receipts[1].Status != "queued" {
		t.Fatalf("unrestricted recall expected full rejected reason and queued life receipt, got %+v", resRcptAll.Receipts)
	}

	// 3. Cross-domain explicit write from workspace:general (Caller.Domain="life", VisibleDomains=["work","life"]).
	const (
		opGeneralToWork        = "op_333333333333333333333333"
		opGeneralToLife        = "op_444444444444444444444444"
		opGeneralRetractWork   = "op_555555555555555555555555"
		opGeneralRetractUnprov = "op_666666666666666666666666"
	)
	generalCaller := &outbox.Caller{
		HookBound:      true,
		Scope:          "workspace:general",
		Domain:         "life",
		VisibleDomains: []string{"work", "life"},
	}
	queuedWorkPayload, _ := outbox.MarshalPayload(outbox.NotePayload{
		OccurredAt: nowMs, DayLocal: "2026-12-26", Scope: "repo:acme/app", Domain: "work",
		Kind: "decision", StatusTag: "decided", ActorKind: "human", Title: "排队中的记录", Decision: "等待编译",
		Anchors: []string{"cli://desk@t1798286400000"}, AuthorityAnchor: "cli://desk@t1798286400000",
	})
	queuedLifePayload, _ := outbox.MarshalPayload(outbox.NotePayload{
		OccurredAt: nowMs, DayLocal: "2026-12-26", Scope: "workspace:general", Domain: "life",
		Kind: "decision", StatusTag: "decided", ActorKind: "human", Title: "生活域排队记录", Decision: "私密内容",
		Anchors: []string{"cli://desk@t1798286400001"}, AuthorityAnchor: "cli://desk@t1798286400001",
	})
	retractWorkPayload, _ := outbox.MarshalPayload(outbox.RetractPayload{
		TargetID: "n_20261203_lex1", Reason: "retract work note", AuthorityAnchor: "cli://desk@t1798286400004", DecidedAt: nowMs,
	})
	retractUnprovPayload, _ := outbox.MarshalPayload(outbox.RetractPayload{
		TargetID: "n_nonexistent_target", Reason: "unknown target", AuthorityAnchor: "cli://desk@t1798286400005", DecidedAt: nowMs,
	})
	for _, op := range []outbox.Op{
		{V: 1, Caller: generalCaller, OpID: opGeneralToWork, Kind: outbox.KindNote, Origin: outbox.OriginMCP, NodeID: "desk", CreatedAt: nowMs, Payload: queuedWorkPayload},
		{V: 1, Caller: generalCaller, OpID: opGeneralToLife, Kind: outbox.KindNote, Origin: outbox.OriginMCP, NodeID: "desk", CreatedAt: nowMs, Payload: queuedLifePayload},
		{V: 1, Caller: generalCaller, OpID: opGeneralRetractWork, Kind: outbox.KindRetract, Origin: outbox.OriginMCP, NodeID: "desk", CreatedAt: nowMs, Payload: retractWorkPayload},
		{V: 1, Caller: generalCaller, OpID: opGeneralRetractUnprov, Kind: outbox.KindRetract, Origin: outbox.OriginMCP, NodeID: "desk", CreatedAt: nowMs, Payload: retractUnprovPayload},
	} {
		appendOutboxOp(t, env.Paths, op)
	}
	queryCross := strings.Join([]string{opGeneralToWork, opGeneralToLife, opGeneralRetractWork, opGeneralRetractUnprov}, " ")

	resWorkDom, err := reader.Recall(ctx, spine.RecallRequest{
		Query: queryCross, WorkspaceScope: "workspace:general", Domain: "work", NowMs: nowMs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resWorkDom.Receipts) != 2 || resWorkDom.Receipts[0].OpID != opGeneralToWork || resWorkDom.Receipts[1].OpID != opGeneralRetractWork {
		t.Fatalf("domain=work recall expected [opGeneralToWork, opGeneralRetractWork], got %+v", resWorkDom.Receipts)
	}

	resWorkScope, err := reader.Recall(ctx, spine.RecallRequest{
		Query: queryCross, WorkspaceScope: "repo:acme/app", NowMs: nowMs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resWorkScope.Receipts) != 2 || resWorkScope.Receipts[0].OpID != opGeneralToWork || resWorkScope.Receipts[1].OpID != opGeneralRetractWork {
		t.Fatalf("repo:acme/app recall expected [opGeneralToWork, opGeneralRetractWork], got %+v", resWorkScope.Receipts)
	}

	resLifeDom, err := reader.Recall(ctx, spine.RecallRequest{
		Query: queryCross, WorkspaceScope: "workspace:general", Domain: "life", NowMs: nowMs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resLifeDom.Receipts) != 1 || resLifeDom.Receipts[0].OpID != opGeneralToLife {
		t.Fatalf("domain=life recall expected only [opGeneralToLife] (hiding work and unproven dual-domain retract), got %+v", resLifeDom.Receipts)
	}

	// 4. Mixed keyword + op_id query returns both matching text items and the requested receipt.
	resMixed, err := reader.Recall(ctx, spine.RecallRequest{
		Query: "spine " + recallOpApplied, WorkspaceScope: "repo:acme/app", NowMs: nowMs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resMixed.Notes) != 1 || resMixed.Notes[0].ID != "n_20261203_lex1" || len(resMixed.Receipts) != 1 || resMixed.Receipts[0].OpID != recallOpApplied {
		t.Fatalf("mixed keyword+op_id recall failed: notes=%+v receipts=%+v", resMixed.Notes, resMixed.Receipts)
	}
}

func TestRecallRelaxationCapsAt12NotesAnd8Trunk(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	nowMs := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC).UnixMilli()
	env := spinetest.NewEnv(t, spinetest.WithNowMs(nowMs))

	const anchor = "cli://desk@t1798286400000"
	env.SeedAndExport(func(tx *sql.Tx) {
		for i := range 15 {
			if _, err := store.InsertEventNote(ctx, tx, env.Config, store.EventNoteInput{
				ID: fmt.Sprintf("n_20261220_cap%02d", i), OccurredAt: nowMs - int64(20-i)*1000, DayLocal: "2026-12-20",
				Scope: "repo:acme/app", Domain: "work", Kind: "decision", StatusTag: "decided", ActorKind: "human",
				Title: fmt.Sprintf("cap note %d", i), Decision: "foo bar candidate", Anchors: []string{anchor}, AuthorityAnchor: anchor,
			}); err != nil {
				t.Fatal(err)
			}
		}
		for i := range 10 {
			if _, err := store.InsertTrunkNode(ctx, tx, env.Config, store.TrunkNodeInput{
				ID: fmt.Sprintf("t_20261220_cap%02d", i), Level: 0, Kind: "entry", Domain: "work", DayLocal: "2026-12-20",
				OccurredAt: nowMs - int64(20-i)*1000, CoversFrom: "2026-12-20", CoversTo: "2026-12-20",
				SummaryText: fmt.Sprintf("foo bar trunk %d", i), Anchors: []string{anchor}, AuthorModel: "m",
			}); err != nil {
				t.Fatal(err)
			}
		}
	})

	res, err := env.Reader().Recall(ctx, spine.RecallRequest{
		Query: "foo bar unmatched", WorkspaceScope: "repo:acme/app", NowMs: nowMs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.RelaxedMinGroups != 2 || len(res.Notes) != 12 || len(res.Trunk) != 8 {
		t.Fatalf("expected relaxed caps 12 notes + 8 trunk, got min=%d notes=%d trunk=%d", res.RelaxedMinGroups, len(res.Notes), len(res.Trunk))
	}
	if res.Notes[0].ID != "n_20261220_cap14" || res.Trunk[0].ID != "t_20261220_cap09" {
		t.Fatalf("expected newest candidates first, got note=%s trunk=%s", res.Notes[0].ID, res.Trunk[0].ID)
	}
}
