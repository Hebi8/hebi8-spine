package stack

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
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
	Target            string           `json:"target"`
	Changed           bool             `json:"changed"`
	InstalledVersion  string           `json:"installed_version,omitempty"`
	PreviousVersion   string           `json:"previous_version,omitempty"`
	Path              string           `json:"path,omitempty"`
	CodeSign          *CodeSignSummary `json:"codesign,omitempty"`
	Initialized       bool             `json:"initialized,omitempty"`
	ServiceStarted    bool             `json:"service_started,omitempty"`
	RelaunchScheduled bool             `json:"relaunch_scheduled,omitempty"`
	Message           string           `json:"message,omitempty"`
}

type InstallResult struct {
	OK                bool                     `json:"ok"`
	Target            string                   `json:"target"`
	RelaunchScheduled bool                     `json:"relaunch_scheduled,omitempty"`
	AppPath           string                   `json:"app_path,omitempty"`
	Results           []ComponentInstallResult `json:"results"`
}

type releaseAsset struct {
	Name        string
	DownloadURL string
	APIURL      string
	UsedGH      bool
}

type releaseInfo struct {
	TagName string
	Assets  []releaseAsset
	UsedGH  bool
}

type cachedRelease struct {
	info      releaseInfo
	fetchedAt time.Time
}

type componentSpec struct {
	name      string
	binName   string
	repo      string
	preferGH  bool
	signID    string
	assetName func(tag, goos, goarch string) string
}

var componentSpecs = map[string]componentSpec{
	"app": {
		name:     "app",
		repo:     RepoApp,
		preferGH: false,
		signID:   "com.hebi8.spine-client",
		assetName: func(tag, _, goarch string) string {
			return fmt.Sprintf("Spine-%s-darwin-%s.zip", tag, goarch)
		},
	},
	"h8s": {
		name:     "h8s",
		binName:  "h8s",
		repo:     RepoH8S,
		preferGH: false,
		signID:   "io.github.hebi8.h8s",
		assetName: func(tag, goos, goarch string) string {
			return fmt.Sprintf("h8s_%s_%s_%s.tar.gz", tag, goos, goarch)
		},
	},
	"h8c": {
		name:     "h8c",
		binName:  "h8c",
		repo:     RepoH8C,
		preferGH: false,
		signID:   "io.github.hebi8.h8c",
		assetName: func(tag, goos, goarch string) string {
			return fmt.Sprintf("h8c_%s_%s_%s.tar.gz", tag, goos, goarch)
		},
	},
	"webchat": {
		name:     "webchat",
		binName:  "h8c-webchat",
		repo:     RepoWebChat,
		preferGH: false,
		signID:   "io.github.hebi8.h8c-webchat",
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

func (m *Manager) probeWebChatHealth(ctx context.Context) bool {
	baseURL := strings.TrimRight(strings.TrimSpace(m.getPaths().WebChatURL), "/")
	if baseURL == "" {
		baseURL = config.DefaultWebChatURL
	}
	probeCtx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, baseURL+"/api/v1/health", nil)
	if err != nil {
		return false
	}
	resp, err := m.httpClient.Do(req)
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
		h8sComp.CurrentVersion, h8sComp.Commit = m.inspectCLIVersion(ctx, h8sPath, true)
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
		h8cComp.CurrentVersion, h8cComp.Commit = m.inspectCLIVersion(ctx, h8cPath, true)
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
		wcSvcRunning = m.probeWebChatHealth(ctx)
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
		wcComp.CurrentVersion, wcComp.Commit = m.inspectCLIVersion(ctx, wcPath, true)
		if m.goos == "darwin" {
			if cs, err := m.inspectCodeSign(ctx, wcPath); err == nil {
				wcComp.CodeSign = &cs
			}
		}
	}
	components["webchat"] = wcComp

	var checkedAtMs int64
	if checkRemote {
		checkedAtMs = m.now().UnixMilli()
		var wg sync.WaitGroup
		var mu sync.Mutex
		for _, name := range []string{"app", "h8s", "h8c", "webchat"} {
			spec := componentSpecs[name]
			wg.Add(1)
			go func(key string, sp componentSpec) {
				defer wg.Done()
				rel, err := m.resolveLatestRelease(ctx, sp, forceRemote)
				mu.Lock()
				defer mu.Unlock()
				c := components[key]
				if err != nil {
					c.CheckError = err.Error()
				} else {
					c.LatestVersion = rel.TagName
					if c.Installed {
						c.UpdateAvailable = UpdateAvailable(c.CurrentVersion, rel.TagName)
					}
				}
				components[key] = c
			}(name, spec)
		}
		wg.Wait()
	}

	return StackStatus{
		OS:          m.goos,
		Arch:        m.goarch,
		CheckedAtMs: checkedAtMs,
		Components:  components,
	}, nil
}

func (m *Manager) inspectCLIVersion(ctx context.Context, binPath string, tryJSON bool) (version, commit string) {
	vCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if tryJSON {
		if out, err := m.runCmd(vCtx, nil, binPath, "version", "--json"); err == nil {
			v, c := ParseCLIVersionOutput(string(out))
			if v != "" {
				return v, c
			}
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

func (m *Manager) Install(ctx context.Context, req InstallRequest) (InstallResult, error) {
	m.mutMu.Lock()
	defer m.mutMu.Unlock()

	target := strings.ToLower(strings.TrimSpace(req.Target))
	if target == "" {
		target = "all"
	}
	action := strings.ToLower(strings.TrimSpace(req.Action))

	if action == "init" {
		if target != "h8s" {
			return InstallResult{}, fmt.Errorf("action %q is only supported for target h8s", action)
		}
		res, err := m.initH8S(ctx)
		if err != nil {
			return InstallResult{}, err
		}
		return InstallResult{OK: true, Target: "h8s", Results: []ComponentInstallResult{res}}, nil
	}

	if action == "start_service" {
		switch target {
		case "h8c":
			res, err := m.startH8CService(ctx)
			if err != nil {
				return InstallResult{}, err
			}
			return InstallResult{OK: true, Target: "h8c", Results: []ComponentInstallResult{res}}, nil
		case "webchat":
			res, err := m.startWebChatService(ctx)
			if err != nil {
				return InstallResult{}, err
			}
			return InstallResult{OK: true, Target: "webchat", Results: []ComponentInstallResult{res}}, nil
		default:
			return InstallResult{}, fmt.Errorf("action %q is only supported for target h8c or webchat", action)
		}
	}

	var targets []string
	switch target {
	case "h8s", "h8c", "webchat", "app":
		targets = []string{target}
	case "all":
		// "all" only updates already-installed components (never auto-installing optional h8c or webchat).
		if m.IsH8SInstalled() {
			targets = append(targets, "h8s")
		}
		if m.IsH8CInstalled() {
			targets = append(targets, "h8c")
		}
		if m.IsWebChatInstalled() {
			targets = append(targets, "webchat")
		}
		if m.goos == "darwin" {
			targets = append(targets, "app")
		}
	default:
		return InstallResult{}, fmt.Errorf("unsupported install target %q (expected h8s, h8c, webchat, app, or all)", target)
	}

	out := InstallResult{OK: true, Target: target, Results: make([]ComponentInstallResult, 0, len(targets))}
	for _, t := range targets {
		var (
			r   ComponentInstallResult
			err error
		)
		switch t {
		case "h8s", "h8c", "webchat":
			r, err = m.installCLI(ctx, componentSpecs[t], req.Version, req.Force)
		case "app":
			r, err = m.installApp(ctx, req.Version, req.Force)
			if err == nil && r.RelaunchScheduled {
				out.RelaunchScheduled = true
				out.AppPath = r.Path
			}
		}
		if err != nil {
			return InstallResult{}, fmt.Errorf("%s: %w", t, err)
		}
		out.Results = append(out.Results, r)
	}
	return out, nil
}

func (m *Manager) initH8S(ctx context.Context) (ComponentInstallResult, error) {
	paths := m.getPaths()
	binPath, ok := m.resolveInstalledBin(paths.H8SBin, "h8s")
	if !ok {
		return ComponentInstallResult{}, errors.New("h8s is not installed yet")
	}
	ver, _ := m.inspectCLIVersion(ctx, binPath, true)
	if fileExists(paths.H8SConfigFile()) {
		return ComponentInstallResult{
			Target:           "h8s",
			Changed:          false,
			InstalledVersion: ver,
			PreviousVersion:  ver,
			Path:             binPath,
			Initialized:      true,
			Message:          "h8s already initialized",
		}, nil
	}
	env := []string{
		"H8S_CONFIG_DIR=" + paths.H8SConfigDir,
		"H8S_DATA_DIR=" + paths.H8SDataDir,
		"H8S_CACHE_DIR=" + paths.H8SCacheDir,
	}
	if out, err := m.runCmd(ctx, env, binPath, "init"); err != nil {
		return ComponentInstallResult{}, fmt.Errorf("h8s init failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	m.setH8SBin(binPath)
	if m.onH8SInstalled != nil {
		m.onH8SInstalled(binPath)
	}
	return ComponentInstallResult{
		Target:           "h8s",
		Changed:          true,
		InstalledVersion: ver,
		PreviousVersion:  ver,
		Path:             binPath,
		Initialized:      true,
		Message:          "h8s initialized",
	}, nil
}

func (m *Manager) startH8CService(ctx context.Context) (ComponentInstallResult, error) {
	paths := m.getPaths()
	binPath, ok := m.resolveInstalledBin(paths.H8CBin, "h8c", "hebi8xc")
	if !ok {
		return ComponentInstallResult{}, errors.New("h8c is not installed yet")
	}
	if err := m.ensureH8CLaunchAgent(ctx, binPath); err != nil {
		return ComponentInstallResult{}, err
	}
	ver, _ := m.inspectCLIVersion(ctx, binPath, true)
	return ComponentInstallResult{
		Target:           "h8c",
		Changed:          true,
		InstalledVersion: ver,
		PreviousVersion:  ver,
		Path:             binPath,
		ServiceStarted:   true,
		Message:          "h8c service started",
	}, nil
}

func (m *Manager) startWebChatService(ctx context.Context) (ComponentInstallResult, error) {
	binPath, ok := m.ResolveWebChatBin()
	if !ok {
		return ComponentInstallResult{}, errors.New("h8c-webchat is not installed yet")
	}
	if err := m.ensureWebChatLaunchAgent(ctx, binPath); err != nil {
		return ComponentInstallResult{}, err
	}
	ver, _ := m.inspectCLIVersion(ctx, binPath, true)
	return ComponentInstallResult{
		Target:           "webchat",
		Changed:          true,
		InstalledVersion: ver,
		PreviousVersion:  ver,
		Path:             binPath,
		ServiceStarted:   true,
		Message:          "h8c-webchat service started",
	}, nil
}

func (m *Manager) resolveCLITarget(spec componentSpec) (dstPath, existingPath string, installed bool) {
	paths := m.getPaths()
	binName := spec.binName
	if binName == "" {
		binName = spec.name
	}
	dstPath = filepath.Join(m.binDir, binName)
	switch spec.name {
	case "h8s":
		existingPath, installed = m.resolveInstalledBin(paths.H8SBin, "h8s")
		if c := strings.TrimSpace(paths.H8SBin); filepath.IsAbs(c) {
			dstPath = c
		} else if installed && existingPath != "" {
			dstPath = existingPath
		}
	case "h8c":
		existingPath, installed = m.resolveInstalledBin(paths.H8CBin, "h8c", "hebi8xc")
		if c := strings.TrimSpace(paths.H8CBin); filepath.IsAbs(c) {
			dstPath = c
		} else if installed && existingPath != "" {
			dstPath = existingPath
		}
	case "webchat":
		existingPath, installed = m.resolveInstalledBin(paths.WebChatBin, "h8c-webchat")
		if c := strings.TrimSpace(paths.WebChatBin); filepath.IsAbs(c) {
			dstPath = c
		} else if installed && existingPath != "" {
			dstPath = existingPath
		}
	default:
		existingPath, installed = m.resolveInstalledBin(dstPath, binName)
	}
	// Never overwrite a binary sealed inside a macOS .app bundle; install standalone CLI in binDir instead.
	if strings.Contains(filepath.ToSlash(filepath.Clean(dstPath)), ".app/Contents/") {
		dstPath = filepath.Join(m.binDir, binName)
	}
	return dstPath, existingPath, installed
}

func (m *Manager) installCLI(ctx context.Context, spec componentSpec, requestedVersion string, force bool) (ComponentInstallResult, error) {
	rel, err := m.resolveRelease(ctx, spec, requestedVersion, force)
	if err != nil {
		return ComponentInstallResult{}, err
	}

	dstPath, existingPath, installed := m.resolveCLITarget(spec)
	var prevVer string
	if installed {
		prevVer, _ = m.inspectCLIVersion(ctx, existingPath, true)
	}

	needDownload := force || !installed || UpdateAvailable(prevVer, rel.TagName) || (strings.TrimSpace(requestedVersion) != "" && prevVer != rel.TagName)
	activePath := dstPath
	if !needDownload && installed && existingPath != "" {
		activePath = existingPath
	}

	res := ComponentInstallResult{
		Target:          spec.name,
		PreviousVersion: prevVer,
		Path:            activePath,
	}

	if needDownload {
		archiveName := spec.assetName(rel.TagName, m.goos, m.goarch)
		archiveAsset, ok := findAsset(rel.Assets, archiveName)
		if !ok {
			return ComponentInstallResult{}, fmt.Errorf("release %s missing asset %s", rel.TagName, archiveName)
		}
		checksumAsset, ok := findAsset(rel.Assets, "checksums.txt")
		if !ok {
			return ComponentInstallResult{}, fmt.Errorf("release %s missing checksums.txt", rel.TagName)
		}

		tmpDir, err := os.MkdirTemp("", "spine-stack-*")
		if err != nil {
			return ComponentInstallResult{}, err
		}
		defer os.RemoveAll(tmpDir)

		checksumPath := filepath.Join(tmpDir, "checksums.txt")
		if err := m.downloadAsset(ctx, spec, rel.TagName, checksumAsset, checksumPath); err != nil {
			return ComponentInstallResult{}, fmt.Errorf("download checksums.txt: %w", err)
		}
		rawChecksums, err := os.ReadFile(checksumPath)
		if err != nil {
			return ComponentInstallResult{}, err
		}
		checksums := ParseChecksums(string(rawChecksums))
		expectedSHA := checksums[archiveName]
		if expectedSHA == "" {
			return ComponentInstallResult{}, fmt.Errorf("checksums.txt missing entry for %s", archiveName)
		}

		archivePath := filepath.Join(tmpDir, archiveName)
		if err := m.downloadAsset(ctx, spec, rel.TagName, archiveAsset, archivePath); err != nil {
			return ComponentInstallResult{}, fmt.Errorf("download %s: %w", archiveName, err)
		}
		// Verify SHA-256 strictly BEFORE untarring!
		if err := VerifyFileSHA256(archivePath, expectedSHA); err != nil {
			return ComponentInstallResult{}, err
		}

		targetDir := filepath.Dir(dstPath)
		if err := os.MkdirAll(targetDir, 0o755); err != nil {
			return ComponentInstallResult{}, err
		}
		binName := spec.binName
		if binName == "" {
			binName = spec.name
		}
		stagedPath := filepath.Join(targetDir, fmt.Sprintf(".%s.stage.%s", binName, randHex(6)))
		defer os.Remove(stagedPath)

		if err := extractSingleBinaryFromTarGz(archivePath, binName, stagedPath); err != nil {
			return ComponentInstallResult{}, err
		}

		sigBasePath := dstPath
		if installed && existingPath != "" {
			sigBasePath = existingPath
		}
		cs, err := m.prepareStagedBinarySignature(ctx, sigBasePath, stagedPath, spec.signID)
		if err != nil {
			return ComponentInstallResult{}, err
		}
		if m.goos == "darwin" {
			res.CodeSign = &cs
		}

		if err := os.Rename(stagedPath, dstPath); err != nil {
			return ComponentInstallResult{}, fmt.Errorf("install %s: %w", dstPath, err)
		}
		res.Changed = true
		res.InstalledVersion = rel.TagName
	} else {
		res.InstalledVersion = prevVer
		if m.goos == "darwin" {
			if cs, err := m.inspectCodeSign(ctx, existingPath); err == nil {
				res.CodeSign = &cs
			}
		}
	}

	switch spec.name {
	case "h8s":
		m.setH8SBin(activePath)
		if m.onH8SInstalled != nil {
			m.onH8SInstalled(activePath)
		}
		paths := m.getPaths()
		if !fileExists(paths.H8SConfigFile()) {
			env := []string{
				"H8S_CONFIG_DIR=" + paths.H8SConfigDir,
				"H8S_DATA_DIR=" + paths.H8SDataDir,
				"H8S_CACHE_DIR=" + paths.H8SCacheDir,
			}
			if out, ierr := m.runCmd(ctx, env, activePath, "init"); ierr != nil {
				return ComponentInstallResult{}, fmt.Errorf("h8s init failed: %w (%s)", ierr, strings.TrimSpace(string(out)))
			}
			res.Initialized = true
			res.Changed = true
		}
	case "h8c":
		m.setH8CBin(activePath)
		if m.onH8CInstalled != nil {
			m.onH8CInstalled(activePath)
		} else if res.Changed {
			rCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			_, _ = m.runCmd(rCtx, nil, activePath, "setup", "--refresh", "--json")
			cancel()
		}
		if m.goos == "darwin" && res.Changed {
			if err := m.ensureH8CLaunchAgent(ctx, activePath); err != nil {
				return ComponentInstallResult{}, err
			}
			res.ServiceStarted = true
		}
	case "webchat":
		m.setWebChatBin(activePath)
		if m.onWebChatInstalled != nil {
			m.onWebChatInstalled(activePath)
		}
		if m.goos == "darwin" && res.Changed {
			if err := m.ensureWebChatLaunchAgent(ctx, activePath); err != nil {
				return ComponentInstallResult{}, err
			}
			res.ServiceStarted = true
		}
	}

	if res.Changed {
		res.Message = fmt.Sprintf("%s %s ready", spec.name, res.InstalledVersion)
	} else {
		res.Message = fmt.Sprintf("%s already at %s", spec.name, res.InstalledVersion)
	}
	return res, nil
}

func (m *Manager) installApp(ctx context.Context, requestedVersion string, force bool) (ComponentInstallResult, error) {
	if m.goos != "darwin" {
		return ComponentInstallResult{}, errors.New("Spine.app self-update is only supported on macOS")
	}
	spec := componentSpecs["app"]
	rel, err := m.resolveRelease(ctx, spec, requestedVersion, force)
	if err != nil {
		return ComponentInstallResult{}, err
	}

	curVer := m.buildInfo().Version
	targetApp, insideBundle := m.TargetAppBundle()
	res := ComponentInstallResult{
		Target:          "app",
		PreviousVersion: curVer,
		Path:            targetApp,
	}

	needDownload := force || UpdateAvailable(curVer, rel.TagName) || (strings.TrimSpace(requestedVersion) != "" && curVer != rel.TagName)
	if !needDownload {
		res.InstalledVersion = curVer
		res.Message = fmt.Sprintf("Spine.app already at %s", curVer)
		return res, nil
	}

	archiveName := spec.assetName(rel.TagName, m.goos, m.goarch)
	archiveAsset, ok := findAsset(rel.Assets, archiveName)
	if !ok {
		return ComponentInstallResult{}, fmt.Errorf("release %s missing asset %s", rel.TagName, archiveName)
	}
	checksumAsset, ok := findAsset(rel.Assets, "checksums.txt")
	if !ok {
		return ComponentInstallResult{}, fmt.Errorf("release %s missing checksums.txt", rel.TagName)
	}

	dlDir, err := os.MkdirTemp("", "spine-app-dl-*")
	if err != nil {
		return ComponentInstallResult{}, err
	}
	defer os.RemoveAll(dlDir)

	checksumPath := filepath.Join(dlDir, "checksums.txt")
	if err := m.downloadAsset(ctx, spec, rel.TagName, checksumAsset, checksumPath); err != nil {
		return ComponentInstallResult{}, fmt.Errorf("download checksums.txt: %w", err)
	}
	rawChecksums, err := os.ReadFile(checksumPath)
	if err != nil {
		return ComponentInstallResult{}, err
	}
	checksums := ParseChecksums(string(rawChecksums))
	expectedSHA := checksums[archiveName]
	if expectedSHA == "" {
		return ComponentInstallResult{}, fmt.Errorf("checksums.txt missing entry for %s", archiveName)
	}

	zipPath := filepath.Join(dlDir, archiveName)
	if err := m.downloadAsset(ctx, spec, rel.TagName, archiveAsset, zipPath); err != nil {
		return ComponentInstallResult{}, fmt.Errorf("download %s: %w", archiveName, err)
	}
	if err := VerifyFileSHA256(zipPath, expectedSHA); err != nil {
		return ComponentInstallResult{}, err
	}

	parentDir := filepath.Dir(targetApp)
	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		return ComponentInstallResult{}, err
	}
	stageDir, err := os.MkdirTemp(parentDir, ".Spine.stage-*")
	if err != nil {
		return ComponentInstallResult{}, fmt.Errorf("create app staging dir in %s: %w", parentDir, err)
	}
	defer os.RemoveAll(stageDir)

	if out, err := m.runCmd(ctx, nil, "ditto", "-x", "-k", zipPath, stageDir); err != nil {
		return ComponentInstallResult{}, fmt.Errorf("ditto extract %s: %w (%s)", archiveName, err, strings.TrimSpace(string(out)))
	}

	stagedApp := filepath.Join(stageDir, "Spine.app")
	if !dirExists(stagedApp) {
		return ComponentInstallResult{}, fmt.Errorf("extracted archive %s does not contain Spine.app", archiveName)
	}

	cs, err := m.verifyStagedAppBundleSignature(ctx, targetApp, stagedApp)
	if err != nil {
		return ComponentInstallResult{}, err
	}
	res.CodeSign = &cs

	backupPath := filepath.Join(parentDir, fmt.Sprintf(".Spine.app.old.%s", randHex(6)))
	hadExisting := dirExists(targetApp)
	if hadExisting {
		if err := os.Rename(targetApp, backupPath); err != nil {
			return ComponentInstallResult{}, fmt.Errorf("move existing Spine.app aside: %w", err)
		}
	}
	if err := os.Rename(stagedApp, targetApp); err != nil {
		if hadExisting {
			_ = os.Rename(backupPath, targetApp)
		}
		return ComponentInstallResult{}, fmt.Errorf("swap staged Spine.app into place: %w", err)
	}
	if hadExisting {
		_ = os.RemoveAll(backupPath)
	}

	res.Changed = true
	res.InstalledVersion = rel.TagName
	res.RelaunchScheduled = insideBundle
	res.Message = fmt.Sprintf("Spine.app updated to %s", rel.TagName)

	if m.onAppInstalled != nil {
		m.onAppInstalled(targetApp)
	}
	return res, nil
}

func (m *Manager) resolveLatestRelease(ctx context.Context, spec componentSpec, force bool) (releaseInfo, error) {
	if !force {
		m.cacheMu.Lock()
		if entry, ok := m.cache[spec.repo]; ok && m.now().Sub(entry.fetchedAt) < remoteCacheTTL {
			m.cacheMu.Unlock()
			return entry.info, nil
		}
		m.cacheMu.Unlock()
	}
	info, err := m.fetchReleaseUncached(ctx, spec, "")
	if err != nil {
		return releaseInfo{}, err
	}
	m.cacheMu.Lock()
	m.cache[spec.repo] = cachedRelease{info: info, fetchedAt: m.now()}
	m.cacheMu.Unlock()
	return info, nil
}

func (m *Manager) resolveRelease(ctx context.Context, spec componentSpec, version string, force bool) (releaseInfo, error) {
	version = strings.TrimSpace(version)
	if version == "" {
		return m.resolveLatestRelease(ctx, spec, force)
	}
	return m.fetchReleaseUncached(ctx, spec, version)
}

func (m *Manager) fetchReleaseUncached(ctx context.Context, spec componentSpec, tag string) (releaseInfo, error) {
	if spec.preferGH {
		if info, err := m.fetchReleaseViaGH(ctx, spec.repo, tag); err == nil {
			return info, nil
		} else {
			httpInfo, herr := m.fetchReleaseViaHTTPS(ctx, spec.repo, tag)
			if herr == nil {
				return httpInfo, nil
			}
			return releaseInfo{}, fmt.Errorf("gh (%v); https (%w)", err, herr)
		}
	}
	if info, err := m.fetchReleaseViaHTTPS(ctx, spec.repo, tag); err == nil {
		return info, nil
	} else {
		ghInfo, gerr := m.fetchReleaseViaGH(ctx, spec.repo, tag)
		if gerr == nil {
			return ghInfo, nil
		}
		return releaseInfo{}, fmt.Errorf("https (%v); gh (%w)", err, gerr)
	}
}

func (m *Manager) githubToken() string {
	if tok := strings.TrimSpace(m.getenv("GITHUB_TOKEN")); tok != "" {
		return tok
	}
	return strings.TrimSpace(m.getenv("GH_TOKEN"))
}

func (m *Manager) fetchReleaseViaHTTPS(ctx context.Context, repo, tag string) (releaseInfo, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/releases/latest", m.apiBaseURL, repo)
	if tag != "" {
		endpoint = fmt.Sprintf("%s/repos/%s/releases/tags/%s", m.apiBaseURL, repo, tag)
	}
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return releaseInfo{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "hebi8-spine-desktop")
	if tok := m.githubToken(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return releaseInfo{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return releaseInfo{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return releaseInfo{}, fmt.Errorf("GitHub API HTTP %d", resp.StatusCode)
	}
	var payload struct {
		TagName string `json:"tag_name"`
		Assets  []struct {
			Name               string `json:"name"`
			URL                string `json:"url"`
			BrowserDownloadURL string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return releaseInfo{}, err
	}
	if strings.TrimSpace(payload.TagName) == "" {
		return releaseInfo{}, errors.New("empty release tag_name")
	}
	assets := make([]releaseAsset, 0, len(payload.Assets))
	for _, a := range payload.Assets {
		assets = append(assets, releaseAsset{
			Name:        a.Name,
			DownloadURL: a.BrowserDownloadURL,
			APIURL:      a.URL,
		})
	}
	return releaseInfo{TagName: strings.TrimSpace(payload.TagName), Assets: assets}, nil
}

func (m *Manager) fetchReleaseViaGH(ctx context.Context, repo, tag string) (releaseInfo, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	args := []string{"release", "view"}
	if tag != "" {
		args = append(args, tag)
	}
	args = append(args, "-R", repo, "--json", "tagName,assets")
	out, err := m.runCmd(reqCtx, nil, "gh", args...)
	if err != nil {
		return releaseInfo{}, fmt.Errorf("gh release view: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	var payload struct {
		TagName string `json:"tagName"`
		Assets  []struct {
			Name   string `json:"name"`
			URL    string `json:"url"`
			APIURL string `json:"apiUrl"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(out, &payload); err != nil {
		return releaseInfo{}, err
	}
	if strings.TrimSpace(payload.TagName) == "" {
		return releaseInfo{}, errors.New("gh release view returned empty tagName")
	}
	assets := make([]releaseAsset, 0, len(payload.Assets))
	for _, a := range payload.Assets {
		assets = append(assets, releaseAsset{
			Name:        a.Name,
			DownloadURL: a.URL,
			APIURL:      a.APIURL,
			UsedGH:      true,
		})
	}
	return releaseInfo{TagName: strings.TrimSpace(payload.TagName), Assets: assets, UsedGH: true}, nil
}

func (m *Manager) downloadAsset(ctx context.Context, spec componentSpec, tag string, asset releaseAsset, destPath string) error {
	if spec.preferGH || asset.UsedGH {
		if err := m.downloadAssetViaGH(ctx, spec.repo, tag, asset.Name, destPath); err == nil {
			return nil
		} else if asset.DownloadURL == "" && asset.APIURL == "" {
			return err
		}
	}
	downloadURL := asset.DownloadURL
	useAPI := false
	if spec.preferGH && m.githubToken() != "" && asset.APIURL != "" {
		downloadURL = asset.APIURL
		useAPI = true
	}
	if downloadURL == "" {
		return fmt.Errorf("no download URL for asset %s", asset.Name)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "hebi8-spine-desktop")
	if useAPI {
		req.Header.Set("Accept", "application/octet-stream")
	}
	if tok := m.githubToken(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("download %s HTTP %d", asset.Name, resp.StatusCode)
	}
	limit := int64(maxArchiveBytes)
	if asset.Name == "checksums.txt" {
		limit = maxChecksumBytes
	}
	f, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(f, io.LimitReader(resp.Body, limit))
	closeErr := f.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func (m *Manager) downloadAssetViaGH(ctx context.Context, repo, tag, assetName, destPath string) error {
	out, err := m.runCmd(ctx, nil, "gh", "release", "download", tag, "-R", repo, "-p", assetName, "-O", destPath)
	if err != nil {
		return fmt.Errorf("gh release download %s: %w (%s)", assetName, err, strings.TrimSpace(string(out)))
	}
	if !fileExists(destPath) {
		return fmt.Errorf("gh release download did not produce %s", destPath)
	}
	return nil
}

func findAsset(assets []releaseAsset, name string) (releaseAsset, bool) {
	for _, a := range assets {
		if a.Name == name {
			return a, true
		}
	}
	return releaseAsset{}, false
}

// ParseChecksums parses standard sha256sum / shasum -a 256 output lines.
func ParseChecksums(raw string) map[string]string {
	out := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(raw))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		hash := strings.ToLower(strings.TrimSpace(fields[0]))
		name := strings.TrimPrefix(strings.TrimSpace(fields[1]), "*")
		name = path.Base(strings.ReplaceAll(name, "\\", "/"))
		if len(hash) == 64 && name != "" {
			out[name] = hash
		}
	}
	return out
}

// VerifyFileSHA256 verifies a file's SHA-256 digest against an expected lowercase hex string.
func VerifyFileSHA256(filePath, expectedHex string) error {
	f, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	actual := hex.EncodeToString(h.Sum(nil))
	want := strings.ToLower(strings.TrimSpace(expectedHex))
	if actual != want {
		return fmt.Errorf("sha256 mismatch for %s: got %s, want %s", filepath.Base(filePath), actual, want)
	}
	return nil
}

func extractSingleBinaryFromTarGz(archivePath, binaryName, destPath string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("open gzip %s: %w", filepath.Base(archivePath), err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar %s: %w", filepath.Base(archivePath), err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		clean := path.Clean(strings.ReplaceAll(hdr.Name, "\\", "/"))
		if strings.HasPrefix(clean, "..") || strings.Contains(clean, "/../") {
			continue
		}
		if path.Base(clean) != binaryName {
			continue
		}
		outFile, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
		if err != nil {
			return err
		}
		n, copyErr := io.Copy(outFile, io.LimitReader(tr, maxBinaryBytes+1))
		closeErr := outFile.Close()
		if copyErr != nil {
			_ = os.Remove(destPath)
			return copyErr
		}
		if closeErr != nil {
			_ = os.Remove(destPath)
			return closeErr
		}
		if n > maxBinaryBytes {
			_ = os.Remove(destPath)
			return fmt.Errorf("extracted binary %s exceeds max allowed size", binaryName)
		}
		return os.Chmod(destPath, 0o755)
	}
	return fmt.Errorf("binary %q not found in archive %s", binaryName, filepath.Base(archivePath))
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

func randHex(nBytes int) string {
	buf := make([]byte, nBytes)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}
