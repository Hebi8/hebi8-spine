package spinetest

import (
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// ListenUnixHTTP starts an HTTP server over a short-path Unix domain socket (<48 bytes on macOS/Linux)
// so long Go test names never exceed the 104-byte darwin sockaddr_un.sun_path kernel limit.
func ListenUnixHTTP(tb testing.TB, handler http.Handler) string {
	tb.Helper()
	base := ""
	if info, err := os.Stat("/tmp"); err == nil && info.IsDir() {
		base = "/tmp"
	}
	dir, err := os.MkdirTemp(base, "h8s-")
	if err != nil {
		tb.Fatalf("spinetest MkdirTemp unix socket dir: %v", err)
	}
	sockPath := filepath.Join(dir, "c.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		_ = os.RemoveAll(dir)
		tb.Fatalf("spinetest listen unix %s: %v", sockPath, err)
	}
	srv := &http.Server{Handler: handler}
	go func() {
		if serveErr := srv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) && !errors.Is(serveErr, net.ErrClosed) {
			// Listener shutdown during cleanup is expected.
		}
	}()
	tb.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
		_ = os.RemoveAll(dir)
	})
	return sockPath
}
