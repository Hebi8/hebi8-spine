import { useCallback, useEffect, useState } from "react";
import { AlertTriangle, FolderOpen, Globe, Link2, RefreshCw, SlidersHorizontal } from "lucide-react";
import { api } from "../../api";
import type { WebChatPluginStatus } from "../../types";
import { formatEndpointPortBadge } from "../workbenchHelpers";
import {
  describeSafariExtensionStatus,
  formatManagedExtensionPath,
  shouldShowWebChatPluginCard,
} from "./stackBrowserHelpers";

interface Props {
  refreshTick: number;
  onChanged: () => void;
}

const BROWSER_TARGETS = [
  { id: "chrome", label: "Chrome" },
  { id: "safari", label: "Safari" },
  { id: "arc", label: "Arc" },
  { id: "edge", label: "Edge" },
  { id: "brave", label: "Brave" },
];

export function WebChatPluginCard({ refreshTick, onChanged }: Props) {
  const [plugin, setPlugin] = useState<WebChatPluginStatus | null>(null);
  const [browserId, setBrowserId] = useState("chrome");
  const [busy, setBusy] = useState("");
  const [notice, setNotice] = useState("");
  const [errMsg, setErrMsg] = useState("");

  const loadStatus = useCallback(async () => {
    const res = await api.getWebChatPluginStatus().catch(() => null);
    if (res) {
      setPlugin(res);
      if (!res.installed && res.safari_extension?.supported) {
        setBrowserId("safari");
      }
    }
  }, []);

  useEffect(() => {
    loadStatus();
  }, [loadStatus, refreshTick]);

  async function runAction(action: "pair" | "pull" | "reveal_ext" | "open_safari_prefs") {
    setBusy(action);
    setNotice("");
    setErrMsg("");
    try {
      const res = await api.runWebChatPluginAction({
        action,
        ...(action === "pair" ? { browser_id: browserId } : {}),
      });
      if (action === "pull") {
        const delivered = typeof res.delivered === "number" ? res.delivered : 0;
        setNotice(delivered > 0 ? `已向 ${delivered} 个在线扩展发送拉取指令` : "已触发插件拉取");
      } else if (action === "reveal_ext") {
        const dir = formatManagedExtensionPath(res.managed_extension_dir || plugin?.managed_extension_dir);
        setNotice(dir ? `已在 Finder 打开扩展目录 (${dir})` : "已定位受管扩展目录");
      } else if (action === "open_safari_prefs") {
        setNotice("已同步 PlugInKit 并打开 Safari 扩展设置");
      } else {
        setNotice(`已调用 h8c-webchat 打开 ${browserId} 配对流程`);
      }
      await loadStatus();
      onChanged();
    } catch (err) {
      setErrMsg(err instanceof Error ? err.message : "插件调用失败");
    } finally {
      setBusy("");
    }
  }

  const wsClients = typeof plugin?.status?.extension_ws_clients === "number"
    ? plugin.status.extension_ws_clients
    : typeof plugin?.status?.ws_clients === "number"
      ? plugin.status.ws_clients
      : null;
  const cliInstalled = Boolean(plugin?.installed);
  const extDir = formatManagedExtensionPath(plugin?.managed_extension_dir);
  const safariExt = plugin?.safari_extension;
  const isSafariMode = browserId === "safari" && Boolean(safariExt?.supported);
  const safariBadge = isSafariMode ? describeSafariExtensionStatus(safariExt) : null;
  const canUseSafariExt = Boolean(safariExt?.appex_installed && !safariExt?.ephemeral_host);

  if (!shouldShowWebChatPluginCard(plugin)) {
    return null;
  }

  return (
    <section className="orbit-panel space-y-3">
      <div className="orbit-panel-head mb-1">
        <span className="inline-flex items-center gap-2 text-[var(--fg2)]">
          <Globe className="w-3.5 h-3.5 text-[var(--steel)]" />
          H8C WebChat 浏览器插件
          <span className="inline-flex items-center gap-1 orbit-mono text-[10px] text-[var(--muted)]">
            <span className={`orbit-dot ${plugin?.daemon_online ? "" : "off"}`} />
            {!cliInstalled
              ? "未安装 CLI"
              : plugin?.daemon_online
                ? `运行中 ${formatEndpointPortBadge(plugin?.endpoint)}`
                : "未运行"}
            {cliInstalled && wsClients !== null && ` · WS ${wsClients}`}
          </span>
        </span>
        <button
          type="button"
          disabled={busy !== "" || !cliInstalled}
          onClick={() => runAction("pull")}
          className="icon-pill h-6 px-2 text-[11px]"
        >
          <RefreshCw className={`w-3 h-3 ${busy === "pull" ? "animate-spin" : ""}`} />
          立即拉取
        </button>
      </div>

      {safariExt?.stale_safari_handle && (
        <div className="flex items-start gap-2 rounded-lg border border-[var(--warn)]/35 bg-[var(--warn-bg)] px-3 py-2 text-[11px] text-[var(--warn)] leading-relaxed">
          <AlertTriangle className="w-3.5 h-3.5 shrink-0 mt-0.5" />
          <span>检测到 Safari 仍驻留旧版扩展句柄，请完全退出并重开 Safari（⌘Q）以释放 XPC 内存并重绑新扩展。</span>
        </div>
      )}

      <div className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-[var(--line)] bg-[var(--surface)] px-3 py-2.5">
        <div className="flex items-center gap-2 min-w-0 flex-wrap">
          <select
            value={browserId}
            onChange={(e) => setBrowserId(e.target.value)}
            className="h-6.5 px-2 rounded-md border border-[var(--line)] bg-[var(--bg)] text-[11px] orbit-mono text-[var(--fg2)]"
          >
            {BROWSER_TARGETS.map((b) => (
              <option key={b.id} value={b.id}>{b.label}</option>
            ))}
          </select>
          {isSafariMode && safariBadge ? (
            <span
              title={safariExt?.appex_path || safariExt?.registered_path}
              className={`px-1.5 py-0.5 rounded text-[10px] orbit-mono ${
                safariBadge.tone === "ok"
                  ? "bg-[var(--ok-bg)] text-[var(--ok)]"
                  : safariBadge.tone === "warn"
                    ? "bg-[var(--warn-bg)] text-[var(--warn)]"
                    : "bg-[var(--bg)] text-[var(--muted)]"
              }`}
            >
              {safariBadge.label}
            </span>
          ) : (
            extDir && (
              <span className="text-[10.5px] orbit-mono text-[var(--muted)] truncate max-w-[200px]" title={plugin?.managed_extension_dir}>
                {extDir}
              </span>
            )
          )}
        </div>
        <div className="flex items-center gap-1.5 shrink-0">
          {isSafariMode ? (
            <button
              type="button"
              disabled={busy !== "" || !canUseSafariExt}
              onClick={() => runAction("open_safari_prefs")}
              className="icon-pill h-6 px-2 text-[11px]"
            >
              <SlidersHorizontal className="w-3 h-3" />
              Safari 扩展设置
            </button>
          ) : (
            <button
              type="button"
              disabled={busy !== "" || !cliInstalled}
              onClick={() => runAction("reveal_ext")}
              className="icon-pill h-6 px-2 text-[11px]"
            >
              <FolderOpen className="w-3 h-3" />
              打开扩展目录
            </button>
          )}
          <button
            type="button"
            disabled={busy !== "" || !cliInstalled || (isSafariMode && !canUseSafariExt)}
            onClick={() => runAction("pair")}
            className="icon-pill primary h-6 px-2 text-[11px]"
          >
            <Link2 className="w-3 h-3" />
            一键配对
          </button>
        </div>
      </div>

      {isSafariMode && canUseSafariExt && (
        <div className="text-[10.5px] text-[var(--muted)] px-0.5">
          请在 Safari → 设置 → 扩展中启用 H8C WebChat Bridge 扩展并允许访问对应网页后完成配对。
        </div>
      )}
      {isSafariMode && !canUseSafariExt && !safariExt?.ephemeral_host && (
        <div className="text-[10.5px] text-[var(--muted)] px-0.5">
          尚未检测到 H8CWebChat.app Safari 扩展宿主，在上方安装或更新 WebChat 组件即可自动部署。
        </div>
      )}

      {plugin?.error && <div className="text-[11px] text-[var(--warn)] truncate" title={plugin.error}>{plugin.error}</div>}
      {notice && <div className="text-[11px] text-[var(--ok)] break-words">{notice}</div>}
      {errMsg && <div className="text-[11px] text-[var(--bad)] break-words" title={errMsg}>{errMsg}</div>}
    </section>
  );
}
