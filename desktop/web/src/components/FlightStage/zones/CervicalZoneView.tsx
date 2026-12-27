import { useMemo, useState, type ReactNode } from "react";
import { ChevronDown, ChevronRight } from "lucide-react";
import type { SpineView } from "../../../types";
import { CoreFocusEditor } from "../../SubjectView/CoreFocusEditor";
import { extractAnchorsFromText } from "../flightModel";

interface Props {
  view: SpineView | null;
  center: ReactNode;
  onReload: () => Promise<SpineView | null>;
  onHoverAnchors: (anchors: string[]) => void;
  onSelectZone: (zone: number) => void;
}

export function CervicalZoneView({ view, center, onReload, onHoverAnchors, onSelectZone }: Props) {
  const [rootOpen, setRootOpen] = useState(false);

  const cpAnchors = useMemo(
    () => extractAnchorsFromText(view?.core?.["counterpart.md"]?.content || ""),
    [view?.core],
  );
  const selfAnchors = useMemo(
    () => extractAnchorsFromText(view?.core?.["self.md"]?.content || ""),
    [view?.core],
  );
  const rootContent = view?.core?.["root.md"]?.content || "";

  return (
    <div className="h-full max-w-[1360px] mx-auto px-5 grid grid-cols-1 md:grid-cols-[minmax(0,1fr)_224px_minmax(0,1fr)] gap-3 min-h-0">
      <section
        data-wing-scroll="1"
        onMouseEnter={() => onHoverAnchors(cpAnchors)}
        onMouseLeave={() => onHoverAnchors([])}
        className="h-full overflow-y-auto py-5 pr-2 min-w-0 space-y-3"
      >
        <div className="specimen-wing-head">
          <span className="text-xs font-medium text-[var(--fg)]">默契</span>
          <span className="orbit-mono text-[10.5px] text-[var(--muted)]">counterpart</span>
        </div>
        {view ? (
          <>
            <CoreFocusEditor view={view} target="counterpart.md" onReload={onReload} />
            {cpAnchors.length > 0 && (
              <div className="flex flex-wrap gap-1 pt-1">
                {cpAnchors.slice(0, 8).map((a) => (
                  <button
                    key={a}
                    type="button"
                    onMouseEnter={() => onHoverAnchors([a])}
                    onClick={() => onSelectZone(3)}
                    className="icon-pill h-5 px-1.5 text-[10px] orbit-mono"
                  >
                    {a.replace(/^note:\/\//, "")}
                  </button>
                ))}
              </div>
            )}
          </>
        ) : (
          <div className="py-10 text-xs text-[var(--muted)]">载入中…</div>
        )}
      </section>

      {center}

      <section
        data-wing-scroll="1"
        onMouseEnter={() => onHoverAnchors(selfAnchors)}
        onMouseLeave={() => onHoverAnchors([])}
        className="h-full overflow-y-auto py-5 pl-2 min-w-0 space-y-3.5"
      >
        <div className="specimen-wing-head">
          <span className="text-xs font-medium text-[var(--fg)]">自我</span>
          <span className="orbit-mono text-[10.5px] text-[var(--muted)]">self</span>
        </div>
        {view ? (
          <>
            <CoreFocusEditor view={view} target="self.md" onReload={onReload} />
            {selfAnchors.length > 0 && (
              <div className="flex flex-wrap gap-1">
                {selfAnchors.slice(0, 8).map((a) => (
                  <button
                    key={a}
                    type="button"
                    onMouseEnter={() => onHoverAnchors([a])}
                    onClick={() => onSelectZone(3)}
                    className="icon-pill h-5 px-1.5 text-[10px] orbit-mono"
                  >
                    {a.replace(/^note:\/\//, "")}
                  </button>
                ))}
              </div>
            )}
            {rootContent && (
              <div className="pt-2 border-t border-[var(--line)]">
                <button
                  type="button"
                  onClick={() => setRootOpen((v) => !v)}
                  className="inline-flex items-center gap-1.5 text-[11px] orbit-mono text-[var(--muted)] hover:text-[var(--fg2)] cursor-pointer"
                >
                  {rootOpen ? <ChevronDown className="w-3 h-3" /> : <ChevronRight className="w-3 h-3" />}
                  起点 · root.md
                </button>
                {rootOpen && (
                  <pre className="mt-2 rounded-lg border border-[var(--line)] bg-[var(--surface)] p-3 text-[11.5px] leading-relaxed whitespace-pre-wrap text-[var(--fg2)]">
                    {rootContent}
                  </pre>
                )}
              </div>
            )}
          </>
        ) : (
          <div className="py-10 text-xs text-[var(--muted)]">载入中…</div>
        )}
      </section>
    </div>
  );
}
