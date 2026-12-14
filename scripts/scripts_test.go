package scripts_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

func TestInstall(t *testing.T) {
	script, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	const payload = "#!/bin/sh\necho installed\n"
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	writer := tar.NewWriter(gz)
	if err := writer.WriteHeader(&tar.Header{Name: "h8s", Mode: 0755, Size: int64(len(payload))}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write([]byte(payload)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		scenario, input, tag string
	}{
		{"latest with embedded tag", "", "v0.1.0"},
		{"CRLF and duplicate checksums", "0.2.0", "v0.2.0"},
		{"prerelease", "v1.0.0-rc.1", "v1.0.0-rc.1"},
		{"tamper", "v0.1.0", "v0.1.0"},
		{"missing entry", "v0.1.0", "v0.1.0"},
		{"invalid digest", "v0.1.0", "v0.1.0"},
		{"short digest", "v0.1.0", "v0.1.0"},
		{"invalid path", "0.1.0/other", ""},
		{"multiline tag", "0.1.0\nv0.2.0", ""},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("TMPDIR", home)
			dest := filepath.Join(home, "test bin")
			if tc.input == "" {
				t.Setenv("H8S_INSTALL_DIR", "")
				dest = filepath.Join(home, ".local", "bin")
			} else {
				t.Setenv("H8S_INSTALL_DIR", dest)
			}
			path := filepath.Join(dest, "h8s")
			if tc.scenario == "tamper" {
				if err := os.MkdirAll(dest, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("original"), 0755); err != nil {
					t.Fatal(err)
				}
			}
			if runtime.GOOS == "darwin" {
				if err := os.WriteFile(filepath.Join(home, "codesign"), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
					t.Fatal(err)
				}
				t.Setenv("PATH", home+":"+os.Getenv("PATH"))
			}
			name := fmt.Sprintf("h8s_%s_%s_%s.tar.gz", tc.tag, runtime.GOOS, runtime.GOARCH)
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				switch r.URL.Path {
				case "/repos/acme/sync-bus/releases/latest":
					fmt.Fprint(w, `{"tag_name":"v0.1.0","body":"Example: \"tag_name\":\"v7.0.0\"","related":{"tag_name":"v9.9.9"}}`)
				case "/download/" + tc.tag + "/checksums.txt":
					hash := sha256.Sum256(buf.Bytes())
					switch tc.scenario {
					case "CRLF and duplicate checksums":
						fmt.Fprintf(w, "%X *%s\r\n%064d  %s\r\n", hash, name, 0, name)
					case "missing entry":
						fmt.Fprintf(w, "%x  other.tar.gz\n", hash)
					case "invalid digest":
						fmt.Fprintf(w, "%s  %s\n", strings.Repeat("z", 64), name)
					case "short digest":
						fmt.Fprintf(w, "%x  %s\n", hash[:31], name)
					default:
						fmt.Fprintf(w, "%x  %s\n", hash, name)
					}
				case "/download/" + tc.tag + "/" + name:
					if tc.scenario == "tamper" {
						fmt.Fprint(w, "invalid archive")
					} else {
						w.Write(buf.Bytes())
					}
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			t.Setenv("H8S_API_BASE", server.URL)
			t.Setenv("H8S_RELEASE_BASE", server.URL+"/download")
			t.Setenv("H8S_REPO", "acme/sync-bus")
			t.Setenv("H8S_VERSION", tc.input)
			cmd := exec.Command("sh")
			cmd.Stdin = bytes.NewReader(script)
			output, err := cmd.CombinedOutput()
			got, _ := os.ReadFile(path)
			switch tc.scenario {
			case "invalid path", "multiline tag":
				if err == nil || calls.Load() != 0 || !bytes.Contains(output, []byte("invalid release tag")) {
					t.Fatalf("invalid tag: %s %v", output, err)
				}
			case "missing entry", "invalid digest", "short digest":
				want := "missing valid SHA-256 entry for " + name + " in checksums.txt"
				if err == nil || !strings.Contains(string(output), want) || calls.Load() != 1 || len(got) != 0 {
					t.Fatalf("invalid checksum manifest: %s %v", output, err)
				}
			case "tamper":
				if err == nil || !bytes.Contains(output, []byte("SHA-256 mismatch")) || string(got) != "original" {
					t.Fatalf("tamper: %s %v %s", output, err, got)
				}
			default:
				wantCalls := int32(2)
				if tc.input == "" {
					wantCalls++
				}
				if err != nil || calls.Load() != wantCalls || string(got) != payload || !bytes.Contains(output, []byte("h8s init --preset explorer")) || !bytes.Contains(output, []byte("h8s setup")) {
					t.Fatalf("install: %s %v %s", output, err, got)
				}
				if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0755 {
					t.Fatalf("permissions: %v %v", info, err)
				}
			}
		})
	}
}

func TestPrivacy(t *testing.T) {
	script, err := os.ReadFile("check-privacy.sh")
	if err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	t.Setenv("HOME", repo)
	t.Chdir(repo)
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s %v", args, out, err)
		}
	}
	git("init", "-q")
	// Substitute the digest of a neutral fixture. No private identifier is needed.
	testHash := fmt.Sprintf("%x", sha256.Sum256([]byte("hebi8-spine-privacy-v1:fixturetoken")))[:24]
	fixture := strings.Replace(string(script), "c15c3db3573aca169b30d81c", testHash, 1)
	write := func(path, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want string) {
		t.Helper()
		cmd := exec.Command("sh")
		cmd.Stdin = strings.NewReader(fixture)
		out, err := cmd.CombinedOutput()
		if (err == nil) != (want == "") || !strings.Contains(string(out), want) {
			t.Fatalf("want %q, got %s %v", want, out, err)
		}
	}
	write(".local/privacy-denylist.txt", "# comment\nprivate-fixture\n")
	write("AGENTS.md", "100."+"64.0.0/10 *.ts.net")
	write("examples/adapters/sample", "Lo"+"Dy")
	write("binary", "\x00Lo"+"Dy")
	write("clean", "/home/alice/a /Users/<name>/b /home/runner /home/ubuntu /home/... legacy://sample")
	git("add", "AGENTS.md", "examples", "binary", "clean")
	check("")
	for _, tc := range []struct{ text, want string }{
		{"100." + "64.1.2", "private network"}, {"100." + "127.1.2", "private network"}, {"host." + "ts.net", "private network"},
		{"/Users/" + "realperson", "private path"}, {"/home/" + "alice-test", "private path"}, {"/data/" + "services", "private path"},
		{"lO" + "dy", "adapter outside examples"}, {"network_" + "delta", "adapter outside examples"},
		{"sk-" + strings.Repeat("a", 22), "credential"}, {"-----BEGIN " + "OPENSSH PRIVATE KEY-----", "credential"},
		{"demo-FixtureToken_test", "private identifier"}, {"PRIVATE-Fixture", "local denylist"},
	} {
		write("sample", tc.text)
		git("add", "sample")
		check(tc.want)
	}
	write("sample", "clean")
	check("(index)")
	git("add", "sample")
	check("")
	write("sample", "lo"+"dy")
	check("(worktree)")
}
