// Isolated browser smoke for the real Agent → Gateway → Terminal route.
import {spawn, execFileSync} from "node:child_process";
import {mkdtempSync, mkdirSync, rmSync} from "node:fs";
import {tmpdir} from "node:os";
import {join,resolve} from "node:path";
import {createServer} from "node:net";
import {createRequire} from "node:module";
import assert from "node:assert/strict";

const require = createRequire(process.env.MAGTERM_PLAYWRIGHT);
const { chromium } = require("@playwright/test");
const root=mkdtempSync(join(tmpdir(),"magterm-routing-"));
const port=await new Promise((ok,fail)=>{const s=createServer();s.on("error",fail);s.listen(0,"127.0.0.1",()=>{const p=s.address().port;s.close(()=>ok(p));});});
const base="http://127.0.0.1:"+port, bin=resolve(process.env.MAGTERM_BIN||"bin/magterm");
const env={...process.env,MAGTERM_HOME:join(root,"state"),MAGTERM_URL:base};delete env.MAGTERM_TOKEN;
const workspace=join(root,"workspace");mkdirSync(workspace);
let daemon,browser;
const sleep=ms=>new Promise(r=>setTimeout(r,ms));
try {
  daemon=spawn(bin,["serve","--addr","127.0.0.1:"+port,"--web","--web-addr","127.0.0.1:0"],{env,stdio:["ignore","ignore","pipe"]});
  for(let i=0;i<100;i++){try{if((await fetch(base+"/healthz")).ok)break;}catch{} await sleep(50);}
  const admin=execFileSync(bin,["token"],{env,encoding:"utf8"}).trim();
  async function call(path,token=admin,body){
    const r=await fetch(base+path,{method:body===undefined?"GET":"POST",headers:{Authorization:"Bearer "+token,"Content-Type":"application/json"},body:body===undefined?undefined:JSON.stringify(body)});
    const data=await r.json();assert.equal(r.status,200,JSON.stringify(data));return data;
  }
  await call("/api/v1/workspaces",admin,{name:"route-demo",root:workspace,shell:true});
  const created=await call("/api/v1/clients",admin,{name:"route-agent",workspace:"route-demo"});
  const token=created.token;assert.ok(token,"client token");
  browser=await chromium.launch({executablePath:"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",headless:true});
  const page=await browser.newPage({viewport:{width:1360,height:880}});page.setDefaultTimeout(8000);
  const errors=[];page.on("pageerror",e=>errors.push(e.message));
  await page.goto(base);await page.locator("#token").fill(admin);await page.locator("#login-form button").click();
  await page.locator('.nav[data-panel="routing"]').click();
  await page.locator("#routing .rt-live").getByText("实时").waitFor();
  const request=call("/api/v1/tools/exec",token,{workspace:"route-demo",command:"sleep 2; printf route-smoke",wait_ms:4000});
  await page.locator("#routing .rt-srcs").getByText("route-agent").waitFor();
  await page.locator("#routing .rt-dsts").getByText("local",{exact:true}).waitFor();
  await page.locator("#routing .rt-flier").first().waitFor({state:"attached"});
  await page.locator("#routing .pkt.held").first().waitFor({state:"attached"});
  await request;
  await page.locator("#routing .rt-ledger").getByText("调用已返回").first().waitFor();
  await page.locator("#routing .pkt.back").first().waitFor({state:"attached"});
  await page.locator("#routing .rt-flier").first().waitFor({state:"detached"});
  assert.equal(errors.length,0,errors.join("\n"));
  await page.locator('.nav[data-panel="clients"]').click();
  assert.equal(await page.locator("#routing").isHidden(),true);
  console.log("PASS: real agent invocation, selected local terminal, outward bird, waiting packet, returned bird, route ledger, navigation, no page errors");
} finally {
  if(browser) await browser.close();
  if(daemon && daemon.exitCode===null){daemon.kill("SIGTERM");await Promise.race([new Promise(r=>daemon.once("exit",r)),sleep(2000)]);if(daemon.exitCode===null)daemon.kill("SIGKILL");}
  rmSync(root,{recursive:true,force:true});
}
