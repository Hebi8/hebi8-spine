package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/pkg/opening"
)

func openingCLI(t *testing.T) (config.Paths, func(...string) string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("HEBI8XC_DIR", filepath.Join(dir, "external"))
	for _, d := range []string{"CONFIG", "DATA", "CACHE"} {
		t.Setenv("H8S_"+d+"_DIR", filepath.Join(dir, d))
	}
	for _, k := range []string{"H8S_SCOPE", "H8S_DOMAIN", "H8S_MODE", "H8S_SYNC_URL"} {
		t.Setenv(k, "")
	}
	ctx := t.Context()
	paths, err := config.ResolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	exec := func(args ...string) string {
		t.Helper()
		var out strings.Builder
		if err := run(ctx, args, strings.NewReader("{}"), &out, io.Discard); err != nil {
			t.Fatal(args, err)
		}
		return out.String()
	}
	exec("init", "--root", "Example root", "--node-id", "test", "--sync-transport", "none")
	return paths, exec
}

func TestStaticExportAndLocalDefaults(t *testing.T) {
	paths, exec := openingCLI(t)
	ctx := t.Context()
	exec("record", "rule", "--slot-key", "rl:check", "--category", "redline", "--domain", "work", "--statement", "Review first", "--apply")
	file := paths.SnapshotDB() + ".static.json"
	before, err := os.ReadFile(paths.ConfigFile())
	if err != nil {
		t.Fatal(err)
	}
	static := exec("open", "--tier", "static")
	for _, args := range [][]string{{"--tier", "bad"}, {"--mark-synced"}, {"--tier", "delta", "--mark-synced"}, {"--tier", "static", "--mark-synced", "--format", "bad"}} {
		if err := runOpen(ctx, paths, args, io.Discard); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
	reader, writer := io.Pipe()
	reader.Close()
	defer writer.Close()
	if err := runOpen(ctx, paths, []string{"--tier", "static", "--mark-synced"}, writer); err == nil {
		t.Fatal("ignored output error")
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("unexpected sync marker", err)
	}
	if got := exec("open", "--tier", "delta"); !strings.Contains(got, "Review first") {
		t.Fatal(got)
	}
	export := exec("open", "--tier", "static", "--format", "json", "--mark-synced")
	var out opening.Rendered
	if err := json.Unmarshal([]byte(export), &out); err != nil || out.XML+"\n" != static || strings.Contains(export, "static_synced_rev") {
		t.Fatal(err, export)
	}
	data, err := os.ReadFile(file)
	var marker config.StaticSync
	if err != nil || json.Unmarshal(data, &marker) != nil || marker.Rev != out.SnapshotRev || marker.Rev == 0 || marker.Epoch == "" || strings.Contains(string(data), "Review first") {
		t.Fatalf("bad marker %s: %v", data, err)
	}
	if config.ReadStaticSync(paths.SnapshotDB(), "another", marker.Rev).Rev != 0 || config.ReadStaticSync(paths.SnapshotDB(), marker.Epoch, marker.Rev-1).Rev != 0 {
		t.Fatal("marker applied to unrelated or older snapshot")
	}
	if got := exec("open", "--tier", "delta"); strings.Contains(got, "Review first") || strings.Contains(got, "Example root") {
		t.Fatal(got)
	}
	for _, args := range [][]string{{"open"}, {"open", "--tier", "full"}, {"hook", "codex"}, {"hook", "claude"}, {"hook", "antigravity"}} {
		got := exec(args...)
		if !strings.Contains(got, "Example root") || !strings.Contains(got, "Review first") || !strings.Contains(got, "cli://") || strings.Contains(got, "rules_delta") {
			t.Fatalf("%v: %s", args, got)
		}
	}
	exec("record", "rule", "--slot-key", "rl:new", "--category", "redline", "--domain", "work", "--statement", "New guard")
	for _, apply := range []bool{false, true} {
		if apply {
			exec("compile", "--stage0-only")
		}
		if got := exec("open", "--tier", "delta"); !strings.Contains(got, "New guard") || !strings.Contains(got, "rules_delta") || strings.Contains(got, "Review first") || strings.Contains(got, "://") {
			t.Fatal(got)
		}
	}
	if after, err := os.ReadFile(paths.ConfigFile()); err != nil || !bytes.Equal(before, after) {
		t.Fatal("config changed", err)
	}
}

func TestOpenRestrictsExplicitDomainAndBindsMarker(t *testing.T) {
	paths, exec := openingCLI(t)
	for _, domain := range []string{"work", "life"} {
		exec("record", "rule", "--slot-key", "rl:"+domain, "--category", "redline", "--domain", domain, "--statement", "Guard "+domain, "--apply")
	}
	t.Setenv("H8S_SCOPE", "workspace:general")
	mark := func(want string) {
		t.Helper()
		var marker struct {
			Scope          string   `json:"scope"`
			VisibleDomains []string `json:"visible_domains"`
		}
		data, err := os.ReadFile(paths.SnapshotDB() + ".static.json")
		if err != nil || json.Unmarshal(data, &marker) != nil || marker.Scope != "workspace:general" || strings.Join(marker.VisibleDomains, ",") != want {
			t.Fatalf("marker %s: %v", data, err)
		}
	}
	exec("open", "--tier", "static", "--mark-synced")
	mark("life,work")
	t.Setenv("H8S_DOMAIN", "work")
	for _, tier := range []string{"full", "static", "delta"} {
		got := exec("open", "--tier", tier)
		if !strings.Contains(got, "Guard work") || strings.Contains(got, "Guard life") || strings.Contains(got, "已撤回") {
			t.Fatal(tier, got)
		}
	}
	exec("open", "--tier", "static", "--mark-synced")
	mark("work")
	if got := exec("open", "--tier", "delta"); strings.Contains(got, "Guard ") {
		t.Fatal(got)
	}
	if got := exec("open", "--domain", "life", "--tier", "static"); strings.Contains(got, "Guard work") || !strings.Contains(got, "Guard life") {
		t.Fatal(got)
	}
	for _, args := range [][]string{{"--domain", "life", "--scope", "repo:example/app"}, {"--domain", "invalid"}} {
		if err := runOpen(t.Context(), paths, args, io.Discard); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	t.Setenv("H8S_DOMAIN", "invalid")
	if err := runOpen(t.Context(), paths, []string{"--tier", "static", "--mark-synced"}, io.Discard); err == nil {
		t.Fatal("invalid environment domain widened export")
	}
	mark("work")
}
