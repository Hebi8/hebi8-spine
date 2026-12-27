package config

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestResolveWithPrecedenceAndConcurrentToken(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	env := map[string]string{
		"XDG_CONFIG_HOME": filepath.Join(home, "xdg-cfg"),
		"H8S_DATA_DIR":    "~/custom-h8s-data",
		"H8S_BIN":         "~/bin/h8s",
		"H8C_WEBCHAT_BIN": "~/bin/h8c-webchat",
		"H8C_WEBCHAT_URL": "http://127.0.0.1:17899/",
	}
	p := ResolveWithOS(func(k string) string { return env[k] }, home, "linux")

	if DefaultListen != "127.0.0.1:17880" {
		t.Fatalf("DefaultListen = %q, want 127.0.0.1:17880", DefaultListen)
	}
	if want := filepath.Join(home, "xdg-cfg", "spine-desktop", "spine.token"); p.TokenFile != want {
		t.Fatalf("TokenFile = %q, want %q", p.TokenFile, want)
	}
	if want := filepath.Join(home, "bin", "h8s"); p.H8SBin != want {
		t.Fatalf("H8SBin = %q, want %q", p.H8SBin, want)
	}
	if want := filepath.Join(home, "bin", "h8c-webchat"); p.WebChatBin != want {
		t.Fatalf("WebChatBin = %q, want %q", p.WebChatBin, want)
	}
	if p.WebChatURL != "http://127.0.0.1:17899" {
		t.Fatalf("WebChatURL = %q", p.WebChatURL)
	}
	if want := filepath.Join(home, "xdg-cfg", "hebi8xc", "control.sock"); p.H8CSocket != want {
		t.Fatalf("H8CSocket = %q, want %q", p.H8CSocket, want)
	}

	const workers = 16
	results := make([]string, workers)
	errs := make([]error, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			results[idx], errs[idx] = EnsureToken(p.TokenFile)
		}(i)
	}
	close(start)
	wg.Wait()

	for i := range workers {
		if errs[i] != nil || len(results[i]) < 32 {
			t.Fatalf("worker %d: tok=%q err=%v", i, results[i], errs[i])
		}
		if results[i] != results[0] {
			t.Fatalf("worker %d saw %q, want %q", i, results[i], results[0])
		}
	}
	info, err := os.Stat(p.TokenFile)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("token permissions = %v, err=%v", info.Mode().Perm(), err)
	}
}

func TestResolveDarwinH8CSocketAndBinPrecedence(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	home := t.TempDir()
	localBin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(localBin, 0o755); err != nil {
		t.Fatal(err)
	}

	pEmpty := ResolveWithOS(func(string) string { return "" }, home, "darwin")
	if pEmpty.H8CBin != "h8c" {
		t.Fatalf("H8CBin when missing = %q, want h8c", pEmpty.H8CBin)
	}
	if pEmpty.WebChatBin != "h8c-webchat" || pEmpty.WebChatURL != DefaultWebChatURL {
		t.Fatalf("WebChat defaults = %q %q", pEmpty.WebChatBin, pEmpty.WebChatURL)
	}
	wantMacSock := filepath.Join(home, "Library", "Application Support", "hebi8xc", "control.sock")
	if pEmpty.H8CSocket != wantMacSock {
		t.Fatalf("darwin H8CSocket = %q, want %q", pEmpty.H8CSocket, wantMacSock)
	}

	legacyBin := filepath.Join(localBin, "hebi8xc")
	if err := os.WriteFile(legacyBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	pLegacy := ResolveWithOS(func(string) string { return "" }, home, "darwin")
	if pLegacy.H8CBin != legacyBin {
		t.Fatalf("H8CBin fallback = %q, want %q", pLegacy.H8CBin, legacyBin)
	}

	h8cBin := filepath.Join(localBin, "h8c")
	if err := os.WriteFile(h8cBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	pBoth := ResolveWithOS(func(string) string { return "" }, home, "darwin")
	if pBoth.H8CBin != h8cBin {
		t.Fatalf("H8CBin with h8c present = %q, want %q", pBoth.H8CBin, h8cBin)
	}

	xdgSock := filepath.Join(home, ".local", "share", "hebi8xc", "control.sock")
	_ = os.MkdirAll(filepath.Dir(xdgSock), 0o700)
	_ = os.WriteFile(xdgSock, []byte{}, 0o600)
	pXDG := ResolveWithOS(func(string) string { return "" }, home, "darwin")
	if pXDG.H8CSocket != xdgSock {
		t.Fatalf("darwin XDG fallback H8CSocket = %q, want %q", pXDG.H8CSocket, xdgSock)
	}
}
