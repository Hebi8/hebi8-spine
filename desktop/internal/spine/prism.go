package spine

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"
)

// PrismBudgets mirrors hebi8-spine internal/config.BudgetsConfig.
type PrismBudgets struct {
	CompanionTotal int `json:"companion_total"`
	CraftTotal     int `json:"craft_total"`
	WorkerTotal    int `json:"worker_total"`
	RedlineMax     int `json:"redline_max"`
	Section1Max    int `json:"section1_max"`
	Section2Max    int `json:"section2_max"`
	Section3Max    int `json:"section3_max"`
}

type PrismSection struct {
	ID              string   `json:"id"`
	Label           string   `json:"label"`
	Tags            []string `json:"tags"`
	EstimatedTokens int      `json:"estimated_tokens"`
	Budget          int      `json:"budget"`
	Chars           int      `json:"chars"`
	Content         string   `json:"content"`
}

type PrismItem struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	Title  string `json:"title"`
	Domain string `json:"domain,omitempty"`
	Status string `json:"status"` // included | pinned_never_clipped | domain_isolated | budget_folded
}

type PrismReport struct {
	Scope          string         `json:"scope"`
	Profile        string         `json:"profile"`
	Mode           string         `json:"mode"`
	VisibleDomains []string       `json:"visible_domains"`
	Budgets        PrismBudgets   `json:"budgets"`
	Sections       []PrismSection `json:"sections"`
	Items          []PrismItem    `json:"items"`
	XML            string         `json:"xml"`
	TotalChars     int            `json:"total_chars"`
}

func defaultPrismBudgets() PrismBudgets {
	return PrismBudgets{
		CompanionTotal: 2000, CraftTotal: 1350, WorkerTotal: 550,
		RedlineMax: 250, Section1Max: 850, Section2Max: 850, Section3Max: 300,
	}
}

func (b *Bridge) loadPrismBudgets() PrismBudgets {
	out := defaultPrismBudgets()
	raw, err := os.ReadFile(b.paths.H8SConfigFile())
	if err != nil {
		return out
	}
	var doc struct {
		Budgets PrismBudgets `json:"budgets"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return out
	}
	mergeBudgets(&out, doc.Budgets)
	return out
}

func mergeBudgets(dst *PrismBudgets, src PrismBudgets) {
	for _, p := range [][2]*int{
		{&dst.CompanionTotal, &src.CompanionTotal},
		{&dst.CraftTotal, &src.CraftTotal},
		{&dst.WorkerTotal, &src.WorkerTotal},
		{&dst.RedlineMax, &src.RedlineMax},
		{&dst.Section1Max, &src.Section1Max},
		{&dst.Section2Max, &src.Section2Max},
		{&dst.Section3Max, &src.Section3Max},
	} {
		if *p[1] > 0 {
			*p[0] = *p[1]
		}
	}
}

func estimateTokens(s string) int {
	if s == "" {
		return 0
	}
	cjk, other := 0, 0
	for _, r := range s {
		if unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r) {
			cjk++
		} else if !unicode.IsSpace(r) {
			other++
		}
	}
	return cjk + (other+3)/4
}

func stripSpineEnvelope(xml string) string {
	s := strings.TrimSpace(xml)
	if idx := strings.Index(s, "<spine_context"); idx >= 0 {
		if end := strings.Index(s[idx:], ">"); end >= 0 {
			s = s[idx+end+1:]
		}
	}
	if idx := strings.LastIndex(s, "</spine_context>"); idx >= 0 {
		s = s[:idx]
	}
	return strings.TrimSpace(s)
}

func classifyHeading(line string) (sec string, ok bool) {
	t := strings.TrimSpace(line)
	if !strings.HasPrefix(t, "[") {
		return "", false
	}
	switch {
	case strings.HasPrefix(t, "[自我认知 · self]"),
		strings.HasPrefix(t, "[协作理解 · counterpart]"),
		strings.HasPrefix(t, "[近期主干 · trunk"),
		strings.HasPrefix(t, "[近期全局工程折线 · trunk"),
		strings.HasPrefix(t, "[未解挂念 · threads]"):
		return "S1", true
	case strings.HasPrefix(t, "[红线与刻意保留 · slot_rules"),
		strings.HasPrefix(t, "[红线与刻意保留 · 永不裁剪]"),
		strings.HasPrefix(t, "[规则变更 · rules_delta]"),
		strings.HasPrefix(t, "[直觉警惕 · marks"),
		strings.HasPrefix(t, "[命中当前场域与项目栈的直觉警惕]"),
		strings.HasPrefix(t, "[进行中交接 · open_works"),
		strings.HasPrefix(t, "[本场域有效封口便签 ·"),
		strings.HasPrefix(t, "[本场域有效定论]"):
		return "S2", true
	case strings.HasPrefix(t, "[待确认自迭代提案 · proposals]"),
		strings.HasPrefix(t, "[当下坐标]"),
		strings.HasPrefix(t, "[坐标]"):
		return "S3", true
	default:
		return "", false
	}
}

func splitOpeningSections(xmlText string) (s1, s2, s3 string) {
	inner := stripSpineEnvelope(xmlText)
	if inner == "" {
		return "", "", ""
	}
	buckets := map[string][]string{"S1": {}, "S2": {}, "S3": {}}
	cur := "S1"
	for _, line := range strings.Split(inner, "\n") {
		if sec, ok := classifyHeading(line); ok {
			cur = sec
		}
		buckets[cur] = append(buckets[cur], line)
	}
	clean := func(lines []string) string {
		return strings.TrimSpace(strings.Join(lines, "\n"))
	}
	return clean(buckets["S1"]), clean(buckets["S2"]), clean(buckets["S3"])
}

func parseSpineContextProfile(xmlText string) string {
	idx := strings.Index(xmlText, "<spine_context")
	if idx < 0 {
		return ""
	}
	tag := xmlText[idx:]
	if end := strings.Index(tag, ">"); end >= 0 {
		tag = tag[:end]
	}
	if pIdx := strings.Index(tag, `profile="`); pIdx >= 0 {
		rest := tag[pIdx+len(`profile="`):]
		if qIdx := strings.Index(rest, `"`); qIdx >= 0 {
			return strings.TrimSpace(rest[:qIdx])
		}
	}
	return ""
}

func (b *Bridge) LoadPrism(ctx context.Context, scope, profile, mode string) (PrismReport, error) {
	scope = strings.TrimSpace(scope)
	if scope == "" {
		scope = "workspace:general"
	}
	cfg, err := b.LoadSettings()
	if err != nil {
		return PrismReport{}, err
	}
	requestedProfile := strings.TrimSpace(profile)
	effectiveProfile := requestedProfile
	if effectiveProfile == "" {
		effectiveProfile = cfg.Profile
	}
	if mode = strings.TrimSpace(mode); mode == "" {
		if effectiveProfile == "worker" {
			mode = "worker"
		} else {
			mode = "interactive"
		}
	}
	budgets := b.loadPrismBudgets()
	visible := cfg.VisibleDomains(scope)

	opening, oerr := b.Opening(ctx, scope, "", mode, "full")
	if oerr != nil {
		return PrismReport{}, oerr
	}
	xmlText, _ := opening["xml"].(string)
	renderedProfile := parseSpineContextProfile(xmlText)
	if renderedProfile == "" {
		renderedProfile = cfg.Profile
	}
	if requestedProfile != "" && renderedProfile != "" && requestedProfile != renderedProfile {
		return PrismReport{}, fmt.Errorf("%w: requested profile %q does not match configured profile %q", ErrInvalidConfig, requestedProfile, renderedProfile)
	}

	view, verr := b.LoadView(ctx)
	if verr != nil {
		return PrismReport{}, verr
	}

	s1, s2, s3 := splitOpeningSections(xmlText)
	sections := []PrismSection{
		{ID: "S1", Label: "Identity, Trunk & Threads", Tags: []string{"self", "counterpart", "trunk", "threads"}, EstimatedTokens: estimateTokens(s1), Budget: budgets.Section1Max, Chars: utf8.RuneCountInString(s1), Content: s1},
		{ID: "S2", Label: "Rules, Marks, Open Works & Notes", Tags: []string{"slot_rules", "marks", "open_works", "notes"}, EstimatedTokens: estimateTokens(s2), Budget: budgets.Section2Max, Chars: utf8.RuneCountInString(s2), Content: s2},
		{ID: "S3", Label: "Proposals & Coordinates", Tags: []string{"proposals", "coords"}, EstimatedTokens: estimateTokens(s3), Budget: budgets.Section3Max, Chars: utf8.RuneCountInString(s3), Content: s3},
	}

	return PrismReport{
		Scope:          scope,
		Profile:        renderedProfile,
		Mode:           mode,
		VisibleDomains: visible,
		Budgets:        budgets,
		Sections:       sections,
		Items:          buildPrismItems(view, visible, scope, xmlText),
		XML:            xmlText,
		TotalChars:     utf8.RuneCountInString(xmlText),
	}, nil
}
