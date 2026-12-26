package compile_test

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/compile"
	"github.com/Hebi8/hebi8-spine/internal/llm"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/source"
	"github.com/Hebi8/hebi8-spine/internal/spinetest"
	"github.com/Hebi8/hebi8-spine/internal/store"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

func TestStage1TrunkFoldIdempotencyRetractRefoldAndForgottenRedaction(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	nowMs := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC).UnixMilli()
	day1Ms := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC).UnixMilli()
	env := newCompileEnv(t, spinetest.WithNowMs(nowMs-86400000))
	env.Config.Source.QuietWindowMin = 0
	env.Config.EnableSelfIteration = false

	fs := spinetest.NewFakeSource()
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n01", SessionKey: "claude-code:s-keep"}, UpdatedAtMs: day1Ms + 1000,
	},
		h8cMsg("claude-code:s-keep", 1, 0, day1Ms, "user", "定下来选择方案 B：严格单写者加十表只读快照，避免锁冲突。"),
		h8cMsg("claude-code:s-keep", 2, 1, day1Ms+1000, "assistant", "已记录。"),
	)
	unverifiedReply := h8cMsg("codex:s-forget", 2, 1, day1Ms+2000, "assistant", "我直接改完提交了。")
	unverifiedReply.Calls = []source.ToolCall{{Tool: "bash", Input: "git commit -m 'fix'", Output: "ok", Files: []source.ToolFile{{Path: "pkg/sync.go", Op: "change"}}}}
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n01", SessionKey: "codex:s-forget"}, UpdatedAtMs: day1Ms + 2000, Files: []string{"pkg/sync.go"},
	},
		h8cMsg("codex:s-forget", 1, 0, day1Ms+1500, "user", "先帮我看下同步模块哪里超时，出个方案再讨论一下看看。"),
		unverifiedReply,
	)

	foldCalls := 0
	gen := &spinetest.FakeGenerator{Fn: func(req llm.Request) (llm.Response, error) {
		if req.TaskName == "fold_trunk" {
			foldCalls++
			return llm.Response{ModelID: "fake-llm", RawJSON: []byte(`{"nodes":[{"summary_text":"确立单写者快照同步路线","anchors":[],"covered_ids":[]}]}`)}, nil
		}
		if strings.Contains(req.Prompt, "codex:s-forget") {
			return llm.Response{ModelID: "fake-llm", RawJSON: []byte(fmt.Sprintf(`{"notes":[{"title":"同步超时改动","decision":"把超时调到 20s","tech_why":"","human_quote":"","premise":"","pain_summary":"","kind":"decision","status_tag":"implemented_unverified","domain":"life","occurred_at":%d,"anchors":["h8c://desk/codex:s-forget#id2"],"authority_anchor":"","supersedes_id":""}],"rule_updates":[],"marks":[]}`, day1Ms+2000))}, nil
		}
		return llm.Response{ModelID: "fake-llm", RawJSON: []byte(fmt.Sprintf(`{"notes":[{"title":"定稿单写者快照路线","decision":"选方案 B：严格单写者 + 10 表只读快照","tech_why":"","human_quote":"严格单写者加十表只读快照","premise":"","pain_summary":"","kind":"decision","status_tag":"decided","domain":"life","occurred_at":%d,"anchors":["h8c://desk/claude-code:s-keep#id1"],"authority_anchor":"h8c://desk/claude-code:s-keep#id1","supersedes_id":""}],"rule_updates":[],"marks":[]}`, day1Ms))}, nil
	}}

	res1, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{NowMs: nowMs, Reader: fs, Generator: gen})
	if err != nil || res1.NotesInserted != 2 || res1.TrunkL0Folded != 1 {
		t.Fatalf("run 1: res=%+v err=%v", res1, err)
	}
	env.WithWriter(func(w *store.Writer) {
		checkRow(t, w.DB(), `SELECT status_tag, authority_anchor IS NULL FROM event_notes WHERE title = '同步超时改动'`, "implemented_unverified", "1")
	})

	// Weekly L1 fold (>14d later) folds L0 -> L1 without re-folding L0.
	future20dMs := nowMs + 20*86400000
	res2, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{NowMs: future20dMs, Reader: fs, Generator: gen})
	if err != nil || res2.TrunkL1Folded != 1 || res2.TrunkL0Folded != 0 {
		t.Fatalf("run 2 (L1 fold): res=%+v err=%v", res2, err)
	}

	// Post-L1 idempotency: L0 with folded_into != NULL still covers notes (no infinite L0 re-fold loop).
	foldBefore := foldCalls
	res3, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{NowMs: future20dMs + 1000, Reader: fs, Generator: gen})
	if err != nil || res3.TrunkL0Folded != 0 || res3.TrunkL1Folded != 0 || foldCalls != foldBefore {
		t.Fatalf("L0 re-fold loop detected after L1 fold: res3=%+v foldDelta=%d err=%v", res3, foldCalls-foldBefore, err)
	}

	// Retracting a covered note marks (day_local, domain) dirty and triggers L0 re-fold.
	var keepNoteID string
	env.Seed(func(tx *sql.Tx) {
		if err := tx.QueryRowContext(ctx, `SELECT id FROM event_notes WHERE title = '定稿单写者快照路线'`).Scan(&keepNoteID); err != nil {
			t.Fatal(err)
		}
		if _, err := store.RetractEventNote(ctx, tx, env.Config, keepNoteID, "superseded_in_test"); err != nil {
			t.Fatal(err)
		}
	})
	res4, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{NowMs: future20dMs + 2000, Reader: fs, Generator: gen})
	if err != nil || res4.TrunkL0Folded != 1 {
		t.Fatalf("expected retracted note to trigger L0 re-fold, got %+v err=%v", res4, err)
	}

	// ScanForgotten 5-level redaction leaves zero plaintext residue in exported 10-table snapshot.db.
	fs.Forgotten = []source.ForgottenRef{{NodeID: "n01", NodeName: "desk", SessionKey: "codex:s-forget", Purged: true}}
	res5, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{NowMs: future20dMs + 3000, Reader: fs, Generator: gen})
	if err != nil || res5.ForgottenRedacted != 1 || !res5.SnapshotExported {
		t.Fatalf("expected ForgottenRedacted=1 and SnapshotExported=true, got %+v err=%v", res5, err)
	}
	env.WithWriter(func(w *store.Writer) {
		checkRow(t, w.DB(), `SELECT redacted, title FROM event_notes WHERE status_tag = 'implemented_unverified'`, "1", "[redacted]")
	})
	snapBytes, err := os.ReadFile(env.Paths.SnapshotDB())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(snapBytes), "同步超时改动") || strings.Contains(string(snapBytes), "把超时调到") {
		t.Fatalf("exported 10-table snapshot.db still contains plaintext residue after forgotten redaction")
	}
	st, err := env.Reader().LoadState(ctx, future20dMs+4000)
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
	t.Parallel()
	ctx := t.Context()
	dayOldMs := time.Date(2026, 8, 10, 10, 0, 0, 0, time.UTC).UnixMilli()
	nowMs := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC).UnixMilli() // >90 days after 2026-08-10
	env := newCompileEnv(t, spinetest.WithNowMs(dayOldMs))
	env.Config.Source.QuietWindowMin = 0
	env.WithWriter(nil)

	fs := spinetest.NewFakeSource()
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n02", SessionKey: "claude-code:rewrite-test"}, UpdatedAtMs: dayOldMs + 1000,
	},
		h8cMsg("claude-code:rewrite-test", 1, 0, dayOldMs, "user", "定下来采用方案 X，作为第一版稳定存储方案并记录下来备用。"),
		h8cMsg("claude-code:rewrite-test", 2, 1, dayOldMs+1000, "assistant", "明白，按方案 X 执行。"),
	)

	foldCalls := 0
	gen := &spinetest.FakeGenerator{Fn: func(req llm.Request) (llm.Response, error) {
		if req.TaskName == "fold_trunk" {
			foldCalls++
			return llm.Response{ModelID: "fake-llm", RawJSON: []byte(`{"nodes":[{"summary_text":"完成存储方案演进定稿","anchors":[],"covered_ids":[]}]}`)}, nil
		}
		if strings.Contains(req.Prompt, "方案 Y") {
			return llm.Response{ModelID: "fake-llm", RawJSON: []byte(`{"notes":[{"title":"修订为方案 Y","decision":"源消息被改写后重提方案 Y","tech_why":"","human_quote":"方案 Y","premise":"","pain_summary":"","kind":"decision","status_tag":"decided","domain":"life","occurred_at":1786356000000,"anchors":["h8c://desk/claude-code:rewrite-test#id1"],"authority_anchor":"h8c://desk/claude-code:rewrite-test#id1","supersedes_id":""}],"rule_updates":[],"marks":[]}`)}, nil
		}
		return llm.Response{ModelID: "fake-llm", RawJSON: []byte(`{"notes":[{"title":"初版方案 X","decision":"采用方案 X","tech_why":"","human_quote":"方案 X","premise":"","pain_summary":"","kind":"decision","status_tag":"decided","domain":"life","occurred_at":1786356000000,"anchors":["h8c://desk/claude-code:rewrite-test#id1"],"authority_anchor":"h8c://desk/claude-code:rewrite-test#id1","supersedes_id":""}],"rule_updates":[],"marks":[]}`)}, nil
	}}

	res1, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{NowMs: nowMs, Reader: fs, Generator: gen})
	if err != nil || res1.TrunkL0Folded != 1 || res1.TrunkL1Folded != 1 || res1.TrunkL2Folded != 1 {
		t.Fatalf("expected L0=1, L1=1, L2=1 fold cascade for >90d old day, got %+v err=%v", res1, err)
	}

	// Same-length in-place rewrite (Plan X -> Plan Y) triggers prefix_hash mismatch.
	fs.Messages["n02/claude-code:rewrite-test"][0].Text = "定下来采用方案 Y，作为第一版稳定存储方案并记录下来备用。"
	fs.Candidates[0].UpdatedAtMs = dayOldMs + 5000

	res2, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{NowMs: nowMs + 1000, Reader: fs, Generator: gen})
	if err != nil || res2.EpisodesCompiled != 1 || res2.NotesInserted != 1 {
		t.Fatalf("expected source_rewritten re-extraction, got %+v err=%v", res2, err)
	}

	var newNoteID string
	env.Seed(func(tx *sql.Tx) {
		var oldRet int
		var oldReason string
		if err := tx.QueryRowContext(ctx, `SELECT retracted, retracted_reason FROM event_notes WHERE title = '初版方案 X'`).Scan(&oldRet, &oldReason); err != nil || oldRet != 1 || oldReason != "source_rewritten" {
			t.Fatalf("expected old note retracted with source_rewritten, got %d %q err=%v", oldRet, oldReason, err)
		}
		if err := tx.QueryRowContext(ctx, `SELECT id FROM event_notes WHERE title = '修订为方案 Y' AND retracted = 0`).Scan(&newNoteID); err != nil {
			t.Fatal(err)
		}
		if _, err := store.RetractEventNote(ctx, tx, env.Config, newNoteID, "all_retracted"); err != nil {
			t.Fatal(err)
		}
	})

	foldBefore := foldCalls
	res3, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{NowMs: nowMs + 2000, Reader: fs, Generator: gen})
	if err != nil || res3.TrunkL0Folded != 1 || foldCalls != foldBefore {
		t.Fatalf("expected 0-LLM L0 retirement, got res3=%+v foldDelta=%d err=%v", res3, foldCalls-foldBefore, err)
	}
}

func TestStage1PeerRenameYieldGuardRebindAndOfflineExport(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	nowMs := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC).UnixMilli()
	msgMs := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC).UnixMilli()
	env := newCompileEnv(t, spinetest.WithNowMs(nowMs-10000))
	env.Config.Source.QuietWindowMin = 0

	var upgNoteID string
	env.Seed(func(tx *sql.Tx) {
		if err := store.UpsertSessionBinding(ctx, tx, env.Config, store.SessionBindingInput{
			NodeID: "nren01", NodeName: "old-laptop", SessionKey: "claude-code:secret-renamed",
			Host: "claude", Scope: "workspace:general", Domain: "life", PersonaMode: "interactive", BoundAt: nowMs - 8000,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.InsertEventNote(ctx, tx, env.Config, store.EventNoteInput{
			OccurredAt: nowMs - 7000, Scope: "workspace:general", Domain: "life", Kind: "decision",
			StatusTag: "decided", ActorKind: "human", Title: "改名设备机密标题ZZZ", Decision: "改名设备机密正文ZZZ",
			Anchors: []string{"h8c://old-laptop/claude-code:secret-renamed#id1"}, AuthorityAnchor: "h8c://old-laptop/claude-code:secret-renamed#id1",
		}); err != nil {
			t.Fatal(err)
		}
		execSeed(t, tx, `
INSERT INTO episodes (source_id, node_id, session_key, first_seq, last_seq, first_msg_id, last_msg_id, last_msg_time, content_rev, prefix_hash, scope, domain, mode, status, retry_count, tool_calls, has_human_redirect, occurred_at, updated_at)
VALUES ('h8c', 'nupg01', 'claude-code:worker-to-interactive', 0, 1, 1, 2, ?, 1, 'phw', 'workspace:general', 'life', 'worker', 'compiled', 0, 0, 0, ?, ?);`,
			nowMs-6000, nowMs-6000, nowMs-6000)
		var err error
		upgNoteID, err = store.InsertEventNote(ctx, tx, env.Config, store.EventNoteInput{
			OccurredAt: nowMs - 6000, Scope: "workspace:general", Domain: "life", Kind: "decision",
			StatusTag: "decided", ActorKind: "human", Title: "兜底worker待升级便签", Decision: "绑定升级为interactive后应撤回",
			Anchors: []string{"h8c://desk/claude-code:worker-to-interactive#id1"}, AuthorityAnchor: "h8c://desk/claude-code:worker-to-interactive#id1",
		})
		if err != nil {
			t.Fatal(err)
		}
	})

	enqueueBindOp(t, env, "op_bind_upg_1", outbox.SessionBindPayload{
		NodeID: "nupg01", SessionKey: "claude-code:worker-to-interactive", Host: "claude",
		Scope: "workspace:general", Domain: "life", PersonaMode: "interactive", BoundAt: nowMs - 500,
	}, nowMs-500)
	enqueueRuleOp(t, env, outbox.Op{
		OpID: "op_mcp_waiting", Caller: fixtureCaller(), NodeID: "nwait", SessionKey: "claude-code:mcp-waiting", CreatedAt: nowMs - 1000, HumanQuote: "确认偏好",
	}, outbox.RulePayload{SlotKey: "pref:pending-mcp", Statement: "等待原片的 MCP 偏好"}, nowMs-1000)

	fs := spinetest.NewFakeSource()
	fs.Forgotten = []source.ForgottenRef{{NodeID: "nren01", NodeName: "new-laptop", SessionKey: "claude-code:secret-renamed", Purged: true}}
	for i := 1; i <= 3; i++ {
		key := fmt.Sprintf("claude-code:yield-s%d", i)
		addSessionCandidate(fs, source.SessionCandidate{
			Ref: source.SessionRef{NodeID: "nyld", SessionKey: key}, UpdatedAtMs: msgMs + int64(i)*1000,
		},
			h8cMsg(key, 1, 0, msgMs+int64(i)*1000, "user", fmt.Sprintf("第 %d 条用于测试单元间隙按需让渡触发机制的真实人类长句输入，确保总长度严格超过四十个字符并顺利进入提取流水线。", i)),
			h8cMsg(key, 2, 1, msgMs+int64(i)*1000+100, "assistant", "收到。"),
		)
	}

	midInjected := false
	gen := &spinetest.FakeGenerator{Fn: func(req llm.Request) (llm.Response, error) {
		if req.TaskName == "fold_trunk" {
			return llm.Response{ModelID: "fake", RawJSON: []byte(`{"nodes":[{"summary_text":"摘要","anchors":[],"covered_ids":[]}]}`)}, nil
		}
		if !midInjected && strings.Contains(req.Prompt, "claude-code:yield-s2") {
			midInjected = true
			p, _ := outbox.MarshalPayload(outbox.HandoffPayload{
				WorkKey: "wk:mid-yield", Scope: "workspace:general", Domain: "life", NodeID: "desk",
				Actor: "human", Summary: "编译间隙到达的交接", Anchor: "cli://desk@t1796630001000", UpdatedAt: nowMs, Status: "open",
			})
			writeInboxOp(t, env, outbox.Op{OpID: "op_mid_yield_handoff", Kind: outbox.KindHandoff, Origin: outbox.OriginCLI, NodeID: "desk", CreatedAt: nowMs, Payload: p}, nowMs)
		}
		return llm.Response{ModelID: "fake", RawJSON: []byte(`{"notes":[],"rule_updates":[],"marks":[]}`)}, nil
	}}

	res, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{NowMs: nowMs, Reader: fs, Generator: gen})
	if err != nil || res.ForgottenRedacted != 1 || !res.SnapshotExported || res.Stage0Applied != 2 || res.Stage0Rebound != 1 {
		t.Fatalf("unexpected compile run: res=%+v err=%v", res, err)
	}
	if snapBytes, err := os.ReadFile(env.Paths.SnapshotDB()); err != nil || strings.Contains(string(snapBytes), "改名设备机密") {
		t.Fatalf("peer-renamed forgotten plaintext leaked into snapshot.db (err=%v)", err)
	}
	if loads := fs.CountLoads("claude-code:mcp-waiting"); loads != 2 {
		t.Fatalf("expected mcp-waiting loaded exactly 2 times (initial + 1 on-demand yield), got %d", loads)
	}
	env.WithWriter(func(w *store.Writer) {
		checkRow(t, w.DB(), fmt.Sprintf(`SELECT retracted, retracted_reason FROM event_notes WHERE id = '%s'`, upgNoteID), "1", "session_rebound")
		checkRow(t, w.DB(), `SELECT COUNT(*) FROM episodes WHERE session_key = 'claude-code:worker-to-interactive'`, "0")
	})

	// When Stage 1 source fails (control.sock offline), Stage 0 commits must still export snapshot.db and prune outbox.
	offlinePayload, err := outbox.MarshalPayload(outbox.RulePayload{
		SlotKey: "pref:offline-stage0", Domain: "work", Category: "preference", ScopeFilter: "*",
		Statement: "h8c 停机时显式记录仍导出快照", AuthorityAnchor: "cli://desk@t1796630005000", DecidedAt: nowMs + 5000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := outbox.Append(env.Paths.OutboxLock(), env.Paths.OutboxFile(), outbox.Op{
		V: 1, OpID: "op_offline_stage0_rule", Kind: outbox.KindRule, Origin: outbox.OriginCLI,
		NodeID: "desk", CreatedAt: nowMs + 5000, Payload: offlinePayload,
	}, true); err != nil {
		t.Fatal(err)
	}

	deadSource := spinetest.NewFakeSource()
	deadSource.ScanForgottenErr = errors.New("dial unix control.sock: connection refused")
	offRes, offErr := compile.Run(ctx, env.Paths, env.Config, compile.Options{NowMs: nowMs + 6000, Reader: deadSource, Generator: gen})
	if offErr == nil || offRes.Stage0Applied != 1 || !offRes.SnapshotExported {
		t.Fatalf("expected Stage 0 exported despite Stage 1 source error, got res=%+v err=%v", offRes, offErr)
	}
	if remOps, err := outbox.ReadAll(env.Paths.OutboxFile()); err != nil || len(remOps) != 0 {
		t.Fatalf("expected local outbox pruned, got len=%d err=%v", len(remOps), err)
	}
	st, err := env.Reader().LoadState(ctx, nowMs+7000)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range st.SlotRules {
		if r.SlotKey == "pref:offline-stage0" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("installed snapshot.db missing Stage 0 rule exported before Stage 1 error: %+v", st.SlotRules)
	}
}

func TestStage1MerklePrefixForkEndToEnd(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := newCompileEnv(t)
	env.Config.Source.QuietWindowMin = 45
	env.Config.EnableSelfIteration = false

	day1Ms := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC).UnixMilli()
	day2Ms := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC).UnixMilli()
	const (
		key         = "codex:merkle-fork"
		prefixQuote = "核心快照表 schema 保持版本 1 冻结不动"
		stage0Quote = "尾段静默窗口内的临时开关稍后会被改写撤掉"
	)

	fs := spinetest.NewFakeSource()
	addSessionCandidate(fs, source.SessionCandidate{
		Ref: source.SessionRef{NodeID: "n40", SessionKey: key}, UpdatedAtMs: day1Ms + 1000,
	},
		h8cMsg(key, 1, 0, day1Ms, "user", "昨天定下来："+prefixQuote+"，所有编译与同步逻辑以此为准。"),
		h8cMsg(key, 2, 1, day1Ms+1000, "assistant", "明白。"),
	)

	extractCalls := 0
	var lastExtractPrompt string
	gen := &spinetest.FakeGenerator{Fn: func(req llm.Request) (llm.Response, error) {
		if req.TaskName == "fold_trunk" {
			return llm.Response{ModelID: "fake-llm", RawJSON: []byte(`{"nodes":[{"summary_text":"按日折叠主干摘要","anchors":[],"covered_ids":[]}]}`)}, nil
		}
		extractCalls++
		lastExtractPrompt = req.Prompt
		_, transcript, _ := strings.Cut(req.Prompt, "## EPISODE TRANSCRIPT")
		switch {
		case strings.Contains(transcript, "改为新版尾段结论"):
			return llm.Response{ModelID: "fake-llm", RawJSON: []byte(fmt.Sprintf(
				`{"notes":[{"title":"新版尾段结论","decision":"尾段改写后只重提尾段","human_quote":"改为新版尾段结论并只重提尾段","kind":"decision","status_tag":"decided","domain":"work","occurred_at":%d,"anchors":["h8c://desk/%s#id23"],"authority_anchor":"h8c://desk/%s#id23"}],"rule_updates":[],"marks":[]}`,
				day2Ms+7200_000, key, key))}, nil
		case strings.Contains(transcript, stage0Quote):
			return llm.Response{ModelID: "fake-llm", RawJSON: []byte(fmt.Sprintf(
				`{"notes":[
					{"title":"可撤回尾段便签","decision":"滑动窗口记录","human_quote":%q,"kind":"decision","status_tag":"decided","domain":"work","occurred_at":%d,"anchors":["h8c://desk/%s#id13"],"authority_anchor":"h8c://desk/%s#id13"},
					{"title":"受保护尾段便签","decision":"被活跃线索引用","human_quote":%q,"kind":"decision","status_tag":"decided","domain":"work","occurred_at":%d,"anchors":["h8c://desk/%s#id13"],"authority_anchor":"h8c://desk/%s#id13"},
					{"title":"被取代受保护便签","decision":"被外部有效便签取代","human_quote":%q,"kind":"decision","status_tag":"decided","domain":"work","occurred_at":%d,"anchors":["h8c://desk/%s#id13"],"authority_anchor":"h8c://desk/%s#id13"}
				],"rule_updates":[],"marks":[]}`,
				stage0Quote, day2Ms, key, key, stage0Quote, day2Ms, key, key, stage0Quote, day2Ms, key, key))}, nil
		default:
			return llm.Response{ModelID: "fake-llm", RawJSON: []byte(fmt.Sprintf(
				`{"notes":[{"title":"昨日核心定论","decision":%q,"human_quote":%q,"kind":"decision","status_tag":"decided","domain":"work","occurred_at":%d,"anchors":["h8c://desk/%s#id1"],"authority_anchor":"h8c://desk/%s#id1"}],"rule_updates":[],"marks":[]}`,
				prefixQuote, prefixQuote, day1Ms, key, key))}, nil
		}
	}}

	// 1. Day 1: compile segment 0 (seq 0..1) and fold Day 1 L0.
	if res1, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{NowMs: day1Ms + 50*60_000, Reader: fs, Generator: gen}); err != nil || res1.EpisodesCompiled != 1 || res1.TrunkL0Folded != 1 {
		t.Fatalf("run 1: res=%+v err=%v", res1, err)
	}
	var day1L0ID string
	env.WithWriter(func(w *store.Writer) {
		if err := w.DB().QueryRowContext(ctx, `SELECT id FROM trunk_nodes WHERE level=0 AND day_local='2026-12-10' AND superseded_by IS NULL`).Scan(&day1L0ID); err != nil {
			t.Fatal(err)
		}
	})

	// 2. Day 2 inside 45m quiet window: Stage 0 binds #id3 immediately, Stage 1 skips.
	fs.Messages["n40/"+key] = append(fs.Messages["n40/"+key], h8cMsg(key, 3, 2, day2Ms, "user", stage0Quote+"，先记一笔。"))
	enqueueNoteOp(t, env, outbox.Op{OpID: fixtureID("op_fork_stage0_tail"), NodeID: "n40", SessionKey: key, CreatedAt: day2Ms + 1000, HumanQuote: stage0Quote},
		outbox.NotePayload{Title: "静默窗尾段拍板", Decision: stage0Quote}, day2Ms+1000)
	addRecordCall(t, env.Paths, fs, "op_fork_stage0_tail", key)
	fs.Candidates[0].UpdatedAtMs = day2Ms + 1000
	if res2, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{NowMs: day2Ms + 5*60_000, Reader: fs, Generator: gen}); err != nil || res2.Stage0Applied != 1 || res2.EpisodesCompiled != 0 {
		t.Fatalf("run 2: res=%+v err=%v", res2, err)
	}

	// 3. Shift rowids +10 (id11..14), compile ep1, and protect two Day 2 notes via thread & superseding note.
	for i := range fs.Messages["n40/"+key] {
		fs.Messages["n40/"+key][i].ID += 10
		fs.Messages["n40/"+key][i].Anchor = fmt.Sprintf("h8c://desk/%s#id%d", key, fs.Messages["n40/"+key][i].ID)
	}
	if res3, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{NowMs: day2Ms + 50*60_000, Reader: fs, Generator: gen}); err != nil || res3.EpisodesCompiled != 1 || res3.NotesInserted != 3 {
		t.Fatalf("run 3: res=%+v err=%v", res3, err)
	}
	env.Seed(func(tx *sql.Tx) {
		var protectedTailID, supersededTailID string
		_ = tx.QueryRowContext(ctx, `SELECT id FROM event_notes WHERE title='受保护尾段便签'`).Scan(&protectedTailID)
		_ = tx.QueryRowContext(ctx, `SELECT id FROM event_notes WHERE title='被取代受保护便签'`).Scan(&supersededTailID)
		if _, err := store.InsertThread(ctx, tx, env.Config, store.ThreadInput{
			ID: "th_protect_tail", Domain: "work", Curiosity: "keep cited tail note", Expectation: "active", FalsifyIf: "retracted",
			Heat: 0.7, Anchors: []string{"note://" + protectedTailID}, OpenedAt: day2Ms + 51*60_000,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.InsertEventNote(ctx, tx, env.Config, store.EventNoteInput{
			OccurredAt: day2Ms + 52*60_000, SealedAt: day2Ms + 52*60_000, Scope: "workspace:general", Domain: "work",
			Kind: "decision", StatusTag: "decided", ActorKind: "human", Title: "外部取代便签", Decision: "延续并修订尾段决定",
			Anchors: []string{"cli://desk@t100"}, AuthorityAnchor: "cli://desk@t100", SupersedesID: supersededTailID,
		}); err != nil {
			t.Fatal(err)
		}
	})

	// 4. Shift rowids +10 again (id21..24) and rewrite tail seq 2..3 to silent messages.
	for i := range 2 {
		fs.Messages["n40/"+key][i].ID += 10
		fs.Messages["n40/"+key][i].Anchor = fmt.Sprintf("h8c://desk/%s#id%d", key, fs.Messages["n40/"+key][i].ID)
	}
	fs.Messages["n40/"+key][2] = h8cMsg(key, 23, 2, day2Ms+3600_000, "user", "[AgentRelay] periodic check")
	fs.Messages["n40/"+key][3] = h8cMsg(key, 24, 3, day2Ms+3601_000, "assistant", "ok")
	fs.Candidates[0].UpdatedAtMs = day2Ms + 3601_000

	extractBefore := extractCalls
	if _, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{NowMs: day2Ms + 2*3600_000, Reader: fs, Generator: gen}); err != nil || extractCalls != extractBefore {
		t.Fatalf("run 4 (silent tail rewrite): extractDelta=%d err=%v", extractCalls-extractBefore, err)
	}
	env.WithWriter(func(w *store.Writer) {
		db := w.DB()
		checkRow(t, db, `SELECT id FROM trunk_nodes WHERE level=0 AND day_local='2026-12-10' AND superseded_by IS NULL`, day1L0ID)
		for _, title := range []string{"昨日核心定论", "受保护尾段便签", "被取代受保护便签"} {
			checkRow(t, db, fmt.Sprintf(`SELECT retracted FROM event_notes WHERE title='%s'`, title), "0")
		}
		for _, title := range []string{"静默窗尾段拍板", "可撤回尾段便签"} {
			checkRow(t, db, fmt.Sprintf(`SELECT retracted, retracted_reason FROM event_notes WHERE title='%s'`, title), "1", "source_rewritten")
		}
	})
	if rec, err := env.Reader().Recall(ctx, spine.RecallRequest{Query: "静默窗尾段拍板", WorkspaceScope: "repo:acme/sync-bus", NowMs: day2Ms + 2*3600_000}); err != nil || len(rec.Notes) != 0 {
		t.Fatalf("expected retracted Stage 0 tail note hidden from Recall, got %+v err=%v", rec.Notes, err)
	}

	// 5. Rewrite tail into a new decision (extracts ONLY tail with prefix in PRIOR_CONTEXT), then truncate tail.
	fs.Messages["n40/"+key][2] = h8cMsg(key, 23, 2, day2Ms+7200_000, "user", "现在定下来改为新版尾段结论并只重提尾段，历史段不要动。")
	fs.Candidates[0].UpdatedAtMs = day2Ms + 7200_000
	if res5, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{NowMs: day2Ms + 3*3600_000, Reader: fs, Generator: gen}); err != nil || res5.EpisodesCompiled != 1 || extractCalls != extractBefore+1 {
		t.Fatalf("run 5: res=%+v err=%v", res5, err)
	}
	priorPart, transcriptPart, _ := strings.Cut(lastExtractPrompt, "## EPISODE TRANSCRIPT")
	if !strings.Contains(priorPart, "#id21 ") || strings.Contains(transcriptPart, "#id21 ") || !strings.Contains(transcriptPart, "#id23 ") {
		t.Fatalf("expected intact seg 0 only in PRIOR_CONTEXT and seg 1 in EPISODE TRANSCRIPT")
	}

	fs.Messages["n40/"+key] = fs.Messages["n40/"+key][:2]
	fs.Candidates[0].UpdatedAtMs, fs.Candidates[0].MessageCount = day2Ms+7300_000, 2
	if _, err := compile.Run(ctx, env.Paths, env.Config, compile.Options{NowMs: day2Ms + 4*3600_000, Reader: fs, Generator: gen}); err != nil {
		t.Fatalf("run 6 (tail truncation): %v", err)
	}
	env.WithWriter(func(w *store.Writer) {
		checkRow(t, w.DB(), fmt.Sprintf(`SELECT COUNT(*) FROM episodes WHERE session_key='%s'`, key), "1")
		checkRow(t, w.DB(), `SELECT retracted FROM event_notes WHERE title='新版尾段结论'`, "1")
	})
}
