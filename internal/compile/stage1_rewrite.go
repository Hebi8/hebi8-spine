package compile

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/envelope"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/internal/source"
	"github.com/Hebi8/hebi8-spine/internal/store"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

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
		} else if mode == "" && envRes.DetectedWorker {
			mode = "worker"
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

	if cand.Spawned || envRes.DetectedWorker {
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
	TailMsgs        []source.RawMessage
	LastIntactScope string
}

type rewriteCleanup struct {
	full           bool
	sourceID       string
	intactLastSeq  int64
	intactAnchors  map[string]bool
	intactMsgIDs   map[int64]bool
	intactEpisodes []storedEpisodeSegment
	intactCleaned  []envelope.CleanedMessage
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
	var intactCleaned []envelope.CleanedMessage
	if cfg != nil && len(fork.IntactMsgs) > 0 {
		intactCleaned = envelope.ProcessSession(fork.IntactMsgs, cfg, envelope.SessionOptions{
			SessionApp:     app,
			PersonaMode:    personaMode,
			IsContinuation: false,
		}).Messages
	}
	return &rewriteCleanup{
		sourceID:       sourceID,
		intactLastSeq:  fork.IntactLastSeq,
		intactAnchors:  intactAnchors,
		intactMsgIDs:   intactMsgIDs,
		intactEpisodes: fork.IntactEps,
		intactCleaned:  intactCleaned,
	}
}

// isIntactSessionAnchor reports whether a session-scoped anchor belongs to the
// Merkle-verified intact prefix (0..IntactLastSeq).
//   - JSONL transcripts carry immutable physical #L line anchors, so exact membership
//     in intactAnchors is necessary and sufficient.
//   - H8C transcripts can shift per-message #id<rowid> across rebuilds; check current
//     intact IDs and intact episode ID ranges first, then verify occurred_at + human_quote
//     against the SHA-256-verified intact prefix messages.
func (c *rewriteCleanup) isIntactSessionAnchor(anchor string, isAuthority bool, occurredAt int64, humanQuote string) bool {
	if c.intactAnchors[anchor] {
		return true
	}
	if c.sourceID == "jsonl" || strings.HasPrefix(anchor, "jsonl://") {
		return false
	}
	id, ok := parseH8CAnchorMsgID(anchor)
	if !ok {
		return true
	}
	if c.intactMsgIDs[id] {
		return true
	}
	for _, ep := range c.intactEpisodes {
		if id >= ep.FirstMsgID && id <= ep.LastMsgID && c.hasIntactTimestamp(isAuthority, occurredAt) {
			return true
		}
	}
	return c.matchesIntactMessage(isAuthority, occurredAt, humanQuote)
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
	err := store.RetractUnreferencedNotesWhere(ctx, tx, "source_rewritten", func(n store.RetractableNote) bool {
		if store.AnchorMatchesSources(n.AuthorityAnchor, prefixes) {
			return !cleanup.isIntactSessionAnchor(n.AuthorityAnchor, true, n.OccurredAt, n.HumanQuote)
		}
		for _, a := range n.Anchors {
			if store.AnchorMatchesSources(a, prefixes) && !cleanup.isIntactSessionAnchor(a, false, n.OccurredAt, n.HumanQuote) {
				return true
			}
		}
		return false
	})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM episodes WHERE source_id = ? AND node_id = ? AND session_key = ? AND first_seq > ?;`,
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
