package setup

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func isolated(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	if real, err := filepath.EvalSymlinks(home); err == nil {
		home = real
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, key := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR", "GEMINI_CONFIG_DIR"} {
		t.Setenv(key, "")
	}
	return home
}

func run(t *testing.T, opts Options) Result {
	t.Helper()
	r, err := Run(opts)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func write(t *testing.T, path, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(s), 0640); err != nil {
		t.Fatal(err)
	}
}

func readJSON(t *testing.T, path string) object {
	t.Helper()
	var v object
	if err := json.Unmarshal([]byte(read(t, path)), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func unchanged(t *testing.T, opts Options, files []File) {
	t.Helper()
	original := map[string]string{}
	stamp := time.Unix(123456, 0)
	for _, file := range files {
		original[file.Path] = read(t, file.Path)
		if err := os.Chtimes(file.Path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	if res := run(t, opts); res.Changed {
		t.Fatalf("repeated setup changed files: %+v", res)
	}
	for path, before := range original {
		info, err := os.Stat(path)
		if err != nil || !info.ModTime().Equal(stamp) || before != read(t, path) {
			t.Fatalf("file changed on rerun: %s %v", path, err)
		}
	}
}

func TestDiscoveryAndFreshInstall(t *testing.T) {
	home := isolated(t)
	bin := filepath.Join(home, "my bin", "h8s")
	for _, target := range []string{"", "all"} {
		res := run(t, Options{Target: target, Bin: bin})
		if len(res.Clients) != 3 || res.Changed {
			t.Fatalf("unexpected plan: %+v", res)
		}
		for _, c := range res.Clients {
			if !c.Skipped {
				t.Fatalf("not skipped: %+v", c)
			}
		}
	}
	targets := []string{"claude", "codex", "antigravity"}
	for _, target := range targets {
		if res := run(t, Options{Target: target, Bin: bin, Action: Remove}); res.Changed {
			t.Fatalf("absent uninstall: %+v", res)
		}
		res := run(t, Options{Target: target, Bin: bin, DryRun: true})
		if !res.Changed || len(res.Clients) != 1 || len(res.Clients[0].Files) < 2 {
			t.Fatalf("dry run: %+v", res)
		}
	}
	if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
		t.Fatalf("wrote files: %v %v", entries, err)
	}
	var files []File
	for _, target := range targets {
		opts := Options{Target: target, Bin: bin}
		res := run(t, opts)
		if !res.Changed || res.Clients[0].Skipped {
			t.Fatalf("explicit install: %+v", res)
		}
		for _, f := range res.Clients[0].Files {
			info, err := os.Stat(f.Path)
			mode := os.FileMode(0600)
			if strings.Contains(f.Path, "plugins") && filepath.Base(f.Path) != "mcp_config.json" {
				mode = 0644
			}
			if err != nil || f.Action != "create" || info.Mode().Perm() != mode {
				t.Fatalf("created %s: %v %v", f.Path, info, err)
			}
			if _, err := os.Stat(f.Path + ".bak"); !os.IsNotExist(err) {
				t.Fatalf("backed up new file: %s", f.Path)
			}
		}
		files = append(files, res.Clients[0].Files...)
		unchanged(t, opts, res.Clients[0].Files)
	}
	unchanged(t, Options{Bin: bin, Target: "all"}, files)
	if len(files) != 8 {
		t.Fatalf("expected 8 files, got %d", len(files))
	}
	for _, host := range []string{"claude", "codex"} {
		path := filepath.Join(home, ".claude", "settings.json")
		if host == "codex" {
			path = filepath.Join(home, ".codex", "hooks.json")
		}
		root := readJSON(t, path)
		if root["mcpServers"] != nil {
			t.Fatal("MCP stored in hook file")
		}
		hooks := root["hooks"].(object)
		for _, event := range []string{"SessionStart", "SubagentStart", "UserPromptSubmit"} {
			group := hooks[event].([]any)[0].(object)
			handler := group["hooks"].([]any)[0].(object)
			matcher, cmd, status := "startup|resume|clear|compact|fork", `"`+bin+`" hook `+host, "Loading hebi8-spine context..."
			switch event {
			case "SubagentStart":
				matcher = ".*"
				cmd += " --subagent"
				status = "Loading hebi8-spine worker context..."
			case "UserPromptSubmit":
				matcher = ".*"
				status = "Checking hebi8-spine context..."
			}
			if group["matcher"] != matcher || handler["command"] != cmd || handler["type"] != "command" || handler["timeout"] != float64(5) {
				t.Fatalf("hook: %v", group)
			}
			if host == "codex" {
				if handler["statusMessage"] != status {
					t.Fatalf("message: %v", handler)
				}
				if event == "SessionStart" || event == "SubagentStart" {
					if handler["additionalContextLimit"] != float64(8000) {
						t.Fatalf("expected codex %s additionalContextLimit=8000: %v", event, handler)
					}
				} else if handler["additionalContextLimit"] != nil {
					t.Fatalf("unexpected additionalContextLimit on %s: %v", event, handler)
				}
			} else if handler["additionalContextLimit"] != nil {
				t.Fatalf("unexpected additionalContextLimit on %s: %v", host, handler)
			}
		}
	}
	mcp := readJSON(t, filepath.Join(home, ".claude.json"))["mcpServers"].(object)[name].(object)
	if mcp["type"] != "stdio" || mcp["command"] != bin || mcp["args"].([]any)[0] != "mcp" {
		t.Fatalf("claude MCP: %v", mcp)
	}
	cfg := filepath.Join(home, ".gemini", "config")
	plugin := filepath.Join(cfg, "plugins", name)
	manifest := readJSON(t, filepath.Join(plugin, "plugin.json"))
	if manifest["name"] != name || manifest["version"] != "0.1.0" || manifest["$schema"] != "https://antigravity.google/schemas/v1/plugin.json" {
		t.Fatalf("manifest: %v", manifest)
	}
	pluginHooks := readJSON(t, filepath.Join(plugin, "hooks.json"))[name+"-hooks"].(object)
	for _, ev := range []string{"SessionStart", "PreInvocation"} {
		hook := pluginHooks[ev].([]any)[0].(object)
		if hook["command"] != `"`+bin+`" hook antigravity || echo {}` || hook["timeout"] != float64(10) {
			t.Fatalf("plugin hook %s: %v", ev, hook)
		}
	}
	if readJSON(t, filepath.Join(plugin, "mcp_config.json"))["mcpServers"].(object)[name].(object)["command"] != bin {
		t.Fatal("plugin MCP")
	}
	if readJSON(t, filepath.Join(cfg, "config.json"))["plugins"].(object)[name].(object)["enabled"] != true {
		t.Fatal("plugin disabled")
	}
}

func TestMergeBackupAndUninstall(t *testing.T) {
	home := isolated(t)
	claude, codex, gemini := filepath.Join(home, "one"), filepath.Join(home, "two"), filepath.Join(home, "three")
	t.Setenv("CLAUDE_CONFIG_DIR", claude)
	t.Setenv("CODEX_HOME", codex)
	t.Setenv("GEMINI_CONFIG_DIR", gemini)
	bin := filepath.Join(home, `bin $"x`, "h8s")
	claudeHooks := filepath.Join(claude, "settings.json")
	claudeMCP := filepath.Join(claude, ".claude.json")
	codexHooks := filepath.Join(codex, "hooks.json")
	toml := filepath.Join(codex, "config.toml")
	global := filepath.Join(gemini, "config.json")
	sibling := filepath.Join(gemini, "plugins", "other-plugin", "file")
	gh, gm := filepath.Join(gemini, "hooks.json"), filepath.Join(gemini, "mcp_config.json")
	for host, path := range map[string]string{"claude": claudeHooks, "codex": codexHooks} {
		write(t, path, strings.ReplaceAll(`{"permissions":{"allow":["read"]},"enabledPlugins":{"other":true},"env":{"K":"v"},"mcpServers":{"other":{},"hebi8-spine":{}},"hooks":{
   "SessionStart":[{"matcher":"other","hooks":[{"command":"third party"},{"command":"\"/old path/h8s.exe\" hook HOST --subagent"}]}],
   "Stop":[{"hooks":[{"command":"my-h8s hook HOST"}]}],
   "Legacy":[{"hooks":[{"command":"h8s hook HOST"}]}]}}`, "HOST", host))
	}
	write(t, claudeMCP, `{"oauthAccount":{"id":9007199254740993},"projects":{"abc":{}},"mcpServers":{"other":{"command":"third party"}}}`)
	const prefix = "# head\nmodel = 'example'\n# next\n[features] # keep\n  hooks = false # false\ncodex_hooks = false\nmore = true\n\n"
	const suffix = "[mcp_servers.other]\ncommand = 'x#y'\n\n# keep me\n[extra]\nmultiline = '''\n[mcp_servers.hebi8-spine]\n'''\n"
	original := prefix + "[mcp_servers.\"hebi8-spine\"] # original\ncommand = 'old' # detail\n# end\n" + suffix
	write(t, toml, original)
	if err := os.Chmod(toml, 0640); err != nil {
		t.Fatal(err)
	}
	write(t, global, "\xef\xbb\xbf"+`{"plugins":{"other-plugin":{"enabled":false}},"theme":"dark"}`)
	write(t, sibling, "unchanged")
	write(t, gh, `{"hebi8-spine-hooks":{},"other":true}`)
	write(t, gm, `{"mcpServers":{"hebi8-spine":{},"other":{}}}`)
	opts := Options{Bin: bin, DryRun: true}
	if res := run(t, opts); !res.Changed {
		t.Fatal("expected changes")
	}
	if _, err := os.Stat(toml + ".bak"); !os.IsNotExist(err) || read(t, toml) != original {
		t.Fatal("dry-run wrote data")
	}
	opts.DryRun = false
	res := run(t, opts)
	if !res.Changed {
		t.Fatal("expected install")
	}
	var files []File
	for _, c := range res.Clients {
		if c.Skipped {
			t.Fatalf("skipped %s", c.Name)
		}
		files = append(files, c.Files...)
	}
	unchanged(t, opts, files)
	updated := read(t, toml)
	if info, err := os.Stat(toml); err != nil || info.Mode().Perm() != 0640 {
		t.Fatalf("mode changed: %v %v", info, err)
	}
	if !strings.Contains(updated, `bin $\"x`) || !strings.Contains(updated, `args = ["mcp"]`) || !strings.Contains(updated, "# original\n# detail\n# end\n") || strings.Contains(updated, "'old'") {
		t.Fatalf("bad TOML: %s", updated)
	}
	if read(t, gh) != `{"hebi8-spine-hooks":{},"other":true}` || !strings.Contains(read(t, gm), name) {
		t.Fatal("modified global config on install")
	}
	if _, err := os.Stat(filepath.Join(home, ".claude.json")); !os.IsNotExist(err) {
		t.Fatal("ignored custom config")
	}
	for _, path := range []string{claudeHooks, codexHooks} {
		groups := readJSON(t, path)["hooks"].(object)["SessionStart"].([]any)
		if len(groups) != 2 || len(groups[0].(object)["hooks"].([]any)) != 1 || strings.Contains(read(t, path), "old path") {
			t.Fatalf("hook merge: %s", read(t, path))
		}
	}
	opts.Action = Remove
	opts.DryRun = true
	if !run(t, opts).Changed || read(t, toml) != updated {
		t.Fatal("uninstall dry run")
	}
	opts.DryRun = false
	if !run(t, opts).Changed || run(t, opts).Changed {
		t.Fatal("uninstall not idempotent")
	}
	for _, path := range []string{claudeHooks, codexHooks} {
		raw := read(t, path)
		for _, key := range []string{"third party", "other", "my-h8s", "permissions", "enabledPlugins", "env"} {
			if !strings.Contains(raw, key) {
				t.Errorf("lost %s: %s", key, raw)
			}
		}
		for _, key := range []string{"SubagentStart", "UserPromptSubmit", "Legacy", "old path", bin} {
			if strings.Contains(raw, key) {
				t.Errorf("left %s: %s", key, raw)
			}
		}
	}
	if strings.Contains(read(t, claudeHooks), name) {
		t.Fatal("stale Claude MCP")
	}
	for _, key := range []string{"9007199254740993", "projects", "third party"} {
		if !strings.Contains(read(t, claudeMCP), key) {
			t.Fatalf("lost %s", key)
		}
	}
	for _, path := range []string{claudeMCP, global, gm, gh} {
		raw := read(t, path)
		if strings.Contains(raw, name) || !strings.Contains(raw, "other") {
			t.Errorf("uninstall: %s", raw)
		}
	}
	if _, err := os.Stat(filepath.Join(gemini, "plugins", name)); !os.IsNotExist(err) || read(t, sibling) != "unchanged" || !strings.Contains(read(t, global), "dark") {
		t.Fatal("plugin cleanup")
	}
	if read(t, toml+".bak") != original {
		t.Fatal("backup overwritten")
	}
	want := strings.ReplaceAll(prefix, "= false", "= true") + "# original\n# detail\n# end\n" + suffix
	if got := read(t, toml); got != want {
		t.Fatalf("after uninstall: %q want %q", got, want)
	}
}

func TestPathsAndInvalidConfig(t *testing.T) {
	home := isolated(t)
	real := filepath.Join(home, "release", "h8s")
	write(t, real, "")
	if err := os.Chmod(real, 0755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "h8s")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", home)
	if got, err := resolveBin("h8s"); err != nil || got != link {
		t.Fatalf("PATH: %s %v", got, err)
	}
	for _, argv := range []string{link, "h8s", "missing"} {
		if got := stableEntry(real, argv); got != link {
			t.Errorf("entry: %s", got)
		}
	}
	write(t, filepath.Join(home, ".claude.json"), "{}")
	r := run(t, Options{Bin: link})
	if !r.Clients[0].Changed || !r.Clients[1].Skipped || !r.Clients[2].Skipped {
		t.Fatalf("discovery: %+v", r)
	}
	write(t, filepath.Join(home, ".codex", "hooks.json"), "{}{}")
	if _, err := Run(Options{Bin: real}); err == nil {
		t.Fatal("accepted malformed JSON")
	}
	if _, err := os.Stat(filepath.Join(home, ".claude.json.bak")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(read(t, filepath.Join(home, ".claude.json")), link) {
		t.Fatal("applied partial changes")
	}
}

func TestTOMLFeatureInsert(t *testing.T) {
	for _, input := range []string{"", "[features]", "[features]\r\n# note\r\nother = true\r\n[other]\r\nhooks = false\r\n", "[other]\nhooks = false"} {
		got := string(editTOML([]byte(input), "/bin/h8s", false))
		if strings.Count(got, "codex_hooks = true") != 1 || strings.Count(got, "[features]") != 1 || strings.Contains(input, "hooks = false") != strings.Contains(got, "hooks = false") || got != string(editTOML([]byte(got), "/bin/h8s", false)) {
			t.Errorf("TOML: %q", got)
		}
	}
}

func TestTOMLFeatureValues(t *testing.T) {
	before := `[features] # keep
codex_hooks = "legacy"   # false in a comment
hooks = true # false
"other" = false
`
	want := strings.Replace(before, `"legacy"   #`, "true #", 1)
	got := string(editTOML([]byte(before), "/bin/h8s", false))
	if !strings.HasPrefix(got, want) || strings.Count(got, "codex_hooks") != 1 {
		t.Fatalf("feature lines: %s", got)
	}
}

func TestManagedHook(t *testing.T) {
	for cmd, want := range map[string]bool{
		"h8s hook claude": true,
		`exec "/old dir/h8s" hook claude --subagent`: true,
		`'/bin/h8s.exe' hook claude`:                 true,
		"my-h8s hook claude":                         false,
		"echo h8s hook claude":                       false,
		"h8s hook claude-other":                      false,
		"h8s hook codex":                             false,
		"h8s other hook claude":                      false,
	} {
		if got := managed(cmd, "claude", "/bin/h8s"); got != want {
			t.Errorf("%q: got %v", cmd, got)
		}
	}
}

func TestTOMLNestedArraysAndServerSubtables(t *testing.T) {
	const features = `[features]
nested = [
  ["a", "b"]
]
more = [
  ["["], # ]
  ["single"]
]
codex_hooks = false
`
	const server = `[mcp_servers.hebi8-spine]
command = "old"
args = [
  ["nested", "args"]
]
`
	const sub = `[mcp_servers.hebi8-spine.env]
EXAMPLE = "custom"
[mcp_servers."hebi8-spine".extra.child]
value = 3
`
	const other = `[[mcp_servers.hebi8-spine-other.items]]
key = "keep"
[projects."path,with=punctuation"]
enabled = true
`
	got := string(editTOML([]byte(features+server+sub+other), "/bin/h8s", false))
	enabled := strings.Replace(features, "false", "true", 1)
	want := enabled + "[mcp_servers.hebi8-spine]\ncommand = \"/bin/h8s\"\nargs = [\"mcp\"]\n" + sub + other
	if got != want || string(editTOML([]byte(got), "/bin/h8s", false)) != got {
		t.Fatalf("install: %q, want %q", got, want)
	}
	if removed := string(editTOML([]byte(got), "", true)); removed != enabled+other {
		t.Fatalf("uninstall: %q", removed)
	}
}

func TestTOMLFeatureContinuations(t *testing.T) {
	for _, tc := range []struct{ before, want string }{
		{"  codex_hooks = # empty", "  codex_hooks = true # empty"},
		{"\t'codex_hooks'=[\n [1,2]\n]", "\t'codex_hooks' = true"},
		{"codex_hooks = '''old\n[other]\n'''", "codex_hooks = true"},
		{"codex_hooks = \"\"\"\n[features]\n\"\"\" # keep", "codex_hooks = true\n# keep"},
	} {
		before := "[features]\n" + tc.before + "\n  hooks=false # preserve\nnext = 1\n"
		want := "[features]\n" + tc.want + "\n  hooks = true # preserve\nnext = 1\n"
		got := string(editTOML([]byte(before), "/bin/h8s", false))
		if !strings.HasPrefix(got, want) || string(editTOML([]byte(got), "/bin/h8s", false)) != got {
			t.Errorf("feature lines: %q, want prefix %q", got, want)
		}
	}
}

func TestTOMLRetainedCommentNewline(t *testing.T) {
	for _, nl := range []string{"\n", "\r\n"} {
		for _, last := range []string{"args = [] # tail", "# tail"} {
			before := []byte("[mcp_servers.hebi8-spine]" + nl + last)
			if got := string(editTOML(before, "", true)); got != "# tail"+nl {
				t.Errorf("uninstall: %q", got)
			}
		}
	}
}

func TestToggleExistingPlugin(t *testing.T) {
	home := isolated(t)
	t.Setenv("PATH", home)
	cfg := filepath.Join(home, ".gemini", "config")
	plugin := filepath.Join(cfg, "plugins", name)
	global := filepath.Join(cfg, "config.json")
	manifest := filepath.Join(plugin, "plugin.json")
	hooks := filepath.Join(plugin, "hooks.json")
	script := filepath.Join(plugin, "post-checkpoint.py")
	mcp := filepath.Join(plugin, "mcp_config.json")
	write(t, global, `{"theme":"dark","plugins":{"hebi8-spine":{"enabled":false,"custom":42},"other":{}}}`)
	write(t, manifest, `{"version":"custom"}`)
	write(t, hooks, `{"custom":{"Stop":[]}}`)
	write(t, script, "custom script")
	write(t, filepath.Join(home, "custom.json"), "custom MCP")
	if err := os.Symlink(filepath.Join(home, "custom.json"), mcp); err != nil {
		t.Fatal(err)
	}
	stamp := time.Unix(123456, 0)
	for _, f := range []string{manifest, hooks, script} {
		if err := os.Chtimes(f, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	checkConfig := func(enabled bool) {
		t.Helper()
		root := readJSON(t, global)
		plugins := root["plugins"].(object)
		entry := plugins[name].(object)
		if entry["enabled"] != enabled || entry["custom"] != float64(42) || root["theme"] != "dark" || plugins["other"] == nil {
			t.Fatalf("lost plugin settings: %v", root)
		}
	}
	opts := Options{Target: "antigravity", Action: Enable}
	res := run(t, opts)
	if files := res.Clients[0].Files; len(files) != 1 || files[0].Path != global {
		t.Fatalf("unexpected enable: %+v", res)
	}
	checkConfig(true)
	unchanged(t, opts, res.Clients[0].Files)
	for _, f := range []string{"mcp_config.json", "hooks.json"} {
		write(t, filepath.Join(cfg, f), `{"hebi8-spine":{},"hebi8-spine-hooks":{},"mcpServers":{"hebi8-spine":{},"other":{}},"other":true}`)
	}
	opts.Action = Disable
	opts.DryRun = true
	if !run(t, opts).Changed {
		t.Fatal("expected disable plan")
	}
	checkConfig(true)
	opts.DryRun = false
	res = run(t, opts)
	checkConfig(false)
	unchanged(t, opts, res.Clients[0].Files)
	for _, path := range []string{manifest, hooks, script} {
		if info, err := os.Stat(path); err != nil || !info.ModTime().Equal(stamp) {
			t.Fatalf("modified %s: %v", path, err)
		}
	}
	if _, err := os.Readlink(mcp); err != nil || read(t, mcp) != "custom MCP" {
		t.Fatalf("replaced plugin symlink: %v", err)
	}
	legacyMCP := readJSON(t, filepath.Join(cfg, "mcp_config.json"))
	servers := legacyMCP["mcpServers"].(object)
	legacyHooks := readJSON(t, filepath.Join(cfg, "hooks.json"))
	for _, root := range []object{legacyMCP, legacyHooks} {
		if root[name] != nil || root[name+"-hooks"] != nil || root["other"] != true {
			t.Fatal("legacy cleanup", root)
		}
	}
	if servers[name] != nil || servers["other"] == nil {
		t.Fatal("legacy cleanup", legacyMCP, legacyHooks)
	}

	opts.Action, opts.Bin, opts.Version = Enable, filepath.Join(home, "bin", "h8s"), "v2.3.4-rc.1"
	run(t, opts)
	checkConfig(true)
	if readJSON(t, manifest)["version"] != "2.3.4-rc.1" || !strings.Contains(read(t, hooks), opts.Bin) || read(t, filepath.Join(home, "custom.json")) != "custom MCP" {
		t.Fatal("explicit rebind did not replace managed files safely")
	}
	opts.Action, opts.Version = Install, "devel-dirty"
	run(t, opts)
	checkConfig(true)
	if readJSON(t, manifest)["version"] != "0.1.0" {
		t.Fatal("expected development fallback")
	}
}

func TestDisablePluginDiscovery(t *testing.T) {
	home := isolated(t)
	cfg := filepath.Join(home, ".gemini", "config")
	global := filepath.Join(cfg, "config.json")
	opts := Options{Target: "antigravity", Action: Disable}
	if run(t, opts).Changed {
		t.Fatal("created a missing client")
	}
	if _, err := os.Stat(cfg); !os.IsNotExist(err) {
		t.Fatalf("unexpected directory: %v", err)
	}
	const original = `{"plugins":{"other":{}}}`
	write(t, global, original)
	if run(t, opts).Changed || read(t, global) != original {
		t.Fatal("disabled uninstalled plugin")
	}
	write(t, global, `{"plugins":{"hebi8-spine":{"extra":"keep"}}}`)
	run(t, opts)
	entry := readJSON(t, global)["plugins"].(object)[name].(object)
	if entry["enabled"] != false || entry["extra"] != "keep" {
		t.Fatal(entry)
	}
	if err := os.Remove(global); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(cfg, "plugins", name, "custom"), "keep")
	run(t, opts)
	if readJSON(t, global)["plugins"].(object)[name].(object)["enabled"] != false {
		t.Fatal("directory alone should permit disable")
	}
}

func TestToggleHooksWithoutExecutable(t *testing.T) {
	home := isolated(t)
	t.Setenv("PATH", home)
	bin := filepath.Join(home, "bin", "h8s")
	toml := filepath.Join(home, ".codex", "config.toml")
	write(t, toml, "# keep\n[mcp_servers.other]\ncommand = 'tool'\n")
	files := []string{filepath.Join(home, ".claude", "settings.json"), filepath.Join(home, ".codex", "hooks.json")}
	for _, f := range files {
		write(t, f, `{"hooks":{"SessionStart":[{"hooks":[{"command":"third party"}]}]}}`)
	}
	opts := Options{Action: Enable, Bin: bin}
	if !run(t, opts).Changed || run(t, opts).Changed {
		t.Fatal("not idempotent")
	}
	for _, action := range []Action{Disable, Remove} {
		run(t, opts)
		if !run(t, Options{Action: action}).Changed || run(t, Options{Action: action}).Changed {
			t.Fatal("expected idempotent removal")
		}
		for _, f := range files {
			if raw := read(t, f); !strings.Contains(raw, "third party") || strings.Contains(raw, "h8s") || strings.Contains(raw, "SubagentStart") || strings.Contains(raw, "UserPromptSubmit") {
				t.Fatal(raw)
			}
		}
		raw := read(t, toml)
		if !strings.Contains(raw, "# keep\n[mcp_servers.other]") || !strings.Contains(raw, "codex_hooks = true") || strings.Contains(raw, name) || strings.Contains(read(t, filepath.Join(home, ".claude.json")), name) {
			t.Fatal(raw)
		}
	}
	if managed(`"" hook claude`, "claude", "") || !managed("h8s hook claude", "claude", "") {
		t.Fatal("unexpected empty binary match")
	}
}
