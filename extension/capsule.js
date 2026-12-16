"use strict";

(() => {
  const opaque = color => color !== "transparent" && !/(?:rgba\([^)]*,|\/)\s*0(?:\.0+)?%?\s*\)$/.test(color);

  Spine.shell = editor => {
    let shell, node = editor.parentElement;
    for (let depth = 1; node && depth <= 12; depth++, node = node.parentElement) {
      const rect = node.getBoundingClientRect();
      if (rect.height > innerHeight * .55 || rect.width > innerWidth * .92) break;
      if (rect.height >= 40 && rect.width >= 260 && opaque(getComputedStyle(node).backgroundColor)) shell = node;
    }
    return shell || editor.closest("fieldset, form") || editor;
  };

  function lightInk(color) {
    const [space, ...values] = color.slice(0, -1).split(/[(,\s/]+/);
    const channel = (v, scale) => parseFloat(v) / (v.endsWith("%") ? 100 : scale);
    if (space === "oklch" || space === "oklab") return channel(values[0], 1) > .6;
    if (space === "lch" || space === "lab") return channel(values[0], 100) > .6;
    // color() starts with a color space name (possibly containing digits).
    if (space === "color") values.shift();
    const [r,g,b] = values.slice(0, 3).map(v => channel(v, space === "color" ? 1 : 255));
    return .2126*r + .7152*g + .0722*b > 145/255;
  }

  Spine.tabTheme = (editor, shell) => {
    const frame = getComputedStyle(shell);
    const input = getComputedStyle(editor);
    const body = getComputedStyle(document.body);
    const ink = opaque(input.color) ? input.color : body.color;
    const dark = lightInk(ink);
    const bg = [frame.backgroundColor, body.backgroundColor, getComputedStyle(document.documentElement).backgroundColor]
      .find(opaque) || (dark ? "#242424" : "#fff");
    return {bg, ink, dark, font:input.fontFamily || body.fontFamily, radius:parseFloat(frame.borderTopLeftRadius) || 0};
  };
})();

Spine.capsule = function capsule(actions) {
  const host = document.createElement("div");
  host.id = "h8s-capsule";
  const shadow = host.attachShadow({mode:"closed"});
  const css = new CSSStyleSheet();
  css.replaceSync(`
    :host { all:initial; position:fixed; z-index:2147483646; display:block; width:max-content;
      color:var(--ink); font:12px/1.5 var(--font); color-scheme:var(--scheme);
      --line:color-mix(in srgb,var(--ink) 8%,transparent);
      --wash:color-mix(in srgb,var(--ink) 5%,transparent);
      --soft:color-mix(in srgb,var(--ink) 60%,transparent);
      --sub:color-mix(in srgb,var(--ink) 40%,transparent);
      opacity:0; pointer-events:none; visibility:hidden; transition:opacity .13s,visibility 0s .13s }
    :host(.active) { opacity:1; pointer-events:auto; visibility:visible; transition-delay:0s }
    :host([hidden]), [hidden] { display:none !important }
    * { box-sizing:border-box }
    button, input, select { font:inherit; color:inherit; background:transparent; min-width:0; border:0; padding:0 }
    button, select, summary { cursor:pointer; white-space:nowrap }
    button:disabled { opacity:.45; cursor:default }
    :focus-visible { outline:2px solid var(--soft); outline-offset:-2px }
    #tab { display:flex; align-items:center; background:var(--bg); border:1px solid var(--line); border-bottom:0;
      color:var(--soft); border-radius:8px 8px 0 0; height:22px; max-width:min(310px,95vw); font-size:11px }
    #chip { display:flex; align-items:center; gap:6px; height:100%; padding:0 9px; border-radius:7px 7px 0 0 }
    #chip::before { content:""; flex:none; height:5px; width:5px; border-radius:50%;
      background:color-mix(in srgb,var(--ink) 28%,transparent) }
    .armed #chip::before { background:color-mix(in srgb,var(--ink) 58%,#8fb3a1 42%) }
    .error #chip::before { background:#d49e61 }
    #chip strong { font-weight:500; color:color-mix(in srgb,var(--ink) 75%,transparent); overflow:hidden; text-overflow:ellipsis }
    #chip span, #skip { color:var(--sub); font-variant-numeric:tabular-nums }
    #skip { font-size:14px; padding:0 7px 0 4px; border-radius:0 7px 0 0 }
    button:not(:disabled):hover, summary:hover { background:var(--wash); color:var(--ink) }
    #menu { position:absolute; left:0; bottom:28px; width:min(316px,94vw); overflow:auto;
      background:var(--bg); border:1px solid var(--line); border-radius:13px;
      padding:15px; box-shadow:0 8px 28px #0002,0 1px 5px #0001 }
    #menu.below { top:28px; bottom:auto }
    header, footer, section { display:flex; align-items:center; gap:7px }
    header, footer { justify-content:space-between }
    header { font-size:13px; font-weight:600; overflow-wrap:anywhere }
    header button, footer button:last-child { color:var(--soft); font-size:12px; font-weight:400; padding:4px }
    section { margin:10px 0 }
    section > *, #toggle { padding:6px 9px; border:1px solid var(--line); border-radius:7px }
    input { flex:1; width:0 }
    input, select, #toggle { background:var(--wash) }
    #overview { padding:10px 0 5px; border-top:1px solid var(--line); color:var(--soft); overflow-wrap:anywhere }
    summary { color:var(--soft); width:fit-content; padding:3px 0 }
    details { margin-bottom:12px }
    pre { font:11px/1.6 ui-monospace,monospace; white-space:pre-wrap; overflow-wrap:anywhere; max-height:190px;
      overflow:auto; padding:10px; background:var(--wash); border-radius:7px }
    output { display:block; margin-top:6px; color:var(--soft) }
    output:empty { display:none }
    @media (prefers-reduced-motion: reduce) { :host {transition:none} }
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
  let editing = false, shell, editor, timer, hide;
  const tab = add(shadow, "div");
  tab.id = "tab";
  const chip = button(tab, "Spine", () => {
    if (!menu.hidden) return close();
    menu.hidden = false;
    chip.setAttribute("aria-expanded", "true");
    editing = false;
    actions.preview();
    visibility();
  });
  chip.id = "chip";
  const label = add(chip, "strong");
  const count = add(chip, "span");
  add(chip, "span", "▾");
  const skip = button(tab, "×", () => actions.toggle(false));
  skip.id = "skip";
  skip.setAttribute("aria-label", "本轮跳过");
  skip.hidden = true;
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
  for (const [value, name] of [["auto","自动"],["manual","手动"],["off","关闭"]]) {
    mode.add(new Option(name, value));
  }
  const scope = add(controls, "input");
  scope.placeholder = "workspace:general";
  scope.setAttribute("aria-label", "场域");
  const apply = button(controls, "应用", () => actions.change(mode.value, scope.value.trim()));
  const overview = add(menu, "div");
  overview.id = "overview";
  const details = add(menu, "details");
  details.id = "preview";
  add(details, "summary", "原文预览");
  const preview = add(details, "pre");
  const footer = add(menu, "footer");
  const toggle = button(footer, "", () => actions.toggle(skip.hidden));
  toggle.id = "toggle";
  button(footer, "本地工作台 ↗", () => actions.inspect());
  const feedback = add(menu, "output");
  feedback.setAttribute("role", "status");

  function visibility() {
    clearTimeout(hide);
    if (timer || !menu.hidden || host.matches(":hover,:focus-within") ||
        shell?.matches(":hover,:focus-within") || editor?.matches(":focus-within")) {
      host.classList.add("active");
    } else {
      hide = setTimeout(() => host.classList.remove("active"), 100);
    }
  }

  function close() {
    menu.hidden = true;
    details.open = false;
    chip.setAttribute("aria-expanded", "false");
    visibility();
  }
  document.addEventListener("pointerdown", event => {
    if (!menu.hidden && event.target !== host) close();
  }, true);
  shadow.addEventListener("keydown", event => {
    event.stopPropagation();
    if (event.key === "Escape" && !event.isComposing) close();
  });
  const events = ["focusin","focusout","pointerenter","pointerleave"];
  for (const type of events) host.addEventListener(type, visibility);

  function position() {
    if (!editor?.isConnected) return;
    const rect = shell.getBoundingClientRect();
    host.hidden = rect.top < 0 || rect.top > innerHeight;
    const {bg,ink,font,radius,dark} = Spine.tabTheme(editor, shell);
    host.style.setProperty("--bg", bg);
    host.style.setProperty("--ink", ink);
    host.style.setProperty("--font", font);
    host.style.setProperty("--scheme", dark ? "dark" : "light");
    const inset = Math.round(Math.min(18, Math.max(8, radius * .52))) + 4;
    host.style.left = Math.max(6, Math.min(rect.left + inset, innerWidth - 324)) + "px";
    const top = Math.max(4, Math.round(rect.top - 21));
    host.style.top = top + "px";
    const below = top < innerHeight / 2;
    menu.classList.toggle("below", below);
    menu.style.maxHeight = Math.max(100, below ? innerHeight - top - 40 : top - 12) + "px";
  }
  const resize = new ResizeObserver(position);
  function bind(found) {
    const next = found && Spine.shell(found);
    if (next !== shell || found !== editor) {
      resize.disconnect();
      for (const type of events) shell?.removeEventListener(type, visibility);
      editor = found;
      shell = next;
      if (!editor) {
        host.hidden = true;
        close();
        return;
      }
      for (const type of events) shell.addEventListener(type, visibility);
      resize.observe(shell);
      if (editor !== shell) resize.observe(editor);
      visibility();
    }
    if (editor && !host.isConnected) document.body.append(host);
    position();
  }

  let name, online;
  function status(message) {
    feedback.textContent = label.textContent = message;
    tab.classList.add("error");
    clearTimeout(timer);
    timer = setTimeout(() => {
      timer = null;
      label.textContent = name;
      feedback.textContent = "";
      tab.classList.toggle("error", !online);
      visibility();
    }, 2500);
    visibility();
  }
  function round(first, armed, mode) {
    tab.classList.toggle("armed", armed);
    skip.hidden = !armed;
    toggle.disabled = !first || !online || mode === "off";
    toggle.textContent = !first ? "仅归档" : mode === "off" ? "已关闭" :
      armed ? (mode === "auto" ? "本轮跳过" : "取消挂载") : "本轮挂载";
    toggle.setAttribute("aria-pressed", String(armed));
  }
  function render(data, offline = "离线", refresh = false) {
    const route = data?.route;
    online = !!route;
    name = !route ? offline : route.inject_mode === "off" ? "off" : route.scope || "general";
    if (!timer) label.textContent = name;
    tab.classList.toggle("error", !online || !!timer);
    apply.disabled = !route;
    account.textContent = route ? (route.label || route.account_key) : offline;
    if (!refresh || !editing) {
      editing = false;
      alias.value = data?.alias || "";
      aliases.replaceChildren(...(data?.aliases || []).map(name => new Option(name, name)));
      mode.value = route?.inject_mode || "off";
      scope.value = route?.scope || "";
    }
    if (!refresh || !route || route.inject_mode === "off") {
      preview.textContent = count.textContent = "";
      details.open = false;
      details.hidden = !route || route.inject_mode === "off";
      if (!route) {
        overview.textContent = offline === "等待账号" ?
          "请等待账号加载，也可展开侧栏或在上方设置账号别名。" : "请在扩展弹窗中检查配对与连接。";
      } else {
        overview.textContent = details.hidden ? "此账号已关闭注入。" : "读取透镜…";
      }
    }
  }
  function lens(result) {
    const labels = {trunk:"主干", threads:"挂念", redlines:"红线", soft_rules:"偏好", marks:"警惕",
      open_works:"交接", notes:"便签", proposals:"提案"};
    const items = Object.entries(labels).filter(([key]) => result.sections[key + "_included"] > 0).map(([,label]) => label);
    count.textContent = result.characters + "字";
    overview.textContent = [count.textContent, ...items].join(" · ");
    details.hidden = false;
    preview.textContent = result.xml;
  }
  return {bind, position, close, status, render, round, lens};
};
