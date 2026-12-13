package compile_test

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/store"
)

const (
	noteA       = "note://n_20261205_1"
	noteB       = "note://n_20261204_2"
	pair        = `["` + noteA + `","` + noteB + `"]`
	observation = "check evidence [" + noteA + ", " + noteB + "]"
)

func coreEdit(target, text, refs string) string {
	return fmt.Sprintf(`{"target_file":%q,"new_content":%q,"evidence_anchors":%s}`, target, text, refs)
}

func TestStage2CoreEvidenceAndLimits(t *testing.T) {
	paths, cfg := setupTestEnv(t)
	cfg.EnableTrunk = false
	seedCompile(t, paths, cfg, "", func(tx *sql.Tx) {
		seedNotes(t, tx, cfg, 6)
		execSeed(t, tx, `UPDATE event_notes SET retracted=1 WHERE id='n_20261201_5'`)
		execSeed(t, tx, `UPDATE event_notes SET redacted=1, title='[redacted]', decision='[redacted]', anchors_json='[]', authority_anchor=NULL WHERE id='n_20261130_6'`)
	})
	edits := []string{
		coreEdit("root.md", observation, pair),
		coreEdit("self.md", observation, strings.Replace(pair, noteB, noteA, 1)),
		coreEdit("self.md", strings.Replace(observation, noteB, noteA, 1), pair),
		coreEdit("self.md", observation+"\nuncited", pair),
		coreEdit("self.md", "# one\n# two\n"+observation, pair),
		coreEdit("self.md", strings.Repeat("文", 350)+observation, pair),
		coreEdit("self.md", "v1.2.3 "+observation, pair),
		coreEdit("self.md", "Bearer "+strings.Repeat("x", 30)+" "+observation, pair),
		coreEdit("self.md", observation+" [note://bad]", pair),
		`{"new_content":42}`,
	}
	for _, bad := range []string{"note://n_20261202_unknown", "note://n_20261201_5", "note://n_20261130_6"} {
		edits = append(edits, coreEdit("self.md", observation+" ["+bad+"]", pair),
			coreEdit("self.md", observation, strings.Replace(pair, noteB, bad, 1)))
	}
	edits = append(edits, coreEdit("self.md", observation, pair), coreEdit("counterpart.md", "# Preferences\n"+strings.Replace(observation, noteB, "note://n_20261203_3", 1), pair))
	gen := iterationGenerator(t, iterationGroup("core_edits", "["+strings.Join(edits, ",")+"]"))
	res := runIteration(t, paths, cfg, gen, compileNow)
	if res.Stage2ItemsStripped != len(edits)-2 || res.Stage2CoreEdits != 2 || res.NewRev != 2 {
		t.Fatalf("unexpected core edits %+v\n%s", res, compileLog(t, paths))
	}
	if strings.Contains(gen.calls[0].Prompt, "n_20261201_5") || strings.Contains(gen.calls[0].Prompt, "n_20261130_6") {
		t.Fatalf("prompt included invalid notes")
	}
	withWriter(t, paths, func(w *store.Writer) {
		checkRow(t, w.DB(), `SELECT count(*) FROM core_files WHERE name='root.md'`, "0")
		checkRow(t, w.DB(), `SELECT count(*) FROM meta WHERE k='root_sha256'`, "0")
		checkRow(t, w.DB(), `SELECT count(*),sum(changed_lines) FROM core_diffs`, "2", "3")
		checkRow(t, w.DB(), `SELECT json_extract(evidence_anchors_json,'$[2]') FROM core_diffs WHERE target_file='counterpart.md'`, "note://n_20261203_3")
		checkRow(t, w.DB(), `SELECT content FROM core_files WHERE name='self.md'`, observation)
	})
}

func TestStage2CoreCapabilities(t *testing.T) {
	for _, tc := range []struct {
		name              string
		self, counterpart bool
	}{
		{"both-ready", true, true}, {"recent-self", false, true}, {"recent-counterpart", true, false},
		{"disabled", false, false}, {"craft", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paths, cfg := setupTestEnv(t)
			cfg.EnableTrunk = false
			cfg.PersonaCore = tc.name != "disabled"
			if tc.name == "craft" {
				cfg.Profile = config.ProfileCraft
			}
			seedCompile(t, paths, cfg, "immutable", func(tx *sql.Tx) {
				seedNotes(t, tx, cfg, 4)
				for name, hours := range map[string]int{"self": cfg.Quotas.SelfCooldownHours, "counterpart": cfg.Quotas.CounterpartCooldownHours} {
					updated := compileNow - int64(hours)*3600000
					if tc.name == "recent-"+name {
						updated++
					}
					if _, err := store.UpsertCoreFile(t.Context(), tx, cfg, name+".md", "previous line", []string{"cli://desk@t1"}, "human", updated); err != nil {
						t.Fatal(err)
					}
				}
			})
			const content = "previous line\n" + observation
			gen := iterationGenerator(t, iterationGroup("core_edits", "["+coreEdit("self.md", content, pair)+","+coreEdit("counterpart.md", content, pair)+"]"))
			res := runIteration(t, paths, cfg, gen, compileNow)
			want := 0
			for name, ok := range map[string]bool{"self": tc.self, "counterpart": tc.counterpart} {
				if !strings.Contains(gen.calls[0].Prompt, fmt.Sprintf("%s_edit_allowed: %t", name, ok)) {
					t.Fatal(gen.calls[0].Prompt)
				}
				if ok {
					want++
				}
			}
			if res.Stage2CoreEdits != want || res.Stage2ItemsStripped != 2-want || (res.NewRev == 2) != (want > 0) {
				t.Fatalf("unexpected permissions %+v", res)
			}
			withWriter(t, paths, func(w *store.Writer) {
				checkRow(t, w.DB(), `SELECT v FROM meta WHERE k='last_iteration_at'`, fmt.Sprint(compileNow))
				checkRow(t, w.DB(), `SELECT count(*) FROM core_diffs WHERE changed_lines=1`, fmt.Sprint(2+want))
			})
		})
	}
}

func TestStage2RuleProposalsAndApproval(t *testing.T) {
	paths, cfg := setupTestEnv(t)
	cfg.EnableTrunk = false
	cfg.Quotas.RedlineBudgetTokens = 2
	cfg.Quotas.SlotActiveMaxCount = 2
	seedCompile(t, paths, cfg, "", func(tx *sql.Tx) {
		seedNotes(t, tx, cfg, 4)
		for _, key := range []string{"pref:one", "slot:two"} {
			if _, err := store.UpsertSlotRule(t.Context(), tx, cfg, store.SlotRuleInput{SlotKey: key, Domain: "work", Category: "preference", Statement: "first", AuthorityAnchor: "cli://desk@t1", DecidedAt: compileNow - 1000}); err != nil {
				t.Fatal(err)
			}
		}
	})
	const update = `{"domain":"work","kind":"rule_update","reason":"stable_pattern","target_key":"pref:one","summary":"revise","payload":{"category":"preference","scope_filter":"*","statement":"second version","premise":"changed","retire_reason":"","target_surface":"","suggested_change":""},"anchors":["cli://desk@t1"]}`
	const retire = `{"domain":"work","kind":"rule_retire","reason":"premise_falsified","target_key":"slot:two","summary":"retire","payload":{"category":"","scope_filter":"","statement":"","premise":"","retire_reason":"obsolete","target_surface":"","suggested_change":""},"anchors":["note://n_20261205_1"]}`
	items := []string{
		strings.Replace(update, "pref:one", "pref:unknown", 1),
		strings.Replace(retire, "slot:two", "pref:unknown", 1),
		strings.Replace(update, "preference", "redline", 1),
		strings.Replace(update, "second version", "pending merge", 1),
		strings.Replace(update, "second version", strings.Repeat("文", cfg.Quotas.SlotStatementMaxRunes+1), 1),
		strings.Replace(update, "stable_pattern", "unknown", 1),
		strings.Replace(update, "rule_update", "unknown", 1),
		strings.Replace(update, "work", "unknown", 1),
		strings.Replace(update, "revise", strings.Repeat("文", cfg.Quotas.ProposalSummaryMaxRunes+1), 1),
		strings.Replace(update, "cli://desk@t1", "cli://desk@t2", 1),
		strings.NewReplacer("rule_update", "rule_add", "pref:one", "pref:three").Replace(update),
		update, update, retire,
	}
	res := runIteration(t, paths, cfg, iterationGenerator(t, iterationGroup("proposals", "["+strings.Join(items, ",")+"]")), compileNow)
	if res.Stage2ItemsStripped != len(items)-2 || res.Stage2ProposalsCreated != 2 {
		t.Fatalf("unexpected proposals %+v\n%s", res, compileLog(t, paths))
	}
	withWriter(t, paths, func(w *store.Writer) {
		checkRow(t, w.DB(), `SELECT count(*) FROM slot_rules WHERE active AND statement='first'`, "2")
		checkRow(t, w.DB(), `SELECT payload_json FROM proposals WHERE target_key='slot:two'`, `{"retire_reason":"obsolete"}`)
		tx, err := w.DB().BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		for _, key := range []string{"pref:one", "slot:two"} {
			var id string
			if err := tx.QueryRow(`SELECT id FROM proposals WHERE target_key=?`, key).Scan(&id); err != nil {
				t.Fatal(err)
			}
			if err := store.ResolveProposal(t.Context(), tx, cfg, id, "approve", compileNow, "ok", "cli://desk@t2", compileNow+1); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		checkRow(t, w.DB(), `SELECT active,statement,previous_statement FROM slot_rules WHERE slot_key='pref:one'`, "1", "second version", "first")
		checkRow(t, w.DB(), `SELECT active FROM slot_rules WHERE slot_key='slot:two'`, "0")
	})
}

func TestStage2RuleAddRevivesRetiredSlotOnApproval(t *testing.T) {
	paths, cfg := setupTestEnv(t)
	cfg.EnableTrunk = false
	ctx := t.Context()
	seedCompile(t, paths, cfg, "", func(tx *sql.Tx) {
		seedNotes(t, tx, cfg, 4)
		if _, err := store.UpsertSlotRule(ctx, tx, cfg, store.SlotRuleInput{
			SlotKey: "pref:one", Domain: "work", Category: "preference", Statement: "old",
			AuthorityAnchor: "cli://desk@t1", DecidedAt: compileNow - 100,
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.ValidateProposalTarget(ctx, tx, "rule_add", "pref:one", "work", compileNow); err == nil {
			t.Fatal("rule_add accepted an active target")
		}
		if ok, err := store.RetractSlotRule(ctx, tx, "slot:pref:one", "cli://desk@t2", compileNow); err != nil || !ok {
			t.Fatalf("retire slot: applied=%v err=%v", ok, err)
		}
		if err := store.ValidateProposalTarget(ctx, tx, "rule_add", "pref:one", "work", compileNow-1); err == nil {
			t.Fatal("rule_add accepted a retirement newer than the proposal")
		}
	})
	const add = `[{"domain":"work","kind":"rule_add","reason":"stable_pattern","target_key":"pref:one","summary":"restore","payload":{"category":"preference","scope_filter":"*","statement":"new","premise":"","retire_reason":"","target_surface":"","suggested_change":""},"anchors":["note://n_20261205_1"]}]`
	res := runIteration(t, paths, cfg, iterationGenerator(t, iterationGroup("proposals", add)), compileNow)
	if res.Stage2ProposalsCreated != 1 {
		t.Fatalf("expected proposal for retired slot: %+v\n%s", res, compileLog(t, paths))
	}
	withWriter(t, paths, func(w *store.Writer) {
		checkRow(t, w.DB(), `SELECT active FROM slot_rules WHERE slot_key='pref:one'`, "0")
		tx, err := w.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		var id string
		if err := tx.QueryRow(`SELECT id FROM proposals WHERE target_key='pref:one'`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if err := store.ResolveProposal(ctx, tx, cfg, id, "approve", compileNow, "", "cli://desk@t3", compileNow+1); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		checkRow(t, w.DB(), `SELECT active,statement,previous_statement,authority_anchor FROM slot_rules WHERE slot_key='pref:one'`, "1", "new", "old", "cli://desk@t3")
	})
}

func TestStage2ProposalSlotsAndCooldown(t *testing.T) {
	paths, cfg := setupTestEnv(t)
	cfg.EnableTrunk = false
	seedCompile(t, paths, cfg, "", func(tx *sql.Tx) {
		seedNotes(t, tx, cfg, 4)
		seedRejection(t, tx, "cfg:old", 100)
		_, err := store.InsertProposal(t.Context(), tx, cfg, store.ProposalInput{Domain: "work", Kind: "manual_tune", Reason: "self_friction", TargetKey: "cfg:other", Summary: "pending", Anchors: []string{noteA}, CreatedAt: compileNow - 100})
		if err != nil {
			t.Fatal(err)
		}
	})
	const tune = `{"domain":"work","kind":"manual_tune","reason":"self_friction","target_key":"cfg:next","summary":"tune","payload":{"category":"","scope_filter":"","statement":"","premise":"","retire_reason":"","target_surface":"envelope","suggested_change":"adjust pattern"},"anchors":["note://n_20261205_1"]}`
	gen := iterationGenerator(t, iterationGroup("proposals", "["+strings.Join([]string{
		strings.Replace(tune, "cfg:next", "cfg:old", 1),
		strings.Replace(tune, "cfg:next", "cfg:other", 1),
		strings.Replace(tune, "envelope", "invalid", 1),
		tune, strings.Replace(tune, "cfg:next", "cfg:overflow", 1),
	}, ",")+"]"))
	res := runIteration(t, paths, cfg, gen, compileNow)
	if res.Stage2ProposalsCreated != 1 || res.Stage2ItemsStripped != 4 || !strings.Contains(gen.calls[0].Prompt, "remaining_proposal_slots: 1") || !strings.Contains(gen.calls[0].Prompt, "cfg:other") {
		t.Fatalf("unexpected proposals %+v\n%s", res, compileLog(t, paths))
	}
	withWriter(t, paths, func(w *store.Writer) {
		checkRow(t, w.DB(), `SELECT count(*) FROM proposals WHERE status='pending'`, "2")
		checkRow(t, w.DB(), `SELECT payload_json FROM proposals WHERE target_key='cfg:next'`, `{"suggested_change":"adjust pattern","target_surface":"envelope"}`)
	})
}

func TestStage2ThreadAndMarkValidation(t *testing.T) {
	paths, cfg := setupTestEnv(t)
	cfg.EnableTrunk = false
	seedCompile(t, paths, cfg, "", func(tx *sql.Tx) {
		seedFriction(t, tx, cfg, 3)
		if _, err := store.InsertThread(t.Context(), tx, cfg, store.ThreadInput{
			ID: "th_check", Domain: "work", Curiosity: "check", Expectation: "ok", FalsifyIf: "error", Heat: 0.3,
			Anchors: []string{"legacy://archive#L2"}, OpenedAt: compileNow - 60000,
		}); err != nil {
			t.Fatal(err)
		}
	})
	const update = `{"id":"th_check","status":"dormant","heat":0.6,"resolution_note":"pending","anchors":["legacy://archive#L1"]}`
	const open = `{"domain":"work","curiosity":"review","expectation":"yes","falsify_if":"no","heat":0.3,"anchors":["legacy://archive#L2"]}`
	const refine = `{"trigger_key":"mech:retry","match_tokens":"retries","lesson":"improve","half_life_days":4,"is_self_friction":true,"anchors":["legacy://archive#L1"]}`
	secret := "Bearer " + strings.Repeat("x", 30)
	updates := strings.Join([]string{
		strings.Replace(update, "dormant", "inactive", 1),
		strings.Replace(update, "pending", secret, 1),
		strings.Replace(update, "pending", strings.Repeat("文", cfg.Quotas.ThreadResolutionMaxRunes+1), 1),
		strings.Replace(update, "0.6", "1.2", 1),
		strings.Replace(update, "0.6", "null", 1),
		strings.Replace(update, "#L1", "#L10", 1),
		update,
	}, ",")
	opened := strings.Join([]string{
		strings.Replace(open, "work", "unknown", 1),
		strings.Replace(open, `"heat":0.3,`, "", 1),
		strings.Replace(open, "review", strings.Repeat("文", cfg.Quotas.ThreadFieldMaxRunes+1), 1),
		strings.Replace(open, "review", "review "+secret, 1),
	}, ",")
	marks := strings.Join([]string{
		strings.Replace(refine, "mech:retry", "mech:absent", 1),
		strings.Replace(refine, "improve", strings.Repeat("文", cfg.Quotas.MarkLessonMaxRunes+1), 1),
		strings.Replace(refine, ":4", ":0", 1),
		strings.Replace(refine, `"is_self_friction":true,`, "", 1),
		strings.Replace(refine, "#L1", "#L3", 1),
	}, ",")
	body := fmt.Sprintf(`{"thread_updates":[%s],"new_threads":[%s],"core_edits":[],"mark_upgrades":[%s],"proposals":[]}`, updates, opened, marks)
	res := runIteration(t, paths, cfg, iterationGenerator(t, body), compileNow)
	if res.Stage2ThreadsUpdated != 1 || res.Stage2ThreadsOpened != 1 || res.Stage2MarksUpgraded != 0 || res.Stage2ItemsStripped != 14 || res.NewRev != 2 {
		t.Fatalf("unexpected mutations %+v\n%s", res, compileLog(t, paths))
	}
	if log := compileLog(t, paths); strings.Contains(log, secret) || !strings.Contains(log, "secret_redacted") {
		t.Fatalf("missing or unsafe redaction log")
	}
	withWriter(t, paths, func(w *store.Writer) {
		checkRow(t, w.DB(), `SELECT status,resolved_at IS NULL,heat FROM threads WHERE id='th_check'`, "dormant", "1", "0.6")
		checkRow(t, w.DB(), `SELECT curiosity FROM threads WHERE status='open'`, "review [REDACTED_SECRET]")
		checkRow(t, w.DB(), `SELECT count(*),lesson,hit_count,last_hit_at FROM marks`, "1", "check retry count", "3", fmt.Sprint(compileNow-5))
	})
	cfg.EnableMarks = false
	seedCompile(t, paths, cfg, "", func(tx *sql.Tx) {
		execSeed(t, tx, `UPDATE marks SET last_hit_at=?`, compileNow+1)
	})
	res = runIteration(t, paths, cfg, iterationGenerator(t, iterationGroup("mark_upgrades", "["+refine+"]")), compileNow+1)
	if !res.Stage2Triggered || res.Stage2ItemsStripped != 1 || res.Stage2MarksUpgraded != 0 || res.NewRev != 2 {
		t.Fatalf("disabled mark upgrade %+v", res)
	}
}
