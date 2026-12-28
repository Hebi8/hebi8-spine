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
	// Rendered openings end on their own line. An inline example of the
	// closing tag in a note must not turn later notes into human evidence.
	reOpeningContext     = regexp.MustCompile(`(?is)^[\s\x{feff}]*<spine_context\b[^>]*>\s*\n.*?\n[ \t]*</spine_context>[ \t]*(?:\r?\n|$)`)
	reSpineContext       = regexp.MustCompile(`(?is)<spine_context\b[^>]*>.*?</spine_context>`)
	reOpeningTurnRecall  = regexp.MustCompile(`(?is)^[\s\x{feff}]*<spine_turn_recall\b[^>]*>\s*\n.*?\n[ \t]*</spine_turn_recall>[ \t]*(?:\r?\n|$)`)
	reSpineTurnRecall    = regexp.MustCompile(`(?is)<spine_turn_recall\b[^>]*>.*?</spine_turn_recall>`)
	reUserRequest        = regexp.MustCompile(`(?is)<USER_REQUEST\b[^>]*>(.*?)</USER_REQUEST>`)
	reUserRequestTag     = regexp.MustCompile(`(?i)</?USER_REQUEST\b[^>]*>`)
	reSystemBlock        = regexp.MustCompile(`(?is)<(?:SYSTEM_MESSAGE|ADDITIONAL_METADATA|USER_SETTINGS_CHANGE)\b[^>]*>.*?</(?:SYSTEM_MESSAGE|ADDITIONAL_METADATA|USER_SETTINGS_CHANGE)>`)
	reTurnPresenceOpen   = regexp.MustCompile(`(?is)<turn_presence\b([^>]*?)>`)
	reTurnPresenceClose  = regexp.MustCompile(`(?i)</turn_presence>`)
	reTurnPresenceMode   = regexp.MustCompile(`(?i)\bmode\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'=<>` + "`" + `]+))`)
	reSystemIntroLine    = regexp.MustCompile(`(?im)^\s*The following is a <SYSTEM_MESSAGE> not actually sent by the user\.[^\n]*\n?`)
	reSystemEnvelopeHead = regexp.MustCompile(`(?is)^(?:<system-reminder\b|<task-notification\b|<local-command-stdout\b|<context_handoff\b|<subagent_notification\b|<environment_context\b|<permissions instructions\b|<collaboration_mode\b|<app-context\b|# AGENTS\.md instructions for |<!--\s*handoff\b|This session is being continued from a previous conversation|Context rollover|Conversation compacted)`)
	rePastedOrQuoteTag   = regexp.MustCompile(`(?is)<(?:pasted_content|message-quote)\b[^>]*>.*?</(?:pasted_content|message-quote)>`)
	reSlashCmdTag        = regexp.MustCompile(`(?is)<(?:command-message|command-name|command-args|local-command-caveat)\b[^>]*>.*?</(?:command-message|command-name|command-args|local-command-caveat)>`)
	reTimestampCue       = regexp.MustCompile(`\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}`)
	reStackFrameCue      = regexp.MustCompile(`(?:goroutine\s+\d+|panic:|Traceback \(most recent|Exception:|(?:\.go|\.py|\.ts|\.js|\.rs):\d+|^\s*at\s+\S+\s*\(|\b(?:ERROR|FATAL|WARN|INFO|DEBUG)\b\s*[:\[])`)
	reMultiBlankLines    = regexp.MustCompile(`\n{3,}`)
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
	DetectedWorker bool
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

	compiled := compileRules(rules, scopeRegexes)

	// Session-level Step 1 checks (compiler sentinel, ignore_apps, ignore_first_message_regex)
	// apply strictly at the session head (!opts.IsContinuation), regardless of whether the source's first seq is 0 or >= 1.
	isSessionHead := !opts.IsContinuation
	if isSessionHead {
		// Non-disableable compiler-internal sentinel check strictly on first-line prefix
		// after stripping <spine_context>, unwrapping <USER_REQUEST>, and trimming leading whitespace.
		checkedFirstUser := false
		for i, m := range messages {
			if i == 0 && compiled.hasLeadingCompilerSentinel(m.Text) {
				return SessionResult{SkipQuiet: true, SkipReason: "compiler_internal"}
			}
			if strings.EqualFold(m.Role, "system") && compiled.hasLeadingCompilerSentinel(m.Text) {
				return SessionResult{SkipQuiet: true, SkipReason: "compiler_internal"}
			}
			if !checkedFirstUser && strings.EqualFold(m.Role, "user") &&
				!strings.EqualFold(strings.TrimSpace(m.Kind), "meta") && strings.TrimSpace(m.Sidechain) == "" {
				if compiled.hasLeadingCompilerSentinel(m.Text) {
					return SessionResult{SkipQuiet: true, SkipReason: "compiler_internal"}
				}
				if compiled.isSystem(trimEnvelopeSpace(compiled.stripBlocks(unwrapUserRequest(stripSpineContext(m.Text))))) {
					continue
				}
				checkedFirstUser = true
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
				firstText := compiled.firstUserUnwrappedText(messages)
				if matchAtHeadEnvelope(re, firstText) {
					return SessionResult{SkipQuiet: true, SkipReason: "ignore_first_message"}
				}
			}
		}
	}

	// Step 2 & 3: Per-turn independent classification and payload extraction.
	cleaned := compiled.cleanMessages(messages)

	// Session-head worker classification: explicit PersonaMode=="worker" or
	// declarative WorkerFirstMessageRegex on the first real non-system user message.
	detectedWorker := false
	if isSessionHead {
		firstRealIdx := -1
		for i, cm := range cleaned {
			if strings.EqualFold(cm.Raw.Role, "user") &&
				!strings.EqualFold(strings.TrimSpace(cm.Raw.Kind), "meta") &&
				strings.TrimSpace(cm.Raw.Sidechain) == "" &&
				cm.AuthorKind != AuthorSystem {
				firstRealIdx = i
				break
			}
		}
		isWorkerMode := strings.EqualFold(strings.TrimSpace(opts.PersonaMode), "worker")
		workerMatched := false
		if !isWorkerMode && firstRealIdx >= 0 && compiled.workerFirst != nil {
			body := compiled.unwrappedTurn1ForWorkerMatch(cleaned[firstRealIdx].Raw.Text)
			workerMatched = compiled.workerFirst.MatchString(body)
		}
		if isWorkerMode || workerMatched {
			detectedWorker = true
			if firstRealIdx >= 0 &&
				cleaned[firstRealIdx].AuthorKind != AuthorSystem &&
				cleaned[firstRealIdx].AuthorKind != AuthorSchedule {
				cleaned[firstRealIdx].AuthorKind = AuthorAgent
			}
		}
	}

	extractedScope := ""
	for _, cm := range cleaned {
		if cm.ExtractedScope != "" {
			extractedScope = cm.ExtractedScope
			break
		}
	}

	return SessionResult{
		DetectedWorker: detectedWorker,
		ExtractedScope: extractedScope,
		Messages:       cleaned,
	}
}

// CleanMessages executes Step 2 (per-turn author_kind) and Step 3 (clean text + quoted_context)
// independently on every message in messages.
func CleanMessages(messages []source.RawMessage, rules config.EnvelopeRulesConfig, scopeRegexes []config.ScopeExtractRegex) []CleanedMessage {
	return compileRules(rules, scopeRegexes).cleanMessages(messages)
}

type compiledRules struct {
	agents, systems, prefixes, blocks []*regexp.Regexp
	scheduled                         *regexp.Regexp
	workerFirst                       *regexp.Regexp
	suffixes, splits                  []string
	scopes                            []compiledScopeRegex
}

func compileRules(rules config.EnvelopeRulesConfig, scopes []config.ScopeExtractRegex) compiledRules {
	r := compiledRules{
		agents:   compileRegexList(rules.AgentMessageRegexes),
		systems:  compileRegexList(rules.SystemMessageRegexes),
		prefixes: compileRegexList(rules.StripPrefixRegexes),
		blocks:   compileRegexList(rules.StripBlockRegexes),
		suffixes: rules.StripSuffixMarkers,
		splits:   rules.ContextSplitMarkers,
		scopes:   compileScopeRegexes(scopes),
	}
	if pat := strings.TrimSpace(rules.ScheduledFirstMessageRegex); pat != "" {
		r.scheduled, _ = regexp.Compile(pat)
	}
	if pat := strings.TrimSpace(rules.WorkerFirstMessageRegex); pat != "" {
		r.workerFirst, _ = regexp.Compile(pat)
	}
	return r
}

func (r compiledRules) cleanMessages(messages []source.RawMessage) []CleanedMessage {
	out := make([]CleanedMessage, 0, len(messages))
	for _, m := range messages {
		out = append(out, r.cleanSingleMessage(m))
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

func (r compiledRules) hasLeadingCompilerSentinel(raw string) bool {
	t := strings.TrimLeft(unwrapUserRequest(stripSpineContext(raw)), " \t\r\n\ufeff")
	return strings.HasPrefix(t, CompilerInternalSentinel) || strings.HasPrefix(trimEnvelopeSpace(r.stripBlocks(t)), CompilerInternalSentinel)
}

func (r compiledRules) firstUserUnwrappedText(messages []source.RawMessage) string {
	var fallback string
	for _, m := range messages {
		if strings.EqualFold(m.Role, "user") &&
			!strings.EqualFold(strings.TrimSpace(m.Kind), "meta") && strings.TrimSpace(m.Sidechain) == "" {
			text := trimEnvelopeSpace(r.stripBlocks(unwrapUserRequest(stripSpineContext(m.Text))))
			if !r.isSystem(text) {
				return text
			}
			if fallback == "" {
				fallback = text
			}
		}
	}
	if fallback != "" {
		return fallback
	}
	return trimEnvelopeSpace(r.stripBlocks(unwrapUserRequest(stripSpineContext(messages[0].Text))))
}

func (r compiledRules) unwrappedTurn1ForWorkerMatch(raw string) string {
	noSpine := stripSpineContext(raw)
	noSys := stripTurnPresenceBlocks(
		reSystemBlock.ReplaceAllString(
			reSystemIntroLine.ReplaceAllString(noSpine, ""),
			"",
		),
	)
	return trimEnvelopeSpace(reUserRequestTag.ReplaceAllString(noSys, "\n"))
}

type turnPresenceSpan struct {
	start, end int
	attrs      string
}

func findTurnPresenceSpans(s string) []turnPresenceSpan {
	opens := reTurnPresenceOpen.FindAllStringSubmatchIndex(s, -1)
	if len(opens) == 0 {
		return nil
	}
	closes := reTurnPresenceClose.FindAllStringIndex(s, -1)
	var spans []turnPresenceSpan
	openIdx := 0
	closeIdx := 0
	for openIdx < len(opens) {
		o := opens[openIdx]
		attrs := s[o[2]:o[3]]
		if trimmed := strings.TrimSpace(attrs); strings.HasSuffix(trimmed, "/") {
			spans = append(spans, turnPresenceSpan{
				start: o[0],
				end:   o[1],
				attrs: strings.TrimSuffix(trimmed, "/"),
			})
			openIdx++
			continue
		}
		for closeIdx < len(closes) && closes[closeIdx][0] < o[1] {
			closeIdx++
		}
		if closeIdx >= len(closes) {
			break
		}
		c := closes[closeIdx]
		// Pair each </turn_presence> with the nearest preceding non-self-closing opening tag
		// so an unclosed prose mention like `<turn_presence mode="unattended">` never swallows
		// user text up to a later real <turn_presence> block.
		best := o
		for openIdx+1 < len(opens) && opens[openIdx+1][0] < c[0] {
			nxt := opens[openIdx+1]
			if strings.HasSuffix(strings.TrimSpace(s[nxt[2]:nxt[3]]), "/") {
				openIdx++
				continue
			}
			best = nxt
			openIdx++
		}
		spans = append(spans, turnPresenceSpan{
			start: best[0],
			end:   c[1],
			attrs: s[best[2]:best[3]],
		})
		openIdx++
		closeIdx++
	}
	return spans
}

func stripTurnPresenceBlocks(s string) string {
	spans := findTurnPresenceSpans(s)
	if len(spans) == 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	pos := 0
	for _, sp := range spans {
		if sp.start > pos {
			b.WriteString(s[pos:sp.start])
		}
		pos = sp.end
	}
	if pos < len(s) {
		b.WriteString(s[pos:])
	}
	return b.String()
}

func lastTurnPresenceMode(text string) string {
	spans := findTurnPresenceSpans(text)
	if len(spans) == 0 {
		return ""
	}
	m := reTurnPresenceMode.FindStringSubmatch(spans[len(spans)-1].attrs)
	if m == nil {
		return ""
	}
	for _, g := range m[1:] {
		if g != "" {
			return strings.TrimSpace(g)
		}
	}
	return ""
}

func trimEnvelopeSpace(text string) string {
	return strings.TrimLeft(strings.TrimSpace(text), "\ufeff \t\r\n")
}

func (r compiledRules) stripBlocks(text string) string {
	// The intro itself mentions the opening tag. Remove it before matching paired tags.
	text = reSystemIntroLine.ReplaceAllString(text, "")
	text = reSystemBlock.ReplaceAllString(text, "")
	text = stripTurnPresenceBlocks(text)
	for _, re := range r.blocks {
		// Match anchored blocks at the head but keep indentation for the split check.
		head := strings.TrimLeft(text, " \t\r\n\ufeff")
		text = text[:len(text)-len(head)] + re.ReplaceAllString(head, "")
	}
	return text
}

func (r compiledRules) isSystem(text string) bool {
	if text == "" || matchAtHeadEnvelope(reSystemEnvelopeHead, text) {
		return true
	}
	for _, re := range r.systems {
		if matchAtHeadEnvelope(re, text) {
			return true
		}
	}
	return false
}

func stripSpineContext(s string) string {
	for {
		if head := reOpeningContext.FindStringIndex(s); head != nil {
			s = s[head[1]:]
			continue
		}
		if head := reOpeningTurnRecall.FindStringIndex(s); head != nil {
			s = s[head[1]:]
			continue
		}
		break
	}
	s = reSpineContext.ReplaceAllString(s, "")
	return reSpineTurnRecall.ReplaceAllString(s, "")
}

func unwrapUserRequest(s string) string {
	matches := reUserRequest.FindAllStringSubmatch(s, -1)
	if len(matches) == 0 {
		return s
	}
	parts := make([]string, 0, len(matches))
	for _, m := range matches {
		if len(m) >= 2 {
			parts = append(parts, m[1])
		}
	}
	return strings.Join(parts, "\n")
}

func (r compiledRules) cleanSingleMessage(m source.RawMessage) CleanedMessage {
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
	cm.ExtractedScope = extractScopeFromText(noSpine, r.scopes)
	if cm.ExtractedScope == "" && m.ScopeHint != "" {
		cm.ExtractedScope = strings.TrimSpace(m.ScopeHint)
	}

	// Step 2.2: Meta / sidechain messages are always system.
	if strings.EqualFold(strings.TrimSpace(m.Kind), "meta") || strings.TrimSpace(m.Sidechain) != "" {
		cm.AuthorKind = AuthorSystem
		cm.CleanText = strings.TrimSpace(noSpine)
		return cm
	}

	// Detect <turn_presence mode="..."> on the active turn before stripping system blocks.
	unwrapped := unwrapUserRequest(noSpine)
	presenceSource := unwrapped
	if len(r.splits) > 0 {
		if _, rawActive, split := splitActiveTurn(unwrapped, r.splits); split {
			presenceSource = rawActive
		}
	}
	presenceMode := lastTurnPresenceMode(presenceSource)
	if presenceMode == "" && unwrapped != noSpine {
		presenceMode = lastTurnPresenceMode(reUserRequest.ReplaceAllString(noSpine, ""))
	}
	unattendedPresence := strings.EqualFold(presenceMode, "unattended") || strings.EqualFold(presenceMode, "subscribed_wakeup")

	// A system summary may quote a turn boundary and a human reply.
	body := r.stripBlocks(unwrapped)
	outer := trimEnvelopeSpace(body)
	if r.isSystem(outer) {
		cm.AuthorKind = AuthorSystem
		return cm
	}

	// Split before removing footers so a footer in the history cannot erase
	// the current turn. Preserve the outer agent or scheduled sender.
	history, active, split := splitActiveTurn(body, r.splits)
	if split {
		if ref, ok := r.agentParent(outer); ok {
			cm.AuthorKind, cm.ParentRef = AuthorAgent, ref
		} else if r.scheduled != nil && matchAtHeadEnvelope(r.scheduled, outer) {
			cm.AuthorKind = AuthorSchedule
		}
		cm.QuotedContext = strings.TrimSpace(history)
		active = r.stripBlocks(active)
	}
	active = trimEnvelopeSpace(active)
	if cm.AuthorKind == "" {
		if r.isSystem(active) {
			cm.AuthorKind = AuthorSystem
			return cm
		}
		if ref, ok := r.agentParent(active); ok {
			cm.AuthorKind, cm.ParentRef = AuthorAgent, ref
		} else if r.scheduled != nil && matchAtHeadEnvelope(r.scheduled, active) {
			cm.AuthorKind = AuthorSchedule
		} else {
			cm.AuthorKind = AuthorHuman
		}
	}

	cleaned := stripPrefixes(active, r.prefixes)
	if cm.AuthorKind == AuthorHuman && cleaned != active && r.isSystem(cleaned) {
		cm.AuthorKind = AuthorSystem
		return cm
	}
	cleaned = truncateTailMarkers(cleaned, r.suffixes)
	if cm.AuthorKind == AuthorHuman && cleaned == "" {
		cm.AuthorKind = AuthorSystem
		return cm
	}
	if cm.AuthorKind == AuthorHuman && unattendedPresence {
		cm.AuthorKind = AuthorAgent
	}
	cleanText, quoted := splitQuotedContext(cleaned)
	cm.CleanText = cleanText
	if quoted != "" {
		cm.QuotedContext = strings.TrimSpace(cm.QuotedContext + "\n\n" + quoted)
	}
	return cm
}

func (r compiledRules) agentParent(text string) (string, bool) {
	for _, re := range r.agents {
		if !matchAtHeadEnvelope(re, text) {
			continue
		}
		sub := re.FindStringSubmatch(text)
		hasNamed := false
		for i, name := range re.SubexpNames() {
			if name == "parent_ref" {
				hasNamed = true
				if ref := strings.TrimSpace(sub[i]); ref != "" {
					return ref, true
				}
			}
		}
		if !hasNamed && len(sub) > 1 {
			return strings.TrimSpace(sub[1]), true
		}
		return "", true
	}
	return "", false
}

// splitActiveTurn selects the last column-zero marker outside Markdown fences.
// A marker may span lines or be immediately followed by its payload.
func splitActiveTurn(text string, markers []string) (history, active string, found bool) {
	if len(markers) == 0 {
		return "", text, false
	}
	var fence byte
	var width, offset int
	active = text
	for line := range strings.SplitAfterSeq(text, "\n") {
		start := offset
		offset += len(line)
		left := strings.TrimLeft(line, " \t")
		if fence != 0 {
			if isClosingFence(left, fence, width) {
				fence = 0
			}
			continue
		}
		if ch, n, ok := detectOpeningFence(left); ok {
			fence, width = ch, n
			continue
		}
		for _, marker := range markers {
			if marker != "" && strings.HasPrefix(text[start:], marker) {
				history, active, found = text[:start], text[start+len(marker):], true
				break
			}
		}
	}
	return history, active, found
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
