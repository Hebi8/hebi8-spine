package source_test

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/source"
	"github.com/Hebi8/hebi8-spine/internal/spinetest"
)

func TestRecordSearchRequiresCoverageOnTheRequestedNode(t *testing.T) {
	t.Parallel()
	const id = "0000000000000001"
	cases := map[string]struct {
		nodes string
		ok    bool
		since int64
	}{
		"live":     {`[{"id":"0000000000000001","name":"desk","searched":"live","scanned_since":1700000000100}]`, true, 1700000000100},
		"archive":  {`[{"node_id":"0000000000000001","searched":"archive"}]`, true, 0},
		"copies":   {`[{"id":"0000000000000001","searched":"copies"}]`, false, 0},
		"none":     {`[{"id":"0000000000000001","searched":"none"}]`, false, 0},
		"partial":  {`[{"id":"0000000000000001","searched":"live","partial":true}]`, false, 0},
		"wrong-id": {`[{"id":"0000000000000002","searched":"live"}]`, false, 0},
		"mismatch": {`[{"id":"0000000000000001","node_id":"0000000000000002","searched":"live"}]`, false, 0},
		"no-id":    {`[{"name":"desk","searched":"live"}]`, false, 0},
		"absent":   {`[]`, false, 0},
	}
	sock := spinetest.ListenUnixHTTP(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/v1/sessions/search" || q.Get("node") != id {
			t.Errorf("unexpected route %s", r.URL)
		}
		fmt.Fprintf(w, `{"nodes":%s,"hits":[{"ref":"desk/codex:source","id":9,"rev":7}]}`, cases[q.Get("q")].nodes)
	}))
	reader := source.NewH8CReader(sock)
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := reader.FindRecordCandidates(t.Context(), id, name)
			if !c.ok {
				if !errors.Is(err, source.ErrSessionIncomplete) {
					t.Fatalf("unproven coverage: %+v %v", got, err)
				}
			} else if err != nil || len(got) != 1 || got[0].ScannedSince != c.since || got[0].Ref.NodeID != id {
				t.Fatal(got, err)
			}
		})
	}
}
