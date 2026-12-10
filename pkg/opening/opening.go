package opening

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

// Options controls deterministic 3-section opening assembly (doc 03 §I).
type Options struct {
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
	Profile         string         `json:"profile"`
	Mode            string         `json:"mode"`
	Scope           string         `json:"scope"`
	Domain          string         `json:"domain"`
	VisibleDomains  []string       `json:"visible_domains"`
	SnapshotRev     int64          `json:"snapshot_rev"`
	EstimatedTokens int            `json:"estimated_tokens"`
	XML             string         `json:"xml"`
	Sections        RenderedCounts `json:"sections"`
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

	visibleDomains := cfg.VisibleDomains(opts.Scope)
	isWorker := opts.Mode == "worker"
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
	var rootContent, selfContent, counterpartContent string
	var trunkLines []string
	var threadLines []string

	if !isWorker {
		if cf, ok := st.CoreFiles["root.md"]; ok && strings.TrimSpace(cf.Content) != "" {
			rootContent = strings.TrimSpace(cf.Content)
		}
		if cfg.PersonaCore && !isCraft {
			if cf, ok := st.CoreFiles["self.md"]; ok && strings.TrimSpace(cf.Content) != "" {
				selfContent = strings.TrimSpace(cf.Content)
			}
			if cf, ok := st.CoreFiles["counterpart.md"]; ok && strings.TrimSpace(cf.Content) != "" {
				counterpartContent = strings.TrimSpace(cf.Content)
			}
		}
		if cfg.EnableTrunk {
			trunkNodes := selectOpeningTrunkNodes(st.TrunkNodes, visibleDomains, nowMs)
			for _, tn := range trunkNodes {
				trunkLines = append(trunkLines, formatTrunkLine(tn, isCraft))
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
	var redlineLines []string
	var pendingRedlineLines []string
	var softRuleLines []string
	var lexiconParts []string
	for _, sr := range st.SlotRules {
		if !sr.Active || !slices.Contains(visibleDomains, sr.Domain) {
			continue
		}
		if !ruleAppliesToScope(sr.ScopeFilter, opts.Scope) {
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
				softRuleLines = append(softRuleLines, formatPreferenceLine(sr))
			}
		}
	}
	if len(lexiconParts) > 0 {
		softRuleLines = append([]string{"- [常用简称] " + strings.Join(lexiconParts, " | ") + "。"}, softRuleLines...)
	}
	if len(pendingRedlineLines) > 0 {
		softRuleLines = append(pendingRedlineLines, softRuleLines...)
	}

	var markLines []string
	if cfg.EnableMarks {
		matchedMarks := spine.MatchingMarks(st.Marks, opts.Scope, opts.StackTokens)
		for _, m := range matchedMarks {
			markLines = append(markLines, formatMarkLine(m, isWorker))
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

	var noteLines []string
	notes := selectOpeningNotes(st.EventNotes, visibleDomains, opts.Scope, isWorker)
	for i, n := range notes {
		noteLines = append(noteLines, formatNoteLine(i+1, n))
	}

	// Section 3 items.
	var proposalLines []string
	if !isWorker {
		props := selectOpeningProposals(st.Proposals, visibleDomains, 2)
		for _, p := range props {
			proposalLines = append(proposalLines, formatProposalLine(p))
		}
	}

	coordBlock := formatCoordSection(cfg, opts, st.Rev, loc, isWorker, isCraft)

	// ------------------------------------------------------------------------
	// Enforce per-section budgets with whole-item oldest-first folding.
	// ------------------------------------------------------------------------
	trunkFolded := 0
	notesFolded := 0

	// Section 1 trimming (drop threads oldest-first, then trunk oldest-first).
	buildSec1 := func() string {
		if isWorker {
			return ""
		}
		var parts []string
		if rootContent != "" {
			parts = append(parts, "[起点]\n"+rootContent)
		}
		if selfContent != "" {
			parts = append(parts, "[自我认知 · self]\n"+selfContent)
		}
		if counterpartContent != "" {
			parts = append(parts, cfg.EffectiveCounterpartHeading()+"\n"+counterpartContent)
		}
		if len(trunkLines) > 0 || trunkFolded > 0 {
			hdr := trunkHeading(visibleDomains, cfg.Domains, isCraft)
			lines := make([]string, 0, len(trunkLines)+2)
			lines = append(lines, hdr)
			if trunkFolded > 0 {
				lines = append(lines, fmt.Sprintf("- … 另有 %d 条早期主干已折叠，需要时调 h8s_recall", trunkFolded))
			}
			lines = append(lines, trunkLines...)
			parts = append(parts, strings.Join(lines, "\n"))
		}
		if len(threadLines) > 0 {
			parts = append(parts, "[未解挂念 · threads]\n"+strings.Join(threadLines, "\n"))
		}
		return strings.Join(parts, "\n\n")
	}

	for !isWorker && guard.EstimateTokens(buildSec1()) > sec1Budget {
		if len(threadLines) > 0 {
			// Drop oldest / lowest-heat thread from the end.
			threadLines = threadLines[:len(threadLines)-1]
			continue
		}
		if len(trunkLines) > 0 {
			// Trunk lines are ordered oldest -> newest; drop oldest from front.
			trunkLines = trunkLines[1:]
			trunkFolded++
			continue
		}
		break
	}

	// Section 2 trimming (NEVER trim redlineLines!).
	buildSec2 := func() string {
		var parts []string
		if len(redlineLines) > 0 || len(softRuleLines) > 0 {
			hdr := "[红线与刻意保留 · slot_rules (永不裁剪)]"
			if isWorker {
				hdr = "[红线与刻意保留 · 永不裁剪]"
			}
			lines := make([]string, 0, 1+len(redlineLines)+len(softRuleLines))
			lines = append(lines, hdr)
			lines = append(lines, redlineLines...)
			lines = append(lines, softRuleLines...)
			parts = append(parts, strings.Join(lines, "\n"))
		}
		if len(markLines) > 0 {
			hdr := marksHeading(opts.MatchedFiles, isWorker)
			parts = append(parts, hdr+"\n"+strings.Join(markLines, "\n"))
		}
		if len(workLines) > 0 {
			hdr := openWorksHeading(visibleDomains, cfg.Domains, isWorker, isCraft)
			parts = append(parts, hdr+"\n"+strings.Join(workLines, "\n"))
		}
		if len(noteLines) > 0 || notesFolded > 0 {
			hdr := notesHeading(opts.Scope, visibleDomains, cfg.Domains, len(noteLines), isWorker, isCraft)
			lines := make([]string, 0, len(noteLines)+2)
			lines = append(lines, hdr)
			lines = append(lines, noteLines...)
			if notesFolded > 0 {
				lines = append(lines, fmt.Sprintf("… 另有 %d 条本场域早期便签，需要时调 h8s_recall", notesFolded))
			}
			parts = append(parts, strings.Join(lines, "\n"))
		}
		return strings.Join(parts, "\n\n")
	}

	trimOneFromSec2 := func() bool {
		if len(noteLines) > 0 {
			// Notes are ordered newest -> oldest; drop oldest from tail.
			noteLines = noteLines[:len(noteLines)-1]
			notesFolded++
			return true
		}
		if len(workLines) > 0 {
			// Open works ordered fresh newest -> stale oldest; drop tail.
			workLines = workLines[:len(workLines)-1]
			return true
		}
		if len(markLines) > 0 {
			markLines = markLines[:len(markLines)-1]
			return true
		}
		if len(softRuleLines) > 0 {
			softRuleLines = softRuleLines[:len(softRuleLines)-1]
			return true
		}
		return false
	}

	for guard.EstimateTokens(buildSec2()) > sec2Budget {
		if !trimOneFromSec2() {
			break
		}
	}

	// Section 3 trimming (drop proposals before coord).
	buildSec3 := func() string {
		var parts []string
		if len(proposalLines) > 0 {
			parts = append(parts, "[待确认自迭代提案 · proposals]\n"+strings.Join(proposalLines, "\n"))
		}
		parts = append(parts, coordBlock)
		return strings.Join(parts, "\n\n")
	}

	for guard.EstimateTokens(buildSec3()) > sec3Budget {
		if len(proposalLines) > 0 {
			proposalLines = proposalLines[:len(proposalLines)-1]
			continue
		}
		break
	}

	// Assemble full XML envelope and enforce overall total budget (never trimming redlineLines or coordBlock).
	assembleXML := func() string {
		var sections []string
		if s1 := buildSec1(); s1 != "" {
			sections = append(sections, s1)
		}
		if s2 := buildSec2(); s2 != "" {
			sections = append(sections, s2)
		}
		if s3 := buildSec3(); s3 != "" {
			sections = append(sections, s3)
		}
		var b strings.Builder
		fmt.Fprintf(&b, "<spine_context profile=%q mode=%q>\n", cfg.Profile, opts.Mode)
		b.WriteString(strings.Join(sections, "\n\n"))
		b.WriteString("\n</spine_context>")
		return b.String()
	}

	for guard.EstimateTokens(assembleXML()) > totalBudget {
		if trimOneFromSec2() {
			continue
		}
		if len(proposalLines) > 0 {
			proposalLines = proposalLines[:len(proposalLines)-1]
			continue
		}
		if len(threadLines) > 0 {
			threadLines = threadLines[:len(threadLines)-1]
			continue
		}
		if len(trunkLines) > 0 {
			trunkLines = trunkLines[1:]
			trunkFolded++
			continue
		}
		break
	}

	xmlOut := assembleXML()
	return Rendered{
		Profile:         cfg.Profile,
		Mode:            opts.Mode,
		Scope:           opts.Scope,
		Domain:          opts.Domain,
		VisibleDomains:  visibleDomains,
		SnapshotRev:     st.Rev,
		EstimatedTokens: guard.EstimateTokens(xmlOut),
		XML:             xmlOut,
		Sections: RenderedCounts{
			TrunkIncluded:     len(trunkLines),
			TrunkFolded:       trunkFolded,
			ThreadsIncluded:   len(threadLines),
			RedlinesIncluded:  len(redlineLines),
			SoftRulesIncluded: len(softRuleLines),
			MarksIncluded:     len(markLines),
			OpenWorksIncluded: len(workLines),
			NotesIncluded:     len(noteLines),
			NotesFolded:       notesFolded,
			ProposalsIncluded: len(proposalLines),
		},
	}
}

func ruleAppliesToScope(scopeFilter, scope string) bool {
	if scopeFilter == "" || scopeFilter == "*" {
		return true
	}
	return config.MatchScopePattern(scopeFilter, scope)
}

func selectOpeningTrunkNodes(all []spine.TrunkNode, visibleDomains []string, nowMs int64) []spine.TrunkNode {
	recentL0Cutoff := nowMs - 10*86400000
	var out []spine.TrunkNode
	for _, tn := range all {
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

func selectOpeningNotes(all []spine.EventNote, visibleDomains []string, scope string, isWorker bool) []spine.EventNote {
	superseded := spine.SupersededNoteIDs(all)
	var out []spine.EventNote
	for _, n := range all {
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
	sort.SliceStable(out, func(i, j int) bool {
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
	return fmt.Sprintf("- [%s] %s [%s]。", strings.Join(meta, " · "), strings.TrimRight(tn.SummaryText, "。."), strings.Join(tn.Anchors, ", "))
}

func formatThreadLine(th spine.Thread) string {
	return fmt.Sprintf("- [%s · %s] 好奇：%s｜预期：%s｜认错条件：%s [%s]。",
		th.ID, th.Domain, th.Curiosity, th.Expectation, th.FalsifyIf, strings.Join(th.Anchors, ", "))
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
		return fmt.Sprintf("- [警惕 %.2f · %s] %s [%s]。", m.EffectiveW, m.TriggerKey, strings.TrimRight(m.Lesson, "。."), strings.Join(m.Anchors, ", "))
	}
	return fmt.Sprintf("- [警惕 %.2f · 命中 %d 次 · %s] %s [%s]。", m.EffectiveW, m.HitCount, m.TriggerKey, strings.TrimRight(m.Lesson, "。."), strings.Join(m.Anchors, ", "))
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

func formatNoteLine(idx int, n spine.EventNote) string {
	var tags []string
	tags = append(tags, n.DayLocal, n.StatusTag)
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
	return fmt.Sprintf("%d. [%s] %s [%s]", idx, strings.Join(tags, " · "), strings.Join(parts, "｜"), strings.Join(n.Anchors, ", "))
}

func formatProposalLine(p spine.Proposal) string {
	pending := ""
	if p.PendingVerify {
		pending = " [待核]"
	}
	return fmt.Sprintf("- [%s · %s · %s · expected_created_at=%d]%s %s [%s]。（答复同意或驳回即可通过 h8s_record 处理）",
		p.ID, p.Domain, p.Kind, p.CreatedAt, pending, strings.TrimRight(p.Summary, "。."), strings.Join(p.Anchors, ", "))
}

func formatCoordSection(cfg *config.Config, opts Options, rev int64, loc *time.Location, isWorker, isCraft bool) string {
	ts := opts.Now.In(loc).Format("2006-01-02 15:04 -07:00")
	if isWorker {
		return fmt.Sprintf("[坐标] %s｜场域：%s｜snapshot rev=%d｜核实更早决策调 `h8s_recall`。", ts, opts.Scope, rev)
	}
	if isCraft {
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

func notesHeading(scope string, visibleDomains, allDomains []string, count int, isWorker, isCraft bool) string {
	if isWorker {
		return "[本场域有效定论]"
	}
	if isCraft {
		return fmt.Sprintf("[本场域有效封口便签 · %s]", scope)
	}
	if len(visibleDomains) < len(allDomains) {
		return fmt.Sprintf("[本场域有效封口便签 · Lens: %s (仅 %s 域，共 %d 条)]", scope, strings.Join(visibleDomains, ","), count)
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
