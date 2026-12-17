package compile

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/envelope"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/source"
	"github.com/Hebi8/hebi8-spine/internal/store"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

const (
	mcpBackbindTimeoutMs       = 6 * 3600 * 1000      // 6 hours from Hub inbox received_at (doc 02 §IV.3)
	mcpTurnSkewToleranceMs     = 2 * 60 * 1000        // 2 minutes write-skew tolerance
	mcpStalePrimaryRescueLagMs = 2 * 60 * 1000        // 2 minutes stale primary / inbox lag before quoted rescue scan
	mcpRescueMinQuoteRunes     = 8                    // minimum normalized quote runes for cross-candidate substring rescue on >=12-rune turns
	mcpCandidateLookbackMs     = 6 * 3600 * 1000      // 6 hours candidate scan window
	mcpCandidateHumanMaxAgeMs  = 2 * 3600 * 1000      // 2 hours max age of human turn in cross-candidate search
	mcpBindingLookbackMs       = 7 * 24 * 3600 * 1000 // 7 days session_bindings candidate lookback
	mcpBindingQueryLimit       = 64
)

type stage0Stats struct {
	Applied    int
	Rejected   int
	Deferred   int
	Rebound    int
	Backbound  int
	Expired    bool
	StateDirty bool
}

type sessionLoadResult struct {
	batch          source.MessageBatch
	cleaned        []envelope.CleanedMessage
	extractedScope string
	skipQuiet      bool
	err            error
}

// runStage0 consumes inbox/*.json and local outbox.jsonl in deterministic (CreatedAt, OpID) order,
// handles late session_bind corrections and MCP @t 6-hour deferred human authority back-binding,
// and runs ExpireDynamicTables. Must be called while holding compile.lock via w.
func runStage0(
	ctx context.Context,
	w *store.Writer,
	paths config.Paths,
	cfg *config.Config,
	reader source.Reader,
	nowMs int64,
	dryRun bool,
) (stage0Stats, error) {
	var st stage0Stats

	// 1. Collect inbox/*.json + local outbox.jsonl ops (dedup by op_id, preserve inbox received_at).
	inboxItems, err := outbox.ReadInbox(paths.InboxDir())
	if err != nil {
		return st, fmt.Errorf("read inbox: %w", err)
	}
	byOpID := make(map[string]outbox.InboxItem, len(inboxItems))
	inInbox := make(map[string]bool, len(inboxItems))
	for _, it := range inboxItems {
		if it.Op.OpID == "" {
			continue
		}
		if it.ReceivedAt <= 0 {
			it.ReceivedAt = nowMs
		}
		byOpID[it.Op.OpID] = it
		inInbox[it.Op.OpID] = true
	}

	localOps, err := outbox.ReadAll(paths.OutboxFile())
	if err != nil {
		return st, fmt.Errorf("read local outbox: %w", err)
	}
	for _, op := range localOps {
		if op.OpID == "" {
			continue
		}
		if _, exists := byOpID[op.OpID]; exists {
			continue
		}
		byOpID[op.OpID] = outbox.InboxItem{
			ReceivedAt: nowMs,
			Op:         op,
		}
	}

	items := make([]outbox.InboxItem, 0, len(byOpID))
	for _, it := range byOpID {
		items = append(items, it)
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].Op.CreatedAt != items[j].Op.CreatedAt {
			return items[i].Op.CreatedAt < items[j].Op.CreatedAt
		}
		return items[i].Op.OpID < items[j].Op.OpID
	})

	if dryRun {
		// Inspect without mutating DB or files.
		processed, err := w.ReadProcessedOps(ctx)
		if err != nil {
			return st, err
		}
		for _, it := range items {
			if _, done := processed[it.Op.OpID]; done {
				continue
			}
			if isDeferredMCPKind(it.Op) {
				st.Deferred++
			} else {
				st.Applied++
			}
		}
		return st, nil
	}

	tx, err := w.DB().BeginTx(ctx, nil)
	if err != nil {
		return st, err
	}
	defer tx.Rollback()

	var inboxToRemove []string
	var localMCPToPersist []outbox.InboxItem

	// Cache loaded transcripts and candidate scans within a single Stage 0 pass to avoid redundant socket reads.
	sessionCache := make(map[string]sessionLoadResult)
	loadSession := func(nodeID, nodeName, sessionKey, locator string) sessionLoadResult {
		cacheKey := nodeID + "\x00" + nodeName + "\x00" + sessionKey + "\x00" + locator
		if cached, ok := sessionCache[cacheKey]; ok {
			return cached
		}
		if reader == nil || sessionKey == "" {
			return sessionLoadResult{err: source.ErrSessionUnavailable}
		}
		batch, lerr := reader.LoadMessages(ctx, source.SessionRef{
			SourceID:   reader.SourceID(),
			NodeID:     nodeID,
			NodeName:   nodeName,
			SessionKey: sessionKey,
			Locator:    locator,
		}, 0, 0)
		var loaded sessionLoadResult
		if lerr == nil {
			app := ""
			if batch.Session != nil {
				app = batch.Session.App
			}
			envRes := envelope.ProcessSession(batch.Messages, cfg, envelope.SessionOptions{
				SessionApp: app,
			})
			loaded = sessionLoadResult{
				batch:          batch,
				cleaned:        envRes.Messages,
				extractedScope: strings.TrimSpace(envRes.ExtractedScope),
				skipQuiet:      envRes.SkipQuiet,
			}
		} else {
			loaded = sessionLoadResult{batch: batch, err: lerr}
		}
		sessionCache[cacheKey] = loaded
		return loaded
	}

	var (
		scanLoaded     bool
		scanFailed     bool
		scannedSince   int64
		scanCandidates []source.SessionCandidate
	)
	getScannedCandidates := func(sinceMs int64) []source.SessionCandidate {
		if reader == nil || scanFailed {
			return nil
		}
		if !scanLoaded || sinceMs < scannedSince {
			cands, serr := reader.ScanCandidates(ctx, sinceMs)
			if serr != nil {
				scanFailed = true
				return nil
			}
			scanLoaded = true
			scannedSince = sinceMs
			scanCandidates = cands
		}
		return scanCandidates
	}

	for _, it := range items {
		op := it.Op
		if op.OpID == "" {
			continue
		}

		// Idempotent skip for ops already recorded in processed_ops.
		var existingStatus string
		err := tx.QueryRowContext(ctx, `SELECT status FROM processed_ops WHERE op_id = ?`, op.OpID).Scan(&existingStatus)
		if err == nil {
			if inInbox[op.OpID] {
				inboxToRemove = append(inboxToRemove, op.OpID)
			}
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return st, err
		}

		rescuedFromDefer := false
		// Handle MCP deferred authority back-binding ops (rule | note | retract | proposal).
		if isDeferredMCPKind(op) {
			nodeID, nodeName, sessionKey := extractSessionFromMCPOp(op)
			isPlaceholder := sessionKey == "" || sessionKey == "mcp:default"

			if !isPlaceholder && isSessionTombstonedTx(ctx, tx, nodeID, nodeName, sessionKey) {
				if err := store.RecordProcessedOp(ctx, tx, op.OpID, op.Kind, "rejected", "missing_human_authority", nowMs); err != nil {
					return st, err
				}
				appendCompileLog(paths, nowMs, "mcp_op_rejected", map[string]any{
					"op_id":  op.OpID,
					"kind":   op.Kind,
					"reason": "missing_human_authority",
				})
				if inInbox[op.OpID] {
					inboxToRemove = append(inboxToRemove, op.OpID)
				}
				st.Rejected++
				st.StateDirty = true
				continue
			}

			var (
				decision      backbindDecision
				rewrittenOp   outbox.Op
				primaryLoaded sessionLoadResult
			)
			if !isPlaceholder {
				primaryLoaded = loadSession(nodeID, nodeName, sessionKey, "")
				if primaryLoaded.err == nil && primaryLoaded.skipQuiet {
					decision = backbindRejectMissingAuthority
				} else {
					decision, rewrittenOp = tryBackbindMCPOpWindow(op, it.ReceivedAt, nowMs, cfg, primaryLoaded.batch, primaryLoaded.cleaned, primaryLoaded.err, 0, sessionKey, false)
				}
			}

			// Fast rescue check: if a non-placeholder primary session deferred a quoted write because
			// the primary session is already stale (>2m behind op.CreatedAt, e.g. inherited yesterday daemon ID)
			// or has waited >=2m in inbox with a substantive (>=8 normalized rune) quote, allow a provisional
			// unique cross-candidate rescue scan without ever prematurely rejecting the deferred op.
			allowQuotedDeferRescue := false
			if !isPlaceholder && decision == backbindDefer {
				quoteRunes := normalizedOpQuoteRunes(op)
				primaryStale := primaryLoaded.err == nil && maxSessionActivityMs(primaryLoaded) < op.CreatedAt-mcpStalePrimaryRescueLagMs
				waitedInInbox := nowMs-it.ReceivedAt >= mcpStalePrimaryRescueLagMs && quoteRunes >= mcpRescueMinQuoteRunes
				allowQuotedDeferRescue = quoteRunes > 0 && (primaryStale || waitedInInbox)
			}

			if isPlaceholder || decision == backbindRejectMissingAuthority || allowQuotedDeferRescue {
				primaryDecision := decision
				cands, cerr := collectMCPSessionCandidates(ctx, tx, cfg, getScannedCandidates, nodeID, nodeName, sessionKey, isPlaceholder, op.CreatedAt)
				if cerr != nil {
					return st, cerr
				}

				minHumanTimeMs := op.CreatedAt - mcpCandidateHumanMaxAgeMs
				type candMatch struct {
					cand      mcpSessionCandidate
					loaded    sessionLoadResult
					rewritten outbox.Op
				}
				var matches []candMatch
				for _, cand := range cands {
					loaded := loadSession(cand.NodeID, cand.NodeName, cand.SessionKey, cand.Locator)
					if loaded.err == nil && loaded.skipQuiet {
						continue
					}
					cDec, cRewritten := tryBackbindMCPOpWindow(op, it.ReceivedAt, nowMs, cfg, loaded.batch, loaded.cleaned, loaded.err, minHumanTimeMs, cand.SessionKey, true)
					if cDec == backbindReady {
						matches = append(matches, candMatch{
							cand:      cand,
							loaded:    loaded,
							rewritten: cRewritten,
						})
						if len(matches) > 1 {
							break
						}
					}
				}

				switch {
				case len(matches) == 1:
					reconciledOp, rerr := reconcileCrossCandidateNoteScopeTx(ctx, tx, cfg, matches[0].rewritten, nodeID, nodeName, sessionKey, isPlaceholder, matches[0].cand, matches[0].loaded)
					if rerr != nil {
						return st, rerr
					}
					decision = backbindReady
					rewrittenOp = reconciledOp
					if !isPlaceholder && primaryDecision == backbindDefer {
						rescuedFromDefer = true
					}
				case len(matches) > 1:
					if primaryDecision == backbindDefer && !isPlaceholder {
						decision = backbindDefer
					} else {
						decision = backbindRejectAmbiguousAuthority
					}
				default:
					if isPlaceholder {
						if nowMs-it.ReceivedAt > mcpBackbindTimeoutMs {
							decision = backbindRejectMissingAuthority
						} else {
							decision = backbindDefer
						}
					} else {
						decision = primaryDecision
					}
				}
			}

			switch decision {
			case backbindDefer:
				st.Deferred++
				if !inInbox[op.OpID] {
					localMCPToPersist = append(localMCPToPersist, it)
				}
				continue

			case backbindRejectMissingAuthority, backbindRejectAmbiguousAuthority:
				reason := "missing_human_authority"
				if decision == backbindRejectAmbiguousAuthority {
					reason = "ambiguous_session_authority"
				}
				if err := store.RecordProcessedOp(ctx, tx, op.OpID, op.Kind, "rejected", reason, nowMs); err != nil {
					return st, err
				}
				appendCompileLog(paths, nowMs, "mcp_op_rejected", map[string]any{
					"op_id":  op.OpID,
					"kind":   op.Kind,
					"reason": reason,
				})
				if inInbox[op.OpID] {
					inboxToRemove = append(inboxToRemove, op.OpID)
				}
				st.Rejected++
				st.StateDirty = true
				continue

			case backbindReady:
				op = rewrittenOp
			}
		}

		// Execute ready op inside savepoint so rejection records processed_ops(rejected) cleanly.
		if _, err := tx.ExecContext(ctx, `SAVEPOINT stage0_op;`); err != nil {
			return st, err
		}

		rebound := false
		var applyErr error
		if op.Kind == outbox.KindSessionBind {
			rebound, applyErr = store.ApplySessionBindWithLateCorrection(ctx, tx, cfg, op, nowMs)
		} else {
			applyErr = store.ApplySingleOp(ctx, tx, cfg, op, nowMs)
		}

		if applyErr != nil {
			if _, rbErr := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT stage0_op; RELEASE SAVEPOINT stage0_op;`); rbErr != nil {
				return st, rbErr
			}
			// A provisional rescue from a still-deferred primary session must NEVER permanently
			// reject the operation (e.g. if an older candidate hit stale_decided_at); fall back
			// to waiting for the real primary transcript.
			if rescuedFromDefer {
				st.Deferred++
				if !inInbox[it.Op.OpID] {
					localMCPToPersist = append(localMCPToPersist, it)
				}
				continue
			}
			if recErr := store.RecordProcessedOp(ctx, tx, op.OpID, op.Kind, "rejected", applyErr.Error(), nowMs); recErr != nil {
				return st, recErr
			}
			appendCompileLog(paths, nowMs, "stage0_op_rejected", map[string]any{
				"op_id":  op.OpID,
				"kind":   op.Kind,
				"reason": applyErr.Error(),
			})
			if inInbox[op.OpID] {
				inboxToRemove = append(inboxToRemove, op.OpID)
			}
			st.Rejected++
			st.StateDirty = true
			continue
		}

		if _, err := tx.ExecContext(ctx, `RELEASE SAVEPOINT stage0_op;`); err != nil {
			return st, err
		}
		if err := store.RecordProcessedOp(ctx, tx, op.OpID, op.Kind, "applied", "", nowMs); err != nil {
			return st, err
		}
		if inInbox[op.OpID] {
			inboxToRemove = append(inboxToRemove, op.OpID)
		}
		st.Applied++
		if isDeferredMCPKind(it.Op) {
			st.Backbound++
		}
		if rebound {
			st.Rebound++
		}
		st.StateDirty = true
	}

	expired, err := store.ExpireDynamicTables(ctx, tx, cfg, nowMs)
	if err != nil {
		return st, err
	}
	st.Expired = expired
	if expired {
		st.StateDirty = true
	}

	if st.StateDirty {
		if _, err := store.BumpRev(ctx, tx); err != nil {
			return st, err
		}
	}

	if err := tx.Commit(); err != nil {
		return st, err
	}

	// Post-commit inbox housekeeping.
	for _, opID := range inboxToRemove {
		_ = outbox.RemoveInboxOp(paths.InboxDir(), opID)
	}
	for _, it := range localMCPToPersist {
		_, _ = outbox.WriteInboxOp(paths.InboxDir(), it.Op, it.ReceivedAt)
	}

	return st, nil
}

func normalizedOpQuoteRunes(op outbox.Op) int {
	quote := strings.TrimSpace(op.HumanQuote)
	if quote == "" && op.Kind == outbox.KindNote {
		var p outbox.NotePayload
		if json.Unmarshal(op.Payload, &p) == nil {
			quote = strings.TrimSpace(p.HumanQuote)
		}
	}
	if quote == "" {
		return 0
	}
	return utf8.RuneCountInString(guard.NormalizeQuote(quote))
}

func maxSessionActivityMs(loaded sessionLoadResult) int64 {
	var maxTS int64
	if loaded.batch.Session != nil && loaded.batch.Session.UpdatedAtMs > maxTS {
		maxTS = loaded.batch.Session.UpdatedAtMs
	}
	for _, cm := range loaded.cleaned {
		if cm.Raw.Time > maxTS {
			maxTS = cm.Raw.Time
		}
	}
	return maxTS
}

func lookupBoundSessionScopeDomainTx(ctx context.Context, tx *sql.Tx, nodeID, nodeName, sessionKey string) (string, string, error) {
	if sessionKey == "" || sessionKey == "mcp:default" {
		return "", "", nil
	}
	var scope, domain string
	var err error
	if nodeID != "" {
		err = tx.QueryRowContext(ctx, `SELECT scope, domain FROM session_bindings WHERE node_id = ? AND session_key = ? ORDER BY bound_at DESC LIMIT 1`, nodeID, sessionKey).Scan(&scope, &domain)
	} else if nodeName != "" {
		err = tx.QueryRowContext(ctx, `SELECT scope, domain FROM session_bindings WHERE node_name = ? AND session_key = ? ORDER BY bound_at DESC LIMIT 1`, nodeName, sessionKey).Scan(&scope, &domain)
	} else {
		return "", "", nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	return strings.TrimSpace(scope), strings.TrimSpace(domain), nil
}

// reconcileCrossCandidateNoteScopeTx independently reconciles inferred NotePayload.Scope and
// NotePayload.Domain when cross-candidate back-binding attaches an MCP note to matched:
//   - Legacy or fully explicit notes (!ScopeInferred && !DomainInferred) are preserved untouched.
//   - An explicit domain (!DomainInferred, e.g. domain="life") is never overwritten, and an
//     inferred scope will not move into a repository scope where that explicit domain is hidden.
//   - An inferred domain (DomainInferred) adopts matched's bound domain whenever newScope agrees
//     with matched's effective scope (even when Scope itself was explicitly provided or non-general).
func reconcileCrossCandidateNoteScopeTx(
	ctx context.Context,
	tx *sql.Tx,
	cfg *config.Config,
	op outbox.Op,
	origNodeID string,
	origNodeName string,
	origSessionKey string,
	isPlaceholder bool,
	matched mcpSessionCandidate,
	matchedLoaded sessionLoadResult,
) (outbox.Op, error) {
	if op.Kind != outbox.KindNote {
		return op, nil
	}
	if !isPlaceholder && matched.SessionKey == origSessionKey {
		return op, nil
	}
	var p outbox.NotePayload
	if err := json.Unmarshal(op.Payload, &p); err != nil {
		return op, nil
	}
	if !p.ScopeInferred && !p.DomainInferred {
		return op, nil
	}

	targetScope, targetDomain, err := lookupBoundSessionScopeDomainTx(ctx, tx, matched.NodeID, matched.NodeName, matched.SessionKey)
	if err != nil {
		return op, err
	}
	if targetScope == "" {
		projPath := strings.TrimSpace(matched.ProjectPath)
		if projPath == "" && matchedLoaded.batch.Session != nil {
			projPath = strings.TrimSpace(matchedLoaded.batch.Session.ProjectPath)
		}
		if projPath != "" {
			targetScope = spine.ResolveScopeWithEnv(cfg, projPath, "", "", "", func(string) string { return "" }).Scope
		}
		if (targetScope == "" || targetScope == "workspace:general") && matchedLoaded.extractedScope != "" {
			targetScope = matchedLoaded.extractedScope
		}
	}

	curScope := strings.TrimSpace(p.Scope)
	newScope := curScope
	if newScope == "" {
		newScope = "workspace:general"
	}

	if p.ScopeInferred {
		candScope := ""
		switch {
		case isPlaceholder || curScope == "" || curScope == "workspace:general":
			if targetScope != "" {
				candScope = targetScope
			} else {
				candScope = newScope
			}
		default:
			origScope, _, oerr := lookupBoundSessionScopeDomainTx(ctx, tx, origNodeID, origNodeName, origSessionKey)
			if oerr != nil {
				return op, oerr
			}
			if origScope != "" && curScope == origScope {
				if targetScope == "" {
					candScope = "workspace:general"
				} else {
					candScope = targetScope
				}
			}
		}
		if candScope != "" {
			// If the caller explicitly chose a domain (e.g. domain="life"), never move an inferred
			// scope into a repository scope where that explicit domain is hidden/incompatible.
			if !p.DomainInferred && cfg != nil && p.Domain != "" && !cfg.IsDomainVisible(candScope, p.Domain) {
				// Retain current compatible scope.
			} else {
				newScope = candScope
			}
		}
	}

	newDomain := p.Domain
	if p.DomainInferred && cfg != nil {
		effectiveTargetScope := targetScope
		if effectiveTargetScope == "" {
			effectiveTargetScope = "workspace:general"
		}
		if targetDomain != "" && newScope == effectiveTargetScope && cfg.HasDomain(targetDomain) && cfg.IsDomainVisible(newScope, targetDomain) {
			newDomain = targetDomain
		} else if newScope != curScope {
			oldDefaultDom, oldErr := cfg.ResolveDomain(curScope, "")
			if p.Domain == "" || !cfg.IsDomainVisible(newScope, p.Domain) || (oldErr == nil && p.Domain == oldDefaultDom) {
				if dom, derr := cfg.ResolveDomain(newScope, ""); derr == nil && dom != "" {
					newDomain = dom
				}
			}
		}
	}

	if newScope == p.Scope && newDomain == p.Domain {
		return op, nil
	}

	p.Scope = newScope
	p.Domain = newDomain
	b, err := outbox.MarshalPayload(p)
	if err != nil {
		return op, err
	}
	out := op
	out.Payload = b
	return out, nil
}

func isDeferredMCPKind(op outbox.Op) bool {
	if op.Origin != outbox.OriginMCP {
		return false
	}
	switch op.Kind {
	case outbox.KindRule, outbox.KindNote, outbox.KindRetract, outbox.KindProposal:
		return true
	default:
		return false
	}
}

type backbindDecision int

const (
	backbindDefer backbindDecision = iota
	backbindReady
	backbindRejectMissingAuthority
	backbindRejectAmbiguousAuthority
)

type mcpSessionCandidate struct {
	NodeID      string
	NodeName    string
	SessionKey  string
	Locator     string
	ProjectPath string
}

func collectMCPSessionCandidates(
	ctx context.Context,
	tx *sql.Tx,
	cfg *config.Config,
	getScannedCandidates func(sinceMs int64) []source.SessionCandidate,
	nodeID string,
	nodeName string,
	primarySessionKey string,
	isPlaceholder bool,
	opCreatedAt int64,
) ([]mcpSessionCandidate, error) {
	if nodeID == "" && nodeName == "" {
		return nil, nil
	}

	excludedSessions := make(map[string]bool)
	var cands []mcpSessionCandidate
	idxByKey := make(map[string]int)

	addOrMerge := func(c mcpSessionCandidate) {
		c.NodeID = strings.TrimSpace(c.NodeID)
		c.NodeName = strings.TrimSpace(c.NodeName)
		c.SessionKey = strings.TrimSpace(c.SessionKey)
		c.Locator = strings.TrimSpace(c.Locator)
		c.ProjectPath = strings.TrimSpace(c.ProjectPath)
		if c.SessionKey == "" || c.SessionKey == "mcp:default" {
			return
		}
		if excludedSessions[c.SessionKey] {
			return
		}
		if !isPlaceholder && c.SessionKey == primarySessionKey {
			return
		}
		if c.NodeID == "" {
			c.NodeID = nodeID
		}
		if c.NodeName == "" {
			c.NodeName = nodeName
		}
		if idx, exists := idxByKey[c.SessionKey]; exists {
			if cands[idx].NodeID == "" {
				cands[idx].NodeID = c.NodeID
			}
			if cands[idx].NodeName == "" {
				cands[idx].NodeName = c.NodeName
			}
			if cands[idx].Locator == "" {
				cands[idx].Locator = c.Locator
			}
			if cands[idx].ProjectPath == "" {
				cands[idx].ProjectPath = c.ProjectPath
			}
			return
		}
		idxByKey[c.SessionKey] = len(cands)
		cands = append(cands, c)
	}

	// (a) Query session_bindings for this node: record all persona_mode IN ('off', 'worker')
	// sessions first so neither privacy-off sessions nor subagent workers can be matched from
	// session_bindings or ScanCandidates.
	var (
		exclRows *sql.Rows
		bindRows *sql.Rows
		err      error
	)
	if nodeID != "" {
		exclRows, err = tx.QueryContext(ctx, `SELECT session_key FROM session_bindings WHERE node_id = ? AND persona_mode IN ('off', 'worker')`, nodeID)
	} else {
		exclRows, err = tx.QueryContext(ctx, `SELECT session_key FROM session_bindings WHERE node_name = ? AND persona_mode IN ('off', 'worker')`, nodeName)
	}
	if err != nil {
		return nil, err
	}
	for exclRows.Next() {
		var sk string
		if err := exclRows.Scan(&sk); err != nil {
			exclRows.Close()
			return nil, err
		}
		if sk = strings.TrimSpace(sk); sk != "" {
			excludedSessions[sk] = true
		}
	}
	if err := exclRows.Err(); err != nil {
		exclRows.Close()
		return nil, err
	}
	exclRows.Close()

	if nodeID != "" {
		bindRows, err = tx.QueryContext(ctx, `
SELECT node_id, node_name, session_key, persona_mode, bound_at
FROM session_bindings
WHERE node_id = ?
ORDER BY bound_at DESC
LIMIT ?;`, nodeID, mcpBindingQueryLimit)
	} else {
		bindRows, err = tx.QueryContext(ctx, `
SELECT node_id, node_name, session_key, persona_mode, bound_at
FROM session_bindings
WHERE node_name = ?
ORDER BY bound_at DESC
LIMIT ?;`, nodeName, mcpBindingQueryLimit)
	}
	if err != nil {
		return nil, err
	}
	minBindAt := opCreatedAt - mcpBindingLookbackMs
	for bindRows.Next() {
		var bNodeID, bNodeName, sk, mode string
		var boundAt int64
		if err := bindRows.Scan(&bNodeID, &bNodeName, &sk, &mode, &boundAt); err != nil {
			bindRows.Close()
			return nil, err
		}
		normMode := strings.ToLower(strings.TrimSpace(mode))
		if normMode == "off" || normMode == "worker" {
			if sk = strings.TrimSpace(sk); sk != "" {
				excludedSessions[sk] = true
			}
			continue
		}
		if boundAt >= minBindAt {
			addOrMerge(mcpSessionCandidate{
				NodeID:     bNodeID,
				NodeName:   bNodeName,
				SessionKey: sk,
			})
		}
	}
	if err := bindRows.Err(); err != nil {
		bindRows.Close()
		return nil, err
	}
	bindRows.Close()

	// (b) Include recent same-node non-spawned candidates from source.Reader.ScanCandidates.
	// Check node identity before Spawned so any same-node spawned subagent is recorded into
	// excludedSessions even if it was already added from session_bindings in step (a).
	opSince := max(int64(0), opCreatedAt-mcpCandidateLookbackMs)
	maxCreatedAt := opCreatedAt + mcpTurnSkewToleranceMs
	for _, sc := range getScannedCandidates(opSince) {
		if nodeID != "" && sc.Ref.NodeID != "" {
			if sc.Ref.NodeID != nodeID {
				continue
			}
		} else {
			if nodeName == "" || sc.Ref.NodeName != nodeName {
				continue
			}
		}
		if sc.Spawned || isIgnoredApp(cfg, sc.App) {
			if sk := strings.TrimSpace(sc.Ref.SessionKey); sk != "" {
				excludedSessions[sk] = true
			}
			continue
		}
		if opSince > 0 && sc.UpdatedAtMs < opSince {
			continue
		}
		if sc.CreatedAtMs > 0 && sc.CreatedAtMs > maxCreatedAt {
			continue
		}
		addOrMerge(mcpSessionCandidate{
			NodeID:      sc.Ref.NodeID,
			NodeName:    sc.Ref.NodeName,
			SessionKey:  sc.Ref.SessionKey,
			Locator:     sc.Ref.Locator,
			ProjectPath: sc.ProjectPath,
		})
	}

	// Exclude any off/worker/spawned or tombstoned (explicitly forgotten) sessions.
	filtered := make([]mcpSessionCandidate, 0, len(cands))
	for _, c := range cands {
		if excludedSessions[c.SessionKey] {
			continue
		}
		if isSessionTombstonedTx(ctx, tx, c.NodeID, c.NodeName, c.SessionKey, nodeName) {
			continue
		}
		filtered = append(filtered, c)
	}
	return filtered, nil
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

func extractSessionFromMCPOp(op outbox.Op) (nodeID, nodeName, sessionKey string) {
	nodeID = strings.TrimSpace(op.NodeID)
	sessionKey = strings.TrimSpace(op.SessionKey)

	// Extract fallback nodeName / sessionKey from @t anchor inside payload.
	var anchor string
	switch op.Kind {
	case outbox.KindRule:
		var p outbox.RulePayload
		if json.Unmarshal(op.Payload, &p) == nil {
			anchor = p.AuthorityAnchor
		}
	case outbox.KindNote:
		var p outbox.NotePayload
		if json.Unmarshal(op.Payload, &p) == nil {
			anchor = p.AuthorityAnchor
			if anchor == "" && len(p.Anchors) > 0 {
				anchor = p.Anchors[0]
			}
		}
	case outbox.KindRetract:
		var p outbox.RetractPayload
		if json.Unmarshal(op.Payload, &p) == nil {
			anchor = p.AuthorityAnchor
		}
	case outbox.KindProposal:
		var p outbox.ProposalPayload
		if json.Unmarshal(op.Payload, &p) == nil {
			anchor = p.ResolutionAnchor
		}
	}

	parsedNode, parsedKey := parseH8CAnchorNodeAndSession(anchor)
	if parsedNode != "" {
		nodeName = parsedNode
	}
	if sessionKey == "" && parsedKey != "" {
		sessionKey = parsedKey
	}
	return nodeID, nodeName, sessionKey
}

func tryBackbindMCPOp(
	op outbox.Op,
	receivedAtMs int64,
	nowMs int64,
	cfg *config.Config,
	batch source.MessageBatch,
	cleaned []envelope.CleanedMessage,
	loadErr error,
) (backbindDecision, outbox.Op) {
	return tryBackbindMCPOpWindow(op, receivedAtMs, nowMs, cfg, batch, cleaned, loadErr, 0, "", false)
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

func tryBackbindMCPOpWindow(
	op outbox.Op,
	receivedAtMs int64,
	nowMs int64,
	cfg *config.Config,
	batch source.MessageBatch,
	cleaned []envelope.CleanedMessage,
	loadErr error,
	minHumanTimeMs int64,
	matchedSessionKey string,
	crossCandidate bool,
) (backbindDecision, outbox.Op) {
	timedOut := nowMs-receivedAtMs > mcpBackbindTimeoutMs

	if loadErr != nil {
		if timedOut {
			return backbindRejectMissingAuthority, op
		}
		return backbindDefer, op
	}

	// Extract target identifiers and quote from op payload.
	var targets []string
	quote := strings.TrimSpace(op.HumanQuote)
	isNonDecidedNote := false

	switch op.Kind {
	case outbox.KindRule:
		var p outbox.RulePayload
		if json.Unmarshal(op.Payload, &p) == nil {
			targets = appendNonEmpty(targets, p.SlotKey, p.Statement)
		}
	case outbox.KindNote:
		var p outbox.NotePayload
		if json.Unmarshal(op.Payload, &p) == nil {
			if quote == "" {
				quote = strings.TrimSpace(p.HumanQuote)
			}
			isNonDecidedNote = p.StatusTag != "" && p.StatusTag != "decided"
			targets = appendNonEmpty(targets, p.Title, p.Decision, p.SupersedesID)
		}
	case outbox.KindRetract:
		var p outbox.RetractPayload
		if json.Unmarshal(op.Payload, &p) == nil {
			targets = appendNonEmpty(targets, p.TargetID, strings.TrimPrefix(p.TargetID, "slot:"))
		}
	case outbox.KindProposal:
		var p outbox.ProposalPayload
		if json.Unmarshal(op.Payload, &p) == nil {
			targets = appendNonEmpty(targets, p.TargetID)
		}
	}

	// Find max message timestamp in transcript to determine if transcript has already covered op.CreatedAt.
	var maxMsgTime int64
	for _, cm := range cleaned {
		if cm.Raw.Time > maxMsgTime {
			maxMsgTime = cm.Raw.Time
		}
	}

	// Find nearest human turn at or before op.CreatedAt + 2m (checking contiguous trailing human messages).
	maxAllowedTime := op.CreatedAt + mcpTurnSkewToleranceMs
	matchedHumanIdx := -1
	var matchedPrevAsst *envelope.CleanedMessage
	matchedShort := false

	// Walk backward to locate the last human turn <= maxAllowedTime (and any consecutive human turns in the same burst).
	foundAnyHuman := false
	for i := len(cleaned) - 1; i >= 0; i-- {
		cm := cleaned[i]
		if cm.Raw.Time > 0 && cm.Raw.Time > maxAllowedTime {
			continue
		}
		if cm.AuthorKind == envelope.AuthorAssistant {
			if foundAnyHuman {
				break // Stop before earlier turns
			}
			continue
		}
		if cm.AuthorKind != envelope.AuthorHuman {
			continue
		}
		foundAnyHuman = true
		if minHumanTimeMs > 0 && cm.Raw.Time > 0 && cm.Raw.Time < minHumanTimeMs {
			continue
		}
		cleanText := strings.TrimSpace(cm.CleanText)
		if cleanText == "" {
			continue
		}

		// Find immediately preceding assistant message before index i.
		var prevAsst *envelope.CleanedMessage
		for j := i - 1; j >= 0; j-- {
			if cleaned[j].AuthorKind == envelope.AuthorAssistant {
				p := cleaned[j]
				prevAsst = &p
				break
			}
		}

		cleanRunes := utf8.RuneCountInString(cleanText)
		authorized := false
		if cleanRunes >= 12 {
			// For >= 12 runes, rule|retract|proposal|note(decided) strictly require non-empty
			// boundary-aware human_quote matching normalized clean_human_text (doc 02 §IV.3).
			// In cross-candidate search, substring matches on >=12-rune turns require a substantive
			// quote (>= 8 non-whitespace normalized runes) so generic short words ("OK", "approve",
			// "同意") can never hijack a long unrelated or dissenting turn.
			if quote != "" {
				normQuote := guard.NormalizeQuote(quote)
				boundText := guard.NormalizeQuoteBoundary(cleanText)
				boundQuote := guard.NormalizeQuoteBoundary(quote)
				if normQuote != "" && containsQuoteBoundaryAware(boundText, boundQuote) {
					if !crossCandidate || utf8.RuneCountInString(normQuote) >= mcpRescueMinQuoteRunes {
						authorized = true
					}
				}
			} else if isNonDecidedNote && !crossCandidate {
				authorized = true
			}
		} else {
			// Ultra-short (< 12 runes):
			// - If an explicit human_quote is present, require punctuation-stripped whole-reply
			//   equality so a dissenting turn (e.g. "不同意，别记") can never match a substring quote
			//   like "同意", while still tolerating trailing punctuation ("同意！" == "同意").
			// - In cross-candidate search, empty-quote short confirmations are disallowed (both a
			//   matching non-empty human_quote and preceding assistant target mention are required).
			// - On an explicitly known primary session with empty quote, preserve doc 02 §IV.3.2.
			baseTargetConfirmed := (isNonDecidedNote && !crossCandidate) || (prevAsst != nil && textMentionsAnyTarget(prevAsst.CleanText, targets))
			if quote != "" {
				shortText := normalizeShortReply(cleanText)
				shortQuote := normalizeShortReply(quote)
				targetConfirmed := baseTargetConfirmed || (prevAsst != nil && assistantCallsMentionAnyTarget(prevAsst.Raw.Calls, targets))
				if shortQuote != "" && shortText == shortQuote && targetConfirmed {
					authorized = true
					matchedShort = true
				}
			} else if !crossCandidate && baseTargetConfirmed {
				authorized = true
				matchedShort = true
			}
		}

		if authorized {
			matchedHumanIdx = i
			matchedPrevAsst = prevAsst
			break
		}
	}

	if matchedHumanIdx >= 0 {
		hMsg := cleaned[matchedHumanIdx]
		rewritten, err := rewriteMCPOpAnchors(op, hMsg, matchedPrevAsst, matchedShort, matchedSessionKey)
		if err != nil {
			return backbindRejectMissingAuthority, op
		}
		return backbindReady, rewritten
	}

	// Not authorized yet: decide whether to reject immediately or keep waiting in inbox/.
	quietMs := int64(cfg.Source.QuietWindowMin) * 60 * 1000
	transcriptCovered := maxMsgTime >= op.CreatedAt ||
		(batch.Session != nil && batch.Session.UpdatedAtMs >= op.CreatedAt && quietMs > 0 && nowMs-batch.Session.UpdatedAtMs >= quietMs)

	if timedOut || transcriptCovered {
		return backbindRejectMissingAuthority, op
	}
	return backbindDefer, op
}

func rewriteMCPOpAnchors(op outbox.Op, hMsg envelope.CleanedMessage, prevAsst *envelope.CleanedMessage, shortConfirm bool, matchedSessionKey string) (outbox.Op, error) {
	if hMsg.Raw.Anchor == "" {
		return op, fmt.Errorf("human message missing anchor")
	}
	out := op
	if matchedSessionKey == "" {
		_, matchedSessionKey = parseH8CAnchorNodeAndSession(hMsg.Raw.Anchor)
	}
	if matchedSessionKey != "" {
		out.SessionKey = matchedSessionKey
	}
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
		if hMsg.Raw.Time > 0 {
			p.DecidedAt = hMsg.Raw.Time
		}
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
		if hMsg.Raw.Time > 0 {
			p.OccurredAt = hMsg.Raw.Time
		}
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
		if hMsg.Raw.Time > 0 {
			p.DecidedAt = hMsg.Raw.Time
		}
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
		if hMsg.Raw.Time > 0 {
			p.ResolvedAt = hMsg.Raw.Time
		}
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

func isIgnoredApp(cfg *config.Config, app string) bool {
	if cfg == nil {
		return false
	}
	appLower := strings.ToLower(strings.TrimSpace(app))
	if appLower == "" {
		return false
	}
	for _, ig := range cfg.Source.IgnoreApps {
		if strings.ToLower(strings.TrimSpace(ig)) == appLower {
			return true
		}
	}
	return false
}

func assistantCallsMentionAnyTarget(calls []source.ToolCall, targets []string) bool {
	for _, tc := range calls {
		if textMentionsAnyTarget(tc.Input, targets) {
			return true
		}
	}
	return false
}

func textMentionsAnyTarget(text string, targets []string) bool {
	normText := guard.NormalizeQuote(text)
	if normText == "" {
		return false
	}
	for _, tgt := range targets {
		nt := guard.NormalizeQuote(tgt)
		if len(nt) < 2 {
			continue
		}
		if strings.Contains(normText, nt) {
			return true
		}
	}
	return false
}

func appendNonEmpty(dst []string, vals ...string) []string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			dst = append(dst, t)
		}
	}
	return dst
}

func isSessionTombstonedTx(ctx context.Context, tx *sql.Tx, nodeID, nodeName, sessionKey string, extraNodeNames ...string) bool {
	for _, p := range store.SessionAnchorPrefixes(nodeID, nodeName, sessionKey, extraNodeNames...) {
		var one int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM tombstones WHERE source_anchor = ?`, p).Scan(&one); err == nil {
			return true
		}
	}
	return false
}

func containsString(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}
