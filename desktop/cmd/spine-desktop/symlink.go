package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/Hebi8/hebi8-spine/desktop/internal/stack"
)

// IsEphemeralAppLocation reports whether exePath is inside a mounted DMG volume
// (/Volumes/...) or Gatekeeper AppTranslocation directory.
func IsEphemeralAppLocation(exePath string) bool {
	return stack.IsEphemeralAppPath(exePath)
}

// EnsureCLISymlink links targetBinDir/spine -> <Spine.app>/Contents/Resources/bin/spine
// and, if targetBinDir/h8s does not exist yet (or is already a managed Spine.app symlink),
// links targetBinDir/h8s -> <Spine.app>/Contents/Resources/bin/h8s.
// It skips ephemeral DMG/AppTranslocation paths and never overwrites standalone binaries,
// unrelated symlinks, or creates legacy swc symlinks.
func EnsureCLISymlink(exePath, targetBinDir string) error {
	if strings.TrimSpace(exePath) == "" || strings.TrimSpace(targetBinDir) == "" || IsEphemeralAppLocation(exePath) {
		return nil
	}
	resBinDir := filepath.Clean(filepath.Join(filepath.Dir(exePath), "..", "Resources", "bin"))
	bundledSpine := filepath.Join(resBinDir, "spine")
	if info, err := os.Stat(bundledSpine); err != nil || info.IsDir() {
		return nil
	}
	if err := os.MkdirAll(targetBinDir, 0o755); err != nil {
		return err
	}
	if err := linkBundleBinary(filepath.Join(targetBinDir, "spine"), bundledSpine, "spine"); err != nil {
		return err
	}
	bundledH8S := filepath.Join(resBinDir, "h8s")
	if info, err := os.Stat(bundledH8S); err == nil && !info.IsDir() {
		if err := linkBundleBinary(filepath.Join(targetBinDir, "h8s"), bundledH8S, "h8s"); err != nil {
			return err
		}
	}
	return nil
}

func linkBundleBinary(dst, bundled, binName string) error {
	existing, err := os.Lstat(dst)
	if errors.Is(err, os.ErrNotExist) {
		return os.Symlink(bundled, dst)
	}
	if err != nil || existing.Mode()&os.ModeSymlink == 0 {
		return err
	}
	target, err := os.Readlink(dst)
	if err != nil || target == bundled {
		return err
	}
	if !stack.IsManagedSpineAppBinTarget(target, binName) {
		return nil
	}
	if err := os.Remove(dst); err != nil {
		return err
	}
	return os.Symlink(bundled, dst)
}
