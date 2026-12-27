import type { UnifiedArchiveItem } from "../../ArchivesView/archiveHelpers.ts";
import type { SourceKind } from "../../icons/SourceIcons.tsx";

export interface SpecimenPalette {
  label: string;
  bg: string;
  border: string;
  hoverBorder: string;
  pin: string;
  rim: string;
  glow: string;
}

export const SPECIMEN_PALETTES: Record<SourceKind, SpecimenPalette> = {
  antigravity: {
    label: "Antigravity",
    bg: "linear-gradient(166deg, rgba(36, 54, 104, 0.62) 0%, rgba(14, 21, 44, 0.90) 100%)",
    border: "rgba(154, 182, 255, 0.28)",
    hoverBorder: "rgba(176, 200, 255, 0.58)",
    pin: "#a2bcff",
    rim: "rgba(158, 186, 255, 0.52)",
    glow: "0 14px 34px -12px rgba(96, 134, 235, 0.28)",
  },
  codex: {
    label: "Codex",
    bg: "linear-gradient(166deg, rgba(19, 68, 60, 0.62) 0%, rgba(9, 28, 28, 0.90) 100%)",
    border: "rgba(124, 214, 192, 0.28)",
    hoverBorder: "rgba(150, 234, 212, 0.58)",
    pin: "#82dac3",
    rim: "rgba(128, 218, 196, 0.50)",
    glow: "0 14px 34px -12px rgba(68, 178, 154, 0.26)",
  },
  claude: {
    label: "Claude CLI",
    bg: "linear-gradient(166deg, rgba(86, 46, 25, 0.62) 0%, rgba(29, 17, 12, 0.90) 100%)",
    border: "rgba(230, 156, 102, 0.28)",
    hoverBorder: "rgba(244, 178, 128, 0.58)",
    pin: "#e8a26e",
    rim: "rgba(232, 160, 108, 0.50)",
    glow: "0 14px 34px -12px rgba(204, 118, 66, 0.26)",
  },
  "claude-web": {
    label: "Claude Web",
    bg: "linear-gradient(166deg, rgba(82, 34, 49, 0.60) 0%, rgba(28, 14, 21, 0.90) 100%)",
    border: "rgba(226, 134, 154, 0.27)",
    hoverBorder: "rgba(242, 160, 178, 0.56)",
    pin: "#e58d9e",
    rim: "rgba(228, 138, 156, 0.48)",
    glow: "0 14px 34px -12px rgba(190, 88, 114, 0.25)",
  },
  chatgpt: {
    label: "ChatGPT",
    bg: "linear-gradient(166deg, rgba(22, 64, 43, 0.60) 0%, rgba(10, 26, 18, 0.90) 100%)",
    border: "rgba(120, 208, 158, 0.27)",
    hoverBorder: "rgba(148, 228, 182, 0.56)",
    pin: "#7fd4a4",
    rim: "rgba(124, 210, 162, 0.48)",
    glow: "0 14px 34px -12px rgba(72, 172, 118, 0.25)",
  },
  gemini: {
    label: "Gemini",
    bg: "linear-gradient(166deg, rgba(24, 58, 108, 0.62) 0%, rgba(11, 23, 44, 0.90) 100%)",
    border: "rgba(122, 182, 250, 0.28)",
    hoverBorder: "rgba(152, 204, 255, 0.58)",
    pin: "#82b9fc",
    rim: "rgba(126, 184, 252, 0.50)",
    glow: "0 14px 34px -12px rgba(74, 142, 230, 0.26)",
  },
  hermes: {
    label: "Hermes",
    bg: "linear-gradient(166deg, rgba(76, 60, 24, 0.58) 0%, rgba(26, 21, 11, 0.90) 100%)",
    border: "rgba(220, 190, 112, 0.27)",
    hoverBorder: "rgba(238, 210, 138, 0.56)",
    pin: "#e0c374",
    rim: "rgba(222, 192, 116, 0.48)",
    glow: "0 14px 34px -12px rgba(186, 152, 68, 0.24)",
  },
  staging: {
    label: "Staging",
    bg: "linear-gradient(166deg, rgba(66, 52, 30, 0.56) 0%, rgba(22, 18, 12, 0.90) 100%)",
    border: "rgba(226, 181, 120, 0.26)",
    hoverBorder: "rgba(240, 200, 144, 0.52)",
    pin: "#e2b578",
    rim: "rgba(226, 181, 120, 0.44)",
    glow: "0 12px 28px -12px rgba(186, 140, 76, 0.22)",
  },
  unknown: {
    label: "Session",
    bg: "linear-gradient(166deg, rgba(34, 40, 56, 0.58) 0%, rgba(14, 17, 25, 0.90) 100%)",
    border: "rgba(170, 184, 214, 0.22)",
    hoverBorder: "rgba(196, 210, 238, 0.46)",
    pin: "#9aa8c7",
    rim: "rgba(170, 184, 214, 0.38)",
    glow: "0 12px 28px -12px rgba(110, 126, 164, 0.2)",
  },
};

export type SpecimenScale = "xl" | "lg" | "md" | "sm";

export interface HungSpecimen {
  item: UnifiedArchiveItem;
  serial: number;
  anchored: boolean;
  scale: SpecimenScale;
  widthClass: string;
  heightClass: string;
  titleLines: string;
  weight: number;
}

export function classifySpecimen(
  item: UnifiedArchiveItem,
  serial: number,
  anchored: boolean,
): HungSpecimen {
  const score = item.messages + item.toolCalls * 0.45 + (anchored ? 48 : 0);
  if (score >= 72 || anchored) {
    return {
      item,
      serial,
      anchored,
      scale: "xl",
      widthClass: "w-full",
      heightClass: "min-h-[208px] p-4",
      titleLines: "text-[14px] line-clamp-3",
      weight: 230,
    };
  }
  if (score >= 30) {
    return {
      item,
      serial,
      anchored,
      scale: "lg",
      widthClass: "w-[94%] mx-auto",
      heightClass: "min-h-[162px] p-3.5",
      titleLines: "text-[13px] line-clamp-3",
      weight: 182,
    };
  }
  if (score >= 11) {
    return {
      item,
      serial,
      anchored,
      scale: "md",
      widthClass: "w-[86%] mx-auto",
      heightClass: "min-h-[122px] p-3",
      titleLines: "text-[12.5px] line-clamp-2",
      weight: 142,
    };
  }
  return {
    item,
    serial,
    anchored,
    scale: "sm",
    widthClass: "w-[77%] mx-auto",
    heightClass: "min-h-[86px] px-3 py-2.5",
    titleLines: "text-[11.5px] line-clamp-2",
    weight: 106,
  };
}

export const STRAND_DROP_PX = [16, 48, 28, 64];

export function distributeIntoStrands(list: HungSpecimen[], strandCount = 4): HungSpecimen[][] {
  const strands: HungSpecimen[][] = Array.from({ length: strandCount }, () => []);
  const heights = STRAND_DROP_PX.slice(0, strandCount);
  for (const sp of list) {
    let bestIdx = 0;
    for (let i = 1; i < strandCount; i++) {
      if (heights[i] < heights[bestIdx]) bestIdx = i;
    }
    strands[bestIdx].push(sp);
    heights[bestIdx] += sp.weight;
  }
  return strands;
}
