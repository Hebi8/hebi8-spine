package opening

import (
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

const (
	interactiveL1NoteCap   = 5
	workerL1NoteCap        = 3
	interactiveRadarCap    = 60
	workerRadarCap         = 25
	radarDecisionRunes     = 28
	lexicalMatchFloor      = 0.30
	recentInFlightWindowMs = 72 * 3600 * 1000
)

// Options controls deterministic 3-section opening assembly (doc 03 §I).
type Options struct {
	Tier         string // "full" (default) | "static" | "delta"
	StaticSync   config.StaticSync
	Mode         string // "interactive" | "worker" | "off"
	Scope        string
	Domain       string
	Query        string // optional epoch intent query for relevance ranking
	Ranker       Ranker // optional ranker override (nil => DeterministicRanker{})
	StackTokens  []string
	MatchedFiles []string
	NodeName     string
	OnlineStatus string // e.g. "online" | "offline-cache" | "local"
	Now          time.Time
}

// Rendered is the deterministic output of Render for both XML and JSON consumers.
type Rendered struct {
	StaticSync      config.StaticSync `json:"-"` // local receipt for --mark-synced
	Profile         string            `json:"profile"`
	Mode            string            `json:"mode"`
	Scope           string            `json:"scope"`
	Domain          string            `json:"domain"`
	VisibleDomains  []string          `json:"visible_domains"`
	SnapshotRev     int64             `json:"snapshot_rev"`
	EstimatedTokens int               `json:"estimated_tokens"`
	XML             string            `json:"xml"`
	ShownIDs        []string          `json:"shown_ids,omitempty"`
	Sections        RenderedCounts    `json:"sections"`
}

// RenderedCounts summarizes included vs folded counts for observability and testing.
type RenderedCounts struct {
	TrunkIncluded      int `json:"trunk_included"`
	TrunkFolded        int `json:"trunk_folded"`
	ThreadsIncluded    int `json:"threads_included"`
	RedlinesIncluded   int `json:"redlines_included"`
	SoftRulesIncluded  int `json:"soft_rules_included"`
	MarksIncluded      int `json:"marks_included"`
	OpenWorksIncluded  int `json:"open_works_included"`
	OpenWorksCompact   int `json:"open_works_compact,omitempty"`
	NotesIncluded      int `json:"notes_included"`
	NotesRadarIncluded int `json:"notes_radar_included,omitempty"`
	NotesFolded        int `json:"notes_folded"`
	ProposalsIncluded  int `json:"proposals_included"`
}

// Render deterministically assembles <spine_context profile="..." mode="...">...</spine_context>
// enforcing domain visibility isolation, non-negotiable redline+intentional preservation,
// Macro Arc floor protection, marks signal cleaning, L1 Full + L2 Intuition Radar notes,
// and whole-item folding without mid-sentence truncation.
func Render(cfg *config.Config, st *spine.State, opts Options) Rendered {
	if opts.Now.IsZero() {
		opts.Now = time.Now()
	}
	if opts.Mode == "" {
		opts.Mode = "interactive"
	}
	if opts.Scope == "" {
		opts.Scope = "workspace:general"
	}
	visibleDomains := cfg.VisibleDomains(opts.Scope)
	if opts.StaticSync.Rev <= 0 || opts.StaticSync.Scope != opts.Scope ||
		!slices.Equal(opts.StaticSync.VisibleDomains, domainSet(visibleDomains)) {
		opts.StaticSync = config.StaticSync{}
	} else if opts.Tier == "" {
		opts.Tier = TierDelta
	}
	isWorker := opts.Mode == "worker"
	delta := opts.Tier == TierDelta
	core := coreSections(cfg, st, opts)
	if opts.Tier == TierStatic {
		return renderStatic(cfg, st, opts, visibleDomains, core)
	}
	if opts.NodeName == "" {
		opts.NodeName = cfg.NodeName
		if opts.NodeName == "" {
			opts.NodeName = "local"
		}
	}
	if opts.OnlineStatus == "" {
		if cfg.Topology == config.TopologyLocal {
			opts.OnlineStatus = "local"
		} else {
			opts.OnlineStatus = "offline-cache"
		}
	}

	isCraft := cfg.Profile == config.ProfileCraft
	nowMs := opts.Now.UnixMilli()
	loc := cfg.Location()

	totalBudget := cfg.Budgets.CompanionTotal
	if isWorker {
		totalBudget = cfg.Budgets.WorkerTotal
	} else if isCraft {
		totalBudget = cfg.Budgets.CraftTotal
	}
	sec1Budget := cfg.Budgets.Section1Max
	sec2Budget := cfg.Budgets.Section2Max
	sec3Budget := cfg.Budgets.Section3Max

	ranker := opts.Ranker
	if ranker == nil {
		ranker = DeterministicRanker{}
	}
	cleanQuery := CleanIntentText(opts.Query)

	var lexRules []spine.SlotRule
	for _, sr := range st.SlotRules {
		if sr.Active && sr.Category == "lexicon" && slices.Contains(visibleDomains, sr.Domain) {
			lexRules = append(lexRules, sr)
		}
	}
	lexMap := buildOpeningLexiconMap(lexRules)

	// ------------------------------------------------------------------------
	// Collect candidate items for all 3 sections strictly filtered by visibleDomains.
	// ------------------------------------------------------------------------

	// Section 1 items (skipped entirely in worker mode).
	var trunkNodes []*spine.TrunkNode
	var trunkLines []string
	var threadLines []string

	if !isWorker {
		if cfg.EnableTrunk {
			trunkNodes = selectOpeningTrunkNodes(st.TrunkNodes, visibleDomains, nowMs)
			trunkLines = make([]string, len(trunkNodes))
			for i, tn := range trunkNodes {
				trunkLines[i] = formatTrunkLine(*tn, isCraft)
			}
		}
		if cfg.EnableSelfIteration && !isCraft {
			threads := selectOpeningThreads(st.Threads, visibleDomains, 3)
			for _, th := range threads {
				threadLines = append(threadLines, formatThreadLine(th))
			}
		}
	}

	// Section 2 items.
	ruleHeading := "[红线与刻意保留 · slot_rules (永不裁剪)]"
	var ruleLines []string
	var redlines, protectedRules int
	var renderedPrefs []spine.SlotRule
	if delta {
		ruleHeading = "[规则变更 · rules_delta]"
		ruleLines, redlines, protectedRules, renderedPrefs = deltaRules(st.SlotRules, visibleDomains, opts)
	} else {
		if isWorker {
			ruleHeading = "[红线与刻意保留 · 永不裁剪]"
		}
		ruleLines, redlines, protectedRules, renderedPrefs = fullRules(st.SlotRules, visibleDomains, opts.Scope, isWorker)
	}

	var orderedMarks []spine.Mark
	var markLines []string
	var markKeys []string
	engMarkCount := 0
	if cfg.EnableMarks {
		orderedMarks, engMarkCount = selectAndCleanMarks(st.Marks, opts.Scope, opts.StackTokens, cleanQuery, lexRules, ranker, nowMs)
		markLines = make([]string, len(orderedMarks))
		markKeys = make([]string, len(orderedMarks))
		for i, m := range orderedMarks {
			markLines[i] = formatMarkLine(m, isWorker)
			if m.TriggerKey != "" {
				markKeys[i] = "mark:" + m.TriggerKey
			}
		}
	}

	var workLines []string
	staleCutoffMs := nowMs - int64(cfg.Quotas.OpenWorkStaleHours)*3600000
	if cfg.Quotas.OpenWorkStaleHours <= 0 {
		staleCutoffMs = nowMs - 72*3600000
	}
	works := selectOpeningOpenWorks(st.OpenWorks, visibleDomains, opts.Scope, staleCutoffMs)
	for _, ow := range works {
		workLines = append(workLines, formatOpenWorkLine(ow, nowMs, staleCutoffMs, isWorker))
	}

	rawNotes := selectOpeningNotes(st.EventNotes, visibleDomains, opts.Scope, isWorker)
	notes := deduplicateNotesAgainstPreferences(rawNotes, renderedPrefs)
	notes, l1Notes := selectAndRankOpeningNotes(notes, opts.Scope, cleanQuery, lexRules, ranker, isWorker, nowMs)

	noteLines := make([]string, len(l1Notes))
	noteKeys := make([]string, len(l1Notes))
	for i, n := range l1Notes {
		noteLines[i] = formatNoteLine(i+1, *n)
		noteKeys[i] = n.ID
	}

	// Section 3 items.
	var proposalLines []string
	if !isWorker {
		proposalLines = buildProposalLines(st.Proposals, visibleDomains, opts.Scope, lexMap, delta)
	}

	coordBlock := formatCoordSection(cfg, opts, st.Rev, loc, isWorker, isCraft)

	if delta {
		for _, lines := range [][]string{trunkLines, threadLines, markLines, workLines, noteLines, proposalLines} {
			for i, line := range lines {
				lines[i] = withoutProvenance(line)
			}
		}
		coordBlock = withoutProvenance(coordBlock)
	}
	coreText := strings.Join(core, "\n\n")
	coreCost := guard.MeasureTokens(coreText)
	coordCost := guard.MeasureTokens(coordBlock)
	trunk := measureBlock(trunkHeading(visibleDomains, cfg.Domains, isCraft), trunkLines, nil)
	threads := measureBlock("[未解挂念 · threads]", threadLines, nil)
	rules := measureBlock(ruleHeading, ruleLines, nil)
	marks := measureBlock(marksHeading(opts.MatchedFiles, isWorker), markLines, markKeys)
	worksBlock := measureBlock(openWorksHeading(visibleDomains, cfg.Domains, isWorker, isCraft), workLines, nil)
	// Measure the variable-width heading with an empty count. Only its ASCII digits change.
	noteHeading := func(count string) string {
		return notesHeading(opts.Scope, visibleDomains, cfg.Domains, count, isWorker, isCraft)
	}
	noteBlock := measureBlock(noteHeading(""), noteLines, noteKeys)
	radarBlock := measureBlock(radarHeading(isWorker), nil, nil)
	countInHeading := !isWorker && !isCraft && len(visibleDomains) < len(cfg.Domains)
	proposals := measureBlock("[待确认自迭代提案 · proposals]", proposalLines, nil)

	const trunkNotice = "- … 另有 %s 条早期主干已折叠，需要时调 h8s_recall"
	const noteNotice = "… 另有 %s 条本场域早期便签，需要时调 h8s_recall"
	trunkNoticeCost := guard.MeasureTokens(fmt.Sprintf(trunkNotice, "") + "\n")
	noteNoticeCost := guard.MeasureTokens(fmt.Sprintf(noteNotice, "") + "\n")

	totalScopeNotes := len(notes)
	trunkFolded := 0
	notesFolded := totalScopeNotes - len(noteBlock.lines)

	sec1Cost := func() guard.TokenUnits {
		cost := trunk.units
		if len(trunk.lines) > 0 && trunkFolded > 0 {
			cost += trunkNoticeCost + digitUnits(trunkFolded)
		}
		return joinedUnits(coreCost, cost, threads.units)
	}
	sec2Cost := func() guard.TokenUnits {
		nCost := noteBlock.units
		if n := len(noteBlock.lines); n > 0 && countInHeading {
			nCost += digitUnits(n)
		}
		rCost := radarBlock.units
		if notesFolded > 0 {
			notice := noteNoticeCost + digitUnits(notesFolded)
			if len(radarBlock.lines) > 0 {
				rCost += notice
			} else if len(noteBlock.lines) > 0 {
				nCost += notice
			}
		}
		return joinedUnits(rules.units, marks.units, worksBlock.units, nCost, rCost)
	}
	sec3Cost := func() guard.TokenUnits { return joinedUnits(proposals.units, coordCost) }

	// Section 1 Macro Arc Floor trimming:
	// Protect up to 2 open threads, newest 1 L2 month fold, and newest 2 L1 week folds
	// while folding oldest unprotected L0 daily nodes first. Under extreme pressure,
	// gracefully shed remaining threads -> L1 folds -> L2 folds -> pinned/last L0.
	dropTrunkAt := func(idx int) bool {
		if !trunk.dropAt(idx) {
			return false
		}
		trunkNodes = slices.Delete(trunkNodes, idx, idx+1)
		trunkFolded++
		return true
	}
	trim1 := func() bool {
		// 1. Drop oldest unprotected L0 daily node, keeping the newest L0 until final shedding.
		unprotectedL0Count := 0
		firstUnprotectedL0 := -1
		for i, tn := range trunkNodes {
			if tn.Level == 0 && !tn.Pinned {
				if firstUnprotectedL0 < 0 {
					firstUnprotectedL0 = i
				}
				unprotectedL0Count++
			}
		}
		if unprotectedL0Count > 1 {
			return dropTrunkAt(firstUnprotectedL0)
		}
		// 2. Drop excess threads above the 2-thread floor.
		if len(threads.lines) > 2 {
			return threads.dropLast()
		}
		// 3. Drop oldest excess L1 folds above the newest 2 L1 floor.
		l1Count, firstUnprotectedL1 := 0, -1
		for i, tn := range trunkNodes {
			if tn.Level == 1 {
				l1Count++
				if !tn.Pinned && firstUnprotectedL1 < 0 {
					firstUnprotectedL1 = i
				}
			}
		}
		if l1Count > 2 && firstUnprotectedL1 >= 0 {
			return dropTrunkAt(firstUnprotectedL1)
		}
		// 4. Drop oldest excess L2 folds above the newest 1 L2 floor.
		l2Count, firstUnprotectedL2 := 0, -1
		for i, tn := range trunkNodes {
			if tn.Level == 2 {
				l2Count++
				if !tn.Pinned && firstUnprotectedL2 < 0 {
					firstUnprotectedL2 = i
				}
			}
		}
		if l2Count > 1 && firstUnprotectedL2 >= 0 {
			return dropTrunkAt(firstUnprotectedL2)
		}
		// 5. Extreme tight budget: shed remaining threads.
		if threads.dropLast() {
			return true
		}
		// 6. Shed protected L1 folds (oldest first).
		if firstUnprotectedL1 >= 0 {
			return dropTrunkAt(firstUnprotectedL1)
		}
		// 7. Shed protected L2 folds (oldest first).
		if firstUnprotectedL2 >= 0 {
			return dropTrunkAt(firstUnprotectedL2)
		}
		// 8. Finally shed pinned nodes and the last remaining L0 node (oldest first).
		if len(trunk.lines) > 0 {
			return dropTrunkAt(0)
		}
		return false
	}

	prefFloor := protectedRules
	if !delta && !isWorker {
		prefFloor = min(len(rules.lines), protectedRules+2)
	}
	markFloor := min(2, engMarkCount)
	noteFloor := 0
	if opts.Scope != "workspace:general" {
		decidedInL1 := 0
		for _, n := range l1Notes {
			if isConfirmedDecided(n) {
				decidedInL1++
			}
		}
		if decidedInL1 > 0 {
			noteFloor = min(2, decidedInL1)
		} else {
			noteFloor = min(1, len(noteBlock.lines))
		}
	}

	// Keep the two newest active handoffs addressable. Start with complete
	// lines and only measure the compact alternatives under actual pressure.
	var previews []workPreview
	if !delta && !isWorker {
		for _, w := range works[:min(2, len(works))] {
			if w.UpdatedAt < staleCutoffMs {
				break
			}
			previews = append(previews, workPreview{work: w})
		}
	}
	reduceWork := func() bool {
		if len(worksBlock.lines) > len(previews) {
			return worksBlock.dropLast()
		}
		for i := len(worksBlock.lines) - 1; i >= 0; i-- {
			if previews[i].compact(&worksBlock, i, nowMs) {
				return true
			}
		}
		return false
	}
	trim2 := func() bool {
		// New unsynced preferences in delta tier yield first; never drop an edit
		// or withdrawal of a rule already present in the host's global instructions.
		if delta && len(rules.lines) > protectedRules {
			return rules.dropLast()
		}
		// In workspace:general, catch-all notes yield before marks, preferences, and open_works.
		if opts.Scope == "workspace:general" && len(noteBlock.lines) > noteFloor {
			noteBlock.dropLast()
			notesFolded = totalScopeNotes - len(noteBlock.lines) - len(radarBlock.lines)
			return true
		}
		// Shed excess marks (generic tool:* marks sit at the tail after engineering marks).
		if len(marks.lines) > markFloor {
			return marks.dropLast()
		}
		// In scoped workspaces, tail global preferences yield ahead of scope-matched L1 notes.
		if len(rules.lines) > prefFloor {
			return rules.dropLast()
		}
		if len(noteBlock.lines) > noteFloor {
			noteBlock.dropLast()
			notesFolded = totalScopeNotes - len(noteBlock.lines) - len(radarBlock.lines)
			return true
		}
		if reduceWork() {
			return true
		}
		// When all bulky lines are compact, prefer keeping one of each block over losing
		// the last work key, engineering mark, or top preference.
		if len(worksBlock.lines) > 1 {
			return worksBlock.dropLast()
		}
		if len(worksBlock.lines) > 0 && len(rules.lines) > protectedRules+1 {
			return rules.dropLast()
		}
		if len(noteBlock.lines) > 1 {
			noteBlock.dropLast()
			notesFolded = totalScopeNotes - len(noteBlock.lines) - len(radarBlock.lines)
			return true
		}
		if len(marks.lines) > 1 {
			return marks.dropLast()
		}
		if len(worksBlock.lines) > 0 && len(rules.lines) > protectedRules && marks.dropLast() {
			return true
		}
		if len(rules.lines) > protectedRules {
			return rules.dropLast()
		}
		if worksBlock.dropLast() {
			return true
		}
		if noteBlock.dropLast() {
			notesFolded = totalScopeNotes - len(noteBlock.lines) - len(radarBlock.lines)
			return true
		}
		return marks.dropLast() ||
			(!delta && len(rules.lines) > redlines && rules.dropLast())
	}
	for sec1Cost().Tokens() > sec1Budget && trim1() {
	}
	for sec2Cost().Tokens() > sec2Budget && trim2() {
	}
	for sec3Cost().Tokens() > sec3Budget && proposals.dropLast() {
	}

	openTag := fmt.Sprintf("<spine_context profile=%q mode=%q>\n", cfg.Profile, opts.Mode)
	const closeTag = "\n</spine_context>"
	envelopeCost := guard.MeasureTokens(openTag) + guard.MeasureTokens(closeTag)
	totalCost := func() int {
		return (envelopeCost + joinedUnits(sec1Cost(), sec2Cost(), sec3Cost())).Tokens()
	}
	for totalCost() > totalBudget {
		// The total cap also includes the envelope. Give up older trunk
		// history before sacrificing a compact handoff or the current lens.
		atLensFloor := len(rules.lines) <= prefFloor && len(worksBlock.lines) <= len(previews) &&
			len(noteBlock.lines) <= noteFloor && len(marks.lines) <= markFloor
		if !isWorker && !delta && atLensFloor {
			if reduceWork() || (len(threads.lines) > 0 || len(trunk.lines) > 1) && trim1() {
				continue
			}
		}
		if !trim2() && !proposals.dropLast() && !trim1() {
			break
		}
	}

	// Reclaim headroom freed when oversized notes or handoffs were evicted after soft rules,
	// strictly advancing monotonic cursors in keep-priority order.
	fitsSec2AndTotal := func() bool {
		return sec2Cost().Tokens() <= sec2Budget && totalCost() <= totalBudget
	}
	if !delta {
		rules.backfillUpTo(protectedRules, fitsSec2AndTotal)
	}
	marks.backfillUpTo(markFloor, fitsSec2AndTotal)
	compactCount := 0
	if !delta {
		rules.backfillUpTo(prefFloor, fitsSec2AndTotal)
		worksBlock.backfillUpTo(len(previews), fitsSec2AndTotal)
		for _, preview := range previews {
			if preview.restore(&worksBlock, fitsSec2AndTotal) {
				compactCount++
			}
		}
	}
	worksBlock.backfillUpTo(len(worksBlock.origLines), fitsSec2AndTotal)

	// Pack L2 Intuition Radar for remaining decided notes not shown in L1 Full-Text.
	if opts.Scope != "workspace:general" && opts.Tier != TierStatic {
		l1IncludedSet := make(map[*spine.EventNote]struct{}, len(noteBlock.lines))
		for _, n := range l1Notes[:len(noteBlock.lines)] {
			l1IncludedSet[n] = struct{}{}
		}
		radarCap := interactiveRadarCap
		if isWorker {
			radarCap = workerRadarCap
		}
		radarCandidates := make([]string, 0, min(radarCap, len(notes)))
		for _, n := range notes {
			if !isConfirmedDecided(n) {
				continue
			}
			if _, inL1 := l1IncludedSet[n]; inL1 {
				continue
			}
			line := formatRadarLine(*n)
			if delta {
				line = withoutProvenance(line)
			}
			radarCandidates = append(radarCandidates, line)
			if len(radarCandidates) >= radarCap {
				break
			}
		}
		if len(radarCandidates) > 0 {
			scopedPrefs := 0
			for _, sr := range renderedPrefs {
				if sf := strings.TrimSpace(sr.ScopeFilter); sf != "" && sf != "*" {
					scopedPrefs++
				}
			}
			radarRuleFloor := min(len(rules.lines), max(prefFloor, protectedRules+scopedPrefs+2))
			for !delta && !isWorker && len(rules.lines) > radarRuleFloor {
				rules.dropLast()
			}
			radarMarkFloor := max(markFloor, 2)
			for min(sec2Budget-sec2Cost().Tokens(), totalBudget-totalCost()) < 320 && len(marks.lines) > radarMarkFloor {
				marks.dropLast()
			}
		}
		for _, line := range radarCandidates {
			prevUnits := radarBlock.units
			prevFolded := notesFolded
			cost := guard.MeasureTokens(line) + 1
			if len(radarBlock.lines) == 0 {
				radarBlock.units = radarBlock.headingCost + cost
			} else {
				radarBlock.units += cost
			}
			radarBlock.lines = append(radarBlock.lines, line)
			radarBlock.costs = append(radarBlock.costs, cost)
			notesFolded = totalScopeNotes - len(noteBlock.lines) - len(radarBlock.lines)
			if !fitsSec2AndTotal() {
				radarBlock.lines = radarBlock.lines[:len(radarBlock.lines)-1]
				radarBlock.costs = radarBlock.costs[:len(radarBlock.costs)-1]
				radarBlock.units = prevUnits
				notesFolded = prevFolded
				break
			}
		}
	}

	marks.backfillUpTo(len(marks.origLines), fitsSec2AndTotal)
	rules.backfillUpTo(len(rules.origLines), fitsSec2AndTotal)

	// Collect shown IDs for mid-epoch volatile-tail deduplication (included marks + L1 full notes).
	var shownIDs []string
	for _, k := range marks.keys {
		if k != "" {
			shownIDs = append(shownIDs, k)
		}
	}
	for _, k := range noteBlock.keys {
		if k != "" {
			shownIDs = append(shownIDs, k)
		}
	}

	// Assemble only once, after all section and total budgets are settled.
	var blocks []string
	if coreText != "" {
		blocks = append(blocks, coreText)
	}
	if len(trunk.lines) > 0 && trunkFolded > 0 {
		trunk.heading += "\n" + fmt.Sprintf(trunkNotice, strconv.Itoa(trunkFolded))
	}
	if len(noteBlock.lines) > 0 && countInHeading {
		noteBlock.heading = noteHeading(strconv.Itoa(len(noteBlock.lines)))
	}
	for _, block := range []*lineBlock{&trunk, &threads, &rules, &marks, &worksBlock, &noteBlock, &radarBlock, &proposals} {
		if len(block.lines) == 0 {
			continue
		}
		text := block.heading + "\n" + strings.Join(block.lines, "\n")
		if notesFolded > 0 {
			if block == &radarBlock || (block == &noteBlock && len(radarBlock.lines) == 0) {
				text += "\n" + fmt.Sprintf(noteNotice, strconv.Itoa(notesFolded))
			}
		}
		blocks = append(blocks, text)
	}
	blocks = append(blocks, coordBlock)
	xmlOut := openTag + strings.Join(blocks, "\n\n") + closeTag
	return Rendered{
		Profile:         cfg.Profile,
		Mode:            opts.Mode,
		Scope:           opts.Scope,
		Domain:          opts.Domain,
		VisibleDomains:  visibleDomains,
		SnapshotRev:     st.Rev,
		EstimatedTokens: totalCost(),
		XML:             xmlOut,
		ShownIDs:        shownIDs,
		Sections: RenderedCounts{
			TrunkIncluded:      len(trunk.lines),
			TrunkFolded:        trunkFolded,
			ThreadsIncluded:    len(threads.lines),
			RedlinesIncluded:   redlines,
			SoftRulesIncluded:  len(rules.lines) - redlines,
			MarksIncluded:      len(marks.lines),
			OpenWorksIncluded:  len(worksBlock.lines),
			OpenWorksCompact:   compactCount,
			NotesIncluded:      len(noteBlock.lines),
			NotesRadarIncluded: len(radarBlock.lines),
			NotesFolded:        notesFolded,
			ProposalsIncluded:  len(proposals.lines),
		},
	}
}

// Each line owns its preceding newline. Removing the last line also removes the heading.
type lineBlock struct {
	heading     string
	headingCost guard.TokenUnits
	lines       []string
	costs       []guard.TokenUnits
	keys        []string
	origLines   []string
	origCosts   []guard.TokenUnits
	origKeys    []string
	cursor      int
	units       guard.TokenUnits
}

func measureBlock(heading string, lines, keys []string) lineBlock {
	hc := guard.MeasureTokens(heading)
	origLines := slices.Clone(lines)
	origKeys := slices.Clone(keys)
	if len(origKeys) < len(origLines) {
		origKeys = make([]string, len(origLines))
		copy(origKeys, keys)
	}
	origCosts := make([]guard.TokenUnits, len(lines))
	var units guard.TokenUnits
	if len(lines) > 0 {
		units = hc
	}
	for i, line := range lines {
		origCosts[i] = guard.MeasureTokens(line) + 1
		units += origCosts[i]
	}
	return lineBlock{
		heading:     heading,
		headingCost: hc,
		lines:       slices.Clone(origLines),
		costs:       slices.Clone(origCosts),
		keys:        slices.Clone(origKeys),
		origLines:   origLines,
		origCosts:   origCosts,
		origKeys:    origKeys,
		cursor:      len(origLines),
		units:       units,
	}
}

func (b *lineBlock) dropLast() bool {
	n := len(b.lines)
	if n == 0 {
		return false
	}
	b.units -= b.costs[n-1]
	b.lines = b.lines[:n-1]
	b.costs = b.costs[:n-1]
	b.keys = b.keys[:n-1]
	b.cursor = n - 1
	if n == 1 {
		b.units = 0
	}
	return true
}

func (b *lineBlock) dropAt(idx int) bool {
	if idx < 0 || idx >= len(b.lines) {
		return false
	}
	b.units -= b.costs[idx]
	b.lines = slices.Delete(b.lines, idx, idx+1)
	b.costs = slices.Delete(b.costs, idx, idx+1)
	b.keys = slices.Delete(b.keys, idx, idx+1)
	if len(b.lines) == 0 {
		b.units = 0
	}
	return true
}

func (b *lineBlock) backfillUpTo(limit int, fits func() bool) {
	if limit > len(b.origLines) {
		limit = len(b.origLines)
	}
	for b.cursor < limit {
		i := b.cursor
		b.cursor++
		prevUnits := b.units
		if len(b.lines) == 0 {
			b.units = b.headingCost + b.origCosts[i]
		} else {
			b.units += b.origCosts[i]
		}
		b.lines = append(b.lines, b.origLines[i])
		b.costs = append(b.costs, b.origCosts[i])
		b.keys = append(b.keys, b.origKeys[i])
		if !fits() {
			b.lines = b.lines[:len(b.lines)-1]
			b.costs = b.costs[:len(b.costs)-1]
			b.keys = b.keys[:len(b.keys)-1]
			b.units = prevUnits
		}
	}
}

func digitUnits(n int) guard.TokenUnits {
	return guard.TokenUnits(len(strconv.Itoa(n)))
}

// Nonempty blocks and sections are both separated by a blank line.
func joinedUnits(parts ...guard.TokenUnits) guard.TokenUnits {
	var total guard.TokenUnits
	for _, cost := range parts {
		if cost == 0 {
			continue
		}
		if total > 0 {
			total += 2
		}
		total += cost
	}
	return total
}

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

func formatTrunkLine(tn spine.TrunkNode, isCraft bool) string {
	var meta []string
	switch tn.Level {
	case 2:
		label := tn.DayLocal
		if len(label) >= 7 {
			label = label[:7]
		}
		meta = append(meta, label+" 月折")
	case 1:
		meta = append(meta, tn.DayLocal+" 周折")
	default:
		meta = append(meta, tn.DayLocal)
	}
	if !isCraft {
		meta = append(meta, tn.Domain)
	}
	meta = append(meta, "id="+tn.ID)
	if tn.Level > 0 && len(tn.CoveredIDs) > 0 {
		meta = append(meta, fmt.Sprintf("盖 %d 节点", len(tn.CoveredIDs)))
	}
	if tn.Pinned {
		meta = append(meta, "置顶")
	}
	return fmt.Sprintf("- [%s] %s。", strings.Join(meta, " · "), strings.TrimRight(tn.SummaryText, "。."))
}

func formatThreadLine(th spine.Thread) string {
	return fmt.Sprintf("- [%s · %s] 好奇：%s｜预期：%s｜认错条件：%s。",
		th.ID, th.Domain, th.Curiosity, th.Expectation, th.FalsifyIf)
}

func formatRedlineLine(sr spine.SlotRule, isWorker bool) string {
	tag := ""
	if !isWorker {
		switch sr.Category {
		case "redline":
			tag = "[红线] "
		case "intentional":
			tag = "[刻意保留 · 勿提醒] "
		}
	}
	pending := formatRulePendingSuffix(sr)
	slot := ""
	if strings.TrimSpace(sr.SlotKey) != "" {
		slot = " [slot:" + sr.SlotKey + "]"
	}
	return fmt.Sprintf("- %s%s%s%s。", tag, strings.TrimRight(sr.Statement, "。."), pending, slot)
}

func formatPreferenceLine(sr spine.SlotRule) string {
	pending := formatRulePendingSuffix(sr)
	slot := ""
	if strings.TrimSpace(sr.SlotKey) != "" {
		slot = " [slot:" + sr.SlotKey + "]"
	}
	return fmt.Sprintf("- [偏好] %s%s%s。", strings.TrimRight(sr.Statement, "。."), pending, slot)
}

func formatRulePendingSuffix(sr spine.SlotRule) string {
	var tags []string
	if sr.PendingVerify {
		tags = append(tags, "[待核]")
	}
	if sr.PendingStatement != "" {
		tags = append(tags, "[待核·拟改: "+strings.TrimRight(sr.PendingStatement, "。.")+"]")
	}
	if sr.PendingRetract {
		tags = append(tags, "[待核·拟撤回]")
	}
	if len(tags) == 0 {
		return ""
	}
	return " " + strings.Join(tags, " ")
}

func formatMarkLine(m spine.Mark, isWorker bool) string {
	if isWorker {
		return fmt.Sprintf("- [警惕 %.2f · %s] %s。", m.EffectiveW, m.TriggerKey, strings.TrimRight(m.Lesson, "。."))
	}
	return fmt.Sprintf("- [警惕 %.2f · 命中 %d 次 · %s] %s。", m.EffectiveW, m.HitCount, m.TriggerKey, strings.TrimRight(m.Lesson, "。."))
}

// A full-tier work index is a complete, recallable address. It never
// contains a clipped summary, next step, or verbose inline provenance anchor.
type workPreview struct {
	work        spine.OpenWork
	full, short string
	fullCost    guard.TokenUnits
}

func (p *workPreview) compact(block *lineBlock, i int, nowMs int64) bool {
	if p.short != "" {
		return false
	}
	w := p.work
	p.short = fmt.Sprintf("- [%s · %s · %s]", w.WorkKey, w.Domain, formatRelativeAge(nowMs-w.UpdatedAt))
	cost := guard.MeasureTokens(p.short) + 1
	if cost >= block.costs[i] {
		return false
	}
	p.full, p.fullCost = block.lines[i], block.costs[i]
	block.units += cost - p.fullCost
	block.lines[i], block.costs[i] = p.short, cost
	// Backfill should retry the affordable address even if the original line
	// did not fit. Full text is restored in order once all priorities are known.
	block.origLines[i], block.origCosts[i] = p.short, cost
	return true
}

func (p workPreview) restore(block *lineBlock, fits func() bool) bool {
	if p.full == "" {
		return false
	}
	i := slices.Index(block.lines, p.short)
	if i < 0 {
		return false
	}
	extra := p.fullCost - block.costs[i]
	block.units += extra
	if !fits() {
		block.units -= extra
		return true
	}
	block.lines[i], block.costs[i] = p.full, p.fullCost
	return false
}

func formatOpenWorkLine(ow spine.OpenWork, nowMs, staleCutoffMs int64, isWorker bool) string {
	age := formatRelativeAge(nowMs - ow.UpdatedAt)
	staleTag := ""
	if ow.UpdatedAt < staleCutoffMs {
		staleTag = " [陈旧 >72h]"
	}
	next := ""
	if strings.TrimSpace(ow.NextStep) != "" {
		next = "｜下一步：" + ow.NextStep
	}
	if isWorker {
		return fmt.Sprintf("- [%s]%s %s%s。", ow.WorkKey, staleTag, ow.Summary, next)
	}
	return fmt.Sprintf("- [%s @ %s · %s · %s]%s %s%s。",
		ow.WorkKey, ow.NodeID, ow.Domain, age, staleTag, ow.Summary, next)
}

func formatNoteLine(idx int, n spine.EventNote) string {
	var tags []string
	if n.DayLocal != "" {
		tags = append(tags, n.DayLocal)
	}
	tags = append(tags, n.StatusTag)
	if n.ID != "" {
		tags = append(tags, "id="+n.ID)
	}
	if n.SupersedesID != "" {
		tags = append(tags, "取代旧卡 "+n.SupersedesID)
	}
	if n.PendingVerify {
		tags = append(tags, "待核")
	}
	if n.PendingRetract {
		tags = append(tags, "待核·拟撤回")
	}
	var parts []string
	if n.Title != "" && n.Title != n.Decision {
		parts = append(parts, n.Title+"："+n.Decision)
	} else {
		parts = append(parts, n.Decision)
	}
	if strings.TrimSpace(n.Premise) != "" {
		parts = append(parts, "前提："+n.Premise)
	}
	return fmt.Sprintf("%d. [%s] %s", idx, strings.Join(tags, " · "), strings.Join(parts, "｜"))
}

func formatRadarLine(n spine.EventNote) string {
	summary := collapseWhitespace(strings.TrimRight(strings.TrimSpace(n.Title), "。."))
	if summary == "" {
		summary = collapseWhitespace(strings.TrimRight(strings.TrimSpace(n.Decision), "。."))
		if utf8.RuneCountInString(summary) > radarDecisionRunes {
			summary = truncateRunes(summary, radarDecisionRunes) + "…"
		}
	}
	return fmt.Sprintf("- %s: %s", n.ID, summary)
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func formatProposalLine(p spine.Proposal, delta bool) string {
	pending := ""
	if p.PendingVerify {
		pending = " [待核]"
	}
	if delta {
		return fmt.Sprintf("- [%s · %s · %s]%s %s", p.ID, p.Domain, p.Kind, pending, p.Summary)
	}
	return fmt.Sprintf("- [%s · %s · %s · expected_created_at=%d]%s %s。（答复同意或驳回即可通过 h8s_record 处理）",
		p.ID, p.Domain, p.Kind, p.CreatedAt, pending, strings.TrimRight(p.Summary, "。."))
}

func formatCoordSection(cfg *config.Config, opts Options, rev int64, loc *time.Location, isWorker, isCraft bool) string {
	ts := opts.Now.In(loc).Format("2006-01-02 15:04 -07:00")
	if isWorker {
		return fmt.Sprintf("[坐标] %s｜场域：%s｜snapshot rev=%d｜核实更早决策调 `h8s_recall`。", ts, opts.Scope, rev)
	}
	if isCraft || opts.Tier == TierDelta {
		return fmt.Sprintf("[当下坐标]\n- %s｜场域：%s｜节点：%s (%s, snapshot rev=%d)｜检索旧决策调 `h8s_recall`。",
			ts, opts.Scope, opts.NodeName, opts.OnlineStatus, rev)
	}
	return fmt.Sprintf("[当下坐标]\n- 当前时间：%s｜场域：%s｜节点：%s (%s, snapshot rev=%d)\n- 历史寻址：查跨项目旧决策调 `h8s_recall` 拿锚点，读原片调 `h8c show <node>/<session_key> --around <msg_id>`。",
		ts, opts.Scope, opts.NodeName, opts.OnlineStatus, rev)
}

func trunkHeading(visibleDomains, allDomains []string, isCraft bool) string {
	restricted := len(visibleDomains) < len(allDomains)
	if isCraft {
		if restricted {
			return fmt.Sprintf("[近期全局工程折线 · trunk (%s)]", strings.Join(visibleDomains, ","))
		}
		return "[近期全局工程折线 · trunk]"
	}
	if restricted {
		return fmt.Sprintf("[近期主干 · trunk (仅 %s 域)]", strings.Join(visibleDomains, ","))
	}
	return "[近期主干 · trunk]"
}

func marksHeading(matchedFiles []string, isWorker bool) string {
	if isWorker {
		return "[命中当前场域与项目栈的直觉警惕]"
	}
	if len(matchedFiles) > 0 {
		return fmt.Sprintf("[直觉警惕 · marks (命中 scope + %s)]", strings.Join(matchedFiles, ", "))
	}
	return "[直觉警惕 · marks]"
}

func openWorksHeading(visibleDomains, allDomains []string, isWorker, isCraft bool) string {
	if isWorker {
		return "[进行中交接 · open_works]"
	}
	if len(visibleDomains) < len(allDomains) {
		if isCraft {
			return fmt.Sprintf("[进行中交接 · open_works (%s)]", strings.Join(visibleDomains, ","))
		}
		return fmt.Sprintf("[进行中交接 · open_works (仅 %s 域)]", strings.Join(visibleDomains, ","))
	}
	return "[进行中交接 · open_works]"
}

func notesHeading(scope string, visibleDomains, allDomains []string, count string, isWorker, isCraft bool) string {
	if isWorker {
		return "[本场域有效定论]"
	}
	if isCraft {
		return fmt.Sprintf("[本场域有效封口便签 · %s]", scope)
	}
	if len(visibleDomains) < len(allDomains) {
		return fmt.Sprintf("[本场域有效封口便签 · Lens: %s (仅 %s 域，共 %s 条)]", scope, strings.Join(visibleDomains, ","), count)
	}
	return fmt.Sprintf("[本场域有效封口便签 · Lens: %s]", scope)
}

func radarHeading(isWorker bool) string {
	if isWorker {
		return `[本场域历史定论雷达 · 调 h8s_recall("<id>") 展开]`
	}
	return `[本场域历史定论雷达 · 触及相关模块前调 h8s_recall("<id>") 核对前提]`
}

func formatRelativeAge(deltaMs int64) string {
	if deltaMs < 0 {
		deltaMs = 0
	}
	mins := deltaMs / 60000
	if mins < 60 {
		if mins < 1 {
			return "刚刚"
		}
		return fmt.Sprintf("%dm 前", mins)
	}
	hours := mins / 60
	if hours < 48 {
		return fmt.Sprintf("%dh 前", hours)
	}
	return fmt.Sprintf("%dd 前", hours/24)
}
