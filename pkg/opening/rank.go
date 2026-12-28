package opening

import (
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

const maxIntentRunes = 4096

// RankCandidate represents an opening or turn-recall item scored against epoch/turn intent.
type RankCandidate struct {
	ID         string
	Kind       string // "note" | "mark"
	TriggerKey string
	Title      string
	Body       string
	Timestamp  int64
	Scope      string
}

// RankedItem is a single candidate score returned by a Ranker.
type RankedItem struct {
	ID                string
	Score             float64
	HighConfidenceHit bool
}

// RankRequest supplies cleaned or raw intent query, active lexicon rules, and clock context.
type RankRequest struct {
	Query   string
	Scope   string
	Lexicon []spine.SlotRule
	NowMs   int64
}

// Ranker scores candidate notes and marks against epoch or turn intent.
// DeterministicRanker is the zero-dependency <2ms default; future local rerankers can
// drop in behind this interface without changing opening or hook orchestration.
type Ranker interface {
	Rank(req RankRequest, candidates []RankCandidate) []RankedItem
}

// DeterministicRanker implements pure-Go <2ms intent ranking using exact code/path/symbol hits,
// bidirectional lexicon expansion, IDF-weighted ASCII tokens and CJK bigrams, and recency tie-breaking.
type DeterministicRanker struct{}

var (
	reWrapperBlocks = regexp.MustCompile(`(?is)<(?:spine_context|spine_turn_recall|SYSTEM_MESSAGE|turn_presence|ADDITIONAL_METADATA|USER_SETTINGS_CHANGE)\b[^>]*>.*?</(?:spine_context|spine_turn_recall|SYSTEM_MESSAGE|turn_presence|ADDITIONAL_METADATA|USER_SETTINGS_CHANGE)>`)
	reSysMsgIntro   = regexp.MustCompile(`(?im)^\s*The following is a <SYSTEM_MESSAGE> not actually sent by the user\.[^\n]*\n?`)
	reUserReqTag    = regexp.MustCompile(`(?i)</?USER_REQUEST\b[^>]*>`)
	reUIEchoBlock   = regexp.MustCompile(`(?m)^\[界面交互(?:调整|操作)\][^\r\n]*(?:\r?\n|$)(?:[ \t]*-[ \t]+[^\r\n]*(?:\r?\n|$))*`)
	reCodeExt       = regexp.MustCompile(`(?i)\.(?:go|ts|tsx|js|cjs|mjs|py|rs|sh|sql|json|jsonl|toml|ya?ml|md|swift|db|lock|proto|css|html|c|cc|cpp|h|hpp)$`)
)

// CleanIntentText strips XML/system hook wrappers, UI control echo sections, unwraps
// <USER_REQUEST>, and truncates clean intent text to at most 4,096 runes.
func CleanIntentText(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	s := reSysMsgIntro.ReplaceAllString(raw, "")
	s = reWrapperBlocks.ReplaceAllString(s, "\n")
	// If a 16 KB transcript tail cut into the middle of an injected context block,
	// drop everything up to and including the orphaned closing tag.
	for _, closing := range []string{"</spine_context>", "</spine_turn_recall>", "</SYSTEM_MESSAGE>"} {
		if idx := strings.Index(s, closing); idx >= 0 {
			openTag := "<" + strings.TrimPrefix(closing, "</")
			if !strings.Contains(s[:idx], openTag[:len(openTag)-1]) {
				s = s[idx+len(closing):]
			}
		}
	}
	s = reUserReqTag.ReplaceAllString(s, "\n")
	s = reUIEchoBlock.ReplaceAllString(s, "\n")
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	return truncateRunes(s, maxIntentRunes)
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || len(s) <= maxRunes {
		return s
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

type queryTokenKind int

const (
	qTokPath queryTokenKind = iota + 1
	qTokSymbol
	qTokASCII
	qTokCJKBigram
	qTokLexiconAlias
)

type queryFeature struct {
	text       string
	kind       queryTokenKind
	lexGroup   int // >=0 if belonging to a matched lexicon group; -1 otherwise
	runID      int // CJK run identifier for non-overlapping bigram counting
	runeOffset int // start rune offset inside the CJK run
	isCJK      bool
}

type parsedQuery struct {
	features []queryFeature
}

// Rank deterministically scores candidates against req.Query within <2ms.
func (DeterministicRanker) Rank(req RankRequest, candidates []RankCandidate) []RankedItem {
	n := len(candidates)
	if n == 0 {
		return nil
	}

	clean := CleanIntentText(req.Query)
	lexMap := buildOpeningLexiconMap(req.Lexicon)
	pq := parseIntentQuery(clean, lexMap)

	results := make([]RankedItem, n)
	if len(pq.features) == 0 {
		for i, c := range candidates {
			results[i] = RankedItem{
				ID:    c.ID,
				Score: recencyTieBreak(req.NowMs, c.Timestamp),
			}
		}
		sortRankedItems(results, candidates)
		return results
	}

	// Precompute normalized title and body haystacks once per candidate.
	type candText struct {
		title string
		body  string
		full  string
		key   string
	}
	texts := make([]candText, n)
	for i, c := range candidates {
		tNorm := normalizeForMatch(c.Title)
		kNorm := strings.ToLower(strings.TrimSpace(c.TriggerKey))
		bNorm := normalizeForMatch(c.Body)
		full := tNorm
		if kNorm != "" {
			if full != "" {
				full += " " + kNorm
			} else {
				full = kNorm
			}
		}
		if bNorm != "" {
			if full != "" {
				full += " " + bNorm
			} else {
				full = bNorm
			}
		}
		texts[i] = candText{title: tNorm, body: bNorm, full: full, key: kNorm}
	}

	// Compute document frequency strictly for query features (zero corpus indexing overhead).
	df := make([]int, len(pq.features))
	for fi, f := range pq.features {
		count := 0
		for i := range texts {
			if matchFeature(texts[i].full, texts[i].key, f) {
				count++
			}
		}
		df[fi] = count
	}

	idf := make([]float64, len(pq.features))
	highIDF := make([]bool, len(pq.features))
	rareIDF := make([]bool, len(pq.features))
	for fi := range pq.features {
		idf[fi] = math.Log(1.0 + float64(n+1)/float64(df[fi]+1))
		highIDF[fi] = isHighIDF(df[fi], n)
		rareIDF[fi] = isRareIDF(df[fi], n)
	}

	for i, c := range candidates {
		ct := texts[i]
		score := recencyTieBreak(req.NowMs, c.Timestamp)

		exactHit := false
		lexAliasHit := false
		matchedLexGroups := make(map[int]bool)
		directLexGroups := make(map[int]bool)

		// Track non-overlapping high-IDF domain terms and distinct token sources.
		distinctHighIDF := 0
		distinctHighIDFSources := make(map[string]struct{})
		hasRareHighIDF := false
		distinctDomainOutsideLex := make(map[string]struct{})
		lastCJKPos := make(map[int]int) // runID -> end offset of last counted high-IDF CJK bigram
		seenASCII := make(map[string]struct{})

		for fi, f := range pq.features {
			if df[fi] == 0 {
				continue
			}
			inTitleOrKey := matchFeature(ct.title, ct.key, f)
			inBody := !inTitleOrKey && matchFeature(ct.body, "", f)
			if !inTitleOrKey && !inBody {
				continue
			}
			boost := 1.0
			if inTitleOrKey {
				boost = 1.25
			}

			switch f.kind {
			case qTokPath:
				score += 8.0 * (1.0 + 0.5*idf[fi]) * boost
				exactHit = true
				distinctDomainOutsideLex["path:"+f.text] = struct{}{}
			case qTokSymbol:
				score += 5.0 * (1.0 + 0.5*idf[fi]) * boost
				exactHit = true
				distinctDomainOutsideLex["sym:"+f.text] = struct{}{}
			case qTokASCII:
				score += 2.0 * idf[fi] * boost
				if f.lexGroup >= 0 {
					directLexGroups[f.lexGroup] = true
				} else {
					if _, dup := seenASCII[f.text]; !dup {
						seenASCII[f.text] = struct{}{}
						if highIDF[fi] {
							distinctHighIDF++
							distinctHighIDFSources["ascii:"+f.text] = struct{}{}
							if rareIDF[fi] {
								hasRareHighIDF = true
							}
						}
						distinctDomainOutsideLex["ascii:"+f.text] = struct{}{}
					}
				}
			case qTokCJKBigram:
				score += 1.5 * idf[fi] * boost
				if f.lexGroup >= 0 {
					directLexGroups[f.lexGroup] = true
				} else {
					if highIDF[fi] {
						distinctHighIDFSources["cjk_run:"+strconv.Itoa(f.runID)] = struct{}{}
						if rareIDF[fi] {
							hasRareHighIDF = true
						}
						prevEnd, ok := lastCJKPos[f.runID]
						if !ok || f.runeOffset >= prevEnd {
							distinctHighIDF++
							lastCJKPos[f.runID] = f.runeOffset + 2
						}
					}
					distinctDomainOutsideLex["cjk:"+f.text] = struct{}{}
				}
			case qTokLexiconAlias:
				if !matchedLexGroups[f.lexGroup] {
					matchedLexGroups[f.lexGroup] = true
					score += 1.8 * idf[fi] * boost
					lexAliasHit = true
				}
			}
		}

		// Also check direct trigger_key exact match (namespace-stripped distinctive segment).
		if ct.key != "" && !exactHit {
			if matchesTriggerKeyDirectly(clean, ct.key) {
				score += 7.5
				exactHit = true
			}
		}

		// Also count direct lexicon hits paired with a domain term as lexicon+domain.
		hasLexHit := lexAliasHit || len(directLexGroups) > 0
		hasPairedDomainTerm := len(distinctDomainOutsideLex) >= 1 && (distinctHighIDF >= 1 || exactHit)

		hc := exactHit || (hasLexHit && hasPairedDomainTerm) ||
			(hasRareHighIDF && (len(distinctHighIDFSources) >= 2 || distinctHighIDF >= 3))
		results[i] = RankedItem{
			ID:                c.ID,
			Score:             score,
			HighConfidenceHit: hc,
		}
	}

	sortRankedItems(results, candidates)
	return results
}

func sortRankedItems(items []RankedItem, candidates []RankCandidate) {
	tsByID := make(map[string]int64, len(candidates))
	for _, c := range candidates {
		tsByID[c.ID] = c.Timestamp
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].Score != items[j].Score {
			return items[i].Score > items[j].Score
		}
		ti, tj := tsByID[items[i].ID], tsByID[items[j].ID]
		if ti != tj {
			return ti > tj
		}
		return items[i].ID < items[j].ID
	})
}

func isHighIDF(df, n int) bool {
	if df <= 0 {
		return false
	}
	if n <= 3 {
		return true
	}
	if n < 20 {
		return df*2 <= n
	}
	return df*4 <= n
}

func isRareIDF(df, n int) bool {
	if df <= 0 {
		return false
	}
	if n < 20 {
		return isHighIDF(df, n)
	}
	return df*10 <= n
}

func recencyTieBreak(nowMs, tsMs int64) float64 {
	if nowMs <= 0 || tsMs <= 0 {
		return 0
	}
	ageDays := float64(nowMs-tsMs) / 86400000.0
	if ageDays < 0 {
		ageDays = 0
	}
	return 0.25 / (1.0 + ageDays/30.0)
}

// normalizeForMatch lowercases s and appends camelCase-split tokens so both
// "DeterministicRanker" and "ranker" match cleanly on ASCII word boundaries.
func normalizeForMatch(s string) string {
	if s == "" {
		return ""
	}
	lower := strings.ToLower(s)
	var extra strings.Builder
	runes := []rune(s)
	for i := 0; i < len(runes); {
		if !isASCIIAlnum(runes[i]) {
			i++
			continue
		}
		j := i
		hasUpper, hasLower := false, false
		for j < len(runes) && isASCIIAlnum(runes[j]) {
			if runes[j] >= 'A' && runes[j] <= 'Z' {
				hasUpper = true
			} else if runes[j] >= 'a' && runes[j] <= 'z' {
				hasLower = true
			}
			j++
		}
		if hasUpper && hasLower && j-i >= 4 {
			parts := splitCamelCase(string(runes[i:j]))
			if len(parts) > 1 {
				for _, p := range parts {
					if len(p) >= 3 {
						extra.WriteByte(' ')
						extra.WriteString(strings.ToLower(p))
					}
				}
			}
		}
		i = j
	}
	if extra.Len() == 0 {
		return lower
	}
	return lower + extra.String()
}

func splitCamelCase(s string) []string {
	var parts []string
	start := 0
	for i := 1; i < len(s); i++ {
		prev := s[i-1]
		cur := s[i]
		nextIsLower := i+1 < len(s) && s[i+1] >= 'a' && s[i+1] <= 'z'
		if (prev >= 'a' && prev <= 'z' && cur >= 'A' && cur <= 'Z') ||
			(prev >= 'A' && prev <= 'Z' && cur >= 'A' && cur <= 'Z' && nextIsLower) {
			parts = append(parts, s[start:i])
			start = i
		}
	}
	parts = append(parts, s[start:])
	return parts
}

func parseIntentQuery(clean string, lexMap map[string][]string) parsedQuery {
	if clean == "" {
		return parsedQuery{}
	}
	var out []queryFeature
	seen := make(map[string]struct{})
	addFeature := func(f queryFeature) {
		k := string(rune('0'+f.kind)) + ":" + f.text
		if _, dup := seen[k]; dup {
			return
		}
		seen[k] = struct{}{}
		out = append(out, f)
	}

	// Build sorted lexicon key list and assign deterministic group IDs.
	lexKeys := make([]string, 0, len(lexMap))
	for k := range lexMap {
		lexKeys = append(lexKeys, k)
	}
	sort.Strings(lexKeys)
	lexGroupOf := make(map[string]int, len(lexKeys))
	nextGroup := 0
	for _, k := range lexKeys {
		if _, ok := lexGroupOf[k]; ok {
			continue
		}
		gid := nextGroup
		nextGroup++
		lexGroupOf[k] = gid
		for _, alias := range lexMap[k] {
			lexGroupOf[strings.ToLower(alias)] = gid
		}
	}
	matchedGroups := make(map[int]string) // groupID -> triggering query term

	// 1. Scan raw spans for paths, file names, code symbols, flags, and ASCII tokens.
	rawFields := strings.FieldsFunc(clean, func(r rune) bool {
		if unicode.IsSpace(r) {
			return true
		}
		switch r {
		case ',', ';', '(', ')', '[', ']', '{', '}', '"', '\'', '`', '<', '>', '!', '?', '，', '。', '！', '？', '、', '（', '）', '【', '】', '「', '」', '『', '』', '：', '；', '|', '=':
			return true
		}
		return false
	})

	for _, raw := range rawFields {
		tok := strings.Trim(raw, ".:-/_~*")
		if tok == "" {
			continue
		}
		lower := strings.ToLower(tok)

		// Check if raw span is a file path or code file name.
		if isPathOrFileToken(tok) {
			addFeature(queryFeature{text: lower, kind: qTokPath, lexGroup: -1})
			// Also extract distinctive basename (e.g., "rank.go") if path has '/'.
			if idx := strings.LastIndexByte(lower, '/'); idx >= 0 && idx+1 < len(lower) {
				base := lower[idx+1:]
				if len(base) >= 4 && !genericPathSegments[base] {
					addFeature(queryFeature{text: base, kind: qTokPath, lexGroup: -1})
				}
			}
			continue
		}

		// Check if raw span is a specific code symbol / flag / namespaced key.
		if isCodeSymbolToken(raw, tok) {
			gid := -1
			if g, ok := lexGroupOf[lower]; ok {
				gid = g
				matchedGroups[g] = lower
			}
			if gid < 0 && !englishStopwords[lower] {
				addFeature(queryFeature{text: lower, kind: qTokSymbol, lexGroup: -1})
			}
			// Also emit subtokens from camelCase / snake_case / kebab-case / dotted symbols.
			for _, sub := range extractSubTokens(tok) {
				sl := strings.ToLower(sub)
				if len(sl) < 3 || englishStopwords[sl] {
					continue
				}
				sgid := -1
				if g, ok := lexGroupOf[sl]; ok {
					sgid = g
					matchedGroups[g] = sl
				}
				addFeature(queryFeature{text: sl, kind: qTokASCII, lexGroup: sgid})
			}
			continue
		}

		// Extract plain ASCII runs from mixed ASCII/CJK spans.
		for _, word := range extractASCIIWords(tok) {
			wl := strings.ToLower(word)
			if g, ok := lexGroupOf[wl]; ok {
				matchedGroups[g] = wl
				addFeature(queryFeature{text: wl, kind: qTokASCII, lexGroup: g})
				continue
			}
			if len(wl) < 3 || englishStopwords[wl] {
				continue
			}
			// Alphanumeric code/tool tokens with digits (e.g. fts5, sha256, sqlite3, re2) are specific symbols.
			if hasLetterAndDigit(wl) {
				addFeature(queryFeature{text: wl, kind: qTokSymbol, lexGroup: -1})
				continue
			}
			addFeature(queryFeature{text: wl, kind: qTokASCII, lexGroup: -1})
		}
	}

	// 2. Check compound CJK / phrase lexicon hits against the lowercased query.
	lowerClean := strings.ToLower(clean)
	for _, k := range lexKeys {
		if utf8.RuneCountInString(k) < 2 {
			continue
		}
		if isAllASCII(k) {
			if containsASCIIWord(lowerClean, k) {
				matchedGroups[lexGroupOf[k]] = k
			}
		} else if strings.Contains(lowerClean, k) {
			matchedGroups[lexGroupOf[k]] = k
		}
	}

	// 3. Extract CJK bigrams after splitting on grammatical particles and removing filler phrases.
	runs := extractCleanCJKRuns(clean)
	for runID, run := range runs {
		runes := []rune(run)
		if len(runes) < 2 {
			continue
		}
		for pos := 0; pos+1 < len(runes); pos++ {
			bg := string(runes[pos : pos+2])
			if cjkFillerBigrams[bg] {
				continue
			}
			gid := -1
			if g, ok := lexGroupOf[bg]; ok {
				gid = g
				matchedGroups[g] = bg
			}
			addFeature(queryFeature{
				text:       bg,
				kind:       qTokCJKBigram,
				lexGroup:   gid,
				runID:      runID,
				runeOffset: pos,
				isCJK:      true,
			})
		}
	}

	// 4. Add bidirectional lexicon aliases for every matched lexicon group.
	groupIDs := make([]int, 0, len(matchedGroups))
	for gid := range matchedGroups {
		groupIDs = append(groupIDs, gid)
	}
	sort.Ints(groupIDs)
	for _, gid := range groupIDs {
		trigger := matchedGroups[gid]
		for _, alias := range lexMap[trigger] {
			al := strings.ToLower(strings.TrimSpace(alias))
			if al == "" || al == trigger {
				continue
			}
			addFeature(queryFeature{
				text:     al,
				kind:     qTokLexiconAlias,
				lexGroup: gid,
				isCJK:    !isAllASCII(al),
			})
		}
	}

	return parsedQuery{features: out}
}

func isPathOrFileToken(tok string) bool {
	if strings.Contains(tok, "://") {
		return false
	}
	if strings.ContainsRune(tok, '/') {
		parts := strings.Split(tok, "/")
		validSegs := 0
		for _, p := range parts {
			if p != "" && hasASCIIAlnum(p) {
				validSegs++
			}
		}
		if validSegs >= 2 && isPurePathChars(tok) {
			return true
		}
	}
	if reCodeExt.MatchString(tok) && isPurePathChars(tok) {
		return true
	}
	switch strings.ToLower(tok) {
	case "makefile", "dockerfile", "go.mod", "go.sum", "go.work", "package.json", "tsconfig.json", "cargo.toml":
		return true
	}
	return false
}

func isPurePathChars(s string) bool {
	for _, r := range s {
		if !isASCIIAlnum(r) && r != '/' && r != '.' && r != '_' && r != '-' && r != ':' {
			return false
		}
	}
	return true
}

func isCodeSymbolToken(raw, tok string) bool {
	if !isPurePathChars(tok) || !hasASCIILetter(tok) {
		return false
	}
	if strings.HasPrefix(raw, "--") && len(tok) >= 3 {
		return true
	}
	if strings.ContainsAny(tok, "_:.") {
		// Require letter/digit on both sides of separator (e.g., session_bind, mech:lock, opening.Render).
		for _, sep := range []string{"_", ":", "."} {
			if left, right, ok := strings.Cut(tok, sep); ok && hasASCIIAlnum(left) && hasASCIIAlnum(right) {
				return true
			}
		}
	}
	if strings.ContainsRune(tok, '-') {
		if left, right, ok := strings.Cut(tok, "-"); ok && len(left) >= 2 && len(right) >= 2 && hasASCIILetter(left) && hasASCIILetter(right) {
			return true
		}
	}
	// camelCase / PascalCase identifier (at least 4 chars, contains both upper and lower).
	if len(tok) >= 4 {
		hasUpper, hasLower := false, false
		for i, r := range tok {
			if r >= 'A' && r <= 'Z' {
				if i > 0 {
					hasUpper = true
				}
			} else if r >= 'a' && r <= 'z' {
				hasLower = true
			}
		}
		if hasUpper && hasLower {
			return true
		}
	}
	return false
}

func extractSubTokens(tok string) []string {
	parts := strings.FieldsFunc(tok, func(r rune) bool {
		return r == '_' || r == '-' || r == '.' || r == ':' || r == '/'
	})
	var out []string
	for _, p := range parts {
		if p == "" {
			continue
		}
		out = append(out, p)
		for _, c := range splitCamelCase(p) {
			if c != p && c != "" {
				out = append(out, c)
			}
		}
	}
	return out
}

func extractASCIIWords(s string) []string {
	var words []string
	start := -1
	for i := 0; i < len(s); i++ {
		c := s[i]
		alnum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if alnum {
			if start < 0 {
				start = i
			}
		} else if start >= 0 {
			words = append(words, s[start:i])
			start = -1
		}
	}
	if start >= 0 {
		words = append(words, s[start:])
	}
	return words
}

// extractCleanCJKRuns isolates contiguous Han/Kana/Hangul runs, splits them on
// high-frequency grammatical particles, and removes conversational filler phrases
// before bigram generation so cross-filler artifacts never form false tokens.
func extractCleanCJKRuns(s string) []string {
	var rawRuns []string
	var buf strings.Builder
	flush := func() {
		if buf.Len() > 0 {
			rawRuns = append(rawRuns, buf.String())
			buf.Reset()
		}
	}
	for _, r := range s {
		if isCJKIntentRune(r) && !cjkSplitParticles[r] {
			buf.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()

	var cleaned []string
	for _, run := range rawRuns {
		// Split run around multi-char conversational fillers so e.g. "跑一下测试" -> "跑", "测试".
		segments := []string{run}
		for _, filler := range cjkSplitFillers {
			var next []string
			for _, seg := range segments {
				if strings.Contains(seg, filler) {
					for _, part := range strings.Split(seg, filler) {
						if utf8.RuneCountInString(part) >= 2 {
							next = append(next, part)
						}
					}
				} else if utf8.RuneCountInString(seg) >= 2 {
					next = append(next, seg)
				}
			}
			segments = next
		}
		cleaned = append(cleaned, segments...)
	}
	return cleaned
}

func matchFeature(hay, triggerKey string, f queryFeature) bool {
	if hay == "" && triggerKey == "" {
		return false
	}
	if f.isCJK {
		return strings.Contains(hay, f.text)
	}
	switch f.kind {
	case qTokPath, qTokSymbol:
		return containsASCIIExactToken(hay, f.text) || (triggerKey != "" && containsASCIIExactToken(triggerKey, f.text))
	case qTokLexiconAlias:
		return containsASCIIWord(hay, f.text)
	default:
		return containsASCIIWord(hay, f.text)
	}
}

func matchesTriggerKeyDirectly(cleanQuery, triggerKey string) bool {
	lq := strings.ToLower(cleanQuery)
	if containsASCIIExactToken(lq, triggerKey) {
		return true
	}
	// Strip namespace prefix (e.g. "mech:sqlite-single-conn-lock" -> "sqlite-single-conn-lock").
	if _, rest, ok := strings.Cut(triggerKey, ":"); ok && len(rest) >= 4 {
		if containsASCIIExactToken(lq, rest) {
			return true
		}
	}
	return false
}

func containsASCIIExactToken(hay, tok string) bool {
	if tok == "" || hay == "" {
		return false
	}
	offset := 0
	for {
		idx := strings.Index(hay[offset:], tok)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(tok)
		leftOK := start == 0 || !isASCIIAlnumByte(hay[start-1])
		rightOK := end == len(hay) || !isASCIIAlnumByte(hay[end])
		if leftOK && rightOK {
			return true
		}
		offset = start + 1
	}
}

// containsASCIIWord matches tok on a left non-alphanumeric boundary. Short tokens (<4 chars)
// also require a right non-alphanumeric boundary so "wal" does not match "walk".
func containsASCIIWord(hay, tok string) bool {
	if tok == "" || hay == "" {
		return false
	}
	requireRight := len(tok) < 4
	offset := 0
	for {
		idx := strings.Index(hay[offset:], tok)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(tok)
		leftOK := start == 0 || !isASCIIAlnumByte(hay[start-1])
		rightOK := !requireRight || end == len(hay) || !isASCIIAlnumByte(hay[end])
		if leftOK && rightOK {
			return true
		}
		offset = start + 1
	}
}

// containsHyphenBoundedToken checks that neither side of an ASCII token is [a-z0-9_-],
// preventing org prefixes like "acme" from matching unrelated sibling slugs like "acme-other".
func containsHyphenBoundedToken(hay, tok string) bool {
	if tok == "" || hay == "" {
		return false
	}
	if !isAllASCII(tok) {
		return strings.Contains(hay, tok)
	}
	isTokenChar := func(b byte) bool {
		return isASCIIAlnumByte(b) || b == '-' || b == '_'
	}
	offset := 0
	for {
		idx := strings.Index(hay[offset:], tok)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(tok)
		leftOK := start == 0 || !isTokenChar(hay[start-1])
		rightOK := end == len(hay) || !isTokenChar(hay[end])
		if leftOK && rightOK {
			return true
		}
		offset = start + 1
	}
}

// buildOpeningLexiconMap constructs a bidirectional alias map from active visible lexicon slot rules.
func buildOpeningLexiconMap(rules []spine.SlotRule) map[string][]string {
	lex := make(map[string][]string)
	for _, r := range rules {
		if !r.Active || r.Category != "lexicon" {
			continue
		}
		lhs, rhs, ok := strings.Cut(r.Statement, "=")
		if !ok {
			continue
		}
		var terms []string
		addTerm := func(raw string) {
			t := strings.TrimSpace(raw)
			if t == "" {
				return
			}
			if !slices.ContainsFunc(terms, func(existing string) bool { return strings.EqualFold(existing, t) }) {
				terms = append(terms, t)
			}
		}
		addTerm(lhs)
		for _, part := range strings.Split(rhs, "|") {
			addTerm(part)
		}
		if len(terms) < 2 {
			continue
		}
		for _, t := range terms {
			key := strings.ToLower(t)
			for _, other := range terms {
				if strings.EqualFold(other, t) {
					continue
				}
				if !slices.ContainsFunc(lex[key], func(existing string) bool { return strings.EqualFold(existing, other) }) {
					lex[key] = append(lex[key], other)
				}
			}
		}
	}
	return lex
}

func isASCIIAlnum(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
}

func isASCIIAlnumByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func isAllASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func hasASCIILetter(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			return true
		}
	}
	return false
}

func hasASCIIAlnum(s string) bool {
	for i := 0; i < len(s); i++ {
		if isASCIIAlnumByte(s[i]) {
			return true
		}
	}
	return false
}

func hasLetterAndDigit(s string) bool {
	hasL, hasD := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			hasL = true
		} else if c >= '0' && c <= '9' {
			hasD = true
		}
	}
	return hasL && hasD
}

func isCJKIntentRune(r rune) bool {
	return unicode.Is(unicode.Han, r) ||
		unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) ||
		unicode.Is(unicode.Hangul, r)
}

var genericPathSegments = map[string]bool{
	"src": true, "pkg": true, "internal": true, "cmd": true, "lib": true,
	"app": true, "bin": true, "doc": true, "docs": true, "test": true, "tests": true,
}

var englishStopwords = map[string]bool{
	"the": true, "and": true, "for": true, "that": true, "this": true, "with": true, "from": true,
	"have": true, "has": true, "had": true, "will": true, "what": true, "when": true, "where": true,
	"which": true, "into": true, "about": true, "then": true, "than": true, "just": true, "also": true,
	"only": true, "some": true, "more": true, "very": true, "here": true, "there": true, "please": true,
	"thanks": true, "thank": true, "hello": true, "good": true, "great": true, "sure": true, "okay": true,
	"continue": true, "commit": true, "push": true, "pull": true, "test": true, "tests": true, "testing": true,
	"check": true, "checks": true, "build": true, "make": true, "run": true, "running": true, "start": true,
	"stop": true, "help": true, "look": true, "read": true, "write": true, "edit": true, "update": true,
	"change": true, "changes": true, "code": true, "file": true, "files": true, "line": true, "lines": true,
	"diff": true, "status": true, "branch": true, "merge": true, "review": true, "clean": true, "done": true,
	"next": true, "step": true, "work": true, "task": true, "issue": true, "error": true, "debug": true,
	"print": true, "show": true, "list": true, "open": true, "close": true, "add": true, "remove": true,
	"delete": true, "create": true, "move": true, "copy": true, "save": true, "load": true, "send": true,
	"get": true, "set": true, "use": true, "using": true, "used": true, "need": true, "want": true,
	"should": true, "would": true, "could": true, "must": true, "can": true, "may": true, "might": true,
	"let": true, "see": true, "try": true, "now": true, "all": true, "any": true, "not": true, "but": true,
	"are": true, "was": true, "were": true, "been": true, "being": true, "did": true, "does": true,
	"doing": true, "you": true, "your": true, "our": true, "they": true, "them": true, "their": true,
	"its": true, "how": true, "why": true, "who": true, "yes": true, "nope": true, "true": true, "false": true,
	"null": true, "none": true, "todo": true, "fix": true, "fixed": true, "yep": true,
}

var cjkSplitParticles = map[rune]bool{
	'的': true, '了': true, '着': true, '过': true, '吗': true, '呢': true, '吧': true,
	'啊': true, '呀': true, '哇': true, '哦': true, '嗯': true, '嘛': true, '啦': true,
	'呗': true, '把': true, '被': true, '给': true, '让': true, '也': true, '都': true,
	'很': true, '太': true, '挺': true, '又': true, '才': true, '却': true, '之': true,
}

var cjkSplitFillers = []string{
	"我们", "可以", "现在", "这个", "那个", "一下", "什么", "怎么", "感觉", "其实", "还是", "如果", "就是",
	"好的", "好吧", "行吧", "收到", "明白", "了解", "继续", "帮我", "麻烦", "谢谢", "稍微", "顺便",
	"然后", "但是", "不过", "因为", "所以", "已经", "应该", "需要", "可能", "觉得", "或者", "没有",
	"不是", "这样", "那样", "这么", "那么", "目前", "刚才", "刚刚", "今天", "昨天", "明天", "一个",
	"一些", "一点", "这种", "那种", "时候", "东西", "事情", "情况", "直接", "看看", "看下",
}

var cjkFillerBigrams = map[string]bool{
	"我们": true, "可以": true, "现在": true, "这个": true, "那个": true, "一下": true, "什么": true,
	"怎么": true, "感觉": true, "其实": true, "还是": true, "如果": true, "就是": true, "继续": true,
	"好的": true, "好吧": true, "行吧": true, "收到": true, "明白": true, "了解": true, "开始": true,
	"完成": true, "看看": true, "看下": true, "测试": true, "单测": true, "提交": true, "问题": true,
	"然后": true, "因为": true, "所以": true, "但是": true, "不过": true, "已经": true, "应该": true,
	"需要": true, "可能": true, "觉得": true, "或者": true, "不是": true, "没有": true, "这样": true,
	"那样": true, "这么": true, "那么": true, "这里": true, "那里": true, "一个": true, "一些": true,
	"一点": true, "这种": true, "那种": true, "目前": true, "之前": true, "之后": true, "时候": true,
	"东西": true, "事情": true, "情况": true, "方式": true, "方法": true, "地方": true, "部分": true,
	"方面": true, "直接": true, "帮我": true, "请你": true, "麻烦": true, "谢谢": true, "确认": true,
	"检查": true, "处理": true, "实现": true, "是否": true, "能否": true, "不要": true, "不能": true,
	"不会": true, "不用": true, "一起": true, "一样": true, "一般": true, "一直": true, "出来": true,
	"进来": true, "自己": true, "大家": true, "他们": true, "你们": true, "它们": true, "的话": true,
	"来说": true, "左右": true, "大概": true, "好像": true, "似乎": true, "反正": true, "总之": true,
	"另外": true, "还有": true, "而且": true, "并且": true, "同时": true, "首先": true, "最后": true,
	"比如": true, "例如": true, "以及": true, "关于": true, "对于": true, "通过": true, "进行": true,
	"使用": true, "支持": true, "提供": true, "保持": true, "确保": true, "避免": true, "允许": true,
	"默认": true, "代码": true, "文件": true, "修改": true, "更新": true, "查看": true,
}
