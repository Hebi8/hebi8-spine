#!/usr/bin/env node
"use strict";

// This command never opens a real account. Run --serve to exercise the
// actual Orbit web UI in a disposable Hub. Ctrl-C cleans up all children.
const fs = require("node:fs");
const path = require("node:path");
const crypto = require("node:crypto");
const net = require("node:net");
const os = require("node:os");
const { spawn, execFileSync } = require("node:child_process");
const { setTimeout: wait } = require("node:timers/promises");
const assert = require("node:assert/strict");
const { keyOf } = require("./worker.cjs");
const {
  H8S_TEST_BIN: spine,
  H8C_TEST_BIN: archive,
  WEBCHAT_TEST_BIN: collector,
  ORBIT_TEST_BIN: orbit,
} = process.env;
for (const f of [spine, archive, collector, orbit])
  assert.ok(f && path.isAbsolute(f) && fs.existsSync(f), "see README for absolute binary paths");
const root = fs.mkdtempSync(path.join(os.tmpdir(), "wt-"));
const children = new Set();
const env = {
  HOME: root,
  TMPDIR: root,
  PATH: "/usr/bin:/bin",
  HEBI8XC_DIR: root + "/node",
  H8S_DATA_DIR: root + "/data",
  H8S_CONFIG_DIR: root + "/config",
  H8S_CACHE_DIR: root + "/cache",
  NODE_PATH: process.env.NODE_PATH,
  CHROME_PATH: process.env.CHROME_PATH,
  PLAYWRIGHT_BROWSERS_PATH:
    process.env.PLAYWRIGHT_BROWSERS_PATH ||
    path.join(
      os.homedir(),
      process.platform === "darwin" ? "Library/Caches/ms-playwright" : ".cache/ms-playwright",
    ),
};
const cli = (file, ...args) => execFileSync(file, args, { env, encoding: "utf8" }).trim();
const nodeCLI = (...args) => JSON.parse(cli(archive, "--data-dir", env.HEBI8XC_DIR, ...args, "--json"));
const tools = path.join(__dirname, "worker.cjs");
const provider = root + "/provider";
const account = keyOf("sample");
const serverArgs = [
  "--data-dir",
  env.HEBI8XC_DIR,
  "up",
  "--listen",
  "127.0.0.1:0",
  "--user",
  "fixture",
  "--web",
  "none",
  "--discover",
  "none",
  "--wake-db",
  root + "/empty.db",
  "--acp-dir",
  root + "/empty",
  "--webchat",
];
const agents = ["desk-a", "desk-b", "other-account"];
const tmp = root + "/hubconf";
let endpoint;
async function until(call, what, ms = 30000) {
  for (const end = Date.now() + ms; Date.now() < end;) {
    const value = await call();
    if (value) return value;
    await wait(130);
  }
  throw new Error("timeout: " + what);
}
function run(file, args, extra = {}) {
  const child = spawn(file, args, { env: { ...env, ...extra }, stdio: ["ignore", "pipe", "pipe"] });
  let log = "";
  const collect = (b) => {
    log = (log + b.toString()).slice(-2500);
  };
  child.stdout.on("data", collect);
  child.stderr.on("data", collect);
  child.on("exit", (code, signal) => {
    children.delete(child);
    if (code && !child.killed) console.error(path.basename(file), code, signal, log);
  });
  children.add(child);
  return child;
}
async function stop(c) {
  if (c.exitCode !== null || c.signalCode !== null) return;
  c.kill("SIGTERM");
  for (let i = 0; i < 60; i++) {
    if (c.exitCode !== null || c.signalCode !== null) return;
    await wait(50);
  }
  c.kill("SIGKILL");
}
const list = async () => {
  const r = await fetch(endpoint + "/api/webtasks");
  assert.equal(r.status, 200);
  return r.json();
};
const post = async (q, want = 200) => {
  const r = await fetch(endpoint + "/api/webtasks", {
    method: "POST",
    headers: { "X-Orbit-Request": "1", "Content-Type": "application/json" },
    body: JSON.stringify(q),
  });
  const body = await r.json();
  assert.equal(r.status, want, JSON.stringify(body));
  return body;
};
const get = async (id, pred, what) => {
  let last;
  try {
    return await until(async () => {
      last = (await list()).tasks.find((x) => x.id === id);
      return last && pred(last) && last;
    }, what);
  } catch (e) {
    console.error(last);
    throw e;
  }
};
function startHub() {
  return run(orbit + "/h8o-hub", [
    "--listen",
    new URL(endpoint).host,
    "--hub-origin",
    endpoint,
    "--data-dir",
    root + "/hub",
    "--config-dir",
    tmp,
    "--disable-bus",
    "--ryugi-poll-seconds",
    "0",
    "--dev-open",
  ]);
}
async function ready() {
  await until(
    () =>
      list()
        .then((l) => l.machines.length === agents.length)
        .catch(() => false),
    "runner connection",
    45000,
  );
}
function startWorker(id) {
  const dir = root + "/" + id;
  return run(process.execPath, [
    tools,
    "--state",
    dir,
    "--socket",
    dir + "/w.sock",
    "--fixture",
    provider,
    "--identity",
    id === "other-account" ? "second" : "sample",
    "--collector",
    collector,
    "--reviewer",
    "spine",
    ...(process.argv.includes("--show") ? ["--show"] : []),
  ]);
}
async function setup() {
  cli(archive, "--data-dir", env.HEBI8XC_DIR, "name", "web-demo");
  const owner = JSON.parse(fs.readFileSync(env.HEBI8XC_DIR + "/node.json")).id;
  cli(spine, "init", "--root", "Injected offline fixture", "--node-id", "demo", "--sync-transport", "none");
  const configFile = env.H8S_CONFIG_DIR + "/config.json";
  const cfg = JSON.parse(fs.readFileSync(configFile));
  cfg.source = { driver: "h8c", control_sock: env.HEBI8XC_DIR + "/control.sock" };
  cfg.web_accounts = [
    {
      provider: "gemini",
      account_key: account,
      scope: "repo:sample/chart",
      domain: "work",
      inject_mode: "manual",
      compile_policy: "compile",
    },
  ];
  cfg.web_archives = [{ provider: "gemini", account_key: account, node_id: owner, new_only: true }];
  cfg.llm = { driver: "exec", command: [process.execPath, path.join(__dirname, "model-fixture.cjs")] };
  fs.writeFileSync(configFile, JSON.stringify(cfg));
  const h8c = run(archive, serverArgs);
  await until(() => fs.existsSync(cfg.source.control_sock), "h8c startup");
  const socket = net.createServer();
  await new Promise((resolve) => socket.listen(0, "127.0.0.1", resolve));
  endpoint = "http://127.0.0.1:" + socket.address().port;
  await new Promise((resolve) => socket.close(resolve));
  fs.mkdirSync(tmp);
  let yaml = "schemaVersion: 1\nmachines:\n";
  for (const mid of agents) {
    const token = crypto.randomBytes(32).toString("hex");
    const sha = crypto.createHash("sha256").update(token).digest("hex");
    yaml +=
      "  " +
      mid +
      ":\n    displayName: " +
      mid +
      "\n    transport: remote_ws\n    tokenHash: sha256:" +
      sha +
      "\n";
    fs.writeFileSync(tmp + "/" + mid + ".token", token, { mode: 0o600 });
  }
  fs.writeFileSync(tmp + "/machines.yaml", yaml);
  const hub = startHub();
  await until(() => list().catch(() => false), "Hub startup");
  const workers = {};
  for (const id of agents) {
    const dir = root + "/" + id;
    workers[id] = startWorker(id);
    run(
      orbit + "/h8o-runner",
      [
        "--agy-bin",
        "/usr/bin/false",
        "--claude-bin",
        "/usr/bin/false",
        "--codex-bin",
        "/usr/bin/false",
        "--machine-id",
        id,
        "--hub-http",
        endpoint,
        "--hub-ws",
        endpoint.replace("http", "ws") + "/ws/runner",
        "--config-dir",
        tmp,
        "--token-file",
        tmp + "/" + id + ".token",
        "--data-dir",
        root + "/run-" + id,
      ],
      { H8O_WEBTASK_SOCKET: dir + "/w.sock" },
    );
  }
  await ready();
  await until(() => agents.every((id) => fs.existsSync(root + "/" + id + "/w.sock")), "browser workers");
  return { hub, h8c, workers };
}
const question = "最后决定了，保留这份星图草稿。";
async function start(prompt, policy = "manual", machineId = "desk-a", inject = true) {
  const p = await post({ op: "preview", machineId, inject });
  assert.equal(p.fixture, true);
  assert.equal(p.characters > 0, inject);
  assert.ok(!JSON.stringify(p).includes("Injected offline fixture"));
  const q = { op: "start", id: p.ticket, machineId, prompt, inject, policy };
  if (policy === "all") await post(q, 409);
  if (policy === "all") q.confirmAll = true;
  const task = await post(q, 202);
  assert.equal((await post(q)).id, task.id);
  return task.id;
}
async function checks({ hub, h8c, workers }) {
  const id = await start(question);
  const waiting = (t) => t.phase === "waiting" && t.archive === "sent";
  const done = (t) => t.phase === "completed" && t.archive === "sent";
  const a = await get(id, waiting, "first card");
  assert.ok(a.card.actionable);
  assert.equal(fs.readdirSync(provider).filter((n) => n.endsWith(".json")).length, 1);
  const first = JSON.parse(
    fs.readFileSync(
      path.join(
        provider,
        fs.readdirSync(provider).find((n) => n.endsWith(".json")),
      ),
    ),
  );
  assert.equal(first.prompt.split("<spine_context ").length, 2);
  assert.ok(first.prompt.endsWith("</spine_context>\n\n" + question));
  console.log("OK preview, frozen injection, single dispatch and visible card");
  await post({ op: "move", id, version: a.version, machineId: "other-account" }, 409);
  const b = await post({ op: "move", id, version: a.version, machineId: "desk-b" });
  assert.equal(b.machineId, "desk-b");
  assert.equal(b.origin, "desk-a");
  await post({ op: "allow", id, version: a.version, cardId: a.card.id }, 409);
  await stop(workers["desk-a"]);
  await stop(h8c);
  const next = await get(id, (t) => t.phase === "waiting", "card on B");
  await post({ op: "allow", id, version: next.version, cardId: "old-card" }, 409);
  await post({ op: "allow", id, version: next.version, cardId: next.card.id });
  await post({ op: "allow", id, version: next.version, cardId: next.card.id }, 409);
  const pending = await get(id, (t) => t.phase === "completed", "late answer on B");
  assert.equal(pending.archive, "pending");
  assert.match(pending.answer, /SKY-47/);
  console.log(
    "OK cross-machine handoff, different account and stale approvals rejected, origin browser & h8c offline",
  );
  await stop(hub);
  startHub();
  await ready();
  startWorker("desk-a");
  await until(() => fs.existsSync(root + "/desk-a/w.sock"), "restart worker");
  await wait(2300);
  run(archive, serverArgs);
  const final = await get(id, done, "delivery after restart");
  assert.equal(final.events.filter((e) => e.kind === "approved").length, 1);
  const hits = nodeCLI("search", "SKY-47", "--agent", "webchat");
  assert.equal(hits.hits.length, 1);
  const rows = nodeCLI("show", hits.hits[0].ref, "--all").messages;
  assert.equal(rows.filter((m) => m.role === "user").length, 1);
  assert.equal(rows.filter((m) => m.role === "assistant").length, 1);
  for (const kind of ["step", "tool", "permission", "approved", "artifact", "receipt"])
    assert.ok(
      rows.some((m) => m.web.kind === kind),
      kind,
    );
  const compile = () => JSON.parse(cli(spine, "compile", "--ignore-quiet-window", "--json"));
  const c = compile();
  assert.equal(c.notes_inserted, 1, JSON.stringify(c));
  assert.equal(compile().episodes_scanned, 0);
  assert.match(
    cli(spine, "recall", "星图草稿", "--scope", "repo:sample/chart", "--domain", "work"),
    /星图草稿/,
  );
  console.log(
    "OK Hub & worker restart, h8c replay, one human turn, one answer, one compiled note and no duplicate scan",
  );
  const ids = await Promise.all([
    start("review case", "review"),
    start("all case", "all", "desk-b", false),
    start("protected [manual]", "all"),
  ]);
  const [rev, all, manual] = await Promise.all([
    get(ids[0], done, "review"),
    get(ids[1], done, "all"),
    get(ids[2], waiting, "protected"),
  ]);
  assert.ok(rev.events.some((e) => e.kind === "approved" && e.actor === "review"));
  assert.ok(all.events.some((e) => e.kind === "approved" && e.actor === "all"));
  assert.equal(manual.card.auto, false);
  await post({ op: "deny", id: manual.id, version: manual.version, cardId: manual.card.id });
  const denied = await get(manual.id, done, "denied");
  assert.ok(denied.events.some((e) => e.kind === "denied"));
  assert.equal(fs.readdirSync(provider).filter((n) => n.endsWith(".choice")).length, 4);
  assert.ok(rev.events.some((e) => e.text === "短暂可见的步骤"));
  console.log("OK concurrent tasks, explicit all, structured reviewer, manual exception and decline");
}
async function main() {
  const state = await setup();
  if (process.argv.includes("--serve")) {
    const url = endpoint + "/#/webtasks";
    console.log("演示已启动，按 Ctrl-C 结束并清理临时数据。");
    console.log("Demo ready: " + url);
    if (process.argv.includes("--open") && process.platform === "darwin") {
      execFileSync("/usr/bin/open", [url]);
    }
    await new Promise((resolve) => {
      process.once("SIGINT", resolve);
      process.once("SIGTERM", resolve);
    });
  } else await checks(state);
}
main()
  .catch((e) => {
    console.error(e);
    process.exitCode = 1;
  })
  .finally(async () => {
    await Promise.all([...children].map(stop));
    fs.rmSync(root, { recursive: true, force: true });
  });
