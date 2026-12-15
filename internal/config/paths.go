package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const appDirName = "hebi8-spine"

// Paths holds the resolved literal XDG directory layout for h8s across Linux and macOS.
type Paths struct {
	ConfigDir string
	DataDir   string
	CacheDir  string
}

// ResolvePaths resolves h8s directories using literal XDG precedence on both Linux and macOS:
// $H8S_{CONFIG,DATA,CACHE}_DIR -> $XDG_{CONFIG,DATA,CACHE}_HOME/hebi8-spine -> ~/.{config,local/share,cache}/hebi8-spine.
func ResolvePaths() (Paths, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Paths{}, fmt.Errorf("resolve user home dir: %w", err)
	}
	return ResolvePathsWithEnv(os.Getenv, home), nil
}

// ResolvePathsWithEnv resolves paths using custom env lookup and home directory.
func ResolvePathsWithEnv(getenv func(string) string, home string) Paths {
	resolve := func(directEnv, xdgEnv, relFallback string) string {
		if v := strings.TrimSpace(getenv(directEnv)); v != "" {
			return filepath.Clean(expandTilde(v, home))
		}
		if v := strings.TrimSpace(getenv(xdgEnv)); v != "" {
			return filepath.Join(filepath.Clean(expandTilde(v, home)), appDirName)
		}
		return filepath.Join(home, relFallback, appDirName)
	}
	return Paths{
		ConfigDir: resolve("H8S_CONFIG_DIR", "XDG_CONFIG_HOME", ".config"),
		DataDir:   resolve("H8S_DATA_DIR", "XDG_DATA_HOME", filepath.Join(".local", "share")),
		CacheDir:  resolve("H8S_CACHE_DIR", "XDG_CACHE_HOME", ".cache"),
	}
}

// EnsureDirs creates all standard directories with 0700 permissions.
func (p Paths) EnsureDirs() error {
	dirs := []string{
		p.ConfigDir,
		p.DataDir,
		p.SecretsDir(),
		p.InboxDir(),
		p.SnapshotsDir(),
		p.LogsDir(),
		p.CacheDir,
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return fmt.Errorf("create dir %s: %w", d, err)
		}
	}
	return nil
}

func (p Paths) ConfigFile() string        { return filepath.Join(p.ConfigDir, "config.json") }
func (p Paths) SpineDB() string           { return filepath.Join(p.DataDir, "spine.db") }
func (p Paths) CompileLock() string       { return filepath.Join(p.DataDir, "compile.lock") }
func (p Paths) SecretsDir() string        { return filepath.Join(p.DataDir, "secrets") }
func (p Paths) LLMKeyFile() string        { return filepath.Join(p.SecretsDir(), "llm.key") }
func (p Paths) SyncTokenFile() string     { return filepath.Join(p.SecretsDir(), "sync.token") }
func (p Paths) WebTokenFile() string      { return filepath.Join(p.ConfigDir, "web.token") }
func (p Paths) WebChatsDir() string       { return filepath.Join(p.DataDir, "webchats") }
func (p Paths) InboxDir() string          { return filepath.Join(p.DataDir, "inbox") }
func (p Paths) SnapshotsDir() string      { return filepath.Join(p.DataDir, "snapshots") }
func (p Paths) LatestSnapshotZst() string { return filepath.Join(p.SnapshotsDir(), "latest.db.zst") }
func (p Paths) LatestSnapshotMeta() string {
	return filepath.Join(p.SnapshotsDir(), "latest.meta.json")
}
func (p Paths) OutboxFile() string { return filepath.Join(p.DataDir, "outbox.jsonl") }
func (p Paths) OutboxLock() string { return filepath.Join(p.DataDir, "outbox.lock") }
func (p Paths) LogsDir() string    { return filepath.Join(p.DataDir, "logs") }
func (p Paths) SourceWatermarksFile() string {
	return filepath.Join(p.DataDir, "source-watermarks.json")
}
func (p Paths) SnapshotDB() string    { return filepath.Join(p.CacheDir, "snapshot.db") }
func (p Paths) SyncLock() string      { return filepath.Join(p.CacheDir, "sync.lock") }
func (p Paths) SyncStateFile() string { return filepath.Join(p.CacheDir, "sync.state.json") }
func (p Paths) RecentSessionsFile() string {
	return filepath.Join(p.CacheDir, "recent_sessions.json")
}
func (p Paths) RecentSessionsLock() string {
	return filepath.Join(p.CacheDir, "recent_sessions.lock")
}

// NodeIdentity represents the resolved node ID and display name.
type NodeIdentity struct {
	NodeID   string
	NodeName string
	Source   string // "h8c" | "config" | "hostname"
}

type h8cNodeFile struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ResolveH8CDir locates the external h8c directory using cross-platform precedence:
// $HEBI8XC_DIR -> filepath.Join(os.UserConfigDir(), "hebi8xc") -> ~/.config/hebi8xc.
func ResolveH8CDir() string {
	home, _ := os.UserHomeDir()
	userCfgDir, _ := os.UserConfigDir()
	return ResolveH8CDirWithEnv(os.Getenv, home, userCfgDir)
}

// ResolveH8CDirWithEnv allows deterministic testing of h8c directory resolution.
func ResolveH8CDirWithEnv(getenv func(string) string, home, userCfgDir string) string {
	if v := strings.TrimSpace(getenv("HEBI8XC_DIR")); v != "" {
		return filepath.Clean(expandTilde(v, home))
	}
	var candidates []string
	addCandidate := func(dir string) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			return
		}
		dir = filepath.Clean(expandTilde(dir, home))
		for _, c := range candidates {
			if c == dir {
				return
			}
		}
		candidates = append(candidates, dir)
	}
	if userCfgDir != "" {
		addCandidate(filepath.Join(userCfgDir, "hebi8xc"))
	}
	if home != "" {
		addCandidate(filepath.Join(home, ".config", "hebi8xc"))
	}
	for _, dir := range candidates {
		if _, err := os.Stat(filepath.Join(dir, "control.sock")); err == nil {
			return dir
		}
		if _, err := os.Stat(filepath.Join(dir, "node.json")); err == nil {
			return dir
		}
	}
	for _, dir := range candidates {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			return dir
		}
	}
	if len(candidates) > 0 {
		return candidates[0]
	}
	return filepath.Join(".config", "hebi8xc")
}

// ResolveNodeIdentity looks up external h8c node.json without touching sessions.db or sockets:
// $HEBI8XC_DIR -> filepath.Join(os.UserConfigDir(), "hebi8xc") -> ~/.config/hebi8xc.
// Falls back to config.json node_id / node_name, then local hostname.
func ResolveNodeIdentity(cfg *Config) NodeIdentity {
	home, _ := os.UserHomeDir()
	userCfgDir, _ := os.UserConfigDir()
	return ResolveNodeIdentityWithEnv(cfg, os.Getenv, home, userCfgDir)
}

// ResolveNodeIdentityWithEnv allows deterministic testing of h8c node identity discovery.
func ResolveNodeIdentityWithEnv(cfg *Config, getenv func(string) string, home, userCfgDir string) NodeIdentity {
	var candidates []string
	addCandidate := func(dir string) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			return
		}
		dir = filepath.Clean(expandTilde(dir, home))
		for _, c := range candidates {
			if c == dir {
				return
			}
		}
		candidates = append(candidates, dir)
	}

	if v := getenv("HEBI8XC_DIR"); v != "" {
		addCandidate(v)
	}
	if userCfgDir != "" {
		addCandidate(filepath.Join(userCfgDir, "hebi8xc"))
	}
	if home != "" {
		addCandidate(filepath.Join(home, ".config", "hebi8xc"))
	}

	for _, dir := range candidates {
		data, err := os.ReadFile(filepath.Join(dir, "node.json"))
		if err != nil {
			continue
		}
		var nf h8cNodeFile
		if err := json.Unmarshal(data, &nf); err != nil {
			continue
		}
		id := strings.TrimSpace(nf.ID)
		name := strings.TrimSpace(nf.Name)
		if id != "" {
			if name == "" {
				if cfg != nil && strings.TrimSpace(cfg.NodeName) != "" {
					name = strings.TrimSpace(cfg.NodeName)
				} else {
					name = id
				}
			}
			return NodeIdentity{NodeID: id, NodeName: name, Source: "h8c"}
		}
	}

	if cfg != nil {
		id := strings.TrimSpace(cfg.NodeID)
		name := strings.TrimSpace(cfg.NodeName)
		if id != "" || name != "" {
			if id == "" {
				id = sanitizeNodeToken(name)
			}
			if name == "" {
				name = id
			}
			return NodeIdentity{NodeID: id, NodeName: name, Source: "config"}
		}
	}

	host, _ := os.Hostname()
	host = sanitizeNodeToken(host)
	if host == "" {
		host = "local"
	}
	return NodeIdentity{NodeID: host, NodeName: host, Source: "hostname"}
}

func expandTilde(path, home string) string {
	if path == "~" {
		return home
	}
	if strings.HasPrefix(path, "~/") {
		return filepath.Join(home, path[2:])
	}
	return path
}

func sanitizeNodeToken(s string) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// ExpandHome expands a leading ~/ using the current user's home directory.
func ExpandHome(path string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return path
	}
	return expandTilde(path, home)
}
