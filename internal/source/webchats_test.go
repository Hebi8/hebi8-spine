package source_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/internal/source"
)

func TestWebChatMergeAndRouting(t *testing.T) {
	paths := config.Paths{DataDir: t.TempDir()}
	cfg := config.DefaultConfig("companion")
	cfg.WebAccounts = []config.WebAccount{{Provider: "gemini", AccountKey: "art", Scope: "craft:art", CompilePolicy: "archive_only"}}
	var chat source.WebChat
	err := json.Unmarshal([]byte(`{"provider":"gemini","account_key":"art","account_label":"Gallery","conversation_id":"thread","model":"small","title":"Draft","updated_at_ms":42,"messages":[{"id":9007199254740993,"seq":1,"role":"user","text":"draw\nthis","time_ms":40},{"turn_key":"r","seq":2,"role":"assistant","text":"partial"}]}`), &chat)
	if err != nil {
		t.Fatal(err)
	}
	write := func(n int) {
		t.Helper()
		if got, err := source.SyncWebChat(paths, cfg, chat); err != nil || got != n {
			t.Fatalf("sync = %d, %v, want %d", got, err, n)
		}
	}
	write(2)
	path := filepath.Join(paths.WebChatsDir(), "gemini", "art", "thread.jsonl")
	read := func() []byte {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	before := read()
	if !bytes.Contains(before, []byte(`"turn_key":"9007199254740993"`)) {
		t.Fatal(string(before))
	}
	write(0)
	if !bytes.Equal(before, read()) {
		t.Fatal("duplicate changed archive")
	}
	chat.Messages[1].Text = "final"
	chat.UpdatedAtMs++
	write(1)
	final := read()
	if bytes.Count(final, []byte{'\n'}) != 2 || bytes.Contains(final, []byte("partial")) {
		t.Fatal(string(final))
	}
	chat.UpdatedAtMs--
	chat.Messages[1].Text = "late partial"
	write(0)
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal(info, err)
	}
	chat.Messages = []source.WebMessage{{ID: "earlier", Seq: 0, Role: "assistant", Text: "before", TimeMs: 37}, {ID: "next", Seq: 3, Role: "user", Text: "next", TimeMs: 50}}
	chat.UpdatedAtMs = 50
	write(2)
	info2, err := os.Stat(path)
	if err != nil || !os.SameFile(info, info2) || !bytes.HasPrefix(read(), final) {
		t.Fatal("append replaced prefix", err)
	}

	raw := source.NewJSONLReader(paths.WebChatsDir())
	cands, err := raw.ScanCandidates(t.Context(), 0)
	if err != nil || len(cands) != 1 || cands[0].Title != "Draft" || cands[0].Model != "small" || cands[0].MessageCount != 4 {
		t.Fatal(cands, err)
	}
	b, err := raw.LoadMessages(t.Context(), cands[0].Ref, 0, 0)
	if err != nil || b.Messages[0].ScopeHint != "craft:art" || b.Messages[0].Text != "draw\nthis" {
		t.Fatal(b, err)
	}
	gated := raw.WithWebRoutes(cfg)
	if got, err := gated.ScanCandidates(t.Context(), 0); err != nil || len(got) != 0 {
		t.Fatal(got, err)
	}
	if got, err := gated.LoadMessages(t.Context(), cands[0].Ref, 0, 0); err != nil || len(got.Messages) != 0 {
		t.Fatal(got, err)
	}
	cfg.WebAccounts[0] = config.WebAccount{Provider: "gemini", AccountKey: "art", Scope: "craft:3d", Domain: "work", InjectMode: "off"}
	got, err := gated.ScanCandidates(t.Context(), 0)
	if err != nil || len(got) != 1 || got[0].Web.Domain != "work" || got[0].Web.Scope != "craft:3d" {
		t.Fatal(got, err)
	}
	b, err = gated.LoadMessages(t.Context(), got[0].Ref, 0, 0)
	if err != nil || len(b.Messages) != 4 || b.Messages[0].Text != "before" || b.Messages[1].Anchor != "jsonl://gemini/art/thread.jsonl#L1" || b.Messages[2].Text != "final" || b.Messages[2].Time != 42 || b.Messages[3].ScopeHint != "craft:3d" {
		t.Fatal(b, err)
	}
}

func TestWebChatPathsAndConcurrentSync(t *testing.T) {
	paths := config.Paths{DataDir: t.TempDir()}
	cfg := config.DefaultConfig("craft")
	chat := source.WebChat{WebChatMeta: source.WebChatMeta{Provider: "claude", AccountKey: "claude:default", ConversationID: "abc"}, Messages: []source.WebMessage{{ID: "a", Role: "user", Text: "first"}}}
	for _, invalid := range []string{"", "..", ".", "*", "/tmp/x", "a/../b", `..\a`, "bad\nkey"} {
		bad := chat
		bad.AccountKey = invalid
		if _, err := source.SyncWebChat(paths, cfg, bad); err == nil {
			t.Errorf("account %q", invalid)
		}
		bad = chat
		bad.ConversationID = invalid
		if _, err := source.SyncWebChat(paths, cfg, bad); err == nil {
			t.Errorf("conversation %q", invalid)
		}
	}
	if err := os.MkdirAll(paths.WebChatsDir(), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(paths.WebChatsDir(), "claude")); err != nil {
		t.Fatal(err)
	}
	if _, err := source.SyncWebChat(paths, cfg, chat); err == nil {
		t.Fatal("escaped webchats directory")
	}
	chat.Provider = "chatgpt"
	var wg sync.WaitGroup
	for i := range 10 {
		wg.Go(func() {
			c := chat
			// Each independent upload has the provider's absolute position.
			key := fmt.Sprint(i % 5)
			c.Messages = []source.WebMessage{{TurnKey: key, Role: "user", Text: key, Seq: int64(i % 5), GlobalSeq: true}}
			if _, err := source.SyncWebChat(paths, cfg, c); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	r := source.NewJSONLReader(paths.WebChatsDir()).WithWebRoutes(cfg)
	cs, err := r.ScanCandidates(t.Context(), 0)
	if err != nil || len(cs) != 1 || cs[0].MessageCount != 5 {
		t.Fatal(cs, err)
	}
	b, err := r.LoadMessages(t.Context(), cs[0].Ref, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	for i, m := range b.Messages {
		if m.Seq != int64(i) || m.Text != fmt.Sprint(i) || guard.ValidateAuthorityAnchor(m.Anchor, false) != nil {
			t.Fatal(m)
		}
	}
}

func TestWebChatVirtualWindows(t *testing.T) {
	paths := config.Paths{DataDir: t.TempDir()}
	cfg := config.DefaultConfig("companion")
	chat := source.WebChat{WebChatMeta: source.WebChatMeta{Provider: "chatgpt", AccountKey: "main", ConversationID: "windows"}}
	syncWindow := func(keys, want string, global bool) {
		t.Helper()
		chat.Messages = nil
		for i, k := range keys {
			chat.Messages = append(chat.Messages, source.WebMessage{TurnKey: string(k), Role: "user", Text: string(k), Seq: int64(i), GlobalSeq: global})
		}
		if _, err := source.SyncWebChat(paths, cfg, chat); err != nil {
			t.Fatal(err)
		}
		reader := source.NewJSONLReader(paths.WebChatsDir()).WithWebRoutes(cfg)
		cs, err := reader.ScanCandidates(t.Context(), 0)
		if err != nil || len(cs) != 1 {
			t.Fatal(cs, err)
		}
		batch, err := reader.LoadMessages(t.Context(), cs[0].Ref, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		var got string
		for i, m := range batch.Messages {
			if m.Seq != int64(i) {
				t.Fatalf("window %s: seq %d at %d", keys, m.Seq, i)
			}
			got += m.Text
			if m.Text == "c" && m.Anchor != "jsonl://chatgpt/main/windows.jsonl#L1" {
				t.Fatal("moved physical line", m)
			}
		}
		if got != want {
			t.Fatalf("window %s: got %s, want %s", keys, got, want)
		}
		if n, err := source.SyncWebChat(paths, cfg, chat); n != 0 || err != nil {
			t.Fatalf("repeat %s: changed %d, %v", keys, n, err)
		}
	}
	syncWindow("cd", "cd", false)
	syncWindow("gh", "cdgh", false)
	syncWindow("abc", "abcdgh", false)
	syncWindow("defg", "abcdefgh", false)
	syncWindow("hi", "abcdefghi", false)
	syncWindow("ef", "abcdefghi", false)
	// A previously unindexed viewport can already occupy the positions
	// reported by a later, fully hydrated but non-overlapping window.
	syncWindow("jk", "abcdefghijk", true)
	// Once the whole transcript is loaded, its relative order supersedes
	// the provisional append order of disjoint local windows.
	syncWindow("jkabcdefghi", "jkabcdefghi", false)
}

func TestH8CReaderWebChatRouting(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "control.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	sessions := []map[string]any{
		{
			"node_id":      "n1",
			"node":         "desk",
			"key":          "webchat:gemini:c_1",
			"app":          "gemini",
			"project":      "workspace:general",
			"project_path": "gemini:acc1",
			"messages":     2,
		},
		{
			"node_id":      "n1",
			"node":         "desk",
			"key":          "webchat:gemini:c_legacy",
			"project":      "repo:webchat-work",
			"project_path": "repo:webchat-work",
			"messages":     1,
		},
		{
			"node_id":      "n1",
			"node":         "desk",
			"key":          "webchat:chatgpt:c_unique",
			"project":      "workspace:general",
			"project_path": "",
			"messages":     1,
		},
		{
			"node_id":      "n1",
			"node":         "desk",
			"key":          "claude-code:normal",
			"project":      "repo:acme/app",
			"project_path": "/work/app",
			"messages":     1,
		},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"sessions": sessions})
	})
	mux.HandleFunc("/v1/sessions/messages", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"rev":      7,
			"session":  sessions[0],
			"messages": []map[string]any{{"id": 1, "seq": 0, "role": "user", "text": "hello", "time": 100}},
			"next":     0,
		})
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	defer srv.Close()

	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.WebAccounts = []config.WebAccount{
		{Provider: "gemini", AccountKey: "gemini:acc1", Domain: "work", Scope: "workspace:general", CompilePolicy: "archive_only"},
		{Provider: "chatgpt", AccountKey: "only", Domain: "life", Scope: "craft:notes", CompilePolicy: "compile"},
	}

	r := source.NewH8CReader(sock).WithWebRoutes(cfg)
	cands, err := r.ScanCandidates(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(cands) != 4 {
		t.Fatalf("got %d candidates, want 4", len(cands))
	}
	if w := cands[0].Web; w == nil || !w.ArchiveOnly || w.Domain != "work" || w.Scope != "workspace:general" || w.ExplicitScope || !w.ExplicitDomain {
		t.Fatalf("c_1 web lens = %+v", w)
	}
	if w := cands[1].Web; w == nil || !w.ArchiveOnly || w.Scope != "workspace:general" || w.ExplicitScope || w.Domain != "work" || !w.ExplicitDomain {
		t.Fatalf("c_legacy web lens = %+v", w)
	}
	if w := cands[2].Web; w == nil || w.ArchiveOnly || w.Scope != "craft:notes" || !w.ExplicitScope || w.Domain != "life" || !w.ExplicitDomain {
		t.Fatalf("c_unique web lens = %+v", w)
	}
	if cands[3].Web != nil {
		t.Fatalf("normal session should have nil WebLens, got %+v", cands[3].Web)
	}

	batch, err := r.LoadMessages(t.Context(), cands[0].Ref, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if batch.Session == nil || batch.Session.Web == nil || !batch.Session.Web.ArchiveOnly || batch.Session.Web.Domain != "work" {
		t.Fatalf("LoadMessages batch.Session.Web = %+v", batch.Session)
	}
}
