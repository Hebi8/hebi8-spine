package mcp_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/hook"
	"github.com/Hebi8/hebi8-spine/internal/mcp"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/spinetest"
	"github.com/Hebi8/hebi8-spine/internal/store"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

const defaultMCPNowMs = int64(1800000000000)

// mcpHarness consolidates spinetest.Env, spine.Reader, clock, hook execution,
// and JSON-RPC stdio invocation for parallel-safe MCP integration tests.
type mcpHarness struct {
	t      *testing.T
	env    *spinetest.Env
	paths  config.Paths
	cfg    *config.Config
	root   string
	reader *spine.Reader
	now    time.Time
}

func newMCPHarness(t *testing.T, opts ...spinetest.Option) *mcpHarness {
	t.Helper()
	return newMCPHarnessSeed(t, nil, opts...)
}

func newMCPHarnessSeed(t *testing.T, seed func(tx *sql.Tx, cfg *config.Config), opts ...spinetest.Option) *mcpHarness {
	t.Helper()
	baseOpts := []spinetest.Option{
		spinetest.WithNode("node0123456789ab", "laptop-pro"),
		spinetest.WithNowMs(defaultMCPNowMs),
	}
	env := spinetest.NewEnv(t, append(baseOpts, opts...)...)
	env.SeedAndExport(func(tx *sql.Tx) {
		if seed != nil {
			seed(tx, env.Config)
		}
	})
	return &mcpHarness{
		t:      t,
		env:    env,
		paths:  env.Paths,
		cfg:    env.Config,
		root:   env.Root,
		reader: env.Reader(),
		now:    time.UnixMilli(env.NowMs),
	}
}

// envMap returns a non-nil Getenv closure so neither mcp.NewServer nor hook.Run
// ever falls back to process-wide os.Getenv or user home directories.
func envMap(m map[string]string) func(string) string {
	return func(k string) string {
		if m == nil {
			return ""
		}
		return m[k]
	}
}

func (h *mcpHarness) server(opts mcp.Options) *mcp.Server {
	h.t.Helper()
	if opts.Getenv == nil {
		opts.Getenv = envMap(nil)
	}
	if opts.NowFn == nil {
		opts.NowFn = func() time.Time { return h.now }
	}
	opts.DisableSpawnSync = true
	return mcp.NewServer(h.paths, h.cfg, h.reader, opts)
}

func (h *mcpHarness) runHook(opts hook.Options) hook.Outcome {
	h.t.Helper()
	if opts.Getenv == nil {
		opts.Getenv = envMap(nil)
	}
	if opts.Now.IsZero() {
		opts.Now = h.now
	}
	if opts.Stdout == nil {
		opts.Stdout = io.Discard
	}
	opts.DisableSpawnSync = true
	got, err := hook.Run(h.t.Context(), h.paths, h.cfg, h.reader, opts)
	if err != nil {
		h.t.Fatalf("hook.Run(%s): %v", opts.Host, err)
	}
	return got
}

func (h *mcpHarness) bindCodex(instance, sid, key, scope, mode, source string) hook.Outcome {
	h.t.Helper()
	h.now = h.now.Add(time.Second)
	return h.runHook(hook.Options{
		Host:       hook.HostCodex,
		LauncherID: instance,
		ScopeFlag:  scope,
		Getenv:     envMap(map[string]string{"EXAMPLE_SESSION": sid, "H8S_MODE": mode, "H8S_DOMAIN": "work"}),
		Stdin:      bytes.NewReader(mustJSONBytes(h.t, map[string]any{"session_id": key, "source": source, "cwd": h.root})),
	})
}

func (h *mcpHarness) hookStdin(fields map[string]any) io.Reader {
	h.t.Helper()
	return bytes.NewReader(mustJSONBytes(h.t, fields))
}

func (h *mcpHarness) seedRecent(entry outbox.RecentSession) {
	h.t.Helper()
	if entry.NodeID == "" {
		entry.NodeID = h.cfg.NodeID
	}
	if entry.NodeName == "" {
		entry.NodeName = h.cfg.NodeName
	}
	if err := outbox.UpsertRecentSession(h.paths.RecentSessionsLock(), h.paths.RecentSessionsFile(), entry); err != nil {
		h.t.Fatalf("UpsertRecentSession(%s): %v", entry.SessionKey, err)
	}
}

func (h *mcpHarness) recordHandoff(srv *mcp.Server, workKey, summary string) toolCallResult {
	h.t.Helper()
	return callTool(h.t, srv, "h8s_record", map[string]any{"action": "handoff", "work_key": workKey, "summary": summary})
}

func (h *mcpHarness) syncAndPrune(removeSpineDB bool) {
	h.t.Helper()
	ops, err := outbox.ReadAll(h.paths.OutboxFile())
	if err != nil {
		h.t.Fatalf("ReadAll outbox: %v", err)
	}
	var processed map[string]outbox.ProcessedEntry
	h.env.WithWriter(func(w *store.Writer) {
		ctx := h.t.Context()
		if _, err := w.ApplyOutboxOps(ctx, h.cfg, ops, h.now.UnixMilli()); err != nil {
			h.t.Fatalf("ApplyOutboxOps: %v", err)
		}
		if _, err := w.ExportSnapshot(ctx); err != nil {
			h.t.Fatalf("ExportSnapshot: %v", err)
		}
		processed, err = w.ReadProcessedOps(ctx)
		if err != nil {
			h.t.Fatalf("ReadProcessedOps: %v", err)
		}
	})
	if _, rem, err := outbox.Prune(h.paths.OutboxLock(), h.paths.OutboxFile(), processed, nil); err != nil || rem != 0 {
		h.t.Fatalf("expected outbox pruned to 0 remaining, got rem=%d err=%v", rem, err)
	}
	if removeSpineDB {
		if err := os.Remove(h.paths.SpineDB()); err != nil {
			h.t.Fatalf("remove spine.db: %v", err)
		}
	}
}

func (h *mcpHarness) mkdir(parts ...string) string {
	h.t.Helper()
	dir := filepath.Join(append([]string{h.root}, parts...)...)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		h.t.Fatalf("mkdir %s: %v", dir, err)
	}
	return dir
}

type toolCallResult struct {
	IsError bool
	Text    string
}

func callTool(t *testing.T, srv *mcp.Server, name string, args map[string]any) toolCallResult {
	t.Helper()
	rawReq := mustJSONBytes(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": args,
		},
	})
	var out bytes.Buffer
	if err := srv.Serve(context.Background(), bytes.NewReader(append(rawReq, '\n')), &out); err != nil {
		t.Fatalf("Serve %s: %v", name, err)
	}
	var resp struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &resp); err != nil {
		t.Fatalf("decode response %q: %v", out.String(), err)
	}
	text := ""
	if len(resp.Result.Content) > 0 {
		text = resp.Result.Content[0].Text
	}
	return toolCallResult{IsError: resp.Result.IsError, Text: text}
}

func sendHandshake(t *testing.T, srv *mcp.Server) {
	t.Helper()
	var in bytes.Buffer
	for i, method := range []string{"initialize", "tools/list"} {
		in.Write(mustJSONBytes(t, map[string]any{"jsonrpc": "2.0", "id": i + 1, "method": method}))
		in.WriteByte('\n')
	}
	var out bytes.Buffer
	if err := srv.Serve(context.Background(), &in, &out); err != nil {
		t.Fatalf("handshake Serve: %v", err)
	}
}

func mustJSONBytes(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return b
}

func mustDecodeJSON[T any](t *testing.T, raw string) T {
	t.Helper()
	var out T
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("json.Unmarshal %q: %v", raw, err)
	}
	return out
}

func seedWorkAndLifeNotes(t *testing.T, tx *sql.Tx, cfg *config.Config, nowMs int64, workScope, token string) {
	t.Helper()
	ctx := t.Context()
	notes := []store.EventNoteInput{
		{
			OccurredAt: nowMs - 90_000, Scope: workScope, Domain: "work", Kind: "decision",
			StatusTag: "decided", ActorKind: "human", Title: token + " work note", Decision: token + " work-only decision",
			Anchors: []string{fmt.Sprintf("cli://laptop-pro@t%d", nowMs-90_000)}, AuthorityAnchor: fmt.Sprintf("cli://laptop-pro@t%d", nowMs-90_000),
		},
		{
			OccurredAt: nowMs - 90_000, Scope: "workspace:general", Domain: "life", Kind: "decision",
			StatusTag: "decided", ActorKind: "human", Title: token + " life note", Decision: token + " private life decision",
			Anchors: []string{fmt.Sprintf("cli://laptop-pro@t%d", nowMs-89_999)}, AuthorityAnchor: fmt.Sprintf("cli://laptop-pro@t%d", nowMs-89_999),
		},
	}
	for _, n := range notes {
		if _, err := store.InsertEventNote(ctx, tx, cfg, n); err != nil {
			t.Fatalf("InsertEventNote(%s): %v", n.Domain, err)
		}
	}
}
