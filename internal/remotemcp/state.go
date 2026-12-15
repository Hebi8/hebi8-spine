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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	maxClients  = 128
	accessLife  = time.Hour
	refreshLife = 30 * 24 * time.Hour
)

type client struct {
	ID, Name, Method, SecretHash string
	Redirects                    []string
}

type grant struct {
	Subject, ClientID, Domain, RefreshHash string
	Expires, RefreshExpires                int64
}

// Clients are ordered by registration. The map key is the access-token digest.
// Codes and pending approvals are short-lived and deliberately process-local.
type registry struct {
	Issuer  string
	Clients []client
	Grants  map[string]grant
}

type authorization struct {
	mu              sync.Mutex
	path, adminHash string
	state           registry
	forms, codes    map[string]approval
	failures        int
	nextAttempt     time.Time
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

func openAuthorization(dir, issuer string) (*authorization, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	a := &authorization{
		path:  filepath.Join(dir, "oauth.json"),
		state: registry{Issuer: issuer, Grants: make(map[string]grant)},
		forms: make(map[string]approval), codes: make(map[string]approval),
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
	return g, ok && g.Expires > time.Now().Unix()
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
func (a *authorization) refreshToken(subject, nonce string) string {
	mac := hmac.New(sha256.New, []byte(a.adminHash))
	mac.Write([]byte(subject + "." + nonce))
	return nonce + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (a *authorization) refresh(clientID, token string, now time.Time) (string, grant, error) {
	nonce, _, ok := strings.Cut(token, ".")
	if !ok {
		return "", grant{}, nil
	}
	for key, g := range a.state.Grants {
		if g.ClientID != clientID || g.RefreshExpires <= now.Unix() {
			continue
		}
		if verifies(token, g.RefreshHash) {
			return key, g, nil
		}
		// A genuine but already consumed token signals replay. Retire only
		// this grant, including its current access and refresh credentials.
		if hmac.Equal([]byte(token), []byte(a.refreshToken(g.Subject, nonce))) {
			next := a.state
			next.Grants = maps.Clone(next.Grants)
			delete(next.Grants, key)
			return "", grant{}, a.save(next)
		}
	}
	return "", grant{}, nil
}

func (a *authorization) issue(g grant, previous string, now time.Time) (string, string, error) {
	access, refresh := randomToken(), a.refreshToken(g.Subject, randomToken())
	g.RefreshHash = digest(refresh)
	g.Expires, g.RefreshExpires = now.Add(accessLife).Unix(), now.Add(refreshLife).Unix()
	next := a.state
	next.Grants = maps.Clone(next.Grants)
	delete(next.Grants, previous)
	maps.DeleteFunc(next.Grants, func(_ string, g grant) bool { return g.RefreshExpires <= now.Unix() })
	next.Grants[digest(access)] = g
	return access, refresh, a.save(next)
}
