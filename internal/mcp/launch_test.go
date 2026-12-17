package mcp_test

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/hook"
	"github.com/Hebi8/hebi8-spine/internal/mcp"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/record"
	"github.com/Hebi8/hebi8-spine/internal/store"
	"github.com/Hebi8/hebi8-spine/internal/syncer"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

type launchFixture struct {
	t     *testing.T
	now   time.Time
	paths config.Paths
	cfg   *config.Config
	dir   string
	r     *spine.Reader
}

func launchTest(t *testing.T) *launchFixture {
	t.Helper()
	now := time.UnixMilli(1800000000000)
	paths, cfg, dir := setupMCPTestWorkspace(t, now.UnixMilli())
	cfg.HostSessionIDEnvs = []string{"EXAMPLE_SESSION"}
	r := spine.NewReader(paths, cfg)
	t.Cleanup(func() { r.Close() })
	return &launchFixture{t: t, now: now, paths: paths, cfg: cfg, dir: dir, r: r}
}
func (f *launchFixture) server(instance string, env map[string]string) *mcp.Server {
	return mcp.NewServer(f.paths, f.cfg, f.r, mcp.Options{LauncherID: instance, Cwd: f.dir, Getenv: func(k string) string { return env[k] }, NowFn: func() time.Time { return f.now }, DisableSpawnSync: true})
}
func (f *launchFixture) bind(instance, sid, key, scope, mode, source string) hook.Outcome {
	f.t.Helper()
	f.now = f.now.Add(time.Second)
	got, err := hook.Run(f.t.Context(), f.paths, f.cfg, f.r, hook.Options{Host: hook.HostCodex, ScopeFlag: scope, LauncherID: instance, Now: f.now, DisableSpawnSync: true,
		Getenv: func(k string) string {
			return map[string]string{"EXAMPLE_SESSION": sid, "H8S_MODE": mode, "H8S_DOMAIN": "work"}[k]
		},
		Stdin: strings.NewReader(fmt.Sprintf(`{"session_id":%q,"source":%q,"cwd":%q}`, key, source, f.dir)),
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return got
}
func (f *launchFixture) checkCaller(s *mcp.Server, key, scope string) {
	f.t.Helper()
	res := invokeMCPTool(f.t, s, "h8s_recall", map[string]any{"domain": "all", "scope": "workspace:general"})
	var rec spine.RecallResult
	if res.IsError || json.Unmarshal([]byte(res.Text), &rec) != nil || !slices.Equal(rec.VisibleDomains, []string{"work"}) {
		f.t.Fatalf("wrong visibility: %s", res.Text)
	}
	res = invokeMCPTool(f.t, s, "h8s_record", map[string]any{"action": "handoff", "work_key": "launch", "summary": "ready"})
	var written record.Result
	if res.IsError || json.Unmarshal([]byte(res.Text), &written) != nil || written.PendingSource || !strings.Contains(written.Anchor, "/codex:"+key+"@t") || written.Scope != scope || written.Domain != "work" {
		f.t.Fatalf("wrong caller: %s", res.Text)
	}
}

func TestAsymmetricLauncherSignalsAndResume(t *testing.T) {
	for _, first := range []bool{false, true} {
		t.Run(fmt.Sprintf("mcp-first-%t", first), func(t *testing.T) {
			f := launchTest(t)
			const repo = "repo:example/team"
			var srv *mcp.Server
			if first {
				srv = f.server("launcher", nil)
				sendMCPHandshakeJSONL(t, srv)
				if r := invokeMCPTool(t, srv, "h8s_recall", nil); !r.IsError {
					t.Fatal("unbound read")
				}
			}
			f.bind("launcher", "logical", "A", repo, "interactive", "startup")
			if !first {
				srv = f.server("launcher", nil)
			}
			f.bind("other", "logical", "sibling", "workspace:general", "interactive", "startup")
			f.checkCaller(srv, "A", repo)
			f.bind("launcher", "logical", "B", "workspace:general", "interactive", "startup")
			f.checkCaller(srv, "B", "workspace:general")
			// A delayed duplicate lacks the host's explicit resume signal.
			f.bind("launcher", "logical", "A", repo, "interactive", "compact")
			f.checkCaller(srv, "B", "workspace:general")
			f.bind("launcher", "logical", "A", repo, "interactive", "resume")
			f.checkCaller(srv, "A", repo)
			f.checkCaller(f.server("launcher", nil), "A", repo)
		})
	}
}

func TestAsymmetricSignalsCannotResolveAmbiguity(t *testing.T) {
	for _, test := range []string{"other-launcher", "multiplex", "parent", "multi-env", "conflicting-host", "worker"} {
		t.Run(test, func(t *testing.T) {
			f := launchTest(t)
			env := map[string]string{}
			instance, mode := "shared", "interactive"
			switch test {
			case "other-launcher":
				instance = "other"
			case "parent":
				env["CODEX_THREAD_ID"] = "parent"
			case "multi-env":
				env["CODEX_THREAD_ID"] = "child"
				env["CLAUDE_CODE_SESSION_ID"] = "parent"
			case "conflicting-host":
				env["EXAMPLE_SESSION"] = "other"
			case "worker":
				mode = "worker"
			case "multiplex":
				f.bind("shared", "different", "other", "workspace:general", "interactive", "startup")
			}
			f.bind(instance, "logical", "child", "workspace:general", mode, "startup")
			s := f.server("shared", env)
			if got := invokeMCPTool(t, s, "h8s_recall", map[string]any{"domain": "all"}); !got.IsError {
				t.Fatalf("unproven caller read: %s", got.Text)
			}
			got := invokeMCPTool(t, s, "h8s_record", map[string]any{"action": "note", "title": "test", "decision": "test"})
			if !got.IsError && !strings.Contains(got.Text, `"pending_source":true`) {
				t.Fatalf("assumed caller: %s", got.Text)
			}
		})
	}
}

func TestUnboundRetainsWriteCeilingWithoutGrantingReads(t *testing.T) {
	for _, test := range []string{"cwd", "scope", "domain", "eviction"} {
		t.Run(test, func(t *testing.T) {
			f := launchTest(t)
			const repo = "repo:example/team"
			env := map[string]string{}
			switch test {
			case "cwd":
				f.cfg.PathRules = []config.PathRule{{Path: f.dir, Scope: repo}}
			case "scope":
				env["H8S_SCOPE"] = repo
			case "domain":
				env["H8S_DOMAIN"] = "work"
			case "eviction":
				f.bind("shared", "logical", "one", repo, "interactive", "startup")
			}
			s := f.server("shared", env)
			if test == "eviction" {
				if err := os.Remove(f.paths.RecentSessionsFile()); err != nil {
					t.Fatal(err)
				}
			}
			if got := invokeMCPTool(t, s, "h8s_recall", map[string]any{"domain": "work"}); !got.IsError {
				t.Fatal("write ceiling authorized a read")
			}
			if got := invokeMCPTool(t, s, "h8s_record", map[string]any{"action": "note", "title": "bad", "decision": "bad", "scope": "workspace:general", "domain": "life"}); !got.IsError {
				t.Fatal("lost launch ceiling")
			}
			got := invokeMCPTool(t, s, "h8s_record", map[string]any{"action": "note", "title": "pending", "decision": "pending"})
			if got.IsError || !strings.Contains(got.Text, `"pending_source":true`) {
				t.Fatal(got.Text)
			}
			ops, err := outbox.ReadAll(f.paths.OutboxFile())
			if err != nil {
				t.Fatal(err)
			}
			op := ops[len(ops)-1]
			if op.BoundCaller() || op.Caller == nil || !slices.Equal(op.Caller.VisibleDomains, []string{"work"}) {
				t.Fatalf("lost queued limits: %+v", op)
			}
			st, err := f.r.LoadState(t.Context(), f.now.UnixMilli())
			if err != nil || len(st.EventNotes) != 0 {
				t.Fatal("pending projection leaked", err)
			}
		})
	}
}
func TestClosingReceiptsArePerGeneration(t *testing.T) {
	for _, syncEach := range []bool{false, true} {
		t.Run(fmt.Sprintf("prune-each-%t", syncEach), func(t *testing.T) {
			f := launchTest(t)
			f.cfg.Sync.Transport = config.SyncTransportLocal
			const instance, sid, scope = "instance", "logical", "repo:example/team"
			launch := func() *mcp.Server { return f.server(instance, nil) }
			current := launch()
			checkProjection := func(want string) {
				t.Helper()
				got, err := f.r.Recall(t.Context(), spine.RecallRequest{WorkspaceScope: scope})
				if err != nil {
					t.Fatal(err)
				}
				st, err := f.r.LoadOpeningState(t.Context(), f.now.UnixMilli(), scope)
				if err != nil {
					t.Fatal(err)
				}
				for _, notes := range [][]spine.EventNote{st.EventNotes, got.Notes} {
					if want == "" && len(notes) != 0 || want != "" && (len(notes) != 1 || notes[0].Title != want) {
						t.Fatalf("want %q only, found %+v", want, notes)
					}
				}
			}
			doSync := func(want string) {
				t.Helper()
				res, err := syncer.RunWithOptions(t.Context(), f.paths, f.cfg, syncer.RunOptions{NowMs: f.now.UnixMilli()})
				if err != nil || res.Rejected != 0 {
					t.Fatal(res, err)
				}
				w, err := store.OpenWriter(t.Context(), f.paths)
				if err != nil {
					t.Fatal(err)
				}
				defer w.Close()
				var mode string
				if err = w.DB().QueryRow("SELECT persona_mode FROM session_bindings WHERE session_key='codex:key'").Scan(&mode); err != nil || mode != want {
					t.Fatalf("mode %q expected %q: %v", mode, want, err)
				}
			}
			seen := map[string]bool{}
			for i := range 3 {
				if i == 2 {
					if err := os.Remove(f.paths.RecentSessionsFile()); err != nil {
						t.Fatal(err)
					}
				}
				on := f.bind(instance, sid, "key", scope, "interactive", "startup")
				if !on.BindWritten || seen[on.BindOpID] {
					t.Fatal("missing active generation", on)
				}
				seen[on.BindOpID] = true
				if duplicate := f.bind(instance, sid, "key", scope, "interactive", "compact"); duplicate.BindWritten {
					t.Fatal("duplicate active bind", duplicate)
				}
				if syncEach {
					doSync("interactive")
				}
				checkProjection("")
				name := fmt.Sprintf("pending-%d", i)
				if res := invokeMCPTool(t, current, "h8s_record", map[string]any{"action": "note", "title": name, "decision": "test"}); res.IsError || strings.Contains(res.Text, "mcp:default") {
					t.Fatal(res.Text)
				}
				checkProjection(name)
				idle := launch()
				off := f.bind(instance, sid, "key", scope, "off", "startup")
				if !off.BindWritten || seen[off.BindOpID] {
					t.Fatal("lost off generation", off)
				}
				seen[off.BindOpID] = true
				// No intervening sync. The raw off operation must not obscure the
				// launcher association provided by the cache at the exact same time.
				for _, srv := range []*mcp.Server{idle, current, launch()} {
					if res := invokeMCPTool(t, srv, "h8s_record", map[string]any{"action": "handoff", "work_key": "off", "summary": "cannot queue"}); !res.IsError || !strings.Contains(res.Text, "session is off") {
						t.Fatalf("off entered placeholder path: %s", res.Text)
					}
					if res := invokeMCPTool(t, srv, "h8s_recall", nil); !res.IsError || !strings.Contains(res.Text, "session is off") {
						t.Fatalf("off read: %s", res.Text)
					}
				}
				if repeat := f.bind(instance, sid, "key", scope, "off", "compact"); repeat.BindWritten || repeat.BindOpID != off.BindOpID {
					t.Fatal("duplicate off bind", repeat)
				}
				checkProjection("")
				if syncEach || i == 2 {
					doSync("off")
					checkProjection("")
				}
			}
			ops, err := outbox.ReadAll(f.paths.OutboxFile())
			if err != nil || len(ops) != 3 {
				t.Fatal("wrong number of pending ops", len(ops), err)
			}
			for i, op := range ops {
				if !op.BoundCaller() || op.Caller.Generation != i || !seen[op.ClosingID()] {
					t.Fatalf("op %d: %+v", i, op)
				}
			}
		})
	}
}
