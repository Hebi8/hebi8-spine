package remotemcp

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	maxClients         = 128
	accessLife         = 30 * 24 * time.Hour
	refreshLife        = 365 * 24 * time.Hour
	maxGrantLife       = 90 * 24 * time.Hour
	maxAuthBuckets     = 256
	globalFailLimit    = 32
	globalFailCooldown = 2 * time.Second
)

var errGrantExpired = errors.New("grant exceeded maximum lifetime")

type client struct {
	ID, Name, Method, SecretHash string
	Redirects                    []string
}

type grant struct {
	Subject, ClientID, Domain, RefreshHash string
	Epoch                                  int   `json:",omitempty"`
	Created                                int64 `json:",omitempty"`
	Expires, RefreshExpires                int64
}

// Clients are ordered by registration. The map key is the access-token digest.
// Codes and pending approvals are short-lived and deliberately process-local.
type registry struct {
	Issuer        string
	Clients       []client
	Grants        map[string]grant
	SubjectEpochs map[string]int `json:",omitempty"`
	Passkeys      []passkey      `json:",omitempty"`
}

type authBackoff struct {
	failures    int
	nextAttempt time.Time
	lastFailure time.Time
}

type authorization struct {
	mu                sync.Mutex
	path, adminHash   string
	domains           []string
	nowFn             func() time.Time
	state             registry
	forms, codes      map[string]approval
	regChallenges     map[string]time.Time
	authFailures      map[string]authBackoff
	globalFailures    int
	globalNextAttempt time.Time
}

func (a *authorization) now() time.Time {
	if a.nowFn != nil {
		return a.nowFn()
	}
	return time.Now()
}

func (a *authorization) subjectEpoch(subject string) int {
	return a.state.SubjectEpochs[subject]
}

func parseIP(raw string) netip.Addr {
	s := strings.TrimSpace(raw)
	if s == "" {
		return netip.Addr{}
	}
	if ap, err := netip.ParseAddrPort(s); err == nil {
		return ap.Addr().Unmap()
	}
	if addr, err := netip.ParseAddr(s); err == nil {
		return addr.Unmap()
	}
	return netip.Addr{}
}

func bucketPrefix(addr netip.Addr) string {
	if addr.Is4() {
		return netip.PrefixFrom(addr, 24).Masked().String()
	}
	if addr.Is6() {
		return netip.PrefixFrom(addr, 64).Masked().String()
	}
	return "unknown"
}

func remoteBucket(r *http.Request, fallbackKey string) string {
	addr := parseIP(r.RemoteAddr)
	if addr.IsValid() {
		if !addr.IsLoopback() {
			return bucketPrefix(addr)
		}
		xffValues := r.Header.Values("X-Forwarded-For")
		for i := len(xffValues) - 1; i >= 0; i-- {
			parts := strings.Split(xffValues[i], ",")
			for j := len(parts) - 1; j >= 0; j-- {
				if peer := parseIP(parts[j]); peer.IsValid() {
					return bucketPrefix(peer)
				}
			}
		}
		if realIP := parseIP(r.Header.Get("X-Real-IP")); realIP.IsValid() {
			return bucketPrefix(realIP)
		}
		if fallbackKey != "" {
			return "loopback:" + fallbackKey
		}
		return bucketPrefix(addr)
	}
	host := strings.TrimSpace(r.RemoteAddr)
	if h, _, err := net.SplitHostPort(host); err == nil && h != "" {
		host = h
	}
	if host == "" {
		return "unknown"
	}
	return host
}

func (a *authorization) checkAuthBackoff(bucket string, now time.Time) (time.Duration, bool) {
	var wait time.Duration
	if now.Before(a.globalNextAttempt) {
		wait = a.globalNextAttempt.Sub(now)
	}
	if b, ok := a.authFailures[bucket]; ok && now.Before(b.nextAttempt) {
		if d := b.nextAttempt.Sub(now); d > wait {
			wait = d
		}
	}
	return wait, wait <= 0
}

func (a *authorization) recordAuthFailure(bucket string, now time.Time) {
	if a.authFailures == nil {
		a.authFailures = make(map[string]authBackoff)
	}
	if _, exists := a.authFailures[bucket]; !exists && len(a.authFailures) >= maxAuthBuckets {
		maps.DeleteFunc(a.authFailures, func(_ string, b authBackoff) bool {
			return !now.Before(b.nextAttempt)
		})
		if len(a.authFailures) >= maxAuthBuckets {
			var oldestKey string
			var oldest authBackoff
			first := true
			for k, b := range a.authFailures {
				if first || b.lastFailure.Before(oldest.lastFailure) ||
					(b.lastFailure.Equal(oldest.lastFailure) && b.nextAttempt.Before(oldest.nextAttempt)) {
					oldestKey, oldest, first = k, b, false
				}
			}
			delete(a.authFailures, oldestKey)
		}
	}
	b := a.authFailures[bucket]
	b.nextAttempt = now.Add(time.Second << min(b.failures, 5))
	b.failures++
	b.lastFailure = now
	a.authFailures[bucket] = b
	a.globalFailures++
	if a.globalFailures >= globalFailLimit {
		a.globalNextAttempt = now.Add(globalFailCooldown)
	}
}

func (a *authorization) clearAuthFailure(bucket string) {
	delete(a.authFailures, bucket)
	a.globalFailures = 0
	a.globalNextAttempt = time.Time{}
}

func randomToken() string {
	var buf [32]byte
	rand.Read(buf[:])
	return base64.RawURLEncoding.EncodeToString(buf[:])
}

func digest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func verifies(value, hash string) bool {
	return subtle.ConstantTimeCompare([]byte(digest(value)), []byte(hash)) == 1
}

func privateFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return nil, fmt.Errorf("%s must be a regular file with permissions 0600", filepath.Base(path))
	}
	return os.ReadFile(path)
}

func openAuthorization(dir, issuer string, domains []string) (*authorization, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	if len(domains) == 0 {
		domains = []string{"work", "life"}
	} else {
		domains = slices.Clone(domains)
	}
	a := &authorization{
		path:         filepath.Join(dir, "oauth.json"),
		domains:      domains,
		nowFn:        time.Now,
		state:        registry{Issuer: issuer, Grants: make(map[string]grant)},
		forms:        make(map[string]approval),
		codes:        make(map[string]approval),
		authFailures: make(map[string]authBackoff),
	}
	if data, err := privateFile(a.path); err == nil {
		if err := json.Unmarshal(data, &a.state); err != nil {
			return nil, err
		}
		if a.state.Issuer != issuer {
			return nil, errors.New("OAuth state belongs to another issuer")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	path := filepath.Join(dir, "admin.key")
	key, err := privateFile(path)
	if errors.Is(err, os.ErrNotExist) {
		key = []byte(randomToken())
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return nil, err
		}
		_, err = fmt.Fprintln(f, string(key))
		closeErr := f.Close()
		if err != nil || closeErr != nil {
			return nil, errors.Join(err, closeErr)
		}
	} else if err != nil {
		return nil, err
	}
	admin := strings.TrimSpace(string(key))
	if admin == "" {
		return nil, errors.New("empty admin.key")
	}
	a.adminHash = digest(admin)
	return a, nil
}

// Publish a replacement only after its complete private file is durable.
func (a *authorization) save(next registry) error {
	f, err := os.CreateTemp(filepath.Dir(a.path), ".oauth-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(next)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		return errors.Join(err, closeErr)
	}
	if err = os.Rename(f.Name(), a.path); err != nil {
		return err
	}
	a.state = next
	return nil
}

func (a *authorization) lookup(id string) (client, bool) {
	for _, c := range a.state.Clients {
		if c.ID == id {
			return c, true
		}
	}
	return client{}, false
}

func (a *authorization) access(token string) (grant, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	g, ok := a.state.Grants[digest(token)]
	return g, ok && g.Expires > a.now().Unix() && g.Epoch == a.subjectEpoch(g.Subject)
}

// Keep authorized clients and in-flight code exchanges when recycling the
// oldest unused registration. Never evict a grant to admit an anonymous DCR.
func (a *authorization) addClient(c client, now time.Time) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	next := a.state
	next.Clients = slices.Clone(next.Clients)
	if len(next.Clients) >= maxClients {
		protected := make(map[string]bool)
		for _, g := range next.Grants {
			if g.RefreshExpires > now.Unix() {
				protected[g.ClientID] = true
			}
		}
		for _, code := range a.codes {
			if now.Before(code.until) {
				protected[code.clientID] = true
			}
		}
		i := slices.IndexFunc(next.Clients, func(old client) bool { return !protected[old.ID] })
		if i < 0 {
			return false, nil
		}
		next.Clients = slices.Delete(next.Clients, i, i+1)
	}
	next.Clients = append(next.Clients, c)
	return true, a.save(next)
}

// Authenticate the relationship to the original grant without retaining an
// ever-growing list of spent tokens. A random invalid value cannot revoke it.
func (a *authorization) refreshToken(subject string, epoch int, nonce string) string {
	mac := hmac.New(sha256.New, []byte(a.adminHash))
	if epoch == 0 {
		mac.Write([]byte(subject + "." + nonce))
	} else {
		fmt.Fprintf(mac, "%s.%d.%s", subject, epoch, nonce)
	}
	return nonce + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (a *authorization) refresh(clientID, token string, now time.Time) (string, grant, error) {
	nonce, _, ok := strings.Cut(token, ".")
	if !ok {
		return "", grant{}, nil
	}
	maxLifeSec := int64(maxGrantLife.Seconds())
	for key, g := range a.state.Grants {
		if g.ClientID != clientID || g.RefreshExpires <= now.Unix() {
			continue
		}
		if g.Epoch != a.subjectEpoch(g.Subject) {
			continue
		}
		if g.Created > 0 && now.Unix() >= g.Created+maxLifeSec {
			continue
		}
		// Accept both the current refresh token and any genuine HMAC-bound
		// token for this subject so concurrent distributed refreshes never
		// self-revoke an active grant.
		if verifies(token, g.RefreshHash) || hmac.Equal([]byte(token), []byte(a.refreshToken(g.Subject, g.Epoch, nonce))) {
			return key, g, nil
		}
	}
	return "", grant{}, nil
}

func (a *authorization) findTokenSubjects(clientID, token string, now time.Time) map[string]bool {
	if token == "" {
		return nil
	}
	found := make(map[string]bool)
	if g, ok := a.state.Grants[digest(token)]; ok && (clientID == "" || g.ClientID == clientID) {
		found[g.Subject] = true
		return found
	}
	nonce, _, ok := strings.Cut(token, ".")
	if !ok {
		return found
	}
	maxLifeSec := int64(maxGrantLife.Seconds())
	for _, g := range a.state.Grants {
		if clientID != "" {
			if g.ClientID != clientID || g.RefreshExpires <= now.Unix() || g.Epoch != a.subjectEpoch(g.Subject) {
				continue
			}
			if g.Created > 0 && now.Unix() >= g.Created+maxLifeSec {
				continue
			}
		}
		if verifies(token, g.RefreshHash) || hmac.Equal([]byte(token), []byte(a.refreshToken(g.Subject, g.Epoch, nonce))) {
			found[g.Subject] = true
		}
	}
	return found
}

func (a *authorization) revokeSubjects(subjects map[string]bool) (int, error) {
	if len(subjects) == 0 {
		return 0, nil
	}
	matched := make(map[string]bool)
	for _, g := range a.state.Grants {
		if subjects[g.Subject] {
			matched[g.Subject] = true
		}
	}
	for subj := range subjects {
		if _, ok := a.state.SubjectEpochs[subj]; ok {
			matched[subj] = true
		}
	}
	if len(matched) == 0 {
		return 0, nil
	}
	next := a.state
	next.SubjectEpochs = maps.Clone(next.SubjectEpochs)
	if next.SubjectEpochs == nil {
		next.SubjectEpochs = make(map[string]int, len(matched))
	}
	for subj := range matched {
		next.SubjectEpochs[subj]++
	}
	next.Grants = maps.Clone(next.Grants)
	maps.DeleteFunc(next.Grants, func(_ string, g grant) bool { return matched[g.Subject] })
	if err := a.save(next); err != nil {
		return 0, err
	}
	return len(matched), nil
}

func (a *authorization) issue(g grant, previous, keepRefresh string, now time.Time) (string, string, int, error) {
	if g.Created <= 0 {
		g.Created = now.Unix()
	}
	maxExp := g.Created + int64(maxGrantLife.Seconds())
	refreshExp := min(now.Add(refreshLife).Unix(), maxExp)
	if refreshExp <= now.Unix() {
		return "", "", 0, errGrantExpired
	}
	accessExp := min(now.Add(accessLife).Unix(), refreshExp)
	expiresIn := int(accessExp - now.Unix())
	access := randomToken()
	refresh := keepRefresh
	if refresh == "" {
		refresh = a.refreshToken(g.Subject, g.Epoch, randomToken())
	}
	g.RefreshHash = digest(refresh)
	g.Expires, g.RefreshExpires = accessExp, refreshExp
	next := a.state
	next.Grants = maps.Clone(next.Grants)
	maps.DeleteFunc(next.Grants, func(_ string, existing grant) bool { return existing.RefreshExpires <= now.Unix() })
	// Keep an unexpired previous access token alive briefly so concurrent
	// refreshes do not break in-flight requests, capping per-subject grants.
	if previous != "" {
		if prev, ok := next.Grants[previous]; ok && prev.Expires <= now.Unix() {
			delete(next.Grants, previous)
		}
	}
	// Cap active grants per subject to 4 by pruning oldest expiry first,
	// and ensure sibling legacy grants inherit the anchored Created horizon.
	var same []string
	for k, existing := range next.Grants {
		if existing.Subject == g.Subject {
			if existing.Created <= 0 {
				existing.Created = g.Created
				existing.RefreshExpires = min(existing.RefreshExpires, maxExp)
				existing.Expires = min(existing.Expires, existing.RefreshExpires)
				next.Grants[k] = existing
			}
			same = append(same, k)
		}
	}
	for len(same) >= 4 {
		oldestIdx := 0
		for i := 1; i < len(same); i++ {
			if next.Grants[same[i]].Expires < next.Grants[same[oldestIdx]].Expires {
				oldestIdx = i
			}
		}
		delete(next.Grants, same[oldestIdx])
		same = slices.Delete(same, oldestIdx, oldestIdx+1)
	}
	next.Grants[digest(access)] = g
	return access, refresh, expiresIn, a.save(next)
}
