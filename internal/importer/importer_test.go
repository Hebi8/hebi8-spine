package importer_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/importer"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

func TestImportJSONLAndAtomicRollback(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	paths := config.Paths{
		ConfigDir: filepath.Join(base, "config"),
		DataDir:   filepath.Join(base, "data"),
		CacheDir:  filepath.Join(base, "cache"),
	}
	cfg := config.DefaultConfig(config.ProfileCompanion)

	seed := strings.Join([]string{
		`{"kind":"core","name":"root.md","content":"在真实协作中沉淀清晰判断。"}`,
		`{"kind":"core","name":"self.md","content":"- 保持简洁直接，不堆防御包装。","anchor":"legacy://seed-202612.jsonl#L1"}`,
		`{"kind":"rule","slot_key":"rl:no-force-push","domain":"work","category":"redline","scope_filter":"*","statement":"禁止未经确认执行 git push","authority_anchor":"legacy://seed-202612.jsonl#L10","decided_at":1796382000000}`,
		`{"kind":"rule","slot_key":"lex:bus","domain":"work","category":"lexicon","scope_filter":"*","statement":"总线=acme/sync-bus","authority_anchor":"cli://desk@t1796382000000","decided_at":1796382000000}`,
		`{"kind":"note","id":"n_20261204_seed01","occurred_at":1796382000000,"scope":"repo:acme/sync-bus","domain":"work","note_kind":"decision","status_tag":"decided","actor_kind":"legacy","title":"纯 Go 零 CGO","decision":"acme/sync-bus 全量目标采用纯 Go 零 CGO 构建","anchors":["legacy://seed-202612.jsonl#L20"],"authority_anchor":"legacy://seed-202612.jsonl#L20"}`,
		`{"kind":"trunk","id":"t_20261204_seed","level":0,"domain":"work","day_local":"2026-12-04","occurred_at":1796382000000,"summary_text":"完成纯 Go 架构选型与种子导入","anchors":["legacy://seed-202612.jsonl#L20"],"covered_ids":["n_20261204_seed01"]}`,
		`{"kind":"handoff","work_key":"wk:seed","scope":"repo:acme/sync-bus","domain":"work","summary":"种子数据已导入","next_step":"启动日常使用","anchor":"cli://desk@t1796382000000","updated_at":1796382000000}`,
		`{"kind":"mark","trigger_key":"mech:sqlite-busy","match_tokens":"go,sqlite","valence":-0.7,"lesson":"写连接必须设置 busy_timeout","last_hit_at":1796382000000,"anchors":["legacy://seed-202612.jsonl#L30"]}`,
	}, "\n")

	sum, err := importer.ImportReader(ctx, paths, cfg, strings.NewReader(seed), false)
	if err != nil {
		t.Fatalf("ImportReader: %v", err)
	}
	if sum.CoreImported != 2 || sum.RulesImported != 2 || sum.NotesImported != 1 || sum.TrunkImported != 1 || sum.HandoffImported != 1 || sum.MarksImported != 1 {
		t.Fatalf("unexpected import summary: %+v", sum)
	}

	// Verify exported snapshot.db immediately serves imported records via read-only pkg/spine!
	reader := spine.NewReader(paths, cfg)
	defer reader.Close()

	rec, err := reader.Recall(ctx, spine.RecallRequest{
		Query: "总线", WorkspaceScope: "repo:acme/sync-bus",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Notes) != 1 || rec.Notes[0].ID != "n_20261204_seed01" {
		t.Fatalf("expected recall('总线') via imported lexicon to hit n_20261204_seed01, got %+v", rec.Notes)
	}

	// Atomic rollback test: line 1 valid, line 2 has forbidden @t MCP anchor in note -> entire batch rolls back!
	badSeed := strings.Join([]string{
		`{"kind":"rule","slot_key":"pref:should-rollback","domain":"work","category":"preference","scope_filter":"*","statement":"不应落盘的规则","authority_anchor":"cli://desk@t1796382000001","decided_at":1796382000001}`,
		`{"kind":"note","occurred_at":1796382000001,"scope":"repo:acme/sync-bus","domain":"work","status_tag":"decided","title":"坏锚点","decision":"包含未回绑 MCP 锚点","anchors":["h8c://desk/claude-code:x1@t1796382000001"],"authority_anchor":"h8c://desk/claude-code:x1@t1796382000001"}`,
	}, "\n")
	if _, err := importer.ImportReader(ctx, paths, cfg, strings.NewReader(badSeed), false); err == nil {
		t.Fatalf("expected import with pending MCP @t anchor in note to fail")
	}

	// Verify pref:should-rollback was NOT committed
	st, err := reader.LoadState(ctx, 1796382000005)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range st.SlotRules {
		if r.SlotKey == "pref:should-rollback" {
			t.Fatalf("atomic rollback failed: pref:should-rollback leaked into snapshot")
		}
	}
}
