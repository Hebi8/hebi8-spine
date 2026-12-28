package stack

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

type releaseAsset struct {
	Name        string
	DownloadURL string
	UsedGH      bool
}

type releaseInfo struct {
	TagName string
	Assets  []releaseAsset
}

type cachedRelease struct {
	info      releaseInfo
	fetchedAt time.Time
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
			Name string `json:"name"`
			URL  string `json:"url"`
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
			UsedGH:      true,
		})
	}
	return releaseInfo{TagName: strings.TrimSpace(payload.TagName), Assets: assets}, nil
}

func (m *Manager) downloadAsset(ctx context.Context, spec componentSpec, tag string, asset releaseAsset, destPath string) error {
	if asset.UsedGH {
		if err := m.downloadAssetViaGH(ctx, spec.repo, tag, asset.Name, destPath); err == nil {
			return nil
		} else if asset.DownloadURL == "" {
			return err
		}
	}
	if asset.DownloadURL == "" {
		return fmt.Errorf("no download URL for asset %s", asset.Name)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, asset.DownloadURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "hebi8-spine-desktop")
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
