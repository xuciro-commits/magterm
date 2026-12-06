import assert from "node:assert/strict";
import { spawn, execFileSync } from "node:child_process";
import { mkdtempSync, existsSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { createRequire } from "node:module";
import net from "node:net";
import { verifyActivityStability } from "./activity-stability.mjs";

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
  const health=await (await fetch(base+"/healthz")).json();
  await page.route("**/api/v1/update**", r => r.fulfill({
    status: 200, contentType: "application/json",
    body: JSON.stringify({ current: health.version, latest: health.version, state: "idle", can_apply: false }),
  }));

  await page.goto(base);
  await page.locator("#token").fill(admin);
  await page.locator("#login-form button").click();
  await page.locator('#console:not([hidden])').waitFor();

  await page.locator('.nav[data-panel="workspaces"]').click();
  assert.equal(await page.locator("#terminal-nodes").isVisible(), true);
  await page.locator(".node-bar-track").first().waitFor();
  const barBox = await page.locator(".node-bar-track").first().boundingBox();
  assert.ok(barBox && barBox.height >= 4, "expected visible progress bar height >= 4px");
  await page.locator(".device-metrics-details summary").click();
  await page.locator(".telemetry-scope").filter({ hasText: "Magterm 后台自身占用" }).waitFor();

  await page.locator("#open-add-relay").click();
  await page.locator('[data-relay-mode="embedded-relay"]').click();
  await page.locator("#wizard-embedded-host").fill("127.0.0.1");
  await page.locator("#wizard-embedded-port").fill(String(embPort));
  await page.locator("#wizard-embedded-submit").click();
  await page.locator('[data-device="__embedded_relay__"]').waitFor();
  await page.locator("#node-editor-card").waitFor({state:"hidden"});

  await page.locator("#open-add-node").click();
  await page.locator('[data-device-method="invite"]').click();
  await page.locator("#invite-label").fill("Edge Box");
  assert.equal(Number(await page.locator("#invite-embedded-port").inputValue()),embPort,"invite must preserve the isolated embedded relay port");
  await page.locator("#create-invite-btn").click();
  try { await page.locator('#invite-result:not([hidden])').waitFor(); }
  catch(e) { throw new Error("invite failed: "+await page.locator("#wizard-error").textContent(),{cause:e}); }
  await page.locator('#short-join-card:not([hidden])').waitFor();
  const initialCode = (await page.locator("#short-join-code").textContent()).trim();
  assert.match(initialCode, /^[2-9A-HJ-KM-NP-Z]{4}-[2-9A-HJ-KM-NP-Z]{4}$/);
  const claimUrl = (await page.locator("#short-join-url").textContent()).trim();
  assert.match(claimUrl, /\/j$/);
  await page.locator("#short-join-refresh").click();
  await page.waitForFunction(prev => {
    const cur = document.querySelector("#short-join-code")?.textContent?.trim() || "";
    return cur && cur !== prev;
  }, initialCode);
  const refreshedCode = (await page.locator("#short-join-code").textContent()).trim();
  assert.match(refreshedCode, /^[2-9A-HJ-KM-NP-Z]{4}-[2-9A-HJ-KM-NP-Z]{4}$/);
  const winCtx = await browser.newContext({
    userAgent: "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36 Edg/131.0.0.0",
    ignoreHTTPSErrors: true,
  });
  const winPage = await winCtx.newPage();
  winPage.on("pageerror", e => errors.push("win-claim: " + e.message));
  await winPage.goto(claimUrl);
  await winPage.locator("#code-input").fill(refreshedCode.toLowerCase());
  await winPage.locator("#claim-btn").click();
  await winPage.locator('#result-box:not([hidden])').waitFor();
  const winCommand = (await winPage.locator("#cmd-pre").textContent()).trim();
  const winScriptURL = winCommand.match(/irm\s+['"]?(https?:\/\/[^'\s"]+)['"]?\s*\|\s*iex/i)?.[1];
  assert.ok(winScriptURL, "expected native short-code PowerShell fetch command");
  const scriptURL = new URL(winScriptURL);
  assert.equal(scriptURL.origin,new URL(claimUrl).origin);
  assert.match(scriptURL.pathname,/\/j\/[2-9A-HJ-NP-Z]{8}$/);
  scriptURL.searchParams.set("os","windows");
  const scriptResponse=await winCtx.request.get(scriptURL.href,{headers:{"User-Agent":"PowerShell/7.5"}});
  assert.equal(scriptResponse.status(),200);
  const scriptBody=await scriptResponse.text();
  assert.ok(scriptBody.length>100 && Buffer.byteLength(scriptBody)<16384, "script bytes="+Buffer.byteLength(scriptBody)+" type="+scriptResponse.headers()["content-type"]+" hasWindows="+/magterm-(?:agent-)?windows/i.test(scriptBody));
  assert.match(scriptBody,/magterm-agent|magterm-windows/i);
  assert.match(scriptBody,/VerifyData/);
  assert.match(scriptBody,/Get-FileHash/);
  assert.doesNotMatch(scriptBody,/zlib/);
  assert.equal((await winCtx.request.get(scriptURL.href)).status(),410);
  await winCtx.close();
  await page.locator("#poly-offline-details summary").click();
  assert.match(await page.locator("#poly-cmd-box").textContent(), /mtjoin1_/);
  await page.locator('[data-rt="ps1_cmd"]').click();
  assert.match(await page.locator("#poly-cmd-box").textContent(), /FromBase64String/);
  await page.locator('[data-rt="ps1_install_cmd"]').click();
  assert.match(await page.locator("#poly-cmd-box").textContent(), /magterm-agent-windows-\$arch\.zip/);
  await page.locator('[data-rt="python_cmd"]').click();
  assert.match(await page.locator("#poly-cmd-box").textContent(), /python3 -c/);
  await page.locator("#cancel-node-edit").click();

  await page.locator("#nearby-pair-open").click();
  await page.locator("#nearby-offer-create:not([disabled])").waitFor();
  await page.locator("#nearby-offer-create").click();
  await page.locator("#nearby-offer-code:not([hidden])").waitFor();
  assert.match(await page.locator("#nearby-code-value").inputValue(), /^mtpair1_/);
  await page.locator("#nearby-offer-stop").click();
  await page.locator("#nearby-offer-code").waitFor({state:"hidden"});
  assert.equal(await page.locator("#nearby-code-value").inputValue(), "");
  await page.locator("#nearby-pair-close").click();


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
  try { await page.locator('#agents-wired .ag-exp', { hasText: "专属远程连接网址" }).waitFor(); }
  catch(e){
    const err=await page.locator("#error").textContent();
    const c=await (await fetch(base+"/api/v1/clients",{headers:{Authorization:"Bearer "+admin}})).json();
    throw new Error("remote MCP entry did not render: "+err+"; clients="+JSON.stringify((Array.isArray(c)?c:[]).map(x=>({name:x.name,workspace:x.workspace,revoked:x.revoked,grants:x.grants}))),{cause:e});
  }
  assert.match(await page.locator('#agents-wired .ag-exp').textContent(), /\/mcp\/in_[a-f0-9]+\/mt_/);

  await page.locator('.nav[data-panel="capabilities"][data-nav-root]').click();
  await page.locator("#activity-nav").click();
  await page.locator('.nav[data-panel="gateway"]').click();
  assert.match(await page.locator("#embedded-url-preview").textContent(), /#pk_/);
  const requestCounts = new Map();
  page.on("request", r => {
    const path = new URL(r.url()).pathname;
    if (r.method() === "GET") requestCounts.set(path,(requestCounts.get(path)||0)+1);
  });
  await page.waitForFunction(() => document.querySelector("#human-gate-bar")?.hidden === false);
  const call = async(path, body) => {
    const r=await fetch(base+"/api/v1"+path,{method:"POST",headers:{Authorization:"Bearer "+admin,"Content-Type":"application/json"},body:JSON.stringify(body)});
    assert.ok(r.ok,"fixture request "+path+" HTTP "+r.status);
    return r.json();
  };
  await call("/workspaces",{name:"eventfixture",root:ws});
  await page.locator('#activity-nav').click();
  if(await page.locator('#activity-tabs [data-panel=jobs]').isVisible()) await page.locator('#activity-tabs [data-panel=jobs]').click();
  await page.waitForTimeout(1000);
  requestCounts.clear();
  await call("/tools/exec",{workspace:"eventfixture",command:"sleep 0.8; printf O04_REAL_WORKER",yield_ms:10,timeout_s:5});
  const job=page.locator(".rt-command").filter({has:page.locator(".rt-command-title",{hasText:"O04_REAL_WORKER"})});
  await job.filter({has:page.locator(".rt-command-status",{hasText:"已完成"})}).first().waitFor({state:"attached",timeout:8000});
  for(let i=0;i<30&&await job.count()!==1;i++)await page.waitForTimeout(100);
  assert.equal(await job.count(),1,"同一条命令不应同时显示任务卡与调用卡");
  await call("/tools/exec",{capability:"human",operation:"ask",arguments:{prompt:"O04 fixture",allow_input:true},yield_ms:10});
  const card=page.locator(".ask-card",{hasText:"O04 fixture"});
  await card.waitFor();
  const input=card.locator("input");
  await input.fill("preserved draft");
  const originalInput=await input.elementHandle();
  await call("/workspaces",{name:"eventfixture2",root:ws});
  await page.waitForTimeout(4500);
  assert.equal(await input.inputValue(),"preserved draft");
  assert.equal(await originalInput.evaluate(el=>el.isConnected),true,"human input element replaced");
  await card.getByRole("button",{name:"同意并发送"}).click();
  await card.waitFor({state:"hidden"});
  assert.equal(requestCounts.get("/api/v1/jobs")||0,0,"jobs polling survived");
  assert.equal(requestCounts.get("/api/v1/workspaces")||0,0,"workspace polling survived");
  assert.ok((requestCounts.get("/api/v1/human-asks")||0)<=1,"human ask polling survived");
  console.log("✔ O04 actual browser: real worker terminal state, human draft preserved, zero periodic jobs/workspace GETs");
  const topology=await (await fetch(base+"/api/v1/topology",{headers:{Authorization:"Bearer "+admin}})).json();
  const local=topology.devices.find(n=>n.name==="local");
  assert.ok(local);
  local.label="O11 device fixture";
  let ticks=0;
  await page.route("**/api/v1/topology",r=>{
    const snap=structuredClone(topology);
    for(const n of snap.devices)n.observed_at=Date.now()+ ++ticks;
    return r.fulfill({status:200,contentType:"application/json",body:JSON.stringify(snap)});
  });
  await page.locator('.nav[data-panel="workspaces"]').click();
  await page.locator('[data-device="local"]').click();
  const deviceCard=page.locator(".node-card").filter({hasText:"O11 device fixture"});
  await deviceCard.waitFor();
  await deviceCard.locator(".node-tel-btn:not([disabled])").waitFor();
  const originalCard=await deviceCard.elementHandle();
  for(let i=0;i<3;i++){
    const response=page.waitForResponse(r=>r.url().endsWith("/api/v1/topology"));
    await page.locator("#refresh-nodes-btn").click();await response;
    await page.waitForTimeout(200);
    assert.equal(await originalCard.evaluate(el=>el.isConnected),true,"unchanged topology replaced device DOM");
  }
  local.label="O11 changed device";
  await page.locator("#refresh-nodes-btn").click();
  await page.locator(".node-card-name",{hasText:"O11 changed device"}).waitFor();
  assert.equal(await originalCard.evaluate(el=>el.isConnected),false,"actual topology change not rendered");
  await page.unroute("**/api/v1/topology");
  console.log("✔ O11 real browser: 3 equivalent topology refreshes preserve device DOM; changed label updates");
  await page.locator("#activity-nav").click();
  if(await page.locator('#activity-tabs [data-panel=jobs]').isVisible())await page.locator('#activity-tabs [data-panel=jobs]').click();
  await call("/tools/exec",{workspace:"eventfixture",command:"printf O11_STREAM_START; sleep 3; printf O11_STREAM_END",yield_ms:10,timeout_s:10});
  const live=page.locator(".rt-command").filter({has:page.locator(".rt-command-title",{hasText:"O11_STREAM_START"})});
  await live.waitFor({state:"attached"});
  const liveGroup=live.locator("xpath=ancestor::details[contains(@class,'rt-activity-group')]");
  if(!(await liveGroup.evaluate(n=>n.open)))await liveGroup.locator(":scope > summary").click();
  if(!(await live.evaluate(n=>n.open)))await live.locator(":scope > summary").click();
  const streamRequest=page.waitForRequest(r=>/\/jobs\/[^/]+\/events\?/.test(r.url()));
  await live.getByRole("button",{name:"接入终端",exact:true}).click();
  await streamRequest;
  await page.waitForFunction(()=>document.querySelector("#output").textContent.includes("O11_STREAM_START"));
  await page.locator('.nav[data-panel="clients"]').click();
  await page.waitForTimeout(3500);
  await page.locator("#activity-nav").click();
  if(await page.locator('#activity-tabs [data-panel=jobs]').isVisible())await page.locator('#activity-tabs [data-panel=jobs]').click();
  await page.waitForFunction(()=>document.querySelector("#output").textContent.includes("O11_STREAM_END"));
  assert.equal(await page.locator("#output").textContent(),"O11_STREAM_STARTO11_STREAM_END","view resume lost or duplicated bytes");
  console.log("✔ O11 real browser: terminal view leave/resume preserves exact bytes");
  requestCounts.clear();
  await page.waitForTimeout(10500);
  const finishedReads=[...requestCounts].filter(([path])=>/\/jobs\/[^/]+\/(logs|events)$/.test(path)).reduce((n,[,count])=>n+count,0);
  assert.equal(finishedReads,0,"completed process output still polled");
  assert.equal(requestCounts.get("/api/v1/runtime")||0,0,"unused runtime request survived");
  assert.equal(await page.locator("#output").textContent(),"O11_STREAM_STARTO11_STREAM_END");
  await page.locator('#stream-filter-tabs [data-stream="stdout"]').click();
  await page.waitForFunction(()=>document.querySelector("#output").textContent==="O11_STREAM_STARTO11_STREAM_END");
  console.log("✔ O12 completed process: zero idle output reads; explicit filter reload is lossless");

  await page.locator('#activity-nav').click();
  await page.locator('#jobs:not([hidden])').waitFor();
  await page.locator('#routing:not([hidden])').waitFor();
  const activityExec=await call("/tools/exec",{workspace:"eventfixture",command:"printf TRACE_SMOKE_OUT; sleep 2; printf TRACE_SMOKE_ERR >&2",yield_ms:10,timeout_s:10});
  const activityID=activityExec.text.match(/job=([a-f0-9]{32})/)?.[1];
  assert.ok(activityID,"real exec must return a handle");
  const activityCard=page.locator(".rt-command").filter({has:page.locator(".rt-command-title",{hasText:"TRACE_SMOKE_OUT"})});
  await activityCard.waitFor({state:"attached"});
  const activityGroup=activityCard.locator("xpath=ancestor::details[contains(@class,'rt-activity-group')]");
  if(!(await activityGroup.evaluate(n=>n.open)))await activityGroup.locator(":scope > summary").click();
  await activityCard.locator(":scope > summary").click();
  await activityCard.locator(".rt-call-inline .rt-payload").filter({hasText:"TRACE_SMOKE_OUT"}).first().waitFor();
  const activityIO=await call("/tools/io",{id:activityID,cursor:0,yield_ms:3000});
  assert.match(activityIO.text,/id=/);
  try{await activityCard.locator(".rt-invocation").filter({hasText:"io ·"}).waitFor();}
  catch(e){throw new Error("io 调用未出现; 页面错误="+JSON.stringify(errors)+"; 卡片="+await activityCard.evaluate(n=>n.outerHTML.slice(0,2500)).catch(x=>String(x)),{cause:e});}
  assert.equal(await activityCard.count(),1,"one handle must have exactly one execution card");
  assert.equal(await activityCard.locator(".rt-invocation").count(),2,"卡片内的调用: "+JSON.stringify(await activityCard.locator(".rt-invocation > summary, .rt-call-inline").allTextContents()));
  const execCall=activityCard.locator(".rt-invocation").filter({hasText:"exec ·"});
  if(!(await execCall.evaluate(n=>n.open)))await execCall.locator(":scope > summary").click();
  await execCall.locator(".rt-payload").filter({hasText:"TRACE_SMOKE_OUT"}).first().waitFor();
  await execCall.locator(".rt-meta").filter({hasText:"本地等待"}).waitFor();
  await activityCard.locator(".rt-command-status").filter({hasText:"已完成"}).waitFor({timeout:8000});
  assert.ok(await activityCard.evaluate(n=>n.open),"completion collapsed the command");
  await activityCard.locator(".rt-output .rt-payload").filter({hasText:"TRACE_SMOKE_ERR"}).waitFor();
  const payload=await activityCard.locator(".rt-output .rt-payload").allTextContents();
  assert.deepEqual(payload,["TRACE_SMOKE_OUT","TRACE_SMOKE_ERR"]);
  await execCall.locator(".rt-payload").filter({hasText:activityID}).first().waitFor();
  console.log("✔ Execution timeline real browser: one Job card, exec/io trace, request/response, separate stdout/stderr, completed state");
  await verifyActivityStability(page,call,activityCard,activityID);

  await page.locator('.nav[data-panel="gateway"]').click();
  await page.locator('#mobile-qr-ready:not([hidden])').waitFor();
  await page.waitForFunction(() => {
    const img = document.querySelector("#mobile-qr-box img");
    return Boolean(img && img.complete && img.naturalWidth > 0);
  });
  assert.match(await page.locator("#mobile-pin-code").textContent(), /^\d{3} \d{3}$/);
  const mobStatus = await (await fetch(`${base}/api/v1/mobile-remote`, { headers: { Authorization: `Bearer ${admin}` } })).json();
  assert.ok(mobStatus.pair_url && mobStatus.pair_url.includes("?p=mp_"), "expected live mobile pair_url");
  const mobCtx = await browser.newContext({
    viewport: { width: 390, height: 844 },
    userAgent: "Mozilla/5.0 (iPhone; CPU iPhone OS 18_2 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.2 Mobile/15E148 Safari/604.1",
    ignoreHTTPSErrors: true,
  });
  const mobPage = await mobCtx.newPage();
  mobPage.on("pageerror", e => errors.push("mobile: " + e.message));
  await mobPage.goto(mobStatus.pair_url);
  await mobPage.locator('#app-view:not([hidden])').waitFor({ timeout: 8000 });
  await mobPage.locator(".bar.cpu").first().waitFor({ timeout: 8000 });
  assert.equal(await mobPage.locator("#ios-a2hs-card").isVisible(), true, "iPhone Safari should display Add-to-Home-Screen guide");
  await page.locator("#web-push-badge", { hasText: "已绑定 1 台手机/iPad" }).waitFor({ timeout: 5000 });
  const ingMeta = await (await fetch(`${base}/api/v1/mcp-ingress`, { headers: { Authorization: `Bearer ${admin}` } })).json();
  const remTok = ingMeta.tokens?.["remote-mcp"];
  assert.ok(remTok, "expected remote-mcp client token");
  const agentTool = async (sessKey, tool, body) => {
    const r = await fetch(`${base}/api/v1/tools/${tool}`, {
      method: "POST",
      headers: { Authorization: `Bearer ${remTok}`, "Content-Type": "application/json", "X-Magterm-Worker-Session": sessKey },
      body: JSON.stringify(body),
    });
    assert.ok(r.ok, `agentTool ${tool} HTTP ${r.status}`);
    return r.json();
  };
  await agentTool("smoke_tab_1", "exec", { capability: "collab", operation: "checkin", arguments: { role: "前端联调", claims: ["app.js"] } });
  await agentTool("smoke_tab_2", "exec", { command: "printf SMOKE_TAB_2" });

  await page.locator('.nav[data-panel="collab"]').click();
  await page.locator('#collab-board-card:not([hidden])').waitFor();
  const wChip1 = page.locator(".collab-worker-chip", { hasText: "remote-mcp #1" });
  try{await wChip1.waitFor();}
  catch(e){
    const texts=await page.locator(".collab-worker-chip").allTextContents();
    const board=await (await fetch(base+"/api/v1/collab/board?include_idle=1&limit=16",{headers:{Authorization:"Bearer "+admin}})).json();
    throw new Error("工牌未出现; 页面工牌="+JSON.stringify(texts)+"; 接口工牌="+JSON.stringify((board.workers||[]).map(w=>({id:w.id,actor:w.actor,actor_label:w.actor_label,slot:w.slot,role:w.role,summary:w.summary,state:w.state}))),{cause:e});
  }
  for(const theme of ["light","dark"]){
    await page.evaluate(t=>document.documentElement.dataset.theme=t,theme);
    const colors=await page.evaluate(()=>{
      const chip=[...document.querySelectorAll(".collab-worker-chip")].find(n=>n.textContent.includes("remote-mcp #1"));
      const e=chip?.querySelector(".collab-connection-dot");
      if(!e?.isConnected)throw Error("live worker connection indicator missing");
      const previous=e.dataset.connection;
      const expected=getComputedStyle(e).getPropertyValue("--status-normal").trim();
      const original=getComputedStyle(e).backgroundColor;
      e.dataset.connection="online";
      const online=getComputedStyle(e).backgroundColor;
      e.dataset.connection="offline";
      const offline=getComputedStyle(e).backgroundColor;
      e.dataset.connection=previous;
      const probe=document.createElement("span");
      probe.style.background="var(--bg)";
      e.parentNode.append(probe);
      const ringBg=getComputedStyle(probe).backgroundColor;
      probe.remove();
      return {online,offline,expected,original,previous,ringBg};
    });
    const hex=colors.expected.slice(1);
    assert.equal(colors.online,"rgb("+[0,2,4].map(i=>parseInt(hex.slice(i,i+2),16)).join(", ")+")");
    assert.equal(colors.offline,colors.ringBg);
    assert.notEqual(colors.offline,colors.online);
    if(colors.previous!=="online")assert.notEqual(colors.original,colors.online);
  }
  await page.evaluate(()=>delete document.documentElement.dataset.theme);

  const contChip2 = page.locator(".collab-worker-chip", { hasText: "remote-mcp #2" });
  await contChip2.waitFor();
  await contChip2.getByRole("button", { name: "详情", exact: true }).click();
  await contChip2.getByRole("button", { name: "接续前任", exact: true }).click();
  const picker = contChip2.locator(".collab-inline-continuity select");
  assert.ok(await picker.evaluate(e => { const b=e.getBoundingClientRect(), d=e.closest(".collab-detail-body").getBoundingClientRect(); return b.top>=d.top && b.bottom<=d.bottom && document.activeElement===e; }), "picker must scroll into the visible detail viewport and focus");
  await picker.selectOption("remote-mcp#1");
  const boardRefresh = page.waitForResponse(r => r.url().includes("/api/v1/collab/board?") && r.ok());
  await agentTool("smoke_tab_1", "exec", { command: "printf CONTINUITY_REFRESH" });
  await boardRefresh;
  await page.waitForTimeout(200);
  assert.equal(await picker.inputValue(), "remote-mcp#1", "background refresh must preserve selected predecessor");
  await contChip2.getByRole("button", { name: "确认接续", exact: true }).click();
  await contChip2.locator(".collab-inline-continuity").getByText("已接续前任：remote-mcp#1").waitFor();
  const continuity=await agentTool("smoke_tab_2","exec",{capability:"collab",operation:"continuity"});
  assert.match(continuity.text,/"linked":true/);
  assert.match(continuity.text,/前端联调/);
  await contChip2.getByRole("button", { name: "解除接续", exact: true }).click();
  await contChip2.locator(".collab-inline-continuity").getByText("已接续前任：remote-mcp#1").waitFor({state:"detached"});
  const detached=await agentTool("smoke_tab_2","exec",{capability:"collab",operation:"continuity"});
  assert.match(detached.text,/"linked":false/);
  await contChip2.getByRole("button", { name: "收起详情", exact: true }).click();
  // Legacy memo -> native Issue, without copying the row or changing ID.
  const memo=await agentTool("smoke_tab_1","exec",{capability:"memo",operation:"add",request_id:"smoke-runner-memo",arguments:{title:"Runner 调度真实案例",kind:"ops",body:"在线忙碌不是离线",when_hint:"本波收口后"}});
  const memoID=memo.text.match(/"id":"(mm_[a-f0-9]+)"/)?.[1];assert.ok(memoID,memo.text);
  await page.locator('#issues-nav').click();
  await page.locator('#issues:not([hidden])').waitFor();
  const desktopIssues=page.locator("#issue-panel");
  const mobileIssues=mobPage.locator("#issue-panel");
  const legacy=desktopIssues.locator('[data-issue-id="'+memoID+'"]');await legacy.waitFor();
  await legacy.getByRole("button",{name:"Runner 调度真实案例",exact:true}).click();
  await desktopIssues.locator(".issue-description").getByText("在线忙碌不是离线",{exact:true}).waitFor();
  await desktopIssues.getByRole("button",{name:"← Issues",exact:true}).click();
  await mobPage.locator('[data-mob-tab="issues"]').click();
  const mobileLegacy=mobileIssues.locator('[data-issue-id="'+memoID+'"]');await mobileLegacy.waitFor();
  // Mobile creates, desktop reads, edits, labels and assigns.
  await mobileIssues.getByRole("button",{name:"New issue",exact:true}).click();
  await mobileIssues.getByRole("textbox",{name:"Issue 标题"}).fill("手机捕获 Issue");
  await mobileIssues.getByRole("textbox",{name:"Issue 描述"}).fill("下次窗口核对");
  await mobileIssues.getByRole("textbox",{name:"Issue 标签"}).fill("ui, review");
  await mobileIssues.getByRole("button",{name:"Create issue",exact:true}).click();
  await mobileIssues.locator(".issue-detail-title").getByText("手机捕获 Issue",{exact:true}).waitFor();
  await desktopIssues.getByRole("button",{name:"刷新",exact:true}).click();
  const fromMobile=desktopIssues.locator(".issue-row",{hasText:"手机捕获 Issue"});
  await fromMobile.waitFor();await fromMobile.getByRole("button",{name:"手机捕获 Issue",exact:true}).click();
  await desktopIssues.getByText("Edit issue",{exact:true}).click();
  await desktopIssues.getByRole("textbox",{name:"Issue 标题"}).fill("手机捕获 Issue · 已编辑");
  await desktopIssues.getByRole("button",{name:"保存",exact:true}).click();
  await desktopIssues.locator(".issue-detail-title").getByText("手机捕获 Issue · 已编辑",{exact:true}).waitFor();
  await desktopIssues.getByRole("textbox",{name:"Issue 评论"}).fill("桌面端审阅通过");
  await desktopIssues.getByRole("button",{name:"Comment",exact:true}).click();
  await desktopIssues.locator(".issue-event").getByText("桌面端审阅通过",{exact:true}).waitFor();
  await desktopIssues.getByRole("button",{name:"← Issues",exact:true}).click();
  await desktopIssues.getByRole("textbox",{name:"标签筛选"}).fill("review");
  await desktopIssues.getByRole("button",{name:"搜索",exact:true}).click();
  await desktopIssues.locator(".issue-row",{hasText:"手机捕获 Issue · 已编辑"}).waitFor();
  await legacy.waitFor({state:"detached"});
  await desktopIssues.getByRole("textbox",{name:"标签筛选"}).fill("");
  await desktopIssues.getByRole("button",{name:"搜索",exact:true}).click();
  // Actual MCP create + claim; owner sees the same claimant.
  const created=await agentTool("smoke_tab_1","exec",{capability:"issue",operation:"create",request_id:"smoke-native-issue",arguments:{title:"AI 原生 Issue",body:"共享事实",kind:"bug",labels:["bridge"]}});
  const issueID=created.text.match(/"id":"(mm_[a-f0-9]+)"/)?.[1];assert.ok(issueID,created.text);
  const claimed=await agentTool("smoke_tab_1","exec",{capability:"issue",operation:"update",arguments:{id:issueID,action:"claim"}});
  assert.match(claimed.text,/"assignee":"remote-mcp#1"/);
  // MCP report flows into the SAME Issues surface; promote reviewed text.
  const report=await agentTool("smoke_tab_1","exec",{capability:"issue",operation:"report",request_id:"smoke-issue-feedback",arguments:{kind:"failure",body:"浏览器反馈证据样本"}});
  const obsID=report.text.match(/AX-F[0-9]+/)?.[0];assert.ok(obsID,report.text);
  await desktopIssues.getByRole("button",{name:"刷新",exact:true}).click();
  const row=desktopIssues.locator('[data-issue-id="'+issueID+'"]');await row.waitFor();assert.match(await row.textContent(),/remote-mcp#1/);
  const candidate=desktopIssues.locator('[data-observation-id="'+obsID+'"]');await candidate.waitFor();
  await candidate.locator("button.issue-title-link").click();
  await desktopIssues.getByRole("textbox",{name:"反馈 Issue 标题"}).fill("审阅后的 Issue");
  await desktopIssues.getByRole("textbox",{name:"反馈 Issue 描述"}).fill("公开给已授权处理者的说明");
  await desktopIssues.getByRole("button",{name:"Create issue",exact:true}).click();
  await desktopIssues.locator(".issue-detail-title").getByText("审阅后的 Issue",{exact:true}).waitFor();
  await desktopIssues.locator(".issue-evidence summary").getByText(new RegExp(obsID)).waitFor();
  await desktopIssues.getByRole("button",{name:"← Issues",exact:true}).click();
  await candidate.waitFor({state:"detached"});
  // Close a non-code issue from mobile, verify state and reopen on desktop.
  await mobileIssues.getByRole("button",{name:"← Issues",exact:true}).click();
  await mobileLegacy.waitFor();await mobileLegacy.getByRole("button",{name:"Runner 调度真实案例",exact:true}).click();
  await mobileIssues.locator(".issue-side summary").getByText("Close issue",{exact:true}).click();
  await mobileIssues.getByRole("textbox",{name:"关闭依据"}).fill("运维事项已复验");
  await mobileIssues.getByRole("button",{name:"Close issue",exact:true}).click();
  await mobileIssues.locator(".issue-state.closed").waitFor();
  const result=await agentTool("smoke_tab_1","exec",{capability:"issue",operation:"get",arguments:{id:memoID}});
  assert.match(result.text,/"status":"done"/);
  await desktopIssues.getByRole("button",{name:/Closed/}).click();
  await legacy.waitFor();await legacy.getByRole("button",{name:"Runner 调度真实案例",exact:true}).click();
  await desktopIssues.getByRole("button",{name:"Reopen issue",exact:true}).click();
  await desktopIssues.locator(".issue-state.open").waitFor();
  await mobPage.locator('[data-mob-tab="cards"]').click();
  console.log("✔ Native Issues actual browser: legacy identity, mobile create, desktop edit/label/comment, MCP claim, AX review and promotion, cross-client close/reopen");
  await page.locator('.nav[data-panel="collab"]').click();
  await page.locator('#collab-board-card:not([hidden])').waitFor();
  const workerComposer = wChip1.locator(".collab-composer textarea");
  const desktopLongMail = "  来自电脑面板的顺风口信\n第二行代码 🧪\n  ";
  await workerComposer.fill(desktopLongMail);
  assert.equal(await workerComposer.inputValue(),desktopLongMail,"desktop multiline input must preserve bytes");
  await workerComposer.evaluate(e => { e.dataset.focusRegression = "retained"; });
  await wChip1.getByRole("button", { name: "捎句话", exact: true }).click();
  await page.locator(".collab-msg-row", { hasText: "来自电脑面板的顺风口信" }).waitFor();
  assert.equal(await workerComposer.evaluate(e=>e.dataset.focusRegression),"retained","send must not replace focused composer");
  assert.equal(await workerComposer.evaluate(e=>document.activeElement===e),true,"send retains focus while history updates");
  assert.equal(await workerComposer.inputValue(),"","successful send clears the draft");
  const sentRow = page.locator(".collab-msg-row",{hasText:"来自电脑面板的顺风口信"});
  assert.equal(await sentRow.locator(".collab-msg-avatar").count(), 2, "desktop message row must render sender and recipient mini avatars");
  const ownerBadge = sentRow.locator(".collab-owner-badge");
  assert.equal(await ownerBadge.textContent(),"主人");
  assert.match(await ownerBadge.evaluate(e=>getComputedStyle(e).backgroundImage),/linear-gradient/);


  await mobPage.locator("#refresh-btn").click();
  const mPill1 = mobPage.locator(".worker-pill", { hasText: "remote-mcp#1 · 前端联调" });
  await mPill1.waitFor();
  await mPill1.click();
  const mobileLongMail = "  来自手机遥控的顺风口信\n第二行 🧪\n  ";
  await mobPage.locator("#collab-input").fill(mobileLongMail);
  assert.equal(await mobPage.locator("#collab-input").inputValue(),mobileLongMail,"mobile multiline input must preserve bytes");
  await mobPage.locator("#collab-submit").click();
  await mobPage.locator('[data-mob-tab="messages"]').click();
  const mobSentItem = mobPage.locator(".collab-recent-item", { hasText: "来自手机遥控的顺风口信" });
  await mobSentItem.waitFor();
  assert.equal(await mobSentItem.locator(".collab-recent-avatar").count(), 2, "mobile message row must render sender and recipient mini avatars");

  const claimRep = await agentTool("smoke_tab_1", "exec", { command: "printf GOT_PIGGYBACK" });
  assert.match(claimRep.text, /来自电脑面板的顺风口信/);
  assert.match(claimRep.text, /来自手机遥控的顺风口信/);
  const msgIdMatch = claimRep.text.match(/\[magterm\.mail id=(cm_[a-f0-9]+)/);
  assert.ok(msgIdMatch, "expected cm_ message ID in envelope");
  const ids=[...claimRep.text.matchAll(/\[magterm\.mail id=(cm_[a-f0-9]+)/g)].map(m=>m[1]);
  assert.equal(ids.length,2);
  const desktopMail=page.locator(".collab-msg-row",{hasText:"来自电脑面板的顺风口信"});
  const mobileMail=mobPage.locator(".collab-recent-item",{hasText:"来自电脑面板的顺风口信"});
  await desktopMail.locator('[data-status-tone="attention"]',{hasText:"待确认"}).waitFor({timeout:5000});
  const checkAccent=async locator=>locator.evaluate(e=>{
    const c=getComputedStyle(e);
    const hex=c.getPropertyValue("--status-attention").trim().slice(1);
    return c.color==="rgb("+[0,2,4].map(i=>parseInt(hex.slice(i,i+2),16)).join(", ")+")"&&c.backgroundColor!=="rgba(0, 0, 0, 0)";
  });
  assert.equal(await checkAccent(desktopMail.locator('[data-status-tone="attention"]')),true);

  await mobPage.locator("#refresh-btn").click();
  await mobileMail.locator('[data-status-tone="attention"]',{hasText:"待确认"}).waitFor({timeout:5000});
  assert.equal(await checkAccent(mobileMail.locator('[data-status-tone="attention"]')),true);

  const pending=await agentTool("smoke_tab_1","jobs",{});
  assert.match(pending.text,/owner_unacked=2/);
  await desktopMail.locator('[data-status-tone="attention"]',{hasText:"已续调 · 待确认"}).waitFor({timeout:5000});
  await mobPage.locator("#refresh-btn").click();
  await mobileMail.locator('[data-status-tone="attention"]',{hasText:"已续调 · 待确认"}).waitFor({timeout:5000});
  await agentTool("smoke_tab_1","exec",{capability:"collab",operation:"ack",arguments:{message_ids:[ids[1]]}});
  await page.locator('#collab-msg-tabs button[data-tab="settled"]').click();
  await page.locator(".collab-msg-row",{hasText:"已确认"}).first().waitFor({timeout:5000});
  await page.locator('#collab-msg-tabs button[data-tab="all"]').click();

  await agentTool("smoke_tab_1", "exec", { command: "printf REPLIED_OK", reply_to: msgIdMatch[1], reply_body: "收到主人口信，前端联调已完成" });
  await page.locator(".collab-msg-row", { hasText: "已回复 ↩" }).first().waitFor({ timeout: 5000 });
  await page.locator(".collab-msg-row", { hasText: "收到主人口信，前端联调已完成" }).first().waitFor({ timeout: 5000 });

  for(const label of ["remote-mcp #1","remote-mcp #2"]){
    await page.locator("#collab-send-body").fill("@");
    await page.locator("#collab-mention .collab-mention-item",{hasText:label}).first().click();
  }
  assert.equal(await page.locator("#collab-to-chips .collab-mention-chip").count(),2);
  await page.locator("#collab-send-body").fill("桌面定向多人测试");
  await page.locator("#collab-send-submit").click();
  await page.waitForFunction(()=>document.querySelectorAll(".collab-msg-row").length>0&&[...document.querySelectorAll(".collab-msg-row")].filter(e=>e.textContent.includes("桌面定向多人测试")).length===2);
  await mobPage.locator("#refresh-btn").click();
  await mobPage.locator("#collab-multi").click();
  await mobPage.locator("#collab-target").selectOption(["remote-mcp#1","remote-mcp#2"]);
  await mobPage.locator("#collab-input").fill("手机定向多人测试");
  await mobPage.locator("#collab-submit").click();
  await mobPage.waitForFunction(()=>[...document.querySelectorAll(".collab-recent-item")].filter(e=>e.textContent.includes("手机定向多人测试")).length===2);
  for(const sess of ["smoke_tab_1","smoke_tab_2"]){
    const r=await agentTool(sess,"exec",{capability:"collab",operation:"inbox"});
    assert.match(r.text,/桌面定向多人测试/);
    assert.match(r.text,/手机定向多人测试/);
  }
  await mobPage.locator("#collab-multi").click();

  const ownerQuestion=await agentTool("smoke_tab_1","exec",{capability:"collab",operation:"send",arguments:{to:"owner",kind:"question",body:"Owner receipt fixture: 待确认与待回复分开"}});
  await page.locator('#collab-msg-tabs button[data-tab="owner"]').click();
  const ownerItem=page.locator("#owner-inbox-panel .memo-item",{hasText:"Owner receipt fixture"});
  await ownerItem.waitFor();
  await ownerItem.getByRole("button",{name:"确认收到"}).click();
  await ownerItem.waitFor({state:"detached"});
  await page.locator("#owner-inbox-panel").getByRole("combobox",{name:"消息待办筛选"}).selectOption("awaiting_reply");
  await ownerItem.waitFor();
  await mobPage.locator("#owner-inbox-card summary").first().click();
  await mobPage.locator("#owner-inbox-panel").getByRole("combobox",{name:"消息待办筛选"}).selectOption("awaiting_reply");
  const ownerMobileItem=mobPage.locator("#owner-inbox-panel .memo-item",{hasText:"Owner receipt fixture"});
  await ownerMobileItem.waitFor();
  await ownerMobileItem.locator("summary",{hasText:"回复"}).click();
  await ownerMobileItem.getByRole("textbox",{name:"消息回复"}).fill("手机真实引用回复");
  await ownerMobileItem.getByRole("button",{name:"发送回复"}).click();
  await ownerMobileItem.waitFor({state:"detached"});
  await page.locator("#owner-inbox-panel").getByRole("button",{name:"刷新",exact:true}).click();
  await ownerItem.waitFor({state:"detached"});
  const ownerReply=await agentTool("smoke_tab_1","exec",{capability:"collab",operation:"inbox"});
  assert.match(ownerReply.text,/手机真实引用回复/);
  // Native dialog is shared by desktop and paired mobile; cancel has no effect.
  await agentTool("smoke_tab_1","exec",{capability:"collab",operation:"send",arguments:{to:"owner",kind:"question",body:"Native confirm fixture"}});
  await mobPage.locator("#owner-inbox-panel").getByRole("combobox",{name:"消息待办筛选"}).selectOption("unacked");
  await mobPage.locator("#owner-inbox-panel").getByRole("button",{name:"刷新",exact:true}).click();
  const confirmItem=mobPage.locator("#owner-inbox-panel .memo-item",{hasText:"Native confirm fixture"});
  await confirmItem.waitFor();
  await confirmItem.getByRole("button",{name:"已线下处理",exact:true}).click();
  const dialog=mobPage.locator("dialog[open]");
  await dialog.getByRole("button",{name:"取消",exact:true}).click();
  await confirmItem.waitFor();
  await confirmItem.getByRole("button",{name:"已线下处理",exact:true}).click();
  await dialog.getByRole("button",{name:"确定",exact:true}).click();
  await confirmItem.waitFor({state:"detached"});
  console.log("✔ Native confirmation: paired mobile module loading, cancel and confirm");
  await page.locator('#collab-msg-tabs button[data-tab="all"]').click();
  await mobPage.locator("#owner-inbox-card summary").first().click();
  await mobPage.locator('[data-mob-tab="cards"]').click();
  console.log("✔ Owner inbox actual browser: explicit read, pending reply, paired mobile quote reply");

  const wChip2 = page.locator(".collab-worker-chip", { hasText: "remote-mcp #2" });
  const wakeIdentity=await agentTool("smoke_wake_fixture","exec",{command:"printf WAKE_IDENTITY_FIXTURE"});
  const wakeHandle=wakeIdentity.text.match(/handle=(ch_[a-f0-9]+)/)?.[1];
  assert.ok(wakeHandle,wakeIdentity.text);
  const confirmedIdentity=await agentTool("smoke_wake_fixture","exec",{command:"true",handle:wakeHandle});
  assert.match(confirmedIdentity.text,/worker=remote-mcp#3/);
  // Isolated fake locator has no adapter. The UI must never forge model ACK.
  const bindWake=await fetch(base+"/api/v1/collab/workers/"+encodeURIComponent("remote-mcp#3")+"/locator",{method:"PUT",headers:{Authorization:"Bearer "+admin,"Content-Type":"application/json"},body:JSON.stringify({host_kind:"chatgpt-web",host_locator:"https://chatgpt.com/c/00000000-0000-0000-0000-000000000002"})});
  assert.ok(bindWake.ok,await bindWake.text());
  const wakeChip=page.locator(".collab-worker-chip",{hasText:"remote-mcp #3"});
  const wakeButton=wakeChip.getByRole("button",{name:"测试唤醒",exact:true});
  await page.waitForFunction(()=>[...document.querySelectorAll(".collab-worker-chip")].find(e=>e.textContent.includes("remote-mcp #3"))?.querySelector(".collab-w-foot button[title*='真实宿主续接']"));
  const wakeResponse=page.waitForResponse(r=>r.url().endsWith("/api/v1/collab/wake")&&r.ok());
  await wakeButton.click();
  const wake=(await (await wakeResponse).json()).wake;
  assert.equal(wake.state,"manual_notified");
  assert.ok(wake.message_id);
  const listWake=async()=> (await (await fetch(base+"/api/v1/collab/messages?limit=100",{headers:{Authorization:"Bearer "+admin}})).json()).messages;
  let original=(await listWake()).find(m=>m.id===wake.message_id);
  assert.equal(original.state,"queued");assert.ok(!original.acknowledged_at);
  await page.locator(".collab-msg-row",{hasText:original.body}).first().waitFor();
  const secondResponse=page.waitForResponse(r=>r.url().endsWith("/api/v1/collab/wake")&&r.ok());
  await wakeButton.click();
  const second=(await (await secondResponse).json()).wake;
  assert.equal(second.message_id,wake.message_id,"repeat must reuse existing pending mail");
  const receive=await agentTool("smoke_wake_fixture","exec",{capability:"collab",operation:"inbox",handle:wakeHandle,arguments:{message_id:wake.message_id}});
  assert.match(receive.text,new RegExp(wake.message_id));
  const ack=await agentTool("smoke_wake_fixture","exec",{capability:"collab",operation:"ack",handle:wakeHandle,arguments:{message_ids:[wake.message_id]}});
  assert.match(ack.text,/count=1/);
  original=(await listWake()).find(m=>m.id===wake.message_id);
  assert.equal(original.state,"acknowledged");assert.ok(original.acknowledged_at);
  console.log("✔ Worker-card test wake: real browser, manual fallback, pending reuse, actual fixture ACK (not a real model)");
  await wChip2.locator(".collab-dismiss-btn").click();
  await wChip2.waitFor({ state: "detached" });

  await page.locator('.nav[data-panel="clients"]').click();
  const collabToggle = page.locator('#agents-wired .ag-exp label', { hasText: "允许与其他 AI 协作传话" }).locator("input[type=checkbox]");
  await collabToggle.uncheck();
  await page.locator('#agents-wired .ag-acc', { hasText: "仅收主人口信" }).waitFor();
  await collabToggle.check();
  await page.locator('#agents-wired .ag-acc', { hasText: "仅收主人口信" }).waitFor({ state: "detached" });

  await page.locator('.nav[data-panel="capabilities"][data-nav-root]').click();
  await page.locator('#resource-tabs [data-view="system"]').click();
  await page.locator('#storage-card:not([hidden])').waitFor();
  assert.match(await page.locator('#storage-summary').textContent(), /总计/);
  await page.locator('#resource-tabs [data-panel="desktop"]').click();
  await page.locator('#desktop-list .row', { hasText: "远程桌面画面临时接管" }).waitFor();
  console.log("✔ C11 Collab UI real browser: shared status tokens, explicit owner ACK and reply, badge dismiss, storage & Glass cards");

  if (process.env.MAGTERM_SCREENSHOT_DIR) {
    await page.waitForTimeout(250);
    await page.screenshot({ path: `${process.env.MAGTERM_SCREENSHOT_DIR}/magterm-desktop-qr.png` });
    await mobPage.screenshot({ path: `${process.env.MAGTERM_SCREENSHOT_DIR}/magterm-iphone-pwa.png`, fullPage: true });
  }
  await mobCtx.close();
  console.log("✔ Mobile Remote real browser: QR SVG rendered, iPhone TLS tokenless pairing succeeded, desktop SSE updated");

  assert.deepEqual(errors, [], "unexpected browser JS errors: " + errors.join("; "));
  console.log("✔ browser UI smoke passed (5-step wizard, #pk_ embedded relay, no-SSH polymorphic invite, topology tree, nearby pairing controls, 0 JS errors)");
} finally {
  if (browser) await browser.close().catch(() => {});
  try { srv.kill("SIGTERM"); } catch {}
  try { rmSync(root, { recursive: true, force: true, maxRetries: 5, retryDelay: 60 }); } catch {}
}
