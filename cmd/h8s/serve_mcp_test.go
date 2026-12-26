package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/spinetest"
)

func TestServeMCPSnapshotOnlyCLI(t *testing.T) {
	h := newCLIHarness(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for _, args := range [][]string{{"--help"}, {"serve-mcp", "--help"}} {
		out, err := h.RunWithContext(ctx, "", args...)
		if err != nil || !strings.Contains(out, "serve-mcp") || !strings.Contains(out, "state-dir") || !strings.Contains(out, "h8c-sock") {
			t.Fatal(err, out)
		}
	}
	if _, err := h.RunWithContext(ctx, "", "init", "--root", "Test", "--node-id", "test", "--sync-transport", "none"); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(h.Root, "published.db")
	if err := os.Rename(h.Paths.SnapshotDB(), db); err != nil {
		t.Fatal(err)
	}
	// Starting the reader must not require local configuration, even a HOME.
	t.Setenv("HOME", "")
	if err := os.WriteFile(h.Paths.ConfigFile(), []byte("unreadable"), 0600); err != nil {
		t.Fatal(err)
	}
	base := startServeMCP(t, h.Root, db)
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

func TestServeMCPH8CFlag(t *testing.T) {
	h := newCLIHarness(t)
	sock := spinetest.ListenUnixHTTP(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/v1/sessions" || r.URL.Query().Get("limit") != "20" {
			t.Error("unexpected control request", r.URL)
		}
		io.WriteString(w, `{"nodes":[],"sessions":[{"ref":"desk/cli:sample"}]}`)
	}))
	// Expose a live control.sock inside HEBI8XC_DIR to verify serve-mcp never auto-discovers it.
	hebi8xcDir := filepath.Join(h.Root, "hebi8xc")
	if err := os.MkdirAll(hebi8xcDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(sock, filepath.Join(hebi8xcDir, "control.sock")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HEBI8XC_DIR", hebi8xcDir)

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
