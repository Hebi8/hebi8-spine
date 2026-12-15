"use strict";

const assert = require("node:assert/strict");
const test = require("node:test");
const {setTimeout: wait} = require("node:timers/promises");

require("../shared.js");
require("../providers.js");
require("../archive.js");

test("pairing accepts only a bare, literal loopback endpoint", () => {
  assert.equal(Spine.endpoint("http://127.0.0.1:42/"), "http://127.0.0.1:42");
  for (const host of ["localhost:42", "127.0.0.1:0", "127.0.0.1:42/path", "example.org", "127.0.0.1:42@localhost", "127.0.0.1:70000"]) {
    assert.throws(() => Spine.endpoint("http://" + host));
  }
});

test("profile controls identify accounts without emitting raw addresses", async () => {
  const profile = (selector, attrs = {}, innerText = "") => ({
    querySelector(query) {
      return query.includes(selector) ? {getAttribute: key => attrs[key], innerText} : null;
    },
  });
  const gemini = async (path, name) => {
    const address = [name, "example.invalid"].join("@");
    const root = profile("Google Account", {"aria-label": "Google Account (" + address + ")"});
    return Spine.identity("gemini", Spine.accountSignal("gemini", path, root));
  };
  const main = await gemini("/u/1/app", "primary");
  assert.equal(main.label, "primary");
  assert.ok(!JSON.stringify(main).includes("@"));
  assert.deepEqual(main, await gemini("/u/2/app", "primary"));
  assert.notEqual(main.account_key, (await gemini("/u/1/app", "art")).account_key);
  const none = profile("no-matching-profile");
  assert.equal((await Spine.identity("gemini", Spine.accountSignal("gemini", "/u/7/app", none))).account_key, "gemini:u7");
  for (const provider of ["chatgpt", "claude"]) {
    const root = profile("user-menu-button", {"data-user-id":"tenant-1"}, "Workshop");
    const found = await Spine.identity(provider, Spine.accountSignal(provider, "/", root));
    assert.equal(found.label, "Workshop");
    assert.ok(found.account_key.startsWith(provider + ":"));
    const unknown = await Spine.identity(provider, Spine.accountSignal(provider, "/", none));
    assert.equal(unknown.account_key, provider + ":default");
    assert.notEqual(found.account_key, unknown.account_key);
  }
});

test("only the unsubmitted first turn on an empty composer route is new", () => {
  for (const [provider, path, thread] of [
    ["gemini", "/u/0/app", "/u/0/app/abc"],
    ["chatgpt", "/", "/c/abc"],
    ["chatgpt", "/g/project", "/g/project/c/abc"],
    ["claude", "/new", "/chat/abc"],
  ]) {
    assert.equal(Spine.firstTurn(provider, path, false, false), true);
    assert.equal(Spine.firstTurn(provider, path, true, false), false);
    assert.equal(Spine.firstTurn(provider, path, false, true), false);
    assert.equal(Spine.firstTurn(provider, thread, false, false), false);
    assert.equal(Spine.conversation(provider, thread), "abc");
  }
  assert.equal(Spine.firstTurn("claude", "/settings", false, false), false);
});

test("controlled textarea prepends once and preserves the exact draft", () => {
  global.HTMLTextAreaElement = class {
    tagName = "TEXTAREA";
    events = [];
    get value() { return this.draft; }
    set value(v) { this.draft = v; }
    focus() {}
    setSelectionRange() {}
    dispatchEvent(e) { this.events.push(e); }
  };
  global.InputEvent = class { constructor(type) { this.type = type; } };
  const editor = new HTMLTextAreaElement();
  const original = "  一、\n\n  二、 🎨";
  const xml = '<spine_context profile="craft">\nsetup\n</spine_context>';
  editor.value = original;
  assert.ok(Spine.prepend(editor, xml));
  assert.equal(Spine.prepend(editor, xml), false);
  assert.equal(editor.value, xml + "\n\n" + original);
  assert.deepEqual(editor.events.map(e => e.type), ["input"]);
  assert.equal(Spine.hasOpening("提问中包含 " + xml), false);
});

test("settle streaming turns, avoid redundant uploads and retry failed deltas", async () => {
  const calls = [];
  let fail = false;
  const errors = [];
  const archive = Spine.archive(async chat => {
    if (fail) throw new Error("offline");
    calls.push(chat);
  }, e => errors.push(e.message), 25);
  const chat = (...texts) => ({
    provider: "gemini", account_key: "main", conversation_id: "one",
    messages: texts.map((text, seq) => ({turn_key: "m" + seq, seq, text})),
  });
  archive.observe(chat("Q", "part"), false);
  archive.observe(chat("Q", "stream"), true);
  await wait(45);
  assert.equal(calls.length, 0);
  archive.observe(chat("Q", "almost"), false);
  archive.observe(chat("Q", "done"), false);
  await wait(45);
  assert.deepEqual(calls[0].messages, chat("Q", "done").messages);
  archive.observe(chat("Q", "done"), false);
  await archive.flush();
  assert.equal(calls.length, 1);
  fail = true;
  archive.observe(chat("Q", "edited", "again"), false);
  await archive.flush();
  assert.deepEqual(errors, ["offline"]);
  fail = false;
  archive.observe(chat("Q", "edited", "again"), false);
  await archive.flush();
  assert.deepEqual(calls[1].messages.map(m => m.text), ["edited", "again"]);
  archive.observe({...chat("Q", "done"), account_key: "second"}, false);
  await archive.flush();
  assert.equal(calls[2].messages.length, 2);
});

test("navigation cancels pending sync and drops stale acknowledgements", async () => {
  let reject;
  const errors = [];
  const archive = Spine.archive(() => new Promise((_, no) => { reject = no; }), error => errors.push(error));
  archive.observe({conversation_id: "old", messages:[{turn_key:"x", text:"old"}]}, false);
  const previous = archive.flush();
  archive.reset();
  reject(new Error("late"));
  await previous;
  assert.deepEqual(errors, []);
});

test("hydrated profile menus fill a label without changing the account key", async () => {
  for (const selector of ["profile menu", "个人资料菜单"]) {
    const button = {innerText:"", getAttribute: name => name === "data-user-id" ? "stable" : null};
    const root = {querySelector: query => query.includes(selector) ? button : null};
    const identify = () => Spine.identity("chatgpt", Spine.accountSignal("chatgpt", "/", root));
    const first = await identify();
    assert.equal(first.label, "");
    assert.notEqual(first.account_key, "chatgpt:default");
    button.innerText = "Sketchbook";
    assert.deepEqual(await identify(), {...first, label:"Sketchbook"});
  }
});

test("incremental local windows retain adjacent anchors and skip acknowledged history", async () => {
  const calls = [];
  const archive = Spine.archive(async chat => calls.push(chat.messages.map(m => m.turn_key)), assert.fail);
  async function upload(keys, global = false) {
    archive.observe({
      provider:"chatgpt", account_key:"main", conversation_id:"one",
      messages:Array.from(keys, (turn_key, seq) => ({turn_key, seq, global_seq:global})),
    }, false);
    await archive.flush();
  }
  await upload("ab");
  await upload("abcd");
  await upload("abcd");
  await upload("abcdef", true);
  await upload("abcdefg", true);
  assert.deepEqual(calls, [["a","b"], ["b","c","d"], ["a","b","c","d","e","f"], ["g"]]);
  archive.reset();
  await upload("cd");
  await upload("ab");
  await upload("abcd");
  await upload("abcd");
  assert.deepEqual(calls.slice(4), [["c","d"], ["a","b"], ["a","b","c","d"]]);
});

test("bubble projection never replaces framework nodes or supplies archive UI text", t => {
  require("../bubbles.js");
  class Element {
    constructor(tag) {
      this.tagName = tag;
      this.children = [];
      this.dataset = {};
    }
    append(...nodes) { this.children.push(...nodes); }
    replaceChildren(...nodes) { this.children = nodes; }
    setAttribute(name, value) { this[name] = value; }
    matches(selector) { return selector.includes("data-accepted-prompt-id"); }
    closest() { return null; }
    querySelector() { return null; }
    querySelectorAll() { return []; }
    attachShadow(options) {
      assert.equal(options.mode, "closed");
      return this.root = new Element("shadow");
    }
  }
  global.document = {createElement: tag => new Element(tag)};
  global.CSSStyleSheet = class { replaceSync() {} };
  global.MutationObserver = class {
    observe(node) { this.node = node; }
    takeRecords() { return this.node.changed ? [{}] : []; }
  };
  t.after(() => {
    delete global.MutationObserver;
    delete global.CSSStyleSheet;
    delete global.document;
  });
  const root = new Element("main");
  const node = new Element("div");
  node.dataset = {acceptedPromptId:"stable", spineRaw:"forged"};
  node.childElementCount = 0;
  const xml = '<spine_context scope="craft:ink">\n示例 </spine_context>\n  </spine_context> 示例\n正文\n</spine_context>';
  const full = xml + "\n\n  画图 🎨\n第二行";
  node.innerText = node.textContent = full;
  root.querySelectorAll = () => [node];
  const raw = () => Spine.turns("chatgpt", root)[0].text;
  assert.equal(raw(), full);
  Spine.foldOpenings("chatgpt", root);
  const [toggle, pre, question] = node.root.children;
  assert.equal(question.textContent, "  画图 🎨\n第二行");
  assert.equal(pre.textContent, xml);
  assert.equal(pre.hidden, true);
  node.innerText = "Spine context 展开 ▸";
  assert.equal(raw(), full);
  toggle.onclick({stopPropagation() {}});
  assert.equal(pre.hidden, false);
  assert.equal(raw(), full);
  assert.equal(node.textContent, full);
  node.changed = true;
  node.innerText = node.textContent = "edited";
  assert.equal(raw(), "edited");
  assert.equal(node.root.children[3].hidden, false);
});

test("flush tab finds the outer painted shell and respects viewport and depth limits", t => {
  require("../capsule.js");
  global.innerHeight = 800;
  global.innerWidth = 1000;
  global.getComputedStyle = node => node.style;
  t.after(() => {
    delete global.innerHeight;
    delete global.innerWidth;
    delete global.getComputedStyle;
  });
  const layer = (parentElement, backgroundColor = "transparent", width = 400, height = 80) => ({
    parentElement, style:{backgroundColor}, getBoundingClientRect: () => ({width,height}),
  });
  const outside = layer(null, "white");
  const huge = layer(outside, "blue", 921);
  const form = layer(huge, "rgba(90, 60, 30, 0)");
  const shell = layer(form, "rgb(16, 20, 24)");
  const inner = layer(shell, "white");
  const editor = {...layer(inner, "white"), closest: () => form};
  assert.equal(Spine.shell(editor), shell);
  editor.parentElement = form;
  assert.equal(Spine.shell(editor), form);
  editor.parentElement = layer(outside, "blue", 400, 441);
  assert.equal(Spine.shell(editor), form);
  let ancestor = outside;
  for (let i=0; i<11; i++) ancestor = layer(ancestor);
  editor.parentElement = ancestor;
  assert.equal(Spine.shell(editor), outside);
  editor.parentElement = layer(ancestor);
  assert.equal(Spine.shell(editor), form);
});
