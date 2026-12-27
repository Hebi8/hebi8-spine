import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { ArrowUp, Search } from "lucide-react";
import { api } from "../../../api";
import type {
  H8CNodeSummary,
  H8CSession,
  H8CSessionSearchHit,
  SpineView,
} from "../../../types";
import { DistillModal } from "../../ArchivesView/DistillModal";
import {
  extractAnchoredIndex,
  filterArchiveItems,
  isItemSpineAnchored,
  unifyArchiveItems,
  type ArchiveJumpTarget,
  type UnifiedArchiveItem,
} from "../../ArchivesView/archiveHelpers";
import { DeviceGlyph, SourceBadge, parseAnchorSource, type SourceKind } from "../../icons/SourceIcons";
import { SpecimenReaderModal } from "./SpecimenReaderModal";
import {
  SPECIMEN_PALETTES,
  STRAND_DROP_PX,
  classifySpecimen,
  distributeIntoStrands,
} from "./specimenTheme";

interface Props {
  view: SpineView | null;
  h8cNodes: H8CNodeSummary[];
  refreshTick: number;
  soilTension: number; // negative (-1..0) when pushing up against soil ceiling
  jumpTarget?: ArchiveJumpTarget | null;
  onClearJump?: () => void;
  onRefreshGlobal: () => void;
  onBreakoutNow: () => void;
  onBreakoutWheel: (deltaY: number) => void;
}

const SOURCE_FILTERS: Array<{ id: SourceKind | ""; label: string }> = [
  { id: "", label: "全源" },
  { id: "antigravity", label: "Antigravity" },
  { id: "codex", label: "Codex" },
  { id: "claude", label: "Claude" },
  { id: "chatgpt", label: "ChatGPT" },
  { id: "gemini", label: "Gemini" },
];

function formatShortTime(ms: number): string {
  if (!ms) return "—";
  const d = new Date(ms > 1e12 ? ms : ms * 1000);
  if (Number.isNaN(d.getTime())) return "—";
  return `${String(d.getMonth() + 1).padStart(2, "0")}-${String(d.getDate()).padStart(2, "0")} ${String(d.getHours()).padStart(2, "0")}:${String(d.getMinutes()).padStart(2, "0")}`;
}

export function CaudalZoneView({
  view,
  h8cNodes,
  refreshTick,
  soilTension,
  jumpTarget,
  onClearJump,
  onRefreshGlobal,
  onBreakoutNow,
  onBreakoutWheel,
}: Props) {
  const [query, setQuery] = useState("");
  const [nodeFilter, setNodeFilter] = useState("");
  const [sourceFilter, setSourceFilter] = useState<SourceKind | "">("");
  const [anchoredOnly, setAnchoredOnly] = useState(false);
  const [hideNoise, setHideNoise] = useState(true);
  const [visibleLimit, setVisibleLimit] = useState(64);
  const [h8cSessions, setH8cSessions] = useState<H8CSession[]>([]);
  const [searchHits, setSearchHits] = useState<H8CSessionSearchHit[]>([]);
  const [loading, setLoading] = useState(false);
  const [openedItem, setOpenedItem] = useState<UnifiedArchiveItem | null>(null);
  const [aroundId, setAroundId] = useState<number | undefined>(undefined);
  const [distill, setDistill] = useState<{ anchor: string; quote: string; scope?: string } | null>(null);
  const scrollRef = useRef<HTMLDivElement | null>(null);
  const reqIdRef = useRef(0);

  const loadList = useCallback(async () => {
    const reqId = ++reqIdRef.current;
    setLoading(true);
    try {
      const q = query.trim();
      const [h8cRes, searchRes] = await Promise.all([
        api.listH8CSessions({ node: nodeFilter || undefined, limit: 160 }).catch(() => ({ sessions: [] as H8CSession[] })),
        q
          ? api.searchH8C({ q, node: nodeFilter || undefined, by_session: true, limit: 80 }).catch(() => ({ sessions: [] as H8CSessionSearchHit[] }))
          : Promise.resolve({ sessions: [] as H8CSessionSearchHit[] }),
      ]);
      if (reqId !== reqIdRef.current) return;
      setH8cSessions(Array.isArray(h8cRes.sessions) ? h8cRes.sessions : []);
      setSearchHits(Array.isArray(searchRes.sessions) ? searchRes.sessions : []);
    } finally {
      if (reqId === reqIdRef.current) setLoading(false);
    }
  }, [query, nodeFilter]);

  useEffect(() => {
    const t = window.setTimeout(loadList, query.trim() ? 200 : 0);
    return () => window.clearTimeout(t);
  }, [loadList, refreshTick, query]);

  const anchoredIndex = useMemo(() => extractAnchoredIndex(view), [view]);
  const items = useMemo(() => {
    const unified = unifyArchiveItems(h8cSessions, [], "h8c", searchHits, Boolean(query.trim()));
    return filterArchiveItems(unified, {
      node: nodeFilter || undefined,
      source: sourceFilter,
      anchoredOnly,
      anchoredIndex,
      hideNoise,
    });
  }, [h8cSessions, searchHits, query, nodeFilter, sourceFilter, anchoredOnly, anchoredIndex, hideNoise]);

  const strands = useMemo(() => {
    const classified = items.slice(0, visibleLimit).map((it, idx) =>
      classifySpecimen(it, idx + 1, isItemSpineAnchored(it, anchoredIndex)),
    );
    return distributeIntoStrands(classified, 4);
  }, [items, anchoredIndex, visibleLimit]);

  useEffect(() => {
    if (!jumpTarget?.key) return;
    const match = items.find(
      (it) =>
        it.plane === "h8c" &&
        it.key === jumpTarget.key &&
        (!jumpTarget.node || it.node === jumpTarget.node || it.nodeId === jumpTarget.node),
    );
    if (match) {
      setOpenedItem(match);
      setAroundId(jumpTarget.aroundId);
    } else {
      const node = jumpTarget.node || "";
      setOpenedItem({
        id: `h8c:${node}:${jumpTarget.key}`,
        plane: "h8c",
        source: parseAnchorSource(jumpTarget.key).source,
        key: jumpTarget.key,
        node: node || undefined,
        nodeId: node || undefined,
        title: jumpTarget.key,
        rev: jumpTarget.rev,
        messages: 0,
        toolCalls: 0,
        updatedAtMs: 0,
      });
      setAroundId(jumpTarget.aroundId);
    }
    onClearJump?.();
  }, [jumpTarget, items, onClearJump]);

  function handleVaultWheel(e: React.WheelEvent<HTMLDivElement>) {
    if (openedItem || distill) return;
    const el = scrollRef.current;
    const atTop = !el || el.scrollTop <= 2;
    if (atTop && e.deltaY < 0) {
      e.preventDefault();
      e.stopPropagation();
      onBreakoutWheel(e.deltaY);
    }
  }

  const liftPx = soilTension < 0 ? soilTension * 28 : 0; // negative shifts upward toward ceiling!

  return (
    <div
      onWheel={handleVaultWheel}
      className="folio-sheet-enter relative z-10 h-full flex flex-col min-h-0"
    >
      {/* Floating Subterranean Root Filter Strip */}
      <div className="shrink-0 max-w-[1340px] w-full mx-auto px-5 pt-2.5 pb-1.5 flex flex-wrap items-center justify-between gap-2">
        <div className="flex flex-wrap items-center gap-1.5 min-w-0">
          <button
            type="button"
            onClick={onBreakoutNow}
            className="icon-pill h-7 px-2.5 text-[11px]"
            title="破土回到脊柱"
          >
            <ArrowUp className="w-3.5 h-3.5 text-[var(--corona)]" />
            破土
          </button>

          <div className="relative">
            <Search className="w-3.5 h-3.5 absolute left-2.5 top-1.5 text-[var(--muted)]" />
            <input
              value={query}
              onChange={(e) => setQuery(e.target.value)}
              placeholder="搜索原片…"
              className="h-7 w-40 pl-8 pr-2.5 rounded-full border border-[var(--line)] bg-[var(--bg)]/70 text-xs text-[var(--fg)] focus:outline-none focus:border-[var(--accent)]"
            />
          </div>

          <div className="nav-seg">
            {SOURCE_FILTERS.map((sf) => (
              <button
                key={sf.id || "all"}
                type="button"
                onClick={() => setSourceFilter(sf.id)}
                className={`nav-btn h-5.5 px-2 text-[10.5px] ${sourceFilter === sf.id ? "active" : ""}`}
              >
                {sf.label}
              </button>
            ))}
          </div>

          {h8cNodes.map((n) => {
            const name = n.name || n.id;
            return (
              <button
                key={n.id || name}
                type="button"
                onClick={() => setNodeFilter((cur) => (cur === name ? "" : name))}
                className={`icon-pill h-6 px-2 text-[10.5px] ${nodeFilter === name ? "active" : ""}`}
              >
                <DeviceGlyph name={name} size={11} />
                {name}
              </button>
            );
          })}

          <button
            type="button"
            onClick={() => setAnchoredOnly((v) => !v)}
            className={`icon-pill h-6 px-2 text-[10.5px] ${anchoredOnly ? "corona" : ""}`}
          >
            入脊
          </button>
          <button
            type="button"
            onClick={() => setHideNoise((v) => !v)}
            className={`icon-pill h-6 px-2 text-[10.5px] ${hideNoise ? "active" : ""}`}
          >
            降噪
          </button>
        </div>

        <span className="orbit-mono text-[10.5px] text-[var(--muted)]">
          {soilTension < -0.06
            ? `破土蓄力 ${Math.round(Math.min(1, -soilTension) * 100)}%`
            : `${items.length} 件标本`}
        </span>
      </div>

      {/* Hanging Multi-Size Specimen Columns */}
      <div
        ref={scrollRef}
        className="flex-1 min-h-0 overflow-y-auto overscroll-contain px-5 pb-16"
        style={{ transform: `translateY(${liftPx}px)`, transition: liftPx === 0 ? "transform 220ms ease-out" : "none" }}
      >
        {loading && items.length === 0 ? (
          <div className="py-20 text-center text-xs text-[var(--muted)]">读取土壤馆藏…</div>
        ) : items.length === 0 ? (
          <div className="py-20 text-center text-xs text-[var(--muted)]">无匹配标本</div>
        ) : (
          <div className="max-w-[1300px] mx-auto grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-4 gap-5 items-start">
            {strands.map((col, cIdx) => (
              <div
                key={cIdx}
                className="relative flex flex-col gap-5 pb-6"
                style={{ paddingTop: `${STRAND_DROP_PX[cIdx] || 20}px` }}
              >
                {/* Continuous Vertical Hanging Root Thread */}
                <span
                  aria-hidden="true"
                  className="pointer-events-none absolute top-0 bottom-2 left-1/2 -translate-x-1/2 w-px"
                  style={{
                    background: "linear-gradient(180deg, rgba(163, 184, 255, 0.36) 0%, rgba(163, 184, 255, 0.14) 88%, rgba(163, 184, 255, 0.04) 100%)",
                  }}
                />

                {col.map((sp) => {
                  const { item: it, serial, anchored, scale, widthClass, heightClass, titleLines } = sp;
                  const pal = SPECIMEN_PALETTES[it.source] || SPECIMEN_PALETTES.unknown;
                  const pinColor = anchored ? "#ecc389" : pal.pin;
                  return (
                    <button
                      key={it.id}
                      type="button"
                      onClick={() => {
                        setOpenedItem(it);
                        setAroundId(it.firstHitId);
                      }}
                      style={{
                        background: pal.bg,
                        borderColor: anchored ? "rgba(236, 195, 137, 0.42)" : pal.border,
                        boxShadow: pal.glow,
                      }}
                      className={`group relative z-10 ${widthClass} ${heightClass} text-left rounded-xl border backdrop-blur-md flex flex-col justify-between gap-2 transition-all duration-200 hover:-translate-y-0.5 cursor-pointer`}
                    >
                      {/* Top Mineral Rim Sheen & Hanging Clasp Pin */}
                      <span
                        aria-hidden="true"
                        className="pointer-events-none absolute inset-x-3 top-0 h-px"
                        style={{ background: `linear-gradient(90deg, transparent, ${anchored ? "#ecc389" : pal.rim}, transparent)` }}
                      />
                      <span
                        aria-hidden="true"
                        className="pointer-events-none absolute -top-[4.5px] left-1/2 -translate-x-1/2 w-2 h-2 rounded-full border border-[#080a0f]"
                        style={{ background: pinColor, boxShadow: `0 0 8px ${pinColor}` }}
                      />

                      <div className="flex items-center justify-between gap-1.5 w-full">
                        <div className="flex items-center gap-1.5 min-w-0">
                          <SourceBadge source={it.source} size="sm" />
                          {it.node && (
                            <span className="inline-flex items-center gap-1 text-[10px] orbit-mono text-[var(--fg2)]/90 truncate">
                              <DeviceGlyph name={it.node} size={10} />
                              {it.node}
                            </span>
                          )}
                        </div>
                        <div className="flex items-center gap-1.5 shrink-0">
                          {anchored && (
                            <span className="rounded-full bg-[var(--corona-bg)] border border-[var(--corona-line)] px-1.5 py-0.2 text-[9px] orbit-mono text-[var(--corona)]">
                              入脊
                            </span>
                          )}
                          <span className="orbit-mono text-[9.5px] text-[var(--fg2)]/55">
                            #{String(serial).padStart(2, "0")}
                          </span>
                        </div>
                      </div>

                      <div className="min-w-0 space-y-1 my-auto py-0.5">
                        <div className={`${titleLines} font-medium leading-snug text-[var(--fg)] group-hover:text-white`}>
                          {it.title || it.key}
                        </div>
                        {scale !== "sm" && it.project && (
                          <div className="text-[10px] orbit-mono text-[var(--fg2)]/65 truncate">
                            {it.project}
                          </div>
                        )}
                      </div>

                      <div className="w-full pt-1.5 border-t border-white/8 flex items-center justify-between gap-1.5 text-[10px] orbit-mono text-[var(--fg2)]/65">
                        <span>
                          {it.messages} 轮{scale !== "sm" && it.toolCalls > 0 ? ` · ${it.toolCalls} 调` : ""}
                          {it.hitCount ? ` · 命中 ${it.hitCount}` : ""}
                        </span>
                        <span>{formatShortTime(it.updatedAtMs)}</span>
                      </div>
                    </button>
                  );
                })}

                {/* Bottom Plumb Drop at end of hanging root strand */}
                <span
                  aria-hidden="true"
                  className="mx-auto w-1.5 h-1.5 rounded-full bg-[var(--accent)]/35"
                />
              </div>
            ))}
          </div>
        )}
        {items.length > visibleLimit && (
          <div className="pt-4 flex justify-center">
            <button
              type="button"
              onClick={() => setVisibleLimit((n) => n + 64)}
              className="icon-pill h-7 px-3 text-xs"
            >
              展开更多标本 ({items.length - visibleLimit})
            </button>
          </div>
        )}
      </div>

      <SpecimenReaderModal
        item={openedItem}
        aroundId={aroundId}
        refreshTick={refreshTick}
        onClose={() => setOpenedItem(null)}
        onDistill={(anchor, quote) => setDistill({ anchor, quote, scope: openedItem?.project })}
        onActionDone={() => {
          loadList();
          onRefreshGlobal();
        }}
      />

      {distill && (
        <DistillModal
          anchor={distill.anchor}
          initialQuote={distill.quote}
          scope={distill.scope}
          view={view}
          onClose={() => setDistill(null)}
          onSaved={onRefreshGlobal}
        />
      )}
    </div>
  );
}
