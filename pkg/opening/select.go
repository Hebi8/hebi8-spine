package opening

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

func fullRules(all []spine.SlotRule, visibleDomains []string, scope string, isWorker bool) ([]string, int, int, []spine.SlotRule) {
	var redlineLines []string
	var pendingRedlineLines []string
	var softRuleLines []string
	var lexiconParts []string
	var prefRules []spine.SlotRule
	for _, sr := range all {
		if !sr.Active || !slices.Contains(visibleDomains, sr.Domain) {
			continue
		}
		if !ruleAppliesToScope(sr.ScopeFilter, scope) {
			continue
		}
		switch sr.Category {
		case "redline", "intentional":
			line := formatRedlineLine(sr, isWorker)
			if sr.PendingVerify {
				// New unverified MCP redlines stay visible with [待核] but never crowd out confirmed redlines.
				pendingRedlineLines = append(pendingRedlineLines, line)
			} else {
				redlineLines = append(redlineLines, line)
			}
		case "lexicon":
			if !isWorker {
				lbl := sr.Statement
				if sr.PendingVerify {
					lbl += " [待核]"
				}
				if sr.PendingRetract {
					lbl += " [待核·拟撤回]"
				}
				if sr.PendingStatement != "" {
					lbl += " [待核·拟改: " + sr.PendingStatement + "]"
				}
				lexiconParts = append(lexiconParts, lbl)
			}
		case "preference":
			if !isWorker {
				prefRules = append(prefRules, sr)
			}
		}
	}
	slices.SortStableFunc(prefRules, comparePreferenceRules)
	for _, sr := range prefRules {
		softRuleLines = append(softRuleLines, formatPreferenceLine(sr))
	}
	protectedRules := len(redlineLines) + len(pendingRedlineLines)
	if len(lexiconParts) > 0 {
		protectedRules++
		softRuleLines = append([]string{"- [常用简称] " + strings.Join(lexiconParts, " | ") + "。"}, softRuleLines...)
	}
	if len(pendingRedlineLines) > 0 {
		softRuleLines = append(pendingRedlineLines, softRuleLines...)
	}

	return append(redlineLines, softRuleLines...), len(redlineLines), protectedRules, prefRules
}

func ruleAppliesToScope(scopeFilter, scope string) bool {
	if scopeFilter == "" || scopeFilter == "*" {
		return true
	}
	return config.MatchScopePattern(scopeFilter, scope)
}

func selectAndCleanMarks(all []spine.Mark, scope string, stackTokens []string, cleanQuery string, lexRules []spine.SlotRule, ranker Ranker, nowMs int64) ([]spine.Mark, int) {
	matched := spine.MatchingMarks(all, scope, stackTokens)
	if len(matched) == 0 {
		return nil, 0
	}
	scopeTokenSet := make(map[string]struct{})
	for _, tok := range spine.ScopeTokens(scope) {
		scopeTokenSet[strings.ToLower(tok)] = struct{}{}
	}

	var engMarks, toolMarks []spine.Mark
	for _, m := range matched {
		if isGenericToolMark(m, scopeTokenSet) {
			toolMarks = append(toolMarks, m)
		} else {
			engMarks = append(engMarks, m)
		}
	}

	if cleanQuery != "" && len(engMarks) > 1 {
		cands := make([]RankCandidate, len(engMarks))
		for i, m := range engMarks {
			cands[i] = RankCandidate{
				ID:         m.TriggerKey,
				Kind:       "mark",
				TriggerKey: m.TriggerKey,
				Title:      m.MatchTokens,
				Body:       m.Lesson,
				Timestamp:  m.LastHitAt,
			}
		}
		ranked := ranker.Rank(RankRequest{Query: cleanQuery, Scope: scope, Lexicon: lexRules, NowMs: nowMs}, cands)
		scoreByKey := make(map[string]RankedItem, len(ranked))
		for _, r := range ranked {
			scoreByKey[r.ID] = r
		}
		sort.SliceStable(engMarks, func(i, j int) bool {
			ri, rj := scoreByKey[engMarks[i].TriggerKey], scoreByKey[engMarks[j].TriggerKey]
			hi := ri.Score > lexicalMatchFloor
			hj := rj.Score > lexicalMatchFloor
			if hi != hj {
				return hi
			}
			if hi && ri.HighConfidenceHit != rj.HighConfidenceHit {
				return ri.HighConfidenceHit
			}
			if hi && ri.Score != rj.Score {
				return ri.Score > rj.Score
			}
			return false
		})
	}

	if len(toolMarks) > 1 {
		toolMarks = toolMarks[:1]
	}
	return append(engMarks, toolMarks...), len(engMarks)
}

func isGenericToolMark(m spine.Mark, scopeTokenSet map[string]struct{}) bool {
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(m.TriggerKey)), "tool:") {
		return false
	}
	for _, mt := range guard.ParseMatchTokens(m.MatchTokens) {
		if mt == "*" {
			continue
		}
		if _, ok := scopeTokenSet[mt]; ok {
			return false
		}
	}
	return true
}

func deduplicateNotesAgainstPreferences(notes []*spine.EventNote, renderedPrefs []spine.SlotRule) []*spine.EventNote {
	if len(notes) == 0 || len(renderedPrefs) == 0 {
		return notes
	}
	prefAnchors := make(map[string]struct{}, len(renderedPrefs))
	prefNormStmts := make([]string, 0, len(renderedPrefs))
	for _, sr := range renderedPrefs {
		if a := strings.TrimSpace(sr.AuthorityAnchor); a != "" {
			prefAnchors[a] = struct{}{}
		}
		if ns := normalizeDedupText(sr.Statement); ns != "" {
			prefNormStmts = append(prefNormStmts, ns)
		}
	}
	out := make([]*spine.EventNote, 0, len(notes))
	for _, n := range notes {
		if isNoteDuplicateOfPreference(*n, prefAnchors, prefNormStmts) {
			continue
		}
		out = append(out, n)
	}
	return out
}

func normalizeDedupText(s string) string {
	return strings.TrimRight(guard.NormalizeQuote(s), "。.!！?？;；")
}

func isNoteDuplicateOfPreference(n spine.EventNote, prefAnchors map[string]struct{}, prefNormStmts []string) bool {
	if a := strings.TrimSpace(n.AuthorityAnchor); a != "" {
		if _, ok := prefAnchors[a]; ok {
			return true
		}
	}
	nd := normalizeDedupText(n.Decision)
	if nd == "" {
		return false
	}
	ndRunes := utf8.RuneCountInString(nd)
	for _, stmt := range prefNormStmts {
		if nd == stmt {
			return true
		}
		if ndRunes >= 8 && strings.Contains(stmt, nd) {
			return true
		}
	}
	return false
}

func isConfirmedDecided(n *spine.EventNote) bool {
	return n.StatusTag == "decided" && !n.PendingVerify && !n.PendingRetract
}

func selectAndRankOpeningNotes(notes []*spine.EventNote, scope, cleanQuery string, lexRules []spine.SlotRule, ranker Ranker, isWorker bool, nowMs int64) (ordered []*spine.EventNote, l1 []*spine.EventNote) {
	if len(notes) == 0 {
		return nil, nil
	}
	l1Cap := interactiveL1NoteCap
	if isWorker {
		l1Cap = workerL1NoteCap
	}

	if scope == "workspace:general" {
		if cleanQuery == "" {
			return notes, nil
		}
		var eligible []*spine.EventNote
		for _, n := range notes {
			if isConfirmedDecided(n) {
				eligible = append(eligible, n)
			}
		}
		if len(eligible) == 0 {
			return notes, nil
		}
		cands := buildNoteRankCandidates(eligible)
		ranked := ranker.Rank(RankRequest{Query: cleanQuery, Scope: scope, Lexicon: lexRules, NowMs: nowMs}, cands)
		byID := make(map[string]*spine.EventNote, len(eligible))
		for _, n := range eligible {
			byID[n.ID] = n
		}
		var hcNotes []*spine.EventNote
		hcSet := make(map[string]struct{})
		for _, r := range ranked {
			if !r.HighConfidenceHit {
				continue
			}
			if n, ok := byID[r.ID]; ok {
				hcNotes = append(hcNotes, n)
				hcSet[n.ID] = struct{}{}
			}
		}
		if len(hcNotes) == 0 {
			return notes, nil
		}
		ordered = make([]*spine.EventNote, 0, len(notes))
		ordered = append(ordered, hcNotes...)
		for _, n := range notes {
			if _, ok := hcSet[n.ID]; !ok {
				ordered = append(ordered, n)
			}
		}
		return ordered, slices.Clone(hcNotes[:min(l1Cap, len(hcNotes))])
	}

	var newestDecidedAt int64
	hasConfirmedDecided := false
	decided := make([]*spine.EventNote, 0, len(notes))
	var pendingRetractAuth []*spine.EventNote
	for _, n := range notes {
		if isConfirmedDecided(n) {
			decided = append(decided, n)
			if !hasConfirmedDecided || n.OccurredAt > newestDecidedAt {
				newestDecidedAt = n.OccurredAt
				hasConfirmedDecided = true
			}
		} else if !isWorker && n.StatusTag == "decided" && !n.PendingVerify && n.PendingRetract {
			// Authoritative decided note annotated with an unverified MCP retract overlay:
			// keep separate from normal confirmed slots, but backfill unused L1 capacity so
			// unverified MCP ops cannot hide an authoritative decision before Stage 0.
			pendingRetractAuth = append(pendingRetractAuth, n)
		}
	}

	var inFlight []*spine.EventNote
	if !isWorker {
		for _, n := range notes {
			if n.StatusTag == "decided" || n.PendingRetract {
				continue
			}
			if nowMs-n.OccurredAt > recentInFlightWindowMs {
				continue
			}
			if hasConfirmedDecided && n.OccurredAt <= newestDecidedAt {
				continue
			}
			inFlight = append(inFlight, n)
		}
	}

	appendPendingRetractBackfill := func(l1Sel []*spine.EventNote) []*spine.EventNote {
		if len(l1Sel) >= l1Cap || len(pendingRetractAuth) == 0 {
			return l1Sel
		}
		need := min(l1Cap-len(l1Sel), len(pendingRetractAuth))
		return append(l1Sel, pendingRetractAuth[:need]...)
	}

	buildOrdered := func(l1Sel, decidedOrder []*spine.EventNote) ([]*spine.EventNote, []*spine.EventNote) {
		inOrdered := make(map[*spine.EventNote]struct{}, len(notes))
		out := make([]*spine.EventNote, 0, len(notes))
		for _, n := range l1Sel {
			out = append(out, n)
			inOrdered[n] = struct{}{}
		}
		for _, n := range decidedOrder {
			if _, ok := inOrdered[n]; !ok {
				out = append(out, n)
				inOrdered[n] = struct{}{}
			}
		}
		for _, n := range notes {
			if _, ok := inOrdered[n]; !ok {
				out = append(out, n)
				inOrdered[n] = struct{}{}
			}
		}
		return out, slices.Clone(l1Sel)
	}

	if cleanQuery == "" {
		l1Sel := make([]*spine.EventNote, 0, l1Cap)
		if len(inFlight) > 0 {
			decidedCap := min(len(decided), max(0, l1Cap-1))
			l1Sel = append(l1Sel, decided[:decidedCap]...)
			l1Sel = append(l1Sel, inFlight[0])
		} else {
			l1Sel = append(l1Sel, decided[:min(len(decided), l1Cap)]...)
		}
		l1Sel = appendPendingRetractBackfill(l1Sel)
		return buildOrdered(l1Sel, decided)
	}

	eligible := make([]*spine.EventNote, 0, len(decided)+len(inFlight))
	eligible = append(eligible, decided...)
	eligible = append(eligible, inFlight...)
	if len(eligible) == 0 {
		if len(pendingRetractAuth) == 0 {
			return notes, nil
		}
		return buildOrdered(appendPendingRetractBackfill(nil), nil)
	}

	cands := buildNoteRankCandidates(eligible)
	ranked := ranker.Rank(RankRequest{Query: cleanQuery, Scope: scope, Lexicon: lexRules, NowMs: nowMs}, cands)
	scoreByID := make(map[string]RankedItem, len(ranked))
	for _, r := range ranked {
		scoreByID[r.ID] = r
	}

	compareByQuery := func(a, b *spine.EventNote) bool {
		ri, rj := scoreByID[a.ID], scoreByID[b.ID]
		hi := ri.Score > lexicalMatchFloor
		hj := rj.Score > lexicalMatchFloor
		if hi != hj {
			return hi
		}
		if hi {
			if ri.HighConfidenceHit != rj.HighConfidenceHit {
				return ri.HighConfidenceHit
			}
			if ri.Score != rj.Score {
				return ri.Score > rj.Score
			}
			if a.OccurredAt != b.OccurredAt {
				return a.OccurredAt > b.OccurredAt
			}
			return a.ID < b.ID
		}
		return false
	}

	keepRecent := 2
	if isWorker {
		keepRecent = 1
	}
	pinnedCount := min(keepRecent, len(decided))
	pinned := decided[:pinnedCount]
	restDecided := slices.Clone(decided[pinnedCount:])
	sort.SliceStable(restDecided, func(i, j int) bool {
		return compareByQuery(restDecided[i], restDecided[j])
	})

	decidedOrder := make([]*spine.EventNote, 0, len(decided))
	decidedOrder = append(decidedOrder, pinned...)
	decidedOrder = append(decidedOrder, restDecided...)

	var bestInFlight *spine.EventNote
	if len(inFlight) > 0 {
		sortedInFlight := slices.Clone(inFlight)
		sort.SliceStable(sortedInFlight, func(i, j int) bool {
			return compareByQuery(sortedInFlight[i], sortedInFlight[j])
		})
		bestInFlight = sortedInFlight[0]
	}

	l1Sel := make([]*spine.EventNote, 0, l1Cap)
	l1Sel = append(l1Sel, pinned...)
	remSlots := l1Cap - len(l1Sel)
	if remSlots > 0 {
		if bestInFlight == nil {
			l1Sel = append(l1Sel, restDecided[:min(len(restDecided), remSlots)]...)
		} else if len(restDecided) < remSlots {
			l1Sel = append(l1Sel, restDecided...)
			l1Sel = append(l1Sel, bestInFlight)
		} else {
			worstKept := restDecided[remSlots-1]
			worstMatched := scoreByID[worstKept.ID].Score > lexicalMatchFloor
			if !worstMatched || compareByQuery(bestInFlight, worstKept) {
				l1Sel = append(l1Sel, restDecided[:remSlots-1]...)
				l1Sel = append(l1Sel, bestInFlight)
			} else {
				l1Sel = append(l1Sel, restDecided[:remSlots]...)
			}
		}
	}
	l1Sel = appendPendingRetractBackfill(l1Sel)

	return buildOrdered(l1Sel, decidedOrder)
}

func buildNoteRankCandidates(notes []*spine.EventNote) []RankCandidate {
	cands := make([]RankCandidate, len(notes))
	for i, n := range notes {
		cands[i] = RankCandidate{
			ID:        n.ID,
			Kind:      "note",
			Title:     n.Title,
			Body:      strings.Join([]string{n.Decision, n.TechWhy, n.Premise, n.PainSummary}, " "),
			Timestamp: n.OccurredAt,
			Scope:     n.Scope,
		}
	}
	return cands
}

func buildProposalLines(all []spine.Proposal, visibleDomains []string, scope string, lexMap map[string][]string, delta bool) []string {
	pending := selectOpeningProposals(all, visibleDomains, 0)
	if len(pending) == 0 {
		return nil
	}
	if !strings.HasPrefix(scope, "repo:") {
		if len(pending) > 2 {
			pending = pending[:2]
		}
		lines := make([]string, len(pending))
		for i, p := range pending {
			lines[i] = formatProposalLine(p, delta)
		}
		return lines
	}

	scopeMatchTerms := expandRepoProposalTokens(scope, lexMap)
	var matching []spine.Proposal
	var crossIDs []string
	for _, p := range pending {
		hay := strings.ToLower(strings.Join([]string{p.TargetKey, p.Summary, p.Reason, p.PayloadJSON}, " "))
		hit := false
		for _, tok := range scopeMatchTerms {
			if containsHyphenBoundedToken(hay, tok) {
				hit = true
				break
			}
		}
		if hit {
			matching = append(matching, p)
		} else {
			crossIDs = append(crossIDs, p.ID)
		}
	}
	if len(matching) > 2 {
		matching = matching[:2]
	}
	var lines []string
	for _, p := range matching {
		lines = append(lines, formatProposalLine(p, delta))
	}
	if len(crossIDs) > 0 {
		lines = append(lines, fmt.Sprintf("- 另有 %d 条跨场域待批提案 (%s)，闲时可调 h8s_recall 审阅。", len(crossIDs), strings.Join(crossIDs, ", ")))
	}
	return lines
}

func expandRepoProposalTokens(scope string, lexMap map[string][]string) []string {
	var out []string
	add := func(s string) {
		s = strings.ToLower(strings.TrimSpace(s))
		if s == "" || slices.Contains(out, s) {
			return
		}
		out = append(out, s)
	}
	base := spine.ScopeTokens(scope)
	if slug := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(scope)), "repo:"); slug != "" {
		base = append(base, slug)
	}
	for _, tok := range base {
		add(tok)
		for _, alias := range lexMap[strings.ToLower(tok)] {
			add(alias)
		}
	}
	return out
}

func selectOpeningTrunkNodes(all []spine.TrunkNode, visibleDomains []string, nowMs int64) []*spine.TrunkNode {
	recentL0Cutoff := nowMs - spine.OpeningTrunkWindowMs
	var out []*spine.TrunkNode
	for i := range all {
		tn := &all[i]
		if tn.Redacted || tn.SupersededBy != "" {
			continue
		}
		if !slices.Contains(visibleDomains, tn.Domain) {
			continue
		}
		if tn.Pinned {
			out = append(out, tn)
			continue
		}
		if tn.FoldedInto != "" {
			continue
		}
		if tn.Level > 0 || tn.OccurredAt >= recentL0Cutoff {
			out = append(out, tn)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].OccurredAt != out[j].OccurredAt {
			return out[i].OccurredAt < out[j].OccurredAt
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func selectOpeningThreads(all []spine.Thread, visibleDomains []string, limit int) []spine.Thread {
	var out []spine.Thread
	for _, th := range all {
		if th.Status != "open" || !slices.Contains(visibleDomains, th.Domain) {
			continue
		}
		out = append(out, th)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Heat != out[j].Heat {
			return out[i].Heat > out[j].Heat
		}
		return out[i].UpdatedAt > out[j].UpdatedAt
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func selectOpeningOpenWorks(all []spine.OpenWork, visibleDomains []string, scope string, staleCutoffMs int64) []spine.OpenWork {
	var out []spine.OpenWork
	for _, ow := range all {
		if ow.Status != "open" || !slices.Contains(visibleDomains, ow.Domain) {
			continue
		}
		if strings.HasPrefix(scope, "repo:") && ow.Scope != scope && ow.Scope != "*" {
			continue
		}
		out = append(out, ow)
	}
	// Fresh works first (newest -> oldest), stale (>72h) demoted after fresh works.
	sort.SliceStable(out, func(i, j int) bool {
		staleI := out[i].UpdatedAt < staleCutoffMs
		staleJ := out[j].UpdatedAt < staleCutoffMs
		if staleI != staleJ {
			return !staleI
		}
		if out[i].UpdatedAt != out[j].UpdatedAt {
			return out[i].UpdatedAt > out[j].UpdatedAt
		}
		return out[i].WorkKey < out[j].WorkKey
	})
	return out
}

func selectOpeningNotes(all []spine.EventNote, visibleDomains []string, scope string, isWorker bool) []*spine.EventNote {
	superseded := spine.SupersededNoteIDs(all)
	var out []*spine.EventNote
	for i := range all {
		n := &all[i]
		if n.Redacted || n.Retracted || superseded[n.ID] {
			continue
		}
		if !slices.Contains(visibleDomains, n.Domain) {
			continue
		}
		// Strictly scope-bound: workspace:general does NOT auto-dump notes from other scopes.
		if n.Scope != scope {
			continue
		}
		if isWorker && n.StatusTag != "decided" {
			continue
		}
		out = append(out, n)
	}
	repo := strings.HasPrefix(scope, "repo:")
	sort.SliceStable(out, func(i, j int) bool {
		if repo {
			a := isConfirmedDecided(out[i])
			b := isConfirmedDecided(out[j])
			if a != b {
				return a
			}
		}
		if out[i].OccurredAt != out[j].OccurredAt {
			return out[i].OccurredAt > out[j].OccurredAt
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func selectOpeningProposals(all []spine.Proposal, visibleDomains []string, limit int) []spine.Proposal {
	var out []spine.Proposal
	for _, p := range all {
		if p.Status != "pending" || !slices.Contains(visibleDomains, p.Domain) {
			continue
		}
		out = append(out, p)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt > out[j].CreatedAt
		}
		return out[i].ID < out[j].ID
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}
