package daemon

import (
	"crypto/rand"
	"crypto/subtle"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Hebi8/hebi8-spine/desktop/internal/config"
)

const (
	nonceTTL        = 60 * time.Second
	maxNonceEntries = 64
	maxSessions     = 64
)

func validateNumericPort(port string, allowZero bool) error {
	if port == "" {
		return fmt.Errorf("missing port")
	}
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return fmt.Errorf("non-numeric port %q", port)
		}
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		return fmt.Errorf("invalid port %q", port)
	}
	minPort := 1
	if allowZero {
		minPort = 0
	}
	if n < minPort || n > 65535 {
		return fmt.Errorf("port %d out of range [%d..65535]", n, minPort)
	}
	return nil
}

// VerifyLoopbackListen requires 127.0.0.1:PORT with a valid numeric TCP port.
func VerifyLoopbackListen(addr string) (string, error) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		addr = config.DefaultListen
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("invalid listen address %q: %w", addr, err)
	}
	if err := validateNumericPort(port, true); err != nil {
		return "", fmt.Errorf("invalid listen address %q: %w", addr, err)
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || ip != netip.MustParseAddr("127.0.0.1") {
		return "", fmt.Errorf("listen address %q must be 127.0.0.1:PORT", addr)
	}
	return net.JoinHostPort(ip.String(), port), nil
}

func isLoopbackHostHeader(hostHeader string) bool {
	hostHeader = strings.TrimSpace(hostHeader)
	if hostHeader == "" {
		return false
	}
	host := hostHeader
	if h, port, err := net.SplitHostPort(hostHeader); err == nil {
		if validateNumericPort(port, false) != nil {
			return false
		}
		host = h
	} else if strings.Contains(hostHeader, ":") {
		return false
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip == netip.MustParseAddr("127.0.0.1")
}

// checkRequestOrigin blocks DNS rebinding (non-127.0.0.1 Host) and cross-origin / cross-port CSRF.
func checkRequestOrigin(r *http.Request) bool {
	if !isLoopbackHostHeader(r.Host) {
		return false
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	secSite := strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))
	if secSite == "cross-site" {
		return false
	}
	if secSite == "same-site" && origin == "" && r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	if origin == "" {
		return true
	}
	return origin == "http://"+r.Host
}

func checkStaticUIRequest(r *http.Request) bool {
	if !isLoopbackHostHeader(r.Host) {
		return false
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin != "" && origin != "http://"+r.Host {
		return false
	}
	return true
}

type nonceBook struct {
	mu      sync.Mutex
	entries map[string]time.Time
}

func newNonceBook() *nonceBook {
	return &nonceBook{entries: map[string]time.Time{}}
}

func (nb *nonceBook) Issue() string {
	nb.mu.Lock()
	defer nb.mu.Unlock()

	now := time.Now()
	for k, exp := range nb.entries {
		if !exp.After(now) {
			delete(nb.entries, k)
		}
	}
	if len(nb.entries) >= maxNonceEntries {
		var oldestKey string
		var oldestExp time.Time
		for k, exp := range nb.entries {
			if oldestKey == "" || exp.Before(oldestExp) {
				oldestKey, oldestExp = k, exp
			}
		}
		if oldestKey != "" {
			delete(nb.entries, oldestKey)
		}
	}
	n := "spn_" + rand.Text() + rand.Text()
	nb.entries[n] = now.Add(nonceTTL)
	return n
}

func (nb *nonceBook) Consume(nonce string) bool {
	nonce = strings.TrimSpace(nonce)
	if nonce == "" {
		return false
	}
	nb.mu.Lock()
	defer nb.mu.Unlock()

	exp, ok := nb.entries[nonce]
	delete(nb.entries, nonce)
	return ok && exp.After(time.Now())
}

type sessionBook struct {
	mu      sync.Mutex
	entries map[string]time.Time
}

func newSessionBook() *sessionBook {
	return &sessionBook{entries: map[string]time.Time{}}
}

func (sb *sessionBook) Create(ttl time.Duration) string {
	sb.mu.Lock()
	defer sb.mu.Unlock()

	now := time.Now()
	for k, exp := range sb.entries {
		if !exp.After(now) {
			delete(sb.entries, k)
		}
	}
	if len(sb.entries) >= maxSessions {
		var oldestKey string
		var oldestExp time.Time
		for k, exp := range sb.entries {
			if oldestKey == "" || exp.Before(oldestExp) {
				oldestKey, oldestExp = k, exp
			}
		}
		if oldestKey != "" {
			delete(sb.entries, oldestKey)
		}
	}
	tok := "sps_" + rand.Text() + rand.Text()
	sb.entries[tok] = now.Add(ttl)
	return tok
}

func (sb *sessionBook) ValidateExpiry(tok string) (time.Time, bool) {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return time.Time{}, false
	}
	sb.mu.Lock()
	defer sb.mu.Unlock()

	exp, ok := sb.entries[tok]
	if !ok {
		return time.Time{}, false
	}
	if !exp.After(time.Now()) {
		delete(sb.entries, tok)
		return time.Time{}, false
	}
	return exp, true
}

func (sb *sessionBook) Revoke(tok string) {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return
	}
	sb.mu.Lock()
	delete(sb.entries, tok)
	sb.mu.Unlock()
}

func (s *Server) validTokenWithExpiry(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	if subtle.ConstantTimeCompare([]byte(raw), []byte(s.pairingToken)) == 1 {
		return time.Time{}, true
	}
	return s.sessions.ValidateExpiry(raw)
}

func (s *Server) validToken(raw string) bool {
	_, ok := s.validTokenWithExpiry(raw)
	return ok
}

func extractBearer(r *http.Request) string {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if tok, ok := strings.CutPrefix(auth, "Bearer "); ok {
		return strings.TrimSpace(tok)
	}
	return ""
}
