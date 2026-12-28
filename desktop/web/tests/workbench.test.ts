import test from "node:test";
import assert from "node:assert/strict";
import {
  api,
  connectLiveSocket,
  consumeUrlBootstrapIfPresent,
  extractBootstrapNonce,
  flattenSessionTree,
  loginWithPairingToken,
  logoutSession,
  parsePastedTokenInput,
  resolveInheritedAccount,
  setStoredToken,
  splitSpineOpening,
  visibleDomainsForScope,
} from "../src/api.ts";
import { resetPreviewStore, setPreviewModeForTest } from "../src/preview.ts";
import {
  accountRowKey,
  buildAccountPatch,
  buildAccountSavePayload,
  computeCoreDraftState,
  countRunes,
  describeSessionProjection,
  filterVisibleMessages,
  formatAccountLabel,
  formatEndpointPortBadge,
  resolveRootSessionKey,
} from "../src/components/workbenchHelpers.ts";
import type { Account, Message, SessionTreeNode } from "../src/types.ts";

test("extractBootstrapNonce parses URL hash bootstrap parameter cleanly", () => {
  assert.equal(extractBootstrapNonce("#bootstrap=swcn_abc123"), "swcn_abc123");
  assert.equal(extractBootstrapNonce("#bootstrap=swcn%3Aencoded&other=1"), "swcn:encoded");
  assert.equal(extractBootstrapNonce(""), "");
  assert.equal(extractBootstrapNonce("#other=1"), "");
});

test("parsePastedTokenInput accepts both raw pairing token and swc pairing JSON", () => {
  assert.equal(parsePastedTokenInput("  tok_raw_123  "), "tok_raw_123");
  assert.equal(
    parsePastedTokenInput('{"endpoint":"http://127.0.0.1:17880","token":"tok_json_456"}'),
    "tok_json_456",
  );
});

test("splitSpineOpening extracts scope and trailing user question", () => {
  const sample = `<spine_context profile="companion" mode="interactive">\n- 当前时间：2026-12-21｜场域：repo:Hebi8/hebi8-spine｜节点：mini\n</spine_context>\n\n帮我看一下这个架构`;
  const res = splitSpineOpening(sample);
  assert.ok(res);
  assert.equal(res.scope, "repo:Hebi8/hebi8-spine");
  assert.equal(res.rest, "帮我看一下这个架构");
  assert.equal(splitSpineOpening("普通问题不含开局块"), null);
});

test("visibleDomainsForScope and resolveInheritedAccount preserve h8s lens and archive_only inheritance", () => {
  const vis = { "repo:*": ["work"], "repo:personal/diary": ["life"] };
  assert.deepEqual(visibleDomainsForScope("repo:Hebi8/hebi8-spine", ["work", "life"], vis), [
    "work",
  ]);
  assert.deepEqual(visibleDomainsForScope("repo:personal/diary", ["work", "life"], vis), ["life"]);
  assert.deepEqual(visibleDomainsForScope("workspace:general", ["work", "life"], vis), [
    "work",
    "life",
  ]);

  const accts: Account[] = [
    {
      provider: "*",
      account_key: "*",
      scope: "workspace:general",
      inject_mode: "manual",
      compile_policy: "compile",
    },
    {
      provider: "gemini",
      account_key: "*",
      scope: "craft:art",
      inject_mode: "off",
      compile_policy: "archive_only",
    },
    {
      provider: "gemini",
      account_key: "gemini:sub1",
      label: "Art Alt",
      discovered: true,
    },
  ];
  const resolved = resolveInheritedAccount(accts, "gemini", "gemini:sub1");
  assert.equal(resolved.compile_policy, "archive_only");
  assert.equal(resolved.inject_mode, "off");
  assert.equal(resolved.scope, "craft:art");
  assert.equal(resolved.label, "Art Alt");
});

test("flattenSessionTree preserves depth order across 2-hop Gemini subagent trees", () => {
  const mkNode = (key: string, children: SessionTreeNode[] = []): SessionTreeNode => ({
    session: {
      session_key: key,
      rev: 1,
      provider: "gemini",
      conv_id: key.split(":")[1],
      account_key: "gemini:a",
      is_spawned: key !== "gemini:c_root",
      kind: key === "gemini:c_root" ? "task" : "subagent",
      title: key,
      scope_hint: "workspace:general",
      compile_policy: "compile",
      message_count: 1,
      tool_call_count: 0,
      created_at_ms: 1000,
      updated_at_ms: 1000,
      projected_rev: 0,
      raw_hash: "h",
    },
    messages: [],
    children,
  });

  const tree = mkNode("gemini:c_root", [
    mkNode("gemini:c_sub1", [mkNode("gemini:c_sub1_hop2")]),
    mkNode("gemini:c_sub2"),
  ]);
  const flat = flattenSessionTree(tree).map((x) => [x.node.session.session_key, x.depth]);
  assert.deepEqual(flat, [
    ["gemini:c_root", 0],
    ["gemini:c_sub1", 1],
    ["gemini:c_sub1_hop2", 2],
    ["gemini:c_sub2", 1],
  ]);
});

test("computeCoreDraftState counts unicode runes and flags remote conflict only when dirty", () => {
  assert.equal(countRunes("心核😀"), 3);
  const clean = computeCoreDraftState({
    coreTarget: "self.md",
    draft: "hello",
    loadedContent: "hello",
    loadedUpdatedAt: 100,
    remoteUpdatedAt: 200,
    quotas: { self_max_runes: 300, counterpart_max_runes: 400 },
  });
  assert.equal(clean.isDirty, false);
  assert.equal(clean.hasRemoteUpdate, false);
  assert.equal(clean.maxRunes, 300);

  const conflict = computeCoreDraftState({
    coreTarget: "counterpart.md",
    draft: "edited",
    loadedContent: "hello",
    loadedUpdatedAt: 100,
    remoteUpdatedAt: 200,
  });
  assert.equal(conflict.isDirty, true);
  assert.equal(conflict.hasRemoteUpdate, true);
  assert.equal(conflict.maxRunes, 450);
});

test("session and message view-model helpers handle spawned roots, projection status, and approval echoes", () => {
  assert.equal(
    resolveRootSessionKey({ is_spawned: true, parent_key: "gemini:root", session_key: "gemini:sub" }),
    "gemini:root",
  );
  assert.equal(
    resolveRootSessionKey({ is_spawned: false, parent_key: undefined, session_key: "gemini:root" }),
    "gemini:root",
  );
  assert.equal(
    describeSessionProjection({ is_spawned: true, compile_policy: "compile", projected_rev: 2, rev: 2 }),
    "子会话 (不单独投影主会话列表)",
  );
  assert.equal(
    describeSessionProjection({ is_spawned: false, compile_policy: "compile", projected_rev: 2, rev: 2 }),
    "已归档至 h8c (webchat:*)",
  );
  assert.equal(
    describeSessionProjection({ is_spawned: false, compile_policy: "archive_only", projected_rev: 0, rev: 1 }),
    "archive_only (仅归档免编译)",
  );
  assert.equal(formatEndpointPortBadge("http://127.0.0.1:18999"), ":18999");
  assert.equal(formatEndpointPortBadge("http://localhost:19001/api"), ":19001");
  assert.equal(formatEndpointPortBadge(""), ":17890");
  assert.equal(formatEndpointPortBadge(undefined, ":19999"), ":19999");
  assert.equal(formatEndpointPortBadge("http://127.0.0.1"), ":17890"); assert.equal(formatEndpointPortBadge("http://127.0.0.1:80"), ":80"); assert.equal(formatEndpointPortBadge("https://127.0.0.1:443/api"), ":443");

  const labels = new Map<string, string>([["gemini:acct1", "Work Gemini"]]);
  assert.equal(formatAccountLabel(labels, "gemini", "acct1"), "Work Gemini");
  assert.equal(formatAccountLabel(labels, "chatgpt", "chatgpt:1234567890"), "12345678");

  const mkMsg = (seq: number, isApprovalEcho: boolean): Message => ({
    turn_key: `t${seq}`,
    seq,
    role: "user",
    text: `m${seq}`,
    is_approval_echo: isApprovalEcho,
  });
  const msgs = [mkMsg(1, false), mkMsg(2, true), mkMsg(3, false)];
  const hidden = filterVisibleMessages(msgs, false);
  assert.equal(hidden.approvalCount, 1);
  assert.deepEqual(hidden.visible.map((m) => m.seq), [1, 3]);
  const shown = filterVisibleMessages(msgs, true);
  assert.equal(shown.approvalCount, 1);
  assert.equal(shown.visible.length, 3);
});

test("buildAccountPatch and buildAccountSavePayload preserve discovered inheritance until route edited", () => {
  const accounts: Account[] = [
    {
      provider: "*",
      account_key: "*",
      scope: "workspace:general",
      inject_mode: "manual",
      compile_policy: "compile",
    },
    {
      provider: "gemini",
      account_key: "*",
      scope: "repo:Hebi8/hebi8-spine",
      domain: "work",
      inject_mode: "auto",
      compile_policy: "compile",
    },
    {
      provider: "gemini",
      account_key: "gemini:u1",
      discovered: true,
    },
  ];
  const orig = accounts[2];
  assert.equal(accountRowKey(orig), "gemini::gemini:u1");

  const labelOnly = buildAccountPatch(orig, orig, { label: "Primary" }, accounts, ["work", "life"], {
    "repo:*": ["work"],
  });
  assert.equal(labelOnly.discovered, true);
  assert.equal(labelOnly.label_explicit, true);
  assert.deepEqual(buildAccountSavePayload(orig, labelOnly), {
    provider: "gemini",
    account_key: "gemini:u1",
    label: "Primary",
    discovered: true,
    label_explicit: true,
  });

  const routed = buildAccountPatch(
    orig,
    labelOnly,
    { scope: "repo:personal/diary" },
    accounts,
    ["work", "life"],
    { "repo:*": ["work"], "repo:personal/diary": ["life"] },
  );
  assert.equal(routed.discovered, false);
  assert.equal(routed.label, "Primary");
  assert.equal(routed.domain, "");
  assert.equal(buildAccountSavePayload(orig, routed).discovered, false);

  // compile_policy and inject_mode remain orthogonal when patched independently.
  const archiveOnlyAuto = buildAccountPatch(orig, routed, { compile_policy: "archive_only" }, accounts, ["work", "life"], {
    "repo:*": ["work"],
  });
  assert.equal(archiveOnlyAuto.compile_policy, "archive_only");
  assert.equal(archiveOnlyAuto.inject_mode, "auto");
  const archiveOnlyOff = buildAccountPatch(orig, archiveOnlyAuto, { inject_mode: "off" }, accounts, ["work", "life"], {
    "repo:*": ["work"],
  });
  assert.equal(archiveOnlyOff.compile_policy, "archive_only");
  assert.equal(archiveOnlyOff.inject_mode, "off");
});

test("preview mode serves all 5 bone zones, prism, h8c archives, stack status, and stateful mutations with zero network or storage", async () => {
  const origFetch = globalThis.fetch;
  const origWS = globalThis.WebSocket;
  const origStorage = (globalThis as Record<string, unknown>).localStorage;

  let fetchCalls = 0;
  let wsCalls = 0;
  let storageWrites = 0;

  globalThis.fetch = (async () => {
    fetchCalls += 1;
    throw new Error("unexpected network fetch in preview mode");
  }) as unknown as typeof fetch;
  globalThis.WebSocket = (function () {
    wsCalls += 1;
    throw new Error("unexpected WebSocket in preview mode");
  }) as unknown as typeof WebSocket;
  (globalThis as Record<string, unknown>).localStorage = {
    getItem: () => null,
    setItem: () => { storageWrites += 1; },
    removeItem: () => { storageWrites += 1; },
  };

  setPreviewModeForTest(true);
  resetPreviewStore();
  try {
    assert.equal(await consumeUrlBootstrapIfPresent(), true);
    const disconnect = connectLiveSocket(() => {});
    disconnect();
    await logoutSession();
    await loginWithPairingToken("tok_preview_relogin");
    await loginWithPairingToken('{"endpoint":"http://127.0.0.1:17880","token":"tok_preview_json"}');
    setStoredToken("");

    const view = await api.getSpineView();
    assert.ok(view.proposals.length >= 1, "zone 0 proposals");
    assert.ok(view.open_works.length >= 1, "zone 0 open_works");
    assert.ok(view.threads.length >= 1, "zone 0 threads");
    assert.ok(view.core["root.md"]?.content && view.core["self.md"]?.content && view.core["counterpart.md"]?.content, "zone 1 core");
    assert.ok(view.slot_rules.length >= 2 && view.marks.length >= 1, "zone 2 rules and marks");
    assert.ok(view.trunk_nodes.length >= 2 && view.event_notes.length >= 2, "zone 3 trunk and notes");

    const prism = await api.getSpinePrism({ scope: "repo:acme/sync-bus", mode: "interactive" });
    assert.deepEqual(prism.visible_domains, ["work"]);
    assert.ok(prism.xml.includes("<spine_context"));
    assert.ok(prism.items.some((i) => i.status === "domain_isolated"));

    const h8cStatus = await api.getH8CStatus();
    assert.equal(h8cStatus.online, true);
    const h8cSess = await api.listH8CSessions();
    assert.ok((h8cSess.sessions?.length || 0) >= 2, "zone 4 h8c sessions");
    const h8cMsgs = await api.getH8CMessages({ key: h8cSess.sessions![0].key });
    assert.ok((h8cMsgs.messages?.length || 0) >= 2);
    const h8cSearch = await api.searchH8C({ q: "feed_epoch" });
    assert.ok((h8cSearch.hits?.length || 0) >= 1);

    const stack = await api.getStackStatus({ check: true });
    assert.ok(stack.components.app?.installed && stack.components.h8s?.installed && stack.components.h8c?.installed);
    const plugin = await api.getWebChatPluginStatus();
    assert.equal(plugin.daemon_online, true);

    // Stateful mutations: core edit, proposal approval, account upsert, compile.
    const startRev = view.snapshot_rev;
    await api.editCore("self.md", "Updated preview self core.", view.core["self.md"].updated_at);
    await api.recordSpine("proposal", { target_id: view.proposals[0].id, verdict: "approve" });
    await api.saveAccount({ provider: "chatgpt", account_key: "chatgpt:alice-dev", scope: "repo:acme/sync-bus", domain: "work", inject_mode: "manual", compile_policy: "compile" });
    const compileRes = await api.compileSpine({ ignore_quiet_window: true });
    assert.ok(compileRes.output.includes("preview compile ok"));

    const after = await api.getSpineView();
    assert.equal(after.core["self.md"].content, "Updated preview self core.");
    assert.equal(after.proposals.length, view.proposals.length - 1);
    assert.ok(after.snapshot_rev > startRev);
    const accts = await api.listAccounts();
    assert.ok(accts.some((a) => a.account_key === "chatgpt:alice-dev"));

    assert.equal(fetchCalls, 0);
    assert.equal(wsCalls, 0);
    assert.equal(storageWrites, 0);
  } finally {
    setPreviewModeForTest(null);
    resetPreviewStore();
    globalThis.fetch = origFetch;
    globalThis.WebSocket = origWS;
    (globalThis as Record<string, unknown>).localStorage = origStorage;
  }
});
