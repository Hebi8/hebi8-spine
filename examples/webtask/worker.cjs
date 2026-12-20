#!/usr/bin/env node
"use strict";

// Foreground, one private browser profile per operator. Orbit only reaches
// this process via a paired runner and a local user-owned Unix socket.
const { chromium } = require("playwright");
const { parseArgs } = require("node:util");
const { setTimeout: wait } = require("node:timers/promises");
const fs = require("node:fs");
const path = require("node:path");
const crypto = require("node:crypto");
const http = require("node:http");
const { execFile } = require("node:child_process");
const { readPage } = require("./page.cjs");
const { install } = require("./fixture.cjs");
const hash = (s) => crypto.createHash("sha256").update(s).digest("hex");
const keyOf = (raw) => "gemini:" + hash(raw).slice(0, 32);
const production = "https://gemini.google.com/app";
const clean = (s) =>
  s.replace(/(?:Bearer\s+[\w.-]{16,}|(?:sk-|ghp_|github_pat_|AIza)[\w-]{16,})/gi, "[REDACTED_SECRET]");
const stamp = () => Date.now();
class Problem extends Error {}
function check(condition, reason) {
  if (!condition) throw new Problem(reason);
}
function save(file, row) {
  const temp = file + "." + crypto.randomUUID();
  fs.writeFileSync(temp, JSON.stringify(row), { mode: 0o600, flag: "wx", flush: true });
  fs.renameSync(temp, file);
  const fd = fs.openSync(path.dirname(file), "r");
  try {
    fs.fsyncSync(fd);
  } finally {
    fs.closeSync(fd);
  }
}
function invoke(bin, args, request) {
  return new Promise((resolve, reject) => {
    const child = execFile(
      bin,
      args,
      { timeout: 10000, maxBuffer: 2 << 20, cwd: path.dirname(bin) },
      (err, stdout) => {
        if (err) return reject(new Problem("本机命令未完成，请检查配置和本机归档节点"));
        try {
          resolve(JSON.parse(stdout));
        } catch {
          reject(new Problem("本机命令未返回 JSON"));
        }
      },
    );
    child.stdin.on("error", () => {});
    child.stdin.end(JSON.stringify(request));
  });
}
async function until(fn, ms = 8000) {
  const end = stamp() + ms;
  do {
    const v = await fn();
    if (v) return v;
    await wait(150);
  } while (stamp() < end);
  throw new Problem("页面未就绪，请在独立窗口核实登录、任务模式和会话");
}

// Gemini can render amounts as inline math. Restrict any normalization to
// the injected envelope and insist on the exact operator-supplied suffix.
function submittedText(visible, submitted, prompt) {
  if (visible === submitted) return true;
  const suffix = "</spine_context>\n\n" + prompt;
  if (![visible, submitted].every((s) => s.startsWith("<spine_context ") && s.endsWith(suffix))) return false;
  const compare = (s) => s.slice(0, -suffix.length).replace(/[\s$]/g, "");
  return compare(visible) === compare(submitted);
}

async function makeWorker(options) {
  const fixture = !!options.fixture;
  const root = path.resolve(options.state);
  fs.mkdirSync(root, { recursive: true, mode: 0o700 });
  check(fs.lstatSync(root).isDirectory() && !(fs.statSync(root).mode & 0o077), "状态目录需仅本用户可读写");
  const profileTag = path.join(root, "profile-type");
  const profileType = fixture ? "fixture" : "live";
  if (fs.existsSync(profileTag))
    check(fs.readFileSync(profileTag, "utf8") === profileType, "不能混用测试和正式浏览器目录");
  else fs.writeFileSync(profileTag, profileType, { mode: 0o600, flag: "wx" });
  const identity = options.identity || "sample";
  check(/^[A-Za-z0-9_-]+$/.test(identity), "无效的测试身份");
  const account = fixture ? keyOf(identity) : options.account;
  check(options.identify || /^gemini:[0-9a-f]{32}$/.test(account), "请指定已核实的 Gemini 账号键");
  const pipe = (req) => invoke(options.collector, ["--task"], { ...req, account });
  const browser = await chromium.launchPersistentContext(path.join(root, "browser"), {
    headless: fixture && !options.show,
    executablePath: process.env.CHROME_PATH || undefined,
    serviceWorkers: "block",
    args: ["--disable-background-networking"],
  });
  if (fixture) await install(browser, options.fixture, identity);
  const pages = new Map(),
    tickets = new Map(),
    locks = new Set(),
    watchers = new WeakMap();
  const file = (id) => path.join(root, id + ".json");
  const read = (id) => (fs.existsSync(file(id)) ? JSON.parse(fs.readFileSync(file(id), "utf8")) : null);
  const write = (row) => save(file(row.id), row);
  async function connect(page) {
    const profile = await until(() => page.evaluate(readPage, { operation: "identity" }));
    check(keyOf(profile.account) === account, "当前账号与本机登记不一致");
    return profile;
  }
  async function pageAt(thread = "") {
    const page = await browser.newPage();
    page.setDefaultTimeout(7500);
    try {
      await page.goto(production + (thread ? "/" + thread : ""), {
        waitUntil: "domcontentloaded",
        timeout: 12000,
      });
      const profile = await connect(page);
      check(profile.thread === thread, "窗口不是预期的会话");
      return page;
    } catch (e) {
      if (fixture) await page.close();
      throw e;
    }
  }
  async function preview(q) {
    const page = await pageAt();
    try {
      const lens = await pipe({ op: "preview", inject: !!q.inject });
      check(!q.inject || (lens.xml && lens.characters > 0), "当前账号没有可用开场");
      const ticket = crypto.randomBytes(16).toString("hex");
      for (const [id, t] of tickets) if (t.deadline < stamp()) tickets.delete(id);
      tickets.set(ticket, { lens, inject: !!q.inject, deadline: stamp() + 300000 });
      return {
        preview: {
          ticket,
          accountHint: account.slice(-6),
          characters: lens.characters,
          scope: lens.scope,
          rev: lens.rev,
          archive: lens.archive,
          fixture,
          reviewer: !!options.reviewer,
        },
      };
    } finally {
      await page.close();
    }
  }
  function proof(v) {
    return JSON.stringify({ account, thread: v.thread, userId: v.userId, questionHash: hash(v.question) });
  }
  async function viewOf(page, binding) {
    const profile = await connect(page);
    const expectedThread = binding ? JSON.parse(binding).thread : undefined;
    return page.evaluate(readPage, { operation: "observe", rawAccount: profile.account, expectedThread });
  }
  // Buffer short-lived, visible step labels between Hub samples. The DOM
  // observer has no permission to click or export anything. Stop it when its
  // owner stops refreshing (e.g. after a transfer or a pause).
  async function watch(page, row, v) {
    check(v && proof(v) === row.binding, "会话归属发生变化，暂停观察");
    let w = watchers.get(page);
    if (w) {
      clearTimeout(w.expiry);
      try {
        v.events.unshift(...(await w.handle.evaluate((ref) => ref.drain())));
      } catch {
        watchers.delete(page);
        w = undefined;
      }
    }
    if (!w) {
      const profile = await connect(page);
      const handle = await page.evaluateHandle(readPage, {
        operation: "watch",
        rawAccount: profile.account,
        expectedThread: v.thread,
      });
      w = { handle };
      watchers.set(page, w);
    }
    w.expiry = setTimeout(() => {
      watchers.delete(page);
      w.handle
        .evaluate((ref) => ref?.close())
        .catch(() => {})
        .finally(() => w.handle.dispose().catch(() => {}));
    }, 10000);
    w.expiry.unref();
  }
  async function start(q) {
    const ticket = tickets.get(q.id);
    check(
      ticket && ticket.deadline >= stamp() && ticket.inject === q.inject && !read(q.id),
      "预览已失效或已提交，请先核对会话",
    );
    tickets.delete(q.id);
    check(
      q.prompt?.trim() && clean(q.prompt) === q.prompt && !/<spine_context\b/i.test(q.prompt),
      "请仅输入任务正文，勿重复加入开场",
    );
    const current = await pipe({ op: "preview", inject: ticket.inject });
    const lens = ticket.lens;
    check(
      current.scope === lens.scope &&
        current.domain === lens.domain &&
        current.rev === lens.rev &&
        current.archive === lens.archive,
      "账号配置或快照已变化，请重新预览",
    );
    const question = (lens.xml ? lens.xml + "\n\n" : "") + q.prompt.trim();
    const page = await pageAt();
    pages.set(q.id, page);
    const profile = await connect(page);
    check(
      await page.evaluate(readPage, { operation: "task", rawAccount: profile.account }),
      "没有可核验的任务入口",
    );
    const editor = page.locator(
      'rich-textarea [contenteditable=true]:visible,.ql-editor[contenteditable=true]:visible,textarea[aria-label*="prompt" i]:visible',
    );
    await editor.waitFor({ state: "visible" });
    check(await editor.evaluate((e) => !(e.value ?? e.innerText).trim()), "已有草稿，不会覆盖");
    await editor.click();
    await editor.evaluate((el, text) => {
      if (el.tagName === "TEXTAREA") {
        Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, "value").set.call(el, text);
      } else {
        const fragment = document.createDocumentFragment();
        const quill = el.firstElementChild?.matches("p");
        for (const [index, line] of text.split("\n").entries()) {
          if (quill) {
            const p = document.createElement("p");
            p.append(line || document.createElement("br"));
            fragment.append(p);
          } else {
            if (index) fragment.append(document.createElement("br"));
            fragment.append(line);
          }
        }
        el.replaceChildren(fragment);
        document.getSelection().collapse(el, el.childNodes.length);
      }
      el.dispatchEvent(new InputEvent("input", { bubbles: true, inputType: "insertText", data: text }));
    }, question);
    await page.waitForTimeout(300);
    // Reserve before any external submission. Crash recovery may observe an
    // existing receipt, but must never repeat an ambiguous submit.
    const row = { id: q.id, question, archive: lens.archive, decisions: [], events: [] };
    write(row);
    check(
      await page.evaluate(readPage, { operation: "send", rawAccount: profile.account, expected: question }),
      "任务模式、身份或草稿变化，未点击发送",
    );
    const view = await until(async () => {
      const v = await viewOf(page);
      if (!v || !v.question) return null;
      return submittedText(v.question, question, q.prompt.trim()) ? v : null;
    }, 11000);
    row.question = view.question;
    row.binding = proof(view);
    write(row);
    await watch(page, row, view);
    return observe(row, page, view);
  }
  async function attach(q) {
    const b = JSON.parse(q.binding);
    check(b.account === account && /^[A-Za-z0-9_-]+$/.test(b.thread), "转交目标账号不匹配");
    let page = pages.get(q.id);
    if (!page || page.isClosed()) {
      page = await pageAt(b.thread);
      pages.set(q.id, page);
    }
    const v = await until(() => viewOf(page, q.binding));
    check(proof(v) === q.binding, "转交目标会话或首轮内容不一致");
    const row = read(q.id) || { id: q.id, binding: q.binding, events: [], decisions: [] };
    check(row.binding === q.binding, "已有任务与转交目标不符");
    write(row);
    return { binding: q.binding, fixture };
  }
  function cardValue(v) {
    return JSON.stringify([v.thread, v.userId, v.question, v.answerId, v.card]);
  }
  function describe(v) {
    const c = v.card;
    if (!c) return;
    const text = clean(c.text);
    const actionable = !!c.actionable && text === c.text;
    // Auto modes apply to identified one-shot actions only. Native and
    // persistent permissions stay with the operator.
    const auto =
      actionable &&
      !/需要本人确认|always allow|始终允许|登录|sign in|密码|password|付款|payment|永久|permanent|删除|delete|publish|push|send email|发送邮件/i.test(
        text,
      );
    return { id: hash(cardValue(v)), text, actionable, auto };
  }
  function observe(row, page, v) {
    check(v && proof(v) === row.binding, "当前账号、会话或提问已经变化");
    const result = {
      binding: row.binding,
      thread: v.thread,
      fixture,
      archive: row.archive ? "pending" : "off",
      phase: "running",
    };
    const card = describe(v);
    const prior = JSON.stringify(row);
    for (const e of v.events) {
      const id = hash([row.binding, e.kind, e.key, e.text].join("\x00"));
      if (!row.events.some((x) => x.id === id))
        row.events.push({ id, kind: e.kind, text: clean(e.text), at: e.at || stamp() });
    }
    if (card) {
      result.phase = "waiting";
      if (row.decisions.includes(card.id)) {
        card.actionable = false;
        card.auto = false;
      }
      result.card = card;
    }
    if (v.failed && !card) result.phase = "failed";
    const complete = !v.failed && v.finished && v.answer && !card ? hash(v.answerId + "\x00" + v.answer) : "";
    if (!complete) delete row.completing;
    else if (row.completing?.id !== complete) row.completing = { id: complete, at: stamp() };
    else if (stamp() - row.completing.at >= 1200) {
      if (Array.from(v.answer).length > 200000) {
        result.phase = "failed";
        if (!row.events.some((e) => e.id === "length-limit"))
          row.events.push({
            kind: "gap",
            id: "length-limit",
            text: "回复超出归档上限，请在原应用查看全文",
            at: stamp(),
          });
      } else {
        result.phase = "completed";
        result.answer = clean(v.answer);
        result.answerId = v.answerId;
      }
    }
    result.events = row.events;
    if (JSON.stringify(row) !== prior) write(row);
    return result;
  }
  async function act(q) {
    if (q.op === "preview") return preview(q);
    if (q.op === "start") return start(q);
    if (q.binding) check(q.fixture === fixture, "不可跨演示和真实环境转交");
    if (q.op === "attach") return attach(q);
    const row = read(q.id);
    check(row, "本机没有原始提交记录，需人工核实，未重发");
    if (!row.binding) {
      const p = pages.get(q.id);
      check(p && !p.isClosed(), "未能恢复原始会话，未重发");
      const v = await viewOf(p);
      check(v && v.question === row.question, "尚未确认原始提交，未重发");
      row.binding = proof(v);
      write(row);
    }
    check(
      JSON.parse(row.binding).account === account &&
        (q.binding === row.binding || (!q.binding && q.op === "observe")),
      "会话归属不匹配",
    );
    if (q.op === "archive") {
      check(row.archive && row.question, "只有来源设备可转交原片");
      const b = JSON.parse(row.binding);
      const ack = await pipe({
        op: "archive",
        thread: b.thread,
        userId: b.userId,
        question: row.question,
        answer: q.answer,
        answerId: q.answerId,
        events: q.events.map(({ id, kind, text, at }) => ({ id, kind, text, at })),
      });
      return { archive: ack.skipped ? "skipped" : ack.forgotten ? "forgotten" : "sent" };
    }
    if (!pages.get(q.id) || pages.get(q.id).isClosed()) await attach({ ...q, binding: row.binding });
    const page = pages.get(q.id);
    const v = await viewOf(page, row.binding);
    if (q.op === "observe") await watch(page, row, v);
    const state = observe(row, page, v);
    if (q.op === "observe") return state;
    const card = state.card;
    check(card && card.id === q.cardId && card.actionable, "确认卡已变化或仅能由本人在原应用处理");
    if (q.op === "review") {
      if (!card.auto || !options.reviewer)
        return { binding: row.binding, verdict: "manual", reason: "请人工确认" };
      const reviewInput = {
        prompt: clean(q.prompt),
        action: card.text,
        events: q.events.slice(-12).map((e) => ({ kind: e.kind, text: clean(e.text) })),
      };
      const review =
        options.reviewer === "spine"
          ? await invoke(options.collector, ["--review"], reviewInput)
          : await invoke(options.reviewer, [], reviewInput);
      const verdict = ["allow", "deny"].includes(review.decision) ? review.decision : "manual";
      return { binding: row.binding, verdict, reason: clean(String(review.reason || "")).slice(0, 200) };
    }
    check(
      ["allow", "deny"].includes(q.op) &&
        (q.actor === "human" || (card.auto && ["all", "review"].includes(q.actor))),
      "不支持该决定",
    );
    const profile = await connect(page);
    row.decisions.push(card.id);
    write(row);
    check(
      await page.evaluate(readPage, {
        operation: q.op,
        rawAccount: profile.account,
        expectedThread: v.thread,
        expected: cardValue(v),
      }),
      "确认卡已失效，不会重试",
    );
    await until(async () => {
      const after = await viewOf(page, row.binding);
      return after && proof(after) === row.binding && describe(after)?.id !== card.id;
    }, 4000);
    return { binding: row.binding, verdict: q.op };
  }
  async function handle(q) {
    check(q.op === "preview" || /^[a-f0-9]{32}$/.test(q.id), "无效任务编号");
    const key = q.id || crypto.randomUUID();
    check(!locks.has(key), "本机正在处理此任务");
    locks.add(key);
    try {
      return await act(q);
    } finally {
      locks.delete(key);
    }
  }
  return { handle, browser, pages };
}

async function main() {
  process.umask(0o077);
  const { values: o } = parseArgs({
    options: {
      state: { type: "string" },
      socket: { type: "string" },
      collector: { type: "string" },
      account: { type: "string" },
      reviewer: { type: "string" },
      fixture: { type: "string" },
      identity: { type: "string" },
      live: { type: "boolean" },
      identify: { type: "boolean" },
      show: { type: "boolean" },
    },
  });
  if (
    !o.state ||
    !path.isAbsolute(o.state) ||
    (!o.identify &&
      (!o.socket || !o.collector || ![o.socket, o.collector].every((p) => path.isAbsolute(p)))) ||
    !!o.live === !!o.fixture ||
    (o.reviewer && o.reviewer !== "spine" && !path.isAbsolute(o.reviewer))
  )
    throw new Error(
      "Specify --state DIR --socket PATH --collector BIN and either --fixture DIR or --live --account KEY (absolute paths)",
    );
  check(o.identify || path.dirname(o.socket) === path.resolve(o.state), "套接字必须位于本机私有目录");
  const worker = await makeWorker(o);
  if (o.identify) {
    try {
      const p = worker.browser.pages()[0] || (await worker.browser.newPage());
      await p.goto(production, { waitUntil: "domcontentloaded" });
      const ident = await until(() => p.evaluate(readPage, { operation: "identity" }), 300000);
      console.log(keyOf(ident.account));
    } finally {
      await worker.browser.close();
    }
    return;
  }
  const server = http.createServer(async (req, res) => {
    if (req.method !== "POST" || req.url !== "/task" || req.headers.host !== "worker" || req.headers.origin) {
      res.writeHead(403);
      res.end();
      return;
    }
    res.setHeader("Content-Type", "application/json");
    try {
      const parts = [];
      let size = 0;
      for await (const b of req) {
        size += b.length;
        check(size <= 4 << 20, "任务过大");
        parts.push(b);
      }
      res.end(JSON.stringify(await worker.handle(JSON.parse(Buffer.concat(parts).toString()))));
    } catch (e) {
      res.end(
        JSON.stringify({
          problem: e instanceof Problem ? e.message : "本机操作未完成，请在独立窗口核实状态",
        }),
      );
    }
  });
  // A persistent Chromium profile already enforces single ownership of state.
  if (fs.existsSync(o.socket) && fs.lstatSync(o.socket).isSocket()) fs.unlinkSync(o.socket);
  server.listen(o.socket, () =>
    console.log("Web task worker ready (" + (o.fixture ? "fixture" : "live") + ")"),
  );
  if (o.live) {
    const login = worker.browser.pages()[0] || (await worker.browser.newPage());
    await login.goto(production, { waitUntil: "domcontentloaded" }).catch(() => {});
  }
  const stop = async () => {
    server.close();
    await worker.browser.close();
  };
  process.once("SIGINT", stop);
  process.once("SIGTERM", stop);
  worker.browser.once("close", () => server.close());
}
if (require.main === module)
  main().catch((e) => {
    console.error(e instanceof Problem ? e.message : "Unable to start private Web task worker");
    process.exit(1);
  });
module.exports = { makeWorker, keyOf, submittedText };
