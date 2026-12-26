package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/store"
)

type cliHarness struct {
	t     *testing.T
	Root  string
	Paths config.Paths
}

func newCLIHarness(t *testing.T) *cliHarness {
	t.Helper()
	root := t.TempDir()
	paths := config.Paths{
		ConfigDir: filepath.Join(root, "config"),
		DataDir:   filepath.Join(root, "data"),
		CacheDir:  filepath.Join(root, "cache"),
	}
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg-cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "xdg-data"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "xdg-cache"))
	t.Setenv("H8S_CONFIG_DIR", paths.ConfigDir)
	t.Setenv("H8S_DATA_DIR", paths.DataDir)
	t.Setenv("H8S_CACHE_DIR", paths.CacheDir)
	t.Setenv("HEBI8XC_DIR", filepath.Join(root, "nonexistent-h8c"))
	t.Setenv("H8S_SYNC_URL", "")
	t.Setenv("H8S_MODE", "")
	t.Setenv("H8S_SCOPE", "")
	t.Setenv("H8S_DOMAIN", "")
	return &cliHarness{t: t, Root: root, Paths: paths}
}

func (h *cliHarness) Run(args ...string) (string, error) {
	return h.RunWithContext(h.t.Context(), "", args...)
}

func (h *cliHarness) RunWithStdin(stdin string, args ...string) (string, error) {
	return h.RunWithContext(h.t.Context(), stdin, args...)
}

func (h *cliHarness) RunWithContext(ctx context.Context, stdin string, args ...string) (string, error) {
	var out, errBuf bytes.Buffer
	err := run(ctx, args, strings.NewReader(stdin), &out, &errBuf)
	return out.String(), err
}

func (h *cliHarness) MustRun(args ...string) string {
	h.t.Helper()
	return h.MustRunWithStdin("", args...)
}

func (h *cliHarness) MustRunWithStdin(stdin string, args ...string) string {
	h.t.Helper()
	out, err := h.RunWithStdin(stdin, args...)
	if err != nil {
		h.t.Fatalf("%v: %v", args, err)
	}
	return out
}

func (h *cliHarness) AssertNoDirsCreated() {
	h.t.Helper()
	for _, dir := range []string{h.Paths.ConfigDir, h.Paths.DataDir, h.Paths.CacheDir} {
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			h.t.Fatalf("expected %s not to exist (zero side effects), stat err=%v", dir, err)
		}
	}
}

func (h *cliHarness) ReadRootState() (rootContent string, hasRoot bool, rootSHA string, hasSHA bool) {
	h.t.Helper()
	ctx := h.t.Context()
	w, err := store.OpenWriter(ctx, h.Paths)
	if err != nil {
		h.t.Fatalf("OpenWriter: %v", err)
	}
	defer w.Close()

	err = w.DB().QueryRowContext(ctx, `SELECT content FROM core_files WHERE name = 'root.md'`).Scan(&rootContent)
	if err == nil {
		hasRoot = true
	} else if !errors.Is(err, sql.ErrNoRows) {
		h.t.Fatalf("query core_files root.md: %v", err)
	}

	rootSHA, hasSHA, err = w.GetMeta(ctx, "root_sha256")
	if err != nil {
		h.t.Fatalf("GetMeta root_sha256: %v", err)
	}
	return rootContent, hasRoot, rootSHA, hasSHA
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
