package remotemcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDiscoveryAndRedirectURIs(t *testing.T) {
	t.Parallel()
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
		for key, suffix := range map[string]string{"issuer": "", "authorization_endpoint": "/oauth/authorize", "token_endpoint": "/oauth/token", "registration_endpoint": "/oauth/register", "revocation_endpoint": "/oauth/revoke"} {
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	clear(f.auth.authFailures)
	f.auth.globalFailures = 0
	f.auth.globalNextAttempt = time.Time{}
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
	t.Parallel()
	for _, method := range []string{"none", "client_secret_basic", "client_secret_post"} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
	f := setup(t)
	f.registerClient(t, "none")
	for _, path := range []string{f.auth.path, filepath.Join(f.opts.StateDir, "admin.key")} {
		if err := os.Chmod(path, 0644); err != nil {
			t.Fatal(err)
		}
		if _, err := openAuthorization(f.opts.StateDir, issuer, nil); err == nil {
			t.Fatal("accepted public credential file")
		}
		if err := os.Chmod(path, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGrantAndApprovalExpiry(t *testing.T) {
	t.Parallel()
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

func postApproveFrom(t *testing.T, f *fixture, remoteAddr string, body url.Values, headers map[string]string, want int) {
	t.Helper()
	r := httptest.NewRequest("POST", issuer+"/oauth/authorize", strings.NewReader(body.Encode()))
	r.RemoteAddr = remoteAddr
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	f.ServeHTTP(w, r)
	if w.Code != want {
		t.Fatalf("POST /oauth/authorize from %s: got %d, want %d (%s)", remoteAddr, w.Code, want, w.Body.String())
	}
}

func TestPerSourceAuthBackoff(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := time.Date(2026, 12, 31, 8, 0, 0, 0, time.UTC)
	f.auth.nowFn = func() time.Time { return now }
	c := f.registerClient(t, "none")

	badBody, badH := f.consentForm(t, c)
	badBody.Set("domain", "work")
	badBody.Set("admin_key", "wrong")
	postApproveFrom(t, f, "198.51.100.10:1234", badBody, badH, 403)
	// Same /24 prefix is immediately backed off.
	postApproveFrom(t, f, "198.51.100.99:5678", badBody, badH, 429)

	// Legitimate approval from another IP succeeds immediately without lockout.
	goodBody, goodH := f.consentForm(t, c)
	goodBody.Set("domain", "work")
	postApproveFrom(t, f, "203.0.113.5:4321", goodBody, goodH, 303)

	// Behind loopback reverse proxy, attacker spoofing leading X-Forwarded-For
	// cannot frame the spoofed IP; rightmost proxy-appended IP is bucketed.
	now = now.Add(time.Minute)
	spoofBody, spoofH := f.consentForm(t, c)
	spoofBody.Set("domain", "work")
	spoofBody.Set("admin_key", "wrong")
	spoofH["X-Forwarded-For"] = "203.0.113.5, 198.51.100.10"
	postApproveFrom(t, f, "127.0.0.1:45678", spoofBody, spoofH, 403)
	postApproveFrom(t, f, "127.0.0.1:45679", spoofBody, spoofH, 429)

	proxiedGoodBody, proxiedGoodH := f.consentForm(t, c)
	proxiedGoodBody.Set("domain", "work")
	proxiedGoodH["X-Forwarded-For"] = "203.0.113.5"
	postApproveFrom(t, f, "127.0.0.1:45680", proxiedGoodBody, proxiedGoodH, 303)

	// Global safety valve triggers only after globalFailLimit consecutive failures across buckets.
	for i := range globalFailLimit {
		r := httptest.NewRequest("POST", issuer+"/oauth/authorize", nil)
		r.RemoteAddr = fmt.Sprintf("198.51.%d.1:1000", i)
		f.auth.recordAuthFailure(remoteBucket(r, ""), now)
	}
	if wait, ok := f.auth.checkAuthBackoff("203.0.113.99/24", now); ok || wait <= 0 {
		t.Fatalf("expected global cooldown after %d failures, got wait=%v ok=%v", globalFailLimit, wait, ok)
	}
	f.auth.clearAuthFailure("203.0.113.0/24")
	if _, ok := f.auth.checkAuthBackoff("203.0.113.99/24", now); !ok {
		t.Fatal("expected clearAuthFailure to reset global cooldown")
	}

	// Bucket map remains bounded at maxAuthBuckets.
	for i := range maxAuthBuckets + 16 {
		f.auth.recordAuthFailure(fmt.Sprintf("10.%d.%d.0/24", i/256, i%256), now)
	}
	if len(f.auth.authFailures) > maxAuthBuckets {
		t.Fatalf("authFailures exceeded cap: %d > %d", len(f.auth.authFailures), maxAuthBuckets)
	}
}

func TestLegacyGrantLifetimeAndMaxCap(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	f.auth.nowFn = func() time.Time { return now }
	c := f.registerClient(t, "none")

	subject := "legacy-subject-0"
	legacyRefresh := f.auth.refreshToken(subject, 0, "legacy-nonce")
	legacyAccess := randomToken()
	next := f.auth.state
	next.Grants[digest(legacyAccess)] = grant{
		Subject:        subject,
		ClientID:       c.ID,
		Domain:         "work",
		RefreshHash:    digest(legacyRefresh),
		Epoch:          0,
		Created:        0,
		Expires:        now.Add(accessLife).Unix(),
		RefreshExpires: now.Add(refreshLife).Unix(),
	}
	if err := f.auth.save(next); err != nil {
		t.Fatal(err)
	}

	// Reload from disk to verify legacy oauth.json compatibility without migration.
	f.reader.Close()
	var err error
	f.server, err = newServer(f.opts)
	if err != nil {
		t.Fatal(err)
	}
	f.auth.nowFn = func() time.Time { return now }

	pair := f.exchange(t, c, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {legacyRefresh}}, 200)
	g, ok := f.auth.access(pair.Access)
	if !ok || g.Created != now.Unix() {
		t.Fatalf("expected legacy grant to acquire Created=%d, got ok=%v created=%d", now.Unix(), ok, g.Created)
	}
	maxExp := now.Add(maxGrantLife).Unix()
	if g.RefreshExpires != maxExp {
		t.Fatalf("expected RefreshExpires clamped to %d, got %d", maxExp, g.RefreshExpires)
	}

	// Advance near the 90d boundary: access token expiry and expires_in clamp to remaining 7200s.
	now = now.Add(maxGrantLife - 2*time.Hour)
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {legacyRefresh}, "client_id": {c.ID}}
	w := f.request(t, "POST", "/oauth/token", form.Encode(), map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, 200)
	var tokResp struct {
		Access    string `json:"access_token"`
		ExpiresIn int    `json:"expires_in"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &tokResp); err != nil {
		t.Fatal(err)
	}
	if tokResp.ExpiresIn != 7200 {
		t.Fatalf("expected clamped expires_in=7200, got %d", tokResp.ExpiresIn)
	}
	g2, ok := f.auth.access(tokResp.Access)
	if !ok || g2.Expires != maxExp || g2.RefreshExpires != maxExp {
		t.Fatalf("expected access/refresh clamped to %d, got exp=%d rexp=%d", maxExp, g2.Expires, g2.RefreshExpires)
	}

	// Advance past 90d: refresh is rejected.
	now = now.Add(3 * time.Hour)
	f.exchange(t, c, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {legacyRefresh}}, 400)
}

func TestSubjectRevocationAndEpochIsolation(t *testing.T) {
	t.Parallel()
	for _, via := range []string{"rfc7009", "admin"} {
		t.Run(via, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			c := f.registerClient(t, "client_secret_post")
			pairA := f.authorize(t, c, "work")
			pairB := f.authorize(t, c, "life")
			gA, _ := f.auth.access(pairA.Access)
			altRefreshA := f.auth.refreshToken(gA.Subject, gA.Epoch, "historical-nonce")

			if via == "admin" {
				bogus := url.Values{"admin_key": {f.admin}, "subject": {"does-not-exist"}}
				resp := decode[map[string]any](t, f.request(t, "POST", "/oauth/revoke", bogus.Encode(), map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, 200))
				if resp["revoked_subjects"] != float64(0) || len(f.auth.state.SubjectEpochs) != 0 {
					t.Fatalf("expected nonexistent subject ignored without persisting epoch, got %v %v", resp, f.auth.state.SubjectEpochs)
				}
			}

			form := url.Values{}
			if via == "rfc7009" {
				form.Set("client_id", c.ID)
				form.Set("client_secret", c.Secret)
				form.Set("token", pairA.Refresh)
			} else {
				form.Set("admin_key", f.admin)
				form.Set("subject", gA.Subject)
			}
			f.request(t, "POST", "/oauth/revoke", form.Encode(), map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, 200)

			if f.auth.subjectEpoch(gA.Subject) != gA.Epoch+1 {
				t.Fatalf("expected epoch incremented for subject A")
			}
			f.request(t, "POST", "/mcp", "", bearer(pairA.Access), 401)
			f.exchange(t, c, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {pairA.Refresh}}, 400)
			f.exchange(t, c, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {altRefreshA}}, 400)

			// Subject B remains completely valid.
			f.request(t, "POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"ping"}`, bearer(pairB.Access), 200)
			f.exchange(t, c, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {pairB.Refresh}}, 200)
		})
	}
}

func TestConfiguredDomainsApproval(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.auth.domains = []string{"work", "design"}
	c := f.registerClient(t, "none")

	body, h := f.consentForm(t, c)
	body.Set("domain", "design")
	f.request(t, "POST", "/oauth/authorize", body.Encode(), h, 303)

	body2, h2 := f.consentForm(t, c)
	body2.Set("domain", "life")
	f.request(t, "POST", "/oauth/authorize", body2.Encode(), h2, 400)
}
