package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Hebi8/hebi8-spine/desktop/internal/config"
	"github.com/Hebi8/hebi8-spine/desktop/internal/daemon"
	"github.com/Hebi8/hebi8-spine/desktop/internal/spine"
	"github.com/Hebi8/hebi8-spine/desktop/internal/stack"
)

const (
	defaultProbeTimeout   = 1500 * time.Millisecond
	legacyHealMaxAttempts = 20
	legacyHealRetryDelay  = 50 * time.Millisecond
)

var errForeignService = errors.New("non-spine service")

type Options struct {
	Addr                 string
	Paths                *config.Paths
	ProbeTimeout         time.Duration
	DisableAutoBootstrap bool
	OnRelaunch           func(appPath string)
	LaunchApp            func(appPath string) error
	RetireLegacyService  func(context.Context, config.Paths) (bool, error)
	RetryWait            func(context.Context, time.Duration) error
}

type Controller struct {
	addr, baseOrigin, token string
	owned                   bool
	cancel                  context.CancelFunc
	errCh                   <-chan error
	bridge                  *spine.Bridge
	client                  *http.Client
	closeOnce               sync.Once
}

func (c *Controller) BaseOrigin() string { return c.baseOrigin }
func (c *Controller) Owned() bool        { return c.owned }

func resolveAddr(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		if raw = os.Getenv("SPINE_DESKTOP_LISTEN"); strings.TrimSpace(raw) == "" {
			raw = os.Getenv("SPINE_CLIENT_ADDR")
		}
	}
	return daemon.VerifyLoopbackListen(raw)
}

func Start(ctx context.Context, opts Options) (*Controller, error) {
	addr, err := resolveAddr(opts.Addr)
	if err != nil {
		return nil, err
	}
	var paths config.Paths
	if opts.Paths != nil {
		paths = *opts.Paths
	} else if paths, err = config.Resolve(); err != nil {
		return nil, err
	}
	token, err := config.EnsureToken(paths.TokenFile)
	if err != nil {
		return nil, fmt.Errorf("ensure pairing token: %w", err)
	}
	timeout := opts.ProbeTimeout
	if timeout <= 0 {
		timeout = defaultProbeTimeout
	}
	client, baseOrigin := &http.Client{Timeout: timeout}, "http://"+addr
	retireLegacy := opts.RetireLegacyService
	if retireLegacy == nil && runtime.GOOS == "darwin" && addrUsesPort(addr, "17880") {
		retireLegacy = defaultRetireLegacyService
	}
	retryWait := opts.RetryWait
	if retryWait == nil {
		retryWait = defaultRetryWait
	}
	retiredLegacy := false

	if attached, probeErr := probeExisting(ctx, client, baseOrigin, token); attached {
		return &Controller{addr: addr, baseOrigin: baseOrigin, token: token, client: client}, nil
	} else if probeErr != nil {
		if !errors.Is(probeErr, errForeignService) || retireLegacy == nil {
			return nil, probeErr
		}
		retiredLegacy = true
		retired, retireErr := retireLegacy(ctx, paths)
		if !retired {
			if retireErr != nil {
				return nil, fmt.Errorf("%w (retire legacy service: %v)", probeErr, retireErr)
			}
			return nil, probeErr
		}
		var lastErr error = probeErr
		for range legacyHealMaxAttempts {
			if err := retryWait(ctx, legacyHealRetryDelay); err != nil {
				return nil, lastErr
			}
			attached, retryErr := probeExisting(ctx, client, baseOrigin, token)
			if attached {
				return &Controller{addr: addr, baseOrigin: baseOrigin, token: token, client: client}, nil
			}
			if retryErr == nil {
				lastErr = nil
				break
			}
			lastErr = retryErr
			if !errors.Is(retryErr, errForeignService) {
				return nil, retryErr
			}
		}
		if lastErr != nil {
			return nil, lastErr
		}
	}
	bridge := spine.NewBridge(paths)

	var ctrl *Controller
	launchApp := opts.LaunchApp
	if launchApp == nil {
		launchApp = defaultLaunchApp
	}
	relaunchFn := func(appPath string) {
		go func() {
			time.Sleep(150 * time.Millisecond)
			if ctrl != nil {
				ctrl.Close(context.Background())
			}
			_ = launchApp(appPath)
			if opts.OnRelaunch != nil {
				opts.OnRelaunch(appPath)
			}
		}()
	}

	srv, err := daemon.NewServer(daemon.Config{
		ListenAddr:           addr,
		Paths:                paths,
		Bridge:               bridge,
		PairingToken:         token,
		DisableAutoBootstrap: opts.DisableAutoBootstrap,
		RelaunchApp:          relaunchFn,
	})
	if err != nil {
		_ = bridge.Close()
		return nil, fmt.Errorf("init daemon: %w", err)
	}
	srvCtx, srvCancel := context.WithCancel(context.Background())
	var lastRetireErr error
	boundURL, errCh, err := srv.Start(srvCtx)
	if err != nil && errors.Is(err, syscall.EADDRINUSE) {
		if attached, probeErr := probeExisting(ctx, client, baseOrigin, token); attached {
			srvCancel()
			_ = bridge.Close()
			return &Controller{addr: addr, baseOrigin: baseOrigin, token: token, client: client}, nil
		} else if probeErr != nil && !errors.Is(probeErr, errForeignService) {
			srvCancel()
			_ = bridge.Close()
			return nil, probeErr
		} else {
			shouldRetryBind := retiredLegacy
			if !retiredLegacy && retireLegacy != nil {
				retiredLegacy = true
				retired, rerr := retireLegacy(ctx, paths)
				if rerr != nil {
					lastRetireErr = rerr
				}
				if retired {
					shouldRetryBind = true
				}
			}
			if shouldRetryBind {
				for range legacyHealMaxAttempts {
					if werr := retryWait(ctx, legacyHealRetryDelay); werr != nil {
						break
					}
					boundURL, errCh, err = srv.Start(srvCtx)
					if err == nil || !errors.Is(err, syscall.EADDRINUSE) {
						break
					}
				}
			}
		}
	}
	if err != nil {
		srvCancel()
		_ = bridge.Close()
		if errors.Is(err, syscall.EADDRINUSE) {
			if attached, probeErr := probeExisting(ctx, client, baseOrigin, token); attached {
				return &Controller{addr: addr, baseOrigin: baseOrigin, token: token, client: client}, nil
			} else if probeErr != nil {
				if lastRetireErr != nil {
					return nil, fmt.Errorf("%w (retire legacy service: %v)", probeErr, lastRetireErr)
				}
				return nil, probeErr
			}
		}
		if lastRetireErr != nil {
			return nil, fmt.Errorf("listen %s: %w (retire legacy service: %v)", addr, err, lastRetireErr)
		}
		return nil, fmt.Errorf("listen %s: %w", addr, err)
	}
	ctrl = &Controller{
		addr: strings.TrimPrefix(boundURL, "http://"), baseOrigin: boundURL,
		token: token, owned: true, cancel: srvCancel, errCh: errCh,
		bridge: bridge, client: client,
	}
	return ctrl, nil
}

func addrUsesPort(addr, wantPort string) bool {
	_, port, err := net.SplitHostPort(addr)
	return err == nil && port == wantPort
}

func defaultRetireLegacyService(ctx context.Context, paths config.Paths) (bool, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return false, err
	}
	return stack.RetireLegacyH8SWebLaunchAgent(
		ctx,
		filepath.Join(home, "Library", "LaunchAgents"),
		filepath.Join(paths.DataDir, "retired"),
		os.Getuid(),
		nil,
	)
}

func defaultRetryWait(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func defaultLaunchApp(appPath string) error {
	if strings.TrimSpace(appPath) == "" {
		return nil
	}
	return stack.SpawnPostExitRelaunch(os.Getpid(), appPath)
}

func probeHealth(ctx context.Context, client *http.Client, baseOrigin string) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseOrigin+"/api/v1/health", nil)
	if err != nil {
		return false, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	resp.Body.Close()
	var health struct {
		OK      bool   `json:"ok"`
		Service string `json:"service"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &health) != nil || !health.OK || health.Service != "spine-desktop" {
		return false, fmt.Errorf("port %s is occupied by a %w (HTTP %d)", strings.TrimPrefix(baseOrigin, "http://"), errForeignService, resp.StatusCode)
	}
	return true, nil
}

func probeExisting(ctx context.Context, client *http.Client, baseOrigin, token string) (bool, error) {
	ok, err := probeHealth(ctx, client, baseOrigin)
	if !ok || err != nil {
		return false, err
	}
	nonce, status, err := requestNonce(ctx, client, baseOrigin, token)
	if err != nil {
		return false, fmt.Errorf("probe daemon auth at %s: %w", baseOrigin, err)
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return false, fmt.Errorf("daemon at %s rejected pairing token (HTTP %d)", baseOrigin, status)
	}
	if status != http.StatusOK || nonce == "" {
		return false, fmt.Errorf("daemon at %s failed auth nonce check (HTTP %d)", baseOrigin, status)
	}
	return true, nil
}

func requestNonce(ctx context.Context, client *http.Client, baseOrigin, token string) (string, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseOrigin+"/api/v1/auth/nonce", nil)
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Origin", baseOrigin)
	resp, err := client.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	if resp.StatusCode != http.StatusOK {
		return "", resp.StatusCode, nil
	}
	var out struct {
		Nonce string `json:"nonce"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", resp.StatusCode, err
	}
	return strings.TrimSpace(out.Nonce), resp.StatusCode, nil
}

func (c *Controller) BootstrapURL(ctx context.Context) string {
	if !c.owned {
		if ok, err := probeHealth(ctx, c.client, c.baseOrigin); !ok || err != nil {
			return c.baseOrigin
		}
	}
	nonce, status, err := requestNonce(ctx, c.client, c.baseOrigin, c.token)
	if err != nil || status != http.StatusOK || nonce == "" {
		return c.baseOrigin
	}
	return c.baseOrigin + "/#bootstrap=" + url.QueryEscape(nonce)
}

func (c *Controller) Close(_ context.Context) {
	c.closeOnce.Do(func() {
		if !c.owned {
			return
		}
		if c.cancel != nil {
			c.cancel()
		}
		if c.errCh != nil {
			<-c.errCh
		}
		if c.bridge != nil {
			_ = c.bridge.Close()
		}
	})
}
