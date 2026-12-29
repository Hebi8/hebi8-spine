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
	var raw []string
	if wcApp := m.webchatAppBundlePath(); wcApp != "" {
		raw = append(raw, wcApp)
	}
	if m.appBundlePath != "" && filepath.Clean(filepath.Dir(m.appBundlePath)) != "/Applications" {
		raw = append(raw, filepath.Join(filepath.Dir(m.appBundlePath), "H8CWebChat.app"))
	}
	raw = append(raw, "/Applications/H8CWebChat.app")
	if targetApp, _ := m.TargetAppBundle(); strings.TrimSpace(targetApp) != "" {
		raw = append(raw, filepath.Clean(targetApp))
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

func parsePlistTopLevelStringsXML(raw []byte) (map[string]string, bool) {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	out := map[string]string{}
	dictDepth := 0
	arrayDepth := 0
	curKey := ""
	for {
		tok, err := dec.Token()
		if err != nil {
			return out, errors.Is(err, io.EOF)
		}
		switch el := tok.(type) {
		case xml.StartElement:
			switch el.Name.Local {
			case "dict":
				dictDepth++
				curKey = ""
			case "array":
				arrayDepth++
				if dictDepth == 1 {
					curKey = ""
				}
			case "key":
				if dictDepth == 1 && arrayDepth == 0 {
					var key string
					if dec.DecodeElement(&key, &el) == nil {
						curKey = strings.TrimSpace(key)
					} else {
						curKey = ""
					}
				}
			case "string":
				if dictDepth == 1 && arrayDepth == 0 && curKey != "" {
					var val string
					if dec.DecodeElement(&val, &el) == nil {
						out[curKey] = strings.TrimSpace(val)
					}
					curKey = ""
				}
			default:
				if dictDepth == 1 && arrayDepth == 0 {
					curKey = ""
				}
			}
		case xml.EndElement:
			switch el.Name.Local {
			case "dict":
				if dictDepth > 0 {
					dictDepth--
				}
			case "array":
				if arrayDepth > 0 {
					arrayDepth--
				}
			}
		}
	}
}

func (m *Manager) readPlistTopLevelStrings(ctx context.Context, plistPath string) map[string]string {
	raw, err := os.ReadFile(plistPath)
	if err != nil {
		return nil
	}
	trimmed := bytes.TrimSpace(raw)
	if bytes.HasPrefix(trimmed, []byte("<?xml")) || bytes.HasPrefix(trimmed, []byte("<plist")) {
		if vals, ok := parsePlistTopLevelStringsXML(trimmed); ok {
			return vals
		}
	}
	if out, perr := m.runCmd(ctx, nil, "plutil", "-convert", "xml1", "-o", "-", plistPath); perr == nil {
		vals, _ := parsePlistTopLevelStringsXML(out)
		return vals
	}
	return nil
}

func (m *Manager) readAppexBundleID(ctx context.Context, appexPath string) string {
	vals := m.readPlistTopLevelStrings(ctx, filepath.Join(appexPath, "Contents", "Info.plist"))
	return vals["CFBundleIdentifier"]
}

func (m *Manager) readBundleReleaseVersion(ctx context.Context, bundlePath string) string {
	if strings.TrimSpace(bundlePath) == "" {
		return ""
	}
	vals := m.readPlistTopLevelStrings(ctx, filepath.Join(bundlePath, "Contents", "Info.plist"))
	if v := strings.TrimSpace(vals["H8CReleaseVersion"]); v != "" {
		return v
	}
	return strings.TrimSpace(vals["CFBundleShortVersionString"])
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
		if strings.Contains(slash, "/.Spine.app.old.") ||
			strings.Contains(slash, "/.H8CWebChat.app.old.") ||
			strings.Contains(slash, "/retired-apps/") {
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

	_, safariPaths, ok := m.inspectOpenProcessPaths(ctx, "Safari", "H8CWebChat", "SpineWebChatExtension")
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
