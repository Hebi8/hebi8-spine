package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"strings"
	"unicode"

	"github.com/Hebi8/hebi8-spine/internal/lock"
)

const DefaultWebListen = "127.0.0.1:17880"

// ErrInvalidWebAccount marks web_accounts validation errors so callers can distinguish
// client input errors (400) from storage/IO failures (500).
var ErrInvalidWebAccount = errors.New("invalid web account")

type WebConfig struct {
	Listen    string `json:"listen,omitempty"`
	TokenFile string `json:"token_file,omitempty"`
}

type WebAccount struct {
	Provider      string `json:"provider"`
	AccountKey    string `json:"account_key"`
	Label         string `json:"label,omitempty"`
	InjectMode    string `json:"inject_mode,omitempty"`
	Scope         string `json:"scope,omitempty"`
	Domain        string `json:"domain,omitempty"`
	CompilePolicy string `json:"compile_policy,omitempty"`
	Discovered    bool   `json:"discovered,omitempty"`
}

func ValidateWebListen(addr string) error {
	ap, err := netip.ParseAddrPort(addr)
	if err != nil || ap.Addr() != netip.MustParseAddr("127.0.0.1") {
		return fmt.Errorf("web listen address must be 127.0.0.1:PORT")
	}
	return nil
}

// ValidateWebIdentity accepts opaque account and conversation IDs, never paths.
func ValidateWebIdentity(provider, key string) error {
	return validateWebIdentity(provider, key, false)
}

func validateWebIdentity(provider, key string, wildcard bool) error {
	if provider != "gemini" && provider != "chatgpt" && provider != "claude" && !(wildcard && provider == "*") {
		return fmt.Errorf("invalid web provider")
	}
	if key == "" || (!wildcard && key == "*") || key == "." || key == ".." || strings.TrimSpace(key) != key ||
		strings.ContainsAny(key, `/\`) || strings.ContainsFunc(key, unicode.IsControl) {
		return fmt.Errorf("invalid web identifier")
	}
	return nil
}

func (a WebAccount) Lens(c *Config) (scope, domain string, err error) {
	scope = strings.TrimSpace(a.Scope)
	if scope == "" {
		scope = "workspace:general"
	}
	if strings.ContainsFunc(scope, unicode.IsControl) || strings.ContainsAny(scope, "<>") {
		return "", "", fmt.Errorf("invalid web scope")
	}
	domain, err = c.ResolveDomain(scope, a.Domain)
	if err == nil && !c.IsDomainVisible(scope, domain) {
		err = fmt.Errorf("domain %q not visible in %q", domain, scope)
	}
	return scope, domain, err
}

func (c *Config) validateWeb() error {
	if c.Web.Listen != "" {
		if err := ValidateWebListen(c.Web.Listen); err != nil {
			return err
		}
	}
	seen := map[[2]string]bool{}
	for i, a := range c.WebAccounts {
		key := [2]string{a.Provider, a.AccountKey}
		if seen[key] {
			return fmt.Errorf("duplicate web_accounts entry at index %d", i)
		}
		seen[key] = true
		if err := validateWebIdentity(a.Provider, a.AccountKey, !a.Discovered); err != nil {
			return fmt.Errorf("web_accounts[%d]: %w", i, err)
		}
		if a.Discovered && (a.Scope != "" || a.Domain != "" || a.InjectMode != "" || a.CompilePolicy != "") {
			return fmt.Errorf("discovered account must be a concrete identity without overrides")
		}
		switch a.InjectMode {
		case "", "auto", "manual", "off":
		default:
			return fmt.Errorf("invalid inject_mode (expected auto|manual|off)")
		}
		switch a.CompilePolicy {
		case "", "compile", "archive_only":
		default:
			return fmt.Errorf("invalid compile_policy (expected compile|archive_only)")
		}
		if _, _, err := a.Lens(c); err != nil {
			return fmt.Errorf("web_accounts[%d]: %w", i, err)
		}
	}
	return nil
}

// WebRoute selects exact, provider-wide, cross-provider, then global defaults.
// Discovery records the identity only, so subsequent changes to defaults apply.
func (c *Config) WebRoute(provider, key string) WebAccount {
	best := -1
	var route WebAccount
	var label string
	for _, a := range c.WebAccounts {
		if a.Provider != provider && a.Provider != "*" || a.AccountKey != key && a.AccountKey != "*" {
			continue
		}
		score := 0
		if a.Provider == provider {
			score += 2
		}
		if a.AccountKey == key {
			score++
		}
		if score == 3 {
			label = a.Label
		}
		if !a.Discovered && score > best {
			route, best = a, score
		}
	}
	route.Provider, route.AccountKey, route.Label = provider, key, label
	route.Discovered = best < 3 && provider != "*" && key != "*"
	if route.InjectMode == "" {
		route.InjectMode = "manual"
	}
	if route.CompilePolicy == "" {
		route.CompilePolicy = "compile"
	}
	return route
}

// CanFillLabel lets a hydrated profile complete a previously anonymous discovery.
func (a WebAccount) CanFillLabel(next WebAccount) bool {
	return a.Discovered && next.Discovered && a.Label == "" && next.Label != ""
}

// UpsertWebAccount patches only the relevant route in the on-disk JSON. Keep
// unrelated keys (including fields from newer clients) and never persist flags.
// Passive auto-discovery (a.Discovered=true) only fills an empty label on an
// existing discovered stub and never overwrites an explicit route.
func UpsertWebAccount(path string, a WebAccount) (*Config, error) {
	return upsertWebAccount(path, a, false)
}

// SaveWebAccount applies an explicit user edit to a single web_accounts entry
// while preserving route inheritance for discovered accounts and keeping all
// unrelated top-level and sibling account JSON fields intact.
func SaveWebAccount(path string, a WebAccount) (*Config, error) {
	return upsertWebAccount(path, a, true)
}

func upsertWebAccount(path string, a WebAccount, explicitEdit bool) (*Config, error) {
	fl, err := lock.AcquireExclusive(path + ".lock")
	if err != nil {
		return nil, err
	}
	defer fl.Close()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		data = []byte("{}")
	} else if err != nil {
		return nil, err
	}
	cfg, err := Parse(data)
	if err != nil {
		return nil, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	var rows []json.RawMessage
	if b := raw["web_accounts"]; b != nil {
		if err := json.Unmarshal(b, &rows); err != nil {
			return nil, err
		}
	}
	i := 0
	for ; i < len(cfg.WebAccounts); i++ {
		existing := cfg.WebAccounts[i]
		if existing.Provider == a.Provider && existing.AccountKey == a.AccountKey {
			if a == existing {
				return cfg, nil
			}
			if a.Discovered {
				if !existing.Discovered {
					return cfg, nil
				}
				if !explicitEdit && !existing.CanFillLabel(a) {
					return cfg, nil
				}
			} else if !explicitEdit && a.Label == "" {
				a.Label = existing.Label
			}
			break
		}
	}
	if i == len(rows) {
		rows = append(rows, nil)
		cfg.WebAccounts = append(cfg.WebAccounts, a)
	}
	cfg.WebAccounts[i] = a
	if err := cfg.validateWeb(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidWebAccount, err)
	}
	rows[i], err = json.Marshal(a)
	if err != nil {
		return nil, err
	}
	raw["web_accounts"], err = json.Marshal(rows)
	if err != nil {
		return nil, err
	}
	if err := saveJSON(path, raw); err != nil {
		return nil, err
	}
	return cfg, nil
}

// DeleteWebAccount removes a single (provider, account_key) route from the on-disk JSON
// while preserving unrelated keys (including fields from newer clients).
func DeleteWebAccount(path, provider, accountKey string) (*Config, error) {
	provider = strings.TrimSpace(provider)
	accountKey = strings.TrimSpace(accountKey)
	if err := validateWebIdentity(provider, accountKey, true); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidWebAccount, err)
	}
	fl, err := lock.AcquireExclusive(path + ".lock")
	if err != nil {
		return nil, err
	}
	defer fl.Close()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Parse([]byte("{}"))
	}
	if err != nil {
		return nil, err
	}
	cfg, err := Parse(data)
	if err != nil {
		return nil, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	var rows []json.RawMessage
	if b := raw["web_accounts"]; b != nil {
		if err := json.Unmarshal(b, &rows); err != nil {
			return nil, err
		}
	}
	idx := -1
	for i, existing := range cfg.WebAccounts {
		if existing.Provider == provider && existing.AccountKey == accountKey {
			idx = i
			break
		}
	}
	if idx < 0 {
		return cfg, nil
	}
	cfg.WebAccounts = append(cfg.WebAccounts[:idx], cfg.WebAccounts[idx+1:]...)
	if idx < len(rows) {
		rows = append(rows[:idx], rows[idx+1:]...)
	}
	raw["web_accounts"], err = json.Marshal(rows)
	if err != nil {
		return nil, err
	}
	if err := saveJSON(path, raw); err != nil {
		return nil, err
	}
	return cfg, nil
}
