package setup

import (
	"bytes"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/config"
)

func uninstallFixture(t *testing.T) (*Uninstaller, config.Paths, string) {
	t.Helper()
	home := isolated(t)
	for _, key := range []string{"H8S_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME"} {
		t.Setenv(key, "")
	}
	root := filepath.Join(home, "app")
	paths := config.Paths{ConfigDir: filepath.Join(root, "config"), DataDir: filepath.Join(root, "data"), CacheDir: filepath.Join(root, "cache")}
	exe := filepath.Join(root, "bin", "h8s")
	write(t, exe, "fake binary")
	write(t, paths.ConfigFile(), "{}")
	write(t, paths.SpineDB(), "ledger")
	write(t, paths.SnapshotDB(), "cache")
	for _, target := range []string{"claude", "codex", "antigravity"} {
		run(t, Options{Target: target, Bin: exe})
	}
	u := NewUninstaller(strings.NewReader(""), io.Discard)
	u.ExecPath = func() (string, error) { return exe, nil }
	return u, paths, exe
}

func missing(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("expected %q removed: %v", path, err)
		}
	}
}

// Include backups and directory entries so a refusal cannot hide partial edits.
func homeSnapshot(t *testing.T) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(os.Getenv("HOME"), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			files[path] = "dir"
		case d.Type()&os.ModeSymlink != 0:
			files[path], err = os.Readlink(path)
		default:
			files[path] = read(t, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestUninstallDefault(t *testing.T) {
	for _, keep := range []bool{false, true} {
		u, p, exe := uninstallFixture(t)
		home := os.Getenv("HOME")
		plugin := filepath.Join(home, ".gemini", "config", "plugins", name)
		manifest := filepath.Join(plugin, "plugin.json")
		toml := filepath.Join(home, ".codex", "config.toml")
		claude := filepath.Join(home, ".claude.json")
		before := homeSnapshot(t)
		opts := UninstallOptions{KeepConfigs: keep}
		res, err := u.Run(p, opts)
		if err != nil || !res.Changed || res.Executable != exe || !slices.Equal(res.RemovedPaths, []string{p.CacheDir, exe}) || !slices.Equal(res.PreservedPaths, []string{p.ConfigDir, p.DataDir}) || !strings.Contains(strings.Join(res.Notes, " "), "--purge") {
			t.Fatalf("keep=%v: %+v %v", keep, res, err)
		}
		missing(t, exe, p.CacheDir)
		if read(t, p.SpineDB()) != "ledger" || read(t, p.ConfigFile()) != "{}" {
			t.Fatal("data lost")
		}
		if keep {
			for _, f := range []string{manifest, toml, claude} {
				if read(t, f) != before[f] {
					t.Errorf("modified %s", f)
				}
			}
		} else {
			missing(t, plugin)
			if strings.Contains(read(t, toml), name) || strings.Contains(read(t, claude), name) {
				t.Fatal("client still configured")
			}
		}
		if again, err := u.Run(p, opts); err != nil || again.Changed || !strings.Contains(strings.Join(again.Notes, " "), exe) {
			t.Fatalf("not idempotent: %+v %v", again, err)
		}
	}
}

func TestUninstallPurgeConfirmation(t *testing.T) {
	u, p, exe := uninstallFixture(t)
	before := homeSnapshot(t)
	var prompt bytes.Buffer
	u.stderr = &prompt
	opts := UninstallOptions{Purge: true}
	u.in = strings.NewReader("yes\n")
	if _, err := u.Run(p, opts); err == nil || !strings.Contains(err.Error(), "--yes") || prompt.Len() != 0 || !maps.Equal(before, homeSnapshot(t)) {
		t.Fatalf("non-terminal purge: %v", err)
	}
	u.IsTTY = func() bool { return true }
	for _, input := range []string{"", "\n", "n\ny\n", "yes please\n", "YEA\n"} {
		prompt.Reset()
		u.in = strings.NewReader(input)
		if _, err := u.Run(p, opts); err == nil || !maps.Equal(before, homeSnapshot(t)) {
			t.Fatalf("accepted %q or wrote data", input)
		}
		for _, want := range []string{p.ConfigDir, p.DataDir, p.CacheDir, "[y/N]: "} {
			if !strings.Contains(prompt.String(), want) {
				t.Fatalf("missing %s in %q", want, prompt.String())
			}
		}
	}
	u.in = strings.NewReader("  YeS  \r\n")
	if _, err := u.Run(p, opts); err != nil {
		t.Fatal(err)
	}
	missing(t, p.ConfigDir, p.DataDir, p.CacheDir, exe)
}

func TestUninstallDryRunAndHome(t *testing.T) {
	for _, foreign := range []bool{false, true} {
		u, p, exe := uninstallFixture(t)
		root := filepath.Dir(p.DataDir)
		t.Setenv("H8S_HOME", root)
		other := filepath.Join(root, "other", "user-file")
		if foreign {
			write(t, other, "keep")
		}
		before := homeSnapshot(t)
		opts := UninstallOptions{Purge: true, DryRun: true}
		preview, err := u.Run(p, opts)
		if err != nil || !preview.DryRun || !preview.Changed || len(preview.Clients) != 3 || !maps.Equal(before, homeSnapshot(t)) {
			t.Fatalf("dry run: %+v %v", preview, err)
		}
		for _, c := range preview.Clients {
			if len(c.Files) == 0 {
				t.Errorf("missing changes for %s", c.Name)
			}
		}
		for _, path := range []string{p.ConfigDir, p.DataDir, p.CacheDir, exe} {
			if !slices.Contains(preview.RemovedPaths, path) {
				t.Errorf("missing %s", path)
			}
		}
		opts.DryRun = false
		opts.Yes = true
		res, err := u.Run(p, opts)
		if err != nil || !slices.Equal(preview.RemovedPaths, res.RemovedPaths) || !slices.Equal(preview.PreservedPaths, res.PreservedPaths) {
			t.Fatalf("preview %+v result %+v %v", preview, res, err)
		}
		missing(t, p.ConfigDir, p.DataDir, p.CacheDir, exe)
		if foreign {
			if read(t, other) != "keep" || !slices.Contains(res.PreservedPaths, root) {
				t.Fatal("lost unrelated file")
			}
		} else {
			missing(t, root)
		}
	}
}

func TestUninstallRejectsUnsafePaths(t *testing.T) {
	u, p, exe := uninstallFixture(t)
	home := os.Getenv("HOME")
	work := filepath.Join(home, "projects", "work")
	if err := os.MkdirAll(work, 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(work)
	cfg, _ := os.UserConfigDir()
	cache, _ := os.UserCacheDir()
	unsafe := []string{"", ".", string(filepath.Separator), home, work, filepath.Dir(work), exe, filepath.Dir(exe), filepath.Dir(p.DataDir), os.TempDir(), cfg, cache}
	for _, dir := range []string{".config", ".local", ".local/share", ".cache", ".local/bin"} {
		unsafe = append(unsafe, filepath.Join(home, dir))
	}
	for _, key := range []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME"} {
		dir := filepath.Join(home, key)
		t.Setenv(key, dir)
		unsafe = append(unsafe, dir)
	}
	for _, dir := range []string{home, filepath.Dir(work), filepath.Dir(exe)} {
		link := filepath.Join(home, "alias-"+filepath.Base(dir))
		if err := os.Symlink(dir, link); err != nil {
			t.Fatal(err)
		}
		unsafe = append(unsafe, link)
	}
	for _, alias := range []string{filepath.Join(home, "PROJECTS"), filepath.Join(filepath.Dir(p.DataDir), "BIN")} {
		if _, err := os.Stat(alias); err == nil {
			unsafe = append(unsafe, alias)
		}
	}
	before := homeSnapshot(t)
	for _, dir := range unsafe {
		bad := p
		bad.DataDir = dir
		if _, err := u.Run(bad, UninstallOptions{Purge: true, DryRun: true}); err == nil {
			t.Errorf("allowed unsafe directory %q", dir)
		}
	}
	t.Setenv("H8S_HOME", home)
	if _, err := u.Run(p, UninstallOptions{Purge: true, DryRun: true}); err == nil {
		t.Fatal("allowed unsafe H8S_HOME")
	}
	t.Setenv("H8S_HOME", "")
	bad := p
	bad.ConfigDir = filepath.Dir(exe)
	if _, err := u.Run(bad, UninstallOptions{Purge: true, Yes: true}); err == nil {
		t.Fatal("allowed executable parent")
	}
	if _, err := u.Run(p, UninstallOptions{Bin: p.DataDir}); err == nil {
		t.Fatal("allowed binary directory")
	}
	if !maps.Equal(before, homeSnapshot(t)) {
		t.Fatal("modified files during failed preflight")
	}
}

func TestUninstallPreservesOverlappingCache(t *testing.T) {
	u, p, _ := uninstallFixture(t)
	alias := filepath.Join(os.Getenv("HOME"), "alias")
	if err := os.Symlink(p.DataDir, alias); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{p.DataDir, p.ConfigDir, filepath.Dir(p.DataDir), filepath.Join(p.ConfigDir, "nested"), alias, os.Getenv("HOME")} {
		p.CacheDir = dir
		if dir != os.Getenv("HOME") {
			write(t, p.SnapshotDB(), "keep")
		}
		res, err := u.Run(p, UninstallOptions{KeepConfigs: true})
		if err != nil || !slices.Contains(res.PreservedPaths, dir) || read(t, p.SpineDB()) != "ledger" || read(t, p.ConfigFile()) != "{}" {
			t.Fatalf("cache %s: %+v %v", dir, res, err)
		}
		if dir != os.Getenv("HOME") && read(t, p.SnapshotDB()) != "keep" {
			t.Fatal("cache removed")
		}
	}
}

func TestUninstallBinaryEntry(t *testing.T) {
	u, p, exe := uninstallFixture(t)
	home := os.Getenv("HOME")
	t.Setenv("PATH", home)
	if err := os.Chmod(exe, 0755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "h8s")
	if err := os.Symlink(exe, link); err != nil {
		t.Fatal(err)
	}
	res, err := u.Run(p, UninstallOptions{Bin: "h8s"})
	if err != nil || res.Executable != link || read(t, exe) != "fake binary" {
		t.Fatalf("symlink: %+v %v", res, err)
	}
	missing(t, link)
	if err := os.Symlink(filepath.Dir(exe), link); err != nil {
		t.Fatal(err)
	}
	if _, err := u.Run(p, UninstallOptions{Bin: link}); err != nil || read(t, exe) != "fake binary" {
		t.Fatalf("directory symlink: %v", err)
	}
	missing(t, link)
	u.GOOS = "windows"
	win := exe + ".exe"
	write(t, win, "current")
	write(t, win+".old", "previous")
	if _, err := u.Run(p, UninstallOptions{Bin: win}); err != nil {
		t.Fatal(err)
	}
	missing(t, win, win+".old")
}

func TestUninstallProtectedAncestors(t *testing.T) {
	base := isolated(t)
	home := filepath.Join(base, "users", "test")
	tmp := filepath.Join(base, "scratch", "tmp")
	for key, path := range map[string]string{
		"HOME": home, "USERPROFILE": home, "TMPDIR": tmp, "TMP": tmp, "TEMP": tmp,
		"APPDATA": filepath.Join(home, "AppData", "Roaming"), "LOCALAPPDATA": filepath.Join(home, "AppData", "Local"),
		"XDG_CONFIG_HOME": "", "XDG_CACHE_HOME": "", "XDG_DATA_HOME": filepath.Join(base, "shared", "data"),
	} {
		t.Setenv(key, path)
	}
	cfg, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(tmp, "child")
	for _, dir := range []string{cfg, child, filepath.Join(base, "shared")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(filepath.Join(base, "shared"), alias); err != nil {
		t.Fatal(err)
	}
	// A dangling entry at a protected path stays protected through a parent alias.
	if err := os.Symlink(filepath.Join(base, "missing"), os.Getenv("XDG_DATA_HOME")); err != nil {
		t.Fatal(err)
	}
	// Keep both cwd and the executable outside the protected subtrees.
	t.Chdir(base)
	res := UninstallResult{Executable: filepath.Join(base, "bin", "h8s")}
	for _, dir := range []string{
		filepath.Dir(home), filepath.Dir(cfg), os.TempDir(), filepath.Dir(os.TempDir()),
		filepath.Join(base, "shared"), alias, filepath.Join(alias, "data"),
	} {
		if _, err := res.checkedDir(dir, true); err == nil {
			t.Errorf("allowed protected directory or ancestor %q", dir)
		}
	}
	if got, err := res.checkedDir(child, true); err != nil || got != child {
		t.Fatalf("rejected temporary child %q: %v", got, err)
	}
}

func TestUninstallWhitespacePaths(t *testing.T) {
	u, paths, exe := uninstallFixture(t)
	home := os.Getenv("HOME")
	t.Chdir(home)
	t.Setenv("XDG_CONFIG_HOME", " ~/custom-xdg ")
	res := UninstallResult{Executable: exe}
	for _, dir := range []string{"   ", "\t", " . ", filepath.Join(home, "custom-xdg")} {
		if _, err := res.checkedDir(dir, true); err == nil {
			t.Errorf("allowed %q", dir)
		}
	}
	opts := UninstallOptions{Purge: true, DryRun: true}
	t.Setenv("H8S_HOME", " ~ ")
	if _, err := u.Run(paths, opts); err == nil {
		t.Fatal("allowed padded home")
	}
	t.Setenv("H8S_HOME", "   ")
	if _, err := u.Run(paths, opts); err != nil {
		t.Fatalf("blank H8S_HOME must be ignored: %v", err)
	}
}

func TestUninstallDanglingLinks(t *testing.T) {
	for _, purge := range []bool{false, true} {
		u, paths, exe := uninstallFixture(t)
		home := os.Getenv("HOME")
		plugin := filepath.Join(home, ".gemini", "config", "plugins", name)
		dirs := []string{paths.CacheDir}
		if purge {
			dirs = append(dirs, paths.ConfigDir, paths.DataDir)
		}
		target := filepath.Join(home, "missing")
		for _, path := range append(dirs, plugin) {
			if err := os.Rename(path, path+".saved"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
		}
		before := homeSnapshot(t)
		opts := UninstallOptions{Purge: purge, DryRun: true, Yes: true}
		preview, err := u.Run(paths, opts)
		if err != nil || !maps.Equal(before, homeSnapshot(t)) {
			t.Fatalf("dry run with dangling links: %v", err)
		}
		for _, dir := range dirs {
			if !slices.Contains(preview.RemovedPaths, dir) {
				t.Errorf("missing planned removal of %s", dir)
			}
		}
		if !slices.ContainsFunc(preview.Clients[2].Files, func(f File) bool { return f.Path == plugin && f.Action == "remove" }) {
			t.Fatal("missing plugin link removal")
		}
		opts.DryRun = false
		if _, err := u.Run(paths, opts); err != nil {
			t.Fatal(err)
		}
		missing(t, dirs...)
		missing(t, exe, plugin, target)
	}
}

func TestUninstallDevNull(t *testing.T) {
	_, paths, exe := uninstallFixture(t)
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()
	var prompt bytes.Buffer
	u := NewUninstaller(devNull, &prompt)
	u.ExecPath = func() (string, error) { return exe, nil }
	before := homeSnapshot(t)
	_, err = u.Run(paths, UninstallOptions{Purge: true})
	if err == nil || err.Error() != "uninstall --purge requires --yes when stdin is not a terminal" || prompt.Len() != 0 || !maps.Equal(before, homeSnapshot(t)) {
		t.Fatalf("null input: %v, prompt %q", err, prompt.String())
	}
}
