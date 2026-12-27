import { X } from "lucide-react";
import type { Account, CompileResult, H8CNodeSummary, H8CStatus, SpineView, WebChatPluginStatus } from "../../types";
import { AccessView } from "../AccessView/AccessView";
import { PrismPanel } from "../SubjectView/PrismPanel";
import { TopologyModal } from "../TopologyView/TopologyModal";

interface Props {
  prismOpen: boolean;
  onClosePrism: () => void;
  accessOpen: boolean;
  onCloseAccess: () => void;
  topoOpen: boolean;
  onCloseTopo: () => void;
  compileModal: CompileResult | null;
  onCloseCompile: () => void;
  savedTopology: string;
  knownScopes: string[];
  refreshTick: number;
  accounts: Account[];
  webchatPlugin: WebChatPluginStatus | null;
  spineView: SpineView | null;
  h8cStatus: H8CStatus | null;
  h8cNodes: H8CNodeSummary[];
  h8cOnline: boolean;
  onChanged: () => void;
  onCompileResult: (res: CompileResult) => void;
  onSelectZone: (zone: number) => void;
  onOpenAccess: () => void;
}

export function FlightModals({
  prismOpen,
  onClosePrism,
  accessOpen,
  onCloseAccess,
  topoOpen,
  onCloseTopo,
  compileModal,
  onCloseCompile,
  savedTopology,
  knownScopes,
  refreshTick,
  accounts,
  webchatPlugin,
  spineView,
  h8cStatus,
  h8cNodes,
  h8cOnline,
  onChanged,
  onCompileResult,
  onSelectZone,
  onOpenAccess,
}: Props) {
  return (
    <>
      {prismOpen && (
        <div className="fixed inset-0 z-50 bg-[var(--scrim)] flex items-center justify-center p-5" onClick={onClosePrism}>
          <div className="w-full max-w-xl max-h-[82vh] overflow-y-auto" onClick={(e) => e.stopPropagation()}>
            <PrismPanel refreshTick={refreshTick} knownScopes={knownScopes} />
          </div>
        </div>
      )}

      {accessOpen && (
        <div className="fixed inset-0 z-50 bg-[var(--scrim)] flex items-center justify-center p-5" onClick={onCloseAccess}>
          <div
            className="w-full max-w-5xl h-[84vh] rounded-2xl border border-[var(--line2)] bg-[var(--bg)] flex flex-col overflow-hidden shadow-2xl"
            onClick={(e) => e.stopPropagation()}
          >
            <div className="px-5 py-3 border-b border-[var(--line)] flex items-center justify-between">
              <span className="text-xs font-medium text-[var(--fg)]">接入</span>
              <button type="button" onClick={onCloseAccess} className="icon-btn w-6 h-6">
                <X className="w-3.5 h-3.5" />
              </button>
            </div>
            <div className="flex-1 min-h-0">
              <AccessView
                accounts={accounts}
                spineView={spineView}
                h8cNodes={h8cNodes}
                refreshTick={refreshTick}
                onChanged={onChanged}
                onCompileResult={onCompileResult}
              />
            </div>
          </div>
        </div>
      )}

      <TopologyModal
        open={topoOpen}
        onClose={onCloseTopo}
        onNavigate={(t) => {
          onCloseTopo();
          if (t === "access") onOpenAccess();
          else onSelectZone(t === "hub" ? 0 : t === "subject" ? 1 : 4);
        }}
        view={spineView}
        webchatPlugin={webchatPlugin}
        h8cStatus={h8cStatus}
        h8cNodes={h8cNodes}
        h8cOnline={h8cOnline}
      />

      {compileModal && (
        <div className="fixed inset-0 z-50 bg-[var(--scrim)] flex items-center justify-center p-5" onClick={onCloseCompile}>
          <div
            className="w-full max-w-lg rounded-2xl border border-[var(--line2)] bg-[var(--raised2)] p-4 space-y-3 shadow-2xl"
            onClick={(e) => e.stopPropagation()}
          >
            <div className="flex items-center justify-between text-xs">
              <span className="font-medium">{savedTopology.toLowerCase() === "hub-edge" ? "同步" : "编译"}</span>
              {compileModal.topology && (
                <span className="orbit-mono text-[var(--muted)]">{compileModal.topology}</span>
              )}
            </div>
            <pre className="rounded-lg border border-[var(--line)] bg-[var(--bg)] p-2.5 text-[11px] orbit-mono whitespace-pre-wrap max-h-56 overflow-y-auto text-[var(--fg2)]">
              {compileModal.output || "ok"}
            </pre>
          </div>
        </div>
      )}
    </>
  );
}
