package daemon

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-spine/desktop/internal/config"
	"github.com/Hebi8/hebi8-spine/desktop/internal/spine"
	"github.com/Hebi8/hebi8-spine/desktop/internal/stack"
	"github.com/Hebi8/hebi8-spine/desktop/internal/testutil"
)

func doJSON(t *testing.T, client *http.Client, method, url, bearer, origin, hostOverride string, body any) (*http.Response, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if hostOverride != "" {
		req.Host = hostOverride
	}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	out, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res, out
}

func newTestPaths(t *testing.T, extra map[string]string) config.Paths {
	t.Helper()
	home := t.TempDir()
	env := map[string]string{
		"SPINE_DESKTOP_CONFIG_DIR": filepath.Join(home, "cfg"),
		"SPINE_DESKTOP_DATA_DIR":   filepath.Join(home, "data"),
		"H8S_CONFIG_DIR":           filepath.Join(home, "h8s-cfg"),
		"H8S_DATA_DIR":             filepath.Join(home, "h8s-data"),
		"H8S_CACHE_DIR":            filepath.Join(home, "h8s-cache"),
		"H8C_WEBCHAT_BIN":          filepath.Join(home, "missing-webchat"),
	}
	for k, v := range extra {
		env[k] = v
	}
	return config.ResolveWith(func(k string) string { return env[k] }, home)
}

func newIsolatedTestStack(t *testing.T, paths config.Paths, httpClient *http.Client) *stack.Manager {
	t.Helper()
	root := t.TempDir()
	return stack.NewManager(stack.Options{
		Paths:          paths,
		HomeDir:        root,
		BinDir:         filepath.Join(root, ".local", "bin"),
		LaunchAgentDir: filepath.Join(root, "LaunchAgents"),
		LogsDir:        filepath.Join(root, "Logs"),
		AppBundlePath:  filepath.Join(root, "Applications", "Spine.app"),
		ExecutablePath: filepath.Join(root, "Applications", "Spine.app", "Contents", "MacOS", "Spine"),
		GOOS:           "linux",
		GOARCH:         "amd64",
		HTTPClient:     httpClient,
		Runner: func(context.Context, []string, string, ...string) ([]byte, error) {
			return nil, nil
		},
	})
}

func startTestDaemon(t *testing.T, paths config.Paths, mutate func(*Config, *spine.Bridge)) (string, string, *http.Client) {
	t.Helper()
	tok, err := config.EnsureToken(paths.TokenFile)
	if err != nil {
		t.Fatal(err)
	}
	bridge := spine.NewBridge(paths)
	t.Cleanup(func() { bridge.Close() })
	cfg := Config{ListenAddr: "127.0.0.1:0", Paths: paths, Bridge: bridge, PairingToken: tok, DisableAutoBootstrap: true}
	if mutate != nil {
		mutate(&cfg, bridge)
	}
	if cfg.Stack == nil {
		cfg.Stack = newIsolatedTestStack(t, paths, cfg.HTTPClient)
	}
	ctx, cancel := context.WithCancel(t.Context())
	srv, err := NewServer(cfg)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	base, errCh, err := srv.Start(ctx)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); <-errCh })
	return base, tok, &http.Client{Timeout: 5 * time.Second}
}

func TestLoopbackSecurityAuthAccountsAndRetiredRoutes(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{"0.0.0.0:17880", "[::]:17880", "[::1]:17880", "192.168.1.2:17880", "127.0.0.1:", "127.0.0.1:abc", "127.0.0.1:65536"} {
		if _, err := VerifyLoopbackListen(bad); err == nil {
			t.Fatalf("expected invalid listen address %q to be rejected", bad)
		}
	}
	if got, err := VerifyLoopbackListen(""); err != nil || got != "127.0.0.1:17880" {
		t.Fatalf("default listen = %q err=%v", got, err)
	}

	ctx := t.Context()
	paths := newTestPaths(t, nil)
	base, tok, client := startTestDaemon(t, paths, nil)

	// Security checks: evil origin & DNS rebinding blocked; health reports spine-desktop with version/commit.
	resHealth, bodyHealth := doJSON(t, client, "GET", base+"/api/v1/health", "", "", "", nil)
	if resHealth.StatusCode != http.StatusOK || !bytes.Contains(bodyHealth, []byte(`"spine-desktop"`)) || !bytes.Contains(bodyHealth, []byte(`"version"`)) || !bytes.Contains(bodyHealth, []byte(`"commit"`)) {
		t.Fatalf("unexpected health: %d %s", resHealth.StatusCode, bodyHealth)
	}
	if res, _ := doJSON(t, client, "GET", base+"/api/v1/accounts", tok, "https://evil.example", "", nil); res.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on evil Origin, got %d", res.StatusCode)
	}
	if res, _ := doJSON(t, client, "GET", base+"/api/v1/health", "", "", "rebind.example:17880", nil); res.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on DNS rebinding Host, got %d", res.StatusCode)
	}

	// Nonce -> session token exchange + replay rejection + WS 1008 on logout.
	resNonce, rawNonce := doJSON(t, client, "POST", base+"/api/v1/auth/nonce", tok, base, "", nil)
	if resNonce.StatusCode != http.StatusOK {
		t.Fatalf("nonce status=%d body=%s", resNonce.StatusCode, rawNonce)
	}
	var nonceResp struct {
		Nonce string `json:"nonce"`
	}
	_ = json.Unmarshal(rawNonce, &nonceResp)

	resEx, rawEx := doJSON(t, client, "POST", base+"/api/v1/auth/exchange", "", base, "", map[string]string{"nonce": nonceResp.Nonce})
	if resEx.StatusCode != http.StatusOK {
		t.Fatalf("exchange status=%d body=%s", resEx.StatusCode, rawEx)
	}
	var exResp struct {
		SessionToken string `json:"session_token"`
	}
	_ = json.Unmarshal(rawEx, &exResp)
	if !strings.HasPrefix(exResp.SessionToken, "sps_") {
		t.Fatalf("unexpected session token: %q", exResp.SessionToken)
	}
	if res, _ := doJSON(t, client, "POST", base+"/api/v1/auth/exchange", "", base, "", map[string]string{"nonce": nonceResp.Nonce}); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on replayed nonce, got %d", res.StatusCode)
	}

	// Retired webchat endpoints MUST return 404.
	for _, retired := range []string{"/api/v1/sessions", "/api/v1/sync/state", "/api/v1/browsers", "/api/v1/subsessions/pending"} {
		res, _ := doJSON(t, client, "GET", base+retired, exResp.SessionToken, base, "", nil)
		if res.StatusCode != http.StatusNotFound {
			t.Fatalf("retired endpoint %s returned %d, want 404", retired, res.StatusCode)
		}
	}

	// Direct h8s config.json accounts CRUD, lens validation, and sibling unknown-field preservation.
	if err := os.MkdirAll(paths.H8SConfigDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.H8SConfigFile(), []byte(`{"profile":"companion","web_accounts":[{"provider":"claude","account_key":"first","future_ext":{"v":1}},{"provider":"chatgpt","account_key":"disc1","label":"Old Disc","discovered":true}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if res, _ := doJSON(t, client, "PUT", base+"/api/v1/accounts", exResp.SessionToken, base, "", spine.WebAccount{
		Provider: "gemini", AccountKey: "bad", Scope: "repo:acme/app", Domain: "life",
	}); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid lens, got %d", res.StatusCode)
	}
	resRename, bodyRename := doJSON(t, client, "PUT", base+"/api/v1/accounts", exResp.SessionToken, base, "", spine.WebAccount{
		Provider: "chatgpt", AccountKey: "disc1", Label: "Renamed Disc", Discovered: true,
	})
	if resRename.StatusCode != http.StatusOK || !bytes.Contains(bodyRename, []byte(`"Renamed Disc"`)) {
		t.Fatalf("PUT rename discovered=%d %s", resRename.StatusCode, bodyRename)
	}
	if cfgRaw, err := os.ReadFile(paths.H8SConfigFile()); err != nil || !bytes.Contains(cfgRaw, []byte(`"Renamed Disc"`)) || !bytes.Contains(cfgRaw, []byte(`"future_ext"`)) {
		t.Fatalf("PUT rename discovered did not persist or dropped sibling field: err=%v raw=%s", err, cfgRaw)
	}
	resPut, bodyPut := doJSON(t, client, "PUT", base+"/api/v1/accounts", exResp.SessionToken, base, "", spine.WebAccount{
		Provider: "gemini", AccountKey: "u1", Label: "Work", Scope: "repo:acme/app", Domain: "work", InjectMode: "auto", CompilePolicy: "compile",
	})
	if resPut.StatusCode != http.StatusOK || !bytes.Contains(bodyPut, []byte(`"u1"`)) {
		t.Fatalf("PUT accounts=%d %s", resPut.StatusCode, bodyPut)
	}
	if cfgRaw, err := os.ReadFile(paths.H8SConfigFile()); err != nil || !bytes.Contains(cfgRaw, []byte(`"future_ext"`)) {
		t.Fatalf("PUT dropped sibling unknown field: err=%v raw=%s", err, cfgRaw)
	}
	resList, bodyList := doJSON(t, client, "GET", base+"/api/v1/accounts", exResp.SessionToken, base, "", nil)
	if resList.StatusCode != http.StatusOK || !bytes.Contains(bodyList, []byte(`"u1"`)) {
		t.Fatalf("GET accounts=%d %s", resList.StatusCode, bodyList)
	}
	resDel, _ := doJSON(t, client, "DELETE", base+"/api/v1/accounts?provider=gemini&account_key=u1", exResp.SessionToken, base, "", nil)
	if resDel.StatusCode != http.StatusOK {
		t.Fatalf("DELETE accounts=%d", resDel.StatusCode)
	}
	if cfgRaw, err := os.ReadFile(paths.H8SConfigFile()); err != nil || !bytes.Contains(cfgRaw, []byte(`"future_ext"`)) {
		t.Fatalf("DELETE dropped sibling unknown field: err=%v raw=%s", err, cfgRaw)
	}

	// Workbench WS auth, heartbeat, and logout 1008 close.
	wsURL := strings.Replace(base, "http://", "ws://", 1) + "/api/v1/ws"
	wbConn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: http.Header{"Origin": []string{base}}})
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	defer wbConn.CloseNow()
	authFrame, _ := json.Marshal(map[string]string{"type": "auth", "token": exResp.SessionToken})
	if err := wbConn.Write(ctx, websocket.MessageText, authFrame); err != nil {
		t.Fatal(err)
	}
	if _, msg, err := wbConn.Read(ctx); err != nil || !bytes.Contains(msg, []byte(`"ready"`)) {
		t.Fatalf("ws ready: %q err=%v", msg, err)
	}
	if err := wbConn.Write(ctx, websocket.MessageText, []byte(`{"type":"heartbeat"}`)); err != nil {
		t.Fatal(err)
	}
	if _, msg, err := wbConn.Read(ctx); err != nil || !bytes.Contains(msg, []byte(`"pong"`)) {
		t.Fatalf("ws pong: %q err=%v", msg, err)
	}
	if res, _ := doJSON(t, client, "POST", base+"/api/v1/auth/logout", exResp.SessionToken, base, "", nil); res.StatusCode != http.StatusOK {
		t.Fatalf("logout=%d", res.StatusCode)
	}
	readCtx, cancelRead := context.WithTimeout(ctx, 2*time.Second)
	_, _, rerr := wbConn.Read(readCtx)
	cancelRead()
	if websocket.CloseStatus(rerr) != websocket.StatusPolicyViolation {
		t.Fatalf("expected 1008 PolicyViolation on logout, got %v", rerr)
	}
	if res, _ := doJSON(t, client, "GET", base+"/api/v1/accounts", exResp.SessionToken, base, "", nil); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 after logout, got %d", res.StatusCode)
	}
}

func TestH8CProxyAndWebChatPluginEndpoints(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var lastMsgQuery string
	h8cMux := http.NewServeMux()
	h8cMux.HandleFunc("GET /v1/status", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":"n1","name":"desk","protocol":1}`))
	})
	h8cMux.HandleFunc("GET /v1/sessions/messages", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		lastMsgQuery = r.URL.RawQuery
		mu.Unlock()
		_, _ = w.Write([]byte(`{"messages":[]}`))
	})
	h8cMux.HandleFunc("POST /v1/sessions/forget", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	sock := testutil.ListenUnixHTTP(t, h8cMux)

	wcHealth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			_, _ = w.Write([]byte(`{"ok":true,"service":"h8c-webchat"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer wcHealth.Close()

	binDir := t.TempDir()
	wcBin := filepath.Join(binDir, "h8c-webchat")
	if err := os.WriteFile(wcBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	paths := newTestPaths(t, map[string]string{
		"H8C_SOCKET":      sock,
		"H8C_WEBCHAT_BIN": wcBin,
		"H8C_WEBCHAT_URL": wcHealth.URL,
	})
	var pluginCalls [][]string
	base, tok, client := startTestDaemon(t, paths, func(c *Config, _ *spine.Bridge) {
		c.HTTPClient = wcHealth.Client()
		c.PluginRunner = func(_ context.Context, name string, args ...string) ([]byte, error) {
			mu.Lock()
			pluginCalls = append(pluginCalls, append([]string{name}, args...))
			mu.Unlock()
			switch {
			case len(args) > 0 && args[0] == "status":
				return []byte(`{"daemon_online":true,"extension_ws_clients":2,"managed_extension_dir":"/tmp/nonexistent-ext"}`), nil
			case len(args) > 0 && args[0] == "pair":
				return []byte(`{"ok":true,"pair_url":"http://127.0.0.1:17890/ext/pair"}`), nil
			case len(args) > 0 && args[0] == "pull":
				return []byte(`{"ok":true,"delivered":2}`), nil
			default:
				return nil, fmt.Errorf("unexpected args: %v", args)
			}
		}
	})

	// H8C proxy check + anchor validation on spine/record.
	if res, _ := doJSON(t, client, "GET", base+"/api/v1/h8c/messages?key=claude:s1&around=5", tok, base, "", nil); res.StatusCode != http.StatusOK {
		t.Fatalf("h8c messages=%d", res.StatusCode)
	}
	mu.Lock()
	if !strings.Contains(lastMsgQuery, "around=5") {
		mu.Unlock()
		t.Fatalf("unexpected h8c query: %q", lastMsgQuery)
	}
	mu.Unlock()
	if res, _ := doJSON(t, client, "POST", base+"/api/v1/spine/record", tok, base, "", map[string]any{
		"action": "note", "fields": map[string]string{"anchor": "webchat://gemini/c1#seq1"},
	}); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on non-h8c anchor, got %d", res.StatusCode)
	}

	// WebChat plugin status + pair + pull + invalid action checks.
	resSt, bodySt := doJSON(t, client, "GET", base+"/api/v1/webchat-plugin/status", tok, base, "", nil)
	if resSt.StatusCode != http.StatusOK || !bytes.Contains(bodySt, []byte(`"installed":true`)) || !bytes.Contains(bodySt, []byte(`"daemon_online":true`)) {
		t.Fatalf("webchat-plugin/status: %d %s", resSt.StatusCode, bodySt)
	}
	resPair, bodyPair := doJSON(t, client, "POST", base+"/api/v1/webchat-plugin/action", tok, base, "", map[string]string{
		"action": "pair", "browser_id": "chrome",
	})
	if resPair.StatusCode != http.StatusOK || !bytes.Contains(bodyPair, []byte(`"pair_url"`)) {
		t.Fatalf("webchat-plugin pair: %d %s", resPair.StatusCode, bodyPair)
	}
	resPull, bodyPull := doJSON(t, client, "POST", base+"/api/v1/webchat-plugin/action", tok, base, "", map[string]string{
		"action": "pull", "provider": "gemini",
	})
	if resPull.StatusCode != http.StatusOK || !bytes.Contains(bodyPull, []byte(`"delivered":2`)) {
		t.Fatalf("webchat-plugin pull: %d %s", resPull.StatusCode, bodyPull)
	}
	if resBad, _ := doJSON(t, client, "POST", base+"/api/v1/webchat-plugin/action", tok, base, "", map[string]string{
		"action": "exec",
	}); resBad.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid plugin action, got %d", resBad.StatusCode)
	}
}

func TestStartupAutoBootstrapInstallsMissingH8S(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	binDir := filepath.Join(home, ".local", "bin")
	env := map[string]string{
		"SPINE_DESKTOP_CONFIG_DIR": filepath.Join(home, "cfg"), "SPINE_DESKTOP_DATA_DIR": filepath.Join(home, "data"),
		"H8S_CONFIG_DIR": filepath.Join(home, "h8s-cfg"), "H8S_DATA_DIR": filepath.Join(home, "h8s-data"),
		"H8S_CACHE_DIR": filepath.Join(home, "h8s-cache"), "H8S_BIN": filepath.Join(binDir, "h8s"),
	}
	paths := config.ResolveWithOS(func(k string) string { return env[k] }, home, "linux")

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	binBody := []byte("#!/bin/sh\necho h8s v0.3.0\n")
	_ = tw.WriteHeader(&tar.Header{Name: "h8s", Mode: 0o755, Size: int64(len(binBody))})
	_, _ = tw.Write(binBody)
	_ = tw.Close()
	_ = gz.Close()
	tgz := buf.Bytes()
	sum := sha256.Sum256(tgz)
	assetName := "h8s_v0.3.0_linux_amd64.tar.gz"
	checksums := fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), assetName)

	var ghSrv *httptest.Server
	ghSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/Hebi8/hebi8-spine/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v0.3.0",
				"assets": []map[string]string{
					{"name": "checksums.txt", "browser_download_url": ghSrv.URL + "/checksums.txt"},
					{"name": assetName, "browser_download_url": ghSrv.URL + "/" + assetName},
				},
			})
		case "/checksums.txt":
			_, _ = w.Write([]byte(checksums))
		case "/" + assetName:
			_, _ = w.Write(tgz)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ghSrv.Close()

	tok, _ := config.EnsureToken(paths.TokenFile)
	bridge := spine.NewBridge(paths)
	defer bridge.Close()

	doneCh := make(chan string, 1)
	mgr := stack.NewManager(stack.Options{
		Paths:      paths,
		HomeDir:    home,
		BinDir:     binDir,
		GOOS:       "linux",
		GOARCH:     "amd64",
		APIBaseURL: ghSrv.URL,
		HTTPClient: ghSrv.Client(),
		Getenv:     func(string) string { return "" },
		Runner: func(_ context.Context, _ []string, name string, args ...string) ([]byte, error) {
			if strings.HasSuffix(name, "/h8s") && len(args) == 1 && args[0] == "init" {
				_ = os.MkdirAll(paths.H8SConfigDir, 0o700)
				_ = os.WriteFile(paths.H8SConfigFile(), []byte(`{"profile":"companion"}`), 0o600)
				return []byte("ok"), nil
			}
			return []byte(`{"version":"v0.3.0","commit":"1234567890ab"}`), nil
		},
		OnH8SInstalled: func(binPath string) {
			bridge.SetH8SBin(binPath)
			select {
			case doneCh <- binPath:
			default:
			}
		},
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	srv, err := NewServer(Config{
		ListenAddr:           "127.0.0.1:0",
		Paths:                paths,
		Bridge:               bridge,
		Stack:                mgr,
		PairingToken:         tok,
		DisableAutoBootstrap: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	base, errCh, err := srv.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cancel()
		<-errCh
	}()

	select {
	case installedPath := <-doneCh:
		if installedPath != filepath.Join(binDir, "h8s") {
			t.Fatalf("unexpected auto-bootstrapped path: %q", installedPath)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for background h8s auto-bootstrap")
	}

	client := &http.Client{Timeout: 5 * time.Second}
	res, body := doJSON(t, client, "GET", base+"/api/v1/stack/status?check=0", tok, base, "", nil)
	if res.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(`"v0.3.0"`)) {
		t.Fatalf("expected stack/status to report installed h8s v0.3.0, got %d %s", res.StatusCode, body)
	}
}

func TestSpineHooksEndpointsCompanionH8C(t *testing.T) {
	t.Parallel()
	binDir := t.TempDir()
	h8sBin := filepath.Join(binDir, "h8s")
	h8cBin := filepath.Join(binDir, "h8c")
	h8sScript := `#!/bin/sh
if [ "$1" = "setup" ] && [ "$2" = "all" ] && [ "$3" = "--dry-run" ]; then
  echo '{"changed":false,"dry_run":true,"clients":[{"name":"claude","changed":false,"files":[]}]}'
  exit 0
fi
if [ "$1" = "disable" ] && [ "$2" = "all" ] && [ "$3" = "--dry-run" ]; then
  echo '{"changed":true,"dry_run":true,"clients":[{"name":"claude","changed":true,"files":[{"path":"/tmp/c","action":"remove"}]}]}'
  exit 0
fi
echo '{"changed":true,"dry_run":false,"clients":[{"name":"claude","changed":true}]}'
`
	h8cScript := `#!/bin/sh
if [ "$1" = "disable" ] && [ "$2" = "all" ] && [ "$3" = "--dry-run" ]; then
  echo '{"changed":true,"dry_run":true,"clients":[{"name":"claude","changed":true,"files":[{"path":"/tmp/c/SKILL.md","action":"remove"}]}]}'
  exit 0
fi
echo '{"changed":true,"dry_run":false,"clients":[{"name":"claude","changed":true}]}'
`
	if err := os.WriteFile(h8sBin, []byte(h8sScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h8cBin, []byte(h8cScript), 0o755); err != nil {
		t.Fatal(err)
	}

	base, tok, client := startTestDaemon(t, newTestPaths(t, map[string]string{"H8S_BIN": h8sBin, "H8C_BIN": h8cBin}), nil)
	resGet, bodyGet := doJSON(t, client, "GET", base+"/api/v1/spine/hooks", tok, base, "", nil)
	if resGet.StatusCode != http.StatusOK || !bytes.Contains(bodyGet, []byte(`"h8c_skill":true`)) {
		t.Fatalf("GET /api/v1/spine/hooks = %d %s", resGet.StatusCode, bodyGet)
	}
	resPost, bodyPost := doJSON(t, client, "POST", base+"/api/v1/spine/hooks", tok, base, "", map[string]string{
		"action": "enable", "target": "claude",
	})
	if resPost.StatusCode != http.StatusOK || !bytes.Contains(bodyPost, []byte(`"h8c":`)) {
		t.Fatalf("POST /api/v1/spine/hooks = %d %s", resPost.StatusCode, bodyPost)
	}
}

func TestForcedShutdownWaitsForActiveHandler(t *testing.T) {
	t.Parallel()
	wcBin := filepath.Join(t.TempDir(), "h8c-webchat")
	if err := os.WriteFile(wcBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	paths := newTestPaths(t, map[string]string{"H8C_WEBCHAT_BIN": wcBin, "H8C_WEBCHAT_URL": "http://127.0.0.1"})
	tok, _ := config.EnsureToken(paths.TokenFile)
	bridge := spine.NewBridge(paths)
	defer bridge.Close()

	handlerEntered, releaseHandler, reqDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var pluginArgs []string
	srv, err := NewServer(Config{
		ListenAddr: "127.0.0.1:0", Paths: paths, Bridge: bridge, Stack: newIsolatedTestStack(t, paths, nil),
		PairingToken: tok, DisableAutoBootstrap: true, ShutdownTimeout: 10 * time.Millisecond,
		PluginRunner: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			pluginArgs = append([]string(nil), args...)
			close(handlerEntered)
			<-releaseHandler
			return []byte(`{"daemon_online":false}`), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	base, errCh, err := srv.Start(ctx)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	go func() {
		defer close(reqDone)
		req, _ := http.NewRequest("GET", base+"/api/v1/webchat-plugin/status", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		if res, err := (&http.Client{Timeout: 5 * time.Second}).Do(req); err == nil {
			_ = res.Body.Close()
		}
	}()
	<-handlerEntered
	cancel()
	<-reqDone
	select {
	case <-errCh:
		t.Fatal("server completed shutdown before active handler returned")
	default:
	}
	close(releaseHandler)
	<-errCh
	if strings.Join(pluginArgs, " ") != "status --listen 127.0.0.1:17890 --json" {
		t.Fatalf("unexpected portless webchat listen args: %v", pluginArgs)
	}
}

func TestWebChatPluginSafariExtensionHealthAndActions(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	appPath := filepath.Join(root, "Applications", "Spine.app")
	appexPath := filepath.Join(appPath, "Contents", "PlugIns", "SpineWebChatExtension.appex")
	paths := newTestPaths(t, nil)

	var (
		mu             sync.Mutex
		openedPrefsID  string
		registeredPath string
		pluginCalls    [][]string
	)
	mgr := stack.NewManager(stack.Options{
		Paths:         paths,
		HomeDir:       root,
		AppBundlePath: appPath,
		GOOS:          "darwin",
		GOARCH:        "arm64",
		OpenSafariPrefs: func(bundleID string) error {
			mu.Lock()
			openedPrefsID = bundleID
			mu.Unlock()
			return nil
		},
		Runner: func(_ context.Context, _ []string, name string, args ...string) ([]byte, error) {
			mu.Lock()
			defer mu.Unlock()
			if name == "pluginkit" && len(args) >= 2 && args[0] == "-m" {
				if registeredPath == "" {
					return nil, nil
				}
				return []byte("+    com.hebi8.spine-client.Extension(0.3.2)\tUUID-1\t2026-12-29\t" + registeredPath + "\n"), nil
			}
			if name == "pluginkit" && len(args) == 2 && args[0] == "-a" {
				registeredPath = args[1]
			}
			return nil, nil
		},
	})

	base, tok, client := startTestDaemon(t, paths, func(c *Config, _ *spine.Bridge) {
		c.Stack = mgr
		c.PluginRunner = func(_ context.Context, name string, args ...string) ([]byte, error) {
			mu.Lock()
			pluginCalls = append(pluginCalls, append([]string{name}, args...))
			mu.Unlock()
			return []byte(`{"ok":true,"pair_url":"http://127.0.0.1:17890/ext/pair?browser=safari"}`), nil
		}
	})

	// 1. Even when h8c-webchat CLI is NOT installed, status returns safari_extension health
	// and open_safari_prefs returns 409 Conflict when no .appex is installed.
	resSt, bodySt := doJSON(t, client, "GET", base+"/api/v1/webchat-plugin/status", tok, base, "", nil)
	if resSt.StatusCode != http.StatusOK || !bytes.Contains(bodySt, []byte(`"safari_extension"`)) || !bytes.Contains(bodySt, []byte(`"appex_installed":false`)) {
		t.Fatalf("expected safari_extension even without webchat CLI: %d %s", resSt.StatusCode, bodySt)
	}
	if resPrefs, _ := doJSON(t, client, "POST", base+"/api/v1/webchat-plugin/action", tok, base, "", map[string]string{
		"action": "open_safari_prefs",
	}); resPrefs.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 when .appex missing, got %d", resPrefs.StatusCode)
	}

	// 2. When h8c-webchat IS installed but .appex is missing, pair --browser safari returns 409
	// and never opens a dead pairing tab.
	wcBin := filepath.Join(root, "h8c-webchat")
	if err := os.WriteFile(wcBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	pathsWithWC := newTestPaths(t, map[string]string{"H8C_WEBCHAT_BIN": wcBin})
	mgrWithWC := stack.NewManager(stack.Options{
		Paths:         pathsWithWC,
		HomeDir:       root,
		AppBundlePath: appPath,
		GOOS:          "darwin",
		GOARCH:        "arm64",
		OpenSafariPrefs: func(bundleID string) error {
			mu.Lock()
			openedPrefsID = bundleID
			mu.Unlock()
			return nil
		},
		Runner: func(_ context.Context, _ []string, name string, args ...string) ([]byte, error) {
			mu.Lock()
			defer mu.Unlock()
			if name == "pluginkit" && len(args) >= 2 && args[0] == "-m" {
				if registeredPath == "" {
					return nil, nil
				}
				return []byte("+    com.hebi8.spine-client.Extension(0.3.2)\tUUID-1\t2026-12-29\t" + registeredPath + "\n"), nil
			}
			if name == "pluginkit" && len(args) == 2 && args[0] == "-a" {
				registeredPath = args[1]
			}
			return nil, nil
		},
	})
	baseWC, tokWC, clientWC := startTestDaemon(t, pathsWithWC, func(c *Config, _ *spine.Bridge) {
		c.Stack = mgrWithWC
		c.PluginRunner = func(_ context.Context, name string, args ...string) ([]byte, error) {
			mu.Lock()
			pluginCalls = append(pluginCalls, append([]string{name}, args...))
			mu.Unlock()
			return []byte(`{"ok":true,"pair_url":"http://127.0.0.1:17890/ext/pair?browser=safari"}`), nil
		}
	})

	if resNoAppex, _ := doJSON(t, clientWC, "POST", baseWC+"/api/v1/webchat-plugin/action", tokWC, baseWC, "", map[string]string{
		"action": "pair", "browser_id": "safari",
	}); resNoAppex.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 for safari pair without .appex, got %d", resNoAppex.StatusCode)
	}
	mu.Lock()
	if len(pluginCalls) != 0 {
		mu.Unlock()
		t.Fatalf("must not invoke h8c-webchat pair when .appex is missing: %v", pluginCalls)
	}
	mu.Unlock()

	// 3. Once .appex is installed, both open_safari_prefs (even without CLI) and pair --browser safari succeed.
	_ = os.MkdirAll(filepath.Join(appexPath, "Contents"), 0o755)
	_ = os.WriteFile(filepath.Join(appexPath, "Contents", "Info.plist"), []byte(`<?xml version="1.0"?><plist><dict><key>CFBundleIdentifier</key><string>com.hebi8.spine-client.Extension</string></dict></plist>`), 0o644)

	resPrefsOK, bodyPrefsOK := doJSON(t, client, "POST", base+"/api/v1/webchat-plugin/action", tok, base, "", map[string]string{
		"action": "open_safari_prefs",
	})
	if resPrefsOK.StatusCode != http.StatusOK || !bytes.Contains(bodyPrefsOK, []byte(`"prefs_opened":true`)) || !bytes.Contains(bodyPrefsOK, []byte(`"pluginkit_registered":true`)) {
		t.Fatalf("open_safari_prefs failed: %d %s", resPrefsOK.StatusCode, bodyPrefsOK)
	}

	resPairOK, bodyPairOK := doJSON(t, clientWC, "POST", baseWC+"/api/v1/webchat-plugin/action", tokWC, baseWC, "", map[string]string{
		"action": "pair", "browser_id": "safari",
	})
	if resPairOK.StatusCode != http.StatusOK || !bytes.Contains(bodyPairOK, []byte(`"pair_url"`)) {
		t.Fatalf("safari pair failed: %d %s", resPairOK.StatusCode, bodyPairOK)
	}
	mu.Lock()
	if openedPrefsID != "com.hebi8.spine-client.Extension" || len(pluginCalls) != 1 {
		mu.Unlock()
		t.Fatalf("openedPrefsID=%q pluginCalls=%v", openedPrefsID, pluginCalls)
	}
	mu.Unlock()
}
