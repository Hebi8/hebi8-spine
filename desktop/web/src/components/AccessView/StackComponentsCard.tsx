import { useCallback, useEffect, useState } from "react";
import { AlertTriangle, Check, Cpu, Database, Download, Globe, Layers, Play, RefreshCw, ShieldCheck } from "lucide-react";
import { api } from "../../api";
import type { StackComponentStatus, StackStatusResponse } from "../../types";
import { SpineMark } from "../icons/SourceIcons";
import {
  formatCodeSignBadge,
  getComponentUpdateState,
  mergeLocalStackStatus,
  needsSafariRestartAfterInstall,
} from "./stackBrowserHelpers";

type StackKey = "app" | "h8s" | "h8c" | "webchat";

interface Props {
  refreshTick: number;
  onChanged: () => void;
}

const COMPONENT_META: Array<{
  key: StackKey;
  title: string;
  subtitle: string;
  optional?: boolean;
}> = [
  { key: "app", title: "Spine.app", subtitle: "桌面工作台与守护进程" },
  { key: "h8s", title: "Spine Engine (h8s)", subtitle: "主体与连续性引擎" },
  { key: "h8c", title: "H8C 原片服务 (h8c)", subtitle: "跨机原片归档" },
  { key: "webchat", title: "H8C WebChat 插件 (h8c-webchat)", subtitle: "可选外部浏览器采集插件", optional: true },
];

export function StackComponentsCard({ refreshTick, onChanged }: Props) {
  const [status, setStatus] = useState<StackStatusResponse | null>(null);
  const [checking, setChecking] = useState(false);
  const [busyTarget, setBusyTarget] = useState("");
  const [notice, setNotice] = useState("");
  const [errMsg, setErrMsg] = useState("");

  const loadLocal = useCallback(async () => {
    const res = await api.getStackStatus({ check: false }).catch(() => null);
    if (res) {
      setStatus((prev) => mergeLocalStackStatus(prev, res));
    }
  }, []);

  useEffect(() => {
    loadLocal();
  }, [loadLocal, refreshTick]);

  async function handleCheckUpdates() {
    setChecking(true);
    setErrMsg("");
    setNotice("");
    try {
      const res = await api.getStackStatus({ check: true, force: true });
      setStatus(res);
      const list = Object.values(res.components || {});
      const updatable = list.filter((c) => c.installed && c.update_available).length;
      const failed = list.filter((c) => Boolean(c.check_error)).length;
      if (failed === list.length && failed > 0) {
        setErrMsg("全部组件远端检查失败，请检查网络连接");
      } else if (updatable > 0) {
        setNotice(failed > 0 ? `发现 ${updatable} 项可更新（${failed} 项检查失败）` : `发现 ${updatable} 项可更新`);
      } else if (failed > 0) {
        setErrMsg(`${failed} 项组件远端检查失败`);
      } else {
        setNotice("已安装的组件均为最新");
      }
    } catch (err) {
      setErrMsg(err instanceof Error ? err.message : "检查更新失败");
    } finally {
      setChecking(false);
    }
  }

  async function handleInstall(target: StackKey | "all", action?: "start_service" | "init") {
    setBusyTarget(action ? `${target}:${action}` : target);
    setErrMsg("");
    setNotice("");
    try {
      const res = await api.installStackComponent({ target, action });
      const safariRestart = needsSafariRestartAfterInstall(res);
      if (res.relaunch_scheduled) {
        setNotice(
          safariRestart
            ? "Spine.app 已更新，正在切换至新版本；请随后完全退出并重开 Safari（⌘Q）以刷新扩展句柄。"
            : "Spine.app 已更新，正在切换至新版本…",
        );
      } else if (action === "init") {
        setNotice("h8s 已完成初始化");
      } else if (action === "start_service") {
        setNotice(target === "webchat" ? "h8c-webchat 后台服务已启动" : "H8C 后台服务已启动");
      } else {
        const changed = res.results.filter((r) => r.changed);
        const summary = (changed.length > 0 ? changed : res.results)
          .map((r) => `${r.target} ${r.installed_version || "ok"}`)
          .join(" · ");
        setNotice(
          safariRestart
            ? `已完成：${summary} · 请完全退出并重开 Safari（⌘Q）以刷新扩展句柄`
            : `已完成：${summary}`,
        );
      }
      await loadLocal();
      onChanged();
    } catch (err) {
      setErrMsg(err instanceof Error ? err.message : "安装/更新失败");
    } finally {
      setBusyTarget("");
    }
  }

  const comps = status?.components || {};
  const anyUpdate = Object.values(comps).some((c) => c.installed && c.update_available);

  function renderIcon(key: StackKey) {
    if (key === "app") {
      return (
        <span className="src-badge src-badge-sm src-antigravity">
          <SpineMark size={12} />
        </span>
      );
    }
    if (key === "h8s") {
      return (
        <span className="src-badge src-badge-sm src-codex">
          <Cpu className="w-3 h-3" />
        </span>
      );
    }
    if (key === "webchat") {
      return (
        <span className="src-badge src-badge-sm src-web-gemini">
          <Globe className="w-3 h-3" />
        </span>
      );
    }
    return (
      <span className="src-badge src-badge-sm src-claude-cli">
        <Database className="w-3 h-3" />
      </span>
    );
  }

  function renderSubState(key: StackKey, c?: StackComponentStatus) {
    if (!c) return <span className="text-[var(--muted)]">检测中…</span>;
    if (key === "app") {
      return (
        <span className="inline-flex items-center gap-1.5">
          <span className="orbit-dot" />
          <span>{status ? `${status.os}/${status.arch}` : "本机"}</span>
          {c.commit && c.commit !== "unknown" && <span className="text-[var(--faint)]">{c.commit.slice(0, 7)}</span>}
        </span>
      );
    }
    if (key === "h8s") {
      if (!c.installed) {
        return <span className="inline-flex items-center gap-1.5"><span className="orbit-dot off" />未安装</span>;
      }
      return (
        <span className="inline-flex items-center gap-1.5">
          <span className={`orbit-dot ${c.initialized ? "" : "warn"}`} />
          <span>{c.initialized ? "已初始化" : "待初始化"}</span>
        </span>
      );
    }
    if (!c.installed) {
      return (
        <span className="inline-flex items-center gap-1.5">
          <span className="orbit-dot off" />
          <span>{key === "webchat" ? "可选插件 · 未安装" : "未安装"}</span>
        </span>
      );
    }
    return (
      <span className="inline-flex items-center gap-1.5">
        <span className={`orbit-dot ${c.service_running ? "" : "warn"}`} />
        <span>{c.service_running ? "运行中" : "已停止"}</span>
      </span>
    );
  }

  return (
    <section className="orbit-panel space-y-3">
      <div className="orbit-panel-head mb-1">
        <span className="inline-flex items-center gap-1.5 text-[var(--fg2)]">
          <Layers className="w-3.5 h-3.5 text-[var(--steel)]" />
          本机组件与版本
        </span>
        <div className="flex items-center gap-1.5">
          {anyUpdate && (
            <button
              type="button"
              disabled={busyTarget !== "" || checking}
              onClick={() => handleInstall("all")}
              className="icon-pill corona h-6 px-2 text-[11px]"
            >
              <Download className="w-3 h-3" />
              {busyTarget === "all" ? "更新中…" : "全部更新"}
            </button>
          )}
          <button
            type="button"
            disabled={checking || busyTarget !== ""}
            onClick={handleCheckUpdates}
            className="icon-pill h-6 px-2 text-[11px]"
          >
            <RefreshCw className={`w-3 h-3 ${checking ? "animate-spin" : ""}`} />
            检查更新
          </button>
        </div>
      </div>

      <div className="space-y-2">
        {COMPONENT_META.map(({ key, title }) => {
          const c = comps[key];
          const sig = formatCodeSignBadge(c?.codesign);
          const updateState = getComponentUpdateState(c, status?.checked_at_ms);
          const isBusy =
            busyTarget === key ||
            busyTarget === `${key}:start_service` ||
            busyTarget === `${key}:init` ||
            busyTarget === "all";
          const canInitH8S = key === "h8s" && Boolean(c?.installed && c.initialized === false);
          const canStartService = (key === "h8c" || key === "webchat") && Boolean(c?.installed && !c.service_running);
          const hasLocalAction = canInitH8S || canStartService;
          return (
            <div
              key={key}
              className="flex items-center justify-between gap-2.5 rounded-lg border border-[var(--line)] bg-[var(--surface)] px-3 py-2.5"
            >
              <div className="flex items-center gap-2.5 min-w-0">
                {renderIcon(key)}
                <div className="min-w-0">
                  <div className="flex items-center gap-1.5 flex-wrap">
                    <span className="text-[12.5px] font-medium text-[var(--fg)]">{title}</span>
                    {c?.installed && (
                      <span className="px-1.5 py-0.5 rounded bg-[var(--bg)] border border-[var(--line)] text-[10px] orbit-mono text-[var(--fg2)]">
                        {c.current_version || "已安装"}
                      </span>
                    )}
                    {sig && (
                      <span
                        title={c?.codesign?.authority || sig.label}
                        className={`inline-flex items-center gap-0.5 px-1.5 py-0.5 rounded text-[10px] orbit-mono ${
                          sig.tone === "ok"
                            ? "bg-[var(--ok-bg)] text-[var(--ok)]"
                            : sig.tone === "warn"
                              ? "bg-[var(--warn-bg)] text-[var(--warn)]"
                              : "bg-[var(--bg)] text-[var(--muted)]"
                        }`}
                      >
                        {sig.tone === "ok" && <ShieldCheck className="w-2.5 h-2.5" />}
                        {sig.label}
                      </span>
                    )}
                  </div>
                  <div className="text-[10.5px] orbit-mono text-[var(--muted)] mt-0.5 truncate">
                    {renderSubState(key, c)}
                  </div>
                </div>
              </div>

              <div className="flex items-center gap-1.5 shrink-0">
                {updateState === "not_installed" && c && (
                  <button
                    type="button"
                    disabled={busyTarget !== ""}
                    onClick={() => handleInstall(key)}
                    className="icon-pill primary h-6 px-2 text-[11px]"
                  >
                    <Download className="w-3 h-3" />
                    {isBusy ? "安装中…" : "安装"}
                  </button>
                )}
                {updateState === "update_available" && c?.latest_version && (
                  <button
                    type="button"
                    disabled={busyTarget !== ""}
                    onClick={() => handleInstall(key)}
                    className="icon-pill corona h-6 px-2 text-[11px]"
                  >
                    <Download className="w-3 h-3" />
                    {isBusy ? "更新中…" : `更新 ${c.latest_version}`}
                  </button>
                )}
                {canInitH8S && (
                  <button
                    type="button"
                    disabled={busyTarget !== ""}
                    onClick={() => handleInstall("h8s", "init")}
                    className="icon-pill ok h-6 px-2 text-[11px]"
                  >
                    <Play className="w-3 h-3" />
                    {busyTarget === "h8s:init" ? "初始化中…" : "初始化"}
                  </button>
                )}
                {canStartService && (
                  <button
                    type="button"
                    disabled={busyTarget !== ""}
                    onClick={() => handleInstall(key, "start_service")}
                    className="icon-pill ok h-6 px-2 text-[11px]"
                  >
                    <Play className="w-3 h-3" />
                    {busyTarget === `${key}:start_service` ? "启动中…" : "启动服务"}
                  </button>
                )}
                {updateState === "check_failed" && !hasLocalAction && (
                  <span
                    className="inline-flex items-center gap-1 text-[10.5px] orbit-mono text-[var(--warn)] px-1.5"
                    title={c?.check_error}
                  >
                    <AlertTriangle className="w-3 h-3" />
                    检查失败
                  </span>
                )}
                {updateState === "up_to_date" && !hasLocalAction && (
                  <span className="inline-flex items-center gap-1 text-[10.5px] orbit-mono text-[var(--muted)] px-1.5">
                    <Check className="w-3 h-3 text-[var(--ok)]" />
                    最新
                  </span>
                )}
                {updateState === "unchecked" && !hasLocalAction && (
                  <span className="text-[10.5px] orbit-mono text-[var(--faint)] px-1.5">
                    未检查
                  </span>
                )}
              </div>
            </div>
          );
        })}
      </div>

      {notice && <div className="text-[11px] text-[var(--ok)] break-words">{notice}</div>}
      {errMsg && <div className="text-[11px] text-[var(--bad)] truncate" title={errMsg}>{errMsg}</div>}
    </section>
  );
}
