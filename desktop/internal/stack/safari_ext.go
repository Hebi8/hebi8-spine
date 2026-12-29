package stack

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	defaultSafariExtensionID = "com.hebi8.spine-client.Extension"
	webchatSafariIDPrefix    = "io.github.hebi8.h8c-webchat"
)

// SafariExtensionStatus describes the local macOS Safari Web Extension (.appex)
// host, PlugInKit registration state, and any stale vnode handles held by Safari.
type SafariExtensionStatus struct {
	Supported           bool   `json:"supported"`
	AppexInstalled      bool   `json:"appex_installed"`
	AppexPath           string `json:"appex_path,omitempty"`
	BundleID            string `json:"bundle_id,omitempty"`
	HostAppPath         string `json:"host_app_path,omitempty"`
	EphemeralHost       bool   `json:"ephemeral_host,omitempty"`
	PlugInKitRegistered bool   `json:"pluginkit_registered"`
	RegisteredPath      string `json:"registered_path,omitempty"`
	StaleSafariHandle   bool   `json:"stale_safari_handle"`
}

func (m *Manager) safariHostCandidates() []string {
	targetApp, _ := m.TargetAppBundle()
	var raw []string
	if strings.TrimSpace(targetApp) != "" {
		raw = append(raw, filepath.Clean(targetApp))
	}
	if strings.TrimSpace(m.homeDir) != "" {
		raw = append(raw, filepath.Join(m.homeDir, "Applications", "H8CWebChat.app"))
	}
	if m.appBundlePath != "" && filepath.Clean(filepath.Dir(m.appBundlePath)) != "/Applications" {
		raw = append(raw, filepath.Join(filepath.Dir(m.appBundlePath), "H8CWebChat.app"))
	} else {
		raw = append(raw, "/Applications/H8CWebChat.app")
	}

	seen := map[string]struct{}{}
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		c := filepath.Clean(p)
		if _, ok := seen[c]; ok {
			continue
		}
		seen[c] = struct{}{}
		out = append(out, c)
	}
	return out
}

func parsePlistBundleIDXML(raw []byte) string {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	dictDepth := 0
	expectBundleID := false
	for {
		tok, err := dec.Token()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return ""
			}
			return ""
		}
		switch el := tok.(type) {
		case xml.StartElement:
			switch el.Name.Local {
			case "dict":
				dictDepth++
				expectBundleID = false
			case "key":
				if dictDepth == 1 {
					var key string
					if dec.DecodeElement(&key, &el) == nil {
						expectBundleID = strings.TrimSpace(key) == "CFBundleIdentifier"
					}
				}
			case "string":
				if dictDepth == 1 && expectBundleID {
					var val string
					if dec.DecodeElement(&val, &el) == nil {
						return strings.TrimSpace(val)
					}
					expectBundleID = false
				}
			default:
				if dictDepth == 1 {
					expectBundleID = false
				}
			}
		case xml.EndElement:
			if el.Name.Local == "dict" && dictDepth > 0 {
				dictDepth--
			}
		}
	}
}

func (m *Manager) readAppexBundleID(ctx context.Context, appexPath string) string {
	plistPath := filepath.Join(appexPath, "Contents", "Info.plist")
	raw, err := os.ReadFile(plistPath)
	if err != nil {
		return ""
	}
	trimmed := bytes.TrimSpace(raw)
	if bytes.HasPrefix(trimmed, []byte("<?xml")) || bytes.HasPrefix(trimmed, []byte("<plist")) {
		if id := parsePlistBundleIDXML(trimmed); id != "" {
			return id
		}
	}
	if out, perr := m.runCmd(ctx, nil, "plutil", "-convert", "xml1", "-o", "-", plistPath); perr == nil {
		return parsePlistBundleIDXML(out)
	}
	return ""
}

type plugInKitEntry struct {
	bundleID string
	path     string
}

func parsePlugInKitOutput(output string) []plugInKitEntry {
	var entries []plugInKitEntry
	for line := range strings.SplitSeq(output, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		cols := strings.Split(line, "\t")
		var idCol, pathCol string
		if len(cols) >= 2 {
			idCol = cols[0]
			for i := len(cols) - 1; i >= 1; i-- {
				cand := strings.TrimSpace(cols[i])
				if strings.HasPrefix(cand, "/") {
					pathCol = cand
					break
				}
			}
		} else if idx := strings.Index(line, " /"); idx > 0 {
			idCol = line[:idx]
			pathCol = strings.TrimSpace(line[idx+1:])
		}
		if pathCol == "" {
			continue
		}
		id := strings.TrimLeft(strings.TrimSpace(idCol), "+-!? \t")
		if paren := strings.IndexByte(id, '('); paren > 0 {
			id = strings.TrimSpace(id[:paren])
		}
		if id == "" {
			continue
		}
		entries = append(entries, plugInKitEntry{
			bundleID: id,
			path:     filepath.Clean(pathCol),
		})
	}
	return entries
}

func isKnownSafariExtensionID(id string) bool {
	return id == defaultSafariExtensionID ||
		strings.HasPrefix(id, "com.hebi8.spine-client.") ||
		strings.HasPrefix(id, webchatSafariIDPrefix)
}

func hasStaleSafariHandle(safariPaths []string) bool {
	for _, raw := range safariPaths {
		slash := filepath.ToSlash(filepath.Clean(raw))
		if strings.Contains(slash, "/.Spine.app.old.") || strings.Contains(slash, "/retired-apps/") {
			return true
		}
		if idx := strings.Index(slash, ".appex"); idx >= 0 {
			end := idx + len(".appex")
			if end == len(slash) || slash[end] == '/' {
				appexRoot := filepath.FromSlash(slash[:end])
				if !dirExists(appexRoot) {
					return true
				}
			}
		}
	}
	return false
}

// InspectSafariExtension probes local .appex installation, PlugInKit registration,
// and running Safari processes for stale retired extension handles.
func (m *Manager) InspectSafariExtension(ctx context.Context) SafariExtensionStatus {
	if m.goos != "darwin" {
		return SafariExtensionStatus{Supported: false}
	}
	st := SafariExtensionStatus{Supported: true}

	for _, hostApp := range m.safariHostCandidates() {
		appexes := findAppExtensions(hostApp)
		if len(appexes) == 0 {
			continue
		}
		st.AppexInstalled = true
		st.AppexPath = appexes[0]
		st.HostAppPath = hostApp
		st.EphemeralHost = IsEphemeralAppPath(hostApp)
		st.BundleID = m.readAppexBundleID(ctx, st.AppexPath)
		break
	}

	var pkOut []byte
	var pkErr error
	if st.BundleID != "" {
		pkOut, pkErr = m.runCmd(ctx, nil, "pluginkit", "-m", "-v", "-i", st.BundleID)
	} else {
		pkOut, pkErr = m.runCmd(ctx, nil, "pluginkit", "-m", "-v")
	}
	if pkErr == nil || len(pkOut) > 0 {
		for _, entry := range parsePlugInKitOutput(string(pkOut)) {
			matched := false
			if st.BundleID != "" {
				matched = entry.bundleID == st.BundleID
			} else {
				matched = isKnownSafariExtensionID(entry.bundleID)
			}
			if !matched {
				continue
			}
			if st.BundleID == "" {
				st.BundleID = entry.bundleID
			}
			if st.AppexInstalled && sameCleanPath(entry.path, st.AppexPath) {
				st.RegisteredPath = entry.path
				st.PlugInKitRegistered = true
				break
			}
			if st.RegisteredPath == "" {
				st.RegisteredPath = entry.path
			}
		}
	}

	_, safariPaths, ok := m.inspectOpenProcessPaths(ctx, "Safari")
	if ok && hasStaleSafariHandle(safariPaths) {
		st.StaleSafariHandle = true
	}
	return st
}

// PrepareSafariExtension syncs LaunchServices + PlugInKit registration for an
// installed non-ephemeral Safari .appex and optionally opens Safari Extensions preferences.
func (m *Manager) PrepareSafariExtension(ctx context.Context, openPrefs bool) (SafariExtensionStatus, bool, error) {
	st := m.InspectSafariExtension(ctx)
	if !st.Supported {
		return st, false, errors.New("Safari extension management is only supported on macOS")
	}
	if !st.AppexInstalled || st.EphemeralHost {
		return st, false, nil
	}

	if st.RegisteredPath != "" && !sameCleanPath(st.RegisteredPath, st.AppexPath) {
		_, _ = m.runCmd(ctx, nil, "pluginkit", "-r", st.RegisteredPath)
	}
	if st.HostAppPath != "" {
		_, _ = m.runCmd(ctx, nil, lsregisterPath, "-f", st.HostAppPath)
	}
	_, _ = m.runCmd(ctx, nil, "pluginkit", "-a", st.AppexPath)
	st = m.InspectSafariExtension(ctx)

	prefsOpened := false
	if openPrefs && st.AppexInstalled {
		if st.BundleID == "" {
			return st, false, errors.New("Safari extension Info.plist is missing CFBundleIdentifier")
		}
		if err := m.openSafariPrefs(st.BundleID); err != nil {
			return st, false, err
		}
		prefsOpened = true
	}
	return st, prefsOpened, nil
}
