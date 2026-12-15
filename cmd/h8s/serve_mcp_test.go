package main

import (
	"bufio"
	"context"
	"io"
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
		if err := run(ctx, args, nil, &out, io.Discard); err != nil || !strings.Contains(out.String(), "serve-mcp") || !strings.Contains(out.String(), "state-dir") {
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
	args := []string{"serve-mcp", "--listen", "127.0.0.1:0", "--db", db, "--state-dir", filepath.Join(dir, "oauth"), "--public-url", "https://spine.example"}
	pr, pw := io.Pipe()
	defer pr.Close()
	done := make(chan error, 1)
	go func() {
		err := run(ctx, args, nil, pw, io.Discard)
		pw.CloseWithError(err)
		done <- err
	}()
	line, err := bufio.NewReader(pr).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	base := strings.TrimSpace(strings.TrimPrefix(line, "h8s serve-mcp listening on "))
	if !strings.HasPrefix(base, "http://127.0.0.1:") || strings.Contains(line, dir) {
		t.Fatal("unexpected startup output")
	}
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
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
