package record_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/record"
	"github.com/Hebi8/hebi8-spine/internal/store"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

func setupRecordFixture(t *testing.T, nowMs int64) (config.Paths, *config.Config, *spine.Reader) {
	t.Helper()
	base := t.TempDir()
	paths := config.Paths{
		ConfigDir: filepath.Join(base, "config"),
		DataDir:   filepath.Join(base, "data"),
		CacheDir:  filepath.Join(base, "cache"),
	}
	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.NodeID = "node0123456789ab"
	cfg.NodeName = "desk"
	cfg.Sync.Transport = config.SyncTransportNone

	w, err := store.OpenWriter(context.Background(), paths)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Init(context.Background(), cfg, "", nowMs); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ExportSnapshot(context.Background()); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()

	reader := spine.NewReader(paths, cfg)
	t.Cleanup(func() { reader.Close() })
	return paths, cfg, reader
}

func TestExecuteAggregatesMultipleValidationErrors(t *testing.T) {
	t.Parallel()
	nowMs := time.Now().UnixMilli()
	paths, cfg, reader := setupRecordFixture(t, nowMs)

	t.Run("note_aggregates_all_quota_and_secret_violations", func(t *testing.T) {
		_, err := record.Execute(context.Background(), paths, cfg, reader, record.Request{
			Action:      outbox.KindNote,
			Origin:      outbox.OriginCLI,
			NodeID:      cfg.NodeID,
			NodeName:    cfg.NodeName,
			Scope:       "repo:acme/app",
			Domain:      "work",
			Kind:        "bogus_kind",
			StatusTag:   "bogus_status",
			Title:       strings.Repeat("标", 70),
			Decision:    strings.Repeat("决", 190),
			TechWhy:     strings.Repeat("因", 190),
			HumanQuote:  strings.Repeat("引", 100),
			Premise:     strings.Repeat("前", 110),
			PainSummary: strings.Repeat("痛", 130) + " sk-" + "1234567890abcdefghijklmnop",
			NowMs:       nowMs,
		})
		if err == nil {
			t.Fatal("expected aggregated validation error")
		}
		msg := err.Error()
		for _, want := range []string{
			"invalid note kind",
			"invalid note status_tag",
			"event_notes.title exceeds quota",
			"event_notes.decision exceeds quota",
			"event_notes.tech_why exceeds quota",
			"event_notes.human_quote exceeds quota",
			"event_notes.premise exceeds quota",
			"event_notes.pain_summary exceeds quota",
			"secret guard rejected event_notes.pain_summary",
		} {
			if !strings.Contains(msg, want) {
				t.Errorf("missing %q in aggregated error: %s", want, msg)
			}
		}
		if !strings.Contains(msg, "; ") {
			t.Errorf("expected '; ' separator in aggregated error: %s", msg)
		}
	})

	t.Run("rule_aggregates_secrets_in_statement_premise_and_human_quote", func(t *testing.T) {
		secretVal := "sk-" + "1234567890abcdefghijklmnop"
		_, err := record.Execute(context.Background(), paths, cfg, reader, record.Request{
			Action:     outbox.KindRule,
			Origin:     outbox.OriginCLI,
			NodeID:     cfg.NodeID,
			NodeName:   cfg.NodeName,
			Scope:      "repo:acme/app",
			Domain:     "work",
			SlotKey:    "pref:dual-secret",
			Category:   "preference",
			Statement:  "token " + secretVal,
			Premise:    "premise " + secretVal,
			HumanQuote: "quote " + secretVal,
			NowMs:      nowMs,
		})
		if err == nil {
			t.Fatal("expected aggregated rule secret error")
		}
		for _, want := range []string{
			"secret guard rejected slot_rules.statement",
			"secret guard rejected slot_rules.premise",
			"secret guard rejected human_quote",
		} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("rule secret error missing %q: %s", want, err.Error())
			}
		}
	})

	t.Run("rule_handoff_retract_proposal_aggregate_violations", func(t *testing.T) {
		_, err := record.Execute(context.Background(), paths, cfg, reader, record.Request{
			Action:   outbox.KindRule,
			Origin:   outbox.OriginCLI,
			NodeID:   cfg.NodeID,
			NodeName: cfg.NodeName,
			Scope:    "repo:acme/app",
			Domain:   "work",
			Category: "unknown",
			Premise:  strings.Repeat("p", 100),
			NowMs:    nowMs,
		})
		if err == nil {
			t.Fatal("expected rule validation error")
		}
		for _, want := range []string{"requires slot_key", "rule category", "non-empty statement", "slot_rules.premise exceeds quota"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("rule error missing %q: %s", want, err.Error())
			}
		}

		_, err = record.Execute(context.Background(), paths, cfg, reader, record.Request{
			Action:   outbox.KindHandoff,
			Origin:   outbox.OriginCLI,
			NodeID:   cfg.NodeID,
			NodeName: cfg.NodeName,
			Scope:    "repo:acme/app",
			Domain:   "work",
			Status:   "invalid",
			Summary:  strings.Repeat("s", 170),
			NextStep: strings.Repeat("n", 150),
			NowMs:    nowMs,
		})
		if err == nil {
			t.Fatal("expected handoff validation error")
		}
		for _, want := range []string{"requires work_key", "handoff status", "open_works.summary exceeds quota", "open_works.next_step exceeds quota"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("handoff error missing %q: %s", want, err.Error())
			}
		}

		_, err = record.Execute(context.Background(), paths, cfg, reader, record.Request{
			Action:   outbox.KindRetract,
			Origin:   outbox.OriginCLI,
			NodeID:   cfg.NodeID,
			NodeName: cfg.NodeName,
			Reason:   strings.Repeat("r", 130),
			NowMs:    nowMs,
		})
		if err == nil {
			t.Fatal("expected retract validation error")
		}
		for _, want := range []string{"requires target_id", "retract.reason exceeds quota"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("retract error missing %q: %s", want, err.Error())
			}
		}

		_, err = record.Execute(context.Background(), paths, cfg, reader, record.Request{
			Action:   outbox.KindProposal,
			Origin:   outbox.OriginCLI,
			NodeID:   cfg.NodeID,
			NodeName: cfg.NodeName,
			Verdict:  "maybe",
			Reason:   strings.Repeat("q", 130),
			NowMs:    nowMs,
		})
		if err == nil {
			t.Fatal("expected proposal validation error")
		}
		for _, want := range []string{"requires target_id", "approve|reject", "expected_created_at > 0", "proposals.resolution_note exceeds quota"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("proposal error missing %q: %s", want, err.Error())
			}
		}
	})
}

func TestProposalApproveForegroundPreCheck(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	nowMs := int64(1797000000000)
	paths, cfg, reader := setupRecordFixture(t, nowMs)
	cfg.Quotas.ProposalPendingMaxCount = 10

	// Seed active redlines totaling 220 CJK tokens (leaving only 30 tokens of the 250-token budget).
	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := w.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if _, err := store.UpsertSlotRule(ctx, tx, cfg, store.SlotRuleInput{
			SlotKey:         fmt.Sprintf("rl:base-%d", i),
			Domain:          "work",
			Category:        "redline",
			ScopeFilter:     "*",
			Statement:       strings.Repeat("规", 110),
			AuthorityAnchor: "cli://desk@t1796999000000",
			DecidedAt:       nowMs - 5000,
		}); err != nil {
			t.Fatal(err)
		}
	}

	marshalRule := func(cat, scope, stmt string) string {
		b, err := json.Marshal(store.RulePayload{
			Category:    cat,
			ScopeFilter: scope,
			Statement:   stmt,
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	propCreated := nowMs - 2000
	overBudgetID, err := store.InsertProposal(ctx, tx, cfg, store.ProposalInput{
		ID: "prop_over_budget", Domain: "work", Kind: "rule_add", Reason: "stable_pattern",
		TargetKey: "rl:too-big", Summary: "exceeds redline budget",
		PayloadJSON: marshalRule("redline", "*", strings.Repeat("超", 40)),
		Anchors:     []string{"cli://desk@t1796999000001"}, CreatedAt: propCreated,
	})
	if err != nil {
		t.Fatal(err)
	}
	withinBudgetID, err := store.InsertProposal(ctx, tx, cfg, store.ProposalInput{
		ID: "prop_within_budget", Domain: "work", Kind: "rule_add", Reason: "stable_pattern",
		TargetKey: "rl:small-ok", Summary: "fits redline budget",
		PayloadJSON: marshalRule("redline", "*", strings.Repeat("小", 20)),
		Anchors:     []string{"cli://desk@t1796999000002"}, CreatedAt: propCreated,
	})
	if err != nil {
		t.Fatal(err)
	}
	updateOverID, err := store.InsertProposal(ctx, tx, cfg, store.ProposalInput{
		ID: "prop_update_over", Domain: "work", Kind: "rule_update", Reason: "stable_pattern",
		TargetKey: "rl:base-0", Summary: "update pushes over budget",
		PayloadJSON: marshalRule("redline", "*", strings.Repeat("改", 145)),
		Anchors:     []string{"cli://desk@t1796999000003"}, CreatedAt: propCreated,
	})
	if err != nil {
		t.Fatal(err)
	}
	alreadyResolvedID, err := store.InsertProposal(ctx, tx, cfg, store.ProposalInput{
		ID: "prop_already_done", Domain: "work", Kind: "manual_tune", Reason: "stable_pattern",
		TargetKey: "cfg:tune", Summary: "already resolved",
		PayloadJSON: `{}`,
		Anchors:     []string{"cli://desk@t1796999000004"}, CreatedAt: propCreated,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ResolveProposal(ctx, tx, cfg, alreadyResolvedID, "reject", propCreated, "no", "cli://desk@t1796999000005", nowMs-1000); err != nil {
		t.Fatal(err)
	}
	lifeProposalID, err := store.InsertProposal(ctx, tx, cfg, store.ProposalInput{
		ID: "prop_life_hidden", Domain: "life", Kind: "manual_tune", Reason: "stable_pattern",
		TargetKey: "cfg:life", Summary: "life-only proposal",
		PayloadJSON: `{}`,
		Anchors:     []string{"cli://desk@t1796999000006"}, CreatedAt: propCreated,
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

	// 1. Over-budget rule_add approval MUST fail immediately without queueing.
	if _, err := record.Execute(ctx, paths, cfg, reader, record.Request{
		Action: outbox.KindProposal, Origin: outbox.OriginCLI, NodeID: cfg.NodeID, NodeName: cfg.NodeName,
		TargetID: overBudgetID, Verdict: "approve", ExpectedCreatedAt: propCreated, NowMs: nowMs,
	}); err == nil || !strings.Contains(err.Error(), "budget exceeded") {
		t.Fatalf("expected redline budget error for over-budget rule_add, got: %v", err)
	}

	// 2. Over-budget rule_update approval MUST fail immediately without queueing.
	if _, err := record.Execute(ctx, paths, cfg, reader, record.Request{
		Action: outbox.KindProposal, Origin: outbox.OriginCLI, NodeID: cfg.NodeID, NodeName: cfg.NodeName,
		TargetID: updateOverID, Verdict: "approve", ExpectedCreatedAt: propCreated, NowMs: nowMs,
	}); err == nil || !strings.Contains(err.Error(), "budget exceeded") {
		t.Fatalf("expected redline budget error for over-budget rule_update, got: %v", err)
	}

	// 3. Mismatched expected_created_at MUST fail immediately.
	if _, err := record.Execute(ctx, paths, cfg, reader, record.Request{
		Action: outbox.KindProposal, Origin: outbox.OriginCLI, NodeID: cfg.NodeID, NodeName: cfg.NodeName,
		TargetID: withinBudgetID, Verdict: "approve", ExpectedCreatedAt: propCreated + 1, NowMs: nowMs,
	}); err == nil || !strings.Contains(err.Error(), "created_at mismatch") {
		t.Fatalf("expected created_at mismatch error, got: %v", err)
	}

	// 4. Already-resolved proposal MUST fail immediately.
	if _, err := record.Execute(ctx, paths, cfg, reader, record.Request{
		Action: outbox.KindProposal, Origin: outbox.OriginCLI, NodeID: cfg.NodeID, NodeName: cfg.NodeName,
		TargetID: alreadyResolvedID, Verdict: "approve", ExpectedCreatedAt: propCreated, NowMs: nowMs,
	}); err == nil || !strings.Contains(err.Error(), "no longer pending") {
		t.Fatalf("expected no longer pending error, got: %v", err)
	}

	// 5. SlotActiveMaxCount pre-check rejects rule_add when active count cap is full.
	cappedCfg := *cfg
	cappedCfg.Quotas.SlotActiveMaxCount = 2
	if _, err := record.Execute(ctx, paths, &cappedCfg, reader, record.Request{
		Action: outbox.KindProposal, Origin: outbox.OriginCLI, NodeID: cfg.NodeID, NodeName: cfg.NodeName,
		TargetID: withinBudgetID, Verdict: "approve", ExpectedCreatedAt: propCreated, NowMs: nowMs,
	}); err == nil || !strings.Contains(err.Error(), "active count quota exceeded") {
		t.Fatalf("expected active count quota error, got: %v", err)
	}

	// 5b. Restricted MCP caller targeting a hidden-domain proposal MUST fail with domain error
	// without leaking the hidden proposal's actual created_at timestamp or status.
	for _, verdict := range []string{"approve", "reject"} {
		_, err := record.Execute(ctx, paths, cfg, reader, record.Request{
			Action: outbox.KindProposal, Origin: outbox.OriginMCP, NodeID: cfg.NodeID, NodeName: cfg.NodeName,
			SessionKey: "claude-code:restricted",
			Scope:      "repo:acme/app", Domain: "work",
			Caller: &outbox.Caller{
				HookBound: true, Scope: "repo:acme/app", Domain: "work",
				PersonaMode: "interactive", VisibleDomains: []string{"work"},
			},
			TargetID: lifeProposalID, Verdict: verdict, ExpectedCreatedAt: 1, NowMs: nowMs,
		})
		if err == nil || !strings.Contains(err.Error(), "domain not visible to this caller") {
			t.Fatalf("restricted %s on hidden life proposal = %v, want domain not visible", verdict, err)
		}
		if strings.Contains(err.Error(), fmt.Sprint(propCreated)) || strings.Contains(err.Error(), "created_at") {
			t.Fatalf("restricted %s leaked hidden proposal created_at: %v", verdict, err)
		}
	}

	// Ensure none of the rejected approvals were queued.
	if ops, err := outbox.ReadAll(paths.OutboxFile()); err != nil || len(ops) != 0 {
		t.Fatalf("rejected proposal approvals should not write to outbox, got ops=%d err=%v", len(ops), err)
	}

	// 6. Rejecting an over-budget proposal succeeds with Status="queued".
	rejRes, err := record.Execute(ctx, paths, cfg, reader, record.Request{
		Action: outbox.KindProposal, Origin: outbox.OriginCLI, NodeID: cfg.NodeID, NodeName: cfg.NodeName,
		TargetID: overBudgetID, Verdict: "reject", ExpectedCreatedAt: propCreated, Reason: "over budget", NowMs: nowMs,
	})
	if err != nil || rejRes.Status != "queued" {
		t.Fatalf("rejecting over-budget proposal failed: res=%+v err=%v", rejRes, err)
	}

	// 7. Approving a within-budget proposal succeeds with Status="queued".
	okRes, err := record.Execute(ctx, paths, cfg, reader, record.Request{
		Action: outbox.KindProposal, Origin: outbox.OriginCLI, NodeID: cfg.NodeID, NodeName: cfg.NodeName,
		TargetID: withinBudgetID, Verdict: "approve", ExpectedCreatedAt: propCreated, NowMs: nowMs,
	})
	if err != nil || okRes.Status != "queued" {
		t.Fatalf("approving within-budget proposal failed: res=%+v err=%v", okRes, err)
	}

	// 8. Proposal not yet present in local snapshot still queues cleanly (Hub validates authoritatively).
	unknownRes, err := record.Execute(ctx, paths, cfg, reader, record.Request{
		Action: outbox.KindProposal, Origin: outbox.OriginCLI, NodeID: cfg.NodeID, NodeName: cfg.NodeName,
		TargetID: "prop_remote_only", Verdict: "approve", ExpectedCreatedAt: propCreated, NowMs: nowMs,
	})
	if err != nil || unknownRes.Status != "queued" {
		t.Fatalf("approving snapshot-absent proposal should still queue: res=%+v err=%v", unknownRes, err)
	}
}
