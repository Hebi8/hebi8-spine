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
		V: 1, OpID: "op_mcp_quote", Kind: outbox.KindRule, Origin: outbox.OriginMCP,
		NodeID: "node01", SessionKey: "claude-code:mcp-quote", CreatedAt: nowMs - 1500,
		HumanQuote: "绝对禁止强制推送远端分支", Payload: mcpRulePayload,
	}, nowMs-1500)

	mcpShortPayload, _ := outbox.MarshalPayload(outbox.NotePayload{
		OccurredAt: nowMs - 1500, Scope: "repo:acme/sync-bus", Domain: "work", Kind: "decision", StatusTag: "decided",
		ActorKind: "main_agent", Title: "双锚点回绑方案", Decision: "采用严格单写者模式", HumanQuote: "同意",
		Anchors: []string{"h8c://desk/claude-code:mcp-short@t1796399998500"}, AuthorityAnchor: "h8c://desk/claude-code:mcp-short@t1796399998500",
	})
	writeInbox(outbox.Op{
		V: 1, OpID: "op_mcp_short", Kind: outbox.KindNote, Origin: outbox.OriginMCP,
		NodeID: "node01", SessionKey: "claude-code:mcp-short", CreatedAt: nowMs - 1500,
		HumanQuote: "同意", Payload: mcpShortPayload,
	}, nowMs-1500)

	mcpUnauthPayload, _ := outbox.MarshalPayload(outbox.RulePayload{
		SlotKey: "rl:rogue-rule", Domain: "work", Category: "redline", ScopeFilter: "*",
		Statement: "未经授权擅自添加规则", AuthorityAnchor: "h8c://desk/claude-code:mcp-unauth@t1796399999000", DecidedAt: nowMs - 1000,
	})
	writeInbox(outbox.Op{
		V: 1, OpID: "op_mcp_unauth", Kind: outbox.KindRule, Origin: outbox.OriginMCP,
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

	// Verify rejected MCP ops recorded with missing_human_authority
	for _, opID := range []string{"op_mcp_unauth", "op_mcp_expired"} {
		var status, reason string
		if err := w2.DB().QueryRowContext(ctx, `SELECT status, reason FROM processed_ops WHERE op_id = ?`, opID).Scan(&status, &reason); err != nil {
			t.Fatalf("missing processed_ops for %s: %v", opID, err)
		}
		if status != "rejected" || reason != "missing_human_authority" {
			t.Fatalf("expected %s rejected/missing_human_authority, got %s/%s", opID, status, reason)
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
						"notes":[{"title":"同步超时改动","decision":"把超时调到 20s，附带凭据 sk-1234567890abcdefghijklmnop","tech_why":"日志含 sk-ant-1234567890abcdefghijklmnop","human_quote":"","premise":"","pain_summary":"","kind":"decision","status_tag":"decided","domain":"life","occurred_at":1796378403000,"anchors":["h8c://desk/codex:unverified-commit#id2"],"authority_anchor":"h8c://desk/codex:unverified-commit#id2","supersedes_id":""}],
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
		V: 1, OpID: "op_mcp_empty_quote_long", Kind: outbox.KindRule, Origin: outbox.OriginMCP,
		NodeID: "nb4", SessionKey: "claude-code:mcp-long-empty", CreatedAt: nowMs - 1000,
		HumanQuote: "", Payload: rulePayload,
	}, nowMs-1000); err != nil {
		t.Fatal(err)
	}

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
	if err := w.DB().QueryRowContext(ctx, `SELECT status, reason FROM processed_ops WHERE op_id = 'op_mcp_empty_quote_long'`).Scan(&status, &reason); err != nil {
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
		V: 1, OpID: "op_mcp_waiting", Kind: outbox.KindRule, Origin: outbox.OriginMCP,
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
