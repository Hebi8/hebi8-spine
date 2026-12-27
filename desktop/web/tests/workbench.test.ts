import test from "node:test";
import assert from "node:assert/strict";
import {
  extractBootstrapNonce,
  flattenSessionTree,
  parsePastedTokenInput,
  resolveInheritedAccount,
  splitSpineOpening,
  visibleDomainsForScope,
} from "../src/api.ts";
import {
  accountRowKey,
  buildAccountPatch,
  buildAccountSavePayload,
  computeCoreDraftState,
  countRunes,
  describeSessionProjection,
  detectAccountRouteMode,
  filterVisibleMessages,
  formatAccountLabel,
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
    "子会话 (不直接投影 webchats)",
  );
  assert.equal(
    describeSessionProjection({ is_spawned: false, compile_policy: "compile", projected_rev: 2, rev: 2 }),
    "已投影至 h8s webchats",
  );
  assert.equal(
    describeSessionProjection({ is_spawned: false, compile_policy: "archive_only", projected_rev: 0, rev: 1 }),
    "archive_only (仅本地原片)",
  );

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
});

test("detectAccountRouteMode defaults inject_mode to manual and returns null for discovered rows", () => {
  const inherited: Account = { provider: "gemini", account_key: "*", compile_policy: "archive_only", inject_mode: "auto" };
  assert.equal(detectAccountRouteMode({ provider: "gemini", account_key: "g:1", discovered: true }, inherited), null);
  assert.equal(detectAccountRouteMode({ provider: "gemini", account_key: "g:2", compile_policy: "archive_only" }, null), "local_only");
  assert.equal(detectAccountRouteMode({ provider: "gemini", account_key: "g:3", compile_policy: "archive_only", inject_mode: "auto" }, null), "auto_archive_h8c");
  assert.equal(detectAccountRouteMode({ provider: "gemini", account_key: "g:4", compile_policy: "compile", inject_mode: "auto" }, null), "auto_h8c");
  assert.equal(detectAccountRouteMode({ provider: "gemini", account_key: "g:5", compile_policy: "compile", inject_mode: "manual" }, null), "legacy_manual");
});
