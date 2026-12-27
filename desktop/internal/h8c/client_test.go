package h8c

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/Hebi8/hebi8-spine/desktop/internal/testutil"
)

func TestClientEndpointsAndErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	missingDir, err := os.MkdirTemp("", "h8c-m-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(missingDir) })
	missing := NewClient(filepath.Join(missingDir, "missing.sock"))
	if _, err := missing.Status(ctx); !errors.Is(err, ErrSocketUnavailable) {
		t.Fatalf("expected ErrSocketUnavailable, got %v", err)
	}

	var gotSearch, gotMessages, gotForget string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/status", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"node_id":"n1"}`))
	})
	mux.HandleFunc("GET /v1/peers", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"peers":[]}`))
	})
	mux.HandleFunc("POST /v1/refresh", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	mux.HandleFunc("GET /v1/sessions", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"sessions":[]}`))
	})
	mux.HandleFunc("GET /v1/sessions/messages", func(w http.ResponseWriter, r *http.Request) {
		gotMessages = r.URL.RawQuery
		_, _ = w.Write([]byte(`{"messages":[]}`))
	})
	mux.HandleFunc("GET /v1/sessions/search", func(w http.ResponseWriter, r *http.Request) {
		gotSearch = r.URL.RawQuery
		_, _ = w.Write([]byte(`{"hits":[]}`))
	})
	mux.HandleFunc("POST /v1/sessions/forget", func(w http.ResponseWriter, r *http.Request) {
		gotForget = r.URL.RawQuery
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	mux.HandleFunc("GET /v1/sessions/purged", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"purged":[]}`))
	})

	c := NewClient(testutil.ListenUnixHTTP(t, mux))
	if _, err := c.Status(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Peers(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Sessions(ctx, SessionsQuery{Node: "n1", Agent: "webchat:gemini", Limit: 10}); err != nil {
		t.Fatal(err)
	}
	rev := int64(3)
	before, aroundAfter := 2, 1
	if _, err := c.Messages(ctx, MessagesQuery{Node: "n1", Key: "k1", Around: 5, Before: &before, AroundAfter: &aroundAfter, Rev: &rev}); err != nil {
		t.Fatal(err)
	}
	if gotMessages != "after=1&around=5&before=2&key=k1&node=n1&rev=3" {
		t.Fatalf("unexpected messages query: %s", gotMessages)
	}
	errsFlag := true
	bySess := true
	if _, err := c.Search(ctx, SearchQuery{Q: "hello", Tool: "bash", Errors: &errsFlag, BySession: &bySess, Limit: 5}); err != nil {
		t.Fatal(err)
	}
	if gotSearch != "by_session=true&error=true&limit=5&q=hello&tool=bash" {
		t.Fatalf("unexpected search query: %s", gotSearch)
	}
	if _, err := c.Forget(ctx, "n1", "webchat:gemini:c1"); err != nil {
		t.Fatal(err)
	}
	if gotForget != "key=webchat%3Agemini%3Ac1&node=n1" {
		t.Fatalf("unexpected forget query: %s", gotForget)
	}
	if _, err := c.Purged(ctx, "cursor1", 20); err != nil {
		t.Fatal(err)
	}
}
