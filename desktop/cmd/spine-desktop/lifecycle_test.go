package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/desktop/internal/config"
	"github.com/Hebi8/hebi8-spine/desktop/internal/daemon"
	"github.com/Hebi8/hebi8-spine/desktop/internal/spine"
)

func newTestPaths(t *testing.T) config.Paths {
	t.Helper()
	root := t.TempDir()
	return config.ResolveWith(func(k string) string {
		m := map[string]string{
			"SPINE_DESKTOP_CONFIG_DIR": filepath.Join(root, "cfg"),
			"SPINE_DESKTOP_DATA_DIR":   filepath.Join(root, "data"),
			"H8S_CONFIG_DIR":           filepath.Join(root, "h8s-cfg"),
			"H8S_DATA_DIR":             filepath.Join(root, "h8s-data"),
			"H8S_CACHE_DIR":            filepath.Join(root, "h8s-cache"),
		}
		return m[k]
	}, root)
}

func startExternalDaemon(t *testing.T, paths config.Paths, token string) (string, *daemon.Server, func()) {
	t.Helper()
	bridge := spine.NewBridge(paths)
	srv, err := daemon.NewServer(daemon.Config{
		ListenAddr:           "127.0.0.1:0",
		Paths:                paths,
		Bridge:               bridge,
		PairingToken:         token,
		DisableAutoBootstrap: true,
	})
	if err != nil {
		_ = bridge.Close()
		t.Fatalf("new server: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	baseURL, errCh, err := srv.Start(ctx)
	if err != nil {
		cancel()
		_ = bridge.Close()
		t.Fatalf("start server: %v", err)
	}
	cleanup := func() {
		cancel()
		<-errCh
		_ = bridge.Close()
	}
	return baseURL, srv, cleanup
}

func TestStartInProcessAndBootstrapExchange(t *testing.T) {
	t.Parallel()
	paths := newTestPaths(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ctrl, err := Start(ctx, Options{Addr: "127.0.0.1:0", Paths: &paths, DisableAutoBootstrap: true})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if !ctrl.Owned() {
		t.Fatalf("expected owned=true for in-process startup")
	}

	bootURL := ctrl.BootstrapURL(ctx)
	parsed, err := url.Parse(bootURL)
	if err != nil {
		t.Fatalf("parse bootstrap URL %q: %v", bootURL, err)
	}
	nonce, ok := strings.CutPrefix(parsed.Fragment, "bootstrap=")
	if !ok || nonce == "" {
		t.Fatalf("expected #bootstrap=<nonce>, got %q", bootURL)
	}

	payload, _ := json.Marshal(map[string]string{"nonce": nonce})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ctrl.BaseOrigin()+"/api/v1/auth/exchange", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", ctrl.BaseOrigin())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("exchange nonce: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("exchange status=%d body=%s", resp.StatusCode, body)
	}
	var ex struct {
		SessionToken string `json:"session_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&ex); err != nil {
		t.Fatalf("decode exchange: %v", err)
	}
	if !strings.HasPrefix(ex.SessionToken, "sps_") {
		t.Fatalf("expected sps_ session token, got %q", ex.SessionToken)
	}

	ctrl.Close(ctx)
	ctrl.Close(ctx)

	if _, err := http.Get(ctrl.BaseOrigin() + "/api/v1/health"); err == nil {
		t.Fatalf("expected in-process daemon to be shut down after Close")
	}
}

func TestStartAutoAttachLeavesExternalAlive(t *testing.T) {
	t.Parallel()
	paths := newTestPaths(t)
	token, err := config.EnsureToken(paths.TokenFile)
	if err != nil {
		t.Fatalf("ensure token: %v", err)
	}
	baseURL, _, cleanup := startExternalDaemon(t, paths, token)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ctrl, err := Start(ctx, Options{
		Addr:  strings.TrimPrefix(baseURL, "http://"),
		Paths: &paths,
	})
	if err != nil {
		t.Fatalf("Start attach failed: %v", err)
	}
	if ctrl.Owned() {
		t.Fatalf("expected owned=false when attaching to running daemon")
	}
	bootURL := ctrl.BootstrapURL(ctx)
	if !strings.HasPrefix(bootURL, baseURL+"/#bootstrap=") {
		t.Fatalf("expected bootstrap URL under %s, got %q", baseURL, bootURL)
	}
	ctrl.Close(ctx)

	resp, err := http.Get(baseURL + "/api/v1/health")
	if err != nil {
		t.Fatalf("external daemon should stay alive after desktop Close: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 from external daemon, got %d", resp.StatusCode)
	}
}

func TestStartRejectsForeignServiceAndBadToken(t *testing.T) {
	t.Parallel()
	paths := newTestPaths(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := Start(ctx, Options{Addr: "0.0.0.0:17880", Paths: &paths}); err == nil {
		t.Fatalf("expected error for non-loopback address")
	}

	for _, body := range []string{"hello", `{"ok":true}`, `{"ok":true,"service":"h8c-webchat"}`} {
		sawAuth := false
		spoof := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "" {
				sawAuth = true
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}))
		_, err := Start(ctx, Options{
			Addr:  strings.TrimPrefix(spoof.URL, "http://"),
			Paths: &paths,
		})
		spoof.Close()
		if err == nil || !strings.Contains(err.Error(), "non-spine") {
			t.Fatalf("body=%s expected non-spine error, got %v", body, err)
		}
		if sawAuth {
			t.Fatalf("body=%s leaked Authorization header to foreign service", body)
		}
	}

	otherPaths := newTestPaths(t)
	otherToken, _ := config.EnsureToken(otherPaths.TokenFile)
	baseURL, _, cleanup := startExternalDaemon(t, otherPaths, otherToken)
	defer cleanup()
	if _, err := Start(ctx, Options{
		Addr:  strings.TrimPrefix(baseURL, "http://"),
		Paths: &paths,
	}); err == nil || !strings.Contains(err.Error(), "rejected pairing token") {
		t.Fatalf("expected rejected pairing token error, got %v", err)
	}
}

func TestConcurrentRequestsDuringClose(t *testing.T) {
	t.Parallel()
	paths := newTestPaths(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ctrl, err := Start(ctx, Options{Addr: "127.0.0.1:0", Paths: &paths, DisableAutoBootstrap: true})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	done := make(chan struct{})
	var readyWg sync.WaitGroup
	var workersWg sync.WaitGroup
	for range 6 {
		readyWg.Add(1)
		workersWg.Add(1)
		go func() {
			defer workersWg.Done()
			signaled := false
			for {
				select {
				case <-done:
					if !signaled {
						readyWg.Done()
					}
					return
				default:
					resp, err := http.Get(ctrl.BaseOrigin() + "/api/v1/health")
					if err == nil {
						resp.Body.Close()
					}
					if !signaled {
						signaled = true
						readyWg.Done()
					}
				}
			}
		}()
	}
	readyWg.Wait()
	ctrl.Close(ctx)
	close(done)
	workersWg.Wait()
}

func TestStartRetiresLegacyServiceOnHTTP403AndEADDRINUSE(t *testing.T) {
	t.Parallel()

	t.Run("http_403_foreign_service", func(t *testing.T) {
		t.Parallel()
		paths := newTestPaths(t)
		legacySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "forbidden", http.StatusForbidden)
		}))
		addr := strings.TrimPrefix(legacySrv.URL, "http://")
		t.Cleanup(legacySrv.Close)

		var retireCalls atomic.Int32
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		ctrl, err := Start(ctx, Options{
			Addr:                 addr,
			Paths:                &paths,
			DisableAutoBootstrap: true,
			RetireLegacyService: func(_ context.Context, _ config.Paths) (bool, error) {
				retireCalls.Add(1)
				legacySrv.Close()
				return true, nil
			},
			RetryWait: func(context.Context, time.Duration) error { return nil },
		})
		if err != nil {
			t.Fatalf("Start self-heal after 403 failed: %v", err)
		}
		defer ctrl.Close(ctx)
		if !ctrl.Owned() || retireCalls.Load() != 1 {
			t.Fatalf("owned=%v retireCalls=%d, want true and 1", ctrl.Owned(), retireCalls.Load())
		}
		resp, err := http.Get(ctrl.BaseOrigin() + "/api/v1/health")
		if err != nil {
			t.Fatalf("health after self-heal: %v", err)
		}
		defer resp.Body.Close()
		var health map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&health); err != nil {
			t.Fatalf("decode health: %v", err)
		}
		if health["service"] != "spine-desktop" || health["version"] == "" {
			t.Fatalf("unexpected health payload: %+v", health)
		}
	})

	t.Run("eaddrinuse_listener", func(t *testing.T) {
		t.Parallel()
		paths := newTestPaths(t)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen blocker: %v", err)
		}
		addr := ln.Addr().String()
		var closeOnce sync.Once
		closeBlocker := func() { closeOnce.Do(func() { _ = ln.Close() }) }
		t.Cleanup(closeBlocker)
		go func() {
			for {
				conn, aerr := ln.Accept()
				if aerr != nil {
					return
				}
				_ = conn.Close()
			}
		}()

		var retireCalls atomic.Int32
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		ctrl, err := Start(ctx, Options{
			Addr:                 addr,
			Paths:                &paths,
			DisableAutoBootstrap: true,
			RetireLegacyService: func(_ context.Context, _ config.Paths) (bool, error) {
				retireCalls.Add(1)
				closeBlocker()
				return true, nil
			},
			RetryWait: func(context.Context, time.Duration) error { return nil },
		})
		if err != nil {
			t.Fatalf("Start self-heal after EADDRINUSE failed: %v", err)
		}
		defer ctrl.Close(ctx)
		if !ctrl.Owned() || retireCalls.Load() != 1 {
			t.Fatalf("owned=%v retireCalls=%d, want true and 1", ctrl.Owned(), retireCalls.Load())
		}
	})

	t.Run("preserves_retire_error_in_diagnostics", func(t *testing.T) {
		t.Parallel()
		paths := newTestPaths(t)
		legacySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "forbidden", http.StatusForbidden)
		}))
		t.Cleanup(legacySrv.Close)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := Start(ctx, Options{
			Addr:                 strings.TrimPrefix(legacySrv.URL, "http://"),
			Paths:                &paths,
			DisableAutoBootstrap: true,
			RetireLegacyService: func(_ context.Context, _ config.Paths) (bool, error) {
				return false, errors.New("permission denied archiving plist")
			},
			RetryWait: func(context.Context, time.Duration) error { return nil },
		})
		if err == nil || !strings.Contains(err.Error(), "permission denied archiving plist") {
			t.Fatalf("expected retire failure details in Start error, got %v", err)
		}
	})
}
