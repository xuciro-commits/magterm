import {createCollabBoard} from "./modules/collab-board.js";
import {createJobCalls} from "./modules/job-calls.js";
import {createHumanGate} from "./modules/human-gate.js";
import {createUpgrade} from "./modules/upgrade.js";
import {createMobileRemote} from "./modules/mobile-remote.js";
import {createStorage} from "./modules/storage.js";
import {createConnections} from "./modules/connections.js";
import {createMemoPanel} from "./modules/memo-panel.js";
import {refreshCollabBadges} from "./modules/collab-state.js";
import {isLocal,agentPresets} from "./modules/agents.js";
import {skillDisplayInfo} from "./modules/library.js";
import {createAPI} from "./modules/api.js";
import {node,brandIcon,active,stateLabel,formatDuration} from "./modules/dom.js";
import {fmtSampleAge,shortCPUName,shortOSName,fmtCompactSize,fmtCompactDisk,fmtNetRate,makeInlineStat,makeInlineMetric} from "./modules/device-metrics.js";
import {sameProjection,createPaintGate,deviceProjection,createViewEpoch} from "./modules/projection.js";
import {eventFrames} from "./modules/events.js";

// Native full-size content window: leave room for the real macOS window controls.
if (navigator.userAgent.includes("MagtermDesktop/1")) document.documentElement.classList.add("native-desktop");
"use strict";
const $ = id => document.getElementById(id);

let token = "", me = null, activeNode = "local";
let workspaces = [], jobs = [], fleetNodes = [], sshHosts = [], desktopInfo = null;
let consoleStreamReady = false, consoleEpoch = 0, consoleSections = {};
let selected = "", offset = 0, logFlight = null, logDrained = false, autoScroll = true, sseAbort = null;
let jobFilterState = "all", activeStreamFilter = "all", lastMetaFetch = 0, nodeFormMode = "reliable_ssh";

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
  collab.render();
  if (name === "gateway") { refreshRelaySettings().catch(showError); mobileRemote.refreshWebPushConfig().catch(() => {}); mobileRemote.refreshMobileRemote().catch(() => {}); }
  syncNavigation();
  clearError();
  if (name === "workspaces" || name === "gateway") {
    if(name==="workspaces"&&!showDirs)renderNodesMatrix();
    refreshFleet(true).catch(() => {});
    if (name === "workspaces" && !showDirs) refreshNodeTelemetry(deviceSelection);
  }
  if (name === "clients") {
    connectionsCtl.renderGrantNodeCheckboxes($("new-grant-nodes"), ["local"]);
    if (me?.admin) connectionsCtl.renderClients(connectionsCtl.clients());
  }
  if ((name === "jobs" || name === "routing" || name === "collab") && me?.admin) collab.refresh().catch(() => {});
  if (name === "desktop") refreshDesktop().catch(() => {});
  if (name === "capabilities") {
    refreshCapabilities().catch(showError);
    if (currentView === "system") storageView.refreshStorage().catch(() => {});
  }
  window.magterm?.navigate(name);
  if(name==="jobs"&&prevPanel!=="jobs")resumeJobStream();
}

for (const el of document.querySelectorAll(".nav[data-panel]")) {
  el.onclick = () => panel(el.dataset.panel, el.dataset.view || "");
}
$("daemon-pill").onclick = () => me?.admin ? panel("capabilities", "system") : panel("jobs");
$("goto-desktop-strip").onclick = () => panel("desktop");
if ($("system-check-update-btn")) $("system-check-update-btn").onclick = () => upgradeCtl.checkForUpdates(true).catch(showError);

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
  jobs=[];workspaces=[];renderWorkspaces();renderJobs();humanGate.updateActivityBadge();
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
  memoPanel.reset();
  api.reset();paints.clear();clearInterval(inviteWatchTimer);inviteWatchTimer=0;clearInterval(shortJoinCountdownTimer);shortJoinCountdownTimer=0;pendingInvite=null;
  upgradeCtl.reset();
  window.magterm?.reset();
  connectionsCtl.stopConnectionEvents(); consoleSections = {}; consoleEpoch++; workspaces=[]; jobs=[]; connectionsCtl.reset();
  rememberToken("");
  fleetNodes=[];routedDevices=[];relayGroups={};topologyErrors={};sshHosts=[];nodeTelemetry={};nodeTelemetryLoading.clear();
  configuredRelay="";embeddedRelay=null;relayStatus=null;deviceSelection="local";lastMetaFetch=0;
  capData=null;skillData=[];sharedMCP=[];capEpoch++;oauthDrafts.clear();mcpProbes.clear();
  collab.reset();
  for(const id of ["job-list","workspace-cards","agents-wired","agents-unwired","device-tree","node-cards","gateway-cards","routed-device-detail","output","rpc-result"])$(id)?.replaceChildren();
  humanGate.reset();$("term-stdin-input").value="";

  connectionsCtl.closeEditClient();
  connectionsCtl.closeRotate();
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
      storageView.refreshStorage().catch(() => {});
      connectionsCtl.startConnectionEvents();
      upgradeCtl.checkForUpdates(false).catch(() => {});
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
    if (me?.admin) { collab.refresh().catch(() => {}); refreshCapabilities().catch(() => {}); refreshDesktop().catch(() => {}); mobileRemote.refreshWebPushConfig().catch(() => {}); mobileRemote.refreshMobileRemote().catch(() => {}); }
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
      sudoBtn.disabled = humanGate.sudoBusy(n.name);
      sudoBtn.onclick = () => humanGate.toggleNodeSudo(n);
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
    mobileRemote.refreshMobileRemote().catch(() => {});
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
    await mobileRemote.refreshMobileRemote().catch(() => {});
    toast(addr ? "公网中继验证通过并已保存" : "已清空中继配置");
  } catch (err) { showError(err); }
};
$("relay-setting-clear").onclick = async () => {
  try {
    await api("/relay-settings", "PUT", { address: "" });
    $("relay-setting-url").value = "";
    await refreshFleet(false);
    await mobileRemote.refreshMobileRemote().catch(() => {});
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
    if(me.admin)connectionsCtl.renderClients(connectionsCtl.clients(),false);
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
  jobCalls.show(j);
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
  jobCalls.clear();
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
 jobCalls.show(j);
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

/* ==================== 连接与客户端（实现见 modules/connections.js） ==================== */
const connectionsCtl=createConnections({api,applyConsoleSections,clearError,collab:{render:()=>collab.render(),onSeq:s=>collab.onSeq(s)},deviceGrantNames,friendlyNodeName,mobileRemote:{onStamp:s=>mobileRemote.onStamp(s)},paints,panel,refresh,refreshCapabilities,refreshFleet,resumeJobStream,showError,stopJobSSE,toast,getMe:()=>me,getToken:()=>token,getActiveNode:()=>activeNode,getSelected:()=>selected,getWorkspaces:()=>workspaces,getFleetNodes:()=>fleetNodes,getCapData:()=>capData,getSkillData:()=>skillData,getCurrentPanel:()=>currentPanel,streamDown:()=>{consoleStreamReady=false;consoleEpoch++;},streamReset:()=>{consoleSections={};}});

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
  if (!browser.installed) br.append(connectionsCtl.copyControl("npm install -g agent-browser", "复制安装命令"));
  else br.append(connectionsCtl.copyControl("npm install -g agent-browser@latest", "复制升级命令"));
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
  if(wsChanged||jobsChanged){renderJobs();humanGate.updateActivityBadge();}
  if(wsChanged&&me?.admin)connectionsCtl.renderClients(connectionsCtl.clients(),false);
}
function applyConsoleSections(sections){
  const first=!consoleStreamReady;
  consoleEpoch++;
  Object.assign(consoleSections,sections);
  consoleStreamReady=["jobs","workspaces","asks"].every(k=>Array.isArray(consoleSections[k]))&&!!consoleSections.gate;
  if(first&&activeNode==="local"){renderWorkspaces();renderJobs();}
  if(activeNode==="local")applyTaskProjection(Array.isArray(sections.workspaces)?sections.workspaces:undefined,Array.isArray(sections.jobs)?sections.jobs:undefined);
  if(Array.isArray(sections.asks))humanGate.setAsks(sections.asks,first);
  if(sections.gate)humanGate.setGate(sections.gate,first);
}

function refreshMeta(force=false){
  if(!force&&Date.now()-lastMetaFetch<=8000)return topologyFlight?.promise||Promise.resolve();
  lastMetaFetch=Date.now();
  if(me?.admin){connectionsCtl.refreshClients(false).catch(showError);refreshBrowserConsole();upgradeCtl.refreshUpdateStatus();}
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
  if(target!=="local"||epoch===consoleEpoch){applyTaskProjection(wsRes.value,jobRes.value);if(forceMeta){renderWorkspaces();renderJobs();humanGate.updateActivityBadge();}}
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
  if (tab === "system") storageView.refreshStorage().catch(() => {});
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

/* ==================== 在线升级（实现见 modules/upgrade.js） ==================== */
const upgradeCtl=createUpgrade({api,toast,showError,getMe:()=>me,getToken:()=>token});

/* ==================== 人工确认与权限（实现见 modules/human-gate.js） ==================== */
const humanGate=createHumanGate({api,toast,showError,friendlyNodeName,clearError:()=>clearError(),renderNodesMatrix:()=>renderNodesMatrix(),getMe:()=>me,getToken:()=>token,getConsoleEpoch:()=>consoleEpoch,getJobs:()=>jobs,getFleetNodes:()=>fleetNodes});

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
