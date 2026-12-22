package spine_test

import (
	"fmt"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/store"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

func TestSlotHistoryNeverMovesBetweenDomains(t *testing.T) {
	ctx := t.Context()
	cfg := config.DefaultConfig(config.ProfileCompanion)
	paths := config.Paths{ConfigDir: t.TempDir(), CacheDir: t.TempDir(), DataDir: t.TempDir()}
	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := w.Init(ctx, cfg, "", 1); err != nil {
		t.Fatal(err)
	}
	r := spine.NewReader(paths, cfg)
	defer r.Close()
	save := func(key, domain, text string, at int64) {
		t.Helper()
		tx, err := w.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if text == "" {
			if ok, err := store.RetractSlotRule(ctx, tx, "slot:"+key, fmt.Sprintf("cli://desk@t%d", at), at); err != nil || !ok {
				t.Fatal(ok, err)
			}
		} else if ok, err := store.UpsertSlotRule(ctx, tx, cfg, store.SlotRuleInput{SlotKey: key, Domain: domain, Category: "preference", Statement: text, AuthorityAnchor: fmt.Sprintf("cli://desk@t%d", at), DecidedAt: at}); err != nil || !ok {
			t.Fatal(ok, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	publish := func() {
		t.Helper()
		if _, err := w.ExportSnapshot(ctx); err != nil {
			t.Fatal(err)
		}
	}
	save("inactive", "life", "sensitive inactive", 10)
	save("inactive", "life", "", 11)
	save("move", "life", "sensitive move", 10)
	save("same", "life", "sensitive old", 10)
	save("same", "life", "current", 11)
	save("retained", "work", "old work", 10)
	save("retained", "work", "new work", 11)
	save("retained", "work", "new work", 12)
	save("legacy", "work", "untyped legacy", 10)
	save("legacy", "work", "legacy current", 11)
	if _, err := w.DB().Exec(`DELETE FROM meta WHERE k='slot_history:legacy'`); err != nil {
		t.Fatal(err)
	}
	save("legacy", "work", "legacy current", 12)
	publish()
	queue := func(key, domain, text string, at int64, visible ...string) {
		t.Helper()
		payload, err := outbox.MarshalPayload(outbox.RulePayload{SlotKey: key, Domain: domain, Category: "preference", Statement: text, DecidedAt: at, AuthorityAnchor: "h8c://desk/codex:sample@t20"})
		if err != nil {
			t.Fatal(err)
		}
		op := outbox.Op{Origin: outbox.OriginCLI, Kind: outbox.KindRule, OpID: outbox.NewOpID("op"), Payload: payload, CreatedAt: at}
		if visible != nil {
			op.Origin, op.NodeID, op.SessionKey = outbox.OriginMCP, "desk", "codex:"+domain
			op.Caller = &outbox.Caller{Scope: "workspace:general", Domain: domain, PersonaMode: "interactive", VisibleDomains: visible}
		}
		if err := outbox.Append(paths.OutboxLock(), paths.OutboxFile(), op, true); err != nil {
			t.Fatal(err)
		}
	}
	queue("inactive", "work", "denied edit", 20, "work")
	queue("parallel", "life", "sensitive concurrent", 21, "life")
	queue("parallel", "work", "denied edit", 22, "work")
	queue("permitted", "life", "sensitive pending", 23, "work", "life")
	queue("permitted", "work", "moved pending", 24, "work", "life")
	queue("move", "work", "moved by cli", 25)
	queue("same", "work", "current", 25)
	check := func(reader *spine.Reader, q string, want map[string]string) {
		t.Helper()
		got, err := reader.Recall(ctx, spine.RecallRequest{WorkspaceScope: "repo:example/team", AllowedDomains: []string{"work"}, Query: q})
		if err != nil || len(got.Rules) != len(want) {
			t.Fatalf("query %q: %+v %v", q, got.Rules, err)
		}
		for _, rule := range got.Rules {
			if prev, ok := want[rule.SlotKey]; !ok || prev != rule.PreviousStatement {
				t.Fatalf("query %q: %+v", q, rule)
			}
		}
	}
	check(r, "sensitive", nil)
	check(r, "denied edit", nil)
	check(r, "untyped", nil)
	check(r, "old work", map[string]string{"retained": "old work"})
	check(r, "", map[string]string{"move": "", "same": "", "legacy": "", "permitted": "", "retained": "old work"})
	for _, query := range []string{"sensitive concurrent", "untyped"} {
		got, err := r.Recall(ctx, spine.RecallRequest{Domain: "all", Query: query})
		if err != nil || len(got.Rules) != 1 {
			t.Fatalf("lost authorized original: %s %+v %v", query, got.Rules, err)
		}
	}
	save("move", "work", "moved by cli", 25)
	save("same", "work", "current", 25)
	save("inactive", "work", "revived", 25)
	publish()
	snapshot := spine.NewSnapshotReader(paths.SnapshotDB(), cfg)
	defer snapshot.Close()
	check(snapshot, "sensitive", nil)
	check(snapshot, "untyped", nil)
	check(snapshot, "", map[string]string{"move": "", "same": "", "legacy": "", "inactive": "", "retained": "old work"})
	// The stored history of moved slots is cleared even for manual queries.
	all, err := snapshot.Recall(ctx, spine.RecallRequest{Domain: "all", Query: "sensitive"})
	if err != nil || len(all.Rules) != 0 {
		t.Fatal(all.Rules, err)
	}
	save("move", "work", "latest", 26)
	publish()
	check(snapshot, "moved by cli", map[string]string{"move": "moved by cli"})
}
