package opening

import (
	"math"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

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

// Rank deterministically scores candidates against req.Query within <2ms.
func (DeterministicRanker) Rank(req RankRequest, candidates []RankCandidate) []RankedItem {
	n := len(candidates)
	if n == 0 {
		return nil
	}

	clean := CleanIntentText(req.Query)
	lexMap := spine.BuildLexiconMap(req.Lexicon, nil)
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

	// Precompute normalized haystacks and compact non-empty scope IDs once per candidate.
	type candText struct {
		title   string
		body    string
		key     string
		scopeID int
	}
	texts := make([]candText, n)
	var scopeIndex map[string]int
	numScopes := 0
	for i, c := range candidates {
		sid := -1
		if sc := strings.TrimSpace(c.Scope); sc != "" {
			if scopeIndex == nil {
				scopeIndex = make(map[string]int, 16)
			}
			if existing, ok := scopeIndex[sc]; ok {
				sid = existing
			} else {
				sid = numScopes
				scopeIndex[sc] = sid
				numScopes++
			}
		}
		texts[i] = candText{
			title:   normalizeForMatch(c.Title),
			body:    normalizeForMatch(c.Body),
			key:     strings.ToLower(strings.TrimSpace(c.TriggerKey)),
			scopeID: sid,
		}
	}

	// Single-pass scan: evaluate 2-rune CJK bigrams in one UTF-8 pass per field, then other features.
	// hit codes: 0=miss, 1=body, 2=title/key, 3=key-only DF (matches baseline full concat without scoring).
	numFeats := len(pq.features)
	hits := make([]uint8, n*numFeats)
	df := make([]int, numFeats)
	var scopeCounts []int
	if numScopes >= 2 {
		scopeCounts = make([]int, numFeats*numScopes)
	}
	for i := range texts {
		ct := texts[i]
		row := hits[i*numFeats : (i+1)*numFeats]
		sid := -1
		if scopeCounts != nil {
			sid = ct.scopeID
		}
		if len(pq.twoRuneCJK) > 0 {
			markTwoRuneCJK(ct.title, pq.twoRuneCJK, row, df, scopeCounts, numScopes, sid, 2)
			markTwoRuneCJK(ct.body, pq.twoRuneCJK, row, df, scopeCounts, numScopes, sid, 1)
			if ct.key != "" && !isAllASCII(ct.key) {
				markTwoRuneCJK(ct.key, pq.twoRuneCJK, row, df, scopeCounts, numScopes, sid, 3)
			}
		}
		for _, fi := range pq.otherFeatIdx {
			f := pq.features[fi]
			var code uint8
			if matchFeature(ct.title, ct.key, f) {
				code = 2
			} else if matchFeature(ct.body, "", f) {
				code = 1
			} else if (ct.key != "" && f.kind != qTokPath && f.kind != qTokSymbol && matchFeature(ct.key, "", f)) ||
				(f.kind == qTokLexiconAlias && strings.ContainsRune(f.text, ' ') && matchFeature(joinNonEmptyFields(ct.title, ct.key, ct.body), "", f)) {
				code = 3
			}
			if code != 0 {
				row[fi] = code
				df[fi]++
				if sid >= 0 {
					scopeCounts[fi*numScopes+sid]++
				}
			}
		}
	}

	idf := make([]float64, numFeats)
	highIDF := make([]bool, numFeats)
	rareIDF := make([]bool, numFeats)
	for fi := range pq.features {
		idf[fi] = math.Log(1.0 + float64(n+1)/float64(df[fi]+1))
		highIDF[fi] = isHighIDF(df[fi], n)
		effDF := effectiveScopeDispersionDF(df[fi], fi, numScopes, scopeCounts)
		rareIDF[fi] = isRareIDF(df[fi], effDF, n)
	}

	// Reusable flat scratch slices cleared per candidate (zero heap maps in hot loop).
	matchedLex := make([]bool, pq.numLexGroups)
	directLex := make([]bool, pq.numLexGroups)
	seenCJKSource := make([]bool, pq.numCJKRuns)
	lastCJKPos := make([]int, pq.numCJKRuns)
	lastTitleCJKPos := make([]int, pq.numCJKRuns)

	for i, c := range candidates {
		ct := texts[i]
		row := hits[i*numFeats : (i+1)*numFeats]
		score := recencyTieBreak(req.NowMs, c.Timestamp)

		clear(matchedLex)
		clear(directLex)
		clear(seenCJKSource)
		clear(lastCJKPos)
		clear(lastTitleCJKPos)

		scoreExactHit := false
		injectExactHit := false
		lexAliasHit := false
		directLexCount := 0
		domainCount := 0
		distinctHighIDF := 0
		distinctHighIDFSources := 0
		distinctRareHighIDF := 0
		titleDistinctHighIDF := 0
		hasTitleRareHighIDF := false
		hasTitleLexOrHighIDF := false

		for fi, f := range pq.features {
			hit := row[fi]
			if hit == 0 || hit == 3 {
				continue
			}
			inTitleOrKey := hit == 2
			boost := 1.0
			if inTitleOrKey {
				boost = 1.25
			}
			if f.kind != qTokLexiconAlias && f.lexGroup < 0 {
				domainCount++
			}
			isGenericPath := f.kind == qTokPath && genericFileBasenames[f.text]
			if inTitleOrKey && (f.kind == qTokLexiconAlias || f.lexGroup >= 0 || (f.kind == qTokPath && !isGenericPath) || highIDF[fi]) {
				hasTitleLexOrHighIDF = true
			}

			switch f.kind {
			case qTokPath:
				if isGenericPath {
					score += 2.0 * idf[fi] * boost
					if highIDF[fi] {
						distinctHighIDF++
						distinctHighIDFSources++
						isTitleAnchor := inTitleOrKey && (c.Kind != "mark" || (ct.key != "" && matchFeature(ct.key, "", f)))
						if isTitleAnchor {
							titleDistinctHighIDF++
						}
						if rareIDF[fi] {
							distinctRareHighIDF++
							if isTitleAnchor {
								hasTitleRareHighIDF = true
							}
						}
					}
					continue
				}
				score += 8.0 * (1.0 + 0.5*idf[fi]) * boost
				scoreExactHit = true
				injectExactHit = true
			case qTokSymbol:
				score += 5.0 * (1.0 + 0.5*idf[fi]) * boost
				scoreExactHit = true
				if highIDF[fi] {
					injectExactHit = true
				}
			case qTokASCII:
				score += 2.0 * idf[fi] * boost
				if f.lexGroup >= 0 {
					if !directLex[f.lexGroup] {
						directLex[f.lexGroup] = true
						directLexCount++
					}
				} else if highIDF[fi] {
					distinctHighIDF++
					distinctHighIDFSources++
					isTitleAnchor := inTitleOrKey && (c.Kind != "mark" || (ct.key != "" && matchFeature(ct.key, "", f)))
					if isTitleAnchor {
						titleDistinctHighIDF++
					}
					if rareIDF[fi] {
						distinctRareHighIDF++
						if isTitleAnchor {
							hasTitleRareHighIDF = true
						}
					}
				}
			case qTokCJKBigram:
				score += 1.5 * idf[fi] * boost
				if f.lexGroup >= 0 {
					if !directLex[f.lexGroup] {
						directLex[f.lexGroup] = true
						directLexCount++
					}
				} else if highIDF[fi] {
					if !seenCJKSource[f.runID] {
						seenCJKSource[f.runID] = true
						distinctHighIDFSources++
					}
					isTitleAnchor := inTitleOrKey && (c.Kind != "mark" || (ct.key != "" && matchFeature(ct.key, "", f)))
					if isTitleAnchor && f.runeOffset >= lastTitleCJKPos[f.runID] {
						titleDistinctHighIDF++
						lastTitleCJKPos[f.runID] = f.runeOffset + 2
					}
					if f.runeOffset >= lastCJKPos[f.runID] {
						distinctHighIDF++
						lastCJKPos[f.runID] = f.runeOffset + 2
						if rareIDF[fi] {
							distinctRareHighIDF++
							if isTitleAnchor {
								hasTitleRareHighIDF = true
							}
						}
					} else if rareIDF[fi] && isTitleAnchor {
						hasTitleRareHighIDF = true
					}
				}
			case qTokLexiconAlias:
				if !matchedLex[f.lexGroup] {
					matchedLex[f.lexGroup] = true
					score += 1.8 * idf[fi] * boost
					lexAliasHit = true
				}
			}
		}

		// Also check direct trigger_key exact match (namespace-stripped distinctive segment).
		if ct.key != "" {
			if !scoreExactHit && matchesTriggerKeyDirectly(clean, ct.key) {
				score += 7.5
				scoreExactHit = true
			}
			if !injectExactHit && matchesEffectiveTriggerKey(clean, ct.key, pq.features, highIDF) {
				injectExactHit = true
			}
		}

		hasLexHit := lexAliasHit || directLexCount > 0
		hasPairedDomainTerm := domainCount >= 1 && (distinctHighIDF >= 1 || injectExactHit)
		lexDomainHit := hasLexHit && hasPairedDomainTerm &&
			(pq.nonLexFeatureCount < 8 || hasTitleLexOrHighIDF || distinctHighIDF >= 2)
		rareMultiHit := hasTitleRareHighIDF &&
			(distinctRareHighIDF >= 2 || titleDistinctHighIDF >= 2) &&
			((distinctHighIDFSources >= 2 && distinctHighIDF >= 2) || distinctHighIDF >= 3)

		results[i] = RankedItem{
			ID:                c.ID,
			Score:             score,
			HighConfidenceHit: injectExactHit || lexDomainHit || rareMultiHit,
		}
	}

	sortRankedItems(results, candidates)
	return results
}

func markTwoRuneCJK(hay string, twoRune map[uint64][2]int16, row []uint8, df, scopeCounts []int, numScopes, sid int, val uint8) {
	prev := rune(-1)
	for i := 0; i < len(hay); {
		if hay[i] < utf8.RuneSelf {
			prev = -1
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(hay[i:])
		if prev >= 0 {
			if pair, ok := twoRune[uint64(prev)<<32|uint64(r)]; ok {
				for _, p := range pair {
					if p >= 0 && row[p] == 0 {
						row[p] = val
						df[p]++
						if sid >= 0 {
							scopeCounts[int(p)*numScopes+sid]++
						}
					}
				}
			}
		}
		prev = r
		i += size
	}
}

func sortRankedItems(items []RankedItem, candidates []RankCandidate) {
	type rankedWithTS struct {
		item RankedItem
		ts   int64
	}
	paired := make([]rankedWithTS, len(items))
	for i, it := range items {
		paired[i] = rankedWithTS{item: it, ts: candidates[i].Timestamp}
	}
	sort.SliceStable(paired, func(i, j int) bool {
		if paired[i].item.Score != paired[j].item.Score {
			return paired[i].item.Score > paired[j].item.Score
		}
		if paired[i].ts != paired[j].ts {
			return paired[i].ts > paired[j].ts
		}
		return paired[i].item.ID < paired[j].item.ID
	})
	for i := range paired {
		items[i] = paired[i].item
	}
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

// effectiveScopeDispersionDF scales raw document frequency by the Shannon scope
// half-perplexity 2^(H/2) (so effDF^2 = df^2 * 2^H <= N), keeping single-project topic bursts
// (H≈0 => df <= sqrt(N)) and rare cross-repo bugs (2^H=df => df <= N^(1/3)) eligible while
// suppressing diffuse everyday power-law words scattered across many scopes.
func effectiveScopeDispersionDF(df, fi, numScopes int, scopeCounts []int) float64 {
	if df <= 1 || numScopes < 2 || scopeCounts == nil {
		return float64(df)
	}
	var stackBuf [32]int
	nz := stackBuf[:0]
	total := 0
	for _, c := range scopeCounts[fi*numScopes : (fi+1)*numScopes] {
		if c > 0 {
			nz = append(nz, c)
			total += c
		}
	}
	if total <= 1 || len(nz) <= 1 {
		return float64(df)
	}
	slices.Sort(nz)
	var cLogC float64
	for _, c := range nz {
		cLogC += float64(c) * math.Log2(float64(c))
	}
	h := math.Log2(float64(total)) - cLogC/float64(total)
	return float64(df) * math.Exp2(0.5*h)
}

func isRareIDF(df int, effDF float64, n int) bool {
	if df <= 0 {
		return false
	}
	if n < 20 {
		return isHighIDF(df, n)
	}
	return df*10 <= n && effDF*effDF <= float64(n)*(1+1e-12)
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

func joinNonEmptyFields(a, b, c string) string {
	var parts [3]string
	n := 0
	for _, s := range [3]string{a, b, c} {
		if s != "" {
			parts[n] = s
			n++
		}
	}
	return strings.Join(parts[:n], " ")
}

func matchesTriggerKeyDirectly(cleanQuery, triggerKey string) bool {
	return matchesEffectiveTriggerKey(cleanQuery, triggerKey, nil, nil)
}

func matchesEffectiveTriggerKey(cleanQuery, triggerKey string, feats []queryFeature, highIDF []bool) bool {
	okTok := func(lq, tok string) bool {
		if !containsNonGenericFilenameToken(lq, tok) {
			return false
		}
		for fi, f := range feats {
			if f.kind != qTokLexiconAlias && f.text == tok && !highIDF[fi] {
				return false
			}
		}
		return true
	}
	lq := strings.ToLower(cleanQuery)
	if okTok(lq, triggerKey) {
		return true
	}
	_, rest, ok := strings.Cut(triggerKey, ":")
	return ok && len(rest) >= 4 && okTok(lq, rest)
}

func containsNonGenericFilenameToken(hay, tok string) bool {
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
			if end < len(hay) && hay[end] == '.' {
				extEnd := end + 1
				for extEnd < len(hay) && isASCIIAlnumByte(hay[extEnd]) {
					extEnd++
				}
				if extEnd > end+1 && genericFileBasenames[tok+hay[end:extEnd]] && reCodeExt.MatchString(hay[end:extEnd]) {
					offset = start + 1
					continue
				}
			}
			return true
		}
		offset = start + 1
	}
}
