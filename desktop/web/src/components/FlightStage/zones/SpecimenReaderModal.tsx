import { ArrowLeft, X } from "lucide-react";
import { ArchiveReaderPane } from "../../ArchivesView/ArchiveReaderPane";
import type { UnifiedArchiveItem } from "../../ArchivesView/archiveHelpers";

interface Props {
  item: UnifiedArchiveItem | null;
  aroundId?: number;
  refreshTick: number;
  onClose: () => void;
  onDistill: (anchor: string, quote: string) => void;
  onActionDone: (removedId?: string) => void;
}

export function SpecimenReaderModal({
  item,
  aroundId,
  refreshTick,
  onClose,
  onDistill,
  onActionDone,
}: Props) {
  if (!item) return null;

  return (
    <div
      className="fixed inset-0 z-40 bg-[var(--scrim)] backdrop-blur-sm flex items-center justify-center p-4 md:p-7"
      onClick={onClose}
    >
      <div
        className="folio-sheet-enter w-full max-w-4xl h-[84vh] rounded-2xl border border-[var(--line2)] bg-[var(--bg)]/95 flex flex-col overflow-hidden shadow-2xl"
        onClick={(e) => e.stopPropagation()}
      >
        <div className="shrink-0 px-4 py-2.5 border-b border-[var(--line)] flex items-center justify-between gap-2 bg-[var(--surface)]">
          <button
            type="button"
            onClick={onClose}
            className="icon-pill h-7 px-2.5 text-[11px]"
          >
            <ArrowLeft className="w-3.5 h-3.5" />
            返回馆藏
          </button>
          <span className="orbit-mono text-[10.5px] text-[var(--muted)] truncate">
            {item.node ? `${item.node}/` : ""}{item.key}
          </span>
          <button type="button" onClick={onClose} className="icon-btn w-7 h-7">
            <X className="w-3.5 h-3.5" />
          </button>
        </div>

        <div className="flex-1 min-h-0 flex flex-col">
          <ArchiveReaderPane
            item={item}
            aroundId={aroundId}
            refreshTick={refreshTick}
            onDistill={onDistill}
            onActionDone={(removedId) => {
              onActionDone(removedId);
              if (removedId) onClose();
            }}
          />
        </div>
      </div>
    </div>
  );
}
