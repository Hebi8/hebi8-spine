package compile

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/internal/llm"
	"github.com/Hebi8/hebi8-spine/internal/store"
)

type foldStats struct {
	L0Folded   int
	L1Folded   int
	L2Folded   int
	StateDirty bool
}

type dayDomainKey struct {
	day    string
	domain string
}

type periodDomainKey struct {
	period string
	domain string
}

// runFoldTrunk executes state-idempotent per-(day_local, domain) L0 daily folding
// plus aged L1 weekly (>14d) and L2 monthly (>90d) folding (doc 02 §III).
func runFoldTrunk(
	ctx context.Context,
	w *store.Writer,
	paths config.Paths,
	cfg *config.Config,
	gen llm.Generator,
	nowMs int64,
	dryRun bool,
	res *Result,
) (foldStats, error) {
	var st foldStats
	if !cfg.EnableTrunk {
		return st, nil
	}

	st, err := foldDailyL0(ctx, w, paths, cfg, gen, nowMs, dryRun, res)
	if err != nil || dryRun || gen == nil {
		return st, err
	}

	st.L1Folded, err = foldWeeklyL1(ctx, w, paths, cfg, gen, nowMs, res)
	st.StateDirty = st.StateDirty || st.L1Folded > 0
	if err != nil {
		return st, err
	}

	st.L2Folded, err = foldMonthlyL2(ctx, w, paths, cfg, gen, nowMs, res)
	st.StateDirty = st.StateDirty || st.L2Folded > 0
	return st, err
}

type validNoteRow struct {
	id         string
	occurredAt int64
	dayLocal   string
	domain     string
	statusTag  string
	title      string
	decision   string
	humanQuote string
	anchors    []string
}

type activeL0Row struct {
	id         string
	domain     string
	dayLocal   string
	coveredIDs []string
	foldedInto string
}

func foldDailyL0(
	ctx context.Context,
	w *store.Writer,
	paths config.Paths,
	cfg *config.Config,
	gen llm.Generator,
	nowMs int64,
	dryRun bool,
	res *Result,
) (foldStats, error) {
	var st foldStats

	// Load all valid (retracted=0 AND redacted=0) event_notes grouped by (day_local, domain).
	notesByGroup := make(map[dayDomainKey][]validNoteRow)
	{
		rows, err := w.DB().QueryContext(ctx, `
SELECT id, occurred_at, day_local, domain, status_tag, title, decision, human_quote, anchors_json
FROM event_notes
WHERE retracted = 0 AND redacted = 0
ORDER BY occurred_at ASC, id ASC;`)
		if err != nil {
			return st, err
		}
		for rows.Next() {
			var n validNoteRow
			var anchorsStr string
			if err := rows.Scan(&n.id, &n.occurredAt, &n.dayLocal, &n.domain, &n.statusTag, &n.title, &n.decision, &n.humanQuote, &anchorsStr); err != nil {
				rows.Close()
				return st, err
			}
			_ = json.Unmarshal([]byte(anchorsStr), &n.anchors)
			k := dayDomainKey{day: n.dayLocal, domain: n.domain}
			notesByGroup[k] = append(notesByGroup[k], n)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return st, err
		}
	}

	// Load all retracted note IDs to detect L0s that cover a subsequently retracted note.
	retractedNotes := make(map[string]bool)
	{
		rows, err := w.DB().QueryContext(ctx, `SELECT id FROM event_notes WHERE retracted = 1`)
		if err != nil {
			return st, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return st, err
			}
			retractedNotes[id] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return st, err
		}
	}

	// Load ALL non-superseded, non-redacted L0 nodes — intentionally NOT filtering folded_into IS NULL!
	// This prevents an L0 that was weekly-folded into L1 from triggering an infinite daily re-fold loop.
	l0ByGroup := make(map[dayDomainKey][]activeL0Row)
	coveredByGroup := make(map[dayDomainKey]map[string]bool)
	{
		rows, err := w.DB().QueryContext(ctx, `
SELECT id, domain, day_local, covered_ids_json, COALESCE(folded_into, '')
FROM trunk_nodes
WHERE level = 0 AND superseded_by IS NULL AND redacted = 0;`)
		if err != nil {
			return st, err
		}
		for rows.Next() {
			var r activeL0Row
			var covStr string
			if err := rows.Scan(&r.id, &r.domain, &r.dayLocal, &covStr, &r.foldedInto); err != nil {
				rows.Close()
				return st, err
			}
			_ = json.Unmarshal([]byte(covStr), &r.coveredIDs)
			k := dayDomainKey{day: r.dayLocal, domain: r.domain}
			l0ByGroup[k] = append(l0ByGroup[k], r)
			if coveredByGroup[k] == nil {
				coveredByGroup[k] = make(map[string]bool)
			}
			for _, cid := range r.coveredIDs {
				coveredByGroup[k][cid] = true
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return st, err
		}
	}

	// Identify dirty (day_local, domain) groups.
	dirtySet := make(map[dayDomainKey]bool)
	for k, notes := range notesByGroup {
		cov := coveredByGroup[k]
		for _, n := range notes {
			if cov == nil || !cov[n.id] {
				dirtySet[k] = true
				break
			}
		}
	}
	for k, l0s := range l0ByGroup {
		for _, r := range l0s {
			for _, cid := range r.coveredIDs {
				if retractedNotes[cid] {
					dirtySet[k] = true
					break
				}
			}
		}
	}

	if len(dirtySet) == 0 {
		return st, nil
	}

	dirtyKeys := make([]dayDomainKey, 0, len(dirtySet))
	for k := range dirtySet {
		dirtyKeys = append(dirtyKeys, k)
	}
	sort.Slice(dirtyKeys, func(i, j int) bool {
		if dirtyKeys[i].day != dirtyKeys[j].day {
			return dirtyKeys[i].day < dirtyKeys[j].day
		}
		return dirtyKeys[i].domain < dirtyKeys[j].domain
	})

	for _, k := range dirtyKeys {
		notes := notesByGroup[k]
		oldL0s := l0ByGroup[k]

		if dryRun {
			st.L0Folded++
			continue
		}

		// Case 1: 0 valid notes remain for this (day, domain) -> 0-LLM retirement of old L0s.
		if len(notes) == 0 {
			if len(oldL0s) == 0 {
				continue
			}
			tx, err := w.DB().BeginTx(ctx, nil)
			if err != nil {
				return st, err
			}
			for _, old := range oldL0s {
				if _, err := tx.ExecContext(ctx, `UPDATE trunk_nodes SET superseded_by = 'retired' WHERE id = ? AND superseded_by IS NULL;`, old.id); err != nil {
					_ = tx.Rollback()
					return st, err
				}
				if old.foldedInto != "" {
					if err := invalidateParentFold(ctx, tx, old.foldedInto); err != nil {
						_ = tx.Rollback()
						return st, err
					}
				}
			}
			if _, err := store.BumpRev(ctx, tx); err != nil {
				_ = tx.Rollback()
				return st, err
			}
			if err := tx.Commit(); err != nil {
				return st, err
			}
			st.L0Folded++
			st.StateDirty = true
			continue
		}

		if gen == nil {
			return st, fmt.Errorf("fold_trunk requires configured llm.Generator for dirty group %s/%s", k.day, k.domain)
		}

		// Collect input summaries and leaf anchors pool.
		var inputs []foldInputItem
		validNoteIDs := make([]string, 0, len(notes))
		noteAnchorMap := make(map[string][]string, len(notes))
		allLeafAnchors := make([]string, 0, len(notes))
		var maxOccurred int64

		for _, n := range notes {
			validNoteIDs = append(validNoteIDs, n.id)
			if n.occurredAt > maxOccurred {
				maxOccurred = n.occurredAt
			}
			leafs := filterValidTrunkAnchors(n.anchors)
			noteAnchorMap[n.id] = leafs
			for _, a := range leafs {
				if !containsString(allLeafAnchors, a) {
					allLeafAnchors = append(allLeafAnchors, a)
				}
			}
			summary := n.title + "：" + n.decision
			if n.humanQuote != "" {
				summary += "（原话：" + n.humanQuote + "）"
			}
			inputs = append(inputs, foldInputItem{
				ID:          n.id,
				DayLocal:    n.dayLocal,
				StatusTag:   n.statusTag,
				Summary:     summary,
				LeafAnchors: leafs,
			})
		}
		if len(allLeafAnchors) == 0 {
			continue
		}

		req := buildFoldTrunkRequest(0, k.domain, k.day, cfg.Quotas.TrunkL0MaxRunes, inputs)
		resp, err := gen.GenerateJSON(ctx, req)
		if err == nil || resp.InputTokens > 0 || resp.OutputTokens > 0 {
			recordLLMUsage(paths, nowMs, "fold_trunk_l0", cfg.LLM.Model, resp, res)
		}
		if err != nil {
			if ctx.Err() != nil {
				return st, ctx.Err()
			}
			if llm.IsTransientOrQuotaError(err) {
				return st, &llmAbort{task: req.TaskName, cause: err}
			}
			detail, _ := guard.RedactSecrets(err.Error())
			appendCompileLog(paths, nowMs, "fold_trunk_error", map[string]any{
				"level": 0, "day": k.day, "domain": k.domain, "error": detail,
			})
			continue
		}

		var out foldTrunkOutput
		if err := json.Unmarshal(resp.RawJSON, &out); err != nil || len(out.Nodes) == 0 {
			appendCompileLog(paths, nowMs, "fold_trunk_parse_error", map[string]any{
				"level": 0, "day": k.day, "domain": k.domain,
			})
			continue
		}
		if len(out.Nodes) > 3 {
			out.Nodes = out.Nodes[:3]
		}

		// Ensure every valid note ID is covered across the output nodes for strict state idempotency.
		coveredSet := make(map[string]bool)
		for i := range out.Nodes {
			var validCov []string
			for _, cid := range out.Nodes[i].CoveredIDs {
				if containsString(validNoteIDs, cid) && !containsString(validCov, cid) {
					validCov = append(validCov, cid)
					coveredSet[cid] = true
				}
			}
			out.Nodes[i].CoveredIDs = validCov
		}
		for _, nid := range validNoteIDs {
			if !coveredSet[nid] {
				last := len(out.Nodes) - 1
				out.Nodes[last].CoveredIDs = append(out.Nodes[last].CoveredIDs, nid)
			}
		}

		tx, err := w.DB().BeginTx(ctx, nil)
		if err != nil {
			return st, err
		}

		var firstNewID string
		authorModel := resp.ModelID
		if authorModel == "" {
			authorModel = cfg.LLM.Model
		}
		if authorModel == "" {
			authorModel = "compiler"
		}

		insertedAny := false
		for _, node := range out.Nodes {
			text, secCount := guard.RedactSecrets(strings.TrimSpace(node.SummaryText))
			if secCount > 0 {
				appendCompileLog(paths, nowMs, "secret_redacted", map[string]any{
					"stage": "fold_trunk_l0", "day": k.day, "domain": k.domain, "count": secCount,
				})
			}
			text = truncateRunes(text, cfg.Quotas.TrunkL0MaxRunes)
			if text == "" {
				continue
			}

			anchors := sanitizeTrunkAnchors(node.Anchors, node.CoveredIDs, noteAnchorMap, allLeafAnchors)
			newID, err := store.InsertTrunkNode(ctx, tx, cfg, store.TrunkNodeInput{
				Level:       0,
				Kind:        "entry",
				Domain:      k.domain,
				DayLocal:    k.day,
				OccurredAt:  maxOccurred,
				CoversFrom:  k.day,
				CoversTo:    k.day,
				SummaryText: text,
				Anchors:     anchors,
				CoveredIDs:  node.CoveredIDs,
				AuthorModel: authorModel,
				CreatedAt:   nowMs,
			})
			if err != nil {
				_ = tx.Rollback()
				return st, err
			}
			if firstNewID == "" {
				firstNewID = newID
			}
			insertedAny = true
		}

		if !insertedAny {
			_ = tx.Rollback()
			continue
		}

		// Atomically supersede all prior L0s for (day_local, domain) in the same transaction.
		for _, old := range oldL0s {
			if _, err := tx.ExecContext(ctx, `
UPDATE trunk_nodes SET superseded_by = ? WHERE id = ? AND superseded_by IS NULL;`, firstNewID, old.id); err != nil {
				_ = tx.Rollback()
				return st, err
			}
			if old.foldedInto != "" {
				if err := invalidateParentFold(ctx, tx, old.foldedInto); err != nil {
					_ = tx.Rollback()
					return st, err
				}
			}
		}

		if _, err := store.BumpRev(ctx, tx); err != nil {
			_ = tx.Rollback()
			return st, err
		}
		if err := tx.Commit(); err != nil {
			return st, err
		}
		st.L0Folded++
		st.StateDirty = true
	}

	return st, nil
}

func foldWeeklyL1(
	ctx context.Context,
	w *store.Writer,
	paths config.Paths,
	cfg *config.Config,
	gen llm.Generator,
	nowMs int64,
	res *Result,
) (int, error) {
	cutoffDay := time.UnixMilli(nowMs).In(cfg.Location()).AddDate(0, 0, -14).Format("2006-01-02")
	return foldHigherLevel(ctx, w, paths, cfg, gen, nowMs, 0, 1, cutoffDay, cfg.Quotas.TrunkL1MaxRunes, isoWeekOfDay, res)
}

func foldMonthlyL2(
	ctx context.Context,
	w *store.Writer,
	paths config.Paths,
	cfg *config.Config,
	gen llm.Generator,
	nowMs int64,
	res *Result,
) (int, error) {
	cutoffDay := time.UnixMilli(nowMs).In(cfg.Location()).AddDate(0, 0, -90).Format("2006-01-02")
	return foldHigherLevel(ctx, w, paths, cfg, gen, nowMs, 1, 2, cutoffDay, cfg.Quotas.TrunkL2MaxRunes, monthOfDay, res)
}

func foldHigherLevel(
	ctx context.Context,
	w *store.Writer,
	paths config.Paths,
	cfg *config.Config,
	gen llm.Generator,
	nowMs int64,
	childLevel int,
	targetLevel int,
	cutoffDay string,
	maxRunes int,
	periodFn func(string) string,
	res *Result,
) (int, error) {
	type childRow struct {
		id         string
		domain     string
		dayLocal   string
		coversFrom string
		coversTo   string
		occurredAt int64
		summary    string
		anchors    []string
	}

	rows, err := w.DB().QueryContext(ctx, `
SELECT id, domain, day_local, covers_from, covers_to, occurred_at, summary_text, anchors_json
FROM trunk_nodes
WHERE level = ? AND pinned = 0 AND folded_into IS NULL AND superseded_by IS NULL AND redacted = 0 AND covers_to < ?
ORDER BY covers_from ASC, occurred_at ASC, id ASC;`, childLevel, cutoffDay)
	if err != nil {
		return 0, err
	}
	groups := make(map[periodDomainKey][]childRow)
	for rows.Next() {
		var c childRow
		var anchorsStr string
		if err := rows.Scan(&c.id, &c.domain, &c.dayLocal, &c.coversFrom, &c.coversTo, &c.occurredAt, &c.summary, &anchorsStr); err != nil {
			rows.Close()
			return 0, err
		}
		_ = json.Unmarshal([]byte(anchorsStr), &c.anchors)
		period := periodFn(c.coversTo)
		if period == "" {
			continue
		}
		k := periodDomainKey{period: period, domain: c.domain}
		groups[k] = append(groups[k], c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(groups) == 0 {
		return 0, nil
	}

	keys := make([]periodDomainKey, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].period != keys[j].period {
			return keys[i].period < keys[j].period
		}
		return keys[i].domain < keys[j].domain
	})

	foldedCount := 0
	for _, k := range keys {
		children := groups[k]
		if len(children) == 0 {
			continue
		}

		var inputs []foldInputItem
		childIDs := make([]string, 0, len(children))
		anchorByChild := make(map[string][]string, len(children))
		allLeafs := make([]string, 0, len(children))
		coversFrom := children[0].coversFrom
		coversTo := children[0].coversTo
		var maxOccurred int64

		for _, c := range children {
			childIDs = append(childIDs, c.id)
			if c.coversFrom < coversFrom {
				coversFrom = c.coversFrom
			}
			if c.coversTo > coversTo {
				coversTo = c.coversTo
			}
			if c.occurredAt > maxOccurred {
				maxOccurred = c.occurredAt
			}
			leafs := filterValidTrunkAnchors(c.anchors)
			anchorByChild[c.id] = leafs
			for _, a := range leafs {
				if !containsString(allLeafs, a) {
					allLeafs = append(allLeafs, a)
				}
			}
			inputs = append(inputs, foldInputItem{
				ID:          c.id,
				DayLocal:    c.coversTo,
				StatusTag:   fmt.Sprintf("L%d", childLevel),
				Summary:     c.summary,
				LeafAnchors: leafs,
			})
		}
		if len(allLeafs) == 0 {
			continue
		}

		req := buildFoldTrunkRequest(targetLevel, k.domain, k.period, maxRunes, inputs)
		resp, err := gen.GenerateJSON(ctx, req)
		if err == nil || resp.InputTokens > 0 || resp.OutputTokens > 0 {
			recordLLMUsage(paths, nowMs, fmt.Sprintf("fold_trunk_l%d", targetLevel), cfg.LLM.Model, resp, res)
		}
		if err != nil {
			if ctx.Err() != nil {
				return foldedCount, ctx.Err()
			}
			if llm.IsTransientOrQuotaError(err) {
				return foldedCount, &llmAbort{task: req.TaskName, cause: err}
			}
			detail, _ := guard.RedactSecrets(err.Error())
			appendCompileLog(paths, nowMs, "fold_trunk_error", map[string]any{
				"level": targetLevel, "period": k.period, "domain": k.domain, "error": detail,
			})
			continue
		}

		var out foldTrunkOutput
		if err := json.Unmarshal(resp.RawJSON, &out); err != nil || len(out.Nodes) == 0 {
			continue
		}

		node := out.Nodes[0]
		text, secCount := guard.RedactSecrets(strings.TrimSpace(node.SummaryText))
		if secCount > 0 {
			appendCompileLog(paths, nowMs, "secret_redacted", map[string]any{
				"stage": fmt.Sprintf("fold_trunk_l%d", targetLevel), "period": k.period, "domain": k.domain, "count": secCount,
			})
		}
		text = truncateRunes(text, maxRunes)
		if text == "" {
			continue
		}
		anchors := sanitizeTrunkAnchors(node.Anchors, childIDs, anchorByChild, allLeafs)
		authorModel := resp.ModelID
		if authorModel == "" {
			authorModel = cfg.LLM.Model
		}
		if authorModel == "" {
			authorModel = "compiler"
		}

		tx, err := w.DB().BeginTx(ctx, nil)
		if err != nil {
			return foldedCount, err
		}
		newID, err := store.InsertTrunkNode(ctx, tx, cfg, store.TrunkNodeInput{
			Level:       targetLevel,
			Kind:        "fold",
			Domain:      k.domain,
			DayLocal:    coversTo,
			OccurredAt:  maxOccurred,
			CoversFrom:  coversFrom,
			CoversTo:    coversTo,
			SummaryText: text,
			Anchors:     anchors,
			CoveredIDs:  childIDs,
			AuthorModel: authorModel,
			CreatedAt:   nowMs,
		})
		if err != nil {
			_ = tx.Rollback()
			return foldedCount, err
		}
		for _, cid := range childIDs {
			if _, err := tx.ExecContext(ctx, `UPDATE trunk_nodes SET folded_into = ? WHERE id = ?;`, newID, cid); err != nil {
				_ = tx.Rollback()
				return foldedCount, err
			}
		}
		if _, err := store.BumpRev(ctx, tx); err != nil {
			_ = tx.Rollback()
			return foldedCount, err
		}
		if err := tx.Commit(); err != nil {
			return foldedCount, err
		}
		foldedCount++
	}
	return foldedCount, nil
}

// invalidateParentFold unfolds innocent sibling children of parentID and marks parentID superseded
// so subsequent L1/L2 passes cleanly re-fold the updated children.
func invalidateParentFold(ctx context.Context, tx *sql.Tx, parentID string) error {
	if parentID == "" {
		return nil
	}
	var grandParent string
	_ = tx.QueryRowContext(ctx, `SELECT COALESCE(folded_into, '') FROM trunk_nodes WHERE id = ?`, parentID).Scan(&grandParent)
	if _, err := tx.ExecContext(ctx, `UPDATE trunk_nodes SET folded_into = NULL WHERE folded_into = ? AND redacted = 0;`, parentID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE trunk_nodes SET superseded_by = 're_folded' WHERE id = ? AND superseded_by IS NULL AND redacted = 0;`, parentID); err != nil {
		return err
	}
	if grandParent != "" {
		return invalidateParentFold(ctx, tx, grandParent)
	}
	return nil
}

func filterValidTrunkAnchors(anchors []string) []string {
	var out []string
	for _, a := range anchors {
		if guard.ValidateTrunkAnchor(a) == nil && !containsString(out, a) {
			out = append(out, a)
		}
	}
	return out
}

func sanitizeTrunkAnchors(modelAnchors, coveredIDs []string, byID map[string][]string, fallbackPool []string) []string {
	var out []string
	for _, a := range modelAnchors {
		if containsString(fallbackPool, a) && guard.ValidateTrunkAnchor(a) == nil && !containsString(out, a) {
			out = append(out, a)
		}
	}
	if len(out) == 0 {
		for _, cid := range coveredIDs {
			for _, a := range byID[cid] {
				if !containsString(out, a) {
					out = append(out, a)
				}
				if len(out) >= 3 {
					return out
				}
			}
		}
	}
	if len(out) == 0 && len(fallbackPool) > 0 {
		out = append(out, fallbackPool[0])
	}
	return out
}

func isoWeekOfDay(day string) string {
	t, err := time.Parse("2006-01-02", day)
	if err != nil {
		return ""
	}
	yr, wk := t.ISOWeek()
	return fmt.Sprintf("%04d-W%02d", yr, wk)
}

func monthOfDay(day string) string {
	if len(day) < 7 {
		return ""
	}
	return day[:7]
}
