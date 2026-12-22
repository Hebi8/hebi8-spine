package remotemcp

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const issuer = "https://spine.example"
const callback = "https://client.example/return?src=connector"
const proof = "abcdefghijklmnopqrstuvwxyz_0123456789-abcdefghijk"

type fixture struct {
	*server
	opts  Options
	admin string
}

func setup(t *testing.T) *fixture {
	t.Helper()
	return setupWithH8C(t, "")
}

func setupWithH8C(t *testing.T, sock string) *fixture {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("H8S_DATA_DIR", root)
	t.Setenv("H8S_CACHE_DIR", root)
	t.Setenv("H8S_CONFIG_DIR", root)
	opts := Options{DB: filepath.Join(root, "published snapshot.db"), StateDir: filepath.Join(root, "private"), PublicURL: issuer, H8CSock: sock}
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

type credentials struct {
	ID     string `json:"client_id"`
	Secret string `json:"client_secret"`
	Method string `json:"token_endpoint_auth_method"`
}
type tokens struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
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
	return url.Values{"client_id": {c.ID}, "redirect_uri": {callback}, "state": {"a+b&c"}, "response_type": {"code"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(hash[:])}, "code_challenge_method": {"S256"}, "resource": {issuer + "/mcp"}}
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
		"Content-Type": "application/x-www-form-urlencoded", "Cookie": cookie.Name + "=" + cookie.Value}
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
	return url.Values{"grant_type": {"authorization_code"}, "redirect_uri": {callback}, "code": {dst.Query().Get("code")},
		"code_verifier": {proof}, "resource": {issuer + "/mcp"}}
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

func TestDiscoveryAndRedirectURIs(t *testing.T) {
	f := setup(t)
	for _, path := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp"} {
		var m struct {
			Resource string   `json:"resource"`
			Servers  []string `json:"authorization_servers"`
			Methods  []string `json:"bearer_methods_supported"`
		}
		if err := json.Unmarshal(f.request(t, "GET", path, "", nil, 200).Body.Bytes(), &m); err != nil || m.Resource != issuer+"/mcp" || !slices.Equal(m.Servers, []string{issuer}) || !slices.Equal(m.Methods, []string{"header"}) {
			t.Fatal(m, err)
		}
	}
	for _, path := range []string{"/.well-known/oauth-authorization-server", "/.well-known/oauth-authorization-server/mcp"} {
		meta := decode[map[string]any](t, f.request(t, "GET", path, "", nil, 200))
		for key, suffix := range map[string]string{"issuer": "", "authorization_endpoint": "/oauth/authorize", "token_endpoint": "/oauth/token", "registration_endpoint": "/oauth/register"} {
			if meta[key] != issuer+suffix {
				t.Fatal(path, key)
			}
		}
		for key, expected := range map[string]string{"response_types_supported": "[code]", "code_challenge_methods_supported": "[S256]", "token_endpoint_auth_methods_supported": "[none client_secret_post client_secret_basic]", "grant_types_supported": "[authorization_code refresh_token]"} {
			if fmt.Sprint(meta[key]) != expected {
				t.Fatal(path, key)
			}
		}
	}
	for _, tc := range []struct {
		uri    string
		status int
	}{
		{"http://127.0.0.1:8000/cb", 201}, {"http://[::1]:8000/cb", 201}, {"http://localhost/cb", 201}, {callback, 201},
		{"http://public.example/cb", 400}, {"http://127.0.0.1.example/", 400}, {"https://guest@127.0.0.1/x", 400},
		{"https://client.example/#", 400}, {callback + "#frag", 400}, {"file:///cb", 400}, {"//client.example/cb", 400}, {"https:///cb", 400},
	} {
		f.request(t, "POST", "/oauth/register", fmt.Sprintf(`{"redirect_uris":[%q]}`, tc.uri), nil, tc.status)
	}
	for _, u := range []string{"http://public.example", "https://client.example/mcp", "https://client.example/?k=1", "https://client.example/#abc"} {
		opts := f.opts
		opts.PublicURL = u
		if _, err := newServer(opts); err == nil {
			t.Fatal(u)
		}
	}
}

func TestApprovalFormCapacity(t *testing.T) {
	f := setup(t)
	c := f.registerClient(t, "none")
	first, headers := f.consentForm(t, c)
	path := "/oauth/authorize?" + authorizeQuery(c).Encode()
	for i := 1; i < 256; i++ {
		f.request(t, "GET", path, "", nil, 200)
	}
	last, h := f.consentForm(t, c)
	if len(f.auth.forms) != 256 {
		t.Fatal("wrong pending form count")
	}
	f.request(t, "POST", "/oauth/authorize", first.Encode(), headers, 403)
	f.request(t, "POST", "/oauth/authorize", last.Encode(), h, 303)
}

func TestResourceAndEndpointAliases(t *testing.T) {
	f := setup(t)
	c := f.registerClient(t, "none")
	q := authorizeQuery(c)
	for _, invalid := range []string{"https://other.example/mcp/", issuer + "/mcp/other", issuer + "/mcp//", issuer + "/mcp?x"} {
		q.Set("resource", invalid)
		f.request(t, "GET", "/oauth/authorize?"+q.Encode(), "", nil, 400)
	}
	q.Set("resource", "")
	q.Add("resource", issuer+"/mcp")
	f.request(t, "GET", "/oauth/authorize?"+q.Encode(), "", nil, 400)
	f.request(t, "POST", "/mcp/other", "", nil, 404)
	f.request(t, "POST", "/mcp/", "", nil, 401)
	for _, resource := range []string{"", issuer + "/mcp/"} {
		q.Set("resource", resource)
		f.request(t, "GET", "/oauth/authorize?"+q.Encode(), "", nil, 200)
		args := f.approvalCode(t, c, "work")
		args.Set("resource", resource)
		pair := f.exchange(t, c, args, 200)
		f.request(t, "POST", "/mcp/", `{"jsonrpc":"2.0","id":1,"method":"ping"}`, bearer(pair.Access), 200)
	}
}

func TestApprovalBindsClientRedirectProofAndResource(t *testing.T) {
	f := setup(t)
	c := f.registerClient(t, "none")
	for k, v := range map[string]string{"client_id": "absent", "redirect_uri": callback + "&other=1", "response_type": "token", "code_challenge_method": "plain", "code_challenge": "bad", "resource": issuer + "/other"} {
		q := authorizeQuery(c)
		q.Set(k, v)
		w := f.request(t, "GET", "/oauth/authorize?"+q.Encode(), "", nil, 400)
		if w.Header().Get("Location") != "" {
			t.Fatal("unvalidated redirect")
		}
	}
	body, h := f.consentForm(t, c)
	f.request(t, "POST", "/oauth/authorize", body.Encode(), nil, 403)
	body.Set("domain", "unknown")
	f.request(t, "POST", "/oauth/authorize", body.Encode(), h, 400)
	body.Set("domain", "work")
	body.Set("admin_key", "wrong")
	f.request(t, "POST", "/oauth/authorize", body.Encode(), h, 403)
	if w := f.request(t, "POST", "/oauth/authorize", body.Encode(), h, 429); w.Header().Get("Retry-After") == "" {
		t.Fatal("missing backoff")
	}
	f.auth.nextAttempt = time.Time{}
	args := f.approvalCode(t, c, "work")
	f.exchange(t, f.registerClient(t, "none"), args, 400)
	for k, v := range map[string]string{"code_verifier": strings.Repeat("x", 43), "redirect_uri": callback + "x", "resource": issuer + "/other"} {
		prev := args.Get(k)
		args.Set(k, v)
		f.exchange(t, c, args, 400)
		args.Set(k, prev)
	}
	args.Del("resource")
	f.exchange(t, c, args, 200)
	f.exchange(t, c, args, 400)
}

func TestOAuthRotationAndRestart(t *testing.T) {
	for _, method := range []string{"none", "client_secret_basic", "client_secret_post"} {
		t.Run(method, func(t *testing.T) {
			f := setup(t)
			c := f.registerClient(t, method)
			args := f.approvalCode(t, c, "life")
			if method != "none" {
				wrong := c
				wrong.Secret = "wrong"
				f.exchange(t, wrong, args, 401)
			}
			old := f.exchange(t, c, args, 200)
			data, err := privateFile(f.auth.path)
			if err != nil {
				t.Fatal(err)
			}
			for _, value := range []string{f.admin, old.Access, old.Refresh, c.Secret, args.Get("code")} {
				if value != "" && bytes.Contains(data, []byte(value)) {
					t.Fatal("credential stored in clear")
				}
			}
			before, _ := f.auth.access(old.Access)
			f.reader.Close()
			f.server, err = newServer(f.opts)
			if err != nil {
				t.Fatal(err)
			}
			if g, ok := f.auth.access(old.Access); !ok || g.Domain != "life" {
				t.Fatal("grant not restored")
			}
			refresh := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {old.Refresh}, "domain": {"all"}}
			pair := f.exchange(t, c, refresh, 200)
			if g, ok := f.auth.access(pair.Access); !ok || g.Domain != "life" || g.Subject != before.Subject || pair.Refresh != old.Refresh {
				t.Fatal("refresh lost grant")
			}
			// Forged refresh token must be rejected without revoking the grant.
			refresh.Set("refresh_token", old.Refresh+"x")
			f.exchange(t, c, refresh, 400)
			if _, ok := f.auth.access(pair.Access); !ok {
				t.Fatal("forgery revoked a valid grant")
			}
			// Concurrent/retried refresh with the same valid refresh token must succeed
			// without revoking the active grant.
			refresh.Set("refresh_token", old.Refresh)
			pair2 := f.exchange(t, c, refresh, 200)
			if _, ok := f.auth.access(pair2.Access); !ok {
				t.Fatal("concurrent refresh did not issue valid access token")
			}
			if _, ok := f.auth.access(pair.Access); !ok {
				t.Fatal("concurrent refresh revoked unexpired sibling access token")
			}
		})
	}
}

func TestConcurrentCodeUseAndClientCapacity(t *testing.T) {
	f := setup(t)
	c := f.registerClient(t, "none")
	args := f.approvalCode(t, c, "work")
	args.Set("client_id", c.ID)
	statuses := make(chan int, 8)
	var wg sync.WaitGroup
	for range cap(statuses) {
		wg.Go(func() {
			r := httptest.NewRequest("POST", "/oauth/token", strings.NewReader(args.Encode()))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			w := httptest.NewRecorder()
			f.ServeHTTP(w, r)
			statuses <- w.Code
		})
	}
	wg.Wait()
	close(statuses)
	n := 0
	for status := range statuses {
		if status == 200 {
			n++
		} else if status != 400 {
			t.Fatal(status)
		}
	}
	if n != 1 {
		t.Fatalf("redeemed %d times", n)
	}
	for i := 1; i < maxClients; i++ {
		f.auth.state.Clients = append(f.auth.state.Clients, client{ID: fmt.Sprint(i)})
	}
	f.registerClient(t, "none")
	if _, ok := f.auth.lookup("1"); ok {
		t.Fatal("oldest unapproved client retained")
	}
	if _, ok := f.auth.lookup(c.ID); !ok || len(f.auth.state.Clients) != maxClients {
		t.Fatal("active client evicted or capacity exceeded")
	}
}

func TestPrivateAuthorizationFiles(t *testing.T) {
	f := setup(t)
	f.registerClient(t, "none")
	for _, path := range []string{f.auth.path, filepath.Join(f.opts.StateDir, "admin.key")} {
		if err := os.Chmod(path, 0644); err != nil {
			t.Fatal(err)
		}
		if _, err := openAuthorization(f.opts.StateDir, issuer); err == nil {
			t.Fatal("accepted public credential file")
		}
		if err := os.Chmod(path, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGrantAndApprovalExpiry(t *testing.T) {
	f := setup(t)
	c := f.registerClient(t, "none")
	body, headers := f.consentForm(t, c)
	csrf := body.Get("csrf")
	form := f.auth.forms[csrf]
	form.until = time.Now().Add(-time.Minute)
	f.auth.forms[csrf] = form
	f.request(t, "POST", "/oauth/authorize", body.Encode(), headers, 403)

	args := f.approvalCode(t, c, "life")
	id := digest(args.Get("code"))
	code := f.auth.codes[id]
	code.until = time.Now().Add(-time.Minute)
	f.auth.codes[id] = code
	f.exchange(t, c, args, 400)

	pair := f.authorize(t, c, "work")
	key := digest(pair.Access)
	g := f.auth.state.Grants[key]
	g.Expires = time.Now().Unix() - 1
	f.auth.state.Grants[key] = g
	f.request(t, "POST", "/mcp", "", bearer(pair.Access), 401)
	g.RefreshExpires = g.Expires
	f.auth.state.Grants[key] = g
	f.exchange(t, c, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {pair.Refresh}}, 400)
}
