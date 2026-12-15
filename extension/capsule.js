"use strict";

Spine.capsule = function capsule(actions) {
  const host = document.createElement("div");
  host.id = "h8s-capsule";
  const shadow = host.attachShadow({mode: "closed"});
  const css = new CSSStyleSheet();
  css.replaceSync(`
    :host { all: initial; position: fixed; z-index: 2147483646; display: block; width: max-content;
      color-scheme: dark; font: 12px/1.5 "Avenir Next","PingFang SC","Microsoft YaHei",sans-serif; color: #e6f4ec }
    :host([hidden]), [hidden] { display: none !important }
    * { box-sizing: border-box }
    button, input, select { font: inherit; color: inherit; border: 1px solid #3b4c47; background: #1c2725;
      border-radius: 6px; min-width: 0; padding: 6px 9px }
    button, select { cursor: pointer; white-space: nowrap }
    button:hover { border-color: #9cdbc0 }
    button:disabled { opacity: .48; cursor: default }
    :focus-visible { outline: 2px solid #9cdbc0; outline-offset: 1px }
    #chip { max-width: min(250px, 72vw); padding: 3px 11px; height: 26px; border-radius: 20px;
      color: #b0f3ce; background: #13231fef; border-color: #649c854d; overflow: hidden; text-overflow: ellipsis;
      box-shadow: 0 2px 12px #47796020; font-size: 11px; letter-spacing: .2px }
    #chip:hover { border-color: #649c85 }
    #menu { position: absolute; left: 0; bottom: 33px; width: min(316px, 94vw); max-height: min(425px, 80vh);
      overflow: auto; padding: 14px; background: #111819; border: 1px solid #35433e; border-radius: 13px;
      box-shadow: 0 12px 42px #05090738 }
    #menu.below { top: 33px; bottom: auto }
    header, footer, section { display: flex; align-items: center; gap: 7px }
    header, footer { justify-content: space-between }
    header { color: #adf0cc; font-weight: 600; overflow-wrap: anywhere }
    header button, footer button:last-child { background: transparent; padding: 4px; border: none; color: #b3c6be }
    section { margin: 11px 0 }
    input { flex: 1 }
    pre { font: 11px/1.65 Menlo,monospace; white-space: pre-wrap; overflow-wrap:anywhere; height: 110px;
      color: #b5c8bf; overflow: auto; padding: 9px; background: #0c1112; border-radius: 6px }
    output { color: #f2bf8e }
    footer button:first-child { background: #adf0cc; color: #11291e; font-weight: 600 }
  `);
  shadow.adoptedStyleSheets = [css];
  const add = (parent, tag, content = "") => {
    const node = document.createElement(tag);
    node.textContent = content;
    parent.append(node);
    return node;
  };
  const button = (parent, label, action) => {
    const node = add(parent, "button", label);
    node.type = "button";
    node.onclick = event => {
      if (event.isTrusted) action();
    };
    return node;
  };
  let editing = false;
  const chip = button(shadow, "Spine · … ▾", () => {
    menu.hidden = !menu.hidden;
    chip.setAttribute("aria-expanded", String(!menu.hidden));
    if (!menu.hidden) {
      editing = false;
      feedback.textContent = "";
      actions.preview();
    }
  });
  chip.id = "chip";
  const menu = add(shadow, "div");
  menu.oninput = menu.onchange = () => { editing = true; };
  menu.id = "menu";
  menu.hidden = true;
  const header = add(menu, "header");
  const account = add(header, "span");
  button(header, "自动识别", () => actions.alias(""));
  const naming = add(menu, "section");
  const alias = add(naming, "input");
  alias.placeholder = "输入或选择账号别名";
  alias.setAttribute("aria-label", "账号别名");
  alias.setAttribute("list", "aliases");
  const aliases = add(naming, "datalist");
  aliases.id = "aliases";
  button(naming, "切换", () => actions.alias(alias.value));
  const controls = add(menu, "section");
  const mode = add(controls, "select");
  mode.setAttribute("aria-label", "注入模式");
  for (const [value, label] of [["auto","自动"],["manual","手动"],["off","关闭"]]) {
    mode.add(new Option(label, value));
  }
  const scope = add(controls, "input");
  scope.placeholder = "workspace:general";
  scope.setAttribute("aria-label", "场域");
  const apply = button(controls, "应用", () => actions.change(mode.value, scope.value.trim()));
  const preview = add(menu, "pre");
  const footer = add(menu, "footer");
  const inject = button(footer, "注入到输入框", () => actions.inject());
  button(footer, "本地工作台 ↗", () => actions.inspect());
  const feedback = add(menu, "output");
  feedback.setAttribute("role", "status");

  function close() {
    menu.hidden = true;
    chip.setAttribute("aria-expanded", "false");
  }
  document.addEventListener("pointerdown", event => {
    if (!menu.hidden && event.target !== host) close();
  }, true);
  shadow.addEventListener("keydown", event => {
    event.stopPropagation();
    if (event.key === "Escape" && !event.isComposing) close();
  });

  function position(editor) {
    if (!editor) {
      host.hidden = true;
      return;
    }
    if (!host.isConnected) document.body.append(host);
    const anchor = editor.closest("form, fieldset, rich-textarea") || editor;
    const rect = anchor.getBoundingClientRect();
    const input = editor.getBoundingClientRect();
    const y = rect.height > innerHeight / 2 ? input.top : rect.top;
    host.hidden = y < 0 || y > innerHeight;
    host.style.left = Math.max(6, Math.min(input.left, innerWidth - 324)) + "px";
    const top = Math.max(4, y - 32);
    host.style.top = top + "px";
    const below = top < innerHeight / 2;
    menu.classList.toggle("below", below);
    menu.style.maxHeight = Math.max(100, (below ? innerHeight - top - 42 : top - 12)) + "px";
  }

  let label = "…";
  let timer;
  function show(value) {
    chip.textContent = "Spine · " + value + " ▾";
  }
  function status(message) {
    feedback.textContent = message;
    show(message);
    clearTimeout(timer);
    timer = setTimeout(() => show(label), 2500);
  }
  function render(data, offline = "离线", refresh = false) {
    const route = data?.route;
    label = !route ? offline : route.inject_mode === "off" ? "off" : route.scope || "general";
    show(label);
    apply.disabled = !route;
    inject.disabled = !route || route.inject_mode === "off";
    account.textContent = route ? (route.label || route.account_key) : offline;
    // A read started when the menu opened can finish after the first edit.
    if (!refresh || !editing) {
      editing = false;
      alias.value = data?.alias || "";
      aliases.replaceChildren(...(data?.aliases || []).map(name => new Option(name, name)));
      mode.value = route?.inject_mode || "off";
      scope.value = route?.scope || "";
    }
    preview.textContent = !route ? "请在扩展弹窗中检查配对与连接。" : route.inject_mode === "off" ? "此账号已关闭注入。" : "读取透镜…";
  }
  return {
    position, close, status, render,
    preview(xml) {
      preview.textContent = xml.length > 420 ? xml.slice(0, 420) + "…" : xml;
    },
  };
};
