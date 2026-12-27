import test from "node:test";
import assert from "node:assert/strict";
import {
  parseAnchorSource,
  parseDeviceKind,
  prismBucketTotals,
} from "../src/components/icons/sourceParser.ts";

test("parseAnchorSource classifies CLI agents across raw, cli://, and h8c:// refs", () => {
  assert.deepEqual(parseAnchorSource("claude"), {
    source: "claude",
    scheme: "raw",
    raw: "claude",
  });
  assert.equal(parseAnchorSource("claude-code").source, "claude");
  assert.equal(parseAnchorSource("codex").source, "codex");
  assert.equal(parseAnchorSource("antigravity").source, "antigravity");
  assert.equal(parseAnchorSource("agy").source, "antigravity");
  assert.equal(parseAnchorSource("hermes").source, "hermes");

  assert.equal(parseAnchorSource("cli://claude/session-1").source, "claude");
  assert.equal(parseAnchorSource("cli://codex/run-2").source, "codex");
  assert.equal(parseAnchorSource("cli://antigravity/task-3").source, "antigravity");
  assert.equal(parseAnchorSource("cli://hermes/job-4").source, "hermes");

  const h8cClaude = parseAnchorSource("h8c://mini/claude:abc123#id42");
  assert.equal(h8cClaude.scheme, "h8c");
  assert.equal(h8cClaude.source, "claude");
  assert.equal(h8cClaude.node, "mini");
  assert.equal(h8cClaude.key, "claude:abc123");
  assert.equal(h8cClaude.rev, undefined);
  assert.equal(h8cClaude.messageId, 42);

  const h8cRev = parseAnchorSource("h8c://mini/codex:abc@r53#id14");
  assert.equal(h8cRev.source, "codex");
  assert.equal(h8cRev.node, "mini");
  assert.equal(h8cRev.key, "codex:abc");
  assert.equal(h8cRev.rev, 53);
  assert.equal(h8cRev.messageId, 14);

  const h8cTs = parseAnchorSource("h8c://mini/antigravity:xyz@t1797509462529");
  assert.equal(h8cTs.source, "antigravity");
  assert.equal(h8cTs.node, "mini");
  assert.equal(h8cTs.key, "antigravity:xyz");
  assert.equal(h8cTs.rev, undefined);
});

test("parseAnchorSource classifies WebChat providers and differentiates claude-web from claude CLI", () => {
  assert.equal(parseAnchorSource("webchat:gemini").source, "gemini");
  assert.equal(parseAnchorSource("webchat:chatgpt:conv_1").source, "chatgpt");
  assert.equal(parseAnchorSource("webchat:claude:conv_2").source, "claude-web");
  assert.equal(parseAnchorSource("webchat:unknown").source, "staging");

  const h8cGem = parseAnchorSource("h8c://archive-node/webchat:gemini:g123#id7");
  assert.equal(h8cGem.source, "gemini");
  assert.equal(h8cGem.node, "archive-node");
  assert.equal(h8cGem.messageId, 7);

  assert.equal(
    parseAnchorSource("h8c://macbook/webchat:chatgpt:o99").source,
    "chatgpt",
  );
  assert.equal(
    parseAnchorSource("h8c://mini/webchat:claude:c88").source,
    "claude-web",
  );
});

test("parseAnchorSource handles legacy:// and unknown references gracefully", () => {
  assert.equal(parseAnchorSource("legacy://old/claude/sess1").source, "claude");
  assert.equal(parseAnchorSource("legacy://archive/gemini/123").source, "gemini");
  assert.equal(parseAnchorSource("legacy://archive/unknown/999").source, "unknown");
  assert.equal(parseAnchorSource("").source, "unknown");
});

test("parseDeviceKind maps mesh node names to hardware glyphs", () => {
  assert.equal(parseDeviceKind("mini"), "mini");
  assert.equal(parseDeviceKind("macbook-pro"), "macbook");
  assert.equal(parseDeviceKind("cloud-server"), "server");
  assert.equal(parseDeviceKind("vps-archive"), "server");
  assert.equal(parseDeviceKind("edge-nuc"), "node");
  assert.equal(parseDeviceKind("worker-edge"), "node");
});

test("prismBucketTotals counts locked, included, isolated, and clipped items", () => {
  const counts = prismBucketTotals([
    { status: "pinned_never_clipped" },
    { status: "pinned_never_clipped" },
    { status: "included" },
    { status: "domain_isolated" },
    { status: "scope_filtered" },
    { status: "budget_folded" },
    { status: "inactive" },
  ]);
  assert.deepEqual(counts, { locked: 2, included: 1, isolated: 2, clipped: 1 });
});
