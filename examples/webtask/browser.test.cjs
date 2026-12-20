"use strict";
const { test } = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const os = require("node:os");
const { execFileSync } = require("node:child_process");
const { setTimeout: wait } = require("node:timers/promises");
const { makeWorker, submittedText } = require("./worker.cjs");

// The isolated account and fixture exist only under this temporary root.
async function fixture(t) {
  const home = fs.mkdtempSync(path.join(os.tmpdir(), "web-fixture-"));
  const original = {};
  const vars = {
    HOME: home,
    H8S_CONFIG_DIR: home + "/config",
    H8S_DATA_DIR: home + "/data",
    H8S_CACHE_DIR: home + "/cache",
  };
  for (const [k, v] of Object.entries(vars)) {
    original[k] = process.env[k];
    process.env[k] = v;
  }
  t.after(() => {
    for (const [k, v] of Object.entries(original))
      if (v === undefined) delete process.env[k];
      else process.env[k] = v;
    fs.rmSync(home, { recursive: true, force: true });
  });
  const collector = process.env.WEBCHAT_TEST_BIN;
  execFileSync(process.env.H8S_TEST_BIN, [
    "init",
    "--root",
    "sample",
    "--node-id",
    "test",
    "--sync-transport",
    "none",
  ]);
  const worker = await makeWorker({ state: home + "/state", collector, fixture: home + "/site" });
  t.after(() => worker.browser.close());
  const { preview } = await worker.handle({ op: "preview", inject: true });
  const start = { op: "start", id: preview.ticket, inject: true, prompt: "one small check" };
  const opened = await worker.handle(start);
  const base = { binding: opened.binding, fixture: true, id: start.id };
  assert.equal(opened.phase, "waiting");
  assert.ok(opened.card.actionable);
  return { worker, page: worker.pages.get(start.id), base, start, opened };
}

test("only injected formatting may vary", () => {
  const original = '<spine_context mode="interactive">\n$30 and $20\n</spine_context>\n\nkeep $50';
  assert.ok(submittedText(original.replace("$30 and $20", "30 and 20"), original, "keep $50"));
  assert.ok(!submittedText(original.replace("keep $50", "keep 50"), original, "keep $50"));
  assert.ok(!submittedText(original.replace("30", "31"), original, "keep $50"));
  assert.ok(!submittedText("keep 50", "keep $50", "keep $50"));
});

test("operator handles a card directly, transient progress survives the poll and no command is duplicated", async (t) => {
  const { worker, page, base, start, opened } = await fixture(t);
  await assert.rejects(worker.handle(start));
  await assert.rejects(worker.handle({ ...base, op: "allow", actor: "human", cardId: "stale" }));
  await page.getByRole("button", { name: "允许一次" }).click();
  await page.locator('[data-task-step="2"]').waitFor();
  await wait(350);
  assert.equal(await page.locator('[data-task-step="flash"]').count(), 0);
  const observation = await worker.handle({ ...base, op: "observe" });
  assert.ok(observation.events.some((e) => e.text === "短暂可见的步骤"));
  assert.ok(!observation.events.some((e) => e.kind === "approved"));
  await assert.rejects(worker.handle({ ...base, op: "allow", actor: "human", cardId: opened.card.id }));
  assert.equal(observation.phase, "running");
  assert.equal(observation.answer, undefined);
  await page
    .locator("message-content")
    .getByText(/SKY-47/)
    .waitFor();
  const partial = await worker.handle({ ...base, op: "observe" });
  assert.equal(partial.phase, "running");
  await wait(1250);
  assert.equal((await worker.handle({ ...base, op: "observe" })).phase, "completed");
});

test("account, thread, first message and exact permission text must still match", async (t) => {
  const { worker, page, base, opened } = await fixture(t);
  const decide = () => worker.handle({ ...base, op: "allow", actor: "human", cardId: opened.card.id });
  await page.locator(".permission-summary").evaluate((e) => (e.textContent = "different"));
  await assert.rejects(decide());
  await page.locator(".permission-summary").evaluate((e) => (e.textContent = "读取公开样例图例"));
  await page.locator('[aria-label="Google Account"]').evaluate((e) => (e.dataset.accountId = "another"));
  await assert.rejects(decide());
  await page.locator('[aria-label="Google Account"]').evaluate((e) => (e.dataset.accountId = "sample"));
  const here = page.url();
  await page.evaluate(() => history.replaceState({}, "", "/app/another"));
  await assert.rejects(decide());
  await page.evaluate((url) => history.replaceState({}, "", url), here);
  await page.locator("user-query").evaluate((e) => (e.textContent = "new prompt"));
  await assert.rejects(decide());
  assert.equal(await page.getByRole("button", { name: "允许一次" }).isEnabled(), true);
});

test("persistent-only, ambiguous or hidden controls cannot be auto-clicked", async (t) => {
  const { worker, page, base, opened } = await fixture(t);
  await page.evaluate(() => {
    document
      .querySelector("main")
      .insertAdjacentHTML("beforeend", '<user-query data-message-id="u2">another turn</user-query>');
  });
  await assert.rejects(worker.handle({ ...base, op: "observe" }));
  await page
    .locator("user-query")
    .last()
    .evaluate((e) => e.remove());
  await page.getByRole("button", { name: "允许一次" }).evaluate((e) => (e.textContent = "始终允许"));
  let obs = await worker.handle({ ...base, op: "observe" });
  assert.equal(obs.card.actionable, false);
  await page.getByRole("button", { name: "始终允许" }).evaluate((e) => (e.textContent = "允许一次"));
  await page.locator("remy-confirmation-card-v2").evaluate((e) => e.after(e.cloneNode(true)));
  obs = await worker.handle({ ...base, op: "observe" });
  assert.equal(obs.card.actionable, false);
  await page
    .locator("remy-confirmation-card-v2")
    .last()
    .evaluate((e) => e.remove());
  await page.locator("remy-confirmation-card-v2").evaluate((e) => (e.hidden = true));
  await assert.rejects(worker.handle({ ...base, op: "allow", actor: "all", cardId: opened.card.id }));
});
