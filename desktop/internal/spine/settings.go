package spine

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/Hebi8/hebi8-spine/desktop/internal/config"
	sdk "github.com/Hebi8/hebi8-spine/pkg/spine"
)

// WebAccount mirrors hebi8-spine's config.json web_accounts route schema.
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

type Bridge struct {
	paths     config.Paths
	h8sBinMu  sync.RWMutex
	h8sBin    string
	h8cBinMu  sync.RWMutex
	h8cBin    string
	reader    *sdk.Reader
	editMu    sync.Mutex
	compileMu sync.Mutex
	hooksMu   sync.Mutex
}

func NewBridge(paths config.Paths) *Bridge {
	return &Bridge{
		paths:  paths,
		h8sBin: paths.H8SBin,
		h8cBin: paths.H8CBin,
		reader: sdk.NewSnapshotReader(paths.H8SSnapshotDB(), nil),
	}
}

func (b *Bridge) H8SBin() string {
	b.h8sBinMu.RLock()
	defer b.h8sBinMu.RUnlock()
	return b.h8sBin
}

func (b *Bridge) H8CBin() string {
	b.h8cBinMu.RLock()
	defer b.h8cBinMu.RUnlock()
	return b.h8cBin
}

func (b *Bridge) Paths() config.Paths {
	p := b.paths
	p.H8SBin = b.H8SBin()
	p.H8CBin = b.H8CBin()
	return p
}

func (b *Bridge) SetH8SBin(binPath string) {
	binPath = strings.TrimSpace(binPath)
	if binPath == "" {
		return
	}
	b.h8sBinMu.Lock()
	b.h8sBin = binPath
	b.h8sBinMu.Unlock()
}

func (b *Bridge) SetH8CBin(binPath string) {
	binPath = strings.TrimSpace(binPath)
	if binPath == "" {
		return
	}
	b.h8cBinMu.Lock()
	b.h8cBin = binPath
	b.h8cBinMu.Unlock()
}

func (b *Bridge) Close() error { return b.reader.Close() }

type DomainRoute struct {
	Pattern string `json:"pattern"`
	Domain  string `json:"domain"`
}

type Settings struct {
	Profile         string              `json:"profile"`
	Topology        string              `json:"topology,omitempty"`
	Domains         []string            `json:"domains"`
	DefaultDomain   string              `json:"default_domain"`
	ScopeVisibility map[string][]string `json:"scope_visibility"`
	DomainRoutes    []DomainRoute       `json:"domain_routes,omitempty"`
	Quotas          map[string]int      `json:"quotas"`
	WebAccounts     []WebAccount        `json:"web_accounts,omitempty"`
}

func matchScopePattern(pattern, scope string) bool {
	if pattern == "*" {
		return true
	}
	if strings.HasSuffix(pattern, "*") {
		return strings.HasPrefix(scope, strings.TrimSuffix(pattern, "*"))
	}
	return pattern == scope
}

// VisibleDomains mirrors hebi8-spine Config.VisibleDomains: exact match > longest wildcard prefix > all Domains.
func (s Settings) VisibleDomains(scope string) []string {
	if doms, ok := s.ScopeVisibility[scope]; ok && len(doms) > 0 {
		return append([]string(nil), doms...)
	}
	bestLen := -1
	var bestPat string
	for pat := range s.ScopeVisibility {
		if !strings.HasSuffix(pat, "*") {
			continue
		}
		if matchScopePattern(pat, scope) {
			prefixLen := len(pat) - 1
			if prefixLen > bestLen || (prefixLen == bestLen && pat < bestPat) {
				bestLen = prefixLen
				bestPat = pat
			}
		}
	}
	if bestLen >= 0 {
		return append([]string(nil), s.ScopeVisibility[bestPat]...)
	}
	return append([]string(nil), s.Domains...)
}

// ValidateAccountLens verifies that an account route satisfies hebi8-spine's WebAccount.Lens rules.
func (s Settings) ValidateAccountLens(a WebAccount) error {
	if err := validateWebIdentity(a.Provider, a.AccountKey, !a.Discovered); err != nil {
		return err
	}
	if a.Discovered {
		if a.Scope != "" || a.Domain != "" || a.InjectMode != "" || a.CompilePolicy != "" {
			return errors.New("discovered account cannot carry route overrides")
		}
		return nil
	}
	switch a.InjectMode {
	case "", "auto", "manual", "off":
	default:
		return fmt.Errorf("invalid inject_mode %q (expected auto|manual|off)", a.InjectMode)
	}
	switch a.CompilePolicy {
	case "", "compile", "archive_only":
	default:
		return fmt.Errorf("invalid compile_policy %q (expected compile|archive_only)", a.CompilePolicy)
	}
	scope := strings.TrimSpace(a.Scope)
	if scope == "" {
		scope = "workspace:general"
	}
	if strings.ContainsFunc(scope, unicode.IsControl) || strings.ContainsAny(scope, "<>") {
		return fmt.Errorf("invalid scope %q", scope)
	}
	visible := s.VisibleDomains(scope)
	domain := strings.TrimSpace(a.Domain)
	if domain != "" {
		if !slices.Contains(s.Domains, domain) {
			return fmt.Errorf("domain %q is not in configured domains %v", domain, s.Domains)
		}
		if !slices.Contains(visible, domain) {
			return fmt.Errorf("domain %q is not allowed in scope %q (visible: %v)", domain, scope, visible)
		}
		return nil
	}
	var resolved string
	for _, r := range s.DomainRoutes {
		if matchScopePattern(r.Pattern, scope) && slices.Contains(visible, r.Domain) {
			resolved = r.Domain
			break
		}
	}
	if resolved == "" && strings.HasPrefix(scope, "repo:") && slices.Contains(visible, "work") {
		resolved = "work"
	}
	if resolved == "" && slices.Contains(visible, s.DefaultDomain) {
		resolved = s.DefaultDomain
	}
	if resolved == "" && len(visible) > 0 {
		resolved = visible[0]
	}
	if resolved == "" {
		resolved = s.DefaultDomain
	}
	if !slices.Contains(visible, resolved) {
		return fmt.Errorf("domain %q not visible in %q", resolved, scope)
	}
	return nil
}

// ResolveWebRoute selects exact, provider-wide, cross-provider, then global defaults.
func (s Settings) ResolveWebRoute(provider, key string) WebAccount {
	best := -1
	var route WebAccount
	var label string
	for _, a := range s.WebAccounts {
		if (a.Provider != provider && a.Provider != "*") || (a.AccountKey != key && a.AccountKey != "*") {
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
	if strings.TrimSpace(route.Scope) == "" {
		route.Scope = "workspace:general"
	}
	return route
}

func validateWebIdentity(provider, key string, wildcard bool) error {
	if provider != "gemini" && provider != "chatgpt" && provider != "claude" && !(wildcard && provider == "*") {
		return errors.New("invalid web provider")
	}
	if key == "" || (!wildcard && key == "*") || key == "." || key == ".." || strings.TrimSpace(key) != key ||
		strings.ContainsAny(key, `/\`) || strings.ContainsFunc(key, unicode.IsControl) {
		return errors.New("invalid web identifier")
	}
	return nil
}

func (b *Bridge) LoadSettings() (Settings, error) {
	var cfg Settings
	hasExplicitScopeVis := false
	raw, err := os.ReadFile(b.paths.H8SConfigFile())
	if err == nil {
		var rawMap map[string]json.RawMessage
		if merr := json.Unmarshal(raw, &rawMap); merr == nil {
			_, hasExplicitScopeVis = rawMap["scope_visibility"]
		}
		err = json.Unmarshal(raw, &cfg)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return cfg, err
	}
	if cfg.Profile == "" {
		cfg.Profile = "companion"
	}
	if len(cfg.Domains) == 0 {
		if cfg.Profile == "craft" {
			cfg.Domains = []string{"work"}
		} else {
			cfg.Domains = []string{"work", "life"}
		}
	}
	if cfg.DefaultDomain == "" {
		if cfg.Profile == "craft" {
			cfg.DefaultDomain = "work"
		} else {
			cfg.DefaultDomain = "life"
		}
	}
	if !hasExplicitScopeVis && cfg.ScopeVisibility == nil {
		if slices.Contains(cfg.Domains, "work") {
			cfg.ScopeVisibility = map[string][]string{"repo:*": {"work"}}
		} else {
			cfg.ScopeVisibility = map[string][]string{}
		}
	} else if cfg.ScopeVisibility == nil {
		cfg.ScopeVisibility = map[string][]string{}
	}
	if cfg.Quotas == nil {
		cfg.Quotas = map[string]int{}
	}
	if cfg.Quotas["self_max_runes"] <= 0 {
		cfg.Quotas["self_max_runes"] = 350
	}
	if cfg.Quotas["counterpart_max_runes"] <= 0 {
		cfg.Quotas["counterpart_max_runes"] = 450
	}
	return cfg, nil
}
