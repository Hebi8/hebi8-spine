package stack

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	lsregisterPath           = "/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister"
	retiredBundleFallbackAge = 10 * time.Minute
	postExitRelaunchScript   = `pid="$1"; app="$2"; i=0; while [ "$i" -lt 100 ] && kill -0 "$pid" 2>/dev/null; do sleep 0.05; i=$((i+1)); done; exec open "$app"`
)

var retiredBundleLSOFProcesses = []string{"Safari", "Spine", "H8CWebChat", "SpineWebChatExtension"}

// IsEphemeralAppPath reports whether p points inside a mounted macOS volume
// (/Volumes/...) or Gatekeeper AppTranslocation directory.
func IsEphemeralAppPath(p string) bool {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return false
	}
	slash := filepath.ToSlash(filepath.Clean(trimmed))
	return strings.HasPrefix(slash, "/Volumes/") || strings.Contains(slash, "/AppTranslocation/")
}

// IsManagedSpineAppBinTarget reports whether target refers to a bundled CLI binary
// inside Spine.app, a staged .Spine.app.old.* backup, or a retired-apps/Spine.app.old.* bundle.
func IsManagedSpineAppBinTarget(target, binName string) bool {
	trimmed := strings.TrimSpace(target)
	if trimmed == "" || strings.TrimSpace(binName) == "" {
		return false
	}
	slash := filepath.ToSlash(filepath.Clean(trimmed))
	prefix, ok := strings.CutSuffix(slash, "/Contents/Resources/bin/"+binName)
	if !ok {
		return false
	}
	base := path.Base(prefix)
	if base == "Spine.app" || strings.HasPrefix(base, ".Spine.app.old.") {
		return true
	}
	return strings.HasPrefix(base, "Spine.app.old.") && path.Base(path.Dir(prefix)) == "retired-apps"
}

// SpawnPostExitRelaunch launches a detached shell helper that waits briefly for
// oldPID to exit before running `open <appPath>`, avoiding duplicate instances and port races.
func SpawnPostExitRelaunch(oldPID int, appPath string) error {
	appPath = strings.TrimSpace(appPath)
	if appPath == "" {
		return nil
	}
	var cmd *exec.Cmd
	if oldPID > 0 {
		cmd = exec.Command("/bin/sh", "-c", postExitRelaunchScript, "_", strconv.Itoa(oldPID), appPath)
	} else {
		cmd = exec.Command("/bin/sh", "-c", `exec open "$1"`, "_", appPath)
	}
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd.Start()
}

func findAppExtensions(bundlePath string) []string {
	if strings.TrimSpace(bundlePath) == "" {
		return nil
	}
	matches, err := filepath.Glob(filepath.Join(bundlePath, "Contents", "PlugIns", "*.appex"))
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		if dirExists(m) {
			out = append(out, filepath.Clean(m))
		}
	}
	return out
}

func (m *Manager) webchatAppBundlePath() string {
	if strings.TrimSpace(m.homeDir) == "" {
		return ""
	}
	return filepath.Join(m.homeDir, "Applications", "H8CWebChat.app")
}

func (m *Manager) retiredAppsDir() string {
	base := strings.TrimSpace(m.getPaths().H8SCacheDir)
	if base == "" {
		base = filepath.Join(m.homeDir, ".cache", "hebi8-spine")
	}
	return filepath.Join(base, "retired-apps")
}

func parseLSOFProcessPaths(output string) (allPaths []string, safariPaths []string, sawRecord bool) {
	var curCmd string
	for line := range strings.SplitSeq(output, "\n") {
		line = strings.TrimRight(line, "\r")
		if len(line) < 2 {
			continue
		}
		switch line[0] {
		case 'p':
			curCmd = ""
			sawRecord = true
		case 'c':
			curCmd = line[1:]
		case 'n':
			p := line[1:]
			if !strings.HasPrefix(p, "/") {
				continue
			}
			sawRecord = true
			allPaths = append(allPaths, p)
			if strings.HasPrefix(curCmd, "Safari") ||
				strings.HasPrefix(curCmd, "H8CWebChatExt") ||
				strings.HasPrefix(curCmd, "SpineWebChatExt") {
				safariPaths = append(safariPaths, p)
			}
		}
	}
	return allPaths, safariPaths, sawRecord
}

func (m *Manager) inspectOpenProcessPaths(ctx context.Context, cmds ...string) (allPaths []string, safariPaths []string, ok bool) {
	if m.goos != "darwin" {
		return nil, nil, true
	}
	args := make([]string, 0, 2+2*len(cmds))
	args = append(args, "-F", "pcn")
	for _, c := range cmds {
		if trimmed := strings.TrimSpace(c); trimmed != "" {
			args = append(args, "-c", trimmed)
		}
	}
	out, err := m.runCmd(ctx, nil, "lsof", args...)
	all, safari, _ := parseLSOFProcessPaths(string(out))
	if err == nil {
		return all, safari, true
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return all, safari, true
	}
	return nil, nil, false
}

func bundlePrefixes(bundlePath string) []string {
	clean := filepath.ToSlash(filepath.Clean(strings.TrimSpace(bundlePath)))
	if clean == "" || clean == "." {
		return nil
	}
	seen := map[string]struct{}{}
	add := func(p string) {
		p = filepath.ToSlash(filepath.Clean(p))
		if p == "" || p == "." {
			return
		}
		seen[p] = struct{}{}
		if strings.HasPrefix(p, "/var/") || strings.HasPrefix(p, "/tmp/") {
			seen["/private"+p] = struct{}{}
		} else if strings.HasPrefix(p, "/private/var/") || strings.HasPrefix(p, "/private/tmp/") {
			seen[strings.TrimPrefix(p, "/private")] = struct{}{}
		}
	}
	add(clean)
	if resolved, err := filepath.EvalSymlinks(bundlePath); err == nil && resolved != "" {
		add(resolved)
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	return out
}

func pathListMatchesBundle(openPaths []string, bundlePath string) bool {
	prefixes := bundlePrefixes(bundlePath)
	if len(prefixes) == 0 || len(openPaths) == 0 {
		return false
	}
	for _, raw := range openPaths {
		p := filepath.ToSlash(filepath.Clean(raw))
		for _, pref := range prefixes {
			if p == pref || strings.HasPrefix(p, pref+"/") {
				return true
			}
		}
	}
	return false
}

func sameCleanPath(a, b string) bool {
	ca := filepath.ToSlash(filepath.Clean(strings.TrimSpace(a)))
	cb := filepath.ToSlash(filepath.Clean(strings.TrimSpace(b)))
	if ca == "" || cb == "" {
		return false
	}
	if ca == cb {
		return true
	}
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	return errA == nil && errB == nil && filepath.ToSlash(filepath.Clean(ra)) == filepath.ToSlash(filepath.Clean(rb))
}

func retiredBundleTimestamp(candPath string, modTime time.Time) time.Time {
	retiredAt := modTime
	base := filepath.Base(candPath)
	for _, prefix := range []string{"Spine.app.old.", "H8CWebChat.app.old."} {
		if rest, ok := strings.CutPrefix(base, prefix); ok {
			msStr, _, _ := strings.Cut(rest, ".")
			if ms, err := strconv.ParseInt(msStr, 10, 64); err == nil && ms > 0 {
				if ts := time.UnixMilli(ms); ts.After(retiredAt) {
					retiredAt = ts
				}
			}
			break
		}
	}
	return retiredAt
}

// swapAndRetireAppBundle atomically replaces targetApp with stagedApp, refreshes
// PlugInKit/LaunchServices registration for any embedded Safari .appex bundles,
// relocates the replaced bundle into retired-apps/, and sweeps retired bundles
// that have no open Safari/Spine/extension handles.
func (m *Manager) swapAndRetireAppBundle(ctx context.Context, stagedApp, targetApp string, protectSelf bool) (bool, error) {
	bundleName := filepath.Base(targetApp)
	parentDir := filepath.Dir(targetApp)
	backupPath := filepath.Join(parentDir, fmt.Sprintf(".%s.old.%s", bundleName, randHex(6)))
	hadExisting := dirExists(targetApp)
	if hadExisting {
		if err := os.Rename(targetApp, backupPath); err != nil {
			return false, fmt.Errorf("move existing %s aside: %w", bundleName, err)
		}
	}
	if err := os.Rename(stagedApp, targetApp); err != nil {
		if hadExisting {
			_ = os.Rename(backupPath, targetApp)
		}
		return false, fmt.Errorf("swap staged %s into place: %w", bundleName, err)
	}

	retiredPath := backupPath
	if hadExisting {
		for _, oldAppex := range findAppExtensions(backupPath) {
			_, _ = m.runCmd(ctx, nil, "pluginkit", "-r", oldAppex)
		}
		retiredNow := m.now()
		retiredDir := m.retiredAppsDir()
		dest := filepath.Join(retiredDir, fmt.Sprintf("%s.old.%d.%s", bundleName, retiredNow.UnixMilli(), randHex(4)))
		if err := os.MkdirAll(retiredDir, 0o700); err == nil {
			if err := os.Rename(backupPath, dest); err == nil {
				retiredPath = dest
			}
		}
		// Stamp actual retirement time on disk so fallback age protection does not use the old bundle's original ModTime.
		_ = os.Chtimes(retiredPath, retiredNow, retiredNow)
	}

	if newAppexes := findAppExtensions(targetApp); len(newAppexes) > 0 {
		_, _ = m.runCmd(ctx, nil, lsregisterPath, "-f", targetApp)
		for _, newAppex := range newAppexes {
			_, _ = m.runCmd(ctx, nil, "pluginkit", "-a", newAppex)
		}
	}

	allOpen, safariOpen, lsofOK := m.inspectOpenProcessPaths(ctx, retiredBundleLSOFProcesses...)
	safariMappedRetired := hadExisting && lsofOK && (pathListMatchesBundle(safariOpen, retiredPath) || pathListMatchesBundle(safariOpen, backupPath))
	var keepPaths []string
	if hadExisting && (protectSelf || !lsofOK) {
		keepPaths = append(keepPaths, retiredPath)
		if backupPath != retiredPath {
			keepPaths = append(keepPaths, backupPath)
		}
	}
	m.sweepRetiredAppBundlesWithOpenPaths(allOpen, lsofOK, keepPaths...)
	return safariMappedRetired, nil
}

// SweepRetiredAppBundles removes previously retired Spine.app and H8CWebChat.app bundles
// once no active Safari, Spine, or extension process maps files inside them.
func (m *Manager) SweepRetiredAppBundles(ctx context.Context) {
	if m.goos != "darwin" {
		return
	}
	m.mutMu.Lock()
	defer m.mutMu.Unlock()
	allOpen, _, lsofOK := m.inspectOpenProcessPaths(ctx, retiredBundleLSOFProcesses...)
	m.sweepRetiredAppBundlesWithOpenPaths(allOpen, lsofOK)
}

func (m *Manager) sweepRetiredAppBundlesWithOpenPaths(allOpen []string, lsofOK bool, keepPaths ...string) {
	if m.goos != "darwin" {
		return
	}
	var candidates []string
	collect := func(dir, prefix string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, entry := range entries {
			if entry.IsDir() && strings.HasPrefix(entry.Name(), prefix) {
				candidates = append(candidates, filepath.Join(dir, entry.Name()))
			}
		}
	}

	retiredDir := m.retiredAppsDir()
	collect(retiredDir, "Spine.app.old.")
	collect(retiredDir, "H8CWebChat.app.old.")
	targetApp, _ := m.TargetAppBundle()
	if parent := filepath.Dir(targetApp); parent != "" && parent != "." {
		collect(parent, ".Spine.app.old.")
	}
	if wcApp := m.webchatAppBundlePath(); wcApp != "" {
		if parent := filepath.Dir(wcApp); parent != "" && parent != "." {
			collect(parent, ".H8CWebChat.app.old.")
		}
	}

	now := m.now()
	for _, cand := range candidates {
		protected := false
		for _, kp := range keepPaths {
			if sameCleanPath(cand, kp) {
				protected = true
				break
			}
		}
		if protected {
			continue
		}
		if m.executablePath != "" && pathListMatchesBundle([]string{m.executablePath}, cand) {
			continue
		}
		if lsofOK {
			if pathListMatchesBundle(allOpen, cand) {
				continue
			}
			_ = os.RemoveAll(cand)
			continue
		}
		if st, err := os.Stat(cand); err == nil {
			retiredAt := retiredBundleTimestamp(cand, st.ModTime())
			if now.Sub(retiredAt) > retiredBundleFallbackAge {
				_ = os.RemoveAll(cand)
			}
		}
	}
}
