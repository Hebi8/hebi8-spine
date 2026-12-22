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
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/internal/lock"
	"github.com/Hebi8/hebi8-spine/internal/schema"
)

// SchemaVersion is the storage format supported by this build.
const SchemaVersion = schema.SchemaVersion

// Writer holds the exclusive compile.lock and single-writer handle to spine.db.
type Writer struct {
	paths config.Paths
	fl    *lock.FileLock
	db    *sql.DB
}

// WriterDSN builds the mandatory write DSN with recursive_triggers(1), foreign_keys(1),
// busy_timeout(5000), and secure_delete(1).
func WriterDSN(dbPath string) string {
	u := &url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(dbPath),
		RawQuery: "_pragma=recursive_triggers(1)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=secure_delete(1)",
	}
	return u.String()
}

// OpenWriter acquires $H8S_DATA_DIR/compile.lock before opening spine.db with single-writer PRAGMAs.
func OpenWriter(ctx context.Context, paths config.Paths) (*Writer, error) {
	if err := paths.EnsureDirs(); err != nil {
		return nil, err
	}
	fl, err := lock.AcquireExclusive(paths.CompileLock())
	if err != nil {
		return nil, fmt.Errorf("acquire compile.lock: %w", err)
	}

	dbPath := paths.SpineDB()
	db, err := sql.Open("sqlite", WriterDSN(dbPath))
	if err != nil {
		_ = fl.Close()
		return nil, fmt.Errorf("open spine.db: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	pragmas := []string{
		"PRAGMA journal_mode = WAL;",
		"PRAGMA synchronous = NORMAL;",
		"PRAGMA secure_delete = ON;",
		"PRAGMA foreign_keys = ON;",
		"PRAGMA recursive_triggers = ON;",
	}
	for _, p := range pragmas {
		if _, err := db.ExecContext(ctx, p); err != nil {
			_ = db.Close()
			_ = fl.Close()
			return nil, fmt.Errorf("exec %s: %w", p, err)
		}
	}

	// Enforce 0600 permissions on spine.db.
	_ = os.Chmod(dbPath, 0o600)

	// Verify constitutional PRAGMAs are active.
	var rt, fk int
	if err := db.QueryRowContext(ctx, "PRAGMA recursive_triggers;").Scan(&rt); err != nil || rt != 1 {
		_ = db.Close()
		_ = fl.Close()
		return nil, fmt.Errorf("recursive_triggers PRAGMA verification failed (got %d, err=%v)", rt, err)
	}
	if err := db.QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&fk); err != nil || fk != 1 {
		_ = db.Close()
		_ = fl.Close()
		return nil, fmt.Errorf("foreign_keys PRAGMA verification failed (got %d, err=%v)", fk, err)
	}

	return &Writer{paths: paths, fl: fl, db: db}, nil
}

// DB exposes the underlying writer *sql.DB (intended for store sub-operations and tests).
func (w *Writer) DB() *sql.DB { return w.db }

// Paths returns the resolved XDG paths associated with this writer.
func (w *Writer) Paths() config.Paths { return w.paths }

// Close closes spine.db and releases compile.lock.
func (w *Writer) Close() error {
	if w == nil {
		return nil
	}
	var dbErr, lockErr error
	if w.db != nil {
		dbErr = w.db.Close()
		w.db = nil
	}
	if w.fl != nil {
		lockErr = w.fl.Close()
		w.fl = nil
	}
	if dbErr != nil {
		return dbErr
	}
	return lockErr
}

// Init applies schema_version = 1 DDL, initializes meta keys, and optionally writes immutable root.md.
// When rootContent is empty, no root.md row is inserted so craft instances preserve one-time upgrade ability.
func (w *Writer) Init(ctx context.Context, cfg *config.Config, rootContent string, nowMs int64) error {
	if err := schema.Apply(ctx, w.db); err != nil {
		return err
	}
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}

	tx, err := w.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var existingRev string
	hadRev := tx.QueryRowContext(ctx, `SELECT v FROM meta WHERE k = 'rev'`).Scan(&existingRev) == nil

	if err := setMetaIfMissing(ctx, tx, "schema_version", strconv.Itoa(schema.SchemaVersion)); err != nil {
		return err
	}
	if err := setMetaIfMissing(ctx, tx, "min_reader_version", strconv.Itoa(schema.MinReaderVersion)); err != nil {
		return err
	}
	if err := setMetaIfMissing(ctx, tx, "epoch", newEpoch(nowMs, cfg.Location())); err != nil {
		return err
	}
	if err := setMetaIfMissing(ctx, tx, "rev", "1"); err != nil {
		return err
	}
	if err := setMetaIfMissing(ctx, tx, "last_iteration_at", "0"); err != nil {
		return err
	}
	if err := setMetaIfMissing(ctx, tx, "stage2_fail_streak", "0"); err != nil {
		return err
	}
	if err := setMetaIfMissing(ctx, tx, "stage2_backoff_until", "0"); err != nil {
		return err
	}

	if strings.TrimSpace(rootContent) != "" {
		if err := guard.ValidateCoreFile("root.md", rootContent, cfg.Quotas); err != nil {
			return err
		}
		sum := sha256Hex(rootContent)
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO core_files (name, content, sha256, updated_at) VALUES ('root.md', ?, ?, ?)`,
			rootContent, sum, nowMs,
		); err != nil {
			return fmt.Errorf("insert core_files root.md: %w", err)
		}
		if err := SetMeta(ctx, tx, "root_sha256", sum); err != nil {
			return err
		}
		if hadRev {
			if _, err := BumpRev(ctx, tx); err != nil {
				return err
			}
		}
	}

	return tx.Commit()
}

func setMetaIfMissing(ctx context.Context, tx *sql.Tx, k, v string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO meta (k, v) VALUES (?, ?) ON CONFLICT(k) DO NOTHING`, k, v)
	return err
}

// SetMeta stores a compiler metadata value in the caller's transaction.
func SetMeta(ctx context.Context, tx *sql.Tx, k, v string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO meta (k, v) VALUES (?, ?) ON CONFLICT(k) DO UPDATE SET v = excluded.v`, k, v)
	return err
}

// IsInitialized reports whether spine.db already has the meta table and schema_version key.
func (w *Writer) IsInitialized(ctx context.Context) (bool, error) {
	var one int
	err := w.db.QueryRowContext(ctx, `SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'meta'`).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_, ok, err := w.GetMeta(ctx, "schema_version")
	return ok, err
}

// GetMeta retrieves a value from the meta table.
func (w *Writer) GetMeta(ctx context.Context, k string) (string, bool, error) {
	var v string
	err := w.db.QueryRowContext(ctx, `SELECT v FROM meta WHERE k = ?`, k).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return v, true, nil
}

// BumpRev increments meta['rev'] inside tx and returns the new revision.
func BumpRev(ctx context.Context, tx *sql.Tx) (int64, error) {
	var curStr string
	err := tx.QueryRowContext(ctx, `SELECT v FROM meta WHERE k = 'rev'`).Scan(&curStr)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	cur, _ := strconv.ParseInt(curStr, 10, 64)
	next := cur + 1
	if err := SetMeta(ctx, tx, "rev", strconv.FormatInt(next, 10)); err != nil {
		return 0, err
	}
	return next, nil
}

// SlotRuleInput holds fields for UpsertSlotRule.
type SlotRuleInput struct {
	SlotKey         string
	Domain          string
	Category        string
	ScopeFilter     string
	Statement       string
	Premise         string
	AuthorityAnchor string
	DecidedAt       int64
}

// ValidateSlotRuleContent checks the same candidate for a proposed or authorized
// write. Only an actual upsert requires a human authority anchor and timestamp.
func ValidateSlotRuleContent(ctx context.Context, tx *sql.Tx, cfg *config.Config, in SlotRuleInput) error {
	in.SlotKey = strings.TrimSpace(in.SlotKey)
	if in.SlotKey == "" {
		return fmt.Errorf("slot_rules.slot_key must not be empty")
	}
	if !cfg.HasDomain(in.Domain) {
		return fmt.Errorf("slot_rules.domain %q is not in configured domains %v", in.Domain, cfg.Domains)
	}
	switch in.Category {
	case "redline", "intentional", "lexicon", "preference":
	default:
		return fmt.Errorf("invalid slot_rules.category %q", in.Category)
	}
	if strings.TrimSpace(in.ScopeFilter) == "" {
		in.ScopeFilter = "*"
	}
	if err := guard.ValidateRuneCount("slot_rules.statement", in.Statement, cfg.Quotas.SlotStatementMaxRunes); err != nil {
		return err
	}
	if err := guard.ValidateRuneCount("slot_rules.premise", in.Premise, cfg.Quotas.SlotPremiseMaxRunes); err != nil {
		return err
	}
	if err := guard.ValidateSlotRuleAntiStaleness(in.Category, in.Statement, in.Premise); err != nil {
		return err
	}

	// Enforce active count quota (<= 80) and redline+intentional <= 250 tokens effective budget.
	existing, activeCount, alreadyActive, err := loadActiveSlotRulesForBudget(ctx, tx, in.SlotKey)
	if err != nil {
		return err
	}
	if !alreadyActive && cfg.Quotas.SlotActiveMaxCount > 0 && activeCount+1 > cfg.Quotas.SlotActiveMaxCount {
		return fmt.Errorf("slot_rules active count quota exceeded: %d > max %d", activeCount+1, cfg.Quotas.SlotActiveMaxCount)
	}
	if _, err := guard.ValidateRedlineBudget(cfg, existing, guard.RedlineRule{
		SlotKey:     in.SlotKey,
		Domain:      in.Domain,
		Category:    in.Category,
		ScopeFilter: in.ScopeFilter,
		Statement:   in.Statement,
		Active:      true,
	}); err != nil {
		return err
	}

	return nil
}

// UpsertSlotRule validates quotas/anchors/anti-staleness/secrets/redline-budget and executes
// the exact doc 02 §IV.2 monotonic decided_at > 0 upsert with same-ms retire precedence.
// Returns applied=false when skipped due to stale decided_at or same-ms retired rule.
func UpsertSlotRule(ctx context.Context, tx *sql.Tx, cfg *config.Config, in SlotRuleInput) (applied bool, err error) {
	in.SlotKey = strings.TrimSpace(in.SlotKey)
	if strings.TrimSpace(in.ScopeFilter) == "" {
		in.ScopeFilter = "*"
	}
	if in.DecidedAt <= 0 {
		return false, fmt.Errorf("slot_rules.decided_at must be > 0 (got %d)", in.DecidedAt)
	}
	if err := guard.ValidateAuthorityAnchor(in.AuthorityAnchor, false); err != nil {
		return false, err
	}
	if err := ValidateSlotRuleContent(ctx, tx, cfg, in); err != nil {
		return false, err
	}
	var oldDomain, oldText string
	err = tx.QueryRowContext(ctx, "SELECT domain, statement FROM slot_rules WHERE slot_key=?", in.SlotKey).Scan(&oldDomain, &oldText)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	res, err := tx.ExecContext(ctx, `
INSERT INTO slot_rules (
  slot_key, domain, category, scope_filter, statement, premise,
  previous_statement, authority_anchor, decided_at, active
) VALUES (?, ?, ?, ?, ?, ?, NULL, ?, ?, 1)
ON CONFLICT(slot_key) DO UPDATE SET
  previous_statement = CASE
    WHEN excluded.domain <> slot_rules.domain THEN NULL
    WHEN excluded.statement <> slot_rules.statement THEN slot_rules.statement
    ELSE slot_rules.previous_statement
  END,
  domain           = excluded.domain,
  category         = excluded.category,
  scope_filter     = excluded.scope_filter,
  statement        = excluded.statement,
  premise          = excluded.premise,
  authority_anchor = excluded.authority_anchor,
  decided_at       = excluded.decided_at,
  active           = 1
WHERE excluded.decided_at > 0
  AND (
    excluded.decided_at > slot_rules.decided_at
    OR (excluded.decided_at = slot_rules.decided_at AND slot_rules.active = 1)
  );`,
		in.SlotKey, in.Domain, in.Category, in.ScopeFilter, in.Statement, in.Premise,
		in.AuthorityAnchor, in.DecidedAt,
	)
	if err != nil {
		return false, fmt.Errorf("upsert slot_rules %q: %w", in.SlotKey, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return false, nil
	}
	// Never attest a legacy previous_statement on an identical replay.
	if oldDomain != "" && oldDomain != in.Domain {
		_, err = tx.ExecContext(ctx, "DELETE FROM meta WHERE k=?", "slot_history:"+in.SlotKey)
	} else if oldDomain == in.Domain && oldText != in.Statement {
		err = SetMeta(ctx, tx, "slot_history:"+in.SlotKey, guard.RuleHistoryDigest(oldDomain, oldText))
	}
	return true, err
}

func loadActiveSlotRulesForBudget(ctx context.Context, tx *sql.Tx, candidateKey string) ([]guard.RedlineRule, int, bool, error) {
	rows, err := tx.QueryContext(ctx, `
SELECT slot_key, domain, category, scope_filter, statement
FROM slot_rules WHERE active = 1`)
	if err != nil {
		return nil, 0, false, err
	}
	defer rows.Close()

	var rules []guard.RedlineRule
	activeCount := 0
	alreadyActive := false
	for rows.Next() {
		var r guard.RedlineRule
		if err := rows.Scan(&r.SlotKey, &r.Domain, &r.Category, &r.ScopeFilter, &r.Statement); err != nil {
			return nil, 0, false, err
		}
		r.Active = true
		activeCount++
		if r.SlotKey == candidateKey {
			alreadyActive = true
		}
		rules = append(rules, r)
	}
	return rules, activeCount, alreadyActive, rows.Err()
}

// RetractSlotRule retires a slot_rule (active = 0) obeying same-ms retire precedence (doc 02 §IV.2).
func RetractSlotRule(ctx context.Context, tx *sql.Tx, slotKey, authorityAnchor string, decidedAt int64) (bool, error) {
	slotKey = strings.TrimPrefix(strings.TrimSpace(slotKey), "slot:")
	if slotKey == "" {
		return false, fmt.Errorf("retract slot_key must not be empty")
	}
	if decidedAt <= 0 {
		return false, fmt.Errorf("retract decided_at must be > 0")
	}
	if err := guard.ValidateAuthorityAnchor(authorityAnchor, false); err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx, `
UPDATE slot_rules
SET active = 0,
    authority_anchor = ?,
    decided_at = ?
WHERE slot_key = ?
  AND ? > 0
  AND ? >= decided_at;`,
		authorityAnchor, decidedAt, slotKey, decidedAt, decidedAt,
	)
	if err != nil {
		return false, fmt.Errorf("retract slot_rules %q: %w", slotKey, err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// EventNoteInput holds fields for InsertEventNote.
type EventNoteInput struct {
	ID              string
	OccurredAt      int64
	DayLocal        string
	SealedAt        int64
	Scope           string
	Domain          string
	Kind            string
	StatusTag       string
	ActorKind       string
	NodeID          string
	AuthorModel     string
	Title           string
	Decision        string
	TechWhy         string
	HumanQuote      string
	Premise         string
	PainSummary     string
	FrictionScore   float64
	Anchors         []string
	AuthorityAnchor string
	SupersedesID    string
}

// InsertEventNote validates and inserts a sealed event_note.
func InsertEventNote(ctx context.Context, tx *sql.Tx, cfg *config.Config, in EventNoteInput) (string, error) {
	if !cfg.HasDomain(in.Domain) {
		return "", fmt.Errorf("event_notes.domain %q is not in configured domains %v", in.Domain, cfg.Domains)
	}
	if in.OccurredAt <= 0 {
		return "", fmt.Errorf("event_notes.occurred_at must be > 0")
	}
	if in.SealedAt <= 0 {
		in.SealedAt = in.OccurredAt
	}
	if strings.TrimSpace(in.DayLocal) == "" {
		in.DayLocal = time.UnixMilli(in.OccurredAt).In(cfg.Location()).Format("2006-01-02")
	}
	if strings.TrimSpace(in.ID) == "" {
		in.ID = NewNoteID(in.DayLocal)
	}
	if strings.TrimSpace(in.Scope) == "" {
		return "", fmt.Errorf("event_notes.scope must not be empty")
	}
	if strings.TrimSpace(in.Title) == "" || strings.TrimSpace(in.Decision) == "" {
		return "", fmt.Errorf("event_notes title and decision must not be empty")
	}

	// Quota checks
	if err := guard.ValidateRuneCount("event_notes.title", in.Title, cfg.Quotas.NoteTitleMaxRunes); err != nil {
		return "", err
	}
	if err := guard.ValidateRuneCount("event_notes.decision", in.Decision, cfg.Quotas.NoteDecisionMaxRunes); err != nil {
		return "", err
	}
	if err := guard.ValidateRuneCount("event_notes.tech_why", in.TechWhy, cfg.Quotas.NoteTechWhyMaxRunes); err != nil {
		return "", err
	}
	if err := guard.ValidateRuneCount("event_notes.human_quote", in.HumanQuote, cfg.Quotas.NoteHumanQuoteMaxRunes); err != nil {
		return "", err
	}
	if err := guard.ValidateRuneCount("event_notes.premise", in.Premise, cfg.Quotas.NotePremiseMaxRunes); err != nil {
		return "", err
	}
	if err := guard.ValidateRuneCount("event_notes.pain_summary", in.PainSummary, cfg.Quotas.NotePainSummaryMaxRunes); err != nil {
		return "", err
	}

	// Secret guard across all writable text columns
	for field, val := range map[string]string{
		"title":        in.Title,
		"decision":     in.Decision,
		"tech_why":     in.TechWhy,
		"human_quote":  in.HumanQuote,
		"premise":      in.Premise,
		"pain_summary": in.PainSummary,
	} {
		if err := guard.ValidateNoSecrets("event_notes."+field, val); err != nil {
			return "", err
		}
	}

	// Anchors validation (pending MCP @t anchors forbidden in spine.db event_notes)
	if len(in.Anchors) == 0 {
		return "", fmt.Errorf("event_notes requires at least one provenance anchor")
	}
	for _, a := range in.Anchors {
		if err := guard.ValidateAnchor(a, false); err != nil {
			return "", fmt.Errorf("event_notes.anchors: %w", err)
		}
	}
	var authPtr *string
	if strings.TrimSpace(in.AuthorityAnchor) != "" {
		if err := guard.ValidateAuthorityAnchor(in.AuthorityAnchor, false); err != nil {
			return "", fmt.Errorf("event_notes.authority_anchor: %w", err)
		}
		v := in.AuthorityAnchor
		authPtr = &v
	}
	if in.StatusTag == "decided" && authPtr == nil {
		return "", fmt.Errorf("event_notes with status_tag=decided requires non-empty human authority_anchor")
	}

	// Supersedes validation: target must exist and not be self.
	var supPtr *string
	if strings.TrimSpace(in.SupersedesID) != "" {
		if in.SupersedesID == in.ID {
			return "", fmt.Errorf("event_notes.supersedes_id cannot reference self %q", in.ID)
		}
		var exists int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM event_notes WHERE id = ?`, in.SupersedesID).Scan(&exists); err != nil {
			return "", fmt.Errorf("event_notes.supersedes_id %q does not exist: %w", in.SupersedesID, err)
		}
		v := in.SupersedesID
		supPtr = &v
	}

	anchorsJSON, err := json.Marshal(in.Anchors)
	if err != nil {
		return "", err
	}

	_, err = tx.ExecContext(ctx, `
INSERT INTO event_notes (
  id, occurred_at, day_local, sealed_at, scope, domain, kind, status_tag,
  actor_kind, node_id, author_model, title, decision, tech_why, human_quote,
  premise, pain_summary, friction_score, anchors_json, authority_anchor, supersedes_id
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);`,
		in.ID, in.OccurredAt, in.DayLocal, in.SealedAt, in.Scope, in.Domain, in.Kind, in.StatusTag,
		in.ActorKind, in.NodeID, in.AuthorModel, in.Title, in.Decision, in.TechWhy, in.HumanQuote,
		in.Premise, in.PainSummary, in.FrictionScore, string(anchorsJSON), authPtr, supPtr,
	)
	if err != nil {
		return "", fmt.Errorf("insert event_notes %q: %w", in.ID, err)
	}
	return in.ID, nil
}

// RetractEventNote sets retracted = 1 and retracted_reason on an un-redacted note.
func RetractEventNote(ctx context.Context, tx *sql.Tx, cfg *config.Config, noteID, reason string) (bool, error) {
	if err := guard.ValidateRuneCount("event_notes.retracted_reason", reason, cfg.Quotas.NoteRetractedReasonMaxRunes); err != nil {
		return false, err
	}
	if err := guard.ValidateNoSecrets("event_notes.retracted_reason", reason); err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx, `
UPDATE event_notes
SET retracted = 1,
    retracted_reason = ?
WHERE id = ? AND redacted = 0;`, reason, noteID)
	if err != nil {
		return false, fmt.Errorf("retract event_notes %q: %w", noteID, err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// OpenWorkInput holds fields for UpsertOpenWork.
type OpenWorkInput struct {
	WorkKey   string
	Scope     string
	Domain    string
	NodeID    string
	Actor     string
	Summary   string
	NextStep  string
	Anchor    string
	UpdatedAt int64
	Status    string
}

// UpsertOpenWork accepts only final provenance. MCP handoffs are verified by Stage 0.
func UpsertOpenWork(ctx context.Context, tx *sql.Tx, cfg *config.Config, in OpenWorkInput) error {
	in.WorkKey = strings.TrimSpace(in.WorkKey)
	if in.WorkKey == "" {
		return fmt.Errorf("open_works.work_key must not be empty")
	}
	if !cfg.HasDomain(in.Domain) {
		return fmt.Errorf("open_works.domain %q is not in configured domains %v", in.Domain, cfg.Domains)
	}
	if strings.TrimSpace(in.Status) == "" {
		in.Status = "open"
	}
	if err := guard.ValidateRuneCount("open_works.summary", in.Summary, cfg.Quotas.OpenWorkSummaryMaxRunes); err != nil {
		return err
	}
	if err := guard.ValidateRuneCount("open_works.next_step", in.NextStep, cfg.Quotas.OpenWorkNextStepMaxRunes); err != nil {
		return err
	}
	if err := guard.ValidateNoSecrets("open_works.summary", in.Summary); err != nil {
		return err
	}
	if err := guard.ValidateNoSecrets("open_works.next_step", in.NextStep); err != nil {
		return err
	}
	if err := guard.ValidateAnchor(in.Anchor, false); err != nil {
		return fmt.Errorf("open_works.anchor: %w", err)
	}
	if in.UpdatedAt <= 0 {
		in.UpdatedAt = time.Now().UnixMilli()
	}

	_, err := tx.ExecContext(ctx, `
INSERT INTO open_works (
  work_key, scope, domain, node_id, actor, summary, next_step, anchor, updated_at, status
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(work_key) DO UPDATE SET
  scope      = excluded.scope,
  domain     = excluded.domain,
  node_id    = excluded.node_id,
  actor      = excluded.actor,
  summary    = excluded.summary,
  next_step  = excluded.next_step,
  anchor     = excluded.anchor,
  updated_at = excluded.updated_at,
  status     = excluded.status
WHERE excluded.updated_at >= open_works.updated_at;`,
		in.WorkKey, in.Scope, in.Domain, in.NodeID, in.Actor,
		in.Summary, in.NextStep, in.Anchor, in.UpdatedAt, in.Status,
	)
	if err != nil {
		return fmt.Errorf("upsert open_works %q: %w", in.WorkKey, err)
	}
	return nil
}

// TrunkNodeInput holds fields for InsertTrunkNode.
type TrunkNodeInput struct {
	ID          string
	Level       int
	Kind        string
	Domain      string
	DayLocal    string
	OccurredAt  int64
	CoversFrom  string
	CoversTo    string
	SummaryText string
	Anchors     []string
	CoveredIDs  []string
	Pinned      bool
	AuthorModel string
	CreatedAt   int64
}

// InsertTrunkNode validates and inserts a trunk_nodes row.
func InsertTrunkNode(ctx context.Context, tx *sql.Tx, cfg *config.Config, in TrunkNodeInput) (string, error) {
	if !cfg.HasDomain(in.Domain) {
		return "", fmt.Errorf("trunk_nodes.domain %q is not in configured domains %v", in.Domain, cfg.Domains)
	}
	var maxRunes int
	switch in.Level {
	case 0:
		maxRunes = cfg.Quotas.TrunkL0MaxRunes
	case 1:
		maxRunes = cfg.Quotas.TrunkL1MaxRunes
	case 2:
		maxRunes = cfg.Quotas.TrunkL2MaxRunes
	default:
		return "", fmt.Errorf("invalid trunk_nodes.level %d (expected 0|1|2)", in.Level)
	}
	if strings.TrimSpace(in.Kind) == "" {
		if in.Level == 0 {
			in.Kind = "entry"
		} else {
			in.Kind = "fold"
		}
	}
	if err := guard.ValidateRuneCount("trunk_nodes.summary_text", in.SummaryText, maxRunes); err != nil {
		return "", err
	}
	if err := guard.ValidateNoSecrets("trunk_nodes.summary_text", in.SummaryText); err != nil {
		return "", err
	}
	if len(in.Anchors) == 0 {
		return "", fmt.Errorf("trunk_nodes requires at least one leaf provenance anchor")
	}
	for _, a := range in.Anchors {
		if err := guard.ValidateTrunkAnchor(a); err != nil {
			return "", err
		}
	}
	if in.Pinned && cfg.Quotas.TrunkPinnedMaxCount > 0 {
		var pinnedCount int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM trunk_nodes WHERE pinned = 1 AND superseded_by IS NULL AND redacted = 0`,
		).Scan(&pinnedCount); err != nil {
			return "", err
		}
		if pinnedCount >= cfg.Quotas.TrunkPinnedMaxCount {
			return "", fmt.Errorf("trunk_nodes pinned quota exceeded: %d >= max %d", pinnedCount, cfg.Quotas.TrunkPinnedMaxCount)
		}
	}
	if strings.TrimSpace(in.DayLocal) == "" {
		in.DayLocal = time.UnixMilli(in.OccurredAt).In(cfg.Location()).Format("2006-01-02")
	}
	if strings.TrimSpace(in.CoversFrom) == "" {
		in.CoversFrom = in.DayLocal
	}
	if strings.TrimSpace(in.CoversTo) == "" {
		in.CoversTo = in.DayLocal
	}
	if strings.TrimSpace(in.ID) == "" {
		in.ID = NewTrunkID(in.Level, in.DayLocal)
	}
	if in.CreatedAt <= 0 {
		in.CreatedAt = time.Now().UnixMilli()
	}
	if in.CoveredIDs == nil {
		in.CoveredIDs = []string{}
	}

	anchorsJSON, err := json.Marshal(in.Anchors)
	if err != nil {
		return "", err
	}
	coveredJSON, err := json.Marshal(in.CoveredIDs)
	if err != nil {
		return "", err
	}
	pinnedInt := 0
	if in.Pinned {
		pinnedInt = 1
	}

	_, err = tx.ExecContext(ctx, `
INSERT INTO trunk_nodes (
  id, level, kind, domain, day_local, occurred_at, covers_from, covers_to,
  summary_text, anchors_json, covered_ids_json, pinned, author_model, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);`,
		in.ID, in.Level, in.Kind, in.Domain, in.DayLocal, in.OccurredAt, in.CoversFrom, in.CoversTo,
		in.SummaryText, string(anchorsJSON), string(coveredJSON), pinnedInt, in.AuthorModel, in.CreatedAt,
	)
	if err != nil {
		return "", fmt.Errorf("insert trunk_nodes %q: %w", in.ID, err)
	}
	return in.ID, nil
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

	if exists && prevContent == content {
		return false, nil
	}
	if len(evidenceAnchors) == 0 {
		return false, fmt.Errorf("core_diffs requires at least one evidence anchor for %s", name)
	}
	for _, a := range evidenceAnchors {
		if err := guard.ValidateAnchor(a, false); err != nil {
			return false, fmt.Errorf("core_diffs evidence anchor: %w", err)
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

	changedLines := guard.ChangedLineCount(prevContent, content)
	if changedLines < 1 {
		changedLines = 1
	}
	diffText := guard.BuildSimpleUnifiedDiff(name, prevContent, content)
	anchorsJSON, err := json.Marshal(evidenceAnchors)
	if err != nil {
		return false, err
	}
	if authorModel == "" {
		authorModel = "human"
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
