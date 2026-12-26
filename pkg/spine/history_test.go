package spine_test

import (
	"database/sql"
	"fmt"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/spinetest"
	"github.com/Hebi8/hebi8-spine/internal/store"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

func TestSlotHistoryNeverMovesBetweenDomains(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := spinetest.NewEnv(t, spinetest.WithNowMs(1))
	cfg := env.Config

	save := func(tx *sql.Tx, key, domain, text string, at int64) {
		t.Helper()
		if text == "" {
			if ok, err := store.RetractSlotRule(ctx, tx, "slot:"+key, fmt.Sprintf("cli://desk@t%d", at), at); err != nil || !ok {
				t.Fatal(ok, err)
			}
			return
		}
		if ok, err := store.UpsertSlotRule(ctx, tx, cfg, store.SlotRuleInput{
			SlotKey: key, Domain: domain, Category: "preference", Statement: text,
			AuthorityAnchor: fmt.Sprintf("cli://desk@t%d", at), DecidedAt: at,
		}); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}

	env.SeedAndExport(func(tx *sql.Tx) {
		save(tx, "inactive", "life", "sensitive inactive", 10)
		save(tx, "inactive", "life", "", 11)
		save(tx, "move", "life", "sensitive move", 10)
		save(tx, "same", "life", "sensitive old", 10)
		save(tx, "same", "life", "current", 11)
		save(tx, "retained", "work", "old work", 10)
		save(tx, "retained", "work", "new work", 11)
		save(tx, "retained", "work", "new work", 12)
		save(tx, "legacy", "work", "untyped legacy", 10)
		save(tx, "legacy", "work", "legacy current", 11)
		if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE k='slot_history:legacy'`); err != nil {
			t.Fatal(err)
		}
		save(tx, "legacy", "work", "legacy current", 12)
	})

	r := env.Reader()
	queue := func(key, domain, text string, at int64, visible ...string) {
		t.Helper()
		payload, err := outbox.MarshalPayload(outbox.RulePayload{
			SlotKey: key, Domain: domain, Category: "preference", Statement: text,
			DecidedAt: at, AuthorityAnchor: "h8c://desk/codex:sample@t20",
		})
		if err != nil {
			t.Fatal(err)
		}
		op := outbox.Op{Origin: outbox.OriginCLI, Kind: outbox.KindRule, OpID: outbox.NewOpID("op"), Payload: payload, CreatedAt: at}
		if visible != nil {
			op.Origin, op.NodeID, op.SessionKey = outbox.OriginMCP, "desk", "codex:"+domain
			op.Caller = &outbox.Caller{Scope: "workspace:general", Domain: domain, PersonaMode: "interactive", VisibleDomains: visible}
		}
		appendOutboxOp(t, env.Paths, op)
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

	env.SeedAndExport(func(tx *sql.Tx) {
		save(tx, "move", "work", "moved by cli", 25)
		save(tx, "same", "work", "current", 25)
		save(tx, "inactive", "work", "revived", 25)
	})
	snapshot := spine.NewSnapshotReader(env.Paths.SnapshotDB(), cfg)
	defer snapshot.Close()
	check(snapshot, "sensitive", nil)
	check(snapshot, "untyped", nil)
	check(snapshot, "", map[string]string{"move": "", "same": "", "legacy": "", "inactive": "", "retained": "old work"})
	// The stored history of moved slots is cleared even for manual queries.
	all, err := snapshot.Recall(ctx, spine.RecallRequest{Domain: "all", Query: "sensitive"})
	if err != nil || len(all.Rules) != 0 {
		t.Fatal(all.Rules, err)
	}

	env.SeedAndExport(func(tx *sql.Tx) {
		save(tx, "move", "work", "latest", 26)
	})
	check(snapshot, "moved by cli", map[string]string{"move": "moved by cli"})
}
