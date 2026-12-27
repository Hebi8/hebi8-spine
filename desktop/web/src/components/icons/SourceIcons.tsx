import {
  normalizeSourceToken,
  parseAnchorSource,
  parseDeviceKind,
  type DeviceKind,
  type ParsedAnchor,
  type SourceKind,
} from "./sourceParser";

export { parseAnchorSource, parseDeviceKind, normalizeSourceToken };
export type { DeviceKind, ParsedAnchor, SourceKind };

export const SOURCE_META: Record<SourceKind, { label: string; badgeClass: string }> = {
  claude: { label: "Claude Code", badgeClass: "src-claude-cli" },
  codex: { label: "Codex", badgeClass: "src-codex" },
  antigravity: { label: "Antigravity", badgeClass: "src-antigravity" },
  hermes: { label: "Hermes", badgeClass: "src-hermes" },
  gemini: { label: "Gemini", badgeClass: "src-web-gemini" },
  chatgpt: { label: "ChatGPT", badgeClass: "src-web-chatgpt" },
  "claude-web": { label: "Claude Web", badgeClass: "src-web-claude" },
  staging: { label: "webchat.db", badgeClass: "src-staging" },
  unknown: { label: "未知来源", badgeClass: "src-unknown" },
};

export function SourceGlyph({ source, size = 13 }: { source: SourceKind; size?: number }) {
  switch (source) {
    case "claude":
      return (
        <svg width={size} height={size} viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.6" strokeLinecap="round">
          <path d="M8 1.8v12.4M1.8 8h12.4M3.6 3.6l8.8 8.8M12.4 3.6l-8.8 8.8" />
        </svg>
      );
    case "codex":
      return (
        <svg width={size} height={size} viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" strokeLinejoin="round">
          <path d="M8 1.6l5.4 3.1v6.6L8 14.4l-5.4-3.1V4.7L8 1.6z" />
          <path d="M5.6 6.8L7.2 8l-1.6 1.2M8.4 9.6h2" />
        </svg>
      );
    case "antigravity":
      return (
        <svg width={size} height={size} viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" strokeLinejoin="round">
          <path d="M2.2 10.6c2.6-5.2 6.2-6.8 11.6-6.2-2.4 3.6-4.8 6-9.2 7.2" />
          <circle cx="11.8" cy="10.2" r="1.4" fill="currentColor" stroke="none" />
        </svg>
      );
    case "hermes":
      return (
        <svg width={size} height={size} viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.6" strokeLinecap="round" strokeLinejoin="round">
          <path d="M9.2 1.8L3.6 9h4.1l-1 5.2L12.4 7H8.2l1-5.2z" />
        </svg>
      );
    case "gemini":
      return (
        <svg width={size} height={size} viewBox="0 0 16 16" fill="currentColor">
          <path d="M8 1.5c.45 3.6 2.9 6.05 6.5 6.5-3.6.45-6.05 2.9-6.5 6.5-.45-3.6-2.9-6.05-6.5-6.5 3.6-.45 6.05-2.9 6.5-6.5z" />
        </svg>
      );
    case "chatgpt":
      return (
        <svg width={size} height={size} viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.4">
          <ellipse cx="8" cy="8" rx="6" ry="2.6" />
          <ellipse cx="8" cy="8" rx="6" ry="2.6" transform="rotate(60 8 8)" />
          <ellipse cx="8" cy="8" rx="6" ry="2.6" transform="rotate(120 8 8)" />
        </svg>
      );
    case "claude-web":
      return (
        <svg width={size} height={size} viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round">
          <circle cx="8" cy="8" r="2.8" />
          <path d="M8 1.8v1.6M8 12.6v1.6M1.8 8h1.6M12.6 8h1.6M3.6 3.6l1.1 1.1M11.3 11.3l1.1 1.1M12.4 3.6l-1.1 1.1M4.7 11.3l-1.1 1.1" />
        </svg>
      );
    case "staging":
      return (
        <svg width={size} height={size} viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.4" strokeLinecap="round" strokeLinejoin="round">
          <path d="M8 2l5.2 2.9v6.2L8 14 2.8 11.1V4.9L8 2z" />
          <path d="M2.8 4.9L8 7.8l5.2-2.9M8 7.8V14" strokeDasharray="2 1.5" />
        </svg>
      );
    default:
      return (
        <svg width={size} height={size} viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.5">
          <circle cx="8" cy="8" r="4.5" strokeDasharray="2 2" />
        </svg>
      );
  }
}

export function SourceBadge({
  source,
  rawRef,
  size = "md",
  title,
}: {
  source?: SourceKind;
  rawRef?: string;
  size?: "sm" | "md";
  title?: string;
}) {
  const resolved = source || parseAnchorSource(rawRef || "").source;
  const meta = SOURCE_META[resolved] || SOURCE_META.unknown;
  return (
    <span
      title={title || rawRef || meta.label}
      className={`src-badge ${size === "sm" ? "src-badge-sm" : ""} ${meta.badgeClass}`}
    >
      <SourceGlyph source={resolved} size={size === "sm" ? 11 : 13} />
    </span>
  );
}

export function DeviceGlyph({
  device,
  name,
  size = 14,
}: {
  device?: DeviceKind;
  name?: string;
  size?: number;
}) {
  const kind = device || parseDeviceKind(name || "");
  if (kind === "mini") {
    return (
      <svg width={size} height={size} viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.5">
        <rect x="2" y="4.5" width="12" height="7" rx="1.8" />
        <circle cx="11.5" cy="9.2" r="0.7" fill="currentColor" stroke="none" />
      </svg>
    );
  }
  if (kind === "macbook") {
    return (
      <svg width={size} height={size} viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" strokeLinejoin="round">
        <rect x="2.6" y="3" width="10.8" height="7.4" rx="1.2" />
        <path d="M1.2 12.6h13.6" />
      </svg>
    );
  }
  if (kind === "server") {
    return (
      <svg width={size} height={size} viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round">
        <rect x="2.5" y="2.2" width="11" height="4.5" rx="1" />
        <rect x="2.5" y="9.3" width="11" height="4.5" rx="1" />
        <path d="M5 4.4h.01M5 11.5h.01M8.5 4.4h2.5M8.5 11.5h2.5" />
      </svg>
    );
  }
  return (
    <svg width={size} height={size} viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" strokeLinejoin="round">
      <rect x="3" y="3" width="10" height="10" rx="2" />
      <path d="M6.2 8h3.6M8 6.2v3.6" />
    </svg>
  );
}

export function SpineMark({ size = 17 }: { size?: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 24 24" fill="none" className="shrink-0" aria-hidden="true">
      <path d="M 14.3 2.7 C 9.2 8.8 17.0 15.2 11.8 21.3" stroke="var(--accent, #9ab3d4)" strokeWidth="1.55" strokeLinecap="round" />
      <circle cx="14.3" cy="2.7" r="1.35" fill="currentColor" />
      <line x1="7.2" y1="6.0" x2="10.6" y2="6.4" stroke="currentColor" strokeOpacity="0.92" strokeWidth="1.95" strokeLinecap="round" />
      <line x1="14.1" y1="6.8" x2="16.5" y2="8.2" stroke="var(--accent, #9ab3d4)" strokeOpacity="0.78" strokeWidth="1.35" strokeLinecap="round" />
      <line x1="6.1" y1="10.7" x2="10.8" y2="10.5" stroke="currentColor" strokeWidth="2.15" strokeLinecap="round" />
      <line x1="14.4" y1="10.7" x2="17.3" y2="12.3" stroke="var(--accent, #9ab3d4)" strokeOpacity="0.86" strokeWidth="1.4" strokeLinecap="round" />
      <line x1="7.4" y1="15.1" x2="11.6" y2="14.7" stroke="currentColor" strokeOpacity="0.92" strokeWidth="2.05" strokeLinecap="round" />
      <line x1="15.2" y1="14.8" x2="18.0" y2="16.4" stroke="var(--accent, #9ab3d4)" strokeOpacity="0.78" strokeWidth="1.35" strokeLinecap="round" />
      <line x1="8.1" y1="18.1" x2="11.0" y2="18.5" stroke="currentColor" strokeOpacity="0.62" strokeWidth="1.8" strokeLinecap="round" />
      <line x1="14.4" y1="18.8" x2="16.5" y2="20.0" stroke="var(--accent, #9ab3d4)" strokeOpacity="0.58" strokeWidth="1.25" strokeLinecap="round" />
    </svg>
  );
}
