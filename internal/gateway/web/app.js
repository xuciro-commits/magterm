import {createCollabBoard} from "./modules/collab-board.js";
import {createJobCalls} from "./modules/job-calls.js";
import {createHumanGate} from "./modules/human-gate.js";
import {createUpgrade} from "./modules/upgrade.js";
import {createMobileRemote} from "./modules/mobile-remote.js";
import {createStorage} from "./modules/storage.js";
import {createConnections} from "./modules/connections.js";
import {createCapabilities} from "./modules/capabilities.js";
import {createTopology} from "./modules/topology.js";
import {createTaskView} from "./modules/task-view.js";
import {createDesktopDriver} from "./modules/desktop-driver.js";
import {createMemoPanel} from "./modules/memo-panel.js";
import {refreshCollabBadges} from "./modules/collab-state.js";


import {createAPI} from "./modules/api.js";
import {node} from "./modules/dom.js";

import {sameProjection,createPaintGate,createViewEpoch} from "./modules/projection.js";


// Native full-size content window: leave room for the real macOS window controls.
if (navigator.userAgent.includes("MagtermDesktop/1")) document.documentElement.classList.add("native-desktop");
"use strict";
const $ = id => document.getElementById(id);

let token = "", me = null, activeNode = "local";
let workspaces = [], jobs = [];
let consoleStreamReady = false, consoleEpoch = 0, consoleSections = {};
let lastMetaFetch = 0, nodeFormMode = "reliable_ssh";

const sessionKey = "magterm.console.session";
const themeKey = "magterm.console.theme";
const sideWidthKey = "magterm.console.sidew";

const friendlyNodeName = id => {
  if (id === "*") return "全部电脑";
  if (id === "local") return "这台电脑";
  const found = topologyCtl.fleetNodes().find(x => x.name === id);
  return found?.label || id;
};

/* ==================== THEME, SIDEBAR & TOASTS ==================== */
function applyTheme(t) {
  if (t === "light" || t === "dark") {
    document.documentElement.dataset.theme = t;
    try { localStorage.setItem(themeKey, t); } catch {}
  }
}
try {
  const savedTheme = localStorage.getItem(themeKey);
  if (savedTheme) applyTheme(savedTheme);
  const savedW = Number(localStorage.getItem(sideWidthKey));
  if (savedW >= 176 && savedW <= 320) $("console").style.setProperty("--side-w", savedW + "px");
} catch {}

$("theme-toggle").onclick = () => {
  const cur = document.documentElement.dataset.theme || (matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light");
  applyTheme(cur === "light" ? "dark" : "light");
};

function toggleSidebar() {
  const c = $("console");
  const collapsed = c.classList.toggle("side-collapsed");
  $("side-toggle-top").hidden = !collapsed;
}
$("side-toggle").onclick = toggleSidebar;
$("side-toggle-top").onclick = toggleSidebar;

$("side-edge").addEventListener("pointerdown", e => {
  e.preventDefault();
  const move = ev => {
    const w = Math.max(176, Math.min(320, Math.round(ev.clientX)));
    $("console").style.setProperty("--side-w", w + "px");
    try { localStorage.setItem(sideWidthKey, String(w)); } catch {}
  };
  const up = () => {
    window.removeEventListener("pointermove", move);
    window.removeEventListener("pointerup", up);
  };
  window.addEventListener("pointermove", move);
  window.addEventListener("pointerup", up);
});

function toast(msg) {
  const stack = $("toast-stack");
  if (!stack) return;
  while (stack.children.length >= 2) stack.firstChild.remove();
  const el = node("div", msg, "toast");
  stack.append(el);
  setTimeout(() => el.remove(), 2600);
}

function savedToken() {
  try {
    if (location.hash.startsWith("#token=")) {
      const h = decodeURIComponent(location.hash.slice(7)).trim();
      history.replaceState(null, "", location.pathname + location.search);
      if (h) return h;
    }
    return sessionStorage.getItem(sessionKey) || localStorage.getItem(sessionKey) || "";
  } catch { return ""; }
}
function rememberToken(value) {
  try {
    if (value) {
      sessionStorage.setItem(sessionKey, value);
      localStorage.setItem(sessionKey, value);
    } else {
      sessionStorage.removeItem(sessionKey);
      localStorage.removeItem(sessionKey);
    }
  } catch {}
}

function showError(e) { $("error").textContent = e.message || String(e); $("error").hidden = false; }
function clearError() { $("error").hidden = true; }

function nodePath(path) {
  if (!activeNode || activeNode === "local") return path;
  return path + (path.includes("?") ? "&" : "?") + "node=" + encodeURIComponent(activeNode);
}

const api=createAPI({getToken:()=>token,onUnauthorized:()=>{if(me)logout();}});
const paints=createPaintGate(), jobView=createViewEpoch();

/* ==================== NAVIGATION & BREADCRUMB ==================== */
let currentPanel = "", currentView = "";

function syncNavigation() {
  const navs = [...document.querySelectorAll(".nav[data-panel]")];
  const matching = navs.filter(el => el.dataset.panel === currentPanel);
  const selectedNav = matching.find(el => currentView && el.dataset.view === currentView) || matching.find(el => !el.dataset.view);
  for (const el of navs) {
    const on = el === selectedNav;
    el.classList.toggle("selected", on);
    el.classList.toggle("nav-parent-active", !on && el.dataset.navRoot === "true" && (
      el.dataset.panel === currentPanel ||
      (currentPanel === "desktop" && el.dataset.panel === "capabilities")
    ));
    if (on) el.setAttribute("aria-current", "page"); else el.removeAttribute("aria-current");
  }
  if (!selectedNav) return;
  $("crumb-group").textContent = selectedNav.dataset.group || "日常使用";
  $("crumb-title").textContent = currentPanel === "workspaces" && currentView === "directories" ? "允许访问的文件夹" : (selectedNav.dataset.crumb || selectedNav.textContent.trim());
}

function triggerEnterMotion(el) {
  if (!el || el.hidden) return;
  el.classList.remove("mt-enter");
  void el.offsetWidth;
  el.classList.add("mt-enter");
}

function panel(name, view = "") {
  if (["clients", "gateway", "desktop", "capabilities", "routing", "collab"].includes(name) && !me?.admin) { name = "jobs"; view = ""; }
  if (name === "routing") name = "jobs"; // 走向图已并入命令与终端页
  const prevPanel = currentPanel, prevView = currentView;
  if(prevPanel==="jobs"&&name!=="jobs")taskView.stopJobSSE();
  currentPanel = name;
  currentView = name === "workspaces" ? (view === "directories" ? "directories" : "") : name === "capabilities" ? (view || "skills") : "";
  for (const el of document.querySelectorAll(".panel")) {
    const show = el.id === name || (name === "jobs" && el.id === "routing" && !!me?.admin);
    el.hidden = !show;
    if (show && (prevPanel !== name || prevView !== currentView)) triggerEnterMotion(el);
  }
  const showDirs = name === "workspaces" && currentView === "directories";
  $("terminal-nodes").hidden = showDirs;
  $("terminal-directories").hidden = !showDirs;
  if (name === "capabilities") capabilitiesCtl.selectLibraryTab(currentView);
  if ($("node-switcher-wrap")) $("node-switcher-wrap").hidden = name !== "jobs";
  $("resource-tabs").hidden = !(name === "desktop" || name === "capabilities");
  collab.render();
  if (name === "gateway") { topologyCtl.refreshRelaySettings().catch(showError); mobileRemote.refreshWebPushConfig().catch(() => {}); mobileRemote.refreshMobileRemote().catch(() => {}); }
  syncNavigation();
  clearError();
  if (name === "workspaces" || name === "gateway") {
    if(name==="workspaces"&&!showDirs)topologyCtl.renderNodesMatrix();
    topologyCtl.refreshFleet(true).catch(() => {});
    if (name === "workspaces" && !showDirs) topologyCtl.refreshNodeTelemetry(topologyCtl.selection());
  }
  if (name === "clients") {
    connectionsCtl.renderGrantNodeCheckboxes($("new-grant-nodes"), ["local"]);
    if (me?.admin) connectionsCtl.renderClients(connectionsCtl.clients());
  }
  if ((name === "jobs" || name === "routing" || name === "collab") && me?.admin) collab.refresh().catch(() => {});
  if (name === "desktop") desktopCtl.refreshDesktop().catch(() => {});
  if (name === "capabilities") {
    capabilitiesCtl.refreshCapabilities().catch(showError);
    if (currentView === "system") storageView.refreshStorage().catch(() => {});
  }
  window.magterm?.navigate(name === "jobs" && me?.admin ? "routing" : name);
  if(name==="jobs"&&prevPanel!=="jobs")taskView.resumeJobStream();
}

for (const el of document.querySelectorAll(".nav[data-panel]")) {
  el.onclick = () => panel(el.dataset.panel, el.dataset.view || "");
}
$("daemon-pill").onclick = () => me?.admin ? panel("capabilities", "system") : panel("jobs");
$("goto-desktop-strip").onclick = () => panel("desktop");
if ($("system-check-update-btn")) $("system-check-update-btn").onclick = () => upgradeCtl.checkForUpdates(true).catch(showError);

function syncActiveNodeChrome() {
  const isRemote = activeNode !== "local";
  const info = topologyCtl.fleetNodes().find(n => n.name === activeNode);
  $("active-node-dot").className = "node-dot " + (!info || info.online ? (isRemote ? "remote" : "online") : "offline");
  $("daemon-pill").classList.toggle("is-remote", isRemote);
  $("daemon-label").textContent = isRemote ? ("当前设备 · " + (info?.label || activeNode)) : "本机服务运行中";
  $("ws-layer-node").textContent = activeNode;
  $("remote-context-bar").hidden = !isRemote;
  if (isRemote) {
    $("remote-banner-title").textContent = "当前操控远端节点：" + (info?.label || activeNode);
    $("remote-banner-sub").textContent = (info?.ssh_target || info?.url || "") + (info?.latency_ms ? " · " + info.latency_ms + "ms" : "");
  }
}

function resetTaskView(){
  taskView.resetSelection();
  $("detail").hidden=true;$("output").textContent="";$("term-stdin-input").value="";
  jobs=[];workspaces=[];taskView.renderWorkspaces();taskView.renderJobs();humanGate.updateActivityBadge();
  if(activeNode==="local"&&consoleStreamReady)applyTaskProjection(consoleSections.workspaces,consoleSections.jobs);
  lastMetaFetch=0;
}

async function switchActiveNode(nextNode) {
  const target = nextNode || "local";
  if (target === activeNode) return;
  activeNode = target;
  $("active-node-select").value = activeNode;
  resetTaskView();
  syncActiveNodeChrome();
  topologyCtl.renderNodesMatrix();
  try {
    await refresh(true);
    toast(activeNode === "local" ? "已切回本机 (local)" : ("已切换至节点：" + activeNode));
  } catch (e) { showError(e); }
}
$("active-node-select").onchange = e => switchActiveNode(e.target.value);
$("switch-back-local").onclick = () => switchActiveNode("local");

/* ==================== AUTH & BOOTSTRAP ==================== */
function logout() {
  memoPanel.reset();
  api.reset();paints.clear();topologyCtl.reset();
  upgradeCtl.reset();
  window.magterm?.reset();
  connectionsCtl.stopConnectionEvents(); consoleSections = {}; consoleEpoch++; workspaces=[]; jobs=[]; connectionsCtl.reset();
  rememberToken("");
  lastMetaFetch=0;
  capabilitiesCtl.reset();
  collab.reset();
  for(const id of ["job-list","workspace-cards","agents-wired","agents-unwired","device-tree","node-cards","gateway-cards","routed-device-detail","output","rpc-result"])$(id)?.replaceChildren();
  humanGate.reset();$("term-stdin-input").value="";document.documentElement.classList.remove("is-admin");

  connectionsCtl.closeEditClient();
  connectionsCtl.closeRotate();
  taskView.resetWorkspaceEditor();
  if ($("node-editor-card").open) $("node-editor-card").close();
  taskView.stopJobSSE();
  token = ""; me = null; activeNode = "local"; taskView.resetCursor();
  $("detail").hidden = true;
  $("console").hidden = true;
  $("login").hidden = false;
  $("token").focus();
}
$("logout").onclick = logout;
$("toggle-token-vis").onclick = () => {
  const inp = $("token"), next = inp.type === "password" ? "text" : "password";
  inp.type = next;
  $("toggle-token-vis").textContent = next === "password" ? "显示明文" : "隐藏明文";
};

let browserConsoleStatus = null;
function renderBrowserConsole(status) {
  browserConsoleStatus = status;
  const control = $("web-console-control"), toggle = $("web-console-toggle"), link = $("web-console-link");
  if (!control || !toggle || !link) return;
  control.hidden = !me?.admin || !status;
  toggle.setAttribute("aria-checked", String(!!status?.enabled));
  link.hidden = !status?.enabled || !document.documentElement.classList.contains("native-desktop");
  if (status?.enabled && status.url) link.href = status.url + "/";
}
async function refreshBrowserConsole() {
  if (!me?.admin) return;
  try { renderBrowserConsole(await api("/web-console")); } catch (e) { if (e.status === 404) renderBrowserConsole(null); }
}
$("web-console-toggle")?.addEventListener("click", async () => {
  if (!me?.admin || !browserConsoleStatus) return;
  const button = $("web-console-toggle"); button.disabled = true;
  try {
    const status = await api("/web-console", "PUT", { enabled: !browserConsoleStatus.enabled });
    renderBrowserConsole(status);
    if (!status.enabled && !document.documentElement.classList.contains("native-desktop")) location.replace("about:blank");
  } catch (e) { showError(e); } finally { button.disabled = false; }
});
$("web-console-link")?.addEventListener("click", e => {
  const bridge = window.webkit?.messageHandlers?.magtermOpenBrowser;
  if (bridge) { e.preventDefault(); bridge.postMessage(true); }
});

async function loginWith(value, restoring = false) {
  const form = $("login-form"), button = form.querySelector("button");
  button.disabled = true; $("token").disabled = true;
  $("login-error").textContent = restoring ? "正在恢复会话…" : "";
  api.reset();paints.clear();token = value;
  try {
    me = await api("/me");
    rememberToken(value);
    $("token").value = "";
    $("login").hidden = true;
    $("console").hidden = false;
    $("identity").textContent = me.admin ? "本机管理员" : me.name;
    if (me.version) {
      if ($("version-badge")) $("version-badge").textContent = "v" + me.version;
      if ($("footer-ver")) $("footer-ver").textContent = "v" + me.version;
    }
    const scopedPort = me.scoped_mcp_port || 18781;
    if ($("scoped-mcp-url")) $("scoped-mcp-url").textContent = "127.0.0.1:" + scopedPort + "/mcp";
    for (const el of document.querySelectorAll(".admin-only")) el.hidden = !me.admin;
    document.documentElement.classList.toggle("is-admin", !!me.admin);
    syncActiveNodeChrome();
    panel(me.admin ? "clients" : "jobs");
    if (me.admin) {
      refreshBrowserConsole();
      topologyCtl.refreshRelaySettings().catch(() => {});
      storageView.refreshStorage().catch(() => {});
      connectionsCtl.startConnectionEvents();
      upgradeCtl.checkForUpdates(false).catch(() => {});
      window.magterm?.load(api, panel).then(() => {
        // 走向图并进「命令与终端」页，放在任务列表下方。
        const rt = document.getElementById("routing");
        if (rt) $("jobs").after(rt);
        if (currentPanel === "jobs") panel("jobs");
      }).catch(() => {});
    }
  } catch (err) {
    if (!restoring || err.status === 401 || err.status === 403) logout();
    else { token = ""; me = null; }
    $("login-error").textContent = err.message;
    return;
  } finally {
    button.disabled = false; $("token").disabled = false;
  }
  try {
    await refresh(true);
    if (me?.admin) { collab.refresh().catch(() => {}); capabilitiesCtl.refreshCapabilities().catch(() => {}); desktopCtl.refreshDesktop().catch(() => {}); mobileRemote.refreshWebPushConfig().catch(() => {}); mobileRemote.refreshMobileRemote().catch(() => {}); }
  } catch (err) { showError(err); }
}

$("login-form").onsubmit = e => {
  e.preventDefault();
  const value = $("token").value.trim();
  if (value) loginWith(value);
};
$("refresh").onclick = async () => {
  try {
    await Promise.all([refresh(true), me?.admin ? upgradeCtl.checkForUpdates(true) : Promise.resolve(), me?.admin ? humanGate.refreshGate() : Promise.resolve(), me?.admin ? humanGate.refreshAsks() : Promise.resolve(), me?.admin ? collab.refresh() : Promise.resolve()]);
    if (!me?.admin) toast("状态已刷新");
  } catch (e) { showError(e); }
};
$("refresh-env-btn").onclick = async () => {
  try {
    const r = await api("/env/refresh", "POST");
    toast("已同步登录环境 (" + r.vars + " 项变量)");
  } catch (e) { showError(e); }
};
$("copy-scoped-endpoint").onclick = async () => {
  try {
    await navigator.clipboard.writeText("http://" + $("scoped-mcp-url").textContent);
    toast("已复制受限远程 MCP 地址");
  } catch {}
};

/* ==================== 设备拓扑与接入向导（实现见 modules/topology.js） ==================== */
const topologyCtl=createTopology({api,friendlyNodeName,paints,panel,refresh,resetTaskView,showError,switchActiveNode,syncActiveNodeChrome,toast,connectionsCtl:{clients:(...a)=>connectionsCtl.clients(...a),renderClients:(...a)=>connectionsCtl.renderClients(...a)},humanGate:{sudoBusy:(...a)=>humanGate.sudoBusy(...a),toggleNodeSudo:(...a)=>humanGate.toggleNodeSudo(...a),sudoList:(...a)=>humanGate.sudoList(...a)},mobileRemote:{refreshMobileRemote:(...a)=>mobileRemote.refreshMobileRemote(...a)},taskView:{startNewSession:(...a)=>taskView.startNewSession(...a)},getMe:()=>me,getToken:()=>token,getActiveNode:()=>activeNode,getCurrentPanel:()=>currentPanel,getCurrentView:()=>currentView,getWorkspaces:()=>workspaces,setActiveNode:v=>{activeNode=v;}});

/* ==================== 任务视图（实现见 modules/task-view.js） ==================== */
const taskView=createTaskView({api,clearError,fillSelect:(...a)=>topologyCtl.fillSelect(...a),jobCalls:{clear:(...a)=>jobCalls.clear(...a),show:(...a)=>jobCalls.show(...a)},jobView,nodePath,panel,refresh,showError,toast,getMe:()=>me,getToken:()=>token,getActiveNode:()=>activeNode,getCurrentPanel:()=>currentPanel,getJobs:()=>jobs,getWorkspaces:()=>workspaces});

// 执行记录卡片里的「打开交互终端」：必要时先切到该任务所在节点，再打开原终端视图。
document.addEventListener("magterm:open-job", async e => {
  const d = e.detail || {};
  if (!d.id) return;
  try {
    if (d.node && d.node !== activeNode) await switchActiveNode(d.node);
    await taskView.openJob(d.id);
    $("detail").scrollIntoView({ block: "nearest" });
  } catch (err) { showError(err); }
});

/* ==================== 连接与客户端（实现见 modules/connections.js） ==================== */
const connectionsCtl=createConnections({api,applyConsoleSections,clearError,collab:{render:()=>collab.render(),onSeq:s=>collab.onSeq(s)},deviceGrantNames:(...a)=>topologyCtl.deviceGrantNames(...a),friendlyNodeName,mobileRemote:{onStamp:s=>mobileRemote.onStamp(s)},paints,panel,refresh,refreshCapabilities:(...a)=>capabilitiesCtl.refreshCapabilities(...a),refreshFleet:(...a)=>topologyCtl.refreshFleet(...a),resumeJobStream:(...a)=>taskView.resumeJobStream(...a),showError,stopJobSSE:(...a)=>taskView.stopJobSSE(...a),toast,getMe:()=>me,getToken:()=>token,getActiveNode:()=>activeNode,getSelected:()=>taskView.selected(),getWorkspaces:()=>workspaces,getFleetNodes:()=>topologyCtl.fleetNodes(),getCapData:()=>capabilitiesCtl.capData(),getSkillData:()=>capabilitiesCtl.skillData(),getCurrentPanel:()=>currentPanel,streamDown:()=>{consoleStreamReady=false;consoleEpoch++;},streamReset:()=>{consoleSections={};}});

/* ==================== 桌面驱动（实现见 modules/desktop-driver.js） ==================== */
const desktopCtl=createDesktopDriver({api,connectionsCtl:{copyControl:(...a)=>connectionsCtl.copyControl(...a)},panel,showError,toast,getMe:()=>me});

/* ==================== MAIN REFRESH LOOP ==================== */
function applyTaskProjection(nextWS,nextJobs){
  const wsChanged=nextWS!==undefined&&!sameProjection(workspaces,nextWS);
  const jobsChanged=nextJobs!==undefined&&!sameProjection(jobs,nextJobs);
  if(wsChanged){workspaces=nextWS;taskView.renderWorkspaces();}
  if(jobsChanged)jobs=nextJobs;
  if(wsChanged||jobsChanged){taskView.renderJobs();humanGate.updateActivityBadge();}
  if(wsChanged&&me?.admin)connectionsCtl.renderClients(connectionsCtl.clients(),false);
}
function applyConsoleSections(sections){
  const first=!consoleStreamReady;
  consoleEpoch++;
  Object.assign(consoleSections,sections);
  consoleStreamReady=["jobs","workspaces","asks"].every(k=>Array.isArray(consoleSections[k]))&&!!consoleSections.gate;
  if(first&&activeNode==="local"){taskView.renderWorkspaces();taskView.renderJobs();}
  if(activeNode==="local")applyTaskProjection(Array.isArray(sections.workspaces)?sections.workspaces:undefined,Array.isArray(sections.jobs)?sections.jobs:undefined);
  if(Array.isArray(sections.asks))humanGate.setAsks(sections.asks,first);
  if(sections.gate)humanGate.setGate(sections.gate,first);
}

function refreshMeta(force=false){
  if(!force&&Date.now()-lastMetaFetch<=8000)return topologyCtl.pending();
  lastMetaFetch=Date.now();
  if(me?.admin){connectionsCtl.refreshClients(false).catch(showError);refreshBrowserConsole();upgradeCtl.refreshUpdateStatus();}
  return topologyCtl.refreshTopology().catch(()=>{});
}
async function refresh(forceMeta = false) {
  const sessionToken=token,target=activeNode,epoch=consoleEpoch,session=api.stamp(),revision=api.revision();
  const [wsRes,jobRes]=await Promise.allSettled([api(nodePath("/workspaces")),api(nodePath("/jobs"))]);
  if(token!==sessionToken||api.stamp()!==session||api.revision()!==revision||activeNode!==target||!me)return;
  if(wsRes.status!=="fulfilled")throw wsRes.reason;
  if(jobRes.status!=="fulfilled")throw jobRes.reason;
  // An SSE update may have overtaken a manual HTTP read. Do not overwrite
  // the newer projection with the old response.
  if(target!=="local"||epoch===consoleEpoch){applyTaskProjection(wsRes.value,jobRes.value);if(forceMeta){taskView.renderWorkspaces();taskView.renderJobs();humanGate.updateActivityBadge();}}
  await refreshMeta(forceMeta);
}

let browserFailures=0,healthFlight=null,refreshTick=null;
setInterval(() => {
  const isNativeDesktop = document.documentElement.classList.contains("native-desktop");
  if(!healthFlight&&(!document.hidden||browserFailures>0)){
    healthFlight=fetch("/healthz",{cache:"no-store",signal:AbortSignal.timeout(3000)}).then(async r => {
      if (!r.ok) throw Error();
      browserFailures = 0;
      const h = await r.json().catch(() => null);
      if (h?.status === "ok" && h.version && me?.version && h.version !== me.version) {
        upgradeCtl.reloadAfterVersionChange(h.version, h.version);
      }
    }).catch(() => {
      if (!isNativeDesktop && ++browserFailures >= 3) location.replace("about:blank");
    }).finally(()=>{healthFlight=null;});
  }
  connectionsCtl.watchdog();
  if (me && !document.hidden) {
    if (me.admin) refreshCollabBadges($("collab-workers-list"));
    if(!refreshTick){refreshTick=(!consoleStreamReady||activeNode!=="local"?refresh():refreshMeta()).catch(()=>{}).finally(()=>{refreshTick=null;});}
    if(me.admin&&!consoleStreamReady){humanGate.refreshAsks().catch(()=>{});humanGate.refreshGate().catch(()=>{});}
    taskView.pollLog();
  }
}, 2000);


/* ==================== 库：MCP 服务、技能与授权（实现见 modules/capabilities.js） ==================== */
const capabilitiesCtl=createCapabilities({api,showError,storageView:{refreshStorage:(...a)=>storageView.refreshStorage(...a)},syncNavigation,toast,getMe:()=>me,getToken:()=>token,getCurrentPanel:()=>currentPanel,setCurrentView:v=>{currentView=v;}});

/* ==================== 在线升级（实现见 modules/upgrade.js） ==================== */
const upgradeCtl=createUpgrade({api,toast,showError,getMe:()=>me,getToken:()=>token});

/* ==================== 人工确认与权限（实现见 modules/human-gate.js） ==================== */
const humanGate=createHumanGate({api,toast,showError,friendlyNodeName,clearError:()=>clearError(),renderNodesMatrix:()=>topologyCtl.renderNodesMatrix(),getMe:()=>me,getToken:()=>token,getConsoleEpoch:()=>consoleEpoch,getJobs:()=>jobs,getFleetNodes:()=>topologyCtl.fleetNodes()});

// Fix ⌘R / Ctrl+R page reload inside native WKWebView desktop window.
window.addEventListener("keydown", e => {
  if ((e.metaKey || e.ctrlKey) && !e.shiftKey && !e.altKey && e.key.toLowerCase() === "r") {
    e.preventDefault();
    location.reload();
  }
});

if ($("wall-sync-btn")) {
  $("wall-sync-btn").onclick = async () => {
    const btn = $("wall-sync-btn");
    btn.disabled = true;
    try {
      const res = await api("/wall/sync", "POST");
      const m = (res.imported_mcps || []).length, s = (res.imported_skills || []).length, u = (res.updated_skills || []).length;
      toast(m || s || u ? `已发现 ${m} 个 MCP、${s} 个新技能，更新 ${u} 个技能` : `本机墙面已是最新（共 ${res.total_mcps || 0} 个 MCP · ${res.total_skills || 0} 个技能）`);
      await capabilitiesCtl.refreshCapabilities();
      window.magterm?.load(api, panel).catch(() => {});
    } catch (e) { showError(e); } finally { btn.disabled = false; }
  };
}


/* ==================== 手机连接（实现见 modules/mobile-remote.js） ==================== */
const mobileRemote=createMobileRemote({api,toast,showError,refresh:(...a)=>refresh(...a),getMe:()=>me});

/* ==================== 存储占用（实现见 modules/storage.js） ==================== */
const storageView=createStorage({api,toast,showError,refresh:(...a)=>refresh(...a),getMe:()=>me});

/* ==================== COLLAB（实现见 modules/collab-board.js） ==================== */
const collab=createCollabBoard({api,toast,showError,friendlyNodeName,getMe:()=>me,getToken:()=>token,getCurrentPanel:()=>currentPanel,getClientsCache:()=>connectionsCtl.clients()});
const jobCalls=createJobCalls({api,root:$("job-calls"),getMe:()=>me});
const memoPanel=createMemoPanel({root:$("memo-panel"),request:(...args)=>api(...args),notify:toast});

const previousSession=savedToken();
if(previousSession)loginWith(previousSession,true);
