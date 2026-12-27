import { useMemo, useState, type ReactNode } from "react";
import { Check, Clock, X } from "lucide-react";
import { api } from "../../../api";
import type { OpenWork, PrismReport, Proposal, SpineView } from "../../../types";
import { SourceBadge } from "../../icons/SourceIcons";
import { extractAnchorsFromText, isScopeVisible } from "../flightModel";

interface Props {
  view: SpineView | null;
  prism: PrismReport | null;
  activeScope: string;
  center: ReactNode;
  onMutated: () => void;
  onPreviewAnchor: (ref: string) => void;
  onHoverAnchors: (anchors: string[]) => void;
}

function isStale72h(ts: number): boolean {
  if (!ts) return false;
  const ms = ts > 1e12 ? ts : ts * 1000;
  return Date.now() - ms > 72 * 3600 * 1000;
}

export function CrownZoneView({
  view,
  prism,
  activeScope,
  center,
  onMutated,
  onPreviewAnchor,
  onHoverAnchors,
}: Props) {
  const [busyKey, setBusyKey] = useState("");
  const [err, setErr] = useState("");

  const activeWorks = useMemo(
    () => (view?.open_works || []).filter((w) => !w.status || w.status === "open" || w.status === "active"),
    [view?.open_works],
  );
  const proposals = view?.proposals || [];
  const openThreads = useMemo(
    () => (view?.threads || []).filter((t) => !t.status || t.status === "open"),
    [view?.threads],
  );

  async function markWorkDone(w: OpenWork) {
    setBusyKey(w.work_key);
    setErr("");
    try {
      await api.recordSpine("handoff", {
        work_key: w.work_key,
        domain: w.domain || "work",
        status: "done",
        summary: w.summary,
      });
      onMutated();
    } catch (e) {
      setErr(e instanceof Error ? e.message : "操作失败");
    } finally {
      setBusyKey("");
    }
  }

  async function resolveProposal(p: Proposal, verdict: "approve" | "reject") {
    setBusyKey(p.id);
    setErr("");
    try {
      await api.recordSpine("proposal", {
        target_id: p.id,
        verdict,
        expected_created_at: String(p.created_at),
      });
      onMutated();
    } catch (e) {
      setErr(e instanceof Error ? e.message : "操作失败");
    } finally {
      setBusyKey("");
    }
  }

  return (
    <div className="h-full max-w-[1360px] mx-auto px-5 grid grid-cols-1 md:grid-cols-[minmax(0,1fr)_224px_minmax(0,1fr)] gap-3 min-h-0">
      <section data-wing-scroll="1" className="h-full overflow-y-auto py-5 pr-2 min-w-0 space-y-2.5">
        <div className="specimen-wing-head">
          <span className="text-xs font-medium text-[var(--fg)]">进行中</span>
          <span className="orbit-mono text-[11px] text-[var(--muted)]">{activeWorks.length}</span>
        </div>
        {activeWorks.length === 0 && (
          <div className="py-10 text-center text-xs text-[var(--muted)]">无进行中交接</div>
        )}
        <div className="space-y-2">
          {activeWorks.map((w) => {
            const stale = isStale72h(w.updated_at);
            const refs = Array.from(
              new Set([...(w.anchors || []), ...(w.anchor ? [w.anchor] : []), ...extractAnchorsFromText(w.summary)]),
            );
            const vis = isScopeVisible(w.domain, "*", activeScope, view, prism);
            return (
              <div
                key={w.work_key}
                onMouseEnter={() => onHoverAnchors(refs)}
                onMouseLeave={() => onHoverAnchors([])}
                className={`group specimen-item near-rib ${vis ? "" : "isolated"}`}
              >
                <div className="flex items-start justify-between gap-2.5">
                  <div className="min-w-0 space-y-1">
                    <div className="flex items-center gap-1.5 text-[10.5px] orbit-mono text-[var(--muted)]">
                      <span className={`orbit-dot ${stale ? "warn" : ""}`} />
                      <span className="truncate">{w.work_key}</span>
                      {stale && (
                        <span className="inline-flex items-center gap-0.5 text-[var(--warn)]">
                          <Clock className="w-2.5 h-2.5" />72h+
                        </span>
                      )}
                    </div>
                    <div className="text-[12.5px] leading-relaxed text-[var(--fg)]">{w.summary}</div>
                    {w.next_step && (
                      <div className="text-[11px] text-[var(--fg2)] opacity-80">{w.next_step}</div>
                    )}
                  </div>
                  <div className="flex items-center gap-1 shrink-0">
                    {refs[0] && (
                      <button type="button" onClick={() => onPreviewAnchor(refs[0])} title={refs[0]} className="cursor-pointer">
                        <SourceBadge rawRef={refs[0]} size="sm" />
                      </button>
                    )}
                    <button
                      type="button"
                      disabled={busyKey === w.work_key}
                      onClick={() => markWorkDone(w)}
                      title="完成归档"
                      className="icon-btn w-6 h-6 opacity-45 group-hover:opacity-100"
                    >
                      <Check className="w-3.5 h-3.5 text-[var(--ok)]" />
                    </button>
                  </div>
                </div>
              </div>
            );
          })}
        </div>
      </section>

      {center}

      <section data-wing-scroll="1" className="h-full overflow-y-auto py-5 pl-2 min-w-0 space-y-4">
        <div className="space-y-2.5">
          <div className="specimen-wing-head">
            <span className="text-xs font-medium text-[var(--fg)]">提案</span>
            <span className="orbit-mono text-[11px] text-[var(--corona)]">{proposals.length}</span>
          </div>
          {err && <div className="text-[11px] text-[var(--bad)]">{err}</div>}
          {proposals.length === 0 && <div className="py-4 text-xs text-[var(--muted)]">无待批提案</div>}
          <div className="space-y-2">
            {proposals.map((p) => {
              const refs = Array.from(new Set([...(p.anchors || []), ...extractAnchorsFromText(p.summary)]));
              const vis = isScopeVisible(p.domain, "*", activeScope, view, prism);
              return (
                <div
                  key={p.id}
                  onMouseEnter={() => onHoverAnchors(refs)}
                  onMouseLeave={() => onHoverAnchors([])}
                  className={`specimen-item bud-rib space-y-2 ${vis ? "" : "isolated"}`}
                >
                  <div className="flex items-center justify-between gap-2 text-[10.5px] orbit-mono text-[var(--muted)]">
                    <span className="text-[var(--corona)]">{p.kind}</span>
                    <span>{p.domain}</span>
                  </div>
                  <div className="text-[12.5px] leading-relaxed text-[var(--fg)]">{p.summary}</div>
                  <div className="flex items-center justify-between gap-2 pt-0.5">
                    <div className="flex items-center gap-1">
                      {refs.slice(0, 3).map((r) => (
                        <button key={r} type="button" onClick={() => onPreviewAnchor(r)} title={r} className="cursor-pointer">
                          <SourceBadge rawRef={r} size="sm" />
                        </button>
                      ))}
                    </div>
                    <div className="flex items-center gap-1">
                      <button
                        type="button"
                        disabled={busyKey === p.id}
                        onClick={() => resolveProposal(p, "approve")}
                        className="icon-pill ok h-6 px-2 text-[11px]"
                      >
                        <Check className="w-3 h-3" />收纳
                      </button>
                      <button
                        type="button"
                        disabled={busyKey === p.id}
                        onClick={() => resolveProposal(p, "reject")}
                        className="icon-btn w-6 h-6"
                        title="驳回"
                      >
                        <X className="w-3.5 h-3.5" />
                      </button>
                    </div>
                  </div>
                </div>
              );
            })}
          </div>
        </div>

        {openThreads.length > 0 && (
          <div className="space-y-2">
            <div className="specimen-wing-head">
              <span className="text-xs font-medium text-[var(--fg2)]">挂念</span>
              <span className="orbit-mono text-[11px] text-[var(--muted)]">{openThreads.length}</span>
            </div>
            {openThreads.map((t) => (
              <div key={t.id} className="specimen-item far-rib space-y-1">
                <div className="text-[12.5px] leading-relaxed text-[var(--fg)]">{t.curiosity}</div>
                {t.falsify_if && (
                  <div className="text-[10.5px] orbit-mono text-[var(--muted)]">{t.falsify_if}</div>
                )}
              </div>
            ))}
          </div>
        )}
      </section>
    </div>
  );
}
