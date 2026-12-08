#!/usr/bin/env node
import assert from "node:assert/strict";
import { existsSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync } from "node:fs";
import { homedir, tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { createRequire } from "node:module";

function loadPlaywright() {
  const candidates = [process.env.MAGTERM_PLAYWRIGHT, import.meta.url].filter(Boolean);
  const npxDir = join(homedir(), ".npm", "_npx");
  if (existsSync(npxDir)) {
    for (const d of readdirSync(npxDir)) {
      for (const pkg of ["@playwright/test", "playwright"]) {
        const p = join(npxDir, d, "node_modules", pkg, "package.json");
        if (existsSync(p)) candidates.push(p);
      }
    }
  }
  for (const c of candidates) {
    try {
      const req = createRequire(c);
      try { return req("@playwright/test"); } catch { return req("playwright"); }
    } catch {}
  }
  throw new Error("未找到 Playwright 驱动，请设置 MAGTERM_PLAYWRIGHT 指向包含 playwright 的目录");
}

function parseArgs(argv) {
  const opts = {
    gateway: process.env.MAGTERM_URL || "http://127.0.0.1:18780",
    headed: process.env.HEADED === "1",
    keepOpen: false,
    outDir: ""
  };
  for (let i = 0; i < argv.length; i++) {
    const a = argv[i];
    if (a === "--headed") opts.headed = true;
    else if (a === "--keep-open") { opts.headed = true; opts.keepOpen = true; }
    else if (a === "--gateway" && argv[i + 1]) opts.gateway = argv[++i];
    else if (a === "--out-dir" && argv[i + 1]) opts.outDir = resolve(argv[++i]);
  }
  return opts;
}

async function touchSwipe(page, x1, y1, x2, y2, steps = 10) {
  await page.evaluate(async ({ x1, y1, x2, y2, steps }) => {
    const target = document.elementFromPoint(x1, y1);
    if (!target) return;
    const fire = (type, x, y) => {
      target.dispatchEvent(new PointerEvent(type, {
        bubbles: true, cancelable: true, composed: true,
        pointerId: 7, pointerType: "touch", isPrimary: true,
        clientX: x, clientY: y, buttons: type === "pointerup" ? 0 : 1
      }));
    };
    fire("pointerdown", x1, y1);
    for (let i = 1; i <= steps; i++) {
      const t = i / steps;
      await new Promise(r => setTimeout(r, 12));
      fire("pointermove", x1 + (x2 - x1) * t, y1 + (y2 - y1) * t);
    }
    fire("pointerup", x2, y2);
  }, { x1, y1, x2, y2, steps });
}

const opts = parseArgs(process.argv.slice(2));
const magtermHome = process.env.MAGTERM_HOME || join(homedir(), ".magterm");
const adminToken = (process.env.MAGTERM_TOKEN || readFileSync(join(magtermHome, "admin.token"), "utf8")).trim();
const authHeaders = { Authorization: `Bearer ${adminToken}`, "Content-Type": "application/json" };

if (opts.outDir) mkdirSync(opts.outDir, { recursive: true });

const adminBefore = await (await fetch(`${opts.gateway}/api/v1/mobile-remote`, { headers: authHeaders })).json();
assert.equal(adminBefore.enabled, true, "手机远程访问未开启");
assert.ok(adminBefore.pair_url && adminBefore.base_url, `配对地址不可用: ${JSON.stringify(adminBefore)}`);
const preDeviceIDs = new Set((adminBefore.devices || []).map(d => d.id));

const { chromium } = loadPlaywright();
const chromePath = "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome";
const profileDir = mkdtempSync(join(tmpdir(), "magterm-mobile-chrome-"));

let context;
let createdDeviceID = "";

try {
  const t0 = Date.now();
  context = await chromium.launchPersistentContext(profileDir, {
    ...(existsSync(chromePath) ? { executablePath: chromePath } : {}),
    headless: !opts.headed,
    viewport: { width: 408, height: 884 },
    deviceScaleFactor: 2.625,
    isMobile: true,
    hasTouch: true,
    locale: "zh-CN",
    userAgent: "Mozilla/5.0 (Linux; Android 14; MAA-AN10) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Mobile Safari/537.36"
  });

  const page = context.pages()[0] || await context.newPage();
  page.setDefaultTimeout(20000);
  const pageErrors = [];
  page.on("pageerror", err => pageErrors.push(err.message));

  let pairedBootTicket = "";
  page.on("response", async res => {
    if (res.url().includes("/api/pair") && res.status() === 200) {
      try {
        const body = await res.json();
        if (body.device_id) createdDeviceID = body.device_id;
        if (body.boot_ticket) pairedBootTicket = body.boot_ticket;
      } catch {}
    }
  });

  // 1. Cold open over real environment URL & verify Frame-0 static shell (no white screen)
  const navStart = Date.now();
  await page.goto(adminBefore.pair_url, { waitUntil: "domcontentloaded" });
  const domLoadedMs = Date.now() - navStart;
  await page.locator("#hero-card-stage .tcg-card-wrap").waitFor({ state: "visible", timeout: 3000 });
  const frameZeroBox = await page.locator("#hero-card-stage .tcg-card-wrap").boundingBox();
  assert.ok(frameZeroBox && frameZeroBox.width >= 260 && frameZeroBox.height >= 360, "首屏未立即画出静态工牌外壳");

  // 2. Wait for live worker card & hero portrait over real tunnel
  await page.waitForFunction(() => {
    const wrap = document.querySelector("#hero-card-wrap");
    const img = document.querySelector("#hero-card-wrap .tcg-art-layer img");
    return Boolean(wrap && wrap.dataset.heroWid && img && img.complete && img.naturalWidth > 0);
  }, { timeout: 20000 });
  const liveReadyMs = Date.now() - navStart;

  if (!createdDeviceID) {
    const adminNow = await (await fetch(`${opts.gateway}/api/v1/mobile-remote`, { headers: authHeaders })).json();
    const added = (adminNow.devices || []).find(d => !preDeviceIDs.has(d.id));
    if (added) createdDeviceID = added.id;
  }

  // Verify direct browser portrait URL never returns broken image (503/404)
  const directImgCheck = await page.evaluate(async () => {
    const r = await fetch("./icons/card-gemini-1.jpg", { credentials: "same-origin" });
    return { status: r.status, contentType: r.headers.get("content-type") || "" };
  });
  assert.equal(directImgCheck.status, 200, "直接请求立绘返回非 200");
  assert.match(directImgCheck.contentType, /^image\/jpeg/i, "立绘 Content-Type 异常");

  const imgStats = await page.evaluate(async () => {
    const imgs = [...document.querySelectorAll("#hero-card-wrap .tcg-art-layer img, #collab-workers img.mini-art")];
    await Promise.all(imgs.map(i => i.complete ? null : new Promise(res => {
      i.addEventListener("load", res, { once: true });
      i.addEventListener("error", res, { once: true });
      setTimeout(res, 6000);
    })));
    return imgs.map(i => ({ src: i.getAttribute("src"), complete: i.complete, w: i.naturalWidth, h: i.naturalHeight }));
  });
  assert.ok(imgStats.length >= 1 && imgStats.every(x => x.complete && x.w > 0 && x.h > 0), `存在破图立绘: ${JSON.stringify(imgStats)}`);

  if (opts.outDir) {
    await page.screenshot({ path: join(opts.outDir, "1-live-front.png") });
  }

  // 3. Interaction #2 — Tap / Click to Flip (Front Face -> Back Face -> Expand Details -> Flip Back)
  const cardBox = await page.locator("#hero-card-wrap").boundingBox();
  const isFlipped = () => page.evaluate(() => document.querySelector("#hero-flipper")?.classList.contains("is-flipped") === true);

  // Tapping front face (middle portrait) flips smoothly to back face
  await page.touchscreen.tap(cardBox.x + cardBox.width * 0.5, cardBox.y + cardBox.height * 0.48);
  await page.waitForTimeout(540);
  assert.equal(await isFlipped(), true, "点击卡片正面应顺畅翻到背面");

  // 4. Back-Face 3-Block Collapsible Invocation Cards (Expanding details must NEVER flip back)
  await page.waitForFunction(() => {
    const list = document.querySelector("#hero-calls-list");
    return Boolean(list && (list.querySelectorAll("details.tcg-cmd-card").length > 0 || list.textContent.includes("暂无调用记录")));
  }, { timeout: 8000 });

  if (opts.outDir) {
    await page.screenshot({ path: join(opts.outDir, "2-live-back-collapsed.png") });
  }

  const callCount = await page.locator("#hero-calls-list details.tcg-cmd-card").count();
  let expandedCardInfo = null;
  if (callCount > 0) {
    const firstCard = page.locator("#hero-calls-list details.tcg-cmd-card").first();
    assert.equal(await firstCard.evaluate(el => el.open), false, "调用卡片默认应处于折叠态");
    const sumBox = await firstCard.locator("summary").boundingBox();
    await page.touchscreen.tap(sumBox.x + sumBox.width * 0.4, sumBox.y + sumBox.height * 0.5);
    await page.waitForTimeout(180);
    assert.equal(await firstCard.evaluate(el => el.open), true, "点击调用摘要应展开详情");
    assert.equal(await isFlipped(), true, "在背面点击展开调用详情绝不能翻回正面");

    expandedCardInfo = await firstCard.evaluate(el => ({
      summaryTitle: el.querySelector(".tcg-cmd-title")?.textContent?.trim() || "",
      summaryStatus: el.querySelector(".tcg-cmd-status")?.textContent?.trim() || "",
      kvKeys: [...el.querySelectorAll(".tcg-cmd-kv-k")].map(k => k.textContent.trim()),
      labels: [...el.querySelectorAll(".tcg-cmd-label")].map(l => l.textContent.trim()),
      cmdIn: el.querySelector(".data-cmd-in")?.textContent?.slice(0, 80) || ""
    }));
    assert.deepEqual(expandedCardInfo.labels, ["输入", "输出", "错误"], "展开块顺序必须严格为 输入/输出/错误");
    assert.ok(!expandedCardInfo.kvKeys.includes("命令"), "头部参数区不得混放命令");

    if (opts.outDir) {
      await page.screenshot({ path: join(opts.outDir, "3-live-back-expanded.png") });
    }
  }

  // Flip back to front via #hero-back-btn (44x44 hit target)
  const backBtnBox = await page.locator("#hero-back-btn").boundingBox();
  assert.ok(backBtnBox && backBtnBox.width >= 44 && backBtnBox.height >= 44, `背面翻回按钮热区不足 44x44: ${JSON.stringify(backBtnBox)}`);
  await page.touchscreen.tap(backBtnBox.x + backBtnBox.width / 2, backBtnBox.y + backBtnBox.height / 2);
  await page.waitForTimeout(540);
  assert.equal(await isFlipped(), false, "点击背面右上角按钮应回到正面");

  // Also verify #hero-flip-btn and back-header tap flip cleanly
  const flipBtnBox = await page.locator("#hero-flip-btn").boundingBox();
  assert.ok(flipBtnBox && flipBtnBox.width >= 44 && flipBtnBox.height >= 44, `正面翻面按钮热区不足 44x44: ${JSON.stringify(flipBtnBox)}`);
  await page.touchscreen.tap(flipBtnBox.x + flipBtnBox.width / 2, flipBtnBox.y + flipBtnBox.height / 2);
  await page.waitForTimeout(540);
  assert.equal(await isFlipped(), true, "点击正面右上角翻面图标应翻到背面");

  // Tapping back-face top header bar (outside .tcg-cmd-card) also flips back to front
  const backTopBox = await page.locator(".tcg-back-top").boundingBox();
  await page.touchscreen.tap(backTopBox.x + 28, backTopBox.y + backTopBox.height / 2);
  await page.waitForTimeout(540);
  assert.equal(await isFlipped(), false, "点击背面顶部空白栏应翻回正面");

  // 5. Interaction #3 — Gravity Ball & Phone Gravity Portrait Parallax Sway
  const gravBox = await page.locator("#hero-gravity-ball").boundingBox();
  assert.ok(gravBox && gravBox.width >= 36 && gravBox.height >= 40, `重力球触控区异常: ${JSON.stringify(gravBox)}`);

  const gravityParallax = await page.evaluate(async () => {
    const fireOri = (beta, gamma) => {
      const ev = new Event("deviceorientation");
      Object.defineProperty(ev, "beta", { value: beta });
      Object.defineProperty(ev, "gamma", { value: gamma });
      window.dispatchEvent(ev);
    };
    // Frame 1: natural handheld baseline (e.g. 64 deg upright in hand — must NOT peg/saturate!)
    fireOri(64, 0);
    await new Promise(r => setTimeout(r, 40));
    // Frame 2..6: tilt phone right (+15 deg gamma) and down (+13 deg beta)
    for (let i = 0; i < 5; i++) {
      fireOri(77, 15);
      await new Promise(r => setTimeout(r, 45));
    }
    await new Promise(r => setTimeout(r, 180));
    const wrap = document.querySelector("#hero-card-wrap");
    const tiltRig = wrap?.querySelector(".tcg-tilt-rig");
    const gBtn = document.querySelector("#hero-gravity-ball");
    const parsePx = prop => parseFloat(wrap?.style.getPropertyValue(prop) || "0");
    return {
      isLive: gBtn?.classList.contains("is-live") === true,
      gballX: parsePx("--gball-x"),
      gballY: parsePx("--gball-y"),
      charX: parsePx("--char-x"),
      charY: parsePx("--char-y"),
      hudX: parsePx("--hud-x"),
      hudY: parsePx("--hud-y"),
      tiltTransform: tiltRig?.style.transform || ""
    };
  });

  assert.equal(gravityParallax.isLive, true, "收到重力方向事件后重力球应点亮 is-live");
  assert.ok(gravityParallax.gballX > 3.5 && gravityParallax.gballY > 3.5, `重力球未按手机重力方向偏移: ${JSON.stringify(gravityParallax)}`);
  assert.ok(Math.abs(gravityParallax.charX) > 10 && Math.abs(gravityParallax.charY) > 7, `立绘未随手机重力产生明显视差晃动: ${JSON.stringify(gravityParallax)}`);
  assert.ok(Math.sign(gravityParallax.charX) === -Math.sign(gravityParallax.hudX), `立绘与前景 HUD 未形成反向多层景深视差: ${JSON.stringify(gravityParallax)}`);

  // Tapping gravity ball recalibrates baseline without flipping the card
  await page.touchscreen.tap(gravBox.x + gravBox.width / 2, gravBox.y + gravBox.height / 2);
  await page.waitForTimeout(200);
  assert.equal(await isFlipped(), false, "点击重力球用于校准基准，不应触发翻面");

  // 5b. Interaction #1 — Full-Card Silky Horizontal Swipe (Zero DOM Teardown & Axis Lock)
  await page.evaluate(() => { window.__cardNodeBeforeSwipe = document.querySelector("#hero-card-wrap"); });
  const widBeforeVSwipe = await page.locator("#hero-card-wrap").getAttribute("data-hero-wid");
  await touchSwipe(page, cardBox.x + cardBox.width * 0.5, cardBox.y + cardBox.height * 0.78, cardBox.x + cardBox.width * 0.5, cardBox.y + cardBox.height * 0.22);
  await page.waitForTimeout(260);
  assert.equal(await isFlipped(), false, "纵向滑动不应误触翻面");
  assert.equal(await page.locator("#hero-card-wrap").getAttribute("data-hero-wid"), widBeforeVSwipe, "纵向滑动不应切换工位");

  const primaryCount = await page.locator("#collab-workers > .worker-pill").count();
  const widStart = await page.locator("#hero-card-wrap").getAttribute("data-hero-wid");
  let widAfterMidSwipe = widStart;
  if (primaryCount > 1) {
    // Horizontal swipe anywhere on card (including lower HUD region where swipe used to be dead!) switches worker smoothly
    await touchSwipe(
      page,
      cardBox.x + cardBox.width * 0.84,
      cardBox.y + cardBox.height * 0.78,
      cardBox.x + cardBox.width * 0.12,
      cardBox.y + cardBox.height * 0.78
    );
    await page.waitForTimeout(320);
    widAfterMidSwipe = await page.locator("#hero-card-wrap").getAttribute("data-hero-wid");
    assert.notEqual(widAfterMidSwipe, widStart, "横向滑动卡片任意区域应丝滑切换到下一工位");
    assert.equal(await isFlipped(), false, "横向滑动切卡绝不能误触翻面");
    const sameDomNode = await page.evaluate(() => document.querySelector("#hero-card-wrap") === window.__cardNodeBeforeSwipe);
    assert.equal(sameDomNode, true, "横滑切卡必须原地复用 #hero-card-wrap DOM 节点以保证 120fps 零闪断");
  }

  // 6. Wait for Service Worker v5 activation & verify installed Chrome App (?b=mboot_...) 0ms cache launch!
  const swState = await page.evaluate(async () => {
    const reg = await navigator.serviceWorker.ready;
    for (let i = 0; i < 40 && reg.active?.state !== "activated"; i++) {
      await new Promise(r => setTimeout(r, 100));
    }
    const keys = await caches.keys();
    const v5Key = keys.find(k => k.startsWith("magterm-mobile-shell-v5:"));
    const cachedCount = v5Key ? (await (await caches.open(v5Key)).keys()).length : 0;
    return { activeState: reg.active?.state || "", v5Key: v5Key || "", cachedCount };
  });
  assert.equal(swState.activeState, "activated", `Service Worker 未激活: ${JSON.stringify(swState)}`);
  assert.ok(swState.v5Key && swState.cachedCount >= 15, `静态外壳与立绘未完整写入 CacheStorage: ${JSON.stringify(swState)}`);

  // Simulate launching the installed Android Chrome App (start_url: "./?b=mboot_...")
  const pwaURL = pairedBootTicket ? `${adminBefore.base_url}?b=${encodeURIComponent(pairedBootTicket)}` : adminBefore.base_url;
  const pwaPage = await context.newPage();
  const pwaStart = Date.now();
  await pwaPage.goto(pwaURL, { waitUntil: "domcontentloaded" });
  const pwaFirstPaint = await pwaPage.evaluate(() => {
    const nav = performance.getEntriesByType("navigation")[0];
    const wrap = document.querySelector("#hero-card-wrap, #hero-card-placeholder");
    const img = wrap?.querySelector(".tcg-art-layer img");
    return {
      transferSize: nav ? nav.transferSize : -1,
      hasCardImmediately: Boolean(wrap && wrap.getBoundingClientRect().height > 300),
      heroTitle: document.querySelector(".data-hero-id")?.textContent?.trim() || "",
      imgSrc: img?.getAttribute("src") || ""
    };
  });
  const pwaShellMs = Date.now() - pwaStart;
  assert.equal(pwaFirstPaint.hasCardImmediately, true, "已保存 Chrome 应用启动时未命中本地静态工牌缓存");
  assert.equal(pwaFirstPaint.transferSize, 0, "已保存 Chrome 应用启动 HTML 未命中 Service Worker 缓存 (transferSize !== 0)");

  await pwaPage.waitForFunction(() => {
    const img = document.querySelector("#hero-card-wrap .tcg-art-layer img");
    return Boolean(img && img.complete && img.naturalWidth > 0);
  }, { timeout: 10000 });

  if (opts.outDir) {
    await pwaPage.screenshot({ path: join(opts.outDir, "4-pwa-cached-launch.png") });
  }
  await pwaPage.close();

  assert.deepEqual(pageErrors, [], `页面存在未捕获 JS 错误: ${JSON.stringify(pageErrors)}`);

  console.log(JSON.stringify({
    ok: true,
    base_url: adminBefore.base_url,
    cold_dom_ms: domLoadedMs,
    cold_live_ready_ms: liveReadyMs,
    pwa_cached_shell_ms: pwaShellMs,
    pwa_transfer_size: pwaFirstPaint.transferSize,
    pwa_cached_worker: pwaFirstPaint.heroTitle,
    portraits_verified: imgStats.length,
    sw_cached_entries: swState.cachedCount,
    primary_workers: primaryCount,
    switched_worker: `${widStart} -> ${widAfterMidSwipe}`,
    call_cards_count: callCount,
    sample_call: expandedCardInfo,
    total_elapsed_ms: Date.now() - t0
  }, null, 2));

  if (opts.keepOpen) {
    console.log("Mobile Chrome 窗口保持打开，按 Ctrl+C 退出并自动清理测试设备…");
    await new Promise(() => {});
  }
} finally {
  if (context) await context.close().catch(() => {});
  rmSync(profileDir, { recursive: true, force: true });
  if (createdDeviceID && !preDeviceIDs.has(createdDeviceID)) {
    await fetch(`${opts.gateway}/api/v1/mobile-remote/devices/${encodeURIComponent(createdDeviceID)}`, {
      method: "DELETE",
      headers: authHeaders
    }).catch(() => {});
  }
  await fetch(`${opts.gateway}/api/v1/mobile-remote`, { headers: authHeaders }).catch(() => {});
}
