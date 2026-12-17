package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestServeMCPSnapshotOnlyCLI(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("HEBI8XC_DIR", filepath.Join(dir, "external"))
	for _, d := range []string{"CONFIG", "DATA", "CACHE"} {
		t.Setenv("H8S_"+d+"_DIR", filepath.Join(dir, d))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for _, args := range [][]string{{"--help"}, {"serve-mcp", "--help"}} {
		var out strings.Builder
		if err := run(ctx, args, nil, &out, io.Discard); err != nil || !strings.Contains(out.String(), "serve-mcp") || !strings.Contains(out.String(), "state-dir") || !strings.Contains(out.String(), "h8c-sock") {
			t.Fatal(err, out.String())
		}
	}
	if err := run(ctx, []string{"init", "--root", "Test", "--node-id", "test", "--sync-transport", "none"}, nil, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(dir, "published.db")
	if err := os.Rename(filepath.Join(dir, "CACHE", "snapshot.db"), db); err != nil {
		t.Fatal(err)
	}
	// Starting the reader must not require local configuration, even a HOME.
	t.Setenv("HOME", "")
	if err := os.WriteFile(filepath.Join(dir, "CONFIG", "config.json"), []byte("unreadable"), 0600); err != nil {
		t.Fatal(err)
	}
	base := startServeMCP(t, dir, db)
	req, err := http.NewRequestWithContext(ctx, "GET", base+"/healthz", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil || res.StatusCode != 200 || !strings.Contains(string(body), `"snapshot_rev":`) {
		t.Fatal(res.Status, err, string(body))
	}
}

func startServeMCP(t *testing.T, dir, db string, extra ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	args := append([]string{"serve-mcp", "--listen", "127.0.0.1:0", "--db", db, "--state-dir", filepath.Join(dir, "oauth"), "--public-url", "https://spine.example"}, extra...)
	pr, pw := io.Pipe()
	defer pr.Close()
	done := make(chan error, 1)
	go func() {
		err := run(ctx, args, nil, pw, io.Discard)
		pw.CloseWithError(err)
		done <- err
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	line, err := bufio.NewReader(pr).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	base := strings.TrimSpace(strings.TrimPrefix(line, "h8s serve-mcp listening on "))
	if !strings.HasPrefix(base, "http://127.0.0.1:") || strings.Contains(line, dir) {
		t.Fatal("unexpected startup output")
	}
	return base
}

func TestServeMCPH8CFlag(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HEBI8XC_DIR", root)
	sock := filepath.Join(root, "control.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	upstream := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/v1/sessions" || r.URL.Query().Get("limit") != "20" {
			t.Error("unexpected control request", r.URL)
		}
		io.WriteString(w, `{"nodes":[],"sessions":[{"ref":"desk/cli:sample"}]}`)
	})}
	go upstream.Serve(ln)
	defer upstream.Close()

	for _, tc := range []struct {
		name string
		args []string
		want int
	}{
		{"omitted", nil, 2},
		{"empty", []string{"--h8c-sock", ""}, 2},
		{"enabled", []string{"--h8c-sock", sock}, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			// Use a persisted test grant to exercise the CLI without a browser.
			token := rand.Text()
			hash := sha256.Sum256([]byte(token))
			state := fmt.Sprintf(`{"Issuer":"https://spine.example","Grants":{%q:{"Subject":"fixture","Domain":"all","Expires":%d}}}`,
				base64.RawURLEncoding.EncodeToString(hash[:]), time.Now().Add(time.Hour).Unix())
			if err := os.Mkdir(filepath.Join(dir, "oauth"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "oauth", "oauth.json"), []byte(state), 0600); err != nil {
				t.Fatal(err)
			}
			base := startServeMCP(t, dir, filepath.Join(dir, "snapshot.db"), tc.args...)
			rpc := func(body string) string {
				t.Helper()
				req, err := http.NewRequestWithContext(t.Context(), "POST", base+"/mcp", strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("Content-Type", "application/json")
				res, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer res.Body.Close()
				raw, err := io.ReadAll(res.Body)
				if err != nil || res.StatusCode != 200 {
					t.Fatal(res.Status, err)
				}
				return string(raw)
			}
			list := rpc(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
			var reply struct {
				Result struct{ Tools []struct{ Name string } }
			}
			if err := json.Unmarshal([]byte(list), &reply); err != nil || len(reply.Result.Tools) != tc.want {
				t.Fatal("wrong CLI tool catalog", list)
			}
			call := rpc(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"h8c_sessions"}}`)
			if tc.want == 5 && !strings.Contains(call, `"ref":"desk/cli:sample"`) ||
				tc.want == 2 && !strings.Contains(call, `"code":-32602`) {
				t.Fatal(call)
			}
		})
	}
}
