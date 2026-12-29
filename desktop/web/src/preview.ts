import { visibleDomainsForScope } from "./apiHelpers.ts";
import type {
  Account, CompileResult, H8CMessage, H8CMessagesResponse, H8CNodeSummary, H8CSearchResponse,
  H8CSession, H8CSessionsResponse, H8CStatus, PairingInfo, PrismItem, PrismReport, RecallResult,
  SpineHooksInfo, SpineHooksRequest, SpineSettings, SpineView, StackInstallRequest,
  StackInstallResponse, StackStatusResponse, WebChatPluginActionRequest,
  WebChatPluginActionResponse, WebChatPluginStatus,
} from "./types.ts";

let previewOverride: boolean | null = null;

export function isPreviewMode(): boolean {
  if (previewOverride !== null) return previewOverride;
  if (typeof window === "undefined") return false;
  return new URLSearchParams(window.location.search).get("preview") === "1";
}

export function setPreviewModeForTest(enabled: boolean | null): void {
  previewOverride = enabled;
}

interface PreviewHookClient {
  name: "claude" | "codex" | "antigravity";
  enabled: boolean;
  h8c_skill: boolean;
}

interface PreviewStore {
  view: SpineView;
  accounts: Account[];
  settings: SpineSettings;
  hooks: PreviewHookClient[];
  nodes: H8CNodeSummary[];
  sessions: H8CSession[];
  messagesByKey: Record<string, H8CMessage[]>;
  stack: StackStatusResponse;
  webchat: WebChatPluginStatus;
}

const BASE_TS = 1798200000000;

function createInitialStore(): PreviewStore {
  const nodes: H8CNodeSummary[] = [
    { id: "a1b2c3d4e5f60001", name: "node-alpha", self: true, online: true, sessions: 2, version: "0.2.5" },
    { id: "a1b2c3d4e5f60002", name: "node-archive", archive: true, online: true, sessions: 1, version: "0.2.5" },
  ];
  const sessions: H8CSession[] = [
    {
      ref: "node-alpha/claude-code:sync-bus-01", node_id: "a1b2c3d4e5f60001", node: "node-alpha",
      online: true, key: "claude-code:sync-bus-01", agent: "claude-code",
      title: "Separate feed_epoch from local snapshot epoch", project: "repo:acme/sync-bus",
      project_path: "/Users/alice/code/sync-bus", branch: "master", model: "model-alpha",
      created_at: "2026-12-24T09:10:00Z", updated_at: "2026-12-24T09:42:00Z", messages: 3, tool_calls: 1,
    },
    {
      ref: "node-archive/webchat:gemini-notes-02", node_id: "a1b2c3d4e5f60002", node: "node-archive",
      online: true, archived: true, key: "webchat:gemini-notes-02", agent: "webchat",
      title: "Weekend reading notes on calm typography", project: "workspace:general", model: "model-beta",
      created_at: "2026-12-23T18:00:00Z", updated_at: "2026-12-23T18:20:00Z", messages: 2, tool_calls: 0,
    },
  ];
  const messagesByKey: Record<string, H8CMessage[]> = {
    "claude-code:sync-bus-01": [
      { id: 1, seq: 0, role: "user", text: "Isolate feed_epoch from local export epoch so restores never regress sync cursors.", time: BASE_TS - 900000 },
      {
        id: 2, seq: 1, role: "assistant",
        text: "Agreed. Keeping feed_epoch monotonic on restore prevents duplicate replay while preserving snapshot immutability.",
        time: BASE_TS - 840000,
        calls: [{ call: "c1", tool: "go_test", input: "go test ./internal/syncer/...", output: "PASS", error: false }],
      },
      { id: 3, seq: 2, role: "user", text: "Confirmed—lock that in as the sync-bus contract.", time: BASE_TS - 800000 },
    ],
    "webchat:gemini-notes-02": [
      { id: 1, seq: 0, role: "user", text: "Keep reading notes in the life domain so repository sessions stay clean.", time: BASE_TS - 5000000 },
      { id: 2, seq: 1, role: "assistant", text: "Noted. Domain visibility keeps repo:* scoped strictly to work.", time: BASE_TS - 4950000 },
    ],
  };

  const view: SpineView = {
    profile: "companion", domains: ["work", "life"], default_domain: "work",
    scope_visibility: { "repo:*": ["work"], "life:*": ["life"] },
    quotas: { root_max_runes: 200, self_max_runes: 350, counterpart_max_runes: 450 },
    has_snapshot: true, snapshot_rev: 42, pending_outbox: 0,
    pending_records: {}, pending_proposals: {}, pending_core: {},
    core: {
      "root.md": { name: "root.md", content: "Stay grounded in verifiable evidence, respect single-writer boundaries, and keep every tool shell continuous.", updated_at: BASE_TS - 86400000 * 30 },
      "self.md": { name: "self.md", content: "Prefer minimal architecture, explicit contracts, and deterministic tests over speculative compatibility layers.", updated_at: BASE_TS - 3600000 },
      "counterpart.md": { name: "counterpart.md", content: "Collaborating with alice on repo:acme/sync-bus and workspace:general; keep concise summaries and verify locally before pushing.", updated_at: BASE_TS - 7200000 },
    },
    slot_rules: [
      { slot_key: "rl:no-unapproved-push", domain: "work", category: "redline", scope_filter: "*", statement: "Never run git push, create release tags, or publish binaries without explicit approval.", authority_anchor: "cli://node-alpha@t1798100000000", decided_at: BASE_TS - 86400000, active: true, anchors: ["cli://node-alpha@t1798100000000"] },
      { slot_key: "int:clean-sandbox", domain: "work", category: "intentional", scope_filter: "repo:acme/*", statement: "Keep node-archive headless without browser runtimes for zero-dependency verification.", authority_anchor: "h8c://node-alpha/claude-code:sync-bus-01#id3", decided_at: BASE_TS - 43200000, active: true, anchors: ["h8c://node-alpha/claude-code:sync-bus-01#id3"] },
      { slot_key: "pref:calm-notes", domain: "life", category: "preference", scope_filter: "*", statement: "Keep personal reading notes isolated in the life domain.", authority_anchor: "h8c://node-archive/webchat:gemini-notes-02#id1", decided_at: BASE_TS - 21600000, active: true, anchors: ["h8c://node-archive/webchat:gemini-notes-02#id1"] },
    ],
    event_notes: [
      { id: "n_20261224_sync01", domain: "work", kind: "decision", status_tag: "decided", title: "Separate feed_epoch from local export epoch", decision: "Maintain feed_epoch independently from local snapshot epoch on repo:acme/sync-bus.", tech_why: "Restoring backups rotates feed_epoch without breaking edge snapshot monotonicity.", premise: "Unidirectional edge-to-hub sync on repo:acme/sync-bus.", occurred_at: BASE_TS - 800000 },
      { id: "n_20261223_life01", domain: "life", kind: "decision", status_tag: "decided", title: "Separate reading notes domain", decision: "Route weekend reading sessions to life domain and keep repo:* work-only.", premise: "Default workspace:general visibility config.", occurred_at: BASE_TS - 4950000 },
    ],
    open_works: [
      { work_key: "sync-bus-feed-epoch", domain: "work", actor: "alice", status: "active", summary: "Unit tests for feed_epoch rotation pass on node-alpha.", next_step: "Verify idempotent retry after simulated disconnect.", updated_at: BASE_TS - 600000, anchors: ["h8c://node-alpha/claude-code:sync-bus-01#id3"] },
    ],
    marks: [
      { trigger_key: "mech:sqlite-single-conn-lock", match_tokens: "sqlite,snapshot,mode=ro,busy_timeout", valence: -1, hit_count: 3, half_life_days: 30, lesson: "Hot-path readers must open immutable mode=ro handles rather than reusing the single writer.", last_hit_at: BASE_TS - 3600000, anchors: ["h8c://node-alpha/claude-code:sync-bus-01#id2"], effective_weight: 0.88 },
      { trigger_key: "tool:sync-bus-cursor-reset", match_tokens: "feed_epoch,restore,cursor", valence: -1, hit_count: 2, half_life_days: 30, lesson: "Always rotate feed_epoch instead of local export epoch after archive restore.", is_self_friction: true, last_hit_at: BASE_TS - 7200000, anchors: ["h8c://node-alpha/claude-code:sync-bus-01#id1"], effective_weight: 0.72 },
    ],
    threads: [
      { id: "th_preview_01", domain: "work", status: "open", curiosity: "Does Beat-2 recall stay under 2ms when snapshot_rev grows past 1,000 notes?", expectation: "Pure-Go substring scan remains under 5ms on typical ledgers.", falsify_if: "P95 latency exceeds 15ms at 5,000 notes.", heat: 0.75, opened_at: BASE_TS - 86400000, updated_at: BASE_TS - 3600000 },
    ],
    trunk_nodes: [
      { id: "tr_20261224_work", level: 0, kind: "daily", domain: "work", day_local: "2026-12-24", occurred_at: BASE_TS - 800000, covers_from: "2026-12-24", covers_to: "2026-12-24", summary_text: "Separated feed_epoch from local snapshot epoch in repo:acme/sync-bus and verified unit tests.", created_at: BASE_TS - 500000, anchors: ["note://n_20261224_sync01", "h8c://node-alpha/claude-code:sync-bus-01#id3"] },
      { id: "tr_20261223_life", level: 0, kind: "daily", domain: "life", day_local: "2026-12-23", occurred_at: BASE_TS - 4950000, covers_from: "2026-12-23", covers_to: "2026-12-23", summary_text: "Captured weekend typography reading notes in life domain while keeping code scopes work-only.", created_at: BASE_TS - 4800000, anchors: ["note://n_20261223_life01"] },
    ],
    proposals: [
      { id: "prop_preview_01", domain: "work", kind: "rule", reason: "Repeated cursor regressions during restore testing", target_key: "rl:rotate-feed-epoch-on-restore", summary: "Promote feed_epoch rotation on restore to a permanent repo:acme/sync-bus rule.", anchors: ["h8c://node-alpha/claude-code:sync-bus-01#id3"], status: "pending", created_at: BASE_TS - 300000 },
    ],
  };

  return {
    view,
    accounts: [
      { provider: "*", account_key: "*", scope: "workspace:general", inject_mode: "manual", compile_policy: "compile" },
      { provider: "gemini", account_key: "gemini:alice-work", label: "Alice Work", scope: "repo:acme/sync-bus", domain: "work", inject_mode: "auto", compile_policy: "compile" },
    ],
    settings: {
      profile: "companion", topology: "local", sync_url: "", domains: ["work", "life"], default_domain: "work",
      budgets: { companion_total: 2000, craft_total: 1350, worker_total: 550, redline_max: 250, section1_max: 850, section2_max: 850, section3_max: 300 },
      ignore_apps: [], scope_visibility: { "repo:*": ["work"], "life:*": ["life"] }, scope_visibility_configured: true,
    },
    hooks: [
      { name: "claude", enabled: true, h8c_skill: true },
      { name: "codex", enabled: true, h8c_skill: true },
      { name: "antigravity", enabled: false, h8c_skill: false },
    ],
    nodes, sessions, messagesByKey,
    stack: {
      os: "darwin", arch: "arm64", checked_at_ms: BASE_TS,
      components: {
        app: { name: "app", repo: "Hebi8/hebi8-spine", installed: true, path: "/Applications/Spine.app", current_version: "0.3.1", latest_version: "0.3.1", update_available: false, codesign: { signed: true, adhoc: false, authority: "Developer ID Application: Example Studio" } },
        h8s: { name: "h8s", repo: "Hebi8/hebi8-spine", installed: true, path: "/Users/alice/.local/bin/h8s", current_version: "0.3.1", latest_version: "0.3.1", update_available: false, initialized: true },
        h8c: { name: "h8c", repo: "Hebi8/hebi8XC", installed: true, path: "/Users/alice/.local/bin/h8c", current_version: "0.2.5", latest_version: "0.2.5", update_available: false, service_installed: true, service_running: true },
        webchat: { name: "webchat", repo: "Hebi8/h8c-webchat", installed: true, path: "/Users/alice/.local/bin/h8c-webchat", current_version: "0.1.0", latest_version: "0.1.0", update_available: false, service_installed: true, service_running: true },
      },
    },
    webchat: {
      installed: true, bin_path: "/Users/alice/.local/bin/h8c-webchat", endpoint: "http://127.0.0.1:17890",
      daemon_online: true, managed_extension_dir: "/Users/alice/.local/share/h8c-webchat/extension",
      safari_extension: {
        supported: true,
        appex_installed: true,
        appex_path: "/Users/alice/Applications/H8CWebChat.app/Contents/PlugIns/H8CWebChatExtension.appex",
        bundle_id: "io.github.hebi8.h8c-webchat.app.Extension",
        host_app_path: "/Users/alice/Applications/H8CWebChat.app",
        ephemeral_host: false,
        pluginkit_registered: true,
        registered_path: "/Users/alice/Applications/H8CWebChat.app/Contents/PlugIns/H8CWebChatExtension.appex",
        stale_safari_handle: false,
      },
      status: { extension_ws_clients: 1 },
    },
  };
}

let store: PreviewStore = createInitialStore();

export function resetPreviewStore(): void {
  store = createInitialStore();
}

function buildPrism(scope: string, mode: string, profile: string): PrismReport {
  const vis = visibleDomainsForScope(scope, store.view.domains, store.view.scope_visibility);
  const items: PrismItem[] = [];
  for (const r of store.view.slot_rules) {
    if (!r.active) continue;
    const ok = vis.includes(r.domain);
    items.push({ id: r.slot_key, kind: "rule", title: r.statement, domain: r.domain, status: !ok ? "domain_isolated" : r.category === "redline" ? "pinned_never_clipped" : "included" });
  }
  for (const n of store.view.event_notes) {
    if (!n.retracted) items.push({ id: n.id, kind: "note", title: n.title, domain: n.domain, status: vis.includes(n.domain) ? "included" : "domain_isolated" });
  }
  const sec1 = store.view.core["self.md"]?.content || "";
  const sec2 = items.filter((i) => i.status === "included" || i.status === "pinned_never_clipped").map((i) => `- ${i.title}`).join("\n");
  const sec3 = store.view.proposals.filter((p) => vis.includes(p.domain)).map((p) => `- ${p.summary}`).join("\n");
  const xml = `<spine_context profile="${profile}" mode="${mode}">\n${sec1}\n${sec2}\n${sec3}\n[scope] ${scope} | rev=${store.view.snapshot_rev}\n</spine_context>`;
  return {
    scope, profile, mode, visible_domains: vis,
    budgets: { companion_total: 2000, craft_total: 1350, worker_total: 550, redline_max: 250, section1_max: 850, section2_max: 850, section3_max: 300 },
    sections: [
      { id: "subject", label: "Subject Core", tags: ["core"], estimated_tokens: Math.ceil(sec1.length / 4), budget: 850, chars: sec1.length, content: sec1 },
      { id: "lens", label: "Rules & Lens", tags: ["rules", "notes"], estimated_tokens: Math.ceil(sec2.length / 4), budget: 850, chars: sec2.length, content: sec2 },
      { id: "proposals", label: "Proposals & Coordinates", tags: ["proposals"], estimated_tokens: Math.ceil(sec3.length / 4), budget: 300, chars: sec3.length, content: sec3 },
    ],
    items, xml, total_chars: xml.length,
  };
}

function parseBody(init?: RequestInit): Record<string, unknown> {
  if (!init?.body || typeof init.body !== "string") return {};
  try { return JSON.parse(init.body) as Record<string, unknown>; } catch { return {}; }
}

function applyPreviewRecord(action: string, fields: Record<string, string>): void {
  if (action === "proposal") {
    store.view.proposals = store.view.proposals.filter((p) => p.id !== fields.target_id);
  } else if (action === "handoff") {
    const idx = store.view.open_works.findIndex((w) => w.work_key === fields.work_key);
    const next = { work_key: fields.work_key || `work_${Date.now()}`, domain: fields.domain || "work", status: fields.status || "active", summary: fields.summary || "", next_step: fields.next_step, updated_at: Date.now() };
    if (idx >= 0) store.view.open_works[idx] = { ...store.view.open_works[idx], ...next };
    else store.view.open_works.unshift(next);
  } else if (action === "rule") {
    store.view.slot_rules.unshift({ slot_key: fields.slot_key || `rule_${Date.now()}`, domain: fields.domain || "work", category: fields.category || "preference", scope_filter: fields.scope_filter || "*", statement: fields.statement || "", decided_at: Date.now(), active: true });
  } else if (action === "retract") {
    const tid = fields.target_id || "";
    if (tid.startsWith("slot:")) {
      const key = tid.slice(5);
      for (const r of store.view.slot_rules) if (r.slot_key === key) r.active = false;
    } else {
      for (const n of store.view.event_notes) if (n.id === tid) { n.retracted = true; n.retracted_reason = fields.reason; }
    }
  } else if (action === "note") {
    store.view.event_notes.unshift({ id: `n_preview_${Date.now()}`, domain: fields.domain || "work", kind: fields.kind || "decision", status_tag: fields.status_tag || "decided", title: fields.title || "Preview note", decision: fields.decision, premise: fields.premise, occurred_at: Date.now() });
  }
  store.view.snapshot_rev += 1;
}

export async function handlePreviewRequest<T>(rawPath: string, init: RequestInit = {}): Promise<T> {
  const [route, query = ""] = rawPath.split("?", 2);
  const params = new URLSearchParams(query);
  const method = (init.method || "GET").toUpperCase();
  const body = parseBody(init);
  const clone = <V>(val: V): V => structuredClone(val);

  if (route === "auth/exchange" && method === "POST") return { session_token: "preview_sanitized_token" } as T;
  if (route === "pairing") return clone<PairingInfo>({ endpoint: "http://127.0.0.1:17880", token: "preview_sanitized_token" }) as T;
  if (route === "spine/view") return clone(store.view) as T;
  if (route === "spine/prism") {
    return clone(buildPrism(params.get("scope") || "workspace:general", params.get("mode") || "interactive", params.get("profile") || store.view.profile)) as T;
  }
  if (route === "spine/open") {
    const acct = store.accounts.find((a) => a.provider === (params.get("provider") || "*") && a.account_key === (params.get("account_key") || "*")) || store.accounts[0];
    const prism = buildPrism(acct?.scope || "workspace:general", "interactive", store.view.profile);
    return clone({ xml: prism.xml, characters: prism.xml.length, account: acct }) as T;
  }
  if (route === "spine/core" && method === "POST") {
    const target = String(body.target_file || "");
    if (target === "self.md" || target === "counterpart.md") {
      store.view.core[target] = { name: target, content: String(body.content || ""), updated_at: Date.now() };
      store.view.snapshot_rev += 1;
    }
    return { ok: true, output: "preview core updated" } as T;
  }
  if (route === "spine/record" && method === "POST") {
    const action = String(body.action || "");
    applyPreviewRecord(action, (body.fields || {}) as Record<string, string>);
    return { ok: true, action, snapshot_rev: store.view.snapshot_rev } as T;
  }
  if (route === "spine/recall") {
    const scope = params.get("scope") || "workspace:general";
    const domain = params.get("domain") || "";
    const q = (params.get("q") || "").toLowerCase();
    const vis = domain && domain !== "all" ? [domain] : visibleDomainsForScope(scope, store.view.domains, store.view.scope_visibility);
    const has = (s?: string) => !q || (s || "").toLowerCase().includes(q);
    return clone<RecallResult>({
      query: q, visible_domains: vis, snapshot_rev: store.view.snapshot_rev,
      rules: store.view.slot_rules.filter((r) => r.active && vis.includes(r.domain) && has(r.statement)),
      open_works: store.view.open_works.filter((w) => vis.includes(w.domain) && has(w.summary)),
      marks: store.view.marks.filter((m) => has(m.lesson) || has(m.trigger_key)),
      notes: store.view.event_notes.filter((n) => !n.retracted && vis.includes(n.domain) && (has(n.title) || has(n.decision))),
    }) as T;
  }
  if (route === "spine/sync" && method === "POST") {
    store.view.snapshot_rev += 1;
    return { ok: true, output: `preview sync ok (rev ${store.view.snapshot_rev})` } as T;
  }
  if (route === "spine/compile" && method === "POST") {
    store.view.snapshot_rev += 1;
    return clone<CompileResult>({ topology: String(store.settings.topology || "local"), output: `preview compile ok (rev ${store.view.snapshot_rev})` }) as T;
  }
  if (route === "spine/hooks") {
    if (method === "POST") {
      const req = body as SpineHooksRequest;
      const enable = req.action !== "disable";
      for (const c of store.hooks) if (!req.target || req.target === "all" || req.target === c.name) { c.enabled = enable; c.h8c_skill = enable; }
    }
    return clone<SpineHooksInfo>({ clients: store.hooks }) as T;
  }
  if (route === "spine/settings") {
    if (method === "PUT") store.settings = { ...store.settings, ...body };
    return clone(store.settings) as T;
  }
  if (route === "accounts") {
    if (method === "PUT") {
      const acct = body as unknown as Account;
      const idx = store.accounts.findIndex((a) => a.provider === acct.provider && a.account_key === acct.account_key);
      if (idx >= 0) store.accounts[idx] = acct; else store.accounts.push(acct);
      return clone(acct) as T;
    }
    if (method === "DELETE") {
      store.accounts = store.accounts.filter((a) => !(a.provider === (params.get("provider") || "") && a.account_key === (params.get("account_key") || "")));
      return { ok: true } as T;
    }
    return clone(store.accounts) as T;
  }
  if (route === "h8c/status" || route === "h8c/refresh") {
    return clone<H8CStatus>({ id: store.nodes[0].id, name: store.nodes[0].name, version: "0.2.5", online: true, sessions: store.sessions.length, nodes: store.nodes, peers: store.nodes.slice(1) }) as T;
  }
  if (route === "h8c/sessions") {
    const nf = params.get("node") || "";
    const filtered = nf ? store.sessions.filter((s) => s.node === nf || s.node_id === nf) : store.sessions;
    return clone<H8CSessionsResponse>({ nodes: store.nodes, sessions: filtered }) as T;
  }
  if (route === "h8c/messages") {
    const key = params.get("key") || "";
    const msgs = store.messagesByKey[key] || [];
    return clone<H8CMessagesResponse>({ node: store.nodes[0].name, key, rev: 1, messages: msgs, items: msgs, next: 0, more: false }) as T;
  }
  if (route === "h8c/search") {
    const q = (params.getAll("q").join(" ") || "").toLowerCase();
    const hits = store.sessions.flatMap((s) =>
      (store.messagesByKey[s.key] || []).filter((m) => !q || (m.text || "").toLowerCase().includes(q))
        .map((m) => ({ node: s.node, key: s.key, agent: s.agent, title: s.title, project: s.project, id: m.id, seq: m.seq, role: m.role, snippet: m.text, text: m.text, time: m.time })),
    );
    return clone<H8CSearchResponse>({ hits, results: hits, items: hits }) as T;
  }
  if (route === "h8c/forget" && method === "POST") {
    const key = String(body.key || "");
    store.sessions = store.sessions.filter((s) => s.key !== key);
    delete store.messagesByKey[key];
    return { ok: true, forgotten: key } as T;
  }
  if (route === "stack/status") return clone(store.stack) as T;
  if (route === "stack/install" && method === "POST") {
    const req = body as unknown as StackInstallRequest;
    const targets = req.target === "all" ? ["app", "h8s", "h8c"] : [req.target];
    const results = targets.map((t) => ({ target: t, changed: false, installed_version: store.stack.components[t]?.current_version || "0.3.1", service_started: req.action === "start_service", initialized: req.action === "init" }));
    return clone<StackInstallResponse>({ ok: true, target: req.target, results }) as T;
  }
  if (route === "webchat-plugin/status") return clone(store.webchat) as T;
  if (route === "webchat-plugin/action" && method === "POST") {
    const req = body as unknown as WebChatPluginActionRequest;
    if (req.action === "open_safari_prefs") {
      if (store.webchat.safari_extension?.appex_installed && !store.webchat.safari_extension.ephemeral_host) {
        store.webchat.safari_extension.pluginkit_registered = true;
        store.webchat.safari_extension.registered_path = store.webchat.safari_extension.appex_path;
      }
      return clone<WebChatPluginActionResponse>({
        ok: true,
        action: req.action,
        prefs_opened: Boolean(store.webchat.safari_extension?.appex_installed),
        safari_extension: store.webchat.safari_extension,
      }) as T;
    }
    return clone<WebChatPluginActionResponse>({ ok: true, action: req.action, delivered: req.action === "pull" ? 1 : 0, managed_extension_dir: store.webchat.managed_extension_dir }) as T;
  }
  return {} as T;
}
