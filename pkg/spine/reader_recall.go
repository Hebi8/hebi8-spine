package spine

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
)

// RecallRequest specifies parameters for zero-FTS5 read-only recall (doc 03 §IV.1 / §IV.3).
type RecallRequest struct {
	AllowedDomains    []string `json:"-"` // optional caller ceiling, nil keeps manual CLI semantics
	Query             string   `json:"query,omitempty"`
	WorkspaceScope    string   `json:"workspace_scope,omitempty"` // Current workspace scope for scope_visibility isolation
	Scope             string   `json:"scope,omitempty"`           // Explicit scope filter (--scope / MCP scope param)
	Domain            string   `json:"domain,omitempty"`          // Explicit domain slug or "all"
	IncludeSuperseded bool     `json:"include_superseded,omitempty"`
	IncludeRetracted  bool     `json:"include_retracted,omitempty"`
	NowMs             int64    `json:"-"`
}

// RecallResult contains matched active rules, open works, marks, and event notes.
type RecallResult struct {
	Query          string      `json:"query,omitempty"`
	VisibleDomains []string    `json:"visible_domains"`
	ExpandedTerms  [][]string  `json:"expanded_terms,omitempty"`
	Rules          []SlotRule  `json:"rules"`
	OpenWorks      []OpenWork  `json:"open_works"`
	Marks          []Mark      `json:"marks"`
	Notes          []EventNote `json:"notes"`
	SnapshotRev    int64       `json:"snapshot_rev"`
}

// Recall performs pure read-only, zero-FTS5 substring search across snapshot.db + outbox.jsonl
// following the 3-step linearizable read order, domain visibility isolation, lexicon expansion,
// and supersedes_id authority gating.
func (r *Reader) Recall(ctx context.Context, req RecallRequest) (RecallResult, error) {
	nowMs := req.NowMs
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}

	// Step 1: Read outbox.jsonl into memory FIRST.
	ops, err := r.readOutbox()
	if err != nil {
		return RecallResult{}, err
	}

	// Step 2: os.Stat(snapshot.db) (dev, ino) refresh.
	if err := r.refreshHandle(); err != nil {
		return RecallResult{}, err
	}

	visibleDomains := r.resolveRecallDomains(req)
	if req.AllowedDomains != nil {
		visibleDomains = slices.DeleteFunc(visibleDomains, func(d string) bool {
			return !slices.Contains(req.AllowedDomains, d) || req.Scope != "" && !r.cfg.IsDomainVisible(req.Scope, d)
		})
		// domainMatches treats an absent filter as unrestricted.
		if len(visibleDomains) == 0 {
			return RecallResult{}, fmt.Errorf("domain not visible to this caller")
		}
	}

	// Step 3: Query snapshot.db (lexicon + processed_ops + supersedes + parameterized LIKE/instr search).
	st := &State{
		CoreFiles:    make(map[string]CoreFile),
		ProcessedOps: make(map[string]outbox.ProcessedEntry),
	}

	// Keep the lexicon, supersession graph and text matches on one inode.
	r.mu.RLock()
	defer r.mu.RUnlock()
	db := r.db
	if db != nil {
		st.HasSnapshot = true
		restricted := r.cfg != nil && slices.ContainsFunc(r.cfg.Domains, func(d string) bool { return !domainMatches(d, visibleDomains) })
		err = r.querySnapshotForRecall(ctx, db, st, nowMs, restricted)
	}
	if err != nil {
		return RecallResult{}, err
	}

	// Overlay un-reconciled outbox ops (so outbox items participate in lexicon expansion, supersedes, and visibility filtering).
	applyOutboxOverlay(st, ops, r.cfg)

	// Build lexicon expansion map strictly from active lexicon rules in visibleDomains.
	lexMap := buildLexiconMap(st.SlotRules, visibleDomains)
	termGroups := buildExpandedTermGroups(req.Query, lexMap)

	// Build supersedes authority gate set (ONLY non-retracted, non-redacted decided notes can supersede).
	superseded := SupersededNoteIDs(st.EventNotes)

	// Execute parameterized SQL instr(lower(...), lower(?)) filtering on DB notes when query is non-empty,
	// while still seamlessly merging un-reconciled outbox overlay notes.
	var matchedNotes []EventNote
	if len(termGroups) > 0 && db != nil {
		sqlMatchedIDs, err := queryMatchingNoteIDsSQL(ctx, db, termGroups, visibleDomains, req)
		if err != nil {
			return RecallResult{}, err
		}
		// Keep notes that matched SQL OR came from pending outbox overlay and match termGroups in Go.
		for _, n := range st.EventNotes {
			if n.Redacted {
				continue
			}
			if !req.IncludeRetracted && n.Retracted {
				continue
			}
			if !req.IncludeSuperseded && superseded[n.ID] {
				continue
			}
			if !domainMatches(n.Domain, visibleDomains) {
				continue
			}
			if req.Scope != "" && n.Scope != req.Scope {
				continue
			}
			if sqlMatchedIDs[n.ID] || matchTermGroups(noteHaystack(n), termGroups) {
				matchedNotes = append(matchedNotes, n)
			}
		}
	} else {
		for _, n := range st.EventNotes {
			if n.Redacted {
				continue
			}
			if !req.IncludeRetracted && n.Retracted {
				continue
			}
			if !req.IncludeSuperseded && superseded[n.ID] {
				continue
			}
			if !domainMatches(n.Domain, visibleDomains) {
				continue
			}
			if req.Scope != "" && n.Scope != req.Scope {
				continue
			}
			if len(termGroups) == 0 || matchTermGroups(noteHaystack(n), termGroups) {
				matchedNotes = append(matchedNotes, n)
			}
		}
	}

	var matchedRules []SlotRule
	for _, sr := range st.SlotRules {
		if !sr.Active {
			continue
		}
		if !domainMatches(sr.Domain, visibleDomains) {
			continue
		}
		if req.Scope != "" && sr.ScopeFilter != "" && !config.MatchScopePattern(sr.ScopeFilter, req.Scope) {
			continue
		}
		if len(termGroups) == 0 || matchTermGroups(ruleHaystack(sr), termGroups) {
			matchedRules = append(matchedRules, sr)
		}
	}

	var matchedWorks []OpenWork
	for _, ow := range st.OpenWorks {
		if ow.Status != "open" {
			continue
		}
		if !domainMatches(ow.Domain, visibleDomains) {
			continue
		}
		if req.Scope != "" && ow.Scope != req.Scope {
			continue
		}
		if len(termGroups) == 0 || matchTermGroups(workHaystack(ow), termGroups) {
			matchedWorks = append(matchedWorks, ow)
		}
	}

	// Marks have no domain tags.
	if req.AllowedDomains != nil && len(req.AllowedDomains) < len(r.cfg.Domains) {
		st.Marks = nil
	}
	var matchedMarks []Mark
	for _, m := range st.Marks {
		if len(termGroups) == 0 || matchTermGroups(markHaystack(m), termGroups) {
			matchedMarks = append(matchedMarks, m)
		}
	}

	return RecallResult{
		Query:          req.Query,
		VisibleDomains: visibleDomains,
		ExpandedTerms:  termGroups,
		Rules:          nonNilSlice(matchedRules),
		OpenWorks:      nonNilSlice(matchedWorks),
		Marks:          nonNilSlice(matchedMarks),
		Notes:          nonNilSlice(matchedNotes),
		SnapshotRev:    st.Rev,
	}, nil
}

func (r *Reader) resolveRecallDomains(req RecallRequest) []string {
	if req.Domain == "all" {
		if r.cfg != nil {
			return append([]string(nil), r.cfg.Domains...)
		}
		return nil
	}
	if req.Domain != "" {
		return []string{req.Domain}
	}
	if r.cfg != nil {
		// Always anchor domain visibility on the caller's WorkspaceScope so passing an explicit
		// cross-scope filter (e.g. scope="workspace:notes") from inside a restricted repo:* session
		// cannot bypass scope_visibility to read hidden domains.
		if req.WorkspaceScope != "" {
			return r.cfg.VisibleDomains(req.WorkspaceScope)
		}
		return r.cfg.VisibleDomains(req.Scope)
	}
	return nil
}

// querySnapshotForRecall queries only the subset of the 10 snapshot contract tables needed for recall.
func (r *Reader) querySnapshotForRecall(ctx context.Context, db *sql.DB, st *State, nowMs int64, restricted bool) error {
	// meta rev
	var revStr string
	if err := db.QueryRowContext(ctx, `SELECT COALESCE((SELECT v FROM meta WHERE k = 'rev'), '0')`).Scan(&revStr); err == nil {
		_, _ = fmt.Sscanf(revStr, "%d", &st.Rev)
	}
	// slot_rules
	if rows, err := db.QueryContext(ctx, `
SELECT slot_key, domain, category, scope_filter, statement, premise,
       COALESCE(previous_statement, ''), authority_anchor, decided_at, active,
       COALESCE((SELECT v FROM meta WHERE k='slot_history:' || slot_rules.slot_key), '')
FROM slot_rules ORDER BY slot_key ASC`); err == nil {
		for rows.Next() {
			var sr SlotRule
			var act int
			var proof string
			if err := rows.Scan(&sr.SlotKey, &sr.Domain, &sr.Category, &sr.ScopeFilter, &sr.Statement,
				&sr.Premise, &sr.PreviousStatement, &sr.AuthorityAnchor, &sr.DecidedAt, &act, &proof); err != nil {
				rows.Close()
				return err
			}
			// Hide unproven history before both matching and projection.
			if restricted && sr.PreviousStatement != "" && proof != guard.RuleHistoryDigest(sr.Domain, sr.PreviousStatement) {
				sr.PreviousStatement = ""
			}
			sr.Active = act == 1
			st.SlotRules = append(st.SlotRules, sr)
		}
		rows.Close()
	} else {
		return err
	}
	// open_works
	if rows, err := db.QueryContext(ctx, `
SELECT work_key, scope, domain, node_id, actor, summary, next_step, anchor, updated_at, status
FROM open_works ORDER BY updated_at DESC, work_key ASC`); err == nil {
		for rows.Next() {
			var ow OpenWork
			if err := rows.Scan(&ow.WorkKey, &ow.Scope, &ow.Domain, &ow.NodeID, &ow.Actor,
				&ow.Summary, &ow.NextStep, &ow.Anchor, &ow.UpdatedAt, &ow.Status); err != nil {
				rows.Close()
				return err
			}
			st.OpenWorks = append(st.OpenWorks, ow)
		}
		rows.Close()
	} else {
		return err
	}
	// event_notes
	if rows, err := db.QueryContext(ctx, `
SELECT id, occurred_at, day_local, sealed_at, scope, domain, kind, status_tag,
       actor_kind, node_id, author_model, title, decision, tech_why, human_quote,
       premise, pain_summary, friction_score, anchors_json,
       COALESCE(authority_anchor, ''), COALESCE(supersedes_id, ''),
       retracted, retracted_reason, redacted
FROM event_notes ORDER BY occurred_at DESC, id ASC`); err == nil {
		for rows.Next() {
			var n EventNote
			var anchorsStr string
			var retInt, redInt int
			if err := rows.Scan(
				&n.ID, &n.OccurredAt, &n.DayLocal, &n.SealedAt, &n.Scope, &n.Domain, &n.Kind, &n.StatusTag,
				&n.ActorKind, &n.NodeID, &n.AuthorModel, &n.Title, &n.Decision, &n.TechWhy, &n.HumanQuote,
				&n.Premise, &n.PainSummary, &n.FrictionScore, &anchorsStr,
				&n.AuthorityAnchor, &n.SupersedesID, &retInt, &n.RetractedReason, &redInt,
			); err != nil {
				rows.Close()
				return err
			}
			n.Retracted = retInt == 1
			n.Redacted = redInt == 1
			_ = json.Unmarshal([]byte(anchorsStr), &n.Anchors)
			st.EventNotes = append(st.EventNotes, n)
		}
		rows.Close()
	} else {
		return err
	}
	// marks
	if rows, err := db.QueryContext(ctx, `
SELECT trigger_key, match_tokens, valence, hit_count, half_life_days, lesson,
       is_self_friction, last_hit_at, anchors_json
FROM marks ORDER BY last_hit_at DESC, trigger_key ASC`); err == nil {
		for rows.Next() {
			var m Mark
			var selfInt int
			var anchorsStr string
			if err := rows.Scan(&m.TriggerKey, &m.MatchTokens, &m.Valence, &m.HitCount, &m.HalfLifeDays,
				&m.Lesson, &selfInt, &m.LastHitAt, &anchorsStr); err != nil {
				rows.Close()
				return err
			}
			m.IsSelfFriction = selfInt == 1
			_ = json.Unmarshal([]byte(anchorsStr), &m.Anchors)
			m.EffectiveW = ComputeEffectiveWeight(m.Valence, m.LastHitAt, m.HalfLifeDays, nowMs)
			st.Marks = append(st.Marks, m)
		}
		rows.Close()
	} else {
		return err
	}
	// A snapshot-only reader has no receipts to reconcile.
	if r.outboxPath == "" {
		return nil
	}
	// processed_ops
	if rows, err := db.QueryContext(ctx, `SELECT op_id, kind, status, reason, processed_at FROM processed_ops`); err == nil {
		for rows.Next() {
			var e outbox.ProcessedEntry
			if err := rows.Scan(&e.OpID, &e.Kind, &e.Status, &e.Reason, &e.ProcessedAt); err != nil {
				rows.Close()
				return err
			}
			st.ProcessedOps[e.OpID] = e
		}
		rows.Close()
	} else {
		return err
	}
	return nil
}

// queryMatchingNoteIDsSQL runs parameterized SQLite instr(lower(...), lower(?)) multi-term substring filtering.
func queryMatchingNoteIDsSQL(ctx context.Context, db *sql.DB, termGroups [][]string, visibleDomains []string, req RecallRequest) (map[string]bool, error) {
	var where []string
	var args []any

	where = append(where, "redacted = 0")
	if !req.IncludeRetracted {
		where = append(where, "retracted = 0")
	}
	if req.Scope != "" {
		where = append(where, "scope = ?")
		args = append(args, req.Scope)
	}
	if len(visibleDomains) > 0 {
		ph := make([]string, len(visibleDomains))
		for i, d := range visibleDomains {
			ph[i] = "?"
			args = append(args, d)
		}
		where = append(where, "domain IN ("+strings.Join(ph, ",")+")")
	}

	hayExpr := "lower(title || ' ' || decision || ' ' || tech_why || ' ' || human_quote || ' ' || premise || ' ' || pain_summary || ' ' || scope || ' ' || id)"
	for _, group := range termGroups {
		var orParts []string
		for _, term := range group {
			orParts = append(orParts, fmt.Sprintf("instr(%s, lower(?)) > 0", hayExpr))
			args = append(args, term)
		}
		where = append(where, "("+strings.Join(orParts, " OR ")+")")
	}

	q := "SELECT id FROM event_notes WHERE " + strings.Join(where, " AND ")
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	matched := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		matched[id] = true
	}
	return matched, rows.Err()
}

func buildLexiconMap(rules []SlotRule, visibleDomains []string) map[string][]string {
	lex := make(map[string][]string)
	for _, r := range rules {
		if !r.Active || r.Category != "lexicon" || !domainMatches(r.Domain, visibleDomains) {
			continue
		}
		lhs, rhs, ok := strings.Cut(r.Statement, "=")
		if !ok {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(lhs))
		if key == "" {
			continue
		}
		for _, part := range strings.Split(rhs, "|") {
			exp := strings.TrimSpace(part)
			if exp != "" && !slices.Contains(lex[key], exp) {
				lex[key] = append(lex[key], exp)
			}
		}
	}
	return lex
}

func buildExpandedTermGroups(query string, lex map[string][]string) [][]string {
	tokens := strings.Fields(strings.TrimSpace(query))
	if len(tokens) == 0 {
		return nil
	}
	groups := make([][]string, 0, len(tokens))
	for _, tok := range tokens {
		group := []string{tok}
		lowerTok := strings.ToLower(tok)
		if exps, ok := lex[lowerTok]; ok {
			for _, e := range exps {
				if !slices.Contains(group, e) {
					group = append(group, e)
				}
			}
		}
		// Also expand if a lexicon short key appears inside a compound query token (e.g. CJK without spaces).
		for k, exps := range lex {
			if k != lowerTok && len([]rune(k)) >= 2 && strings.Contains(lowerTok, k) {
				for _, e := range exps {
					if !slices.Contains(group, e) {
						group = append(group, e)
					}
				}
			}
		}
		groups = append(groups, group)
	}
	return groups
}

func matchTermGroups(haystack string, groups [][]string) bool {
	lowerHay := strings.ToLower(haystack)
	for _, group := range groups {
		hit := false
		for _, term := range group {
			if strings.Contains(lowerHay, strings.ToLower(term)) {
				hit = true
				break
			}
		}
		if !hit {
			return false
		}
	}
	return true
}

func noteHaystack(n EventNote) string {
	return strings.Join([]string{n.ID, n.Scope, n.Title, n.Decision, n.TechWhy, n.HumanQuote, n.Premise, n.PainSummary}, " ")
}

func ruleHaystack(r SlotRule) string {
	return strings.Join([]string{r.SlotKey, r.Category, r.ScopeFilter, r.Statement, r.Premise, r.PreviousStatement}, " ")
}

func workHaystack(w OpenWork) string {
	return strings.Join([]string{w.WorkKey, w.Scope, w.Actor, w.Summary, w.NextStep}, " ")
}

func markHaystack(m Mark) string {
	return strings.Join([]string{m.TriggerKey, m.MatchTokens, m.Lesson}, " ")
}

func nonNilSlice[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
