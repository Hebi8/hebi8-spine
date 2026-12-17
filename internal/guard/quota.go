package guard

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/Hebi8/hebi8-spine/internal/config"
)

// ValidateRuneCount checks Unicode rune length (utf8.RuneCountInString) against max.
func ValidateRuneCount(field, val string, max int) error {
	if max <= 0 {
		return nil
	}
	n := utf8.RuneCountInString(val)
	if n > max {
		return fmt.Errorf("%s exceeds quota: %d runes > max %d", field, n, max)
	}
	return nil
}

// NonEmptyLineCount counts lines containing at least one non-whitespace character.
func NonEmptyLineCount(s string) int {
	count := 0
	for _, line := range strings.Split(s, "\n") {
		if strings.TrimSpace(line) != "" {
			count++
		}
	}
	return count
}

// ValidateCoreFile checks rune limits, non-empty line limits, secrets, and anti-staleness.
func ValidateCoreFile(name, content string, q config.QuotasConfig) error {
	if strings.TrimSpace(content) == "" {
		return fmt.Errorf("core file %s content must not be empty", name)
	}
	if err := ValidateNoSecrets("core_files."+name, content); err != nil {
		return err
	}
	switch name {
	case "root.md":
		return ValidateRuneCount("core_files.root.md", content, q.RootMaxRunes)
	case "self.md":
		if err := ValidateRuneCount("core_files.self.md", content, q.SelfMaxRunes); err != nil {
			return err
		}
		if lines := NonEmptyLineCount(content); q.SelfMaxLines > 0 && lines > q.SelfMaxLines {
			return fmt.Errorf("core_files.self.md exceeds line quota: %d > max %d", lines, q.SelfMaxLines)
		}
		return ValidateCoreAntiStaleness(content)
	case "counterpart.md":
		if err := ValidateRuneCount("core_files.counterpart.md", content, q.CounterpartMaxRunes); err != nil {
			return err
		}
		if lines := NonEmptyLineCount(content); q.CounterpartMaxLines > 0 && lines > q.CounterpartMaxLines {
			return fmt.Errorf("core_files.counterpart.md exceeds line quota: %d > max %d", lines, q.CounterpartMaxLines)
		}
		return ValidateCoreAntiStaleness(content)
	default:
		return fmt.Errorf("invalid core file name %q", name)
	}
}

// ChangedLineCount counts replacements as one change and ignores blank lines.
func ChangedLineCount(prev, next string) int {
	count, _ := LineChanges(prev, next)
	return count
}

// LineChanges also returns the added side of the same multiset difference for
// checking citations. An unchanged line consumes only one copy of its old text.
func LineChanges(prev, next string) (int, []string) {
	old := make(map[string]int)
	removed := 0
	for line := range strings.SplitSeq(prev, "\n") {
		if s := strings.TrimSpace(line); s != "" {
			old[s]++
			removed++
		}
	}
	var added []string
	for line := range strings.SplitSeq(next, "\n") {
		s := strings.TrimSpace(line)
		if s == "" {
			continue
		}
		if old[s] > 0 {
			old[s]--
			removed--
		} else {
			added = append(added, s)
		}
	}
	return max(removed, len(added)), added
}

// BuildSimpleUnifiedDiff builds a concise unified diff for core_diffs audit storage.
func BuildSimpleUnifiedDiff(name, prev, next string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "--- a/%s\n+++ b/%s\n", name, name)
	if prev != "" {
		for _, l := range strings.Split(strings.TrimRight(prev, "\n"), "\n") {
			b.WriteString("-")
			b.WriteString(l)
			b.WriteByte('\n')
		}
	}
	if next != "" {
		for _, l := range strings.Split(strings.TrimRight(next, "\n"), "\n") {
			b.WriteString("+")
			b.WriteString(l)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// RedlineRule is the minimal projection of a slot_rule needed for budget enforcement.
type RedlineRule struct {
	SlotKey     string
	Domain      string
	Category    string
	ScopeFilter string
	Statement   string
	Active      bool
}

// ValidateRedlineBudget enforces the <= 250 tokens budget on active redline + intentional
// rules per effective opening set (visible domains under scope_filter = "*" + target scope).
// It handles wildcard scope_filter patterns symmetrically in both insertion orders:
// e.g., "repo:acme/x" followed by "repo:*" AND "repo:*" followed by "repo:acme/x".
func ValidateRedlineBudget(cfg *config.Config, existing []RedlineRule, candidate RedlineRule) (int, error) {
	if !candidate.Active || (candidate.Category != "redline" && candidate.Category != "intentional") {
		return 0, nil
	}
	maxTokens := cfg.Quotas.RedlineBudgetTokens
	if cfg.Budgets.RedlineMax > 0 && cfg.Budgets.RedlineMax < maxTokens {
		maxTokens = cfg.Budgets.RedlineMax
	}
	if maxTokens <= 0 {
		maxTokens = 250
	}

	candScope := strings.TrimSpace(candidate.ScopeFilter)
	if candScope == "" {
		candScope = "*"
	}
	candidate.ScopeFilter = candScope

	// Build candidate-merged active redline/intentional set.
	merged := make([]RedlineRule, 0, len(existing)+1)
	replaced := false
	for _, r := range existing {
		if !r.Active || (r.Category != "redline" && r.Category != "intentional") {
			continue
		}
		if strings.TrimSpace(r.ScopeFilter) == "" {
			r.ScopeFilter = "*"
		}
		if r.SlotKey == candidate.SlotKey {
			merged = append(merged, candidate)
			replaced = true
			continue
		}
		merged = append(merged, r)
	}
	if !replaced {
		merged = append(merged, candidate)
	}

	// Collect all target scopes affected by candidate:
	// always check candidate's own scope_filter, and if candidate is a wildcard ("*" or "prefix*"),
	// also check every existing rule's scope_filter matched by candidate's pattern.
	targetScopes := []string{candScope}
	if candScope == "*" || strings.HasSuffix(candScope, "*") {
		for _, r := range merged {
			if r.ScopeFilter == "" || r.ScopeFilter == "*" || slices.Contains(targetScopes, r.ScopeFilter) {
				continue
			}
			if config.MatchScopePattern(candScope, r.ScopeFilter) && cfg.IsDomainVisible(r.ScopeFilter, candidate.Domain) {
				targetScopes = append(targetScopes, r.ScopeFilter)
			}
		}
	}

	maxUsed := 0
	for _, scope := range targetScopes {
		var visible []string
		if scope == "*" {
			visible = cfg.Domains
		} else {
			visible = cfg.VisibleDomains(scope)
		}
		used := 0
		for _, r := range merged {
			if !slices.Contains(visible, r.Domain) {
				continue
			}
			applies := r.ScopeFilter == "*" || r.ScopeFilter == scope
			if !applies && scope != "*" {
				applies = config.MatchScopePattern(r.ScopeFilter, scope)
			}
			if applies {
				used += EstimateTokens(r.Statement)
			}
		}
		if used > maxUsed {
			maxUsed = used
		}
		if used > maxTokens {
			return used, fmt.Errorf(
				"redline+intentional effective budget exceeded for scope %q: %d tokens > max %d (retire an older rule via retract slot:<slot_key> first)",
				scope, used, maxTokens,
			)
		}
	}
	return maxUsed, nil
}

// NormalizeQuote applies Unicode NFKC normalization and strips all whitespace and quote punctuation
// for tolerant human_quote substring verification (doc 01 §I.1 / doc 02 §II Step 4).
func NormalizeQuote(s string) string {
	nfkc := norm.NFKC.String(s)
	var b strings.Builder
	b.Grow(len(nfkc))
	for _, r := range nfkc {
		if unicode.IsSpace(r) {
			continue
		}
		switch r {
		case '"', '\'', '`', '「', '」', '『', '』', '“', '”', '‘', '’':
			continue
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

// NormalizeQuoteBoundary applies the same Unicode NFKC normalization, quote-mark stripping,
// and lowercasing as NormalizeQuote, while preserving a single ASCII space whenever whitespace
// separates two ASCII alphanumeric runes. This preserves multi-word English phrase boundaries
// (e.g. "enable the build cache" inside "Please enable the build cache now.") while keeping
// whitespace-tolerant CJK and mixed CJK/ASCII quote matching intact.
func NormalizeQuoteBoundary(s string) string {
	nfkc := norm.NFKC.String(s)
	var b strings.Builder
	b.Grow(len(nfkc))
	lastASCIIAlnum := false
	sawSpace := false
	for _, r := range nfkc {
		if unicode.IsSpace(r) {
			sawSpace = true
			continue
		}
		switch r {
		case '"', '\'', '`', '「', '」', '『', '』', '“', '”', '‘', '’':
			continue
		}
		lr := unicode.ToLower(r)
		curASCIIAlnum := (lr >= 'a' && lr <= 'z') || (lr >= '0' && lr <= '9')
		if sawSpace && lastASCIIAlnum && curASCIIAlnum {
			b.WriteByte(' ')
		}
		b.WriteRune(lr)
		lastASCIIAlnum = curASCIIAlnum
		sawSpace = false
	}
	return b.String()
}

// NormalizeTriggerKey normalizes mark trigger keys to lowercase kebab-case preserving namespace prefix.
func NormalizeTriggerKey(key string) string {
	key = strings.TrimSpace(strings.ToLower(key))
	var b strings.Builder
	prevDash := false
	for _, r := range key {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == ':':
			b.WriteRune(r)
			prevDash = false
		case r == '-' || r == '_' || r == ' ' || r == '/' || r == '.':
			if !prevDash && b.Len() > 0 {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

// ParseMatchTokens splits a comma/whitespace-separated match_tokens string into normalized unique tokens.
func ParseMatchTokens(raw string) []string {
	parts := strings.FieldsFunc(strings.ToLower(raw), func(r rune) bool {
		return r == ',' || r == ';' || r == '|' || unicode.IsSpace(r)
	})
	seen := make(map[string]struct{}, len(parts))
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	return out
}

// TokenJaccard computes Jaccard similarity |A ∩ B| / |A ∪ B| between two token slices.
func TokenJaccard(a, b []string) float64 {
	if len(a) == 0 && len(b) == 0 {
		return 0
	}
	setA := make(map[string]struct{}, len(a))
	for _, t := range a {
		setA[strings.ToLower(strings.TrimSpace(t))] = struct{}{}
	}
	setB := make(map[string]struct{}, len(b))
	for _, t := range b {
		setB[strings.ToLower(strings.TrimSpace(t))] = struct{}{}
	}
	inter := 0
	for t := range setA {
		if _, ok := setB[t]; ok {
			inter++
		}
	}
	union := len(setA) + len(setB) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}
