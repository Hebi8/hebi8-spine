package spine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
