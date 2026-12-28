package spine

import (
	"encoding/json"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
)

func applyOutboxOverlay(st *State, ops []outbox.Op, cfg *config.Config) {
	if len(ops) == 0 {
		return
	}
	ruleIdx := make(map[string]int, len(st.SlotRules))
	for i, sr := range st.SlotRules {
		ruleIdx[sr.SlotKey] = i
	}
	workIdx := make(map[string]int, len(st.OpenWorks))
	for i, ow := range st.OpenWorks {
		workIdx[ow.WorkKey] = i
	}
	noteIdx := make(map[string]int, len(st.EventNotes))
	for i, n := range st.EventNotes {
		noteIdx[n.ID] = i
	}
	propIdx := make(map[string]int, len(st.Proposals))
	for i, p := range st.Proposals {
		propIdx[p.ID] = i
	}

	loc := time.UTC
	if cfg != nil {
		loc = cfg.Location()
	}

	// An off Hook can arrive after a pending write, and can itself be
	// reconciled before compile has finished verifying the write.
	binds := make(map[string]bool)
	for _, op := range ops {
		if op.Origin == outbox.OriginHook && op.Kind == outbox.KindSessionBind {
			binds[op.OpID] = true
		}
	}

	for _, op := range ops {
		if _, reconciled := st.ProcessedOps[op.OpID]; reconciled {
			continue
		}
		st.PendingOutboxCount++
		pendingVerify := op.Origin == outbox.OriginMCP
		// Unknown callers have no safe projection. A handoff is a replacement
		// (including status=done), so also wait for its source receipt.
		if pendingVerify {
			if !op.BoundCaller() || op.Caller.PersonaMode != "interactive" || op.Kind == outbox.KindHandoff {
				continue
			}
			off := op.ClosingID()
			if binds[off] || st.ProcessedOps[off].Status == "applied" {
				continue
			}
		}

		mayProject := func(domain string) bool { return !pendingVerify || slices.Contains(op.Caller.VisibleDomains, domain) }
		switch op.Kind {
		case outbox.KindRule:
			var p outbox.RulePayload
			if err := json.Unmarshal(op.Payload, &p); err != nil || p.SlotKey == "" || !mayProject(p.Domain) {
				continue
			}
			if p.ScopeFilter == "" {
				p.ScopeFilter = "*"
			}
			if p.DecidedAt <= 0 {
				p.DecidedAt = op.CreatedAt
			}
			if idx, ok := ruleIdx[p.SlotKey]; ok {
				existing := st.SlotRules[idx]
				if !mayProject(existing.Domain) {
					continue
				}
				if pendingVerify && !existing.PendingVerify && existing.Active {
					// Never overwrite an authoritative active rule with an unverified MCP proposal;
					// preserve original authoritative text and attach pending edit hint.
					if p.Domain == existing.Domain && p.DecidedAt >= existing.DecidedAt {
						st.SlotRules[idx].PendingStatement = p.Statement
					}
				} else if p.DecidedAt > existing.DecidedAt || (p.DecidedAt == existing.DecidedAt && existing.Active) {
					prev := existing.PreviousStatement
					if p.Domain != existing.Domain || (!existing.Active && existing.Statement == "[redacted]") {
						prev = ""
					} else if p.Statement != existing.Statement {
						prev = existing.Statement
					}
					st.SlotRules[idx] = SlotRule{
						SlotKey:           p.SlotKey,
						Domain:            p.Domain,
						Category:          p.Category,
						ScopeFilter:       p.ScopeFilter,
						Statement:         p.Statement,
						Premise:           p.Premise,
						PreviousStatement: prev,
						AuthorityAnchor:   p.AuthorityAnchor,
						DecidedAt:         p.DecidedAt,
						Active:            true,
						PendingVerify:     pendingVerify,
					}
				}
			} else {
				ruleIdx[p.SlotKey] = len(st.SlotRules)
				st.SlotRules = append(st.SlotRules, SlotRule{
					SlotKey:         p.SlotKey,
					Domain:          p.Domain,
					Category:        p.Category,
					ScopeFilter:     p.ScopeFilter,
					Statement:       p.Statement,
					Premise:         p.Premise,
					AuthorityAnchor: p.AuthorityAnchor,
					DecidedAt:       p.DecidedAt,
					Active:          true,
					PendingVerify:   pendingVerify,
				})
			}

		case outbox.KindNote:
			var p outbox.NotePayload
			if err := json.Unmarshal(op.Payload, &p); err != nil || p.Title == "" || !mayProject(p.Domain) {
				continue
			}
			occ := p.OccurredAt
			if occ <= 0 {
				occ = op.CreatedAt
			}
			day := p.DayLocal
			if day == "" {
				day = time.UnixMilli(occ).In(loc).Format("2006-01-02")
			}
			id := p.ID
			if id == "" {
				id = "pending_" + op.OpID
			}
			n := EventNote{
				ID:              id,
				OccurredAt:      occ,
				DayLocal:        day,
				SealedAt:        op.CreatedAt,
				Scope:           p.Scope,
				Domain:          p.Domain,
				Kind:            p.Kind,
				StatusTag:       p.StatusTag,
				ActorKind:       p.ActorKind,
				NodeID:          p.NodeID,
				AuthorModel:     p.AuthorModel,
				Title:           p.Title,
				Decision:        p.Decision,
				TechWhy:         p.TechWhy,
				HumanQuote:      p.HumanQuote,
				Premise:         p.Premise,
				PainSummary:     p.PainSummary,
				Anchors:         p.Anchors,
				AuthorityAnchor: p.AuthorityAnchor,
				SupersedesID:    p.SupersedesID,
				PendingVerify:   pendingVerify,
			}
			if idx, ok := noteIdx[id]; ok {
				st.EventNotes[idx] = n
			} else {
				noteIdx[id] = len(st.EventNotes)
				st.EventNotes = append(st.EventNotes, n)
			}

		case outbox.KindHandoff:
			var p outbox.HandoffPayload
			if err := json.Unmarshal(op.Payload, &p); err != nil || p.WorkKey == "" || !mayProject(p.Domain) {
				continue
			}
			upd := p.UpdatedAt
			if upd <= 0 {
				upd = op.CreatedAt
			}
			status := p.Status
			if status == "" {
				status = "open"
			}
			ow := OpenWork{
				WorkKey:   p.WorkKey,
				Scope:     p.Scope,
				Domain:    p.Domain,
				NodeID:    p.NodeID,
				Actor:     p.Actor,
				Summary:   p.Summary,
				NextStep:  p.NextStep,
				Anchor:    p.Anchor,
				UpdatedAt: upd,
				Status:    status,
			}
			if idx, ok := workIdx[p.WorkKey]; ok {
				if upd >= st.OpenWorks[idx].UpdatedAt {
					st.OpenWorks[idx] = ow
				}
			} else {
				workIdx[p.WorkKey] = len(st.OpenWorks)
				st.OpenWorks = append(st.OpenWorks, ow)
			}

		case outbox.KindRetract:
			var p outbox.RetractPayload
			if err := json.Unmarshal(op.Payload, &p); err != nil || p.TargetID == "" {
				continue
			}
			dec := p.DecidedAt
			if dec <= 0 {
				dec = op.CreatedAt
			}
			if strings.HasPrefix(p.TargetID, "slot:") {
				key := strings.TrimPrefix(p.TargetID, "slot:")
				if idx, ok := ruleIdx[key]; ok && dec >= st.SlotRules[idx].DecidedAt && mayProject(st.SlotRules[idx].Domain) {
					if pendingVerify {
						// Unverified MCP retract MUST NOT deactivate or hide an authoritative rule.
						st.SlotRules[idx].PendingRetract = true
					} else {
						st.SlotRules[idx].Active = false
						st.SlotRules[idx].DecidedAt = dec
						st.SlotRules[idx].AuthorityAnchor = p.AuthorityAnchor
					}
				}
			} else if idx, ok := noteIdx[p.TargetID]; ok && !st.EventNotes[idx].Redacted && mayProject(st.EventNotes[idx].Domain) {
				if pendingVerify {
					// Unverified MCP retract MUST NOT hide an authoritative event_note.
					st.EventNotes[idx].PendingRetract = true
					st.EventNotes[idx].PendingRetractReason = p.Reason
				} else {
					st.EventNotes[idx].Retracted = true
					st.EventNotes[idx].RetractedReason = p.Reason
				}
			}

		case outbox.KindProposal:
			var p outbox.ProposalPayload
			if err := json.Unmarshal(op.Payload, &p); err != nil || p.TargetID == "" {
				continue
			}
			if idx, ok := propIdx[p.TargetID]; ok && mayProject(st.Proposals[idx].Domain) && st.Proposals[idx].Status == "pending" && st.Proposals[idx].CreatedAt == p.ExpectedCreatedAt {
				if pendingVerify {
					st.Proposals[idx].PendingVerify = true
					st.Proposals[idx].ResolutionNote = p.Reason
				} else {
					if p.Verdict == "approve" {
						st.Proposals[idx].Status = "approved"
					} else if p.Verdict == "reject" {
						st.Proposals[idx].Status = "rejected"
					}
					st.Proposals[idx].ResolutionNote = p.Reason
					st.Proposals[idx].ResolutionAnchor = p.ResolutionAnchor
				}
			}

		case outbox.KindCoreEdit:
			var p outbox.CoreEditPayload
			if err := json.Unmarshal(op.Payload, &p); err != nil || p.TargetFile == "" || p.TargetFile == "root.md" {
				continue
			}
			st.CoreFiles[p.TargetFile] = CoreFile{
				Name:      p.TargetFile,
				Content:   p.Content,
				UpdatedAt: p.UpdatedAt,
			}
		}
	}

	// Keep notes sorted newest-first and open works sorted newest-first for deterministic output.
	sort.SliceStable(st.EventNotes, func(i, j int) bool {
		if st.EventNotes[i].OccurredAt != st.EventNotes[j].OccurredAt {
			return st.EventNotes[i].OccurredAt > st.EventNotes[j].OccurredAt
		}
		return st.EventNotes[i].ID < st.EventNotes[j].ID
	})
	sort.SliceStable(st.OpenWorks, func(i, j int) bool {
		if st.OpenWorks[i].UpdatedAt != st.OpenWorks[j].UpdatedAt {
			return st.OpenWorks[i].UpdatedAt > st.OpenWorks[j].UpdatedAt
		}
		return st.OpenWorks[i].WorkKey < st.OpenWorks[j].WorkKey
	})
}

// SupersededNoteIDs returns the set of old note IDs hidden by a valid (non-retracted, non-redacted)
// status_tag == "decided" note via supersedes_id (supersedes authority gate, doc 01 §I.4 & doc 02 §II Step 4).
func SupersededNoteIDs(notes []EventNote) map[string]bool {
	out := make(map[string]bool)
	for _, n := range notes {
		if n.SupersedesID != "" && !n.Retracted && !n.Redacted && !n.PendingVerify && n.StatusTag == "decided" {
			out[n.SupersedesID] = true
		}
	}
	return out
}
