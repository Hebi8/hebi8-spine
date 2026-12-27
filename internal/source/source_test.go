package source_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/internal/source"
	"github.com/Hebi8/hebi8-spine/internal/spinetest"
)

func TestH8CReaderScanCandidatesAndLoadMessages(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("since") != "1796000000000" {
			t.Errorf("unexpected since=%q", q.Get("since"))
		}
		after := q.Get("after")
		w.Header().Set("Content-Type", "application/json")
		if after == "" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sessions": []map[string]any{
					{
						"node_id":      "0123456789abcdef",
						"node":         "desk",
						"key":          "claude-code:sess1",
						"agent":        "claude-code",
						"project_path": "/work/sync-bus",
						"created_at":   "2026-12-04T09:00:00.123Z",
						"updated_at":   "2026-12-04T09:30:00.456Z",
						"messages":     3,
						"gone":         false,
					},
				},
				"next": "cursor_page_2",
			})
			return
		}
		if after == "cursor_page_2" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sessions": []map[string]any{
					{
						"node_id":      "fedcba9876543210",
						"node":         "laptop",
						"key":          "codex:sess2",
						"agent":        "codex",
						"project_path": "/work/app",
						"created_at":   "2026-12-04T10:00:00Z",
						"updated_at":   "2026-12-04T10:15:00Z",
						"messages":     5,
						"gone":         true,
					},
				},
			})
			return
		}
		http.Error(w, "bad cursor", http.StatusBadRequest)
	})

	mux.HandleFunc("/v1/sessions/messages", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		key := q.Get("key")
		after, _ := strconv.ParseInt(q.Get("after"), 10, 64)
		if key != "claude-code:sess1" {
			http.NotFound(w, r)
			return
		}
		// Simulate byte-budget short page: limit=500, but page 1 returns 2 msgs and next=5.
		w.Header().Set("Content-Type", "application/json")
		if after == 0 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"rev":  12,
				"next": 5,
				"session": map[string]any{
					"node_id": "0123456789abcdef",
					"node":    "desk",
					"key":     key,
				},
				"messages": []map[string]any{
					{"id": 1, "seq": 0, "role": "user", "time": 1796374800000, "text": "先确认方案"},
					{
						"id": 5, "seq": 1, "role": "assistant", "time": 1796374860000, "text": "建议选 B",
						"truncated": true, "calls_dropped": 1,
						"calls": []map[string]any{
							{"tool": "bash", "input": "go test", "output": "ok", "error": false, "truncated": true},
						},
					},
				},
			})
			return
		}
		if after == 5 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"rev":  12,
				"next": 0,
				"messages": []map[string]any{
					{"id": 9, "seq": 2, "role": "user", "time": 1796374920000, "text": "按照b吧", "kind": ""},
				},
			})
			return
		}
		http.NotFound(w, r)
	})

	sockPath := spinetest.ListenUnixHTTP(t, mux)
	reader := source.NewH8CReader(sockPath)
	ctx := t.Context()

	// 1. ScanCandidates pagination + RFC3339Nano parsing
	cands, err := reader.ScanCandidates(ctx, 1796000000000)
	if err != nil {
		t.Fatalf("ScanCandidates: %v", err)
	}
	if len(cands) != 2 {
		t.Fatalf("expected 2 candidates across 2 pages, got %d", len(cands))
	}
	if cands[0].Ref.NodeID != "0123456789abcdef" || cands[0].Ref.NodeName != "desk" || cands[0].CreatedAtMs <= 0 || cands[0].UpdatedAtMs <= cands[0].CreatedAtMs {
		t.Fatalf("unexpected candidate[0]: %+v", cands[0])
	}
	if !cands[1].Gone || cands[1].MessageCount != 5 {
		t.Fatalf("unexpected candidate[1]: %+v", cands[1])
	}

	// 2. LoadMessages follows byte-budgeted short page next != 0
	batch, err := reader.LoadMessages(ctx, cands[0].Ref, 0, 0)
	if err != nil {
		t.Fatalf("LoadMessages sess1: %v", err)
	}
	if batch.Rev != 12 || len(batch.Messages) != 3 {
		t.Fatalf("expected rev=12 and 3 messages across 2 pages, got rev=%d len=%d", batch.Rev, len(batch.Messages))
	}
	if batch.Messages[1].Truncated != true || batch.Messages[1].CallsDropped != 1 || len(batch.Messages[1].Calls) != 1 || !batch.Messages[1].Calls[0].Truncated {
		t.Fatalf("message metadata/calls not preserved: %+v", batch.Messages[1])
	}
	if batch.Messages[2].Anchor != "h8c://desk/claude-code:sess1#id9" {
		t.Fatalf("unexpected anchor: %q", batch.Messages[2].Anchor)
	}
	if err := guard.ValidateAnchor(batch.Messages[2].Anchor, false); err != nil {
		t.Fatalf("generated anchor failed guard validation: %v", err)
	}
}

func TestH8CReaderRevFlipAndErrorClassification(t *testing.T) {
	t.Parallel()
	var revFlipCalls atomic.Int32

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/sessions/messages", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		key := q.Get("key")
		after, _ := strconv.ParseInt(q.Get("after"), 10, 64)

		switch key {
		case "codex:revflip":
			// First attempt changes rev on page 2 -> reader must retry from scratch and succeed on attempt 2.
			n := revFlipCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if after == 0 && n == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"rev":  1,
					"next": 2,
					"messages": []map[string]any{
						{"id": 2, "seq": 0, "role": "user", "time": 1796374800000, "text": "old rev"},
					},
				})
				return
			}
			if after == 2 && n == 2 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"rev":  2,
					"next": 0,
					"messages": []map[string]any{
						{"id": 3, "seq": 1, "role": "assistant", "time": 1796374810000, "text": "mismatch"},
					},
				})
				return
			}
			if after == 0 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"rev":  2,
					"next": 2,
					"messages": []map[string]any{
						{"id": 2, "seq": 0, "role": "user", "time": 1796374800000, "text": "consistent page 1"},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"rev":  2,
				"next": 0,
				"messages": []map[string]any{
					{"id": 4, "seq": 1, "role": "assistant", "time": 1796374820000, "text": "consistent page 2"},
				},
			})
			return

		case "codex:stale":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"rev":   3,
				"stale": true,
				"next":  0,
				"messages": []map[string]any{
					{"id": 1, "seq": 0, "role": "user", "text": "partial"},
				},
			})
			return

		case "codex:incomplete":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"rev":        3,
				"incomplete": true,
				"next":       0,
				"messages":   []map[string]any{},
			})
			return

		case "codex:gone503":
			http.Error(w, "offline and not cached", http.StatusServiceUnavailable)
			return

		case "codex:missing404":
			http.Error(w, "no such session", http.StatusNotFound)
			return
		}
		http.NotFound(w, r)
	})

	sockPath := spinetest.ListenUnixHTTP(t, mux)
	reader := source.NewH8CReader(sockPath)
	ctx := t.Context()

	// Cross-page rev flip retries cleanly and succeeds.
	revBatch, err := reader.LoadMessages(ctx, source.SessionRef{NodeID: "0123456789abcdef", NodeName: "desk", SessionKey: "codex:revflip"}, 0, 0)
	if err != nil {
		t.Fatalf("LoadMessages revflip should succeed on retry: %v", err)
	}
	if revBatch.Rev != 2 || len(revBatch.Messages) != 2 || revBatch.Messages[0].Text != "consistent page 1" {
		t.Fatalf("unexpected revflip result: %+v", revBatch)
	}

	// stale / incomplete -> ErrSessionIncomplete (never treated as forgotten).
	if staleBatch, err := reader.LoadMessages(ctx, source.SessionRef{NodeID: "0123456789abcdef", SessionKey: "codex:stale"}, 0, 0); !errors.Is(err, source.ErrSessionIncomplete) || !staleBatch.Stale {
		t.Fatalf("expected ErrSessionIncomplete for stale, got batch=%+v err=%v", staleBatch, err)
	}
	if incBatch, err := reader.LoadMessages(ctx, source.SessionRef{NodeID: "0123456789abcdef", SessionKey: "codex:incomplete"}, 0, 0); !errors.Is(err, source.ErrSessionIncomplete) || !incBatch.Incomplete {
		t.Fatalf("expected ErrSessionIncomplete for incomplete, got batch=%+v err=%v", incBatch, err)
	}

	// HTTP 503 (uncached gone) & 404 -> ErrSessionUnavailable (never treated as forgotten).
	if b503, err := reader.LoadMessages(ctx, source.SessionRef{NodeID: "0123456789abcdef", SessionKey: "codex:gone503"}, 0, 0); !errors.Is(err, source.ErrSessionUnavailable) || !b503.Unavailable || b503.UnavailableStatus != 503 {
		t.Fatalf("expected ErrSessionUnavailable 503, got batch=%+v err=%v", b503, err)
	}
	if b404, err := reader.LoadMessages(ctx, source.SessionRef{NodeID: "0123456789abcdef", SessionKey: "codex:missing404"}, 0, 0); !errors.Is(err, source.ErrSessionUnavailable) || !b404.Unavailable || b404.UnavailableStatus != 404 {
		t.Fatalf("expected ErrSessionUnavailable 404, got batch=%+v err=%v", b404, err)
	}
}

func TestH8CReaderScanForgotten(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/sessions/purged", func(w http.ResponseWriter, r *http.Request) {
		after := r.URL.Query().Get("after")
		w.Header().Set("Content-Type", "application/json")
		if after == "" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sessions": []map[string]any{
					{"node_id": "0123456789abcdef", "node": "desk", "key": "claude-code:forgot1", "purged": true, "pending_forget": false},
					// Non-purged safety filter check: must be ignored.
					{"node_id": "0123456789abcdef", "node": "desk", "key": "claude-code:not-purged", "purged": false, "pending_forget": false},
				},
				"next": "p2",
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"sessions": []map[string]any{
				{"node_id": "fedcba9876543210", "node": "laptop", "key": "codex:forgot2", "purged": false, "pending_forget": true},
			},
		})
	})

	sockPath := spinetest.ListenUnixHTTP(t, mux)
	reader := source.NewH8CReader(sockPath)

	forgotten, err := reader.ScanForgotten(t.Context())
	if err != nil {
		t.Fatalf("ScanForgotten: %v", err)
	}
	if len(forgotten) != 2 {
		t.Fatalf("expected 2 forgotten entries (local purged + remote pending_forget), got %d: %+v", len(forgotten), forgotten)
	}
	if forgotten[0].SessionKey != "claude-code:forgot1" || !forgotten[0].Purged || forgotten[0].NodeName != "desk" {
		t.Fatalf("unexpected forgotten[0]: %+v", forgotten[0])
	}
	if forgotten[1].SessionKey != "codex:forgot2" || !forgotten[1].PendingForget || forgotten[1].NodeName != "laptop" {
		t.Fatalf("unexpected forgotten[1]: %+v", forgotten[1])
	}
}

func TestJSONLReaderScanAndLoadMessages(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sub := filepath.Join(dir, "local")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	filePath := filepath.Join(sub, "2026-12-04-a1.jsonl")
	content := `{"role":"user","text":"定下来用方案 B","time":1796382000000,"scope":"repo:acme/sync-bus"}` + "\n" +
		`{"role":"assistant","text":"收到，开始实施","time":1796382060000}` + "\n" +
		`{"role":"user","text":"好的继续","time":1796382120000}` + "\n"
	if err := os.WriteFile(filePath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	reader := source.NewJSONLReader(dir)
	ctx := context.Background()

	cands, err := reader.ScanCandidates(ctx, 1796380000000)
	if err != nil {
		t.Fatalf("ScanCandidates jsonl: %v", err)
	}
	if len(cands) != 1 || cands[0].MessageCount != 3 || cands[0].UpdatedAtMs != 1796382120000 {
		t.Fatalf("unexpected jsonl candidates: %+v", cands)
	}

	// Incremental read after line 1.
	batch, err := reader.LoadMessages(ctx, cands[0].Ref, 1, 0)
	if err != nil {
		t.Fatalf("LoadMessages jsonl: %v", err)
	}
	if len(batch.Messages) != 2 {
		t.Fatalf("expected 2 messages after line 1, got %d", len(batch.Messages))
	}
	if batch.Messages[0].ID != 2 || batch.Messages[0].Anchor != "jsonl://local/2026-12-04-a1.jsonl#L2" {
		t.Fatalf("unexpected msg[0]: %+v", batch.Messages[0])
	}
	if err := guard.ValidateAuthorityAnchor(batch.Messages[1].Anchor, false); err != nil {
		t.Fatalf("jsonl anchor failed guard validation: %v", err)
	}

	// Since filter excludes older file.
	older, err := reader.ScanCandidates(ctx, 1796390000000)
	if err != nil {
		t.Fatal(err)
	}
	if len(older) != 0 {
		t.Fatalf("expected 0 candidates after future since, got %d", len(older))
	}
}

func TestJSONLReaderPartialLineCorruptIsolationAndEscapedLocator(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sub := filepath.Join(dir, "my notes")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}

	// 1. File with spaces/brackets/commas in path + corrupt middle line + unterminated trailing half-line.
	spacedPath := filepath.Join(sub, "chat [1], draft.jsonl")
	spacedContent := `{"role":"user","text":"定下来用方案 B","time":1796382000000}` + "\n" +
		`{corrupt json line` + "\n" +
		`{"role":"assistant","text":"收到","time":1796382060000}` + "\n" +
		`{"role":"user","text":"half written line without newline` // no trailing \n
	if err := os.WriteFile(spacedPath, []byte(spacedContent), 0o600); err != nil {
		t.Fatal(err)
	}

	// 2. Completely corrupted JSONL file must NOT fail ScanCandidates or block other files.
	if err := os.WriteFile(filepath.Join(dir, "broken.jsonl"), []byte("not-json-at-all\n{also-broken\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. Normal healthy file alongside broken files.
	goodContent := `{"role":"user","text":"正常会话文件","time":1796382100000}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "good.jsonl"), []byte(goodContent), 0o600); err != nil {
		t.Fatal(err)
	}

	reader := source.NewJSONLReader(dir)
	ctx := context.Background()

	cands, err := reader.ScanCandidates(ctx, 0)
	if err != nil {
		t.Fatalf("ScanCandidates must isolate corrupt files and return nil err, got: %v", err)
	}
	if len(cands) != 2 {
		t.Fatalf("expected 2 healthy candidates (broken.jsonl skipped), got %d: %+v", len(cands), cands)
	}

	warns := reader.DrainWarnings()
	if len(warns) == 0 {
		t.Fatalf("expected non-fatal warnings recorded for corrupt lines")
	}

	// Find the spaced filename candidate and verify LoadMessages + URL-escaped anchor validity.
	var spacedCand source.SessionCandidate
	for _, c := range cands {
		if c.Ref.Locator == "my notes/chat [1], draft.jsonl" {
			spacedCand = c
			break
		}
	}
	if spacedCand.Ref.Locator == "" {
		t.Fatalf("missing spaced candidate in %+v", cands)
	}
	if spacedCand.MessageCount != 2 {
		t.Fatalf("expected 2 valid messages (corrupt line & unterminated half-line skipped), got %d", spacedCand.MessageCount)
	}

	batch, err := reader.LoadMessages(ctx, spacedCand.Ref, 0, 0)
	if err != nil {
		t.Fatalf("LoadMessages spaced file: %v", err)
	}
	if len(batch.Messages) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(batch.Messages))
	}
	wantAnchor := "jsonl://my%20notes/chat%20%5B1%5D%2C%20draft.jsonl#L1"
	if batch.Messages[0].Anchor != wantAnchor {
		t.Fatalf("expected escaped anchor %q, got %q", wantAnchor, batch.Messages[0].Anchor)
	}
	if err := guard.ValidateAuthorityAnchor(batch.Messages[0].Anchor, false); err != nil {
		t.Fatalf("escaped jsonl anchor failed guard validation: %v", err)
	}
	// Also verify LoadMessages resolves URL-escaped locator cleanly if passed via SessionKey.
	batchByEscaped, err := reader.LoadMessages(ctx, source.SessionRef{
		SessionKey: "jsonl:my%20notes/chat%20%5B1%5D%2C%20draft.jsonl",
	}, 0, 0)
	if err != nil || len(batchByEscaped.Messages) != 2 {
		t.Fatalf("LoadMessages via escaped SessionKey failed: batch=%+v err=%v", batchByEscaped, err)
	}
}

func TestH8CReaderWebChatRouting(t *testing.T) {
	t.Parallel()
	sessions := []map[string]any{
		{
			"node_id":      "n1",
			"node":         "desk",
			"key":          "webchat:gemini:c_1",
			"app":          "gemini",
			"project":      "workspace:general",
			"project_path": "gemini:acc1",
			"messages":     2,
		},
		{
			"node_id":      "n1",
			"node":         "desk",
			"key":          "webchat:gemini:c_legacy",
			"project":      "repo:webchat-work",
			"project_path": "repo:webchat-work",
			"messages":     1,
		},
		{
			"node_id":      "n1",
			"node":         "desk",
			"key":          "webchat:chatgpt:c_unique",
			"project":      "workspace:general",
			"project_path": "",
			"messages":     1,
		},
		{
			"node_id":      "n1",
			"node":         "desk",
			"key":          "claude-code:normal",
			"project":      "repo:acme/app",
			"project_path": "/work/app",
			"messages":     1,
		},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"sessions": sessions})
	})
	mux.HandleFunc("/v1/sessions/messages", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"rev":      7,
			"session":  sessions[0],
			"messages": []map[string]any{{"id": 1, "seq": 0, "role": "user", "text": "hello", "time": 100}},
			"next":     0,
		})
	})
	sock := spinetest.ListenUnixHTTP(t, mux)

	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.WebAccounts = []config.WebAccount{
		{Provider: "gemini", AccountKey: "gemini:acc1", Domain: "work", Scope: "workspace:general", CompilePolicy: "archive_only"},
		{Provider: "chatgpt", AccountKey: "only", Domain: "life", Scope: "craft:notes", CompilePolicy: "compile"},
	}

	r := source.NewH8CReader(sock).WithWebRoutes(cfg)
	cands, err := r.ScanCandidates(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(cands) != 4 {
		t.Fatalf("got %d candidates, want 4", len(cands))
	}
	if w := cands[0].Web; w == nil || !w.ArchiveOnly || w.Domain != "work" || w.Scope != "workspace:general" || w.ExplicitScope || !w.ExplicitDomain {
		t.Fatalf("c_1 web lens = %+v", w)
	}
	if w := cands[1].Web; w == nil || !w.ArchiveOnly || w.Scope != "workspace:general" || w.ExplicitScope || w.Domain != "work" || !w.ExplicitDomain {
		t.Fatalf("c_legacy web lens = %+v", w)
	}
	if w := cands[2].Web; w == nil || w.ArchiveOnly || w.Scope != "craft:notes" || !w.ExplicitScope || w.Domain != "life" || !w.ExplicitDomain {
		t.Fatalf("c_unique web lens = %+v", w)
	}
	if cands[3].Web != nil {
		t.Fatalf("normal session should have nil WebLens, got %+v", cands[3].Web)
	}

	batch, err := r.LoadMessages(t.Context(), cands[0].Ref, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if batch.Session == nil || batch.Session.Web == nil || !batch.Session.Web.ArchiveOnly || batch.Session.Web.Domain != "work" {
		t.Fatalf("LoadMessages batch.Session.Web = %+v", batch.Session)
	}
}
