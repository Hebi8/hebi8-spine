package config

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	// DefaultListen is the default loopback address for Spine Desktop / CLI daemon.
	// 127.0.0.1:17890 is reserved for the standalone h8c-webchat plugin daemon.
	DefaultListen = "127.0.0.1:17880"

	// DefaultWebChatURL is the loopback health/API endpoint for the optional h8c-webchat plugin.
	DefaultWebChatURL = "http://127.0.0.1:17890"
)

// Paths holds resolved directories and binaries for Spine Desktop, h8s, h8c, and optional h8c-webchat.
type Paths struct {
	ConfigDir string
	DataDir   string
	TokenFile string

	H8SConfigDir string
	H8SDataDir   string
	H8SCacheDir  string
	H8SBin       string

	H8CDataDir string
	H8CSocket  string
	H8CBin     string

	WebChatBin string
	WebChatURL string
}

func (p Paths) H8SConfigFile() string { return filepath.Join(p.H8SConfigDir, "config.json") }
func (p Paths) H8SOutboxFile() string { return filepath.Join(p.H8SDataDir, "outbox.jsonl") }
func (p Paths) H8SSnapshotDB() string { return filepath.Join(p.H8SCacheDir, "snapshot.db") }

func Resolve() (Paths, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Paths{}, fmt.Errorf("resolve home directory: %w", err)
	}
	return ResolveWith(os.Getenv, home), nil
}

func ResolveWith(getenv func(string) string, home string) Paths {
	return ResolveWithOS(getenv, home, runtime.GOOS)
}

func ResolveWithOS(getenv func(string) string, home, goos string) Paths {
	dir := func(directEnvs []string, xdgEnv, fallbackRel, app string) string {
		for _, env := range directEnvs {
			if v := strings.TrimSpace(getenv(env)); v != "" {
				return expandHome(v, home)
			}
		}
		if v := strings.TrimSpace(getenv(xdgEnv)); v != "" {
			return filepath.Join(expandHome(v, home), app)
		}
		return filepath.Join(home, fallbackRel, app)
	}

	cfgDir := dir([]string{"SPINE_DESKTOP_CONFIG_DIR", "SPINE_CLIENT_CONFIG_DIR"}, "XDG_CONFIG_HOME", ".config", "spine-desktop")
	dataDir := dir([]string{"SPINE_DESKTOP_DATA_DIR", "SPINE_CLIENT_DATA_DIR"}, "XDG_DATA_HOME", filepath.Join(".local", "share"), "spine-desktop")
	tokenFile := resolveTokenFile(getenv, home, cfgDir)
	h8cData, h8cSock := resolveH8C(getenv, home, goos)

	webchatURL := strings.TrimRight(strings.TrimSpace(getenv("H8C_WEBCHAT_URL")), "/")
	if webchatURL == "" {
		webchatURL = DefaultWebChatURL
	}

	return Paths{
		ConfigDir:    cfgDir,
		DataDir:      dataDir,
		TokenFile:    tokenFile,
		H8SConfigDir: dir([]string{"H8S_CONFIG_DIR"}, "XDG_CONFIG_HOME", ".config", "hebi8-spine"),
		H8SDataDir:   dir([]string{"H8S_DATA_DIR"}, "XDG_DATA_HOME", filepath.Join(".local", "share"), "hebi8-spine"),
		H8SCacheDir:  dir([]string{"H8S_CACHE_DIR"}, "XDG_CACHE_HOME", ".cache", "hebi8-spine"),
		H8SBin:       resolveBinCandidates(getenv, home, "H8S_BIN", "h8s"),
		H8CDataDir:   h8cData,
		H8CSocket:    h8cSock,
		H8CBin:       resolveBinCandidates(getenv, home, "H8C_BIN", "h8c", "hebi8xc"),
		WebChatBin:   resolveBinCandidates(getenv, home, "H8C_WEBCHAT_BIN", "h8c-webchat"),
		WebChatURL:   webchatURL,
	}
}

func resolveTokenFile(getenv func(string) string, home, cfgDir string) string {
	for _, env := range []string{"SPINE_DESKTOP_TOKEN_FILE", "SPINE_CLIENT_TOKEN_FILE"} {
		if v := strings.TrimSpace(getenv(env)); v != "" {
			return expandHome(v, home)
		}
	}
	return filepath.Join(cfgDir, "spine.token")
}

func resolveH8C(getenv func(string) string, home, goos string) (dataDir, sock string) {
	if v := strings.TrimSpace(getenv("H8C_DATA_DIR")); v != "" {
		dataDir = expandHome(v, home)
	} else if goos == "darwin" {
		macDir := filepath.Join(home, "Library", "Application Support", "hebi8xc")
		xdgData := filepath.Join(home, ".local", "share", "hebi8xc")
		if v := strings.TrimSpace(getenv("XDG_DATA_HOME")); v != "" {
			xdgData = filepath.Join(expandHome(v, home), "hebi8xc")
		}
		if fileExists(filepath.Join(macDir, "control.sock")) || !fileExists(filepath.Join(xdgData, "control.sock")) {
			dataDir = macDir
		} else {
			dataDir = xdgData
		}
	} else {
		xdgCfg := filepath.Join(home, ".config", "hebi8xc")
		if v := strings.TrimSpace(getenv("XDG_CONFIG_HOME")); v != "" {
			xdgCfg = filepath.Join(expandHome(v, home), "hebi8xc")
		}
		xdgData := filepath.Join(home, ".local", "share", "hebi8xc")
		if v := strings.TrimSpace(getenv("XDG_DATA_HOME")); v != "" {
			xdgData = filepath.Join(expandHome(v, home), "hebi8xc")
		}
		if fileExists(filepath.Join(xdgCfg, "control.sock")) || !fileExists(filepath.Join(xdgData, "control.sock")) {
			dataDir = xdgCfg
		} else {
			dataDir = xdgData
		}
	}
	if v := strings.TrimSpace(getenv("H8C_SOCKET")); v != "" {
		sock = expandHome(v, home)
	} else {
		sock = filepath.Join(dataDir, "control.sock")
	}
	return dataDir, sock
}

func resolveBinCandidates(getenv func(string) string, home, envKey string, candidates ...string) string {
	if v := strings.TrimSpace(getenv(envKey)); v != "" {
		return expandHome(v, home)
	}
	for _, binName := range candidates {
		if found, err := exec.LookPath(binName); err == nil {
			return found
		}
		candidate := filepath.Join(home, ".local", "bin", binName)
		if fileExists(candidate) {
			return candidate
		}
	}
	if len(candidates) > 0 {
		return candidates[0]
	}
	return ""
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func expandHome(p, home string) string {
	if p == "~" {
		return filepath.Clean(home)
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(home, p[2:])
	}
	return filepath.Clean(p)
}
