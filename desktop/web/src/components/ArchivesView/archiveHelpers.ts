import { parseAnchorSource, type SourceKind } from "../icons/sourceParser.ts";
import type { H8CMessage, H8CSession, H8CSessionSearchHit, Session, SpineView } from "../../types.ts";
export { buildPromotedAliases, groupArchiveTree, type ArchiveTreeRow } from "./archiveTree.ts";

export type ArchivePlane = "all" | "h8c" | "local";
export const BUFFERED_LOCAL_STATES = new Set(["pending_triage", "local_only", "skipped", "purged_410"]);

export interface ArchiveJumpTarget {
  node?: string;
  key?: string;
  aroundId?: number;
  rev?: number;
}

export interface AnchoredIndex {
  nodeScoped: Set<string>;
  bare: Set<string>;
  webchat: Set<string>;
}

export interface UnifiedArchiveItem {
  id: string;
  plane: "h8c" | "local";
  source: SourceKind;
  key: string;
  node?: string;
  nodeId?: string;
  title: string;
  rawTitle?: string;
  project?: string;
  model?: string;
  rev?: number;
  messages: number;
  toolCalls: number;
  updatedAtMs: number;
  parent?: string;
  spawned?: boolean;
  online?: boolean;
  triageState?: string;
  provider?: string;
  convId?: string;
  hits?: number;
  hitCount?: number;
  firstHitId?: number;
  rawH8C?: H8CSession;
  rawLocal?: Session;
}

const INLINE_ANCHOR_RE = /(?:h8c|webchat):\/\/[^\s\]\)"']+/gi;

function parseTimestampMs(raw?: string | number): number {
  if (typeof raw === "number" && Number.isFinite(raw)) return raw;
  if (typeof raw === "string" && raw.trim()) {
    const asNum = Number(raw);
    if (Number.isFinite(asNum)) return asNum;
    const parsed = Date.parse(raw);
    if (Number.isFinite(parsed)) return parsed;
  }
  return 0;
}

export function extractAnchoredIndex(view: SpineView | null | undefined): AnchoredIndex {
  const index: AnchoredIndex = { nodeScoped: new Set(), bare: new Set(), webchat: new Set() };
  if (!view) return index;
  const addRef = (raw?: string) => {
    if (!raw) return;
    const low = raw.toLowerCase();
    if (!low.includes("h8c://") && !low.includes("webchat://")) return;
    const p = parseAnchorSource(raw);
    if (p.scheme === "h8c" && p.key) {
      if (p.node) index.nodeScoped.add(`${p.node}/${p.key}`);
      else index.bare.add(p.key);
    } else if (p.scheme === "webchat" && p.key) {
      index.webchat.add(p.key);
    }
  };
  const scanText = (txt?: string) => {
    if (!txt) return;
    const matches = txt.match(INLINE_ANCHOR_RE);
    if (matches) for (const m of matches) addRef(m);
  };
  const scan = (list?: Array<Record<string, unknown>>) => {
    for (const item of list || []) {
      if (Array.isArray(item.anchors)) for (const a of item.anchors) addRef(String(a));
      if (typeof item.anchor === "string") addRef(item.anchor);
      if (typeof item.authority_anchor === "string") addRef(item.authority_anchor);
      if (typeof item.tech_why === "string") scanText(item.tech_why);
      if (typeof item.decision === "string") scanText(item.decision);
      if (typeof item.premise === "string") scanText(item.premise);
      if (typeof item.statement === "string") scanText(item.statement);
    }
  };
  scan(view.trunk_nodes as unknown as Array<Record<string, unknown>>);
  scan(view.slot_rules as unknown as Array<Record<string, unknown>>);
  scan(view.open_works as unknown as Array<Record<string, unknown>>);
  scan(view.marks as unknown as Array<Record<string, unknown>>);
  scan(view.proposals as unknown as Array<Record<string, unknown>>);
  scan(view.event_notes as unknown as Array<Record<string, unknown>>);
  scan(view.threads as unknown as Array<Record<string, unknown>>);
  return index;
}

export function isItemSpineAnchored(item: UnifiedArchiveItem, idx: AnchoredIndex): boolean {
  if (item.plane === "local") {
    return idx.webchat.has(`${item.provider}:${item.convId}`) || idx.webchat.has(item.convId || "");
  }
  if (idx.nodeScoped.size === 0 && idx.bare.size === 0) return false;
  if (idx.bare.has(item.key)) return true;
  if (item.node && idx.nodeScoped.has(`${item.node}/${item.key}`)) return true;
  if (item.nodeId && idx.nodeScoped.has(`${item.nodeId}/${item.key}`)) return true;
  return false;
}

export function isNoiseSession(item: { rawTitle?: string; title?: string; project?: string; key?: string; messages?: number }): boolean {
  const hay = `${item.project || ""} ${item.title || ""} ${item.key || ""}`.toLowerCase();
  if (hay.includes("compiler-empty-cwd")) return true;
  if (hay.includes("h8s-compile") && (item.messages || 0) <= 2) return true;
  const effectiveTitle = item.rawTitle !== undefined ? item.rawTitle : item.title;
  return (item.messages || 0) === 0 && !(effectiveTitle || "").trim();
}

export function cleanProjectLabel(project?: string, projectPath?: string, key?: string): string | undefined {
  const proj = project?.trim();
  if (proj) return proj;
  if (key?.startsWith("webchat:")) return undefined;
  const pp = projectPath?.trim();
  return pp || undefined;
}

export function searchHitsToArchiveItems(
  hits: H8CSessionSearchHit[],
  h8cSessions: H8CSession[] = [],
): UnifiedArchiveItem[] {
  const metaMap = new Map<string, H8CSession>();
  for (const s of h8cSessions) {
    if (s.node_id) metaMap.set(`${s.node_id}/${s.key}`, s);
    if (s.node) metaMap.set(`${s.node}/${s.key}`, s);
  }
  return hits.map((h) => {
    const node = h.node || h.node_id || "";
    const nodeId = h.node_id || h.node || "";
    const meta = metaMap.get(`${nodeId}/${h.key}`) || metaMap.get(`${node}/${h.key}`);
    const parsed = parseAnchorSource(h.key || meta?.agent || "");
    const source = parsed.source !== "unknown" ? parsed.source : parseAnchorSource(meta?.agent || "").source;
    return {
      id: `h8c:${nodeId}:${h.key}`, plane: "h8c" as const,
      source, key: h.key,
      node: node || undefined, nodeId: nodeId || undefined,
      title: h.title || meta?.title || h.key, rawTitle: h.title || meta?.title || "",
      project: cleanProjectLabel(h.project || meta?.project, meta?.project_path, h.key),
      model: meta?.model, rev: h.rev,
      messages: meta?.messages ?? 0, toolCalls: meta?.tool_calls ?? 0,
      updatedAtMs: h.updated_at || parseTimestampMs(meta?.updated_at || meta?.created_at),
      parent: meta?.parent || undefined, spawned: Boolean(meta?.spawned), online: meta?.online,
      hits: h.hits, hitCount: h.hits, firstHitId: h.first, rawH8C: meta,
    };
  });
}

export function unifyArchiveItems(
  h8cSessions: H8CSession[],
  localSessions: Session[],
  plane: ArchivePlane,
  searchHits: H8CSessionSearchHit[] = [],
  useSearchHitsDirectly = false,
): UnifiedArchiveItem[] {
  const hitMap = new Map<string, H8CSessionSearchHit>();
  for (const h of searchHits) {
    if (h.node_id) hitMap.set(`${h.node_id}/${h.key}`, h);
    if (h.node) hitMap.set(`${h.node}/${h.key}`, h);
  }
  const out: UnifiedArchiveItem[] = [];
  const presentH8CKeys = new Set<string>();
  if (plane === "all" || plane === "h8c") {
    if (useSearchHitsDirectly) {
      for (const it of searchHitsToArchiveItems(searchHits, h8cSessions)) {
        presentH8CKeys.add(it.key);
        out.push(it);
      }
    } else {
      for (const s of h8cSessions) {
        const node = s.node || s.node_id || "";
        const nodeId = s.node_id || s.node || "";
        const hit = hitMap.get(`${nodeId}/${s.key}`) || hitMap.get(`${node}/${s.key}`);
        const parsed = parseAnchorSource(s.key || s.agent || "");
        const source = parsed.source !== "unknown" ? parsed.source : parseAnchorSource(s.agent || "").source;
        presentH8CKeys.add(s.key);
        out.push({
          id: `h8c:${nodeId}:${s.key}`, plane: "h8c", source, key: s.key,
          node: node || undefined, nodeId: nodeId || undefined,
          title: s.title || s.key, rawTitle: s.title || "",
          project: cleanProjectLabel(s.project, s.project_path, s.key), model: s.model,
          messages: s.messages || 0, toolCalls: s.tool_calls || 0,
          updatedAtMs: parseTimestampMs(s.updated_at || s.created_at),
          parent: s.parent || undefined, spawned: Boolean(s.spawned), online: s.online,
          hits: hit?.hits, hitCount: hit?.hits, firstHitId: hit?.first, rawH8C: s,
        });
      }
    }
  }
  if (plane === "all" || plane === "local") {
    for (const s of localSessions) {
      const st = s.triage_state || "pending_triage";
      const expectedH8CKey = s.h8c_key || `webchat:${s.provider}:${s.conv_id}`;
      if (plane === "all" && st === "promoted_h8c" && presentH8CKeys.has(expectedH8CKey)) continue;
      if (plane === "all" && !BUFFERED_LOCAL_STATES.has(st) && st !== "promoted_h8c") continue;
      out.push({
        id: `local:${s.session_key}`, plane: "local",
        source: parseAnchorSource(`webchat:${s.provider}`).source, key: s.session_key,
        title: s.title || s.conv_id, rawTitle: s.title || "",
        project: s.scope_hint || undefined, model: s.model,
        messages: s.message_count || 0, toolCalls: s.tool_call_count || 0,
        updatedAtMs: s.updated_at_ms || s.created_at_ms || 0,
        parent: s.parent_key || undefined, spawned: Boolean(s.is_spawned),
        triageState: st, provider: s.provider, convId: s.conv_id, rawLocal: s,
      });
    }
  }
  return out;
}

export function filterArchiveItems(
  items: UnifiedArchiveItem[],
  opts: { node?: string; source?: SourceKind | ""; anchoredOnly?: boolean; anchoredIndex?: AnchoredIndex; hideNoise?: boolean },
): UnifiedArchiveItem[] {
  return items.filter((it) => {
    if (opts.hideNoise && isNoiseSession(it)) return false;
    if (opts.node && it.plane === "h8c") {
      if (it.node !== opts.node && it.nodeId !== opts.node) return false;
    } else if (opts.node && it.plane === "local") return false;
    if (opts.source && it.source !== opts.source) return false;
    if (opts.anchoredOnly && opts.anchoredIndex && !isItemSpineAnchored(it, opts.anchoredIndex)) return false;
    return true;
  });
}

export function buildDistillAnchor(item: UnifiedArchiveItem, msg: Pick<H8CMessage, "id" | "seq">): string {
  if (item.plane === "h8c") {
    return `h8c://${item.node || item.nodeId || "local"}/${item.key}${msg.id != null ? `#id${msg.id}` : ""}`;
  }
  return `webchat://${item.provider || "webchat"}/${item.convId || item.key}${msg.seq != null ? `#seq${msg.seq}` : ""}`;
}
