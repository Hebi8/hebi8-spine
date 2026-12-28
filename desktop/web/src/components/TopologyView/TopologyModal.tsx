import { X } from "lucide-react";
import type { H8CNodeSummary, H8CStatus, SpineView, WebChatPluginStatus } from "../../types";
import { formatEndpointPortBadge } from "../workbenchHelpers";

export type NavTab = "hub" | "subject" | "archives" | "access";

interface Props {
  open: boolean;
  onClose: () => void;
  onNavigate: (tab: NavTab) => void;
  view: SpineView | null;
  webchatPlugin: WebChatPluginStatus | null;
  h8cStatus: H8CStatus | null;
  h8cNodes: H8CNodeSummary[];
  h8cOnline: boolean;
}

export function TopologyModal({
  open,
  onClose,
  onNavigate,
  view,
  webchatPlugin,
  h8cStatus,
  h8cNodes,
  h8cOnline,
}: Props) {
  if (!open) return null;

  const peerCount =
    h8cNodes.length || h8cStatus?.peers?.length || h8cStatus?.nodes?.length || (h8cOnline ? 1 : 0);
  const pluginPort = formatEndpointPortBadge(webchatPlugin?.endpoint);
  const pluginLabel = !webchatPlugin?.installed
    ? "optional plugin"
    : webchatPlugin.daemon_online
      ? `online · ${pluginPort}`
      : `stopped · ${pluginPort}`;
  const rev = view?.snapshot_rev ?? 0;
  const ruleCount = (view?.slot_rules || []).filter((r) => r.active).length;

  const jump = (tab: NavTab) => {
    onNavigate(tab);
    onClose();
  };

  return (
    <div
      className="fixed inset-0 z-50 bg-[var(--scrim)] flex items-center justify-center p-5"
      onClick={onClose}
    >
      <div
        className="w-full max-w-3xl rounded-2xl border border-[var(--line2)] bg-[var(--raised)] p-5 space-y-4 shadow-2xl"
        onClick={(e) => e.stopPropagation()}
      >
        <div className="flex items-center justify-between">
          <div className="flex items-center gap-2">
            <span className="text-sm font-medium text-[var(--fg)]">拓扑</span>
            <span className="orbit-mono text-[11px] text-[var(--muted)]">rev {rev}</span>
          </div>
          <button type="button" onClick={onClose} className="icon-btn" title="关闭 (Esc)">
            <X className="w-4 h-4" />
          </button>
        </div>

        <div className="rounded-xl border border-[var(--line)] bg-[var(--bg)] p-4">
          <svg viewBox="0 0 760 220" className="w-full h-auto select-none">
            <defs>
              <marker id="topo-arrow" viewBox="0 0 10 10" refX="8" refY="5" markerWidth="6" markerHeight="6" orient="auto-start-reverse">
                <path d="M 0 1 L 8 5 L 0 9 z" fill="#6c798e" />
              </marker>
            </defs>

            <path d="M 162 66 L 238 106" stroke="#88a4c3" strokeOpacity="0.55" strokeWidth="1.6" fill="none" markerEnd="url(#topo-arrow)" />
            <path d="M 162 154 L 238 118" stroke="#d4a56a" strokeOpacity="0.65" strokeWidth="1.6" strokeDasharray="4 3" fill="none" markerEnd="url(#topo-arrow)" />
            <path d="M 382 112 L 444 112" stroke="#8ec2b4" strokeOpacity="0.65" strokeWidth="1.6" fill="none" markerEnd="url(#topo-arrow)" />
            <path d="M 588 112 L 626 112" stroke="#cf7d66" strokeOpacity="0.65" strokeWidth="1.6" fill="none" markerEnd="url(#topo-arrow)" />

            <g className="cursor-pointer" onClick={() => jump("access")}>
              <rect x="20" y="34" width="142" height="62" rx="10" fill="#171f2c" stroke="#88a4c3" strokeOpacity="0.65" />
              <text x="91" y="61" textAnchor="middle" fill="#e7edf6" fontSize="13" fontWeight="600">CLI Hooks</text>
              <text x="91" y="80" textAnchor="middle" fill="#88a4c3" fontSize="10.5" fontFamily="ui-monospace, monospace">Claude · Codex · Agy</text>
            </g>

            <g className="cursor-pointer" onClick={() => jump("access")}>
              <rect x="20" y="124" width="142" height="62" rx="10" fill="#171f2c" stroke="#d4a56a" strokeOpacity="0.7" strokeDasharray="4 3" />
              <text x="91" y="151" textAnchor="middle" fill="#e7edf6" fontSize="13" fontWeight="600">h8c-webchat</text>
              <text x="91" y="170" textAnchor="middle" fill="#d4a56a" fontSize="10.5" fontFamily="ui-monospace, monospace">{pluginLabel}</text>
            </g>

            <g className="cursor-pointer" onClick={() => jump("archives")}>
              <rect x="242" y="76" width="140" height="72" rx="11" fill="#171f2c" stroke={h8cOnline ? "#8ec2b4" : "#d98276"} strokeOpacity="0.8" />
              <circle cx="260" cy="96" r="4" fill={h8cOnline ? "#8ec2b4" : "#d98276"} />
              <text x="312" y="109" textAnchor="middle" fill="#e7edf6" fontSize="13.5" fontWeight="600">H8C Mesh</text>
              <text x="312" y="129" textAnchor="middle" fill="#b2bfd2" fontSize="10.5" fontFamily="ui-monospace, monospace">{peerCount} nodes · {h8cOnline ? "online" : "offline"}</text>
            </g>

            <g className="cursor-pointer" onClick={() => jump("hub")}>
              <rect x="448" y="76" width="140" height="72" rx="11" fill="#171f2c" stroke="#9ab3d4" strokeOpacity="0.8" />
              <text x="518" y="109" textAnchor="middle" fill="#e7edf6" fontSize="13.5" fontWeight="600">H8S Ledger</text>
              <text x="518" y="129" textAnchor="middle" fill="#b2bfd2" fontSize="10.5" fontFamily="ui-monospace, monospace">rev {rev} · {view?.trunk_nodes?.length || 0} nodes</text>
            </g>

            <g className="cursor-pointer" onClick={() => jump("subject")}>
              <rect x="630" y="76" width="114" height="72" rx="11" fill="#171f2c" stroke="#cf7d66" strokeOpacity="0.8" />
              <text x="687" y="109" textAnchor="middle" fill="#e7edf6" fontSize="13" fontWeight="600">S1–S3 Prism</text>
              <text x="687" y="129" textAnchor="middle" fill="#cf7d66" fontSize="10.5" fontFamily="ui-monospace, monospace">{ruleCount} rules</text>
            </g>
          </svg>
        </div>
      </div>
    </div>
  );
}
