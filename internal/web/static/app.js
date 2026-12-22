"use strict";

const $ = selector => document.querySelector(selector);
const clone = id => $(id).content.firstElementChild.cloneNode(true);
const names = {gemini: "Gemini", chatgpt: "ChatGPT", claude: "Claude", "*": "所有平台"};
const storageKey = "h8s.web.token";
let token = localStorage.getItem(storageKey);
const queueKey = "h8s.web.pending";
const savedQueue = sessionStorage.getItem(queueKey) || "";
// Existing tabs may still have the old space-separated list of IDs.
const pending = new Map(savedQueue.startsWith("[") ? JSON.parse(savedQueue) :
  savedQueue.split(" ").filter(Boolean).map(id => [id, "操作 " + id.slice(-6)]));
let selected, previewTimer, toastTimer;
let renderId = 0;
let stateId = 0;

async function request(path, method = "GET", data) {
  const headers = {Authorization: "Bearer " + token};
  if (data) headers["Content-Type"] = "application/json";
  const res = await fetch("/api/v1/" + path, {method, headers, body: JSON.stringify(data)});
  if (res.status === 401) throw new Error("配对令牌无效，请重新配对。");
  if (!res.ok) throw new Error((await res.text()).trim());
  return res.json();
}

function notice(message, error = false) {
  const toast = $("#toast");
  toast.textContent = message;
  toast.classList.toggle("error", error);
  toast.hidden = false;
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => { toast.hidden = true; }, error ? 5500 : 2400);
}

const report = error => notice(error.message, true);

function saveQueue() {
  sessionStorage.setItem(queueKey, JSON.stringify([...pending]));
}

function trackWrite(result, label) {
  if (result.unchanged) return notice("本机内容未变");
  pending.set(result.op_id, label);
  saveQueue();
  notice(label + "已在本机排队，等待账本确认");
}

function showReceipts({receipts, pending_outbox}) {
  const updates = [];
  let failed = false;
  for (const [id, status] of Object.entries(receipts)) {
    if (!pending.has(id) || (status !== "applied" && status !== "rejected")) continue;
    const label = pending.get(id);
    pending.delete(id);
    if (status === "applied") updates.push(label + "已确认");
    else {
      failed = true;
      updates.push("账本未接受" + label);
    }
  }
  const waiting = [...pending.values()].reverse().join("、");
  $("#queue").textContent = pending_outbox ?
    [`${pending_outbox} 项已在本机排队，等待账本确认`, waiting].filter(Boolean).join(" · ") : "";
  if (!updates.length) return;
  saveQueue();
  // Never replace a newer queued action with an earlier action's receipt.
  if (waiting) updates.unshift(waiting + "仍在本机排队");
  notice(updates.join("\n"), failed);
}

function domainOptions(select, domains, value) {
  select.replaceChildren(new Option("跟随路由", ""), ...domains.map(d => new Option(d, d)));
  select.value = domains.includes(value) ? value : "";
}

function preview(delay = 0) {
  clearTimeout(previewTimer);
  const id = ++renderId;
  $("#copyXML").disabled = true;
  previewTimer = setTimeout(async () => {
    const params = new URLSearchParams({
      scope: $("#scope").value.trim(),
      domain: $("#domain").value,
      mode: $("#mode").value,
    });
    try {
      const result = await request("open?" + params);
      if (id !== renderId) return;
      $("#xml").classList.remove("error");
      $("#xml").textContent = result.xml;
      $("#cost").textContent = `${result.characters} 字 · ≈ ${result.estimated_tokens} tokens · rev ${result.snapshot_rev}`;
      $("#view").textContent = [selected?.inject_mode === "off" && "注入已关闭", selected?.label || names[selected?.provider], result.scope, result.visible_domains.join(" + ")].filter(Boolean).join(" / ");
      $("#view").title = $("#view").textContent;
      $("#copyXML").disabled = false;
    } catch (error) {
      if (id !== renderId) return;
      $("#cost").textContent = "";
      $("#view").textContent = "无法渲染";
      $("#xml").classList.add("error");
      $("#xml").textContent = error.message;
    }
  }, delay);
}

function showAccount(a) {
  selected = a;
  $("#scope").value = a.scope || "workspace:general";
  $("#domain").value = a.domain || "";
  document.querySelectorAll(".account").forEach(row => row.classList.toggle("active", row.route === a));
  preview();
}

function renderRoutes({accounts, domains}) {
  const current = selected;
  const rows = accounts.map(a => {
    const row = clone("#route");
    row.route = a;
    row.dataset.provider = a.provider;
    row.querySelector(".provider").textContent = {gemini:"✦", chatgpt:"G", claude:"C", "*":"∗"}[a.provider];
    const title = a.label || (a.account_key === "*" ? "默认规则" : a.account_key);
    const detail = names[a.provider] + (a.discovered ? " · 跟随默认" : "");
    row.querySelector("strong").textContent = title;
    row.querySelector("small").textContent = detail;
    row.querySelector(".identity").title = names[a.provider] + " / " + a.account_key;
    const fields = [...row.querySelectorAll("[name]")];
    domainOptions(row.querySelector('[name="domain"]'), domains, a.domain);
    for (const field of fields) {
      field.value = a[field.name] || "";
      field.setAttribute("aria-label", title + " " + field.closest("label").querySelector("span").textContent);
    }
    row.querySelector(".preview").onclick = () => {
      showAccount(a);
      $("#lens").scrollIntoView({block: "nearest"});
    };
    row.onchange = async () => {
      const next = Object.fromEntries(fields.map(f => [f.name, f.value.trim()]));
      fields.forEach(f => f.disabled = true);
      try {
        const saved = await request("accounts", "PUT", {...a, ...next, discovered: false});
        Object.assign(a, next, saved, {discovered: false});
        row.querySelector("small").textContent = names[a.provider];
        $("#routeStatus").textContent = "已保存";
        if (selected === a) showAccount(a);
        if (a.provider === "*" || a.account_key === "*") await refresh();
      } catch (error) {
        fields.forEach(f => { f.value = a[f.name] || ""; });
        report(error);
      } finally {
        fields.forEach(f => f.disabled = false);
      }
    };
    return row;
  });
  $("#accounts").replaceChildren(...rows);
  const possible = accounts.find(a => a.provider === current?.provider && a.account_key === current.account_key);
  if (possible) showAccount(possible);
}

function renderProposals(list) {
  const proposals = $("#proposals");
  proposals.replaceChildren();
  if (!list.length) {
    const empty = document.createElement("p");
    empty.className = "empty";
    empty.textContent = "暂无待批提案";
    proposals.append(empty);
  }
  for (const p of list) {
    const article = clone("#proposal");
    article.querySelector(".meta").textContent = [p.domain, p.kind, p.target_key].filter(Boolean).join(" · ");
    article.querySelector("p").textContent = p.summary;
    article.querySelector("pre").textContent = JSON.stringify(JSON.parse(p.payload_json), null, 2) + "\n" + p.anchors.join("\n");
    const buttons = article.querySelectorAll("button");
    buttons.forEach(button => button.onclick = async () => {
      buttons.forEach(b => b.disabled = true);
      try {
        const result = await request("proposals/verdict", "POST", {
          target_id: p.id, verdict: button.value, expected_created_at: p.created_at,
        });
        const decision = button.value === "reject" ? "驳回" : "同意";
        trackWrite(result, `提案「${p.target_key || p.id}」的${decision}决定`);
        await refresh();
      } catch (error) {
        report(error);
        buttons.forEach(b => b.disabled = false);
      }
    });
    proposals.append(article);
  }
}

function renderCore({core, quotas}) {
  for (const name of ["self.md", "counterpart.md"]) {
    const id = name.split(".")[0];
    const existing = document.getElementById(id);
    // Keep unsaved edits and their base revision across unrelated refreshes.
    if (existing && existing.value !== existing.defaultValue) continue;
    const file = clone("#file");
    const area = file.querySelector("textarea");
    const save = file.querySelector("button");
    const counter = file.querySelector("output");
    const label = file.querySelector("label");
    const max = quotas[name];
    const base = core[name];
    label.textContent = name;
    label.htmlFor = area.id = id;
    area.defaultValue = base.content;
    area.placeholder = id === "self" ? "自我认知" : "协作理解";
    function count() {
      const n = [...area.value].length;
      const over = max > 0 && n > max;
      counter.textContent = max > 0 ? `${n} / ${max}` : `${n} 字`;
      counter.classList.toggle("error", over);
      save.disabled = area.readOnly || over || !area.value.trim() || area.value.trim() === base.content;
    }
    area.oninput = count;
    save.onclick = async () => {
      area.readOnly = true;
      save.disabled = true;
      try {
        const res = await request("core", "PUT", {
          target_file: name, content: area.value, expected_updated_at: base.updated_at,
        });
        base.content = area.value.trim();
        base.updated_at = res.updated_at;
        area.defaultValue = area.value = base.content;
        trackWrite(res, `心核 ${name} 修改`);
        await refresh();
      } catch (error) {
        report(error);
      } finally {
        area.readOnly = false;
        count();
      }
    };
    count();
    if (existing) existing.closest(".file").replaceWith(file);
    else $("#core").append(file);
  }
}

async function refresh() {
  const id = ++stateId;
  const params = new URLSearchParams();
  for (const op of pending.keys()) params.append("op_id", op);
  const state = await request(pending.size ? "state?" + params : "state");
  if (stateId !== id) return;
  $("#status").textContent = "已连接 · rev " + state.snapshot_rev;
  showReceipts(state);
  domainOptions($("#domain"), state.domains, $("#domain").value);
  renderRoutes(state);
  renderProposals(state.proposals);
  renderCore(state);
  preview();
}

async function pair() {
  if (token) {
    try {
      await refresh();
      localStorage.setItem(storageKey, token);
      $("#token").value = "";
      $("#pair").hidden = true;
      $("main").hidden = $("#actions").hidden = false;
      return;
    } catch (error) {
      $("#pairError").textContent = error.message;
    }
  }
  $("#pair").hidden = false;
  $("#token").focus();
}

$("#pair").onsubmit = event => {
  event.preventDefault();
  token = $("#token").value.trim();
  pair();
};
$("#unpair").onclick = () => {
  localStorage.removeItem(storageKey);
  sessionStorage.removeItem(queueKey);
  location.reload();
};
$("#refresh").onclick = () => refresh().catch(report);
$("#copyPair").onclick = () => navigator.clipboard.writeText(JSON.stringify({endpoint: location.origin, token}))
  .then(() => notice("地址和令牌已复制，可粘贴到扩展配对框")).catch(report);
$("#copyXML").onclick = () => navigator.clipboard.writeText($("#xml").textContent)
  .then(() => notice("已复制开局原文")).catch(report);
$("#copyBootstrap").onclick = () => navigator.clipboard.writeText($("#bootstrapPrompt").textContent)
  .then(() => notice("已复制引导提示")).catch(report);
for (const el of [$("#scope"), $("#domain"), $("#mode")]) {
  el.oninput = () => {
    if (el.id !== "mode") {
      selected = null;
      $(".account.active")?.classList.remove("active");
    }
    preview(el.id === "scope" ? 140 : 0);
  };
}
document.addEventListener("visibilitychange", () => {
  if (!document.hidden && !$("main").hidden) refresh().catch(report);
});
pair();
