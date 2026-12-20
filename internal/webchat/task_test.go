package webchat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/llm"
	"github.com/Hebi8/hebi8-spine/internal/source"
)

const sampleAccount = "gemini:0123456789abcdef0123456789abcdef"

func taskEnv(t *testing.T) (config.Paths, *config.Config) {
	t.Helper()
	p, c := layout(t)
	c.WebAccounts[0].AccountKey = sampleAccount
	a := &c.WebArchives[0]
	a.AccountKey = sampleAccount
	a.ConversationID = ""
	a.NewOnly = true
	require(t, c.Validate())
	return p, c
}
func taskPipe(t *testing.T, p config.Paths, c *config.Config, q TaskRequest, out any) error {
	t.Helper()
	raw, err := json.Marshal(q)
	require(t, err)
	var reply bytes.Buffer
	if err = Task(t.Context(), p, c, bytes.NewReader(raw), &reply); err != nil {
		return err
	}
	return json.Unmarshal(reply.Bytes(), out)
}
func TestWebTaskPrivacy(t *testing.T) {
	p, c := taskEnv(t)
	var lens TaskLens
	q := TaskRequest{Op: "preview", Account: sampleAccount}
	require(t, taskPipe(t, p, c, q, &lens))
	if !lens.Archive || lens.XML != "" || lens.Characters != 0 || lens.Scope != "repo:sample/chart" {
		t.Fatal(lens)
	}
	for _, key := range []string{"", "gemini:u0", "gemini:default", "gemini:*", "other:" + sampleAccount} {
		bad := q
		bad.Account = key
		if taskPipe(t, p, c, bad, &lens) == nil {
			t.Fatal("unstable account accepted")
		}
	}
	c.WebAccounts[0].InjectMode = "off"
	q.Inject = true
	if taskPipe(t, p, c, q, &lens) == nil {
		t.Fatal("ignored off")
	}
	q = TaskRequest{Op: "archive", Thread: "chart", UserID: "q", Question: question, Account: sampleAccount}
	c.WebAccounts[0].CompilePolicy = "archive_only"
	var receipt Result
	require(t, taskPipe(t, p, c, q, &receipt))
	if receipt.Skipped != 1 || receipt.Delivered != 0 {
		t.Fatal(receipt)
	}
	c.WebAccounts[0].CompilePolicy = "compile"
	q.Events = []TaskEvent{{Kind: "user", ID: "one", Text: "Allow once", At: 10}}
	if taskPipe(t, p, c, q, &receipt) == nil {
		t.Fatal("untrusted event inserted as user")
	}
	if entries, err := os.ReadDir(p.WebChatsDir()); len(entries) > 0 || err != nil && !os.IsNotExist(err) {
		t.Fatal("unexpected archive")
	}
}
func TestWebTaskTraceToH8C(t *testing.T) {
	p, c := taskEnv(t)
	startNode(t, c)
	q := TaskRequest{Op: "archive", Thread: "chart", UserID: "q", Question: question, Account: sampleAccount, Events: []TaskEvent{
		{ID: "1", Kind: "step", Text: "检查", At: 100}, {ID: "2", Kind: "permission", Text: "读样例", At: 101}, {ID: "3", Kind: "approved", Text: "允许一次", At: 102},
	}}
	var res Result
	require(t, taskPipe(t, p, c, q, &res))
	if res.Delivered != 4 {
		t.Fatal(res)
	}
	q.Answer = answer
	q.AnswerID = "a"
	require(t, taskPipe(t, p, c, q, &res))
	if res.Delivered != 1 {
		t.Fatal(res)
	}
	require(t, taskPipe(t, p, c, q, &res))
	if res.Delivered != 0 || res.Captured != 0 {
		t.Fatal("duplicate delivery", res)
	}
	reader := source.NewH8CReader(c.Source.ControlSock).WithWebRoutes(c)
	list, err := reader.ScanCandidates(t.Context(), 0)
	require(t, err)
	if len(list) != 1 || list[0].MessageCount != 5 {
		t.Fatal(list)
	}
	msgs, err := reader.LoadMessages(t.Context(), list[0].Ref, 0, 0)
	require(t, err)
	if len(msgs.Messages) != 2 || msgs.Messages[0].Text != question || msgs.Messages[1].Text != answer || msgs.Messages[1].ID != 5 {
		t.Fatal(msgs)
	}
	a := c.WebArchives[0]
	a.ConversationID = "chart"
	file := filepath.Join(p.WebChatsDir(), source.WebLocator(a))
	before, err := os.ReadFile(file)
	require(t, err)
	q.Question = "unrelated"
	if !errors.Is(taskPipe(t, p, c, q, &res), source.ErrSessionUnavailable) {
		t.Fatal("foreign turn accepted")
	}
	after, err := os.ReadFile(file)
	require(t, err)
	if !bytes.Equal(before, after) {
		t.Fatal("existing transcript changed")
	}
}
func TestWebTaskDoesNotEnrollOldHistory(t *testing.T) {
	p, c := taskEnv(t)
	a := c.WebArchives[0]
	c.WebArchives = nil
	_, err := source.SyncWebChat(p, c, source.WebChat{WebChatMeta: source.WebChatMeta{Provider: "gemini", AccountKey: sampleAccount, ConversationID: "chart"}, Messages: []source.WebMessage{pending()}})
	require(t, err)
	c.WebArchives = []config.WebArchive{a}
	err = taskPipe(t, p, c, TaskRequest{Op: "archive", Account: sampleAccount, Thread: "chart", Question: question, UserID: "q"}, &Result{})
	if !errors.Is(err, source.ErrSessionUnavailable) {
		t.Fatal(err)
	}
}
func TestNativeNeverBindsPermissionBubble(t *testing.T) {
	c := checkpoint{Seen: map[string]mark{}}
	turns := []source.ArchivedTurn{{Role: "user", Submitted: true, TurnKey: "user:q", Text: question}, {Role: "user", TurnKey: "user:permission", Text: "Allow once"}}
	for _, prompt := range []string{"Allow once", question} {
		if c.supplement(turns, View{Prompt: prompt, Answer: answer, Complete: true}) {
			t.Fatal("ambiguous tail matched", prompt)
		}
	}
	if len(c.Pending) != 0 {
		t.Fatal(c.Pending)
	}
}

type reviewModel string

func (m reviewModel) GenerateJSON(_ context.Context, req llm.Request) (llm.Response, error) {
	if req.TaskName != "review_web_task" || !json.Valid(req.JSONSchema) || strings.Contains(req.Prompt, "<spine_context") {
		return llm.Response{}, errors.New("bad review input")
	}
	return llm.Response{RawJSON: []byte(m)}, nil
}
func TestWebTaskReview(t *testing.T) {
	for body, want := range map[reviewModel]string{
		`{"decision":"allow","risk":"read","reason":"scope matches"}`: "allow",
		`{"decision":"allow","risk":"write","reason":"requested"}`:    "manual",
		`{"decision":"allow","risk":"unknown","reason":"ambiguous"}`:  "manual",
		`{"decision":"allow","risk":"read"}`:                          "manual",
		`{"decision":"deny","risk":"sensitive","reason":"excluded"}`:  "deny",
		`{}`: "manual", "not-json": "manual",
	} {
		if got := reviewCard(t.Context(), body, []byte(`{"action":"read"}`)); got.Decision != want {
			t.Fatal(got)
		}
	}
	p, c := taskEnv(t)
	var out bytes.Buffer
	require(t, Review(t.Context(), p, c, strings.NewReader(`{"prompt":"<spine_context>example</spine_context>","action":"test"}`), &out))
	if !strings.Contains(out.String(), `"decision":"manual"`) || strings.Contains(out.String(), "example") {
		t.Fatal("review leaked private context")
	}
}
