import type { Account, SessionTreeNode } from "./types.ts";

export function extractBootstrapNonce(hash: string): string {
  const m = /^#bootstrap=([^&]+)/.exec(hash || "");
  return m ? decodeURIComponent(m[1]) : "";
}

export function splitSpineOpening(text: string): { xml: string; scope: string; rest: string } | null {
  const m = /^\s*(<spine_context\b[^>]*>[\s\S]*?<\/spine_context>)[ \t]*(?:\r?\n[ \t]*)*([\s\S]*)$/i.exec(
    text || "",
  );
  if (!m) return null;
  const xml = m[1];
  const scope =
    xml.match(/｜场域：([^｜\n]+)/)?.[1]?.trim() ||
    xml.match(/^<spine_context\b[^>]*\bscope=["']([^"']+)/i)?.[1]?.trim() ||
    "workspace:general";
  return { xml, scope, rest: m[2] || "" };
}

export function flattenSessionTree(root: SessionTreeNode): Array<{ node: SessionTreeNode; depth: number }> {
  const out: Array<{ node: SessionTreeNode; depth: number }> = [];
  const walk = (n: SessionTreeNode, depth: number) => {
    out.push({ node: n, depth });
    for (const child of n.children || []) {
      walk(child, depth + 1);
    }
  };
  walk(root, 0);
  return out;
}

export function parsePastedTokenInput(raw: string): string {
  const trimmed = raw.trim();
  if (trimmed.startsWith("{")) {
    try {
      const parsed = JSON.parse(trimmed);
      if (typeof parsed?.token === "string") return parsed.token.trim();
    } catch {
      return trimmed;
    }
  }
  return trimmed;
}

export function visibleDomainsForScope(
  scopeRaw: string,
  domains: string[],
  scopeVisibility?: Record<string, string[]>,
): string[] {
  const scope = (scopeRaw || "").trim() || "workspace:general";
  if (!scopeVisibility) return domains;
  if (Array.isArray(scopeVisibility[scope]) && scopeVisibility[scope].length > 0) {
    return scopeVisibility[scope];
  }
  let bestLen = -1;
  let bestPat = "";
  for (const pat of Object.keys(scopeVisibility)) {
    if (!pat.endsWith("*")) continue;
    const prefix = pat.slice(0, -1);
    if (pat === "*" || scope.startsWith(prefix)) {
      if (prefix.length > bestLen || (prefix.length === bestLen && pat < bestPat)) {
        bestLen = prefix.length;
        bestPat = pat;
      }
    }
  }
  if (bestLen >= 0 && Array.isArray(scopeVisibility[bestPat])) {
    return scopeVisibility[bestPat];
  }
  return domains;
}

export function resolveInheritedAccount(
  accounts: Account[],
  provider: string,
  accountKey: string,
): Account {
  let best = -1;
  let route: Account = {
    provider,
    account_key: accountKey,
    scope: "workspace:general",
    domain: "",
    inject_mode: "manual",
    compile_policy: "compile",
  };
  let label = "";
  for (const a of accounts) {
    if (
      (a.provider !== provider && a.provider !== "*") ||
      (a.account_key !== accountKey && a.account_key !== "*")
    ) {
      continue;
    }
    let score = 0;
    if (a.provider === provider) score += 2;
    if (a.account_key === accountKey) score += 1;
    if (score === 3 && a.label) label = a.label;
    if (!a.discovered && score > best) {
      best = score;
      route = { ...a };
    }
  }
  return {
    provider,
    account_key: accountKey,
    label,
    scope: (route.scope || "").trim() || "workspace:general",
    domain: (route.domain || "").trim(),
    inject_mode: route.inject_mode || "manual",
    compile_policy: route.compile_policy || "compile",
    discovered: best < 3 && provider !== "*" && accountKey !== "*",
  };
}
