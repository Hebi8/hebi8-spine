package mcp_test

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/hook"
	"github.com/Hebi8/hebi8-spine/internal/host"
	"github.com/Hebi8/hebi8-spine/internal/lock"
	"github.com/Hebi8/hebi8-spine/internal/mcp"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/record"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

func TestPrintOwnLauncherHelper(t *testing.T) {
	if os.Getenv("H8S_PRINT_LAUNCHER") != "1" {
		return
	}
	fmt.Print(host.Launcher())
	os.Exit(0)
}

func TestMCPRecordRejectsAnchorOverride(t *testing.T) {
	now := time.UnixMilli(1797100000000)
	paths, cfg, _ := setupMCPTestWorkspace(t, now.UnixMilli())
	reader := spine.NewReader(paths, cfg)
	defer reader.Close()

	srv := mcp.NewServer(paths, cfg, reader, mcp.Options{
		Scope:            "repo:acme/app",
		Domain:           "work",
		SessionKey:       "claude-code:anchor-test",
		DisableSpawnSync: true,
		NowFn:            func() time.Time { return now },
	})

	res := invokeMCPTool(t, srv, "h8s_record", map[string]any{
		"action":   "note",
		"title":    "override attempt",
		"decision": "must fail",
		"anchor":   "cli://desk@t1797100000000",
	})
	if !res.IsError || !strings.Contains(res.Text, "anchor override is only supported by CLI h8s record") {
		t.Fatalf("expected anchor override rejection, got: %+v", res)
	}
	ops, err := outbox.ReadAll(paths.OutboxFile())
	if err != nil || len(ops) != 0 {
		t.Fatalf("expected 0 outbox ops after rejected anchor override, got ops=%d err=%v", len(ops), err)
	}
}

func TestMCPDeadProcessResumeLiveGuardAmbientRejectAndKeepalive(t *testing.T) {
	const (
		deadLauncher = "process:2147483000:11111"
		newLauncher  = "process:2147483001:22222"
		scope        = "repo:acme/sync-bus"
	)

	t.Run("dead_process_resume_migrates_instance_and_preserves_metadata", func(t *testing.T) {
		now := time.UnixMilli(1797200000000)
		paths, cfg, dir := setupMCPTestWorkspace(t, now.UnixMilli())
		reader := spine.NewReader(paths, cfg)
		defer reader.Close()

		env := func(k string) string {
			if k == "CLAUDE_CODE_SESSION_ID" {
				return "resume-dead-1"
			}
			return ""
		}
		if _, err := hook.Run(t.Context(), paths, cfg, reader, hook.Options{
			Host:             hook.HostClaude,
			LauncherID:       deadLauncher,
			ScopeFlag:        scope,
			Stdin:            strings.NewReader(`{"hook_event_name":"SessionStart","session_id":"resume-dead-1","cwd":"` + dir + `"}`),
			Getenv:           env,
			Now:              now,
			DisableSpawnSync: true,
		}); err != nil {
			t.Fatal(err)
		}

		// Resume in a brand-new CLI process (newLauncher) 10 seconds later without firing a new hook.
		resumedAt := now.Add(10 * time.Second)
		srv := mcp.NewServer(paths, cfg, reader, mcp.Options{
			LauncherID:       newLauncher,
			Cwd:              dir,
			Getenv:           env,
			NowFn:            func() time.Time { return resumedAt },
			DisableSpawnSync: true,
		})

		recRes := invokeMCPTool(t, srv, "h8s_recall", map[string]any{"query": "test"})
		if recRes.IsError {
			t.Fatalf("resumed CLI h8s_recall failed: %s", recRes.Text)
		}
		writeRes := invokeMCPTool(t, srv, "h8s_record", map[string]any{
			"action":   "handoff",
			"work_key": "wk:resumed",
			"summary":  "resumed after dead launcher exit",
		})
		var got record.Result
		if writeRes.IsError || json.Unmarshal([]byte(writeRes.Text), &got) != nil ||
			!strings.Contains(got.Anchor, "/claude-code:resume-dead-1@t") ||
			got.Scope != scope || got.Domain != "work" || got.PendingSource {
			t.Fatalf("unexpected resumed h8s_record result: %+v", writeRes)
		}

		recent, err := outbox.ReadRecentSessions(paths.RecentSessionsFile())
		if err != nil {
			t.Fatal(err)
		}
		var found *outbox.RecentSession
		for i := range recent {
			if recent[i].SessionKey == "claude-code:resume-dead-1" {
				found = &recent[i]
				break
			}
		}
		if found == nil {
			t.Fatalf("missing recent session entry after resume migration")
		}
		if found.InstanceID != newLauncher || found.UpdatedAt != resumedAt.UnixMilli() ||
			found.BoundAt != now.UnixMilli() || !found.NativeConfirmed ||
			found.Scope != scope || found.Domain != "work" || found.PersonaMode != "interactive" {
			t.Fatalf("unexpected migrated recent session entry: %+v", *found)
		}
	})

	t.Run("live_process_refuses_takeover", func(t *testing.T) {
		if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
			t.Skip("real launcher liveness probe requires darwin or linux")
		}
		liveLauncher := host.Launcher()
		if !strings.HasPrefix(liveLauncher, "process:") || !host.LauncherAlive(liveLauncher) {
			t.Skipf("host.Launcher() unavailable in test environment: %q", liveLauncher)
		}

		now := time.UnixMilli(1797210000000)
		paths, cfg, dir := setupMCPTestWorkspace(t, now.UnixMilli())
		reader := spine.NewReader(paths, cfg)
		defer reader.Close()

		env := func(k string) string {
			if k == "CLAUDE_CODE_SESSION_ID" {
				return "live-owned-1"
			}
			return ""
		}
		if _, err := hook.Run(t.Context(), paths, cfg, reader, hook.Options{
			Host:             hook.HostClaude,
			LauncherID:       liveLauncher,
			ScopeFlag:        scope,
			Stdin:            strings.NewReader(`{"hook_event_name":"SessionStart","session_id":"live-owned-1","cwd":"` + dir + `"}`),
			Getenv:           env,
			Now:              now,
			DisableSpawnSync: true,
		}); err != nil {
			t.Fatal(err)
		}

		// Another process with the same native env var MUST NOT steal a live launcher's binding.
		rival := mcp.NewServer(paths, cfg, reader, mcp.Options{
			LauncherID:       newLauncher,
			Cwd:              dir,
			Getenv:           env,
			NowFn:            func() time.Time { return now.Add(5 * time.Second) },
			DisableSpawnSync: true,
		})
		if res := invokeMCPTool(t, rival, "h8s_recall", map[string]any{"query": "test"}); !res.IsError {
			t.Fatalf("rival process stole live launcher's read access: %s", res.Text)
		}
		writeRes := invokeMCPTool(t, rival, "h8s_record", map[string]any{
			"action":   "handoff",
			"work_key": "wk:rival",
			"summary":  "must stay unbound",
		})
		if writeRes.IsError || !strings.Contains(writeRes.Text, `"pending_source":true`) || !strings.Contains(writeRes.Text, "mcp:default@t") {
			t.Fatalf("rival process hijacked live launcher's session: %+v", writeRes)
		}
	})

	t.Run("ambient_native_key_blocks_dead_process_resume", func(t *testing.T) {
		now := time.UnixMilli(1797220000000)
		paths, cfg, dir := setupMCPTestWorkspace(t, now.UnixMilli())
		reader := spine.NewReader(paths, cfg)
		defer reader.Close()

		env := func(k string) string {
			if k == "CLAUDE_CODE_SESSION_ID" {
				return "leaked-dead-1"
			}
			return ""
		}
		// Original session under dead launcher.
		if _, err := hook.Run(t.Context(), paths, cfg, reader, hook.Options{
			Host:             hook.HostClaude,
			LauncherID:       deadLauncher,
			ScopeFlag:        scope,
			Stdin:            strings.NewReader(`{"hook_event_name":"SessionStart","session_id":"leaked-dead-1","cwd":"` + dir + `"}`),
			Getenv:           env,
			Now:              now,
			DisableSpawnSync: true,
		}); err != nil {
			t.Fatal(err)
		}
		// Another session observed CLAUDE_CODE_SESSION_ID=leaked-dead-1 as an ambient leaked env var.
		if _, err := hook.Run(t.Context(), paths, cfg, reader, hook.Options{
			Host:             hook.HostClaude,
			LauncherID:       "process:2147483002:33333",
			ScopeFlag:        "workspace:general",
			Stdin:            strings.NewReader(`{"hook_event_name":"SessionStart","session_id":"unrelated-2","cwd":"` + dir + `"}`),
			Getenv:           env,
			Now:              now.Add(time.Second),
			DisableSpawnSync: true,
		}); err != nil {
			t.Fatal(err)
		}

		srv := mcp.NewServer(paths, cfg, reader, mcp.Options{
			LauncherID:       newLauncher,
			Cwd:              dir,
			Getenv:           env,
			NowFn:            func() time.Time { return now.Add(5 * time.Second) },
			DisableSpawnSync: true,
		})
		if res := invokeMCPTool(t, srv, "h8s_recall", map[string]any{"query": "test"}); !res.IsError {
			t.Fatalf("ambient-leaked native key was adopted via dead-process resume: %s", res.Text)
		}
	})

	t.Run("active_session_keepalive_survives_past_24h_and_idle_expires", func(t *testing.T) {
		t0 := time.UnixMilli(1797230000000)
		cur := t0
		paths, cfg, dir := setupMCPTestWorkspace(t, t0.UnixMilli())
		reader := spine.NewReader(paths, cfg)
		defer reader.Close()

		env := func(k string) string {
			if k == "CODEX_THREAD_ID" {
				return "long-lived-1"
			}
			return ""
		}
		if _, err := hook.Run(t.Context(), paths, cfg, reader, hook.Options{
			Host:             hook.HostCodex,
			LauncherID:       newLauncher,
			ScopeFlag:        scope,
			Stdin:            strings.NewReader(`{"hook_event_name":"SessionStart","session_id":"long-lived-1","cwd":"` + dir + `"}`),
			Getenv:           env,
			Now:              t0,
			DisableSpawnSync: true,
		}); err != nil {
			t.Fatal(err)
		}

		srv := mcp.NewServer(paths, cfg, reader, mcp.Options{
			LauncherID:       newLauncher,
			Cwd:              dir,
			Getenv:           env,
			NowFn:            func() time.Time { return cur },
			DisableSpawnSync: true,
		})

		// Periodic active calls across 36h (> 24h from BoundAt) must stay bound and refresh UpdatedAt.
		for _, offset := range []time.Duration{12 * time.Hour, 23 * time.Hour, 25 * time.Hour, 36 * time.Hour} {
			cur = t0.Add(offset)
			res := invokeMCPTool(t, srv, "h8s_recall", map[string]any{"query": "keepalive"})
			if res.IsError {
				t.Fatalf("active session disconnected at +%v: %s", offset, res.Text)
			}
		}

		recent, err := outbox.ReadRecentSessions(paths.RecentSessionsFile())
		if err != nil || len(recent) != 1 {
			t.Fatalf("unexpected recent sessions: %+v err=%v", recent, err)
		}
		if recent[0].BoundAt != t0.UnixMilli() || recent[0].UpdatedAt != t0.Add(36*time.Hour).UnixMilli() {
			t.Fatalf("expected BoundAt=%d UpdatedAt=%d, got %+v", t0.UnixMilli(), t0.Add(36*time.Hour).UnixMilli(), recent[0])
		}

		// Going completely idle for >24h after the last call still expires.
		cur = t0.Add(36*time.Hour + 25*time.Hour)
		if res := invokeMCPTool(t, srv, "h8s_recall", map[string]any{"query": "expired"}); !res.IsError {
			t.Fatalf("session idle >24h should expire, got: %s", res.Text)
		}
	})

	t.Run("concurrent_dead_process_resume_grants_at_most_one_launcher", func(t *testing.T) {
		if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
			t.Skip("real launcher liveness probe requires darwin or linux")
		}
		launcherA := host.Launcher()
		cmd := exec.Command(os.Args[0], "-test.run=^TestPrintOwnLauncherHelper$")
		cmd.Env = append(os.Environ(), "H8S_PRINT_LAUNCHER=1")
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("resolve second live launcher: %v", err)
		}
		launcherB := strings.TrimSpace(string(out))
		if !strings.HasPrefix(launcherA, "process:") || !strings.HasPrefix(launcherB, "process:") ||
			launcherA == launcherB || !host.LauncherAlive(launcherA) || !host.LauncherAlive(launcherB) {
			t.Skipf("two distinct live launchers unavailable: A=%q B=%q", launcherA, launcherB)
		}

		now := time.UnixMilli(1797240000000)
		paths, cfg, dir := setupMCPTestWorkspace(t, now.UnixMilli())
		reader := spine.NewReader(paths, cfg)
		defer reader.Close()

		env := func(k string) string {
			if k == "CLAUDE_CODE_SESSION_ID" {
				return "race-dead-1"
			}
			return ""
		}
		if _, err := hook.Run(t.Context(), paths, cfg, reader, hook.Options{
			Host:             hook.HostClaude,
			LauncherID:       deadLauncher,
			ScopeFlag:        scope,
			Stdin:            strings.NewReader(`{"hook_event_name":"SessionStart","session_id":"race-dead-1","cwd":"` + dir + `"}`),
			Getenv:           env,
			Now:              now,
			DisableSpawnSync: true,
		}); err != nil {
			t.Fatal(err)
		}

		resumedAt := now.Add(5 * time.Second)
		srvA := mcp.NewServer(paths, cfg, reader, mcp.Options{
			LauncherID: launcherA, Cwd: dir, Getenv: env,
			NowFn: func() time.Time { return resumedAt }, DisableSpawnSync: true,
		})
		srvB := mcp.NewServer(paths, cfg, reader, mcp.Options{
			LauncherID: launcherB, Cwd: dir, Getenv: env,
			NowFn: func() time.Time { return resumedAt }, DisableSpawnSync: true,
		})

		// Hold recent_sessions.lock while both live launchers read the dead entry and race to claim it.
		fl, err := lock.AcquireExclusive(paths.RecentSessionsLock())
		if err != nil {
			t.Fatal(err)
		}
		var resA, resB mcpToolCallResult
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			resA = invokeMCPTool(t, srvA, "h8s_recall", map[string]any{"query": "race"})
		}()
		go func() {
			defer wg.Done()
			resB = invokeMCPTool(t, srvB, "h8s_recall", map[string]any{"query": "race"})
		}()
		time.Sleep(40 * time.Millisecond)
		if err := fl.Close(); err != nil {
			t.Fatal(err)
		}
		wg.Wait()

		okCount := 0
		var winnerLauncher string
		var winnerSrv, loserSrv *mcp.Server
		if !resA.IsError {
			okCount++
			winnerLauncher = launcherA
			winnerSrv = srvA
			loserSrv = srvB
		}
		if !resB.IsError {
			okCount++
			winnerLauncher = launcherB
			winnerSrv = srvB
			loserSrv = srvA
		}
		if okCount != 1 {
			t.Fatalf("expected exactly 1 launcher to win concurrent dead-process resume, got %d (A=%+v, B=%+v)", okCount, resA, resB)
		}

		// Loser must stay unbound while winner remains alive and authorized.
		if retry := invokeMCPTool(t, loserSrv, "h8s_recall", map[string]any{"query": "race"}); !retry.IsError {
			t.Fatalf("losing launcher unexpectedly gained read access: %+v", retry)
		}
		if stillOK := invokeMCPTool(t, winnerSrv, "h8s_recall", map[string]any{"query": "race"}); stillOK.IsError {
			t.Fatalf("winning launcher lost access: %+v", stillOK)
		}
		recent, err := outbox.ReadRecentSessions(paths.RecentSessionsFile())
		if err != nil || len(recent) != 1 || recent[0].InstanceID != winnerLauncher {
			t.Fatalf("expected recent_sessions InstanceID=%q, got %+v err=%v", winnerLauncher, recent, err)
		}
	})
}
