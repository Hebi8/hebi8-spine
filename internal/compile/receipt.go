package compile

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"

	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/record"
	"github.com/Hebi8/hebi8-spine/internal/source"
)

// Some adapters JSON-encode the envelope and individual arguments separately.
func unwrapJSON(b []byte) []byte {
	b = bytes.TrimSpace(b)
	for len(b) > 0 && b[0] == '"' {
		var s string
		if json.Unmarshal(b, &s) != nil {
			break
		}
		b = bytes.TrimSpace([]byte(s))
	}
	return b
}

func unquoteField(s string) string { return string(unwrapJSON([]byte(s))) }

var failedLog = regexp.MustCompile(`(?i)\b(?:error|failed|failure|truncated)\b`)
var recordTool = regexp.MustCompile(`^(?:h8s_record|mcp:(?:[^/\s]+/)?h8s_record|mcp__[^/\s]+__h8s_record)$`)
var randomOpID = regexp.MustCompile(`^op_[0-9a-f]{24}$`)

// A receipt must be the entire successful tool result. Never look for JSON in
// arbitrary message text, history arrays, search snippets or tool inputs.
func receiptBody(output string, wrapped bool) []byte {
	b := unwrapJSON([]byte(output))
	if wrapped && len(b) > 0 && !json.Valid(b) {
		// A bridge may print log lines before its direct result. Don't peel the
		// inside of a JSON error, or tolerate trailing output after a receipt.
		pos := bytes.IndexByte(b, '{')
		if pos < 1 || !bytes.Contains(b[:pos], []byte("\n")) || bytes.ContainsAny(b[:pos], "{}") || failedLog.Match(b[:pos]) {
			return nil
		}
		b = bytes.TrimSpace(b[pos:])
	}
	if !json.Valid(b) {
		return nil
	}
	type transportEnvelope struct {
		JSONRPC   string
		Result    json.RawMessage
		Error     json.RawMessage
		IsError   bool
		Truncated bool
		Content   json.RawMessage
	}
	var transport transportEnvelope
	if b[0] == '{' {
		if json.Unmarshal(b, &transport) != nil || transport.IsError || transport.Truncated || transport.Error != nil {
			return nil
		}
		if transport.Result != nil {
			if transport.JSONRPC != "2.0" {
				return nil
			}
			b = transport.Result
			transport = transportEnvelope{}
			if json.Unmarshal(b, &transport) != nil || transport.IsError || transport.Truncated || transport.Error != nil {
				return nil
			}
		}
		if transport.Content == nil {
			return b
		}
		b = transport.Content
	}
	var blocks []struct {
		Type, Text string
		Truncated  bool
	}
	if json.Unmarshal(b, &blocks) != nil || len(blocks) != 1 || blocks[0].Type != "text" || blocks[0].Truncated {
		return nil
	}
	return unwrapJSON([]byte(blocks[0].Text))
}

type queuedRecord struct {
	record.Request
	InferredScope    bool     `json:"scope_inferred"`
	InferredDomain   bool     `json:"domain_inferred"`
	Anchor           string   `json:"anchor"`
	AuthorityAnchor  string   `json:"authority_anchor"`
	ResolutionAnchor string   `json:"resolution_anchor"`
	Anchors          []string `json:"anchors"`
}

func readQueuedRecord(op outbox.Op) (queuedRecord, bool) {
	var p queuedRecord
	if json.Unmarshal(op.Payload, &p) != nil {
		return p, false
	}
	p.Action = op.Kind
	if p.HumanQuote != "" && op.HumanQuote != "" && p.HumanQuote != op.HumanQuote {
		return p, false
	}
	if op.HumanQuote != "" {
		p.HumanQuote = op.HumanQuote
	}
	switch op.Kind {
	case outbox.KindRule, outbox.KindRetract:
		p.Anchor = p.AuthorityAnchor
	case outbox.KindProposal:
		p.Anchor = p.ResolutionAnchor
	case outbox.KindNote:
		p.Anchor = p.AuthorityAnchor
		if p.Anchor == "" && len(p.Anchors) > 0 {
			p.Anchor = p.Anchors[0]
		}
	case outbox.KindHandoff:
	default:
		return p, false
	}
	_, key := parseH8CAnchorNodeAndSession(p.Anchor)
	return p, guard.IsPendingMCPAnchor(p.Anchor) && key == op.SessionKey && op.NodeID != ""
}

// Compare the actual target and content, including the verdict and version of
// an approval. Omitted defaults may be supplied by the stdio adapter.
func (p queuedRecord) matchesInput(input string) bool {
	var a record.Request
	if json.Unmarshal(unwrapJSON([]byte(input)), &a) != nil || a.Action != p.Action || a.HumanQuote != p.HumanQuote {
		return false
	}
	if (a.Action == outbox.KindRule || a.Action == outbox.KindNote || a.Action == outbox.KindHandoff) && strings.TrimSpace(a.Domain) != "" && (p.InferredDomain || strings.TrimSpace(a.Domain) != p.Domain) {
		return false
	}
	if (a.Action == outbox.KindNote || a.Action == outbox.KindHandoff) && strings.TrimSpace(a.Scope) != "" && (p.InferredScope || strings.TrimSpace(a.Scope) != p.Scope) {
		return false
	}
	switch a.Action {
	case outbox.KindRule:
		filter := strings.TrimSpace(a.ScopeFilter)
		if filter == "" {
			filter = "*"
		}
		return p.SlotKey != "" && strings.TrimSpace(a.SlotKey) == p.SlotKey && a.Statement == p.Statement && a.Category == p.Category && a.Premise == p.Premise && (filter == p.ScopeFilter || filter == "*" && p.ScopeFilter == "")
	case outbox.KindNote:
		kind, status := strings.TrimSpace(a.Kind), strings.TrimSpace(a.StatusTag)
		if kind == "" {
			kind = "decision"
		}
		if status == "" {
			status = "decided"
		}
		return a.Title != "" && a.Title == p.Title && a.Decision == p.Decision && a.TechWhy == p.TechWhy && a.Premise == p.Premise && a.PainSummary == p.PainSummary && strings.TrimSpace(a.SupersedesID) == p.SupersedesID && (kind == p.Kind || kind == "decision" && p.Kind == "") && (status == p.StatusTag || status == "decided" && p.StatusTag == "")
	case outbox.KindHandoff:
		status := strings.TrimSpace(a.Status)
		if status == "" {
			status = "open"
		}
		return p.WorkKey != "" && strings.TrimSpace(a.WorkKey) == p.WorkKey && a.Summary == p.Summary && a.NextStep == p.NextStep && (status == p.Status || status == "open" && p.Status == "")
	case outbox.KindRetract, outbox.KindProposal:
		return p.TargetID != "" && strings.TrimSpace(a.TargetID) == p.TargetID && a.Reason == p.Reason && a.Verdict == p.Verdict && a.ExpectedCreatedAt == p.ExpectedCreatedAt
	}
	return false
}

// A conflicting direct receipt is not a negative search hit. It invalidates
// uniqueness for this operation. An unrelated tool cannot claim an operation.
func (p queuedRecord) matchesCall(op outbox.Op, raw source.ToolCall) (match, conflict bool) {
	c := unpackMCPTool(raw)
	isRecord := recordTool.MatchString(strings.TrimSpace(c.Tool))
	sameCall := op.BoundCaller() && op.Caller.CallIDHash != "" && op.Caller.CallIDHash == outbox.CallIDHash(c.Call)
	unknownBridge := c.Truncated && strings.EqualFold(strings.TrimSpace(c.Tool), "call_mcp_tool")
	if c.Error || (!isRecord && !unknownBridge) {
		return false, sameCall
	}
	if c.Truncated {
		// Input and output share the cut flag. A complete result can
		// exclude this call, but cannot authorize a write.
		if sameCall || strings.Contains(c.Output, op.OpID) {
			return false, true
		}
		body := receiptBody(c.Output, true)
		var result struct {
			OpID string `json:"op_id"`
		}
		if len(body) == 0 || body[0] != '{' || json.Unmarshal(body, &result) != nil {
			return false, true
		}
		return false, result.OpID == op.OpID || (isRecord && result.OpID == "")
	}
	if strings.TrimSpace(c.Output) == "" {
		// Optional native adapter contract: an exact per-call ID, independently
		// supplied by the host protocol and the archive, in a bound session only.
		if !sameCall {
			return false, false
		}
		ok := p.matchesInput(c.Input)
		return ok, !ok
	}
	if !strings.Contains(c.Output, op.OpID) {
		return false, sameCall
	}
	body := receiptBody(c.Output, strings.EqualFold(strings.TrimSpace(raw.Tool), "call_mcp_tool"))
	var receipt struct {
		OpID                   string `json:"op_id"`
		Action, Anchor, Status string
		Domain, Scope          *string
		PendingVerify          *bool `json:"pending_verify"`
		PendingSource          bool  `json:"pending_source"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if !json.Valid(body) || dec.Decode(&receipt) != nil || receipt.OpID != op.OpID {
		return false, true
	}
	ok := randomOpID.MatchString(receipt.OpID) && receipt.Action == op.Kind && receipt.Anchor == p.Anchor &&
		receipt.Scope != nil && receipt.Domain != nil && (p.Scope == "" || *receipt.Scope == p.Scope) &&
		(p.Domain == "" || *receipt.Domain == p.Domain) && receipt.PendingVerify != nil &&
		(*receipt.PendingVerify || op.Kind == outbox.KindHandoff && receipt.Status == "") &&
		(receipt.Status == "" || receipt.Status == "queued") && p.matchesInput(c.Input)
	return ok, !ok
}
