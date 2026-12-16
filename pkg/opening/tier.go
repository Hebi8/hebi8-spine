package opening

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

const (
	TierFull   = "full"
	TierStatic = "static"
	TierDelta  = "delta"
)

func ValidTier(tier string) bool {
	return tier == "" || tier == TierFull || tier == TierStatic || tier == TierDelta
}

// LoadStaticSync reads the optional marker. Render matches it against the
// final scope and domain set after the caller has applied any restrictions.
func (o *Options) LoadStaticSync(snapshotPath string, st *spine.State) {
	if o.Tier == "" || o.Tier == TierDelta {
		o.StaticSync = config.ReadStaticSync(snapshotPath, st.Epoch, st.Rev)
	}
}

func domainSet(domains []string) []string {
	set := slices.Clone(domains)
	slices.Sort(set)
	return slices.Compact(set)
}

// Portable openings retain short item IDs. Citations can also occur inside
// the core Markdown and free text, independently of the generated suffixes.
const localURI = `(?:h8c|legacy|note|cli|jsonl|git)://[^\s\[\],，。；）)｜<>"'\x60]*`

var provenance = regexp.MustCompile(`(?i)[ \t]*\[[ \t]*` + localURI + `(?:[,，][ \t]*` + localURI + `)*[ \t]*\]|` + localURI)

func withoutProvenance(s string) string {
	return provenance.ReplaceAllString(s, "")
}

func digest(value string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(value)))
}

// The counterpart heading can be customized locally while the remote server
// uses the default. Match the body, independent of the heading.
func coreVersion(block string) string {
	_, body, _ := strings.Cut(block, "\n")
	return digest(body)
}

func coreSections(cfg *config.Config, st *spine.State, opts Options) []string {
	if opts.Mode == "worker" || opts.Tier == TierDelta && opts.StaticSync.Rev == 0 {
		return nil
	}
	var blocks []string
	add := func(file, heading string) {
		content := strings.TrimSpace(st.CoreFiles[file].Content)
		if content == "" {
			return
		}
		block := heading + "\n" + content
		if opts.Tier == TierStatic || opts.Tier == TierDelta {
			block = withoutProvenance(block)
		}
		if opts.Tier == TierDelta && slices.Contains(opts.StaticSync.Core, coreVersion(block)) {
			return
		}
		blocks = append(blocks, block)
	}
	add("root.md", "[起点]")
	if cfg.PersonaCore && cfg.Profile != config.ProfileCraft {
		add("self.md", "[自我认知 · self]")
		add("counterpart.md", cfg.EffectiveCounterpartHeading())
	}
	return blocks
}

// decided_at is a decision timestamp, not a snapshot revision. Fingerprint
// exactly what was pasted, including same-ms edits and pending outbox changes.
func ruleVersion(sr spine.SlotRule, text string) string {
	return digest(fmt.Sprintf("%d\x00%s\x00%s\x00%s", sr.DecidedAt, sr.Domain, sr.ScopeFilter, text))
}

func portableRule(sr spine.SlotRule) string {
	label := map[string]string{
		"redline": "红线", "intentional": "刻意保留 · 勿提醒", "lexicon": "常用简称", "preference": "偏好",
	}[sr.Category]
	return withoutProvenance("[" + label + "] " + sr.Statement + formatRulePendingSuffix(sr))
}

func hardRule(sr spine.SlotRule) bool {
	return sr.Category == "redline" || sr.Category == "intentional"
}

func visibleRule(sr spine.SlotRule, domains []string, opts Options) bool {
	return slices.Contains(domains, sr.Domain) && ruleAppliesToScope(sr.ScopeFilter, opts.Scope) &&
		(opts.Mode != "worker" || hardRule(sr))
}

func deltaRules(all []spine.SlotRule, domains []string, opts Options) ([]string, int, int) {
	var hard, changes, lexicon, preferences []string
	unmatched := maps.Clone(opts.StaticSync.Rules)
	for _, sr := range all {
		if !sr.Active || !visibleRule(sr, domains, opts) {
			continue
		}
		key := digest(sr.SlotKey)
		old, synced := unmatched[key]
		line := portableRule(sr)
		if synced {
			delete(unmatched, key)
			if old.Version == ruleVersion(sr, line) {
				continue
			}
			line = fmt.Sprintf("#%d 改为 %s", old.Number, line)
		}
		line = "- " + line
		switch {
		case hardRule(sr):
			hard = append(hard, line)
		case synced:
			changes = append(changes, line)
		case sr.Category == "lexicon":
			lexicon = append(lexicon, line)
		default:
			preferences = append(preferences, line)
		}
	}

	// A rejected outbox rule can disappear altogether. Withdraw every
	// exported number with no active, visible counterpart, without its text.
	withdrawn := make([]int, 0, len(unmatched))
	for _, old := range unmatched {
		withdrawn = append(withdrawn, old.Number)
	}
	slices.Sort(withdrawn)
	for _, number := range withdrawn {
		changes = append(changes, fmt.Sprintf("- #%d 已撤回", number))
	}
	protected := slices.Concat(hard, changes, lexicon)
	return append(protected, preferences...), len(hard), len(protected)
}

func instructionLength(text string) int {
	n := 0
	for _, r := range text {
		n += utf16.RuneLen(r)
	}
	return n
}

func renderStatic(cfg *config.Config, st *spine.State, opts Options, domains, core []string) Rendered {
	const latch = "用户消息已有 <spine_context> 时直接使用，不重复调用。否则在新对话首轮需要上下文时，回复前静默调用 h8s_open。以 rules_delta 的更新和撤回为准。"
	const heading = "[规则 · slot_rules]"
	start := fmt.Sprintf("<spine_context profile=%q mode=%q>\n", cfg.Profile, opts.Mode)
	const end = "\n</spine_context>"
	marker := config.StaticSync{
		Rev: st.Rev, Epoch: st.Epoch, Scope: opts.Scope, VisibleDomains: domainSet(domains),
		Rules: make(map[string]config.StaticRule),
	}
	// Reserve the envelope, separators and trailing CLI newline. Hard rules
	// are never cut. Whole omitted blocks remain eligible for the next delta.
	left := 1400 - instructionLength(start+heading+"\n\n"+latch+end+"\n")
	var rules, blocks []string
	var soft []spine.SlotRule
	add := func(sr spine.SlotRule) {
		text := portableRule(sr)
		num := len(rules) + 1
		line := fmt.Sprintf("#%d %s", num, text)
		cost := instructionLength(line) + 1
		if !hardRule(sr) && cost > left {
			return
		}
		left -= cost
		rules = append(rules, line)
		marker.Rules[digest(sr.SlotKey)] = config.StaticRule{Number: num, Version: ruleVersion(sr, text)}
	}
	for _, sr := range st.SlotRules {
		if !sr.Active || !visibleRule(sr, domains, opts) {
			continue
		}
		if hardRule(sr) {
			add(sr)
		} else {
			soft = append(soft, sr)
		}
	}
	redlines := len(rules)
	for _, block := range core {
		if cost := instructionLength(block) + 2; cost <= left {
			blocks = append(blocks, block)
			marker.Core = append(marker.Core, coreVersion(block))
			left -= cost
		}
	}
	for _, category := range []string{"lexicon", "preference"} {
		for _, sr := range soft {
			if sr.Category == category {
				add(sr)
			}
		}
	}
	if len(rules) > 0 {
		blocks = append(blocks, heading+"\n"+strings.Join(rules, "\n"))
	}
	xml := start + strings.Join(append(blocks, latch), "\n\n") + end
	return Rendered{
		Profile: cfg.Profile, Mode: opts.Mode, Scope: opts.Scope, Domain: opts.Domain,
		VisibleDomains: domains, SnapshotRev: st.Rev, EstimatedTokens: guard.EstimateTokens(xml), XML: xml,
		Sections:   RenderedCounts{RedlinesIncluded: redlines, SoftRulesIncluded: len(rules) - redlines},
		StaticSync: marker,
	}
}
