package compile_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/compile"
	"github.com/Hebi8/hebi8-spine/internal/llm"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/spinetest"
	"github.com/Hebi8/hebi8-spine/internal/store"
)

func TestTransientAbortPreservesCommittedPrefix(t *testing.T) {
	t.Parallel()
	env := newCompileEnv(t, spinetest.WithNowMs(compileNow-10000))
	env.Seed(func(tx *sql.Tx) { seedNotes(t, tx, env.Config, 4) })
	fs := spinetest.NewFakeSource()
	addQuickSession(fs, "codex:partial", 41)
	addQuickSession(fs, "codex:next", 1)
	gen := &spinetest.FakeGenerator{Fn: func(req llm.Request) (llm.Response, error) {
		if req.TaskName != "extract_episode" {
			t.Fatalf("unexpected task %s", req.TaskName)
		}
		if strings.Contains(req.Prompt, "#id41 ") {
			return llm.Response{}, errors.New("RESOURCE_EXHAUSTED 429")
		}
		return llm.Response{RawJSON: []byte(`{"notes":[{"title":"prefix","decision":"first","anchors":["h8c://desk/codex:partial#id1"]}],"rule_updates":[],"marks":[]}`)}, nil
	}}
	opts := compile.Options{Reader: fs, Generator: gen, NowMs: compileNow, IgnoreQuietWindow: true}
	res, err := compile.Run(t.Context(), env.Paths, env.Config, opts)
	if err != nil || !res.SnapshotExported || res.NotesInserted != 1 || res.EpisodesRetry != 0 || res.EpisodesQuarantine != 0 || len(res.Warnings) != 1 || len(gen.Calls) != 2 || fs.CountLoads("codex:next") != 0 {
		t.Fatalf("result %+v, calls=%d, err %v", res, len(gen.Calls), err)
	}
	if log := compileLog(t, env.Paths); strings.Count(log, "llm_transient_abort") != 1 || strings.Contains(log, "episode_retry_pending") {
		t.Fatal(log)
	}
	if _, err := os.Stat(env.Paths.SourceWatermarksFile()); !os.IsNotExist(err) {
		t.Fatalf("advanced partial session watermark: %v", err)
	}
	env.WithWriter(func(w *store.Writer) {
		checkRow(t, w.DB(), `SELECT COUNT(*), max(last_seq), sum(retry_count) FROM episodes`, "1", "39", "0")
	})
	env.Config.EnableTrunk = false
	env.Config.EnableSelfIteration = false
	gen.Fn = func(req llm.Request) (llm.Response, error) {
		return llm.Response{RawJSON: []byte(`{"notes":[],"rule_updates":[],"marks":[]}`)}, nil
	}
	res, err = compile.Run(t.Context(), env.Paths, env.Config, opts)
	if err != nil || res.EpisodesCompiled != 2 || len(gen.Calls) != 4 || !strings.Contains(gen.Calls[2].Prompt, "#id41 ") || strings.Contains(gen.Calls[2].Prompt, "codex:partial#id1 ") {
		t.Fatalf("did not resume suffix: %+v err=%v", res, err)
	}
}

func TestTransientDoesNotPoisonRetryPending(t *testing.T) {
	t.Parallel()
	env := newCompileEnv(t)
	fs := spinetest.NewFakeSource()
	addQuickSession(fs, "codex:retry", 1)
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
		gen := &spinetest.FakeGenerator{Fn: func(llm.Request) (llm.Response, error) { return llm.Response{RawJSON: []byte(step.body)}, step.err }}
		res, err := compile.Run(t.Context(), env.Paths, env.Config, compile.Options{NowMs: compileNow + int64(i), Reader: fs, Generator: gen, IgnoreQuietWindow: true})
		if err != nil || len(gen.Calls) != 1 || (step.err != nil && (res.EpisodesRetry != 0 || res.EpisodesQuarantine != 0 || len(res.Warnings) != 1)) {
			t.Fatalf("step %d: %+v %v", i, res, err)
		}
		env.WithWriter(func(w *store.Writer) {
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
	t.Parallel()
	for _, level := range []int{0, 1, 2} {
		t.Run(fmt.Sprint(level), func(t *testing.T) {
			t.Parallel()
			env := newCompileEnv(t, spinetest.WithNowMs(compileNow-10000))
			env.Seed(func(tx *sql.Tx) { seedNotes(t, tx, env.Config, 4) })
			failed := false
			gen := &spinetest.FakeGenerator{Fn: func(req llm.Request) (llm.Response, error) {
				if failed || req.TaskName != "fold_trunk" {
					t.Fatalf("unexpected follow-up task %q after failed=%v", req.TaskName, failed)
				}
				if strings.Contains(req.Prompt, fmt.Sprintf("FOLD_TRUNK (L%d", level)) {
					failed = true
					return llm.Response{}, errors.New("503 service unavailable")
				}
				return llm.Response{RawJSON: []byte(`{"nodes":[{"summary_text":"fold","anchors":[],"covered_ids":[]}]}`)}, nil
			}}
			res, err := compile.Run(t.Context(), env.Paths, env.Config, compile.Options{NowMs: compileNow + 120*86400000, Reader: spinetest.NewFakeSource(), Generator: gen})
			if err != nil || !failed || len(res.Warnings) != 1 || (level > 0 && (res.TrunkL0Folded != 4 || !res.SnapshotExported)) {
				t.Fatalf("result %+v %v", res, err)
			}
			if log := compileLog(t, env.Paths); strings.Count(log, "fold_trunk_transient_abort") != 1 || strings.Contains(log, "fold_trunk_error") {
				t.Fatal(log)
			}
		})
	}
}

func TestModelAbortStillPublishesStage0(t *testing.T) {
	t.Parallel()
	for _, task := range []string{"extract_episode", "fold_trunk", "iterate_subject"} {
		t.Run(task, func(t *testing.T) {
			t.Parallel()
			env := newCompileEnv(t, spinetest.WithNowMs(compileNow-10000))
			env.Config.EnableTrunk = task != "iterate_subject"
			env.Seed(func(tx *sql.Tx) { seedNotes(t, tx, env.Config, 4) })
			fs := spinetest.NewFakeSource()
			if task == "extract_episode" {
				addQuickSession(fs, "codex:quota", 1)
			}
			payload, err := outbox.MarshalPayload(outbox.RulePayload{
				SlotKey: "pref:keep", Domain: "work", Category: "preference", ScopeFilter: "*",
				Statement: "keep", AuthorityAnchor: "cli://desk@t1", DecidedAt: compileNow - 1,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := outbox.Append(env.Paths.OutboxLock(), env.Paths.OutboxFile(), outbox.Op{
				V: 1, OpID: "op_stage0_keep", Kind: outbox.KindRule, Origin: outbox.OriginCLI,
				NodeID: "desk", CreatedAt: compileNow - 1, Payload: payload,
			}, true); err != nil {
				t.Fatal(err)
			}
			gen := &spinetest.FakeGenerator{Fn: func(req llm.Request) (llm.Response, error) {
				if req.TaskName != task {
					t.Fatalf("unexpected task %s", req.TaskName)
				}
				return llm.Response{}, errors.New("HTTP 429")
			}}
			res, err := compile.Run(t.Context(), env.Paths, env.Config, compile.Options{Reader: fs, Generator: gen, IgnoreQuietWindow: true, NowMs: compileNow})
			if err != nil || res.Stage0Applied != 1 || !res.SnapshotExported || len(gen.Calls) != 1 || len(res.Warnings) != 1 || res.Stage2Triggered != (task == "iterate_subject") {
				t.Fatalf("abort %+v err=%v", res, err)
			}
			if ops, err := outbox.ReadAll(env.Paths.OutboxFile()); err != nil || len(ops) != 0 {
				t.Fatalf("outbox len=%d err=%v", len(ops), err)
			}
			st, err := env.Reader().LoadState(t.Context(), compileNow)
			if err != nil || st.Rev != res.NewRev || len(st.SlotRules) != 1 || st.SlotRules[0].SlotKey != "pref:keep" {
				t.Fatalf("snapshot %+v err=%v", st, err)
			}
		})
	}
}
