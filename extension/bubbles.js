"use strict";

(() => {
  // A closed root projects a visual copy. Framework-owned light DOM is never
  // moved or annotated. Only this isolated world can supply an archive entry.
  const folds = new WeakMap();
  const opening = /^\s*(<spine_context\b[^>]*>(?:[^\r\n]*|[\s\S]*?\n[ \t]*)<\/spine_context>)[ \t]*(?:\r?\n){1,2}([\s\S]*)$/i;

  function mount(node) {
    const root = node.attachShadow({mode:"closed"});
    const css = new CSSStyleSheet();
    css.replaceSync(`
      [hidden] { display:none !important }
      button { font:inherit; font-size:12px; line-height:1.55; width:fit-content;
        max-width:100%; display:flex; align-items:center; gap:7px; padding:4px 9px; margin:0 0 7px;
        border-radius:7px; cursor:pointer; white-space:nowrap; background:color-mix(in srgb,currentColor 5%,transparent);
        border:1px solid color-mix(in srgb,currentColor 8%,transparent); color:inherit }
      span { color:color-mix(in srgb,currentColor 56%,transparent); overflow:hidden; text-overflow:ellipsis }
      span:last-child { flex:none }
      button:hover span { color:inherit }
      pre { font:12px/1.6 ui-monospace,monospace; padding:10px; max-height:40vh; margin:0 0 8px; overflow:auto;
        border-radius:6px; background:color-mix(in srgb,currentColor 5%,transparent) }
      pre, div { white-space:pre-wrap; overflow-wrap:anywhere; text-align:start }
    `);
    root.adoptedStyleSheets = [css];
    const button = document.createElement("button");
    button.type = "button";
    const label = document.createElement("span");
    const action = document.createElement("span");
    button.append(label, action);
    const pre = document.createElement("pre");
    const body = document.createElement("div");
    function expand(open) {
      pre.hidden = !open;
      action.textContent = open ? "收起 ▾" : "展开 ▸";
      button.setAttribute("aria-expanded", String(open));
    }
    button.onclick = event => {
      event.stopPropagation();
      expand(pre.hidden);
    };
    const slot = document.createElement("slot");
    root.append(button, pre, body, slot);
    function restore() {
      entry.raw = null;
      button.hidden = pre.hidden = body.hidden = true;
      slot.hidden = false;
    }
    function display([,xml,question]) {
      const scope = xml.match(/｜场域：([^｜\n]+)/)?.[1] ||
        xml.match(/^<spine_context\b[^>]*\bscope=["']([^"']+)/i)?.[1] || "general";
      label.textContent = "● Spine context · " + scope + " (" + Array.from(xml).length + "字)";
      pre.textContent = xml;
      body.textContent = question;
      slot.hidden = true;
      button.hidden = body.hidden = false;
      expand(false);
    }
    const observer = new MutationObserver(restore);
    const entry = {observer, restore, display};
    observer.observe(node, {subtree:true, childList:true, characterData:true});
    folds.set(node, entry);
    return entry;
  }

  Spine.bubble = (node, read, render) => {
    let entry = folds.get(node);
    if (entry?.raw) {
      if (!entry.observer.takeRecords().length) return entry.raw;
      entry.restore();
    }
    const raw = read();
    if (!render) return raw;
    const match = raw.match(opening);
    if (!match) return raw;
    entry ??= mount(node);
    entry.raw = raw;
    entry.display(match);
    return raw;
  };
})();
