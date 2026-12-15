package compile_test

import (
	"fmt"
	"strings"
	"testing"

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
