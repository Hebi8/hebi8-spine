package opening

import (
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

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
