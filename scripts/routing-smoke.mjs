// Isolated browser smoke for the real Agent → Gateway → Terminal route.
import {spawn, execFileSync} from "node:child_process";
import {mkdtempSync, mkdirSync, rmSync, writeFileSync, existsSync} from "node:fs";
import {tmpdir} from "node:os";
import {join,resolve} from "node:path";
import {createServer} from "node:net";
import {createServer as createHTTPServer} from "node:http";
import {createRequire} from "node:module";
import assert from "node:assert/strict";

const require = createRequire(process.env.MAGTERM_PLAYWRIGHT);
const { chromium } = require("@playwright/test");
const root=mkdtempSync(join(tmpdir(),"magterm-routing-"));
const port=await new Promise((ok,fail)=>{const s=createServer();s.on("error",fail);s.listen(0,"127.0.0.1",()=>{const p=s.address().port;s.close(()=>ok(p));});});
const base="http://127.0.0.1:"+port, bin=resolve(process.env.MAGTERM_BIN||"bin/magterm");
const env={...process.env,MAGTERM_HOME:join(root,"state"),MAGTERM_URL:base};delete env.MAGTERM_TOKEN;
const workspace=join(root,"workspace");mkdirSync(workspace);
let daemon,browser,rpcFixture;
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
  const chrome="/Applications/Google Chrome.app/Contents/MacOS/Google Chrome";
  browser=await chromium.launch({...(existsSync(chrome)?{executablePath:chrome}:{}),headless:true});
  const page=await browser.newPage({viewport:{width:1360,height:880}});page.setDefaultTimeout(8000);
  const errors=[];page.on("pageerror",e=>errors.push(e.message));
  // Install before login so automatic startup discovery cannot race the
  // later fixture or depend on live GitHub availability.
  let updateFixture={current:"0.8.9",latest:"0.8.9",state:"idle",can_apply:true,socket_activated:true};
  let checks=0,discoverOnCheck=Infinity;
  await page.route("**/api/v1/update/check",async r=>{
    assert.equal(r.request().method(),"POST");checks++;
    if(checks>=discoverOnCheck&&updateFixture.current!=="0.8.11")updateFixture={...updateFixture,latest:"0.8.11",state:"found"};
    await r.fulfill({status:200,contentType:"application/json",body:JSON.stringify(updateFixture)});
  });
  await page.route("**/api/v1/update",r=>r.fulfill({status:200,contentType:"application/json",body:JSON.stringify(updateFixture)}));
  await page.goto(base);await page.locator("#token").fill(admin);await page.locator("#login-form button").click();
  // Primary destinations remain visible while secondary menus start collapsed.
  await page.locator('.nav[data-panel="clients"]').waitFor();
  assert.equal(await page.locator("#nav-terminal").count(),0);
  assert.equal(await page.locator("#resource-tabs").isHidden(),true);
  assert.equal(await page.locator("#nav-observation").getAttribute("open"),null);
  assert.equal(await page.locator("#agent-fold-btn").getAttribute("aria-expanded"),"false");
  await page.locator('.nav[data-panel="workspaces"][data-nav-root]').click();
  assert.equal(await page.locator("#terminal-nodes").isVisible(),true);
  // Exercise the actual WebView-compatible dialog, with no real privilege grant.
  const sudoButton=page.locator("#node-cards .sudo-toggle").first();
  const sudoDialog=page.locator("#sudo-dialog");
  const sudoCalls=[];
  let sudoFail=true;
  await page.route("**/api/v1/nodes/local/sudo",async route=>{
    const req=route.request(),body=req.postDataJSON();
    sudoCalls.push({method:req.method(),body});
    if(body.enabled&&!body.password)await route.fulfill({status:200,json:{enabled:false,needs_password:true}});
    else if(sudoFail)await route.fulfill({status:400,json:{error:"目标账户未通过管理员身份验证"}});
    else await route.fulfill({status:200,json:{enabled:body.enabled}});
  });
  await sudoButton.click();
  await sudoDialog.waitFor({state:"visible"});
  assert.deepEqual(sudoCalls,[{method:"PUT",body:{enabled:true}}]);
  await page.locator("#sudo-cancel").click();
  assert.equal(await sudoDialog.isVisible(),false);
  assert.equal(sudoCalls.length,1);
  await sudoButton.click();
  await sudoDialog.waitFor({state:"visible"});
  await page.locator("#sudo-password").fill("fixture-only");
  await page.locator("#sudo-confirm").click();
  await page.locator("#sudo-status").getByText("目标账户未通过管理员身份验证").waitFor();
  assert.deepEqual(sudoCalls,[{method:"PUT",body:{enabled:true}},{method:"PUT",body:{enabled:true}},{method:"PUT",body:{enabled:true,password:"fixture-only"}}]);
  assert.equal(await sudoDialog.isVisible(),true);
  sudoFail=false;
  await page.locator("#sudo-confirm").click();
  await sudoDialog.waitFor({state:"hidden"});
  await page.locator("#node-cards .sudo-toggle.on").first().waitFor();
  await page.locator("#node-cards .sudo-toggle.on").first().click();
  await page.waitForFunction(()=>!document.querySelector("#node-cards .sudo-toggle.on"));
  assert.deepEqual(sudoCalls,[{method:"PUT",body:{enabled:true}},{method:"PUT",body:{enabled:true}},{method:"PUT",body:{enabled:true,password:"fixture-only"}},{method:"PUT",body:{enabled:true,password:"fixture-only"}},{method:"PUT",body:{enabled:false}}]);
  await page.unroute("**/api/v1/nodes/local/sudo");
  console.log("PASS: sudo confirmation dialog, cancel, failure, retry and disable; mocked grant only");

  assert.equal(await page.locator("#terminal-directories").isHidden(),true);
  await page.locator("#node-cards").getByRole("button",{name:"高级配置",exact:true}).click();
  assert.equal(await page.locator("#terminal-directories").isVisible(),true);
  assert.equal(await page.locator("#terminal-nodes").isHidden(),true);
  assert.equal(await page.locator("#crumb-title").textContent(),"高级目录配置");
  await page.locator("#device-details-back").click();
  assert.equal(await page.locator("#nav-terminal").count(),0);
  await page.locator('#activity-nav[data-panel="routing"]').click();
  assert.equal(await page.locator("#activity-tabs").isVisible(),true);
  await page.locator("#routing .rt-live").getByText("实时").waitFor();
  const release=join(workspace,"route-release");
  const request=call("/api/v1/tools/exec",token,{workspace:"route-demo",argv:["/bin/sh","-c",'while [ ! -f "$1" ]; do sleep .1; done; printf route-smoke',"sh",release],wait_ms:12000,timeout_s:15});
  await page.locator("#routing .rt-srcs").getByText("route-agent").waitFor();
  await page.locator("#routing .rt-dsts").getByText("local",{exact:true}).waitFor();
  await page.locator("#routing .rt-flier").first().waitFor({state:"attached"});
  await page.waitForFunction(()=>Array.from(document.querySelectorAll("#routing .rt-flier use")).some(n=>n.getAttribute("href")==="/favicon.svg#tern-near"&&n.getBBox().width>0));
  const retained=await page.locator('#routing .rt-srcs [data-name="route-agent"]').elementHandle();
  const priorViewport=page.viewportSize();
  await page.setViewportSize({width:priorViewport.width-60,height:priorViewport.height});
  await page.waitForTimeout(550);
  assert.equal(await retained.evaluate(n=>n.isConnected),true,"unchanged actor card must retain DOM identity during polling and resize");
  await page.setViewportSize(priorViewport);
  await page.locator("#routing .pkt.held").first().waitFor({state:"attached"});
  writeFileSync(release,"");
  await request;
  await page.locator("#routing .rt-ledger").getByText("调用已返回").first().waitFor();
  await page.locator("#routing .pkt.back").first().waitFor({state:"attached"});
  await page.locator("#routing .rt-flier").first().waitFor({state:"detached"});
  assert.equal(errors.length,0,errors.join("\n"));
  await page.locator('.nav[data-panel="clients"]').click();
  assert.equal(await page.locator("#routing").isHidden(),true);
  // Actual resource-library controls, backed by the same authenticated store.
  await page.locator('.nav[data-panel="capabilities"][data-nav-root]').click();
  await page.getByRole("switch",{name:"Cua Driver local 能力绑定",exact:true}).waitFor();
  assert.equal(await page.locator("#cap-advanced").getAttribute("open"),null);
  // Discover an isolated project, not the user's real client configs.
  writeFileSync(join(workspace,".mcp.json"),JSON.stringify({mcpServers:{"discovered-http":{url:"https://example.invalid/mcp"}}}));
  mkdirSync(join(workspace,"skills","discovered-skill"),{recursive:true});
  writeFileSync(join(workspace,"skills","discovered-skill","SKILL.md"),"---\nname: discovered-skill\ndescription: Discovery fixture\n---\nfixture\n");
  await page.locator("#resource-discover-open").click();
  await page.locator("#resource-discover-scope").selectOption("project");
  await page.locator("#resource-discover-workspace").selectOption("route-demo");
  await page.locator("#resource-discover-form button[type=submit]").click();
  await page.getByRole("checkbox",{name:"选择 discovered-http",exact:true}).check();
  await page.getByRole("checkbox",{name:"选择 discovered-skill",exact:true}).check();
  await page.locator("#resource-discover-import").click();
  await page.locator("#resource-discover-list").getByText("mcp · 已导入",{exact:true}).waitFor();
  await page.locator("#resource-discover-list").getByText("skill · 已导入",{exact:true}).waitFor();
  await page.locator("#resource-discover-close").click();
  await page.getByRole("switch",{name:"discovered-http 启用",exact:true}).waitFor();
  assert.equal(await page.getByRole("switch",{name:"discovered-http 启用",exact:true}).getAttribute("aria-checked"),"false");
  const discoveredServers=await call("/api/v1/mcp-servers");
  const discovered=discoveredServers.find(x=>x.name==="discovered-http");
  assert.ok(discovered.source);assert.equal(discovered.agents.length,0);
  const discoveredSkills=await call("/api/v1/skills");
  const ds=discoveredSkills.find(x=>x.entry.frontmatter.name==="discovered-skill");
  assert.ok(ds.source);assert.equal(ds.enabled,false);
  writeFileSync(join(workspace,".mcp.json"),JSON.stringify({mcpServers:{"discovered-http":{url:"https://example.invalid/new-mcp"}}}));
  writeFileSync(join(workspace,"skills","discovered-skill","SKILL.md"),"---\nname: discovered-skill\ndescription: Updated fixture\n---\nnew body\n");
  await page.locator("#resource-discover-open").click();
  await page.locator("#resource-discover-scope").selectOption("project");
  await page.locator("#resource-discover-workspace").selectOption("route-demo");
  await page.locator("#resource-discover-form button[type=submit]").click();
  await page.getByRole("checkbox",{name:"选择 discovered-http",exact:true}).check();
  await page.getByRole("checkbox",{name:"选择 discovered-skill",exact:true}).check();
  page.once("dialog",d=>d.accept());
  await page.locator("#resource-discover-import").click();
  await page.waitForFunction(()=>document.querySelector("#resource-discover-status")?.textContent.includes("已更新"));
  await page.locator("#resource-discover-close").click();
  const updatedMCP=(await call("/api/v1/mcp-servers")).find(x=>x.id===discovered.id);
  const updatedSkill=(await call("/api/v1/skills")).find(x=>x.id===ds.id);
  assert.equal(updatedMCP.revision,2);assert.equal(updatedMCP.endpoint,"https://example.invalid/new-mcp");assert.equal(updatedMCP.enabled,false);
  assert.equal(updatedSkill.revision,2);assert.equal(updatedSkill.enabled,false);assert.notEqual(updatedSkill.entry.uri,ds.entry.uri);
  console.log("PASS: reviewed source update for existing MCP and Skills IDs");
  // History for an imported HTTP MCP retains only origin; rollback requires
  // the operator to reenter the endpoint and keeps the same resource ID.
  const importedRow=page.locator("#mcp-list .cap-item").filter({hasText:"discovered-http"});
  await importedRow.getByRole("button",{name:"详情 ›",exact:true}).click();
  await importedRow.getByRole("button",{name:"历史配置",exact:true}).click();
  await importedRow.getByRole("button",{name:"回退至 r1",exact:true}).click();
  await importedRow.getByLabel("重新填写完整 HTTP 地址").fill("https://example.invalid/mcp");
  page.once("dialog",d=>d.accept());
  await importedRow.getByRole("button",{name:"确认安全回退",exact:true}).click();
  await page.waitForFunction(()=>document.querySelector("#mcp-list")?.textContent.includes("discovered-http")&&!document.querySelector("#mcp-list")?.textContent.includes("确认安全回退"));
  const restored=(await call("/api/v1/mcp-servers")).find(x=>x.id===discovered.id);
  assert.equal(restored.revision,3);assert.equal(restored.endpoint,"https://example.invalid/mcp");assert.equal(restored.enabled,false);assert.equal(restored.has_bearer,undefined);assert.equal(restored.source.digest,"");
  console.log("PASS: imported HTTP safe rollback, identity retained, source divergence marked");

  // Remove these isolated fixtures so the existing resource-library smoke keeps
  // its original one-server assertions.
  for(const p of ["/api/v1/mcp-servers/"+discovered.id,"/api/v1/skills/"+ds.id]){
   const r=await fetch(base+p,{method:"DELETE",headers:{Authorization:"Bearer "+admin}});assert.equal(r.status,200);
  }
  await page.locator("#cap-refresh").click();
  console.log("PASS: explicit project discovery, reviewed import, source tracking and disabled defaults");
  await page.locator("#mcp-add").click();
  await page.locator("#mcp-name").fill("Browser MCP fixture");
  await page.locator("#mcp-command").fill("/usr/bin/true");
  await page.locator("#mcp-form button[type=submit]").click();
  const mcpSwitch=page.getByRole("switch",{name:"Browser MCP fixture 启用",exact:true});
  await mcpSwitch.waitFor();
  assert.equal(await mcpSwitch.getAttribute("aria-checked"),"false");
  await mcpSwitch.click();
  await page.waitForFunction(()=>document.querySelector('[aria-label="Browser MCP fixture 启用"]')?.getAttribute("aria-checked")==="true");
  const mcpGrant=page.getByRole("switch",{name:"Browser MCP fixture 分配给 route-agent",exact:true});
  await mcpGrant.click();
  await page.waitForFunction(()=>document.querySelector('[aria-label="Browser MCP fixture 分配给 route-agent"]')?.getAttribute("aria-checked")==="true");
  const servers=await call("/api/v1/tools/nodes",token,{action:"mcp/list"});
  assert.equal(servers.structured.servers[0].name,"Browser MCP fixture");
  await mcpSwitch.click();
  await page.waitForFunction(()=>document.querySelector('[aria-label="Browser MCP fixture 启用"]')?.getAttribute("aria-checked")==="false");
  // Disabled resource editing is revisioned and does not carry grants forward.
  await page.locator("#mcp-list .cap-item").filter({hasText:"Browser MCP fixture"}).getByRole("button",{name:"详情 ›"}).click().catch(()=>{});
  const editRow=page.locator("#mcp-list .cap-item").filter({hasText:"Browser MCP fixture"});
  await editRow.getByRole("button",{name:"编辑配置",exact:true}).click();
  await page.locator("#mcp-name").fill("Edited MCP fixture");
  await page.locator("#mcp-cwd").fill(workspace);
  await page.locator("#mcp-env").fill(JSON.stringify({FIXTURE_VALUE:"no-return-secret"}));
  await page.locator("#mcp-form button[type=submit]").click();
  const editedSwitch=page.getByRole("switch",{name:"Edited MCP fixture 启用",exact:true});
  await editedSwitch.waitFor();
  assert.equal(await editedSwitch.getAttribute("aria-checked"),"false");
  const edited=(await call("/api/v1/mcp-servers")).find(v=>v.name==="Edited MCP fixture");
  assert.equal(edited.revision,2);assert.equal(edited.cwd,workspace);assert.deepEqual(edited.env_keys,["FIXTURE_VALUE"]);assert.equal(edited.env,undefined);assert.deepEqual(edited.agents,[]);
  console.log("PASS: MCP configuration edit, revision and redacted environment");
  const history=await call("/api/v1/mcp-servers/"+edited.id+"/versions");
  assert.equal(history.length,1);assert.equal(history[0].revision,1);assert.equal(history[0].arg_count,0);
  await page.locator("#mcp-list .cap-item").filter({hasText:"Edited MCP fixture"}).getByRole("button",{name:"历史配置",exact:true}).click();
  await page.locator("#mcp-list .cap-item").filter({hasText:"Edited MCP fixture"}).getByRole("button",{name:"回退至 r1",exact:true}).click();
  page.once("dialog",d=>d.accept());
  await page.locator("#mcp-list .cap-item").filter({hasText:"Edited MCP fixture"}).getByRole("button",{name:"确认安全回退",exact:true}).click();
  await page.getByRole("switch",{name:"Browser MCP fixture 启用",exact:true}).waitFor();
  const rolled=(await call("/api/v1/mcp-servers")).find(v=>v.id===edited.id);
  assert.equal(rolled.revision,3);assert.deepEqual(rolled.agents,[]);assert.equal(rolled.enabled,false);assert.equal(rolled.env_keys,undefined);
  // Preserve the original fixture name for subsequent smoke assertions.
  const response=await fetch(base+"/api/v1/mcp-servers/"+rolled.id,{method:"PATCH",headers:{Authorization:"Bearer "+admin,"Content-Type":"application/json"},body:JSON.stringify({revision:3,name:"Edited MCP fixture",command:"/usr/bin/true"})});
  assert.equal(response.status,200);await page.locator("#cap-refresh").click();
  console.log("PASS: browser MCP history and rollback, grants cleared");

  rpcFixture=createHTTPServer(async(req,res)=>{
    const issuer="http://127.0.0.1:"+rpcFixture.address().port;
    const u=new URL(req.url,issuer);
    const json=x=>{res.writeHead(200,{"Content-Type":"application/json"});res.end(JSON.stringify(x))};
    if(u.pathname==="/.well-known/oauth-protected-resource/oauth-fixture"){json({resource:issuer+"/oauth-fixture",authorization_servers:[issuer]});return}
    if(u.pathname==="/.well-known/oauth-authorization-server"){json({issuer,authorization_endpoint:issuer+"/authorize",token_endpoint:issuer+"/token",code_challenge_methods_supported:["S256"],token_endpoint_auth_methods_supported:["none"]});return}
    if(u.pathname==="/authorize"){
     const cb=new URL(u.searchParams.get("redirect_uri"));cb.searchParams.set("code","browser-fixture");cb.searchParams.set("state",u.searchParams.get("state"));
     res.writeHead(302,{Location:cb.href});res.end();return
    }
    let raw="";for await(const chunk of req)raw+=chunk;
    if(u.pathname==="/token"){const f=new URLSearchParams(raw);assert.equal(f.get("code"),"browser-fixture");assert.ok(f.get("code_verifier"));json({access_token:"browser-fixture-value",token_type:"Bearer",expires_in:120});return}
    if(u.pathname==="/oauth-fixture"&&req.headers.authorization!=="Bearer browser-fixture-value"){res.writeHead(401);res.end();return}

    const m=JSON.parse(raw);
    if(!m.id){res.writeHead(202);res.end();return}
    const reply=result=>{if(!res.destroyed){res.writeHead(200,{"Content-Type":"application/json"});res.end(JSON.stringify({jsonrpc:"2.0",id:m.id,result}))}};
    if(m.method==="initialize")reply({protocolVersion:"2025-06-18",capabilities:{tools:{}},serverInfo:{name:"browser-rpc",version:"1"}});
    else if(m.method==="tools/call"){
      if(m.params.name==="slow"){const timer=setTimeout(()=>reply({content:[{type:"text",text:"unexpected completion"}]}),20000);res.on("close",()=>clearTimeout(timer));return}
      reply({content:[{type:"text",text:"RPC browser result"}],structuredContent:{answer:42}});
    }else reply({tools:[]});
  });
  await new Promise(ok=>rpcFixture.listen(0,"127.0.0.1",ok));
  const rpc=await call("/api/v1/mcp-servers",admin,{name:"UI RPC",transport:"http",endpoint:"http://127.0.0.1:"+rpcFixture.address().port});
  async function put(path,body){const r=await fetch(base+path,{method:"PUT",headers:{Authorization:"Bearer "+admin,"Content-Type":"application/json"},body:JSON.stringify(body)});assert.equal(r.status,200)}
  await put("/api/v1/mcp-servers/"+rpc.id,{enabled:true});await put("/api/v1/mcp-servers/"+rpc.id+"/grant",{actor:"route-agent",enabled:true});
  const completed=await call("/api/v1/tools/exec",token,{capability:rpc.id,operation:"result"});
  assert.equal(completed.native.content[0].text,"RPC browser result");
  const slow=await call("/api/v1/tools/exec",token,{capability:rpc.id,operation:"slow",background:true});
  assert.equal(slow.structured.state,"running");
  await page.locator('.nav[data-panel="workspaces"][data-nav-root]').click();

  await page.locator('#activity-nav').click();
  await page.locator('#activity-tabs [data-panel="jobs"]').click();
  await page.locator("#job-list .row").filter({hasText:"MCP · result"}).getByRole("button",{name:"查看调用"}).click();
  await page.locator("#rpc-result").getByText("RPC browser result",{exact:true}).waitFor();
  assert.match(await page.locator("#rpc-result").textContent(),/"answer": 42/);
  assert.equal(await page.locator("#term-signal-bar").isHidden(),true);
  await page.locator("#job-list .row").filter({hasText:"MCP · slow"}).getByRole("button",{name:"查看调用"}).click();
  await page.locator("#rpc-cancel").click();
  await page.waitForFunction(()=>document.querySelector("#detail-meta")?.textContent.includes("已终止"));
  assert.equal(await page.locator("#rpc-cancel").isHidden(),true);
  await page.locator('.nav[data-panel="capabilities"][data-nav-root]').click();
  console.log("PASS: unified RPC job list, typed result and cancellation controls");
  const issuer="http://127.0.0.1:"+rpcFixture.address().port;
  const oauth=await call("/api/v1/mcp-servers",admin,{name:"Browser OAuth fixture",transport:"http",endpoint:issuer+"/oauth-fixture"});
  await page.locator("#cap-refresh").click();
  const row=page.locator("#mcp-list .cap-item").filter({hasText:"Browser OAuth fixture"});
  await row.getByRole("button",{name:"详情 ›",exact:true}).click();
  await row.getByRole("button",{name:"配置 OAuth",exact:true}).click();
  await row.getByLabel("授权服务器 Issuer").fill(issuer);
  await row.getByLabel("已注册 public client ID").fill("browser-fixture");
  await row.getByRole("button",{name:"生成授权链接"}).click();
  const link=row.getByRole("link",{name:"打开授权页面"});
  await link.waitFor();
  const [popup]=await Promise.all([page.context().waitForEvent("page"),link.click()]);
  await popup.getByText(/授权成功/).waitFor();
  await popup.close();
  await page.locator("#cap-refresh").click();
  await row.getByText("OAuth · 已授权",{exact:true}).waitFor();
  await row.getByRole("switch",{name:"Browser OAuth fixture 启用",exact:true}).click();
  await row.getByRole("switch",{name:"Browser OAuth fixture 分配给 route-agent",exact:true}).click();
  await page.waitForFunction(()=>document.querySelector('[aria-label="Browser OAuth fixture 分配给 route-agent"]')?.getAttribute("aria-checked")==="true");
  const authorized=await call("/api/v1/tools/exec",token,{capability:oauth.id,operation:"result"});
  assert.equal(authorized.native.content[0].text,"RPC browser result");
  page.once("dialog",d=>d.accept());
  await row.getByRole("button",{name:"解除 OAuth",exact:true}).click();
  await row.getByText("OAuth · 未配置",{exact:true}).waitFor();
  assert.equal(await row.getByRole("switch",{name:"Browser OAuth fixture 启用",exact:true}).getAttribute("aria-checked"),"false");
  console.log("PASS: browser OAuth redirect, explicit grant, authenticated RPC and disconnect");
  const runtimeRow=page.locator("#mcp-list .cap-item").filter({hasText:"UI RPC"});
  await runtimeRow.getByRole("button",{name:"详情 ›",exact:true}).click();
  await runtimeRow.getByRole("button",{name:"检查连接",exact:true}).click();
  await runtimeRow.getByText(/空闲复用.*browser-rpc.*MCP 2025-06-18.*配置 1/).waitFor();
  const snapshot=await call("/api/v1/capabilities");
  assert.ok(snapshot.runtime.some(x=>x.resource===rpc.id&&x.server_name==="browser-rpc"&&x.revision==="1"));
  assert.ok(snapshot.runtime.every(x=>x.generation===undefined));
  await runtimeRow.getByRole("switch",{name:"UI RPC 启用",exact:true}).click();
  await runtimeRow.getByText("运行态 · 无活动连接",{exact:true}).waitFor();
  console.log("PASS: shared runtime diagnostics, version and lease invalidation");




  console.log("PASS: MCP registration and assignment through resource library");
  await page.locator('.nav[data-panel="capabilities"][data-view="cli"]').click();
  const gitSwitch=page.getByRole("switch",{name:"Git local 能力绑定",exact:true});
  await gitSwitch.click();
  await page.waitForFunction(()=>document.querySelector('[aria-label="Git local 能力绑定"]')?.getAttribute("aria-checked")==="true");
  await page.locator("#cap-search").fill("Git");
  assert.equal(await page.locator("#cap-list .cap-item").count(),2);
  await page.locator("#cap-search").fill("");
  await page.locator('.nav[data-panel="capabilities"][data-view="agents"]').click();
  const grant=page.getByRole("switch",{name:"route-agent Cua Driver 代理授权",exact:true});
  await grant.click();
  await page.waitForFunction(()=>document.querySelector('[aria-label="route-agent Cua Driver 代理授权"]')?.getAttribute("aria-checked")==="true");
  await page.locator('.nav[data-panel="capabilities"][data-view="compat"]').click();
  // Protocol diagnostics are bridge evidence, not proof of the host cache.
  await page.locator("#cap-compat").getByText("目录指纹未观测",{exact:true}).waitFor();
  const protocol=(await call("/api/v1/tools/nodes",token,{action:"protocol"})).structured.protocol;
  assert.equal(protocol.protocol_version,"1.0");
  assert.match(protocol.expected_catalog_hash,/^sha256:[0-9a-f]{64}$/);
  await call("/api/v1/mcp-observation",token,{method:"tools/list",failed:false,catalog_hash:"sha256:"+"0".repeat(64)});
  await page.locator("#cap-compat").getByText("桥接目录不一致",{exact:true}).waitFor();
  await call("/api/v1/mcp-observation",token,{method:"tools/list",failed:false,catalog_hash:protocol.expected_catalog_hash});
  await page.locator("#cap-compat").getByText("桥接目录一致；宿主缓存未知",{exact:true}).waitFor();
  console.log("PASS: live protocol diagnostic transitions, no false host-cache claim");
  await page.locator("#cap-report-state").selectOption("unsupported");
  await page.locator("#cap-report-note").fill("synthetic UI test; not a real model claim");
  await page.locator("#cap-report-save").click();
  await page.locator("#cap-compat").getByText("未透传 / 不支持",{exact:true}).waitFor();
  await page.locator('.nav[data-panel="capabilities"][data-view="mcp"]').click();
  await page.locator("#cap-list").getByRole("button",{name:"详情 ›",exact:true}).click();
  await page.getByRole("button",{name:"分配给 Agent",exact:true}).click();
  assert.equal(await page.locator("#cap-agent-pane").isVisible(),true);
  assert.equal(errors.length,0,errors.join("\n"));
  await page.locator('.nav[data-view="skills"]').click();
  assert.equal(await page.locator("#crumb-title").textContent(),"技能");
  assert.equal(await page.locator('.nav[data-view="skills"]').getAttribute("aria-current"),"page");
  await page.getByRole("switch",{name:"computer-use 启用",exact:true}).waitFor();
  await page.locator("#skill-list .cap-item").filter({has:page.getByRole("switch",{name:"computer-use 启用",exact:true})}).getByRole("button",{name:"详情 ›",exact:true}).click();
  await page.getByRole("switch",{name:"computer-use 分配给 route-agent",exact:true}).click();
  await page.waitForFunction(()=>document.querySelector('[aria-label="computer-use 分配给 route-agent"]')?.getAttribute("aria-checked")==="true");
  const listed=await call("/api/v1/tools/nodes",token,{action:"skills/list"});
  assert.equal(listed.structured.skills.length,1);
  assert.equal(listed.structured.skills[0].frontmatter.name,"computer-use");
  await page.getByRole("switch",{name:"computer-use 启用",exact:true}).click();
  await page.waitForFunction(()=>document.querySelector('[aria-label="computer-use 启用"]')?.getAttribute("aria-checked")==="false");
  const disabled=await call("/api/v1/tools/nodes",token,{action:"skills/list"});assert.equal(disabled.structured.skills.length,0);
  const importFolder=join(root,"test-skill");mkdirSync(importFolder);
  writeFileSync(join(importFolder,"SKILL.md"),"---\nname: test-skill\ndescription: Browser import fixture\n---\nHello skill\n");
  await page.locator("#skill-folder").setInputFiles(importFolder);
  await page.locator("#skill-import-preview").waitFor({state:"visible"});
  await page.locator("#skill-import-confirm").click();
  await page.getByRole("switch",{name:"test-skill 启用",exact:true}).waitFor();
  assert.equal(await page.getByRole("switch",{name:"test-skill 启用",exact:true}).getAttribute("aria-checked"),"false");
  const skillRow=page.locator("#skill-list .cap-item").filter({hasText:"test-skill"});
  await skillRow.getByRole("button",{name:"详情 ›",exact:true}).click();
  await skillRow.getByRole("switch",{name:"test-skill 分配给 route-agent",exact:true}).click();
  await page.waitForFunction(()=>document.querySelector('[aria-label="test-skill 分配给 route-agent"]')?.getAttribute("aria-checked")==="true");
  writeFileSync(join(importFolder,"SKILL.md"),"---\nname: test-skill\ndescription: Browser update fixture\n---\nNew body\n");
  const chooser=page.waitForEvent("filechooser");
  await skillRow.getByRole("button",{name:"更新技能目录",exact:true}).click();
  await (await chooser).setFiles(importFolder);
  await page.locator("#skill-import-confirm").click();
  await skillRow.getByText("网关共享 · r2",{exact:true}).waitFor();
  assert.equal(await skillRow.getByRole("switch",{name:"test-skill 分配给 route-agent",exact:true}).getAttribute("aria-checked"),"false");
  await skillRow.getByRole("button",{name:"历史版本",exact:true}).click();
  page.once("dialog",d=>d.accept());
  await skillRow.getByRole("button",{name:"回退至 r1",exact:true}).click();
  await skillRow.getByText("网关共享 · r3",{exact:true}).waitFor();
  await skillRow.getByText("Browser import fixture",{exact:true}).waitFor();
  console.log("PASS: in-place skill directory update, history, grant reset and rollback");
  console.log("PASS: collapsed navigation, secondary directories and resource routes");
  console.log("PASS: directory picker, review, import and default-off behavior");
  console.log("PASS: Skills tab, per-agent assignment and enable toggle reflected in actual agent discovery");
  console.log("PASS: library tabs, search, binding switches, per-agent assignment, compatibility report, detail actions, no page errors");
  console.log("PASS: real agent invocation, selected local terminal, outward bird, waiting packet, returned bird, route ledger, navigation, no page errors");
  // Only the update response sequence is controlled: use the real browser
  // code and verify its request method, body and navigation.
  // Startup checks are counted separately; the manual check sequence begins
  // only after the initial response has settled.
  await page.waitForFunction(()=>!document.querySelector("#check-update-btn").disabled);
  const initialChecks=checks;
  assert.ok(initialChecks>=1,"startup update discovery");
  discoverOnCheck=initialChecks+2;
  let historyFailure=false,historyLimit="";
  const historyNotes=[{version:"0.8.11",notes:"## 新增功能\n- 新增发布门禁\n## 技术细节\n- 内部提交信息"},{version:"0.8.10",notes:"## 体验优化\n- 资源版本回退"}];
  await page.route("**/api/v1/update/history?*",async r=>{
   const q=new URL(r.request().url()).searchParams;
   if(q.get("scope")==="upgrade")assert.equal(q.get("target"),"0.8.11");
   else historyLimit=q.get("limit");
   if(historyFailure){await r.fulfill({status:502,contentType:"application/json",body:JSON.stringify({error:"fixture unavailable"})});return}
   await r.fulfill({status:200,contentType:"application/json",body:JSON.stringify({complete:true,releases:historyNotes})});
  });
  await page.locator('.nav[data-panel="gateway"]').click();
  await page.locator("#release-history-open").click();
  await page.locator("#release-history-content").getByText("v0.8.10",{exact:true}).waitFor();
  assert.equal(historyLimit,"10");
  await page.locator("#release-history-limit").selectOption("50");
  await page.waitForFunction(()=>document.querySelector("#release-history-status")?.textContent==="正式版本 · 由新到旧");
  assert.equal(historyLimit,"50");
  await page.locator("#release-history-close").click();
  console.log("PASS: settings release history and range selection");
  let applied=0;
  await page.route("**/api/v1/update/apply",async r=>{
    assert.equal(r.request().method(),"POST");assert.deepEqual(r.request().postDataJSON(),{when:"idle"});applied++;
    updateFixture={...updateFixture,state:"waiting",busy_jobs:1};
    await r.fulfill({status:200,contentType:"application/json",body:JSON.stringify(updateFixture)});
    setTimeout(()=>{updateFixture={current:"0.8.11",latest:"0.8.11",state:"idle",can_apply:true}},250);
  });
  await page.locator("#check-update-btn").waitFor({state:"visible"});
  await page.locator("#check-update-btn").click();
  await page.waitForFunction(()=>!document.querySelector("#check-update-btn").disabled);
  assert.equal(checks,initialChecks+1);
  assert.equal(await page.locator("#update-btn").isHidden(),true);
  await page.locator("#refresh").click();
  await page.locator("#update-btn").waitFor({state:"visible"});
  assert.equal(checks,initialChecks+2);
  console.log("PASS: explicit check even when up to date; refresh discovers new release");
  historyFailure=true;
  await page.locator("#update-btn").click();
  await page.waitForFunction(()=>document.querySelector("#update-history-status")?.textContent==="历史说明暂不可用，已保留目标版本说明。");
  await page.locator("#update-modal-cancel").click();
  historyFailure=false;
  await page.locator("#update-btn").click();
  await page.locator("#update-modal-notes").getByText("v0.8.10",{exact:true}).waitFor();
  await page.locator("#update-modal-notes").getByText("新增发布门禁",{exact:true}).waitFor();
  assert.equal(await page.locator("#update-modal-notes details").getAttribute("open"),null);
  console.log("PASS: cumulative notes, explicit fallback and collapsed technical detail");
  const reloaded=page.waitForEvent("framenavigated",f=>f===page.mainFrame());
  await page.locator("#update-modal-apply").click();
  await reloaded;
  assert.equal(applied,1);
  await page.locator('.nav[data-panel="clients"]').waitFor();
  await page.locator("#update-btn").waitFor({state:"hidden"});
  await page.waitForFunction(()=>!document.querySelector("#check-update-btn").disabled);
  assert.equal(checks,initialChecks+3);
  await page.evaluate(()=>document.dispatchEvent(new Event("magterm:console-open")));
  await page.waitForFunction(()=>!document.querySelector("#check-update-btn").disabled);
  assert.equal(checks,initialChecks+4);
  console.log("PASS: upgrade button sends POST JSON, fast switch reloads same tab and checks on open");

} finally {
  if(browser) await browser.close();
  if(rpcFixture){rpcFixture.closeAllConnections();await new Promise(ok=>rpcFixture.close(ok));}
  if(daemon && daemon.exitCode===null){daemon.kill("SIGTERM");await Promise.race([new Promise(r=>daemon.once("exit",r)),sleep(2000)]);if(daemon.exitCode===null)daemon.kill("SIGKILL");}
  rmSync(root,{recursive:true,force:true});
}
