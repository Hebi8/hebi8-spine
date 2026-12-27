import { useEffect, useState } from "react";
import { Plus, RefreshCw, Save, Trash2, X } from "lucide-react";
import { api, resolveInheritedAccount, visibleDomainsForScope } from "../../api";
import type { Account } from "../../types";
import { SourceBadge, parseAnchorSource } from "../icons/SourceIcons";
import { accountRowKey, buildAccountPatch, buildAccountSavePayload } from "../workbenchHelpers";

interface Props {
  accounts: Account[];
  domains: string[];
  scopeVisibility?: Record<string, string[]>;
  onChanged: () => void;
}

export function AccountMatrixCard({ accounts, domains, scopeVisibility, onChanged }: Props) {
  const [drafts, setDrafts] = useState<Record<string, Account>>({});
  const [busyKey, setBusyKey] = useState("");
  const [notice, setNotice] = useState("");
  const [adding, setAdding] = useState(false);
  const [newAcct, setNewAcct] = useState<Account>({
    provider: "gemini",
    account_key: "*",
    label: "",
    scope: "workspace:general",
    domain: "",
    inject_mode: "manual",
    compile_policy: "compile",
  });

  useEffect(() => {
    setDrafts((prev) => {
      const next: Record<string, Account> = {};
      for (const a of accounts) {
        const k = accountRowKey(a);
        if (prev[k]) next[k] = prev[k];
      }
      return next;
    });
  }, [accounts]);

  const getRow = (a: Account) => drafts[accountRowKey(a)] || a;

  function patchRow(orig: Account, patch: Partial<Account>) {
    const k = accountRowKey(orig);
    setDrafts((prev) => ({
      ...prev,
      [k]: buildAccountPatch(orig, prev[k] || orig, patch, accounts, domains, scopeVisibility),
    }));
  }

  function updateNewScope(scope: string) {
    const allowed = visibleDomainsForScope(scope || "workspace:general", domains, scopeVisibility);
    setNewAcct((prev) => ({
      ...prev,
      scope,
      domain: prev.domain && !allowed.includes(prev.domain) ? "" : prev.domain,
    }));
  }

  async function saveRow(orig: Account) {
    const cur = getRow(orig);
    const k = accountRowKey(orig);
    setBusyKey(k);
    setNotice("");
    try {
      await api.saveAccount(buildAccountSavePayload(orig, cur));
      setDrafts((prev) => { const next = { ...prev }; delete next[k]; return next; });
      setNotice(`已保存 ${cur.provider}/${cur.account_key}`);
      onChanged();
    } catch (err) { setNotice(err instanceof Error ? err.message : "保存失败"); }
    finally { setBusyKey(""); }
  }

  async function removeRow(a: Account) {
    const k = accountRowKey(a);
    setBusyKey(k); setNotice("");
    try { await api.deleteAccount(a.provider, a.account_key); onChanged(); }
    catch (err) { setNotice(err instanceof Error ? err.message : "删除失败"); }
    finally { setBusyKey(""); }
  }

  async function createRule(e: React.FormEvent) {
    e.preventDefault();
    if (!newAcct.provider.trim() || !newAcct.account_key.trim()) return;
    setBusyKey("new");
    try {
      await api.saveAccount({ ...newAcct, provider: newAcct.provider.trim(), account_key: newAcct.account_key.trim(), discovered: false });
      setAdding(false); onChanged();
    } catch (err) { setNotice(err instanceof Error ? err.message : "新增失败"); }
    finally { setBusyKey(""); }
  }

  const newAllowed = visibleDomainsForScope(newAcct.scope || "workspace:general", domains, scopeVisibility);

  return (
    <section className="orbit-panel space-y-2.5">
      <div className="orbit-panel-head mb-0.5">
        <span className="text-[var(--fg2)]">WebChat 账号路由矩阵</span>
        <div className="flex items-center gap-2">
          {notice && <span className="text-[10.5px] text-[var(--ok)] truncate max-w-[160px]">{notice}</span>}
          <button type="button" onClick={() => setAdding((v) => !v)} className="icon-btn w-6 h-6" title="新增账号规则">
            {adding ? <X className="w-3.5 h-3.5" /> : <Plus className="w-3.5 h-3.5" />}
          </button>
        </div>
      </div>

      {adding && (
        <form onSubmit={createRule} className="rounded-lg border border-[var(--line2)] bg-[var(--surface)] p-2.5 space-y-2 text-[11px]">
          <div className="grid grid-cols-3 gap-1.5">
            <select value={newAcct.provider} onChange={(e) => setNewAcct({ ...newAcct, provider: e.target.value })} className="h-7 px-2 rounded border border-[var(--line)] bg-[var(--bg)]">
              <option value="gemini">gemini</option><option value="chatgpt">chatgpt</option><option value="claude">claude</option><option value="*">*</option>
            </select>
            <input value={newAcct.account_key} onChange={(e) => setNewAcct({ ...newAcct, account_key: e.target.value })} placeholder="account_key" className="h-7 px-2 rounded border border-[var(--line)] bg-[var(--bg)] orbit-mono" />
            <input value={newAcct.label || ""} onChange={(e) => setNewAcct({ ...newAcct, label: e.target.value })} placeholder="备注名" className="h-7 px-2 rounded border border-[var(--line)] bg-[var(--bg)]" />
          </div>
          <div className="flex items-center gap-1.5 flex-wrap">
            <input value={newAcct.scope || ""} onChange={(e) => updateNewScope(e.target.value)} placeholder="scope" className="flex-1 min-w-[100px] h-7 px-2 rounded border border-[var(--line)] bg-[var(--bg)] orbit-mono" />
            <select
              value={newAcct.compile_policy || "compile"}
              onChange={(e) => setNewAcct({ ...newAcct, compile_policy: e.target.value as Account["compile_policy"] })}
              className="h-7 px-1.5 rounded border border-[var(--line)] bg-[var(--bg)]"
              title="控制 h8s compile 是否编译该账号原片（原片采集入 h8c 由 h8c-webchat 管理）"
            >
              <option value="compile">参与编译</option>
              <option value="archive_only">仅归档免编译</option>
            </select>
            <select
              value={newAcct.inject_mode || "manual"}
              onChange={(e) => setNewAcct({ ...newAcct, inject_mode: e.target.value as Account["inject_mode"] })}
              className="h-7 px-1.5 rounded border border-[var(--line)] bg-[var(--bg)]"
              title="控制浏览器扩展开局上下文注入方式"
            >
              <option value="auto">自动注入</option>
              <option value="manual">手动注入</option>
              <option value="off">关闭注入</option>
            </select>
            <select value={newAcct.domain || ""} onChange={(e) => setNewAcct({ ...newAcct, domain: e.target.value })} className="h-7 px-1.5 rounded border border-[var(--line)] bg-[var(--bg)]">
              <option value="">跟随场域</option>{newAllowed.map((d) => <option key={d} value={d}>{d}</option>)}
            </select>
            <button type="submit" disabled={busyKey === "new"} className="icon-pill primary h-7 px-2.5 text-[11px]">添加</button>
          </div>
        </form>
      )}

      <div className="space-y-1.5">
        {accounts.length === 0 && <div className="py-4 text-center text-[11px] text-[var(--muted)]">暂无账号路由规则</div>}
        {accounts.map((orig) => {
          const row = getRow(orig);
          const k = accountRowKey(orig);
          const dirty = Boolean(drafts[k]);
          const isGlobal = orig.provider === "*" && orig.account_key === "*";
          const inherited = orig.discovered ? resolveInheritedAccount(accounts, orig.provider, orig.account_key) : null;
          const effCompile = (row.discovered ? inherited?.compile_policy : row.compile_policy) || "compile";
          const effInject = (row.discovered ? inherited?.inject_mode : row.inject_mode) || "manual";
          const dom = (row.discovered ? inherited?.domain : row.domain) || "";
          const allowed = visibleDomainsForScope((row.discovered ? inherited?.scope : row.scope) || "workspace:general", domains, scopeVisibility);
          const cycle = ["", ...allowed];
          const nextDom = cycle[(cycle.indexOf(dom) + 1) % cycle.length] ?? "";
          const src = parseAnchorSource(`webchat:${orig.provider}`).source;

          return (
            <div key={k} className="rounded-lg border border-[var(--line)] bg-[var(--surface)] px-2.5 py-2 space-y-1.5">
              <div className="flex items-center justify-between gap-2">
                <div className="flex items-center gap-2 min-w-0">
                  <SourceBadge source={src} size="sm" title={`${orig.provider}:${orig.account_key}`} />
                  <input value={row.label || ""} onChange={(e) => patchRow(orig, { label: e.target.value })} placeholder={orig.account_key} className="w-28 bg-transparent text-[12px] text-[var(--fg)] focus:outline-none border-b border-transparent focus:border-[var(--accent)] truncate" />
                  {row.discovered && <span className="text-[9.5px] orbit-mono px-1 rounded border border-[var(--warn)]/40 bg-[var(--warn-bg)] text-[var(--warn)] shrink-0">待确认路由</span>}
                </div>
                <div className="flex items-center gap-1 shrink-0">
                  <button type="button" onClick={() => patchRow(orig, { domain: nextDom })} title={`切换域 (${dom || "跟随场域 (默认)"} -> ${nextDom || "跟随场域 (默认)"})`} className="icon-pill h-6 px-2 text-[10.5px] orbit-mono">
                    <span className={`orbit-dot ${dom === "life" ? "corona" : dom === "" ? "off" : ""}`} />
                    {dom || "跟随场域 (默认)"}
                  </button>
                  <button type="button" disabled={busyKey === k || !dirty} onClick={() => saveRow(orig)} title="保存" className="icon-btn w-6 h-6 disabled:opacity-35">
                    {busyKey === k ? <RefreshCw className="w-3 h-3 animate-spin" /> : <Save className="w-3.5 h-3.5 text-[var(--ok)]" />}
                  </button>
                  {!isGlobal && <button type="button" disabled={busyKey === k} onClick={() => removeRow(orig)} title="删除" className="icon-btn w-6 h-6 hover:text-[var(--bad)]"><Trash2 className="w-3.5 h-3.5" /></button>}
                </div>
              </div>
              <div className="flex items-center justify-between gap-2 flex-wrap">
                <div className="flex items-center gap-1.5">
                  <div className="nav-seg p-0.5" title="控制 h8s compile 编译策略（原片仍按 h8c-webchat 配置归档）">
                    {([
                      ["compile", "参与编译"],
                      ["archive_only", "仅归档免编译"],
                    ] as const).map(([id, label]) => (
                      <button
                        key={id}
                        type="button"
                        onClick={() => patchRow(orig, { compile_policy: id })}
                        className={`nav-btn py-0.5 px-2 text-[10.5px] ${!row.discovered && effCompile === id ? "active" : ""}`}
                      >
                        {label}
                      </button>
                    ))}
                  </div>
                  <select
                    value={effInject}
                    onChange={(e) => patchRow(orig, { inject_mode: e.target.value as Account["inject_mode"] })}
                    title="控制浏览器扩展开局上下文注入方式"
                    className="h-6 px-1.5 rounded border border-[var(--line)] bg-[var(--bg)] text-[10.5px] text-[var(--fg2)] focus:outline-none focus:border-[var(--accent)]"
                  >
                    <option value="auto">自动注入</option>
                    <option value="manual">手动注入</option>
                    <option value="off">关闭注入</option>
                  </select>
                </div>
                <input
                  value={row.scope || ""}
                  onChange={(e) => patchRow(orig, { scope: e.target.value })}
                  placeholder={inherited?.scope || "workspace:general"}
                  className="flex-1 min-w-[90px] max-w-[160px] h-6 px-2 rounded border border-[var(--line)] bg-[var(--bg)] orbit-mono text-[10.5px] text-[var(--fg2)] focus:outline-none focus:border-[var(--accent)]"
                />
              </div>
            </div>
          );
        })}
      </div>
    </section>
  );
}
