import { spawn, execFileSync } from "node:child_process";
import { mkdtempSync, mkdirSync, rmSync, readFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { createServer } from "node:net";
import { createInterface } from "node:readline";
import assert from "node:assert/strict";

const root=mkdtempSync(join(tmpdir(),"quickrun-smoke-"));
const bin=resolve("bin/quickrun");
const a=join(root,"alpha"),b=join(root,"beta");mkdirSync(a);mkdirSync(b);
const listener=createServer();await new Promise(r=>listener.listen(0,"127.0.0.1",r));
const port=listener.address().port;await new Promise(r=>listener.close(r));
const base="http://127.0.0.1:"+port;
const env={...process.env,QUICKRUN_HOME:join(root,"state"),QUICKRUN_URL:base};
delete env.QUICKRUN_TOKEN;
let daemon,adapter,admin,client;
const sleep=ms=>new Promise(r=>setTimeout(r,ms));
async function request(path,{token=admin,method="GET",body,headers={}}={}){
 const res=await fetch(base+path,{method,headers:{Authorization:"Bearer "+(token||""),"Content-Type":"application/json",...headers},body:body===undefined?undefined:JSON.stringify(body)});
 const raw=await res.text();let data;try{data=JSON.parse(raw)}catch{data=raw}return {status:res.status,data};
}
async function ok(path,options){const r=await request(path,options);assert.equal(r.status,200,JSON.stringify(r.data));return r.data;}
async function startDaemon(){
 daemon=spawn(bin,["serve","--addr","127.0.0.1:"+port],{env,stdio:["ignore","ignore","pipe"]});
 daemon.stderr.on("data",x=>process.stderr.write(x));
 for(let i=0;i<100;i++){try{const r=await fetch(base+"/healthz");if(r.ok)return}catch{}if(daemon.exitCode!==null)throw Error("daemon exited");await sleep(50)}throw Error("daemon unavailable");
}
async function stopDaemon(){if(!daemon||daemon.exitCode!==null)return;const d=daemon;d.kill("SIGTERM");for(let i=0;i<80&&d.exitCode===null;i++)await sleep(50);assert.notEqual(d.exitCode,null,"daemon shutdown");daemon=null;}
async function wait(id,token=admin,seconds=15){let j;for(let i=0;i<seconds*10;i++){j=await ok("/api/v1/jobs/"+id,{token});if(!["starting","running"].includes(j.state))return j;await sleep(100)}throw Error("job timeout "+JSON.stringify(j));}
async function start(spec,token=admin){return ok("/api/v1/jobs",{token,method:"POST",body:spec});}
async function mcpRPC(body,token=client){const res=await fetch(base+"/mcp",{method:"POST",headers:{Authorization:"Bearer "+token,"Content-Type":"application/json",Accept:"application/json, text/event-stream","MCP-Protocol-Version":"2025-06-18"},body:JSON.stringify(body)});assert.equal(res.status,200,await res.clone().text());return res.json();}
try{
 await startDaemon();
 admin=readFileSync(join(env.QUICKRUN_HOME,"admin.token"),"utf8").trim();
 assert.equal((await request("/api/v1/jobs",{token:""})).status,401);
 assert.equal((await request("/api/v1/jobs",{headers:{Origin:"https://example.com"}})).status,403);
 await ok("/api/v1/workspaces",{method:"POST",body:{name:"alpha",root:a,shell:false,programs:["printf","sleep"]}});
 await ok("/api/v1/workspaces",{method:"POST",body:{name:"beta",root:b,shell:true,programs:["printf","sleep"]}});
 client=(await ok("/api/v1/clients",{method:"POST",body:{name:"test-client",workspace:"alpha"}})).token;
 assert.equal((await ok("/api/v1/workspaces",{token:client})).length,1);
 assert.equal((await request("/api/v1/jobs",{method:"POST",token:client,body:{workspace:"beta",argv:["printf","bad"]}})).status,403);
 assert.equal((await request("/api/v1/jobs",{method:"POST",token:client,body:{workspace:"alpha",command:"echo bad"}})).status,400);
 assert.equal((await request("/api/v1/jobs",{method:"POST",token:client,body:{workspace:"alpha",cwd:b,argv:["printf","bad"]}})).status,400);
 const r=await start({workspace:"alpha",argv:["printf","quickrun-ok"]},client);assert.equal((await wait(r.id)).state,"succeeded");
 assert.equal((await ok("/api/v1/jobs/"+r.id+"/logs?offset=0",{token:client})).text,"quickrun-ok");
 console.log("PASS authenticated API, scoped policy, real process, persistent log");
 const cli=JSON.parse(execFileSync(bin,["exec","alpha","--","printf","cli-ok"],{env,encoding:"utf8",timeout:10000}));assert.equal(cli.log,"cli-ok");assert.equal(cli.job.state,"succeeded");
 console.log("PASS CLI uses same daemon");
 const init=await mcpRPC({jsonrpc:"2.0",id:1,method:"initialize",params:{protocolVersion:"2025-06-18",capabilities:{},clientInfo:{name:"quickrun-smoke",version:"1"}}});assert.ok(init.result?.serverInfo);
 const list=await mcpRPC({jsonrpc:"2.0",id:2,method:"tools/list",params:{}});assert.ok(list.result?.tools.some(x=>x.name==="run"));
 const call=await mcpRPC({jsonrpc:"2.0",id:3,method:"tools/call",params:{name:"run",arguments:{workspace:"alpha",argv:["printf","http-mcp-ok"]}}});
 assert.ok(!call.result.isError,JSON.stringify(call));assert.equal(JSON.parse(call.result.content[0].text).log,"http-mcp-ok");
 console.log("PASS Streamable HTTP MCP initialize, list, call");
 adapter=spawn(bin,["mcp"],{env:{...env,QUICKRUN_TOKEN:client},stdio:["pipe","pipe","pipe"]});
 adapter.stderr.on("data",x=>process.stderr.write(x));
 const rl=createInterface({input:adapter.stdout});const replies=new Map();
 rl.on("line",l=>{const v=JSON.parse(l);if(replies.has(v.id)){replies.get(v.id)(v);replies.delete(v.id)}});
 function rpc(id,method,params){return new Promise((resolve,reject)=>{const timer=setTimeout(()=>reject(Error("stdio timeout "+method)),12000);replies.set(id,v=>{clearTimeout(timer);resolve(v)});adapter.stdin.write(JSON.stringify({jsonrpc:"2.0",id,method,params})+"\n")})}
 assert.ok((await rpc(1,"initialize",{protocolVersion:"2025-06-18",capabilities:{},clientInfo:{name:"smoke",version:"1"}})).result);
 adapter.stdin.write(JSON.stringify({jsonrpc:"2.0",method:"notifications/initialized"})+"\n");
 assert.ok((await rpc(2,"tools/list",{})).result.tools.length>=6);
 const std=await rpc(3,"tools/call",{name:"run",arguments:{workspace:"alpha",argv:["printf","stdio-ok"]}});assert.equal(JSON.parse(std.result.content[0].text).log,"stdio-ok");
 const pending=await rpc(4,"tools/call",{name:"start",arguments:{workspace:"alpha",argv:["sleep","4"]}});const job=JSON.parse(pending.result.content[0].text);
 adapter.stdin.end();await sleep(150);
 await stopDaemon();await startDaemon();assert.equal((await wait(job.id)).state,"succeeded");
 console.log("PASS stdio MCP, disconnect and daemon restart survival");

 // Real named local MCP connection: emulate the desktop app launching exactly the generated argv.
 const profile=await ok("/api/v1/integrations/local",{method:"POST",body:{name:"gemini-fixture",workspace:"alpha",provider:"gemini"}});
 assert.equal(profile.last_seen,0);assert.equal(profile.state,"awaiting");
 assert.equal(profile.provider,"gemini");assert.equal(profile.executable,bin);
 assert.ok(!JSON.stringify(profile).includes("qr_"));
 assert.equal((await request("/api/v1/integrations/local",{method:"POST",token:client,body:{name:"unauthorized",workspace:"alpha",provider:"gemini"}})).status,403);
 assert.equal((await request("/api/v1/integrations/local",{method:"POST",body:{name:"gemini-fixture",workspace:"alpha",provider:"gemini"}})).status,400);
 const local=spawn(profile.executable,profile.args,{env:{HOME:root,PATH:"/usr/bin:/bin"},stdio:["pipe","pipe","pipe"]});
 adapter=local;const localRL=createInterface({input:local.stdout});const localReplies=new Map();
 local.stderr.on("data",x=>process.stderr.write(x));
 localRL.on("line",l=>{const v=JSON.parse(l);localReplies.get(v.id)?.(v);localReplies.delete(v.id)});
 function localRPC(id,method,params){return new Promise((resolve,reject)=>{const timer=setTimeout(()=>reject(Error("named MCP timeout "+method)),8000);localReplies.set(id,v=>{clearTimeout(timer);resolve(v)});local.stdin.write(JSON.stringify({jsonrpc:"2.0",id,method,params})+"\n")})}
 try{
 assert.ok((await localRPC(11,"initialize",{protocolVersion:"2025-06-18",capabilities:{},clientInfo:{name:"local-host-smoke",version:"1"}})).result);
 local.stdin.write(JSON.stringify({jsonrpc:"2.0",method:"notifications/initialized"})+"\n");
 assert.ok((await localRPC(12,"tools/list",{})).result.tools.some(x=>x.name==="run"));
 const response=await localRPC(13,"tools/call",{name:"run",arguments:{argv:["printf","gemini-local-ok"]}});
 assert.equal(JSON.parse(response.result.content[0].text).log,"gemini-local-ok");
 const denied=await localRPC(14,"tools/call",{name:"run",arguments:{workspace:"beta",argv:["printf","denied"]}});
 assert.ok(denied.error||denied.result?.isError,"cross workspace must fail");
 const localStatus=async(name,state)=>{for(let i=0;i<40;i++){const c=(await ok("/api/v1/integrations/local")).find(x=>x.name===name);if(c?.state===state)return c;await sleep(50)}throw Error("local session state timeout: "+name+" "+state)};
 const connected=await localStatus("gemini-fixture","connected");assert.equal(connected.session_count,1);assert.ok(connected.last_seen>0);
 const busy=await localRPC(140,"tools/call",{name:"start",arguments:{argv:["sleep","2"]}});const busyJob=JSON.parse(busy.result.content[0].text);assert.equal((await localStatus("gemini-fixture","running")).active_jobs,1);await wait(busyJob.id);await localStatus("gemini-fixture","connected");
 assert.equal((await request("/api/v1/clients/gemini-fixture",{method:"PATCH",token:client,body:{label:"bad",workspace:"beta"}})).status,403);
 await ok("/api/v1/clients/gemini-fixture",{method:"PATCH",body:{label:"Gemini 测试",workspace:"beta"}});
 const moved=await localRPC(151,"tools/call",{name:"run",arguments:{argv:["printf","moved-ok"]}});assert.equal(JSON.parse(moved.result.content[0].text).log,"moved-ok");
 const oldScope=await localRPC(152,"tools/call",{name:"run",arguments:{workspace:"alpha",argv:["printf","denied"]}});assert.ok(oldScope.error||oldScope.result?.isError);
 assert.equal((await ok("/api/v1/clients")).find(x=>x.name==="gemini-fixture").label,"Gemini 测试");
 await ok("/api/v1/clients/gemini-fixture/revoke",{method:"POST"});
 const revoked=await localRPC(15,"tools/call",{name:"jobs",arguments:{}});assert.ok(revoked.error||revoked.result?.isError);
 const after=await ok("/api/v1/integrations/local");assert.equal(after.find(x=>x.name==="gemini-fixture").command,"");assert.equal(after.find(x=>x.name==="gemini-fixture").state,"revoked");assert.equal(after.find(x=>x.name==="gemini-fixture").session_count,0);await ok("/api/v1/clients/gemini-fixture",{method:"DELETE"});
 assert.ok(!(await ok("/api/v1/clients")).some(x=>x.name==="gemini-fixture"));
 assert.ok(!(await ok("/api/v1/integrations/local")).some(x=>x.name==="gemini-fixture"));
 assert.equal((await request("/api/v1/integrations/local",{method:"POST",body:{name:"gemini-fixture",workspace:"alpha",provider:"gemini"}})).status,400);
 console.log("PASS edit scope, stable adapter identity, delete and retired identity protection");
 console.log("PASS real named stdio MCP: generated argv, handshake, execution, activity, cross-workspace refusal and revocation");
 }finally{local.stdin.end();local.kill("SIGTERM")}

 // A second real adapter tests a normal EOF and lease recovery after daemon restart.
 const lp=await ok("/api/v1/integrations/local",{method:"POST",body:{name:"lease-fixture",workspace:"alpha",provider:"claude"}});
 const lease=spawn(lp.executable,lp.args,{env:{HOME:root,PATH:"/usr/bin:/bin"},stdio:["pipe","pipe","pipe"]});
 adapter=lease;lease.stderr.on("data",x=>process.stderr.write(x));const lr=createInterface({input:lease.stdout});
 try{
 const initialized=new Promise((resolve,reject)=>{const timer=setTimeout(()=>reject(Error("lease init timeout")),5000);lr.on("line",l=>{let v=JSON.parse(l);if(v.id===21){clearTimeout(timer);resolve(v)}})});
 lease.stdin.write(JSON.stringify({jsonrpc:"2.0",id:21,method:"initialize",params:{protocolVersion:"2025-06-18",capabilities:{},clientInfo:{name:"lease-smoke",version:"1"}}})+"\n");
 assert.ok((await initialized).result);
 lease.stdin.write(JSON.stringify({jsonrpc:"2.0",method:"notifications/initialized"})+"\n");
 async function leaseStatus(state){for(let i=0;i<50;i++){const c=(await ok("/api/v1/integrations/local")).find(x=>x.name==="lease-fixture");if(c?.state===state)return c;await sleep(50)}throw Error("lease state "+state)}
 const first=await leaseStatus("connected");assert.equal(first.session_count,1);
 await stopDaemon();await startDaemon();await sleep(5200);
 const renewed=await leaseStatus("connected");assert.ok(renewed.last_seen>first.last_seen);
 lease.stdin.end();const disconnected=await leaseStatus("disconnected");assert.equal(disconnected.session_count,0);
 console.log("PASS real local session registration, active job, heartbeat after daemon restart and EOF disconnect");
 }finally{if(lease.exitCode===null)lease.kill("SIGTERM")}

 const cancelled=await start({workspace:"beta",command:"sleep 30 & wait"});await sleep(400);await ok("/api/v1/jobs/"+cancelled.id+"/stop",{method:"POST"});assert.equal((await wait(cancelled.id)).state,"cancelled");
 const timed=await start({workspace:"alpha",argv:["sleep","15"],timeout_s:1});assert.equal((await wait(timed.id)).state,"timed_out");
 const rev=await start({workspace:"alpha",argv:["sleep","20"]},client);await ok("/api/v1/clients/test-client/revoke",{method:"POST"});assert.equal((await request("/api/v1/jobs",{token:client})).status,401);assert.equal((await wait(rev.id)).state,"cancelled");
 console.log("PASS cancellation, deadline and token revocation");
 assert.match(await (await fetch(base+"/")).text(),/QuickRun/);
 assert.match(await (await fetch(base+"/app.js")).text(),/loadLog/);
 console.log("PASS embedded web assets");
 if(process.env.QUICKRUN_PLAYWRIGHT){
 const {createRequire}=await import("node:module");
 const require=createRequire(process.env.QUICKRUN_PLAYWRIGHT);
 const {chromium}=require("@playwright/test");
 const browser=await chromium.launch({executablePath:"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",headless:true});
 try{
  const page=await browser.newPage({viewport:{width:1440,height:900}});
  page.setDefaultTimeout(5000); const errors=[];page.on("pageerror",e=>{errors.push(e.message);console.error("PAGE ERROR",e.message)});
  await page.goto(base);
  await page.locator("#token").fill(admin);
  await page.locator("#login-form button").click();
  await page.locator("#console").waitFor({state:"visible"});
  await page.reload();
  await page.locator("#console").waitFor({state:"visible"});
  assert.equal(await page.locator("#identity").textContent(),"本机管理员");
  assert.equal(await page.locator("#login").isVisible(),false);
  await page.getByRole("button",{name:"退出登录",exact:true}).click();
  await page.reload();
  await page.locator("#login").waitFor({state:"visible"});
  assert.equal(await page.locator("#console").isVisible(),false);
  await page.locator("#token").fill(admin);
  await page.locator("#login-form button").click();
  await page.locator("#console").waitFor({state:"visible"});
  console.log("PASS browser reload restores validated session; logout clears it");
  await page.getByRole("button",{name:"工作区",exact:true}).click();
  await page.locator("#ws-name").fill("web-test");
  await page.locator("#ws-root").fill(a);
  await page.locator("#ws-programs").fill("printf");
  await page.locator("#workspace-form button").click();
  await page.locator("#workspace-cards").getByText("web-test",{exact:true}).waitFor();
  await page.getByRole("button",{name:"客户端与授权",exact:true}).click();
  await page.locator("#add-client").click();
  await page.locator("[data-provider=generic]").click();
  await page.locator("#client-name").fill("web-client");
  await page.locator("#client-workspace").selectOption("web-test");
  await page.locator("#client-form button").click();
  await page.locator("#issued").waitFor({state:"visible"});
  assert.ok((await page.locator("#issued-token").inputValue()).startsWith("qr_"));
  await page.getByRole("button",{name:"总览",exact:true}).click();
  await page.locator("#workspace").selectOption("web-test");
  await page.locator("#command").fill('["printf","web-ui-ok"]');
  await page.locator("#execute-form button").click();
  await page.locator("#output").getByText("web-ui-ok",{exact:true}).waitFor();
  assert.deepEqual(errors,[]);
  console.log("PASS real Chrome Web UI: login, workspace creation, client token, execution and logs");
  await page.getByRole("button",{name:"客户端与授权",exact:true}).click();
  await page.locator("#add-client").click();
  await page.locator("[data-provider=gemini]").click();
  await page.locator("#client-name").fill("gemini-web");
  await page.locator("#client-workspace").selectOption("web-test");
  await page.locator("#local-consent").check();
  await page.locator("#client-submit").click();
  await page.locator("#client-detail").getByText("gemini-web",{exact:true}).waitFor();
  const cmd=await page.locator("#client-detail code").textContent();
  assert.ok(cmd.includes("gemini-web")&&cmd.includes("--client")&&!cmd.includes("qr_"));
  await page.locator("#client-detail").getByText("等待客户端接入",{exact:true}).waitFor();
  await page.locator("#client-detail").getByRole("button",{name:"复制命令并打开 Gemini",exact:true}).waitFor();
  await page.locator("#client-detail").getByRole("button",{name:"检查本地配置",exact:true}).click();
  await page.locator("#client-detail").getByText(/当前数据库未发现匹配的命令|无法读取 Gemini 本地配置|仅 macOS 上支持本地配置检查/).waitFor();
  console.log("PASS real Chrome Gemini local profile: generated command and truthful pending status");
  const geminiRow=page.locator("#client-rows tr").filter({hasText:"gemini-web"});
  await geminiRow.getByRole("button",{name:"编辑",exact:true}).click();
  await page.locator("#edit-client-label").fill("Gemini 网页测试");
  await page.locator("#edit-client-form button.primary").click();
  await geminiRow.getByText("Gemini 网页测试",{exact:true}).waitFor();
  page.once("dialog",d=>d.accept());
  await geminiRow.getByRole("button",{name:"删除",exact:true}).click();
  await geminiRow.waitFor({state:"detached"});
  console.log("PASS real Chrome client edit/delete");



  // UI-only provider simulation: no production credentials or cloud calls.
  await page.getByRole("button",{name:"客户端与授权",exact:true}).click();
  let synthetic=null,submitted=false;
  await page.route("**/api/v1/integrations/chatgpt",async route=>{
   if(route.request().method()==="POST"){
    const body=route.request().postDataJSON();assert.equal(body.workspace,"web-test");assert.equal(body.tunnel_id,"tunnel_test_0123456789abcdef0123456789abcdef");assert.equal(body.runtime_key,"fixture-local-key-not-real");
    synthetic={name:body.name,workspace:body.workspace,tunnel_id:body.tunnel_id,enabled:true,revoked:false,state:"connecting",healthy:true,ready:false,message:"等待控制面"};
    submitted=true;await route.fulfill({json:synthetic});
   }else await route.fulfill({json:{available:true,tunnels:synthetic?[synthetic]:[]}});
  });
  await page.route("**/api/v1/clients",async route=>{const res=await route.fetch();const list=await res.json();if(synthetic)list.push({name:synthetic.name,workspace:synthetic.workspace,revoked:false});await route.fulfill({json:list})});
  await page.locator("#add-client").click();
  await page.locator("[data-provider=chatgpt]").click();
  await page.locator("#client-name").fill("chatgpt-ui");
  await page.locator("#client-workspace").selectOption("web-test");
  await page.locator("#tunnel-id").fill("tunnel_test_0123456789abcdef0123456789abcdef");
  await page.locator("#runtime-key").fill("fixture-local-key-not-real");
  await page.locator("#tunnel-consent").check();
  await page.locator("#client-submit").click();
  await page.locator("#client-detail").getByText("chatgpt-ui",{exact:true}).waitFor();
  assert.ok(submitted);assert.equal(await page.locator("#runtime-key").inputValue(),"");
  synthetic={...synthetic,state:"ready",ready:true,message:"隧道已就绪"};
  await page.locator("#client-detail").getByText("MCP 已发现",{exact:true}).first().waitFor();
  await page.locator("#client-detail").getByRole("link",{name:/打开 ChatGPT 插件设置/}).waitFor();
  await page.locator("#client-detail").getByRole("button",{name:"更新运行时密钥"}).click();
  await page.locator("#rotate-key").fill("fixture-new-local-key");
  await page.waitForTimeout(1700);
  assert.equal(await page.locator("#rotate-key").inputValue(),"fixture-new-local-key");
  await page.locator("#rotate-cancel").click();
  assert.deepEqual(errors,[]);
  console.log("PASS ChatGPT provider UI with simulated cloud lifecycle; no real cloud key used");

 } finally {await browser.close()}
}
 console.log("ALL SMOKE CHECKS PASSED");
}finally{
 if(adapter&&adapter.exitCode===null)adapter.kill();
 if(admin&&daemon&&daemon.exitCode===null){try{for(const j of await ok("/api/v1/jobs"))if(["starting","running"].includes(j.state))await ok("/api/v1/jobs/"+j.id+"/stop",{method:"POST"});for(const j of await ok("/api/v1/jobs"))if(["starting","running"].includes(j.state))await wait(j.id)}catch(e){console.error("cleanup",e.message)}}
 await stopDaemon();rmSync(root,{recursive:true,force:true});
}
