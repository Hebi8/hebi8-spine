package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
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
	var oldDomain, oldText, oldAuthAnchor, oldStmtAnchor string
	var oldActive int
	err = tx.QueryRowContext(ctx, `
SELECT domain, statement, authority_anchor, active,
       COALESCE((SELECT v FROM meta WHERE k = 'slot_stmt_anchor:' || slot_rules.slot_key), '')
FROM slot_rules WHERE slot_key = ?`, in.SlotKey).Scan(&oldDomain, &oldText, &oldAuthAnchor, &oldActive, &oldStmtAnchor)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	prevOrigin := oldStmtAnchor
	if prevOrigin == "" && oldActive == 1 {
		prevOrigin = oldAuthAnchor
	}
	clearUnattestedPrev := (oldActive == 0 && (oldText == "[redacted]" || prevOrigin == ""))
	clearPrevInt := 0
	if clearUnattestedPrev {
		clearPrevInt = 1
	}
	res, err := tx.ExecContext(ctx, `
INSERT INTO slot_rules (
  slot_key, domain, category, scope_filter, statement, premise,
  previous_statement, authority_anchor, decided_at, active
) VALUES (?, ?, ?, ?, ?, ?, NULL, ?, ?, 1)
ON CONFLICT(slot_key) DO UPDATE SET
  previous_statement = CASE
    WHEN ? = 1 THEN NULL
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
		in.AuthorityAnchor, in.DecidedAt, clearPrevInt,
	)
	if err != nil {
		return false, fmt.Errorf("upsert slot_rules %q: %w", in.SlotKey, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return false, nil
	}
	if err = SetMeta(ctx, tx, "slot_stmt_anchor:"+in.SlotKey, in.AuthorityAnchor); err != nil {
		return false, err
	}
	// Never attest a legacy previous_statement on an identical replay or after redaction/unattested retire/domain change.
	if (oldDomain != "" && oldDomain != in.Domain) || clearUnattestedPrev {
		if _, err = tx.ExecContext(ctx, "DELETE FROM meta WHERE k IN (?, ?)", "slot_history:"+in.SlotKey, "slot_prev_anchor:"+in.SlotKey); err != nil {
			return false, err
		}
	} else if oldDomain == in.Domain && oldText != in.Statement {
		if err = SetMeta(ctx, tx, "slot_history:"+in.SlotKey, guard.RuleHistoryDigest(oldDomain, oldText)); err != nil {
			return false, err
		}
		if err = SetMeta(ctx, tx, "slot_prev_anchor:"+in.SlotKey, prevOrigin); err != nil {
			return false, err
		}
	}
	return true, nil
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
	var curActive int
	var curAuth, curStmtAuth string
	_ = tx.QueryRowContext(ctx, `
SELECT active, authority_anchor,
       COALESCE((SELECT v FROM meta WHERE k = 'slot_stmt_anchor:' || slot_rules.slot_key), '')
FROM slot_rules WHERE slot_key = ?`, slotKey).Scan(&curActive, &curAuth, &curStmtAuth)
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
	if n > 0 && curActive == 1 && curStmtAuth == "" && curAuth != "" {
		if err := SetMeta(ctx, tx, "slot_stmt_anchor:"+slotKey, curAuth); err != nil {
			return false, err
		}
	}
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
