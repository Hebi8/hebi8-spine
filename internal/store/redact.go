package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// RedactionSource identifies an explicitly forgotten source session or anchor (purged=1 / pending_forget=1).
// Provide NodeID and optional NodeName + SessionKey so both hex node_id and human node_name anchors match,
// or provide an exact Anchor string.
type RedactionSource struct {
	NodeID         string
	NodeName       string
	ExtraNodeNames []string
	SessionKey     string
	Anchor         string
	Reason         string
}

// RedactionReport summarizes all records modified across the 5-level cascade (doc 02 §IV.4).
type RedactionReport struct {
	TombstonesInserted int
	NotesRedacted      int
	TrunkRedacted      int
	SiblingsUnfolded   int
	RulesRedacted      int
	ProposalsRedacted  int
	OpenWorksDeleted   int
	ThreadsModified    int
	MarksModified      int
	CoreDiffsDeleted   int
	CoreWarnings       []string
}

func (s RedactionSource) prefixes() []string {
	var out []string
	if strings.TrimSpace(s.Anchor) != "" {
		out = append(out, strings.TrimSpace(s.Anchor))
	}
	if s.SessionKey != "" {
		if s.NodeID != "" {
			out = append(out, fmt.Sprintf("h8c://%s/%s", s.NodeID, s.SessionKey))
		}
		if s.NodeName != "" && s.NodeName != s.NodeID {
			out = append(out, fmt.Sprintf("h8c://%s/%s", s.NodeName, s.SessionKey))
		}
		for _, extra := range s.ExtraNodeNames {
			extra = strings.TrimSpace(extra)
			if extra != "" && extra != s.NodeID && extra != s.NodeName {
				p := fmt.Sprintf("h8c://%s/%s", extra, s.SessionKey)
				if !slices.Contains(out, p) {
					out = append(out, p)
				}
			}
		}
	}
	return out
}

// AnchorMatchesSources reports whether anchor matches any canonical session prefix
// (exact match or followed by #id, @r, or @t boundary).
func AnchorMatchesSources(anchor string, prefixes []string) bool {
	return anchorMatchesSources(anchor, prefixes)
}

func anchorMatchesSources(anchor string, prefixes []string) bool {
	if anchor == "" {
		return false
	}
	for _, p := range prefixes {
		if anchor == p {
			return true
		}
		// Match session prefix followed by #id, @r, or @t so session_key "a:1" doesn't match "a:10".
		if strings.HasPrefix(anchor, p) {
			rest := anchor[len(p):]
			if rest == "" || rest[0] == '#' || rest[0] == '@' {
				return true
			}
		}
	}
	return false
}

// RedactByAnchors executes the doc 02 §IV.4 five-level in-place redaction and derived cascade inside tx:
//  1. Register tombstones
//  2. Redact matching event_notes and L0 trunk_nodes in-place (redacted 0 -> 1)
//  3. Recursively redact L1/L2 trunk_nodes via covered_ids_json and reset sibling folded_into = NULL;
//     cascade clean slot_rules, proposals, open_works, threads, marks, core_diffs, and warn on core_files note:// refs.
func RedactByAnchors(ctx context.Context, tx *sql.Tx, sources []RedactionSource, nowMs int64) (RedactionReport, error) {
	var rep RedactionReport
	if len(sources) == 0 {
		return rep, nil
	}

	var prefixes []string
	for _, src := range sources {
		ps := src.prefixes()
		for _, p := range ps {
			if !slices.Contains(prefixes, p) {
				prefixes = append(prefixes, p)
			}
			res, err := tx.ExecContext(ctx, `
INSERT INTO tombstones (source_anchor, reason, created_at)
VALUES (?, ?, ?)
ON CONFLICT(source_anchor) DO NOTHING;`, p, src.Reason, nowMs)
			if err != nil {
				return rep, fmt.Errorf("insert tombstone %q: %w", p, err)
			}
			if n, _ := res.RowsAffected(); n > 0 {
				rep.TombstonesInserted++
			}
		}
	}
	if len(prefixes) == 0 {
		return rep, nil
	}

	// Level 2A: Redact matching event_notes in-place.
	redactedNoteIDs := make(map[string]bool)
	{
		rows, err := tx.QueryContext(ctx, `SELECT id, anchors_json, COALESCE(authority_anchor, '') FROM event_notes WHERE redacted = 0`)
		if err != nil {
			return rep, err
		}
		var toRedact []string
		for rows.Next() {
			var id, anchorsStr, auth string
			if err := rows.Scan(&id, &anchorsStr, &auth); err != nil {
				rows.Close()
				return rep, err
			}
			if anchorMatchesSources(auth, prefixes) || jsonAnchorsMatch(anchorsStr, prefixes) {
				toRedact = append(toRedact, id)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return rep, err
		}
		for _, id := range toRedact {
			if _, err := tx.ExecContext(ctx, `
UPDATE event_notes
SET title = '[redacted]',
    decision = '[redacted]',
    tech_why = '',
    human_quote = '',
    premise = '',
    pain_summary = '',
    anchors_json = '[]',
    authority_anchor = NULL,
    retracted_reason = '',
    redacted = 1
WHERE id = ? AND redacted = 0;`, id); err != nil {
				return rep, fmt.Errorf("redact event_note %q: %w", id, err)
			}
			redactedNoteIDs[id] = true
			rep.NotesRedacted++
		}
	}

	// Build combined matcher that also catches note://<redacted_note_id>.
	allPrefixes := append([]string(nil), prefixes...)
	for nid := range redactedNoteIDs {
		allPrefixes = append(allPrefixes, "note://"+nid)
	}

	// Level 2B + 3A: Recursively redact L0 -> L1 -> L2 trunk_nodes and unfold innocent siblings.
	redactedTrunkIDs := make(map[string]bool)
	for level := 0; level <= 2; level++ {
		rows, err := tx.QueryContext(ctx, `
SELECT id, anchors_json, covered_ids_json
FROM trunk_nodes
WHERE level = ? AND redacted = 0;`, level)
		if err != nil {
			return rep, err
		}
		var toRedact []string
		for rows.Next() {
			var id, anchorsStr, coveredStr string
			if err := rows.Scan(&id, &anchorsStr, &coveredStr); err != nil {
				rows.Close()
				return rep, err
			}
			matched := jsonAnchorsMatch(anchorsStr, allPrefixes)
			if !matched {
				var covered []string
				_ = json.Unmarshal([]byte(coveredStr), &covered)
				for _, cid := range covered {
					if redactedNoteIDs[cid] || redactedTrunkIDs[cid] {
						matched = true
						break
					}
				}
			}
			if matched {
				toRedact = append(toRedact, id)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return rep, err
		}
		for _, id := range toRedact {
			if _, err := tx.ExecContext(ctx, `
UPDATE trunk_nodes
SET summary_text = '[redacted]',
    anchors_json = '[]',
    pinned = 0,
    redacted = 1
WHERE id = ? AND redacted = 0;`, id); err != nil {
				return rep, fmt.Errorf("redact trunk_node %q: %w", id, err)
			}
			redactedTrunkIDs[id] = true
			rep.TrunkRedacted++

			// Reset folded_into = NULL on un-redacted child siblings so innocent days/weeks re-surface.
			if level > 0 {
				res, err := tx.ExecContext(ctx, `
UPDATE trunk_nodes
SET folded_into = NULL
WHERE folded_into = ? AND redacted = 0;`, id)
				if err != nil {
					return rep, fmt.Errorf("unfold siblings of %q: %w", id, err)
				}
				if n, _ := res.RowsAffected(); n > 0 {
					rep.SiblingsUnfolded += int(n)
				}
			}
		}
	}

	// Level 3B: Cascade slot_rules (including retracted statement provenance and previous_statement).
	{
		rows, err := tx.QueryContext(ctx, `
SELECT slot_key, authority_anchor,
       COALESCE((SELECT v FROM meta WHERE k = 'slot_stmt_anchor:' || slot_rules.slot_key), ''),
       COALESCE(previous_statement, ''),
       COALESCE((SELECT v FROM meta WHERE k = 'slot_prev_anchor:' || slot_rules.slot_key), '')
FROM slot_rules`)
		if err != nil {
			return rep, err
		}
		var fullKeys, prevKeys []string
		for rows.Next() {
			var k, auth, stmtAuth, prevStmt, prevAuth string
			if err := rows.Scan(&k, &auth, &stmtAuth, &prevStmt, &prevAuth); err != nil {
				rows.Close()
				return rep, err
			}
			if anchorMatchesSources(auth, allPrefixes) || anchorMatchesSources(stmtAuth, allPrefixes) {
				fullKeys = append(fullKeys, k)
			} else if prevStmt != "" && anchorMatchesSources(prevAuth, allPrefixes) {
				prevKeys = append(prevKeys, k)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return rep, err
		}
		for _, k := range fullKeys {
			if _, err := tx.ExecContext(ctx, `
UPDATE slot_rules
SET active = 0,
    statement = '[redacted]',
    premise = '',
    previous_statement = NULL,
    authority_anchor = '[redacted]'
WHERE slot_key = ?;`, k); err != nil {
				return rep, fmt.Errorf("redact slot_rule %q: %w", k, err)
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM meta WHERE k IN (?, ?, ?)", "slot_history:"+k, "slot_prev_anchor:"+k, "slot_stmt_anchor:"+k); err != nil {
				return rep, err
			}
			rep.RulesRedacted++
		}
		for _, k := range prevKeys {
			if _, err := tx.ExecContext(ctx, `UPDATE slot_rules SET previous_statement = NULL WHERE slot_key = ?;`, k); err != nil {
				return rep, fmt.Errorf("redact slot_rule previous_statement %q: %w", k, err)
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM meta WHERE k IN (?, ?)", "slot_history:"+k, "slot_prev_anchor:"+k); err != nil {
				return rep, err
			}
			rep.RulesRedacted++
		}
	}

	// Level 3C: Cascade proposals.
	if pRows, err := tx.QueryContext(ctx, `SELECT id, anchors_json, COALESCE(resolution_anchor, '') FROM proposals`); err != nil {
		return rep, err
	} else {
		var ids []string
		for pRows.Next() {
			var id, anchorsStr, resAuth string
			if err := pRows.Scan(&id, &anchorsStr, &resAuth); err != nil {
				pRows.Close()
				return rep, err
			}
			if anchorMatchesSources(resAuth, allPrefixes) || jsonAnchorsMatch(anchorsStr, allPrefixes) {
				ids = append(ids, id)
			}
		}
		pRows.Close()
		if err := pRows.Err(); err != nil {
			return rep, err
		}
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, `UPDATE proposals SET status='expired', summary='[redacted]', payload_json='{}', anchors_json='[]', resolution_note='', resolution_anchor=NULL WHERE id=?;`, id); err != nil {
				return rep, fmt.Errorf("redact proposal %q: %w", id, err)
			}
			rep.ProposalsRedacted++
		}
	}

	// Level 3D: Cascade open_works (delete if anchor matches).
	owKeys, err := matchingOpenWorkKeys(ctx, tx, allPrefixes)
	if err != nil {
		return rep, err
	}
	for _, k := range owKeys {
		if _, err := tx.ExecContext(ctx, `DELETE FROM open_works WHERE work_key = ?;`, k); err != nil {
			return rep, err
		}
		rep.OpenWorksDeleted++
	}

	if rep.ThreadsModified, err = pruneTableAnchors(ctx, tx, "threads", "id", allPrefixes); err != nil {
		return rep, err
	}
	if rep.MarksModified, err = pruneTableAnchors(ctx, tx, "marks", "trigger_key", allPrefixes); err != nil {
		return rep, err
	}

	allRedactedNotes, err := loadRedactedNoteIDs(ctx, tx)
	if err != nil {
		return rep, err
	}

	// Level 3G: Cascade compiler-internal core_diffs (both matching evidence anchors and diffs citing redacted note://).
	if cdRows, err := tx.QueryContext(ctx, `SELECT id, evidence_anchors_json, unified_diff FROM core_diffs`); err != nil {
		return rep, err
	} else {
		var ids []int64
		for cdRows.Next() {
			var id int64
			var anchorsStr, udiff string
			if err := cdRows.Scan(&id, &anchorsStr, &udiff); err != nil {
				cdRows.Close()
				return rep, err
			}
			if jsonAnchorsMatch(anchorsStr, allPrefixes) || len(findRedactedNoteRefs(udiff, allRedactedNotes)) > 0 {
				ids = append(ids, id)
			}
		}
		cdRows.Close()
		if err := cdRows.Err(); err != nil {
			return rep, err
		}
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, `DELETE FROM core_diffs WHERE id = ?;`, id); err != nil {
				return rep, err
			}
			rep.CoreDiffsDeleted++
		}
	}

	// Level 3H: Inspect core_files for references to any redacted note://<id> and persist core_taint warnings.
	if len(allRedactedNotes) > 0 {
		rows, err := tx.QueryContext(ctx, `SELECT name, content FROM core_files WHERE name IN ('self.md', 'counterpart.md')`)
		if err != nil {
			return rep, err
		}
		type coreRow struct{ name, content string }
		var coreFiles []coreRow
		for rows.Next() {
			var cr coreRow
			if err := rows.Scan(&cr.name, &cr.content); err != nil {
				rows.Close()
				return rep, err
			}
			coreFiles = append(coreFiles, cr)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return rep, err
		}
		for _, cr := range coreFiles {
			hits := findRedactedNoteRefs(cr.content, allRedactedNotes)
			if len(hits) == 0 {
				continue
			}
			slices.Sort(hits)
			var refs []string
			for _, nid := range hits {
				refs = append(refs, "note://"+nid)
			}
			warnMsg := fmt.Sprintf("%s references redacted %s; review and update via h8s core edit", cr.name, strings.Join(refs, ", "))
			rep.CoreWarnings = append(rep.CoreWarnings, warnMsg)
			if err := SetMeta(ctx, tx, "core_taint:"+cr.name, warnMsg); err != nil {
				return rep, err
			}
		}
	}

	return rep, nil
}

func filterAnchors(anchors []string, prefixes []string) []string {
	var kept []string
	for _, a := range anchors {
		if !anchorMatchesSources(a, prefixes) {
			kept = append(kept, a)
		}
	}
	return kept
}

func pruneTableAnchors(ctx context.Context, tx *sql.Tx, table, pkCol string, prefixes []string) (int, error) {
	rows, err := tx.QueryContext(ctx, fmt.Sprintf(`SELECT %s, anchors_json FROM %s`, pkCol, table))
	if err != nil {
		return 0, err
	}
	type item struct {
		pk      string
		anchors []string
	}
	var items []item
	for rows.Next() {
		var pk, anchorsStr string
		if err := rows.Scan(&pk, &anchorsStr); err != nil {
			rows.Close()
			return 0, err
		}
		var anchors []string
		_ = json.Unmarshal([]byte(anchorsStr), &anchors)
		items = append(items, item{pk: pk, anchors: anchors})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	modified := 0
	for _, it := range items {
		kept := filterAnchors(it.anchors, prefixes)
		if len(kept) == len(it.anchors) {
			continue
		}
		if len(kept) == 0 {
			_, err = tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM %s WHERE %s = ?;`, table, pkCol), it.pk)
		} else {
			b, _ := json.Marshal(kept)
			_, err = tx.ExecContext(ctx, fmt.Sprintf(`UPDATE %s SET anchors_json = ? WHERE %s = ?;`, table, pkCol), string(b), it.pk)
		}
		if err != nil {
			return modified, err
		}
		modified++
	}
	return modified, nil
}

func jsonAnchorsMatch(anchorsJSON string, prefixes []string) bool {
	var anchors []string
	_ = json.Unmarshal([]byte(anchorsJSON), &anchors)
	for _, a := range anchors {
		if anchorMatchesSources(a, prefixes) {
			return true
		}
	}
	return false
}

func matchingOpenWorkKeys(ctx context.Context, tx *sql.Tx, prefixes []string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT work_key, anchor FROM open_works`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var k, a string
		if err := rows.Scan(&k, &a); err != nil {
			return nil, err
		}
		if anchorMatchesSources(a, prefixes) {
			keys = append(keys, k)
		}
	}
	return keys, rows.Err()
}
