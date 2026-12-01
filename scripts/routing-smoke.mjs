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
const port = await freePort(), base = `http://127.0.0.1:${port}`;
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
    body: JSON.stringify({ current: "1.1.0", latest: "1.1.0", state: "idle", can_apply: false }),
  }));

  await page.goto(base);
  await page.locator("#token").fill(admin);
  await page.locator("#login-form button").click();
  await page.locator('#console:not([hidden])').waitFor();

  // Navigate Devices -> 1-step Add Device modal -> Relay polymorphic mint
  await page.locator('.nav[data-panel="workspaces"]').click();
  assert.equal(await page.locator("#terminal-nodes").isVisible(), true);
  await page.locator("#open-add-node").click();
  await page.locator('[data-addtab="relay"]').click();
  await page.locator("#relay-node-label").fill("Edge Box");
  await page.locator("#relay-join-url").fill("https://relay.example.com");
  await page.locator("#relay-mint-btn").click();
  await page.locator('#relay-join-result:not([hidden])').waitFor();
  assert.match(await page.locator("#poly-cmd-box").textContent(), /mtjoin1_/);
  await page.locator('[data-rt="python_cmd"]').click();
  assert.match(await page.locator("#poly-cmd-box").textContent(), /python3 -c/);
  await page.locator("#wizard-close").click();

  // Navigate Capabilities, Activity, Settings — verify zero JS pageerror
  await page.locator('.nav[data-panel="capabilities"][data-nav-root]').click();
  await page.locator("#activity-nav").click();
  await page.locator('.nav[data-panel="gateway"]').click();
  assert.deepEqual(errors, [], "unexpected browser JS errors: " + errors.join("; "));
  console.log("✔ browser UI smoke passed (login, 1-step relay polymorphic mint, navigation, 0 JS errors)");
} finally {
  if (browser) await browser.close().catch(() => {});
  try { srv.kill("SIGTERM"); } catch {}
  rmSync(root, { recursive: true, force: true });
}
