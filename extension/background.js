"use strict";

if (typeof importScripts === "function") importScripts("shared.js");
const api = globalThis.browser || chrome;
const local = api.storage.local;
local.setAccessLevel?.({accessLevel: "TRUSTED_CONTEXTS"});

// The worker owns the token and all loopback I/O. Callers select an action,
// never a URL, method or set of HTTP headers.
async function bridge(pair, path, method = "GET", data, timeout = 2500) {
  if (!pair?.token) throw new Error("未配对");
  const headers = {Authorization: "Bearer " + pair.token};
  if (data) headers["Content-Type"] = "application/json";
  let res;
  try {
    res = await fetch(Spine.endpoint(pair.endpoint) + "/api/v1/" + path, {
      method, headers, body: JSON.stringify(data), signal: AbortSignal.timeout(timeout),
      cache: "no-store", credentials: "omit", redirect: "error",
    });
  } catch {
    throw new Error("离线");
  }
  if (res.status === 401) throw new Error("令牌无效");
  if (!res.ok) throw new Error((await res.text()).trim());
  return res.json();
}

async function popup(msg, pair) {
  switch (msg.type) {
    case "settings":
      return {endpoint: pair?.endpoint || Spine.defaultEndpoint, paired: !!pair?.token};
    case "pair": {
      const endpoint = Spine.endpoint(msg.endpoint);
      const token = msg.token.trim() || (pair?.endpoint === endpoint && pair.token);
      if (!token || /\s/.test(token)) throw new Error("请填写令牌");
      const next = {endpoint, token};
      const state = await bridge(next, "state");
      await local.set({pair: next});
      return state.snapshot_rev;
    }
    case "status":
      return (await bridge(pair, "state")).snapshot_rev;
    case "forget":
      await local.remove("pair");
      return;
    default:
      throw new Error("未知设置项");
  }
}

async function handle(msg, sender) {
  const {pair} = await local.get("pair");
  if (msg.type === "inspect") {
    await api.tabs.create({url: Spine.endpoint(pair?.endpoint || Spine.defaultEndpoint) + "/"});
    return;
  }
  if (sender.url === api.runtime.getURL("popup.html")) return popup(msg, pair);

  const url = new URL(sender.url);
  const provider = Spine.providers[url.hostname];
  if (!provider || url.protocol !== "https:" || sender.frameId !== 0) throw new Error("站点不可用");
  if (msg.type === "sync") {
    return bridge(pair, "webchats/sync", "POST", {...msg.chat, provider}, 15000);
  }
  if (msg.type === "open") {
    const params = new URLSearchParams({provider, account_key: msg.key});
    return bridge(pair, "open?" + params, "GET", undefined, 750);
  }

  const hint = msg.hint;
  const slot = "alias:" + hint.account_key;
  const list = "names:" + provider;
  const stored = await local.get([slot, list]);
  const aliases = stored[list] || [];
  let account = stored[slot] || hint;
  if (msg.type === "alias") {
    const label = msg.label.trim();
    if (label) {
      account = {account_key: provider + ":alias:" + await Spine.digest(label), label};
      if (!aliases.includes(label)) aliases.push(label);
      await local.set({[slot]: account, [list]: aliases});
    } else {
      await local.remove(slot);
      account = hint;
    }
  }
  // An unidentified profile is an alias slot only. Discovery (including
  // implicit discovery during chat sync) waits for an identity or an alias.
  if (account.account_key === provider + ":default") {
    return {route: null, aliases, alias: ""};
  }
  let route = await bridge(pair, "accounts", "PUT", {provider, ...account, discovered: true});
  if (msg.type === "change") {
    if (route.account_key !== msg.key) throw new Error("账号已切换，请重新打开");
    route = await bridge(pair, "accounts", "PUT", {
      ...route, discovered: false, inject_mode: msg.mode, scope: msg.scope,
    });
  }
  return {route, aliases, alias: account === hint ? "" : account.label};
}

api.runtime.onMessage.addListener((msg, sender, respond) => {
  handle(msg, sender).then(
    value => respond({value}),
    error => respond({error: error.message}),
  );
  return true;
});
