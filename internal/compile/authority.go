package compile

import (
	"encoding/json"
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
		var prev *envelope.CleanedMessage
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
		} else if short {
			prev = previousProposal(prior[:i])
			if prev == nil || prev.Raw.Anchor == "" {
				return op, denied
			}
			if prev.Raw.Truncated {
				return op, pendingSource
			}
			target := textMentionsAnyTarget(prev.CleanText, targets) || quote != "" && assistantCallsMentionAnyTarget(prev.Raw.Calls, targets)
			if !target && (prev.Raw.CallsDropped != 0 || slices.ContainsFunc(prev.Raw.Calls, func(call source.ToolCall) bool { return call.Truncated })) {
				return op, pendingSource
			}
			if quote == "" {
				// An unquoted short reply needs a clear confirmation in a known session.
				if !op.BoundCaller() || !target || !reUltraShortDecision.MatchString(text) || strings.HasPrefix(text, "算了") || strings.HasPrefix(text, "驳回") && p.Verdict != "reject" {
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
		result, err := rewriteMCPOpAnchors(op, cm, prev, short, key, cfg)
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
