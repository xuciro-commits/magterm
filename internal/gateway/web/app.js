import {createOwnerInboxPanel} from "./modules/owner-inbox.js";
import {createMemoPanel} from "./modules/memo-panel.js";
import {collabPartitionWorkers,collabSummary,bindCollabBadge,refreshCollabBadges,collabMsgStateInfo,collabSendResultNotice,collabBodyValid} from "./modules/collab-state.js";
import {localGuides,isLocal,agentPresets} from "./modules/agents.js";
import {skillDisplayInfo} from "./modules/library.js";
import {createAPI} from "./modules/api.js";
import {node,makeSwitch,brandIcon,active,stateLabel,formatDuration} from "./modules/dom.js";
import {fmtSampleAge,shortCPUName,shortOSName,fmtCompactSize,fmtCompactDisk,fmtNetRate,makeInlineStat,makeInlineMetric} from "./modules/device-metrics.js";
import {sameProjection,createPaintGate,deviceProjection,createViewEpoch} from "./modules/projection.js";
import {eventFrames} from "./modules/events.js";

// Native full-size content window: leave room for the real macOS window controls.
if (navigator.userAgent.includes("MagtermDesktop/1")) document.documentElement.classList.add("native-desktop");
"use strict";
const $ = id => document.getElementById(id);

let token = "", me = null, activeNode = "local";
let workspaces = [], jobs = [], fleetNodes = [], sshHosts = [], desktopInfo = null;
const sudoRequests = new Set();
let sudoTarget = null;
let clientsCache = [], tunnels = [], locals = [], mcpIngressState = { ingress_id: "", bridges: [], tokens: {} };
let connectionAbort = null, connectionSeen = 0, lastRelaySeq = 0, tunnelStale = true, localStale = true, connectionRetry = 0, observations = {}, protocols = {};
let consoleStreamReady = false, consoleEpoch = 0, consoleSections = {};
let selected = "", offset = 0, logFlight = null, logDrained = false, autoScroll = true, sseAbort = null;
let jobFilterState = "all", activeStreamFilter = "all", lastMetaFetch = 0, nodeFormMode = "reliable_ssh";
let provider = "chatgpt", tunnelAvailable = false, detailName = "", rotateName = "", editClientID = "", clientSubmitting = false;
let expandedAgents = new Set(), agentFoldOpen = false;

const sessionKey = "magterm.console.session";
const themeKey = "magterm.console.theme";
const sideWidthKey = "magterm.console.sidew";

const friendlyNodeName = id => {
  if (id === "*") return "全部电脑";
  if (id === "local") return "这台电脑";
  const found = fleetNodes.find(x => x.name === id);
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
let configuredRelay = "", deviceSelection = "local", mintedPoly = null, activePolyTab = "sh_cmd";
const deviceMetricsExpanded = new Set();

function syncNavigation() {
  const navs = [...document.querySelectorAll(".nav[data-panel]")];
  const matching = navs.filter(el => el.dataset.panel === currentPanel);
  const selectedNav = matching.find(el => currentView && el.dataset.view === currentView) || matching.find(el => !el.dataset.view);
  for (const el of navs) {
    const on = el === selectedNav;
    el.classList.toggle("selected", on);
    el.classList.toggle("nav-parent-active", !on && el.dataset.navRoot === "true" && (
      el.dataset.panel === currentPanel ||
      (currentPanel === "desktop" && el.dataset.panel === "capabilities") ||
      (currentPanel === "routing" && el.id === "activity-nav")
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
  const prevPanel = currentPanel, prevView = currentView;
  if(prevPanel==="jobs"&&name!=="jobs")stopJobSSE();
  currentPanel = name;
  currentView = name === "workspaces" ? (view === "directories" ? "directories" : "") : name === "capabilities" ? (view || "skills") : "";
  for (const el of document.querySelectorAll(".panel")) {
    const show = el.id === name;
    el.hidden = !show;
    if (show && (prevPanel !== name || prevView !== currentView)) triggerEnterMotion(el);
  }
  const showDirs = name === "workspaces" && currentView === "directories";
  $("terminal-nodes").hidden = showDirs;
  $("terminal-directories").hidden = !showDirs;
  if (name === "capabilities") selectLibraryTab(currentView);
  if ($("node-switcher-wrap")) $("node-switcher-wrap").hidden = name !== "jobs";
  $("resource-tabs").hidden = !(name === "desktop" || name === "capabilities");
  $("activity-tabs").hidden = !(me?.admin && (name === "routing" || name === "jobs") && document.getElementById("routing"));
  renderCollabBoard();
  if (name === "gateway") { refreshRelaySettings().catch(showError); refreshWebPushConfig().catch(() => {}); refreshMobileRemote().catch(() => {}); }
  syncNavigation();
  clearError();
  if (name === "workspaces" || name === "gateway") {
    if(name==="workspaces"&&!showDirs)renderNodesMatrix();
    refreshFleet(true).catch(() => {});
    if (name === "workspaces" && !showDirs) refreshNodeTelemetry(deviceSelection);
  }
  if (name === "clients") {
    renderGrantNodeCheckboxes($("new-grant-nodes"), ["local"]);
    if (me?.admin) renderClients(clientsCache);
  }
  if ((name === "jobs" || name === "routing" || name === "collab") && me?.admin) refreshCollabBoard().catch(() => {});
  if (name === "desktop") refreshDesktop().catch(() => {});
  if (name === "capabilities") {
    refreshCapabilities().catch(showError);
    if (currentView === "system") refreshStorage().catch(() => {});
  }
  window.magterm?.navigate(name);
  if(name==="jobs"&&prevPanel!=="jobs")resumeJobStream();
}

for (const el of document.querySelectorAll(".nav[data-panel]")) {
  el.onclick = () => panel(el.dataset.panel, el.dataset.view || "");
}
$("daemon-pill").onclick = () => me?.admin ? panel("capabilities", "system") : panel("jobs");
$("goto-desktop-strip").onclick = () => panel("desktop");
if ($("system-check-update-btn")) $("system-check-update-btn").onclick = () => checkForUpdates(true).catch(showError);

function syncActiveNodeChrome() {
  const isRemote = activeNode !== "local";
  const info = fleetNodes.find(n => n.name === activeNode);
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
  stopJobSSE();selected="";offset=0;logDrained=false;lastRPCView="";
  $("detail").hidden=true;$("output").textContent="";$("term-stdin-input").value="";
  jobs=[];workspaces=[];renderWorkspaces();renderJobs();updateActivityBadge();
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
  renderNodesMatrix();
  try {
    await refresh(true);
    toast(activeNode === "local" ? "已切回本机 (local)" : ("已切换至节点：" + activeNode));
  } catch (e) { showError(e); }
}
$("active-node-select").onchange = e => switchActiveNode(e.target.value);
$("switch-back-local").onclick = () => switchActiveNode("local");

/* ==================== AUTH & BOOTSTRAP ==================== */
function logout() {
  memoPanel.reset();ownerInboxPanel.reset();
  api.reset();paints.clear();clearInterval(inviteWatchTimer);inviteWatchTimer=0;clearInterval(shortJoinCountdownTimer);shortJoinCountdownTimer=0;pendingInvite=null;
  clearTimeout(updatePollTimer);
  window.magterm?.reset();
  stopConnectionEvents(); connectionSeen = 0; consoleSections = {}; consoleEpoch++; workspaces=[]; jobs=[]; pendingHumanAsks=[]; tunnelStale = localStale = true; observations = {}; protocols = {};
  rememberToken("");
  clientsCache=[];tunnels=[];locals=[];mcpIngressState={ingress_id:"",bridges:[],tokens:{}};
  fleetNodes=[];routedDevices=[];relayGroups={};topologyErrors={};sshHosts=[];nodeTelemetry={};nodeTelemetryLoading.clear();
  configuredRelay="";embeddedRelay=null;relayStatus=null;deviceSelection="local";lastMetaFetch=0;
  capData=null;skillData=[];sharedMCP=[];capEpoch++;oauthDrafts.clear();expandedAgents.clear();mcpProbes.clear();
  lastRelaySeq=0;lastCollabSeq=null;collabBoard={workers:[],messages:[]};humanGateState={paused:false,stopped:false};
  for(const id of ["job-list","workspace-cards","agents-wired","agents-unwired","device-tree","node-cards","gateway-cards","routed-device-detail","output","rpc-result","collab-workers-list","collab-messages-list"])$(id)?.replaceChildren();
  if($("collab-board-card"))$("collab-board-card").hidden=true;
  renderHumanAsks();$("term-stdin-input").value="";

  closeEditClient();
  closeRotate();
  resetWorkspaceEditor();
  if ($("node-editor-card").open) $("node-editor-card").close();
  stopJobSSE();
  token = ""; me = null; activeNode = "local"; selected = ""; offset = 0; logDrained=false;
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
    syncActiveNodeChrome();
    panel(me.admin ? "clients" : "jobs");
    if (me.admin) {
      refreshBrowserConsole();
      refreshRelaySettings().catch(() => {});
      refreshStorage().catch(() => {});
      startConnectionEvents();
      checkForUpdates(false).catch(() => {});
      window.magterm?.load(api, panel).then(() => {
        if (currentPanel === "jobs" || currentPanel === "routing") {
          $("activity-tabs").hidden = !(me?.admin && document.getElementById("routing"));
          syncNavigation();
        }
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
    if (me?.admin) { refreshCollabBoard().catch(() => {}); refreshCapabilities().catch(() => {}); refreshDesktop().catch(() => {}); refreshWebPushConfig().catch(() => {}); refreshMobileRemote().catch(() => {}); }
  } catch (err) { showError(err); }
}

$("login-form").onsubmit = e => {
  e.preventDefault();
  const value = $("token").value.trim();
  if (value) loginWith(value);
};
$("refresh").onclick = async () => {
  try {
    await Promise.all([refresh(true), me?.admin ? checkForUpdates(true) : Promise.resolve(), me?.admin ? refreshHumanGate() : Promise.resolve(), me?.admin ? refreshHumanAsks() : Promise.resolve(), me?.admin ? refreshCollabBoard() : Promise.resolve()]);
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

/* ==================== TOPOLOGY TREE, GATEWAY CHILDREN & 5-STEP WIZARD ==================== */
let routedDevices = [], relayGroups = {}, relayStatus = null, embeddedRelay = null, topologyErrors = {};
const collapsedGateways = new Set();
const relaySelectionID = "__public_relay__", embeddedSelectionID = "__embedded_relay__";
let topRole = "terminal", deviceRole = "terminal", relayMode = "register-relay", deviceMethod = "direct";
let wizardEditing = false, wizardBusy = false, wizardSettled = false, relayDeployFailed = false, pendingInvite = null, inviteWatchTimer = 0;

function isGatewayNode(n) {
  return Boolean(n && (n.mode === "direct" || n.mode === "tailscale" || (n.tags || []).includes("role:gateway")));
}
function nodeJumpParent(n) {
  if (n?.jump_host) return n.jump_host;
  for (const t of (n?.tags || [])) {
    if (typeof t === "string" && t.startsWith("via:")) return t.slice(4).trim();
  }
  return "";
}
function relayHostLabel(addr) {
  try { return new URL(addr.split("#")[0]).host; } catch { return (addr || "").split("#")[0]; }
}
function childInfo(v) {
  const [parent, name] = (v.name || "").split("/");
  const g = fleetNodes.find(n => n.name === parent);
  const prefix = (g?.label || parent) + " / ";
  return { ...v, name, label: v.label?.startsWith(prefix) ? v.label.slice(prefix.length) : v.label, parent, route: v.name };
}

function applyTopology(snap) {
  if (!snap) return;
  fleetNodes = snap.devices || [];
  routedDevices = snap.routed || [];
  topologyErrors = snap.errors || {};
  relayGroups = snap.relay_by_node || {};
  if (snap.configured_relay !== undefined) configuredRelay = snap.configured_relay || "";
  if (snap.relay_status !== undefined) relayStatus = snap.relay_status || null;
  if (snap.embedded_relay !== undefined) {
    embeddedRelay = snap.embedded_relay || null;
    if(paints.changed("embedded-relay",embeddedRelay))renderEmbeddedRelaySettings();
  }
  if(paints.changed("relay-address",configuredRelay)&&$("relay-setting-url")&&document.activeElement!==$("relay-setting-url"))$("relay-setting-url").value=configuredRelay;
  if ($("relay-setting-status")) $("relay-setting-status").textContent = configuredRelay ? (relayStatus?.online ? ("在线 · " + relayStatus.latency_ms + "ms") : "已配置") : "未配置";
}

function fillSelect(el, allowAllLabel) {
  if (!el) return;
  const current = el.value;
  el.replaceChildren();
  if (allowAllLabel) {
    const all = node("option", allowAllLabel);
    all.value = "";
    el.append(all);
  }
  for (const w of workspaces) {
    const o = node("option", w.name + " · " + w.root);
    o.value = w.name;
    el.append(o);
  }
  if (workspaces.some(w => w.name === current)) el.value = current;
  else if (!allowAllLabel && workspaces[0]) el.value = workspaces[0].name;
}

function populateNodeSelects() {
  if(!paints.changed("node-select",[fleetNodes.map(n=>[n.name,n.label,n.is_local,n.online,n.latency_ms,n.stale]),routedDevices.map(n=>[n.name,n.label,n.online,n.latency_ms]),configuredRelay,embeddedRelay?.enabled,embeddedRelay?.url,activeNode]))return;
  const sel = $("active-node-select");
  const prev = activeNode;
  sel.replaceChildren();
  const baseList = fleetNodes.length ? fleetNodes : [{ name: "local", label: "本机 (local)", is_local: true, online: true }];
  const allTargets = [...baseList, ...routedDevices];
  for (const n of baseList) {
    const opt = node("option", n.is_local ? "本机 (local)" : ((n.label || n.name) + (n.online ? " · " + n.latency_ms + "ms" : n.stale ? " · 待探测" : " · 离线")));
    opt.value = n.name;
    sel.append(opt);
  }
  for (const r of routedDevices) {
    const opt = node("option", "↳ " + (r.label || r.name) + (r.online ? " · " + r.latency_ms + "ms" : " · 离线"));
    opt.value = r.name;
    sel.append(opt);
  }
  sel.value = allTargets.some(n => n.name === prev) ? prev : "local";
  if(activeNode!==sel.value){activeNode=sel.value;resetTaskView();refresh(true).catch(()=>{});}
  syncActiveNodeChrome();
  const totalCount = baseList.length + routedDevices.length;
  const onlineCount = allTargets.filter(n => n.online).length;
  $("badge-infra").textContent = totalCount;
  const relayCnt = (configuredRelay ? 1 : 0) + (embeddedRelay?.enabled && embeddedRelay.url !== configuredRelay ? 1 : 0);
  if ($("device-summary")) $("device-summary").textContent = totalCount + " 台设备 · " + onlineCount + " 台在线" + (relayCnt ? (" · " + relayCnt + " 个中继入口") : "");
}

function deviceGrantNames() {
  const extras = [];
  for (const n of fleetNodes) {
    if (!n.is_local) extras.push(n.name);
    if (isGatewayNode(n)) extras.push(n.name + "/*");
  }
  for (const r of routedDevices) extras.push(r.name);
  return [...new Set(["local", ...extras])];
}

let nodeTelemetry = {};
const nodeTelemetryLoading = new Set();

async function refreshNodeTelemetry(singleNode = "") {
  if (!singleNode || singleNode.startsWith("__") || singleNode.includes("/") || nodeTelemetryLoading.has(singleNode)) return;
  const session=api.stamp();
  nodeTelemetryLoading.add(singleNode);
  renderNodesMatrix();
  try {
    const data = await api("/nodes/telemetry?node=" + encodeURIComponent(singleNode));
    if(api.stamp()===session&&me)Object.assign(nodeTelemetry,data||{});
  } catch {} finally {
    if(api.stamp()===session){nodeTelemetryLoading.delete(singleNode);if(me)renderNodesMatrix(false);}
  }
}

function treeRow(n, depth = 0, parent = null) {
  const id = n.route || n.name;
  const row = node("button", undefined, "device-tree-row" + (deviceSelection === id ? " selected" : ""));
  row.type = "button";
  row.dataset.device = id;
  row.style.paddingLeft = (8 + depth * 16) + "px";
  const g = isGatewayNode(n) && !parent;
  const ic = node("span", undefined, "device-tree-icon");
  ic.innerHTML = n.mode === "public_relay"
    ? '<svg viewBox="0 0 20 20" fill="none"><circle cx="10" cy="10" r="6.5" stroke="currentColor" stroke-width="1.5"/><path d="M3.8 10h12.4M10 3.6c2 2 2 10.8 0 12.8M10 3.6c-2 2-2 10.8 0 12.8" stroke="currentColor" stroke-width="1.3"/></svg>'
    : g
    ? '<svg viewBox="0 0 20 20" fill="none"><rect x="7" y="2.5" width="6" height="5" rx="1.2" stroke="currentColor" stroke-width="1.5"/><path d="M10 7.5v4M4 15v-3.5h12V15" stroke="currentColor" stroke-width="1.5" stroke-linecap="round"/><rect x="1.5" y="15" width="5" height="3" rx=".8" stroke="currentColor"/><rect x="13.5" y="15" width="5" height="3" rx=".8" stroke="currentColor"/></svg>'
    : n.is_local
    ? '<svg viewBox="0 0 20 20" fill="none"><rect x="3" y="4" width="14" height="10" rx="2" stroke="currentColor" stroke-width="1.5"/><path d="M7 17h6M10 14v3" stroke="currentColor" stroke-width="1.5" stroke-linecap="round"/></svg>'
    : '<svg viewBox="0 0 20 20" fill="none"><rect x="3" y="4" width="14" height="12" rx="2" stroke="currentColor" stroke-width="1.5"/><path d="M6 8h.01M6 12h.01M9 8h5M9 12h5" stroke="currentColor" stroke-width="1.5" stroke-linecap="round"/></svg>';
  const lbl = node("span", n.label || n.name, "device-tree-name");
  lbl.title = n.label || n.name;
  const st = node("span", n.online ? "在线" : n.stale ? "待探测" : "离线", "device-tree-state" + (n.online ? " online" : ""));
  row.append(ic, lbl, st);
  row.onclick = () => {
    deviceSelection = id;
    renderNodesMatrix();
    if (n.mode !== "public_relay" && !parent && n.online && !nodeTelemetry[n.name]) refreshNodeTelemetry(n.name);
  };
  return row;
}

function renderDeviceTree() {
  const box = $("device-tree");
  if (!box) return;
  box.replaceChildren();
  const q = ($("device-search")?.value || "").trim().toLowerCase();
  const match = n => !q || ((n.label || "") + " " + n.name + " " + (n.ssh_target || "") + " " + (n.url || "")).toLowerCase().includes(q);
  const children = routedDevices.map(childInfo);
  const roots = [...fleetNodes].sort((a, b) => Number(b.is_local) - Number(a.is_local) || a.name.localeCompare(b.name));
  const rootByName = new Map(roots.map(r => [r.name, r]));
  const jumpChildrenByParent = new Map();
  for (const r of roots) {
    const jp = nodeJumpParent(r);
    if (jp && jp !== r.name && rootByName.has(jp)) {
      if (!jumpChildrenByParent.has(jp)) jumpChildrenByParent.set(jp, []);
      jumpChildrenByParent.get(jp).push(r);
    }
  }

  const validSel = (deviceSelection === relaySelectionID && configuredRelay) ||
    (deviceSelection === embeddedSelectionID && embeddedRelay?.enabled) ||
    roots.some(n => n.name === deviceSelection) ||
    routedDevices.some(n => n.name === deviceSelection);
  if (!validSel) deviceSelection = roots[0]?.name || "local";

  let visible = 0;
  function appendRoot(n, depth) {
    const cs = children.filter(c => c.parent === n.name);
    const jcs = jumpChildrenByParent.get(n.name) || [];
    if (!match(n) && !cs.some(match) && !jcs.some(match)) return;
    visible++;
    const isGw = isGatewayNode(n);
    if (!isGw && jcs.length === 0) {
      box.append(treeRow(n, depth));
      return;
    }
    const expanded = Boolean(q) || !collapsedGateways.has(n.name);
    const wrap = node("div", undefined, "device-gateway-row");
    wrap.style.paddingLeft = (depth * 14) + "px";
    const fold = node("button", expanded ? "▾" : "▸", "device-fold");
    fold.type = "button";
    fold.onclick = () => {
      if (collapsedGateways.has(n.name)) collapsedGateways.delete(n.name);
      else collapsedGateways.add(n.name);
      renderDeviceTree();
    };
    const r = treeRow(n, 0);
    wrap.append(fold, r);
    box.append(wrap);
    if (expanded) {
      for (const jc of jcs) {
        appendRoot(jc, depth + 1);
      }
      for (const c of cs) {
        if (match(n) || match(c)) {
          box.append(treeRow(c, depth + 1, n.name));
          visible++;
        }
      }
      if (topologyErrors[n.name]) box.append(node("p", "下属设备暂不可达", "ag-ver device-tree-empty"));
      if (me?.admin) {
        const add = node("button", isGw ? "＋ 添加下属设备" : "＋ 挂载下属电脑", "device-tree-add");
        add.type = "button";
        add.style.marginLeft = ((depth + 1) * 16 + 8) + "px";
        add.disabled = !n.online;
        add.onclick = () => isGw ? openDeviceWizard(n.name) : openAddViaJump(n.name);
        box.append(add);
      }
    }
  }

  const directRoots = [];
  const byRelay = new Map();
  for (const n of roots) {
    const jp = nodeJumpParent(n);
    if (jp && jp !== n.name && rootByName.has(jp)) continue;
    const rAddr = relayGroups[n.name] || (n.mode === "relay" ? n.url : "");
    if (rAddr) {
      if (!byRelay.has(rAddr)) byRelay.set(rAddr, []);
      byRelay.get(rAddr).push(n);
    } else {
      directRoots.push(n);
    }
  }

  if (directRoots.length) {
    box.append(node("div", "直接连接", "device-tree-heading"));
    for (const n of directRoots) appendRoot(n, 0);
  }

  if (embeddedRelay?.enabled && embeddedRelay.url) {
    const eUrl = embeddedRelay.url;
    const eItems = byRelay.get(eUrl) || [];
    byRelay.delete(eUrl);
    const carrier = { name: embeddedSelectionID, label: "本机内置回连 · :" + embeddedRelay.port, mode: "public_relay", online: true };
    if (match(carrier) || eItems.some(match)) {
      visible++;
      box.append(node("div", "本机内置回连", "device-tree-heading"));
      const expanded = Boolean(q) || !collapsedGateways.has(embeddedSelectionID);
      const wrap = node("div", undefined, "device-gateway-row");
      const fold = node("button", expanded ? "▾" : "▸", "device-fold");
      fold.type = "button";
      fold.onclick = () => {
        if (collapsedGateways.has(embeddedSelectionID)) collapsedGateways.delete(embeddedSelectionID);
        else collapsedGateways.add(embeddedSelectionID);
        renderDeviceTree();
      };
      wrap.append(fold, treeRow(carrier, 0));
      box.append(wrap);
      if (expanded) {
        for (const item of eItems) appendRoot(item, 1);
        if (!eItems.length) box.append(node("p", "暂无回连设备", "ag-ver device-tree-empty"));
        if (me?.admin) {
          const add = node("button", "＋ 发邀请接入本机", "device-tree-add");
          add.type = "button"; add.style.marginLeft = "22px";
          add.onclick = () => openQuickInvite("local");
          box.append(add);
        }
      }
    }
  }

  if (configuredRelay && (!embeddedRelay?.enabled || configuredRelay !== embeddedRelay.url) && !byRelay.has(configuredRelay)) {
    byRelay.set(configuredRelay, []);
  }
  for (const [addr, items] of byRelay) {
    const isCfg = addr === configuredRelay;
    const carrier = {
      name: relaySelectionID,
      label: "公网中继 · " + relayHostLabel(addr),
      mode: "public_relay",
      online: isCfg ? Boolean(relayStatus?.online) : items.some(x => x.online)
    };
    if (!match(carrier) && !items.some(match)) continue;
    visible++;
    box.append(node("div", isCfg ? "公网网关" : ("历史中继 · " + relayHostLabel(addr)), "device-tree-heading"));
    if (isCfg) {
      const expanded = Boolean(q) || !collapsedGateways.has(relaySelectionID);
      const wrap = node("div", undefined, "device-gateway-row");
      const fold = node("button", expanded ? "▾" : "▸", "device-fold");
      fold.type = "button";
      fold.onclick = () => {
        if (collapsedGateways.has(relaySelectionID)) collapsedGateways.delete(relaySelectionID);
        else collapsedGateways.add(relaySelectionID);
        renderDeviceTree();
      };
      wrap.append(fold, treeRow(carrier, 0));
      box.append(wrap);
      if (expanded) {
        for (const item of items) appendRoot(item, 1);
        if (!items.length) box.append(node("p", "尚无下属设备", "ag-ver device-tree-empty"));
        if (me?.admin) {
          const add = node("button", "＋ 邀请跨网设备", "device-tree-add");
          add.type = "button"; add.style.marginLeft = "22px";
          add.onclick = () => openQuickInvite("relay");
          box.append(add);
        }
      }
    } else {
      for (const item of items) appendRoot(item, 1);
    }
  }

  for (const c of children) {
    if (!roots.some(r => r.name === c.parent) && match(c)) {
      box.append(treeRow(c, 0, c.parent));
      visible++;
    }
  }
  if (!visible) box.append(node("p", "未找到匹配设备", "device-tree-empty"));
}

$("device-search").oninput = renderDeviceTree;
$("device-expand-all").onclick = () => { collapsedGateways.clear(); renderDeviceTree(); };
$("device-collapse-all").onclick = () => {
  for (const n of fleetNodes.filter(isGatewayNode)) collapsedGateways.add(n.name);
  collapsedGateways.add(relaySelectionID);
  collapsedGateways.add(embeddedSelectionID);
  renderDeviceTree();
};
$("device-details-back").onclick = () => panel("workspaces");

function renderCarrierDetail(isEmbedded, box) {
  const card = node("article", undefined, "node-card");
  const url = isEmbedded ? (embeddedRelay?.url || "") : configuredRelay;
  const online = isEmbedded ? Boolean(embeddedRelay?.enabled) : Boolean(relayStatus?.online);
  card.append(
    node("h3", isEmbedded ? ("本机内置公网回连 · :" + embeddedRelay.port) : ("公网盲中继 · " + relayHostLabel(url))),
    node("p", online ? ("运行中" + (!isEmbedded && relayStatus?.latency_ms != null ? (" · " + relayStatus.latency_ms + "ms") : "")) : (relayStatus?.message || "未连接"), "ag-ver"),
    node("code", url, "ag-ver")
  );
  const acts = node("div", undefined, "cap-controls");
  acts.style.marginTop = "12px";
  const copyBtn = node("button", "复制完整地址", "secondary");
  copyBtn.type = "button";
  copyBtn.onclick = () => navigator.clipboard.writeText(url).then(() => toast("已复制回连地址")).catch(() => {});
  const invBtn = node("button", "＋ 发邀请添加设备", "primary");
  invBtn.type = "button";
  invBtn.onclick = () => openQuickInvite(isEmbedded ? "local" : "relay");
  acts.append(invBtn, copyBtn);
  if (me?.admin) {
    if (isEmbedded) {
      const stopBtn = node("button", "关闭内置回连", "quiet");
      stopBtn.type = "button";
      stopBtn.onclick = async () => {
        try {
          await api("/embedded-relay", "PUT", { enabled: false });
          deviceSelection = "local";
          await refreshFleet(false);
          toast("已关闭本机内置回连");
        } catch (e) { showError(e); }
      };
      acts.append(stopBtn);
    } else {
      const chgBtn = node("button", "更换或部署网关", "secondary");
      chgBtn.type = "button";
      chgBtn.onclick = () => openDeviceDialog("relay");
      acts.append(chgBtn);
    }
  }
  card.append(acts);
  box.append(card);
}

function renderRoutedDetail(v, box) {
  const n = childInfo(v), g = fleetNodes.find(r => r.name === n.parent);
  const card = node("article", undefined, "node-card");
  card.append(
    node("h3", n.label || n.name),
    node("div", "所属网关：" + (g?.label || n.parent) + "  ·  路由 ID：" + n.route, "ag-ver"),
    node("p", n.online ? ("已连接 · " + n.latency_ms + "ms") : (n.message || "设备离线"), "ag-ver")
  );
  if (n.runtime) card.append(node("p", n.runtime.os + " / " + n.runtime.arch + " · " + n.runtime.cpus + " 核", "ag-ver"));
  const acts = node("div", undefined, "cap-controls");
  acts.style.marginTop = "10px";
  const termBtn = node("button", "打开终端", "primary");
  termBtn.type = "button"; termBtn.disabled = !n.online;
  termBtn.onclick = async () => { await switchActiveNode(n.route); panel("jobs"); startNewSession("pty"); };
  const testBtn = node("button", "测试执行", "secondary");
  testBtn.type = "button"; testBtn.disabled = !n.online;
  const outPre = node("pre", undefined, "pg-pre"); outPre.hidden = true;
  testBtn.onclick = async () => {
    testBtn.disabled = true;
    try {
      const r = await api("/tools/exec", "POST", { node: n.route, command: "uname -a && pwd" });
      outPre.textContent = r.text; outPre.hidden = false;
    } catch (e) { showError(e); } finally { testBtn.disabled = false; }
  };
  acts.append(termBtn, testBtn);
  if (me?.admin && g) {
    const delBtn = node("button", "移除子设备", "quiet");
    delBtn.type = "button"; delBtn.style.color = "var(--red)";
    delBtn.onclick = async () => {
      if (!confirm("确定从服务器「" + (g.label || g.name) + "」移除下属电脑「" + (n.label || n.name) + "」吗？\n\n若为跨网代理节点，将同步触发对方电脑上的自动卸载清理。")) return;
      try {
        const res = await api("/nodes/" + encodeURIComponent(g.name) + "/nodes/" + encodeURIComponent(n.name), "DELETE");
        deviceSelection = g.name;
        await refreshFleet(false);
        const st = res?.remote_uninstall;
        toast(st === "started" ? ("已移除并触发远端自动卸载：" + (n.label || n.name)) : st === "queued_on_relay" ? ("已移除并登记网关吊销（对方下次联网自动卸载）：" + (n.label || n.name)) : ("已移除下属电脑：" + (n.label || n.name)));
      } catch (e) { showError(e); }
    };
    acts.append(delBtn);
  }
  card.append(acts, outPre);
  box.append(card);
}

function renderNodesMatrix(force=true) {
  if(!force&&(currentPanel!=="workspaces"||currentView==="directories"))return;
  const projection=[deviceProjection(fleetNodes),deviceProjection(routedDevices),relayGroups,topologyErrors,configuredRelay,embeddedRelay,deviceSelection,activeNode,nodeTelemetry,[...nodeTelemetryLoading],[...sudoRequests],me?.admin];
  const changed=paints.changed("nodes",projection);
  if(!force&&!changed)return;
  const listEl = $("node-cards"), gwEl = $("gateway-cards"), routedEl = $("routed-device-detail");
  if (!listEl || !gwEl || !routedEl) return;
  listEl.replaceChildren(); gwEl.replaceChildren(); routedEl.replaceChildren();
  renderDeviceTree();

  const child = routedDevices.find(n => n.name === deviceSelection);
  if (child) { renderRoutedDetail(child, routedEl); return; }
  if (deviceSelection === embeddedSelectionID && embeddedRelay?.enabled) { renderCarrierDetail(true, routedEl); return; }
  if (deviceSelection === relaySelectionID && configuredRelay) { renderCarrierDetail(false, routedEl); return; }

  const ordered = fleetNodes.filter(n => n.name === deviceSelection);
  for (const n of ordered) {
    const tel = nodeTelemetry[n.name];
    const isLoading = nodeTelemetryLoading.has(n.name);
    const isGw = isGatewayNode(n);
    const card = node("article", undefined, "node-card" + (activeNode === n.name ? " active" : ""));

    const head = node("div", undefined, "node-card-head");
    const idBox = node("div", undefined, "node-card-id");
    const ic = node("div", undefined, "node-card-ic");
    ic.innerHTML = n.is_local
      ? '<svg viewBox="0 0 20 20" fill="none"><rect x="3" y="4" width="14" height="10" rx="2" stroke="currentColor" stroke-width="1.5"/><path d="M7 17h6M10 14v3" stroke="currentColor" stroke-width="1.5" stroke-linecap="round"/></svg>'
      : '<svg viewBox="0 0 20 20" fill="none"><rect x="3" y="4" width="14" height="5" rx="1.5" stroke="currentColor" stroke-width="1.5"/><rect x="3" y="11" width="14" height="5" rx="1.5" stroke-width="1.5" stroke="currentColor"/></svg>';
    const titles = node("div", undefined, "node-card-titles");
    titles.append(
      node("div", n.label || n.name, "node-card-name"),
      node("div", n.is_local ? "这台电脑" : (n.name + " · " + (n.mode === "relay" ? ("跨网连入 · " + relayHostLabel(n.url)) : (n.ssh_target || n.url || ""))), "node-card-sub")
    );
    idBox.append(ic, titles);

    const headRight = node("div", undefined, "node-card-head-right");
    const conn = node("span", undefined, "node-conn-pill " + (n.online ? "on" : ""));
    conn.append(node("i", undefined, "node-dot " + (n.online ? "online" : "offline")), node("span", n.online ? ("在线 · " + n.latency_ms + "ms") : n.stale ? "待探测" : "离线"));
    const useBtn = node("button", "打开终端", "primary");
    useBtn.type = "button"; useBtn.disabled = !n.online;
    useBtn.onclick = async () => { await switchActiveNode(n.name); panel("jobs"); startNewSession("pty"); };
    headRight.append(conn, useBtn);
    head.append(idBox, headRight);
    card.append(head);

    const badgeRow = node("div", undefined, "node-badge-row");
    const badges = node("div", undefined, "node-badges");
    if (isGw) badges.append(node("span", "多头服务器", "node-badge nb-mode"));
    const osBadge = shortOSName(tel?.os_version, n.runtime);
    if (osBadge.text) badges.append(node("span", osBadge.text, "node-badge " + osBadge.cls));
    const cpuShort = shortCPUName(tel?.cpu_model);
    const cores = tel?.cpu_cores || n.runtime?.cpus || 0;
    if (cpuShort || cores) badges.append(node("span", cpuShort ? (cpuShort + (cores ? " · " + cores + "核" : "")) : (cores + "核"), "node-badge"));
    const jpName = nodeJumpParent(n);
    const modeLabel = n.is_local ? "本机直连" : n.mode === "relay" ? (n.path?.transport === "direct" ? "E2EE 局域网直连" : "E2EE 跨网连入") : jpName ? ("SSH 跳板 · 经 " + friendlyNodeName(jpName)) : n.mode === "reliable_ssh" ? "断网自动重连" : n.mode === "ssh" ? "SSH 直连" : "多头主控";
    badges.append(node("span", modeLabel, "node-badge nb-mode"));

    const telCtrl = node("div", undefined, "node-tel-ctrl");
    telCtrl.append(node("span", isLoading ? "正在刷新…" : fmtSampleAge(tel?.sampled_at)));
    const telBtn = node("button", undefined, "node-tel-btn" + (isLoading ? " spinning" : ""));
    telBtn.type = "button"; telBtn.disabled = isLoading; telBtn.title = "立即刷新这台电脑的硬件占用";
    telBtn.innerHTML = '<svg viewBox="0 0 16 16" width="12" height="12" fill="none"><path d="M13.5 8a5.5 5.5 0 1 1-1.6-3.9M13.5 2v3h-3" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/></svg>';
    telBtn.onclick = () => refreshNodeTelemetry(n.name);
    telCtrl.append(telBtn);
    badgeRow.append(badges, telCtrl);
    card.append(badgeRow);

    const mBox = node("div", undefined, "node-metrics-box");
    const mRow1 = node("div", undefined, "node-metrics-row");
    const mRow2 = node("div", undefined, "node-metrics-row sub");
    const ownRow = node("div", undefined, "node-metrics-row sub");
    const percent = v => Number.isFinite(v) ? v.toFixed(1) + "%" : "—";
    if (tel && !tel.error) {
      const cpuPct = Number.isFinite(tel.cpu_percent) ? Math.round(tel.cpu_percent) : null;
      const memPct = Number.isFinite(tel.mem_percent) ? Math.round(tel.mem_percent) : (tel.mem_used_mb > 0 && tel.mem_total_mb > 0 ? Math.round((tel.mem_used_mb / tel.mem_total_mb) * 100) : null);
      const diskPct = Number.isFinite(tel.disk_percent) ? Math.round(tel.disk_percent) : (tel.disk_used_gb > 0 && tel.disk_total_gb > 0 ? Math.round((tel.disk_used_gb / tel.disk_total_gb) * 100) : null);
      const cpuRatio = cores ? (cores + " 核") : "";
      const memRatio = tel.mem_total_mb > 0
        ? ((tel.mem_used_mb > 0 ? (fmtCompactSize(tel.mem_used_mb) + " / ") : "共 ") + fmtCompactSize(tel.mem_total_mb))
        : "";
      const diskRatio = tel.disk_total_gb > 0
        ? ((Number.isFinite(tel.disk_used_gb) && tel.disk_used_gb >= 0 ? (fmtCompactDisk(tel.disk_used_gb) + " / ") : "共 ") + fmtCompactDisk(tel.disk_total_gb))
        : "";
      mRow1.append(
        makeInlineMetric("CPU", cpuRatio, cpuPct != null ? (cpuPct + "%") : "—", cpuPct, "bar-cpu", cpuPct == null),
        makeInlineMetric("内存", memRatio, memPct != null ? (memPct + "%") : "—", memPct, "bar-mem", memPct == null),
        makeInlineMetric("硬盘", diskRatio, diskPct != null ? (diskPct + "%") : "—", diskPct, "bar-disk", diskPct == null)
      );
      mRow2.append(
        makeInlineStat("显卡", tel.gpu_model || (tel.gpu_cores ? tel.gpu_cores + " 核显卡" : "—"), "muted"),
        makeInlineStat("实时下载", Number.isFinite(tel.net_rx_bps) ? ("↓ " + fmtNetRate(tel.net_rx_bps)) : "—", "stat-rx"),
        makeInlineStat("实时上传", Number.isFinite(tel.net_tx_bps) ? ("↑ " + fmtNetRate(tel.net_tx_bps)) : "—", "stat-tx")
      );
    } else {
      const msg = isLoading ? "正在读取…" : "等待刷新";
      mRow1.append(
        makeInlineMetric("CPU", "", msg, null, "bar-cpu", true),
        makeInlineMetric("内存", "", msg, null, "bar-mem", true),
        makeInlineMetric("硬盘", "", msg, null, "bar-disk", true)
      );
      mRow2.append(makeInlineStat("显卡", msg, "muted"), makeInlineStat("实时下载", msg, "muted"), makeInlineStat("实时上传", msg, "muted"));
    }
    const sample = tel && !tel.error ? tel : null;
    const own = sample?.process;
    const ownTitle = node("div", "Magterm 后台自身占用", "telemetry-scope");
    ownRow.append(
      makeInlineStat("设备 GPU", percent(sample?.gpu_percent), "stat-gpu"),
      makeInlineStat("本程序 CPU", percent(own?.cpu_percent), "muted"),
      makeInlineStat("本程序内存", Number.isFinite(own?.rss_mb) ? fmtCompactSize(Math.round(own.rss_mb)) : "—", "muted")
    );
    mBox.append(mRow1);
    const detail = node("details", undefined, "device-metrics-details");
    detail.open = deviceMetricsExpanded.has(n.name);
    detail.append(node("summary", "查看显卡、实时网速与后台占用"), mRow2, ownTitle, ownRow);
    detail.ontoggle = () => { if (detail.open) deviceMetricsExpanded.add(n.name); else deviceMetricsExpanded.delete(n.name); };
    mBox.append(detail);
    card.append(mBox);

    const foot = node("div", undefined, "node-card-foot");
    if (me?.admin && (n.is_local || ["ssh", "reliable_ssh"].includes(n.mode))) {
      const sudoBtn = node("button", undefined, "sudo-toggle" + (n.sudo_enabled ? " on" : ""));
      sudoBtn.type = "button";
      sudoBtn.append(node("i", undefined, "sudo-dot"), node("span", n.sudo_enabled ? "免输密码管理 · 已开" : "免输密码管理"));
      sudoBtn.disabled = sudoRequests.has(n.name);
      sudoBtn.onclick = () => toggleNodeSudo(n);
      foot.append(sudoBtn);
    } else {
      foot.append(document.createElement("span"));
    }

    const acts = node("div", undefined, "node-foot-acts");
    const dirs = node("button", "允许访问的文件夹", "ag-link");
    dirs.type = "button";
    dirs.onclick = async () => { await switchActiveNode(n.name); panel("workspaces", "directories"); };
    acts.append(dirs);
    if (me?.admin && n.online) {
      const previewBtn = node("button", "打开电脑上的网页", "ag-link");
      previewBtn.type = "button"; previewBtn.onclick = () => openPortPreview(n);
      acts.append(previewBtn);
    }
    if (!n.is_local && me?.admin) {
      if (!isGw && n.online && ["ssh", "reliable_ssh"].includes(n.mode)) {
        const hopBtn = node("button", "＋ 挂载下属电脑", "ag-link");
        hopBtn.type = "button";
        hopBtn.title = "以这台机器作为零安装 SSH 跳板，直接连接其内网中的其他电脑";
        hopBtn.onclick = () => openAddViaJump(n.name);
        acts.append(hopBtn);
      }
      if (["ssh", "reliable_ssh", "direct"].includes(n.mode)) {
        const editBtn = node("button", "修改连接", "ag-link");
        editBtn.type = "button";
        editBtn.onclick = () => startEditNode(n);
        acts.append(editBtn);
      }
      const delBtn = node("button", isGw ? "移除服务器" : "移除电脑", "ag-link");
      delBtn.type = "button"; delBtn.style.color = "var(--red)";
      delBtn.onclick = async () => {
        const promptText = isGw
          ? ("确定移除多头服务器「" + (n.label || n.name) + "」吗？\n\n将解除双方并网关系（保留对方独立主控数据）。")
          : n.mode === "relay"
          ? ("确定移除电脑「" + (n.label || n.name) + "」吗？\n\n若对方在线，将立即在对方电脑启动卸载程序（停止进程、清除自启动并删除受控端文件）；若当前离线，网关将在其下次联网时自动触发卸载。")
          : ("确定移除电脑「" + (n.label || n.name) + "」吗？（SSH 零安装节点，断开后对端无残留）");
        if (!confirm(promptText)) return;
        try {
          const res = await api("/nodes/" + encodeURIComponent(n.name), "DELETE");
          if (activeNode === n.name || activeNode.startsWith(n.name + "/")) await switchActiveNode("local");
          deviceSelection = "local";
          await refreshFleet(false);
          const st = res?.remote_uninstall;
          const msg = st === "started"
            ? ("已移除并在对方电脑启动自动卸载：" + (n.label || n.name))
            : st === "queued_on_relay"
            ? ("已移除并向网关下发吊销令（对方下次联网自动卸载）：" + (n.label || n.name))
            : st === "unbind_only"
            ? ("已解除并网关系（保留对方独立主控）：" + (n.label || n.name))
            : ("已断开并移除：" + (n.label || n.name));
          toast(msg);
        } catch (e) { showError(e); }
      };
      acts.append(delBtn);
    }
    foot.append(acts);
    card.append(foot);

    if (isGw) {
      const sec = node("section", undefined, "gateway-group");
      sec.append(card);
      if (me?.admin) {
        const addChildBtn = node("button", "＋ 向此服务器添加下属电脑", "primary");
        addChildBtn.type = "button";
        addChildBtn.disabled = !n.online;
        addChildBtn.onclick = () => openDeviceWizard(n.name);
        sec.append(addChildBtn);
      }
      gwEl.append(sec);
    } else {
      listEl.append(card);
    }
  }
}

let previewNode = "local";
async function refreshPortPreviews() {
  const list = $("port-preview-list"); list.replaceChildren();
  const rows = (await api("/port-previews")).filter(v => v.node === previewNode);
  for (const v of rows) {
    const row = node("div", undefined, "cap-controls");
    row.append(node("span", "端口 " + v.port + " · 已授权"));
    const stop = node("button", "关闭预览", "quiet");
    stop.type = "button";
    stop.onclick = async () => { try { await api("/port-previews/" + encodeURIComponent(v.id), "DELETE"); await refreshPortPreviews(); } catch (e) { showError(e); } };
    const reopen = node("button", "重新打开", "quiet");
    reopen.type="button";
    reopen.onclick=async()=>{try{
      const v2=await api("/port-previews/"+encodeURIComponent(v.id)+"/reopen","POST",{});
      const result=$("port-preview-result");result.replaceChildren();
      const link=node("a","打开预览","ag-link");link.href=v2.url;link.target="_blank";link.rel="noopener noreferrer";result.append(link);
    }catch(e){showError(e);}};
    row.append(reopen);
    row.append(stop); list.append(row);
  }
}
async function openPortPreview(n) {
  previewNode = n.name;
  $("port-preview-node").textContent = n.label || n.name;
  $("port-preview-result").replaceChildren();
  $("port-preview-dialog").showModal();
  try { await refreshPortPreviews(); } catch (e) { showError(e); }
}
$("port-preview-close")?.addEventListener("click", () => $("port-preview-dialog").close());
$("port-preview-form")?.addEventListener("submit", async e => {
  e.preventDefault();
  const result = $("port-preview-result"), btn = e.currentTarget.querySelector("button");
  btn.disabled = true; result.textContent = "正在建立连接…";
  try {
    const v = await api("/port-previews", "POST", {node:previewNode,port:Number($("port-preview-port").value),open_in_browser:document.documentElement.classList.contains("native-desktop")});
    result.replaceChildren();
    if (v.opened) result.textContent = "已请求在本机浏览器打开。";
    else {
      const a = node("a", "打开预览", "ag-link"); a.href = v.url; a.target = "_blank"; a.rel = "noopener noreferrer";
      result.append(a);
    }
    await refreshPortPreviews();
  } catch (err) { result.textContent = err.message; } finally { btn.disabled = false; }
});

function renderSSHHostCandidates() {
  const wrap = $("ssh-hosts-wrap"), box = $("ssh-hosts-list");
  if (!wrap || !box) return;
  box.replaceChildren();
  const existing = new Set(fleetNodes.map(n => n.ssh_target || n.name));
  const candidates = (sshHosts || []).filter(h => !existing.has(h.alias));
  wrap.hidden = candidates.length === 0 || wizardEditing || Boolean($("node-parent-gateway").value) || $("node-mode").value === "direct";
  for (const h of candidates) {
    const chip = node("button", "+ " + h.alias + (h.hostname && h.hostname !== h.alias ? (" (" + h.hostname + ")") : ""), "chip-btn");
    chip.type = "button";
    chip.onclick = () => {
      $("node-name").value = h.alias.toLowerCase().replace(/[^a-z0-9_-]/g, "-").slice(0, 48);
      $("node-label").value = h.alias;
      $("node-ssh-target").value = h.alias;
      $("node-ssh-port").value = h.port || 0;
    };
    box.append(chip);
  }
}

function renderEmbeddedRelaySettings() {
  const st = embeddedRelay;
  const badge = $("embedded-relay-badge"), btn = $("embedded-toggle-btn"), cp = $("embedded-copy-url"), prev = $("embedded-url-preview");
  if (!badge || !btn) return;
  const en = Boolean(st?.enabled);
  badge.textContent = en ? ("已开启 · 端口 " + st.port) : "未开启";
  btn.textContent = en ? "保存修改 / 关闭端口" : "开启直接连接端口";
  if ($("embedded-setting-host") && document.activeElement !== $("embedded-setting-host")) {
    $("embedded-setting-host").value = st?.public_host || st?.detected_host || "";
  }
  if ($("embedded-setting-port") && st?.port && document.activeElement !== $("embedded-setting-port")) {
    $("embedded-setting-port").value = st.port;
  }
  if (cp) cp.hidden = !en || !st?.url;
  if (prev) { prev.hidden = !en || !st?.url; prev.textContent = st?.url || ""; }
}

$("embedded-setting-form").onsubmit = async e => {
  e.preventDefault();
  try {
    const curEn = Boolean(embeddedRelay?.enabled);
    const host = $("embedded-setting-host").value.trim();
    const port = Number($("embedded-setting-port").value) || 18444;
    const sameParams = curEn && port === embeddedRelay.port && host === (embeddedRelay.public_host || embeddedRelay.detected_host || "");
    const nextEn = !sameParams;
    embeddedRelay = await api("/embedded-relay", "PUT", { enabled: nextEn, port, public_host: host, set_default: nextEn && !configuredRelay });
    renderEmbeddedRelaySettings();
    await refreshFleet(false);
    refreshMobileRemote().catch(() => {});
    toast(embeddedRelay.enabled ? ("内置公网回连已开启：" + embeddedRelay.url.split("#")[0]) : "已关闭本机内置回连");
  } catch (err) { showError(err); }
};
$("embedded-copy-url").onclick = () => {
  if (embeddedRelay?.url) navigator.clipboard.writeText(embeddedRelay.url).then(() => toast("已复制带 #pk_ 公钥钉扎的回连地址")).catch(() => {});
};

async function refreshRelaySettings() {
  if (!me?.admin) return;
  const session=api.stamp(),revision=api.revision();
  const [rv, ev] = await Promise.allSettled([api("/relay-settings"), api("/embedded-relay")]);
  if(session!==api.stamp()||revision!==api.revision()||!me?.admin)return;
  if (rv.status === "fulfilled") {
    configuredRelay = rv.value.address || "";
    if ($("relay-setting-url")&&document.activeElement!==$("relay-setting-url")) $("relay-setting-url").value = configuredRelay;
    if ($("relay-setting-status")) $("relay-setting-status").textContent = configuredRelay ? "已配置" : "未配置";
  }
  if (ev.status === "fulfilled") {
    embeddedRelay = ev.value;
    renderEmbeddedRelaySettings();
  }
}
$("relay-setting-form").onsubmit = async e => {
  e.preventDefault();
  const addr = $("relay-setting-url").value.trim();
  try {
    if (addr) await api("/relay/probe", "POST", { address: addr, save: true });
    else await api("/relay-settings", "PUT", { address: "" });
    await refreshFleet(false);
    await refreshMobileRemote().catch(() => {});
    toast(addr ? "公网中继验证通过并已保存" : "已清空中继配置");
  } catch (err) { showError(err); }
};
$("relay-setting-clear").onclick = async () => {
  try {
    await api("/relay-settings", "PUT", { address: "" });
    $("relay-setting-url").value = "";
    await refreshFleet(false);
    await refreshMobileRemote().catch(() => {});
    toast("已清空中继配置");
  } catch (err) { showError(err); }
};

function renderNearbySetting(v) {
  const b = $("nearby-toggle");
  if (!b) return;
  b.hidden = false;
  if ($("nearby-pair-open")) $("nearby-pair-open").hidden = false;
  $("nearby-binding").hidden = !v.bound;
  $("nearby-offer-create").disabled = !!v.bound || !v.enabled;
  $("nearby-binding-status").textContent = v.bound ? (v.expires > Date.now()/1000 ? "当前已绑定 · 有效期至 "+new Date(v.expires*1000).toLocaleString()+"（在线自动续期）" : "之前的绑定已过期") : "";
  if (v.bound || !v.enabled) { $("nearby-code-value").value=""; $("nearby-offer-code").hidden=true; }
  b.setAttribute("aria-pressed", String(!!v.enabled));
  b.textContent = "附近发现：" + (v.enabled ? "已开启" : "已关闭");
  b.title = "开启后可在同一 Wi-Fi 下扫描配对，不输入配对码不会授权任何操作";
}
$("nearby-toggle")?.addEventListener("click", async e => {
  const b = e.currentTarget; b.disabled = true;
  try {
    renderNearbySetting(await api("/nearby", "PUT", { enabled: b.getAttribute("aria-pressed") !== "true" }));
    await refreshFleet(false);
  } catch (err) { showError(err); } finally { b.disabled = false; }
});

async function openNearbyPairingModal() {
  $("nearby-pair-result").textContent = "";
  $("nearby-pair-dialog").showModal();
  try {
    let st = await api("/nearby");
    if (!st.enabled) {
      st = await api("/nearby", "PUT", { enabled: true });
      await refreshFleet(false);
    }
    renderNearbySetting(st);
  } catch (e) { showError(e); }
}
$("nearby-pair-open")?.addEventListener("click", openNearbyPairingModal);
$("wizard-nearby-shortcut")?.addEventListener("click", () => {
  if (wizardDialog.open) wizardDialog.close();
  openNearbyPairingModal();
});
$("nearby-pair-close")?.addEventListener("click", () => $("nearby-pair-dialog").close());
$("nearby-unbind")?.addEventListener("click", async e => {
  const b=e.currentTarget;b.disabled=true;
  try {renderNearbySetting(await api("/nearby/binding","DELETE"));$("nearby-pair-result").textContent="本机绑定已解除";}
  catch(err){showError(err);}finally{b.disabled=false;}
});
$("nearby-offer-create")?.addEventListener("click", async () => {
  try {
    const v = await api("/nearby/pair-window", "POST", {});
    $("nearby-code-value").value = v.code;
    $("nearby-offer-code").hidden = false;
    $("nearby-pair-result").textContent = "配对窗口已打开，5 分钟内仅能成功配对一次。";
  } catch (e) { $("nearby-pair-result").textContent = e.message; }
});
$("nearby-code-copy")?.addEventListener("click", () => navigator.clipboard.writeText($("nearby-code-value").value).catch(showError));
$("nearby-offer-stop")?.addEventListener("click", async () => {
  try { await api("/nearby/pair-window", "DELETE"); $("nearby-code-value").value = ""; $("nearby-offer-code").hidden = true; }
  catch (e) { showError(e); }
});
$("nearby-scan")?.addEventListener("click", async () => {
  const list = $("nearby-offers"); list.textContent = "正在查找…";
  try {
    const offers = await api("/nearby/offers"); list.replaceChildren();
    for (const o of offers) {
      list.append(node("div", o.node + " · " + o.pin.slice(-12) + " · " + o.addresses.join(", ") + "（未授权）", "ag-ver"));
    }
    if (!offers.length) list.textContent = "未找到已打开配对窗口的设备";
  } catch (e) { list.textContent = e.message; }
});
$("nearby-pair-form")?.addEventListener("submit", async e => {
  e.preventDefault(); const b=e.currentTarget.querySelector("button"); b.disabled=true;
  const result=$("nearby-pair-result");
  try {
    const n=await api("/nearby/pair","POST",{code:$("nearby-pair-code").value,label:$("nearby-pair-label").value});
    $("nearby-pair-code").value="";
    result.textContent="已登记 "+n.label+"，等待设备上线。";
    await refreshFleet(false);
  } catch (err) { result.textContent=err.message; } finally {b.disabled=false;}
});

let topologyFlight=null;
function refreshTopology(){
  const session=api.stamp(),revision=api.revision(),key=JSON.stringify([session,revision]);
  if(topologyFlight?.key===key)return topologyFlight.promise;
  const promise=api("/topology").then(snap=>{
    if(api.stamp()!==session||api.revision()!==revision||!me)return;
    applyTopology(snap);populateNodeSelects();renderNodesMatrix(false);
    if(wizardDialog.open){populateDeviceVia();renderSSHHostCandidates();}
    checkPendingInviteOnline();
    if(me.admin)renderClients(clientsCache,false);
  }).finally(()=>{if(topologyFlight?.promise===promise)topologyFlight=null;});
  topologyFlight={key,promise};return promise;
}
async function refreshFleet(withSSH=false){
  const tasks=[refreshTopology()];
  if(withSSH&&me?.admin){
    const session=api.stamp(),revision=api.revision();
    const valid=()=>api.stamp()===session&&api.revision()===revision&&me?.admin;
    tasks.push(api("/ssh-hosts").then(v=>{if(valid()){sshHosts=v||[];if(wizardDialog.open)renderSSHHostCandidates();}}));
    tasks.push(api("/nearby").then(v=>{if(valid())renderNearbySetting(v);}));
  }
  const [result]=await Promise.allSettled(tasks);
  if(result.status==="rejected")throw result.reason;
}
$("refresh-nodes-btn").onclick = () => refreshFleet(true).then(() => toast("已刷新设备拓扑")).catch(showError);

function generatedDeviceName(label, target = "") {
  const s = (label || target || "node").toLowerCase().replace(/[^a-z0-9_-]+/g, "-").replace(/^-+|-+$/g, "");
  return (s && /^[a-z0-9]/.test(s) ? s : ("node-" + Math.random().toString(36).slice(2, 6))).slice(0, 48);
}

/* ---------- One-Screen Role-First Device Dialog (电脑 / 网关 / 服务器) ---------- */
const wizardDialog = $("node-editor-card");
let shortJoinCountdownTimer = 0;
function stopShortJoinCountdown() {
  clearInterval(shortJoinCountdownTimer);
  shortJoinCountdownTimer = 0;
}

function populateDeviceVia() {
  const hopSel = $("node-route-hop");
  if (hopSel) {
    const prevHop = hopSel.value;
    hopSel.replaceChildren();
    hopSel.append(new Option("本机直接连接", ""));
    const sshJumpers = fleetNodes.filter(n => !n.is_local && ["ssh", "reliable_ssh"].includes(n.mode));
    for (const h of sshJumpers) {
      const opt = new Option("经由：" + (h.label || h.name) + (h.online ? "（零安装 SSH 跳板）" : " · 离线"), "jump:" + h.name);
      opt.disabled = !h.online;
      hopSel.append(opt);
    }
    if (topRole === "terminal") {
      const gws = fleetNodes.filter(n => !n.is_local && isGatewayNode(n));
      for (const g of gws) {
        const opt = new Option("挂在多头服务器：" + (g.label || g.name) + (g.online ? " 下" : " · 离线"), "gw:" + g.name);
        opt.disabled = !g.online;
        hopSel.append(opt);
      }
    } else if (topRole === "server") {
      hopSel.append(new Option("填入现成 Magterm 服务器 HTTP 地址与口令", "http_direct"));
    }
    if ([...hopSel.options].some(o => o.value === prevHop && !o.disabled)) hopSel.value = prevHop;
  }
  const viaSel = $("device-via");
  if (viaSel) {
    const prevVia = viaSel.value;
    viaSel.replaceChildren();
    viaSel.append(new Option("归属当前主控（本机）", ""));
    const gws = fleetNodes.filter(n => !n.is_local && isGatewayNode(n));
    for (const g of gws) {
      const o = new Option("归属服务器：" + (g.label || g.name) + (g.online ? "" : " · 离线"), g.name);
      o.disabled = !g.online;
      viaSel.append(o);
    }
    if ([...viaSel.options].some(o => o.value === prevVia && !o.disabled)) viaSel.value = prevVia;
    if ($("invite-via-row")) $("invite-via-row").hidden = topRole !== "terminal" || gws.length === 0;
  }
}

function populateRelayDeployHosts() {
  const sel = $("wizard-relay-node");
  if (!sel) return;
  const prev = sel.value;
  sel.replaceChildren();
  const hosts = fleetNodes.filter(n => ["ssh", "reliable_ssh"].includes(n.mode));
  for (const h of hosts) {
    const o = new Option((h.label || h.name) + (h.online ? "" : " · 离线"), h.name);
    o.disabled = !h.online;
    sel.append(o);
  }
  sel.append(new Option("输入其他云服务器 SSH 地址…", ""));
  sel.value = hosts.some(h => h.name === prev && h.online) ? prev : (hosts.find(h => h.online)?.name || "");
  syncRelayDeployManual();
}
function syncRelayDeployManual() {
  const manual = !$("wizard-relay-node").value;
  $("wizard-relay-new-host").hidden = !manual;
  $("wizard-relay-ssh-port-row").hidden = !manual;
  $("wizard-relay-ssh").required = manual;
}
$("wizard-relay-node").onchange = syncRelayDeployManual;

function syncDirectModeFields() {
  const hopVal = $("node-route-hop")?.value || "";
  const isHTTP = hopVal === "http_direct" || $("node-mode").value === "direct";
  if ($("node-target-col")) $("node-target-col").hidden = isHTTP;
  $("node-http-fields").hidden = !isHTTP;
  $("node-ssh-fields").hidden = isHTTP;
  $("node-ssh-target").required = !isHTTP;
  $("node-password-row").hidden = isHTTP || wizardEditing;
  $("node-url").required = isHTTP;
  $("node-token").required = isHTTP && !wizardEditing;
  renderSSHHostCandidates();
}
$("node-mode").onchange = syncDirectModeFields;
$("node-route-hop").onchange = syncDirectModeFields;

function syncInviteCarrierUI() {
  const mode = $("invite-carrier-mode").value;
  const isLocal = mode === "local";
  $("invite-cloud-box").hidden = isLocal;
  $("invite-local-box").hidden = !isLocal;
  const sumEl = $("invite-carrier-summary");
  if (sumEl) {
    const cloudAddr = $("invite-relay-url").value.trim() || configuredRelay;
    sumEl.textContent = isLocal
      ? ("当前通道：直连本机内置加密端口 :" + ($("invite-embedded-port").value || 18444) + " · 点击可切换")
      : (cloudAddr ? ("当前通道：经中继网关 " + relayHostLabel(cloudAddr) + " · 点击可切换") : "当前未配置公网网关 · 点击可填入网关网址或切到本机端口");
  }
}
$("invite-carrier-mode").onchange = syncInviteCarrierUI;
$("invite-relay-url").oninput = syncInviteCarrierUI;
$("invite-embedded-port").oninput = syncInviteCarrierUI;

function syncRoleDialogUI() {
  $("wizard-error").hidden = true;
  deviceRole = topRole === "server" ? "gateway" : "terminal";
  $("wizard-role-bar").hidden = wizardEditing;
  for (const b of wizardDialog.querySelectorAll("[data-top-role]")) {
    const on = b.dataset.topRole === topRole;
    b.classList.toggle("active", on);
    b.setAttribute("aria-selected", String(on));
  }

  if (wizardEditing) {
    $("connect-method-bar").hidden = true;
    $("relay-method-bar").hidden = true;
    $("node-hop-row").hidden = false;
    $("device-direct-form").hidden = false;
    $("device-invite-pane").hidden = true;
    $("wizard-relay-form").hidden = true;
    $("wizard-relay-deploy-form").hidden = true;
    $("wizard-embedded-form").hidden = true;
    $("wizard-status-box").hidden = true;
    $("node-submit-btn").hidden = false;
    $("node-submit-btn").textContent = "保存修改";
    $("wizard-relay-submit").hidden = true;
    $("wizard-relay-deploy-submit").hidden = true;
    $("wizard-embedded-submit").hidden = true;
    $("wizard-relay-retry").hidden = true;
    $("wizard-done").hidden = true;
    $("cancel-node-edit").hidden = false;
    $("cancel-node-edit").textContent = "取消";
    syncDirectModeFields();
    return;
  }

  const isRelayRole = topRole === "relay";
  const isServerRole = topRole === "server";
  $("node-editor-title").textContent = isRelayRole ? "新建中继网关" : isServerRole ? "新建多头服务器" : "添加电脑";
  $("node-editor-hint").textContent = isRelayRole
    ? "Relay 盲中继站：仅转发端到端加密流量，无数据库、不见明文、零执行权限"
    : isServerRole
    ? "第二台 Magterm 主控服务器：自动部署服务并与当前主控双向共享机群"
    : "纯执行终端：SSH 零安装直通（支持经路由器跳板），或仅启动零端口外连代理";

  $("connect-method-bar").hidden = isRelayRole;
  $("relay-method-bar").hidden = !isRelayRole;
  if ($("wizard-nearby-shortcut")) $("wizard-nearby-shortcut").hidden = isServerRole;
  if ($("tab-method-direct")) $("tab-method-direct").textContent = isServerRole ? "SSH 一键安装服务并并网" : "SSH 秒连 / 路由器跳板（零安装）";
  if ($("tab-method-invite")) $("tab-method-invite").textContent = isServerRole ? "无账号 · 生成 8 位并网码" : "无账号 · 8 位验证码连入";
  if ($("invite-label-caption")) $("invite-label-caption").textContent = isServerRole ? "给这台多头服务器起个名字" : "给这台电脑起个名字";
  if ($("create-invite-btn")) $("create-invite-btn").textContent = isServerRole ? "生成服务器并网码" : "生成 8 位连接码";

  for (const b of wizardDialog.querySelectorAll("[data-device-method]")) {
    b.classList.toggle("active", b.dataset.deviceMethod === deviceMethod);
  }
  for (const b of wizardDialog.querySelectorAll("[data-relay-mode]")) {
    b.classList.toggle("active", b.dataset.relayMode === relayMode);
  }

  populateDeviceVia();

  const showRelayProgress = isRelayRole && relayMode === "deploy-relay" && (wizardBusy || wizardSettled || relayDeployFailed);
  $("device-direct-form").hidden = isRelayRole || deviceMethod !== "direct";
  $("device-invite-pane").hidden = isRelayRole || deviceMethod !== "invite";
  $("wizard-relay-form").hidden = !isRelayRole || relayMode !== "register-relay";
  $("wizard-relay-deploy-form").hidden = !isRelayRole || relayMode !== "deploy-relay" || showRelayProgress;
  $("wizard-embedded-form").hidden = !isRelayRole || relayMode !== "embedded-relay";
  $("wizard-status-box").hidden = !(showRelayProgress || (deviceMethod === "invite" && pendingInvite));

  if (!isRelayRole && deviceMethod === "direct") {
    syncDirectModeFields();
  } else if (!isRelayRole && deviceMethod === "invite") {
    syncInviteCarrierUI();
  } else if (isRelayRole && relayMode === "deploy-relay" && !showRelayProgress) {
    populateRelayDeployHosts();
  }

  $("node-submit-btn").hidden = isRelayRole || deviceMethod !== "direct";
  $("node-submit-btn").textContent = isServerRole ? "一键安装服务并并网" : "立即连入（零安装）";
  $("wizard-relay-submit").hidden = !isRelayRole || relayMode !== "register-relay";
  $("wizard-relay-deploy-submit").hidden = !isRelayRole || relayMode !== "deploy-relay" || showRelayProgress;
  $("wizard-embedded-submit").hidden = !isRelayRole || relayMode !== "embedded-relay";
  $("wizard-relay-retry").hidden = !relayDeployFailed;
  $("wizard-done").hidden = !wizardSettled;
  $("cancel-node-edit").hidden = wizardSettled && !pendingInvite;
  $("cancel-node-edit").textContent = pendingInvite && !wizardSettled ? "取消邀请" : "关闭";
}

for (const b of wizardDialog.querySelectorAll("[data-top-role]")) {
  b.onclick = () => {
    if (wizardBusy) return;
    topRole = b.dataset.topRole;
    relayDeployFailed = false;
    if (!pendingInvite) wizardSettled = false;
    syncRoleDialogUI();
  };
}
for (const b of wizardDialog.querySelectorAll("[data-device-method]")) {
  b.onclick = () => {
    if (wizardBusy) return;
    deviceMethod = b.dataset.deviceMethod;
    syncRoleDialogUI();
  };
}
for (const b of wizardDialog.querySelectorAll("[data-relay-mode]")) {
  b.onclick = () => {
    if (wizardBusy) return;
    relayMode = b.dataset.relayMode;
    relayDeployFailed = false;
    wizardSettled = false;
    syncRoleDialogUI();
  };
}

function resetWizard() {
  clearInterval(inviteWatchTimer); inviteWatchTimer = 0;
  stopShortJoinCountdown();
  pendingInvite = null; mintedPoly = null;
  topRole = "terminal"; deviceRole = "terminal"; relayMode = "register-relay"; deviceMethod = "direct";
  wizardEditing = false; wizardBusy = false; wizardSettled = false; relayDeployFailed = false;
  $("node-form").reset(); $("device-invite-form").reset(); $("wizard-embedded-form").reset();
  $("wizard-relay-deploy-form").reset(); $("wizard-relay-form").reset();
  $("node-editing-id").value = ""; $("node-parent-gateway").value = ""; $("node-name").disabled = false;
  $("node-mode").value = "reliable_ssh";
  $("invite-result").hidden = true;
  if ($("short-join-card")) $("short-join-card").hidden = true;
  if ($("poly-offline-details")) $("poly-offline-details").open = false;
  $("wizard-relay-log").hidden = true; $("wizard-relay-log").replaceChildren();
  $("wizard-status-box").hidden = true;
  $("wizard-embedded-host").value = embeddedRelay?.public_host || embeddedRelay?.detected_host || "";
  $("wizard-embedded-port").value = embeddedRelay?.port || 18444;
  $("wizard-relay-url").value = configuredRelay || "";
  $("invite-embedded-host").value = embeddedRelay?.public_host || embeddedRelay?.detected_host || "";
  $("invite-embedded-port").value = embeddedRelay?.port || 18444;
  $("invite-relay-url").value = configuredRelay || "";
  $("invite-carrier-mode").value = configuredRelay ? "cloud" : "local";
  populateDeviceVia();
  syncRoleDialogUI();
}

function openDeviceDialog(initialRole = "terminal", initialMethod = "direct") {
  resetWizard();
  topRole = initialRole;
  deviceMethod = initialMethod;
  if (initialRole === "relay") {
    relayMode = configuredRelay ? "register-relay" : (fleetNodes.some(n => ["ssh", "reliable_ssh"].includes(n.mode) && n.online) ? "deploy-relay" : "register-relay");
  }
  syncRoleDialogUI();
  wizardDialog.showModal();
}

function openDeviceWizard(parentGateway = "") {
  openDeviceDialog("terminal", "direct");
  if (parentGateway) {
    populateDeviceVia();
    $("node-route-hop").value = "gw:" + parentGateway;
    $("device-via").value = parentGateway;
    syncDirectModeFields();
  }
}

function openAddViaJump(jumpNodeName) {
  openDeviceDialog("terminal", "direct");
  populateDeviceVia();
  $("node-route-hop").value = "jump:" + jumpNodeName;
  syncDirectModeFields();
  setTimeout(() => $("node-ssh-target")?.focus(), 30);
}

function openQuickInvite(routeMode) {
  openDeviceDialog("terminal", "invite");
  $("invite-carrier-mode").value = routeMode === "local" ? "local" : "cloud";
  syncInviteCarrierUI();
  setTimeout(() => $("invite-label")?.focus(), 30);
}

async function cancelWizard() {
  if (wizardBusy) return;
  clearInterval(inviteWatchTimer); inviteWatchTimer = 0;
  stopShortJoinCountdown();
  if (pendingInvite && !wizardSettled) {
    const inv = pendingInvite; pendingInvite = null;
    try {
      if (inv.parent) await api("/nodes/" + encodeURIComponent(inv.parent) + "/nodes/" + encodeURIComponent(inv.name), "DELETE");
      else await api("/nodes/" + encodeURIComponent(inv.name), "DELETE");
      await refreshFleet(false);
      toast("已取消未完成的接入邀请");
    } catch {}
  }
  if (wizardDialog.open) wizardDialog.close();
}

$("open-add-node").onclick = () => { panel("workspaces"); openDeviceDialog("terminal", "direct"); };
if ($("open-add-relay")) $("open-add-relay").onclick = () => { panel("workspaces"); openDeviceDialog("relay"); };
if ($("open-add-server")) $("open-add-server").onclick = () => { panel("workspaces"); openDeviceDialog("server", "direct"); };
wizardDialog.addEventListener("close",()=>{clearInterval(inviteWatchTimer);inviteWatchTimer=0;stopShortJoinCountdown();});
$("wizard-close").onclick = cancelWizard;
$("cancel-node-edit").onclick = cancelWizard;
$("wizard-done").onclick = () => { clearInterval(inviteWatchTimer); stopShortJoinCountdown(); pendingInvite = null; wizardDialog.close(); };
$("wizard-relay-retry").onclick = () => { relayDeployFailed = false; syncRoleDialogUI(); };

function startEditNode(n, parentGw = null) {
  resetWizard();
  wizardEditing = true;
  populateDeviceVia();
  $("node-editing-id").value = n.name;
  $("node-parent-gateway").value = parentGw?.name || "";
  const jp = nodeJumpParent(n);
  if (n.mode === "direct") $("node-route-hop").value = "http_direct";
  else if (jp) $("node-route-hop").value = "jump:" + jp;
  else $("node-route-hop").value = "";
  $("node-editor-title").textContent = "修改连接：" + (n.label || n.name);
  $("node-editor-hint").textContent = "调整地址、跳板路径或工作目录后保存即可生效";
  $("node-name").value = n.name; $("node-name").disabled = true;
  $("node-label").value = n.label || n.name;
  $("node-mode").value = ["ssh", "reliable_ssh", "direct"].includes(n.mode) ? n.mode : "reliable_ssh";
  $("node-ssh-target").value = n.ssh_target || "";
  $("node-ssh-port").value = n.ssh_port || 0;
  $("node-default-cwd").value = n.default_cwd || "~";
  $("node-tags").value = (n.tags || []).filter(t => t !== "role:gateway" && !t.startsWith("via:")).join(", ");
  $("node-url").value = n.url || "";
  syncRoleDialogUI();
  wizardDialog.showModal();
}

/* Form Handlers */
$("wizard-embedded-form").onsubmit = async e => {
  e.preventDefault();
  $("wizard-error").hidden = true; wizardBusy = true;
  const btn = $("wizard-embedded-submit"); btn.disabled = true;
  try {
    const host = $("wizard-embedded-host").value.trim();
    const port = Number($("wizard-embedded-port").value) || 18444;
    const setDef = $("wizard-embedded-default").checked;
    embeddedRelay = await api("/embedded-relay", "PUT", { enabled: true, port, public_host: host, set_default: setDef });
    renderEmbeddedRelaySettings();
    deviceSelection = embeddedSelectionID;
    wizardDialog.close();
    await refreshFleet(false);
    toast("本机直连端口已开启：" + embeddedRelay.url.split("#")[0]);
  } catch (err) {
    $("wizard-error").textContent = err.message || String(err); $("wizard-error").hidden = false;
  } finally { wizardBusy = false; btn.disabled = false; }
};

$("wizard-relay-form").onsubmit = async e => {
  e.preventDefault();
  $("wizard-error").hidden = true; wizardBusy = true;
  const btn = $("wizard-relay-submit"); btn.disabled = true;
  try {
    const addr = $("wizard-relay-url").value.trim();
    const h = await api("/relay/probe", "POST", { address: addr, save: true });
    configuredRelay = h.address;
    deviceSelection = relaySelectionID;
    wizardDialog.close();
    await refreshFleet(false);
    toast("中继网关已连通并设为默认 (" + h.latency_ms + "ms)");
  } catch (err) {
    $("wizard-error").textContent = err.message || String(err); $("wizard-error").hidden = false;
  } finally { wizardBusy = false; btn.disabled = false; }
};

$("wizard-relay-deploy-form").onsubmit = async e => {
  e.preventDefault();
  $("wizard-error").hidden = true; wizardBusy = true; relayDeployFailed = false; wizardSettled = false;
  $("wizard-status-box").hidden = false;
  $("wizard-progress").hidden = false; $("wizard-progress").classList.remove("settled");
  $("wizard-progress-title").textContent = "正在通过 SSH 部署独立 HTTPS 盲中继…";
  $("wizard-progress-note").textContent = "自动拉取二进制、签发 #pk_ 公钥钉扎并校验公网端口连通性";
  $("wizard-relay-log").replaceChildren(); $("wizard-relay-log").hidden = true;
  syncRoleDialogUI();
  try {
    const res = await api("/relay/deploy", "POST", {
      node: $("wizard-relay-node").value,
      ssh_target: $("wizard-relay-ssh").value.trim(),
      ssh_port: Number($("wizard-relay-ssh-port").value) || 0,
      password: $("wizard-relay-password").value,
      host: $("wizard-relay-host").value.trim(),
      port: Number($("wizard-relay-port").value) || 18444
    });
    const logBox = $("wizard-relay-log");
    for (const s of (res.steps || [])) logBox.append(node("li", "✓ " + s));
    logBox.hidden = !logBox.childElementCount;
    configuredRelay = res.relay.address;
    deviceSelection = relaySelectionID;
    wizardSettled = true;
    $("wizard-progress").classList.add("settled");
    $("wizard-progress-title").textContent = "✓ 中继网关部署成功";
    $("wizard-progress-note").textContent = res.relay.address;
    await refreshFleet(false);
  } catch (err) {
    relayDeployFailed = true;
    $("wizard-progress").classList.add("settled");
    $("wizard-progress-title").textContent = "自动部署未完成";
    $("wizard-progress-note").textContent = err.message || String(err);
  } finally {
    wizardBusy = false;
    syncRoleDialogUI();
  }
};

$("node-form").onsubmit = async e => {
  e.preventDefault();
  $("wizard-error").hidden = true;
  const btn = $("node-submit-btn"); btn.disabled = true; wizardBusy = true;
  const editing = $("node-editing-id").value;
  const hopVal = $("node-route-hop")?.value || "";
  const jumpHost = hopVal.startsWith("jump:") ? hopVal.slice(5) : "";
  const parentGw = $("node-parent-gateway").value || (hopVal.startsWith("gw:") ? hopVal.slice(3) : "");
  const mode = hopVal === "http_direct" ? "direct" : $("node-mode").value;
  let sshTarget = $("node-ssh-target").value.trim();
  const sshUser = $("node-ssh-user").value.trim();
  if (mode !== "direct" && sshUser && sshTarget && !sshTarget.includes("@")) sshTarget = sshUser + "@" + sshTarget;
  const fallbackLabel = mode === "direct"
    ? (($("node-url").value.trim().replace(/^https?:\/\//, "")) || "远端服务器")
    : (sshTarget.includes("@") ? sshTarget.split("@")[1] : sshTarget);
  const finalLabel = $("node-label").value.trim() || fallbackLabel;
  const rawTags = $("node-tags").value.split(",").map(s => s.trim()).filter(t => t && !t.startsWith("via:"));
  if ((deviceRole === "gateway" || (editing && isGatewayNode(fleetNodes.find(x => x.name === editing)))) && !rawTags.includes("role:gateway")) {
    rawTags.push("role:gateway");
  }
  const payload = {
    name: (editing || $("node-name").value).trim() || generatedDeviceName(finalLabel, sshTarget),
    label: finalLabel,
    mode,
    ssh_target: mode === "direct" ? "" : sshTarget,
    ssh_port: Number($("node-ssh-port").value) || 0,
    jump_host: mode === "direct" ? "" : jumpHost,
    default_cwd: $("node-default-cwd").value.trim() || "~",
    url: mode === "direct" ? $("node-url").value.trim() : "",
    token: mode === "direct" ? $("node-token").value.trim() : "",
    tags: rawTags
  };
  const pw = $("node-ssh-password").value;
  try {
    let view;
    if (parentGw) {
      const base = "/nodes/" + encodeURIComponent(parentGw) + "/nodes";
      view = editing
        ? await api(base + "/" + encodeURIComponent(editing), "PATCH", payload)
        : await api(base, "POST", pw ? { ...payload, password: pw } : payload);
      deviceSelection = parentGw + "/" + payload.name;
    } else if (editing) {
      view = await api("/nodes/" + encodeURIComponent(editing), "PATCH", payload);
      deviceSelection = payload.name;
    } else if (pw || deviceRole === "gateway") {
      view = await api("/device-setup", "POST", { ...payload, role: deviceRole, password: pw });
      deviceSelection = view.name || payload.name;
    } else {
      view = await api("/nodes", "POST", payload);
      deviceSelection = payload.name;
    }
    wizardDialog.close();
    await refreshFleet(true);
    toast((editing ? "已保存修改：" : (deviceRole === "gateway" ? "已部署并并网服务器：" : "已连入电脑：")) + finalLabel);
  } catch (err) {
    $("wizard-error").textContent = err.message || String(err); $("wizard-error").hidden = false;
  } finally { btn.disabled = false; wizardBusy = false; }
};

function renderShortJoinCard(data) {
  const card = $("short-join-card");
  if (!card) return;
  stopShortJoinCountdown();
  if (!data || !data.short_code || !data.claim_url) {
    card.hidden = true;
    return;
  }
  card.hidden = false;
  $("short-join-url").textContent = data.claim_url;
  $("short-join-code").textContent = data.short_code;
  $("short-join-irm").textContent = data.irm_cmd || "";
  $("short-join-curl").textContent = data.curl_cmd || "";
  if ($("short-join-trust-hint")) $("short-join-trust-hint").hidden = !(data.curl_cmd || "").includes("--pinnedpubkey");
  const expAt = Number(data.short_expires_at) || (Date.now() + 300000);
  const ttlEl = $("short-join-ttl");
  const tick = () => {
    const remSec = Math.max(0, Math.ceil((expAt - Date.now()) / 1000));
    if (remSec <= 0) {
      ttlEl.textContent = "已过期 · 请点换码";
      ttlEl.className = "gate-pill stopped";
      stopShortJoinCountdown();
      return;
    }
    const mm = String(Math.floor(remSec / 60)).padStart(2, "0");
    const ss = String(remSec % 60).padStart(2, "0");
    ttlEl.textContent = mm + ":" + ss + " 内有效";
    ttlEl.className = remSec <= 60 ? "gate-pill" : "gate-pill ok";
  };
  tick();
  shortJoinCountdownTimer = setInterval(tick, 1000);
}

if ($("short-join-refresh")) {
  $("short-join-refresh").onclick = async () => {
    if (!pendingInvite?.name) return;
    const btn = $("short-join-refresh");
    btn.disabled = true;
    try {
      const path = pendingInvite.parent
        ? ("/nodes/" + encodeURIComponent(pendingInvite.parent) + "/relay/join/refresh")
        : "/relay/join/refresh";
      const next = await api(path, "POST", { name: pendingInvite.name });
      mintedPoly = { ...(mintedPoly || {}), ...next };
      renderShortJoinCard(mintedPoly);
      renderPolyTab(activePolyTab);
      toast("已换新 5 分钟一次性验证码（旧码已作废）");
    } catch (e) { showError(e); } finally { btn.disabled = false; }
  };
}
for (const [btnID, srcID, tip] of [
  ["copy-short-url", "short-join-url", "已复制取令短网址"],
  ["copy-short-code", "short-join-code", "已复制 8 位验证码"],
  ["copy-short-irm", "short-join-irm", "已复制 PowerShell 一行连接命令"],
  ["copy-short-curl", "short-join-curl", "已复制 curl 一行连接命令"]
]) {
  if ($(btnID)) {
    $(btnID).onclick = async () => {
      try { await navigator.clipboard.writeText($(srcID).textContent || ""); toast(tip); } catch {}
    };
  }
}

function renderPolyTab(rt) {
  activePolyTab = rt;
  for (const b of document.querySelectorAll("#poly-runtime-tabs .seg")) {
    const isGwOnly = deviceRole === "gateway" && ["sh_cmd", "ps1_cmd", "python_cmd", "node_cmd"].includes(b.dataset.rt);
    b.hidden = isGwOnly;
    b.classList.toggle("active", b.dataset.rt === rt);
  }
  if (mintedPoly) $("poly-cmd-box").textContent = mintedPoly[rt] || "";
}
for (const b of document.querySelectorAll("#poly-runtime-tabs .seg")) b.onclick = () => renderPolyTab(b.dataset.rt);
$("copy-poly-cmd").onclick = async () => {
  try {
    await navigator.clipboard.writeText($("poly-cmd-box").textContent);
    toast("已复制离线接入脚本");
  } catch {}
};

function checkPendingInviteOnline() {
  if (!pendingInvite || wizardSettled || !wizardDialog.open) return;
  const targetRoute = pendingInvite.parent ? (pendingInvite.parent + "/" + pendingInvite.name) : pendingInvite.name;
  const hit = pendingInvite.parent
    ? routedDevices.find(x => x.name === targetRoute && x.online)
    : fleetNodes.find(x => x.name === pendingInvite.name && x.online);
  if (hit) {
    wizardSettled = true;
    clearInterval(inviteWatchTimer); inviteWatchTimer = 0;
    stopShortJoinCountdown();
    deviceSelection = targetRoute;
    $("wizard-status-box").hidden = false;
    $("wizard-progress").hidden = false; $("wizard-progress").classList.add("settled");
    $("wizard-progress-title").textContent = "✓ 已成功连入上线！";
    $("wizard-progress-note").textContent = (hit.label || hit.name) + " · " + (hit.path?.transport === "direct" ? "局域网 E2EE 直连已锁定" : "双向 TLS 端到端加密已建立");
    if ($("short-join-card")) $("short-join-card").hidden = true;
    syncRoleDialogUI();
    renderNodesMatrix();
    toast("已连入上线：" + (hit.label || hit.name));
  }
}

$("device-invite-form").onsubmit = async e => {
  e.preventDefault();
  $("wizard-error").hidden = true;
  const btn = $("create-invite-btn"); btn.disabled = true; wizardBusy = true;
  if (pendingInvite && !wizardSettled) {
    const prev = pendingInvite; pendingInvite = null;
    try {
      if (prev.parent) await api("/nodes/" + encodeURIComponent(prev.parent) + "/nodes/" + encodeURIComponent(prev.name), "DELETE");
      else await api("/nodes/" + encodeURIComponent(prev.name), "DELETE");
    } catch {}
  }
  const label = $("invite-label").value.trim();
  const name = $("invite-name").value.trim() || generatedDeviceName(label);
  const parentGw = topRole === "terminal" ? ($("device-via")?.value || "") : "";
  const carrierMode = $("invite-carrier-mode").value;
  try {
    let relayTarget = "";
    if (carrierMode === "local") {
      const host = $("invite-embedded-host").value.trim();
      const port = Number($("invite-embedded-port").value) || 18444;
      embeddedRelay = await api("/embedded-relay", "PUT", { enabled: true, port, public_host: host, set_default: !configuredRelay });
      renderEmbeddedRelaySettings();
      relayTarget = embeddedRelay.url;
    } else {
      relayTarget = $("invite-relay-url").value.trim() || configuredRelay || (embeddedRelay?.enabled ? embeddedRelay.url : "");
      if (!relayTarget) {
        const port = Number($("invite-embedded-port").value) || 18444;
        embeddedRelay = await api("/embedded-relay", "PUT", { enabled: true, port, public_host: "", set_default: true });
        renderEmbeddedRelaySettings();
        relayTarget = embeddedRelay.url;
      } else if ($("invite-relay-url").value.trim() && $("invite-relay-url").value.trim() !== configuredRelay) {
        await api("/relay-settings", "PUT", { address: relayTarget });
        configuredRelay = relayTarget;
      }
    }

    if (parentGw) {
      mintedPoly = await api("/nodes/" + encodeURIComponent(parentGw) + "/relay/join", "POST", { name, label, relay: relayTarget });
    } else {
      mintedPoly = await api("/relay/join", "POST", { name, label, role: deviceRole, relay: relayTarget });
    }
    pendingInvite = { name: mintedPoly.name, parent: parentGw };
    wizardSettled = false;
    $("wizard-status-box").hidden = false;
    $("wizard-progress").hidden = false; $("wizard-progress").classList.remove("settled");
    $("wizard-progress-title").textContent = "等待对方输入 8 位验证码连入…";
    $("wizard-progress-note").textContent = "中继通道：" + (mintedPoly.relay || relayTarget).split("#")[0];
    $("invite-result").hidden = false;
    $("invite-result-title").textContent = deviceRole === "gateway"
      ? "在第二台服务器上网页取令，或复制一行短命令并网"
      : "在对方电脑打开短网址输码，或终端复制一行短命令";
    $("invite-result-status").textContent = deviceRole === "gateway"
      ? "对方将启动多头主控服务并与本机自动共享机群；验证码用过 1 次或输错 3 次即毁。"
      : "对方仅启动零端口纯外连代理（不起服务端口与主控台）；验证码用过 1 次或输错 3 次即毁。";
    renderShortJoinCard(mintedPoly);
    renderPolyTab(deviceRole === "gateway" ? "install_cmd" : "sh_cmd");
    syncRoleDialogUI();
    await refreshFleet(false);
    clearInterval(inviteWatchTimer);
    inviteWatchTimer = setInterval(() => refreshFleet(false).catch(() => {}), 1800);
  } catch (err) {
    $("wizard-error").textContent = err.message || String(err); $("wizard-error").hidden = false;
  } finally { btn.disabled = false; wizardBusy = false; }
};

/* ==================== WORKSPACE ROWS (MAGPIE STYLE) ==================== */
async function startNewSession(mode = "pty", wsName = "") {
  clearError();
  const targetWs = wsName || $("workspace").value || workspaces[0]?.name;
  if (!targetWs) { showError(new Error("没有可用的工作区目录")); return; }
  try {
    const res = await api(nodePath("/sessions"), "POST", { workspace: targetWs, mode: mode === "pty" ? "pty" : "stream", cols: 120, rows: 36 });
    toast("已开启持久 " + (mode === "pty" ? "PTY 终端" : "Pipe 会话") + " @" + activeNode);
    await refresh();
    await openJob((res.job || res.session || res).id);
  } catch (e) { showError(e); }
}

$("new-pty-session").onclick = () => startNewSession("pty");
$("new-pipe-session").onclick = () => startNewSession("stream");

function renderWorkspaces() {
  fillSelect($("workspace"));
  if (activeNode === "local") {
    fillSelect($("client-workspace"));
    fillSelect($("edit-client-workspace"));
  }
  fillSelect($("job-ws-filter"), "全部目录");

  const listEl = $("workspace-cards");
  listEl.replaceChildren();
  for (const w of workspaces) {
    const row = node("div", undefined, "row conn");
    row.append(brandIcon("", {
      fallbackSvg: '<svg viewBox="0 0 20 20" fill="none"><path d="M3 5.5A1.5 1.5 0 0 1 4.5 4h3.2l1.6 1.8h6.2A1.5 1.5 0 0 1 17 7.3v7.2a1.5 1.5 0 0 1-1.5 1.5h-11A1.5 1.5 0 0 1 3 14.5z" stroke="currentColor" stroke-width="1.5" stroke-linejoin="round"/></svg>'
    }));
    const who = node("div", undefined, "who");
    const tLine = node("div", undefined, "title-line");
    tLine.append(node("span", w.name, "name"), node("span", w.root, "ag-ver"));
    who.append(tLine);
    row.append(who);
    const ptyBtn = node("button", "开启终端", "secondary");
    ptyBtn.type = "button";
    ptyBtn.onclick = () => startNewSession("pty", w.name);
    row.append(ptyBtn);

    if (me?.admin) {
      const editBtn = node("button", "编辑", "ag-link");
      editBtn.type = "button";
      editBtn.onclick = () => startEditWorkspace(w);
      const delBtn = node("button", "移除", "ag-link");
      delBtn.type = "button";
      delBtn.style.color = "var(--red)";
      delBtn.onclick = async () => {
        if (!confirm("确定移除工作区「" + w.name + "」吗？")) return;
        try {
          await api(nodePath("/workspaces/" + encodeURIComponent(w.name)), "DELETE");
          toast("已移除工作区：" + w.name);
          await refresh(true);
        } catch (e) { showError(e); }
      };
      row.append(editBtn, delBtn);
    }
    listEl.append(row);
  }
}

function startEditWorkspace(w) {
  panel("workspaces","directories");
  $("ws-editor-box").hidden = false;
  $("ws-editing-name").value = w.name;
  $("ws-form-title").textContent = "编辑工作区：" + w.name;
  $("ws-name").value = w.name;
  $("ws-name").disabled = true;
  $("ws-root").value = w.root;
  $("ws-submit-btn").textContent = "保存修改";
}

function resetWorkspaceEditor() {
  $("ws-editing-name").value = "";
  $("ws-form-title").textContent = "添加工作区目录";
  $("ws-name").disabled = false;
  $("workspace-form").reset();
  $("ws-submit-btn").textContent = "保存工作区";
  $("ws-editor-box").hidden = true;
}

$("ws-cancel-edit").onclick = resetWorkspaceEditor;
$("focus-add-ws").onclick = () => {
  panel("workspaces","directories");
  resetWorkspaceEditor();
  $("ws-editor-box").hidden = false;
  $("ws-name").focus();
};

$("workspace-form").onsubmit = async e => {
  e.preventDefault();
  clearError();
  const editing = $("ws-editing-name").value;
  const payload = {
    name: (editing || $("ws-name").value).trim(),
    root: $("ws-root").value.trim()
  };
  try {
    if (editing) {
      await api(nodePath("/workspaces/" + encodeURIComponent(editing)), "PATCH", payload);
      toast("已更新工作区：" + editing);
    } else {
      await api(nodePath("/workspaces"), "POST", payload);
      toast("已添加工作区：" + payload.name);
    }
    resetWorkspaceEditor();
    await refresh(true);
  } catch (err) { showError(err); }
};

/* ==================== LIVE TERMINAL & SESSIONS ==================== */
function commandLabel(j) {
 if(j.mode==="mcp")return "MCP · "+(j.operation||"调用");
  if (j.persistent) return "持久会话 (" + (j.mode || "pty").toUpperCase() + ") · " + (j.spec.command || "shell");
  return j.spec.command || j.spec.argv?.join(" ") || "";
}

let pinnedJobs = new Set(JSON.parse(localStorage.getItem("magterm.console.pins") || "[]"));
let openGroups = new Set();
function persistPins() { localStorage.setItem("magterm.console.pins", JSON.stringify([...pinnedJobs])); }
function jobGroupKey(j) { return j.mode === "mcp" ? ("mcp·" + j.node + "·" + j.actor) : ("local·" + (j.cwd || j.spec.workspace || "~")); }
function jobGroupLabel(j) { return j.mode === "mcp" ? (j.node + " · " + j.actor) : (j.cwd || j.spec.workspace || "~"); }
function needsAttention(j) { return (active(j) && j.state === "waiting_for_human") || (!active(j) && j.state !== "succeeded" && j.state !== "cancelled"); }

function buildJobRow(j) {
  const row = node("div", undefined, "row conn");
  row.style.cursor = "pointer";
  if (j.id === selected) row.style.background = "var(--card-2)";
  row.append(brandIcon("", {
    fallbackSvg: j.persistent
      ? '<svg viewBox="0 0 20 20" fill="none"><path d="M4 6l4 4-4 4M10 14h6" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"/></svg>'
      : '<svg viewBox="0 0 20 20" fill="none"><path d="M6 5l9 5-9 5z" stroke="currentColor" stroke-width="1.5" stroke-linejoin="round"/></svg>'
  }));
  const who = node("div", undefined, "who");
  const tLine = node("div", undefined, "title-line");
  tLine.append(
    node("span", commandLabel(j), "name"),
    node("span", (j.persistent ? "SESSION·" : "") + (j.mode || "exec").toUpperCase(), "ag-ver")
  );
  const dur = formatDuration((active(j) ? Date.now() : j.updated) - j.created);
  const stCls = active(j) || j.state === "succeeded" ? "on" : j.state === "cancelled" ? "wait" : "bad";
  const st = node("div", undefined, "ag-st " + stCls);
  st.append(node("i", undefined, "ag-dot"));
  let stMsg = active(j) && j.persistent ? "在线交互" : stateLabel(j.state);
  if (!active(j) && j.exit_code !== undefined) stMsg += " (exit=" + j.exit_code + ")";
  if (j.signal) stMsg += " [" + j.signal + "]";
  stMsg += " · " + (j.mode === "mcp" ? (j.node + " · " + j.actor) : (j.cwd || j.spec.workspace)) + (dur ? " · " + dur : "");
  st.append(node("span", stMsg, "ag-st-t"));
  who.append(tLine, st);
  row.append(who);

  const pinBtn = node("button", "", "pin-btn" + (pinnedJobs.has(j.id) ? " pinned" : ""));
  pinBtn.type = "button";
  pinBtn.title = pinnedJobs.has(j.id) ? "取消常显" : "始终显示在最上方";
  pinBtn.innerHTML = '<svg width="14" height="14" viewBox="0 0 20 20" fill="none"><path d="M6 2h8l-1 6 3 3v2H5v-2l3-3-1-6z" stroke="currentColor" stroke-width="1.4" stroke-linejoin="round"/><path d="M10 13v5" stroke="currentColor" stroke-width="1.4" stroke-linecap="round"/></svg>';
  pinBtn.onclick = e => {
    e.stopPropagation();
    if (pinnedJobs.has(j.id)) pinnedJobs.delete(j.id); else pinnedJobs.add(j.id);
    persistPins();
    renderJobs();
  };
  row.append(pinBtn);

  const openBtn = node("button", j.mode === "mcp" ? "查看调用" : active(j) ? "接入终端" : "查看输出", active(j) ? "primary" : "secondary");
  openBtn.type = "button";
  openBtn.onclick = e => { e.stopPropagation(); openJob(j.id); };
  row.append(openBtn);
  row.onclick = () => openJob(j.id);
  return row;
}

function renderJobs() {
  const activeJobs = jobs.filter(active);
  $("badge-jobs").textContent = activeJobs.length || jobs.length;

  const q = $("job-search").value.trim().toLowerCase();
  const wsFilter = $("job-ws-filter").value;
  const filtered = jobs.filter(j => {
    if (wsFilter && j.spec.workspace !== wsFilter) return false;
    if (jobFilterState === "session" && !j.persistent) return false;
    if (jobFilterState === "active" && !active(j)) return false;
    if (jobFilterState === "failed" && (active(j) || j.state === "succeeded")) return false;
    if (!q) return true;
    return commandLabel(j).toLowerCase().includes(q) || j.id.includes(q) || String(j.pid || "").includes(q) || (j.cwd || "").toLowerCase().includes(q);
  });

  for (const id of [...pinnedJobs]) if (!jobs.some(j => j.id === id)) pinnedJobs.delete(id);

  const pinnedBox = $("job-pinned");
  const pinnedList = filtered.filter(j => pinnedJobs.has(j.id));
  pinnedBox.replaceChildren();
  pinnedBox.hidden = pinnedList.length === 0;
  for (const j of pinnedList) pinnedBox.append(buildJobRow(j));

  const rest = filtered.filter(j => !pinnedJobs.has(j.id));
  const groups = new Map();
  for (const j of rest) {
    const key = jobGroupKey(j);
    if (!groups.has(key)) groups.set(key, []);
    groups.get(key).push(j);
  }
  const groupEntries = [...groups.entries()].sort((a, b) => {
    const aAttn = a[1].some(needsAttention), bAttn = b[1].some(needsAttention);
    if (aAttn !== bAttn) return aAttn ? -1 : 1;
    const aT = Math.max(...a[1].map(j => j.updated)), bT = Math.max(...b[1].map(j => j.updated));
    return bT - aT;
  });

  const jobList = $("job-list");
  jobList.replaceChildren();
  $("jobs-empty").hidden = filtered.length > 0;

  for (const [key, groupJobs] of groupEntries) {
    groupJobs.sort((a, b) => b.updated - a.updated);
    const attn = groupJobs.some(needsAttention);
    const isOpen = openGroups.has(key) || attn || groupEntries.length === 1;
    const wrap = node("div", undefined, "job-group");
    const head = node("div", undefined, "job-group-head" + (isOpen ? " open" : ""));
    head.append(node("span", "▸", "chev"));
    head.append(node("span", jobGroupLabel(groupJobs[0]), "job-group-title"));
    const runningN = groupJobs.filter(active).length;
    head.append(node("span", runningN ? (runningN + " 个正在运行") : (formatDuration(Date.now() - groupJobs[0].updated) + "前"), "job-group-meta"));
    head.append(node("span", String(groupJobs.length), "job-group-count"));
    const body = node("div", undefined, "job-group-body" + (isOpen ? " open" : ""));
    const inner = node("div", undefined, "job-group-body-inner");
    for (const j of groupJobs) inner.append(buildJobRow(j));
    body.append(inner);
    head.onclick = () => {
      if (openGroups.has(key)) openGroups.delete(key); else openGroups.add(key);
      renderJobs();
    };
    wrap.append(head, body);
    jobList.append(wrap);
  }
}

$("job-search").oninput = renderJobs;
$("job-ws-filter").onchange = renderJobs;
for (const b of document.querySelectorAll("#job-state-tabs .seg")) {
  b.onclick = () => {
    jobFilterState = b.dataset.state;
    for (const x of document.querySelectorAll("#job-state-tabs .seg")) x.classList.toggle("active", x === b);
    renderJobs();
  };
}

function stopJobSSE() {
  jobView.advance();
  if (sseAbort) { sseAbort.abort(); sseAbort = null; }
}

function applyStreamChunk(v) {
  const j = v.job;
  const nodeBadge = activeNode !== "local" ? ("@" + activeNode + " · ") : "";
  $("detail-title").textContent = nodeBadge + commandLabel(j);
  const metaParts = ["id=" + j.id.slice(0, 12), "mode=" + (j.mode || "exec")];
  if (j.pid) metaParts.push("pid=" + j.pid);
  if (j.cwd) metaParts.push("cwd=" + j.cwd);
  if (j.exit_code !== undefined && !active(j)) metaParts.push("exit=" + j.exit_code);
  $("detail-meta").textContent = metaParts.join(" · ");

  const isRunning = active(j);
  const acceptsStdin = isRunning && (j.persistent || j.mode === "pty" || j.mode === "stream" || j.stdin_open);
  $("term-signal-bar").hidden = !isRunning;
  $("resize-pty-btn").hidden = !(isRunning && j.mode === "pty");
  if (j.cols && j.rows) $("resize-pty-btn").textContent = j.cols + "×" + j.rows;
  $("term-input-form").hidden = !acceptsStdin;
  $("term-prompt-cwd").textContent = j.mode === "pty" ? ((j.cwd || "~").split("/").pop() + " %") : "stdin>";

  if (v.reset) $("output").textContent = "";
  const chunk = activeStreamFilter === "stdout" ? (v.stdout || "")
    : activeStreamFilter === "stderr" ? (v.stderr || "")
    : (v.text || "");
  if (chunk) {
    $("output").textContent += chunk;
    if (autoScroll) $("output").scrollTop = $("output").scrollHeight;
  }
  offset = v.next_cursor ?? v.offset ?? offset;
  logDrained=!isRunning&&v.more===false;
  $("log-note").textContent = j.truncated
    ? "较早日志已按容量上限截断。"
    : ("SSE 实时流游标 " + offset + " B · 视图: " + activeStreamFilter);
}

function resumeJobStream(){
  if(!selected||logDrained||sseAbort||currentPanel!=="jobs"||document.hidden||selected.startsWith("mcpjob-"))return;
  const cur=jobs.find(j=>j.id===selected);
  if(!cur||active(cur))startJobSSE(selected);
  else loadLog().catch(()=>{});
}

async function startJobSSE(id) {
  stopJobSSE();
  const ctrl = new AbortController();
  sseAbort = ctrl;
  try {
    const res = await fetch("/api/v1" + nodePath("/jobs/" + encodeURIComponent(id) + "/events?cursor=" + offset + "&stream=" + activeStreamFilter), {
      headers: { Authorization: "Bearer " + token, Accept: "text/event-stream" },
      signal: ctrl.signal
    });
    if (!res.ok || !res.body) {
      if(sseAbort!==ctrl||ctrl.signal.aborted)return;
      sseAbort=null;
      await loadLog();
      return;
    }
    for await(const frame of eventFrames(res.body,ctrl.signal,8<<20)){
      if(selected!==id||sseAbort!==ctrl||ctrl.signal.aborted)return;
      try{applyStreamChunk(JSON.parse(frame.data));}catch{}
    }
  } catch {
    if(sseAbort===ctrl&&!ctrl.signal.aborted){sseAbort=null;await loadLog().catch(()=>{});}
  } finally {
    if (sseAbort === ctrl) sseAbort = null;
  }
}

async function openJob(id) {
  stopJobSSE();
  selected=""; // navigation must not resume the previous task
  panel("jobs");
  selected = id;
  logDrained=false;
 lastRPCView="";
  offset = 0;
  $("output").textContent = "";
  $("detail").hidden = false;
  renderJobs();
  const stamp=jobView.current();
  await loadLog();
  if(!jobView.valid(stamp)||selected!==id||currentPanel!=="jobs"||document.hidden)return;
  const cur = jobs.find(j => j.id === id);
 if(!logDrained&&!id.startsWith("mcpjob-")&&(!cur || active(cur))) startJobSSE(id);
  if (!$("term-input-form").hidden) $("term-stdin-input").focus();
}

let lastRPCView="";
function applyRPCResult(v){
 const j=v.job;
 $("detail-title").textContent=commandLabel(j);
 $("detail-meta").textContent=["id="+j.id,"node="+j.node,"actor="+j.actor,"revision="+j.revision,(j.state==="failed"?"调用失败":stateLabel(j.state))].join(" · ");
 $("term-signal-bar").hidden=true;$("resize-pty-btn").hidden=true;$("term-input-form").hidden=true;$("stream-filter-tabs").hidden=true;
 $("rpc-cancel").hidden=!active(j);
 const box=$("rpc-result");box.hidden=false;$("output").hidden=true;
 $("toggle-autoscroll").hidden=true;
 const viewKey=[j.id,j.state,j.updated,v.result_unavailable,!!v.result,v.message].join("|");
 if(lastRPCView===viewKey)return;
 lastRPCView=viewKey;box.replaceChildren();
 if(v.message)box.append(node("p",v.message,"cap-muted"));
 if(v.result){
  for(const item of v.result.content||[]){
   if(item.type==="text"){box.append(node("pre",item.text||"","pg-pre"));continue}
   if((item.type==="image"&&["image/png","image/jpeg","image/gif","image/webp"].includes(item.mimeType))||(item.type==="audio"&&["audio/wav","audio/mpeg","audio/ogg","audio/mp4"].includes(item.mimeType))){
    const media=document.createElement(item.type==="image"?"img":"audio");media.src="data:"+item.mimeType+";base64,"+item.data;
    if(item.type==="image"){media.alt="MCP 图片结果";media.style.maxWidth="100%"}else media.controls=true;
    box.append(media);continue
   }
   box.append(node("pre",JSON.stringify(item,null,2),"pg-pre"));
  }
  if(v.result.structuredContent!==undefined)box.append(node("pre",JSON.stringify(v.result.structuredContent,null,2),"pg-pre"));
 }
 $("log-note").textContent=active(j)?"RPC 正在运行，等待完整结果（不是终端输出流）":"RPC 调用结果 · 取消不保证撤销远端副作用";
}
$("rpc-cancel").onclick=async()=>{
 if(!selected?.startsWith("mcpjob-"))return;
 try{await api(nodePath("/jobs/"+encodeURIComponent(selected)+"/stop"),"POST");await loadLog();await refresh()}catch(e){showError(e)}
};
function loadLog(){
  if(!selected||logDrained||sseAbort)return Promise.resolve();
  const id=selected,stamp=jobView.current(),target=activeNode,filter=activeStreamFilter,session=api.stamp(),cursor=offset;
  const valid=()=>jobView.valid(stamp)&&selected===id&&activeNode===target&&activeStreamFilter===filter&&api.stamp()===session&&offset===cursor;
  const key=JSON.stringify([stamp,id,target,filter,cursor,session]);
  if(logFlight?.key===key)return logFlight.promise;
  const promise=(async()=>{
    if(id.startsWith("mcpjob-")){
      const v=await api(nodePath("/jobs/"+encodeURIComponent(id)+"/result"));
      if(valid())applyRPCResult(v);return;
    }
    $("rpc-result").hidden=true;$("rpc-cancel").hidden=true;$("output").hidden=false;$("stream-filter-tabs").hidden=false;$("toggle-autoscroll").hidden=false;
    const v=await api(nodePath("/jobs/"+encodeURIComponent(id)+"/logs?offset="+cursor+"&stream="+filter));
    if(valid())applyStreamChunk(v);
  })().finally(()=>{if(logFlight?.promise===promise)logFlight=null;});
  logFlight={key,promise};return promise;
}

for (const b of document.querySelectorAll("#stream-filter-tabs .seg")) {
  b.onclick = () => {
    activeStreamFilter = b.dataset.stream;
    for (const x of document.querySelectorAll("#stream-filter-tabs .seg")) x.classList.toggle("active", x === b);
    stopJobSSE();
    offset = 0;logDrained=false;
    $("output").textContent = "";
    const stamp=jobView.current();
    loadLog().then(() => { if(jobView.valid(stamp))resumeJobStream(); }).catch(showError);
  };
}
$("copy-output").onclick = async () => {
  try { await navigator.clipboard.writeText(selected?.startsWith("mcpjob-")?$("rpc-result").textContent:$("output").textContent); toast("已复制输出"); } catch {}
};
$("toggle-autoscroll").onclick = () => {
  autoScroll = !autoScroll;
  $("toggle-autoscroll").classList.toggle("active", autoScroll);
};
for (const btn of document.querySelectorAll("#term-signal-bar [data-sig]")) {
  btn.onclick = async () => {
    if (!selected) return;
    const sig = btn.dataset.sig;
    try {
      await api(nodePath("/jobs/" + encodeURIComponent(selected) + "/io"), "POST", sig === "EOF" ? { eof: true } : { signal: sig });
      toast("已发送 " + sig);
      setTimeout(() => { loadLog().catch(() => {}); refresh().catch(() => {}); }, 180);
    } catch (e) { showError(e); }
  };
}
$("resize-pty-btn").onclick = async () => {
  if (!selected) return;
  const val = prompt("输入伪终端列×行（例如 140x40）：", "140x40");
  if (!val) return;
  const m = val.trim().match(/^(\d+)\s*[xX×,]\s*(\d+)$/);
  if (!m) { showError(new Error("格式示例：140x40")); return; }
  try {
    await api(nodePath("/jobs/" + encodeURIComponent(selected) + "/io"), "POST", { cols: Number(m[1]), rows: Number(m[2]) });
    toast("已调整窗口尺寸：" + m[1] + "×" + m[2]);
    await loadLog();
  } catch (e) { showError(e); }
};
$("stop-job").onclick = async () => {
  if (!selected) return;
  try {
    await api(nodePath("/jobs/" + encodeURIComponent(selected) + "/stop"), "POST");
    await refresh();
    await loadLog();
  } catch (err) { showError(err); }
};
$("term-input-form").onsubmit = async e => {
  e.preventDefault();
  if (!selected) return;
  const raw = $("term-stdin-input").value;
  $("term-stdin-input").value = "";
  try {
    await api(nodePath("/jobs/" + encodeURIComponent(selected) + "/io"), "POST", {
      stdin: raw + "\n",
      cursor: offset,
      stream: activeStreamFilter,
      wait_ms: 180
    });
    await loadLog();
    await refresh();
  } catch (err) { showError(err); }
};

/* ==================== MAGPIE BENCHMARK AGENT VIEW ==================== */
$("agent-fold-btn").onclick = () => {
  agentFoldOpen = !agentFoldOpen;
  $("agent-fold-btn").setAttribute("aria-expanded", agentFoldOpen ? "true" : "false");
  $("agent-fold-wrap").classList.toggle("open", agentFoldOpen);
  updateFoldLabel();
};

function updateFoldLabel(unwiredCount) {
  const n = unwiredCount ?? $("agents-unwired").children.length;
  $("agent-fold-label").textContent = agentFoldOpen ? "收起可添加列表" : ("添加更多 AI 软件 (" + n + ")");
}

function renderGrantNodeCheckboxes(container, selectedNodes = ["local"]) {
  if (!container) return;
  container.replaceChildren();
  const candidates = [...new Set([...deviceGrantNames(),...selectedNodes.filter(n=>n!=="*")])];
  candidates.push("*");
  const set = new Set(selectedNodes?.length ? selectedNodes : ["local"]);
  for (const n of candidates) {
    const lbl = node("label", undefined, "check-chip");
    const cb = document.createElement("input");
    cb.type = "checkbox";
    cb.value = n;
    cb.checked = set.has(n);
    lbl.append(cb, node("span", friendlyNodeName(n)));
    container.append(lbl);
  }
}

function collectCheckedNodes(container) {
  const vals = [...container.querySelectorAll("input[type=checkbox]:checked")].map(el => el.value);
  return vals.length ? vals : ["local"];
}

function localState(c) {
  return ({
    revoked: "已撤销", connected: "已接入 · 实时在线", running: "已接入 · 执行中",
    disconnected: "已配置 · 离线待命", error: "连接异常", awaiting: "已生成配置 · 等待客户端启动"
  })[c.state] || "已配置";
}

function configFor(c) {
  const n = "magterm-" + c.name, v = { command: c.executable, args: c.args };
  if (c.provider === "codex") return "[mcp_servers." + JSON.stringify(n) + "]\ncommand = " + JSON.stringify(v.command) + "\nargs = " + JSON.stringify(v.args);
  if (["claude", "cursor"].includes(c.provider)) return JSON.stringify({ mcpServers: { [n]: v } }, null, 2);
  return "";
}

function copyControl(text, label = "复制") {
  const b = node("button", label, "secondary");
  b.type = "button";
  b.onclick = async () => {
    try { await navigator.clipboard.writeText(text); b.textContent = "已复制"; toast("已复制到剪贴板"); } catch (e) { showError(e); }
  };
  return b;
}

const tunnelState = s => ({
  ready: "已连接 · MCP 可用", awaiting: "隧道在线 · 待验证", discovery_failed: "工具发现异常",
  starting: "隧道启动中", connecting: "隧道连接中", stopped: "已暂停", revoked: "已撤销", error: "隧道异常"
}[s] || s);

function detectIconForClient(c, t, local) {
  if (t) return { src: "/icons/openai.svg", mono: true };
  if (local) {
    if (c.name.includes("claude-code")) return { src: "/icons/claudecode-color.svg", tile: true };
    if (c.name.includes("antigravity")) return { src: "/icons/antigravity-color.svg" };
    if (c.name.includes("opencode")) return { src: "/icons/opencode.svg", mono: true };
    if (c.name.includes("zed")) return { src: "/icons/zed.svg", mono: true };
    const g = localGuides[local.provider];
    if (g) return { src: g[2], tile: !!g[3], mono: !!g[4] };
  }
  return { src: "" };
}

function reportWiring(result) {
 const issues=(result?.wiring_outcomes||[]).filter(x=>!["applied","restored","rolled_back"].includes(x.state));
 if(issues.length)showError(new Error(issues.map(x=>x.target+"： "+(x.message||x.state)).join("\n")));
 return issues.length===0;
}
async function removeLocalOrClient(c) {
 const path="/clients/"+encodeURIComponent(c.name);
 const result=await api(path,"DELETE");
 if(result.deleted===false&&result.revoked){
  reportWiring(result);
  if(confirm("令牌已撤销，但宿主配置无法安全恢复。保留宿主配置并移除客户端记录？（取消可保留记录重试）")){
   const archived=await api(path+"?retain_config=true","DELETE");
   reportWiring(archived);return archived.deleted!==false;
  }
  return false;
 }
 reportWiring(result);
 return result.deleted!==false;
}
async function patchClientGrants(c, nextPatch) {
  const g = c.grants || { allow_pty: true, allowed_nodes: ["*"], allow_remote_ingress: false };
  const result=await api("/clients/" + encodeURIComponent(c.name), "PATCH", {
    label: nextPatch.label ?? (c.label || c.name),
    workspace: nextPatch.workspace ?? c.workspace,
    grants: {
      allow_pty: nextPatch.allow_pty ?? !!g.allow_pty,
      allow_remote_ingress: nextPatch.allow_remote_ingress ?? !!g.allow_remote_ingress,
      disallow_collab: nextPatch.disallow_collab ?? !!g.disallow_collab,
      allowed_nodes: nextPatch.allowed_nodes ?? (g.allowed_nodes || ["*"])
    }
  });
  await refreshClients();
  reportWiring(result);
}

function buildAgentRestartButton(local) {
  const target = local.restart_target || (localGuides[local.provider]?.[0] || local.name);
  const btn = node("button", undefined, "ag-restart");
  btn.type = "button";
  const sinceStr = local.restart_since ? new Date(local.restart_since).toLocaleTimeString() : "修改前";
  btn.title = target + " 启动于 " + sinceStr + "（早于最新配置写入），点击一键重开使其生效";
  const ic = document.createElement("span");
  ic.style.cssText = "display:inline-flex;align-items:center";
  ic.innerHTML = '<svg viewBox="0 0 16 16" width="12" height="12" fill="none"><path d="M13.2 8a5.2 5.2 0 1 1-1.45-3.6M13.4 2.6v2.6h-2.6" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/></svg>';
  const txt = node("span", "重启");
  btn.append(ic, txt);
  btn.onclick = async e => {
    e.stopPropagation();
    const msg = local.restart_kind === "daemon"
      ? ("重启 " + target + "？\n\n仅刷新后台 app-server 以加载新配置，桌面窗口保持打开；正在生成的回复会中断。")
      : ("重启 " + target + "？\n\nMagterm 将优雅退出并重新打开 " + target + " 以加载最新接入配置，正在进行的对话会中断。");
    if (!confirm(msg)) return;
    btn.disabled = true;
    btn.classList.add("busy");
    txt.textContent = "重启中…";
    try {
      await api("/integrations/local/" + encodeURIComponent(local.name) + "/restart", "POST");
      toast(target + " 已重启并加载最新配置");
      await refreshClients(true);
    } catch (err) {
      btn.disabled = false;
      btn.classList.remove("busy");
      txt.textContent = "重启";
      showError(err);
    }
  };
  return btn;
}

function buildAgentInlineExpansion(c, t, local) {
  const exp = node("div", undefined, "ag-exp");
  const grid = node("div", undefined, "ag-settings");
  const g = c.grants || { allow_pty: true, allowed_nodes: ["local"], allow_remote_ingress: false };

  const addKV = (label, contentBuilder) => {
    const kv = node("div", undefined, "ag-kv");
    const v = node("div", undefined, "ag-v");
    contentBuilder(v);
    kv.append(node("div", label, "ag-k"), v);
    grid.append(kv);
  };

  addKV("能用哪几台电脑", v => {
    v.append(node("div", "勾选后立即生效，不需要重启 AI 软件。", "ag-mode-note"));
    const line = node("div", undefined, "ag-vl");

    const curNodes = new Set(g.allowed_nodes || ["*"]);
    const allWrap = node("label", undefined, "check-chip");
    const allCb = document.createElement("input");
    allCb.type = "checkbox";
    allCb.checked = curNodes.has("*");
    allCb.onchange = () => {
      const nextNodes = allCb.checked ? ["*"] : ["local"];
      patchClientGrants(c, { allowed_nodes: nextNodes }).then(() => toast("已更新可访问的电脑范围")).catch(showError);
    };
    allWrap.append(allCb, node("span", "允许操作全部电脑"));

    const ptyWrap = node("label", undefined, "check-chip");
    const ptyCb = document.createElement("input");
    ptyCb.type = "checkbox";
    ptyCb.checked = !!g.allow_pty;
    ptyCb.onchange = () => patchClientGrants(c, { allow_pty: ptyCb.checked }).then(() => toast("已更新长连接终端权限")).catch(showError);
    ptyWrap.append(ptyCb, node("span", "允许打开持久命令行终端"));

    const ingWrap = node("label", undefined, "check-chip");
    const ingCb = document.createElement("input");
    ingCb.type = "checkbox";
    ingCb.checked = !!g.allow_remote_ingress;
    ingCb.onchange = () => patchClientGrants(c, { allow_remote_ingress: ingCb.checked }).then(() => toast("已更新远程连接权限")).catch(showError);
    ingWrap.append(ingCb, node("span", "允许从网页版或外网连入"));

    const collabWrap = node("label", undefined, "check-chip");
    const collabCb = document.createElement("input");
    collabCb.type = "checkbox";
    collabCb.checked = !g.disallow_collab;
    collabCb.onchange = () => patchClientGrants(c, { disallow_collab: !collabCb.checked }).then(() => toast(collabCb.checked ? "已允许与其他 AI 协作传话" : "已关闭跨 AI 传话（仍接收主人口信）")).catch(showError);
    collabWrap.append(collabCb, node("span", "允许与其他 AI 协作传话"));

    line.append(allWrap, ptyWrap, ingWrap, collabWrap);
    v.append(line);

    const nodeLine = node("div", undefined, "ag-vl");
    const allNodeNames = [...new Set([...deviceGrantNames(), ...curNodes].filter(n => n !== "*"))];
    for (const nn of allNodeNames) {
      const chip = node("label", undefined, "check-chip");
      const cb = document.createElement("input");
      cb.type = "checkbox";
      cb.checked = curNodes.has(nn) || curNodes.has("*");
      cb.onchange = () => {
        const baseSet = curNodes.has("*") ? new Set(allNodeNames) : new Set(curNodes);
        baseSet.delete("*");
        if (cb.checked) baseSet.add(nn); else baseSet.delete(nn);
        const arr = [...baseSet];
        patchClientGrants(c, { allowed_nodes: arr.length ? arr : ["local"] }).then(() => toast("已更新电脑访问权限")).catch(showError);
      };
      chip.append(cb, node("span", friendlyNodeName(nn)));
      nodeLine.append(chip);
    }
    v.append(nodeLine);
  });

  if (!c.revoked && capData) {
    addKV("桌面操控与技能", v => {
      v.append(node("div", "一处勾选这个 AI 能不能点按电脑桌面窗口、以及开启哪些操作技能：", "ag-mode-note"));
      const cuaLine = node("div", undefined, "ag-vl");
      const localCuaOn = !!capData.grants?.[c.name];
      const cuaChip = node("label", undefined, "check-chip");
      const cuaCb = document.createElement("input");
      cuaCb.type = "checkbox";
      cuaCb.checked = localCuaOn;
      cuaCb.onchange = async () => {
        try {
          await api("/capabilities/grant", "PUT", { actor: c.name, node: "local", enabled: cuaCb.checked });
          await refreshCapabilities();
          renderClients(clientsCache);
          toast(cuaCb.checked ? "已允许操控这台电脑的桌面窗口" : "已关闭桌面窗口操控权限");
        } catch (e) { cuaCb.checked = localCuaOn; showError(e); }
      };
      cuaChip.append(cuaCb, node("span", "允许操控这台电脑的桌面软件窗口"));
      cuaLine.append(cuaChip);
      v.append(cuaLine);

      const enabledSkills = (skillData || []).filter(s => s.enabled);
      if (enabledSkills.length) {
        const sLine = node("div", undefined, "ag-vl");
        for (const s of enabledSkills) {
          const info = skillDisplayInfo(s.entry.frontmatter.name, s.entry.frontmatter.description);
          const on = (s.agents || []).includes(c.name);
          const chip = node("label", undefined, "check-chip");
          const cb = document.createElement("input");
          cb.type = "checkbox";
          cb.checked = on;
          cb.title = info.desc;
          cb.onchange = async () => {
            try {
              await api("/skills/" + s.id + "/grant", "PUT", { actor: c.name, enabled: cb.checked });
              await refreshCapabilities();
              renderClients(clientsCache);
              toast((cb.checked ? "已开启技能：" : "已关闭技能：") + info.title);
            } catch (e) { cb.checked = on; showError(e); }
          };
          chip.append(cb, node("span", "技能 · " + info.title));
          sLine.append(chip);
        }
        v.append(sLine);
      }
    });
  }

  if (local && !c.revoked) {
    addKV("运行前是否每次弹窗询问", v => {
      const autoMode = !g.confirm_before_exec;
      v.append(node("div", autoMode
        ? "当前为自动执行（推荐）：在允许的电脑和文件夹内直接干活，免去每敲一条命令都弹窗打断你。"
        : "当前为逐条询问：每次执行命令前都在 AI 软件里弹窗让你点确认（修改后点行右侧「重启」生效）。", "ag-mode-note"));
      const line = node("div", undefined, "ag-vl");
      const silentWrap = node("label", undefined, "check-chip");
      const silentCb = document.createElement("input");
      silentCb.type = "checkbox";
      silentCb.checked = autoMode;
      silentCb.onchange = () => {
        const wantConfirm = !silentCb.checked;
        patchClientGrants(c, { confirm_before_exec: wantConfirm })
          .then(() => toast(wantConfirm ? "已切换为每次弹窗询问 · 请点右侧「重启」生效" : "已切换为自动执行 · 请点右侧「重启」生效"))
          .catch(showError);
      };
      silentWrap.append(silentCb, node("span", "免弹窗自动执行（推荐）"));
      line.append(silentWrap);
      v.append(line);
    });
  }
  if(local?.wiring_outcomes?.length) addKV("接入配置记录",v=>{
    for(const x of local.wiring_outcomes){
      const label={applied:"已写入",restored:"已恢复",rolled_back:"已回滚",conflict:"冲突（保留）",error:"失败",untracked:"无可逆记录（保留）"}[x.state]||x.state;
      v.append(node("div",label+" · "+x.target+(x.message?" · "+x.message:""),"ag-ver"));
    }
  });
  if (local && !c.revoked) {
    addKV("手动备用（第二条路）", v => {
      const line = node("div", undefined, "ag-vl");
      line.append(node("code", local.command, "ag-code"), copyControl(local.command, "复制命令"));
      if (local.provider === "gemini") {
        const launch = node("button", "复制并打开 Gemini", "primary");
        launch.type = "button";
        launch.onclick = async () => {
          try {
            await navigator.clipboard.writeText(local.command);
            await api("/integrations/local/" + encodeURIComponent(local.name) + "/open-gemini", "POST");
            toast("已复制命令并唤起 Gemini.app");
          } catch (e) { showError(e); }
        };
        line.append(launch);
      }
      v.append(line);
      const cfg = configFor(local);
      if (cfg) {
        v.append(node("pre", cfg, "ag-code"), node("div", undefined, "ag-vl"));
        v.lastChild.append(copyControl(cfg, "复制配置片段"));
      }
    });
  }

  if (!c.revoked && ((c.grants && c.grants.allow_remote_ingress) || (!t && !local))) {
    addKV("专属远程连接网址", v => {
      const savedTok = mcpIngressState?.tokens?.[c.name] || "";
      const bridges = mcpIngressState?.bridges || [];
      const hasRelay = bridges.some(b => b.kind === "relay");
      if (!c.grants?.allow_remote_ingress) {
        v.append(node("div", "当前未开启远程入口权限。在下方「管理 → 重命名 / 高级编辑」勾选启用即可生成公网与直连 MCP 地址。", "ag-ver"));
        return;
      }
      for (const b of bridges) {
        const box = node("div", undefined, "grant-box");
        box.style.marginBottom = "8px";
        const headLine = node("div", undefined, "ag-vl");
        headLine.append(
          node("strong", b.label),
          node("span", b.online ? "在线" : "待连接", "ag-acc"),
          node("span", b.message || "", "ag-ver")
        );
        box.append(headLine);
        const oauthLine = node("div", undefined, "ag-vl");
        oauthLine.append(
          node("span", "网页版一键登录地址：", "ag-ver"),
          node("code", b.base_url, "ag-code"),
          copyControl(b.base_url, "复制地址（推荐网页版 Claude / Gemini 使用）")
        );
        box.append(oauthLine);
        const capURL = savedTok ? (b.base_url + "/" + savedTok) : (b.base_url + "/<客户端令牌>");
        const urlLine = node("div", undefined, "ag-vl");
        urlLine.append(node("span", "免登录直连地址：", "ag-ver"), node("code", capURL, "ag-code"));
        if (savedTok) {
          urlLine.append(copyControl(capURL, "复制免 Header 单 URL"));
          const jsonSnippet = JSON.stringify({
            mcpServers: {
              ["magterm-" + c.name]: {
                url: b.base_url,
                headers: { Authorization: "Bearer " + savedTok }
              }
            }
          }, null, 2);
          urlLine.append(copyControl(jsonSnippet, "复制 JSON 配置"));
        }
        box.append(urlLine);
        v.append(box);
      }
      if (!hasRelay) {
        const tipLine = node("div", undefined, "ag-vl");
        tipLine.append(node("span", "尚未配置公网中继，当前仅本机/内网可达。", "ag-ver"));
        const goRelay = node("button", "去配置公网中继", "secondary");
        goRelay.type = "button";
        goRelay.onclick = () => panel("workspaces");
        tipLine.append(goRelay);
        v.append(tipLine);
      }
      const actLine = node("div", undefined, "ag-vl");
      if (!savedTok) {
        actLine.append(node("span", "旧令牌仅存哈希摘要；点击右侧轮换即可生成可随时复制的新专属 URL：", "ag-ver"));
      }
      const rotTokBtn = node("button", savedTok ? "更换连接口令" : "生成新连接口令", "secondary");
      rotTokBtn.type = "button";
      rotTokBtn.onclick = async () => {
        if (savedTok && !confirm("轮换后旧的远程 MCP URL 将立即失效，确定轮换吗？")) return;
        try {
          await api("/clients/" + encodeURIComponent(c.name) + "/rotate-token", "POST");
          toast("已生成新的远程 MCP 入口令牌");
          await refreshClients(true);
        } catch (e) { showError(e); }
      };
      actLine.append(rotTokBtn);
      v.append(actLine);
    });
  }

  if (t) {
    addKV("连接证据", v => {
      const e=t.evidence||{}, stamp=x=>x?new Date(x).toLocaleTimeString():"未观测";
      const values=[
        ["控制面",tunnelStale?"状态过期":t.ready?"在线":"未就绪"],
        ["MCP 子进程",e.child_state||"未观测"],
        ["协议握手 / 工具发现",(e.discover_observed?"server/discover":e.initialize_observed?"initialize":"未观测")+" / "+(e.tools_observed?"已观测":"未观测")],
        ["最近 MCP 调用",stamp(e.last_call_at)],
        ["最近鉴权网关调用",stamp(e.last_gateway_call_at)],
        ["隧道累计交付",String(e.delivered||0)+" 次 · 失败 "+String(e.delivery_failures||0)],
        ["最近隧道交付",stamp(e.last_delivered_at)]
      ];
      for(const [k,x] of values){const line=node("div",undefined,"ag-vl");line.append(node("span",k+"：","ag-ver"),node("span",x));v.append(line);}
      const protocol=protocols[t.name];
      if(protocol){
        const state={bridge_match:"桥接目录一致 · 宿主缓存未知",bridge_mismatch:"桥接目录不一致 · 检查运行版本",unobserved:"尚未观测带指纹的 tools/list"}[protocol.catalog_state]||"未知";
        for(const [k,x] of [["运行版本",protocol.daemon_version||protocol.product_version],["协议版本",protocol.protocol_version],["五原语契约",protocol.primitive_schema_hash||protocol.expected_catalog_hash],["动态目录契约（内置定义）",protocol.dynamic_catalog_hash||"未观测"],["桥接目录",protocol.observed_catalog_hash||"未观测"],["宿主加载状态","未观测"],["目录诊断",state],["运行制品",t.runtime_revision||"未观测"]]){
          const line=node("div",undefined,"ag-vl");line.append(node("span",k+"：","ag-ver"),node("span",x));v.append(line);
        }
      }
      v.append(node("div",t.message||"","ag-ver"));
    });
    addKV("OpenAI 隧道", v => {
      const line = node("div", undefined, "ag-vl");
      line.append(node("code", t.tunnel_id, "ag-code"), copyControl(t.tunnel_id, "复制隧道 ID"));
      if (!t.revoked) {
        const rot = node("button", "更换 API Key", "secondary");
        rot.type = "button";
        rot.onclick = () => {
          rotateName = t.name;
          $("rotate-name").textContent = t.name;
          $("rotate-key").value = "";
          $("rotate-card").hidden = false;
          $("rotate-key").focus();
        };
        line.append(rot);
      }
      v.append(line);
    });
  }

  addKV("管理", v => {
    const line = node("div", undefined, "ag-vl");
    const editBtn = node("button", "重命名 / 高级编辑", "secondary");
    editBtn.type = "button";
    editBtn.onclick = () => openEditClientModal(c);
    line.append(editBtn);

    if (!c.revoked) {
      const revBtn = node("button", "撤销令牌", "danger");
      revBtn.type = "button";
      revBtn.onclick = async () => {
        if (!confirm("确定撤销「" + c.name + "」并终止其活跃任务吗？")) return;
        try { const result=await api("/clients/" + encodeURIComponent(c.name) + "/revoke", "POST"); await refreshClients(); reportWiring(result); } catch (e) { showError(e); }
      };
      line.append(revBtn);
    }

    const delBtn = node("button", "移除", "danger");
    delBtn.type = "button";
    delBtn.onclick = async () => {
      if (!confirm("确定删除客户端「" + c.name + "」吗？")) return;
      try {
        if(!await removeLocalOrClient(c)){await refreshClients();return;}
        expandedAgents.delete(c.name);
        if (detailName === c.name) { detailName = ""; renderTunnelDetail(); }
        await refreshClients();
      } catch (e) { showError(e); }
    };
    line.append(delBtn);
    v.append(line);
  });

  exp.append(grid);
  return exp;
}

function openEditClientModal(c) {
  const g = c.grants || { allow_pty: true, allowed_nodes: ["local"], allow_remote_ingress: false };
  editClientID = c.name;
  $("edit-client-id").textContent = "标识 ID：" + c.name;
  $("edit-client-label").value = c.label || c.name;
  const localWs = fleetNodes.find(n => n.is_local)?.workspaces || workspaces;
  const sel = $("edit-client-workspace");
  sel.replaceChildren();
  for (const w of localWs) { const o = node("option", w.name); o.value = w.name; sel.append(o); }
  sel.value = c.workspace;
  $("edit-grant-pty").checked = !!g.allow_pty;
  $("edit-grant-ingress").checked = !!g.allow_remote_ingress;
  if ($("edit-grant-collab")) $("edit-grant-collab").checked = !g.disallow_collab;
  renderGrantNodeCheckboxes($("edit-grant-nodes"), g.allowed_nodes || ["local"]);
  $("edit-client-card").hidden = false;
  $("edit-client-label").focus();
}

function buildWorkspaceSelectPill(selectedWs, onChange) {
  const wrap = node("div", undefined, "field ag-start");
  const ic = document.createElement("span");
  ic.style.cssText = "display:inline-flex;color:var(--muted);flex:none";
  ic.innerHTML = '<svg viewBox="0 0 16 16" width="13" height="13" fill="none"><path d="M2.2 4.4A1.2 1.2 0 0 1 3.4 3.2h2.6l1.3 1.5h5.3a1.2 1.2 0 0 1 1.2 1.2v5.7a1.2 1.2 0 0 1-1.2 1.2H3.4a1.2 1.2 0 0 1-1.2-1.2z" stroke="currentColor" stroke-width="1.3" stroke-linejoin="round"/></svg>';
  const localWs = fleetNodes.find(n => n.is_local)?.workspaces || workspaces;
  const sel = document.createElement("select");
  for (const w of localWs) {
    const o = node("option", w.name);
    o.value = w.name;
    sel.append(o);
  }
  if (selectedWs && localWs.some(w => w.name === selectedWs)) sel.value = selectedWs;
  if (onChange) sel.onchange = () => onChange(sel.value);
  wrap.append(ic, sel);
  return { wrap, sel };
}

function renderClients(clients,force=true) {
  if(!force&&currentPanel!=="clients")return;
  const fresh=clients.map(c=>[c.name,Date.now()-(observations[c.name]?.last_call_at||0)<60000]);
  const key=[clients,tunnels,locals,mcpIngressState,tunnelStale,localStale,Date.now()-connectionSeen>15000,fresh,observations,protocols,capData,skillData,workspaces,deviceGrantNames().map(n=>[n,friendlyNodeName(n)]),[...expandedAgents],agentFoldOpen,tunnelAvailable];
  const changed=paints.changed("agents",key);
  if(!force&&!changed)return;
  const wiredBox = $("agents-wired");
  const unwiredBox = $("agents-unwired");
  wiredBox.replaceChildren();
  unwiredBox.replaceChildren();
  $("clients-empty").hidden = clients.length > 0;

  const activePresetKeys = new Set();

  for (const c of clients) {
    const t = tunnels.find(x => x.name === c.name);
    const local = locals.find(x => x.name === c.name);
    const g = c.grants || { allow_pty: true, allowed_nodes: ["local"], allow_remote_ingress: false };

    if (t) activePresetKeys.add("chatgpt");
    else if (local) {
      for (const pr of agentPresets) {
        if (c.name === pr.defaultId || c.name.startsWith(pr.defaultId + "#") || (pr.key !== "claude" && c.name.startsWith(pr.key))) activePresetKeys.add(pr.key);
      }
    } else if (c.name === "remote-mcp" || g.allow_remote_ingress) {
      activePresetKeys.add("remote-mcp");
    }

    const row = node("div", undefined, "row agent conn");
    const icMeta = detectIconForClient(c, t, local);
    row.append(brandIcon(icMeta.src, icMeta));

    const who = node("div", undefined, "who");
    const tLine = node("div", undefined, "title-line");
    const relayBridgeOnline = Boolean(g.allow_remote_ingress && mcpIngressState?.bridges?.some(b => b.kind === "relay" && b.online));
    const kindText = t ? "OpenAI 官方通道" : local ? ((local.name.startsWith("claude-code") ? "Claude Code" : localGuides[local.provider]?.[0]) || "本机软件") : g.allow_remote_ingress ? (relayBridgeOnline ? "支持网页版与外网连入 · 在线" : "支持网页版与外网连入") : "专属口令连接";
    tLine.append(node("span", c.label || c.name, "name"), node("span", kindText, "ag-ver"));

    const stale = t ? tunnelStale : local ? localStale : Date.now()-connectionSeen>15000;
    const recent = observations[c.name]?.last_call_at || 0;
    const isOnline = !c.revoked && !stale && ((t && t.state === "ready") || (local && ["connected", "running"].includes(local.state)) || (!t && !local && (relayBridgeOnline || (recent>0 && Date.now()-recent<60000))));
    const isWiringErr = Boolean(local && local.wire_status === "conflict");
    const isLocalErr = Boolean(local && !local.restart_needed && local.state === "error");
    const isErr = c.revoked || (!stale && ((t && ["error", "discovery_failed"].includes(t.state)) || isWiringErr || isLocalErr));
    const st = node("div", undefined, "ag-st " + (isErr ? "bad" : isOnline ? "on" : "wait"));
    st.append(node("i", undefined, "ag-dot"));
    const statusStr = c.revoked ? "已停用" : t && !t.enabled ? "已暂停" : stale && (t || local) ? "正在同步状态…" : isWiringErr ? (local.effect_hint || "配置遇到冲突 · 点开查看") : local?.restart_needed ? (local.effect_hint || "配置已写入 · 点右侧「重启」生效") : t ? tunnelState(t.state) : local ? (isOnline || isLocalErr ? localState(local) : (local.effect_hint || localState(local))) : relayBridgeOnline ? "远程连接网址已就绪" : g.allow_remote_ingress ? "远程连接网址已生成 · 点开复制" : isOnline ? "连接正常" : "已开启 · 等待 AI 调用";
    st.title = [local?.status_message, local?.effect_hint, t?.message].filter((v, i, a) => v && a.indexOf(v) === i).join(" · ");
    const nodeSummary = (g.allowed_nodes || []).includes("*") ? "可用全部电脑" : ("可用: " + (g.allowed_nodes || ["local"]).map(friendlyNodeName).join("、"));
    st.append(
      node("span", statusStr, "ag-st-t"),
      node("span", nodeSummary, "ag-acc"),
      node("span", g.allow_remote_ingress ? (relayBridgeOnline ? "外网可连入" : "远程地址已开") : "仅本机软件", "ag-acc")
    );
    if (g.disallow_collab) st.append(node("span", "仅收主人口信", "ag-acc"));
    who.append(tLine, st);
    row.append(who);

    if (local && !c.revoked && local.wire_status === "conflict") {
      const repair = node("button", "重新接入", "ag-restart");
      repair.type = "button";
      repair.onclick = async () => {
        repair.disabled = true;
        try {
          const v = await api("/integrations/local/" + encodeURIComponent(local.name) + "/rewire", "POST");
          if (v.wire_status === "wired") toast("接入配置已补齐 · 新会话或重启后生效");
          else reportWiring(v);
          await refreshClients(true);
        } catch (e) { showError(e); }
        finally { repair.disabled = false; }
      };
      row.append(repair);
    } else if (local && !c.revoked && local.restart_needed) {
      row.append(buildAgentRestartButton(local));
    }

    const isExp = expandedAgents.has(c.name);
    const detBtn = node("button", isExp ? "收起 ▴" : "权限与设置 ›", "ag-link" + (isExp ? " open" : ""));
    detBtn.type = "button";
    detBtn.onclick = () => {
      if (expandedAgents.has(c.name)) expandedAgents.delete(c.name);
      else expandedAgents.add(c.name);
      renderClients(clientsCache);
    };
    row.append(detBtn);

    const { wrap: wsPill } = buildWorkspaceSelectPill(c.workspace, nextWs => {
      patchClientGrants(c, { workspace: nextWs }).then(() => toast(c.name + " 已切换至目录 " + nextWs)).catch(showError);
    });
    row.append(wsPill);

    const swOn = !c.revoked && (!t || t.enabled);
    const sw = makeSwitch(swOn, "启用或停用 " + c.name, async () => {
      if (t && !c.revoked) {
        const act = t.enabled ? "stop" : "start";
        try {
          await api("/integrations/chatgpt/" + encodeURIComponent(c.name) + "/" + act, "POST");
          await refreshClients();
        } catch (e) { showError(e); }
      } else if (!c.revoked) {
        if (!confirm("关闭开关将撤销「" + c.name + "」的当前接入，确定继续吗？")) return;
        try {
          if(!await removeLocalOrClient(c)){await refreshClients();return;}
          expandedAgents.delete(c.name);
          await refreshClients();
        } catch (e) { showError(e); }
      }
    });
    row.append(sw);

    if (isExp) row.append(buildAgentInlineExpansion(c, t, local));
    wiredBox.append(row);

  }

  /* Render Unconfigured Preset Agents in Magpie's Folded Section */
  let unwiredCount = 0;
  for (const pr of agentPresets) {
    if (activePresetKeys.has(pr.key)) continue;
    unwiredCount++;
    const row = node("div", undefined, "row agent conn unplugged");
    row.append(brandIcon(pr.icon, { tile: pr.tile, mono: pr.mono }));

    const who = node("div", undefined, "who");
    const tLine = node("div", undefined, "title-line");
    tLine.append(node("span", pr.title, "name"), node("span", pr.ver, "ag-ver"));
    const st = node("div", undefined, "ag-st");
    st.append(node("i", undefined, "ag-dot"), node("span", pr.hint, "ag-st-t"));
    who.append(tLine, st);
    row.append(who);

    const { wrap: wsPill, sel: wsSel } = buildWorkspaceSelectPill(workspaces[0]?.name);
    row.append(wsPill);

    const sw = makeSwitch(false, "接入 " + pr.title, async () => {
      const chosenWs = wsSel?.value || workspaces[0]?.name || "";
      if (pr.provider === "generic") {
        try {
          await api("/clients", "POST", {
            name: pr.defaultId,
            workspace: chosenWs,
            auto_grant: true,
            grants: { allow_pty: true, allow_remote_ingress: true, allowed_nodes: ["*"] }
          });
          expandedAgents.add(pr.defaultId);
          toast("已开启标准远程 MCP 入口 · 复制下方地址即可接入云端或跨网智能体");
          await refreshClients(true);
        } catch (e) { showError(e); }
        return;
      }
      if (pr.provider === "chatgpt") {
        $("client-editor").hidden = false;
        $("client-form").reset();
        $("new-grant-pty").checked = true;
        if ($("new-grant-collab")) $("new-grant-collab").checked = true;
        renderGrantNodeCheckboxes($("new-grant-nodes"), ["*"]);
        selectProvider(pr.provider);
        $("client-name").value = pr.defaultId;
        if (chosenWs) $("client-workspace").value = chosenWs;
        $("client-editor").scrollIntoView({ behavior: "smooth", block: "nearest" });
        return;
      }
      try {
        const v = await api("/integrations/local", "POST", {
          name: pr.defaultId,
          provider: pr.provider,
          workspace: chosenWs,
          auto_grant: true,
          grants: { allow_pty: true, allow_remote_ingress: false, allowed_nodes: ["*"] }
        });
        if (v.wire_status !== "wired") {
          expandedAgents.add(v.name);
          toast("已启用 " + pr.title + " · 请在详情复制配置完成手动接入");
          reportWiring(v);
        } else if (v.restart_needed) {
          toast("已自动写入 " + pr.title + " · 点行右侧「重启」立即生效");
        } else {
          toast("已自动接入 " + pr.title + " · 默认全权限静默就绪");
        }
        await refreshClients(true);
      } catch (e) { showError(e); }
    });
    row.append(sw);
    unwiredBox.append(row);
  }

  updateFoldLabel(unwiredCount);
}

function renderLocalDetail(c, el) {
  const head = node("div", undefined, "card-head"), title = node("div");
  title.append(node("h2", c.name), node("p", (localGuides[c.provider]?.[0] || c.provider) + " · 本地 stdio MCP"));
  const close = node("button", "关闭", "quiet");
  close.type = "button";
  close.onclick = () => { detailName = ""; renderTunnelDetail(); };
  head.append(title, close);
  el.append(head);
  const row = node("div", undefined, "connection");
  row.append(node("code", c.command, "ag-code"), copyControl(c.command, "复制完整命令"));
  el.append(row);
}

function renderTunnelDetail() {
  const t = tunnels.find(x => x.name === detailName), c = $("client-detail");
  c.replaceChildren();
  const local = locals.find(x => x.name === detailName);
  c.hidden = !t && !local;
  if (local) { renderLocalDetail(local, c); return; }
  if (!t) return;
  const head = node("div", undefined, "card-head"), title = node("div");
  title.append(node("h2", t.name), node("p", "ChatGPT · OpenAI 安全隧道"));
  const close = node("button", "关闭", "quiet");
  close.type = "button";
  close.onclick = () => { closeRotate(); detailName = ""; renderTunnelDetail(); };
  head.append(title, close);
  c.append(head, node("span", tunnelStale?"状态待确认":tunnelState(t.state), "tag active"), node("p",t.message||""));
}

function selectProvider(value) {
  provider = value;
  for (const b of document.querySelectorAll("[data-provider]")) b.classList.toggle("selected", b.dataset.provider === value);
  const chat = value === "chatgpt", local = isLocal(value);
  $("local-fields").hidden = !local;
  $("local-consent").required = false;
  $("local-guide").textContent = local ? localGuides[value][1] : "";
  $("chatgpt-fields").hidden = !chat;
  $("tunnel-id").required = chat;
  $("runtime-key").required = chat;
  $("tunnel-consent").required = false;
  if (value === "generic") $("new-grant-ingress").checked = true;
  else if (local) $("new-grant-ingress").checked = false;
  $("client-submit").textContent = chat ? "创建并启动隧道" : local ? "生成接入配置" : "签发客户端令牌";
  $("client-submit").disabled = chat && !tunnelAvailable;
  $("issued").hidden = true;
}

$("add-client").onclick = () => {
  $("client-editor").hidden = false;
  $("client-form").reset();
  $("new-grant-pty").checked = true;
  $("new-grant-ingress").checked = true;
  if ($("new-grant-collab")) $("new-grant-collab").checked = true;
  renderGrantNodeCheckboxes($("new-grant-nodes"), ["*"]);
  selectProvider("generic");
  $("client-name").focus();
};
$("cancel-client").onclick = () => {
  $("client-editor").hidden = true;
  $("client-form").reset();
  $("issued-token").value = "";
  $("issued").hidden = true;
};
for (const b of document.querySelectorAll("[data-provider]")) b.onclick = () => selectProvider(b.dataset.provider);

function closeRotate() { rotateName = ""; $("rotate-key").value = ""; $("rotate-card").hidden = true; }
$("rotate-cancel").onclick = closeRotate;
$("rotate-form").onsubmit = async e => {
  e.preventDefault();
  try {
    const v = await api("/integrations/chatgpt/" + encodeURIComponent(rotateName) + "/rotate", "POST", { runtime_key: $("rotate-key").value.trim() });
    closeRotate();
    await refreshClients();
    if (v.state === "error") showError(new Error(v.message));
  } catch (err) { showError(err); }
};

function closeEditClient() { editClientID = ""; $("edit-client-card").hidden = true; }
$("edit-client-cancel").onclick = closeEditClient;
$("edit-client-form").onsubmit = async e => {
  e.preventDefault();
  clearError();
  try {
    const prevClient = clientsCache.find(x => x.name === editClientID);
    await api("/clients/" + encodeURIComponent(editClientID), "PATCH", {
      label: $("edit-client-label").value.trim(),
      workspace: $("edit-client-workspace").value,
      grants: {
        allow_pty: $("edit-grant-pty").checked,
        allow_remote_ingress: $("edit-grant-ingress").checked,
        disallow_collab: $("edit-grant-collab") ? !$("edit-grant-collab").checked : !!(prevClient?.grants?.disallow_collab),
        allowed_nodes: collectCheckedNodes($("edit-grant-nodes"))
      }
    });
    closeEditClient();
    toast("已保存权限修改");
    await refreshClients();
  } catch (err) { showError(err); }
};

$("client-form").onsubmit = async e => {
  e.preventDefault();
  clearError();
  const b = $("client-submit");
  clientSubmitting = true;
  b.disabled = true;
  try {
    const grants = {
      allow_pty: $("new-grant-pty").checked,
      allow_remote_ingress: $("new-grant-ingress").checked,
      disallow_collab: $("new-grant-collab") ? !$("new-grant-collab").checked : false,
      allowed_nodes: collectCheckedNodes($("new-grant-nodes"))
    };
    const payload = { name: $("client-name").value.trim(), workspace: $("client-workspace").value, auto_grant: true, grants };
    if (provider === "chatgpt") {
      payload.tunnel_id = $("tunnel-id").value.trim();
      payload.runtime_key = $("runtime-key").value.trim();
      const v = await api("/integrations/chatgpt", "POST", payload);
      $("runtime-key").value = "";
      $("client-form").reset();
      $("client-editor").hidden = true;
      detailName = v.name;
      expandedAgents.add(v.name);
      await refreshClients();
      if (v.state === "error") showError(new Error(v.message));
    } else if (isLocal(provider)) {
      payload.provider = provider;
      const v = await api("/integrations/local", "POST", payload);
      $("client-form").reset();
      $("client-editor").hidden = true;
      detailName = v.name;
      expandedAgents.add(v.name);
      await refreshClients();
    } else {
      const createdName = payload.name;
      const v = await api("/clients", "POST", payload);
      $("issued-token").value = v.token;
      $("issued").hidden = false;
      expandedAgents.add(createdName);
      $("client-name").value = "";
      await refreshClients(true);
    }
  } catch (err) { showError(err); } finally {
    clientSubmitting = false;
    b.disabled = provider === "chatgpt" && !tunnelAvailable;
  }
};

$("copy-token").onclick = async () => {
  try { await navigator.clipboard.writeText($("issued-token").value); toast("已复制令牌"); } catch {}
};

function paintConnections() {
  if (!me?.admin) return;
  $("tunnel-availability").textContent = tunnelAvailable
    ? "已检测到官方 tunnel-client，可自动托管启动。"
    : "未检测到 tunnel-client（brew install openai/tools/tunnel-client）。";
  $("client-submit").disabled = clientSubmitting || (provider === "chatgpt" && !tunnelAvailable);
  const activeClients = clientsCache.filter(c => !c.revoked);
  $("badge-clients").textContent = activeClients.length;
  renderClients(clientsCache,false);
  renderCollabBoard();
  if(paints.changed("tunnel-detail",[detailName,tunnels,locals,tunnelStale,localStale]))renderTunnelDetail();
}
async function refreshClients(force=true) {
  const epoch=connectionSeen,sessionToken=token,session=api.stamp(),revision=api.revision();
  const fresh=!force && Date.now()-connectionSeen<10000;
  const [cr,tr,lr,mr] = await Promise.allSettled([api("/clients"),fresh?Promise.resolve(null):api("/integrations/chatgpt"),fresh?Promise.resolve(null):api("/integrations/local"),api("/mcp-ingress")]);
  if(sessionToken!==token||api.stamp()!==session||api.revision()!==revision||!me?.admin)return;
  if(cr.status!=="fulfilled")throw cr.reason;
  clientsCache=cr.value;
  if(mr.status==="fulfilled"&&mr.value)mcpIngressState=mr.value;
  if(!fresh&&connectionSeen===epoch){
    localStale=lr.status!=="fulfilled";
    tunnelStale=tr.status!=="fulfilled";
    if(!localStale)locals=lr.value;
    if(!tunnelStale){tunnels=tr.value.tunnels;tunnelAvailable=tr.value.available;}
  }
  paintConnections();
}
function stopConnectionEvents(){
  consoleStreamReady=false;consoleEpoch++;
  clearTimeout(connectionRetry);connectionRetry=0;
  if(connectionAbort){connectionAbort.abort();connectionAbort=null;}
}
function startConnectionEvents(){
  if(connectionAbort||!me?.admin||document.hidden)return;
  clearTimeout(connectionRetry);connectionRetry=0;
  const ctrl=new AbortController();connectionAbort=ctrl;consoleSections={};
  const sessionToken=token;
  (async()=>{
    try{
      const r=await fetch("/api/v1/integrations/status/events?console=1",{headers:{Authorization:"Bearer "+sessionToken,Accept:"text/event-stream"},signal:ctrl.signal,cache:"no-store"});
      if(!r.ok||!r.body)throw Error("connection stream unavailable");
      for await(const frame of eventFrames(r.body,ctrl.signal)){
        if(ctrl.signal.aborted||sessionToken!==token||connectionAbort!==ctrl)return;
        const snap=JSON.parse(frame.data),event=frame.event;
        connectionSeen=Date.now();
        if(event==="heartbeat")continue;
        if(event==="console"){applyConsoleSections(snap.sections||{});continue;}
        if(event!=="connections"&&event!=="message")continue;
        tunnelStale=!!snap.tunnel_error;localStale=!!snap.local_error;
        if(!tunnelStale){tunnels=snap.tunnels;tunnelAvailable=snap.available;}
        if(!localStale)locals=snap.locals;
        observations=snap.observations||{};protocols=snap.protocols||{};
        if(snap.relay_seq&&snap.relay_seq!==lastRelaySeq){const prev=lastRelaySeq;lastRelaySeq=snap.relay_seq;if(prev!==0)refreshFleet(false).catch(()=>{});}
        if((snap.mobile_stamp||"")!==lastMobileStamp){const prevM=lastMobileStamp;lastMobileStamp=snap.mobile_stamp||"";if(prevM!==null){refreshMobileRemote().catch(()=>{});refreshWebPushConfig().catch(()=>{});}}
        if((snap.collab_seq??0)!==lastCollabSeq){const prevC=lastCollabSeq;lastCollabSeq=snap.collab_seq??0;if(prevC!==null)refreshCollabBoard().catch(()=>{});}
        document.dispatchEvent(new CustomEvent("magterm:connection-snapshot",{detail:snap}));
        paintConnections();
      }
    }catch(e){
      if(!ctrl.signal.aborted&&sessionToken===token){tunnelStale=localStale=true;paintConnections();}
    }finally{
      if(connectionAbort===ctrl){connectionAbort=null;consoleStreamReady=false;consoleEpoch++;if(me?.admin&&!document.hidden)connectionRetry=setTimeout(startConnectionEvents,1200);}
    }
  })();
}
document.addEventListener("visibilitychange",()=>{
  if(document.hidden){stopConnectionEvents();stopJobSSE();}
  else if(me?.admin){if(Date.now()-connectionSeen>15000){tunnelStale=localStale=true;paintConnections();}startConnectionEvents();if(activeNode!=="local")refresh(true).catch(()=>{});}
  if(!document.hidden&&me)resumeJobStream();
});

/* ==================== DESKTOP DRIVER (CUA DRIVER + MACOS TCC) ==================== */
async function refreshDesktop() {
  if (!me?.admin) return;
  const [deskRes, glassRes] = await Promise.all([api("/desktop"), api("/glass/status").catch(() => null)]);
  desktopInfo = deskRes;
  const glass = glassRes || {};
  const box = $("desktop-list");
  box.replaceChildren();

  const cua = desktopInfo.cua_driver || {};
  const tcc = desktopInfo.magterm_tcc || {};
  const browser = desktopInfo.agent_browser || {};

  const cuaReady = cua.installed && cua.accessibility && cua.screen_recording;
  $("cua-strip-summary").textContent = "桌面操控：" + (cuaReady ? "已就绪" : (cua.installed ? "待开权限" : "未安装")) + " · 网页操作：" + (browser.installed ? "已安装" : "未安装") + (glass.installed ? (" · 画面接管：" + (glass.running ? "运行中" : "已安装")) : "");

  /* Row 1: System Permissions for Magterm.app */
  const r2 = node("div", undefined, "row conn");
  r2.append(brandIcon("", {
    fallbackSvg: '<svg viewBox="0 0 20 20" fill="none"><path d="M10 2.5 15.5 4.5v4.5c0 3.4-2.3 6.1-5.5 7.4-3.2-1.3-5.5-4-5.5-7.4V4.5Z" stroke="currentColor" stroke-width="1.5" stroke-linejoin="round"/></svg>'
  }));
  const w2 = node("div", undefined, "who");
  const tl2 = node("div", undefined, "title-line");
  tl2.append(node("span","Magterm 本机系统权限","name"),node("span","按需开启","ag-ver"));
  w2.append(tl2);
  const items=Array.isArray(tcc.items)?tcc.items:[];
  if(items.length){
    const list=node("div",undefined,"permission-list");
    for(const item of items){
      const row=node("div",undefined,"permission-row");
      const info=node("div",undefined,"permission-info");
      const title=node("div",undefined,"title-line");
      const state=node("span",({granted:"已验证 ✓",not_verified:"未验证",unknown:"未知"})[item.state]||"未知","tag");
      state.dataset.statusTone=item.state==="granted"?"normal":item.tier==="recommended"&&item.state==="not_verified"?"attention":"neutral";
      title.append(node("span",item.title,"name"),state);
      info.append(title,node("div",item.purpose||"","ag-st-t"));
      if(item.limitation){
        const details=node("details",undefined,"permission-limit");
        details.append(node("summary","检查说明"),node("div",item.limitation));
        info.append(details);
      }
      const openBtn=node("button","系统设置","quiet");openBtn.type="button";
      openBtn.onclick=async()=>{try{await api("/desktop/permissions/open","POST",{item:item.id});toast("已打开对应系统设置，授权后可重新检查");}catch(e){showError(e);}};
      row.append(info,openBtn);list.append(row);
    }
    w2.append(list);
    const check=node("button","重新检查","quiet");check.type="button";
    check.onclick=()=>refreshDesktop().catch(showError);
    r2.append(w2,check);
  }else{
    w2.append(node("div",tcc.supported?"暂未取得权限检查结果":"当前环境不支持 macOS 权限自检","ag-st-t"));
    r2.append(w2);
  }
  box.append(r2);

  /* Row 2: Desktop Window Control (Cua Driver) */
  const r1 = node("div", undefined, "row conn");
  r1.append(brandIcon("", {
    fallbackSvg: '<svg viewBox="0 0 20 20" fill="none"><rect x="3" y="3.5" width="14" height="9.5" rx="1.6" stroke="currentColor" stroke-width="1.5"/><circle cx="10" cy="8.2" r="2" stroke="currentColor" stroke-width="1.4"/><path d="M7.5 16.5h5M10 13v3.5" stroke="currentColor" stroke-width="1.5" stroke-linecap="round"/></svg>'
  }));
  const w1 = node("div", undefined, "who");
  const tl1 = node("div", undefined, "title-line");
  tl1.append(node("span", "操控电脑桌面软件（后台点按与看窗口）", "name"), node("span", cua.version || (cua.installed ? "已安装" : "未安装"), "ag-ver"));
  const st1 = node("div", undefined, "ag-st " + (cuaReady ? "on" : cua.installed ? "wait" : ""));
  st1.append(
    node("i", undefined, "ag-dot"),
    node("span", !cua.installed ? "尚未安装桌面操控组件" : cuaReady ? "已就绪 · AI 可在后台查看和操作软件窗口，不会抢走你的鼠标" : "还差一步：请点右侧按钮打开辅助功能与屏幕录制开关", "ag-st-t"),
    node("span", "辅助功能：" + (cua.accessibility ? "已开启 ✓" : "未开启"), "ag-acc"),
    node("span", "屏幕录制：" + (cua.screen_recording ? "已开启 ✓" : "未开启"), "ag-acc")
  );
  w1.append(tl1, st1);
  r1.append(w1);
  if (cua.installed) {
    const grantBtn = node("button", cuaReady ? "重新检查权限" : "去开启桌面权限", cuaReady ? "secondary" : "primary");
    grantBtn.type = "button";
    grantBtn.onclick = async () => {
      try {
        await api("/desktop/grant", "POST", { target: "cua" });
        toast("已打开权限引导窗口，请在系统设置里打开开关");
      } catch (e) { showError(e); }
    };
    r1.append(grantBtn);
  }
  box.append(r1);

  /* Row 3: Automated Web Browser */
  const br = node("div", undefined, "row conn"), bw = node("div", undefined, "who");
  br.append(brandIcon("", {fallbackSvg:'<svg viewBox="0 0 20 20" fill="none"><circle cx="10" cy="10" r="7" stroke="currentColor" stroke-width="1.5"/><path d="M3 10h14M10 3c-4 4-4 10 0 14M10 3c4 4 4 10 0 14" stroke="currentColor" stroke-width="1.3"/></svg>'}));
  const bt = node("div", undefined, "title-line");
  bt.append(node("span", "自动操作网页浏览器", "name"), node("span", browser.version || (browser.installed ? "已安装" : "未安装"), "ag-ver"));
  bw.append(bt, node("div", "让 AI 自动打开网页、查资料和填表，可直接使用你浏览器里已登录的账号", "cap-muted"));
  br.append(bw);
  if (!browser.installed) br.append(copyControl("npm install -g agent-browser", "复制安装命令"));
  else br.append(copyControl("npm install -g agent-browser@latest", "复制升级命令"));
  const assign = node("button", "查看操作技能", "secondary");
  assign.type = "button"; assign.onclick = () => { $("skill-search").value = ""; panel("capabilities", "skills"); };
  br.append(assign);
  box.append(br);

  /* Row 4: Glass Visual Takeover Sidecar */
  const gr = node("div", undefined, "row conn"), gw = node("div", undefined, "who");
  gr.append(brandIcon("", {fallbackSvg:'<svg viewBox="0 0 20 20" fill="none"><rect x="2.5" y="4" width="15" height="10.5" rx="1.8" stroke="currentColor" stroke-width="1.5"/><path d="M7 17h6M10 14.5V17" stroke="currentColor" stroke-width="1.5" stroke-linecap="round"/></svg>'}));
  const gt = node("div", undefined, "title-line");
  gt.append(node("span", "远程桌面画面临时接管（Glass 侧车）", "name"), node("span", !glass.installed ? "按需选装" : (glass.running ? "运行中" : "已安装"), "ag-ver"));
  const gst = node("div", undefined, "ag-st " + (glass.running ? "on" : glass.installed ? "wait" : ""));
  gst.append(
    node("i", undefined, "ag-dot"),
    node("span", !glass.installed ? "未安装 Glass 侧车；平时填验证码无需安装，仅在需要在手机浏览器里直接点按电脑画面时选装" : (glass.running ? "已就绪 · AI 遇到扫码或滑块验证时可生成一次性加密画面链接供你亲自操作" : "已安装 Glass，启动后即可随时远程画面接管"), "ag-st-t")
  );
  if (glass.installed) {
    gst.append(
      node("span", "画面采集：" + (glass.capturing ? "开启 ✓" : "待命"), "ag-acc"),
      node("span", "远程就绪：" + (glass.remote_ready ? "已就绪 ✓" : "仅局域网/待配置"), "ag-acc")
    );
  }
  gw.append(gt, gst);
  gr.append(gw);
  box.append(gr);
}

$("refresh-desktop-btn").onclick = () => refreshDesktop().then(() => toast("已刷新内置工具状态")).catch(showError);

/* ==================== MAIN REFRESH LOOP ==================== */
function applyTaskProjection(nextWS,nextJobs){
  const wsChanged=nextWS!==undefined&&!sameProjection(workspaces,nextWS);
  const jobsChanged=nextJobs!==undefined&&!sameProjection(jobs,nextJobs);
  if(wsChanged){workspaces=nextWS;renderWorkspaces();}
  if(jobsChanged)jobs=nextJobs;
  if(wsChanged||jobsChanged){renderJobs();updateActivityBadge();}
  if(wsChanged&&me?.admin)renderClients(clientsCache,false);
}
function applyConsoleSections(sections){
  const first=!consoleStreamReady;
  consoleEpoch++;
  Object.assign(consoleSections,sections);
  consoleStreamReady=["jobs","workspaces","asks"].every(k=>Array.isArray(consoleSections[k]))&&!!consoleSections.gate;
  if(first&&activeNode==="local"){renderWorkspaces();renderJobs();}
  if(activeNode==="local")applyTaskProjection(Array.isArray(sections.workspaces)?sections.workspaces:undefined,Array.isArray(sections.jobs)?sections.jobs:undefined);
  if(Array.isArray(sections.asks)&&(first||!sameProjection(pendingHumanAsks,sections.asks))){pendingHumanAsks=sections.asks;renderHumanAsks();}
  if(sections.gate&&(first||!sameProjection(humanGateState,sections.gate))){humanGateState=sections.gate;renderHumanGate();}
}

function refreshMeta(force=false){
  if(!force&&Date.now()-lastMetaFetch<=8000)return topologyFlight?.promise||Promise.resolve();
  lastMetaFetch=Date.now();
  if(me?.admin){refreshClients(false).catch(showError);refreshBrowserConsole();refreshUpdateStatus();}
  return refreshTopology().catch(()=>{});
}
async function refresh(forceMeta = false) {
  const sessionToken=token,target=activeNode,epoch=consoleEpoch,session=api.stamp(),revision=api.revision();
  const [wsRes,jobRes]=await Promise.allSettled([api(nodePath("/workspaces")),api(nodePath("/jobs"))]);
  if(token!==sessionToken||api.stamp()!==session||api.revision()!==revision||activeNode!==target||!me)return;
  if(wsRes.status!=="fulfilled")throw wsRes.reason;
  if(jobRes.status!=="fulfilled")throw jobRes.reason;
  // An SSE update may have overtaken a manual HTTP read. Do not overwrite
  // the newer projection with the old response.
  if(target!=="local"||epoch===consoleEpoch){applyTaskProjection(wsRes.value,jobRes.value);if(forceMeta){renderWorkspaces();renderJobs();updateActivityBadge();}}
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
        reloadAfterVersionChange(h.version, h.version);
      }
    }).catch(() => {
      if (!isNativeDesktop && ++browserFailures >= 3) location.replace("about:blank");
    }).finally(()=>{healthFlight=null;});
  }
  if (me?.admin && !document.hidden && connectionSeen && Date.now() - connectionSeen > 15000 && connectionAbort) {
    stopConnectionEvents(); tunnelStale = localStale = true; paintConnections(); startConnectionEvents();
  }
  if (me && !document.hidden) {
    if (me.admin) refreshCollabBadges($("collab-workers-list"));
    if(!refreshTick){refreshTick=(!consoleStreamReady||activeNode!=="local"?refresh():refreshMeta()).catch(()=>{}).finally(()=>{refreshTick=null;});}
    if(me.admin&&!consoleStreamReady){refreshHumanAsks().catch(()=>{});refreshHumanGate().catch(()=>{});}
    if (selected && !$("jobs").hidden && !sseAbort) loadLog().catch(() => {});
  }
}, 2000);


/* ==================== LIBRARY: MCP SERVERS, SKILLS & CUA GRANTS ==================== */
let capData = null, capEpoch = 0, libTab = "mcp", skillData = [], skillPending = null, sharedMCP = [], mcpEditing = null;
const skillExpanded = new Set(), mcpExpanded = new Set(), mcpProbes = new Map(), oauthDrafts = new Map();

function capButton(label, fn) {
  const b = node("button", label, "secondary");
  b.type = "button";
  b.onclick = async () => { b.disabled = true; try { await fn(); } catch (e) { showError(e); } finally { b.disabled = false; } };
  return b;
}
function capFillSelect(el, items) {
  const prior = el.value; el.replaceChildren();
  for (const [id, label] of items) { const o = node("option", label); o.value = id; el.append(o); }
  if (items.some(([id]) => id === prior)) el.value = prior;
}
function skillSwitch(label, on, change) {
  const b = node("button", undefined, "lib-switch" + (on ? " on" : ""));
  b.type = "button"; b.setAttribute("role", "switch"); b.setAttribute("aria-label", label); b.setAttribute("aria-checked", String(on)); b.append(node("i"));
  b.onclick = async () => { b.disabled = true; try { await change(); await refreshCapabilities(); } catch (e) { showError(e); b.disabled = false; } };
  return b;
}

async function refreshCapabilities() {
  if (!me?.admin) return;
  const epoch = ++capEpoch, t = token;
  const [d, skills, servers] = await Promise.all([api("/capabilities"), api("/skills"), api("/mcp-servers")]);
  if (epoch !== capEpoch || token !== t || !me?.admin) return;
  capData = d; skillData = skills; sharedMCP = servers;
  capFillSelect($("cap-node"), d.nodes.map(x => [x, x === "local" ? "本机 (local)" : x]));
  $("badge-capabilities").textContent = d.bindings.filter(b => b.enabled).length + servers.filter(s => s.enabled).length;
  renderCapabilityBindings(); renderCapabilityGrants(); renderSkillsLibrary(); renderSharedMCP();
}

function selectLibraryTab(tab) {
  libTab = tab;
  $("mcp-library").hidden = tab !== "mcp";
  if (currentPanel === "capabilities") { currentView = tab; syncNavigation(); }
  if ($("cap-lib-head")) $("cap-lib-head").hidden = (tab === "agents" || tab === "system");
  $("cap-library-pane").hidden = tab !== "mcp";
  $("cap-agent-pane").hidden = tab !== "agents";
  $("cap-skills-pane").hidden = tab !== "skills";
  if ($("cap-system-pane")) $("cap-system-pane").hidden = tab !== "system";
  if (tab === "system") refreshStorage().catch(() => {});
  if (capData) { renderCapabilityBindings(); if (tab === "skills") renderSkillsLibrary(); if (tab === "mcp") renderSharedMCP(); }
}

function resourceRuntimeDetail(resource, target) {
  const box = node("div", undefined, "cap-muted");
  const leases = (capData?.runtime || []).filter(x => x.resource === resource && x.node === target);
  if (!leases.length) { box.textContent = "运行态 · 无活动连接"; return box; }
  for (const l of leases) {
    const labels = { queued: "排队", connecting: "连接中", active: "调用中", idle: "空闲复用", disconnected: "已断开" };
    box.append(node("div", [l.actor, labels[l.state] || l.state, l.server_name, l.server_version].filter(Boolean).join(" · ")));
  }
  return box;
}

function renderCapabilityBindings() {
  if (!capData) return;
  const target = $("cap-node").value, box = $("cap-list"); box.replaceChildren();
  const q = $("cap-search").value.trim().toLowerCase(), enabledOnly = $("cap-enabled-only").checked;
  const items = capData.catalog.filter(d => {
    const b = capData.bindings.find(x => x.id === d.id && x.node === target);
    return (!enabledOnly || b?.enabled) && (!q || (d.name + " " + d.description + " " + d.id).toLowerCase().includes(q));
  });
  for (const d of items) {
    const b = capData.bindings.find(x => x.id === d.id && x.node === target);
    const group = node("div", undefined, "cap-item"), row = node("div", undefined, "cap-row"), who = node("div", undefined, "cap-who");
    const head = node("div", undefined, "cap-title");
    head.append(node("strong", d.name), node("span", "系统内置能力", "tag"));
    who.append(head, node("div", d.description, "cap-muted"));
    const sw = skillSwitch(d.name + " " + target + " 启用", !!b?.enabled, () => api("/capabilities/binding", "PUT", { id: d.id, node: target, enabled: !b?.enabled }));
    row.append(who, sw); group.append(row); box.append(group);
  }
}
$("cap-search").oninput = () => { renderCapabilityBindings(); renderSharedMCP(); };
$("cap-enabled-only").onchange = () => { renderCapabilityBindings(); renderSharedMCP(); };
$("cap-node").onchange = () => { renderCapabilityBindings(); renderCapabilityGrants(); };
$("cap-refresh").onclick = () => refreshCapabilities().catch(showError);

function renderCapabilityGrants() {
  const box = $("cap-grants"); box.replaceChildren();
  const target = $("cap-node")?.value || "local";
  const bound = capData.bindings.some(x => x.id === "cua-driver" && x.node === target && x.enabled);
  for (const c of capData.clients.filter(x => !x.revoked)) {
    const row = node("div", undefined, "cap-row"), who = node("div", undefined, "cap-who");
    who.append(node("strong", c.label || c.name), node("div", "节点 " + target + " · 默认目录 " + c.workspace, "cap-muted"));
    const on = target === "local" ? !!capData.grants[c.name] : !!(capData.grants_by_node?.[c.name]?.[target]);
    const sw = skillSwitch(c.name + " Cua 授权", on, () => api("/capabilities/grant", "PUT", { actor: c.name, node: target, enabled: !on }));
    sw.disabled = !bound;
    const preset = agentPresets.find(a => a.defaultId === c.name);
    row.append(brandIcon(preset?.icon || "", { mono: !!preset?.mono, tile: !!preset?.tile }), who, sw);
    box.append(row);
  }
  $("cap-test").disabled = !bound;
}
$("cap-test").onclick = async () => {
  const b = $("cap-test"), status = $("cap-test-status"); b.disabled = true; status.hidden = false; status.textContent = "正在检查…";
  try {
    const r = await api("/tools/exec", "POST", { node: "local", capability: "cua-driver", operation: "list_windows", arguments: { on_screen_only: true } });
    status.textContent = r.is_error ? "暂不可用" : "检查通过 · 可后台读取窗口";
    $("cap-test-output").hidden = false; $("cap-test-output").textContent = r.text || "";
  } catch (e) {
    status.textContent = "检查失败"; $("cap-test-output").hidden = false; $("cap-test-output").textContent = e.message || String(e);
  } finally { b.disabled = false; }
};

const skillPackageExpanded = new Set(["@builtin"]);
function renderSkillsLibrary() {
  const box = $("skill-list"); box.replaceChildren();
  const q = $("skill-search").value.trim().toLowerCase();
  const groups = new Map();
  for (const s of skillData || []) {
    const key = s.source?.package || (s.builtin ? "@builtin" : s.source?.path ? "@local" : "@manual");
    if (!groups.has(key)) groups.set(key, []);
    groups.get(key).push(s);
  }
  const labels = {"@builtin":"Magterm 内置", "@local":"本机独立技能", "@manual":"手动导入"};
  const ordered = [...groups].sort(([a],[b]) => a === "@builtin" ? -1 : b === "@builtin" ? 1 : a.localeCompare(b));
  for (const [key, members] of ordered) {
    const title = labels[key] || key.split("/").pop();
    const packageMatch = (key + " " + title).toLowerCase().includes(q);
    const matched = members.filter(s => {
      const info = skillDisplayInfo(s.entry.frontmatter.name, s.entry.frontmatter.description);
      return packageMatch || (s.entry.frontmatter.name + " " + s.entry.frontmatter.description + " " + info.title + " " + info.desc).toLowerCase().includes(q);
    }).sort((a,b) => a.entry.frontmatter.name.localeCompare(b.entry.frontmatter.name));
    if (!matched.length) continue;
    const open = !!q || skillPackageExpanded.has(key);
    const group = node("div", undefined, "cap-item skill-package");
    const header = node("div", undefined, "cap-row");
    const who = node("div", undefined, "cap-who");
    const expand = capButton((open ? "▾ " : "▸ ") + title, () => {
      if (skillPackageExpanded.has(key)) skillPackageExpanded.delete(key); else skillPackageExpanded.add(key);
      renderSkillsLibrary();
    });
    const count = members.filter(s => s.enabled).length;
    const commits = [...new Set(members.map(s => s.source?.commit).filter(Boolean))];
    const subtitle = [labels[key] ? "" : key, members.length + " 个技能 · " + count + " 已启用", commits.length === 1 ? commits[0].slice(0,8) : commits.length ? "混合版本" : "", members.some(s=>s.source?.missing) ? "部分或全部原文件已移除" : ""].filter(Boolean).join(" · ");
    who.append(expand, node("div", subtitle, "cap-muted"));
    header.append(who);
    if (!labels[key]) {
      const actions = node("div", undefined, "cap-controls");
      const setEnabled = async enabled => {
        try { await api("/skills/package", "PUT", {package:key, enabled}); await refreshCapabilities(); } catch(e) {showError(e);}
      };
      if (count < members.length) actions.append(capButton("全部启用", () => setEnabled(true)));
      if (count > 0) actions.append(capButton("全部停用", () => setEnabled(false)));
      if (members.some(s=>s.source?.missing)) actions.append(capButton("清理已卸载副本", async () => {
        if (!confirm("只清理原文件已移除的 Magterm 技能副本，不删除电脑文件。继续？")) return;
        try { await api("/skills/package/remove-missing","POST",{package:key}); await refreshCapabilities(); } catch(e) {showError(e);}
      }));
      header.append(actions);
    }
    group.append(header); box.append(group);
    if (!open) continue;
    if (!labels[key]) {
      const controls = node("div", undefined, "cap-detail");
      controls.append(node("div", "整包分配给 AI（保留单项调整）", "cap-muted"));
      for (const c of (capData?.clients || []).filter(c => !c.revoked)) {
        const row = node("div", undefined, "cap-row");
        const n = members.filter(s => s.agents.includes(c.name)).length;
        row.append(node("span", (c.label || c.name) + " · " + n + "/" + members.length));
        const setGrant = async enabled => {
          try { await api("/skills/package/grant","PUT",{package:key,actor:c.name,enabled}); await refreshCapabilities(); } catch(e) {showError(e);}
        };
        if(n<members.length) row.append(capButton("全部分配",()=>setGrant(true)));
        if(n>0) row.append(capButton("全部取消",()=>setGrant(false)));
        controls.append(row);
      }
      group.append(controls);
    }
    const list = node("div", undefined, "cap-detail");
    for (const s of matched) renderSkillRow(list,s);
    group.append(list);
  }
  if (!box.childNodes.length) box.append(node("div", "没有符合条件的技能", "cap-empty"));
}

function renderSkillRow(box,s) {
    const { name, description } = s.entry.frontmatter;
    const info = skillDisplayInfo(name, description);
    const group = node("div", undefined, "cap-item"), r = node("div", undefined, "cap-row"), who = node("div", undefined, "cap-who"), title = node("div", undefined, "cap-title");
    title.append(node("strong", info.title), node("span", s.builtin ? "官方内置" : s.source?.missing ? "原文件已移除" : s.source?.path ? "本机同步" : "我导入的", "tag"));
    who.append(title, node("div", info.desc, "cap-muted"), node("div", (s.enabled ? "已开启" : "已关闭") + " · 已开放给 " + s.agents.length + " 个 AI 软件", "cap-muted"));
    const actions = node("div", undefined, "cap-controls");
    actions.append(
      capButton(skillExpanded.has(s.id) ? "收起" : "分配给哪些 AI ›", async () => { if (skillExpanded.has(s.id)) skillExpanded.delete(s.id); else skillExpanded.add(s.id); renderSkillsLibrary(); }),
      skillSwitch(info.title + " 启用", s.enabled, () => api("/skills/" + s.id, "PUT", { enabled: !s.enabled }))
    );
    r.append(who, actions); group.append(r);
    if (skillExpanded.has(s.id)) {
      const detail = node("div", undefined, "cap-detail");
      detail.append(node("strong", "允许哪些 AI 使用这项技能"));
      for (const c of (capData?.clients || []).filter(c => !c.revoked)) {
        const line = node("div", undefined, "cap-row"), on = s.agents.includes(c.name);
        line.append(node("span", c.label || c.name), skillSwitch(name + " 分配给 " + c.name, on, () => api("/skills/" + s.id + "/grant", "PUT", { actor: c.name, enabled: !on })));
        detail.append(line);
      }
      if (s.source?.path && !s.source?.missing) {
        detail.append(node("div", "来源：" + s.source.path + " · 由安装器管理；可停用，不会删除原始文件。", "cap-muted"));
      } else if (!s.builtin) {
        detail.append(capButton("移除技能", async () => { if (!confirm("移除此技能？")) return; await api("/skills/" + s.id, "DELETE"); await refreshCapabilities(); }));
      }
      group.append(detail);
    }
    box.append(group);
}
$("skill-search").oninput = renderSkillsLibrary;
$("skill-add").onclick = () => { $("skill-folder").value = ""; $("skill-folder").click(); };
$("skill-folder").onchange = () => {
  const fs = [...$("skill-folder").files]; if (!fs.length) return;
  const folder = fs[0].webkitRelativePath.split("/")[0];
  if (!folder || fs.length > 512) { showError(Error("请选择有效的技能目录")); return; }
  skillPending = { folder, fs };
  $("skill-import-preview").hidden = false;
  $("skill-import-summary").textContent = folder + " · " + fs.length + " 个文件";
  $("skill-import-files").textContent = fs.map(f => f.webkitRelativePath.slice(folder.length + 1) + " · " + f.size + " B").join("\n");
};
$("skill-import-cancel").onclick = () => { skillPending = null; $("skill-import-preview").hidden = true; };
$("skill-import-confirm").onclick = async () => {
  if (!skillPending) return;
  const b = $("skill-import-confirm"), pending = skillPending; b.disabled = true;
  try {
    const files = Object.create(null);
    for (const f of pending.fs) {
      const data = new Uint8Array(await f.arrayBuffer());
      let text = "";
      for (let i = 0; i < data.length; i += 16384) text += String.fromCharCode(...data.subarray(i, i + 16384));
      files[f.webkitRelativePath.slice(pending.folder.length + 1)] = btoa(text);
    }
    await api("/skills/import", "POST", { folder: pending.folder, files });
    skillPending = null; $("skill-import-preview").hidden = true; await refreshCapabilities(); toast("技能已导入");
  } catch (e) { showError(e); } finally { b.disabled = false; }
};

function oauthPanel(s) {
  const outer = node("div", undefined, "editor-card"), status = node("div", undefined, "cap-muted");
  const names = { pending: "等待浏览器授权", authorized: "已授权", refreshable: "可自动刷新", reauthorize: "需要重新授权" };
  status.textContent = "OAuth · " + (names[s.oauth_status] || "未配置");
  outer.append(status);
  const link = oauthDrafts.get(s.id);
  if (link && s.oauth_status === "pending") {
    const a = document.createElement("a"); a.href = link; a.target = "_blank"; a.rel = "noopener noreferrer"; a.textContent = "打开授权页面"; outer.append(a);
  }
  const form = document.createElement("form"); form.hidden = true;
  const field = (title, ph) => { const l = document.createElement("label"); l.textContent = title; const i = document.createElement("input"); i.placeholder = ph; l.append(i); form.append(l); return i; };
  const issuer = field("Issuer", "https://auth.example.com"), client = field("Client ID", "client-id"), scope = field("Scope（可选）", "read");
  issuer.required = true; client.required = true;
  const start = node("button", "生成授权链接", "primary"); start.type = "submit"; form.append(start);
  const configure = capButton(s.oauth_status ? "重新授权" : "配置 OAuth", async () => {
    const state = await api("/mcp-servers/" + s.id + "/oauth");
    issuer.value = state.issuer || ""; client.value = state.client_id || ""; scope.value = state.scope || "";
    form.hidden = false;
  });
  configure.disabled = s.enabled;
  outer.append(configure, form);
  form.onsubmit = async e => {
    e.preventDefault(); start.disabled = true;
    try {
      const result = await api("/mcp-servers/" + s.id + "/oauth", "POST", { revision: s.revision, issuer: issuer.value.trim(), client_id: client.value.trim(), scope: scope.value.trim() });
      oauthDrafts.set(s.id, result.authorization_url); await refreshCapabilities(); toast("请打开授权页面完成登录");
    } catch (err) { showError(err); } finally { start.disabled = false; }
  };
  if (s.oauth_status) {
    outer.append(capButton("解除 OAuth", async () => {
      await api("/mcp-servers/" + s.id + "/oauth", "DELETE", { revision: s.revision });
      oauthDrafts.delete(s.id); await refreshCapabilities();
    }));
  }
  return outer;
}

function renderSharedMCP() {
  const box = $("mcp-list"); box.replaceChildren();
  const q = $("cap-search").value.trim().toLowerCase();
  for (const s of sharedMCP.filter(s => (!q || s.name.toLowerCase().includes(q)) && (!$("cap-enabled-only").checked || s.enabled))) {
    const group = node("div", undefined, "cap-item"), row = node("div", undefined, "cap-row"), who = node("div", undefined, "cap-who"), title = node("div", undefined, "cap-title");
    title.append(node("strong", s.name), node("span", s.transport === "http" ? "HTTP" : s.transport === "ssh" ? ("SSH · " + s.node) : "本机", "tag"));
    who.append(title, node("div", (s.enabled ? "已启用" : "未启用") + " · " + s.agents.length + " 个智能体", "cap-muted"));
    const actions = node("div", undefined, "cap-controls");
    actions.append(
      capButton(mcpExpanded.has(s.id) ? "收起" : "详情 ›", async () => { if (mcpExpanded.has(s.id)) mcpExpanded.delete(s.id); else mcpExpanded.add(s.id); renderSharedMCP(); }),
      skillSwitch(s.name + " 启用", s.enabled, async () => { await api("/mcp-servers/" + s.id, "PUT", { enabled: !s.enabled }); mcpProbes.delete(s.id); })
    );
    row.append(who, actions); group.append(row);
    if (mcpExpanded.has(s.id)) {
      const detail = node("div", undefined, "cap-detail"), buttons = node("div", undefined, "cap-controls");
      const probe = capButton("检查连接", async () => {
        try { const r = await api("/mcp-servers/" + s.id + "/probe", "POST"); mcpProbes.set(s.id, { ok: true, tools: r.tools || [] }); }
        catch (e) { mcpProbes.set(s.id, { ok: false, error: e.message }); }
        await refreshCapabilities();
      });
      probe.disabled = !s.enabled;
      const edit = capButton("编辑", async () => openMCPForm(s)); edit.disabled = s.enabled || !!s.oauth_status;
      buttons.append(probe, edit, capButton("移除", async () => { if (!confirm("移除此服务器？")) return; await api("/mcp-servers/" + s.id, "DELETE"); mcpProbes.delete(s.id); await refreshCapabilities(); }));
      detail.append(buttons, resourceRuntimeDetail(s.id, s.node || "local"));
      if (s.transport === "http") detail.append(oauthPanel(s));
      const result = mcpProbes.get(s.id);
      if (result) detail.append(node("pre", result.ok ? ("可用工具 (" + result.tools.length + ")：\n" + result.tools.map(t => t.name).join(", ")) : ("连接失败：" + result.error), "pg-pre"));
      detail.append(node("strong", "分配给智能体"));
      for (const c of (capData?.clients || []).filter(c => !c.revoked)) {
        const r = node("div", undefined, "cap-row"), on = s.agents.includes(c.name);
        const sw = skillSwitch(s.name + " 分配给 " + c.name, on, () => api("/mcp-servers/" + s.id + "/grant", "PUT", { actor: c.name, enabled: !on }));
        sw.disabled = !s.enabled;
        r.append(node("span", c.label || c.name), sw); detail.append(r);
      }
      group.append(detail);
    }
    box.append(group);
  }
  if (!box.childNodes.length) box.append(node("div", "暂无共享 MCP 服务器", "cap-empty"));
}

function syncMCPForm() {
  const mode = $("mcp-transport").value, http = mode === "http", ssh = mode === "ssh";
  $("mcp-stdio-fields").hidden = http; $("mcp-http-fields").hidden = !http; $("mcp-ssh-fields").hidden = !ssh;
  capFillSelect($("mcp-node"), (capData?.ssh_nodes || []).map(n => [n, n]));
  $("mcp-command").required = !http; $("mcp-endpoint").required = http; $("mcp-node").required = ssh;
}
$("mcp-transport").onchange = syncMCPForm;
function openMCPForm(s = null) {
  mcpEditing = s; $("mcp-form").reset();
  $("mcp-form-title").textContent = s ? "编辑 MCP 服务器" : "添加 MCP 服务器";
  $("mcp-transport").disabled = !!s; $("mcp-node").disabled = !!s;
  $("mcp-env-remove-row").hidden = !s; $("mcp-bearer-clear-row").hidden = !s;
  if (s) {
    $("mcp-name").value = s.name; $("mcp-transport").value = s.transport;
    $("mcp-command").value = s.command || ""; $("mcp-args").value = (s.args || []).join("\n");
    $("mcp-endpoint").value = s.endpoint || ""; $("mcp-cwd").value = s.cwd || "";
  }
  syncMCPForm(); if (s && s.transport === "ssh") $("mcp-node").value = s.node;
  $("mcp-form").hidden = false; $("mcp-name").focus();
}
$("mcp-add").onclick = () => openMCPForm();
$("mcp-cancel").onclick = () => { $("mcp-form").hidden = true; $("mcp-form").reset(); mcpEditing = null; };
$("mcp-form").onsubmit = async e => {
  e.preventDefault(); const b = e.currentTarget.querySelector("[type=submit]"); b.disabled = true;
  try {
    const http = $("mcp-transport").value === "http", editing = mcpEditing;
    const env = JSON.parse($("mcp-env").value || "{}");
    const payload = { name: $("mcp-name").value, command: http ? "" : $("mcp-command").value, args: http ? [] : $("mcp-args").value.split(/\r?\n/).filter(Boolean), endpoint: http ? $("mcp-endpoint").value : "", cwd: http ? "" : $("mcp-cwd").value };
    if (http) { if ($("mcp-bearer-clear").checked) payload.bearer = ""; else if ($("mcp-bearer").value) payload.bearer = $("mcp-bearer").value; }
    else { payload.env = env; if (editing) payload.remove_env = $("mcp-env-remove").value.split(/\r?\n/).map(x => x.trim()).filter(Boolean); }
    if (editing) payload.revision = editing.revision; else { payload.transport = $("mcp-transport").value; payload.node = payload.transport === "ssh" ? $("mcp-node").value : "local"; }
    const v = await api("/mcp-servers" + (editing ? "/" + encodeURIComponent(editing.id) : ""), editing ? "PATCH" : "POST", payload);
    mcpExpanded.add(v.id); $("mcp-form").reset(); $("mcp-form").hidden = true; mcpEditing = null; await refreshCapabilities(); toast(editing ? "配置已更新" : "服务器已添加");
  } catch (e) { showError(e); } finally { b.disabled = false; }
};

/* ==================== ONLINE ZERO-DOWNTIME UPGRADE ==================== */
let updateState = null;
let updatePollTimer = null;
let updateWaitingReload = false;
let updateReloadIssued = false;
let updateCheckPromise = null;
let updateSnapshotEpoch=0;

function formatBytesSpeed(bps) {
  if (!bps || bps <= 0) return "";
  if (bps >= 1e6) return (bps / 1e6).toFixed(1) + " MB/s";
  if (bps >= 1e3) return Math.round(bps / 1e3) + " KB/s";
  return bps + " B/s";
}

function updateStepText(u) {
  const stepMap = { verifying: "校验签名与哈希…", unpacking: "解压安装包…", preflight: "预检新版本…", swapping: "原子替换中…" };
  if (u.step && stepMap[u.step]) return stepMap[u.step];
  if (u.total > 0) {
    const pct = Math.min(100, Math.max(0, Math.floor(((u.done || 0) / u.total) * 100)));
    const sp = formatBytesSpeed(u.speed);
    return "下载中 " + pct + "%" + (sp ? " · " + sp : "");
  }
  return "下载中…";
}

let releaseNotesEpoch=0,releaseHistoryEpoch=0;
function renderReleaseNotes(target,releases){
 target.replaceChildren();
 if(!releases.length){target.append(node("p","暂无已公开的更新说明。"));return}
 for(const r of releases){
  const section=node("section"),heading=node("h4","v"+r.version);
  section.append(heading);
  if(r.published_at)section.append(node("small",new Date(r.published_at).toLocaleDateString()));
  const body=(r.notes||"").trim();
  if(!body){section.append(node("p","此版本没有发布更新说明。"));target.append(section);continue}
  let parent=section,list=null;
  for(const line of body.split(/\r?\n/)){
   const h=line.match(/^#{1,6}\s+(.+)$/),item=line.match(/^[-*]\s+(.+)$/);
   if(h){list=null;parent=section;
    if(/详细变更|技术细节|提交记录|完整变更|full changelog/i.test(h[1])){
     const details=node("details");details.append(node("summary",h[1]));section.append(details);parent=details;
    }else section.append(node("strong",h[1]));
   }else if(item){if(!list){list=node("ul");parent.append(list)}list.append(node("li",item[1]))}
   else if(line.trim()){list=null;parent.append(node("p",line))}
  }
  target.append(section);
 }
}
function loadUpgradeNotes(u) {
  renderReleaseNotes($("update-modal-notes"), [{ version: u.latest, notes: u.notes }]);
}
function closeUpdateModal() {
  ++releaseNotesEpoch;
  const b = $("update-backdrop");
  if (b) b.hidden = true;
}

function openUpdateModal(u) {
  const b = $("update-backdrop");
  if (!b || !u) return;
  $("update-modal-title").textContent = u.name || ("发现新版本 v" + u.latest);
  $("update-modal-ver").textContent = "v" + u.current + " → v" + u.latest;
  const sizeStr = u.asset_size ? ((u.asset_size / 1e6).toFixed(1) + " MB · ") : "";
  const modeStr = u.socket_activated ? "launchd 端口托管已启用，切换期间请求可能等待，窗口原位刷新" : "空闲时自动替换并重载，窗口原位刷新";
  const identityChange = u.state === "error" && (u.error || "").includes("签名身份不一致");
  $("update-modal-meta").textContent = identityChange ? u.error : sizeStr + modeStr;

  const link = $("update-modal-link");
  if (u.url) { link.href = u.url; link.hidden = false; } else { link.hidden = true; }
  const applyBtn = $("update-modal-apply");
  applyBtn.disabled = !u.can_apply || identityChange;
  applyBtn.textContent = identityChange ? "请前往 Release 手动安装" : u.can_apply ? "下载并无缝升级" : "请前往 Release 手动下载";
  applyBtn.onclick = () => {
    closeUpdateModal();
    triggerUpdateApply("idle");
  };
  b.hidden = false;
  loadUpgradeNotes(u);
}

function reloadAfterVersionChange(version, expected) {
  if (updateReloadIssued) return;
  updateReloadIssued = true;
  if (expected && version === expected) {
    try { sessionStorage.setItem("magterm_just_upgraded", version); } catch {}
  }
  location.reload();
}

function acceptUpdateSnapshot(u) {
  if (updateReloadIssued || !u) return;
  const prev = updateState;
  // The new daemon can already be idle before restarting is observed.
  if (prev?.current && u.current && prev.current !== u.current) {
    reloadAfterVersionChange(u.current, prev.latest);
    return;
  }
  updateState = u;
  renderUpdateButton(u);
  scheduleUpdatePoll(u);
}

function waitForUpgradedDaemon(prevVer, expected) {
  if (updateWaitingReload || updateReloadIssued) return;
  updateWaitingReload = true;
  const started = Date.now();
  const poll = async () => {
    try {
      const response=await fetch("/healthz", {cache:"no-store",signal:AbortSignal.timeout(3000)});
      const h=response.ok?await response.json():null;
      if(h?.status==="ok"&&h.version&&h.version!==prevVer){
        reloadAfterVersionChange(h.version,expected);
        return;
      }
    } catch {}
    if(Date.now()-started<45000&&!updateReloadIssued)setTimeout(poll,400);
    else {updateWaitingReload=false;if(!updateReloadIssued){refreshUpdateStatus();showError(new Error("新版尚未确认启动，请查看更新状态与诊断记录。"))}}
  };
  setTimeout(poll,300);
}

function triggerUpdateApply(when) {
  ++updateSnapshotEpoch;
  api("/update/apply", "POST", { when })
    .then(acceptUpdateSnapshot)
    .catch(e => {
      showError(e);
      refreshUpdateStatus();
    });
}

function scheduleUpdatePoll(u) {
  clearTimeout(updatePollTimer);
  if (!u || updateReloadIssued) return;
  if (["downloading", "verifying", "waiting"].includes(u.state)) {
    updatePollTimer = setTimeout(refreshUpdateStatus, 700);
  } else if (u.state === "restarting") {
    waitForUpgradedDaemon(u.current,u.latest);
  }
}

function renderCheckUpdate(u) {
 const btn=$("check-update-btn");
 if(!btn)return;
 btn.hidden=!me?.admin;
 const checking=!!updateCheckPromise||!!u?.checking;
 const upgrading=["downloading","verifying","waiting","restarting"].includes(u?.state);
 btn.disabled=checking||upgrading;
 btn.textContent=checking?"检查中…":"检查更新";
 btn.title=u?.check_error?"检查失败："+u.check_error:u?.checked_at?"上次检查："+new Date(u.checked_at).toLocaleString():"检查 GitHub Release";
}
function checkForUpdates(notify=false) {
 if(!me?.admin)return Promise.resolve(null);
 if(updateCheckPromise)return updateCheckPromise.then(u=>{if(notify)reportCheck(u);return u});
 const requestToken=token;
 const epoch=++updateSnapshotEpoch;
 updateCheckPromise=api("/update/check","POST",{}).then(u=>{
  if(token!==requestToken||!me?.admin||epoch!==updateSnapshotEpoch)return null;
  acceptUpdateSnapshot(u);
  return u;
 }).finally(()=>{updateCheckPromise=null;renderCheckUpdate(updateState)});
 renderCheckUpdate(updateState);
 return updateCheckPromise.then(u=>{if(notify)reportCheck(u);return u});
}
function reportCheck(u){
 if(!u)return;
 if(u.check_error){showError(new Error("检查更新失败："+u.check_error));return}
 if(u.state==="error"){showError(new Error(u.error||"上次升级失败，请查看诊断"));return}
 if(["downloading","verifying","waiting","restarting"].includes(u.state)){toast("更新正在进行");return}
 if(u.latest&&u.latest!==u.current&&u.state!=="idle"){toast("发现新版本 v"+u.latest);return}
 toast("已是最新版本 v"+u.current);
}
$("check-update-btn").onclick=()=>checkForUpdates(true).catch(showError);
document.addEventListener("magterm:console-open",()=>checkForUpdates(false).catch(()=>{}));
function renderUpdateButton(u) {
  renderCheckUpdate(u);
  const btn = $("update-btn");
  const label = $("update-btn-label");
  if (!btn || !label) return;
  if (!u || !u.latest || u.state === "idle" || u.state === "checking") {
    btn.hidden = true;
    return;
  }
  btn.hidden = false;
  btn.classList.remove("busy", "waiting", "err");

  if (u.state === "downloading" || u.state === "verifying") {
    btn.classList.add("busy");
    label.textContent = updateStepText(u);
    btn.title = "正在下载并校验 v" + u.latest;
    btn.onclick = null;
    return;
  }
  if (u.state === "restarting") {
    btn.classList.add("busy");
    label.textContent = "正在无缝切换…";
    btn.title = "新版本 v" + u.latest + " 接管端口后将自动原位刷新";
    btn.onclick = null;
    waitForUpgradedDaemon(u.current,u.latest);
    return;
  }
  if (u.state === "waiting") {
    btn.classList.add("waiting");
    const busyCount = (u.busy_jobs || 0) + (u.busy_sessions || 0);
    label.textContent = "等待空闲升级";
    btn.title = "当前有 " + busyCount + " 个活跃任务/会话，结束后自动升级到 v" + u.latest + "；点击立即强制切换";
    btn.onclick = () => triggerUpdateApply("now");
    return;
  }
  if (u.state === "error") {
    btn.classList.add("err");
    const identityChange = (u.error || "").includes("签名身份不一致");
    label.textContent = identityChange ? "需要迁移签名" : "升级失败 · 重试";
    btn.title = (u.error || "下载或校验失败") + (identityChange ? "（查看安装说明）" : "（点击重试）");
    btn.onclick = () => identityChange ? openUpdateModal(u) : triggerUpdateApply("idle");
    return;
  }
  label.textContent = "更新 v" + u.latest;
  btn.title = "发现新版本 v" + u.latest + "（当前 v" + u.current + "），点击查看更新内容并无缝升级";
  btn.onclick = () => openUpdateModal(u);
}

function refreshUpdateStatus() {
  if (!me?.admin||updateCheckPromise) return;
  const epoch=updateSnapshotEpoch;
  api("/update")
    .then(u=>{if(epoch===updateSnapshotEpoch&&me?.admin)acceptUpdateSnapshot(u)})
    .catch(() => {
      if(!updateReloadIssued&&["downloading","verifying","waiting","restarting"].includes(updateState?.state)){
        clearTimeout(updatePollTimer);
        updatePollTimer=setTimeout(refreshUpdateStatus,700);
      }
    });
}

if ($("update-modal-cancel")) $("update-modal-cancel").onclick = closeUpdateModal;
if ($("update-backdrop")) {
  $("update-backdrop").onclick = e => { if (e.target === $("update-backdrop")) closeUpdateModal(); };
}
try {
  const upgraded = sessionStorage.getItem("magterm_just_upgraded");
  if (upgraded) {
    sessionStorage.removeItem("magterm_just_upgraded");
    setTimeout(() => toast("已更新至 v" + upgraded), 400);
  }
} catch {}

/* ==================== NODE SUDO PRIVILEGE TOGGLE ==================== */
function closeSudoModal() {
  const b = $("sudo-backdrop");
  if (b) b.hidden = true;
  sudoTarget = null;
  if ($("sudo-password")) $("sudo-password").value = "";
  if ($("sudo-status")) { $("sudo-status").textContent = ""; $("sudo-status").style.color = ""; }
}

function openSudoModal(n) {
  const b = $("sudo-backdrop");
  if (!b) return;
  sudoTarget = n.name;
  $("sudo-title").textContent = "开启「" + (n.label || n.name) + "」管理员权限";
  if ($("sudo-node")) $("sudo-node").textContent = n.name;
  $("sudo-password").value = "";
  $("sudo-status").textContent = "";
  $("sudo-status").style.color = "";
  $("sudo-confirm").disabled = false;
  $("sudo-cancel").disabled = false;
  b.hidden = false;
  setTimeout(() => $("sudo-password")?.focus(), 30);
}

async function toggleNodeSudo(n) {
  if (!n || sudoRequests.has(n.name)) return;
  const next = !n.sudo_enabled;
  sudoRequests.add(n.name);
  clearError();
  renderNodesMatrix();
  try {
    const res = await api("/nodes/" + encodeURIComponent(n.name) + "/sudo", "PUT", { enabled: next });
    if (res?.needs_password) {
      openSudoModal(n);
      return;
    }
    const current = fleetNodes.find(x => x.name === n.name);
    if (current) current.sudo_enabled = !!res.enabled;
    toast(res.enabled ? ("已开启「" + (n.label || n.name) + "」管理员权限") : ("已关闭「" + (n.label || n.name) + "」管理员权限"));
  } catch (e) {
    showError(e);
  } finally {
    sudoRequests.delete(n.name);
    renderNodesMatrix();
  }
}

$("sudo-cancel").onclick = () => { if (!sudoRequests.has(sudoTarget)) closeSudoModal(); };
$("sudo-backdrop").onclick = e => { if (e.target === $("sudo-backdrop") && !sudoRequests.has(sudoTarget)) closeSudoModal(); };
$("sudo-form").onsubmit = async e => {
  e.preventDefault();
  const name = sudoTarget;
  if (!name || sudoRequests.has(name)) return;
  const pw = $("sudo-password").value;
  if (!pw) return;
  sudoRequests.add(name);
  $("sudo-confirm").disabled = true;
  $("sudo-cancel").disabled = true;
  $("sudo-status").style.color = "";
  $("sudo-status").textContent = "正在验证管理员密码…";
  try {
    const res = await api("/nodes/" + encodeURIComponent(name) + "/sudo", "PUT", { enabled: true, password: pw });
    const current = fleetNodes.find(x => x.name === name);
    if (current) current.sudo_enabled = !!res.enabled;
    closeSudoModal();
    toast("已验证并开启管理员权限");
  } catch (err) {
    $("sudo-status").style.color = "var(--red)";
    $("sudo-status").textContent = err.message || "验证失败，请重试";
    $("sudo-password").select();
  } finally {
    sudoRequests.delete(name);
    $("sudo-confirm").disabled = false;
    $("sudo-cancel").disabled = false;
    renderNodesMatrix();
  }
};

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
      await refreshCapabilities();
      window.magterm?.load(api, panel).catch(() => {});
    } catch (e) { showError(e); } finally { btn.disabled = false; }
  };
}


/* ==================== HUMAN GATE (PAUSE / STOP) ==================== */
let humanGateState = { paused: false, stopped: false };

function renderHumanGate() {
  const bar = $("human-gate-bar"), pill = $("gate-state-pill"), tbtn = $("gate-toggle-btn"), sbtn = $("gate-stop-btn");
  if (!bar || !tbtn || !sbtn) return;
  if (!me?.admin) { bar.hidden = true; return; }
  bar.hidden = false;
  if (humanGateState.stopped) {
    if (pill) { pill.hidden = false; pill.textContent = "已全部停用"; pill.classList.remove("ok"); pill.classList.add("stopped"); }
    tbtn.textContent = "重新允许 AI 操作";
    sbtn.disabled = true;
  } else if (humanGateState.paused) {
    if (pill) { pill.hidden = false; pill.textContent = "已暂停 AI 操作"; pill.classList.remove("ok", "stopped"); }
    tbtn.textContent = "恢复 AI 操作";
    sbtn.disabled = false;
  } else {
    if (pill) { pill.hidden = true; pill.classList.remove("stopped"); }
    tbtn.textContent = "暂停 AI 操作";
    sbtn.disabled = false;
  }
}

async function refreshHumanGate() {
  if (!me?.admin) return;
  const epoch=consoleEpoch,sessionToken=token;
  const value=await api("/human-gate");
  if(epoch!==consoleEpoch||sessionToken!==token||!me?.admin)return;
  humanGateState=value;renderHumanGate();
}

if ($("gate-toggle-btn")) {
  $("gate-toggle-btn").onclick = async () => {
    const op = humanGateState.stopped ? "allow" : (humanGateState.paused ? "resume" : "pause");
    try {
      humanGateState = await api("/human-gate", "POST", { op });
      renderHumanGate();
      toast(op === "pause" ? "已暂停，AI 暂时不能执行新操作" : "已恢复，AI 现在可以正常操作");
    } catch (e) { showError(e); }
  };
}

if ($("gate-stop-btn")) {
  $("gate-stop-btn").onclick = async () => {
    try {
      humanGateState = await api("/human-gate", "POST", { op: "stop" });
      renderHumanGate();
      toast("已立即停止所有正在运行的任务，并停用 AI 操作");
    } catch (e) { showError(e); }
  };
}


/* ==================== WAITING_FOR_HUMAN CARDS ==================== */
let pendingHumanAsks = [];

async function submitHumanAskAnswer(jobId, approved, reply) {
  try {
    const res = await api("/human-asks/" + encodeURIComponent(jobId) + "/answer", "POST", { approved: !!approved, reply: reply || "" });
    toast(res.won_cas ? (approved ? "已发送批复，智能体将自动续跑" : "已拒绝该请求") : "该请求已在其他设备处理");
    await refreshHumanAsks();
  } catch (e) { showError(e); }
}

function updateActivityBadge() {
  const badge = $("badge-jobs");
  if (!badge) return;
  const askCount = pendingHumanAsks.length;
  const runCount = jobs.filter(active).length;
  if (askCount > 0) {
    badge.textContent = "待办 " + askCount;
    badge.classList.add("alert");
  } else {
    badge.textContent = String(runCount);
    badge.classList.remove("alert");
  }
}

function renderHumanAsks() {
  if (typeof updateActivityBadge === "function") updateActivityBadge();
  const box = $("human-asks-banner");
  if (!box) return;
  if (!me?.admin || !pendingHumanAsks.length) {
    box.hidden = true;
    box.replaceChildren();
    return;
  }
  box.hidden = false;
  const existingByJob = new Map();
  for (const child of Array.from(box.children)) {
    const jid = child.dataset?.jobId;
    if (jid) existingByJob.set(jid, child);
  }
  const activeIDs = new Set(pendingHumanAsks.map(a => a.job_id));
  for (const [jid, el] of existingByJob) {
    if (!activeIDs.has(jid)) el.remove();
  }
  for (const a of pendingHumanAsks) {
    let card = existingByJob.get(a.job_id);
    const kindLabel = a.kind === "confirm" ? "请你确认是否继续" : (a.kind === "handoff" ? "需要你搭把手操作" : "正在等你回复");
    const actorTitle = "「" + a.actor + "」" + kindLabel + " · " + (typeof friendlyNodeName === "function" ? friendlyNodeName(a.node) : a.node);
    if (card) {
      const actorEl = card.querySelector(".ask-actor");
      if (actorEl && actorEl.textContent !== actorTitle) actorEl.textContent = actorTitle;
      const promptEl = card.querySelector(".ask-prompt");
      if (promptEl && promptEl.textContent !== a.prompt) promptEl.textContent = a.prompt;
      const controls = card.querySelector(".ask-controls");
      let link = card.querySelector(".ask-glass-link");
      if (a.takeover_url) {
        if (!link && controls) {
          link = document.createElement("a");
          link.target = "_blank";
          link.rel = "noopener noreferrer";
          link.className = "chip-btn ask-glass-link";
          link.textContent = "打开电脑画面亲自操作 ↗";
          controls.prepend(link);
        }
        if (link && link.href !== a.takeover_url) link.href = a.takeover_url;
      } else if (link) {
        link.remove();
      }
      continue;
    }

    card = node("div", undefined, "ask-card");
    card.dataset.jobId = a.job_id;
    const head = node("div", undefined, "ask-head");
    head.append(node("span", actorTitle, "ask-actor"));
    card.append(head, node("div", a.prompt, "ask-prompt"));

    const controls = node("div", undefined, "ask-controls");
    if (a.takeover_url) {
      const link = document.createElement("a");
      link.href = a.takeover_url;
      link.target = "_blank";
      link.rel = "noopener noreferrer";
      link.className = "chip-btn ask-glass-link";
      link.textContent = "打开电脑画面亲自操作 ↗";
      controls.append(link);
    }
    let inp = null;
    if (a.allow_input) {
      inp = document.createElement("input");
      inp.type = "text";
      inp.className = "ask-input";
      inp.placeholder = "在这里填验证码或回复内容…";
      inp.addEventListener("keydown", ev => {
        if (ev.key === "Enter") {
          ev.preventDefault();
          submitHumanAskAnswer(a.job_id, true, inp.value.trim());
        }
      });
      controls.append(inp);
    }
    if (Array.isArray(a.choices) && a.choices.length) {
      for (const ch of a.choices) {
        const cb = node("button", ch, "chip-btn");
        cb.type = "button";
        cb.onclick = () => submitHumanAskAnswer(a.job_id, true, ch);
        controls.append(cb);
      }
    }
    const okBtn = node("button", a.allow_input ? "同意并发送" : "同意继续", "primary");
    okBtn.type = "button";
    okBtn.onclick = () => submitHumanAskAnswer(a.job_id, true, inp ? inp.value.trim() : "");
    const denyBtn = node("button", "不同意", "chip-btn gate-stop-btn");
    denyBtn.type = "button";
    denyBtn.onclick = () => submitHumanAskAnswer(a.job_id, false, inp ? inp.value.trim() : "");
    controls.append(okBtn, denyBtn);
    card.append(controls);
    box.append(card);
  }
}

async function refreshHumanAsks() {
  if (!me?.admin) return;
  const epoch=consoleEpoch,sessionToken=token;
  const res = await api("/human-asks");
  if(epoch!==consoleEpoch||sessionToken!==token||!me?.admin)return;
  const next=res?.asks||[];
  if(!sameProjection(pendingHumanAsks,next)){pendingHumanAsks=next;renderHumanAsks();}
}


/* ==================== MOBILE REMOTE & HOST-DIRECT E2EE WEB PUSH ==================== */
let webPushConfig = { public_key: "", subscriptions: [] };
let mobileRemoteState = null;
let lastMobileStamp = null;

function formatRelativeTime(ms) {
  if (!ms) return "";
  const sec = Math.max(0, Math.floor((Date.now() - ms) / 1000));
  if (sec < 60) return "刚刚活跃";
  if (sec < 3600) return Math.floor(sec / 60) + " 分钟前活跃";
  if (sec < 86400) return Math.floor(sec / 3600) + " 小时前活跃";
  return Math.floor(sec / 86400) + " 天前活跃";
}

function renderMobileRemote() {
  const st = mobileRemoteState;
  if (!st) return;
  const sw = $("mobile-remote-switch"), pill = $("mobile-remote-pill"), msg = $("mobile-remote-msg");
  const hero = $("mobile-qr-ready"), needRelay = $("mobile-need-relay"), disHint = $("mobile-disabled-hint");
  const en = Boolean(st.enabled);
  const hasChannel = Boolean(st.base_url);
  if (sw) {
    sw.className = "lib-switch" + (en ? " on" : "");
    sw.setAttribute("aria-checked", String(en));
  }
  if (pill) {
    if (!en) { pill.textContent = "已关闭"; pill.className = "gate-pill"; }
    else if (st.online) { pill.textContent = "外网已就绪"; pill.className = "gate-pill ok"; }
    else if (hasChannel) { pill.textContent = "正在连接中转站"; pill.className = "gate-pill"; }
    else { pill.textContent = "待配置中转站"; pill.className = "gate-pill"; }
  }
  if (msg) msg.textContent = st.message || "";
  if (disHint) disHint.hidden = en;
  if (needRelay) needRelay.hidden = !en || hasChannel;
  if (hero) hero.hidden = !en || !hasChannel;

  if (en && hasChannel) {
    const qrBox = $("mobile-qr-box");
    if (qrBox && st.qr_svg) {
      qrBox.replaceChildren();
      const img = document.createElement("img");
      img.alt = "手机扫码免密登录";
      img.src = "data:image/svg+xml;utf8," + encodeURIComponent(st.qr_svg);
      qrBox.append(img);
    }
    if ($("mobile-base-url")) $("mobile-base-url").textContent = st.base_url;
    if ($("mobile-pin-code")) {
      const p = String(st.pin_code || "");
      $("mobile-pin-code").textContent = p.length === 6 ? (p.slice(0, 3) + " " + p.slice(3)) : (p || "------");
    }
  }

  const devBox = $("mobile-devices-list");
  const devs = st.devices || [];
  if (devBox) {
    devBox.replaceChildren();
    for (const d of devs) {
      const row = node("div", undefined, "cap-row");
      const who = node("div", undefined, "cap-who");
      const chNote = d.push_channel === "fcm" ? "（自有直连实时提醒已就绪；熄屏离线走 Google FCM）" : (d.push_channel === "apns" ? "（苹果 APNs 锁屏直推已就绪）" : "");
      const statusText = (d.push_subscribed ? ("● 手机通知已开启" + chNote) : "● 已扫码连接（自有直连实时提醒已就绪）") + (d.last_seen_at ? (" · " + formatRelativeTime(d.last_seen_at)) : "");
      who.append(node("strong", d.label || "手机设备"), node("div", statusText, "cap-muted"));
      const del = node("button", "解除绑定", "quiet");
      del.type = "button";
      del.onclick = async () => {
        try {
          mobileRemoteState = await api("/mobile-remote/devices/" + encodeURIComponent(d.id), "DELETE");
          renderMobileRemote();
          await refreshWebPushConfig();
          toast("已解除该手机绑定并收回访问权限");
        } catch (e) { showError(e); }
      };
      row.append(who, del);
      devBox.append(row);
    }
  }
  syncMobileBadges();
}

function syncMobileBadges() {
  const badge = $("web-push-badge"), mobBadge = $("badge-mobile"), tbtn = $("web-push-test-btn");
  const devs = mobileRemoteState?.devices || [];
  const subs = webPushConfig.subscriptions || [];
  const totalBound = Math.max(devs.length, subs.length);
  if (badge) {
    if (devs.length > 0) badge.textContent = "已绑定 " + devs.length + " 台手机/iPad";
    else if (subs.length > 0) badge.textContent = "已开启 " + subs.length + " 个通知订阅";
    else badge.textContent = "暂未绑定手机";
  }
  if (mobBadge) mobBadge.textContent = totalBound ? String(totalBound) : "";
  if (tbtn) tbtn.disabled = (devs.length === 0 && subs.length === 0);
}

async function refreshMobileRemote(forceNewPair = false) {
  if (!me?.admin) return;
  mobileRemoteState = forceNewPair ? await api("/mobile-remote/pair", "POST", {}) : await api("/mobile-remote");
  renderMobileRemote();
}

if ($("mobile-remote-switch")) {
  $("mobile-remote-switch").onclick = async () => {
    const btn = $("mobile-remote-switch");
    btn.disabled = true;
    try {
      const next = !(mobileRemoteState?.enabled);
      mobileRemoteState = await api("/mobile-remote", "PUT", { enabled: next });
      renderMobileRemote();
      toast(next ? "已开启手机远程访问并生成新配对二维码" : "已关闭手机远程访问");
    } catch (e) { showError(e); } finally { btn.disabled = false; }
  };
}
if ($("mobile-qr-refresh")) {
  $("mobile-qr-refresh").onclick = async () => {
    try {
      await refreshMobileRemote(true);
      toast("已刷新二维码与 6 位配对码");
    } catch (e) { showError(e); }
  };
}
if ($("mobile-copy-pair-url")) {
  $("mobile-copy-pair-url").onclick = () => {
    if (mobileRemoteState?.pair_url) {
      navigator.clipboard.writeText(mobileRemoteState.pair_url).then(() => toast("已复制一次性免密绑定链接（发给自己的手机点开即可登录）")).catch(() => {});
    }
  };
}
if ($("mobile-copy-base-url")) {
  $("mobile-copy-base-url").onclick = () => {
    if (mobileRemoteState?.base_url) {
      navigator.clipboard.writeText(mobileRemoteState.base_url).then(() => toast("已复制手机控制台网址")).catch(() => {});
    }
  };
}

function urlBase64ToUint8Array(b64) {
  const pad = "=".repeat((4 - (b64.length % 4)) % 4);
  const raw = atob((b64 + pad).replace(/-/g, "+").replace(/_/g, "/"));
  const out = new Uint8Array(raw.length);
  for (let i = 0; i < raw.length; i++) out[i] = raw.charCodeAt(i);
  return out;
}

function renderWebPushConfig() {
  const list = $("web-push-subs-list");
  const subs = webPushConfig.subscriptions || [];
  syncMobileBadges();
  if (!list) return;
  list.replaceChildren();
  const devLabels = new Set((mobileRemoteState?.devices || []).filter(d => d.push_subscribed).map(d => d.label));
  for (const s of subs) {
    if (devLabels.has(s.label)) continue;
    const row = node("div", undefined, "cap-row");
    const who = node("div", undefined, "cap-who");
    let host = s.endpoint;
    try { host = new URL(s.endpoint).host; } catch {}
    who.append(node("strong", s.label || s.id), node("div", "推送通道 " + host, "cap-muted"));
    const del = node("button", "移除", "quiet");
    del.type = "button";
    del.onclick = async () => {
      try {
        await api("/web-push/subscriptions/" + encodeURIComponent(s.id), "DELETE");
        toast("已移除该推送设备");
        await refreshWebPushConfig();
      } catch (e) { showError(e); }
    };
    row.append(who, del);
    list.append(row);
  }
}

async function refreshWebPushConfig() {
  if (!me?.admin) return;
  webPushConfig = await api("/web-push/config");
  renderWebPushConfig();
}

if ($("web-push-subscribe-btn")) {
  $("web-push-subscribe-btn").onclick = async () => {
    try {
      if (!("serviceWorker" in navigator) || !("PushManager" in window)) {
        throw new Error("当前浏览器不支持 Web Push（iOS 请先添加到主屏幕后从桌面图标打开）");
      }
      if (!webPushConfig.public_key) await refreshWebPushConfig();
      const perm = await Notification.requestPermission();
      if (perm !== "granted") throw new Error("通知权限未允许");
      const reg = await navigator.serviceWorker.register("/sw.js");
      await navigator.serviceWorker.ready;
      const sub = await reg.pushManager.subscribe({
        userVisibleOnly: true,
        applicationServerKey: urlBase64ToUint8Array(webPushConfig.public_key)
      });
      const j = sub.toJSON();
      const uaLabel = navigator.platform ? ("设备 · " + navigator.platform) : "浏览器订阅";
      await api("/web-push/subscribe", "POST", { label: uaLabel, endpoint: j.endpoint, keys: j.keys });
      toast("已开启本设备端到端加密锁屏通知");
      await refreshWebPushConfig();
    } catch (e) { showError(e); }
  };
}

if ($("web-push-test-btn")) {
  $("web-push-test-btn").onclick = async () => {
    try {
      const r = await api("/web-push/test", "POST");
      toast(r.delivered ? ("已向 " + r.delivered + " 台设备发出加密测试通知") : "推送未送达，请检查网络");
      await refreshWebPushConfig();
    } catch (e) { showError(e); }
  };
}

/* ==================== STORAGE & UPDATE CACHE PRUNE ==================== */
function fmtStorageBytes(bytes) {
  if (!Number.isFinite(bytes) || bytes <= 0) return "0 KB";
  if (bytes >= 1024 * 1024 * 1024) return (bytes / (1024 * 1024 * 1024)).toFixed(2) + " GB";
  if (bytes >= 1024 * 1024) return (bytes / (1024 * 1024)).toFixed(1) + " MB";
  return Math.max(1, Math.round(bytes / 1024)) + " KB";
}

const storageClassLabels = {
  "update-cache": "历史升级安装包缓存（过期可安全清理）",
  "execution-history": "命令与终端执行输出日志",
  "authoritative-database": "核心数据库（权限、拓扑与通信记录）",
  "rollback-and-configuration-backups": "宿主配置与自动回滚备份",
  "relay-artifacts": "跨网中继组件制品",
  "active-runtime": "当前运行态锁与临时句柄",
  "configuration-or-unknown": "本机密钥与连接配置"
};

async function refreshStorage() {
  if (!me?.admin) return;
  const sumEl = $("storage-summary"), listEl = $("storage-items-list"), pruneBtn = $("storage-prune-btn");
  if (!sumEl || !listEl || !pruneBtn) return;
  const rep = await api("/storage");
  const reclaim = rep.reclaimable_bytes || 0;
  sumEl.textContent = "总计 " + fmtStorageBytes(rep.total_bytes || 0) + (reclaim > 0 ? (" · 可安全释放 " + fmtStorageBytes(reclaim)) : " · 无冗余缓存");
  pruneBtn.disabled = reclaim <= 0;
  pruneBtn.textContent = reclaim > 0 ? ("一键清理旧版升级缓存（释放 " + fmtStorageBytes(reclaim) + "）") : "暂无可清理的旧版缓存";

  const grouped = new Map();
  for (const it of (rep.items || [])) {
    const prev = grouped.get(it.class) || { bytes: 0, files: 0, names: [] };
    prev.bytes += it.bytes || 0;
    prev.files += it.files || 0;
    prev.names.push(it.path);
    grouped.set(it.class, prev);
  }
  listEl.replaceChildren();
  const ordered = [...grouped.entries()].sort((a, b) => b[1].bytes - a[1].bytes);
  for (const [cls, info] of ordered) {
    if (info.bytes <= 0) continue;
    const row = node("div", undefined, "cap-row");
    const who = node("div", undefined, "cap-who");
    who.append(
      node("strong", storageClassLabels[cls] || cls),
      node("div", info.names.slice(0, 4).join(", ") + (info.names.length > 4 ? " 等" : "") + " · " + info.files + " 个文件", "cap-muted")
    );
    row.append(who, node("span", fmtStorageBytes(info.bytes), "ag-ver"));
    listEl.append(row);
  }
}

if ($("storage-refresh-btn")) {
  $("storage-refresh-btn").onclick = () => refreshStorage().then(() => toast("已重新统计本机存储占用")).catch(showError);
}
if ($("storage-prune-btn")) {
  $("storage-prune-btn").onclick = async () => {
    const btn = $("storage-prune-btn");
    btn.disabled = true;
    try {
      const rep = await api("/storage/prune-updates", "POST", { apply: true });
      toast("已清理 " + (rep.removed?.length || 0) + " 个旧版本缓存，释放 " + fmtStorageBytes(rep.removed_bytes || 0));
      await refreshStorage();
    } catch (e) { showError(e); await refreshStorage().catch(() => {}); }
  };
}

/* ==================== COLLAB WORKER BADGES & PIGGYBACK MAILBOX ==================== */
let collabBoard = { workers: [], messages: [], observed_meta: [] };
let lastCollabSeq = null;
const collabDrafts = new Map();
const collabReplyOpen = new Set();
const collabRowsOpen = new Set();
const collabDetailOpen = new Set();
let collabFocusKey = "";

function collabFocusWorker(id) {
  collabFocusKey = "w:" + id;
  renderCollabBoard();
}

// 卡内与消息内共用的输入框：草稿按 key 保存，刷新重建后内容和焦点都不丢。
function collabComposer({key, placeholder, submit, onClose, label = "发送"}) {
  const form = node("form", undefined, "collab-composer");
  const inp = document.createElement("input");
  inp.type = "text"; inp.maxLength = 8000; inp.autocomplete = "off"; inp.required = true;
  inp.placeholder = placeholder;
  inp.dataset.composerKey = key;
  inp.value = collabDrafts.get(key) || "";
  inp.oninput = () => collabDrafts.set(key, inp.value);
  const btn = node("button", label, "primary");
  btn.type = "submit";
  form.append(inp, btn);
  if (onClose) {
    const cancel = node("button", "取消", "quiet");
    cancel.type = "button";
    cancel.onclick = onClose;
    form.append(cancel);
  }
  form.onsubmit = async e => {
    e.preventDefault();
    const body = inp.value.trim();
    if (!body) return;
    if (!collabBodyValid(body)) { toast("口信内容过长（最多 4000 字）"); return; }
    btn.disabled = true;
    try {
      const r = await api("/collab/send", "POST", { ...submit, body });
      collabDrafts.delete(key);
      toast(collabSendResultNotice(r));
      onClose?.();
      await refreshCollabBoard();
    } catch (err) { showError(err); } finally { btn.disabled = false; }
  };
  if (collabFocusKey === key) {
    collabFocusKey = "";
    requestAnimationFrame(() => { inp.focus(); inp.setSelectionRange(inp.value.length, inp.value.length); });
  }
  return form;
}

function renderCollabContinuity(workers,links) {
  const panel=$("collab-continuity"), form=$("collab-continuity-form"), list=$("collab-continuity-links");
  if(!panel||!form||!list)return;
  panel.hidden=workers.length<2&&!links.length;
  const pred=$("collab-continuity-predecessor"),succ=$("collab-continuity-successor");
  const choices=workers.map(w=>[w.id,w.display_title||w.id]);
  for(const [el,placeholder] of [[pred,"选择旧会话"],[succ,"选择新会话"]]){
    if(document.activeElement===el)continue;
    const previous=el.value;
    el.replaceChildren(new Option(placeholder,""));
    for(const [id,label] of choices)el.append(new Option(label===id?id:label+" · "+id,id));
    if(choices.some(([id])=>id===previous))el.value=previous;
  }
  form.hidden=workers.length<2;
  list.replaceChildren();
  for(const l of links){
    const row=node("div",undefined,"collab-msg-row");
    row.append(node("span",l.predecessor+" → "+l.successor+" · 已接续"));
    const remove=node("button","解除","quiet");remove.type="button";
    remove.onclick=async()=>{try{await api("/collab/continuity/"+encodeURIComponent(l.successor),"DELETE");await refreshCollabBoard();}catch(e){showError(e);}};
    row.append(remove);list.append(row);
  }
  form.onsubmit=async e=>{
    e.preventDefault();
    if(!pred.value||!succ.value||pred.value===succ.value){toast("请选择两个不同的会话");return;}
    const predecessor=pred.value,successor=succ.value;
    const prior=links.find(l=>l.successor===successor);
    if(prior&&prior.predecessor!==predecessor&&!confirm("更换 "+successor+" 的前任为 "+predecessor+"？"))return;
    const button=form.querySelector("button[type=submit]");button.disabled=true;
    try{await api("/collab/continuity/"+encodeURIComponent(successor),"PUT",{predecessor});toast("已记录工作接续");await refreshCollabBoard();}catch(e){showError(e);}finally{button.disabled=false;}
  };
}

const collabAgo = at => {
  if (!Number.isFinite(at) || at <= 0) return "";
  const sec = Math.max(0, Math.floor((Date.now() - at) / 1000));
  if (sec < 10) return "刚刚";
  if (sec < 60) return sec + "秒前";
  if (sec < 3600) return Math.floor(sec / 60) + "分钟前";
  if (sec < 86400) return Math.floor(sec / 3600) + "小时前";
  return Math.floor(sec / 86400) + "天前";
};
const collabClock = at => at > 0 ? new Date(at).toLocaleString("zh-CN", { hour12: false }) : "";
const collabLifecycleText = w => ({ onboarding: "待入职", working: "工作中", done: "已完工", disconnected: "已断开" })[w.lifecycle] || "待命";
const collabReceptionText = w => w.active_waiter ? "监听接收" : (w.reception_state === "inflight_opportunity" || w.inflight > 0) ? "随工具结果投递" : "信箱暂存";
const collabConnText = w => ({ online: "连接在线", offline: "连接离线" })[w.connection_state] || "连接未知";
const collabWakeLabel = w => w.wake_pending ? (({ verifying: "核验中", dispatching: "唤醒中", wake_dispatched: "等待确认", uncertain: "结果不确定", manual_notified: "待人工唤醒" })[w.wake_state] || "待唤醒") : "暂无请求";
const collabShortDir = cwd => String(cwd || "").split("/").filter(Boolean).pop() || String(cwd || "");

// 工牌的完整信息：身份、执行、信箱、命令与目录分区，悬浮或点击时显示。
function collabPopSections(w) {
  const sec = (title, rows) => {
    const rs = rows.filter(r => r[1] !== "" && r[1] != null && r[1] !== false);
    if (!rs.length) return null;
    const s = node("div", undefined, "collab-detail-sec");
    s.append(node("div", title, "collab-detail-h"));
    for (const [k, v] of rs) {
      const r = node("div", undefined, "collab-detail-row");
      r.append(node("span", k, "collab-detail-k"), node("span", String(v), "collab-detail-v"));
      s.append(r);
    }
    return s;
  };
  const kind = ({ native: "原生会话", handle: "会话票据", connection: "连接级" })[w.identity_kind] || w.identity_kind || "";
  const claims = Array.isArray(w.claims) ? w.claims.join("\n") : "";
  return [
    sec("会话身份", [["客户端", w.actor], ["会话 ID", w.id], ["身份级别", kind ? kind + (w.identity_kind === "handle" ? (w.handle_confirmed ? "（已确认）" : "（未确认）") : "") : ""], ["用户备注", w.owner_alias], ["登记角色", w.role], ["宿主", w.host_kind ? w.host_kind + (w.locator_verified ? " · 已绑定" : " · 尚未绑定") : "尚未绑定"]]),
    sec("执行状态", [["生命周期", collabLifecycleText(w)], ["命令执行", w.executing ? "正在执行" : "未在执行"], ["MCP 连接", collabConnText(w)], ["监听通道", w.active_waiter ? "已开启" : "未开启"], ["最近调用", collabAgo(w.last_seen_at)], ["最近工具", w.last_tool], ["进行中的工具调用", w.inflight > 0 ? w.inflight : ""], ["当前任务编号", w.active_job], ["活动详情", w.activity_detail], ["入职提醒", w.lifecycle === "onboarding" && w.onboard_reminds ? w.onboard_reminds + " 次" : ""]]),
    sec("信箱", [["待领取", w.queued_count || 0], ["待确认", w.pending_ack_count || 0], ["接收方式", collabReceptionText(w)], ["宿主激活", collabWakeLabel(w)]]),
    sec("命令与目录", [["最近记录的命令", w.last_command ? "$ " + w.last_command : ""], ["工作目录", w.cwd], ["关注文件", claims]]),
    sec("完工", [["完工总结", w.done_summary], ["完工时间", collabClock(w.done_at)]]),
    sec("其他", [["创建时间", collabClock(w.created_at)], ["调用序号", w.call_seq]]),
  ].filter(Boolean);
}

const collabSeenMsgs = new Set();
let collabSeenReady = false;
let collabReceiptsOpen = false;

// 未决事项只在真实存在时出现（电平触发），解决后立即消失，不留空占位。
function collabOutstandingItems(workers, messages) {
  const items = [];
  for (const w of workers) {
    const name = w.display_title || w.id;
    if (w.wake_pending && w.wake_state === "uncertain") items.push({tone: "error", text: name + " 的唤醒结果不确定，请勿重复启动", worker: w});
    else if (w.wake_pending && w.wake_state === "manual_notified") items.push({tone: "attention", text: name + " 等你手动唤醒", worker: w});
    if (w.queued_count) items.push({tone: "attention", text: name + " 有 " + w.queued_count + " 条消息待领取", worker: w});
    if (w.pending_ack_count) items.push({tone: "attention", text: name + " 有 " + w.pending_ack_count + " 条消息待确认", worker: w});
  }
  const ownerPending = messages.filter(m => m.state === "delivered" && m.to_actor === "owner").length;
  if (ownerPending) items.push({tone: "attention", text: ownerPending + " 条消息等你确认", owner: true});
  return items;
}

function renderCollabOutstanding(workers, messages) {
  const box = $("collab-outstanding");
  if (!box) return;
  const items = collabOutstandingItems(workers, messages);
  box.replaceChildren();
  box.hidden = items.length === 0;
  for (const it of items.slice(0, 5)) {
    const row = node("div", undefined, "collab-out-row");
    row.dataset.tone = it.tone;
    row.append(node("span", undefined, "collab-out-dot"), node("span", it.text, "collab-out-text"));
    const btn = node("button", it.owner ? "去确认" : "捎句话", "chip-btn");
    btn.type = "button";
    btn.onclick = () => {
      if (it.owner) {
        const card = $("owner-inbox-card");
        if (card) { card.open = true; card.scrollIntoView({behavior: "smooth", block: "center"}); }
        return;
      }
      collabFocusWorker(it.worker.id);
    };
    row.append(btn);
    box.append(row);
  }
  if (items.length > 5) box.append(node("div", "还有 " + (items.length - 5) + " 项待处理", "collab-out-more"));
}

function renderCollabBoard() {
  const card = $("collab-board-card"), wBox = $("collab-workers-list"), mBox = $("collab-messages-list"), sum = $("collab-board-summary"), pruneBtn = $("collab-prune-btn");
  if (!card || !wBox || !mBox) return;
  const onActivityPage = currentPanel === "collab";
  if (!me?.admin || !onActivityPage) { card.hidden = true; return; }
  const focused = document.activeElement;
  if (focused && focused.dataset && focused.dataset.composerKey) collabFocusKey = focused.dataset.composerKey;
  const workers = collabBoard.workers || [];
  const messages = collabBoard.messages || [];
  renderCollabContinuity(workers,collabBoard.continuity_links||[]);
  const budgetBox=$("collab-budgets-list");
  if(budgetBox){
    const budgets=collabBoard.budgets||[];
    budgetBox.replaceChildren();budgetBox.hidden=!budgets.length;
    for(const b of budgets){
      const line=node("div",undefined,"collab-msg-row");
      const label=b.rounds===0?"已关闭":b.expires_at<=Date.now()?"已到期":b.messages_used>=b.rounds*2?"已用完":"有效";
      line.append(node("span",b.a+" ↔ "+b.b+" · 消息 "+b.messages_used+"/"+(b.rounds*2)+" · 唤醒 "+b.wakes_used+"/"+b.rounds+" · "+label));
      const renew=node("button","续签","quiet");renew.type="button";renew.disabled=!b.rounds;
      renew.onclick=async()=>{try{await api("/collab/budget/renew","POST",{a:b.a,b:b.b,generation:b.generation});await refreshCollabBoard();}catch(e){showError(e);}};
      line.append(renew);budgetBox.append(line);
    }
  }
  const budgetBtn=$("collab-budget-btn");
  if(budgetBtn)budgetBtn.onclick=async()=>{
    const ids=workers.map(w=>w.id);
    if(ids.length<2){toast("需要两个已确认身份的会话");return;}
    const a=prompt("第一个工牌",ids[0]);if(a===null)return;
    const b=prompt("第二个工牌",ids.find(x=>x!==a)||"");if(b===null)return;
    const n=prompt("允许协作轮数（每轮两条消息，最多一次主动续接；0 关闭，默认8小时）","30");if(n===null)return;
    const rounds=Number(n);
    if(!Number.isInteger(rounds)||rounds<0||rounds>100){toast("请输入0–100整数");return;}
    try{await api("/collab/budget","PUT",{a:a.trim(),b:b.trim(),rounds,ttl_s:28800});await refreshCollabBoard();}catch(e){showError(e);}
  };

  const activeClients = (clientsCache || []).filter(c => !c.revoked);
  const emptyHint = $("collab-empty");
  const nothing = !workers.length && !messages.length && !activeClients.length;
  if (emptyHint) emptyHint.hidden = !nothing;
  if (nothing) { card.hidden = true; return; }
  card.hidden = false;
  renderCollabOutstanding(workers, messages);
  const prunableCount = workers.filter(w => !w.wake_pending && !w.queued_count && !w.pending_ack_count && !w.inflight && (w.state === "offline" || w.state === "idle")).length;
  if (sum) {
    if (workers.length) {
      sum.textContent = collabSummary(workers);
    } else {
      sum.textContent = "暂未检测到会话工牌 · 可提前留口信";
    }
  }
  if (pruneBtn) {
    pruneBtn.hidden = prunableCount === 0;
    pruneBtn.textContent = "清理闲置/离线工牌 (" + prunableCount + ")";
  }

  const buildWorkerChip = w => {
    const client = w.actor_label || w.actor || "AI";
    const name = client + (w.slot ? " #" + w.slot : "");
    const offline = w.state === "offline" || w.lifecycle === "disconnected";
    const chip = node("div", undefined, "collab-worker-chip" + (offline ? " offline" : ""));

    const aliasAction = async () => {
      const next = prompt("给会话工牌「" + w.id + "」起个好认的备注名（留空恢复默认）：", w.owner_alias || w.role || "");
      if (next === null) return;
      try {
        await api("/collab/workers/" + encodeURIComponent(w.id), "PATCH", { owner_alias: next.trim() });
        await refreshCollabBoard();
      } catch (e) { showError(e); }
    };
    const bindAction = async () => {
      const kindInput=prompt("宿主类型：chatgpt-web / gemini-macos / codex-cli / claude-cli / gemini-cli",w.host_kind||"chatgpt-web");if(kindInput===null)return;
      const value=prompt("确认此工牌的真实会话定位符（对话 URL、AX 标识或 CLI 会话 UUID）",w.host_locator||"");
      if(value===null||!value.trim())return;
      const locator=value.trim(), kind=kindInput.trim();
      try {await api("/collab/workers/"+encodeURIComponent(w.id)+"/locator","PUT",{host_kind:kind,host_locator:locator});await refreshCollabBoard();}catch(e){showError(e);}
    };

    const popBody = () => {
      const box = node("div", undefined, "collab-detail-body");
      box.append(...collabPopSections(w));
      const acts = node("div", undefined, "collab-detail-acts");
      const aliasBtn = node("button", w.owner_alias ? "改备注" : "备注", "chip-btn");
      aliasBtn.type = "button";
      aliasBtn.onclick = () => aliasAction();
      const bindBtn = node("button", w.locator_verified ? "重新定位" : "绑定会话", "chip-btn");
      bindBtn.type = "button";
      bindBtn.onclick = () => bindAction();
      acts.append(aliasBtn, bindBtn);
      if (w.locator_verified && w.host_kind === "chatgpt-web" && /^https:\/\/chatgpt\.com\/c\/[0-9a-f-]{36}$/i.test(w.host_locator || "")) {
        const openBtn = node("button", "打开对话", "chip-btn");
        openBtn.type = "button";
        openBtn.onclick = () => window.open(w.host_locator, "_blank", "noopener,noreferrer");
        acts.append(openBtn);
      }
      box.append(acts);
      return box;
    };

    const head = node("div", undefined, "collab-w-head");
    const idwrap = node("div", undefined, "collab-w-id");
    const avatar = node("span", Array.from(client.trim())[0] || "?", "collab-avatar");
    const connectionDot = node("span", undefined, "collab-connection-dot");
    connectionDot.dataset.connection = w.connection_state || "unknown";
    avatar.append(connectionDot);
    const who = node("div", undefined, "collab-w-who");
    const nameRow = node("div", undefined, "collab-w-namerow");
    nameRow.append(node("span", name, "collab-w-name"));
    if (w.owner_alias) nameRow.append(node("span", w.owner_alias, "collab-alias"));
    who.append(nameRow, node("div", friendlyNodeName(w.node || "local") + (w.cwd ? " · " + collabShortDir(w.cwd) : ""), "collab-w-sub"));
    idwrap.append(avatar, who);
    const disBtn = node("button", "×", "collab-dismiss-btn");
    disBtn.type = "button";
    disBtn.title = "移除此工牌（会话已结束或上下文已满不再使用时点此清理）";
    disBtn.onclick = async () => {
      if (w.state === "running" && !confirm("工位「" + w.id + "」当前正在执行命令，确定移除它的工牌吗？")) return;
      try {
        await api("/collab/workers/" + encodeURIComponent(w.id), "DELETE");
        toast("已移除工牌：" + w.id);
        await refreshCollabBoard();
      } catch (e) { showError(e); }
    };
    head.append(idwrap, disBtn);
    chip.append(head);

    const task = w.lifecycle === "done" && w.done_summary ? w.done_summary : (w.summary || "");
    if (task) chip.append(node("div", task, "collab-w-task"));

    const statusBadge = node("span", undefined, "collab-w-status");
    bindCollabBadge(statusBadge, w);
    chip.dataset.tone = statusBadge.dataset.statusTone || "neutral";
    const state = node("div", undefined, "collab-w-state");
    state.append(statusBadge, node("span", collabConnText(w) + " · " + collabReceptionText(w), "collab-w-comm"));
    chip.append(state);

    // 折叠行：一行一项，左灰标签、中间截断内容、右侧箭头，点开才看完整内容。
    const items = [];
    if (w.lifecycle !== "done" && w.last_command) items.push(["cmd", "最近命令", w.last_command, w.last_command, true]);
    if (w.cwd) items.push(["cwd", "目录", w.cwd, w.cwd, true]);
    if (Array.isArray(w.claims) && w.claims.length) items.push(["claims", "关注文件", w.claims.join("，"), w.claims.join("\n"), true]);
    if (items.length) {
      const rows = node("div", undefined, "collab-rows");
      for (const [key, label, brief, full, mono] of items) {
        const rk = w.id + ":" + key;
        const row = document.createElement("details");
        row.className = "collab-row";
        row.open = collabRowsOpen.has(rk);
        row.ontoggle = () => { if (row.open) collabRowsOpen.add(rk); else collabRowsOpen.delete(rk); };
        const sm = document.createElement("summary");
        sm.append(node("span", label, "collab-row-k"), node("span", brief, "collab-row-v" + (mono ? " mono" : "")), node("span", "›", "collab-row-chev"));
        row.append(sm, node("div", full, "collab-row-full" + (mono ? " mono" : "")));
        rows.append(row);
      }
      chip.append(rows);
    }

    const detailBtn = node("button", collabDetailOpen.has(w.id) ? "收起详情" : "详情", "quiet");
    detailBtn.type = "button";
    detailBtn.onclick = () => {
      if (collabDetailOpen.has(w.id)) collabDetailOpen.delete(w.id); else collabDetailOpen.add(w.id);
      renderCollabBoard();
    };
    if (collabDetailOpen.has(w.id)) chip.append(popBody());
    const foot = node("div", undefined, "collab-w-foot");
    foot.append(collabComposer({
      key: "w:" + w.id,
      label: "捎句话",
      placeholder: "对 " + name + " 说一句话…",
      submit: { to: w.id, kind: "steer" },
    }), detailBtn);
    chip.append(foot);
    return chip;
  };

  wBox.replaceChildren();
  const {primary: primaryWorkers, archived: archivedWorkers} = collabPartitionWorkers(workers);
  for (const w of primaryWorkers) wBox.append(buildWorkerChip(w));
  if (archivedWorkers.length) {
    const fold = document.createElement("details");
    fold.className = "collab-archive-fold";
    const foldSum = document.createElement("summary");
    foldSum.className = "collab-w-meta";
    foldSum.style.cursor = "pointer";
    foldSum.textContent = "已归档与完工会话 (" + archivedWorkers.length + ")";
    fold.append(foldSum);
    for (const w of archivedWorkers) fold.append(buildWorkerChip(w));
    wBox.append(fold);
  }

  const recent = messages.slice(0, 12);
  mBox.hidden = recent.length === 0;
  mBox.replaceChildren();
  const buildMsgRow = m => {
    const row = node("div", undefined, "collab-msg-row" + (collabSeenReady && !collabSeenMsgs.has(m.id) ? " collab-enter" : ""));
    collabSeenMsgs.add(m.id);
    const head = node("div", undefined, "collab-msg-head");
    const route = node("div", undefined, "collab-msg-route");
    const fromStr = m.from_kind === "owner" ? (m.from_actor?.startsWith("mobile:") ? "手机端" : "主人") : ((m.from_worker || m.from_actor) + (m.from_role ? (" (" + m.from_role + ")") : ""));
    const toStr = m.to_actor === "owner" ? "主人" : (m.to_worker || (m.to_actor === "*" ? (m.to_cwd ? ("目录广播 " + m.to_cwd) : "全部在岗 AI") : m.to_actor));
    route.append(node("span",fromStr,fromStr==="主人"?"collab-owner-badge":undefined),node("span","→"),node("span",toStr,toStr==="主人"?"collab-owner-badge":undefined));
    if (m.created_at) {
      route.append(node("span", new Date(m.created_at).toLocaleTimeString("zh-CN", { hour12: false }), "collab-msg-time"));
    }
    route.append(node("span", m.id, "collab-msg-time"));
    if (m.reply_to_id) {
      route.append(node("span", "↩ 回复 " + m.reply_to_id, "collab-msg-ref"));
    }

    const right = node("div", undefined, "collab-msg-right");
    if (m.from_kind === "peer") {
      const rBtn = node("button", "回复", "chip-btn");
      rBtn.type = "button";
      rBtn.onclick = () => {
        if (collabReplyOpen.has(m.id)) collabReplyOpen.delete(m.id);
        else { collabReplyOpen.add(m.id); collabFocusKey = "m:" + m.id; }
        renderCollabBoard();
      };
      right.append(rBtn);
    }
    if (m.state === "queued") {
      const wdBtn = node("button", "撤回", "quiet");
      wdBtn.type = "button";
      wdBtn.title = "在接收方领取前撤回此条待收口信";
      wdBtn.onclick = async () => {
        try {
          await api("/collab/withdraw", "POST", { message_id: m.id });
          toast("已撤回消息 " + m.id);
          await refreshCollabBoard();
        } catch (e) { showError(e); }
      };
      right.append(wdBtn);
    }
    if(m.to_worker && (m.state==="queued" || m.state==="inflight" || m.state==="delivered"&&m.ack_required)){
      const wakeBtn=node("button","请求激活","chip-btn");wakeBtn.type="button";
      wakeBtn.onclick=async()=>{try{const r=await api("/collab/wake","POST",{worker:m.to_worker,message_id:m.id});toast(({manual_notified:"已登记待人工激活",wake_dispatched:"已发起续接，等待确认",uncertain:"续接结果不确定，请勿重复启动",budget_exhausted:"协作额度已耗尽，请续签",woke_waiter:"已通知等待通道",confirmed:"已确认"})[r.wake?.state]||"消息仍在接收流程中");await refreshCollabBoard();}catch(e){showError(e);}};
      right.append(wakeBtn);
      const copyWake=node("button","复制续接语","quiet");copyWake.type="button";
      copyWake.onclick=()=>navigator.clipboard.writeText("请调用 collab/inbox 查收 "+m.id).then(()=>toast("已复制续接语")).catch(showError);
      right.append(copyWake);
    }
    const stMeta = collabMsgStateInfo(m);
    const pill = node("span", stMeta.text, "tag collab-mail-state");
    pill.dataset.statusTone = stMeta.tone;
    pill.title = stMeta.tip;
    right.append(pill);
    head.append(route, right);

    const body = node("div", m.body, "collab-msg-body");
    row.append(head, body);
    if (collabReplyOpen.has(m.id)) {
      row.append(collabComposer({
        key: "m:" + m.id,
        placeholder: "回复 " + (m.from_worker || m.from_actor) + "（回车发送）…",
        submit: { reply_to: m.id, kind: "reply" },
        onClose: () => { collabReplyOpen.delete(m.id); renderCollabBoard(); },
      }));
    }
    return row;
  };
  // 已确认、已回复、已撤回、无需回执的消息收进折叠的回执区；待处理的留在外面。
  const settledStates = new Set(["replied", "acknowledged", "withdrawn"]);
  const isSettled = m => settledStates.has(m.state) || (m.state === "delivered" && !m.ack_required && m.to_actor !== "owner");
  const openMsgs = recent.filter(m => !isSettled(m)), settledMsgs = recent.filter(isSettled);
  for (const m of openMsgs) mBox.append(buildMsgRow(m));
  if (settledMsgs.length) {
    const fold = document.createElement("details");
    fold.className = "collab-archive-fold collab-receipts";
    fold.open = collabReceiptsOpen;
    fold.ontoggle = () => { collabReceiptsOpen = fold.open; };
    const sum = document.createElement("summary");
    sum.className = "collab-w-meta";
    sum.textContent = "已处理的回执 (" + settledMsgs.length + ")";
    fold.append(sum);
    for (const m of settledMsgs) fold.append(buildMsgRow(m));
    mBox.append(fold);
  }
  collabSeenReady = true;
}

if ($("collab-prune-btn")) {
  $("collab-prune-btn").onclick = async () => {
    const btn = $("collab-prune-btn");
    btn.disabled = true;
    try {
      const r = await api("/collab/workers/prune", "POST", { include_idle: true });
      toast(r.removed ? ("已清理 " + r.removed + " 个离线/闲置工牌") : "当前没有需要清理的闲置工牌");
      await refreshCollabBoard();
    } catch (e) { showError(e); } finally { btn.disabled = false; }
  };
}

async function refreshCollabBoard() {
  if (!me?.admin) return;
  const sessionToken = token, session = api.stamp();
  const snap = await api("/collab/board?include_idle=1&limit=16");
  if (token !== sessionToken || api.stamp() !== session || !me?.admin) return;
  collabBoard = snap || { workers: [], messages: [], observed_meta: [] };
  const collabBadge = $("badge-collab");
  if (collabBadge) collabBadge.textContent = String(collabPartitionWorkers(collabBoard.workers || []).primary.length);
  renderCollabBoard();
  ownerInboxPanel.setCounts(snap?.owner_inbox_counts);
  ownerInboxPanel.refreshIfOpen();
}

const collabMentions = [];
const collabMentionState = { items: [], index: 0, open: false };

function collabWorkerLabel(w) {
  return (w.actor_label || w.actor || "AI") + (w.slot ? " #" + w.slot : "");
}

function renderCollabMentionChips() {
  const box = $("collab-to-chips");
  if (!box) return;
  box.replaceChildren();
  for (const id of collabMentions) {
    const w = (collabBoard.workers || []).find(x => x.id === id);
    const chip = node("span", undefined, "collab-mention-chip");
    chip.append(node("span", w ? collabWorkerLabel(w) : id));
    const x = node("button", "×", "quiet");
    x.type = "button";
    x.title = "取消 @";
    x.onclick = () => {
      collabMentions.splice(collabMentions.indexOf(id), 1);
      renderCollabMentionChips();
      $("collab-send-body")?.focus();
    };
    chip.append(x);
    box.append(chip);
  }
  const inp = $("collab-send-body");
  if (inp) inp.placeholder = collabMentions.length ? "写给这 " + collabMentions.length + " 个会话的话（回车发送）…" : "输入 @ 选择会话；不选就发给所有在岗 AI（回车发送）…";
}

function collabMentionQuery(inp) {
  const upto = inp.value.slice(0, inp.selectionStart ?? inp.value.length);
  const m = /(^|\s)@([^\s@]*)$/.exec(upto);
  return m ? { query: m[2], start: upto.length - m[2].length - 1 } : null;
}

function closeCollabMention() {
  collabMentionState.open = false;
  const list = $("collab-mention");
  if (list) { list.hidden = true; list.replaceChildren(); }
}

function renderCollabMention() {
  const inp = $("collab-send-body"), list = $("collab-mention");
  if (!inp || !list) return;
  const q = collabMentionQuery(inp);
  if (!q) { closeCollabMention(); return; }
  const needle = q.query.toLowerCase();
  const items = (collabBoard.workers || []).filter(w =>
    /^.+#[1-9]\d*$/.test(w.id) && !collabMentions.includes(w.id) &&
    (!needle || [w.id, w.actor_label, w.actor, w.owner_alias, w.summary, w.cwd].some(v => String(v || "").toLowerCase().includes(needle)))
  ).slice(0, 8);
  collabMentionState.items = items;
  collabMentionState.index = Math.min(collabMentionState.index, Math.max(items.length - 1, 0));
  collabMentionState.open = true;
  list.replaceChildren();
  list.hidden = false;
  if (!items.length) { list.append(node("div", "没有匹配的在岗会话", "collab-mention-empty")); return; }
  items.forEach((w, i) => {
    const row = node("div", undefined, "collab-mention-item" + (i === collabMentionState.index ? " active" : ""));
    row.append(
      node("span", collabWorkerLabel(w) + (w.owner_alias ? " · " + w.owner_alias : "")),
      node("small", friendlyNodeName(w.node || "local") + (w.cwd ? " · " + collabShortDir(w.cwd) : "") + (w.state === "offline" ? " · 离线" : ""))
    );
    row.onmousedown = e => { e.preventDefault(); pickCollabMention(w.id); };
    list.append(row);
  });
}

function pickCollabMention(id) {
  const inp = $("collab-send-body");
  const q = collabMentionQuery(inp);
  if (q) {
    const caret = inp.selectionStart;
    inp.value = inp.value.slice(0, q.start) + inp.value.slice(caret);
    inp.setSelectionRange(q.start, q.start);
  }
  if (!collabMentions.includes(id)) collabMentions.push(id);
  collabMentionState.index = 0;
  renderCollabMentionChips();
  closeCollabMention();
  inp.focus();
}

const collabBodyInput = $("collab-send-body");
if (collabBodyInput) {
  collabBodyInput.addEventListener("input", () => { collabMentionState.index = 0; renderCollabMention(); });
  collabBodyInput.addEventListener("click", renderCollabMention);
  collabBodyInput.addEventListener("blur", closeCollabMention);
  collabBodyInput.addEventListener("keydown", e => {
    if (e.isComposing) return;
    const st = collabMentionState;
    if (st.open && st.items.length) {
      if (e.key === "ArrowDown" || e.key === "ArrowUp") {
        e.preventDefault();
        const n = st.items.length;
        st.index = (st.index + (e.key === "ArrowDown" ? 1 : -1) + n) % n;
        renderCollabMention();
        return;
      }
      if (e.key === "Enter" || e.key === "Tab") { e.preventDefault(); pickCollabMention(st.items[st.index].id); return; }
    }
    if (e.key === "Escape" && st.open) { e.preventDefault(); closeCollabMention(); return; }
    if (e.key === "Backspace" && !collabBodyInput.value && collabMentions.length) { collabMentions.pop(); renderCollabMentionChips(); }
  });
}
renderCollabMentionChips();

if ($("collab-send-form")) {
  $("collab-send-form").onsubmit = async e => {
    e.preventDefault();
    const inp = $("collab-send-body"), btn = $("collab-send-submit");
    const body = inp.value.trim();
    if (!body) return;
    if (!collabBodyValid(body)) { toast("口信内容过长（最多 4000 字）"); return; }
    const live = new Set((collabBoard.workers || []).map(w => w.id));
    if (collabMentions.some(id => !live.has(id))) { toast("所 @ 的会话已不在岗，请重新选择"); return; }
    const payload = collabMentions.length === 0 ? { to: "*" } : collabMentions.length === 1 ? { to: collabMentions[0] } : { to_workers: [...collabMentions] };
    btn.disabled = true;
    try {
      const r = await api("/collab/send", "POST", { ...payload, kind: "steer", body });
      inp.value = "";
      collabMentions.length = 0;
      renderCollabMentionChips();
      closeCollabMention();
      toast(collabSendResultNotice(r));
      await refreshCollabBoard();
    } catch (err) { showError(err); } finally { btn.disabled = false; }
  };
}

const ownerInboxPanel=createOwnerInboxPanel({root:$("owner-inbox-panel"),count:$("owner-inbox-count"),request:(...args)=>api(...args),notify:toast,onChanged:()=>refreshCollabBoard()});
const memoPanel=createMemoPanel({root:$("memo-panel"),request:(...args)=>api(...args),notify:toast});

const previousSession=savedToken();
if(previousSession)loginWith(previousSession,true);
