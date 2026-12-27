import type { Account, CompileResult, H8CNodeSummary, SpineView } from "../../types";
import { AccountMatrixCard } from "./AccountMatrixCard";
import { GlobalStrategyPanel } from "./GlobalStrategyPanel";
import { ThisMacPanel } from "./ThisMacPanel";

interface Props {
  accounts: Account[];
  spineView: SpineView | null;
  h8cNodes: H8CNodeSummary[];
  refreshTick: number;
  onChanged: () => void;
  onCompileResult: (res: CompileResult) => void;
}

export function AccessView({
  accounts,
  spineView,
  h8cNodes,
  refreshTick,
  onChanged,
  onCompileResult,
}: Props) {
  return (
    <div className="h-full overflow-y-auto px-5 py-4 max-w-[1320px] mx-auto">
      <div className="grid grid-cols-1 lg:grid-cols-2 gap-4 items-start">
        <div className="space-y-2">
          <div className="text-[11px] orbit-mono text-[var(--muted)] px-1 tracking-wide">
            本机挂载 · This Mac
          </div>
          <ThisMacPanel
            refreshTick={refreshTick}
            onChanged={onChanged}
          />
        </div>

        <div className="space-y-2">
          <div className="text-[11px] orbit-mono text-[var(--muted)] px-1 tracking-wide">
            全网网格与策略 · Global
          </div>
          <div className="space-y-4">
            <GlobalStrategyPanel
              h8cNodes={h8cNodes}
              refreshTick={refreshTick}
              onChanged={onChanged}
              onCompileResult={onCompileResult}
            />
            <AccountMatrixCard
              accounts={accounts}
              domains={spineView?.domains || ["work", "life"]}
              scopeVisibility={spineView?.scope_visibility}
              onChanged={onChanged}
            />
          </div>
        </div>
      </div>
    </div>
  );
}
