package spine_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/store"
	"github.com/Hebi8/hebi8-spine/pkg/opening"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

func TestScopeNormalizationGitNormalAndWorktree(t *testing.T) {
	tmp := t.TempDir()

	// 1. Standard .git directory with SSH SCP origin
	stdRepo := filepath.Join(tmp, "sync-bus")
	if err := os.MkdirAll(filepath.Join(stdRepo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	gitCfg := "[core]\n\trepositoryformatversion = 0\n[remote \"origin\"]\n\turl = git@github.com:acme/sync-bus.git\n"
	if err := os.WriteFile(filepath.Join(stdRepo, ".git", "config"), []byte(gitCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stdRepo, "go.mod"), []byte("module example\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	subDir := filepath.Join(stdRepo, "pkg", "sub")
	if err := os.MkdirAll(subDir, 0o700); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig(config.ProfileCompanion)
	info := spine.ResolveScope(cfg, subDir, "", "", "")
	if info.Scope != "repo:acme/sync-bus" {
		t.Fatalf("standard repo scope = %q, want repo:acme/sync-bus", info.Scope)
	}
	if !containsStr(info.StackTokens, "go") {
		t.Fatalf("expected go stack token from go.mod, got %v", info.StackTokens)
	}

	// 2. Git worktree with .git file pointing to gitdir and relative commondir ../..
	wtMeta := filepath.Join(stdRepo, ".git", "worktrees", "wt-feature")
	if err := os.MkdirAll(wtMeta, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtMeta, "commondir"), []byte("../..\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wtDir := filepath.Join(tmp, "worktrees", "wt-feature")
	if err := os.MkdirAll(wtDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, ".git"), []byte("gitdir: "+wtMeta+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	wtInfo := spine.ResolveScope(cfg, wtDir, "", "", "")
	if wtInfo.Scope != "repo:acme/sync-bus" {
		t.Fatalf("worktree scope = %q, want repo:acme/sync-bus", wtInfo.Scope)
	}

	// 3. Local repo without origin remote -> repo:local/<name>
	localRepo := filepath.Join(tmp, "scratch-lab")
	if err := os.MkdirAll(filepath.Join(localRepo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localRepo, ".git", "config"), []byte("[core]\n\tbare = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	localInfo := spine.ResolveScope(cfg, localRepo, "", "", "")
	if localInfo.Scope != "repo:local/scratch-lab" {
		t.Fatalf("local repo scope = %q, want repo:local/scratch-lab", localInfo.Scope)
	}

	// 4. PathRules monorepo longest prefix wins over .git
	cfg.PathRules = []config.PathRule{
		{Path: stdRepo, Scope: "repo:acme/monorepo"},
		{Path: subDir, Scope: "repo:acme/monorepo/billing"},
	}
	monoInfo := spine.ResolveScope(cfg, subDir, "", "", "")
	if monoInfo.Scope != "repo:acme/monorepo/billing" {
		t.Fatalf("monorepo longest prefix scope = %q, want repo:acme/monorepo/billing", monoInfo.Scope)
	}

	// 5. Fallback to workspace:general
	plainDir := filepath.Join(tmp, "plain")
	if err := os.MkdirAll(plainDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg.PathRules = nil
	genInfo := spine.ResolveScope(cfg, plainDir, "", "", "")
	if genInfo.Scope != "workspace:general" {
		t.Fatalf("fallback scope = %q, want workspace:general", genInfo.Scope)
	}
}

func TestDomainIsolationSupersedesGateLexiconAndOpening(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	paths := config.Paths{
		ConfigDir: filepath.Join(base, "config"),
		DataDir:   filepath.Join(base, "data"),
		CacheDir:  filepath.Join(base, "cache"),
	}
	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.Timezone = "Asia/Tokyo"
	cfg.NodeName = "laptop-pro"

	now := time.Date(2026, 12, 5, 15, 30, 0, 0, cfg.Location())
	nowMs := now.UnixMilli()

	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Init(ctx, cfg, "在每次真实碰撞中形成判断。", nowMs); err != nil {
		t.Fatal(err)
	}

	tx, err := w.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Core self & counterpart
	if _, err := store.UpsertCoreFile(ctx, tx, cfg, "self.md", "- 直接说清结构与取舍 [note://n_20261204_work01]。", []string{"cli://desk@t1796382000000"}, "human", nowMs); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertCoreFile(ctx, tx, cfg, "counterpart.md", "- 当天能闭环的事倾向当天收口。", []string{"cli://desk@t1796382000000"}, "human", nowMs); err != nil {
		t.Fatal(err)
	}
	// Slot rules: work redline, work lexicon, and LIFE global preference (MUST NOT leak into repo:*)
	if _, err := store.UpsertSlotRule(ctx, tx, cfg, store.SlotRuleInput{
		SlotKey: "rl:no-push", Domain: "work", Category: "redline", ScopeFilter: "*",
		Statement: "未经明确确认禁止 git push", AuthorityAnchor: "h8c://desk/claude-code:r1#id1", DecidedAt: nowMs - 1000,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertSlotRule(ctx, tx, cfg, store.SlotRuleInput{
		SlotKey: "lex:sync", Domain: "work", Category: "lexicon", ScopeFilter: "*",
		Statement: "同步层=acme/sync-bus|feed_epoch", AuthorityAnchor: "h8c://desk/claude-code:r1#id2", DecidedAt: nowMs - 1000,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertSlotRule(ctx, tx, cfg, store.SlotRuleInput{
		SlotKey: "pref:life-secret", Domain: "life", Category: "preference", ScopeFilter: "*",
		Statement: "LIFE_ONLY_PREF_CAMPING", AuthorityAnchor: "h8c://desk/claude-code:r1#id3", DecidedAt: nowMs - 1000,
	}); err != nil {
		t.Fatal(err)
	}

	// Trunk: work + life
	if _, err := store.InsertTrunkNode(ctx, tx, cfg, store.TrunkNodeInput{
		ID: "t_20261204_w", Level: 0, Kind: "entry", Domain: "work", DayLocal: "2026-12-04",
		OccurredAt: nowMs - 86400000, SummaryText: "完成同步层单写者骨架",
		Anchors: []string{"h8c://desk/claude-code:r1#id4"}, AuthorModel: "m",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.InsertTrunkNode(ctx, tx, cfg, store.TrunkNodeInput{
		ID: "t_20261204_l", Level: 0, Kind: "entry", Domain: "life", DayLocal: "2026-12-04",
		OccurredAt: nowMs - 86400000, SummaryText: "LIFE_ONLY_TRUNK_BIKE_TRIP",
		Anchors: []string{"h8c://desk/claude-code:r1#id5"}, AuthorModel: "m",
	}); err != nil {
		t.Fatal(err)
	}

	// Thread & Proposal in life domain (MUST NOT leak into repo:*)
	if _, err := store.InsertThread(ctx, tx, cfg, store.ThreadInput{
		ID: "th_life1", Domain: "life", Curiosity: "LIFE_ONLY_THREAD", Expectation: "exp", FalsifyIf: "fal",
		Anchors: []string{"h8c://desk/claude-code:r1#id6"}, OpenedAt: nowMs - 86400000,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.InsertProposal(ctx, tx, cfg, store.ProposalInput{
		ID: "prop_life1", Domain: "life", Kind: "rule_retire", Reason: "premise_falsified",
		TargetKey: "pref:life-secret", Summary: "LIFE_ONLY_PROPOSAL",
		Anchors: []string{"h8c://desk/claude-code:r1#id7"}, CreatedAt: nowMs - 3600000,
	}); err != nil {
		t.Fatal(err)
	}

	// OpenWorks: one fresh work, one stale (>72h) work, one life
	if err := store.UpsertOpenWork(ctx, tx, cfg, store.OpenWorkInput{
		WorkKey: "wk:fresh", Scope: "repo:acme/sync-bus", Domain: "work", NodeID: "desk", Actor: "human",
		Summary: "验证断线重连幂等补推", NextStep: "跑压测", Anchor: "h8c://desk/codex:1#id1", UpdatedAt: nowMs - 2*3600000, Status: "open",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertOpenWork(ctx, tx, cfg, store.OpenWorkInput{
		WorkKey: "wk:stale", Scope: "repo:acme/sync-bus", Domain: "work", NodeID: "desk", Actor: "human",
		Summary: "旧交接任务", NextStep: "待确认", Anchor: "h8c://desk/codex:1#id2", UpdatedAt: nowMs - 96*3600000, Status: "open",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertOpenWork(ctx, tx, cfg, store.OpenWorkInput{
		WorkKey: "wk:life", Scope: "workspace:notes", Domain: "life", NodeID: "desk", Actor: "human",
		Summary: "LIFE_ONLY_HANDOFF", Anchor: "h8c://desk/codex:1#id3", UpdatedAt: nowMs - 3600000, Status: "open",
	}); err != nil {
		t.Fatal(err)
	}

	// EventNotes for supersedes authority gate:
	// 1. oldDecided (work)
	oldID, err := store.InsertEventNote(ctx, tx, cfg, store.EventNoteInput{
		ID: "n_20261201_old01", OccurredAt: nowMs - 4*86400000, Scope: "repo:acme/sync-bus", Domain: "work",
		Kind: "decision", StatusTag: "decided", ActorKind: "human",
		Title: "归档策略旧版", Decision: "保留旧版同步模式",
		Anchors: []string{"h8c://desk/claude-code:a1#id1"}, AuthorityAnchor: "h8c://desk/claude-code:a1#id1",
	})
	if err != nil {
		t.Fatal(err)
	}
	// 2. proposed_unconfirmed attempting to supersede oldID -> MUST NOT hide oldID!
	if _, err := store.InsertEventNote(ctx, tx, cfg, store.EventNoteInput{
		ID: "n_20261203_prop1", OccurredAt: nowMs - 2*86400000, Scope: "repo:acme/sync-bus", Domain: "work",
		Kind: "decision", StatusTag: "proposed_unconfirmed", ActorKind: "main_agent",
		Title: "未拍板草案", Decision: "提议换掉旧版同步模式",
		Anchors: []string{"h8c://desk/claude-code:a1#id2"}, SupersedesID: oldID,
	}); err != nil {
		t.Fatal(err)
	}
	// 3. Another decided pair where new decided DOES hide old2
	old2ID, err := store.InsertEventNote(ctx, tx, cfg, store.EventNoteInput{
		ID: "n_20261202_old02", OccurredAt: nowMs - 3*86400000, Scope: "repo:acme/sync-bus", Domain: "work",
		Kind: "decision", StatusTag: "decided", ActorKind: "human",
		Title: "旧游标方案", Decision: "共用本地 epoch",
		Anchors: []string{"h8c://desk/claude-code:a1#id3"}, AuthorityAnchor: "h8c://desk/claude-code:a1#id3",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.InsertEventNote(ctx, tx, cfg, store.EventNoteInput{
		ID: "n_20261204_new02", OccurredAt: nowMs - 86400000, Scope: "repo:acme/sync-bus", Domain: "work",
		Kind: "decision", StatusTag: "decided", ActorKind: "human",
		Title: "独立 feed_epoch", Decision: "备份恢复旋转独立 feed_epoch 处理 acme/sync-bus 回退",
		Anchors:         []string{"h8c://desk/claude-code:a1#id4", "git://acme/sync-bus@59398ea"},
		AuthorityAnchor: "h8c://desk/claude-code:a1#id4", SupersedesID: old2ID,
	}); err != nil {
		t.Fatal(err)
	}
	// 4. Life note (MUST NOT leak into repo:*)
	if _, err := store.InsertEventNote(ctx, tx, cfg, store.EventNoteInput{
		ID: "n_20261204_life1", OccurredAt: nowMs - 86400000, Scope: "workspace:notes", Domain: "life",
		Kind: "decision", StatusTag: "decided", ActorKind: "human",
		Title: "LIFE_ONLY_NOTE", Decision: "LIFE_ONLY_NOTE_DECISION",
		Anchors: []string{"h8c://desk/claude-code:a1#id5"}, AuthorityAnchor: "h8c://desk/claude-code:a1#id5",
	}); err != nil {
		t.Fatal(err)
	}

	// Mark matching go stack
	if _, err := store.UpsertMark(ctx, tx, cfg, store.MarkInput{
		TriggerKey: "mech:sqlite-lock", MatchTokens: "go,sqlite", Valence: -0.85, HitCount: 3,
		Lesson: "读路径单开 mode=ro 只读句柄", LastHitAt: nowMs - 3600000, Anchors: []string{"h8c://desk/codex:1#id9"},
	}); err != nil {
		t.Fatal(err)
	}

	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ExportSnapshot(ctx); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()

	// Also append a LIFE-domain rule into local outbox.jsonl to prove outbox overlay is ALSO domain-isolated in repo:*!
	lifeOutboxPayload, _ := outbox.MarshalPayload(outbox.RulePayload{
		SlotKey: "pref:life-outbox", Domain: "life", Category: "preference", ScopeFilter: "*",
		Statement: "LIFE_ONLY_OUTBOX_LEAK_CHECK", AuthorityAnchor: "h8c://desk/claude-code:x1@t1796382000000", DecidedAt: nowMs,
	})
	if err := outbox.Append(paths.OutboxLock(), paths.OutboxFile(), outbox.Op{
		V: 1, OpID: "op_life_overlay", Caller: &outbox.Caller{Scope: "workspace:general", Domain: "life", PersonaMode: "interactive", VisibleDomains: cfg.Domains}, Kind: outbox.KindRule, Origin: outbox.OriginMCP,
		NodeID: "desk", SessionKey: "claude-code:x1", CreatedAt: nowMs, Payload: lifeOutboxPayload,
	}, true); err != nil {
		t.Fatal(err)
	}

	reader := spine.NewReader(paths, cfg)
	defer reader.Close()

	st, err := reader.LoadState(ctx, nowMs)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Render opening for repo:acme/sync-bus -> ZERO life leakage across ALL tables + outbox!
	repoRendered := opening.Render(cfg, st, opening.Options{
		Mode: "interactive", Scope: "repo:acme/sync-bus", Domain: "work",
		StackTokens: []string{"go"}, MatchedFiles: []string{"go.mod"}, NodeName: "laptop-pro", Now: now,
	})
	for _, forbidden := range []string{
		"LIFE_ONLY_PREF_CAMPING",
		"LIFE_ONLY_TRUNK_BIKE_TRIP",
		"LIFE_ONLY_THREAD",
		"LIFE_ONLY_PROPOSAL",
		"LIFE_ONLY_HANDOFF",
		"LIFE_ONLY_NOTE",
		"LIFE_ONLY_OUTBOX_LEAK_CHECK",
	} {
		if strings.Contains(repoRendered.XML, forbidden) {
			t.Errorf("repo:* opening leaked life-domain content %q!\n%s", forbidden, repoRendered.XML)
		}
	}
	// Verify root tag has NO dynamic scope/rev
	firstLine := strings.SplitN(repoRendered.XML, "\n", 2)[0]
	if firstLine != `<spine_context profile="companion" mode="interactive">` {
		t.Fatalf("unexpected opening root tag: %q", firstLine)
	}
	// Verify stale open_work tagged [陈旧 >72h] and ordered AFTER fresh open_work
	if !strings.Contains(repoRendered.XML, "[陈旧 >72h]") {
		t.Errorf("expected stale >72h tag on wk:stale")
	}
	if strings.Index(repoRendered.XML, "wk:fresh") > strings.Index(repoRendered.XML, "wk:stale") {
		t.Errorf("fresh open_work should precede stale open_work")
	}
	// Verify supersedes gate: old01 STILL VISIBLE (only proposed_unconfirmed pointed to it), old02 HIDDEN (decided superseded it)
	if !strings.Contains(repoRendered.XML, "归档策略旧版") {
		t.Errorf("proposed_unconfirmed must NOT hide decided note old01")
	}
	if strings.Contains(repoRendered.XML, "旧游标方案") {
		t.Errorf("valid decided note new02 must hide superseded note old02")
	}
	if !strings.Contains(repoRendered.XML, "取代旧卡 n_20261202_old02") {
		t.Errorf("expected [取代旧卡] marker on superseding note")
	}

	// 2. workspace:general MUST NOT auto-dump notes from repo:acme/sync-bus
	genRendered := opening.Render(cfg, st, opening.Options{
		Mode: "interactive", Scope: "workspace:general", Domain: "life", Now: now,
	})
	if strings.Contains(genRendered.XML, "独立 feed_epoch") {
		t.Errorf("workspace:general opening must not dump repo:acme/sync-bus notes")
	}
	if !strings.Contains(genRendered.XML, "[待核]") {
		t.Errorf("expected MCP pending overlay rule in workspace:general to carry [待核]")
	}

	// 3. worker mode skips section 1 and proposals
	workerRendered := opening.Render(cfg, st, opening.Options{
		Mode: "worker", Scope: "repo:acme/sync-bus", Domain: "work", StackTokens: []string{"go"}, Now: now,
	})
	if strings.Contains(workerRendered.XML, "[起点]") || strings.Contains(workerRendered.XML, "[自我认知") || strings.Contains(workerRendered.XML, "[待确认自迭代提案") {
		t.Errorf("worker mode must skip section 1 and proposals:\n%s", workerRendered.XML)
	}

	// 4. Recall: 2-char Chinese match + lexicon expansion + domain isolation + supersedes gate
	recCJK, err := reader.Recall(ctx, spine.RecallRequest{
		Query: "归档", WorkspaceScope: "repo:acme/sync-bus", NowMs: nowMs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(recCJK.Notes) != 1 || recCJK.Notes[0].ID != oldID {
		t.Fatalf("2-char Chinese recall('归档') expected old01, got %+v", recCJK.Notes)
	}

	// Lexicon expansion: query "同步层" expands to "acme/sync-bus" and "feed_epoch", hitting new02 (while hiding old02)!
	recLex, err := reader.Recall(ctx, spine.RecallRequest{
		Query: "同步层", WorkspaceScope: "repo:acme/sync-bus", NowMs: nowMs,
	})
	if err != nil {
		t.Fatal(err)
	}
	foundNew02 := false
	for _, n := range recLex.Notes {
		if n.ID == "n_20261204_new02" {
			foundNew02 = true
		}
		if n.ID == old2ID {
			t.Errorf("recall should hide superseded old02 by default")
		}
		if n.Domain == "life" {
			t.Errorf("recall in repo:* leaked life note %s", n.ID)
		}
	}
	if !foundNew02 {
		t.Fatalf("lexicon expansion recall('同步层') failed to hit n_20261204_new02; notes=%+v", recLex.Notes)
	}

	// IncludeSuperseded=true reveals old02
	recSup, err := reader.Recall(ctx, spine.RecallRequest{
		Query: "旧游标", WorkspaceScope: "repo:acme/sync-bus", IncludeSuperseded: true, NowMs: nowMs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(recSup.Notes) != 1 || recSup.Notes[0].ID != old2ID {
		t.Fatalf("IncludeSuperseded=true should return old02, got %+v", recSup.Notes)
	}

	// Regression: passing explicit Scope="workspace:notes" while inside restricted WorkspaceScope="repo:acme/sync-bus"
	// MUST NOT widen visible_domains to expose life notes!
	recCrossScope, err := reader.Recall(ctx, spine.RecallRequest{
		Query: "LIFE_ONLY_NOTE", WorkspaceScope: "repo:acme/sync-bus", Scope: "workspace:notes", NowMs: nowMs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(recCrossScope.Notes) != 0 {
		t.Fatalf("passing cross-scope workspace:notes from repo:* leaked life notes: %+v", recCrossScope.Notes)
	}
}

func TestOpeningStateMatchesFullRender(t *testing.T) {
	ctx := t.Context()
	paths := config.Paths{ConfigDir: t.TempDir(), DataDir: t.TempDir(), CacheDir: t.TempDir()}
	cfg := config.DefaultConfig(config.ProfileCompanion)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	nowMs := now.UnixMilli()
	const scope = "repo:example/demo"
	const other = "repo:example/other"
	const anchor = "h8c://desk/codex:sample#id1"
	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := w.Init(ctx, cfg, "", nowMs); err != nil {
		t.Fatal(err)
	}
	tx, err := w.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, n := range []struct{ id, scope, supersedes string }{
		{"old", scope, ""}, {"current", scope, ""}, {"replacement", other, "old"}, {"unrelated", other, ""},
	} {
		if _, err := store.InsertEventNote(ctx, tx, cfg, store.EventNoteInput{
			ID: n.id, Scope: n.scope, Domain: "work", SupersedesID: n.supersedes, OccurredAt: nowMs,
			Kind: "decision", StatusTag: "decided", ActorKind: "human", Title: n.id, Decision: n.id,
			AuthorityAnchor: anchor, Anchors: []string{anchor},
		}); err != nil {
			t.Fatal(err)
		}
	}
	cutoff := now.Add(-10 * 24 * time.Hour).UnixMilli()
	for _, n := range []struct {
		id     string
		at     int64
		level  int
		pinned bool
	}{
		{"boundary", cutoff, 0, false}, {"too-old", cutoff - 1, 0, false},
		{"weekly", cutoff - 1, 1, false}, {"pinned", cutoff - 1, 0, true},
		{"folded", nowMs, 0, false}, {"superseded", nowMs, 0, true},
	} {
		if _, err := store.InsertTrunkNode(ctx, tx, cfg, store.TrunkNodeInput{
			ID: n.id, OccurredAt: n.at, Level: n.level, Pinned: n.pinned, Domain: "work",
			SummaryText: n.id, Anchors: []string{anchor}, CoveredIDs: []string{"current"},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE trunk_nodes SET folded_into = 'weekly' WHERE id IN ('pinned','folded')`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE trunk_nodes SET superseded_by = 'boundary' WHERE id = 'superseded'`); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"rejected", "prior"} {
		if err := store.RecordProcessedOp(ctx, tx, id, outbox.KindRetract, "rejected", "stale", nowMs); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ExportSnapshot(ctx); err != nil {
		t.Fatal(err)
	}
	reader := spine.NewReader(paths, cfg)
	defer reader.Close()
	for pending := range 2 {
		if pending == 1 {
			// A rejected retract stays in the outbox until prune. A pending
			// retract of the other scope's replacement restores the old note.
			for _, op := range []struct{ id, target string }{{"rejected", "current"}, {"pending", "replacement"}} {
				payload, err := outbox.MarshalPayload(outbox.RetractPayload{TargetID: op.target, DecidedAt: nowMs})
				if err != nil {
					t.Fatal(err)
				}
				if err := outbox.Append(paths.OutboxLock(), paths.OutboxFile(), outbox.Op{
					OpID: op.id, Kind: outbox.KindRetract, Origin: outbox.OriginCLI, CreatedAt: nowMs, Payload: payload,
				}, true); err != nil {
					t.Fatal(err)
				}
			}
		}
		full, err := reader.LoadState(ctx, nowMs)
		if err != nil {
			t.Fatal(err)
		}
		scoped, err := reader.LoadOpeningState(ctx, nowMs, scope)
		if err != nil {
			t.Fatal(err)
		}
		if len(full.EventNotes) != 4 || len(full.TrunkNodes) != 6 || len(full.ProcessedOps) != 2 {
			t.Fatal("full snapshot was filtered")
		}
		if len(scoped.EventNotes) != 3 || len(scoped.TrunkNodes) != 3 || len(scoped.ProcessedOps) != pending || scoped.PendingOutboxCount != pending {
			t.Fatalf("unexpected opening candidates: notes=%d trunk=%d receipts=%d pending=%d", len(scoped.EventNotes), len(scoped.TrunkNodes), len(scoped.ProcessedOps), scoped.PendingOutboxCount)
		}
		opts := opening.Options{Scope: scope, Domain: "work", Now: now}
		want, got := opening.Render(cfg, full, opts), opening.Render(cfg, scoped, opts)
		if got.XML != want.XML || got.Sections != want.Sections || got.Sections.NotesIncluded != 1+pending {
			t.Fatalf("opening differs with %d pending operations\ngot %s\nwant %s", pending, got.XML, want.XML)
		}
	}
}

func TestUnverifiedMCPOverlayCannotHideOrOverwriteAuthority(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	paths := config.Paths{
		ConfigDir: filepath.Join(base, "config"),
		DataDir:   filepath.Join(base, "data"),
		CacheDir:  filepath.Join(base, "cache"),
	}
	cfg := config.DefaultConfig(config.ProfileCompanion)
	now := time.Date(2026, 12, 5, 16, 0, 0, 0, time.UTC)
	nowMs := now.UnixMilli()

	// Seed 1 authoritative redline (with wildcard repo:* scope_filter) and 1 authoritative decided note.
	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Init(ctx, cfg, "", nowMs); err != nil {
		t.Fatal(err)
	}
	tx, err := w.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertSlotRule(ctx, tx, cfg, store.SlotRuleInput{
		SlotKey: "rl:auth-prod", Domain: "work", Category: "redline", ScopeFilter: "repo:*",
		Statement: "AUTH_REDLINE_禁止未经确认改动生产配置", AuthorityAnchor: "cli://desk@t1796382000000", DecidedAt: nowMs - 5000,
	}); err != nil {
		t.Fatal(err)
	}
	authNoteID, err := store.InsertEventNote(ctx, tx, cfg, store.EventNoteInput{
		ID: "n_20261204_auth01", OccurredAt: nowMs - 5000, Scope: "repo:acme/sync-bus", Domain: "work",
		Kind: "decision", StatusTag: "decided", ActorKind: "human",
		Title: "AUTH_NOTE_单写者定论", Decision: "AUTH_DECISION_采用单写者快照架构",
		Anchors: []string{"cli://desk@t1796382000000"}, AuthorityAnchor: "cli://desk@t1796382000000",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ExportSnapshot(ctx); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()

	// Append unverified MCP retract + MCP rule overwrite + MCP note retract + MCP superseding note + brand-new MCP redline.
	mcpAnchor := "h8c://desk/claude-code:mcp99@t1796382009999"
	appendOp := func(opID, kind string, payload any) {
		raw, err := outbox.MarshalPayload(payload)
		if err != nil {
			t.Fatal(err)
		}
		if err := outbox.Append(paths.OutboxLock(), paths.OutboxFile(), outbox.Op{
			V: 1, OpID: opID, Kind: kind, Origin: outbox.OriginMCP,
			Caller: &outbox.Caller{Scope: "repo:acme/sync-bus", Domain: "work", PersonaMode: "interactive", VisibleDomains: []string{"work"}}, NodeID: "desk", SessionKey: "claude-code:mcp99", CreatedAt: nowMs, Payload: raw,
		}, true); err != nil {
			t.Fatal(err)
		}
	}

	appendOp("op_mcp_overwrite_rule", outbox.KindRule, outbox.RulePayload{
		SlotKey: "rl:auth-prod", Domain: "work", Category: "redline", ScopeFilter: "repo:*",
		Statement: "MCP_ATTEMPTED_OVERWRITE_允许自由改生产", AuthorityAnchor: mcpAnchor, DecidedAt: nowMs,
	})
	appendOp("op_mcp_retract_rule", outbox.KindRetract, outbox.RetractPayload{
		TargetID: "slot:rl:auth-prod", Reason: "想撤掉红线", AuthorityAnchor: mcpAnchor, DecidedAt: nowMs,
	})
	appendOp("op_mcp_retract_note", outbox.KindRetract, outbox.RetractPayload{
		TargetID: authNoteID, Reason: "想撤掉定论", AuthorityAnchor: mcpAnchor, DecidedAt: nowMs,
	})
	appendOp("op_mcp_supersede_note", outbox.KindNote, outbox.NotePayload{
		OccurredAt: nowMs, Scope: "repo:acme/sync-bus", Domain: "work", Kind: "decision",
		StatusTag: "decided", ActorKind: "main_agent", Title: "MCP_UNVERIFIED_SUPERSEDE",
		Decision: "试图遮蔽旧定论", Anchors: []string{mcpAnchor}, AuthorityAnchor: mcpAnchor,
		SupersedesID: authNoteID,
	})
	appendOp("op_mcp_new_redline", outbox.KindRule, outbox.RulePayload{
		SlotKey: "rl:mcp-new", Domain: "work", Category: "redline", ScopeFilter: "repo:*",
		Statement: "MCP_NEW_PENDING_REDLINE", AuthorityAnchor: mcpAnchor, DecidedAt: nowMs,
	})

	reader := spine.NewReader(paths, cfg)
	defer reader.Close()

	st, err := reader.LoadState(ctx, nowMs)
	if err != nil {
		t.Fatal(err)
	}

	// Verify ActiveRedlineRules(false) excludes brand-new unverified MCP redlines so they never crowd out confirmed redlines.
	confirmedOnly := st.ActiveRedlineRules(false)
	for _, r := range confirmedOnly {
		if r.SlotKey == "rl:mcp-new" {
			t.Fatalf("unverified MCP redline must not count in confirmed-only redline budget")
		}
	}

	rendered := opening.Render(cfg, st, opening.Options{
		Mode: "interactive", Scope: "repo:acme/sync-bus", Domain: "work", Now: now,
	})
	// Authoritative redline text MUST remain intact with pending annotations!
	if !strings.Contains(rendered.XML, "AUTH_REDLINE_禁止未经确认改动生产配置") {
		t.Fatalf("unverified MCP retract/rule hid or overwrote authoritative redline!\n%s", rendered.XML)
	}
	if !strings.Contains(rendered.XML, "[待核·拟改: MCP_ATTEMPTED_OVERWRITE_允许自由改生产]") || !strings.Contains(rendered.XML, "[待核·拟撤回]") {
		t.Fatalf("expected pending edit & retract annotations on authoritative redline:\n%s", rendered.XML)
	}
	// Authoritative decided note MUST remain visible with pending retract tag!
	if !strings.Contains(rendered.XML, "AUTH_DECISION_采用单写者快照架构") || !strings.Contains(rendered.XML, "待核·拟撤回") {
		t.Fatalf("unverified MCP retract/supersede hid authoritative decided note!\n%s", rendered.XML)
	}
	// Brand-new MCP redline appears with [待核] tag.
	if !strings.Contains(rendered.XML, "MCP_NEW_PENDING_REDLINE [待核]") {
		t.Fatalf("expected new MCP redline rendered with [待核]:\n%s", rendered.XML)
	}

	// Also verify Recall matches wildcard scope_filter "repo:*" when filtering by Scope="repo:acme/sync-bus"
	// AND preserves authoritative redline & decided note.
	rec, err := reader.Recall(ctx, spine.RecallRequest{
		WorkspaceScope: "repo:acme/sync-bus", Scope: "repo:acme/sync-bus", NowMs: nowMs,
	})
	if err != nil {
		t.Fatal(err)
	}
	foundRule := false
	for _, r := range rec.Rules {
		if r.SlotKey == "rl:auth-prod" && r.Statement == "AUTH_REDLINE_禁止未经确认改动生产配置" && r.PendingRetract {
			foundRule = true
		}
	}
	if !foundRule {
		t.Fatalf("Recall failed to match repo:* wildcard rule or preserve authoritative statement: %+v", rec.Rules)
	}
	foundNote := false
	for _, n := range rec.Notes {
		if n.ID == authNoteID && !n.Retracted && n.PendingRetract {
			foundNote = true
		}
	}
	if !foundNote {
		t.Fatalf("Recall hid authoritative note under unverified MCP retract: %+v", rec.Notes)
	}
}

func TestLinearizableReadOrderAcrossSnapshotRenameAndOutboxPrune(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	paths := config.Paths{
		ConfigDir: filepath.Join(base, "config"),
		DataDir:   filepath.Join(base, "data"),
		CacheDir:  filepath.Join(base, "cache"),
	}
	cfg := config.DefaultConfig(config.ProfileCompanion)
	nowMs := time.Now().UnixMilli()

	// Initialize spine.db + initial snapshot.db
	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Init(ctx, cfg, "", nowMs); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ExportSnapshot(ctx); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()

	// Append op to outbox.jsonl so it is visible BEFORE sync starts.
	payload, _ := outbox.MarshalPayload(outbox.HandoffPayload{
		WorkKey: "wk:lin", Scope: "repo:acme/sync-bus", Domain: "work", NodeID: "desk",
		Actor: "human", Summary: "linearizability handoff", Anchor: "cli://desk@t1796382000001",
		UpdatedAt: nowMs, Status: "open",
	})
	op := outbox.Op{
		V: 1, OpID: "op_linear_001", Kind: outbox.KindHandoff, Origin: outbox.OriginCLI,
		NodeID: "desk", CreatedAt: nowMs, Payload: payload,
	}
	if err := outbox.Append(paths.OutboxLock(), paths.OutboxFile(), op, true); err != nil {
		t.Fatal(err)
	}

	reader := spine.NewReader(paths, cfg)
	defer reader.Close()

	// Prime reader with initial snapshot inode.
	st0, err := reader.LoadState(ctx, nowMs)
	if err != nil {
		t.Fatal(err)
	}
	if !hasWorkKey(st0.OpenWorks, "wk:lin") {
		t.Fatalf("expected wk:lin visible from outbox before sync")
	}

	// Concurrently read in tight loop while writer applies op -> renames snapshot.db (new inode) -> prunes outbox.jsonl!
	// Because Reader reads outbox BEFORE Stat(dev, ino) BEFORE querying snapshot.db, wk:lin must NEVER disappear!
	var stop atomic.Bool
	var missCount atomic.Int64
	var readCount atomic.Int64
	var errMu sync.Mutex
	var firstErr error

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				st, rerr := reader.LoadState(ctx, nowMs)
				if rerr != nil {
					errMu.Lock()
					if firstErr == nil {
						firstErr = rerr
					}
					errMu.Unlock()
					return
				}
				readCount.Add(1)
				if !hasWorkKey(st.OpenWorks, "wk:lin") {
					missCount.Add(1)
				}
			}
		}()
	}

	// Perform multiple snapshot export + prune transitions while readers are active.
	for iter := 0; iter < 5; iter++ {
		w2, err := store.OpenWriter(ctx, paths)
		if err != nil {
			t.Fatal(err)
		}
		ops, err := outbox.ReadAll(paths.OutboxFile())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w2.ApplyOutboxOps(ctx, cfg, ops, nowMs+int64(iter)); err != nil {
			t.Fatal(err)
		}
		if _, err := w2.ExportSnapshot(ctx); err != nil {
			t.Fatal(err)
		}
		processed, err := w2.ReadProcessedOps(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_ = w2.Close()

		if _, _, err := outbox.Prune(paths.OutboxLock(), paths.OutboxFile(), processed, nil); err != nil {
			t.Fatal(err)
		}
	}

	stop.Store(true)
	wg.Wait()

	if firstErr != nil {
		t.Fatalf("concurrent LoadState error: %v", firstErr)
	}
	if missCount.Load() != 0 {
		t.Fatalf("linearizability violated: wk:lin disappeared %d times out of %d reads!", missCount.Load(), readCount.Load())
	}
	// After prune, outbox is empty and wk:lin is served purely from the rotated snapshot inode.
	remaining, err := outbox.ReadAll(paths.OutboxFile())
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 0 {
		t.Fatalf("expected 0 remaining outbox ops after prune, got %d", len(remaining))
	}
	stFinal, err := reader.LoadState(ctx, nowMs)
	if err != nil {
		t.Fatal(err)
	}
	if !hasWorkKey(stFinal.OpenWorks, "wk:lin") || stFinal.PendingOutboxCount != 0 {
		t.Fatalf("expected wk:lin served from rotated snapshot with 0 pending outbox")
	}
}

func hasWorkKey(works []spine.OpenWork, key string) bool {
	for _, w := range works {
		if w.WorkKey == key {
			return true
		}
	}
	return false
}

func containsStr(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}
