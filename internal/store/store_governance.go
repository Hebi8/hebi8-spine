package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/guard"
)

var noteRefPattern = regexp.MustCompile(`note://([A-Za-z0-9_-]+)`)

func loadRedactedNoteIDs(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}) (map[string]bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT id FROM event_notes WHERE redacted = 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

func findRedactedNoteRefs(content string, redacted map[string]bool) []string {
	if len(redacted) == 0 || !strings.Contains(content, "note://") {
		return nil
	}
	matches := noteRefPattern.FindAllStringSubmatch(content, -1)
	var hits []string
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		id := m[1]
		if redacted[id] && !slices.Contains(hits, id) {
			hits = append(hits, id)
		}
	}
	return hits
}

// MarkInput holds fields for UpsertMark.
type MarkInput struct {
	TriggerKey     string
	MatchTokens    string
	Valence        float64
	HitCount       int
	HalfLifeDays   float64
	Lesson         string
	IsSelfFriction bool
	LastHitAt      int64
	Anchors        []string
}

// UpsertMark normalizes trigger_key, merges with existing marks when Jaccard(match_tokens) >= 0.5,
// and validates quotas, anchors, and secrets.
func UpsertMark(ctx context.Context, tx *sql.Tx, cfg *config.Config, in MarkInput) (string, error) {
	in.TriggerKey = guard.NormalizeTriggerKey(in.TriggerKey)
	if in.TriggerKey == "" {
		return "", fmt.Errorf("marks.trigger_key must not be empty")
	}
	if err := guard.ValidateRuneCount("marks.lesson", in.Lesson, cfg.Quotas.MarkLessonMaxRunes); err != nil {
		return "", err
	}
	if err := guard.ValidateNoSecrets("marks.lesson", in.Lesson); err != nil {
		return "", err
	}
	if err := guard.ValidateNoSecrets("marks.match_tokens", in.MatchTokens); err != nil {
		return "", err
	}
	if len(in.Anchors) == 0 {
		return "", fmt.Errorf("marks requires at least one provenance anchor")
	}
	for _, a := range in.Anchors {
		if err := guard.ValidateAnchor(a, false); err != nil {
			return "", fmt.Errorf("marks.anchors: %w", err)
		}
	}
	if in.HitCount <= 0 {
		in.HitCount = 1
	}
	if in.HalfLifeDays <= 0 {
		in.HalfLifeDays = 45.0
	}
	if in.LastHitAt <= 0 {
		in.LastHitAt = time.Now().UnixMilli()
	}

	// Check Jaccard >= 0.5 auto-merge against existing marks if exact key does not match.
	inTokens := guard.ParseMatchTokens(in.MatchTokens)
	targetKey := in.TriggerKey
	var existingTokens []string
	var existingAnchors []string
	var existingHits int
	foundExisting := false

	rows, err := tx.QueryContext(ctx, `SELECT trigger_key, match_tokens, hit_count, anchors_json FROM marks`)
	if err != nil {
		return "", err
	}
	type rowData struct {
		key     string
		tokens  string
		hits    int
		anchors string
	}
	var allMarks []rowData
	for rows.Next() {
		var rd rowData
		if err := rows.Scan(&rd.key, &rd.tokens, &rd.hits, &rd.anchors); err != nil {
			rows.Close()
			return "", err
		}
		allMarks = append(allMarks, rd)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", err
	}

	bestSim := 0.0
	for _, rd := range allMarks {
		if rd.key == in.TriggerKey {
			targetKey = rd.key
			existingTokens = guard.ParseMatchTokens(rd.tokens)
			existingHits = rd.hits
			_ = json.Unmarshal([]byte(rd.anchors), &existingAnchors)
			foundExisting = true
			break
		}
		toks := guard.ParseMatchTokens(rd.tokens)
		sim := guard.TokenJaccard(inTokens, toks)
		if sim >= 0.5 && sim > bestSim {
			bestSim = sim
			targetKey = rd.key
			existingTokens = toks
			existingHits = rd.hits
			_ = json.Unmarshal([]byte(rd.anchors), &existingAnchors)
			foundExisting = true
		}
	}

	mergedTokens := mergeUniqueStrings(existingTokens, inTokens)
	mergedAnchors := mergeUniqueStrings(existingAnchors, in.Anchors)
	anchorsJSON, err := json.Marshal(mergedAnchors)
	if err != nil {
		return "", err
	}
	selfFrictionInt := 0
	if in.IsSelfFriction {
		selfFrictionInt = 1
	}

	if foundExisting {
		newHits := existingHits + in.HitCount
		if len(in.Anchors) > 0 && len(mergedAnchors) == len(existingAnchors) {
			newHits = existingHits
		}
		_, err = tx.ExecContext(ctx, `
UPDATE marks
SET match_tokens = ?,
    valence = ?,
    hit_count = ?,
    half_life_days = ?,
    lesson = ?,
    is_self_friction = CASE WHEN is_self_friction = 1 OR ? = 1 THEN 1 ELSE 0 END,
    last_hit_at = CASE WHEN ? > last_hit_at THEN ? ELSE last_hit_at END,
    anchors_json = ?
WHERE trigger_key = ?;`,
			strings.Join(mergedTokens, ","), in.Valence, newHits, in.HalfLifeDays,
			in.Lesson, selfFrictionInt, in.LastHitAt, in.LastHitAt, string(anchorsJSON), targetKey,
		)
		if err != nil {
			return "", fmt.Errorf("update merged mark %q: %w", targetKey, err)
		}
		return targetKey, nil
	}

	_, err = tx.ExecContext(ctx, `
INSERT INTO marks (
  trigger_key, match_tokens, valence, hit_count, half_life_days,
  lesson, is_self_friction, last_hit_at, anchors_json
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?);`,
		targetKey, strings.Join(mergedTokens, ","), in.Valence, in.HitCount, in.HalfLifeDays,
		in.Lesson, selfFrictionInt, in.LastHitAt, string(anchorsJSON),
	)
	if err != nil {
		return "", fmt.Errorf("insert mark %q: %w", targetKey, err)
	}
	return targetKey, nil
}

func mergedAnchorJSON(existing string, anchors []string) (string, error) {
	if len(anchors) == 0 {
		return "", errors.New("at least one provenance anchor is required")
	}
	for _, a := range anchors {
		if err := guard.ValidateAnchor(a, false); err != nil {
			return "", err
		}
	}
	var previous []string
	if err := json.Unmarshal([]byte(existing), &previous); err != nil {
		return "", err
	}
	raw, err := json.Marshal(mergeUniqueStrings(previous, anchors))
	return string(raw), err
}

// UpgradeMark refines an existing mechanism without recording an additional hit.
func UpgradeMark(ctx context.Context, tx *sql.Tx, cfg *config.Config, in MarkInput) error {
	key := guard.NormalizeTriggerKey(in.TriggerKey)
	if key == "" || strings.TrimSpace(in.Lesson) == "" || in.HalfLifeDays <= 0 {
		return errors.New("mark upgrade requires a key, lesson and positive half_life_days")
	}
	if err := guard.ValidateRuneCount("marks.lesson", in.Lesson, cfg.Quotas.MarkLessonMaxRunes); err != nil {
		return err
	}
	if err := guard.ValidateNoSecrets("marks.lesson", in.Lesson); err != nil {
		return err
	}
	if err := guard.ValidateNoSecrets("marks.match_tokens", in.MatchTokens); err != nil {
		return err
	}
	tokens := guard.ParseMatchTokens(in.MatchTokens)
	if len(tokens) == 0 {
		return errors.New("marks.match_tokens must not be empty")
	}
	var existing string
	if err := tx.QueryRowContext(ctx, `SELECT anchors_json FROM marks WHERE trigger_key=?`, key).Scan(&existing); err != nil {
		return fmt.Errorf("load mark for upgrade: %w", err)
	}
	merged, err := mergedAnchorJSON(existing, in.Anchors)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE marks SET match_tokens=?, lesson=?, half_life_days=?,
  is_self_friction=?, anchors_json=? WHERE trigger_key=?`,
		strings.Join(tokens, ","), in.Lesson, in.HalfLifeDays, in.IsSelfFriction, merged, key)
	return err
}

// UpsertCoreFile updates self.md or counterpart.md (and writes a core_diffs audit row),
// or performs one-time initialization of root.md if not yet initialized.
func UpsertCoreFile(ctx context.Context, tx *sql.Tx, cfg *config.Config, name, content string, evidenceAnchors []string, authorModel string, nowMs int64) (bool, error) {
	if err := guard.ValidateCoreFile(name, content, cfg.Quotas); err != nil {
		return false, err
	}
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	sum := sha256Hex(content)

	var prevContent string
	exists := true
	err := tx.QueryRowContext(ctx, `SELECT content FROM core_files WHERE name = ?`, name).Scan(&prevContent)
	if errors.Is(err, sql.ErrNoRows) {
		exists = false
	} else if err != nil {
		return false, err
	}

	if name == "root.md" {
		if exists {
			return false, fmt.Errorf("core root.md is immutable once initialized")
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO core_files (name, content, sha256, updated_at) VALUES ('root.md', ?, ?, ?)`,
			content, sum, nowMs,
		); err != nil {
			return false, fmt.Errorf("insert root.md: %w", err)
		}
		if err := SetMeta(ctx, tx, "root_sha256", sum); err != nil {
			return false, err
		}
		return true, nil
	}

	if authorModel == "" {
		authorModel = "human"
	}
	var taintVal string
	hasTaint := tx.QueryRowContext(ctx, `SELECT v FROM meta WHERE k = ?`, "core_taint:"+name).Scan(&taintVal) == nil && taintVal != ""
	hasCLIEvidence := false
	for _, a := range evidenceAnchors {
		if strings.HasPrefix(strings.TrimSpace(a), "cli://") {
			hasCLIEvidence = true
			break
		}
	}
	if hasTaint && (authorModel != "human" || !hasCLIEvidence) {
		return false, fmt.Errorf("core file %s has unresolved redaction taint; human h8s core edit required", name)
	}

	redacted, err := loadRedactedNoteIDs(ctx, tx)
	if err != nil {
		return false, err
	}
	if hits := findRedactedNoteRefs(content, redacted); len(hits) > 0 {
		return false, fmt.Errorf("core file %s references redacted note://%s", name, hits[0])
	}

	if exists && prevContent == content && !hasTaint {
		return false, nil
	}
	if len(evidenceAnchors) == 0 {
		return false, fmt.Errorf("core_diffs requires at least one evidence anchor for %s", name)
	}
	for _, a := range evidenceAnchors {
		if err := guard.ValidateAnchor(a, false); err != nil {
			return false, fmt.Errorf("core_diffs evidence anchor: %w", err)
		}
		if hits := findRedactedNoteRefs(a, redacted); len(hits) > 0 {
			return false, fmt.Errorf("core_diffs evidence anchor references redacted note://%s", hits[0])
		}
	}

	if _, err := tx.ExecContext(ctx, `
INSERT INTO core_files (name, content, sha256, updated_at)
VALUES (?, ?, ?, ?)
ON CONFLICT(name) DO UPDATE SET
  content    = excluded.content,
  sha256     = excluded.sha256,
  updated_at = excluded.updated_at;`,
		name, content, sum, nowMs,
	); err != nil {
		return false, fmt.Errorf("upsert core_files %s: %w", name, err)
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE k = ?`, "core_taint:"+name); err != nil {
		return false, err
	}

	diffBase := stripRedactedCoreLines(prevContent, redacted)
	changedLines := guard.ChangedLineCount(diffBase, content)
	if changedLines < 1 {
		changedLines = 1
	}
	diffText := guard.BuildSimpleUnifiedDiff(name, diffBase, content)
	anchorsJSON, err := json.Marshal(evidenceAnchors)
	if err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO core_diffs (
  target_file, changed_lines, unified_diff, evidence_anchors_json, author_model, created_at
) VALUES (?, ?, ?, ?, ?, ?);`,
		name, changedLines, diffText, string(anchorsJSON), authorModel, nowMs,
	); err != nil {
		return false, fmt.Errorf("insert core_diffs for %s: %w", name, err)
	}
	return true, nil
}

// ThreadInput holds fields for InsertThread.
type ThreadInput struct {
	ID          string
	Domain      string
	Curiosity   string
	Expectation string
	FalsifyIf   string
	Heat        float64
	OpenedAt    int64
	UpdatedAt   int64
	Anchors     []string
}

// InsertThread validates quotas/secrets/anchors and inserts an open thread.
func InsertThread(ctx context.Context, tx *sql.Tx, cfg *config.Config, in ThreadInput) (string, error) {
	if !cfg.HasDomain(in.Domain) {
		return "", fmt.Errorf("threads.domain %q is not in configured domains %v", in.Domain, cfg.Domains)
	}
	if strings.TrimSpace(in.Curiosity) == "" || strings.TrimSpace(in.Expectation) == "" || strings.TrimSpace(in.FalsifyIf) == "" {
		return "", errors.New("threads.curiosity, expectation and falsify_if must not be empty")
	}
	if in.Heat < 0 || in.Heat > 1 {
		return "", errors.New("threads.heat must be in [0,1]")
	}
	if err := guard.ValidateRuneCount("threads.curiosity", in.Curiosity, cfg.Quotas.ThreadFieldMaxRunes); err != nil {
		return "", err
	}
	if err := guard.ValidateRuneCount("threads.expectation", in.Expectation, cfg.Quotas.ThreadFieldMaxRunes); err != nil {
		return "", err
	}
	if err := guard.ValidateRuneCount("threads.falsify_if", in.FalsifyIf, cfg.Quotas.ThreadFieldMaxRunes); err != nil {
		return "", err
	}
	for f, v := range map[string]string{
		"curiosity":   in.Curiosity,
		"expectation": in.Expectation,
		"falsify_if":  in.FalsifyIf,
	} {
		if err := guard.ValidateNoSecrets("threads."+f, v); err != nil {
			return "", err
		}
	}
	if len(in.Anchors) == 0 {
		return "", fmt.Errorf("threads requires at least one provenance anchor")
	}
	for _, a := range in.Anchors {
		if err := guard.ValidateAnchor(a, false); err != nil {
			return "", err
		}
	}
	var openCount int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM threads WHERE status = 'open'`).Scan(&openCount); err != nil {
		return "", err
	}
	if cfg.Quotas.ThreadOpenMaxCount > 0 && openCount >= cfg.Quotas.ThreadOpenMaxCount {
		return "", fmt.Errorf("threads open quota exceeded: %d >= max %d", openCount, cfg.Quotas.ThreadOpenMaxCount)
	}
	if in.OpenedAt <= 0 {
		in.OpenedAt = time.Now().UnixMilli()
	}
	if in.UpdatedAt <= 0 {
		in.UpdatedAt = in.OpenedAt
	}
	if strings.TrimSpace(in.ID) == "" {
		in.ID = "th_" + randomHex(6)
	}
	anchorsJSON, err := json.Marshal(in.Anchors)
	if err != nil {
		return "", err
	}
	_, err = tx.ExecContext(ctx, `
INSERT INTO threads (
  id, domain, status, curiosity, expectation, falsify_if, heat, opened_at, updated_at, anchors_json
) VALUES (?, ?, 'open', ?, ?, ?, ?, ?, ?, ?);`,
		in.ID, in.Domain, in.Curiosity, in.Expectation, in.FalsifyIf, in.Heat, in.OpenedAt, in.UpdatedAt, string(anchorsJSON),
	)
	if err != nil {
		return "", fmt.Errorf("insert thread %q: %w", in.ID, err)
	}
	return in.ID, nil
}

// ThreadUpdateInput carries new evidence for an open thread.
type ThreadUpdateInput struct {
	ID             string
	Status         string
	Heat           float64
	ResolutionNote string
	Anchors        []string
	UpdatedAt      int64
}

// UpdateThread merges evidence and resolves, suspends or reweights an open thread.
func UpdateThread(ctx context.Context, tx *sql.Tx, cfg *config.Config, in ThreadUpdateInput) error {
	switch in.Status {
	case "open", "confirmed", "falsified", "dormant":
	default:
		return errors.New("invalid thread status")
	}
	if in.Heat < 0 || in.Heat > 1 {
		return errors.New("threads.heat must be in [0,1]")
	}
	if err := guard.ValidateRuneCount("threads.resolution_note", in.ResolutionNote, cfg.Quotas.ThreadResolutionMaxRunes); err != nil {
		return err
	}
	if err := guard.ValidateNoSecrets("threads.resolution_note", in.ResolutionNote); err != nil {
		return err
	}
	var existing string
	if err := tx.QueryRowContext(ctx, `SELECT anchors_json FROM threads WHERE id=? AND status='open'`, in.ID).Scan(&existing); err != nil {
		return fmt.Errorf("load open thread: %w", err)
	}
	merged, err := mergedAnchorJSON(existing, in.Anchors)
	if err != nil {
		return err
	}
	if in.UpdatedAt <= 0 {
		in.UpdatedAt = time.Now().UnixMilli()
	}
	var resolvedAt *int64
	if in.Status == "confirmed" || in.Status == "falsified" {
		resolvedAt = &in.UpdatedAt
	}
	_, err = tx.ExecContext(ctx, `UPDATE threads SET status=?, heat=?, resolution_note=?, anchors_json=?,
  updated_at=?, resolved_at=? WHERE id=? AND status='open'`,
		in.Status, in.Heat, in.ResolutionNote, merged, in.UpdatedAt, resolvedAt, in.ID)
	return err
}

// ProposalInput holds fields for InsertProposal.
type ProposalInput struct {
	ID          string
	Domain      string
	Kind        string
	Reason      string
	TargetKey   string
	Summary     string
	PayloadJSON string
	Anchors     []string
	CreatedAt   int64
}

// InsertProposal validates quotas/cooling/secrets/anchors and inserts a pending proposal.
func InsertProposal(ctx context.Context, tx *sql.Tx, cfg *config.Config, in ProposalInput) (string, error) {
	if !cfg.HasDomain(in.Domain) {
		return "", fmt.Errorf("proposals.domain %q is not in configured domains %v", in.Domain, cfg.Domains)
	}
	if err := guard.ValidateRuneCount("proposals.summary", in.Summary, cfg.Quotas.ProposalSummaryMaxRunes); err != nil {
		return "", err
	}
	if err := guard.ValidateNoSecrets("proposals.summary", in.Summary); err != nil {
		return "", err
	}
	if err := guard.ValidateNoSecrets("proposals.payload_json", in.PayloadJSON); err != nil {
		return "", err
	}
	if len(in.Anchors) == 0 {
		return "", fmt.Errorf("proposals requires at least one provenance anchor")
	}
	for _, a := range in.Anchors {
		if err := guard.ValidateAnchor(a, false); err != nil {
			return "", err
		}
	}
	if in.CreatedAt <= 0 {
		in.CreatedAt = time.Now().UnixMilli()
	}
	var pendingCount int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM proposals WHERE status = 'pending'`).Scan(&pendingCount); err != nil {
		return "", err
	}
	if cfg.Quotas.ProposalPendingMaxCount > 0 && pendingCount >= cfg.Quotas.ProposalPendingMaxCount {
		return "", fmt.Errorf("proposals pending quota exceeded: %d >= max %d", pendingCount, cfg.Quotas.ProposalPendingMaxCount)
	}
	if in.TargetKey != "" {
		var pendingTarget int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM proposals WHERE target_key = ? AND status = 'pending'`, in.TargetKey,
		).Scan(&pendingTarget); err != nil {
			return "", err
		}
		if pendingTarget > 0 {
			return "", fmt.Errorf("proposal target_key %q already has a pending proposal", in.TargetKey)
		}
	}
	// 7-day reject cooldown for same target_key
	if in.TargetKey != "" && cfg.Quotas.ProposalRejectCooldownDays > 0 {
		cutoff := in.CreatedAt - int64(cfg.Quotas.ProposalRejectCooldownDays)*86400000
		var recentReject int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM proposals WHERE target_key = ? AND status = 'rejected' AND resolved_at > ?`,
			in.TargetKey, cutoff,
		).Scan(&recentReject); err != nil {
			return "", err
		}
		if recentReject > 0 {
			return "", fmt.Errorf("proposal target_key %q is in %d-day rejection cooldown", in.TargetKey, cfg.Quotas.ProposalRejectCooldownDays)
		}
	}
	if strings.TrimSpace(in.PayloadJSON) == "" {
		in.PayloadJSON = "{}"
	}
	if strings.TrimSpace(in.ID) == "" {
		in.ID = "prop_" + time.UnixMilli(in.CreatedAt).In(cfg.Location()).Format("20060102") + "_" + randomHex(4)
	}
	anchorsJSON, err := json.Marshal(in.Anchors)
	if err != nil {
		return "", err
	}
	_, err = tx.ExecContext(ctx, `
INSERT INTO proposals (
  id, domain, kind, reason, target_key, summary, payload_json, anchors_json, status, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?);`,
		in.ID, in.Domain, in.Kind, in.Reason, in.TargetKey, in.Summary, in.PayloadJSON, string(anchorsJSON), in.CreatedAt,
	)
	if err != nil {
		return "", fmt.Errorf("insert proposal %q: %w", in.ID, err)
	}
	return in.ID, nil
}

// RulePayload is the canonical payload of a rule_add or rule_update proposal.
type RulePayload struct {
	Category    string `json:"category"`
	ScopeFilter string `json:"scope_filter"`
	Statement   string `json:"statement"`
	Premise     string `json:"premise"`
}

// ValidateProposalTarget checks a rule's identity both at proposal creation and
// on approval, before applying the human verdict to a possibly changed slot.
func ValidateProposalTarget(ctx context.Context, tx *sql.Tx, kind, target, domain string, createdAt int64) error {
	if kind == "manual_tune" {
		return nil
	}
	var active bool
	var decidedAt int64
	var currentDomain string
	err := tx.QueryRowContext(ctx, `SELECT active, decided_at, domain FROM slot_rules WHERE slot_key=?`, target).Scan(&active, &decidedAt, &currentDomain)
	if errors.Is(err, sql.ErrNoRows) {
		if kind == "rule_add" {
			return nil
		}
		return errors.New("proposal target does not exist")
	}
	if err != nil {
		return err
	}
	if kind == "rule_add" {
		if !active && decidedAt <= createdAt {
			return nil
		}
		return errors.New("proposal target already exists")
	}
	if !active || decidedAt > createdAt || currentDomain != domain {
		return errors.New("proposal target is inactive, changed or in a different domain")
	}
	return nil
}

// ResolveProposal approves or rejects a pending proposal atomically inside tx, checking expected_created_at.
func ResolveProposal(ctx context.Context, tx *sql.Tx, cfg *config.Config, targetID, verdict string, expectedCreatedAt int64, note, resolutionAnchor string, resolvedAt int64) error {
	if verdict != "approve" && verdict != "reject" {
		return fmt.Errorf("invalid proposal verdict %q (expected approve|reject)", verdict)
	}
	if expectedCreatedAt <= 0 {
		return fmt.Errorf("expected_created_at must be > 0")
	}
	if err := guard.ValidateAuthorityAnchor(resolutionAnchor, false); err != nil {
		return err
	}
	if err := guard.ValidateRuneCount("proposals.resolution_note", note, cfg.Quotas.ProposalResolutionMaxRunes); err != nil {
		return err
	}
	if err := guard.ValidateNoSecrets("proposals.resolution_note", note); err != nil {
		return err
	}
	if resolvedAt <= 0 {
		resolvedAt = time.Now().UnixMilli()
	}

	var domain, kind, targetKey, payloadStr, status string
	var createdAt int64
	err := tx.QueryRowContext(ctx, `
SELECT domain, kind, target_key, payload_json, status, created_at
FROM proposals WHERE id = ?`, targetID).Scan(&domain, &kind, &targetKey, &payloadStr, &status, &createdAt)
	if err != nil {
		return fmt.Errorf("load proposal %q: %w", targetID, err)
	}
	if status != "pending" {
		return fmt.Errorf("proposal %q is no longer pending (status=%s)", targetID, status)
	}
	if createdAt != expectedCreatedAt {
		return fmt.Errorf("proposal %q created_at mismatch: expected %d, actual %d", targetID, expectedCreatedAt, createdAt)
	}

	newStatus := "rejected"
	if verdict == "approve" {
		newStatus = "approved"
		if err := ValidateProposalTarget(ctx, tx, kind, targetKey, domain, createdAt); err != nil {
			return err
		}
		switch kind {
		case "rule_add", "rule_update":
			var p RulePayload
			if err := json.Unmarshal([]byte(payloadStr), &p); err != nil {
				return fmt.Errorf("decode proposal payload for %q: %w", targetID, err)
			}
			applied, err := UpsertSlotRule(ctx, tx, cfg, SlotRuleInput{
				SlotKey:         targetKey,
				Domain:          domain,
				Category:        p.Category,
				ScopeFilter:     p.ScopeFilter,
				Statement:       p.Statement,
				Premise:         p.Premise,
				AuthorityAnchor: resolutionAnchor,
				DecidedAt:       resolvedAt,
			})
			if err != nil {
				return err
			}
			if !applied {
				return fmt.Errorf("proposal %q rule upsert skipped due to newer/retired slot_rule", targetID)
			}
		case "rule_retire":
			applied, err := RetractSlotRule(ctx, tx, "slot:"+targetKey, resolutionAnchor, resolvedAt)
			if err != nil {
				return err
			}
			if !applied {
				return errors.New("proposal target could not be retired")
			}
		case "manual_tune":
			// Approved and recorded; does not automatically mutate config.json.
		default:
			return fmt.Errorf("unknown proposal kind %q", kind)
		}
	}

	_, err = tx.ExecContext(ctx, `
UPDATE proposals
SET status = ?,
    resolved_at = ?,
    resolution_note = ?,
    resolution_anchor = ?
WHERE id = ?;`, newStatus, resolvedAt, note, resolutionAnchor, targetID)
	return err
}

// SessionBindingInput holds fields for UpsertSessionBinding.
type SessionBindingInput struct {
	NodeID        string
	NodeName      string
	SessionKey    string
	Host          string
	HostSessionID string
	Scope         string
	Domain        string
	ParentRef     string
	PersonaMode   string
	BoundAt       int64
}

// UpsertSessionBinding writes a session_bindings row (monotonic on bound_at).
func UpsertSessionBinding(ctx context.Context, tx *sql.Tx, cfg *config.Config, in SessionBindingInput) error {
	if !cfg.HasDomain(in.Domain) {
		return fmt.Errorf("session_bindings.domain %q is not in configured domains %v", in.Domain, cfg.Domains)
	}
	_, err := tx.ExecContext(ctx, `
INSERT INTO session_bindings (
  node_id, node_name, session_key, host, host_session_id, scope, domain, parent_ref, persona_mode, bound_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(node_id, session_key) DO UPDATE SET
  node_name       = excluded.node_name,
  host            = excluded.host,
  host_session_id = excluded.host_session_id,
  scope           = excluded.scope,
  domain          = excluded.domain,
  parent_ref      = excluded.parent_ref,
  persona_mode    = excluded.persona_mode,
  bound_at        = excluded.bound_at
WHERE excluded.bound_at > session_bindings.bound_at OR
      (excluded.bound_at = session_bindings.bound_at AND session_bindings.persona_mode <> 'off');`,
		in.NodeID, in.NodeName, in.SessionKey, in.Host, in.HostSessionID,
		in.Scope, in.Domain, in.ParentRef, in.PersonaMode, in.BoundAt,
	)
	return err
}

// RecordProcessedOp writes a terminal reconciliation entry to processed_ops (idempotent).
func RecordProcessedOp(ctx context.Context, tx *sql.Tx, opID, kind, status, reason string, processedAt int64) error {
	_, err := tx.ExecContext(ctx, `
INSERT INTO processed_ops (op_id, kind, status, reason, processed_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT(op_id) DO NOTHING;`, opID, kind, status, reason, processedAt)
	return err
}

// ExpireDynamicTables runs Stage 0 deterministic anti-entropy expiration on open_works, proposals, and threads.
func ExpireDynamicTables(ctx context.Context, tx *sql.Tx, cfg *config.Config, nowMs int64) (bool, error) {
	changed := false
	if cfg.Quotas.OpenWorkAutoDoneDays > 0 {
		cutoff := nowMs - int64(cfg.Quotas.OpenWorkAutoDoneDays)*86400000
		res, err := tx.ExecContext(ctx, `UPDATE open_works SET status = 'done' WHERE status = 'open' AND updated_at < ?`, cutoff)
		if err != nil {
			return false, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			changed = true
		}
	}
	if cfg.Quotas.ProposalExpireDays > 0 {
		cutoff := nowMs - int64(cfg.Quotas.ProposalExpireDays)*86400000
		res, err := tx.ExecContext(ctx, `UPDATE proposals SET status = 'expired', resolved_at = ? WHERE status = 'pending' AND created_at < ?`, nowMs, cutoff)
		if err != nil {
			return false, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			changed = true
		}
	}
	if cfg.Quotas.ThreadDormantDays > 0 {
		cutoff := nowMs - int64(cfg.Quotas.ThreadDormantDays)*86400000
		res, err := tx.ExecContext(ctx, `UPDATE threads SET status = 'dormant', updated_at = ? WHERE status = 'open' AND updated_at < ?`, nowMs, cutoff)
		if err != nil {
			return false, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			changed = true
		}
	}
	return changed, nil
}

// NewNoteID returns a valid note ID matching ^n_[0-9]{8}_[a-z0-9]+$.
func NewNoteID(dayLocal string) string {
	digits := strings.ReplaceAll(dayLocal, "-", "")
	if len(digits) != 8 {
		digits = time.Now().UTC().Format("20060102")
	}
	return "n_" + digits + "_" + randomHex(6)
}

// NewTrunkID returns a trunk node ID prefixed by level.
func NewTrunkID(level int, dayLocal string) string {
	digits := strings.ReplaceAll(dayLocal, "-", "")
	if len(digits) < 6 {
		digits = time.Now().UTC().Format("20060102")
	}
	prefix := "t"
	if level > 0 {
		prefix = "f"
	}
	return prefix + "_" + digits + "_" + randomHex(4)
}

func newEpoch(nowMs int64, loc *time.Location) string {
	return time.UnixMilli(nowMs).In(loc).Format("20060102") + "-" + randomHex(4)
}

func randomHex(nChars int) string {
	nBytes := (nChars + 1) / 2
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("crypto/rand failed: %v", err))
	}
	return hex.EncodeToString(b)[:nChars]
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func mergeUniqueStrings(a, b []string) []string {
	out := make([]string, 0, len(a)+len(b))
	for _, s := range a {
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	for _, s := range b {
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

func stripRedactedCoreLines(content string, redacted map[string]bool) string {
	if content == "" || len(redacted) == 0 {
		return content
	}
	var kept []string
	changed := false
	for _, line := range strings.Split(content, "\n") {
		if len(findRedactedNoteRefs(line, redacted)) > 0 {
			changed = true
			continue
		}
		kept = append(kept, line)
	}
	if !changed {
		return content
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}
