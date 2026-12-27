import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Play, Plus, RefreshCw, Save, X } from "lucide-react";
import { api } from "../../api";
import type { CompileResult, H8CNodeSummary, SpineSettings } from "../../types";
import { DeviceGlyph } from "../icons/SourceIcons";

interface Props {
  h8cNodes: H8CNodeSummary[];
  refreshTick: number;
  onChanged: () => void;
  onCompileResult: (res: CompileResult) => void;
}

interface SettingsForm {
  topology: string;
  sync_url: string;
  section1_max: number;
  section2_max: number;
  section3_max: number;
  redline_max: number;
  ignore_apps: string[];
  scope_visibility: Record<string, string[]>;
  scope_visibility_configured: boolean;
  visibilityDirty: boolean;
}

function parseSettings(raw: SpineSettings | null): SettingsForm {
  const b = (raw?.budgets || {}) as Record<string, unknown>;
  const sv = (raw?.scope_visibility || {}) as Record<string, string[]>;
  return {
    topology: String(raw?.topology || "local"),
    sync_url: String(raw?.sync_url || ""),
    section1_max: Number(b.section1_max) || 850,
    section2_max: Number(b.section2_max) || 850,
    section3_max: Number(b.section3_max) || 300,
    redline_max: Number(b.redline_max) || 500,
    ignore_apps: Array.isArray(raw?.ignore_apps) ? (raw.ignore_apps as string[]) : [],
    scope_visibility: sv && typeof sv === "object" ? sv : {},
    scope_visibility_configured: Boolean(raw?.scope_visibility_configured),
    visibilityDirty: false,
  };
}

function majorityVersion(nodes: H8CNodeSummary[]): string {
  const counts = new Map<string, number>();
  for (const n of nodes) if (n.version) counts.set(n.version, (counts.get(n.version) || 0) + 1);
  let best = "";
  let max = 0;
  for (const [v, c] of counts) if (c > max) { max = c; best = v; }
  return best;
}

export function GlobalStrategyPanel({ h8cNodes, refreshTick, onChanged, onCompileResult }: Props) {
  const [form, setForm] = useState<SettingsForm>(() => parseSettings(null));
  const [savedTopology, setSavedTopology] = useState<string>("local");
  const [loaded, setLoaded] = useState(false);
  const [newApp, setNewApp] = useState("");
  const [newPattern, setNewPattern] = useState("");
  const [busy, setBusy] = useState("");
  const [notice, setNotice] = useState("");
  const dirtyRef = useRef(false);
  const editVerRef = useRef(0);
  const reqGenRef = useRef(0);

  const loadSettings = useCallback(async () => {
    const startVer = editVerRef.current;
    const reqGen = ++reqGenRef.current;
    const raw = await api.getSpineSettings().catch(() => null);
    if (!raw || reqGen !== reqGenRef.current) return;
    setLoaded(true);
    setSavedTopology(String(raw.topology || "local"));
    if (dirtyRef.current || editVerRef.current !== startVer) return;
    setForm(parseSettings(raw));
  }, []);

  useEffect(() => { loadSettings(); }, [loadSettings, refreshTick]);

  const updateForm = (fn: (prev: SettingsForm) => SettingsForm) => {
    dirtyRef.current = true;
    editVerRef.current += 1;
    setForm(fn);
  };

  const expectedVer = useMemo(() => majorityVersion(h8cNodes), [h8cNodes]);

  const seedVis = (prev: SettingsForm) =>
    !prev.scope_visibility_configured && !prev.visibilityDirty && Object.keys(prev.scope_visibility).length === 0
      ? { "repo:*": ["work"] } : prev.scope_visibility;

  async function saveSettings() {
    if (!loaded) return;
    const url = form.sync_url.trim();
    if (url) {
      try {
        const u = new URL(url);
        if ((u.protocol !== "http:" && u.protocol !== "https:") || !u.host) throw new Error("bad");
      } catch { setNotice("sync_url 须为有效的 http:// 或 https:// 地址"); return; }
    }
    const saveVer = editVerRef.current;
    setBusy("save"); setNotice("");
    try {
      const payload: SpineSettings = {
        topology: form.topology, sync_url: url, ignore_apps: form.ignore_apps,
        budgets: { section1_max: form.section1_max, section2_max: form.section2_max, section3_max: form.section3_max, redline_max: form.redline_max },
      };
      if (form.scope_visibility_configured || form.visibilityDirty) payload.scope_visibility = form.scope_visibility;
      const saved = await api.saveSpineSettings(payload);
      reqGenRef.current += 1;
      setSavedTopology(String(saved.topology || "local"));
      if (editVerRef.current === saveVer) {
        dirtyRef.current = false;
        setForm(parseSettings(saved));
      }
      setNotice("全局策略已保存"); onChanged();
    } catch (err) { setNotice(err instanceof Error ? err.message : "保存失败"); }
    finally { setBusy(""); }
  }

  async function runAction(kind: "refresh" | "sync" | "dry") {
    setBusy(kind); setNotice("");
    try {
      if (kind === "refresh") { await api.refreshH8C(); setNotice("网格已刷新"); onChanged(); }
      else if (kind === "sync") { await api.syncSpine(); setNotice("账本同步完成"); onChanged(); }
      else onCompileResult(await api.compileSpine({ dry_run: true, ignore_quiet_window: true }));
    } catch (err) { setNotice(err instanceof Error ? err.message : "执行失败"); }
    finally { setBusy(""); }
  }

  function toggleDomain(pattern: string, dom: "work" | "life") {
    updateForm((prev) => {
      const base = seedVis(prev);
      const cur = base[pattern] || [];
      return { ...prev, visibilityDirty: true, scope_visibility: { ...base, [pattern]: cur.includes(dom) ? cur.filter((d) => d !== dom) : [...cur, dom] } };
    });
  }

  function addIgnoreApp() {
    const v = newApp.trim();
    if (!v || form.ignore_apps.includes(v)) return;
    updateForm((prev) => ({ ...prev, ignore_apps: [...prev.ignore_apps, v] }));
    setNewApp("");
  }

  function addScopePattern() {
    const p = newPattern.trim();
    if (!p || form.scope_visibility[p]) return;
    updateForm((prev) => ({ ...prev, visibilityDirty: true, scope_visibility: { ...seedVis(prev), [p]: ["work"] } }));
    setNewPattern("");
  }

  const isHubEdge = savedTopology.toLowerCase() === "hub-edge";

  return (
    <div className="space-y-4">
      <section className="orbit-panel space-y-3">
        <div className="orbit-panel-head mb-0.5">
          <span className="text-[var(--fg2)]">H8C 多节点网格</span>
          <div className="flex items-center gap-1.5">
            <button type="button" disabled={busy !== ""} onClick={() => runAction("refresh")} className="icon-pill h-6 px-2 text-[11px]"><RefreshCw className={`w-3 h-3 ${busy === "refresh" ? "animate-spin" : ""}`} />刷新网格</button>
            <button type="button" disabled={busy !== ""} onClick={() => runAction("sync")} className="icon-pill h-6 px-2 text-[11px]">{isHubEdge ? "同步 Hub" : "同步账本"}</button>
            <button type="button" disabled={busy !== ""} onClick={() => runAction("dry")} className="icon-pill primary h-6 px-2 text-[11px]"><Play className="w-3 h-3" />{isHubEdge ? "预检同步" : "试编译"}</button>
          </div>
        </div>
        <div className="grid grid-cols-2 sm:grid-cols-3 gap-2">
          {h8cNodes.map((n) => {
            const drift = Boolean(expectedVer && n.version && n.version !== expectedVer);
            return (
              <div key={n.id || n.name} className="rounded-lg border border-[var(--line)] bg-[var(--surface)] px-2.5 py-2 space-y-1">
                <div className="flex items-center justify-between gap-1 text-[11.5px]">
                  <span className="inline-flex items-center gap-1.5 min-w-0 text-[var(--fg)]"><DeviceGlyph name={n.name || n.id} size={12} /><span className="truncate">{n.name || n.id}</span></span>
                  <span className={`orbit-dot ${n.online ? "" : "off"}`} />
                </div>
                <div className="flex items-center justify-between gap-1 text-[10px] orbit-mono text-[var(--muted)]">
                  <span className="inline-flex items-center gap-1">{n.archive && <span className="rounded border border-[var(--accent-line)] px-1 text-[9px] text-[var(--accent)]">ARC</span>}{n.version && <span className={drift ? "text-[var(--warn)]" : ""}>{n.version}</span>}</span>
                  <span>{n.sessions || 0}</span>
                </div>
              </div>
            );
          })}
          {h8cNodes.length === 0 && <div className="col-span-full py-3 text-center text-[11px] text-[var(--muted)]">无在线 H8C 节点</div>}
        </div>
      </section>

      <section className="orbit-panel space-y-3 text-xs">
        <div className="orbit-panel-head mb-0.5">
          <span className="text-[var(--fg2)]">开局预算与场域隔离</span>
          <div className="flex items-center gap-2">
            {notice && <span className="text-[10.5px] text-[var(--ok)]">{notice}</span>}
            <button type="button" disabled={!loaded || busy === "save"} onClick={saveSettings} className="icon-pill primary h-6 px-2.5 text-[11px] disabled:opacity-40"><Save className="w-3 h-3" />保存</button>
          </div>
        </div>
        <div className="flex items-center gap-2">
          <div className="nav-seg p-0.5 shrink-0">
            {(["local", "hub-edge"] as const).map((t) => (
              <button key={t} type="button" onClick={() => updateForm((p) => ({ ...p, topology: t }))} className={`nav-btn py-0.5 px-2 text-[10.5px] orbit-mono ${form.topology === t ? "active" : ""}`}>{t}</button>
            ))}
          </div>
          <input value={form.sync_url} onChange={(e) => updateForm((p) => ({ ...p, sync_url: e.target.value }))} placeholder="sync_url (hub-edge)" className="flex-1 h-7 px-2.5 rounded-md border border-[var(--line)] bg-[var(--surface)] orbit-mono text-[11px] focus:outline-none focus:border-[var(--accent)]" />
        </div>
        <div className="grid grid-cols-4 gap-2">
          {([["section1_max", "S1"], ["section2_max", "S2"], ["section3_max", "S3"], ["redline_max", "红线"]] as const).map(([key, label]) => (
            <label key={key} className="block space-y-1">
              <span className="text-[10px] orbit-mono text-[var(--muted)]">{label}</span>
              <input type="number" min={1} value={form[key]} onChange={(e) => updateForm((p) => ({ ...p, [key]: Number(e.target.value) || 0 }))} className="w-full h-7 px-2 rounded-md border border-[var(--line)] bg-[var(--surface)] orbit-mono text-[11px] focus:outline-none focus:border-[var(--accent)]" />
            </label>
          ))}
        </div>
        <div className="flex items-center gap-1.5 flex-wrap">
          <span className="text-[10.5px] text-[var(--muted)]">ignore_apps</span>
          {form.ignore_apps.map((app) => (
            <span key={app} className="inline-flex items-center gap-1 rounded border border-[var(--line)] bg-[var(--surface)] px-1.5 py-0.5 text-[10.5px] orbit-mono text-[var(--fg2)]">
              {app}<button type="button" onClick={() => updateForm((p) => ({ ...p, ignore_apps: p.ignore_apps.filter((x) => x !== app) }))} className="text-[var(--muted)] hover:text-[var(--bad)] cursor-pointer"><X className="w-2.5 h-2.5" /></button>
            </span>
          ))}
          <input value={newApp} onChange={(e) => setNewApp(e.target.value)} onKeyDown={(e) => { if (e.key === "Enter") { e.preventDefault(); addIgnoreApp(); } }} placeholder="+ app" className="w-20 h-6 px-1.5 rounded border border-[var(--line)] bg-[var(--bg)] orbit-mono text-[10.5px]" />
        </div>
        <div className="space-y-1.5 pt-1 border-t border-[var(--line)]">
          <div className="flex items-center justify-between text-[10.5px] text-[var(--muted)]">
            <span>scope_visibility {form.scope_visibility_configured ? "" : "(未配置·保持默认隔离)"}</span>
            <div className="flex items-center gap-1">
              <input value={newPattern} onChange={(e) => setNewPattern(e.target.value)} placeholder="repo:*" className="w-24 h-6 px-1.5 rounded border border-[var(--line)] bg-[var(--bg)] orbit-mono text-[10.5px]" />
              <button type="button" onClick={addScopePattern} className="icon-btn w-6 h-6"><Plus className="w-3 h-3" /></button>
            </div>
          </div>
          {Object.entries(form.scope_visibility).map(([pattern, doms]) => (
            <div key={pattern} className="flex items-center justify-between gap-2 rounded-md border border-[var(--line)] bg-[var(--surface)] px-2 py-1 text-[11px]">
              <span className="orbit-mono text-[var(--fg2)] truncate">{pattern}</span>
              <div className="flex items-center gap-1 shrink-0">
                {(["work", "life"] as const).map((d) => {
                  const on = Array.isArray(doms) && doms.includes(d);
                  return (
                    <button key={d} type="button" onClick={() => toggleDomain(pattern, d)} className={`px-1.5 py-0.5 rounded border text-[10px] orbit-mono cursor-pointer ${on ? (d === "life" ? "border-[var(--corona-line)] bg-[var(--corona-bg)] text-[var(--corona)]" : "border-[var(--accent-line)] bg-[var(--accent-bg)] text-[var(--accent)]") : "border-[var(--line)] text-[var(--faint)]"}`}>{d}</button>
                  );
                })}
              </div>
            </div>
          ))}
        </div>
      </section>
    </div>
  );
}
