package webchat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/source"
)

const question = "最后决定了，保留这份星图草稿。"
const answer = "最终回执 SKY-42"

func require(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func layout(t *testing.T) (config.Paths, *config.Config) {
	t.Helper()
	dir, err := os.MkdirTemp("", "wc-")
	require(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	p := config.Paths{DataDir: filepath.Join(dir, "data"), CacheDir: filepath.Join(dir, "cache"), ConfigDir: filepath.Join(dir, "config")}
	require(t, p.EnsureDirs())
	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.WebAccounts = []config.WebAccount{{Provider: "gemini", AccountKey: "demo", Scope: "repo:sample/chart", Domain: "work"}}
	cfg.WebArchives = []config.WebArchive{{NodeID: "desk", Provider: "gemini", AccountKey: "demo", ConversationID: "chart"}}
	cfg.Source.ControlSock = filepath.Join(dir, "control.sock")
	require(t, cfg.Validate())
	return p, cfg
}

func save(t *testing.T, p config.Paths, cfg *config.Config, ms ...source.WebMessage) {
	t.Helper()
	_, err := source.SyncWebChat(p, cfg, source.WebChat{WebChatMeta: source.WebChatMeta{
		Provider: "gemini", AccountKey: "demo", ConversationID: "chart", UpdatedAtMs: 1796400000000}, Messages: ms})
	require(t, err)
}

func pending() source.WebMessage {
	return source.WebMessage{TurnKey: "user:q", Role: "user", Seq: 1, Submitted: true, Text: question, TimeMs: 1796400000000}
}

func window() axNode {
	return axNode{role: "AXWindow", children: []axNode{
		{role: "AXList", children: []axNode{{role: "AXRow", selected: true, children: []axNode{{role: "AXButton", id: "sidebar.conversation.c_chart"}}}}},
		{role: "AXHeading", value: "previous"},
		{role: "AXTextArea", value: "previous answer"},
		{id: "thumb-up-unselected"},
		{role: "AXHeading", id: "userMessage.expandButton-userMessage.expandButton", value: question},
		{role: "AXTextArea", value: "draft", editable: true},
		{role: "AXButton", expanded: true, children: []axNode{{role: "AXStaticText", value: "excluded"}}},
		{role: "AXStaticText", value: "checking legends"},
		{role: "AXTextArea", value: answer},
		{id: "thumb-down-unselected"},
	}}
}

func TestNativeBinding(t *testing.T) {
	tree := window()
	v := readView(tree, 100)
	if v == nil || v.Thread != "chart" || v.Answer != answer || v.Prompt != question || len(v.Steps) != 0 {
		t.Fatal(v)
	}
	tree.children = append(tree.children, axNode{id: "stop_button"})
	v = readView(tree, 101)
	if !v.Running || v.Answer != "" || len(v.Steps) != 1 || v.Steps[0] != "checking legends" {
		t.Fatal(v)
	}
	tree.children[0].children = append(tree.children[0].children, axNode{selected: true, id: "sidebar.conversation.c_other"})
	if readView(tree, 102) != nil {
		t.Fatal("ambiguous selection")
	}
	tree.children[0] = axNode{role: "AXList", children: []axNode{{role: "AXRow", selected: true, value: "same title"}}}
	if readView(tree, 103) != nil {
		t.Fatal("accepted title")
	}
	c := checkpoint{Seen: map[string]mark{}}
	turn := source.ArchivedTurn{TurnKey: "user:q", Role: "user", Text: question, Submitted: true}
	if c.supplement([]source.ArchivedTurn{turn, turn}, *v) {
		t.Fatal("ambiguous prompt")
	}
	if !c.supplement([]source.ArchivedTurn{turn}, *v) || len(c.Pending) != 1 || c.Pending[0].Kind != "step" {
		t.Fatal(c)
	}
}

func TestDurableReceipt(t *testing.T) {
	p, cfg := layout(t)
	save(t, p, cfg, pending())
	v := readView(window(), 1796400001000)
	res, err := Run(t.Context(), p, cfg, v)
	if err == nil || res.Captured != 2 || res.Delivered != 0 {
		t.Fatal(res, err)
	}
	var attempts atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/status", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"id":"desk"}`) })
	mux.HandleFunc("POST /v1/sessions/webchat", func(w http.ResponseWriter, r *http.Request) {
		var b batch
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
			t.Error(err)
			return
		}
		if len(b.Events) != 2 || b.Events[0].Kind != "user" || b.Events[1].Text != answer || b.Events[1].Version != 1 {
			t.Errorf("unexpected replay %+v", b)
		}
		if attempts.Add(1) == 1 {
			fmt.Fprint(w, `{"node_id":"wrong","count":2,"rev":10}`)
			return
		}
		fmt.Fprintf(w, `{"node_id":"desk","key":%q,"count":2,"rev":10}`, b.Key)
	})
	ln, err := net.Listen("unix", cfg.Source.ControlSock)
	require(t, err)
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	defer srv.Close()
	if _, err = Run(t.Context(), p, cfg, nil); err == nil {
		t.Fatal("invalid receipt accepted")
	}
	cfg.WebAccounts[0].CompilePolicy = "archive_only"
	res, err = Run(t.Context(), p, cfg, nil)
	require(t, err)
	if res.Skipped != 1 || attempts.Load() != 1 {
		t.Fatal(res)
	}
	cfg.WebAccounts[0].CompilePolicy = "compile"
	res, err = Run(t.Context(), p, cfg, nil)
	require(t, err)
	if res.Delivered != 2 || res.Captured != 0 {
		t.Fatal(res)
	}
	res, err = Run(t.Context(), p, cfg, v)
	require(t, err)
	if res.Delivered != 0 || attempts.Load() != 2 {
		t.Fatal(res)
	}
	files, err := filepath.Glob(filepath.Join(p.DataDir, "webchat-delivery", "*.json"))
	require(t, err)
	if len(files) != 1 {
		t.Fatal(files)
	}
	data, err := os.ReadFile(files[0])
	require(t, err)
	if strings.Contains(string(data), question) || strings.Contains(string(data), answer) {
		t.Fatal("acknowledged body retained")
	}
}

func TestPolicyAndIdentity(t *testing.T) {
	p, cfg := layout(t)
	save(t, p, cfg, pending())
	a := cfg.WebArchives[0]
	cfg.WebArchives = append(cfg.WebArchives, a)
	if cfg.Validate() == nil {
		t.Fatal("duplicate ownership")
	}
	cfg.WebArchives = cfg.WebArchives[:1]
	cfg.WebAccounts[0].CompilePolicy = "archive_only"
	res, err := Run(t.Context(), p, cfg, nil)
	require(t, err)
	if res.Captured != 0 || res.Skipped != 1 {
		t.Fatal(res)
	}
	path := filepath.Join(p.WebChatsDir(), source.WebLocator(a))
	data, err := os.ReadFile(path)
	require(t, err)
	for _, bad := range []string{string(data[:len(data)-1]), strings.Replace(string(data), "demo", "other", 1)} {
		require(t, os.WriteFile(path, []byte(bad), 0600))
		if _, err = source.ReadArchivedTurns(p, a); !errors.Is(err, source.ErrSessionIncomplete) {
			t.Fatal(err)
		}
	}
	c := checkpoint{Seen: map[string]mark{}}
	c.capture([]source.ArchivedTurn{{Role: "user", TurnKey: "user:old", Text: "Bearer " + strings.Repeat("x", 28)}})
	if c.Pending[0].Kind != "prompt" || c.Pending[0].Text != "[REDACTED_SECRET]" {
		t.Fatal("unverified input or missing redaction")
	}
}

func TestNoImplicitWebRoute(t *testing.T) {
	p, cfg := layout(t)
	save(t, p, cfg, pending())
	reader := source.NewJSONLReader(p.WebChatsDir())
	for _, enrolled := range []bool{true, false} {
		if !enrolled {
			cfg.WebArchives = nil
		}
		list, err := reader.WithWebRoutes(cfg).ScanCandidates(context.Background(), 0)
		require(t, err)
		if (len(list) == 0) != enrolled {
			t.Fatal("wrong owner", list)
		}
	}
}

func TestOnlyNewSubmissions(t *testing.T) {
	p, cfg := layout(t)
	a := cfg.WebArchives[0]
	a.NewOnly = true
	a.ConversationID = ""
	cfg.WebArchives = nil
	save(t, p, cfg, pending())
	cfg.WebArchives = []config.WebArchive{a}
	require(t, cfg.Validate())
	m := pending()
	m.Started = true
	save(t, p, cfg, m)
	add := func(id string, turn source.WebMessage) {
		t.Helper()
		_, err := source.SyncWebChat(p, cfg, source.WebChat{WebChatMeta: source.WebChatMeta{Provider: "gemini", AccountKey: "demo", ConversationID: id, UpdatedAtMs: 1796400000000}, Messages: []source.WebMessage{turn}})
		require(t, err)
	}
	add("created", m)
	add("temporary-sample", m)
	add("unproven", source.WebMessage{TurnKey: "user:choice", Role: "user", Started: true, Text: "Allow once"})
	cfg.WebAccounts[0].CompilePolicy = "archive_only"
	add("private", m)
	add("created", source.WebMessage{TurnKey: "assistant:blocked", Role: "assistant", Seq: 2, Text: "never send"})
	cfg.WebAccounts[0].CompilePolicy = "compile"
	choices, err := source.EnrolledArchives(p, cfg)
	require(t, err)
	if len(choices) != 1 || choices[0].ConversationID != "created" || !a.Matches("desk", choices[0].Key()) || a.Matches("another", choices[0].Key()) {
		t.Fatal(choices)
	}
	turns, err := source.ReadArchivedTurns(p, choices[0])
	require(t, err)
	c := checkpoint{Seen: map[string]mark{}}
	c.capture(turns)
	if len(c.Pending) != 1 || c.Pending[0].Text != question {
		t.Fatal(c.Pending)
	}
	plain, err := source.NewJSONLReader(p.WebChatsDir()).WithWebRoutes(cfg).ScanCandidates(t.Context(), 0)
	require(t, err)
	for _, cand := range plain {
		if strings.Contains(cand.Ref.SessionKey, "created") || strings.Contains(cand.Ref.SessionKey, "private") {
			t.Fatal(cand)
		}
	}
}

func TestMissingIdentityLeavesGap(t *testing.T) {
	turns := []source.ArchivedTurn{{Role: "user", TurnKey: "user:seq-4", Text: question, Observed: 1, Legacy: "jsonl://gemini/demo/chart.jsonl#L1"}}
	c := checkpoint{Seen: map[string]mark{}}
	c.capture(turns)
	if c.supplement(turns, *readView(window(), 2)) || len(c.Pending) != 1 || c.Pending[0].Kind != "gap" || strings.Contains(c.Pending[0].Text, question) {
		t.Fatal(c.Pending)
	}
}
