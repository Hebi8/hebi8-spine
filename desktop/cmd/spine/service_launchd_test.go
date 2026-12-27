package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLIServiceLaunchAgentLifecycle(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, k := range []string{"SPINE_DESKTOP_CONFIG_DIR", "SPINE_DESKTOP_DATA_DIR", "SPINE_CLIENT_CONFIG_DIR", "SPINE_CLIENT_DATA_DIR", "H8S_CONFIG_DIR", "H8S_DATA_DIR", "H8S_CACHE_DIR", "H8C_DATA_DIR", "H8C_SOCKET"} {
		t.Setenv(k, "")
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "custom-xdg-cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "custom-xdg-data"))

	origOS, origHome, origExe, origUID, origRunner := serviceGOOS, serviceHomeDir, serviceExePath, serviceGetuid, launchctlRunner
	t.Cleanup(func() {
		serviceGOOS, serviceHomeDir, serviceExePath, serviceGetuid, launchctlRunner = origOS, origHome, origExe, origUID, origRunner
	})

	serviceGOOS = "darwin"
	serviceHomeDir = func() (string, error) { return home, nil }
	serviceExePath = func() (string, error) { return "/Users/user/.local/bin/spine & test", nil }
	serviceGetuid = func() int { return 501 }

	loaded := map[string]bool{}
	failBootout := false
	launchctlRunner = func(_ context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "print":
			if loaded[args[1]] {
				return []byte("loaded"), nil
			}
			return []byte("not found"), errors.New("not loaded")
		case "bootout":
			if failBootout {
				return []byte("operation not permitted"), errors.New("EPERM")
			}
			loaded[args[1]] = false
			return []byte("ok"), nil
		case "bootstrap":
			loaded["gui/501/"+launchAgentLabel] = true
			return []byte("ok"), nil
		default:
			return []byte("ok"), nil
		}
	}

	var buf bytes.Buffer
	if err := run(t.Context(), []string{"service", "install", "--listen", "127.0.0.1:17880", "--json"}, &buf); err != nil {
		t.Fatalf("service install: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(buf.Bytes(), &out); err != nil || out["label"] != "io.github.hebi8.spine-desktop" {
		t.Fatalf("unexpected install output: %s", buf.String())
	}

	plistPath := filepath.Join(home, "Library", "LaunchAgents", launchAgentLabel+".plist")
	rawPlist, err := os.ReadFile(plistPath)
	if err != nil {
		t.Fatalf("read plist: %v", err)
	}
	plistText := string(rawPlist)
	for _, want := range []string{
		"io.github.hebi8.spine-desktop",
		"SPINE_DESKTOP_CONFIG_DIR",
		"127.0.0.1:17880",
		"<string>daemon</string>",
		"<string>--listen</string>",
		filepath.Join(home, "custom-xdg-cfg", "spine-desktop"),
		filepath.Join(home, "custom-xdg-data", "spine-desktop"),
	} {
		if !strings.Contains(plistText, want) {
			t.Fatalf("plist omitted %q:\n%s", want, plistText)
		}
	}

	failBootout = true
	buf.Reset()
	if err := run(t.Context(), []string{"service", "uninstall", "--json"}, &buf); err == nil {
		t.Fatal("expected uninstall to fail when bootout fails on a loaded service")
	}
	if _, err := os.Stat(plistPath); err != nil {
		t.Fatalf("plist should be preserved when bootout fails: %v", err)
	}

	failBootout = false
	buf.Reset()
	if err := run(t.Context(), []string{"service", "uninstall", "--json"}, &buf); err != nil {
		t.Fatalf("service uninstall: %v", err)
	}
	if _, err := os.Stat(plistPath); !os.IsNotExist(err) {
		t.Fatal("plist should be removed after successful uninstall")
	}
}
