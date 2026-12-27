import assert from "node:assert/strict";
import test from "node:test";
import type { UnifiedArchiveItem } from "../src/components/ArchivesView/archiveHelpers.ts";
import {
  BONE_ZONES,
  buildSkeletonFromData,
  computeResonantZones,
  deriveLiveMetabolism,
  isScopeVisible,
} from "../src/components/FlightStage/flightModel.ts";
import {
  SPECIMEN_PALETTES,
  classifySpecimen,
  distributeIntoStrands,
} from "../src/components/FlightStage/zones/specimenTheme.ts";
import type { SpineView, SyncState } from "../src/types.ts";

function makeView(): SpineView {
  return {
    profile: "companion",
    domains: ["work", "life"],
    default_domain: "work",
    scope_visibility: { "repo:*": ["work"], "life:*": ["life"] },
    quotas: {},
    has_snapshot: true,
    snapshot_rev: 42,
    pending_outbox: 0,
    pending_records: {},
    pending_proposals: {},
    pending_core: {},
    core: {
      "self.md": { name: "self.md", content: "Stay decoupled [note://n_20261201_a1]", updated_at: 10 },
      "counterpart.md": { name: "counterpart.md", content: "Fast iteration [note://n_20261202_b2]", updated_at: 10 },
    },
    slot_rules: [
      {
        slot_key: "redline.push",
        domain: "work",
        category: "redline",
        scope_filter: "*",
        statement: "Never push without explicit approval",
        decided_at: 1,
        active: true,
        anchors: ["h8c://mini/codex:s1#id10"],
      },
      {
        slot_key: "pref.life",
        domain: "life",
        category: "preference",
        scope_filter: "*",
        statement: "Keep evenings relaxed",
        decided_at: 2,
        active: true,
      },
    ],
    event_notes: [
      { id: "n_20261201_a1", domain: "work", kind: "decision", status_tag: "decided", title: "Decoupling", occurred_at: 1 },
    ],
    open_works: [
      { work_key: "spine-ui", domain: "work", status: "active", summary: "Refine UI", updated_at: 5, anchors: ["h8c://mini/codex:s1#id12"] },
    ],
    marks: [
      { trigger_key: "m1", valence: -1, hit_count: 18, half_life_days: 30, lesson: "Pass title", last_hit_at: 5, effective_weight: 0.92 },
    ],
    threads: [],
    trunk_nodes: [
      {
        id: "t1",
        level: 0,
        kind: "day",
        domain: "work",
        day_local: "2026-12-27",
        occurred_at: 10,
        covers_from: "2026-12-27",
        covers_to: "2026-12-27",
        summary_text: "Shipped UI [h8c://mini/codex:s1#id15]",
        created_at: 10,
      },
    ],
    proposals: [
      { id: "p1", domain: "work", kind: "rule_update", summary: "Update rule", status: "pending", created_at: 9 },
    ],
  };
}

test("buildSkeletonFromData builds above-ground vertebrae and folds domain-isolated ribs", () => {
  const view = makeView();
  assert.equal(BONE_ZONES.length, 5);
  assert.equal(isScopeVisible("life", "*", "repo:Hebi8/hebi8-spine", view, null), false);
  assert.equal(isScopeVisible("work", "*", "repo:Hebi8/hebi8-spine", view, null), true);

  const general = buildSkeletonFromData(view, null, "workspace:general");
  const repoOnly = buildSkeletonFromData(view, null, "repo:Hebi8/hebi8-spine");
  assert.equal(general.vertebrae[0].kind, "crown");
  assert.equal(general.vertebrae[0].buds, 1);
  assert.equal(general.vertebrae.every((v) => v.zone <= 3), true);
  assert.equal(general.vertebrae.every((v) => v.open), true);
  assert.equal(repoOnly.vertebrae.some((v) => !v.open), true);
});

test("computeResonantZones links cross-bone h8c and note anchors", () => {
  const view = makeView();
  const h8cRes = computeResonantZones(["h8c://mini/codex:s1#id99"], view, 2);
  assert.deepEqual(Array.from(h8cRes).sort(), [0, 2, 3, 4]);

  const noteRes = computeResonantZones(["note://n_20261201_a1"], view, 1);
  assert.deepEqual(Array.from(noteRes).sort(), [1, 3]);
});

test("deriveLiveMetabolism stays still when idle and reflects active background operations", () => {
  const view = makeView();
  const idleSync: SyncState = { cursors: [], running_keys: [], running_sessions: [], ws_clients: 1, pending_subsessions: 0, unprojected_compile: 0 };
  assert.equal(deriveLiveMetabolism(idleSync, view, false, false, 0, 1000), "still");
  assert.equal(deriveLiveMetabolism(idleSync, view, true, false, 0, 1000), "collecting");
  assert.equal(deriveLiveMetabolism({ ...idleSync, unprojected_compile: 2 }, view, false, false, 0, 1000), "compiling");
  assert.equal(deriveLiveMetabolism(idleSync, view, false, false, 2000, 1000), "growing");
});

test("classifySpecimen and distributeIntoStrands assign varied scales and source palettes", () => {
  const mk = (id: string, messages: number, source: UnifiedArchiveItem["source"]): UnifiedArchiveItem => ({
    id,
    plane: "h8c",
    source,
    key: `${source}:${id}`,
    title: id,
    messages,
    toolCalls: 0,
    updatedAtMs: 1000,
  });

  const s1 = classifySpecimen(mk("a", 80, "antigravity"), 1, false);
  const s2 = classifySpecimen(mk("b", 36, "codex"), 2, false);
  const s3 = classifySpecimen(mk("c", 16, "claude"), 3, false);
  const s4 = classifySpecimen(mk("d", 4, "gemini"), 4, false);
  const s5 = classifySpecimen(mk("e", 3, "chatgpt"), 5, true);

  assert.equal(s1.scale, "xl");
  assert.equal(s2.scale, "lg");
  assert.equal(s3.scale, "md");
  assert.equal(s4.scale, "sm");
  assert.equal(s5.scale, "xl");
  assert.notEqual(SPECIMEN_PALETTES.antigravity.bg, SPECIMEN_PALETTES.codex.bg);

  const strands = distributeIntoStrands([s1, s2, s3, s4, s5], 4);
  assert.equal(strands.length, 4);
  assert.equal(strands.reduce((acc, col) => acc + col.length, 0), 5);
});
