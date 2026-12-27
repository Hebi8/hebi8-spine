import type { MetabolicState, SkeletonVertebra } from "./flightModel";

export interface HitBox {
  x: number;
  y: number;
  index: number;
  zone: number;
}

export interface BurstParticle {
  x: number;
  y: number;
  vx: number;
  vy: number;
  life: number;
  maxLife: number;
  r: number;
  warm: boolean;
}

export interface SpineFrameInput {
  cw: number;
  ch: number;
  activeZone: number;
  currentFocus: number;
  focusVel: number;
  wavePhase: number;
  ambientPhase: number;
  bank: number;
  dustShiftX: number;
  dustShiftY: number;
  growthPulse: number;
  cameraDepth: number; // 0 = above-ground Spine, 1 = subterranean Session Soil
  soilTension: number; // +0..1 = burrowing down into soil, -1..0 = pushing up to break out
  ribOpen: Float32Array;
  vertebrae: SkeletonVertebra[];
  metabolism: MetabolicState;
  resonatedZones: ReadonlySet<number>;
  bursts: BurstParticle[];
}

const FULL_DUST = Array.from({ length: 76 }, (_, i) => ({
  x: ((i * 67 + 13) % 1000) / 1000,
  y: ((i * 43 + 29) % 1000) / 1000,
  r: 0.6 + (i % 4) * 0.48,
  a: 0.09 + (i % 6) * 0.055,
  depth: 0.35 + (i % 5) * 0.28,
}));

function drawCapsule(
  ctx: CanvasRenderingContext2D,
  x1: number, y1: number, x2: number, y2: number,
  width: number, color: string, alpha: number, glow: number,
) {
  ctx.save();
  ctx.globalAlpha = Math.max(0, Math.min(1, alpha));
  ctx.strokeStyle = color;
  ctx.lineWidth = Math.max(1.1, width);
  ctx.lineCap = "round";
  if (glow > 0) {
    ctx.shadowColor = color;
    ctx.shadowBlur = glow;
  }
  ctx.beginPath();
  ctx.moveTo(x1, y1);
  ctx.lineTo(x2, y2);
  ctx.stroke();
  ctx.restore();
}

export function renderSpineFrame(ctx: CanvasRenderingContext2D, f: SpineFrameInput): HitBox[] {
  const {
    cw, ch, activeZone, currentFocus, focusVel, wavePhase, ambientPhase, bank,
    dustShiftX, dustShiftY, growthPulse, cameraDepth, soilTension, ribOpen,
    vertebrae, metabolism, resonatedZones, bursts,
  } = f;

  ctx.clearRect(0, 0, cw, ch);

  // Camera vertical shift: as cameraDepth goes 0 -> 1, above-ground Spine rises out top while soil rises to topbar!
  const skyShiftY = -cameraDepth * (ch - 96) + (soilTension > 0 ? soilTension * 30 : soilTension * 24);
  const topY = 74 + skyShiftY;
  const botY = ch - 56 + skyShiftY;
  const spanH = Math.max(200, (ch - 56) - 74);

  const weights = vertebrae.map((_, i) => {
    const d = i - currentFocus;
    return 1 + 0.78 * Math.exp(-(d * d) / 2.3);
  });
  const cum = [0];
  for (let i = 0; i < weights.length - 1; i++) {
    cum.push(cum[i] + (weights[i] + weights[i + 1]) * 0.5);
  }
  const total = cum[cum.length - 1] || 1;
  const uList = cum.map((v) => v / total);
  const clampedIdx = Math.max(0, Math.min(uList.length - 1, Math.round(currentFocus)));
  const lowIdx = Math.max(0, Math.min(uList.length - 1, Math.floor(currentFocus)));
  const highIdx = Math.max(0, Math.min(uList.length - 1, Math.ceil(currentFocus)));
  const frac = currentFocus - lowIdx;
  const focalU = (uList[lowIdx] ?? 0.5) * (1 - frac) + (uList[highIdx] ?? 0.5) * frac;
  const focalY = topY + focalU * spanH;

  const motionEnergy = Math.min(1, Math.abs(focusVel) * 0.14 + Math.abs(soilTension) * 0.7 + (metabolism !== "still" ? 0.75 : 0));

  // 1. Full-viewport lunar atmosphere + wave ribbons across 100vw
  const glowY = cameraDepth > 0.5 ? ch * 0.25 : Math.max(80, Math.min(ch - 60, focalY));
  const bgGlow = ctx.createRadialGradient(cw * 0.5, glowY, 12, cw * 0.5, glowY, Math.max(cw * 0.62, 480));
  bgGlow.addColorStop(0, `rgba(170, 194, 255, ${0.10 + motionEnergy * 0.05})`);
  bgGlow.addColorStop(0.48, `rgba(128, 154, 228, ${0.032 + motionEnergy * 0.02})`);
  bgGlow.addColorStop(1, "rgba(8, 10, 15, 0)");
  ctx.fillStyle = bgGlow;
  ctx.fillRect(0, 0, cw, ch);

  ctx.save();
  for (let w = 0; w < 4; w++) {
    const baseY = ch * (0.22 + w * 0.19) - cameraDepth * 55;
    const amp = (14 + w * 7) * (0.65 + 0.75 * motionEnergy);
    const freq = (1.6 + w * 0.35) * Math.PI * 2;
    const ph = wavePhase * (0.55 + w * 0.16) + ambientPhase * (0.7 + w * 0.22) + w * 1.3;
    const alpha = (0.03 + (w === 1 ? 0.018 : 0)) + motionEnergy * 0.042;
    ctx.strokeStyle = metabolism === "growing" && w === 1
      ? `rgba(236, 195, 137, ${alpha * 1.35})`
      : `rgba(163, 184, 255, ${alpha})`;
    ctx.lineWidth = w === 1 ? 1.3 : 1;
    ctx.beginPath();
    for (let x = 0; x <= cw; x += 24) {
      const nx = x / Math.max(1, cw);
      const env = 0.35 + 0.65 * Math.sin(nx * Math.PI);
      const y = baseY + Math.sin(nx * freq - ph) * amp * env + Math.cos(nx * freq * 0.5 + ph * 0.7) * (amp * 0.35);
      if (x === 0) ctx.moveTo(x, y);
      else ctx.lineTo(x, y);
    }
    ctx.stroke();
  }
  ctx.restore();

  // 2. Full-page starlight dust motes
  const scrollShift = currentFocus * 0.024 + cameraDepth * 0.35;
  for (const d of FULL_DUST) {
    const px = ((d.x + dustShiftX * d.depth + 2) % 1) * cw;
    const py = ((d.y + dustShiftY * d.depth - scrollShift * d.depth + 8) % 1) * ch;
    const metaBoost = metabolism === "collecting" ? 1.6 : metabolism === "compiling" ? 1.35 : 1 + motionEnergy * 0.35;
    ctx.fillStyle = metabolism === "growing"
      ? `rgba(238, 208, 162, ${d.a * 1.25})`
      : `rgba(214, 226, 255, ${d.a * metaBoost})`;
    ctx.beginPath();
    ctx.arc(px, py, d.r * (metabolism === "collecting" ? 1.16 : 1), 0, Math.PI * 2);
    ctx.fill();
  }

  // 3. Elastic Soil Horizon Crust (bends downward when burrowing, domes upward when breaking out!)
  const baseHorizonY = (ch - 26) * (1 - cameraDepth) + 52 * cameraDepth - (soilTension > 0 ? soilTension * 34 : soilTension * 22);
  const dentAmp = soilTension > 0 ? soilTension * 38 : soilTension * 34; // + dents down, - domes up!
  const horizonYAt = (x: number) => {
    const dx = (x - cw * 0.5) / Math.max(180, cw * 0.22);
    return baseHorizonY + dentAmp * Math.exp(-(dx * dx));
  };

  // Subterranean earth chamber shading below the Soil Horizon
  ctx.save();
  ctx.beginPath();
  ctx.moveTo(0, ch);
  for (let x = 0; x <= cw; x += 20) ctx.lineTo(x, horizonYAt(x));
  ctx.lineTo(cw, ch);
  ctx.closePath();
  const earthGrad = ctx.createLinearGradient(0, baseHorizonY - 20, 0, Math.min(ch, baseHorizonY + 260));
  earthGrad.addColorStop(0, `rgba(18, 24, 38, ${0.42 + Math.abs(soilTension) * 0.25})`);
  earthGrad.addColorStop(1, "rgba(7, 9, 14, 0.55)");
  ctx.fillStyle = earthGrad;
  ctx.fill();

  // Glowing Soil Horizon Curve (brightens dynamically under burrow/breakout damping tension!)
  const crustGlow = 0.16 + Math.abs(soilTension) * 0.58 + (cameraDepth > 0.02 && cameraDepth < 0.98 ? 0.28 : 0);
  ctx.strokeStyle = soilTension < -0.05
    ? `rgba(236, 195, 137, ${crustGlow})`
    : `rgba(163, 184, 255, ${crustGlow})`;
  ctx.lineWidth = 1.2 + Math.abs(soilTension) * 1.4;
  ctx.beginPath();
  for (let x = 0; x <= cw; x += 16) {
    const y = horizonYAt(x);
    if (x === 0) ctx.moveTo(x, y);
    else ctx.lineTo(x, y);
  }
  ctx.stroke();
  ctx.restore();

  const spineXAt = (u: number, phaseOffset: number): number => {
    const center = cw * 0.5 + 4;
    return center + Math.cos(u * Math.PI * 1.85 - 0.35 + phaseOffset) * 26 + bank * (0.5 - Math.abs(u - 0.5)) * 22;
  };

  // 4. Above-ground S-Curve Spinal Cord + Cranial Orb + Floating Perspective Ribs (NO horizontal line!)
  const hits: HitBox[] = [];
  if (cameraDepth < 0.99) {
    const skyAlpha = Math.max(0.15, 1 - cameraDepth * 0.7);
    ctx.save();
    ctx.globalAlpha = skyAlpha;
    ctx.strokeStyle = "#a3b8ff";
    ctx.lineWidth = 5.4;
    ctx.lineCap = "round";
    ctx.shadowColor = "rgba(163, 184, 255, 0.5)";
    ctx.shadowBlur = 14;
    ctx.beginPath();
    for (let s = 0; s <= 60; s++) {
      const u = s / 60;
      const lp = wavePhase * 0.48 - u * bank * 0.72;
      const x = spineXAt(u, Math.sin(lp) * 0.32);
      const y = topY + u * spanH;
      if (s === 0) ctx.moveTo(x, y);
      else ctx.lineTo(x, y);
    }
    ctx.stroke();
    ctx.restore();

    if (metabolism === "collecting") {
      for (let k = 0; k < 2; k++) {
        const pu = 1 - (((ambientPhase * 0.44) + k * 0.5) % 1);
        const lp = wavePhase * 0.48 - pu * bank * 0.72;
        ctx.save();
        ctx.globalAlpha = skyAlpha;
        ctx.fillStyle = "#e2ebff";
        ctx.shadowColor = "#a3b8ff";
        ctx.shadowBlur = 16;
        ctx.beginPath();
        ctx.arc(spineXAt(pu, Math.sin(lp) * 0.32), topY + pu * spanH, 3.8, 0, Math.PI * 2);
        ctx.fill();
        ctx.restore();
      }
    }

    if (metabolism === "growing") {
      const gx = spineXAt(focalU, Math.sin(wavePhase * 0.48 - focalU * bank * 0.72) * 0.32);
      ctx.save();
      ctx.strokeStyle = `rgba(236, 195, 137, ${(1 - growthPulse) * 0.52})`;
      ctx.lineWidth = 1.5;
      ctx.beginPath();
      ctx.arc(gx, focalY, 14 + growthPulse * Math.min(cw * 0.34, 260), 0, Math.PI * 2);
      ctx.stroke();
      ctx.restore();
    }

    if (resonatedZones.size > 1 && cameraDepth < 0.4) {
      ctx.save();
      ctx.strokeStyle = "#ecc389";
      ctx.lineWidth = 2.3;
      ctx.shadowColor = "#ecc389";
      ctx.shadowBlur = 11;
      ctx.beginPath();
      let started = false;
      for (let i = 0; i < vertebrae.length; i++) {
        if (!resonatedZones.has(vertebrae[i].zone)) continue;
        const u = uList[i];
        const x = spineXAt(u, Math.sin(wavePhase * 0.48 - u * bank * 0.72) * 0.32);
        const y = topY + u * spanH;
        if (!started) { ctx.moveTo(x, y); started = true; }
        else ctx.lineTo(x, y);
      }
      ctx.stroke();
      ctx.restore();
    }

    const maxSpan = 64;
    for (let i = 0; i < vertebrae.length; i++) {
      const v = vertebrae[i];
      const u = uList[i];
      const cx = spineXAt(u, Math.sin(wavePhase * 0.48 - u * bank * 0.95) * 0.32);
      const cy = topY + u * spanH;
      const isExactBone = i === clampedIdx && activeZone !== 4;
      const isZone = v.zone === activeZone;
      const isRes = resonatedZones.has(v.zone);
      const dFocus = Math.abs(i - currentFocus);
      const boneBoost = activeZone === 4 ? 0 : Math.exp(-(dFocus * dFocus) / 1.75);

      if (cameraDepth < 0.3) hits.push({ x: cx, y: cy, index: i, zone: v.zone });

      // Localized node glow right on the active joint itself (NO horizontal line!)
      if (boneBoost > 0.25) {
        const nodeGlow = ctx.createRadialGradient(cx, cy, 1, cx, cy, 24 * boneBoost + 8);
        nodeGlow.addColorStop(0, `rgba(235, 242, 255, ${0.42 * boneBoost * skyAlpha})`);
        nodeGlow.addColorStop(1, "rgba(163, 184, 255, 0)");
        ctx.fillStyle = nodeGlow;
        ctx.beginPath();
        ctx.arc(cx, cy, 32, 0, Math.PI * 2);
        ctx.fill();
      }

      if (v.kind === "crown") {
        const r = 7.0 + boneBoost * 2.8;
        ctx.save();
        ctx.globalAlpha = skyAlpha;
        ctx.fillStyle = isRes ? "#ffe5b8" : "#ffffff";
        ctx.shadowColor = isRes ? "#ecc389" : "rgba(195, 212, 255, 0.92)";
        ctx.shadowBlur = isExactBone || isRes ? 22 : 10;
        ctx.beginPath();
        ctx.arc(cx, cy - 2, r, 0, Math.PI * 2);
        ctx.fill();
        for (let b = 0; b < Math.min(3, v.buds || 0); b++) {
          ctx.fillStyle = "#ecc389";
          ctx.shadowColor = "#ecc389";
          ctx.shadowBlur = 8;
          ctx.beginPath();
          ctx.arc(cx + r + 6.5 + b * 7, cy - 5 + b * 4.5, 2.8, 0, Math.PI * 2);
          ctx.fill();
        }
        ctx.restore();
        continue;
      }

      if (boneBoost > 0.35) {
        ctx.save();
        ctx.globalAlpha = boneBoost * 0.95 * skyAlpha;
        ctx.fillStyle = "#ffffff";
        ctx.shadowColor = "#ffffff";
        ctx.shadowBlur = 10;
        ctx.beginPath();
        ctx.arc(cx, cy, 2.4 + boneBoost * 1.4, 0, Math.PI * 2);
        ctx.fill();
        ctx.restore();
      }

      const open = ribOpen[i];
      const gapL = 9.4 + boneBoost * 3.0;
      const gapR = 8.8 + boneBoost * 2.4;

      const lenL = maxSpan * v.span * open * (0.78 + 0.36 * boneBoost);
      const tiltL = -0.055 + bank * 0.18 - (0.5 - u) * 0.09;
      const lx1 = cx - gapL;
      const thickL = (3.9 + 4.1 * boneBoost) * (0.72 + 0.28 * v.leftWeight);
      const alphaL = ((v.open ? 0.25 + 0.15 * (isZone ? 1 : 0) + 0.60 * boneBoost : 0.13) * v.leftWeight + (isRes ? 0.24 : 0)) * skyAlpha;
      const colL = isRes ? "#f7dfb9" : isExactBone ? "#ffffff" : v.lifeTint && isZone ? "#f4e6d4" : "#dbe2f4";
      drawCapsule(ctx, lx1, cy, lx1 - Math.cos(tiltL) * lenL, cy - Math.sin(tiltL) * lenL, thickL, colL, alphaL, isExactBone || isRes ? 13 : 0);

      const lenR = maxSpan * 0.76 * v.span * open * (0.76 + 0.34 * boneBoost);
      const sweepR = 0.47 + bank * 0.20;
      const rx1 = cx + gapR;
      const ry1 = cy + 1.4;
      const thickR = (2.6 + 2.7 * boneBoost) * (0.68 + 0.32 * v.rightWeight);
      const alphaR = ((v.open ? 0.22 + 0.13 * (isZone ? 1 : 0) + 0.56 * boneBoost : 0.11) * v.rightWeight + (isRes ? 0.28 : 0)) * skyAlpha;
      const colR = isRes ? "#ecc389" : isExactBone ? "#d8e3ff" : "#95a5cc";
      drawCapsule(ctx, rx1, ry1, rx1 + Math.cos(sweepR) * lenR, ry1 + Math.sin(sweepR) * lenR, thickR, colR, alphaR, isRes ? 11 : isExactBone ? 10 : 0);
    }
  }

  // 5. Caudal Roots plunging through the Soil Horizon into the 4 subterranean hanging specimen strands!
  const tailX = spineXAt(1, Math.sin(wavePhase * 0.48 - bank * 0.72) * 0.32);
  const tailAnchorY = Math.min(horizonYAt(tailX) + 6, botY + 4);
  const colSpan = Math.min(1300, cw - 40);
  const colLeft = (cw - colSpan) * 0.5;
  ctx.save();
  for (let c = 0; c < 4; c++) {
    const targetX = colLeft + colSpan * ((c + 0.5) / 4);
    const hy = horizonYAt(targetX);
    const rootAlpha = 0.16 + cameraDepth * 0.22 + Math.abs(soilTension) * 0.18;
    ctx.strokeStyle = soilTension < -0.05
      ? `rgba(236, 195, 137, ${rootAlpha})`
      : `rgba(163, 184, 255, ${rootAlpha})`;
    ctx.lineWidth = 1.1;
    ctx.beginPath();
    ctx.moveTo(tailX, tailAnchorY);
    ctx.bezierCurveTo(
      tailX + (targetX - tailX) * 0.35,
      tailAnchorY + 28,
      targetX,
      hy - 12,
      targetX,
      hy + 34 + cameraDepth * 55,
    );
    ctx.stroke();
  }
  ctx.restore();

  // 6. Soil Breakout / Burrow Particle Spray
  for (const b of bursts) {
    const p = 1 - b.life / b.maxLife;
    ctx.save();
    ctx.fillStyle = b.warm
      ? `rgba(238, 198, 140, ${(1 - p) * 0.85})`
      : `rgba(195, 214, 255, ${(1 - p) * 0.8})`;
    ctx.beginPath();
    ctx.arc(b.x, b.y, b.r * (1 - p * 0.4), 0, Math.PI * 2);
    ctx.fill();
    ctx.restore();
  }

  return hits;
}
