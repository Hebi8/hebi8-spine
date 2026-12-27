import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { api } from "../../api";
import type { H8CNodeSummary, PrismReport, SpineView } from "../../types";
import type { ArchiveJumpTarget } from "../ArchivesView/archiveHelpers";
import { parseAnchorSource } from "../icons/SourceIcons";
import { AnchorPopoverModal, type AnchorPopoverState } from "./AnchorPopoverModal";
import { SpineFlightCanvas, type SpineCanvasHandle } from "./SpineFlightCanvas";
import {
  buildSkeletonFromData,
  computeResonantZones,
  type MetabolicState,
} from "./flightModel";
import { CaudalZoneView } from "./zones/CaudalZoneView";
import { CervicalZoneView } from "./zones/CervicalZoneView";
import { CrownZoneView } from "./zones/CrownZoneView";
import { LumbarZoneView } from "./zones/LumbarZoneView";
import { ThoracicZoneView } from "./zones/ThoracicZoneView";

interface Props {
  activeZone: number;
  zoneRequest: { zone: number; seq: number };
  stepRequest: { delta: number; seq: number };
  onZoneSync: (zone: number) => void;
  activeScope: string;
  view: SpineView | null;
  prism: PrismReport | null;
  h8cNodes: H8CNodeSummary[];
  metabolism: MetabolicState;
  refreshTick: number;
  onReload: () => Promise<SpineView | null>;
  onMutated: () => void;
}

export function FlightWorkspace({
  activeZone,
  zoneRequest,
  stepRequest,
  onZoneSync,
  activeScope,
  view,
  prism,
  h8cNodes,
  metabolism,
  refreshTick,
  onReload,
  onMutated,
}: Props) {
  const [hoveredAnchors, setHoveredAnchors] = useState<string[]>([]);
  const [popover, setPopover] = useState<AnchorPopoverState | null>(null);
  const [archiveJump, setArchiveJump] = useState<ArchiveJumpTarget | null>(null);
  const [soilTension, setSoilTension] = useState(0);

  const canvasHandleRef = useRef<SpineCanvasHandle | null>(null);
  const snapTimerRef = useRef<number | null>(null);
  const tensionRef = useRef(0);
  const lastTensionPushRef = useRef(0);
  const crossingLockUntilRef = useRef(0);

  const { vertebrae, zoneCenterIdx } = useMemo(
    () => buildSkeletonFromData(view, prism, activeScope),
    [view, prism, activeScope],
  );

  const maxAboveIdx = Math.max(0, vertebrae.length - 1);
  const [targetCursor, setTargetCursor] = useState<number>(() => zoneCenterIdx[2] ?? 6);
  const cursorRef = useRef(targetCursor);
  cursorRef.current = targetCursor;

  // Elastic spring relaxation when soil burrow/breakout push is released mid-way
  useEffect(() => {
    if (soilTension === 0) return;
    const timer = window.setInterval(() => {
      if (Date.now() - lastTensionPushRef.current < 95) return;
      const next = tensionRef.current * 0.78;
      if (Math.abs(next) < 0.02) {
        tensionRef.current = 0;
        setSoilTension(0);
      } else {
        tensionRef.current = next;
        setSoilTension(next);
      }
    }, 32);
    return () => window.clearInterval(timer);
  }, [soilTension !== 0]); // eslint-disable-line react-hooks/exhaustive-deps

  const clearSoilTension = useCallback(() => {
    tensionRef.current = 0;
    setSoilTension(0);
  }, []);

  const syncAboveCursor = useCallback(
    (nextRaw: number, snapAfterMs = 0) => {
      const clamped = Math.max(0, Math.min(maxAboveIdx, nextRaw));
      cursorRef.current = clamped;
      setTargetCursor(clamped);
      const nearest = vertebrae[Math.round(clamped)];
      if (nearest && nearest.zone !== activeZone) onZoneSync(nearest.zone);
      if (snapTimerRef.current) window.clearTimeout(snapTimerRef.current);
      if (snapAfterMs > 0) {
        snapTimerRef.current = window.setTimeout(() => {
          const snapped = Math.round(cursorRef.current);
          cursorRef.current = snapped;
          setTargetCursor(snapped);
          const z = vertebrae[snapped]?.zone;
          if (typeof z === "number") onZoneSync(z);
        }, snapAfterMs);
      }
    },
    [maxAboveIdx, vertebrae, activeZone, onZoneSync],
  );

  const plungeIntoSoil = useCallback(() => {
    clearSoilTension();
    crossingLockUntilRef.current = Date.now() + 480;
    canvasHandleRef.current?.triggerSoilBurst("down");
    onZoneSync(4);
  }, [clearSoilTension, onZoneSync]);

  const breakoutFromSoil = useCallback(() => {
    clearSoilTension();
    crossingLockUntilRef.current = Date.now() + 480;
    cursorRef.current = maxAboveIdx;
    setTargetCursor(maxAboveIdx);
    canvasHandleRef.current?.triggerSoilBurst("up");
    onZoneSync(3);
  }, [clearSoilTension, maxAboveIdx, onZoneSync]);

  useEffect(() => {
    if (zoneRequest.seq === 0) return;
    clearSoilTension();
    if (zoneRequest.zone === 4) {
      if (activeZone !== 4) canvasHandleRef.current?.triggerSoilBurst("down");
      onZoneSync(4);
    } else {
      if (activeZone === 4) canvasHandleRef.current?.triggerSoilBurst("up");
      const dest = zoneCenterIdx[zoneRequest.zone] ?? 0;
      onZoneSync(zoneRequest.zone);
      syncAboveCursor(dest, 0);
    }
  }, [zoneRequest.seq]); // eslint-disable-line react-hooks/exhaustive-deps

  useEffect(() => {
    if (stepRequest.seq === 0) return;
    if (activeZone === 4) {
      if (stepRequest.delta < 0) breakoutFromSoil();
      return;
    }
    const cur = Math.round(cursorRef.current);
    if (stepRequest.delta > 0 && cur >= maxAboveIdx) {
      plungeIntoSoil();
    } else {
      syncAboveCursor(cur + stepRequest.delta, 0);
    }
  }, [stepRequest.seq]); // eslint-disable-line react-hooks/exhaustive-deps

  useEffect(() => {
    setHoveredAnchors([]);
  }, [activeZone]);

  const resonatedZones = useMemo(
    () => computeResonantZones(hoveredAnchors, view, activeZone),
    [hoveredAnchors, view, activeZone],
  );

  // Above-ground wheel: continuous vertebra-by-vertebra flight + damped burrow resistance at soil floor!
  const applyAboveSpineDelta = useCallback(
    (deltaY: number) => {
      if (Date.now() < crossingLockUntilRef.current) return;
      if (deltaY > 0 && cursorRef.current >= maxAboveIdx - 0.08) {
        cursorRef.current = maxAboveIdx;
        setTargetCursor(maxAboveIdx);
        lastTensionPushRef.current = Date.now();
        const step = Math.min(0.24, Math.max(0.038, deltaY / 300));
        const nextT = tensionRef.current + step;
        if (nextT >= 1.0) {
          plungeIntoSoil();
        } else {
          tensionRef.current = nextT;
          setSoilTension(nextT);
        }
        return;
      }
      if (deltaY < 0 && tensionRef.current > 0) {
        lastTensionPushRef.current = Date.now();
        const nextT = Math.max(0, tensionRef.current + deltaY / 240);
        tensionRef.current = nextT;
        setSoilTension(nextT);
        return;
      }
      rolledBySpineRef.current = true;
      const scaled = Math.max(-1.35, Math.min(1.35, deltaY * 0.017));
      syncAboveCursor(cursorRef.current + scaled, 170);
    },
    [maxAboveIdx, plungeIntoSoil, syncAboveCursor],
  );

  // Underground upward wheel at scrollTop <= 2: damped upward dome tension -> break through the soil!
  const applyBreakoutDelta = useCallback(
    (deltaY: number) => {
      if (deltaY >= 0 || Date.now() < crossingLockUntilRef.current) return;
      lastTensionPushRef.current = Date.now();
      const step = Math.min(0.24, Math.max(0.04, Math.abs(deltaY) / 290));
      const nextT = tensionRef.current - step; // negative 0 -> -1.0
      if (nextT <= -1.0) {
        breakoutFromSoil();
      } else {
        tensionRef.current = nextT;
        setSoilTension(nextT);
      }
    },
    [breakoutFromSoil],
  );

  const jumpToZone = useCallback(
    (z: number) => {
      if (z === 4) plungeIntoSoil();
      else {
        clearSoilTension();
        onZoneSync(z);
        syncAboveCursor(zoneCenterIdx[z] ?? 0, 0);
      }
    },
    [clearSoilTension, onZoneSync, plungeIntoSoil, syncAboveCursor, zoneCenterIdx],
  );

  const openAnchor = useCallback(
    async (rawRef: string) => {
      if (rawRef.startsWith("note://")) { jumpToZone(3); return; }
      const parsed = parseAnchorSource(rawRef);
      if (parsed.scheme !== "h8c" || !parsed.key) {
        setPopover({ ref: rawRef, loading: false, error: rawRef, msgs: [] });
        return;
      }
      setPopover({ ref: rawRef, loading: true, error: "", msgs: [] });
      try {
        const resp = await api.getH8CMessages({
          node: parsed.node, key: parsed.key, rev: parsed.rev, around: parsed.messageId ?? 0, before: 2, after: 2,
        });
        setPopover({ ref: rawRef, loading: false, error: "", msgs: resp.messages || resp.items || [] });
      } catch (err) {
        setPopover({ ref: rawRef, loading: false, error: err instanceof Error ? err.message : "读取失败", msgs: [] });
      }
    },
    [jumpToZone],
  );

  const activeBoneIdx = Math.max(0, Math.min(maxAboveIdx, Math.round(targetCursor)));
  const zoneStartIdx = useMemo(
    () => Math.max(0, vertebrae.findIndex((v) => v.zone === activeZone)),
    [vertebrae, activeZone],
  );
  const localBoneSlot = Math.max(0, activeBoneIdx - zoneStartIdx);
  const stageRootRef = useRef<HTMLDivElement | null>(null);
  const rolledBySpineRef = useRef(false);

  useEffect(() => {
    const root = stageRootRef.current;
    if (!root || activeZone === 4) return;
    root.querySelectorAll(".specimen-item.bone-coupled").forEach((el) => el.classList.remove("bone-coupled"));
    root.querySelectorAll("[data-wing-scroll='1']").forEach((pane) => {
      const items = pane.querySelectorAll(".specimen-item");
      const targetEl = items[Math.min(items.length - 1, localBoneSlot)] as HTMLElement | undefined;
      if (targetEl) {
        targetEl.classList.add("bone-coupled");
        if (rolledBySpineRef.current) targetEl.scrollIntoView({ block: "nearest", behavior: "smooth" });
      }
    });
    rolledBySpineRef.current = false;
  }, [activeZone, localBoneSlot]);

  const centerCanyon = (
    <div
      data-spine-canyon="1"
      onWheel={(e) => { e.preventDefault(); e.stopPropagation(); applyAboveSpineDelta(e.deltaY); }}
      onClick={(e) => {
        const hit = canvasHandleRef.current?.pickVertebraAtClientPoint(e.clientX, e.clientY);
        if (hit) { clearSoilTension(); onZoneSync(hit.zone); syncAboveCursor(hit.index, 0); }
      }}
      className="relative z-10 h-full min-h-[360px] flex flex-col items-center justify-end pb-3 select-none cursor-ns-resize"
    >
      <span className="rounded-full bg-[var(--bg)]/65 border border-[var(--line)] px-2.5 py-0.5 text-[10px] orbit-mono text-[var(--muted)]">
        {soilTension > 0.05
          ? `入土 ${Math.round(Math.min(1, soilTension) * 100)}%`
          : `${String(activeBoneIdx + 1).padStart(2, "0")} / ${String(vertebrae.length).padStart(2, "0")}`}
      </span>
    </div>
  );

  return (
    <div
      ref={stageRootRef}
      className="relative h-full min-h-0 overflow-hidden"
      onWheel={(e) => {
        if (e.altKey) {
          e.preventDefault();
          if (activeZone === 4) applyBreakoutDelta(e.deltaY);
          else applyAboveSpineDelta(e.deltaY);
        }
      }}
    >
      <SpineFlightCanvas
        ref={canvasHandleRef}
        activeZone={activeZone}
        targetCursor={targetCursor}
        soilTension={soilTension}
        vertebrae={vertebrae}
        metabolism={metabolism}
        resonatedZones={resonatedZones}
      />

      <div className="relative z-10 h-full min-h-0">
        {activeZone === 0 && (
          <CrownZoneView view={view} prism={prism} activeScope={activeScope} center={centerCanyon} onMutated={onMutated} onPreviewAnchor={openAnchor} onHoverAnchors={setHoveredAnchors} />
        )}
        {activeZone === 1 && (
          <CervicalZoneView view={view} center={centerCanyon} onReload={onReload} onHoverAnchors={setHoveredAnchors} onSelectZone={jumpToZone} />
        )}
        {activeZone === 2 && (
          <ThoracicZoneView view={view} prism={prism} activeScope={activeScope} center={centerCanyon} onMutated={onMutated} onPreviewAnchor={openAnchor} onHoverAnchors={setHoveredAnchors} />
        )}
        {activeZone === 3 && (
          <LumbarZoneView view={view} prism={prism} activeScope={activeScope} h8cNodes={h8cNodes} center={centerCanyon} onPreviewAnchor={openAnchor} onHoverAnchors={setHoveredAnchors} />
        )}
        {activeZone === 4 && (
          <CaudalZoneView
            view={view}
            h8cNodes={h8cNodes}
            refreshTick={refreshTick}
            soilTension={soilTension}
            jumpTarget={archiveJump}
            onClearJump={() => setArchiveJump(null)}
            onRefreshGlobal={onMutated}
            onBreakoutNow={breakoutFromSoil}
            onBreakoutWheel={applyBreakoutDelta}
          />
        )}
      </div>

      <AnchorPopoverModal popover={popover} onClose={() => setPopover(null)} onOpenInCaudal={(t) => { setArchiveJump(t); plungeIntoSoil(); }} />
    </div>
  );
}
