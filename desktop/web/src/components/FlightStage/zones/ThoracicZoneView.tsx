import { useMemo, useState, type ReactNode } from "react";
import { Plus, Trash2 } from "lucide-react";
import { api } from "../../../api";
import type { PrismReport, SlotRule, SpineView } from "../../../types";
import { SourceBadge } from "../../icons/SourceIcons";
import { isScopeVisible } from "../flightModel";

interface Props {
  view: SpineView | null;
  prism: PrismReport | null;
  activeScope: string;
  center: ReactNode;
  onMutated: () => void;
  onPreviewAnchor: (ref: string) => void;
  onHoverAnchors: (anchors: string[]) => void;
}

type RuleCat = "all" | "redline" | "intentional" | "pref";

export function ThoracicZoneView({
  view,
  prism,
  activeScope,
  center,
  onMutated,
  onPreviewAnchor,
  onHoverAnchors,
}: Props) {
  const [cat, setCat] = useState<RuleCat>("all");
  const [newText, setNewText] = useState("");
  const [newScope, setNewScope] = useState("*");
  const [busyKey, setBusyKey] = useState("");
  const [err, setErr] = useState("");

  const activeRules = useMemo(() => {
    const all = (view?.slot_rules || []).filter((r) => r.active);
    if (cat === "all") return all;
    if (cat === "redline") return all.filter((r) => r.category === "redline" || r.slot_key.toLowerCase().includes("redline"));
    if (cat === "intentional") return all.filter((r) => r.category === "intentional");
    return all.filter(
      (r) => r.category !== "redline" && r.category !== "intentional" && !r.slot_key.toLowerCase().includes("redline"),
    );
  }, [view?.slot_rules, cat]);

  const sortedMarks = useMemo(
    () => [...(view?.marks || [])].sort((a, b) => (b.effective_weight || 0) - (a.effective_weight || 0)),
    [view?.marks],
  );

  async function addRule(e: React.FormEvent) {
    e.preventDefault();
    const stmt = newText.trim();
    if (!stmt || !view) return;
    setBusyKey("add");
    setErr("");
    try {
      const c = cat === "redline" ? "redline" : cat === "intentional" ? "intentional" : "preference";
      await api.recordSpine("rule", {
        slot_key: `${c}.${Date.now().toString(36)}`,
        domain: view.default_domain || "work",
        category: c,
        scope_filter: newScope.trim() || "*",
        statement: stmt,
      });
      setNewText("");
      onMutated();
    } catch (e2) {
      setErr(e2 instanceof Error ? e2.message : "添加失败");
    } finally {
      setBusyKey("");
    }
  }

  async function retractRule(r: SlotRule) {
    setBusyKey(r.slot_key);
    setErr("");
    try {
      await api.recordSpine("retract", {
        target_id: `slot:${r.slot_key}`,
        reason: "retracted via spine view",
      });
      onMutated();
    } catch (e2) {
      setErr(e2 instanceof Error ? e2.message : "撤回失败");
    } finally {
      setBusyKey("");
    }
  }

  return (
    <div className="h-full max-w-[1360px] mx-auto px-5 grid grid-cols-1 md:grid-cols-[minmax(0,1fr)_224px_minmax(0,1fr)] gap-3 min-h-0">
      <section data-wing-scroll="1" className="h-full overflow-y-auto py-5 pr-2 min-w-0 space-y-3">
        <div className="specimen-wing-head">
          <span className="text-xs font-medium text-[var(--fg)]">护肋</span>
          <div className="nav-seg">
            {(
              [
                ["all", "全部"],
                ["redline", "红线"],
                ["intentional", "保留"],
                ["pref", "偏好"],
              ] as const
            ).map(([id, label]) => (
              <button
                key={id}
                type="button"
                onClick={() => setCat(id)}
                className={`nav-btn text-[11px] h-5 px-2 ${cat === id ? "active" : ""}`}
              >
                {label}
              </button>
            ))}
          </div>
        </div>

        <form onSubmit={addRule} className="flex items-center gap-1.5">
          <input
            value={newText}
            onChange={(e) => setNewText(e.target.value)}
            placeholder="新增规则…"
            className="flex-1 h-7 px-2.5 rounded-lg border border-[var(--line)] bg-[var(--surface)] text-xs text-[var(--fg)] focus:outline-none focus:border-[var(--accent)]"
          />
          <input
            value={newScope}
            onChange={(e) => setNewScope(e.target.value)}
            placeholder="*"
            className="w-16 h-7 px-2 rounded-lg border border-[var(--line)] bg-[var(--surface)] text-[10.5px] orbit-mono text-[var(--fg2)] focus:outline-none focus:border-[var(--accent)]"
          />
          <button
            type="submit"
            disabled={busyKey === "add" || !newText.trim()}
            className="icon-pill primary h-7 px-2 disabled:opacity-40"
          >
            <Plus className="w-3.5 h-3.5" />
          </button>
        </form>
        {err && <div className="text-[11px] text-[var(--bad)]">{err}</div>}

        <div className="space-y-2">
          {activeRules.length === 0 && <div className="py-8 text-center text-xs text-[var(--muted)]">无条目</div>}
          {activeRules.map((r) => {
            const refs = Array.from(new Set([...(r.anchors || []), ...(r.authority_anchor ? [r.authority_anchor] : [])]));
            const vis = isScopeVisible(r.domain, r.scope_filter, activeScope, view, prism);
            return (
              <div
                key={r.slot_key}
                onMouseEnter={() => onHoverAnchors(refs)}
                onMouseLeave={() => onHoverAnchors([])}
                className={`group specimen-item near-rib ${vis ? "" : "isolated"}`}
              >
                <div className="flex items-start justify-between gap-2.5">
                  <div className="min-w-0 space-y-1">
                    <div className="flex items-center gap-2 text-[10px] orbit-mono text-[var(--muted)]">
                      <span className={r.category === "redline" ? "text-[var(--fg)]" : ""}>{r.category}</span>
                      <span>{r.domain}</span>
                      {r.scope_filter && r.scope_filter !== "*" && <span>{r.scope_filter}</span>}
                    </div>
                    <div className="text-[12.5px] leading-relaxed text-[var(--fg)]">{r.statement}</div>
                  </div>
                  <div className="flex items-center gap-1 shrink-0">
                    {refs[0] && (
                      <button type="button" onClick={() => onPreviewAnchor(refs[0])} title={refs[0]} className="cursor-pointer">
                        <SourceBadge rawRef={refs[0]} size="sm" />
                      </button>
                    )}
                    <button
                      type="button"
                      disabled={busyKey === r.slot_key}
                      onClick={() => retractRule(r)}
                      title="撤回"
                      className="icon-btn w-6 h-6 opacity-0 group-hover:opacity-100"
                    >
                      <Trash2 className="w-3 h-3 text-[var(--bad)]" />
                    </button>
                  </div>
                </div>
              </div>
            );
          })}
        </div>
      </section>

      {center}

      <section data-wing-scroll="1" className="h-full overflow-y-auto py-5 pl-2 min-w-0 space-y-2.5">
        <div className="specimen-wing-head">
          <span className="text-xs font-medium text-[var(--fg)]">警惕</span>
          <span className="orbit-mono text-[11px] text-[var(--muted)]">{sortedMarks.length}</span>
        </div>
        {sortedMarks.length === 0 && <div className="py-10 text-center text-xs text-[var(--muted)]">无警惕印记</div>}
        <div className="space-y-2">
          {sortedMarks.map((m) => {
            const w = Math.max(0, Math.min(1, m.effective_weight || 0));
            const refs = m.anchors || [];
            return (
              <div
                key={m.trigger_key}
                onMouseEnter={() => onHoverAnchors(refs)}
                onMouseLeave={() => onHoverAnchors([])}
                style={{ opacity: 0.42 + 0.58 * w }}
                className="specimen-item far-rib space-y-1.5"
              >
                <div className="flex items-center justify-between gap-2 text-[10.5px] orbit-mono">
                  <span className="text-[var(--accent)] truncate">{m.trigger_key}</span>
                  <span className="text-[var(--muted)] shrink-0">
                    {w.toFixed(2)} · ×{m.hit_count}
                  </span>
                </div>
                <div className="text-[12.5px] leading-relaxed text-[var(--fg)]">{m.lesson}</div>
                <div className="flex items-center justify-between gap-2 pt-0.5">
                  <div className="w-24 orbit-bar">
                    <div
                      className="orbit-bar-fill"
                      style={{ width: `${Math.round(w * 100)}%`, background: "var(--accent)" }}
                    />
                  </div>
                  {refs[0] && (
                    <button type="button" onClick={() => onPreviewAnchor(refs[0])} title={refs[0]} className="cursor-pointer">
                      <SourceBadge rawRef={refs[0]} size="sm" />
                    </button>
                  )}
                </div>
              </div>
            );
          })}
        </div>
      </section>
    </div>
  );
}
