package testutil

import (
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// ListenUnixHTTP starts an HTTP server on a short Unix socket path (< 104 bytes on macOS)
// and registers cleanup on t.
func ListenUnixHTTP(t testing.TB, handler http.Handler) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "spine-u-*")
	if err != nil {
		t.Fatalf("create unix socket dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	sock := filepath.Join(dir, "control.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix %s: %v", sock, err)
	}
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	return sock
}
