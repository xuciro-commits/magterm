import assert from "node:assert/strict";
import { spawn, execFileSync } from "node:child_process";
import { mkdtempSync, existsSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { createRequire } from "node:module";
import net from "node:net";

const req = createRequire(process.env.MAGTERM_PLAYWRIGHT || import.meta.url);
const { chromium } = (() => { try { return req("@playwright/test"); } catch { return req("playwright"); } })();
const bin = resolve(process.env.MAGTERM_BIN || "bin/magterm");
const freePort = () => new Promise((res, rej) => {
  const s = net.createServer();
  s.listen(0, "127.0.0.1", () => { const p = s.address().port; s.close(() => res(p)); });
  s.on("error", rej);
});

const root = mkdtempSync(join(tmpdir(), "magterm-ui-smoke-"));
const home = join(root, "home"), ws = join(root, "ws");
execFileSync("mkdir", ["-p", home, ws]);
const port = await freePort(), embPort = await freePort(), base = `http://127.0.0.1:${port}`;
const env = { ...process.env, MAGTERM_HOME: home, MAGTERM_URL: base };
delete env.MAGTERM_TOKEN;
const srv = spawn(bin, ["serve", "--addr", `127.0.0.1:${port}`, "--web", "--web-addr", "127.0.0.1:0"], { env, stdio: "ignore" });
let browser;

try {
  for (let i = 0; i < 60; i++) {
    try { const r = await fetch(`${base}/healthz`); if (r.ok) break; } catch {}
    await new Promise(r => setTimeout(r, 60));
  }
  const admin = execFileSync(bin, ["token"], { env, encoding: "utf8" }).trim();
  const chrome = "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome";
  browser = await chromium.launch({ ...(existsSync(chrome) ? { executablePath: chrome } : {}), headless: true });
  const page = await browser.newPage({ viewport: { width: 1360, height: 880 } });
  page.setDefaultTimeout(8000);
  const errors = [];
  page.on("pageerror", e => errors.push(e.message));
  await page.route("**/api/v1/update*", r => r.fulfill({
    status: 200, contentType: "application/json",
    body: JSON.stringify({ current: "1.1.1", latest: "1.1.1", state: "idle", can_apply: false }),
  }));

  await page.goto(base);
  await page.locator("#token").fill(admin);
  await page.locator("#login-form button").click();
  await page.locator('#console:not([hidden])').waitFor();

  // 1. Navigate Devices -> 5-Step Wizard: Gateway -> Public Relay -> Embedded #pk_ Relay
  await page.locator('.nav[data-panel="workspaces"]').click();
  assert.equal(await page.locator("#terminal-nodes").isVisible(), true);
  // Resource telemetry must distinguish the gateway process from host load.
  await page.locator(".telemetry-scope").filter({ hasText: "Magterm 内核 · 本进程" }).waitFor();
  assert.match(await page.locator(".node-metrics-box").innerText(), /NPU 占用/);
  assert.match(await page.locator(".node-metrics-box").innerText(), /常驻内存/);

  await page.locator("#open-add-node").click();
  await page.locator('[data-device-role="gateway"]').click();
  await page.locator('[data-gateway-kind="relay"]').click();
  await page.locator("#wizard-next").click();
  await page.locator('[data-device-route="embedded-relay"]').click();
  await page.locator("#wizard-next").click();
  await page.locator("#wizard-embedded-host").fill("127.0.0.1");
  await page.locator("#wizard-embedded-port").fill(String(embPort));
  await page.locator("#wizard-embedded-submit").click();
  await page.locator('[data-device="__embedded_relay__"]').waitFor();

  // 2. 5-Step Wizard: Terminal -> Local -> No-SSH Invite -> Polymorphic Commands -> Cancel Invite
  await page.locator("#open-add-node").click();
  await page.locator('[data-device-role="terminal"]').click();
  await page.locator("#wizard-next").click();
  await page.locator('[data-device-route="local"]').click();
  await page.locator("#wizard-next").click();
  await page.locator('[data-device-method="invite"]').click();
  await page.locator("#wizard-next").click();
  await page.locator("#invite-label").fill("Edge Box");
  await page.locator("#create-invite-btn").click();
  await page.locator('#invite-result:not([hidden])').waitFor();
  assert.match(await page.locator("#poly-cmd-box").textContent(), /mtjoin1_/);
  await page.locator('[data-rt="python_cmd"]').click();
  assert.match(await page.locator("#poly-cmd-box").textContent(), /python3 -c/);
  await page.locator("#cancel-node-edit").click();

  // Nearby owner confirmation is opt-in, never a discovery-side grant.
  await page.locator('#nearby-toggle[aria-pressed="false"]').waitFor();
  await page.locator("#nearby-toggle").click();
  await page.locator('#nearby-toggle[aria-pressed="true"]').waitFor();
  await page.locator("#nearby-pair-open").click();
  await page.locator("#nearby-offer-create").click();
  await page.locator("#nearby-offer-code:not([hidden])").waitFor();
  assert.match(await page.locator("#nearby-code-value").inputValue(), /^mtpair1_/);
  await page.locator("#nearby-offer-stop").click();
  await page.locator("#nearby-offer-code").waitFor({state:"hidden"});
  assert.equal(await page.locator("#nearby-code-value").inputValue(), "");
  await page.locator("#nearby-pair-close").click();
  await page.locator("#nearby-toggle").click();
  await page.locator('#nearby-toggle[aria-pressed="false"]').waitFor();


  // 3. Northbound Agent <-> Gateway Bridge: 1-click Remote MCP over Relay & Embedded HTTPS
  await fetch(`${base}/api/v1/workspaces`, {
    method: "POST",
    headers: { Authorization: `Bearer ${admin}`, "Content-Type": "application/json" },
    body: JSON.stringify({ name: "main", root: ws }),
  });
  await page.locator('.nav[data-panel="clients"]').click();
  await page.locator("#refresh").click();
  await page.locator("#agent-fold-btn").click();
  const remoteRow = page.locator('#agents-unwired .row', { hasText: "标准远程 MCP" });
  await remoteRow.locator('button[role="switch"]').click();
  await page.locator('#agents-wired .ag-exp', { hasText: "远程 MCP 入口桥" }).waitFor();
  assert.match(await page.locator('#agents-wired .ag-exp').textContent(), /\/mcp\/in_[a-f0-9]+\/mt_/);

  // 4. Navigate Capabilities, Activity, Settings (verify #pk_ embedded URL shown & 0 JS errors)
  await page.locator('.nav[data-panel="capabilities"][data-nav-root]').click();
  await page.locator("#activity-nav").click();
  await page.locator('.nav[data-panel="gateway"]').click();
  assert.match(await page.locator("#embedded-url-preview").textContent(), /#pk_/);
  assert.deepEqual(errors, [], "unexpected browser JS errors: " + errors.join("; "));
  console.log("✔ browser UI smoke passed (5-step wizard, #pk_ embedded relay, no-SSH polymorphic invite, topology tree, nearby pairing controls, 0 JS errors)");
} finally {
  if (browser) await browser.close().catch(() => {});
  try { srv.kill("SIGTERM"); } catch {}
  try { rmSync(root, { recursive: true, force: true, maxRetries: 5, retryDelay: 60 }); } catch {}
}
