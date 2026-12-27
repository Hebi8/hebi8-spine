import { useState } from "react";
import { BookmarkPlus, X } from "lucide-react";
import { api, visibleDomainsForScope } from "../../api";
import type { SpineView } from "../../types";

interface Props {
  anchor: string;
  initialQuote: string;
  scope?: string;
  view: SpineView | null;
  onClose: () => void;
  onSaved: () => void;
}

const CAPS = { title: 58, decision: 175, quote: 85, statement: 135, extra: 300 };
const runeLen = (s: string) => Array.from(s).length;
const sliceRunes = (s: string, max: number) => Array.from(s).slice(0, max).join("");

export function DistillModal({ anchor, initialQuote, scope, view, onClose, onSaved }: Props) {
  const rawScope = (scope || "").trim();
  const cleanScope = rawScope && rawScope !== "workspace:general" ? rawScope : "";
  const allDomains = view?.domains || ["work", "life"];
  const visible = visibleDomainsForScope(cleanScope || "workspace:general", allDomains, view?.scope_visibility);
  const domains = visible.length > 0 ? visible : allDomains;
  const defaultDomain = domains.includes(view?.default_domain || "") ? (view?.default_domain || domains[0]) : (domains[0] || "work");
  const [kind, setKind] = useState<"note" | "rule">("note");
  const [domain, setDomain] = useState(defaultDomain);
  const [quote, setQuote] = useState(() => sliceRunes(initialQuote.trim(), CAPS.quote));
  const [title, setTitle] = useState("");
  const [decision, setDecision] = useState("");
  const [techWhy, setTechWhy] = useState("");
  const [slotKey, setSlotKey] = useState("");
  const [category, setCategory] = useState("preference");
  const [scopeFilter, setScopeFilter] = useState("*");
  const [statement, setStatement] = useState("");
  const [premise, setPremise] = useState("");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState("");

  async function submit(e: React.FormEvent) {
    e.preventDefault();
    setBusy(true);
    setErr("");
    try {
      const safeQuote = sliceRunes(quote.trim(), CAPS.quote);
      const cleanAnchor = anchor.trim();
      const extraFields: Record<string, string> = {
        ...(cleanAnchor ? { anchor: cleanAnchor } : {}),
        ...(cleanScope ? { scope: cleanScope } : {}),
      };
      if (kind === "note") {
        if (!title.trim() || !decision.trim()) {
          setErr("请填写标题和拍板结论");
          setBusy(false);
          return;
        }
        await api.recordSpine("note", {
          kind: "decision",
          domain,
          title: sliceRunes(title.trim(), CAPS.title),
          decision: sliceRunes(decision.trim(), CAPS.decision),
          tech_why: sliceRunes(techWhy.trim(), CAPS.extra),
          human_quote: safeQuote,
          ...extraFields,
        });
      } else {
        if (!slotKey.trim() || !statement.trim()) {
          setErr("请填写 slot_key 和规则陈述");
          setBusy(false);
          return;
        }
        await api.recordSpine("rule", {
          slot_key: slotKey.trim(),
          category,
          domain,
          scope_filter: scopeFilter.trim() || "*",
          statement: sliceRunes(statement.trim(), CAPS.statement),
          premise: sliceRunes(premise.trim(), CAPS.extra),
          human_quote: safeQuote,
          ...extraFields,
        });
      }
      onSaved();
      onClose();
    } catch (error) {
      setErr(error instanceof Error ? error.message : "提炼写入失败");
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="fixed inset-0 z-50 bg-[var(--scrim)] flex items-center justify-center p-4" onClick={onClose}>
      <form onSubmit={submit} onClick={(e) => e.stopPropagation()} className="w-full max-w-lg rounded-xl border border-[var(--line2)] bg-[var(--raised)] p-4 space-y-3 shadow-2xl text-xs">
        <div className="flex items-center justify-between gap-2">
          <div className="flex items-center gap-2 min-w-0">
            <BookmarkPlus className="w-4 h-4 text-[var(--corona)] shrink-0" />
            <span className="font-medium text-[var(--fg)]">提炼入 Spine</span>
            <span className="orbit-mono text-[10px] text-[var(--muted)] px-1.5 py-0.5 rounded border border-[var(--line)] bg-[var(--surface)] truncate" title={anchor}>{anchor}</span>
          </div>
          <button type="button" onClick={onClose} className="icon-btn w-6 h-6"><X className="w-3.5 h-3.5" /></button>
        </div>

        <div className="flex items-center gap-2">
          <div className="nav-seg">
            <button type="button" onClick={() => setKind("note")} className={`nav-btn py-1 text-[11px] ${kind === "note" ? "active" : ""}`}>决策便签 (note)</button>
            <button type="button" onClick={() => setKind("rule")} className={`nav-btn py-1 text-[11px] ${kind === "rule" ? "active" : ""}`}>槽位规则 (rule)</button>
          </div>
          <select value={domain} onChange={(e) => setDomain(e.target.value)} className="h-7 px-2 rounded-md border border-[var(--line)] bg-[var(--surface)] text-[11px]">
            {domains.map((d) => <option key={d} value={d}>{d}</option>)}
          </select>
        </div>

        {kind === "note" ? (
          <div className="space-y-2">
            <div className="relative">
              <input value={title} onChange={(e) => setTitle(e.target.value)} placeholder="便签标题 (必填)" className="w-full h-8 pl-2.5 pr-12 rounded-md border border-[var(--line)] bg-[var(--surface)] focus:outline-none focus:border-[var(--accent)]" />
              <span className={`absolute right-2 top-2 text-[10px] orbit-mono ${runeLen(title) > CAPS.title ? "text-[var(--bad)]" : "text-[var(--muted)]"}`}>{runeLen(title)}/{CAPS.title}</span>
            </div>
            <div className="relative">
              <input value={decision} onChange={(e) => setDecision(e.target.value)} placeholder="拍板结论 (必填)" className="w-full h-8 pl-2.5 pr-14 rounded-md border border-[var(--line)] bg-[var(--surface)] focus:outline-none focus:border-[var(--accent)]" />
              <span className={`absolute right-2 top-2 text-[10px] orbit-mono ${runeLen(decision) > CAPS.decision ? "text-[var(--bad)]" : "text-[var(--muted)]"}`}>{runeLen(decision)}/{CAPS.decision}</span>
            </div>
            <div className="relative">
              <input value={techWhy} onChange={(e) => setTechWhy(e.target.value)} placeholder="技术依据 / 取舍" className="w-full h-8 pl-2.5 pr-14 rounded-md border border-[var(--line)] bg-[var(--surface)] focus:outline-none focus:border-[var(--accent)]" />
              <span className={`absolute right-2 top-2 text-[10px] orbit-mono ${runeLen(techWhy) > CAPS.extra ? "text-[var(--bad)]" : "text-[var(--muted)]"}`}>{runeLen(techWhy)}/{CAPS.extra}</span>
            </div>
          </div>
        ) : (
          <div className="space-y-2">
            <div className="grid grid-cols-3 gap-2">
              <input value={slotKey} onChange={(e) => setSlotKey(e.target.value)} placeholder="slot_key" className="h-8 px-2.5 rounded-md border border-[var(--line)] bg-[var(--surface)] orbit-mono focus:outline-none focus:border-[var(--accent)]" />
              <select value={category} onChange={(e) => setCategory(e.target.value)} className="h-8 px-2 rounded-md border border-[var(--line)] bg-[var(--surface)]">
                <option value="preference">preference</option><option value="redline">redline</option><option value="intentional">intentional</option><option value="lexicon">lexicon</option>
              </select>
              <input value={scopeFilter} onChange={(e) => setScopeFilter(e.target.value)} placeholder="scope (*)" className="h-8 px-2.5 rounded-md border border-[var(--line)] bg-[var(--surface)] orbit-mono focus:outline-none focus:border-[var(--accent)]" />
            </div>
            <div className="relative">
              <input value={statement} onChange={(e) => setStatement(e.target.value)} placeholder="规则陈述 (必填)" className="w-full h-8 pl-2.5 pr-14 rounded-md border border-[var(--line)] bg-[var(--surface)] focus:outline-none focus:border-[var(--accent)]" />
              <span className={`absolute right-2 top-2 text-[10px] orbit-mono ${runeLen(statement) > CAPS.statement ? "text-[var(--bad)]" : "text-[var(--muted)]"}`}>{runeLen(statement)}/{CAPS.statement}</span>
            </div>
            <div className="relative">
              <input value={premise} onChange={(e) => setPremise(e.target.value)} placeholder="适用前提" className="w-full h-8 pl-2.5 pr-14 rounded-md border border-[var(--line)] bg-[var(--surface)] focus:outline-none focus:border-[var(--accent)]" />
              <span className={`absolute right-2 top-2 text-[10px] orbit-mono ${runeLen(premise) > CAPS.extra ? "text-[var(--bad)]" : "text-[var(--muted)]"}`}>{runeLen(premise)}/{CAPS.extra}</span>
            </div>
          </div>
        )}

        <div className="space-y-1">
          <div className="flex justify-between text-[10px] orbit-mono text-[var(--muted)]">
            <span>human_quote (原话摘录)</span>
            <span className={runeLen(quote) > CAPS.quote ? "text-[var(--bad)]" : ""}>{runeLen(quote)}/{CAPS.quote}</span>
          </div>
          <textarea value={quote} onChange={(e) => setQuote(e.target.value)} rows={2} placeholder="摘录原话" className="w-full p-2.5 rounded-md border border-[var(--line)] bg-[var(--surface)] text-[11px] leading-relaxed focus:outline-none focus:border-[var(--accent)]" />
        </div>

        {err && <div className="text-[11px] text-[var(--bad)]">{err}</div>}
        <div className="flex items-center justify-end gap-2 pt-1">
          <button type="button" onClick={onClose} className="icon-pill">取消</button>
          <button type="submit" disabled={busy} className="icon-pill primary">{busy ? "写入中…" : "确认写入 Spine"}</button>
        </div>
      </form>
    </div>
  );
}
