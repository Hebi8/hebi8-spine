"use strict";

(() => {
  const sites = {
    gemini: {
      editor: 'rich-textarea [contenteditable="true"], .ql-editor[contenteditable="true"], textarea[aria-label*="prompt" i]',
      send: 'button.send-button, .send-button-container button, button[data-test-id="send-button"]',
      stop: '.stop-button, button[data-test-id="stop-button"], model-response .response-loading',
      profile: 'a[href*="accounts.google.com/SignOutOptions"], [aria-label*="Google Account" i], [aria-label*="Google 账号"], [aria-label*="Google 帐号"], [aria-label*="Google 帳戶"], [aria-label*="Google アカウント"]',
      user: 'user-query',
      assistant: 'model-response',
      userBody: '.query-text',
      userFallback: '.query-content',
      assistantBody: 'message-content',
      assistantFallback: '.model-response-text',
      model: '[data-test-id="bard-mode-menu-button"]',
    },
    chatgpt: {
      editor: '[data-composer-input][contenteditable="true"], [data-chatgpt-composer] .ProseMirror[contenteditable="true"], #prompt-textarea, [data-testid="composer-text-input"] [contenteditable="true"], textarea[name="prompt-textarea"]',
      send: '[data-chatgpt-composer] button[type="submit"], form:has([data-composer-input]) button[type="submit"], button[data-testid="send-button"], button#composer-submit-button:not([data-testid="stop-button"])',
      stop: '[data-talvt-turn-state]:not([data-talvt-turn-state="complete"]), button[data-testid="stop-button"], .result-streaming',
      profile: 'button[aria-label*="profile menu" i], button[aria-label*="个人资料菜单"], button[aria-label*="プロフィール メニュー"], button[aria-label*="プロフィールメニュー"], [data-testid="accounts-profile-button"], [data-testid="profile-button"], [data-testid="user-menu-button"], [data-testid="profile-menu-button"]',
      user: '[data-accepted-prompt-id], [data-message-author-role="user"]',
      assistant: '[data-chatgpt-assistant-response], [data-message-author-role="assistant"]',
      userBody: '[data-user-message-bubble] .whitespace-pre-wrap',
      userFallback: '[data-user-message-bubble], .whitespace-pre-wrap',
      assistantBody: '[data-response-body]',
      assistantFallback: '[data-dil-response], [data-dil-message-id], .markdown',
      model: '[data-composer-model-picker]',
    },
    claude: {
      editor: '[data-testid="chat-input"][contenteditable="true"], .ProseMirror[contenteditable="true"], textarea[data-testid="chat-input"]',
      send: 'button[data-testid="chat-input-send"], button[data-testid="send-button"], button[aria-label="Send Message" i]',
      model: '[data-testid="model-selector"]',
      stop: '[data-is-streaming="true"], button[data-testid="stop-button"]',
      profile: 'nav button[data-look="account"], [data-testid="user-menu-button"], [data-testid="account-menu-button"], [data-testid="profile-button"], button[aria-label*="account menu" i]',
      user: '[data-testid="user-message"]',
      assistant: '[data-testid="assistant-message"], .font-claude-response, .font-claude-response-body',
      userBody: '.whitespace-pre-wrap, pre',
      assistantBody: '.standard-markdown, .font-claude-response-body',
    },
  };
  const commonSend = 'button[aria-label="Send" i], button[aria-label="Send prompt" i], button[aria-label="Send message" i], button[aria-label="发送"], button[aria-label="发送消息"], button[aria-label="发送提示"], button[aria-label="送信"]';
  const commonStop = 'button[aria-label^="Stop" i], button[aria-label^="停止"], button[aria-label="中断"]';
  const visible = node => !node.hidden && node.checkVisibility({visibilityProperty:true, opacityProperty:true});
  // Chromium skips layout for off-screen content-visibility:auto turns.
  // Keep line boundaries even when the host supplies no literal newlines.
  function blockText(node) {
    let value = "", afterBlock = false;
    for (const child of node.childNodes) {
      if (child.nodeType === 1) {
        if (child.hidden || child.getAttribute("aria-hidden") === "true") continue;
        if (child.tagName === "BR") {
          value += "\n";
          afterBlock = false;
          continue;
        }
      } else if (child.nodeType !== 3) continue;
      const block = /^(P|DIV|PRE|LI|UL|OL|BLOCKQUOTE|H[1-6])$/.test(child.tagName);
      if ((block || afterBlock) && value && !value.endsWith("\n")) value += "\n";
      value += child.nodeType === 3 ? child.textContent : blockText(child);
      afterBlock = block;
    }
    return value;
  }

  function text(node) {
    return node.innerText?.trim() || (node.childElementCount ? blockText(node) : node.textContent || "").trim();
  }
  const firstVisible = (root, selector) => [...root.querySelectorAll(selector)].find(visible);

  const plan = /(?:^|\s*[·•・|]\s*|\s+)(?:free|plus|pro|max|team|business|enterprise|edu|go|ultra)(?:\s+plan)?$/i;
  const loading = /^(?:loading|(?:profile|account) (?:is )?loading|(?:正在)?(?:加[载載]|載入)|(?:プロフィール|アカウント)?(?:を)?(?:読み込み中|読み込んで|ロード中|ロードして))/i;

  function profileName(line) {
    const name = line.normalize("NFKC").replace(/[\p{Co}\p{Cc}\p{Cf}\p{So}\uFE0E\uFE0F]/gu, "")
      .trim().replace(plan, "").trim();
    if (name.length > 64 || !/[\p{L}\p{N}]/u.test(name) || loading.test(name) || /^[A-Z]{1,2}$/.test(name) ||
        /^(open |profile|account|settings|menu|用户菜单|打开|设置|プロフィールメニュー)/i.test(name)) return "";
    return name;
  }

  // Read only profile controls. Never inspect cookies, page storage or network data.
  function accountSignal(provider, path, root = document) {
    const buttons = root.querySelectorAll(sites[provider].profile);
    const menu = root.querySelector('[data-testid="user-menu"], [data-testid="account-menu"], [data-testid="profile-menu"]');
    const slot = provider === "gemini" && path.match(/^\/u\/(\d+)(?:\/|$)/);
    const fallback = slot ? "u" + slot[1] : "default";
    let name = "", user = "", email = "";
    for (const el of [...buttons, menu]) {
      if (!el) continue;
      user ||= el.getAttribute("data-account-id") || el.getAttribute("data-user-id") || "";
      if (el.getAttribute("aria-busy") === "true") continue;
      // The ChatGPT sidebar uses an empty overlay button. Its adjacent
      // caption holds the name and plan. Claude keeps the plan in <small>.
      let caption = el;
      if (provider === "chatgpt" && el.nextElementSibling?.classList.contains("pointer-events-none")) {
        caption = el.nextElementSibling;
      } else if (provider === "claude" && el.getAttribute("data-look") === "account") {
        caption = el.querySelector(":scope > span") || el;
      }
      const lines = text(caption).split("\n");
      const labels = [el.getAttribute("aria-label"), el.getAttribute("title"), ...lines];
      email ||= labels.join(" ").match(/[\w.+-]+@[\w.-]+\.[a-z]{2,}/i)?.[0] || "";
      if (el !== menu) name ||= lines.map(profileName).find(Boolean) || "";
    }
    const label = email ? email.split("@")[0] : name;
    return {fallback, id: user || email.toLowerCase() || name, label};
  }

  async function identity(provider, signal) {
    const key = signal.id ? await Spine.digest(signal.id) : signal.fallback;
    return {account_key: provider + ":" + key, label: signal.label};
  }

  function conversation(provider, path) {
    const patterns = {
      gemini: /^\/(?:u\/\d+\/)?(?:app|gem\/[^/]+)\/([^/]+)/,
      chatgpt: /\/c\/([^/]+)/,
      claude: /^\/chat\/([^/]+)/,
    };
    return path.match(patterns[provider])?.[1] || "";
  }

  // A routed history page isn't new, even while its transcript is hydrating.
  function firstTurn(provider, path, history, sent) {
    if (history || sent || conversation(provider, path)) return false;
    switch (provider) {
      case "gemini": return /^\/(?:u\/\d+\/)?(?:app|gem\/[^/]+)?\/?$/.test(path);
      case "chatgpt": return /^\/(?:g\/[^/]+(?:\/project)?)?\/?$/.test(path);
      case "claude": return /^\/(?:new|project\/[^/]+)?\/?$/.test(path);
      default: return false;
    }
  }

  function model(provider) {
    const label = document.querySelector("[data-model-selection-label]");
    if (label) return text(label) || label.dataset.modelSelectionLabel;
    const button = document.querySelector(sites[provider].model + ', [data-testid="model-switcher-dropdown-button"], [data-testid="model-selector-dropdown"], .model-selector');
    return button ? text(button) : "";
  }

  function completionOpen(editor) {
    return !!editor.closest("[aria-activedescendant]")?.getAttribute("aria-activedescendant").trim() ||
      !!firstVisible(document, '[role="listbox"], [role="menu"], .ql-mention-list-container, [data-tippy-root]');
  }

  function turnInfo(provider, node, user) {
    const parent = node.closest("[data-message-id], [data-turn-id]");
    const commonID = parent?.dataset.messageId || parent?.dataset.turnId;
    if (provider === "chatgpt") {
      const id = user ? node.dataset.acceptedPromptId :
        node.dataset.responseBody || node.querySelector("[data-response-body]")?.dataset.responseBody ||
        node.querySelector("[data-dil-message-id]")?.dataset.dilMessageId || node.dataset.dilMessageId;
      const unit = node.closest("[data-chatgpt-search-unit-key]") || node.querySelector("[data-chatgpt-search-unit-key]");
      const index = unit?.dataset.chatgptSearchUnitKey.match(/:(\d+):(user|assistant)$/)?.[1];
      return {id: id || commonID || node.closest("[data-turn-key]")?.dataset.turnKey, index};
    }
    if (provider === "gemini") {
      const turn = node.closest(".conversation-container[id]");
      const query = (user ? node : turn)?.querySelector(".query-content[id]");
      const body = user ? query : node.querySelector("message-content[id]");
      const child = node.querySelector("[data-message-id], [data-turn-id]");
      const id = node.dataset.messageId || node.dataset.turnId || child?.dataset.messageId || child?.dataset.turnId ||
        body?.id || commonID || turn?.id || node.id;
      return {id, index: query?.id.match(/^user-query-content-(\d+)$/)?.[1]};
    }
    return {id: commonID};
  }

  function messageText(site, node, user, render = false) {
    let parts = [...node.querySelectorAll(user ? site.userBody : site.assistantBody)];
    const fallback = user ? site.userFallback : site.assistantFallback;
    if (!parts.length && fallback) parts = [...node.querySelectorAll(fallback)];
    // Keep every outer section once, without copying nested renderers twice.
    parts = parts.filter(part => !parts.some(p => p !== part && p.contains(part)));
    if (!parts.length) parts = [node];
    if (!user) return parts.map(text).filter(Boolean).join("\n\n");
    // ChatGPT may attach an accepted ID to an existing bubble's ancestor.
    // Keep a single observer on the bubble across that transition.
    const bubble = site === sites.chatgpt ? node.querySelector("[data-user-message-bubble]") || node : node;
    const splitOpening = site === sites.claude && /<spine_context\b/i.test(node.textContent);
    return Spine.bubble(bubble, parts, part => {
      if (site === sites.gemini) {
        // A hidden heading repeats the start of the prompt before the
        // actual lines. Empty paragraphs contain a single <br>.
        const lines = part.querySelectorAll(".query-text-line");
        if (lines.length) return Array.from(lines, line => line.textContent).join("\n");
      }
      if (part.tagName === "PRE") return blockText(part);
      // Read the light DOM even when inline code splits the text and the
      // host's current CSS collapses literal newlines during hydration.
      if ((splitOpening && part.tagName === "P") || /^\s*<spine_context\b/i.test(part.textContent)) {
        return part.childElementCount ? blockText(part) : part.textContent;
      }
      return text(part);
    }, render);
  }

  // An optimistic bubble can be shown before it has a turn ID. Project it
  // immediately, but let turns() wait for the canonical message wrapper.
  const bubbleSelector = site => site === sites.chatgpt ? site.user + ", [data-user-message-bubble]" : site.user;

  function foldOpenings(provider, root = document) {
    const site = sites[provider];
    const selector = bubbleSelector(site);
    for (const node of root.querySelectorAll(selector)) {
      if (!node.parentElement?.closest(selector) && /<spine_context\b/i.test(node.textContent)) {
        messageText(site, node, true, true);
      }
    }
  }

  // Fold a new or re-rendered user bubble before paint. Account routing and
  // archive collection can wait for the debounced scan.
  function foldChanges(provider, records) {
    const selector = bubbleSelector(sites[provider]);
    for (const record of records) {
      if (record.type === "attributes" && record.attributeName !== "data-user-message-bubble") continue;
      const el = record.target.nodeType === 1 ? record.target : record.target.parentElement;
      if (el?.closest(selector) || [...record.addedNodes].some(n =>
          n.nodeType === 1 && /<spine_context\b/i.test(n.textContent))) {
        foldOpenings(provider);
        return;
      }
    }
  }

  function turns(provider, root = document) {
    const site = sites[provider];
    const selector = site.user + ", " + site.assistant;
    const nodes = [...root.querySelectorAll(selector)];
    const messages = [];
    for (const node of nodes) {
      if (node.parentElement?.closest(selector) || node.closest('[aria-hidden="true"]')) continue;
      const user = node.matches(site.user);
      const content = messageText(site, node, user);
      if (!content) continue;
      const role = user ? "user" : "assistant";
      const {id, index} = turnInfo(provider, node, user);
      // A provider turn can contain both roles. Reserve a slot for each.
      const seq = index === undefined ? undefined : Number(index) * 2 + (user ? 0 : 1);
      const timestamp = node.querySelector("time[datetime]")?.dateTime;
      const at = Date.parse(timestamp);
      messages.push({
        turn_key: role + ":" + (id || "seq-" + (seq ?? messages.length)), role, seq, text: content,
        time_ms: Number.isFinite(at) ? at : 0,
      });
    }
    // Never mix viewport positions and absolute indices in one window.
    const global = messages.every((m, i) => Number.isSafeInteger(m.seq) && (!i || m.seq > messages[i-1].seq));
    messages.forEach((m, i) => {
      if (global) m.global_seq = true;
      else m.seq = i;
    });
    return messages;
  }

  function readEditor(editor) {
    if (editor.tagName === "TEXTAREA") return editor.value;
    return editor.innerText;
  }

  function hasOpening(value) {
    return /^\s*<spine_context\b[^>]*>[\s\S]*?<\/spine_context>/i.test(value);
  }

  function prepend(editor, xml) {
    const value = readEditor(editor);
    if (!xml || hasOpening(value)) return false;
    const prefix = xml + "\n\n";
    editor.focus();
    if (editor.tagName === "TEXTAREA") {
      // Use the prototype setter to notify controlled React textareas.
      const setter = Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, "value").set;
      setter.call(editor, prefix + value);
      editor.setSelectionRange(editor.value.length, editor.value.length);
    } else {
      // Insert at the start; never replace the user's rich text or attachments.
      const doc = editor.ownerDocument;
      const fragment = doc.createDocumentFragment();
      // Quill represents every line as a block and discards inline breaks.
      const paragraphs = editor.classList.contains("ql-editor") && editor.firstElementChild?.matches("p");
      for (const line of prefix.split("\n").slice(0, -1)) {
        if (paragraphs) {
          const p = doc.createElement("p");
          p.append(line || doc.createElement("br"));
          fragment.append(p);
        } else {
          fragment.append(line, doc.createElement("br"));
        }
      }
      const block = !paragraphs && editor.firstElementChild?.matches("p,div") ? editor.firstElementChild : editor;
      block.prepend(fragment);
      doc.getSelection().collapse(editor, editor.childNodes.length);
    }
    editor.dispatchEvent(new InputEvent("input", {bubbles: true, inputType: "insertText", data: prefix}));
    return true;
  }

  Object.assign(Spine, {
    accountSignal, identity, conversation, firstTurn, turns, foldOpenings, foldChanges, model, completionOpen, readEditor, hasOpening, prepend,
    editor: provider => firstVisible(document, sites[provider].editor),
    sendSelector: provider => sites[provider].send + ", " + commonSend,
    streaming: provider => !!firstVisible(document, sites[provider].stop + ", " + commonStop),
    firstMessage: provider => document.querySelector(bubbleSelector(sites[provider]) + ", " + sites[provider].assistant),
    sendButton: provider => firstVisible(document, Spine.sendSelector(provider)),
  });
})();
