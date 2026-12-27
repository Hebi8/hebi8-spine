import { useEffect, useRef, useState } from "react";
import { AlertTriangle, RefreshCw, Save } from "lucide-react";
import { ConflictError, api } from "../../api";
import type { SpineView } from "../../types";
import { computeCoreDraftState } from "../workbenchHelpers";

interface Props {
  view: SpineView;
  target: "self.md" | "counterpart.md";
  onReload: () => Promise<SpineView | null>;
}

export function CoreFocusEditor({ view, target, onReload }: Props) {
  const [draft, setDraft] = useState("");
  const [loadedContent, setLoadedContent] = useState("");
  const [loadedUpdatedAt, setLoadedUpdatedAt] = useState<number>(0);
  const [busy, setBusy] = useState(false);
  const [msg, setMsg] = useState<{ kind: "ok" | "err"; text: string } | null>(null);
  const [conflict, setConflict] = useState(false);
  const lastTargetRef = useRef(target);

  const currentCore = view.core?.[target];
  const remoteContent = currentCore?.content || "";
  const remoteUpdatedAt = currentCore?.updated_at || 0;

  const { maxRunes, currentRunes, isDirty, hasRemoteUpdate } = computeCoreDraftState({
    coreTarget: target,
    draft,
    loadedContent,
    loadedUpdatedAt,
    remoteUpdatedAt,
    quotas: view.quotas,
  });

  useEffect(() => {
    const switched = lastTargetRef.current !== target;
    lastTargetRef.current = target;
    if (switched || !isDirty) {
      setDraft(remoteContent);
      setLoadedContent(remoteContent);
      setLoadedUpdatedAt(remoteUpdatedAt);
      setConflict(false);
      if (switched) setMsg(null);
    }
  }, [target, remoteUpdatedAt, remoteContent, isDirty]);

  async function adoptRemote() {
    setBusy(true);
    const targetAtStart = target;
    try {
      const freshView = await onReload();
      if (!freshView || targetAtStart !== lastTargetRef.current) return;
      const freshCore = freshView.core?.[targetAtStart];
      setDraft(freshCore?.content || "");
      setLoadedContent(freshCore?.content || "");
      setLoadedUpdatedAt(freshCore?.updated_at || 0);
      setConflict(false);
      setMsg(null);
    } finally {
      setBusy(false);
    }
  }

  async function saveCore() {
    setBusy(true);
    setMsg(null);
    setConflict(false);
    const submittedDraft = draft;
    const targetAtStart = target;
    try {
      await api.editCore(targetAtStart, submittedDraft, loadedUpdatedAt);
      const freshView = await onReload();
      if (targetAtStart !== lastTargetRef.current) return;
      const freshCore = freshView?.core?.[targetAtStart];
      if (freshCore) {
        setLoadedContent(freshCore.content || "");
        setLoadedUpdatedAt(freshCore.updated_at || loadedUpdatedAt);
        if ((freshCore.content || "") !== submittedDraft) {
          setConflict(true);
          setMsg({ kind: "err", text: "远端在保存后被更新，请核对或载入最新" });
          return;
        }
      } else {
        setLoadedContent(submittedDraft);
      }
      setMsg({ kind: "ok", text: `${targetAtStart} 已保存` });
    } catch (err) {
      if (err instanceof ConflictError) {
        setConflict(true);
        setMsg({ kind: "err", text: "409 版本冲突：磁盘已更新" });
      } else {
        setMsg({ kind: "err", text: err instanceof Error ? err.message : "保存失败" });
      }
    } finally {
      setBusy(false);
    }
  }

  const ratio = maxRunes > 0 ? Math.min(100, Math.round((currentRunes / maxRunes) * 100)) : 0;
  const overQuota = currentRunes > maxRunes;

  return (
    <div className="space-y-3">
      <div className="flex items-center justify-between gap-2">
        <div className="flex items-center gap-2">
          <span className="orbit-mono text-xs text-[var(--fg2)]">{target}</span>
          {view.pending_core?.[target] && (
            <span className="rounded border border-[var(--warn)]/40 bg-[var(--warn-bg)] px-1.5 py-0.5 text-[10px] text-[var(--warn)]">
              outbox
            </span>
          )}
        </div>
        <div className="flex items-center gap-2">
          <div className="w-24 orbit-bar">
            <div
              className="orbit-bar-fill"
              style={{
                width: `${ratio}%`,
                background: overQuota ? "var(--corona)" : "var(--ok)",
              }}
            />
          </div>
          <span className={`orbit-mono text-[11px] ${overQuota ? "text-[var(--corona)]" : "text-[var(--muted)]"}`}>
            {currentRunes}/{maxRunes}
          </span>
        </div>
      </div>

      {(hasRemoteUpdate || conflict) && (
        <div className="flex items-center justify-between gap-2 rounded-lg border border-[var(--warn)]/40 bg-[var(--warn-bg)] px-3 py-2 text-[11px] text-[var(--warn)]">
          <span className="inline-flex items-center gap-1.5">
            <AlertTriangle className="w-3.5 h-3.5 shrink-0" />
            <span>磁盘已有新版本 · 草稿已保留</span>
          </span>
          <button
            type="button"
            onClick={adoptRemote}
            className="icon-pill warn h-6 px-2 text-[10.5px]"
          >
            <RefreshCw className="w-3 h-3" />
            载入最新
          </button>
        </div>
      )}

      <textarea
        value={draft}
        onChange={(e) => setDraft(e.target.value)}
        rows={13}
        className="w-full rounded-xl border border-[var(--line)] bg-[var(--surface)] p-3.5 text-xs leading-relaxed text-[var(--fg)] focus:outline-none focus:border-[var(--accent)] resize-y"
      />

      <div className="flex items-center justify-between gap-2">
        <span className={`text-[11px] ${msg?.kind === "err" ? "text-[var(--bad)]" : "text-[var(--ok)]"}`}>
          {msg?.text || (isDirty ? "未保存" : "")}
        </span>
        <button
          type="button"
          disabled={busy || !isDirty}
          onClick={saveCore}
          className="icon-pill primary disabled:opacity-40"
        >
          <Save className="w-3.5 h-3.5" />
          保存
        </button>
      </div>
    </div>
  );
}
