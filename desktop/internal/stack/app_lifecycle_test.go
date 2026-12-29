package stack

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/desktop/internal/buildinfo"
)

func TestRetireLegacyH8SWebLaunchAgent(t *testing.T) {
	t.Parallel()

	t.Run("noop_when_absent_and_unloaded", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		var cmds []string
		retired, err := RetireLegacyH8SWebLaunchAgent(
			t.Context(),
			filepath.Join(root, "LaunchAgents"),
			filepath.Join(root, "retired"),
			501,
			func(_ context.Context, args ...string) ([]byte, error) {
				cmds = append(cmds, strings.Join(args, " "))
				return []byte("not found"), errors.New("exit 113")
			},
		)
		if err != nil || retired {
			t.Fatalf("retired=%v err=%v, want false nil", retired, err)
		}
		if len(cmds) != 1 || cmds[0] != "print gui/501/io.github.hebi8.h8s-web" {
			t.Fatalf("unexpected launchctl calls: %v", cmds)
		}
	})

	t.Run("bootouts_with_plist_fallback_and_archives", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		laDir := filepath.Join(root, "LaunchAgents")
		archDir := filepath.Join(root, "retired")
		_ = os.MkdirAll(laDir, 0o700)
		plistPath := filepath.Join(laDir, LegacyH8SWebLaunchAgentLabel+".plist")
		_ = os.WriteFile(plistPath, []byte("<plist>old-h8s-web</plist>"), 0o600)

		loaded := true
		var cmds []string
		retired, err := RetireLegacyH8SWebLaunchAgent(t.Context(), laDir, archDir, 501, func(_ context.Context, args ...string) ([]byte, error) {
			cmds = append(cmds, strings.Join(args, " "))
			switch {
			case args[0] == "print":
				if loaded {
					return []byte("state = running"), nil
				}
				return []byte("not found"), errors.New("not loaded")
			case args[0] == "bootout" && len(args) == 2:
				// Simulate first bootout leaving service loaded so plist fallback runs.
				return []byte("ignored"), errors.New("exit 3")
			case args[0] == "bootout" && len(args) == 3 && args[2] == plistPath:
				loaded = false
				return []byte("ok"), nil
			default:
				return nil, nil
			}
		})
		if err != nil || !retired {
			t.Fatalf("retired=%v err=%v, want true nil", retired, err)
		}
		if loaded {
			t.Fatalf("expected fallback bootout with plist path to unload service, cmds=%v", cmds)
		}
		if _, err := os.Stat(plistPath); !os.IsNotExist(err) {
			t.Fatalf("legacy plist should be removed, err=%v", err)
		}
		archived := filepath.Join(archDir, LegacyH8SWebLaunchAgentLabel+".plist")
		if raw, err := os.ReadFile(archived); err != nil || string(raw) != "<plist>old-h8s-web</plist>" {
			t.Fatalf("archived plist = %q err=%v", raw, err)
		}
	})

	t.Run("preserves_plist_when_read_or_archive_fails", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		laDir := filepath.Join(root, "LaunchAgents")
		_ = os.MkdirAll(laDir, 0o700)
		plistPath := filepath.Join(laDir, LegacyH8SWebLaunchAgentLabel+".plist")
		_ = os.WriteFile(plistPath, []byte("<plist>keep-me</plist>"), 0o600)

		// Block archiveDir creation with a regular file so archival fails before removal.
		badArchiveDir := filepath.Join(root, "not-a-dir")
		_ = os.WriteFile(badArchiveDir, []byte("file"), 0o600)
		if retired, err := RetireLegacyH8SWebLaunchAgent(t.Context(), laDir, badArchiveDir, 501, func(_ context.Context, _ ...string) ([]byte, error) {
			return []byte("not found"), errors.New("not loaded")
		}); err == nil || retired {
			t.Fatalf("expected archival failure, got retired=%v err=%v", retired, err)
		}
		if raw, err := os.ReadFile(plistPath); err != nil || string(raw) != "<plist>keep-me</plist>" {
			t.Fatalf("plist must be preserved when archival fails: %q err=%v", raw, err)
		}

		// A directory at plistPath forces os.ReadFile to fail with EISDIR; original entry must not be removed.
		dirLA := filepath.Join(root, "BadLA")
		badPlist := filepath.Join(dirLA, LegacyH8SWebLaunchAgentLabel+".plist")
		_ = os.MkdirAll(badPlist, 0o700)
		if retired, err := RetireLegacyH8SWebLaunchAgent(t.Context(), dirLA, filepath.Join(root, "ok-archive"), 501, func(_ context.Context, _ ...string) ([]byte, error) {
			return []byte("not found"), errors.New("not loaded")
		}); err == nil || retired {
			t.Fatalf("expected read failure, got retired=%v err=%v", retired, err)
		}
		if !dirExists(badPlist) {
			t.Fatal("original plist entry must be preserved when os.ReadFile fails")
		}
	})
}

func TestAppSelfUpdateQuarantineFreeDeferredCleanupAndPlugInKit(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	cacheDir := filepath.Join(root, "h8s-cache")
	targetApp := filepath.Join(root, "Applications", "Spine.app")
	oldExe := filepath.Join(targetApp, "Contents", "MacOS", "Spine")
	oldAppex := filepath.Join(targetApp, "Contents", "PlugIns", "SpineWebChatExtension.appex")
	_ = os.MkdirAll(filepath.Dir(oldExe), 0o755)
	_ = os.MkdirAll(filepath.Join(oldAppex, "Contents"), 0o755)
	_ = os.WriteFile(oldExe, []byte("old-spine"), 0o755)
	_ = os.WriteFile(filepath.Join(oldAppex, "Contents", "Info.plist"), []byte(`<plist><dict><key>CFBundleIdentifier</key><string>com.hebi8.spine-client.Extension</string></dict></plist>`), 0o644)

	rs := newMockReleaseServer(t, nil)
	rs.setRelease(RepoApp, mockReleaseEntry{
		tag: "v0.3.2", assetName: "Spine-v0.3.2-darwin-arm64.zip", payload: []byte("fake-zip-v0.3.2"),
	})

	var (
		mu              sync.Mutex
		calls           []string
		safariMapsOld   = true
		lsofExecFailure bool
		now             = time.Unix(1_798_200_000, 0)
	)
	retiredDir := filepath.Join(cacheDir, "retired-apps")

	runner := func(_ context.Context, _ []string, name string, args ...string) ([]byte, error) {
		mu.Lock()
		calls = append(calls, name+" "+strings.Join(args, " "))
		mapOld := safariMapsOld
		failLSOF := lsofExecFailure
		mu.Unlock()

		switch name {
		case "ditto":
			if len(args) != 5 || args[0] != "-x" || args[1] != "-k" || args[2] != "--noqtn" {
				return nil, fmt.Errorf("expected ditto -x -k --noqtn, got %v", args)
			}
			stageRoot := filepath.Join(args[4], "Spine.app")
			newExe := filepath.Join(stageRoot, "Contents", "MacOS", "Spine")
			newAppex := filepath.Join(stageRoot, "Contents", "PlugIns", "SpineWebChatExtension.appex")
			_ = os.MkdirAll(filepath.Dir(newExe), 0o755)
			_ = os.MkdirAll(filepath.Join(newAppex, "Contents"), 0o755)
			_ = os.WriteFile(newExe, []byte("new-spine-v0.3.2"), 0o755)
			_ = os.WriteFile(filepath.Join(newAppex, "Contents", "Info.plist"), []byte(`<plist><dict><key>CFBundleIdentifier</key><string>com.hebi8.spine-client.Extension</string></dict></plist>`), 0o644)
			return nil, nil
		case "codesign":
			if args[0] == "-dvvv" {
				return []byte("Identifier=com.hebi8.spine-client\nAuthority=Developer ID Application: Example Corp (TEAM123456)\nTeamIdentifier=TEAM123456\n"), nil
			}
			return []byte("valid on disk"), nil
		case "xattr", "pluginkit", lsregisterPath:
			return nil, nil
		case "lsof":
			if failLSOF {
				return nil, exec.ErrNotFound
			}
			if !mapOld {
				return nil, nil
			}
			entries, _ := os.ReadDir(retiredDir)
			var sb strings.Builder
			sb.WriteString("p4242\ncSafari\n")
			for _, e := range entries {
				sb.WriteString("n" + filepath.Join(retiredDir, e.Name(), "Contents", "PlugIns", "SpineWebChatExtension.appex", "Contents", "MacOS", "Ext") + "\n")
			}
			return []byte(sb.String()), nil
		default:
			return nil, fmt.Errorf("unexpected cmd: %s %v", name, args)
		}
	}

	mgr := NewManager(Options{
		Paths:          testResolvePaths(root, map[string]string{"H8S_CACHE_DIR": cacheDir}),
		HomeDir:        root,
		AppBundlePath:  targetApp,
		ExecutablePath: oldExe,
		GOOS:           "darwin",
		GOARCH:         "arm64",
		APIBaseURL:     rs.srv.URL,
		HTTPClient:     rs.srv.Client(),
		Runner:         runner,
		Now:            func() time.Time { return now },
		BuildInfo:      func() buildinfo.Info { return buildinfo.Info{Version: "v0.3.1", Commit: "aaa"} },
		Getenv:         func(string) string { return "" },
	})

	res, err := mgr.Install(t.Context(), InstallRequest{Target: "app"})
	if err != nil {
		t.Fatalf("Install app: %v", err)
	}
	if !res.SafariRestartNeeded || len(res.Results) != 1 || !res.Results[0].SafariRestartNeeded {
		t.Fatalf("expected SafariRestartNeeded=true when Safari maps retired bundle, got %+v", res)
	}
	if !strings.Contains(res.Results[0].Message, "Safari") {
		t.Fatalf("expected Safari restart note in message, got %q", res.Results[0].Message)
	}

	// Retired bundle must be relocated under retired-apps and NOT deleted while Safari maps it.
	entries, err := os.ReadDir(retiredDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 preserved retired bundle in %s, got %d err=%v", retiredDir, len(entries), err)
	}

	// Verify command ordering: xattr ran after codesign --verify, and pluginkit -r / lsregister / pluginkit -a ran.
	mu.Lock()
	joined := strings.Join(calls, "\n")
	verifyIdx := strings.Index(joined, "codesign --verify")
	xattrIdx := strings.Index(joined, "xattr -dr com.apple.quarantine")
	mu.Unlock()
	if verifyIdx < 0 || xattrIdx < 0 || xattrIdx < verifyIdx {
		t.Fatalf("xattr must run strictly after codesign --verify:\n%s", joined)
	}
	for _, want := range []string{"pluginkit -r ", lsregisterPath + " -f " + targetApp, "pluginkit -a " + filepath.Join(targetApp, "Contents", "PlugIns", "SpineWebChatExtension.appex")} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing expected command %q in:\n%s", want, joined)
		}
	}

	// Once Safari releases the handle, SweepRetiredAppBundles deletes the retired bundle.
	mu.Lock()
	safariMapsOld = false
	mu.Unlock()
	mgr.SweepRetiredAppBundles(t.Context())
	if entries, _ := os.ReadDir(retiredDir); len(entries) != 0 {
		t.Fatalf("expected retired bundle swept after Safari released handle, remaining=%d", len(entries))
	}

	// When lsof cannot execute, keep recent retired bundles (<10m) and self-executing bundles,
	// while sweeping stale (>10m) unmapped bundles.
	freshRetired := filepath.Join(retiredDir, "Spine.app.old.fresh")
	staleRetired := filepath.Join(retiredDir, "Spine.app.old.stale")
	selfRetired := filepath.Join(retiredDir, "Spine.app.old.self")
	for _, dir := range []string{freshRetired, staleRetired, selfRetired} {
		_ = os.MkdirAll(filepath.Join(dir, "Contents", "MacOS"), 0o755)
	}
	_ = os.Chtimes(freshRetired, now.Add(-2*time.Minute), now.Add(-2*time.Minute))
	_ = os.Chtimes(staleRetired, now.Add(-20*time.Minute), now.Add(-20*time.Minute))
	_ = os.Chtimes(selfRetired, now.Add(-20*time.Minute), now.Add(-20*time.Minute))
	mgr.executablePath = filepath.Join(selfRetired, "Contents", "MacOS", "Spine")
	mu.Lock()
	lsofExecFailure = true
	mu.Unlock()

	mgr.SweepRetiredAppBundles(t.Context())
	if !dirExists(freshRetired) {
		t.Fatal("fresh retired bundle must be kept when lsof fails")
	}
	if dirExists(staleRetired) {
		t.Fatal("stale (>10m) retired bundle should be swept when lsof fails")
	}
	if !dirExists(selfRetired) {
		t.Fatal("retired bundle containing current executablePath must never be swept")
	}

	// Partial lsof stdout on non-exit-1 error (e.g. DeadlineExceeded) must be treated as failure (lsofOK=false),
	// and a freshly retired old-ModTime bundle must NEVER be unlinked during installApp even if lsof fails.
	oldModRoot := t.TempDir()
	oldModCache := filepath.Join(oldModRoot, "h8s-cache")
	oldModApp := filepath.Join(oldModRoot, "Applications", "Spine.app")
	oldModExe := filepath.Join(oldModApp, "Contents", "MacOS", "Spine")
	_ = os.MkdirAll(filepath.Dir(oldModExe), 0o755)
	_ = os.WriteFile(oldModExe, []byte("ancient-spine"), 0o755)
	ancient := now.Add(-48 * time.Hour)
	_ = os.Chtimes(oldModApp, ancient, ancient)

	partialLSOFMgr := NewManager(Options{
		Paths:          testResolvePaths(oldModRoot, map[string]string{"H8S_CACHE_DIR": oldModCache}),
		HomeDir:        oldModRoot,
		AppBundlePath:  oldModApp,
		ExecutablePath: oldModExe,
		GOOS:           "darwin",
		GOARCH:         "arm64",
		APIBaseURL:     rs.srv.URL,
		HTTPClient:     rs.srv.Client(),
		Now:            func() time.Time { return now },
		BuildInfo:      func() buildinfo.Info { return buildinfo.Info{Version: "v0.3.1", Commit: "aaa"} },
		Getenv:         func(string) string { return "" },
		Runner: func(_ context.Context, _ []string, name string, args ...string) ([]byte, error) {
			switch name {
			case "ditto":
				newExe := filepath.Join(args[len(args)-1], "Spine.app", "Contents", "MacOS", "Spine")
				_ = os.MkdirAll(filepath.Dir(newExe), 0o755)
				return nil, os.WriteFile(newExe, []byte("new-spine"), 0o755)
			case "codesign":
				if args[0] == "-dvvv" {
					return []byte("Identifier=com.hebi8.spine-client\nSignature=adhoc\n"), nil
				}
				return []byte("valid"), nil
			case "xattr":
				return nil, nil
			case "lsof":
				return []byte("p1\ncOther\nn/tmp/partial\n"), context.DeadlineExceeded
			default:
				return nil, fmt.Errorf("unexpected cmd: %s %v", name, args)
			}
		},
	})
	if _, _, ok := partialLSOFMgr.inspectOpenProcessPaths(t.Context(), "Safari"); ok {
		t.Fatal("partial lsof output on DeadlineExceeded must not be treated as complete (ok=true)")
	}
	if _, err := partialLSOFMgr.Install(t.Context(), InstallRequest{Target: "app"}); err != nil {
		t.Fatalf("Install app with 48h-old bundle and failing lsof: %v", err)
	}
	oldModRetiredDir := filepath.Join(oldModCache, "retired-apps")
	if entries, err := os.ReadDir(oldModRetiredDir); err != nil || len(entries) != 1 {
		t.Fatalf("just-retired 48h-old bundle must be preserved when lsof fails, entries=%d err=%v", len(entries), err)
	}
}

func TestInstallAllPreservesManagedBundledH8SSymlink(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	binDir := filepath.Join(root, ".local", "bin")
	targetApp := filepath.Join(root, "Applications", "Spine.app")
	bundledH8S := filepath.Join(targetApp, "Contents", "Resources", "bin", "h8s")
	h8sLink := filepath.Join(binDir, "h8s")
	h8sCfgDir := filepath.Join(root, "h8s-cfg")

	_ = os.MkdirAll(filepath.Dir(bundledH8S), 0o755)
	_ = os.MkdirAll(binDir, 0o755)
	_ = os.MkdirAll(h8sCfgDir, 0o700)
	_ = os.WriteFile(bundledH8S, []byte("bundled-v0.3.1"), 0o755)
	_ = os.WriteFile(filepath.Join(h8sCfgDir, "config.json"), []byte(`{"profile":"companion"}`), 0o600)
	if err := os.Symlink(bundledH8S, h8sLink); err != nil {
		t.Fatalf("symlink h8s: %v", err)
	}

	rs := newMockReleaseServer(t, nil)
	rs.setRelease(RepoApp, mockReleaseEntry{
		tag: "v0.3.2", assetName: "Spine-v0.3.2-darwin-arm64.zip", payload: []byte("zip-v0.3.2"),
	})
	// Note: RepoApp == RepoH8S; explicit standalone h8s would look for h8s_v0.3.2_darwin_arm64.tar.gz and fail if attempted.

	var xattrCLICalled bool
	runner := func(_ context.Context, _ []string, name string, args ...string) ([]byte, error) {
		switch name {
		case "ditto":
			newBundled := filepath.Join(args[len(args)-1], "Spine.app", "Contents", "Resources", "bin", "h8s")
			_ = os.MkdirAll(filepath.Dir(newBundled), 0o755)
			return nil, os.WriteFile(newBundled, []byte("bundled-v0.3.2"), 0o755)
		case "codesign":
			if args[0] == "-dvvv" {
				return []byte("Identifier=com.hebi8.spine-client\nSignature=adhoc\n"), nil
			}
			return []byte("valid"), nil
		case "xattr":
			if len(args) >= 3 && args[0] == "-d" {
				xattrCLICalled = true
			}
			return nil, nil
		case "lsof":
			return nil, nil
		default:
			return nil, fmt.Errorf("unexpected cmd: %s %v", name, args)
		}
	}

	mgr := NewManager(Options{
		Paths: testResolvePaths(root, map[string]string{
			"H8S_CONFIG_DIR":  h8sCfgDir,
			"H8S_CACHE_DIR":   filepath.Join(root, "h8s-cache"),
			"H8S_BIN":         h8sLink,
			"H8C_BIN":         filepath.Join(binDir, "h8c"),
			"H8C_WEBCHAT_BIN": filepath.Join(binDir, "h8c-webchat"),
		}),
		HomeDir: root, BinDir: binDir, AppBundlePath: targetApp,
		ExecutablePath: filepath.Join(targetApp, "Contents", "MacOS", "Spine"),
		GOOS:           "darwin", GOARCH: "arm64", APIBaseURL: rs.srv.URL, HTTPClient: rs.srv.Client(),
		Runner:    runner,
		BuildInfo: func() buildinfo.Info { return buildinfo.Info{Version: "v0.3.1", Commit: "aaa"} },
		Getenv:    func(string) string { return "" },
	})

	res, err := mgr.Install(t.Context(), InstallRequest{Target: "all"})
	if err != nil {
		t.Fatalf("Install all with managed bundled h8s symlink: %v", err)
	}
	if len(res.Results) != 1 || res.Results[0].Target != "app" {
		t.Fatalf("expected only app target to run (preserving h8s symlink), got %+v", res.Results)
	}
	if st, err := os.Lstat(h8sLink); err != nil || st.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected %s to remain a symlink, stat=%v err=%v", h8sLink, st, err)
	}
	if raw, err := os.ReadFile(h8sLink); err != nil || string(raw) != "bundled-v0.3.2" {
		t.Fatalf("symlinked h8s should resolve to upgraded bundle binary, got %q err=%v", raw, err)
	}

	// Explicit target=h8s still installs standalone in binDir without mutating bundled binary,
	// and strips com.apple.quarantine after signature verification.
	rs.setRelease(RepoH8S, mockReleaseEntry{
		tag: "v0.3.3", assetName: "h8s_v0.3.3_darwin_arm64.tar.gz",
		payload: buildTarGz(t, "h8s", []byte("standalone-v0.3.3")),
	})
	mgr.runner = func(_ context.Context, _ []string, name string, args ...string) ([]byte, error) {
		switch {
		case name == "codesign" && args[0] == "-dvvv":
			return []byte("Identifier=io.github.hebi8.h8s\nSignature=adhoc\n"), nil
		case name == "codesign":
			return []byte("valid"), nil
		case name == "xattr" && len(args) >= 3 && args[0] == "-d" && args[1] == "com.apple.quarantine":
			xattrCLICalled = true
			return nil, nil
		case strings.HasSuffix(name, "/h8s"):
			return []byte(`{"version":"v0.3.2","commit":"bbb"}`), nil
		default:
			return nil, nil
		}
	}
	resH8S, err := mgr.Install(t.Context(), InstallRequest{Target: "h8s", Force: true})
	if err != nil || !resH8S.OK || !xattrCLICalled {
		t.Fatalf("explicit h8s install failed: res=%+v xattr=%v err=%v", resH8S, xattrCLICalled, err)
	}
	if rawBundled, _ := os.ReadFile(bundledH8S); string(rawBundled) != "bundled-v0.3.2" {
		t.Fatalf("bundled h8s inside Spine.app was modified: %q", rawBundled)
	}
	if rawStandalone, _ := os.ReadFile(h8sLink); string(rawStandalone) != "standalone-v0.3.3" {
		t.Fatalf("expected standalone h8s at %s, got %q", h8sLink, rawStandalone)
	}
}

func TestSafariExtensionInspectAndPrepare(t *testing.T) {
	t.Parallel()

	// Non-darwin reports unsupported.
	linuxMgr := NewManager(Options{HomeDir: t.TempDir(), GOOS: "linux", GOARCH: "amd64"})
	if st := linuxMgr.InspectSafariExtension(t.Context()); st.Supported {
		t.Fatalf("expected Supported=false on linux, got %+v", st)
	}

	// Darwin with XML Info.plist, stale PlugInKit registration, and stale Safari lsof handle.
	root := t.TempDir()
	appPath := filepath.Join(root, "Applications", "Spine.app")
	appexPath := filepath.Join(appPath, "Contents", "PlugIns", "SpineWebChatExtension.appex")
	_ = os.MkdirAll(filepath.Join(appexPath, "Contents"), 0o755)
	_ = os.WriteFile(filepath.Join(appexPath, "Contents", "Info.plist"), []byte(`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
  <key>NSExtension</key><dict><key>CFBundleIdentifier</key><string>nested.should.ignore</string></dict>
  <key>CFBundleIdentifier</key><string>com.hebi8.spine-client.Extension</string>
</dict></plist>`), 0o644)

	registeredPath := "/Volumes/Spine/Spine.app/Contents/PlugIns/SpineWebChatExtension.appex"
	var cmds []string
	var openedBundleID string
	mgr := NewManager(Options{
		HomeDir:       root,
		AppBundlePath: appPath,
		GOOS:          "darwin",
		GOARCH:        "arm64",
		OpenSafariPrefs: func(bundleID string) error {
			openedBundleID = bundleID
			return nil
		},
		Runner: func(_ context.Context, _ []string, name string, args ...string) ([]byte, error) {
			cmds = append(cmds, name+" "+strings.Join(args, " "))
			switch name {
			case "pluginkit":
				if len(args) >= 2 && args[0] == "-m" {
					return []byte("+    com.hebi8.spine-client.Extension(0.3.2)\tUUID-1\t2026-12-29\t" + registeredPath + "\n"), nil
				}
				if len(args) == 2 && args[0] == "-a" {
					registeredPath = args[1]
				}
				return nil, nil
			case lsregisterPath:
				return nil, nil
			case "lsof":
				return []byte("p900\ncSafari\nn/Applications/.Spine.app.old.abc123/Contents/PlugIns/SpineWebChatExtension.appex/Contents/MacOS/Ext\n"), nil
			default:
				return nil, fmt.Errorf("unexpected cmd: %s %v", name, args)
			}
		},
	})

	st := mgr.InspectSafariExtension(t.Context())
	if !st.Supported || !st.AppexInstalled || st.BundleID != "com.hebi8.spine-client.Extension" || st.PlugInKitRegistered || !st.StaleSafariHandle {
		t.Fatalf("unexpected initial SafariExtensionStatus: %+v", st)
	}

	st2, opened, err := mgr.PrepareSafariExtension(t.Context(), true)
	if err != nil || !opened || !st2.PlugInKitRegistered || openedBundleID != "com.hebi8.spine-client.Extension" {
		t.Fatalf("PrepareSafariExtension failed: st=%+v opened=%v openedID=%q err=%v", st2, opened, openedBundleID, err)
	}
	joined := strings.Join(cmds, "\n")
	for _, want := range []string{
		"pluginkit -r /Volumes/Spine/Spine.app/Contents/PlugIns/SpineWebChatExtension.appex",
		lsregisterPath + " -f " + appPath,
		"pluginkit -a " + appexPath,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected %q in commands:\n%s", want, joined)
		}
	}

	// Binary plist fallback uses plutil, and ephemeral /Volumes host skips registration & prefs.
	binRoot := t.TempDir()
	wcApp := filepath.Join(binRoot, "Applications", "H8CWebChat.app")
	wcAppex := filepath.Join(wcApp, "Contents", "PlugIns", "WebChat.appex")
	_ = os.MkdirAll(filepath.Join(wcAppex, "Contents"), 0o755)
	_ = os.WriteFile(filepath.Join(wcAppex, "Contents", "Info.plist"), []byte("bplist00binarydata"), 0o644)
	binMgr := NewManager(Options{
		HomeDir:       binRoot,
		AppBundlePath: filepath.Join(binRoot, "Missing", "Spine.app"),
		GOOS:          "darwin",
		GOARCH:        "arm64",
		Runner: func(_ context.Context, _ []string, name string, args ...string) ([]byte, error) {
			if name == "plutil" {
				return []byte(`<?xml version="1.0"?><plist><dict><key>CFBundleIdentifier</key><string>io.github.hebi8.h8c-webchat.Extension</string></dict></plist>`), nil
			}
			return nil, nil
		},
	})
	if bSt := binMgr.InspectSafariExtension(t.Context()); !bSt.AppexInstalled || bSt.BundleID != "io.github.hebi8.h8c-webchat.Extension" {
		t.Fatalf("expected plutil fallback on H8CWebChat.app, got %+v", bSt)
	}

	if !IsEphemeralAppPath("/Volumes/Spine/Spine.app") || IsEphemeralAppPath("/Applications/Spine.app") {
		t.Fatal("unexpected IsEphemeralAppPath result")
	}
}

func writeMockWebChatApp(t *testing.T, bundlePath, releaseVer, shortVer string) {
	t.Helper()
	appexDir := filepath.Join(bundlePath, "Contents", "PlugIns", "H8CWebChatExtension.appex", "Contents")
	if err := os.MkdirAll(appexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	infoPlist := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
  <key>CFBundleIdentifier</key><string>%s</string>
  <key>H8CReleaseVersion</key><string>%s</string>
  <key>CFBundleShortVersionString</key><string>%s</string>
</dict></plist>`, WebChatAppCodeSignIdentifier, releaseVer, shortVer)
	if err := os.WriteFile(filepath.Join(bundlePath, "Contents", "Info.plist"), []byte(infoPlist), 0o644); err != nil {
		t.Fatal(err)
	}
	extPlist := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>CFBundleIdentifier</key><string>io.github.hebi8.h8c-webchat.app.Extension</string></dict></plist>`
	if err := os.WriteFile(filepath.Join(appexDir, "Info.plist"), []byte(extPlist), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestInstallWebChatOptionASafariAppLifecycle(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	binDir := filepath.Join(root, ".local", "bin")
	cacheDir := filepath.Join(root, "h8s-cache")
	retiredDir := filepath.Join(cacheDir, "retired-apps")
	wcAppPath := filepath.Join(root, "Applications", "H8CWebChat.app")
	wcAppexPath := filepath.Join(wcAppPath, "Contents", "PlugIns", "H8CWebChatExtension.appex")

	// Seed a legacy Spine.app .appex to confirm H8CWebChat.app takes precedence once installed.
	legacyApp := filepath.Join(root, "Applications", "Spine.app")
	legacyAppex := filepath.Join(legacyApp, "Contents", "PlugIns", "SpineWebChatExtension.appex", "Contents")
	_ = os.MkdirAll(legacyAppex, 0o755)
	_ = os.WriteFile(filepath.Join(legacyAppex, "Info.plist"), []byte(`<plist><dict><key>CFBundleIdentifier</key><string>com.hebi8.spine-client.Extension</string></dict></plist>`), 0o644)

	rs := newMockReleaseServer(t, nil)
	rs.setRelease(RepoWebChat, mockReleaseEntry{
		tag: "v0.2.0", assetName: "h8c-webchat_v0.2.0_darwin_arm64.tar.gz",
		payload:     buildTarGz(t, "h8c-webchat", []byte("#!/bin/sh\n")),
		extraAssets: map[string][]byte{"H8CWebChat-v0.2.0-darwin-arm64.zip": []byte("zip-v0.2.0")},
	})

	var (
		mu            sync.Mutex
		calls         []string
		safariMapsOld bool
		cliVer        = "v0.2.0"
		zipReleaseVer = "v0.2.0"
		zipShortVer   = "0.2.0"
		now           = time.Unix(1_798_300_000, 0)
	)
	runner := func(_ context.Context, _ []string, name string, args ...string) ([]byte, error) {
		mu.Lock()
		calls = append(calls, name+" "+strings.Join(args, " "))
		mapOld, curCLIVer, relV, shortV := safariMapsOld, cliVer, zipReleaseVer, zipShortVer
		mu.Unlock()
		switch {
		case name == "ditto":
			writeMockWebChatApp(t, filepath.Join(args[len(args)-1], "H8CWebChat.app"), relV, shortV)
			return nil, nil
		case name == "codesign" && args[0] == "-dvvv":
			id := "io.github.hebi8.h8c-webchat"
			if strings.Contains(args[1], "H8CWebChat.app") {
				id = WebChatAppCodeSignIdentifier
			}
			return []byte(fmt.Sprintf("Identifier=%s\nAuthority=Developer ID Application: Example Corp (TEAM123456)\nTeamIdentifier=TEAM123456\n", id)), nil
		case name == "codesign":
			return []byte("valid on disk"), nil
		case name == "xattr" || name == "launchctl" || name == "pluginkit" || name == lsregisterPath:
			return nil, nil
		case name == "lsof":
			if !mapOld {
				return nil, nil
			}
			entries, _ := os.ReadDir(retiredDir)
			var sb strings.Builder
			sb.WriteString("p777\ncSafari\n")
			for _, e := range entries {
				sb.WriteString("n" + filepath.Join(retiredDir, e.Name(), "Contents", "PlugIns", "H8CWebChatExtension.appex", "Contents", "MacOS", "Ext") + "\n")
			}
			return []byte(sb.String()), nil
		case strings.HasSuffix(name, "/h8c-webchat"):
			return []byte(fmt.Sprintf(`{"version":%q,"commit":"abc123456789"}`, curCLIVer)), nil
		default:
			return nil, fmt.Errorf("unexpected cmd: %s %v", name, args)
		}
	}

	mgr := NewManager(Options{
		Paths: testResolvePaths(root, map[string]string{
			"H8S_CACHE_DIR":   cacheDir,
			"H8C_WEBCHAT_BIN": filepath.Join(binDir, "h8c-webchat"),
		}),
		HomeDir: root, BinDir: binDir, LaunchAgentDir: filepath.Join(root, "LaunchAgents"), LogsDir: filepath.Join(root, "Logs"),
		AppBundlePath: legacyApp, GOOS: "darwin", GOARCH: "arm64",
		APIBaseURL: rs.srv.URL, HTTPClient: rs.srv.Client(), Runner: runner,
		Now: func() time.Time { return now }, GetUID: func() int { return 501 }, Getenv: func(string) string { return "" },
	})

	// 1. Fresh install deploys CLI + ~/Applications/H8CWebChat.app and registers LaunchServices + PlugInKit.
	res, err := mgr.Install(t.Context(), InstallRequest{Target: "webchat"})
	if err != nil || !res.OK || !res.Results[0].Changed || res.SafariRestartNeeded || !dirExists(wcAppPath) {
		t.Fatalf("fresh Option A webchat install failed: res=%+v err=%v", res, err)
	}
	if st := mgr.InspectSafariExtension(t.Context()); !st.AppexInstalled || st.HostAppPath != wcAppPath || st.BundleID != "io.github.hebi8.h8c-webchat.app.Extension" {
		t.Fatalf("expected InspectSafariExtension to prefer H8CWebChat.app over legacy Spine.app, got %+v", st)
	}
	mu.Lock()
	joined := strings.Join(calls, "\n")
	calls = nil
	mu.Unlock()
	if !strings.Contains(joined, WebChatAppCodeSignIdentifier) || !strings.Contains(joined, lsregisterPath+" -f "+wcAppPath) || !strings.Contains(joined, "pluginkit -a "+wcAppexPath) {
		t.Fatalf("missing expected codesign/lsregister/pluginkit commands:\n%s", joined)
	}
	if strings.Index(joined, "xattr -dr com.apple.quarantine") < strings.Index(joined, "codesign --verify --deep --strict") {
		t.Fatalf("xattr -dr must run after deep codesign verify:\n%s", joined)
	}

	// 2. Upgrade while Safari maps H8CWebChat.app defers unlink under retired-apps/H8CWebChat.app.old.* and flags SafariRestartNeeded.
	rs.setRelease(RepoWebChat, mockReleaseEntry{
		tag: "v0.2.1", assetName: "h8c-webchat_v0.2.1_darwin_arm64.tar.gz",
		payload:     buildTarGz(t, "h8c-webchat", []byte("#!/bin/sh\n")),
		extraAssets: map[string][]byte{"H8CWebChat-v0.2.1-darwin-arm64.zip": []byte("zip-v0.2.1")},
	})
	mu.Lock()
	safariMapsOld, zipReleaseVer, zipShortVer = true, "v0.2.1", "0.2.1"
	mu.Unlock()

	upRes, err := mgr.Install(t.Context(), InstallRequest{Target: "webchat", Force: true})
	if err != nil || !upRes.SafariRestartNeeded || !upRes.Results[0].SafariRestartNeeded || !strings.Contains(upRes.Results[0].Message, "Safari") {
		t.Fatalf("expected SafariRestartNeeded on H8CWebChat.app upgrade while Safari holds handle, got %+v err=%v", upRes, err)
	}
	entries, err := os.ReadDir(retiredDir)
	if err != nil || len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), "H8CWebChat.app.old.") {
		t.Fatalf("expected retired H8CWebChat.app.old.* preserved in %s, got %v err=%v", retiredDir, entries, err)
	}
	if st := mgr.InspectSafariExtension(t.Context()); !st.StaleSafariHandle {
		t.Fatalf("expected StaleSafariHandle=true while Safari maps retired H8CWebChat.app, got %+v", st)
	}
	if !hasStaleSafariHandle([]string{"/Users/alice/Applications/.H8CWebChat.app.old.abc123/Contents/PlugIns/H8CWebChatExtension.appex"}) {
		t.Fatal("expected hasStaleSafariHandle to detect /.H8CWebChat.app.old.")
	}
	if ts := retiredBundleTimestamp(filepath.Join(retiredDir, entries[0].Name()), now.Add(-time.Hour)); !ts.Equal(now) {
		t.Fatalf("retiredBundleTimestamp(H8CWebChat.app.old.*) = %v, want %v", ts, now)
	}

	// 3. Releasing Safari handle lets SweepRetiredAppBundles remove both retired-apps/ and ~/Applications/.H8CWebChat.app.old.*.
	staleHidden := filepath.Join(root, "Applications", ".H8CWebChat.app.old.stale1")
	_ = os.MkdirAll(staleHidden, 0o755)
	mu.Lock()
	safariMapsOld = false
	mu.Unlock()
	mgr.SweepRetiredAppBundles(t.Context())
	if rem, _ := os.ReadDir(retiredDir); len(rem) != 0 || dirExists(staleHidden) {
		t.Fatalf("expected retired H8CWebChat bundles swept after Safari released handle, retired=%d staleHidden=%v", len(rem), dirExists(staleHidden))
	}
}

func TestInstallWebChatOptionASelfHealPrereleaseAndCompat(t *testing.T) {
	t.Parallel()

	t.Run("self_heal_prerelease_and_fail_closed_signature", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		binDir := filepath.Join(root, ".local", "bin")
		wcBin := filepath.Join(binDir, "h8c-webchat")
		wcAppPath := filepath.Join(root, "Applications", "H8CWebChat.app")
		_ = os.MkdirAll(binDir, 0o755)
		_ = os.WriteFile(wcBin, []byte("#!/bin/sh\n"), 0o755)

		rs := newMockReleaseServer(t, nil)
		rs.setRelease(RepoWebChat, mockReleaseEntry{
			tag: "v0.1.2", assetName: "h8c-webchat_v0.1.2_darwin_arm64.tar.gz",
			payload:     buildTarGz(t, "h8c-webchat", []byte("#!/bin/sh\n")),
			extraAssets: map[string][]byte{"H8CWebChat-v0.1.2-darwin-arm64.zip": []byte("zip-v0.1.2")},
		})

		var (
			mu          sync.Mutex
			stagedTeam  = "TEAM123456"
			stagedAdHoc bool
			xattrBundle bool
			zipRelVer   = "v0.1.2"
			launchCalls int
		)
		mgr := NewManager(Options{
			Paths:   testResolvePaths(root, map[string]string{"H8S_CACHE_DIR": filepath.Join(root, "cache"), "H8C_WEBCHAT_BIN": wcBin}),
			HomeDir: root, BinDir: binDir, LaunchAgentDir: filepath.Join(root, "LaunchAgents"), LogsDir: filepath.Join(root, "Logs"),
			AppBundlePath: filepath.Join(root, "Applications", "Spine.app"), GOOS: "darwin", GOARCH: "arm64",
			APIBaseURL: rs.srv.URL, HTTPClient: rs.srv.Client(), Getenv: func(string) string { return "" },
			Runner: func(_ context.Context, _ []string, name string, args ...string) ([]byte, error) {
				mu.Lock()
				team, adhoc, relV := stagedTeam, stagedAdHoc, zipRelVer
				if name == "launchctl" {
					launchCalls++
				}
				if name == "xattr" && len(args) >= 3 && args[0] == "-dr" {
					xattrBundle = true
				}
				mu.Unlock()
				switch {
				case name == "ditto":
					writeMockWebChatApp(t, filepath.Join(args[len(args)-1], "H8CWebChat.app"), relV, "0.1.2")
					return nil, nil
				case name == "codesign" && args[0] == "-dvvv":
					if adhoc && strings.Contains(args[1], ".H8CWebChat.stage-") {
						return []byte("Identifier=" + WebChatAppCodeSignIdentifier + "\nSignature=adhoc\n"), nil
					}
					tID := "TEAM123456"
					if strings.Contains(args[1], ".H8CWebChat.stage-") {
						tID = team
					}
					id := "io.github.hebi8.h8c-webchat"
					if strings.Contains(args[1], "H8CWebChat.app") {
						id = WebChatAppCodeSignIdentifier
					}
					return []byte(fmt.Sprintf("Identifier=%s\nAuthority=Developer ID Application: Example (%s)\nTeamIdentifier=%s\n", id, tID, tID)), nil
				case name == "codesign" || name == "xattr" || name == "launchctl" || name == "pluginkit" || name == lsregisterPath || name == "lsof":
					return nil, nil
				case name == wcBin:
					return []byte(`{"version":"v0.1.2","commit":"111111111111"}`), nil
				default:
					return nil, fmt.Errorf("unexpected cmd: %s %v", name, args)
				}
			},
		})

		// 0. First install MUST reject non-Developer-ID (e.g. ad-hoc) H8CWebChat.app before stripping quarantine.
		mu.Lock()
		stagedAdHoc = true
		mu.Unlock()
		if _, err := mgr.Install(t.Context(), InstallRequest{Target: "webchat"}); err == nil || !strings.Contains(err.Error(), "Developer ID") || dirExists(wcAppPath) || xattrBundle {
			t.Fatalf("first install must reject ad-hoc H8CWebChat.app without xattr/install: err=%v exists=%v xattr=%v", err, dirExists(wcAppPath), xattrBundle)
		}
		mu.Lock()
		stagedAdHoc = false
		mu.Unlock()

		// 1. CLI is already at v0.1.2, H8CWebChat.app is missing -> self-heals H8CWebChat.app without restarting LaunchAgent.
		res, err := mgr.Install(t.Context(), InstallRequest{Target: "webchat"})
		if err != nil || !res.Results[0].Changed || res.Results[0].ServiceStarted || !dirExists(wcAppPath) {
			t.Fatalf("expected missing H8CWebChat.app self-heal without daemon bounce, got res=%+v err=%v", res, err)
		}
		if launchCalls != 0 {
			t.Fatalf("expected 0 launchctl calls during app-only self-heal, got %d", launchCalls)
		}

		// 2. Pre-release H8CReleaseVersion=v0.1.2-rc.1 with numeric CFBundleShortVersionString=0.1.2 upgrades to v0.1.2.
		writeMockWebChatApp(t, wcAppPath, "v0.1.2-rc.1", "0.1.2")
		upRes, err := mgr.Install(t.Context(), InstallRequest{Target: "webchat"})
		if err != nil || !upRes.Results[0].Changed {
			t.Fatalf("expected v0.1.2-rc.1 -> v0.1.2 H8CWebChat.app upgrade, got %+v err=%v", upRes, err)
		}
		if got := mgr.readBundleReleaseVersion(t.Context(), wcAppPath); got != "v0.1.2" {
			t.Fatalf("readBundleReleaseVersion = %q, want v0.1.2", got)
		}

		// 3. Already at v0.1.2 -> no-op.
		noopRes, err := mgr.Install(t.Context(), InstallRequest{Target: "webchat"})
		if err != nil || noopRes.Results[0].Changed {
			t.Fatalf("expected no-op when both CLI and H8CWebChat.app are at v0.1.2, got %+v err=%v", noopRes, err)
		}

		// 4. Published H8CWebChat-*.zip failing TeamID verification MUST fail closed and preserve existing bundle.
		mu.Lock()
		stagedTeam = "WRONGTEAM9"
		mu.Unlock()
		if _, err := mgr.Install(t.Context(), InstallRequest{Target: "webchat", Force: true}); err == nil || !strings.Contains(err.Error(), "TeamIdentifier") {
			t.Fatalf("expected TeamIdentifier fail-closed error, got %v", err)
		}
		if got := mgr.readBundleReleaseVersion(t.Context(), wcAppPath); got != "v0.1.2" {
			t.Fatalf("existing H8CWebChat.app must be preserved on verification failure, got %q", got)
		}
	})

	t.Run("graceful_skip_when_release_has_no_safari_app_asset", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		binDir := filepath.Join(root, ".local", "bin")
		rs := newMockReleaseServer(t, nil)
		rs.setRelease(RepoWebChat, mockReleaseEntry{
			tag: "v0.1.0", assetName: "h8c-webchat_v0.1.0_darwin_arm64.tar.gz",
			payload: buildTarGz(t, "h8c-webchat", []byte("#!/bin/sh\n")),
		})
		mgr := NewManager(Options{
			Paths:   testResolvePaths(root, map[string]string{"H8C_WEBCHAT_BIN": filepath.Join(binDir, "h8c-webchat")}),
			HomeDir: root, BinDir: binDir, LaunchAgentDir: filepath.Join(root, "LaunchAgents"), LogsDir: filepath.Join(root, "Logs"),
			GOOS: "darwin", GOARCH: "arm64", APIBaseURL: rs.srv.URL, HTTPClient: rs.srv.Client(),
			GetUID: func() int { return 501 }, Getenv: func(string) string { return "" },
			Runner: func(_ context.Context, _ []string, name string, args ...string) ([]byte, error) {
				if name == "codesign" && args[0] == "-dvvv" {
					return []byte("Identifier=io.github.hebi8.h8c-webchat\nSignature=adhoc\n"), nil
				}
				return nil, nil
			},
		})
		res, err := mgr.Install(t.Context(), InstallRequest{Target: "webchat"})
		if err != nil || !res.OK || !res.Results[0].Changed || dirExists(filepath.Join(root, "Applications", "H8CWebChat.app")) {
			t.Fatalf("CLI-only release should succeed without H8CWebChat.app, got res=%+v err=%v", res, err)
		}
	})
}
