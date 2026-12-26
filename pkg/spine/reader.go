package spine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
)

// CoreFile represents a row in core_files.
type CoreFile struct {
	Name      string `json:"name"`
	Content   string `json:"content"`
	SHA256    string `json:"sha256"`
	UpdatedAt int64  `json:"updated_at"`
}

// SlotRule represents a row in slot_rules (or pending outbox overlay).
type SlotRule struct {
	SlotKey           string `json:"slot_key"`
	Domain            string `json:"domain"`
	Category          string `json:"category"`
	ScopeFilter       string `json:"scope_filter"`
	Statement         string `json:"statement"`
	Premise           string `json:"premise,omitempty"`
	PreviousStatement string `json:"previous_statement,omitempty"`
	AuthorityAnchor   string `json:"authority_anchor"`
	DecidedAt         int64  `json:"decided_at"`
	Active            bool   `json:"active"`
	PendingVerify     bool   `json:"pending_verify,omitempty"`
	PendingRetract    bool   `json:"pending_retract,omitempty"`
	PendingStatement  string `json:"pending_statement,omitempty"`
}

// OpenWork represents a row in open_works (or pending outbox overlay).
type OpenWork struct {
	WorkKey   string `json:"work_key"`
	Scope     string `json:"scope"`
	Domain    string `json:"domain"`
	NodeID    string `json:"node_id"`
	Actor     string `json:"actor"`
	Summary   string `json:"summary"`
	NextStep  string `json:"next_step,omitempty"`
	Anchor    string `json:"anchor"`
	UpdatedAt int64  `json:"updated_at"`
	Status    string `json:"status"`
}

// TrunkNode represents a row in trunk_nodes.
type TrunkNode struct {
	ID           string   `json:"id"`
	Level        int      `json:"level"`
	Kind         string   `json:"kind"`
	Domain       string   `json:"domain"`
	DayLocal     string   `json:"day_local"`
	OccurredAt   int64    `json:"occurred_at"`
	CoversFrom   string   `json:"covers_from"`
	CoversTo     string   `json:"covers_to"`
	SummaryText  string   `json:"summary_text"`
	Anchors      []string `json:"anchors"`
	CoveredIDs   []string `json:"covered_ids,omitempty"`
	Pinned       bool     `json:"pinned"`
	FoldedInto   string   `json:"folded_into,omitempty"`
	SupersededBy string   `json:"superseded_by,omitempty"`
	Redacted     bool     `json:"redacted"`
	AuthorModel  string   `json:"author_model"`
	CreatedAt    int64    `json:"created_at"`
}

// EventNote represents a row in event_notes (or pending outbox overlay).
type EventNote struct {
	ID                   string   `json:"id"`
	OccurredAt           int64    `json:"occurred_at"`
	DayLocal             string   `json:"day_local"`
	SealedAt             int64    `json:"sealed_at"`
	Scope                string   `json:"scope"`
	Domain               string   `json:"domain"`
	Kind                 string   `json:"kind"`
	StatusTag            string   `json:"status_tag"`
	ActorKind            string   `json:"actor_kind"`
	NodeID               string   `json:"node_id,omitempty"`
	AuthorModel          string   `json:"author_model,omitempty"`
	Title                string   `json:"title"`
	Decision             string   `json:"decision"`
	TechWhy              string   `json:"tech_why,omitempty"`
	HumanQuote           string   `json:"human_quote,omitempty"`
	Premise              string   `json:"premise,omitempty"`
	PainSummary          string   `json:"pain_summary,omitempty"`
	FrictionScore        float64  `json:"friction_score,omitempty"`
	Anchors              []string `json:"anchors"`
	AuthorityAnchor      string   `json:"authority_anchor,omitempty"`
	SupersedesID         string   `json:"supersedes_id,omitempty"`
	Retracted            bool     `json:"retracted"`
	RetractedReason      string   `json:"retracted_reason,omitempty"`
	Redacted             bool     `json:"redacted"`
	PendingVerify        bool     `json:"pending_verify,omitempty"`
	PendingRetract       bool     `json:"pending_retract,omitempty"`
	PendingRetractReason string   `json:"pending_retract_reason,omitempty"`
}

// Mark represents a row in marks with real-time half-life decayed weight.
type Mark struct {
	TriggerKey     string   `json:"trigger_key"`
	MatchTokens    string   `json:"match_tokens"`
	Valence        float64  `json:"valence"`
	HitCount       int      `json:"hit_count"`
	HalfLifeDays   float64  `json:"half_life_days"`
	Lesson         string   `json:"lesson"`
	IsSelfFriction bool     `json:"is_self_friction"`
	LastHitAt      int64    `json:"last_hit_at"`
	Anchors        []string `json:"anchors"`
	EffectiveW     float64  `json:"effective_weight"`
}

// Thread represents a row in threads.
type Thread struct {
	ID             string   `json:"id"`
	Domain         string   `json:"domain"`
	Status         string   `json:"status"`
	Curiosity      string   `json:"curiosity"`
	Expectation    string   `json:"expectation"`
	FalsifyIf      string   `json:"falsify_if"`
	Heat           float64  `json:"heat"`
	OpenedAt       int64    `json:"opened_at"`
	UpdatedAt      int64    `json:"updated_at"`
	ResolvedAt     int64    `json:"resolved_at,omitempty"`
	ResolutionNote string   `json:"resolution_note,omitempty"`
	Anchors        []string `json:"anchors"`
}

// Proposal represents a row in proposals.
type Proposal struct {
	ID               string   `json:"id"`
	Domain           string   `json:"domain"`
	Kind             string   `json:"kind"`
	Reason           string   `json:"reason"`
	TargetKey        string   `json:"target_key"`
	Summary          string   `json:"summary"`
	PayloadJSON      string   `json:"payload_json"`
	Anchors          []string `json:"anchors"`
	Status           string   `json:"status"`
	CreatedAt        int64    `json:"created_at"`
	ResolvedAt       int64    `json:"resolved_at,omitempty"`
	ResolutionNote   string   `json:"resolution_note,omitempty"`
	ResolutionAnchor string   `json:"resolution_anchor,omitempty"`
	PendingVerify    bool     `json:"pending_verify,omitempty"`
}

// State is a consistent point-in-time read view over the 10 snapshot contract tables + outbox overlay.
type State struct {
	SchemaVersion    int
	MinReaderVersion int
	Epoch            string
	Rev              int64
	HasSnapshot      bool

	CoreFiles  map[string]CoreFile
	SlotRules  []SlotRule
	OpenWorks  []OpenWork
	TrunkNodes []TrunkNode
	EventNotes []EventNote
	Marks      []Mark
	Threads    []Thread
	Proposals  []Proposal

	PendingOutboxCount int
	ProcessedOps       map[string]outbox.ProcessedEntry
}

// Reader provides read-only access to the snapshot contract. A local reader
// includes the outbox and uses the 3-step read order (doc 03 §IV.2.C):
//  1. Read outbox.jsonl into memory
//  2. Reopen the read-only handle on changes to device, inode, mtime or size
//  3. Query snapshot.db and deduplicate/merge outbox ops against processed_ops
type Reader struct {
	snapshotPath string
	outboxPath   string
	cfg          *config.Config

	mu   sync.RWMutex
	db   *sql.DB
	file os.FileInfo
}

// NewReader creates a local reader with pending operations layered over the snapshot.
func NewReader(paths config.Paths, cfg *config.Config) *Reader {
	return &Reader{snapshotPath: paths.SnapshotDB(), outboxPath: paths.OutboxFile(), cfg: cfg}
}

// NewSnapshotReader reads only the named immutable snapshot. Unlike NewReader,
// it requires the file to exist and never discovers or loads a local outbox.
func NewSnapshotReader(path string, cfg *config.Config) *Reader {
	return &Reader{snapshotPath: path, cfg: cfg}
}

func (r *Reader) readOutbox() ([]outbox.Op, error) {
	if r.outboxPath == "" {
		return nil, nil
	}
	return outbox.ReadAll(r.outboxPath)
}

// Close closes the cached snapshot.db handle if open.
func (r *Reader) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.db != nil {
		err := r.db.Close()
		r.db = nil
		r.file = nil
		return err
	}
	return nil
}

// SnapshotReadOnlyDSN builds the mandatory read-only immutable DSN for snapshot.db.
func SnapshotReadOnlyDSN(snapshotPath string) string {
	u := &url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(snapshotPath),
		RawQuery: "mode=ro&immutable=1",
	}
	return u.String()
}

// SameFile compares device and inode on Unix. Also detect an in-place
// refresh of a snapshot with a changed timestamp or length.
func (r *Reader) unchanged(file os.FileInfo) bool {
	return r.file != nil && os.SameFile(file, r.file) &&
		file.ModTime().Equal(r.file.ModTime()) && file.Size() == r.file.Size()
}

func (r *Reader) refreshHandle() error {
	info, err := os.Stat(r.snapshotPath)
	if err == nil {
		r.mu.RLock()
		same := r.unchanged(info)
		r.mu.RUnlock()
		if same {
			return nil
		}
	}

	// A concurrent reader may have installed the new inode while we waited.
	// Re-stat under the exclusive lock before retiring a handle.
	r.mu.Lock()
	defer r.mu.Unlock()
	info, err = os.Stat(r.snapshotPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) || r.outboxPath == "" {
			return fmt.Errorf("stat snapshot.db: %w", err)
		}
		info = nil
	} else if r.unchanged(info) {
		return nil
	}
	if r.db != nil {
		_ = r.db.Close()
		r.db, r.file = nil, nil
	}
	if info == nil {
		return nil
	}
	db, err := sql.Open("sqlite", SnapshotReadOnlyDSN(r.snapshotPath))
	if err != nil {
		return fmt.Errorf("open snapshot.db read-only: %w", err)
	}
	// Pin one connection for all queries in a read pass.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	r.db, r.file = db, info
	return nil
}

// SnapshotRevision checks the current file without loading any subject content.
func (r *Reader) SnapshotRevision(ctx context.Context) (int64, error) {
	if err := r.refreshHandle(); err != nil {
		return 0, err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.db == nil {
		return 0, os.ErrNotExist
	}
	var rev int64
	err := r.db.QueryRowContext(ctx, `SELECT v FROM meta WHERE k='rev'`).Scan(&rev)
	return rev, err
}

// HasOpIDLockFree checks if opID is already present in outbox.jsonl or snapshot.db(processed_ops)
// using the 3-step linearizable read order without acquiring any file lock.
func (r *Reader) HasOpIDLockFree(ctx context.Context, opID string) (bool, error) {
	// Step 1: Read outbox.jsonl into memory.
	ops, err := r.readOutbox()
	if err != nil {
		return false, err
	}
	for _, op := range ops {
		if op.OpID == opID {
			return true, nil
		}
	}

	// Step 2: Stat(dev, ino) and reopen snapshot.db if inode rotated.
	if err := r.refreshHandle(); err != nil {
		return false, err
	}

	// Step 3: Check snapshot.db processed_ops table.
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.db == nil {
		return false, nil
	}
	var one int
	err = r.db.QueryRowContext(ctx, `SELECT 1 FROM processed_ops WHERE op_id = ?`, opID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// LoadState executes the strict 3-step lock-free linearizable read order and returns
// the merged view over the 10 snapshot contract tables + un-reconciled outbox overlay.
func (r *Reader) LoadState(ctx context.Context, nowMs int64) (*State, error) {
	return r.loadState(ctx, nowMs, "", nil)
}

// LoadOpeningState reads candidates for rendering one scope at nowMs.
// It includes decisions from other scopes that can supersede notes, but only
// the processed receipts needed to reconcile the local outbox.
func (r *Reader) LoadOpeningState(ctx context.Context, nowMs int64, scope string) (*State, error) {
	return r.loadState(ctx, nowMs, scope, nil)
}

// LoadOpeningStateWithReceipts additionally checks operation IDs that may
// already have left the local queue, using the same snapshot as the view.
func (r *Reader) LoadOpeningStateWithReceipts(ctx context.Context, nowMs int64, scope string, receiptIDs ...string) (*State, error) {
	return r.loadState(ctx, nowMs, scope, receiptIDs)
}

func (r *Reader) loadState(ctx context.Context, nowMs int64, openingScope string, receiptIDs []string) (*State, error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}

	// Step 1: Read outbox.jsonl into memory FIRST (reverse order of sync's Rename -> Prune).
	ops, err := r.readOutbox()
	if err != nil {
		return nil, err
	}

	// Step 2: os.Stat(snapshot.db) compare (dev, ino) and reopen if rotated.
	if err := r.refreshHandle(); err != nil {
		return nil, err
	}

	st := &State{
		CoreFiles:    make(map[string]CoreFile),
		ProcessedOps: make(map[string]outbox.ProcessedEntry),
	}

	// Step 3: Query snapshot.db (strictly the 10 snapshot contract tables) under RLock.
	r.mu.RLock()
	db := r.db
	if db != nil {
		st.HasSnapshot = true
		err = querySnapshotTables(ctx, db, st, nowMs, openingScope, ops, receiptIDs)
	}
	r.mu.RUnlock()
	if err != nil {
		return nil, err
	}

	// Deduplicate outbox ops against snapshot processed_ops and merge pending overlay items.
	applyOutboxOverlay(st, ops, r.cfg)
	return st, nil
}

// parseStringArrayJSON slices compact, unescaped snapshot arrays in place.
// Other encodings retain the standard decoder's behavior.
func parseStringArrayJSON(raw string) []string {
	if raw == "[]" {
		return []string{}
	}
	decode := func() []string {
		var values []string
		_ = json.Unmarshal([]byte(raw), &values)
		return values
	}
	if len(raw) < 4 || !strings.HasPrefix(raw, `["`) || !strings.HasSuffix(raw, `"]`) || !utf8.ValidString(raw) {
		return decode()
	}
	values := strings.Split(raw[2:len(raw)-2], `","`)
	for _, value := range values {
		for i := 0; i < len(value); i++ {
			if c := value[i]; c == '\\' || c == '"' || c < 0x20 {
				return decode()
			}
		}
	}
	return values
}

// OpeningTrunkWindowMs is the age limit for unpinned daily entries in an opening.
const OpeningTrunkWindowMs = 10 * 86400000

func querySnapshotTables(ctx context.Context, db *sql.DB, st *State, nowMs int64, openingScope string, ops []outbox.Op, receiptIDs []string) error {
	// 0. meta
	{
		rows, err := db.QueryContext(ctx, `SELECT k, v FROM meta`)
		if err != nil {
			return fmt.Errorf("query meta: %w", err)
		}
		kv := make(map[string]string)
		for rows.Next() {
			var k, v string
			if err := rows.Scan(&k, &v); err != nil {
				rows.Close()
				return err
			}
			kv[k] = v
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		st.SchemaVersion, _ = strconv.Atoi(kv["schema_version"])
		st.MinReaderVersion, _ = strconv.Atoi(kv["min_reader_version"])
		st.Epoch = kv["epoch"]
		st.Rev, _ = strconv.ParseInt(kv["rev"], 10, 64)
	}

	// 1. core_files
	{
		rows, err := db.QueryContext(ctx, `SELECT name, content, sha256, updated_at FROM core_files`)
		if err != nil {
			return fmt.Errorf("query core_files: %w", err)
		}
		for rows.Next() {
			var cf CoreFile
			if err := rows.Scan(&cf.Name, &cf.Content, &cf.SHA256, &cf.UpdatedAt); err != nil {
				rows.Close()
				return err
			}
			st.CoreFiles[cf.Name] = cf
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}

	// 2. slot_rules
	{
		rows, err := db.QueryContext(ctx, `
SELECT slot_key, domain, category, scope_filter, statement, premise,
       COALESCE(previous_statement, ''), authority_anchor, decided_at, active
FROM slot_rules
ORDER BY slot_key ASC`)
		if err != nil {
			return fmt.Errorf("query slot_rules: %w", err)
		}
		for rows.Next() {
			var sr SlotRule
			var activeInt int
			if err := rows.Scan(
				&sr.SlotKey, &sr.Domain, &sr.Category, &sr.ScopeFilter, &sr.Statement,
				&sr.Premise, &sr.PreviousStatement, &sr.AuthorityAnchor, &sr.DecidedAt, &activeInt,
			); err != nil {
				rows.Close()
				return err
			}
			sr.Active = activeInt == 1
			st.SlotRules = append(st.SlotRules, sr)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}

	// 3. open_works
	{
		rows, err := db.QueryContext(ctx, `
SELECT work_key, scope, domain, node_id, actor, summary, next_step, anchor, updated_at, status
FROM open_works
ORDER BY updated_at DESC, work_key ASC`)
		if err != nil {
			return fmt.Errorf("query open_works: %w", err)
		}
		for rows.Next() {
			var ow OpenWork
			if err := rows.Scan(
				&ow.WorkKey, &ow.Scope, &ow.Domain, &ow.NodeID, &ow.Actor,
				&ow.Summary, &ow.NextStep, &ow.Anchor, &ow.UpdatedAt, &ow.Status,
			); err != nil {
				rows.Close()
				return err
			}
			st.OpenWorks = append(st.OpenWorks, ow)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}

	// 4. trunk_nodes
	{
		query := `
SELECT id, level, kind, domain, day_local, occurred_at, covers_from, covers_to,
       summary_text, anchors_json, covered_ids_json, pinned,
       COALESCE(folded_into, ''), COALESCE(superseded_by, ''), redacted, author_model, created_at
FROM trunk_nodes`
		var args []any
		if openingScope != "" {
			query += `
WHERE redacted = 0 AND COALESCE(superseded_by, '') = ''
  AND (pinned = 1 OR (COALESCE(folded_into, '') = '' AND (level > 0 OR occurred_at >= ?)))`
			args = append(args, nowMs-OpeningTrunkWindowMs)
		} else {
			query += " ORDER BY occurred_at ASC, id ASC"
		}
		rows, err := db.QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("query trunk_nodes: %w", err)
		}
		for rows.Next() {
			var tn TrunkNode
			var anchorsStr, coveredStr string
			var pinnedInt, redactedInt int
			if err := rows.Scan(
				&tn.ID, &tn.Level, &tn.Kind, &tn.Domain, &tn.DayLocal, &tn.OccurredAt,
				&tn.CoversFrom, &tn.CoversTo, &tn.SummaryText, &anchorsStr, &coveredStr,
				&pinnedInt, &tn.FoldedInto, &tn.SupersededBy, &redactedInt, &tn.AuthorModel, &tn.CreatedAt,
			); err != nil {
				rows.Close()
				return err
			}
			tn.Pinned = pinnedInt == 1
			tn.Redacted = redactedInt == 1
			tn.Anchors = parseStringArrayJSON(anchorsStr)
			tn.CoveredIDs = parseStringArrayJSON(coveredStr)
			st.TrunkNodes = append(st.TrunkNodes, tn)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}

	// 5. event_notes
	{
		query := `
SELECT id, occurred_at, day_local, sealed_at, scope, domain, kind, status_tag,
       actor_kind, node_id, author_model, title, decision, tech_why, human_quote,
       premise, pain_summary, friction_score, anchors_json,
       COALESCE(authority_anchor, ''), COALESCE(supersedes_id, ''),
       retracted, retracted_reason, redacted
FROM event_notes`
		var args []any
		if openingScope != "" {
			// Each branch matches a partial index. Render sorts the merged candidates.
			query += `
WHERE (scope = ? AND retracted = 0 AND redacted = 0)
   OR (supersedes_id IS NOT NULL AND status_tag = 'decided' AND retracted = 0 AND redacted = 0)`
			args = append(args, openingScope)
		} else {
			query += " ORDER BY occurred_at DESC, id ASC"
		}
		rows, err := db.QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("query event_notes: %w", err)
		}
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
			n.Anchors = parseStringArrayJSON(anchorsStr)
			st.EventNotes = append(st.EventNotes, n)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}

	// 6. marks
	{
		rows, err := db.QueryContext(ctx, `
SELECT trigger_key, match_tokens, valence, hit_count, half_life_days, lesson,
       is_self_friction, last_hit_at, anchors_json
FROM marks
ORDER BY last_hit_at DESC, trigger_key ASC`)
		if err != nil {
			return fmt.Errorf("query marks: %w", err)
		}
		for rows.Next() {
			var m Mark
			var selfInt int
			var anchorsStr string
			if err := rows.Scan(
				&m.TriggerKey, &m.MatchTokens, &m.Valence, &m.HitCount, &m.HalfLifeDays,
				&m.Lesson, &selfInt, &m.LastHitAt, &anchorsStr,
			); err != nil {
				rows.Close()
				return err
			}
			m.IsSelfFriction = selfInt == 1
			m.Anchors = parseStringArrayJSON(anchorsStr)
			m.EffectiveW = ComputeEffectiveWeight(m.Valence, m.LastHitAt, m.HalfLifeDays, nowMs)
			st.Marks = append(st.Marks, m)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}

	// 7. threads
	{
		rows, err := db.QueryContext(ctx, `
SELECT id, domain, status, curiosity, expectation, falsify_if, heat,
       opened_at, updated_at, COALESCE(resolved_at, 0), resolution_note, anchors_json
FROM threads
ORDER BY heat DESC, updated_at DESC, id ASC`)
		if err != nil {
			return fmt.Errorf("query threads: %w", err)
		}
		for rows.Next() {
			var th Thread
			var anchorsStr string
			if err := rows.Scan(
				&th.ID, &th.Domain, &th.Status, &th.Curiosity, &th.Expectation, &th.FalsifyIf,
				&th.Heat, &th.OpenedAt, &th.UpdatedAt, &th.ResolvedAt, &th.ResolutionNote, &anchorsStr,
			); err != nil {
				rows.Close()
				return err
			}
			th.Anchors = parseStringArrayJSON(anchorsStr)
			st.Threads = append(st.Threads, th)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}

	// 8. proposals
	{
		rows, err := db.QueryContext(ctx, `
SELECT id, domain, kind, reason, target_key, summary, payload_json, anchors_json,
       status, created_at, COALESCE(resolved_at, 0), resolution_note, COALESCE(resolution_anchor, '')
FROM proposals
ORDER BY created_at DESC, id ASC`)
		if err != nil {
			return fmt.Errorf("query proposals: %w", err)
		}
		for rows.Next() {
			var p Proposal
			var anchorsStr string
			if err := rows.Scan(
				&p.ID, &p.Domain, &p.Kind, &p.Reason, &p.TargetKey, &p.Summary, &p.PayloadJSON,
				&anchorsStr, &p.Status, &p.CreatedAt, &p.ResolvedAt, &p.ResolutionNote, &p.ResolutionAnchor,
			); err != nil {
				rows.Close()
				return err
			}
			p.Anchors = parseStringArrayJSON(anchorsStr)
			st.Proposals = append(st.Proposals, p)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}

	// 9. processed_ops
	{
		query := `SELECT op_id, kind, status, reason, processed_at FROM processed_ops`
		var args []any
		if openingScope != "" {
			// Keep Web receipts and the projected view on the same snapshot inode.
			if len(ops)+len(receiptIDs) == 0 {
				return nil
			}
			ids := make([]string, 0, len(ops)+len(receiptIDs))
			for _, op := range ops {
				ids = append(ids, op.OpID)
				if op.Origin == outbox.OriginMCP && op.BoundCaller() {
					ids = append(ids, op.ClosingID())
				}
			}
			raw, err := json.Marshal(append(ids, receiptIDs...))
			if err != nil {
				return err
			}
			query += " WHERE op_id IN (SELECT value FROM json_each(?))"
			args = append(args, string(raw))
		}
		rows, err := db.QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("query processed_ops: %w", err)
		}
		for rows.Next() {
			var e outbox.ProcessedEntry
			if err := rows.Scan(&e.OpID, &e.Kind, &e.Status, &e.Reason, &e.ProcessedAt); err != nil {
				rows.Close()
				return err
			}
			st.ProcessedOps[e.OpID] = e
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}

	return nil
}

// ComputeEffectiveWeight computes W_eff = |valence| * 0.5^((nowMs - lastHitAt) / (86400000 * halfLifeDays)).
func ComputeEffectiveWeight(valence float64, lastHitAt int64, halfLifeDays float64, nowMs int64) float64 {
	if halfLifeDays <= 0 {
		halfLifeDays = 45.0
	}
	ageMs := float64(nowMs - lastHitAt)
	if ageMs < 0 {
		ageMs = 0
	}
	return math.Abs(valence) * math.Pow(0.5, ageMs/(86400000.0*halfLifeDays))
}

func applyOutboxOverlay(st *State, ops []outbox.Op, cfg *config.Config) {
	if len(ops) == 0 {
		return
	}
	ruleIdx := make(map[string]int, len(st.SlotRules))
	for i, sr := range st.SlotRules {
		ruleIdx[sr.SlotKey] = i
	}
	workIdx := make(map[string]int, len(st.OpenWorks))
	for i, ow := range st.OpenWorks {
		workIdx[ow.WorkKey] = i
	}
	noteIdx := make(map[string]int, len(st.EventNotes))
	for i, n := range st.EventNotes {
		noteIdx[n.ID] = i
	}
	propIdx := make(map[string]int, len(st.Proposals))
	for i, p := range st.Proposals {
		propIdx[p.ID] = i
	}

	loc := time.UTC
	if cfg != nil {
		loc = cfg.Location()
	}

	// An off Hook can arrive after a pending write, and can itself be
	// reconciled before compile has finished verifying the write.
	binds := make(map[string]bool)
	for _, op := range ops {
		if op.Origin == outbox.OriginHook && op.Kind == outbox.KindSessionBind {
			binds[op.OpID] = true
		}
	}

	for _, op := range ops {
		if _, reconciled := st.ProcessedOps[op.OpID]; reconciled {
			continue
		}
		st.PendingOutboxCount++
		pendingVerify := op.Origin == outbox.OriginMCP
		// Unknown callers have no safe projection. A handoff is a replacement
		// (including status=done), so also wait for its source receipt.
		if pendingVerify {
			if !op.BoundCaller() || op.Caller.PersonaMode != "interactive" || op.Kind == outbox.KindHandoff {
				continue
			}
			off := op.ClosingID()
			if binds[off] || st.ProcessedOps[off].Status == "applied" {
				continue
			}
		}

		mayProject := func(domain string) bool { return !pendingVerify || slices.Contains(op.Caller.VisibleDomains, domain) }
		switch op.Kind {
		case outbox.KindRule:
			var p outbox.RulePayload
			if err := json.Unmarshal(op.Payload, &p); err != nil || p.SlotKey == "" || !mayProject(p.Domain) {
				continue
			}
			if p.ScopeFilter == "" {
				p.ScopeFilter = "*"
			}
			if p.DecidedAt <= 0 {
				p.DecidedAt = op.CreatedAt
			}
			if idx, ok := ruleIdx[p.SlotKey]; ok {
				existing := st.SlotRules[idx]
				if !mayProject(existing.Domain) {
					continue
				}
				if pendingVerify && !existing.PendingVerify && existing.Active {
					// Never overwrite an authoritative active rule with an unverified MCP proposal;
					// preserve original authoritative text and attach pending edit hint.
					if p.Domain == existing.Domain && p.DecidedAt >= existing.DecidedAt {
						st.SlotRules[idx].PendingStatement = p.Statement
					}
				} else if p.DecidedAt > existing.DecidedAt || (p.DecidedAt == existing.DecidedAt && existing.Active) {
					prev := existing.PreviousStatement
					if p.Domain != existing.Domain {
						prev = ""
					} else if p.Statement != existing.Statement {
						prev = existing.Statement
					}
					st.SlotRules[idx] = SlotRule{
						SlotKey:           p.SlotKey,
						Domain:            p.Domain,
						Category:          p.Category,
						ScopeFilter:       p.ScopeFilter,
						Statement:         p.Statement,
						Premise:           p.Premise,
						PreviousStatement: prev,
						AuthorityAnchor:   p.AuthorityAnchor,
						DecidedAt:         p.DecidedAt,
						Active:            true,
						PendingVerify:     pendingVerify,
					}
				}
			} else {
				ruleIdx[p.SlotKey] = len(st.SlotRules)
				st.SlotRules = append(st.SlotRules, SlotRule{
					SlotKey:         p.SlotKey,
					Domain:          p.Domain,
					Category:        p.Category,
					ScopeFilter:     p.ScopeFilter,
					Statement:       p.Statement,
					Premise:         p.Premise,
					AuthorityAnchor: p.AuthorityAnchor,
					DecidedAt:       p.DecidedAt,
					Active:          true,
					PendingVerify:   pendingVerify,
				})
			}

		case outbox.KindNote:
			var p outbox.NotePayload
			if err := json.Unmarshal(op.Payload, &p); err != nil || p.Title == "" || !mayProject(p.Domain) {
				continue
			}
			occ := p.OccurredAt
			if occ <= 0 {
				occ = op.CreatedAt
			}
			day := p.DayLocal
			if day == "" {
				day = time.UnixMilli(occ).In(loc).Format("2006-01-02")
			}
			id := p.ID
			if id == "" {
				id = "pending_" + op.OpID
			}
			n := EventNote{
				ID:              id,
				OccurredAt:      occ,
				DayLocal:        day,
				SealedAt:        op.CreatedAt,
				Scope:           p.Scope,
				Domain:          p.Domain,
				Kind:            p.Kind,
				StatusTag:       p.StatusTag,
				ActorKind:       p.ActorKind,
				NodeID:          p.NodeID,
				AuthorModel:     p.AuthorModel,
				Title:           p.Title,
				Decision:        p.Decision,
				TechWhy:         p.TechWhy,
				HumanQuote:      p.HumanQuote,
				Premise:         p.Premise,
				PainSummary:     p.PainSummary,
				Anchors:         p.Anchors,
				AuthorityAnchor: p.AuthorityAnchor,
				SupersedesID:    p.SupersedesID,
				PendingVerify:   pendingVerify,
			}
			if idx, ok := noteIdx[id]; ok {
				st.EventNotes[idx] = n
			} else {
				noteIdx[id] = len(st.EventNotes)
				st.EventNotes = append(st.EventNotes, n)
			}

		case outbox.KindHandoff:
			var p outbox.HandoffPayload
			if err := json.Unmarshal(op.Payload, &p); err != nil || p.WorkKey == "" || !mayProject(p.Domain) {
				continue
			}
			upd := p.UpdatedAt
			if upd <= 0 {
				upd = op.CreatedAt
			}
			status := p.Status
			if status == "" {
				status = "open"
			}
			ow := OpenWork{
				WorkKey:   p.WorkKey,
				Scope:     p.Scope,
				Domain:    p.Domain,
				NodeID:    p.NodeID,
				Actor:     p.Actor,
				Summary:   p.Summary,
				NextStep:  p.NextStep,
				Anchor:    p.Anchor,
				UpdatedAt: upd,
				Status:    status,
			}
			if idx, ok := workIdx[p.WorkKey]; ok {
				if upd >= st.OpenWorks[idx].UpdatedAt {
					st.OpenWorks[idx] = ow
				}
			} else {
				workIdx[p.WorkKey] = len(st.OpenWorks)
				st.OpenWorks = append(st.OpenWorks, ow)
			}

		case outbox.KindRetract:
			var p outbox.RetractPayload
			if err := json.Unmarshal(op.Payload, &p); err != nil || p.TargetID == "" {
				continue
			}
			dec := p.DecidedAt
			if dec <= 0 {
				dec = op.CreatedAt
			}
			if strings.HasPrefix(p.TargetID, "slot:") {
				key := strings.TrimPrefix(p.TargetID, "slot:")
				if idx, ok := ruleIdx[key]; ok && dec >= st.SlotRules[idx].DecidedAt && mayProject(st.SlotRules[idx].Domain) {
					if pendingVerify {
						// Unverified MCP retract MUST NOT deactivate or hide an authoritative rule.
						st.SlotRules[idx].PendingRetract = true
					} else {
						st.SlotRules[idx].Active = false
						st.SlotRules[idx].DecidedAt = dec
						st.SlotRules[idx].AuthorityAnchor = p.AuthorityAnchor
					}
				}
			} else if idx, ok := noteIdx[p.TargetID]; ok && !st.EventNotes[idx].Redacted && mayProject(st.EventNotes[idx].Domain) {
				if pendingVerify {
					// Unverified MCP retract MUST NOT hide an authoritative event_note.
					st.EventNotes[idx].PendingRetract = true
					st.EventNotes[idx].PendingRetractReason = p.Reason
				} else {
					st.EventNotes[idx].Retracted = true
					st.EventNotes[idx].RetractedReason = p.Reason
				}
			}

		case outbox.KindProposal:
			var p outbox.ProposalPayload
			if err := json.Unmarshal(op.Payload, &p); err != nil || p.TargetID == "" {
				continue
			}
			if idx, ok := propIdx[p.TargetID]; ok && mayProject(st.Proposals[idx].Domain) && st.Proposals[idx].Status == "pending" && st.Proposals[idx].CreatedAt == p.ExpectedCreatedAt {
				if pendingVerify {
					st.Proposals[idx].PendingVerify = true
					st.Proposals[idx].ResolutionNote = p.Reason
				} else {
					if p.Verdict == "approve" {
						st.Proposals[idx].Status = "approved"
					} else if p.Verdict == "reject" {
						st.Proposals[idx].Status = "rejected"
					}
					st.Proposals[idx].ResolutionNote = p.Reason
					st.Proposals[idx].ResolutionAnchor = p.ResolutionAnchor
				}
			}

		case outbox.KindCoreEdit:
			var p outbox.CoreEditPayload
			if err := json.Unmarshal(op.Payload, &p); err != nil || p.TargetFile == "" || p.TargetFile == "root.md" {
				continue
			}
			st.CoreFiles[p.TargetFile] = CoreFile{
				Name:      p.TargetFile,
				Content:   p.Content,
				UpdatedAt: p.UpdatedAt,
			}
		}
	}

	// Keep notes sorted newest-first and open works sorted newest-first for deterministic output.
	sort.SliceStable(st.EventNotes, func(i, j int) bool {
		if st.EventNotes[i].OccurredAt != st.EventNotes[j].OccurredAt {
			return st.EventNotes[i].OccurredAt > st.EventNotes[j].OccurredAt
		}
		return st.EventNotes[i].ID < st.EventNotes[j].ID
	})
	sort.SliceStable(st.OpenWorks, func(i, j int) bool {
		if st.OpenWorks[i].UpdatedAt != st.OpenWorks[j].UpdatedAt {
			return st.OpenWorks[i].UpdatedAt > st.OpenWorks[j].UpdatedAt
		}
		return st.OpenWorks[i].WorkKey < st.OpenWorks[j].WorkKey
	})
}

// SupersededNoteIDs returns the set of old note IDs hidden by a valid (non-retracted, non-redacted)
// status_tag == "decided" note via supersedes_id (supersedes authority gate, doc 01 §I.4 & doc 02 §II Step 4).
func SupersededNoteIDs(notes []EventNote) map[string]bool {
	out := make(map[string]bool)
	for _, n := range notes {
		if n.SupersedesID != "" && !n.Retracted && !n.Redacted && !n.PendingVerify && n.StatusTag == "decided" {
			out[n.SupersedesID] = true
		}
	}
	return out
}

// ActiveRedlineRules projects active slot_rules from State into guard.RedlineRule for write-side budget checks.
// Set includePendingMCP=false so unverified MCP rules never crowd out confirmed/CLI authoritative rules.
func (st *State) ActiveRedlineRules(includePendingMCP bool) []guard.RedlineRule {
	out := make([]guard.RedlineRule, 0, len(st.SlotRules))
	for _, r := range st.SlotRules {
		if !r.Active {
			continue
		}
		if !includePendingMCP && r.PendingVerify {
			continue
		}
		out = append(out, guard.RedlineRule{
			SlotKey:     r.SlotKey,
			Domain:      r.Domain,
			Category:    r.Category,
			ScopeFilter: r.ScopeFilter,
			Statement:   r.Statement,
			Active:      true,
		})
	}
	return out
}

// MatchingMarks returns active marks with W_eff >= 0.15 matching any token in scopeTokens ∪ stackTokens.
func MatchingMarks(marks []Mark, scope string, stackTokens []string) []Mark {
	ctxTokens := append(ScopeTokens(scope), stackTokens...)
	ctxSet := make(map[string]struct{}, len(ctxTokens))
	for _, t := range ctxTokens {
		ctxSet[strings.ToLower(t)] = struct{}{}
	}

	var matched []Mark
	for _, m := range marks {
		if m.EffectiveW < 0.15 {
			continue
		}
		mTokens := guard.ParseMatchTokens(m.MatchTokens)
		hit := false
		for _, mt := range mTokens {
			if mt == "*" {
				hit = true
				break
			}
			if _, ok := ctxSet[mt]; ok {
				hit = true
				break
			}
		}
		if hit {
			matched = append(matched, m)
		}
	}
	sort.SliceStable(matched, func(i, j int) bool {
		if matched[i].EffectiveW != matched[j].EffectiveW {
			return matched[i].EffectiveW > matched[j].EffectiveW
		}
		return matched[i].TriggerKey < matched[j].TriggerKey
	})
	return matched
}

// StatusReport summarizes read-only snapshot & outbox status across the 10 snapshot contract tables.
type StatusReport struct {
	Profile            string                  `json:"profile"`
	Topology           string                  `json:"topology"`
	HasSnapshot        bool                    `json:"has_snapshot"`
	SchemaVersion      int                     `json:"schema_version"`
	Epoch              string                  `json:"epoch"`
	Rev                int64                   `json:"rev"`
	TableCounts        map[string]int          `json:"table_counts"`
	PendingProposals   int                     `json:"pending_proposals"`
	PendingOutboxCount int                     `json:"pending_outbox_count"`
	RecentRejectedOps  []outbox.ProcessedEntry `json:"recent_rejected_ops,omitempty"`
}

// Status collects read-only status metrics from the 10 snapshot contract tables + outbox.jsonl.
func (r *Reader) Status(ctx context.Context) (StatusReport, error) {
	st, err := r.LoadState(ctx, time.Now().UnixMilli())
	if err != nil {
		return StatusReport{}, err
	}
	counts := map[string]int{
		"core_files":    len(st.CoreFiles),
		"slot_rules":    len(st.SlotRules),
		"open_works":    len(st.OpenWorks),
		"trunk_nodes":   len(st.TrunkNodes),
		"event_notes":   len(st.EventNotes),
		"marks":         len(st.Marks),
		"threads":       len(st.Threads),
		"proposals":     len(st.Proposals),
		"processed_ops": len(st.ProcessedOps),
	}
	pendingProposals := 0
	for _, p := range st.Proposals {
		if p.Status == "pending" {
			pendingProposals++
		}
	}
	var rejected []outbox.ProcessedEntry
	for _, e := range st.ProcessedOps {
		if e.Status == "rejected" {
			rejected = append(rejected, e)
		}
	}
	sort.Slice(rejected, func(i, j int) bool {
		return rejected[i].ProcessedAt > rejected[j].ProcessedAt
	})
	if len(rejected) > 10 {
		rejected = rejected[:10]
	}

	profile := ""
	topology := ""
	if r.cfg != nil {
		profile = r.cfg.Profile
		topology = r.cfg.Topology
	}
	return StatusReport{
		Profile:            profile,
		Topology:           topology,
		HasSnapshot:        st.HasSnapshot,
		SchemaVersion:      st.SchemaVersion,
		Epoch:              st.Epoch,
		Rev:                st.Rev,
		TableCounts:        counts,
		PendingProposals:   pendingProposals,
		PendingOutboxCount: st.PendingOutboxCount,
		RecentRejectedOps:  rejected,
	}, nil
}

// FilterByDomains checks membership in a domain slice (empty means allow all).
func domainMatches(domain string, allowed []string) bool {
	if len(allowed) == 0 {
		return true
	}
	return slices.Contains(allowed, domain)
}
