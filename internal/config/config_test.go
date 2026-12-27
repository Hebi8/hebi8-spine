package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestResolvePathsPrecedence(t *testing.T) {
	home := "/test-home"
	// 1. Default literal XDG fallback
	p := ResolvePathsWithEnv(func(string) string { return "" }, home)
	if p.ConfigDir != "/test-home/.config/hebi8-spine" ||
		p.DataDir != "/test-home/.local/share/hebi8-spine" ||
		p.CacheDir != "/test-home/.cache/hebi8-spine" {
		t.Fatalf("unexpected fallback paths: %+v", p)
	}

	// 2. XDG_*_HOME overrides fallback
	p = ResolvePathsWithEnv(func(k string) string {
		switch k {
		case "XDG_CONFIG_HOME":
			return "/xdg/cfg"
		case "XDG_DATA_HOME":
			return "/xdg/data"
		case "XDG_CACHE_HOME":
			return "/xdg/cache"
		}
		return ""
	}, home)
	if p.ConfigDir != "/xdg/cfg/hebi8-spine" ||
		p.DataDir != "/xdg/data/hebi8-spine" ||
		p.CacheDir != "/xdg/cache/hebi8-spine" {
		t.Fatalf("unexpected xdg paths: %+v", p)
	}

	// 3. H8S_*_DIR overrides XDG_*_HOME
	p = ResolvePathsWithEnv(func(k string) string {
		switch k {
		case "H8S_CONFIG_DIR":
			return "/custom/cfg"
		case "H8S_DATA_DIR":
			return "/custom/data"
		case "H8S_CACHE_DIR":
			return "/custom/cache"
		case "XDG_CONFIG_HOME":
			return "/xdg/cfg"
		}
		return ""
	}, home)
	if p.ConfigDir != "/custom/cfg" || p.DataDir != "/custom/data" || p.CacheDir != "/custom/cache" {
		t.Fatalf("unexpected direct H8S paths: %+v", p)
	}
}

func TestResolveNodeIdentity(t *testing.T) {
	tmp := t.TempDir()
	h8cDir := filepath.Join(tmp, "h8c")
	if err := os.MkdirAll(h8cDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h8cDir, "node.json"), []byte(`{"id":"0123456789abcdef","name":"laptop-pro"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultConfig(ProfileCompanion)
	cfg.NodeID = "fallback-id"
	cfg.NodeName = "desk"

	// 1. $HEBI8XC_DIR takes precedence
	id := ResolveNodeIdentityWithEnv(cfg, func(k string) string {
		if k == "HEBI8XC_DIR" {
			return h8cDir
		}
		return ""
	}, tmp, tmp)
	if id.NodeID != "0123456789abcdef" || id.NodeName != "laptop-pro" || id.Source != "h8c" {
		t.Fatalf("unexpected h8c node identity: %+v", id)
	}

	// 2. Fallback to config.json when node.json missing
	id2 := ResolveNodeIdentityWithEnv(cfg, func(string) string { return "" }, tmp, filepath.Join(tmp, "none"))
	if id2.NodeID != "fallback-id" || id2.NodeName != "desk" || id2.Source != "config" {
		t.Fatalf("unexpected config fallback identity: %+v", id2)
	}
}

func TestResolveH8CDir(t *testing.T) {
	tmp := t.TempDir()
	envDir := filepath.Join(tmp, "env-h8c")
	userCfg := filepath.Join(tmp, "user-cfg")
	home := filepath.Join(tmp, "home")
	xdgDir := filepath.Join(home, ".config", "hebi8xc")
	if err := os.MkdirAll(xdgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(xdgDir, "control.sock"), []byte{}, 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. $HEBI8XC_DIR wins unconditionally
	if got := ResolveH8CDirWithEnv(func(k string) string {
		if k == "HEBI8XC_DIR" {
			return envDir
		}
		return ""
	}, home, userCfg); got != envDir {
		t.Fatalf("expected envDir %q, got %q", envDir, got)
	}

	// 2. When $HEBI8XC_DIR is empty, picks directory containing control.sock (~/.config/hebi8xc)
	if got := ResolveH8CDirWithEnv(func(string) string { return "" }, home, userCfg); got != xdgDir {
		t.Fatalf("expected xdgDir %q, got %q", xdgDir, got)
	}
}

func TestConfigProfilesDomainRoutesAndVisibility(t *testing.T) {
	// Parse craft profile with explicit map-style domain_routes
	raw := []byte(`{
		"profile": "craft",
		"domains": ["work", "life", "personal-dev"],
		"default_domain": "work",
		"domain_routes": {
			"board:*": "work",
			"repo:acme/sideproj": "personal-dev"
		},
		"scope_visibility": {
			"repo:*": ["work"],
			"repo:acme/sideproj": ["work", "personal-dev"]
		}
	}`)
	cfg, err := Parse(raw)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if cfg.PersonaCore || !cfg.EnableTrunk || !cfg.EnableMarks || cfg.EnableSelfIteration {
		t.Fatalf("unexpected craft switches: %+v", cfg)
	}

	// Exact scope visibility beats wildcard
	if got := cfg.VisibleDomains("repo:acme/sideproj"); !slices.Equal(got, []string{"work", "personal-dev"}) {
		t.Fatalf("unexpected sideproj visibility: %v", got)
	}
	if got := cfg.VisibleDomains("repo:acme/sync-bus"); !slices.Equal(got, []string{"work"}) {
		t.Fatalf("unexpected repo:* visibility: %v", got)
	}
	// Unmatched scope sees all configured domains
	if got := cfg.VisibleDomains("workspace:notes"); !slices.Equal(got, []string{"work", "life", "personal-dev"}) {
		t.Fatalf("unexpected unmatched visibility: %v", got)
	}

	// ResolveDomain 4-level priority
	if d, err := cfg.ResolveDomain("repo:acme/sideproj", ""); err != nil || d != "personal-dev" {
		t.Fatalf("expected personal-dev, got %q err=%v", d, err)
	}
	if d, err := cfg.ResolveDomain("repo:acme/sync-bus", ""); err != nil || d != "work" {
		t.Fatalf("expected work, got %q err=%v", d, err)
	}
	if _, err := cfg.ResolveDomain("repo:acme/sync-bus", "life"); err == nil {
		t.Fatalf("expected error when explicit domain violates repo:* visibility")
	}

	// Save & Load round-trip with 0600 mode
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	if err := Save(cfgPath, cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}
	info, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("config.json perm = %o, want 0600", info.Mode().Perm())
	}
	reloaded, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if reloaded.Profile != ProfileCraft || len(reloaded.DomainRoutes) != 2 {
		t.Fatalf("reloaded mismatch: %+v", reloaded)
	}
}

func TestRootPresetsCatalogAndLookup(t *testing.T) {
	presets := ListRootPresets()
	if len(presets) != 3 {
		t.Fatalf("ListRootPresets() len = %d, want 3", len(presets))
	}

	wantSlugs := []string{"explorer", "sparring", "craftsman"}
	if got := RootPresetSlugs(); !slices.Equal(got, wantSlugs) {
		t.Fatalf("RootPresetSlugs() = %v, want %v", got, wantSlugs)
	}

	wantProfiles := map[string]string{
		"explorer":  ProfileCompanion,
		"sparring":  ProfileCompanion,
		"craftsman": ProfileCraft,
	}
	maxRunes := DefaultQuotas().RootMaxRunes
	for i, p := range presets {
		if p.Slug != wantSlugs[i] {
			t.Fatalf("preset[%d].Slug = %q, want %q", i, p.Slug, wantSlugs[i])
		}
		if p.RecommendedProfile != wantProfiles[p.Slug] {
			t.Fatalf("preset %q RecommendedProfile = %q, want %q", p.Slug, p.RecommendedProfile, wantProfiles[p.Slug])
		}
		if p.Summary == "" {
			t.Fatalf("preset %q Summary must not be empty", p.Slug)
		}
		n := utf8.RuneCountInString(p.RootContent)
		if n == 0 || n > maxRunes {
			t.Fatalf("preset %q RootContent runes = %d, want 1..%d", p.Slug, n, maxRunes)
		}
		got, ok := LookupRootPreset(p.Slug)
		if !ok || got != p {
			t.Fatalf("LookupRootPreset(%q) = (%+v, %v), want (%+v, true)", p.Slug, got, ok, p)
		}
	}

	if got, ok := LookupRootPreset(" Explorer "); !ok || got.Slug != "explorer" {
		t.Fatalf("LookupRootPreset trimmed/case-insensitive failed: (%+v, %v)", got, ok)
	}
	if _, ok := LookupRootPreset(""); ok {
		t.Fatalf("LookupRootPreset empty string should return false")
	}
	if _, ok := LookupRootPreset("unknown"); ok {
		t.Fatalf("LookupRootPreset unknown should return false")
	}

	// Mutating returned slice must not alter built-in presets.
	presets[0].Slug = "mutated"
	if fresh, ok := LookupRootPreset("explorer"); !ok || fresh.Slug != "explorer" {
		t.Fatalf("ListRootPresets returned shared slice backing array")
	}
}

func TestParseRejectsMalformedRegexes(t *testing.T) {
	for _, field := range []string{"ignore_first_message_regex", "worker_first_message_regex", "scheduled_first_message_regex", "agent_message_regexes", "system_message_regexes", "strip_block_regexes", "strip_prefix_regexes", "redirect_patterns", "decision_patterns", "scope_extract_regexes"} {
		t.Run(field, func(t *testing.T) {
			value := "[\"valid\",\"(\"]"
			if strings.HasSuffix(field, "_regex") {
				value = "\"(\""
			}
			data := "{\"envelope_rules\":{\"" + field + "\":" + value + "}}"
			if field == "scope_extract_regexes" {
				data = "{\"scope_extract_regexes\":[{\"pattern\":\"(\"}]}"
			}
			if _, err := Parse([]byte(data)); err == nil || !strings.Contains(err.Error(), field) {
				t.Fatalf("expected error naming %s, got %v", field, err)
			}
		})
	}
}

func TestDomainRouteCannotEscapeConfiguredVisibility(t *testing.T) {
	cfg := DefaultConfig(ProfileCompanion)
	cfg.Domains = append(cfg.Domains, "design")
	cfg.ScopeVisibility["repo:example/art"] = []string{"design"}
	for _, routes := range []DomainRoutes{nil, {{Pattern: "repo:*", Domain: "life"}}} {
		cfg.DomainRoutes = routes
		if got, err := cfg.ResolveDomain("repo:example/art", ""); err != nil || got != "design" {
			t.Fatalf("unexpected route %q: %v", got, err)
		}
	}
}

func TestEpochAdaptiveBudgetsAndWorkerRegexValidation(t *testing.T) {
	t.Parallel()
	b := DefaultBudgets()
	want := BudgetsConfig{
		CompanionTotal: 4000,
		CraftTotal:     2800,
		WorkerTotal:    1400,
		RedlineMax:     250,
		Section1Max:    1350,
		Section2Max:    2350,
		Section3Max:    300,
		TailRecallMax:  350,
	}
	if b != want {
		t.Fatalf("DefaultBudgets() = %+v, want %+v", b, want)
	}

	// Omitting tail_recall_max inherits default 350; explicit 0 disables mid-epoch recall.
	cfgDefault, err := Parse([]byte(`{"profile":"companion"}`))
	if err != nil || cfgDefault.Budgets.TailRecallMax != 350 {
		t.Fatalf("omitted tail_recall_max: cfg=%+v err=%v", cfgDefault, err)
	}
	cfgZero, err := Parse([]byte(`{"profile":"companion","budgets":{"tail_recall_max":0},"envelope_rules":{"worker_first_message_regex":"(?m)^Role:\\s*worker"}}`))
	if err != nil || cfgZero.Budgets.TailRecallMax != 0 || cfgZero.EnvelopeRules.WorkerFirstMessageRegex == "" {
		t.Fatalf("explicit zero tail_recall_max failed: cfg=%+v err=%v", cfgZero, err)
	}
	if _, err := Parse([]byte(`{"profile":"companion","budgets":{"tail_recall_max":-1}}`)); err == nil || !strings.Contains(err.Error(), "tail_recall_max") {
		t.Fatalf("expected negative tail_recall_max error, got %v", err)
	}
}
