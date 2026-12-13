package compile

import (
	"math"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/envelope"
	"github.com/Hebi8/hebi8-spine/internal/source"
)

var (
	reUltraShortDecision = regexp.MustCompile(`(?i)^(?:行|好|可以|同意|批准|驳回|算了)[。！!？?]*$|按(?:照)?\s*[A-Za-z0-9一二三四]`)
	reDefaultDecisive    = regexp.MustCompile(`决定了|定下来|全停|停掉|放弃|改用|改期|不做了|重来|撤回|(?i:\b(?:scratch that|abort|cancel all|switch to)\b)`)
	reDefaultRedirect    = regexp.MustCompile(`决定了|定下来|全停|停掉|放弃|改用|改期|不做了|重来|撤回|不对|不是这个|换个方案|方向不对|回退|回滚|别这样|不要这么做|重新来|(?i:\b(?:scratch that|abort|cancel all|switch to|wrong approach|rollback)\b)`)
	reAssistantPromptCue = regexp.MustCompile(`(?i)[?？]|方案\s*[A-Za-z0-9一二三]|选项|请选择|选哪个|是否|确认|建议|可行吗|好吗|行吗|\b(?:option\s+[a-z0-9]|which\s+one|confirm|choose|proceed)\b`)
	reGitCommitCmd       = regexp.MustCompile(`(?i)\bgit\s+commit\b`)
	reNormalizePath      = regexp.MustCompile(`(?:/[A-Za-z0-9._-]+){2,}`)
	reNormalizeDigits    = regexp.MustCompile(`\b(?:0x[0-9a-fA-F]+|\d{2,})\b`)
	reNormalizeSpaces    = regexp.MustCompile(`\s+`)
)

// GateResult summarizes the Channel A (Recall-First) and Channel B (Friction(E)) evaluation.
type GateResult struct {
	Enter                bool
	Reason               string
	MarksOnly            bool
	HumanTurns           int
	TotalHumanRunes      int
	HasExplicitRecord    bool
	HasSubstantiveChange bool
	HasHumanRedirect     bool
	UniqueErrors         int
	ErrorStreaks         int
	HumanRedirects       int
	FrictionScore        float64
	ToolCallCount        int
}

// EvaluateGate executes the dual-channel extraction gate and deduplicated Friction(E) calculation (doc 02 §III).
func EvaluateGate(cfg *config.Config, cand source.SessionCandidate, priorContext, unitMsgs []envelope.CleanedMessage) GateResult {
	res := GateResult{}

	extraDecisive := compilePatterns(cfg.EnvelopeRules.DecisionPatterns)
	extraRedirect := compilePatterns(cfg.EnvelopeRules.RedirectPatterns)

	// Channel B: Compute deduplicated F_err and F_corr.
	uniqErrSet := make(map[string]struct{})
	lastErrSig := ""
	streakLen := 0
	streakCounted := false

	// Track prior assistant cue for short replies across quiet-window boundaries.
	prevWasAssistantPrompt := false
	if len(priorContext) > 0 {
		lastPrior := priorContext[len(priorContext)-1]
		if lastPrior.AuthorKind == envelope.AuthorAssistant && isAssistantQuestionOrProposal(lastPrior.CleanText) {
			prevWasAssistantPrompt = true
		}
	}

	firstUserAuthor := ""
	hasShortFollowup := false
	hasUltraShortDecision := false
	hasDecisivePivot := false

	if len(cand.Files) > 0 {
		res.HasSubstantiveChange = true
	}

	for _, cm := range unitMsgs {
		// Inspect tool calls on any message
		for _, call := range cm.Raw.Calls {
			res.ToolCallCount++
			call = unpackMCPTool(call)
			toolLower := strings.ToLower(strings.TrimSpace(call.Tool))
			if strings.HasSuffix(toolLower, "h8s_record") {
				res.HasExplicitRecord = true
			}
			if isRetrievalTool(toolLower) {
				continue
			}
			if callMutatesWorkspace(call) {
				res.HasSubstantiveChange = true
			}
			if !call.Error {
				lastErrSig = ""
				streakLen = 0
				streakCounted = false
				continue
			}
			if isRoutineProbeNoMatch(toolLower, call.Output) {
				continue
			}
			sig := toolLower + "\x00" + normalizeErrorSig(call.Output)
			uniqErrSet[sig] = struct{}{}
			if sig == lastErrSig {
				streakLen++
				if streakLen >= 2 && !streakCounted {
					res.ErrorStreaks++
					streakCounted = true
				}
			} else {
				lastErrSig = sig
				streakLen = 1
				streakCounted = false
			}
		}

		role := strings.ToLower(strings.TrimSpace(cm.Raw.Role))
		if role == "user" && firstUserAuthor == "" && cm.AuthorKind != envelope.AuthorSystem {
			firstUserAuthor = cm.AuthorKind
		}

		if cm.AuthorKind == envelope.AuthorAssistant {
			prevWasAssistantPrompt = isAssistantQuestionOrProposal(cm.CleanText)
			continue
		}

		if cm.AuthorKind != envelope.AuthorHuman {
			continue
		}

		text := strings.TrimSpace(cm.CleanText)
		if text == "" {
			continue
		}
		res.HumanTurns++
		res.TotalHumanRunes += utf8.RuneCountInString(text)

		if prevWasAssistantPrompt {
			hasShortFollowup = true
		}
		if reUltraShortDecision.MatchString(text) {
			hasUltraShortDecision = true
		}
		if matchesAny(text, reDefaultDecisive, extraDecisive) {
			hasDecisivePivot = true
		}
		if cm.Raw.Seq > 0 && matchesAny(text, reDefaultRedirect, extraRedirect) {
			res.HumanRedirects++
		}
		prevWasAssistantPrompt = false
	}

	res.UniqueErrors = len(uniqErrSet)
	fErr := math.Min(3.0, 0.35*float64(res.UniqueErrors)+0.85*float64(res.ErrorStreaks))
	fCorr := math.Min(3.5, 1.2*float64(res.HumanRedirects))
	res.FrictionScore = math.Min(6.5, fErr+fCorr)
	res.HasHumanRedirect = res.HumanRedirects >= 1

	// Channel A: Pure automated / pure worker noise ban (human_turns == 0)
	if res.HumanTurns == 0 {
		if res.FrictionScore >= 1.2 || res.UniqueErrors >= 2 || res.ErrorStreaks >= 1 {
			res.Enter = true
			res.MarksOnly = true
			res.Reason = "zero_human_high_friction_marks_only"
		} else {
			res.Enter = false
			res.Reason = "zero_human_quiet"
		}
		return res
	}

	// Channel A rules for human-participated episodes (Recall-First):
	switch {
	case res.HasExplicitRecord:
		res.Enter = true
		res.Reason = "explicit_h8s_record"
	case (firstUserAuthor == envelope.AuthorAgent || firstUserAuthor == envelope.AuthorSchedule) && res.HumanTurns >= 1:
		res.Enter = true
		res.Reason = "human_takeover_after_agent_or_schedule"
	case res.HumanTurns >= 2:
		res.Enter = true
		res.Reason = "human_turns_ge_2"
	case res.TotalHumanRunes >= 40:
		res.Enter = true
		res.Reason = "human_runes_ge_40"
	case hasShortFollowup:
		res.Enter = true
		res.Reason = "short_reply_after_assistant_prompt"
	case hasUltraShortDecision:
		res.Enter = true
		res.Reason = "ultra_short_decision_cue"
	case hasDecisivePivot:
		res.Enter = true
		res.Reason = "decisive_pivot_cue"
	case res.HasSubstantiveChange:
		res.Enter = true
		res.Reason = "substantive_change"
	case res.FrictionScore >= 1.2:
		res.Enter = true
		res.Reason = "high_friction"
	default:
		res.Enter = false
		res.Reason = "below_channel_a_threshold"
	}
	return res
}

func compilePatterns(pats []string) []*regexp.Regexp {
	var out []*regexp.Regexp
	for _, p := range pats {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if re, err := regexp.Compile(p); err == nil {
			out = append(out, re)
		}
	}
	return out
}

func matchesAny(text string, base *regexp.Regexp, extras []*regexp.Regexp) bool {
	if base != nil && base.MatchString(text) {
		return true
	}
	for _, re := range extras {
		if re.MatchString(text) {
			return true
		}
	}
	return false
}

func isAssistantQuestionOrProposal(text string) bool {
	return reAssistantPromptCue.MatchString(text)
}

func isRetrievalTool(toolLower string) bool {
	return strings.HasSuffix(toolLower, "h8s_recall") ||
		strings.HasSuffix(toolLower, "h8c_search") ||
		strings.HasSuffix(toolLower, "h8c_show")
}

func isRoutineProbeNoMatch(toolLower, output string) bool {
	if toolLower != "grep" && toolLower != "rg" && toolLower != "ripgrep" && toolLower != "find" && toolLower != "grep_search" {
		return false
	}
	low := strings.ToLower(strings.TrimSpace(output))
	return low == "" || strings.Contains(low, "no match") || strings.Contains(low, "exit status 1") || strings.Contains(low, "not found")
}

func callMutatesWorkspace(c source.ToolCall) bool {
	if c.Error {
		return false
	}
	for _, f := range c.Files {
		if f.Op == "change" || f.Op == "delete" {
			return true
		}
	}
	toolLower := strings.ToLower(strings.TrimSpace(c.Tool))
	if name, ok := strings.CutPrefix(toolLower, "mcp:"); ok {
		toolLower = name[strings.LastIndexByte(name, '/')+1:]
	}
	switch toolLower {
	case "write_file", "edit_file", "multi_replace_file_content", "replace_file_content",
		"write", "edit", "multiedit", "apply_patch", "write_to_file":
		return true
	}
	if reGitCommitCmd.MatchString(c.Input) {
		return true
	}
	return false
}

func normalizeErrorSig(output string) string {
	s := strings.TrimSpace(output)
	if len(s) > 240 {
		s = s[:240]
	}
	s = reNormalizePath.ReplaceAllString(s, "<path>")
	s = reNormalizeDigits.ReplaceAllString(s, "<num>")
	s = reNormalizeSpaces.ReplaceAllString(strings.ToLower(s), " ")
	return strings.TrimSpace(s)
}
