package stack

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/desktop/internal/buildinfo"
	"github.com/Hebi8/hebi8-spine/desktop/internal/config"
)

func buildTarGz(t *testing.T, name string, payload []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{
		Name: name,
		Mode: 0o755,
		Size: int64(len(payload)),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestSemVerAndCodeSignParsing(t *testing.T) {
	t.Parallel()
	cases := []struct {
		cur  string
		lat  string
		want bool
	}{
		{"devel", "v0.1.0", true},
		{"", "v0.1.0", true},
		{"v0.1.0", "v0.2.0", true},
		{"v0.2.1-rc.2", "v0.2.1", true},
		{"v0.2.1", "v0.2.1", false},
		{"v0.3.0", "v0.2.9", false},
		{"v0.1.0", "", false},
	}
	for _, tc := range cases {
		if got := UpdateAvailable(tc.cur, tc.lat); got != tc.want {
			t.Fatalf("UpdateAvailable(%q, %q) = %v, want %v", tc.cur, tc.lat, got, tc.want)
		}
	}

	devOut := "Executable=/tmp/h8s\nIdentifier=io.github.hebi8.h8s\nAuthority=Developer ID Application: Example Corp (TEAM123456)\nTeamIdentifier=TEAM123456\n"
	cs := ParseCodeSignOutput(devOut)
	if !cs.Signed || cs.AdHoc || cs.TeamID != "TEAM123456" || !strings.HasPrefix(cs.Authority, "Developer ID Application:") {
		t.Fatalf("unexpected Developer ID parse: %+v", cs)
	}

	adhocOut := "Identifier=io.github.hebi8.h8s\nSignature=adhoc\nTeamIdentifier=not set\n"
	csAdHoc := ParseCodeSignOutput(adhocOut)
	if !csAdHoc.Signed || !csAdHoc.AdHoc || csAdHoc.TeamID != "" {
		t.Fatalf("unexpected ad-hoc parse: %+v", csAdHoc)
	}

	v1, c1 := ParseCLIVersionOutput(`{"version":"v0.2.1","commit":"dc7ac9f9abb2"}`)
	if v1 != "v0.2.1" || c1 != "dc7ac9f9abb2" {
		t.Fatalf("JSON version parse = %q %q", v1, c1)
	}
	v2, c2 := ParseCLIVersionOutput("h8c v0.2.4\ncommit 3ab470beeb44\nprotocol 1\n")
	if v2 != "v0.2.4" || c2 != "3ab470beeb44" {
		t.Fatalf("text version parse = %q %q", v2, c2)
	}
	for name, spec := range componentSpecs {
		if spec.preferGH {
			t.Fatalf("component %q must use preferGH=false for public repositories", name)
		}
	}
}

func TestStackInstallH8SPreservesDevIDAndRunsInit(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	binDir := filepath.Join(home, ".local", "bin")
	paths := config.ResolveWithOS(func(k string) string {
		switch k {
		case "H8S_CONFIG_DIR":
			return filepath.Join(home, "h8s-cfg")
		case "H8S_DATA_DIR":
			return filepath.Join(home, "h8s-data")
		case "H8S_CACHE_DIR":
			return filepath.Join(home, "h8s-cache")
		case "H8S_BIN":
			return filepath.Join(binDir, "h8s")
		default:
			return ""
		}
	}, home, "darwin")

	payload := []byte("#!/bin/sh\necho h8s v0.2.2\n")
	tgz := buildTarGz(t, "h8s", payload)
	assetName := "h8s_v0.2.2_darwin_arm64.tar.gz"
	goodChecksums := fmt.Sprintf("%s  %s\n", sha256Hex(tgz), assetName)
	badChecksums := fmt.Sprintf("%s  %s\n", strings.Repeat("0", 64), assetName)

	var serveBadChecksum atomic.Bool
	var apiHits atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/Hebi8/hebi8-spine/releases/latest":
			apiHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v0.2.2",
				"assets": []map[string]string{
					{"name": "checksums.txt", "browser_download_url": srv.URL + "/dl/checksums.txt"},
					{"name": assetName, "browser_download_url": srv.URL + "/dl/" + assetName},
				},
			})
		case "/dl/checksums.txt":
			if serveBadChecksum.Load() {
				_, _ = w.Write([]byte(badChecksums))
			} else {
				_, _ = w.Write([]byte(goodChecksums))
			}
		case "/dl/" + assetName:
			_, _ = w.Write(tgz)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var cmdMu sync.Mutex
	var cmds []string
	var initCalled atomic.Bool
	runner := func(_ context.Context, _ []string, name string, args ...string) ([]byte, error) {
		line := name + " " + strings.Join(args, " ")
		cmdMu.Lock()
		cmds = append(cmds, line)
		cmdMu.Unlock()
		if name == "codesign" && len(args) >= 1 && args[0] == "-dvvv" {
			return []byte("Identifier=io.github.hebi8.h8s\nAuthority=Developer ID Application: Example Corp (TEAM123456)\nTeamIdentifier=TEAM123456\n"), nil
		}
		if name == "codesign" && len(args) >= 1 && args[0] == "--verify" {
			return []byte("valid on disk"), nil
		}
		if name == "codesign" && len(args) >= 2 && args[1] == "--sign" {
			return nil, fmt.Errorf("unexpected re-sign of Developer ID binary: %s", line)
		}
		if strings.HasSuffix(name, "/h8s") && len(args) == 1 && args[0] == "init" {
			initCalled.Store(true)
			if err := os.MkdirAll(paths.H8SConfigDir, 0o700); err != nil {
				return nil, err
			}
			return []byte("initialized"), os.WriteFile(paths.H8SConfigFile(), []byte(`{"profile":"companion"}`), 0o600)
		}
		if strings.HasSuffix(name, "/h8s") && len(args) >= 1 && args[0] == "version" {
			return []byte(`{"version":"v0.2.2","commit":"abc123456789"}`), nil
		}
		return nil, fmt.Errorf("unexpected cmd: %s", line)
	}

	now := time.Unix(1_766_000_000, 0)
	var callbackBin string
	mgr := NewManager(Options{
		Paths:          paths,
		HomeDir:        home,
		BinDir:         binDir,
		LaunchAgentDir: filepath.Join(home, "LaunchAgents"),
		LogsDir:        filepath.Join(home, "Logs"),
		GOOS:           "darwin",
		GOARCH:         "arm64",
		APIBaseURL:     srv.URL,
		HTTPClient:     srv.Client(),
		Runner:         runner,
		Now:            func() time.Time { return now },
		BuildInfo:      func() buildinfo.Info { return buildinfo.Info{Version: "v0.1.0", Commit: "111111111111"} },
		Getenv:         func(string) string { return "" },
		OnH8SInstalled: func(binPath string) { callbackBin = binPath },
	})

	serveBadChecksum.Store(true)
	if _, err := mgr.Install(t.Context(), InstallRequest{Target: "h8s"}); err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("expected sha256 mismatch error, got %v", err)
	}
	if fileExists(filepath.Join(binDir, "h8s")) {
		t.Fatal("h8s must not be installed when checksum verification fails")
	}

	serveBadChecksum.Store(false)
	res, err := mgr.Install(t.Context(), InstallRequest{Target: "h8s"})
	if err != nil {
		t.Fatalf("Install h8s: %v", err)
	}
	if !res.OK || len(res.Results) != 1 || !res.Results[0].Changed || !res.Results[0].Initialized {
		t.Fatalf("unexpected install result: %+v", res)
	}
	if !initCalled.Load() || callbackBin != filepath.Join(binDir, "h8s") {
		t.Fatalf("initCalled=%v callbackBin=%q", initCalled.Load(), callbackBin)
	}
	if res.Results[0].CodeSign == nil || res.Results[0].CodeSign.AdHoc || res.Results[0].CodeSign.TeamID != "TEAM123456" {
		t.Fatalf("expected preserved Developer ID summary, got %+v", res.Results[0].CodeSign)
	}

	hitsBefore := apiHits.Load()
	st1, err := mgr.Status(t.Context(), true, false)
	if err != nil {
		t.Fatal(err)
	}
	if apiHits.Load() != hitsBefore {
		t.Fatalf("expected cached release for h8s/app repo, hits %d -> %d", hitsBefore, apiHits.Load())
	}
	if !st1.Components["h8s"].Installed || st1.Components["h8s"].UpdateAvailable {
		t.Fatalf("unexpected h8s status: %+v", st1.Components["h8s"])
	}
	_, _ = mgr.Status(t.Context(), true, true)
	if apiHits.Load() < hitsBefore+1 {
		t.Fatalf("expected force=true to bypass cache, hits=%d", apiHits.Load())
	}
}

func TestStackInstallH8CAndWebChatServices(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	binDir := filepath.Join(home, ".local", "bin")
	laDir := filepath.Join(home, "Library", "LaunchAgents")
	logsDir := filepath.Join(home, "Library", "Logs")
	if err := os.MkdirAll(laDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stalePlist := filepath.Join(laDir, "io.github.hebi8.h8c.plist")
	_ = os.WriteFile(stalePlist, []byte("<plist>/Users/alice/old/.local/bin/h8c</plist>"), 0o644)

	h8cTgz := buildTarGz(t, "h8c", []byte("#!/bin/sh\necho h8c v0.2.5\n"))
	h8cAsset := "h8c_v0.2.5_darwin_arm64.tar.gz"
	wcTgz := buildTarGz(t, "h8c-webchat", []byte("#!/bin/sh\necho h8c-webchat v0.3.0\n"))
	wcAsset := "h8c-webchat_v0.3.0_darwin_arm64.tar.gz"

	var healthUp atomic.Bool
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/Hebi8/hebi8XC/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v0.2.5",
				"assets": []map[string]string{
					{"name": "checksums.txt", "browser_download_url": srv.URL + "/h8c-checksums.txt"},
					{"name": h8cAsset, "browser_download_url": srv.URL + "/" + h8cAsset},
				},
			})
		case "/h8c-checksums.txt":
			_, _ = fmt.Fprintf(w, "%s  %s\n", sha256Hex(h8cTgz), h8cAsset)
		case "/" + h8cAsset:
			_, _ = w.Write(h8cTgz)
		case "/repos/Hebi8/h8c-webchat/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v0.3.0",
				"assets": []map[string]string{
					{"name": "checksums.txt", "browser_download_url": srv.URL + "/wc-checksums.txt"},
					{"name": wcAsset, "browser_download_url": srv.URL + "/" + wcAsset},
				},
			})
		case "/wc-checksums.txt":
			_, _ = fmt.Fprintf(w, "%s  %s\n", sha256Hex(wcTgz), wcAsset)
		case "/" + wcAsset:
			_, _ = w.Write(wcTgz)
		case "/api/v1/health":
			if healthUp.Load() {
				_, _ = w.Write([]byte(`{"ok":true,"service":"h8c-webchat"}`))
				return
			}
			http.Error(w, "down", http.StatusServiceUnavailable)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var mu sync.Mutex
	var launchctlCalls []string
	signedTargets := map[string]bool{}
	runner := func(_ context.Context, _ []string, name string, args ...string) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		if name == "codesign" {
			if len(args) >= 2 && args[0] == "-dvvv" {
				if signedTargets[args[1]] {
					return []byte("Identifier=io.github.hebi8.test\nSignature=adhoc\n"), nil
				}
				return []byte("code object is not signed at all"), fmt.Errorf("exit 1")
			}
			if len(args) >= 2 && args[1] == "--sign" {
				signedTargets[args[len(args)-1]] = true
				return nil, nil
			}
			return []byte("valid"), nil
		}
		if name == "launchctl" {
			launchctlCalls = append(launchctlCalls, strings.Join(args, " "))
			return nil, nil
		}
		if strings.HasSuffix(name, "/h8c") {
			return []byte("h8c v0.2.5\ncommit deadbeef1234\n"), nil
		}
		if strings.HasSuffix(name, "/h8c-webchat") {
			return []byte(`{"version":"v0.3.0","commit":"cafe12345678"}`), nil
		}
		return nil, fmt.Errorf("unexpected cmd: %s %v", name, args)
	}

	paths := config.ResolveWithOS(func(k string) string {
		switch k {
		case "H8C_BIN":
			return filepath.Join(binDir, "h8c")
		case "H8C_WEBCHAT_BIN":
			return filepath.Join(binDir, "h8c-webchat")
		case "H8C_WEBCHAT_URL":
			return srv.URL
		default:
			return ""
		}
	}, home, "darwin")

	mgr := NewManager(Options{
		Paths:          paths,
		HomeDir:        home,
		BinDir:         binDir,
		LaunchAgentDir: laDir,
		LogsDir:        logsDir,
		GOOS:           "darwin",
		GOARCH:         "arm64",
		APIBaseURL:     srv.URL,
		HTTPClient:     srv.Client(),
		Runner:         runner,
		GetUID:         func() int { return 501 },
		Getenv:         func(string) string { return "" },
	})

	// 1. Install h8c -> repairs stale plist without --wake-cli.
	if _, err := mgr.Install(t.Context(), InstallRequest{Target: "h8c"}); err != nil {
		t.Fatalf("Install h8c: %v", err)
	}
	rawPlist, err := os.ReadFile(stalePlist)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawPlist), "/Users/alice/old") || strings.Contains(string(rawPlist), "--wake-cli") {
		t.Fatalf("unexpected h8c plist: %s", rawPlist)
	}

	// 2. Install webchat -> writes io.github.hebi8.h8c-webchat.plist running daemon --listen 127.0.0.1:17890.
	resWC, err := mgr.Install(t.Context(), InstallRequest{Target: "webchat"})
	if err != nil || !resWC.OK || len(resWC.Results) != 1 || !resWC.Results[0].ServiceStarted {
		t.Fatalf("Install webchat: res=%+v err=%v", resWC, err)
	}
	wcPlist, err := os.ReadFile(filepath.Join(laDir, "io.github.hebi8.h8c-webchat.plist"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(wcPlist), "h8c-webchat") || !strings.Contains(string(wcPlist), "127.0.0.1:17890") {
		t.Fatalf("unexpected webchat plist: %s", wcPlist)
	}

	// 3. Status probes WebChat health URL for ServiceRunning.
	healthUp.Store(false)
	stDown, err := mgr.Status(t.Context(), false, false)
	if err != nil || !stDown.Components["webchat"].Installed || stDown.Components["webchat"].ServiceRunning == nil || *stDown.Components["webchat"].ServiceRunning {
		t.Fatalf("expected webchat installed & stopped, got %+v err=%v", stDown.Components["webchat"], err)
	}
	healthUp.Store(true)
	stUp, err := mgr.Status(t.Context(), false, false)
	if err != nil || stUp.Components["webchat"].ServiceRunning == nil || !*stUp.Components["webchat"].ServiceRunning {
		t.Fatalf("expected webchat running=true, got %+v err=%v", stUp.Components["webchat"], err)
	}

	// 4. action=start_service supported for webchat too.
	resStart, err := mgr.Install(t.Context(), InstallRequest{Target: "webchat", Action: "start_service"})
	if err != nil || !resStart.Results[0].ServiceStarted {
		t.Fatalf("webchat start_service failed: %+v err=%v", resStart, err)
	}
}

func TestStackAppSelfUpdateTeamIDGuardAndAtomicSwap(t *testing.T) {
	t.Parallel()
	appsDir := filepath.Join(t.TempDir(), "Applications")
	targetApp := filepath.Join(appsDir, "Spine.app")
	if err := os.MkdirAll(filepath.Join(targetApp, "Contents", "MacOS"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(targetApp, "Contents", "MacOS", "Spine"), []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}

	fakeZip := []byte("fake-zip-payload-v0.3.0")
	assetName := "Spine-v0.3.0-darwin-arm64.zip"
	checksums := fmt.Sprintf("%s  %s\n", sha256Hex(fakeZip), assetName)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/Hebi8/hebi8-spine/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v0.3.0",
				"assets": []map[string]string{
					{"name": "checksums.txt", "browser_download_url": srv.URL + "/checksums.txt"},
					{"name": assetName, "browser_download_url": srv.URL + "/" + assetName},
				},
			})
		case "/checksums.txt":
			_, _ = w.Write([]byte(checksums))
		case "/" + assetName:
			_, _ = w.Write(fakeZip)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var mu sync.Mutex
	stagedTeam := "WRONGTEAM9"
	var onAppCalled string
	runner := func(_ context.Context, _ []string, name string, args ...string) ([]byte, error) {
		mu.Lock()
		team := stagedTeam
		mu.Unlock()
		if name == "ditto" && len(args) == 4 && args[0] == "-x" && args[1] == "-k" {
			stageDir := args[3]
			stagedExe := filepath.Join(stageDir, "Spine.app", "Contents", "MacOS", "Spine")
			if err := os.MkdirAll(filepath.Dir(stagedExe), 0o755); err != nil {
				return nil, err
			}
			return nil, os.WriteFile(stagedExe, []byte("new-binary-v0.3.0"), 0o755)
		}
		if name == "codesign" {
			if args[0] == "--verify" {
				return []byte("valid on disk"), nil
			}
			if args[0] == "-dvvv" {
				if args[1] == targetApp {
					return []byte("Identifier=com.hebi8.spine-client\nAuthority=Developer ID Application: Example Corp (TEAM123456)\nTeamIdentifier=TEAM123456\n"), nil
				}
				return []byte(fmt.Sprintf("Identifier=com.hebi8.spine-client\nAuthority=Developer ID Application: Other (%s)\nTeamIdentifier=%s\n", team, team)), nil
			}
		}
		return nil, fmt.Errorf("unexpected cmd: %s %v", name, args)
	}

	mgr := NewManager(Options{
		HomeDir:        t.TempDir(),
		AppBundlePath:  targetApp,
		ExecutablePath: filepath.Join(targetApp, "Contents", "MacOS", "Spine"),
		GOOS:           "darwin",
		GOARCH:         "arm64",
		APIBaseURL:     srv.URL,
		HTTPClient:     srv.Client(),
		Runner:         runner,
		BuildInfo:      func() buildinfo.Info { return buildinfo.Info{Version: "v0.2.0", Commit: "000000000000"} },
		Getenv:         func(string) string { return "" },
		OnAppInstalled: func(appPath string) { onAppCalled = appPath },
	})

	if _, err := mgr.Install(t.Context(), InstallRequest{Target: "app"}); err == nil || !strings.Contains(err.Error(), "TeamIdentifier") {
		t.Fatalf("expected TeamIdentifier mismatch error, got %v", err)
	}
	rawOld, _ := os.ReadFile(filepath.Join(targetApp, "Contents", "MacOS", "Spine"))
	if string(rawOld) != "old-binary" {
		t.Fatalf("existing Spine.app was modified on failed team check: %q", rawOld)
	}

	mu.Lock()
	stagedTeam = "TEAM123456"
	mu.Unlock()
	res, err := mgr.Install(t.Context(), InstallRequest{Target: "app"})
	if err != nil {
		t.Fatalf("Install app: %v", err)
	}
	if !res.OK || !res.RelaunchScheduled || onAppCalled != targetApp {
		t.Fatalf("unexpected app install result: %+v onAppCalled=%q", res, onAppCalled)
	}
	rawNew, _ := os.ReadFile(filepath.Join(targetApp, "Contents", "MacOS", "Spine"))
	if string(rawNew) != "new-binary-v0.3.0" {
		t.Fatalf("swapped Spine.app contents = %q, want new-binary-v0.3.0", rawNew)
	}
}

func TestStackInstallAllSkipsUninstalledOptionals(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	binDir := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	h8sPath := filepath.Join(binDir, "h8s")
	_ = os.WriteFile(h8sPath, []byte("#!/bin/sh\n"), 0o755)
	h8sCfgDir := filepath.Join(home, "h8s-cfg")
	_ = os.MkdirAll(h8sCfgDir, 0o700)
	_ = os.WriteFile(filepath.Join(h8sCfgDir, "config.json"), []byte(`{}`), 0o600)

	var optHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/Hebi8/hebi8-spine/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{"tag_name": "v0.3.0", "assets": []any{}})
		case "/repos/Hebi8/hebi8XC/releases/latest", "/repos/Hebi8/h8c-webchat/releases/latest":
			optHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"tag_name": "v0.3.0", "assets": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	paths := config.ResolveWithOS(func(k string) string {
		switch k {
		case "H8S_CONFIG_DIR":
			return h8sCfgDir
		case "H8S_BIN":
			return h8sPath
		case "H8C_BIN":
			return filepath.Join(binDir, "h8c")
		case "H8C_WEBCHAT_BIN":
			return filepath.Join(binDir, "h8c-webchat")
		default:
			return ""
		}
	}, home, "darwin")

	mgr := NewManager(Options{
		Paths:          paths,
		HomeDir:        home,
		BinDir:         binDir,
		LaunchAgentDir: filepath.Join(home, "LaunchAgents"),
		LogsDir:        filepath.Join(home, "Logs"),
		GOOS:           "darwin",
		GOARCH:         "arm64",
		APIBaseURL:     srv.URL,
		HTTPClient:     srv.Client(),
		BuildInfo:      func() buildinfo.Info { return buildinfo.Info{Version: "v0.3.0", Commit: "aaa"} },
		Getenv:         func(string) string { return "" },
		Runner: func(_ context.Context, _ []string, name string, args ...string) ([]byte, error) {
			if name == "codesign" {
				return []byte("Identifier=io.github.hebi8.h8s\nSignature=adhoc\n"), nil
			}
			if strings.HasSuffix(name, "/h8s") {
				return []byte(`{"version":"v0.3.0","commit":"abc"}`), nil
			}
			return nil, fmt.Errorf("unexpected cmd %s %v", name, args)
		},
	})

	res, err := mgr.Install(t.Context(), InstallRequest{Target: "all"})
	if err != nil {
		t.Fatalf("Install all: %v", err)
	}
	if optHits.Load() != 0 {
		t.Fatalf("target=all must not touch uninstalled h8c/webchat, hits=%d", optHits.Load())
	}
	for _, r := range res.Results {
		if r.Target == "h8c" || r.Target == "webchat" {
			t.Fatalf("unexpected optional target in results: %+v", res.Results)
		}
	}
}

func TestStackInitH8SOfflineLocalBinary(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	binDir := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	h8sPath := filepath.Join(binDir, "h8s")
	if err := os.WriteFile(h8sPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	h8sCfgDir := filepath.Join(home, "h8s-cfg")

	var httpHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		httpHits.Add(1)
		http.Error(w, "offline", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	paths := config.ResolveWithOS(func(k string) string {
		switch k {
		case "H8S_CONFIG_DIR":
			return h8sCfgDir
		case "H8S_BIN":
			return h8sPath
		default:
			return ""
		}
	}, home, "darwin")

	var initCalled atomic.Bool
	mgr := NewManager(Options{
		Paths:      paths,
		HomeDir:    home,
		BinDir:     binDir,
		GOOS:       "darwin",
		GOARCH:     "arm64",
		APIBaseURL: srv.URL,
		HTTPClient: srv.Client(),
		Runner: func(_ context.Context, _ []string, name string, args ...string) ([]byte, error) {
			if name == h8sPath && len(args) > 0 && args[0] == "version" {
				return []byte(`{"version":"v0.3.0","commit":"abc"}`), nil
			}
			if name == h8sPath && len(args) == 1 && args[0] == "init" {
				initCalled.Store(true)
				_ = os.MkdirAll(h8sCfgDir, 0o700)
				_ = os.WriteFile(filepath.Join(h8sCfgDir, "config.json"), []byte(`{"profile":"companion"}`), 0o600)
				return []byte("initialized"), nil
			}
			return nil, fmt.Errorf("unexpected cmd %s %v", name, args)
		},
	})

	if mgr.IsH8SInitialized() {
		t.Fatal("expected uninitialized h8s before init")
	}
	res, err := mgr.Install(t.Context(), InstallRequest{Target: "h8s", Action: "init"})
	if err != nil {
		t.Fatalf("Install h8s init: %v", err)
	}
	if !res.OK || !initCalled.Load() || !mgr.IsH8SInitialized() || httpHits.Load() != 0 {
		t.Fatalf("unexpected init result=%+v initCalled=%v initialized=%v httpHits=%d", res, initCalled.Load(), mgr.IsH8SInitialized(), httpHits.Load())
	}
}

func TestStackInstallBundledH8SUpToDateKeepsExistingPath(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	binDir := filepath.Join(home, ".local", "bin")
	bundledH8S := filepath.Join(home, "Applications", "Spine.app", "Contents", "Resources", "bin", "h8s")
	if err := os.MkdirAll(filepath.Dir(bundledH8S), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bundledH8S, []byte("bundled-h8s-v0.3.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	h8sCfgDir := filepath.Join(home, "h8s-cfg")
	if err := os.MkdirAll(h8sCfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h8sCfgDir, "config.json"), []byte(`{"profile":"companion"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	tarBytes := buildTarGz(t, "h8s", []byte("standalone-h8s-v0.3.1"))
	assetName := "h8s_v0.3.1_darwin_arm64.tar.gz"
	checksums := fmt.Sprintf("%s  %s\n", sha256Hex(tarBytes), assetName)

	var mu sync.Mutex
	latestTag := "v0.3.0"
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		tag := latestTag
		mu.Unlock()
		switch r.URL.Path {
		case "/repos/Hebi8/hebi8-spine/releases/latest":
			assets := []map[string]string{}
			if tag == "v0.3.1" {
				assets = []map[string]string{
					{"name": "checksums.txt", "browser_download_url": srv.URL + "/checksums.txt"},
					{"name": assetName, "browser_download_url": srv.URL + "/" + assetName},
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"tag_name": tag, "assets": assets})
		case "/checksums.txt":
			_, _ = w.Write([]byte(checksums))
		case "/" + assetName:
			_, _ = w.Write(tarBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	paths := config.ResolveWithOS(func(k string) string {
		switch k {
		case "H8S_CONFIG_DIR":
			return h8sCfgDir
		case "H8S_BIN":
			return bundledH8S
		default:
			return ""
		}
	}, home, "darwin")

	var installedCallbackPath string
	mgr := NewManager(Options{
		Paths:      paths,
		HomeDir:    home,
		BinDir:     binDir,
		GOOS:       "darwin",
		GOARCH:     "arm64",
		APIBaseURL: srv.URL,
		HTTPClient: srv.Client(),
		Getenv:     func(string) string { return "" },
		OnH8SInstalled: func(p string) {
			installedCallbackPath = p
		},
		Runner: func(_ context.Context, _ []string, name string, args ...string) ([]byte, error) {
			if name == bundledH8S && len(args) > 0 && args[0] == "version" {
				return []byte(`{"version":"v0.3.0","commit":"aaa"}`), nil
			}
			if name == "codesign" {
				return []byte("Identifier=io.github.hebi8.h8s\nSignature=adhoc\n"), nil
			}
			return nil, fmt.Errorf("unexpected cmd %s %v", name, args)
		},
	})

	// 1. Up-to-date bundled h8s skips download and keeps existing bundled path untouched.
	res, err := mgr.Install(t.Context(), InstallRequest{Target: "h8s"})
	if err != nil {
		t.Fatalf("Install up-to-date bundled h8s: %v", err)
	}
	if len(res.Results) != 1 || res.Results[0].Changed || res.Results[0].Path != bundledH8S {
		t.Fatalf("expected unchanged bundled path %q, got %+v", bundledH8S, res.Results)
	}
	if installedCallbackPath != bundledH8S || mgr.getPaths().H8SBin != bundledH8S {
		t.Fatalf("callback=%q paths.H8SBin=%q, want %q", installedCallbackPath, mgr.getPaths().H8SBin, bundledH8S)
	}
	if _, err := os.Stat(filepath.Join(binDir, "h8s")); !os.IsNotExist(err) {
		t.Fatalf("unexpected standalone bin created when download skipped: %v", err)
	}

	// 2. When a newer release is installed, write goes to ~/.local/bin/h8s and Spine.app remains sealed.
	mu.Lock()
	latestTag = "v0.3.1"
	mu.Unlock()
	resUp, err := mgr.Install(t.Context(), InstallRequest{Target: "h8s", Force: true})
	if err != nil {
		t.Fatalf("Install upgraded standalone h8s: %v", err)
	}
	wantStandalone := filepath.Join(binDir, "h8s")
	if len(resUp.Results) != 1 || !resUp.Results[0].Changed || resUp.Results[0].Path != wantStandalone {
		t.Fatalf("expected standalone install path %q, got %+v", wantStandalone, resUp.Results)
	}
	if installedCallbackPath != wantStandalone || mgr.getPaths().H8SBin != wantStandalone {
		t.Fatalf("callback=%q paths.H8SBin=%q, want %q", installedCallbackPath, mgr.getPaths().H8SBin, wantStandalone)
	}
	if rawBundled, err := os.ReadFile(bundledH8S); err != nil || string(rawBundled) != "bundled-h8s-v0.3.0" {
		t.Fatalf("bundled h8s inside Spine.app was modified: %q err=%v", rawBundled, err)
	}
	if rawStandalone, err := os.ReadFile(wantStandalone); err != nil || string(rawStandalone) != "standalone-h8s-v0.3.1" {
		t.Fatalf("standalone h8s content = %q err=%v", rawStandalone, err)
	}
}

func TestStackH8CVersionJSONFallbackAndSkillRefresh(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, tag, wantCom    string
		legacyCLI, withOnHook bool
	}{
		{"v026_standalone_refresh", "v0.2.6", "fedcba987654", false, false},
		{"v025_plain_fallback_standalone", "v0.2.5", "112233445566", true, false},
		{"v026_callback_delegates_sync", "v0.2.6", "fedcba987654", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			binDir := filepath.Join(home, ".local", "bin")
			h8cPath := filepath.Join(binDir, "h8c")
			tgz := buildTarGz(t, "h8c", []byte("#!/bin/sh\n"))
			asset := fmt.Sprintf("h8c_%s_linux_amd64.tar.gz", tc.tag)
			var srv *httptest.Server
			srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/Hebi8/hebi8XC/releases/latest":
					_ = json.NewEncoder(w).Encode(map[string]any{"tag_name": tc.tag, "assets": []map[string]string{
						{"name": "checksums.txt", "browser_download_url": srv.URL + "/checksums.txt"},
						{"name": asset, "browser_download_url": srv.URL + "/" + asset},
					}})
				case "/checksums.txt":
					_, _ = fmt.Fprintf(w, "%s  %s\n", sha256Hex(tgz), asset)
				case "/" + asset:
					_, _ = w.Write(tgz)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			var calls []string
			callbackPath := ""
			opts := Options{
				Paths: config.Paths{H8CBin: h8cPath}, HomeDir: home, BinDir: binDir, GOOS: "linux", GOARCH: "amd64",
				APIBaseURL: srv.URL, HTTPClient: srv.Client(), Getenv: func(string) string { return "" },
				Runner: func(_ context.Context, _ []string, _ string, args ...string) ([]byte, error) {
					line := strings.Join(args, " ")
					calls = append(calls, line)
					switch {
					case line == "version --json" && !tc.legacyCLI:
						return []byte(fmt.Sprintf(`{"version":%q,"commit":%q,"protocol":1}`, tc.tag, tc.wantCom)), nil
					case line == "version":
						return []byte("h8c " + tc.tag + "\ncommit " + tc.wantCom + "\n"), nil
					case line == "setup --refresh --json" && !tc.legacyCLI:
						return []byte(`{"changed":false,"clients":[]}`), nil
					default:
						return []byte("unsupported: " + line), fmt.Errorf("exit 1")
					}
				},
			}
			if tc.withOnHook {
				opts.OnH8CInstalled = func(p string) { callbackPath = p }
			}
			mgr := NewManager(opts)
			if res, err := mgr.Install(t.Context(), InstallRequest{Target: "h8c"}); err != nil || !res.OK || len(res.Results) != 1 || !res.Results[0].Changed || (tc.withOnHook && callbackPath != h8cPath) {
				t.Fatalf("Install h8c res=%+v err=%v cb=%q", res, err, callbackPath)
			}
			if st, err := mgr.Status(t.Context(), false, false); err != nil || st.Components["h8c"].CurrentVersion != tc.tag || st.Components["h8c"].Commit != tc.wantCom {
				t.Fatalf("h8c status = %+v err=%v", st.Components["h8c"], err)
			}
			joined := strings.Join(calls, "|")
			if strings.Contains(joined, "setup --refresh --json") == tc.withOnHook || !strings.Contains(joined, "version --json") || (tc.legacyCLI && !strings.Contains(joined, "|version")) {
				t.Fatalf("unexpected h8c calls (withOnHook=%v): %v", tc.withOnHook, calls)
			}
		})
	}
}
