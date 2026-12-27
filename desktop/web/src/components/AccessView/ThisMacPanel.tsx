import { useCallback, useEffect, useState } from "react";
import { Terminal } from "lucide-react";
import { api } from "../../api";
import { SourceBadge } from "../icons/SourceIcons";
import { StackComponentsCard } from "./StackComponentsCard";
import { WebChatPluginCard } from "./WebChatPluginCard";

interface Props {
  refreshTick: number;
  onChanged: () => void;
}

interface ParsedHookClient {
  target: "claude" | "codex" | "antigravity";
  label: string;
  enabled: boolean;
  statusText: string;
}

const TARGET_META: Array<{ target: "claude" | "codex" | "antigravity"; label: string }> = [
  { target: "claude", label: "Claude Code" },
  { target: "codex", label: "Codex" },
  { target: "antigravity", label: "Antigravity" },
];

function parseHookClients(raw: Record<string, unknown> | null): ParsedHookClient[] {
  const list = Array.isArray(raw?.clients)
    ? (raw.clients as Array<Record<string, unknown>>)
    : Array.isArray(raw?.results)
      ? (raw.results as Array<Record<string, unknown>>)
      : [];
  return TARGET_META.map(({ target, label }) => {
    const found = list.find((c) => {
      const id = String(c.target || c.client || c.name || c.id || "").toLowerCase();
      return id === target || id.includes(target);
    });
    const skipped = Boolean(found?.skipped);
    const enabled = found
      ? Boolean(found.enabled ?? found.installed ?? found.configured ?? found.active ?? found.status === "installed" ?? found.status === "enabled")
      : false;
    const h8cSkill = Boolean(found?.h8c_skill);
    const statusText = !found
      ? "未检测"
      : found.status
        ? String(found.status)
        : enabled
          ? h8cSkill
            ? "已挂载 · 含 H8C Skill"
            : "已挂载"
          : skipped
            ? "未安装/跳过"
            : "未挂载";
    return { target, label, enabled, statusText };
  });
}

export function ThisMacPanel({ refreshTick, onChanged }: Props) {
  const [hooksRaw, setHooksRaw] = useState<Record<string, unknown> | null>(null);
  const [webchatInstalled, setWebchatInstalled] = useState(false);
  const [busy, setBusy] = useState("");
  const [notice, setNotice] = useState("");

  const loadHooks = useCallback(async () => {
    const hooks = await api.getSpineHooks().catch(() => null);
    if (hooks) setHooksRaw(hooks);
  }, []);

  useEffect(() => {
    loadHooks();
  }, [loadHooks, refreshTick]);

  const hookClients = parseHookClients(hooksRaw);

  async function toggleHook(c: ParsedHookClient) {
    setBusy(c.target);
    setNotice("");
    try {
      await api.setSpineHooks({
        target: c.target,
        action: c.enabled ? "disable" : "enable",
      });
      await loadHooks();
      setNotice(`${c.label} ${c.enabled ? "已卸载" : "已挂载"}`);
      onChanged();
    } catch (err) {
      setNotice(err instanceof Error ? err.message : "操作失败");
    } finally {
      setBusy("");
    }
  }

  async function setupAllHooks() {
    setBusy("all");
    setNotice("");
    try {
      await api.setSpineHooks({ target: "all", action: "setup" });
      await loadHooks();
      setNotice("已完成全部 CLI Hooks 挂载");
      onChanged();
    } catch (err) {
      setNotice(err instanceof Error ? err.message : "全部挂载失败");
    } finally {
      setBusy("");
    }
  }

  return (
    <div className="space-y-4">
      <StackComponentsCard
        refreshTick={refreshTick}
        onChanged={onChanged}
        onWebChatInstalledChange={setWebchatInstalled}
      />

      {webchatInstalled && (
        <WebChatPluginCard refreshTick={refreshTick} onChanged={onChanged} />
      )}

      <section className="orbit-panel space-y-3">
        <div className="orbit-panel-head mb-1">
          <span className="inline-flex items-center gap-1.5 text-[var(--fg2)]">
            <Terminal className="w-3.5 h-3.5 text-[var(--steel)]" />
            本机 CLI Hooks
          </span>
          <button type="button" disabled={busy !== ""} onClick={setupAllHooks} className="icon-pill primary h-6 px-2 text-[11px]">
            {busy === "all" ? "挂载中…" : "全部挂载"}
          </button>
        </div>
        <div className="space-y-2">
          {hookClients.map((c) => (
            <div key={c.target} className="flex items-center justify-between gap-3 rounded-lg border border-[var(--line)] bg-[var(--surface)] px-3 py-2.5">
              <div className="flex items-center gap-2.5 min-w-0">
                <SourceBadge source={c.target} size="sm" />
                <div className="min-w-0">
                  <div className="text-[12.5px] text-[var(--fg)] font-medium">{c.label}</div>
                  <div className="flex items-center gap-1.5 text-[10.5px] orbit-mono text-[var(--muted)]">
                    <span className={`orbit-dot ${c.enabled ? "" : "off"}`} />
                    <span>{c.statusText}</span>
                  </div>
                </div>
              </div>
              <button
                type="button"
                role="switch"
                aria-checked={c.enabled}
                disabled={busy !== ""}
                onClick={() => toggleHook(c)}
                className={`relative w-8 h-[18px] rounded-full transition cursor-pointer shrink-0 ${c.enabled ? "bg-[var(--ok)]" : "bg-[var(--faint)]"}`}
              >
                <span className={`absolute top-[2px] w-[14px] h-[14px] rounded-full bg-white transition-all ${c.enabled ? "left-[16px]" : "left-[2px]"}`} />
              </button>
            </div>
          ))}
        </div>
        {notice && <div className="text-[11px] text-[var(--ok)] truncate">{notice}</div>}
      </section>
    </div>
  );
}
