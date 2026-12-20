"use strict";

(() => {
  const provider = Spine.providers[location.hostname];
  const send = Spine.message;
  const currentRoute = () => location.pathname + location.search;
  let hint, account, signal, path, routeURL, override;
  let head, staleHead;
  let generation = 0;
  let sent = false;
  let pending = false;
  let resumeSubmit;
  let composing, lastCompositionEnd = -Infinity;
  let fallbackID, firstSeen;
  let offline = "连接中";
  let schedule;
  let submitted;
  const typed = new Map();
  const archive = Spine.archive(
    chat => send("sync", {chat}),
    error => capsule.status("归档" + error.message),
  );
  const capsule = Spine.capsule({
    preview: () => configure("route", {}, true),
    change: (mode, scope) => configure("change", {mode, scope, key: account.route.account_key}, true),
    alias: label => configure("alias", {label}, true),
    inspect: () => send("inspect"),
    toggle: armed => {
      override = armed;
      updateRound();
      capsule.close();
    },
  });

  function armed(mode) {
    return mode === "auto" ? override !== false : mode === "manual" && override === true;
  }

  function updateRound() {
    const first = Spine.firstTurn(provider, location.pathname, Spine.firstMessage(provider), sent);
    const mode = account?.route.inject_mode;
    capsule.round(first, first && armed(mode), mode);
  }

  async function configure(type, fields = {}, preview = false) {
    if (!hint) return;
    const id = ++generation;
    if (type !== "route") override = undefined;
    if (type === "alias") {
      submitted = undefined;
      typed.clear();
      account = null;
      archive.reset();
      capsule.render(null, "切换中");
      updateRound();
    }
    try {
      const current = await send(type, {hint, ...fields});
      if (id !== generation) return;
      const old = account?.route;
      const route = current.route;
      if (!route) {
        account = null;
        offline = "等待账号";
        capsule.render(current, offline, type === "route");
        updateRound();
        return;
      }
      const changed = !old || ["account_key", "inject_mode", "scope", "domain"].some(k => old[k] !== route[k]);
      if (old?.account_key !== route.account_key) {
        submitted = undefined;
        typed.clear();
        archive.reset();
      }
      if (changed) override = undefined;
      account = current;
      resumeSubmit?.();
      capsule.render(account, offline, type === "route" && !changed);
      updateRound();
      collect();
      if (!pending && (changed || preview) && route.inject_mode !== "off") {
        const result = await send("open", {key: route.account_key});
        if (id === generation && result.account.account_key === route.account_key && result.xml) capsule.lens(result);
      }
    } catch (error) {
      if (id !== generation) return;
      if (type === "route" || type === "alias") {
        account = null;
        resumeSubmit?.();
        offline = error.message;
        capsule.render(null, offline);
        updateRound();
      }
      capsule.status(error.message);
    }
  }

  function identify(next) {
    submitted = undefined;
    typed.clear();
    signal = next;
    override = undefined;
    const id = ++generation;
    hint = account = null;
    archive.reset();
    capsule.render(null, "连接中");
    updateRound();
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

  // A Gemini permission choice can look exactly like a user bubble.
  // Only an observed composer submission can authenticate a new turn.
  function rememberSubmission(text, first = false) {
    if (provider !== "gemini" || !account || staleHead || !sameUser()) return;
    submitted = {
      account: account.route.account_key,
      thread: Spine.conversation(provider, location.pathname),
      text: text.trim(), first,
      previous: new Set(Spine.turns(provider).map(m => m.turn_key)),
    };
  }

  // The menu changes intent only. Re-fetch the authorized opening at send time.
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
    if (start !== routeURL || (!account && !sameUser())) scan();
    if (!original.trim()) return;
    if (!Spine.firstTurn(provider, location.pathname, Spine.firstMessage(provider), sent)) {
      rememberSubmission(original);
      return;
    }
    if (Spine.hasOpening(original) || (account && (!armed(account.route.inject_mode) || !sameUser()))) {
      rememberSubmission(original, true);
      sent = true;
      updateRound();
      if (!account) capsule.status(offline);
      return;
    }

    event.preventDefault();
    event.stopImmediatePropagation();
    pending = true;
    const current = () => target.isConnected && start === currentRoute() &&
      target !== composing && !Spine.firstMessage(provider);
    let key, timeout;
    try {
      if (!account) {
        // The composer can hydrate before the profile. Resume as soon as
        // configure has a usable route, even if the preview isn't ready.
        const initialID = signal?.id;
        await new Promise(resolve => {
          resumeSubmit = resolve;
          timeout = setTimeout(resolve, 500);
        });
        clearTimeout(timeout);
        resumeSubmit = null;
        if (!current() || original !== Spine.readEditor(target)) return;
        // Account controls may have changed within the scan debounce window.
        if (!sameUser()) scan();
        if (initialID && initialID !== signal.id) return capsule.status("账号已切换，请重新发送");
      }
      const route = account?.route;
      key = route?.account_key;
      if (armed(route?.inject_mode)) {
        const id = generation;
        const result = await Promise.race([
          send("open", {key}),
          new Promise((_, reject) => {
            timeout = setTimeout(() => reject(new Error("离线")), 950);
          }),
        ]);
        if (id === generation && armed(route.inject_mode) && result.account.inject_mode === route.inject_mode &&
            result.account.scope === route.scope && result.account.domain === route.domain && result.account.account_key === key &&
            current() && sameUser() && original === Spine.readEditor(target)) {
          Spine.prepend(target, result.xml);
          // Let editor mutation observers reconcile before the next paint.
          await Promise.resolve();
        }
      } else if (!account) {
        capsule.status(offline + "，本轮未挂载");
      }
    } catch (error) {
      capsule.status(error.message);
    } finally {
      clearTimeout(timeout);
      pending = false;
    }
    if (!current()) return;
    if (!sameUser() || key !== account?.route.account_key) return capsule.status("账号已切换，请重新发送");
    const draft = Spine.readEditor(target);
    if (draft !== original && !Spine.hasOpening(draft)) return;
    sent = true;
    updateRound();
    const submitter = button.isConnected ? button : Spine.sendButton(provider);
    if (submitter) rememberSubmission(draft, true);
    submitter?.click();
  }

  function collect() {
    if (!account || staleHead || !document.body || currentRoute() !== routeURL) return;
    const streaming = Spine.streaming(provider);
    const messages = streaming && !submitted ? [] : Spine.turns(provider);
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
    const meta = {provider, account_key, account_label: label || "", conversation_id: conversation,
      title: document.title, model: Spine.model(provider)};
    if (submitted && submitted.account === account_key && (!submitted.thread || submitted.thread === conversation) &&
        !conversation.startsWith("temporary-") && sameUser()) {
      const fresh = messages.filter(m => m.role === "user" && !submitted.previous.has(m.turn_key));
      if (fresh.length && !fresh.at(-1).turn_key.startsWith("user:seq-")) {
        const m = fresh.at(-1);
        if (fresh.length === 1 && m.text.trim() === submitted.text) {
          typed.set(m.turn_key, {text:m.text, first:submitted.first});
          // A delayed streaming indicator cancels the normal archive timer.
          // Send only the bound question independently of that timer.
          const question = {...m, submitted:true, started:submitted.first};
          const id = generation;
          send("sync", {chat:{...meta, messages:[question], updated_at_ms:Date.now()}}).catch(error => {
            if (id === generation && account?.route.account_key === account_key &&
                Spine.conversation(provider, location.pathname) === conversation) capsule.status("归档" + error.message);
          });
        }
        submitted = undefined;
      }
    }
    if (typed.size) {
      for (const m of messages) {
        const proof = typed.get(m.turn_key);
        if (proof && proof.text === m.text) {
          m.submitted = true;
          if (proof.first) m.started = true;
        }
      }
    }
    archive.observe({...meta, messages}, streaming);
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
    if (leavingThread) {
      submitted = undefined;
      typed.clear();
      staleHead = head;
    } else if (!staleHead && accountChanged && signal && (signal.id || signal.fallback !== next.fallback)) {
      // Re-rendering a profile control may briefly remove the same identity.
      staleHead = head && {...head, previous: signal};
    }
    if (staleHead && (first !== staleHead.node || first.textContent !== staleHead.text ||
        (staleHead.previous?.id === next.id && staleHead.previous.fallback === next.fallback))) staleHead = null;
    head = first && {node: first, text: first.textContent};
    if (navigated) {
      path = location.pathname;
      routeURL = currentRoute();
      sent = !!Spine.conversation(provider, path);
      override = undefined;
      fallbackID = firstSeen = null;
      archive.reset();
      capsule.close();
    }
    const editor = Spine.editor(provider);
    capsule.bind(editor);
    updateRound();
    Spine.foldOpenings(provider);
    if (!editor && !first) return;
    if (accountChanged || (!signal.label && next.label)) identify(next);
    else if (navigated && !sent) configure("route");
    else collect();
  }

  const observer = new MutationObserver(records => {
    Spine.foldChanges(provider, records);
    if (schedule || records.every(r => r.target.id === "h8s-capsule")) return;
    schedule = setTimeout(() => { schedule = null; scan(); }, 120);
  });
  observer.observe(document, {
    childList: true, subtree: true, characterData: true, attributes: true,
    attributeFilter: [
      "class", "style", "data-theme", "aria-label", "aria-busy", "data-is-streaming", "data-user-id", "data-account-id", "data-message-id", "data-turn-id",
      "data-talvt-turn-state", "data-response-body", "data-dil-message-id", "data-accepted-prompt-id", "data-chatgpt-search-unit-key",
      "data-user-message-bubble",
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
  window.addEventListener("resize", scan);
  matchMedia("(prefers-color-scheme: dark)").addEventListener("change", scan);
  window.addEventListener("scroll", capsule.position, true);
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
