package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/Hebi8/hebi8-spine/internal/schema"
)

// SnapshotMeta is the sidecar metadata written to snapshots/latest.meta.json (doc 03 §IV.2.B).
// File-level sha256 lives ONLY here, never inside the DB's meta table (preventing self-referential hash paradox).
type SnapshotMeta struct {
	SchemaVersion    int    `json:"schema_version"`
	MinReaderVersion int    `json:"min_reader_version"`
	Epoch            string `json:"epoch"`
	Rev              int64  `json:"rev"`
	SHA256           string `json:"sha256"`
	GeneratedAt      int64  `json:"generated_at"`
}

// ExportSnapshot exports a physical 10-table read-only snapshot from spine.db:
// 1. VACUUM INTO temporary copy
// 2. DROP the 4 compiler-internal tables + journal_mode=DELETE + secure_delete=ON + VACUUM + fsync
// 3. Read-only verification: exact 10 tables (0 virtual), journal_mode=delete, quick_check=ok, foreign_key_check=0
// 4. Compute uncompressed .db sha256, write snapshots/latest.db.zst and snapshots/latest.meta.json
// 5. Atomically install $H8S_CACHE_DIR/snapshot.db via os.CreateTemp + fsync + os.Rename (0600).
func (w *Writer) ExportSnapshot(ctx context.Context) (SnapshotMeta, error) {
	if err := w.paths.EnsureDirs(); err != nil {
		return SnapshotMeta{}, err
	}

	tmpDir, err := os.MkdirTemp(w.paths.SnapshotsDir(), ".export-*")
	if err != nil {
		return SnapshotMeta{}, fmt.Errorf("create export temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	rawPath := filepath.Join(tmpDir, "snapshot.db")

	// Step 1: VACUUM INTO clean standalone snapshot file.
	if _, err := w.db.ExecContext(ctx, `VACUUM INTO ?`, rawPath); err != nil {
		return SnapshotMeta{}, fmt.Errorf("VACUUM INTO snapshot: %w", err)
	}

	// Step 2: Open raw snapshot, DROP the 4 compiler-internal tables, switch to DELETE journal mode, VACUUM, close, fsync.
	if err := stripInternalTablesAndVacuum(ctx, rawPath); err != nil {
		return SnapshotMeta{}, err
	}
	if err := fsyncFile(rawPath); err != nil {
		return SnapshotMeta{}, fmt.Errorf("fsync exported snapshot: %w", err)
	}

	// Step 3: Read-only verification of physical 10-table contract and integrity.
	meta, err := VerifySnapshotFile(ctx, rawPath)
	if err != nil {
		return SnapshotMeta{}, err
	}

	// Step 4: Compute file-level sha256 of raw uncompressed snapshot.db and write zstd + meta sidecar.
	rawBytes, err := os.ReadFile(rawPath)
	if err != nil {
		return SnapshotMeta{}, fmt.Errorf("read verified snapshot: %w", err)
	}
	sum := sha256.Sum256(rawBytes)
	meta.SHA256 = hex.EncodeToString(sum[:])
	meta.GeneratedAt = time.Now().UnixMilli()

	enc, err := zstd.NewWriter(nil)
	if err != nil {
		return SnapshotMeta{}, fmt.Errorf("init zstd encoder: %w", err)
	}
	compressed := enc.EncodeAll(rawBytes, make([]byte, 0, len(rawBytes)/2))
	_ = enc.Close()

	if err := atomicWriteFile(w.paths.SnapshotsDir(), "latest-*.db.zst.tmp", w.paths.LatestSnapshotZst(), compressed); err != nil {
		return SnapshotMeta{}, fmt.Errorf("write latest.db.zst: %w", err)
	}

	metaBytes, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return SnapshotMeta{}, err
	}
	metaBytes = append(metaBytes, '\n')
	if err := atomicWriteFile(w.paths.SnapshotsDir(), "latest-*.meta.json.tmp", w.paths.LatestSnapshotMeta(), metaBytes); err != nil {
		return SnapshotMeta{}, fmt.Errorf("write latest.meta.json: %w", err)
	}

	// Step 5: Atomically install $H8S_CACHE_DIR/snapshot.db via same-dir CreateTemp + fsync + Rename.
	if err := atomicWriteFile(w.paths.CacheDir, "snapshot-*.db.tmp", w.paths.SnapshotDB(), rawBytes); err != nil {
		return SnapshotMeta{}, fmt.Errorf("install cache snapshot.db: %w", err)
	}

	return meta, nil
}

func stripInternalTablesAndVacuum(ctx context.Context, rawPath string) error {
	u := &url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(rawPath),
		RawQuery: "_pragma=busy_timeout(5000)",
	}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return fmt.Errorf("open raw snapshot for stripping: %w", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	if err := sanitizeTaintedCoreFilesInSnapshot(ctx, db); err != nil {
		return err
	}

	stmts := []string{
		"DELETE FROM meta WHERE k GLOB 'core_taint:*' OR k GLOB 'slot_prev_anchor:*' OR k GLOB 'slot_stmt_anchor:*' OR k GLOB 'session_off_at:*';",
		"PRAGMA foreign_keys = OFF;",
		"PRAGMA secure_delete = ON;",
		"DROP TRIGGER IF EXISTS trunk_nodes_no_delete;",
		"DELETE FROM trunk_nodes WHERE COALESCE(superseded_by, '') <> '';",
		`CREATE TRIGGER IF NOT EXISTS trunk_nodes_no_delete BEFORE DELETE ON trunk_nodes
BEGIN
  SELECT RAISE(ABORT, 'trunk_nodes rows cannot be deleted; use folded_into, superseded_by, or redacted');
END;`,
	}
	for _, tbl := range schema.InternalTables {
		stmts = append(stmts, fmt.Sprintf("DROP TABLE IF EXISTS %s;", tbl))
	}
	stmts = append(stmts,
		"PRAGMA journal_mode = DELETE;",
		"VACUUM;",
		"PRAGMA journal_mode = DELETE;",
	)
	for _, s := range stmts {
		if _, err := db.ExecContext(ctx, s); err != nil {
			return fmt.Errorf("strip snapshot exec %q: %w", s, err)
		}
	}
	return db.Close()
}

func sanitizeTaintedCoreFilesInSnapshot(ctx context.Context, db *sql.DB) error {
	redactedIDs, err := loadRedactedNoteIDs(ctx, db)
	if err != nil {
		return fmt.Errorf("load redacted notes for snapshot: %w", err)
	}
	if len(redactedIDs) == 0 {
		return nil
	}

	for _, name := range []string{"self.md", "counterpart.md"} {
		var curContent string
		if err := db.QueryRowContext(ctx, `SELECT content FROM core_files WHERE name = ?`, name).Scan(&curContent); err != nil {
			if err == sql.ErrNoRows {
				continue
			}
			return fmt.Errorf("load core file %s for snapshot strip: %w", name, err)
		}
		stripped := stripRedactedCoreLines(curContent, redactedIDs)
		if stripped == curContent {
			continue
		}
		if stripped == "" {
			if _, err := db.ExecContext(ctx, `DELETE FROM core_files WHERE name = ?`, name); err != nil {
				return fmt.Errorf("delete stripped core file %s in snapshot: %w", name, err)
			}
		} else {
			if _, err := db.ExecContext(ctx, `UPDATE core_files SET content = ?, sha256 = ? WHERE name = ?`,
				stripped, sha256Hex(stripped), name); err != nil {
				return fmt.Errorf("update stripped core file %s in snapshot: %w", name, err)
			}
		}
	}
	return nil
}

// VerifySnapshotFile opens a snapshot .db read-only and verifies:
// - Physical table list strictly equals the 10 snapshot contract tables (0 virtual tables, 0 internal tables)
// - PRAGMA journal_mode == "delete"
// - PRAGMA quick_check == "ok"
// - PRAGMA foreign_key_check returns 0 rows
// - meta contains valid schema_version, min_reader_version, epoch, rev.
func VerifySnapshotFile(ctx context.Context, path string) (SnapshotMeta, error) {
	u := &url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(path),
		RawQuery: "mode=ro",
	}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return SnapshotMeta{}, fmt.Errorf("open snapshot for verification: %w", err)
	}
	defer db.Close()

	// 1. Check exact table set (no internal tables, no virtual tables).
	rows, err := db.QueryContext(ctx, `
SELECT name, sql FROM sqlite_master
WHERE type = 'table' AND name NOT LIKE 'sqlite_%'
ORDER BY name;`)
	if err != nil {
		return SnapshotMeta{}, fmt.Errorf("query snapshot tables: %w", err)
	}
	var tables []string
	for rows.Next() {
		var name string
		var createSQL sql.NullString
		if err := rows.Scan(&name, &createSQL); err != nil {
			rows.Close()
			return SnapshotMeta{}, err
		}
		if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(createSQL.String)), "CREATE VIRTUAL TABLE") {
			rows.Close()
			return SnapshotMeta{}, fmt.Errorf("snapshot contains forbidden virtual table %q", name)
		}
		tables = append(tables, name)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return SnapshotMeta{}, err
	}
	if !slices.Equal(tables, schema.SnapshotTables) {
		return SnapshotMeta{}, fmt.Errorf("snapshot table mismatch: got %v, want %v", tables, schema.SnapshotTables)
	}

	// 2. Check journal_mode == delete.
	var jmode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode;").Scan(&jmode); err != nil {
		return SnapshotMeta{}, fmt.Errorf("read snapshot journal_mode: %w", err)
	}
	if !strings.EqualFold(jmode, "delete") {
		return SnapshotMeta{}, fmt.Errorf("snapshot journal_mode is %q, want delete", jmode)
	}

	// 3. Check PRAGMA quick_check == ok.
	qcRows, err := db.QueryContext(ctx, "PRAGMA quick_check;")
	if err != nil {
		return SnapshotMeta{}, fmt.Errorf("PRAGMA quick_check: %w", err)
	}
	var qc []string
	for qcRows.Next() {
		var line string
		if err := qcRows.Scan(&line); err != nil {
			qcRows.Close()
			return SnapshotMeta{}, err
		}
		qc = append(qc, line)
	}
	qcRows.Close()
	if len(qc) != 1 || qc[0] != "ok" {
		return SnapshotMeta{}, fmt.Errorf("snapshot quick_check failed: %v", qc)
	}

	// 4. Check PRAGMA foreign_key_check has 0 rows.
	fkRows, err := db.QueryContext(ctx, "PRAGMA foreign_key_check;")
	if err != nil {
		return SnapshotMeta{}, fmt.Errorf("PRAGMA foreign_key_check: %w", err)
	}
	hasFKViolation := fkRows.Next()
	fkRows.Close()
	if hasFKViolation {
		return SnapshotMeta{}, fmt.Errorf("snapshot foreign_key_check reported violations")
	}

	// 5. Read meta fields.
	meta := SnapshotMeta{}
	mRows, err := db.QueryContext(ctx, `SELECT k, v FROM meta`)
	if err != nil {
		return SnapshotMeta{}, fmt.Errorf("query snapshot meta: %w", err)
	}
	kv := make(map[string]string)
	for mRows.Next() {
		var k, v string
		if err := mRows.Scan(&k, &v); err != nil {
			mRows.Close()
			return SnapshotMeta{}, err
		}
		kv[k] = v
	}
	mRows.Close()

	meta.SchemaVersion, _ = strconv.Atoi(kv["schema_version"])
	meta.MinReaderVersion, _ = strconv.Atoi(kv["min_reader_version"])
	meta.Epoch = kv["epoch"]
	meta.Rev, _ = strconv.ParseInt(kv["rev"], 10, 64)
	if meta.SchemaVersion <= 0 {
		return SnapshotMeta{}, fmt.Errorf("snapshot missing valid meta.schema_version")
	}
	if meta.MinReaderVersion > schema.SchemaVersion {
		return SnapshotMeta{}, fmt.Errorf("snapshot requires reader version >= %d (binary supports %d)", meta.MinReaderVersion, schema.SchemaVersion)
	}
	return meta, nil
}

func fsyncFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	syncErr := f.Sync()
	closeErr := f.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

func atomicWriteFile(dir, pattern, dst string, data []byte) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		return err
	}
	cleanup = false
	return nil
}
