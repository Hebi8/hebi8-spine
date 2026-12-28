package compile

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/envelope"
	"github.com/Hebi8/hebi8-spine/internal/llm"
	"github.com/Hebi8/hebi8-spine/internal/source"
	"github.com/Hebi8/hebi8-spine/internal/store"
)

const (
	maxEpisodeRetries       = 3
	maxEpisodeChunkMessages = 40
	maxEpisodeChunkRunes    = 24000
	maxEpisodeChunkBytes    = 60 * 1024
)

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
	Scope       string
}

type firstEpisodeState struct {
	FirstSeq int64
	Mode     string
	Status   string
	Scope    string
	Domain   string
}

type episodeChunk struct {
	Raw     []source.RawMessage
	Cleaned []envelope.CleanedMessage
}

type sessionBindingRow struct {
	NodeID      string
	NodeName    string
	Scope       string
	Domain      string
	PersonaMode string
}

type warningDrainer interface {
	DrainWarnings() []string
}

func drainReaderWarnings(reader source.Reader, paths config.Paths, nowMs int64, res *Result) {
	wd, ok := reader.(warningDrainer)
	if !ok {
		return
	}
	for _, w := range wd.DrainWarnings() {
		res.Warnings = append(res.Warnings, w)
		appendCompileLog(paths, nowMs, "source_warning", map[string]any{"warning": w})
	}
}

// runStage1 executes forgotten tombstone redaction, incremental episode extraction with
// dual-channel gating, per-note authority lock, poison-session quarantine, inter-unit
// Stage 0 yield, and state-idempotent per-(day_local, domain) trunk folding.
func runStage1(
	ctx context.Context,
	w *store.Writer,
	paths config.Paths,
	cfg *config.Config,
	primary source.Reader,
	gen llm.Generator,
	opts Options,
	nowMs int64,
	lastStage0FP *stage0InputFingerprint,
	res *Result,
) (bool, error) {
	stateChanged := false

	watermarks := loadSourceWatermarks(paths.SourceWatermarksFile())
	if !opts.DryRun {
		defer func() {
			if err := watermarks.Save(); err != nil {
				res.Warnings = append(res.Warnings, "save source watermarks: "+err.Error())
			}
		}()
	}

	// 1. Forgotten Tombstone In-Place Redaction + candidate extraction via primary reader.
	if primary != nil {
		redactedCount, err := processForgotten(ctx, w, paths, primary, watermarks, nowMs, opts.DryRun, res)
		if err != nil {
			return stateChanged, err
		}
		if redactedCount > 0 {
			res.ForgottenRedacted += redactedCount
			stateChanged = true
		}

		sinceMs := parseSinceMs(cfg.Source.Since)
		candidates, err := primary.ScanCandidates(ctx, sinceMs)
		drainReaderWarnings(primary, paths, nowMs, res)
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

			// Archive-only WebChat sessions stay visible in ScanCandidates for Stage 0 MCP
			// authority back-binding, but are skipped before Stage 1 compilation so later
			// re-promotion to policy=compile compiles cleanly with hasPrev=false.
			if cand.Web != nil && cand.Web.ArchiveOnly {
				continue
			}

			// Enforce quiet window unless --ignore-quiet-window or quiet_window_min == 0.
			if quietWindowMs > 0 && cand.UpdatedAtMs > 0 && nowMs-cand.UpdatedAtMs < quietWindowMs {
				continue
			}

			prev, hasPrev, err := loadLatestEpisode(ctx, w.DB(), primary.SourceID(), cand.Ref.NodeID, cand.Ref.SessionKey)
			if err != nil {
				return stateChanged, err
			}

			// Check if candidate has new activity or is eligible for retry.
			// Never compare list-level cand.MessageCount (e.g., Wake step_count) against prev.LastSeq+1 or prev.LastMsgID!
			// Also allow quarantined sessions to resume compiling newly arrived messages (seq > quarantined.LastSeq).
			if hasPrev && prev.Status != "retry_pending" {
				// Only a settled list watermark covers the whole session. A committed prefix
				// can share its last timestamp with a suffix deferred by rate limiting.
				wm, hasWM := watermarks.Get(primary.SourceID(), cand.Ref.NodeID, cand.Ref.SessionKey)
				if hasWM && cand.UpdatedAtMs <= wm.UpdatedAtMs && cand.MessageCount == wm.MessageCount &&
					(primary.SourceID() != "jsonl" || cand.Web == nil || cand.Web.Revision == prev.ContentRev) {
					continue
				}
			}

			changed, err := processCandidateSession(ctx, w, paths, cfg, primary, gen, watermarks, cand, prev, hasPrev, sinceMs, opts.DryRun, nowMs, lastStage0FP, res, 0)
			drainReaderWarnings(primary, paths, nowMs, res)
			stateChanged = stateChanged || changed
			if err != nil {
				return stateChanged, err
			}
		}
	}

	// 3. State-idempotent per-(day_local, domain) fold_trunk (L0 + aged L1/L2).
	fStats, err := runFoldTrunk(ctx, w, paths, cfg, gen, nowMs, opts.DryRun, res)
	res.TrunkL0Folded += fStats.L0Folded
	res.TrunkL1Folded += fStats.L1Folded
	res.TrunkL2Folded += fStats.L2Folded
	return stateChanged || fStats.StateDirty, err
}

func processForgotten(
	ctx context.Context,
	w *store.Writer,
	paths config.Paths,
	reader source.Reader,
	watermarks *sourceWatermarkStore,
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
		histNames, err := loadHistoricalNodeNames(ctx, w.DB(), f.NodeID)
		if err != nil {
			return 0, err
		}
		prefixes := store.SessionAnchorPrefixes(f.NodeID, f.NodeName, f.SessionKey, histNames...)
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
			NodeID:         f.NodeID,
			NodeName:       f.NodeName,
			ExtraNodeNames: histNames,
			SessionKey:     f.SessionKey,
			Reason:         reason,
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
	for _, src := range sources {
		watermarks.Delete(reader.SourceID(), src.NodeID, src.SessionKey)
	}
	return len(sources), nil
}

func loadHistoricalNodeNames(ctx context.Context, db *sql.DB, nodeID string) ([]string, error) {
	if strings.TrimSpace(nodeID) == "" {
		return nil, nil
	}
	rows, err := db.QueryContext(ctx, `
SELECT DISTINCT node_name
FROM session_bindings
WHERE node_id = ? AND node_name <> '';`, nodeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		if t := strings.TrimSpace(n); t != "" {
			names = append(names, t)
		}
	}
	return names, rows.Err()
}

func processCandidateSession(
	ctx context.Context,
	w *store.Writer,
	paths config.Paths,
	cfg *config.Config,
	reader source.Reader,
	gen llm.Generator,
	watermarks *sourceWatermarkStore,
	cand source.SessionCandidate,
	prev prevEpisodeState,
	hasPrev bool,
	sinceMs int64,
	dryRun bool,
	nowMs int64,
	lastStage0FP *stage0InputFingerprint,
	res *Result,
	reboundAttempt int,
) (bool, error) {
	binding, hasBinding, err := loadSessionBinding(ctx, w.DB(), cand.Ref.NodeID, cand.Ref.SessionKey)
	if err != nil {
		return false, err
	}
	hasDBBinding := hasBinding
	if cand.Web != nil && !hasDBBinding {
		binding = sessionBindingRow{Scope: cand.Web.Scope, Domain: cand.Web.Domain, PersonaMode: "interactive"}
		hasBinding = true
	}
	personaMode := ""
	if hasBinding {
		personaMode = binding.PersonaMode
	}

	var firstEp firstEpisodeState
	var hasFirst bool
	if hasPrev {
		firstEp, hasFirst, err = loadFirstEpisode(ctx, w.DB(), reader.SourceID(), cand.Ref.NodeID, cand.Ref.SessionKey)
		if err != nil {
			return false, err
		}
	}

	var chunks []episodeChunk
	var priorRaw []source.RawMessage
	var basePrefixHash string
	var contentRev int64
	var extractedScope string
	var lastIntactScope string
	var rewritePlan *rewriteCleanup
	detectedWorker := false
	sourceRewritten := false

	handleFullHeadLoad := func(allMsgs []source.RawMessage, rev int64, cleanup *rewriteCleanup) (bool, bool, error) {
		if len(allMsgs) == 0 {
			return false, true, nil
		}
		envHead := envelope.ProcessSession(allMsgs, cfg, envelope.SessionOptions{
			SessionApp:     cand.App,
			PersonaMode:    personaMode,
			IsContinuation: false,
		})
		if envHead.Empty {
			return false, true, nil
		}
		if envHead.SkipQuiet {
			res.EpisodesScanned++
			res.EpisodesSkipped++
			if dryRun {
				return false, true, nil
			}
			scope, domain, mode := resolveEpisodeAttribution(cfg, cand, binding, hasBinding, envHead)
			changed, uerr := upsertSkippedRange(ctx, w, reader.SourceID(), cand, allMsgs, "", rev, scope, domain, mode, nowMs, cleanup)
			if uerr != nil {
				return false, true, uerr
			}
			watermarks.Set(reader.SourceID(), cand.Ref.NodeID, cand.Ref.SessionKey, cand.UpdatedAtMs, cand.MessageCount)
			return changed, true, nil
		}

		// B3: Message-level source.since trimming on first compile (or full rewrite).
		if sinceMs > 0 {
			cutIdx, hasAnyTS := findSinceCutoff(allMsgs, sinceMs)
			if hasAnyTS && cutIdx < 0 {
				// All timestamped messages precede source.since: seal skipped_quiet watermark (keep non-automated mode!).
				res.EpisodesScanned++
				res.EpisodesSkipped++
				if dryRun {
					return false, true, nil
				}
				scope, domain, mode := resolveEpisodeAttribution(cfg, cand, binding, hasBinding, envHead)
				changed, uerr := upsertSkippedRange(ctx, w, reader.SourceID(), cand, allMsgs, "", rev, scope, domain, mode, nowMs, cleanup)
				if uerr != nil {
					return false, true, uerr
				}
				watermarks.Set(reader.SourceID(), cand.Ref.NodeID, cand.Ref.SessionKey, cand.UpdatedAtMs, cand.MessageCount)
				return changed, true, nil
			}
			if cutIdx > 0 {
				preSince := allMsgs[:cutIdx]
				priorRaw = tailMessages(preSince, 2)
				basePrefixHash = chainPrefixHash("", preSince)
				allMsgs = allMsgs[cutIdx:]
				envHead.Messages = envHead.Messages[cutIdx:]
			}
		}

		detectedWorker = envHead.DetectedWorker
		extractedScope = envHead.ExtractedScope
		contentRev = rev
		chunks = splitEpisodeChunks(allMsgs, envHead.Messages, maxEpisodeChunkMessages, maxEpisodeChunkRunes)
		return false, false, nil
	}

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
		changed, done, herr := handleFullHeadLoad(batch.Messages, batch.Rev, nil)
		if done || herr != nil {
			return changed, herr
		}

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

		var prefix, retryRaw, afterRaw []source.RawMessage
		for _, m := range batch.Messages {
			switch {
			case m.Seq < prev.FirstSeq:
				prefix = append(prefix, m)
			case m.Seq <= prev.LastSeq:
				retryRaw = append(retryRaw, m)
			default:
				afterRaw = append(afterRaw, m)
			}
		}
		if len(retryRaw) == 0 && len(afterRaw) == 0 {
			return false, nil
		}

		// Inherit Step 1 skipped_quiet if session head was automated/off or persona_mode is off.
		if (hasBinding && binding.PersonaMode == "off") ||
			(hasFirst && firstEp.FirstSeq < prev.FirstSeq && (firstEp.Mode == "automated" || firstEp.Mode == "off") && firstEp.Status == "skipped_quiet") {
			combined := append(append([]source.RawMessage(nil), retryRaw...), afterRaw...)
			res.EpisodesScanned++
			res.EpisodesSkipped++
			if dryRun {
				return false, nil
			}
			scope, domain, mode := inheritedSkipAttribution(cfg, cand, binding, hasBinding, firstEp, hasFirst)
			changed, uerr := upsertSkippedRange(ctx, w, reader.SourceID(), cand, combined, chainPrefixHash("", prefix), batch.Rev, scope, domain, mode, nowMs, nil)
			if uerr != nil {
				return false, uerr
			}
			watermarks.Set(reader.SourceID(), cand.Ref.NodeID, cand.Ref.SessionKey, cand.UpdatedAtMs, cand.MessageCount)
			return changed, nil
		}

		// If retrying from session head (no preceding prefix messages), still honor Step 1 head skip
		// and reuse head-aware envelope cleaning (DetectedWorker / Turn-1 AuthorAgent) even when initial seq >= 1.
		var retryCleaned, afterCleaned []envelope.CleanedMessage
		if len(prefix) == 0 && len(retryRaw) > 0 && (!hasFirst || firstEp.FirstSeq == prev.FirstSeq) {
			envHead := envelope.ProcessSession(batch.Messages, cfg, envelope.SessionOptions{
				SessionApp:     cand.App,
				PersonaMode:    personaMode,
				IsContinuation: false,
			})
			if envHead.SkipQuiet {
				res.EpisodesScanned++
				res.EpisodesSkipped++
				if dryRun {
					return false, nil
				}
				scope, domain, mode := resolveEpisodeAttribution(cfg, cand, binding, hasBinding, envHead)
				changed, uerr := upsertSkippedRange(ctx, w, reader.SourceID(), cand, batch.Messages, "", batch.Rev, scope, domain, mode, nowMs, nil)
				if uerr != nil {
					return false, uerr
				}
				watermarks.Set(reader.SourceID(), cand.Ref.NodeID, cand.Ref.SessionKey, cand.UpdatedAtMs, cand.MessageCount)
				return changed, nil
			}
			detectedWorker = envHead.DetectedWorker
			retryCleaned = envHead.Messages[:len(retryRaw)]
			afterCleaned = envHead.Messages[len(retryRaw):]
		} else {
			if len(retryRaw) > 0 {
				retryCleaned = envelope.CleanMessages(retryRaw, cfg.EnvelopeRules, cfg.ScopeExtractRegexes)
			}
			if len(afterRaw) > 0 {
				afterCleaned = envelope.CleanMessages(afterRaw, cfg.EnvelopeRules, cfg.ScopeExtractRegexes)
			}
		}

		priorRaw = tailMessages(prefix, 2)
		basePrefixHash = chainPrefixHash("", prefix)
		contentRev = batch.Rev
		if len(retryRaw) > 0 {
			extractedScope = firstExtractedScope(retryCleaned)
			chunks = append(chunks, splitEpisodeChunks(retryRaw, retryCleaned, maxEpisodeChunkMessages, maxEpisodeChunkRunes)...)
		}
		if len(afterRaw) > 0 {
			if extractedScope == "" {
				extractedScope = firstExtractedScope(afterCleaned)
			}
			chunks = append(chunks, splitEpisodeChunks(afterRaw, afterCleaned, maxEpisodeChunkMessages, maxEpisodeChunkRunes)...)
		}

	default:
		// Normal incremental fetch for compiled, skipped_quiet, or quarantined (resuming after quarantined.LastSeq).
		after := prev.LastMsgID
		// A backfill may amend a streamed answer and add turns in one batch.
		// Verify the prefix of this local JSONL file even on a nonempty suffix.
		isJSONLWeb := reader.SourceID() == "jsonl" && cand.Web != nil
		if isJSONLWeb {
			after = 0
		}
		batch, err := reader.LoadMessages(ctx, cand.Ref, after, 0)
		if errors.Is(err, source.ErrSessionUnavailable) || errors.Is(err, source.ErrSessionIncomplete) {
			return false, nil
		}
		if err != nil {
			appendCompileLog(paths, nowMs, "source_load_error", map[string]any{
				"node_id": cand.Ref.NodeID, "session_key": cand.Ref.SessionKey, "error": err.Error(),
			})
			return false, nil
		}

		var pendingRaw []source.RawMessage
		needFallback := isJSONLWeb || len(batch.Messages) == 0 || batch.Messages[0].Seq <= prev.LastSeq
		if needFallback {
			fullBatch := batch
			if after > 0 {
				fullBatch, err = reader.LoadMessages(ctx, cand.Ref, 0, 0)
				if err != nil {
					return false, nil
				}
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
				// Source prefix was rewritten or truncated. Locate the longest intact
				// Merkle prefix segment so earlier segments and their notes/trunk remain untouched.
				allEps, lerr := loadSessionEpisodes(ctx, w.DB(), reader.SourceID(), cand.Ref.NodeID, cand.Ref.SessionKey)
				if lerr != nil {
					return false, lerr
				}
				fork := locateEpisodePrefixFork(allEps, fullBatch.Messages)
				logFields := map[string]any{
					"node_id":     cand.Ref.NodeID,
					"session_key": cand.Ref.SessionKey,
					"prev_hash":   prev.PrefixHash,
					"actual_hash": actualPrefixHash,
				}
				if fork.HasIntactPrefix {
					logFields["intact_last_seq"] = fork.IntactLastSeq
					logFields["intact_segments"] = len(fork.IntactEps)
				}
				appendCompileLog(paths, nowMs, "source_prefix_rewritten", logFields)

				if !fork.HasIntactPrefix {
					sourceRewritten = true
					rewritePlan = &rewriteCleanup{full: true}
					changed, done, herr := handleFullHeadLoad(fullBatch.Messages, fullBatch.Rev, rewritePlan)
					if done || herr != nil {
						return changed, herr
					}
				} else {
					rewritePlan = newPartialRewriteCleanup(cfg, reader.SourceID(), cand.App, personaMode, fork)
					if len(fork.TailMsgs) == 0 {
						if dryRun {
							return false, nil
						}
						lastIntactFirstSeq := fork.IntactEps[len(fork.IntactEps)-1].FirstSeq
						changed, cerr := commitTruncatedTailRewrite(ctx, w, reader.SourceID(), cand.Ref, rewritePlan, lastIntactFirstSeq, cand.UpdatedAtMs, fullBatch.Rev)
						if cerr != nil {
							return false, cerr
						}
						watermarks.Set(reader.SourceID(), cand.Ref.NodeID, cand.Ref.SessionKey, cand.UpdatedAtMs, cand.MessageCount)
						return changed, nil
					}
					pendingRaw = fork.TailMsgs
					priorRaw = tailMessages(fork.IntactMsgs, 2)
					basePrefixHash = fork.IntactHash
					contentRev = fullBatch.Rev
					lastIntactScope = fork.LastIntactScope
				}
			} else {
				if len(newerMsgs) == 0 {
					// A metadata-only rewrite can change the file revision without advancing time.
					if !dryRun {
						if cand.UpdatedAtMs > prev.LastMsgTime || fullBatch.Rev != prev.ContentRev {
							if err := advanceEpisodeMetadata(ctx, w, reader.SourceID(), cand.Ref.NodeID, cand.Ref.SessionKey, prev.FirstSeq, cand.UpdatedAtMs, fullBatch.Rev); err != nil {
								return false, err
							}
						}
						watermarks.Set(reader.SourceID(), cand.Ref.NodeID, cand.Ref.SessionKey, cand.UpdatedAtMs, cand.MessageCount)
					}
					return false, nil
				}
				pendingRaw = newerMsgs
				priorRaw = tailMessages(prefixMsgs, 2)
				basePrefixHash = actualPrefixHash
				contentRev = fullBatch.Rev
			}
		} else {
			// Fast incremental path succeeded!
			pendingRaw = batch.Messages
			contentRev = batch.Rev
			basePrefixHash = prev.PrefixHash
			priorRaw = fetchPriorContext(ctx, reader, cand.Ref, prev.LastMsgID, prev.LastSeq)
		}

		if !sourceRewritten {
			if len(pendingRaw) == 0 {
				return false, nil
			}
			// B1: Inherit session-level Step 1 skipped_quiet from first episode (mode IN ('automated','off')) or persona_mode=='off'.
			if (hasBinding && binding.PersonaMode == "off") ||
				(hasFirst && (firstEp.Mode == "automated" || firstEp.Mode == "off") && firstEp.Status == "skipped_quiet") {
				res.EpisodesScanned++
				res.EpisodesSkipped++
				if dryRun {
					return false, nil
				}
				scope, domain, mode := inheritedSkipAttribution(cfg, cand, binding, hasBinding, firstEp, hasFirst)
				changed, uerr := upsertSkippedRange(ctx, w, reader.SourceID(), cand, pendingRaw, basePrefixHash, contentRev, scope, domain, mode, nowMs, rewritePlan)
				if uerr != nil {
					return false, uerr
				}
				watermarks.Set(reader.SourceID(), cand.Ref.NodeID, cand.Ref.SessionKey, cand.UpdatedAtMs, cand.MessageCount)
				return changed, nil
			}

			// Continuation segment: do NOT re-run session-head Step 1 rules (ignore_first_message_regex / sentinel).
			envRes := envelope.ProcessSession(pendingRaw, cfg, envelope.SessionOptions{
				SessionApp:     cand.App,
				PersonaMode:    personaMode,
				IsContinuation: true,
			})
			if envRes.Empty {
				return false, nil
			}
			if envRes.SkipQuiet {
				res.EpisodesScanned++
				res.EpisodesSkipped++
				if dryRun {
					return false, nil
				}
				scope, domain, mode := resolveEpisodeAttribution(cfg, cand, binding, hasBinding, envRes)
				changed, uerr := upsertSkippedRange(ctx, w, reader.SourceID(), cand, pendingRaw, basePrefixHash, contentRev, scope, domain, mode, nowMs, rewritePlan)
				if uerr != nil {
					return false, uerr
				}
				watermarks.Set(reader.SourceID(), cand.Ref.NodeID, cand.Ref.SessionKey, cand.UpdatedAtMs, cand.MessageCount)
				return changed, nil
			}
			extractedScope = envRes.ExtractedScope
			chunks = splitEpisodeChunks(pendingRaw, envRes.Messages, maxEpisodeChunkMessages, maxEpisodeChunkRunes)
		}
	}

	if len(chunks) == 0 {
		return false, nil
	}

	runningPrefixHash := basePrefixHash
	curPriorRaw := priorRaw
	allSettled := true
	anyChanged := false
	lastConcreteScope := ""
	if hasPrev && !sourceRewritten {
		if lastIntactScope != "" {
			lastConcreteScope = lastIntactScope
		} else if prev.Scope != "" && prev.Scope != "workspace:general" && rewritePlan == nil {
			lastConcreteScope = prev.Scope
		} else if hasFirst && firstEp.Scope != "" && firstEp.Scope != "workspace:general" {
			lastConcreteScope = firstEp.Scope
		}
	}

	yieldAndReconcile := func() (done bool, doneChanged bool, err error) {
		yChanged, yerr := yieldStage0IfInputsChanged(ctx, w, paths, cfg, reader, nowMs, lastStage0FP, res)
		if yerr != nil {
			return true, anyChanged, yerr
		}
		if !yChanged {
			return false, anyChanged, nil
		}
		anyChanged = true
		if isSessionTombstoned(ctx, w.DB(), cand.Ref.NodeID, cand.Ref.NodeName, cand.Ref.SessionKey) {
			watermarks.Delete(reader.SourceID(), cand.Ref.NodeID, cand.Ref.SessionKey)
			allSettled = false
			return true, anyChanged, nil
		}
		newBinding, newHasBinding, berr := loadSessionBinding(ctx, w.DB(), cand.Ref.NodeID, cand.Ref.SessionKey)
		if berr != nil {
			return true, anyChanged, berr
		}
		if newHasBinding && newBinding.PersonaMode == "off" {
			watermarks.Delete(reader.SourceID(), cand.Ref.NodeID, cand.Ref.SessionKey)
			allSettled = false
			return true, anyChanged, nil
		}
		eps, lerr := loadSessionEpisodes(ctx, w.DB(), reader.SourceID(), cand.Ref.NodeID, cand.Ref.SessionKey)
		if lerr != nil {
			return true, anyChanged, lerr
		}
		if len(eps) == 0 {
			watermarks.Delete(reader.SourceID(), cand.Ref.NodeID, cand.Ref.SessionKey)
			allSettled = false
			if reboundAttempt < 2 {
				rChanged, rerr := processCandidateSession(ctx, w, paths, cfg, reader, gen, watermarks, cand, prevEpisodeState{}, false, sinceMs, dryRun, nowMs, lastStage0FP, res, reboundAttempt+1)
				return true, anyChanged || rChanged, rerr
			}
			return true, anyChanged, nil
		}
		hasDBBinding = newHasBinding
		if newHasBinding {
			binding = newBinding
			hasBinding = true
		}
		return false, anyChanged, nil
	}

	for idx, ch := range chunks {
		if ctx.Err() != nil {
			return anyChanged, ctx.Err()
		}
		res.EpisodesScanned++
		runningPrefixHash = chainPrefixHash(runningPrefixHash, ch.Raw)
		isLastChunk := idx == len(chunks)-1
		var chunkCleanup *rewriteCleanup
		if idx == 0 {
			chunkCleanup = rewritePlan
		}

		chunkScopeHint := firstExtractedScope(ch.Cleaned)
		if chunkScopeHint == "" || chunkScopeHint == "workspace:general" {
			if extractedScope != "" && extractedScope != "workspace:general" {
				chunkScopeHint = extractedScope
			} else if chunkScopeHint == "" {
				chunkScopeHint = extractedScope
			}
		}
		if (chunkScopeHint == "" || chunkScopeHint == "workspace:general") && cand.Web != nil && !hasDBBinding && !cand.Web.ExplicitScope && lastConcreteScope != "" {
			chunkScopeHint = lastConcreteScope
		}
		envChunk := envelope.SessionResult{
			DetectedWorker: detectedWorker,
			ExtractedScope: chunkScopeHint,
			Messages:       ch.Cleaned,
		}
		scope, domain, mode := resolveEpisodeAttribution(cfg, cand, binding, hasBinding, envChunk)
		if cand.Web != nil && !hasDBBinding {
			if !cand.Web.ExplicitScope && (scope == "" || scope == "workspace:general") && envChunk.ExtractedScope != "" {
				if !cand.Web.ExplicitDomain || cfg.IsDomainVisible(envChunk.ExtractedScope, cand.Web.Domain) {
					scope = envChunk.ExtractedScope
				}
			}
			if !cand.Web.ExplicitDomain {
				domain = resolveVisibleDomain(cfg, scope, "")
			} else {
				domain = resolveVisibleDomain(cfg, scope, domain)
			}
		}
		if scope != "" && scope != "workspace:general" {
			lastConcreteScope = scope
		}

		firstSeq, lastSeq, firstMsgID, lastMsgID, occurredAt, epLastMsgTime := episodeSpanAndTimes(ch.Raw, cand.UpdatedAtMs, isLastChunk, nowMs)

		priorCleaned := envelope.CleanMessages(curPriorRaw, cfg.EnvelopeRules, cfg.ScopeExtractRegexes)

		// Dual-channel extraction gate (Channel A Recall-First + Channel B deduplicated Friction(E)).
		gateRes := EvaluateGate(cfg, cand, priorCleaned, ch.Cleaned)
		if !gateRes.Enter {
			res.EpisodesSkipped++
			if !dryRun {
				changed, uerr := upsertSkippedEpisode(ctx, w, reader.SourceID(), cand.Ref, firstSeq, lastSeq, firstMsgID, lastMsgID, epLastMsgTime, contentRev, runningPrefixHash, scope, domain, mode, occurredAt, nowMs, chunkCleanup)
				if uerr != nil {
					return anyChanged, uerr
				}
				if changed {
					anyChanged = true
				}
				if done, outChanged, yerr := yieldAndReconcile(); done || yerr != nil {
					return outChanged, yerr
				}
			}
			curPriorRaw = tailMessages(ch.Raw, 2)
			continue
		}

		if dryRun {
			res.EpisodesCompiled++
			curPriorRaw = tailMessages(ch.Raw, 2)
			continue
		}

		if gen == nil {
			return anyChanged, fmt.Errorf("stage 1 extract_episode requires configured llm.Generator")
		}

		// Prepare directories for prompt anti-drift injection.
		activeRules, _ := loadActiveRuleSummaries(ctx, w.DB())
		activeMarks, _ := loadActiveMarkSummaries(ctx, w.DB())
		recentNotes, _ := loadRecentScopeNotes(ctx, w.DB(), scope)

		req := buildExtractEpisodeRequest(
			cfg, cand, scope, domain, mode, gateRes.MarksOnly,
			priorCleaned, ch.Cleaned, gateRes,
			activeRules, activeMarks, recentNotes,
		)

		chunkHasPrev := hasPrev && idx == 0
		handleFailure := func(cause error) (stopLoop bool, ferr error) {
			status, fChanged, err := recordEpisodeFailure(ctx, w, paths, reader.SourceID(), cand.Ref, firstSeq, lastSeq, firstMsgID, lastMsgID, epLastMsgTime, contentRev, runningPrefixHash, scope, domain, mode, prev, chunkHasPrev, occurredAt, nowMs, chunkCleanup, cause, res)
			if err != nil {
				return true, err
			}
			if fChanged {
				anyChanged = true
			}
			if status == "retry_pending" {
				allSettled = false
				return true, nil
			}
			if done, _, yerr := yieldAndReconcile(); done || yerr != nil {
				return true, yerr
			}
			curPriorRaw = tailMessages(ch.Raw, 2)
			return false, nil
		}
		resp, llmErr := gen.GenerateJSON(ctx, req)
		if ctx.Err() != nil {
			return anyChanged, ctx.Err()
		}
		if llmErr == nil || resp.InputTokens > 0 || resp.OutputTokens > 0 {
			recordLLMUsage(paths, nowMs, req.TaskName, cfg.LLM.Model, resp, res)
		}
		if llm.IsTransientOrQuotaError(llmErr) {
			return anyChanged, &llmAbort{task: req.TaskName, cause: llmErr}
		}
		var parsed extractOutput
		if llmErr == nil {
			if err := json.Unmarshal(resp.RawJSON, &parsed); err != nil {
				llmErr = fmt.Errorf("parse extract_episode json: %w", err)
			} else if parsed.Notes == nil || parsed.RuleUpdates == nil || parsed.Marks == nil {
				llmErr = errors.New("extract_episode response requires notes, rule_updates and marks arrays")
			}
		}
		if llmErr != nil {
			stop, ferr := handleFailure(llmErr)
			if ferr != nil {
				return anyChanged, ferr
			}
			if stop {
				break
			}
			continue
		}

		// Single-writer validated transaction commit.
		tx, err := w.DB().BeginTx(ctx, nil)
		if err != nil {
			return anyChanged, err
		}

		if err := applyRewriteCleanup(ctx, tx, reader.SourceID(), cand.Ref, chunkCleanup); err != nil {
			_ = tx.Rollback()
			return anyChanged, err
		}

		notesAdded, rulesAdded, marksAdded, applyErr := applyExtractedEpisode(
			ctx, tx, paths, cfg, cand, scope, domain, mode, resp.ModelID,
			priorCleaned, ch.Cleaned, gateRes, parsed, nowMs,
		)
		if applyErr != nil {
			_ = tx.Rollback()
			stop, ferr := handleFailure(applyErr)
			if ferr != nil {
				return anyChanged, ferr
			}
			if stop {
				break
			}
			continue
		}

		hasRedirInt := 0
		if gateRes.HasHumanRedirect {
			hasRedirInt = 1
		}
		if err := upsertEpisodeRow(ctx, tx, reader.SourceID(), cand.Ref.NodeID, cand.Ref.SessionKey,
			firstSeq, lastSeq, firstMsgID, lastMsgID, epLastMsgTime, contentRev, runningPrefixHash,
			scope, domain, mode, "compiled", 0, gateRes.ToolCallCount, hasRedirInt, occurredAt, nowMs); err != nil {
			_ = tx.Rollback()
			stop, ferr := handleFailure(err)
			if ferr != nil {
				return anyChanged, ferr
			}
			if stop {
				break
			}
			continue
		}

		if notesAdded > 0 || rulesAdded > 0 || marksAdded > 0 || chunkCleanup != nil {
			if _, err := store.BumpRev(ctx, tx); err != nil {
				_ = tx.Rollback()
				return anyChanged, err
			}
			anyChanged = true
		}
		if err := tx.Commit(); err != nil {
			return anyChanged, err
		}

		res.EpisodesCompiled++
		res.NotesInserted += notesAdded
		res.RulesUpdated += rulesAdded
		res.MarksUpserted += marksAdded
		curPriorRaw = tailMessages(ch.Raw, 2)

		// Inter-unit Stage 0 yield: only runs when new inbox/ files or outbox.jsonl changes are detected.
		if done, outChanged, yerr := yieldAndReconcile(); done || yerr != nil {
			return outChanged, yerr
		}
	}

	if !dryRun && allSettled {
		watermarks.Set(reader.SourceID(), cand.Ref.NodeID, cand.Ref.SessionKey, cand.UpdatedAtMs, cand.MessageCount)
	}
	return anyChanged, nil
}
