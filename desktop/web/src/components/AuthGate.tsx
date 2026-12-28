import { useState, type FormEvent } from "react";
import { KeyRound } from "lucide-react";
import { SpineMark } from "./icons/SourceIcons";
import { loginWithPairingToken } from "../api";

interface Props {
  onAuthenticated: () => void;
}

export function AuthGate({ onAuthenticated }: Props) {
  const [input, setInput] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  async function handleSubmit(e: FormEvent) {
    e.preventDefault();
    setBusy(true);
    setError("");
    try {
      await loginWithPairingToken(input);
      onAuthenticated();
    } catch (err) {
      setError(err instanceof Error ? err.message : "验证失败");
    } finally {
      setBusy(false);
    }
  }

  const listenHost =
    typeof window !== "undefined" && window.location.host
      ? window.location.host
      : "127.0.0.1:17880";

  return (
    <div className="min-h-screen flex flex-col bg-[#0e1214]">
      <div className="swc-topbar shrink-0 select-none" />
      <div className="flex-1 flex items-center justify-center p-6">
        <div className="w-full max-w-md rounded-2xl border border-[#24302e] bg-[#141a1c] p-7 shadow-2xl">
          <div className="flex items-center gap-3 mb-4">
            <div className="p-2.5 rounded-xl bg-[#1d2826] text-[#9fd3bb]">
              <SpineMark size={22} />
            </div>
            <div>
              <h1 className="text-lg font-semibold tracking-tight text-[#eef4f1]">Spine 工作台</h1>
              <p className="text-xs text-[#8fa19e]">仅绑定本机 {listenHost} · 会话鉴权</p>
            </div>
          </div>

          <form onSubmit={handleSubmit} className="space-y-4">
            <div>
              <label className="block text-xs font-medium text-[#b8c7c4] mb-1.5">
                配对令牌或配对 JSON
              </label>
              <div className="relative">
                <KeyRound className="w-4 h-4 text-[#6d807d] absolute left-3 top-3" />
                <input
                  type="password"
                  value={input}
                  onChange={(e) => setInput(e.target.value)}
                  placeholder="粘贴 spine.token 内容或配对 JSON"
                  autoFocus
                  className="w-full rounded-lg border border-[#2c3a37] bg-[#0f1416] pl-9 pr-3 py-2.5 text-xs font-mono text-[#eef4f1] focus:outline-none focus:border-[#7fb19b]"
                />
              </div>
            </div>

            <div className="rounded-lg bg-[#101517] border border-[#1f2927] p-3 text-xs text-[#8ea09d] space-y-1">
              <p>在终端运行以下命令获取本机令牌或直接打开工作台：</p>
              <code className="block font-mono text-[#cfe0dc] select-all">spine daemon --print-token</code>
              <p className="pt-1 text-[11px] text-[#6f827f]">
                也可运行 <code className="font-mono text-[#cfe0dc]">spine open</code> 自动通过一次性票据免密进入。
              </p>
            </div>

            {error && (
              <p className="text-xs text-[#f0a875] bg-[#2a1d17] border border-[#4a3022] rounded-lg px-3 py-2">
                {error}
              </p>
            )}

            <button
              type="submit"
              disabled={busy || !input.trim()}
              className="w-full rounded-lg bg-[#e2eae7] hover:bg-white disabled:opacity-50 text-[#14191b] font-semibold text-xs py-2.5 transition cursor-pointer"
            >
              {busy ? "验证中…" : "解锁本地工作台"}
            </button>
          </form>
        </div>
      </div>
    </div>
  );
}
