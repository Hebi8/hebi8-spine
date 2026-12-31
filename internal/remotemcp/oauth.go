package remotemcp

import (
	_ "embed"
	"encoding/json"
	"errors"
	"html/template"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

//go:embed authorize.html
var consentHTML string

var (
	consent       = template.Must(template.New("consent").Parse(consentHTML))
	s256Challenge = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	verifier      = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)
)

type approval struct {
	clientID, redirect, challenge, state, domain string
	until                                        time.Time
}

func oauthError(w http.ResponseWriter, status int, code string) {
	respond(w, status, map[string]string{"error": code})
}

func allowedURL(u *url.URL) bool {
	if u.Hostname() == "" || u.User != nil || u.Opaque != "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return u.Scheme == "https" || u.Scheme == "http" && (host == "localhost" || host == "127.0.0.1" || host == "::1")
}

func (a *authorization) register(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name      string   `json:"client_name"`
		Redirects []string `json:"redirect_uris"`
		Method    string   `json:"token_endpoint_auth_method"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Redirects) == 0 {
		oauthError(w, 400, "invalid_client_metadata")
		return
	}
	for _, raw := range req.Redirects {
		u, err := url.Parse(raw)
		if err != nil || !allowedURL(u) || strings.ContainsAny(raw, "#\\ \t\r\n") {
			oauthError(w, 400, "invalid_redirect_uri")
			return
		}
	}
	now := a.now()
	c := client{ID: randomToken(), Name: req.Name, Redirects: req.Redirects, Method: req.Method}
	result := map[string]any{
		"client_id": c.ID, "client_id_issued_at": now.Unix(), "client_name": c.Name, "redirect_uris": c.Redirects,
		"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
	}
	switch c.Method {
	case "", "none":
		c.Method = "none"
	case "client_secret_post", "client_secret_basic":
		secret := randomToken()
		c.SecretHash = digest(secret)
		result["client_secret"] = secret
		result["client_secret_expires_at"] = 0
	default:
		oauthError(w, 400, "invalid_client_metadata")
		return
	}
	result["token_endpoint_auth_method"] = c.Method
	if ok, err := a.addClient(c, now); err != nil {
		oauthError(w, 500, "server_error")
	} else if !ok {
		oauthError(w, 429, "temporarily_unavailable")
	} else {
		respond(w, 201, result)
	}
}

// A resource indicator is optional, but never names a different audience.
func (a *authorization) resourceOK(values url.Values) bool {
	v, ok := values["resource"]
	return !ok || len(v) == 1 && (v[0] == "" || strings.TrimSuffix(v[0], "/") == a.state.Issuer+"/mcp")
}

func (s *server) start(w http.ResponseWriter, r *http.Request) {
	a := s.auth
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'")
	w.Header().Set("X-Frame-Options", "DENY")
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		oauthError(w, 400, "invalid_request")
		return
	}
	now := a.now()
	form := approval{clientID: q.Get("client_id"), redirect: q.Get("redirect_uri"), state: q.Get("state"),
		challenge: q.Get("code_challenge"), until: now.Add(10 * time.Minute)}
	csrf := randomToken()

	a.mu.Lock()
	c, ok := a.lookup(form.clientID)
	if !ok || !slices.Contains(c.Redirects, form.redirect) || q.Get("response_type") != "code" ||
		q.Get("code_challenge_method") != "S256" || !s256Challenge.MatchString(form.challenge) || !a.resourceOK(q) {
		a.mu.Unlock()
		oauthError(w, 400, "invalid_request")
		return
	}
	maps.DeleteFunc(a.forms, func(_ string, f approval) bool { return !now.Before(f.until) })
	if len(a.forms) >= 256 {
		var oldest string
		for id, pending := range a.forms {
			if oldest == "" || pending.until.Before(a.forms[oldest].until) {
				oldest = id
			}
		}
		delete(a.forms, oldest)
	}
	a.forms[csrf] = form
	secure := strings.HasPrefix(a.state.Issuer, "https://")
	pkIDs := a.passkeyIDs()
	rpID := a.rpID()
	a.mu.Unlock()

	http.SetCookie(w, &http.Cookie{Name: "h8s-approval", Value: csrf, HttpOnly: true, Secure: secure,
		SameSite: http.SameSiteStrictMode, Path: "/oauth/authorize", MaxAge: 600})
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	name := c.Name
	if name == "" {
		name = "MCP 客户端"
	}
	_ = consent.Execute(w, struct {
		Name, Redirect, CSRF, RPID string
		H8C, HasPasskey            bool
		PasskeyIDs                 []string
	}{name, form.redirect, csrf, rpID, s.h8c != nil, len(pkIDs) > 0, pkIDs})
}

func (a *authorization) approve(w http.ResponseWriter, r *http.Request) {
	cookie, err := r.Cookie("h8s-approval")
	if err != nil || r.ParseForm() != nil || cookie.Value != r.PostForm.Get("csrf") {
		oauthError(w, 403, "invalid_request")
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	// The browser chooses the domain. All OAuth parameters are bound to
	// the validated GET, never reconstructed from mutable hidden fields.
	form, ok := a.forms[cookie.Value]
	c, registered := a.lookup(form.clientID)
	if !ok || !now.Before(form.until) || !registered || !slices.Contains(c.Redirects, form.redirect) {
		oauthError(w, 403, "invalid_request")
		return
	}
	form.domain = r.PostForm.Get("domain")
	if form.domain == "" {
		form.domain = "all"
	} else if form.domain != "all" && !slices.Contains(a.domains, form.domain) {
		oauthError(w, 400, "invalid_request")
		return
	}
	bucket := remoteBucket(r, cookie.Value)
	if wait, ok := a.checkAuthBackoff(bucket, now); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		oauthError(w, 429, "slow_down")
		return
	}
	var approved bool
	if pkID := strings.TrimSpace(r.PostForm.Get("passkey_id")); pkID != "" {
		approved = a.verifyPasskeyAssertion(
			cookie.Value,
			pkID,
			r.PostForm.Get("passkey_client_data"),
			r.PostForm.Get("passkey_auth_data"),
			r.PostForm.Get("passkey_sig"),
		)
	} else {
		approved = verifies(strings.TrimSpace(r.PostForm.Get("admin_key")), a.adminHash)
	}
	if !approved {
		a.recordAuthFailure(bucket, now)
		oauthError(w, 403, "access_denied")
		return
	}
	a.clearAuthFailure(bucket)
	delete(a.forms, cookie.Value)
	code := randomToken()
	form.until = now.Add(2 * time.Minute)
	maps.DeleteFunc(a.codes, func(_ string, f approval) bool { return !now.Before(f.until) })
	a.codes[digest(code)] = form
	dst, _ := url.Parse(form.redirect)
	q := dst.Query()
	q.Set("code", code)
	if form.state != "" {
		q.Set("state", form.state)
	}
	dst.RawQuery = q.Encode()
	http.Redirect(w, r, dst.String(), http.StatusSeeOther)
}

func (a *authorization) authenticateClient(r *http.Request) (client, bool) {
	id, secret := r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	method := "none"
	if r.Header.Get("Authorization") != "" {
		user, password, ok := r.BasicAuth()
		if !ok || secret != "" || id != "" && id != user {
			return client{}, false
		}
		id, secret, method = user, password, "client_secret_basic"
	} else if secret != "" {
		method = "client_secret_post"
	}
	c, ok := a.lookup(id)
	return c, ok && c.Method == method && (method == "none" || verifies(secret, c.SecretHash))
}

func (a *authorization) token(w http.ResponseWriter, r *http.Request) {
	if r.ParseForm() != nil {
		oauthError(w, 400, "invalid_request")
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	c, ok := a.authenticateClient(r)
	if !ok {
		w.Header().Set("WWW-Authenticate", `Basic realm="mcp"`)
		oauthError(w, 401, "invalid_client")
		return
	}
	f := r.PostForm
	if !a.resourceOK(f) {
		oauthError(w, 400, "invalid_target")
		return
	}
	now := a.now()
	var g grant
	var previous, code, keepRefresh string
	switch f.Get("grant_type") {
	case "authorization_code":
		code = digest(f.Get("code"))
		form, ok := a.codes[code]
		proof := f.Get("code_verifier")
		if !ok || !now.Before(form.until) || form.clientID != c.ID || form.redirect != f.Get("redirect_uri") ||
			!verifier.MatchString(proof) || !verifies(proof, form.challenge) {
			oauthError(w, 400, "invalid_grant")
			return
		}
		subject := randomToken()
		g = grant{Subject: subject, ClientID: c.ID, Domain: form.domain, Epoch: a.subjectEpoch(subject), Created: now.Unix()}
	case "refresh_token":
		var err error
		incoming := f.Get("refresh_token")
		previous, g, err = a.refresh(c.ID, incoming, now)
		if err != nil {
			oauthError(w, 500, "server_error")
			return
		}
		if previous == "" {
			oauthError(w, 400, "invalid_grant")
			return
		}
		keepRefresh = incoming
	default:
		oauthError(w, 400, "unsupported_grant_type")
		return
	}
	access, refresh, expiresIn, err := a.issue(g, previous, keepRefresh, now)
	if errors.Is(err, errGrantExpired) {
		oauthError(w, 400, "invalid_grant")
		return
	}
	if err != nil {
		oauthError(w, 500, "server_error")
		return
	}
	delete(a.codes, code)
	respond(w, 200, map[string]any{
		"access_token": access, "token_type": "Bearer", "expires_in": expiresIn,
		"refresh_token": refresh, "scope": "mcp:read",
	})
}

func (s *server) revoke(w http.ResponseWriter, r *http.Request) {
	if r.ParseForm() != nil {
		oauthError(w, 400, "invalid_request")
		return
	}
	a := s.auth
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	subjects := make(map[string]bool)
	if r.PostForm.Has("admin_key") {
		bucket := remoteBucket(r, "")
		if wait, ok := a.checkAuthBackoff(bucket, now); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
			oauthError(w, 429, "slow_down")
			return
		}
		if !verifies(strings.TrimSpace(r.PostForm.Get("admin_key")), a.adminHash) {
			a.recordAuthFailure(bucket, now)
			oauthError(w, 403, "access_denied")
			return
		}
		a.clearAuthFailure(bucket)
		if subj := strings.TrimSpace(r.PostForm.Get("subject")); subj != "" {
			subjects[subj] = true
		}
		if cid := strings.TrimSpace(r.PostForm.Get("client_id")); cid != "" {
			for _, g := range a.state.Grants {
				if g.ClientID == cid {
					subjects[g.Subject] = true
				}
			}
		}
		for subj := range a.findTokenSubjects("", strings.TrimSpace(r.PostForm.Get("token")), now) {
			subjects[subj] = true
		}
		n, err := a.revokeSubjects(subjects)
		if err != nil {
			oauthError(w, 500, "server_error")
			return
		}
		respond(w, 200, map[string]any{"ok": true, "revoked_subjects": n})
		return
	}
	c, ok := a.authenticateClient(r)
	if !ok {
		w.Header().Set("WWW-Authenticate", `Basic realm="mcp"`)
		oauthError(w, 401, "invalid_client")
		return
	}
	subjects = a.findTokenSubjects(c.ID, strings.TrimSpace(r.PostForm.Get("token")), now)
	if _, err := a.revokeSubjects(subjects); err != nil {
		oauthError(w, 500, "server_error")
		return
	}
	respond(w, 200, map[string]any{})
}
