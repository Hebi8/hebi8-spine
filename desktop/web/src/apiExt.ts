import type {
  H8CMessagesResponse,
  H8CSearchResponse,
  H8CSessionsResponse,
  H8CStatus,
  PrismReport,
  SpineHooksInfo,
  SpineHooksRequest,
  SpineSettings,
  StackInstallRequest,
  StackInstallResponse,
  StackStatusResponse,
  WebChatPluginActionRequest,
  WebChatPluginActionResponse,
  WebChatPluginStatus,
} from "./typesExt";

type Requester = <T>(path: string, init?: RequestInit, auth?: boolean) => Promise<T>;

export function createApiExt(requestJSON: Requester) {
  return {
    getH8CStatus: () => requestJSON<H8CStatus>("h8c/status"),
    refreshH8C: () => requestJSON<H8CStatus>("h8c/refresh", { method: "POST" }),

    listH8CSessions: (params: {
      node?: string;
      agent?: string;
      project?: string;
      since?: number;
      text?: string[];
      limit?: number;
      after?: string;
    } = {}) => {
      const q = new URLSearchParams();
      if (params.node) q.set("node", params.node);
      if (params.agent) q.set("agent", params.agent);
      if (params.project) q.set("project", params.project);
      if (params.since) q.set("since", String(params.since));
      if (params.text) for (const t of params.text) q.append("text", t);
      if (params.limit) q.set("limit", String(params.limit));
      if (params.after) q.set("after", params.after);
      return requestJSON<H8CSessionsResponse>(`h8c/sessions?${q}`);
    },

    getH8CMessages: (params: {
      node?: string;
      key: string;
      after?: number;
      limit?: number;
      around?: number;
      before?: number;
      rev?: number;
    }) => {
      const q = new URLSearchParams();
      if (params.node) q.set("node", params.node);
      q.set("key", params.key);
      if (params.around != null) {
        q.set("around", String(params.around));
        if (params.before != null) q.set("before", String(params.before));
        if (params.after != null) q.set("after", String(params.after));
        if (params.rev != null) q.set("rev", String(params.rev));
      } else if (params.after != null) {
        q.set("after", String(params.after));
      }
      if (params.limit != null) q.set("limit", String(params.limit));
      return requestJSON<H8CMessagesResponse>(`h8c/messages?${q}`);
    },

    searchH8C: (params: {
      q?: string | string[];
      node?: string;
      agent?: string;
      project?: string;
      tool?: string;
      file?: string;
      op?: string;
      kind?: string;
      error?: boolean;
      failed?: boolean;
      since?: string;
      until?: string;
      limit?: number;
      by_session?: boolean;
    }) => {
      const qs = new URLSearchParams();
      if (Array.isArray(params.q)) for (const t of params.q) qs.append("q", t);
      else if (params.q) qs.append("q", params.q);
      if (params.node) qs.set("node", params.node);
      if (params.agent) qs.set("agent", params.agent);
      if (params.project) qs.set("project", params.project);
      if (params.tool) qs.set("tool", params.tool);
      if (params.file) qs.set("file", params.file);
      if (params.op) qs.set("op", params.op);
      if (params.kind) qs.set("kind", params.kind);
      if (params.error != null) qs.set("error", String(params.error));
      if (params.failed != null) qs.set("failed", String(params.failed));
      if (params.since) qs.set("since", params.since);
      if (params.until) qs.set("until", params.until);
      if (params.limit != null) qs.set("limit", String(params.limit));
      if (params.by_session != null) qs.set("by_session", String(params.by_session));
      return requestJSON<H8CSearchResponse>(`h8c/search?${qs}`);
    },

    forgetH8CSession: (payload: { node?: string; key: string }) =>
      requestJSON<Record<string, unknown>>("h8c/forget", {
        method: "POST",
        body: JSON.stringify(payload),
      }),

    getSpinePrism: (params: { scope?: string; profile?: string; mode?: string } = {}) => {
      const q = new URLSearchParams();
      if (params.scope) q.set("scope", params.scope);
      if (params.profile) q.set("profile", params.profile);
      if (params.mode) q.set("mode", params.mode);
      return requestJSON<PrismReport>(`spine/prism?${q}`);
    },

    getSpineHooks: () => requestJSON<SpineHooksInfo>("spine/hooks"),
    setSpineHooks: (payload: SpineHooksRequest) =>
      requestJSON<SpineHooksInfo>("spine/hooks", {
        method: "POST",
        body: JSON.stringify(payload),
      }),

    getSpineSettings: () => requestJSON<SpineSettings>("spine/settings"),
    saveSpineSettings: (payload: SpineSettings) =>
      requestJSON<SpineSettings>("spine/settings", {
        method: "PUT",
        body: JSON.stringify(payload),
      }),

    getStackStatus: (opts: { check?: boolean; force?: boolean } = {}) => {
      const q = new URLSearchParams();
      if (opts.check) q.set("check", "1");
      if (opts.force) q.set("force", "1");
      const qs = q.toString();
      return requestJSON<StackStatusResponse>(qs ? `stack/status?${qs}` : "stack/status");
    },
    installStackComponent: (payload: StackInstallRequest) =>
      requestJSON<StackInstallResponse>("stack/install", {
        method: "POST",
        body: JSON.stringify(payload),
      }),

    getWebChatPluginStatus: () => requestJSON<WebChatPluginStatus>("webchat-plugin/status"),
    runWebChatPluginAction: (payload: WebChatPluginActionRequest) =>
      requestJSON<WebChatPluginActionResponse>("webchat-plugin/action", {
        method: "POST",
        body: JSON.stringify(payload),
      }),
  };
}
