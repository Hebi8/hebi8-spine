package daemon

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Hebi8/hebi8-spine/desktop/internal/config"
	"github.com/Hebi8/hebi8-spine/desktop/internal/h8c"
	"github.com/Hebi8/hebi8-spine/desktop/internal/spine"
	"github.com/Hebi8/hebi8-spine/desktop/internal/stack"
	"github.com/Hebi8/hebi8-spine/desktop/webui"
)

type PluginCommandRunner func(ctx context.Context, name string, args ...string) ([]byte, error)

type Config struct {
	ListenAddr           string
	Paths                config.Paths
	Bridge               *spine.Bridge
	H8C                  *h8c.Client
	Stack                *stack.Manager
	HTTPClient           *http.Client
	PluginRunner         PluginCommandRunner
	OpenCommand          func(ctx context.Context, name string, args ...string) error
	PairingToken         string
	DisableAutoBootstrap bool
	ShutdownTimeout      time.Duration
	RelaunchApp          func(appPath string)
}

type Server struct {
	listenAddr           string
	boundAddr            string
	paths                config.Paths
	bridge               *spine.Bridge
	h8c                  *h8c.Client
	stack                *stack.Manager
	httpClient           *http.Client
	pluginCmd            PluginCommandRunner
	openCmd              func(ctx context.Context, name string, args ...string) error
	pairingToken         string
	disableAutoBootstrap bool
	shutdownTimeout      time.Duration
	relaunchApp          func(appPath string)
	serveMu              sync.Mutex
	serveCancel          context.CancelFunc
	serveDone            chan struct{}
	postShutdownFn       func()
	spineSyncing         atomic.Bool
	lastSpineSync        atomic.Int64
	spineSigMu           sync.Mutex
	lastSnapSig          fileSig
	lastOutSig           fileSig
	bgMu                 sync.Mutex
	bgClosing            bool
	bgCtx                context.Context
	bgCancel             context.CancelFunc
	bgWg                 sync.WaitGroup
	nonces               *nonceBook
	sessions             *sessionBook
	ws                   *wsHub
	mux                  *http.ServeMux
}

func defaultPluginCmd(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

func defaultOpenCmd(ctx context.Context, name string, args ...string) error {
	return exec.CommandContext(ctx, name, args...).Run()
}

func NewServer(cfg Config) (*Server, error) {
	cleanAddr, err := VerifyLoopbackListen(cfg.ListenAddr)
	if err != nil {
		return nil, err
	}
	if cfg.Bridge == nil {
		return nil, errors.New("daemon requires non-nil Bridge")
	}
	if strings.TrimSpace(cfg.PairingToken) == "" {
		return nil, errors.New("daemon requires non-empty PairingToken")
	}

	h8cClient := cfg.H8C
	if h8cClient == nil && strings.TrimSpace(cfg.Paths.H8CSocket) != "" {
		h8cClient = h8c.NewClient(cfg.Paths.H8CSocket)
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 3 * time.Second}
	}
	pluginCmd := cfg.PluginRunner
	if pluginCmd == nil {
		pluginCmd = defaultPluginCmd
	}
	openCmd := cfg.OpenCommand
	if openCmd == nil {
		openCmd = defaultOpenCmd
	}

	initSnapSig := statFileSig(cfg.Paths.H8SSnapshotDB())
	initOutSig := statFileSig(cfg.Paths.H8SOutboxFile())
	bgCtx, bgCancel := context.WithCancel(context.Background())

	s := &Server{
		listenAddr:           cleanAddr,
		boundAddr:            cleanAddr,
		paths:                cfg.Paths,
		bridge:               cfg.Bridge,
		h8c:                  h8cClient,
		httpClient:           httpClient,
		pluginCmd:            pluginCmd,
		openCmd:              openCmd,
		pairingToken:         strings.TrimSpace(cfg.PairingToken),
		disableAutoBootstrap: cfg.DisableAutoBootstrap,
		shutdownTimeout:      cfg.ShutdownTimeout,
		relaunchApp:          cfg.RelaunchApp,
		lastSnapSig:          initSnapSig,
		lastOutSig:           initOutSig,
		bgCtx:                bgCtx,
		bgCancel:             bgCancel,
		nonces:               newNonceBook(),
		sessions:             newSessionBook(),
		ws:                   newWSHub(),
		mux:                  http.NewServeMux(),
	}

	if s.relaunchApp == nil {
		s.relaunchApp = s.defaultShutdownAndRelaunch
	}

	if cfg.Stack != nil {
		s.stack = cfg.Stack
	} else {
		s.stack = stack.NewManager(stack.Options{
			Paths:     cfg.Paths,
			H8CClient: h8cClient,
			OnH8SInstalled: func(binPath string) {
				s.bridge.SetH8SBin(binPath)
			},
			OnH8CInstalled: func(binPath string) {
				s.bridge.SetH8CBin(binPath)
				syncCtx, cancel := context.WithTimeout(s.bgCtx, 10*time.Second)
				defer cancel()
				s.bridge.SyncH8CSkillsForEnabledHooks(syncCtx)
			},
		})
	}

	s.registerRoutes()
	return s, nil
}

// Close cancels background goroutines and waits for them to exit cleanly.
func (s *Server) Close() {
	s.bgMu.Lock()
	s.bgClosing = true
	cancel := s.bgCancel
	s.bgMu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.bgWg.Wait()
}

func (s *Server) spawnBackground(fn func(context.Context)) {
	s.bgMu.Lock()
	if s.bgClosing {
		s.bgMu.Unlock()
		return
	}
	s.bgWg.Add(1)
	ctx := s.bgCtx
	s.bgMu.Unlock()
	go func() {
		defer s.bgWg.Done()
		fn(ctx)
	}()
}

func (s *Server) defaultShutdownAndRelaunch(appPath string) {
	go func() {
		time.Sleep(150 * time.Millisecond)
		s.SchedulePostShutdown(func() {
			if runtime.GOOS == "darwin" && strings.HasSuffix(appPath, ".app") {
				_ = stack.SpawnPostExitRelaunch(os.Getpid(), appPath)
			}
		})
	}()
}

// SchedulePostShutdown registers fn to run synchronously after the HTTP listener
// has completely shut down and strictly before Start's errCh closes, then triggers shutdown.
func (s *Server) SchedulePostShutdown(fn func()) {
	s.serveMu.Lock()
	if fn != nil && s.postShutdownFn == nil {
		s.postShutdownFn = fn
	}
	cancel := s.serveCancel
	done := s.serveDone
	s.serveMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

func (s *Server) runPostShutdownHook() {
	s.serveMu.Lock()
	fn := s.postShutdownFn
	s.postShutdownFn = nil
	s.serveMu.Unlock()
	if fn != nil {
		fn()
	}
}

func (s *Server) ShutdownAndWait() {
	s.SchedulePostShutdown(nil)
}

func (s *Server) runStartupBootstrap() {
	if s.disableAutoBootstrap || s.stack == nil {
		return
	}
	if runtime.GOOS == "darwin" {
		s.spawnBackground(func(ctx context.Context) {
			sweepCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			s.stack.SweepRetiredAppBundles(sweepCtx)
		})
	}
	if !s.stack.IsH8SInstalled() {
		s.spawnBackground(func(ctx context.Context) {
			if _, err := s.stack.Install(ctx, stack.InstallRequest{Target: "h8s"}); err != nil && ctx.Err() == nil {
				log.Printf("daemon: auto-bootstrap h8s: %v", err)
				return
			}
			if ctx.Err() == nil {
				s.notifyWorkbench("stack")
				s.notifyWorkbench("spine")
			}
		})
		return
	}
	if !s.stack.IsH8SInitialized() {
		s.spawnBackground(func(ctx context.Context) {
			if _, err := s.stack.Install(ctx, stack.InstallRequest{Target: "h8s", Action: "init"}); err != nil && ctx.Err() == nil {
				log.Printf("daemon: auto-init h8s: %v", err)
				return
			}
			if ctx.Err() == nil {
				s.notifyWorkbench("stack")
				s.notifyWorkbench("spine")
			}
		})
	}
}

type fileSig struct {
	modNano int64
	size    int64
	exists  bool
}

func statFileSig(path string) fileSig {
	st, err := os.Stat(path)
	if err != nil {
		return fileSig{}
	}
	return fileSig{modNano: st.ModTime().UnixNano(), size: st.Size(), exists: true}
}

func (s *Server) checkAndAnnounceSpineFiles(snapPath, outPath string) {
	curSnap, curOut := statFileSig(snapPath), statFileSig(outPath)
	s.spineSigMu.Lock()
	changed := curSnap != s.lastSnapSig || curOut != s.lastOutSig
	if changed {
		s.lastSnapSig = curSnap
		s.lastOutSig = curOut
	}
	s.spineSigMu.Unlock()
	if changed {
		s.notifyWorkbench("spine")
	}
}

func (s *Server) syncSpineIfHubEdge(ctx context.Context) {
	if !s.spineSyncing.CompareAndSwap(false, true) {
		return
	}
	defer s.spineSyncing.Store(false)
	paths := s.bridge.Paths()
	if strings.TrimSpace(paths.H8SBin) == "" {
		return
	}
	cfg, err := s.bridge.LoadSettings()
	if err != nil || !strings.EqualFold(strings.TrimSpace(cfg.Topology), "hub-edge") {
		return
	}
	s.lastSpineSync.Store(time.Now().UnixNano())
	syncCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	_, err = s.bridge.SyncRemoteOnly(syncCtx)
	if err != nil && ctx.Err() == nil {
		log.Printf("daemon: background spine sync: %v", err)
	}
	if ctx.Err() == nil {
		s.checkAndAnnounceSpineFiles(paths.H8SSnapshotDB(), paths.H8SOutboxFile())
	}
}

func (s *Server) runBackgroundSpineSync() {
	s.spawnBackground(func(ctx context.Context) {
		s.syncSpineIfHubEdge(ctx)
		ticker := time.NewTicker(3 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.syncSpineIfHubEdge(ctx)
			}
		}
	})
}

func (s *Server) Handler() http.Handler       { return s.mux }
func (s *Server) BaseURL() string             { return "http://" + s.boundAddr }
func (s *Server) IssueBootstrapNonce() string { return s.nonces.Issue() }
func (s *Server) ConnectedWSClients() int     { return s.ws.count() }

// Start binds the 127.0.0.1 TCP listener synchronously and serves until ctx is cancelled.
func (s *Server) Start(ctx context.Context) (string, <-chan error, error) {
	ln, err := net.Listen("tcp", s.listenAddr)
	if err != nil {
		return "", nil, err
	}
	s.boundAddr = ln.Addr().String()
	srvCtx, srvCancel := context.WithCancel(ctx)
	doneShutdown := make(chan struct{})
	s.serveMu.Lock()
	s.serveCancel = srvCancel
	s.serveDone = doneShutdown
	s.serveMu.Unlock()

	s.runStartupBootstrap()
	s.runBackgroundSpineSync()

	var (
		gateMu   sync.Mutex
		closing  bool
		inFlight sync.WaitGroup
	)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gateMu.Lock()
		if closing {
			gateMu.Unlock()
			http.Error(w, "shutting down", http.StatusServiceUnavailable)
			return
		}
		inFlight.Add(1)
		gateMu.Unlock()
		defer inFlight.Done()
		s.mux.ServeHTTP(w, r)
	})
	shutTimeout := s.shutdownTimeout
	if shutTimeout <= 0 {
		shutTimeout = 3 * time.Second
	}
	httpSrv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(_ net.Listener) context.Context { return srvCtx },
	}
	errCh := make(chan error, 1)
	go func() {
		<-srvCtx.Done()
		s.Close()
		s.ws.closeAll()
		shutCtx, cancel := context.WithTimeout(context.Background(), shutTimeout)
		defer cancel()
		if err := httpSrv.Shutdown(shutCtx); err != nil {
			_ = httpSrv.Close()
		}
		gateMu.Lock()
		closing = true
		gateMu.Unlock()
		inFlight.Wait()
		close(doneShutdown)
	}()
	go func() {
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		if srvCtx.Err() != nil {
			<-doneShutdown
		}
		s.runPostShutdownHook()
		srvCancel()
		close(errCh)
	}()
	return s.BaseURL(), errCh, nil
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /api/v1/health", s.guardOrigin(s.handleHealth))
	s.mux.HandleFunc("POST /api/v1/auth/nonce", s.guardAuth(s.handleAuthNonce))
	s.mux.HandleFunc("POST /api/v1/auth/exchange", s.guardOrigin(s.handleAuthExchange))
	s.mux.HandleFunc("POST /api/v1/auth/logout", s.guardAuth(s.handleAuthLogout))
	s.mux.HandleFunc("GET /api/v1/pairing", s.guardAuth(s.handlePairing))
	s.mux.HandleFunc("GET /api/v1/ws", s.handleWS)

	// Unified 4-component stack version & install manager endpoints
	s.mux.HandleFunc("GET /api/v1/stack/status", s.guardAuth(s.handleStackStatus))
	s.mux.HandleFunc("POST /api/v1/stack/install", s.guardAuth(s.handleStackInstall))

	// Optional external h8c-webchat plugin bridge
	s.mux.HandleFunc("GET /api/v1/webchat-plugin/status", s.guardAuth(s.handleWebChatPluginStatus))
	s.mux.HandleFunc("POST /api/v1/webchat-plugin/action", s.guardAuth(s.handleWebChatPluginAction))

	// Spine domain endpoints
	s.mux.HandleFunc("GET /api/v1/spine/view", s.guardAuth(s.handleSpineView))
	s.mux.HandleFunc("GET /api/v1/spine/open", s.guardAuth(s.handleSpineOpen))
	s.mux.HandleFunc("POST /api/v1/spine/core", s.guardAuth(s.handleSpineCoreEdit))
	s.mux.HandleFunc("POST /api/v1/spine/record", s.guardAuth(s.handleSpineRecord))
	s.mux.HandleFunc("GET /api/v1/spine/recall", s.guardAuth(s.handleSpineRecall))
	s.mux.HandleFunc("POST /api/v1/spine/sync", s.guardAuth(s.handleSpineSync))
	s.mux.HandleFunc("POST /api/v1/spine/compile", s.guardAuth(s.handleSpineCompile))
	s.mux.HandleFunc("GET /api/v1/spine/prism", s.guardAuth(s.handleSpinePrism))
	s.mux.HandleFunc("GET /api/v1/spine/hooks", s.guardAuth(s.handleSpineHooksGet))
	s.mux.HandleFunc("POST /api/v1/spine/hooks", s.guardAuth(s.handleSpineHooksPost))
	s.mux.HandleFunc("GET /api/v1/spine/settings", s.guardAuth(s.handleSpineSettingsGet))
	s.mux.HandleFunc("PUT /api/v1/spine/settings", s.guardAuth(s.handleSpineSettingsPut))

	// hebi8XC proxy endpoints
	s.mux.HandleFunc("GET /api/v1/h8c/status", s.guardAuth(s.handleH8CStatus))
	s.mux.HandleFunc("POST /api/v1/h8c/refresh", s.guardAuth(s.handleH8CRefresh))
	s.mux.HandleFunc("GET /api/v1/h8c/sessions", s.guardAuth(s.handleH8CSessions))
	s.mux.HandleFunc("GET /api/v1/h8c/messages", s.guardAuth(s.handleH8CMessages))
	s.mux.HandleFunc("GET /api/v1/h8c/search", s.guardAuth(s.handleH8CSearch))
	s.mux.HandleFunc("POST /api/v1/h8c/forget", s.guardAuth(s.handleH8CForget))

	// Direct h8s config.json web_accounts endpoints
	s.mux.HandleFunc("GET /api/v1/accounts", s.guardAuth(s.handleListAccounts))
	s.mux.HandleFunc("PUT /api/v1/accounts", s.guardAuth(s.handlePutAccount))
	s.mux.HandleFunc("DELETE /api/v1/accounts", s.guardAuth(s.handleDeleteAccount))

	ui := webui.Handler()
	s.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if !checkStaticUIRequest(r) {
			http.Error(w, "forbidden origin or host", http.StatusForbidden)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			writeError(w, http.StatusNotFound, "api endpoint not found")
			return
		}
		ui.ServeHTTP(w, r)
	})
}

func (s *Server) guardOrigin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !checkRequestOrigin(r) {
			writeError(w, http.StatusForbidden, "forbidden origin or host")
			return
		}
		next(w, r)
	}
}

func (s *Server) guardAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !checkRequestOrigin(r) {
			writeError(w, http.StatusForbidden, "forbidden origin or host")
			return
		}
		if !s.validToken(extractBearer(r)) {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next(w, r)
	}
}

func (s *Server) notifyWorkbench(topic string) {
	s.ws.broadcast(map[string]string{"type": "invalidate", "topic": topic})
}
