package mcp

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/host"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/record"
)

const (
	unitNodeID   = "node-unit-01"
	unitNodeName = "desk"
	unitNowMs    = int64(1797000000000)
	deadProcID   = "process:2147483000:11111"
	newProcID    = "process:2147483001:22222"
)

func mapGetenv(m map[string]string) func(string) string {
	return func(k string) string {
		if m == nil {
			return ""
		}
		return m[k]
	}
}

func newUnitPathsAndCfg(t *testing.T) (config.Paths, *config.Config) {
	t.Helper()
	root := t.TempDir()
	paths := config.Paths{
		ConfigDir: filepath.Join(root, "config"),
		DataDir:   filepath.Join(root, "data"),
		CacheDir:  filepath.Join(root, "cache"),
	}
	if err := paths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.NodeID = unitNodeID
	cfg.NodeName = unitNodeName
	cfg.Sync.Transport = config.SyncTransportNone
	cfg.HostSessionIDEnvs = []string{"TEST_HOST_SESSION_ID"}
	return paths, cfg
}

func newUnitServer(t *testing.T, paths config.Paths, cfg *config.Config, opts Options) *Server {
	t.Helper()
	if opts.Getenv == nil {
		opts.Getenv = mapGetenv(nil)
	}
	if opts.NowFn == nil {
		opts.NowFn = func() time.Time { return time.UnixMilli(unitNowMs) }
	}
	opts.DisableSpawnSync = true
	return NewServer(paths, cfg, nil, opts)
}

func seedRecent(t *testing.T, paths config.Paths, entries ...outbox.RecentSession) {
	t.Helper()
	for _, e := range entries {
		if e.NodeID == "" {
			e.NodeID = unitNodeID
		}
		if err := outbox.UpsertRecentSession(paths.RecentSessionsLock(), paths.RecentSessionsFile(), e); err != nil {
			t.Fatalf("UpsertRecentSession(%s): %v", e.SessionKey, err)
		}
	}
}

func TestLocalBindingsMergeOrderAndFiltering(t *testing.T) {
	t.Parallel()

	paths, cfg := newUnitPathsAndCfg(t)
	// Write non-SQLite bytes to spine.db to prove localBindings never opens it.
	if err := os.WriteFile(paths.SpineDB(), []byte("not-a-sqlite-database"), 0o600); err != nil {
		t.Fatal(err)
	}

	appendBind := func(origin, kind, opID string, p outbox.SessionBindPayload) {
		t.Helper()
		raw, err := outbox.MarshalPayload(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := outbox.Append(paths.OutboxLock(), paths.OutboxFile(), outbox.Op{
			OpID: opID, Kind: kind, Origin: origin, NodeID: p.NodeID, SessionKey: p.SessionKey, CreatedAt: p.BoundAt, Payload: raw,
		}, false); err != nil {
			t.Fatal(err)
		}
	}

	// Valid hook binds + filtered noise (wrong node, placeholder, bad key, wrong origin/kind).
	appendBind(outbox.OriginHook, outbox.KindSessionBind, "b1", outbox.SessionBindPayload{
		NodeID: unitNodeID, SessionKey: "codex:tie-off", Scope: "repo:acme/a", Domain: "work", PersonaMode: "interactive", BoundAt: 5000,
	})
	appendBind(outbox.OriginHook, outbox.KindSessionBind, "b2", outbox.SessionBindPayload{
		NodeID: unitNodeID, SessionKey: "codex:cache-newer", Scope: "repo:acme/a", Domain: "work", PersonaMode: "interactive", BoundAt: 4000,
	})
	appendBind(outbox.OriginHook, outbox.KindSessionBind, "b2b", outbox.SessionBindPayload{
		NodeID: unitNodeID, SessionKey: "codex:outbox-only", Scope: "repo:acme/outbox", Domain: "work", PersonaMode: "interactive", BoundAt: 4500,
	})
	appendBind(outbox.OriginHook, outbox.KindSessionBind, "b3", outbox.SessionBindPayload{
		NodeID: "other-node", SessionKey: "codex:wrong-node", Scope: "repo:acme/a", Domain: "work", PersonaMode: "interactive", BoundAt: 5000,
	})
	appendBind(outbox.OriginHook, outbox.KindSessionBind, "b4", outbox.SessionBindPayload{
		NodeID: unitNodeID, SessionKey: "mcp:default", Scope: "repo:acme/a", Domain: "work", PersonaMode: "interactive", BoundAt: 5000,
	})
	appendBind(outbox.OriginHook, outbox.KindSessionBind, "b5", outbox.SessionBindPayload{
		NodeID: unitNodeID, SessionKey: "invalid/key", Scope: "repo:acme/a", Domain: "work", PersonaMode: "interactive", BoundAt: 5000,
	})
	appendBind(outbox.OriginMCP, outbox.KindSessionBind, "b6", outbox.SessionBindPayload{
		NodeID: unitNodeID, SessionKey: "codex:wrong-origin", Scope: "repo:acme/a", Domain: "work", PersonaMode: "interactive", BoundAt: 5000,
	})
	appendBind(outbox.OriginHook, outbox.KindNote, "b7", outbox.SessionBindPayload{
		NodeID: unitNodeID, SessionKey: "codex:wrong-kind", Scope: "repo:acme/a", Domain: "work", PersonaMode: "interactive", BoundAt: 5000,
	})

	// Cache entries: equal timestamp "off" beats outbox "interactive"; newer cache wins;
	// codex:outbox-only stays absent from cache to verify interrupted-hook outbox recovery.
	seedRecent(t, paths,
		outbox.RecentSession{SessionKey: "codex:tie-off", Scope: "repo:acme/a", Domain: "work", PersonaMode: "off", BoundAt: 5000, UpdatedAt: 5000},
		outbox.RecentSession{SessionKey: "codex:cache-newer", Scope: "repo:acme/newer", Domain: "work", PersonaMode: "interactive", BoundAt: 4000, UpdatedAt: 6000},
	)

	srv := newUnitServer(t, paths, cfg, Options{})
	got, err := srv.localBindings()
	if err != nil {
		t.Fatalf("localBindings: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("expected 3 merged bindings, got %+v", got)
	}
	if got["codex:tie-off"].PersonaMode != "off" {
		t.Fatalf("expected equal-timestamp off to beat interactive, got %+v", got["codex:tie-off"])
	}
	if got["codex:cache-newer"].Scope != "repo:acme/newer" {
		t.Fatalf("expected newer cache entry to win, got %+v", got["codex:cache-newer"])
	}
	if got["codex:outbox-only"].Scope != "repo:acme/outbox" {
		t.Fatalf("expected outbox-only hook bind to survive without cache, got %+v", got["codex:outbox-only"])
	}
}

func TestSelectBindingMatrix(t *testing.T) {
	t.Parallel()

	cases := []selectBindingCase{
		{
			name:    "explicit_opts_session_key_valid",
			opts:    Options{SessionKey: "claude-code:explicit"},
			entries: entriesMap(outbox.RecentSession{SessionKey: "claude-code:explicit", PersonaMode: "interactive"}),
			wantKey: "claude-code:explicit",
		},
		{
			name:    "explicit_opts_session_key_invalid",
			opts:    Options{SessionKey: "bad/key"},
			wantErr: true,
		},
		{
			name:    "env_h8s_session_key_confirmed",
			env:     map[string]string{"H8S_SESSION_KEY": "codex:env-1"},
			entries: entriesMap(outbox.RecentSession{SessionKey: "codex:env-1", NativeConfirmed: true, PersonaMode: "interactive"}),
			sig:     host.Signals{NativeKey: "claude-code:ignored"},
			wantKey: "codex:env-1",
		},
		{
			name:    "env_h8s_session_key_invalid",
			env:     map[string]string{"H8S_SESSION_KEY": "no-colon"},
			wantErr: true,
		},
		{
			name: "env_h8s_session_key_does_not_bypass_native_off",
			env:  map[string]string{"H8S_SESSION_KEY": "codex:env-1"},
			entries: entriesMap(
				outbox.RecentSession{SessionKey: "codex:env-1", NativeConfirmed: true, PersonaMode: "interactive"},
				outbox.RecentSession{SessionKey: "claude-code:closed", PersonaMode: "off"},
			),
			sig:     host.Signals{NativeKey: "claude-code:closed"},
			wantKey: "claude-code:closed",
			wantOff: true,
		},
		{
			name:    "native_only_confirmed",
			entries: entriesMap(outbox.RecentSession{SessionKey: "codex:n1", NativeConfirmed: true, PersonaMode: "interactive"}),
			sig:     host.Signals{NativeKey: "codex:n1"},
			wantKey: "codex:n1",
		},
		{
			name:    "native_only_unconfirmed_rejected",
			entries: entriesMap(outbox.RecentSession{SessionKey: "codex:n1", NativeConfirmed: false, PersonaMode: "interactive"}),
			sig:     host.Signals{NativeKey: "codex:n1"},
		},
		{
			name:    "native_only_bound_to_other_instance_rejected",
			entries: entriesMap(outbox.RecentSession{SessionKey: "codex:n1", InstanceID: "inst-1", NativeConfirmed: true, PersonaMode: "interactive"}),
			sig:     host.Signals{NativeKey: "codex:n1"},
		},
		{
			name: "native_only_ambient_leak_rejected",
			entries: entriesMap(
				outbox.RecentSession{SessionKey: "antigravity:old", NativeConfirmed: true, PersonaMode: "interactive"},
				outbox.RecentSession{SessionKey: "antigravity:new", AmbientNativeKey: "antigravity:old", PersonaMode: "interactive"},
			),
			sig: host.Signals{NativeKey: "antigravity:old"},
		},
		{
			name:    "native_only_off_blocks",
			entries: entriesMap(outbox.RecentSession{SessionKey: "claude-code:closed", PersonaMode: "off"}),
			sig:     host.Signals{NativeKey: "claude-code:closed"},
			wantKey: "claude-code:closed",
			wantOff: true,
		},
		{
			name:    "native_only_ambient_leak_on_off_entry_blocks",
			entries: entriesMap(outbox.RecentSession{SessionKey: "antigravity:new", AmbientNativeKey: "antigravity:old", PersonaMode: "off"}),
			sig:     host.Signals{NativeKey: "antigravity:old"},
			wantKey: "antigravity:new",
			wantOff: true,
		},
		{
			name: "exact_host_off_blocks_even_with_active_worker",
			entries: entriesMap(
				outbox.RecentSession{SessionKey: "codex:gen1", InstanceID: "i1", HostSessionID: "h1", ReplacedBy: "codex:gen2-off", PersonaMode: "interactive"},
				outbox.RecentSession{SessionKey: "codex:gen2-off", InstanceID: "i1", HostSessionID: "h1", PersonaMode: "off"},
				outbox.RecentSession{SessionKey: "codex:agent-w1", InstanceID: "i1", HostSessionID: "h1", PersonaMode: "worker"},
			),
			sig:     host.Signals{InstanceID: "i1", SessionID: "h1"},
			wantKey: "codex:gen2-off",
			wantOff: true,
		},
		{
			name: "interactive_beats_worker_and_skips_replaced",
			entries: entriesMap(
				outbox.RecentSession{SessionKey: "codex:gen1", InstanceID: "i1", HostSessionID: "h1", ReplacedBy: "codex:gen2", PersonaMode: "interactive"},
				outbox.RecentSession{SessionKey: "codex:gen2", InstanceID: "i1", HostSessionID: "h1", PersonaMode: "interactive"},
				outbox.RecentSession{SessionKey: "codex:agent-w1", InstanceID: "i1", HostSessionID: "h1", PersonaMode: "worker"},
			),
			sig:     host.Signals{InstanceID: "i1", SessionID: "h1"},
			wantKey: "codex:gen2",
		},
		{
			name: "worker_mode_selects_worker_over_main",
			entries: entriesMap(
				outbox.RecentSession{SessionKey: "codex:main", InstanceID: "i1", HostSessionID: "h1", PersonaMode: "interactive"},
				outbox.RecentSession{SessionKey: "codex:agent-w1", InstanceID: "i1", HostSessionID: "h1", PersonaMode: "worker"},
			),
			sig:     host.Signals{InstanceID: "i1", SessionID: "h1"},
			mode:    "worker",
			wantKey: "codex:agent-w1",
		},
		{
			name: "inherited_ambient_blocks_ambiguous_worker_promotion",
			entries: entriesMap(
				outbox.RecentSession{SessionKey: "codex:main", InstanceID: "i1", HostSessionID: "h1", AmbientNativeKey: "codex:agent-w1", PersonaMode: "interactive"},
				outbox.RecentSession{SessionKey: "codex:agent-w1", InstanceID: "i1", HostSessionID: "h1", NativeConfirmed: true, PersonaMode: "worker"},
			),
			sig: host.Signals{InstanceID: "i1", SessionID: "h1", NativeKey: "codex:agent-w1"},
		},
		{
			name: "multiplex_disambiguated_by_confirmed_native_key",
			entries: entriesMap(
				outbox.RecentSession{SessionKey: "codex:m1", InstanceID: "i1", HostSessionID: "h1", NativeConfirmed: true, PersonaMode: "interactive"},
				outbox.RecentSession{SessionKey: "codex:m2", InstanceID: "i1", HostSessionID: "h1", NativeConfirmed: true, PersonaMode: "interactive"},
			),
			sig:     host.Signals{InstanceID: "i1", SessionID: "h1", NativeKey: "codex:m2"},
			wantKey: "codex:m2",
		},
		{name: "partial_single_instance_match", entries: entriesMap(outbox.RecentSession{SessionKey: "codex:only", InstanceID: "i1", HostSessionID: "h1", PersonaMode: "interactive"}), sig: host.Signals{InstanceID: "i1"}, wantKey: "codex:only"},
		{
			name: "partial_rejected_on_multiplex",
			entries: entriesMap(
				outbox.RecentSession{SessionKey: "codex:a", InstanceID: "i1", HostSessionID: "h1", PersonaMode: "interactive"},
				outbox.RecentSession{SessionKey: "codex:b", InstanceID: "i1", HostSessionID: "h2", PersonaMode: "interactive"},
			),
			sig: host.Signals{InstanceID: "i1"},
		},
		{name: "partial_rejected_on_native_conflict", entries: entriesMap(outbox.RecentSession{SessionKey: "codex:child", InstanceID: "i1", HostSessionID: "h1", PersonaMode: "interactive"}), sig: host.Signals{InstanceID: "i1", NativeKey: "codex:parent"}},
		{name: "partial_rejected_on_env_key_conflict", env: map[string]string{"H8S_SESSION_KEY": "codex:other"}, entries: entriesMap(outbox.RecentSession{SessionKey: "codex:child", InstanceID: "i1", HostSessionID: "h1", PersonaMode: "interactive"}), sig: host.Signals{InstanceID: "i1"}},
		{name: "partial_rejected_on_ambiguous_native_envs", entries: entriesMap(outbox.RecentSession{SessionKey: "codex:child", InstanceID: "i1", HostSessionID: "h1", PersonaMode: "interactive"}), sig: host.Signals{InstanceID: "i1", Ambiguous: true}},
		{name: "partial_rejected_on_worker_mode_mismatch", entries: entriesMap(outbox.RecentSession{SessionKey: "codex:child", InstanceID: "i1", HostSessionID: "h1", PersonaMode: "worker"}), sig: host.Signals{InstanceID: "i1"}},
		{name: "partial_rejected_on_conflicting_host_session_id", entries: entriesMap(outbox.RecentSession{SessionKey: "codex:child", InstanceID: "i1", HostSessionID: "h1", PersonaMode: "interactive"}), sig: host.Signals{InstanceID: "i1", SessionID: "h2"}},
		{name: "partial_off_immediately_blocks", entries: entriesMap(outbox.RecentSession{SessionKey: "codex:closed", InstanceID: "i1", HostSessionID: "h1", PersonaMode: "off"}), sig: host.Signals{InstanceID: "i1"}, wantKey: "codex:closed", wantOff: true},
	}

	runSelectBindingCases(t, cases)
}

type selectBindingCase struct {
	name    string
	opts    Options
	env     map[string]string
	entries map[string]outbox.RecentSession
	sig     host.Signals
	mode    string
	wantKey string
	wantOff bool
	wantErr bool
}

func entriesMap(list ...outbox.RecentSession) map[string]outbox.RecentSession {
	m := make(map[string]outbox.RecentSession, len(list))
	for _, e := range list {
		if e.NodeID == "" {
			e.NodeID = unitNodeID
		}
		m[e.SessionKey] = e
	}
	return m
}

func runSelectBindingCases(t *testing.T, cases []selectBindingCase) {
	t.Helper()
	paths, cfg := newUnitPathsAndCfg(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			opts := tc.opts
			opts.Getenv = mapGetenv(tc.env)
			srv := newUnitServer(t, paths, cfg, opts)
			got, err := srv.selectBinding(tc.entries, tc.sig, tc.mode)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.SessionKey != tc.wantKey {
				t.Fatalf("SessionKey = %q, want %q (entry=%+v)", got.SessionKey, tc.wantKey, got)
			}
			if tc.wantOff && got.PersonaMode != "off" {
				t.Fatalf("expected off mode, got %+v", got)
			}
		})
	}
}

func TestSelectBindingDeadProcessResume(t *testing.T) {
	t.Parallel()

	cases := []selectBindingCase{
		{
			name: "adopts_confirmed_dead_process_native",
			entries: entriesMap(
				outbox.RecentSession{SessionKey: "claude-code:dead", InstanceID: deadProcID, NativeConfirmed: true, PersonaMode: "interactive"},
			),
			sig:     host.Signals{InstanceID: newProcID, NativeKey: "claude-code:dead"},
			wantKey: "claude-code:dead",
		},
		{
			name: "blocked_by_ambient_leak",
			entries: entriesMap(
				outbox.RecentSession{SessionKey: "claude-code:dead", InstanceID: deadProcID, NativeConfirmed: true, PersonaMode: "interactive"},
				outbox.RecentSession{SessionKey: "claude-code:other", InstanceID: "process:2147483002:33", AmbientNativeKey: "claude-code:dead", PersonaMode: "interactive"},
			),
			sig: host.Signals{InstanceID: newProcID, NativeKey: "claude-code:dead"},
		},
		{
			name: "blocked_for_non_process_instance",
			entries: entriesMap(
				outbox.RecentSession{SessionKey: "claude-code:nonce", InstanceID: "instance:abc", NativeConfirmed: true, PersonaMode: "interactive"},
			),
			sig: host.Signals{InstanceID: newProcID, NativeKey: "claude-code:nonce"},
		},
		{
			name: "blocked_when_new_launcher_already_has_binding",
			entries: entriesMap(
				outbox.RecentSession{SessionKey: "claude-code:dead", InstanceID: deadProcID, NativeConfirmed: true, PersonaMode: "interactive"},
				outbox.RecentSession{SessionKey: "claude-code:active", InstanceID: newProcID, HostSessionID: "h2", PersonaMode: "interactive"},
			),
			sig: host.Signals{InstanceID: newProcID, SessionID: "h1", NativeKey: "claude-code:dead"},
		},
	}
	runSelectBindingCases(t, cases)

	t.Run("live_process_launcher_blocks_takeover", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
			t.Skip("real launcher liveness probe requires darwin or linux")
		}
		live := host.Launcher()
		if !strings.HasPrefix(live, "process:") || !host.LauncherAlive(live) {
			t.Skipf("host.Launcher() unavailable: %q", live)
		}
		paths, cfg := newUnitPathsAndCfg(t)
		srv := newUnitServer(t, paths, cfg, Options{})
		entries := entriesMap(outbox.RecentSession{
			SessionKey: "claude-code:live", InstanceID: live, NativeConfirmed: true, PersonaMode: "interactive",
		})
		got, err := srv.selectBinding(entries, host.Signals{InstanceID: newProcID, NativeKey: "claude-code:live"}, "")
		if err != nil || got.SessionKey != "" {
			t.Fatalf("live launcher binding was stolen: got=%+v err=%v", got, err)
		}
	})
}

func TestCaptureLaunchLimit(t *testing.T) {
	t.Parallel()

	t.Run("live_launcher_sets_domain_ceiling_and_ignores_native_only", func(t *testing.T) {
		t.Parallel()
		paths, cfg := newUnitPathsAndCfg(t)
		seedRecent(t, paths,
			outbox.RecentSession{SessionKey: "codex:live", InstanceID: "inst-1", Scope: "repo:acme/app", Domain: "work", PersonaMode: "interactive", UpdatedAt: unitNowMs},
			outbox.RecentSession{SessionKey: "codex:native", NativeConfirmed: true, Scope: "repo:acme/app", Domain: "work", PersonaMode: "interactive", UpdatedAt: unitNowMs},
		)

		withLauncher := newUnitServer(t, paths, cfg, Options{LauncherID: "inst-1"})
		if !slices.Equal(withLauncher.ceiling, []string{"work"}) || withLauncher.closed != nil {
			t.Fatalf("expected ceiling=[work], closed=nil; got ceiling=%v closed=%v", withLauncher.ceiling, withLauncher.closed)
		}

		nativeOnly := newUnitServer(t, paths, cfg, Options{Getenv: mapGetenv(map[string]string{"CODEX_THREAD_ID": "native"})})
		if nativeOnly.ceiling != nil || nativeOnly.closed != nil {
			t.Fatalf("native-only server must not capture launch ceiling; got ceiling=%v closed=%v", nativeOnly.ceiling, nativeOnly.closed)
		}
	})

	t.Run("off_launcher_locks_closed_at_startup", func(t *testing.T) {
		t.Parallel()
		paths, cfg := newUnitPathsAndCfg(t)
		seedRecent(t, paths, outbox.RecentSession{
			SessionKey: "codex:closed", InstanceID: "inst-off", HostSessionID: "h-off",
			Scope: "repo:acme/app", Domain: "work", PersonaMode: "off", UpdatedAt: unitNowMs,
		})
		srv := newUnitServer(t, paths, cfg, Options{LauncherID: "inst-off"})
		if srv.closed == nil || srv.closed.SessionKey != "codex:closed" {
			t.Fatalf("expected startup closed lock, got %+v", srv.closed)
		}
		if _, err := srv.resolveCaller(unitNowMs); !errors.Is(err, errOff) {
			t.Fatalf("resolveCaller = %v, want errOff", err)
		}
	})
}

func TestResolveCallerLifecycleAndGuards(t *testing.T) {
	t.Parallel()

	t.Run("off_lockdown_survives_cache_eviction_until_higher_generation", func(t *testing.T) {
		t.Parallel()
		paths, cfg := newUnitPathsAndCfg(t)
		seedRecent(t, paths, outbox.RecentSession{
			Generation: 0, SessionKey: "codex:s1", InstanceID: "inst-1", HostSessionID: "h1",
			Scope: "repo:acme/app", Domain: "work", PersonaMode: "interactive", UpdatedAt: unitNowMs,
		})
		srv := newUnitServer(t, paths, cfg, Options{LauncherID: "inst-1", Getenv: mapGetenv(map[string]string{"TEST_HOST_SESSION_ID": "h1"})})
		if c, err := srv.resolveCaller(unitNowMs); err != nil || c.key != "codex:s1" {
			t.Fatalf("initial resolveCaller = (%+v, %v)", c, err)
		}

		// Flip to off, then evict recent_sessions.json completely: caller must remain locked off.
		seedRecent(t, paths, outbox.RecentSession{
			Generation: 0, SessionKey: "codex:s1", InstanceID: "inst-1", HostSessionID: "h1",
			Scope: "repo:acme/app", Domain: "work", PersonaMode: "off", UpdatedAt: unitNowMs + 1000,
		})
		if _, err := srv.resolveCaller(unitNowMs + 1000); !errors.Is(err, errOff) {
			t.Fatalf("off transition = %v, want errOff", err)
		}
		if err := os.Remove(paths.RecentSessionsFile()); err != nil {
			t.Fatal(err)
		}
		if _, err := srv.resolveCaller(unitNowMs + 2000); !errors.Is(err, errOff) {
			t.Fatalf("cache eviction reopened closed caller: %v", err)
		}

		// Re-inserting same generation still fails; strictly higher generation on same launcher/host reopens.
		seedRecent(t, paths, outbox.RecentSession{
			Generation: 0, SessionKey: "codex:s1", InstanceID: "inst-1", HostSessionID: "h1",
			Scope: "repo:acme/app", Domain: "work", PersonaMode: "interactive", UpdatedAt: unitNowMs + 3000,
		})
		if _, err := srv.resolveCaller(unitNowMs + 3000); !errors.Is(err, errOff) {
			t.Fatalf("same generation reopened closed caller: %v", err)
		}
		seedRecent(t, paths, outbox.RecentSession{
			Generation: 1, SessionKey: "codex:s1", InstanceID: "inst-1", HostSessionID: "h1",
			Scope: "repo:acme/app", Domain: "work", PersonaMode: "interactive", UpdatedAt: unitNowMs + 4000,
		})
		if c, err := srv.resolveCaller(unitNowMs + 4000); err != nil || c.Generation != 1 {
			t.Fatalf("higher generation failed to reopen: (%+v, %v)", c, err)
		}
	})

	t.Run("window_expiry_future_skew_mode_off_and_cwd_non_guessing", func(t *testing.T) {
		t.Parallel()
		paths, cfg := newUnitPathsAndCfg(t)
		repoDir := filepath.Join(t.TempDir(), "repo-a")
		cfg.PathRules = []config.PathRule{{Path: repoDir, Scope: "repo:acme/repo-a"}}
		seedRecent(t, paths,
			outbox.RecentSession{SessionKey: "codex:expired", NativeConfirmed: true, Cwd: repoDir, Scope: "repo:acme/repo-a", Domain: "work", PersonaMode: "interactive", UpdatedAt: unitNowMs - recentBindingWindowMs - 1000},
			outbox.RecentSession{SessionKey: "codex:future", NativeConfirmed: true, Cwd: repoDir, Scope: "repo:acme/repo-a", Domain: "work", PersonaMode: "interactive", UpdatedAt: unitNowMs + 180_000},
			outbox.RecentSession{SessionKey: "codex:same-dir-1", Cwd: repoDir, Scope: "repo:acme/repo-a", Domain: "work", PersonaMode: "interactive", UpdatedAt: unitNowMs - 5000},
			outbox.RecentSession{SessionKey: "codex:same-dir-2", Cwd: repoDir, Scope: "repo:acme/repo-a", Domain: "work", PersonaMode: "off", UpdatedAt: unitNowMs - 2000},
		)

		// H8S_MODE=off, native-only off, and invalid H8S_SESSION_KEY propagate errors via resolveCaller.
		offSrv := newUnitServer(t, paths, cfg, Options{Getenv: mapGetenv(map[string]string{"H8S_MODE": "off"})})
		if _, err := offSrv.resolveCaller(unitNowMs); !errors.Is(err, errOff) {
			t.Fatalf("H8S_MODE=off = %v, want errOff", err)
		}
		nativeOffSrv := newUnitServer(t, paths, cfg, Options{Getenv: mapGetenv(map[string]string{"CODEX_THREAD_ID": "same-dir-2"})})
		if _, err := nativeOffSrv.resolveCaller(unitNowMs); !errors.Is(err, errOff) {
			t.Fatalf("native-only off = %v, want errOff", err)
		}
		badEnvSrv := newUnitServer(t, paths, cfg, Options{Getenv: mapGetenv(map[string]string{"H8S_SESSION_KEY": "bad/env/key"})})
		if _, err := badEnvSrv.resolveCaller(unitNowMs); err == nil {
			t.Fatal("invalid H8S_SESSION_KEY must propagate error through resolveCaller")
		}

		// Expired, future-skewed, multi-native ambiguous, and cwd-only callers all remain unbound (!canRead, mcp:default).
		for _, tc := range []struct {
			name string
			env  map[string]string
		}{
			{"expired_24h", map[string]string{"CODEX_THREAD_ID": "expired"}},
			{"future_skew", map[string]string{"CODEX_THREAD_ID": "future"}},
			{"multi_native_ambiguous", map[string]string{"CODEX_THREAD_ID": "same-dir-1", "CLAUDE_CODE_SESSION_ID": "other"}},
			{"cwd_only_with_concurrent_and_off", nil},
		} {
			srv := newUnitServer(t, paths, cfg, Options{Cwd: repoDir, ParentCwdFn: func() string { return repoDir }, Getenv: mapGetenv(tc.env)})
			c, err := srv.resolveCaller(unitNowMs)
			if err != nil || c.key != "mcp:default" || c.canRead {
				t.Fatalf("%s: expected unbound mcp:default (!canRead), got (%+v, %v)", tc.name, c, err)
			}
		}
		// Non-git parent_cwd cache entry must never displace an owned launcher binding.
		parentDir := filepath.Join(t.TempDir(), "shared-parent")
		seedRecent(t, paths,
			outbox.RecentSession{SessionKey: "codex:other-in-parent", Cwd: parentDir, Scope: "repo:acme/other", Domain: "work", PersonaMode: "interactive", UpdatedAt: unitNowMs - 4000},
			outbox.RecentSession{SessionKey: "claude-code:own", InstanceID: "process:own", Scope: "repo:acme/own", Domain: "work", PersonaMode: "interactive", UpdatedAt: unitNowMs - 2000},
		)
		ownSrv := newUnitServer(t, paths, cfg, Options{LauncherID: "process:own", ParentCwdFn: func() string { return parentDir }})
		if c, err := ownSrv.resolveCaller(unitNowMs); err != nil || c.key != "claude-code:own" || c.Scope != "repo:acme/own" || !slices.Equal(c.VisibleDomains, []string{"work"}) {
			t.Fatalf("non-git parent_cwd displaced owned launcher: (%+v, %v)", c, err)
		}
	})

	t.Run("pinned_rotation_keepalive_throttle_and_operator_flags", func(t *testing.T) {
		t.Parallel()
		paths, cfg := newUnitPathsAndCfg(t)
		seedRecent(t, paths, outbox.RecentSession{
			SessionKey: "codex:g1", InstanceID: "inst-1", HostSessionID: "h1",
			Scope: "repo:acme/a", Domain: "work", PersonaMode: "interactive", BoundAt: unitNowMs, UpdatedAt: unitNowMs,
		})
		srv := newUnitServer(t, paths, cfg, Options{LauncherID: "inst-1", Getenv: mapGetenv(map[string]string{"TEST_HOST_SESSION_ID": "h1"})})
		if c, err := srv.resolveCaller(unitNowMs + 30_000); err != nil || c.key != "codex:g1" {
			t.Fatalf("resolve g1: (%+v, %v)", c, err)
		}
		// Under 60s delta: keepalive must NOT rewrite UpdatedAt.
		if list, _ := outbox.ReadRecentSessions(paths.RecentSessionsFile()); list[0].UpdatedAt != unitNowMs {
			t.Fatalf("keepalive rewrote under 60s threshold: %+v", list[0])
		}
		// At >= 60s delta: keepalive advances UpdatedAt while preserving BoundAt.
		if _, err := srv.resolveCaller(unitNowMs + 65_000); err != nil {
			t.Fatal(err)
		}
		if list, _ := outbox.ReadRecentSessions(paths.RecentSessionsFile()); list[0].BoundAt != unitNowMs || list[0].UpdatedAt != unitNowMs+65_000 {
			t.Fatalf("keepalive failed to refresh UpdatedAt: %+v", list[0])
		}

		// Dropping g1 and inserting unrelated g2 without ReplacedBy must fail with errUnbound.
		if err := os.Remove(paths.RecentSessionsFile()); err != nil {
			t.Fatal(err)
		}
		seedRecent(t, paths, outbox.RecentSession{
			SessionKey: "codex:g2", InstanceID: "inst-1", HostSessionID: "h1",
			Scope: "repo:acme/b", Domain: "work", PersonaMode: "interactive", UpdatedAt: unitNowMs + 70_000,
		})
		if _, err := srv.resolveCaller(unitNowMs + 70_000); !errors.Is(err, errUnbound) {
			t.Fatalf("unlinked rotation = %v, want errUnbound", err)
		}

		// Explicit operator startup flags (SessionKey + Scope, absent from cache) grant canRead=true.
		opSrv := newUnitServer(t, paths, cfg, Options{SessionKey: "claude-code:op-flag", Scope: "repo:acme/op"})
		c, err := opSrv.resolveCaller(unitNowMs)
		if err != nil || c.key != "claude-code:op-flag" || !c.canRead || c.HookBound || c.Domain != "work" {
			t.Fatalf("operator flags resolveCaller = (%+v, %v)", c, err)
		}

		// Contradictory narrowing (repo work scope + life domain) fails with empty visible domains.
		narrowSrv := newUnitServer(t, paths, cfg, Options{Scope: "repo:acme/op", Domain: "life"})
		if _, err := narrowSrv.resolveCaller(unitNowMs); err == nil || !strings.Contains(err.Error(), "no visible domains") {
			t.Fatalf("expected empty visible domains error, got %v", err)
		}
	})

	t.Run("concurrent_dead_process_claim_grants_strictly_one_launcher", func(t *testing.T) {
		t.Parallel()
		paths, cfg := newUnitPathsAndCfg(t)
		seedRecent(t, paths, outbox.RecentSession{
			SessionKey: "claude-code:race-dead", InstanceID: deadProcID, NativeConfirmed: true,
			Scope: "repo:acme/app", Domain: "work", PersonaMode: "interactive", BoundAt: unitNowMs, UpdatedAt: unitNowMs,
		})

		var arrived atomic.Int32
		release := make(chan struct{})
		barrierEnv := func() func(string) string {
			var once sync.Once
			return func(k string) string {
				if k == "H8S_SCOPE" {
					once.Do(func() {
						if arrived.Add(1) == 2 {
							close(release)
						}
						<-release
					})
				}
				if k == "CLAUDE_CODE_SESSION_ID" {
					return "race-dead"
				}
				return ""
			}
		}

		srvA := newUnitServer(t, paths, cfg, Options{LauncherID: "instance:live-a", Getenv: barrierEnv()})
		srvB := newUnitServer(t, paths, cfg, Options{LauncherID: "instance:live-b", Getenv: barrierEnv()})

		var cA, cB caller
		var errA, errB error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); cA, errA = srvA.resolveCaller(unitNowMs + 5000) }()
		go func() { defer wg.Done(); cB, errB = srvB.resolveCaller(unitNowMs + 5000) }()
		wg.Wait()

		if errA != nil || errB != nil {
			t.Fatalf("unexpected resolve errors: errA=%v errB=%v", errA, errB)
		}
		if cA.canRead == cB.canRead {
			t.Fatalf("expected strictly one launcher to claim dead session: A=%+v B=%+v", cA, cB)
		}
		winnerID, winnerSrv, loserSrv := "instance:live-a", srvA, srvB
		if !cA.canRead {
			winnerID, winnerSrv, loserSrv = "instance:live-b", srvB, srvA
		}
		if retry, err := loserSrv.resolveCaller(unitNowMs + 6000); err != nil || retry.canRead || retry.key != "mcp:default" {
			t.Fatalf("losing launcher gained access on retry: (%+v, %v)", retry, err)
		}
		if stillOK, err := winnerSrv.resolveCaller(unitNowMs + 6000); err != nil || !stillOK.canRead || stillOK.key != "claude-code:race-dead" {
			t.Fatalf("winning launcher lost access on retry: (%+v, %v)", stillOK, err)
		}
		if recent, err := outbox.ReadRecentSessions(paths.RecentSessionsFile()); err != nil || len(recent) != 1 || recent[0].InstanceID != winnerID {
			t.Fatalf("expected recent_sessions InstanceID=%q, got %+v err=%v", winnerID, recent, err)
		}
	})
}

func TestPrepareRecordGuards(t *testing.T) {
	t.Parallel()

	paths, cfg := newUnitPathsAndCfg(t)
	srv := newUnitServer(t, paths, cfg, Options{})

	interactiveCaller := caller{
		Caller:  outbox.Caller{Scope: "repo:acme/app", Domain: "work", PersonaMode: "interactive", VisibleDomains: []string{"work"}},
		key:     "codex:main",
		canRead: true,
	}
	workerCaller := caller{
		Caller:  outbox.Caller{Scope: "repo:acme/app", Domain: "work", PersonaMode: "worker", VisibleDomains: []string{"work"}},
		key:     "codex:agent-w1",
		canRead: true,
	}

	cases := []struct {
		name      string
		c         caller
		req       record.Request
		argKey    string
		wantErr   string
		wantActor string
		wantScope string
		wantDom   string
		wantInfS  bool
		wantInfD  bool
	}{
		{
			name:      "matching_arg_key_and_inferred_defaults",
			c:         interactiveCaller,
			req:       record.Request{Action: outbox.KindNote},
			argKey:    "codex:main",
			wantActor: "agent",
			wantScope: "repo:acme/app",
			wantDom:   "work",
			wantInfS:  true,
			wantInfD:  true,
		},
		{
			name:    "invalid_arg_key_rejected",
			c:       interactiveCaller,
			req:     record.Request{Action: outbox.KindNote},
			argKey:  "bad/key",
			wantErr: "session_key",
		},
		{
			name:    "mismatched_arg_key_rejected",
			c:       interactiveCaller,
			req:     record.Request{Action: outbox.KindNote},
			argKey:  "codex:other",
			wantErr: "does not match the caller",
		},
		{
			name:    "worker_blocks_note",
			c:       workerCaller,
			req:     record.Request{Action: outbox.KindNote},
			wantErr: "worker cannot authorize",
		},
		{
			name:      "worker_allows_handoff_and_forces_actor",
			c:         workerCaller,
			req:       record.Request{Action: outbox.KindHandoff, Actor: "human"},
			wantActor: "worker",
			wantScope: "repo:acme/app",
			wantDom:   "work",
			wantInfS:  true,
			wantInfD:  true,
		},
		{
			name:    "domain_not_visible_to_caller",
			c:       interactiveCaller,
			req:     record.Request{Action: outbox.KindNote, Scope: "workspace:general", Domain: "life"},
			wantErr: "domain not visible to this caller",
		},
		{
			name: "domain_not_visible_in_target_scope",
			c: caller{
				Caller: outbox.Caller{Scope: "workspace:general", Domain: "life", VisibleDomains: []string{"work", "life"}},
				key:    "codex:general",
			},
			req:     record.Request{Action: outbox.KindNote, Scope: "repo:acme/app", Domain: "life"},
			wantErr: "domain not visible in target scope",
		},
		{
			name: "rule_scope_filter_visibility_checked",
			c: caller{
				Caller: outbox.Caller{Scope: "workspace:general", Domain: "life", VisibleDomains: []string{"work", "life"}},
				key:    "codex:general",
			},
			req:     record.Request{Action: outbox.KindRule, Domain: "life", ScopeFilter: "repo:acme/app"},
			wantErr: "domain not visible in rule scope",
		},
		{
			name:      "explicit_target_clears_inferred_flags",
			c:         interactiveCaller,
			req:       record.Request{Action: outbox.KindNote, Scope: "repo:acme/other", Domain: "work"},
			wantActor: "agent",
			wantScope: "repo:acme/other",
			wantDom:   "work",
			wantInfS:  false,
			wantInfD:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := tc.req
			err := tc.c.prepareRecord(srv, &req, tc.argKey)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("prepareRecord err = %v, want substring %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("prepareRecord unexpected error: %v", err)
			}
			if req.Actor != tc.wantActor || req.Scope != tc.wantScope || req.Domain != tc.wantDom ||
				req.ScopeInferred != tc.wantInfS || req.DomainInferred != tc.wantInfD || req.SessionKey != tc.c.key {
				t.Fatalf("unexpected prepared request: %+v", req)
			}
		})
	}
}
