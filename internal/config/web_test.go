package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/config"
)

func TestWebRouteDiscoveryAndDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	legacy := `{"profile":"companion","future":{"enabled":true},"domain_routes":{"craft:*":"work"}}`
	if err := os.WriteFile(path, []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.Web.Listen != "127.0.0.1:17880" {
		t.Fatal(c.Web)
	}
	a := config.WebAccount{Provider: "gemini", AccountKey: "u1", Label: "Art", Discovered: true}
	if r := c.WebRoute(a.Provider, a.AccountKey); r.InjectMode != "manual" || r.CompilePolicy != "compile" {
		t.Fatal(r)
	}
	set := func(route config.WebAccount) config.WebAccount {
		t.Helper()
		c, err = config.UpsertWebAccount(path, route)
		if err != nil {
			t.Fatal(err)
		}
		return c.WebRoute(a.Provider, a.AccountKey)
	}
	set(config.WebAccount{Provider: a.Provider, AccountKey: a.AccountKey, Discovered: true})
	set(a)
	if r := set(config.WebAccount{Provider: "*", AccountKey: "*", InjectMode: "auto"}); r.InjectMode != "auto" || r.Label != "Art" || !r.Discovered {
		t.Fatal(r)
	}
	set(config.WebAccount{Provider: "*", AccountKey: "u1", InjectMode: "off"})
	r := set(config.WebAccount{Provider: "gemini", AccountKey: "*", Scope: "craft:3d", CompilePolicy: "archive_only"})
	if s, d, err := r.Lens(c); err != nil || s != "craft:3d" || d != "work" || r.CompilePolicy != "archive_only" {
		t.Fatal(s, d, err, r)
	}
	set(config.WebAccount{Provider: "gemini", AccountKey: "u1", InjectMode: "auto", Domain: "life"})
	if r := set(a); r.Discovered || r.InjectMode != "auto" || r.Label != "Art" || r.Domain != "life" || r.CompilePolicy != "compile" {
		t.Fatal(r)
	}
	saved, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(saved), `"future"`) || strings.Contains(string(saved), `"quotas"`) {
		t.Fatal(string(saved), err)
	}
}

func TestWebInvalidRoutes(t *testing.T) {
	for _, json := range []string{
		`{"web":{"listen":"0.0.0.0:1234"}}`,
		`{"web_accounts":[{"provider":"other","account_key":"one"}]}`,
		`{"web_accounts":[{"provider":"*","account_key":"one","inject_mode":"silent"}]}`,
		`{"web_accounts":[{"provider":"chatgpt","account_key":"a","compile_policy":"never"}]}`,
		`{"web_accounts":[{"provider":"claude","account_key":"one","scope":"repo:x","domain":"life"}]}`,
		`{"web_accounts":[{"provider":"*","account_key":"*"},{"provider":"*","account_key":"*"}]}`,
	} {
		if _, err := config.Parse([]byte(json)); err == nil {
			t.Errorf("accepted %s", json)
		}
	}
}

func TestDeleteWebAccountLossless(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.json")
	if _, err := config.DeleteWebAccount(path, "invalid", "k"); err == nil {
		t.Fatal("expected invalid provider error")
	}
	if _, err := config.DeleteWebAccount(path, "gemini", "missing"); err != nil {
		t.Fatalf("delete on non-existent config file should succeed: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("delete on non-existent config file must not create file")
	}

	initial := `{"profile":"companion","future":{"keep":true},"web_accounts":[{"provider":"gemini","account_key":"u1","domain":"work"},{"provider":"claude","account_key":"u2","compile_policy":"archive_only"}]}`
	if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.DeleteWebAccount(path, "gemini", "u1")
	if err != nil {
		t.Fatalf("DeleteWebAccount: %v", err)
	}
	if len(cfg.WebAccounts) != 1 || cfg.WebAccounts[0].Provider != "claude" || cfg.WebAccounts[0].AccountKey != "u2" {
		t.Fatalf("unexpected remaining web_accounts: %+v", cfg.WebAccounts)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(saved), `"future"`) || strings.Contains(string(saved), `"u1"`) || !strings.Contains(string(saved), `"u2"`) {
		t.Fatalf("lossless delete violated: %s", string(saved))
	}
	// Deleting a missing entry is an idempotent no-op.
	cfg2, err := config.DeleteWebAccount(path, "gemini", "u1")
	if err != nil || len(cfg2.WebAccounts) != 1 {
		t.Fatalf("idempotent delete failed: cfg=%+v err=%v", cfg2, err)
	}
}

func TestSaveWebAccountExplicitRenamePreservesDiscoveryAndSiblingFields(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.json")
	initial := `{"profile":"companion","web_accounts":[{"provider":"claude","account_key":"keep","future_ext":{"v":1}},{"provider":"gemini","account_key":"u1","label":"Old Name","discovered":true}]}`
	if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	// Passive UpsertWebAccount keeps existing discovered label untouched.
	passive, err := config.UpsertWebAccount(path, config.WebAccount{
		Provider: "gemini", AccountKey: "u1", Label: "Passive Attempt", Discovered: true,
	})
	if err != nil {
		t.Fatalf("UpsertWebAccount: %v", err)
	}
	if passive.WebAccounts[1].Label != "Old Name" {
		t.Fatalf("passive upsert overwrote label: %+v", passive.WebAccounts[1])
	}

	// Explicit SaveWebAccount renames discovered account while preserving discovered=true and sibling unknown fields.
	saved, err := config.SaveWebAccount(path, config.WebAccount{
		Provider: "gemini", AccountKey: "u1", Label: "New Name", Discovered: true,
	})
	if err != nil {
		t.Fatalf("SaveWebAccount: %v", err)
	}
	if !saved.WebAccounts[1].Discovered || saved.WebAccounts[1].Label != "New Name" {
		t.Fatalf("expected renamed discovered account, got %+v", saved.WebAccounts[1])
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"New Name"`) || !strings.Contains(string(raw), `"future_ext"`) {
		t.Fatalf("disk config missing renamed label or sibling unknown field: %s", raw)
	}
}
