package web

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/compile"
	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/store"
	"github.com/Hebi8/hebi8-spine/internal/syncer"
	"github.com/Hebi8/hebi8-spine/pkg/opening"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

const extension = "chrome-extension://aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

type fixture struct {
	*httptest.Server
	cfg   *config.Config
	paths config.Paths
	token string
}

func bridge(t *testing.T) fixture {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("HEBI8XC_DIR", filepath.Join(dir, "external"))
	paths := config.Paths{ConfigDir: filepath.Join(dir, "config"), DataDir: filepath.Join(dir, "data"), CacheDir: filepath.Join(dir, "cache")}
	cfg := config.DefaultConfig("companion")
	cfg.NodeID, cfg.NodeName = "test", "test"
	if err := config.Save(paths.ConfigFile(), cfg); err != nil {
		t.Fatal(err)
	}
	token, err := PairingToken(paths.WebTokenFile())
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewUnstartedServer(nil)
	s := newServer(paths, cfg, ts.Listener.Addr().String(), token)
	ts.Config.Handler = s
	ts.Start()
	t.Cleanup(func() { ts.Close(); s.reader.Close() })
	return fixture{ts, cfg, paths, token}
}

func (f fixture) request(t *testing.T, method, path, body string, want int) []byte {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), method, f.URL+"/api/v1/"+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer "+f.token)
	r.Header.Set("Origin", extension)
	r.Header.Set("Content-Type", "application/json")
	resp, err := f.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != want {
		t.Fatalf("%s %s: %v, %d %q", method, path, err, resp.StatusCode, data)
	}
	return data
}

func TestPairingAndOrigins(t *testing.T) {
	f := bridge(t)
	file := f.paths.WebTokenFile()
	same, err := PairingToken(file)
	if err != nil || same != f.token || len(same) < 40 {
		t.Fatal("pairing token not persistent")
	}
	info, err := os.Stat(file)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal(info, err)
	}
	if err := os.Chmod(file, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := PairingToken(file); err == nil {
		t.Fatal("accepted readable token")
	}
	for _, addr := range []string{"localhost:0", ":0", "0.0.0.0:0", "[::]:0", "192.0.2.1:0", "127.0.0.1:65536"} {
		if err := config.ValidateWebListen(addr); err == nil {
			t.Fatal(addr)
		}
	}
	for _, tc := range []struct {
		method, origin, site, auth, host string
		want                             int
	}{
		{"GET", extension, "", "", "", 401},
		{"GET", extension, "", "bad", "", 401},
		{"GET", "https://evil.example", "", "yes", "", 403},
		{"GET", "null", "", "yes", "", 403},
		{"GET", extension + ".evil.example", "", "yes", "", 403},
		{"GET", f.URL + ".evil.example", "", "yes", "", 403},
		{"GET", "", "cross-site", "yes", "", 403},
		{"GET", "", "", "yes", "", 403},
		{"GET", f.URL, "", "yes", "evil.example", 403},
		{"GET", f.URL, "", "yes", "", 200},
		{"GET", "", "same-origin", "yes", "", 200},
		{"GET", extension, "", "yes", "", 200},
		{"GET", "moz-extension://11111111-2222-3333-4444-555555555555", "", "yes", "", 200},
		{"OPTIONS", extension, "", "", "", 204},
		{"OPTIONS", "https://evil.example", "", "", "", 403},
	} {
		r, err := http.NewRequest(tc.method, f.URL+"/api/v1/open", nil)
		if err != nil {
			t.Fatal(err)
		}
		if tc.host != "" {
			r.Host = tc.host
		}
		if tc.origin != "" {
			r.Header.Set("Origin", tc.origin)
		}
		r.Header.Set("Sec-Fetch-Site", tc.site)
		if tc.auth == "yes" {
			r.Header.Set("Authorization", "Bearer "+f.token)
		}
		if tc.auth == "bad" {
			r.Header.Set("Authorization", "Bearer invalid")
		}
		if tc.method == "OPTIONS" {
			r.Header.Set("Access-Control-Request-Method", "POST")
			r.Header.Set("Access-Control-Request-Headers", "authorization, content-type")
		}
		resp, err := f.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		origin := resp.Header.Get("Access-Control-Allow-Origin")
		if err != nil || resp.StatusCode != tc.want || (tc.want == 403 && origin != "") || (tc.want == 204 && (origin != extension || !strings.Contains(resp.Header.Get("Access-Control-Allow-Headers"), "Authorization"))) {
			t.Errorf("%+v => %v, %d, cors %s", tc, err, resp.StatusCode, origin)
		}
		if (tc.want == 200) != bytes.Contains(body, []byte("spine_context")) {
			t.Errorf("wrong disclosure %+v", tc)
		}
	}
	// Reads do not create the data directory, outbox, bindings or a writer.
	f.request(t, "GET", "state", "", 200)
	if _, err := os.Stat(f.paths.DataDir); !os.IsNotExist(err) {
		t.Fatalf("unexpected reads with side effects: %v", err)
	}
}

func TestWebOpeningSyncStatus(t *testing.T) {
	f := bridge(t)
	check := func(want string) {
		t.Helper()
		if got := string(f.request(t, "GET", "open", "", 200)); !strings.Contains(got, "("+want+", snapshot rev=") {
			t.Fatalf("want %s in %s", want, got)
		}
	}
	f.cfg.Topology = config.TopologyHubEdge
	check("offline-cache")
	now := time.Now().UnixMilli()
	for _, tc := range []struct {
		at   int64
		want string
	}{{now, "online"}, {now - syncer.SyncStaleIntervalMs - 1, "offline-cache"}} {
		if err := syncer.WriteState(f.paths.SyncStateFile(), syncer.SyncState{LastSyncedAt: tc.at}); err != nil {
			t.Fatal(err)
		}
		check(tc.want)
	}
	f.cfg.Topology = config.TopologyLocal
	check("local")
}

func TestDiscoveryFillsOnlyMissingLabels(t *testing.T) {
	f := bridge(t)
	put := func(label string, discovered bool) config.WebAccount {
		t.Helper()
		body := fmt.Sprintf(`{"provider":"chatgpt","account_key":"one","label":%q,"discovered":%t}`, label, discovered)
		var route config.WebAccount
		if err := json.Unmarshal(f.request(t, "PUT", "accounts", body, 200), &route); err != nil {
			t.Fatal(err)
		}
		return route
	}
	put("", true)
	if r := put("Art", true); r.Label != "Art" || !r.Discovered {
		t.Fatal(r)
	}
	if r := put("Other", true); r.Label != "Art" {
		t.Fatal(r)
	}
	put("Manual", false)
	if r := put("Other", true); r.Label != "Manual" || r.Discovered {
		t.Fatal(r)
	}
}

func TestWebLensUsesSnapshotAndPendingVisibility(t *testing.T) {
	f := bridge(t)
	for _, domain := range []string{"work", "life"} {
		payload, _ := outbox.MarshalPayload(outbox.RulePayload{SlotKey: domain, Category: "preference", Domain: domain, Statement: "only-" + domain, ScopeFilter: "*", DecidedAt: 1, AuthorityAnchor: "cli://test@t1"})
		if err := outbox.Append(f.paths.OutboxLock(), f.paths.OutboxFile(), outbox.Op{OpID: domain, Kind: "rule", Origin: "cli", Payload: payload}, true); err != nil {
			t.Fatal(err)
		}
	}
	f.request(t, "PUT", "accounts", `{"provider":"claude","account_key":"one","label":"Primary","discovered":true}`, 200)
	f.request(t, "PUT", "accounts", `{"provider":"*","account_key":"*","domain":"work","inject_mode":"auto"}`, 200)
	key := "open?provider=claude&account_key=one"
	got := string(f.request(t, "GET", key+"&domain=life", "", 200))
	if !strings.Contains(got, "only-work") || strings.Contains(got, "only-life") || !strings.Contains(got, "Primary") {
		t.Fatal(got)
	}
	got = string(f.request(t, "GET", "open?scope=workspace:general", "", 200))
	if !strings.Contains(got, "only-work") || !strings.Contains(got, "only-life") {
		t.Fatal(got)
	}
	f.request(t, "GET", "open?scope=repo:sample&domain=life", "", 400)
	f.request(t, "GET", "open?mode=bad", "", 400)
	f.request(t, "PUT", "accounts", `{"provider":"claude","account_key":"one","inject_mode":"off"}`, 200)
	got = string(f.request(t, "GET", key, "", 200))
	if strings.Contains(got, "spine_context") || !strings.Contains(got, `"xml":""`) {
		t.Fatal(got)
	}
	f.request(t, "POST", "webchats/sync", `{"provider":"claude","account_key":"one","conversation_id":"../bad","messages":[{"id":"a","role":"user","text":"test"}]}`, 400)
	if _, err := os.Stat(f.paths.SpineDB()); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestInspectorOnlyQueuesEdits(t *testing.T) {
	f := bridge(t)
	ctx := t.Context()
	w, err := store.OpenWriter(ctx, f.paths)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli() - 1000
	if err := w.Init(ctx, f.cfg, "Immutable", now); err != nil {
		t.Fatal(err)
	}
	tx, err := w.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"yes", "no"} {
		_, err = store.InsertProposal(ctx, tx, f.cfg, store.ProposalInput{ID: id, Domain: "work", Kind: "rule_add", Reason: "stable_pattern", TargetKey: "slot-" + id, Summary: "Keep a clean desk", PayloadJSON: `{"category":"preference","scope_filter":"*","statement":"Keep a clean desk"}`, Anchors: []string{"cli://test@t1"}, CreatedAt: now})
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ExportSnapshot(ctx); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(f.paths.SpineDB())
	if err != nil {
		t.Fatal(err)
	}
	f.request(t, "PUT", "core", `{"target_file":"root.md","content":"bad"}`, 400)
	f.request(t, "PUT", "core", `{"target_file":"self.md","content":"v2.3.4"}`, 400)
	f.request(t, "PUT", "core", fmt.Sprintf(`{"target_file":"self.md","content":"%s"}`, strings.Repeat("墨", 351)), 400)
	f.request(t, "POST", "proposals/verdict", `{"target_id":"yes","verdict":"approve","expected_created_at":1}`, 409)
	for _, target := range []string{"self.md", "counterpart.md"} {
		body := fmt.Sprintf(`{"target_file":%q,"content":"Steady hands"}`, target)
		if queued := string(f.request(t, "PUT", "core", body, 200)); !strings.Contains(queued, `"status":"queued"`) {
			t.Fatal(queued)
		}
		if unchanged := string(f.request(t, "PUT", "core", body, 200)); !strings.Contains(unchanged, `"unchanged":true`) {
			t.Fatal(unchanged)
		}
	}
	for id, verdict := range map[string]string{"yes": "approve", "no": "reject"} {
		body := fmt.Sprintf(`{"target_id":%q,"verdict":%q,"expected_created_at":%d}`, id, verdict, now)
		if queued := string(f.request(t, "POST", "proposals/verdict", body, 200)); !strings.Contains(queued, `"status":"queued"`) {
			t.Fatal(queued)
		}
		f.request(t, "POST", "proposals/verdict", body, 409)
	}
	state := string(f.request(t, "GET", "state", "", 200))
	if !strings.Contains(state, `"proposals":[]`) || !strings.Contains(state, "Steady hands") {
		t.Fatal(state)
	}
	ops, err := outbox.ReadAll(f.paths.OutboxFile())
	if err != nil || len(ops) != 4 {
		t.Fatal(ops, err)
	}
	for _, op := range ops {
		var p struct {
			Anchor  string   `json:"resolution_anchor"`
			Anchors []string `json:"evidence_anchors"`
		}
		if err := json.Unmarshal(op.Payload, &p); err != nil {
			t.Fatal(err)
		}
		if op.Kind == "core_edit" {
			p.Anchor = p.Anchors[0]
		}
		if op.Origin != "cli" || guard.ValidateAuthorityAnchor(p.Anchor, false) != nil || !strings.HasPrefix(p.Anchor, "cli://test@t") {
			t.Fatal(op, p)
		}
	}
	checkReceipts := func(terminal bool) {
		t.Helper()
		var state struct {
			Receipts map[string]string `json:"receipts"`
		}
		raw := f.request(t, "GET", "state?op_id="+ops[0].OpID+"&op_id="+ops[3].OpID+"&op_id=unrelated", "", 200)
		if err := json.Unmarshal(raw, &state); err != nil {
			t.Fatal(err)
		}
		if !terminal && len(state.Receipts) != 0 || terminal && (len(state.Receipts) != 2 || state.Receipts[ops[0].OpID] != "applied" || state.Receipts[ops[3].OpID] != "applied") {
			t.Fatalf("terminal=%v receipts=%v", terminal, state.Receipts)
		}
	}
	checkReceipts(false)
	after, err := os.ReadFile(f.paths.SpineDB())
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("web modified the writer database", err)
	}
	if _, err := os.Stat(f.paths.SpineDB() + "-wal"); !os.IsNotExist(err) {
		t.Fatal("web opened WAL", err)
	}
	res, err := compile.Run(ctx, f.paths, f.cfg, compile.Options{Stage0Only: true})
	if err != nil || res.Stage0Applied != 4 || res.Stage0Rejected != 0 {
		t.Fatal(res, err)
	}
	if remaining, err := outbox.ReadAll(f.paths.OutboxFile()); err != nil || len(remaining) != 0 {
		t.Fatal(remaining, err)
	}
	checkReceipts(true)
	db, err := sql.Open("sqlite", "file:"+f.paths.SpineDB()+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for query, want := range map[string]int{
		`SELECT count(*) FROM sqlite_master WHERE type='trigger'`:                                                  7,
		`SELECT v FROM meta WHERE k='schema_version'`:                                                              1,
		`SELECT count(*) FROM core_diffs WHERE author_model='human'`:                                               2,
		`SELECT count(*) FROM core_files WHERE content='Steady hands'`:                                             2,
		`SELECT count(*) FROM proposals WHERE (id='yes' AND status='approved') OR (id='no' AND status='rejected')`: 2,
		`SELECT count(*) FROM slot_rules WHERE slot_key='slot-yes' AND active=1`:                                   1,
		`SELECT count(*) FROM processed_ops WHERE status='applied'`:                                                4,
	} {
		var n int
		if err := db.QueryRow(query).Scan(&n); err != nil || n != want {
			t.Errorf("%s => %d, %v", query, n, err)
		}
	}
	// Same long-lived reader must switch inodes after compile and prune.
	if got := string(f.request(t, "GET", "open", "", 200)); !strings.Contains(got, "Keep a clean desk") || !strings.Contains(got, "Steady hands") {
		t.Fatal(got)
	}
}

func TestOpeningTiersAndLiveMarker(t *testing.T) {
	f := bridge(t)
	ctx := t.Context()
	w, err := store.OpenWriter(ctx, f.paths)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := w.Init(ctx, f.cfg, "Browser root", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ExportSnapshot(ctx); err != nil {
		t.Fatal(err)
	}
	get := func(suffix string) string {
		t.Helper()
		var got struct {
			XML        string
			Characters int
			Estimated  int `json:"estimated_tokens"`
		}
		if err := json.Unmarshal(f.request(t, "GET", "open"+suffix, "", 200), &got); err != nil || got.Characters != len([]rune(got.XML)) || got.Estimated != guard.EstimateTokens(got.XML) {
			t.Fatal(err, got)
		}
		return got.XML
	}
	f.request(t, "GET", "open?tier=other", "", 400)
	if got := get(""); !strings.Contains(got, "Browser root") || !strings.Contains(got, "snapshot rev=") {
		t.Fatal(got)
	}
	if got := get("?tier=static"); !strings.Contains(got, "h8s_open") || !strings.Contains(got, "Browser root") || strings.Contains(got, "snapshot rev=") {
		t.Fatal(got)
	}
	if got := get("?tier=delta"); strings.Contains(got, "Browser root") || !strings.Contains(got, "snapshot rev=") {
		t.Fatal(got)
	}
	reader := spine.NewReader(f.paths, f.cfg)
	defer reader.Close()
	st, err := reader.LoadOpeningState(ctx, time.Now().UnixMilli(), "workspace:general")
	if err != nil {
		t.Fatal(err)
	}
	static := opening.Render(f.cfg, st, opening.Options{Tier: "static"})
	if err := static.StaticSync.Save(f.paths.SnapshotDB()); err != nil {
		t.Fatal(err)
	}
	if got := get(""); strings.Contains(got, "Browser root") || !strings.Contains(got, "snapshot rev=") {
		t.Fatal(got)
	}
	for _, query := range []string{"?scope=workspace:other", "?domain=work"} {
		if got := get(query); !strings.Contains(got, "Browser root") {
			t.Fatal(query, got)
		}
	}
	if got := get("?tier=full"); !strings.Contains(got, "Browser root") {
		t.Fatal(got)
	}
	f.request(t, "PUT", "accounts", `{"provider":"claude","account_key":"one","inject_mode":"off"}`, 200)
	for _, tier := range []string{"full", "static", "delta"} {
		if got := get("?provider=claude&account_key=one&tier=" + tier); got != "" {
			t.Fatal(got)
		}
	}
}

func TestWebReportsRejectionAfterSnapshotPrune(t *testing.T) {
	f := bridge(t)
	res := f.request(t, "PUT", "core", `{"target_file":"self.md","content":"Check the snapshot."}`, 200)
	var op struct {
		ID string `json:"op_id"`
	}
	if json.Unmarshal(res, &op) != nil || op.ID == "" {
		t.Fatal("no queue id")
	}
	w, err := store.OpenWriter(t.Context(), f.paths)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := w.Init(t.Context(), f.cfg, "", 1); err != nil {
		t.Fatal(err)
	}
	tx, err := w.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.RecordProcessedOp(t.Context(), tx, op.ID, "core_edit", "rejected", "example", 2); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ExportSnapshot(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := outbox.Prune(f.paths.OutboxLock(), f.paths.OutboxFile(), map[string]outbox.ProcessedEntry{op.ID: {Status: "rejected"}}, nil); err != nil {
		t.Fatal(err)
	}
	got := string(f.request(t, "GET", "state?op_id="+op.ID, "", 200))
	if !strings.Contains(got, `"`+op.ID+`":"rejected"`) || !strings.Contains(got, `"pending_outbox":0`) || strings.Contains(got, "Check the snapshot.") {
		t.Fatal(got)
	}
}
