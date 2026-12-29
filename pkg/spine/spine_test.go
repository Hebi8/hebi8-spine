package spine_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/spinetest"
	"github.com/Hebi8/hebi8-spine/internal/store"
	"github.com/Hebi8/hebi8-spine/pkg/opening"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

func TestScopeNormalizationGitNormalAndWorktree(t *testing.T) {
	t.Parallel()
	env := spinetest.NewEnv(t)

	// 1. Standard .git directory with SSH SCP origin.
	stdRepo := env.MakeGitRepo("sync-bus", "acme/sync-bus")
	if err := os.WriteFile(filepath.Join(stdRepo, "go.mod"), []byte("module example\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	subDir := filepath.Join(stdRepo, "pkg", "sub")
	if err := os.MkdirAll(subDir, 0o700); err != nil {
		t.Fatal(err)
	}

	cfg := env.Config
	info := spine.ResolveScope(cfg, subDir, "", "", "")
	if info.Scope != "repo:acme/sync-bus" {
		t.Fatalf("standard repo scope = %q, want repo:acme/sync-bus", info.Scope)
	}
	if !slices.Contains(info.StackTokens, "go") {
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
	wtDir := filepath.Join(env.Root, "worktrees", "wt-feature")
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

	// 3. Local repo without origin remote -> repo:local/<name>.
	localRepo := env.MakeGitRepo("scratch-lab", "")
	localInfo := spine.ResolveScope(cfg, localRepo, "", "", "")
	if localInfo.Scope != "repo:local/scratch-lab" {
		t.Fatalf("local repo scope = %q, want repo:local/scratch-lab", localInfo.Scope)
	}

	// 4. PathRules monorepo longest prefix wins over .git.
	cfg.PathRules = []config.PathRule{
		{Path: stdRepo, Scope: "repo:acme/monorepo"},
		{Path: subDir, Scope: "repo:acme/monorepo/billing"},
	}
	monoInfo := spine.ResolveScope(cfg, subDir, "", "", "")
	if monoInfo.Scope != "repo:acme/monorepo/billing" {
		t.Fatalf("monorepo longest prefix scope = %q, want repo:acme/monorepo/billing", monoInfo.Scope)
	}

	// 5. Fallback to workspace:general.
	plainDir := filepath.Join(env.Root, "plain")
	if err := os.MkdirAll(plainDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg.PathRules = nil
	genInfo := spine.ResolveScope(cfg, plainDir, "", "", "")
	if genInfo.Scope != "workspace:general" {
		t.Fatalf("fallback scope = %q, want workspace:general", genInfo.Scope)
	}
}

func TestDomainIsolationAndOpeningGates(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env, reader, now, _, _ := seedDomainIsolationFixture(t)
	cfg := env.Config

	st, err := reader.LoadState(ctx, now.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}

	// 1. Render opening for repo:acme/sync-bus -> zero life leakage across all tables + outbox.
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
	firstLine := strings.SplitN(repoRendered.XML, "\n", 2)[0]
	if firstLine != `<spine_context profile="companion" mode="interactive">` {
		t.Fatalf("unexpected opening root tag: %q", firstLine)
	}
	if !strings.Contains(repoRendered.XML, "[陈旧 >72h]") {
		t.Errorf("expected stale >72h tag on wk:stale")
	}
	if strings.Index(repoRendered.XML, "wk:fresh") > strings.Index(repoRendered.XML, "wk:stale") {
		t.Errorf("fresh open_work should precede stale open_work")
	}
	// Supersedes gate: old01 stays visible (only proposed_unconfirmed pointed to it), old02 hidden (decided superseded it).
	if !strings.Contains(repoRendered.XML, "归档策略旧版") {
		t.Errorf("proposed_unconfirmed must NOT hide decided note old01")
	}
	if strings.Contains(repoRendered.XML, "旧游标方案") {
		t.Errorf("valid decided note new02 must hide superseded note old02")
	}
	if !strings.Contains(repoRendered.XML, "取代旧卡 n_20261202_old02") {
		t.Errorf("expected [取代旧卡] marker on superseding note")
	}

	// 2. workspace:general must not auto-dump notes from repo:acme/sync-bus.
	genRendered := opening.Render(cfg, st, opening.Options{
		Mode: "interactive", Scope: "workspace:general", Domain: "life", Now: now,
	})
	if strings.Contains(genRendered.XML, "独立 feed_epoch") {
		t.Errorf("workspace:general opening must not dump repo:acme/sync-bus notes")
	}
	if !strings.Contains(genRendered.XML, "[待核]") {
		t.Errorf("expected MCP pending overlay rule in workspace:general to carry [待核]")
	}

	// 3. worker mode skips section 1 and proposals.
	workerRendered := opening.Render(cfg, st, opening.Options{
		Mode: "worker", Scope: "repo:acme/sync-bus", Domain: "work", StackTokens: []string{"go"}, Now: now,
	})
	if strings.Contains(workerRendered.XML, "[起点]") || strings.Contains(workerRendered.XML, "[自我认知") || strings.Contains(workerRendered.XML, "[待确认自迭代提案") {
		t.Errorf("worker mode must skip section 1 and proposals:\n%s", workerRendered.XML)
	}
}

func TestRecallCJKMatchLexiconSupersedesAndCrossScopeIsolation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	_, reader, now, oldID, old2ID := seedDomainIsolationFixture(t)
	nowMs := now.UnixMilli()

	// 1. 2-char Chinese match.
	recCJK, err := reader.Recall(ctx, spine.RecallRequest{
		Query: "归档", WorkspaceScope: "repo:acme/sync-bus", NowMs: nowMs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(recCJK.Notes) != 1 || recCJK.Notes[0].ID != oldID {
		t.Fatalf("2-char Chinese recall('归档') expected old01, got %+v", recCJK.Notes)
	}

	// 2. Lexicon expansion: "同步层" expands to "acme/sync-bus" and "feed_epoch", hitting new02 while hiding old02 and life.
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

	// 3. IncludeSuperseded=true reveals old02.
	recSup, err := reader.Recall(ctx, spine.RecallRequest{
		Query: "旧游标", WorkspaceScope: "repo:acme/sync-bus", IncludeSuperseded: true, NowMs: nowMs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(recSup.Notes) != 1 || recSup.Notes[0].ID != old2ID {
		t.Fatalf("IncludeSuperseded=true should return old02, got %+v", recSup.Notes)
	}

	// 4. Explicit Scope="workspace:notes" inside restricted WorkspaceScope="repo:acme/sync-bus" must not expose life notes.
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
	t.Parallel()
	ctx := t.Context()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	nowMs := now.UnixMilli()
	const scope = "repo:example/demo"
	const other = "repo:example/other"
	const anchor = "h8c://desk/codex:sample#id1"

	env := spinetest.NewEnv(t, spinetest.WithNowMs(nowMs))
	cfg := env.Config

	env.SeedAndExport(func(tx *sql.Tx) {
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
	})

	reader := env.Reader()
	for pending := range 2 {
		if pending == 1 {
			// A rejected retract stays in the outbox until prune; a pending
			// retract of the other scope's replacement restores the old note.
			for _, op := range []struct{ id, target string }{{"rejected", "current"}, {"pending", "replacement"}} {
				payload, err := outbox.MarshalPayload(outbox.RetractPayload{TargetID: op.target, DecidedAt: nowMs})
				if err != nil {
					t.Fatal(err)
				}
				appendOutboxOp(t, env.Paths, outbox.Op{
					OpID: op.id, Kind: outbox.KindRetract, Origin: outbox.OriginCLI, CreatedAt: nowMs, Payload: payload,
				})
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
		if len(full.EventNotes) != 4 || len(full.TrunkNodes) != 5 || len(full.ProcessedOps) != 2 {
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
	t.Parallel()
	ctx := t.Context()
	now := time.Date(2026, 12, 5, 16, 0, 0, 0, time.UTC)
	nowMs := now.UnixMilli()
	env := spinetest.NewEnv(t, spinetest.WithNowMs(nowMs))
	cfg := env.Config

	// Seed 1 authoritative redline (with wildcard repo:* scope_filter) and 1 authoritative decided note.
	var authNoteID string
	env.SeedAndExport(func(tx *sql.Tx) {
		if _, err := store.UpsertSlotRule(ctx, tx, cfg, store.SlotRuleInput{
			SlotKey: "rl:auth-prod", Domain: "work", Category: "redline", ScopeFilter: "repo:*",
			Statement: "AUTH_REDLINE_禁止未经确认改动生产配置", AuthorityAnchor: "cli://desk@t1796382000000", DecidedAt: nowMs - 5000,
		}); err != nil {
			t.Fatal(err)
		}
		var err error
		authNoteID, err = store.InsertEventNote(ctx, tx, cfg, store.EventNoteInput{
			ID: "n_20261204_auth01", OccurredAt: nowMs - 5000, Scope: "repo:acme/sync-bus", Domain: "work",
			Kind: "decision", StatusTag: "decided", ActorKind: "human",
			Title: "AUTH_NOTE_单写者定论", Decision: "AUTH_DECISION_采用单写者快照架构",
			Anchors: []string{"cli://desk@t1796382000000"}, AuthorityAnchor: "cli://desk@t1796382000000",
		})
		if err != nil {
			t.Fatal(err)
		}
	})

	// Append unverified MCP retract + MCP rule overwrite + MCP note retract + MCP superseding note + new MCP redline.
	mcpAnchor := "h8c://desk/claude-code:mcp99@t1796382009999"
	appendOp := func(opID, kind string, payload any) {
		raw, err := outbox.MarshalPayload(payload)
		if err != nil {
			t.Fatal(err)
		}
		appendOutboxOp(t, env.Paths, outbox.Op{
			V: 1, OpID: opID, Kind: kind, Origin: outbox.OriginMCP,
			Caller:     &outbox.Caller{Scope: "repo:acme/sync-bus", Domain: "work", PersonaMode: "interactive", VisibleDomains: []string{"work"}},
			NodeID:     "desk",
			SessionKey: "claude-code:mcp99",
			CreatedAt:  nowMs,
			Payload:    raw,
		})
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

	reader := env.Reader()
	st, err := reader.LoadState(ctx, nowMs)
	if err != nil {
		t.Fatal(err)
	}

	// ActiveRedlineRules(false) must exclude brand-new unverified MCP redlines.
	for _, r := range st.ActiveRedlineRules(false) {
		if r.SlotKey == "rl:mcp-new" {
			t.Fatalf("unverified MCP redline must not count in confirmed-only redline budget")
		}
	}

	rendered := opening.Render(cfg, st, opening.Options{
		Mode: "interactive", Scope: "repo:acme/sync-bus", Domain: "work", Now: now,
	})
	if !strings.Contains(rendered.XML, "AUTH_REDLINE_禁止未经确认改动生产配置") {
		t.Fatalf("unverified MCP retract/rule hid or overwrote authoritative redline!\n%s", rendered.XML)
	}
	if !strings.Contains(rendered.XML, "[待核·拟改: MCP_ATTEMPTED_OVERWRITE_允许自由改生产]") || !strings.Contains(rendered.XML, "[待核·拟撤回]") {
		t.Fatalf("expected pending edit & retract annotations on authoritative redline:\n%s", rendered.XML)
	}
	if !strings.Contains(rendered.XML, "AUTH_DECISION_采用单写者快照架构") || !strings.Contains(rendered.XML, "待核·拟撤回") {
		t.Fatalf("unverified MCP retract/supersede hid authoritative decided note!\n%s", rendered.XML)
	}
	if !strings.Contains(rendered.XML, "MCP_NEW_PENDING_REDLINE [待核]") {
		t.Fatalf("expected new MCP redline rendered with [待核]:\n%s", rendered.XML)
	}

	// Verify Recall matches wildcard scope_filter "repo:*" and preserves authoritative redline & note.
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
	t.Parallel()
	ctx := t.Context()
	nowMs := time.Now().UnixMilli()
	env := spinetest.NewEnv(t, spinetest.WithNowMs(nowMs))
	env.SeedAndExport(nil)

	// Append op to outbox.jsonl so it is visible before sync starts.
	payload, _ := outbox.MarshalPayload(outbox.HandoffPayload{
		WorkKey: "wk:lin", Scope: "repo:acme/sync-bus", Domain: "work", NodeID: "desk",
		Actor: "human", Summary: "linearizability handoff", Anchor: "cli://desk@t1796382000001",
		UpdatedAt: nowMs, Status: "open",
	})
	appendOutboxOp(t, env.Paths, outbox.Op{
		V: 1, OpID: "op_linear_001", Kind: outbox.KindHandoff, Origin: outbox.OriginCLI,
		NodeID: "desk", CreatedAt: nowMs, Payload: payload,
	})

	reader := env.Reader()

	// Prime reader with initial snapshot inode.
	st0, err := reader.LoadState(ctx, nowMs)
	if err != nil {
		t.Fatal(err)
	}
	if !hasWorkKey(st0.OpenWorks, "wk:lin") {
		t.Fatalf("expected wk:lin visible from outbox before sync")
	}

	// Concurrently read while writer applies op -> renames snapshot.db -> prunes outbox.jsonl.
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

	for iter := 0; iter < 5; iter++ {
		var processed map[string]outbox.ProcessedEntry
		env.WithWriter(func(w *store.Writer) {
			ops, err := outbox.ReadAll(env.Paths.OutboxFile())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.ApplyOutboxOps(ctx, env.Config, ops, nowMs+int64(iter)); err != nil {
				t.Fatal(err)
			}
			if _, err := w.ExportSnapshot(ctx); err != nil {
				t.Fatal(err)
			}
			processed, err = w.ReadProcessedOps(ctx)
			if err != nil {
				t.Fatal(err)
			}
		})
		if _, _, err := outbox.Prune(env.Paths.OutboxLock(), env.Paths.OutboxFile(), processed, nil); err != nil {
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
	remaining, err := outbox.ReadAll(env.Paths.OutboxFile())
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

func TestRecallPendingProposalsDomainIsolated(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	nowMs := int64(1766923200000)
	env := spinetest.NewEnv(t, spinetest.WithNowMs(nowMs))

	env.SeedAndExport(func(tx *sql.Tx) {
		if _, err := store.InsertProposal(ctx, tx, env.Config, store.ProposalInput{
			ID: "prop_cross_work", Domain: "work", Kind: "rule_update", Reason: "premise_falsified",
			TargetKey: "pref:other-repo", Summary: "Cross-scope work proposal for recall",
			PayloadJSON: `{"statement":"keep retries bounded"}`,
			Anchors:     []string{"h8c://desk/codex:s1#id1"}, CreatedAt: nowMs - 10000,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.InsertProposal(ctx, tx, env.Config, store.ProposalInput{
			ID: "prop_hidden_life", Domain: "life", Kind: "rule_retire", Reason: "premise_falsified",
			TargetKey: "pref:life-only", Summary: "Hidden life proposal",
			Anchors: []string{"h8c://desk/codex:s2#id2"}, CreatedAt: nowMs - 5000,
		}); err != nil {
			t.Fatal(err)
		}
	})

	reader := env.Reader()
	defer reader.Close()

	res, err := reader.Recall(ctx, spine.RecallRequest{
		Query:          "prop_cross_work",
		WorkspaceScope: "repo:acme/sync-bus",
		NowMs:          nowMs,
	})
	if err != nil {
		t.Fatalf("Recall(prop_cross_work) failed: %v", err)
	}
	if len(res.Proposals) != 1 || res.Proposals[0].ID != "prop_cross_work" || res.Proposals[0].CreatedAt != nowMs-10000 {
		t.Fatalf("expected prop_cross_work with CreatedAt=%d, got %+v", nowMs-10000, res.Proposals)
	}

	hidden, err := reader.Recall(ctx, spine.RecallRequest{
		Query:          "prop_hidden_life",
		WorkspaceScope: "repo:acme/sync-bus",
		NowMs:          nowMs,
	})
	if err != nil {
		t.Fatalf("Recall(prop_hidden_life) failed: %v", err)
	}
	if len(hidden.Proposals) != 0 {
		t.Fatalf("expected life proposal isolated from repo scope, got %+v", hidden.Proposals)
	}

	allWork, err := reader.Recall(ctx, spine.RecallRequest{
		WorkspaceScope: "repo:acme/sync-bus",
		NowMs:          nowMs,
	})
	if err != nil {
		t.Fatalf("Recall(empty) failed: %v", err)
	}
	if len(allWork.Proposals) != 1 || allWork.Proposals[0].ID != "prop_cross_work" {
		t.Fatalf("expected only prop_cross_work in empty recall, got %+v", allWork.Proposals)
	}

	// Verify live outbox overlay does not promote inactive '[redacted]' sentinel into PreviousStatement.
	env.SeedAndExport(func(tx *sql.Tx) {
		if _, err := store.UpsertSlotRule(ctx, tx, env.Config, store.SlotRuleInput{
			SlotKey: "pref:redacted-ov", Domain: "work", Category: "preference",
			Statement: "to be forgotten", AuthorityAnchor: "h8c://desk/codex:s9#id1", DecidedAt: nowMs - 2000,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.RedactByAnchors(ctx, tx, []store.RedactionSource{{NodeName: "desk", SessionKey: "codex:s9", Reason: "forget"}}, nowMs-1000); err != nil {
			t.Fatal(err)
		}
	})
	rawRule, _ := outbox.MarshalPayload(outbox.RulePayload{
		SlotKey: "pref:redacted-ov", Domain: "work", Category: "preference",
		Statement: "fresh rule", AuthorityAnchor: "cli://desk@t1", DecidedAt: nowMs,
	})
	if err := outbox.Append(env.Paths.OutboxLock(), env.Paths.OutboxFile(), outbox.Op{
		V: outbox.EnvelopeVersion, OpID: outbox.NewOpID("op"), Kind: outbox.KindRule,
		Origin: outbox.OriginCLI, NodeID: "n1", CreatedAt: nowMs, Payload: rawRule,
	}, false); err != nil {
		t.Fatal(err)
	}
	stOv, err := reader.LoadState(ctx, nowMs)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range stOv.SlotRules {
		if r.SlotKey == "pref:redacted-ov" && r.PreviousStatement != "" {
			t.Fatalf("overlay leaked redacted sentinel into PreviousStatement: %+v", r)
		}
	}
}
