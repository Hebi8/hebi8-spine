export type SourceKind =
  | "claude"
  | "codex"
  | "antigravity"
  | "hermes"
  | "gemini"
  | "chatgpt"
  | "claude-web"
  | "staging"
  | "unknown";

export type DeviceKind = "mini" | "macbook" | "server" | "node";

export interface ParsedAnchor {
  source: SourceKind;
  scheme: "h8c" | "cli" | "legacy" | "webchat" | "raw";
  node?: string;
  key?: string;
  rev?: number;
  messageId?: number;
  raw: string;
}

export function normalizeSourceToken(token: string): SourceKind {
  const s = (token || "").trim().toLowerCase();
  if (!s) return "unknown";
  if (s === "staging" || s === "pending_triage" || s === "buffer") return "staging";
  if (s === "gemini" || s === "webchat:gemini" || s === "gemini-web" || s === "web-gemini") return "gemini";
  if (s === "chatgpt" || s === "openai" || s === "webchat:chatgpt" || s === "web-chatgpt") return "chatgpt";
  if (s === "claude-web" || s === "claude_web" || s === "webchat:claude" || s === "web-claude") return "claude-web";
  if (s === "claude" || s === "claude-code" || s === "claude_code" || s === "claudecode") return "claude";
  if (s === "codex") return "codex";
  if (s === "antigravity" || s === "agy" || s === "anti-gravity") return "antigravity";
  if (s === "hermes") return "hermes";
  return "unknown";
}

export function parseAnchorSource(rawRefOrAgent: string): ParsedAnchor {
  const raw = (rawRefOrAgent || "").trim();
  if (!raw) return { source: "unknown", scheme: "raw", raw };

  const lower = raw.toLowerCase();

  // h8c://<node>/<key>[@r<rev>|@t<ms>][#id<N>]
  if (lower.startsWith("h8c://")) {
    const withoutScheme = raw.slice("h8c://".length);
    const [pathPart, hashPart] = withoutScheme.split("#");
    const slash = pathPart.indexOf("/");
    const node = slash >= 0 ? pathPart.slice(0, slash) : pathPart;
    const rawKey = slash >= 0 ? pathPart.slice(slash + 1) : "";
    let rev: number | undefined;
    const revMatch = /@r(\d+)(?=@|$)/i.exec(rawKey);
    if (revMatch) rev = Number(revMatch[1]);
    const key = rawKey.replace(/@[rt]\d+/gi, "");
    let messageId: number | undefined;
    if (hashPart) {
      const m = /(?:^id)?(\d+)/i.exec(hashPart);
      if (m) messageId = Number(m[1]);
    }
    const keyLower = key.toLowerCase();
    let source: SourceKind = "unknown";
    if (keyLower.startsWith("webchat:gemini")) source = "gemini";
    else if (keyLower.startsWith("webchat:chatgpt")) source = "chatgpt";
    else if (keyLower.startsWith("webchat:claude")) source = "claude-web";
    else if (keyLower.startsWith("claude")) source = "claude";
    else if (keyLower.startsWith("codex")) source = "codex";
    else if (keyLower.startsWith("antigravity") || keyLower.startsWith("agy")) source = "antigravity";
    else if (keyLower.startsWith("hermes")) source = "hermes";
    else {
      const prefix = keyLower.split(":")[0] || "";
      source = normalizeSourceToken(prefix);
    }
    return { source, scheme: "h8c", node: node || undefined, key: key || undefined, rev, messageId, raw };
  }

  // webchat:<provider>[:<id>]
  if (lower.startsWith("webchat:")) {
    const rest = lower.slice("webchat:".length);
    const provider = rest.split(/[:/]/)[0] || "";
    if (provider === "claude") return { source: "claude-web", scheme: "webchat", key: raw, raw };
    if (provider === "gemini") return { source: "gemini", scheme: "webchat", key: raw, raw };
    if (provider === "chatgpt" || provider === "openai") return { source: "chatgpt", scheme: "webchat", key: raw, raw };
    return { source: "staging", scheme: "webchat", key: raw, raw };
  }

  // cli://<agent>/...
  if (lower.startsWith("cli://")) {
    const agent = lower.slice("cli://".length).split(/[/:?#]/)[0] || "";
    return { source: normalizeSourceToken(agent), scheme: "cli", key: raw, raw };
  }

  // legacy://<source>/...
  if (lower.startsWith("legacy://")) {
    const body = lower.slice("legacy://".length);
    const parts = body.split(/[/:?#]/).filter(Boolean);
    let source: SourceKind = "unknown";
    for (const p of parts) {
      const tok = normalizeSourceToken(p);
      if (tok !== "unknown") {
        source = tok;
        break;
      }
    }
    return { source, scheme: "legacy", key: raw, raw };
  }

  // Direct agent/provider name or prefix like "claude:abc"
  const head = lower.split(/[/:@#\s]/)[0] || lower;
  return { source: normalizeSourceToken(head), scheme: "raw", raw };
}

export function parseDeviceKind(nameOrId: string): DeviceKind {
  const s = (nameOrId || "").toLowerCase();
  if (s.includes("mini")) return "mini";
  if (s.includes("macbook") || s.includes("mbp") || s.includes("mba") || s.includes("laptop")) {
    return "macbook";
  }
  if (s.includes("server") || s.includes("archive") || s.includes("vps") || s.includes("cloud") || s.includes("hub")) {
    return "server";
  }
  if (s.includes("nuc") || s.includes("edge") || s.includes("node")) return "node";
  return "node";
}

export function prismBucketTotals(items: Array<{ status?: string }>): {
  locked: number;
  included: number;
  isolated: number;
  clipped: number;
} {
  let locked = 0;
  let included = 0;
  let isolated = 0;
  let clipped = 0;
  for (const it of items) {
    if (it.status === "pinned_never_clipped") locked += 1;
    else if (it.status === "included") included += 1;
    else if (it.status === "domain_isolated" || it.status === "scope_filtered") isolated += 1;
    else if (it.status === "budget_folded") clipped += 1;
  }
  return { locked, included, isolated, clipped };
}
