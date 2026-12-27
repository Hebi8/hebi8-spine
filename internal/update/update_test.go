package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/buildinfo"
)

func makeArchive(t *testing.T, platform string) []byte {
	t.Helper()
	var buf bytes.Buffer
	const content = "new binary"
	if platform == "windows" {
		w := zip.NewWriter(&buf)
		f, err := w.Create("h8s.exe")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
	} else {
		gz := gzip.NewWriter(&buf)
		w := tar.NewWriter(gz)
		if err := w.WriteHeader(&tar.Header{Name: "h8s", Mode: 0755, Size: int64(len(content))}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return buf.Bytes()
}

func fixture(t *testing.T, platform string, tamper bool) (*Updater, string, *atomic.Int32) {
	t.Helper()
	dir := t.TempDir()
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	path := filepath.Join(dir, BinaryName(platform))
	if err := os.WriteFile(path, []byte("old"), 0755); err != nil {
		t.Fatal(err)
	}
	archive := makeArchive(t, platform)
	asset := ArchiveAssetName("v1.0.0", platform, "amd64")
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != "h8s-updater" {
			t.Errorf("unexpected client %q", r.UserAgent())
		}
		base := "http://" + r.Host
		switch r.URL.Path {
		case "/repos/Hebi8/hebi8-spine/releases/latest", "/repos/Hebi8/hebi8-spine/releases/tags/v1.0.0":
			json.NewEncoder(w).Encode(Release{TagName: "v1.0.0", Assets: []Asset{
				{Name: asset, URL: base + "/archive"},
				{Name: "checksums.txt", URL: base + "/checksums.txt"},
			}})
		case "/checksums.txt":
			calls.Add(1)
			fmt.Fprintf(w, "%x  %s\n", sha256.Sum256(archive), asset)
		case "/archive":
			calls.Add(1)
			if tamper {
				fmt.Fprint(w, "not an archive")
			} else {
				w.Write(archive)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	u := New(dir, buildinfo.Info{Version: "v0.1.0", Commit: "unknown"})
	u.APIBase = server.URL
	u.AllowLoopbackHTTP = true
	u.GOOS = platform
	u.GOARCH = "amd64"
	u.ExecPath = func() (string, error) { return path, nil }
	return u, path, &calls
}

func assertBinary(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil || string(data) != want {
		t.Fatalf("%s = %q %v, want %q", path, data, err, want)
	}
	if files, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".h8s-*")); len(files) > 0 {
		t.Fatalf("left temporary files: %v", files)
	}
}

func TestCheckAndReplaceSymlink(t *testing.T) {
	u, path, downloads := fixture(t, "linux", false)
	link := filepath.Join(t.TempDir(), "h8s")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	u.ExecPath = func() (string, error) { return link, nil }
	if err := os.WriteFile(filepath.Join(u.DataDir, "compile.lock"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	res, err := u.Run(t.Context(), Options{Check: true})
	if err != nil || !res.CheckOnly || !res.UpdateAvailable || res.Updated || downloads.Load() != 0 || len(res.Notes) != 0 {
		t.Fatalf("check: %+v %v", res, err)
	}
	assertBinary(t, path, "old")
	res, err = u.Run(t.Context(), Options{})
	if err != nil || !res.Updated || len(res.SHA256) != 64 || len(res.Notes) != 1 || !strings.Contains(res.Notes[0], "serve-sync") || downloads.Load() != 2 {
		t.Fatalf("update: %+v %v", res, err)
	}
	assertBinary(t, path, "new binary")
	if target, err := os.Readlink(link); err != nil || target != path {
		t.Fatalf("link %q %v", target, err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0755 {
		t.Fatalf("permissions: %v %v", info, err)
	}
}

func TestBundledAppBinaryRefusesSelfUpdate(t *testing.T) {
	u, _, downloads := fixture(t, "darwin", false)
	root := t.TempDir()
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	bundledBin := filepath.Join(root, "Applications", "Spine.app", "Contents", "Resources", "bin", "h8s")
	if err := os.MkdirAll(filepath.Dir(bundledBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bundledBin, []byte("sealed-bundled-h8s"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "bin", "h8s")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(bundledBin, link); err != nil {
		t.Fatal(err)
	}
	u.ExecPath = func() (string, error) { return link, nil }

	// --check remains read-only and succeeds.
	checkRes, err := u.Run(t.Context(), Options{Check: true})
	if err != nil || !checkRes.CheckOnly || !checkRes.UpdateAvailable || downloads.Load() != 0 {
		t.Fatalf("check on bundled h8s: %+v err=%v", checkRes, err)
	}

	// Real in-place update must refuse before downloading or modifying the sealed bundle.
	res, err := u.Run(t.Context(), Options{})
	if err == nil || !strings.Contains(err.Error(), "Spine.app") || !strings.Contains(err.Error(), "signature") {
		t.Fatalf("expected bundled app refusal error, got res=%+v err=%v", res, err)
	}
	if res.Updated || downloads.Load() != 0 {
		t.Fatalf("bundled update mutated or downloaded: res=%+v downloads=%d", res, downloads.Load())
	}
	assertBinary(t, bundledBin, "sealed-bundled-h8s")
}

func TestBuildPolicy(t *testing.T) {
	for _, tc := range []struct {
		version string
		opts    Options
		updated bool
		fail    string
	}{
		{"devel", Options{}, true, ""},
		{"devel-0123456789ab", Options{}, true, ""},
		{"devel-dirty", Options{}, false, "dirty"},
		{"devel-0123456789ab-dirty", Options{Version: "1.0.0"}, false, "dirty"},
		{"devel-0123456789ab-dirty", Options{Force: true}, true, ""},
		{"v0.1.0+dirty", Options{}, false, "dirty"},
		{"v1.0.0-dirty", Options{}, false, "dirty"},
		{"v1.0.0+dirty", Options{Check: true}, false, ""},
		{"v1.0.0", Options{}, false, ""},
		{"v1.0.0", Options{Force: true}, true, ""},
		{"v1.0.0-rc.2", Options{}, true, ""},
		{"v1.0.1", Options{}, false, "newer"},
		{"v1.0.1", Options{Version: "1.0.0"}, true, ""},
		{"v1.0.1", Options{Force: true}, true, ""},
		{"other", Options{}, false, "cannot compare"},
		{"v0.1.0", Options{CodeSignIdentity: "-"}, false, "macOS"},
		{"v0.1.0", Options{Version: "../latest"}, false, "invalid"},
	} {
		t.Run(tc.version, func(t *testing.T) {
			u, path, downloads := fixture(t, "linux", false)
			u.Current.Version = tc.version
			res, err := u.Run(t.Context(), tc.opts)
			if (err != nil) != (tc.fail != "") || (err != nil && !strings.Contains(err.Error(), tc.fail)) || res.Updated != tc.updated || (downloads.Load() != 0) != tc.updated || (res.Updated && len(res.Notes) > 0) {
				t.Fatalf("%+v: %+v %v", tc, res, err)
			}
			if !tc.updated {
				assertBinary(t, path, "old")
			}
		})
	}
}

func TestTagOrder(t *testing.T) {
	order := []string{"v0.2.9", "v0.2.11", "v0.10.0", "v1.0.0-1", "v1.0.0-a", "v1.0.0-a.2", "v1.0.0-a.10", "v1.0.0-b", "v1.0.0", "v10.0.0"}
	for i, a := range order {
		for j, b := range order {
			c := compareTags(a, b)
			if (c == 0) != (i == j) || (c < 0) != (i < j) {
				t.Fatalf("%s vs %s = %d", a, b, c)
			}
		}
	}
	for _, s := range []string{"v0.01.0", "v1.0", "v0.1.0-01", "v0.1.0-rc..1", "v1.0.0+meta"} {
		if buildinfo.IsTag(s) {
			t.Errorf("invalid tag accepted: %s", s)
		}
	}
}

func TestIntegrityBeforeExtraction(t *testing.T) {
	for _, tc := range []struct{ name, platform, want string }{
		{"tamper", "linux", "SHA-256 checksum mismatch"},
		{"archive", "linux", "limit"},
		{"binary", "linux", "limit"},
		{"binary", "windows", "limit"},
		{"http", "linux", "HTTPS"},
		{"missing", "linux", "must include"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, path, _ := fixture(t, tc.platform, tc.name == "tamper")
			switch tc.name {
			case "archive":
				u.maxArchive = 8
			case "binary":
				u.maxBinary = 8
			case "http":
				u.AllowLoopbackHTTP = false
			case "missing":
				u.GOARCH = "unsupported"
			}
			res, err := u.Run(t.Context(), Options{Check: tc.name == "missing"})
			if err == nil || !strings.Contains(err.Error(), tc.want) || res.Updated {
				t.Fatalf("got %+v %v", res, err)
			}
			assertBinary(t, path, "old")
		})
	}
	for _, s := range []string{"invalid", strings.Repeat("g", 64) + "  file", strings.Repeat("1", 64) + "  file\n" + strings.Repeat("0", 64) + " *file"} {
		if _, err := ParseChecksums([]byte(s)); err == nil {
			t.Errorf("accepted invalid checksums %q", s)
		}
	}
}

func TestRedirects(t *testing.T) {
	u := New(t.TempDir(), buildinfo.Info{})
	u.AllowLoopbackHTTP = true
	for _, url := range []string{"https://example.org", "http://127.0.0.1:1234", "http://example.org", "https://alice@example.org"} {
		r := httptest.NewRequest("GET", url, nil)
		r.Header.Set("Authorization", "example")
		err := u.redirect(r, nil)
		if (err == nil) != (url == "https://example.org" || url == "http://127.0.0.1:1234") || r.Header.Get("Authorization") != "" {
			t.Errorf("%s: %v", url, err)
		}
	}
}

func TestWindowsZipAndRollback(t *testing.T) {
	u, path, _ := fixture(t, "windows", false)
	if err := u.replaceBinary(path, filepath.Join(u.DataDir, "missing")); err == nil {
		t.Fatal("replacement succeeded without staged binary")
	}
	assertBinary(t, path, "old")
	res, err := u.Run(t.Context(), Options{})
	if err != nil || !res.Updated || res.Asset != "h8s_v1.0.0_windows_amd64.zip" {
		t.Fatalf("%+v %v", res, err)
	}
	assertBinary(t, path, "new binary")
	if _, err := os.Stat(path + ".old"); !os.IsNotExist(err) {
		t.Fatalf("left .old: %v", err)
	}
}

func TestDarwinSignBeforeRename(t *testing.T) {
	const formal = "Identifier=org.example.app\nAuthority=Leaf\nAuthority=Root\nTeamIdentifier=not set"
	const formalTeam = "Identifier=io.github.hebi8.h8s\nAuthority=Developer ID Application: Original Team\nTeamIdentifier=TEAM000001"
	const developerID = "Identifier=io.github.hebi8.h8s\nAuthority=Developer ID Application: Example Org\nTeamIdentifier=TEAM123456"
	const wrongIdentDevID = "Identifier=org.other.tool\nAuthority=Developer ID Application: Example Org\nTeamIdentifier=TEAM123456"
	const adhoc = "Signature=adhoc\nIdentifier=temp"
	const adHocArgs = "-s - -f --identifier io.github.hebi8.h8s"
	const devIDVerifyCmd = "--verify --strict -R=" + developerIDRequirement
	for _, tc := range []struct {
		name, info, stagedInfo, override, identity, sign string
		fail                                             bool
	}{
		{"unsigned", "", "", "", "-", adHocArgs, false},
		{"adhoc", adhoc, "", "", "-", adHocArgs, false},
		{"adhoc keeps presigned release", adhoc, developerID, "", "Developer ID Application: Example Org", "", false},
		{"adhoc rejects corrupt presigned release", adhoc, developerID, "", "", "", true},
		{"adhoc rejects foreign developer id identifier", adhoc, wrongIdentDevID, "", "", "", true},
		{"unsigned keeps presigned release", "", developerID, "", "Developer ID Application: Example Org", "", false},
		{"self-signed upgrades to developer id", formal, developerID, "", "Developer ID Application: Example Org", "", false},
		{"self-signed rejects corrupt presigned release without local resign", formal, wrongIdentDevID, "", "", "", true},
		{"team-signed rejects mismatched team developer id", formalTeam, developerID, "", "", "", true},
		{"presigned", formal, formal, "", "Leaf", "", false},
		{"resign", formal, "", "", "Leaf", "--force --sign Leaf --identifier org.example.app", false},
		{"override", formal, developerID, "Another", "Another", "--force --sign Another --identifier org.example.app", false},
		{"override adhoc", formal, developerID, "-", "-", "-s - -f --identifier org.example.app", false},
		{"invalid", adhoc, "", "", "-", adHocArgs, true},
		{"wrong requirement", formal, "", "", "Leaf", "--force --sign Leaf --identifier org.example.app", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, path, _ := fixture(t, "darwin", false)
			var calls []string
			signed := false
			u.codesign = func(ctx context.Context, args ...string) ([]byte, error) {
				file := args[len(args)-1]
				cmd := strings.Join(args[:len(args)-1], " ")
				calls = append(calls, cmd)
				if cmd == "-dvvv" {
					info := tc.info
					if file != path {
						if filepath.Dir(file) != filepath.Dir(path) {
							t.Fatalf("expected staged file: %s", file)
						}
						info = tc.stagedInfo
					}
					if info == "" {
						return []byte("code object is not signed at all"), errors.New("unsigned")
					}
					return []byte(info), nil
				}
				if cmd == "-d -r-" {
					return []byte("# designated => implicit\ndesignated => original"), nil
				}
				if file == path || filepath.Dir(file) != filepath.Dir(path) {
					t.Fatalf("expected staged file: %s", file)
				}
				if b, _ := os.ReadFile(path); string(b) != "old" {
					t.Fatalf("replaced before signing")
				}
				if args[0] == "--verify" {
					if tc.info == formal && tc.override == "" && tc.stagedInfo == "" && cmd != "--verify -R=original" {
						t.Fatalf("wrong requirement: %s", cmd)
					}
					if cmd == "--verify -R=original" && !signed && tc.stagedInfo != tc.info {
						return nil, errors.New("requirement mismatch")
					}
					if cmd == devIDVerifyCmd {
						if tc.stagedInfo != developerID || tc.fail {
							return nil, errors.New("developer id requirement mismatch")
						}
						return nil, nil
					}
					if tc.stagedInfo != "" && tc.override == "" && tc.stagedInfo != tc.info {
						t.Fatalf("expected strict developer ID requirement check, got %s", cmd)
					}
					if tc.fail || (tc.sign != "" && !signed) {
						return nil, errors.New("failed verification")
					}
					return nil, nil
				}
				if cmd != tc.sign {
					t.Errorf("unexpected signing command: %s", cmd)
				}
				signed = true
				return nil, nil
			}
			res, err := u.Run(t.Context(), Options{CodeSignIdentity: tc.override})
			if tc.fail {
				if err == nil || res.Updated {
					t.Fatalf("expected verification failure: %+v %v", res, err)
				}
				assertBinary(t, path, "old")
				return
			}
			if err != nil || !res.Updated || !res.CodeSigned || res.CodeSignIdentity != tc.identity || signed != (tc.sign != "") || !strings.HasPrefix(calls[len(calls)-1], "--verify") || (tc.override != "" && slices.Contains(calls, "-d -r-")) {
				t.Fatalf("%+v %v calls=%v", res, err, calls)
			}
			assertBinary(t, path, "new binary")
		})
	}
}
