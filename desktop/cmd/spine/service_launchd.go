package main

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/Hebi8/hebi8-spine/desktop/internal/config"
	"github.com/Hebi8/hebi8-spine/desktop/internal/daemon"
	"github.com/Hebi8/hebi8-spine/desktop/internal/stack"
)

const launchAgentLabel = "io.github.hebi8.spine-desktop"

var (
	serviceGOOS     = runtime.GOOS
	serviceHomeDir  = os.UserHomeDir
	serviceExePath  = os.Executable
	serviceGetuid   = os.Getuid
	launchctlRunner = defaultRunLaunchctl
)

func defaultRunLaunchctl(ctx context.Context, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, "launchctl", args...).CombinedOutput()
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func buildServicePath(home, currentPath string) string {
	required := []string{
		filepath.Join(home, ".local", "bin"),
		"/opt/homebrew/bin",
		"/usr/local/bin",
		"/usr/bin",
		"/bin",
	}
	seen := map[string]bool{}
	var parts []string
	for _, entry := range append(strings.Split(currentPath, string(os.PathListSeparator)), required...) {
		entry = strings.TrimSpace(entry)
		if entry == "" || seen[entry] {
			continue
		}
		seen[entry] = true
		parts = append(parts, entry)
	}
	return strings.Join(parts, ":")
}

func renderLaunchAgentPlist(binPath, cleanAddr, home string, paths config.Paths, currentPath string) string {
	logDir := filepath.Join(paths.DataDir, "logs")
	outLog := filepath.Join(logDir, "daemon.out.log")
	errLog := filepath.Join(logDir, "daemon.err.log")

	envPairs := [][2]string{
		{"PATH", buildServicePath(home, currentPath)},
		{"SPINE_DESKTOP_CONFIG_DIR", paths.ConfigDir},
		{"SPINE_DESKTOP_DATA_DIR", paths.DataDir},
		{"SPINE_DESKTOP_TOKEN_FILE", paths.TokenFile},
		{"H8S_CONFIG_DIR", paths.H8SConfigDir},
		{"H8S_DATA_DIR", paths.H8SDataDir},
		{"H8S_CACHE_DIR", paths.H8SCacheDir},
		{"H8C_DATA_DIR", paths.H8CDataDir},
		{"H8C_SOCKET", paths.H8CSocket},
		{"H8C_WEBCHAT_URL", paths.WebChatURL},
	}
	if strings.TrimSpace(paths.H8SBin) != "" && filepath.IsAbs(paths.H8SBin) {
		envPairs = append(envPairs, [2]string{"H8S_BIN", paths.H8SBin})
	}
	if strings.TrimSpace(paths.H8CBin) != "" && filepath.IsAbs(paths.H8CBin) {
		envPairs = append(envPairs, [2]string{"H8C_BIN", paths.H8CBin})
	}
	if strings.TrimSpace(paths.WebChatBin) != "" && filepath.IsAbs(paths.WebChatBin) {
		envPairs = append(envPairs, [2]string{"H8C_WEBCHAT_BIN", paths.WebChatBin})
	}

	var envXML strings.Builder
	for _, kv := range envPairs {
		fmt.Fprintf(&envXML, "    <key>%s</key>\n    <string>%s</string>\n", xmlEscape(kv[0]), xmlEscape(kv[1]))
	}

	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>%s</string>
  <key>AssociatedBundleIdentifiers</key>
  <array>
    <string>com.hebi8.spine-client</string>
  </array>
  <key>ProgramArguments</key>
  <array>
    <string>%s</string>
    <string>daemon</string>
    <string>--listen</string>
    <string>%s</string>
  </array>
  <key>EnvironmentVariables</key>
  <dict>
%s  </dict>
  <key>StandardOutPath</key>
  <string>%s</string>
  <key>StandardErrorPath</key>
  <string>%s</string>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <true/>
</dict>
</plist>
`, xmlEscape(launchAgentLabel), xmlEscape(binPath), xmlEscape(cleanAddr), envXML.String(), xmlEscape(outLog), xmlEscape(errLog))
}

func unloadLaunchAgent(ctx context.Context, target, plistPath string, removePlist bool) error {
	if _, perr := launchctlRunner(ctx, "print", target); perr == nil {
		if out, berr := launchctlRunner(ctx, "bootout", target); berr != nil {
			return fmt.Errorf("launchctl bootout %s: %w (%s)", target, berr, strings.TrimSpace(string(out)))
		}
	}
	if removePlist {
		if err := os.Remove(plistPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func installLaunchAgentWithRollback(ctx context.Context, guiDomain, serviceTarget, plistPath, plistContent string) error {
	prev, readErr := os.ReadFile(plistPath)
	hadPrev := readErr == nil
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		return fmt.Errorf("read existing launch agent plist %s: %w", plistPath, readErr)
	}
	if err := os.WriteFile(plistPath, []byte(plistContent), 0o600); err != nil {
		return err
	}
	rollback := func() {
		_ = unloadLaunchAgent(ctx, serviceTarget, plistPath, false)
		if hadPrev {
			if os.WriteFile(plistPath, prev, 0o600) == nil {
				_, _ = launchctlRunner(ctx, "bootstrap", guiDomain, plistPath)
			}
			return
		}
		_ = os.Remove(plistPath)
	}
	if err := unloadLaunchAgent(ctx, serviceTarget, plistPath, false); err != nil {
		rollback()
		return err
	}
	if out, err := launchctlRunner(ctx, "bootstrap", guiDomain, plistPath); err != nil {
		rollback()
		return fmt.Errorf("launchctl bootstrap: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	if out, err := launchctlRunner(ctx, "kickstart", "-k", serviceTarget); err != nil {
		rollback()
		return fmt.Errorf("launchctl kickstart: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func cmdService(ctx context.Context, paths config.Paths, args []string, stdout io.Writer) error {
	var action string
	var flagArgs []string
	for _, a := range args {
		if !strings.HasPrefix(a, "-") && action == "" {
			action = a
		} else {
			flagArgs = append(flagArgs, a)
		}
	}
	fs := flag.NewFlagSet("service", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var addr string
	bindListenFlag(fs, &addr)
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(flagArgs); err != nil {
		return err
	}
	if action == "" {
		return errors.New("usage: spine service <install|uninstall|status> [--listen 127.0.0.1:17880] [--json]")
	}
	if serviceGOOS != "darwin" {
		return errors.New("spine service manages macOS LaunchAgents and requires darwin")
	}
	cleanAddr, err := daemon.VerifyLoopbackListen(addr)
	if err != nil {
		return err
	}
	home, err := serviceHomeDir()
	if err != nil {
		return err
	}
	agentsDir := filepath.Join(home, "Library", "LaunchAgents")
	plistPath := filepath.Join(agentsDir, launchAgentLabel+".plist")
	guiDomain := fmt.Sprintf("gui/%d", serviceGetuid())
	serviceTarget := guiDomain + "/" + launchAgentLabel

	switch action {
	case "install":
		exe, err := serviceExePath()
		if err != nil {
			return err
		}
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
		if _, err := config.EnsureToken(paths.TokenFile); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Join(paths.DataDir, "logs"), 0o700); err != nil {
			return err
		}
		if err := os.MkdirAll(agentsDir, 0o700); err != nil {
			return err
		}
		if _, port, perr := net.SplitHostPort(cleanAddr); perr == nil && port == "17880" {
			archiveDir := filepath.Join(paths.DataDir, "retired")
			if _, rerr := stack.RetireLegacyH8SWebLaunchAgent(ctx, agentsDir, archiveDir, serviceGetuid(), launchctlRunner); rerr != nil {
				return rerr
			}
		}
		plist := renderLaunchAgentPlist(exe, cleanAddr, home, paths, os.Getenv("PATH"))
		if err := installLaunchAgentWithRollback(ctx, guiDomain, serviceTarget, plistPath, plist); err != nil {
			return err
		}
		if *asJSON {
			return writeJSON(stdout, map[string]any{"installed": true, "label": launchAgentLabel, "plist_path": plistPath, "endpoint": "http://" + cleanAddr})
		}
		fmt.Fprintf(stdout, "Installed and started LaunchAgent %s (%s -> http://%s)\n", launchAgentLabel, plistPath, cleanAddr)
		return nil
	case "uninstall":
		if err := unloadLaunchAgent(ctx, serviceTarget, plistPath, true); err != nil {
			return err
		}
		if *asJSON {
			return writeJSON(stdout, map[string]any{"installed": false, "label": launchAgentLabel, "plist_path": plistPath})
		}
		fmt.Fprintf(stdout, "Uninstalled LaunchAgent %s\n", launchAgentLabel)
		return nil
	case "status":
		_, statErr := os.Stat(plistPath)
		_, lerr := launchctlRunner(ctx, "print", serviceTarget)
		if *asJSON {
			return writeJSON(stdout, map[string]any{"installed": statErr == nil, "loaded": lerr == nil, "label": launchAgentLabel, "plist_path": plistPath})
		}
		fmt.Fprintf(stdout, "LaunchAgent %s: plist_installed=%v loaded=%v (%s)\n", launchAgentLabel, statErr == nil, lerr == nil, plistPath)
		return nil
	default:
		return fmt.Errorf("unknown service action %q (expected install, uninstall, or status)", action)
	}
}
