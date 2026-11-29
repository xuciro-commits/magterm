"use strict";
const $=id=>document.getElementById(id);
let token="",me=null,workspaces=[],jobs=[],selected="",offset=0,loading=false,polling=false;
const sessionKey="quickrun.console.session";
function savedToken(){try{return sessionStorage.getItem(sessionKey)||""}catch{return ""}}
function rememberToken(value){try{if(value)sessionStorage.setItem(sessionKey,value);else sessionStorage.removeItem(sessionKey)}catch{/* Storage may be disabled; the current login still works. */}}
const active=j=>["starting","running"].includes(j.state);
const stateLabel=s=>({starting:"启动中",running:"运行中",succeeded:"成功",failed:"失败",cancelled:"已取消",timed_out:"已超时",lost:"已失联"}[s]||s);
function node(tag,text,cls){const n=document.createElement(tag);if(text!==undefined)n.textContent=text;if(cls)n.className=cls;return n}
function showError(e){$("error").textContent=e.message||String(e);$("error").hidden=false}
function clearError(){$("error").hidden=true}
async function api(path,method="GET",body){
 const requestToken=token;let r;try{r=await fetch("/api/v1"+path,{method,headers:{Authorization:"Bearer "+requestToken,"Content-Type":"application/json"},body:body===undefined?undefined:JSON.stringify(body)})}catch(e){throw new Error("本机服务请求失败："+path+"，请刷新或重试。")}
 const v=await r.json();if(!r.ok){if(r.status===401&&me&&token===requestToken)logout();const err=new Error(v.error||("HTTP "+r.status));err.status=r.status;throw err}return v;
}
function panel(name){
 if(name==="clients"&&!me?.admin)return;
 for(const el of document.querySelectorAll(".panel"))el.hidden=el.id!==name;
 for(const el of document.querySelectorAll(".nav"))el.classList.toggle("selected",el.dataset.panel===name);
 clearError();
}
function logout(){rememberToken("");closeEditClient();closeRotate();detailName="";tunnels=[];locals=[];$("runtime-key").value="";$("client-editor").hidden=true;$("client-detail").hidden=true;token="";me=null;selected="";offset=0;$("issued-token").value="";$("issued").hidden=true;$("output").textContent="";$("console").hidden=true;$("login").hidden=false;$("logout").hidden=true;$("identity").textContent="";$("token").value="";}
$("logout").onclick=logout;
async function loginWith(value,restoring=false){
 const form=$("login-form"),button=form.querySelector("button");
 button.disabled=true;$("token").disabled=true;$("login-error").textContent=restoring?"正在恢复本机登录…":"";
 token=value;
 try{
  me=await api("/me");
  rememberToken(value);
  $("token").value="";$("login").hidden=true;$("console").hidden=false;$("logout").hidden=false;$("identity").textContent=me.admin?"本机管理员":me.name;
  for(const el of document.querySelectorAll(".admin-only"))el.hidden=!me.admin;
  $("mcp-url").textContent=location.origin+"/mcp";panel("overview");
 }catch(err){
  if(!restoring||err.status===401||err.status===403)logout();else{token="";me=null}
  $("login-error").textContent=restoring&&err.status!==401&&err.status!==403?"暂时无法恢复登录，请重试或刷新页面。":err.message;
  return;
 }finally{button.disabled=false;$("token").disabled=false}
 try{await refresh()}catch(err){showError(err)}
}
$("login-form").onsubmit=e=>{e.preventDefault();const value=$("token").value.trim();if(value)loginWith(value)};

for(const el of document.querySelectorAll(".nav"))el.onclick=()=>panel(el.dataset.panel);
$("new-job").onclick=()=>panel("overview");
$("refresh").onclick=()=>refresh().catch(showError);
function fillSelect(el){const prev=el.value;el.replaceChildren();if(!workspaces.length){const o=node("option","暂无工作区");o.value="";el.append(o)}for(const w of workspaces){const o=node("option",w.name);o.value=w.name;el.append(o)}if(workspaces.some(w=>w.name===prev))el.value=prev;}
function policy(){const w=workspaces.find(w=>w.name===$("workspace").value);$("mode").options[1].disabled=!w?.shell;if(!w?.shell)$("mode").value="argv";$("policy").textContent=w?("根目录： "+w.root+" · 允许的程序： "+(w.programs||[]).join(", ")+(w.shell?" · 已启用受信任的 Shell":" · Shell 已禁用")):"请先添加工作区。";document.querySelector("#execute-form button").disabled=!w;}
$("workspace").onchange=policy;
$("mode").onchange=()=>{$("command").placeholder=$("mode").value==="shell"?"make test-fast":"[\"git\",\"status\",\"-sb\"]"};
function renderWorkspaces(){fillSelect($("workspace"));fillSelect($("client-workspace"));fillSelect($("edit-client-workspace"));policy();$("workspace-cards").replaceChildren();for(const w of workspaces){const c=node("article");c.append(node("h2",w.name),node("p",w.root),node("span",w.shell?"受信任的 Shell":"仅允许指定程序及参数","tag "+(w.shell?"running":"active")),node("p",(w.programs||[]).join(" · ")||"尚未授权程序"));$("workspace-cards").append(c)}}
function command(j){return j.spec.command||j.spec.argv?.join(" ")||""}
function renderJobs(){ $("stat-active").textContent=jobs.filter(active).length;$("stat-ok").textContent=jobs.filter(j=>j.state==="succeeded").length;$("stat-workspaces").textContent=workspaces.length;$("job-rows").replaceChildren();$("jobs-empty").hidden=jobs.length>0;for(const j of jobs){const tr=node("tr");tr.dataset.job=j.id;tr.tabIndex=0;const cmd=node("td",command(j));cmd.title=command(j);tr.append(cmd,node("td",j.spec.workspace));const state=node("td");state.append(node("span",stateLabel(j.state),"tag "+j.state));tr.append(state,node("td",new Date(j.created).toLocaleString("zh-CN")));const td=node("td"),b=node("button","查看","secondary");b.onclick=e=>{e.stopPropagation();openJob(j.id)};td.append(b);tr.append(td);tr.onclick=()=>openJob(j.id);tr.onkeydown=e=>{if(e.key==="Enter")openJob(j.id)};$("job-rows").append(tr)}}
async function refresh(){if(!me||loading)return;loading=true;try{[workspaces,jobs]=await Promise.all([api("/workspaces"),api("/jobs")]);renderWorkspaces();renderJobs();if(me.admin)await refreshClients();}finally{loading=false}}
const localGuides={gemini:["Gemini","在 Gemini Mac App 中进入自定义关联应用 → 本地 MCP。名称填客户端名称，说明填 QuickRun 本地执行网关，命令粘贴生成的完整命令。点击 Next 并确认授权。"],claude:["Claude Desktop","在 Claude Desktop 的开发者设置中编辑 MCP 配置，将生成的 mcpServers 条目合并到现有配置，然后按客户端要求重新加载。"],codex:["Codex","在 Codex MCP 设置中添加本地命令，或将生成的 TOML 条目合并到 ~/.codex/config.toml。"],cursor:["Cursor","在 Cursor MCP 设置中添加本地 MCP，或将生成的 mcpServers 条目合并到现有 mcp.json。"],vscode:["VS Code","在 VS Code 的 MCP 添加服务器入口选择 Command (stdio)，粘贴生成命令或分别填入程序与参数。"]};
let locals=[];
const geminiSetupFeedback=new Map();
const isLocal=p=>Object.hasOwn(localGuides,p);
function localState(c){return ({revoked:"已撤销",connected:"已连接",running:"执行中",disconnected:"已断开",error:"连接异常",awaiting:"等待客户端接入"})[c.state]||"状态未知"}
function localTag(c){return ["connected","running"].includes(c.state)?"active":c.state==="error"?"failed":c.state==="awaiting"?"running":""}
function copyControl(text,label){const b=node("button",label,"secondary");b.onclick=async()=>{try{await navigator.clipboard.writeText(text);b.textContent="已复制"}catch(e){showError(e)}};return b}
function configFor(c){const n="quickrun-"+c.name,v={command:c.executable,args:c.args};if(c.provider==="codex")return "[mcp_servers."+JSON.stringify(n)+"]\ncommand = "+JSON.stringify(v.command)+"\nargs = "+JSON.stringify(v.args);if(["claude","cursor"].includes(c.provider))return JSON.stringify({mcpServers:{[n]:v}},null,2);return ""}
function renderLocalDetail(c,el){
 const head=node("div",undefined,"card-head"),title=node("div");title.append(node("h2",c.name),node("p",localGuides[c.provider][0]+" · 本地 stdio MCP"));const close=node("button","关闭","quiet");close.onclick=()=>{detailName="";renderTunnelDetail()};head.append(title,close);el.append(head,node("span",localState(c),"tag "+localTag(c)),node("p",c.status_message||""),node("p","在线会话："+(c.session_count||0)+" · 活跃任务："+(c.active_jobs||0)),node("p",c.last_seen?"最近活动："+new Date(c.last_seen).toLocaleString("zh-CN"):"尚未收到此客户端的 MCP 初始化或工具调用。"));
 if(c.revoked)return;
 el.append(node("p",localGuides[c.provider][1]));
 if(c.provider==="gemini"){const block=node("div",undefined,"connection");block.append(node("label","快捷接入（复制命令并打开 Gemini）"));const launch=node("button","复制命令并打开 Gemini","secondary"),check=node("button","检查本地配置","secondary");const msg=node("p",geminiSetupFeedback.get(c.name)||"仅使用 Gemini 自身的配置与授权界面，不写入私有数据库。","hint");const report=t=>{geminiSetupFeedback.set(c.name,t);msg.textContent=t;};launch.onclick=async()=>{try{await navigator.clipboard.writeText(c.command);await api("/integrations/local/"+encodeURIComponent(c.name)+"/open-gemini","POST");report("命令已复制，Gemini 已打开；在本地 MCP 中粘贴，点击 Next 并确认授权。若持续转圈，先刷新列表。")}catch(e){report(e.message||String(e))}};check.onclick=async()=>{try{const v=await api("/integrations/local/"+encodeURIComponent(c.name)+"/gemini-config");report(v.message+(v.count?" 匹配记录："+v.count:""))}catch(e){report(e.message||String(e))}};block.append(launch,check,msg);el.append(block,node("label","手动接入"));}
 const row=node("div",undefined,"connection");row.append(node("label","命令"),node("code",c.command),copyControl(c.command,"复制完整命令"));el.append(row);
 const cfg=configFor(c);if(cfg){const block=node("div",undefined,"connection");block.append(node("label","配置片段（合并，不覆盖原有配置）"),node("pre",cfg),copyControl(cfg,"复制配置"));el.append(block)}
 el.append(node("p","本地执行使用专属授权，不在命令中传输密钥。若宿主应用拒绝访问或网络连接，请遵循其授权流程，不绕过沙箱。","hint"));
}

let provider="chatgpt",tunnelAvailable=false,tunnels=[],detailName="",rotateName="",clientSubmitting=false;
const tunnelState=s=>({ready:"MCP 已发现",awaiting:"隧道在线 · 等待发现",discovery_failed:"工具发现异常",starting:"启动中",connecting:"连接中",stopped:"已停止",revoked:"已撤销",error:"异常"}[s]||s);
function selectProvider(value){provider=value;for(const b of document.querySelectorAll("[data-provider]"))b.classList.toggle("selected",b.dataset.provider===value);const chat=value==="chatgpt",local=isLocal(value);$("local-fields").hidden=!local;$("local-consent").required=local;$("local-guide").textContent=local?localGuides[value][1]:"";$("chatgpt-fields").hidden=!chat;$("tunnel-id").required=chat;$("runtime-key").required=chat;$("tunnel-consent").required=chat;$("client-submit").textContent=chat?"创建并启动隧道":local?"生成接入配置":"签发令牌";$("client-submit").disabled=chat&&!tunnelAvailable;$("client-name").placeholder=chat?"chatgpt-personal":local?value+"-local":"local-mcp";$("issued").hidden=true;}
$("add-client").onclick=()=>{$("client-editor").hidden=false;$("client-form").reset();selectProvider("chatgpt");$("client-name").focus();};
$("cancel-client").onclick=()=>{$("client-editor").hidden=true;$("client-form").reset();$("issued-token").value="";$("issued").hidden=true;};
for(const b of document.querySelectorAll("[data-provider]"))b.onclick=()=>selectProvider(b.dataset.provider);
function closeRotate(){rotateName="";$("rotate-key").value="";$("rotate-card").hidden=true;}
$("rotate-cancel").onclick=closeRotate;
$("rotate-form").onsubmit=async e=>{e.preventDefault();const b=e.target.querySelector("button");b.disabled=true;try{const v=await api("/integrations/chatgpt/"+encodeURIComponent(rotateName)+"/rotate","POST",{runtime_key:$("rotate-key").value.trim()});closeRotate();await refreshClients();if(v.state==="error")showError(new Error(v.message))}catch(err){showError(err)}finally{b.disabled=false}};
function renderTunnelDetail(){
 const t=tunnels.find(x=>x.name===detailName),c=$("client-detail");c.replaceChildren();const local=locals.find(x=>x.name===detailName);c.hidden=!t&&!local;if(local){renderLocalDetail(local,c);return}if(!t)return;
 const head=node("div",undefined,"card-head"),title=node("div");title.append(node("h2",t.name),node("p","ChatGPT · OpenAI 安全 MCP 隧道"));const close=node("button","关闭","quiet");close.onclick=()=>{closeRotate();detailName="";renderTunnelDetail()};head.append(title,close);c.append(head,node("span",tunnelState(t.state),"tag "+(t.state==="ready"?"active":["error","discovery_failed"].includes(t.state)?"failed":"running")),node("p",t.message||""));
 const row=node("div",undefined,"connection"),id=node("code",t.tunnel_id),copy=node("button","复制隧道 ID","secondary");copy.onclick=async()=>{try{await navigator.clipboard.writeText(t.tunnel_id);copy.textContent="已复制"}catch(e){showError(e)}};row.append(node("label","隧道 ID"),id,copy);c.append(row);if(!t.revoked){const rotate=node("button","更新运行时密钥","secondary");rotate.onclick=()=>{rotateName=t.name;$("rotate-name").textContent=t.name;$("rotate-key").value="";$("rotate-card").hidden=false;$("rotate-key").focus()};c.append(rotate)}
 if(t.ready){const h=node("p","已验证隧道健康与控制面轮询。若已有插件，使用原插件；首次连接请选择无额外认证（本地专用令牌由 QuickRun 管理），并确认授权。");c.append(h)}
 const link=node("a","打开 ChatGPT 插件设置 ↗","secondary link-button");link.href="https://chatgpt.com/#settings/Connectors";link.target="_blank";link.rel="noopener noreferrer";c.append(link,node("p","隧道就绪不等同于插件已创建；QuickRun 无法读取你的 ChatGPT 插件列表。","hint"));
}
async function refreshClients(){const [cr,tr,lr]=await Promise.allSettled([api("/clients"),api("/integrations/chatgpt"),api("/integrations/local")]);if(cr.status!=="fulfilled")throw cr.reason;const clients=cr.value;if(lr.status==="fulfilled")locals=lr.value;if(tr.status==="fulfilled"){tunnels=tr.value.tunnels;tunnelAvailable=tr.value.available;}$("tunnel-availability").textContent=tunnelAvailable?"已检测到官方 tunnel-client，可自动启动独立服务。":"未检测到可用的官方客户端。请先安装：brew install openai/tools/tunnel-client";$("client-submit").disabled=clientSubmitting||(provider==="chatgpt"&&!tunnelAvailable);renderClients(clients);renderTunnelDetail();if(tr.status==="rejected"||lr.status==="rejected")throw new Error("部分连接状态读取失败，已保留客户端列表，请重试。");}
let editClientID="";
function closeEditClient(){editClientID="";$("edit-client-card").hidden=true;}
$("edit-client-cancel").onclick=closeEditClient;
$("edit-client-form").onsubmit=async e=>{
 e.preventDefault();const b=e.target.querySelector("button");b.disabled=true;clearError();
 try{await api("/clients/"+encodeURIComponent(editClientID),"PATCH",{label:$("edit-client-label").value.trim(),workspace:$("edit-client-workspace").value});closeEditClient();await refreshClients()}catch(err){showError(err)}finally{b.disabled=false}
};
function renderClients(clients){
 $("client-rows").replaceChildren();$("clients-empty").hidden=clients.length>0;
 for(const c of clients){const t=tunnels.find(x=>x.name===c.name),local=locals.find(x=>x.name===c.name),tr=node("tr");const nameCell=node("td");nameCell.append(node("span",c.label||c.name));if(c.label&&c.label!==c.name)nameCell.append(node("div",c.name,"hint"));tr.append(nameCell,node("td",t?"ChatGPT":local?localGuides[local.provider][0]:"通用 MCP"),node("td",c.workspace));
 const state=node("td"),stateText=t?tunnelState(t.state):local?localState(local):c.revoked?"已撤销":"已授权";state.append(node("span",stateText,"tag "+(c.revoked?"":t?t.state==="ready"?"active":["error","discovery_failed"].includes(t.state)?"failed":"running":local?localTag(local):"active")));tr.append(state);
 const td=node("td",undefined,"client-actions");
 if(!c.revoked){const b=node("button","编辑","secondary");b.onclick=()=>{editClientID=c.name;$("edit-client-id").textContent="内部 ID："+c.name;$("edit-client-label").value=c.label||c.name;fillSelect($("edit-client-workspace"));$("edit-client-workspace").value=c.workspace;$("edit-client-card").hidden=false;$("edit-client-label").focus()};td.append(b)}
 if(local){const detail=node("button","接入配置","secondary");detail.onclick=()=>{detailName=c.name;renderTunnelDetail()};td.append(detail)}
 if(t){const detail=node("button","连接详情","secondary");detail.onclick=()=>{detailName=c.name;renderTunnelDetail()};td.append(detail);if(!c.revoked){const action=t.enabled?"stop":"start";const b=node("button",action==="stop"?"停止":"启动","secondary");b.onclick=async()=>{b.disabled=true;try{const v=await api("/integrations/chatgpt/"+encodeURIComponent(c.name)+"/"+action,"POST");if(v.state==="error")throw new Error(v.message);await refreshClients()}catch(e){showError(e)}finally{b.disabled=false}};td.append(b);if(t.enabled&&t.state==="error"){const retry=node("button","重试启动","secondary");retry.onclick=async()=>{try{await api("/integrations/chatgpt/"+encodeURIComponent(c.name)+"/start","POST");await refreshClients()}catch(e){showError(e)}};td.append(retry)}}}
 if(c.revoked&&t?.state==="error"){const retry=node("button","重试停止","danger");retry.onclick=async()=>{try{await api("/clients/"+encodeURIComponent(c.name)+"/revoke","POST");await refreshClients()}catch(e){showError(e)}};td.append(retry)}
 if(!c.revoked){const b=node("button","撤销","danger");b.onclick=async()=>{if(!confirm("确定撤销此客户端授权、停止其隧道并取消活跃任务吗？"))return;try{await api("/clients/"+encodeURIComponent(c.name)+"/revoke","POST");await refreshClients()}catch(e){showError(e)}};td.append(b)}
 const del=node("button","删除","danger");del.onclick=async()=>{if(!confirm("确定删除此客户端？将撤销授权、停止隧道并取消活跃任务；历史记录保留。"))return;try{await api("/clients/"+encodeURIComponent(c.name),"DELETE");if(detailName===c.name){detailName="";closeRotate()}if(editClientID===c.name)closeEditClient();await refreshClients()}catch(e){showError(e)}};td.append(del);
 tr.append(td);$("client-rows").append(tr)}
}
$("client-form").onsubmit=async e=>{e.preventDefault();clearError();const b=$("client-submit");clientSubmitting=true;b.disabled=true;try{const payload={name:$("client-name").value.trim(),workspace:$("client-workspace").value};if(provider==="chatgpt"){payload.tunnel_id=$("tunnel-id").value.trim();payload.runtime_key=$("runtime-key").value.trim();const v=await api("/integrations/chatgpt","POST",payload);$("runtime-key").value="";$("client-form").reset();$("client-editor").hidden=true;detailName=v.name;await refreshClients();if(v.state==="error")showError(new Error(v.message))}else if(isLocal(provider)){payload.provider=provider;const v=await api("/integrations/local","POST",payload);$("client-form").reset();$("client-editor").hidden=true;detailName=v.name;await refreshClients()}else{const v=await api("/clients","POST",payload);$("issued-token").value=v.token;$("issued").hidden=false;$("client-name").value="";await refreshClients()}}catch(err){showError(err)}finally{clientSubmitting=false;b.disabled=provider==="chatgpt"&&!tunnelAvailable}};

$("workspace-form").onsubmit=async e=>{e.preventDefault();clearError();try{await api("/workspaces","POST",{name:$("ws-name").value.trim(),root:$("ws-root").value.trim(),shell:$("ws-shell").checked,programs:$("ws-programs").value.split(",").map(x=>x.trim()).filter(Boolean)});e.target.reset();await refresh()}catch(err){showError(err)}};
$("copy-token").onclick=async()=>{try{await navigator.clipboard.writeText($("issued-token").value);$("copy-token").textContent="已复制"}catch(e){$("issued-token").select()}};
$("execute-form").onsubmit=async e=>{e.preventDefault();clearError();const b=e.target.querySelector("button");b.disabled=true;try{const spec={workspace:$("workspace").value,cwd:$("cwd").value,timeout_s:Number($("timeout").value)};if($("mode").value==="shell"){spec.command=$("command").value}else{spec.argv=JSON.parse($("command").value);if(!Array.isArray(spec.argv)||spec.argv.some(x=>typeof x!=="string"))throw new Error("请输入由字符串组成的 JSON 数组。")}const j=await api("/jobs","POST",spec);await refresh();await openJob(j.id)}catch(err){showError(err)}finally{policy()}};
async function openJob(id){selected=id;offset=0;$("output").textContent="";$("log-note").textContent="";$("detail").hidden=false;panel("jobs");await loadLog().catch(showError);}
async function loadLog(){if(!selected||polling||!me)return;polling=true;const id=selected;try{const v=await api("/jobs/"+id+"/logs?offset="+offset);if(id!==selected)return;const j=v.job;offset=v.offset;$("detail-title").textContent=command(j);$("detail-meta").textContent=j.id+" · "+j.actor+" · "+stateLabel(j.state)+(j.exit_code!==undefined?" · 退出码 "+j.exit_code:"");$("stop-job").hidden=!active(j);$("output").textContent=($("output").textContent+v.text).slice(-300000);$("output").scrollTop=$("output").scrollHeight;$("log-note").textContent=(j.error||"")+(j.truncated?" · 日志存储上限为 16 MiB。":"")+(offset>300000?" · 仅显示最近 30 万个字符。":"");}finally{polling=false}}
$("stop-job").onclick=async()=>{try{await api("/jobs/"+selected+"/stop","POST");await loadLog();await refresh()}catch(e){showError(e)}};
setInterval(()=>{if(me){refresh().catch(showError);if(selected&&!$("jobs").hidden)loadLog().catch(showError)}},1500);

const previousSession=savedToken();if(previousSession)loginWith(previousSession,true);
