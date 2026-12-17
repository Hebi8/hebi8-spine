// Package web serves a paired inspector and browser bridge on IPv4 loopback.
package web

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/syncer"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

//go:embed static
var assets embed.FS

func PairingToken(path string) (string, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return "", err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if errors.Is(err, os.ErrExist) {
		info, err := os.Lstat(path)
		if err != nil {
			return "", err
		}
		if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
			return "", fmt.Errorf("web token must be a regular file with permissions 0600")
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		token := strings.TrimSpace(string(raw))
		if token == "" || strings.ContainsAny(token, " \t\r\n") {
			return "", fmt.Errorf("invalid web token")
		}
		return token, nil
	}
	if err != nil {
		return "", err
	}
	var raw [32]byte
	rand.Read(raw[:])
	token := base64.RawURLEncoding.EncodeToString(raw[:])
	_, err = f.WriteString(token + "\n")
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return "", err
	}
	return token, closeErr
}

func Serve(ctx context.Context, paths config.Paths, cfg *config.Config, addr, token string, stdout io.Writer) error {
	if err := config.ValidateWebListen(addr); err != nil {
		return err
	}
	ln, err := net.Listen("tcp4", addr)
	if err != nil {
		return err
	}
	defer ln.Close()
	host := ln.Addr().String()
	s := newServer(paths, cfg, host, token)
	defer s.reader.Close()
	httpd := &http.Server{
		Handler: s, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second,
		WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second,
	}
	done := make(chan error, 1)
	stop := context.AfterFunc(ctx, func() {
		timeout, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		done <- httpd.Shutdown(timeout)
	})
	defer stop()
	fmt.Fprintf(stdout, "h8s web listening on http://%s\n", host)
	err = httpd.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return <-done
	}
	return err
}

type server struct {
	paths       config.Paths
	node        config.NodeIdentity
	reader      *spine.Reader
	host, token string
	api         *http.ServeMux
	static      http.Handler
	getenv      func(string) string
	spawnSyncFn func() error

	// Each read takes an immutable configuration snapshot. Changes become
	// visible only after config.json has been atomically replaced.
	mu    sync.Mutex
	cfg   *config.Config
	edits sync.Mutex
}

func newServer(paths config.Paths, cfg *config.Config, host, token string) *server {
	files, _ := fs.Sub(assets, "static")
	s := &server{
		paths: paths, cfg: cfg, node: config.ResolveNodeIdentity(cfg),
		reader: spine.NewReader(paths, cfg), host: host, token: token,
		api: http.NewServeMux(), static: http.FileServerFS(files),
		getenv: os.Getenv, spawnSyncFn: syncer.SpawnRemoteBackgroundSyncReaped,
	}
	s.api.HandleFunc("GET /api/v1/state", s.state)
	s.api.HandleFunc("GET /api/v1/open", s.open)
	s.api.HandleFunc("PUT /api/v1/accounts", s.accounts)
	s.api.HandleFunc("POST /api/v1/webchats/sync", s.syncChat)
	s.api.HandleFunc("POST /api/v1/proposals/verdict", s.verdict)
	s.api.HandleFunc("PUT /api/v1/core", s.core)
	return s
}

var extensionOrigin = regexp.MustCompile(`^(chrome-extension|moz-extension)://[a-z0-9][a-z0-9-]*$`)

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", "default-src 'self'; base-uri 'none'; frame-ancestors 'none'; object-src 'none'; form-action 'none'")
	if r.Host != s.host {
		http.Error(w, "invalid host", http.StatusForbidden)
		return
	}
	if !strings.HasPrefix(r.URL.Path, "/api/") {
		s.static.ServeHTTP(w, r)
		return
	}
	h.Add("Vary", "Origin")
	origin := r.Header.Get("Origin")
	// Browsers omit Origin on same-origin GETs. Require fetch metadata
	// for those requests, and an exact serialized origin otherwise.
	localRead := origin == "" && r.Method == http.MethodGet && r.Header.Get("Sec-Fetch-Site") == "same-origin"
	if !localRead && origin != "http://"+s.host && !extensionOrigin.MatchString(origin) || len(r.Header.Values("Origin")) > 1 {
		http.Error(w, "origin denied", http.StatusForbidden)
		return
	}
	if origin != "" {
		h.Set("Access-Control-Allow-Origin", origin)
	}
	if r.Method == http.MethodOptions {
		switch r.Header.Get("Access-Control-Request-Method") {
		case "GET", "POST", "PUT":
			h.Set("Access-Control-Allow-Methods", "GET, POST, PUT")
			h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
			if r.Header.Get("Access-Control-Request-Private-Network") == "true" {
				h.Set("Access-Control-Allow-Private-Network", "true")
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "invalid preflight", http.StatusForbidden)
		}
		return
	}
	if s.token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+s.token)) != 1 {
		h.Set("WWW-Authenticate", "Bearer")
		http.Error(w, "pairing token required", http.StatusUnauthorized)
		return
	}
	s.api.ServeHTTP(w, r)
}
