package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/setup"
	"github.com/Hebi8/hebi8-spine/internal/update"
)

func TestVersionAndHelp(t *testing.T) {
	paths, cli := setupIsolatedCLIEnv(t)
	originalVersion, originalCommit := version, commit
	t.Cleanup(func() { version, commit = originalVersion, originalCommit })
	version, commit = "v0.1.0", " ABCDEF0123456789 "
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"version"}, "h8s v0.1.0\ncommit abcdef012345\nschema 1\n"},
		{[]string{"version", "--json"}, `{"version":"v0.1.0","commit":"abcdef012345","schema_version":1}` + "\n"},
	} {
		if out, err := cli(tc.args...); err != nil || out != tc.want {
			t.Fatalf("%v: %q %v", tc.args, out, err)
		}
	}
	out, err := cli("--help")
	if err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []string{"setup", "enable", "disable", "uninstall", "version", "update"} {
		if !strings.Contains(out, "h8s "+cmd) {
			t.Errorf("missing usage for %s", cmd)
		}
	}
	for _, args := range [][]string{{"setup", "wrong"}, {"setup", "claude", "codex"}, {"version", "bad"}, {"update", "extra"}, {"update", "--version", "v1"}} {
		if _, err := cli(args...); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
	assertNoH8SDirsCreated(t, paths)
}

func TestSetupCLI(t *testing.T) {
	paths, cli := setupIsolatedCLIEnv(t)
	for _, key := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME", "GEMINI_CONFIG_DIR"} {
		t.Setenv(key, "")
	}
	home := os.Getenv("HOME")
	bin := filepath.Join(home, "bin", "h8s")
	call := func(args ...string) setup.Result {
		t.Helper()
		out, err := cli(append([]string{"setup", "--json"}, args...)...)
		var res setup.Result
		if err != nil || json.Unmarshal([]byte(out), &res) != nil {
			t.Fatalf("setup %v: %s %v", args, out, err)
		}
		return res
	}
	for _, args := range [][]string{nil, {"all"}, {"--uninstall", "codex"}} {
		if res := call(args...); res.Changed {
			t.Fatalf("changed empty home: %v", res)
		}
	}
	if res := call("--bin", bin, "claude", "--dry-run"); !res.DryRun || !res.Changed || len(res.Clients[0].Files) != 2 {
		t.Fatalf("bad dry run: %+v", res)
	}
	if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
		t.Fatalf("wrote files: %v %v", entries, err)
	}
	for _, client := range []string{"claude", "codex", "antigravity"} {
		if !call(client, "--bin", bin).Changed || call("--bin="+bin, client).Changed {
			t.Fatalf("not idempotent: %s", client)
		}
	}
	if call("--bin", bin).Changed || !call("all", "--bin", bin, "--uninstall").Changed || call("--uninstall", "--bin", bin).Changed {
		t.Fatal("unexpected automatic setup result")
	}
	assertNoH8SDirsCreated(t, paths)
}

func TestLifecycleCLI(t *testing.T) {
	paths, cli := setupIsolatedCLIEnv(t)
	home := os.Getenv("HOME")
	t.Setenv("USERPROFILE", home)
	for _, key := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME", "GEMINI_CONFIG_DIR", "H8S_HOME"} {
		t.Setenv(key, "")
	}
	exe := filepath.Join(home, "h8s")
	if err := os.WriteFile(exe, []byte("fixture"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"enable", "--uninstall"}, {"disable", "claude", "codex"}, {"enable", "wrong"}, {"uninstall", "--bin", exe, "all"}} {
		if _, err := cli(args...); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	for _, args := range [][]string{{"enable", "--dry-run"}, {"disable", "all"}} {
		out, err := cli(args...)
		if err != nil || strings.Count(out, "skipped") != 3 {
			t.Fatalf("%v: %s %v", args, out, err)
		}
	}
	original := version
	t.Cleanup(func() { version = original })
	manifest := filepath.Join(home, ".gemini", "config", "plugins", "hebi8-spine", "plugin.json")
	for _, cmd := range []string{"enable", "setup"} {
		version = "v0.1.0"
		if cmd == "setup" {
			version = "v0.2.0-rc.2"
		}
		out, err := cli(cmd, "--json", "antigravity", "--bin", exe)
		var res setup.Result
		if err != nil || json.Unmarshal([]byte(out), &res) != nil || !res.Changed {
			t.Fatalf("%s: %s %v", cmd, out, err)
		}
		raw, err := os.ReadFile(manifest)
		if err != nil || !strings.Contains(string(raw), `"version": "`+version[1:]+`"`) {
			t.Fatalf("manifest %s %v", raw, err)
		}
	}
	if out, err := cli("disable", "--bin", exe, "all", "--json"); err != nil || !json.Valid([]byte(out)) || !strings.Contains(out, `"changed":true`) {
		t.Fatalf("disable %s %v", out, err)
	}
	if out, err := cli("enable", "antigravity"); err != nil || !strings.Contains(out, "config.json") {
		t.Fatalf("enable %s %v", out, err)
	}
	if out, err := cli("uninstall", "--bin", exe, "--purge", "--json"); err == nil || out != "" || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("unconfirmed: %s %v", out, err)
	}
	out, err := cli("uninstall", "--bin", exe, "--dry-run", "--json")
	var res setup.UninstallResult
	if err != nil || json.Unmarshal([]byte(out), &res) != nil || !res.DryRun || res.Executable != exe || len(res.PreservedPaths) != 2 || len(res.Clients) != 3 || !res.Clients[2].Changed {
		t.Fatalf("uninstall: %s %v", out, err)
	}
	if _, err := os.Stat(manifest); err != nil {
		t.Fatal(err)
	}
	out, err = cli("uninstall", "--bin", exe, "--keep-configs")
	for _, want := range []string{exe, paths.ConfigDir, paths.DataDir, "--purge"} {
		if err != nil || !strings.Contains(out, want) {
			t.Fatalf("uninstall: %s %v", out, err)
		}
	}
	if _, err := os.Stat(exe); !os.IsNotExist(err) {
		t.Fatalf("executable still present: %v", err)
	}
	if _, err := os.Stat(manifest); err != nil {
		t.Fatal(err)
	}
	assertNoH8SDirsCreated(t, paths)
}

type releaseTransport func(*http.Request) (*http.Response, error)

func (f releaseTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestUpdateCheckCLI(t *testing.T) {
	paths, cli := setupIsolatedCLIEnv(t)
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = releaseTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != "https://api.github.com/repos/Hebi8/hebi8-spine/releases/tags/v99.0.0" {
			return nil, fmt.Errorf("unexpected request %s", req.URL)
		}
		payload, _ := json.Marshal(update.Release{TagName: "v99.0.0", Assets: []update.Asset{
			{Name: "checksums.txt", URL: "https://example.org/checksums.txt"},
			{Name: update.ArchiveAssetName("v99.0.0", runtime.GOOS, runtime.GOARCH), URL: "https://example.org/archive"},
		}})
		return &http.Response{StatusCode: 200, ContentLength: int64(len(payload)), Body: io.NopCloser(strings.NewReader(string(payload)))}, nil
	})
	out, err := cli("update", "--check", "--json", "--force", "--version", "99.0.0")
	var res update.Result
	if err != nil || json.Unmarshal([]byte(out), &res) != nil || res.TargetVersion != "v99.0.0" || !res.CheckOnly || res.Updated {
		t.Fatalf("update --check: %s %v", out, err)
	}
	assertNoH8SDirsCreated(t, paths)
}
