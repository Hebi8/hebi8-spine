import { useEffect, useRef, useState } from "react";
import { BookmarkPlus, ChevronDown, ChevronRight, FileText, Trash2, Wrench } from "lucide-react";
import { api } from "../../api";
import type { H8CMessage, H8CMessageCall } from "../../types";
import { DeviceGlyph, SourceBadge } from "../icons/SourceIcons";
import { buildDistillAnchor, type UnifiedArchiveItem } from "./archiveHelpers";

interface Props {
  item: UnifiedArchiveItem | null;
  aroundId?: number;
  refreshTick?: number;
  onDistill: (anchor: string, quote: string) => void;
  onActionDone: (removedId?: string) => void;
}

function CallChip({ call }: { call: H8CMessageCall }) {
  const [open, setOpen] = useState(false);
  const firstOp = call.files?.[0]?.op;
  return (
    <div className="rounded-md border border-[var(--line)] bg-[var(--bg)]/80">
      <button type="button" onClick={() => setOpen((v) => !v)} className="w-full px-2 py-1 flex items-center gap-1.5 text-[10.5px] orbit-mono text-[var(--fg2)] cursor-pointer">
        <Wrench className="w-3 h-3 text-[var(--muted)] shrink-0" />
        <span className="truncate">{call.tool || "tool"}</span>
        {firstOp && <span className="px-1 rounded bg-[var(--surface)] border border-[var(--line)] text-[9.5px] text-[var(--accent)]">{firstOp}</span>}
        {call.error && <span className="w-1.5 h-1.5 rounded-full bg-[var(--bad)] shrink-0" title="error" />}
        {open ? <ChevronDown className="w-3 h-3 ml-auto text-[var(--muted)]" /> : <ChevronRight className="w-3 h-3 ml-auto text-[var(--muted)]" />}
      </button>
      {open && (
        <div className="px-2 pb-2 pt-1 border-t border-[var(--line)] space-y-1 text-[10.5px] orbit-mono text-[var(--muted)] max-h-44 overflow-y-auto">
          {call.input && <pre className="whitespace-pre-wrap break-all text-[var(--fg2)]">{call.input}</pre>}
          {call.output && <pre className="whitespace-pre-wrap break-all">{call.output}</pre>}
        </div>
      )}
    </div>
  );
}

function ThinkingBlock({ text }: { text: string }) {
  const [open, setOpen] = useState(false);
  return (
    <div className="mb-1.5">
      <button type="button" onClick={() => setOpen((v) => !v)} className="inline-flex items-center gap-1 rounded px-1.5 py-0.5 border border-[var(--line)] bg-[var(--bg)] text-[10px] orbit-mono text-[var(--muted)] hover:text-[var(--fg2)] cursor-pointer">
        {open ? <ChevronDown className="w-2.5 h-2.5" /> : <ChevronRight className="w-2.5 h-2.5" />}Thinking ({text.length}c)
      </button>
      {open && <pre className="mt-1 p-2 rounded border border-[var(--line)] bg-[var(--bg)] text-[11px] text-[var(--muted)] whitespace-pre-wrap break-words max-h-48 overflow-y-auto">{text}</pre>}
    </div>
  );
}

function ArtifactCard({ kind, title, content }: { kind?: string; title?: string; content?: string }) {
  const [open, setOpen] = useState(false);
  return (
    <div className="mt-1.5 rounded-lg border border-[var(--accent-line)] bg-[var(--accent-bg)]/40 overflow-hidden">
      <button type="button" onClick={() => setOpen((v) => !v)} className="w-full px-2.5 py-1.5 flex items-center gap-2 text-[11px] text-[var(--fg)] cursor-pointer">
        <FileText className="w-3.5 h-3.5 text-[var(--accent)] shrink-0" />
        <span className="truncate">{title || kind || "Artifact"}</span>
        <span className="orbit-mono text-[10px] text-[var(--muted)] ml-auto">{kind || "file"}</span>
      </button>
      {open && content && <pre className="px-2.5 pb-2.5 pt-1 border-t border-[var(--line)] text-[11px] orbit-mono text-[var(--fg2)] whitespace-pre-wrap break-words max-h-60 overflow-y-auto">{content}</pre>}
    </div>
  );
}

export function ArchiveReaderPane({ item, aroundId, refreshTick, onDistill, onActionDone }: Props) {
  const [messages, setMessages] = useState<H8CMessage[]>([]);
  const [loading, setLoading] = useState(false);
  const [loadingMore, setLoadingMore] = useState(false);
  const [nextCursor, setNextCursor] = useState<number | undefined>(undefined);
  const [loadErr, setLoadErr] = useState("");
  const [actionErr, setActionErr] = useState("");
  const [confirmForget, setConfirmForget] = useState(false);
  const [busyAction, setBusyAction] = useState("");
  const targetRef = useRef<HTMLDivElement | null>(null);
  const genRef = useRef(0);
  const lastKeyRef = useRef("");

  useEffect(() => {
    const curKey = `${item?.id || ""}|${aroundId || ""}`;
    const isSameSession = lastKeyRef.current === curKey;
    lastKeyRef.current = curKey;
    const gen = ++genRef.current;
    setConfirmForget(false);
    setLoadErr("");
    if (!isSameSession) {
      setActionErr(""); setBusyAction(""); setLoadingMore(false);
      setMessages([]); setNextCursor(undefined); setLoading(true);
    }
    if (!item) {
      setLoading(false);
      return;
    }
    api.getH8CMessages({
      node: item.nodeId || item.node,
      key: item.key,
      ...(item.rev != null ? { rev: item.rev } : {}),
      ...(aroundId && aroundId > 0 ? { around: aroundId, before: 12, after: 12 } : { limit: 60 }),
    }).then((res) => {
      if (gen !== genRef.current) return;
      const list = res.messages || res.items || [];
      setMessages(list);
      setNextCursor(res.next || (res.more && list.length > 0 ? list[list.length - 1].id : undefined));
    }).catch((err) => { if (gen === genRef.current) setLoadErr(err instanceof Error ? err.message : "读取 H8C 消息失败"); })
      .finally(() => { if (gen === genRef.current) setLoading(false); });
  }, [item?.id, item?.rev, aroundId, refreshTick]);

  useEffect(() => {
    if (aroundId && targetRef.current) targetRef.current.scrollIntoView({ block: "center", behavior: "smooth" });
  }, [aroundId, messages]);

  async function loadMore() {
    if (!item || !nextCursor) return;
    const gen = genRef.current;
    const activeId = item.id;
    setLoadingMore(true);
    try {
      const res = await api.getH8CMessages({ node: item.nodeId || item.node, key: item.key, ...(item.rev != null ? { rev: item.rev } : {}), after: nextCursor, limit: 60 });
      if (gen !== genRef.current || activeId !== item.id) return;
      const list = res.messages || res.items || [];
      setMessages((cur) => [...cur, ...list]);
      setNextCursor(res.next || (res.more && list.length > 0 ? list[list.length - 1].id : undefined));
    } catch (err) {
      if (gen === genRef.current) setLoadErr(err instanceof Error ? err.message : "加载更多失败");
    } finally {
      if (gen === genRef.current) setLoadingMore(false);
    }
  }

  async function handleForget() {
    if (!item) return;
    setBusyAction("forget");
    setActionErr("");
    try {
      const res = (await api.forgetH8CSession({ node: item.nodeId || item.node, key: item.key })) as { pending?: unknown[]; errors?: unknown[] } | null;
      const hasPending = Array.isArray(res?.pending) && res.pending.length > 0;
      const hasErrors = Array.isArray(res?.errors) && res.errors.length > 0;
      setConfirmForget(false);
      if (hasPending || hasErrors) {
        setActionErr(`擦除未完全完成: ${[hasPending ? `pending ${res!.pending!.length}` : "", hasErrors ? `errors ${res!.errors!.length}` : ""].filter(Boolean).join(", ")}`);
      } else onActionDone(item.id);
    } catch (err) { setActionErr(err instanceof Error ? err.message : "擦除失败"); }
    finally { setBusyAction(""); }
  }

  if (!item) return <div className="flex-1 flex items-center justify-center text-xs text-[var(--muted)]">选择一条原片查看对话流</div>;
  const shownErr = actionErr || loadErr;

  return (
    <section className="flex-1 min-w-0 flex flex-col min-h-0 h-full bg-[var(--bg)]">
      <header className="shrink-0 px-4 py-2.5 border-b border-[var(--line)] bg-[var(--surface)] flex items-center justify-between gap-3">
        <div className="flex items-center gap-2.5 min-w-0">
          <SourceBadge source={item.source} title={item.key} />
          <div className="min-w-0">
            <div className="text-[13px] font-medium text-[var(--fg)] truncate">{item.title}</div>
            <div className="flex items-center gap-1.5 text-[10.5px] orbit-mono text-[var(--muted)]">
              {item.node && <span className="inline-flex items-center gap-1"><DeviceGlyph name={item.node} size={11} />{item.node}</span>}
              {item.model && <span className="px-1.5 rounded bg-[var(--raised)] border border-[var(--line)]">{item.model}</span>}
              {item.project && <span className="truncate max-w-[200px]">{item.project}</span>}
            </div>
          </div>
        </div>

        <div className="flex items-center gap-1.5 shrink-0">
          {confirmForget ? (
            <>
              <button type="button" disabled={busyAction === "forget"} onClick={handleForget} className="icon-pill danger h-7 text-[11px]">确认全网擦除?</button>
              <button type="button" onClick={() => setConfirmForget(false)} className="icon-pill h-7 text-[11px]">取消</button>
            </>
          ) : (
            <button type="button" onClick={() => setConfirmForget(true)} className="icon-pill h-7 text-[11px] hover:border-[var(--bad)]/40 hover:text-[var(--bad)]" title="遗忘 (全网擦除)">
              <Trash2 className="w-3.5 h-3.5" />遗忘
            </button>
          )}
        </div>
      </header>

      {shownErr && <div className="px-4 py-1.5 text-[11px] text-[var(--bad)] bg-[var(--bad-bg)] border-b border-[var(--bad)]/25">{shownErr}</div>}

      <div className="flex-1 min-h-0 overflow-y-auto px-4 py-3 space-y-2.5">
        {loading && <div className="py-8 text-center text-xs text-[var(--muted)]">载入对话…</div>}
        {!loading && messages.length === 0 && <div className="py-8 text-center text-xs text-[var(--muted)]">无消息记录</div>}
        {messages.map((m, idx) => {
          const isHit = Boolean(aroundId && m.id === aroundId);
          const canDistill = item.plane === "h8c" && m.id != null && m.id > 0;
          return (
            <div key={m.id ?? m.seq ?? idx} ref={isHit ? targetRef : undefined}
              className={`group relative rounded-xl border p-3 ${isHit ? "border-[var(--corona)] bg-[var(--corona-bg)]/30" : "border-[var(--line)] bg-[var(--raised)]"}`}>
              <div className="flex items-center justify-between gap-2 mb-1.5">
                <div className="flex items-center gap-2 text-[10.5px] orbit-mono">
                  <span className={m.role === "user" ? "text-[var(--accent)] font-semibold" : "text-[var(--ok)] font-semibold"}>{m.role || "msg"}</span>
                  <span className="text-[var(--muted)]">#{m.id ?? m.seq ?? idx}</span>
                  {m.model && <span className="text-[var(--faint)]">{m.model}</span>}
                </div>
                {canDistill && (
                  <button type="button" onClick={() => onDistill(buildDistillAnchor(item, m), m.text || "")}
                    className="opacity-0 group-hover:opacity-100 transition icon-pill h-6 px-2 text-[10.5px]">
                    <BookmarkPlus className="w-3 h-3 text-[var(--corona)]" />提炼
                  </button>
                )}
              </div>
              {m.thinking && <ThinkingBlock text={m.thinking} />}
              {m.text && <div className="text-[12.5px] leading-relaxed text-[var(--fg2)] whitespace-pre-wrap break-words">{m.text}</div>}
              {m.calls && m.calls.length > 0 && <div className="mt-2 space-y-1">{m.calls.map((c, ci) => <CallChip key={c.call || ci} call={c} />)}</div>}
              {m.artifacts && m.artifacts.length > 0 && m.artifacts.map((a, ai) => <ArtifactCard key={ai} kind={a.kind} title={a.title} content={a.content} />)}
            </div>
          );
        })}
        {nextCursor != null && (
          <div className="pt-2 pb-4 flex justify-center">
            <button type="button" onClick={loadMore} disabled={loadingMore} className="icon-pill">
              {loadingMore ? "加载中…" : "加载更多"}
            </button>
          </div>
        )}
      </div>
    </section>
  );
}
