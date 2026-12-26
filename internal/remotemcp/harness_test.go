package remotemcp

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/spinetest"
	"github.com/Hebi8/hebi8-spine/internal/store"
)

const (
	issuer   = "https://spine.example"
	callback = "https://client.example/return?src=connector"
	proof    = "abcdefghijklmnopqrstuvwxyz_0123456789-abcdefghijk"
)

type fixture struct {
	*server
	opts  Options
	admin string
}

type credentials struct {
	ID     string `json:"client_id"`
	Secret string `json:"client_secret"`
	Method string `json:"token_endpoint_auth_method"`
}

type tokens struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
}

func setup(t *testing.T) *fixture {
	t.Helper()
	return setupWithH8C(t, "")
}

func setupWithH8C(t *testing.T, sock string) *fixture {
	t.Helper()
	return setupAt(t, t.TempDir(), sock)
}

func setupAt(t *testing.T, root, sock string) *fixture {
	t.Helper()
	opts := Options{
		DB:        filepath.Join(root, "published snapshot.db"),
		StateDir:  filepath.Join(root, "private"),
		PublicURL: issuer,
		H8CSock:   sock,
	}
	s, err := newServer(opts)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{server: s, opts: opts}
	t.Cleanup(func() { f.reader.Close() })
	key, err := privateFile(filepath.Join(opts.StateDir, "admin.key"))
	if err != nil {
		t.Fatal(err)
	}
	f.admin = strings.TrimSpace(string(key))
	if len(f.admin) < 40 {
		t.Fatal("short admin key")
	}
	return f
}

func bearer(token string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + token}
}

func toolBody(name, args string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, name, args)
}

func (f *fixture) request(t *testing.T, method, path, body string, headers map[string]string, want int) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, issuer+path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	f.ServeHTTP(w, r)
	if w.Code != want || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%s %s: got %d, want %d", method, strings.Split(path, "?")[0], w.Code, want)
	}
	return w
}

func decode[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var value T
	if err := json.Unmarshal(w.Body.Bytes(), &value); err != nil {
		t.Fatal(err)
	}
	return value
}

func (f *fixture) registerClient(t *testing.T, method string) credentials {
	t.Helper()
	body := fmt.Sprintf(`{"client_name":"<script>test</script>","redirect_uris":[%q],"token_endpoint_auth_method":%q}`, callback, method)
	c := decode[credentials](t, f.request(t, "POST", "/oauth/register", body, nil, 201))
	if c.ID == "" || (c.Method != "none") != (c.Secret != "") {
		t.Fatal("invalid registration response")
	}
	return c
}

func authorizeQuery(c credentials) url.Values {
	hash := sha256.Sum256([]byte(proof))
	return url.Values{
		"client_id":             {c.ID},
		"redirect_uri":          {callback},
		"state":                 {"a+b&c"},
		"response_type":         {"code"},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(hash[:])},
		"code_challenge_method": {"S256"},
		"resource":              {issuer + "/mcp"},
	}
}

func (f *fixture) consentForm(t *testing.T, c credentials) (url.Values, map[string]string) {
	t.Helper()
	w := f.request(t, "GET", "/oauth/authorize?"+authorizeQuery(c).Encode(), "", nil, 200)
	if !strings.Contains(w.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") || w.Header().Get("X-Frame-Options") != "DENY" ||
		strings.Contains(w.Body.String(), "<script>") || strings.Contains(w.Body.String(), f.admin) {
		t.Fatal("unsafe consent page")
	}
	cookie := w.Result().Cookies()[0]
	if !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteStrictMode {
		t.Fatal("unsafe approval cookie")
	}
	match := regexp.MustCompile(`name="csrf" value="([^"]+)"`).FindStringSubmatch(w.Body.String())
	if len(match) != 2 {
		t.Fatal("missing csrf field")
	}
	return url.Values{"admin_key": {f.admin}, "csrf": {match[1]}}, map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
		"Cookie":       cookie.Name + "=" + cookie.Value,
	}
}

func (f *fixture) approvalCode(t *testing.T, c credentials, domain string) url.Values {
	t.Helper()
	body, headers := f.consentForm(t, c)
	body.Set("domain", domain)
	w := f.request(t, "POST", "/oauth/authorize", body.Encode(), headers, 303)
	dst, err := url.Parse(w.Header().Get("Location"))
	if err != nil || dst.Host != "client.example" || dst.Query().Get("state") != "a+b&c" || dst.Query().Get("src") != "connector" || dst.Query().Get("code") == "" {
		t.Fatal("incorrect OAuth redirect")
	}
	f.request(t, "POST", "/oauth/authorize", body.Encode(), headers, 403)
	return url.Values{
		"grant_type":    {"authorization_code"},
		"redirect_uri":  {callback},
		"code":          {dst.Query().Get("code")},
		"code_verifier": {proof},
		"resource":      {issuer + "/mcp"},
	}
}

func (f *fixture) exchange(t *testing.T, c credentials, values url.Values, want int) tokens {
	t.Helper()
	headers := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
	if c.Method == "client_secret_basic" {
		headers["Authorization"] = "Basic " + base64.StdEncoding.EncodeToString([]byte(c.ID+":"+c.Secret))
	} else {
		values.Set("client_id", c.ID)
		if c.Method == "client_secret_post" {
			values.Set("client_secret", c.Secret)
		}
	}
	w := f.request(t, "POST", "/oauth/token", values.Encode(), headers, want)
	pair := decode[tokens](t, w)
	if want == 200 && (len(pair.Access) < 40 || len(pair.Refresh) < 40 || pair.Access == pair.Refresh) {
		t.Fatal("missing token pair")
	}
	return pair
}

func (f *fixture) authorize(t *testing.T, c credentials, domain string) tokens {
	t.Helper()
	return f.exchange(t, c, f.approvalCode(t, c, domain), 200)
}

func (f *fixture) initialize(t *testing.T, token, version string) string {
	t.Helper()
	w := f.request(t, "POST", "/mcp", fmt.Sprintf(`{"jsonrpc":"2.0","id":9007199254740993,"method":"initialize","params":{"protocolVersion":%q}}`, version), bearer(token), 200)
	if version == "future" {
		version = protocols[0]
	}
	if !strings.Contains(w.Body.String(), `"protocolVersion":"`+version+`"`) || !strings.Contains(w.Body.String(), `"id":9007199254740993`) ||
		len(w.Header().Get(sessionHeader)) < 40 {
		t.Fatal("initialization or session negotiation failed")
	}
	return w.Header().Get(sessionHeader)
}

func mockH8C(t *testing.T, handle http.HandlerFunc) string {
	t.Helper()
	return spinetest.ListenUnixHTTP(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "" {
			t.Error("expected a read-only GET without OAuth credentials")
		}
		handle.ServeHTTP(w, r)
	}))
}

func (f *fixture) h8cCall(t *testing.T, token, name, args string) json.RawMessage {
	t.Helper()
	type response struct {
		Result struct {
			IsError           bool
			Content           []struct{ Type, Text string }
			StructuredContent json.RawMessage
		}
	}
	w := f.request(t, "POST", "/mcp", toolBody(name, args), bearer(token), 200)
	res := decode[response](t, w).Result
	if res.IsError || len(res.Content) != 1 || res.Content[0].Type != "text" ||
		res.Content[0].Text != string(res.StructuredContent) || len(res.StructuredContent) > h8cMaxResultBytes {
		t.Fatalf("%s: unexpected result %.300s", name, w.Body.String())
	}
	return res.StructuredContent
}

func snapshot(t *testing.T, rev int) []byte {
	t.Helper()
	ctx := t.Context()
	now := time.Now().UnixMilli()
	env := spinetest.NewEnv(t, spinetest.WithRoot("Untagged root"), spinetest.WithNowMs(now))
	env.SeedAndExport(func(tx *sql.Tx) {
		if err := store.SetMeta(ctx, tx, "rev", strconv.Itoa(rev)); err != nil {
			t.Fatal(err)
		}
		const anchor = "h8c://fixture/codex:sample#id1"
		for _, domain := range []string{"work", "life"} {
			marker := fmt.Sprintf("%s-memo-%d", domain, rev)
			if _, err := store.UpsertSlotRule(ctx, tx, env.Config, store.SlotRuleInput{
				SlotKey: "pref:" + domain, Domain: domain, Category: "preference", ScopeFilter: "*", Statement: marker,
				AuthorityAnchor: anchor, DecidedAt: now,
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := store.InsertEventNote(ctx, tx, env.Config, store.EventNoteInput{
				ID: "n_20261201_" + domain + "01", Scope: "workspace:notes", Domain: domain, Title: "needle " + marker, Decision: marker,
				OccurredAt: now, Kind: "decision", StatusTag: "decided", ActorKind: "human", AuthorityAnchor: anchor, Anchors: []string{anchor},
			}); err != nil {
				t.Fatal(err)
			}
			if err := store.UpsertOpenWork(ctx, tx, env.Config, store.OpenWorkInput{
				WorkKey: "wk:" + domain, Scope: "workspace:notes", Domain: domain, NodeID: "fixture", Actor: "human",
				Summary: marker, Anchor: anchor, UpdatedAt: now, Status: "open",
			}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := store.UpsertMark(ctx, tx, env.Config, store.MarkInput{
			TriggerKey: "scope:sample", MatchTokens: "workspace:notes", Valence: .75, Lesson: "Untagged mark", Anchors: []string{anchor},
		}); err != nil {
			t.Fatal(err)
		}
	})
	data, err := os.ReadFile(env.Paths.SnapshotDB())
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
