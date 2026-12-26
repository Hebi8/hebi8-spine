"use strict";

globalThis.crypto ??= require("node:crypto").webcrypto;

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

test("message rejects cleanly when extension background returns empty response", async t => {
  global.chrome = {runtime: {sendMessage: async () => undefined}};
  t.after(() => { delete global.chrome; });
  await assert.rejects(() => Spine.message("ping"), /extension background did not respond/);
});

test("profile controls identify accounts without emitting raw addresses", async () => {
  const profile = (selector, attrs = {}, innerText = "") => ({
    querySelectorAll(query) {
      return query.includes(selector) ? [{getAttribute: key => attrs[key], innerText}] : [];
    },
    querySelector() { return null; },
  });
  const gemini = async (path, name, label = "Google Account") => {
    const address = [name, "example.invalid"].join("@");
    const root = profile(label, {"aria-label": label + " (" + address + ")"});
    return Spine.identity("gemini", Spine.accountSignal("gemini", path, root));
  };
  const main = await gemini("/u/1/app", "primary");
  assert.equal(main.label, "primary");
  assert.ok(!JSON.stringify(main).includes("@"));
  assert.deepEqual(main, await gemini("/u/2/app", "primary"));
  assert.deepEqual(main, await gemini("/u/3/app", "primary", "Google 帳戶"));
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

test("hydrating controls, icon glyphs and plan badges do not create new identities", async () => {
  const button = (innerText, attrs = {}) => ({innerText, getAttribute: key => attrs[key]});
  const signal = (provider, ...controls) => Spine.accountSignal(provider, "/", {
    querySelectorAll: () => controls, querySelector: () => null,
  });
  const busy = button("Initials", {"aria-busy":"true"});
  for (const provider of ["chatgpt", "claude"]) {
    for (const name of ["He", "Li", "Yu"]) {
      assert.equal(signal(provider,button(name)).id, name);
    }
    for (const placeholder of [
      "正在加载个人资料", "正在加载个人资料D", "載入中…", "Loading profile…A", "Loading your profile",
      "プロフィールを読み込んでいます", "読み込み中", "\ue027", "\u200d\u0007\uFE0F", "·Pro\ue027", "▼", "✦", "A", "AB",
    ]) {
      assert.equal(signal(provider, busy, button(placeholder)).id, "", placeholder);
    }
    const clean = signal(provider, button("Studio"));
    assert.deepEqual(clean, {fallback:"default", id:"Studio", label:"Studio"});
    for (const badge of ["·Pro", " · Max", "·Free", "·Plus", " · Team", "\nEnterprise", " Business", "・Pro"]) {
      const current = signal(provider, busy, button("\ue027\u200bStu\u0000dio" + badge + "\ue027"));
      assert.deepEqual(current, clean);
    }
    const id = signal(provider, button("Studio"), button("Loading", {"data-account-id":"tenant"}));
    assert.equal(id.id, "tenant");
    const email = ["PROFILE","example.invalid"].join("@");
    const mail = signal(provider, button("Studio"), button("Workspace", {title:email}));
    assert.equal(mail.id, email.toLowerCase());
    assert.ok(!JSON.stringify(await Spine.identity(provider,mail)).includes("@"));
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
    const root = {querySelectorAll: query => query.includes(selector) ? [button] : [], querySelector: () => null};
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

function bubbleDOM(t) {
  require("../bubbles.js");
  class Element {
    constructor(tag) {
      this.tagName = tag.toUpperCase();
      this.nodeType = 1;
      this.children = [];
      this.dataset = {};
    }
    append(...nodes) { this.children.push(...nodes); }
    get childNodes() { return this.children; }
    get childElementCount() { return this.children.filter(n => n.nodeType === 1).length; }
    contains(n) { return this.children.includes(n); }
    getAttribute(name) { return this[name]; }
    replaceChildren(...nodes) { this.children = nodes; }
    setAttribute(name, value) { this[name] = value; }
    matches(selector) { return selector.includes(this.userSelector || "data-accepted-prompt-id"); }
    closest() { return null; }
    querySelector() { return null; }
    querySelectorAll() { return []; }
    attachShadow(options) {
      assert.equal(options.mode, "closed");
      return this.root = new Element("shadow");
    }
  }
  global.document = {createElement: tag => new Element(tag)};
  global.CSSStyleSheet = class { replaceSync(css) { this.css = css; } };
  global.MutationObserver = class {
    observe(node) { this.node = node; }
    disconnect() {}
    takeRecords() { return this.node.changed ? [{}] : []; }
  };
  t.after(() => {
    delete global.MutationObserver;
    delete global.CSSStyleSheet;
    delete global.document;
  });
  return Element;
}

test("bubble projection never replaces framework nodes or supplies archive UI text", t => {
  const Element = bubbleDOM(t);
  const root = new Element("main");
  const node = new Element("div");
  node.dataset = {acceptedPromptId:"stable", spineRaw:"forged"};
  const xml = '<spine_context scope="craft:ink">\n示例 </spine_context>\n  </spine_context> 示例\n正文\n</spine_context>';
  const full = xml + "\n\n \t\n\n\n  画图 🎨\n第二行";
  node.innerText = node.textContent = full;
  root.querySelectorAll = () => [node];
  const raw = () => Spine.turns("chatgpt", root)[0].text;
  assert.equal(raw(), full);
  Spine.foldOpenings("chatgpt", root);
  const [toggle, pre, question] = node.root.children;
  assert.equal(question.textContent, "画图 🎨\n第二行");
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

test("Gemini skipped layout keeps block and break boundaries without hidden controls", t => {
  const Element = bubbleDOM(t);
  const node = new Element("user-query");
  node.userSelector = "user-query";
  const body = new Element("div");
  const block = (tag, text) => {
    const el = new Element(tag);
    el.append({nodeType:3, textContent:text});
    return el;
  };
  const blank = new Element("p");
  blank.append(new Element("br"));
  const question = block("div", "问题");
  question.append(new Element("br"), block("span", "第二行"));
  body.append(block("p", "<spine_context>"), block("blockquote", "旧方案"),
    Object.assign(block("p", "隐藏"), {hidden:true}),
    Object.assign(block("span", "按钮"), {"aria-hidden":"true"}),
    block("p", "</spine_context>"), blank, question);
  body.innerText = "";
  node.textContent = body.textContent = "<spine_context>旧方案隐藏按钮</spine_context>问题第二行";
  node.querySelectorAll = selector => selector === ".query-text" ? [body] : [];
  const root = {querySelectorAll:() => [node]};
  Spine.foldOpenings("gemini", root);
  assert.equal(Spine.turns("gemini", root)[0].text, "<spine_context>\n旧方案\n</spine_context>\n\n问题\n第二行");
  assert.equal(body.root.children[2].textContent, "问题\n第二行");
});

test("Gemini prompt lines exclude the screen reader heading and retain empty lines", t => {
  const Element = bubbleDOM(t);
  const node = new Element("user-query");
  node.userSelector = "user-query";
  const body = new Element("div");
  const xml = "<spine_context>\nFirst\n\nSecond\n</spine_context>";
  const raw = xml + "\n\nQuestion";
  const lines = raw.split("\n").map(textContent => ({textContent}));
  body.querySelectorAll = selector => selector === ".query-text-line" ? lines : [];
  node.querySelectorAll = selector => selector === ".query-text" ? [body] : [];
  node.textContent = body.innerText = "你说 " + xml.slice(0,20) + raw;
  const root = {querySelectorAll:() => [node]};
  assert.equal(Spine.turns("gemini",root)[0].text,raw);
  Spine.foldOpenings("gemini",root);
  assert.equal(body.root.children[1].textContent,xml);
  assert.equal(body.root.children[2].textContent,"Question");
  assert.equal(Spine.turns("gemini",root)[0].text,raw);
});

test("ChatGPT inline code preserves literal newlines before the accepted prompt mounts", t => {
  const Element = bubbleDOM(t);
  const node = new Element("div");
  node.userSelector = "data-user-message-bubble";
  const text = textContent => ({nodeType:3,textContent});
  const code = new Element("code");
  code.append(text("sample"));
  node.append(text("<spine_context>\n"),code,text("\n</spine_context>\n\nQuestion"));
  const raw = "<spine_context>\nsample\n</spine_context>\n\nQuestion";
  node.textContent = raw;
  node.innerText = raw.replace(/\s+/g," ");
  const root = {querySelectorAll:selector => node.matches(selector) ? [node] : []};
  Spine.foldOpenings("chatgpt",root);
  const [toggle, pre, body] = node.root.children;
  assert.equal(toggle.hidden,false);
  assert.equal(pre.textContent,raw.split("\n\n")[0]);
  assert.equal(body.textContent,"Question");
  assert.deepEqual(Spine.turns("chatgpt",root),[]);
  node.userSelector = "data-accepted-prompt-id";
  assert.equal(Spine.turns("chatgpt",root)[0].text,raw);
});

test("Claude folds only the split opening and archives the following code once", t => {
  const Element = bubbleDOM(t);
  const node = new Element("div");
  node.userSelector = "user-message";
  const parts = ["<spine_context>\n前段", "后段\n</spine_context>\n\n问题", "  const x = 1;", "后文"]
    .map((text, i) => Object.assign(new Element(i === 2 ? "pre" : "p"), {innerText:text, textContent:text}));
  const code = Object.assign(new Element("code"), {innerText:parts[2].innerText});
  code.append({nodeType:3, textContent:code.innerText});
  parts[2].append(code);
  node.textContent = parts.map(p => p.textContent).join("");
  node.querySelectorAll = selector => [parts[0], parts[1], ...(selector.includes(", pre") ? [parts[2]] : []), code, parts[3]];
  const root = {querySelectorAll:() => [node]};
  Spine.foldOpenings("claude", root);
  assert.equal(node.root, undefined);
  assert.equal(parts[0].root.children[1].textContent, "<spine_context>\n前段\n\n后段\n</spine_context>");
  assert.equal(parts[0].root.children[2].textContent, "问题");
  assert.equal(parts[1].root.children[3].hidden, true);
  const peerStyle = parts[1].root.adoptedStyleSheets[1];
  assert.match(peerStyle.css,/:host .*display:none/);
  assert.equal(parts[2].root, undefined);
  assert.equal(parts[3].root, undefined);
  assert.equal(Spine.turns("claude", root)[0].text, parts.map(p => p.textContent).join("\n\n"));
  node.changed = true;
  parts[0].innerText = parts[0].textContent = "edited";
  Spine.turns("claude",root);
  assert.equal(peerStyle.css,"");
  assert.equal(parts[1].root.children[3].hidden,false);
});

test("Claude reads literal lines across the whole opening before pre-wrap loads", t => {
  const Element = bubbleDOM(t);
  const user = new Element("div");
  user.userSelector = "user-message";
  const chunks = ["<spine_context>\nFirst", "Second\n  indented", "Last\n</spine_context>\n\nQuestion"];
  const parts = chunks.map(textContent => Object.assign(new Element("p"), {
    textContent, innerText:textContent.replace(/\s+/g," "),
  }));
  const inline = new Element("span");
  inline.append({nodeType:3,textContent:chunks[1]});
  parts[1].append(inline);
  user.textContent = chunks.join("");
  user.querySelectorAll = () => parts;
  const root = {querySelectorAll:() => [user]};
  const raw = chunks.join("\n\n");
  assert.equal(Spine.turns("claude",root)[0].text,raw);
  Spine.foldOpenings("claude",root);
  assert.equal(parts[0].root.children[1].textContent,raw.split("\n\nQuestion")[0]);
  assert.equal(parts[0].root.children[2].textContent,"Question");
  assert.equal(Spine.turns("claude",root)[0].text,raw);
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

test("flush tab reads CSS Color 4 lightness and RGB channels on transparent shells", t => {
  require("../capsule.js");
  global.document = {body:{backgroundColor:"transparent"}, documentElement:{backgroundColor:"transparent"}};
  global.getComputedStyle = node => node;
  t.after(() => {
    delete global.document;
    delete global.getComputedStyle;
  });
  for (const [light, dark] of [
    ["oklch(0.95 0.01 260)", "oklch(15% 0.1 260)"],
    ["oklab(95% -0.02 0.1)", "oklab(0.2 0 0)"],
    ["lab(92 0 0)", "lab(15% 0 0)"],
    ["lch(95% 0.1 260)", "lch(5 10 260)"],
    ["color(srgb 0.95 0.95 0.95)", "color(srgb 0.2 0.2 0.2)"],
    ["color(display-p3 95% 95% 95% / 1)", "color(display-p3 0.1 0.1 0.1)"],
    ["rgb(95% 95% 95%)", "rgba(12, 14, 16, 1)"],
    ["rgba(251, 250, 249, 1)", "rgb(10% 12% 14%)"],
  ]) {
    for (const color of [light, dark]) {
      const theme = Spine.tabTheme({color}, document.body);
      assert.equal(theme.dark, color === light, color);
      assert.equal(theme.bg, color === light ? "#242424" : "#fff", color);
    }
  }
});
