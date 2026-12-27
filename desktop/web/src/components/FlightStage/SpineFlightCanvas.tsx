import { useEffect, useImperativeHandle, forwardRef, useRef } from "react";
import type { MetabolicState, SkeletonVertebra } from "./flightModel";
import { renderSpineFrame, type BurstParticle, type HitBox } from "./spineCanvasRenderer";

interface Props {
  activeZone: number;
  targetCursor: number;
  soilTension: number; // +0..1 burrowing down, -1..0 pushing up from underground
  vertebrae: SkeletonVertebra[];
  metabolism: MetabolicState;
  resonatedZones: ReadonlySet<number>;
}

export interface SpineCanvasHandle {
  pickVertebraAtClientPoint: (clientX: number, clientY: number) => HitBox | null;
  triggerSoilBurst: (direction: "down" | "up") => void;
}

export const SpineFlightCanvas = forwardRef<SpineCanvasHandle, Props>(function SpineFlightCanvas(
  {
    activeZone,
    targetCursor,
    soilTension,
    vertebrae,
    metabolism,
    resonatedZones,
  },
  ref,
) {
  const wrapRef = useRef<HTMLDivElement | null>(null);
  const canvasRef = useRef<HTMLCanvasElement | null>(null);
  const hitBoxesRef = useRef<HitBox[]>([]);
  const burstsRef = useRef<BurstParticle[]>([]);
  const wakeRef = useRef<(() => void) | null>(null);
  const sizeRef = useRef({ cw: window.innerWidth, ch: window.innerHeight });

  const propsRef = useRef({
    activeZone,
    targetCursor,
    soilTension,
    vertebrae,
    metabolism,
    resonatedZones,
  });
  propsRef.current = {
    activeZone,
    targetCursor,
    soilTension,
    vertebrae,
    metabolism,
    resonatedZones,
  };

  useImperativeHandle(ref, () => ({
    pickVertebraAtClientPoint(clientX: number, clientY: number): HitBox | null {
      const canvas = canvasRef.current;
      if (!canvas) return null;
      const rect = canvas.getBoundingClientRect();
      const mx = clientX - rect.left;
      const my = clientY - rect.top;
      let best: HitBox | null = null;
      let bestDist = 52;
      for (const hb of hitBoxesRef.current) {
        const d = Math.hypot(mx - hb.x, my - hb.y);
        if (d < bestDist) {
          bestDist = d;
          best = hb;
        }
      }
      return best;
    },
    triggerSoilBurst(direction: "down" | "up") {
      const { cw, ch } = sizeRef.current;
      const originY = direction === "up" ? 86 : ch - 52;
      const list: BurstParticle[] = [];
      for (let i = 0; i < 26; i++) {
        const spread = (i / 25 - 0.5) * 2;
        list.push({
          x: cw * 0.5 + spread * Math.min(cw * 0.34, 320),
          y: originY + (Math.random() - 0.5) * 16,
          vx: spread * (70 + Math.random() * 140),
          vy: direction === "up" ? -(120 + Math.random() * 230) : -(55 + Math.random() * 140),
          life: 0,
          maxLife: 0.55 + Math.random() * 0.35,
          r: 1.3 + Math.random() * 2.1,
          warm: direction === "up" ? i % 2 === 0 : i % 3 === 0,
        });
      }
      burstsRef.current = list;
      wakeRef.current?.();
    },
  }), []);

  useEffect(() => {
    const wrap = wrapRef.current;
    const canvas = canvasRef.current;
    if (!wrap || !canvas) return;
    const ctx = canvas.getContext("2d");
    if (!ctx) return;

    let cw = window.innerWidth;
    let ch = window.innerHeight;
    let rafId = 0;
    let running = false;
    let lastTs = performance.now();

    let currentFocus = propsRef.current.targetCursor;
    let focusVel = 0;
    let cameraDepth = propsRef.current.activeZone === 4 ? 1 : 0;
    let cameraVel = 0;
    let smoothTension = 0;
    let wavePhase = currentFocus * 0.55;
    let ambientPhase = 0;
    let dustShiftY = 0;
    let dustShiftX = 0;
    let growthPulse = 0;
    const ribOpen = new Float32Array(36).fill(1);

    function wake() {
      if (!running) {
        running = true;
        lastTs = performance.now();
        rafId = requestAnimationFrame(frame);
      }
    }

    function syncSize() {
      if (!wrap || !canvas || !ctx) return;
      const rect = wrap.getBoundingClientRect();
      cw = Math.max(320, rect.width);
      ch = Math.max(320, rect.height);
      sizeRef.current = { cw, ch };
      const dpr = Math.min(window.devicePixelRatio || 1, 2.25);
      canvas.width = Math.round(cw * dpr);
      canvas.height = Math.round(ch * dpr);
      ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
      wake();
    }

    function frame(now: number) {
      running = false;
      if (!ctx) return;
      const dt = Math.min(0.05, Math.max(0.001, (now - lastTs) / 1000));
      lastTs = now;

      const p = propsRef.current;
      const targetFocus = Math.max(0, Math.min(Math.max(0, p.vertebrae.length - 1), p.targetCursor));

      const force = (targetFocus - currentFocus) * 26.0;
      focusVel = (focusVel + force * dt) * Math.exp(-9.2 * dt);
      if (Math.abs(targetFocus - currentFocus) < 0.0015 && Math.abs(focusVel) < 0.0015) {
        currentFocus = targetFocus;
        focusVel = 0;
      } else {
        currentFocus += focusVel * dt;
      }

      // Smooth damped camera plunge / breakout across the Soil Horizon
      const wantDepth = p.activeZone === 4 ? 1 : 0;
      const camForce = (wantDepth - cameraDepth) * 20.0;
      cameraVel = (cameraVel + camForce * dt) * Math.exp(-8.2 * dt);
      let camAnimating = false;
      if (Math.abs(wantDepth - cameraDepth) < 0.0015 && Math.abs(cameraVel) < 0.0015) {
        cameraDepth = wantDepth;
        cameraVel = 0;
      } else {
        cameraDepth += cameraVel * dt;
        camAnimating = true;
      }

      let tensionAnimating = false;
      if (Math.abs(p.soilTension - smoothTension) > 0.003) {
        smoothTension += (p.soilTension - smoothTension) * Math.min(1, dt * 16);
        tensionAnimating = true;
      } else {
        smoothTension = p.soilTension;
      }

      // Update soil burst particles
      if (burstsRef.current.length > 0) {
        const alive: BurstParticle[] = [];
        for (const b of burstsRef.current) {
          b.life += dt;
          if (b.life < b.maxLife) {
            b.x += b.vx * dt;
            b.y += b.vy * dt;
            b.vy += 210 * dt;
            alive.push(b);
          }
        }
        burstsRef.current = alive;
      }

      const isMetabolicActive = p.metabolism !== "still";
      if (p.metabolism === "compiling") {
        ambientPhase += dt * 2.2;
        dustShiftX = (dustShiftX + dt * 0.038) % 1;
        dustShiftY = (dustShiftY - dt * 0.028 + 1) % 1;
      } else if (p.metabolism === "collecting") {
        ambientPhase += dt * 1.3;
        dustShiftY = (dustShiftY - dt * 0.095 + 1) % 1;
      } else if (p.metabolism === "growing") {
        growthPulse = (growthPulse + dt * 1.35) % 1;
        ambientPhase += dt * 1.6;
        dustShiftY = (dustShiftY - dt * 0.035 + 1) % 1;
      }

      wavePhase += (focusVel + cameraVel * 3.2) * dt * 0.88 + (p.metabolism === "compiling" ? dt * 1.85 : p.metabolism === "growing" ? dt * 0.95 : 0);
      const bank =
        Math.max(-1.35, Math.min(1.35, focusVel * 0.22)) +
        (p.metabolism === "compiling" ? Math.sin(ambientPhase) * 0.28 : p.metabolism === "growing" ? Math.sin(ambientPhase) * 0.14 : 0);

      let anyRibAnimating = false;
      for (let i = 0; i < p.vertebrae.length; i++) {
        const want = p.vertebrae[i].open ? 1.0 : 0.34;
        const diff = want - ribOpen[i];
        if (Math.abs(diff) > 0.004) {
          ribOpen[i] += diff * Math.min(1, dt * 11);
          anyRibAnimating = true;
        } else {
          ribOpen[i] = want;
        }
      }

      hitBoxesRef.current = renderSpineFrame(ctx, {
        cw,
        ch,
        activeZone: p.activeZone,
        currentFocus,
        focusVel: focusVel + cameraVel * 2.5,
        wavePhase,
        ambientPhase,
        bank,
        dustShiftX,
        dustShiftY,
        growthPulse,
        cameraDepth,
        soilTension: smoothTension,
        ribOpen,
        vertebrae: p.vertebrae,
        metabolism: p.metabolism,
        resonatedZones: p.resonatedZones,
        bursts: burstsRef.current,
      });

      const settled =
        !isMetabolicActive &&
        focusVel === 0 &&
        !camAnimating &&
        !tensionAnimating &&
        burstsRef.current.length === 0 &&
        Math.abs(targetFocus - currentFocus) < 0.0015 &&
        !anyRibAnimating;
      if (!settled) {
        running = true;
        rafId = requestAnimationFrame(frame);
      }
    }

    wakeRef.current = wake;
    const ro = new ResizeObserver(syncSize);
    ro.observe(wrap);
    syncSize();

    return () => {
      ro.disconnect();
      if (rafId) cancelAnimationFrame(rafId);
      wakeRef.current = null;
    };
  }, []);

  useEffect(() => {
    wakeRef.current?.();
  }, [activeZone, targetCursor, soilTension, vertebrae, metabolism, resonatedZones]);

  return (
    <div ref={wrapRef} className="fixed inset-0 z-0 pointer-events-none select-none">
      <canvas ref={canvasRef} className="block w-full h-full" />
    </div>
  );
});
