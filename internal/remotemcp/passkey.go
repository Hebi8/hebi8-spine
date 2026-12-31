package remotemcp

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

//go:embed passkey.html
var passkeyHTML string

var passkeyPage = template.Must(template.New("passkey").Parse(passkeyHTML))

type passkey struct {
	ID      string `json:"id"`
	PubSPKI string `json:"pub"`
	Name    string `json:"name,omitempty"`
	Created int64  `json:"created"`
}

func (a *authorization) rpID() string {
	u, err := url.Parse(a.state.Issuer)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

func (a *authorization) passkeyIDs() []string {
	ids := make([]string, 0, len(a.state.Passkeys))
	for _, p := range a.state.Passkeys {
		if p.ID != "" {
			ids = append(ids, p.ID)
		}
	}
	return ids
}

func decodeB64URL(s string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
}

func parseP256SPKI(b64 string) (*ecdsa.PublicKey, error) {
	der, err := decodeB64URL(b64)
	if err != nil {
		return nil, err
	}
	pub, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, err
	}
	ecPub, ok := pub.(*ecdsa.PublicKey)
	if !ok || ecPub.Curve != elliptic.P256() {
		return nil, errInvalidPasskey
	}
	return ecPub, nil
}

var errInvalidPasskey = &passkeyError{"invalid_passkey"}

type passkeyError struct{ msg string }

func (e *passkeyError) Error() string { return e.msg }

func (a *authorization) verifyPasskeyAssertion(challenge, credID, clientDataB64, authDataB64, sigB64 string) bool {
	var found *passkey
	for i := range a.state.Passkeys {
		if a.state.Passkeys[i].ID == credID {
			found = &a.state.Passkeys[i]
			break
		}
	}
	if found == nil {
		return false
	}
	pub, err := parseP256SPKI(found.PubSPKI)
	if err != nil {
		return false
	}
	clientData, err := decodeB64URL(clientDataB64)
	if err != nil {
		return false
	}
	var cd struct {
		Type      string `json:"type"`
		Challenge string `json:"challenge"`
		Origin    string `json:"origin"`
	}
	if err := json.Unmarshal(clientData, &cd); err != nil {
		return false
	}
	if cd.Type != "webauthn.get" || strings.TrimRight(cd.Challenge, "=") != strings.TrimRight(challenge, "=") || cd.Origin != a.state.Issuer {
		return false
	}
	authData, err := decodeB64URL(authDataB64)
	if err != nil || len(authData) < 37 {
		return false
	}
	rpHash := sha256.Sum256([]byte(a.rpID()))
	if string(authData[:32]) != string(rpHash[:]) {
		return false
	}
	// Require UP (0x01) and UV (0x04) flags.
	if authData[32]&0x05 != 0x05 {
		return false
	}
	sig, err := decodeB64URL(sigB64)
	if err != nil || len(sig) == 0 {
		return false
	}
	clientHash := sha256.Sum256(clientData)
	signed := make([]byte, 0, len(authData)+len(clientHash))
	signed = append(signed, authData...)
	signed = append(signed, clientHash[:]...)
	digestHash := sha256.Sum256(signed)
	return ecdsa.VerifyASN1(pub, digestHash[:], sig)
}

func (s *server) passkeySetupPage(w http.ResponseWriter, r *http.Request) {
	a := s.auth
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'")
	w.Header().Set("X-Frame-Options", "DENY")
	challenge := randomToken()
	now := a.now()
	a.mu.Lock()
	if a.regChallenges == nil {
		a.regChallenges = make(map[string]time.Time)
	}
	for k, exp := range a.regChallenges {
		if !now.Before(exp) {
			delete(a.regChallenges, k)
		}
	}
	for len(a.regChallenges) >= 256 {
		var oldest string
		for k, exp := range a.regChallenges {
			if oldest == "" || exp.Before(a.regChallenges[oldest]) {
				oldest = k
			}
		}
		delete(a.regChallenges, oldest)
	}
	a.regChallenges[challenge] = now.Add(10 * time.Minute)
	count := len(a.state.Passkeys)
	rpID := a.rpID()
	a.mu.Unlock()

	secure := strings.HasPrefix(a.state.Issuer, "https://")
	http.SetCookie(w, &http.Cookie{
		Name: "h8s-pk-reg", Value: challenge, HttpOnly: true, Secure: secure,
		SameSite: http.SameSiteStrictMode, Path: "/oauth/passkey", MaxAge: 600,
	})
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = passkeyPage.Execute(w, struct {
		Challenge, RPID string
		Count           int
	}{challenge, rpID, count})
}

func (a *authorization) registerPasskey(w http.ResponseWriter, r *http.Request) {
	cookie, err := r.Cookie("h8s-pk-reg")
	if err != nil || cookie.Value == "" {
		oauthError(w, 403, "invalid_request")
		return
	}
	var req struct {
		AdminKey   string `json:"admin_key"`
		Name       string `json:"name"`
		ID         string `json:"id"`
		PubSPKI    string `json:"pub"`
		ClientData string `json:"client_data"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		oauthError(w, 400, "invalid_request")
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	exp, ok := a.regChallenges[cookie.Value]
	if !ok || !now.Before(exp) {
		oauthError(w, 403, "invalid_request")
		return
	}
	bucket := remoteBucket(r, cookie.Value)
	if wait, ok := a.checkAuthBackoff(bucket, now); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		oauthError(w, 429, "slow_down")
		return
	}
	if !verifies(strings.TrimSpace(req.AdminKey), a.adminHash) {
		a.recordAuthFailure(bucket, now)
		oauthError(w, 403, "access_denied")
		return
	}
	a.clearAuthFailure(bucket)
	clientData, err := decodeB64URL(req.ClientData)
	if err != nil {
		oauthError(w, 400, "invalid_request")
		return
	}
	var cd struct {
		Type      string `json:"type"`
		Challenge string `json:"challenge"`
		Origin    string `json:"origin"`
	}
	if err := json.Unmarshal(clientData, &cd); err != nil ||
		cd.Type != "webauthn.create" ||
		strings.TrimRight(cd.Challenge, "=") != strings.TrimRight(cookie.Value, "=") ||
		cd.Origin != a.state.Issuer {
		oauthError(w, 400, "invalid_request")
		return
	}
	if req.ID == "" {
		oauthError(w, 400, "invalid_request")
		return
	}
	if _, err := parseP256SPKI(req.PubSPKI); err != nil {
		oauthError(w, 400, "unsupported_key_algorithm")
		return
	}
	delete(a.regChallenges, cookie.Value)
	next := a.state
	next.Passkeys = slices.Clone(next.Passkeys)
	next.Passkeys = slices.DeleteFunc(next.Passkeys, func(p passkey) bool { return p.ID == req.ID })
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = "Passkey"
	}
	next.Passkeys = append(next.Passkeys, passkey{
		ID: req.ID, PubSPKI: req.PubSPKI, Name: name, Created: now.Unix(),
	})
	if err := a.save(next); err != nil {
		oauthError(w, 500, "server_error")
		return
	}
	respond(w, 200, map[string]any{"ok": true, "count": len(next.Passkeys)})
}
