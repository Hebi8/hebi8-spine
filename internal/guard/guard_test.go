package guard

import (
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/config"
)

func TestEstimateTokens(t *testing.T) {
	cases := []struct {
		text string
		want int
	}{
		{"", 0},
		{"abcd", 1},        // 4 ASCII bytes -> (4+3)/4 = 1
		{"abcde", 2},       // 5 ASCII bytes -> (5+3)/4 = 2
		{"中文测试", 4},        // 4 Han runes -> 4
		{"かなカナ한글", 6},      // Hiragana + Katakana + Hangul -> 6
		{"中文 abcd", 4},     // 2 Han + 5 ASCII bytes (2 + (5+3)/4 = 4)
		{"git push 禁止", 5}, // 2 Han + 9 ASCII bytes (2 + (9+3)/4 = 5)
	}
	for _, tc := range cases {
		if got := EstimateTokens(tc.text); got != tc.want {
			t.Errorf("EstimateTokens(%q) = %d, want %d", tc.text, got, tc.want)
		}
	}
}

func TestAnchorValidation(t *testing.T) {
	validAll := []string{
		"h8c://desk/claude-code:9cfd2ab1#id14",
		"h8c://desk/codex:3503b3@r53#id14",
		"h8c://laptop-pro/antigravity:551e70#id1",
		"cli://laptop-pro@t1796382000000",
		"git://acme/sync-bus@59398ea",
		"note://n_20261204_a1b2c3",
		"legacy://mem-archive-202612.jsonl#L142",
		"jsonl://local/2026-12-04-a1.jsonl#L42",
	}
	for _, a := range validAll {
		if err := ValidateAnchor(a, false); err != nil {
			t.Errorf("ValidateAnchor(%q, false) unexpected error: %v", a, err)
		}
	}

	// MCP pending @t anchor: allowed ONLY when allowPendingMCP=true
	mcpAnchor := "h8c://laptop-pro/antigravity:551e70@t1796382000000"
	if err := ValidateAnchor(mcpAnchor, true); err != nil {
		t.Errorf("ValidateAnchor(mcp, true) unexpected error: %v", err)
	}
	if err := ValidateAnchor(mcpAnchor, false); err == nil {
		t.Errorf("ValidateAnchor(mcp, false) must reject @t MCP anchor for spine.db tables")
	}
	if err := ValidateAuthorityAnchor(mcpAnchor, false); err == nil {
		t.Errorf("ValidateAuthorityAnchor(mcp, false) must reject @t MCP anchor for spine.db")
	}
	if err := ValidateAuthorityAnchor(mcpAnchor, true); err != nil {
		t.Errorf("ValidateAuthorityAnchor(mcp, true) should allow outbox pending MCP anchor: %v", err)
	}

	// Authority anchor rejects git:// and note://
	for _, badAuth := range []string{"git://acme/sync-bus@59398ea", "note://n_20261204_a1b2c3"} {
		if err := ValidateAuthorityAnchor(badAuth, true); err == nil {
			t.Errorf("ValidateAuthorityAnchor(%q) must fail", badAuth)
		}
	}

	// Strictly rejected malformed anchors (#id0, @g<gen>, #L0, whitespace, missing session colon)
	invalid := []string{
		"",
		"h8c://desk/claude-code:9cfd2ab1#id0",
		"h8c://desk/claude-code:9cfd2ab1@g2#id14",
		"h8c://desk/claude-code:9cfd2ab1@r0#id14",
		"h8c://desk/nosessioncolon#id14",
		"cli://laptop-pro@t0",
		"legacy://archive.jsonl#L0",
		"git://acme/sync-bus@12345",
		"note://bad_id",
		"http://example.com/foo",
		"h8c://desk/claude-code:9cfd2ab1 #id14",
		"h8c://desk/webchat:gemini:../evil#id14",
		"h8c://desk/webchat:gemini:..@r2#id1",
		"h8c://desk/webchat:gemini:c_123\x00#id14",
		"legacy://archive@v1/../file#L1",
	}
	for _, a := range invalid {
		if err := ValidateAnchor(a, true); err == nil {
			t.Errorf("ValidateAnchor(%q, true) should have failed", a)
		}
	}
	for _, a := range []string{
		"h8c://desk/webchat:gemini:c_5f4a4c8864be4461e0#id14",
		"h8c://desk/webchat:gemini:c_123@r2#id14",
		"legacy://foo..bar.jsonl#L1",
	} {
		if err := ValidateAuthorityAnchor(a, false); err != nil {
			t.Errorf("ValidateAuthorityAnchor(%q, false) unexpected error: %v", a, err)
		}
	}
}

func TestValidateSessionKey(t *testing.T) {
	valid := []string{
		"claude-code:9cfd2ab1",
		"codex:3503b3",
		"antigravity:551e70",
		"mcp:default",
		"claude-code:agent-sub42",
		"  codex:trimmed-ok  ",
		"custom:nested:id",
	}
	for _, k := range valid {
		if err := ValidateSessionKey(k); err != nil {
			t.Errorf("ValidateSessionKey(%q) unexpected error: %v", k, err)
		}
	}

	invalid := []string{
		"",
		"   ",
		"nocolon",
		":missing-agent",
		"claude-code:",
		"claude code:123",
		"claude-code:123 456",
		"claude-code:123\t456",
		"claude-code:a/b",
		"a/b:123",
		"claude-code:123@r1",
		"claude-code:123#id1",
		"claude-code:[123]",
		"claude-code:a,b",
	}
	for _, k := range invalid {
		if err := ValidateSessionKey(k); err == nil {
			t.Errorf("ValidateSessionKey(%q) expected error, got nil", k)
		}
	}
}

func TestSecretGuardWordBoundaries(t *testing.T) {
	// Must NOT false-positive on kebab-case tokens containing "sk-"
	safeInputs := []string{
		"mech:disk-usage-monitoring-script",
		"task-runner-diagnostics-pipeline-v2",
		"normal Bearer token discussion without long secret",
	}
	for _, s := range safeInputs {
		if ContainsSecret(s) {
			t.Errorf("false positive secret match on %q", s)
		}
		if err := ValidateNoSecrets("field", s); err != nil {
			t.Errorf("ValidateNoSecrets false positive on %q: %v", s, err)
		}
	}

	secrets := []string{
		"key=sk-" + "1234567890abcdefghijklmno",
		"key=sk-ant-1234567890abcdefghijklmno",
		"AIzaSyA12345678901234567890123456789012",
		"ghp_" + "abcdefghijklmnopqrstuvwxyz1234567890",
		"github_pat_" + "11ABCDEFG_0123456789abcdefghijklmno",
		"xoxb-1234567890-abcdefghij",
		"AKIA" + "IOSFODNN7EXAMPLE",
		"-----BEGIN " + "RSA PRIVATE KEY-----",
		"Authorization: Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.abc",
	}
	for _, sec := range secrets {
		if !ContainsSecret(sec) {
			t.Errorf("failed to detect secret in %q", sec)
		}
		redacted, n := RedactSecrets("prefix " + sec + " suffix")
		if n < 1 || !strings.Contains(redacted, RedactedSecretPlaceholder) || strings.Contains(redacted, sec) {
			t.Errorf("RedactSecrets failed on %q -> %q (n=%d)", sec, redacted, n)
		}
	}
}

func TestLayeredAntiStalenessGuard(t *testing.T) {
	// Core file with trailing [note://...] references passes cleanly
	validCore := "- 长对话后半段容易滑回先捧再转折的套路 [note://n_20261126_4a10c2, note://n_20261204_7b31e9]。\n- 纯数字 20261204 与普通英文 facade defaced 不误杀。"
	if err := ValidateCoreAntiStaleness(validCore); err != nil {
		t.Fatalf("expected valid core to pass, got: %v", err)
	}

	// All 5 classes rejected in core_files
	badCore := map[string]string{
		"semver":    "升级到 v1.2.3 版本后再测试",
		"mixed_sha": "刚刚合入 59398ea 提交",
		"ip_port":   "服务监听在 192.0.2.10:8080 上",
		"path":      "配置文件位于 /opt/custom/tool 目录",
		"transient": "PR #42 还有未 push 的改动",
	}
	for name, txt := range badCore {
		if err := ValidateCoreAntiStaleness(txt); err == nil {
			t.Errorf("core anti-staleness should reject %s (%q)", name, txt)
		}
	}

	// slot_rules allows intentional paths, IPs, semver, and lexicon syntax
	if err := ValidateSlotRuleAntiStaleness("intentional", "保留 /opt/custom/tool 与 192.0.2.10:8080 的兼容配置 v2.0.1", "测试沙箱"); err != nil {
		t.Fatalf("slot_rules should allow path/ip/semver: %v", err)
	}
	if err := ValidateSlotRuleAntiStaleness("lexicon", "同步层=acme/sync-bus|sync-bus", ""); err != nil {
		t.Fatalf("slot_rules should allow lexicon syntax: %v", err)
	}
	if err := ValidateSlotRuleAntiStaleness("lexicon", "缺少等号的词典", ""); err == nil {
		t.Errorf("lexicon without '=' must fail")
	}
	// slot_rules still rejects mixed hex SHA, transient status, and secrets
	if err := ValidateSlotRuleAntiStaleness("redline", "不要回退 59398ea 提交", ""); err == nil {
		t.Errorf("slot_rules must reject mixed hex SHA")
	}
	if err := ValidateSlotRuleAntiStaleness("preference", "pending merge 之前先等一下", ""); err == nil {
		t.Errorf("slot_rules must reject transient status")
	}
	if err := ValidateSlotRuleAntiStaleness("preference", "token sk-"+"1234567890abcdefghijklmno", ""); err == nil {
		t.Errorf("slot_rules must reject secrets")
	}
}

func TestRedlineBudgetEnforcement(t *testing.T) {
	cfg := config.DefaultConfig(config.ProfileCompanion)
	// 120 Han chars = 120 tokens each.
	s120 := strings.Repeat("禁", 120)
	s100 := strings.Repeat("禁", 100)
	s50 := strings.Repeat("禁", 50)

	existing := []RedlineRule{
		{SlotKey: "r1", Domain: "work", Category: "redline", ScopeFilter: "*", Statement: s120, Active: true},
		{SlotKey: "r2", Domain: "work", Category: "intentional", ScopeFilter: "repo:acme/sync-bus", Statement: s100, Active: true},
		{SlotKey: "r_life", Domain: "life", Category: "redline", ScopeFilter: "*", Statement: s100, Active: true},
	}

	// Adding 50-token work rule for repo:acme/sync-bus: effective work set = 120 + 100 + 50 = 270 > 250 -> MUST REJECT!
	if _, err := ValidateRedlineBudget(cfg, existing, RedlineRule{
		SlotKey: "r3", Domain: "work", Category: "redline", ScopeFilter: "repo:acme/sync-bus", Statement: s50, Active: true,
	}); err == nil {
		t.Fatalf("expected 270-token effective set to exceed 250-token redline budget")
	}

	// Adding 50-token work rule for a DIFFERENT repo:acme/other: effective work set = 120 (global work) + 50 = 170 <= 250
	// (r_life is invisible in repo:* and r2 is scoped to repo:acme/sync-bus) -> MUST PASS!
	if used, err := ValidateRedlineBudget(cfg, existing, RedlineRule{
		SlotKey: "r3", Domain: "work", Category: "redline", ScopeFilter: "repo:acme/other", Statement: s50, Active: true,
	}); err != nil || used != 170 {
		t.Fatalf("expected repo:acme/other budget 170 to pass, got used=%d err=%v", used, err)
	}

	// Updating existing slot r2 in-place (100 -> 120): 120 + 120 = 240 <= 250 -> MUST PASS!
	if used, err := ValidateRedlineBudget(cfg, existing, RedlineRule{
		SlotKey: "r2", Domain: "work", Category: "intentional", ScopeFilter: "repo:acme/sync-bus", Statement: s120, Active: true,
	}); err != nil || used != 240 {
		t.Fatalf("expected in-place update budget 240 to pass, got used=%d err=%v", used, err)
	}
}

func TestRedlineBudgetSymmetricWildcardCoverage(t *testing.T) {
	cfg := config.DefaultConfig(config.ProfileCompanion)
	s150 := strings.Repeat("禁", 150)
	s120 := strings.Repeat("禁", 120)

	// Order A: specific repo:acme/x (150) exists, then wildcard repo:* (150) added -> 300 > 250 -> REJECT!
	if _, err := ValidateRedlineBudget(cfg, []RedlineRule{
		{SlotKey: "r_spec", Domain: "work", Category: "redline", ScopeFilter: "repo:acme/x", Statement: s150, Active: true},
	}, RedlineRule{
		SlotKey: "r_wild", Domain: "work", Category: "redline", ScopeFilter: "repo:*", Statement: s150, Active: true,
	}); err == nil {
		t.Fatalf("expected repo:acme/x + repo:* (300 tokens) to be rejected")
	}

	// Order B: wildcard repo:* (150) exists, then specific repo:acme/x (150) added -> 300 > 250 -> REJECT!
	if _, err := ValidateRedlineBudget(cfg, []RedlineRule{
		{SlotKey: "r_wild", Domain: "work", Category: "redline", ScopeFilter: "repo:*", Statement: s150, Active: true},
	}, RedlineRule{
		SlotKey: "r_spec", Domain: "work", Category: "redline", ScopeFilter: "repo:acme/x", Statement: s150, Active: true,
	}); err == nil {
		t.Fatalf("expected repo:* + repo:acme/x (300 tokens) to be rejected")
	}

	// Nested wildcards: repo:acme/* (150) + repo:* (150) in BOTH orders -> REJECT!
	if _, err := ValidateRedlineBudget(cfg, []RedlineRule{
		{SlotKey: "r_sub", Domain: "work", Category: "redline", ScopeFilter: "repo:acme/*", Statement: s150, Active: true},
	}, RedlineRule{
		SlotKey: "r_all", Domain: "work", Category: "redline", ScopeFilter: "repo:*", Statement: s150, Active: true,
	}); err == nil {
		t.Fatalf("expected repo:acme/* + repo:* to be rejected")
	}
	if _, err := ValidateRedlineBudget(cfg, []RedlineRule{
		{SlotKey: "r_all", Domain: "work", Category: "redline", ScopeFilter: "repo:*", Statement: s150, Active: true},
	}, RedlineRule{
		SlotKey: "r_sub", Domain: "work", Category: "redline", ScopeFilter: "repo:acme/*", Statement: s150, Active: true,
	}); err == nil {
		t.Fatalf("expected repo:* + repo:acme/* to be rejected")
	}

	// Disjoint concrete repos (120 + 120) + repo:* (120) -> each concrete scope is 240 <= 250 -> PASS!
	if used, err := ValidateRedlineBudget(cfg, []RedlineRule{
		{SlotKey: "r_x", Domain: "work", Category: "redline", ScopeFilter: "repo:acme/x", Statement: s120, Active: true},
		{SlotKey: "r_y", Domain: "work", Category: "redline", ScopeFilter: "repo:acme/y", Statement: s120, Active: true},
	}, RedlineRule{
		SlotKey: "r_wild", Domain: "work", Category: "redline", ScopeFilter: "repo:*", Statement: s120, Active: true,
	}); err != nil || used != 240 {
		t.Fatalf("expected disjoint concrete repos + repo:* = 240 to pass, got used=%d err=%v", used, err)
	}
}
