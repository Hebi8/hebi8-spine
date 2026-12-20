"use strict";

// Run synchronously inside a Playwright page. Restrict reads to displayed
// controls in the current turn. No app state, cookies, hidden thoughts, request
// interception or private Gemini RPCs. The same function validates a click.
function readPage({ operation, expected, rawAccount, expectedThread }) {
  if (location.origin !== "https://gemini.google.com") return null;
  const visible = (e) =>
    e &&
    !e.closest("[hidden],[aria-hidden=true],model-thoughts,thought-chip,thinking-panel") &&
    e.checkVisibility({ visibilityProperty: true, opacityProperty: true }) &&
    e.getClientRects().length > 0;
  const all = (root, sel) => [...root.querySelectorAll(sel)].filter(visible);
  const label = (e) => (e.innerText || e.getAttribute("aria-label") || "").trim();
  const accounts = all(
    document,
    'a[href*="accounts.google.com/SignOutOptions"], [aria-label*="Google Account" i], [aria-label*="Google 账号"], [aria-label*="Google 帐号"], [aria-label*="Google アカウント"]',
  );
  const ids = new Set(
    accounts.map((e) => e.getAttribute("data-account-id") || e.getAttribute("data-user-id")).filter(Boolean),
  );
  if (!ids.size)
    for (const e of accounts) {
      const mail = [e.getAttribute("aria-label"), e.title, label(e)]
        .join(" ")
        .match(/[\w.+-]+@[\w.-]+\.[a-z]{2,}/i);
      if (mail) ids.add(mail[0].toLowerCase());
    }
  if (ids.size !== 1) return null;
  const account = [...ids][0];
  const thread = location.pathname.match(/^\/(?:u\/\d+\/)?app\/([A-Za-z0-9_-]+)\/?$/)?.[1] || "";
  if (operation === "identity") return { account, thread };
  if (account !== rawAccount || (expectedThread && expectedThread !== thread)) return null;
  const users = all(document, "user-query");
  const stableID = (node, body) =>
    node.dataset.messageId ||
    node.dataset.turnId ||
    node.querySelector("[data-message-id]")?.dataset.messageId ||
    node.querySelector("[data-turn-id]")?.dataset.turnId ||
    node.querySelector(body)?.id ||
    node.closest(".conversation-container[id]")?.id ||
    node.id;
  const taskButton = () =>
    all(document, "button,[role=tab],[role=button]").filter((b) => /^(任务|Task|タスク)$/i.test(label(b)));
  const active = (b) =>
    ["aria-pressed", "aria-selected", "aria-checked"].some((key) => b.getAttribute(key) === "true") ||
    b.getAttribute("data-state") === "active" ||
    !!document.querySelector(
      '[data-placeholder="描述任务"],[placeholder="Describe your task"],[aria-label="描述任务"]',
    );
  if (operation === "task" || operation === "send") {
    if (
      document.querySelector("user-query,model-response") ||
      document.querySelector("input[type=file]")?.files?.length
    )
      return null;
    if (thread || users.length || !/^\/(?:u\/\d+\/)?app\/?$/.test(location.pathname)) return null;
    const buttons = taskButton();
    if (buttons.length !== 1) return null;
    if (operation === "task") {
      if (!active(buttons[0])) buttons[0].click();
      return true;
    }
    const editors = all(
      document,
      'rich-textarea [contenteditable=true],.ql-editor[contenteditable=true],textarea[aria-label*="prompt" i]',
    );
    const senders = all(
      document,
      'button.send-button,button[data-test-id="send-button"],.send-button-container button',
    );
    if (
      !active(buttons[0]) ||
      editors.length !== 1 ||
      senders.length !== 1 ||
      (
        editors[0].value ??
        (editors[0].firstElementChild?.matches("p")
          ? [...editors[0].children].map((p) => p.textContent).join("\n")
          : editors[0].innerText)
      ).trim() !== expected ||
      senders[0].matches(":disabled,[aria-disabled=true]")
    )
      return null;
    senders[0].click();
    return true;
  }
  if (!thread || users.length !== 1) return null;
  const first = users[0];
  const lines = first.querySelectorAll(".query-text-line");
  const question = lines.length
    ? [...lines].map((l) => l.textContent).join("\n")
    : label(first.querySelector(".query-text,.query-content") || first);
  const userId = stableID(first, ".query-content[id]");
  if (!userId) return null;
  // Never identify a permission by its label alone. Only a scoped, identified
  // provider card, independent of message-content, can offer an action.
  const responses = all(document, "model-response");
  if (responses.length > 1) return null;
  const response = responses[0];
  const view = { thread, userId, question, events: [], answerId: "", answer: "", finished: false };
  if (
    operation !== "watch" &&
    (!response || !(first.compareDocumentPosition(response) & Node.DOCUMENT_POSITION_FOLLOWING))
  )
    return operation === "observe" ? view : null;
  const answerId = response ? stableID(response, "message-content[id]") || "" : "";
  view.answerId = answerId;
  if (operation === "watch") {
    const observed = new Map();
    const observer = new MutationObserver(() => {
      const now = readPage({ operation: "observe", rawAccount, expectedThread: thread });
      if (!now || now.thread !== thread || now.userId !== userId || now.question !== question) return;
      for (const event of now.events) {
        const id = JSON.stringify(event);
        if (!observed.has(id) && observed.size < 256) observed.set(id, { ...event, at: Date.now() });
      }
    });
    observer.observe(document.body, {
      childList: true,
      subtree: true,
      characterData: true,
      attributes: true,
      attributeFilter: ["hidden", "aria-hidden", "class"],
    });
    return {
      drain() {
        const out = [...observed.values()];
        observed.clear();
        return out;
      },
      close() {
        observer.disconnect();
        observed.clear();
      },
    };
  }
  const blocked = "message-content,model-thoughts,thought-chip,pre,code,[contenteditable=true]";
  for (const [kind, sel] of [
    ["step", "[data-task-step],task-progress-step"],
    ["tool", "tool-call-card"],
    ["artifact", "[data-artifact-id],artifact-card"],
    ["error", "[data-task-error]"],
    ["retry", "[data-task-retry]"],
  ]) {
    for (const e of all(response, sel)) {
      if (e.closest(blocked)) continue;
      if (
        e.querySelector(
          "model-thoughts,thought-chip,thinking-panel,input,textarea,iframe,[contenteditable=true]",
        )
      )
        continue;
      const name = kind === "tool" ? "已显示工具调用" : label(e).slice(0, 240);
      if (name)
        view.events.push({
          kind,
          text: name,
          key: e.dataset.callId || e.dataset.artifactId || e.dataset.taskStep || e.id || "",
        });
    }
  }
  if (all(response, "[data-task-error]").length) view.failed = true;
  const cards = all(
    response,
    "remy-confirmation-card-v2,gem-banner.remy-confirmation-card-v2,[data-card-id]",
  ).filter(
    (e) => !e.closest(blocked) && !e.parentElement.closest("remy-confirmation-card-v2,[data-card-id]"),
  );
  if (cards.length) {
    const card = cards[0];
    const key = card.dataset.cardId || card.id;
    const buttons = all(card, "button:not(:disabled):not([aria-disabled=true])");
    const yes = buttons.filter((e) => /^(Allow once|允许一次|仅允许一次|今回のみ許可)$/i.test(label(e)));
    const no = buttons.filter((e) =>
      /^(Don't allow|Don’t allow|Deny|拒绝|不允许|許可しない)$/i.test(label(e)),
    );
    const walker = document.createTreeWalker(card, NodeFilter.SHOW_TEXT);
    const bits = [];
    while (walker.nextNode()) {
      const n = walker.currentNode;
      if (
        !n.parentElement.closest("button,input,textarea,select") &&
        visible(n.parentElement) &&
        n.textContent.trim()
      )
        bits.push(n.textContent.trim());
    }
    const text = bits.join(" ");
    const safe =
      cards.length === 1 &&
      !card.closest("tool-call-card") &&
      !!answerId &&
      !!key &&
      !!text &&
      text.length <= 1500 &&
      yes.length === 1 &&
      no.length === 1 &&
      !card.querySelector("input,textarea,select,iframe,[contenteditable=true]") &&
      (card.matches("remy-confirmation-card-v2,gem-banner.remy-confirmation-card-v2") ||
        (yes[0].dataset.testid === "confirmation-primary-button-0" &&
          no[0].dataset.testid?.startsWith("confirmation-secondary-button-")));
    view.card = {
      key: key || "",
      text: text.slice(0, 1500) || "请在 Gemini 中确认",
      options: buttons.map(label),
      actionable: safe,
    };
    if (operation === "allow" || operation === "deny") {
      if (!safe || JSON.stringify([thread, userId, question, answerId, view.card]) !== expected) return null;
      (operation === "allow" ? yes[0] : no[0]).click();
      return true;
    }
  }
  if (operation !== "observe") return null;
  if (
    !view.card &&
    answerId &&
    !all(
      document,
      '.stop-button,button[data-test-id="stop-button"],model-response .response-loading,[aria-busy=true] model-response',
    ).length
  ) {
    const parts = all(response, "message-content").filter(
      (e) =>
        !e.closest("tool-call-card,remy-confirmation-card-v2,[data-card-id]") &&
        !e.querySelector(
          "model-thoughts,thought-chip,tool-call-card,remy-confirmation-card-v2,[data-card-id],input,textarea",
        ),
    );
    view.answer = parts.map(label).filter(Boolean).join("\n\n");
    view.finished =
      !!view.answer &&
      !!all(
        response,
        '[data-test-id*="thumb"],[data-test-id*="copy-button"],[aria-label*="Good response"],[aria-label*="回答不错"],[aria-label*="赞"]',
      ).length;
  }
  return view;
}
module.exports = { readPage };
