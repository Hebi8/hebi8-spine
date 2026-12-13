package spine

import (
	"encoding/json"
	"os"
	"slices"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/config"
)

func TestParseStringArrayJSON(t *testing.T) {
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
