import {confirmDialog} from "./modules/dom.js";
import {createOwnerInboxPanel} from "./modules/owner-inbox.js";
import {createIssuePanel} from "./modules/issue-panel.js";
import {
  collabPartitionWorkers,
  bindCollabBadge,
  refreshCollabBadges,
  collabMsgStateInfo,
  collabSelectedTargets,
  collabRestoreTargets,
  collabSetMulti,
  collabPickTarget,
  collabRecipientPayload,
  collabSendResultNotice,
  collabStateInfo,
  collabMailText,
  collabRelativeTime
} from "./modules/collab-state.js";

"use strict";
const $ = id => document.getElementById(id);
const MOBILE_SCOPE = new URL("./", location.href).pathname;
const TOKEN_KEY = "magterm.mobile.token:" + MOBILE_SCOPE;
const LEGACY_TOKEN_KEY = "magterm.mobile.token";
const TUNER_KEY = "magterm.mobile.tuner";
const THEME_KEY = "magterm.mobile.theme";
// Remove the previous sensitive snapshot rather than migrate it.
try { localStorage.removeItem("magterm.mobile.snapshot_v1"); } catch {}

// 工牌外壳快照：只存 id / 厂商 / 序号这类展示字段（不含目录、命令、任务文本），
// 让断网或电脑暂未在线时先画出上一次的工牌，真实数据到达后整体替换。
const SNAP_KEY = "magterm.mobile.cards:" + MOBILE_SCOPE;
const SYNC_PENDING_TEXT = "等待电脑同步…";
function saveCardSnapshot(workers) {
  try {
    if (!Array.isArray(workers) || !workers.length) { localStorage.removeItem(SNAP_KEY); return; }
    localStorage.setItem(SNAP_KEY, JSON.stringify(workers.slice(0, 12).map(w => ({ id: w.id, actor: w.actor, actor_label: w.actor_label, slot: w.slot }))));
  } catch {}
}
function loadCardSnapshot() {
  try {
    const raw = JSON.parse(localStorage.getItem(SNAP_KEY) || "[]");
    if (!Array.isArray(raw)) return [];
    return raw.filter(w => w && typeof w.id === "string").slice(0, 12).map(w => ({
      id: w.id, actor: w.actor || "", actor_label: w.actor_label || "", slot: Number(w.slot) || 0,
      state: "idle", connection_state: "unknown", summary: SYNC_PENDING_TEXT
    }));
  } catch { return []; }
}

let token = "";
try {
  token = localStorage.getItem(TOKEN_KEY) || "";
  // Relay installations recover using the existing path-scoped HttpOnly cookie,
  // never forward an unscoped legacy bearer to another gateway.
  if (!token && MOBILE_SCOPE === "/m/") token = localStorage.getItem(LEGACY_TOKEN_KEY) || "";
  if (token) localStorage.setItem(TOKEN_KEY, token);
  localStorage.removeItem(LEGACY_TOKEN_KEY);
} catch {}
let authenticated = false;
let sessionEpoch = 0;
let pushPublicKey = "";
let pushSubscribed = false;
const draftInputs = new Map();

let currentTheme = "dark";
try {
  const savedTheme = localStorage.getItem(THEME_KEY);
  if (savedTheme === "light" || savedTheme === "dark") currentTheme = savedTheme;
} catch {}
document.documentElement.dataset.theme = currentTheme;

function applyThemeIcon() {
  const meta = $("meta-theme-color");
  if (meta) meta.setAttribute("content", currentTheme === "dark" ? "#090d14" : "#eef2f7");
  const btn = $("theme-btn");
  if (!btn) return;
  if (currentTheme === "dark") {
    btn.innerHTML = `<svg viewBox="0 0 24 24"><circle cx="12" cy="12" r="4"/><path d="M12 2v2M12 20v2M4.93 4.93l1.41 1.41M17.66 17.66l1.41 1.41M2 12h2M20 12h2M6.34 17.66l-1.41 1.41M19.07 4.93l-1.41 1.41"/></svg>`;
  } else {
    btn.innerHTML = `<svg viewBox="0 0 24 24"><path d="M21 12.79A9 9 0 1 1 11.21 3 7 7 0 0 0 21 12.79z"/></svg>`;
  }
}
applyThemeIcon();

function prefersReducedMotion() {
  return !!window.matchMedia?.("(prefers-reduced-motion: reduce)")?.matches;
}

/* =========================================================================
   1. TACTILE SYNTHESIZED AUDIO & HARDWARE HAPTICS
   ========================================================================= */
const Sound = {
  on: true,
  ctx: null,
  streak: 0,
  lastAt: 0,
  ac() {
    if (!this.on) return null;
    const C = window.AudioContext || window.webkitAudioContext;
    if (!C) return null;
    if (!this.ctx) this.ctx = new C();
    if (this.ctx.state === "suspended") this.ctx.resume().catch(() => {});
    return this.ctx;
  },
  vib(p) {
    if (!this.on) return;
    try { navigator.vibrate?.(p); } catch {}
  },
  riffle(pitch = 1) {
    this.vib(5);
    const ctx = this.ac();
    if (!ctx) return;
    const t = ctx.currentTime;
    const o = ctx.createOscillator(), g = ctx.createGain();
    o.type = "triangle";
    o.frequency.setValueAtTime(1220 * pitch, t);
    o.frequency.exponentialRampToValueAtTime(280 * pitch, t + 0.018);
    g.gain.setValueAtTime(0.1, t);
    g.gain.exponentialRampToValueAtTime(0.0001, t + 0.02);
    o.connect(g); g.connect(ctx.destination);
    o.start(t); o.stop(t + 0.022);
  },
  flip() {
    this.vib([5, 10]);
    const ctx = this.ac();
    if (!ctx) return;
    const t = ctx.currentTime;
    const o = ctx.createOscillator(), g = ctx.createGain();
    o.type = "sine";
    o.frequency.setValueAtTime(360, t);
    o.frequency.exponentialRampToValueAtTime(920, t + 0.045);
    g.gain.setValueAtTime(0.12, t);
    g.gain.exponentialRampToValueAtTime(0.0001, t + 0.052);
    o.connect(g); g.connect(ctx.destination);
    o.start(t); o.stop(t + 0.058);
  },
  confirm() {
    this.vib([12, 20, 14]);
    const now = performance.now();
    this.streak = (now - this.lastAt < 4000) ? Math.min(this.streak + 1, 5) : 0;
    this.lastAt = now;
    const scale = [523.25, 587.33, 659.25, 783.99, 880, 1046.5];
    const f0 = scale[this.streak];
    const ctx = this.ac();
    if (!ctx) return;
    const t = ctx.currentTime;
    [f0, f0 * 1.25, f0 * 1.5].forEach((f, i) => {
      const o = ctx.createOscillator(), g = ctx.createGain();
      o.type = i === 0 ? "sine" : "triangle";
      const s = t + i * 0.038;
      o.frequency.setValueAtTime(f, s);
      g.gain.setValueAtTime(0.001, s);
      g.gain.linearRampToValueAtTime(0.11 - i * 0.02, s + 0.008);
      g.gain.exponentialRampToValueAtTime(0.0001, s + 0.25);
      o.connect(g); g.connect(ctx.destination);
      o.start(s); o.stop(s + 0.27);
    });
  },
  launch() {
    this.vib([8, 14]);
    const ctx = this.ac();
    if (!ctx) return;
    const t = ctx.currentTime;
    const o = ctx.createOscillator(), g = ctx.createGain();
    o.type = "sine";
    o.frequency.setValueAtTime(270, t);
    o.frequency.exponentialRampToValueAtTime(820, t + 0.075);
    g.gain.setValueAtTime(0.12, t);
    g.gain.exponentialRampToValueAtTime(0.0001, t + 0.085);
    o.connect(g); g.connect(ctx.destination);
    o.start(t); o.stop(t + 0.09);
  }
};

/* =========================================================================
   2. CANVAS PARTICLE & PROJECTILE FX ENGINE
   ========================================================================= */
const fxCanvas = $("fx-canvas");
const fxCtx = fxCanvas ? fxCanvas.getContext("2d") : null;
const sparks = [];
const bolts = [];
let fxLooping = false;

function resizeFx() {
  if (!fxCanvas || !fxCtx) return;
  const dpr = window.devicePixelRatio || 1;
  fxCanvas.width = window.innerWidth * dpr;
  fxCanvas.height = window.innerHeight * dpr;
  fxCtx.setTransform(dpr, 0, 0, dpr, 0, 0);
}
window.addEventListener("resize", resizeFx);
resizeFx();

function emitSparks(x, y, color = "#10b981", count = 22) {
  if (!fxCtx || prefersReducedMotion()) return;
  for (let i = 0; i < count; i++) {
    const a = (Math.PI * 2 * i) / count + (Math.random() - 0.5) * 0.45;
    const v = 2 + Math.random() * 5.6;
    sparks.push({ x, y, vx: Math.cos(a) * v, vy: Math.sin(a) * v - 1.3, r: 1.8 + Math.random() * 2.6, alpha: 1, color });
  }
  startFx();
}

function emitBolt(x1, y1, x2, y2, color, onArrive) {
  if (!fxCtx || prefersReducedMotion()) { onArrive?.(x2, y2); return; }
  bolts.push({ x1, y1, x2, y2, t: 0, color: color || "#10b981", onArrive });
  startFx();
}

function startFx() {
  if (fxLooping) return;
  fxLooping = true;
  requestAnimationFrame(stepFx);
}

function stepFx() {
  if (!fxCtx) { fxLooping = false; return; }
  fxCtx.clearRect(0, 0, window.innerWidth, window.innerHeight);

  for (let i = sparks.length - 1; i >= 0; i--) {
    const p = sparks[i];
    p.x += p.vx; p.y += p.vy;
    p.vx *= 0.94; p.vy = p.vy * 0.94 + 0.15;
    p.alpha -= 0.03;
    if (p.alpha <= 0) { sparks.splice(i, 1); continue; }
    fxCtx.save();
    fxCtx.globalAlpha = p.alpha;
    fxCtx.fillStyle = p.color;
    fxCtx.beginPath();
    fxCtx.arc(p.x, p.y, p.r, 0, Math.PI * 2);
    fxCtx.fill();
    fxCtx.restore();
  }

  for (let i = bolts.length - 1; i >= 0; i--) {
    const b = bolts[i];
    b.t = Math.min(1, b.t + 0.085);
    const e = 1 - Math.pow(1 - b.t, 3);
    const cx = b.x1 + (b.x2 - b.x1) * e;
    const cy = b.y1 + (b.y2 - b.y1) * e - Math.sin(b.t * Math.PI) * 28;
    fxCtx.save();
    fxCtx.shadowBlur = 14;
    fxCtx.shadowColor = b.color;
    fxCtx.fillStyle = "#ffffff";
    fxCtx.beginPath();
    fxCtx.arc(cx, cy, 4.8, 0, Math.PI * 2);
    fxCtx.fill();
    fxCtx.restore();
    if (b.t >= 1) {
      b.onArrive?.(cx, cy);
      bolts.splice(i, 1);
    }
  }

  if (sparks.length || bolts.length) requestAnimationFrame(stepFx);
  else fxLooping = false;
}

/* =========================================================================
   3. SILKY 120HZ SPRING PHYSICS, RELATIVE TOUCH TILT & SINGLETON GYRO
   ========================================================================= */
const TUNER_DEFAULTS = {
  stiffness: 260,
  damping: 22,
  maxTilt: 13,
  holoIntensity: 0.62,
  parallaxDepth: 16,
  handFanAngle: 5.2,
  hudOpacity: 0.9
};

const TUNER_PRESETS = {
  crisp: { stiffness: 360, damping: 26, maxTilt: 14, holoIntensity: 0.65, parallaxDepth: 18, handFanAngle: 5.2, hudOpacity: 0.9 },
  silky: { stiffness: 195, damping: 18, maxTilt: 15, holoIntensity: 0.58, parallaxDepth: 20, handFanAngle: 5.6, hudOpacity: 0.88 },
  vivid: { stiffness: 260, damping: 21, maxTilt: 18, holoIntensity: 0.92, parallaxDepth: 24, handFanAngle: 6.2, hudOpacity: 0.84 }
};

const tunerParams = { ...TUNER_DEFAULTS };
try {
  const saved = JSON.parse(localStorage.getItem(TUNER_KEY) || "null");
  if (saved && typeof saved === "object") {
    for (const k of Object.keys(TUNER_DEFAULTS)) {
      if (Number.isFinite(Number(saved[k]))) tunerParams[k] = Number(saved[k]);
    }
  }
} catch {}

function applyTunerVars() {
  const r = document.documentElement;
  r.style.setProperty("--cfg-max-tilt", String(tunerParams.maxTilt));
  r.style.setProperty("--cfg-holo-intensity", String(tunerParams.holoIntensity));
  r.style.setProperty("--cfg-parallax-depth", String(tunerParams.parallaxDepth));
  r.style.setProperty("--cfg-fan-angle", String(tunerParams.handFanAngle));
  r.style.setProperty("--cfg-hud-opacity", String(tunerParams.hudOpacity));
  try { localStorage.setItem(TUNER_KEY, JSON.stringify(tunerParams)); } catch {}
}
applyTunerVars();

class Spring1D {
  constructor(v = 0) { this.x = v; this.v = 0; this.target = v; }
  step(dt, k, c) {
    const f = -k * (this.x - this.target) - c * this.v;
    this.v += f * dt;
    this.x += this.v * dt;
    return this.x;
  }
  settled() { return Math.abs(this.target - this.x) < 0.03 && Math.abs(this.v) < 0.06; }
}

let gyroListenerBound = false;
let gyroPermissionAsked = false;
let currentCardRig = null;
let isCardGestureActive = false;
let deferredCollabRender = null;

function handleGlobalGyro(ev) {
  if (!currentCardRig || isCardGestureActive || prefersReducedMotion()) return;
  if (ev.gamma == null || ev.beta == null) return;
  const { wrapEl, rx, ry, run } = currentCardRig;
  if (!document.body.contains(wrapEl)) {
    currentCardRig = null;
    return;
  }
  const gx = Math.max(-1, Math.min(1, ev.gamma / 26));
  const gy = Math.max(-1, Math.min(1, (ev.beta - 42) / 26));
  ry.target = gx * tunerParams.maxTilt;
  rx.target = -gy * tunerParams.maxTilt;
  const px = Math.max(0, Math.min(100, 50 + gx * 38));
  const py = Math.max(0, Math.min(100, 44 + gy * 38));
  wrapEl.style.setProperty("--px", `${px.toFixed(1)}%`);
  wrapEl.style.setProperty("--py", `${py.toFixed(1)}%`);
  wrapEl.style.setProperty("--bx", `${(18 + (px / 100) * 64).toFixed(1)}%`);
  wrapEl.style.setProperty("--by", `${(18 + (py / 100) * 64).toFixed(1)}%`);
  wrapEl.style.setProperty("--holo-active", "0.84");
  run();
}

function ensureGlobalGyro(fromUserGesture = false) {
  if (gyroListenerBound || prefersReducedMotion()) return;
  if (typeof DeviceOrientationEvent !== "undefined" && typeof DeviceOrientationEvent.requestPermission === "function") {
    if (!fromUserGesture || gyroPermissionAsked) return;
    gyroPermissionAsked = true;
    DeviceOrientationEvent.requestPermission().then(st => {
      if (st === "granted" && !gyroListenerBound) {
        gyroListenerBound = true;
        window.addEventListener("deviceorientation", handleGlobalGyro, { passive: true });
      }
    }).catch(() => {});
  } else if (typeof window.DeviceOrientationEvent !== "undefined") {
    gyroListenerBound = true;
    window.addEventListener("deviceorientation", handleGlobalGyro, { passive: true });
  }
}
ensureGlobalGyro(false);

function flushDeferredCollabRender() {
  if (!isCardGestureActive && deferredCollabRender) {
    const { workers, messages } = deferredCollabRender;
    deferredCollabRender = null;
    renderCollab(workers, messages);
  }
}

// Dual-regime silky spring card: smooth relative finger tracking + momentum swipe!
function attachSpringCard(wrapEl, onSwipeDir, onSingleTap) {
  if (!wrapEl) return;
  const rx = new Spring1D(0), ry = new Spring1D(0), dxS = new Spring1D(0), sc = new Spring1D(1);
  let raf = 0, lastT = 0, down = false, sx = 0, sy = 0, downAt = 0, lx = 0, lt = 0, vx = 0, rawDx = 0, rawDy = 0;

  const run = () => {
    if (prefersReducedMotion()) {
      wrapEl.style.transform = `translate3d(${dxS.target.toFixed(1)}px,0,0)`;
      return;
    }
    if (raf) return;
    lastT = performance.now();
    raf = requestAnimationFrame(tick);
  };

  const tick = now => {
    if (!document.body.contains(wrapEl)) { raf = 0; return; }
    const dt = Math.min(0.025, Math.max(0.003, (now - lastT) / 1000));
    lastT = now;
    // Tight finger-tracking spring while dragging, supple settle spring on release
    const k = down ? 460 : tunerParams.stiffness;
    const c = down ? 36 : tunerParams.damping;
    rx.step(dt, k, c);
    ry.step(dt, k, c);
    dxS.step(dt, down ? 520 : k * 1.05, down ? 40 : c * 1.05);
    sc.step(dt, k * 1.25, c * 1.1);

    wrapEl.style.transform =
      `translate3d(${dxS.x.toFixed(2)}px,0,0) rotateX(${rx.x.toFixed(2)}deg) rotateY(${(ry.x + dxS.x * 0.045).toFixed(2)}deg) rotateZ(${(dxS.x * 0.028).toFixed(2)}deg) scale(${sc.x.toFixed(3)})`;

    const maxT = Math.max(1, tunerParams.maxTilt);
    const depth = tunerParams.parallaxDepth;
    wrapEl.style.setProperty("--char-x", `${(-(ry.x / maxT) * depth).toFixed(1)}px`);
    wrapEl.style.setProperty("--char-y", `${((rx.x / maxT) * depth * 0.72).toFixed(1)}px`);

    if (!down && rx.settled() && ry.settled() && dxS.settled() && sc.settled()) raf = 0;
    else raf = requestAnimationFrame(tick);
  };

  currentCardRig = { wrapEl, rx, ry, run };

  wrapEl.addEventListener("pointermove", e => {
    if (!down && (e.pointerType === "touch" || e.target?.closest?.("button"))) return;

    if (down) {
      const t = performance.now();
      const dtMs = Math.max(1, t - lt);
      const instVx = (e.clientX - lx) / dtMs;
      vx = vx * 0.45 + instVx * 0.55; // low-pass velocity filter for reliable flicks
      lx = e.clientX; lt = t;
      rawDx = e.clientX - sx;
      rawDy = e.clientY - sy;

      // Rubber-band damped horizontal follow + zero-snap relative tilt from touch origin
      const dampedDx = Math.sign(rawDx) * Math.pow(Math.abs(rawDx), 0.92);
      dxS.target = dampedDx;
      if (!prefersReducedMotion()) {
        const nx = Math.max(-1, Math.min(1, rawDx / 115));
        const ny = Math.max(-1, Math.min(1, rawDy / 145));
        ry.target = nx * tunerParams.maxTilt;
        rx.target = -ny * tunerParams.maxTilt;
        const px = 50 + nx * 38;
        const py = 44 + ny * 38;
        wrapEl.style.setProperty("--px", `${px.toFixed(1)}%`);
        wrapEl.style.setProperty("--py", `${py.toFixed(1)}%`);
        wrapEl.style.setProperty("--bx", `${(18 + (px / 100) * 64).toFixed(1)}%`);
        wrapEl.style.setProperty("--by", `${(18 + (py / 100) * 64).toFixed(1)}%`);
        wrapEl.style.setProperty("--holo-active", "0.9");
        wrapEl.style.setProperty("--glare-alpha", "0.4");
      }
    } else if (!prefersReducedMotion()) {
      // Desktop mouse hover tilt
      const r = wrapEl.getBoundingClientRect();
      const px = Math.max(0, Math.min(1, (e.clientX - r.left) / r.width));
      const py = Math.max(0, Math.min(1, (e.clientY - r.top) / r.height));
      rx.target = (0.5 - py) * 2 * tunerParams.maxTilt;
      ry.target = (px - 0.5) * 2 * tunerParams.maxTilt;
      wrapEl.style.setProperty("--px", `${(px * 100).toFixed(1)}%`);
      wrapEl.style.setProperty("--py", `${(py * 100).toFixed(1)}%`);
      wrapEl.style.setProperty("--bx", `${(18 + px * 64).toFixed(1)}%`);
      wrapEl.style.setProperty("--by", `${(18 + py * 64).toFixed(1)}%`);
      wrapEl.style.setProperty("--holo-active", "0.9");
      wrapEl.style.setProperty("--glare-alpha", "0.42");
    }
    run();
  });

  wrapEl.addEventListener("pointerdown", e => {
    ensureGlobalGyro(true);
    if (e.target.closest("button")) return;
    // 只有卡片中间的滑动区响应拖动；其余区域与背面一律不起手势
    if (!e.target.closest(".tcg-swipe-zone")) return;
    down = true;
    isCardGestureActive = true;
    sx = lx = e.clientX;
    sy = e.clientY;
    downAt = lt = performance.now();
    rawDx = rawDy = vx = 0;
    sc.target = 0.985;
    try { wrapEl.setPointerCapture?.(e.pointerId); } catch {}
    run();
  });

  const resetPosition = () => {
    down = false;
    isCardGestureActive = false;
    sc.target = 1;
    dxS.target = 0; rx.target = 0; ry.target = 0;
    wrapEl.style.setProperty("--holo-active", "0.52");
    wrapEl.style.setProperty("--glare-alpha", "0.22");
    run();
    flushDeferredCollabRender();
  };

  wrapEl.addEventListener("pointerup", () => {
    if (!down) {
      rx.target = 0; ry.target = 0;
      run();
      return;
    }
    const swipedNext = rawDx < -64 || (rawDx < -24 && vx < -0.45);
    const swipedPrev = rawDx > 64 || (rawDx > 24 && vx > 0.45);
    const isTap = Math.hypot(rawDx, rawDy) < 10 && (performance.now() - downAt) < 450;
    down = false;
    isCardGestureActive = false;
    sc.target = 1;
    if (swipedNext) { onSwipeDir?.(1); flushDeferredCollabRender(); return; }
    if (swipedPrev) { onSwipeDir?.(-1); flushDeferredCollabRender(); return; }
    resetPosition();
    if (isTap) onSingleTap?.();
  });

  wrapEl.addEventListener("pointercancel", () => {
    if (!down) return;
    rawDx = rawDy = vx = 0;
    resetPosition();
  });

  wrapEl.addEventListener("pointerleave", () => {
    if (!down) {
      rx.target = 0; ry.target = 0;
      wrapEl.style.setProperty("--holo-active", "0.52");
      wrapEl.style.setProperty("--glare-alpha", "0.22");
      run();
    }
  });
}

/* =========================================================================
   4. PRELOADED PORTRAIT DECK, OUTSIDE-TAP COLLAPSE & TELEMETRY
   ========================================================================= */
const ALL_CARD_ARTS = [
  "./icons/card-gemini-1.jpg",
  "./icons/card-gemini-2.jpg",
  "./icons/card-chatgpt-1.jpg",
  "./icons/card-chatgpt-2.jpg",
  "./icons/card-claude-1.jpg"
];

// Preload all 5 portraits into decoded GPU/Image memory for 0ms swipe transitions
const preloadedImages = ALL_CARD_ARTS.map(src => {
  const img = new Image();
  img.decoding = "async";
  img.src = src;
  return img;
});
void preloadedImages;

// Global outside-tap auto-collapse for Archived Popover!
document.addEventListener("pointerdown", e => {
  const openFold = document.querySelector("details.archived-drawer[open]");
  if (!openFold) return;
  if (openFold.contains(e.target) || e.target.closest?.("#refresh-btn")) return;
  openFold.open = false;
  Sound.riffle(0.92);
}, true);

let portraitMapCache = new Map();

function preferredArtsForWorker(w) {
  const id = String(w?.id || "").toLowerCase();
  const actor = String(w?.actor || "").toLowerCase();
  const even = (Number(w?.slot) || 1) % 2 === 0;
  if (id.includes("claude") || actor.includes("claude")) {
    return ["./icons/card-claude-1.jpg"];
  }
  if (id.includes("chatgpt") || id.includes("codex") || id.includes("openai") || actor.includes("chatgpt") || actor.includes("codex")) {
    return even
      ? ["./icons/card-chatgpt-1.jpg", "./icons/card-chatgpt-2.jpg"]
      : ["./icons/card-chatgpt-2.jpg", "./icons/card-chatgpt-1.jpg"];
  }
  if (id.includes("gemini") || actor.includes("gemini")) {
    return even
      ? ["./icons/card-gemini-1.jpg", "./icons/card-gemini-2.jpg"]
      : ["./icons/card-gemini-2.jpg", "./icons/card-gemini-1.jpg"];
  }
  return ALL_CARD_ARTS;
}

function rebuildPortraitMap(primaryWorkers, archivedWorkers) {
  const map = new Map();
  const usedInHand = new Set();
  const assign = (w, idx, avoidUsed) => {
    const prefs = preferredArtsForWorker(w);
    if (avoidUsed) {
      const pHit = prefs.find(a => !usedInHand.has(a));
      if (pHit) { usedInHand.add(pHit); map.set(w.id, pHit); return; }
      const anyFree = ALL_CARD_ARTS.find(a => !usedInHand.has(a));
      if (anyFree) { usedInHand.add(anyFree); map.set(w.id, anyFree); return; }
    }
    const slot = Math.abs(Number(w?.slot) || (idx + 1));
    map.set(w.id, prefs[slot % prefs.length] || ALL_CARD_ARTS[slot % ALL_CARD_ARTS.length]);
  };
  primaryWorkers.forEach((w, i) => assign(w, i, true));
  archivedWorkers.forEach((w, i) => assign(w, i, false));
  portraitMapCache = map;
}

function workerVisualProfile(w, idx = 0) {
  const id = String(w?.id || "").toLowerCase();
  const actor = String(w?.actor || "").toLowerCase();
  const slot = Number(w?.slot) || (idx + 1);
  const even = slot % 2 === 0;
  const art = portraitMapCache.get(w?.id) || preferredArtsForWorker(w)[0] || ALL_CARD_ARTS[0];

  if (id.includes("claude") || actor.includes("claude")) {
    return { art, icon: "./icons/claude-color.svg", accent: "#fb923c", rim: "rgba(251, 146, 60, 0.56)", glow: "rgba(249, 115, 22, 0.24)", model: "Claude" };
  }
  if (id.includes("chatgpt") || id.includes("codex") || id.includes("openai") || actor.includes("chatgpt") || actor.includes("codex")) {
    return {
      art,
      icon: id.includes("codex") ? "./icons/codex-color.svg" : "./icons/openai.svg",
      accent: even ? "#10b981" : "#22d3ee",
      rim: even ? "rgba(16, 185, 129, 0.56)" : "rgba(34, 211, 238, 0.54)",
      glow: even ? "rgba(16, 185, 129, 0.24)" : "rgba(6, 182, 212, 0.24)",
      model: id.includes("codex") ? "Codex" : "ChatGPT"
    };
  }
  if (id.includes("gemini") || actor.includes("gemini")) {
    return { art, icon: "./icons/gemini-color.svg", accent: "#38bdf8", rim: "rgba(56, 189, 248, 0.56)", glow: "rgba(56, 189, 248, 0.26)", model: "Gemini" };
  }
  return { art, icon: "./icons/antigravity-color.svg", accent: "#a78bfa", rim: "rgba(167, 139, 250, 0.52)", glow: "rgba(139, 92, 246, 0.24)", model: w?.actor_label || w?.actor || "Agent" };
}

function esc(s) {
  return String(s ?? "").replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;").replace(/"/g, "&quot;");
}

function cleanTaskTitle(w) {
  if (w.summary) return w.summary;
  if (w.role) return w.role;
  const dt = String(w.display_title || "");
  const idx = dt.indexOf("·");
  if (idx >= 0 && idx + 1 < dt.length) return dt.slice(idx + 1).trim();
  return dt || "在线待命";
}

function shortPath(cwd) {
  if (!cwd) return "~";
  const parts = String(cwd).replace(/^\/Users\/[^/]+/, "~").split("/").filter(Boolean);
  if (parts.length <= 3) return parts.join("/");
  return parts[0] + "/…/" + parts.slice(-2).join("/");
}

function connectionLabel(state) {
  if (state === "online") return "在线";
  if (state === "offline") return "离线";
  return "连接未知";
}

function receptionLabel(w) {
  if (w.connection_state === "offline") return "离线信箱暂存";
  if (w.active_waiter) return "实时监听中";
  if (w.inflight > 0 || w.reception_state === "inflight_opportunity") return "工具返回捎带";
  return "信箱排队待取";
}

function deriveFocusTags(w, isArchived = false) {
  const tags = [];
  if (isArchived) tags.push("已归档");
  const idLabel = w.identity_kind === "native" ? "原生会话" : (w.handle_confirmed ? "会话票据" : "连接级");
  tags.push(idLabel);
  if (w.host_kind) tags.push(w.host_kind + (w.locator_verified ? " 已确认" : ""));
  if (Array.isArray(w.claims) && w.claims.length) {
    for (const c of w.claims.slice(0, 2)) tags.push(shortPath(c));
  }
  for (const m of collabMailText(w)) tags.push(m);
  if (w.last_tool && tags.length < 4) tags.push("工具: " + w.last_tool);
  return tags.slice(0, 4);
}

/* =========================================================================
   5. 3-TAB ROUTING, CORE API, CUSTOM AGENT SHEET & NODES
   ========================================================================= */
let activeMobileTab = "cards";

function switchMobileTab(tab) {
  activeMobileTab = tab;
  document.querySelectorAll("[data-mob-tab]").forEach(btn => {
    btn.classList.toggle("active", btn.getAttribute("data-mob-tab") === tab);
  });
  document.querySelectorAll("[data-tab-pane]").forEach(pane => {
    pane.hidden = pane.getAttribute("data-tab-pane") !== tab;
  });
  if (tab === "issues") {
    const ic = $("issues-card");
    if (ic && !ic.open) ic.open = true;
    else issuePanel.refresh();
  }
  if (tab === "cards") {
    renderHeroStage(allWorkersCache, true);
    syncMiniHandSelection();
  }
  Sound.riffle(1.04);
}

document.querySelectorAll("[data-mob-tab]").forEach(btn => {
  btn.onclick = () => switchMobileTab(btn.getAttribute("data-mob-tab"));
});

function setTabBadge(id, count) {
  const el = $(id);
  if (!el) return;
  const n = Number(count) || 0;
  el.hidden = n <= 0;
  if (n > 0) el.textContent = n > 99 ? "99+" : String(n);
}

function clearMobileSession() {
  sessionEpoch++;
  authenticated = false;
  lastFullStatusAt = 0;
  latestAppliedStatusSeq = ++statusReqSeq;
  latestNodesSeq = 0;
  knownNoticeSeq = null;
  shownNoticeIDs.clear();
  profileDevice = "";
  backgroundScheduled = false;
  fullStatusInFlight = false;
  gateState = {};
  pushPublicKey = "";
  pushSubscribed = false;
  draftInputs.clear();
  issuePanel.reset();
  ownerInboxPanel.reset();
  isCardGestureActive = false;
  deferredCollabRender = null;
  activeWorkerID = "";
  try { localStorage.removeItem(SNAP_KEY); } catch {}
  renderAsks([]);
  renderCollab([], []);
  renderNodes([]);
  closeTargetPickerSheet();
  $("live-notice-banner").hidden = true;
  $("live-notice-title").textContent = "";
  $("live-notice-body").textContent = "";
  $("collab-input").value = "";
  setTabBadge("tab-badge-messages", 0);
  setTabBadge("tab-badge-issues", 0);
  setTabBadge("tab-badge-cards", 0);
  setMobileReady(false);
}

function setMobileReady(ready) {
  $("app-view").inert = !ready;
  $("gate-pill-btn").disabled = !ready;
  if (!ready) {
    $("gate-pill-btn").textContent = "未连接";
    $("gate-pill-btn").className = "gate-pill";
  }
}

function saveToken(t) {
  clearMobileSession();
  token = t || "";
  try {
    if (token) localStorage.setItem(TOKEN_KEY, token);
    else localStorage.removeItem(TOKEN_KEY);
  } catch {}
}

let appliedBootTicket = "";
function updateManifestBoot(boot) {
  if (!boot || boot === appliedBootTicket) return;
  appliedBootTicket = boot;
  const link = $("pwa-manifest");
  if (link) link.href = "./manifest.webmanifest?b=" + encodeURIComponent(boot);
}

let toastTimer = 0;
function toast(msg) {
  const el = $("toast");
  if (!el) return;
  el.textContent = msg;
  el.hidden = false;
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => { el.hidden = true; }, 2600);
}

async function mapi(path, method = "GET", body) {
  const epoch = sessionEpoch;
  const headers = { "Content-Type": "application/json" };
  if (token) headers["Authorization"] = "Bearer " + token;
  const r = await fetch("./api" + path, {
    method,
    headers,
    cache: "no-store",
    credentials: "same-origin",
    body: body === undefined ? undefined : JSON.stringify(body)
  });
  const data = await r.json().catch(() => ({}));
  if (epoch !== sessionEpoch) throw new Error("会话已切换");
  if (!r.ok) {
    if (path !== "/pair" && path !== "/boot" && (r.status === 401 || r.status === 403)) {
      if (r.status === 401) saveToken("");
      else clearMobileSession();
      showPairView(data.error || "手机远程访问不可用");
    }
    const err = new Error(data.error || ("请求失败 (" + r.status + ")"));
    err.status = r.status;
    throw err;
  }
  return data;
}

const ownerInboxPanel = createOwnerInboxPanel({
  root: $("owner-inbox-panel"),
  count: $("owner-inbox-count"),
  request: mapi,
  notify: toast,
  onChanged: () => refreshStatus()
});
const issuePanel = createIssuePanel({
  root: $("issue-panel"),
  request: mapi,
  notify: toast
});

function isIOS() {
  return /iPad|iPhone|iPod/.test(navigator.userAgent) || (navigator.platform === "MacIntel" && navigator.maxTouchPoints > 1);
}
function isStandalone() {
  return window.matchMedia?.("(display-mode: standalone)")?.matches || window.navigator.standalone === true;
}

function urlBase64ToUint8Array(b64) {
  const pad = "=".repeat((4 - (b64.length % 4)) % 4);
  const raw = atob((b64 + pad).replace(/-/g, "+").replace(/_/g, "/"));
  const out = new Uint8Array(raw.length);
  for (let i = 0; i < raw.length; i++) out[i] = raw.charCodeAt(i);
  return out;
}

function showPairView(errMsg = "") {
  $("app-view").hidden = true;
  $("pair-view").hidden = false;
  $("conn-dot").className = "dot warn";
  $("conn-text").textContent = "等待绑定";
  $("conn-latency").textContent = "";
  const errEl = $("pair-err");
  if (errMsg) { errEl.textContent = errMsg; errEl.hidden = false; }
  else { errEl.hidden = true; }
}

function renderPushSection(dev) {
  const iosNeedsHome = isIOS() && !isStandalone();
  $("ios-a2hs-card").hidden = !iosNeedsHome || !!dev.push_subscribed;
  const subbed = !!dev.push_subscribed;
  pushSubscribed = subbed;
  $("push-title").textContent = subbed ? "✓ 锁屏通知已开启" : "锁屏通知";
  if (subbed && dev.push_channel === "fcm") {
    $("push-desc").textContent = "已连接浏览器 FCM 推送通道。";
  } else if (subbed) {
    $("push-desc").textContent = "已绑定「" + (dev.label || "当前设备") + "」，任务完成或需确认时推送通知。";
  } else if (iosNeedsHome) {
    $("push-desc").textContent = "添加到主屏幕后从桌面图标打开即可启用锁屏推送。";
  } else {
    $("push-desc").textContent = "开启系统通知权限后可接收锁屏提醒。";
  }
  $("push-enable-btn").hidden = subbed || iosNeedsHome;
  $("push-test-btn").hidden = false;
}

function renderGate(gate, activeTasks) {
  const pBtn = $("gate-pause-btn"), sBtn = $("gate-stop-btn"), desc = $("gate-desc"), pill = $("gate-pill-btn");
  if (gate?.stopped) {
    desc.textContent = "已停止所有任务并锁定";
    pBtn.textContent = "恢复允许操作";
    pBtn.className = "primary";
    sBtn.disabled = true;
    pill.textContent = "已停止";
    pill.className = "gate-pill stopped";
  } else if (gate?.paused) {
    desc.textContent = "已暂停新操作 · 活跃任务 " + (activeTasks || 0) + " 个";
    pBtn.textContent = "恢复操作";
    pBtn.className = "primary";
    sBtn.disabled = false;
    pill.textContent = "已暂停";
    pill.className = "gate-pill paused";
  } else {
    desc.textContent = "运行正常 · 活跃任务 " + (activeTasks || 0) + " 个";
    pBtn.textContent = "暂停操作";
    pBtn.className = "";
    sBtn.disabled = false;
    pill.textContent = activeTasks ? ("运行中 · " + activeTasks) : "运行中";
    pill.className = "gate-pill";
  }
}

let currentAsksCount = 0;
function renderAsks(asks) {
  currentAsksCount = asks.length;
  const card = $("asks-card"), badge = $("asks-badge"), box = $("asks-list");
  card.hidden = !asks.length;
  badge.textContent = asks.length ? ("待处理 " + asks.length + " 项") : "0 项";

  for (const inp of box.querySelectorAll("input[data-jid]")) {
    draftInputs.set(inp.dataset.jid, inp.value);
  }
  const activeIDs = new Set(asks.map(a => a.job_id));
  for (const k of [...draftInputs.keys()]) {
    if (!activeIDs.has(k)) draftInputs.delete(k);
  }

  const focused = document.activeElement;
  if (focused && focused.dataset?.jid && activeIDs.has(focused.dataset.jid) && box.children.length === asks.length) {
    return;
  }

  box.replaceChildren();
  for (const a of asks) {
    const wrap = document.createElement("div");
    wrap.className = "ask-box";
    const head = document.createElement("p");
    head.style.fontWeight = "650";
    head.style.color = "var(--fg)";
    head.textContent = a.actor + " · " + (a.node === "local" ? "家里电脑" : a.node);
    const prompt = document.createElement("div");
    prompt.className = "ask-prompt";
    prompt.textContent = a.prompt;
    wrap.append(head, prompt);

    if (a.takeover_url) {
      const link = document.createElement("a");
      link.className = "link-btn";
      link.href = a.takeover_url;
      link.target = "_blank";
      link.rel = "noopener noreferrer";
      link.textContent = "打开电脑画面操作 ↗";
      wrap.append(link);
    }

    let inp = null;
    if (a.allow_input) {
      inp = document.createElement("input");
      inp.type = "text";
      inp.dataset.jid = a.job_id;
      inp.placeholder = "输入验证码或回复…";
      inp.value = draftInputs.get(a.job_id) || "";
      inp.oninput = () => draftInputs.set(a.job_id, inp.value);
      wrap.append(inp);
    }

    if (Array.isArray(a.choices) && a.choices.length) {
      const chRow = document.createElement("div");
      chRow.className = "btns";
      for (const ch of a.choices) {
        const b = document.createElement("button");
        b.type = "button";
        b.textContent = ch;
        b.onclick = ev => answerAsk(a.job_id, true, ch, ev);
        chRow.append(b);
      }
      wrap.append(chRow);
    }

    const acts = document.createElement("div");
    acts.className = "btns";
    const okBtn = document.createElement("button");
    okBtn.type = "button";
    okBtn.className = "primary";
    okBtn.textContent = a.allow_input ? "确认并发送" : "确认";
    okBtn.onclick = ev => answerAsk(a.job_id, true, inp ? inp.value.trim() : "", ev);
    const denyBtn = document.createElement("button");
    denyBtn.type = "button";
    denyBtn.className = "danger";
    denyBtn.textContent = "拒绝";
    denyBtn.onclick = ev => answerAsk(a.job_id, false, inp ? inp.value.trim() : "", ev);
    acts.append(okBtn, denyBtn);
    wrap.append(acts);
    box.append(wrap);
  }
}

function makeMetricBar(label, pct, cls) {
  const wrap = document.createElement("div");
  const top = document.createElement("div");
  top.className = "m-top";
  const left = document.createElement("span");
  left.textContent = label;
  const right = document.createElement("b");
  const pctNum = Number.isFinite(pct) ? Math.round(pct) : null;
  right.textContent = pctNum != null ? (pctNum + "%") : "—";
  top.append(left, right);
  const bar = document.createElement("div");
  bar.className = "bar " + cls;
  const fill = document.createElement("i");
  fill.style.width = (pctNum != null ? Math.max(4, Math.min(100, pctNum)) : 0) + "%";
  bar.append(fill);
  wrap.append(top, bar);
  return wrap;
}

function shortNodeName(n) {
  if (!n) return "家里电脑";
  if (n.is_local || n.name === "local") return "家里电脑";
  return n.label || n.name || "远端节点";
}

function renderNodes(nodes) {
  const box = $("nodes-list");
  const list = nodes || [];
  const primary = list[0];

  if (primary) {
    const isUp = primary.online !== false && primary.state !== "offline";
    if (isUp && $("conn-text")) {
      $("conn-text").textContent = shortNodeName(primary);
      $("conn-latency").textContent = (primary.latency_ms ?? 0) + "ms";
    }
    const cpuVal = primary.telemetry?.cpu_percent ?? primary.cpu_percent;
    if (Number.isFinite(cpuVal) && $("header-cpu-fill")) {
      $("header-cpu-fill").style.width = Math.max(6, Math.min(100, Math.round(cpuVal))) + "%";
    }
  }

  if (!box) return;
  box.replaceChildren();
  if (!list.length) {
    $("nodes-strip").hidden = true;
    return;
  }
  $("nodes-strip").hidden = false;

  for (const n of list) {
    const item = document.createElement("div");
    item.style.display = "flex";
    item.style.flexDirection = "column";
    item.style.gap = "6px";
    const top = document.createElement("div");
    top.className = "row";
    top.style.fontSize = "12px";
    const title = document.createElement("strong");
    title.textContent = shortNodeName(n);
    const isUp = n.online !== false && n.state !== "offline";
    const pill = document.createElement("span");
    pill.className = "mono";
    pill.style.color = isUp ? "#34d399" : "var(--muted)";
    pill.textContent = isUp ? ((n.latency_ms ?? 0) + "ms") : "离线";
    top.append(title, pill);
    item.append(top);

    const t = n.telemetry || n;
    if (t && (t.cpu_percent !== undefined || t.mem_percent !== undefined || t.disk_percent !== undefined)) {
      const m = document.createElement("div");
      m.className = "metrics";
      m.append(
        makeMetricBar("CPU", t.cpu_percent, "cpu"),
        makeMetricBar("内存", t.mem_percent, "mem"),
        makeMetricBar("磁盘", t.disk_percent, "disk")
      );
      item.append(m);
    }
    box.append(item);
  }
}

async function answerAsk(jobId, approved, reply, ev) {
  try {
    if (ev?.currentTarget) {
      const r = ev.currentTarget.getBoundingClientRect();
      emitSparks(r.left + r.width / 2, r.top + r.height / 2, approved ? "#10b981" : "#ef4444", 24);
    }
    if (approved) Sound.confirm(); else Sound.riffle(0.8);
    const r = await mapi("/asks/" + encodeURIComponent(jobId) + "/answer", "POST", { approved, reply });
    draftInputs.delete(jobId);
    toast(r.won_cas ? (approved ? "已确认，继续运行" : "已拒绝该操作") : "已在其他设备处理");
    await refreshStatus();
  } catch (e) { toast(e.message); }
}

/* =========================================================================
   6. DESIGNED AGENT PICKER SHEET + UNIFIED HERO STAGE + RECONCILIATION
   ========================================================================= */
let activeWorkerID = "";
let cardLayoutMode = "deck";
let cardFlipped = false;
let lastHeroSig = "";
let allWorkersCache = [];
let primaryWorkersCache = [];
let archivedSetCache = new Set();
const expandedMsgIDs = new Set();
let collabSendInFlight = false;

function describeTargetRouting(sel, workersById) {
  if (!sel) return { mode: "none", chip: "@未选", triggerText: "未选择接收智能体", targets: [], label: "未选择接收会话", sub: "" };
  const chosen = collabSelectedTargets(sel);
  if (!chosen.length) {
    return { mode: "none", chip: "@未选", triggerText: "未选择接收智能体", targets: [], label: "未选择接收会话", sub: "请点选工牌或切换目标" };
  }
  if (!sel.multiple && chosen.length === 1 && chosen[0] === "*") {
    return { mode: "broadcast", chip: "@广播", triggerText: "全部在岗会话（广播）", targets: ["*"], label: "发送至：全部会话（广播）", sub: "仅投递当前可接收会话" };
  }
  if (sel.multiple && chosen.length > 1) {
    return {
      mode: "multi",
      chip: `@多人(${chosen.length})`,
      triggerText: `已选 ${chosen.length} 个会话：${chosen.join("、")}`,
      targets: chosen,
      label: `发送至：${chosen.length} 个会话（${chosen.join("、")}）`,
      sub: "多人定向投递"
    };
  }
  const singleId = chosen[0];
  const w = workersById.get(singleId);
  if (!w) {
    return { mode: "none", chip: "@未选", triggerText: "未选择接收智能体", targets: [], label: "未选择接收会话", sub: "" };
  }
  const isArc = archivedSetCache.has(singleId);
  const rec = receptionLabel(w);
  return {
    mode: "single",
    chip: "@" + singleId,
    triggerText: `${singleId} · ${cleanTaskTitle(w)}`,
    targets: [singleId],
    worker: w,
    isArchived: isArc,
    label: `发送至：${singleId}${isArc ? "（已归档）" : ""}`,
    sub: rec
  };
}

function updateTargetHintUI() {
  const hint = $("target-route-hint");
  const sel = $("collab-target");
  const subBtn = $("collab-submit");
  const chipBtn = $("target-chip-btn");
  const trigLbl = $("custom-target-label");
  if (!sel) return;
  const byId = new Map(allWorkersCache.map(w => [w.id, w]));
  const route = describeTargetRouting(sel, byId);

  if (chipBtn) {
    chipBtn.textContent = route.chip;
    chipBtn.classList.toggle("invalid", route.mode === "none");
  }
  if (trigLbl) {
    trigLbl.textContent = route.triggerText;
  }
  if (hint) {
    hint.innerHTML = "";
    const left = document.createElement("span");
    left.style.fontWeight = "600";
    left.style.color = route.mode === "none" ? "var(--status-error)" : "var(--fg)";
    left.textContent = route.label;
    const right = document.createElement("span");
    right.style.color = "var(--muted)";
    right.textContent = route.sub;
    hint.append(left, right);
  }
  if (subBtn) subBtn.disabled = collabSendInFlight || route.mode === "none";
  if (!$("target-sheet-mask")?.hidden) renderTargetPickerSheet();
}

// Custom Designed Agent Picker Sheet Logic
function openTargetPickerSheet() {
  const mask = $("target-sheet-mask");
  if (!mask) return;
  mask.hidden = false;
  renderTargetPickerSheet();
  Sound.riffle(1.04);
}
function closeTargetPickerSheet() {
  const mask = $("target-sheet-mask");
  if (mask) mask.hidden = true;
}

$("target-chip-btn")?.addEventListener("click", openTargetPickerSheet);
$("custom-target-trigger")?.addEventListener("click", openTargetPickerSheet);
$("target-sheet-close")?.addEventListener("click", closeTargetPickerSheet);
$("target-sheet-mask")?.addEventListener("click", e => {
  if (e.target === $("target-sheet-mask")) closeTargetPickerSheet();
});

document.querySelectorAll("[data-pick-mode]").forEach(btn => {
  btn.onclick = () => {
    const mode = btn.getAttribute("data-pick-mode");
    const sel = $("collab-target");
    if (!sel) return;
    Sound.riffle(1.08);
    if (mode === "broadcast") {
      if (sel.multiple) {
        collabSetMulti(sel, false);
        $("collab-multi")?.setAttribute("aria-pressed", "false");
      }
      collabPickTarget(sel, "*");
      updateTargetHintUI();
      renderHeroStage(allWorkersCache, true);
      syncMiniHandSelection();
      closeTargetPickerSheet();
      return;
    }
    if (mode === "multi") {
      if (!sel.multiple) {
        collabSetMulti(sel, true);
        $("collab-multi")?.setAttribute("aria-pressed", "true");
      }
    } else {
      if (sel.multiple) {
        collabSetMulti(sel, false);
        $("collab-multi")?.setAttribute("aria-pressed", "false");
      }
      if (sel.value === "*" && allWorkersCache[0]) {
        collabPickTarget(sel, activeWorkerID || allWorkersCache[0].id);
      }
    }
    updateTargetHintUI();
    renderHeroStage(allWorkersCache, true);
    syncMiniHandSelection();
  };
});

function renderTargetPickerSheet() {
  const listEl = $("target-picker-list");
  const subHint = $("picker-sub-hint");
  const sel = $("collab-target");
  if (!listEl || !sel) return;

  const chosen = new Set(collabSelectedTargets(sel));
  const isBcast = !sel.multiple && chosen.size === 1 && chosen.has("*");
  const curMode = isBcast ? "broadcast" : (sel.multiple ? "multi" : "single");

  document.querySelectorAll("[data-pick-mode]").forEach(b => {
    b.classList.toggle("active", b.getAttribute("data-pick-mode") === curMode);
  });

  if (subHint) {
    subHint.textContent = curMode === "multi"
      ? "可勾选多个会话同时投递，选好后点右上角完成"
      : (curMode === "broadcast" ? "将广播至全部当前在岗可接收会话" : "点选任意工牌立即切换并锁定发送目标");
  }

  listEl.replaceChildren();

  const buildRow = (w, i, isArc) => {
    const prof = workerVisualProfile(w, i);
    const st = collabStateInfo(w);
    const isSel = chosen.has(w.id);
    const row = document.createElement("button");
    row.type = "button";
    row.className = "picker-item" + (isSel ? " selected" : "");
    row.innerHTML = `
      <img class="picker-thumb" src="${esc(prof.art)}" alt="">
      <div style="flex:1;min-width:0;display:flex;flex-direction:column;gap:2px">
        <div style="display:flex;align-items:center;gap:6px">
          <strong class="mono" style="font-size:13px">${esc(w.id)}</strong>
          <span style="font-size:10.5px;padding:1px 7px;border-radius:999px;background:rgba(255,255,255,0.08);color:var(--fg2)">${esc(isArc ? "已归档" : st.text)}</span>
        </div>
        <div style="font-size:12px;color:var(--fg2);overflow:hidden;text-overflow:ellipsis;white-space:nowrap">${esc(cleanTaskTitle(w))}</div>
      </div>
      <span class="picker-check">✓</span>
    `;
    row.onclick = () => {
      Sound.riffle(1.1);
      if (sel.multiple) {
        collabPickTarget(sel, w.id);
        activeWorkerID = w.id;
        updateTargetHintUI();
        renderHeroStage(allWorkersCache, true);
        syncMiniHandSelection();
      } else {
        activeWorkerID = w.id;
        cardFlipped = false;
        collabPickTarget(sel, w.id);
        updateTargetHintUI();
        renderHeroStage(allWorkersCache, true);
        syncMiniHandSelection();
        closeTargetPickerSheet();
      }
    };
    return row;
  };

  primaryWorkersCache.forEach((w, i) => listEl.append(buildRow(w, i, false)));
  const arcWorkers = allWorkersCache.filter(w => archivedSetCache.has(w.id));
  if (arcWorkers.length) {
    const det = document.createElement("details");
    det.style.marginTop = "4px";
    const sum = document.createElement("summary");
    sum.style.cursor = "pointer";
    sum.style.fontSize = "12px";
    sum.style.color = "var(--muted)";
    sum.style.padding = "6px 4px";
    sum.textContent = `已归档会话 (${arcWorkers.length})`;
    const box = document.createElement("div");
    box.style.display = "flex";
    box.style.flexDirection = "column";
    box.style.gap = "7px";
    box.style.marginTop = "6px";
    arcWorkers.forEach((w, i) => {
      if (chosen.has(w.id)) det.open = true;
      box.append(buildRow(w, i, true));
    });
    det.append(sum, box);
    listEl.append(det);
  }
}

function workerFullSignature(w) {
  return [
    w.id, w.actor, w.actor_label, w.slot, w.display_title, w.role, w.summary,
    w.identity_kind, w.handle_confirmed, w.host_kind, w.locator_verified,
    (w.claims || []).join(","), w.node, w.cwd, w.state, w.lifecycle, w.archived,
    w.active_job, w.last_tool, w.last_command, w.call_seq, w.created_at,
    w.last_seen_at, w.done_at, w.queued_count, w.pending_ack_count, w.inflight,
    w.executing, w.active_waiter, w.reception_state, w.connection_state,
    w.wake_pending, w.wake_state, portraitMapCache.get(w.id) || ""
  ].join("|");
}

function renderHeroSkeleton() {
  const stage = $("hero-card-stage");
  if (!stage || stage.children.length) return;
  // 静态工牌外壳：框、立绘、按钮都不依赖远程数据，数据到达后整体替换
  stage.innerHTML = `
    <div class="tcg-card-wrap" id="hero-card-placeholder" style="--card-rim:rgba(148,163,184,0.45);--card-glow:rgba(100,116,139,0.2)">
      <div class="tcg-floating">
        <div class="tcg-flipper">
          <div class="tcg-face tcg-front">
            <div class="tcg-art-layer"><img src="${esc(ALL_CARD_ARTS[0])}" alt="" decoding="async"></div>
            <div class="tcg-vignette"></div>
            <div class="tcg-top-stack">
              <div class="tcg-top-bar">
                <div class="tcg-id-chip"><span style="color:#94a3b8;font-size:12px">✦</span><span class="mono">待连接</span></div>
                <span class="tcg-status-pill"><span>同步中</span></span>
              </div>
              <div class="tcg-loc-pill"><span style="font-weight:650;color:#f8fafc">家里电脑</span></div>
            </div>
            <div class="tcg-hud-plate">
              <div class="tcg-task-title">${esc(SYNC_PENDING_TEXT)}</div>
            </div>
          </div>
        </div>
      </div>
    </div>
  `;
}

function renderHeroStage(allWorkers, force = false) {
  const stage = $("hero-card-stage");
  const sel = $("collab-target");
  if (!stage) return;

  if (!allWorkers.length) {
    lastHeroSig = "empty";
    currentCardRig = null;
    stage.innerHTML = `<div style="padding:26px 12px;text-align:center;color:var(--muted);font-size:13px">当前暂无在线会话</div>`;
    return;
  }

  const byId = new Map(allWorkers.map(w => [w.id, w]));
  const route = describeTargetRouting(sel, byId);

  if (route.mode === "single" && route.worker) {
    activeWorkerID = route.worker.id;
  } else if (!byId.has(activeWorkerID)) {
    activeWorkerID = (primaryWorkersCache[0] || allWorkers[0]).id;
  }

  const idx = Math.max(0, allWorkers.findIndex(x => x.id === activeWorkerID));
  const w = allWorkers[idx];
  const isArchived = archivedSetCache.has(w.id);
  const prof = workerVisualProfile(w, idx);
  $("ambient-aura").style.background = `radial-gradient(ellipse 92% 55% at 50% 14%, ${prof.glow}, transparent 72%)`;

  const sig = JSON.stringify({
    layout: cardLayoutMode,
    active: activeWorkerID,
    routeMode: route.mode,
    routeTargets: route.targets,
    workers: allWorkers.map(workerFullSignature)
  });

  if (!force && sig === lastHeroSig) return;
  lastHeroSig = sig;

  const routeBannerHtml = (route.mode !== "single")
    ? `<div class="stage-route-banner" data-route-mode="${esc(route.mode)}">
         <span>${esc(route.label)}</span>
         <span style="font-size:11px;color:var(--fg2)">${esc(route.sub)}</span>
       </div>`
    : "";

  if (cardLayoutMode === "grid") {
    currentCardRig = null;
    stage.innerHTML = routeBannerHtml + `<div class="binder-grid">${allWorkers.map((item, i) => {
      const p = workerVisualProfile(item, i);
      const st = collabStateInfo(item);
      const isArc = archivedSetCache.has(item.id);
      return `
        <div class="binder-tile" data-grid-worker="${esc(item.id)}" style="border-color:${p.rim};opacity:${isArc ? "0.78" : "1"}">
          <img src="${esc(p.art)}" alt="">
          <div class="tcg-vignette"></div>
          <div class="tcg-holo" style="--holo-active:0.35"></div>
          <div style="position:relative;z-index:10;padding:8px;display:flex;justify-content:space-between;align-items:center">
            <span class="mono" style="padding:2px 8px;border-radius:999px;background:rgba(0,0,0,0.72);color:#fff;font-size:10px;font-weight:700">${esc(item.id)}</span>
            <span style="padding:2px 7px;border-radius:999px;background:rgba(0,0,0,0.72);color:#e2e8f0;font-size:9.5px">${esc(isArc ? "已归档" : st.text)}</span>
          </div>
          <div style="position:absolute;left:7px;right:7px;bottom:7px;z-index:10;padding:8px;border-radius:13px;background:rgba(8,10,18,0.9);border:1px solid rgba(255,255,255,0.12)">
            <div class="mono" style="font-size:9.5px;color:#94a3b8;overflow:hidden;text-overflow:ellipsis;white-space:nowrap">${esc(item.node === "local" ? "家里电脑" : item.node)} · ${esc(shortPath(item.cwd))}</div>
            <div style="font-size:11.5px;font-weight:700;color:#fff;margin-top:2px;display:-webkit-box;-webkit-line-clamp:2;-webkit-box-orient:vertical;overflow:hidden">${esc(cleanTaskTitle(item))}</div>
          </div>
        </div>
      `;
    }).join("")}</div>`;

    stage.querySelectorAll("[data-grid-worker]").forEach(tile => {
      tile.onclick = () => {
        const wid = tile.getAttribute("data-grid-worker");
        activeWorkerID = wid;
        cardLayoutMode = "deck";
        cardFlipped = false;
        Sound.flip();
        if (sel) {
          if (sel.multiple) {
            collabSetMulti(sel, false);
            $("collab-multi")?.setAttribute("aria-pressed", "false");
          }
          collabPickTarget(sel, wid);
        }
        updateTargetHintUI();
        renderHeroStage(allWorkersCache, true);
        syncMiniHandSelection();
      };
    });
    return;
  }

  const stInfo = collabStateInfo(w);
  const isExec = !!w.executing && w.connection_state !== "offline";
  const isLive = isExec || !!w.active_waiter || w.inflight > 0;
  const slotStr = String(w.slot || (idx + 1)).padStart(2, "0");
  const focusTags = deriveFocusTags(w, isArchived);
  const cmdStr = w.last_command || (w.last_tool ? ("调用 " + w.last_tool) : "等待下一条指令");
  const nodeStr = w.node === "local" ? "家里电脑" : (w.node || "本地");
  const dirStr = shortPath(w.cwd);

  const callSeq = Number(w.call_seq || 0);
  const inflight = Number(w.inflight || 0);
  const connText = connectionLabel(w.connection_state);
  const recText = receptionLabel(w);
  const lastSeenText = collabRelativeTime(w.last_seen_at) || "—";
  const regTimeText = w.created_at
    ? new Date(w.created_at).toLocaleTimeString("zh-CN", { hour12: false, hour: "2-digit", minute: "2-digit" })
    : "—";

  stage.innerHTML = routeBannerHtml + `
    <div id="hero-card-wrap" data-hero-wid="${esc(w.id)}" class="tcg-card-wrap" style="--card-rim:${prof.rim};--card-glow:${prof.glow}">
      <div class="tcg-floating">
        <div id="hero-flipper" class="tcg-flipper${cardFlipped ? " is-flipped" : ""}">

          <!-- FRONT FACE -->
          <div class="tcg-face tcg-front">
            <div class="tcg-art-layer">
              <img src="${esc(prof.art)}" alt="" decoding="async">
            </div>
            <div class="tcg-vignette"></div>
            <div class="tcg-holo"></div>
            <div class="tcg-glare"></div>
            <div class="tcg-swipe-zone"></div>

            <div class="tcg-top-stack">
              <div class="tcg-top-bar">
                <div class="tcg-id-chip">
                  <span style="color:${prof.accent};font-size:12px">✦</span>
                  <span class="mono">${esc(w.id)}</span>
                  <span style="color:#94a3b8;font-weight:500;font-size:11.5px">${esc(prof.model)}</span>
                </div>
                <div style="display:flex;align-items:center;gap:6px">
                  <span class="tcg-status-pill${isLive ? " live" : ""}">
                    ${isLive ? `<svg width="11" height="11" viewBox="0 0 12 12" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round"><line x1="2" y1="9" x2="2" y2="6"/><line x1="6" y1="9" x2="6" y2="3"/><line x1="10" y1="9" x2="10" y2="5"/></svg>` : ""}
                    <span>${esc(stInfo.text)}</span>
                  </span>
                  <button type="button" id="hero-flip-btn" style="width:40px;height:40px;padding:0;touch-action:manipulation;border-radius:999px;background:rgba(11,15,25,0.88);border:1px solid rgba(255,255,255,0.18);color:#fff;display:grid;place-items:center" aria-label="背面">
                    <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.1" stroke-linecap="round" stroke-linejoin="round"><polyline points="17 1 21 5 17 9"/><path d="M3 11V9a4 4 0 0 1 4-4h14"/><polyline points="7 23 3 19 7 15"/><path d="M21 13v2a4 4 0 0 1-4 4H3"/></svg>
                  </button>
                </div>
              </div>

              <div class="tcg-loc-pill">
                <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="${prof.accent}" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round" style="flex:none"><path d="M21 10c0 7-9 13-9 13s-9-6-9-13a9 9 0 0 1 18 0z"/><circle cx="12" cy="10" r="3"/></svg>
                <span style="font-weight:650;color:#f8fafc;flex:none">${esc(nodeStr)}</span>
                <span style="opacity:0.4;flex:none">·</span>
                <span class="mono" style="overflow:hidden;text-overflow:ellipsis;color:#cbd5e1">${esc(dirStr)}</span>
              </div>
            </div>

            <div class="tcg-hud-plate">
              <div class="tcg-task-title">${esc(cleanTaskTitle(w))}</div>
              <div class="tcg-focus-row">
                ${focusTags.map(t => `
                  <span class="tcg-focus-tag">
                    <i style="width:4.5px;height:4.5px;border-radius:50%;background:${prof.accent};display:inline-block"></i>
                    <span>${esc(t)}</span>
                  </span>
                `).join("")}
              </div>
              <div class="tcg-cmd-slot mono">
                <span style="color:${prof.accent};font-weight:700">&gt;</span>
                <span style="overflow:hidden;text-overflow:ellipsis">${esc(cmdStr)}</span>
                ${isExec ? `<div class="tcg-cmd-beam"><i></i></div>` : ""}
              </div>
            </div>
          </div>

          <!-- BACK FACE -->
          <div class="tcg-face tcg-back">
            <div style="display:flex;flex-direction:column;gap:10px">
              <div class="row">
                <div style="display:flex;align-items:center;gap:6px">
                  <img src="${esc(prof.icon)}" alt="" style="width:16px;height:16px">
                  <strong class="mono" style="font-size:14px">${esc(w.id)}</strong>
                  <span class="mono" style="font-size:11px;color:var(--muted)">#${esc(slotStr)} · 登记 ${esc(regTimeText)}</span>
                </div>
                <button type="button" class="quiet" id="hero-back-btn">正面</button>
              </div>

              <div style="display:grid;grid-template-columns:1fr 1fr;gap:7px">
                <div style="padding:7px 9px;border-radius:12px;background:var(--surface-2);border:1px solid var(--line)">
                  <div style="font-size:10px;color:var(--fg2)">会话状态</div>
                  <div style="font-size:12px;font-weight:700;margin-top:1px">${esc(stInfo.text)}</div>
                </div>
                <div style="padding:7px 9px;border-radius:12px;background:var(--surface-2);border:1px solid var(--line)">
                  <div style="font-size:10px;color:var(--fg2)">连接状态</div>
                  <div style="font-size:12px;font-weight:700;margin-top:1px">${esc(connText)}</div>
                </div>
                <div style="padding:7px 9px;border-radius:12px;background:var(--surface-2);border:1px solid var(--line)">
                  <div style="font-size:10px;color:var(--fg2)">接收方式</div>
                  <div style="font-size:12px;font-weight:700;margin-top:1px">${esc(recText)}</div>
                </div>
                <div style="padding:7px 9px;border-radius:12px;background:var(--surface-2);border:1px solid var(--line)">
                  <div style="font-size:10px;color:var(--fg2)">最近活跃</div>
                  <div class="mono" style="font-size:12px;font-weight:700;margin-top:1px">${esc(lastSeenText)}</div>
                </div>
                <div style="padding:7px 9px;border-radius:12px;background:var(--surface-2);border:1px solid var(--line)">
                  <div style="font-size:10px;color:var(--fg2)">累计调用 / 在途</div>
                  <div class="mono" style="font-size:12px;font-weight:700;margin-top:1px">${callSeq} / ${inflight}</div>
                </div>
                <div style="padding:7px 9px;border-radius:12px;background:var(--surface-2);border:1px solid var(--line)">
                  <div style="font-size:10px;color:var(--fg2)">待收 / 待确认</div>
                  <div class="mono" style="font-size:12px;font-weight:700;margin-top:1px">${w.queued_count || 0} / ${w.pending_ack_count || 0}</div>
                </div>
              </div>

              <div id="hero-calls" class="tcg-calls mono" data-wid="${esc(w.id)}">
                <div style="color:#94a3b8;margin-bottom:3px">${esc(nodeStr)} : ${esc(w.cwd || "~")}</div>
                <div style="color:#34d399">$ ${esc(cmdStr)}</div>
              </div>
            </div>

            <div style="display:flex;flex-wrap:wrap;gap:6px">
              ${["汇报当前进度", "先别改 main", "发测试结果"].map(phrase => `
                <button type="button" class="quiet" data-quick-fill="${esc(phrase)}" data-quick-wid="${esc(w.id)}">${esc(phrase)}</button>
              `).join("")}
            </div>
          </div>

        </div>
      </div>
    </div>
  `;

  const wrap = $("hero-card-wrap");
  const flipper = $("hero-flipper");

  const toggleFlip = () => {
    cardFlipped = !cardFlipped;
    Sound.flip();
    flipper?.classList.toggle("is-flipped", cardFlipped);
    if (cardFlipped) loadHeroCalls(w.id);
  };

  const flipBtn = $("hero-flip-btn");
  if (flipBtn) {
    flipBtn.addEventListener("click", toggleFlip);
    // 按下到点击完成期间不重绘卡片，否则点击会落在被替换掉的旧按钮上
    flipBtn.addEventListener("pointerdown", () => { isCardGestureActive = true; });
    ["pointerup", "pointercancel"].forEach(ev => flipBtn.addEventListener(ev, () => {
      setTimeout(() => { isCardGestureActive = false; flushDeferredCollabRender(); }, 350);
    }));
  }
  if (cardFlipped) loadHeroCalls(w.id);
  $("hero-back-btn")?.addEventListener("click", toggleFlip);

  stage.querySelectorAll("[data-quick-fill]").forEach(btn => {
    btn.onclick = () => {
      const targetWid = btn.getAttribute("data-quick-wid");
      if (sel && targetWid) {
        if (sel.multiple) {
          collabSetMulti(sel, false);
          $("collab-multi")?.setAttribute("aria-pressed", "false");
        }
        collabPickTarget(sel, targetWid);
        activeWorkerID = targetWid;
        stage.querySelector(".stage-route-banner")?.remove();
        lastHeroSig = "";
        updateTargetHintUI();
        syncMiniHandSelection();
      }
      const inp = $("collab-input");
      if (inp) {
        inp.value = btn.getAttribute("data-quick-fill");
        Sound.riffle(1.15);
        inp.focus();
      }
    };
  });

  attachSpringCard(wrap, step => {
    const swipePool = primaryWorkersCache.length ? primaryWorkersCache : allWorkersCache;
    if (swipePool.length <= 1) return;
    const cur = Math.max(0, swipePool.findIndex(x => x.id === activeWorkerID));
    const next = (cur + step + swipePool.length) % swipePool.length;
    selectSingleWorkerAndHero(swipePool[next].id, step);
  });
}

// 背面调用列表：可折叠，标题为任务（无则命令），展开看节点、目录、命令与返回预览
const heroCalls = { wid: "", calls: null, at: 0, flight: false, open: new Set() };

function heroCallTitle(c) {
  return c.task || c.command || (c.capability ? c.capability + (c.operation ? "/" + c.operation : "") : c.tool);
}

function renderHeroCalls() {
  const box = $("hero-calls");
  if (!box || box.dataset.wid !== heroCalls.wid || !heroCalls.calls || !heroCalls.calls.length) return;
  const fmtDur = ms => ms < 1000 ? Math.max(0, ms) + " ms" : (ms / 1000).toFixed(1) + " 秒";
  const kv = (k, v) => v ? `<div class="tcg-call-kv"><b>${k}</b><span>${esc(v)}</span></div>` : "";
  const html = heroCalls.calls.map(c => {
    const bad = (c.exit_code != null && c.exit_code !== 0) || (c.err_class && c.err_class !== "ok");
    const code = c.exit_code != null ? "Exit " + c.exit_code : (c.ended ? "已返回" : "进行中");
    const dur = c.ended ? fmtDur(c.ended - c.started) : "…";
    const at = new Date(c.started).toLocaleTimeString("zh-CN", { hour12: false, hour: "2-digit", minute: "2-digit", second: "2-digit" });
    const out = c.response ? `<pre class="tcg-call-out">${esc(c.response)}${c.response_truncated ? "\n…（已截断）" : ""}</pre>` : "";
    return `<details class="tcg-call" data-cid="${c.id}"${heroCalls.open.has(c.id) ? " open" : ""}><summary><span class="tcg-call-title">${esc(heroCallTitle(c))}</span><span class="tcg-call-meta${bad ? " bad" : ""}">${esc(code)} · ${esc(dur)}</span></summary><div class="tcg-call-body">${kv("时间", at)}${kv("任务", c.task)}${kv("节点", c.node)}${kv("目录", c.cwd)}${kv("命令", c.command)}${out}</div></details>`;
  }).join("");
  const top = box.scrollTop;
  box.innerHTML = html;
  box.scrollTop = top;
  box.querySelectorAll("details").forEach(d => d.addEventListener("toggle", () => {
    const id = Number(d.dataset.cid);
    if (d.open) heroCalls.open.add(id); else heroCalls.open.delete(id);
  }));
}

async function loadHeroCalls(wid) {
  if (heroCalls.wid !== wid) {
    heroCalls.wid = wid;
    heroCalls.calls = null;
    heroCalls.open = new Set();
  } else {
    renderHeroCalls();
  }
  const now = Date.now();
  if (heroCalls.flight || now - heroCalls.at < 2000) return;
  heroCalls.flight = true;
  heroCalls.at = now;
  try {
    const r = await mapi("/worker-calls?id=" + encodeURIComponent(wid) + "&limit=20");
    if (heroCalls.wid !== wid) return;
    heroCalls.calls = r.calls || [];
    renderHeroCalls();
  } catch {} finally {
    heroCalls.flight = false;
  }
}

// Silky iOS-grade spring glide when switching cards
function selectSingleWorkerAndHero(workerId, slideDir = 1) {
  const sel = $("collab-target");
  activeWorkerID = workerId;
  cardFlipped = false;
  Sound.riffle(1.08);
  if (sel && !sel.multiple) {
    collabPickTarget(sel, workerId);
  }
  updateTargetHintUI();
  renderHeroStage(allWorkersCache, true);
  syncMiniHandSelection();

  const wrap = $("hero-card-wrap");
  if (wrap && !prefersReducedMotion()) {
    wrap.style.transition = "none";
    wrap.style.opacity = "0.45";
    wrap.style.transform = `translate3d(${slideDir * 64}px, 3px, 0) rotateZ(${slideDir * 2.8}deg) scale(0.955)`;
    requestAnimationFrame(() => {
      wrap.style.transition = "transform 0.32s cubic-bezier(0.16, 1, 0.3, 1), opacity 0.22s ease-out";
      wrap.style.opacity = "1";
      wrap.style.transform = "translate3d(0, 0, 0) rotateZ(0deg) scale(1)";
      setTimeout(() => { if (wrap) wrap.style.transition = ""; }, 340);
    });
  }
}

function syncMiniHandSelection() {
  const wBox = $("collab-workers");
  const sel = $("collab-target");
  if (!wBox || !sel) return;
  const chosen = collabSelectedTargets(sel);
  const primaryCards = [...wBox.querySelectorAll(":scope > .worker-pill")];
  const mid = (primaryCards.length - 1) / 2;
  const fan = prefersReducedMotion() ? 0 : tunerParams.handFanAngle;

  primaryCards.forEach((btn, i) => {
    const wid = btn.dataset.wid;
    const isHero = wid === activeWorkerID;
    const isTarget = chosen.includes(wid);
    btn.classList.toggle("active", isTarget);
    btn.classList.toggle("focused-card", isHero);
    const off = i - mid;
    const rot = isHero ? 0 : off * fan;
    const lift = isHero ? -7 : Math.abs(off) * (fan * 0.45);
    const scale = isHero ? 1.09 : 0.96;
    btn.style.transform = `translateY(${lift.toFixed(1)}px) rotate(${rot.toFixed(1)}deg) scale(${scale})`;
  });

  wBox.querySelectorAll(".archived-drawer .worker-pill").forEach(btn => {
    const wid = btn.dataset.wid;
    btn.classList.toggle("active", chosen.includes(wid));
    btn.classList.toggle("focused-card", wid === activeWorkerID);
  });
}

function upsertMiniCard(existingBtn, w, i) {
  const prof = workerVisualProfile(w, i);
  const btn = existingBtn || document.createElement("button");
  if (!existingBtn) {
    btn.type = "button";
    btn.className = "worker-pill";
    btn.innerHTML = `<img class="mini-art" alt="" decoding="async"><div class="worker-pill-foot"><span class="mono data-slot"></span><span class="data-dot"></span></div><span class="sr-worker-meta"><span class="data-title"></span><span class="data-badge"></span></span>`;
  }
  btn.dataset.wid = w.id;
  btn.style.opacity = (w.state === "offline" || w.lifecycle === "disconnected") ? "0.68" : "1";

  const img = btn.querySelector("img.mini-art");
  if (img && img.getAttribute("src") !== prof.art) img.setAttribute("src", prof.art);

  const slotEl = btn.querySelector(".data-slot");
  const slotNum = String(w.slot || (i + 1)).padStart(2, "0");
  const slotTxt = "#" + slotNum;
  if (slotEl && slotEl.textContent !== slotTxt) slotEl.textContent = slotTxt;

  const dot = btn.querySelector(".data-dot");
  if (dot) {
    dot.style.width = "6px";
    dot.style.height = "6px";
    dot.style.borderRadius = "50%";
    dot.style.background = ((w.executing || w.active_waiter || w.inflight > 0) && w.connection_state !== "offline")
      ? "#10b981"
      : ((w.queued_count || w.pending_ack_count) ? "#fbbf24" : "#64748b");
  }

  const titleEl = btn.querySelector(".data-title");
  const tStr = (w.display_title || w.id) + " ";
  if (titleEl && titleEl.textContent !== tStr) titleEl.textContent = tStr;

  const badgeEl = btn.querySelector(".data-badge");
  if (badgeEl) bindCollabBadge(badgeEl, w);

  btn.onclick = () => {
    const sel = $("collab-target");
    const prevHero = activeWorkerID;
    const slideDir = w.id !== prevHero ? 1 : 0;
    activeWorkerID = w.id;
    cardFlipped = false;
    Sound.riffle(1.1);
    if (sel) collabPickTarget(sel, w.id);
    // When picking an archived card in single-select mode, automatically fold the popover!
    const parentFold = btn.closest("details.archived-drawer");
    if (parentFold && (!sel || !sel.multiple)) {
      parentFold.open = false;
    }
    updateTargetHintUI();
    renderHeroStage(allWorkersCache, true);
    syncMiniHandSelection();
    if (slideDir && !prefersReducedMotion()) {
      const wrap = $("hero-card-wrap");
      if (wrap) {
        wrap.style.transition = "none";
        wrap.style.transform = "translate3d(0, 10px, 0) scale(0.97)";
        requestAnimationFrame(() => {
          wrap.style.transition = "transform 0.28s cubic-bezier(0.16, 1, 0.3, 1)";
          wrap.style.transform = "translate3d(0, 0, 0) scale(1)";
          setTimeout(() => { if (wrap) wrap.style.transition = ""; }, 300);
        });
      }
    }
  };
  return btn;
}

function reconcileContainerByKey(parent, items, keyAttr, buildOrUpdateFn, beforeNode = null) {
  const existing = new Map();
  for (const ch of [...parent.children]) {
    const k = ch.getAttribute?.(keyAttr);
    if (k) existing.set(k, ch);
  }
  const seen = new Set();
  items.forEach((item, idx) => {
    const k = String(item.id);
    seen.add(k);
    const prev = existing.get(k);
    const el = buildOrUpdateFn(prev, item, idx);
    el.setAttribute(keyAttr, k);
    const refNode = parent.children[idx];
    if (el !== refNode) {
      parent.insertBefore(el, refNode && refNode !== beforeNode ? refNode : beforeNode);
    }
  });
  for (const [k, node] of existing) {
    if (!seen.has(k)) node.remove();
  }
}

function formatIslandSummary(primaryWorkers, allWorkers) {
  if (!allWorkers.length) return "0 在线";
  const onlineCount = primaryWorkers.length;
  const pendingWorkers = allWorkers.filter(w => w.queued_count || w.pending_ack_count).length;
  const totalPending = pendingWorkers + currentAsksCount;
  return totalPending > 0 ? `${onlineCount} 在线  ·  ${totalPending} 待处理` : `${onlineCount} 在线`;
}

function renderCollab(workers, messages) {
  if (isCardGestureActive) {
    deferredCollabRender = { workers, messages };
    return;
  }

  const badge = $("collab-badge"), wBox = $("collab-workers"), sel = $("collab-target"), recBox = $("collab-recent");
  if (!badge || !wBox || !sel) return;

  const { primary: primaryWorkers, archived: archivedWorkers } = collabPartitionWorkers(workers);
  primaryWorkersCache = primaryWorkers;
  archivedSetCache = new Set(archivedWorkers.map(w => w.id));
  allWorkersCache = [...primaryWorkers, ...archivedWorkers];

  rebuildPortraitMap(primaryWorkers, archivedWorkers);
  badge.textContent = formatIslandSummary(primaryWorkers, allWorkersCache);

  const pendingCardBadges = currentAsksCount + allWorkersCache.filter(w => w.queued_count || w.pending_ack_count).length;
  setTabBadge("tab-badge-cards", pendingCardBadges);

  const prevTargets = collabSelectedTargets(sel).filter(id => sel.dataset.initialized || id !== "*");
  const initialTargets = !sel.dataset.initialized;
  if (document.activeElement !== sel) {
    const nextSig = allWorkersCache.map(w => `${w.id}:${w.display_title || w.id}:${w.state}`).join("|");
    if (sel.dataset.optSig !== nextSig) {
      const wasMulti = sel.multiple;
      sel.replaceChildren();
      for (const w of allWorkersCache) {
        const opt = document.createElement("option");
        opt.value = w.id;
        opt.textContent = (w.display_title || w.id) + (w.state === "offline" ? " (离线)" : "");
        sel.append(opt);
      }
      const allOpt = document.createElement("option");
      allOpt.value = "*";
      allOpt.textContent = "全部会话（广播）";
      sel.append(allOpt);
      if (wasMulti) collabSetMulti(sel, true);
      collabRestoreTargets(sel, prevTargets, initialTargets);
      sel.dataset.optSig = nextSig;
    }
    if (allWorkersCache.length) sel.dataset.initialized = "true";
  }

  $("collab-multi").onclick = () => {
    collabSetMulti(sel, !sel.multiple);
    $("collab-multi").setAttribute("aria-pressed", String(sel.multiple));
    Sound.riffle(1.1);
    updateTargetHintUI();
    renderHeroStage(allWorkersCache, true);
    syncMiniHandSelection();
  };

  sel.onchange = () => {
    const picked = collabSelectedTargets(sel);
    if (!sel.multiple && picked.length === 1 && picked[0] !== "*") {
      activeWorkerID = picked[0];
      cardFlipped = false;
    }
    updateTargetHintUI();
    renderHeroStage(allWorkersCache, true);
    syncMiniHandSelection();
  };

  let fold = wBox.querySelector(":scope > details.archived-drawer");
  reconcileContainerByKey(wBox, primaryWorkers, "data-wid", upsertMiniCard, fold);

  if (archivedWorkers.length) {
    if (!fold) {
      fold = document.createElement("details");
      fold.className = "archived-drawer";
      const foldSum = document.createElement("summary");
      const popBox = document.createElement("div");
      popBox.className = "archived-popover-box";
      const popHead = document.createElement("div");
      popHead.className = "row";
      const popTitle = document.createElement("span");
      popTitle.style.fontSize = "12px";
      popTitle.style.fontWeight = "700";
      popTitle.style.color = "var(--fg2)";
      popTitle.textContent = "已归档会话 · 点空白处收起";
      const closeBtn = document.createElement("button");
      closeBtn.type = "button";
      closeBtn.className = "quiet";
      closeBtn.textContent = "收起";
      closeBtn.onclick = e => {
        e.stopPropagation();
        fold.open = false;
        Sound.riffle(0.92);
      };
      popHead.append(popTitle, closeBtn);
      const arcWrap = document.createElement("div");
      arcWrap.className = "worker-pills-archived";
      popBox.append(popHead, arcWrap);
      fold.append(foldSum, popBox);
      wBox.append(fold);
    }
    const foldSum = fold.querySelector(":scope > summary");
    const sumTxt = "归档 · " + archivedWorkers.length;
    if (foldSum && foldSum.textContent !== sumTxt) foldSum.textContent = sumTxt;
    const arcWrap = fold.querySelector(".worker-pills-archived");
    reconcileContainerByKey(arcWrap, archivedWorkers, "data-wid", upsertMiniCard, null);
  } else if (fold) {
    fold.remove();
  }

  updateTargetHintUI();
  renderHeroStage(allWorkersCache, false);
  syncMiniHandSelection();

  if (recBox) {
    const msgList = messages || [];
    reconcileContainerByKey(recBox, msgList, "data-mid", (existingRow, m) => {
      const row = existingRow || document.createElement("div");
      const stObj = collabMsgStateInfo(m);
      const msgSig = `${m.id}|${m.state}|${m.ack_required}|${m.transport_seen}|${m.replied_by_id || ""}|${m.body}`;
      if (row.dataset.msgSig === msgSig) return row;
      row.dataset.msgSig = msgSig;
      row.className = "collab-recent-item";
      row.replaceChildren();

      const head = document.createElement("div");
      head.className = "collab-recent-head";
      const route = document.createElement("strong");
      const toLabel = m.to_actor === "owner" ? "我" : (m.to_worker || (m.to_actor === "*" ? "全部" : m.to_actor));
      const fromLabel = m.from_kind === "owner" ? "我" : (m.from_worker || m.from_actor);
      const timeStr = m.created_at ? new Date(m.created_at).toLocaleTimeString("zh-CN", { hour12: false }) : "";
      const mAv = (label, isOwn, isAll) => {
        const s = document.createElement("span");
        s.className = "collab-recent-avatar" + (isOwn ? " owner" : "");
        s.textContent = isOwn ? "主" : (isAll ? "全" : (Array.from(String(label || "A").trim())[0]?.toUpperCase() || "?"));
        return s;
      };
      route.className = "collab-recent-route";
      route.append(
        mAv(fromLabel, m.from_kind === "owner", false),
        document.createTextNode(fromLabel + " → "),
        mAv(toLabel, m.to_actor === "owner", m.to_actor === "*"),
        document.createTextNode(toLabel + (timeStr ? (" · " + timeStr) : "") + (m.reply_to_id ? (" · ↩ " + m.reply_to_id) : ""))
      );

      const st = document.createElement("span");
      st.style.flex = "none";
      st.className = "collab-mail-state";
      st.dataset.statusTone = stObj.tone;
      st.textContent = stObj.text;
      st.title = stObj.tip;
      head.append(route, st);

      const bodyEl = document.createElement("div");
      const longMsg = String(m.body || "").length > 160;
      const isExp = expandedMsgIDs.has(m.id);
      bodyEl.className = "collab-recent-body" + (longMsg && !isExp ? " clamped" : "");
      bodyEl.textContent = m.body;
      row.append(head, bodyEl);

      if (longMsg) {
        const tog = document.createElement("button");
        tog.type = "button";
        tog.className = "quiet";
        tog.style.alignSelf = "flex-start";
        tog.style.padding = "2px 8px";
        tog.style.fontSize = "11px";
        tog.textContent = isExp ? "收起" : "展开全文";
        tog.onclick = () => {
          if (expandedMsgIDs.has(m.id)) expandedMsgIDs.delete(m.id);
          else expandedMsgIDs.add(m.id);
          bodyEl.classList.toggle("clamped", !expandedMsgIDs.has(m.id));
          tog.textContent = expandedMsgIDs.has(m.id) ? "收起" : "展开全文";
          Sound.riffle(0.95);
        };
        row.append(tog);
      }
      return row;
    }, null);
  }
}

/* =========================================================================
   7. INSTANT FRAME-0 HYDRATION, DEVICE PROFILE & STATUS POLLING
   ========================================================================= */
let knownNoticeSeq = null;
const shownNoticeIDs = new Set();
let noticeWatchRunning = false;

if ($("live-notice-close")) {
  $("live-notice-close").onclick = () => { $("live-notice-banner").hidden = true; };
}

async function deliverLiveNotice(n) {
  if (!n || !n.id) return;
  if (typeof n.seq === "number" && (knownNoticeSeq === null || n.seq > knownNoticeSeq)) {
    knownNoticeSeq = n.seq;
  }
  if (shownNoticeIDs.has(n.id)) return;
  shownNoticeIDs.add(n.id);

  if ($("live-notice-banner")) {
    $("live-notice-title").textContent = n.title || "收到新提醒";
    $("live-notice-body").textContent = n.body || "";
    $("live-notice-banner").hidden = false;
  }
  Sound.confirm();

  try {
    if (!pushSubscribed && "Notification" in window && Notification.permission === "granted") {
      if ("serviceWorker" in navigator) {
        const reg = await navigator.serviceWorker.getRegistration("./");
        if (reg && reg.showNotification) {
          await reg.showNotification(n.title || "Magterm 提醒", {
            body: n.body || "",
            icon: "./icon-192.png",
            badge: "./icon-192.png",
            tag: n.id,
            renotify: true
          });
          if (n.kind === "human_ask") refreshStatus();
          return;
        }
      }
      new Notification(n.title || "Magterm 提醒", { body: n.body || "", icon: "./icon-192.png", tag: n.id });
    }
  } catch {}
  if (n.kind === "human_ask") refreshStatus();
}

async function startNoticeWatcher() {
  if (noticeWatchRunning || !authenticated) return;
  const epoch = sessionEpoch;
  noticeWatchRunning = true;
  while (authenticated && epoch === sessionEpoch) {
    try {
      const seq = knownNoticeSeq ?? 0;
      const r = await mapi("/notice-wait?seq=" + encodeURIComponent(String(seq)));
      if (r && typeof r.seq === "number" && r.seq > (knownNoticeSeq ?? 0) && r.notice) {
        await deliverLiveNotice(r.notice);
      } else if (r && typeof r.seq === "number" && knownNoticeSeq === null) {
        knownNoticeSeq = r.seq;
      }
    } catch (e) {
      if (e && (e.status === 401 || e.status === 403)) break;
      await new Promise(res => setTimeout(res, 2500));
    }
  }
  noticeWatchRunning = false;
  if (authenticated && epoch !== sessionEpoch) startNoticeWatcher();
}

function clientPlatformHint() {
  const p = navigator.userAgentData?.platform || "";
  const mob = navigator.userAgentData?.mobile ? "Mobile" : "";
  return [p, mob].filter(Boolean).join(" ");
}

let profileDevice = "";
async function reportDeviceProfile(device) {
  if (!device?.id || profileDevice === device.id) return;
  const id = device.id;
  const profileEpoch = sessionEpoch;
  profileDevice = id;
  try {
    const ua = navigator.userAgent || "";
    const hints = navigator.userAgentData;
    let model = "";
    let platform = isIOS() ? (/iPad/.test(ua) || (navigator.platform === "MacIntel" && navigator.maxTouchPoints > 1) ? "iPadOS" : "iOS") : (hints?.platform || (/Android/i.test(ua) ? "Android" : ""));
    if (hints?.getHighEntropyValues) {
      try {
        const detail = await hints.getHighEntropyValues(["model"]);
        model = detail.model || "";
      } catch {}
    }
    if (!model && /Android/i.test(ua)) {
      const m = ua.match(/Android[^;)]*;\s*([^;)]+?)(?:\s+Build\/[^;)]*)?[;)]/i);
      const candidate = m?.[1]?.trim() || "";
      if (candidate && candidate !== "K" && !/^(?:[a-z]{2}[-_][a-z]{2}|wv|mobile|linux)$/i.test(candidate)) model = candidate;
    }
    if (profileDevice !== id || !authenticated || sessionEpoch !== profileEpoch) return;
    if (model || platform) await mapi("/device-profile", "POST", {model, platform});
  } catch {}
}

let gateState = {};
let lastFullStatusAt = 0;
let statusReqSeq = 0;
let latestAppliedStatusSeq = 0;
let latestNodesSeq = 0;
let backgroundScheduled = false;
let fullStatusInFlight = false;

function hydrateInstantFrameZero() {
  // Render only a generic skeleton before current authorization is confirmed.
  $("pair-view").hidden = true;
  $("app-view").hidden = false;
  setMobileReady(false);
  $("conn-dot").className = "dot warn";
  $("conn-text").textContent = "正在连接…";
  $("conn-latency").textContent = "同步…";
  $("hero-card-stage").replaceChildren();
  renderHeroSkeleton();
  const snap = loadCardSnapshot();
  if (snap.length) { try { renderCollab(snap, []); } catch {} }
}

function scheduleMobileBackground(device) {
  if (backgroundScheduled) return;
  backgroundScheduled = true;
  const epoch = sessionEpoch;
  setTimeout(() => {
    if (!authenticated || sessionEpoch !== epoch) return;
    refreshStatus(true);
  }, 1000);
  setTimeout(() => {
    if (!authenticated || sessionEpoch !== epoch) return;
    startNoticeWatcher();
    reportDeviceProfile(device);
    registerAppShellWorker();
  }, 1500);
}

async function refreshStatus(forceFull = false) {
  const reqSeq = ++statusReqSeq;
  const epoch = sessionEpoch;
  const needFull = !fullStatusInFlight && (forceFull === true || (forceFull !== "lite" && Date.now() - lastFullStatusAt >= 30000));
  if (needFull) fullStatusInFlight = true;
  try {
    const st = await mapi(needFull ? "/status" : "/status?lite=1&nodes=0");

    if (epoch !== sessionEpoch) return;
    if (reqSeq < latestAppliedStatusSeq) {
      if (needFull && Array.isArray(st.nodes) && reqSeq > latestNodesSeq) {
        latestNodesSeq = reqSeq;
        lastFullStatusAt = Date.now();
        renderNodes(st.nodes);
      }
      return;
    }
    latestAppliedStatusSeq = reqSeq;
    if (needFull) {
      lastFullStatusAt = Date.now();
      latestNodesSeq = reqSeq;
    }

    $("pair-view").hidden = true;
    $("app-view").hidden = false;
    $("conn-dot").className = "dot on";
    if (!$("conn-text").textContent || $("conn-text").textContent === "正在连接…" || $("conn-text").textContent === "电脑暂未在线") {
      $("conn-text").textContent = "家里电脑";
    }
    if ($("conn-latency").textContent === "同步…") {
      $("conn-latency").textContent = "";
    }
    pushPublicKey = st.push_public_key || "";
    gateState = st.gate || {};
    if (st.device?.boot_ticket) updateManifestBoot(st.device.boot_ticket);
    if (typeof st.notice_seq === "number") {
      if (knownNoticeSeq === null) knownNoticeSeq = st.notice_seq;
      else if (st.notice_seq > knownNoticeSeq && st.latest_notice) deliverLiveNotice(st.latest_notice);
    }
    authenticated = true;
    setMobileReady(true);
    renderPushSection(st.device || {});
    renderAsks(st.asks || []);
    renderCollab(st.workers || [], st.collab_messages || []);
    saveCardSnapshot(st.workers || []);
    ownerInboxPanel.setCounts(st.owner_inbox_counts);
    ownerInboxPanel.refreshIfOpen();

    const msgUnread = (Number(st.owner_inbox_counts?.owner_unacked) || 0) + (Number(st.owner_inbox_counts?.owner_awaiting_reply) || 0);
    setTabBadge("tab-badge-messages", msgUnread);

    renderGate(gateState, st.active_tasks);
    if (Array.isArray(st.nodes)) {
      renderNodes(st.nodes);
    }
    if (typeof st.open_issues === "number") setTabBadge("tab-badge-issues", st.open_issues);
    scheduleMobileBackground(st.device);
  } catch (e) {
    if (epoch !== sessionEpoch || reqSeq < latestAppliedStatusSeq) return;
    if (e.status === 401) {
      saveToken("");
      showPairView("设备尚未绑定或已被解绑，请重新扫码或输入 6 位配对码。");
    } else {
      $("conn-dot").className = "dot bad";
      $("conn-text").textContent = "电脑暂未在线";
      $("conn-latency").textContent = "";
      document.querySelectorAll("#hero-card-stage .tcg-task-title").forEach(el => {
        if (el.textContent === SYNC_PENDING_TEXT) el.textContent = el.closest("#hero-card-placeholder") ? "电脑暂未在线" : "电脑暂未在线，显示上次状态";
      });
    }
  } finally {
    if (needFull && epoch === sessionEpoch) fullStatusInFlight = false;
  }
}

$("pair-form").onsubmit = async e => {
  e.preventDefault();
  const btn = $("pair-submit");
  btn.disabled = true;
  try {
    const r = await mapi("/pair", "POST", {
      code: $("pin-code").value.trim(),
      label: $("dev-label").value.trim(),
      platform: clientPlatformHint()
    });
    saveToken(r.token);
    if (r.boot_ticket) updateManifestBoot(r.boot_ticket);
    $("pin-code").value = "";
    Sound.confirm();
    toast("连接成功");
    await refreshStatus("lite");
  } catch (err) {
    showPairView(err.message);
  } finally {
    btn.disabled = false;
  }
};

const openCtrlSheet = () => { $("ctrl-sheet-mask").hidden = false; Sound.riffle(0.95); };
const closeCtrlSheet = () => { $("ctrl-sheet-mask").hidden = true; };
$("gate-pill-btn").onclick = openCtrlSheet;
$("conn-pill-btn").onclick = openCtrlSheet;
$("ctrl-sheet-close").onclick = closeCtrlSheet;
$("ctrl-sheet-mask").onclick = e => { if (e.target === $("ctrl-sheet-mask")) closeCtrlSheet(); };

$("gate-pause-btn").onclick = async () => {
  const op = gateState.stopped ? "allow" : (gateState.paused ? "resume" : "pause");
  try {
    gateState = await mapi("/gate", "POST", { op });
    Sound.confirm();
    toast(op === "pause" ? "已暂停新操作" : "已恢复操作");
    await refreshStatus();
  } catch (e) { toast(e.message); }
};

$("gate-stop-btn").onclick = async () => {
  if (!await confirmDialog("确定立即停止所有正在运行的任务并锁定吗？")) return;
  try {
    gateState = await mapi("/gate", "POST", { op: "stop" });
    toast("已停止所有任务");
    closeCtrlSheet();
    await refreshStatus();
  } catch (e) { toast(e.message); }
};

$("push-enable-btn").onclick = async () => {
  const btn = $("push-enable-btn");
  btn.disabled = true;
  try {
    if (!("serviceWorker" in navigator) || !("PushManager" in window)) {
      throw new Error("请先将网页添加到主屏幕后再开启推送");
    }
    const perm = await Notification.requestPermission();
    if (perm !== "granted") throw new Error("请在系统弹窗中允许通知权限");
    const reg = await navigator.serviceWorker.register("./sw.js", { scope: "./" });
    await navigator.serviceWorker.ready;
    const sub = await reg.pushManager.subscribe({
      userVisibleOnly: true,
      applicationServerKey: urlBase64ToUint8Array(pushPublicKey)
    });
    const j = sub.toJSON();
    await mapi("/push/subscribe", "POST", { endpoint: j.endpoint, keys: j.keys });
    Sound.confirm();
    toast("已开启锁屏通知");
    await refreshStatus();
  } catch (e) {
    toast(e.message);
  } finally {
    btn.disabled = false;
  }
};

$("push-test-btn").onclick = async () => {
  try {
    if ("Notification" in window && Notification.permission === "default") {
      try { await Notification.requestPermission(); } catch {}
    }
    if ("serviceWorker" in navigator) {
      try { await navigator.serviceWorker.register("./sw.js", { scope: "./" }); } catch {}
    }
    const r = await mapi("/push/test", "POST");
    if (r?.notice) await deliverLiveNotice(r.notice);
    toast(r.push_accepted > 0 ? "测试推送已发出，请锁屏查看" : "已触发网页内提醒");
  } catch (e) { toast(e.message); }
};

$("layout-btn").onclick = () => {
  if (activeMobileTab !== "cards") switchMobileTab("cards");
  cardLayoutMode = cardLayoutMode === "deck" ? "grid" : "deck";
  Sound.flip();
  renderHeroStage(allWorkersCache, true);
};

$("sound-btn").onclick = () => {
  Sound.on = !Sound.on;
  $("sound-btn").style.opacity = Sound.on ? "1" : "0.45";
  if (Sound.on) Sound.riffle(1.2);
  toast(Sound.on ? "触感音效已开启" : "已静音");
};

$("theme-btn")?.addEventListener("click", () => {
  currentTheme = currentTheme === "dark" ? "light" : "dark";
  document.documentElement.dataset.theme = currentTheme;
  try { localStorage.setItem(THEME_KEY, currentTheme); } catch {}
  applyThemeIcon();
  Sound.riffle(1.08);
});

$("refresh-btn").onclick = () => {
  Sound.riffle(1.1);
  refreshStatus(true).then(() => toast("已刷新"));
};

function initTunerSheet() {
  const specs = [
    { k: "stiffness", label: "弹簧刚度", min: 120, max: 520, step: 10, fmt: v => v },
    { k: "damping", label: "阻尼系数", min: 10, max: 42, step: 1, fmt: v => v },
    { k: "maxTilt", label: "最大倾角", min: 4, max: 22, step: 1, fmt: v => v + "°" },
    { k: "holoIntensity", label: "闪膜强度", min: 0, max: 1, step: 0.04, fmt: v => Math.round(v * 100) + "%" },
    { k: "parallaxDepth", label: "视差深度", min: 0, max: 32, step: 1, fmt: v => v + "px" },
    { k: "handFanAngle", label: "手牌扇形角", min: 0, max: 9, step: 0.4, fmt: v => Number(v).toFixed(1) + "°" },
    { k: "hudOpacity", label: "面板不透明度", min: 0.5, max: 0.96, step: 0.02, fmt: v => Math.round(v * 100) + "%" }
  ];

  const box = $("tuner-sliders");
  const syncUI = () => {
    for (const s of specs) {
      const inp = box.querySelector(`[data-tk="${s.k}"]`);
      const val = box.querySelector(`[data-tv="${s.k}"]`);
      if (inp) inp.value = String(tunerParams[s.k]);
      if (val) val.textContent = String(s.fmt(tunerParams[s.k]));
    }
    applyTunerVars();
    syncMiniHandSelection();
  };

  box.innerHTML = specs.map(s => `
    <div class="tuner-row">
      <div class="row" style="font-size:11.5px">
        <span style="color:var(--fg2)">${s.label}</span>
        <strong class="mono" data-tv="${s.k}">${s.fmt(tunerParams[s.k])}</strong>
      </div>
      <input type="range" data-tk="${s.k}" min="${s.min}" max="${s.max}" step="${s.step}" value="${tunerParams[s.k]}">
    </div>
  `).join("");

  box.querySelectorAll("[data-tk]").forEach(inp => {
    inp.oninput = () => {
      const k = inp.getAttribute("data-tk");
      tunerParams[k] = Number(inp.value);
      syncUI();
      Sound.riffle(1.02);
    };
  });

  document.querySelectorAll("[data-preset]").forEach(btn => {
    btn.onclick = () => {
      const p = TUNER_PRESETS[btn.getAttribute("data-preset")];
      if (!p) return;
      Object.assign(tunerParams, p);
      syncUI();
      Sound.confirm();
    };
  });

  $("tuner-reset-btn").onclick = () => {
    Object.assign(tunerParams, TUNER_DEFAULTS);
    syncUI();
    Sound.riffle(0.95);
  };

  $("tuner-copy-btn").onclick = async () => {
    const text = JSON.stringify(tunerParams, null, 2);
    try { await navigator.clipboard.writeText(text); } catch {}
    toast("参数已复制");
  };

  $("tuner-btn").onclick = () => {
    if (activeMobileTab !== "cards") switchMobileTab("cards");
    const open = $("tuner-sheet-mask").hidden;
    $("tuner-sheet-mask").hidden = !open;
    document.body.classList.toggle("tuner-open", open);
    Sound.riffle(1.05);
  };
  $("tuner-close-btn").onclick = () => {
    $("tuner-sheet-mask").hidden = true;
    document.body.classList.remove("tuner-open");
  };
}
initTunerSheet();

if ($("collab-form")) {
  $("collab-form").onsubmit = async e => {
    e.preventDefault();
    const inp = $("collab-input"), btn = $("collab-submit"), sel = $("collab-target");
    const body = inp.value;
    if (!body.trim()) return;

    let recipientPayload;
    try {
      recipientPayload = collabRecipientPayload(sel);
    } catch (err) {
      toast(err.message);
      return;
    }

    const snapTargets = recipientPayload.to === "*"
      ? ["*"]
      : (recipientPayload.to_workers ? [...recipientPayload.to_workers] : (recipientPayload.to ? [recipientPayload.to] : []));

    collabSendInFlight = true;
    btn.disabled = true;
    const bRect = btn.getBoundingClientRect();

    const resolveLiveDest = () => {
      if (activeMobileTab === "cards" && snapTargets.length === 1 && snapTargets[0] !== "*") {
        const tid = snapTargets[0];
        const hw = $("hero-card-wrap");
        if (hw && hw.getAttribute("data-hero-wid") === tid && cardLayoutMode === "deck") {
          return hw;
        }
        const pill = document.querySelector(`.worker-pill[data-wid="${CSS.escape(tid)}"]`);
        if (pill && pill.getBoundingClientRect().width > 0) return pill;
      }
      return $("target-chip-btn") || $("collab-badge");
    };

    try {
      Sound.launch();
      emitSparks(bRect.left + bRect.width / 2, bRect.top + bRect.height / 2, "#10b981", 12);
      const r = await mapi("/collab/send", "POST", { ...recipientPayload, kind: "steer", body });
      inp.value = "";

      const recs = Array.isArray(r?.recipients) && r.recipients.length
        ? r.recipients
        : [{ delivery_state: r?.delivery_state || "queued" }];
      const isLiveDelivered = recs.some(rc => rc.delivery_state === "woke_waiter");

      // A successful send receipt is authoritative; do not wait for another WAN round trip.
      void refreshStatus("lite");

      const destEl = resolveLiveDest();
      if (destEl) {
        const dRect = destEl.getBoundingClientRect();
        if (dRect.width > 0 && dRect.height > 0) {
          const boltColor = isLiveDelivered ? "#10b981" : "#f59e0b";
          emitBolt(
            bRect.left + bRect.width / 2,
            bRect.top + bRect.height / 2,
            dRect.left + dRect.width / 2,
            dRect.top + dRect.height * 0.5,
            boltColor,
            (hx, hy) => {
              const liveTarget = resolveLiveDest();
              if (!liveTarget) return;
              if (isLiveDelivered) {
                Sound.confirm();
                emitSparks(hx, hy, "#38bdf8", 22);
                liveTarget.classList.remove("card-hit-bounce");
                void liveTarget.offsetWidth;
                liveTarget.classList.add("card-hit-bounce");
              } else {
                Sound.riffle(1.18);
                emitSparks(hx, hy, "#f59e0b", 10);
                liveTarget.classList.remove("card-queued-pulse");
                void liveTarget.offsetWidth;
                liveTarget.classList.add("card-queued-pulse");
              }
            }
          );
        }
      }

      toast(collabSendResultNotice(r));
    } catch (err) {
      toast(err.message);
    } finally {
      collabSendInFlight = false;
      updateTargetHintUI();
    }
  };
}

// Register App-Shell Service Worker immediately on load for instant offline/5G launches
let shellWorkerRegistered = false;
function registerAppShellWorker() {
  if (shellWorkerRegistered || !("serviceWorker" in navigator)) return;
  shellWorkerRegistered = true;
  navigator.serviceWorker.register("./sw.js", { scope: "./" }).catch(() => {});
  navigator.serviceWorker.addEventListener("message", ev => {
    if (ev.data?.type === "MAGTERM_SHELL_UPDATED") {
      toast("界面已后台更新，刷新即享新版");
    }
  });
}

// Frame-0 synchronous UI hydration BEFORE async network calls!
hydrateInstantFrameZero();
// 外壳与立绘一次缓存：启动即注册，不等首个 /status 返回
registerAppShellWorker();

async function boot() {
  const params = new URLSearchParams(location.search);
  const pairCode = params.get("p");
  const bootCode = params.get("b");
  if (pairCode || bootCode) {
    history.replaceState(null, "", "./");
  }
  if (pairCode) {
    try {
      const r = await mapi("/pair", "POST", { code: pairCode, label: "", platform: clientPlatformHint() });
      saveToken(r.token);
      if (r.boot_ticket) updateManifestBoot(r.boot_ticket);
      toast("扫码绑定成功");
    } catch (e) {
      if (!token) { showPairView(e.message); return; }
    }
  } else if (bootCode && !token) {
    try {
      const r = await mapi("/boot", "POST", { boot: bootCode });
      saveToken(r.token);
    } catch {}
  }

  // Existing cookies also authenticate a relay installation after upgrade.
  // The first business request always skips remote node probes.
  await refreshStatus("lite");
  if (!authenticated) registerAppShellWorker();

  setInterval(() => {
    if (!document.hidden && !$("app-view").hidden) {
      refreshCollabBadges($("collab-workers"));
      refreshStatus(authenticated ? false : "lite");
    }
  }, 4000);
}

boot();
