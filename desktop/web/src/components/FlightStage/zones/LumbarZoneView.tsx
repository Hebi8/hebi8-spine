import { useMemo, useState, type ReactNode } from "react";
import { Search } from "lucide-react";
import { api } from "../../../api";
import type { H8CNodeSummary, PrismReport, RecallResult, SpineView } from "../../../types";
import { DeviceGlyph, SourceBadge, parseAnchorSource } from "../../icons/SourceIcons";
import { extractAnchorsFromText, isScopeVisible } from "../flightModel";

interface Props {
  view: SpineView | null;
  prism: PrismReport | null;
  activeScope: string;
  h8cNodes: H8CNodeSummary[];
  center: ReactNode;
  onPreviewAnchor: (ref: string) => void;
  onHoverAnchors: (anchors: string[]) => void;
}

export function LumbarZoneView({
  view,
  prism,
  activeScope,
  h8cNodes,
  center,
  onPreviewAnchor,
  onHoverAnchors,
}: Props) {
  const [selectedNode, setSelectedNode] = useState("");
  const [expandedId, setExpandedId] = useState("");
  const [recallQ, setRecallQ] = useState("");
  const [recallRes, setRecallRes] = useState<RecallResult | null>(null);

  const filteredTrunk = useMemo(() => {
    const sorted = [...(view?.trunk_nodes || [])].sort((a, b) => (b.occurred_at || 0) - (a.occurred_at || 0));
    if (!selectedNode) return sorted;
    const target = selectedNode.toLowerCase();
    return sorted.filter((n) => {
      const refs = [...(n.anchors || []), ...extractAnchorsFromText(n.summary_text)];
      return refs.some((r) => {
        const p = parseAnchorSource(r);
        return p.scheme === "h8c" && p.node?.toLowerCase() === target;
      });
    });
  }, [view?.trunk_nodes, selectedNode]);

  const activeNotes = useMemo(
    () =>
      [...(view?.event_notes || [])]
        .filter((n) => !n.retracted)
        .sort((a, b) => (b.occurred_at || 0) - (a.occurred_at || 0)),
    [view?.event_notes],
  );

  async function handleRecall(e: React.FormEvent) {
    e.preventDefault();
    const q = recallQ.trim();
    if (!q) {
      setRecallRes(null);
      return;
    }
    const res = await api.recallSpine(q, activeScope || "workspace:general", "");
    setRecallRes(res);
  }

  return (
    <div className="h-full max-w-[1360px] mx-auto px-5 grid grid-cols-1 md:grid-cols-[minmax(0,1fr)_224px_minmax(0,1fr)] gap-3 min-h-0">
      <section data-wing-scroll="1" className="h-full overflow-y-auto py-5 pr-2 min-w-0 space-y-3">
        <div className="specimen-wing-head">
          <span className="text-xs font-medium text-[var(--fg)]">主干</span>
          <span className="orbit-mono text-[11px] text-[var(--muted)]">{filteredTrunk.length}</span>
        </div>

        {h8cNodes.length > 0 && (
          <div className="flex flex-wrap gap-1">
            {h8cNodes.map((n) => {
              const name = n.name || n.id;
              const on = selectedNode === name;
              return (
                <button
                  key={n.id || name}
                  type="button"
                  onClick={() => setSelectedNode((cur) => (cur === name ? "" : name))}
                  className={`icon-pill h-6 px-2 text-[10.5px] ${on ? "active" : ""}`}
                >
                  <DeviceGlyph name={name} size={11} />
                  <span>{name}</span>
                </button>
              );
            })}
          </div>
        )}

        <div className="space-y-2">
          {filteredTrunk.slice(0, 45).map((t) => {
            const refs = Array.from(new Set([...(t.anchors || []), ...extractAnchorsFromText(t.summary_text)]));
            const vis = isScopeVisible(t.domain, "*", activeScope, view, prism);
            const exp = expandedId === t.id;
            return (
              <div
                key={t.id}
                onClick={() => setExpandedId(exp ? "" : t.id)}
                onMouseEnter={() => onHoverAnchors(refs)}
                onMouseLeave={() => onHoverAnchors([])}
                className={`specimen-item near-rib cursor-pointer ${vis ? "" : "isolated"}`}
              >
                <div className="flex items-center justify-between gap-2 mb-1 text-[10px] orbit-mono text-[var(--muted)]">
                  <span>{t.day_local || "—"} · L{t.level}</span>
                  <div className="flex items-center gap-1">
                    {refs.slice(0, 2).map((ref) => (
                      <button
                        key={ref}
                        type="button"
                        onClick={(e) => {
                          e.stopPropagation();
                          onPreviewAnchor(ref);
                        }}
                        title={ref}
                        className="cursor-pointer"
                      >
                        <SourceBadge rawRef={ref} size="sm" />
                      </button>
                    ))}
                  </div>
                </div>
                <div className="text-[12.5px] leading-relaxed text-[var(--fg)]">{t.summary_text}</div>
                {exp && refs.length > 0 && (
                  <div className="mt-2 pt-2 border-t border-[var(--line)] flex flex-wrap gap-1">
                    {refs.map((ref) => (
                      <button
                        key={ref}
                        type="button"
                        onClick={(e) => {
                          e.stopPropagation();
                          onPreviewAnchor(ref);
                        }}
                        className="icon-pill h-5 px-1.5 text-[10px] orbit-mono"
                      >
                        {ref.replace(/^h8c:\/\//, "").slice(0, 28)}
                      </button>
                    ))}
                  </div>
                )}
              </div>
            );
          })}
        </div>
      </section>

      {center}

      <section data-wing-scroll="1" className="h-full overflow-y-auto py-5 pl-2 min-w-0 space-y-3">
        <div className="specimen-wing-head">
          <span className="text-xs font-medium text-[var(--fg)]">定论</span>
          <span className="orbit-mono text-[11px] text-[var(--muted)]">{activeNotes.length}</span>
        </div>

        <form onSubmit={handleRecall} className="relative">
          <Search className="w-3.5 h-3.5 absolute left-2.5 top-2 text-[var(--muted)]" />
          <input
            value={recallQ}
            onChange={(e) => {
              setRecallQ(e.target.value);
              if (!e.target.value.trim()) setRecallRes(null);
            }}
            placeholder="检索记忆…"
            className="w-full h-7 pl-8 pr-2.5 rounded-lg border border-[var(--line)] bg-[var(--surface)] text-xs text-[var(--fg)] focus:outline-none focus:border-[var(--accent)]"
          />
        </form>

        {recallRes && (
          <div className="space-y-1.5 pb-2 border-b border-[var(--line)]">
            {[
              ...recallRes.rules.map((r) => ({ id: `r-${r.slot_key}`, tag: "护肋", text: r.statement })),
              ...recallRes.marks.map((m) => ({ id: `m-${m.trigger_key}`, tag: "警惕", text: m.lesson })),
              ...recallRes.notes.map((n) => ({ id: `n-${n.id}`, tag: "定论", text: `${n.title} — ${n.decision || ""}` })),
            ].slice(0, 8).map((hit) => (
              <div key={hit.id} className="specimen-item far-rib py-2">
                <span className="orbit-mono text-[10px] text-[var(--accent)] mr-2">{hit.tag}</span>
                <span className="text-xs text-[var(--fg)]">{hit.text}</span>
              </div>
            ))}
          </div>
        )}

        <div className="space-y-2">
          {activeNotes.slice(0, 35).map((n) => {
            const vis = isScopeVisible(n.domain, "*", activeScope, view, prism);
            return (
              <div
                key={n.id}
                onMouseEnter={() => onHoverAnchors([`note://${n.id}`])}
                onMouseLeave={() => onHoverAnchors([])}
                className={`specimen-item far-rib space-y-1 ${vis ? "" : "isolated"}`}
              >
                <div className="flex items-center justify-between gap-2 text-[10px] orbit-mono text-[var(--muted)]">
                  <span className="text-[var(--accent)]">{n.status_tag || n.kind}</span>
                  <span>{n.id}</span>
                </div>
                <div className="text-[12.5px] font-medium text-[var(--fg)]">{n.title}</div>
                {n.decision && <div className="text-xs leading-relaxed text-[var(--fg2)]">{n.decision}</div>}
                {n.premise && <div className="text-[10.5px] orbit-mono text-[var(--muted)]">{n.premise}</div>}
              </div>
            );
          })}
        </div>
      </section>
    </div>
  );
}
