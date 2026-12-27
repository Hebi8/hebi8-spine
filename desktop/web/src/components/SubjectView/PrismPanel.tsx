import { useEffect, useMemo, useState } from "react";
import { Check, Code2, Copy, Lock, Scissors, ShieldOff } from "lucide-react";
import { api } from "../../api";
import type { PrismItem, PrismReport } from "../../types";
import { prismBucketTotals } from "../icons/sourceParser";

interface Props {
  refreshTick: number;
  knownScopes: string[];
}

type StatusFilter = "all" | "locked" | "included" | "isolated" | "clipped";

function statusIcon(status: string) {
  if (status === "pinned_never_clipped") return <Lock className="w-3 h-3 text-[var(--steel)] shrink-0" />;
  if (status === "included") return <Check className="w-3 h-3 text-[var(--ok)] shrink-0" />;
  if (status === "domain_isolated" || status === "scope_filtered") {
    return <ShieldOff className="w-3 h-3 text-[var(--muted)] shrink-0" />;
  }
  if (status === "budget_folded") return <Scissors className="w-3 h-3 text-[var(--corona)] shrink-0" />;
  return <span className="w-2 h-2 rounded-full bg-[var(--faint)] shrink-0" />;
}

export function PrismPanel({ refreshTick, knownScopes }: Props) {
  const [scope, setScope] = useState("workspace:general");
  const [customScope, setCustomScope] = useState("");
  const [mode, setMode] = useState<"interactive" | "worker">("interactive");
  const [report, setReport] = useState<PrismReport | null>(null);
  const [filter, setFilter] = useState<StatusFilter>("all");
  const [showXml, setShowXml] = useState(false);
  const [copied, setCopied] = useState<"" | "cur" | "worker">("");
  const [error, setError] = useState("");

  const [loading, setLoading] = useState(false);

  const scopeChips = useMemo(() => {
    const base = ["workspace:general", ...knownScopes.filter((s) => s.startsWith("repo:"))];
    return Array.from(new Set(base)).slice(0, 5);
  }, [knownScopes]);

  useEffect(() => {
    let cancelled = false;
    setLoading(true);
    setReport(null);
    setError("");
    api
      .getSpinePrism({ scope, mode })
      .then((rep) => {
        if (!cancelled) setReport(rep);
      })
      .catch((e) => {
        if (!cancelled) {
          setReport(null);
          setError(e instanceof Error ? e.message : "棱镜读取失败");
        }
      })
      .finally(() => {
        if (!cancelled) setLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, [scope, mode, refreshTick]);

  const counts = useMemo(() => prismBucketTotals(report?.items || []), [report?.items]);

  const visibleItems = useMemo(() => {
    const items: PrismItem[] = report?.items || [];
    if (filter === "all") return items.filter((i) => i.status !== "inactive");
    if (filter === "locked") return items.filter((i) => i.status === "pinned_never_clipped");
    if (filter === "included") return items.filter((i) => i.status === "included");
    if (filter === "isolated") return items.filter((i) => i.status === "domain_isolated" || i.status === "scope_filtered");
    return items.filter((i) => i.status === "budget_folded");
  }, [report?.items, filter]);

  async function copyXml(targetMode: "cur" | "worker") {
    if (loading) return;
    try {
      const xml =
        targetMode === "worker" && mode !== "worker"
          ? (await api.getSpinePrism({ scope, mode: "worker" })).xml
          : report?.xml || "";
      if (!xml) return;
      await navigator.clipboard?.writeText(xml);
      setCopied(targetMode);
      setTimeout(() => setCopied(""), 1600);
    } catch {
      // ignore clipboard errors
    }
  }

  return (
    <div className="orbit-panel space-y-3">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <span className="text-xs font-medium text-[var(--fg2)]">注入棱镜</span>
        <div className="flex items-center gap-1">
          <div className="nav-seg">
            {(["interactive", "worker"] as const).map((m) => (
              <button
                key={m}
                type="button"
                onClick={() => setMode(m)}
                className={`nav-btn text-[11px] px-2.5 py-0.5 ${mode === m ? "active" : ""}`}
              >
                {m}
              </button>
            ))}
          </div>
          <button
            type="button"
            onClick={() => setShowXml((v) => !v)}
            className={`icon-btn ${showXml ? "active" : ""}`}
            title="查看原始 XML"
          >
            <Code2 className="w-3.5 h-3.5" />
          </button>
        </div>
      </div>

      <div className="flex flex-wrap items-center gap-1.5">
        {scopeChips.map((s) => (
          <button
            key={s}
            type="button"
            onClick={() => setScope(s)}
            className={`icon-pill h-6 px-2 text-[10.5px] orbit-mono ${scope === s ? "active" : ""}`}
          >
            {s}
          </button>
        ))}
        <form
          onSubmit={(e) => {
            e.preventDefault();
            if (customScope.trim()) setScope(customScope.trim());
          }}
        >
          <input
            value={customScope}
            onChange={(e) => setCustomScope(e.target.value)}
            placeholder="repo:…"
            className="h-6 w-28 px-2 rounded-md border border-[var(--line)] bg-[var(--surface)] text-[10.5px] orbit-mono text-[var(--fg)] focus:outline-none focus:border-[var(--accent)]"
          />
        </form>
      </div>

      {error && <div className="text-[11px] text-[var(--bad)]">{error}</div>}

      <div className="rounded-xl border border-[var(--line)] bg-[var(--surface)] p-3 space-y-2.5">
        {(report?.sections || []).map((sec) => {
          const pct = sec.budget > 0 ? Math.min(100, Math.round((sec.estimated_tokens / sec.budget) * 100)) : 0;
          const over = sec.estimated_tokens > sec.budget;
          const color = sec.id === "S1" ? "var(--steel)" : sec.id === "S2" ? "var(--ok)" : "var(--accent)";
          return (
            <div key={sec.id} className="space-y-1">
              <div className="flex items-center justify-between text-[10.5px] orbit-mono">
                <span className="text-[var(--fg2)]">{sec.id}</span>
                <span className={over ? "text-[var(--corona)]" : "text-[var(--muted)]"}>
                  {sec.estimated_tokens} / {sec.budget}
                </span>
              </div>
              <div className="relative h-2 rounded-full bg-[var(--bg)] overflow-hidden">
                <div
                  className="h-full rounded-full transition-all"
                  style={{ width: `${pct}%`, background: over ? "var(--corona)" : color }}
                />
                {sec.id === "S2" && report?.budgets?.redline_max ? (
                  <span
                    title={`redline_max: ${report.budgets.redline_max}`}
                    className="absolute top-0 bottom-0 w-0.5 bg-[var(--corona)]/80"
                    style={{ left: `${Math.min(98, Math.round((report.budgets.redline_max / Math.max(1, sec.budget)) * 100))}%` }}
                  />
                ) : null}
              </div>
            </div>
          );
        })}
      </div>

      <div className="flex flex-wrap items-center gap-1.5">
        {(
          [
            { id: "all", label: "全部", n: counts.locked + counts.included + counts.isolated + counts.clipped },
            { id: "locked", label: "锁定", n: counts.locked },
            { id: "included", label: "纳入", n: counts.included },
            { id: "isolated", label: "隔离", n: counts.isolated },
            { id: "clipped", label: "裁剪", n: counts.clipped },
          ] as const
        ).map((f) => (
          <button
            key={f.id}
            type="button"
            onClick={() => setFilter(f.id)}
            className={`icon-pill h-6 px-2 text-[10.5px] ${filter === f.id ? "active" : ""}`}
          >
            {f.label} <span className="orbit-mono">{f.n}</span>
          </button>
        ))}
      </div>

      <div className="space-y-1 max-h-60 overflow-y-auto">
        {visibleItems.map((it) => (
          <div
            key={`${it.kind}-${it.id}`}
            title={it.title}
            className={`flex items-center gap-2 rounded-lg border px-2.5 py-1.5 text-[11px] ${
              it.status === "budget_folded"
                ? "border-[var(--corona)]/50 border-dashed bg-[var(--corona-bg)] text-[var(--corona)]"
                : it.status === "domain_isolated" || it.status === "scope_filtered"
                  ? "border-[var(--line)] border-dashed bg-[var(--surface)] opacity-55 text-[var(--muted)]"
                  : "border-[var(--line)] bg-[var(--surface)] text-[var(--fg2)]"
            }`}
          >
            {statusIcon(it.status)}
            <span className="truncate">{it.title}</span>
          </div>
        ))}
      </div>

      {showXml && (
        <div className="space-y-2 pt-2 border-t border-[var(--line)]">
          <div className="flex items-center justify-end gap-1.5">
            <button type="button" disabled={loading} onClick={() => copyXml("cur")} className="icon-pill h-6 px-2 text-[10.5px] disabled:opacity-40">
              {copied === "cur" ? <Check className="w-3 h-3 text-[var(--ok)]" /> : <Copy className="w-3 h-3" />}
              复制 XML
            </button>
            <button type="button" disabled={loading} onClick={() => copyXml("worker")} className="icon-pill h-6 px-2 text-[10.5px] disabled:opacity-40">
              {copied === "worker" ? <Check className="w-3 h-3 text-[var(--ok)]" /> : <Copy className="w-3 h-3" />}
              复制 worker
            </button>
          </div>
          <pre className="rounded-lg border border-[var(--line)] bg-[var(--bg)] p-2.5 text-[10.5px] orbit-mono whitespace-pre-wrap max-h-56 overflow-y-auto text-[var(--fg2)]">
            {loading ? "…" : report?.xml || "—"}
          </pre>
        </div>
      )}
    </div>
  );
}
