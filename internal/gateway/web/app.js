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
function logout(){token="";me=null;selected="";offset=0;$("issued-token").value="";$("issued").hidden=true;$("output").textContent="";$("console").hidden=true;$("login").hidden=false;$("logout").hidden=true;$("identity").textContent="";$("token").value="";}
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
async function refresh(){if(!me||loading)return;loading=true;try{[workspaces,jobs]=await Promise.all([api("/workspaces"),api("/jobs")]);renderWorkspaces();renderJobs();if(me.admin)renderClients(await api("/clients"));}finally{loading=false}}
function renderClients(clients){$("client-rows").replaceChildren();$("clients-empty").hidden=clients.length>0;for(const c of clients){const tr=node("tr");tr.append(node("td",c.name),node("td",c.workspace));const state=node("td");state.append(node("span",c.revoked?"已撤销":"有效","tag "+(c.revoked?"":"active")));tr.append(state);const td=node("td");if(!c.revoked){const b=node("button","撤销","danger");b.onclick=async()=>{if(!confirm("确定撤销此令牌并取消其运行中的任务吗？"))return;try{await api("/clients/"+encodeURIComponent(c.name),"DELETE");await refresh()}catch(e){showError(e)}};td.append(b)}tr.append(td);$("client-rows").append(tr)}}
$("workspace-form").onsubmit=async e=>{e.preventDefault();clearError();try{await api("/workspaces","POST",{name:$("ws-name").value.trim(),root:$("ws-root").value.trim(),shell:$("ws-shell").checked,programs:$("ws-programs").value.split(",").map(x=>x.trim()).filter(Boolean)});e.target.reset();await refresh()}catch(err){showError(err)}};
$("client-form").onsubmit=async e=>{e.preventDefault();clearError();try{const v=await api("/clients","POST",{name:$("client-name").value.trim(),workspace:$("client-workspace").value});$("issued-token").value=v.token;$("issued").hidden=false;$("client-name").value="";await refresh()}catch(err){showError(err)}};
$("copy-token").onclick=async()=>{try{await navigator.clipboard.writeText($("issued-token").value);$("copy-token").textContent="已复制"}catch(e){$("issued-token").select()}};
$("execute-form").onsubmit=async e=>{e.preventDefault();clearError();const b=e.target.querySelector("button");b.disabled=true;try{const spec={workspace:$("workspace").value,cwd:$("cwd").value,timeout_s:Number($("timeout").value)};if($("mode").value==="shell"){spec.command=$("command").value}else{spec.argv=JSON.parse($("command").value);if(!Array.isArray(spec.argv)||spec.argv.some(x=>typeof x!=="string"))throw new Error("请输入由字符串组成的 JSON 数组。")}const j=await api("/jobs","POST",spec);await refresh();await openJob(j.id)}catch(err){showError(err)}finally{policy()}};
async function openJob(id){selected=id;offset=0;$("output").textContent="";$("log-note").textContent="";$("detail").hidden=false;panel("jobs");await loadLog().catch(showError);}
async function loadLog(){if(!selected||polling||!me)return;polling=true;const id=selected;try{const v=await api("/jobs/"+id+"/logs?offset="+offset);if(id!==selected)return;const j=v.job;offset=v.offset;$("detail-title").textContent=command(j);$("detail-meta").textContent=j.id+" · "+j.actor+" · "+stateLabel(j.state)+(j.exit_code!==undefined?" · 退出码 "+j.exit_code:"");$("stop-job").hidden=!active(j);$("output").textContent=($("output").textContent+v.text).slice(-300000);$("output").scrollTop=$("output").scrollHeight;$("log-note").textContent=(j.error||"")+(j.truncated?" · 日志存储上限为 16 MiB。":"")+(offset>300000?" · 仅显示最近 30 万个字符。":"");}finally{polling=false}}
$("stop-job").onclick=async()=>{try{await api("/jobs/"+selected+"/stop","POST");await loadLog();await refresh()}catch(e){showError(e)}};
setInterval(()=>{if(me){refresh().catch(showError);if(selected&&!$("jobs").hidden)loadLog().catch(showError)}},1500);
