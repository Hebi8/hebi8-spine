"use strict";

const $ = selector => document.querySelector(selector);
const token = $("#token");
const endpoint = $("#endpoint");
let generation = 0;

function status(text, online = false) {
  $("#state").textContent = text;
  $("#state").classList.toggle("online", online);
}

async function connect(save) {
  const id = ++generation;
  status("检测中");
  $("#save").disabled = true;
  try {
    if (!save) {
      const settings = await Spine.message("settings");
      endpoint.value = settings.endpoint;
      $("#forget").hidden = !settings.paired;
      if (!settings.paired) return status("未配对");
      token.placeholder = "已保存，留空沿用";
    }
    const rev = save
      ? await Spine.message("pair", {endpoint: endpoint.value, token: token.value})
      : await Spine.message("status");
    if (id !== generation) return;
    token.value = "";
    token.placeholder = "已保存，留空沿用";
    $("#forget").hidden = false;
    status("已连接 · rev " + rev, true);
  } catch (error) {
    if (id === generation) status(error.message);
  } finally {
    if (id === generation) $("#save").disabled = false;
  }
}

token.onpaste = event => {
  const text = event.clipboardData.getData("text").trim();
  if (!text.startsWith("{")) return;
  event.preventDefault();
  try {
    const pair = JSON.parse(text);
    endpoint.value = Spine.endpoint(pair.endpoint);
    token.value = pair.token;
  } catch {
    status("配对信息无效");
  }
};
$("form").onsubmit = event => {
  event.preventDefault();
  connect(true);
};
$("#inspect").onclick = () => Spine.message("inspect");
$("#forget").onclick = async () => {
  ++generation;
  await Spine.message("forget");
  location.reload();
};
connect(false);
