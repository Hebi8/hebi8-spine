package remotemcp

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestPasskeyRegistrationAndApproval(t *testing.T) {
	t.Parallel()
	f := setup(t)
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	spki, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}

	// 1. GET /oauth/passkey to obtain registration challenge cookie.
	rec := httptest.NewRecorder()
	f.ServeHTTP(rec, httptest.NewRequest("GET", "/oauth/passkey", nil))
	if rec.Code != 200 {
		t.Fatalf("GET /oauth/passkey = %d", rec.Code)
	}
	var regCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == "h8s-pk-reg" {
			regCookie = c
		}
	}
	if regCookie == nil {
		t.Fatal("missing h8s-pk-reg cookie")
	}

	// 2. POST /oauth/passkey with admin_key and SPKI.
	cdReg, _ := json.Marshal(map[string]string{
		"type":      "webauthn.create",
		"challenge": regCookie.Value,
		"origin":    f.issuer,
	})
	body, _ := json.Marshal(map[string]string{
		"admin_key":   f.admin,
		"name":        "test-touchid",
		"id":          "cred-abc-123",
		"pub":         base64.RawURLEncoding.EncodeToString(spki),
		"client_data": base64.RawURLEncoding.EncodeToString(cdReg),
	})
	req := httptest.NewRequest("POST", "/oauth/passkey", bytes.NewReader(body))
	req.AddCookie(regCookie)
	rec = httptest.NewRecorder()
	f.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("POST /oauth/passkey = %d: %s", rec.Code, rec.Body.String())
	}

	// 3. Approve an OAuth request using Passkey assertion instead of admin_key.
	c := f.registerClient(t, "none")
	regClient, _ := f.auth.lookup(c.ID)
	ver := strings.Repeat("v", 48)
	q := url.Values{
		"client_id":             {c.ID},
		"redirect_uri":          {regClient.Redirects[0]},
		"response_type":         {"code"},
		"code_challenge_method": {"S256"},
		"code_challenge":        {digest(ver)},
		"state":                 {"st1"},
	}
	rec = httptest.NewRecorder()
	f.ServeHTTP(rec, httptest.NewRequest("GET", "/oauth/authorize?"+q.Encode(), nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "pk-btn") {
		t.Fatalf("GET /oauth/authorize = %d, expected passkey button", rec.Code)
	}
	var approvalCookie *http.Cookie
	for _, ck := range rec.Result().Cookies() {
		if ck.Name == "h8s-approval" {
			approvalCookie = ck
		}
	}
	if approvalCookie == nil {
		t.Fatal("missing h8s-approval cookie")
	}

	cdGet, _ := json.Marshal(map[string]string{
		"type":      "webauthn.get",
		"challenge": approvalCookie.Value,
		"origin":    f.issuer,
	})
	rpHash := sha256.Sum256([]byte(f.auth.rpID()))
	authData := append(rpHash[:], 0x05, 0, 0, 0, 1)
	cdHash := sha256.Sum256(cdGet)
	signed := append(append([]byte{}, authData...), cdHash[:]...)
	msgHash := sha256.Sum256(signed)
	sig, err := ecdsa.SignASN1(rand.Reader, priv, msgHash[:])
	if err != nil {
		t.Fatal(err)
	}
	form := url.Values{
		"csrf":                {approvalCookie.Value},
		"domain":              {"all"},
		"passkey_id":          {"cred-abc-123"},
		"passkey_client_data": {base64.RawURLEncoding.EncodeToString(cdGet)},
		"passkey_auth_data":   {base64.RawURLEncoding.EncodeToString(authData)},
		"passkey_sig":         {base64.RawURLEncoding.EncodeToString(sig)},
	}
	req = httptest.NewRequest("POST", "/oauth/authorize", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(approvalCookie)
	rec = httptest.NewRecorder()
	f.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "code=") {
		t.Fatalf("Passkey approve = %d loc=%q body=%s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
}

func TestPasskeyRegChallengesBoundedAt256(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := time.Now()
	f.auth.mu.Lock()
	f.auth.regChallenges = make(map[string]time.Time, 256)
	f.auth.regChallenges["earliest-expiring"] = now.Add(time.Minute)
	for i := 1; i < 256; i++ {
		f.auth.regChallenges[string(rune('a'+i%26))+time.Duration(i).String()] = now.Add(5*time.Minute + time.Duration(i)*time.Second)
	}
	f.auth.mu.Unlock()

	rec := httptest.NewRecorder()
	f.ServeHTTP(rec, httptest.NewRequest("GET", "/oauth/passkey", nil))
	if rec.Code != 200 {
		t.Fatalf("GET /oauth/passkey = %d", rec.Code)
	}
	f.auth.mu.Lock()
	defer f.auth.mu.Unlock()
	if len(f.auth.regChallenges) != 256 {
		t.Fatalf("regChallenges len = %d, want 256", len(f.auth.regChallenges))
	}
	if _, exists := f.auth.regChallenges["earliest-expiring"]; exists {
		t.Fatalf("expected earliest-expiring challenge to be evicted")
	}
}
