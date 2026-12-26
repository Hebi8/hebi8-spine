package opening_test

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/pkg/opening"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

func checkOpening(t *testing.T, got opening.Rendered, want, absent []string) {
	t.Helper()
	for _, word := range want {
		if !strings.Contains(got.XML, word) {
			t.Errorf("missing %q in %s", word, got.XML)
		}
	}
	for _, word := range absent {
		if strings.Contains(got.XML, word) {
			t.Errorf("unexpected %q in %s", word, got.XML)
		}
	}
	if got.EstimatedTokens != guard.EstimateTokens(got.XML) {
		t.Errorf("token count %d does not match %s", got.EstimatedTokens, got.XML)
	}
}

func TestOpeningTiers(t *testing.T) {
	t.Parallel()
	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.CounterpartHeading = "[理解 · master]"
	const scope = "repo:example/project"
	const anchor = "h8c://fixture/codex:sample@r7#id11"
	anchors := []string{anchor, "git://example/project@abcdef0"}
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	st := &spine.State{
		Rev: 7, Epoch: "test",
		CoreFiles: map[string]spine.CoreFile{
			"root.md":        {Content: "Starting point"},
			"self.md":        {Content: "Use []string [note://n_20261201_abcd, note://n_20261201_efgh]"},
			"counterpart.md": {Content: "Concise [legacy://example#L9]"},
		},
		SlotRules: []spine.SlotRule{
			{SlotKey: "guard", Active: true, Domain: "work", Category: "redline", Statement: "Review first", AuthorityAnchor: anchor, DecidedAt: 1000},
			{SlotKey: "keep", Active: true, Domain: "work", Category: "intentional", Statement: "Keep blank", AuthorityAnchor: "cli://fixture@t11"},
			{SlotKey: "abbr", Active: true, Domain: "work", Category: "lexicon", Statement: "app=example"},
			{SlotKey: "pref", Active: true, Domain: "work", Category: "preference", Statement: "Be precise", AuthorityAnchor: "legacy://sample#L2"},
			{SlotKey: "else", Active: true, Domain: "work", ScopeFilter: "repo:other/*", Category: "redline", Statement: "Different repo"},
			{SlotKey: "life", Active: true, Domain: "life", Category: "redline", Statement: "Different domain"},
			{SlotKey: "past", Domain: "work", Category: "redline", Statement: "Already retired"},
		},
		TrunkNodes: []spine.TrunkNode{{ID: "t_example", Domain: "work", SummaryText: "Built sample " + anchor + "。", OccurredAt: now.UnixMilli(), Anchors: anchors}},
		Threads:    []spine.Thread{{ID: "th_test", Domain: "work", Status: "open", Curiosity: "Curiosity", Anchors: anchors}},
		OpenWorks:  []spine.OpenWork{{WorkKey: "wk:test", Scope: scope, Domain: "work", Summary: "Progress", Status: "open", Anchor: "h8c://fixture/codex:sample@t1000"}},
		Marks:      []spine.Mark{{TriggerKey: "probe", MatchTokens: "go", Lesson: "Watch this", EffectiveW: 1, Anchors: anchors}},
		EventNotes: []spine.EventNote{{ID: "n_example", Scope: scope, Domain: "work", StatusTag: "decided", Decision: "Chosen", Premise: "See [" + anchor + "]", Anchors: anchors}},
		Proposals:  []spine.Proposal{{ID: "prop_example", Domain: "work", Summary: "Proposal " + anchor, Status: "pending", Anchors: anchors}},
	}
	opts := opening.Options{Scope: scope, Domain: "work", Now: now, StackTokens: []string{"go"}}
	render := func(tier string) opening.Rendered {
		opts.Tier = tier
		return opening.Render(cfg, st, opts)
	}
	full := render("")
	if !reflect.DeepEqual(full, render("full")) {
		t.Fatal("full changed the default")
	}
	static := render("static")
	invisible := []string{"Different domain", "Different repo", "Already retired", "://"}
	fixed := []string{"Starting point", "Use []string", "master", "Concise", "Review first", "Keep blank", "app=example", "Be precise"}
	dynamic := []string{"id=t_example", "th_test", "wk:test", "Watch this", "Chosen", "prop_example", "snapshot rev=7"}
	checkOpening(t, static, append(fixed, "<spine_context>", "h8s_open", "slot_rules"), append(invisible, dynamic...))
	if static.XML != render("static").XML || static.Sections.RedlinesIncluded != 2 || static.Sections.SoftRulesIncluded != 2 {
		t.Fatalf("unexpected static result %+v", static.Sections)
	}
	// Explicit delta on a new install still carries every applicable rule.
	checkOpening(t, render("delta"), append(dynamic, "rules_delta", "Review first", "app=example", "id=n_example"), append(invisible, "Use []string", "Starting point"))
	opts.StaticSync = static.StaticSync
	checkOpening(t, render("delta"), dynamic, append(append(invisible, fixed...), "rules_delta", "h8s_record"))
	if !reflect.DeepEqual(full, render("full")) {
		t.Fatal("rendering changed the source or full output")
	}

	// Late delivery with an older timestamp, same-ms replacement, pending
	// changes on the same revision, and withdrawals all differ from the export.
	st.SlotRules[0].Statement = "Revised guard"
	st.SlotRules[1].Active = false
	st.SlotRules[2].PendingStatement = "app=project"
	st.SlotRules[3].PendingRetract = true
	st.SlotRules = append(st.SlotRules, spine.SlotRule{SlotKey: "new", Active: true, Domain: "work", Category: "preference", DecidedAt: 1, Statement: "Late arrival"})
	st.CoreFiles["self.md"] = spine.CoreFile{Content: "Updated core [" + anchor + "]"}
	changes := []string{"rules_delta", "#1 改为 [红线] Revised guard", "#2 已撤回", "app=project", "待核·拟撤回", "Updated core"}
	checkOpening(t, render("delta"), append(changes, "Late arrival"), append(invisible, "Review first", "Keep blank", "Concise"))
	st.Rev++
	cfg.Budgets.Section2Max = 1
	cfg.Budgets.CompanionTotal = 1
	checkOpening(t, render("delta"), changes, append(invisible, "Late arrival"))
	opts.Mode = "worker"
	checkOpening(t, render("delta"), []string{"Revised guard"}, []string{"Late arrival", "app=project", "Updated core", "://"})
	checkOpening(t, render("static"), []string{"Revised guard"}, []string{"app=example", "Updated core", "://"})
}

func TestStaticBudgetOnlyAcknowledgesExportedRules(t *testing.T) {
	t.Parallel()
	cfg := config.DefaultConfig(config.ProfileCompanion)
	st := &spine.State{Rev: 2}
	for i := range 24 {
		key := fmt.Sprintf("rule-%02d", i)
		st.SlotRules = append(st.SlotRules, spine.SlotRule{SlotKey: key, Active: true, Domain: "work", Category: "preference", Statement: key + strings.Repeat("画🎨", 50)})
	}
	st.SlotRules = append(st.SlotRules, spine.SlotRule{SlotKey: "must", Active: true, Domain: "work", Category: "redline", Statement: "Must remain"})
	static := opening.Render(cfg, st, opening.Options{Tier: "static"})
	if n := len(utf16.Encode([]rune(static.XML))); n >= 1500 || !strings.Contains(static.XML, "Must remain") || static.Sections.SoftRulesIncluded == 0 {
		t.Fatalf("bad static budget: %d, %+v", n, static.Sections)
	}
	// With room in the delta, every preference skipped by the static cap is eligible.
	cfg.Budgets.Section2Max = 5000
	cfg.Budgets.CompanionTotal = 5000
	delta := opening.Render(cfg, st, opening.Options{Tier: "delta", StaticSync: static.StaticSync})
	for _, rule := range st.SlotRules {
		if strings.Contains(static.XML, rule.Statement) == strings.Contains(delta.XML, rule.Statement) {
			t.Fatalf("expected %s exactly once across both tiers", rule.SlotKey)
		}
	}
}

func TestStaticMarkerRequiresSameScopeAndVisibleDomains(t *testing.T) {
	t.Parallel()
	cfg := config.DefaultConfig(config.ProfileCompanion)
	st := &spine.State{Rev: 4, Epoch: "sample",
		CoreFiles: map[string]spine.CoreFile{"root.md": {Content: "Root text"}},
		SlotRules: []spine.SlotRule{
			{SlotKey: "life", Domain: "life", Category: "redline", Statement: "Private", Active: true},
			{SlotKey: "work", Domain: "work", Category: "redline", Statement: "Original", Active: true},
		},
	}
	static := opening.Render(cfg, st, opening.Options{Tier: "static"})
	st.SlotRules[1].Statement = "Revised"
	for _, tc := range []struct {
		scope   string
		domains []string
		match   bool
	}{
		{"workspace:general", []string{"life", "work"}, true},
		{"workspace:other", []string{"work", "life"}, false},
		{"workspace:general", []string{"work"}, false},
	} {
		cfg.ScopeVisibility = map[string][]string{tc.scope: tc.domains}
		opts := opening.Options{Scope: tc.scope, StaticSync: static.StaticSync}
		got := opening.Render(cfg, st, opts)
		if tc.match {
			checkOpening(t, got, []string{"#2 改为 [红线] Revised"}, []string{"Root text", "Private", "已撤回"})
			continue
		}
		checkOpening(t, got, []string{"Root text", "Revised", "slot_rules"}, []string{"rules_delta", "#2 改为", "已撤回"})
		opts.Tier = "delta"
		got = opening.Render(cfg, st, opts)
		checkOpening(t, got, []string{"rules_delta", "Revised"}, []string{"#2 改为", "已撤回"})
		if len(tc.domains) == 1 && strings.Contains(got.XML, "Private") {
			t.Fatal(got.XML)
		}
	}
}

func TestDeltaWithdrawsMissingAndNewlyInvisibleRules(t *testing.T) {
	t.Parallel()
	cfg := config.DefaultConfig(config.ProfileCompanion)
	opts := opening.Options{Tier: "static", Scope: "repo:sample/app"}
	st := &spine.State{Rev: 15}
	for _, key := range []string{"gone", "restricted", "moved", "retired", "demoted", "kept"} {
		st.SlotRules = append(st.SlotRules, spine.SlotRule{SlotKey: key, Domain: "work", Category: "redline", Active: true, Statement: "Text " + key})
	}
	st.SlotRules[0].PendingVerify = true
	opts.StaticSync = opening.Render(cfg, st, opts).StaticSync
	opts.Tier = "delta"
	st.Rev++
	st.SlotRules[1].ScopeFilter = "repo:other/*"
	st.SlotRules[2].Domain = "life"
	st.SlotRules[3].Active = false
	st.SlotRules[4].Category = "preference"
	st.SlotRules = st.SlotRules[1:] // the pending outbox rule was rejected
	opts.Mode = "worker"
	for range 5 {
		got := opening.Render(cfg, st, opts)
		checkOpening(t, got, []string{"- #1 已撤回\n- #2 已撤回\n- #3 已撤回\n- #4 已撤回\n- #5 已撤回"}, []string{"Text ", "#6 已撤回"})
		if strings.Count(got.XML, "已撤回") != 5 {
			t.Fatal(got.XML)
		}
	}
	opts.Mode = "interactive"
	checkOpening(t, opening.Render(cfg, st, opts), []string{"#5 改为 [偏好] Text demoted"}, []string{"#5 已撤回", "Text restricted", "Text moved"})
}

func TestDeltaTrimsNewPreferencesBeforeDynamicContent(t *testing.T) {
	t.Parallel()
	cfg := config.DefaultConfig(config.ProfileCompanion)
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	opts := opening.Options{Scope: "workspace:general", Tier: "static", Now: now, StackTokens: []string{"go"}}
	st := &spine.State{Rev: 4, SlotRules: []spine.SlotRule{
		{SlotKey: "edit", Domain: "work", Category: "preference", Active: true, Statement: "Original"},
		{SlotKey: "drop", Domain: "work", Category: "preference", Active: true, Statement: "Retire"},
	},
		TrunkNodes: []spine.TrunkNode{{ID: "t_example", Domain: "work", SummaryText: "Current events", OccurredAt: now.UnixMilli()}},
		Marks:      []spine.Mark{{TriggerKey: "probe", MatchTokens: "go", Lesson: "Keep mark", EffectiveW: 1}},
		OpenWorks:  []spine.OpenWork{{WorkKey: "wk:test", Scope: opts.Scope, Domain: "work", UpdatedAt: now.UnixMilli(), Summary: "Keep handoff", Status: "open"}}}
	opts.StaticSync = opening.Render(cfg, st, opts).StaticSync
	opts.Tier = "delta"
	st.SlotRules[0].Statement = "Updated preference"
	st.SlotRules[1].Active = false
	st.SlotRules = append(st.SlotRules,
		spine.SlotRule{SlotKey: "must", Domain: "work", Category: "intentional", Active: true, Statement: "Do not remove"},
		spine.SlotRule{SlotKey: "abbr", Domain: "work", Category: "lexicon", Active: true, Statement: "short=long"})
	base := opening.Render(cfg, st, opts)
	cfg.Budgets.CompanionTotal = base.EstimatedTokens
	for i := range 10 {
		st.SlotRules = append([]spine.SlotRule{{SlotKey: fmt.Sprint(i), Domain: "work", Category: "preference", Active: true, Statement: "Soft " + strings.Repeat("墨", 100)}}, st.SlotRules...)
	}
	got := opening.Render(cfg, st, opts)
	checkOpening(t, got, []string{"Do not remove", "short=long", "#1 改为 [偏好] Updated preference", "#2 已撤回", "Keep mark", "Keep handoff", "Current events"}, []string{"Soft "})
	if got.XML != base.XML || got.Sections != base.Sections || got.EstimatedTokens > cfg.Budgets.CompanionTotal {
		t.Fatalf("delta priority mismatch: %+v", got.Sections)
	}
}
