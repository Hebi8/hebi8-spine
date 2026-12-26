package spine

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
)

func TestParseStringArrayJSON(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		`[]`, `[""]`, `["h8c://desk/codex:sample#id1"]`,
		`["h8c://desk/codex:sample#id1","git://example/demo@abc1234"]`,
		`["n_20261205_1","n_20261205_2"]`, `["开头","a,b","","末尾"]`,
		`["escaped \"quote\"","back\\slash","\u4e2d\u6587"]`,
		`[ "a", "b" ]`, `["a", "b"]`, `["a",null,"b"]`, `null`,
		"[\"bad\xff\"]", "[\"bad\nline\"]", `["]`,
	} {
		var want []string
		_ = json.Unmarshal([]byte(raw), &want)
		got := parseStringArrayJSON(raw)
		if (got == nil) != (want == nil) || !slices.Equal(got, want) {
			t.Errorf("parseStringArrayJSON(%q) = %#v, want %#v", raw, got, want)
		}
	}
}

func BenchmarkParseStringArrayJSON(b *testing.B) {
	const raw = `["h8c://desk/codex:sample#id1","h8c://desk/codex:sample#id2","git://example/demo@abc1234"]`
	b.ReportAllocs()
	for b.Loop() {
		parseStringArrayJSON(raw)
	}
}

func TestReaderRejectsInvalidSnapshot(t *testing.T) {
	t.Parallel()
	paths := config.Paths{CacheDir: t.TempDir(), DataDir: t.TempDir()}
	if err := os.WriteFile(paths.SnapshotDB(), []byte("invalid snapshot"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := NewReader(paths, config.DefaultConfig(config.ProfileCompanion))
	defer r.Close()
	if _, err := r.LoadState(t.Context(), 1); err == nil {
		t.Error("LoadState accepted a corrupt snapshot")
	}
	if _, err := r.LoadOpeningState(t.Context(), 1, "repo:example/demo"); err == nil {
		t.Error("LoadOpeningState accepted a corrupt snapshot")
	}
	if _, err := r.HasOpIDLockFree(t.Context(), "sample"); err == nil {
		t.Error("HasOpIDLockFree accepted a corrupt snapshot")
	}
}

func TestSnapshotReaderFileIdentity(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "standalone.db")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	r := NewSnapshotReader(path, config.DefaultConfig(config.ProfileCompanion))
	defer r.Close()
	check := func(changed bool) {
		t.Helper()
		prev := r.db
		if err := r.refreshHandle(); err != nil {
			t.Fatal(err)
		}
		if (prev != r.db) != changed {
			t.Fatalf("expected changed=%v", changed)
		}
	}
	check(true)
	check(false)
	stamp := r.file.ModTime().Add(-time.Hour)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	check(true)
	if err := os.WriteFile(path, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	check(true)
	tmp := path + ".next"
	if err := os.WriteFile(tmp, []byte("y"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(tmp, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
	previous := r.db
	var wg sync.WaitGroup
	handles := make(chan *sql.DB, 12)
	for range cap(handles) {
		wg.Go(func() {
			if err := r.refreshHandle(); err != nil {
				t.Error(err)
				return
			}
			r.mu.RLock()
			handles <- r.db
			r.mu.RUnlock()
		})
	}
	wg.Wait()
	close(handles)
	if r.db == previous {
		t.Fatal("new inode with identical size and timestamp retained the old handle")
	}
	for db := range handles {
		if db != r.db {
			t.Fatal("duplicate refresh retired a fresh handle")
		}
	}
	check(false)
}
