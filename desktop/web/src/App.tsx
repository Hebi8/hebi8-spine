import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Check, Code2, Copy, GitBranch, LogOut, Play, Plug, RefreshCw, Sparkles } from "lucide-react";
import {
  UnauthorizedError, api, connectLiveSocket, consumeUrlBootstrapIfPresent, logoutSession, setStoredToken,
} from "./api";
import type { Account, CompileResult, H8CNodeSummary, H8CStatus, PrismReport, SpineView, WebChatPluginStatus } from "./types";
import { AuthGate } from "./components/AuthGate";
import { FlightModals } from "./components/FlightStage/FlightModals";
import { FlightWorkspace } from "./components/FlightStage/FlightWorkspace";
import { BONE_ZONES, deriveLiveMetabolism, type MetabolicState } from "./components/FlightStage/flightModel";
import { SpineMark } from "./components/icons/SourceIcons";

type PreviewOverride = "live" | MetabolicState;

const OVERRIDE_CYCLE: Array<{ id: PreviewOverride; label: string }> = [
  { id: "live", label: "实况" },
  { id: "collecting", label: "试·收集" },
  { id: "compiling", label: "试·整理" },
  { id: "growing", label: "试·生长" },
];

const IS_PREVIEW = typeof window !== "undefined" && new URLSearchParams(window.location.search).get("preview") === "1";

export function App() {
  const [authReady, setAuthReady] = useState<boolean | null>(null);
  const [activeZone, setActiveZone] = useState<number>(2);
  const [zoneRequest, setZoneRequest] = useState<{ zone: number; seq: number }>({ zone: 2, seq: 0 });
  const [stepRequest, setStepRequest] = useState<{ delta: number; seq: number }>({ delta: 0, seq: 0 });
  const [activeScope, setActiveScope] = useState<string>("workspace:general");
  const [prismOpen, setPrismOpen] = useState(false);
  const [accessOpen, setAccessOpen] = useState(false);
  const [topoOpen, setTopoOpen] = useState(false);

  const [accounts, setAccounts] = useState<Account[]>([]);
  const [webchatPlugin, setWebchatPlugin] = useState<WebChatPluginStatus | null>(null);
  const [spineView, setSpineView] = useState<SpineView | null>(null);
  const [prism, setPrism] = useState<PrismReport | null>(null);
  const [savedTopology, setSavedTopology] = useState<string>("local");
  const [h8cStatus, setH8cStatus] = useState<H8CStatus | null>(null);
  const [h8cNodes, setH8cNodes] = useState<H8CNodeSummary[]>([]);
  const [h8cOnline, setH8cOnline] = useState(false);
  const [refreshTick, setRefreshTick] = useState(0);
  const [pullBusy, setPullBusy] = useState(false);
  const [compileBusy, setCompileBusy] = useState(false);
  const [copiedPair, setCopiedPair] = useState(false);
  const [compileModal, setCompileModal] = useState<CompileResult | null>(null);
  const [growthUntilMs, setGrowthUntilMs] = useState(0);
  const [nowMs, setNowMs] = useState(() => Date.now());
  const [overrideMode, setOverrideMode] = useState<PreviewOverride>("live");
  const [toast, setToast] = useState("");

  const loadGenRef = useRef(0);
  const appliedGenRef = useRef(0);
  const prevRevRef = useRef<number | null>(null);

  const requestZoneJump = useCallback((z: number) => {
    const clamped = Math.max(0, Math.min(BONE_ZONES.length - 1, z));
    setActiveZone(clamped);
    setZoneRequest((cur) => ({ zone: clamped, seq: cur.seq + 1 }));
  }, []);

  const flash = useCallback((msg: string) => {
    setToast(msg);
    window.setTimeout(() => setToast((cur) => (cur === msg ? "" : cur)), 2400);
  }, []);

  const triggerGrowthPulse = useCallback(() => {
    setGrowthUntilMs(Date.now() + 3000);
    setNowMs(Date.now());
    window.setTimeout(() => setNowMs(Date.now()), 3050);
  }, []);

  const loadGlobalData = useCallback(async (): Promise<SpineView | null> => {
    const reqId = ++loadGenRef.current;
    try {
      const [accts, view, h8c, mesh, settings, plugin] = await Promise.all([
        api.listAccounts(),
        api.getSpineView(),
        api.getH8CStatus().then((st) => ({ ok: true as const, st }), () => ({ ok: false as const, st: null })),
        api.listH8CSessions({ limit: 1 }).catch(() => null),
        api.getSpineSettings().catch(() => null),
        api.getWebChatPluginStatus().catch(() => null),
      ]);
      if (reqId < appliedGenRef.current) return null;
      appliedGenRef.current = reqId;
      if (prevRevRef.current !== null && view.snapshot_rev !== prevRevRef.current) triggerGrowthPulse();
      prevRevRef.current = view.snapshot_rev;
      setAccounts(accts);
      setSpineView(view);
      setWebchatPlugin(plugin);
      if (settings) setSavedTopology(String(settings.topology || "local"));
      setH8cOnline(h8c.ok);
      setH8cStatus(h8c.st);
      setH8cNodes(Array.isArray(mesh?.nodes) ? mesh.nodes : []);
      setRefreshTick((n) => n + 1);
      return view;
    } catch (err) {
      if (err instanceof UnauthorizedError) setAuthReady(false);
      return null;
    }
  }, [triggerGrowthPulse]);

  useEffect(() => {
    consumeUrlBootstrapIfPresent().then((ok) => setAuthReady(ok)).catch(() => setAuthReady(false));
  }, []);

  useEffect(() => {
    if (!authReady) return;
    loadGlobalData();
    return connectLiveSocket(() => loadGlobalData(), () => setAuthReady(false));
  }, [authReady, loadGlobalData]);

  useEffect(() => {
    if (!authReady) return;
    let cancelled = false;
    api.getSpinePrism({ scope: activeScope, mode: "interactive" })
      .then((rep) => { if (!cancelled) setPrism(rep); })
      .catch(() => { if (!cancelled) setPrism(null); });
    return () => { cancelled = true; };
  }, [authReady, activeScope, refreshTick]);

  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && e.key === ",") { e.preventDefault(); setAccessOpen((v) => !v); return; }
      if (e.key === "Escape") { setAccessOpen(false); setPrismOpen(false); setTopoOpen(false); setCompileModal(null); return; }
      const tag = (e.target as HTMLElement | null)?.tagName;
      if (tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT") return;
      if (e.key === "ArrowDown") { e.preventDefault(); setStepRequest((c) => ({ delta: 1, seq: c.seq + 1 })); }
      else if (e.key === "ArrowUp") { e.preventDefault(); setStepRequest((c) => ({ delta: -1, seq: c.seq + 1 })); }
      else if (e.key >= "1" && e.key <= "5") requestZoneJump(Number(e.key) - 1);
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [requestZoneJump]);

  const knownScopes = useMemo(() => {
    const out = new Set<string>(["workspace:general", "life:companion"]);
    for (const k of Object.keys(spineView?.scope_visibility || {})) out.add(k);
    for (const r of spineView?.slot_rules || []) {
      if (r.scope_filter && r.scope_filter !== "*") out.add(r.scope_filter.replace(/\*$/, ""));
    }
    return Array.from(out);
  }, [spineView?.scope_visibility, spineView?.slot_rules]);

  if (authReady === null) return <div className="h-screen flex items-center justify-center bg-[var(--bg)] text-xs text-[var(--muted)]">连接中…</div>;
  if (!authReady) return <AuthGate onAuthenticated={() => setAuthReady(true)} />;

  const liveMeta = deriveLiveMetabolism(null, spineView, pullBusy, compileBusy, growthUntilMs, nowMs);
  const metabolism: MetabolicState = overrideMode === "live" ? liveMeta : overrideMode;
  const metaLabel = metabolism === "collecting" ? "收集" : metabolism === "compiling" ? "整理" : metabolism === "growing" ? "更新" : "";
  const overrideLabel = OVERRIDE_CYCLE.find((o) => o.id === overrideMode)?.label || "实况";

  async function handleCopyPairing() {
    try {
      const info = await api.getPairing();
      await navigator.clipboard?.writeText(JSON.stringify({ endpoint: info.endpoint, token: info.token }));
      setCopiedPair(true);
      window.setTimeout(() => setCopiedPair(false), 1600);
    } catch (err) { flash(err instanceof Error ? err.message : "复制配对失败"); }
  }

  async function handleRefreshOrPull() {
    setPullBusy(true);
    try {
      if (webchatPlugin?.installed && webchatPlugin?.daemon_online) {
        const res = await api.runWebChatPluginAction({ action: "pull" });
        const delivered = typeof res.delivered === "number" ? res.delivered : 0;
        flash(delivered > 0 ? `已拉取 ${delivered}` : "已刷新");
      } else if (h8cOnline) {
        await api.refreshH8C().catch(() => null);
        flash("已刷新");
      } else {
        flash("已刷新");
      }
      await loadGlobalData();
    } catch (err) { flash(err instanceof Error ? err.message : "刷新失败"); }
    finally { setPullBusy(false); }
  }

  async function handleCompile() {
    setCompileBusy(true);
    try {
      const res = await api.compileSpine({ ignore_quiet_window: true });
      setCompileModal(res);
      triggerGrowthPulse();
      await loadGlobalData();
    } catch (err) { flash(err instanceof Error ? err.message : "编译失败"); }
    finally { setCompileBusy(false); }
  }

  async function handleLogout() {
    try { await logoutSession(); setAuthReady(false); }
    catch (err) {
      if (err instanceof UnauthorizedError) { setStoredToken(""); setAuthReady(false); return; }
      flash(err instanceof Error ? err.message : "登出失败");
    }
  }

  return (
    <div className="relative h-screen flex flex-col bg-transparent text-[var(--fg)] overflow-hidden">
      <header className="swc-topbar relative z-20 shrink-0 flex items-center justify-between gap-3 select-none">
        <div className="flex items-center gap-3 min-w-0">
          <span className="inline-flex items-center gap-1.5 font-semibold text-[13px] tracking-tight">
            <SpineMark size={17} />
            Spine
          </span>
          <nav className="nav-seg">
            {BONE_ZONES.map((z) => (
              <button key={z.id} type="button" onClick={() => requestZoneJump(z.index)} className={`nav-btn ${activeZone === z.index ? "active" : ""}`}>
                {z.label}
                {z.index === 0 && (spineView?.proposals?.length || 0) > 0 && <span className="w-1.5 h-1.5 rounded-full bg-[var(--corona)]" />}
              </button>
            ))}
          </nav>
          <select
            value={activeScope}
            onChange={(e) => setActiveScope(e.target.value)}
            title="场域透镜"
            className="h-6.5 max-w-[180px] rounded-full border border-[var(--line)] bg-[var(--bg)]/80 px-2.5 text-[11px] orbit-mono text-[var(--fg2)] focus:outline-none focus:border-[var(--accent)] cursor-pointer"
          >
            {knownScopes.map((s) => <option key={s} value={s}>{s === "workspace:general" ? "通用 *" : s}</option>)}
          </select>
          <button type="button" onClick={() => setPrismOpen((v) => !v)} className={`icon-btn ${prismOpen ? "active" : ""}`} title="开场棱镜">
            <Code2 className="w-3.5 h-3.5" />
          </button>
          {toast && <span className="text-[11px] text-[var(--ok)] truncate">{toast}</span>}
        </div>

        <div className="flex items-center gap-1.5">
          {metaLabel ? (
            <span className="inline-flex items-center gap-1.5 px-2 py-0.5 rounded-full bg-[var(--accent-bg)] border border-[var(--accent-line)] text-[10.5px] orbit-mono text-[var(--accent)]">
              <span className={`orbit-dot ${metabolism === "growing" ? "corona" : ""} animate-pulse`} />
              {metaLabel}
            </span>
          ) : (
            <span className="orbit-mono text-[10.5px] text-[var(--muted)] px-1.5">rev {spineView?.snapshot_rev ?? 0}</span>
          )}
          {IS_PREVIEW && (
            <button
              type="button"
              onClick={() => setOverrideMode(OVERRIDE_CYCLE[(OVERRIDE_CYCLE.findIndex((o) => o.id === overrideMode) + 1) % OVERRIDE_CYCLE.length].id)}
              className={`icon-pill h-6 px-2 text-[10.5px] orbit-mono ${overrideMode !== "live" ? "corona" : ""}`}
            >
              <Sparkles className="w-3 h-3" />
              {overrideLabel}
            </button>
          )}
          <button type="button" onClick={() => setTopoOpen(true)} title="拓扑" className={`icon-btn ${topoOpen ? "active" : ""}`}>
            <GitBranch className="w-3.5 h-3.5" />
          </button>
          <button type="button" onClick={handleRefreshOrPull} disabled={pullBusy} title={webchatPlugin?.installed ? "拉取 WebChat / 刷新" : "刷新原片与账本"} className="icon-btn">
            <RefreshCw className={`w-3.5 h-3.5 ${pullBusy ? "animate-spin" : ""}`} />
          </button>
          <button type="button" onClick={handleCompile} disabled={compileBusy} title={savedTopology.toLowerCase() === "hub-edge" ? "同步 Hub" : "编译"} className="icon-btn">
            <Play className="w-3.5 h-3.5" />
          </button>
          <button type="button" onClick={() => setAccessOpen(true)} title="接入 (⌘,)" className={`icon-btn ${accessOpen ? "active" : ""}`}>
            <Plug className="w-3.5 h-3.5" />
          </button>
          <button type="button" onClick={handleCopyPairing} title="复制配对" className="icon-btn">
            {copiedPair ? <Check className="w-3.5 h-3.5 text-[var(--ok)]" /> : <Copy className="w-3.5 h-3.5" />}
          </button>
          <button type="button" onClick={handleLogout} title="登出" className="icon-btn">
            <LogOut className="w-3.5 h-3.5" />
          </button>
        </div>
      </header>

      <main className="relative z-10 flex-1 min-h-0">
        <FlightWorkspace
          activeZone={activeZone}
          zoneRequest={zoneRequest}
          stepRequest={stepRequest}
          onZoneSync={setActiveZone}
          activeScope={activeScope}
          view={spineView}
          prism={prism}
          h8cNodes={h8cNodes}
          metabolism={metabolism}
          refreshTick={refreshTick}
          onReload={loadGlobalData}
          onMutated={() => { triggerGrowthPulse(); loadGlobalData(); }}
        />
      </main>

      <FlightModals
        prismOpen={prismOpen}
        onClosePrism={() => setPrismOpen(false)}
        accessOpen={accessOpen}
        onCloseAccess={() => setAccessOpen(false)}
        topoOpen={topoOpen}
        onCloseTopo={() => setTopoOpen(false)}
        compileModal={compileModal}
        onCloseCompile={() => setCompileModal(null)}
        savedTopology={savedTopology}
        knownScopes={knownScopes}
        refreshTick={refreshTick}
        accounts={accounts}
        webchatPlugin={webchatPlugin}
        spineView={spineView}
        h8cStatus={h8cStatus}
        h8cNodes={h8cNodes}
        h8cOnline={h8cOnline}
        onChanged={loadGlobalData}
        onCompileResult={setCompileModal}
        onSelectZone={requestZoneJump}
        onOpenAccess={() => setAccessOpen(true)}
      />
    </div>
  );
}
