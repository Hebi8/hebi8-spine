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
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/envelope"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/internal/llm"
	"github.com/Hebi8/hebi8-spine/internal/source"
	"github.com/Hebi8/hebi8-spine/internal/store"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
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

	// 1. Forgotten Tombstone In-Place Redaction via Reader.ScanForgotten.
	var readers []source.Reader
	if primary != nil {
		redactedCount, err := processForgotten(ctx, w, paths, primary, watermarks, nowMs, opts.DryRun, res)
		if err != nil {
			return stateChanged, err
		}
		if redactedCount > 0 {
			res.ForgottenRedacted += redactedCount
			stateChanged = true
		}
		readers = append(readers, primary)
		if primary.SourceID() == "h8c" {
			readers = append(readers, source.NewJSONLReader(paths.WebChatsDir()).WithWebRoutes(cfg))
		}
	}

	// 2. Keep independent episode/watermark keys and use only the primary
	// reader for MCP authority back-binding during inter-unit Stage 0 yields.
	for _, reader := range readers {
		sinceMs := parseSinceMs(cfg.Source.Since)
		candidates, err := reader.ScanCandidates(ctx, sinceMs)
		drainReaderWarnings(reader, paths, nowMs, res)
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

			prev, hasPrev, err := loadLatestEpisode(ctx, w.DB(), reader.SourceID(), cand.Ref.NodeID, cand.Ref.SessionKey)
			if err != nil {
				return stateChanged, err
			}

			// Check if candidate has new activity or is eligible for retry.
			// Never compare list-level cand.MessageCount (e.g., Wake step_count) against prev.LastSeq+1 or prev.LastMsgID!
			// Also allow quarantined sessions to resume compiling newly arrived messages (seq > quarantined.LastSeq).
			if hasPrev && prev.Status != "retry_pending" {
				// Only a settled list watermark covers the whole session. A committed prefix
				// can share its last timestamp with a suffix deferred by rate limiting.
				wm, hasWM := watermarks.Get(reader.SourceID(), cand.Ref.NodeID, cand.Ref.SessionKey)
				if hasWM && cand.UpdatedAtMs <= wm.UpdatedAtMs && cand.MessageCount == wm.MessageCount &&
					(reader.SourceID() != "jsonl" || cand.Web == nil || cand.Web.Revision == prev.ContentRev) {
					continue
				}
			}

			changed, err := processCandidateSession(ctx, w, paths, cfg, reader, primary, gen, watermarks, cand, prev, hasPrev, sinceMs, opts.DryRun, nowMs, lastStage0FP, res)
			drainReaderWarnings(reader, paths, nowMs, res)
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
	reader, primary source.Reader,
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

		// If retrying from session head (no preceding prefix messages), still honor Step 1 head skip even when initial seq >= 1.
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
		}

		priorRaw = tailMessages(prefix, 2)
		basePrefixHash = chainPrefixHash("", prefix)
		contentRev = batch.Rev
		if len(retryRaw) > 0 {
			retryCleaned := envelope.CleanMessages(retryRaw, cfg.EnvelopeRules, cfg.ScopeExtractRegexes)
			extractedScope = firstExtractedScope(retryCleaned)
			chunks = append(chunks, splitEpisodeChunks(retryRaw, retryCleaned, maxEpisodeChunkMessages, maxEpisodeChunkRunes)...)
		}
		if len(afterRaw) > 0 {
			afterCleaned := envelope.CleanMessages(afterRaw, cfg.EnvelopeRules, cfg.ScopeExtractRegexes)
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

		firstSeq := ch.Raw[0].Seq
		lastSeq := ch.Raw[len(ch.Raw)-1].Seq
		firstMsgID := ch.Raw[0].ID
		lastMsgID := ch.Raw[len(ch.Raw)-1].ID
		if firstMsgID < 1 {
			firstMsgID = 1
		}
		if lastMsgID < firstMsgID {
			lastMsgID = firstMsgID
		}
		chunkMaxTime := maxMessageTime(ch.Raw)
		occurredAt := chunkMaxTime
		if occurredAt <= 0 {
			occurredAt = cand.UpdatedAtMs
		}
		if occurredAt <= 0 {
			occurredAt = nowMs
		}
		epLastMsgTime := chunkMaxTime
		if isLastChunk && cand.UpdatedAtMs > epLastMsgTime {
			epLastMsgTime = cand.UpdatedAtMs
		}
		if epLastMsgTime <= 0 {
			epLastMsgTime = occurredAt
		}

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
				if yChanged, yerr := yieldStage0IfInputsChanged(ctx, w, paths, cfg, primary, nowMs, lastStage0FP, res); yerr != nil {
					return anyChanged, yerr
				} else if yChanged {
					anyChanged = true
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
			status, fChanged, ferr := recordEpisodeFailure(ctx, w, paths, reader.SourceID(), cand.Ref, firstSeq, lastSeq, firstMsgID, lastMsgID, epLastMsgTime, contentRev, runningPrefixHash, scope, domain, mode, prev, chunkHasPrev, occurredAt, nowMs, chunkCleanup, llmErr, res)
			if ferr != nil {
				return anyChanged, ferr
			}
			if fChanged {
				anyChanged = true
			}
			if status == "retry_pending" {
				allSettled = false
				break
			}
			// Quarantined: isolate ONLY this chunk and continue compiling subsequent chunks!
			curPriorRaw = tailMessages(ch.Raw, 2)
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
			status, fChanged, ferr := recordEpisodeFailure(ctx, w, paths, reader.SourceID(), cand.Ref, firstSeq, lastSeq, firstMsgID, lastMsgID, epLastMsgTime, contentRev, runningPrefixHash, scope, domain, mode, prev, chunkHasPrev, occurredAt, nowMs, chunkCleanup, applyErr, res)
			if ferr != nil {
				return anyChanged, ferr
			}
			if fChanged {
				anyChanged = true
			}
			if status == "retry_pending" {
				allSettled = false
				break
			}
			curPriorRaw = tailMessages(ch.Raw, 2)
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
			status, fChanged, ferr := recordEpisodeFailure(ctx, w, paths, reader.SourceID(), cand.Ref, firstSeq, lastSeq, firstMsgID, lastMsgID, epLastMsgTime, contentRev, runningPrefixHash, scope, domain, mode, prev, chunkHasPrev, occurredAt, nowMs, chunkCleanup, err, res)
			if ferr != nil {
				return anyChanged, ferr
			}
			if fChanged {
				anyChanged = true
			}
			if status == "retry_pending" {
				allSettled = false
				break
			}
			curPriorRaw = tailMessages(ch.Raw, 2)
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
		if yChanged, yerr := yieldStage0IfInputsChanged(ctx, w, paths, cfg, primary, nowMs, lastStage0FP, res); yerr != nil {
			return anyChanged, yerr
		} else if yChanged {
			anyChanged = true
		}
	}

	if !dryRun && allSettled {
		watermarks.Set(reader.SourceID(), cand.Ref.NodeID, cand.Ref.SessionKey, cand.UpdatedAtMs, cand.MessageCount)
	}
	return anyChanged, nil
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
		if cand.Web != nil && cand.Web.ExplicitDomain {
			return resolveVisibleDomain(cfg, scope, sessionDomain)
		}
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
		} else if cm.AuthorKind == envelope.AuthorHuman && cm.Raw.Anchor != "" && cm.CleanText != "" {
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

	truncateAndAudit := func(field, s string, limit int) string {
		if limit <= 0 {
			return s
		}
		origRunes := utf8.RuneCountInString(s)
		if origRunes <= limit {
			return s
		}
		appendCompileLog(paths, nowMs, "extract_field_truncated", map[string]any{
			"field":       field,
			"orig_runes":  origRunes,
			"limit":       limit,
			"session_key": cand.Ref.SessionKey,
		})
		return truncateRunes(s, limit)
	}

	// 1. Notes (strictly forbidden when gateRes.MarksOnly == true / zero human turns!).
	if !gateRes.MarksOnly {
		for _, n := range out.Notes {
			title := truncateAndAudit("note.title", strings.TrimSpace(redactAndCount("note.title", n.Title)), cfg.Quotas.NoteTitleMaxRunes)
			decision := truncateAndAudit("note.decision", strings.TrimSpace(redactAndCount("note.decision", n.Decision)), cfg.Quotas.NoteDecisionMaxRunes)
			if title == "" || decision == "" {
				continue
			}
			techWhy := truncateAndAudit("note.tech_why", strings.TrimSpace(redactAndCount("note.tech_why", n.TechWhy)), cfg.Quotas.NoteTechWhyMaxRunes)
			premise := truncateAndAudit("note.premise", strings.TrimSpace(redactAndCount("note.premise", n.Premise)), cfg.Quotas.NotePremiseMaxRunes)
			painSummary := truncateAndAudit("note.pain_summary", strings.TrimSpace(redactAndCount("note.pain_summary", n.PainSummary)), cfg.Quotas.NotePainSummaryMaxRunes)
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

			humanQuote = truncateAndAudit("note.human_quote", humanQuote, cfg.Quotas.NoteHumanQuoteMaxRunes)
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

			stmt := truncateAndAudit("rule_updates.statement", strings.TrimSpace(redactAndCount("rule.statement", ru.Statement)), cfg.Quotas.SlotStatementMaxRunes)
			prem := truncateAndAudit("rule_updates.premise", strings.TrimSpace(redactAndCount("rule.premise", ru.Premise)), cfg.Quotas.SlotPremiseMaxRunes)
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
			lesson := truncateAndAudit("marks.lesson", strings.TrimSpace(redactAndCount("mark.lesson", mk.Lesson)), cfg.Quotas.MarkLessonMaxRunes)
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
	cleanup *rewriteCleanup,
	cause error,
	res *Result,
) (string, bool, error) {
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
		return status, false, err
	}
	defer tx.Rollback()

	if err := applyRewriteCleanup(ctx, tx, sourceID, ref, cleanup); err != nil {
		return status, false, err
	}

	if err := upsertEpisodeRow(ctx, tx, sourceID, ref.NodeID, ref.SessionKey,
		firstSeq, lastSeq, firstMsgID, lastMsgID, lastMsgTime, contentRev, prefixHash,
		scope, domain, mode, status, retryCount, 0, 0, occurredAt, nowMs); err != nil {
		return status, false, err
	}
	if cleanup != nil {
		if _, err := store.BumpRev(ctx, tx); err != nil {
			return status, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return status, false, err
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
	return status, cleanup != nil, nil
}

func upsertSkippedRange(
	ctx context.Context,
	w *store.Writer,
	sourceID string,
	cand source.SessionCandidate,
	msgs []source.RawMessage,
	basePrefixHash string,
	contentRev int64,
	scope, domain, mode string,
	nowMs int64,
	cleanup *rewriteCleanup,
) (bool, error) {
	firstSeq := msgs[0].Seq
	lastSeq := msgs[len(msgs)-1].Seq
	firstMsgID := msgs[0].ID
	lastMsgID := msgs[len(msgs)-1].ID
	if firstMsgID < 1 {
		firstMsgID = 1
	}
	if lastMsgID < firstMsgID {
		lastMsgID = firstMsgID
	}
	maxTime := maxMessageTime(msgs)
	occurredAt := maxTime
	if occurredAt <= 0 {
		occurredAt = cand.UpdatedAtMs
	}
	if occurredAt <= 0 {
		occurredAt = nowMs
	}
	epLastMsgTime := maxTime
	if cand.UpdatedAtMs > epLastMsgTime {
		epLastMsgTime = cand.UpdatedAtMs
	}
	if epLastMsgTime <= 0 {
		epLastMsgTime = occurredAt
	}
	prefixHash := chainPrefixHash(basePrefixHash, msgs)
	return upsertSkippedEpisode(ctx, w, sourceID, cand.Ref, firstSeq, lastSeq, firstMsgID, lastMsgID, epLastMsgTime, contentRev, prefixHash, scope, domain, mode, occurredAt, nowMs, cleanup)
}

func upsertSkippedEpisode(
	ctx context.Context,
	w *store.Writer,
	sourceID string,
	ref source.SessionRef,
	firstSeq, lastSeq, firstMsgID, lastMsgID, lastMsgTime, contentRev int64,
	prefixHash, scope, domain, mode string,
	occurredAt, nowMs int64,
	cleanup *rewriteCleanup,
) (bool, error) {
	tx, err := w.DB().BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	if err := applyRewriteCleanup(ctx, tx, sourceID, ref, cleanup); err != nil {
		return false, err
	}
	if err := upsertEpisodeRow(ctx, tx, sourceID, ref.NodeID, ref.SessionKey,
		firstSeq, lastSeq, firstMsgID, lastMsgID, lastMsgTime, contentRev, prefixHash,
		scope, domain, mode, "skipped_quiet", 0, 0, 0, occurredAt, nowMs); err != nil {
		return false, err
	}
	if cleanup != nil {
		if _, err := store.BumpRev(ctx, tx); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return cleanup != nil, nil
}

func advanceEpisodeMetadata(ctx context.Context, w *store.Writer, sourceID, nodeID, sessionKey string, firstSeq, newLastMsgTime, rev int64) error {
	_, err := w.DB().ExecContext(ctx, `
UPDATE episodes
SET last_msg_time = max(last_msg_time, ?), content_rev = ?
WHERE source_id = ? AND node_id = ? AND session_key = ? AND first_seq = ?;`,
		newLastMsgTime, rev, sourceID, nodeID, sessionKey, firstSeq)
	return err
}

func findSinceCutoff(msgs []source.RawMessage, sinceMs int64) (cutIdx int, hasAnyTimestamp bool) {
	cutIdx = -1
	for i, m := range msgs {
		if m.Time > 0 {
			hasAnyTimestamp = true
			if m.Time >= sinceMs {
				cutIdx = i
				break
			}
		}
	}
	return cutIdx, hasAnyTimestamp
}

func splitEpisodeChunks(raw []source.RawMessage, cleaned []envelope.CleanedMessage, maxMsgs, maxRunes int) []episodeChunk {
	if len(raw) == 0 {
		return nil
	}
	if maxMsgs <= 0 {
		maxMsgs = maxEpisodeChunkMessages
	}
	if maxRunes <= 0 {
		maxRunes = maxEpisodeChunkRunes
	}
	var chunks []episodeChunk
	start := 0
	curRunes, curBytes := 0, 0
	for i, msg := range cleaned {
		msgRunes := utf8.RuneCountInString(msg.CleanText)
		var rendered strings.Builder
		writeCleanedMsg(&rendered, msg)
		if i > start && (i-start >= maxMsgs || curRunes+msgRunes > maxRunes || curBytes+rendered.Len() > maxEpisodeChunkBytes) {
			chunks = append(chunks, episodeChunk{
				Raw:     raw[start:i],
				Cleaned: cleaned[start:i],
			})
			start = i
			curRunes, curBytes = 0, 0
		}
		curRunes += msgRunes
		curBytes += rendered.Len()
	}
	if start < len(raw) {
		chunks = append(chunks, episodeChunk{
			Raw:     raw[start:],
			Cleaned: cleaned[start:],
		})
	}
	return chunks
}

func maxMessageTime(msgs []source.RawMessage) int64 {
	var mx int64
	for _, m := range msgs {
		if m.Time > mx {
			mx = m.Time
		}
	}
	return mx
}

func firstExtractedScope(cleaned []envelope.CleanedMessage) string {
	fallback := ""
	for _, cm := range cleaned {
		if cm.ExtractedScope == "" {
			continue
		}
		if cm.ExtractedScope != "workspace:general" {
			return cm.ExtractedScope
		}
		if fallback == "" {
			fallback = cm.ExtractedScope
		}
	}
	return fallback
}

func inheritedSkipAttribution(
	cfg *config.Config,
	cand source.SessionCandidate,
	binding sessionBindingRow,
	hasBinding bool,
	firstEp firstEpisodeState,
	hasFirst bool,
) (scope, domain, mode string) {
	if hasBinding {
		scope = binding.Scope
		domain = binding.Domain
		if !cfg.HasDomain(domain) {
			domain, _ = cfg.ResolveDomain(scope, "")
		}
		if binding.PersonaMode == "off" {
			return scope, domain, "off"
		}
	} else if hasFirst {
		scope = firstEp.Scope
		domain = firstEp.Domain
		if !cfg.HasDomain(domain) {
			domain, _ = cfg.ResolveDomain(scope, "")
		}
	} else {
		scopeInfo := spine.ResolveScope(cfg, cand.ProjectPath, "", "", "")
		scope = scopeInfo.Scope
		domain, _ = cfg.ResolveDomain(scope, "")
	}
	if hasFirst && (firstEp.Mode == "automated" || firstEp.Mode == "off") {
		return scope, domain, firstEp.Mode
	}
	return scope, domain, "automated"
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

func yieldStage0IfInputsChanged(
	ctx context.Context,
	w *store.Writer,
	paths config.Paths,
	cfg *config.Config,
	reader source.Reader,
	nowMs int64,
	lastFP *stage0InputFingerprint,
	res *Result,
) (bool, error) {
	curFP := captureStage0InputFingerprint(paths)
	if lastFP != nil && !curFP.hasNewInputSince(*lastFP) {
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
	if lastFP != nil {
		*lastFP = captureStage0InputFingerprint(paths)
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

func resolveVisibleDomain(cfg *config.Config, scope, preferred string) string {
	preferred = strings.TrimSpace(preferred)
	if preferred != "" && cfg.HasDomain(preferred) && cfg.IsDomainVisible(scope, preferred) {
		return preferred
	}
	d, _ := cfg.ResolveDomain(scope, "")
	if d != "" && cfg.IsDomainVisible(scope, d) {
		return d
	}
	for _, cand := range cfg.Domains {
		if cfg.IsDomainVisible(scope, cand) {
			return cand
		}
	}
	return d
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
		domain = resolveVisibleDomain(cfg, scope, binding.Domain)
		mode = binding.PersonaMode
		if envRes.SkipQuiet {
			if envRes.SkipReason == "persona_mode_off" {
				mode = "off"
			} else {
				mode = "automated"
			}
		}
		return scope, domain, mode
	}

	rawHint := envRes.ExtractedScope
	scopeInfo := spine.ResolveScope(cfg, cand.ProjectPath, "", "", "")
	scope = scopeInfo.Scope
	if scope == "workspace:general" && rawHint != "" {
		scope = rawHint
	}
	domain = resolveVisibleDomain(cfg, scope, "")

	// Step 1 session-level skips explicitly stamp mode = "off" or "automated" so subsequent
	// incremental segments inherit skipped_quiet cleanly (B1).
	if envRes.SkipQuiet {
		if envRes.SkipReason == "persona_mode_off" {
			return scope, domain, "off"
		}
		return scope, domain, "automated"
	}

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
			// Agent-dispatched session that passed Step 1 uses "worker" so a later human takeover
			// in Segment 2 is not blocked by Step 1 automated skip inheritance.
			mode = "worker"
		default:
			mode = "interactive"
		}
	}
	return scope, domain, mode
}

func episodeAnchorPrefixes(ref source.SessionRef) []string {
	if ref.SourceID == "jsonl" {
		return []string{source.JSONLAnchorPrefix(ref.Locator)}
	}
	return store.SessionAnchorPrefixes(ref.NodeID, ref.NodeName, ref.SessionKey)
}

func isSessionTombstoned(ctx context.Context, db *sql.DB, nodeID, nodeName, sessionKey string) bool {
	prefixes := store.SessionAnchorPrefixes(nodeID, nodeName, sessionKey)
	for _, p := range prefixes {
		var one int
		if err := db.QueryRowContext(ctx, `SELECT 1 FROM tombstones WHERE source_anchor = ?`, p).Scan(&one); err == nil {
			return true
		}
	}
	return false
}

func loadFirstEpisode(ctx context.Context, db *sql.DB, sourceID, nodeID, sessionKey string) (firstEpisodeState, bool, error) {
	var st firstEpisodeState
	err := db.QueryRowContext(ctx, `
SELECT first_seq, mode, status, scope, domain
FROM episodes
WHERE source_id = ? AND node_id = ? AND session_key = ?
ORDER BY first_seq ASC
LIMIT 1;`, sourceID, nodeID, sessionKey).Scan(&st.FirstSeq, &st.Mode, &st.Status, &st.Scope, &st.Domain)
	if errors.Is(err, sql.ErrNoRows) {
		return firstEpisodeState{}, false, nil
	}
	if err != nil {
		return firstEpisodeState{}, false, err
	}
	return st, true, nil
}

func loadLatestEpisode(ctx context.Context, db *sql.DB, sourceID, nodeID, sessionKey string) (prevEpisodeState, bool, error) {
	var st prevEpisodeState
	err := db.QueryRowContext(ctx, `
SELECT first_seq, last_seq, first_msg_id, last_msg_id, last_msg_time, content_rev, prefix_hash, status, retry_count, scope
FROM episodes
WHERE source_id = ? AND node_id = ? AND session_key = ?
ORDER BY last_seq DESC
LIMIT 1;`, sourceID, nodeID, sessionKey).Scan(
		&st.FirstSeq, &st.LastSeq, &st.FirstMsgID, &st.LastMsgID,
		&st.LastMsgTime, &st.ContentRev, &st.PrefixHash, &st.Status, &st.RetryCount, &st.Scope,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return prevEpisodeState{}, false, nil
	}
	if err != nil {
		return prevEpisodeState{}, false, err
	}
	return st, true, nil
}

type storedEpisodeSegment struct {
	FirstSeq   int64
	LastSeq    int64
	FirstMsgID int64
	LastMsgID  int64
	PrefixHash string
	Scope      string
}

type prefixForkResult struct {
	HasIntactPrefix bool
	IntactLastSeq   int64
	IntactHash      string
	IntactMsgs      []source.RawMessage
	IntactEps       []storedEpisodeSegment
	DroppedEps      []storedEpisodeSegment
	TailMsgs        []source.RawMessage
	LastIntactScope string
}

type rewriteCleanup struct {
	full            bool
	sourceID        string
	intactLastSeq   int64
	intactAnchors   map[string]bool
	intactMsgIDs    map[int64]bool
	tailAnchors     map[string]bool
	tailMsgIDs      map[int64]bool
	intactEpisodes  []storedEpisodeSegment
	droppedEpisodes []storedEpisodeSegment
	intactCleaned   []envelope.CleanedMessage
}

func loadSessionEpisodes(ctx context.Context, db *sql.DB, sourceID, nodeID, sessionKey string) ([]storedEpisodeSegment, error) {
	rows, err := db.QueryContext(ctx, `
SELECT first_seq, last_seq, first_msg_id, last_msg_id, prefix_hash, scope
FROM episodes
WHERE source_id = ? AND node_id = ? AND session_key = ?
ORDER BY first_seq ASC;`, sourceID, nodeID, sessionKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storedEpisodeSegment
	for rows.Next() {
		var seg storedEpisodeSegment
		if err := rows.Scan(&seg.FirstSeq, &seg.LastSeq, &seg.FirstMsgID, &seg.LastMsgID, &seg.PrefixHash, &seg.Scope); err != nil {
			return nil, err
		}
		out = append(out, seg)
	}
	return out, rows.Err()
}

// locateEpisodePrefixFork walks stored episode segments in ascending first_seq order
// against allMsgs, returning the longest contiguous intact Merkle prefix (0..k).
func locateEpisodePrefixFork(eps []storedEpisodeSegment, allMsgs []source.RawMessage) prefixForkResult {
	var out prefixForkResult
	if len(eps) == 0 || len(allMsgs) == 0 {
		return out
	}
	curHash := ""
	msgIdx := 0
	intactCount := 0
	intactMsgEnd := 0
	for i, ep := range eps {
		if ep.PrefixHash == "" {
			break
		}
		if i == 0 {
			preStart := msgIdx
			for msgIdx < len(allMsgs) && allMsgs[msgIdx].Seq < ep.FirstSeq {
				msgIdx++
			}
			if msgIdx > preStart {
				curHash = chainPrefixHash(curHash, allMsgs[preStart:msgIdx])
			}
		} else if msgIdx < len(allMsgs) && allMsgs[msgIdx].Seq < ep.FirstSeq {
			break
		}
		segStart := msgIdx
		for msgIdx < len(allMsgs) && allMsgs[msgIdx].Seq <= ep.LastSeq {
			msgIdx++
		}
		segMsgs := allMsgs[segStart:msgIdx]
		if len(segMsgs) == 0 || segMsgs[0].Seq != ep.FirstSeq || segMsgs[len(segMsgs)-1].Seq != ep.LastSeq {
			break
		}
		curHash = chainPrefixHash(curHash, segMsgs)
		if curHash != ep.PrefixHash {
			break
		}
		intactCount = i + 1
		intactMsgEnd = msgIdx
		out.HasIntactPrefix = true
		out.IntactLastSeq = ep.LastSeq
		out.IntactHash = curHash
		if ep.Scope != "" && ep.Scope != "workspace:general" {
			out.LastIntactScope = ep.Scope
		}
	}
	if out.HasIntactPrefix {
		out.IntactEps = eps[:intactCount]
		out.DroppedEps = eps[intactCount:]
		out.IntactMsgs = allMsgs[:intactMsgEnd]
		out.TailMsgs = allMsgs[intactMsgEnd:]
	}
	return out
}

func newPartialRewriteCleanup(cfg *config.Config, sourceID, app, personaMode string, fork prefixForkResult) *rewriteCleanup {
	intactAnchors := make(map[string]bool, len(fork.IntactMsgs))
	intactMsgIDs := make(map[int64]bool, len(fork.IntactMsgs))
	for _, m := range fork.IntactMsgs {
		if m.Anchor != "" {
			intactAnchors[m.Anchor] = true
		}
		if m.ID > 0 {
			intactMsgIDs[m.ID] = true
		}
	}
	tailAnchors := make(map[string]bool, len(fork.TailMsgs))
	tailMsgIDs := make(map[int64]bool, len(fork.TailMsgs))
	for _, m := range fork.TailMsgs {
		if m.Anchor != "" {
			tailAnchors[m.Anchor] = true
		}
		if m.ID > 0 {
			tailMsgIDs[m.ID] = true
		}
	}
	var intactCleaned []envelope.CleanedMessage
	if cfg != nil && len(fork.IntactMsgs) > 0 {
		intactCleaned = envelope.ProcessSession(fork.IntactMsgs, cfg, envelope.SessionOptions{
			SessionApp:     app,
			PersonaMode:    personaMode,
			IsContinuation: false,
		}).Messages
	}
	return &rewriteCleanup{
		full:            false,
		sourceID:        sourceID,
		intactLastSeq:   fork.IntactLastSeq,
		intactAnchors:   intactAnchors,
		intactMsgIDs:    intactMsgIDs,
		tailAnchors:     tailAnchors,
		tailMsgIDs:      tailMsgIDs,
		intactEpisodes:  fork.IntactEps,
		droppedEpisodes: fork.DroppedEps,
		intactCleaned:   intactCleaned,
	}
}

// isStaleSessionAnchor reports whether a session-scoped anchor belongs to the
// rewritten or truncated tail.
//   - For JSONL transcripts, physical #L line anchors never move across history
//     backfills while logical message IDs are renumbered by seq; compare only
//     exact physical anchors against the intact prefix set.
//   - For H8C transcripts, match current intact/tail sets and stored episode ID
//     intervals first; for cross-generation historical anchors (such as Stage 0
//     receipts bound during the quiet window before a rowid shift), verify
//     occurred_at + human_quote against the Merkle-verified intact prefix.
func (c *rewriteCleanup) isStaleSessionAnchor(anchor string, isAuthority bool, occurredAt int64, humanQuote string) bool {
	if c.sourceID == "jsonl" || strings.HasPrefix(anchor, "jsonl://") {
		return !c.intactAnchors[anchor]
	}
	if c.intactAnchors[anchor] {
		return false
	}
	if c.tailAnchors[anchor] {
		return true
	}
	id, ok := parseH8CAnchorMsgID(anchor)
	if !ok {
		return false
	}
	if c.intactMsgIDs[id] {
		return false
	}
	if c.tailMsgIDs[id] {
		return true
	}
	for _, ep := range c.droppedEpisodes {
		if id >= ep.FirstMsgID && id <= ep.LastMsgID {
			return true
		}
	}
	for _, ep := range c.intactEpisodes {
		if id >= ep.FirstMsgID && id <= ep.LastMsgID && c.hasIntactTimestamp(isAuthority, occurredAt) {
			return false
		}
	}
	return !c.matchesIntactMessage(isAuthority, occurredAt, humanQuote)
}

func (c *rewriteCleanup) hasIntactTimestamp(isAuthority bool, occurredAt int64) bool {
	if occurredAt <= 0 {
		return true
	}
	for _, cm := range c.intactCleaned {
		if isAuthority && cm.AuthorKind != envelope.AuthorHuman {
			continue
		}
		if cm.Raw.Time == occurredAt {
			return true
		}
	}
	return false
}

func (c *rewriteCleanup) matchesIntactMessage(isAuthority bool, occurredAt int64, humanQuote string) bool {
	normQuote := guard.NormalizeQuote(humanQuote)
	for _, cm := range c.intactCleaned {
		if isAuthority && cm.AuthorKind != envelope.AuthorHuman {
			continue
		}
		if occurredAt > 0 && cm.Raw.Time != occurredAt {
			continue
		}
		if normQuote != "" {
			if strings.Contains(guard.NormalizeQuote(cm.CleanText), normQuote) {
				return true
			}
			continue
		}
		if isAuthority {
			if occurredAt > 0 && utf8.RuneCountInString(strings.TrimSpace(cm.CleanText)) < 12 {
				return true
			}
			continue
		}
		if occurredAt > 0 {
			return true
		}
	}
	return false
}

func applyRewriteCleanup(ctx context.Context, tx *sql.Tx, sourceID string, ref source.SessionRef, cleanup *rewriteCleanup) error {
	if cleanup == nil {
		return nil
	}
	prefixes := episodeAnchorPrefixes(ref)
	if cleanup.full {
		if err := store.RetractUnreferencedSessionNotes(ctx, tx, prefixes, "source_rewritten"); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM episodes WHERE source_id = ? AND node_id = ? AND session_key = ?;`,
			sourceID, ref.NodeID, ref.SessionKey)
		return err
	}
	if err := retractUnreferencedTailNotes(ctx, tx, prefixes, cleanup, "source_rewritten"); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM episodes WHERE source_id = ? AND node_id = ? AND session_key = ? AND first_seq > ?;`,
		sourceID, ref.NodeID, ref.SessionKey, cleanup.intactLastSeq)
	return err
}

func commitTruncatedTailRewrite(
	ctx context.Context,
	w *store.Writer,
	sourceID string,
	ref source.SessionRef,
	cleanup *rewriteCleanup,
	lastIntactFirstSeq int64,
	newLastMsgTime int64,
	rev int64,
) (bool, error) {
	tx, err := w.DB().BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	if err := applyRewriteCleanup(ctx, tx, sourceID, ref, cleanup); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE episodes
SET last_msg_time = max(last_msg_time, ?), content_rev = ?
WHERE source_id = ? AND node_id = ? AND session_key = ? AND first_seq = ?;`,
		newLastMsgTime, rev, sourceID, ref.NodeID, ref.SessionKey, lastIntactFirstSeq); err != nil {
		return false, err
	}
	if _, err := store.BumpRev(ctx, tx); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// retractUnreferencedTailNotes retracts un-redacted notes referencing non-intact (rewritten tail)
// anchors of the session while preserving intact-prefix notes, cli:// notes, and notes cited by
// core_files, pending proposals, open threads, or active superseding notes.
func retractUnreferencedTailNotes(ctx context.Context, tx *sql.Tx, prefixes []string, cleanup *rewriteCleanup, reason string) error {
	if len(prefixes) == 0 || cleanup == nil {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `
SELECT id, occurred_at, COALESCE(human_quote, ''), anchors_json, COALESCE(authority_anchor, '')
FROM event_notes
WHERE retracted = 0 AND redacted = 0
  AND COALESCE(authority_anchor, '') NOT LIKE 'cli://%';`)
	if err != nil {
		return err
	}
	var matchedIDs []string
	matchedSet := make(map[string]bool)
	for rows.Next() {
		var id, humanQuote, anchorsStr, auth string
		var occurredAt int64
		if err := rows.Scan(&id, &occurredAt, &humanQuote, &anchorsStr, &auth); err != nil {
			rows.Close()
			return err
		}
		if strings.HasPrefix(auth, "cli://") {
			continue
		}
		var anchors []string
		_ = json.Unmarshal([]byte(anchorsStr), &anchors)
		isCLI := false
		for _, a := range anchors {
			if strings.HasPrefix(strings.TrimSpace(a), "cli://") {
				isCLI = true
				break
			}
		}
		if isCLI {
			continue
		}
		hasStaleSessionAnchor := false
		auth = strings.TrimSpace(auth)
		if anchorMatchesSessionPrefixes(auth, prefixes) {
			hasStaleSessionAnchor = cleanup.isStaleSessionAnchor(auth, true, occurredAt, humanQuote)
		} else {
			for _, a := range anchors {
				a = strings.TrimSpace(a)
				if anchorMatchesSessionPrefixes(a, prefixes) && cleanup.isStaleSessionAnchor(a, false, occurredAt, humanQuote) {
					hasStaleSessionAnchor = true
					break
				}
			}
		}
		if hasStaleSessionAnchor {
			matchedIDs = append(matchedIDs, id)
			matchedSet[id] = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(matchedIDs) == 0 {
		return nil
	}

	extRefTexts := make([]string, 0, 16)
	for _, q := range []string{
		`SELECT content FROM core_files`,
		`SELECT anchors_json FROM threads WHERE status = 'open'`,
		`SELECT anchors_json FROM proposals WHERE status = 'pending'`,
	} {
		r, qerr := tx.QueryContext(ctx, q)
		if qerr != nil {
			return qerr
		}
		for r.Next() {
			var s string
			if serr := r.Scan(&s); serr != nil {
				r.Close()
				return serr
			}
			extRefTexts = append(extRefTexts, s)
		}
		r.Close()
		if rerr := r.Err(); rerr != nil {
			return rerr
		}
	}

	protected := make(map[string]bool)
	for _, id := range matchedIDs {
		ref := "note://" + id
		for _, txt := range extRefTexts {
			if strings.Contains(txt, ref) {
				protected[id] = true
				break
			}
		}
	}

	supersededBy := make(map[string][]string)
	sRows, err := tx.QueryContext(ctx, `
SELECT id, supersedes_id
FROM event_notes
WHERE supersedes_id IS NOT NULL AND retracted = 0 AND redacted = 0;`)
	if err != nil {
		return err
	}
	for sRows.Next() {
		var citingID, targetID string
		if err := sRows.Scan(&citingID, &targetID); err != nil {
			sRows.Close()
			return err
		}
		supersededBy[targetID] = append(supersededBy[targetID], citingID)
	}
	sRows.Close()
	if err := sRows.Err(); err != nil {
		return err
	}

	for changed := true; changed; {
		changed = false
		for _, id := range matchedIDs {
			if protected[id] {
				continue
			}
			for _, citingID := range supersededBy[id] {
				if !matchedSet[citingID] || protected[citingID] {
					protected[id] = true
					changed = true
					break
				}
			}
		}
	}

	for _, id := range matchedIDs {
		if protected[id] {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
UPDATE event_notes
SET retracted = 1, retracted_reason = ?
WHERE id = ? AND redacted = 0;`, reason, id); err != nil {
			return err
		}
	}
	return nil
}

func anchorMatchesSessionPrefixes(anchor string, prefixes []string) bool {
	if anchor == "" {
		return false
	}
	for _, p := range prefixes {
		if anchor == p {
			return true
		}
		if strings.HasPrefix(anchor, p) {
			rest := anchor[len(p):]
			if rest == "" || rest[0] == '#' || rest[0] == '@' {
				return true
			}
		}
	}
	return false
}

func parseH8CAnchorMsgID(anchor string) (int64, bool) {
	if !strings.HasPrefix(anchor, "h8c://") {
		return 0, false
	}
	if idx := strings.LastIndex(anchor, "#id"); idx >= 0 {
		if id, err := strconv.ParseInt(anchor[idx+3:], 10, 64); err == nil && id > 0 {
			return id, true
		}
	}
	return 0, false
}

type rowQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func loadSessionBinding(ctx context.Context, db rowQuerier, nodeID, sessionKey string) (sessionBindingRow, bool, error) {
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
