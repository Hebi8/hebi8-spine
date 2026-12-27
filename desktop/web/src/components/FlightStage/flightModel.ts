import { visibleDomainsForScope } from "../../api.ts";
import type { PrismReport, SpineView, SyncState } from "../../types.ts";

export type BoneZoneId = "crown" | "cervical" | "thoracic" | "lumbar" | "caudal";
export type MetabolicState = "still" | "collecting" | "compiling" | "growing";

export interface BoneZoneMeta {
  index: number;
  id: BoneZoneId;
  label: string;
}

export const BONE_ZONES: BoneZoneMeta[] = [
  { index: 0, id: "crown", label: "顶珠" },
  { index: 1, id: "cervical", label: "颈椎" },
  { index: 2, id: "thoracic", label: "胸椎" },
  { index: 3, id: "lumbar", label: "腰椎" },
  { index: 4, id: "caudal", label: "原片" },
];

export interface SkeletonVertebra {
  zone: number;
  kind: "crown" | "rib";
  span: number;
  leftWeight: number;
  rightWeight: number;
  open: boolean;
  lifeTint?: boolean;
  buds?: number;
}

export function extractAnchorsFromText(text = ""): string[] {
  const m = text.match(/(?:h8c|note|cli|legacy|git):\/\/[^\s)\],]+/gi);
  return m ? Array.from(new Set(m)) : [];
}

export function normalizeAnchorToken(raw: string): string {
  const trimmed = raw.trim();
  const h8cMatch = /^h8c:\/\/([^/#@\s]+)\/([^#@\s]+)/i.exec(trimmed);
  if (h8cMatch) return `h8c:${h8cMatch[2].toLowerCase()}`;
  const noteMatch = /^note:\/\/([a-z0-9_]+)/i.exec(trimmed);
  if (noteMatch) return `note:${noteMatch[1].toLowerCase()}`;
  return trimmed.toLowerCase();
}

export function isScopeVisible(
  domain: string | undefined,
  scopeFilter: string | undefined,
  activeScope: string,
  view: SpineView | null,
  prism: PrismReport | null,
): boolean {
  const visDomains = prism?.scope === activeScope && prism.visible_domains?.length
    ? prism.visible_domains
    : visibleDomainsForScope(activeScope, view?.domains || ["work", "life"], view?.scope_visibility);
  if (domain && domain !== "*" && domain !== "all" && visDomains.length > 0 && !visDomains.includes(domain)) {
    return false;
  }
  const sf = (scopeFilter || "*").trim();
  if (!sf || sf === "*") return true;
  if (sf.endsWith("*")) return activeScope.startsWith(sf.slice(0, -1));
  return activeScope === sf;
}

// Builds above-ground Spine vertebrae (Zones 0..3: Crown, Cervical, Thoracic, Lumbar).
// Zone 4 (Archive Soil) lives subterranean below the Soil Horizon!
export function buildSkeletonFromData(
  view: SpineView | null,
  prism: PrismReport | null,
  activeScope: string,
): { vertebrae: SkeletonVertebra[]; zoneCenterIdx: number[] } {
  const out: SkeletonVertebra[] = [];
  const centers: number[] = [0, 2, 6, 11, 13];

  // Zone 0: Crown orb + pending proposal buds
  const buds = view?.proposals?.length || 0;
  out.push({ zone: 0, kind: "crown", span: 0, leftWeight: 1, rightWeight: 1, open: true, buds });

  // Zone 1: Cervical (counterpart / self / root)
  const selfLen = view?.core?.["self.md"]?.content?.length || 180;
  const cpLen = view?.core?.["counterpart.md"]?.content?.length || 220;
  centers[1] = out.length + 1;
  out.push(
    { zone: 1, kind: "rib", span: 0.60, leftWeight: 0.85, rightWeight: 0.9, open: true },
    {
      zone: 1,
      kind: "rib",
      span: 0.68,
      leftWeight: Math.min(1, 0.55 + cpLen / 600),
      rightWeight: Math.min(1, 0.55 + selfLen / 500),
      open: true,
    },
    {
      zone: 1,
      kind: "rib",
      span: 0.62,
      leftWeight: 0.78,
      rightWeight: 0.74,
      open: isScopeVisible("life", "*", activeScope, view, prism),
      lifeTint: true,
    },
  );

  // Zone 2: Thoracic (active slot_rules on left, marks by effective_weight on right)
  const activeRules = (view?.slot_rules || []).filter((r) => r.active);
  const sortedMarks = [...(view?.marks || [])].sort((a, b) => (b.effective_weight || 0) - (a.effective_weight || 0));
  const ribCount = Math.max(4, Math.min(6, Math.max(activeRules.length > 0 ? 5 : 4, Math.min(6, sortedMarks.length))));
  const thoracicStart = out.length;
  for (let i = 0; i < ribCount; i++) {
    const rule = activeRules[i % Math.max(1, activeRules.length)];
    const mark = sortedMarks[i];
    const archCurve = 1 - Math.abs(i - (ribCount - 1) * 0.42) * 0.11;
    const ruleOpen = rule ? isScopeVisible(rule.domain, rule.scope_filter, activeScope, view, prism) : true;
    const markW = mark ? Math.max(0.24, Math.min(1, mark.effective_weight || 0.5)) : Math.max(0.35, 0.85 - i * 0.1);
    out.push({
      zone: 2,
      kind: "rib",
      span: 1.02 * archCurve,
      leftWeight: rule?.category === "redline" ? 1 : 0.86,
      rightWeight: markW,
      open: ruleOpen,
      lifeTint: rule?.domain === "life",
    });
  }
  centers[2] = thoracicStart + Math.floor(ribCount / 2);

  // Zone 3: Lumbar tapering down toward the Soil Horizon
  const trunks = view?.trunk_nodes || [];
  const lumbarCount = 5;
  const lumbarStart = out.length;
  for (let i = 0; i < lumbarCount; i++) {
    const t = trunks[i];
    const levelScale = t ? (t.level === 0 ? 1 : t.level === 1 ? 0.88 : 0.78) : 1 - i * 0.06;
    const open = t ? isScopeVisible(t.domain, "*", activeScope, view, prism) : true;
    out.push({
      zone: 3,
      kind: "rib",
      span: (0.82 - i * 0.085) * levelScale,
      leftWeight: 0.9 - i * 0.08,
      rightWeight: 0.84 - i * 0.08,
      open,
      lifeTint: t?.domain === "life",
    });
  }
  centers[3] = lumbarStart + 2;
  centers[4] = out.length - 1;

  return { vertebrae: out, zoneCenterIdx: centers };
}

export function computeResonantZones(rawAnchors: string[], view: SpineView | null, activeZone: number): Set<number> {
  const res = new Set<number>();
  if (!view || rawAnchors.length === 0) return res;
  const tokens = new Set(rawAnchors.map(normalizeAnchorToken).filter(Boolean));
  if (tokens.size === 0) return res;
  res.add(activeZone);

  const hasMatch = (list: string[]) => list.some((a) => tokens.has(normalizeAnchorToken(a)));
  const hasH8C = Array.from(tokens).some((t) => t.startsWith("h8c:"));

  if (
    view.open_works.some((w) => hasMatch([...(w.anchors || []), ...(w.anchor ? [w.anchor] : []), ...extractAnchorsFromText(w.summary)])) ||
    view.proposals.some((p) => hasMatch([...(p.anchors || []), ...extractAnchorsFromText(p.summary)]))
  ) res.add(0);

  const coreText = `${view.core?.["self.md"]?.content || ""}\n${view.core?.["counterpart.md"]?.content || ""}`;
  if (hasMatch(extractAnchorsFromText(coreText))) res.add(1);

  if (
    view.slot_rules.some((r) => hasMatch([...(r.anchors || []), ...(r.authority_anchor ? [r.authority_anchor] : [])])) ||
    view.marks.some((m) => hasMatch(m.anchors || []))
  ) res.add(2);

  if (
    view.trunk_nodes.some((t) => hasMatch([...(t.anchors || []), ...extractAnchorsFromText(t.summary_text)])) ||
    view.event_notes.some((n) => tokens.has(`note:${n.id.toLowerCase()}`))
  ) res.add(3);

  if (hasH8C) res.add(4);
  return res.size > 1 ? res : new Set<number>();
}

export function deriveLiveMetabolism(
  syncState: SyncState | null,
  view: SpineView | null,
  pullBusy: boolean,
  compileBusy: boolean,
  growthUntilMs: number,
  nowMs: number,
): MetabolicState {
  if (compileBusy || (syncState?.unprojected_compile || 0) > 0) return "compiling";
  if (pullBusy || (syncState?.running_sessions?.length || 0) > 0 || (syncState?.pending_subsessions || 0) > 0) {
    return "collecting";
  }
  if (nowMs < growthUntilMs || (view?.pending_outbox || 0) > 0) return "growing";
  return "still";
}
