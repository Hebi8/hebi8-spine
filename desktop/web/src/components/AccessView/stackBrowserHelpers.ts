import type {
  CodeSignSummary,
  SafariExtensionStatus,
  StackComponentStatus,
  StackInstallResponse,
  StackStatusResponse,
  WebChatPluginStatus,
} from "../../typesExt.ts";

export interface CodeSignBadgeInfo {
  label: string;
  tone: "ok" | "muted" | "warn";
}

export function formatCodeSignBadge(cs?: CodeSignSummary | null): CodeSignBadgeInfo | null {
  if (!cs) return null;
  if (cs.signed && !cs.adhoc && cs.team_id && (cs.authority || "").startsWith("Developer ID Application:")) {
    return { label: "Developer ID", tone: "ok" };
  }
  if (cs.signed && cs.adhoc) {
    return { label: "Ad-hoc", tone: "muted" };
  }
  if (cs.signed) {
    return { label: "本地签名", tone: "warn" };
  }
  return { label: "未签名", tone: "warn" };
}

function normVersion(raw?: string): string {
  return (raw || "").trim().replace(/^v/, "");
}

// Preserves previous remote check results (latest_version, check_error, checked_at_ms)
// when a fast local check=0 refresh arrives from unrelated WS invalidations.
export function mergeLocalStackStatus(
  prev: StackStatusResponse | null,
  next: StackStatusResponse,
): StackStatusResponse {
  if (next.checked_at_ms && next.checked_at_ms > 0) {
    return next;
  }
  if (!prev || !prev.checked_at_ms) {
    return next;
  }
  const merged: Record<string, StackComponentStatus> = {};
  for (const [key, comp] of Object.entries(next.components || {})) {
    const old = prev.components?.[key];
    if (!old) {
      merged[key] = comp;
      continue;
    }
    const latest = comp.latest_version || old.latest_version || "";
    const hasLiveReleaseEval = Boolean(comp.latest_version);
    const checkError = comp.check_error || old.check_error || "";
    const curNorm = normVersion(comp.current_version);
    const updateAvailable = hasLiveReleaseEval
      ? Boolean(comp.installed && comp.update_available)
      : Boolean(comp.installed && latest) &&
        (curNorm !== normVersion(latest) || key === "webchat") &&
        curNorm === normVersion(old.current_version) &&
        Boolean(old.update_available);
    merged[key] = {
      ...comp,
      latest_version: latest || undefined,
      check_error: checkError || undefined,
      update_available: updateAvailable,
    };
  }
  return {
    ...next,
    checked_at_ms: prev.checked_at_ms,
    components: merged,
  };
}

export type ComponentUpdateState =
  | "not_installed"
  | "update_available"
  | "check_failed"
  | "up_to_date"
  | "unchecked";

export function getComponentUpdateState(
  comp?: StackComponentStatus | null,
  checkedAtMs?: number,
): ComponentUpdateState {
  if (!comp || !comp.installed) return "not_installed";
  if (comp.update_available && comp.latest_version) return "update_available";
  if (comp.check_error) return "check_failed";
  if (checkedAtMs && checkedAtMs > 0 && comp.latest_version) return "up_to_date";
  return "unchecked";
}

// Formats a user-home managed extension path into a compact ~/... display string without
// hardcoding any OS username.
export function formatManagedExtensionPath(raw?: string | null): string {
  const trimmed = (raw || "").trim();
  if (!trimmed) return "";
  return trimmed.replace(/^\/(?:Users|home)\/[^/]+(\/.*)?$/, (_, rest: string | undefined) => `~${rest || ""}`);
}

export interface SafariExtensionBadgeInfo {
  label: string;
  tone: "ok" | "warn" | "muted";
}

export function describeSafariExtensionStatus(
  ext?: SafariExtensionStatus | null,
): SafariExtensionBadgeInfo | null {
  if (!ext || !ext.supported) return null;
  if (ext.ephemeral_host) {
    return { label: "临时卷运行中，请先拖入 /Applications", tone: "warn" };
  }
  if (!ext.appex_installed) {
    return { label: "未安装 Safari .appex 宿主", tone: "muted" };
  }
  if (ext.pluginkit_registered) {
    return { label: "PlugInKit 已注册", tone: "ok" };
  }
  return { label: "待注册 PlugInKit", tone: "warn" };
}

export function needsSafariRestartAfterInstall(res?: StackInstallResponse | null): boolean {
  if (!res) return false;
  return Boolean(res.safari_restart_needed || res.results?.some((r) => Boolean(r.safari_restart_needed)));
}

export function shouldShowWebChatPluginCard(plugin?: WebChatPluginStatus | null): boolean {
  if (!plugin) return false;
  if (plugin.installed) return true;
  const sf = plugin.safari_extension;
  return Boolean(sf?.supported && (sf.appex_installed || sf.stale_safari_handle || sf.ephemeral_host));
}
