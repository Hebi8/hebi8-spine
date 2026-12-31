// Package remotemcp serves read-only tools from a standalone snapshot and,
// when explicitly configured, the h8c control socket.
package remotemcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/buildinfo"
	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

type Options struct {
	Listen, DB, PublicURL, StateDir, Version string
	H8CSock                                  string
}

type server struct {
	issuer, version string
	snapshotPath    string
	cfg             *config.Config
	reader          *spine.Reader
	h8c             *http.Client
	auth            *authorization
	sessions        sessions
	mux             *http.ServeMux
}

func Serve(ctx context.Context, opts Options, stdout io.Writer) error {
	addr, err := netip.ParseAddrPort(opts.Listen)
	if err != nil {
		return fmt.Errorf("invalid MCP listen address: %w", err)
	}
	s, err := newServer(opts)
	if err != nil {
		return err
	}
	defer s.reader.Close()
	ln, err := net.Listen("tcp", addr.String())
	if err != nil {
		return err
	}
	defer ln.Close()
	httpd := &http.Server{
		Handler: s, BaseContext: func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second,
		IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32 << 10,
	}
	done := make(chan error, 1)
	stop := context.AfterFunc(ctx, func() {
		timeout, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		done <- httpd.Shutdown(timeout)
	})
	defer stop()
	fmt.Fprintf(stdout, "h8s serve-mcp listening on http://%s\n", ln.Addr())
	if err := httpd.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return <-done
}

func newServer(opts Options) (*server, error) {
	issuer := strings.TrimSuffix(opts.PublicURL, "/")
	u, err := url.Parse(issuer)
	if err != nil || !allowedURL(u) || u.Path != "" || u.RawQuery != "" || u.ForceQuery || strings.Contains(issuer, "#") {
		return nil, errors.New("--public-url must be an HTTPS origin or HTTP loopback origin")
	}
	if opts.DB == "" || opts.StateDir == "" || filepath.Base(opts.DB) == "spine.db" || filepath.Base(opts.DB) == "outbox.jsonl" {
		return nil, errors.New("provide a snapshot file and a private OAuth directory")
	}
	path, err := filepath.Abs(opts.DB)
	if err != nil {
		return nil, err
	}
	cfg := config.DefaultConfig(config.ProfileCompanion)
	auth, err := openAuthorization(opts.StateDir, issuer, cfg.Domains)
	if err != nil {
		return nil, err
	}
	s := &server{
		issuer: issuer, version: buildinfo.IntegrationVersion(opts.Version), cfg: cfg,
		snapshotPath: path, reader: spine.NewSnapshotReader(path, cfg), auth: auth,
		mux: http.NewServeMux(), sessions: sessions{items: make(map[string]*session)},
	}
	if opts.H8CSock != "" {
		s.h8c = newH8CClient(opts.H8CSock)
	}
	s.mux.HandleFunc("GET /healthz", s.health)
	s.mux.HandleFunc("GET /.well-known/oauth-protected-resource", s.resourceMetadata)
	s.mux.HandleFunc("GET /.well-known/oauth-protected-resource/mcp", s.resourceMetadata)
	s.mux.HandleFunc("GET /.well-known/oauth-authorization-server", s.authorizationMetadata)
	s.mux.HandleFunc("GET /.well-known/oauth-authorization-server/mcp", s.authorizationMetadata)
	s.mux.HandleFunc("POST /oauth/register", auth.register)
	s.mux.HandleFunc("GET /oauth/authorize", s.start)
	s.mux.HandleFunc("POST /oauth/authorize", auth.approve)
	s.mux.HandleFunc("GET /oauth/passkey", s.passkeySetupPage)
	s.mux.HandleFunc("POST /oauth/passkey", auth.registerPasskey)
	s.mux.HandleFunc("POST /oauth/token", auth.token)
	s.mux.HandleFunc("POST /oauth/revoke", s.revoke)
	s.mux.HandleFunc("/mcp", s.mcp)
	s.mux.HandleFunc("/mcp/{$}", s.mcp)
	return s, nil
}

func isCORSEndpoint(path string) bool {
	switch path {
	case "/mcp", "/mcp/",
		"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp",
		"/.well-known/oauth-authorization-server", "/.well-known/oauth-authorization-server/mcp",
		"/oauth/register", "/oauth/token", "/oauth/revoke":
		return true
	default:
		return false
	}
}

func validOrigin(origins []string) bool {
	if len(origins) == 0 {
		return true
	}
	if len(origins) != 1 {
		return false
	}
	u, err := url.Parse(origins[0])
	return err == nil && allowedURL(u) && u.Path == "" && u.RawQuery == "" && !u.ForceQuery && !strings.Contains(origins[0], "#")
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if isCORSEndpoint(r.URL.Path) {
		if !validOrigin(r.Header.Values("Origin")) {
			http.Error(w, "invalid origin", 403)
			return
		}
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Expose-Headers", "Mcp-Session-Id, WWW-Authenticate")
		if r.Method == http.MethodOptions {
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Accept, Mcp-Session-Id, Mcp-Protocol-Version, Last-Event-ID")
			w.Header().Set("Access-Control-Max-Age", "86400")
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	s.mux.ServeHTTP(w, r)
}

func respond(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *server) health(w http.ResponseWriter, r *http.Request) {
	rev, err := s.reader.SnapshotRevision(r.Context())
	if err != nil {
		respond(w, 503, map[string]bool{"ok": false})
		return
	}
	respond(w, 200, map[string]any{"ok": true, "snapshot_rev": rev})
}

func (s *server) resourceMetadata(w http.ResponseWriter, _ *http.Request) {
	respond(w, 200, map[string]any{
		"resource": s.issuer + "/mcp", "authorization_servers": []string{s.issuer},
		"bearer_methods_supported": []string{"header"}, "scopes_supported": []string{"mcp:read"},
	})
}

func (s *server) authorizationMetadata(w http.ResponseWriter, _ *http.Request) {
	respond(w, 200, map[string]any{
		"issuer": s.issuer, "authorization_endpoint": s.issuer + "/oauth/authorize",
		"token_endpoint": s.issuer + "/oauth/token", "registration_endpoint": s.issuer + "/oauth/register",
		"revocation_endpoint":      s.issuer + "/oauth/revoke",
		"response_types_supported": []string{"code"}, "grant_types_supported": []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported": []string{"S256"}, "scopes_supported": []string{"mcp:read"},
		"token_endpoint_auth_methods_supported": []string{"none", "client_secret_post", "client_secret_basic"},
	})
}
