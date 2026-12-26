package spine_test

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/store"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

func TestRecallTrunkDayLocalBidirectionalLexiconRelaxationAndReceipts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	base := t.TempDir()
	paths := config.Paths{
		ConfigDir: filepath.Join(base, "config"),
		DataDir:   filepath.Join(base, "data"),
		CacheDir:  filepath.Join(base, "cache"),
	}
	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.Timezone = "UTC"
	nowMs := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC).UnixMilli()

	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Init(ctx, cfg, "", nowMs); err != nil {
		t.Fatal(err)
	}

	tx, err := w.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	const anchor = "h8c://desk/codex:recall1#id1"

	// 1. Bidirectional lexicon rule: h8s=hebi8-spine|spine|主体结构层
	if _, err := store.UpsertSlotRule(ctx, tx, cfg, store.SlotRuleInput{
		SlotKey: "lex:h8s", Domain: "work", Category: "lexicon", ScopeFilter: "*",
		Statement: "h8s=hebi8-spine|spine|主体结构层", AuthorityAnchor: anchor, DecidedAt: nowMs - 1000,
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Trunk nodes: active, folded (must be recalled!), life-domain (isolated), superseded, redacted
	for _, tn := range []store.TrunkNodeInput{
		{
			ID: "t_20261201_folded", Level: 0, Kind: "entry", Domain: "work", DayLocal: "2026-12-01",
			OccurredAt: nowMs - 25*86400000, CoversFrom: "2026-12-01", CoversTo: "2026-12-01",
			SummaryText: "早期主干记录 hebi8-spine 初版骨架", Anchors: []string{anchor}, AuthorModel: "m",
		},
		{
			ID: "t_20261210_active", Level: 1, Kind: "fold", Domain: "work", DayLocal: "2026-12-10",
			OccurredAt: nowMs - 16*86400000, CoversFrom: "2026-12-01", CoversTo: "2026-12-07",
			SummaryText: "alpha beta 周度主干汇总", Anchors: []string{anchor}, AuthorModel: "m",
		},
		{
			ID: "t_20261211_life", Level: 0, Kind: "entry", Domain: "life", DayLocal: "2026-12-11",
			OccurredAt: nowMs - 15*86400000, CoversFrom: "2026-12-11", CoversTo: "2026-12-11",
			SummaryText: "生活域主干 hebi8-spine 隔离检验", Anchors: []string{anchor}, AuthorModel: "m",
		},
		{
			ID: "t_20261212_sup", Level: 0, Kind: "entry", Domain: "work", DayLocal: "2026-12-12",
			OccurredAt: nowMs - 14*86400000, CoversFrom: "2026-12-12", CoversTo: "2026-12-12",
			SummaryText: "已被取代的主干 hebi8-spine", Anchors: []string{anchor}, AuthorModel: "m",
		},
		{
			ID: "t_20261213_red", Level: 0, Kind: "entry", Domain: "work", DayLocal: "2026-12-13",
			OccurredAt: nowMs - 13*86400000, CoversFrom: "2026-12-13", CoversTo: "2026-12-13",
			SummaryText: "待涂黑主干", Anchors: []string{anchor}, AuthorModel: "m",
		},
	} {
		if _, err := store.InsertTrunkNode(ctx, tx, cfg, tn); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE trunk_nodes SET folded_into = 't_20261210_active' WHERE id = 't_20261201_folded'`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE trunk_nodes SET superseded_by = 't_20261210_active' WHERE id = 't_20261212_sup'`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE trunk_nodes SET summary_text = '[redacted]', anchors_json = '[]', redacted = 1 WHERE id = 't_20261213_red'`); err != nil {
		t.Fatal(err)
	}

	// 3. Notes for day_local, bidirectional lexicon, and 3+/4+ relaxation
	for _, n := range []store.EventNoteInput{
		{
			ID: "n_20261203_lex1", OccurredAt: nowMs - 23*86400000, DayLocal: "2026-12-03",
			Scope: "repo:acme/app", Domain: "work", Kind: "decision", StatusTag: "decided", ActorKind: "human",
			Title: "简写决策", Decision: "仅写了 h8s 简写的记录", Anchors: []string{anchor}, AuthorityAnchor: anchor,
		},
		{
			ID: "n_20261204_rel1", OccurredAt: nowMs - 22*86400000, DayLocal: "2026-12-04",
			Scope: "repo:acme/app", Domain: "work", Kind: "decision", StatusTag: "decided", ActorKind: "human",
			Title: "较旧双命中", Decision: "包含 alpha beta 两个词", Anchors: []string{anchor}, AuthorityAnchor: anchor,
		},
		{
			ID: "n_20261205_rel2", OccurredAt: nowMs - 21*86400000, DayLocal: "2026-12-05",
			Scope: "repo:acme/app", Domain: "work", Kind: "decision", StatusTag: "decided", ActorKind: "human",
			Title: "较新三命中", Decision: "包含 alpha beta gamma 三个词", Anchors: []string{anchor}, AuthorityAnchor: anchor,
		},
		{
			ID: "n_20261206_rel3", OccurredAt: nowMs - 20*86400000, DayLocal: "2026-12-06",
			Scope: "repo:acme/app", Domain: "work", Kind: "decision", StatusTag: "decided", ActorKind: "human",
			Title: "仅单命中", Decision: "只包含 alpha 一个词", Anchors: []string{anchor}, AuthorityAnchor: anchor,
		},
	} {
		if _, err := store.InsertEventNote(ctx, tx, cfg, n); err != nil {
			t.Fatal(err)
		}
	}

	// 4. Processed ops receipts
	const (
		opApplied      = "op_aaaaaaaaaaaaaaaaaaaaaaaa"
		opRejected     = "op_bbbbbbbbbbbbbbbbbbbbbbbb"
		opUnnamed      = "op_cccccccccccccccccccccccc"
		opQueued       = "op_dddddddddddddddddddddddd"
		opMissing      = "op_eeeeeeeeeeeeeeeeeeeeeeee"
		opQueuedLife   = "op_ffffffffffffffffffffffff"
		opUnprunedWork = "op_111111111111111111111111"
		opUnprunedLife = "op_222222222222222222222222"
	)
	if err := store.RecordProcessedOp(ctx, tx, opApplied, outbox.KindNote, "applied", "", nowMs-3000); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordProcessedOp(ctx, tx, opRejected, outbox.KindRule, "rejected", "slot:pref:life-secret redline budget exceeded", nowMs-2000); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordProcessedOp(ctx, tx, opUnnamed, outbox.KindHandoff, "applied", "", nowMs-1000); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordProcessedOp(ctx, tx, opUnprunedWork, outbox.KindRule, "rejected", "work quota exceeded", nowMs-1500); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordProcessedOp(ctx, tx, opUnprunedLife, outbox.KindRule, "rejected", "life private slot rejected", nowMs-1400); err != nil {
		t.Fatal(err)
	}

	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ExportSnapshot(ctx); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()

	// Append local outbox ops: work queued, life queued, plus unpruned work & life terminal ops.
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
	unprunedWorkPayload, _ := outbox.MarshalPayload(outbox.RulePayload{
		SlotKey: "rl:work-unpruned", Domain: "work", Category: "redline", ScopeFilter: "*",
		Statement: "work rule", AuthorityAnchor: "cli://desk@t1798286400002", DecidedAt: nowMs,
	})
	unprunedLifePayload, _ := outbox.MarshalPayload(outbox.RulePayload{
		SlotKey: "rl:life-unpruned", Domain: "life", Category: "redline", ScopeFilter: "*",
		Statement: "life rule", AuthorityAnchor: "cli://desk@t1798286400003", DecidedAt: nowMs,
	})
	for _, op := range []outbox.Op{
		{V: 1, OpID: opQueued, Kind: outbox.KindNote, Origin: outbox.OriginCLI, NodeID: "desk", CreatedAt: nowMs, Payload: queuedWorkPayload},
		{V: 1, OpID: opQueuedLife, Kind: outbox.KindNote, Origin: outbox.OriginCLI, NodeID: "desk", CreatedAt: nowMs, Payload: queuedLifePayload},
		{V: 1, OpID: opUnprunedWork, Kind: outbox.KindRule, Origin: outbox.OriginCLI, NodeID: "desk", CreatedAt: nowMs, Payload: unprunedWorkPayload},
		{V: 1, OpID: opUnprunedLife, Kind: outbox.KindRule, Origin: outbox.OriginCLI, NodeID: "desk", CreatedAt: nowMs, Payload: unprunedLifePayload},
	} {
		if err := outbox.Append(paths.OutboxLock(), paths.OutboxFile(), op, true); err != nil {
			t.Fatal(err)
		}
	}

	reader := spine.NewReader(paths, cfg)
	defer reader.Close()

	// A. Bidirectional lexicon: querying "spine" hits "h8s" note and folded "hebi8-spine" trunk, while isolating life/superseded/redacted!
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

	// B. day_local search hits event_notes and trunk_nodes on exact date even when date is absent from text.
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

	// C. 3-term query with zero strict AND hits relaxes to >= 2, sorted by hit count DESC then OccurredAt DESC.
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

	// D. 4-term query relaxes to >= max(2, 4-1) = 3 (only rel2 hits 3 groups).
	resRelax4, err := reader.Recall(ctx, spine.RecallRequest{
		Query: "alpha beta gamma delta", WorkspaceScope: "repo:acme/app", NowMs: nowMs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resRelax4.RelaxedMinGroups != 3 || len(resRelax4.Notes) != 1 || resRelax4.Notes[0].ID != "n_20261205_rel2" {
		t.Fatalf("expected RelaxedMinGroups=3 with only rel2, got min=%d notes=%+v", resRelax4.RelaxedMinGroups, resRelax4.Notes)
	}

	// E. 2-term query stays strict AND (never relaxes).
	resStrict2, err := reader.Recall(ctx, spine.RecallRequest{
		Query: "alpha nonexistent", WorkspaceScope: "repo:acme/app", NowMs: nowMs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resStrict2.RelaxedMinGroups != 0 || len(resStrict2.Notes) != 0 || len(resStrict2.Trunk) != 0 {
		t.Fatalf("2-term query must stay strict AND, got min=%d notes=%d trunk=%d", resStrict2.RelaxedMinGroups, len(resStrict2.Notes), len(resStrict2.Trunk))
	}

	// F. Exact op_id receipt lookup under restricted work-only caller:
	// - hides queued and unpruned terminal ops from hidden life domain
	// - strips raw terminal reason when domain cannot be proven (pruned processed_ops row)
	// - preserves full reason when proven within visibleDomains
	resRcptRestricted, err := reader.Recall(ctx, spine.RecallRequest{
		Query:          strings.Join([]string{opApplied, opRejected, opQueued, opQueuedLife, opUnprunedWork, opUnprunedLife, opMissing}, " "),
		WorkspaceScope: "repo:acme/app",
		NowMs:          nowMs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resRcptRestricted.Receipts) != 4 {
		t.Fatalf("restricted recall expected 4 receipts (hiding life queued/unpruned and missing), got %+v", resRcptRestricted.Receipts)
	}
	if resRcptRestricted.Receipts[0].OpID != opApplied || resRcptRestricted.Receipts[0].Status != "applied" {
		t.Fatalf("unexpected applied receipt: %+v", resRcptRestricted.Receipts[0])
	}
	if resRcptRestricted.Receipts[1].OpID != opRejected || resRcptRestricted.Receipts[1].Status != "rejected" || resRcptRestricted.Receipts[1].Reason != "" {
		t.Fatalf("restricted recall must redact unproven terminal reason, got %+v", resRcptRestricted.Receipts[1])
	}
	if resRcptRestricted.Receipts[2].OpID != opQueued || resRcptRestricted.Receipts[2].Status != "queued" || resRcptRestricted.Receipts[2].Kind != outbox.KindNote {
		t.Fatalf("unexpected queued work receipt: %+v", resRcptRestricted.Receipts[2])
	}
	if resRcptRestricted.Receipts[3].OpID != opUnprunedWork || resRcptRestricted.Receipts[3].Status != "rejected" || resRcptRestricted.Receipts[3].Reason != "work quota exceeded" {
		t.Fatalf("proven work-domain unpruned terminal receipt should retain reason, got %+v", resRcptRestricted.Receipts[3])
	}

	// G. Unrestricted caller (workspace:general seeing all domains) receives full reason and life queued receipt.
	resRcptAll, err := reader.Recall(ctx, spine.RecallRequest{
		Query:          strings.Join([]string{opRejected, opQueuedLife}, " "),
		WorkspaceScope: "workspace:general",
		NowMs:          nowMs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resRcptAll.Receipts) != 2 ||
		resRcptAll.Receipts[0].OpID != opRejected || resRcptAll.Receipts[0].Reason != "slot:pref:life-secret redline budget exceeded" ||
		resRcptAll.Receipts[1].OpID != opQueuedLife || resRcptAll.Receipts[1].Status != "queued" {
		t.Fatalf("unrestricted recall expected full rejected reason and queued life receipt, got %+v", resRcptAll.Receipts)
	}

	// H. Cross-domain explicit write from workspace:general (Caller.Domain="life", VisibleDomains=["work","life"]):
	// - explicit domain="work" note + work retract must remain visible under domain="work" and WorkspaceScope="repo:acme/app", and hidden under domain="life"
	// - explicit domain="life" note must remain visible under domain="life" and hidden under domain="work"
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
		if err := outbox.Append(paths.OutboxLock(), paths.OutboxFile(), op, true); err != nil {
			t.Fatal(err)
		}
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

	// I. Mixed keyword + op_id query returns both matching text items and the requested receipt.
	resMixed, err := reader.Recall(ctx, spine.RecallRequest{
		Query: "spine " + opApplied, WorkspaceScope: "repo:acme/app", NowMs: nowMs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resMixed.Notes) != 1 || resMixed.Notes[0].ID != "n_20261203_lex1" || len(resMixed.Receipts) != 1 || resMixed.Receipts[0].OpID != opApplied {
		t.Fatalf("mixed keyword+op_id recall failed: notes=%+v receipts=%+v", resMixed.Notes, resMixed.Receipts)
	}
}

func TestRecallRelaxationCapsAt12NotesAnd8Trunk(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	base := t.TempDir()
	paths := config.Paths{
		ConfigDir: filepath.Join(base, "config"),
		DataDir:   filepath.Join(base, "data"),
		CacheDir:  filepath.Join(base, "cache"),
	}
	cfg := config.DefaultConfig(config.ProfileCompanion)
	nowMs := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC).UnixMilli()

	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Init(ctx, cfg, "", nowMs); err != nil {
		t.Fatal(err)
	}
	tx, err := w.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	const anchor = "cli://desk@t1798286400000"
	for i := range 15 {
		if _, err := store.InsertEventNote(ctx, tx, cfg, store.EventNoteInput{
			ID: fmt.Sprintf("n_20261220_cap%02d", i), OccurredAt: nowMs - int64(20-i)*1000, DayLocal: "2026-12-20",
			Scope: "repo:acme/app", Domain: "work", Kind: "decision", StatusTag: "decided", ActorKind: "human",
			Title: fmt.Sprintf("cap note %d", i), Decision: "foo bar candidate", Anchors: []string{anchor}, AuthorityAnchor: anchor,
		}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 10 {
		if _, err := store.InsertTrunkNode(ctx, tx, cfg, store.TrunkNodeInput{
			ID: fmt.Sprintf("t_20261220_cap%02d", i), Level: 0, Kind: "entry", Domain: "work", DayLocal: "2026-12-20",
			OccurredAt: nowMs - int64(20-i)*1000, CoversFrom: "2026-12-20", CoversTo: "2026-12-20",
			SummaryText: fmt.Sprintf("foo bar trunk %d", i), Anchors: []string{anchor}, AuthorModel: "m",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ExportSnapshot(ctx); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()

	reader := spine.NewReader(paths, cfg)
	defer reader.Close()
	res, err := reader.Recall(ctx, spine.RecallRequest{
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
