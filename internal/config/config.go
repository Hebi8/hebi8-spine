package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

const (
	ProfileCompanion = "companion"
	ProfileCraft     = "craft"
	ProfileCustom    = "custom"

	TopologyLocal   = "local"
	TopologyHubEdge = "hub-edge"

	SyncTransportLocal = "local"
	SyncTransportHTTP  = "http"
	SyncTransportSSH   = "ssh"
	SyncTransportNone  = "none"

	DefaultCounterpartHeading = "[协作理解 · counterpart]"
)

// DomainRoute maps an exact scope or wildcard prefix (e.g. "board:*", "repo:*") to a domain.
type DomainRoute struct {
	Pattern string `json:"pattern"`
	Domain  string `json:"domain"`
}

// DomainRoutes supports JSON unmarshaling from either an ordered list of {pattern|scope, domain}
// objects or a JSON object map {"pattern": "domain"}.
type DomainRoutes []DomainRoute

func (dr *DomainRoutes) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*dr = nil
		return nil
	}
	switch trimmed[0] {
	case '[':
		var raw []struct {
			Pattern string `json:"pattern"`
			Scope   string `json:"scope"`
			Domain  string `json:"domain"`
		}
		if err := json.Unmarshal(trimmed, &raw); err != nil {
			return fmt.Errorf("parse domain_routes array: %w", err)
		}
		out := make([]DomainRoute, 0, len(raw))
		for _, item := range raw {
			pat := strings.TrimSpace(item.Pattern)
			if pat == "" {
				pat = strings.TrimSpace(item.Scope)
			}
			out = append(out, DomainRoute{
				Pattern: pat,
				Domain:  strings.TrimSpace(item.Domain),
			})
		}
		*dr = out
		return nil
	case '{':
		var m map[string]string
		if err := json.Unmarshal(trimmed, &m); err != nil {
			return fmt.Errorf("parse domain_routes object: %w", err)
		}
		out := make([]DomainRoute, 0, len(m))
		for pat, dom := range m {
			out = append(out, DomainRoute{
				Pattern: strings.TrimSpace(pat),
				Domain:  strings.TrimSpace(dom),
			})
		}
		// Sort deterministically: exact matches first, then longest prefix, then lexicographical.
		sort.Slice(out, func(i, j int) bool {
			wi := strings.HasSuffix(out[i].Pattern, "*")
			wj := strings.HasSuffix(out[j].Pattern, "*")
			if wi != wj {
				return !wi
			}
			if len(out[i].Pattern) != len(out[j].Pattern) {
				return len(out[i].Pattern) > len(out[j].Pattern)
			}
			return out[i].Pattern < out[j].Pattern
		})
		*dr = out
		return nil
	default:
		return fmt.Errorf("domain_routes must be JSON array or object")
	}
}

// PathRule maps a local filesystem path prefix (supporting ~/) to an explicit scope.
type PathRule struct {
	Path  string `json:"path"`
	Scope string `json:"scope"`
}

// ScopeExtractRegex extracts a custom scope from text or paths using RE2 capture substitution.
type ScopeExtractRegex struct {
	Pattern       string `json:"pattern"`
	ScopeTemplate string `json:"scope_template"`
}

// QuotasConfig is the single source of truth for tunable text and count limits (doc 01 §III.1).
type QuotasConfig struct {
	RootMaxRunes               int `json:"root_max_runes"`
	SelfMaxRunes               int `json:"self_max_runes"`
	SelfMaxLines               int `json:"self_max_lines"`
	SelfMaxChangedLines        int `json:"self_max_changed_lines"`
	SelfCooldownHours          int `json:"self_cooldown_hours"`
	CounterpartMaxRunes        int `json:"counterpart_max_runes"`
	CounterpartMaxLines        int `json:"counterpart_max_lines"`
	CounterpartMaxChangedLines int `json:"counterpart_max_changed_lines"`
	CounterpartCooldownHours   int `json:"counterpart_cooldown_hours"`

	SlotStatementMaxRunes int `json:"slot_statement_max_runes"`
	SlotPremiseMaxRunes   int `json:"slot_premise_max_runes"`
	SlotActiveMaxCount    int `json:"slot_active_max_count"`
	RedlineBudgetTokens   int `json:"redline_budget_tokens"`

	OpenWorkSummaryMaxRunes  int `json:"open_work_summary_max_runes"`
	OpenWorkNextStepMaxRunes int `json:"open_work_next_step_max_runes"`
	OpenWorkStaleHours       int `json:"open_work_stale_hours"`
	OpenWorkAutoDoneDays     int `json:"open_work_auto_done_days"`

	TrunkL0MaxRunes     int `json:"trunk_l0_max_runes"`
	TrunkL1MaxRunes     int `json:"trunk_l1_max_runes"`
	TrunkL2MaxRunes     int `json:"trunk_l2_max_runes"`
	TrunkPinnedMaxCount int `json:"trunk_pinned_max_count"`

	NoteTitleMaxRunes           int `json:"note_title_max_runes"`
	NoteDecisionMaxRunes        int `json:"note_decision_max_runes"`
	NoteTechWhyMaxRunes         int `json:"note_tech_why_max_runes"`
	NoteHumanQuoteMaxRunes      int `json:"note_human_quote_max_runes"`
	NotePremiseMaxRunes         int `json:"note_premise_max_runes"`
	NotePainSummaryMaxRunes     int `json:"note_pain_summary_max_runes"`
	NoteRetractedReasonMaxRunes int `json:"note_retracted_reason_max_runes"`

	MarkLessonMaxRunes int `json:"mark_lesson_max_runes"`

	ThreadFieldMaxRunes      int `json:"thread_field_max_runes"`
	ThreadResolutionMaxRunes int `json:"thread_resolution_max_runes"`
	ThreadOpenMaxCount       int `json:"thread_open_max_count"`
	ThreadDormantDays        int `json:"thread_dormant_days"`

	ProposalSummaryMaxRunes    int `json:"proposal_summary_max_runes"`
	ProposalResolutionMaxRunes int `json:"proposal_resolution_max_runes"`
	ProposalPendingMaxCount    int `json:"proposal_pending_max_count"`
	ProposalExpireDays         int `json:"proposal_expire_days"`
	ProposalRejectCooldownDays int `json:"proposal_reject_cooldown_days"`
}

// BudgetsConfig defines opening token caps per profile/mode and per section.
type BudgetsConfig struct {
	CompanionTotal int `json:"companion_total"`
	CraftTotal     int `json:"craft_total"`
	WorkerTotal    int `json:"worker_total"`
	RedlineMax     int `json:"redline_max"`
	Section1Max    int `json:"section1_max"`
	Section2Max    int `json:"section2_max"`
	Section3Max    int `json:"section3_max"`
	TailRecallMax  int `json:"tail_recall_max,omitempty"`
}

// SourceConfig configures M2 transcript ingestion (forward-compatible).
type SourceConfig struct {
	Driver         string   `json:"driver,omitempty"`
	ControlSock    string   `json:"control_sock,omitempty"`
	JSONLDir       string   `json:"jsonl_dir,omitempty"`
	Since          string   `json:"since,omitempty"`
	QuietWindowMin int      `json:"quiet_window_min,omitempty"`
	IgnoreApps     []string `json:"ignore_apps,omitempty"`
}

// LLMConfig configures the thin M2 cold-path generator (forward-compatible).
type LLMConfig struct {
	Driver     string   `json:"driver,omitempty"`
	BaseURL    string   `json:"base_url,omitempty"`
	Model      string   `json:"model,omitempty"`
	APIKeyEnv  string   `json:"api_key_env,omitempty"`
	Command    []string `json:"command,omitempty"`
	TimeoutSec int      `json:"timeout_sec,omitempty"`
}

// EnvelopeRulesConfig holds declarative host rules applied to native CLI envelopes.
type EnvelopeRulesConfig struct {
	IgnoreFirstMessageRegex    string   `json:"ignore_first_message_regex,omitempty"`
	WorkerFirstMessageRegex    string   `json:"worker_first_message_regex,omitempty"`
	AgentMessageRegexes        []string `json:"agent_message_regexes,omitempty"`
	SystemMessageRegexes       []string `json:"system_message_regexes,omitempty"`
	ScheduledFirstMessageRegex string   `json:"scheduled_first_message_regex,omitempty"`
	StripBlockRegexes          []string `json:"strip_block_regexes,omitempty"`
	ContextSplitMarkers        []string `json:"context_split_markers,omitempty"`
	StripPrefixRegexes         []string `json:"strip_prefix_regexes,omitempty"`
	StripSuffixMarkers         []string `json:"strip_suffix_markers,omitempty"`
	RedirectPatterns           []string `json:"redirect_patterns,omitempty"`
	DecisionPatterns           []string `json:"decision_patterns,omitempty"`
}

// SyncConfig defines unidirectional Client -> Hub sync transport settings.
type SyncConfig struct {
	Transport     string `json:"transport,omitempty"`
	URL           string `json:"url,omitempty"`
	SSHTarget     string `json:"ssh_target,omitempty"`
	RemoteCommand string `json:"remote_command,omitempty"`
	TokenFile     string `json:"token_file,omitempty"`
}

// Config is the complete h8s config.json schema (M1 + M2 forward-compatible).
type Config struct {
	Profile             string `json:"profile"`
	PersonaCore         bool   `json:"persona_core"`
	EnableTrunk         bool   `json:"enable_trunk"`
	EnableMarks         bool   `json:"enable_marks"`
	EnableSelfIteration bool   `json:"enable_self_iteration"`
	CounterpartHeading  string `json:"counterpart_heading,omitempty"`

	Topology string `json:"topology"`
	NodeID   string `json:"node_id,omitempty"`
	NodeName string `json:"node_name,omitempty"`
	Timezone string `json:"timezone"`

	Domains         []string            `json:"domains"`
	DefaultDomain   string              `json:"default_domain"`
	DomainRoutes    DomainRoutes        `json:"domain_routes,omitempty"`
	ScopeVisibility map[string][]string `json:"scope_visibility"`

	PathRules           []PathRule          `json:"path_rules,omitempty"`
	ScopeEnvVars        []string            `json:"scope_env_vars,omitempty"`
	ScopeExtractRegexes []ScopeExtractRegex `json:"scope_extract_regexes,omitempty"`
	HostInstanceIDEnvs  []string            `json:"host_instance_id_envs,omitempty"`
	HostSessionIDEnvs   []string            `json:"host_session_id_envs,omitempty"`
	ParentSessionIDEnvs []string            `json:"parent_session_id_envs,omitempty"`

	Quotas  QuotasConfig  `json:"quotas"`
	Budgets BudgetsConfig `json:"budgets"`

	Source        SourceConfig        `json:"source,omitempty"`
	LLM           LLMConfig           `json:"llm,omitempty"`
	EnvelopeRules EnvelopeRulesConfig `json:"envelope_rules,omitempty"`
	Sync          SyncConfig          `json:"sync,omitempty"`
	Web           WebConfig           `json:"web,omitempty"`
	WebAccounts   []WebAccount        `json:"web_accounts,omitempty"`
}

// DefaultQuotas returns the specification v2 default quota table (doc 01 §III.1).
func DefaultQuotas() QuotasConfig {
	return QuotasConfig{
		RootMaxRunes:               200,
		SelfMaxRunes:               350,
		SelfMaxLines:               8,
		SelfMaxChangedLines:        2,
		SelfCooldownHours:          72,
		CounterpartMaxRunes:        450,
		CounterpartMaxLines:        10,
		CounterpartMaxChangedLines: 2,
		CounterpartCooldownHours:   24,

		SlotStatementMaxRunes: 140,
		SlotPremiseMaxRunes:   90,
		SlotActiveMaxCount:    80,
		RedlineBudgetTokens:   250,

		OpenWorkSummaryMaxRunes:  160,
		OpenWorkNextStepMaxRunes: 140,
		OpenWorkStaleHours:       72,
		OpenWorkAutoDoneDays:     14,

		TrunkL0MaxRunes:     140,
		TrunkL1MaxRunes:     260,
		TrunkL2MaxRunes:     350,
		TrunkPinnedMaxCount: 8,

		NoteTitleMaxRunes:           60,
		NoteDecisionMaxRunes:        180,
		NoteTechWhyMaxRunes:         180,
		NoteHumanQuoteMaxRunes:      90,
		NotePremiseMaxRunes:         100,
		NotePainSummaryMaxRunes:     120,
		NoteRetractedReasonMaxRunes: 120,

		MarkLessonMaxRunes: 90,

		ThreadFieldMaxRunes:      90,
		ThreadResolutionMaxRunes: 120,
		ThreadOpenMaxCount:       5,
		ThreadDormantDays:        30,

		ProposalSummaryMaxRunes:    160,
		ProposalResolutionMaxRunes: 120,
		ProposalPendingMaxCount:    2,
		ProposalExpireDays:         14,
		ProposalRejectCooldownDays: 7,
	}
}

// DefaultBudgets returns the specification v2 default opening token budgets.
func DefaultBudgets() BudgetsConfig {
	return BudgetsConfig{
		CompanionTotal: 4000,
		CraftTotal:     2800,
		WorkerTotal:    1400,
		RedlineMax:     250,
		Section1Max:    1350,
		Section2Max:    2350,
		Section3Max:    300,
		TailRecallMax:  350,
	}
}

// DefaultConfig creates a populated Config with defaults for the requested profile.
func DefaultConfig(profile string) *Config {
	if profile == "" {
		profile = ProfileCompanion
	}
	cfg := &Config{
		Profile:             profile,
		PersonaCore:         true,
		EnableTrunk:         true,
		EnableMarks:         true,
		EnableSelfIteration: true,
		CounterpartHeading:  DefaultCounterpartHeading,
		Topology:            TopologyLocal,
		Timezone:            "UTC",
		Domains:             []string{"work", "life"},
		DefaultDomain:       "life",
		ScopeVisibility: map[string][]string{
			"repo:*": {"work"},
		},
		Quotas:  DefaultQuotas(),
		Budgets: DefaultBudgets(),
		Web:     WebConfig{Listen: DefaultWebListen},
		Source: SourceConfig{
			Driver:         "h8c",
			QuietWindowMin: 45,
		},
		Sync: SyncConfig{
			Transport: SyncTransportLocal,
		},
	}
	if profile == ProfileCraft {
		cfg.PersonaCore = false
		cfg.EnableTrunk = true
		cfg.EnableMarks = true
		cfg.EnableSelfIteration = false
		cfg.CounterpartHeading = ""
		cfg.DefaultDomain = "work"
	}
	return cfg
}

// Load reads, defaults, and validates config.json at path.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	return Parse(data)
}

// Parse unmarshals config JSON onto profile defaults and validates the result.
func Parse(data []byte) (*Config, error) {
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(data, &rawMap); err != nil {
		return nil, fmt.Errorf("decode config json: %w", err)
	}
	var head struct {
		Profile string `json:"profile"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return nil, fmt.Errorf("decode config profile: %w", err)
	}
	cfg := DefaultConfig(strings.TrimSpace(head.Profile))

	// If scope_visibility is explicitly specified, replace default map rather than merging into it.
	if _, ok := rawMap["scope_visibility"]; ok {
		cfg.ScopeVisibility = nil
	}

	if err := json.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("unmarshal config: %w", err)
	}
	if cfg.Timezone == "" {
		cfg.Timezone = "UTC"
	}
	if cfg.Topology == "" {
		cfg.Topology = TopologyLocal
	}
	if cfg.Sync.Transport == "" {
		if cfg.Topology == TopologyLocal {
			cfg.Sync.Transport = SyncTransportLocal
		} else {
			cfg.Sync.Transport = SyncTransportNone
		}
	}
	if cfg.Profile == ProfileCompanion && cfg.CounterpartHeading == "" {
		cfg.CounterpartHeading = DefaultCounterpartHeading
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Save atomically writes config.json with 0600 permissions.
func Save(path string, cfg *Config) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	return saveJSON(path, cfg)
}

func saveJSON(path string, value any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("mkdir config dir: %w", err)
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(filepath.Dir(path), "config-*.json.tmp")
	if err != nil {
		return fmt.Errorf("create temp config: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("rename config: %w", err)
	}
	cleanup = false
	return nil
}

// Validate checks invariants on Config.
func (c *Config) Validate() error {
	switch c.Profile {
	case ProfileCompanion, ProfileCraft, ProfileCustom:
	default:
		return fmt.Errorf("invalid profile %q (expected companion|craft|custom)", c.Profile)
	}
	switch c.Topology {
	case TopologyLocal, TopologyHubEdge:
	default:
		return fmt.Errorf("invalid topology %q (expected local|hub-edge)", c.Topology)
	}
	if _, err := time.LoadLocation(c.Timezone); err != nil {
		return fmt.Errorf("invalid timezone %q: %w", c.Timezone, err)
	}
	if len(c.Domains) == 0 {
		return fmt.Errorf("domains must not be empty")
	}
	seen := make(map[string]struct{}, len(c.Domains))
	for _, d := range c.Domains {
		d = strings.TrimSpace(d)
		if d == "" || d == "all" {
			return fmt.Errorf("invalid domain slug %q", d)
		}
		if _, dup := seen[d]; dup {
			return fmt.Errorf("duplicate domain %q", d)
		}
		seen[d] = struct{}{}
	}
	if strings.TrimSpace(c.DefaultDomain) == "" {
		return fmt.Errorf("default_domain must not be empty")
	}
	if !c.HasDomain(c.DefaultDomain) {
		return fmt.Errorf("default_domain %q is not in domains %v", c.DefaultDomain, c.Domains)
	}
	for _, r := range c.DomainRoutes {
		if r.Pattern == "" {
			return fmt.Errorf("domain_routes entry has empty pattern")
		}
		if !c.HasDomain(r.Domain) {
			return fmt.Errorf("domain_routes target %q for %q is not in domains", r.Domain, r.Pattern)
		}
	}
	for pat, doms := range c.ScopeVisibility {
		if strings.TrimSpace(pat) == "" {
			return fmt.Errorf("scope_visibility has empty pattern")
		}
		if len(doms) == 0 {
			return fmt.Errorf("scope_visibility for %q must list at least one domain", pat)
		}
		for _, d := range doms {
			if !c.HasDomain(d) {
				return fmt.Errorf("scope_visibility domain %q for %q is not in domains", d, pat)
			}
		}
	}
	switch c.Sync.Transport {
	case "", SyncTransportLocal, SyncTransportHTTP, SyncTransportSSH, SyncTransportNone:
	default:
		return fmt.Errorf("invalid sync.transport %q", c.Sync.Transport)
	}
	if c.Quotas.RedlineBudgetTokens <= 0 || c.Budgets.RedlineMax <= 0 {
		return fmt.Errorf("redline token budget must be positive")
	}
	if c.Budgets.TailRecallMax < 0 {
		return fmt.Errorf("budgets.tail_recall_max must be non-negative (got %d)", c.Budgets.TailRecallMax)
	}
	rules := c.EnvelopeRules
	for _, field := range []struct {
		name     string
		patterns []string
	}{
		{"ignore_first_message_regex", []string{rules.IgnoreFirstMessageRegex}},
		{"worker_first_message_regex", []string{rules.WorkerFirstMessageRegex}},
		{"scheduled_first_message_regex", []string{rules.ScheduledFirstMessageRegex}},
		{"agent_message_regexes", rules.AgentMessageRegexes},
		{"system_message_regexes", rules.SystemMessageRegexes},
		{"strip_block_regexes", rules.StripBlockRegexes},
		{"strip_prefix_regexes", rules.StripPrefixRegexes},
		{"redirect_patterns", rules.RedirectPatterns},
		{"decision_patterns", rules.DecisionPatterns},
	} {
		for _, pattern := range field.patterns {
			if pattern = strings.TrimSpace(pattern); pattern != "" {
				if _, err := regexp.Compile(pattern); err != nil {
					return fmt.Errorf("envelope_rules.%s: %w", field.name, err)
				}
			}
		}
	}
	for i, entry := range c.ScopeExtractRegexes {
		if _, err := regexp.Compile(entry.Pattern); err != nil {
			return fmt.Errorf("scope_extract_regexes[%d].pattern: %w", i, err)
		}
	}
	return c.validateWeb()
}

// Location returns the loaded IANA timezone, falling back to time.UTC.
func (c *Config) Location() *time.Location {
	if c == nil || c.Timezone == "" {
		return time.UTC
	}
	loc, err := time.LoadLocation(c.Timezone)
	if err != nil {
		return time.UTC
	}
	return loc
}

// HasDomain reports whether domain is configured in c.Domains.
func (c *Config) HasDomain(domain string) bool {
	return slices.Contains(c.Domains, domain)
}

// EffectiveCounterpartHeading returns the heading for counterpart.md.
func (c *Config) EffectiveCounterpartHeading() string {
	if strings.TrimSpace(c.CounterpartHeading) != "" {
		return c.CounterpartHeading
	}
	return DefaultCounterpartHeading
}

// EffectiveSyncTransport resolves the effective sync transport, honoring H8S_SYNC_URL override.
func (c *Config) EffectiveSyncTransport(envSyncURL string) string {
	if strings.TrimSpace(envSyncURL) != "" {
		return SyncTransportHTTP
	}
	if c == nil || c.Sync.Transport == "" {
		if c != nil && c.Topology == TopologyLocal {
			return SyncTransportLocal
		}
		return SyncTransportNone
	}
	return c.Sync.Transport
}

// MatchScopePattern matches an exact scope or a trailing '*' prefix pattern.
func MatchScopePattern(pattern, scope string) bool {
	if pattern == "*" {
		return true
	}
	if strings.HasSuffix(pattern, "*") {
		return strings.HasPrefix(scope, strings.TrimSuffix(pattern, "*"))
	}
	return pattern == scope
}

// VisibleDomains returns the ordered slice of domains visible in the given scope.
// Exact scope matches beat wildcard matches; among wildcards, the longest prefix wins.
// If no rule in ScopeVisibility matches, all configured Domains are visible.
func (c *Config) VisibleDomains(scope string) []string {
	if c == nil {
		return nil
	}
	if doms, ok := c.ScopeVisibility[scope]; ok && len(doms) > 0 {
		return append([]string(nil), doms...)
	}
	bestLen := -1
	var bestPat string
	for pat := range c.ScopeVisibility {
		if !strings.HasSuffix(pat, "*") {
			continue
		}
		if MatchScopePattern(pat, scope) {
			prefixLen := len(pat) - 1
			if prefixLen > bestLen || (prefixLen == bestLen && pat < bestPat) {
				bestLen = prefixLen
				bestPat = pat
			}
		}
	}
	if bestLen >= 0 {
		return append([]string(nil), c.ScopeVisibility[bestPat]...)
	}
	return append([]string(nil), c.Domains...)
}

// IsDomainVisible reports whether domain is visible within scope.
func (c *Config) IsDomainVisible(scope, domain string) bool {
	return slices.Contains(c.VisibleDomains(scope), domain)
}

// ResolveDomain deterministically routes a scope to a domain per doc 03 §II.3:
// 1. explicitDomain (must be in Domains AND allowed by VisibleDomains(scope))
// 2. ordered domain_routes (exact or * prefix wildcard)
// 3. unmatched repo:* -> "work" (if configured)
// 4. default_domain (clamped to VisibleDomains(scope) if restricted)
func (c *Config) ResolveDomain(scope, explicitDomain string) (string, error) {
	visible := c.VisibleDomains(scope)
	if explicitDomain != "" {
		if !c.HasDomain(explicitDomain) {
			return "", fmt.Errorf("domain %q is not in configured domains %v", explicitDomain, c.Domains)
		}
		if !slices.Contains(visible, explicitDomain) {
			return "", fmt.Errorf("domain %q is not allowed in scope %q (visible: %v)", explicitDomain, scope, visible)
		}
		return explicitDomain, nil
	}
	for _, r := range c.DomainRoutes {
		if MatchScopePattern(r.Pattern, scope) && slices.Contains(visible, r.Domain) {
			return r.Domain, nil
		}
	}
	if strings.HasPrefix(scope, "repo:") && slices.Contains(visible, "work") {
		return "work", nil
	}
	if slices.Contains(visible, c.DefaultDomain) {
		return c.DefaultDomain, nil
	}
	if len(visible) > 0 {
		return visible[0], nil
	}
	return c.DefaultDomain, nil
}
