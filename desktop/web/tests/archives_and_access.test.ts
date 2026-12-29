import test from "node:test";
import assert from "node:assert/strict";
import {
  buildDistillAnchor,
  buildPromotedAliases,
  extractAnchoredIndex,
  filterArchiveItems,
  groupArchiveTree,
  isItemSpineAnchored,
  isNoiseSession,
  searchHitsToArchiveItems,
  unifyArchiveItems,
} from "../src/components/ArchivesView/archiveHelpers.ts";
import {
  describeSafariExtensionStatus,
  formatCodeSignBadge,
  formatManagedExtensionPath,
  getComponentUpdateState,
  mergeLocalStackStatus,
  needsSafariRestartAfterInstall,
  shouldShowWebChatPluginCard,
} from "../src/components/AccessView/stackBrowserHelpers.ts";
import { api } from "../src/api.ts";
import { resetPreviewStore, setPreviewModeForTest } from "../src/preview.ts";
import type { H8CSession, Session, SpineView, StackStatusResponse } from "../src/types.ts";

function makeH8C(overrides: Partial<H8CSession>): H8CSession {
  return {
    key: "claude:root",
    node: "mini",
    node_id: "node-mini",
    agent: "claude",
    title: "Root session",
    messages: 10,
    updated_at: "2026-12-20T10:00:00Z",
    ...overrides,
  };
}

function makeLocal(overrides: Partial<Session>): Session {
  return {
    session_key: "gemini:c1",
    rev: 1,
    provider: "gemini",
    conv_id: "c1",
    account_key: "acct-1",
    is_spawned: false,
    kind: "chat",
    title: "Local chat",
    scope_hint: "workspace:general",
    compile_policy: "compile",
    triage_state: "pending_triage",
    message_count: 4,
    tool_call_count: 0,
    created_at_ms: 1000,
    updated_at_ms: 2000,
    projected_rev: 0,
    raw_hash: "h",
    ...overrides,
  };
}

test("unifyArchiveItems deduplicates promoted_h8c only when present in H8C list", () => {
  const h8c = [makeH8C({ key: "webchat:gemini:c_prom", title: "Promoted H8C" })];
  const local = [
    makeLocal({ session_key: "gemini:c_prom", conv_id: "c_prom", triage_state: "promoted_h8c", title: "Promoted local" }),
    makeLocal({ session_key: "gemini:c_missing", conv_id: "c_missing", triage_state: "promoted_h8c", title: "Promoted offline" }),
    makeLocal({ session_key: "gemini:c_pend", conv_id: "c_pend", triage_state: "pending_triage", title: "Pending" }),
  ];

  const allItems = unifyArchiveItems(h8c, local, "all");
  assert.deepEqual(
    allItems.map((i) => `${i.plane}:${i.key}`),
    ["h8c:webchat:gemini:c_prom", "local:gemini:c_missing", "local:gemini:c_pend"],
  );
  assert.equal(unifyArchiveItems(h8c, local, "local").length, 3);
});

test("groupArchiveTree indents multi-hop subagents without cross-node collisions", () => {
  const items = unifyArchiveItems(
    [
      makeH8C({ key: "claude:root", node: "mini", node_id: "n1", title: "Mini Root", updated_at: "2026-12-22T00:00:00Z" }),
      makeH8C({ key: "claude:child1", node: "mini", node_id: "n1", title: "Mini Child", parent: "claude:root", spawned: true, updated_at: "2026-12-22T01:00:00Z" }),
      makeH8C({ key: "claude:grandchild", node: "mini", node_id: "n1", title: "Mini Grandchild", parent: "claude:child1", spawned: true, updated_at: "2026-12-22T02:00:00Z" }),
      makeH8C({ key: "claude:child2", node: "server-01", node_id: "n2", title: "Server Child", parent: "claude:root", spawned: true, updated_at: "2026-12-21T00:00:00Z" }),
    ],
    [],
    "h8c",
  );
  const rows = groupArchiveTree(items);
  assert.deepEqual(
    rows.map((r) => [r.item.node, r.item.key, r.depth, r.isChild]),
    [
      ["mini", "claude:root", 0, false],
      ["mini", "claude:child1", 1, true],
      ["mini", "claude:grandchild", 2, true],
      ["server-01", "claude:child2", 0, false],
    ],
  );
});

test("extractAnchoredIndex is node-scoped and covers event_notes and threads", () => {
  const view = {
    trunk_nodes: [{ anchors: ["h8c://mini/claude:a1@r3#id9"] }],
    slot_rules: [{ anchors: ["h8c://server-01/codex:b2"] }],
    event_notes: [{ anchor: "h8c://mini/claude:e4#id1" }],
    threads: [{ anchors: ["h8c://mac/claude:t5"] }],
    open_works: [],
    marks: [],
    proposals: [],
  } as unknown as SpineView;

  const idx = extractAnchoredIndex(view);
  const items = unifyArchiveItems(
    [
      makeH8C({ key: "claude:a1", node: "mini", node_id: "mini" }),
      makeH8C({ key: "claude:a1", node: "other", node_id: "other" }),
      makeH8C({ key: "claude:e4", node: "mini", node_id: "mini" }),
      makeH8C({ key: "claude:t5", node: "mac", node_id: "mac" }),
    ],
    [],
    "h8c",
  );
  assert.equal(isItemSpineAnchored(items[0], idx), true);
  assert.equal(isItemSpineAnchored(items[1], idx), false);
  assert.equal(isItemSpineAnchored(items[2], idx), true);
  assert.equal(isItemSpineAnchored(items[3], idx), true);
  assert.deepEqual(
    filterArchiveItems(items, { anchoredOnly: true, anchoredIndex: idx }).map((i) => `${i.node}:${i.key}`),
    ["mini:claude:a1", "mini:claude:e4", "mac:claude:t5"],
  );
});

test("searchHitsToArchiveItems merges h8c metadata and keeps hitCount separate from messages", () => {
  const meta = [makeH8C({ key: "claude:old", node: "mini", node_id: "n1", messages: 42, parent: "claude:root", spawned: true, agent: "claude" })];
  const hits = [{ key: "claude:old", node: "mini", node_id: "n1", title: "Old match", hits: 3, first: 11, rev: 2, updated_at: 5000 }];
  const direct = searchHitsToArchiveItems(hits, meta);
  assert.equal(direct[0].firstHitId, 11);
  assert.equal(direct[0].rev, 2);
  assert.equal(direct[0].hitCount, 3);
  assert.equal(direct[0].messages, 42);
  assert.equal(direct[0].parent, "claude:root");
  assert.equal(direct[0].spawned, true);
  assert.equal(isNoiseSession(direct[0]), false);
});

test("extractAnchoredIndex extracts inline anchors from tech_why and premise", () => {
  const view = {
    event_notes: [{ tech_why: "kept simple [h8c://mini/claude:dist1#id5]" }],
    slot_rules: [{ premise: "when reviewing [h8c://mac/codex:rule2]" }],
  } as unknown as SpineView;
  const idx = extractAnchoredIndex(view);
  assert.equal(idx.nodeScoped.has("mini/claude:dist1"), true);
  assert.equal(idx.nodeScoped.has("mac/codex:rule2"), true);
});

test("groupArchiveTree uses promotedAliases to keep unpromoted local child under H8C parent", () => {
  const h8c = [makeH8C({ key: "webchat:gemini:root1", node: "mini", node_id: "n1", title: "Promoted Root" })];
  const local = [
    makeLocal({ session_key: "gemini:root1", provider: "gemini", conv_id: "root1", triage_state: "promoted_h8c" }),
    makeLocal({ session_key: "gemini:sub1", provider: "gemini", conv_id: "sub1", parent_key: "gemini:root1", is_spawned: true, triage_state: "pending_triage" }),
  ];
  const aliases = buildPromotedAliases(h8c, local);
  const unified = unifyArchiveItems(h8c, local, "all");
  const rows = groupArchiveTree(unified, aliases);
  assert.deepEqual(rows.map((r) => [r.item.plane, r.item.key, r.depth]), [
    ["h8c", "webchat:gemini:root1", 0],
    ["local", "gemini:sub1", 1],
  ]);
});

test("isNoiseSession checks rawTitle before title fallback", () => {
  assert.equal(isNoiseSession({ project: "compiler-empty-cwd", title: "run", messages: 2 }), true);
  assert.equal(isNoiseSession({ rawTitle: "", title: "claude:empty", project: "", messages: 0 }), true);
  assert.equal(isNoiseSession({ rawTitle: "Real chat", title: "Real chat", project: "repo:spine-client", messages: 12 }), false);
});

test("buildDistillAnchor emits canonical h8c:// and webchat:// anchors", () => {
  const [h8cItem, localItem] = unifyArchiveItems(
    [makeH8C({ key: "claude:abc", node: "mini" })],
    [makeLocal({ provider: "gemini", conv_id: "g42", session_key: "gemini:g42" })],
    "all",
  );
  assert.equal(buildDistillAnchor(h8cItem, { id: 17 }), "h8c://mini/claude:abc#id17");
  assert.equal(buildDistillAnchor(localItem, { seq: 5 }), "webchat://gemini/g42#seq5");
});

test("unifyArchiveItems hides account_key project_path on webchat:* H8C sessions", () => {
  const [webItem, cliItem] = unifyArchiveItems(
    [
      makeH8C({ key: "webchat:gemini:g1", project: "", project_path: "gemini:2b6d99" }),
      makeH8C({ key: "claude:c1", project: "", project_path: "/Users/alice/repo/app" }),
    ],
    [],
    "h8c",
  );
  assert.equal(webItem.project, undefined);
  assert.equal(cliItem.project, "/Users/alice/repo/app");
});

test("stackBrowserHelpers formats codesign badges, preserves remote checks, and distinguishes update states", () => {
  assert.deepEqual(
    formatCodeSignBadge({ signed: true, adhoc: false, team_id: "TEAM1", authority: "Developer ID Application: Example Corp (TEAM1)" }),
    { label: "Developer ID", tone: "ok" },
  );
  assert.deepEqual(
    formatCodeSignBadge({ signed: true, adhoc: false, authority: "hebi8xc local signing" }),
    { label: "本地签名", tone: "warn" },
  );
  assert.deepEqual(formatCodeSignBadge({ signed: true, adhoc: true }), {
    label: "Ad-hoc",
    tone: "muted",
  });
  assert.deepEqual(formatCodeSignBadge({ signed: false, adhoc: false }), {
    label: "未签名",
    tone: "warn",
  });

  // Update states: never report "up_to_date" when unchecked or check_error is set!
  assert.equal(getComponentUpdateState({ name: "app", repo: "r", installed: true, current_version: "v0.1.0", update_available: false }, 0), "unchecked");
  assert.equal(getComponentUpdateState({ name: "app", repo: "r", installed: true, current_version: "v0.1.0", update_available: false, check_error: "offline" }, 1000), "check_failed");
  assert.equal(getComponentUpdateState({ name: "app", repo: "r", installed: true, current_version: "v0.1.0", latest_version: "v0.2.0", update_available: true }, 1000), "update_available");
  assert.equal(getComponentUpdateState({ name: "app", repo: "r", installed: true, current_version: "v0.2.0", latest_version: "v0.2.0", update_available: false }, 1000), "up_to_date");

  // Local check=0 refresh preserves prior remote check results across all 4 stack components.
  const prevChecked: StackStatusResponse = {
    os: "darwin",
    arch: "arm64",
    checked_at_ms: 1766000000000,
    components: {
      app: { name: "app", repo: "Hebi8/hebi8-spine", installed: true, current_version: "v0.1.0", latest_version: "v0.2.0", update_available: true },
      h8s: { name: "h8s", repo: "Hebi8/hebi8-spine", installed: true, current_version: "v0.2.1", latest_version: "v0.2.2", update_available: true },
      h8c: { name: "h8c", repo: "Hebi8/hebi8XC", installed: true, current_version: "v0.2.5", latest_version: "v0.2.5", update_available: false },
      webchat: { name: "webchat", repo: "Hebi8/h8c-webchat", installed: true, current_version: "v0.1.0", latest_version: "v0.1.1", update_available: true },
    },
  };
  const localRefresh: StackStatusResponse = {
    os: "darwin",
    arch: "arm64",
    components: {
      app: { name: "app", repo: "Hebi8/hebi8-spine", installed: true, current_version: "0.2.0", update_available: false },
      h8s: { name: "h8s", repo: "Hebi8/hebi8-spine", installed: true, current_version: "v0.2.1", update_available: false },
      h8c: { name: "h8c", repo: "Hebi8/hebi8XC", installed: true, current_version: "v0.2.5", update_available: false },
      webchat: { name: "webchat", repo: "Hebi8/h8c-webchat", installed: true, current_version: "v0.1.0", update_available: false },
    },
  };
  const merged = mergeLocalStackStatus(prevChecked, localRefresh);
  assert.equal(merged.checked_at_ms, 1766000000000);
  // "0.2.0" (without leading v) matches latest "v0.2.0" -> update_available must clear to false!
  assert.equal(merged.components.app.latest_version, "v0.2.0");
  assert.equal(merged.components.app.update_available, false);
  // Unchanged current_version "v0.2.1" preserves backend's update_available=true against "v0.2.2".
  assert.equal(merged.components.h8s.latest_version, "v0.2.2");
  assert.equal(merged.components.h8s.update_available, true);
  assert.equal(merged.components.webchat.latest_version, "v0.1.1");
  assert.equal(merged.components.webchat.update_available, true);

  // When CLI is already at latest_version (v0.2.0) but H8CWebChat.app is missing/outdated,
  // a cacheless local refresh preserves webchat.update_available=true, while a backend-evaluated
  // local refresh (latest_version populated) immediately clears it once deployed.
  const prevWebChatSafariLag: StackStatusResponse = {
    os: "darwin",
    arch: "arm64",
    checked_at_ms: 1766000000000,
    components: {
      webchat: { name: "webchat", repo: "Hebi8/h8c-webchat", installed: true, current_version: "v0.2.0", latest_version: "v0.2.0", update_available: true },
    },
  };
  const mergedNoCache = mergeLocalStackStatus(prevWebChatSafariLag, {
    os: "darwin",
    arch: "arm64",
    components: {
      webchat: { name: "webchat", repo: "Hebi8/h8c-webchat", installed: true, current_version: "v0.2.0", update_available: false },
    },
  });
  assert.equal(mergedNoCache.components.webchat.update_available, true);
  assert.equal(mergedNoCache.components.webchat.latest_version, "v0.2.0");

  const mergedDeployed = mergeLocalStackStatus(prevWebChatSafariLag, {
    os: "darwin",
    arch: "arm64",
    components: {
      webchat: { name: "webchat", repo: "Hebi8/h8c-webchat", installed: true, current_version: "v0.2.0", latest_version: "v0.2.0", update_available: false },
    },
  });
  assert.equal(mergedDeployed.components.webchat.update_available, false);
  assert.equal(mergedDeployed.components.webchat.latest_version, "v0.2.0");

  // Preserve previous remote check_error across local cached refreshes until a real remote check succeeds.
  const prevCheckFailed: StackStatusResponse = {
    os: "darwin",
    arch: "arm64",
    checked_at_ms: 1766000000000,
    components: {
      webchat: { name: "webchat", repo: "Hebi8/h8c-webchat", installed: true, current_version: "v0.2.0", check_error: "network offline", update_available: false },
    },
  };
  const mergedCachedAfterErr = mergeLocalStackStatus(prevCheckFailed, {
    os: "darwin",
    arch: "arm64",
    components: {
      webchat: { name: "webchat", repo: "Hebi8/h8c-webchat", installed: true, current_version: "v0.2.0", latest_version: "v0.2.0", update_available: false },
    },
  });
  assert.equal(mergedCachedAfterErr.components.webchat.check_error, "network offline");
  assert.equal(getComponentUpdateState(mergedCachedAfterErr.components.webchat, mergedCachedAfterErr.checked_at_ms), "check_failed");

  assert.equal(
    formatManagedExtensionPath("/Users/alice/Applications/SpineWebChatExtension"),
    "~/Applications/SpineWebChatExtension",
  );
  assert.equal(
    formatManagedExtensionPath("/home/bob/.local/share/spine-client/extension"),
    "~/.local/share/spine-client/extension",
  );
  assert.equal(formatManagedExtensionPath("/opt/spine/ext"), "/opt/spine/ext");
  assert.equal(formatManagedExtensionPath(""), "");
});

test("Safari extension helpers and preview open_safari_prefs action follow macOS contract", async () => {
  assert.equal(describeSafariExtensionStatus(null), null);
  assert.equal(
    describeSafariExtensionStatus({
      supported: false,
      appex_installed: false,
      pluginkit_registered: false,
      stale_safari_handle: false,
    }),
    null,
  );
  assert.deepEqual(
    describeSafariExtensionStatus({
      supported: true,
      appex_installed: true,
      ephemeral_host: true,
      pluginkit_registered: false,
      stale_safari_handle: false,
    }),
    { label: "临时卷运行中，请先拖入 /Applications", tone: "warn" },
  );
  assert.deepEqual(
    describeSafariExtensionStatus({
      supported: true,
      appex_installed: false,
      pluginkit_registered: false,
      stale_safari_handle: false,
    }),
    { label: "未安装 Safari .appex 宿主", tone: "muted" },
  );
  assert.deepEqual(
    describeSafariExtensionStatus({
      supported: true,
      appex_installed: true,
      pluginkit_registered: false,
      stale_safari_handle: false,
    }),
    { label: "待注册 PlugInKit", tone: "warn" },
  );
  assert.deepEqual(
    describeSafariExtensionStatus({
      supported: true,
      appex_installed: true,
      pluginkit_registered: true,
      stale_safari_handle: false,
    }),
    { label: "PlugInKit 已注册", tone: "ok" },
  );

  assert.equal(shouldShowWebChatPluginCard(null), false);
  assert.equal(
    shouldShowWebChatPluginCard({
      installed: false,
      endpoint: "http://127.0.0.1:17890",
      daemon_online: false,
      safari_extension: { supported: true, appex_installed: false, pluginkit_registered: false, stale_safari_handle: false },
    }),
    false,
  );
  assert.equal(
    shouldShowWebChatPluginCard({
      installed: false,
      endpoint: "http://127.0.0.1:17890",
      daemon_online: false,
      safari_extension: { supported: true, appex_installed: true, pluginkit_registered: false, stale_safari_handle: false },
    }),
    true,
  );
  assert.equal(
    shouldShowWebChatPluginCard({
      installed: false,
      endpoint: "http://127.0.0.1:17890",
      daemon_online: false,
      safari_extension: { supported: true, appex_installed: false, pluginkit_registered: false, stale_safari_handle: true },
    }),
    true,
  );

  assert.equal(needsSafariRestartAfterInstall({ ok: true, target: "app", results: [] }), false);
  assert.equal(
    needsSafariRestartAfterInstall({ ok: true, target: "app", safari_restart_needed: true, results: [] }),
    true,
  );
  assert.equal(
    needsSafariRestartAfterInstall({
      ok: true,
      target: "all",
      results: [{ target: "app", changed: true, safari_restart_needed: true }],
    }),
    true,
  );
  assert.equal(
    needsSafariRestartAfterInstall({
      ok: true,
      target: "webchat",
      results: [{ target: "webchat", changed: true, safari_restart_needed: true }],
    }),
    true,
  );

  setPreviewModeForTest(true);
  resetPreviewStore();
  try {
    const status = await api.getWebChatPluginStatus();
    assert.equal(status.safari_extension?.supported, true);
    assert.equal(status.safari_extension?.appex_installed, true);
    assert.equal(status.safari_extension?.host_app_path, "/Users/alice/Applications/H8CWebChat.app");
    assert.equal(
      status.safari_extension?.appex_path,
      "/Users/alice/Applications/H8CWebChat.app/Contents/PlugIns/H8CWebChatExtension.appex",
    );
    assert.equal(status.safari_extension?.bundle_id, "io.github.hebi8.h8c-webchat.app.Extension");
    assert.equal(status.safari_extension?.pluginkit_registered, true);
    assert.equal(status.safari_extension?.stale_safari_handle, false);

    const prefsRes = await api.runWebChatPluginAction({ action: "open_safari_prefs" });
    assert.equal(prefsRes.ok, true);
    assert.equal(prefsRes.action, "open_safari_prefs");
    assert.equal(prefsRes.prefs_opened, true);
    assert.equal(prefsRes.safari_extension?.pluginkit_registered, true);
  } finally {
    setPreviewModeForTest(null);
    resetPreviewStore();
  }
});
