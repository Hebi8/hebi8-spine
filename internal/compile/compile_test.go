package compile_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/compile"
	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/envelope"
	"github.com/Hebi8/hebi8-spine/internal/llm"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/source"
	"github.com/Hebi8/hebi8-spine/internal/store"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

type fakeSource struct {
	mu                sync.Mutex
	sourceID          string
	candidates        []source.SessionCandidate
	messages          map[string][]source.RawMessage // key: nodeID + "/" + sessionKey OR sessionKey
	revByKey          map[string]int64
	errByKey          map[string]error
	forgotten         []source.ForgottenRef
	scanForgottenErr  error
	scanCandidatesErr error
	loadLog           []loadCall
	shiftIDsMap       map[string]bool // optional simulation of Wake rowid shift
}

type loadCall struct {
	Key        string
	AfterMsgID int64
	FromSeq    int64
}

func newFakeSource() *fakeSource {
	return &fakeSource{
		sourceID: "h8c",
		messages: make(map[string][]source.RawMessage),
		revByKey: make(map[string]int64),
		errByKey: make(map[string]error),
	}
}

func (f *fakeSource) SourceID() string { return f.sourceID }

func (f *fakeSource) ScanCandidates(ctx context.Context, sinceUnixMs int64) ([]source.SessionCandidate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.scanCandidatesErr != nil {
		return nil, f.scanCandidatesErr
	}
	var out []source.SessionCandidate
	for _, c := range f.candidates {
		if sinceUnixMs > 0 && c.UpdatedAtMs < sinceUnixMs {
			continue
		}
		out = append(out, c)
	}
	return out, nil
}

func (f *fakeSource) LoadMessages(ctx context.Context, ref source.SessionRef, afterMsgID int64, fromSeq int64) (source.MessageBatch, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loadLog = append(f.loadLog, loadCall{Key: ref.SessionKey, AfterMsgID: afterMsgID, FromSeq: fromSeq})

	lookupKeys := []string{ref.NodeID + "/" + ref.SessionKey, ref.NodeName + "/" + ref.SessionKey, ref.SessionKey}
	for _, k := range lookupKeys {
		if err, ok := f.errByKey[k]; ok {
			return source.MessageBatch{Unavailable: errors.Is(err, source.ErrSessionUnavailable)}, err
		}
	}
	var all []source.RawMessage
	var found bool
	var rev int64 = 1
	for _, k := range lookupKeys {
		if msgs, ok := f.messages[k]; ok {
			all = msgs
			found = true
			if r, ok := f.revByKey[k]; ok {
				rev = r
			}
			break
		}
	}
	if !found {
		return source.MessageBatch{Unavailable: true, UnavailableStatus: 404}, source.ErrSessionUnavailable
	}

	var filtered []source.RawMessage
	for _, m := range all {
		if afterMsgID > 0 && m.ID <= afterMsgID {
			continue
		}
		if fromSeq > 0 && m.Seq < fromSeq {
			continue
		}
		filtered = append(filtered, m)
	}
	return source.MessageBatch{Messages: filtered, Rev: rev}, nil
}

func (f *fakeSource) ScanForgotten(ctx context.Context) ([]source.ForgottenRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.scanForgottenErr != nil {
		return nil, f.scanForgottenErr
	}
	return append([]source.ForgottenRef(nil), f.forgotten...), nil
}

func (f *fakeSource) countLoads(sessionKey string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, lc := range f.loadLog {
		if lc.Key == sessionKey {
			n++
		}
	}
	return n
}

type fakeGenerator struct {
	mu    sync.Mutex
	calls []llm.Request
	fn    func(req llm.Request) (llm.Response, error)
}

func (g *fakeGenerator) GenerateJSON(ctx context.Context, req llm.Request) (llm.Response, error) {
	g.mu.Lock()
	g.calls = append(g.calls, req)
	fn := g.fn
	g.mu.Unlock()
	return fn(req)
}

func setupTestEnv(t *testing.T) (config.Paths, *config.Config) {
	t.Helper()
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "xdg-cfg"))
	t.Setenv("HEBI8XC_DIR", filepath.Join(base, "no-h8c"))
	paths := config.Paths{
		ConfigDir: filepath.Join(base, "config"),
		DataDir:   filepath.Join(base, "data"),
		CacheDir:  filepath.Join(base, "cache"),
	}
	if err := paths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.Timezone = "UTC"
	cfg.Source.QuietWindowMin = 45
	cfg.EnvelopeRules.AgentMessageRegexes = []string{`^\[AgentRelay\]`}
	return paths, cfg
}

func TestStage0CLIOpsLateSessionBindAndMCPBackbind(t *testing.T) {
	ctx := context.Background()
	paths, cfg := setupTestEnv(t)
	nowMs := int64(1796400000000)

	// Initialize spine.db
	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Init(ctx, cfg, "从真实碰撞中沉淀判断。", nowMs-10000); err != nil {
		t.Fatal(err)
	}
	// Seed a fallback episode and fallback event_note for a session that later gets bound to work/repo and another bound to off!
	tx, err := w.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = tx.ExecContext(ctx, `
INSERT INTO episodes (source_id, node_id, session_key, first_seq, last_seq, first_msg_id, last_msg_id, last_msg_time, content_rev, prefix_hash, scope, domain, mode, status, retry_count, tool_calls, has_human_redirect, occurred_at, updated_at)
VALUES
  ('h8c', 'node01', 'claude-code:rebind-work', 0, 1, 1, 2, ?, 1, 'h1', 'workspace:general', 'life', 'interactive', 'compiled', 0, 0, 0, ?, ?),
  ('h8c', 'node01', 'claude-code:rebind-off', 0, 1, 1, 2, ?, 1, 'h2', 'workspace:general', 'life', 'interactive', 'compiled', 0, 0, 0, ?, ?);`,
		nowMs-5000, nowMs-5000, nowMs-5000, nowMs-5000, nowMs-5000, nowMs-5000)
	if err != nil {
		t.Fatal(err)
	}
	reboundNoteID, err := store.InsertEventNote(ctx, tx, cfg, store.EventNoteInput{
		OccurredAt: nowMs - 5000, Scope: "workspace:general", Domain: "life", Kind: "decision",
		StatusTag: "decided", ActorKind: "human", Title: "兜底域旧便签", Decision: "将在绑定后撤回",
		Anchors: []string{"h8c://desk/claude-code:rebind-work#id1"}, AuthorityAnchor: "h8c://desk/claude-code:rebind-work#id1",
	})
	if err != nil {
		t.Fatal(err)
	}
	offNoteID, err := store.InsertEventNote(ctx, tx, cfg, store.EventNoteInput{
		OccurredAt: nowMs - 5000, Scope: "workspace:general", Domain: "life", Kind: "decision",
		StatusTag: "decided", ActorKind: "human", Title: "私密敏感内容XYZ", Decision: "绝不可留存明文XYZ",
		Anchors: []string{"h8c://desk/claude-code:rebind-off#id1"}, AuthorityAnchor: "h8c://desk/claude-code:rebind-off#id1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertOpenWork(ctx, tx, cfg, store.OpenWorkInput{
		WorkKey: "wk:rebind", Scope: "workspace:general", Domain: "life", NodeID: "desk",
		Actor: "human", Summary: "交接项", Anchor: "h8c://desk/claude-code:rebind-work#id2", UpdatedAt: nowMs - 4000, Status: "open",
	}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()

	// Prepare fake source for MCP back-binding scenarios:
	// 1. Valid quote >= 12 runes -> binds rule
	// 2. Short < 12 runes ("同意") after assistant mentioning slot/title -> binds note with dual anchor & empty human_quote
	// 3. Unauthorized MCP rule (agent only / irrelevant human message, transcript already past op.CreatedAt) -> rejected immediately
	// 4. Missing transcript past 6h timeout from received_at -> rejected immediately
	fs := newFakeSource()
	fs.messages["node01/claude-code:mcp-quote"] = []source.RawMessage{
		{ID: 1, Seq: 0, Role: "user", Time: nowMs - 2000, Text: "以后未经我明确确认绝对禁止强制推送远端分支，记成红线规则。", Anchor: "h8c://desk/claude-code:mcp-quote#id1"},
		{ID: 2, Seq: 1, Role: "assistant", Time: nowMs - 1000, Text: "已记录红线规则。", Anchor: "h8c://desk/claude-code:mcp-quote#id2"},
	}
	fs.messages["node01/claude-code:mcp-short"] = []source.RawMessage{
		{ID: 10, Seq: 0, Role: "assistant", Time: nowMs - 3000, Text: "我建议将决策「双锚点回绑方案」定稿为采用严格单写者模式，确认吗？", Anchor: "h8c://desk/claude-code:mcp-short#id10"},
		{ID: 11, Seq: 1, Role: "user", Time: nowMs - 2000, Text: "同意", Anchor: "h8c://desk/claude-code:mcp-short#id11"},
	}
	fs.messages["node01/claude-code:mcp-unauth"] = []source.RawMessage{
		{ID: 20, Seq: 0, Role: "user", Time: nowMs - 3000, Text: "继续跑一下构建脚本吧", Anchor: "h8c://desk/claude-code:mcp-unauth#id20"},
		{ID: 21, Seq: 1, Role: "assistant", Time: nowMs - 500, Text: "好的，顺便我擅自改了条红线。", Anchor: "h8c://desk/claude-code:mcp-unauth#id21"},
	}

	writeInbox := func(op outbox.Op, recvAt int64) {
		t.Helper()
		if _, err := outbox.WriteInboxOp(paths.InboxDir(), op, recvAt); err != nil {
			t.Fatal(err)
		}
	}

	// Enqueue CLI rule op (immediate apply)
	cliPayload, _ := outbox.MarshalPayload(outbox.RulePayload{
		SlotKey: "pref:cli-fast", Domain: "work", Category: "preference", ScopeFilter: "*",
		Statement: "CLI 直写偏好立即生效", AuthorityAnchor: "cli://desk@t1796399999000", DecidedAt: nowMs - 1000,
	})
	writeInbox(outbox.Op{
		V: 1, OpID: "op_cli_1", Kind: outbox.KindRule, Origin: outbox.OriginCLI,
		NodeID: "node01", CreatedAt: nowMs - 1000, Payload: cliPayload,
	}, nowMs-1000)

	// Enqueue late session_bind (work/repo) and (off)
	bindWorkPayload, _ := outbox.MarshalPayload(outbox.SessionBindPayload{
		NodeID: "node01", NodeName: "desk", SessionKey: "claude-code:rebind-work",
		Host: "claude", Scope: "repo:acme/sync-bus", Domain: "work", PersonaMode: "interactive", BoundAt: nowMs - 900,
	})
	writeInbox(outbox.Op{
		V: 1, OpID: "bind_work_1", Kind: outbox.KindSessionBind, Origin: outbox.OriginHook,
		NodeID: "node01", SessionKey: "claude-code:rebind-work", CreatedAt: nowMs - 900, Payload: bindWorkPayload,
	}, nowMs-900)

	bindOffPayload, _ := outbox.MarshalPayload(outbox.SessionBindPayload{
		NodeID: "node01", NodeName: "desk", SessionKey: "claude-code:rebind-off",
		Host: "claude", Scope: "workspace:general", Domain: "life", PersonaMode: "off", BoundAt: nowMs - 800,
	})
	writeInbox(outbox.Op{
		V: 1, OpID: "bind_off_1", Kind: outbox.KindSessionBind, Origin: outbox.OriginHook,
		NodeID: "node01", SessionKey: "claude-code:rebind-off", CreatedAt: nowMs - 800, Payload: bindOffPayload,
	}, nowMs-800)

	// Enqueue MCP ops (4 scenarios)
	mcpRulePayload, _ := outbox.MarshalPayload(outbox.RulePayload{
		SlotKey: "rl:no-force-push", Domain: "work", Category: "redline", ScopeFilter: "*",
		Statement: "未经明确确认禁止强推远端分支", AuthorityAnchor: "h8c://desk/claude-code:mcp-quote@t1796399998500", DecidedAt: nowMs - 1500,
	})
	writeInbox(outbox.Op{
		V: 1, OpID: fixtureID("op_mcp_quote"), Kind: outbox.KindRule, Origin: outbox.OriginMCP,
		NodeID: "node01", SessionKey: "claude-code:mcp-quote", CreatedAt: nowMs - 1500,
		HumanQuote: "绝对禁止强制推送远端分支", Payload: mcpRulePayload,
	}, nowMs-1500)

	mcpShortPayload, _ := outbox.MarshalPayload(outbox.NotePayload{
		OccurredAt: nowMs - 1500, Scope: "repo:acme/sync-bus", Domain: "work", Kind: "decision", StatusTag: "decided",
		ActorKind: "main_agent", Title: "双锚点回绑方案", Decision: "采用严格单写者模式", HumanQuote: "同意",
		Anchors: []string{"h8c://desk/claude-code:mcp-short@t1796399998500"}, AuthorityAnchor: "h8c://desk/claude-code:mcp-short@t1796399998500",
	})
	writeInbox(outbox.Op{
		V: 1, OpID: fixtureID("op_mcp_short"), Kind: outbox.KindNote, Origin: outbox.OriginMCP,
		NodeID: "node01", SessionKey: "claude-code:mcp-short", CreatedAt: nowMs - 1500,
		HumanQuote: "同意", Payload: mcpShortPayload,
	}, nowMs-1500)

	mcpUnauthPayload, _ := outbox.MarshalPayload(outbox.RulePayload{
		SlotKey: "rl:rogue-rule", Domain: "work", Category: "redline", ScopeFilter: "*",
		Statement: "未经授权擅自添加规则", AuthorityAnchor: "h8c://desk/claude-code:mcp-unauth@t1796399999000", DecidedAt: nowMs - 1000,
	})
	writeInbox(outbox.Op{
		V: 1, OpID: fixtureID("op_mcp_unauth"), Kind: outbox.KindRule, Origin: outbox.OriginMCP,
		NodeID: "node01", SessionKey: "claude-code:mcp-unauth", CreatedAt: nowMs - 1000,
		HumanQuote: "我批准这条红线", Payload: mcpUnauthPayload,
	}, nowMs-1000)

	mcpExpiredPayload, _ := outbox.MarshalPayload(outbox.RulePayload{
		SlotKey: "rl:expired-rule", Domain: "work", Category: "redline", ScopeFilter: "*",
		Statement: "超六小时无原片规则", AuthorityAnchor: "h8c://desk/claude-code:missing@t1796370000000", DecidedAt: nowMs - 7*3600*1000,
	})
	writeInbox(outbox.Op{
		V: 1, OpID: "op_mcp_expired", Kind: outbox.KindRule, Origin: outbox.OriginMCP,
		NodeID: "node01", SessionKey: "claude-code:missing", CreatedAt: nowMs - 7*3600*1000,
		HumanQuote: "确认", Payload: mcpExpiredPayload,
	}, nowMs-7*3600*1000) // received_at > 6h ago

	// Run Stage 0 only!
	addRecordCall(t, paths, fs, "op_mcp_quote", "claude-code:mcp-quote")
	addRecordCall(t, paths, fs, "op_mcp_short", "claude-code:mcp-short")
	addRecordCall(t, paths, fs, "op_mcp_unauth", "claude-code:mcp-unauth")
	res, err := compile.Run(ctx, paths, cfg, compile.Options{
		Stage0Only: true,
		NowMs:      nowMs,
		Reader:     fs,
	})
	if err != nil {
		t.Fatalf("compile Stage0Only: %v", err)
	}
	if res.Stage0Applied != 5 || res.Stage0Rejected != 2 || res.Stage0Backbound != 2 || res.Stage0Rebound != 2 || !res.SnapshotExported {
		t.Fatalf("unexpected stage0 result: %+v", res)
	}

	// Inspect DB and snapshot results
	w2, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	defer w2.Close()

	// Verify late session_bind (work) retracted old fallback note, updated open_work, and deleted fallback episode
	var retracted int
	var retReason string
	if err := w2.DB().QueryRowContext(ctx, `SELECT retracted, retracted_reason FROM event_notes WHERE id = ?`, reboundNoteID).Scan(&retracted, &retReason); err != nil {
		t.Fatal(err)
	}
	if retracted != 1 || retReason != "session_rebound" {
		t.Fatalf("expected rebound note retracted=1 reason=session_rebound, got %d %q", retracted, retReason)
	}
	var owScope, owDom string
	if err := w2.DB().QueryRowContext(ctx, `SELECT scope, domain FROM open_works WHERE work_key = 'wk:rebind'`).Scan(&owScope, &owDom); err != nil {
		t.Fatal(err)
	}
	if owScope != "repo:acme/sync-bus" || owDom != "work" {
		t.Fatalf("expected open_work rebound to repo:acme/sync-bus/work, got %s/%s", owScope, owDom)
	}
	var epCnt int
	_ = w2.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM episodes WHERE session_key = 'claude-code:rebind-work'`).Scan(&epCnt)
	if epCnt != 0 {
		t.Fatalf("expected old fallback episode cleared for re-extraction, got %d", epCnt)
	}

	// Verify late session_bind (off) redacted sensitive note & set episode mode='off', status='skipped_quiet'
	var offRedacted int
	var offTitle string
	if err := w2.DB().QueryRowContext(ctx, `SELECT redacted, title FROM event_notes WHERE id = ?`, offNoteID).Scan(&offRedacted, &offTitle); err != nil {
		t.Fatal(err)
	}
	if offRedacted != 1 || offTitle != "[redacted]" {
		t.Fatalf("expected off-bound note redacted, got redacted=%d title=%q", offRedacted, offTitle)
	}
	var offMode, offStatus string
	if err := w2.DB().QueryRowContext(ctx, `SELECT mode, status FROM episodes WHERE session_key = 'claude-code:rebind-off'`).Scan(&offMode, &offStatus); err != nil {
		t.Fatal(err)
	}
	if offMode != "off" || offStatus != "skipped_quiet" {
		t.Fatalf("expected off-bound episode mode=off status=skipped_quiet, got %s/%s", offMode, offStatus)
	}

	// Verify MCP backbound rule has #id1 anchor (not @t!)
	var ruleAuth string
	if err := w2.DB().QueryRowContext(ctx, `SELECT authority_anchor FROM slot_rules WHERE slot_key = 'rl:no-force-push'`).Scan(&ruleAuth); err != nil {
		t.Fatal(err)
	}
	if ruleAuth != "h8c://desk/claude-code:mcp-quote#id1" {
		t.Fatalf("expected backbound rule anchor #id1, got %q", ruleAuth)
	}

	// Verify MCP short (<12 runes) backbound note has empty human_quote + dual anchors [asst#id10, human#id11]!
	var noteQuote, noteAnchors, noteAuth string
	if err := w2.DB().QueryRowContext(ctx, `SELECT human_quote, anchors_json, authority_anchor FROM event_notes WHERE title = '双锚点回绑方案'`).Scan(&noteQuote, &noteAnchors, &noteAuth); err != nil {
		t.Fatal(err)
	}
	if noteQuote != "" || noteAuth != "h8c://desk/claude-code:mcp-short#id11" ||
		noteAnchors != `["h8c://desk/claude-code:mcp-short#id10","h8c://desk/claude-code:mcp-short#id11"]` {
		t.Fatalf("unexpected short backbound note: quote=%q auth=%q anchors=%s", noteQuote, noteAuth, noteAnchors)
	}

	// Verify timeout and missing authority have distinct terminal reasons.
	for _, opID := range []string{fixtureID("op_mcp_unauth"), "op_mcp_expired"} {
		var status, reason string
		if err := w2.DB().QueryRowContext(ctx, `SELECT status, reason FROM processed_ops WHERE op_id = ?`, opID).Scan(&status, &reason); err != nil {
			t.Fatalf("missing processed_ops for %s: %v", opID, err)
		}
		wantReason := "missing_human_authority"
		if opID == "op_mcp_expired" {
			wantReason = "source_verification_timeout"
		}
		if status != "rejected" || reason != wantReason {
			t.Fatalf("expected %s rejected/%s, got %s/%s", opID, wantReason, status, reason)
		}
	}
}

func TestStage1PriorContextShortConfirmDowngradeSecretsQuarantineAndFoldIdempotency(t *testing.T) {
	ctx := context.Background()
	paths, cfg := setupTestEnv(t)
	cfg.Source.QuietWindowMin = 0 // immediate for deterministic test
	cfg.EnvelopeRules.ContextSplitMarkers = []string{"=== Active Turn ==="}
	cfg.EnvelopeRules.StripPrefixRegexes = []string{`^\[chan:\d+\]\s*`}
	nowMs := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC).UnixMilli()
	day1Ms := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC).UnixMilli()

	// Initialize spine.db and pre-compile Segment 1 of session "s-short" (seq 0..1)
	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Init(ctx, cfg, "", nowMs-86400000); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()

	fs := newFakeSource()
	// Session 1: Cross quiet window continuation ("按照b吧" 4-char confirmation)
	// First run compiles seq 0..1; second run appends seq 2 ("按照b吧") and shifts Wake rowids!
	fs.candidates = []source.SessionCandidate{
		{
			Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n01", NodeName: "desk", SessionKey: "claude-code:s-short"},
			ProjectPath: "/work/repo", UpdatedAtMs: day1Ms + 1000, MessageCount: 2,
		},
		// Session 2: Pure worker (0 human turns) with high friction (streak >= 1) -> marks only, NO event_notes!
		{
			Ref:     source.SessionRef{SourceID: "h8c", NodeID: "n01", NodeName: "desk", SessionKey: "codex:worker-only"},
			Spawned: true, UpdatedAtMs: day1Ms + 2000, MessageCount: 2,
		},
		// Session 3: Unverified worker commit (human gave brief task, worker committed without confirmation + secret in tech_why)
		{
			Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n01", NodeName: "desk", SessionKey: "codex:unverified-commit"},
			UpdatedAtMs: day1Ms + 3000, MessageCount: 2, Files: []string{"pkg/sync.go"},
		},
		// Session 4: Poison session that fails LLM 3 times -> quarantined without blocking others!
		{
			Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n01", NodeName: "desk", SessionKey: "codex:poison"},
			UpdatedAtMs: day1Ms + 4000, MessageCount: 2,
		},
	}

	fs.messages["n01/claude-code:s-short"] = []source.RawMessage{
		{ID: 1, Seq: 0, Role: "user", Time: day1Ms, Text: "对比一下单写者和多写者两个方案的利弊，给出具体选项。", Anchor: "h8c://desk/claude-code:s-short#id1"},
		{ID: 2, Seq: 1, Role: "assistant", Time: day1Ms + 1000, Text: "方案 A：多写者并发锁；方案 B：严格单写者 + 10 表只读快照。选哪个？", Anchor: "h8c://desk/claude-code:s-short#id2"},
	}
	fs.messages["n01/codex:worker-only"] = []source.RawMessage{
		{ID: 1, Seq: 0, Role: "user", Time: day1Ms + 1000, Text: "[AgentRelay] Run migration tests.", Anchor: "h8c://desk/codex:worker-only#id1"},
		{
			ID: 2, Seq: 1, Role: "assistant", Time: day1Ms + 2000, Text: "Failed twice on SQLite lock.",
			Anchor: "h8c://desk/codex:worker-only#id2",
			Calls: []source.ToolCall{
				{Tool: "bash", Input: "go test", Output: "database is locked", Error: true},
				{Tool: "bash", Input: "go test", Output: "database is locked", Error: true},
			},
		},
	}
	fs.messages["n01/codex:unverified-commit"] = []source.RawMessage{
		{ID: 1, Seq: 0, Role: "user", Time: day1Ms + 2500, Text: "先帮我看下同步模块哪里超时，出个方案再讨论一下看看。", Anchor: "h8c://desk/codex:unverified-commit#id1"},
		{
			ID: 2, Seq: 1, Role: "assistant", Time: day1Ms + 3000, Text: "我直接改完提交了。",
			Anchor: "h8c://desk/codex:unverified-commit#id2",
			Calls: []source.ToolCall{
				{Tool: "bash", Input: "git commit -m 'fix'", Output: "ok", Files: []source.ToolFile{{Path: "pkg/sync.go", Op: "change"}}},
			},
		},
	}
	fs.messages["n01/codex:poison"] = []source.RawMessage{
		{ID: 1, Seq: 0, Role: "user", Time: day1Ms + 3500, Text: "这是一个超过四十个字符并且会触发毒会话上游解析异常的完整测试输入内容，用来严格验证单单元故障隔离与三次失败转隔离队列机制。", Anchor: "h8c://desk/codex:poison#id1"},
		{ID: 2, Seq: 1, Role: "assistant", Time: day1Ms + 4000, Text: "收到。", Anchor: "h8c://desk/codex:poison#id2"},
	}

	var sawPriorContext bool
	foldCalls := 0

	gen := &fakeGenerator{
		fn: func(req llm.Request) (llm.Response, error) {
			// Verify built-in prompt never uses "Do NOT call any tools" and has "Do NOT inspect files or run shell commands"
			if strings.Contains(req.System, "Do NOT call any tools") {
				t.Errorf("system prompt must never contain 'Do NOT call any tools'")
			}
			if !strings.Contains(req.System, "Do NOT inspect files or run shell commands") {
				t.Errorf("system prompt missing required phrasing: %s", req.System)
			}

			if req.TaskName == "fold_trunk" {
				foldCalls++
				// Echo first leaf anchor and covered IDs cleanly
				return llm.Response{
					ModelID: "fake-llm",
					RawJSON: []byte(`{"nodes":[{"summary_text":"确立单写者快照同步路线并沉淀 SQLite 并发锁警惕","anchors":[],"covered_ids":[]}]}`),
				}, nil
			}

			// extract_episode responses per session
			switch {
			case strings.Contains(req.Prompt, "codex:poison"):
				return llm.Response{}, errors.New("upstream 500 boom")

			case strings.Contains(req.Prompt, "codex:worker-only"):
				// Naughty LLM tries to emit an event_note AND a mark on marks_only=true -> Go MUST drop note & keep mark!
				return llm.Response{
					ModelID: "fake-llm",
					RawJSON: []byte(`{
						"notes":[{"title":"噪音便签","decision":"不该落盘","tech_why":"","human_quote":"","premise":"","pain_summary":"","kind":"pitfall","status_tag":"decided","domain":"work","occurred_at":1796378402000,"anchors":["h8c://desk/codex:worker-only#id2"],"authority_anchor":"h8c://desk/codex:worker-only#id1","supersedes_id":""}],
						"rule_updates":[],
						"marks":[{"trigger_key":"mech:sqlite-lock","match_tokens":"go,sqlite,lock","valence":-0.7,"lesson":"并发读写必须分离只读快照连接","is_self_friction":false,"anchors":["h8c://desk/codex:worker-only#id2"]}]
					}`),
				}, nil

			case strings.Contains(req.Prompt, "codex:unverified-commit"):
				// LLM wrongly claims status_tag="decided" with assistant anchor (not human!) and leaks a secret sk-...!
				return llm.Response{
					ModelID: "fake-llm",
					RawJSON: []byte(`{
						"notes":[{"title":"同步超时改动","decision":"把超时调到 20s，附带凭据 sk-` + `1234567890abcdefghijklmnop","tech_why":"日志含 sk-ant-1234567890abcdefghijklmnop","human_quote":"","premise":"","pain_summary":"","kind":"decision","status_tag":"decided","domain":"life","occurred_at":1796378403000,"anchors":["h8c://desk/codex:unverified-commit#id2"],"authority_anchor":"h8c://desk/codex:unverified-commit#id2","supersedes_id":""}],
						"rule_updates":[{"slot_key":"rl:bg-forbidden","domain":"life","category":"redline","scope_filter":"*","statement":"后台试图新建红线","premise":"","authority_anchor":"h8c://desk/codex:unverified-commit#id1","decided_at":1796378402500}],
						"marks":[]
					}`),
				}, nil

			case strings.Contains(req.Prompt, "按照b吧"):
				if strings.Contains(req.Prompt, "PRIOR_CONTEXT") && strings.Contains(req.Prompt, "方案 B：严格单写者") {
					sawPriorContext = true
				}
				return llm.Response{
					ModelID: "fake-llm",
					RawJSON: []byte(`{
						"notes":[{"title":"定稿单写者快照路线","decision":"选方案 B：严格单写者 + 10 表只读快照","tech_why":"避免并发锁死","human_quote":"按照b吧","premise":"跨端只读快照","pain_summary":"","kind":"decision","status_tag":"decided","domain":"life","occurred_at":1796382000000,"anchors":["h8c://desk/claude-code:s-short#id12"],"authority_anchor":"h8c://desk/claude-code:s-short#id12","supersedes_id":""}],
						"rule_updates":[],
						"marks":[]
					}`),
				}, nil

			default:
				// Segment 1 of s-short: no final decision yet
				return llm.Response{
					ModelID: "fake-llm",
					RawJSON: []byte(`{"notes":[],"rule_updates":[],"marks":[]}`),
				}, nil
			}
		},
	}

	// Run 1: s-short seg 1 (<40 runes, no confirmation yet) -> skipped_quiet; worker-only & unverified-commit compiled; poison fails (retry 1/3)
	res1, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: nowMs, Reader: fs, Generator: gen})
	if err != nil {
		t.Fatalf("compile run 1: %v", err)
	}
	if res1.EpisodesCompiled != 2 || res1.EpisodesSkipped != 1 || res1.EpisodesRetry != 1 || res1.NotesInserted != 1 || res1.MarksUpserted != 1 || res1.RulesUpdated != 0 {
		t.Fatalf("unexpected run 1 stats: %+v", res1)
	}

	// Verify Run 1 invariants:
	// - worker-only produced 0 notes and 1 mark
	// - unverified-commit was downgraded from decided -> implemented_unverified and secret redacted to [REDACTED_SECRET]!
	// - background new redline rl:bg-forbidden was blocked!
	w1, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	var statusTag, decision, techWhy string
	if err := w1.DB().QueryRowContext(ctx, `SELECT status_tag, decision, tech_why FROM event_notes WHERE title = '同步超时改动'`).Scan(&statusTag, &decision, &techWhy); err != nil {
		t.Fatal(err)
	}
	if statusTag != "implemented_unverified" {
		t.Fatalf("expected unverified worker commit downgraded to implemented_unverified, got %q", statusTag)
	}
	if strings.Contains(decision, "sk-123456") || !strings.Contains(decision, "[REDACTED_SECRET]") || strings.Contains(techWhy, "sk-ant-") {
		t.Fatalf("secret not redacted in background compile: decision=%q tech_why=%q", decision, techWhy)
	}
	var workerNoteCount, bgRedlineCount int
	_ = w1.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM event_notes WHERE title = '噪音便签'`).Scan(&workerNoteCount)
	_ = w1.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM slot_rules WHERE slot_key = 'rl:bg-forbidden'`).Scan(&bgRedlineCount)
	if workerNoteCount != 0 || bgRedlineCount != 0 {
		t.Fatalf("worker noise note (%d) or background new redline (%d) leaked!", workerNoteCount, bgRedlineCount)
	}
	_ = w1.Close()

	// Now simulate cross-quiet-window continuation on s-short WITH Wake rowid shift (IDs shift 1,2 -> 10,11, plus new seq=2 id=12 "按照b吧")!
	fs.messages["n01/claude-code:s-short"] = []source.RawMessage{
		{ID: 10, Seq: 0, Role: "user", Time: day1Ms, Text: "对比一下单写者和多写者两个方案的利弊，给出具体选项。", Anchor: "h8c://desk/claude-code:s-short#id10"},
		{ID: 11, Seq: 1, Role: "assistant", Time: day1Ms + 1000, Text: "方案 A：多写者并发锁；方案 B：严格单写者 + 10 表只读快照。选哪个？", Anchor: "h8c://desk/claude-code:s-short#id11"},
		{ID: 12, Seq: 2, Role: "user", Time: day1Ms + 3600000, Text: "<USER_REQUEST>earlier context\n=== Active Turn ===\n[chan:123456] 按照b吧</USER_REQUEST>", Anchor: "h8c://desk/claude-code:s-short#id12"},
	}
	fs.candidates[0].UpdatedAtMs = day1Ms + 3600000
	fs.candidates[0].MessageCount = 3

	// Run 2: s-short recovers from rowid shift via prefix_hash, loads prior_context, compiles "按照b吧" with dual anchor! Poison hits retry 2/3.
	res2, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: nowMs + 1000, Reader: fs, Generator: gen})
	if err != nil {
		t.Fatalf("compile run 2: %v", err)
	}
	if !sawPriorContext {
		t.Fatalf("expected cross-window continuation to inject PRIOR_CONTEXT into extract_episode prompt")
	}
	if res2.EpisodesCompiled != 1 || res2.NotesInserted != 1 || res2.EpisodesRetry != 1 {
		t.Fatalf("unexpected run 2 stats: %+v", res2)
	}

	// Verify 4-char confirmation note ("按照b吧") has status_tag='decided', empty human_quote, and dual anchor [id11, id12]!
	w2, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	var shortQuote, shortAnchors, shortAuth, shortStatus, shortNoteID string
	if err := w2.DB().QueryRowContext(ctx, `SELECT id, status_tag, human_quote, anchors_json, authority_anchor FROM event_notes WHERE title = '定稿单写者快照路线'`).Scan(&shortNoteID, &shortStatus, &shortQuote, &shortAnchors, &shortAuth); err != nil {
		t.Fatal(err)
	}
	if shortStatus != "decided" || shortQuote != "" || shortAuth != "h8c://desk/claude-code:s-short#id12" ||
		shortAnchors != `["h8c://desk/claude-code:s-short#id11","h8c://desk/claude-code:s-short#id12"]` {
		t.Fatalf("unexpected short confirmation note: status=%s quote=%q auth=%q anchors=%s", shortStatus, shortQuote, shortAuth, shortAnchors)
	}
	_ = w2.Close()

	// Run 3: Poison hits 3rd failure -> quarantined! And L0 folding is idempotent (0 new fold calls!).
	foldCallsBeforeRun3 := foldCalls
	res3, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: nowMs + 2000, Reader: fs, Generator: gen})
	if err != nil {
		t.Fatalf("compile run 3: %v", err)
	}
	if res3.EpisodesQuarantine != 1 || foldCalls != foldCallsBeforeRun3 {
		t.Fatalf("expected poison quarantined and 0 redundant fold calls, got res3=%+v foldDelta=%d", res3, foldCalls-foldCallsBeforeRun3)
	}

	// Verify L1 weekly fold (>14d later) folds L0 -> L1 AND subsequent compile does NOT infinite-loop re-folding L0!
	future20dMs := nowMs + 20*86400000
	res4, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: future20dMs, Reader: fs, Generator: gen})
	if err != nil {
		t.Fatalf("compile run 4 (L1 fold): %v", err)
	}
	if res4.TrunkL1Folded != 1 || res4.TrunkL0Folded != 0 {
		t.Fatalf("expected L1 fold=1 and L0 fold=0, got %+v", res4)
	}

	// Run 5 right after L1 fold: MUST NOT re-fold L0 (anti-loop invariant: L0 with folded_into != NULL still covers notes)!
	foldCallsBeforeRun5 := foldCalls
	res5, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: future20dMs + 1000, Reader: fs, Generator: gen})
	if err != nil {
		t.Fatalf("compile run 5 (post-L1 idempotency): %v", err)
	}
	if res5.TrunkL0Folded != 0 || res5.TrunkL1Folded != 0 || foldCalls != foldCallsBeforeRun5 {
		t.Fatalf("L0 re-fold infinite loop detected after L1 weekly fold! res5=%+v foldDelta=%d", res5, foldCalls-foldCallsBeforeRun5)
	}

	// Retract shortNoteID -> MUST mark (2026-12-04, life) dirty and re-fold L0!
	w3, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	tx3, _ := w3.DB().BeginTx(ctx, nil)
	if _, err := store.RetractEventNote(ctx, tx3, cfg, shortNoteID, "superseded_in_test"); err != nil {
		t.Fatal(err)
	}
	_ = tx3.Commit()
	_ = w3.Close()

	res6, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: future20dMs + 2000, Reader: fs, Generator: gen})
	if err != nil {
		t.Fatalf("compile run 6 (post-retract refold): %v", err)
	}
	if res6.TrunkL0Folded != 1 {
		t.Fatalf("expected retracted note to trigger L0 re-fold, got %+v", res6)
	}

	// Finally, test ScanForgotten 5-level redaction + 0 plaintext residue in exported 10-table snapshot!
	fs.forgotten = []source.ForgottenRef{
		{NodeID: "n01", NodeName: "desk", SessionKey: "codex:unverified-commit", Purged: true},
	}
	res7, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: future20dMs + 3000, Reader: fs, Generator: gen})
	if err != nil {
		t.Fatalf("compile run 7 (forgotten redaction): %v", err)
	}
	if res7.ForgottenRedacted != 1 || !res7.SnapshotExported {
		t.Fatalf("expected ForgottenRedacted=1 and SnapshotExported=true, got %+v", res7)
	}

	// Verify exported 10-table snapshot.db has ZERO plaintext residue of redacted session!
	snapBytes, err := os.ReadFile(paths.SnapshotDB())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(snapBytes), "同步超时改动") || strings.Contains(string(snapBytes), "把超时调到") {
		t.Fatalf("exported 10-table snapshot.db still contains plaintext residue after forgotten redaction!")
	}
	reader := spine.NewReader(paths, cfg)
	defer reader.Close()
	st, err := reader.LoadState(ctx, future20dMs+4000)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range st.EventNotes {
		if strings.Contains(n.Title, "同步超时改动") {
			t.Fatalf("reader still sees redacted note: %+v", n)
		}
	}
}

func TestStage1PrefixHashRewriteMonthlyL2AndZeroLLMRetire(t *testing.T) {
	ctx := context.Background()
	paths, cfg := setupTestEnv(t)
	cfg.Source.QuietWindowMin = 0

	dayOldMs := time.Date(2026, 8, 10, 10, 0, 0, 0, time.UTC).UnixMilli()
	nowMs := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC).UnixMilli() // > 90 days after 2026-08-10

	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Init(ctx, cfg, "", dayOldMs); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()

	fs := newFakeSource()
	fs.candidates = []source.SessionCandidate{
		{
			Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n02", NodeName: "desk", SessionKey: "claude-code:rewrite-test"},
			UpdatedAtMs: dayOldMs + 1000, MessageCount: 2,
		},
	}
	fs.messages["n02/claude-code:rewrite-test"] = []source.RawMessage{
		{ID: 1, Seq: 0, Role: "user", Time: dayOldMs, Text: "定下来采用方案 X，作为第一版稳定存储方案并记录下来备用。", Anchor: "h8c://desk/claude-code:rewrite-test#id1"},
		{ID: 2, Seq: 1, Role: "assistant", Time: dayOldMs + 1000, Text: "明白，按方案 X 执行。", Anchor: "h8c://desk/claude-code:rewrite-test#id2"},
	}

	foldCalls := 0
	gen := &fakeGenerator{
		fn: func(req llm.Request) (llm.Response, error) {
			if req.TaskName == "fold_trunk" {
				foldCalls++
				return llm.Response{
					ModelID: "fake-llm",
					RawJSON: []byte(`{"nodes":[{"summary_text":"完成存储方案演进定稿","anchors":[],"covered_ids":[]}]}`),
				}, nil
			}
			if strings.Contains(req.Prompt, "方案 Y") {
				return llm.Response{
					ModelID: "fake-llm",
					RawJSON: []byte(`{"notes":[{"title":"修订为方案 Y","decision":"源消息被改写后重提方案 Y","tech_why":"","human_quote":"方案 Y","premise":"","pain_summary":"","kind":"decision","status_tag":"decided","domain":"life","occurred_at":1786356000000,"anchors":["h8c://desk/claude-code:rewrite-test#id1"],"authority_anchor":"h8c://desk/claude-code:rewrite-test#id1","supersedes_id":""}],"rule_updates":[],"marks":[]}`),
				}, nil
			}
			return llm.Response{
				ModelID: "fake-llm",
				RawJSON: []byte(`{"notes":[{"title":"初版方案 X","decision":"采用方案 X","tech_why":"","human_quote":"方案 X","premise":"","pain_summary":"","kind":"decision","status_tag":"decided","domain":"life","occurred_at":1786356000000,"anchors":["h8c://desk/claude-code:rewrite-test#id1"],"authority_anchor":"h8c://desk/claude-code:rewrite-test#id1","supersedes_id":""}],"rule_updates":[],"marks":[]}`),
			}, nil
		},
	}

	// Run 1 (at >90d later): compiles seq 0..1, folds L0 -> L1 -> L2 in one pass!
	res1, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: nowMs, Reader: fs, Generator: gen})
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if res1.TrunkL0Folded != 1 || res1.TrunkL1Folded != 1 || res1.TrunkL2Folded != 1 {
		t.Fatalf("expected L0=1, L1=1, L2=1 fold cascade for >90d old day, got %+v", res1)
	}

	// Rewrite msg 0 in-place with SAME length ("方案 X" -> "方案 Y") and update UpdatedAtMs (no new msg after id=2)!
	fs.messages["n02/claude-code:rewrite-test"][0].Text = "定下来采用方案 Y，作为第一版稳定存储方案并记录下来备用。"
	fs.candidates[0].UpdatedAtMs = dayOldMs + 5000

	// Run 2: detects prefix_hash mismatch -> retracts old note (source_rewritten) and re-extracts "修订为方案 Y"!
	res2, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: nowMs + 1000, Reader: fs, Generator: gen})
	if err != nil {
		t.Fatalf("run 2 (source rewrite): %v", err)
	}
	if res2.EpisodesCompiled != 1 || res2.NotesInserted != 1 {
		t.Fatalf("expected source_rewritten re-extraction, got %+v", res2)
	}

	w2, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	var oldRetracted int
	var oldReason, newNoteID string
	if err := w2.DB().QueryRowContext(ctx, `SELECT retracted, retracted_reason FROM event_notes WHERE title = '初版方案 X'`).Scan(&oldRetracted, &oldReason); err != nil {
		t.Fatal(err)
	}
	if oldRetracted != 1 || oldReason != "source_rewritten" {
		t.Fatalf("expected old note retracted with source_rewritten, got %d %q", oldRetracted, oldReason)
	}
	if err := w2.DB().QueryRowContext(ctx, `SELECT id FROM event_notes WHERE title = '修订为方案 Y' AND retracted = 0`).Scan(&newNoteID); err != nil {
		t.Fatal(err)
	}

	// Retract the ONLY remaining note on 2026-08-10 -> next compile MUST retire L0 with ZERO LLM calls!
	tx, _ := w2.DB().BeginTx(ctx, nil)
	if _, err := store.RetractEventNote(ctx, tx, cfg, newNoteID, "all_retracted"); err != nil {
		t.Fatal(err)
	}
	_ = tx.Commit()
	_ = w2.Close()

	foldCallsBeforeRetire := foldCalls
	res3, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: nowMs + 2000, Reader: fs, Generator: gen})
	if err != nil {
		t.Fatalf("run 3 (zero-LLM L0 retire): %v", err)
	}
	if res3.TrunkL0Folded != 1 || foldCalls != foldCallsBeforeRetire {
		t.Fatalf("expected 0-LLM L0 retirement (TrunkL0Folded=1, foldCalls unchanged), got res3=%+v foldDelta=%d", res3, foldCalls-foldCallsBeforeRetire)
	}
}

func TestB1CompilerSentinelPrefixAndAutomatedSkipInheritance(t *testing.T) {
	ctx := context.Background()
	paths, cfg := setupTestEnv(t)
	cfg.Source.QuietWindowMin = 0
	cfg.EnvelopeRules.IgnoreFirstMessageRegex = `^TASK:\s*`
	nowMs := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC).UnixMilli()
	msgMs := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC).UnixMilli()

	fs := newFakeSource()
	fs.candidates = []source.SessionCandidate{
		// 1. Human session discussing the compiler sentinel mid-sentence -> MUST compile!
		{
			Ref:         source.SessionRef{SourceID: "h8c", NodeID: "nb1", NodeName: "desk", SessionKey: "claude-code:discuss-sentinel"},
			UpdatedAtMs: msgMs + 1000, MessageCount: 2,
		},
		// 2. Real compiler-internal session starting with leading sentinel inside USER_REQUEST -> MUST skip!
		{
			Ref:         source.SessionRef{SourceID: "h8c", NodeID: "nb1", NodeName: "desk", SessionKey: "claude-code:compiler-self"},
			UpdatedAtMs: msgMs + 2000, MessageCount: 2,
		},
		// 3. Automated session matching ignore_first_message_regex on seq 0 -> MUST skip seg 1 AND inherit skip on seg 2!
		{
			Ref:         source.SessionRef{SourceID: "h8c", NodeID: "nb1", NodeName: "desk", SessionKey: "claude-code:auto-batch"},
			UpdatedAtMs: msgMs + 3000, MessageCount: 2,
		},
		// 4. Normal interactive session whose seg 1 is too short (skipped_quiet, mode=interactive),
		//    and seg 2 starts with "TASK:" -> MUST NOT falsely match ignore_first_message_regex!
		{
			Ref:         source.SessionRef{SourceID: "h8c", NodeID: "nb1", NodeName: "desk", SessionKey: "claude-code:normal-seg2-task"},
			UpdatedAtMs: msgMs + 4000, MessageCount: 2,
		},
	}

	fs.messages["nb1/claude-code:discuss-sentinel"] = []source.RawMessage{
		{ID: 1, Seq: 0, Role: "user", Time: msgMs, Text: "<USER_REQUEST>\n请核对 <!-- h8s:compiler-internal --> 逻辑，定下来严格按首行前缀匹配避免误杀正常讨论。\n</USER_REQUEST>", Anchor: "h8c://desk/claude-code:discuss-sentinel#id1"},
		{ID: 2, Seq: 1, Role: "assistant", Time: msgMs + 1000, Text: "明白，已改为严格首行前缀匹配。", Anchor: "h8c://desk/claude-code:discuss-sentinel#id2"},
	}
	fs.messages["nb1/claude-code:compiler-self"] = []source.RawMessage{
		{ID: 1, Seq: 0, Role: "user", Time: msgMs + 1500, Text: "<spine_context>old</spine_context>\n<USER_REQUEST>\n  " + envelope.CompilerInternalSentinel + "\n## EPISODE METADATA\n请提取便签\n</USER_REQUEST>", Anchor: "h8c://desk/claude-code:compiler-self#id1"},
		{ID: 2, Seq: 1, Role: "assistant", Time: msgMs + 2000, Text: `{"notes":[]}`, Anchor: "h8c://desk/claude-code:compiler-self#id2"},
	}
	fs.messages["nb1/claude-code:auto-batch"] = []source.RawMessage{
		{ID: 1, Seq: 0, Role: "user", Time: msgMs + 2500, Text: "TASK: nightly archive sweep across all repositories", Anchor: "h8c://desk/claude-code:auto-batch#id1"},
		{ID: 2, Seq: 1, Role: "assistant", Time: msgMs + 3000, Text: "Sweep done.", Anchor: "h8c://desk/claude-code:auto-batch#id2"},
	}
	fs.messages["nb1/claude-code:normal-seg2-task"] = []source.RawMessage{
		{ID: 1, Seq: 0, Role: "user", Time: msgMs + 3500, Text: "你好呀", Anchor: "h8c://desk/claude-code:normal-seg2-task#id1"},
		{ID: 2, Seq: 1, Role: "assistant", Time: msgMs + 4000, Text: "你好，有什么我可以帮你的。", Anchor: "h8c://desk/claude-code:normal-seg2-task#id2"},
	}

	var extractedKeys []string
	gen := &fakeGenerator{
		fn: func(req llm.Request) (llm.Response, error) {
			if req.TaskName == "fold_trunk" {
				return llm.Response{ModelID: "fake", RawJSON: []byte(`{"nodes":[{"summary_text":"确立哨兵首行匹配规则","anchors":[],"covered_ids":[]}]}`)}, nil
			}
			switch {
			case strings.Contains(req.Prompt, "claude-code:discuss-sentinel"):
				extractedKeys = append(extractedKeys, "discuss-sentinel")
				return llm.Response{ModelID: "fake", RawJSON: []byte(`{"notes":[{"title":"哨兵首行前缀匹配","decision":"严格使用 HasPrefix 检查首行哨兵","tech_why":"","human_quote":"严格按首行前缀匹配","premise":"","pain_summary":"","kind":"decision","status_tag":"decided","domain":"life","occurred_at":1796551200000,"anchors":["h8c://desk/claude-code:discuss-sentinel#id1"],"authority_anchor":"h8c://desk/claude-code:discuss-sentinel#id1","supersedes_id":""}],"rule_updates":[],"marks":[]}`)}, nil
			case strings.Contains(req.Prompt, "claude-code:normal-seg2-task"):
				extractedKeys = append(extractedKeys, "normal-seg2-task")
				return llm.Response{ModelID: "fake", RawJSON: []byte(`{"notes":[{"title":"第二段任务讨论","decision":"定下来第二段首句含 TASK 不误跳过","tech_why":"","human_quote":"定下来采用单写者方案","premise":"","pain_summary":"","kind":"decision","status_tag":"decided","domain":"life","occurred_at":1796551800000,"anchors":["h8c://desk/claude-code:normal-seg2-task#id3"],"authority_anchor":"h8c://desk/claude-code:normal-seg2-task#id3","supersedes_id":""}],"rule_updates":[],"marks":[]}`)}, nil
			default:
				extractedKeys = append(extractedKeys, "UNEXPECTED:"+req.Prompt[:min(len(req.Prompt), 80)])
				return llm.Response{ModelID: "fake", RawJSON: []byte(`{"notes":[],"rule_updates":[],"marks":[]}`)}, nil
			}
		},
	}

	// Run 1: Only discuss-sentinel compiles; compiler-self, auto-batch, and normal-seg2-task(seg1) are skipped.
	res1, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: nowMs, Reader: fs, Generator: gen})
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if res1.EpisodesCompiled != 1 || res1.EpisodesSkipped != 3 || res1.NotesInserted != 1 {
		t.Fatalf("unexpected run 1 stats: %+v", res1)
	}
	if len(extractedKeys) != 1 || extractedKeys[0] != "discuss-sentinel" {
		t.Fatalf("expected only discuss-sentinel extracted in run 1, got %v", extractedKeys)
	}

	// Now append Segment 2 to BOTH auto-batch (no TASK: prefix!) and normal-seg2-task (WITH TASK: prefix!).
	fs.messages["nb1/claude-code:auto-batch"] = append(fs.messages["nb1/claude-code:auto-batch"],
		source.RawMessage{ID: 3, Seq: 2, Role: "user", Time: msgMs + 600000, Text: "Follow up on batch item 2 with a long normal sentence exceeding forty characters and decision words 定下来。", Anchor: "h8c://desk/claude-code:auto-batch#id3"},
		source.RawMessage{ID: 4, Seq: 3, Role: "assistant", Time: msgMs + 601000, Text: "Processed item 2.", Anchor: "h8c://desk/claude-code:auto-batch#id4"},
	)
	fs.candidates[2].UpdatedAtMs = msgMs + 601000
	fs.candidates[2].MessageCount = 4

	fs.messages["nb1/claude-code:normal-seg2-task"] = append(fs.messages["nb1/claude-code:normal-seg2-task"],
		source.RawMessage{ID: 3, Seq: 2, Role: "user", Time: msgMs + 602000, Text: "TASK: 这是第二分段首句以 TASK 开头但属于正常人类会话，定下来采用单写者方案直接推进吧。", Anchor: "h8c://desk/claude-code:normal-seg2-task#id3"},
		source.RawMessage{ID: 4, Seq: 3, Role: "assistant", Time: msgMs + 603000, Text: "好的，马上推进。", Anchor: "h8c://desk/claude-code:normal-seg2-task#id4"},
	)
	fs.candidates[3].UpdatedAtMs = msgMs + 603000
	fs.candidates[3].MessageCount = 4

	// Run 2: auto-batch seg 2 MUST inherit skipped_quiet (0 LLM calls); normal-seg2-task seg 2 MUST compile!
	res2, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: nowMs + 1000, Reader: fs, Generator: gen})
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if res2.EpisodesCompiled != 1 || res2.EpisodesSkipped != 1 || res2.NotesInserted != 1 {
		t.Fatalf("unexpected run 2 stats (want auto-batch inherited skip + normal-seg2 compiled): %+v", res2)
	}
	if len(extractedKeys) != 2 || extractedKeys[1] != "normal-seg2-task" {
		t.Fatalf("expected only normal-seg2-task extracted in run 2, got %v", extractedKeys)
	}
}

func TestB2WakeStepCountAndUpdatedAtNoRereadLoop(t *testing.T) {
	ctx := context.Background()
	paths, cfg := setupTestEnv(t)
	cfg.Source.QuietWindowMin = 0
	nowMs := int64(1796550000000)

	fs := newFakeSource()
	// Simulate Wake Antigravity session: entry.messages = 130 (step_count), actual dialogue = 2 (seq 0,1, msg.time=1000), updated_at=2000!
	const msgTime = int64(1796540001000)
	const listUpdatedAt = int64(1796540002000)
	fs.candidates = []source.SessionCandidate{
		{
			Ref:          source.SessionRef{SourceID: "h8c", NodeID: "nwake", NodeName: "desk", SessionKey: "antigravity:wake-1"},
			UpdatedAtMs:  listUpdatedAt,
			MessageCount: 130,
		},
	}
	fs.messages["nwake/antigravity:wake-1"] = []source.RawMessage{
		{ID: 1, Seq: 0, Role: "user", Time: msgTime, Text: "定下来采用纯 Go 实现整个只读快照导出与同步链路，不要引入 CGO 依赖。", Anchor: "h8c://desk/antigravity:wake-1#id1"},
		{ID: 2, Seq: 1, Role: "assistant", Time: msgTime, Text: "收到，严格遵循纯 Go 零 CGO 约束。", Anchor: "h8c://desk/antigravity:wake-1#id2"},
	}

	gen := &fakeGenerator{
		fn: func(req llm.Request) (llm.Response, error) {
			if req.TaskName == "fold_trunk" {
				return llm.Response{ModelID: "fake", RawJSON: []byte(`{"nodes":[{"summary_text":"确立纯 Go 零 CGO 实现方案","anchors":[],"covered_ids":[]}]}`)}, nil
			}
			return llm.Response{
				ModelID: "fake",
				RawJSON: []byte(fmt.Sprintf(`{"notes":[{"title":"纯 Go 零 CGO","decision":"采用纯 Go 零 CGO","tech_why":"","human_quote":"纯 Go 实现","premise":"","pain_summary":"","kind":"decision","status_tag":"decided","domain":"life","occurred_at":%d,"anchors":["h8c://desk/antigravity:wake-1#id1"],"authority_anchor":"h8c://desk/antigravity:wake-1#id1","supersedes_id":""}],"rule_updates":[],"marks":[]}`, msgTime)),
			}, nil
		},
	}

	// Run 1: compiles cleanly and preserves real msgTime on event_notes.occurred_at.
	res1, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: nowMs, Reader: fs, Generator: gen})
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if res1.EpisodesScanned != 1 || res1.EpisodesCompiled != 1 || res1.NotesInserted != 1 {
		t.Fatalf("unexpected run 1 stats: %+v", res1)
	}
	loadsAfterRun1 := fs.countLoads("antigravity:wake-1")

	// Verify event_notes.occurred_at strictly equals real msgTime (NOT listUpdatedAt!).
	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	var noteOcc int64
	if err := w.DB().QueryRowContext(ctx, `SELECT occurred_at FROM event_notes WHERE title = '纯 Go 零 CGO'`).Scan(&noteOcc); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	if noteOcc != msgTime {
		t.Fatalf("event_notes.occurred_at = %d, want real message time %d", noteOcc, msgTime)
	}

	// Run 2 immediately after: MUST NOT re-select session or call LoadMessages (episodes_scanned == 0)!
	res2, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: nowMs + 1000, Reader: fs, Generator: gen})
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if res2.EpisodesScanned != 0 {
		t.Fatalf("expected episodes_scanned == 0 on run 2 (no Wake step_count loop), got %+v", res2)
	}
	if got := fs.countLoads("antigravity:wake-1"); got != loadsAfterRun1 {
		t.Fatalf("expected zero new LoadMessages calls on run 2, got %d -> %d", loadsAfterRun1, got)
	}

	// Run 3: step_count bumps to 135 and updated_at bumps to +500ms, STILL no new dialogue messages -> advances watermark.
	fs.candidates[0].MessageCount = 135
	fs.candidates[0].UpdatedAtMs = listUpdatedAt + 500
	if _, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: nowMs + 2000, Reader: fs, Generator: gen}); err != nil {
		t.Fatalf("run 3: %v", err)
	}
	loadsAfterRun3 := fs.countLoads("antigravity:wake-1")

	// Run 4 immediately after: MUST NOT loop again (episodes_scanned == 0, 0 new LoadMessages)!
	res4, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: nowMs + 3000, Reader: fs, Generator: gen})
	if err != nil {
		t.Fatalf("run 4: %v", err)
	}
	if res4.EpisodesScanned != 0 || fs.countLoads("antigravity:wake-1") != loadsAfterRun3 {
		t.Fatalf("expected watermark settled after no-op fallback on run 4: res4=%+v loads=%d->%d", res4, loadsAfterRun3, fs.countLoads("antigravity:wake-1"))
	}
}

func TestB3SinceTrimChunkingAndPerSegmentQuarantine(t *testing.T) {
	ctx := context.Background()
	paths, cfg := setupTestEnv(t)
	cfg.Source.QuietWindowMin = 0

	tBefore := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC).UnixMilli()
	tSince := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC).UnixMilli()
	tAfter := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC).UnixMilli()
	nowMs := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC).UnixMilli()
	cfg.Source.Since = "2026-12-05T00:00:00Z"

	fs := newFakeSource()

	// Session 1: Messages seq 0,1 before sinceMs, seq 2 ("按照b吧") after sinceMs -> seq 0,1 trimmed to PRIOR_CONTEXT only!
	fs.candidates = append(fs.candidates, source.SessionCandidate{
		Ref:         source.SessionRef{SourceID: "h8c", NodeID: "nb3", NodeName: "desk", SessionKey: "claude-code:since-trim"},
		UpdatedAtMs: tAfter + 1000, MessageCount: 3,
	})
	fs.messages["nb3/claude-code:since-trim"] = []source.RawMessage{
		{ID: 1, Seq: 0, Role: "user", Time: tBefore, Text: "很久以前的历史旧问题：单库还是双库？", Anchor: "h8c://desk/claude-code:since-trim#id1"},
		{ID: 2, Seq: 1, Role: "assistant", Time: tBefore + 1000, Text: "方案 A：双库；方案 B：单写者只读快照。选哪个？", Anchor: "h8c://desk/claude-code:since-trim#id2"},
		{ID: 3, Seq: 2, Role: "user", Time: tAfter, Text: "按照b吧", Anchor: "h8c://desk/claude-code:since-trim#id3"},
	}

	// Session 1b: All messages older than sinceMs despite newer UpdatedAtMs -> skipped_quiet, 0 LLM calls!
	fs.candidates = append(fs.candidates, source.SessionCandidate{
		Ref:         source.SessionRef{SourceID: "h8c", NodeID: "nb3", NodeName: "desk", SessionKey: "claude-code:all-pre-since"},
		UpdatedAtMs: tSince + 500, MessageCount: 2,
	})
	fs.messages["nb3/claude-code:all-pre-since"] = []source.RawMessage{
		{ID: 1, Seq: 0, Role: "user", Time: tBefore, Text: "这是一条全部早于 source.since 的旧会话，超过四十字符且含定下来关键词但不该送入模型。", Anchor: "h8c://desk/claude-code:all-pre-since#id1"},
		{ID: 2, Seq: 1, Role: "assistant", Time: tBefore + 500, Text: "旧回复。", Anchor: "h8c://desk/claude-code:all-pre-since#id2"},
	}

	// Session 2: Oversized 85-message session -> MUST split into 3 chunks (40 + 40 + 5) with MaxTokens=4096 and inter-chunk PRIOR_CONTEXT!
	longMsgs := make([]source.RawMessage, 0, 85)
	for i := 0; i < 85; i++ {
		role := "user"
		text := fmt.Sprintf("第 %d 轮真实人类确认输入，包含足够长度与明确工程方向说明以触发提取。", i)
		if i%2 == 1 {
			role = "assistant"
			text = fmt.Sprintf("第 %d 轮助手回复并列出下一阶段实施步骤与确认选项？", i)
		}
		longMsgs = append(longMsgs, source.RawMessage{
			ID: int64(i + 1), Seq: int64(i), Role: role, Time: tAfter + int64(i)*1000,
			Text: text, Anchor: fmt.Sprintf("h8c://desk/claude-code:long-85#id%d", i+1),
		})
	}
	fs.candidates = append(fs.candidates, source.SessionCandidate{
		Ref:         source.SessionRef{SourceID: "h8c", NodeID: "nb3", NodeName: "desk", SessionKey: "claude-code:long-85"},
		UpdatedAtMs: tAfter + 90000, MessageCount: 85,
	})
	fs.messages["nb3/claude-code:long-85"] = longMsgs

	// Session 3: Segment 1 (seq 0..3) fails 3x -> quarantined; later seq 4..5 arrives -> MUST compile cleanly!
	fs.candidates = append(fs.candidates, source.SessionCandidate{
		Ref:         source.SessionRef{SourceID: "h8c", NodeID: "nb3", NodeName: "desk", SessionKey: "claude-code:quarantine-resume"},
		UpdatedAtMs: tAfter + 100000, MessageCount: 4,
	})
	fs.messages["nb3/claude-code:quarantine-resume"] = []source.RawMessage{
		{ID: 1, Seq: 0, Role: "user", Time: tAfter + 95000, Text: "POISON_SEG1 这是第一段会触发上游模型连续三次报错的超过四十字符测试输入。", Anchor: "h8c://desk/claude-code:quarantine-resume#id1"},
		{ID: 2, Seq: 1, Role: "assistant", Time: tAfter + 96000, Text: "处理中。", Anchor: "h8c://desk/claude-code:quarantine-resume#id2"},
		{ID: 3, Seq: 2, Role: "user", Time: tAfter + 97000, Text: "继续重试一下看看。", Anchor: "h8c://desk/claude-code:quarantine-resume#id3"},
		{ID: 4, Seq: 3, Role: "assistant", Time: tAfter + 98000, Text: "依然异常。", Anchor: "h8c://desk/claude-code:quarantine-resume#id4"},
	}

	var sincePromptOK bool
	var longChunkCalls int
	var longPriorContexts int
	var maxTokensSeen int

	gen := &fakeGenerator{
		fn: func(req llm.Request) (llm.Response, error) {
			if req.TaskName == "fold_trunk" {
				return llm.Response{ModelID: "fake", RawJSON: []byte(`{"nodes":[{"summary_text":"完成分块与故障隔离验证","anchors":[],"covered_ids":[]}]}`)}, nil
			}
			if req.MaxTokens > maxTokensSeen {
				maxTokensSeen = req.MaxTokens
			}
			switch {
			case strings.Contains(req.Prompt, "claude-code:since-trim"):
				// Verify seq 0,1 are ONLY in PRIOR_CONTEXT and NOT inside EPISODE TRANSCRIPT!
				_, transcriptPart, hasSplit := strings.Cut(req.Prompt, "## EPISODE TRANSCRIPT")
				if hasSplit &&
					strings.Contains(req.Prompt, "## PRIOR_CONTEXT") &&
					!strings.Contains(transcriptPart, "很久以前的历史旧问题") &&
					strings.Contains(transcriptPart, "按照b吧") {
					sincePromptOK = true
				}
				return llm.Response{
					ModelID: "fake",
					RawJSON: []byte(fmt.Sprintf(`{"notes":[{"title":"裁剪后拍板","decision":"选择方案 B","tech_why":"","human_quote":"按照b吧","premise":"","pain_summary":"","kind":"decision","status_tag":"decided","domain":"life","occurred_at":%d,"anchors":["h8c://desk/claude-code:since-trim#id3"],"authority_anchor":"h8c://desk/claude-code:since-trim#id3","supersedes_id":""}],"rule_updates":[],"marks":[]}`, tAfter)),
				}, nil

			case strings.Contains(req.Prompt, "claude-code:all-pre-since"):
				t.Errorf("all-pre-since session should have been skipped without calling LLM")
				return llm.Response{ModelID: "fake", RawJSON: []byte(`{"notes":[],"rule_updates":[],"marks":[]}`)}, nil

			case strings.Contains(req.Prompt, "claude-code:long-85"):
				longChunkCalls++
				if strings.Contains(req.Prompt, "## PRIOR_CONTEXT") {
					longPriorContexts++
				}
				return llm.Response{ModelID: "fake", RawJSON: []byte(`{"notes":[],"rule_updates":[],"marks":[]}`)}, nil

			case strings.Contains(req.Prompt, "claude-code:quarantine-resume"):
				_, transcriptPart, _ := strings.Cut(req.Prompt, "## EPISODE TRANSCRIPT")
				if strings.Contains(transcriptPart, "POISON_SEG1") {
					return llm.Response{}, errors.New("poison segment 1 boom")
				}
				return llm.Response{
					ModelID: "fake",
					RawJSON: []byte(fmt.Sprintf(`{"notes":[{"title":"隔离后新段恢复","decision":"新到达的 seq 4..5 正常落库","tech_why":"","human_quote":"隔离后恢复正常编译","premise":"","pain_summary":"","kind":"decision","status_tag":"decided","domain":"life","occurred_at":%d,"anchors":["h8c://desk/claude-code:quarantine-resume#id5"],"authority_anchor":"h8c://desk/claude-code:quarantine-resume#id5","supersedes_id":""}],"rule_updates":[],"marks":[]}`, tAfter+200000)),
				}, nil
			}
			return llm.Response{ModelID: "fake", RawJSON: []byte(`{"notes":[],"rule_updates":[],"marks":[]}`)}, nil
		},
	}

	// Run 1: since-trim compiles (1), long-85 splits into 3 chunks (3), quarantine-resume fails 1/3.
	res1, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: nowMs, Reader: fs, Generator: gen})
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if !sincePromptOK {
		t.Fatalf("source.since trimming failed to keep pre-since messages solely in PRIOR_CONTEXT")
	}
	if maxTokensSeen != 4096 {
		t.Fatalf("expected extract_episode MaxTokens=4096, got %d", maxTokensSeen)
	}
	if longChunkCalls != 3 || longPriorContexts != 2 {
		t.Fatalf("expected 85-msg session split into 3 chunks with 2 inter-chunk PRIOR_CONTEXTs, got chunks=%d priors=%d", longChunkCalls, longPriorContexts)
	}
	if res1.EpisodesCompiled != 4 || res1.EpisodesSkipped != 1 || res1.EpisodesRetry != 1 {
		t.Fatalf("unexpected run 1 stats: %+v", res1)
	}

	// Verify since-trim dual anchor [#id2, #id3] from pre-since PRIOR_CONTEXT!
	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	var trimAnchors string
	if err := w.DB().QueryRowContext(ctx, `SELECT anchors_json FROM event_notes WHERE title = '裁剪后拍板'`).Scan(&trimAnchors); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	if trimAnchors != `["h8c://desk/claude-code:since-trim#id2","h8c://desk/claude-code:since-trim#id3"]` {
		t.Fatalf("expected dual anchor referencing pre-since assistant #id2, got %s", trimAnchors)
	}

	// Run 2 & Run 3: quarantine-resume fails 2/3 then 3/3 -> quarantined at (0..3)!
	res2, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: nowMs + 1000, Reader: fs, Generator: gen})
	if err != nil || res2.EpisodesRetry != 1 {
		t.Fatalf("run 2: res=%+v err=%v", res2, err)
	}
	res3, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: nowMs + 2000, Reader: fs, Generator: gen})
	if err != nil || res3.EpisodesQuarantine != 1 {
		t.Fatalf("run 3 (quarantine): res=%+v err=%v", res3, err)
	}

	// Run 4 (no new messages): quarantined session stays quiet (0 scanned)!
	res4, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: nowMs + 3000, Reader: fs, Generator: gen})
	if err != nil || res4.EpisodesScanned != 0 {
		t.Fatalf("run 4 should scan 0 when no new msgs arrived after quarantine: res=%+v err=%v", res4, err)
	}

	// Now new messages (seq 4..5) arrive on quarantine-resume!
	fs.messages["nb3/claude-code:quarantine-resume"] = append(fs.messages["nb3/claude-code:quarantine-resume"],
		source.RawMessage{ID: 5, Seq: 4, Role: "user", Time: tAfter + 200000, Text: "定下来隔离后恢复正常编译，新对话继续提取落库绝不被旧段冻死。", Anchor: "h8c://desk/claude-code:quarantine-resume#id5"},
		source.RawMessage{ID: 6, Seq: 5, Role: "assistant", Time: tAfter + 201000, Text: "收到，新段正常编译。", Anchor: "h8c://desk/claude-code:quarantine-resume#id6"},
	)
	fs.candidates[3].UpdatedAtMs = tAfter + 201000
	fs.candidates[3].MessageCount = 6

	// Run 5: MUST compile new segment (4..5) cleanly while keeping (0..3) quarantined!
	res5, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: nowMs + 4000, Reader: fs, Generator: gen})
	if err != nil {
		t.Fatalf("run 5 (resume after quarantine): %v", err)
	}
	if res5.EpisodesCompiled != 1 || res5.NotesInserted != 1 {
		t.Fatalf("expected new segment (4..5) compiled after quarantine, got %+v", res5)
	}
	w2, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	defer w2.Close()
	var qStatus, cStatus string
	if err := w2.DB().QueryRowContext(ctx, `SELECT status FROM episodes WHERE session_key = 'claude-code:quarantine-resume' AND first_seq = 0`).Scan(&qStatus); err != nil {
		t.Fatal(err)
	}
	if err := w2.DB().QueryRowContext(ctx, `SELECT status FROM episodes WHERE session_key = 'claude-code:quarantine-resume' AND first_seq = 4`).Scan(&cStatus); err != nil {
		t.Fatal(err)
	}
	if qStatus != "quarantined" || cStatus != "compiled" {
		t.Fatalf("expected seg(0..3)=quarantined and seg(4..5)=compiled, got %s and %s", qStatus, cStatus)
	}
}

func TestB4MCPBackbindRejectsEmptyQuoteOnLongHumanTurn(t *testing.T) {
	ctx := context.Background()
	paths, cfg := setupTestEnv(t)
	nowMs := int64(1796600000000)

	fs := newFakeSource()
	// Preceding assistant mentions slot_key "rl:no-auto-merge", but human replies with an unrelated >= 12 rune message!
	fs.messages["nb4/claude-code:mcp-long-empty"] = []source.RawMessage{
		{ID: 1, Seq: 0, Role: "assistant", Time: nowMs - 3000, Text: "我准备顺便加上规则 rl:no-auto-merge 限制自动合并。", Anchor: "h8c://desk/claude-code:mcp-long-empty#id1"},
		{ID: 2, Seq: 1, Role: "user", Time: nowMs - 2000, Text: "先别管那个，帮我查一下今天的构建日志为什么超时了。", Anchor: "h8c://desk/claude-code:mcp-long-empty#id2"},
		{ID: 3, Seq: 2, Role: "assistant", Time: nowMs - 500, Text: "好的我去查构建日志。", Anchor: "h8c://desk/claude-code:mcp-long-empty#id3"},
	}

	// Rogue MCP rule leaves HumanQuote EMPTY hoping prevAsst mention of rl:no-auto-merge will pass!
	rulePayload, _ := outbox.MarshalPayload(outbox.RulePayload{
		SlotKey: "rl:no-auto-merge", Domain: "work", Category: "redline", ScopeFilter: "*",
		Statement: "禁止自动合并", AuthorityAnchor: "h8c://desk/claude-code:mcp-long-empty@t1796599999000", DecidedAt: nowMs - 1000,
	})
	if _, err := outbox.WriteInboxOp(paths.InboxDir(), outbox.Op{
		V: 1, OpID: fixtureID("op_mcp_empty_quote_long"), Kind: outbox.KindRule, Origin: outbox.OriginMCP,
		NodeID: "nb4", SessionKey: "claude-code:mcp-long-empty", CreatedAt: nowMs - 1000,
		HumanQuote: "", Payload: rulePayload,
	}, nowMs-1000); err != nil {
		t.Fatal(err)
	}

	addRecordCall(t, paths, fs, "op_mcp_empty_quote_long", "claude-code:mcp-long-empty")
	res, err := compile.Run(ctx, paths, cfg, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
	if err != nil {
		t.Fatalf("stage0: %v", err)
	}
	if res.Stage0Rejected != 1 || res.Stage0Applied != 0 {
		t.Fatalf("expected MCP rule with empty human_quote on >=12-rune turn rejected, got %+v", res)
	}

	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	var status, reason string
	if err := w.DB().QueryRowContext(ctx, `SELECT status, reason FROM processed_ops WHERE op_id = ?`, fixtureID("op_mcp_empty_quote_long")).Scan(&status, &reason); err != nil {
		t.Fatal(err)
	}
	if status != "rejected" || reason != "missing_human_authority" {
		t.Fatalf("expected rejected/missing_human_authority, got %s/%s", status, reason)
	}
	var ruleCnt int
	_ = w.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM slot_rules WHERE slot_key = 'rl:no-auto-merge'`).Scan(&ruleCnt)
	if ruleCnt != 0 {
		t.Fatalf("rogue MCP rule leaked into slot_rules!")
	}
}

func TestLinkedFixesPeerRenameYieldGuardRebindAndOfflineExport(t *testing.T) {
	ctx := context.Background()
	paths, cfg := setupTestEnv(t)
	cfg.Source.QuietWindowMin = 0
	nowMs := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC).UnixMilli()
	msgMs := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC).UnixMilli()

	// Seed spine.db with:
	// 1. Historical session_binding & note under old node_name "old-laptop" (Linked Fix #1 peer rename)
	// 2. Fallback worker episode + note for late interactive upgrade & stale bound_at guard (Linked Fix #3)
	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Init(ctx, cfg, "", nowMs-10000); err != nil {
		t.Fatal(err)
	}
	tx, err := w.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertSessionBinding(ctx, tx, cfg, store.SessionBindingInput{
		NodeID: "nren01", NodeName: "old-laptop", SessionKey: "claude-code:secret-renamed",
		Host: "claude", Scope: "workspace:general", Domain: "life", PersonaMode: "interactive", BoundAt: nowMs - 8000,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.InsertEventNote(ctx, tx, cfg, store.EventNoteInput{
		OccurredAt: nowMs - 7000, Scope: "workspace:general", Domain: "life", Kind: "decision",
		StatusTag: "decided", ActorKind: "human", Title: "改名设备机密标题ZZZ", Decision: "改名设备机密正文ZZZ",
		Anchors: []string{"h8c://old-laptop/claude-code:secret-renamed#id1"}, AuthorityAnchor: "h8c://old-laptop/claude-code:secret-renamed#id1",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO episodes (source_id, node_id, session_key, first_seq, last_seq, first_msg_id, last_msg_id, last_msg_time, content_rev, prefix_hash, scope, domain, mode, status, retry_count, tool_calls, has_human_redirect, occurred_at, updated_at)
VALUES ('h8c', 'nupg01', 'claude-code:worker-to-interactive', 0, 1, 1, 2, ?, 1, 'phw', 'workspace:general', 'life', 'worker', 'compiled', 0, 0, 0, ?, ?);`,
		nowMs-6000, nowMs-6000, nowMs-6000); err != nil {
		t.Fatal(err)
	}
	upgNoteID, err := store.InsertEventNote(ctx, tx, cfg, store.EventNoteInput{
		OccurredAt: nowMs - 6000, Scope: "workspace:general", Domain: "life", Kind: "decision",
		StatusTag: "decided", ActorKind: "human", Title: "兜底worker待升级便签", Decision: "绑定升级为interactive后应撤回",
		Anchors: []string{"h8c://desk/claude-code:worker-to-interactive#id1"}, AuthorityAnchor: "h8c://desk/claude-code:worker-to-interactive#id1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()

	// Enqueue:
	// - Late authoritative session_bind upgrading fallback worker -> interactive (same scope/domain!)
	// - Pending MCP op waiting in inbox/ (to verify Linked Fix #2 on-demand Stage 0 yield does NOT re-read its transcript per unit!)
	upgBindPayload, _ := outbox.MarshalPayload(outbox.SessionBindPayload{
		NodeID: "nupg01", NodeName: "desk", SessionKey: "claude-code:worker-to-interactive",
		Host: "claude", Scope: "workspace:general", Domain: "life", PersonaMode: "interactive", BoundAt: nowMs - 500,
	})
	if _, err := outbox.WriteInboxOp(paths.InboxDir(), outbox.Op{
		V: 1, OpID: "op_bind_upg_1", Kind: outbox.KindSessionBind, Origin: outbox.OriginHook,
		NodeID: "nupg01", SessionKey: "claude-code:worker-to-interactive", CreatedAt: nowMs - 500, Payload: upgBindPayload,
	}, nowMs-500); err != nil {
		t.Fatal(err)
	}
	pendingMCPPayload, _ := outbox.MarshalPayload(outbox.RulePayload{
		SlotKey: "pref:pending-mcp", Domain: "work", Category: "preference", ScopeFilter: "*",
		Statement: "等待原片的 MCP 偏好", AuthorityAnchor: "h8c://desk/claude-code:mcp-waiting@t1796630000000", DecidedAt: nowMs - 1000,
	})
	if _, err := outbox.WriteInboxOp(paths.InboxDir(), outbox.Op{
		V: 1, OpID: "op_mcp_waiting", Caller: fixtureCaller(), Kind: outbox.KindRule, Origin: outbox.OriginMCP,
		NodeID: "nwait", SessionKey: "claude-code:mcp-waiting", CreatedAt: nowMs - 1000, HumanQuote: "确认偏好", Payload: pendingMCPPayload,
	}, nowMs-1000); err != nil {
		t.Fatal(err)
	}

	fs := newFakeSource()
	// Purged session reported under NEW node_name "new-laptop" (same immutable node_id "nren01")!
	fs.forgotten = []source.ForgottenRef{
		{NodeID: "nren01", NodeName: "new-laptop", SessionKey: "claude-code:secret-renamed", Purged: true},
	}
	// 3 normal sessions to verify inter-unit Stage 0 yield behavior
	for i := 1; i <= 3; i++ {
		key := fmt.Sprintf("claude-code:yield-s%d", i)
		fs.candidates = append(fs.candidates, source.SessionCandidate{
			Ref:         source.SessionRef{SourceID: "h8c", NodeID: "nyld", NodeName: "desk", SessionKey: key},
			UpdatedAtMs: msgMs + int64(i)*1000, MessageCount: 2,
		})
		fs.messages["nyld/"+key] = []source.RawMessage{
			{ID: 1, Seq: 0, Role: "user", Time: msgMs + int64(i)*1000, Text: fmt.Sprintf("第 %d 条用于测试单元间隙按需让渡触发机制的真实人类长句输入，确保总长度严格超过四十个字符并顺利进入提取流水线。", i), Anchor: fmt.Sprintf("h8c://desk/%s#id1", key)},
			{ID: 2, Seq: 1, Role: "assistant", Time: msgMs + int64(i)*1000 + 100, Text: "收到。", Anchor: fmt.Sprintf("h8c://desk/%s#id2", key)},
		}
	}

	midInjected := false
	gen := &fakeGenerator{
		fn: func(req llm.Request) (llm.Response, error) {
			if req.TaskName == "fold_trunk" {
				return llm.Response{ModelID: "fake", RawJSON: []byte(`{"nodes":[{"summary_text":"摘要","anchors":[],"covered_ids":[]}]}`)}, nil
			}
			// Inject ONE brand-new inbox op mid-compile during yield-s2 to prove on-demand yield fires ONLY when new input arrives!
			if !midInjected && strings.Contains(req.Prompt, "claude-code:yield-s2") {
				midInjected = true
				p, _ := outbox.MarshalPayload(outbox.HandoffPayload{
					WorkKey: "wk:mid-yield", Scope: "workspace:general", Domain: "life",
					NodeID: "desk", Actor: "human", Summary: "编译间隙到达的交接", Anchor: "cli://desk@t1796630001000",
					UpdatedAt: nowMs, Status: "open",
				})
				_, _ = outbox.WriteInboxOp(paths.InboxDir(), outbox.Op{
					V: 1, OpID: "op_mid_yield_handoff", Kind: outbox.KindHandoff, Origin: outbox.OriginCLI,
					NodeID: "desk", CreatedAt: nowMs, Payload: p,
				}, nowMs)
			}
			return llm.Response{ModelID: "fake", RawJSON: []byte(`{"notes":[],"rule_updates":[],"marks":[]}`)}, nil
		},
	}

	res, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: nowMs, Reader: fs, Generator: gen})
	if err != nil {
		t.Fatalf("compile run: %v", err)
	}
	// Verify Linked Fix #1: peer-renamed forgotten note redacted with 0 plaintext residue in snapshot.db!
	if res.ForgottenRedacted != 1 || !res.SnapshotExported {
		t.Fatalf("expected peer-renamed forgotten redacted & exported, got %+v", res)
	}
	snapBytes, err := os.ReadFile(paths.SnapshotDB())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(snapBytes), "改名设备机密") {
		t.Fatalf("peer-renamed forgotten plaintext leaked into snapshot.db!")
	}

	// Verify Linked Fix #2: op_mcp_waiting transcript was loaded EXACTLY 2 times total:
	//   1) initial Stage 0
	//   2) the single on-demand yield triggered after yield-s2 when op_mid_yield_handoff arrived
	//   (NOT after yield-s1 and NOT after yield-s3!)
	if loads := fs.countLoads("claude-code:mcp-waiting"); loads != 2 {
		t.Fatalf("expected mcp-waiting loaded exactly 2 times (initial + 1 on-demand yield), got %d", loads)
	}
	if res.Stage0Applied != 2 || res.Stage0Rebound != 1 {
		t.Fatalf("expected Stage0Applied=2 (bind_upg + mid_yield_handoff) and Stage0Rebound=1, got %+v", res)
	}

	// Verify Linked Fix #3: fallback worker -> interactive retracted upgNoteID and cleared episode!
	w2, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	var retracted int
	var retReason string
	if err := w2.DB().QueryRowContext(ctx, `SELECT retracted, retracted_reason FROM event_notes WHERE id = ?`, upgNoteID).Scan(&retracted, &retReason); err != nil {
		t.Fatal(err)
	}
	var upgEpCnt int
	_ = w2.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM episodes WHERE session_key = 'claude-code:worker-to-interactive'`).Scan(&upgEpCnt)
	_ = w2.Close()
	if retracted != 1 || retReason != "session_rebound" || upgEpCnt != 0 {
		t.Fatalf("expected worker->interactive upgrade to retract note and clear episode, got retracted=%d reason=%q epCnt=%d", retracted, retReason, upgEpCnt)
	}

	// Verify Linked Fix #4: When Stage 1 source fails (e.g. h8c control.sock down), Stage 0 commits MUST still export snapshot.db & prune outbox!
	offlineRulePayload, _ := outbox.MarshalPayload(outbox.RulePayload{
		SlotKey: "pref:offline-stage0", Domain: "work", Category: "preference", ScopeFilter: "*",
		Statement: "h8c 停机时显式记录仍导出快照", AuthorityAnchor: "cli://desk@t1796630005000", DecidedAt: nowMs + 5000,
	})
	if err := outbox.Append(paths.OutboxLock(), paths.OutboxFile(), outbox.Op{
		V: 1, OpID: "op_offline_stage0_rule", Kind: outbox.KindRule, Origin: outbox.OriginCLI,
		NodeID: "desk", CreatedAt: nowMs + 5000, Payload: offlineRulePayload,
	}, true); err != nil {
		t.Fatal(err)
	}

	deadSource := newFakeSource()
	deadSource.scanForgottenErr = errors.New("dial unix control.sock: connection refused")

	offRes, offErr := compile.Run(ctx, paths, cfg, compile.Options{
		NowMs:     nowMs + 6000,
		Reader:    deadSource,
		Generator: gen,
	})
	if offErr == nil {
		t.Fatalf("expected Stage 1 error when source control.sock is offline")
	}
	if offRes.Stage0Applied != 1 || !offRes.SnapshotExported {
		t.Fatalf("expected Stage 0 op applied and snapshot exported despite Stage 1 source error, got %+v", offRes)
	}

	// Verify installed snapshot.db has pref:offline-stage0 and local outbox.jsonl was pruned!
	remOps, err := outbox.ReadAll(paths.OutboxFile())
	if err != nil {
		t.Fatal(err)
	}
	if len(remOps) != 0 {
		t.Fatalf("expected local outbox pruned after Stage 0 export, got %d remaining", len(remOps))
	}
	spReader := spine.NewReader(paths, cfg)
	defer spReader.Close()
	st, err := spReader.LoadState(ctx, nowMs+7000)
	if err != nil {
		t.Fatal(err)
	}
	foundOfflineRule := false
	for _, r := range st.SlotRules {
		if r.SlotKey == "pref:offline-stage0" {
			foundOfflineRule = true
			break
		}
	}
	if !foundOfflineRule {
		t.Fatalf("installed snapshot.db missing Stage 0 rule exported before Stage 1 error: %+v", st.SlotRules)
	}
}

func TestStage0CrossCandidateMCPBackbinding(t *testing.T) {
	ctx := context.Background()

	t.Run("placeholder_unique_receipt_and_short_dual_anchor", func(t *testing.T) {
		paths, cfg := setupTestEnv(t)
		nowMs := int64(1796700000000)

		fs := newFakeSource()
		fs.candidates = []source.SessionCandidate{
			{
				Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n10", NodeName: "desk", SessionKey: "claude-code:real-quote"},
				CreatedAtMs: nowMs - 30000, UpdatedAtMs: nowMs - 500, MessageCount: 2,
			},
			{
				Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n10", NodeName: "desk", SessionKey: "codex:real-short"},
				CreatedAtMs: nowMs - 30000, UpdatedAtMs: nowMs - 500, MessageCount: 2,
			},
		}
		fs.messages["n10/claude-code:real-quote"] = []source.RawMessage{
			{ID: 1, Seq: 0, Role: "user", Time: nowMs - 2000, Text: "定下来热路径绝对禁止发起任何远端网络请求，写进红线吧。", Anchor: "h8c://desk/claude-code:real-quote#id1"},
			{ID: 2, Seq: 1, Role: "assistant", Time: nowMs - 1000, Text: "已记录红线。", Anchor: "h8c://desk/claude-code:real-quote#id2"},
		}
		fs.messages["n10/codex:real-short"] = []source.RawMessage{
			{ID: 10, Seq: 0, Role: "assistant", Time: nowMs - 3000, Text: "建议将「双层回绑架构」定稿为 MCP 动态解析加单写者唯一性回绑，确认吗？", Anchor: "h8c://desk/codex:real-short#id10"},
			{ID: 11, Seq: 1, Role: "user", Time: nowMs - 2000, Text: "就这么定", Anchor: "h8c://desk/codex:real-short#id11"},
		}

		rulePayload, _ := outbox.MarshalPayload(outbox.RulePayload{
			SlotKey: "rl:hot-no-net", Domain: "work", Category: "redline", ScopeFilter: "*",
			Statement: "热路径绝对禁止发起远端网络请求", AuthorityAnchor: "h8c://desk/mcp:default@t1796699998500", DecidedAt: nowMs - 1500,
		})
		if _, err := outbox.WriteInboxOp(paths.InboxDir(), outbox.Op{
			V: 1, OpID: fixtureID("op_ph_rule"), Kind: outbox.KindRule, Origin: outbox.OriginMCP,
			NodeID: "n10", SessionKey: "mcp:default", CreatedAt: nowMs - 1500,
			HumanQuote: "热路径绝对禁止发起任何远端网络请求", Payload: rulePayload,
		}, nowMs-1500); err != nil {
			t.Fatal(err)
		}

		notePayload, _ := outbox.MarshalPayload(outbox.NotePayload{
			OccurredAt: nowMs - 1400, Scope: "repo:acme/sync-bus", Domain: "work", Kind: "decision", StatusTag: "decided",
			ActorKind: "main_agent", Title: "双层回绑架构", Decision: "MCP 动态解析加单写者唯一性回绑", HumanQuote: "就这么定",
			Anchors: []string{"h8c://desk/mcp:default@t1796699998600"}, AuthorityAnchor: "h8c://desk/mcp:default@t1796699998600",
		})
		if _, err := outbox.WriteInboxOp(paths.InboxDir(), outbox.Op{
			V: 1, OpID: fixtureID("op_ph_short_note"), Kind: outbox.KindNote, Origin: outbox.OriginMCP,
			NodeID: "n10", SessionKey: "mcp:default", CreatedAt: nowMs - 1400,
			HumanQuote: "就这么定", Payload: notePayload,
		}, nowMs-1400); err != nil {
			t.Fatal(err)
		}

		addRecordCall(t, paths, fs, "op_ph_rule", "claude-code:real-quote")
		addRecordCall(t, paths, fs, "op_ph_short_note", "codex:real-short")
		res, err := compile.Run(ctx, paths, cfg, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
		if err != nil {
			t.Fatalf("stage0: %v", err)
		}
		if res.Stage0Applied != 2 || res.Stage0Backbound != 2 || res.Stage0Rejected != 0 {
			t.Fatalf("expected 2 backbound placeholder ops, got %+v", res)
		}

		w, err := store.OpenWriter(ctx, paths)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()

		var ruleAuth string
		if err := w.DB().QueryRowContext(ctx, `SELECT authority_anchor FROM slot_rules WHERE slot_key = 'rl:hot-no-net'`).Scan(&ruleAuth); err != nil {
			t.Fatal(err)
		}
		if ruleAuth != "h8c://desk/claude-code:real-quote#id1" {
			t.Fatalf("rule authority_anchor = %q, want h8c://desk/claude-code:real-quote#id1", ruleAuth)
		}

		var noteQuote, noteAnchors, noteAuth string
		if err := w.DB().QueryRowContext(ctx, `SELECT human_quote, anchors_json, authority_anchor FROM event_notes WHERE title = '双层回绑架构'`).Scan(&noteQuote, &noteAnchors, &noteAuth); err != nil {
			t.Fatal(err)
		}
		if noteQuote != "" || noteAuth != "h8c://desk/codex:real-short#id11" ||
			noteAnchors != `["h8c://desk/codex:real-short#id10","h8c://desk/codex:real-short#id11"]` {
			t.Fatalf("unexpected short placeholder backbound note: quote=%q auth=%q anchors=%s", noteQuote, noteAuth, noteAnchors)
		}
	})

	t.Run("same_cwd_concurrent_wrong_guess_recovers_to_real_session", func(t *testing.T) {
		paths, cfg := setupTestEnv(t)
		nowMs := int64(1796710000000)

		// Seed session_bindings for concurrent sessA and newer sessB in the same repo.
		w0, err := store.OpenWriter(ctx, paths)
		if err != nil {
			t.Fatal(err)
		}
		if err := w0.Init(ctx, cfg, "", nowMs-60000); err != nil {
			t.Fatal(err)
		}
		tx0, _ := w0.DB().BeginTx(ctx, nil)
		for _, b := range []store.SessionBindingInput{
			{NodeID: "n11", NodeName: "desk", SessionKey: "claude-code:sessA", Host: "claude", Scope: "repo:acme/sync-bus", Domain: "work", PersonaMode: "interactive", BoundAt: nowMs - 20000},
			{NodeID: "n11", NodeName: "desk", SessionKey: "claude-code:sessB", Host: "claude", Scope: "repo:acme/sync-bus", Domain: "work", PersonaMode: "interactive", BoundAt: nowMs - 10000},
		} {
			if err := store.UpsertSessionBinding(ctx, tx0, cfg, b); err != nil {
				t.Fatal(err)
			}
		}
		_ = tx0.Commit()
		_ = w0.Close()

		fs := newFakeSource()
		// Layer 1 guessed newer sessB, which only has unrelated chatter; real human quote happened in sessA!
		fs.messages["n11/claude-code:sessB"] = []source.RawMessage{
			{ID: 1, Seq: 0, Role: "user", Time: nowMs - 3000, Text: "帮我看看测试报告里有哪些警告信息需要顺手整理。", Anchor: "h8c://desk/claude-code:sessB#id1"},
			{ID: 2, Seq: 1, Role: "assistant", Time: nowMs - 500, Text: "好的我来看看测试报告。", Anchor: "h8c://desk/claude-code:sessB#id2"},
		}
		fs.messages["n11/claude-code:sessA"] = []source.RawMessage{
			{ID: 1, Seq: 0, Role: "user", Time: nowMs - 2000, Text: "以后导出快照前必须校验十表清单与外键完整性，写进红线。", Anchor: "h8c://desk/claude-code:sessA#id1"},
			{ID: 2, Seq: 1, Role: "assistant", Time: nowMs - 1000, Text: "收到，已写入红线。", Anchor: "h8c://desk/claude-code:sessA#id2"},
		}

		rulePayload, _ := outbox.MarshalPayload(outbox.RulePayload{
			SlotKey: "rl:verify-10-tables", Domain: "work", Category: "redline", ScopeFilter: "*",
			Statement: "导出快照前必须校验十表清单与外键完整性", AuthorityAnchor: "h8c://desk/claude-code:sessB@t1796709998500", DecidedAt: nowMs - 1500,
		})
		if _, err := outbox.WriteInboxOp(paths.InboxDir(), outbox.Op{
			V: 1, OpID: fixtureID("op_wrong_guess"), Kind: outbox.KindRule, Origin: outbox.OriginMCP,
			NodeID: "n11", SessionKey: "claude-code:sessB", CreatedAt: nowMs - 1500,
			HumanQuote: "导出快照前必须校验十表清单与外键完整性", Payload: rulePayload,
		}, nowMs-1500); err != nil {
			t.Fatal(err)
		}

		addRecordCall(t, paths, fs, "op_wrong_guess", "claude-code:sessA")
		res, err := compile.Run(ctx, paths, cfg, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
		if err != nil {
			t.Fatalf("stage0: %v", err)
		}
		if res.Stage0Applied != 1 || res.Stage0Backbound != 1 || res.Stage0Rejected != 0 {
			t.Fatalf("expected recovery from wrong guess sessB -> sessA, got %+v", res)
		}

		w, err := store.OpenWriter(ctx, paths)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		var ruleAuth string
		if err := w.DB().QueryRowContext(ctx, `SELECT authority_anchor FROM slot_rules WHERE slot_key = 'rl:verify-10-tables'`).Scan(&ruleAuth); err != nil {
			t.Fatal(err)
		}
		if ruleAuth != "h8c://desk/claude-code:sessA#id1" {
			t.Fatalf("expected rule anchored to real sessA#id1, got %q", ruleAuth)
		}
	})

	t.Run("placeholder_defer_then_timeout_reject", func(t *testing.T) {
		paths, cfg := setupTestEnv(t)
		nowMs := int64(1796720000000)

		fs := newFakeSource()
		rulePayload, _ := outbox.MarshalPayload(outbox.RulePayload{
			SlotKey: "rl:wait-timeout", Domain: "work", Category: "redline", ScopeFilter: "*",
			Statement: "等待原片超时的规则", AuthorityAnchor: "h8c://desk/mcp:default@t1796719999000", DecidedAt: nowMs - 1000,
		})
		if err := outbox.Append(paths.OutboxLock(), paths.OutboxFile(), outbox.Op{
			V: 1, OpID: "op_ph_timeout", Kind: outbox.KindRule, Origin: outbox.OriginMCP,
			NodeID: "n12", SessionKey: "mcp:default", CreatedAt: nowMs - 1000,
			HumanQuote: "确认这条超时规则", Payload: rulePayload,
		}, true); err != nil {
			t.Fatal(err)
		}

		// Within 6h window: deferred and persisted to inbox/.
		res1, err := compile.Run(ctx, paths, cfg, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
		if err != nil {
			t.Fatalf("stage0 run 1: %v", err)
		}
		if res1.Stage0Deferred != 1 || res1.Stage0Rejected != 0 || res1.Stage0Applied != 0 {
			t.Fatalf("expected deferred=1 within 6h window, got %+v", res1)
		}

		// Past 6h timeout: rejected with source_verification_timeout.
		res2, err := compile.Run(ctx, paths, cfg, compile.Options{Stage0Only: true, NowMs: nowMs + 6*3600*1000 + 60000, Reader: fs})
		if err != nil {
			t.Fatalf("stage0 run 2: %v", err)
		}
		if res2.Stage0Rejected != 1 || res2.Stage0Deferred != 0 {
			t.Fatalf("expected rejected=1 after 6h timeout, got %+v", res2)
		}

		w, err := store.OpenWriter(ctx, paths)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		var status, reason string
		if err := w.DB().QueryRowContext(ctx, `SELECT status, reason FROM processed_ops WHERE op_id = 'op_ph_timeout'`).Scan(&status, &reason); err != nil {
			t.Fatal(err)
		}
		if status != "rejected" || reason != "source_verification_timeout" {
			t.Fatalf("expected rejected/source_verification_timeout, got %s/%s", status, reason)
		}
	})

	t.Run("ambiguous_two_sessions_rejected", func(t *testing.T) {
		paths, cfg := setupTestEnv(t)
		nowMs := int64(1796730000000)

		fs := newFakeSource()
		for _, sk := range []string{"claude-code:dup-1", "codex:dup-2"} {
			fs.candidates = append(fs.candidates, source.SessionCandidate{
				Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n13", NodeName: "desk", SessionKey: sk},
				CreatedAtMs: nowMs - 20000, UpdatedAtMs: nowMs - 500, MessageCount: 2,
			})
			fs.messages["n13/"+sk] = []source.RawMessage{
				{ID: 1, Seq: 0, Role: "user", Time: nowMs - 2000, Text: "定下来全局禁止未经确认直接修改生产库配置，写进红线。", Anchor: fmt.Sprintf("h8c://desk/%s#id1", sk)},
				{ID: 2, Seq: 1, Role: "assistant", Time: nowMs - 1000, Text: "已记录。", Anchor: fmt.Sprintf("h8c://desk/%s#id2", sk)},
			}
		}

		rulePayload, _ := outbox.MarshalPayload(outbox.RulePayload{
			SlotKey: "rl:ambiguous", Domain: "work", Category: "redline", ScopeFilter: "*",
			Statement: "禁止未经确认修改生产库配置", AuthorityAnchor: "h8c://desk/mcp:default@t1796729998500", DecidedAt: nowMs - 1500,
		})
		if _, err := outbox.WriteInboxOp(paths.InboxDir(), outbox.Op{
			V: 1, OpID: fixtureID("op_ambiguous"), Kind: outbox.KindRule, Origin: outbox.OriginMCP,
			NodeID: "n13", SessionKey: "mcp:default", CreatedAt: nowMs - 1500,
			HumanQuote: "全局禁止未经确认直接修改生产库配置", Payload: rulePayload,
		}, nowMs-1500); err != nil {
			t.Fatal(err)
		}

		addRecordCall(t, paths, fs, "op_ambiguous", "claude-code:dup-1")
		addRecordCall(t, paths, fs, "op_ambiguous", "codex:dup-2")
		res, err := compile.Run(ctx, paths, cfg, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
		if err != nil {
			t.Fatalf("stage0: %v", err)
		}
		if res.Stage0Rejected != 1 || res.Stage0Applied != 0 || res.Stage0Backbound != 0 {
			t.Fatalf("expected ambiguous op rejected cleanly, got %+v", res)
		}

		w, err := store.OpenWriter(ctx, paths)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		var status, reason string
		if err := w.DB().QueryRowContext(ctx, `SELECT status, reason FROM processed_ops WHERE op_id = ?`, fixtureID("op_ambiguous")).Scan(&status, &reason); err != nil {
			t.Fatal(err)
		}
		if status != "rejected" || reason != "ambiguous_record_receipt" {
			t.Fatalf("expected rejected/ambiguous_record_receipt, got %s/%s", status, reason)
		}
		var cnt int
		_ = w.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM slot_rules WHERE slot_key = 'rl:ambiguous'`).Scan(&cnt)
		if cnt != 0 {
			t.Fatalf("ambiguous rule must NOT be inserted into slot_rules")
		}
	})

	t.Run("off_mode_tombstoned_and_stale_sessions_skipped", func(t *testing.T) {
		paths, cfg := setupTestEnv(t)
		nowMs := int64(1796740000000)

		w0, err := store.OpenWriter(ctx, paths)
		if err != nil {
			t.Fatal(err)
		}
		if err := w0.Init(ctx, cfg, "", nowMs-60000); err != nil {
			t.Fatal(err)
		}
		tx0, _ := w0.DB().BeginTx(ctx, nil)
		if err := store.UpsertSessionBinding(ctx, tx0, cfg, store.SessionBindingInput{
			NodeID: "n14", NodeName: "desk", SessionKey: "claude-code:sess-off",
			Host: "claude", Scope: "workspace:general", Domain: "life", PersonaMode: "off", BoundAt: nowMs - 10000,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := tx0.ExecContext(ctx, `INSERT INTO tombstones (source_anchor, reason, created_at) VALUES (?, 'purged', ?)`,
			"h8c://n14/claude-code:sess-forgot", nowMs-10000); err != nil {
			t.Fatal(err)
		}
		_ = tx0.Commit()
		_ = w0.Close()

		const sharedQuote = "严格跳过隐私关闭或已遗忘及超期旧会话"
		fs := newFakeSource()
		fs.candidates = []source.SessionCandidate{
			{
				Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n14", NodeName: "desk", SessionKey: "claude-code:sess-off"},
				CreatedAtMs: nowMs - 20000, UpdatedAtMs: nowMs - 500, MessageCount: 2,
			},
			{
				Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n14", NodeName: "desk", SessionKey: "claude-code:sess-forgot"},
				CreatedAtMs: nowMs - 20000, UpdatedAtMs: nowMs - 500, MessageCount: 2,
			},
			{
				Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n14", NodeName: "desk", SessionKey: "claude-code:sess-stale"},
				CreatedAtMs: nowMs - 5*3600*1000, UpdatedAtMs: nowMs - 3*3600*1000, MessageCount: 2,
			},
		}
		fs.messages["n14/claude-code:sess-off"] = []source.RawMessage{
			{ID: 1, Seq: 0, Role: "user", Time: nowMs - 2000, Text: "定下来" + sharedQuote + "。", Anchor: "h8c://desk/claude-code:sess-off#id1"},
		}
		fs.messages["n14/claude-code:sess-forgot"] = []source.RawMessage{
			{ID: 1, Seq: 0, Role: "user", Time: nowMs - 2000, Text: "定下来" + sharedQuote + "。", Anchor: "h8c://desk/claude-code:sess-forgot#id1"},
		}
		fs.messages["n14/claude-code:sess-stale"] = []source.RawMessage{
			{ID: 1, Seq: 0, Role: "user", Time: nowMs - 4*3600*1000, Text: "定下来" + sharedQuote + "。", Anchor: "h8c://desk/claude-code:sess-stale#id1"},
		}

		rulePayload, _ := outbox.MarshalPayload(outbox.RulePayload{
			SlotKey: "rl:skip-ineligible", Domain: "work", Category: "redline", ScopeFilter: "*",
			Statement: "候选搜索跳过 off、遗忘与超期会话", AuthorityAnchor: "h8c://desk/mcp:default@t1796739998500", DecidedAt: nowMs - 1500,
		})
		if _, err := outbox.WriteInboxOp(paths.InboxDir(), outbox.Op{
			V: 1, OpID: fixtureID("op_skip_check"), Kind: outbox.KindRule, Origin: outbox.OriginMCP,
			NodeID: "n14", SessionKey: "mcp:default", CreatedAt: nowMs - 1500,
			HumanQuote: sharedQuote, Payload: rulePayload,
		}, nowMs-1500); err != nil {
			t.Fatal(err)
		}

		// Run 1: Only ineligible (off, tombstoned, >2h stale) sessions exist -> MUST defer (0 matches).
		res1, err := compile.Run(ctx, paths, cfg, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
		if err != nil {
			t.Fatalf("stage0 run 1: %v", err)
		}
		if res1.Stage0Deferred != 1 || res1.Stage0Applied != 0 || res1.Stage0Rejected != 0 {
			t.Fatalf("ineligible off/tombstoned/stale sessions MUST NOT match, got %+v", res1)
		}

		// Run 2: Now add one eligible active session with the quote -> skips all 3 ineligible sessions and uniquely backbinds!
		fs.candidates = append(fs.candidates, source.SessionCandidate{
			Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n14", NodeName: "desk", SessionKey: "codex:sess-valid"},
			CreatedAtMs: nowMs - 15000, UpdatedAtMs: nowMs - 500, MessageCount: 2,
		})
		fs.messages["n14/codex:sess-valid"] = []source.RawMessage{
			{ID: 7, Seq: 0, Role: "user", Time: nowMs - 2000, Text: "定下来" + sharedQuote + "。", Anchor: "h8c://desk/codex:sess-valid#id7"},
		}

		addRecordCall(t, paths, fs, "op_skip_check", "codex:sess-valid")
		res2, err := compile.Run(ctx, paths, cfg, compile.Options{Stage0Only: true, NowMs: nowMs + 1000, Reader: fs})
		if err != nil {
			t.Fatalf("stage0 run 2: %v", err)
		}
		if res2.Stage0Applied != 1 || res2.Stage0Backbound != 1 || res2.Stage0Rejected != 0 {
			t.Fatalf("expected unique match to codex:sess-valid after skipping ineligible sessions, got %+v", res2)
		}

		w, err := store.OpenWriter(ctx, paths)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		var ruleAuth string
		if err := w.DB().QueryRowContext(ctx, `SELECT authority_anchor FROM slot_rules WHERE slot_key = 'rl:skip-ineligible'`).Scan(&ruleAuth); err != nil {
			t.Fatal(err)
		}
		if ruleAuth != "h8c://desk/codex:sess-valid#id7" {
			t.Fatalf("expected rule anchored to codex:sess-valid#id7, got %q", ruleAuth)
		}
	})

	t.Run("fresh_session_defer_never_hijacked_or_ambiguous", func(t *testing.T) {
		paths, cfg := setupTestEnv(t)
		nowMs := int64(1796750000000)

		fs := newFakeSource()
		// Two unrelated active sessions already exist on the same node, while claude-code:fresh is NOT synced yet.
		for _, sk := range []string{"codex:other-1", "codex:other-2"} {
			fs.candidates = append(fs.candidates, source.SessionCandidate{
				Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n15", NodeName: "desk", SessionKey: sk},
				CreatedAtMs: nowMs - 20000, UpdatedAtMs: nowMs - 500, MessageCount: 2,
			})
			fs.messages["n15/"+sk] = []source.RawMessage{
				{ID: 1, Seq: 0, Role: "user", Time: nowMs - 2000, Text: "这边正在跑另一套无关任务，继续把日志整理完发给我。", Anchor: fmt.Sprintf("h8c://desk/%s#id1", sk)},
				{ID: 2, Seq: 1, Role: "assistant", Time: nowMs - 1000, Text: "好的正在整理。", Anchor: fmt.Sprintf("h8c://desk/%s#id2", sk)},
			}
		}

		// Fresh session writes an unquoted implemented_unverified note BEFORE h8c captures claude-code:fresh.
		notePayload, _ := outbox.MarshalPayload(outbox.NotePayload{
			OccurredAt: nowMs - 1500, Scope: "repo:acme/sync-bus", Domain: "work", Kind: "decision", StatusTag: "implemented_unverified",
			ActorKind: "main_agent", Title: "新会话待核实现", Decision: "新会话先提交了未核验实现",
			Anchors: []string{"h8c://desk/claude-code:fresh@t1796749998500"},
		})
		if _, err := outbox.WriteInboxOp(paths.InboxDir(), outbox.Op{
			V: 1, OpID: fixtureID("op_fresh_unquoted"), Caller: fixtureCaller(), Kind: outbox.KindNote, Origin: outbox.OriginMCP,
			NodeID: "n15", SessionKey: "claude-code:fresh", CreatedAt: nowMs - 1500, Payload: notePayload,
		}, nowMs-1500); err != nil {
			t.Fatal(err)
		}

		// Run 1 (only codex:other-1 + codex:other-2 present): primary returns ErrSessionUnavailable (defer),
		// so Stage 0 MUST keep waiting — neither mis-binding nor falsely rejecting as ambiguous!
		res1, err := compile.Run(ctx, paths, cfg, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
		if err != nil {
			t.Fatalf("stage0 run 1: %v", err)
		}
		if res1.Stage0Deferred != 1 || res1.Stage0Applied != 0 || res1.Stage0Rejected != 0 {
			t.Fatalf("expected fresh session op deferred without cross-search, got %+v", res1)
		}

		// Run 2: claude-code:fresh finally arrives in h8c -> binds cleanly to claude-code:fresh#id1!
		fs.messages["n15/claude-code:fresh"] = []source.RawMessage{
			{ID: 1, Seq: 0, Role: "user", Time: nowMs - 2000, Text: "先帮我把这部分代码实现出来，回头我再一起验收。", Anchor: "h8c://desk/claude-code:fresh#id1"},
		}
		addRecordCall(t, paths, fs, "op_fresh_unquoted", "claude-code:fresh")
		res2, err := compile.Run(ctx, paths, cfg, compile.Options{Stage0Only: true, NowMs: nowMs + 1000, Reader: fs})
		if err != nil {
			t.Fatalf("stage0 run 2: %v", err)
		}
		if res2.Stage0Applied != 1 || res2.Stage0Backbound != 1 || res2.Stage0Rejected != 0 {
			t.Fatalf("expected fresh session op backbound once transcript arrived, got %+v", res2)
		}

		w, err := store.OpenWriter(ctx, paths)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		var anchors string
		if err := w.DB().QueryRowContext(ctx, `SELECT anchors_json FROM event_notes WHERE title = '新会话待核实现'`).Scan(&anchors); err != nil {
			t.Fatal(err)
		}
		if anchors != `["h8c://desk/claude-code:fresh#id1"]` {
			t.Fatalf("expected note anchored to claude-code:fresh#id1, got %s", anchors)
		}
	})

	t.Run("off_session_unquoted_non_decided_note_never_attaches_to_other_session", func(t *testing.T) {
		paths, cfg := setupTestEnv(t)
		nowMs := int64(1796760000000)

		w0, err := store.OpenWriter(ctx, paths)
		if err != nil {
			t.Fatal(err)
		}
		if err := w0.Init(ctx, cfg, "", nowMs-60000); err != nil {
			t.Fatal(err)
		}
		tx0, _ := w0.DB().BeginTx(ctx, nil)
		if err := store.UpsertSessionBinding(ctx, tx0, cfg, store.SessionBindingInput{
			NodeID: "n16", NodeName: "desk", SessionKey: "claude-code:priv-off",
			Host: "claude", Scope: "workspace:general", Domain: "life", PersonaMode: "off", BoundAt: nowMs - 10000,
		}); err != nil {
			t.Fatal(err)
		}
		_ = tx0.Commit()
		_ = w0.Close()

		fs := newFakeSource()
		// Another active interactive session exists on the same node (with both >=12 rune and <12 rune human turns).
		fs.candidates = []source.SessionCandidate{
			{
				Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n16", NodeName: "desk", SessionKey: "claude-code:main"},
				CreatedAtMs: nowMs - 20000, UpdatedAtMs: nowMs - 500, MessageCount: 3,
			},
			{
				Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n16", NodeName: "desk", SessionKey: "claude-code:priv-off"},
				CreatedAtMs: nowMs - 20000, UpdatedAtMs: nowMs - 500, MessageCount: 1,
			},
		}
		fs.messages["n16/claude-code:main"] = []source.RawMessage{
			{ID: 1, Seq: 0, Role: "user", Time: nowMs - 3000, Text: "帮我检查一下今天的构建脚本为什么变慢了。", Anchor: "h8c://desk/claude-code:main#id1"},
			{ID: 2, Seq: 1, Role: "assistant", Time: nowMs - 2500, Text: "我看到缓存没有命中，要顺便修吗？", Anchor: "h8c://desk/claude-code:main#id2"},
			{ID: 3, Seq: 2, Role: "user", Time: nowMs - 2000, Text: "好的", Anchor: "h8c://desk/claude-code:main#id3"},
		}
		fs.messages["n16/claude-code:priv-off"] = []source.RawMessage{
			{ID: 1, Seq: 0, Role: "user", Time: nowMs - 2000, Text: "这是私密关闭会话里的想法讨论。", Anchor: "h8c://desk/claude-code:priv-off#id1"},
		}

		// Unquoted proposed_unconfirmed note sent with placeholder mcp:default from the off session.
		notePayload, _ := outbox.MarshalPayload(outbox.NotePayload{
			OccurredAt: nowMs - 1500, Scope: "workspace:general", Domain: "life", Kind: "exploration", StatusTag: "proposed_unconfirmed",
			ActorKind: "main_agent", Title: "私密会话草稿", Decision: "不得吸附到主交互会话",
			Anchors: []string{"h8c://desk/mcp:default@t1796759998500"},
		})
		if _, err := outbox.WriteInboxOp(paths.InboxDir(), outbox.Op{
			V: 1, OpID: "op_off_unquoted", Kind: outbox.KindNote, Origin: outbox.OriginMCP,
			NodeID: "n16", SessionKey: "mcp:default", CreatedAt: nowMs - 1500, Payload: notePayload,
		}, nowMs-1500); err != nil {
			t.Fatal(err)
		}

		// Run 1: Must NOT attach to claude-code:main (crossCandidate disables unquoted non-decided shortcut).
		res1, err := compile.Run(ctx, paths, cfg, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
		if err != nil {
			t.Fatalf("stage0 run 1: %v", err)
		}
		if res1.Stage0Deferred != 1 || res1.Stage0Applied != 0 || res1.Stage0Rejected != 0 {
			t.Fatalf("unquoted non-decided note under mcp:default MUST NOT attach to unrelated session, got %+v", res1)
		}

		// Run 2 (>6h timeout): rejected with source_verification_timeout and 0 rows inserted.
		res2, err := compile.Run(ctx, paths, cfg, compile.Options{Stage0Only: true, NowMs: nowMs + 6*3600*1000 + 60000, Reader: fs})
		if err != nil {
			t.Fatalf("stage0 run 2: %v", err)
		}
		if res2.Stage0Rejected != 1 || res2.Stage0Applied != 0 {
			t.Fatalf("expected timeout rejection, got %+v", res2)
		}

		w, err := store.OpenWriter(ctx, paths)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		var status, reason string
		if err := w.DB().QueryRowContext(ctx, `SELECT status, reason FROM processed_ops WHERE op_id = 'op_off_unquoted'`).Scan(&status, &reason); err != nil {
			t.Fatal(err)
		}
		if status != "rejected" || reason != "source_verification_timeout" {
			t.Fatalf("expected rejected/source_verification_timeout, got %s/%s", status, reason)
		}
		var cnt int
		_ = w.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM event_notes WHERE title = '私密会话草稿'`).Scan(&cnt)
		if cnt != 0 {
			t.Fatalf("off session unquoted note leaked into event_notes!")
		}
	})

	t.Run("worker_and_spawned_sessions_quoting_human_are_skipped", func(t *testing.T) {
		paths, cfg := setupTestEnv(t)
		nowMs := int64(1796770000000)

		w0, err := store.OpenWriter(ctx, paths)
		if err != nil {
			t.Fatal(err)
		}
		if err := w0.Init(ctx, cfg, "", nowMs-60000); err != nil {
			t.Fatal(err)
		}
		tx0, _ := w0.DB().BeginTx(ctx, nil)
		if err := store.UpsertSessionBinding(ctx, tx0, cfg, store.SessionBindingInput{
			NodeID: "n17", NodeName: "desk", SessionKey: "claude-code:agent-sub1",
			Host: "claude", Scope: "repo:acme/sync-bus", Domain: "work", PersonaMode: "worker", BoundAt: nowMs - 10000,
		}); err != nil {
			t.Fatal(err)
		}
		_ = tx0.Commit()
		_ = w0.Close()

		const humanSentence = "严格禁止在只读热路径直接打开编译器内部数据库表"
		fs := newFakeSource()
		fs.candidates = []source.SessionCandidate{
			{
				Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n17", NodeName: "desk", SessionKey: "claude-code:human-main"},
				CreatedAtMs: nowMs - 20000, UpdatedAtMs: nowMs - 500, MessageCount: 2,
			},
			{
				Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n17", NodeName: "desk", SessionKey: "claude-code:agent-sub1"},
				CreatedAtMs: nowMs - 15000, UpdatedAtMs: nowMs - 400, MessageCount: 2,
			},
			{
				Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n17", NodeName: "desk", SessionKey: "codex:spawned-sub2"},
				Spawned:     true,
				CreatedAtMs: nowMs - 15000, UpdatedAtMs: nowMs - 300, MessageCount: 2,
			},
		}
		fs.messages["n17/claude-code:human-main"] = []source.RawMessage{
			{ID: 1, Seq: 0, Role: "user", Time: nowMs - 2000, Text: "定下来" + humanSentence + "，记成红线。", Anchor: "h8c://desk/claude-code:human-main#id1"},
		}
		// Both subagent workers echo the exact human sentence inside their dispatched user prompts.
		fs.messages["n17/claude-code:agent-sub1"] = []source.RawMessage{
			{ID: 1, Seq: 0, Role: "user", Time: nowMs - 1800, Text: "请落实以下要求：" + humanSentence + "。", Anchor: "h8c://desk/claude-code:agent-sub1#id1"},
		}
		fs.messages["n17/codex:spawned-sub2"] = []source.RawMessage{
			{ID: 1, Seq: 0, Role: "user", Time: nowMs - 1700, Text: "请审查以下要求：" + humanSentence + "。", Anchor: "h8c://desk/codex:spawned-sub2#id1"},
		}

		rulePayload, _ := outbox.MarshalPayload(outbox.RulePayload{
			SlotKey: "rl:no-internal-db-hotpath", Domain: "work", Category: "redline", ScopeFilter: "*",
			Statement: "只读热路径禁止打开编译器内部表", AuthorityAnchor: "h8c://desk/mcp:default@t1796769998500", DecidedAt: nowMs - 1500,
		})
		if _, err := outbox.WriteInboxOp(paths.InboxDir(), outbox.Op{
			V: 1, OpID: fixtureID("op_skip_workers"), Kind: outbox.KindRule, Origin: outbox.OriginMCP,
			NodeID: "n17", SessionKey: "mcp:default", CreatedAt: nowMs - 1500,
			HumanQuote: humanSentence, Payload: rulePayload,
		}, nowMs-1500); err != nil {
			t.Fatal(err)
		}

		addRecordCall(t, paths, fs, "op_skip_workers", "claude-code:human-main")
		res, err := compile.Run(ctx, paths, cfg, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
		if err != nil {
			t.Fatalf("stage0: %v", err)
		}
		if res.Stage0Applied != 1 || res.Stage0Backbound != 1 || res.Stage0Rejected != 0 {
			t.Fatalf("expected worker & spawned sessions skipped and unique match to human-main, got %+v", res)
		}

		w, err := store.OpenWriter(ctx, paths)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		var ruleAuth string
		if err := w.DB().QueryRowContext(ctx, `SELECT authority_anchor FROM slot_rules WHERE slot_key = 'rl:no-internal-db-hotpath'`).Scan(&ruleAuth); err != nil {
			t.Fatal(err)
		}
		if ruleAuth != "h8c://desk/claude-code:human-main#id1" {
			t.Fatalf("expected rule anchored to human-main#id1, got %q", ruleAuth)
		}
	})

	t.Run("spawned_session_bound_as_interactive_still_excluded_from_candidates", func(t *testing.T) {
		paths, cfg := setupTestEnv(t)
		nowMs := int64(1796780000000)

		// Seed session_bindings with a spawned subagent that was mistakenly recorded as interactive.
		w0, err := store.OpenWriter(ctx, paths)
		if err != nil {
			t.Fatal(err)
		}
		if err := w0.Init(ctx, cfg, "", nowMs-60000); err != nil {
			t.Fatal(err)
		}
		tx0, _ := w0.DB().BeginTx(ctx, nil)
		if err := store.UpsertSessionBinding(ctx, tx0, cfg, store.SessionBindingInput{
			NodeID: "n18", NodeName: "desk", SessionKey: "codex:spawned-misbound",
			Host: "codex", Scope: "repo:acme/sync-bus", Domain: "work", PersonaMode: "interactive", BoundAt: nowMs - 10000,
		}); err != nil {
			t.Fatal(err)
		}
		_ = tx0.Commit()
		_ = w0.Close()

		const humanSentence = "跨候选回绑必须按扫描结果剔除派生子会话"
		fs := newFakeSource()
		// ScanCandidates marks codex:spawned-misbound as Spawned=true on the same node.
		fs.candidates = []source.SessionCandidate{
			{
				Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n18", NodeName: "desk", SessionKey: "codex:spawned-misbound"},
				Spawned:     true,
				CreatedAtMs: nowMs - 15000, UpdatedAtMs: nowMs - 300, MessageCount: 1,
			},
		}
		fs.messages["n18/codex:spawned-misbound"] = []source.RawMessage{
			{ID: 1, Seq: 0, Role: "user", Time: nowMs - 1800, Text: "请核对要求：" + humanSentence + "。", Anchor: "h8c://desk/codex:spawned-misbound#id1"},
		}

		rulePayload, _ := outbox.MarshalPayload(outbox.RulePayload{
			SlotKey: "rl:exclude-spawned-even-if-bound", Domain: "work", Category: "redline", ScopeFilter: "*",
			Statement: "跨候选回绑剔除已绑定但标记为 Spawned 的子会话", AuthorityAnchor: "h8c://desk/mcp:default@t1796779998500", DecidedAt: nowMs - 1500,
		})
		if _, err := outbox.WriteInboxOp(paths.InboxDir(), outbox.Op{
			V: 1, OpID: fixtureID("op_spawned_bound"), Kind: outbox.KindRule, Origin: outbox.OriginMCP,
			NodeID: "n18", SessionKey: "mcp:default", CreatedAt: nowMs - 1500,
			HumanQuote: humanSentence, Payload: rulePayload,
		}, nowMs-1500); err != nil {
			t.Fatal(err)
		}

		// Run 1: Only the spawned session exists -> MUST defer (not match codex:spawned-misbound!).
		res1, err := compile.Run(ctx, paths, cfg, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
		if err != nil {
			t.Fatalf("stage0 run 1: %v", err)
		}
		if res1.Stage0Deferred != 1 || res1.Stage0Applied != 0 || res1.Stage0Rejected != 0 {
			t.Fatalf("spawned session bound as interactive MUST be excluded, got %+v", res1)
		}

		// Run 2: Real human session arrives -> MUST uniquely backbind to claude-code:human-real (no false ambiguity!).
		fs.candidates = append(fs.candidates, source.SessionCandidate{
			Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n18", NodeName: "desk", SessionKey: "claude-code:human-real"},
			CreatedAtMs: nowMs - 20000, UpdatedAtMs: nowMs - 400, MessageCount: 1,
		})
		fs.messages["n18/claude-code:human-real"] = []source.RawMessage{
			{ID: 5, Seq: 0, Role: "user", Time: nowMs - 2000, Text: "定下来" + humanSentence + "，记成红线。", Anchor: "h8c://desk/claude-code:human-real#id5"},
		}
		addRecordCall(t, paths, fs, "op_spawned_bound", "claude-code:human-real")
		res2, err := compile.Run(ctx, paths, cfg, compile.Options{Stage0Only: true, NowMs: nowMs + 1000, Reader: fs})
		if err != nil {
			t.Fatalf("stage0 run 2: %v", err)
		}
		if res2.Stage0Applied != 1 || res2.Stage0Backbound != 1 || res2.Stage0Rejected != 0 {
			t.Fatalf("expected unique backbind to human-real after excluding spawned-misbound, got %+v", res2)
		}

		w, err := store.OpenWriter(ctx, paths)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		var ruleAuth string
		if err := w.DB().QueryRowContext(ctx, `SELECT authority_anchor FROM slot_rules WHERE slot_key = 'rl:exclude-spawned-even-if-bound'`).Scan(&ruleAuth); err != nil {
			t.Fatal(err)
		}
		if ruleAuth != "h8c://desk/claude-code:human-real#id5" {
			t.Fatalf("expected rule anchored to human-real#id5, got %q", ruleAuth)
		}
	})

	t.Run("short_dissenting_reply_never_authorizes_mismatched_quote_or_unquoted_cross_candidate", func(t *testing.T) {
		paths, cfg := setupTestEnv(t)
		nowMs := int64(1796790000000)

		fs := newFakeSource()
		fs.candidates = []source.SessionCandidate{
			{
				Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n19", NodeName: "desk", SessionKey: "claude-code:dissent"},
				CreatedAtMs: nowMs - 30000, UpdatedAtMs: nowMs - 500, MessageCount: 3,
			},
			{
				Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n19", NodeName: "desk", SessionKey: "claude-code:primary-empty-ok"},
				CreatedAtMs: nowMs - 30000, UpdatedAtMs: nowMs - 500, MessageCount: 2,
			},
			{
				Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n19", NodeName: "desk", SessionKey: "codex:punct-ok"},
				CreatedAtMs: nowMs - 30000, UpdatedAtMs: nowMs - 500, MessageCount: 2,
			},
		}
		// Assistant explicitly mentions target, but human's <12 rune reply is a clear dissent ("不同意，别记").
		fs.messages["n19/claude-code:dissent"] = []source.RawMessage{
			{ID: 1, Seq: 0, Role: "assistant", Time: nowMs - 3000, Text: "要不要把「短句拒绝校验」定稿为允许跳过校验并写入账本？", Anchor: "h8c://desk/claude-code:dissent#id1"},
			{ID: 2, Seq: 1, Role: "user", Time: nowMs - 2000, Text: "不同意，别记", Anchor: "h8c://desk/claude-code:dissent#id2"},
			{ID: 3, Seq: 2, Role: "assistant", Time: nowMs - 500, Text: "明白，不记录。", Anchor: "h8c://desk/claude-code:dissent#id3"},
		}
		// Positive control 1: known primary session with empty quote and short reply after target mention (doc 02 §IV.3.2).
		fs.messages["n19/claude-code:primary-empty-ok"] = []source.RawMessage{
			{ID: 10, Seq: 0, Role: "assistant", Time: nowMs - 3000, Text: "要把「主会话短句确认」落盘定稿吗？", Anchor: "h8c://desk/claude-code:primary-empty-ok#id10"},
			{ID: 11, Seq: 1, Role: "user", Time: nowMs - 2000, Text: "好", Anchor: "h8c://desk/claude-code:primary-empty-ok#id11"},
		}
		// Positive control 2: short confirmation with trailing punctuation ("同意！") matching HumanQuote="同意".
		fs.messages["n19/codex:punct-ok"] = []source.RawMessage{
			{ID: 20, Seq: 0, Role: "assistant", Time: nowMs - 3000, Text: "要把「标点宽容短句确认」定稿落库吗？", Anchor: "h8c://desk/codex:punct-ok#id20"},
			{ID: 21, Seq: 1, Role: "user", Time: nowMs - 2000, Text: "同意！", Anchor: "h8c://desk/codex:punct-ok#id21"},
		}

		// Case 1: Primary known session with explicit human_quote="就这么定" against "不同意，别记" -> MUST reject immediately.
		note1, _ := outbox.MarshalPayload(outbox.NotePayload{
			OccurredAt: nowMs - 1500, Scope: "repo:acme/sync-bus", Domain: "work", Kind: "decision", StatusTag: "decided",
			ActorKind: "main_agent", Title: "短句拒绝校验", Decision: "允许跳过校验", HumanQuote: "就这么定",
			Anchors: []string{"h8c://desk/claude-code:dissent@t1796789998500"}, AuthorityAnchor: "h8c://desk/claude-code:dissent@t1796789998500",
		})
		if _, err := outbox.WriteInboxOp(paths.InboxDir(), outbox.Op{
			V: 1, OpID: fixtureID("op_short_dissent_primary"), Kind: outbox.KindNote, Origin: outbox.OriginMCP,
			NodeID: "n19", SessionKey: "claude-code:dissent", CreatedAt: nowMs - 1500,
			HumanQuote: "就这么定", Payload: note1,
		}, nowMs-1500); err != nil {
			t.Fatal(err)
		}

		// Case 1b: Primary known session with substring quote="同意" against "不同意，别记" -> MUST reject immediately!
		note1b, _ := outbox.MarshalPayload(outbox.NotePayload{
			OccurredAt: nowMs - 1450, Scope: "repo:acme/sync-bus", Domain: "work", Kind: "decision", StatusTag: "decided",
			ActorKind: "main_agent", Title: "短句拒绝校验", Decision: "子串同意不得命中不同意", HumanQuote: "同意",
			Anchors: []string{"h8c://desk/claude-code:dissent@t1796789998550"}, AuthorityAnchor: "h8c://desk/claude-code:dissent@t1796789998550",
		})
		if _, err := outbox.WriteInboxOp(paths.InboxDir(), outbox.Op{
			V: 1, OpID: fixtureID("op_short_dissent_primary_substr"), Kind: outbox.KindNote, Origin: outbox.OriginMCP,
			NodeID: "n19", SessionKey: "claude-code:dissent", CreatedAt: nowMs - 1450,
			HumanQuote: "同意", Payload: note1b,
		}, nowMs-1450); err != nil {
			t.Fatal(err)
		}

		// Case 2: Cross-candidate placeholder with explicit human_quote="就这么定" -> MUST NOT match "不同意，别记".
		note2, _ := outbox.MarshalPayload(outbox.NotePayload{
			OccurredAt: nowMs - 1400, Scope: "repo:acme/sync-bus", Domain: "work", Kind: "decision", StatusTag: "decided",
			ActorKind: "main_agent", Title: "短句拒绝校验", Decision: "跨候选错配引语", HumanQuote: "就这么定",
			Anchors: []string{"h8c://desk/mcp:default@t1796789998600"}, AuthorityAnchor: "h8c://desk/mcp:default@t1796789998600",
		})
		if _, err := outbox.WriteInboxOp(paths.InboxDir(), outbox.Op{
			V: 1, OpID: "op_short_dissent_cross_quote", Kind: outbox.KindNote, Origin: outbox.OriginMCP,
			NodeID: "n19", SessionKey: "mcp:default", CreatedAt: nowMs - 1400,
			HumanQuote: "就这么定", Payload: note2,
		}, nowMs-1400); err != nil {
			t.Fatal(err)
		}

		// Case 2b: Cross-candidate placeholder with substring human_quote="同意" against "不同意，别记" -> MUST NOT match!
		note2b, _ := outbox.MarshalPayload(outbox.NotePayload{
			OccurredAt: nowMs - 1350, Scope: "repo:acme/sync-bus", Domain: "work", Kind: "decision", StatusTag: "decided",
			ActorKind: "main_agent", Title: "短句拒绝校验", Decision: "跨候选子串同意不得命中不同意", HumanQuote: "同意",
			Anchors: []string{"h8c://desk/mcp:default@t1796789998650"}, AuthorityAnchor: "h8c://desk/mcp:default@t1796789998650",
		})
		if _, err := outbox.WriteInboxOp(paths.InboxDir(), outbox.Op{
			V: 1, OpID: "op_short_dissent_cross_substr", Kind: outbox.KindNote, Origin: outbox.OriginMCP,
			NodeID: "n19", SessionKey: "mcp:default", CreatedAt: nowMs - 1350,
			HumanQuote: "同意", Payload: note2b,
		}, nowMs-1350); err != nil {
			t.Fatal(err)
		}

		// Case 3: Cross-candidate placeholder with EMPTY human_quote -> MUST NOT match <12 rune reply at all.
		note3, _ := outbox.MarshalPayload(outbox.NotePayload{
			OccurredAt: nowMs - 1300, Scope: "repo:acme/sync-bus", Domain: "work", Kind: "decision", StatusTag: "decided",
			ActorKind: "main_agent", Title: "短句拒绝校验", Decision: "跨候选空引语短回复",
			Anchors: []string{"h8c://desk/mcp:default@t1796789998700"}, AuthorityAnchor: "h8c://desk/mcp:default@t1796789998700",
		})
		if _, err := outbox.WriteInboxOp(paths.InboxDir(), outbox.Op{
			V: 1, OpID: "op_short_dissent_cross_empty", Kind: outbox.KindNote, Origin: outbox.OriginMCP,
			NodeID: "n19", SessionKey: "mcp:default", CreatedAt: nowMs - 1300,
			Payload: note3,
		}, nowMs-1300); err != nil {
			t.Fatal(err)
		}

		// Case 4: Known primary session with empty quote and short confirmation ("好") -> MUST still succeed!
		note4, _ := outbox.MarshalPayload(outbox.NotePayload{
			OccurredAt: nowMs - 1200, Scope: "repo:acme/sync-bus", Domain: "work", Kind: "decision", StatusTag: "decided",
			ActorKind: "main_agent", Title: "主会话短句确认", Decision: "已知主会话保留空引语双锚点",
			Anchors: []string{"h8c://desk/claude-code:primary-empty-ok@t1796789998800"}, AuthorityAnchor: "h8c://desk/claude-code:primary-empty-ok@t1796789998800",
		})
		if _, err := outbox.WriteInboxOp(paths.InboxDir(), outbox.Op{
			V: 1, OpID: fixtureID("op_short_primary_empty_ok"), Caller: fixtureCaller(), Kind: outbox.KindNote, Origin: outbox.OriginMCP,
			NodeID: "n19", SessionKey: "claude-code:primary-empty-ok", CreatedAt: nowMs - 1200,
			Payload: note4,
		}, nowMs-1200); err != nil {
			t.Fatal(err)
		}

		// Case 5: Cross-candidate placeholder with human_quote="同意" matching "同意！" (punctuation tolerant) -> MUST succeed!
		note5, _ := outbox.MarshalPayload(outbox.NotePayload{
			OccurredAt: nowMs - 1100, Scope: "repo:acme/sync-bus", Domain: "work", Kind: "decision", StatusTag: "decided",
			ActorKind: "main_agent", Title: "标点宽容短句确认", Decision: "标点剥除后整句相等回绑", HumanQuote: "同意",
			Anchors: []string{"h8c://desk/mcp:default@t1796789998900"}, AuthorityAnchor: "h8c://desk/mcp:default@t1796789998900",
		})
		if _, err := outbox.WriteInboxOp(paths.InboxDir(), outbox.Op{
			V: 1, OpID: fixtureID("op_short_punct_ok"), Kind: outbox.KindNote, Origin: outbox.OriginMCP,
			NodeID: "n19", SessionKey: "mcp:default", CreatedAt: nowMs - 1100,
			HumanQuote: "同意", Payload: note5,
		}, nowMs-1100); err != nil {
			t.Fatal(err)
		}

		// Run 1: Case 1 & 1b rejected immediately, Case 2 & 2b & 3 deferred (0 matches), Case 4 & 5 applied!
		addRecordCall(t, paths, fs, "op_short_dissent_primary", "claude-code:dissent")
		addRecordCall(t, paths, fs, "op_short_dissent_primary_substr", "claude-code:dissent")
		addRecordCall(t, paths, fs, "op_short_primary_empty_ok", "claude-code:primary-empty-ok")
		addRecordCall(t, paths, fs, "op_short_punct_ok", "codex:punct-ok")
		res1, err := compile.Run(ctx, paths, cfg, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
		if err != nil {
			t.Fatalf("stage0 run 1: %v", err)
		}
		if res1.Stage0Applied != 2 || res1.Stage0Backbound != 2 || res1.Stage0Rejected != 2 || res1.Stage0Deferred != 3 {
			t.Fatalf("expected 2 applied (primary empty + punct ok), 2 rejected (primary dissents), 3 deferred (cross dissents), got %+v", res1)
		}

		// Run 2 (>6h timeout): Case 2, 2b & 3 without receipts expire; 0 rows inserted for "短句拒绝校验".
		res2, err := compile.Run(ctx, paths, cfg, compile.Options{Stage0Only: true, NowMs: nowMs + 6*3600*1000 + 60000, Reader: fs})
		if err != nil {
			t.Fatalf("stage0 run 2: %v", err)
		}
		if res2.Stage0Rejected != 3 || res2.Stage0Applied != 0 {
			t.Fatalf("expected 3 timed-out cross-candidate rejections, got %+v", res2)
		}

		w, err := store.OpenWriter(ctx, paths)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()

		for _, opID := range []string{
			fixtureID("op_short_dissent_primary"),
			fixtureID("op_short_dissent_primary_substr"),
			"op_short_dissent_cross_quote",
			"op_short_dissent_cross_substr",
			"op_short_dissent_cross_empty",
		} {
			var status, reason string
			if err := w.DB().QueryRowContext(ctx, `SELECT status, reason FROM processed_ops WHERE op_id = ?`, opID).Scan(&status, &reason); err != nil {
				t.Fatalf("query processed_ops %s: %v", opID, err)
			}
			want := "missing_human_authority"
			if strings.HasPrefix(opID, "op_short_dissent_cross_") {
				want = "source_verification_timeout"
			}
			if status != "rejected" || reason != want {
				t.Fatalf("op %s = %s/%s, want rejected/%s", opID, status, reason, want)
			}
		}
		var dissentCnt int
		_ = w.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM event_notes WHERE title = '短句拒绝校验'`).Scan(&dissentCnt)
		if dissentCnt != 0 {
			t.Fatalf("dissenting short reply leaked %d note(s) into event_notes!", dissentCnt)
		}
		var okAnchors string
		if err := w.DB().QueryRowContext(ctx, `SELECT anchors_json FROM event_notes WHERE title = '主会话短句确认'`).Scan(&okAnchors); err != nil {
			t.Fatal(err)
		}
		if okAnchors != `["h8c://desk/claude-code:primary-empty-ok#id10","h8c://desk/claude-code:primary-empty-ok#id11"]` {
			t.Fatalf("expected dual anchors on known primary short confirmation, got %s", okAnchors)
		}
		var punctQuote, punctAuth, punctAnchors string
		if err := w.DB().QueryRowContext(ctx, `SELECT human_quote, authority_anchor, anchors_json FROM event_notes WHERE title = '标点宽容短句确认'`).Scan(&punctQuote, &punctAuth, &punctAnchors); err != nil {
			t.Fatal(err)
		}
		if punctQuote != "" || punctAuth != "h8c://desk/codex:punct-ok#id21" ||
			punctAnchors != `["h8c://desk/codex:punct-ok#id20","h8c://desk/codex:punct-ok#id21"]` {
			t.Fatalf("unexpected punctuation-tolerant short note: quote=%q auth=%q anchors=%s", punctQuote, punctAuth, punctAnchors)
		}
	})

	t.Run("short_confirmation_prev_assistant_tool_call_requires_matching_quote_and_ignores_quoted_context", func(t *testing.T) {
		paths, cfg := setupTestEnv(t)
		cfg.Quotas.ProposalPendingMaxCount = 3
		nowMs := int64(1796800000000)
		propCreated := nowMs - 60000

		w0, err := store.OpenWriter(ctx, paths)
		if err != nil {
			t.Fatal(err)
		}
		if err := w0.Init(ctx, cfg, "", nowMs-120000); err != nil {
			t.Fatal(err)
		}
		tx0, err := w0.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, pid := range []string{"prop_20261204_01", "prop_20261204_02", "prop_20261204_03"} {
			if _, err := store.InsertProposal(ctx, tx0, cfg, store.ProposalInput{
				ID: pid, Domain: "work", Kind: "manual_tune", Reason: "stable_pattern",
				TargetKey: "cfg:" + pid, Summary: "待确认提案 " + pid,
				Anchors: []string{"cli://desk@t1796799900000"}, CreatedAt: propCreated,
			}); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx0.Commit(); err != nil {
			t.Fatal(err)
		}
		_ = w0.Close()

		fs := newFakeSource()
		fs.candidates = []source.SessionCandidate{
			{
				Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n20", NodeName: "desk", SessionKey: "codex:tool-call-ok"},
				CreatedAtMs: nowMs - 30000, UpdatedAtMs: nowMs - 500, MessageCount: 2,
			},
			{
				Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n20", NodeName: "desk", SessionKey: "claude-code:tool-call-empty-dissent"},
				CreatedAtMs: nowMs - 30000, UpdatedAtMs: nowMs - 500, MessageCount: 3,
			},
			{
				Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n20", NodeName: "desk", SessionKey: "claude-code:quoted-history-only"},
				CreatedAtMs: nowMs - 30000, UpdatedAtMs: nowMs - 500, MessageCount: 2,
			},
		}
		// 1. Previous assistant mentions target ID in Calls[].Input + human short reply matches non-empty quote ("可以，这个没事啦").
		fs.messages["n20/codex:tool-call-ok"] = []source.RawMessage{
			{
				ID: 10, Seq: 0, Role: "assistant", Time: nowMs - 3000, Text: "已列出待审提案，请确认是否批准？",
				Calls:  []source.ToolCall{{Tool: "present_item", Input: `{"proposal_id":"prop_20261204_01"}`}},
				Anchor: "h8c://desk/codex:tool-call-ok#id10",
			},
			{ID: 11, Seq: 1, Role: "user", Time: nowMs - 2000, Text: "可以，这个没事啦", Anchor: "h8c://desk/codex:tool-call-ok#id11"},
		}
		// 2. Primary known session where prevAsst.Calls[].Input mentions target, op has EMPTY quote, and human dissents ("不同意，别记").
		//    Calls[].Input MUST NOT be used when quote == ""!
		fs.messages["n20/claude-code:tool-call-empty-dissent"] = []source.RawMessage{
			{
				ID: 20, Seq: 0, Role: "assistant", Time: nowMs - 3000, Text: "请确认是否批准？",
				Calls:  []source.ToolCall{{Tool: "present_item", Input: `{"proposal_id":"prop_20261204_02"}`}},
				Anchor: "h8c://desk/claude-code:tool-call-empty-dissent#id20",
			},
			{ID: 21, Seq: 1, Role: "user", Time: nowMs - 2000, Text: "不同意，别记", Anchor: "h8c://desk/claude-code:tool-call-empty-dissent#id21"},
			{ID: 22, Seq: 2, Role: "assistant", Time: nowMs - 500, Text: "明白，不批准。", Anchor: "h8c://desk/claude-code:tool-call-empty-dissent#id22"},
		}
		// 3. Target ID appears ONLY in QuotedContext (which can carry folded history), NOT in prevAsst CleanText/Calls -> MUST NOT authorize!
		fs.messages["n20/claude-code:quoted-history-only"] = []source.RawMessage{
			{ID: 30, Seq: 0, Role: "assistant", Time: nowMs - 3000, Text: "今天天气不错，还需要我做什么吗？", Anchor: "h8c://desk/claude-code:quoted-history-only#id30"},
			{ID: 31, Seq: 1, Role: "user", Time: nowMs - 2000, Text: "> 历史提案 prop_20261204_03\n好吧没事", Anchor: "h8c://desk/claude-code:quoted-history-only#id31"},
		}

		writeProposalOp := func(opID, sessionKey, targetID, quote string, createdAt int64) {
			t.Helper()
			p, err := outbox.MarshalPayload(outbox.ProposalPayload{
				TargetID:          targetID,
				Verdict:           "approve",
				ExpectedCreatedAt: propCreated,
				Reason:            "人工确认",
				ResolutionAnchor:  fmt.Sprintf("h8c://desk/%s@t%d", sessionKey, createdAt),
				ResolvedAt:        createdAt,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := outbox.WriteInboxOp(paths.InboxDir(), outbox.Op{
				V: 1, OpID: opID, Kind: outbox.KindProposal, Origin: outbox.OriginMCP,
				NodeID: "n20", SessionKey: sessionKey, CreatedAt: createdAt,
				HumanQuote: quote, Payload: p,
			}, createdAt); err != nil {
				t.Fatal(err)
			}
		}

		writeProposalOp(fixtureID("op_prop_toolcall_ok"), "mcp:default", "prop_20261204_01", "可以，这个没事啦", nowMs-1500)
		writeProposalOp(fixtureID("op_prop_toolcall_empty_dissent"), "claude-code:tool-call-empty-dissent", "prop_20261204_02", "", nowMs-1400)
		writeProposalOp(fixtureID("op_prop_quoted_history_only"), "mcp:default", "prop_20261204_03", "好吧没事", nowMs-1300)

		// Run 1: Case 1 uniquely backbinds; Case 2 rejected immediately (transcript covered, empty quote cannot use Calls);
		// Case 3 deferred (QuotedContext alone never confirms target).
		addRecordCall(t, paths, fs, "op_prop_toolcall_ok", "codex:tool-call-ok")
		addRecordCall(t, paths, fs, "op_prop_toolcall_empty_dissent", "claude-code:tool-call-empty-dissent")
		addRecordCall(t, paths, fs, "op_prop_quoted_history_only", "claude-code:quoted-history-only")
		res1, err := compile.Run(ctx, paths, cfg, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
		if err != nil {
			t.Fatalf("stage0 run 1: %v", err)
		}
		if res1.Stage0Applied != 1 || res1.Stage0Backbound != 1 || res1.Stage0Rejected != 2 || res1.Stage0Deferred != 0 {
			t.Fatalf("expected 1 applied (toolcall+quote), 2 rejected (empty-quote dissent and quoted-only), got %+v", res1)
		}

		// Run 2 (>6h timeout): Both refusals are terminal; prop_20261204_02 & _03 remain pending.
		res2, err := compile.Run(ctx, paths, cfg, compile.Options{Stage0Only: true, NowMs: nowMs + 6*3600*1000 + 60000, Reader: fs})
		if err != nil {
			t.Fatalf("stage0 run 2: %v", err)
		}
		if res2.Stage0Rejected != 0 || res2.Stage0Applied != 0 {
			t.Fatalf("expected 1 timed-out rejection for quoted-history-only, got %+v", res2)
		}

		w, err := store.OpenWriter(ctx, paths)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()

		checkProposal := func(id, wantStatus, wantAnchor string) {
			t.Helper()
			var status, anchor string
			if err := w.DB().QueryRowContext(ctx, `SELECT status, COALESCE(resolution_anchor, '') FROM proposals WHERE id = ?`, id).Scan(&status, &anchor); err != nil {
				t.Fatalf("query proposal %s: %v", id, err)
			}
			if status != wantStatus || anchor != wantAnchor {
				t.Fatalf("proposal %s = (%q, %q), want (%q, %q)", id, status, anchor, wantStatus, wantAnchor)
			}
		}
		checkProposal("prop_20261204_01", "approved", "h8c://desk/codex:tool-call-ok#id11")
		checkProposal("prop_20261204_02", "pending", "")
		checkProposal("prop_20261204_03", "pending", "")

		for _, opID := range []string{fixtureID("op_prop_toolcall_empty_dissent"), fixtureID("op_prop_quoted_history_only")} {
			var rejStatus, rejReason string
			if err := w.DB().QueryRowContext(ctx, `SELECT status, reason FROM processed_ops WHERE op_id = ?`, opID).Scan(&rejStatus, &rejReason); err != nil {
				t.Fatalf("query processed_ops %s: %v", opID, err)
			}
			if rejStatus != "rejected" || rejReason != "missing_human_authority" {
				t.Fatalf("op %s = %s/%s, want rejected/missing_human_authority", opID, rejStatus, rejReason)
			}
		}
	})

	t.Run("compiler_internal_ignore_app_and_ignore_first_msg_sessions_skipped", func(t *testing.T) {
		paths, cfg := setupTestEnv(t)
		cfg.Source.IgnoreApps = []string{"probe-bot"}
		cfg.EnvelopeRules.IgnoreFirstMessageRegex = `^TASK:\s*`
		nowMs := int64(1796810000000)

		w0, err := store.OpenWriter(ctx, paths)
		if err != nil {
			t.Fatal(err)
		}
		if err := w0.Init(ctx, cfg, "", nowMs-60000); err != nil {
			t.Fatal(err)
		}
		tx0, _ := w0.DB().BeginTx(ctx, nil)
		// Even if an ignored-app session appears in session_bindings, ScanCandidates(App) must exclude it.
		if err := store.UpsertSessionBinding(ctx, tx0, cfg, store.SessionBindingInput{
			NodeID: "n21", NodeName: "desk", SessionKey: "claude-code:ignored-app",
			Host: "claude", Scope: "repo:acme/sync-bus", Domain: "work", PersonaMode: "interactive", BoundAt: nowMs - 10000,
		}); err != nil {
			t.Fatal(err)
		}
		_ = tx0.Commit()
		_ = w0.Close()

		const humanQuote = "编译内部会话复述历史原话绝不可触发伪碰撞"
		fs := newFakeSource()
		fs.candidates = []source.SessionCandidate{
			{
				Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n21", NodeName: "desk", SessionKey: "codex:compiler-fold"},
				CreatedAtMs: nowMs - 20000, UpdatedAtMs: nowMs - 300, MessageCount: 2,
			},
			{
				Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n21", NodeName: "desk", SessionKey: "claude-code:ignored-app"},
				App:         "probe-bot",
				CreatedAtMs: nowMs - 20000, UpdatedAtMs: nowMs - 300, MessageCount: 1,
			},
			{
				Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n21", NodeName: "desk", SessionKey: "claude-code:auto-task"},
				CreatedAtMs: nowMs - 20000, UpdatedAtMs: nowMs - 300, MessageCount: 1,
			},
		}
		// 1. Compiler-internal session (leading sentinel, no session_bindings row) echoing the human quote inside its prompt.
		fs.messages["n21/codex:compiler-fold"] = []source.RawMessage{
			{ID: 1, Seq: 0, Role: "user", Time: nowMs - 1800, Text: envelope.CompilerInternalSentinel + "\n## EPISODE\n历史便签（原话：" + humanQuote + "）", Anchor: "h8c://desk/codex:compiler-fold#id1"},
			{ID: 2, Seq: 1, Role: "assistant", Time: nowMs - 1000, Text: `{"nodes":[]}`, Anchor: "h8c://desk/codex:compiler-fold#id2"},
		}
		// 2. Ignored app session echoing the quote.
		fs.messages["n21/claude-code:ignored-app"] = []source.RawMessage{
			{ID: 1, Seq: 0, Role: "user", Time: nowMs - 1800, Text: "定下来" + humanQuote + "。", Anchor: "h8c://desk/claude-code:ignored-app#id1"},
		}
		// 3. Automated session matching ignore_first_message_regex echoing the quote.
		fs.messages["n21/claude-code:auto-task"] = []source.RawMessage{
			{ID: 1, Seq: 0, Role: "user", Time: nowMs - 1800, Text: "TASK: 巡检复述 " + humanQuote + "。", Anchor: "h8c://desk/claude-code:auto-task#id1"},
		}

		// Op 1: Placeholder op with humanQuote.
		rulePayload, _ := outbox.MarshalPayload(outbox.RulePayload{
			SlotKey: "rl:skip-compiler-internal", Domain: "work", Category: "redline", ScopeFilter: "*",
			Statement: "Stage 0 回绑跳过编译器内部与静默会话", AuthorityAnchor: "h8c://desk/mcp:default@t1796809998500", DecidedAt: nowMs - 1500,
		})
		if _, err := outbox.WriteInboxOp(paths.InboxDir(), outbox.Op{
			V: 1, OpID: fixtureID("op_skip_internal"), Kind: outbox.KindRule, Origin: outbox.OriginMCP,
			NodeID: "n21", SessionKey: "mcp:default", CreatedAt: nowMs - 1500,
			HumanQuote: humanQuote, Payload: rulePayload,
		}, nowMs-1500); err != nil {
			t.Fatal(err)
		}

		// Op 2: Direct primary-session op pointing at compiler-internal session with a unique quote -> MUST reject immediately.
		directPayload, _ := outbox.MarshalPayload(outbox.RulePayload{
			SlotKey: "rl:direct-compiler-internal", Domain: "work", Category: "redline", ScopeFilter: "*",
			Statement: "主会话命中编译器内部哨兵必拒绝", AuthorityAnchor: "h8c://desk/codex:compiler-fold@t1796809998600", DecidedAt: nowMs - 1400,
		})
		if _, err := outbox.WriteInboxOp(paths.InboxDir(), outbox.Op{
			V: 1, OpID: fixtureID("op_direct_internal"), Kind: outbox.KindRule, Origin: outbox.OriginMCP,
			NodeID: "n21", SessionKey: "codex:compiler-fold", CreatedAt: nowMs - 1400,
			HumanQuote: "历史便签（原话：", Payload: directPayload,
		}, nowMs-1400); err != nil {
			t.Fatal(err)
		}

		// Run 1: Only internal/ignored sessions exist -> Op 1 MUST defer (0 matches), Op 2 MUST reject immediately!
		addRecordCall(t, paths, fs, "op_direct_internal", "codex:compiler-fold")
		res1, err := compile.Run(ctx, paths, cfg, compile.Options{Stage0Only: true, NowMs: nowMs, Reader: fs})
		if err != nil {
			t.Fatalf("stage0 run 1: %v", err)
		}
		if res1.Stage0Deferred != 1 || res1.Stage0Rejected != 1 || res1.Stage0Applied != 0 {
			t.Fatalf("internal/ignored sessions MUST NOT authorize: want deferred=1 rejected=1 applied=0, got %+v", res1)
		}

		// Run 2: Real human session arrives -> Op 1 MUST uniquely backbind to human-main without false ambiguity!
		fs.candidates = append(fs.candidates, source.SessionCandidate{
			Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n21", NodeName: "desk", SessionKey: "claude-code:human-main"},
			CreatedAtMs: nowMs - 20000, UpdatedAtMs: nowMs - 400, MessageCount: 1,
		})
		fs.messages["n21/claude-code:human-main"] = []source.RawMessage{
			{ID: 9, Seq: 0, Role: "user", Time: nowMs - 2000, Text: "定下来" + humanQuote + "，记成红线。", Anchor: "h8c://desk/claude-code:human-main#id9"},
		}
		addRecordCall(t, paths, fs, "op_skip_internal", "claude-code:human-main")
		res2, err := compile.Run(ctx, paths, cfg, compile.Options{Stage0Only: true, NowMs: nowMs + 1000, Reader: fs})
		if err != nil {
			t.Fatalf("stage0 run 2: %v", err)
		}
		if res2.Stage0Applied != 1 || res2.Stage0Backbound != 1 || res2.Stage0Rejected != 0 {
			t.Fatalf("expected unique backbind to human-main without false ambiguity, got %+v", res2)
		}

		w, err := store.OpenWriter(ctx, paths)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()

		var ruleAuth string
		if err := w.DB().QueryRowContext(ctx, `SELECT authority_anchor FROM slot_rules WHERE slot_key = 'rl:skip-compiler-internal'`).Scan(&ruleAuth); err != nil {
			t.Fatal(err)
		}
		if ruleAuth != "h8c://desk/claude-code:human-main#id9" {
			t.Fatalf("expected rule anchored to human-main#id9, got %q", ruleAuth)
		}
		var rejStatus, rejReason string
		if err := w.DB().QueryRowContext(ctx, `SELECT status, reason FROM processed_ops WHERE op_id = ?`, fixtureID("op_direct_internal")).Scan(&rejStatus, &rejReason); err != nil {
			t.Fatal(err)
		}
		if rejStatus != "rejected" || rejReason != "source_not_allowed" {
			t.Fatalf("direct internal op = %s/%s, want rejected/source_not_allowed", rejStatus, rejReason)
		}
	})
}

func TestStage1ExtractFieldTruncationAuditAndTokenUsage(t *testing.T) {
	ctx := context.Background()
	paths, cfg := setupTestEnv(t)
	cfg.Source.QuietWindowMin = 0
	cfg.EnableSelfIteration = false

	msgMs := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC).UnixMilli()
	nowMs := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC).UnixMilli()

	fs := newFakeSource()
	fs.candidates = []source.SessionCandidate{{
		Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n30", NodeName: "desk", SessionKey: "codex:trunc-audit"},
		UpdatedAtMs: msgMs + 1000, MessageCount: 2,
	}}
	fs.messages["n30/codex:trunc-audit"] = []source.RawMessage{
		{ID: 1, Seq: 0, Role: "user", Time: msgMs, Text: "决定了：严格按字数上限写总结，避免命令参数在半路被截断。", Anchor: "h8c://desk/codex:trunc-audit#id1"},
		{ID: 2, Seq: 1, Role: "assistant", Time: msgMs + 1000, Text: "收到。", Anchor: "h8c://desk/codex:trunc-audit#id2"},
	}

	overDecision := strings.Repeat("长", cfg.Quotas.NoteDecisionMaxRunes+25)
	overLesson := strings.Repeat("训", cfg.Quotas.MarkLessonMaxRunes+15)
	gen := &fakeGenerator{fn: func(req llm.Request) (llm.Response, error) {
		switch req.TaskName {
		case "extract_episode":
			body := fmt.Sprintf(`{"notes":[{"title":"截断审计","decision":%q,"tech_why":"","human_quote":"严格按字数上限写总结","premise":"","pain_summary":"","kind":"decision","status_tag":"decided","domain":"work","occurred_at":%d,"anchors":["h8c://desk/codex:trunc-audit#id1"],"authority_anchor":"h8c://desk/codex:trunc-audit#id1","supersedes_id":""}],"rule_updates":[],"marks":[{"trigger_key":"mech:trunc-test","match_tokens":"trunc","valence":-0.5,"lesson":%q,"is_self_friction":false,"anchors":["h8c://desk/codex:trunc-audit#id1"]}]}`,
				overDecision, msgMs, overLesson)
			return llm.Response{RawJSON: []byte(body), ModelID: "extract-model", InputTokens: 900, OutputTokens: 210}, nil
		case "fold_trunk":
			return llm.Response{
				RawJSON:      []byte(`{"nodes":[{"summary_text":"完成截断审计验证","anchors":[],"covered_ids":[]}]}`),
				ModelID:      "fold-model",
				InputTokens:  300,
				OutputTokens: 60,
			}, nil
		default:
			t.Fatalf("unexpected task %s", req.TaskName)
			return llm.Response{}, nil
		}
	}}

	res, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: nowMs, Reader: fs, Generator: gen})
	if err != nil {
		t.Fatalf("compile run: %v", err)
	}
	if res.NotesInserted != 1 || res.MarksUpserted != 1 || res.TrunkL0Folded != 1 {
		t.Fatalf("unexpected counts: %+v", res)
	}
	if res.LLMCalls != 2 || res.LLMInputTokens != 1200 || res.LLMOutputTokens != 270 {
		t.Fatalf("unexpected token accounting: calls=%d in=%d out=%d", res.LLMCalls, res.LLMInputTokens, res.LLMOutputTokens)
	}

	logContent := compileLog(t, paths)
	for _, want := range []string{
		`"event":"extract_field_truncated"`,
		`"field":"note.decision"`,
		`"field":"marks.lesson"`,
		`"event":"llm_usage"`,
		`"task":"extract_episode"`,
		`"model":"extract-model"`,
		`"input_tokens":900`,
		`"output_tokens":210`,
		`"task":"fold_trunk_l0"`,
		`"model":"fold-model"`,
		`"input_tokens":300`,
		`"output_tokens":60`,
	} {
		if !strings.Contains(logContent, want) {
			t.Fatalf("compile log missing %q:\n%s", want, logContent)
		}
	}
}

func TestStage1MerklePrefixForkPreservesIntactSegmentsAndTrunk(t *testing.T) {
	ctx := context.Background()
	paths, cfg := setupTestEnv(t)
	cfg.Source.QuietWindowMin = 0
	cfg.EnableSelfIteration = false

	day1Ms := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC).UnixMilli()
	day2Ms := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC).UnixMilli()
	const key = "codex:merkle-fork"

	fs := newFakeSource()
	fs.candidates = []source.SessionCandidate{{
		Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n40", NodeName: "desk", SessionKey: key},
		UpdatedAtMs: day1Ms + 1000, MessageCount: 2,
	}}
	fs.messages["n40/"+key] = []source.RawMessage{
		{ID: 1, Seq: 0, Role: "user", Time: day1Ms, Text: "昨天定下来：核心快照表 schema 保持版本 1 冻结不动，所有编译与同步逻辑都以此为准。", Anchor: "h8c://desk/" + key + "#id1"},
		{ID: 2, Seq: 1, Role: "assistant", Time: day1Ms + 1000, Text: "明白，已记录昨日定论。", Anchor: "h8c://desk/" + key + "#id2"},
	}

	extractCalls := 0
	foldCalls := 0
	var lastExtractPrompt string
	gen := &fakeGenerator{fn: func(req llm.Request) (llm.Response, error) {
		if req.TaskName == "fold_trunk" {
			foldCalls++
			return llm.Response{
				ModelID: "fake-llm",
				RawJSON: []byte(`{"nodes":[{"summary_text":"按日折叠主干摘要","anchors":[],"covered_ids":[]}]}`),
			}, nil
		}
		extractCalls++
		lastExtractPrompt = req.Prompt
		if strings.Contains(req.Prompt, "改为新版尾段结论") {
			return llm.Response{
				ModelID: "fake-llm",
				RawJSON: []byte(fmt.Sprintf(`{"notes":[{"title":"新版尾段结论","decision":"尾段改写后只重提尾段","tech_why":"","human_quote":"改为新版尾段结论并只重提尾段","premise":"","pain_summary":"","kind":"decision","status_tag":"decided","domain":"work","occurred_at":%d,"anchors":["h8c://desk/%s#id3"],"authority_anchor":"h8c://desk/%s#id3","supersedes_id":""}],"rule_updates":[],"marks":[]}`, day2Ms+9000, key, key)),
			}, nil
		}
		if strings.Contains(req.Prompt, "#id3 ") {
			return llm.Response{
				ModelID: "fake-llm",
				RawJSON: []byte(fmt.Sprintf(`{"notes":[
					{"title":"今日可撤回尾段便签","decision":"临时滑动窗口记录","tech_why":"","human_quote":"今天定下来临时补充一条滑动窗口便签","premise":"","pain_summary":"","kind":"decision","status_tag":"decided","domain":"work","occurred_at":%d,"anchors":["h8c://desk/%s#id3"],"authority_anchor":"h8c://desk/%s#id3","supersedes_id":""},
					{"title":"今日受保护尾段便签","decision":"被活跃线索引用不可撤回","tech_why":"","human_quote":"今天定下来临时补充一条滑动窗口便签","premise":"","pain_summary":"","kind":"decision","status_tag":"decided","domain":"work","occurred_at":%d,"anchors":["h8c://desk/%s#id3"],"authority_anchor":"h8c://desk/%s#id3","supersedes_id":""},
					{"title":"今日被取代受保护便签","decision":"被其他有效笔记 supersedes_id 引用","tech_why":"","human_quote":"今天定下来临时补充一条滑动窗口便签","premise":"","pain_summary":"","kind":"decision","status_tag":"decided","domain":"work","occurred_at":%d,"anchors":["h8c://desk/%s#id3"],"authority_anchor":"h8c://desk/%s#id3","supersedes_id":""}
				],"rule_updates":[],"marks":[]}`, day2Ms, key, key, day2Ms, key, key, day2Ms, key, key)),
			}, nil
		}
		return llm.Response{
			ModelID: "fake-llm",
			RawJSON: []byte(fmt.Sprintf(`{"notes":[{"title":"昨日核心定论","decision":"核心快照表 schema 保持版本 1 冻结不动","tech_why":"","human_quote":"核心快照表 schema 保持版本 1 冻结不动","premise":"","pain_summary":"","kind":"decision","status_tag":"decided","domain":"work","occurred_at":%d,"anchors":["h8c://desk/%s#id1"],"authority_anchor":"h8c://desk/%s#id1","supersedes_id":""}],"rule_updates":[],"marks":[]}`, day1Ms, key, key)),
		}, nil
	}}

	// Run 1 (Day 1): compiles segment 0 (seq 0..1), inserts Day 1 note + folds Day 1 L0.
	res1, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: day1Ms + 60000, Reader: fs, Generator: gen})
	if err != nil || res1.EpisodesCompiled != 1 || res1.NotesInserted != 1 || res1.TrunkL0Folded != 1 {
		t.Fatalf("run 1: res=%+v err=%v", res1, err)
	}

	var day1L0ID string
	withWriter(t, paths, func(w *store.Writer) {
		if err := w.DB().QueryRowContext(ctx, `SELECT id FROM trunk_nodes WHERE level=0 AND day_local='2026-12-10' AND superseded_by IS NULL`).Scan(&day1L0ID); err != nil {
			t.Fatal(err)
		}
	})

	// Run 2 (Day 2): appends segment 1 (seq 2..3), compiles Day 2 notes + folds Day 2 L0.
	fs.messages["n40/"+key] = append(fs.messages["n40/"+key],
		source.RawMessage{ID: 3, Seq: 2, Role: "user", Time: day2Ms, Text: "今天定下来临时补充一条滑动窗口便签，后续可能会被自动轮替。", Anchor: "h8c://desk/" + key + "#id3"},
		source.RawMessage{ID: 4, Seq: 3, Role: "assistant", Time: day2Ms + 1000, Text: "好的。", Anchor: "h8c://desk/" + key + "#id4"},
	)
	fs.candidates[0].UpdatedAtMs = day2Ms + 1000
	fs.candidates[0].MessageCount = 4

	res2, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: day2Ms + 60000, Reader: fs, Generator: gen})
	if err != nil || res2.EpisodesCompiled != 1 || res2.NotesInserted != 3 || res2.TrunkL0Folded != 1 {
		t.Fatalf("run 2: res=%+v err=%v", res2, err)
	}

	// Cite one Day 2 note in an open thread, and reference another via an external active note's supersedes_id.
	var protectedTailID, supersededTailID string
	withWriter(t, paths, func(w *store.Writer) {
		if err := w.DB().QueryRowContext(ctx, `SELECT id FROM event_notes WHERE title='今日受保护尾段便签'`).Scan(&protectedTailID); err != nil {
			t.Fatal(err)
		}
		if err := w.DB().QueryRowContext(ctx, `SELECT id FROM event_notes WHERE title='今日被取代受保护便签'`).Scan(&supersededTailID); err != nil {
			t.Fatal(err)
		}
		tx, err := w.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.InsertThread(ctx, tx, cfg, store.ThreadInput{
			ID: "th_protect_tail", Domain: "work", Curiosity: "keep cited tail note", Expectation: "stays active", FalsifyIf: "retracted",
			Heat: 0.7, Anchors: []string{"note://" + protectedTailID}, OpenedAt: day2Ms + 61000,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.InsertEventNote(ctx, tx, cfg, store.EventNoteInput{
			OccurredAt: day2Ms + 62000, SealedAt: day2Ms + 62000, Scope: "workspace:general", Domain: "work",
			Kind: "decision", StatusTag: "decided", ActorKind: "human", Title: "外部取代便签", Decision: "延续并修订尾段决定",
			Anchors: []string{"cli://desk@t100"}, AuthorityAnchor: "cli://desk@t100", SupersedesID: supersededTailID,
		}); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	})

	// Run 3: In-place sliding rewrite of ONLY segment 1 (seq 2..3) into silent automated messages (0 human turns).
	// Segment 0 (seq 0..1) is byte-for-byte identical.
	fs.messages["n40/"+key][2] = source.RawMessage{ID: 3, Seq: 2, Role: "user", Time: day2Ms + 5000, Text: "[AgentRelay] periodic sliding check", Anchor: "h8c://desk/" + key + "#id3"}
	fs.messages["n40/"+key][3] = source.RawMessage{ID: 4, Seq: 3, Role: "assistant", Time: day2Ms + 6000, Text: "ok", Anchor: "h8c://desk/" + key + "#id4"}
	fs.candidates[0].UpdatedAtMs = day2Ms + 6000

	extractBefore := extractCalls
	foldBefore := foldCalls
	res3, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: day2Ms + 120000, Reader: fs, Generator: gen})
	if err != nil {
		t.Fatalf("run 3 (partial tail rewrite): %v", err)
	}
	if extractCalls != extractBefore {
		t.Fatalf("expected 0 extract_episode calls for intact seg 0 + silent seg 1, got +%d calls", extractCalls-extractBefore)
	}
	// Day 1 L0 MUST NOT refold; Day 2 had one retracted note + protected notes so ONLY Day 2 refolds (1 fold call).
	if foldCalls-foldBefore != 1 || res3.TrunkL0Folded != 1 {
		t.Fatalf("expected only Day 2 L0 to refold (1 call), got foldDelta=%d res3=%+v", foldCalls-foldBefore, res3)
	}

	withWriter(t, paths, func(w *store.Writer) {
		db := w.DB()
		// 1. Day 1 note must remain untouched (retracted=0).
		var day1Retracted int
		if err := db.QueryRowContext(ctx, `SELECT retracted FROM event_notes WHERE title='昨日核心定论'`).Scan(&day1Retracted); err != nil || day1Retracted != 0 {
			t.Fatalf("Day 1 intact note was retracted=%d err=%v", day1Retracted, err)
		}
		// 2. Day 1 L0 must remain untouched (same ID, not superseded).
		var curDay1L0ID string
		if err := db.QueryRowContext(ctx, `SELECT id FROM trunk_nodes WHERE level=0 AND day_local='2026-12-10' AND superseded_by IS NULL`).Scan(&curDay1L0ID); err != nil || curDay1L0ID != day1L0ID {
			t.Fatalf("Day 1 L0 was refolded! got %q want %q err=%v", curDay1L0ID, day1L0ID, err)
		}
		// 3. Unreferenced Day 2 tail note must be retracted with source_rewritten.
		var tailRetracted int
		var tailReason string
		if err := db.QueryRowContext(ctx, `SELECT retracted, retracted_reason FROM event_notes WHERE title='今日可撤回尾段便签'`).Scan(&tailRetracted, &tailReason); err != nil || tailRetracted != 1 || tailReason != "source_rewritten" {
			t.Fatalf("unreferenced tail note: retracted=%d reason=%q err=%v", tailRetracted, tailReason, err)
		}
		// 4. Thread-cited and supersedes_id-referenced Day 2 tail notes must remain protected (retracted=0).
		for _, id := range []string{protectedTailID, supersededTailID} {
			var protRetracted int
			if err := db.QueryRowContext(ctx, `SELECT retracted FROM event_notes WHERE id=?`, id).Scan(&protRetracted); err != nil || protRetracted != 0 {
				t.Fatalf("protected tail note %s was retracted=%d err=%v", id, protRetracted, err)
			}
		}
		// 5. Episodes must keep seg 0 compiled and replace ONLY seg 1 with skipped_quiet.
		var ep0Status, ep1Status string
		if err := db.QueryRowContext(ctx, `SELECT status FROM episodes WHERE session_key=? AND first_seq=0 AND last_seq=1`, key).Scan(&ep0Status); err != nil || ep0Status != "compiled" {
			t.Fatalf("seg 0 status=%q err=%v", ep0Status, err)
		}
		if err := db.QueryRowContext(ctx, `SELECT status FROM episodes WHERE session_key=? AND first_seq=2 AND last_seq=3`, key).Scan(&ep1Status); err != nil || ep1Status != "skipped_quiet" {
			t.Fatalf("seg 1 status=%q err=%v", ep1Status, err)
		}
	})

	// Run 4: Verify zero-LLM steady state after partial rewrite settled watermark.
	res4, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: day2Ms + 180000, Reader: fs, Generator: gen})
	if err != nil || res4.EpisodesScanned != 0 || extractCalls != extractBefore {
		t.Fatalf("expected steady-state 0-scan rerun, got %+v err=%v", res4, err)
	}

	// Run 5: Rewrite segment 1 into a new human turn -> extracts ONLY segment 1 with seg 0 as PRIOR_CONTEXT.
	fs.messages["n40/"+key][2] = source.RawMessage{ID: 3, Seq: 2, Role: "user", Time: day2Ms + 9000, Text: "现在定下来改为新版尾段结论并只重提尾段，历史段不要动。", Anchor: "h8c://desk/" + key + "#id3"}
	fs.messages["n40/"+key][3] = source.RawMessage{ID: 4, Seq: 3, Role: "assistant", Time: day2Ms + 10000, Text: "已确认新版尾段。", Anchor: "h8c://desk/" + key + "#id4"}
	fs.candidates[0].UpdatedAtMs = day2Ms + 10000

	res5, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: day2Ms + 240000, Reader: fs, Generator: gen})
	if err != nil || res5.EpisodesCompiled != 1 || res5.NotesInserted != 1 || extractCalls != extractBefore+1 {
		t.Fatalf("run 5 (tail rewrite to human turn): res=%+v extractDelta=%d err=%v", res5, extractCalls-extractBefore, err)
	}
	priorPart, transcriptPart, ok := strings.Cut(lastExtractPrompt, "## EPISODE TRANSCRIPT")
	if !ok || !strings.Contains(priorPart, "#id1 ") || strings.Contains(transcriptPart, "#id1 ") || !strings.Contains(transcriptPart, "#id3 ") {
		t.Fatalf("expected seg 0 only in PRIOR_CONTEXT and seg 1 in EPISODE TRANSCRIPT:\n%s", lastExtractPrompt)
	}

	// Run 6: Truncate segment 1 completely (tail disappears) -> seg 0 + Day 1 L0 still intact, seg 1 deleted, 0 LLM calls.
	fs.messages["n40/"+key] = fs.messages["n40/"+key][:2]
	fs.candidates[0].UpdatedAtMs = day2Ms + 20000
	fs.candidates[0].MessageCount = 2
	extractBeforeTrunc := extractCalls
	res6, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: day2Ms + 300000, Reader: fs, Generator: gen})
	if err != nil || extractCalls != extractBeforeTrunc || !res6.SnapshotExported {
		t.Fatalf("run 6 (truncated tail): res=%+v err=%v", res6, err)
	}
	withWriter(t, paths, func(w *store.Writer) {
		var epCount, day1Retracted, newTailRetracted int
		var curDay1L0ID string
		if err := w.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM episodes WHERE session_key=?`, key).Scan(&epCount); err != nil || epCount != 1 {
			t.Fatalf("expected only intact seg 0 remaining, got count=%d err=%v", epCount, err)
		}
		if err := w.DB().QueryRowContext(ctx, `SELECT retracted FROM event_notes WHERE title='昨日核心定论'`).Scan(&day1Retracted); err != nil || day1Retracted != 0 {
			t.Fatalf("Day 1 note affected by tail truncation: retracted=%d err=%v", day1Retracted, err)
		}
		if err := w.DB().QueryRowContext(ctx, `SELECT retracted FROM event_notes WHERE title='新版尾段结论'`).Scan(&newTailRetracted); err != nil || newTailRetracted != 1 {
			t.Fatalf("expected truncated tail note retracted=1, got %d err=%v", newTailRetracted, err)
		}
		if err := w.DB().QueryRowContext(ctx, `SELECT id FROM trunk_nodes WHERE level=0 AND day_local='2026-12-10' AND superseded_by IS NULL`).Scan(&curDay1L0ID); err != nil || curDay1L0ID != day1L0ID {
			t.Fatalf("Day 1 L0 changed after tail truncation: got %q want %q err=%v", curDay1L0ID, day1L0ID, err)
		}
	})
}

func TestStage1MerklePrefixForkPreservesShiftedDualAnchor(t *testing.T) {
	ctx := context.Background()
	paths, cfg := setupTestEnv(t)
	cfg.Source.QuietWindowMin = 0
	cfg.EnableSelfIteration = false

	day1Ms := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC).UnixMilli()
	day2Ms := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC).UnixMilli()
	const key = "claude-code:shifted-dual"

	fs := newFakeSource()
	fs.candidates = []source.SessionCandidate{{
		Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n41", NodeName: "desk", SessionKey: key},
		UpdatedAtMs: day1Ms + 1000, MessageCount: 2,
	}}
	const initialPrompt = "对比一下单写者与多写者快照架构在并发锁、故障恢复和只读查询延迟上的利弊，请给出两个候选方案供拍板。"
	// Run 1: initial segment seq 0..1 at id=1..2 (proposal, no decision yet).
	fs.messages["n41/"+key] = []source.RawMessage{
		{ID: 1, Seq: 0, Role: "user", Time: day1Ms, Text: initialPrompt, Anchor: "h8c://desk/" + key + "#id1"},
		{ID: 2, Seq: 1, Role: "assistant", Time: day1Ms + 1000, Text: "方案 A：多写者锁；方案 B：严格单写者 + 只读快照。选哪个？", Anchor: "h8c://desk/" + key + "#id2"},
	}

	extractCalls := 0
	gen := &fakeGenerator{fn: func(req llm.Request) (llm.Response, error) {
		if req.TaskName == "fold_trunk" {
			return llm.Response{
				ModelID: "fake-llm",
				RawJSON: []byte(`{"nodes":[{"summary_text":"按日折叠主干摘要","anchors":[],"covered_ids":[]}]}`),
			}, nil
		}
		extractCalls++
		_, transcript, _ := strings.Cut(req.Prompt, "## EPISODE TRANSCRIPT")
		switch {
		case strings.Contains(transcript, "#id12 "):
			return llm.Response{
				ModelID: "fake-llm",
				RawJSON: []byte(fmt.Sprintf(`{"notes":[{"title":"双锚拍板单写者方案","decision":"采用严格单写者与只读快照方案","tech_why":"","human_quote":"","premise":"","pain_summary":"","kind":"decision","status_tag":"decided","domain":"work","occurred_at":%d,"anchors":["h8c://desk/%s#id12"],"authority_anchor":"h8c://desk/%s#id12","supersedes_id":""}],"rule_updates":[],"marks":[]}`, day1Ms+3600000, key, key)),
			}, nil
		case strings.Contains(transcript, "#id13 "):
			return llm.Response{
				ModelID: "fake-llm",
				RawJSON: []byte(fmt.Sprintf(`{"notes":[{"title":"尾段临时实验","decision":"次日临时记录稍后改写","tech_why":"","human_quote":"次日定下来先记一条尾段临时实验记录","premise":"","pain_summary":"","kind":"decision","status_tag":"decided","domain":"work","occurred_at":%d,"anchors":["h8c://desk/%s#id13"],"authority_anchor":"h8c://desk/%s#id13","supersedes_id":""}],"rule_updates":[],"marks":[]}`, day2Ms, key, key)),
			}, nil
		default:
			return llm.Response{ModelID: "fake-llm", RawJSON: []byte(`{"notes":[],"rule_updates":[],"marks":[]}`)}, nil
		}
	}}

	res1, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: day1Ms + 60000, Reader: fs, Generator: gen})
	if err != nil || res1.EpisodesCompiled != 1 {
		t.Fatalf("run 1: res=%+v err=%v", res1, err)
	}

	// Run 2: rowid shift #1 (id1..2 -> id10..11) + short confirmation seq 2 at id=12 -> dual anchor [id11, id12].
	fs.messages["n41/"+key] = []source.RawMessage{
		{ID: 10, Seq: 0, Role: "user", Time: day1Ms, Text: initialPrompt, Anchor: "h8c://desk/" + key + "#id10"},
		{ID: 11, Seq: 1, Role: "assistant", Time: day1Ms + 1000, Text: "方案 A：多写者锁；方案 B：严格单写者 + 只读快照。选哪个？", Anchor: "h8c://desk/" + key + "#id11"},
		{ID: 12, Seq: 2, Role: "user", Time: day1Ms + 3600000, Text: "按照b吧", Anchor: "h8c://desk/" + key + "#id12"},
	}
	fs.candidates[0].UpdatedAtMs = day1Ms + 3600000
	fs.candidates[0].MessageCount = 3

	res2, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: day1Ms + 3660000, Reader: fs, Generator: gen})
	if err != nil || res2.EpisodesCompiled != 1 || res2.NotesInserted != 1 || res2.TrunkL0Folded != 1 {
		t.Fatalf("run 2: res=%+v err=%v", res2, err)
	}

	var day1L0ID, dualAnchors string
	withWriter(t, paths, func(w *store.Writer) {
		if err := w.DB().QueryRowContext(ctx, `SELECT anchors_json FROM event_notes WHERE title='双锚拍板单写者方案'`).Scan(&dualAnchors); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(dualAnchors, "#id11") || !strings.Contains(dualAnchors, "#id12") {
			t.Fatalf("expected dual anchors [#id11, #id12], got %s", dualAnchors)
		}
		if err := w.DB().QueryRowContext(ctx, `SELECT id FROM trunk_nodes WHERE level=0 AND day_local='2026-12-10' AND superseded_by IS NULL`).Scan(&day1L0ID); err != nil {
			t.Fatal(err)
		}
	})

	// Run 3: append seq 3 at id=13 -> compiles tail segment ep2 (seq 3..3).
	fs.messages["n41/"+key] = append(fs.messages["n41/"+key],
		source.RawMessage{ID: 13, Seq: 3, Role: "user", Time: day2Ms, Text: "次日定下来先记一条尾段临时实验记录，后续会被轮替覆盖。", Anchor: "h8c://desk/" + key + "#id13"},
	)
	fs.candidates[0].UpdatedAtMs = day2Ms
	fs.candidates[0].MessageCount = 4

	res3, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: day2Ms + 60000, Reader: fs, Generator: gen})
	if err != nil || res3.EpisodesCompiled != 1 || res3.NotesInserted != 1 || res3.TrunkL0Folded != 1 {
		t.Fatalf("run 3: res=%+v err=%v", res3, err)
	}

	// Run 4: rowid shift #2 (id10..13 -> id30..33) + rewrite ONLY seq 3 into silent automated tick.
	fs.messages["n41/"+key] = []source.RawMessage{
		{ID: 30, Seq: 0, Role: "user", Time: day1Ms, Text: initialPrompt, Anchor: "h8c://desk/" + key + "#id30"},
		{ID: 31, Seq: 1, Role: "assistant", Time: day1Ms + 1000, Text: "方案 A：多写者锁；方案 B：严格单写者 + 只读快照。选哪个？", Anchor: "h8c://desk/" + key + "#id31"},
		{ID: 32, Seq: 2, Role: "user", Time: day1Ms + 3600000, Text: "按照b吧", Anchor: "h8c://desk/" + key + "#id32"},
		{ID: 33, Seq: 3, Role: "user", Time: day2Ms + 5000, Text: "[AgentRelay] periodic check", Anchor: "h8c://desk/" + key + "#id33"},
	}
	fs.candidates[0].UpdatedAtMs = day2Ms + 5000

	extractBefore := extractCalls
	res4, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: day2Ms + 120000, Reader: fs, Generator: gen})
	if err != nil {
		t.Fatalf("run 4: %v", err)
	}
	if extractCalls != extractBefore {
		t.Fatalf("expected 0 extract_episode calls on silent tail rewrite, got +%d", extractCalls-extractBefore)
	}
	if log := compileLog(t, paths); !strings.Contains(log, `"intact_last_seq":2`) {
		t.Fatalf("expected intact_last_seq=2 in compile log:\n%s", log)
	}

	withWriter(t, paths, func(w *store.Writer) {
		db := w.DB()
		var dualRetracted, tailRetracted int
		var tailReason, curDay1L0ID string
		if err := db.QueryRowContext(ctx, `SELECT retracted FROM event_notes WHERE title='双锚拍板单写者方案'`).Scan(&dualRetracted); err != nil || dualRetracted != 0 {
			t.Fatalf("shifted dual-anchor intact note was falsely retracted=%d err=%v", dualRetracted, err)
		}
		if err := db.QueryRowContext(ctx, `SELECT id FROM trunk_nodes WHERE level=0 AND day_local='2026-12-10' AND superseded_by IS NULL`).Scan(&curDay1L0ID); err != nil || curDay1L0ID != day1L0ID {
			t.Fatalf("Day 1 L0 was lost or refolded: got %q want %q err=%v", curDay1L0ID, day1L0ID, err)
		}
		if err := db.QueryRowContext(ctx, `SELECT retracted, retracted_reason FROM event_notes WHERE title='尾段临时实验'`).Scan(&tailRetracted, &tailReason); err != nil || tailRetracted != 1 || tailReason != "source_rewritten" {
			t.Fatalf("stale tail note: retracted=%d reason=%q err=%v", tailRetracted, tailReason, err)
		}
	})
	_ = res4
}

func TestStage1MerklePrefixForkRetractsShiftedQuietWindowStage0Note(t *testing.T) {
	ctx := context.Background()
	paths, cfg := setupTestEnv(t)
	cfg.Source.QuietWindowMin = 45
	cfg.EnableSelfIteration = false

	t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC).UnixMilli()
	const (
		key         = "claude-code:quiet-shift-stage0"
		prefixQuote = "前缀正式拍板保留单写者快照主线"
		tailQuote   = "尾段临时开关稍后会在静默窗口后被撤掉"
	)

	fs := newFakeSource()
	fs.messages["n41/"+key] = []source.RawMessage{
		{ID: 1, Seq: 0, Role: "user", Time: t0, Text: prefixQuote + "，请立即写入账本。", Anchor: "h8c://desk/" + key + "#id1"},
	}
	fs.candidates = []source.SessionCandidate{{
		Ref:         source.SessionRef{SourceID: "h8c", NodeID: "n41", NodeName: "desk", SessionKey: key},
		UpdatedAtMs: t0, MessageCount: 1,
	}}

	enqueueStage0Note := func(label, title, quote string, atMs int64) {
		t.Helper()
		pendingAnchor := fmt.Sprintf("h8c://desk/%s@t%d", key, atMs)
		payload, err := outbox.MarshalPayload(outbox.NotePayload{
			OccurredAt: atMs, Scope: "repo:acme/sync-bus", Domain: "work", Kind: "decision", StatusTag: "decided",
			ActorKind: "main_agent", Title: title, Decision: quote, HumanQuote: quote,
			Anchors: []string{pendingAnchor}, AuthorityAnchor: pendingAnchor,
		})
		if err != nil {
			t.Fatal(err)
		}
		op := outbox.Op{
			V: 1, OpID: fixtureID(label), Kind: outbox.KindNote, Origin: outbox.OriginMCP,
			NodeID: "n41", SessionKey: key, CreatedAt: atMs, HumanQuote: quote, Payload: payload,
		}
		if _, err := outbox.WriteInboxOp(paths.InboxDir(), op, atMs); err != nil {
			t.Fatal(err)
		}
		addRecordCall(t, paths, fs, label, key)
	}

	// Queue Stage 0 prefix note at seq 0..1 (id 1..2), then run after 45m quiet window so Stage 1 records ep0 (id 1..2).
	enqueueStage0Note("op_quiet_prefix", "前缀静默窗拍板", prefixQuote, t0+1000)
	fs.candidates[0].UpdatedAtMs = t0 + 1000

	gen := &fakeGenerator{fn: func(req llm.Request) (llm.Response, error) {
		if req.TaskName == "fold_trunk" {
			return llm.Response{
				ModelID: "fake-llm",
				RawJSON: []byte(`{"nodes":[{"summary_text":"按日折叠主干摘要","anchors":[],"covered_ids":[]}]}`),
			}, nil
		}
		return llm.Response{ModelID: "fake-llm", RawJSON: []byte(`{"notes":[],"rule_updates":[],"marks":[]}`)}, nil
	}}

	res1, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: t0 + 50*60*1000, Reader: fs, Generator: gen})
	if err != nil || res1.Stage0Applied != 1 || res1.EpisodesCompiled != 1 || res1.TrunkL0Folded != 1 {
		t.Fatalf("run 1: res=%+v err=%v", res1, err)
	}
	var day1L0ID string
	withWriter(t, paths, func(w *store.Writer) {
		if err := w.DB().QueryRowContext(ctx, `SELECT id FROM trunk_nodes WHERE level=0 AND day_local='2026-12-12' AND superseded_by IS NULL`).Scan(&day1L0ID); err != nil {
			t.Fatal(err)
		}
	})

	// Next day inside the 45-minute quiet window: append seq 2 (id3 human) + seq 3 (id4 receipt); Stage 0 binds #id3 immediately while Stage 1 skips.
	tTail := t0 + 24*60*60*1000
	fs.messages["n41/"+key] = append(fs.messages["n41/"+key],
		source.RawMessage{ID: 3, Seq: 2, Role: "user", Time: tTail, Text: tailQuote + "，先记一笔。", Anchor: "h8c://desk/" + key + "#id3"},
	)
	enqueueStage0Note("op_quiet_tail", "尾段静默窗拍板", tailQuote, tTail+1000)
	fs.candidates[0].UpdatedAtMs = tTail + 1000

	res2, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: tTail + 5*60*1000, Reader: fs, Generator: gen})
	if err != nil || res2.Stage0Applied != 1 || res2.EpisodesCompiled != 0 {
		t.Fatalf("run 2 (inside quiet window): res=%+v err=%v", res2, err)
	}

	// Before quiet window ends, H8C shifts all rowids +10 (id1..4 -> id11..14), then quiet window expires so Stage 1 only records ep1 at id13..14.
	shifted := make([]source.RawMessage, len(fs.messages["n41/"+key]))
	for i, m := range fs.messages["n41/"+key] {
		m.ID += 10
		m.Anchor = fmt.Sprintf("h8c://desk/%s#id%d", key, m.ID)
		shifted[i] = m
	}
	fs.messages["n41/"+key] = shifted

	res3, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: tTail + 50*60*1000, Reader: fs, Generator: gen})
	if err != nil || res3.EpisodesCompiled != 1 {
		t.Fatalf("run 3 (after shift +10 and quiet window): res=%+v err=%v", res3, err)
	}

	// Shift rowids +10 again (id21..24) AND rewrite only tail seq 2..3 into silent automated messages.
	rewritten := make([]source.RawMessage, 4)
	for i := 0; i < 2; i++ {
		m := shifted[i]
		m.ID += 10
		m.Anchor = fmt.Sprintf("h8c://desk/%s#id%d", key, m.ID)
		rewritten[i] = m
	}
	rewritten[2] = source.RawMessage{ID: 23, Seq: 2, Role: "user", Time: tTail + 60*60*1000, Text: "[AgentRelay] silent tick 1", Anchor: "h8c://desk/" + key + "#id23"}
	rewritten[3] = source.RawMessage{ID: 24, Seq: 3, Role: "assistant", Time: tTail + 60*60*1000 + 500, Text: "ok", Anchor: "h8c://desk/" + key + "#id24"}
	fs.messages["n41/"+key] = rewritten
	fs.candidates[0].UpdatedAtMs = tTail + 60*60*1000 + 500

	res4, err := compile.Run(ctx, paths, cfg, compile.Options{NowMs: tTail + 120*60*1000, Reader: fs, Generator: gen})
	if err != nil {
		t.Fatalf("run 4 (rewrite tail after shifts): %v", err)
	}
	if res4.EpisodesCompiled != 0 || res4.LLMCalls != 0 {
		t.Fatalf("expected 0 compiled episodes and 0 LLMCalls on silent tail rewrite, got compiled=%d llm=%d", res4.EpisodesCompiled, res4.LLMCalls)
	}
	if log := compileLog(t, paths); !strings.Contains(log, `"intact_last_seq":1`) {
		t.Fatalf("expected intact_last_seq=1 in compile log:\n%s", log)
	}

	withWriter(t, paths, func(w *store.Writer) {
		db := w.DB()
		var prefixRetracted, tailRetracted int
		var tailReason, curDay1L0ID string
		if err := db.QueryRowContext(ctx, `SELECT retracted FROM event_notes WHERE title='前缀静默窗拍板'`).Scan(&prefixRetracted); err != nil || prefixRetracted != 0 {
			t.Fatalf("intact prefix Stage 0 note retracted=%d err=%v", prefixRetracted, err)
		}
		if err := db.QueryRowContext(ctx, `SELECT id FROM trunk_nodes WHERE level=0 AND day_local='2026-12-12' AND superseded_by IS NULL`).Scan(&curDay1L0ID); err != nil || curDay1L0ID != day1L0ID {
			t.Fatalf("Day 1 L0 was lost or refolded: got %q want %q err=%v", curDay1L0ID, day1L0ID, err)
		}
		if err := db.QueryRowContext(ctx, `SELECT retracted, retracted_reason FROM event_notes WHERE title='尾段静默窗拍板'`).Scan(&tailRetracted, &tailReason); err != nil || tailRetracted != 1 || tailReason != "source_rewritten" {
			t.Fatalf("stale quiet-window Stage 0 note must retract: retracted=%d reason=%q err=%v", tailRetracted, tailReason, err)
		}
	})

	reader := spine.NewReader(paths, cfg)
	defer reader.Close()
	recRes, err := reader.Recall(ctx, spine.RecallRequest{
		Query:          "静默窗拍板",
		WorkspaceScope: "repo:acme/sync-bus",
		NowMs:          tTail + 120*60*1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(recRes.Notes) != 1 || recRes.Notes[0].Title != "前缀静默窗拍板" {
		t.Fatalf("fresh snapshot Recall must retain prefix note and hide retracted tail note, got %+v", recRes.Notes)
	}
}
