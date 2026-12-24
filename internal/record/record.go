package record

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

// Request is the shared 5-action explicit write contract for CLI `h8s record` and MCP `h8s_record`.
type Request struct {
	Action string `json:"action"` // "rule" | "note" | "handoff" | "retract" | "proposal"

	// Context metadata
	Caller         *outbox.Caller `json:"-"`
	Origin         string         `json:"-"` // "cli" | "mcp"
	NodeID         string         `json:"-"`
	NodeName       string         `json:"-"`
	SessionKey     string         `json:"-"`
	NowMs          int64          `json:"-"`
	ScopeInferred  bool           `json:"-"`
	DomainInferred bool           `json:"-"`

	// Shared optional overrides
	Scope      string `json:"scope,omitempty"`
	Domain     string `json:"domain,omitempty"`
	Anchor     string `json:"anchor,omitempty"`
	HumanQuote string `json:"human_quote,omitempty"`

	// rule fields
	SlotKey     string `json:"slot_key,omitempty"`
	Category    string `json:"category,omitempty"`
	ScopeFilter string `json:"scope_filter,omitempty"`
	Statement   string `json:"statement,omitempty"`
	Premise     string `json:"premise,omitempty"`

	// note fields
	Kind         string `json:"kind,omitempty"`
	StatusTag    string `json:"status_tag,omitempty"`
	Title        string `json:"title,omitempty"`
	Decision     string `json:"decision,omitempty"`
	TechWhy      string `json:"tech_why,omitempty"`
	PainSummary  string `json:"pain_summary,omitempty"`
	SupersedesID string `json:"supersedes_id,omitempty"`

	// handoff fields
	WorkKey  string `json:"work_key,omitempty"`
	Summary  string `json:"summary,omitempty"`
	NextStep string `json:"next_step,omitempty"`
	Status   string `json:"status,omitempty"`
	Actor    string `json:"actor,omitempty"`

	// retract & proposal fields
	TargetID          string `json:"target_id,omitempty"`
	Reason            string `json:"reason,omitempty"`
	Verdict           string `json:"verdict,omitempty"`
	ExpectedCreatedAt int64  `json:"expected_created_at,omitempty"`
}

// Result is returned after validating and appending an explicit record op to outbox.jsonl.
type Result struct {
	OpID          string `json:"op_id"`
	Action        string `json:"action"`
	Anchor        string `json:"anchor"`
	Scope         string `json:"scope"`
	Domain        string `json:"domain"`
	PendingVerify bool   `json:"pending_verify"`
	PendingSource bool   `json:"pending_source,omitempty"`
	Status        string `json:"status"`
	Reason        string `json:"reason,omitempty"`
}

// Execute validates req via internal/guard and current snapshot+outbox state (including the
// 250-token redline+intentional budget), generates the provenance anchor, and appends to
// outbox.jsonl under outbox.lock with fsync=true.
func Execute(ctx context.Context, paths config.Paths, cfg *config.Config, reader *spine.Reader, req Request) (Result, error) {
	if req.NowMs <= 0 {
		req.NowMs = time.Now().UnixMilli()
	}
	if req.Origin == "" {
		req.Origin = outbox.OriginCLI
	}
	if req.Scope == "" && req.Origin != outbox.OriginMCP {
		req.Scope = "workspace:general"
	}

	nodeAnchor := req.NodeName
	if nodeAnchor == "" {
		nodeAnchor = req.NodeID
	}
	if nodeAnchor == "" {
		nodeAnchor = "local"
	}

	var anchor string
	var cliAnchor string
	var customAnchor string
	allowPendingMCP := false
	switch req.Origin {
	case outbox.OriginCLI:
		cliAnchor = fmt.Sprintf("cli://%s@t%d", nodeAnchor, req.NowMs)
		anchor = cliAnchor
		if ca := strings.TrimSpace(req.Anchor); ca != "" {
			if req.Action != outbox.KindNote && req.Action != outbox.KindRule {
				return Result{}, fmt.Errorf("--anchor override is only supported for note and rule actions (got %q)", req.Action)
			}
			if err := guard.ValidateAuthorityAnchor(ca, false); err != nil {
				return Result{}, fmt.Errorf("invalid cli anchor: %w", err)
			}
			customAnchor = ca
			anchor = ca
		}
	case outbox.OriginMCP:
		req.SessionKey = strings.TrimSpace(req.SessionKey)
		if err := guard.ValidateSessionKey(req.SessionKey); err != nil {
			return Result{}, fmt.Errorf("mcp record requires valid session_key: %w", err)
		}
		anchor = fmt.Sprintf("h8c://%s/%s@t%d", nodeAnchor, req.SessionKey, req.NowMs)
		allowPendingMCP = true
	default:
		return Result{}, fmt.Errorf("invalid record origin %q", req.Origin)
	}

	// Resolve domain if not explicitly provided.
	domain := strings.TrimSpace(req.Domain)
	if domain == "" && req.Origin != outbox.OriginMCP {
		resolved, err := cfg.ResolveDomain(req.Scope, "")
		if err != nil {
			return Result{}, err
		}
		domain = resolved
	} else if domain != "" && !cfg.HasDomain(domain) {
		return Result{}, fmt.Errorf("domain %q is not in configured domains %v", domain, cfg.Domains)
	}

	if err := guard.ValidateNoSecrets("human_quote", req.HumanQuote); err != nil {
		return Result{}, err
	}

	op := outbox.Op{
		V:          outbox.EnvelopeVersion,
		Caller:     req.Caller,
		OpID:       outbox.NewOpID("op"),
		Kind:       req.Action,
		Origin:     req.Origin,
		NodeID:     req.NodeID,
		SessionKey: req.SessionKey,
		CreatedAt:  req.NowMs,
		HumanQuote: req.HumanQuote,
	}

	switch req.Action {
	case outbox.KindRule:
		req.SlotKey = strings.TrimSpace(req.SlotKey)
		if req.SlotKey == "" {
			return Result{}, fmt.Errorf("rule action requires slot_key")
		}
		switch req.Category {
		case "redline", "intentional", "lexicon", "preference":
		default:
			return Result{}, fmt.Errorf("rule category must be one of redline|intentional|lexicon|preference (got %q)", req.Category)
		}
		if strings.TrimSpace(req.Statement) == "" {
			return Result{}, fmt.Errorf("rule action requires non-empty statement")
		}
		scopeFilter := strings.TrimSpace(req.ScopeFilter)
		if scopeFilter == "" {
			scopeFilter = "*"
		}
		if err := guard.ValidateAuthorityAnchor(anchor, allowPendingMCP); err != nil {
			return Result{}, err
		}
		if err := guard.ValidateRuneCount("slot_rules.statement", req.Statement, cfg.Quotas.SlotStatementMaxRunes); err != nil {
			return Result{}, err
		}
		if err := guard.ValidateRuneCount("slot_rules.premise", req.Premise, cfg.Quotas.SlotPremiseMaxRunes); err != nil {
			return Result{}, err
		}
		if err := guard.ValidateSlotRuleAntiStaleness(req.Category, req.Statement, req.Premise); err != nil {
			return Result{}, err
		}

		// Load current read state (snapshot + outbox) to enforce active count and redline 250-token budget.
		// Unverified MCP rules never crowd out confirmed/CLI authoritative redlines.
		if reader != nil {
			st, err := reader.LoadState(ctx, req.NowMs)
			if err != nil {
				return Result{}, fmt.Errorf("load state for rule budget check: %w", err)
			}
			activeRules := st.ActiveRedlineRules(req.Origin == outbox.OriginMCP)
			alreadyActive := false
			for _, r := range activeRules {
				if r.SlotKey == req.SlotKey {
					alreadyActive = true
					break
				}
			}
			if !alreadyActive && cfg.Quotas.SlotActiveMaxCount > 0 && len(activeRules)+1 > cfg.Quotas.SlotActiveMaxCount {
				return Result{}, fmt.Errorf("slot_rules active count quota exceeded: %d > max %d", len(activeRules)+1, cfg.Quotas.SlotActiveMaxCount)
			}
			if _, err := guard.ValidateRedlineBudget(cfg, activeRules, guard.RedlineRule{
				SlotKey:     req.SlotKey,
				Domain:      domain,
				Category:    req.Category,
				ScopeFilter: scopeFilter,
				Statement:   req.Statement,
				Active:      true,
			}); err != nil {
				return Result{}, err
			}
		}

		payload, err := outbox.MarshalPayload(outbox.RulePayload{
			DomainInferred:  req.DomainInferred,
			SlotKey:         req.SlotKey,
			Domain:          domain,
			Category:        req.Category,
			ScopeFilter:     scopeFilter,
			Statement:       req.Statement,
			Premise:         req.Premise,
			AuthorityAnchor: anchor,
			DecidedAt:       req.NowMs,
		})
		if err != nil {
			return Result{}, err
		}
		op.Payload = payload

	case outbox.KindNote:
		if strings.TrimSpace(req.Title) == "" || strings.TrimSpace(req.Decision) == "" {
			return Result{}, fmt.Errorf("note action requires non-empty title and decision")
		}
		kind := strings.TrimSpace(req.Kind)
		if kind == "" {
			kind = "decision"
		}
		switch kind {
		case "decision", "pitfall", "exploration", "milestone":
		default:
			return Result{}, fmt.Errorf("invalid note kind %q", kind)
		}
		statusTag := strings.TrimSpace(req.StatusTag)
		if statusTag == "" {
			statusTag = "decided"
		}
		switch statusTag {
		case "decided", "implemented_unverified", "proposed_unconfirmed", "abandoned_dead_end", "paused_by_context":
		default:
			return Result{}, fmt.Errorf("invalid note status_tag %q", statusTag)
		}
		if err := guard.ValidateRuneCount("event_notes.title", req.Title, cfg.Quotas.NoteTitleMaxRunes); err != nil {
			return Result{}, err
		}
		if err := guard.ValidateRuneCount("event_notes.decision", req.Decision, cfg.Quotas.NoteDecisionMaxRunes); err != nil {
			return Result{}, err
		}
		if err := guard.ValidateRuneCount("event_notes.tech_why", req.TechWhy, cfg.Quotas.NoteTechWhyMaxRunes); err != nil {
			return Result{}, err
		}
		if err := guard.ValidateRuneCount("event_notes.human_quote", req.HumanQuote, cfg.Quotas.NoteHumanQuoteMaxRunes); err != nil {
			return Result{}, err
		}
		if err := guard.ValidateRuneCount("event_notes.premise", req.Premise, cfg.Quotas.NotePremiseMaxRunes); err != nil {
			return Result{}, err
		}
		if err := guard.ValidateRuneCount("event_notes.pain_summary", req.PainSummary, cfg.Quotas.NotePainSummaryMaxRunes); err != nil {
			return Result{}, err
		}
		for f, v := range map[string]string{
			"title":        req.Title,
			"decision":     req.Decision,
			"tech_why":     req.TechWhy,
			"human_quote":  req.HumanQuote,
			"premise":      req.Premise,
			"pain_summary": req.PainSummary,
		} {
			if err := guard.ValidateNoSecrets("event_notes."+f, v); err != nil {
				return Result{}, err
			}
		}
		if err := guard.ValidateAnchor(anchor, allowPendingMCP); err != nil {
			return Result{}, err
		}
		noteAnchors := []string{anchor}
		authAnchor := ""
		if req.Origin == outbox.OriginCLI && customAnchor != "" {
			noteAnchors = []string{customAnchor}
			if cliAnchor != "" && cliAnchor != customAnchor {
				noteAnchors = append(noteAnchors, cliAnchor)
			}
			if statusTag == "decided" {
				if err := guard.ValidateAuthorityAnchor(cliAnchor, false); err != nil {
					return Result{}, err
				}
				authAnchor = cliAnchor
			}
		} else if statusTag == "decided" {
			if err := guard.ValidateAuthorityAnchor(anchor, allowPendingMCP); err != nil {
				return Result{}, err
			}
			authAnchor = anchor
		}
		actorKind := "human"
		if req.Origin == outbox.OriginMCP {
			actorKind = "main_agent"
		}
		dayLocal := time.UnixMilli(req.NowMs).In(cfg.Location()).Format("2006-01-02")
		payload, err := outbox.MarshalPayload(outbox.NotePayload{
			OccurredAt:      req.NowMs,
			DayLocal:        dayLocal,
			Scope:           req.Scope,
			Domain:          domain,
			ScopeInferred:   req.ScopeInferred,
			DomainInferred:  req.DomainInferred,
			Kind:            kind,
			StatusTag:       statusTag,
			ActorKind:       actorKind,
			NodeID:          req.NodeID,
			Title:           req.Title,
			Decision:        req.Decision,
			TechWhy:         req.TechWhy,
			HumanQuote:      req.HumanQuote,
			Premise:         req.Premise,
			PainSummary:     req.PainSummary,
			Anchors:         noteAnchors,
			AuthorityAnchor: authAnchor,
			SupersedesID:    strings.TrimSpace(req.SupersedesID),
		})
		if err != nil {
			return Result{}, err
		}
		op.Payload = payload

	case outbox.KindHandoff:
		req.WorkKey = strings.TrimSpace(req.WorkKey)
		if req.WorkKey == "" {
			return Result{}, fmt.Errorf("handoff action requires work_key")
		}
		if strings.TrimSpace(req.Summary) == "" {
			return Result{}, fmt.Errorf("handoff action requires non-empty summary")
		}
		status := strings.TrimSpace(req.Status)
		if status == "" {
			status = "open"
		}
		if status != "open" && status != "done" {
			return Result{}, fmt.Errorf("handoff status must be open|done (got %q)", status)
		}
		if err := guard.ValidateRuneCount("open_works.summary", req.Summary, cfg.Quotas.OpenWorkSummaryMaxRunes); err != nil {
			return Result{}, err
		}
		if err := guard.ValidateRuneCount("open_works.next_step", req.NextStep, cfg.Quotas.OpenWorkNextStepMaxRunes); err != nil {
			return Result{}, err
		}
		if err := guard.ValidateNoSecrets("open_works.summary", req.Summary); err != nil {
			return Result{}, err
		}
		if err := guard.ValidateNoSecrets("open_works.next_step", req.NextStep); err != nil {
			return Result{}, err
		}
		if err := guard.ValidateAnchor(anchor, true); err != nil {
			return Result{}, err
		}
		actor := strings.TrimSpace(req.Actor)
		if actor == "" {
			if req.Origin == outbox.OriginMCP {
				actor = "agent"
			} else {
				actor = "human"
			}
		}
		payload, err := outbox.MarshalPayload(outbox.HandoffPayload{
			ScopeInferred: req.ScopeInferred, DomainInferred: req.DomainInferred,
			WorkKey:   req.WorkKey,
			Scope:     req.Scope,
			Domain:    domain,
			NodeID:    nodeAnchor,
			Actor:     actor,
			Summary:   req.Summary,
			NextStep:  req.NextStep,
			Anchor:    anchor,
			UpdatedAt: req.NowMs,
			Status:    status,
		})
		if err != nil {
			return Result{}, err
		}
		op.Payload = payload

	case outbox.KindRetract:
		req.TargetID = strings.TrimSpace(req.TargetID)
		if req.TargetID == "" {
			return Result{}, fmt.Errorf("retract action requires target_id (note ID or slot:<slot_key>)")
		}
		if err := guard.ValidateAuthorityAnchor(anchor, allowPendingMCP); err != nil {
			return Result{}, err
		}
		if err := guard.ValidateRuneCount("retract.reason", req.Reason, cfg.Quotas.NoteRetractedReasonMaxRunes); err != nil {
			return Result{}, err
		}
		if err := guard.ValidateNoSecrets("retract.reason", req.Reason); err != nil {
			return Result{}, err
		}
		payload, err := outbox.MarshalPayload(outbox.RetractPayload{
			TargetID:        req.TargetID,
			Reason:          req.Reason,
			AuthorityAnchor: anchor,
			DecidedAt:       req.NowMs,
		})
		if err != nil {
			return Result{}, err
		}
		op.Payload = payload

	case outbox.KindProposal:
		req.TargetID = strings.TrimSpace(req.TargetID)
		if req.TargetID == "" {
			return Result{}, fmt.Errorf("proposal action requires target_id")
		}
		if req.Verdict != "approve" && req.Verdict != "reject" {
			return Result{}, fmt.Errorf("proposal action requires verdict approve|reject (got %q)", req.Verdict)
		}
		if req.ExpectedCreatedAt <= 0 {
			return Result{}, fmt.Errorf("proposal action requires expected_created_at > 0")
		}
		if err := guard.ValidateAuthorityAnchor(anchor, allowPendingMCP); err != nil {
			return Result{}, err
		}
		if err := guard.ValidateRuneCount("proposals.resolution_note", req.Reason, cfg.Quotas.ProposalResolutionMaxRunes); err != nil {
			return Result{}, err
		}
		if err := guard.ValidateNoSecrets("proposals.resolution_note", req.Reason); err != nil {
			return Result{}, err
		}
		payload, err := outbox.MarshalPayload(outbox.ProposalPayload{
			TargetID:          req.TargetID,
			Verdict:           req.Verdict,
			ExpectedCreatedAt: req.ExpectedCreatedAt,
			Reason:            req.Reason,
			ResolutionAnchor:  anchor,
			ResolvedAt:        req.NowMs,
		})
		if err != nil {
			return Result{}, err
		}
		op.Payload = payload

	default:
		return Result{}, fmt.Errorf("unsupported record action %q (expected rule|note|handoff|retract|proposal)", req.Action)
	}

	// Explicit records MUST fsync under outbox.lock.
	if err := outbox.Append(paths.OutboxLock(), paths.OutboxFile(), op, true); err != nil {
		return Result{}, err
	}

	return Result{
		OpID:          op.OpID,
		Action:        req.Action,
		Anchor:        anchor,
		Scope:         req.Scope,
		Domain:        domain,
		PendingVerify: req.Origin == outbox.OriginMCP,
		PendingSource: req.Origin == outbox.OriginMCP && !op.BoundCaller(),
		Status:        "queued",
	}, nil
}
