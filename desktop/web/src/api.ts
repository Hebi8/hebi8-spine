import {
  extractBootstrapNonce, flattenSessionTree, parsePastedTokenInput,
  resolveInheritedAccount, splitSpineOpening, visibleDomainsForScope,
} from "./apiHelpers.ts";
import { createApiExt } from "./apiExt.ts";
import { handlePreviewRequest, isPreviewMode } from "./preview.ts";
import type {
  Account, CompileResult, PairingInfo, RecallResult, SpineView,
} from "./types.ts";

export {
  extractBootstrapNonce, flattenSessionTree, isPreviewMode, parsePastedTokenInput,
  resolveInheritedAccount, splitSpineOpening, visibleDomainsForScope,
};

const SESSION_TOKEN_KEY = "spine_desktop_session_token";

export class UnauthorizedError extends Error {
  constructor(message = "登录已过期，请重新验证") {
    super(message);
    this.name = "UnauthorizedError";
  }
}

export class ConflictError extends Error {
  constructor(message = "版本冲突，请刷新后重试") {
    super(message);
    this.name = "ConflictError";
  }
}

export function getStoredToken(): string {
  try {
    return localStorage.getItem(SESSION_TOKEN_KEY) || "";
  } catch {
    return "";
  }
}

export function setStoredToken(token: string) {
  if (isPreviewMode()) return;
  try {
    if (token) localStorage.setItem(SESSION_TOKEN_KEY, token);
    else localStorage.removeItem(SESSION_TOKEN_KEY);
  } catch {
    // ignore storage errors
  }
}

export async function requestJSON<T>(
  path: string,
  init: RequestInit = {},
  auth = true,
): Promise<T> {
  if (isPreviewMode()) return handlePreviewRequest<T>(path, init);
  const headers = new Headers(init.headers || {});
  if (auth) {
    const tok = getStoredToken();
    if (!tok) throw new UnauthorizedError();
    headers.set("Authorization", `Bearer ${tok}`);
  }
  if (init.body && !headers.has("Content-Type")) {
    headers.set("Content-Type", "application/json");
  }
  const res = await fetch(`/api/v1/${path}`, { ...init, headers, cache: "no-store" });
  if (res.status === 401) {
    if (auth) setStoredToken("");
    throw new UnauthorizedError();
  }
  const payload = await res.json().catch(() => ({}));
  if (res.status === 409) {
    throw new ConflictError(payload?.error || "磁盘内容已更新，请重新载入后再保存");
  }
  if (!res.ok) {
    throw new Error(payload?.error || `请求失败 (${res.status})`);
  }
  return payload as T;
}

export async function consumeUrlBootstrapIfPresent(): Promise<boolean> {
  if (isPreviewMode()) return true;
  const nonce = extractBootstrapNonce(window.location.hash);
  if (!nonce) return Boolean(getStoredToken());
  window.history.replaceState(null, "", window.location.pathname + window.location.search);
  const res = await requestJSON<{ session_token: string }>(
    "auth/exchange",
    { method: "POST", body: JSON.stringify({ nonce }) },
    false,
  );
  setStoredToken(res.session_token);
  return true;
}

export async function loginWithPairingToken(rawInput: string): Promise<void> {
  const token = parsePastedTokenInput(rawInput);
  if (!token) throw new Error("请输入配对令牌");
  if (isPreviewMode()) return;
  const res = await requestJSON<{ session_token: string }>(
    "auth/exchange",
    { method: "POST", body: JSON.stringify({ token }) },
    false,
  );
  setStoredToken(res.session_token);
}

export async function logoutSession(): Promise<void> {
  if (isPreviewMode()) return;
  await requestJSON("auth/logout", { method: "POST" });
  setStoredToken("");
}

export const api = {
  getPairing: () => requestJSON<PairingInfo>("pairing"),
  getSpineView: () => requestJSON<SpineView>("spine/view"),
  previewOpening: (provider: string, accountKey: string) => {
    const q = new URLSearchParams({ provider, account_key: accountKey, preview: "1" });
    return requestJSON<{ xml: string; characters: number; account: Account }>(`spine/open?${q}`);
  },
  editCore: (target_file: "self.md" | "counterpart.md", content: string, expected_updated_at: number) =>
    requestJSON<{ ok: boolean; output: string }>("spine/core", {
      method: "POST",
      body: JSON.stringify({ target_file, content, expected_updated_at }),
    }),
  recordSpine: (action: string, fields: Record<string, string>) =>
    requestJSON<Record<string, unknown>>("spine/record", {
      method: "POST",
      body: JSON.stringify({ action, fields }),
    }),
  recallSpine: (q: string, scope: string, domain: string) => {
    const params = new URLSearchParams();
    if (q) params.set("q", q);
    if (scope) params.set("scope", scope);
    if (domain) params.set("domain", domain);
    return requestJSON<RecallResult>(`spine/recall?${params}`);
  },
  syncSpine: () => requestJSON<{ ok: boolean; output: string }>("spine/sync", { method: "POST" }),
  compileSpine: (opts: { stage0_only?: boolean; dry_run?: boolean; ignore_quiet_window?: boolean }) =>
    requestJSON<CompileResult>("spine/compile", { method: "POST", body: JSON.stringify(opts) }),

  listAccounts: () => requestJSON<Account[]>("accounts"),
  saveAccount: (acct: Account) =>
    requestJSON<Account>("accounts", { method: "PUT", body: JSON.stringify(acct) }),
  deleteAccount: (provider: string, accountKey: string) => {
    const q = new URLSearchParams({ provider, account_key: accountKey });
    return requestJSON<{ ok: boolean }>(`accounts?${q}`, { method: "DELETE" });
  },

  ...createApiExt(requestJSON),
};

export function connectLiveSocket(
  onInvalidate: (topic: string) => void,
  onUnauthorized?: () => void,
): () => void {
  if (isPreviewMode()) return () => {};
  let closed = false;
  let ws: WebSocket | null = null;
  let hbTimer: number | null = null;
  let retryTimer: number | null = null;

  const cleanup = () => {
    if (hbTimer != null) {
      window.clearInterval(hbTimer);
      hbTimer = null;
    }
    if (ws) {
      try {
        ws.close();
      } catch {
        // ignore
      }
      ws = null;
    }
  };

  const connect = () => {
    if (closed) return;
    const token = getStoredToken();
    if (!token) return;
    const proto = window.location.protocol === "https:" ? "wss:" : "ws:";
    const socket = new WebSocket(`${proto}//${window.location.host}/api/v1/ws`);
    ws = socket;

    socket.onopen = () => {
      socket.send(JSON.stringify({ type: "auth", token, client: "workbench" }));
    };
    socket.onmessage = (ev) => {
      try {
        const frame = JSON.parse(ev.data);
        if (frame?.type === "ready") {
          hbTimer = window.setInterval(() => {
            if (socket.readyState === WebSocket.OPEN) {
              socket.send(JSON.stringify({ type: "heartbeat" }));
            }
          }, 25000);
        } else if (frame?.type === "invalidate" && typeof frame.topic === "string") {
          onInvalidate(frame.topic);
        }
      } catch {
        // ignore malformed frames
      }
    };
    socket.onclose = (ev) => {
      cleanup();
      if (ev.code === 1008) {
        closed = true;
        setStoredToken("");
        onUnauthorized?.();
        return;
      }
      if (!closed) {
        retryTimer = window.setTimeout(connect, 2500);
      }
    };
  };

  connect();
  return () => {
    closed = true;
    if (retryTimer != null) window.clearTimeout(retryTimer);
    cleanup();
  };
}
