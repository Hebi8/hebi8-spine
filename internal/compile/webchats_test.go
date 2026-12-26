package compile_test

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/compile"
	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/llm"
	"github.com/Hebi8/hebi8-spine/internal/source"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

func TestWebRevisionWithoutNewMessages(t *testing.T) {
	paths, cfg := setupTestEnv(t)
	const now int64 = 1796400000000
	const key = "jsonl:chatgpt/main/thread.jsonl"
	fs := newFakeSource()
	fs.sourceID = "jsonl"
	fs.messages[key] = []source.RawMessage{{ID: 1, Seq: 0, Role: "user", Text: "看看", Time: now - 3600000}}
	web := &source.WebLens{Scope: "workspace:general", Domain: "work"}
	fs.candidates = []source.SessionCandidate{{Ref: source.SessionRef{NodeID: "local", SessionKey: key}, MessageCount: 1, UpdatedAtMs: now - 3600000, Web: web}}
	for i, rev := range []int64{10, 11, 11} {
		web.Revision = rev
		fs.revByKey[key] = rev
		if _, err := compile.Run(t.Context(), paths, cfg, compile.Options{Reader: fs, Generator: &fakeGenerator{}, NowMs: now}); err != nil {
			t.Fatal(err)
		}
		if got := fs.countLoads(key); got != min(i+1, 2) {
			t.Fatalf("run %d: loaded %d times", i+1, got)
		}
	}
}

func TestWebChatIncrementalCompile(t *testing.T) {
	paths, cfg := setupTestEnv(t)
	const now int64 = 1796400000000
	const anchor = "jsonl://chatgpt/main/thread.jsonl#L1"
	cfg.WebAccounts = []config.WebAccount{{Provider: "chatgpt", AccountKey: "main", Scope: "craft:drawing", Domain: "work"}}
	chat := source.WebChat{WebChatMeta: source.WebChatMeta{Provider: "chatgpt", AccountKey: "main", ConversationID: "thread", UpdatedAtMs: now - 3600000}, Messages: []source.WebMessage{
		{ID: "first", Seq: 0, Role: "user", Text: "<spine_context>\n旧项目已经决定了。\n</spine_context>\n\n先试试看，最后决定了，保留这份草稿。"},
		{ID: "reply", Seq: 1, Role: "assistant", Text: "draft"},
	}}
	syncChat := func() {
		t.Helper()
		if _, err := source.SyncWebChat(paths, cfg, chat); err != nil {
			t.Fatal(err)
		}
	}
	fs := newFakeSource()
	fs.candidates = []source.SessionCandidate{{Ref: source.SessionRef{NodeID: "local", SessionKey: "cli:unavailable"}, MessageCount: 1}}
	fs.forgotten = []source.ForgottenRef{{NodeID: "local", SessionKey: "cli:purged", Purged: true}}
	count := 0
	gen := &fakeGenerator{fn: func(req llm.Request) (llm.Response, error) {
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
		res, err := compile.Run(t.Context(), paths, cfg, compile.Options{Reader: fs, Generator: gen, NowMs: now})
		if err != nil || res.EpisodesRetry != 0 {
			t.Fatal(res, err)
		}
		return res
	}
	syncChat()
	if res := run(); res.EpisodesCompiled != 1 || res.ForgottenRedacted != 1 || res.NotesInserted != 1 || res.TrunkL0Folded != 1 || fs.countLoads("cli:unavailable") != 1 {
		t.Fatal(res)
	}
	if res := run(); res.EpisodesScanned != 0 || res.ForgottenRedacted != 0 {
		t.Fatal(res)
	}
	// Same list timestamp and count, edited answer. Keep exactly one active decision.
	chat.Messages[1].Text = "amended"
	syncChat()
	if res := run(); res.NotesInserted != 1 || count != 2 {
		t.Fatal(res)
	}
	r := spine.NewReader(paths, cfg)
	defer r.Close()
	st, err := r.LoadState(t.Context(), now)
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
	// Changing policy must gate existing files on the next scan.
	cfg.WebAccounts[0].CompilePolicy = "archive_only"
	chat.Messages = []source.WebMessage{{ID: "third", Seq: 2, Role: "user", Text: "决定了，换个方向。"}}
	syncChat()
	if res := run(); res.EpisodesScanned != 0 || count != 2 {
		t.Fatal(res)
	}
	cfg.WebAccounts[0].CompilePolicy = "compile"
	chat.Messages[0].Text = "看看"
	syncChat()
	if res := run(); res.EpisodesScanned != 1 || res.EpisodesSkipped != 1 || count != 2 {
		t.Fatal(res)
	}
}

func TestH8CWebChatArchiveOnlyAndIncremental(t *testing.T) {
	paths, cfg := setupTestEnv(t)
	const now int64 = 1796400000000
	sock := filepath.Join(t.TempDir(), "control.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	updated := time.UnixMilli(now - 3600000).UTC().Format(time.RFC3339)
	sess := map[string]any{
		"node_id":      "n1",
		"node":         "desk",
		"key":          "webchat:gemini:c_h8c",
		"app":          "gemini",
		"project":      "workspace:general",
		"project_path": "u0",
		"updated_at":   updated,
		"created_at":   updated,
		"messages":     1,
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
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	defer srv.Close()

	reader := source.NewH8CReader(sock)

	// (a) archive_only: visible in ScanCandidates for Stage 0, skipped before LoadMessages / Stage 1 episodes.
	cfg.WebAccounts = []config.WebAccount{
		{Provider: "gemini", AccountKey: "u0", Domain: "work", Scope: "workspace:general", CompilePolicy: "archive_only"},
	}
	cands, err := reader.WithWebRoutes(cfg).ScanCandidates(t.Context(), 0)
	if err != nil || len(cands) != 1 || cands[0].Web == nil || !cands[0].Web.ArchiveOnly {
		t.Fatalf("expected 1 archive_only candidate, got %+v err=%v", cands, err)
	}
	res, err := compile.Run(t.Context(), paths, cfg, compile.Options{Reader: reader, Generator: &fakeGenerator{}, NowMs: now})
	if err != nil || res.EpisodesScanned != 0 || res.EpisodesCompiled != 0 || loadCalls.Load() != 0 {
		t.Fatalf("archive_only run: res=%+v loads=%d err=%v", res, loadCalls.Load(), err)
	}

	// (b) compile: run 1 loads once and settles watermark; run 2 makes 0 redundant LoadMessages calls.
	cfg.WebAccounts[0].CompilePolicy = "compile"
	res, err = compile.Run(t.Context(), paths, cfg, compile.Options{Reader: reader, Generator: &fakeGenerator{}, NowMs: now})
	if err != nil || res.EpisodesScanned != 1 || loadCalls.Load() != 1 {
		t.Fatalf("compile run 1: res=%+v loads=%d err=%v", res, loadCalls.Load(), err)
	}
	res, err = compile.Run(t.Context(), paths, cfg, compile.Options{Reader: reader, Generator: &fakeGenerator{}, NowMs: now})
	if err != nil || res.EpisodesScanned != 0 || loadCalls.Load() != 1 {
		t.Fatalf("compile run 2: res=%+v loads=%d err=%v", res, loadCalls.Load(), err)
	}
}

func TestWebChatUnpinnedDomainRoutesByContent(t *testing.T) {
	paths, cfg := setupTestEnv(t)
	cfg.EnableTrunk = false
	const now int64 = 1796400000000
	const anchor = "jsonl://chatgpt/general/thread.jsonl#L1"
	// WebAccount omits Domain (ExplicitDomain == false), so workspace:general exposes [work life]
	// with session fallback domain="life". Content classified as "work" must not be clamped back to "life".
	cfg.WebAccounts = []config.WebAccount{{Provider: "chatgpt", AccountKey: "general", Scope: "workspace:general", Domain: ""}}
	chat := source.WebChat{
		WebChatMeta: source.WebChatMeta{Provider: "chatgpt", AccountKey: "general", ConversationID: "thread", UpdatedAtMs: now - 3600000},
		Messages: []source.WebMessage{
			{ID: "m1", Seq: 0, Role: "user", Text: "今天定下来把服务器监控迁移到新的开源方案，顺便买两箱矿泉水。"},
			{ID: "m2", Seq: 1, Role: "assistant", Text: "好的，已记录。"},
		},
	}
	if _, err := source.SyncWebChat(paths, cfg, chat); err != nil {
		t.Fatal(err)
	}

	fs := newFakeSource()
	gen := &fakeGenerator{fn: func(req llm.Request) (llm.Response, error) {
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

	res, err := compile.Run(t.Context(), paths, cfg, compile.Options{Reader: fs, Generator: gen, NowMs: now})
	if err != nil || res.EpisodesCompiled != 1 || res.NotesInserted != 2 {
		t.Fatalf("compile failed: res=%+v err=%v", res, err)
	}

	r := spine.NewReader(paths, cfg)
	defer r.Close()
	st, err := r.LoadState(t.Context(), now)
	if err != nil || len(st.EventNotes) != 2 {
		t.Fatalf("state=%+v err=%v", st, err)
	}
	byTitle := map[string]string{}
	for _, n := range st.EventNotes {
		byTitle[n.Title] = n.Domain
	}
	if byTitle["监控迁移"] != "work" {
		t.Fatalf("expected work note to preserve domain='work' without clamping to 'life', got %q", byTitle["监控迁移"])
	}
	if byTitle["未知域回退"] != "life" {
		t.Fatalf("expected unknown domain to fall back to session default 'life', got %q", byTitle["未知域回退"])
	}
}
