package store_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/schema"
	"github.com/Hebi8/hebi8-spine/internal/spinetest"
	"github.com/Hebi8/hebi8-spine/internal/store"
)

func openInitWriter(t *testing.T, rootMD string, nowMs int64) (context.Context, config.Paths, *config.Config, *store.Writer) {
	t.Helper()
	ctx := t.Context()
	base := t.TempDir()
	paths := config.Paths{ConfigDir: filepath.Join(base, "config"), DataDir: filepath.Join(base, "data"), CacheDir: filepath.Join(base, "cache")}
	cfg := config.DefaultConfig(config.ProfileCompanion)
	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatalf("OpenWriter: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	if err := w.Init(ctx, cfg, rootMD, nowMs); err != nil {
		t.Fatalf("Init: %v", err)
	}
	return ctx, paths, cfg, w
}

func mustNoErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestSchema14Tables7TriggersAndRootImmutability(t *testing.T) {
	ctx, _, _, w := openInitWriter(t, "在每一次真实的碰撞里长出自己的判断。", 1796382000000)

	// Verify secure_delete PRAGMA is enabled via WriterDSN.
	var sd int
	if err := w.DB().QueryRowContext(ctx, "PRAGMA secure_delete;").Scan(&sd); err != nil || sd != 1 {
		t.Fatalf("expected PRAGMA secure_delete = 1, got %d (err=%v)", sd, err)
	}

	// Verify exact 14 tables and 0 virtual tables.
	rows, err := w.DB().QueryContext(ctx, `SELECT name, sql FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	mustNoErr(t, err)
	var gotTables []string
	for rows.Next() {
		var name, sqlStr string
		if err := rows.Scan(&name, &sqlStr); err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(sqlStr)), "CREATE VIRTUAL TABLE") {
			t.Fatalf("unexpected virtual table %q", name)
		}
		gotTables = append(gotTables, name)
	}
	rows.Close()
	wantTables := append(append([]string(nil), schema.SnapshotTables...), schema.InternalTables...)
	slices.Sort(wantTables)
	if !slices.Equal(gotTables, wantTables) {
		t.Fatalf("tables mismatch: got %v, want %v", gotTables, wantTables)
	}

	// Verify exact 7 constitutional triggers.
	tRows, err := w.DB().QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type='trigger' ORDER BY name`)
	mustNoErr(t, err)
	var gotTriggers []string
	for tRows.Next() {
		var name string
		if err := tRows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		gotTriggers = append(gotTriggers, name)
	}
	tRows.Close()
	wantTriggers := append([]string(nil), schema.ConstitutionalTriggers...)
	slices.Sort(wantTriggers)
	if !slices.Equal(gotTriggers, wantTriggers) {
		t.Fatalf("triggers mismatch: got %v, want %v", gotTriggers, wantTriggers)
	}

	// Verify root.md cannot be inserted again, updated, deleted, or bypassed via INSERT OR REPLACE.
	if _, err := w.DB().ExecContext(ctx, `INSERT INTO core_files (name, content, sha256, updated_at) VALUES ('root.md', 'overwrite', 'abc', 2)`); err == nil {
		t.Fatalf("second insert of root.md must fail")
	}
	if _, err := w.DB().ExecContext(ctx, `UPDATE core_files SET content = 'mutated' WHERE name = 'root.md'`); err == nil {
		t.Fatalf("update of root.md must fail")
	}
	if _, err := w.DB().ExecContext(ctx, `DELETE FROM core_files WHERE name = 'root.md'`); err == nil {
		t.Fatalf("delete of root.md must fail")
	}
	if _, err := w.DB().ExecContext(ctx, `INSERT OR REPLACE INTO core_files (name, content, sha256, updated_at) VALUES ('root.md', 'bypass', 'abc', 2)`); err == nil {
		t.Fatalf("INSERT OR REPLACE on root.md must be blocked by recursive_triggers=1 + BEFORE DELETE trigger")
	}
}

func TestAllColumnsImmutabilityReflection(t *testing.T) {
	ctx, _, cfg, w := openInitWriter(t, "", 1796382000000)

	// Seed one trunk_nodes row and two event_notes rows (one as supersedes target).
	tx, err := w.DB().BeginTx(ctx, nil)
	mustNoErr(t, err)
	tnID, err := store.InsertTrunkNode(ctx, tx, cfg, store.TrunkNodeInput{
		ID: "t_20261204_01", Level: 0, Kind: "entry", Domain: "work", DayLocal: "2026-12-04",
		OccurredAt: 1796382000000, SummaryText: "完成核心数据结构设计",
		Anchors: []string{"h8c://desk/claude-code:abc#id1"}, AuthorModel: "test-model", CreatedAt: 1796382000000,
	})
	mustNoErr(t, err)
	n0ID, err := store.InsertEventNote(ctx, tx, cfg, store.EventNoteInput{
		ID: "n_20261203_000001", OccurredAt: 1796300000000, Scope: "repo:acme/sync-bus", Domain: "work",
		Kind: "decision", StatusTag: "decided", ActorKind: "human", Title: "旧方案", Decision: "旧决策文本",
		Anchors: []string{"h8c://desk/claude-code:abc#id2"}, AuthorityAnchor: "h8c://desk/claude-code:abc#id2",
	})
	mustNoErr(t, err)
	n1ID, err := store.InsertEventNote(ctx, tx, cfg, store.EventNoteInput{
		ID: "n_20261204_000002", OccurredAt: 1796382000000, Scope: "repo:acme/sync-bus", Domain: "work",
		Kind: "decision", StatusTag: "decided", ActorKind: "human", NodeID: "desk", AuthorModel: "test-model",
		Title: "新方案", Decision: "新决策文本", TechWhy: "单写者更稳", HumanQuote: "就按这个做",
		Premise: "单机和多机通用", PainSummary: "锁竞争", FrictionScore: 1.5,
		Anchors: []string{"h8c://desk/claude-code:abc#id3"}, AuthorityAnchor: "h8c://desk/claude-code:abc#id3", SupersedesID: n0ID,
	})
	mustNoErr(t, err)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// ---- Reflection test 1: trunk_nodes ----
	trunkMut := map[string]any{
		"id": "t_changed", "level": 1, "kind": "fold", "domain": "life", "day_local": "2026-12-05",
		"occurred_at": 1796400000000, "covers_from": "2026-12-01", "covers_to": "2026-12-05",
		"summary_text": "被篡改的主干", "anchors_json": `["h8c://desk/claude-code:other#id9"]`,
		"covered_ids_json": `["n_20261204_000002"]`, "pinned": 1, "folded_into": "f_202612",
		"superseded_by": "t_20261204_02", "redacted": 1, "author_model": "evil-model", "created_at": 1796400000000,
	}
	verifyAllColumns(t, ctx, w.DB(), "trunk_nodes", tnID, schema.TrunkNodesSpec, trunkMut, []string{"pinned", "folded_into", "superseded_by"})

	// Verify DELETE and INSERT OR REPLACE blocked on trunk_nodes
	if _, err := w.DB().ExecContext(ctx, `DELETE FROM trunk_nodes WHERE id = ?`, tnID); err == nil {
		t.Fatalf("DELETE on trunk_nodes must fail")
	}
	if _, err := w.DB().ExecContext(ctx, `
INSERT OR REPLACE INTO trunk_nodes (
  id, level, kind, domain, day_local, occurred_at, covers_from, covers_to,
  summary_text, anchors_json, author_model, created_at
) VALUES (?, 0, 'entry', 'work', '2026-12-04', 1, '2026-12-04', '2026-12-04', 'bypass', '["h8c://d/a:1#id1"]', 'm', 1)`, tnID); err == nil {
		t.Fatalf("INSERT OR REPLACE on trunk_nodes must be blocked")
	}

	// Compliant redaction 0 -> 1 succeeds; 1 -> 0 fails; direct insert redacted=1 with plaintext fails.
	if _, err := w.DB().ExecContext(ctx, `UPDATE trunk_nodes SET summary_text = '[redacted]', anchors_json = '[]', redacted = 1 WHERE id = ?`, tnID); err != nil {
		t.Fatalf("compliant trunk redaction failed: %v", err)
	}
	if _, err := w.DB().ExecContext(ctx, `UPDATE trunk_nodes SET redacted = 0 WHERE id = ?`, tnID); err == nil {
		t.Fatalf("un-redacting trunk_nodes must fail")
	}
	if _, err := w.DB().ExecContext(ctx, `
INSERT INTO trunk_nodes (
  id, level, kind, domain, day_local, occurred_at, covers_from, covers_to,
  summary_text, anchors_json, redacted, author_model, created_at
) VALUES ('t_bad_red', 0, 'entry', 'work', '2026-12-04', 1, '2026-12-04', '2026-12-04', 'secret plaintext', '[]', 1, 'm', 1)`); err == nil {
		t.Fatalf("direct INSERT with redacted=1 and plaintext must fail CHECK")
	}

	// ---- Reflection test 2: event_notes ----
	noteMut := map[string]any{
		"id": "n_changed", "occurred_at": 1796400000000, "day_local": "2026-12-05", "sealed_at": 1796400000000,
		"scope": "repo:acme/other", "domain": "life", "kind": "pitfall", "status_tag": "proposed_unconfirmed",
		"actor_kind": "worker", "node_id": "other-node", "author_model": "evil-model", "title": "篡改标题",
		"decision": "篡改决定", "tech_why": "篡改理由", "human_quote": "篡改原话", "premise": "篡改前提",
		"pain_summary": "篡改痛觉", "friction_score": 3.0, "anchors_json": `["h8c://desk/claude-code:other#id9"]`,
		"authority_anchor": "h8c://desk/claude-code:other#id9", "supersedes_id": nil, "retracted": 1,
		"retracted_reason": "手工撤回测试", "redacted": 1,
	}
	verifyAllColumns(t, ctx, w.DB(), "event_notes", n1ID, schema.EventNotesSpec, noteMut, []string{"retracted", "retracted_reason"})

	// Verify DELETE and INSERT OR REPLACE blocked on event_notes
	if _, err := w.DB().ExecContext(ctx, `DELETE FROM event_notes WHERE id = ?`, n1ID); err == nil {
		t.Fatalf("DELETE on event_notes must fail")
	}
	if _, err := w.DB().ExecContext(ctx, `
INSERT OR REPLACE INTO event_notes (
  id, occurred_at, day_local, sealed_at, scope, domain, kind, status_tag, actor_kind,
  title, decision, anchors_json, authority_anchor
) VALUES (?, 1, '2026-12-04', 1, 'repo:a/b', 'work', 'decision', 'decided', 'human', 'x', 'y', '["h8c://d/a:1#id1"]', 'h8c://d/a:1#id1')`, n1ID); err == nil {
		t.Fatalf("INSERT OR REPLACE on event_notes must be blocked")
	}

	// Compliant event_notes redaction requires clearing retracted_reason too!
	if _, err := w.DB().ExecContext(ctx, `UPDATE event_notes SET retracted = 1, retracted_reason = 'contains secret' WHERE id = ?`, n1ID); err != nil {
		t.Fatalf("retract note failed: %v", err)
	}
	if _, err := w.DB().ExecContext(ctx, `
UPDATE event_notes
SET title = '[redacted]', decision = '[redacted]', tech_why = '', human_quote = '',
    premise = '', pain_summary = '', anchors_json = '[]', authority_anchor = NULL, redacted = 1
WHERE id = ?`, n1ID); err == nil {
		t.Fatalf("redacting event_notes while leaving retracted_reason non-empty must fail")
	}
	if _, err := w.DB().ExecContext(ctx, `
UPDATE event_notes
SET title = '[redacted]', decision = '[redacted]', tech_why = '', human_quote = '',
    premise = '', pain_summary = '', anchors_json = '[]', authority_anchor = NULL,
    retracted_reason = '', redacted = 1
WHERE id = ?`, n1ID); err != nil {
		t.Fatalf("compliant event_notes redaction failed: %v", err)
	}
	if _, err := w.DB().ExecContext(ctx, `UPDATE event_notes SET redacted = 0 WHERE id = ?`, n1ID); err == nil {
		t.Fatalf("un-redacting event_notes must fail")
	}
	if _, err := w.DB().ExecContext(ctx, `
INSERT INTO event_notes (
  id, occurred_at, day_local, sealed_at, scope, domain, kind, status_tag, actor_kind,
  title, decision, anchors_json, redacted
) VALUES ('n_bad_red', 1, '2026-12-04', 1, 'repo:a/b', 'work', 'decision', 'proposed_unconfirmed', 'human', 'secret', '[redacted]', '[]', 1)`); err == nil {
		t.Fatalf("direct INSERT redacted=1 with plaintext title must fail CHECK")
	}
}

func verifyAllColumns(t *testing.T, ctx context.Context, db *sql.DB, table, rowID string, spec schema.ImmutabilitySpec, mutations map[string]any, allowedInNormal []string) {
	t.Helper()
	rows, err := db.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s);", table))
	mustNoErr(t, err)
	var cols []string
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			t.Fatal(err)
		}
		cols = append(cols, name)
	}
	rows.Close()

	// Ensure generator AllColumns matches actual PRAGMA table_info 1-to-1.
	if !slices.Equal(cols, spec.AllColumns) {
		t.Fatalf("%s PRAGMA table_info columns %v != spec.AllColumns %v", table, cols, spec.AllColumns)
	}

	for _, col := range cols {
		val, ok := mutations[col]
		if !ok {
			t.Fatalf("missing test mutation value for %s.%s", table, col)
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		_, execErr := tx.ExecContext(ctx, fmt.Sprintf("UPDATE %s SET %s = ? WHERE id = ?", table, col), val, rowID)
		_ = tx.Rollback()

		if slices.Contains(allowedInNormal, col) {
			if execErr != nil {
				t.Errorf("allowlisted column %s.%s should be mutable, got error: %v", table, col, execErr)
			}
		} else {
			if execErr == nil {
				t.Errorf("immutable column %s.%s was mutated without trigger ABORT!", table, col)
			}
		}
	}
}

func TestSlotRulesMonotonicAndSameMsRetirePrecedence(t *testing.T) {
	ctx, _, cfg, w := openInitWriter(t, "", 1796382000000)

	execTx := func(fn func(*sql.Tx) error) error {
		tx, err := w.DB().BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := fn(tx); err != nil {
			return err
		}
		return tx.Commit()
	}

	for _, step := range []struct {
		stmt, anchor string
		at           int64
		wantApplied  bool
	}{
		{"Rule A", "cli://desk@t1000", 1000, true},
		{"Rule B", "cli://desk@t2000", 2000, true},
		{"Rule B", "cli://desk@t2500", 2500, true},
		{"Stale Rule", "cli://desk@t1500", 1500, false},
	} {
		if err := execTx(func(tx *sql.Tx) error {
			applied, err := store.UpsertSlotRule(ctx, tx, cfg, store.SlotRuleInput{
				SlotKey: "rl:no-push", Domain: "work", Category: "redline", ScopeFilter: "*",
				Statement: step.stmt, AuthorityAnchor: step.anchor, DecidedAt: step.at,
			})
			if err != nil || applied != step.wantApplied {
				return fmt.Errorf("step %q@%d: applied=%v want=%v err=%v", step.stmt, step.at, applied, step.wantApplied, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	var stmt, prev string
	if err := w.DB().QueryRowContext(ctx, `SELECT statement, COALESCE(previous_statement,'') FROM slot_rules WHERE slot_key='rl:no-push'`).Scan(&stmt, &prev); err != nil || stmt != "Rule B" || prev != "Rule A" {
		t.Fatalf("after replay: got stmt=%q prev=%q err=%v", stmt, prev, err)
	}

	// 5. Retract at t=2500 (same ms) -> active=0; replaying Rule B at t=2500 MUST NOT revive it!
	if err := execTx(func(tx *sql.Tx) error {
		ok, err := store.RetractSlotRule(ctx, tx, "slot:rl:no-push", "cli://desk@t2500", 2500)
		if err != nil || !ok {
			return fmt.Errorf("retract failed: ok=%v err=%v", ok, err)
		}
		applied, err := store.UpsertSlotRule(ctx, tx, cfg, store.SlotRuleInput{
			SlotKey: "rl:no-push", Domain: "work", Category: "redline", ScopeFilter: "*",
			Statement: "Rule B", AuthorityAnchor: "cli://desk@t2500", DecidedAt: 2500,
		})
		if err != nil || applied {
			return fmt.Errorf("same-ms upsert after retract MUST NOT revive rule (got applied=%v err=%v)", applied, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var active int
	if err := w.DB().QueryRowContext(ctx, `SELECT active FROM slot_rules WHERE slot_key='rl:no-push'`).Scan(&active); err != nil {
		t.Fatal(err)
	}
	if active != 0 {
		t.Fatalf("expected active=0 after same-ms retract+replay, got %d", active)
	}

	// 6. Strictly newer decided_at=3000 revives active=1 with Rule C
	if err := execTx(func(tx *sql.Tx) error {
		applied, err := store.UpsertSlotRule(ctx, tx, cfg, store.SlotRuleInput{
			SlotKey: "rl:no-push", Domain: "work", Category: "redline", ScopeFilter: "*",
			Statement: "Rule C", AuthorityAnchor: "cli://desk@t3000", DecidedAt: 3000,
		})
		if err != nil || !applied {
			return fmt.Errorf("strictly newer rule C should revive slot: applied=%v err=%v", applied, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.DB().QueryRowContext(ctx, `SELECT statement, active FROM slot_rules WHERE slot_key='rl:no-push'`).Scan(&stmt, &active); err != nil {
		t.Fatal(err)
	}
	if stmt != "Rule C" || active != 1 {
		t.Fatalf("expected Rule C active=1, got %q active=%d", stmt, active)
	}
}

func TestRedactionCascadeAndZeroPlaintextSnapshotExport(t *testing.T) {
	ctx, paths, cfg, w := openInitWriter(t, "保持清晰与真实。", 1796382000000)

	const (
		secretNoteTitle   = "UNIQUE_SENSITIVE_TITLE_9911"
		secretNoteDec     = "UNIQUE_SENSITIVE_DECISION_9912"
		secretNoteQuote   = "UNIQUE_SENSITIVE_QUOTE_9913"
		secretRetractWhy  = "UNIQUE_SENSITIVE_RETRACT_9914"
		secretTrunkText   = "UNIQUE_SENSITIVE_TRUNK_9915"
		secretRuleText    = "UNIQUE_SENSITIVE_RULE_9916"
		secretPropText    = "UNIQUE_SENSITIVE_PROPOSAL_9917"
		secretWorkText    = "UNIQUE_SENSITIVE_HANDOFF_9918"
		secretInternalTxt = "UNIQUE_INTERNAL_SESSION_BINDING_9919"
		forgottenSessKey  = "claude-code:forgot9911"
		forgottenAnchor   = "h8c://desk/" + forgottenSessKey + "#id7"
		innocentAnchor    = "h8c://desk/claude-code:safe0001#id2"
	)

	tx, err := w.DB().BeginTx(ctx, nil)
	mustNoErr(t, err)
	noteID, err := store.InsertEventNote(ctx, tx, cfg, store.EventNoteInput{
		ID: "n_20261204_forgot1", OccurredAt: 1796382000000, Scope: "workspace:notes", Domain: "life",
		Kind: "decision", StatusTag: "decided", ActorKind: "human", Title: secretNoteTitle,
		Decision: secretNoteDec, HumanQuote: secretNoteQuote, Anchors: []string{forgottenAnchor}, AuthorityAnchor: forgottenAnchor,
	})
	mustNoErr(t, err)
	if _, err := store.RetractEventNote(ctx, tx, cfg, noteID, secretRetractWhy); err != nil {
		t.Fatal(err)
	}
	l0Forgot, err := store.InsertTrunkNode(ctx, tx, cfg, store.TrunkNodeInput{
		ID: "t_20261204_fg", Level: 0, Kind: "entry", Domain: "life", DayLocal: "2026-12-04",
		OccurredAt: 1796382000000, SummaryText: secretTrunkText, Anchors: []string{forgottenAnchor},
		CoveredIDs: []string{noteID}, Pinned: true, AuthorModel: "m",
	})
	mustNoErr(t, err)
	l0Innocent, err := store.InsertTrunkNode(ctx, tx, cfg, store.TrunkNodeInput{
		ID: "t_20261203_ok", Level: 0, Kind: "entry", Domain: "life", DayLocal: "2026-12-03",
		OccurredAt: 1796300000000, SummaryText: "无辜兄弟日主干节点", Anchors: []string{innocentAnchor}, AuthorModel: "m",
	})
	mustNoErr(t, err)
	l1ID, err := store.InsertTrunkNode(ctx, tx, cfg, store.TrunkNodeInput{
		ID: "f_20261204_w1", Level: 1, Kind: "fold", Domain: "life", DayLocal: "2026-12-04",
		OccurredAt: 1796383000000, SummaryText: "周折包含 " + secretTrunkText, Anchors: []string{innocentAnchor},
		CoveredIDs: []string{l0Forgot, l0Innocent}, AuthorModel: "m",
	})
	mustNoErr(t, err)
	if _, err := tx.ExecContext(ctx, `UPDATE trunk_nodes SET folded_into = ? WHERE id IN (?, ?)`, l1ID, l0Forgot, l0Innocent); err != nil {
		t.Fatal(err)
	}

	// Seed slot_rule, proposal, open_work, thread, mark, core_files referencing note://, and internal session_bindings
	if _, err := store.UpsertSlotRule(ctx, tx, cfg, store.SlotRuleInput{
		SlotKey: "pref:secret", Domain: "life", Category: "preference", ScopeFilter: "*",
		Statement: secretRuleText, AuthorityAnchor: forgottenAnchor, DecidedAt: 1796382000000,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.InsertProposal(ctx, tx, cfg, store.ProposalInput{
		ID: "prop_20261204_fg", Domain: "life", Kind: "rule_retire", Reason: "premise_falsified",
		TargetKey: "pref:secret", Summary: secretPropText, Anchors: []string{"note://" + noteID}, CreatedAt: 1796382000000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertOpenWork(ctx, tx, cfg, store.OpenWorkInput{
		WorkKey: "wk:fg", Scope: "workspace:notes", Domain: "life", NodeID: "desk", Actor: "human",
		Summary: secretWorkText, Anchor: forgottenAnchor, UpdatedAt: 1796382000000, Status: "open",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.InsertThread(ctx, tx, cfg, store.ThreadInput{
		ID: "th_fg", Domain: "life", Curiosity: "curious", Expectation: "expect", FalsifyIf: "falsify",
		Anchors: []string{forgottenAnchor}, OpenedAt: 1796382000000,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertMark(ctx, tx, cfg, store.MarkInput{
		TriggerKey: "mech:fg-mark", MatchTokens: "go", Valence: -0.6, Lesson: "lesson",
		LastHitAt: 1796382000000, Anchors: []string{forgottenAnchor, innocentAnchor},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertCoreFile(ctx, tx, cfg, "self.md", "- 反思一条旧习惯 [note://"+noteID+"]。", []string{"note://" + noteID}, "test", 1796382000000); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertSessionBinding(ctx, tx, cfg, store.SessionBindingInput{
		NodeID: "0123456789abcdef", NodeName: "desk", SessionKey: forgottenSessKey,
		Host: "claude", HostSessionID: secretInternalTxt, Scope: "workspace:notes", Domain: "life",
		PersonaMode: "interactive", BoundAt: 1796382000000,
	}); err != nil {
		t.Fatal(err)
	}

	// Execute 5-level redaction cascade!
	rep, err := store.RedactByAnchors(ctx, tx, []store.RedactionSource{
		{NodeID: "0123456789abcdef", NodeName: "desk", SessionKey: forgottenSessKey, Reason: "purged"},
	}, 1796390000000)
	if err != nil {
		t.Fatalf("RedactByAnchors: %v", err)
	}
	if rep.NotesRedacted != 1 || rep.TrunkRedacted != 2 || rep.SiblingsUnfolded != 1 ||
		rep.RulesRedacted != 1 || rep.ProposalsRedacted != 1 || rep.OpenWorksDeleted != 1 ||
		rep.ThreadsModified != 1 || rep.MarksModified != 1 || rep.CoreDiffsDeleted != 1 ||
		len(rep.CoreWarnings) != 1 {
		t.Fatalf("unexpected redaction report: %+v", rep)
	}

	// Verify innocent sibling L0 was unfolded (folded_into IS NULL).
	var siblingFolded sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT folded_into FROM trunk_nodes WHERE id = ?`, l0Innocent).Scan(&siblingFolded); err != nil {
		t.Fatal(err)
	}
	if siblingFolded.Valid {
		t.Fatalf("innocent sibling folded_into should be NULL, got %q", siblingFolded.String)
	}

	// Verify mark survived with only innocentAnchor left.
	var markAnchors string
	if err := tx.QueryRowContext(ctx, `SELECT anchors_json FROM marks WHERE trigger_key = 'mech:fg-mark'`).Scan(&markAnchors); err != nil {
		t.Fatal(err)
	}
	if markAnchors != `["`+innocentAnchor+`"]` {
		t.Fatalf("unexpected remaining mark anchors: %s", markAnchors)
	}

	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// Export physical 10-table snapshot!
	snapMeta, err := w.ExportSnapshot(ctx)
	if err != nil {
		t.Fatalf("ExportSnapshot: %v", err)
	}
	if snapMeta.SchemaVersion != 1 || snapMeta.MinReaderVersion != 1 || snapMeta.SHA256 == "" {
		t.Fatalf("unexpected snapshot meta: %+v", snapMeta)
	}

	// Verify latest.meta.json matches returned meta and latest.db.zst decompresses cleanly to snapshot.db.
	metaBytes, err := os.ReadFile(paths.LatestSnapshotMeta())
	mustNoErr(t, err)
	var diskMeta store.SnapshotMeta
	if err := json.Unmarshal(metaBytes, &diskMeta); err != nil {
		t.Fatal(err)
	}
	if diskMeta.SHA256 != snapMeta.SHA256 {
		t.Fatalf("meta sha256 mismatch: disk=%s ret=%s", diskMeta.SHA256, snapMeta.SHA256)
	}

	rawSnap, err := os.ReadFile(paths.SnapshotDB())
	mustNoErr(t, err)
	zstBytes, err := os.ReadFile(paths.LatestSnapshotZst())
	mustNoErr(t, err)
	dec, err := zstd.NewReader(nil)
	mustNoErr(t, err)
	defer dec.Close()
	decompressed, err := dec.DecodeAll(zstBytes, nil)
	if err != nil {
		t.Fatalf("decompress latest.db.zst: %v", err)
	}
	if !bytes.Equal(rawSnap, decompressed) {
		t.Fatalf("decompressed latest.db.zst bytes differ from cache snapshot.db")
	}

	// Raw byte scan on exported snapshot.db: ZERO occurrences of sensitive plaintext or dropped internal tables!
	forbiddenPlaintexts := []string{
		secretNoteTitle, secretNoteDec, secretNoteQuote, secretRetractWhy, secretTrunkText,
		secretRuleText, secretPropText, secretWorkText, secretInternalTxt, forgottenSessKey,
		"core_diffs", "session_bindings", "tombstones",
	}
	for _, needle := range forbiddenPlaintexts {
		if bytes.Contains(rawSnap, []byte(needle)) {
			t.Errorf("exported snapshot.db leaked forbidden bytes for %q!", needle)
		}
	}
}

func TestTombstoneRejectionAndCLINoteProtection(t *testing.T) {
	ctx, _, cfg, w := openInitWriter(t, "", 100)

	tx, err := w.DB().BeginTx(ctx, nil)
	mustNoErr(t, err)
	if _, err := tx.ExecContext(ctx, `INSERT INTO tombstones (source_anchor, reason, created_at) VALUES (?, ?, ?)`,
		"h8c://desk/webchat:gemini:gone", "forget", 100); err != nil {
		t.Fatal(err)
	}

	// Tombstoned h8c anchor rejected for rule and note ops.
	ruleRaw, _ := json.Marshal(outbox.RulePayload{
		SlotKey: "s.rule", Domain: "work", Category: "workflow", Statement: "bad",
		AuthorityAnchor: "h8c://desk/webchat:gemini:gone#id1", DecidedAt: 200,
	})
	if err := store.ApplySingleOp(ctx, tx, cfg, outbox.Op{OpID: "op-r", Kind: outbox.KindRule, Payload: ruleRaw, CreatedAt: 200}, 200); err == nil || !strings.Contains(err.Error(), "tombstoned_source_anchor") {
		t.Fatalf("expected tombstoned_source_anchor for rule, got %v", err)
	}
	noteRaw, _ := json.Marshal(outbox.NotePayload{
		Scope: "workspace:general", Domain: "work", Kind: "observation", StatusTag: "observation",
		Title: "bad", Anchors: []string{"h8c://desk/webchat:gemini:gone#id2"}, OccurredAt: 200,
	})
	if err := store.ApplySingleOp(ctx, tx, cfg, outbox.Op{OpID: "op-n", Kind: outbox.KindNote, Payload: noteRaw, CreatedAt: 200}, 200); err == nil || !strings.Contains(err.Error(), "tombstoned_source_anchor") {
		t.Fatalf("expected tombstoned_source_anchor for note, got %v", err)
	}

	// Seed 3 active notes referencing h8c://desk/webchat:gemini:live:
	// 1. decided CLI note (cli:// in authority_anchor)
	// 2. observation CLI note (authority_anchor="", cli:// in anchors_json)
	// 3. normal session note (no cli://)
	prefix := "h8c://desk/webchat:gemini:live"
	_, err = tx.ExecContext(ctx, `
INSERT INTO event_notes (id, scope, domain, actor_kind, kind, status_tag, title, decision, anchors_json, authority_anchor, occurred_at, day_local, sealed_at, retracted, redacted)
VALUES
 ('n_cli_decided', 'workspace:general', 'work', 'human', 'decision', 'decided', 'CLI Decided', 'd', '["h8c://desk/webchat:gemini:live#id1","cli://desk@t100"]', 'cli://desk@t100', 100, '2026-12-24', 100, 0, 0),
 ('n_cli_obs', 'workspace:general', 'work', 'human', 'exploration', 'proposed_unconfirmed', 'CLI Obs', 'd', '["h8c://desk/webchat:gemini:live#id2","cli://desk@t200"]', '', 200, '2026-12-24', 200, 0, 0),
 ('n_sess', 'workspace:general', 'work', 'human', 'exploration', 'proposed_unconfirmed', 'Session Note', 'd', '["h8c://desk/webchat:gemini:live#id3"]', '', 300, '2026-12-24', 300, 0, 0);`)
	mustNoErr(t, err)
	if err := store.RetractUnreferencedSessionNotes(ctx, tx, []string{prefix}, "rewrite"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	check := func(id string, wantRetracted int) {
		t.Helper()
		var got int
		if err := w.DB().QueryRowContext(ctx, `SELECT retracted FROM event_notes WHERE id = ?`, id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != wantRetracted {
			t.Fatalf("note %s retracted=%d, want %d", id, got, wantRetracted)
		}
	}
	check("n_cli_decided", 0)
	check("n_cli_obs", 0)
	check("n_sess", 1)
}

func TestSlotRulePrevRedactionAndCoreSnapshotSanitization(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := spinetest.NewEnv(t, spinetest.WithNowMs(1_700_000_000_000))
	cfg := env.Config
	const (
		anchorOld = "h8c://n1/claude-code:sess-old#id1"
		anchorNew = "h8c://n1/claude-code:sess-new#id2"
		slotKey   = "pref:editor"
		noteID    = "n_20261201_abc123"
		cleanCore = "Clean baseline rule."
		dirtyCore = "Clean baseline rule.\nDerived claim [note://" + noteID + "]."
	)
	env.Seed(func(tx *sql.Tx) {
		for _, in := range []store.SlotRuleInput{
			{SlotKey: slotKey, Domain: "work", Category: "preference", Statement: "use vim", Premise: "old", AuthorityAnchor: anchorOld, DecidedAt: 1000},
			{SlotKey: slotKey, Domain: "work", Category: "preference", Statement: "use neovim", Premise: "new", AuthorityAnchor: anchorNew, DecidedAt: 2000},
		} {
			if ok, err := store.UpsertSlotRule(ctx, tx, cfg, in); err != nil || !ok {
				t.Fatalf("seed slot: ok=%v err=%v", ok, err)
			}
		}
		if _, err := store.InsertEventNote(ctx, tx, cfg, store.EventNoteInput{
			ID: noteID, OccurredAt: 1000, DayLocal: "2026-12-01", Scope: "workspace:general",
			Domain: "work", Kind: "decision", StatusTag: "decided", ActorKind: "human",
			NodeID: "n1", Title: "Secret note", Decision: "Keep local",
			Anchors: []string{anchorOld}, AuthorityAnchor: anchorOld,
		}); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"self.md", "counterpart.md"} {
			if _, err := store.UpsertCoreFile(ctx, tx, cfg, name, dirtyCore, []string{"cli://desk@t1500"}, "human", 1500); err != nil {
				t.Fatal(err)
			}
		}
	})

	// 1. Redacting sess-old clears previous_statement, deletes historical core_diffs citing note://, AND taints both core_files.
	env.WithWriter(func(w *store.Writer) {
		tx, err := w.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		rep, err := store.RedactByAnchors(ctx, tx, []store.RedactionSource{{NodeID: "n1", SessionKey: "claude-code:sess-old", Reason: "forget"}}, 3000)
		if err != nil || rep.RulesRedacted != 1 || rep.CoreDiffsDeleted != 2 || len(rep.CoreWarnings) != 2 {
			t.Fatalf("unexpected redact report: %+v err=%v", rep, err)
		}
		if _, err := store.UpsertCoreFile(ctx, tx, cfg, "self.md", dirtyCore, []string{"cli://desk@t2"}, "human", 3100); err == nil {
			t.Fatal("expected UpsertCoreFile to reject redacted note reference in content")
		}
		if _, err := store.UpsertCoreFile(ctx, tx, cfg, "self.md", cleanCore, []string{"cli://desk@t2", "note://" + noteID}, "human", 3101); err == nil {
			t.Fatal("expected UpsertCoreFile to reject redacted note reference in evidenceAnchors")
		}
		if _, err := store.UpsertCoreFile(ctx, tx, cfg, "self.md", cleanCore, []string{"cli://desk@t2"}, "stage2-model", 3102); err == nil {
			t.Fatal("expected UpsertCoreFile to block automated edit while core_taint is active")
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		var active int
		var stmt string
		var prevStmt sql.NullString
		if err := w.DB().QueryRowContext(ctx, `SELECT active, statement, previous_statement FROM slot_rules WHERE slot_key = ?`, slotKey).Scan(&active, &stmt, &prevStmt); err != nil || active != 1 || stmt != "use neovim" || prevStmt.Valid {
			t.Fatalf("unexpected rule after prev redact: active=%d stmt=%q prev=%v err=%v", active, stmt, prevStmt, err)
		}
		// 2. Full-redact sess-new and re-upsert; '[redacted]' sentinel must stay out of previous_statement, then update once more to exercise internal meta strip.
		tx2, err := w.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx2.Rollback()
		if _, err := store.RedactByAnchors(ctx, tx2, []store.RedactionSource{{NodeID: "n1", SessionKey: "claude-code:sess-new", Reason: "forget"}}, 4000); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpsertSlotRule(ctx, tx2, cfg, store.SlotRuleInput{SlotKey: slotKey, Domain: "work", Category: "preference", Statement: "use helix", AuthorityAnchor: "cli://desk@t1", DecidedAt: 5000}); err != nil {
			t.Fatal(err)
		}
		if err := tx2.QueryRowContext(ctx, `SELECT active, statement, previous_statement FROM slot_rules WHERE slot_key = ?`, slotKey).Scan(&active, &stmt, &prevStmt); err != nil || active != 1 || stmt != "use helix" || prevStmt.Valid {
			t.Fatalf("redacted sentinel leaked into previous_statement: active=%d stmt=%q prev=%v err=%v", active, stmt, prevStmt, err)
		}
		if _, err := store.UpsertSlotRule(ctx, tx2, cfg, store.SlotRuleInput{SlotKey: slotKey, Domain: "work", Category: "preference", Statement: "use emacs", AuthorityAnchor: "cli://desk@t2", DecidedAt: 6000}); err != nil {
			t.Fatal(err)
		}
		if err := tx2.Commit(); err != nil {
			t.Fatal(err)
		}
		if _, err := w.ExportSnapshot(ctx); err != nil {
			t.Fatalf("export snapshot: %v", err)
		}
	})

	stats, err := store.ReadInternalStats(ctx, env.Paths.SpineDB())
	if err != nil || len(stats.CoreWarnings) != 2 {
		t.Fatalf("expected 2 CoreWarnings, got %+v err=%v", stats, err)
	}
	snapDB, err := sql.Open("sqlite", "file:"+env.Paths.SnapshotDB()+"?mode=ro")
	mustNoErr(t, err)
	defer snapDB.Close()
	for _, name := range []string{"self.md", "counterpart.md"} {
		var content string
		if err := snapDB.QueryRowContext(ctx, `SELECT content FROM core_files WHERE name = ?`, name).Scan(&content); err != nil || content != cleanCore {
			t.Fatalf("snapshot %s content = %q (want %q) err=%v", name, content, cleanCore, err)
		}
	}
	var leaked int
	if err := snapDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM meta WHERE k LIKE 'core_taint:%' OR k LIKE 'slot_prev_anchor:%' OR k LIKE 'slot_stmt_anchor:%'`).Scan(&leaked); err != nil || leaked != 0 {
		t.Fatalf("snapshot leaked internal meta keys: count=%d err=%v", leaked, err)
	}
	// 3. Simulate pre-patch rule (no slot_stmt_anchor) -> CLI retract -> upsert replacement -> late session_bind(off) redaction;
	//    also verify all core_diffs exclude forgotten text and taintless snapshot export still strips redacted core lines.
	env.WithWriter(func(w *store.Writer) {
		tx, err := w.DB().BeginTx(ctx, nil)
		mustNoErr(t, err)
		defer tx.Rollback()
		const retSlot, retSess = "pref:retire-prov", "h8c://n1/claude-code:sess-retire#id1"
		_, err = store.UpsertSlotRule(ctx, tx, cfg, store.SlotRuleInput{SlotKey: retSlot, Domain: "work", Category: "preference", Statement: "secret retired pref", AuthorityAnchor: retSess, DecidedAt: 6100})
		mustNoErr(t, err)
		_, err = tx.ExecContext(ctx, `DELETE FROM meta WHERE k = ?`, "slot_stmt_anchor:"+retSlot)
		mustNoErr(t, err)
		_, err = store.RetractSlotRule(ctx, tx, retSlot, "cli://desk@t6200", 6200)
		mustNoErr(t, err)
		_, err = store.UpsertSlotRule(ctx, tx, cfg, store.SlotRuleInput{SlotKey: retSlot, Domain: "work", Category: "preference", Statement: "public replacement pref", AuthorityAnchor: "cli://desk@t6300", DecidedAt: 6300})
		mustNoErr(t, err)
		bindRaw, _ := outbox.MarshalPayload(outbox.SessionBindPayload{NodeID: "n1", NodeName: "desk", SessionKey: "claude-code:sess-retire", Host: "claude", Scope: "workspace:general", Domain: "work", PersonaMode: "off", BoundAt: 6400})
		_, err = store.ApplySessionBindWithLateCorrection(ctx, tx, cfg, outbox.Op{OpID: "op_off_retire", Kind: outbox.KindSessionBind, Payload: bindRaw, CreatedAt: 6400}, 6400)
		mustNoErr(t, err)
		var prev sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT previous_statement FROM slot_rules WHERE slot_key = ?`, retSlot).Scan(&prev); err != nil || prev.Valid {
			t.Fatalf("retired statement provenance lost on late-off redaction: prev=%v err=%v", prev, err)
		}
		_, err = store.UpsertCoreFile(ctx, tx, cfg, "self.md", "Updated clean rule.", []string{"cli://desk@t7000"}, "human", 7000)
		mustNoErr(t, err)
		var badDiffs int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM core_diffs WHERE unified_diff LIKE '%Derived claim%' OR unified_diff LIKE '%' || ? || '%'`, noteID).Scan(&badDiffs); err != nil || badDiffs != 0 {
			t.Fatalf("core_diffs leaked forgotten line across %d rows err=%v", badDiffs, err)
		}
		mustNoErr(t, tx.Commit())
	})
	if stats2, err := store.ReadInternalStats(ctx, env.Paths.SpineDB()); err != nil || len(stats2.CoreWarnings) != 1 || !strings.Contains(stats2.CoreWarnings[0], "counterpart.md") {
		t.Fatalf("expected only counterpart.md warning after cleaning self.md, got %+v err=%v", stats2, err)
	}
	env.WithWriter(func(w *store.Writer) {
		_, err := w.DB().ExecContext(ctx, `DELETE FROM meta WHERE k = 'core_taint:counterpart.md'`)
		mustNoErr(t, err)
		_, err = w.ExportSnapshot(ctx)
		mustNoErr(t, err)
	})
	var cpSnap string
	if err := snapDB.QueryRowContext(ctx, `SELECT content FROM core_files WHERE name = 'counterpart.md'`).Scan(&cpSnap); err != nil || cpSnap != cleanCore {
		t.Fatalf("taintless snapshot leaked redacted core line: %q err=%v", cpSnap, err)
	}
}

func TestExportSnapshotPrunesSupersededTrunkAndKeepsTriggers(t *testing.T) {
	t.Parallel()
	ctx, paths, cfg, w := openInitWriter(t, "保持真实判断。", 1796382000000)
	const anchor = "h8c://desk/codex:trunk-prune#id1"

	tx, err := w.DB().BeginTx(ctx, nil)
	mustNoErr(t, err)
	for _, in := range []store.TrunkNodeInput{
		{ID: "t_fold", Level: 1, Kind: "fold", Domain: "work", DayLocal: "2026-12-07", OccurredAt: 1796382000000, SummaryText: "周折主干", Anchors: []string{anchor}, AuthorModel: "m"},
		{ID: "t_leaf", Level: 0, Kind: "entry", Domain: "work", DayLocal: "2026-12-04", OccurredAt: 1796300000000, SummaryText: "折叠叶节点", Anchors: []string{anchor}, AuthorModel: "m"},
		{ID: "t_sup", Level: 0, Kind: "entry", Domain: "work", DayLocal: "2026-12-04", OccurredAt: 1796200000000, SummaryText: "被取代旧日折", Anchors: []string{anchor}, AuthorModel: "m"},
	} {
		_, err = store.InsertTrunkNode(ctx, tx, cfg, in)
		mustNoErr(t, err)
	}
	_, err = tx.ExecContext(ctx, `UPDATE trunk_nodes SET folded_into = 't_fold' WHERE id = 't_leaf'`)
	mustNoErr(t, err)
	_, err = tx.ExecContext(ctx, `UPDATE trunk_nodes SET superseded_by = 't_fold' WHERE id = 't_sup'`)
	mustNoErr(t, err)
	mustNoErr(t, tx.Commit())

	_, err = w.ExportSnapshot(ctx)
	mustNoErr(t, err)
	_, err = store.VerifySnapshotFile(ctx, paths.SnapshotDB())
	mustNoErr(t, err)

	var masterSup int
	mustNoErr(t, w.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM trunk_nodes WHERE COALESCE(superseded_by,'') <> ''`).Scan(&masterSup))
	if masterSup != 1 {
		t.Fatalf("spine.db must keep superseded trunk row, got %d", masterSup)
	}

	snapDB, err := sql.Open("sqlite", "file:"+filepath.ToSlash(paths.SnapshotDB()))
	mustNoErr(t, err)
	defer snapDB.Close()

	rows, err := snapDB.QueryContext(ctx, `SELECT id FROM trunk_nodes ORDER BY id`)
	mustNoErr(t, err)
	var snapIDs []string
	for rows.Next() {
		var id string
		mustNoErr(t, rows.Scan(&id))
		snapIDs = append(snapIDs, id)
	}
	rows.Close()
	if !slices.Equal(snapIDs, []string{"t_fold", "t_leaf"}) {
		t.Fatalf("snapshot trunk_nodes = %v, want [t_fold t_leaf]", snapIDs)
	}
	var triggerCount int
	mustNoErr(t, snapDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'trigger'`).Scan(&triggerCount))
	if triggerCount != len(schema.ConstitutionalTriggers) {
		t.Fatalf("snapshot trigger count = %d, want %d", triggerCount, len(schema.ConstitutionalTriggers))
	}
	if _, err := snapDB.ExecContext(ctx, `DELETE FROM trunk_nodes WHERE id = 't_leaf'`); err == nil {
		t.Fatal("snapshot trunk_nodes_no_delete trigger must still block DELETE")
	}
}

func TestApplySessionBindRecordsStaleOffMeta(t *testing.T) {
	t.Parallel()
	ctx, cfg := t.Context(), config.DefaultConfig(config.ProfileCompanion)
	cfg.NodeID, cfg.NodeName = "node0123456789ab", "desk"
	base := t.TempDir()
	w, err := store.OpenWriter(ctx, config.Paths{ConfigDir: filepath.Join(base, "c"), DataDir: filepath.Join(base, "d"), CacheDir: filepath.Join(base, "k")})
	mustNoErr(t, err)
	defer w.Close()
	mustNoErr(t, w.Init(ctx, cfg, "", 1000))
	tx, err := w.DB().BeginTx(ctx, nil)
	mustNoErr(t, err)
	defer tx.Rollback()
	for _, b := range []struct {
		mode string
		at   int64
	}{{"interactive", 300}, {"off", 200}} {
		p, merr := outbox.MarshalPayload(outbox.SessionBindPayload{NodeID: cfg.NodeID, NodeName: cfg.NodeName, SessionKey: "codex:ooo", Host: "codex", Scope: "workspace:general", Domain: "work", PersonaMode: b.mode, BoundAt: b.at})
		mustNoErr(t, merr)
		_, aerr := store.ApplySessionBindWithLateCorrection(ctx, tx, cfg, outbox.Op{V: outbox.EnvelopeVersion, OpID: outbox.NewOpID("bind"), Kind: outbox.KindSessionBind, Origin: outbox.OriginHook, NodeID: cfg.NodeID, SessionKey: "codex:ooo", CreatedAt: b.at, Payload: p}, 1000)
		mustNoErr(t, aerr)
	}
	mustNoErr(t, tx.Commit())
	var mode string
	mustNoErr(t, w.DB().QueryRowContext(ctx, `SELECT persona_mode FROM session_bindings WHERE node_id = ? AND session_key = 'codex:ooo'`, cfg.NodeID).Scan(&mode))
	offAt, ok, err := w.GetMeta(ctx, "session_off_at:"+cfg.NodeID+":codex:ooo")
	mustNoErr(t, err)
	if mode != "interactive" || !ok || offAt != "200" {
		t.Fatalf("mode=%q offAt=(%q,%v), want interactive and (200,true)", mode, offAt, ok)
	}
}
