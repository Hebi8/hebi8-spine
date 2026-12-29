package stack

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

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
		// On macOS, when h8s is managed by Spine.app (bundled symlink), let the "app" update upgrade
		// Spine.app and its bundled h8s/spine atomically instead of clobbering the symlink with a standalone binary.
		targetApp, insideBundle := m.TargetAppBundle()
		skipBundledH8S := m.goos == "darwin" && m.isManagedBundledH8S() && (insideBundle || dirExists(targetApp))
		if m.IsH8SInstalled() && !skipBundledH8S {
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
		if r.SafariRestartNeeded {
			out.SafariRestartNeeded = true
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
	ver, _ := m.inspectCLIVersion(ctx, binPath)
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
	ver, _ := m.inspectCLIVersion(ctx, binPath)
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
	ver, _ := m.inspectCLIVersion(ctx, binPath)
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
	} else if resolved, err := filepath.EvalSymlinks(dstPath); err == nil && strings.Contains(filepath.ToSlash(filepath.Clean(resolved)), ".app/Contents/") {
		dstPath = filepath.Join(m.binDir, binName)
	}
	return dstPath, existingPath, installed
}

func (m *Manager) isManagedBundledH8S() bool {
	binPath, ok := m.resolveInstalledBin(m.getPaths().H8SBin, "h8s")
	if !ok {
		return false
	}
	if IsManagedSpineAppBinTarget(binPath, "h8s") {
		return true
	}
	info, err := os.Lstat(binPath)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		return false
	}
	target, err := os.Readlink(binPath)
	if err != nil {
		return false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(binPath), target)
	}
	return IsManagedSpineAppBinTarget(target, "h8s")
}

func (m *Manager) downloadVerifiedAsset(ctx context.Context, spec componentSpec, rel releaseInfo, archiveName, dir string) (string, error) {
	archiveAsset, ok := findAsset(rel.Assets, archiveName)
	if !ok {
		return "", fmt.Errorf("release %s missing asset %s", rel.TagName, archiveName)
	}
	checksumAsset, ok := findAsset(rel.Assets, "checksums.txt")
	if !ok {
		return "", fmt.Errorf("release %s missing checksums.txt", rel.TagName)
	}

	checksumPath := filepath.Join(dir, "checksums.txt")
	if err := m.downloadAsset(ctx, spec, rel.TagName, checksumAsset, checksumPath); err != nil {
		return "", fmt.Errorf("download checksums.txt: %w", err)
	}
	rawChecksums, err := os.ReadFile(checksumPath)
	if err != nil {
		return "", err
	}
	expectedSHA := ParseChecksums(string(rawChecksums))[archiveName]
	if expectedSHA == "" {
		return "", fmt.Errorf("checksums.txt missing entry for %s", archiveName)
	}

	archivePath := filepath.Join(dir, archiveName)
	if err := m.downloadAsset(ctx, spec, rel.TagName, archiveAsset, archivePath); err != nil {
		return "", fmt.Errorf("download %s: %w", archiveName, err)
	}
	// Verify SHA-256 strictly BEFORE extracting.
	if err := VerifyFileSHA256(archivePath, expectedSHA); err != nil {
		return "", err
	}
	return archivePath, nil
}

func (m *Manager) installCLI(ctx context.Context, spec componentSpec, requestedVersion string, force bool) (ComponentInstallResult, error) {
	rel, err := m.resolveRelease(ctx, spec, requestedVersion, force)
	if err != nil {
		return ComponentInstallResult{}, err
	}

	dstPath, existingPath, installed := m.resolveCLITarget(spec)
	var prevVer string
	if installed {
		prevVer, _ = m.inspectCLIVersion(ctx, existingPath)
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
		tmpDir, err := os.MkdirTemp("", "spine-stack-*")
		if err != nil {
			return ComponentInstallResult{}, err
		}
		defer os.RemoveAll(tmpDir)

		archivePath, err := m.downloadVerifiedAsset(ctx, spec, rel, archiveName, tmpDir)
		if err != nil {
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
			_, _ = m.runCmd(ctx, nil, "xattr", "-d", "com.apple.quarantine", stagedPath)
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
		if m.goos == "darwin" {
			appChanged, safariRestart, err := m.installWebChatSafariApp(ctx, spec, rel, requestedVersion, force, res.Changed)
			if err != nil {
				return ComponentInstallResult{}, err
			}
			if appChanged {
				res.Changed = true
				if res.InstalledVersion == "" {
					res.InstalledVersion = rel.TagName
				}
			}
			if safariRestart {
				res.SafariRestartNeeded = true
			}
		}
	}

	if res.Changed {
		if res.SafariRestartNeeded {
			res.Message = fmt.Sprintf("%s %s ready (restart Safari to release old extension handles)", spec.name, res.InstalledVersion)
		} else {
			res.Message = fmt.Sprintf("%s %s ready", spec.name, res.InstalledVersion)
		}
	} else {
		res.Message = fmt.Sprintf("%s already at %s", spec.name, res.InstalledVersion)
	}
	return res, nil
}

func (m *Manager) webchatSafariAppNeedsUpdate(
	ctx context.Context,
	rel releaseInfo,
	requestedVersion string,
	force, cliChanged bool,
) (string, bool) {
	if m.goos != "darwin" {
		return "", false
	}
	webchatAppPath := m.webchatAppBundlePath()
	if webchatAppPath == "" {
		return "", false
	}
	safariArchiveName := fmt.Sprintf("H8CWebChat-%s-darwin-%s.zip", rel.TagName, m.goarch)
	if _, ok := findAsset(rel.Assets, safariArchiveName); !ok {
		return "", false
	}
	existingAppVer := m.readBundleReleaseVersion(ctx, webchatAppPath)
	needed := force || cliChanged || !dirExists(webchatAppPath) ||
		UpdateAvailable(existingAppVer, rel.TagName) ||
		(strings.TrimSpace(requestedVersion) != "" && strings.TrimPrefix(existingAppVer, "v") != strings.TrimPrefix(rel.TagName, "v"))
	return safariArchiveName, needed
}

func (m *Manager) installWebChatSafariApp(
	ctx context.Context,
	spec componentSpec,
	rel releaseInfo,
	requestedVersion string,
	force, cliChanged bool,
) (bool, bool, error) {
	safariArchiveName, needed := m.webchatSafariAppNeedsUpdate(ctx, rel, requestedVersion, force, cliChanged)
	if !needed {
		return false, false, nil
	}
	webchatAppPath := m.webchatAppBundlePath()

	dlDir, err := os.MkdirTemp("", "spine-webchat-app-dl-*")
	if err != nil {
		return false, false, err
	}
	defer os.RemoveAll(dlDir)

	zipPath, err := m.downloadVerifiedAsset(ctx, spec, rel, safariArchiveName, dlDir)
	if err != nil {
		return false, false, err
	}

	parentDir := filepath.Dir(webchatAppPath)
	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		return false, false, err
	}
	stageDir, err := os.MkdirTemp(parentDir, ".H8CWebChat.stage-*")
	if err != nil {
		return false, false, fmt.Errorf("create H8CWebChat.app staging dir in %s: %w", parentDir, err)
	}
	defer os.RemoveAll(stageDir)

	if out, err := m.runCmd(ctx, nil, "ditto", "-x", "-k", "--noqtn", zipPath, stageDir); err != nil {
		return false, false, fmt.Errorf("ditto extract %s: %w (%s)", safariArchiveName, err, strings.TrimSpace(string(out)))
	}

	stagedApp := filepath.Join(stageDir, "H8CWebChat.app")
	if !dirExists(stagedApp) {
		return false, false, fmt.Errorf("extracted archive %s does not contain H8CWebChat.app", safariArchiveName)
	}

	if _, err := m.verifyStagedBundleSignature(ctx, webchatAppPath, stagedApp, WebChatAppCodeSignIdentifier, true); err != nil {
		return false, false, err
	}
	_, _ = m.runCmd(ctx, nil, "xattr", "-dr", "com.apple.quarantine", stagedApp)

	safariRestart, err := m.swapAndRetireAppBundle(ctx, stagedApp, webchatAppPath, false)
	if err != nil {
		return false, false, err
	}
	return true, safariRestart, nil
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
	dlDir, err := os.MkdirTemp("", "spine-app-dl-*")
	if err != nil {
		return ComponentInstallResult{}, err
	}
	defer os.RemoveAll(dlDir)

	zipPath, err := m.downloadVerifiedAsset(ctx, spec, rel, archiveName, dlDir)
	if err != nil {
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

	if out, err := m.runCmd(ctx, nil, "ditto", "-x", "-k", "--noqtn", zipPath, stageDir); err != nil {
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
	_, _ = m.runCmd(ctx, nil, "xattr", "-dr", "com.apple.quarantine", stagedApp)

	safariRestart, err := m.swapAndRetireAppBundle(ctx, stagedApp, targetApp, insideBundle)
	if err != nil {
		return ComponentInstallResult{}, err
	}

	res.Changed = true
	res.InstalledVersion = rel.TagName
	res.RelaunchScheduled = insideBundle
	res.SafariRestartNeeded = safariRestart
	if res.SafariRestartNeeded {
		res.Message = fmt.Sprintf("Spine.app updated to %s (restart Safari to release old extension handles)", rel.TagName)
	} else {
		res.Message = fmt.Sprintf("Spine.app updated to %s", rel.TagName)
	}

	if m.onAppInstalled != nil {
		m.onAppInstalled(targetApp)
	}
	return res, nil
}

func randHex(nBytes int) string {
	buf := make([]byte, nBytes)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}
