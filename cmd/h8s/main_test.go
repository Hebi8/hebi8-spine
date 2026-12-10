package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLIEndToEndWorkflow(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "xdg-cfg"))
	t.Setenv("H8S_CONFIG_DIR", filepath.Join(base, "config"))
	t.Setenv("H8S_DATA_DIR", filepath.Join(base, "data"))
	t.Setenv("H8S_CACHE_DIR", filepath.Join(base, "cache"))
	t.Setenv("HEBI8XC_DIR", filepath.Join(base, "nonexistent-h8c"))
	t.Setenv("H8S_SYNC_URL", "")
	t.Setenv("H8S_MODE", "")
	t.Setenv("H8S_SCOPE", "")
	t.Setenv("H8S_DOMAIN", "")

	ctx := context.Background()
	execCLI := func(stdin string, args ...string) (string, error) {
		var out, errBuf bytes.Buffer
		err := run(ctx, args, strings.NewReader(stdin), &out, &errBuf)
		return out.String(), err
	}

	// 1. init (craft with empty root -> preserves root.md uninitialized)
	out, err := execCLI("", "init", "--type", "companion", "--root", "从真实协作中沉淀判断。", "--node-id", "desk0001", "--node-name", "desk", "--sync-transport", "local")
	if err != nil {
		t.Fatalf("init: %v", err)
	}
	if !strings.Contains(out, "initialized h8s") {
		t.Fatalf("unexpected init output: %s", out)
	}

	// 2. record rule + handoff + note with --apply
	if _, err := execCLI("", "record", "rule",
		"--slot-key", "rl:no-push", "--category", "redline", "--domain", "work",
		"--statement", "未经确认禁止推送远端", "--apply"); err != nil {
		t.Fatalf("record rule: %v", err)
	}
	if _, err := execCLI("", "record", "note",
		"--scope", "repo:acme/sync-bus", "--domain", "work",
		"--title", "单写者纪律", "--decision", "所有写操作经单写者锁串行化", "--apply"); err != nil {
		t.Fatalf("record note: %v", err)
	}
	if _, err := execCLI("", "record", "handoff",
		"--work-key", "wk:phase1", "--scope", "repo:acme/sync-bus", "--domain", "work",
		"--summary", "Phase 1 M1 核心编码中", "--next-step", "跑全量单测", "--apply"); err != nil {
		t.Fatalf("record handoff: %v", err)
	}

	// 3. core edit rejects root.md, succeeds on self.md via --file
	selfFile := filepath.Join(base, "self.md")
	if err := os.WriteFile(selfFile, []byte("- 保持直接说清结构取舍，不堆防御包装。\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := execCLI("", "core", "edit", "--target", "root.md", "--file", selfFile); err == nil {
		t.Fatalf("core edit on root.md must fail")
	}
	if _, err := execCLI("", "core", "edit", "--target", "self.md", "--file", selfFile); err != nil {
		t.Fatalf("core edit self.md: %v", err)
	}
	exported, err := execCLI("", "core", "export", "--target", "self.md")
	if err != nil || !strings.Contains(exported, "保持直接说清结构取舍") {
		t.Fatalf("core export self.md failed: out=%q err=%v", exported, err)
	}

	// 4. open (xml and json)
	openXML, err := execCLI("", "open", "--scope", "repo:acme/sync-bus", "--format", "xml")
	if err != nil {
		t.Fatalf("open xml: %v", err)
	}
	if !strings.Contains(openXML, "从真实协作中沉淀判断") || !strings.Contains(openXML, "未经确认禁止推送远端") || !strings.Contains(openXML, "单写者纪律") {
		t.Fatalf("open xml missing expected sections:\n%s", openXML)
	}
	openJSON, err := execCLI("", "open", "--scope", "repo:acme/sync-bus", "--format", "json")
	if err != nil {
		t.Fatalf("open json: %v", err)
	}
	var parsedOpen map[string]any
	if err := json.Unmarshal([]byte(openJSON), &parsedOpen); err != nil {
		t.Fatalf("open json invalid: %v", err)
	}

	// 5. recall with positional query before flags!
	recOut, err := execCLI("", "recall", "单写者", "--scope", "repo:acme/sync-bus", "--json")
	if err != nil {
		t.Fatalf("recall: %v", err)
	}
	if !strings.Contains(recOut, "所有写操作经单写者锁串行化") {
		t.Fatalf("recall did not find recorded note: %s", recOut)
	}

	// 6. import JSONL file
	seedPath := filepath.Join(base, "seed.jsonl")
	seedLine := `{"kind":"rule","slot_key":"lex:sp","domain":"work","category":"lexicon","statement":"脊椎=hebi8-spine","authority_anchor":"legacy://seed.jsonl#L1","decided_at":1796382000000}` + "\n"
	if err := os.WriteFile(seedPath, []byte(seedLine), 0o600); err != nil {
		t.Fatal(err)
	}
	impOut, err := execCLI("", "import", seedPath)
	if err != nil || !strings.Contains(impOut, "rules=1") {
		t.Fatalf("import failed: out=%q err=%v", impOut, err)
	}

	// 7. status --json
	statusOut, err := execCLI("", "status", "--json")
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	var stObj map[string]any
	if err := json.Unmarshal([]byte(statusOut), &stObj); err != nil {
		t.Fatalf("status json invalid: %v", err)
	}
}

func TestInitPreservesExistingConfigAndValidatesDBFirst(t *testing.T) {
	base := t.TempDir()
	cfgDir := filepath.Join(base, "config")
	t.Setenv("HOME", base)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "xdg-cfg"))
	t.Setenv("H8S_CONFIG_DIR", cfgDir)
	t.Setenv("H8S_DATA_DIR", filepath.Join(base, "data"))
	t.Setenv("H8S_CACHE_DIR", filepath.Join(base, "cache"))
	t.Setenv("HEBI8XC_DIR", filepath.Join(base, "nonexistent-h8c"))

	ctx := context.Background()
	execCLI := func(args ...string) (string, error) {
		var out, errBuf bytes.Buffer
		err := run(ctx, args, strings.NewReader(""), &out, &errBuf)
		return out.String(), err
	}

	// 1. Initial craft setup (no root.md)
	if _, err := execCLI("init", "--type", "craft", "--timezone", "Asia/Tokyo", "--node-id", "desk01", "--node-name", "desk"); err != nil {
		t.Fatalf("initial craft init: %v", err)
	}

	// 2. Customize config.json with custom domains, path_rules, domain_routes, llm, and sync settings.
	cfgPath := filepath.Join(cfgDir, "config.json")
	rawBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var customMap map[string]any
	if err := json.Unmarshal(rawBytes, &customMap); err != nil {
		t.Fatal(err)
	}
	customMap["domains"] = []string{"work", "life", "personal-dev"}
	customMap["path_rules"] = []map[string]string{{"path": "/work/monorepo/billing", "scope": "repo:acme/billing"}}
	customMap["llm"] = map[string]any{"driver": "openai_compat", "base_url": "https://api.example.com/v1", "model": "test-primary"}
	customBytes, _ := json.MarshalIndent(customMap, "", "  ")
	if err := os.WriteFile(cfgPath, customBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. Upgrade craft -> companion and set one-time root.md: MUST preserve all custom config fields!
	if _, err := execCLI("init", "--type", "companion", "--root", "升级为完整跨壳主体后的起点。"); err != nil {
		t.Fatalf("upgrade init: %v", err)
	}
	upgradedBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var upgraded map[string]any
	if err := json.Unmarshal(upgradedBytes, &upgraded); err != nil {
		t.Fatal(err)
	}
	if upgraded["profile"] != "companion" || upgraded["persona_core"] != true || upgraded["timezone"] != "Asia/Tokyo" {
		t.Fatalf("upgrade init failed to update profile or lost timezone: %+v", upgraded)
	}
	if !strings.Contains(string(upgradedBytes), "personal-dev") ||
		!strings.Contains(string(upgradedBytes), "repo:acme/billing") ||
		!strings.Contains(string(upgradedBytes), "https://api.example.com/v1") {
		t.Fatalf("re-running init clobbered user custom config fields:\n%s", string(upgradedBytes))
	}

	// 4. Attempting a second --root with --type craft MUST fail in DB and leave config.json UNTOUCHED ("companion")!
	if _, err := execCLI("init", "--type", "craft", "--root", "企图篡改起点"); err == nil {
		t.Fatalf("expected second --root init to fail on immutable root.md")
	}
	afterFailBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var afterFail map[string]any
	if err := json.Unmarshal(afterFailBytes, &afterFail); err != nil {
		t.Fatal(err)
	}
	if afterFail["profile"] != "companion" {
		t.Fatalf("failed init mutated config.json! profile=%v want companion", afterFail["profile"])
	}
}
