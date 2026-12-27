import { X } from "lucide-react";
import type { H8CMessage } from "../../types";
import { SourceBadge, parseAnchorSource } from "../icons/SourceIcons";

export interface AnchorPopoverState {
  ref: string;
  loading: boolean;
  error: string;
  msgs: H8CMessage[];
}

interface Props {
  popover: AnchorPopoverState | null;
  onClose: () => void;
  onOpenInCaudal: (target: { node?: string; key?: string; aroundId?: number; rev?: number }) => void;
}

export function AnchorPopoverModal({ popover, onClose, onOpenInCaudal }: Props) {
  if (!popover) return null;
  const parsed = parseAnchorSource(popover.ref);

  return (
    <div className="fixed inset-0 z-50 bg-[var(--scrim)] flex items-center justify-center p-4" onClick={onClose}>
      <div
        className="w-full max-w-lg rounded-xl border border-[var(--line2)] bg-[var(--raised2)] p-4 space-y-2.5 shadow-2xl"
        onClick={(e) => e.stopPropagation()}
      >
        <div className="flex items-center justify-between gap-2">
          <div className="flex items-center gap-2 min-w-0">
            <SourceBadge rawRef={popover.ref} size="sm" />
            <span className="orbit-mono text-[11px] text-[var(--fg2)] truncate">{popover.ref}</span>
          </div>
          <div className="flex items-center gap-1.5 shrink-0">
            {parsed.scheme === "h8c" && parsed.key && (
              <button
                type="button"
                onClick={() => {
                  onClose();
                  onOpenInCaudal({
                    node: parsed.node,
                    key: parsed.key,
                    aroundId: parsed.messageId,
                    rev: parsed.rev,
                  });
                }}
                className="icon-pill primary h-6 px-2 text-[10.5px]"
              >
                原片
              </button>
            )}
            <button type="button" onClick={onClose} className="icon-btn w-6 h-6">
              <X className="w-3.5 h-3.5" />
            </button>
          </div>
        </div>

        {popover.loading && <div className="py-4 text-center text-xs text-[var(--muted)]">读取中…</div>}
        {popover.error && <div className="py-2 text-xs text-[var(--bad)]">{popover.error}</div>}
        <div className="space-y-1.5 max-h-72 overflow-y-auto">
          {popover.msgs.map((m, idx) => (
            <div key={m.id || idx} className="rounded-lg border border-[var(--line)] bg-[var(--surface)] px-2.5 py-2 text-xs">
              <div className="orbit-mono text-[10px] text-[var(--muted)] mb-1">
                {m.role || "msg"} #{m.id ?? m.seq ?? idx}
              </div>
              <div className="text-[var(--fg2)] whitespace-pre-wrap break-words line-clamp-5">{m.text || "—"}</div>
            </div>
          ))}
        </div>
      </div>
    </div>
  );
}
