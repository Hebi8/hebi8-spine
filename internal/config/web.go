package config

import (
	"crypto/sha256"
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

type WebConfig struct {
	Listen    string `json:"listen,omitempty"`
	TokenFile string `json:"token_file,omitempty"`
}

// WebArchive pins one conversation or newly submitted chats to one origin. It is
// independent of account discovery and cannot be enabled by the extension.
type WebArchive struct {
	Provider       string `json:"provider"`
	AccountKey     string `json:"account_key"`
	ConversationID string `json:"conversation_id,omitempty"`
	NewOnly        bool   `json:"new_only,omitempty"`
	NodeID         string `json:"node_id"`
}

// A compiler on a different node can resolve the account lens without
// replicating raw account names, thread IDs or an enrollment index.
func (a WebArchive) prefix() string {
	sum := sha256.Sum256([]byte(a.Provider + "\x00" + a.AccountKey))
	return fmt.Sprintf("webchat:%x", sum[:16])
}

func (a WebArchive) Key() string {
	sum := sha256.Sum256([]byte(a.ConversationID))
	return fmt.Sprintf("%s%x", a.prefix(), sum[:16])
}

func (a WebArchive) Matches(node, key string) bool {
	if node != a.NodeID {
		return false
	}
	if a.NewOnly {
		return len(key) == len("webchat:")+64 && strings.HasPrefix(key, a.prefix())
	}
	return key == a.Key()
}

func (c *Config) WebArchiveFor(provider, account, thread string) (WebArchive, bool) {
	var opt WebArchive
	for _, a := range c.WebArchives {
		if a.Provider != provider || a.AccountKey != account {
			continue
		}
		if a.NewOnly {
			opt = a
		} else if a.ConversationID == thread {
			return a, true
		}
	}
	return opt, opt.NewOnly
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
	owners := map[string]bool{}
	origins := map[string]string{}
	for i, a := range c.WebArchives {
		if node := origins[a.prefix()]; node != "" && node != a.NodeID {
			return fmt.Errorf("web_archives[%d]: one h8c origin per account", i)
		}
		origins[a.prefix()] = a.NodeID
		if c.Source.Driver != "h8c" || a.Provider != "gemini" || ValidateWebIdentity(a.Provider, a.AccountKey) != nil ||
			(a.NewOnly && a.ConversationID != "") || (!a.NewOnly && ValidateWebIdentity(a.Provider, a.ConversationID) != nil) || ValidateWebIdentity(a.Provider, a.NodeID) != nil ||
			strings.HasPrefix(a.ConversationID, "temporary-") || owners[a.Key()] {
			return fmt.Errorf("web_archives[%d]: expected a Gemini account, an h8c node and either new_only or a unique conversation", i)
		}
		owners[a.Key()] = true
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
func UpsertWebAccount(path string, a WebAccount) (*Config, error) {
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
			if a == existing || (a.Discovered && !existing.CanFillLabel(a)) {
				return cfg, nil
			}
			if a.Label == "" {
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
		return nil, err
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
