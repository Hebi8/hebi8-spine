package envelope

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/source"
)

const (
	// CompilerInternalSentinel is the non-disableable first-line marker injected into all
	// compiler LLM prompts so exec-driven CLI sessions never enter a self-compilation loop.
	CompilerInternalSentinel = "<!-- h8s:compiler-internal -->"

	AuthorHuman     = "human"
	AuthorAgent     = "agent"
	AuthorSchedule  = "schedule"
	AuthorSystem    = "system"
	AuthorAssistant = "assistant"
	AuthorTool      = "tool"
)

var (
	reSpineContext        = regexp.MustCompile(`(?is)<spine_context\b[^>]*>.*?</spine_context>`)
	reUserRequest         = regexp.MustCompile(`(?is)<USER_REQUEST\b[^>]*>(.*?)</USER_REQUEST>`)
	reSystemBlock         = regexp.MustCompile(`(?is)<(?:SYSTEM_MESSAGE|ADDITIONAL_METADATA|USER_SETTINGS_CHANGE)\b[^>]*>.*?</(?:SYSTEM_MESSAGE|ADDITIONAL_METADATA|USER_SETTINGS_CHANGE)>`)
	reSystemIntroLine     = regexp.MustCompile(`(?im)^\s*The following is a <SYSTEM_MESSAGE> not actually sent by the user\.[^\n]*\n?`)
	reSystemEnvelopeHead  = regexp.MustCompile(`(?is)^(?:<system-reminder\b|<task-notification\b|<local-command-stdout\b|<context_handoff\b|<subagent_notification\b|<!--\s*handoff\b|This session is being continued from a previous conversation|Context rollover|Conversation compacted)`)
	rePastedOrQuoteTag    = regexp.MustCompile(`(?is)<(?:pasted_content|message-quote)\b[^>]*>.*?</(?:pasted_content|message-quote)>`)
	reSlashCmdTag         = regexp.MustCompile(`(?is)<(?:command-message|command-name|command-args|local-command-caveat)\b[^>]*>.*?</(?:command-message|command-name|command-args|local-command-caveat)>`)
	reSourceSessionParent = regexp.MustCompile(`(?m)^Source Session:\s*.*?\(([A-Za-z0-9_:-]{6,})\)`)
	reTimestampCue        = regexp.MustCompile(`\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}`)
	reStackFrameCue       = regexp.MustCompile(`(?:goroutine\s+\d+|panic:|Traceback \(most recent|Exception:|(?:\.go|\.py|\.ts|\.js|\.rs):\d+|^\s*at\s+\S+\s*\(|\b(?:ERROR|FATAL|WARN|INFO|DEBUG)\b\s*[:\[])`)
	reMultiBlankLines     = regexp.MustCompile(`\n{3,}`)
)

// CleanedMessage represents one transcript message after 0-LLM envelope stripping.
type CleanedMessage struct {
	Raw            source.RawMessage
	AuthorKind     string // human | agent | schedule | system | assistant | tool
	CleanText      string // clean_human_text (for human) or cleaned payload text
	QuotedContext  string // separated code fences, quotes, pasted blocks, overlong logs/stacks
	ParentRef      string // extracted from agent envelope when present
	ExtractedScope string // extracted via cfg.ScopeExtractRegexes prior to suffix stripping
}

// SessionOptions supplies session-level metadata for Step 1 quiet-skip checks.
type SessionOptions struct {
	SessionApp     string
	PersonaMode    string // from session_bindings if present ("interactive"|"worker"|"off"|"")
	IsContinuation bool   // true when processing a non-initial segment (first_seq > 0)
}

// SessionResult holds the full Step 1-3 deterministic envelope pipeline output.
type SessionResult struct {
	Empty          bool
	SkipQuiet      bool
	SkipReason     string
	ExtractedScope string
	Messages       []CleanedMessage
}

// ProcessSession runs the deterministic 0-LLM Step 1-3 envelope stripping pipeline (doc 02 §II).
func ProcessSession(messages []source.RawMessage, cfg *config.Config, opts SessionOptions) SessionResult {
	if len(messages) == 0 {
		return SessionResult{Empty: true}
	}

	// Step 1: Session-level quiet skip checks.
	if strings.EqualFold(strings.TrimSpace(opts.PersonaMode), "off") {
		return SessionResult{SkipQuiet: true, SkipReason: "persona_mode_off"}
	}

	var rules config.EnvelopeRulesConfig
	var scopeRegexes []config.ScopeExtractRegex
	if cfg != nil {
		rules = cfg.EnvelopeRules
		scopeRegexes = cfg.ScopeExtractRegexes
	}

	// Session-level Step 1 checks (compiler sentinel, ignore_apps, ignore_first_message_regex)
	// apply strictly at the session head (!opts.IsContinuation), regardless of whether the source's first seq is 0 or >= 1.
	isSessionHead := !opts.IsContinuation
	if isSessionHead {
		// Non-disableable compiler-internal sentinel check strictly on first-line prefix
		// after stripping <spine_context>, unwrapping <USER_REQUEST>, and trimming leading whitespace.
		checkedFirstUser := false
		for i, m := range messages {
			if i == 0 && hasLeadingCompilerSentinel(m.Text) {
				return SessionResult{SkipQuiet: true, SkipReason: "compiler_internal"}
			}
			if strings.EqualFold(m.Role, "system") && hasLeadingCompilerSentinel(m.Text) {
				return SessionResult{SkipQuiet: true, SkipReason: "compiler_internal"}
			}
			if !checkedFirstUser && strings.EqualFold(m.Role, "user") &&
				!strings.EqualFold(strings.TrimSpace(m.Kind), "meta") && strings.TrimSpace(m.Sidechain) == "" {
				checkedFirstUser = true
				if hasLeadingCompilerSentinel(m.Text) {
					return SessionResult{SkipQuiet: true, SkipReason: "compiler_internal"}
				}
				break
			}
		}

		if cfg != nil && opts.SessionApp != "" {
			appLower := strings.ToLower(strings.TrimSpace(opts.SessionApp))
			for _, ig := range cfg.Source.IgnoreApps {
				if strings.ToLower(strings.TrimSpace(ig)) == appLower && appLower != "" {
					return SessionResult{SkipQuiet: true, SkipReason: "ignore_app"}
				}
			}
		}

		if pat := strings.TrimSpace(rules.IgnoreFirstMessageRegex); pat != "" {
			if re, err := regexp.Compile(pat); err == nil {
				firstText := firstUserUnwrappedText(messages)
				if matchAtHeadEnvelope(re, firstText) {
					return SessionResult{SkipQuiet: true, SkipReason: "ignore_first_message"}
				}
			}
		}
	}

	// Step 2 & 3: Per-turn independent classification and payload extraction.
	cleaned := CleanMessages(messages, rules, scopeRegexes)
	extractedScope := ""
	for _, cm := range cleaned {
		if cm.ExtractedScope != "" {
			extractedScope = cm.ExtractedScope
			break
		}
	}

	return SessionResult{
		ExtractedScope: extractedScope,
		Messages:       cleaned,
	}
}

// CleanMessages executes Step 2 (per-turn author_kind) and Step 3 (clean text + quoted_context)
// independently on every message in messages.
func CleanMessages(messages []source.RawMessage, rules config.EnvelopeRulesConfig, scopeRegexes []config.ScopeExtractRegex) []CleanedMessage {
	agentRes := compileRegexList(rules.AgentMessageRegexes)
	prefixRes := compileRegexList(rules.StripPrefixRegexes)
	var schedRe *regexp.Regexp
	if pat := strings.TrimSpace(rules.ScheduledFirstMessageRegex); pat != "" {
		schedRe, _ = regexp.Compile(pat)
	}
	compiledScopeRes := compileScopeRegexes(scopeRegexes)

	out := make([]CleanedMessage, 0, len(messages))
	for _, m := range messages {
		out = append(out, cleanSingleMessage(m, agentRes, schedRe, prefixRes, rules.StripSuffixMarkers, compiledScopeRes))
	}
	return out
}

type compiledScopeRegex struct {
	re   *regexp.Regexp
	tmpl string
}

func compileScopeRegexes(in []config.ScopeExtractRegex) []compiledScopeRegex {
	var out []compiledScopeRegex
	for _, sr := range in {
		if strings.TrimSpace(sr.Pattern) == "" || strings.TrimSpace(sr.ScopeTemplate) == "" {
			continue
		}
		if re, err := regexp.Compile(sr.Pattern); err == nil {
			out = append(out, compiledScopeRegex{re: re, tmpl: sr.ScopeTemplate})
		}
	}
	return out
}

func compileRegexList(patterns []string) []*regexp.Regexp {
	var out []*regexp.Regexp
	for _, p := range patterns {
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

func hasLeadingCompilerSentinel(raw string) bool {
	t := stripSpineContext(raw)
	if inner, ok := unwrapUserRequest(t); ok {
		t = inner
	}
	trimmed := strings.TrimLeft(t, " \t\r\n\ufeff")
	return strings.HasPrefix(trimmed, CompilerInternalSentinel)
}

func firstUserUnwrappedText(messages []source.RawMessage) string {
	for _, m := range messages {
		if strings.EqualFold(m.Role, "user") &&
			!strings.EqualFold(strings.TrimSpace(m.Kind), "meta") && strings.TrimSpace(m.Sidechain) == "" {
			t := stripSpineContext(m.Text)
			if inner, ok := unwrapUserRequest(t); ok {
				return strings.TrimSpace(inner)
			}
			return strings.TrimSpace(t)
		}
	}
	if len(messages) > 0 {
		t := stripSpineContext(messages[0].Text)
		if inner, ok := unwrapUserRequest(t); ok {
			return strings.TrimSpace(inner)
		}
		return strings.TrimSpace(t)
	}
	return ""
}

func stripSpineContext(s string) string {
	return reSpineContext.ReplaceAllString(s, "")
}

func unwrapUserRequest(s string) (string, bool) {
	matches := reUserRequest.FindAllStringSubmatch(s, -1)
	if len(matches) == 0 {
		return s, false
	}
	parts := make([]string, 0, len(matches))
	for _, m := range matches {
		if len(m) >= 2 {
			parts = append(parts, m[1])
		}
	}
	return strings.Join(parts, "\n"), true
}

func cleanSingleMessage(
	m source.RawMessage,
	agentRes []*regexp.Regexp,
	schedRe *regexp.Regexp,
	prefixRes []*regexp.Regexp,
	suffixMarkers []string,
	scopeRes []compiledScopeRegex,
) CleanedMessage {
	cm := CleanedMessage{Raw: m}
	role := strings.ToLower(strings.TrimSpace(m.Role))

	if role == "system" {
		cm.AuthorKind = AuthorSystem
		cm.CleanText = strings.TrimSpace(stripSpineContext(m.Text))
		return cm
	}
	if role == "assistant" {
		cm.AuthorKind = AuthorAssistant
		cm.CleanText = strings.TrimSpace(stripSpineContext(m.Text))
		return cm
	}
	if role != "user" {
		cm.AuthorKind = AuthorTool
		cm.CleanText = strings.TrimSpace(stripSpineContext(m.Text))
		return cm
	}

	// Step 2.1: Unconditionally strip <spine_context>...</spine_context>.
	noSpine := stripSpineContext(m.Text)

	// Step 3.1 (early): Extract custom fallback scope from raw text BEFORE stripping suffixes.
	cm.ExtractedScope = extractScopeFromText(noSpine, scopeRes)
	if cm.ExtractedScope == "" && m.ScopeHint != "" {
		cm.ExtractedScope = strings.TrimSpace(m.ScopeHint)
	}

	// Step 2.2: Meta / sidechain messages are always system.
	if strings.EqualFold(strings.TrimSpace(m.Kind), "meta") || strings.TrimSpace(m.Sidechain) != "" {
		cm.AuthorKind = AuthorSystem
		cm.CleanText = strings.TrimSpace(noSpine)
		return cm
	}

	// Step 2.3: Real host format compatibility — unwrap <USER_REQUEST>...</USER_REQUEST> BEFORE
	// checking for <SYSTEM_MESSAGE>/<ADDITIONAL_METADATA> so a real user/agent turn with trailing
	// host-injected metadata/system blocks is NEVER misclassified as system.
	body, hadUserReq := unwrapUserRequest(noSpine)
	if !hadUserReq {
		strippedSys := reSystemBlock.ReplaceAllString(body, "")
		strippedSys = reSystemIntroLine.ReplaceAllString(strippedSys, "")
		if strings.TrimSpace(strippedSys) == "" {
			cm.AuthorKind = AuthorSystem
			return cm
		}
		trimmedBody := strings.TrimSpace(strippedSys)
		if reSystemEnvelopeHead.MatchString(trimmedBody) {
			cm.AuthorKind = AuthorSystem
			return cm
		}
		body = trimmedBody
	} else {
		body = strings.TrimSpace(body)
		if body == "" {
			cm.AuthorKind = AuthorSystem
			return cm
		}
	}

	// Step 2.4: Head fixed envelope zone classification (agent / schedule / human).
	cm.AuthorKind = AuthorHuman
	matchedAgent := false
	for _, re := range agentRes {
		if matchAtHeadEnvelope(re, body) {
			cm.AuthorKind = AuthorAgent
			matchedAgent = true
			if sub := re.FindStringSubmatch(body); len(sub) > 1 {
				for idx, name := range re.SubexpNames() {
					if name == "parent_ref" && idx < len(sub) && strings.TrimSpace(sub[idx]) != "" {
						cm.ParentRef = strings.TrimSpace(sub[idx])
						break
					}
				}
				if cm.ParentRef == "" && strings.TrimSpace(sub[1]) != "" {
					cm.ParentRef = strings.TrimSpace(sub[1])
				}
			}
			if cm.ParentRef == "" {
				if sm := reSourceSessionParent.FindStringSubmatch(body); len(sm) >= 2 {
					cm.ParentRef = strings.TrimSpace(sm[1])
				}
			}
			break
		}
	}
	if !matchedAgent && schedRe != nil && matchAtHeadEnvelope(schedRe, body) {
		cm.AuthorKind = AuthorSchedule
	}

	// Step 3.2: Strip configured prefix regexes iteratively from the head.
	cleaned := stripPrefixes(body, prefixRes)

	// Step 3.3: Tail-Marker Truncation using LastIndex from the tail.
	cleaned = truncateTailMarkers(cleaned, suffixMarkers)

	// Step 3.4: Split fenced code blocks, pasted/quoted tags, markdown quote lines, and
	// overlong log/stack lines into quoted_context (never counted in clean_human_text).
	cleanText, quoted := splitQuotedContext(cleaned)
	cm.CleanText = cleanText
	cm.QuotedContext = quoted
	return cm
}

func extractScopeFromText(text string, res []compiledScopeRegex) string {
	for _, sr := range res {
		if loc := sr.re.FindStringSubmatchIndex(text); loc != nil {
			expanded := strings.TrimSpace(string(sr.re.ExpandString(nil, sr.tmpl, text, loc)))
			if expanded != "" {
				return expanded
			}
		}
	}
	return ""
}

// matchAtHeadEnvelope checks that re matches strictly at the start of the trimmed message head
// (after optional BOM/whitespace), preventing mid-message prose or quotes from triggering false matches.
func matchAtHeadEnvelope(re *regexp.Regexp, text string) bool {
	trimmed := strings.TrimLeft(text, " \t\r\n\ufeff")
	if trimmed == "" {
		return false
	}
	loc := re.FindStringIndex(trimmed)
	return loc != nil && loc[0] == 0
}

func stripPrefixes(text string, prefixRes []*regexp.Regexp) string {
	cur := strings.TrimLeft(text, " \t\r\n\ufeff")
	for iter := 0; iter < 16; iter++ {
		changed := false
		for _, re := range prefixRes {
			loc := re.FindStringIndex(cur)
			if loc != nil && loc[0] == 0 && loc[1] > 0 {
				cur = strings.TrimLeft(cur[loc[1]:], " \t\r\n")
				changed = true
			}
		}
		if !changed {
			break
		}
	}
	return cur
}

// truncateTailMarkers truncates known trailing suffix blocks from the end of text using
// strings.LastIndex so a mention of a marker inside the user's prose never chops the message in half.
func truncateTailMarkers(text string, markers []string) string {
	if len(markers) == 0 || text == "" {
		return text
	}
	cur := text
	used := make([]bool, len(markers))
	for {
		bestIdx := -1
		bestMarker := -1
		hasNewline := strings.Contains(cur, "\n")

		for i, rawM := range markers {
			if used[i] || rawM == "" {
				continue
			}
			idx := -1
			if hasNewline && !strings.HasPrefix(rawM, "\n") {
				idx = lastIndexAtLineBoundary(cur, rawM)
			} else {
				idx = strings.LastIndex(cur, rawM)
			}
			if idx >= 0 && idx > bestIdx {
				bestIdx = idx
				bestMarker = i
			}
		}
		if bestIdx < 0 {
			break
		}
		used[bestMarker] = true
		cur = strings.TrimRight(cur[:bestIdx], " \t\r\n")
	}
	return cur
}

// lastIndexAtLineBoundary searches backward for the last occurrence of marker that starts
// at the beginning of a line (ignoring leading spaces/tabs on that line).
func lastIndexAtLineBoundary(s, marker string) int {
	searchEnd := len(s)
	for searchEnd >= len(marker) {
		idx := strings.LastIndex(s[:searchEnd], marker)
		if idx < 0 {
			return -1
		}
		lineStart := strings.LastIndexByte(s[:idx], '\n')
		prefixStart := 0
		if lineStart >= 0 {
			prefixStart = lineStart + 1
		}
		onlyIndent := true
		for j := prefixStart; j < idx; j++ {
			if s[j] != ' ' && s[j] != '\t' {
				onlyIndent = false
				break
			}
		}
		if onlyIndent {
			return prefixStart
		}
		if idx == 0 {
			return -1
		}
		searchEnd = idx
	}
	return -1
}

func splitQuotedContext(text string) (cleanText string, quotedContext string) {
	if strings.TrimSpace(text) == "" {
		return "", ""
	}
	var quoted []string

	// 1. Extract <pasted_content> and <message-quote> blocks.
	working := rePastedOrQuoteTag.ReplaceAllStringFunc(text, func(m string) string {
		if t := strings.TrimSpace(m); t != "" {
			quoted = append(quoted, t)
		}
		return "\n"
	})

	// 2. Extract CLI slash command expansion XML tags.
	working = reSlashCmdTag.ReplaceAllStringFunc(working, func(m string) string {
		if t := strings.TrimSpace(m); t != "" {
			quoted = append(quoted, t)
		}
		return "\n"
	})

	// 3. Walk line-by-line to separate fenced code blocks, Markdown quote lines, and overlong log/stack lines.
	lines := strings.Split(working, "\n")
	var keptLines []string
	var quoteRun []string
	flushQuoteRun := func() {
		if len(quoteRun) > 0 {
			quoted = append(quoted, strings.Join(quoteRun, "\n"))
			quoteRun = nil
		}
	}

	inFence := false
	fenceChar := byte(0)
	fenceLen := 0
	var fenceBuf []string

	for _, line := range lines {
		trimmedLeft := strings.TrimLeft(line, " \t")

		if inFence {
			fenceBuf = append(fenceBuf, line)
			if isClosingFence(trimmedLeft, fenceChar, fenceLen) {
				quoted = append(quoted, strings.Join(fenceBuf, "\n"))
				fenceBuf = nil
				inFence = false
			}
			continue
		}

		if fc, fl, ok := detectOpeningFence(trimmedLeft); ok {
			flushQuoteRun()
			inFence = true
			fenceChar = fc
			fenceLen = fl
			fenceBuf = []string{line}
			continue
		}

		if strings.HasPrefix(trimmedLeft, ">") && (len(trimmedLeft) == 1 || trimmedLeft[1] == ' ' || trimmedLeft[1] == '\t') {
			quoteRun = append(quoteRun, line)
			continue
		}
		flushQuoteRun()

		if utf8.RuneCountInString(line) > 300 && isOverlongLogOrStackLine(line) {
			quoted = append(quoted, strings.TrimSpace(line))
			continue
		}

		keptLines = append(keptLines, line)
	}
	if inFence && len(fenceBuf) > 0 {
		quoted = append(quoted, strings.Join(fenceBuf, "\n"))
	}
	flushQuoteRun()

	clean := strings.TrimSpace(reMultiBlankLines.ReplaceAllString(strings.Join(keptLines, "\n"), "\n\n"))
	quotedJoined := strings.TrimSpace(strings.Join(quoted, "\n\n"))
	return clean, quotedJoined
}

func detectOpeningFence(trimmedLeft string) (byte, int, bool) {
	if len(trimmedLeft) < 3 {
		return 0, 0, false
	}
	ch := trimmedLeft[0]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	n := 0
	for n < len(trimmedLeft) && trimmedLeft[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	// Inline code span like ```foo``` on a single line is still treated as code fence only if no closing backticks on same line for `
	if ch == '`' && strings.Contains(trimmedLeft[n:], "`") {
		return 0, 0, false
	}
	return ch, n, true
}

func isClosingFence(trimmedLeft string, ch byte, minLen int) bool {
	n := 0
	for n < len(trimmedLeft) && trimmedLeft[n] == ch {
		n++
	}
	if n < minLen {
		return false
	}
	return strings.TrimSpace(trimmedLeft[n:]) == ""
}

func isOverlongLogOrStackLine(line string) bool {
	t := strings.TrimSpace(line)
	if t == "" {
		return false
	}
	// JSON object / array dump
	if (strings.HasPrefix(t, "{") && strings.Contains(t, `":`)) || (strings.HasPrefix(t, "[{") && strings.Contains(t, `":`)) {
		return true
	}
	// Timestamped log or stack trace cues
	if reTimestampCue.MatchString(t) || reStackFrameCue.MatchString(t) {
		return true
	}
	// Unbroken long ASCII token (e.g. URL, base64, hex dump, stack path) >= 120 chars
	for _, field := range strings.Fields(t) {
		if len(field) >= 120 && isPureASCII(field) {
			return true
		}
	}
	// Predominantly ASCII structured/punctuation-heavy dump (distinguished from natural CJK prose)
	cjkCount := 0
	symCount := 0
	totalRunes := 0
	for _, r := range t {
		totalRunes++
		if unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) {
			cjkCount++
		} else if strings.ContainsRune(`/:={}[]()\"'|\t<>`, r) {
			symCount++
		}
	}
	if totalRunes > 0 && cjkCount*10 < totalRunes && symCount*10 >= totalRunes {
		return true
	}
	return false
}

func isPureASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}
