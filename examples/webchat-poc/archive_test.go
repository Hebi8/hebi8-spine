package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/source"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func scratch(t *testing.T) string {
	t.Helper()
	// Keep Unix socket paths below the macOS length limit.
	dir, err := os.MkdirTemp("", "wc-")
	check(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func journalAt(t *testing.T, dir, name string, cfg *config.Config) *journal {
	t.Helper()
	j, err := openJournal(filepath.Join(dir, name), cfg)
	check(t, err)
	t.Cleanup(func() { j.Close() })
	return j
}

func TestOfflineDemo(t *testing.T) {
	var b bytes.Buffer
	check(t, demo(scratch(t), &b))
	t.Log(b.String())
}

func TestDeliveryRestart(t *testing.T) {
	dir := scratch(t)
	edge := journalAt(t, dir, "edge", demoConfig())
	hub := journalAt(t, dir, "hub", demoConfig())
	events := sample()
	for _, e := range events {
		check(t, edge.accept(e))
	}
	if !errors.Is(edge.flush(func(Event) error { return io.ErrClosedPipe }), io.ErrClosedPipe) {
		t.Fatal("offline error lost")
	}
	calls := 0
	err := edge.flush(func(e Event) error {
		calls++
		if err := hub.accept(e); err != nil {
			return err
		}
		if calls == 3 {
			return io.ErrUnexpectedEOF
		}
		return nil
	})
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("missing ack loss: %v", err)
	}
	check(t, edge.Close())
	check(t, hub.Close())
	edge = journalAt(t, dir, "edge", demoConfig())
	hub = journalAt(t, dir, "hub", demoConfig())
	calls = 0
	check(t, edge.flush(func(e Event) error {
		if calls == 0 && e.ID != events[2].ID {
			t.Fatal("cursor did not resume at first missing ack")
		}
		calls++
		return hub.accept(e)
	}))
	check(t, edge.flush(func(Event) error { return errors.New("already acknowledged event replayed") }))
	got, err := hub.timeline()
	check(t, err)
	if calls != len(events)-2 || len(got) != len(events) {
		t.Fatal(calls, len(got))
	}
}

func TestRevisionsAndOwnership(t *testing.T) {
	dir := scratch(t)
	cfg := demoConfig()
	cfg.WebAccounts = append(cfg.WebAccounts, config.WebAccount{Provider: "gemini", AccountKey: "second", Domain: "life", Scope: "workspace:general"})
	hub := journalAt(t, dir, "hub", cfg)
	e := sample()[11]
	e.Legacy = "jsonl://gemini/demo/chart.jsonl#L2"
	check(t, hub.accept(e))
	other := e
	other.Account = "second"
	other.Legacy = ""
	other.Text = "other account"
	check(t, hub.accept(other))
	third := other
	third.Thread = "another"
	check(t, hub.accept(third))
	v2 := e
	v2.Version++
	v2.Text = "revised"
	v2.Legacy = ""
	check(t, hub.accept(v2))
	e.Observed += 1000
	check(t, hub.accept(e))
	bad := v2
	bad.Text = "conflicting device"
	if !errors.Is(hub.accept(bad), errConflict) {
		t.Fatal("ambiguous revision overwrote transcript")
	}
	got, err := hub.timeline()
	check(t, err)
	if len(got) != 3 || got[0].AnchorID != 1 || got[0].Text != v2.Text || got[0].Legacy != e.Legacy {
		t.Fatal(got)
	}
	s, err := hub.snapshot()
	check(t, err)
	if len(s.threads) != 3 || s.threads[e.key()].lens.Domain != "work" || s.threads[other.key()].lens.Domain != "life" {
		t.Fatal("account or domain collision")
	}
}

func TestPolicyAndTombstone(t *testing.T) {
	dir := scratch(t)
	edge := journalAt(t, dir, "edge", demoConfig())
	hub := journalAt(t, dir, "hub", demoConfig())
	e := sample()[0]
	check(t, edge.accept(e))
	edge.cfg.WebAccounts[0].CompilePolicy = "archive_only"
	check(t, edge.flush(func(Event) error { return errors.New("policy violation") }))
	edge.cfg.WebAccounts[0].CompilePolicy = "compile"
	check(t, edge.flush(func(Event) error { return errors.New("policy backfill") }))
	hub.cfg.WebAccounts[0].CompilePolicy = "archive_only"
	check(t, hub.accept(e))
	hub.cfg.WebAccounts[0].CompilePolicy = "compile"
	got, err := hub.timeline()
	check(t, err)
	if len(got) != 0 {
		t.Fatal("receiver accepted restricted content")
	}
	for _, ev := range sample() {
		check(t, hub.accept(ev))
	}
	model := fixtureModel{source.FormatH8CAnchor("archive", "archive", e.key(), 1)}
	res, err := hub.compile(dir, model)
	check(t, err)
	if res.NotesInserted != 1 {
		t.Fatal(res)
	}
	check(t, hub.forget(e.key()))
	check(t, hub.Close())
	hub = journalAt(t, dir, "hub", demoConfig())
	for _, ev := range sample() {
		check(t, hub.accept(ev))
	}
	res, err = hub.compile(dir, model)
	check(t, err)
	found, err := hub.recall(dir)
	check(t, err)
	got, err = hub.timeline()
	check(t, err)
	if res.ForgottenRedacted != 1 || res.EpisodesScanned != 0 || len(got) != 0 || len(found.Notes) != 0 {
		t.Fatal(res, len(got), found)
	}
}

func TestConcurrentCopiesAndSiblingTasks(t *testing.T) {
	dir := scratch(t)
	a := journalAt(t, dir, "archive", demoConfig())
	b := journalAt(t, dir, "archive", demoConfig())
	var wg sync.WaitGroup
	for _, j := range []*journal{a, b} {
		wg.Go(func() {
			for _, e := range sample() {
				if err := j.accept(e); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	e := sample()[2]
	e.Task = "sibling"
	check(t, b.accept(e))
	got, err := a.timeline()
	check(t, err)
	if len(got) != len(sample())+1 {
		t.Fatal(len(got))
	}
	s, err := a.snapshot()
	check(t, err)
	if len(s.threads) != 1 || len(s.threads[e.key()].messages) != 2 {
		t.Fatal("process evidence entered the transcript")
	}
}

func TestNoImplicitHuman(t *testing.T) {
	for _, kind := range []string{"thinking", "cookie", "unknown", "user"} {
		e := sample()[2]
		e.Kind = kind
		if e.validate() == nil {
			t.Fatal(kind)
		}
	}
	e := sample()[0]
	e.Origin = "agent"
	if e.validate() == nil {
		t.Fatal("agent self-report promoted")
	}
	if err := replay(t.TempDir(), false, strings.NewReader(`{"thinking":"omitted"}`), io.Discard); err == nil {
		t.Fatal("accepted unsupported fields")
	}
}

func TestExistingWebChatAndLateEdit(t *testing.T) {
	dir := scratch(t)
	cfg := demoConfig()
	paths := pathsAt(dir)
	check(t, paths.EnsureDirs())
	chat := source.WebChat{WebChatMeta: source.WebChatMeta{Provider: "gemini", AccountKey: "demo", ConversationID: "chart", UpdatedAtMs: at},
		Messages: []source.WebMessage{
			{TurnKey: "user:q", Role: "user", Seq: 0, Text: decision},
			{TurnKey: "user:card", Role: "user", Seq: 1, Text: "Allow for this chat"},
			{TurnKey: "assistant:a", Role: "assistant", Seq: 2, Text: finalText},
		}}
	_, err := source.SyncWebChat(paths, cfg, chat)
	check(t, err)
	const rel = "gemini/demo/chart.jsonl"
	file := filepath.Join(paths.WebChatsDir(), rel)
	before, err := os.ReadFile(file)
	check(t, err)
	typed := map[string]bool{"user:q": true}
	events, err := history(bytes.NewReader(before), rel, chat.WebChatMeta, typed)
	check(t, err)
	if len(events) != 2 || events[1].Legacy != "jsonl://gemini/demo/chart.jsonl#L3" || events[1].Occurred != 0 {
		t.Fatal(events)
	}
	bad := chat.WebChatMeta
	bad.AccountKey = "unrelated"
	if _, err = history(bytes.NewReader(before), rel, bad, typed); err == nil {
		t.Fatal("mixed accounts")
	}
	if _, err = history(bytes.NewReader(before[:len(before)-1]), rel, chat.WebChatMeta, typed); !errors.Is(err, source.ErrSessionIncomplete) {
		t.Fatal(err)
	}
	hub := journalAt(t, dir, "receiver", cfg)
	for _, e := range events {
		check(t, hub.accept(e))
	}
	model := fixtureModel{source.FormatH8CAnchor("archive", "archive", events[0].key(), 1)}
	res, err := hub.compile(dir, model)
	check(t, err)
	if res.EpisodesCompiled != 1 || res.EpisodesScanned != 1 {
		t.Fatal("double compile", res)
	}
	edited := events[1]
	edited.Version++
	edited.Origin = "native"
	edited.Legacy = ""
	edited.Text += " 修订后的回执。"
	check(t, hub.accept(edited))
	res, err = hub.compile(dir, model)
	check(t, err)
	if res.EpisodesCompiled != 1 {
		t.Fatal("same-count same-time revision skipped", res)
	}
	check(t, hub.accept(events[1]))
	res, err = hub.compile(dir, model)
	check(t, err)
	if res.EpisodesScanned != 0 {
		t.Fatal("replayed stale revision", res)
	}
	got, err := hub.timeline()
	check(t, err)
	after, err := os.ReadFile(file)
	check(t, err)
	if !bytes.Equal(before, after) || got[1].Text != edited.Text || got[1].Legacy != events[1].Legacy || got[1].AnchorID != 2 {
		t.Fatal("lost original or revision", got)
	}
	found, err := hub.recall(dir)
	check(t, err)
	if len(found.Notes) != 1 || found.Notes[0].AuthorityAnchor != model.anchor {
		t.Fatal(found)
	}
}
