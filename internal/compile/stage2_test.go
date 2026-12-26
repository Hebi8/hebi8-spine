package compile_test

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/compile"
	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/llm"
	"github.com/Hebi8/hebi8-spine/internal/store"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

const emptyIteration = `{"thread_updates":[],"new_threads":[],"core_edits":[],"mark_upgrades":[],"proposals":[]}`

func iterationGroup(group, items string) string {
	return strings.Replace(emptyIteration, `"`+group+`":[]`, `"`+group+`":`+items, 1)
}

func iterationGenerator(t *testing.T, body string) *fakeGenerator {
	t.Helper()
	return &fakeGenerator{fn: func(req llm.Request) (llm.Response, error) {
		if req.TaskName != "iterate_subject" {
			t.Fatalf("unexpected model task %s", req.TaskName)
		}
		return llm.Response{RawJSON: []byte(body), ModelID: "test-compiler"}, nil
	}}
}

func runIteration(t *testing.T, paths config.Paths, cfg *config.Config, gen *fakeGenerator, now int64) compile.Result {
	t.Helper()
	res, err := compile.Run(t.Context(), paths, cfg, compile.Options{Reader: newFakeSource(), Generator: gen, NowMs: now})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func checkRow(t *testing.T, db *sql.DB, query string, want ...string) {
	t.Helper()
	got := make([]string, len(want))
	dest := make([]any, len(want))
	for i := range got {
		dest[i] = &got[i]
	}
	if err := db.QueryRowContext(t.Context(), query).Scan(dest...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	if !slices.Equal(got, want) {
		t.Errorf("%s: got %q, want %q", query, got, want)
	}
}

func execSeed(t *testing.T, tx *sql.Tx, query string, args ...any) {
	t.Helper()
	if _, err := tx.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func seedRedirects(t *testing.T, tx *sql.Tx, count int) {
	t.Helper()
	for i := range count {
		execSeed(t, tx, `INSERT INTO episodes(source_id,node_id,session_key,first_seq,last_seq,first_msg_id,last_msg_id,scope,domain,mode,status,has_human_redirect,occurred_at,updated_at)
VALUES ('h8c','n01',?,0,1,1,2,'repo:example/demo','work','interactive','compiled',1,?,?)`, fmt.Sprintf("codex:redirect-%d", i), compileNow-100, compileNow-10)
	}
}

func seedFriction(t *testing.T, tx *sql.Tx, cfg *config.Config, hits int) {
	t.Helper()
	if _, err := store.UpsertMark(t.Context(), tx, cfg, store.MarkInput{TriggerKey: "mech:retry", MatchTokens: "retry,timeout", Valence: -0.75, Lesson: "check retry count", IsSelfFriction: true, HitCount: hits, LastHitAt: compileNow - 5, Anchors: []string{"legacy://archive#L1"}}); err != nil {
		t.Fatal(err)
	}
}

func seedRejection(t *testing.T, tx *sql.Tx, key string, age int64) {
	t.Helper()
	execSeed(t, tx, `INSERT INTO proposals(id,domain,kind,reason,target_key,summary,anchors_json,status,created_at,resolved_at)
 VALUES ('p_reject','work','manual_tune','self_friction',?,'declined','["legacy://archive#L1"]','rejected',?,?)`, key, compileNow-age-10, compileNow-age)
}

func TestStage2CollisionGatesAndIdle(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		notes, redirects, hits int
		want                   bool
	}{
		{"idle", 0, 0, 0, false},
		{"below", 3, 1, 2, false},
		{"notes", 4, 0, 0, true},
		{"redirects", 0, 2, 0, true},
		{"friction", 0, 0, 3, true},
		{"all", 4, 2, 3, true},
		{"rejected", 0, 0, 3, false},
		{"cooldown-expired", 0, 0, 3, true},
		{"no-hit-since-proposal", 0, 0, 3, false},
		{"inactive", 4, 2, 3, false},
		{"at-watermark", 4, 2, 3, false},
		{"disabled", 4, 2, 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paths, cfg := setupTestEnv(t)
			cfg.EnableTrunk = false
			cfg.EnableSelfIteration = tc.name != "disabled"
			seedCompile(t, paths, cfg, "", func(tx *sql.Tx) {
				seedNotes(t, tx, cfg, tc.notes)
				seedRedirects(t, tx, tc.redirects)
				if tc.hits > 0 {
					seedFriction(t, tx, cfg, tc.hits)
				}
				switch tc.name {
				case "rejected":
					seedRejection(t, tx, "mech:retry", 7*86400000-2)
				case "cooldown-expired":
					seedRejection(t, tx, "mech:retry", 7*86400000)
				case "no-hit-since-proposal":
					seedRejection(t, tx, "mech:retry", 100)
					execSeed(t, tx, `UPDATE proposals SET status='approved',created_at=?,resolved_at=?`, compileNow-5, compileNow-1)
				case "inactive":
					execSeed(t, tx, `UPDATE event_notes SET retracted=1 WHERE id='n_20261205_1'`)
					execSeed(t, tx, `UPDATE episodes SET status='quarantined' WHERE session_key='codex:redirect-0'`)
					execSeed(t, tx, `UPDATE marks SET is_self_friction=0`)
				case "at-watermark":
					if err := store.SetMeta(t.Context(), tx, "last_iteration_at", fmt.Sprint(compileNow-5)); err != nil {
						t.Fatal(err)
					}
				}
			})
			gen := iterationGenerator(t, emptyIteration)
			for _, opts := range []compile.Options{
				{Stage0Only: true, Reader: newFakeSource(), Generator: gen, NowMs: compileNow},
				{DryRun: true, Reader: newFakeSource(), Generator: gen, NowMs: compileNow},
			} {
				res, err := compile.Run(t.Context(), paths, cfg, opts)
				if err != nil || len(gen.calls) != 0 || res.Stage2Triggered != (tc.want && opts.DryRun) {
					t.Fatalf("preview %+v calls=%d err=%v", res, len(gen.calls), err)
				}
			}
			res := runIteration(t, paths, cfg, gen, compileNow)
			if res.Stage2Triggered != tc.want || (len(gen.calls) == 1) != tc.want || res.NewRev != 1 || len(res.Warnings) != 0 {
				t.Fatalf("result %+v calls=%d", res, len(gen.calls))
			}
			next := runIteration(t, paths, cfg, gen, compileNow+1)
			if next.Stage2Triggered || next.SnapshotExported || len(gen.calls) > 1 {
				t.Fatalf("idle rerun %+v calls=%d", next, len(gen.calls))
			}
		})
	}
}

func checkStrictSchema(t *testing.T, schema map[string]any) {
	t.Helper()
	switch schema["type"] {
	case "array":
		checkStrictSchema(t, schema["items"].(map[string]any))
	case "object":
		props := schema["properties"].(map[string]any)
		required := schema["required"].([]any)
		if schema["additionalProperties"] != false || len(props) == 0 || len(required) != len(props) {
			t.Fatalf("non-strict object %+v", schema)
		}
		for key, field := range props {
			if !slices.Contains(required, any(key)) {
				t.Fatalf("optional property %q", key)
			}
			checkStrictSchema(t, field.(map[string]any))
		}
	case "string", "boolean", "number", "integer":
	default:
		t.Fatalf("missing type in %+v", schema)
	}
}

func TestStage2ThreeLoopsAndApproval(t *testing.T) {
	ctx := t.Context()
	paths, cfg := setupTestEnv(t)
	cfg.EnableTrunk = false
	cfg.Quotas.ThreadOpenMaxCount = 1
	seedCompile(t, paths, cfg, "fixed root", func(tx *sql.Tx) {
		seedNotes(t, tx, cfg, 5)
		seedFriction(t, tx, cfg, 3)
		seedRejection(t, tx, "cfg:old", 100)
		if err := store.SetMeta(ctx, tx, "last_iteration_at", fmt.Sprint(compileNow-104)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.InsertThread(ctx, tx, cfg, store.ThreadInput{
			ID: "th_old", Domain: "work", Curiosity: "will it work?", Expectation: "yes", FalsifyIf: "error", Heat: 0.4, OpenedAt: compileNow - 500,
			Anchors: []string{"legacy://archive#L1"},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpsertSlotRule(ctx, tx, cfg, store.SlotRuleInput{SlotKey: "pref:existing", Domain: "work", Category: "preference", Statement: "test rule", Premise: "original premise", AuthorityAnchor: "cli://desk@t1", DecidedAt: compileNow - 600}); err != nil {
			t.Fatal(err)
		}
	})
	gen := iterationGenerator(t, `{
	"thread_updates":[
		{"id":"th_old","status":"falsified","heat":0,"resolution_note":"new evidence","anchors":["note://n_20261205_1","legacy://archive#L1"]},
		{"id":"th_old","status":"open","heat":0.2,"resolution_note":"","anchors":["note://n_20261205_1"]}
	],
	"new_threads":[
		{"domain":"work","curiosity":"test","expectation":"yes","falsify_if":"","heat":0.5,"anchors":["note://n_20261205_1"]},
		{"domain":"work","curiosity":"follow up","expectation":"fewer retries","falsify_if":"more retries","heat":0.8,"anchors":["h8c://desk/codex:sample#id1"]},
		{"domain":"work","curiosity":"over quota","expectation":"yes","falsify_if":"no","heat":0.5,"anchors":["note://n_20261205_1"]}
	],
	"core_edits":[
		{"target_file":"root.md","new_content":"overwrite [note://n_20261205_1, note://n_20261201_5]","evidence_anchors":["note://n_20261205_1","note://n_20261201_5"]},
		{"target_file":"self.md","new_content":"# 观察\n- 先看证据 [note://n_20261205_1, note://n_20261201_5]","evidence_anchors":["note://n_20261205_1","note://n_20261201_5"]},
		{"target_file":"self.md","new_content":"another [note://n_20261205_1, note://n_20261201_5]","evidence_anchors":["note://n_20261205_1","note://n_20261201_5"]}
	],
	"mark_upgrades":[
		{"trigger_key":" MECH:Retry ","match_tokens":"retry, go","lesson":"separate retries","half_life_days":12,"is_self_friction":false,"anchors":["note://n_20261204_2"]}
	],
	"proposals":[
		{"domain":"work","kind":"rule_add","reason":"stable_pattern","target_key":"pref:review","summary":"review change","payload":{"category":"preference","scope_filter":"*","statement":"Review changes","premise":"for collaboration","retire_reason":"","target_surface":"","suggested_change":""},"anchors":["note://n_20261205_1","h8c://desk/codex:sample#id2"]}
	]
}`)
	res := runIteration(t, paths, cfg, gen, compileNow)
	if !res.Stage2Triggered || len(gen.calls) != 1 || res.Stage2ThreadsUpdated != 1 || res.Stage2ThreadsOpened != 1 || res.Stage2CoreEdits != 1 || res.Stage2MarksUpgraded != 1 || res.Stage2ProposalsCreated != 1 || res.Stage2ItemsStripped != 5 || res.NewRev != 2 || !res.SnapshotExported || len(res.Warnings) > 0 {
		t.Fatalf("result %+v\n%s", res, compileLog(t, paths))
	}
	req := gen.calls[0]
	if !strings.HasPrefix(req.System, llm.CompilerInternalSentinel+"\n") || !strings.HasPrefix(req.Prompt, llm.CompilerInternalSentinel+"\n") {
		t.Fatal("missing compiler sentinel")
	}
	var schema map[string]any
	if err := json.Unmarshal(req.JSONSchema, &schema); err != nil {
		t.Fatal(err)
	}
	checkStrictSchema(t, schema)
	for _, want := range []string{"self_edit_allowed: true", "counterpart_edit_allowed: true", "remaining_proposal_slots: 2", "fixed root", "th_old", "original premise", "mech:retry", "cfg:old", "note://n_20261205_1"} {
		if !strings.Contains(req.Prompt, want) {
			t.Fatalf("missing %q in %s", want, req.Prompt)
		}
	}
	before, prior, ok := strings.Cut(req.Prompt, "## PRIOR-DAY")
	if !ok || strings.Contains(before, "note://n_20261201_5") || !strings.Contains(prior, "note://n_20261201_5") {
		t.Fatalf("missing prior evidence: %s", req.Prompt)
	}
	if got := strings.Count(compileLog(t, paths), "stage2_item_stripped"); got != 5 {
		t.Fatalf("stripped log count %d", got)
	}
	reader := spine.NewReader(paths, cfg)
	defer reader.Close()
	st, err := reader.LoadState(ctx, compileNow)
	if err != nil || st.Rev != 2 || len(st.Proposals) != 2 || st.Proposals[0].Status != "pending" || st.CoreFiles["root.md"].Content != "fixed root" || st.CoreFiles["root.md"].UpdatedAt != compileNow-10000 || !strings.Contains(st.CoreFiles["self.md"].Content, "先看证据") || len(st.SlotRules) != 1 {
		t.Fatalf("snapshot %+v err=%v", st, err)
	}
	withWriter(t, paths, func(w *store.Writer) {
		db := w.DB()
		checkRow(t, db, `SELECT status,heat,resolution_note,resolved_at,updated_at,anchors_json FROM threads WHERE id='th_old'`, "falsified", "0", "new evidence", fmt.Sprint(compileNow), fmt.Sprint(compileNow), `["legacy://archive#L1","note://n_20261205_1"]`)
		checkRow(t, db, `SELECT count(*),curiosity FROM threads WHERE status='open'`, "1", "follow up")
		checkRow(t, db, `SELECT count(*),target_file,changed_lines,author_model FROM core_diffs`, "1", "self.md", "2", "test-compiler")
		checkRow(t, db, `SELECT trigger_key,match_tokens,lesson,half_life_days,is_self_friction,hit_count,last_hit_at,anchors_json FROM marks`,
			"mech:retry", "retry,go", "separate retries", "12", "0", "3", fmt.Sprint(compileNow-5), `["legacy://archive#L1","note://n_20261204_2"]`)
		checkRow(t, db, `SELECT v FROM meta WHERE k='last_iteration_at'`, fmt.Sprint(compileNow))
		checkRow(t, db, `SELECT v FROM meta WHERE k='rev'`, "2")
		checkRow(t, db, `SELECT payload_json FROM proposals WHERE status='pending'`, `{"category":"preference","scope_filter":"*","statement":"Review changes","premise":"for collaboration"}`)
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := store.ResolveProposal(ctx, tx, cfg, st.Proposals[0].ID, "approve", compileNow, "approved", "cli://desk@t2", compileNow+1); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		checkRow(t, db, `SELECT statement,premise,authority_anchor FROM slot_rules WHERE slot_key='pref:review'`, "Review changes", "for collaboration", "cli://desk@t2")
		checkRow(t, db, `SELECT status FROM proposals WHERE target_key='pref:review'`, "approved")
	})
}

func TestStage2ColdBootstrapWindow(t *testing.T) {
	paths, cfg := setupTestEnv(t)
	cfg.EnableTrunk = false
	var anchors []string
	for i := range 32 {
		anchors = append(anchors, fmt.Sprintf("h8c://desk/codex:sample#id%d", i+1))
	}
	seedCompile(t, paths, cfg, "", func(tx *sql.Tx) {
		// The newest 13 notes are explorations. The selection boundary ties on
		// sealed_at, and the selected notes span today and part of yesterday.
		for i := range 413 {
			occurred := compileNow - int64((412-i)/37)*86400000
			day := time.UnixMilli(occurred).UTC().Format("20060102")
			note := store.EventNoteInput{
				ID: fmt.Sprintf("n_%s_%03d", day, i), OccurredAt: occurred, SealedAt: compileNow - int64((414-i)/2),
				Scope: "repo:example/demo", Domain: "work", ActorKind: "human", Kind: "decision", StatusTag: "decided",
				Title: "review", Decision: strings.Repeat("evidence ", 18), AuthorityAnchor: anchors[0], Anchors: anchors,
			}
			if i >= 399 {
				note.Kind, note.StatusTag, note.AuthorityAnchor = "exploration", "implemented_unverified", ""
				if i == 399 {
					note.Kind = "pitfall"
				}
			}
			if _, err := store.InsertEventNote(t.Context(), tx, cfg, note); err != nil {
				t.Fatal(err)
			}
		}
		raw, err := json.Marshal(anchors)
		if err != nil {
			t.Fatal(err)
		}
		for i := range 64 {
			execSeed(t, tx, `INSERT INTO marks(trigger_key,match_tokens,valence,hit_count,lesson,is_self_friction,last_hit_at,anchors_json)
VALUES (?, 'retry', -0.5, 3, 'check retries', ?, ?, ?)`, fmt.Sprintf("mech:test-%02d", i), i == 0, compileNow-64+int64(i), string(raw))
		}
	})
	gen := iterationGenerator(t, emptyIteration)
	res := runIteration(t, paths, cfg, gen, compileNow)
	if !res.Stage2Triggered || len(gen.calls) != 1 || len(res.Warnings) != 0 {
		t.Fatalf("result %+v calls=%d", res, len(gen.calls))
	}
	prompt := gen.calls[0].Prompt
	t.Logf("iteration prompt: %d bytes", len(prompt))
	if len(prompt) >= 100*1024 {
		t.Errorf("prompt exceeds budget: %d bytes", len(prompt))
	}
	type entry struct {
		Anchor     string
		Anchors    []string
		Day        string `json:"day_local"`
		TriggerKey string `json:"trigger_key"`
	}
	section := func(name string) []entry {
		t.Helper()
		_, body, ok := strings.Cut(prompt, "## "+name+"\n")
		if !ok {
			t.Fatalf("missing %s", name)
		}
		line, _, _ := strings.Cut(body, "\n")
		var items []entry
		if err := json.Unmarshal([]byte(line), &items); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return items
	}
	notes := section("NEW EVENT_NOTES")
	prior := section("PRIOR-DAY EVENT_NOTES (reference only)")
	marks := section("MARKS")
	if len(notes) != 32 || len(prior) != 30 || len(marks) != 32 {
		t.Fatalf("new=%d prior=%d marks=%d", len(notes), len(prior), len(marks))
	}
	selected := make(map[string]bool)
	for i, n := range notes {
		if !strings.HasSuffix(n.Anchor, fmt.Sprintf("_%03d", 368+i)) || !slices.Equal(n.Anchors, anchors[:2]) {
			t.Fatalf("new note %d: %+v", i, n)
		}
		selected[n.Anchor] = true
	}
	today := time.UnixMilli(compileNow).UTC().Format(time.DateOnly)
	days := make(map[string]bool)
	for _, n := range prior {
		if n.Day == "" || n.Day >= today || selected[n.Anchor] || !strings.HasPrefix(n.Anchor, "note://") {
			t.Fatalf("invalid prior note: %+v", n)
		}
		days[n.Day] = true
	}
	if len(days) < 2 {
		t.Fatal("prior evidence crowded into a single day")
	}
	for i, m := range marks {
		want := 64 - i
		if i == 0 {
			want = 0 // The oldest mark is the only qualifying self-friction.
		}
		if m.TriggerKey != fmt.Sprintf("mech:test-%02d", want) || !slices.Equal(m.Anchors, anchors[:2]) {
			t.Fatalf("mark %d: %+v", i, m)
		}
	}
	withWriter(t, paths, func(w *store.Writer) {
		checkRow(t, w.DB(), `SELECT v FROM meta WHERE k='last_iteration_at'`, fmt.Sprint(compileNow))
		checkRow(t, w.DB(), `SELECT min(json_array_length(anchors_json)) FROM event_notes`, "32")
		checkRow(t, w.DB(), `SELECT min(json_array_length(anchors_json)) FROM marks`, "32")
	})
}

func TestStage2WatermarkBetweenExtractionAndGeneration(t *testing.T) {
	paths, cfg := setupTestEnv(t)
	cfg.EnableTrunk = false
	seedCompile(t, paths, cfg, "", func(tx *sql.Tx) { seedNotes(t, tx, cfg, 4) })
	fs := newFakeSource()
	addCandidate(fs, "codex:example", 2)
	var extracted, generating int64
	gen := &fakeGenerator{fn: func(req llm.Request) (llm.Response, error) {
		switch req.TaskName {
		case "extract_episode":
			time.Sleep(10 * time.Millisecond)
			extracted = time.Now().UnixMilli()
			return llm.Response{RawJSON: []byte(`{"notes":[],"rule_updates":[],"marks":[]}`)}, nil
		case "iterate_subject":
			generating = time.Now().UnixMilli()
			time.Sleep(10 * time.Millisecond)
			return llm.Response{RawJSON: []byte(emptyIteration)}, nil
		default:
			t.Fatalf("unexpected task %s", req.TaskName)
			return llm.Response{}, nil
		}
	}}
	res, err := compile.Run(t.Context(), paths, cfg, compile.Options{Reader: fs, Generator: gen, IgnoreQuietWindow: true})
	if err != nil || res.EpisodesCompiled != 1 || !res.Stage2Triggered || extracted == 0 {
		t.Fatalf("result %+v err=%v", res, err)
	}
	withWriter(t, paths, func(w *store.Writer) {
		var last int64
		if err := w.DB().QueryRow(`SELECT v FROM meta WHERE k='last_iteration_at'`).Scan(&last); err != nil {
			t.Fatal(err)
		}
		if last < extracted || last > generating {
			t.Fatalf("watermark %d outside [%d, %d]", last, extracted, generating)
		}
	})
}

func TestStage2BackoffStartsAtFailure(t *testing.T) {
	paths, cfg := setupTestEnv(t)
	cfg.EnableTrunk = false
	seedCompile(t, paths, cfg, "", func(tx *sql.Tx) { seedNotes(t, tx, cfg, 4) })
	var failedAt int64
	gen := &fakeGenerator{fn: func(req llm.Request) (llm.Response, error) {
		time.Sleep(10 * time.Millisecond)
		failedAt = time.Now().UnixMilli()
		return llm.Response{}, errors.New("generation timed out")
	}}
	res := runIteration(t, paths, cfg, gen, 0)
	start := res.Stage2BackoffUntil - (5 * time.Minute).Milliseconds()
	if res.Stage2FailStreak != 1 || failedAt == 0 || start < failedAt || start > time.Now().UnixMilli() {
		t.Fatalf("backoff started at %d, failure at %d, result %+v", start, failedAt, res)
	}
	withWriter(t, paths, func(w *store.Writer) {
		checkRow(t, w.DB(), `SELECT v FROM meta WHERE k='stage2_backoff_until'`, fmt.Sprint(res.Stage2BackoffUntil))
		checkRow(t, w.DB(), `SELECT v FROM meta WHERE k='last_iteration_at'`, "0")
	})
}

func TestStage2FailureBackoff(t *testing.T) {
	paths, cfg := setupTestEnv(t)
	cfg.EnableTrunk = false
	seedCompile(t, paths, cfg, "", func(tx *sql.Tx) { seedNotes(t, tx, cfg, 4) })
	now := compileNow
	for i, delay := range []int64{5, 15, 30, 60, 60} {
		gen := iterationGenerator(t, "{")
		if i == 0 {
			gen.fn = func(req llm.Request) (llm.Response, error) { return llm.Response{}, errors.New("HTTP 429") }
		}
		if i == 2 {
			gen = iterationGenerator(t, `{"core_edits":[]}`)
		}
		res := runIteration(t, paths, cfg, gen, now)
		until := now + delay*60000
		if !res.Stage2Triggered || len(gen.calls) != 1 || len(res.Warnings) != 1 || res.Stage2FailStreak != i+1 || res.Stage2BackoffUntil != until || res.NewRev != 1 || (i == 0 && !res.SnapshotExported) {
			t.Fatalf("failure step %d: %+v", i, res)
		}
		next := runIteration(t, paths, cfg, gen, until-1)
		if next.Stage2Triggered || len(gen.calls) != 1 || next.Stage2FailStreak != i+1 {
			t.Fatalf("backoff failed: %+v", next)
		}
		withWriter(t, paths, func(w *store.Writer) {
			checkRow(t, w.DB(), `SELECT v FROM meta WHERE k='last_iteration_at'`, "0")
			checkRow(t, w.DB(), `SELECT v FROM meta WHERE k='stage2_fail_streak'`, strconv.Itoa(i+1))
		})
		now = until
	}
	if strings.Count(compileLog(t, paths), "stage2_error") != 5 {
		t.Fatal(compileLog(t, paths))
	}
	res := runIteration(t, paths, cfg, iterationGenerator(t, emptyIteration), now)
	if !res.Stage2Triggered || res.Stage2BackoffUntil != 0 || res.Stage2FailStreak != 0 || res.NewRev != 1 {
		t.Fatalf("failed recovery: %+v", res)
	}
	withWriter(t, paths, func(w *store.Writer) {
		checkRow(t, w.DB(), `SELECT v FROM meta WHERE k='last_iteration_at'`, fmt.Sprint(now))
		checkRow(t, w.DB(), `SELECT sum(CAST(v AS INTEGER)) FROM meta WHERE k IN ('stage2_fail_streak','stage2_backoff_until')`, "0")
	})
}

func TestStage2CountsOnlyNewlyCompiledRedirects(t *testing.T) {
	paths, cfg := setupTestEnv(t)
	fs := newFakeSource()
	for _, key := range []string{"codex:first", "codex:second"} {
		addCandidate(fs, key, 2)
		fs.messages[key][1].Text = "不对，换个方案"
	}
	gen := &fakeGenerator{fn: func(req llm.Request) (llm.Response, error) {
		switch req.TaskName {
		case "extract_episode":
			return llm.Response{RawJSON: []byte(`{"notes":[],"rule_updates":[],"marks":[]}`)}, nil
		case "iterate_subject":
			return llm.Response{RawJSON: []byte(emptyIteration)}, nil
		default:
			t.Fatalf("unexpected task: %s", req.TaskName)
			return llm.Response{}, nil
		}
	}}
	opts := compile.Options{Reader: fs, Generator: gen, IgnoreQuietWindow: true, NowMs: compileNow}
	first, err := compile.Run(t.Context(), paths, cfg, opts)
	if err != nil || !first.Stage2Triggered || first.EpisodesCompiled != 2 || len(gen.calls) != 3 || gen.calls[2].TaskName != "iterate_subject" {
		t.Fatalf("first pass %+v calls=%d err=%v", first, len(gen.calls), err)
	}
	for i := range fs.candidates {
		fs.candidates[i].UpdatedAtMs = compileNow + 1
	}
	opts.NowMs = compileNow + 2
	second, err := compile.Run(t.Context(), paths, cfg, opts)
	if err != nil || second.Stage2Triggered || second.EpisodesScanned != 0 || len(gen.calls) != 3 {
		t.Fatalf("list metadata triggered a false collision %+v calls=%d err=%v", second, len(gen.calls), err)
	}
	withWriter(t, paths, func(w *store.Writer) {
		checkRow(t, w.DB(), `SELECT count(*),max(updated_at),min(last_msg_time) FROM episodes WHERE has_human_redirect=1`, "2", fmt.Sprint(compileNow), fmt.Sprint(compileNow+1))
	})
}

func TestStage2NonDeadlockAtFullThreadAndProposalQuotas(t *testing.T) {
	ctx := t.Context()
	paths, cfg := setupTestEnv(t)
	cfg.EnableTrunk = false
	cfg.Quotas.ThreadOpenMaxCount = 5
	cfg.Quotas.ProposalPendingMaxCount = 2

	seedCompile(t, paths, cfg, "fixed root", func(tx *sql.Tx) {
		seedNotes(t, tx, cfg, 5)
		// Fill all 5/5 open thread slots.
		for i := 1; i <= 5; i++ {
			if _, err := store.InsertThread(ctx, tx, cfg, store.ThreadInput{
				ID: fmt.Sprintf("th_full_%d", i), Domain: "work",
				Curiosity: fmt.Sprintf("hypothesis %d", i), Expectation: "holds", FalsifyIf: "counterexample",
				Heat: 0.5, OpenedAt: compileNow - int64(i)*1000, Anchors: []string{"legacy://archive#L1"},
			}); err != nil {
				t.Fatal(err)
			}
		}
		// Fill all 2/2 pending proposal slots.
		for i := 1; i <= 2; i++ {
			if _, err := store.InsertProposal(ctx, tx, cfg, store.ProposalInput{
				Domain: "work", Kind: "manual_tune", Reason: "stable_pattern",
				TargetKey: fmt.Sprintf("cfg:pending-%d", i), Summary: "pending item",
				Anchors: []string{"note://n_20261205_1"}, CreatedAt: compileNow - int64(i)*1000,
			}); err != nil {
				t.Fatal(err)
			}
		}
	})

	gen := &fakeGenerator{fn: func(req llm.Request) (llm.Response, error) {
		if req.TaskName != "iterate_subject" {
			t.Fatalf("unexpected task %s", req.TaskName)
		}
		if !strings.Contains(req.Prompt, "remaining_thread_slots: 0\nremaining_proposal_slots: 0") {
			t.Fatalf("expected 0 thread and proposal slots in prompt:\n%s", req.Prompt)
		}
		if !strings.Contains(req.System, "remaining_thread_slots == 0") {
			t.Fatalf("expected remaining_thread_slots rule in system prompt:\n%s", req.System)
		}
		body := `{
			"thread_updates":[
				{"id":"th_full_1","status":"falsified","heat":0,"resolution_note":"closed by new evidence","anchors":["note://n_20261205_1"]}
			],
			"new_threads":[
				{"domain":"work","curiosity":"replacement thread","expectation":"works","falsify_if":"breaks","heat":0.7,"anchors":["note://n_20261205_1"]}
			],
			"core_edits":[
				{"target_file":"self.md","new_content":"# 观察\n- 满额状态下仍持续检验结案 [note://n_20261205_1, note://n_20261204_2]","evidence_anchors":["note://n_20261205_1","note://n_20261204_2"]}
			],
			"mark_upgrades":[],
			"proposals":[]
		}`
		return llm.Response{RawJSON: []byte(body), ModelID: "stage2-model", InputTokens: 1250, OutputTokens: 310}, nil
	}}

	res := runIteration(t, paths, cfg, gen, compileNow)
	if !res.Stage2Triggered || len(gen.calls) != 1 || res.Stage2ThreadsUpdated != 1 || res.Stage2ThreadsOpened != 1 || res.Stage2CoreEdits != 1 || res.Stage2ItemsStripped != 0 {
		t.Fatalf("expected full-quota iteration to resolve thread and update self.md without deadlock, got %+v", res)
	}
	if res.LLMCalls != 1 || res.LLMInputTokens != 1250 || res.LLMOutputTokens != 310 {
		t.Fatalf("unexpected stage2 token accounting: %+v", res)
	}
	logContent := compileLog(t, paths)
	for _, want := range []string{`"event":"llm_usage"`, `"task":"iterate_subject"`, `"model":"stage2-model"`, `"input_tokens":1250`, `"output_tokens":310`} {
		if !strings.Contains(logContent, want) {
			t.Fatalf("compile log missing %q:\n%s", want, logContent)
		}
	}
	withWriter(t, paths, func(w *store.Writer) {
		checkRow(t, w.DB(), `SELECT status FROM threads WHERE id='th_full_1'`, "falsified")
		checkRow(t, w.DB(), `SELECT count(*) FROM threads WHERE status='open'`, "5")
		checkRow(t, w.DB(), `SELECT count(*) FROM core_files WHERE name='self.md' AND content LIKE '%满额状态下仍持续检验结案%'`, "1")
		checkRow(t, w.DB(), `SELECT v FROM meta WHERE k='last_iteration_at'`, fmt.Sprint(compileNow))
	})
}

func TestStage2SkipsOnlyWhenAllFiveExitsBlocked(t *testing.T) {
	ctx := t.Context()
	paths, cfg := setupTestEnv(t)
	cfg.EnableTrunk = false
	cfg.PersonaCore = false
	cfg.EnableMarks = false
	cfg.Quotas.ThreadOpenMaxCount = 0
	cfg.Quotas.ProposalPendingMaxCount = 0

	seedCompile(t, paths, cfg, "", func(tx *sql.Tx) {
		seedNotes(t, tx, cfg, 4)
	})

	gen := iterationGenerator(t, emptyIteration)
	res := runIteration(t, paths, cfg, gen, compileNow)
	if res.Stage2Triggered || len(gen.calls) != 0 {
		t.Fatalf("expected skip with 0 LLM calls when all 5 exits are blocked, got res=%+v calls=%d", res, len(gen.calls))
	}
	withWriter(t, paths, func(w *store.Writer) {
		checkRow(t, w.DB(), `SELECT COALESCE((SELECT v FROM meta WHERE k='last_iteration_at'),'0')`, "0")
	})
	if log := compileLog(t, paths); !strings.Contains(log, "stage2_skipped_no_writable_exit") {
		t.Fatalf("expected stage2_skipped_no_writable_exit log, got:\n%s", log)
	}

	// Opening even 1 existing open thread (with remaining_thread_slots == 0 and all other exits blocked)
	// MUST still run iterate_subject so open threads can be falsified/confirmed.
	cfg.Quotas.ThreadOpenMaxCount = 1
	withWriter(t, paths, func(w *store.Writer) {
		tx, err := w.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.InsertThread(ctx, tx, cfg, store.ThreadInput{
			ID: "th_only_exit", Domain: "work", Curiosity: "check", Expectation: "ok", FalsifyIf: "fail",
			Heat: 0.6, OpenedAt: compileNow - 1000, Anchors: []string{"legacy://archive#L1"},
		}); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	})
	res2 := runIteration(t, paths, cfg, gen, compileNow+1)
	if !res2.Stage2Triggered || len(gen.calls) != 1 {
		t.Fatalf("expected iterate_subject to run when openThreads>0 even at remaining_thread_slots==0, got res=%+v calls=%d", res2, len(gen.calls))
	}
}
