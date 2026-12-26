package spinetest_test

import (
	"context"
	"database/sql"
	"io"
	"net"
	"net/http"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/source"
	"github.com/Hebi8/hebi8-spine/internal/spinetest"
	"github.com/Hebi8/hebi8-spine/internal/store"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

func TestNewEnvSeedExportAndShortUnixSocketWithVeryLongFunctionNameOnDarwin(t *testing.T) {
	t.Parallel()
	env := spinetest.NewEnv(t, spinetest.WithRoot("Test root."), spinetest.WithNode("n01", "desk"))
	meta := env.SeedAndExport(func(tx *sql.Tx) {
		if _, err := store.UpsertSlotRule(t.Context(), tx, env.Config, store.SlotRuleInput{
			SlotKey:         "rl:test",
			Domain:          "work",
			Category:        "redline",
			ScopeFilter:     "*",
			Statement:       "Keep hot path local.",
			AuthorityAnchor: "cli://desk@t1796399999000",
			DecidedAt:       env.NowMs - 1000,
		}); err != nil {
			t.Fatal(err)
		}
	})
	if meta.Rev == 0 || meta.Epoch == "" {
		t.Fatalf("expected non-zero snapshot meta, got %+v", meta)
	}

	repoDir := env.MakeGitRepo("repos/sync-bus", "acme/sync-bus")
	info := spine.ResolveScope(env.Config, repoDir, "", "", "")
	if info.Scope != "repo:acme/sync-bus" {
		t.Fatalf("ResolveScope = %q, want repo:acme/sync-bus", info.Scope)
	}

	st, err := env.Reader().LoadOpeningState(t.Context(), env.NowMs, info.Scope)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.SlotRules) != 1 || st.SlotRules[0].SlotKey != "rl:test" {
		t.Fatalf("unexpected SlotRules: %+v", st.SlotRules)
	}

	sock := spinetest.ListenUnixHTTP(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	if len(sock) >= 100 {
		t.Fatalf("unix socket path %q too long (%d bytes)", sock, len(sock))
	}
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sock)
			},
		},
	}
	resp, err := client.Get("http://unix/health")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "ok" {
		t.Fatalf("unexpected unix response %q", string(body))
	}

	fs := spinetest.NewFakeSource()
	fs.AddSession("n01", "desk", "codex:s1", env.NowMs, source.RawMessage{ID: 1, Seq: 0, Role: "user", Text: "hi"})
	batch, err := fs.LoadMessages(t.Context(), source.SessionRef{NodeID: "n01", SessionKey: "codex:s1"}, 0, 0)
	if err != nil || len(batch.Messages) != 1 || fs.CountLoads("codex:s1") != 1 {
		t.Fatalf("FakeSource unexpected result: batch=%+v err=%v", batch, err)
	}
}
