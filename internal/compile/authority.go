package compile

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/envelope"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/source"
)

var (
	reShortApprove = regexp.MustCompile(`(?i)^(?:行|好|好的|可以|同意|批准|确认|按(?:照)?\s*(?:方案\s*)?[A-Za-z0-9一二三四](?:来|办|执行|落盘)?)[。！!？?]*$`)
	reShortReject  = regexp.MustCompile(`(?i)^(?:驳回|拒绝|不同意|不批准)[。！!？?]*$`)

	reUIHeaderDeny    = regexp.MustCompile(`(?i)取消|算了|放弃|暂不|暂缓|关闭|跳过|查看|预览|详情|刷新|复制|不落盘|不执行|不写入|\b(?:cancel|close|skip|view|preview|inspect|details|defer)\b`)
	reUIHeaderReject  = regexp.MustCompile(`(?i)驳回|拒绝|不同意|不批准|不通过|不确认|不采纳|\b(?:reject|deny|decline)\b`)
	reUIHeaderApprove = regexp.MustCompile(`(?i)批准|同意|确认|按此落盘|落盘|通过|采纳|写入|\b(?:approve|confirm|accept)\b`)

	reUIBulletOff     = regexp.MustCompile(`(?i)^(?:关闭|否|取消|算了|放弃|暂不|暂缓|待定|搁置|观望|稍后|先不|不处理|不落盘|不执行|不写入|不启用|无|跳过|查看|预览|(?:off|false|no|none|disabled|cancel|skip|close|view|defer|deferred|hold|pending|later)\b)`)
	reUIBulletOn      = regexp.MustCompile(`(?i)^(?:开启|是|启用|(?:on|true|yes|enabled)\b)`)
	reUIBulletReject  = regexp.MustCompile(`(?i)^(?:驳回|拒绝|不同意|不批准|不通过|不确认|不采纳|(?:reject|rejected|deny|decline)\b)`)
	reUIBulletApprove = regexp.MustCompile(`(?i)^(?:批准|同意|确认|通过|落盘|采纳|写入|(?:approve|approved|confirm|accept)\b)`)
	reUILedgerKey     = regexp.MustCompile(`(?i)提案|规则|落盘|账本|写入|便签|撤回|\b(?:proposal|rule|note|record|retract|ledger)\b`)

	reSpecificTargetID = regexp.MustCompile(`\b(?:prop_[0-9A-Za-z_]+|n_[0-9]{8}_[0-9A-Za-z_]+|(?:slot:)?(?:rl|int|lex|pref):[0-9A-Za-z._-]+)\b`)
)

type uiBulletKind uint8

const (
	uiNeutral uiBulletKind = iota
	uiOff
	uiOn
	uiApprove
	uiReject
)

func classifyUIBulletValue(val string, bare bool) uiBulletKind {
	if reUIBulletOff.MatchString(val) {
		return uiOff
	}
	if !bare && reUIHeaderReject.MatchString(val) && reUIHeaderApprove.MatchString(reUIHeaderReject.ReplaceAllString(val, " ")) {
		return uiOff
	}
	if reUIBulletReject.MatchString(val) {
		return uiReject
	}
	if reUIBulletApprove.MatchString(val) {
		return uiApprove
	}
	if reUIBulletOn.MatchString(val) {
		return uiOn
	}
	return uiNeutral
}

func matchesBareTarget(item string, targets []string) bool {
	norm := normalizeShortReply(item)
	if norm == "" {
		return false
	}
	for _, tgt := range targets {
		if nt := normalizeShortReply(tgt); nt != "" && norm == nt {
			return true
		}
	}
	return false
}

func uiActionAllowsOp(text string, targets []string, verdict string) bool {
	body, ok := strings.CutPrefix(text, "[界面交互操作]")
	if !ok {
		return false
	}
	body = strings.TrimSpace(body)
	if body == "" {
		return false
	}
	lines := strings.Split(body, "\n")
	header := strings.TrimSpace(lines[0])
	if reUIHeaderDeny.MatchString(header) {
		return false
	}
	headerReject := reUIHeaderReject.MatchString(header)
	headerApprove := reUIHeaderApprove.MatchString(reUIHeaderReject.ReplaceAllString(header, " "))
	if headerApprove && headerReject {
		return false
	}
	wantReject := verdict == "reject"
	headerMatches := (wantReject && headerReject) || (!wantReject && headerApprove)
	headerConflicts := (wantReject && headerApprove) || (!wantReject && headerReject)

	type uiBullet struct {
		raw, key, val string
		bare          bool
		kind          uiBulletKind
	}
	var bullets, matched []uiBullet
	for _, rawLine := range lines[1:] {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		item := strings.TrimSpace(strings.TrimLeft(line, "-*"))
		key, val := "", item
		if idx := strings.IndexAny(item, ":："); idx >= 0 {
			_, size := utf8.DecodeRuneInString(item[idx:])
			key = strings.TrimSpace(item[:idx])
			val = strings.TrimSpace(item[idx+size:])
		}
		bare := matchesBareTarget(val, targets)
		b := uiBullet{raw: item, key: key, val: val, bare: bare, kind: classifyUIBulletValue(val, bare)}
		bullets = append(bullets, b)
		if textMentionsAnyTarget(item, targets) {
			matched = append(matched, b)
		}
	}

	if len(bullets) == 0 {
		if !textMentionsAnyTarget(header, targets) && reSpecificTargetID.MatchString(header) {
			return false
		}
		return headerMatches
	}

	if len(matched) > 0 {
		for _, b := range matched {
			if len(reSpecificTargetID.FindAllString(b.raw, -1)) > 1 || b.kind == uiOff || (!b.bare && reUIHeaderDeny.MatchString(b.val)) {
				return false
			}
			switch b.kind {
			case uiApprove:
				if wantReject {
					return false
				}
			case uiReject:
				if !wantReject {
					return false
				}
			case uiOn:
				if !headerMatches {
					return false
				}
			default:
				if !(b.bare && headerMatches) {
					return false
				}
			}
		}
		return true
	}

	if headerConflicts || (!textMentionsAnyTarget(header, targets) && reSpecificTargetID.MatchString(header)) {
		return false
	}
	hasApprove, hasReject := false, false
	for _, b := range bullets {
		if reSpecificTargetID.MatchString(b.raw) || b.kind == uiOff {
			return false
		}
		if b.kind == uiNeutral && reUILedgerKey.MatchString(b.key) {
			return false
		}
		hasApprove = hasApprove || b.kind == uiApprove
		hasReject = hasReject || b.kind == uiReject
	}
	if wantReject {
		return !hasApprove && (headerReject || hasReject)
	}
	return !hasReject && (headerApprove || hasApprove)
}

func parseH8CAnchorNodeAndSession(anchor string) (nodeName, sessionKey string) {
	if !strings.HasPrefix(anchor, "h8c://") {
		return "", ""
	}
	rest := strings.TrimPrefix(anchor, "h8c://")
	nodePart, afterNode, ok := strings.Cut(rest, "/")
	if !ok {
		return "", ""
	}
	nodeName = nodePart
	if idx := strings.IndexAny(afterNode, "@#"); idx > 0 {
		sessionKey = afterNode[:idx]
	}
	return nodeName, sessionKey
}

func isASCIIAlnum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// containsQuoteBoundaryAware checks whether boundQuote occurs inside boundText (produced by
// guard.NormalizeQuoteBoundary) without splitting ASCII alphanumeric words at either boundary
// (preventing false matches such as "ok" inside "look" or "approve" inside "disapprove"),
// while preserving multi-word English phrases and tolerant CJK/mixed matching.
func containsQuoteBoundaryAware(boundText, boundQuote string) bool {
	if boundQuote == "" || len(boundQuote) > len(boundText) {
		return false
	}
	checkStart := isASCIIAlnum(boundQuote[0])
	checkEnd := isASCIIAlnum(boundQuote[len(boundQuote)-1])
	if !checkStart && !checkEnd {
		return strings.Contains(boundText, boundQuote)
	}
	offset := 0
	for offset <= len(boundText)-len(boundQuote) {
		idx := strings.Index(boundText[offset:], boundQuote)
		if idx < 0 {
			return false
		}
		pos := offset + idx
		end := pos + len(boundQuote)
		startOK := !checkStart || pos == 0 || !isASCIIAlnum(boundText[pos-1])
		endOK := !checkEnd || end == len(boundText) || !isASCIIAlnum(boundText[end])
		if startOK && endOK {
			return true
		}
		offset = pos + 1
	}
	return false
}

// Only the latest human turn preceding this exact tool invocation can
// authorize it. Message order, not the assistant's start time, is the boundary.
// When asynchronous agent or scheduled callbacks arrive after the latest human
// turn, look back to that exact nearest human turn (never skipping past a newer
// human turn), requiring a substantive >=12-rune normalized quote for human
// decisions while rejecting short replies and worker-mode callers.
func authorize(op outbox.Op, p queuedRecord, prior []envelope.CleanedMessage, key string, cfg *config.Config) (outbox.Op, string) {
	const denied = "missing_human_authority"
	var targets []string
	switch op.Kind {
	case outbox.KindRule:
		targets = []string{p.SlotKey, p.Statement}
	case outbox.KindNote:
		targets = []string{p.Title, p.Decision, p.SupersedesID}
	case outbox.KindRetract:
		targets = []string{p.TargetID, strings.TrimPrefix(p.TargetID, "slot:")}
	case outbox.KindProposal:
		targets = []string{p.TargetID}
	}
	crossedCallback := false
	for i := len(prior) - 1; i >= 0; i-- {
		cm := prior[i]
		switch cm.AuthorKind {
		case envelope.AuthorAgent, envelope.AuthorSchedule:
			crossedCallback = true
			continue
		case envelope.AuthorHuman:
		default:
			continue
		}
		if cm.Raw.Truncated {
			return op, pendingSource
		}
		text := strings.TrimSpace(cm.CleanText)
		if text == "" || cm.Raw.Time <= 0 || cm.Raw.Anchor == "" {
			return op, denied
		}
		quote := strings.TrimSpace(p.HumanQuote)
		unquotedNote := op.Kind == outbox.KindNote && p.StatusTag != "" && p.StatusTag != "decided" && quote == ""
		short := !unquotedNote && utf8.RuneCountInString(text) < 12
		uiAction := !crossedCallback && !unquotedNote && quote == "" && op.BoundCaller() && op.Caller.PersonaMode != "worker" && strings.HasPrefix(text, "[界面交互操作]")
		var prev *envelope.CleanedMessage
		dualAnchor := short
		if crossedCallback {
			if op.Caller != nil && op.Caller.PersonaMode == "worker" {
				return op, denied
			}
			if !unquotedNote {
				if short || quote == "" || utf8.RuneCountInString(guard.NormalizeQuote(quote)) < 12 {
					return op, denied
				}
				if !containsQuoteBoundaryAware(guard.NormalizeQuoteBoundary(text), guard.NormalizeQuoteBoundary(quote)) {
					return op, denied
				}
			}
		} else if uiAction {
			if !uiActionAllowsOp(text, targets, p.Verdict) {
				return op, denied
			}
			prev = previousProposal(prior[:i])
			if prev != nil && prev.Raw.Truncated {
				return op, pendingSource
			}
			target := textMentionsAnyTarget(text, targets)
			if !target && prev != nil && prev.Raw.Anchor != "" {
				target = textMentionsAnyTarget(prev.CleanText, targets) || assistantCallsMentionAnyTarget(prev.Raw.Calls, targets)
			}
			if !target && prev != nil && prev.Raw.Anchor != "" && (prev.Raw.CallsDropped != 0 || slices.ContainsFunc(prev.Raw.Calls, func(call source.ToolCall) bool { return call.Truncated })) {
				return op, pendingSource
			}
			if !target {
				return op, denied
			}
			dualAnchor = true
		} else if short {
			prev = previousProposal(prior[:i])
			if prev == nil || prev.Raw.Anchor == "" {
				return op, denied
			}
			if prev.Raw.Truncated {
				return op, pendingSource
			}
			target := textMentionsAnyTarget(prev.CleanText, targets) || assistantCallsMentionAnyTarget(prev.Raw.Calls, targets)
			if !target && (prev.Raw.CallsDropped != 0 || slices.ContainsFunc(prev.Raw.Calls, func(call source.ToolCall) bool { return call.Truncated })) {
				return op, pendingSource
			}
			if quote == "" {
				// An unquoted short reply needs an unambiguous direction-matched decision in a known session.
				ok := reShortApprove.MatchString(text)
				if p.Verdict == "reject" {
					ok = reShortReject.MatchString(text)
				}
				if !op.BoundCaller() || !target || !ok {
					return op, denied
				}
			} else if normalizeShortReply(quote) == "" || normalizeShortReply(quote) != normalizeShortReply(text) || !target {
				return op, denied
			}
		} else if quote != "" {
			if key != op.SessionKey && utf8.RuneCountInString(guard.NormalizeQuote(quote)) < 8 {
				return op, denied
			}
			if !containsQuoteBoundaryAware(guard.NormalizeQuoteBoundary(text), guard.NormalizeQuoteBoundary(quote)) {
				return op, denied
			}
		} else if !unquotedNote {
			return op, denied
		}
		result, err := rewriteMCPOpAnchors(op, cm, prev, dualAnchor, key, cfg)
		if err != nil {
			return op, "invalid_record"
		}
		return result, ""
	}
	return op, denied
}

// Ignore transport and side-channel items between a proposal and the
// confirmation. The first other main-thread turn is a hard boundary.
func previousProposal(prior []envelope.CleanedMessage) *envelope.CleanedMessage {
	for i := len(prior) - 1; i >= 0; i-- {
		m := &prior[i]
		if m.Raw.Sidechain != "" || m.Raw.Kind == "meta" || m.AuthorKind == envelope.AuthorSystem || m.AuthorKind == envelope.AuthorTool {
			continue
		}
		if m.AuthorKind == envelope.AuthorAssistant {
			return m
		}
		break
	}
	return nil
}

func rewriteMCPOpAnchors(op outbox.Op, hMsg envelope.CleanedMessage, prevAsst *envelope.CleanedMessage, shortConfirm bool, matchedSessionKey string, cfg *config.Config) (outbox.Op, error) {
	out := op
	out.SessionKey = matchedSessionKey
	if shortConfirm {
		out.HumanQuote = ""
	}

	switch op.Kind {
	case outbox.KindRule:
		var p outbox.RulePayload
		if err := json.Unmarshal(op.Payload, &p); err != nil {
			return op, err
		}
		p.AuthorityAnchor = hMsg.Raw.Anchor
		p.DecidedAt = hMsg.Raw.Time
		b, err := outbox.MarshalPayload(p)
		if err != nil {
			return op, err
		}
		out.Payload = b

	case outbox.KindNote:
		var p outbox.NotePayload
		if err := json.Unmarshal(op.Payload, &p); err != nil {
			return op, err
		}
		var newAnchors []string
		if shortConfirm && prevAsst != nil && prevAsst.Raw.Anchor != "" {
			newAnchors = append(newAnchors, prevAsst.Raw.Anchor)
		}
		newAnchors = append(newAnchors, hMsg.Raw.Anchor)
		for _, a := range p.Anchors {
			if a == "" || guard.IsPendingMCPAnchor(a) {
				continue
			}
			if !containsString(newAnchors, a) {
				newAnchors = append(newAnchors, a)
			}
		}
		p.Anchors = newAnchors
		if p.StatusTag == "" || p.StatusTag == "decided" {
			p.AuthorityAnchor = hMsg.Raw.Anchor
		} else if guard.IsPendingMCPAnchor(p.AuthorityAnchor) {
			p.AuthorityAnchor = ""
		}
		if shortConfirm {
			p.HumanQuote = ""
		}
		p.OccurredAt = hMsg.Raw.Time
		p.DayLocal = time.UnixMilli(p.OccurredAt).In(cfg.Location()).Format("2006-01-02")
		b, err := outbox.MarshalPayload(p)
		if err != nil {
			return op, err
		}
		out.Payload = b

	case outbox.KindRetract:
		var p outbox.RetractPayload
		if err := json.Unmarshal(op.Payload, &p); err != nil {
			return op, err
		}
		p.AuthorityAnchor = hMsg.Raw.Anchor
		p.DecidedAt = hMsg.Raw.Time
		b, err := outbox.MarshalPayload(p)
		if err != nil {
			return op, err
		}
		out.Payload = b

	case outbox.KindProposal:
		var p outbox.ProposalPayload
		if err := json.Unmarshal(op.Payload, &p); err != nil {
			return op, err
		}
		p.ResolutionAnchor = hMsg.Raw.Anchor
		p.ResolvedAt = hMsg.Raw.Time
		b, err := outbox.MarshalPayload(p)
		if err != nil {
			return op, err
		}
		out.Payload = b
	}
	return out, nil
}

func normalizeShortReply(s string) string {
	norm := guard.NormalizeQuote(s)
	var b strings.Builder
	b.Grow(len(norm))
	for _, r := range norm {
		if unicode.IsPunct(r) || unicode.IsSymbol(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func assistantCallsMentionAnyTarget(calls []source.ToolCall, targets []string) bool {
	for _, tc := range calls {
		if !tc.Error && !tc.Truncated && textMentionsAnyTarget(tc.Input, targets) {
			return true
		}
	}
	return false
}

func textMentionsAnyTarget(text string, targets []string) bool {
	normText := guard.NormalizeQuoteBoundary(text)
	if normText == "" {
		return false
	}
	for _, tgt := range targets {
		nt := guard.NormalizeQuoteBoundary(tgt)
		if len(nt) < 2 {
			continue
		}
		if containsQuoteBoundaryAware(normText, nt) {
			return true
		}
	}
	return false
}
