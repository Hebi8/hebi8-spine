package compile_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/compile"
	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/llm"
	"github.com/Hebi8/hebi8-spine/internal/source"
	"github.com/Hebi8/hebi8-spine/internal/spinetest"
	"github.com/Hebi8/hebi8-spine/internal/store"
)

func TestWebRevisionWithoutNewMessages(t *testing.T) {
	t.Parallel()
	env := newCompileEnv(t)
	const now int64 = 1796400000000
	const key = "jsonl:chatgpt/main/thread.jsonl"
	fs := spinetest.NewFakeSource()
	fs.ID = "jsonl"
	fs.Messages[key] = []source.RawMessage{{ID: 1, Seq: 0, Role: "user", Text: "看看", Time: now - 3600000}}
	web := &source.WebLens{Scope: "workspace:general", Domain: "work"}
	fs.Candidates = []source.SessionCandidate{{Ref: source.SessionRef{NodeID: "local", SessionKey: key}, MessageCount: 1, UpdatedAtMs: now - 3600000, Web: web}}
	for i, rev := range []int64{10, 11, 11} {
		web.Revision = rev
		fs.RevByKey[key] = rev
		if _, err := compile.Run(t.Context(), env.Paths, env.Config, compile.Options{Reader: fs, Generator: &spinetest.FakeGenerator{}, NowMs: now}); err != nil {
			t.Fatal(err)
		}
		if got := fs.CountLoads(key); got != min(i+1, 2) {
			t.Fatalf("run %d: loaded %d times", i+1, got)
		}
	}
}

func TestWebChatIncrementalCompile(t *testing.T) {
	t.Parallel()
	env := newCompileEnv(t)
	const now int64 = 1796400000000
	const key = "webchat:chatgpt:thread"
	const anchor = "h8c://desk/webchat:chatgpt:thread#id1"
	env.Config.WebAccounts = []config.WebAccount{{Provider: "chatgpt", AccountKey: "main", Scope: "craft:drawing", Domain: "work"}}

	var mu sync.Mutex
	rev := int64(1)
	updatedMs := now - 3600000
	msgs := []map[string]any{
		{"id": 1, "seq": 0, "role": "user", "text": "<spine_context>\n旧项目已经决定了。\n</spine_context>\n\n先试试看，最后决定了，保留这份草稿。", "time": now - 3600000},
		{"id": 2, "seq": 1, "role": "assistant", "text": "draft", "time": now - 3590000},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		u := time.UnixMilli(updatedMs).UTC().Format(time.RFC3339)
		n := len(msgs)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"sessions": []map[string]any{
			{
				"node_id": "n1", "node": "desk", "key": key, "app": "chatgpt",
				"project": "workspace:general", "project_path": "main",
				"updated_at": u, "created_at": u, "messages": n,
			},
			{
				"node_id": "n1", "node": "desk", "key": "cli:unavailable",
				"updated_at": u, "created_at": u, "messages": 1,
			},
		}})
	})
	mux.HandleFunc("/v1/sessions/messages", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("key") != key {
			http.Error(w, "gone", http.StatusServiceUnavailable)
			return
		}
		mu.Lock()
		curRev := rev
		u := time.UnixMilli(updatedMs).UTC().Format(time.RFC3339)
		cp := append([]map[string]any(nil), msgs...)
		mu.Unlock()
		after := r.URL.Query().Get("after")
		filtered := cp
		if after != "" && after != "0" {
			filtered = nil
			for _, m := range cp {
				if fmt.Sprint(m["id"]) > after {
					filtered = append(filtered, m)
				}
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"rev":      curRev,
			"session":  map[string]any{"node_id": "n1", "node": "desk", "key": key, "app": "chatgpt", "project": "workspace:general", "project_path": "main", "updated_at": u, "messages": len(cp)},
			"messages": filtered,
			"next":     0,
		})
	})
	mux.HandleFunc("/v1/sessions/purged", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"sessions": []map[string]any{
			{"node_id": "n1", "node": "desk", "key": "cli:purged", "purged": true},
		}})
	})

	sock := spinetest.ListenUnixHTTP(t, mux)
	reader := source.NewH8CReader(sock)

	count := 0
	gen := &spinetest.FakeGenerator{Fn: func(req llm.Request) (llm.Response, error) {
		if req.TaskName == "fold_trunk" {
			return llm.Response{RawJSON: []byte(`{"nodes":[{"summary_text":"保存草稿"}]}`)}, nil
		}
		count++
		if req.TaskName != "extract_episode" || strings.Contains(req.Prompt, "旧项目") || !strings.Contains(req.Prompt, "allowed_domains: [work]") || !strings.Contains(req.Prompt, "role=user author_kind=human") || !strings.Contains(req.Prompt, anchor) {
			t.Fatalf("unexpected %s prompt: %s", req.TaskName, req.Prompt)
		}
		if count == 2 && !strings.Contains(req.Prompt, "amended") {
			t.Fatal("edit missing")
		}
		data := fmt.Sprintf(`{"rule_updates":[],"marks":[],"notes":[{"title":"Draft %d","decision":"保存草稿","domain":"life","status_tag":"decided","authority_anchor":%q,"human_quote":"最后决定了，保留这份草稿。"}]}`, count, anchor)
		return llm.Response{RawJSON: []byte(data)}, nil
	}}
	run := func() compile.Result {
		t.Helper()
		res, err := compile.Run(t.Context(), env.Paths, env.Config, compile.Options{Reader: reader, Generator: gen, NowMs: now})
		if err != nil || res.EpisodesRetry != 0 {
			t.Fatal(res, err)
		}
		return res
	}

	if res := run(); res.EpisodesCompiled != 1 || res.ForgottenRedacted != 1 || res.NotesInserted != 1 || res.TrunkL0Folded != 1 {
		t.Fatal(res)
	}
	if res := run(); res.EpisodesScanned != 0 || res.ForgottenRedacted != 0 {
		t.Fatal(res)
	}

	// Amend assistant turn in place -> prefix rewrite triggers re-extract and retracts Draft 1.
	mu.Lock()
	rev = 2
	updatedMs = now - 3500000
	msgs[1]["text"] = "amended"
	mu.Unlock()
	if res := run(); res.NotesInserted != 1 || count != 2 {
		t.Fatal(res)
	}
	st, err := env.Reader().LoadState(t.Context(), now)
	if err != nil || len(st.EventNotes) != 2 {
		t.Fatal(st, err)
	}
	active := 0
	for _, n := range st.EventNotes {
		if n.Retracted {
			continue
		}
		active++
		if n.Title != "Draft 2" || n.Domain != "work" || n.Scope != "craft:drawing" || n.ActorKind != "human" || n.StatusTag != "decided" || n.AuthorityAnchor != anchor || n.HumanQuote != "最后决定了，保留这份草稿。" {
			t.Fatal(n)
		}
	}
	if active != 1 {
		t.Fatal(st.EventNotes)
	}

	// Switch to archive_only: new turn is skipped before Stage 1 compilation.
	env.Config.WebAccounts[0].CompilePolicy = "archive_only"
	mu.Lock()
	rev = 3
	updatedMs = now - 3400000
	msgs = append(msgs, map[string]any{"id": 3, "seq": 2, "role": "user", "text": "决定了，换个方向。", "time": now - 3400000})
	mu.Unlock()
	if res := run(); res.EpisodesScanned != 0 || count != 2 {
		t.Fatal(res)
	}

	// Switch back to compile with silent turn -> scanned & skipped without calling LLM.
	env.Config.WebAccounts[0].CompilePolicy = "compile"
	mu.Lock()
	rev = 4
	updatedMs = now - 3300000
	msgs[2]["text"] = "看看"
	mu.Unlock()
	if res := run(); res.EpisodesScanned != 1 || res.EpisodesSkipped != 1 || count != 2 {
		t.Fatal(res)
	}
}

func TestH8CWebChatArchiveOnlyAndIncremental(t *testing.T) {
	t.Parallel()
	env := newCompileEnv(t)
	const now int64 = 1796400000000
	updated := time.UnixMilli(now - 3600000).UTC().Format(time.RFC3339)
	sess := map[string]any{
		"node_id": "n1", "node": "desk", "key": "webchat:gemini:c_h8c", "app": "gemini",
		"project": "workspace:general", "project_path": "u0",
		"updated_at": updated, "created_at": updated, "messages": 1,
	}
	var loadCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"sessions": []map[string]any{sess}})
	})
	mux.HandleFunc("/v1/sessions/messages", func(w http.ResponseWriter, r *http.Request) {
		loadCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"rev":     1,
			"session": sess,
			"messages": []map[string]any{
				{"id": 1, "seq": 0, "role": "user", "text": "看看", "time": now - 3600000},
			},
			"next": 0,
		})
	})
	mux.HandleFunc("/v1/sessions/purged", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"sessions": []any{}})
	})
	sock := spinetest.ListenUnixHTTP(t, mux)
	reader := source.NewH8CReader(sock)

	// (a) archive_only: visible in ScanCandidates for Stage 0, skipped before LoadMessages / Stage 1 episodes.
	env.Config.WebAccounts = []config.WebAccount{
		{Provider: "gemini", AccountKey: "u0", Domain: "work", Scope: "workspace:general", CompilePolicy: "archive_only"},
	}
	cands, err := reader.WithWebRoutes(env.Config).ScanCandidates(t.Context(), 0)
	if err != nil || len(cands) != 1 || cands[0].Web == nil || !cands[0].Web.ArchiveOnly {
		t.Fatalf("expected 1 archive_only candidate, got %+v err=%v", cands, err)
	}
	res, err := compile.Run(t.Context(), env.Paths, env.Config, compile.Options{Reader: reader, Generator: &spinetest.FakeGenerator{}, NowMs: now})
	if err != nil || res.EpisodesScanned != 0 || res.EpisodesCompiled != 0 || loadCalls.Load() != 0 {
		t.Fatalf("archive_only run: res=%+v loads=%d err=%v", res, loadCalls.Load(), err)
	}

	// (b) compile: run 1 loads once and settles watermark; run 2 makes 0 redundant LoadMessages calls.
	env.Config.WebAccounts[0].CompilePolicy = "compile"
	res, err = compile.Run(t.Context(), env.Paths, env.Config, compile.Options{Reader: reader, Generator: &spinetest.FakeGenerator{}, NowMs: now})
	if err != nil || res.EpisodesScanned != 1 || loadCalls.Load() != 1 {
		t.Fatalf("compile run 1: res=%+v loads=%d err=%v", res, loadCalls.Load(), err)
	}
	res, err = compile.Run(t.Context(), env.Paths, env.Config, compile.Options{Reader: reader, Generator: &spinetest.FakeGenerator{}, NowMs: now})
	if err != nil || res.EpisodesScanned != 0 || loadCalls.Load() != 1 {
		t.Fatalf("compile run 2: res=%+v loads=%d err=%v", res, loadCalls.Load(), err)
	}
}

func TestWebChatUnpinnedDomainRoutesByContent(t *testing.T) {
	t.Parallel()
	env := newCompileEnv(t)
	env.Config.EnableTrunk = false
	const now int64 = 1796400000000
	const key = "webchat:chatgpt:general-thread"
	const anchor = "h8c://desk/webchat:chatgpt:general-thread#id1"
	env.Config.WebAccounts = []config.WebAccount{{Provider: "chatgpt", AccountKey: "general", Scope: "workspace:general", Domain: ""}}

	updated := time.UnixMilli(now - 3600000).UTC().Format(time.RFC3339)
	sess := map[string]any{
		"node_id": "n1", "node": "desk", "key": key, "app": "chatgpt",
		"project": "workspace:general", "project_path": "general",
		"updated_at": updated, "created_at": updated, "messages": 2,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"sessions": []map[string]any{sess}})
	})
	mux.HandleFunc("/v1/sessions/messages", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"rev":     1,
			"session": sess,
			"messages": []map[string]any{
				{"id": 1, "seq": 0, "role": "user", "text": "今天定下来把服务器监控迁移到新的开源方案，顺便买两箱矿泉水。", "time": now - 3600000},
				{"id": 2, "seq": 1, "role": "assistant", "text": "好的，已记录。", "time": now - 3590000},
			},
			"next": 0,
		})
	})
	mux.HandleFunc("/v1/sessions/purged", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"sessions": []any{}})
	})
	sock := spinetest.ListenUnixHTTP(t, mux)
	reader := source.NewH8CReader(sock)

	gen := &spinetest.FakeGenerator{Fn: func(req llm.Request) (llm.Response, error) {
		if req.TaskName != "extract_episode" {
			t.Fatalf("unexpected task %s", req.TaskName)
		}
		if !strings.Contains(req.Prompt, "domain: life\nallowed_domains: [work life]") {
			t.Fatalf("expected fallback domain life with allowed_domains [work life], got prompt:\n%s", req.Prompt)
		}
		body := fmt.Sprintf(`{"rule_updates":[],"marks":[],"notes":[
			{"title":"监控迁移","decision":"迁移服务器监控到新开源方案","domain":"work","status_tag":"decided","authority_anchor":%q,"human_quote":"把服务器监控迁移到新的开源方案"},
			{"title":"未知域回退","decision":"买两箱矿泉水","domain":"unknown_domain","status_tag":"decided","authority_anchor":%q,"human_quote":"顺便买两箱矿泉水"}
		]}`, anchor, anchor)
		return llm.Response{RawJSON: []byte(body), ModelID: "test-model"}, nil
	}}

	res, err := compile.Run(t.Context(), env.Paths, env.Config, compile.Options{Reader: reader, Generator: gen, NowMs: now})
	if err != nil || res.EpisodesCompiled != 1 || res.NotesInserted != 2 {
		t.Fatalf("compile failed: res=%+v err=%v", res, err)
	}
	st, err := env.Reader().LoadState(t.Context(), now)
	if err != nil || len(st.EventNotes) != 2 {
		t.Fatalf("state=%+v err=%v", st, err)
	}
	byTitle := map[string]string{}
	for _, n := range st.EventNotes {
		byTitle[n.Title] = n.Domain
	}
	if byTitle["监控迁移"] != "work" {
		t.Fatalf("expected work note to preserve domain='work', got %q", byTitle["监控迁移"])
	}
	if byTitle["未知域回退"] != "life" {
		t.Fatalf("expected unknown domain to fall back to session default 'life', got %q", byTitle["未知域回退"])
	}
}

func TestWebChatBackfillTailRewriteRetractsStaleNote(t *testing.T) {
	t.Parallel()
	env := newCompileEnv(t)
	env.Config.EnableTrunk = false
	env.Config.EnableSelfIteration = false
	const now int64 = 1796500000000
	const key = "webchat:chatgpt:backfill"
	const prefixAnchor = "h8c://desk/webchat:chatgpt:backfill#id2"
	const tailAnchor = "h8c://desk/webchat:chatgpt:backfill#id1"

	fs := spinetest.NewFakeSource()
	web := &source.WebLens{Scope: "workspace:general", Domain: "work", ExplicitDomain: true, Revision: 1}

	msgs := make([]source.RawMessage, 41)
	msgs[0] = source.RawMessage{ID: 2, Seq: 0, Role: "user", Text: "早前定下来保留完整历史前缀内容，避免回填后重复提取。", Time: now - 7200000, Anchor: prefixAnchor}
	for i := 1; i < 40; i++ {
		role := "assistant"
		if i%2 == 0 {
			role = "user"
		}
		msgs[i] = source.RawMessage{
			ID:     int64(i + 2),
			Seq:    int64(i),
			Role:   role,
			Text:   fmt.Sprintf("turn-%d", i),
			Time:   now - 7200000 + int64(i)*1000,
			Anchor: fmt.Sprintf("h8c://desk/%s#id%d", key, i+2),
		}
	}
	msgs[40] = source.RawMessage{ID: 1, Seq: 40, Role: "user", Text: "今天定下来先记录这条尾段物理首行决策，稍后可能被静默覆盖。", Time: now - 3600000, Anchor: tailAnchor}

	fs.Candidates = []source.SessionCandidate{{
		Ref:          source.SessionRef{NodeID: "n1", NodeName: "desk", SessionKey: key},
		App:          "chatgpt",
		MessageCount: int64(len(msgs)),
		UpdatedAtMs:  now - 3500000,
		Web:          web,
	}}
	fs.Messages[key] = msgs
	fs.RevByKey[key] = 1

	extractCalls := 0
	gen := &spinetest.FakeGenerator{Fn: func(req llm.Request) (llm.Response, error) {
		if req.TaskName != "extract_episode" {
			t.Fatalf("unexpected task %s", req.TaskName)
		}
		extractCalls++
		if strings.Contains(req.Prompt, tailAnchor) && !strings.Contains(req.Prompt, prefixAnchor) {
			body := fmt.Sprintf(`{"rule_updates":[],"marks":[],"notes":[{"title":"尾段物理首行便签","decision":"来自物理行 L1 的尾段决定","domain":"work","status_tag":"decided","authority_anchor":%q,"human_quote":"今天定下来先记录这条尾段物理首行决策"}]}`, tailAnchor)
			return llm.Response{RawJSON: []byte(body), ModelID: "test-model"}, nil
		}
		body := fmt.Sprintf(`{"rule_updates":[],"marks":[],"notes":[{"title":"前缀回填便签","decision":"来自物理行 L2 的完好前缀决定","domain":"work","status_tag":"decided","authority_anchor":%q,"human_quote":"早前定下来保留完整历史前缀内容"}]}`, prefixAnchor)
		return llm.Response{RawJSON: []byte(body), ModelID: "test-model"}, nil
	}}

	res1, err := compile.Run(t.Context(), env.Paths, env.Config, compile.Options{Reader: fs, Generator: gen, NowMs: now})
	if err != nil || res1.EpisodesCompiled != 2 || res1.NotesInserted != 2 || extractCalls != 2 {
		t.Fatalf("run 1: res=%+v calls=%d err=%v", res1, extractCalls, err)
	}

	// Rewrite only the tail turn to silent text while keeping prefix (seq 0..39) intact.
	updatedMsgs := append([]source.RawMessage(nil), msgs...)
	updatedMsgs[40].Text = "看看"
	updatedMsgs[40].Time = now - 3000000
	fs.Messages[key] = updatedMsgs
	fs.RevByKey[key] = 2
	web.Revision = 2
	fs.Candidates[0].UpdatedAtMs = now - 3000000

	if _, err := compile.Run(t.Context(), env.Paths, env.Config, compile.Options{Reader: fs, Generator: gen, NowMs: now + 1000}); err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if extractCalls != 2 {
		t.Fatalf("expected 0 extra extract_episode calls for intact prefix + silent tail, got total=%d", extractCalls)
	}

	env.WithWriter(func(w *store.Writer) {
		db := w.DB()
		checkRow(t, db, `SELECT retracted FROM event_notes WHERE title='前缀回填便签'`, "0")
		checkRow(t, db, `SELECT retracted, retracted_reason FROM event_notes WHERE title='尾段物理首行便签'`, "1", "source_rewritten")
		checkRow(t, db, `SELECT status FROM episodes WHERE source_id='h8c' AND first_seq=0 AND last_seq=39`, "compiled")
		checkRow(t, db, `SELECT status FROM episodes WHERE source_id='h8c' AND first_seq=40 AND last_seq=40`, "skipped_quiet")
	})
}
