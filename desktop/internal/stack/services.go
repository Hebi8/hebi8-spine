package stack

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	LegacyH8SWebLaunchAgentLabel = "io.github.hebi8.h8s-web"
	h8cLaunchAgentLabel          = "io.github.hebi8.h8c"
	webchatLaunchAgentLabel      = "io.github.hebi8.h8c-webchat"
	defaultWebChatListen         = "127.0.0.1:17890"
	defaultWebChatURL            = "http://127.0.0.1:17890"
)

// RetireLegacyH8SWebLaunchAgent boots out and archives the pre-v0.3.0
// io.github.hebi8.h8s-web LaunchAgent if its plist exists or it is currently loaded.
func RetireLegacyH8SWebLaunchAgent(
	ctx context.Context,
	launchAgentDir, archiveDir string,
	uid int,
	run func(ctx context.Context, args ...string) ([]byte, error),
) (bool, error) {
	if run == nil {
		run = func(ctx context.Context, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, "launchctl", args...).CombinedOutput()
		}
	}
	var plistPath string
	if strings.TrimSpace(launchAgentDir) != "" {
		plistPath = filepath.Join(launchAgentDir, LegacyH8SWebLaunchAgentLabel+".plist")
	}
	plistExists := false
	if plistPath != "" {
		if _, err := os.Lstat(plistPath); err == nil {
			plistExists = true
		}
	}
	guiDomain := fmt.Sprintf("gui/%d", uid)
	target := guiDomain + "/" + LegacyH8SWebLaunchAgentLabel
	_, printErr := run(ctx, "print", target)
	loaded := printErr == nil
	if !plistExists && !loaded {
		return false, nil
	}

	_, _ = run(ctx, "bootout", target)
	if plistExists {
		if _, err := run(ctx, "print", target); err == nil {
			_, _ = run(ctx, "bootout", guiDomain, plistPath)
		}
		raw, readErr := os.ReadFile(plistPath)
		if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
			return false, fmt.Errorf("read legacy launch agent plist: %w", readErr)
		}
		if readErr == nil && strings.TrimSpace(archiveDir) != "" {
			if err := os.MkdirAll(archiveDir, 0o700); err != nil {
				return false, fmt.Errorf("create retired launch agent archive dir: %w", err)
			}
			archivePath := filepath.Join(archiveDir, LegacyH8SWebLaunchAgentLabel+".plist")
			if err := atomicWriteFile(archivePath, raw, 0o600); err != nil {
				return false, fmt.Errorf("archive legacy launch agent plist: %w", err)
			}
		}
		if err := os.Remove(plistPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("remove legacy launch agent plist: %w", err)
		}
	}
	return true, nil
}

// ResolveWebChatEndpoint validates a loopback WebChat URL and returns a consistent
// (endpointURL, hostPortListenAddr) pair for LaunchAgent plists, health probes, and CLI calls.
func ResolveWebChatEndpoint(rawURL string) (string, string) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return defaultWebChatURL, defaultWebChatListen
	}
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || strings.TrimSpace(u.Host) == "" {
		return defaultWebChatURL, defaultWebChatListen
	}
	host := u.Hostname()
	isLoopback := host == "localhost"
	if !isLoopback {
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			isLoopback = true
		}
	}
	if !isLoopback {
		return defaultWebChatURL, defaultWebChatListen
	}
	port := u.Port()
	if port == "" {
		port = "17890"
	} else if p, perr := strconv.Atoi(port); perr != nil || p < 1 || p > 65535 {
		return defaultWebChatURL, defaultWebChatListen
	}
	listen := net.JoinHostPort(host, port)
	return u.Scheme + "://" + listen, listen
}

func webChatListenAddr(rawURL string) string {
	_, listen := ResolveWebChatEndpoint(rawURL)
	return listen
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

// RenderH8CLaunchAgentPlist renders ~/Library/LaunchAgents/io.github.hebi8.h8c.plist
// using the current user's real bin/log paths, including --wake-cli only if wakeCLIBin is non-empty.
func RenderH8CLaunchAgentPlist(h8cBin, wakeCLIBin, logPath, binDir string) string {
	args := []string{h8cBin, "up"}
	if strings.TrimSpace(wakeCLIBin) != "" {
		args = append(args, "--wake-cli", wakeCLIBin)
	}
	return renderServicePlist(h8cLaunchAgentLabel, args, logPath, binDir)
}

// RenderWebChatLaunchAgentPlist renders ~/Library/LaunchAgents/io.github.hebi8.h8c-webchat.plist
// running `h8c-webchat daemon --listen <addr>` (falling back to 127.0.0.1:17890 when empty).
func RenderWebChatLaunchAgentPlist(webchatBin, listenAddr, logPath, binDir string) string {
	if strings.TrimSpace(listenAddr) == "" {
		listenAddr = defaultWebChatListen
	}
	return renderServicePlist(webchatLaunchAgentLabel, []string{webchatBin, "daemon", "--listen", listenAddr}, logPath, binDir)
}

func renderServicePlist(label string, args []string, logPath, binDir string) string {
	var argsXML strings.Builder
	for _, a := range args {
		fmt.Fprintf(&argsXML, "    <string>%s</string>\n", xmlEscape(a))
	}
	pathEnv := fmt.Sprintf("%s:/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin", binDir)
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>%s</string>
  <key>ProgramArguments</key>
  <array>
%s  </array>
  <key>EnvironmentVariables</key>
  <dict><key>PATH</key><string>%s</string></dict>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>
  <key>ThrottleInterval</key><integer>10</integer>
  <key>StandardOutPath</key><string>%s</string>
  <key>StandardErrorPath</key><string>%s</string>
</dict>
</plist>
`, xmlEscape(label), argsXML.String(), xmlEscape(pathEnv), xmlEscape(logPath), xmlEscape(logPath))
}

func (m *Manager) h8cPlistPath() string {
	return filepath.Join(m.launchAgentDir, h8cLaunchAgentLabel+".plist")
}

func (m *Manager) webchatPlistPath() string {
	return filepath.Join(m.launchAgentDir, webchatLaunchAgentLabel+".plist")
}

func (m *Manager) ensureH8CLaunchAgent(ctx context.Context, h8cBin string) error {
	if m.goos != "darwin" {
		return nil
	}
	wakeCLI := filepath.Join(m.binDir, "wake-cli")
	if !fileExists(wakeCLI) {
		wakeCLI = ""
	}
	logPath := filepath.Join(m.logsDir, "h8c.log")
	plist := RenderH8CLaunchAgentPlist(h8cBin, wakeCLI, logPath, m.binDir)
	return m.installAndLoadLaunchAgent(ctx, h8cLaunchAgentLabel, m.h8cPlistPath(), plist)
}

func (m *Manager) ensureWebChatLaunchAgent(ctx context.Context, webchatBin string) error {
	if m.goos != "darwin" {
		return nil
	}
	logPath := filepath.Join(m.logsDir, "h8c-webchat.log")
	plist := RenderWebChatLaunchAgentPlist(webchatBin, webChatListenAddr(m.getPaths().WebChatURL), logPath, m.binDir)
	return m.installAndLoadLaunchAgent(ctx, webchatLaunchAgentLabel, m.webchatPlistPath(), plist)
}

func (m *Manager) installAndLoadLaunchAgent(ctx context.Context, label, plistPath, plist string) error {
	if err := os.MkdirAll(m.launchAgentDir, 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(m.logsDir, 0o700); err != nil {
		return err
	}
	if existing, err := os.ReadFile(plistPath); err != nil || string(existing) != plist {
		if err := atomicWriteFile(plistPath, []byte(plist), 0o644); err != nil {
			return fmt.Errorf("write %s launch agent plist: %w", label, err)
		}
	}

	guiDomain := fmt.Sprintf("gui/%d", m.getUID())
	target := guiDomain + "/" + label

	_, _ = m.runCmd(ctx, nil, "launchctl", "bootout", target)
	if out, err := m.runCmd(ctx, nil, "launchctl", "bootstrap", guiDomain, plistPath); err != nil {
		if kout, kerr := m.runCmd(ctx, nil, "launchctl", "kickstart", "-k", target); kerr != nil {
			return fmt.Errorf("start %s LaunchAgent: bootstrap failed (%v: %s) and kickstart failed (%w: %s)",
				label, err, strings.TrimSpace(string(out)), kerr, strings.TrimSpace(string(kout)))
		}
		return nil
	}
	_, _ = m.runCmd(ctx, nil, "launchctl", "kickstart", "-k", target)
	return nil
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, werr := tmp.Write(data); werr != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return werr
	}
	if cerr := tmp.Close(); cerr != nil {
		_ = os.Remove(tmpPath)
		return cerr
	}
	if err := os.Chmod(tmpPath, perm); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}
