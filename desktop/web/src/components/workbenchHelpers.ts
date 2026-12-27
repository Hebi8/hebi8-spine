import { resolveInheritedAccount, visibleDomainsForScope } from "../api.ts";
import type { Account, Message, Session, SpineView } from "../types.ts";

export function countRunes(text: string): number {
  return Array.from(text).length;
}

export function formatShortTime(ms?: number): string {
  if (!ms) return "";
  const d = new Date(ms);
  return d.toLocaleString("zh-CN", {
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    hour12: false,
  });
}

export function formatDateTime(ms: number): string {
  if (!ms) return "—";
  return new Date(ms).toLocaleString("zh-CN", { hour12: false });
}

export function accountRowKey(a: Pick<Account, "provider" | "account_key">): string {
  return `${a.provider}::${a.account_key}`;
}

export function formatAccountLabel(
  accountLabels: Map<string, string>,
  provider: string,
  accountKey: string,
): string {
  return (
    accountLabels.get(`${provider}:${accountKey}`) ||
    accountKey.replace(/^[^:]+:/, "").slice(0, 8)
  );
}

export function resolveRootSessionKey(
  s: Pick<Session, "is_spawned" | "parent_key" | "session_key">,
): string {
  return s.is_spawned && s.parent_key ? s.parent_key : s.session_key;
}

export function describeSessionProjection(
  s: Pick<Session, "is_spawned" | "compile_policy" | "projected_rev" | "rev">,
): string {
  if (s.is_spawned) return "子会话 (不直接投影 webchats)";
  if (s.compile_policy === "compile") {
    return s.projected_rev >= s.rev && s.projected_rev > 0
      ? "已投影至 h8s webchats"
      : "待投影编译";
  }
  return "archive_only (仅本地原片)";
}

export function filterVisibleMessages(
  messages: Message[],
  showApprovalEchoes: boolean,
): { visible: Message[]; approvalCount: number } {
  let approvalCount = 0;
  const visible: Message[] = [];
  for (const m of messages) {
    if (m.is_approval_echo) {
      approvalCount += 1;
      if (!showApprovalEchoes) continue;
    }
    visible.push(m);
  }
  return { visible, approvalCount };
}

export function computeCoreDraftState(params: {
  coreTarget: "self.md" | "counterpart.md";
  draft: string;
  loadedContent: string;
  loadedUpdatedAt: number;
  remoteUpdatedAt: number;
  quotas?: SpineView["quotas"];
}): {
  maxRunes: number;
  currentRunes: number;
  isDirty: boolean;
  hasRemoteUpdate: boolean;
} {
  const maxRunes =
    params.coreTarget === "self.md"
      ? params.quotas?.self_max_runes || 350
      : params.quotas?.counterpart_max_runes || 450;
  const currentRunes = countRunes(params.draft);
  const isDirty = params.draft !== params.loadedContent;
  const hasRemoteUpdate = isDirty && params.remoteUpdatedAt !== params.loadedUpdatedAt;
  return { maxRunes, currentRunes, isDirty, hasRemoteUpdate };
}

export function buildAccountPatch(
  orig: Account,
  current: Account,
  patch: Partial<Account>,
  accounts: Account[],
  domains: string[],
  scopeVisibility?: Record<string, string[]>,
): Account {
  const touchesRoute =
    patch.scope !== undefined ||
    patch.domain !== undefined ||
    patch.inject_mode !== undefined ||
    patch.compile_policy !== undefined;

  if (current.discovered && !touchesRoute) {
    return { ...current, ...patch, discovered: true, label_explicit: true };
  }

  let base = current;
  if (current.discovered && touchesRoute) {
    const inherited = resolveInheritedAccount(accounts, orig.provider, orig.account_key);
    base = {
      ...inherited,
      label: current.label ?? inherited.label,
      discovered: false,
    };
  }
  const next: Account = { ...base, ...patch, discovered: false };
  const allowed = visibleDomainsForScope(
    next.scope || "workspace:general",
    domains,
    scopeVisibility,
  );
  if (next.domain && !allowed.includes(next.domain)) {
    next.domain = "";
  }
  return next;
}

export function buildAccountSavePayload(orig: Account, cur: Account): Account {
  if (cur.discovered) {
    return {
      provider: orig.provider,
      account_key: orig.account_key,
      label: cur.label || "",
      discovered: true,
      label_explicit: true,
    };
  }
  return {
    ...cur,
    discovered: false,
    label_explicit: true,
  };
}

export type AccountRouteMode = "auto_h8c" | "auto_archive_h8c" | "local_only" | "legacy_manual";

export function detectAccountRouteMode(row: Account, inherited: Account | null): AccountRouteMode | null {
  if (row.discovered) return null;
  const compile = (row.compile_policy || inherited?.compile_policy) || "compile";
  const inject = (row.inject_mode || inherited?.inject_mode) || "manual";
  if (compile === "archive_only") {
    return inject === "auto" ? "auto_archive_h8c" : "local_only";
  }
  if (inject === "auto") return "auto_h8c";
  return "legacy_manual";
}
