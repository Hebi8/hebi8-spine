package compile_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/compile"
	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/llm"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/source"
	"github.com/Hebi8/hebi8-spine/internal/store"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

const compileNow = int64(1796550000000)

func withWriter(t *testing.T, paths config.Paths, fn func(*store.Writer)) {
	t.Helper()
	w, err := store.OpenWriter(t.Context(), paths)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	fn(w)
}

func seedCompile(t *testing.T, paths config.Paths, cfg *config.Config, root string, fn func(*sql.Tx)) {
	t.Helper()
	withWriter(t, paths, func(w *store.Writer) {
		if err := w.Init(t.Context(), cfg, root, compileNow-10000); err != nil {
			t.Fatal(err)
		}
		tx, err := w.DB().BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		fn(tx)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	})
}

func seedNotes(t *testing.T, tx *sql.Tx, cfg *config.Config, count int) {
	t.Helper()
	for i := 0; i < count; i++ {
		occurred := compileNow - int64(i+1)*86400000
		day := time.UnixMilli(occurred).UTC().Format("20060102")
		anchor := fmt.Sprintf("h8c://desk/codex:sample#id%d", i+1)
		_, err := store.InsertEventNote(t.Context(), tx, cfg, store.EventNoteInput{
			ID: fmt.Sprintf("n_%s_%d", day, i+1), OccurredAt: occurred, SealedAt: compileNow - 100 - int64(i),
			Scope: "repo:example/demo", Domain: "work", ActorKind: "human", Kind: "decision", StatusTag: "decided",
			Title: "test", Decision: "decision", AuthorityAnchor: anchor, Anchors: []string{anchor},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func compileLog(t *testing.T, paths config.Paths) string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(paths.LogsDir(), "compile-*.jsonl"))
	if err != nil || len(files) != 1 {
		t.Fatalf("log files: %v, err %v", files, err)
	}
	b, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func addCandidate(fs *fakeSource, key string, count int) {
	fs.candidates = append(fs.candidates, source.SessionCandidate{Ref: source.SessionRef{NodeID: "n01", NodeName: "desk", SessionKey: key}, UpdatedAtMs: compileNow - 100, MessageCount: int64(count)})
	for i := range count {
		fs.messages[key] = append(fs.messages[key], source.RawMessage{
			ID: int64(i + 1), Seq: int64(i), Time: compileNow - 100, Role: "user", Text: "好",
			Anchor: fmt.Sprintf("h8c://desk/%s#id%d", key, i+1),
		})
	}
}

func TestTransientAbortPreservesCommittedPrefix(t *testing.T) {
	paths, cfg := setupTestEnv(t)
	seedCompile(t, paths, cfg, "", func(tx *sql.Tx) { seedNotes(t, tx, cfg, 4) })
	fs := newFakeSource()
	addCandidate(fs, "codex:partial", 41)
	addCandidate(fs, "codex:next", 1)
	gen := &fakeGenerator{fn: func(req llm.Request) (llm.Response, error) {
		if req.TaskName != "extract_episode" {
			t.Fatalf("unexpected task %s", req.TaskName)
		}
		if strings.Contains(req.Prompt, "#id41 ") {
			return llm.Response{}, errors.New("RESOURCE_EXHAUSTED 429")
		}
		return llm.Response{RawJSON: []byte(`{"notes":[{"title":"prefix","decision":"first","anchors":["h8c://desk/codex:partial#id1"]}],"rule_updates":[],"marks":[]}`)}, nil
	}}
	opts := compile.Options{Reader: fs, Generator: gen, NowMs: compileNow, IgnoreQuietWindow: true}
	res, err := compile.Run(t.Context(), paths, cfg, opts)
	if err != nil || !res.SnapshotExported || res.NotesInserted != 1 || res.EpisodesRetry != 0 || res.EpisodesQuarantine != 0 || len(res.Warnings) != 1 || len(gen.calls) != 2 || fs.countLoads("codex:next") != 0 {
		t.Fatalf("result %+v, calls=%d, err %v", res, len(gen.calls), err)
	}
	if log := compileLog(t, paths); strings.Count(log, "llm_transient_abort") != 1 || strings.Contains(log, "episode_retry_pending") {
		t.Fatal(log)
	}
	if _, err := os.Stat(paths.SourceWatermarksFile()); !os.IsNotExist(err) {
		t.Fatalf("advanced partial session watermark: %v", err)
	}
	withWriter(t, paths, func(w *store.Writer) {
		var count, last, retries int
		if err := w.DB().QueryRow("SELECT COUNT(*), max(last_seq), sum(retry_count) FROM episodes").Scan(&count, &last, &retries); err != nil || count != 1 || last != 39 || retries != 0 {
			t.Fatalf("partial ledger %d %d %d, err %v", count, last, retries, err)
		}
	})
	cfg.EnableTrunk = false
	cfg.EnableSelfIteration = false
	gen.fn = func(req llm.Request) (llm.Response, error) {
		return llm.Response{RawJSON: []byte(`{"notes":[],"rule_updates":[],"marks":[]}`)}, nil
	}
	res, err = compile.Run(t.Context(), paths, cfg, opts)
	if err != nil || res.EpisodesCompiled != 2 || len(gen.calls) != 4 || !strings.Contains(gen.calls[2].Prompt, "#id41 ") || strings.Contains(gen.calls[2].Prompt, "codex:partial#id1 ") {
		t.Fatalf("did not resume suffix: %+v err=%v", res, err)
	}
}

func TestTransientDoesNotPoisonRetryPending(t *testing.T) {
	paths, cfg := setupTestEnv(t)
	fs := newFakeSource()
	addCandidate(fs, "codex:retry", 1)
	for i, step := range []struct {
		body    string
		err     error
		retries int
	}{
		{"", context.DeadlineExceeded, 0},
		{"{", nil, 1},
		{"", errors.New("llm exec command failed: RESOURCE_EXHAUSTED"), 1},
		{`{"notes":[],"marks":[]}`, nil, 2},
		{"", errors.New("429 too many requests"), 2},
		{"{", nil, 3},
	} {
		gen := &fakeGenerator{fn: func(llm.Request) (llm.Response, error) { return llm.Response{RawJSON: []byte(step.body)}, step.err }}
		res, err := compile.Run(t.Context(), paths, cfg, compile.Options{NowMs: compileNow + int64(i), Reader: fs, Generator: gen, IgnoreQuietWindow: true})
		if err != nil || len(gen.calls) != 1 || (step.err != nil && (res.EpisodesRetry != 0 || res.EpisodesQuarantine != 0 || len(res.Warnings) != 1)) {
			t.Fatalf("step %d: %+v %v", i, res, err)
		}
		withWriter(t, paths, func(w *store.Writer) {
			var status string
			var retry int
			err := w.DB().QueryRow("SELECT status,retry_count FROM episodes").Scan(&status, &retry)
			if step.retries == 0 && errors.Is(err, sql.ErrNoRows) {
				return
			}
			if err != nil || step.retries == 0 || retry != step.retries || (retry == 3) != (status == "quarantined") {
				t.Fatalf("step %d: status=%s retry=%d, err=%v", i, status, retry, err)
			}
		})
	}
}

func TestFoldTransientAbortAtEveryLevel(t *testing.T) {
	for _, level := range []int{0, 1, 2} {
		t.Run(fmt.Sprint(level), func(t *testing.T) {
			paths, cfg := setupTestEnv(t)
			seedCompile(t, paths, cfg, "", func(tx *sql.Tx) { seedNotes(t, tx, cfg, 4) })
			failed := false
			gen := &fakeGenerator{fn: func(req llm.Request) (llm.Response, error) {
				if failed || req.TaskName != "fold_trunk" {
					t.Fatalf("unexpected follow-up task %q after failed=%v", req.TaskName, failed)
				}
				if strings.Contains(req.Prompt, fmt.Sprintf("FOLD_TRUNK (L%d", level)) {
					failed = true
					return llm.Response{}, errors.New("503 service unavailable")
				}
				return llm.Response{RawJSON: []byte(`{"nodes":[{"summary_text":"fold","anchors":[],"covered_ids":[]}]}`)}, nil
			}}
			res, err := compile.Run(t.Context(), paths, cfg, compile.Options{NowMs: compileNow + 120*86400000, Reader: newFakeSource(), Generator: gen})
			if err != nil || !failed || len(res.Warnings) != 1 || (level > 0 && (res.TrunkL0Folded != 4 || !res.SnapshotExported)) {
				t.Fatalf("result %+v %v", res, err)
			}
			if log := compileLog(t, paths); strings.Count(log, "fold_trunk_transient_abort") != 1 || strings.Contains(log, "fold_trunk_error") {
				t.Fatal(log)
			}
		})
	}
}

func TestModelAbortStillPublishesStage0(t *testing.T) {
	for _, task := range []string{"extract_episode", "fold_trunk", "iterate_subject"} {
		t.Run(task, func(t *testing.T) {
			paths, cfg := setupTestEnv(t)
			cfg.EnableTrunk = task != "iterate_subject"
			seedCompile(t, paths, cfg, "", func(tx *sql.Tx) { seedNotes(t, tx, cfg, 4) })
			fs := newFakeSource()
			if task == "extract_episode" {
				addCandidate(fs, "codex:quota", 1)
			}
			payload, err := outbox.MarshalPayload(outbox.RulePayload{
				SlotKey: "pref:keep", Domain: "work", Category: "preference", ScopeFilter: "*",
				Statement: "keep", AuthorityAnchor: "cli://desk@t1", DecidedAt: compileNow - 1,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := outbox.Append(paths.OutboxLock(), paths.OutboxFile(), outbox.Op{
				V: 1, OpID: "op_stage0_keep", Kind: outbox.KindRule, Origin: outbox.OriginCLI,
				NodeID: "desk", CreatedAt: compileNow - 1, Payload: payload,
			}, true); err != nil {
				t.Fatal(err)
			}
			gen := &fakeGenerator{fn: func(req llm.Request) (llm.Response, error) {
				if req.TaskName != task {
					t.Fatalf("unexpected task %s", req.TaskName)
				}
				return llm.Response{}, errors.New("HTTP 429")
			}}
			res, err := compile.Run(t.Context(), paths, cfg, compile.Options{Reader: fs, Generator: gen, IgnoreQuietWindow: true, NowMs: compileNow})
			if err != nil || res.Stage0Applied != 1 || !res.SnapshotExported || len(gen.calls) != 1 || len(res.Warnings) != 1 || res.Stage2Triggered != (task == "iterate_subject") {
				t.Fatalf("abort %+v err=%v", res, err)
			}
			if ops, err := outbox.ReadAll(paths.OutboxFile()); err != nil || len(ops) != 0 {
				t.Fatalf("outbox len=%d err=%v", len(ops), err)
			}
			r := spine.NewReader(paths, cfg)
			defer r.Close()
			st, err := r.LoadState(t.Context(), compileNow)
			if err != nil || st.Rev != res.NewRev || len(st.SlotRules) != 1 || st.SlotRules[0].SlotKey != "pref:keep" {
				t.Fatalf("snapshot %+v err=%v", st, err)
			}
		})
	}
}
