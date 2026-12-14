package update

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/buildinfo"
)

const (
	DefaultRepo    = "Hebi8/hebi8-spine"
	DefaultAPIBase = "https://api.github.com"
)

type Release struct {
	TagName    string  `json:"tag_name"`
	Draft      bool    `json:"draft"`
	Prerelease bool    `json:"prerelease"`
	Assets     []Asset `json:"assets"`
}

type Asset struct {
	Name string `json:"name"`
	URL  string `json:"browser_download_url"`
	Size int64  `json:"size"`
}

func (u *Updater) validateURL(v *url.URL) error {
	host := v.Hostname()
	if host != "" && v.User == nil {
		if v.Scheme == "https" {
			return nil
		}
		if u.AllowLoopbackHTTP && v.Scheme == "http" && (host == "localhost" || net.ParseIP(host).IsLoopback()) {
			return nil
		}
	}
	return fmt.Errorf("expected HTTPS URL without credentials, got host %q", host)
}

func (u *Updater) redirect(req *http.Request, via []*http.Request) error {
	req.Header.Del("Authorization")
	if len(via) >= 10 {
		return fmt.Errorf("too many redirects")
	}
	return u.validateURL(req.URL)
}

func (u *Updater) download(ctx context.Context, asset Asset, dst io.Writer, limit int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, asset.URL, nil)
	if err != nil {
		return err
	}
	if err := u.validateURL(req.URL); err != nil {
		return err
	}
	req.Header.Set("User-Agent", "h8s-updater")
	timeout := 5 * time.Minute
	if asset.Name == "" {
		req.Header.Set("Accept", "application/vnd.github+json")
		timeout = 15 * time.Second
	}
	client := http.Client{Timeout: timeout, CheckRedirect: u.redirect}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GitHub returned %s for %s", resp.Status, req.URL.Path)
	}
	if resp.ContentLength > limit || asset.Size > limit {
		return fmt.Errorf("download exceeds %d byte limit", limit)
	}
	n, err := io.Copy(dst, io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return err
	}
	if n > limit {
		return fmt.Errorf("download exceeds %d byte limit", limit)
	}
	if asset.Size > 0 && n != asset.Size {
		return fmt.Errorf("expected %d bytes for %s, got %d", asset.Size, asset.Name, n)
	}
	return nil
}

func (u *Updater) fetchRelease(ctx context.Context, tag string) (Release, error) {
	endpoint := strings.TrimRight(u.APIBase, "/") + "/repos/" + DefaultRepo + "/releases/"
	if tag != "" {
		endpoint += "tags/" + tag
	} else {
		endpoint += "latest"
	}
	var rel Release
	var data bytes.Buffer
	if err := u.download(ctx, Asset{URL: endpoint}, &data, 1<<20); err != nil {
		return rel, err
	}
	if err := json.Unmarshal(data.Bytes(), &rel); err != nil {
		return rel, err
	}
	if rel.Draft || !buildinfo.IsTag(rel.TagName) {
		return rel, fmt.Errorf("invalid or draft release %q", rel.TagName)
	}
	if tag == "" && (rel.Prerelease || strings.Contains(rel.TagName, "-")) {
		return rel, fmt.Errorf("use --version to install a prerelease")
	}
	if tag != "" && tag != rel.TagName {
		return rel, fmt.Errorf("requested %s but received %s", tag, rel.TagName)
	}
	return rel, nil
}
