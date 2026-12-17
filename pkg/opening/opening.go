package opening

import (
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

// Options controls deterministic 3-section opening assembly (doc 03 §I).
type Options struct {
	Tier         string // "full" (default) | "static" | "delta"
	StaticSync   config.StaticSync
	Mode         string // "interactive" | "worker" | "off"
	Scope        string
	Domain       string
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
	Sections        RenderedCounts    `json:"sections"`
}

// RenderedCounts summarizes included vs folded counts for observability and testing.
type RenderedCounts struct {
	TrunkIncluded     int `json:"trunk_included"`
	TrunkFolded       int `json:"trunk_folded"`
	ThreadsIncluded   int `json:"threads_included"`
	RedlinesIncluded  int `json:"redlines_included"`
	SoftRulesIncluded int `json:"soft_rules_included"`
	MarksIncluded     int `json:"marks_included"`
	OpenWorksIncluded int `json:"open_works_included"`
	OpenWorksCompact  int `json:"open_works_compact,omitempty"`
	NotesIncluded     int `json:"notes_included"`
	NotesFolded       int `json:"notes_folded"`
	ProposalsIncluded int `json:"proposals_included"`
}

// Render deterministically assembles <spine_context profile="..." mode="...">...</spine_context>
// enforcing domain visibility isolation, non-negotiable redline+intentional preservation,
// and whole-item oldest-first folding without mid-sentence truncation.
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

	// ------------------------------------------------------------------------
	// Collect candidate items for all 3 sections strictly filtered by visibleDomains.
	// ------------------------------------------------------------------------

	// Section 1 items (skipped entirely in worker mode).
	var trunkLines []string
	var threadLines []string

	if !isWorker {
		if cfg.EnableTrunk {
			trunkNodes := selectOpeningTrunkNodes(st.TrunkNodes, visibleDomains, nowMs)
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
	if delta {
		ruleHeading = "[规则变更 · rules_delta]"
		ruleLines, redlines, protectedRules = deltaRules(st.SlotRules, visibleDomains, opts)
	} else {
		if isWorker {
			ruleHeading = "[红线与刻意保留 · 永不裁剪]"
		}
		ruleLines, redlines, protectedRules = fullRules(st.SlotRules, visibleDomains, opts.Scope, isWorker)
	}

	var markLines []string
	if cfg.EnableMarks {
		matchedMarks := spine.MatchingMarks(st.Marks, opts.Scope, opts.StackTokens)
		markLines = make([]string, len(matchedMarks))
		for i, m := range matchedMarks {
			markLines[i] = formatMarkLine(m, isWorker)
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

	notes := selectOpeningNotes(st.EventNotes, visibleDomains, opts.Scope, isWorker)
	noteLines := make([]string, len(notes))
	for i, n := range notes {
		noteLines[i] = formatNoteLine(i+1, *n, delta)
	}

	// Section 3 items.
	var proposalLines []string
	if !isWorker {
		props := selectOpeningProposals(st.Proposals, visibleDomains, 2)
		for _, p := range props {
			proposalLines = append(proposalLines, formatProposalLine(p, delta))
		}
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
	trunk := measureBlock(trunkHeading(visibleDomains, cfg.Domains, isCraft), trunkLines)
	threads := measureBlock("[未解挂念 · threads]", threadLines)
	rules := measureBlock(ruleHeading, ruleLines)
	marks := measureBlock(marksHeading(opts.MatchedFiles, isWorker), markLines)
	worksBlock := measureBlock(openWorksHeading(visibleDomains, cfg.Domains, isWorker, isCraft), workLines)
	// Measure the variable-width heading with an empty count. Only its ASCII digits change.
	noteHeading := func(count string) string {
		return notesHeading(opts.Scope, visibleDomains, cfg.Domains, count, isWorker, isCraft)
	}
	noteBlock := measureBlock(noteHeading(""), noteLines)
	countInHeading := !isWorker && !isCraft && len(visibleDomains) < len(cfg.Domains)
	proposals := measureBlock("[待确认自迭代提案 · proposals]", proposalLines)

	const trunkNotice = "- … 另有 %s 条早期主干已折叠，需要时调 h8s_recall"
	const noteNotice = "… 另有 %s 条本场域早期便签，需要时调 h8s_recall"
	trunkNoticeCost := guard.MeasureTokens(fmt.Sprintf(trunkNotice, "") + "\n")
	noteNoticeCost := guard.MeasureTokens(fmt.Sprintf(noteNotice, "") + "\n")
	trunkFolded, notesFolded := 0, 0
	sec1Cost := func() guard.TokenUnits {
		cost := trunk.units
		if len(trunk.lines) > 0 && trunkFolded > 0 {
			cost += trunkNoticeCost + digitUnits(trunkFolded)
		}
		return joinedUnits(coreCost, cost, threads.units)
	}
	sec2Cost := func() guard.TokenUnits {
		cost := noteBlock.units
		if n := len(noteBlock.lines); n > 0 {
			if countInHeading {
				cost += digitUnits(n)
			}
			if notesFolded > 0 {
				cost += noteNoticeCost + digitUnits(notesFolded)
			}
		}
		return joinedUnits(rules.units, marks.units, worksBlock.units, cost)
	}
	sec3Cost := func() guard.TokenUnits { return joinedUnits(proposals.units, coordCost) }

	trim1 := func() bool {
		if threads.dropLast() {
			return true
		}
		// Trunk runs oldest to newest, unlike the other blocks.
		if len(trunk.lines) == 0 {
			return false
		}
		trunk.units -= trunk.costs[0]
		trunk.lines, trunk.costs = trunk.lines[1:], trunk.costs[1:]
		trunkFolded++
		if len(trunk.lines) == 0 {
			trunk.units = 0
		}
		return true
	}
	prefFloor := protectedRules
	if !delta && !isWorker {
		prefFloor = min(len(rules.lines), protectedRules+2)
	}
	isGeneralScope := opts.Scope == "workspace:general"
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
		// In workspace:general, catch-all notes (already summarized in trunk) yield
		// before marks, top behavioral preferences, and active open_works.
		if isGeneralScope && noteBlock.dropLast() {
			notesFolded++
			return true
		}
		if len(noteBlock.lines) > 2 {
			noteBlock.dropLast()
			notesFolded++
			return true
		}
		if len(marks.lines) > 1 {
			return marks.dropLast()
		}
		if len(rules.lines) > prefFloor {
			return rules.dropLast()
		}
		if reduceWork() {
			return true
		}
		// When all bulky lines are compact, prefer one of each over losing
		// the last work key or the last applicable preference.
		if len(worksBlock.lines) > 1 {
			return worksBlock.dropLast()
		}
		if len(worksBlock.lines) > 0 && len(rules.lines) > protectedRules+1 {
			return rules.dropLast()
		}
		if len(noteBlock.lines) > 1 {
			noteBlock.dropLast()
			notesFolded++
			return true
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
			notesFolded++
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
			len(noteBlock.lines) <= 2 && len(marks.lines) <= 1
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
	marks.backfillUpTo(1, fitsSec2AndTotal)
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
	rules.backfillUpTo(len(rules.origLines), fitsSec2AndTotal)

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
	for _, block := range []*lineBlock{&trunk, &threads, &rules, &marks, &worksBlock, &noteBlock, &proposals} {
		if len(block.lines) == 0 {
			continue
		}
		text := block.heading + "\n" + strings.Join(block.lines, "\n")
		if block == &noteBlock && notesFolded > 0 {
			text += "\n" + fmt.Sprintf(noteNotice, strconv.Itoa(notesFolded))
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
		Sections: RenderedCounts{
			TrunkIncluded:     len(trunk.lines),
			TrunkFolded:       trunkFolded,
			ThreadsIncluded:   len(threads.lines),
			RedlinesIncluded:  redlines,
			SoftRulesIncluded: len(rules.lines) - redlines,
			MarksIncluded:     len(marks.lines),
			OpenWorksIncluded: len(worksBlock.lines),
			OpenWorksCompact:  compactCount,
			NotesIncluded:     len(noteBlock.lines),
			NotesFolded:       notesFolded,
			ProposalsIncluded: len(proposals.lines),
		},
	}
}

// Each line owns its preceding newline. Removing the last line also removes the heading.
type lineBlock struct {
	heading     string
	headingCost guard.TokenUnits
	lines       []string
	costs       []guard.TokenUnits
	origLines   []string
	origCosts   []guard.TokenUnits
	cursor      int
	units       guard.TokenUnits
}

func measureBlock(heading string, lines []string) lineBlock {
	hc := guard.MeasureTokens(heading)
	origLines := slices.Clone(lines)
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
		origLines:   origLines,
		origCosts:   origCosts,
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
	b.cursor = n - 1
	if n == 1 {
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
		if !fits() {
			b.lines = b.lines[:len(b.lines)-1]
			b.costs = b.costs[:len(b.costs)-1]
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

func fullRules(all []spine.SlotRule, visibleDomains []string, scope string, isWorker bool) ([]string, int, int) {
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

	return append(redlineLines, softRuleLines...), len(redlineLines), protectedRules
}

func ruleAppliesToScope(scopeFilter, scope string) bool {
	if scopeFilter == "" || scopeFilter == "*" {
		return true
	}
	return config.MatchScopePattern(scopeFilter, scope)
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
			a := out[i].StatusTag == "decided" && !out[i].PendingVerify
			b := out[j].StatusTag == "decided" && !out[j].PendingVerify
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
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// Keep the authority (or first source) and prefer a complementary commit/source
// pair. The underlying anchor list remains complete for recall.
func inlineAnchors(authority string, anchors []string) string {
	first, second := authority, ""
	for _, a := range anchors {
		if a == "" || a == first {
			continue
		}
		if first == "" {
			first = a
			continue
		}
		if strings.HasPrefix(first, "git://") != strings.HasPrefix(a, "git://") {
			second = a
			break
		}
		if second == "" {
			second = a
		}
	}
	if second == "" {
		return first
	}
	return first + ", " + second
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
	return fmt.Sprintf("- [%s] %s [%s]。", strings.Join(meta, " · "), strings.TrimRight(tn.SummaryText, "。."), inlineAnchors("", tn.Anchors))
}

func formatThreadLine(th spine.Thread) string {
	return fmt.Sprintf("- [%s · %s] 好奇：%s｜预期：%s｜认错条件：%s [%s]。",
		th.ID, th.Domain, th.Curiosity, th.Expectation, th.FalsifyIf, inlineAnchors("", th.Anchors))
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
	return fmt.Sprintf("- %s%s%s [%s]。", tag, strings.TrimRight(sr.Statement, "。."), pending, sr.AuthorityAnchor)
}

func formatPreferenceLine(sr spine.SlotRule) string {
	pending := formatRulePendingSuffix(sr)
	return fmt.Sprintf("- [偏好] %s%s [%s]。", strings.TrimRight(sr.Statement, "。."), pending, sr.AuthorityAnchor)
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
		return fmt.Sprintf("- [警惕 %.2f · %s] %s [%s]。", m.EffectiveW, m.TriggerKey, strings.TrimRight(m.Lesson, "。."), inlineAnchors("", m.Anchors))
	}
	return fmt.Sprintf("- [警惕 %.2f · 命中 %d 次 · %s] %s [%s]。", m.EffectiveW, m.HitCount, m.TriggerKey, strings.TrimRight(m.Lesson, "。."), inlineAnchors("", m.Anchors))
}

// A full-tier work index is a complete, recallable address. It never
// contains a clipped summary, next step or provenance anchor.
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
	p.short = fmt.Sprintf("- [%s · %s · %s] [%s]", w.WorkKey, w.Domain, formatRelativeAge(nowMs-w.UpdatedAt), w.Anchor)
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
		return fmt.Sprintf("- [%s]%s %s%s [%s]。", ow.WorkKey, staleTag, ow.Summary, next, ow.Anchor)
	}
	return fmt.Sprintf("- [%s @ %s · %s · %s]%s %s%s [%s]。",
		ow.WorkKey, ow.NodeID, ow.Domain, age, staleTag, ow.Summary, next, ow.Anchor)
}

func formatNoteLine(idx int, n spine.EventNote, delta bool) string {
	var tags []string
	tags = append(tags, n.DayLocal, n.StatusTag)
	if delta {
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
	if strings.TrimSpace(n.HumanQuote) != "" {
		parts = append(parts, "原话：「"+n.HumanQuote+"」")
	}
	if strings.TrimSpace(n.Premise) != "" {
		parts = append(parts, "前提："+n.Premise)
	}
	primary := n.AuthorityAnchor
	if primary == "" {
		for _, a := range n.Anchors {
			if strings.HasPrefix(a, "git://") {
				primary = a
				break
			}
		}
	}
	return fmt.Sprintf("%d. [%s] %s [%s]", idx, strings.Join(tags, " · "), strings.Join(parts, "｜"), inlineAnchors(primary, n.Anchors))
}

func formatProposalLine(p spine.Proposal, delta bool) string {
	pending := ""
	if p.PendingVerify {
		pending = " [待核]"
	}
	if delta {
		return fmt.Sprintf("- [%s · %s · %s]%s %s", p.ID, p.Domain, p.Kind, pending, p.Summary)
	}
	return fmt.Sprintf("- [%s · %s · %s · expected_created_at=%d]%s %s [%s]。（答复同意或驳回即可通过 h8s_record 处理）",
		p.ID, p.Domain, p.Kind, p.CreatedAt, pending, strings.TrimRight(p.Summary, "。."), inlineAnchors("", p.Anchors))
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
