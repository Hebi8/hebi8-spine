// Package update installs verified release archives in place.
package update

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/Hebi8/hebi8-spine/internal/buildinfo"
)

type Options struct {
	Check, Force              bool
	Version, CodeSignIdentity string
}

type Result struct {
	CurrentVersion   string   `json:"current_version"`
	CurrentCommit    string   `json:"current_commit"`
	TargetVersion    string   `json:"target_version"`
	UpdateAvailable  bool     `json:"update_available"`
	UpToDate         bool     `json:"up_to_date"`
	Updated          bool     `json:"updated"`
	CheckOnly        bool     `json:"check_only,omitempty"`
	Executable       string   `json:"executable,omitempty"`
	Asset            string   `json:"asset,omitempty"`
	SHA256           string   `json:"sha256,omitempty"`
	CodeSigned       bool     `json:"codesigned,omitempty"`
	CodeSignIdentity string   `json:"codesign_identity,omitempty"`
	Notes            []string `json:"notes,omitempty"`
}

type Updater struct {
	APIBase               string
	AllowLoopbackHTTP     bool
	DataDir, GOOS, GOARCH string
	Current               buildinfo.Info
	ExecPath              func() (string, error)
	codesign              func(context.Context, ...string) ([]byte, error)
	maxArchive, maxBinary int64
}

func New(dataDir string, current buildinfo.Info) *Updater {
	return &Updater{
		APIBase: DefaultAPIBase, DataDir: dataDir, Current: current,
		GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, ExecPath: os.Executable,
		maxArchive: 128 << 20, maxBinary: 256 << 20,
		codesign: func(ctx context.Context, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, "codesign", args...).CombinedOutput()
		},
	}
}

func (u *Updater) Run(ctx context.Context, opts Options) (Result, error) {
	cur := ClassifyBuild(u.Current.Version, u.Current.Commit)
	res := Result{CurrentVersion: cur.Version, CurrentCommit: cur.Commit, CheckOnly: opts.Check}
	if opts.CodeSignIdentity != "" && u.GOOS != "darwin" {
		return res, fmt.Errorf("--codesign is only supported on macOS")
	}
	tag := opts.Version
	if tag != "" {
		tag = "v" + strings.TrimPrefix(strings.TrimSpace(tag), "v")
		if !buildinfo.IsTag(tag) {
			return res, fmt.Errorf("invalid release tag %q", tag)
		}
	}
	rel, err := u.fetchRelease(ctx, tag)
	if err != nil {
		return res, err
	}
	res.TargetVersion = rel.TagName
	res.UpdateAvailable = cur.IsDevel
	var blocked string
	if cur.HasSemVer {
		c := compareTags(strings.TrimSuffix(cur.Version, "+dirty"), rel.TagName)
		res.UpToDate = c == 0 && !cur.IsDirty
		res.UpdateAvailable = c < 0
		if c > 0 && tag == "" {
			blocked = "current build is newer than the latest release"
		}
	} else if !cur.IsDevel {
		blocked = "cannot compare current build with release"
	}
	if cur.IsDirty {
		blocked = "current binary is a dirty local build"
	}
	if blocked != "" && !opts.Force {
		if !opts.Check {
			return res, fmt.Errorf("%s, pass --force to replace it", blocked)
		}
		res.Notes = append(res.Notes, blocked+", pass --force to replace it")
		if !res.UpdateAvailable {
			return res, nil
		}
	}
	if res.UpToDate && !opts.Force {
		return res, nil
	}

	name := ArchiveAssetName(rel.TagName, u.GOOS, u.GOARCH)
	var archive, sums Asset
	for _, a := range rel.Assets {
		switch a.Name {
		case name:
			archive = a
		case checksumsAssetName:
			sums = a
		}
	}
	if archive.URL == "" || sums.URL == "" {
		res.UpdateAvailable = false
		return res, fmt.Errorf("release %s must include %s and %s", rel.TagName, name, checksumsAssetName)
	}
	res.Asset = name
	if opts.Check {
		return res, nil
	}

	path, err := u.ExecPath()
	if err != nil {
		return res, err
	}
	res.Executable, err = filepath.EvalSymlinks(path)
	if err != nil {
		return res, err
	}
	if appBundle, ok := bundledAppBundlePath(res.Executable); ok {
		return res, fmt.Errorf("h8s is bundled inside %s; updating it in place would break the app bundle signature — update Spine.app instead (via 'spine update' or Spine.app -> Access & Stack)", appBundle)
	}
	dir := filepath.Dir(res.Executable)
	archivePath, digest, err := u.verifiedArchive(ctx, dir, archive, sums)
	if err != nil {
		return res, err
	}
	defer os.Remove(archivePath)
	res.SHA256 = digest
	staged, err := u.stageBinary(dir, archivePath, name)
	if err != nil {
		return res, err
	}
	defer os.Remove(staged)
	if u.GOOS == "darwin" {
		res.CodeSignIdentity, err = u.sign(ctx, res.Executable, staged, opts.CodeSignIdentity)
		if err != nil {
			return res, err
		}
		res.CodeSigned = true
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}
	if err := u.replaceBinary(res.Executable, staged); err != nil {
		return res, err
	}
	res.Updated = true
	for _, file := range []string{"compile.lock", "spine.db"} {
		if _, err := os.Stat(filepath.Join(u.DataDir, file)); err == nil {
			res.Notes = append(res.Notes, "restart any long-running 'h8s serve-sync' or active Coding CLI MCP sessions to pick up the new binary")
			break
		}
	}
	return res, nil
}

// verifiedArchive streams the archive to disk. No archive parser sees it
// until the digest matches the release manifest.
func (u *Updater) verifiedArchive(ctx context.Context, dir string, archive, sums Asset) (string, string, error) {
	var data bytes.Buffer
	if err := u.download(ctx, sums, &data, 64<<10); err != nil {
		return "", "", err
	}
	checksums, err := ParseChecksums(data.Bytes())
	if err != nil {
		return "", "", err
	}
	want, ok := checksums[archive.Name]
	if !ok {
		return "", "", fmt.Errorf("checksums.txt has no entry for %s", archive.Name)
	}
	f, err := os.CreateTemp(dir, ".h8s-archive-*")
	if err != nil {
		return "", "", err
	}
	verified := false
	defer func() {
		if !verified {
			os.Remove(f.Name())
		}
	}()
	hash := sha256.New()
	err = u.download(ctx, archive, io.MultiWriter(f, hash), u.maxArchive)
	closeErr := f.Close()
	if err != nil {
		return "", "", err
	}
	if closeErr != nil {
		return "", "", closeErr
	}
	digest := hex.EncodeToString(hash.Sum(nil))
	if err := VerifySHA256(digest, want); err != nil {
		return "", "", err
	}

	verified = true
	return f.Name(), digest, nil
}

// bundledAppBundlePath detects binaries residing inside a macOS .app bundle
// (e.g. /Applications/Spine.app/Contents/Resources/bin/h8s) so in-place self-update
// never mutates sealed bundle resources and invalidates the app's code signature.
func bundledAppBundlePath(resolvedPath string) (string, bool) {
	slash := filepath.ToSlash(filepath.Clean(resolvedPath))
	const marker = ".app/Contents/"
	idx := strings.Index(slash, marker)
	if idx < 0 {
		return "", false
	}
	return filepath.FromSlash(slash[:idx+len(".app")]), true
}
