package opening

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/envelope"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/internal/source"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

const (
	defaultTailRecallMaxTokens = 350
	defaultTailRecallMaxItems  = 3
)

// TurnRecallOptions controls mid-epoch volatile-tail injection for cross-topic turns.
type TurnRecallOptions struct {
	Mode        string // "interactive" | "worker" | "off"
	Scope       string
	Query       string
	StackTokens []string
	ExcludeIDs  []string // note IDs and "mark:<trigger_key>" already shown in the current epoch
	MaxTokens   int      // 0 => cfg.Budgets.TailRecallMax (default 350); <0 => disabled
	MaxItems    int      // 0 => default 3
	Ranker      Ranker   // nil => DeterministicRanker{}
	Now         time.Time
}

// TurnRecallResult holds bounded volatile-tail XML and newly surfaced item IDs.
type TurnRecallResult struct {
	XML             string   `json:"xml"`
	EstimatedTokens int      `json:"estimated_tokens"`
	IncludedIDs     []string `json:"included_ids,omitempty"`
}

// RenderTurnRecall renders a bounded <spine_turn_recall> block (<= MaxTokens, <= 3 items)
// for unseen HighConfidenceHit notes or marks within the caller's visible domains.
// Returns an empty result (XML == "") when disabled, query is routine, or no unseen item qualifies.
func RenderTurnRecall(cfg *config.Config, st *spine.State, opts TurnRecallOptions) TurnRecallResult {
	if cfg == nil || st == nil || opts.Mode == "off" {
		return TurnRecallResult{}
	}
	if opts.MaxTokens < 0 {
		return TurnRecallResult{}
	}
	maxTokens := opts.MaxTokens
	if maxTokens == 0 {
		maxTokens = cfg.Budgets.TailRecallMax
	}
	if maxTokens <= 0 {
		return TurnRecallResult{}
	}
	maxItems := opts.MaxItems
	if maxItems <= 0 {
		maxItems = defaultTailRecallMaxItems
	}

	cleaned := envelope.CleanMessages([]source.RawMessage{{Role: "user", Text: opts.Query}}, cfg.EnvelopeRules, nil)
	if len(cleaned) == 0 || cleaned[0].AuthorKind != envelope.AuthorHuman {
		return TurnRecallResult{}
	}
	trimmed := strings.TrimSpace(cleaned[0].CleanText)
	if trimmed == "" {
		return TurnRecallResult{}
	}
	cleanQuery := CleanIntentText(trimmed)
	if cleanQuery == "" {
		return TurnRecallResult{}
	}
	if cleanQuery != trimmed {
		rechecked := envelope.CleanMessages([]source.RawMessage{{Role: "user", Text: cleanQuery}}, cfg.EnvelopeRules, nil)
		if len(rechecked) == 0 || rechecked[0].AuthorKind != envelope.AuthorHuman || strings.TrimSpace(rechecked[0].CleanText) == "" {
			return TurnRecallResult{}
		}
		cleanQuery = CleanIntentText(rechecked[0].CleanText)
		if cleanQuery == "" {
			return TurnRecallResult{}
		}
	}

	if opts.Scope == "" {
		opts.Scope = "workspace:general"
	}
	if opts.Now.IsZero() {
		opts.Now = time.Now()
	}
	nowMs := opts.Now.UnixMilli()
	visibleDomains := cfg.VisibleDomains(opts.Scope)

	excludeSet := make(map[string]struct{}, len(opts.ExcludeIDs))
	for _, id := range opts.ExcludeIDs {
		if s := strings.TrimSpace(id); s != "" {
			excludeSet[s] = struct{}{}
		}
	}

	var lexRules []spine.SlotRule
	for _, sr := range st.SlotRules {
		if sr.Active && sr.Category == "lexicon" && slices.Contains(visibleDomains, sr.Domain) {
			lexRules = append(lexRules, sr)
		}
	}

	superseded := spine.SupersededNoteIDs(st.EventNotes)
	noteByID := make(map[string]spine.EventNote, len(st.EventNotes))
	markByID := make(map[string]spine.Mark, len(st.Marks))
	candidates := make([]RankCandidate, 0, len(st.EventNotes)+len(st.Marks))

	for _, n := range st.EventNotes {
		if n.Redacted || n.Retracted || superseded[n.ID] {
			continue
		}
		if !slices.Contains(visibleDomains, n.Domain) {
			continue
		}
		if n.StatusTag != "decided" || n.PendingVerify || n.PendingRetract {
			continue
		}
		noteByID[n.ID] = n
		candidates = append(candidates, RankCandidate{
			ID:        n.ID,
			Kind:      "note",
			Title:     n.Title,
			Body:      strings.Join([]string{n.Decision, n.TechWhy, n.Premise, n.PainSummary, n.Scope}, " "),
			Timestamp: n.OccurredAt,
			Scope:     n.Scope,
		})
	}

	if cfg.EnableMarks {
		for _, m := range st.Marks {
			if m.EffectiveW < 0.15 {
				continue
			}
			mid := "mark:" + m.TriggerKey
			markByID[mid] = m
			candidates = append(candidates, RankCandidate{
				ID:         mid,
				Kind:       "mark",
				TriggerKey: m.TriggerKey,
				Title:      m.MatchTokens,
				Body:       m.Lesson,
				Timestamp:  m.LastHitAt,
			})
		}
	}

	if len(candidates) == 0 {
		return TurnRecallResult{}
	}

	ranker := opts.Ranker
	if ranker == nil {
		ranker = DeterministicRanker{}
	}
	ranked := ranker.Rank(RankRequest{
		Query:   cleanQuery,
		Scope:   opts.Scope,
		Lexicon: lexRules,
		NowMs:   nowMs,
	}, candidates)

	type scoredHit struct {
		id    string
		score float64
		ts    int64
	}
	var hits []scoredHit
	for _, r := range ranked {
		if !r.HighConfidenceHit {
			continue
		}
		if _, excluded := excludeSet[r.ID]; excluded {
			continue
		}
		score := r.Score
		var ts int64
		if n, ok := noteByID[r.ID]; ok {
			ts = n.OccurredAt
			if n.Scope == opts.Scope {
				score += 0.15
			}
		} else if m, ok := markByID[r.ID]; ok {
			ts = m.LastHitAt
		} else {
			continue
		}
		hits = append(hits, scoredHit{id: r.ID, score: score, ts: ts})
	}
	if len(hits) == 0 {
		return TurnRecallResult{}
	}

	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		if hits[i].ts != hits[j].ts {
			return hits[i].ts > hits[j].ts
		}
		return hits[i].id < hits[j].id
	})

	const (
		openTag  = "<spine_turn_recall>\n[跨话题瞬态补注 · 仅本轮有效]\n"
		closeTag = "\n</spine_turn_recall>"
	)
	var lines []string
	var includedIDs []string
	for _, h := range hits {
		if len(lines) >= maxItems {
			break
		}
		var line string
		if n, ok := noteByID[h.id]; ok {
			line = formatTurnRecallNote(n)
		} else if m, ok := markByID[h.id]; ok {
			line = formatTurnRecallMark(m)
		} else {
			continue
		}
		trial := append(slices.Clone(lines), line)
		xml := openTag + strings.Join(trial, "\n") + closeTag
		if guard.EstimateTokens(xml) > maxTokens {
			continue
		}
		lines = trial
		includedIDs = append(includedIDs, h.id)
	}
	if len(lines) == 0 {
		return TurnRecallResult{}
	}
	xmlOut := openTag + strings.Join(lines, "\n") + closeTag
	return TurnRecallResult{
		XML:             xmlOut,
		EstimatedTokens: guard.EstimateTokens(xmlOut),
		IncludedIDs:     includedIDs,
	}
}

func primaryAnchor(authority string, anchors []string) string {
	if s := strings.TrimSpace(authority); s != "" {
		return s
	}
	for _, a := range anchors {
		if s := strings.TrimSpace(a); s != "" {
			return s
		}
	}
	return ""
}

func formatTurnRecallNote(n spine.EventNote) string {
	var tags []string
	tags = append(tags, "note")
	if n.DayLocal != "" {
		tags = append(tags, n.DayLocal)
	}
	if n.StatusTag != "" {
		tags = append(tags, n.StatusTag)
	}
	tags = append(tags, "id="+n.ID)

	var parts []string
	if n.Title != "" && n.Title != n.Decision {
		parts = append(parts, n.Title+"："+n.Decision)
	} else {
		parts = append(parts, n.Decision)
	}
	if p := strings.TrimSpace(n.Premise); p != "" {
		parts = append(parts, "前提："+p)
	}
	line := fmt.Sprintf("- [%s] %s", strings.Join(tags, " · "), strings.Join(parts, "｜"))
	if anchor := primaryAnchor(n.AuthorityAnchor, n.Anchors); anchor != "" {
		line += fmt.Sprintf(" [%s]", anchor)
	}
	return line
}

func formatTurnRecallMark(m spine.Mark) string {
	line := fmt.Sprintf("- [mark · 警惕 %.2f · id=mark:%s] %s",
		m.EffectiveW, m.TriggerKey, strings.TrimRight(m.Lesson, "。."))
	if anchor := primaryAnchor("", m.Anchors); anchor != "" {
		line += fmt.Sprintf(" [%s]", anchor)
	}
	return line
}
