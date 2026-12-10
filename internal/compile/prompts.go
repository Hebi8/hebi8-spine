package compile

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/envelope"
	"github.com/Hebi8/hebi8-spine/internal/llm"
	"github.com/Hebi8/hebi8-spine/internal/source"
)

var extractEpisodeSchema = json.RawMessage(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["notes", "rule_updates", "marks"],
  "properties": {
    "notes": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["title", "decision", "tech_why", "human_quote", "premise", "pain_summary", "kind", "status_tag", "domain", "occurred_at", "anchors", "authority_anchor", "supersedes_id"],
        "properties": {
          "title": {"type": "string"},
          "decision": {"type": "string"},
          "tech_why": {"type": "string"},
          "human_quote": {"type": "string"},
          "premise": {"type": "string"},
          "pain_summary": {"type": "string"},
          "kind": {"type": "string", "enum": ["decision", "pitfall", "exploration", "milestone"]},
          "status_tag": {"type": "string", "enum": ["decided", "implemented_unverified", "proposed_unconfirmed", "abandoned_dead_end", "paused_by_context"]},
          "domain": {"type": "string"},
          "occurred_at": {"type": "integer"},
          "anchors": {"type": "array", "items": {"type": "string"}},
          "authority_anchor": {"type": "string"},
          "supersedes_id": {"type": "string"}
        }
      }
    },
    "rule_updates": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["slot_key", "domain", "category", "scope_filter", "statement", "premise", "authority_anchor", "decided_at"],
        "properties": {
          "slot_key": {"type": "string"},
          "domain": {"type": "string"},
          "category": {"type": "string", "enum": ["redline", "intentional", "lexicon", "preference"]},
          "scope_filter": {"type": "string"},
          "statement": {"type": "string"},
          "premise": {"type": "string"},
          "authority_anchor": {"type": "string"},
          "decided_at": {"type": "integer"}
        }
      }
    },
    "marks": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["trigger_key", "match_tokens", "valence", "lesson", "is_self_friction", "anchors"],
        "properties": {
          "trigger_key": {"type": "string"},
          "match_tokens": {"type": "string"},
          "valence": {"type": "number"},
          "lesson": {"type": "string"},
          "is_self_friction": {"type": "boolean"},
          "anchors": {"type": "array", "items": {"type": "string"}}
        }
      }
    }
  }
}`)

var foldTrunkSchema = json.RawMessage(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["nodes"],
  "properties": {
    "nodes": {
      "type": "array",
      "minItems": 1,
      "maxItems": 3,
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["summary_text", "anchors", "covered_ids"],
        "properties": {
          "summary_text": {"type": "string"},
          "anchors": {"type": "array", "items": {"type": "string"}},
          "covered_ids": {"type": "array", "items": {"type": "string"}}
        }
      }
    }
  }
}`)

type extractOutput struct {
	Notes       []extractedNote       `json:"notes"`
	RuleUpdates []extractedRuleUpdate `json:"rule_updates"`
	Marks       []extractedMark       `json:"marks"`
}

type extractedNote struct {
	Title           string   `json:"title"`
	Decision        string   `json:"decision"`
	TechWhy         string   `json:"tech_why"`
	HumanQuote      string   `json:"human_quote"`
	Premise         string   `json:"premise"`
	PainSummary     string   `json:"pain_summary"`
	Kind            string   `json:"kind"`
	StatusTag       string   `json:"status_tag"`
	Domain          string   `json:"domain"`
	OccurredAt      int64    `json:"occurred_at"`
	Anchors         []string `json:"anchors"`
	AuthorityAnchor string   `json:"authority_anchor"`
	SupersedesID    string   `json:"supersedes_id"`
}

type extractedRuleUpdate struct {
	SlotKey         string `json:"slot_key"`
	Domain          string `json:"domain"`
	Category        string `json:"category"`
	ScopeFilter     string `json:"scope_filter"`
	Statement       string `json:"statement"`
	Premise         string `json:"premise"`
	AuthorityAnchor string `json:"authority_anchor"`
	DecidedAt       int64  `json:"decided_at"`
}

type extractedMark struct {
	TriggerKey     string   `json:"trigger_key"`
	MatchTokens    string   `json:"match_tokens"`
	Valence        float64  `json:"valence"`
	Lesson         string   `json:"lesson"`
	IsSelfFriction bool     `json:"is_self_friction"`
	Anchors        []string `json:"anchors"`
}

type foldTrunkOutput struct {
	Nodes []foldedNode `json:"nodes"`
}

type foldedNode struct {
	SummaryText string   `json:"summary_text"`
	Anchors     []string `json:"anchors"`
	CoveredIDs  []string `json:"covered_ids"`
}

type activeRuleSummary struct {
	SlotKey     string
	Domain      string
	Category    string
	ScopeFilter string
	Statement   string
}

type activeMarkSummary struct {
	TriggerKey  string
	MatchTokens string
	Lesson      string
}

type recentNoteSummary struct {
	ID        string
	DayLocal  string
	StatusTag string
	Title     string
	Decision  string
}

func buildExtractEpisodeRequest(
	cfg *config.Config,
	cand source.SessionCandidate,
	scope, domain, mode string,
	marksOnly bool,
	priorContext []envelope.CleanedMessage,
	unitMsgs []envelope.CleanedMessage,
	gateResult GateResult,
	activeRules []activeRuleSummary,
	activeMarks []activeMarkSummary,
	recentNotes []recentNoteSummary,
) llm.Request {
	systemPrompt := llm.CompilerInternalSentinel + "\n" +
		"You are a deterministic compiler for a structured continuity ledger.\n" +
		"Do NOT inspect files or run shell commands.\n" +
		"Output strictly valid JSON conforming to the provided JSON Schema.\n" +
		"Rules:\n" +
		"1. Every note, rule_update, and mark MUST cite only exact provenance anchors present in the transcript.\n" +
		"2. Only mark status_tag='decided' or emit rule_updates when an author_kind='human' message explicitly confirms or decides it, and set authority_anchor to that human message's anchor.\n" +
		"3. Never fabricate quotes; human_quote must be an exact substring of the human's clean_text (leave empty if confirmation is < 12 chars).\n" +
		"4. If marks_only=true (zero human turns), return empty notes=[] and rule_updates=[], emitting only durable mechanism marks.\n" +
		"5. Never extract duplicate notes from PRIOR_CONTEXT; use PRIOR_CONTEXT strictly to resolve short replies and supply the preceding assistant anchor.\n" +
		"6. Reuse existing slot_key and mark trigger_key names from the directories below to prevent key drift. Never invent new redline or intentional rules."

	var b strings.Builder
	b.WriteString(llm.CompilerInternalSentinel + "\n")
	fmt.Fprintf(&b, "## EPISODE METADATA\nscope: %s\ndomain: %s\nallowed_domains: %v\nmode: %s\nmarks_only: %v\n",
		scope, domain, cfg.VisibleDomains(scope), mode, marksOnly)
	fmt.Fprintf(&b, "friction_score: %.2f (uniq_err=%d, streaks=%d, human_redirects=%d, substantive_change=%v)\n",
		gateResult.FrictionScore, gateResult.UniqueErrors, gateResult.ErrorStreaks, gateResult.HumanRedirects, gateResult.HasSubstantiveChange)
	if len(cand.Files) > 0 {
		fmt.Fprintf(&b, "changed_files: %s\n", strings.Join(cand.Files, ", "))
	}

	if len(activeRules) > 0 {
		b.WriteString("\n## ACTIVE SLOT_RULES DIRECTORY\n")
		for _, r := range activeRules {
			fmt.Fprintf(&b, "- %s (%s/%s, scope=%s): %s\n", r.SlotKey, r.Category, r.Domain, r.ScopeFilter, r.Statement)
		}
	}
	if len(activeMarks) > 0 {
		b.WriteString("\n## EXISTING MARKS DIRECTORY\n")
		for _, m := range activeMarks {
			fmt.Fprintf(&b, "- %s [tokens=%s]: %s\n", m.TriggerKey, m.MatchTokens, m.Lesson)
		}
	}
	if len(recentNotes) > 0 {
		b.WriteString("\n## RECENT VALID NOTES IN THIS SCOPE\n")
		for _, n := range recentNotes {
			fmt.Fprintf(&b, "- %s [%s · %s] %s: %s\n", n.ID, n.DayLocal, n.StatusTag, n.Title, n.Decision)
		}
	}

	if len(priorContext) > 0 {
		b.WriteString("\n## PRIOR_CONTEXT (READ-ONLY — do NOT extract duplicate notes; reference resolution only)\n")
		for _, cm := range priorContext {
			writeCleanedMsg(&b, cm)
		}
	}

	b.WriteString("\n## EPISODE TRANSCRIPT\n")
	for _, cm := range unitMsgs {
		writeCleanedMsg(&b, cm)
	}

	temp := 0.1
	return llm.Request{
		TaskName:    "extract_episode",
		System:      systemPrompt,
		Prompt:      b.String(),
		JSONSchema:  extractEpisodeSchema,
		MaxTokens:   2048,
		Temperature: &temp,
	}
}

func writeCleanedMsg(b *strings.Builder, cm envelope.CleanedMessage) {
	flags := ""
	if cm.Raw.Truncated {
		flags += " truncated=true"
	}
	if cm.Raw.CallsDropped > 0 {
		flags += fmt.Sprintf(" calls_dropped=%d", cm.Raw.CallsDropped)
	}
	fmt.Fprintf(b, "[anchor=%s seq=%d time=%d role=%s author_kind=%s%s]\n",
		cm.Raw.Anchor, cm.Raw.Seq, cm.Raw.Time, cm.Raw.Role, cm.AuthorKind, flags)
	if cm.CleanText != "" {
		b.WriteString(truncateRunes(cm.CleanText, 2400))
		b.WriteByte('\n')
	}
	for _, c := range cm.Raw.Calls {
		status := "ok"
		if c.Error {
			status = "ERROR"
		}
		trunc := ""
		if c.Truncated {
			trunc = " truncated=true"
		}
		fmt.Fprintf(b, "  tool=%s status=%s%s input=%q output=%q\n",
			c.Tool, status, trunc, truncateRunes(c.Input, 160), truncateRunes(c.Output, 240))
	}
}

func buildFoldTrunkRequest(level int, domain, periodLabel string, maxRunes int, items []foldInputItem) llm.Request {
	levelName := "L0 daily"
	countHint := "1 to 3"
	if level == 1 {
		levelName = "L1 weekly"
		countHint = "1"
	} else if level == 2 {
		levelName = "L2 monthly"
		countHint = "1"
	}

	systemPrompt := llm.CompilerInternalSentinel + "\n" +
		"You are a deterministic trunk summarizer for a continuity ledger.\n" +
		"Do NOT inspect files or run shell commands.\n" +
		"Output strictly valid JSON conforming to the provided JSON Schema.\n" +
		"Rules:\n" +
		"1. Write concise, subjectless factual sentences (no first-person 'I'/'we') suitable for any profile.\n" +
		fmt.Sprintf("2. Produce %s %s trunk node(s) for domain=%s period=%s; each summary_text MUST be <= %d Unicode characters.\n", countHint, levelName, domain, periodLabel, maxRunes) +
		"3. Prioritize human decisions and decisive pivots.\n" +
		"4. anchors MUST contain only leaf provenance anchors copied verbatim from the inputs (NEVER node IDs like t_... or f_...).\n" +
		"5. covered_ids MUST list the exact input IDs covered by each node so every input ID is covered."

	var b strings.Builder
	b.WriteString(llm.CompilerInternalSentinel + "\n")
	fmt.Fprintf(&b, "## FOLD_TRUNK (%s · domain=%s · period=%s · max_runes=%d)\n", levelName, domain, periodLabel, maxRunes)
	for _, it := range items {
		fmt.Fprintf(&b, "- id=%s day=%s status=%s summary=%s | anchors=%v\n",
			it.ID, it.DayLocal, it.StatusTag, it.Summary, it.LeafAnchors)
	}

	temp := 0.1
	return llm.Request{
		TaskName:    "fold_trunk",
		System:      systemPrompt,
		Prompt:      b.String(),
		JSONSchema:  foldTrunkSchema,
		MaxTokens:   1024,
		Temperature: &temp,
	}
}

type foldInputItem struct {
	ID          string
	DayLocal    string
	StatusTag   string
	Summary     string
	LeafAnchors []string
}

func truncateRunes(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	runes := []rune(s)
	return string(runes[:max])
}
