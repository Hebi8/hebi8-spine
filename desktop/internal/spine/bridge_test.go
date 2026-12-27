package spine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/desktop/internal/config"
)

func TestDirectWebAccountsCRUDLossless(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	env := map[string]string{
		"H8S_CONFIG_DIR": filepath.Join(home, "h8s-cfg"),
		"H8S_DATA_DIR":   filepath.Join(home, "h8s-data"),
		"H8S_CACHE_DIR":  filepath.Join(home, "h8s-cache"),
	}
	paths := config.ResolveWith(func(k string) string { return env[k] }, home)
	if err := os.MkdirAll(paths.H8SConfigDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.H8SConfigFile(), []byte(`{
		"profile": "companion",
		"future_flag": {"keep": true},
		"web_accounts": [
			{"provider": "chatgpt", "account_key": "keep_me", "compile_policy": "archive_only", "future_acct_field": {"v": 2}}
		]
	}`), 0o600); err != nil {
		t.Fatal(err)
	}

	b := NewBridge(paths)
	defer b.Close()

	// Invalid scope/domain lens rejected with ErrInvalidAccount.
	_, err := b.UpsertAccount(WebAccount{
		Provider: "gemini", AccountKey: "bad", Scope: "repo:acme/app", Domain: "life",
	})
	if !errors.Is(err, ErrInvalidAccount) {
		t.Fatalf("expected ErrInvalidAccount, got %v", err)
	}

	// Upsert valid route preserves unrelated config keys and sibling row unknown fields.
	saved, err := b.UpsertAccount(WebAccount{
		Provider: "gemini", AccountKey: "u1", Label: "Primary",
		Scope: "repo:acme/app", Domain: "work", InjectMode: "auto", CompilePolicy: "compile",
	})
	if err != nil || saved.Label != "Primary" || saved.Domain != "work" {
		t.Fatalf("UpsertAccount = %+v, err=%v", saved, err)
	}
	if _, err := b.UpsertAccount(WebAccount{
		Provider: "claude", AccountKey: "u2", CompilePolicy: "archive_only",
	}); err != nil {
		t.Fatalf("UpsertAccount claude: %v", err)
	}

	list, err := b.ListAccounts()
	if err != nil || len(list) != 3 {
		t.Fatalf("ListAccounts = %+v err=%v", list, err)
	}

	// DeleteAccount removes target while keeping unknown keys and sibling unknown fields.
	if err := b.DeleteAccount("gemini", "u1"); err != nil {
		t.Fatalf("DeleteAccount: %v", err)
	}
	list2, err := b.ListAccounts()
	if err != nil || len(list2) != 2 || list2[0].AccountKey != "keep_me" || list2[1].AccountKey != "u2" {
		t.Fatalf("ListAccounts after delete = %+v err=%v", list2, err)
	}
	raw, err := os.ReadFile(paths.H8SConfigFile())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"future_acct_field"`) {
		t.Fatalf("sibling account unknown field lost after upsert/delete: %s", raw)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil || doc["future_flag"] == nil {
		t.Fatalf("unknown key lost: %s", raw)
	}
}

func TestCompileLocalAndHubEdgeAndRecordFallback(t *testing.T) {
	home := t.TempDir()
	binDir := filepath.Join(home, "bin")
	env := map[string]string{
		"H8S_CONFIG_DIR": filepath.Join(home, "h8s-cfg"),
		"H8S_DATA_DIR":   filepath.Join(home, "h8s-data"),
		"H8S_CACHE_DIR":  filepath.Join(home, "h8s-cache"),
		"H8S_BIN":        filepath.Join(binDir, "h8s"),
	}
	paths := config.ResolveWith(func(k string) string { return env[k] }, home)
	for _, d := range []string{binDir, paths.H8SConfigDir, paths.H8SDataDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	fakeH8S := filepath.Join(binDir, "h8s")
	script := `#!/bin/sh
if [ "$1" = "compile" ]; then
  echo "compiled:$*"
  exit 0
fi
if [ "$1" = "sync" ]; then
  if [ "$FAKE_SYNC_FAIL" = "1" ]; then echo "hub offline" >&2; exit 1; fi
  echo "synced-ok"
  exit 0
fi
if [ "$1" = "record" ]; then
  echo '{"op_id":"op-test-1","status":"queued"}'
  exit 0
fi
exit 1
`
	if err := os.WriteFile(fakeH8S, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	b := NewBridge(paths)
	defer b.Close()

	// 1. Local topology runs h8s compile.
	if err := os.WriteFile(paths.H8SConfigFile(), []byte(`{"profile":"companion","topology":"local"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	localRes, err := b.Compile(context.Background(), "--stage0-only")
	if err != nil || localRes.Topology != "local" || !strings.Contains(localRes.Output, "compiled:compile --stage0-only") {
		t.Fatalf("local compile = %+v err=%v", localRes, err)
	}

	// 2. Hub-edge dry-run returns preview message without running sync.
	if err := os.WriteFile(paths.H8SConfigFile(), []byte(`{"profile":"companion","topology":"hub-edge"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	dry, err := b.Compile(context.Background(), "--dry-run")
	if err != nil || !strings.Contains(dry.Output, "hub-edge topology") {
		t.Fatalf("hub-edge dry-run = %+v err=%v", dry, err)
	}

	// 3. Hub-edge normal compile delegates to sync.
	live, err := b.Compile(context.Background())
	if err != nil || live.Output != "synced-ok" {
		t.Fatalf("hub-edge compile = %+v err=%v", live, err)
	}

	// 4. Record with failing sync returns queued_outbox=true.
	t.Setenv("FAKE_SYNC_FAIL", "1")
	raw, err := b.Record(context.Background(), RecordRequest{
		Action: "note",
		Fields: map[string]string{"title": "t", "decision": "d", "anchor": "h8c://n/k#id1"},
	})
	if err != nil || !strings.Contains(string(raw), `"queued_outbox":true`) {
		t.Fatalf("expected queued_outbox fallback, got %s err=%v", raw, err)
	}
}

func TestCLIHooksH8CCompanionSync(t *testing.T) {
	t.Parallel()

	h8sScript := `#!/bin/sh
if [ "$1" = "setup" ] && [ "$2" = "all" ] && [ "$3" = "--dry-run" ]; then
  echo '{"changed":false,"dry_run":true,"clients":[{"name":"claude","changed":false,"files":[]},{"name":"codex","changed":true,"files":[{"path":"/tmp/codex","action":"create"}]},{"name":"antigravity","changed":false,"files":[]}]}'
  exit 0
fi
if [ "$1" = "disable" ] && [ "$2" = "all" ] && [ "$3" = "--dry-run" ]; then
  echo '{"changed":true,"dry_run":true,"clients":[{"name":"claude","changed":true,"files":[{"path":"/tmp/claude","action":"remove"}]},{"name":"codex","changed":false,"files":[]},{"name":"antigravity","changed":true,"files":[{"path":"/tmp/agy","action":"remove"}]}]}'
  exit 0
fi
echo "{\"changed\":true,\"dry_run\":false,\"action\":\"$1\",\"target\":\"$2\",\"clients\":[]}"
`

	cases := []struct {
		name           string
		h8cScript      string // empty = binary absent
		wantHasSkill   bool
		wantSkillMap   map[string]bool
		wantWarningSub string
		wantH8CSummary bool
		wantSyncLines  []string
		forbidSyncSub  string
	}{
		{
			name:         "h8c_absent",
			wantHasSkill: false,
		},
		{
			name: "h8c_legacy_v025",
			h8cScript: `#!/bin/sh
echo "unknown command \"$1\"" >&2
exit 1
`,
			wantHasSkill:   false,
			wantWarningSub: "unknown command",
		},
		{
			name: "h8c_v026_skill_sync",
			h8cScript: `#!/bin/sh
echo "$*" >> "$H8C_LOG"
if [ "$1" = "disable" ] && [ "$2" = "all" ] && [ "$3" = "--dry-run" ]; then
  echo '{"changed":true,"dry_run":true,"clients":[{"name":"claude","changed":true,"files":[{"path":"/tmp/claude/SKILL.md","action":"remove"}]},{"name":"codex","changed":false,"files":[]},{"name":"antigravity","changed":true,"files":[{"path":"/tmp/agy/SKILL.md","action":"remove"}]}]}'
  exit 0
fi
echo "{\"changed\":true,\"dry_run\":false,\"clients\":[{\"name\":\"$2\",\"changed\":true}]}"
`,
			wantHasSkill:   true,
			wantSkillMap:   map[string]bool{"claude": true, "codex": false, "antigravity": true},
			wantH8CSummary: true,
			wantSyncLines:  []string{"setup --refresh --json", "enable claude --json", "enable antigravity --json"},
			forbidSyncSub:  "codex",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			binDir := filepath.Join(home, "bin")
			if err := os.MkdirAll(binDir, 0o700); err != nil {
				t.Fatal(err)
			}
			fakeH8S := filepath.Join(binDir, "h8s")
			if err := os.WriteFile(fakeH8S, []byte(h8sScript), 0o755); err != nil {
				t.Fatal(err)
			}
			logFile := filepath.Join(home, "h8c.log")
			fakeH8C := filepath.Join(binDir, "h8c")
			if tc.h8cScript != "" {
				body := strings.ReplaceAll(tc.h8cScript, "$H8C_LOG", logFile)
				if err := os.WriteFile(fakeH8C, []byte(body), 0o755); err != nil {
					t.Fatal(err)
				}
			}

			paths := config.ResolveWith(func(k string) string {
				switch k {
				case "H8S_CONFIG_DIR":
					return filepath.Join(home, "h8s-cfg")
				case "H8S_DATA_DIR":
					return filepath.Join(home, "h8s-data")
				case "H8S_CACHE_DIR":
					return filepath.Join(home, "h8s-cache")
				case "H8S_BIN":
					return fakeH8S
				case "H8C_BIN":
					return filepath.Join(binDir, "missing-initial-h8c")
				default:
					return ""
				}
			}, home)
			b := NewBridge(paths)
			defer b.Close()

			// Verify SetH8CBin updates runtime resolution and Paths().H8CBin.
			b.SetH8CBin(fakeH8C)
			if got := b.Paths().H8CBin; got != fakeH8C {
				t.Fatalf("Paths().H8CBin = %q, want %q", got, fakeH8C)
			}

			// 1. InspectCLIHooks derives h8s enabled state and best-effort h8c_skill.
			inspRaw, err := b.InspectCLIHooks(t.Context())
			if err != nil {
				t.Fatalf("InspectCLIHooks failed: %v", err)
			}
			var inspDoc struct {
				Clients []map[string]any `json:"clients"`
			}
			if err := json.Unmarshal(inspRaw, &inspDoc); err != nil {
				t.Fatalf("decode inspect output: %v", err)
			}
			for _, c := range inspDoc.Clients {
				name, _ := c["name"].(string)
				wantEnabled := name != "codex"
				if got, _ := c["enabled"].(bool); got != wantEnabled {
					t.Fatalf("client %s enabled=%v, want %v", name, got, wantEnabled)
				}
				rawSkill, hasSkill := c["h8c_skill"]
				if hasSkill != tc.wantHasSkill {
					t.Fatalf("client %s has h8c_skill=%v, want %v", name, hasSkill, tc.wantHasSkill)
				}
				if tc.wantHasSkill && rawSkill != tc.wantSkillMap[name] {
					t.Fatalf("client %s h8c_skill=%v, want %v", name, rawSkill, tc.wantSkillMap[name])
				}
			}

			// 2. DryRun ApplyCLIHooks never emits h8c_warning or invokes h8c mutation.
			dryRaw, err := b.ApplyCLIHooks(t.Context(), CLIHooksRequest{Action: "setup", Target: "all", DryRun: true})
			if err != nil {
				t.Fatalf("ApplyCLIHooks dry-run failed: %v", err)
			}
			if strings.Contains(string(dryRaw), "h8c_warning") || strings.Contains(string(dryRaw), `"h8c":`) {
				t.Fatalf("dry-run should not run h8c: %s", dryRaw)
			}

			// 3. Live ApplyCLIHooks mirrors setup/enable/disable to h8c best-effort.
			_ = os.Remove(logFile)
			for _, req := range []CLIHooksRequest{
				{Action: "setup", Target: "all"},
				{Action: "enable", Target: "claude"},
				{Action: "disable", Target: "codex"},
			} {
				raw, err := b.ApplyCLIHooks(t.Context(), req)
				if err != nil {
					t.Fatalf("ApplyCLIHooks(%+v) failed: %v", req, err)
				}
				var doc map[string]any
				if err := json.Unmarshal(raw, &doc); err != nil {
					t.Fatalf("decode apply output: %v", err)
				}
				if tc.wantWarningSub != "" {
					warn, _ := doc["h8c_warning"].(string)
					if !strings.Contains(warn, tc.wantWarningSub) {
						t.Fatalf("ApplyCLIHooks(%+v) h8c_warning=%q, want substr %q", req, warn, tc.wantWarningSub)
					}
				} else if _, hasWarn := doc["h8c_warning"]; hasWarn {
					t.Fatalf("unexpected h8c_warning in %s", raw)
				}
				if _, hasH8C := doc["h8c"]; hasH8C != tc.wantH8CSummary {
					t.Fatalf("ApplyCLIHooks(%+v) has h8c=%v, want %v (%s)", req, hasH8C, tc.wantH8CSummary, raw)
				}
			}
			if tc.wantH8CSummary {
				logRaw, err := os.ReadFile(logFile)
				if err != nil {
					t.Fatal(err)
				}
				for _, want := range []string{"setup all --json", "enable claude --json", "disable codex --json"} {
					if !strings.Contains(string(logRaw), want) {
						t.Fatalf("missing h8c call %q in log:\n%s", want, logRaw)
					}
				}
			}

			// 4. SyncH8CSkillsForEnabledHooks refreshes and enables only h8s-enabled clients.
			_ = os.Remove(logFile)
			b.SyncH8CSkillsForEnabledHooks(t.Context())
			if len(tc.wantSyncLines) > 0 {
				logRaw, err := os.ReadFile(logFile)
				if err != nil {
					t.Fatal(err)
				}
				gotLines := strings.Split(strings.TrimSpace(string(logRaw)), "\n")
				if strings.Join(gotLines, "|") != strings.Join(tc.wantSyncLines, "|") {
					t.Fatalf("sync h8c calls = %v, want %v", gotLines, tc.wantSyncLines)
				}
				if tc.forbidSyncSub != "" && strings.Contains(string(logRaw), tc.forbidSyncSub) {
					t.Fatalf("sync must not touch disabled client %q:\n%s", tc.forbidSyncSub, logRaw)
				}
			}
		})
	}
}

func TestCLIHooksAndSyncSerialized(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	binDir := filepath.Join(home, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	enteredFIFO := filepath.Join(home, "entered.fifo")
	releaseFIFO := filepath.Join(home, "release.fifo")
	if err := syscall.Mkfifo(enteredFIFO, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(releaseFIFO, 0o600); err != nil {
		t.Fatal(err)
	}
	enteredF, err := os.OpenFile(enteredFIFO, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer enteredF.Close()
	releaseF, err := os.OpenFile(releaseFIFO, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = releaseF.WriteString("go\n")
		_ = releaseF.Close()
	}()

	traceFile := filepath.Join(home, "trace.log")
	fakeH8S := filepath.Join(binDir, "h8s")
	fakeH8C := filepath.Join(binDir, "h8c")
	h8sScript := `#!/bin/sh
if [ "$1" = "disable" ] && [ "$2" = "all" ] && [ "$3" = "--dry-run" ]; then
  printf x > "` + enteredFIFO + `"
  read _ < "` + releaseFIFO + `"
  echo '{"changed":true,"dry_run":true,"clients":[{"name":"claude","changed":true,"files":[{"path":"/tmp/claude","action":"remove"}]},{"name":"codex","changed":true,"files":[{"path":"/tmp/codex","action":"remove"}]}]}'
  exit 0
fi
echo "h8s:$1:$2" >> "` + traceFile + `"
echo '{"changed":true,"dry_run":false,"clients":[]}'
`
	h8cScript := `#!/bin/sh
echo "h8c:$1:$2" >> "` + traceFile + `"
echo '{"changed":true,"dry_run":false,"clients":[]}'
`
	if err := os.WriteFile(fakeH8S, []byte(h8sScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fakeH8C, []byte(h8cScript), 0o755); err != nil {
		t.Fatal(err)
	}

	paths := config.ResolveWith(func(k string) string {
		switch k {
		case "H8S_CONFIG_DIR":
			return filepath.Join(home, "h8s-cfg")
		case "H8S_DATA_DIR":
			return filepath.Join(home, "h8s-data")
		case "H8S_CACHE_DIR":
			return filepath.Join(home, "h8s-cache")
		case "H8S_BIN":
			return fakeH8S
		case "H8C_BIN":
			return fakeH8C
		default:
			return ""
		}
	}, home)
	b := NewBridge(paths)
	defer b.Close()

	syncDone := make(chan struct{})
	go func() {
		defer close(syncDone)
		b.SyncH8CSkillsForEnabledHooks(t.Context())
	}()

	buf := make([]byte, 1)
	if _, err := enteredF.Read(buf); err != nil {
		t.Fatalf("wait for sync entry: %v", err)
	}

	disableStarted := make(chan struct{})
	disableDone := make(chan error, 1)
	go func() {
		close(disableStarted)
		_, err := b.ApplyCLIHooks(t.Context(), CLIHooksRequest{Action: "disable", Target: "codex"})
		disableDone <- err
	}()
	<-disableStarted

	// ApplyCLIHooks must block on hooksMu while SyncH8CSkillsForEnabledHooks holds it.
	select {
	case err := <-disableDone:
		t.Fatalf("ApplyCLIHooks ran concurrently with SyncH8CSkillsForEnabledHooks (err=%v)", err)
	case <-time.After(40 * time.Millisecond):
	}

	if _, err := releaseF.WriteString("go\n"); err != nil {
		t.Fatal(err)
	}
	<-syncDone
	if err := <-disableDone; err != nil {
		t.Fatalf("ApplyCLIHooks(disable, codex): %v", err)
	}

	rawTrace, err := os.ReadFile(traceFile)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Split(strings.TrimSpace(string(rawTrace)), "\n")
	want := []string{"h8c:setup:--refresh", "h8c:enable:claude", "h8c:enable:codex", "h8s:disable:codex", "h8c:disable:codex"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("serialized trace = %v, want %v", got, want)
	}
}
