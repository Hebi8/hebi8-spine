package stack

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/Hebi8/hebi8-spine/desktop/internal/buildinfo"
	"github.com/Hebi8/hebi8-spine/desktop/internal/config"
	"github.com/Hebi8/hebi8-spine/desktop/internal/h8c"
)

const (
	RepoApp     = "Hebi8/hebi8-spine"
	RepoH8S     = "Hebi8/hebi8-spine"
	RepoH8C     = "Hebi8/hebi8XC"
	RepoWebChat = "Hebi8/h8c-webchat"

	remoteCacheTTL   = 5 * time.Minute
	maxArchiveBytes  = 512 << 20
	maxBinaryBytes   = 256 << 20
	maxChecksumBytes = 1 << 20
)

type CommandRunner func(ctx context.Context, env []string, name string, args ...string) ([]byte, error)

type Options struct {
	Paths              config.Paths
	HomeDir            string
	BinDir             string
	LaunchAgentDir     string
	LogsDir            string
	AppBundlePath      string
	ExecutablePath     string
	GOOS               string
	GOARCH             string
	APIBaseURL         string
	HTTPClient         *http.Client
	Runner             CommandRunner
	H8CClient          *h8c.Client
	Now                func() time.Time
	GetUID             func() int
	BuildInfo          func() buildinfo.Info
	Getenv             func(string) string
	OnH8SInstalled     func(binPath string)
	OnH8CInstalled     func(binPath string)
	OnWebChatInstalled func(binPath string)
	OnAppInstalled     func(appPath string)
	OpenSafariPrefs    func(bundleID string) error
}

type ComponentStatus struct {
	Name             string           `json:"name"`
	Repo             string           `json:"repo"`
	Installed        bool             `json:"installed"`
	Path             string           `json:"path,omitempty"`
	CurrentVersion   string           `json:"current_version,omitempty"`
	Commit           string           `json:"commit,omitempty"`
	LatestVersion    string           `json:"latest_version,omitempty"`
	UpdateAvailable  bool             `json:"update_available"`
	CodeSign         *CodeSignSummary `json:"codesign,omitempty"`
	Initialized      *bool            `json:"initialized,omitempty"`
	ServiceInstalled *bool            `json:"service_installed,omitempty"`
	ServiceRunning   *bool            `json:"service_running,omitempty"`
	CheckError       string           `json:"check_error,omitempty"`
}

type StackStatus struct {
	OS          string                     `json:"os"`
	Arch        string                     `json:"arch"`
	CheckedAtMs int64                      `json:"checked_at_ms,omitempty"`
	Components  map[string]ComponentStatus `json:"components"`
}

type InstallRequest struct {
	Target  string `json:"target"` // "h8s" | "h8c" | "webchat" | "app" | "all"
	Action  string `json:"action,omitempty"`
	Force   bool   `json:"force,omitempty"`
	Version string `json:"version,omitempty"`
}

type ComponentInstallResult struct {
	Target              string           `json:"target"`
	Changed             bool             `json:"changed"`
	InstalledVersion    string           `json:"installed_version,omitempty"`
	PreviousVersion     string           `json:"previous_version,omitempty"`
	Path                string           `json:"path,omitempty"`
	CodeSign            *CodeSignSummary `json:"codesign,omitempty"`
	Initialized         bool             `json:"initialized,omitempty"`
	ServiceStarted      bool             `json:"service_started,omitempty"`
	RelaunchScheduled   bool             `json:"relaunch_scheduled,omitempty"`
	SafariRestartNeeded bool             `json:"safari_restart_needed,omitempty"`
	Message             string           `json:"message,omitempty"`
}

type InstallResult struct {
	OK                  bool                     `json:"ok"`
	Target              string                   `json:"target"`
	RelaunchScheduled   bool                     `json:"relaunch_scheduled,omitempty"`
	SafariRestartNeeded bool                     `json:"safari_restart_needed,omitempty"`
	AppPath             string                   `json:"app_path,omitempty"`
	Results             []ComponentInstallResult `json:"results"`
}

type componentSpec struct {
	name      string
	binName   string
	repo      string
	signID    string
	assetName func(tag, goos, goarch string) string
}

var componentSpecs = map[string]componentSpec{
	"app": {
		name:   "app",
		repo:   RepoApp,
		signID: "com.hebi8.spine-client",
		assetName: func(tag, _, goarch string) string {
			return fmt.Sprintf("Spine-%s-darwin-%s.zip", tag, goarch)
		},
	},
	"h8s": {
		name:    "h8s",
		binName: "h8s",
		repo:    RepoH8S,
		signID:  "io.github.hebi8.h8s",
		assetName: func(tag, goos, goarch string) string {
			return fmt.Sprintf("h8s_%s_%s_%s.tar.gz", tag, goos, goarch)
		},
	},
	"h8c": {
		name:    "h8c",
		binName: "h8c",
		repo:    RepoH8C,
		signID:  "io.github.hebi8.h8c",
		assetName: func(tag, goos, goarch string) string {
			return fmt.Sprintf("h8c_%s_%s_%s.tar.gz", tag, goos, goarch)
		},
	},
	"webchat": {
		name:    "webchat",
		binName: "h8c-webchat",
		repo:    RepoWebChat,
		signID:  "io.github.hebi8.h8c-webchat",
		assetName: func(tag, goos, goarch string) string {
			return fmt.Sprintf("h8c-webchat_%s_%s_%s.tar.gz", tag, goos, goarch)
		},
	},
}

type Manager struct {
	pathsMu            sync.RWMutex
	paths              config.Paths
	homeDir            string
	binDir             string
	launchAgentDir     string
	logsDir            string
	appBundlePath      string
	executablePath     string
	goos               string
	goarch             string
	apiBaseURL         string
	httpClient         *http.Client
	runner             CommandRunner
	h8cClient          *h8c.Client
	now                func() time.Time
	getUID             func() int
	buildInfo          func() buildinfo.Info
	getenv             func(string) string
	onH8SInstalled     func(binPath string)
	onH8CInstalled     func(binPath string)
	onWebChatInstalled func(binPath string)
	onAppInstalled     func(appPath string)
	openSafariPrefs    func(bundleID string) error

	mutMu   sync.Mutex
	cacheMu sync.Mutex
	cache   map[string]cachedRelease
}

func NewManager(opts Options) *Manager {
	home := strings.TrimSpace(opts.HomeDir)
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	binDir := strings.TrimSpace(opts.BinDir)
	if binDir == "" && home != "" {
		binDir = filepath.Join(home, ".local", "bin")
	}
	laDir := strings.TrimSpace(opts.LaunchAgentDir)
	if laDir == "" && home != "" {
		laDir = filepath.Join(home, "Library", "LaunchAgents")
	}
	logsDir := strings.TrimSpace(opts.LogsDir)
	if logsDir == "" && home != "" {
		logsDir = filepath.Join(home, "Library", "Logs")
	}
	goos := strings.TrimSpace(opts.GOOS)
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := strings.TrimSpace(opts.GOARCH)
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	apiBase := strings.TrimRight(strings.TrimSpace(opts.APIBaseURL), "/")
	if apiBase == "" {
		apiBase = "https://api.github.com"
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 2 * time.Minute}
	}
	runner := opts.Runner
	if runner == nil {
		runner = defaultCommandRunner
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	uidFn := opts.GetUID
	if uidFn == nil {
		uidFn = os.Getuid
	}
	biFn := opts.BuildInfo
	if biFn == nil {
		biFn = buildinfo.Read
	}
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	exePath := strings.TrimSpace(opts.ExecutablePath)
	if exePath == "" {
		exePath, _ = os.Executable()
	}
	h8cClient := opts.H8CClient
	if h8cClient == nil && strings.TrimSpace(opts.Paths.H8CSocket) != "" {
		h8cClient = h8c.NewClient(opts.Paths.H8CSocket)
	}
	openSafariPrefs := opts.OpenSafariPrefs
	if openSafariPrefs == nil {
		openSafariPrefs = OpenSafariExtensionPreferences
	}

	return &Manager{
		paths:              opts.Paths,
		homeDir:            home,
		binDir:             binDir,
		launchAgentDir:     laDir,
		logsDir:            logsDir,
		appBundlePath:      strings.TrimSpace(opts.AppBundlePath),
		executablePath:     exePath,
		goos:               goos,
		goarch:             goarch,
		apiBaseURL:         apiBase,
		httpClient:         httpClient,
		runner:             runner,
		h8cClient:          h8cClient,
		now:                nowFn,
		getUID:             uidFn,
		buildInfo:          biFn,
		getenv:             getenv,
		onH8SInstalled:     opts.OnH8SInstalled,
		onH8CInstalled:     opts.OnH8CInstalled,
		onWebChatInstalled: opts.OnWebChatInstalled,
		onAppInstalled:     opts.OnAppInstalled,
		openSafariPrefs:    openSafariPrefs,
		cache:              map[string]cachedRelease{},
	}
}

func defaultCommandRunner(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	return cmd.CombinedOutput()
}

func (m *Manager) runCmd(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
	return m.runner(ctx, env, name, args...)
}

func (m *Manager) getPaths() config.Paths {
	m.pathsMu.RLock()
	defer m.pathsMu.RUnlock()
	return m.paths
}

func (m *Manager) setH8SBin(p string) {
	m.pathsMu.Lock()
	m.paths.H8SBin = p
	m.pathsMu.Unlock()
}

func (m *Manager) setH8CBin(p string) {
	m.pathsMu.Lock()
	m.paths.H8CBin = p
	m.pathsMu.Unlock()
}

func (m *Manager) setWebChatBin(p string) {
	m.pathsMu.Lock()
	m.paths.WebChatBin = p
	m.pathsMu.Unlock()
}

func (m *Manager) resolveInstalledBin(configured string, defaultNames ...string) (string, bool) {
	if c := strings.TrimSpace(configured); c != "" {
		if filepath.IsAbs(c) {
			if isExecutableFile(c) {
				return c, true
			}
		} else if found, err := exec.LookPath(c); err == nil && isExecutableFile(found) {
			return found, true
		}
	}
	for _, name := range defaultNames {
		cand := filepath.Join(m.binDir, name)
		if isExecutableFile(cand) {
			return cand, true
		}
	}
	return "", false
}

// IsH8SInstalled reports whether an executable h8s binary is currently installed.
func (m *Manager) IsH8SInstalled() bool {
	_, ok := m.resolveInstalledBin(m.getPaths().H8SBin, "h8s")
	return ok
}

// IsH8SInitialized reports whether h8s config.json already exists on disk.
func (m *Manager) IsH8SInitialized() bool {
	return fileExists(m.getPaths().H8SConfigFile())
}

// IsH8CInstalled reports whether an executable h8c/hebi8xc binary is currently installed.
func (m *Manager) IsH8CInstalled() bool {
	_, ok := m.resolveInstalledBin(m.getPaths().H8CBin, "h8c", "hebi8xc")
	return ok
}

// ResolveWebChatBin returns the installed h8c-webchat binary path, if present.
func (m *Manager) ResolveWebChatBin() (string, bool) {
	return m.resolveInstalledBin(m.getPaths().WebChatBin, "h8c-webchat")
}

// IsWebChatInstalled reports whether an executable h8c-webchat binary is installed.
func (m *Manager) IsWebChatInstalled() bool {
	_, ok := m.ResolveWebChatBin()
	return ok
}

// TargetAppBundle returns the target Spine.app path and whether the current process is running inside a .app bundle.
func (m *Manager) TargetAppBundle() (bundlePath string, insideBundle bool) {
	if m.appBundlePath != "" {
		inBundle := strings.HasPrefix(filepath.Clean(m.executablePath), filepath.Clean(m.appBundlePath)+string(filepath.Separator))
		return m.appBundlePath, inBundle
	}
	if detected := detectAppBundle(m.executablePath); detected != "" {
		return detected, true
	}
	return "/Applications/Spine.app", false
}

func detectAppBundle(exePath string) string {
	cur := filepath.Clean(strings.TrimSpace(exePath))
	if cur == "" || cur == "." {
		return ""
	}
	for {
		if strings.HasSuffix(cur, ".app") && filepath.Base(cur) != ".app" {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		cur = parent
	}
}

// ProbeWebChatHealth probes the h8c-webchat daemon's /api/v1/health endpoint.
func ProbeWebChatHealth(ctx context.Context, client *http.Client, baseURL string) bool {
	baseURL, _ = ResolveWebChatEndpoint(baseURL)
	if client == nil {
		client = &http.Client{Timeout: 1200 * time.Millisecond}
	}
	probeCtx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, baseURL+"/api/v1/health", nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var health struct {
		OK bool `json:"ok"`
	}
	return json.Unmarshal(body, &health) == nil && health.OK
}

// Status inspects local component state and optionally checks GitHub Releases (5 min cache unless forceRemote).
func (m *Manager) Status(ctx context.Context, checkRemote, forceRemote bool) (StackStatus, error) {
	paths := m.getPaths()
	components := map[string]ComponentStatus{}

	// 1. Spine.app
	bi := m.buildInfo()
	appPath, insideBundle := m.TargetAppBundle()
	displayAppPath := appPath
	if !insideBundle && !dirExists(appPath) && m.executablePath != "" {
		displayAppPath = m.executablePath
	}
	appComp := ComponentStatus{
		Name:           "app",
		Repo:           RepoApp,
		Installed:      true,
		Path:           displayAppPath,
		CurrentVersion: bi.Version,
		Commit:         bi.Commit,
	}
	if m.goos == "darwin" {
		if cs, err := m.inspectCodeSign(ctx, displayAppPath); err == nil {
			appComp.CodeSign = &cs
		}
	}
	components["app"] = appComp

	// 2. h8s
	h8sPath, h8sInstalled := m.resolveInstalledBin(paths.H8SBin, "h8s")
	h8sInit := fileExists(paths.H8SConfigFile())
	h8sComp := ComponentStatus{
		Name:        "h8s",
		Repo:        RepoH8S,
		Installed:   h8sInstalled,
		Path:        h8sPath,
		Initialized: &h8sInit,
	}
	if h8sInstalled {
		h8sComp.CurrentVersion, h8sComp.Commit = m.inspectCLIVersion(ctx, h8sPath)
		if m.goos == "darwin" {
			if cs, err := m.inspectCodeSign(ctx, h8sPath); err == nil {
				h8sComp.CodeSign = &cs
			}
		}
	}
	components["h8s"] = h8sComp

	// 3. h8c
	h8cPath, h8cInstalled := m.resolveInstalledBin(paths.H8CBin, "h8c", "hebi8xc")
	h8cSvcInstalled := m.goos == "darwin" && fileExists(m.h8cPlistPath())
	h8cSvcRunning := false
	if m.h8cClient != nil {
		probeCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		if _, err := m.h8cClient.Status(probeCtx); err == nil {
			h8cSvcRunning = true
		}
		cancel()
	}
	h8cComp := ComponentStatus{
		Name:             "h8c",
		Repo:             RepoH8C,
		Installed:        h8cInstalled,
		Path:             h8cPath,
		ServiceInstalled: &h8cSvcInstalled,
		ServiceRunning:   &h8cSvcRunning,
	}
	if h8cInstalled {
		h8cComp.CurrentVersion, h8cComp.Commit = m.inspectCLIVersion(ctx, h8cPath)
		if m.goos == "darwin" {
			if cs, err := m.inspectCodeSign(ctx, h8cPath); err == nil {
				h8cComp.CodeSign = &cs
			}
		}
	}
	components["h8c"] = h8cComp

	// 4. h8c-webchat (optional external WebChat browser capture plugin)
	wcPath, wcInstalled := m.resolveInstalledBin(paths.WebChatBin, "h8c-webchat")
	wcSvcInstalled := m.goos == "darwin" && fileExists(m.webchatPlistPath())
	wcSvcRunning := false
	if wcInstalled {
		wcSvcRunning = ProbeWebChatHealth(ctx, m.httpClient, paths.WebChatURL)
	}
	wcComp := ComponentStatus{
		Name:             "webchat",
		Repo:             RepoWebChat,
		Installed:        wcInstalled,
		Path:             wcPath,
		ServiceInstalled: &wcSvcInstalled,
		ServiceRunning:   &wcSvcRunning,
	}
	if wcInstalled {
		wcComp.CurrentVersion, wcComp.Commit = m.inspectCLIVersion(ctx, wcPath)
		if m.goos == "darwin" {
			if cs, err := m.inspectCodeSign(ctx, wcPath); err == nil {
				wcComp.CodeSign = &cs
			}
		}
	}
	components["webchat"] = wcComp

	applyRelease := func(key string, c ComponentStatus, rel releaseInfo) ComponentStatus {
		c.LatestVersion = rel.TagName
		if c.Installed {
			c.UpdateAvailable = UpdateAvailable(c.CurrentVersion, rel.TagName)
			if key == "webchat" && !c.UpdateAvailable {
				if _, needSafari := m.webchatSafariAppNeedsUpdate(ctx, rel, "", false, false); needSafari {
					c.UpdateAvailable = true
				}
			}
		}
		return c
	}

	var checkedAtMs int64
	if checkRemote {
		checkedAtMs = m.now().UnixMilli()
		var wg sync.WaitGroup
		var mu sync.Mutex
		for _, name := range []string{"app", "h8s", "h8c", "webchat"} {
			spec := componentSpecs[name]
			mu.Lock()
			cur := components[name]
			mu.Unlock()
			wg.Add(1)
			go func(key string, sp componentSpec, c ComponentStatus) {
				defer wg.Done()
				rel, err := m.resolveLatestRelease(ctx, sp, forceRemote)
				if err != nil {
					c.CheckError = err.Error()
				} else {
					c = applyRelease(key, c, rel)
				}
				mu.Lock()
				components[key] = c
				mu.Unlock()
			}(name, spec, cur)
		}
		wg.Wait()
	} else {
		for _, name := range []string{"app", "h8s", "h8c", "webchat"} {
			if entry, ok := m.getCachedRelease(componentSpecs[name].repo); ok {
				components[name] = applyRelease(name, components[name], entry.info)
			}
		}
	}

	return StackStatus{
		OS:          m.goos,
		Arch:        m.goarch,
		CheckedAtMs: checkedAtMs,
		Components:  components,
	}, nil
}

func (m *Manager) getCachedRelease(repo string) (cachedRelease, bool) {
	m.cacheMu.Lock()
	defer m.cacheMu.Unlock()
	entry, ok := m.cache[repo]
	if !ok || m.now().Sub(entry.fetchedAt) >= remoteCacheTTL {
		return cachedRelease{}, false
	}
	return entry, true
}

func (m *Manager) inspectCLIVersion(ctx context.Context, binPath string) (version, commit string) {
	vCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if out, err := m.runCmd(vCtx, nil, binPath, "version", "--json"); err == nil {
		if v, c := ParseCLIVersionOutput(string(out)); v != "" {
			return v, c
		}
	}
	if out, err := m.runCmd(vCtx, nil, binPath, "version"); err == nil {
		return ParseCLIVersionOutput(string(out))
	}
	return "", ""
}

// ParseCLIVersionOutput parses either JSON ({"version":"v0.2.1","commit":"..."})
// or plain text ("h8c v0.2.4\ncommit 3ab470beeb44\n...").
func ParseCLIVersionOutput(raw string) (version, commit string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", ""
	}
	if strings.HasPrefix(trimmed, "{") {
		var obj struct {
			Version string `json:"version"`
			Commit  string `json:"commit"`
		}
		if json.Unmarshal([]byte(trimmed), &obj) == nil && strings.TrimSpace(obj.Version) != "" {
			return strings.TrimSpace(obj.Version), strings.TrimSpace(obj.Commit)
		}
	}
	for i, line := range strings.Split(trimmed, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if i == 0 {
			if len(fields) >= 2 {
				version = fields[1]
			} else if len(fields) == 1 {
				version = fields[0]
			}
			continue
		}
		if len(fields) >= 2 && strings.EqualFold(fields[0], "commit") {
			commit = fields[1]
		}
	}
	return strings.TrimSpace(version), strings.TrimSpace(commit)
}

func fileExists(p string) bool {
	if strings.TrimSpace(p) == "" {
		return false
	}
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func dirExists(p string) bool {
	if strings.TrimSpace(p) == "" {
		return false
	}
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func isExecutableFile(p string) bool {
	if strings.TrimSpace(p) == "" {
		return false
	}
	st, err := os.Stat(p)
	return err == nil && !st.IsDir() && st.Mode()&0o111 != 0
}
