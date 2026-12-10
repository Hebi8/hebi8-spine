package compile

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/envelope"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/internal/llm"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/source"
	"github.com/Hebi8/hebi8-spine/internal/store"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

const maxEpisodeRetries = 3

type prevEpisodeState struct {
	FirstSeq    int64
	LastSeq     int64
	FirstMsgID  int64
	LastMsgID   int64
	LastMsgTime int64
	ContentRev  int64
	PrefixHash  string
	Status      string
	RetryCount  int
}

type sessionBindingRow struct {
	NodeID      string
	NodeName    string
	Scope       string
	Domain      string
	PersonaMode string
}

// runStage1 executes forgotten tombstone redaction, incremental episode extraction with
// dual-channel gating, per-note authority lock, poison-session quarantine, inter-unit
// Stage 0 yield, and state-idempotent per-(day_local, domain) trunk folding.
func runStage1(
	ctx context.Context,
	w *store.Writer,
	paths config.Paths,
	cfg *config.Config,
	reader source.Reader,
	gen llm.Generator,
	opts Options,
	nowMs int64,
	res *Result,
) (bool, error) {
	stateChanged := false

	// 1. Forgotten Tombstone In-Place Redaction via Reader.ScanForgotten.
	if reader != nil {
		redactedCount, err := processForgotten(ctx, w, paths, reader, nowMs, opts.DryRun, res)
		if err != nil {
			return stateChanged, err
		}
		if redactedCount > 0 {
			res.ForgottenRedacted += redactedCount
			stateChanged = true
		}
	}

	// 2. Scan incremental session candidates.
	if reader != nil {
		sinceMs := parseSinceMs(cfg.Source.Since)
		candidates, err := reader.ScanCandidates(ctx, sinceMs)
		if err != nil {
			return stateChanged, fmt.Errorf("scan candidates: %w", err)
		}

		quietWindowMs := int64(cfg.Source.QuietWindowMin) * 60 * 1000
		if opts.IgnoreQuietWindow || cfg.Source.QuietWindowMin <= 0 {
			quietWindowMs = 0
		}

		for _, cand := range candidates {
			if ctx.Err() != nil {
				return stateChanged, ctx.Err()
			}

			// Never resurrect tombstoned sessions.
			if isSessionTombstoned(ctx, w.DB(), cand.Ref.NodeID, cand.Ref.NodeName, cand.Ref.SessionKey) {
				continue
			}

			// Enforce quiet window unless --ignore-quiet-window or quiet_window_min == 0.
			if quietWindowMs > 0 && cand.UpdatedAtMs > 0 && nowMs-cand.UpdatedAtMs < quietWindowMs {
				continue
			}

			prev, hasPrev, err := loadLatestEpisode(ctx, w.DB(), reader.SourceID(), cand.Ref.NodeID, cand.Ref.SessionKey)
			if err != nil {
				return stateChanged, err
			}

			// Check if candidate has new activity or is eligible for retry.
			if hasPrev {
				if prev.Status == "quarantined" {
					continue
				}
				if prev.Status != "retry_pending" {
					hasNewByTime := cand.UpdatedAtMs > prev.LastMsgTime
					hasNewByCount := cand.MessageCount > prev.LastMsgID || cand.MessageCount > prev.LastSeq+1
					if !hasNewByTime && !hasNewByCount {
						continue
					}
				}
			}

			res.EpisodesScanned++
			changed, err := processCandidateSession(ctx, w, paths, cfg, reader, gen, cand, prev, hasPrev, opts.DryRun, nowMs, res)
			if err != nil {
				return stateChanged, err
			}
			if changed {
				stateChanged = true
			}

			// Inter-unit Stage 0 yield: ensure newly arrived inbox/ ops flush promptly without starvation.
			if !opts.DryRun {
				if yieldChanged, yerr := yieldStage0IfInboxPresent(ctx, w, paths, cfg, reader, nowMs, res); yerr != nil {
					return stateChanged, yerr
				} else if yieldChanged {
					stateChanged = true
				}
			}
		}
	}

	// 3. State-idempotent per-(day_local, domain) fold_trunk (L0 + aged L1/L2).
	fStats, err := runFoldTrunk(ctx, w, paths, cfg, gen, nowMs, opts.DryRun)
	if err != nil {
		return stateChanged, err
	}
	res.TrunkL0Folded += fStats.L0Folded
	res.TrunkL1Folded += fStats.L1Folded
	res.TrunkL2Folded += fStats.L2Folded
	if fStats.StateDirty {
		stateChanged = true
	}

	return stateChanged, nil
}

func processForgotten(
	ctx context.Context,
	w *store.Writer,
	paths config.Paths,
	reader source.Reader,
	nowMs int64,
	dryRun bool,
	res *Result,
) (int, error) {
	forgotten, err := reader.ScanForgotten(ctx)
	if err != nil {
		return 0, fmt.Errorf("scan forgotten: %w", err)
	}
	if len(forgotten) == 0 {
		return 0, nil
	}

	existing := make(map[string]bool)
	rows, err := w.DB().QueryContext(ctx, `SELECT source_anchor FROM tombstones`)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			rows.Close()
			return 0, err
		}
		existing[a] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	var sources []store.RedactionSource
	for _, f := range forgotten {
		if !f.Purged && !f.PendingForget {
			continue
		}
		prefixes := sessionAnchorPrefixes(f.NodeID, f.NodeName, f.SessionKey)
		allKnown := len(prefixes) > 0
		for _, p := range prefixes {
			if !existing[p] {
				allKnown = false
				break
			}
		}
		if allKnown {
			continue
		}
		reason := "h8c_purged"
		if !f.Purged && f.PendingForget {
			reason = "h8c_pending_forget"
		}
		sources = append(sources, store.RedactionSource{
			NodeID:     f.NodeID,
			NodeName:   f.NodeName,
			SessionKey: f.SessionKey,
			Reason:     reason,
		})
	}
	if len(sources) == 0 {
		return 0, nil
	}
	if dryRun {
		return len(sources), nil
	}

	tx, err := w.DB().BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	rep, err := store.RedactByAnchors(ctx, tx, sources, nowMs)
	if err != nil {
		return 0, err
	}
	for _, warn := range rep.CoreWarnings {
		res.Warnings = append(res.Warnings, warn)
		appendCompileLog(paths, nowMs, "redaction_core_warning", map[string]any{"warning": warn})
	}
	if _, err := store.BumpRev(ctx, tx); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return len(sources), nil
}

func processCandidateSession(
	ctx context.Context,
	w *store.Writer,
	paths config.Paths,
	cfg *config.Config,
	reader source.Reader,
	gen llm.Generator,
	cand source.SessionCandidate,
	prev prevEpisodeState,
	hasPrev bool,
	dryRun bool,
	nowMs int64,
	res *Result,
) (bool, error) {
	// Load incremental messages with after=last_msg_id and prefix_hash self-healing fallback.
	var unitMsgs []source.RawMessage
	var priorRaw []source.RawMessage
	var contentRev int64
	var newPrefixHash string
	sourceRewritten := false

	switch {
	case !hasPrev:
		batch, err := reader.LoadMessages(ctx, cand.Ref, 0, 0)
		if errors.Is(err, source.ErrSessionUnavailable) || errors.Is(err, source.ErrSessionIncomplete) {
			return false, nil
		}
		if err != nil {
			appendCompileLog(paths, nowMs, "source_load_error", map[string]any{
				"node_id": cand.Ref.NodeID, "session_key": cand.Ref.SessionKey, "error": err.Error(),
			})
			return false, nil
		}
		if len(batch.Messages) == 0 {
			// Empty session: skip without inserting an empty episodes row.
			return false, nil
		}
		unitMsgs = batch.Messages
		contentRev = batch.Rev
		newPrefixHash = chainPrefixHash("", unitMsgs)

	case prev.Status == "retry_pending":
		batch, err := reader.LoadMessages(ctx, cand.Ref, 0, 0)
		if errors.Is(err, source.ErrSessionUnavailable) || errors.Is(err, source.ErrSessionIncomplete) {
			return false, nil
		}
		if err != nil {
			appendCompileLog(paths, nowMs, "source_load_error", map[string]any{
				"node_id": cand.Ref.NodeID, "session_key": cand.Ref.SessionKey, "error": err.Error(),
			})
			return false, nil
		}
		if len(batch.Messages) == 0 {
			return false, nil
		}
		var prefix []source.RawMessage
		for _, m := range batch.Messages {
			if m.Seq < prev.FirstSeq {
				prefix = append(prefix, m)
			} else {
				unitMsgs = append(unitMsgs, m)
			}
		}
		if len(unitMsgs) == 0 {
			return false, nil
		}
		priorRaw = tailMessages(prefix, 2)
		contentRev = batch.Rev
		newPrefixHash = chainPrefixHash("", batch.Messages)

	default:
		// Normal incremental fetch: after = prev.LastMsgID
		batch, err := reader.LoadMessages(ctx, cand.Ref, prev.LastMsgID, 0)
		if errors.Is(err, source.ErrSessionUnavailable) || errors.Is(err, source.ErrSessionIncomplete) {
			return false, nil
		}
		if err != nil {
			appendCompileLog(paths, nowMs, "source_load_error", map[string]any{
				"node_id": cand.Ref.NodeID, "session_key": cand.Ref.SessionKey, "error": err.Error(),
			})
			return false, nil
		}

		needFallback := len(batch.Messages) == 0 || batch.Messages[0].Seq <= prev.LastSeq
		if needFallback {
			fullBatch, ferr := reader.LoadMessages(ctx, cand.Ref, 0, 0)
			if errors.Is(ferr, source.ErrSessionUnavailable) || errors.Is(ferr, source.ErrSessionIncomplete) {
				return false, nil
			}
			if ferr != nil {
				return false, nil
			}
			if len(fullBatch.Messages) == 0 {
				return false, nil
			}

			var prefixMsgs, newerMsgs []source.RawMessage
			for _, m := range fullBatch.Messages {
				if m.Seq <= prev.LastSeq {
					prefixMsgs = append(prefixMsgs, m)
				} else {
					newerMsgs = append(newerMsgs, m)
				}
			}
			actualPrefixHash := chainPrefixHash("", prefixMsgs)
			if prev.PrefixHash != "" && actualPrefixHash != prev.PrefixHash {
				// Source prefix was rewritten or truncated! Audit, retract old unreferenced notes, re-extract.
				sourceRewritten = true
				appendCompileLog(paths, nowMs, "source_prefix_rewritten", map[string]any{
					"node_id":     cand.Ref.NodeID,
					"session_key": cand.Ref.SessionKey,
					"prev_hash":   prev.PrefixHash,
					"actual_hash": actualPrefixHash,
				})
				unitMsgs = fullBatch.Messages
				priorRaw = nil
				contentRev = fullBatch.Rev
				newPrefixHash = chainPrefixHash("", fullBatch.Messages)
			} else {
				if len(newerMsgs) == 0 {
					return false, nil
				}
				unitMsgs = newerMsgs
				priorRaw = tailMessages(prefixMsgs, 2)
				contentRev = fullBatch.Rev
				newPrefixHash = chainPrefixHash("", fullBatch.Messages)
			}
		} else {
			// Fast incremental path succeeded!
			unitMsgs = batch.Messages
			contentRev = batch.Rev
			newPrefixHash = chainPrefixHash(prev.PrefixHash, unitMsgs)

			// Fetch last 2 messages of previous segment as read-only prior_context.
			priorRaw = fetchPriorContext(ctx, reader, cand.Ref, prev.LastMsgID, prev.LastSeq)
		}
	}

	if len(unitMsgs) == 0 {
		return false, nil
	}

	// Load authoritative session binding if present.
	binding, hasBinding, err := loadSessionBinding(ctx, w.DB(), cand.Ref.NodeID, cand.Ref.SessionKey)
	if err != nil {
		return false, err
	}

	// Step 1-3 deterministic envelope cleaning.
	personaMode := ""
	if hasBinding {
		personaMode = binding.PersonaMode
	}
	envRes := envelope.ProcessSession(unitMsgs, cfg, envelope.SessionOptions{
		SessionApp:  cand.App,
		PersonaMode: personaMode,
	})
	if envRes.Empty {
		return false, nil
	}

	// Determine authoritative scope, domain, mode.
	scope, domain, mode := resolveEpisodeAttribution(cfg, cand, binding, hasBinding, envRes)

	firstSeq := unitMsgs[0].Seq
	lastSeq := unitMsgs[len(unitMsgs)-1].Seq
	firstMsgID := unitMsgs[0].ID
	lastMsgID := unitMsgs[len(unitMsgs)-1].ID
	if firstMsgID < 1 {
		firstMsgID = 1
	}
	if lastMsgID < firstMsgID {
		lastMsgID = firstMsgID
	}
	var lastMsgTime int64
	for _, m := range unitMsgs {
		if m.Time > lastMsgTime {
			lastMsgTime = m.Time
		}
	}
	if lastMsgTime <= 0 {
		lastMsgTime = cand.UpdatedAtMs
	}
	occurredAt := lastMsgTime
	if occurredAt <= 0 {
		occurredAt = nowMs
	}

	if envRes.SkipQuiet {
		res.EpisodesSkipped++
		if dryRun {
			return false, nil
		}
		return upsertSkippedEpisode(ctx, w, reader.SourceID(), cand.Ref, firstSeq, lastSeq, firstMsgID, lastMsgID, lastMsgTime, contentRev, newPrefixHash, scope, domain, mode, occurredAt, nowMs, sourceRewritten)
	}

	priorCleaned := envelope.CleanMessages(priorRaw, cfg.EnvelopeRules, cfg.ScopeExtractRegexes)

	// Dual-channel extraction gate (Channel A Recall-First + Channel B deduplicated Friction(E)).
	gateRes := EvaluateGate(cfg, cand, priorCleaned, envRes.Messages)
	if !gateRes.Enter {
		res.EpisodesSkipped++
		if dryRun {
			return false, nil
		}
		return upsertSkippedEpisode(ctx, w, reader.SourceID(), cand.Ref, firstSeq, lastSeq, firstMsgID, lastMsgID, lastMsgTime, contentRev, newPrefixHash, scope, domain, mode, occurredAt, nowMs, sourceRewritten)
	}

	if dryRun {
		res.EpisodesCompiled++
		return false, nil
	}

	if gen == nil {
		return false, fmt.Errorf("stage 1 extract_episode requires configured llm.Generator")
	}

	// Prepare directories for prompt anti-drift injection.
	activeRules, _ := loadActiveRuleSummaries(ctx, w.DB())
	activeMarks, _ := loadActiveMarkSummaries(ctx, w.DB())
	recentNotes, _ := loadRecentScopeNotes(ctx, w.DB(), scope)

	req := buildExtractEpisodeRequest(
		cfg, cand, scope, domain, mode, gateRes.MarksOnly,
		priorCleaned, envRes.Messages, gateRes,
		activeRules, activeMarks, recentNotes,
	)

	resp, llmErr := gen.GenerateJSON(ctx, req)
	if llmErr != nil {
		return recordEpisodeFailure(ctx, w, paths, reader.SourceID(), cand.Ref, firstSeq, lastSeq, firstMsgID, lastMsgID, lastMsgTime, contentRev, newPrefixHash, scope, domain, mode, prev, hasPrev, occurredAt, nowMs, llmErr, res)
	}

	var parsed extractOutput
	if perr := json.Unmarshal(resp.RawJSON, &parsed); perr != nil {
		return recordEpisodeFailure(ctx, w, paths, reader.SourceID(), cand.Ref, firstSeq, lastSeq, firstMsgID, lastMsgID, lastMsgTime, contentRev, newPrefixHash, scope, domain, mode, prev, hasPrev, occurredAt, nowMs, fmt.Errorf("parse extract_episode json: %w", perr), res)
	}

	// Single-writer validated transaction commit.
	tx, err := w.DB().BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	if sourceRewritten {
		prefixes := sessionAnchorPrefixes(cand.Ref.NodeID, cand.Ref.NodeName, cand.Ref.SessionKey)
		if err := retractUnreferencedSessionNotes(ctx, tx, prefixes, "source_rewritten"); err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM episodes WHERE source_id = ? AND node_id = ? AND session_key = ?;`,
			reader.SourceID(), cand.Ref.NodeID, cand.Ref.SessionKey); err != nil {
			return false, err
		}
	}

	notesAdded, rulesAdded, marksAdded, applyErr := applyExtractedEpisode(
		ctx, tx, paths, cfg, cand, scope, domain, mode, resp.ModelID,
		priorCleaned, envRes.Messages, gateRes, parsed, nowMs,
	)
	if applyErr != nil {
		_ = tx.Rollback()
		return recordEpisodeFailure(ctx, w, paths, reader.SourceID(), cand.Ref, firstSeq, lastSeq, firstMsgID, lastMsgID, lastMsgTime, contentRev, newPrefixHash, scope, domain, mode, prev, hasPrev, occurredAt, nowMs, applyErr, res)
	}

	hasRedirInt := 0
	if gateRes.HasHumanRedirect {
		hasRedirInt = 1
	}
	if err := upsertEpisodeRow(ctx, tx, reader.SourceID(), cand.Ref.NodeID, cand.Ref.SessionKey,
		firstSeq, lastSeq, firstMsgID, lastMsgID, lastMsgTime, contentRev, newPrefixHash,
		scope, domain, mode, "compiled", 0, gateRes.ToolCallCount, hasRedirInt, occurredAt, nowMs); err != nil {
		_ = tx.Rollback()
		return recordEpisodeFailure(ctx, w, paths, reader.SourceID(), cand.Ref, firstSeq, lastSeq, firstMsgID, lastMsgID, lastMsgTime, contentRev, newPrefixHash, scope, domain, mode, prev, hasPrev, occurredAt, nowMs, err, res)
	}

	if notesAdded > 0 || rulesAdded > 0 || marksAdded > 0 || sourceRewritten {
		if _, err := store.BumpRev(ctx, tx); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}

	res.EpisodesCompiled++
	res.NotesInserted += notesAdded
	res.RulesUpdated += rulesAdded
	res.MarksUpserted += marksAdded
	return true, nil
}

// applyExtractedEpisode enforces all Go single-writer constitutional guards on LLM output:
// - Candidate anchor pool membership
// - Deterministic domain clamping to visible domains
// - Zero-human worker noise ban (marksOnly)
// - Per-note human authority hard lock (<12 rune dual anchor + empty human_quote, NFKC quote tolerance)
// - Unverified worker commit downgrade to implemented_unverified / proposed_unconfirmed
// - Ban on background creation of new redline / intentional slot_rules
// - Secret redaction to [REDACTED_SECRET] across all text columns
func applyExtractedEpisode(
	ctx context.Context,
	tx *sql.Tx,
	paths config.Paths,
	cfg *config.Config,
	cand source.SessionCandidate,
	scope, sessionDomain, mode, authorModel string,
	priorCleaned, unitCleaned []envelope.CleanedMessage,
	gateRes GateResult,
	out extractOutput,
	nowMs int64,
) (notesInserted, rulesUpdated, marksUpserted int, err error) {
	if authorModel == "" {
		authorModel = cfg.LLM.Model
	}
	if authorModel == "" {
		authorModel = "compiler"
	}

	visibleDomains := cfg.VisibleDomains(scope)
	clampDomain := func(dom string) string {
		dom = strings.TrimSpace(dom)
		if dom != "" && cfg.HasDomain(dom) && slices.Contains(visibleDomains, dom) {
			return dom
		}
		return sessionDomain
	}

	// Build candidate anchor pool and prev-assistant lookup across priorContext + unitCleaned.
	candidateAnchors := make(map[string]envelope.CleanedMessage, len(priorCleaned)+len(unitCleaned))
	humanAnchors := make(map[string]envelope.CleanedMessage, len(unitCleaned))
	prevAssistantByAnchor := make(map[string]string, len(unitCleaned))

	lastAssistantAnchor := ""
	for _, cm := range priorCleaned {
		if cm.Raw.Anchor != "" {
			candidateAnchors[cm.Raw.Anchor] = cm
		}
		if cm.AuthorKind == envelope.AuthorAssistant && cm.Raw.Anchor != "" {
			lastAssistantAnchor = cm.Raw.Anchor
		}
	}
	var fallbackUnitAnchor string
	var lastUnitTime int64
	for _, cm := range unitCleaned {
		if cm.Raw.Anchor != "" {
			candidateAnchors[cm.Raw.Anchor] = cm
			if fallbackUnitAnchor == "" {
				fallbackUnitAnchor = cm.Raw.Anchor
			}
		}
		if cm.Raw.Time > lastUnitTime {
			lastUnitTime = cm.Raw.Time
		}
		if cm.AuthorKind == envelope.AuthorAssistant && cm.Raw.Anchor != "" {
			lastAssistantAnchor = cm.Raw.Anchor
		} else if cm.AuthorKind == envelope.AuthorHuman && cm.Raw.Anchor != "" {
			humanAnchors[cm.Raw.Anchor] = cm
			if lastAssistantAnchor != "" {
				prevAssistantByAnchor[cm.Raw.Anchor] = lastAssistantAnchor
			}
		}
	}

	redactAndCount := func(field, s string) string {
		cleaned, n := guard.RedactSecrets(s)
		if n > 0 {
			appendCompileLog(paths, nowMs, "secret_redacted", map[string]any{
				"stage": "extract_episode", "field": field, "count": n, "session_key": cand.Ref.SessionKey,
			})
		}
		return cleaned
	}

	// 1. Notes (strictly forbidden when gateRes.MarksOnly == true / zero human turns!).
	if !gateRes.MarksOnly {
		for _, n := range out.Notes {
			title := truncateRunes(strings.TrimSpace(redactAndCount("note.title", n.Title)), cfg.Quotas.NoteTitleMaxRunes)
			decision := truncateRunes(strings.TrimSpace(redactAndCount("note.decision", n.Decision)), cfg.Quotas.NoteDecisionMaxRunes)
			if title == "" || decision == "" {
				continue
			}
			techWhy := truncateRunes(strings.TrimSpace(redactAndCount("note.tech_why", n.TechWhy)), cfg.Quotas.NoteTechWhyMaxRunes)
			premise := truncateRunes(strings.TrimSpace(redactAndCount("note.premise", n.Premise)), cfg.Quotas.NotePremiseMaxRunes)
			painSummary := truncateRunes(strings.TrimSpace(redactAndCount("note.pain_summary", n.PainSummary)), cfg.Quotas.NotePainSummaryMaxRunes)
			humanQuote := strings.TrimSpace(redactAndCount("note.human_quote", n.HumanQuote))

			kind := strings.TrimSpace(n.Kind)
			switch kind {
			case "decision", "pitfall", "exploration", "milestone":
			default:
				kind = "decision"
			}
			statusTag := strings.TrimSpace(n.StatusTag)
			switch statusTag {
			case "decided", "implemented_unverified", "proposed_unconfirmed", "abandoned_dead_end", "paused_by_context":
			default:
				statusTag = "proposed_unconfirmed"
			}

			// Filter anchors strictly against candidate pool (plus valid git:// anchors).
			var anchors []string
			for _, a := range n.Anchors {
				a = strings.TrimSpace(a)
				if a == "" {
					continue
				}
				if _, ok := candidateAnchors[a]; ok {
					if !containsString(anchors, a) {
						anchors = append(anchors, a)
					}
					continue
				}
				if ak, aerr := guard.ClassifyAnchor(a); aerr == nil && ak == guard.AnchorGit {
					if !containsString(anchors, a) {
						anchors = append(anchors, a)
					}
				}
			}

			// Per-note Human Authority Hard Lock (doc 02 §II Step 4).
			authAnchor := strings.TrimSpace(n.AuthorityAnchor)
			hMsg, hasHumanAuth := humanAnchors[authAnchor]
			actorKind := "human"

			if hasHumanAuth {
				if !containsString(anchors, hMsg.Raw.Anchor) {
					anchors = append(anchors, hMsg.Raw.Anchor)
				}
				cleanLen := utf8.RuneCountInString(strings.TrimSpace(hMsg.CleanText))
				if cleanLen < 12 {
					// Ultra-short confirmation: force empty human_quote + dual anchor [prev_assistant, human].
					humanQuote = ""
					if prevAsst := prevAssistantByAnchor[hMsg.Raw.Anchor]; prevAsst != "" {
						// Place preceding assistant anchor before human anchor cleanly.
						dual := []string{prevAsst, hMsg.Raw.Anchor}
						for _, a := range anchors {
							if !containsString(dual, a) {
								dual = append(dual, a)
							}
						}
						anchors = dual
					}
				} else if humanQuote != "" {
					// Tolerant NFKC + whitespace/quote-stripped verification: mismatch clears quote & warns without downgrading decided.
					normText := guard.NormalizeQuote(hMsg.CleanText)
					normQuote := guard.NormalizeQuote(humanQuote)
					if normQuote == "" || !strings.Contains(normText, normQuote) {
						appendCompileLog(paths, nowMs, "human_quote_mismatch_cleared", map[string]any{
							"session_key": cand.Ref.SessionKey, "authority_anchor": authAnchor,
						})
						humanQuote = ""
					}
				}
			} else {
				// No valid human authority anchor: strip bogus authority_anchor & quote, downgrade decided!
				authAnchor = ""
				humanQuote = ""
				if mode == "worker" {
					actorKind = "worker"
				} else {
					actorKind = "main_agent"
				}
				if statusTag == "decided" {
					if gateRes.HasSubstantiveChange {
						statusTag = "implemented_unverified"
					} else {
						statusTag = "proposed_unconfirmed"
					}
				}
			}

			humanQuote = truncateRunes(humanQuote, cfg.Quotas.NoteHumanQuoteMaxRunes)
			if len(anchors) == 0 && fallbackUnitAnchor != "" {
				anchors = []string{fallbackUnitAnchor}
			}
			if len(anchors) == 0 {
				continue
			}

			// Business timestamp from real transcript message (NEVER time.Now()).
			occ := n.OccurredAt
			if hasHumanAuth && hMsg.Raw.Time > 0 {
				occ = hMsg.Raw.Time
			} else if len(anchors) > 0 {
				if cm, ok := candidateAnchors[anchors[0]]; ok && cm.Raw.Time > 0 {
					occ = cm.Raw.Time
				}
			}
			if occ <= 0 {
				occ = lastUnitTime
			}
			if occ <= 0 {
				occ = cand.UpdatedAtMs
			}
			if occ <= 0 {
				occ = nowMs
			}

			// Validate supersedes_id existence before insert.
			supersedesID := strings.TrimSpace(n.SupersedesID)
			if supersedesID != "" {
				var exists int
				if qerr := tx.QueryRowContext(ctx, `SELECT 1 FROM event_notes WHERE id = ?`, supersedesID).Scan(&exists); qerr != nil {
					supersedesID = ""
				}
			}

			_, ierr := store.InsertEventNote(ctx, tx, cfg, store.EventNoteInput{
				OccurredAt:      occ,
				SealedAt:        nowMs,
				Scope:           scope,
				Domain:          clampDomain(n.Domain),
				Kind:            kind,
				StatusTag:       statusTag,
				ActorKind:       actorKind,
				NodeID:          cand.Ref.NodeID,
				AuthorModel:     authorModel,
				Title:           title,
				Decision:        decision,
				TechWhy:         techWhy,
				HumanQuote:      humanQuote,
				Premise:         premise,
				PainSummary:     painSummary,
				FrictionScore:   gateRes.FrictionScore,
				Anchors:         anchors,
				AuthorityAnchor: authAnchor,
				SupersedesID:    supersedesID,
			})
			if ierr != nil {
				return notesInserted, rulesUpdated, marksUpserted, ierr
			}
			notesInserted++
		}

		// 2. Rule updates (require valid human authority_anchor; FORBID creating new redline/intentional in background).
		for _, ru := range out.RuleUpdates {
			slotKey := strings.TrimSpace(ru.SlotKey)
			if slotKey == "" {
				continue
			}
			hMsg, hasHumanAuth := humanAnchors[strings.TrimSpace(ru.AuthorityAnchor)]
			if !hasHumanAuth {
				appendCompileLog(paths, nowMs, "rule_update_skipped_no_human_authority", map[string]any{
					"slot_key": slotKey, "session_key": cand.Ref.SessionKey,
				})
				continue
			}
			cat := strings.TrimSpace(ru.Category)
			if cat == "redline" || cat == "intentional" {
				var exists int
				if qerr := tx.QueryRowContext(ctx, `SELECT 1 FROM slot_rules WHERE slot_key = ?`, slotKey).Scan(&exists); qerr != nil {
					appendCompileLog(paths, nowMs, "background_new_redline_forbidden", map[string]any{
						"slot_key": slotKey, "category": cat, "session_key": cand.Ref.SessionKey,
					})
					continue
				}
			}

			stmt := truncateRunes(strings.TrimSpace(redactAndCount("rule.statement", ru.Statement)), cfg.Quotas.SlotStatementMaxRunes)
			prem := truncateRunes(strings.TrimSpace(redactAndCount("rule.premise", ru.Premise)), cfg.Quotas.SlotPremiseMaxRunes)
			if stmt == "" {
				continue
			}
			decidedAt := hMsg.Raw.Time
			if decidedAt <= 0 {
				decidedAt = ru.DecidedAt
			}
			if decidedAt <= 0 {
				decidedAt = lastUnitTime
			}
			if decidedAt <= 0 {
				decidedAt = nowMs
			}

			applied, uerr := store.UpsertSlotRule(ctx, tx, cfg, store.SlotRuleInput{
				SlotKey:         slotKey,
				Domain:          clampDomain(ru.Domain),
				Category:        cat,
				ScopeFilter:     strings.TrimSpace(ru.ScopeFilter),
				Statement:       stmt,
				Premise:         prem,
				AuthorityAnchor: hMsg.Raw.Anchor,
				DecidedAt:       decidedAt,
			})
			if uerr != nil {
				appendCompileLog(paths, nowMs, "rule_update_rejected", map[string]any{
					"slot_key": slotKey, "error": uerr.Error(),
				})
				continue
			}
			if applied {
				rulesUpdated++
			}
		}
	}

	// 3. Marks (allowed for both human-participated and high-friction zero-human worker units).
	if cfg.EnableMarks {
		for _, mk := range out.Marks {
			tkey := guard.NormalizeTriggerKey(mk.TriggerKey)
			lesson := truncateRunes(strings.TrimSpace(redactAndCount("mark.lesson", mk.Lesson)), cfg.Quotas.MarkLessonMaxRunes)
			tokens := strings.TrimSpace(redactAndCount("mark.match_tokens", mk.MatchTokens))
			if tkey == "" || lesson == "" {
				continue
			}
			var anchors []string
			for _, a := range mk.Anchors {
				a = strings.TrimSpace(a)
				if _, ok := candidateAnchors[a]; ok && !containsString(anchors, a) {
					anchors = append(anchors, a)
				}
			}
			if len(anchors) == 0 && fallbackUnitAnchor != "" {
				anchors = []string{fallbackUnitAnchor}
			}
			if len(anchors) == 0 {
				continue
			}

			val := mk.Valence
			if val == 0 {
				val = -math.Min(1.0, 0.3+0.15*float64(gateRes.UniqueErrors)+0.2*float64(gateRes.ErrorStreaks))
			}
			if val < -1.0 {
				val = -1.0
			} else if val > 1.0 {
				val = 1.0
			}
			lastHit := lastUnitTime
			if lastHit <= 0 {
				lastHit = nowMs
			}

			if _, merr := store.UpsertMark(ctx, tx, cfg, store.MarkInput{
				TriggerKey:     tkey,
				MatchTokens:    tokens,
				Valence:        val,
				HitCount:       1,
				HalfLifeDays:   45.0,
				Lesson:         lesson,
				IsSelfFriction: mk.IsSelfFriction,
				LastHitAt:      lastHit,
				Anchors:        anchors,
			}); merr != nil {
				appendCompileLog(paths, nowMs, "mark_upsert_skipped", map[string]any{
					"trigger_key": tkey, "error": merr.Error(),
				})
				continue
			}
			marksUpserted++
		}
	}

	return notesInserted, rulesUpdated, marksUpserted, nil
}

func recordEpisodeFailure(
	ctx context.Context,
	w *store.Writer,
	paths config.Paths,
	sourceID string,
	ref source.SessionRef,
	firstSeq, lastSeq, firstMsgID, lastMsgID, lastMsgTime, contentRev int64,
	prefixHash, scope, domain, mode string,
	prev prevEpisodeState,
	hasPrev bool,
	occurredAt, nowMs int64,
	cause error,
	res *Result,
) (bool, error) {
	retryCount := 1
	if hasPrev && prev.FirstSeq == firstSeq && prev.Status == "retry_pending" {
		retryCount = prev.RetryCount + 1
	}
	status := "retry_pending"
	if retryCount >= maxEpisodeRetries {
		status = "quarantined"
	}

	tx, err := w.DB().BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	if err := upsertEpisodeRow(ctx, tx, sourceID, ref.NodeID, ref.SessionKey,
		firstSeq, lastSeq, firstMsgID, lastMsgID, lastMsgTime, contentRev, prefixHash,
		scope, domain, mode, status, retryCount, 0, 0, occurredAt, nowMs); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}

	sanitizedErr, _ := guard.RedactSecrets(cause.Error())
	eventName := "episode_retry_pending"
	if status == "quarantined" {
		eventName = "episode_quarantined"
		res.EpisodesQuarantine++
	} else {
		res.EpisodesRetry++
	}
	appendCompileLog(paths, nowMs, eventName, map[string]any{
		"source_id":   sourceID,
		"node_id":     ref.NodeID,
		"session_key": ref.SessionKey,
		"first_seq":   firstSeq,
		"retry_count": retryCount,
		"error":       sanitizedErr,
	})
	return false, nil
}

func upsertSkippedEpisode(
	ctx context.Context,
	w *store.Writer,
	sourceID string,
	ref source.SessionRef,
	firstSeq, lastSeq, firstMsgID, lastMsgID, lastMsgTime, contentRev int64,
	prefixHash, scope, domain, mode string,
	occurredAt, nowMs int64,
	sourceRewritten bool,
) (bool, error) {
	tx, err := w.DB().BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	if sourceRewritten {
		prefixes := sessionAnchorPrefixes(ref.NodeID, ref.NodeName, ref.SessionKey)
		if err := retractUnreferencedSessionNotes(ctx, tx, prefixes, "source_rewritten"); err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM episodes WHERE source_id = ? AND node_id = ? AND session_key = ?;`,
			sourceID, ref.NodeID, ref.SessionKey); err != nil {
			return false, err
		}
	}
	if err := upsertEpisodeRow(ctx, tx, sourceID, ref.NodeID, ref.SessionKey,
		firstSeq, lastSeq, firstMsgID, lastMsgID, lastMsgTime, contentRev, prefixHash,
		scope, domain, mode, "skipped_quiet", 0, 0, 0, occurredAt, nowMs); err != nil {
		return false, err
	}
	if sourceRewritten {
		if _, err := store.BumpRev(ctx, tx); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return sourceRewritten, nil
}

func upsertEpisodeRow(
	ctx context.Context,
	tx *sql.Tx,
	sourceID, nodeID, sessionKey string,
	firstSeq, lastSeq, firstMsgID, lastMsgID, lastMsgTime, contentRev int64,
	prefixHash, scope, domain, mode, status string,
	retryCount, toolCalls, hasHumanRedirect int,
	occurredAt, updatedAt int64,
) error {
	_, err := tx.ExecContext(ctx, `
INSERT INTO episodes (
  source_id, node_id, session_key, first_seq, last_seq, first_msg_id, last_msg_id,
  last_msg_time, content_rev, prefix_hash, scope, domain, mode, status, retry_count,
  tool_calls, has_human_redirect, occurred_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(source_id, node_id, session_key, first_seq) DO UPDATE SET
  last_seq           = excluded.last_seq,
  first_msg_id       = excluded.first_msg_id,
  last_msg_id        = excluded.last_msg_id,
  last_msg_time      = excluded.last_msg_time,
  content_rev        = excluded.content_rev,
  prefix_hash        = excluded.prefix_hash,
  scope              = excluded.scope,
  domain             = excluded.domain,
  mode               = excluded.mode,
  status             = excluded.status,
  retry_count        = excluded.retry_count,
  tool_calls         = excluded.tool_calls,
  has_human_redirect = excluded.has_human_redirect,
  occurred_at        = excluded.occurred_at,
  updated_at         = excluded.updated_at;`,
		sourceID, nodeID, sessionKey, firstSeq, lastSeq, firstMsgID, lastMsgID,
		lastMsgTime, contentRev, prefixHash, scope, domain, mode, status, retryCount,
		toolCalls, hasHumanRedirect, occurredAt, updatedAt,
	)
	return err
}

func yieldStage0IfInboxPresent(
	ctx context.Context,
	w *store.Writer,
	paths config.Paths,
	cfg *config.Config,
	reader source.Reader,
	nowMs int64,
	res *Result,
) (bool, error) {
	items, err := outbox.ReadInbox(paths.InboxDir())
	if err != nil || len(items) == 0 {
		return false, nil
	}
	st, err := runStage0(ctx, w, paths, cfg, reader, nowMs, false)
	if err != nil {
		return false, err
	}
	res.Stage0Applied += st.Applied
	res.Stage0Rejected += st.Rejected
	res.Stage0Deferred += st.Deferred
	res.Stage0Rebound += st.Rebound
	res.Stage0Backbound += st.Backbound
	if st.StateDirty {
		if meta, err := w.ExportSnapshot(ctx); err == nil {
			res.NewRev = meta.Rev
			res.SnapshotExported = true
			_ = pruneLocalOutboxFromInstalledSnapshot(ctx, paths)
		}
	}
	return st.StateDirty, nil
}

func fetchPriorContext(ctx context.Context, reader source.Reader, ref source.SessionRef, prevLastMsgID, prevLastSeq int64) []source.RawMessage {
	// Fast bounded lookback before prevLastMsgID; fall back to after=0 only if wide ID gaps yielded < 2 messages.
	startAfter := prevLastMsgID - 4
	if startAfter < 0 {
		startAfter = 0
	}
	if b, err := reader.LoadMessages(ctx, ref, startAfter, 0); err == nil {
		var before []source.RawMessage
		for _, m := range b.Messages {
			if m.Seq <= prevLastSeq {
				before = append(before, m)
			}
		}
		if len(before) >= 2 || startAfter == 0 {
			return tailMessages(before, 2)
		}
	}
	if b, err := reader.LoadMessages(ctx, ref, 0, 0); err == nil {
		var before []source.RawMessage
		for _, m := range b.Messages {
			if m.Seq <= prevLastSeq {
				before = append(before, m)
			}
		}
		return tailMessages(before, 2)
	}
	return nil
}

func tailMessages(msgs []source.RawMessage, n int) []source.RawMessage {
	if len(msgs) <= n {
		return append([]source.RawMessage(nil), msgs...)
	}
	return append([]source.RawMessage(nil), msgs[len(msgs)-n:]...)
}

// chainPrefixHash computes an incremental, rowid-independent SHA-256 chain over message contents.
func chainPrefixHash(prevHash string, msgs []source.RawMessage) string {
	cur := prevHash
	for _, m := range msgs {
		h := sha256.New()
		h.Write([]byte(cur))
		h.Write([]byte{0})
		fmt.Fprintf(h, "%d\x00%s\x00%s\x00%s\x00%d\x00%s", m.Seq, m.Role, m.Kind, m.Sidechain, m.Time, m.Text)
		cur = hex.EncodeToString(h.Sum(nil))
	}
	return cur
}

func resolveEpisodeAttribution(
	cfg *config.Config,
	cand source.SessionCandidate,
	binding sessionBindingRow,
	hasBinding bool,
	envRes envelope.SessionResult,
) (scope, domain, mode string) {
	if hasBinding {
		scope = binding.Scope
		domain = binding.Domain
		mode = binding.PersonaMode
		if !cfg.HasDomain(domain) {
			domain, _ = cfg.ResolveDomain(scope, "")
		}
		return scope, domain, mode
	}

	rawHint := envRes.ExtractedScope
	scopeInfo := spine.ResolveScope(cfg, cand.ProjectPath, "", "", "")
	scope = scopeInfo.Scope
	if scope == "workspace:general" && rawHint != "" {
		scope = rawHint
	}
	domain, _ = cfg.ResolveDomain(scope, "")

	if cand.Spawned {
		mode = "worker"
	} else {
		firstAuthor := ""
		humanCount := 0
		for _, cm := range envRes.Messages {
			if cm.AuthorKind == envelope.AuthorHuman && strings.TrimSpace(cm.CleanText) != "" {
				humanCount++
			}
			if firstAuthor == "" && strings.EqualFold(cm.Raw.Role, "user") && cm.AuthorKind != envelope.AuthorSystem {
				firstAuthor = cm.AuthorKind
			}
		}
		switch {
		case firstAuthor == envelope.AuthorSchedule && humanCount == 0:
			mode = "scheduled"
		case firstAuthor == envelope.AuthorAgent && humanCount == 0:
			mode = "automated"
		default:
			mode = "interactive"
		}
	}
	return scope, domain, mode
}

func isSessionTombstoned(ctx context.Context, db *sql.DB, nodeID, nodeName, sessionKey string) bool {
	prefixes := sessionAnchorPrefixes(nodeID, nodeName, sessionKey)
	for _, p := range prefixes {
		var one int
		if err := db.QueryRowContext(ctx, `SELECT 1 FROM tombstones WHERE source_anchor = ?`, p).Scan(&one); err == nil {
			return true
		}
	}
	return false
}

func loadLatestEpisode(ctx context.Context, db *sql.DB, sourceID, nodeID, sessionKey string) (prevEpisodeState, bool, error) {
	var st prevEpisodeState
	err := db.QueryRowContext(ctx, `
SELECT first_seq, last_seq, first_msg_id, last_msg_id, last_msg_time, content_rev, prefix_hash, status, retry_count
FROM episodes
WHERE source_id = ? AND node_id = ? AND session_key = ?
ORDER BY last_seq DESC
LIMIT 1;`, sourceID, nodeID, sessionKey).Scan(
		&st.FirstSeq, &st.LastSeq, &st.FirstMsgID, &st.LastMsgID,
		&st.LastMsgTime, &st.ContentRev, &st.PrefixHash, &st.Status, &st.RetryCount,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return prevEpisodeState{}, false, nil
	}
	if err != nil {
		return prevEpisodeState{}, false, err
	}
	return st, true, nil
}

func loadSessionBinding(ctx context.Context, db *sql.DB, nodeID, sessionKey string) (sessionBindingRow, bool, error) {
	var b sessionBindingRow
	err := db.QueryRowContext(ctx, `
SELECT node_id, node_name, scope, domain, persona_mode
FROM session_bindings
WHERE node_id = ? AND session_key = ?;`, nodeID, sessionKey).Scan(&b.NodeID, &b.NodeName, &b.Scope, &b.Domain, &b.PersonaMode)
	if errors.Is(err, sql.ErrNoRows) {
		return sessionBindingRow{}, false, nil
	}
	if err != nil {
		return sessionBindingRow{}, false, err
	}
	return b, true, nil
}

func loadActiveRuleSummaries(ctx context.Context, db *sql.DB) ([]activeRuleSummary, error) {
	rows, err := db.QueryContext(ctx, `
SELECT slot_key, domain, category, scope_filter, statement
FROM slot_rules WHERE active = 1 ORDER BY slot_key ASC LIMIT 80;`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []activeRuleSummary
	for rows.Next() {
		var r activeRuleSummary
		if err := rows.Scan(&r.SlotKey, &r.Domain, &r.Category, &r.ScopeFilter, &r.Statement); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func loadActiveMarkSummaries(ctx context.Context, db *sql.DB) ([]activeMarkSummary, error) {
	rows, err := db.QueryContext(ctx, `
SELECT trigger_key, match_tokens, lesson
FROM marks ORDER BY hit_count DESC, last_hit_at DESC LIMIT 80;`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []activeMarkSummary
	for rows.Next() {
		var m activeMarkSummary
		if err := rows.Scan(&m.TriggerKey, &m.MatchTokens, &m.Lesson); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func loadRecentScopeNotes(ctx context.Context, db *sql.DB, scope string) ([]recentNoteSummary, error) {
	rows, err := db.QueryContext(ctx, `
SELECT id, day_local, status_tag, title, decision
FROM event_notes
WHERE scope = ? AND retracted = 0 AND redacted = 0
ORDER BY occurred_at DESC
LIMIT 12;`, scope)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []recentNoteSummary
	for rows.Next() {
		var n recentNoteSummary
		if err := rows.Scan(&n.ID, &n.DayLocal, &n.StatusTag, &n.Title, &n.Decision); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func parseSinceMs(raw string) int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UnixMilli()
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UnixMilli()
	}
	if t, err := time.Parse("2006-01-02", raw); err == nil {
		return t.UnixMilli()
	}
	return 0
}
