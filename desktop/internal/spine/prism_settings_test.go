package spine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-spine/desktop/internal/config"
	sdk "github.com/Hebi8/hebi8-spine/pkg/spine"
)

func TestConfigSettingsLosslessRoundTrip(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	env := map[string]string{
		"H8S_CONFIG_DIR": filepath.Join(home, "h8s-cfg"),
		"H8S_DATA_DIR":   filepath.Join(home, "h8s-data"),
		"H8S_CACHE_DIR":  filepath.Join(home, "h8s-cache"),
	}
	paths := config.ResolveWith(func(k string) string { return env[k] }, home)
	_ = os.MkdirAll(paths.H8SConfigDir, 0o700)
	initial := `{
  "profile": "companion",
  "custom_unknown_key": {"keep": true},
  "sync": {"transport": "http", "token_file": "/keep"},
  "budgets": {"companion_total": 2400, "section1_max": 850},
  "source": {"other_source_flag": 42, "ignore_apps": ["old-app"]}
}
`
	if err := os.WriteFile(paths.H8SConfigFile(), []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	b := NewBridge(paths)
	defer b.Close()

	badTopo := "hub"
	if _, err := b.SaveConfigSettings(ConfigSettingsPatch{Topology: &badTopo}); err == nil {
		t.Fatal("expected error for invalid topology 'hub'")
	}

	topo := "hub-edge"
	syncURL := "https://hub.example"
	apps := []string{"codex", "slack"}
	s1 := 900
	rm := 260
	updated, err := b.SaveConfigSettings(ConfigSettingsPatch{
		Topology:   &topo,
		SyncURL:    &syncURL,
		Budgets:    &BudgetsPatch{Section1Max: &s1, RedlineMax: &rm},
		IgnoreApps: &apps,
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Topology != "hub-edge" || updated.SyncURL != syncURL || updated.Budgets.Section1Max != 900 || updated.Budgets.CompanionTotal != 2400 || updated.ScopeVisibilityConfigured {
		t.Fatalf("unexpected updated settings: %+v", updated)
	}

	raw, err := os.ReadFile(paths.H8SConfigFile())
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["profile"] != "companion" || doc["custom_unknown_key"] == nil {
		t.Fatalf("unknown config keys were dropped: %s", string(raw))
	}
	if _, hasSV := doc["scope_visibility"]; hasSV {
		t.Fatalf("omitted scope_visibility must not be written: %s", string(raw))
	}
	syncMap, _ := doc["sync"].(map[string]any)
	if syncMap["transport"] != "http" || syncMap["url"] != syncURL {
		t.Fatalf("sync keys clobbered: %s", string(raw))
	}
	budMap, _ := doc["budgets"].(map[string]any)
	if budMap["companion_total"] != float64(2400) || budMap["redline_max"] != float64(260) {
		t.Fatalf("budgets merge failed: %s", string(raw))
	}
	src, _ := doc["source"].(map[string]any)
	if src["other_source_flag"] != float64(42) {
		t.Fatalf("source.other_source_flag was dropped: %s", string(raw))
	}
}

func TestSplitOpeningSectionsRealHeadings(t *testing.T) {
	t.Parallel()
	xml := `<spine_context profile="companion" mode="interactive">
[自我认知 · self]
I am Spine.

[协作理解 · counterpart]
Direct partner.

[近期主干 · trunk]
- [2026-12-22] Shipped slice 2.

[红线与刻意保留 · slot_rules (永不裁剪)]
- [红线] Keep master.

[进行中交接 · open_works]
- [ow1] Finish tests.

[待确认自迭代提案 · proposals]
- [p1] Update style.

[当下坐标]
- 2026-12-22 23:00 -08:00
</spine_context>`

	s1, s2, s3 := splitOpeningSections(xml)
	if !strings.Contains(s1, "I am Spine.") || !strings.Contains(s1, "Shipped slice 2.") {
		t.Fatalf("S1 missing expected content: %q", s1)
	}
	if !strings.Contains(s2, "Keep master.") || !strings.Contains(s2, "Finish tests.") {
		t.Fatalf("S2 missing expected content: %q", s2)
	}
	if !strings.Contains(s3, "Update style.") || !strings.Contains(s3, "2026-12-22 23:00") {
		t.Fatalf("S3 missing expected content: %q", s3)
	}
}

func TestConfigSettingsNullGuardsAndValidation(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	env := map[string]string{
		"H8S_CONFIG_DIR": filepath.Join(home, "h8s-cfg"),
		"H8S_DATA_DIR":   filepath.Join(home, "h8s-data"),
		"H8S_CACHE_DIR":  filepath.Join(home, "h8s-cache"),
	}
	paths := config.ResolveWith(func(k string) string { return env[k] }, home)
	_ = os.MkdirAll(paths.H8SConfigDir, 0o700)
	_ = os.WriteFile(paths.H8SConfigFile(), []byte(`{"sync":null,"budgets":null,"source":null}`), 0o600)

	b := NewBridge(paths)
	defer b.Close()

	zero := 0
	if _, err := b.SaveConfigSettings(ConfigSettingsPatch{Budgets: &BudgetsPatch{Section1Max: &zero}}); err == nil {
		t.Fatal("expected error for non-positive budgets.section1_max")
	}
	badSV := map[string][]string{"repo:*": {"invalid_domain"}}
	if _, err := b.SaveConfigSettings(ConfigSettingsPatch{ScopeVisibility: &badSV}); err == nil {
		t.Fatal("expected error for invalid scope_visibility domain")
	}
	u := "https://hub.example"
	pos := 1000
	apps := []string{"codex"}
	if _, err := b.SaveConfigSettings(ConfigSettingsPatch{SyncURL: &u, Budgets: &BudgetsPatch{Section1Max: &pos}, IgnoreApps: &apps}); err != nil {
		t.Fatalf("null nested maps should not fail or panic: %v", err)
	}

	_ = os.WriteFile(paths.H8SConfigFile(), []byte(`{
		"profile": "companion",
		"web_accounts": [{"provider": "gemini", "account_key": "w", "scope": "repo:demo", "domain": "work"}]
	}`), 0o600)
	conflictSV := map[string][]string{"repo:demo": {"life"}}
	if _, err := b.SaveConfigSettings(ConfigSettingsPatch{ScopeVisibility: &conflictSV}); err == nil {
		t.Fatal("expected error when scope_visibility conflicts with existing web_accounts")
	}
}

func TestPrismVisibilityPrecedesProtectedPinning(t *testing.T) {
	t.Parallel()
	view := View{
		SlotRules: []sdk.SlotRule{
			{SlotKey: "work-redline", Category: "redline", Domain: "work", Active: true, Statement: "no prod writes"},
			{SlotKey: "life-intent", Category: "intentional", Domain: "life", Active: true, Statement: "sleep early"},
			{SlotKey: "scoped-rule", Category: "redline", Domain: "life", ScopeFilter: "repo:other", Active: true, Statement: "other repo"},
			{SlotKey: "inactive-rule", Category: "redline", Domain: "life", Active: false, Statement: "old rule"},
		},
	}
	items := buildPrismItems(view, []string{"life"}, "workspace:general", "")
	if len(items) != 4 {
		t.Fatalf("expected 4 items, got %d", len(items))
	}
	want := []string{"domain_isolated", "pinned_never_clipped", "scope_filtered", "inactive"}
	for i, w := range want {
		if items[i].Status != w {
			t.Fatalf("item[%d] (%s) status = %q, want %q", i, items[i].ID, items[i].Status, w)
		}
	}
}

func TestCLIHooksDisableObjectFilesDecode(t *testing.T) {
	t.Parallel()
	raw := `{"clients":[{"name":"claude","changed":false,"files":[{"path":"/tmp/x","action":"remove"}]},{"name":"codex","changed":false,"files":[]}]}`
	var doc struct {
		Clients []cliHookClient `json:"clients"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	enabled := parseDisableEnabledMap(doc.Clients)
	if !enabled["claude"] || enabled["codex"] {
		t.Fatalf("unexpected enabled map: %+v", enabled)
	}
}

func TestConfigSettingsHubEdgeSetsHTTPTransport(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	env := map[string]string{
		"H8S_CONFIG_DIR": filepath.Join(home, "h8s-cfg"),
		"H8S_DATA_DIR":   filepath.Join(home, "h8s-data"),
		"H8S_CACHE_DIR":  filepath.Join(home, "h8s-cache"),
	}
	paths := config.ResolveWith(func(k string) string { return env[k] }, home)
	_ = os.MkdirAll(paths.H8SConfigDir, 0o700)
	_ = os.WriteFile(paths.H8SConfigFile(), []byte(`{"topology":"local","sync":{"transport":"local"}}`), 0o600)
	b := NewBridge(paths)
	defer b.Close()
	topo := "hub-edge"
	u := "https://hub.example"
	if _, err := b.SaveConfigSettings(ConfigSettingsPatch{Topology: &topo, SyncURL: &u}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(paths.H8SConfigFile())
	var doc map[string]any
	_ = json.Unmarshal(raw, &doc)
	syncMap, _ := doc["sync"].(map[string]any)
	if syncMap["transport"] != "http" || syncMap["url"] != u {
		t.Fatalf("expected sync.transport=http, got %s", string(raw))
	}
}
