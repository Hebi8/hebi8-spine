package webchat

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/compile"
	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/llm"
	"github.com/Hebi8/hebi8-spine/internal/source"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

// Exercise a real isolated h8c binary, never the installed service.
// The child has no PATH, no Wake/ACP input, no discovery and no web server.
func startNode(t *testing.T, cfg *config.Config) {
	t.Helper()
	bin := os.Getenv("H8C_TEST_BIN")
	if bin == "" {
		t.Skip("set H8C_TEST_BIN to a webchat-enabled h8c binary")
	}
	dir := filepath.Dir(cfg.Source.ControlSock)
	bin, err := filepath.Abs(bin)
	require(t, err)
	cmd := exec.Command(bin, "--data-dir", dir, "up", "--listen", "127.0.0.1:0", "--user", "alice", "--web", "none", "--discover", "none", "--webchat", "--wake-db", filepath.Join(dir, "empty.db"), "--acp-dir", filepath.Join(dir, "empty"))
	cmd.Env = []string{"PATH=" + dir, "HOME=" + dir, "TMPDIR=" + dir}
	require(t, cmd.Start())
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	c := clientFor(cfg.Source.ControlSock)
	defer c.CloseIdleConnections()
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(15 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-deadline.C:
			t.Fatal("isolated h8c did not start")
		case <-tick.C:
			resp, err := c.Get("http://h8c/v1/status")
			if err != nil {
				continue
			}
			var info struct {
				ID string `json:"id"`
			}
			err = json.NewDecoder(resp.Body).Decode(&info)
			resp.Body.Close()
			require(t, err)
			if info.ID == "" {
				t.Fatal("missing node id")
			}
			cfg.WebArchives[0].NodeID = info.ID
			return
		}
	}
}

type fixtureModel struct{ anchor string }

func (g fixtureModel) GenerateJSON(_ context.Context, req llm.Request) (llm.Response, error) {
	switch req.TaskName {
	case "extract_episode":
		if !strings.Contains(req.Prompt, question) || !strings.Contains(req.Prompt, answer) || !strings.Contains(req.Prompt, g.anchor) || strings.Contains(req.Prompt, "Allow once") || strings.Contains(req.Prompt, "checking legends") {
			return llm.Response{}, fmt.Errorf("unexpected compiler projection")
		}
		return llm.Response{RawJSON: fmt.Appendf(nil, `{"rule_updates":[],"marks":[],"notes":[{"title":"星图草稿","decision":%q,"domain":"work","status_tag":"decided","authority_anchor":%q,"human_quote":%q}]}`, question, g.anchor, question)}, nil
	case "fold_trunk":
		return llm.Response{RawJSON: []byte(`{"nodes":[{"summary_text":"保留草稿"}]}`)}, nil
	}
	return llm.Response{}, fmt.Errorf("unexpected task %s", req.TaskName)
}

func TestH8CIntegration(t *testing.T) {
	ctx := t.Context()
	p, cfg := layout(t)
	startNode(t, cfg)
	a := cfg.WebArchives[0]
	save(t, p, cfg, source.WebMessage{TurnKey: "user:card", Role: "user", Seq: 0, Text: "Allow once"}, pending())
	tree := window()
	tree.children = append(tree.children, axNode{id: "stop_button"})
	res, err := Run(ctx, p, cfg, readView(tree, 1796400001000))
	require(t, err)
	if res.Delivered != 3 || res.NativeMatched != 1 {
		t.Fatal(res)
	}
	res, err = Run(ctx, p, cfg, readView(window(), 1796400002000))
	require(t, err)
	if res.Delivered != 1 || res.NativeMatched != 1 {
		t.Fatal(res)
	}
	reader := source.NewH8CReader(cfg.Source.ControlSock).WithWebRoutes(cfg)
	list, err := reader.ScanCandidates(ctx, 0)
	require(t, err)
	if len(list) != 1 || list[0].Ref.SessionKey != a.Key() || list[0].MessageCount != 4 || list[0].Web.Domain != "work" {
		t.Fatal(list)
	}
	ref := list[0].Ref
	msgs, err := reader.LoadMessages(ctx, ref, 0, 0)
	require(t, err)
	if len(msgs.Messages) != 2 || msgs.Messages[0].ID != 2 || msgs.Messages[1].ID != 4 || msgs.Messages[1].Text != answer {
		t.Fatal(msgs)
	}
	model := fixtureModel{msgs.Messages[0].Anchor}
	run := func() compile.Result {
		t.Helper()
		res, err := compile.Run(ctx, p, cfg, compile.Options{Generator: model, IgnoreQuietWindow: true, NowMs: time.Now().UnixMilli()})
		require(t, err)
		if res.EpisodesRetry != 0 || res.EpisodesQuarantine != 0 {
			t.Fatal(res)
		}
		return res
	}
	if cr := run(); cr.EpisodesScanned != 1 || cr.EpisodesCompiled != 1 || cr.NotesInserted != 1 {
		t.Fatal(cr)
	}
	if cr := run(); cr.EpisodesScanned != 0 {
		t.Fatal("duplicate compilation", cr)
	}
	recall := func() []spine.EventNote {
		t.Helper()
		r := spine.NewReader(p, cfg)
		defer r.Close()
		got, err := r.Recall(ctx, spine.RecallRequest{Query: "星图", Scope: "repo:sample/chart", Domain: "work"})
		require(t, err)
		return got.Notes
	}
	if notes := recall(); len(notes) != 1 || notes[0].StatusTag != "decided" || notes[0].AuthorityAnchor != model.anchor {
		t.Fatal(notes)
	}
	// A later web capture edits the native slot without creating a duplicate.
	save(t, p, cfg, source.WebMessage{TurnKey: "assistant:a", Role: "assistant", Seq: 2, Text: answer + " amended"})
	res, err = Run(ctx, p, cfg, nil)
	require(t, err)
	if res.Delivered != 1 {
		t.Fatal(res)
	}
	updated, err := reader.LoadMessages(ctx, ref, 0, 0)
	require(t, err)
	if len(updated.Messages) != 2 || updated.Messages[1].Anchor != msgs.Messages[1].Anchor || updated.Messages[1].Text != answer+" amended" {
		t.Fatal(updated)
	}
	if cr := run(); cr.EpisodesCompiled != 1 || len(recall()) != 1 {
		t.Fatal("revision missing", cr)
	}
	cfg.WebAccounts[0].CompilePolicy = "archive_only"
	if got, err := reader.ScanCandidates(ctx, 0); err != nil || len(got) != 0 {
		t.Fatal(got, err)
	}
	cfg.WebAccounts[0].CompilePolicy = "compile"
	c := clientFor(cfg.Source.ControlSock)
	defer c.CloseIdleConnections()
	resp, err := c.Post("http://h8c/v1/sessions/forget?node="+url.QueryEscape(a.NodeID)+"&key="+url.QueryEscape(a.Key()), "application/json", nil)
	require(t, err)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	save(t, p, cfg, source.WebMessage{TurnKey: "assistant:a", Role: "assistant", Seq: 2, Text: "stale replay"})
	res, err = Run(ctx, p, cfg, nil)
	require(t, err)
	if res.Forgotten != 1 || res.Delivered != 0 {
		t.Fatal("resurrection", res)
	}
	if cr := run(); cr.ForgottenRedacted != 1 || len(recall()) != 0 {
		t.Fatal("redaction failed", cr)
	}
}

func TestAlreadyCompiledJSONLKeepsItsOwner(t *testing.T) {
	p, cfg := layout(t)
	startNode(t, cfg)
	owners := cfg.WebArchives
	cfg.WebArchives = nil
	save(t, p, cfg, pending(), source.WebMessage{Role: "assistant", TurnKey: "assistant:a", Seq: 2, Text: answer})
	run := func() compile.Result {
		t.Helper()
		g := fixtureModel{"jsonl://gemini/demo/chart.jsonl#L1"}
		cr, err := compile.Run(t.Context(), p, cfg, compile.Options{Generator: g, IgnoreQuietWindow: true})
		require(t, err)
		if cr.EpisodesRetry != 0 {
			t.Fatal(cr)
		}
		return cr
	}
	if cr := run(); cr.NotesInserted != 1 {
		t.Fatal(cr)
	}
	cfg.WebArchives = owners
	r, err := Run(t.Context(), p, cfg, nil)
	require(t, err)
	if r.Delivered != 2 {
		t.Fatal(r)
	}
	if cr := run(); cr.EpisodesScanned != 0 || cr.NotesInserted != 0 {
		t.Fatal("already compiled history replayed", cr)
	}
}
