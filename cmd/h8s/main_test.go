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

func TestCLICompileJSONLAndStdioSyncEndToEnd(t *testing.T) {
	base := t.TempDir()
	cfgDir := filepath.Join(base, "config")
	dataDir := filepath.Join(base, "data")
	cacheDir := filepath.Join(base, "cache")
	jsonlDir := filepath.Join(base, "transcripts")
	if err := os.MkdirAll(jsonlDir, 0o700); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", base)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "xdg-cfg"))
	t.Setenv("H8S_CONFIG_DIR", cfgDir)
	t.Setenv("H8S_DATA_DIR", dataDir)
	t.Setenv("H8S_CACHE_DIR", cacheDir)
	t.Setenv("HEBI8XC_DIR", filepath.Join(base, "nonexistent-h8c"))
	t.Setenv("H8S_SYNC_URL", "")
	t.Setenv("H8S_MODE", "")

	ctx := context.Background()
	execCLI := func(stdin string, args ...string) (string, error) {
		var out, errBuf bytes.Buffer
		err := run(ctx, args, strings.NewReader(stdin), &out, &errBuf)
		return out.String(), err
	}

	if _, err := execCLI("", "init", "--type", "companion", "--timezone", "UTC", "--node-id", "hub01", "--node-name", "hub"); err != nil {
		t.Fatalf("init: %v", err)
	}

	// Write fake exec wrapper that handles both extract_episode and fold_trunk.
	wrapper := filepath.Join(base, "llm-wrapper.sh")
	wrapperBody := `#!/bin/sh
REQ=$(cat)
case "$REQ" in
  *"fold_trunk"*)
    printf '{"nodes":[{"summary_text":"确立纯 Go 编译链路与单向同步契约","anchors":[],"covered_ids":[]}]}\n'
    ;;
  *)
    printf '{"notes":[{"title":"采用纯 Go 编译流水线","decision":"定下来采用纯 Go 零 CGO 实现 M2 编译与同步","tech_why":"零依赖易部署","human_quote":"定下来采用纯 Go 零 CGO 实现","premise":"跨平台发布","pain_summary":"","kind":"decision","status_tag":"decided","domain":"work","occurred_at":1796382000000,"anchors":["jsonl://s1.jsonl#L1"],"authority_anchor":"jsonl://s1.jsonl#L1","supersedes_id":""}],"rule_updates":[],"marks":[]}\n'
    ;;
esac
`
	if err := os.WriteFile(wrapper, []byte(wrapperBody), 0o700); err != nil {
		t.Fatal(err)
	}

	// Write a JSONL transcript
	transcript := `{"role":"user","text":"定下来采用纯 Go 零 CGO 实现 M2 编译与同步，不要依赖外挂数据库插件。","time":1796382000000,"scope":"repo:acme/sync-bus"}` + "\n" +
		`{"role":"assistant","text":"收到，已按纯 Go 方案执行。","time":1796382060000}` + "\n"
	if err := os.WriteFile(filepath.Join(jsonlDir, "s1.jsonl"), []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}

	// Patch config.json with source=jsonl and llm=exec
	cfgPath := filepath.Join(cfgDir, "config.json")
	rawCfg, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var cfgMap map[string]any
	if err := json.Unmarshal(rawCfg, &cfgMap); err != nil {
		t.Fatal(err)
	}
	cfgMap["source"] = map[string]any{"driver": "jsonl", "jsonl_dir": jsonlDir, "quiet_window_min": 0}
	cfgMap["llm"] = map[string]any{"driver": "exec", "command": []string{wrapper}, "model": "fake-exec"}
	updatedCfg, _ := json.MarshalIndent(cfgMap, "", "  ")
	if err := os.WriteFile(cfgPath, updatedCfg, 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Run `h8s compile --ignore-quiet-window --json`
	compOut, err := execCLI("", "compile", "--ignore-quiet-window", "--json")
	if err != nil {
		t.Fatalf("h8s compile: %v", err)
	}
	var compRes map[string]any
	if err := json.Unmarshal([]byte(compOut), &compRes); err != nil {
		t.Fatalf("compile json invalid: %v (%s)", err, compOut)
	}
	if compRes["episodes_compiled"] != float64(1) || compRes["notes_inserted"] != float64(1) || compRes["trunk_l0_folded"] != float64(1) {
		t.Fatalf("unexpected compile result: %+v", compRes)
	}

	// 2. Run `h8s stdio-sync` over stdin/stdout
	syncOut, err := execCLI(`{"client_epoch":"","client_rev":0,"ops":[]}`, "stdio-sync")
	if err != nil {
		t.Fatalf("h8s stdio-sync: %v", err)
	}
	var syncResp map[string]any
	if err := json.Unmarshal([]byte(syncOut), &syncResp); err != nil {
		t.Fatalf("stdio-sync json invalid: %v (%s)", err, syncOut)
	}
	if syncResp["has_update"] != true || syncResp["snapshot_zst_b64"] == "" {
		t.Fatalf("expected stdio-sync to return updated snapshot: %+v", syncResp)
	}
}
