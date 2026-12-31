package compile

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/envelope"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/source"
	"github.com/Hebi8/hebi8-spine/internal/store"
)

const pendingSource = "pending_source"

type recordVerifier struct {
	cfg       *config.Config
	reader    source.Reader
	forgotten func() ([]source.ForgottenRef, error)
	scan      func() ([]source.SessionCandidate, error)
	sessions  map[source.SessionRef]source.MessageBatch
}

func newRecordVerifier(ctx context.Context, r source.Reader, cfg *config.Config) *recordVerifier {
	return &recordVerifier{cfg: cfg, reader: r,
		forgotten: sync.OnceValues(func() ([]source.ForgottenRef, error) { return r.ScanForgotten(ctx) }),
		scan:      sync.OnceValues(func() ([]source.SessionCandidate, error) { return r.ScanCandidates(ctx, 0) }),
		sessions:  make(map[source.SessionRef]source.MessageBatch),
	}
}

// A proven caller can only claim a call in its own transcript. An old hint or
// placeholder needs a complete search for the random operation ID on this node.
func (v *recordVerifier) candidates(ctx context.Context, op outbox.Op, nodeName string) ([]source.RecordCandidate, error) {
	bound := source.RecordCandidate{SessionCandidate: source.SessionCandidate{Ref: source.SessionRef{SourceID: v.reader.SourceID(), NodeID: op.NodeID, NodeName: nodeName, SessionKey: op.SessionKey}}}
	if locator, ok := v.reader.(source.RecordLocator); ok {
		if op.BoundCaller() {
			return []source.RecordCandidate{bound}, nil
		}
		return locator.FindRecordCandidates(ctx, op.NodeID, op.OpID)
	}
	// Adapters without indexed search must scan the complete candidate set.
	all, err := v.scan()
	if err != nil {
		return nil, err
	}
	var candidates []source.RecordCandidate
	for _, c := range all {
		if c.Ref.NodeID == op.NodeID && (!op.BoundCaller() || c.Ref.SessionKey == op.SessionKey) {
			candidates = append(candidates, source.RecordCandidate{SessionCandidate: c})
		}
	}
	if len(candidates) == 0 && op.BoundCaller() {
		candidates = append(candidates, bound)
	}
	return candidates, nil
}

// Search and re-read need not be at the same revision. A newer batch
// must still contain every exact hit at its address, including the op ID.
// This check establishes coverage only. matchesCall determines provenance.
func hitsPresent(hits []source.RecordHit, b source.MessageBatch, opID string) bool {
	for _, h := range hits {
		if b.Rev < h.Rev {
			return false
		}
		i, ok := slices.BinarySearchFunc(b.Messages, h.ID, func(m source.RawMessage, id int64) int { return cmp.Compare(m.ID, id) })
		if !ok {
			return false
		}
		m := b.Messages[i]
		if m.Truncated || m.CallsDropped != 0 {
			return false
		}
		if !strings.Contains(m.Text, opID) && !strings.Contains(m.Thinking, opID) && !slices.ContainsFunc(m.Calls, func(c source.ToolCall) bool {
			return strings.Contains(c.Input, opID) || strings.Contains(c.Output, opID)
		}) {
			return false
		}
	}
	return true
}

func (v *recordVerifier) load(ctx context.Context, c source.RecordCandidate) (source.MessageBatch, bool) {
	if b, ok := v.sessions[c.Ref]; ok && !slices.ContainsFunc(c.Hits, func(h source.RecordHit) bool { return h.Rev > b.Rev }) {
		return b, !b.Incomplete
	}
	b, err := v.reader.LoadMessages(ctx, c.Ref, 0, 0)
	if err != nil || b.Incomplete || b.Stale || b.Unavailable || len(b.Messages) == 0 {
		b.Incomplete = true
	}
	if b.Session != nil {
		ref := b.Session.Ref
		if ref.NodeID != "" && ref.NodeID != c.Ref.NodeID || ref.SessionKey != "" && ref.SessionKey != c.Ref.SessionKey {
			b.Incomplete = true
		}
	}
	for i, m := range b.Messages {
		if m.ID <= 0 || i > 0 && (m.Seq <= b.Messages[i-1].Seq || m.ID <= b.Messages[i-1].ID) {
			b.Incomplete = true
		}
		if v.reader.SourceID() == "h8c" {
			_, key := parseH8CAnchorNodeAndSession(m.Anchor)
			if key != c.Ref.SessionKey || !strings.HasSuffix(m.Anchor, "#id"+strconv.FormatInt(m.ID, 10)) {
				b.Incomplete = true
			}
		}
	}
	v.sessions[c.Ref] = b
	return b, !b.Incomplete
}

func (v *recordVerifier) binding(ctx context.Context, tx *sql.Tx, ref source.SessionRef, forgotten []source.ForgottenRef) (sessionBindingRow, bool, error) {
	b, _, err := loadSessionBinding(ctx, tx, ref.NodeID, ref.SessionKey)
	if err != nil {
		return b, false, err
	}
	if b.PersonaMode == "off" {
		return b, true, nil
	}
	for _, f := range forgotten {
		if f.NodeID == ref.NodeID && f.SessionKey == ref.SessionKey && (f.Purged || f.PendingForget) {
			return b, true, nil
		}
	}
	for _, prefix := range store.SessionAnchorPrefixes(ref.NodeID, ref.NodeName, ref.SessionKey, b.NodeName) {
		var hit int
		err := tx.QueryRowContext(ctx, "SELECT 1 FROM tombstones WHERE source_anchor=?", prefix).Scan(&hit)
		if err == nil {
			return b, true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return b, false, err
		}
	}
	return b, false, nil
}

type recordEvidence struct {
	session  source.SessionCandidate
	binding  sessionBindingRow
	messages []source.RawMessage // ends at the assistant message making the call
}

// A source error leaves the op in the inbox. Database errors abort the
// transaction. Only complete, attributable evidence can yield a terminal verdict.
func (v *recordVerifier) verify(ctx context.Context, tx *sql.Tx, it outbox.InboxItem, nowMs int64) (outbox.Op, string, error) {
	op, verdict, err := v.verifyOnce(ctx, tx, it)
	if err != nil {
		return op, verdict, err
	}
	if verdict == pendingSource && nowMs-it.ReceivedAt >= mcpBackbindTimeoutMs {
		return op, "source_verification_timeout", nil
	}
	return op, verdict, nil
}

func (v *recordVerifier) verifyOnce(ctx context.Context, tx *sql.Tx, it outbox.InboxItem) (outbox.Op, string, error) {
	op := it.Op
	p, valid := readQueuedRecord(op)
	if !valid {
		return op, "invalid_record", nil
	}
	if v.reader == nil {
		return op, pendingSource, nil
	}
	forgotten, err := v.forgotten()
	if err != nil {
		return op, pendingSource, nil
	}
	nodeName, _ := parseH8CAnchorNodeAndSession(p.Anchor)
	handoff := op.Kind == outbox.KindHandoff
	if op.Caller != nil && (op.Caller.PersonaMode == "off" || op.Caller.PersonaMode == "worker" && !handoff) {
		return op, "source_not_allowed", nil
	}
	if op.BoundCaller() {
		var closed int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM processed_ops WHERE op_id=? AND status='applied'`, op.ClosingID()).Scan(&closed)
		if err == nil {
			return op, "source_not_allowed", nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return op, "", err
		}
		b, blocked, err := v.binding(ctx, tx, source.SessionRef{NodeID: op.NodeID, NodeName: nodeName, SessionKey: op.SessionKey}, forgotten)
		if err != nil {
			return op, "", err
		}
		if blocked || b.PersonaMode == "worker" && !handoff {
			return op, "source_not_allowed", nil
		}
	}
	candidates, err := v.candidates(ctx, op, nodeName)
	if err != nil {
		return op, pendingSource, nil
	}
	var found *recordEvidence
	for _, candidate := range candidates {
		cand := candidate.SessionCandidate
		if candidate.ScannedSince > op.CreatedAt || cand.Ref.NodeID != op.NodeID || guard.ValidateSessionKey(cand.Ref.SessionKey) != nil {
			return op, pendingSource, nil
		}
		b, blocked, err := v.binding(ctx, tx, cand.Ref, forgotten)
		if err != nil {
			return op, "", err
		}
		if blocked {
			continue
		}
		batch, ok := v.load(ctx, candidate)
		if !ok || !hitsPresent(candidate.Hits, batch, op.OpID) {
			return op, pendingSource, nil
		}
		if batch.Session != nil {
			cand.Spawned = cand.Spawned || batch.Session.Spawned
			if cand.App == "" {
				cand.App = batch.Session.App
			}
		}
		var dropped, matchedHere bool
		for i, m := range batch.Messages {
			if m.Role != "assistant" || m.Sidechain != "" || m.Kind == "meta" {
				continue
			}
			dropped = dropped || m.CallsDropped != 0
			for _, call := range m.Calls {
				matched, conflict := p.matchesCall(op, call)
				if conflict {
					return op, pendingSource, nil
				}
				if !matched {
					continue
				}
				if m.Truncated || m.CallsDropped != 0 {
					return op, pendingSource, nil
				}
				matchedHere = true
				if found != nil {
					return op, "ambiguous_record_receipt", nil
				}
				if strings.TrimSpace(call.Output) == "" && b.PersonaMode == "" {
					return op, pendingSource, nil
				}
				found = &recordEvidence{session: cand, binding: b, messages: batch.Messages[:i+1]}
			}
		}
		// Without an index there is no way to exclude a dropped record
		// from an otherwise negative candidate. A different, complete
		// message carrying the original receipt is sufficient in this session.
		if len(candidate.Hits) == 0 && dropped && !matchedHere {
			return op, pendingSource, nil
		}
	}
	if found == nil {
		return op, pendingSource, nil
	}
	b, cand := found.binding, found.session
	if (cand.Spawned || b.PersonaMode == "worker") && !handoff {
		return op, "source_not_allowed", nil
	}
	// A placeholder carries no trusted generation. Only after the
	// original receipt identifies its source can we exclude a pre-reopen
	// write. Compare the node's own event times, never Hub receipt time.
	if !op.BoundCaller() && b.Scope != "" {
		beforeReopen, err := hasPreReopenOffBinding(ctx, tx, op.NodeID, cand.Ref.SessionKey, op.CreatedAt)
		if err != nil {
			return op, "", err
		}
		if beforeReopen {
			return op, "source_not_allowed", nil
		}
	}
	// The session_bindings table has one row per native key. A later
	// re-entry can change its route while an earlier, already bound write
	// is waiting for the archive. Keep the Hook at call time for that same
	// proven source. Unbound and legacy writes use the verified destination.
	if op.BoundCaller() && (op.Caller.HookBound || b.Scope == "") {
		b.Scope, b.Domain = op.Caller.Scope, op.Caller.Domain
	}
	if b.Scope == "" && op.Caller != nil {
		return op, pendingSource, nil
	}
	clean := envelope.ProcessSession(found.messages, v.cfg, envelope.SessionOptions{SessionApp: cand.App, PersonaMode: b.PersonaMode})
	if clean.SkipQuiet {
		return op, "source_not_allowed", nil
	}
	key := cand.Ref.SessionKey
	var rewritten outbox.Op
	if handoff {
		m := found.messages[len(found.messages)-1]
		if guard.ValidateAnchor(m.Anchor, false) != nil {
			return op, pendingSource, nil
		}
		var h outbox.HandoffPayload
		if err := json.Unmarshal(op.Payload, &h); err != nil {
			return op, "invalid_record", nil
		}
		h.Anchor = m.Anchor
		rewritten = op
		rewritten.SessionKey = key
		rewritten.Payload, err = outbox.MarshalPayload(h)
		if err != nil {
			return op, "", err
		}
	} else {
		var reason string
		rewritten, reason = authorize(op, p, clean.Messages[:len(clean.Messages)-1], key, v.cfg)
		if reason != "" {
			return op, reason, nil
		}
	}
	return reconcileDestination(ctx, tx, v.cfg, rewritten, b)
}

// Recompute only inferred fields from the actual source, in the same
// transaction as the anchor. Legacy payloads without inference flags keep
// their explicit values subject to the same visibility checks.
func reconcileDestination(ctx context.Context, tx *sql.Tx, cfg *config.Config, op outbox.Op, b sessionBindingRow) (outbox.Op, string, error) {
	var domain, scope string
	var targetQuery, targetKey string
	var payload any
	var domainInferred, scopeInferred bool
	switch op.Kind {
	case outbox.KindRule:
		var p outbox.RulePayload
		if err := json.Unmarshal(op.Payload, &p); err != nil {
			return op, "invalid_record", nil
		}
		domain, scope, domainInferred = p.Domain, p.ScopeFilter, p.DomainInferred
		payload = &p
		targetQuery, targetKey = "SELECT domain FROM slot_rules WHERE slot_key=?", p.SlotKey
	case outbox.KindNote:
		var p outbox.NotePayload
		if err := json.Unmarshal(op.Payload, &p); err != nil {
			return op, "invalid_record", nil
		}
		domain, scope, domainInferred, scopeInferred = p.Domain, p.Scope, p.DomainInferred, p.ScopeInferred
		payload = &p
		if p.SupersedesID != "" {
			targetQuery, targetKey = "SELECT domain FROM event_notes WHERE id=?", p.SupersedesID
		}
	case outbox.KindHandoff:
		var p outbox.HandoffPayload
		if err := json.Unmarshal(op.Payload, &p); err != nil {
			return op, "invalid_record", nil
		}
		domain, scope, domainInferred, scopeInferred = p.Domain, p.Scope, p.DomainInferred, p.ScopeInferred
		payload = &p
		targetQuery, targetKey = "SELECT domain FROM open_works WHERE work_key=?", p.WorkKey
	case outbox.KindRetract:
		var p outbox.RetractPayload
		if err := json.Unmarshal(op.Payload, &p); err != nil {
			return op, "invalid_record", nil
		}
		if key, ok := strings.CutPrefix(p.TargetID, "slot:"); ok {
			targetQuery, targetKey = "SELECT domain FROM slot_rules WHERE slot_key=?", key
		} else {
			targetQuery, targetKey = "SELECT domain FROM event_notes WHERE id=?", p.TargetID
		}
	case outbox.KindProposal:
		var p outbox.ProposalPayload
		if err := json.Unmarshal(op.Payload, &p); err != nil {
			return op, "invalid_record", nil
		}
		targetQuery, targetKey = "SELECT domain FROM proposals WHERE id=?", p.TargetID
	}
	if scopeInferred {
		scope = b.Scope
	}
	if domainInferred {
		domain = b.Domain
	}
	allowed := func(d string) bool {
		return cfg.HasDomain(d) && (b.Scope == "" || cfg.IsDomainVisible(b.Scope, d)) && (op.Caller == nil || !op.BoundCaller() && len(op.Caller.VisibleDomains) == 0 || slices.Contains(op.Caller.VisibleDomains, d))
	}
	if targetQuery != "" {
		var existing string
		err := tx.QueryRowContext(ctx, targetQuery, targetKey).Scan(&existing)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return op, "", err
		}
		if err == nil && !allowed(existing) {
			return op, "domain_not_visible", nil
		}
	}
	if payload == nil {
		return op, "", nil
	}
	if domain == "" || scope == "" && op.Kind != outbox.KindRule {
		return op, pendingSource, nil
	}
	if !allowed(domain) || scope != "" && scope != "*" && !cfg.IsDomainVisible(scope, domain) {
		return op, "domain_not_visible", nil
	}
	switch p := payload.(type) {
	case *outbox.RulePayload:
		p.Domain = domain
	case *outbox.NotePayload:
		p.Domain, p.Scope = domain, scope
	case *outbox.HandoffPayload:
		p.Domain, p.Scope = domain, scope
	}
	raw, err := outbox.MarshalPayload(payload)
	op.Payload = raw
	return op, "", err
}

const maxPreReopenGenerations = 64

// hasPreReopenOffBinding reports whether the session was bound at or after createdAt
// and has an applied "off" binding in any historical generation (0..maxPreReopenGenerations-1).
// Stops early once a generation g > 0 has no interactive, worker, or off binding recorded.
func hasPreReopenOffBinding(ctx context.Context, tx *sql.Tx, nodeID, sessionKey string, createdAt int64) (bool, error) {
	var reboundAtOrAfter bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM session_bindings WHERE node_id=? AND session_key=? AND bound_at>=?)`,
		nodeID, sessionKey, createdAt,
	).Scan(&reboundAtOrAfter); err != nil || !reboundAtOrAfter {
		return false, err
	}
	metaKey := "session_off_at:" + nodeID + ":" + sessionKey
	var offVal string
	if mErr := tx.QueryRowContext(ctx, `SELECT v FROM meta WHERE k = ?`, metaKey).Scan(&offVal); mErr == nil {
		if lastOffAt, pErr := strconv.ParseInt(strings.TrimSpace(offVal), 10, 64); pErr == nil && lastOffAt > 0 {
			return true, nil
		}
	} else if !errors.Is(mErr, sql.ErrNoRows) {
		return false, mErr
	}
	for g := 0; g < maxPreReopenGenerations; g++ {
		offID := outbox.BindingID(nodeID, sessionKey, "off", g)
		interactiveID := outbox.BindingID(nodeID, sessionKey, "interactive", g)
		workerID := outbox.BindingID(nodeID, sessionKey, "worker", g)
		var appliedOff, anyGen bool
		if err := tx.QueryRowContext(ctx, `SELECT
		  EXISTS(SELECT 1 FROM processed_ops WHERE op_id=? AND status='applied'),
		  EXISTS(SELECT 1 FROM processed_ops WHERE op_id IN (?,?,?))`,
			offID, offID, interactiveID, workerID,
		).Scan(&appliedOff, &anyGen); err != nil {
			return false, err
		}
		if appliedOff {
			return true, nil
		}
		if g > 0 && !anyGen {
			break
		}
	}
	return false, nil
}
