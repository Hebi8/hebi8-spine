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
