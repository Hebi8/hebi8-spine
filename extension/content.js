"use strict";

(() => {
  const provider = Spine.providers[location.hostname];
  const send = Spine.message;
  const currentRoute = () => location.pathname + location.search;
  let editor, hint, account, signal, path, routeURL;
  let head, staleHead;
  let generation = 0;
  let sent = false;
  let pending = false;
  let composing, lastCompositionEnd = -Infinity;
  let fallbackID, firstSeen;
  let offline = "连接中";
  let schedule;
  const archive = Spine.archive(
    chat => send("sync", {chat}),
    error => capsule.status("归档" + error.message),
  );
  const capsule = Spine.capsule({
    preview: () => configure("route", {}, true),
    change: (mode, scope) => configure("change", {mode, scope, key: account.route.account_key}, true),
    alias: label => configure("alias", {label}, true),
    inspect: () => send("inspect"),
    inject: manual,
  });

  async function configure(type, fields = {}, preview = false) {
    if (!hint) return;
    const id = ++generation;
    if (type === "alias") {
      account = null;
      archive.reset();
      capsule.render(null, "切换中");
    }
    try {
      const current = await send(type, {hint, ...fields});
      if (id !== generation) return;
      if (account?.route.account_key !== current.route.account_key) archive.reset();
      account = current;
      capsule.render(account, offline, type === "route");
      collect();
      if (preview && current.route.inject_mode !== "off") {
        const result = await send("open", {key: current.route.account_key});
        if (id === generation) capsule.preview(result.xml);
      }
    } catch (error) {
      if (id !== generation) return;
      if (type === "route" || type === "alias") {
        account = null;
        offline = error.message;
        capsule.render(null, offline);
      }
      capsule.status(error.message);
    }
  }

  function identify(next) {
    signal = next;
    const id = ++generation;
    hint = account = null;
    archive.reset();
    capsule.render(null, "连接中");
    Spine.identity(provider, next).then(value => {
      if (generation !== id) return;
      hint = value;
      configure("route");
    });
  }

  function sameUser() {
    const next = Spine.accountSignal(provider, location.pathname);
    return next.id === signal?.id && next.fallback === signal?.fallback;
  }

  async function manual() {
    const target = editor;
    const start = currentRoute();
    const id = generation;
    const original = Spine.readEditor(target);
    try {
      const result = await send("open", {key: account.route.account_key});
      if (id !== generation || start !== currentRoute() || !sameUser() || !target.isConnected || original !== Spine.readEditor(target)) return;
      if (!result.xml) return capsule.status("已关闭注入");
      if (Spine.prepend(target, result.xml)) capsule.close();
      else capsule.status("已注入");
    } catch (error) {
      capsule.status(error.message);
    }
  }

  // Only delay a trusted first send when auto is armed. Re-check the account,
  // editor and route after the asynchronous read before touching the draft.
  async function submit(event) {
    if (!event.isTrusted || event.isComposing || event.keyCode === 229) return;
    const target = Spine.editor(provider);
    if (!target || target === composing) return;
    let button;
    if (event.type === "keydown") {
      if (event.shiftKey || event.altKey || event.ctrlKey || event.metaKey || event.repeat ||
          performance.now() - lastCompositionEnd < 80 || !target.contains(event.target) || Spine.completionOpen(target)) return;
      button = Spine.sendButton(provider);
    } else {
      button = event.target.closest(Spine.sendSelector(provider));
    }
    if (!button || button.disabled || button.getAttribute("aria-disabled") === "true") return;
    if (pending) {
      event.preventDefault();
      event.stopImmediatePropagation();
      return;
    }
    const original = Spine.readEditor(target);
    const start = currentRoute();
    if (!original.trim() || !Spine.firstTurn(provider, location.pathname, Spine.firstMessage(provider), sent)) return;
    if (account?.route.inject_mode !== "auto" || !sameUser() || Spine.hasOpening(original)) {
      sent = true;
      if (!account) capsule.status(offline);
      return;
    }

    event.preventDefault();
    event.stopImmediatePropagation();
    pending = true;
    const key = account.route.account_key;
    const id = generation;
    let timeout;
    try {
      const result = await Promise.race([
        send("open", {key}),
        new Promise((_, reject) => {
          timeout = setTimeout(() => reject(new Error("离线")), 950);
        }),
      ]);
      if (id === generation && result.account.inject_mode === "auto" && result.account.account_key === key &&
          start === currentRoute() && sameUser() && target.isConnected && !Spine.firstMessage(provider) &&
          original === Spine.readEditor(target) && target !== composing) {
        Spine.prepend(target, result.xml);
        // Let rich editors reconcile the DOM with their transaction state.
        await new Promise(resolve => setTimeout(resolve, 0));
      }
    } catch (error) {
      capsule.status(error.message);
    } finally {
      clearTimeout(timeout);
      pending = false;
    }
    if (!target.isConnected || start !== currentRoute() || target === composing || Spine.firstMessage(provider)) return;
    if (!sameUser() || key !== account?.route.account_key) return capsule.status("账号已切换，请重新发送");
    const draft = Spine.readEditor(target);
    if (draft !== original && !Spine.hasOpening(draft)) return;
    sent = true;
    const submitter = button.isConnected ? button : Spine.sendButton(provider);
    submitter?.click();
  }

  function collect() {
    if (!account || staleHead || !document.body || currentRoute() !== routeURL) return;
    const streaming = Spine.streaming(provider);
    const messages = streaming ? [] : Spine.turns(provider);
    let conversation = Spine.conversation(provider, path);
    if (!conversation && sent && messages.length) {
      // Give a newly created thread time to receive its canonical URL.
      firstSeen ??= Date.now();
      if (Date.now() - firstSeen < 5000) return;
      fallbackID ??= "temporary-" + crypto.randomUUID();
      conversation = fallbackID;
    }
    if (!conversation) return;
    const {account_key, label} = account.route;
    archive.observe({
      provider, account_key, account_label: label || "", conversation_id: conversation,
      title: document.title, model: Spine.model(provider), messages,
    }, streaming);
  }

  function scan() {
    if (!document.body) return;
    const first = Spine.firstMessage(provider);
    const next = Spine.accountSignal(provider, location.pathname);
    const accountChanged = signal?.id !== next.id || signal?.fallback !== next.fallback;
    // History navigation and user switches can leave the old transcript
    // mounted under the new URL/profile until the next view finishes loading.
    const navigated = routeURL !== currentRoute();
    const leavingThread = path && path !== location.pathname && Spine.conversation(provider, path);
    if (leavingThread || (accountChanged && signal && (signal.id || signal.fallback !== next.fallback))) {
      staleHead = head;
    }
    if (staleHead && (first !== staleHead.node || first.textContent !== staleHead.text)) staleHead = null;
    head = first && {node: first, text: first.textContent};
    if (navigated) {
      path = location.pathname;
      routeURL = currentRoute();
      sent = !!Spine.conversation(provider, path);
      fallbackID = firstSeen = null;
      archive.reset();
      capsule.close();
    }
    const found = Spine.editor(provider);
    if (found !== editor) {
      editor = found;
      resize.disconnect();
      if (editor) resize.observe(editor);
    }
    capsule.position(editor);
    if (!editor && !first) return;
    if (accountChanged || (!signal.label && next.label)) identify(next);
    else if (navigated && !sent) configure("route");
    else collect();
  }

  const resize = new ResizeObserver(() => capsule.position(editor));
  const observer = new MutationObserver(() => {
    if (schedule) return;
    schedule = setTimeout(() => { schedule = null; scan(); }, 120);
  });
  observer.observe(document, {
    childList: true, subtree: true, characterData: true, attributes: true,
    attributeFilter: [
      "aria-label", "data-is-streaming", "data-user-id", "data-account-id", "data-message-id", "data-turn-id",
      "data-talvt-turn-state", "data-response-body", "data-dil-message-id", "data-accepted-prompt-id", "data-chatgpt-search-unit-key",
    ],
  });
  window.addEventListener("compositionstart", event => {
    const target = Spine.editor(provider);
    if (target?.contains(event.target)) composing = target;
  }, true);
  window.addEventListener("compositionend", event => {
    if (!composing?.contains(event.target) && !Spine.editor(provider)?.contains(event.target)) return;
    composing = null;
    // Some IMEs commit before dispatching a non-composing Enter.
    lastCompositionEnd = performance.now();
  }, true);
  window.addEventListener("keydown", event => {
    if (event.key === "Enter") submit(event);
  }, true);
  window.addEventListener("click", submit, true);
  window.addEventListener("resize", () => capsule.position(editor));
  window.addEventListener("scroll", () => capsule.position(editor), true);
  window.addEventListener("popstate", scan);
  window.addEventListener("focus", () => {
    if (account) configure("route");
  });
  document.addEventListener("visibilitychange", () => {
    if (document.hidden) {
      if (!Spine.streaming(provider)) archive.flush();
    } else {
      scan();
      configure("route");
    }
  });
  // SPA history changes need not mutate a watched element. Reconnect after
  // pairing or a bridge restart even when the page itself stays idle.
  setInterval(() => {
    if (document.hidden) return;
    scan();
    if (hint && !account) configure("route");
  }, 5000);
  scan();
})();
