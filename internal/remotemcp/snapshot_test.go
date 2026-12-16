package remotemcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/store"
	"github.com/Hebi8/hebi8-spine/pkg/opening"
)

func snapshot(t *testing.T, rev int) []byte {
	t.Helper()
	ctx := t.Context()
	root := t.TempDir()
	paths := config.Paths{ConfigDir: filepath.Join(root, "cfg"), DataDir: filepath.Join(root, "data"), CacheDir: filepath.Join(root, "cache")}
	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	cfg := config.DefaultConfig(config.ProfileCompanion)
	now := time.Now().UnixMilli()
	if err := w.Init(ctx, cfg, "Untagged root", now); err != nil {
		t.Fatal(err)
	}
	tx, err := w.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := store.SetMeta(ctx, tx, "rev", strconv.Itoa(rev)); err != nil {
		t.Fatal(err)
	}
	const anchor = "h8c://fixture/codex:sample#id1"
	for _, domain := range []string{"work", "life"} {
		marker := fmt.Sprintf("%s-memo-%d", domain, rev)
		if _, err := store.UpsertSlotRule(ctx, tx, cfg, store.SlotRuleInput{
			SlotKey: "pref:" + domain, Domain: domain, Category: "preference", ScopeFilter: "*", Statement: marker,
			AuthorityAnchor: anchor, DecidedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.InsertEventNote(ctx, tx, cfg, store.EventNoteInput{
			ID: "n_20261201_" + domain + "01", Scope: "workspace:notes", Domain: domain, Title: "needle " + marker, Decision: marker,
			OccurredAt: now, Kind: "decision", StatusTag: "decided", ActorKind: "human", AuthorityAnchor: anchor, Anchors: []string{anchor},
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertOpenWork(ctx, tx, cfg, store.OpenWorkInput{
			WorkKey: "wk:" + domain, Scope: "workspace:notes", Domain: domain, NodeID: "fixture", Actor: "human",
			Summary: marker, Anchor: anchor, UpdatedAt: now, Status: "open",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.UpsertMark(ctx, tx, cfg, store.MarkInput{
		TriggerKey: "scope:sample", MatchTokens: "workspace:notes", Valence: .75, Lesson: "Untagged mark", Anchors: []string{anchor},
	}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ExportSnapshot(ctx); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(paths.SnapshotDB())
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func (f *fixture) publish(t *testing.T, data []byte) {
	t.Helper()
	tmp := f.opts.DB + ".next"
	if err := os.WriteFile(tmp, data, 0400); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, f.opts.DB); err != nil {
		t.Fatal(err)
	}
}

func toolBody(name, args string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, name, args)
}

func TestGrantVisibilityAtBothTools(t *testing.T) {
	f := setup(t)
	image := snapshot(t, 41)
	f.publish(t, image)
	// Local CLI files must never be opened, even when present next to the explicit snapshot.
	for _, name := range []string{"spine.db", "outbox.jsonl", "snapshot.db", "config.json"} {
		if err := os.Mkdir(filepath.Join(filepath.Dir(f.opts.DB), name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	c := f.registerClient(t, "none")
	for _, bound := range []string{"work", "life", "all"} {
		h := bearer(f.authorize(t, c, bound).Access)
		for _, tool := range []string{"h8s_open", "h8s_recall"} {
			for _, tc := range []struct{ args, allowed string }{
				{`{}`, bound},
				{`{"scope":"workspace:notes","domain":"all"}`, bound},
				{`{"scope":"workspace:notes","domain":"work"}`, "work"},
				{`{"scope":"workspace:notes","domain":"life"}`, "life"},
				{`{"scope":"repo:example/app","domain":"all"}`, "work"},
				{`{"scope":"repo:*"}`, "work"},
				{`{"domain":"other"}`, "deny"},
			} {
				res := f.request(t, "POST", "/mcp", toolBody(tool, tc.args), h, 200).Body.String()
				deny := tc.allowed == "deny" || bound != "all" && bound != tc.allowed
				if strings.Contains(res, `"isError":true`) != deny {
					t.Fatalf("%s %s %s: %s", bound, tool, tc.args, res)
				}
				for _, domain := range []string{"work", "life"} {
					want := !deny && (tc.allowed == "all" || tc.allowed == domain)
					if strings.Contains(res, domain+"-memo-41") != want {
						t.Fatalf("%s %s %s: %s", bound, tool, tc.args, res)
					}
				}
				if bound != "all" && strings.Contains(res, "Untagged") {
					t.Fatal("unscoped data on restricted grant")
				}
				if bound == "all" && tc.args == "{}" && !strings.Contains(res, "Untagged") {
					t.Fatal("unrestricted content missing")
				}
			}
		}
	}
	after, err := os.ReadFile(f.opts.DB)
	if err != nil || !bytes.Equal(image, after) {
		t.Fatal("snapshot changed")
	}
	for _, suffix := range []string{"-journal", "-wal", "-shm"} {
		if _, err := os.Stat(f.opts.DB + suffix); !os.IsNotExist(err) {
			t.Fatal("created database sidecar")
		}
	}
}

func (f *fixture) revision(token, name string) (int, error) {
	method, path, body := "GET", "/healthz", ""
	if name != "health" {
		method, path, body = "POST", "/mcp", toolBody(name, `{"scope":"workspace:notes","query":"needle"}`)
	}
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	f.ServeHTTP(w, r)
	if w.Code != 200 {
		return 0, fmt.Errorf("%s status %d", name, w.Code)
	}
	var result struct {
		Rev    int `json:"snapshot_rev"`
		Result struct {
			Data struct {
				Rev int `json:"snapshot_rev"`
			} `json:"structuredContent"`
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		return 0, err
	}
	if name == "health" {
		if w.Body.String() != fmt.Sprintf("{\"ok\":true,\"snapshot_rev\":%d}\n", result.Rev) {
			return 0, fmt.Errorf("health leaked metadata")
		}
		return result.Rev, nil
	}
	rev := result.Result.Data.Rev
	if !strings.Contains(w.Body.String(), fmt.Sprintf("work-memo-%d", rev)) || strings.Contains(w.Body.String(), "life-memo") {
		return 0, fmt.Errorf("%s inconsistent rev %d: %s", name, rev, w.Body.String())
	}
	return rev, nil
}

func TestAtomicSnapshotReplacement(t *testing.T) {
	f := setup(t)
	token := f.authorize(t, f.registerClient(t, "none"), "work").Access
	if got := f.request(t, "GET", "/healthz", "", nil, 503).Body.String(); got != "{\"ok\":false}\n" {
		t.Fatal(got)
	}
	if _, err := os.Stat(f.opts.DB); !os.IsNotExist(err) {
		t.Fatal("created missing snapshot")
	}
	names := []string{"health", "h8s_open", "h8s_recall"}
	images := [][]byte{snapshot(t, 41), snapshot(t, 42), snapshot(t, 43)}
	check := func(want int) {
		t.Helper()
		for _, name := range names {
			if got, err := f.revision(token, name); err != nil || got != want {
				t.Fatalf("%s rev=%d want %d: %v", name, got, want, err)
			}
		}
	}
	f.publish(t, images[0])
	check(41)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range 9 {
		wg.Go(func() {
			<-start
			for range 20 {
				rev, err := f.revision(token, names[i%len(names)])
				if err != nil || rev < 41 || rev > 43 {
					t.Errorf("concurrent read: %d %v", rev, err)
					return
				}
			}
		})
	}
	close(start)
	for i := 1; i < len(images); i++ {
		f.publish(t, images[i])
		check(41 + i)
	}
	wg.Wait()
	check(43)
	if err := os.Remove(f.opts.DB); err != nil {
		t.Fatal(err)
	}
	f.request(t, "GET", "/healthz", "", nil, 503)
	for _, name := range names[1:] {
		res := f.request(t, "POST", "/mcp", toolBody(name, "{}"), bearer(token), 200).Body.String()
		if !strings.Contains(res, "snapshot unavailable") || strings.Contains(res, f.opts.DB) || strings.Contains(res, "work-memo") {
			t.Fatal(res)
		}
	}
}

func TestRemoteOpeningTiers(t *testing.T) {
	f := setup(t)
	f.publish(t, snapshot(t, 67))
	client := f.registerClient(t, "none")
	all := bearer(f.authorize(t, client, "all").Access)
	work := bearer(f.authorize(t, client, "work").Access)
	call := func(headers map[string]string, args string) string {
		t.Helper()
		w := f.request(t, "POST", "/mcp", toolBody("h8s_open", args), headers, 200)
		var res struct {
			Result struct {
				Data    opening.Rendered `json:"structuredContent"`
				IsError bool
				Content []struct{ Text string }
			}
		}
		if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || res.Result.IsError || res.Result.Data.XML == "" {
			t.Fatal(args, w.Body.String())
		}
		var text opening.Rendered
		if err := json.Unmarshal([]byte(res.Result.Content[0].Text), &text); err != nil || text.XML != res.Result.Data.XML || strings.Contains(w.Body.String(), "static_synced_rev") {
			t.Fatal("mismatched channels or private marker exposed", args)
		}
		return text.XML
	}
	for _, args := range []string{`{}`, `{"tier":"full"}`, `{"include_static":false}`} {
		if got := call(all, args); !strings.Contains(got, "Untagged root") || !strings.Contains(got, "h8c://") {
			t.Fatal(got)
		}
	}
	if got := call(all, `{"tier":"delta"}`); !strings.Contains(got, "rules_delta") || !strings.Contains(got, "life-memo-67") || strings.Contains(got, "h8c://") {
		t.Fatal(got)
	}
	if got := call(work, `{"tier":"static"}`); !strings.Contains(got, "work-memo-67") || !strings.Contains(got, "h8s_open") || strings.Contains(got, "Untagged") || strings.Contains(got, "life-memo") || strings.Contains(got, "snapshot rev=") || strings.Contains(got, "://") {
		t.Fatal(got)
	}
	if got := f.request(t, "POST", "/mcp", toolBody("h8s_open", `{"tier":"invalid"}`), all, 200).Body.String(); !strings.Contains(got, `"isError":true`) || !strings.Contains(got, "invalid opening tier") {
		t.Fatal(got)
	}

	// Simulate publishing the sidecar separately, without a restart or
	// permitting the remote service to read an outbox or update the marker.
	st, err := f.reader.LoadOpeningState(t.Context(), time.Now().UnixMilli(), "workspace:general")
	if err != nil {
		t.Fatal(err)
	}
	static := opening.Render(f.cfg, st, opening.Options{Tier: "static"})
	if err := static.StaticSync.Save(f.opts.DB); err != nil {
		t.Fatal(err)
	}
	for _, args := range []string{`{}`, `{"tier":"delta"}`, `{"include_static":false}`} {
		got := call(all, args)
		if strings.Contains(got, "Untagged root") || strings.Contains(got, "rules_delta") || strings.Contains(got, "h8c://") || !strings.Contains(got, "wk:life") {
			t.Fatal(got)
		}
	}
	// The same endpoint can serve a different scope or a narrower OAuth grant.
	for _, tc := range []struct {
		headers map[string]string
		args    string
	}{
		{work, `{}`}, {all, `{"domain":"work"}`}, {all, `{"scope":"workspace:notes"}`},
	} {
		got := call(tc.headers, tc.args)
		if !strings.Contains(got, "slot_rules") || !strings.Contains(got, "work-memo-67") || strings.Contains(got, "已撤回") {
			t.Fatal(tc.args, got)
		}
	}
	if got := call(work, `{"tier":"delta"}`); !strings.Contains(got, "rules_delta") || strings.Contains(got, "life-memo") || strings.Contains(got, "已撤回") {
		t.Fatal(got)
	}
	for _, args := range []string{`{"tier":"full"}`, `{"tier":"delta","include_static":true}`, `{"include_static":true}`} {
		if got := call(all, args); !strings.Contains(got, "Untagged root") || !strings.Contains(got, "h8c://") {
			t.Fatal(got)
		}
		if got := call(work, args); strings.Contains(got, "Untagged") || strings.Contains(got, "life-memo") {
			t.Fatal(got)
		}
	}
	if got := call(work, `{"scope":"workspace:notes","tier":"delta"}`); !strings.Contains(got, "wk:work") || strings.Contains(got, "Untagged") || strings.Contains(got, "life-memo") || strings.Contains(got, "h8c://") {
		t.Fatal(got)
	}
	if err := os.Remove(f.opts.DB + ".static.json"); err != nil {
		t.Fatal(err)
	}
	if got := call(all, `{}`); !strings.Contains(got, "Untagged root") {
		t.Fatal(got)
	}
}
