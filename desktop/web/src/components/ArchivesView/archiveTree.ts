import type { H8CSession, Session } from "../../types.ts";
import type { UnifiedArchiveItem } from "./archiveHelpers.ts";

export interface ArchiveTreeRow {
  item: UnifiedArchiveItem;
  depth: number;
  isChild: boolean;
  parentKey?: string;
}

export function buildPromotedAliases(
  h8cSessions: H8CSession[],
  localSessions: Session[],
): Map<string, string> {
  const byKey = new Map<string, string>();
  for (const s of h8cSessions) {
    const nodeId = s.node_id || s.node || "";
    if (!byKey.has(s.key)) byKey.set(s.key, `h8c:${nodeId}:${s.key}`);
  }
  const aliases = new Map<string, string>();
  for (const l of localSessions) {
    if ((l.triage_state || "") !== "promoted_h8c") continue;
    const expected = l.h8c_key || `webchat:${l.provider}:${l.conv_id}`;
    const targetId = byKey.get(expected);
    if (!targetId) continue;
    aliases.set(`local:${l.session_key}`, targetId);
    aliases.set(`local:${l.provider}:${l.conv_id}`, targetId);
  }
  return aliases;
}

export function groupArchiveTree(
  items: UnifiedArchiveItem[],
  promotedAliases?: Map<string, string>,
): ArchiveTreeRow[] {
  const byId = new Map<string, UnifiedArchiveItem>();
  const byScopedKey = new Map<string, UnifiedArchiveItem>();
  for (const it of items) {
    byId.set(it.id, it);
    if (it.plane === "local") byScopedKey.set(`local:${it.key}`, it);
    else {
      if (it.nodeId) byScopedKey.set(`${it.nodeId}/${it.key}`, it);
      if (it.node) byScopedKey.set(`${it.node}/${it.key}`, it);
    }
  }
  const childrenMap = new Map<string, UnifiedArchiveItem[]>();
  const roots: UnifiedArchiveItem[] = [];
  for (const it of items) {
    const pKey = it.parent?.trim();
    let parent: UnifiedArchiveItem | undefined;
    if (pKey && pKey !== it.key) {
      if (it.plane === "local") {
        parent = byScopedKey.get(`local:${pKey}`);
        if (!parent && promotedAliases) {
          const aliasId = promotedAliases.get(`local:${pKey}`);
          if (aliasId) parent = byId.get(aliasId);
        }
      } else {
        parent =
          (it.nodeId ? byScopedKey.get(`${it.nodeId}/${pKey}`) : undefined) ||
          (it.node ? byScopedKey.get(`${it.node}/${pKey}`) : undefined);
      }
    }
    if (parent && parent.id !== it.id) {
      const list = childrenMap.get(parent.id) || [];
      list.push(it);
      childrenMap.set(parent.id, list);
    } else roots.push(it);
  }
  const byTimeDesc = (a: UnifiedArchiveItem, b: UnifiedArchiveItem) =>
    b.updatedAtMs - a.updatedAtMs || a.key.localeCompare(b.key);
  roots.sort(byTimeDesc);
  const visited = new Set<string>();
  const rows: ArchiveTreeRow[] = [];
  const visit = (item: UnifiedArchiveItem, depth: number, parentKey?: string) => {
    if (visited.has(item.id)) return;
    visited.add(item.id);
    rows.push({ item, depth, isChild: depth > 0, parentKey });
    for (const k of (childrenMap.get(item.id) || []).slice().sort(byTimeDesc)) {
      visit(k, depth + 1, item.key);
    }
  };
  for (const r of roots) visit(r, 0);
  for (const it of items) if (!visited.has(it.id)) visit(it, 0);
  return rows;
}
