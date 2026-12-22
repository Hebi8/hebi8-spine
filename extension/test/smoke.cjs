// Optional integration test. Everything, including Chromium's unpacked copy,
// lives in a temporary directory. Provider pages are served from fixtures.
"use strict";
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const os = require("node:os");
const {spawn, execFileSync} = require("node:child_process");
const {once} = require("node:events");
const {setTimeout: wait} = require("node:timers/promises");
const {chromium} = require("playwright");

const sites = {
  "gemini.google.com": {
    start: "/u/2/app", thread: "/u/2/app/ink",
    editor: '<rich-textarea><div contenteditable="true" class="ql-editor"></div></rich-textarea>',
    button: 'class="send-button"', profile: '<button aria-label="Google Account">Profile</button>',
    user: "<user-query>", assistant: "<model-response>",
  },
  "chatgpt.com": {
    start: "/", thread: "/c/book",
    editor: '<textarea id="prompt-textarea"></textarea>',
    button: 'data-testid="send-button"', profile: '<button data-user-id="studio" data-testid="accounts-profile-button">Studio</button>',
    user: '<div data-message-author-role="user">', assistant: '<div data-message-author-role="assistant">',
  },
  "claude.ai": {
    start: "/new", thread: "/chat/pen",
    editor: '<div contenteditable="true" class="ProseMirror"><p><br></p></div>',
    button: 'aria-label="Send Message"', profile: '<button data-testid="user-menu-button">Projects</button>',
    user: '<div data-testid="user-message">', assistant: '<div class="font-claude-response">',
  },
};

function fixture(s) {
  return String.raw`<!doctype html><meta charset="utf-8"><title>Sketch</title>
  <style>form{position:fixed;top:66%;left:20%;width:60%}textarea,[contenteditable]{display:block;width:100%;height:90px;overflow:auto;white-space:pre-wrap;border:1px solid}p{margin:0}user-query,model-response{display:block;white-space:pre-wrap}</style>
  ${s.profile}<main></main>
  <template id="user">${s.user}</template><template id="assistant">${s.assistant}</template>
  <form><input-area-v2>${s.editor}<button id="submit" type="button" ${s.button}>Send</button></input-area-v2></form>
  <style>input-area-v2 {display:block; background:rgb(238, 241, 245); border-radius:24px; padding:8px}
    body.dark input-area-v2 {background:rgb(39, 39, 43)} body.dark [contenteditable]{color:rgb(224, 222, 220)}
    main {white-space:pre-wrap} form {background:rgba(132, 72, 10, 0)}</style>
  <script>
    const editor = document.querySelector("textarea,[contenteditable]");
    const button = document.querySelector("#submit");
    window.sent = [];
    window.openingFrames = 0;
    function inspectDraft() {
      if ((editor.value ?? editor.innerText).includes("<spine_context")) openingFrames++;
      requestAnimationFrame(inspectDraft);
    }
    requestAnimationFrame(inspectDraft);
    window.turn = (user, value) => {
      const t = document.getElementById(user ? "user" : "assistant");
      const n = t.content.firstChild.cloneNode();
      n.textContent = value;
      document.querySelector("main").append(n);
    };
    button.onclick = () => {
      const value = editor.matches(".ql-editor") && editor.firstElementChild?.matches("p")
        ? Array.from(editor.children, p => p.textContent).join("\n")
        : editor.value ?? editor.innerText;
      sent.push(value);
      turn(true, value);
      if ('value' in editor) editor.value = ""; else editor.replaceChildren();
      if (location.pathname === "${s.start}") history.pushState({}, "", "${s.thread}");
    };
    editor.onkeydown = e => {
      if (e.key==="Enter" && !e.shiftKey && !e.isComposing) { e.preventDefault(); button.click(); }
    };
  </script>`;
}

async function until(read, label, timeout = 6000) {
  for (let end = Date.now() + timeout; Date.now() < end; ) {
    const value = await read();
    if (value) return value;
    await wait(60);
  }
  throw new Error("Timeout: " + label);
}

// Inspect the closed shadow tree through Chromium's test protocol, never
// expose the menu contents to the host page.
async function shadow(page, control, option) {
  const client = await page.context().newCDPSession(page);
  const {root} = await client.send("DOM.getDocument", {depth: -1, pierce: true});
  function find(node) {
    if (node.attributes?.includes("h8s-capsule")) return node.shadowRoots?.[0];
    for (const child of node.children || []) {
      const found = find(child);
      if (found) return found;
    }
  }
  const tree = find(root);
  try {
    if (!tree) return;
    if (!control) {
      function content(n) { return n.nodeValue + (n.children || []).map(content).join(""); }
      return content(tree.children.find(n => n.attributes?.includes("tab")));
    }
    const locateID = name => locate(tree, name);
    function locate(n, key = control) {
      if (n.attributes?.includes(key) || ["BUTTON","SUMMARY"].includes(n.nodeName) && n.children?.[0].nodeValue === key) return n;
      for (const child of n.children || []) {
        const found = locate(child, key);
        if (found) return found;
      }
    }
    if (control === "$state") {
      const open = !locateID("menu").attributes.includes("hidden");
      return {open, skip:!locateID("skip").attributes.includes("hidden"),
        expanded:locateID("preview").attributes.includes("open"),
        ...(open && {summary:locateID("overview").children?.[0].nodeValue})};
    }
    if (control === "chip" && !await page.locator("#h8s-capsule").isVisible()) {
      await page.locator("textarea,[contenteditable]").first().hover();
      await page.waitForSelector("#h8s-capsule.active");
    }
    const node = locate(tree);
    assert.ok(node, "no capsule control " + control);
    if (option) {
      const {object} = await client.send("DOM.resolveNode", {nodeId: node.nodeId});
      return client.send("Runtime.callFunctionOn", {
        objectId: object.objectId,
        functionDeclaration: "function(value) { this.value = value; this.dispatchEvent(new Event('change', {bubbles:true})); }",
        arguments: [{value: option}],
      });
    }
    const {model:{border}} = await client.send("DOM.getBoxModel", {nodeId: node.nodeId});
    await page.mouse.click((border[0]+border[4])/2,(border[1]+border[5])/2);
  } finally {
    await client.detach();
  }
}

async function bubbleNodes(client) {
  const {root} = await client.send("DOM.getDocument", {depth:-1, pierce:true});
  function find(n) {
    if (n.shadowRoots?.[0].children?.[0]?.nodeName === "BUTTON") return n.shadowRoots[0];
    for (const child of n.children || []) {
      const found = find(child);
      if (found) return found;
    }
  }
  return find(root)?.children;
}

async function checkBubble(page, provider, original) {
  const client = await page.context().newCDPSession(page);
  const worlds = [];
  client.on("Runtime.executionContextCreated", ({context}) => worlds.push(context));
  await client.send("Runtime.enable");
  let contextId;
  for (const world of worlds.filter(w => w.auxData.type === "isolated")) {
    const {result} = await client.send("Runtime.evaluate", {contextId:world.id, expression:"typeof Spine"});
    if (result.value === "object") contextId = world.id;
  }
  assert.ok(contextId, "extension world");
  async function raw() {
    const {result} = await client.send("Runtime.evaluate", {contextId,
      expression:`Spine.turns("${provider}")[0].text`,returnByValue:true});
    return result.value;
  }
  try {
    for (const expanded of [false,true,false]) {
      const [button, pre, body] = await bubbleNodes(client);
      assert.match(button.children[0].children[0].nodeValue, /Spine context · workspace:general \(\d+字\)/);
      assert.equal(button.children[1].children[0].nodeValue, expanded ? "收起 ▾" : "展开 ▸");
      assert.equal(pre.attributes.includes("hidden"), !expanded);
      assert.equal(body.children[0].nodeValue, "第一轮原文");
      assert.equal(pre.children[0].nodeValue + "\n\n第一轮原文", original);
      assert.equal(await raw(), original);
      const {model:{border}} = await client.send("DOM.getBoxModel", {nodeId:button.nodeId});
      await page.mouse.click((border[0]+border[4])/2,(border[1]+border[5])/2);
    }
    await page.evaluate(() => {
      const node = document.querySelector("main").firstChild;
      node.dataset.spineRaw = "forged";
      node.firstChild.nodeValue = "edited by host";
    });
    assert.equal(await raw(), "edited by host");
    await page.evaluate(() => {
      const node = document.querySelector("main").firstChild;
      const next = node.cloneNode();
      next.textContent = "replacement";
      node.replaceWith(next);
    });
    assert.equal(await raw(), "replacement");
  } finally {
    await client.detach();
  }
}

async function checkTab(page) {
  const box = page.locator("#h8s-capsule");
  const shell = page.locator("input-area-v2");
  const editor = page.locator("[contenteditable]");
  await page.mouse.move(2, 2);
  await page.waitForSelector("#h8s-capsule", {state:"hidden"});
  await shell.hover();
  await box.waitFor({state:"visible"});
  const rect = await shell.boundingBox();
  const tab = await box.boundingBox();
  assert.equal(tab.height, 22);
  assert.equal(tab.x, rect.x + 16);
  assert.equal(tab.y, Math.round(rect.y - 21));
  await page.mouse.move(tab.x+20, tab.y+8, {steps:6});
  await wait(250);
  assert.ok(await box.isVisible());
  const bg = () => box.evaluate(el => el.style.getPropertyValue("--bg"));
  assert.equal(await bg(), "rgb(238, 241, 245)");
  await page.evaluate(() => document.body.classList.add("dark"));
  await until(async () => (await bg()) === "rgb(39, 39, 43)", "dark shell");
  await editor.fill("只发这句");
  await page.mouse.move(2, 2);
  await wait(250);
  assert.ok(await box.isVisible());
  await shadow(page,"skip");
  assert.deepEqual(await shadow(page,"$state"), {open:false,skip:false,expanded:false});
  assert.equal(await editor.innerText(), "只发这句");
  await shadow(page,"chip");
  await until(async () => (await shadow(page,"$state")).summary?.includes("主干"), "lens sections");
  const state = await shadow(page,"$state");
  assert.match(state.summary,/^\d+字/);
  assert.ok(state.open && !state.expanded);
  await shadow(page, "原文预览");
  assert.ok((await shadow(page,"$state")).expanded);
  assert.equal(await editor.innerText(), "只发这句");
  await editor.press("Enter");
  await page.waitForFunction(() => sent.length === 1);
  assert.deepEqual(await page.evaluate(() => sent), ["只发这句"]);
  assert.equal((await shadow(page,"$state")).skip,false);
  console.log("Flush tab geometry, native theme, focus, hover, summary, one-turn skip OK");
}

async function smoke(dir) {
  const ext = path.join(dir, "extension");
  const file = path.join(dir, "spine.zip");
  execFileSync("python3", [path.join(__dirname, "../package.py"), file]);
  execFileSync("unzip", ["-q", file, "-d", ext]);
  const env = {...process.env, HOME:dir, HEBI8XC_DIR: path.join(dir,"external"), H8S_SYNC_URL:"",
    H8S_CONFIG_DIR: path.join(dir,"config"), H8S_DATA_DIR: path.join(dir,"data"), H8S_CACHE_DIR: path.join(dir,"cache")};
  const binary = process.env.H8S_TEST_BIN;
  assert.ok(binary, "H8S_TEST_BIN must point to a local test build");
  const cli = (...args) => execFileSync(binary, args, {env, encoding:"utf8"}).trim();
  cli("init","--root","Local test opening","--node-id","test","--sync-transport","none");
  // Produce two real pending proposals through the compiler, with no model
  // credentials, external source or direct writes to the database.
  const configPath = path.join(env.H8S_CONFIG_DIR,"config.json");
  const cfg = JSON.parse(fs.readFileSync(configPath));
  cfg.source = {driver:"jsonl",jsonl_dir:path.join(env.H8S_DATA_DIR,"webchats")};
  cfg.llm = {driver:"exec", command:[process.execPath, "-e", String.raw`
    const request = JSON.parse(require("node:fs").readFileSync(0,"utf8"));
    if (request.task_name === "fold_trunk") {
      console.log(JSON.stringify({nodes:[{summary_text:"Folded sample"}]}));
    } else {
      const anchors = [request.prompt.match(/note:\/\/n_\d{8}_[a-z0-9]+/)[0]];
      const proposals = ["keep","skip"].map(target_key => ({
        domain:"work", kind:"rule_add", reason:"stable_pattern", target_key, anchors,
        summary:"Approve " + target_key, payload:{category:"preference",scope_filter:"*",statement:"Use " + target_key},
      }));
      console.log(JSON.stringify({thread_updates:[],new_threads:[],core_edits:[],mark_upgrades:[],proposals}));
    }
  `]};
  fs.writeFileSync(configPath, JSON.stringify(cfg));
  for (let i=0;i<4;i++) cli("record","note","--domain","work","--scope","craft:ink","--title","Note "+i,"--decision","Try ink");
  assert.equal(JSON.parse(cli("compile","--json")).stage2_proposals_created,2);
  const token = cli("web","--print-token");
  const service = spawn(binary, ["web","--listen","127.0.0.1:0"], {env, stdio:["ignore","pipe","inherit"]});
  const exit = once(service, "exit");
  let ctx;
  try {
    const [chunk] = await once(service.stdout, "data", {signal: AbortSignal.timeout(6000)});
    const endpoint = chunk.toString().trim().split(" ").at(-1);
    const state = async () => {
      const res = await fetch(endpoint + "/api/v1/state", {headers: {Origin:endpoint,Authorization:"Bearer " + token}});
      return res.json();
    };
    const archive = () => {
      const root = path.join(env.H8S_DATA_DIR,"webchats");
      if (!fs.existsSync(root)) return [];
      return fs.readdirSync(root,{recursive:true}).filter(s => s.endsWith(".jsonl"))
        .flatMap(s => fs.readFileSync(path.join(root,s),"utf8").trim().split("\n").map(line => JSON.parse(line)));
    };
    ctx = await chromium.launchPersistentContext(path.join(dir, "profile"), {
      headless:true, channel:"chromium", executablePath:process.env.CHROME_PATH,
      args:["--disable-extensions-except=" + ext, "--load-extension=" + ext, "--disable-background-networking"],
    });
    ctx.setDefaultTimeout(6000);
    const errors = [];
    ctx.on("weberror", e => errors.push(e.error().message));
    ctx.on("console", m => { if (m.type() === "error") errors.push(m.text()); });
    await ctx.route("https://**/*", route => {
      const site = sites[new URL(route.request().url()).hostname];
      if (!site) return route.abort();
      return route.fulfill({contentType:"text/html", body:fixture(site),
        headers:{"Content-Security-Policy":"require-trusted-types-for 'script'"}});
    });

    const worker = ctx.serviceWorkers()[0] || await ctx.waitForEvent("serviceworker");
    const popup = await ctx.newPage();
    await popup.goto(worker.url().replace("background.js","popup.html"));
    const ui = await ctx.newPage();
    // Keep the pairing clipboard entirely inside the disposable context.
    await ui.addInitScript(() => {
      Object.defineProperty(navigator, "clipboard", {value: {writeText: async value => { window.copied = value; }}});
    });
    await ui.goto(endpoint);
    await ui.fill("#token",token);
    await ui.click("#pair button");
    await ui.waitForSelector("#xml:not(:empty)");
    assert.equal(await ui.locator("main h2").count(),4);
    await ui.getByRole("button", {name:"复制引导提示"}).click();
    assert.equal(await ui.evaluate(() => window.copied), await ui.textContent("#bootstrapPrompt"));
    assert.equal(await ui.textContent("#toast"),"已复制引导提示");
    assert.equal(await ui.locator('#bootstrap a[target="_blank"][rel="noopener noreferrer"]').count(),5);
    await ui.click("#copyPair");
    const copied = await ui.evaluate(() => window.copied);
    await popup.evaluate(value => {
      const clipboardData = new DataTransfer();
      clipboardData.setData("text/plain", value);
      document.querySelector("#token").dispatchEvent(new ClipboardEvent("paste",{clipboardData}));
    }, copied);
    assert.equal(await popup.inputValue("#endpoint"),endpoint);
    await popup.click("#save");
    await popup.waitForSelector("#state.online");
    const opened = ctx.waitForEvent("page");
    await popup.click("#inspect");
    const inspector = await opened;
    await inspector.waitForSelector("#xml:not(:empty)");
    assert.equal(inspector.url(),endpoint + "/");
    await inspector.close();
    await ui.selectOption('[name="inject_mode"]',"auto");
    await until(async () => (await state()).accounts[0].inject_mode === "auto","default route");
    await ui.fill("#scope","craft:ink");
    await ui.selectOption("#domain","work");
    await ui.selectOption("#mode","worker");
    await ui.waitForFunction(() => {
      const xml = document.querySelector("#xml").textContent;
      return xml.includes('mode="worker"') && xml.includes("craft:ink") && !xml.includes("Local test opening");
    });
    await ui.setViewportSize({width:320,height:568});
    await ui.fill("#self","First change.");
    await ui.locator(".file").first().locator("button").click();
    await until(async () => (await ui.textContent("#queue")).includes("self.md"), "core outbox");
    // Install just the first write. The next approval is still queued when
    // this page learns the outcome of that previous edit.
    assert.equal(JSON.parse(cli("compile","--stage0-only","--json")).stage0_applied,1);
    const proposal = key => ui.locator("article").filter({hasText:"Approve " + key});
    await proposal("keep").locator("summary").click();
    await proposal("keep").getByText("同意").click();
    await proposal("keep").waitFor({state:"detached"});
    const mixed = await ui.textContent("#toast");
    assert.match(mixed, /心核 self\.md 修改已确认/);
    assert.match(mixed, /「keep」的同意决定仍在本机排队/);
    assert.doesNotMatch(mixed, /同意决定已确认/);
    assert.match(await ui.textContent("#queue"), /同意决定/);
    assert.ok(await ui.locator("#toast").isVisible());
    assert.ok(await ui.locator("#toast").evaluate(el => {
      const r = el.getBoundingClientRect();
      return r.left >= 0 && r.right <= innerWidth && r.top >= 0 && r.bottom <= innerHeight &&
        el.scrollWidth <= el.clientWidth && getComputedStyle(el).pointerEvents === "none";
    }));
    assert.ok(await ui.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
    await ui.fill("#self","Always verify.");
    await ui.locator(".file").first().locator("button").click();
    await until(async () => (await state()).core["self.md"].content === "Always verify.","second core outbox");
    await proposal("skip").getByText("驳回").click();
    await ui.waitForSelector("#proposals .empty");
    assert.equal((await state()).pending_outbox,3);
    await until(async () => (await ui.textContent("#queue")).includes("3 项已在本机排队"),"local queue");
    assert.match(await ui.textContent("#toast"),/等待账本确认/);
    await ui.reload();
    await until(async () => (await ui.textContent("#queue")).includes("驳回决定"), "pending labels after reload");
    assert.match(await ui.textContent("#queue"), /同意决定/);
    const result = JSON.parse(cli("compile","--stage0-only","--json"));
    assert.equal(result.stage0_applied,3);
    assert.equal((await state()).pending_outbox,0);
    await ui.click("#refresh");
    await until(async () => (await ui.textContent("#toast")).includes("驳回决定已确认"), "ledger receipts");
    const final = await ui.textContent("#toast");
    assert.match(final, /「skip」的驳回决定已确认/);
    assert.match(final, /「keep」的同意决定已确认/);
    assert.match(final, /心核 self\.md 修改已确认/);
    assert.doesNotMatch(final, /排队|已应用/);
    assert.ok(await ui.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
    assert.equal(await ui.textContent("#queue"),"");
    await ui.selectOption("#mode","interactive");
    await ui.waitForFunction(() => document.querySelector("#xml").textContent.includes("Use keep"));
    assert.ok(!(await ui.innerText("#xml")).includes("Use skip"));
    // Distinguish a rejected operation from a successfully recorded
    // decision to reject a proposal, without touching the service ledger.
    await ui.route("**/api/v1/core", route => route.fulfill({
      json:{op_id:"example-reject",status:"queued",updated_at:Date.now()},
    }), {times:1});
    await ui.route("**/api/v1/state?op_id=example-reject", async route => route.fulfill({
      json:{...await state(),receipts:{"example-reject":"rejected"}},
    }), {times:1});
    await ui.fill("#self","Rejected change.");
    await ui.locator(".file").first().locator("button").click();
    await until(async () => (await ui.textContent("#toast")).includes("账本未接受心核 self.md 修改"),"rejected operation");
    assert.ok(await ui.locator("#toast").evaluate(el => el.classList.contains("error")));
    assert.equal(await ui.inputValue("#self"),"Always verify.");
    await ui.setViewportSize({width:390,height:844});
    assert.ok(await ui.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
    console.log("Popup, pairing, routing, worker preview, mixed receipts, verdicts, compile, 320px layout OK");

    const chat = await ctx.newPage();
    await chat.addInitScript(() => {
      window.violations = [];
      document.addEventListener("securitypolicyviolation", e => violations.push(e.violatedDirective));
    });
    await chat.goto("https://gemini.google.com/u/2/app");
    await until(async () => (await shadow(chat))?.includes("general"), "flush tab");
    await checkTab(chat);
    for (const [host,site] of Object.entries(sites)) {
      await chat.goto("https://" + host + site.start);
      await until(async () => (await shadow(chat))?.includes("general"), host + " capsule");
      const editor = chat.locator("textarea,[contenteditable]");
      // The IME owns Enter even if the host's compose keydown uses keyCode 13.
      await editor.fill("中文选词");
      await editor.dispatchEvent("compositionstart");
      await editor.evaluate(el => el.addEventListener("keydown", event => {
        event.preventDefault();
        event.stopImmediatePropagation();
      }, {capture:true, once:true}));
      await editor.press("Enter");
      await editor.dispatchEvent("compositionend");
      await wait(100);
      assert.deepEqual(await chat.evaluate(() => sent), []);
      await editor.fill("第一轮原文");
      await editor.press("Shift+Enter");
      assert.deepEqual(await chat.evaluate(() => sent), []);
      await editor.fill("第一轮原文");
      if (host === "gemini.google.com") {
        await editor.evaluate(el => {
          const p = document.createElement("p");
          p.textContent = el.innerText;
          el.replaceChildren(p);
        });
        await chat.click("#submit");
      }
      else await editor.press("Enter");
      await chat.waitForFunction(() => sent.length === 1);
      const first = await chat.evaluate(() => sent[0]);
      assert.match(first,/^<spine_context [^>]+>[\s\S]*Local test opening[\s\S]*<\/spine_context>\n\n第一轮原文$/);
      await editor.fill("第二轮");
      await editor.press("Enter");
      assert.deepEqual(await chat.evaluate(() => sent.slice(1)), ["第二轮"]);
      const thread = site.thread.split("/").at(-1);
      await until(() => archive().filter(m => m.conversation_id === thread).length === 2, host + " archive");
      const provider = host.split(".")[0];
      assert.equal(await chat.evaluate(() => openingFrames), 0);
      assert.equal(archive().find(m => m.conversation_id === thread).text, first);
      await checkBubble(chat, provider, first);
      assert.deepEqual(await chat.evaluate(() => violations), []);
      console.log(host, "first and second turns + archive + Trusted Types folding OK");
    }
    assert.equal((await state()).accounts.length,4);
    await require("./current.cjs")({ctx, archive, state, until, shadow, bubbleNodes});

    await chat.goto("https://chatgpt.com/c/mobile");
    await chat.evaluate(() => {
      turn(true,"from mobile");
      turn(false,"partial");
      const stop = document.createElement("button");
      stop.dataset.testid = "stop-button";
      stop.textContent = "Stop";
      document.body.append(stop);
    });
    await wait(2050);
    const mobile = () => archive().filter(m => m.conversation_id === "mobile");
    assert.equal(mobile().length,0);
    await chat.evaluate(() => {
      const response = document.querySelector("main").lastChild;
      response.replaceChildren();
      for (const name of ["complete","copy","last paragraph"]) {
        const part = document.createElement(name === "copy" ? "button" : "div");
        if (name !== "copy") part.className = "markdown";
        part.textContent = name;
        response.append(part);
      }
      document.querySelector('[data-testid="stop-button"]').remove();
    });
    await until(() => mobile().length === 2,"history backfill");
    assert.deepEqual(mobile().map(m => m.text),["from mobile","complete\n\nlast paragraph"]);
    console.log("Streaming and history backfill OK");

    // On slow SPA switches the URL or account can change before the old
    // transcript disappears. It must not be sent under the new identity.
    await chat.evaluate(() => {
      history.pushState({}, "", "/c/slow");
      document.title = "Loading";
    });
    await wait(2000);
    const slow = () => archive().filter(m => m.conversation_id === "slow");
    assert.equal(slow().length,0,"old messages crossed into a different thread");
    await chat.evaluate(() => {
      document.querySelector("main").replaceChildren();
      turn(true, "new thread");
    });
    await until(() => slow().length === 1,"replacement history");
    await chat.evaluate(() => document.querySelector("[data-user-id]").dataset.userId = "other");
    await wait(2000);
    assert.equal(slow().length,1,"old messages crossed into a different account");
    console.log("SPA thread and account separation OK");

    await chat.goto("https://chatgpt.com/");
    await until(async () => (await shadow(chat))?.includes("general"), "new composer");
    await shadow(chat,"chip");
    await shadow(chat,"账号别名");
    await chat.keyboard.insertText("Sculpt");
    await shadow(chat,"切换");
    const alias = async () => (await state()).accounts.find(a => a.label === "Sculpt");
    await until(alias,"account alias");
    await shadow(chat,"注入模式","manual");
    await shadow(chat,"场域");
    await chat.keyboard.insertText("craft:sculpt");
    await shadow(chat,"应用");
    await until(async () => (await alias())?.scope === "craft:sculpt","scope update");
    assert.equal((await alias()).inject_mode, "manual");
    await chat.reload();
    await until(async () => (await shadow(chat))?.includes("craft:sculpt"), "persistent alias");
    await chat.fill("textarea","手动提问");
    await shadow(chat,"chip");
    await shadow(chat,"本轮挂载");
    assert.equal(await chat.inputValue("textarea"), "手动提问");
    await shadow(chat,"chip");
    await shadow(chat,"取消挂载");
    await shadow(chat,"chip");
    await shadow(chat,"本轮挂载");
    await chat.evaluate(() => {
      history.pushState({}, "", "/?temporary-chat=true");
      dispatchEvent(new PopStateEvent("popstate"));
    });
    await until(async () => !(await shadow(chat,"$state")).skip, "manual override reset");
    await shadow(chat,"chip");
    await shadow(chat,"本轮挂载");
    assert.equal(await chat.inputValue("textarea"), "手动提问");
    await chat.press("textarea","Enter");
    await chat.waitForFunction(() => sent.length === 1);
    const manual = await chat.evaluate(() => sent[0]);
    assert.equal(await chat.evaluate(() => openingFrames), 0);
    assert.equal(manual.match(/<spine_context/g).length,1);
    assert.ok(manual.endsWith("\n\n手动提问"));
    assert.ok(manual.includes("craft:sculpt"));
    console.log("Alias, routing, reload, manual injection OK");
    await chat.goto("https://chatgpt.com/");
    await until(async () => (await shadow(chat))?.includes("craft:sculpt"), "alias restored");
    await shadow(chat,"chip");
    await shadow(chat,"注入模式","off");
    await shadow(chat,"应用");
    await until(async () => (await shadow(chat))?.includes("off"), "off");
    await chat.fill("textarea","no injection");
    await chat.press("textarea","Enter");
    assert.deepEqual(await chat.evaluate(() => sent),["no injection"]);
    assert.deepEqual(errors,[]);

    const instructions = cli("open","--tier","static","--scope","workspace:general","--mark-synced");
    assert.ok(instructions.includes("Local test opening") && instructions.includes("h8s_open"));
    cli("record","rule","--slot-key","rl:later","--category","redline","--domain","work","--statement","New guard");
    await chat.goto("https://gemini.google.com/u/2/app?delta");
    await until(async () => (await shadow(chat))?.includes("general"), "delta route");
    await chat.fill("[contenteditable]","第一轮原文");
    await chat.click("#submit");
    await chat.waitForFunction(() => sent.length === 1);
    const delta = await chat.evaluate(() => sent[0]);
    assert.ok(delta.includes("rules_delta") && delta.includes("New guard"));
    assert.doesNotMatch(delta,/Local test opening|Always verify|h8c:\/\/|cli:\/\//);
    await checkBubble(chat,"gemini",delta);
    assert.deepEqual(await chat.evaluate(() => violations), []);
    console.log("Live static export, automatic delta, pending rule and raw bubble OK");

    await chat.goto("https://claude.ai/new");
    await until(async () => (await shadow(chat))?.includes("general"), "offline fixture");
    service.kill();
    await exit;
    await chat.fill("[contenteditable]","原文直发");
    await chat.press("[contenteditable]","Enter");
    await chat.waitForFunction(() => sent.length === 1,null,{timeout:1600});
    assert.deepEqual(await chat.evaluate(() => sent),["原文直发"]);
    console.log("Offline send OK");
  } finally {
    if (ctx) await ctx.close();
    if (service.exitCode === null && !service.killed) service.kill();
    await exit;
  }
}

const dir = fs.mkdtempSync(path.join(os.tmpdir(),"h8s-browser-"));
smoke(dir).catch(error => {
  console.error(error);
  process.exitCode = 1;
}).finally(() => fs.rmSync(dir,{recursive:true,force:true}));
