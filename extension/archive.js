"use strict";

// Keep receipts in memory for the active view. Reopening a thread replays its
// visible history; the server merges by turn_key, including finalized edits.
Spine.archive = function archive(send, failed, delay = 1600) {
  let current = {};
  let timer;

  function reset() {
    clearTimeout(timer);
    current = {};
  }

  function observe(chat, streaming) {
    if (!chat) return reset();
    const key = JSON.stringify([chat.provider, chat.account_key, chat.conversation_id]);
    if (current.key !== key) {
      reset();
      current = {key, receipts: new Map()};
    }
    const session = current;
    if (streaming || !chat.messages.length) {
      clearTimeout(timer);
      session.pending = null;
      session.signature = null;
      return;
    }
    const signature = JSON.stringify(chat.messages);
    if (signature === session.signature) return;
    clearTimeout(timer);
    session.signature = signature;
    session.pending = chat;
    timer = setTimeout(flush, delay);
  }

  async function flush() {
    const session = current;
    const chat = session.pending;
    if (!chat || session.sending) return;
    clearTimeout(timer);
    session.pending = null;
    // Keep an unchanged neighbor beside a new local run so the bridge can
    // place it even when the viewport contains only part of the transcript.
    const newLocal = m => m && !m.global_seq && !session.receipts.has(m.turn_key);
    // A complete view can establish the order of previously disjoint fragments.
    const reordered = chat.messages.length >= session.receipts.size && chat.messages.some(m =>
      !m.global_seq && session.receipts.has(m.turn_key) && session.receipts.get(m.turn_key).seq !== m.seq);
    const messages = reordered ? chat.messages : chat.messages.filter((m, i, all) =>
      session.receipts.get(m.turn_key)?.signature !== JSON.stringify(m) || newLocal(all[i-1]) || newLocal(all[i+1]));
    if (!messages.length) return;
    session.sending = true;
    try {
      await send({...chat, messages, updated_at_ms: Date.now()});
      for (const m of messages) session.receipts.set(m.turn_key, {seq:m.seq, signature:JSON.stringify(m)});
    } catch (error) {
      if (session === current) {
        session.signature = null;
        failed(error);
      }
    } finally {
      session.sending = false;
      if (session === current && session.pending) {
        clearTimeout(timer);
        timer = setTimeout(flush, delay);
      }
    }
  }

  return {observe, flush, reset};
};
