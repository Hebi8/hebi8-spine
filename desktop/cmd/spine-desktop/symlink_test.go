package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestEnsureCLISymlink(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	binDir := filepath.Join(root, "bin")

	makeBundle := func(name string, withH8S bool) (exePath, bundledSpine, bundledH8S string) {
		app := filepath.Join(root, name, "Spine.app", "Contents")
		exePath = filepath.Join(app, "MacOS", "Spine")
		bundledSpine = filepath.Join(app, "Resources", "bin", "spine")
		bundledH8S = filepath.Join(app, "Resources", "bin", "h8s")
		_ = os.MkdirAll(filepath.Dir(exePath), 0o755)
		_ = os.MkdirAll(filepath.Dir(bundledSpine), 0o755)
		_ = os.WriteFile(exePath, []byte("exe"), 0o755)
		_ = os.WriteFile(bundledSpine, []byte("cli"), 0o755)
		if withH8S {
			_ = os.WriteFile(bundledH8S, []byte("h8s"), 0o755)
		}
		return exePath, bundledSpine, bundledH8S
	}

	// 1. Creates spine and h8s symlinks when missing, and never creates swc.
	exe1, spine1, h8s1 := makeBundle("v1", true)
	if err := EnsureCLISymlink(exe1, binDir); err != nil {
		t.Fatalf("create symlink: %v", err)
	}
	if got, err := os.Readlink(filepath.Join(binDir, "spine")); err != nil || got != spine1 {
		t.Fatalf("spine symlink = %q err=%v, want %s", got, err, spine1)
	}
	if got, err := os.Readlink(filepath.Join(binDir, "h8s")); err != nil || got != h8s1 {
		t.Fatalf("h8s symlink = %q err=%v, want %s", got, err, h8s1)
	}
	if _, err := os.Lstat(filepath.Join(binDir, "swc")); !os.IsNotExist(err) {
		t.Fatalf("must never create swc symlink, lstat err=%v", err)
	}

	// 2. Updates managed symlinks when Spine.app relocates.
	exe2, spine2, h8s2 := makeBundle("v2", true)
	if err := EnsureCLISymlink(exe2, binDir); err != nil {
		t.Fatalf("update symlink: %v", err)
	}
	if got, err := os.Readlink(filepath.Join(binDir, "spine")); err != nil || got != spine2 {
		t.Fatalf("relocated spine symlink = %q err=%v, want %s", got, err, spine2)
	}
	if got, err := os.Readlink(filepath.Join(binDir, "h8s")); err != nil || got != h8s2 {
		t.Fatalf("relocated h8s symlink = %q err=%v, want %s", got, err, h8s2)
	}

	// 3. Never overwrites a standalone h8s binary or unrelated symlinks.
	h8sDst := filepath.Join(binDir, "h8s")
	_ = os.Remove(h8sDst)
	_ = os.WriteFile(h8sDst, []byte("standalone-h8s"), 0o755)
	if err := EnsureCLISymlink(exe2, binDir); err != nil {
		t.Fatalf("preserve standalone h8s: %v", err)
	}
	if data, err := os.ReadFile(h8sDst); err != nil || string(data) != "standalone-h8s" {
		t.Fatalf("standalone h8s overwritten: %q err=%v", data, err)
	}

	lookalike := filepath.Join(root, "OtherSpine.app", "Contents", "Resources", "bin", "spine")
	_ = os.MkdirAll(filepath.Dir(lookalike), 0o755)
	_ = os.WriteFile(lookalike, []byte("other"), 0o755)
	spineDst := filepath.Join(binDir, "spine")
	_ = os.Remove(spineDst)
	_ = os.Symlink(lookalike, spineDst)
	if err := EnsureCLISymlink(exe2, binDir); err != nil {
		t.Fatalf("preserve lookalike symlink: %v", err)
	}
	if got, _ := os.Readlink(spineDst); got != lookalike {
		t.Fatalf("lookalike symlink overwritten: got %q want %q", got, lookalike)
	}

	// 4. Heals symlinks left pointing into .Spine.app.old.* or retired-apps/Spine.app.old.*,
	// while ignoring unrelated paths that happen to end with Spine.app.old.*.
	for _, oldTarget := range []string{
		filepath.Join(root, ".Spine.app.old.abc123", "Contents", "Resources", "bin", "spine"),
		filepath.Join(root, "retired-apps", "Spine.app.old.1798000000.beef", "Contents", "Resources", "bin", "spine"),
	} {
		_ = os.Remove(spineDst)
		if err := os.Symlink(oldTarget, spineDst); err != nil {
			t.Fatalf("seed old symlink %q: %v", oldTarget, err)
		}
		if err := EnsureCLISymlink(exe2, binDir); err != nil {
			t.Fatalf("heal old symlink %q: %v", oldTarget, err)
		}
		if got, err := os.Readlink(spineDst); err != nil || got != spine2 {
			t.Fatalf("old target %q was not healed: got %q err=%v want %q", oldTarget, got, err, spine2)
		}
	}

	unrelatedOld := filepath.Join(root, "other-dir", "Spine.app.old.123", "Contents", "Resources", "bin", "spine")
	_ = os.Remove(spineDst)
	_ = os.Symlink(unrelatedOld, spineDst)
	if err := EnsureCLISymlink(exe2, binDir); err != nil {
		t.Fatalf("preserve unrelated old symlink: %v", err)
	}
	if got, _ := os.Readlink(spineDst); got != unrelatedOld {
		t.Fatalf("unrelated old symlink overwritten: got %q want %q", got, unrelatedOld)
	}

	// 5. Ephemeral DMG (/Volumes/...) and Gatekeeper AppTranslocation paths must never mutate symlinks.
	for _, tc := range []struct {
		path string
		want bool
	}{
		{"/Volumes/Spine/Spine.app/Contents/MacOS/Spine", true},
		{"/private/var/folders/aa/bb/T/AppTranslocation/1234/d/Spine.app/Contents/MacOS/Spine", true},
		{"/Applications/Spine.app/Contents/MacOS/Spine", false},
		{"", false},
	} {
		if got := IsEphemeralAppLocation(tc.path); got != tc.want {
			t.Fatalf("IsEphemeralAppLocation(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}

	ephemeralBinDir := filepath.Join(root, "ephemeral-bin")
	if err := EnsureCLISymlink("/Volumes/Spine/Spine.app/Contents/MacOS/Spine", ephemeralBinDir); err != nil {
		t.Fatalf("ephemeral symlink guard: %v", err)
	}
	if _, err := os.Stat(ephemeralBinDir); !os.IsNotExist(err) {
		t.Fatalf("ephemeral DMG launch must not create %s", ephemeralBinDir)
	}
}
