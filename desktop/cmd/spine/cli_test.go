package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-spine/desktop/internal/config"
	"github.com/Hebi8/hebi8-spine/desktop/internal/daemon"
	"github.com/Hebi8/hebi8-spine/desktop/internal/spine"
)

func setupCLITestEnv(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("SPINE_DESKTOP_CONFIG_DIR", filepath.Join(home, "cfg"))
	t.Setenv("SPINE_DESKTOP_DATA_DIR", filepath.Join(home, "data"))
	t.Setenv("H8S_CONFIG_DIR", filepath.Join(home, "h8s-cfg"))
	t.Setenv("H8S_DATA_DIR", filepath.Join(home, "h8s-data"))
	t.Setenv("H8S_CACHE_DIR", filepath.Join(home, "h8s-cache"))
	t.Setenv("H8C_SOCKET", filepath.Join(home, "missing.sock"))
	return home
}

func TestCLIStatusUIOpenAndUpdateForeignGuard(t *testing.T) {
	setupCLITestEnv(t)

	// 1. Offline status does not mint spine.token.
	var buf bytes.Buffer
	if err := run(t.Context(), []string{"status", "--listen", "127.0.0.1:1", "--json"}, &buf); err != nil {
		t.Fatalf("offline status: %v", err)
	}
	var offStatus map[string]any
	if err := json.Unmarshal(buf.Bytes(), &offStatus); err != nil || offStatus["daemon_online"] != false {
		t.Fatalf("unexpected offline status: %s (err=%v)", buf.String(), err)
	}
	paths, err := config.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(paths.TokenFile); !os.IsNotExist(err) {
		t.Fatal("read-only spine status must not mint spine.token on disk")
	}

	// 2. Start in-process daemon and test live status, ticket, ui/open.
	tok, err := config.EnsureToken(paths.TokenFile)
	if err != nil {
		t.Fatal(err)
	}
	bridge := spine.NewBridge(paths)
	t.Cleanup(func() { _ = bridge.Close() })

	srv, err := daemon.NewServer(daemon.Config{
		ListenAddr:           "127.0.0.1:0",
		Paths:                paths,
		Bridge:               bridge,
		PairingToken:         tok,
		DisableAutoBootstrap: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	baseURL, _, err := srv.Start(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	boundAddr := strings.TrimPrefix(baseURL, "http://")

	buf.Reset()
	if err := run(t.Context(), []string{"status", "--listen", boundAddr, "--json"}, &buf); err != nil {
		t.Fatalf("live status: %v", err)
	}
	var onStatus map[string]any
	if err := json.Unmarshal(buf.Bytes(), &onStatus); err != nil || onStatus["daemon_online"] != true {
		t.Fatalf("expected daemon_online=true, got: %s", buf.String())
	}

	var openedURL string
	origOpener := browserOpener
	browserOpener = func(_ context.Context, u string) error {
		openedURL = u
		return nil
	}
	t.Cleanup(func() { browserOpener = origOpener })

	buf.Reset()
	if err := run(t.Context(), []string{"open", "--listen", boundAddr, "--json"}, &buf); err != nil {
		t.Fatalf("spine open: %v", err)
	}
	if !strings.HasPrefix(openedURL, baseURL+"/#bootstrap=spn_") {
		t.Fatalf("spine open launched unexpected URL: %q", openedURL)
	}

	// 3. `spine update` against a non-spine HTTP server refuses and never leaks token.
	var leakedAuth string
	foreignSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a := r.Header.Get("Authorization"); a != "" {
			leakedAuth = a
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "service": "h8c-webchat"})
	}))
	defer foreignSrv.Close()
	foreignAddr := strings.TrimPrefix(foreignSrv.URL, "http://")
	buf.Reset()
	uerr := run(t.Context(), []string{"update", "h8s", "--listen", foreignAddr}, &buf)
	if uerr == nil || !strings.Contains(uerr.Error(), "non-spine service") {
		t.Fatalf("expected non-spine service error, got %v", uerr)
	}
	if leakedAuth != "" {
		t.Fatalf("pairing token leaked to foreign service: %q", leakedAuth)
	}
}
