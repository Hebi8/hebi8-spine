"use strict";

globalThis.Spine = (() => {
  const providers = {
    "gemini.google.com": "gemini",
    "chatgpt.com": "chatgpt",
    "claude.ai": "claude",
  };
  const defaultEndpoint = "http://127.0.0.1:17880";

  function endpoint(value) {
    const match = /^http:\/\/127\.0\.0\.1:([1-9]\d{0,4})\/?$/.exec(value.trim());
    if (!match || +match[1] > 65535) throw new Error("地址必须是 http://127.0.0.1 加端口号");
    return "http://127.0.0.1:" + match[1];
  }

  async function digest(text) {
    const bytes = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(text));
    return Array.from(new Uint8Array(bytes).slice(0, 16), n => n.toString(16).padStart(2, "0")).join("");
  }

  async function message(type, data = {}) {
    const api = globalThis.browser || chrome;
    const result = await api.runtime.sendMessage({type, ...data});
    if (!result) throw new Error("extension background did not respond");
    if (result.error) throw new Error(result.error);
    return result.value;
  }

  return {providers, defaultEndpoint, endpoint, digest, message};
})();
