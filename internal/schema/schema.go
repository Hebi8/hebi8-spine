package schema

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
)

const (
	SchemaVersion    = 1
	MinReaderVersion = 1
)

// SnapshotTables lists the exact 10 read-only snapshot contract tables (sorted alphabetically).
var SnapshotTables = []string{
	"core_files",
	"event_notes",
	"marks",
	"meta",
	"open_works",
	"processed_ops",
	"proposals",
	"slot_rules",
	"threads",
	"trunk_nodes",
}

// InternalTables lists the exact 4 compiler-internal tables physically dropped from exported snapshots.
var InternalTables = []string{
	"core_diffs",
	"episodes",
	"session_bindings",
	"tombstones",
}

// ConstitutionalTriggers lists the exact 7 constitutional SQLite triggers.
var ConstitutionalTriggers = []string{
	"core_root_immutable_insert",
	"core_root_immutable_update",
	"core_root_immutable_delete",
	"trunk_nodes_no_delete",
	"trunk_nodes_immutable",
	"event_notes_no_delete",
	"event_notes_immutable",
}

// RedactColumnSpec defines a redactable text/anchor column and its required redacted SQL condition.
type RedactColumnSpec struct {
	Name            string
	InvalidNewCheck string // SQL expression that is TRUE when new.<col> violates redaction
}

// ImmutabilitySpec defines the single source of truth for generating immutable BEFORE UPDATE triggers.
type ImmutabilitySpec struct {
	Table                string
	TriggerName          string
	AllColumns           []string
	MutableAllowlist     []string // Columns allowed to mutate in normal redacted=0 state
	RedactableColumns    []RedactColumnSpec
	ExtraRedactChecks    []string // Additional SQL checks when old.redacted=0 AND new.redacted=1
	SkeletonErrorMessage string
	ContentErrorMessage  string
	RedactErrorMessage   string
	AlreadyRedactedError string
}

// TrunkNodesSpec defines the mutable-column allowlist for trunk_nodes_immutable.
var TrunkNodesSpec = ImmutabilitySpec{
	Table:       "trunk_nodes",
	TriggerName: "trunk_nodes_immutable",
	AllColumns: []string{
		"id", "level", "kind", "domain", "day_local", "occurred_at",
		"covers_from", "covers_to", "summary_text", "anchors_json",
		"covered_ids_json", "pinned", "folded_into", "superseded_by",
		"redacted", "author_model", "created_at",
	},
	MutableAllowlist: []string{
		"pinned", "folded_into", "superseded_by", "redacted",
	},
	RedactableColumns: []RedactColumnSpec{
		{Name: "summary_text", InvalidNewCheck: "new.summary_text <> '[redacted]'"},
		{Name: "anchors_json", InvalidNewCheck: "new.anchors_json <> '[]'"},
	},
	SkeletonErrorMessage: "trunk_nodes structural skeleton is immutable",
	ContentErrorMessage:  "trunk_nodes content is immutable unless redacting; only pinned, folded_into, superseded_by, or redacted may change",
	RedactErrorMessage:   "redacting trunk_nodes must overwrite summary_text to [redacted] and anchors_json to []",
	AlreadyRedactedError: "already redacted trunk_nodes content cannot be modified",
}

// EventNotesSpec defines the mutable-column allowlist for event_notes_immutable.
var EventNotesSpec = ImmutabilitySpec{
	Table:       "event_notes",
	TriggerName: "event_notes_immutable",
	AllColumns: []string{
		"id", "occurred_at", "day_local", "sealed_at", "scope", "domain",
		"kind", "status_tag", "actor_kind", "node_id", "author_model",
		"title", "decision", "tech_why", "human_quote", "premise",
		"pain_summary", "friction_score", "anchors_json", "authority_anchor",
		"supersedes_id", "retracted", "retracted_reason", "redacted",
	},
	MutableAllowlist: []string{
		"retracted", "retracted_reason", "redacted",
	},
	RedactableColumns: []RedactColumnSpec{
		{Name: "title", InvalidNewCheck: "new.title <> '[redacted]'"},
		{Name: "decision", InvalidNewCheck: "new.decision <> '[redacted]'"},
		{Name: "tech_why", InvalidNewCheck: "new.tech_why NOT IN ('[redacted]', '')"},
		{Name: "human_quote", InvalidNewCheck: "new.human_quote NOT IN ('[redacted]', '')"},
		{Name: "premise", InvalidNewCheck: "new.premise NOT IN ('[redacted]', '')"},
		{Name: "pain_summary", InvalidNewCheck: "new.pain_summary NOT IN ('[redacted]', '')"},
		{Name: "anchors_json", InvalidNewCheck: "new.anchors_json <> '[]'"},
		{Name: "authority_anchor", InvalidNewCheck: "new.authority_anchor IS NOT NULL"},
	},
	ExtraRedactChecks: []string{
		"new.retracted_reason <> ''",
	},
	SkeletonErrorMessage: "event_notes structural skeleton is immutable",
	ContentErrorMessage:  "sealed event_notes columns are immutable unless redacting; only retracted, retracted_reason, or redacted may change",
	RedactErrorMessage:   "redacting event_notes must overwrite sensitive text to [redacted]/empty and clear authority_anchor, anchors_json, and retracted_reason",
	AlreadyRedactedError: "already redacted event_notes content cannot be modified",
}

// GenerateImmutableTriggerSQL constructs the BEFORE UPDATE immutability trigger from
// a mutable-column allowlist so any future schema column not explicitly allowlisted
// is locked automatically.
func GenerateImmutableTriggerSQL(spec ImmutabilitySpec) string {
	redactMap := make(map[string]bool, len(spec.RedactableColumns))
	for _, rc := range spec.RedactableColumns {
		redactMap[rc.Name] = true
	}

	var skeletonConds []string
	for _, col := range spec.AllColumns {
		if slices.Contains(spec.MutableAllowlist, col) || redactMap[col] {
			continue
		}
		skeletonConds = append(skeletonConds, fmt.Sprintf("old.%s IS NOT new.%s", col, col))
	}

	var contentConds []string
	var redactChecks []string
	for _, rc := range spec.RedactableColumns {
		contentConds = append(contentConds, fmt.Sprintf("old.%s IS NOT new.%s", rc.Name, rc.Name))
		redactChecks = append(redactChecks, rc.InvalidNewCheck)
	}
	redactChecks = append(redactChecks, spec.ExtraRedactChecks...)

	var b strings.Builder
	fmt.Fprintf(&b, "CREATE TRIGGER IF NOT EXISTS %s BEFORE UPDATE ON %s\nBEGIN\n  SELECT CASE\n", spec.TriggerName, spec.Table)
	b.WriteString("    WHEN old.redacted = 1 AND new.redacted = 0 THEN\n")
	b.WriteString("      RAISE(ABORT, 'redacted rows cannot be un-redacted')\n")
	fmt.Fprintf(&b, "    WHEN %s THEN\n", strings.Join(skeletonConds, "\n      OR "))
	fmt.Fprintf(&b, "      RAISE(ABORT, '%s')\n", spec.SkeletonErrorMessage)
	fmt.Fprintf(&b, "    WHEN new.redacted = 0 AND (\n      %s\n    ) THEN\n", strings.Join(contentConds, "\n      OR "))
	fmt.Fprintf(&b, "      RAISE(ABORT, '%s')\n", spec.ContentErrorMessage)
	fmt.Fprintf(&b, "    WHEN old.redacted = 0 AND new.redacted = 1 AND (\n      %s\n    ) THEN\n", strings.Join(redactChecks, "\n      OR "))
	fmt.Fprintf(&b, "      RAISE(ABORT, '%s')\n", spec.RedactErrorMessage)
	fmt.Fprintf(&b, "    WHEN old.redacted = 1 AND new.redacted = 1 AND (\n      %s\n    ) THEN\n", strings.Join(contentConds, "\n      OR "))
	fmt.Fprintf(&b, "      RAISE(ABORT, '%s')\n", spec.AlreadyRedactedError)
	b.WriteString("  END;\nEND;")
	return b.String()
}

// DDLStatements returns all schema_version = 1 DDL statements (14 tables, indexes, 7 triggers, 0 virtual tables).
func DDLStatements() []string {
	return []string{
		// ====================================================================
		// A. 10 Snapshot Contract Tables
		// ====================================================================
		`CREATE TABLE IF NOT EXISTS meta (
  k TEXT PRIMARY KEY,
  v TEXT NOT NULL
) WITHOUT ROWID;`,

		`CREATE TABLE IF NOT EXISTS core_files (
  name       TEXT PRIMARY KEY CHECK (name IN ('root.md', 'self.md', 'counterpart.md')),
  content    TEXT NOT NULL,
  sha256     TEXT NOT NULL,
  updated_at INTEGER NOT NULL
) WITHOUT ROWID;`,

		`CREATE TRIGGER IF NOT EXISTS core_root_immutable_insert BEFORE INSERT ON core_files
WHEN new.name = 'root.md' AND EXISTS (SELECT 1 FROM core_files WHERE name = 'root.md')
BEGIN
  SELECT RAISE(ABORT, 'core root.md already initialized and cannot be overwritten');
END;`,

		`CREATE TRIGGER IF NOT EXISTS core_root_immutable_update BEFORE UPDATE ON core_files
WHEN old.name = 'root.md'
BEGIN
  SELECT RAISE(ABORT, 'core root.md is immutable once initialized');
END;`,

		`CREATE TRIGGER IF NOT EXISTS core_root_immutable_delete BEFORE DELETE ON core_files
WHEN old.name = 'root.md'
BEGIN
  SELECT RAISE(ABORT, 'core root.md cannot be deleted');
END;`,

		`CREATE TABLE IF NOT EXISTS slot_rules (
  slot_key           TEXT PRIMARY KEY,
  domain             TEXT NOT NULL CHECK (length(trim(domain)) > 0),
  category           TEXT NOT NULL CHECK (category IN ('redline', 'intentional', 'lexicon', 'preference')),
  scope_filter       TEXT NOT NULL DEFAULT '*',
  statement          TEXT NOT NULL,
  premise            TEXT NOT NULL DEFAULT '',
  previous_statement TEXT DEFAULT NULL,
  authority_anchor   TEXT NOT NULL CHECK (length(authority_anchor) > 0),
  decided_at         INTEGER NOT NULL CHECK (decided_at >= 0),
  active             INTEGER NOT NULL DEFAULT 1 CHECK (active IN (0, 1))
) WITHOUT ROWID;`,

		`CREATE INDEX IF NOT EXISTS idx_slot_rules_active ON slot_rules(active, domain, scope_filter, category)
  WHERE active = 1;`,

		`CREATE TABLE IF NOT EXISTS open_works (
  work_key   TEXT PRIMARY KEY,
  scope      TEXT NOT NULL,
  domain     TEXT NOT NULL CHECK (length(trim(domain)) > 0),
  node_id    TEXT NOT NULL,
  actor      TEXT NOT NULL,
  summary    TEXT NOT NULL,
  next_step  TEXT NOT NULL DEFAULT '',
  anchor     TEXT NOT NULL CHECK (length(anchor) > 0),
  updated_at INTEGER NOT NULL,
  status     TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'done'))
) WITHOUT ROWID;`,

		`CREATE INDEX IF NOT EXISTS idx_open_works_active ON open_works(status, domain, scope, updated_at DESC)
  WHERE status = 'open';`,

		`CREATE TABLE IF NOT EXISTS trunk_nodes (
  id               TEXT PRIMARY KEY,
  level            INTEGER NOT NULL CHECK (level IN (0, 1, 2)),
  kind             TEXT NOT NULL CHECK (kind IN ('entry', 'fold', 'correction')),
  domain           TEXT NOT NULL CHECK (length(trim(domain)) > 0),
  day_local        TEXT NOT NULL,
  occurred_at      INTEGER NOT NULL,
  covers_from      TEXT NOT NULL,
  covers_to        TEXT NOT NULL,
  summary_text     TEXT NOT NULL,
  anchors_json     TEXT NOT NULL CHECK (
    json_valid(anchors_json) AND
    (redacted = 1 OR json_array_length(anchors_json) >= 1)
  ),
  covered_ids_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(covered_ids_json)),
  pinned           INTEGER NOT NULL DEFAULT 0 CHECK (pinned IN (0, 1)),
  folded_into      TEXT DEFAULT NULL,
  superseded_by    TEXT DEFAULT NULL,
  redacted         INTEGER NOT NULL DEFAULT 0 CHECK (redacted IN (0, 1)),
  author_model     TEXT NOT NULL,
  created_at       INTEGER NOT NULL,
  CHECK (redacted = 0 OR (summary_text = '[redacted]' AND anchors_json = '[]'))
);`,

		`CREATE INDEX IF NOT EXISTS idx_trunk_active ON trunk_nodes(level, domain, day_local DESC, occurred_at DESC)
  WHERE folded_into IS NULL AND superseded_by IS NULL AND redacted = 0;`,

		`CREATE INDEX IF NOT EXISTS idx_trunk_pinned ON trunk_nodes(pinned, domain, occurred_at DESC)
  WHERE pinned = 1 AND superseded_by IS NULL AND redacted = 0;`,

		`CREATE TRIGGER IF NOT EXISTS trunk_nodes_no_delete BEFORE DELETE ON trunk_nodes
BEGIN
  SELECT RAISE(ABORT, 'trunk_nodes rows cannot be deleted; use folded_into, superseded_by, or redacted');
END;`,

		GenerateImmutableTriggerSQL(TrunkNodesSpec),

		`CREATE TABLE IF NOT EXISTS event_notes (
  id               TEXT PRIMARY KEY,
  occurred_at      INTEGER NOT NULL,
  day_local        TEXT NOT NULL,
  sealed_at        INTEGER NOT NULL,
  scope            TEXT NOT NULL,
  domain           TEXT NOT NULL CHECK (length(trim(domain)) > 0),
  kind             TEXT NOT NULL CHECK (kind IN ('decision', 'pitfall', 'exploration', 'milestone')),
  status_tag       TEXT NOT NULL CHECK (status_tag IN (
    'decided',
    'implemented_unverified',
    'proposed_unconfirmed',
    'abandoned_dead_end',
    'paused_by_context'
  )),
  actor_kind       TEXT NOT NULL CHECK (actor_kind IN ('human', 'main_agent', 'worker', 'legacy')),
  node_id          TEXT NOT NULL DEFAULT '',
  author_model     TEXT NOT NULL DEFAULT '',
  title            TEXT NOT NULL,
  decision         TEXT NOT NULL,
  tech_why         TEXT NOT NULL DEFAULT '',
  human_quote      TEXT NOT NULL DEFAULT '',
  premise          TEXT NOT NULL DEFAULT '',
  pain_summary     TEXT NOT NULL DEFAULT '',
  friction_score   REAL NOT NULL DEFAULT 0.0 CHECK (friction_score >= 0.0),
  anchors_json     TEXT NOT NULL CHECK (
    json_valid(anchors_json) AND
    (redacted = 1 OR json_array_length(anchors_json) >= 1)
  ),
  authority_anchor TEXT DEFAULT NULL,
  supersedes_id    TEXT DEFAULT NULL REFERENCES event_notes(id),
  retracted        INTEGER NOT NULL DEFAULT 0 CHECK (retracted IN (0, 1)),
  retracted_reason TEXT NOT NULL DEFAULT '',
  redacted         INTEGER NOT NULL DEFAULT 0 CHECK (redacted IN (0, 1)),
  CHECK (redacted = 1 OR status_tag <> 'decided' OR (authority_anchor IS NOT NULL AND length(authority_anchor) > 0)),
  CHECK (supersedes_id IS NULL OR supersedes_id <> id),
  CHECK (
    redacted = 0 OR (
      title = '[redacted]'
      AND decision = '[redacted]'
      AND tech_why IN ('[redacted]', '')
      AND human_quote IN ('[redacted]', '')
      AND premise IN ('[redacted]', '')
      AND pain_summary IN ('[redacted]', '')
      AND anchors_json = '[]'
      AND authority_anchor IS NULL
      AND retracted_reason = ''
    )
  )
);`,

		`CREATE INDEX IF NOT EXISTS idx_notes_scope_time ON event_notes(scope, domain, occurred_at DESC)
  WHERE retracted = 0 AND redacted = 0;`,

		`CREATE INDEX IF NOT EXISTS idx_notes_time ON event_notes(domain, occurred_at DESC)
  WHERE retracted = 0 AND redacted = 0;`,

		`CREATE INDEX IF NOT EXISTS idx_notes_supersedes ON event_notes(supersedes_id)
  WHERE supersedes_id IS NOT NULL AND retracted = 0 AND redacted = 0;`,

		`CREATE TRIGGER IF NOT EXISTS event_notes_no_delete BEFORE DELETE ON event_notes
BEGIN
  SELECT RAISE(ABORT, 'event_notes rows cannot be deleted; use retracted or redacted');
END;`,

		GenerateImmutableTriggerSQL(EventNotesSpec),

		`CREATE TABLE IF NOT EXISTS marks (
  trigger_key      TEXT PRIMARY KEY,
  match_tokens     TEXT NOT NULL,
  valence          REAL NOT NULL CHECK (valence >= -1.0 AND valence <= 1.0),
  hit_count        INTEGER NOT NULL DEFAULT 1 CHECK (hit_count >= 1),
  half_life_days   REAL NOT NULL DEFAULT 45.0 CHECK (half_life_days > 0.0),
  lesson           TEXT NOT NULL,
  is_self_friction INTEGER NOT NULL DEFAULT 0 CHECK (is_self_friction IN (0, 1)),
  last_hit_at      INTEGER NOT NULL,
  anchors_json     TEXT NOT NULL CHECK (json_valid(anchors_json) AND json_array_length(anchors_json) >= 1)
) WITHOUT ROWID;`,

		`CREATE TABLE IF NOT EXISTS threads (
  id              TEXT PRIMARY KEY,
  domain          TEXT NOT NULL CHECK (length(trim(domain)) > 0),
  status          TEXT NOT NULL CHECK (status IN ('open', 'confirmed', 'falsified', 'dormant')),
  curiosity       TEXT NOT NULL,
  expectation     TEXT NOT NULL,
  falsify_if      TEXT NOT NULL CHECK (length(trim(falsify_if)) > 0),
  heat            REAL NOT NULL DEFAULT 0.6 CHECK (heat >= 0.0 AND heat <= 1.0),
  opened_at       INTEGER NOT NULL,
  updated_at      INTEGER NOT NULL,
  resolved_at     INTEGER DEFAULT NULL,
  resolution_note TEXT NOT NULL DEFAULT '',
  anchors_json    TEXT NOT NULL CHECK (json_valid(anchors_json) AND json_array_length(anchors_json) >= 1)
);`,

		`CREATE INDEX IF NOT EXISTS idx_threads_status ON threads(status, domain, heat DESC, updated_at DESC);`,

		`CREATE TABLE IF NOT EXISTS proposals (
  id                TEXT PRIMARY KEY,
  domain            TEXT NOT NULL CHECK (length(trim(domain)) > 0),
  kind              TEXT NOT NULL CHECK (kind IN ('rule_add', 'rule_update', 'rule_retire', 'manual_tune')),
  reason            TEXT NOT NULL CHECK (reason IN ('premise_falsified', 'stable_pattern', 'self_friction')),
  target_key        TEXT NOT NULL DEFAULT '',
  summary           TEXT NOT NULL,
  payload_json      TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(payload_json)),
  anchors_json      TEXT NOT NULL CHECK (
    json_valid(anchors_json) AND
    (status = 'expired' OR json_array_length(anchors_json) >= 1)
  ),
  status            TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'approved', 'rejected', 'expired')),
  created_at        INTEGER NOT NULL,
  resolved_at       INTEGER DEFAULT NULL,
  resolution_note   TEXT NOT NULL DEFAULT '',
  resolution_anchor TEXT DEFAULT NULL
);`,

		`CREATE INDEX IF NOT EXISTS idx_proposals_pending ON proposals(status, domain, created_at DESC)
  WHERE status = 'pending';`,

		`CREATE TABLE IF NOT EXISTS processed_ops (
  op_id        TEXT PRIMARY KEY,
  kind         TEXT NOT NULL,
  status       TEXT NOT NULL CHECK (status IN ('applied', 'rejected')),
  reason       TEXT NOT NULL DEFAULT '',
  processed_at INTEGER NOT NULL
) WITHOUT ROWID;`,

		// ====================================================================
		// B. 4 Compiler-Internal Tables (dropped from exported snapshot.db)
		// ====================================================================
		`CREATE TABLE IF NOT EXISTS core_diffs (
  id                    INTEGER PRIMARY KEY,
  target_file           TEXT NOT NULL CHECK (target_file IN ('self.md', 'counterpart.md')),
  changed_lines         INTEGER NOT NULL CHECK (changed_lines >= 1),
  unified_diff          TEXT NOT NULL,
  evidence_anchors_json TEXT NOT NULL CHECK (json_valid(evidence_anchors_json) AND json_array_length(evidence_anchors_json) >= 1),
  author_model          TEXT NOT NULL,
  created_at            INTEGER NOT NULL
);`,

		`CREATE INDEX IF NOT EXISTS idx_core_diffs_target_time ON core_diffs(target_file, created_at DESC);`,

		`CREATE TABLE IF NOT EXISTS session_bindings (
  node_id         TEXT NOT NULL,
  node_name       TEXT NOT NULL DEFAULT '',
  session_key     TEXT NOT NULL,
  host            TEXT NOT NULL,
  host_session_id TEXT NOT NULL DEFAULT '',
  scope           TEXT NOT NULL,
  domain          TEXT NOT NULL CHECK (length(trim(domain)) > 0),
  parent_ref      TEXT NOT NULL DEFAULT '',
  persona_mode    TEXT NOT NULL CHECK (persona_mode IN ('interactive', 'worker', 'off')),
  bound_at        INTEGER NOT NULL,
  PRIMARY KEY (node_id, session_key)
) WITHOUT ROWID;`,

		`CREATE INDEX IF NOT EXISTS idx_session_bindings_scope ON session_bindings(scope, bound_at DESC);`,

		`CREATE INDEX IF NOT EXISTS idx_session_bindings_host_sid ON session_bindings(host_session_id)
  WHERE host_session_id <> '';`,

		`CREATE TABLE IF NOT EXISTS episodes (
  source_id          TEXT NOT NULL,
  node_id            TEXT NOT NULL,
  session_key        TEXT NOT NULL,
  first_seq          INTEGER NOT NULL CHECK (first_seq >= 0),
  last_seq           INTEGER NOT NULL CHECK (last_seq >= first_seq),
  first_msg_id       INTEGER NOT NULL CHECK (first_msg_id >= 1),
  last_msg_id        INTEGER NOT NULL CHECK (last_msg_id >= first_msg_id),
  last_msg_time      INTEGER NOT NULL DEFAULT 0 CHECK (last_msg_time >= 0),
  content_rev        INTEGER NOT NULL DEFAULT 0 CHECK (content_rev >= 0),
  prefix_hash        TEXT NOT NULL DEFAULT '',
  scope              TEXT NOT NULL,
  domain             TEXT NOT NULL CHECK (length(trim(domain)) > 0),
  mode               TEXT NOT NULL CHECK (mode IN ('interactive', 'worker', 'scheduled', 'automated', 'off')),
  status             TEXT NOT NULL CHECK (status IN ('compiled', 'skipped_quiet', 'retry_pending', 'quarantined')),
  retry_count        INTEGER NOT NULL DEFAULT 0 CHECK (retry_count >= 0),
  tool_calls         INTEGER NOT NULL DEFAULT 0 CHECK (tool_calls >= 0),
  has_human_redirect INTEGER NOT NULL DEFAULT 0 CHECK (has_human_redirect IN (0, 1)),
  occurred_at        INTEGER NOT NULL,
  updated_at         INTEGER NOT NULL,
  PRIMARY KEY (source_id, node_id, session_key, first_seq)
) WITHOUT ROWID;`,

		`CREATE INDEX IF NOT EXISTS idx_episodes_status ON episodes(status, occurred_at DESC);`,

		`CREATE INDEX IF NOT EXISTS idx_episodes_session ON episodes(source_id, node_id, session_key, last_seq DESC);`,

		`CREATE TABLE IF NOT EXISTS tombstones (
  source_anchor TEXT PRIMARY KEY,
  reason        TEXT NOT NULL DEFAULT '',
  created_at    INTEGER NOT NULL
) WITHOUT ROWID;`,
	}
}

// Apply executes the complete schema_version = 1 DDL on db inside a transaction.
func Apply(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin schema tx: %w", err)
	}
	defer tx.Rollback()

	for i, stmt := range DDLStatements() {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("exec ddl stmt #%d: %w", i, err)
		}
	}
	return tx.Commit()
}
