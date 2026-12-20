"use strict";

// Run synchronously inside a view already bound by the caller. Never infer a
// task from a title, an array index or a nearby button. Revisions and absolute
// order come from the fixture, not from Gemini's wall clock or viewport order.
function captureVisible(root, binding, current) {
  const {account_key, conversation_id, task, response, version, order} = binding;
  if (!account_key || !conversation_id || !task || !response ||
      current.account_key !== account_key || current.conversation_id !== conversation_id ||
      current.task !== task || root.dataset.messageId !== response || !root.isConnected) return [];
  const visible = el => !el.closest('[hidden],[aria-hidden=true],model-thoughts,thought-chip') &&
    el.checkVisibility({visibilityProperty: true, opacityProperty: true}) && el.getClientRects().length;
  if (!visible(root)) return [];
  const events = [];
  const observed_ms = Date.now();
  function add(id, kind, text) {
    events.push({account_key, conversation_id, task: kind === "assistant" ? "" : task,
      id, version, order, kind, text, origin:"web", observed_ms});
  }

  // Pending is a snapshot, never proof that a later disappearance meant yes.
  // Limit both button searches to a single card, never the entire document.
  const cards = root.querySelectorAll('remy-confirmation-card-v2, gem-banner.remy-confirmation-card-v2, [data-card-id]');
  let pending = false;
  for (const card of cards) {
    if (!visible(card) || card.parentElement.closest('remy-confirmation-card-v2,[data-card-id]')) continue;
    const buttons = [...card.querySelectorAll('button:enabled:not([aria-disabled=true])')].filter(visible);
    const react = buttons.some(b => b.dataset.testid === "confirmation-primary-button-0") &&
      buttons.some(b => b.dataset.testid?.startsWith("confirmation-secondary-button-"));
    const classic = card.matches('remy-confirmation-card-v2, gem-banner.remy-confirmation-card-v2');
    if (!react && !(classic && buttons.length >= 2)) continue;
    pending = true;
    const key = card.dataset.cardId || card.id;
    if (key) add(response + ":permission:" + key, "permission", "等待用户确认");
    else add(response + ":gap:permission", "gap", "有待确认卡，缺少可靠卡片标识");
  }
  for (const card of root.querySelectorAll("tool-call-card")) {
    if (!visible(card)) continue;
    const key = card.dataset.callId || card.id;
    if (key) add(response + ":tool:" + key, "tool", "已显示工具调用卡");
    else add(response + ":gap:tool", "gap", "工具调用缺少可靠标识");
  }
  // Body-only read. Do not copy tool payloads, form values or hidden text.
  const parts = [...root.querySelectorAll("message-content")].filter(visible);
  if (!current.streaming && !pending && parts.length) {
    const text = parts.filter(p => !p.closest("tool-call-card,remy-confirmation-card-v2,[data-card-id]") &&
      !p.querySelector("model-thoughts,thought-chip,tool-call-card,remy-confirmation-card-v2,[data-card-id],input,textarea"))
      .map(p => p.innerText.trim()).filter(Boolean).join("\n\n");
    if (text) add("assistant:" + response, "assistant", text);
  }
  return events;
}

// Single-turn native probe only. Match within the answer region of a known
// prompt; its sidebar title and the prompt itself can both echo the marker.
// Return counts only. No UI actions, transcript storage or hidden sections.
function probeEvidence(tree, prompt, marker, liveLabels) {
  const pane = tree.split("分离器").pop().split("工具栏")[0];
  const turns = pane.split("ID: userMessage.expandButton");
  if (turns.length !== 2 || !turns[1].includes(prompt)) return null;
  const answer = turns[1].split(prompt).pop();
  const end = answer.indexOf("ID: thumb-up-unselected");
  if (end < 0 || pane.includes("ID: stop_button")) return null;
  const body = answer.slice(0, end);
  return {
    stepsSeen:liveLabels.length,
    stepsRetained:liveLabels.filter(label => body.includes(label)).length,
    markerInReply:body.split("\n").includes(marker),
  };
}

if (typeof module !== "undefined") module.exports = {probeEvidence};
