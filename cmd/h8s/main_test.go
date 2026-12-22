package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/internal/store"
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
	if out, err := execCLI("", "record", "rule",
		"--slot-key", "rl:no-push", "--category", "redline", "--domain", "work",
		"--statement", "未经确认禁止推送远端", "--apply"); err != nil {
		t.Fatalf("record rule: %v", err)
	} else if !strings.HasPrefix(out, "applied rule ") {
		t.Fatalf("missing applied receipt: %s", out)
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

	if compRes["stage2_triggered"] != false || compRes["stage2_items_stripped"] != float64(0) {
		t.Fatalf("missing stage 2 diagnostics: %+v", compRes)
	}
	summary, err := execCLI("", "compile", "--stage0-only")
	if err != nil || !strings.Contains(summary, "stage2(triggered=false") {
		t.Fatalf("compile summary: %s (%v)", summary, err)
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

func setupIsolatedCLIEnv(t *testing.T) (config.Paths, func(args ...string) (string, error)) {
	t.Helper()
	base := t.TempDir()
	cfgDir := filepath.Join(base, "config")
	dataDir := filepath.Join(base, "data")
	cacheDir := filepath.Join(base, "cache")
	t.Setenv("HOME", base)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "xdg-cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(base, "xdg-data"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "xdg-cache"))
	t.Setenv("H8S_CONFIG_DIR", cfgDir)
	t.Setenv("H8S_DATA_DIR", dataDir)
	t.Setenv("H8S_CACHE_DIR", cacheDir)
	t.Setenv("HEBI8XC_DIR", filepath.Join(base, "nonexistent-h8c"))
	t.Setenv("H8S_SYNC_URL", "")
	t.Setenv("H8S_MODE", "")
	t.Setenv("H8S_SCOPE", "")
	t.Setenv("H8S_DOMAIN", "")

	paths := config.Paths{
		ConfigDir: cfgDir,
		DataDir:   dataDir,
		CacheDir:  cacheDir,
	}
	ctx := context.Background()
	execCLI := func(args ...string) (string, error) {
		var out, errBuf bytes.Buffer
		err := run(ctx, args, strings.NewReader(""), &out, &errBuf)
		return out.String(), err
	}
	return paths, execCLI
}

func assertNoH8SDirsCreated(t *testing.T, paths config.Paths) {
	t.Helper()
	for _, dir := range []string{paths.ConfigDir, paths.DataDir, paths.CacheDir} {
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s not to exist (zero side effects), stat err=%v", dir, err)
		}
	}
}

func readRootState(t *testing.T, paths config.Paths) (rootContent string, hasRoot bool, rootSHA string, hasSHA bool) {
	t.Helper()
	ctx := context.Background()
	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatalf("OpenWriter: %v", err)
	}
	defer w.Close()

	err = w.DB().QueryRowContext(ctx, `SELECT content FROM core_files WHERE name = 'root.md'`).Scan(&rootContent)
	if err == nil {
		hasRoot = true
	} else if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("query core_files root.md: %v", err)
	}

	rootSHA, hasSHA, err = w.GetMeta(ctx, "root_sha256")
	if err != nil {
		t.Fatalf("GetMeta root_sha256: %v", err)
	}
	return rootContent, hasRoot, rootSHA, hasSHA
}

func TestInitListPresetsZeroSideEffects(t *testing.T) {
	paths, execCLI := setupIsolatedCLIEnv(t)

	out, err := execCLI("init", "--list-presets")
	if err != nil {
		t.Fatalf("init --list-presets: %v", err)
	}

	presets := config.ListRootPresets()
	if len(presets) != 3 {
		t.Fatalf("expected 3 built-in presets, got %d", len(presets))
	}
	for _, p := range presets {
		if err := guard.ValidateCoreFile("root.md", p.RootContent, config.DefaultQuotas()); err != nil {
			t.Fatalf("preset %q failed guard.ValidateCoreFile: %v", p.Slug, err)
		}
		for _, want := range []string{p.Slug, p.RecommendedProfile, p.Summary, p.RootContent} {
			if !strings.Contains(out, want) {
				t.Fatalf("--list-presets output missing %q for preset %q:\n%s", want, p.Slug, out)
			}
		}
	}
	assertNoH8SDirsCreated(t, paths)
}

func TestInitPresetsProfilesImmutabilityAndOpening(t *testing.T) {
	for _, p := range config.ListRootPresets() {
		p := p
		t.Run("fresh_"+p.Slug, func(t *testing.T) {
			paths, execCLI := setupIsolatedCLIEnv(t)

			out, err := execCLI("init", "--preset", p.Slug, "--node-id", "desk01", "--node-name", "desk")
			if err != nil {
				t.Fatalf("init --preset %s: %v", p.Slug, err)
			}
			if !strings.Contains(out, "initialized h8s ("+p.RecommendedProfile) {
				t.Fatalf("unexpected init output: %s", out)
			}

			cfg, err := config.Load(paths.ConfigFile())
			if err != nil {
				t.Fatalf("load config: %v", err)
			}
			wantDef := config.DefaultConfig(p.RecommendedProfile)
			if cfg.Profile != wantDef.Profile ||
				cfg.PersonaCore != wantDef.PersonaCore ||
				cfg.EnableTrunk != wantDef.EnableTrunk ||
				cfg.EnableMarks != wantDef.EnableMarks ||
				cfg.EnableSelfIteration != wantDef.EnableSelfIteration ||
				cfg.CounterpartHeading != wantDef.CounterpartHeading {
				t.Fatalf("config switches mismatch for preset %s: got %+v, want profile %s", p.Slug, cfg, p.RecommendedProfile)
			}

			gotRoot, hasRoot, gotSHA, hasSHA := readRootState(t, paths)
			wantSum := sha256.Sum256([]byte(p.RootContent))
			wantSHA := hex.EncodeToString(wantSum[:])
			if !hasRoot || gotRoot != p.RootContent {
				t.Fatalf("core_files root.md mismatch: has=%v got=%q want=%q", hasRoot, gotRoot, p.RootContent)
			}
			if !hasSHA || gotSHA != wantSHA {
				t.Fatalf("meta root_sha256 mismatch: has=%v got=%q want=%q", hasSHA, gotSHA, wantSHA)
			}

			// Immutable trigger rejects rewriting with a different --root or --preset and keeps config.json intact.
			if _, err := execCLI("init", "--type", "custom", "--root", "尝试覆盖不可变起点"); err == nil {
				t.Fatalf("expected second --root init to be rejected by immutable trigger")
			}
			otherSlug := "sparring"
			if p.Slug == "sparring" {
				otherSlug = "explorer"
			}
			if _, err := execCLI("init", "--preset", otherSlug); err == nil {
				t.Fatalf("expected second --preset init to be rejected by immutable trigger")
			}
			afterCfg, err := config.Load(paths.ConfigFile())
			if err != nil {
				t.Fatalf("reload config after failed init: %v", err)
			}
			if afterCfg.Profile != p.RecommendedProfile {
				t.Fatalf("failed re-init mutated profile: got %q want %q", afterCfg.Profile, p.RecommendedProfile)
			}

			if p.RecommendedProfile == config.ProfileCompanion {
				openXML, err := execCLI("open", "--scope", "workspace:notes", "--format", "xml")
				if err != nil {
					t.Fatalf("h8s open: %v", err)
				}
				if !strings.Contains(openXML, "[起点]") || !strings.Contains(openXML, p.RootContent) {
					t.Fatalf("expected [起点] with preset root.md in companion open output:\n%s", openXML)
				}
			}
		})
	}

	t.Run("upgrade_existing_craft_to_companion_via_preset", func(t *testing.T) {
		paths, execCLI := setupIsolatedCLIEnv(t)
		if _, err := execCLI("init", "--type", "craft", "--timezone", "Asia/Tokyo", "--node-id", "desk01", "--node-name", "desk"); err != nil {
			t.Fatalf("initial craft init: %v", err)
		}
		if _, err := execCLI("init", "--preset", "explorer"); err != nil {
			t.Fatalf("upgrade via --preset explorer: %v", err)
		}
		cfg, err := config.Load(paths.ConfigFile())
		if err != nil {
			t.Fatalf("load upgraded config: %v", err)
		}
		if cfg.Profile != config.ProfileCompanion || !cfg.PersonaCore || !cfg.EnableSelfIteration || cfg.CounterpartHeading != config.DefaultCounterpartHeading || cfg.Timezone != "Asia/Tokyo" {
			t.Fatalf("unexpected upgraded config: %+v", cfg)
		}
		explorer, _ := config.LookupRootPreset("explorer")
		gotRoot, hasRoot, _, hasSHA := readRootState(t, paths)
		if !hasRoot || !hasSHA || gotRoot != explorer.RootContent {
			t.Fatalf("upgraded root.md mismatch: hasRoot=%v hasSHA=%v got=%q", hasRoot, hasSHA, gotRoot)
		}
	})

	t.Run("upgrade_existing_companion_to_craft_via_preset", func(t *testing.T) {
		paths, execCLI := setupIsolatedCLIEnv(t)
		if _, err := execCLI("init", "--type", "companion", "--timezone", "Asia/Tokyo", "--node-id", "desk01", "--node-name", "desk"); err != nil {
			t.Fatalf("initial blank companion init: %v", err)
		}
		if _, err := execCLI("init", "--preset", "craftsman"); err != nil {
			t.Fatalf("switch via --preset craftsman: %v", err)
		}
		cfg, err := config.Load(paths.ConfigFile())
		if err != nil {
			t.Fatalf("load config: %v", err)
		}
		if cfg.Profile != config.ProfileCraft || cfg.PersonaCore || cfg.EnableSelfIteration || cfg.CounterpartHeading != "" || cfg.Timezone != "Asia/Tokyo" {
			t.Fatalf("unexpected craftsman config: %+v", cfg)
		}
	})
}

func TestInitPresetExplicitTypeOverride(t *testing.T) {
	t.Run("explorer_with_explicit_craft", func(t *testing.T) {
		paths, execCLI := setupIsolatedCLIEnv(t)
		if _, err := execCLI("init", "--preset", "explorer", "--type", "craft"); err != nil {
			t.Fatalf("init --preset explorer --type craft: %v", err)
		}
		cfg, err := config.Load(paths.ConfigFile())
		if err != nil {
			t.Fatalf("load config: %v", err)
		}
		if cfg.Profile != config.ProfileCraft || cfg.PersonaCore || cfg.EnableSelfIteration {
			t.Fatalf("expected explicit --type craft to override preset default: %+v", cfg)
		}
		explorer, _ := config.LookupRootPreset("explorer")
		gotRoot, hasRoot, _, hasSHA := readRootState(t, paths)
		if !hasRoot || !hasSHA || gotRoot != explorer.RootContent {
			t.Fatalf("root.md mismatch: hasRoot=%v hasSHA=%v got=%q", hasRoot, hasSHA, gotRoot)
		}
	})

	t.Run("craftsman_with_explicit_companion", func(t *testing.T) {
		paths, execCLI := setupIsolatedCLIEnv(t)
		if _, err := execCLI("init", "--preset", "craftsman", "--type", "companion"); err != nil {
			t.Fatalf("init --preset craftsman --type companion: %v", err)
		}
		cfg, err := config.Load(paths.ConfigFile())
		if err != nil {
			t.Fatalf("load config: %v", err)
		}
		if cfg.Profile != config.ProfileCompanion || !cfg.PersonaCore || !cfg.EnableSelfIteration {
			t.Fatalf("expected explicit --type companion to override preset default: %+v", cfg)
		}
		craftsman, _ := config.LookupRootPreset("craftsman")
		openXML, err := execCLI("open", "--scope", "workspace:notes", "--format", "xml")
		if err != nil {
			t.Fatalf("h8s open: %v", err)
		}
		if !strings.Contains(openXML, "[起点]") || !strings.Contains(openXML, craftsman.RootContent) {
			t.Fatalf("expected [起点] with craftsman root.md in companion open output:\n%s", openXML)
		}
	})
}

func TestInitPresetErrorsZeroSideEffects(t *testing.T) {
	rootFile := filepath.Join(t.TempDir(), "root.md")
	if err := os.WriteFile(rootFile, []byte("自定义起点内容"), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{
			name:    "preset_and_root",
			args:    []string{"init", "--preset", "explorer", "--root", "自定义起点"},
			wantErr: "--preset",
		},
		{
			name:    "preset_and_root_file",
			args:    []string{"init", "--preset", "explorer", "--root-file", rootFile},
			wantErr: "--preset",
		},
		{
			name:    "unknown_preset",
			args:    []string{"init", "--preset", "unknown"},
			wantErr: "explorer, sparring, craftsman",
		},
		{
			name:    "empty_preset",
			args:    []string{"init", "--preset", ""},
			wantErr: "explorer, sparring, craftsman",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			paths, execCLI := setupIsolatedCLIEnv(t)
			_, err := execCLI(tc.args...)
			if err == nil {
				t.Fatalf("expected error for args %v, got nil", tc.args)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q missing expected substring %q", err.Error(), tc.wantErr)
			}
			assertNoH8SDirsCreated(t, paths)
		})
	}
}

func TestInitDefaultLeavesRootBlank(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{name: "default_companion", args: []string{"init"}},
		{name: "explicit_craft", args: []string{"init", "--type", "craft"}},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			paths, execCLI := setupIsolatedCLIEnv(t)
			if _, err := execCLI(tc.args...); err != nil {
				t.Fatalf("init %v: %v", tc.args, err)
			}
			_, hasRoot, _, hasSHA := readRootState(t, paths)
			if hasRoot {
				t.Fatalf("expected core_files root.md to remain absent on blank init")
			}
			if hasSHA {
				t.Fatalf("expected meta root_sha256 to remain absent on blank init")
			}
			openXML, err := execCLI("open", "--scope", "workspace:notes", "--format", "xml")
			if err != nil {
				t.Fatalf("h8s open: %v", err)
			}
			if strings.Contains(openXML, "[起点]") {
				t.Fatalf("expected [起点] not to render when root.md is blank:\n%s", openXML)
			}
		})
	}
}

func TestRunMCPRejectsInvalidSessionKeyFlag(t *testing.T) {
	_, execCLI := setupIsolatedCLIEnv(t)
	for _, bad := range []string{"nocolon", "claude-code:bad/slash", "claude-code:bad space", "   "} {
		if _, err := execCLI("mcp", "--session-key", bad); err == nil {
			t.Fatalf("expected `h8s mcp --session-key %q` to fail validation", bad)
		}
	}
}
