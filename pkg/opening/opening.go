package opening

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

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
	radarScopedFloorTokens = 220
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
	lexMap := spine.BuildLexiconMap(lexRules, nil)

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

	packRadar := func(cands []string, tokenCap int) int {
		packed := 0
		for _, line := range cands {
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
			if !fitsSec2AndTotal() || (tokenCap > 0 && radarBlock.units.Tokens() > tokenCap) {
				radarBlock.lines = radarBlock.lines[:len(radarBlock.lines)-1]
				radarBlock.costs = radarBlock.costs[:len(radarBlock.costs)-1]
				radarBlock.units = prevUnits
				notesFolded = prevFolded
				break
			}
			packed++
		}
		return packed
	}

	var extraRadar []string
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
		yieldedScopedForRadar := false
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
			for !delta && !isWorker && min(sec2Budget-sec2Cost().Tokens(), totalBudget-totalCost()) < radarScopedFloorTokens && len(rules.lines) > prefFloor {
				rules.dropLast()
			}
			yieldedScopedForRadar = len(rules.lines) < radarRuleFloor
		}
		if yieldedScopedForRadar {
			packed := packRadar(radarCandidates, radarScopedFloorTokens)
			extraRadar = radarCandidates[packed:]
		} else {
			packRadar(radarCandidates, 0)
		}
	}

	marks.backfillUpTo(len(marks.origLines), fitsSec2AndTotal)
	rules.backfillUpTo(len(rules.origLines), fitsSec2AndTotal)
	if len(extraRadar) > 0 {
		packRadar(extraRadar, 0)
	}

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
