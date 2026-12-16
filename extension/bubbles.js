"use strict";

(() => {
  // A closed root projects a visual copy. Framework-owned light DOM is never
  // moved or annotated. Only this isolated world can supply an archive entry.
  const folds = new WeakMap();
  const views = new WeakMap();
  const opening = /^\s*(<spine_context\b[^>]*>(?:[^\r\n]*|[\s\S]*?\n[ \t]*)<\/spine_context>)[ \t]*(?:\r?\n[ \t]*)+/i;

  function mount(node) {
    const root = node.attachShadow({mode:"closed"});
    const css = new CSSStyleSheet();
    css.replaceSync(`
      [hidden] { display:none !important }
      button { font:inherit; font-size:12px; line-height:1.55; width:fit-content;
        box-sizing:border-box; max-width:100%; display:flex; align-items:center; gap:7px; padding:4px 9px; margin:0;
        border-radius:7px; cursor:pointer; white-space:nowrap; background:color-mix(in srgb,currentColor 5%,transparent);
        border:1px solid color-mix(in srgb,currentColor 8%,transparent); color:inherit }
      span { color:color-mix(in srgb,currentColor 56%,transparent); overflow:hidden; text-overflow:ellipsis }
      span:last-child { flex:none }
      button:hover span { color:inherit }
      pre { font:12px/1.6 ui-monospace,monospace; padding:10px; max-height:40vh; margin:7px 0 0; overflow:auto;
        border-radius:6px; background:color-mix(in srgb,currentColor 5%,transparent) }
      div { margin-top:7px }
      pre, div { white-space:pre-wrap; overflow-wrap:anywhere; text-align:start }
    `);
    const host = new CSSStyleSheet();
    root.adoptedStyleSheets = [css, host];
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
      host.replaceSync("");
      button.hidden = pre.hidden = body.hidden = true;
      slot.hidden = false;
    }
    function hide() {
      // An empty slot still leaves a grid item and a row gap on Claude.
      host.replaceSync(":host { display:none !important }");
      slot.hidden = true;
    }
    function display(xml, question) {
      // Gemini clamps the unprojected prompt to four lines.
      host.replaceSync(":host(.query-text) { max-height:none !important }");
      slot.hidden = true;
      const scope = xml.match(/｜场域：([^｜\n]+)/)?.[1] ||
        xml.match(/^<spine_context\b[^>]*\bscope=["']([^"']+)/i)?.[1] || "general";
      label.textContent = "● Spine context · " + scope + " (" + Array.from(xml).length + "字)";
      pre.textContent = xml;
      body.textContent = question;
      button.hidden = false;
      body.hidden = !question;
      expand(false);
    }
    restore();
    const view = {hide, restore, display};
    views.set(node, view);
    return view;
  }

  Spine.bubble = (node, parts, read, render) => {
    const entry = folds.get(node);
    if (entry) {
      if (!entry.observer.takeRecords().length) return entry.raw;
      entry.restore();
    }
    const texts = parts.map(read);
    const raw = texts.filter(Boolean).join("\n\n");
    if (!render) return raw;
    const match = raw.match(opening);
    if (!match) return raw;

    // Only project through the block containing the closing tag. Later
    // paragraphs, code and attachments stay in the host's own layout.
    const [header,xml] = match;
    const xmlEnd = header.trimEnd().length;
    const prefix = [];
    let end = 0;
    for (const [i, part] of parts.entries()) {
      if (!texts[i]) continue;
      if (part.tagName === "PRE") return raw;
      end += (end ? 2 : 0) + texts[i].length;
      prefix.push(part);
      if (end >= xmlEnd) break;
    }
    const projected = prefix.map(part => views.get(part) || mount(part));
    for (const view of projected.slice(1)) view.hide();
    projected[0].display(xml, raw.slice(header.length, end));

    function restore() {
      observer.disconnect();
      folds.delete(node);
      for (const view of projected) view.restore();
    }
    const observer = new MutationObserver(restore);
    observer.observe(node, {subtree:true, childList:true, characterData:true});
    folds.set(node, {raw, observer, restore});
    return raw;
  };
})();
