"use strict";
const $=id=>document.getElementById(id);
let token="",me=null,workspaces=[],jobs=[],selected="",offset=0,loading=false,polling=false;
const active=j=>["starting","running"].includes(j.state);
const stateLabel=s=>({starting:"启动中",running:"运行中",succeeded:"成功",failed:"失败",cancelled:"已取消",timed_out:"已超时",lost:"已失联"}[s]||s);
function node(tag,text,cls){const n=document.createElement(tag);if(text!==undefined)n.textContent=text;if(cls)n.className=cls;return n}
function showError(e){$("error").textContent=e.message||String(e);$("error").hidden=false}
function clearError(){$("error").hidden=true}
async function api(path,method="GET",body){
 const r=await fetch("/api/v1"+path,{method,headers:{Authorization:"Bearer "+token,"Content-Type":"application/json"},body:body===undefined?undefined:JSON.stringify(body)});
 const v=await r.json();if(!r.ok){if(r.status===401&&me)logout();throw new Error(v.error||("HTTP "+r.status))}return v;
}
function panel(name){
 if(name==="clients"&&!me?.admin)return;
 for(const el of document.querySelectorAll(".panel"))el.hidden=el.id!==name;
 for(const el of document.querySelectorAll(".nav"))el.classList.toggle("selected",el.dataset.panel===name);
 clearError();
}
function logout(){closeRotate();detailName="";tunnels=[];$("runtime-key").value="";$("client-editor").hidden=true;$("client-detail").hidden=true;token="";me=null;selected="";offset=0;$("issued-token").value="";$("issued").hidden=true;$("output").textContent="";$("console").hidden=true;$("login").hidden=false;$("logout").hidden=true;$("identity").textContent="";$("token").value="";}
$("logout").onclick=logout;
$("login-form").onsubmit=async e=>{e.preventDefault();$("login-error").textContent="";token=$("token").value.trim();try{me=await api("/me");$("token").value="";$("login").hidden=true;$("console").hidden=false;$("logout").hidden=false;$("identity").textContent=me.admin?"本机管理员":me.name;for(const el of document.querySelectorAll(".admin-only"))el.hidden=!me.admin;$("mcp-url").textContent=location.origin+"/mcp";panel("overview");await refresh()}catch(err){logout();$("login-error").textContent=err.message}};
for(const el of document.querySelectorAll(".nav"))el.onclick=()=>panel(el.dataset.panel);
$("new-job").onclick=()=>panel("overview");
$("refresh").onclick=()=>refresh().catch(showError);
function fillSelect(el){const prev=el.value;el.replaceChildren();if(!workspaces.length){const o=node("option","暂无工作区");o.value="";el.append(o)}for(const w of workspaces){const o=node("option",w.name);o.value=w.name;el.append(o)}if(workspaces.some(w=>w.name===prev))el.value=prev;}
function policy(){const w=workspaces.find(w=>w.name===$("workspace").value);$("mode").options[1].disabled=!w?.shell;if(!w?.shell)$("mode").value="argv";$("policy").textContent=w?("根目录： "+w.root+" · 允许的程序： "+(w.programs||[]).join(", ")+(w.shell?" · 已启用受信任的 Shell":" · Shell 已禁用")):"请先添加工作区。";document.querySelector("#execute-form button").disabled=!w;}
$("workspace").onchange=policy;
$("mode").onchange=()=>{$("command").placeholder=$("mode").value==="shell"?"make test-fast":"[\"git\",\"status\",\"-sb\"]"};
function renderWorkspaces(){fillSelect($("workspace"));fillSelect($("client-workspace"));policy();$("workspace-cards").replaceChildren();for(const w of workspaces){const c=node("article");c.append(node("h2",w.name),node("p",w.root),node("span",w.shell?"受信任的 Shell":"仅允许指定程序及参数","tag "+(w.shell?"running":"active")),node("p",(w.programs||[]).join(" · ")||"尚未授权程序"));$("workspace-cards").append(c)}}
function command(j){return j.spec.command||j.spec.argv?.join(" ")||""}
function renderJobs(){ $("stat-active").textContent=jobs.filter(active).length;$("stat-ok").textContent=jobs.filter(j=>j.state==="succeeded").length;$("stat-workspaces").textContent=workspaces.length;$("job-rows").replaceChildren();$("jobs-empty").hidden=jobs.length>0;for(const j of jobs){const tr=node("tr");tr.dataset.job=j.id;tr.tabIndex=0;const cmd=node("td",command(j));cmd.title=command(j);tr.append(cmd,node("td",j.spec.workspace));const state=node("td");state.append(node("span",stateLabel(j.state),"tag "+j.state));tr.append(state,node("td",new Date(j.created).toLocaleString("zh-CN")));const td=node("td"),b=node("button","查看","secondary");b.onclick=e=>{e.stopPropagation();openJob(j.id)};td.append(b);tr.append(td);tr.onclick=()=>openJob(j.id);tr.onkeydown=e=>{if(e.key==="Enter")openJob(j.id)};$("job-rows").append(tr)}}
async function refresh(){if(!me||loading)return;loading=true;try{[workspaces,jobs]=await Promise.all([api("/workspaces"),api("/jobs")]);renderWorkspaces();renderJobs();if(me.admin)await refreshClients();}finally{loading=false}}
let provider="chatgpt",tunnelAvailable=false,tunnels=[],detailName="",rotateName="",clientSubmitting=false;
const tunnelState=s=>({ready:"隧道已就绪",starting:"启动中",connecting:"连接中",stopped:"已停止",revoked:"已撤销",error:"异常"}[s]||s);
function selectProvider(value){provider=value;for(const b of document.querySelectorAll("[data-provider]"))b.classList.toggle("selected",b.dataset.provider===value);const chat=value==="chatgpt";$("chatgpt-fields").hidden=!chat;$("tunnel-id").required=chat;$("runtime-key").required=chat;$("tunnel-consent").required=chat;$("client-submit").textContent=chat?"创建并启动隧道":"签发令牌";$("client-submit").disabled=chat&&!tunnelAvailable;$("client-name").placeholder=chat?"chatgpt-personal":"local-mcp";$("issued").hidden=true;}
$("add-client").onclick=()=>{$("client-editor").hidden=false;$("client-form").reset();selectProvider("chatgpt");$("client-name").focus();};
$("cancel-client").onclick=()=>{$("client-editor").hidden=true;$("client-form").reset();$("issued-token").value="";$("issued").hidden=true;};
for(const b of document.querySelectorAll("[data-provider]"))b.onclick=()=>selectProvider(b.dataset.provider);
function closeRotate(){rotateName="";$("rotate-key").value="";$("rotate-card").hidden=true;}
$("rotate-cancel").onclick=closeRotate;
$("rotate-form").onsubmit=async e=>{e.preventDefault();const b=e.target.querySelector("button");b.disabled=true;try{const v=await api("/integrations/chatgpt/"+encodeURIComponent(rotateName)+"/rotate","POST",{runtime_key:$("rotate-key").value.trim()});closeRotate();await refreshClients();if(v.state==="error")showError(new Error(v.message))}catch(err){showError(err)}finally{b.disabled=false}};
function renderTunnelDetail(){
 const t=tunnels.find(x=>x.name===detailName),c=$("client-detail");c.replaceChildren();c.hidden=!t;if(!t)return;
 const head=node("div",undefined,"card-head"),title=node("div");title.append(node("h2",t.name),node("p","ChatGPT · OpenAI 安全 MCP 隧道"));const close=node("button","关闭","quiet");close.onclick=()=>{closeRotate();detailName="";renderTunnelDetail()};head.append(title,close);c.append(head,node("span",tunnelState(t.state),"tag "+(t.ready?"active":t.state==="error"?"failed":"running")),node("p",t.message||""));
 const row=node("div",undefined,"connection"),id=node("code",t.tunnel_id),copy=node("button","复制隧道 ID","secondary");copy.onclick=async()=>{try{await navigator.clipboard.writeText(t.tunnel_id);copy.textContent="已复制"}catch(e){showError(e)}};row.append(node("label","隧道 ID"),id,copy);c.append(row);if(!t.revoked){const rotate=node("button","更新运行时密钥","secondary");rotate.onclick=()=>{rotateName=t.name;$("rotate-name").textContent=t.name;$("rotate-key").value="";$("rotate-card").hidden=false;$("rotate-key").focus()};c.append(rotate)}
 if(t.ready){const h=node("p","已验证官方健康检查与控制面轮询。若尚未创建插件，请在 ChatGPT 中手动完成首次连接。");c.append(h)}
 const link=node("a","打开 ChatGPT 插件设置 ↗","secondary link-button");link.href="https://chatgpt.com/#settings/Connectors";link.target="_blank";link.rel="noopener noreferrer";c.append(link,node("p","隧道就绪不等同于插件已创建；QuickRun 无法读取你的 ChatGPT 插件列表。","hint"));
}
async function refreshClients(){const [clients,info]=await Promise.all([api("/clients"),api("/integrations/chatgpt")]);tunnels=info.tunnels;tunnelAvailable=info.available;$("tunnel-availability").textContent=tunnelAvailable?"已检测到官方 tunnel-client，可自动启动独立服务。":"未检测到可用的官方客户端。请先安装：brew install openai/tools/tunnel-client";$("client-submit").disabled=clientSubmitting||(provider==="chatgpt"&&!tunnelAvailable);renderClients(clients);renderTunnelDetail();}
function renderClients(clients){
 $("client-rows").replaceChildren();$("clients-empty").hidden=clients.length>0;
 for(const c of clients){const t=tunnels.find(x=>x.name===c.name),tr=node("tr");tr.append(node("td",c.name),node("td",t?"ChatGPT":"通用 MCP"),node("td",c.workspace));
 const state=node("td"),stateText=t?tunnelState(t.state):c.revoked?"已撤销":"已授权";state.append(node("span",stateText,"tag "+(c.revoked?"":t?t.ready?"active":t.state==="error"?"failed":"running":"active")));tr.append(state);
 const td=node("td",undefined,"client-actions");
 if(t){const detail=node("button","连接详情","secondary");detail.onclick=()=>{detailName=c.name;renderTunnelDetail()};td.append(detail);if(!c.revoked){const action=t.enabled?"stop":"start";const b=node("button",action==="stop"?"停止":"启动","secondary");b.onclick=async()=>{b.disabled=true;try{const v=await api("/integrations/chatgpt/"+encodeURIComponent(c.name)+"/"+action,"POST");if(v.state==="error")throw new Error(v.message);await refreshClients()}catch(e){showError(e)}finally{b.disabled=false}};td.append(b);if(t.enabled&&t.state==="error"){const retry=node("button","重试启动","secondary");retry.onclick=async()=>{try{await api("/integrations/chatgpt/"+encodeURIComponent(c.name)+"/start","POST");await refreshClients()}catch(e){showError(e)}};td.append(retry)}}}
 if(c.revoked&&t?.state==="error"){const retry=node("button","重试停止","danger");retry.onclick=async()=>{try{await api("/clients/"+encodeURIComponent(c.name),"DELETE");await refreshClients()}catch(e){showError(e)}};td.append(retry)}
 if(!c.revoked){const b=node("button","撤销","danger");b.onclick=async()=>{if(!confirm("确定撤销此客户端授权、停止其隧道并取消活跃任务吗？"))return;try{await api("/clients/"+encodeURIComponent(c.name),"DELETE");await refreshClients()}catch(e){showError(e)}};td.append(b)}
 tr.append(td);$("client-rows").append(tr)}
}
$("client-form").onsubmit=async e=>{e.preventDefault();clearError();const b=$("client-submit");clientSubmitting=true;b.disabled=true;try{const payload={name:$("client-name").value.trim(),workspace:$("client-workspace").value};if(provider==="chatgpt"){payload.tunnel_id=$("tunnel-id").value.trim();payload.runtime_key=$("runtime-key").value.trim();const v=await api("/integrations/chatgpt","POST",payload);$("runtime-key").value="";$("client-form").reset();$("client-editor").hidden=true;detailName=v.name;await refreshClients();if(v.state==="error")showError(new Error(v.message))}else{const v=await api("/clients","POST",payload);$("issued-token").value=v.token;$("issued").hidden=false;$("client-name").value="";await refreshClients()}}catch(err){showError(err)}finally{clientSubmitting=false;b.disabled=provider==="chatgpt"&&!tunnelAvailable}};

$("workspace-form").onsubmit=async e=>{e.preventDefault();clearError();try{await api("/workspaces","POST",{name:$("ws-name").value.trim(),root:$("ws-root").value.trim(),shell:$("ws-shell").checked,programs:$("ws-programs").value.split(",").map(x=>x.trim()).filter(Boolean)});e.target.reset();await refresh()}catch(err){showError(err)}};
$("copy-token").onclick=async()=>{try{await navigator.clipboard.writeText($("issued-token").value);$("copy-token").textContent="已复制"}catch(e){$("issued-token").select()}};
$("execute-form").onsubmit=async e=>{e.preventDefault();clearError();const b=e.target.querySelector("button");b.disabled=true;try{const spec={workspace:$("workspace").value,cwd:$("cwd").value,timeout_s:Number($("timeout").value)};if($("mode").value==="shell"){spec.command=$("command").value}else{spec.argv=JSON.parse($("command").value);if(!Array.isArray(spec.argv)||spec.argv.some(x=>typeof x!=="string"))throw new Error("请输入由字符串组成的 JSON 数组。")}const j=await api("/jobs","POST",spec);await refresh();await openJob(j.id)}catch(err){showError(err)}finally{policy()}};
async function openJob(id){selected=id;offset=0;$("output").textContent="";$("log-note").textContent="";$("detail").hidden=false;panel("jobs");await loadLog().catch(showError);}
async function loadLog(){if(!selected||polling||!me)return;polling=true;const id=selected;try{const v=await api("/jobs/"+id+"/logs?offset="+offset);if(id!==selected)return;const j=v.job;offset=v.offset;$("detail-title").textContent=command(j);$("detail-meta").textContent=j.id+" · "+j.actor+" · "+stateLabel(j.state)+(j.exit_code!==undefined?" · 退出码 "+j.exit_code:"");$("stop-job").hidden=!active(j);$("output").textContent=($("output").textContent+v.text).slice(-300000);$("output").scrollTop=$("output").scrollHeight;$("log-note").textContent=(j.error||"")+(j.truncated?" · 日志存储上限为 16 MiB。":"")+(offset>300000?" · 仅显示最近 30 万个字符。":"");}finally{polling=false}}
$("stop-job").onclick=async()=>{try{await api("/jobs/"+selected+"/stop","POST");await loadLog();await refresh()}catch(e){showError(e)}};
setInterval(()=>{if(me){refresh().catch(showError);if(selected&&!$("jobs").hidden)loadLog().catch(showError)}},1500);
