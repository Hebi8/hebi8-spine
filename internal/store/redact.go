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
			matched := anchorMatchesSources(auth, prefixes)
			if !matched {
				var anchors []string
				_ = json.Unmarshal([]byte(anchorsStr), &anchors)
				for _, a := range anchors {
					if anchorMatchesSources(a, prefixes) {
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
			matched := false
			var anchors []string
			_ = json.Unmarshal([]byte(anchorsStr), &anchors)
			for _, a := range anchors {
				if anchorMatchesSources(a, allPrefixes) {
					matched = true
					break
				}
			}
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

	// Level 3B: Cascade slot_rules.
	{
		rows, err := tx.QueryContext(ctx, `SELECT slot_key, authority_anchor FROM slot_rules`)
		if err != nil {
			return rep, err
		}
		var keys []string
		for rows.Next() {
			var k, auth string
			if err := rows.Scan(&k, &auth); err != nil {
				rows.Close()
				return rep, err
			}
			if anchorMatchesSources(auth, allPrefixes) {
				keys = append(keys, k)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return rep, err
		}
		for _, k := range keys {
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
			if _, err := tx.ExecContext(ctx, "DELETE FROM meta WHERE k=?", "slot_history:"+k); err != nil {
				return rep, err
			}
			rep.RulesRedacted++
		}
	}

	// Level 3C: Cascade proposals.
	{
		rows, err := tx.QueryContext(ctx, `SELECT id, anchors_json, COALESCE(resolution_anchor, '') FROM proposals`)
		if err != nil {
			return rep, err
		}
		var ids []string
		for rows.Next() {
			var id, anchorsStr, resAuth string
			if err := rows.Scan(&id, &anchorsStr, &resAuth); err != nil {
				rows.Close()
				return rep, err
			}
			matched := anchorMatchesSources(resAuth, allPrefixes)
			if !matched {
				var anchors []string
				_ = json.Unmarshal([]byte(anchorsStr), &anchors)
				for _, a := range anchors {
					if anchorMatchesSources(a, allPrefixes) {
						matched = true
						break
					}
				}
			}
			if matched {
				ids = append(ids, id)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return rep, err
		}
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, `
UPDATE proposals
SET status = 'expired',
    summary = '[redacted]',
    payload_json = '{}',
    anchors_json = '[]',
    resolution_note = '',
    resolution_anchor = NULL
WHERE id = ?;`, id); err != nil {
				return rep, fmt.Errorf("redact proposal %q: %w", id, err)
			}
			rep.ProposalsRedacted++
		}
	}

	// Level 3D: Cascade open_works (delete if anchor matches).
	{
		rows, err := tx.QueryContext(ctx, `SELECT work_key, anchor FROM open_works`)
		if err != nil {
			return rep, err
		}
		var keys []string
		for rows.Next() {
			var k, a string
			if err := rows.Scan(&k, &a); err != nil {
				rows.Close()
				return rep, err
			}
			if anchorMatchesSources(a, allPrefixes) {
				keys = append(keys, k)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return rep, err
		}
		for _, k := range keys {
			if _, err := tx.ExecContext(ctx, `DELETE FROM open_works WHERE work_key = ?;`, k); err != nil {
				return rep, err
			}
			rep.OpenWorksDeleted++
		}
	}

	// Level 3E: Cascade threads (prune matching anchors; delete row if empty).
	{
		rows, err := tx.QueryContext(ctx, `SELECT id, anchors_json FROM threads`)
		if err != nil {
			return rep, err
		}
		type item struct {
			id      string
			anchors []string
		}
		var items []item
		for rows.Next() {
			var id, anchorsStr string
			if err := rows.Scan(&id, &anchorsStr); err != nil {
				rows.Close()
				return rep, err
			}
			var anchors []string
			_ = json.Unmarshal([]byte(anchorsStr), &anchors)
			items = append(items, item{id: id, anchors: anchors})
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return rep, err
		}
		for _, it := range items {
			kept := filterAnchors(it.anchors, allPrefixes)
			if len(kept) == len(it.anchors) {
				continue
			}
			if len(kept) == 0 {
				if _, err := tx.ExecContext(ctx, `DELETE FROM threads WHERE id = ?;`, it.id); err != nil {
					return rep, err
				}
			} else {
				b, _ := json.Marshal(kept)
				if _, err := tx.ExecContext(ctx, `UPDATE threads SET anchors_json = ? WHERE id = ?;`, string(b), it.id); err != nil {
					return rep, err
				}
			}
			rep.ThreadsModified++
		}
	}

	// Level 3F: Cascade marks (prune matching anchors; delete row if empty).
	{
		rows, err := tx.QueryContext(ctx, `SELECT trigger_key, anchors_json FROM marks`)
		if err != nil {
			return rep, err
		}
		type item struct {
			key     string
			anchors []string
		}
		var items []item
		for rows.Next() {
			var k, anchorsStr string
			if err := rows.Scan(&k, &anchorsStr); err != nil {
				rows.Close()
				return rep, err
			}
			var anchors []string
			_ = json.Unmarshal([]byte(anchorsStr), &anchors)
			items = append(items, item{key: k, anchors: anchors})
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return rep, err
		}
		for _, it := range items {
			kept := filterAnchors(it.anchors, allPrefixes)
			if len(kept) == len(it.anchors) {
				continue
			}
			if len(kept) == 0 {
				if _, err := tx.ExecContext(ctx, `DELETE FROM marks WHERE trigger_key = ?;`, it.key); err != nil {
					return rep, err
				}
			} else {
				b, _ := json.Marshal(kept)
				if _, err := tx.ExecContext(ctx, `UPDATE marks SET anchors_json = ? WHERE trigger_key = ?;`, string(b), it.key); err != nil {
					return rep, err
				}
			}
			rep.MarksModified++
		}
	}

	// Level 3G: Cascade compiler-internal core_diffs.
	{
		rows, err := tx.QueryContext(ctx, `SELECT id, evidence_anchors_json FROM core_diffs`)
		if err != nil {
			return rep, err
		}
		var ids []int64
		for rows.Next() {
			var id int64
			var anchorsStr string
			if err := rows.Scan(&id, &anchorsStr); err != nil {
				rows.Close()
				return rep, err
			}
			var anchors []string
			_ = json.Unmarshal([]byte(anchorsStr), &anchors)
			for _, a := range anchors {
				if anchorMatchesSources(a, allPrefixes) {
					ids = append(ids, id)
					break
				}
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return rep, err
		}
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, `DELETE FROM core_diffs WHERE id = ?;`, id); err != nil {
				return rep, err
			}
			rep.CoreDiffsDeleted++
		}
	}

	// Level 3H: Inspect core_files for references to redacted note://<id> and emit warnings.
	if len(redactedNoteIDs) > 0 {
		rows, err := tx.QueryContext(ctx, `SELECT name, content FROM core_files WHERE name IN ('self.md', 'counterpart.md')`)
		if err != nil {
			return rep, err
		}
		for rows.Next() {
			var name, content string
			if err := rows.Scan(&name, &content); err != nil {
				rows.Close()
				return rep, err
			}
			for nid := range redactedNoteIDs {
				ref := "note://" + nid
				if strings.Contains(content, ref) {
					rep.CoreWarnings = append(rep.CoreWarnings, fmt.Sprintf("%s references redacted %s; review and update via h8s core edit", name, ref))
				}
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return rep, err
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
