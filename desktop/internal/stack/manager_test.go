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
	"net/url"
	"os"
	"path/filepath"
	"sort"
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
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(payload))}); err != nil {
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

type mockReleaseEntry struct {
	tag, assetName string
	payload        []byte
	extraAssets    map[string][]byte
	badSHA         *atomic.Bool
}

type mockReleaseServer struct {
	srv     *httptest.Server
	mu      sync.RWMutex
	entries map[string]mockReleaseEntry
	hits    map[string]*atomic.Int32
}

func newMockReleaseServer(t *testing.T, extra http.HandlerFunc) *mockReleaseServer {
	t.Helper()
	m := &mockReleaseServer{entries: map[string]mockReleaseEntry{}, hits: map[string]*atomic.Int32{}}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if repo, ok := strings.CutPrefix(r.URL.Path, "/repos/"); ok {
			var matchRepo string
			if base, isLatest := strings.CutSuffix(repo, "/releases/latest"); isLatest {
				matchRepo = base
			} else if base, _, isTag := strings.Cut(repo, "/releases/tags/"); isTag {
				matchRepo = base
			}
			if matchRepo != "" {
				m.mu.RLock()
				e, found := m.entries[matchRepo]
				counter := m.hits[matchRepo]
				m.mu.RUnlock()
				if found {
					if counter != nil {
						counter.Add(1)
					}
					var assets []map[string]string
					if e.assetName != "" || len(e.extraAssets) > 0 {
						assets = append(assets, map[string]string{"name": "checksums.txt", "browser_download_url": m.srv.URL + "/dl/" + matchRepo + "/checksums.txt"})
					}
					if e.assetName != "" {
						assets = append(assets, map[string]string{"name": e.assetName, "browser_download_url": m.srv.URL + "/dl/" + matchRepo + "/" + e.assetName})
					}
					extraNames := make([]string, 0, len(e.extraAssets))
					for name := range e.extraAssets {
						extraNames = append(extraNames, name)
					}
					sort.Strings(extraNames)
					for _, name := range extraNames {
						assets = append(assets, map[string]string{"name": name, "browser_download_url": m.srv.URL + "/dl/" + matchRepo + "/" + name})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"tag_name": e.tag, "assets": assets})
					return
				}
			}
		}
		if rest, ok := strings.CutPrefix(r.URL.Path, "/dl/"); ok {
			if idx := strings.LastIndex(rest, "/"); idx > 0 {
				repo, file := rest[:idx], rest[idx+1:]
				m.mu.RLock()
				e, found := m.entries[repo]
				m.mu.RUnlock()
				if found && file == "checksums.txt" {
					bad := e.badSHA != nil && e.badSHA.Load()
					writeLine := func(name string, data []byte) {
						sum := sha256Hex(data)
						if bad {
							sum = strings.Repeat("0", 64)
						}
						_, _ = fmt.Fprintf(w, "%s  %s\n", sum, name)
					}
					if e.assetName != "" {
						writeLine(e.assetName, e.payload)
					}
					extraNames := make([]string, 0, len(e.extraAssets))
					for name := range e.extraAssets {
						extraNames = append(extraNames, name)
					}
					sort.Strings(extraNames)
					for _, name := range extraNames {
						writeLine(name, e.extraAssets[name])
					}
					return
				}
				if found && file == e.assetName {
					_, _ = w.Write(e.payload)
					return
				}
				if found {
					if data, ok := e.extraAssets[file]; ok {
						_, _ = w.Write(data)
						return
					}
				}
			}
		}
		if extra != nil {
			extra(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockReleaseServer) setRelease(repo string, e mockReleaseEntry) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries[repo] = e
	if m.hits[repo] == nil {
		m.hits[repo] = &atomic.Int32{}
	}
}

func (m *mockReleaseServer) hitCount(repo string) int32 {
	m.mu.RLock()
	c := m.hits[repo]
	m.mu.RUnlock()
	if c == nil {
		return 0
	}
	return c.Load()
}

func testResolvePaths(home string, overrides map[string]string) config.Paths {
	return config.ResolveWithOS(func(k string) string { return overrides[k] }, home, "darwin")
}

func TestSemVerCodeSignAndWebChatListenParsing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		cur, lat string
		want     bool
	}{
		{"devel", "v0.1.0", true}, {"", "v0.1.0", true}, {"v0.1.0", "v0.2.0", true},
		{"v0.2.1-rc.2", "v0.2.1", true}, {"v0.2.1", "v0.2.1", false}, {"v0.3.0", "v0.2.9", false}, {"v0.1.0", "", false},
	} {
		if got := UpdateAvailable(tc.cur, tc.lat); got != tc.want {
			t.Fatalf("UpdateAvailable(%q, %q) = %v, want %v", tc.cur, tc.lat, got, tc.want)
		}
	}

	cs := ParseCodeSignOutput("Executable=/tmp/h8s\nIdentifier=io.github.hebi8.h8s\nAuthority=Developer ID Application: Example Corp (TEAM123456)\nTeamIdentifier=TEAM123456\n")
	if !cs.Signed || cs.AdHoc || cs.TeamID != "TEAM123456" || !strings.HasPrefix(cs.Authority, "Developer ID Application:") {
		t.Fatalf("unexpected Developer ID parse: %+v", cs)
	}
	csAdHoc := ParseCodeSignOutput("Identifier=io.github.hebi8.h8s\nSignature=adhoc\nTeamIdentifier=not set\n")
	if !csAdHoc.Signed || !csAdHoc.AdHoc || csAdHoc.TeamID != "" {
		t.Fatalf("unexpected ad-hoc parse: %+v", csAdHoc)
	}
	if v1, c1 := ParseCLIVersionOutput(`{"version":"v0.2.1","commit":"dc7ac9f9abb2"}`); v1 != "v0.2.1" || c1 != "dc7ac9f9abb2" {
		t.Fatalf("JSON version parse = %q %q", v1, c1)
	}
	if v2, c2 := ParseCLIVersionOutput("h8c v0.2.4\ncommit 3ab470beeb44\nprotocol 1\n"); v2 != "v0.2.4" || c2 != "3ab470beeb44" {
		t.Fatalf("text version parse = %q %q", v2, c2)
	}
	for _, tc := range []struct{ raw, want string }{
		{"", "127.0.0.1:17890"},
		{"not-a-url", "127.0.0.1:17890"},
		{"http://example.com:9999", "127.0.0.1:17890"},
		{"http://127.0.0.1", "127.0.0.1:17890"},
		{"http://localhost", "localhost:17890"},
		{"http://[::1]", "[::1]:17890"},
		{"http://127.0.0.1:0", "127.0.0.1:17890"},
		{"http://127.0.0.1:70000", "127.0.0.1:17890"},
		{"http://127.0.0.1:18999", "127.0.0.1:18999"},
		{"http://localhost:19001", "localhost:19001"},
		{"http://[::1]:19002", "[::1]:19002"},
	} {
		if got := webChatListenAddr(tc.raw); got != tc.want {
			t.Fatalf("webChatListenAddr(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestStackInstallH8SPreservesDevIDAndRunsInit(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	binDir := filepath.Join(home, ".local", "bin")
	paths := testResolvePaths(home, map[string]string{
		"H8S_CONFIG_DIR": filepath.Join(home, "h8s-cfg"),
		"H8S_DATA_DIR":   filepath.Join(home, "h8s-data"),
		"H8S_CACHE_DIR":  filepath.Join(home, "h8s-cache"),
		"H8S_BIN":        filepath.Join(binDir, "h8s"),
	})

	var serveBadChecksum atomic.Bool
	rs := newMockReleaseServer(t, nil)
	rs.setRelease(RepoH8S, mockReleaseEntry{
		tag: "v0.2.2", assetName: "h8s_v0.2.2_darwin_arm64.tar.gz",
		payload: buildTarGz(t, "h8s", []byte("#!/bin/sh\necho h8s v0.2.2\n")),
		badSHA:  &serveBadChecksum,
	})

	var initCalled atomic.Bool
	runner := func(_ context.Context, _ []string, name string, args ...string) ([]byte, error) {
		switch {
		case name == "codesign" && len(args) >= 1 && args[0] == "-dvvv":
			return []byte("Identifier=io.github.hebi8.h8s\nAuthority=Developer ID Application: Example Corp (TEAM123456)\nTeamIdentifier=TEAM123456\n"), nil
		case name == "codesign" && len(args) >= 1 && args[0] == "--verify":
			return []byte("valid on disk"), nil
		case name == "codesign" && len(args) >= 2 && args[1] == "--sign":
			return nil, fmt.Errorf("unexpected re-sign of Developer ID binary: %s %v", name, args)
		case strings.HasSuffix(name, "/h8s") && len(args) == 1 && args[0] == "init":
			initCalled.Store(true)
			if err := os.MkdirAll(paths.H8SConfigDir, 0o700); err != nil {
				return nil, err
			}
			return []byte("initialized"), os.WriteFile(paths.H8SConfigFile(), []byte(`{"profile":"companion"}`), 0o600)
		case strings.HasSuffix(name, "/h8s") && len(args) >= 1 && args[0] == "version":
			return []byte(`{"version":"v0.2.2","commit":"abc123456789"}`), nil
		default:
			return nil, fmt.Errorf("unexpected cmd: %s %v", name, args)
		}
	}

	now := time.Unix(1_766_000_000, 0)
	var callbackBin string
	mgr := NewManager(Options{
		Paths: paths, HomeDir: home, BinDir: binDir,
		LaunchAgentDir: filepath.Join(home, "LaunchAgents"), LogsDir: filepath.Join(home, "Logs"),
		GOOS: "darwin", GOARCH: "arm64", APIBaseURL: rs.srv.URL, HTTPClient: rs.srv.Client(),
		Runner: runner, Now: func() time.Time { return now },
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
	if err != nil || !res.OK || len(res.Results) != 1 || !res.Results[0].Changed || !res.Results[0].Initialized {
		t.Fatalf("unexpected install result: %+v err=%v", res, err)
	}
	if !initCalled.Load() || callbackBin != filepath.Join(binDir, "h8s") {
		t.Fatalf("initCalled=%v callbackBin=%q", initCalled.Load(), callbackBin)
	}
	if res.Results[0].CodeSign == nil || res.Results[0].CodeSign.AdHoc || res.Results[0].CodeSign.TeamID != "TEAM123456" {
		t.Fatalf("expected preserved Developer ID summary, got %+v", res.Results[0].CodeSign)
	}

	hitsBefore := rs.hitCount(RepoH8S)
	st1, err := mgr.Status(t.Context(), true, false)
	if err != nil || rs.hitCount(RepoH8S) != hitsBefore || !st1.Components["h8s"].Installed || st1.Components["h8s"].UpdateAvailable {
		t.Fatalf("unexpected cached status: %+v hits=%d->%d err=%v", st1.Components["h8s"], hitsBefore, rs.hitCount(RepoH8S), err)
	}
	_, _ = mgr.Status(t.Context(), true, true)
	if rs.hitCount(RepoH8S) < hitsBefore+1 {
		t.Fatalf("expected force=true to bypass cache, hits=%d", rs.hitCount(RepoH8S))
	}
}

func TestStackInstallH8CAndWebChatServices(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	binDir := filepath.Join(home, ".local", "bin")
	laDir := filepath.Join(home, "Library", "LaunchAgents")
	if err := os.MkdirAll(laDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stalePlist := filepath.Join(laDir, "io.github.hebi8.h8c.plist")
	_ = os.WriteFile(stalePlist, []byte("<plist>/Users/alice/old/.local/bin/h8c</plist>"), 0o644)

	var healthUp atomic.Bool
	rs := newMockReleaseServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			if healthUp.Load() {
				_, _ = w.Write([]byte(`{"ok":true,"service":"h8c-webchat"}`))
				return
			}
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		http.NotFound(w, r)
	})
	rs.setRelease(RepoH8C, mockReleaseEntry{tag: "v0.2.5", assetName: "h8c_v0.2.5_darwin_arm64.tar.gz", payload: buildTarGz(t, "h8c", []byte("#!/bin/sh\necho h8c v0.2.5\n"))})
	rs.setRelease(RepoWebChat, mockReleaseEntry{tag: "v0.3.0", assetName: "h8c-webchat_v0.3.0_darwin_arm64.tar.gz", payload: buildTarGz(t, "h8c-webchat", []byte("#!/bin/sh\necho h8c-webchat v0.3.0\n"))})

	u, err := url.Parse(rs.srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	signedTargets := map[string]bool{}
	runner := func(_ context.Context, _ []string, name string, args ...string) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case name == "codesign" && len(args) >= 2 && args[0] == "-dvvv":
			if signedTargets[args[1]] {
				return []byte("Identifier=io.github.hebi8.test\nSignature=adhoc\n"), nil
			}
			return []byte("code object is not signed at all"), fmt.Errorf("exit 1")
		case name == "codesign" && len(args) >= 2 && args[1] == "--sign":
			signedTargets[args[len(args)-1]] = true
			return nil, nil
		case name == "codesign":
			return []byte("valid"), nil
		case name == "launchctl":
			return nil, nil
		case strings.HasSuffix(name, "/h8c"):
			return []byte("h8c v0.2.5\ncommit deadbeef1234\n"), nil
		case strings.HasSuffix(name, "/h8c-webchat"):
			return []byte(`{"version":"v0.3.0","commit":"cafe12345678"}`), nil
		default:
			return nil, fmt.Errorf("unexpected cmd: %s %v", name, args)
		}
	}

	paths := testResolvePaths(home, map[string]string{
		"H8C_BIN": filepath.Join(binDir, "h8c"), "H8C_WEBCHAT_BIN": filepath.Join(binDir, "h8c-webchat"), "H8C_WEBCHAT_URL": rs.srv.URL,
	})
	mgr := NewManager(Options{
		Paths: paths, HomeDir: home, BinDir: binDir, LaunchAgentDir: laDir, LogsDir: filepath.Join(home, "Library", "Logs"),
		GOOS: "darwin", GOARCH: "arm64", APIBaseURL: rs.srv.URL, HTTPClient: rs.srv.Client(),
		Runner: runner, GetUID: func() int { return 501 }, Getenv: func(string) string { return "" },
	})

	if _, err := mgr.Install(t.Context(), InstallRequest{Target: "h8c"}); err != nil {
		t.Fatalf("Install h8c: %v", err)
	}
	if rawPlist, err := os.ReadFile(stalePlist); err != nil || strings.Contains(string(rawPlist), "/Users/alice/old") || strings.Contains(string(rawPlist), "--wake-cli") {
		t.Fatalf("unexpected h8c plist: %s err=%v", rawPlist, err)
	}

	resWC, err := mgr.Install(t.Context(), InstallRequest{Target: "webchat"})
	if err != nil || !resWC.OK || len(resWC.Results) != 1 || !resWC.Results[0].ServiceStarted {
		t.Fatalf("Install webchat: res=%+v err=%v", resWC, err)
	}
	wcPlistPath := filepath.Join(laDir, "io.github.hebi8.h8c-webchat.plist")
	if wcPlist, err := os.ReadFile(wcPlistPath); err != nil || !strings.Contains(string(wcPlist), "h8c-webchat") || !strings.Contains(string(wcPlist), u.Host) {
		t.Fatalf("unexpected webchat plist (want host %q): %s err=%v", u.Host, wcPlist, err)
	}

	healthUp.Store(false)
	if st, err := mgr.Status(t.Context(), false, false); err != nil || !st.Components["webchat"].Installed || st.Components["webchat"].ServiceRunning == nil || *st.Components["webchat"].ServiceRunning {
		t.Fatalf("expected webchat installed & stopped, got %+v err=%v", st.Components["webchat"], err)
	}
	healthUp.Store(true)
	if st, err := mgr.Status(t.Context(), false, false); err != nil || st.Components["webchat"].ServiceRunning == nil || !*st.Components["webchat"].ServiceRunning {
		t.Fatalf("expected webchat running=true, got %+v err=%v", st.Components["webchat"], err)
	}

	mgr.pathsMu.Lock()
	mgr.paths.WebChatURL = ""
	mgr.pathsMu.Unlock()
	if res, err := mgr.Install(t.Context(), InstallRequest{Target: "webchat", Action: "start_service"}); err != nil || !res.Results[0].ServiceStarted {
		t.Fatalf("webchat start_service failed: %+v err=%v", res, err)
	}
	if wcFallback, err := os.ReadFile(wcPlistPath); err != nil || !strings.Contains(string(wcFallback), defaultWebChatListen) {
		t.Fatalf("expected fallback %q in plist: %s err=%v", defaultWebChatListen, wcFallback, err)
	}
}

func TestStackAppSelfUpdateTeamIDGuardAndAtomicSwap(t *testing.T) {
	t.Parallel()
	targetApp := filepath.Join(t.TempDir(), "Applications", "Spine.app")
	if err := os.MkdirAll(filepath.Join(targetApp, "Contents", "MacOS"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(targetApp, "Contents", "MacOS", "Spine"), []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	rs := newMockReleaseServer(t, nil)
	rs.setRelease(RepoApp, mockReleaseEntry{tag: "v0.3.0", assetName: "Spine-v0.3.0-darwin-arm64.zip", payload: []byte("fake-zip-payload-v0.3.0")})

	var mu sync.Mutex
	stagedTeam := "WRONGTEAM9"
	var onAppCalled string
	runner := func(_ context.Context, _ []string, name string, args ...string) ([]byte, error) {
		mu.Lock()
		team := stagedTeam
		mu.Unlock()
		if name == "ditto" && len(args) >= 4 && args[0] == "-x" && args[1] == "-k" {
			stagedExe := filepath.Join(args[len(args)-1], "Spine.app", "Contents", "MacOS", "Spine")
			if err := os.MkdirAll(filepath.Dir(stagedExe), 0o755); err != nil {
				return nil, err
			}
			return nil, os.WriteFile(stagedExe, []byte("new-binary-v0.3.0"), 0o755)
		}
		if name == "codesign" && args[0] == "--verify" {
			return []byte("valid on disk"), nil
		}
		if name == "codesign" && args[0] == "-dvvv" {
			if args[1] == targetApp {
				return []byte("Identifier=com.hebi8.spine-client\nAuthority=Developer ID Application: Example Corp (TEAM123456)\nTeamIdentifier=TEAM123456\n"), nil
			}
			return []byte(fmt.Sprintf("Identifier=com.hebi8.spine-client\nAuthority=Developer ID Application: Other (%s)\nTeamIdentifier=%s\n", team, team)), nil
		}
		return nil, fmt.Errorf("unexpected cmd: %s %v", name, args)
	}

	mgr := NewManager(Options{
		HomeDir: t.TempDir(), AppBundlePath: targetApp, ExecutablePath: filepath.Join(targetApp, "Contents", "MacOS", "Spine"),
		GOOS: "darwin", GOARCH: "arm64", APIBaseURL: rs.srv.URL, HTTPClient: rs.srv.Client(), Runner: runner,
		BuildInfo:      func() buildinfo.Info { return buildinfo.Info{Version: "v0.2.0", Commit: "000000000000"} },
		Getenv:         func(string) string { return "" },
		OnAppInstalled: func(appPath string) { onAppCalled = appPath },
	})

	if _, err := mgr.Install(t.Context(), InstallRequest{Target: "app"}); err == nil || !strings.Contains(err.Error(), "TeamIdentifier") {
		t.Fatalf("expected TeamIdentifier mismatch error, got %v", err)
	}
	if rawOld, _ := os.ReadFile(filepath.Join(targetApp, "Contents", "MacOS", "Spine")); string(rawOld) != "old-binary" {
		t.Fatalf("existing Spine.app was modified on failed team check: %q", rawOld)
	}

	mu.Lock()
	stagedTeam = "TEAM123456"
	mu.Unlock()
	res, err := mgr.Install(t.Context(), InstallRequest{Target: "app"})
	if err != nil || !res.OK || !res.RelaunchScheduled || onAppCalled != targetApp {
		t.Fatalf("unexpected app install result: %+v onAppCalled=%q err=%v", res, onAppCalled, err)
	}
	if rawNew, _ := os.ReadFile(filepath.Join(targetApp, "Contents", "MacOS", "Spine")); string(rawNew) != "new-binary-v0.3.0" {
		t.Fatalf("swapped Spine.app contents = %q, want new-binary-v0.3.0", rawNew)
	}
}

func TestStackInstallAllSkipsUninstalledOptionals(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	binDir := filepath.Join(home, ".local", "bin")
	h8sCfgDir := filepath.Join(home, "h8s-cfg")
	_ = os.MkdirAll(binDir, 0o755)
	_ = os.MkdirAll(h8sCfgDir, 0o700)
	h8sPath := filepath.Join(binDir, "h8s")
	_ = os.WriteFile(h8sPath, []byte("#!/bin/sh\n"), 0o755)
	_ = os.WriteFile(filepath.Join(h8sCfgDir, "config.json"), []byte(`{}`), 0o600)

	rs := newMockReleaseServer(t, nil)
	rs.setRelease(RepoH8S, mockReleaseEntry{tag: "v0.3.0"})
	rs.setRelease(RepoH8C, mockReleaseEntry{tag: "v0.3.0"})
	rs.setRelease(RepoWebChat, mockReleaseEntry{tag: "v0.3.0"})

	mgr := NewManager(Options{
		Paths: testResolvePaths(home, map[string]string{
			"H8S_CONFIG_DIR": h8sCfgDir, "H8S_BIN": h8sPath,
			"H8C_BIN": filepath.Join(binDir, "h8c"), "H8C_WEBCHAT_BIN": filepath.Join(binDir, "h8c-webchat"),
		}),
		HomeDir: home, BinDir: binDir, LaunchAgentDir: filepath.Join(home, "LaunchAgents"), LogsDir: filepath.Join(home, "Logs"),
		GOOS: "darwin", GOARCH: "arm64", APIBaseURL: rs.srv.URL, HTTPClient: rs.srv.Client(),
		BuildInfo: func() buildinfo.Info { return buildinfo.Info{Version: "v0.3.0", Commit: "aaa"} },
		Getenv:    func(string) string { return "" },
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
	if rs.hitCount(RepoH8C) != 0 || rs.hitCount(RepoWebChat) != 0 {
		t.Fatalf("target=all must not touch uninstalled h8c/webchat, hits h8c=%d wc=%d", rs.hitCount(RepoH8C), rs.hitCount(RepoWebChat))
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
	_ = os.MkdirAll(binDir, 0o755)
	h8sPath := filepath.Join(binDir, "h8s")
	_ = os.WriteFile(h8sPath, []byte("#!/bin/sh\n"), 0o755)
	h8sCfgDir := filepath.Join(home, "h8s-cfg")

	var httpHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		httpHits.Add(1)
		http.Error(w, "offline", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	var initCalled atomic.Bool
	mgr := NewManager(Options{
		Paths:   testResolvePaths(home, map[string]string{"H8S_CONFIG_DIR": h8sCfgDir, "H8S_BIN": h8sPath}),
		HomeDir: home, BinDir: binDir, GOOS: "darwin", GOARCH: "arm64", APIBaseURL: srv.URL, HTTPClient: srv.Client(),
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
	if err != nil || !res.OK || !initCalled.Load() || !mgr.IsH8SInitialized() || httpHits.Load() != 0 {
		t.Fatalf("unexpected init result=%+v initCalled=%v initialized=%v httpHits=%d err=%v", res, initCalled.Load(), mgr.IsH8SInitialized(), httpHits.Load(), err)
	}
}

func TestStackInstallBundledH8SUpToDateKeepsExistingPath(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	binDir := filepath.Join(home, ".local", "bin")
	bundledH8S := filepath.Join(home, "Applications", "Spine.app", "Contents", "Resources", "bin", "h8s")
	h8sCfgDir := filepath.Join(home, "h8s-cfg")
	_ = os.MkdirAll(filepath.Dir(bundledH8S), 0o755)
	_ = os.MkdirAll(h8sCfgDir, 0o700)
	_ = os.WriteFile(bundledH8S, []byte("bundled-h8s-v0.3.0"), 0o755)
	_ = os.WriteFile(filepath.Join(h8sCfgDir, "config.json"), []byte(`{"profile":"companion"}`), 0o600)

	rs := newMockReleaseServer(t, nil)
	rs.setRelease(RepoH8S, mockReleaseEntry{tag: "v0.3.0"})

	var callbackPath string
	mgr := NewManager(Options{
		Paths:   testResolvePaths(home, map[string]string{"H8S_CONFIG_DIR": h8sCfgDir, "H8S_BIN": bundledH8S}),
		HomeDir: home, BinDir: binDir, GOOS: "darwin", GOARCH: "arm64", APIBaseURL: rs.srv.URL, HTTPClient: rs.srv.Client(),
		Getenv: func(string) string { return "" }, OnH8SInstalled: func(p string) { callbackPath = p },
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

	res, err := mgr.Install(t.Context(), InstallRequest{Target: "h8s"})
	if err != nil || len(res.Results) != 1 || res.Results[0].Changed || res.Results[0].Path != bundledH8S || callbackPath != bundledH8S || mgr.getPaths().H8SBin != bundledH8S {
		t.Fatalf("expected unchanged bundled path %q, got res=%+v cb=%q err=%v", bundledH8S, res.Results, callbackPath, err)
	}
	if _, err := os.Stat(filepath.Join(binDir, "h8s")); !os.IsNotExist(err) {
		t.Fatalf("unexpected standalone bin created when download skipped: %v", err)
	}

	rs.setRelease(RepoH8S, mockReleaseEntry{tag: "v0.3.1", assetName: "h8s_v0.3.1_darwin_arm64.tar.gz", payload: buildTarGz(t, "h8s", []byte("standalone-h8s-v0.3.1"))})
	resUp, err := mgr.Install(t.Context(), InstallRequest{Target: "h8s", Force: true})
	wantStandalone := filepath.Join(binDir, "h8s")
	if err != nil || len(resUp.Results) != 1 || !resUp.Results[0].Changed || resUp.Results[0].Path != wantStandalone || callbackPath != wantStandalone || mgr.getPaths().H8SBin != wantStandalone {
		t.Fatalf("expected standalone install path %q, got res=%+v cb=%q err=%v", wantStandalone, resUp.Results, callbackPath, err)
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
			rs := newMockReleaseServer(t, nil)
			rs.setRelease(RepoH8C, mockReleaseEntry{tag: tc.tag, assetName: fmt.Sprintf("h8c_%s_linux_amd64.tar.gz", tc.tag), payload: buildTarGz(t, "h8c", []byte("#!/bin/sh\n"))})

			var calls []string
			callbackPath := ""
			opts := Options{
				Paths: config.Paths{H8CBin: h8cPath}, HomeDir: home, BinDir: binDir, GOOS: "linux", GOARCH: "amd64",
				APIBaseURL: rs.srv.URL, HTTPClient: rs.srv.Client(), Getenv: func(string) string { return "" },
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

func TestStackStatusWebChatOptionASafariHostUpdate(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	binDir := filepath.Join(home, ".local", "bin")
	wcBin := filepath.Join(binDir, "h8c-webchat")
	wcAppPath := filepath.Join(home, "Applications", "H8CWebChat.app")
	_ = os.MkdirAll(binDir, 0o755)
	_ = os.WriteFile(wcBin, []byte("#!/bin/sh\n"), 0o755)

	rs := newMockReleaseServer(t, nil)
	rs.setRelease(RepoApp, mockReleaseEntry{tag: "v0.3.2"})
	rs.setRelease(RepoH8C, mockReleaseEntry{tag: "v0.2.5"})
	rs.setRelease(RepoWebChat, mockReleaseEntry{
		tag: "v0.2.0", assetName: "h8c-webchat_v0.2.0_darwin_arm64.tar.gz", payload: []byte("cli"),
	})

	newMgr := func(goos string) *Manager {
		return NewManager(Options{
			Paths:         testResolvePaths(home, map[string]string{"H8C_WEBCHAT_BIN": wcBin}),
			HomeDir:       home,
			BinDir:        binDir,
			AppBundlePath: filepath.Join(home, "Applications", "Spine.app"),
			GOOS:          goos,
			GOARCH:        "arm64",
			APIBaseURL:    rs.srv.URL,
			HTTPClient:    rs.srv.Client(),
			BuildInfo:     func() buildinfo.Info { return buildinfo.Info{Version: "v0.3.2", Commit: "aaa"} },
			Getenv:        func(string) string { return "" },
			Runner: func(_ context.Context, _ []string, name string, args ...string) ([]byte, error) {
				if name == wcBin {
					return []byte(`{"version":"v0.2.0","commit":"cafe12345678"}`), nil
				}
				if name == "codesign" {
					return []byte("Identifier=io.github.hebi8.h8c-webchat\nSignature=adhoc\n"), nil
				}
				return nil, fmt.Errorf("unexpected cmd: %s %v", name, args)
			},
		})
	}

	mgr := newMgr("darwin")

	// 1. CLI-only release (no H8CWebChat-*.zip): CLI at v0.2.0 stays up-to-date.
	stCLIOnly, err := mgr.Status(t.Context(), true, true)
	if err != nil || stCLIOnly.Components["webchat"].UpdateAvailable || stCLIOnly.Components["webchat"].LatestVersion != "v0.2.0" {
		t.Fatalf("CLI-only release must not flag update_available: %+v err=%v", stCLIOnly.Components["webchat"], err)
	}

	// 2. Release publishes H8CWebChat-v0.2.0-darwin-arm64.zip while H8CWebChat.app is missing -> UpdateAvailable=true.
	rs.setRelease(RepoWebChat, mockReleaseEntry{
		tag: "v0.2.0", assetName: "h8c-webchat_v0.2.0_darwin_arm64.tar.gz", payload: []byte("cli"),
		extraAssets: map[string][]byte{"H8CWebChat-v0.2.0-darwin-arm64.zip": []byte("zip")},
	})
	stMissing, err := mgr.Status(t.Context(), true, true)
	if err != nil || !stMissing.Components["webchat"].UpdateAvailable || stMissing.Components["webchat"].LatestVersion != "v0.2.0" {
		t.Fatalf("expected UpdateAvailable=true when CLI is current but H8CWebChat.app is missing: %+v err=%v", stMissing.Components["webchat"], err)
	}

	// Local check=0 refresh re-evaluates fresh in-memory cache with zero extra HTTP hits.
	hitsBefore := rs.hitCount(RepoWebChat)
	stLocalMissing, err := mgr.Status(t.Context(), false, false)
	if err != nil || rs.hitCount(RepoWebChat) != hitsBefore || !stLocalMissing.Components["webchat"].UpdateAvailable {
		t.Fatalf("local check=0 should keep UpdateAvailable=true while H8CWebChat.app is missing: %+v hits=%d->%d err=%v", stLocalMissing.Components["webchat"], hitsBefore, rs.hitCount(RepoWebChat), err)
	}

	// 3. Pre-release H8CReleaseVersion=v0.2.0-rc.1 behind v0.2.0 -> UpdateAvailable=true.
	writeMockWebChatApp(t, wcAppPath, "v0.2.0-rc.1", "0.2.0")
	stPre, err := mgr.Status(t.Context(), false, false)
	if err != nil || !stPre.Components["webchat"].UpdateAvailable {
		t.Fatalf("expected UpdateAvailable=true for lagging pre-release H8CWebChat.app: %+v err=%v", stPre.Components["webchat"], err)
	}

	// 4. Once H8CWebChat.app matches v0.2.0, local check=0 clears UpdateAvailable=false with zero extra HTTP hits.
	writeMockWebChatApp(t, wcAppPath, "v0.2.0", "0.2.0")
	stCurrent, err := mgr.Status(t.Context(), false, false)
	if err != nil || rs.hitCount(RepoWebChat) != hitsBefore || stCurrent.Components["webchat"].UpdateAvailable || stCurrent.Components["webchat"].LatestVersion != "v0.2.0" {
		t.Fatalf("expected UpdateAvailable=false once H8CWebChat.app is current: %+v hits=%d->%d err=%v", stCurrent.Components["webchat"], hitsBefore, rs.hitCount(RepoWebChat), err)
	}

	// 5. Linux never flags macOS H8CWebChat.app as an update.
	_ = os.RemoveAll(wcAppPath)
	stLinux, err := newMgr("linux").Status(t.Context(), true, true)
	if err != nil || stLinux.Components["webchat"].UpdateAvailable {
		t.Fatalf("linux must not flag H8CWebChat.app update: %+v err=%v", stLinux.Components["webchat"], err)
	}
}
