// Native full-size content window: leave room for the real macOS window controls.
if (navigator.userAgent.includes("MagtermDesktop/1")) document.documentElement.classList.add("native-desktop");
"use strict";
const $ = id => document.getElementById(id);

let token = "", me = null, activeNode = "local";
let workspaces = [], jobs = [], runtimeInfo = null, fleetNodes = [], tsInfo = null, sshHosts = [], desktopInfo = null;
const sudoRequests = new Set();
let sudoTarget = null;
let clientsCache = [], tunnels = [], locals = [];
let connectionAbort = null, connectionSeen = 0, tunnelStale = true, localStale = true, connectionRetry = 0, observations = {}, protocols = {};
let selected = "", offset = 0, loading = false, autoScroll = true, sseAbort = null;
let jobFilterState = "all", activeStreamFilter = "all", lastMetaFetch = 0, nodeFormMode = "reliable_ssh";
let provider = "chatgpt", tunnelAvailable = false, detailName = "", rotateName = "", editClientID = "", clientSubmitting = false;
let expandedAgents = new Set(), agentFoldOpen = false;
const geminiSetupFeedback = new Map();

const sessionKey = "magterm.console.session";
const themeKey = "magterm.console.theme";
const sideWidthKey = "magterm.console.sidew";

const localGuides = {
  gemini: ["Gemini", "Mac App 本地 MCP 直连", "/icons/gemini-color.svg", false],
  claude: ["Claude Desktop", "本地 stdio · claude_desktop_config.json", "/icons/claude-color.svg", false],
  codex: ["Codex", "CLI 与桌面端 · ~/.codex/config.toml", "/icons/codex-color.svg", true],
  cursor: ["Cursor", "编辑器 MCP · ~/.cursor/mcp.json", "/icons/cursor.svg", false, true],
  vscode: ["VS Code", "Copilot Agent 本地 stdio", "/icons/vscode.svg", false, true]
};
const isLocal = p => Object.prototype.hasOwnProperty.call(localGuides, p);

const agentPresets = [
  { key: "codex", provider: "codex", defaultId: "codex", title: "Codex", ver: "CLI / App · 本地 stdio", icon: "/icons/codex-color.svg", tile: true, hint: "未接入 · 打开右侧开关一键生成 ~/.codex/config.toml 配置" },
  { key: "claude-code", provider: "claude", defaultId: "claude-code", title: "Claude Code", ver: "CLI · 本地 stdio", icon: "/icons/claudecode-color.svg", tile: true, hint: "未接入 · 打开右侧开关一键生成 claude mcp add 命令" },
  { key: "claude", provider: "claude", defaultId: "claude-desktop", title: "Claude Desktop", ver: "Desktop · 本地 stdio", icon: "/icons/claude-color.svg", hint: "未接入 · 打开右侧开关生成桌面端零密钥 MCP 配置" },
  { key: "gemini", provider: "gemini", defaultId: "gemini", title: "Gemini", ver: "Mac App / CLI · 本地 stdio", icon: "/icons/gemini-color.svg", hint: "未接入 · 打开右侧开关一键接入本机 Gemini" },
  { key: "antigravity", provider: "cursor", defaultId: "antigravity", title: "Antigravity", ver: "IDE / agy CLI · 本地 stdio", icon: "/icons/antigravity-color.svg", hint: "未接入 · 打开右侧开关生成 agy mcp 接入命令" },
  { key: "cursor", provider: "cursor", defaultId: "cursor", title: "Cursor", ver: "IDE · 本地 stdio", icon: "/icons/cursor.svg", mono: true, hint: "未接入 · 打开右侧开关生成 .cursor/mcp.json 配置" },
  { key: "vscode", provider: "vscode", defaultId: "vscode", title: "VS Code", ver: "IDE · 本地 stdio", icon: "/icons/vscode.svg", mono: true, hint: "未接入 · 打开右侧开关接入 VS Code Agent" },
  { key: "opencode", provider: "claude", defaultId: "opencode", title: "OpenCode", ver: "CLI · 本地 stdio", icon: "/icons/opencode.svg", mono: true, hint: "未接入 · 打开右侧开关生成本地 stdio 命令" },
  { key: "zed", provider: "claude", defaultId: "zed", title: "Zed", ver: "Editor · 本地 stdio", icon: "/icons/zed.svg", mono: true, hint: "未接入 · 打开右侧开关生成 Zed Context Server 配置" },
  { key: "chatgpt", provider: "chatgpt", defaultId: "chatgpt", title: "ChatGPT", ver: "Web / App · OpenAI 安全隧道", icon: "/icons/openai.svg", mono: true, hint: "未接入 · 需填写 OpenAI 官方隧道 ID 与运行时密钥" },
  { key: "aperture", provider: "generic", defaultId: "aperture-gateway", title: "Tailscale Aperture / 远程网关", ver: ":18781/mcp · Bearer Token", icon: "", hint: "未接入 · 签发允许通过 :18781 受限远程口调用的独立令牌" }
];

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

function node(tag, text, cls) {
  const n = document.createElement(tag);
  if (text !== undefined) n.textContent = text;
  if (cls) n.className = cls;
  return n;
}
function makeSwitch(isOn, label, onToggle) {
  const btn = document.createElement("button");
  btn.type = "button";
  btn.className = "lib-switch" + (isOn ? " on" : "");
  btn.setAttribute("role", "switch");
  btn.setAttribute("aria-checked", isOn ? "true" : "false");
  if (label) btn.setAttribute("aria-label", label);
  btn.append(document.createElement("i"));
  if (onToggle) btn.onclick = onToggle;
  return btn;
}
function brandIcon(src, { tile = false, mono = false, fallbackSvg = "" } = {}) {
  const wrap = node("span", undefined, "ic" + (tile ? " tile" : ""));
  if (src) {
    const img = document.createElement("img");
    img.src = src;
    img.alt = "";
    if (mono) img.className = "mono";
    wrap.append(img);
  } else {
    wrap.innerHTML = fallbackSvg || '<svg viewBox="0 0 20 20" fill="none"><path d="M4 6l4 4-4 4M10 14h6" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"/></svg>';
  }
  return wrap;
}

const active = j => ["starting", "running"].includes(j.state);
const stateLabel = s => ({
  starting: "启动中", running: "运行中", succeeded: "已完成",
  failed: "非零退出", cancelled: "已终止", timed_out: "已超时", lost: "已失联", interrupted:"已中断（远端结果未知）"
}[s] || s);

function formatDuration(ms) {
  if (!Number.isFinite(ms) || ms < 0) return "";
  if (ms < 1000) return ms + "ms";
  if (ms < 60000) return (ms / 1000).toFixed(1) + "s";
  return Math.floor(ms / 60000) + "m" + Math.round((ms % 60000) / 1000) + "s";
}

function showError(e) { $("error").textContent = e.message || String(e); $("error").hidden = false; }
function clearError() { $("error").hidden = true; }

function nodePath(path) {
  if (!activeNode || activeNode === "local") return path;
  return path + (path.includes("?") ? "&" : "?") + "node=" + encodeURIComponent(activeNode);
}

async function api(path, method = "GET", body) {
  if (typeof method !== "string") throw new TypeError("API 调用格式错误：请使用 api(path, method, body)");
  const requestToken = token;
  let r;
  try {
    r = await fetch("/api/v1" + path, {
      method,
      headers: { Authorization: "Bearer " + requestToken, "Content-Type": "application/json" },
      body: body === undefined ? undefined : JSON.stringify(body)
    });
  } catch {
    throw new Error("服务请求失败：" + path + "，请检查守护进程状态。");
  }
  const v = await r.json();
  if (!r.ok) {
    if (r.status === 401 && me && token === requestToken) logout();
    const err = new Error(v.error || ("HTTP " + r.status));
    err.status = r.status;
    throw err;
  }
  return v;
}

/* ==================== NAVIGATION & BREADCRUMB ==================== */
let currentPanel = "", currentView = "";
function setNavDisclosure(button, open) {
  button.setAttribute("aria-expanded", String(open));
  const child = $(button.getAttribute("aria-controls"));
  if (!child) return;
  if (open) {
    child.hidden = false;
    void child.offsetHeight;
    child.classList.add("open");
  } else {
    child.classList.remove("open");
    child.hidden = true;
  }
}
for (const b of document.querySelectorAll(".nav-disclosure")) b.onclick = () => setNavDisclosure(b,b.getAttribute("aria-expanded")!=="true");
function syncNavigation() {
  const navs = [...document.querySelectorAll(".nav[data-panel]")];
  const matching = navs.filter(el=>el.dataset.panel===currentPanel);
  const exact = matching.find(el=>currentView && el.dataset.view===currentView);
  const selectedNav=exact || matching.find(el=>!el.dataset.view);
 const settingsPage=["playground","overview"].includes(currentPanel);
  for(const el of navs){
    const on=el===selectedNav;
    el.classList.toggle("selected",on);
    el.classList.toggle("nav-parent-active",!on&&el.dataset.navRoot==="true"&&(el.dataset.panel===currentPanel||(currentPanel==="desktop"&&el.dataset.panel==="capabilities")||(settingsPage&&el.dataset.panel==="gateway")||(currentPanel==="jobs"&&el.id==="activity-nav")));
    if(on)el.setAttribute("aria-current","page");else el.removeAttribute("aria-current");
  }
  if(!selectedNav)return;
  $("crumb-group").textContent=selectedNav.dataset.group||"使用";
  $("crumb-title").textContent=currentPanel==="workspaces"&&currentView==="directories"?"高级目录配置":selectedNav.dataset.crumb||selectedNav.textContent.trim();
  // A direct link, shortcut or plugin route opens only the selected item's ancestors.
  for(let el=selectedNav.parentElement;el;el=el.parentElement){
    if(el.tagName==="DETAILS")el.open=true;
    if(el.classList.contains("nav-children")&&el.id){
      const toggle=document.querySelector('.nav-disclosure[aria-controls="'+el.id+'"]');
      if(toggle)setNavDisclosure(toggle,true);
    }
  }
}
const NODE_SCOPED_PANELS = new Set(["jobs", "overview", "playground"]);
function triggerEnterMotion(el) {
  if (!el || el.hidden) return;
  el.classList.remove("mt-enter");
  void el.offsetWidth;
  el.classList.add("mt-enter");
}
function panel(name, view="") {
  if (["clients", "gateway", "desktop", "capabilities","routing"].includes(name) && !me?.admin) {name="overview";view="";}
  const prevPanel = currentPanel;
  const prevView = currentView;
  currentPanel=name;
  currentView=name==="workspaces"?(view==="directories"?"directories":""):name==="capabilities"?(view||"mcp"):"";
  for (const el of document.querySelectorAll(".panel")) {
    const show = el.id === name;
    el.hidden = !show;
    if (show && (prevPanel !== name || prevView !== currentView)) triggerEnterMotion(el);
  }
  const showDirs = name==="workspaces" && currentView==="directories";
  $("terminal-nodes").hidden = showDirs;
  $("terminal-directories").hidden = !showDirs;
  if (name === "workspaces" && prevView !== currentView) triggerEnterMotion(showDirs ? $("terminal-directories") : $("terminal-nodes"));
  if(name==="capabilities")selectLibraryTab(currentView);
  const sw = $("node-switcher-wrap");
  if (sw) sw.hidden = !NODE_SCOPED_PANELS.has(name);
  $("resource-tabs").hidden=!(name==="desktop"||name==="capabilities");
 $("activity-tabs").hidden=!(me?.admin&&(name==="routing"||name==="jobs")&&document.getElementById("routing"));

  if(name==="gateway")refreshRelaySettings().catch(showError);
  syncNavigation();
  clearError();
  if (name === "workspaces" || name === "gateway") { refreshFleet(true).catch(() => {}); if (name === "workspaces" && currentView !== "directories") refreshNodeTelemetry(deviceSelection===relaySelectionID||deviceSelection.includes("/")?"":deviceSelection); }
  if (name === "clients") {renderGrantNodeCheckboxes($("new-grant-nodes"), ["local"]);refreshRoutedDevices().then(()=>{const selected=collectCheckedNodes($("new-grant-nodes"));renderGrantNodeCheckboxes($("new-grant-nodes"),selected);if(me?.admin)renderClients(clientsCache)});}
  if (name === "desktop") refreshDesktop().catch(() => {});
  if (name === "capabilities") refreshCapabilities().catch(showError);
  if (name === "playground") renderPlaygroundCatalog();
  window.magterm?.navigate(name);
}
for (const el of document.querySelectorAll(".nav[data-panel]")) el.onclick = () => {
  panel(el.dataset.panel,el.dataset.view||"");
  if(el.dataset.navRoot==="true"){
    const b=el.parentElement.querySelector(".nav-disclosure");
    if(b)setNavDisclosure(b,true);
  }
};
$("daemon-pill").onclick = () => panel(me?.admin ? "gateway" : "overview");
$("goto-desktop-strip").onclick = () => panel("desktop");

function syncActiveNodeChrome() {
  const isRemote = activeNode !== "local";
  const info = fleetNodes.find(n => n.name === activeNode);
  $("active-node-dot").className = "node-dot " + (!info || info.online ? (isRemote ? "remote" : "online") : "offline");
  $("daemon-pill").classList.toggle("is-remote", isRemote);
  $("daemon-label").textContent = isRemote
    ? ("当前设备 · " + (info?.label || activeNode))
    : "本机服务运行中";
  $("daemon-pill").title = isRemote
    ? ("当前操作远端：" + (info?.ssh_target || info?.url || activeNode) + "（点击管理网关）")
    : ("本机网关 " + (location.host || "127.0.0.1:18780") + "（点击查看远程入口）");
  $("ws-layer-node").textContent = activeNode;
  $("remote-context-bar").hidden = !isRemote;
  if (isRemote) {
    $("remote-banner-title").textContent = "当前操控远端节点：" + (info?.label || activeNode);
    $("remote-banner-sub").textContent = (info?.ssh_target || info?.url || "") + (info?.latency_ms ? " · " + info.latency_ms + "ms" : "");
  }
}

async function switchActiveNode(nextNode) {
  const target = nextNode || "local";
  if (target === activeNode) return;
  activeNode = target;
  $("active-node-select").value = activeNode;
  stopJobSSE();
  selected = "";
  offset = 0;
  $("detail").hidden = true;
  lastMetaFetch = 0;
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
  window.magterm?.reset();
  stopConnectionEvents(); connectionSeen=0; tunnelStale=localStale=true; observations={}; protocols={};
  rememberToken("");
  closeEditClient();
  closeRotate();
  resetWorkspaceEditor();
  wizardAttempt++;if($("node-editor-card").open)$("node-editor-card").close();
  resetNodeEditor();
  detailName = "";
  expandedAgents.clear();
  tunnels = []; locals = []; clientsCache = []; fleetNodes = [];
  activeNode = "local";
  gatewayPending.clear();deviceMetricsExpanded.clear();collapsedGateways.clear();treeRenderKey="";deviceSelection="local";routedDevices=[];topologyErrors={};relayGroups={};configuredRelay="";relayStatus=null;clearInviteResult();
  token = ""; me = null;
  stopJobSSE();
  selected = ""; offset = 0;
  $("console").hidden = true;
  $("login").hidden = false;
  $("identity").textContent = "";
  $("token").value = "";
}
$("logout").onclick = logout;

$("copy-cli-cmd").onclick = async () => {
  try { await navigator.clipboard.writeText("magterm token"); toast("已复制：magterm token"); } catch {}
};
$("paste-token-btn").onclick = async () => {
  try {
    const t = (await navigator.clipboard.readText()).trim();
    if (t) { $("token").value = t; $("token").focus(); }
  } catch {}
};
$("toggle-token-vis").onclick = () => {
  const inp = $("token");
  const next = inp.type === "password" ? "text" : "password";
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
  try { renderBrowserConsole(await api("/web-console")); }
  catch(e) { if(e.status===404)renderBrowserConsole(null); }
}
$("web-console-toggle")?.addEventListener("click",async () => {
  if (!me?.admin || !browserConsoleStatus) return;
  const button=$("web-console-toggle");button.disabled=true;
  try {
    const status=await api("/web-console","PUT",{enabled:!browserConsoleStatus.enabled});
    renderBrowserConsole(status);
    if (!status.enabled && !document.documentElement.classList.contains("native-desktop")) location.replace("about:blank");
  } catch(e) {showError(e);}
  finally {button.disabled=false;}
});
$("web-console-link")?.addEventListener("click",e=>{
  const bridge=window.webkit?.messageHandlers?.magtermOpenBrowser;
  if (bridge) {e.preventDefault();bridge.postMessage(true);}
});

async function loginWith(value, restoring = false) {
  const form = $("login-form"), button = form.querySelector("button");
  button.disabled = true;
  $("token").disabled = true;
  $("login-error").textContent = restoring ? "正在恢复会话…" : "";
  token = value;
  try {
    me = await api("/me");
    rememberToken(value);
    $("token").value = "";
    $("login").hidden = true;
    $("console").hidden = false;
    $("identity").textContent = me.admin ? "本机管理员" : me.name;
    if (me.version) {
      $("version-badge").textContent = "v" + me.version;
      $("footer-ver").textContent = "v" + me.version;
    }
    $("stat-shell").textContent = (me.shell || "/bin/zsh").split("/").pop();
    const scopedPort = me.scoped_mcp_port || 18781;
    $("admin-listen-url").textContent = location.host;
    $("scoped-mcp-url").textContent = "127.0.0.1:" + scopedPort + "/mcp";
    $("ts-scoped-port").textContent = ":" + scopedPort + "/mcp";
    $("stat-ingress-sub").textContent = (me.allow_remote ? "已开内网监听" : "管理口仅本机回环") + " · 受限口 :" + scopedPort;
    for (const el of document.querySelectorAll(".admin-only")) el.hidden = !me.admin;
    syncActiveNodeChrome();
    panel(me.admin ? "clients" : "overview");
    if (me.admin) {refreshBrowserConsole(); startConnectionEvents();checkForUpdates(false).catch(()=>{});}
    if (me.admin) window.magterm?.load(api, panel).catch(e => console.error("插件加载失败",e));
  } catch (err) {
    if (!restoring || err.status === 401 || err.status === 403) logout();
    else { token = ""; me = null; }
    $("login-error").textContent = err.message;
    return;
  } finally {
    button.disabled = false;
    $("token").disabled = false;
  }
  try {
    await refresh(true);
    if (me?.admin) refreshDesktop().catch(() => {});
  } catch (err) { showError(err); }
}

$("login-form").onsubmit = e => {
  e.preventDefault();
  const value = $("token").value.trim();
  if (value) loginWith(value);
};

$("goto-all-jobs").onclick = () => panel("jobs");
$("stat-session-card").onclick = () => panel("jobs");
$("stat-client-card").onclick = () => { if (me?.admin) panel("clients"); };
$("stat-node-card").onclick = () => panel("workspaces");
$("stat-ingress-card").onclick = () => { if (me?.admin) panel("gateway"); };
$("refresh").onclick = async () => {
 try {
  await Promise.all([refresh(true),me?.admin?checkForUpdates(true):Promise.resolve()]);
  if(!me?.admin)toast("状态已刷新");
 }catch(e){showError(e)}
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

/* ==================== COMMAND PARSER & WORKSPACES ==================== */
function tokenizeArgv(input) {
  const out = [];
  let cur = "", quote = "", esc = false;
  for (const ch of input.trim()) {
    if (esc) { cur += ch; esc = false; continue; }
    if (ch === "\\" && quote !== "'") { esc = true; continue; }
    if (quote) { if (ch === quote) quote = ""; else cur += ch; continue; }
    if (ch === "'" || ch === '"') { quote = ch; continue; }
    if (/\s/.test(ch)) { if (cur) { out.push(cur); cur = ""; } continue; }
    cur += ch;
  }
  if (quote) throw new Error("参数引号未闭合");
  if (cur) out.push(cur);
  return out;
}

function parseCommandInput(raw, uiMode) {
  const trimmed = raw.trim();
  if (!trimmed) throw new Error("请输入命令");
  if (uiMode === "argv") return { mode: "exec", argv: tokenizeArgv(trimmed) };
  if (uiMode === "pty") return { mode: "pty", command: trimmed };
  if (uiMode === "stream") return { mode: "stream", command: trimmed };
  return { mode: "exec", command: trimmed };
}

function fillSelect(el, allowAllLabel) {
  if (!el) return;
  const current = el.value;
  el.replaceChildren();
  if (allowAllLabel) {
    const allOpt = node("option", allowAllLabel);
    allOpt.value = "";
    el.append(allOpt);
  }
  for (const w of workspaces) {
    const o = node("option", w.name + " · " + w.root);
    o.value = w.name;
    el.append(o);
  }
  if (workspaces.some(w => w.name === current)) el.value = current;
  else if (!allowAllLabel && workspaces[0]) el.value = workspaces[0].name;
}

function currentWorkspace() {
  return workspaces.find(w => w.name === $("workspace").value);
}

function policy() {
  const w = currentWorkspace();
  const modeSel = $("mode");
  if (!w) {
    $("policy").textContent = "请先在「节点与目录」中添加工作区目录。";
    return;
  }
  for (const opt of modeSel.options) {
    if (opt.value !== "argv") opt.disabled = !w.shell;
  }
  if (!w.shell) {
    modeSel.value = "argv";
    $("launcher-mode-pill").textContent = "白名单程序";
    $("policy").textContent = "当前目录仅开放白名单程序：" + ((w.programs || []).join(", ") || "无");
  } else {
    const labels = { shell: "Exec", pty: "PTY", stream: "Stream", argv: "Argv" };
    $("launcher-mode-pill").textContent = labels[modeSel.value] || "Exec";
    $("policy").textContent = "目录根路径：" + w.root + " · 自动继承登录 Shell 环境";
  }
}
$("workspace").onchange = policy;
$("mode").onchange = policy;
$("command").addEventListener("keydown", e => {
  if ((e.metaKey || e.ctrlKey) && e.key === "Enter") {
    e.preventDefault();
    $("execute-form").requestSubmit();
  }
});

/* ==================== FLEET NODES, SSH DISCOVERY & TAILSCALE ==================== */
function populateNodeSelects() {
  const sel = $("active-node-select");
  const prev = activeNode;
  sel.replaceChildren();
  const list = fleetNodes.length ? fleetNodes : [{ name: "local", label: "本机 (local)", is_local: true, online: true }];
  for (const n of list) {
    const tag = n.is_local ? "本机 (local)" : ((n.label || n.name) + (n.online ? " · " + n.latency_ms + "ms" : " · 离线"));
    const opt = node("option", tag);
    opt.value = n.name;
    sel.append(opt);
  }
  sel.value = list.some(n => n.name === prev) ? prev : "local";
  activeNode = sel.value;
  syncActiveNodeChrome();

  const onlineCount = list.filter(n => n.online).length;
  $("badge-infra").textContent = list.length;
  $("stat-nodes").textContent = onlineCount + " / " + list.length;
  const remotes = list.filter(n => !n.is_local && n.online);
  $("stat-nodes-sub").textContent = remotes.length
    ? ("本机 + " + remotes.map(r => r.name + "(" + r.latency_ms + "ms)").join(", "))
    : "本机直连 · 可免装服务挂载远端 SSH";
}

function renderTailscaleCard() {
  if (!tsInfo) return;
  const badge = $("ts-state-badge");
  const port = tsInfo.scoped_mcp_port || me?.scoped_mcp_port || 18781;
  $("ts-funnel-cmd").textContent = tsInfo.funnel_command || ("tailscale funnel --bg http://127.0.0.1:" + port);
  $("ts-aperture-pre").textContent = JSON.stringify(tsInfo.aperture_config || {}, null, 2);

  if (!tsInfo.installed) {
    badge.textContent = "未安装 Tailscale";
    badge.className = "tag";
  } else if (tsInfo.backend_state === "Running") {
    badge.textContent = "Tailnet 在线 · " + (tsInfo.self_dns_name || tsInfo.self_ips?.[0] || "");
    badge.className = "tag active";
  } else {
    badge.textContent = tsInfo.backend_state || "未连接";
    badge.className = "tag";
  }

  const peersWrap = $("ts-peers-wrap"), peersList = $("ts-peers-list");
  peersList.replaceChildren();
  const peers = tsInfo.peers || [];
  peersWrap.hidden = peers.length === 0;
  for (const p of peers) {
    const ip = p.ips?.[0] || p.dns_name || p.host_name;
    const chip = node("button", (p.online ? "● " : "○ ") + (p.host_name || ip) + " (" + ip + ")", "chip-btn");
    chip.type = "button";
    chip.onclick = () => {
      panel("workspaces");
      openDeviceWizard();
      selectNodeMode("reliable_ssh");
      showWizardStep(4);
      $("node-name").value = (p.host_name || "remote").toLowerCase().replace(/[^a-z0-9_-]/g, "-");
      $("node-label").value = p.host_name || ip;
      $("node-ssh-target").value = p.dns_name || ip;
    };
    peersList.append(chip);
  }
}

function renderSSHHostCandidates() {
  const wrap = $("ssh-hosts-wrap"), box = $("ssh-hosts-list");
  if (!wrap || !box) return;
  box.replaceChildren();
  const existingTargets = new Set(fleetNodes.map(n => n.ssh_target || n.name));
  const candidates = (sshHosts || []).filter(h => !existingTargets.has(h.alias) && !existingTargets.has(h.target));
  wrap.hidden = candidates.length === 0 || !!$("node-parent-gateway").value || !["ssh","reliable_ssh","gateway_setup"].includes(nodeFormMode);
  for (const h of candidates) {
    const label = h.alias + (h.hostname && h.hostname !== h.alias ? " (" + (h.user ? h.user + "@" : "") + h.hostname + ")" : "");
    const chip = node("button", "+ " + label, "chip-btn");
    chip.type = "button";
    chip.onclick = () => {
      if(nodeFormMode!=="gateway_setup")selectNodeMode("reliable_ssh");
      $("node-name").value = h.alias.toLowerCase().replace(/[^a-z0-9_-]/g, "-").slice(0, 48);
      $("node-label").value = h.alias + (h.source === "tailscale" ? " (Tailscale)" : "");
      $("node-ssh-target").value = h.alias;
      $("node-ssh-port").value = h.port || 0;
    };
    box.append(chip);
  }
}

const connStateText = s => ({
  ready: "复用就绪", connecting: "握手中", reconnecting: "自动重连中", offline: "离线", idle: "待命"
}[s] || s);

let nodeTelemetry = {};
const nodeTelemetryLoading = new Set();

function fmtMemGB(mb) {
  if (!mb || mb <= 0) return "0 GB";
  return (mb >= 1024 ? (mb / 1024).toFixed(mb >= 10240 ? 0 : 1) + " GB" : mb + " MB");
}

function fmtDisk(gb) {
  if (!gb || gb <= 0) return "0 GB";
  return gb >= 1000 ? (gb / 1024).toFixed(1) + " TB" : (gb >= 100 ? Math.round(gb) : gb.toFixed(1)) + " GB";
}

function fmtSampleAge(ts) {
  if (!ts) return "未采样";
  const sec = Math.max(0, Math.floor((Date.now() - ts) / 1000));
  if (sec < 15) return "刚刚";
  if (sec < 60) return sec + " 秒前";
  const min = Math.floor(sec / 60);
  if (min < 60) return min + " 分钟前";
  return Math.floor(min / 60) + " 小时前";
}

async function refreshNodeTelemetry(singleNode = "") {
  if (singleNode) {
    nodeTelemetryLoading.add(singleNode);
    renderNodesMatrix();
  } else {
    for (const n of fleetNodes.filter(n=>!isGateway(n)&&!isCallback(n))) nodeTelemetryLoading.add(n.name);
    renderNodesMatrix();
  }
  try {
    const q = singleNode ? ("?node=" + encodeURIComponent(singleNode)) : "";
    const data = await api("/nodes/telemetry" + q);
    if (data && typeof data === "object") {
      Object.assign(nodeTelemetry, data);
    }
  } catch (e) {
    if (singleNode) showError(e);
  } finally {
    if (singleNode) nodeTelemetryLoading.delete(singleNode);
    else nodeTelemetryLoading.clear();
    renderNodesMatrix();
  }
}

function shortCPUName(model) {
  if (!model) return "";
  return model
    .replace(/Intel\(R\)\s*/gi, "")
    .replace(/AMD\s+/i, "")
    .replace(/Qualcomm Technologies,\s*Inc\.\s*/i, "")
    .replace(/\s+CPU\s*@.*$/i, "")
    .replace(/\(TM\)/gi, "")
    .replace(/\/AP-[A-Z0-9-]+$/i, "")
    .trim();
}

function shortOSName(osVer, rt) {
  const raw = osVer || (rt ? (rt.os + "/" + rt.arch) : "");
  if (!raw) return { text: "", cls: "nb-other" };
  const low = raw.toLowerCase();
  if (low.includes("macos") || low.includes("darwin")) {
    return { text: raw.replace(/^darwin\//i, "macOS "), cls: "nb-macos" };
  }
  if (low.includes("openwrt")) {
    return { text: raw.replace(/-SNAPSHOT/i, ""), cls: "nb-openwrt" };
  }
  if (low.includes("debian")) {
    const m = raw.match(/Debian[^0-9]*(\d+)/i);
    return { text: m ? ("Debian " + m[1]) : "Debian", cls: "nb-linux" };
  }
  if (low.includes("ubuntu")) {
    const m = raw.match(/Ubuntu\s*([0-9.]+)/i);
    return { text: m ? ("Ubuntu " + m[1]) : "Ubuntu", cls: "nb-linux" };
  }
  if (low.includes("linux")) {
    return { text: raw.replace(/GNU\/Linux\s*/i, ""), cls: "nb-linux" };
  }
  return { text: raw, cls: "nb-other" };
}

function fmtCompactSize(mb) {
  if (mb == null || mb < 0) return "";
  if (mb === 0) return "0M";
  if (mb >= 1024) {
    const gb = mb / 1024;
    return (gb >= 10 ? Math.round(gb) : gb.toFixed(1)) + "G";
  }
  return Math.round(mb) + "M";
}

function fmtCompactDisk(gb) {
  if (gb == null || gb < 0) return "";
  if (gb === 0) return "0G";
  if (gb >= 1000) return (gb / 1024).toFixed(1) + "T";
  return (gb >= 100 ? Math.round(gb) : gb.toFixed(1)) + "G";
}

function fmtNetRate(bps) {
  if (!Number.isFinite(bps) || bps < 0) return "—";
  if (bps < 1024) return Math.round(bps) + " B/s";
  if (bps < 1024 * 1024) {
    const k = bps / 1024;
    return (k >= 100 ? Math.round(k) : k.toFixed(1)) + " KB/s";
  }
  const m = bps / (1024 * 1024);
  return (m >= 100 ? Math.round(m) : m.toFixed(1)) + " MB/s";
}

function makeInlineStat(label, value, valCls = "") {
  const wrap = node("div", undefined, "node-stat");
  wrap.append(node("span", label, "node-stat-lbl"));
  wrap.append(node("span", value, "node-stat-val" + (valCls ? " " + valCls : "")));
  return wrap;
}

function makeInlineMetric(label, subText, pctText, pct, barCls, muted = false) {
  const wrap = node("div", undefined, "node-m");
  wrap.append(node("span", label, "node-m-lbl"));
  const body = node("div", undefined, "node-m-body");
  const cap = node("div", undefined, "node-m-cap" + (muted ? " muted" : ""));
  cap.append(node("span", subText || ""));
  if (pctText) cap.append(node("b", pctText));
  body.append(cap);
  const sev = (pct != null && pct >= 92) ? " crit" : (pct != null && pct >= 80) ? " warn" : "";
  const bar = node("div", undefined, "node-bar " + barCls + sev);
  const fill = document.createElement("i");
  fill.style.width = (muted || pct == null ? 0 : Math.min(100, Math.max(3, pct))) + "%";
  bar.append(fill);
  body.append(bar);
  wrap.append(body);
  return wrap;
}

// The gateway owns its terminal directory; this is not a local MCP grant.
const deviceMetricsExpanded=new Set();
const gatewayPending = new Set();
const collapsedGateways=new Set();
const relaySelectionID="@public-relay";
function relayHost(addr){try{return new URL(addr).host}catch{return addr.split("#")[0]}}
function selectRegisteredRelay(addr,online=true){configuredRelay=addr;relayStatus={address:addr,state:online?"online":"unknown",online};deviceSelection=relaySelectionID;collapsedGateways.delete(relaySelectionID);renderNodesMatrix()}
function openRelayInvite(){if(!configuredRelay||!relayStatus?.online||wizardDialog.open)return;openDeviceWizard();setWizardRoute("relay");showWizardStep(1)}
function renderRelayDetail(box){
 const card=node("article",undefined,"node-card");
 const head=node("div",undefined,"node-card-head");
 const id=node("div",undefined,"node-card-id");
 const icon=node("div",undefined,"node-card-ic");icon.textContent="↔";
 const titles=node("div",undefined,"node-card-titles");
 titles.append(node("div","公网中继 · "+relayHost(configuredRelay),"node-card-name"),node("div","纯 HTTPS 中继 · 不提供终端执行","node-card-sub"));id.append(icon,titles);
 const right=node("div",undefined,"node-card-head-right");
 const state=node("span",undefined,"node-conn-pill "+(relayStatus?.online?"on":""));
 state.append(node("i",undefined,"node-dot "+(relayStatus?.online?"online":"offline")),node("span",relayStatus?.online?("在线"+(Number.isFinite(relayStatus.latency_ms)?" · "+relayStatus.latency_ms+"ms":"")):deviceStatus(relayStatus||{state:"unknown"})));right.append(state);head.append(id,right);card.append(head);
 card.append(node("p",configuredRelay.split("#")[0],"ag-ver"),node("p",relayStatus?.version?"Magterm Relay v"+relayStatus.version:relayStatus?.message||"等待连接状态刷新","ag-ver"),node("p","通过此中继连接的设备："+fleetNodes.filter(n=>relayGroups[n.name]===configuredRelay).length,"ag-ver"));
 const acts=node("div",undefined,"cap-controls");
 const refresh=node("button","检查连接","secondary");refresh.type="button";refresh.onclick=async()=>{refresh.disabled=true;try{const v=await api("/device-relay");if(v.address===configuredRelay)relayStatus=v;renderNodesMatrix()}catch(e){showError(e)}finally{refresh.disabled=false}};acts.append(refresh);
 if(me?.admin){
  const add=node("button","＋ 邀请设备","primary");add.type="button";add.disabled=!relayStatus?.online;add.onclick=openRelayInvite;acts.append(add);
  const remove=node("button","取消登记","quiet");remove.type="button";remove.onclick=async()=>{if(!confirm("取消登记此公网中继？不会停止服务器，也不会删除现有设备。"))return;try{await api("/device-relay","PUT",{address:""});configuredRelay="";relayStatus=null;deviceSelection="local";renderNodesMatrix();await refreshFleet(false)}catch(e){showError(e)}};acts.append(remove)
 }
 card.append(acts);box.append(card);
}
let treeRenderKey="";
function deviceStatus(n){return n.online?"在线":n.state==="auth_error"?"认证失败":n.state==="unknown"||n.conn_state==="unknown"?"待刷新":"离线"}
const isGateway = n => !n.is_local && !["ssh","reliable_ssh","callback_terminal"].includes(n.mode);
const isCallback=n=>["callback_terminal","callback_gateway"].includes(n.mode);
let routedDevices=[],deviceSelection="local",topologyErrors={},relayGroups={},configuredRelay="",relayStatus=null;
function deviceGrantNames(){return [...new Set(["local",...fleetNodes.filter(n=>!n.is_local).map(n=>n.name),...routedDevices.map(n=>n.name)])]}
function applyTopology(t){
 fleetNodes=t.devices||[];routedDevices=t.routed||[];topologyErrors=t.errors||{};relayGroups=t.relay_by_node||{};configuredRelay=t.configured_relay||"";relayStatus=t.relay_status?.address===configuredRelay?t.relay_status:null;
}
async function refreshRoutedDevices(){try{applyTopology(await api("/topology"));renderNodesMatrix()}catch{}}

const gatewayPath = n => "/nodes/"+encodeURIComponent(n)+"/children";

async function loadGatewayChildren(name){
 if(gatewayPending.has(name))return;
 gatewayPending.add(name);renderNodesMatrix();
 try{applyTopology(await api("/topology"))}catch(e){showError(e)}
 finally{gatewayPending.delete(name);renderNodesMatrix()}
}
function startAddChild(g) {
 openDeviceWizard(g.name);
}
function childInfo(v){const [parent,name]=v.name.split("/");const g=fleetNodes.find(n=>n.name===parent);const prefix=(g?.label||parent)+" / ";return {...v,name,label:v.label?.startsWith(prefix)?v.label.slice(prefix.length):v.label,parent,route:v.name}}
function treeRow(n,depth=0,parent=null){
 const id=n.route||n.name;
 const row=node("button",undefined,"device-tree-row"+(deviceSelection===id?" selected":""));
 row.type="button";row.dataset.device=id;row.style.paddingLeft=(8+depth*18)+"px";
 if(parent)row.dataset.child=n.name;
 row.setAttribute("aria-pressed",String(deviceSelection===id));
 const g=isGateway(n)&&!parent;
 const kind=node("span",undefined,"device-tree-icon");
 kind.innerHTML=g?'<svg viewBox="0 0 20 20" fill="none"><rect x="7" y="2.5" width="6" height="5" rx="1.2" stroke="currentColor" stroke-width="1.5"/><path d="M10 7.5v4M4 15v-3.5h12V15" stroke="currentColor" stroke-width="1.5" stroke-linecap="round"/><rect x="1.5" y="15" width="5" height="3" rx=".8" stroke="currentColor"/><rect x="13.5" y="15" width="5" height="3" rx=".8" stroke="currentColor"/></svg>':n.is_local?'<svg viewBox="0 0 20 20" fill="none"><rect x="3" y="4" width="14" height="10" rx="2" stroke="currentColor" stroke-width="1.5"/><path d="M7 17h6M10 14v3" stroke="currentColor" stroke-width="1.5" stroke-linecap="round"/></svg>':'<svg viewBox="0 0 20 20" fill="none"><rect x="3" y="4" width="14" height="12" rx="2" stroke="currentColor" stroke-width="1.5"/><path d="M6 8h.01M6 12h.01M9 8h5M9 12h5" stroke="currentColor" stroke-width="1.5" stroke-linecap="round"/></svg>';
 const label=node("span",n.label||n.name,"device-tree-name");
 label.title=n.label||n.name;
 const state=node("span",deviceStatus(n),"device-tree-state "+(n.online?"online":n.state==="auth_error"?"error":""));
 state.title=n.message||deviceStatus(n);
 row.append(kind,label,state);
 row.onclick=()=>{deviceSelection=id;renderNodesMatrix();if(n.mode!=="public_relay"&&!parent&&n.online&&!nodeTelemetry[n.name]&&!nodeTelemetryLoading.has(n.name))refreshNodeTelemetry(n.name);if(g&&n.mode!=="public_relay")refreshPendingInvites().catch(()=>{})};
 return row;
}
function renderDeviceTree(){
 const box=$("device-tree");
 const q=$("device-search").value.trim().toLowerCase();
 const match=n=>!q||((n.label||"")+" "+n.name).toLowerCase().includes(q);
 const children=routedDevices.map(childInfo);
 const roots=[...fleetNodes].sort((a,b)=>Number(b.is_local)-Number(a.is_local)||a.name.localeCompare(b.name));
 if(!(configuredRelay&&deviceSelection===relaySelectionID)&&![...roots,...routedDevices].some(n=>n.name===deviceSelection))deviceSelection=roots[0]?.name||routedDevices[0]?.name||"local";
 const statusFields=n=>[n.name,n.identity,n.label,n.mode,n.online,n.state,n.conn_state,n.message,n.lifetime,n.assist_until];
 const key=JSON.stringify([roots.map(statusFields),routedDevices.map(statusFields),relayGroups,configuredRelay,relayStatus?.state,relayStatus?.online,topologyErrors,[...collapsedGateways],deviceSelection,q,!!me?.admin]);
 const count=roots.length+routedDevices.length,online=[...roots,...routedDevices].filter(n=>n.online).length;
 $("device-summary").textContent=count+" 台设备 · "+online+" 台在线"+(configuredRelay?" · 1 个公网中继":"");
 if(key===treeRenderKey)return;
 treeRenderKey=key;
 const focused=box.contains(document.activeElement)?{device:document.activeElement.dataset.device,fold:document.activeElement.dataset.fold}:null;
 box.replaceChildren();
 let visibleCount=0;
 const rootGroup=node("div","直接连接","device-tree-heading");
 box.append(rootGroup);
 const byRelay=new Map();
 for(const n of roots){
  const relay=relayGroups[n.name];
  if(relay){if(!byRelay.has(relay))byRelay.set(relay,[]);byRelay.get(relay).push(n);continue}
  appendRoot(n,0);
 }
 if(configuredRelay&&!byRelay.has(configuredRelay))byRelay.set(configuredRelay,[]);
 for(const [addr,items] of byRelay){
  if(addr===configuredRelay){
   const carrier={name:relaySelectionID,label:"公网中继 · "+relayHost(addr),mode:"public_relay",online:!!relayStatus?.online,state:relayStatus?.state||"unknown",message:relayStatus?.message};
   const matches=match(carrier)||items.some(match)||items.some(n=>children.some(c=>c.parent===n.name&&match(c)));
   if(!matches)continue;
   visibleCount++;
   box.append(node("div","公网网关","device-tree-heading"));
   const row=treeRow(carrier,0);
   row.dataset.relay="configured";box.append(row);
   const expanded=q||!collapsedGateways.has(relaySelectionID);
   const fold=node("button",expanded?"▾":"▸","device-fold");
   fold.type="button";fold.dataset.fold=relaySelectionID;fold.setAttribute("aria-expanded",String(!!expanded));fold.setAttribute("aria-label",(expanded?"收起":"展开")+" 公网中继");fold.disabled=!!q;
   fold.onclick=()=>{if(collapsedGateways.has(relaySelectionID))collapsedGateways.delete(relaySelectionID);else collapsedGateways.add(relaySelectionID);renderDeviceTree()};
   const wrap=node("div",undefined,"device-gateway-row");row.replaceWith(wrap);wrap.append(fold,row);
   if(expanded){
    for(const n of items)appendRoot(n,1);
    if(!items.length)box.append(node("p","尚无下属设备","ag-ver device-tree-empty"));
    if(me?.admin){const add=node("button","＋ 邀请设备","device-tree-add");add.type="button";add.style.marginLeft="18px";add.disabled=!relayStatus?.online;add.onclick=openRelayInvite;box.append(add)}
   }
  }else{
   const label=node("div","公网网关（历史连接） · "+relayHost(addr),"device-tree-heading");
   label.title=addr.split("#")[0];box.append(label);
   for(const n of items)appendRoot(n,1);
  }
 }
 // Child-only authorizations do not grant access to the parent gateway.
 for(const n of children.filter(c=>!roots.some(r=>r.name===c.parent))){if(match(n)){box.append(treeRow(n,0,n.parent));visibleCount++}}
 if(q&&!visibleCount)box.append(node("p","未找到匹配设备","device-tree-empty"));
 if(focused){const target=[...box.querySelectorAll("[data-device],[data-fold]")].find(x=>focused.device?x.dataset.device===focused.device:focused.fold&&x.dataset.fold===focused.fold);target?.focus({preventScroll:true})}
 function appendRoot(n,depth){
  const cs=children.filter(c=>c.parent===n.name);
  if(!match(n)&&!cs.some(match))return;
  visibleCount++;
  if(!isGateway(n)){box.append(treeRow(n,depth));return;}
  const expanded=q||!collapsedGateways.has(n.name);
  const wrap=node("div",undefined,"device-gateway-row");
  const fold=node("button",expanded?"▾":"▸","device-fold");
  fold.type="button";fold.dataset.fold=n.name;fold.setAttribute("aria-expanded",String(!!expanded));fold.setAttribute("aria-label",(expanded?"收起":"展开")+" "+(n.label||n.name));fold.disabled=!!q;
  fold.onclick=()=>{if(collapsedGateways.has(n.name))collapsedGateways.delete(n.name);else collapsedGateways.add(n.name);renderDeviceTree()};
  const entry=treeRow(n,depth);wrap.append(fold,entry);box.append(wrap);
  if(expanded){
   for(const c of cs)if(match(n)||match(c)){box.append(treeRow(c,depth+1,n.name));visibleCount++}

   if(topologyErrors[n.name])box.append(node("p","下属设备暂不可达","ag-ver device-tree-empty"));
   if(me?.admin){const add=node("button","＋ 添加设备","device-tree-add");add.type="button";add.style.marginLeft=(depth+1)*18+"px";add.disabled=!n.online;add.dataset.gateway=n.name;add.onclick=()=>startAddChild(n);box.append(add)}
  }
 }
}
function assistLabel(n){return n.lifetime==="once"?"一次性协助":n.lifetime==="timed"?"限时协助":""}
function assistNote(n){return assistLabel(n)+(n.assist_until?" · 截止 "+new Date(n.assist_until).toLocaleString():"")}
function renderRoutedDetail(v,box){
 const n=childInfo(v),g=fleetNodes.find(r=>r.name===n.parent);
 const card=node("article",undefined,"node-card");
 card.append(node("h3",n.label||n.name),node("div",(g?.label||n.parent)+" / "+n.name,"ag-ver"));
 card.append(node("p",n.online?"已连接 · "+n.latency_ms+"ms":n.message||"设备离线","ag-ver"));if(assistLabel(n))card.append(node("p",assistNote(n),"ag-ver"));
 if(n.runtime)card.append(node("p",n.runtime.os+" / "+n.runtime.arch+" · "+n.runtime.cpus+" 核","ag-ver"));
 const acts=node("div",undefined,"cap-controls");
 const test=node("button","测试执行","secondary");test.type="button";test.disabled=!n.online;
 const result=node("pre",undefined,"pg-pre");result.hidden=true;
 test.onclick=async()=>{test.disabled=true;try{const r=await api("/tools/exec","POST",{node:n.route,argv:["pwd"]});result.textContent=r.text;result.hidden=false}catch(e){showError(e)}finally{test.disabled=false}};
 acts.append(test);
 if(me?.admin&&g){
  const edit=node("button","编辑","secondary");edit.type="button";edit.disabled=!!topologyErrors[g.name];
  edit.onclick=async()=>{try{const items=await api(gatewayPath(g.name));const real=items.find(i=>i.name===n.name);if(!real)throw Error("设备不存在");startEditNode(real,g)}catch(e){showError(e)}};
  const remove=node("button",assistLabel(n)?"停止协助":"移除","quiet");remove.type="button";remove.disabled=!!topologyErrors[g.name];
  remove.onclick=async()=>{if(!confirm((assistLabel(n)?"停止协助 ":"移除 ")+n.label+"？"))return;try{await api(gatewayPath(g.name)+"/"+encodeURIComponent(n.name),"DELETE");deviceSelection=g.name;await refreshFleet(false)}catch(e){showError(e)}};
  acts.append(edit,remove);
 }
 card.append(acts,result);box.append(card);
}
$("device-search").oninput=renderDeviceTree;
$("device-expand-all").onclick=()=>{collapsedGateways.clear();renderDeviceTree()};
$("device-collapse-all").onclick=()=>{for(const n of fleetNodes.filter(isGateway))collapsedGateways.add(n.name);if(configuredRelay)collapsedGateways.add(relaySelectionID);renderDeviceTree()};
$("device-details-back").onclick=()=>panel("workspaces");
function renderNodesMatrix() {
  const listEl = $("node-cards");
  if (!listEl) return;
  listEl.replaceChildren();
  const gatewayEl=$("gateway-cards"); gatewayEl.replaceChildren();
  const detailEl=$("routed-device-detail");detailEl.replaceChildren();
  renderDeviceTree();
  const child=routedDevices.find(n=>n.name===deviceSelection);
  if(child){renderRoutedDetail(child,detailEl);return}
  if(deviceSelection===relaySelectionID&&configuredRelay){renderRelayDetail(detailEl);return}
  const ordered=fleetNodes.filter(n=>n.name===deviceSelection);
  for (const n of ordered) {
    const isCur = activeNode === n.name;
    const tel = nodeTelemetry[n.name];
    const isLoading = nodeTelemetryLoading.has(n.name);

    const card = node("article", undefined, "node-card" + (isCur ? " active" : ""));

    // 1. Header: Icon + Name/Sub + Online/Latency + Switch
    const head = node("div", undefined, "node-card-head");
    const idBox = node("div", undefined, "node-card-id");
    const ic = node("div", undefined, "node-card-ic");
    ic.innerHTML = n.is_local
      ? `<svg viewBox="0 0 20 20" fill="none"><rect x="3" y="4" width="14" height="10" rx="2" stroke="currentColor" stroke-width="1.5"/><path d="M7 17h6M10 14v3" stroke="currentColor" stroke-width="1.5" stroke-linecap="round"/></svg>`
      : `<svg viewBox="0 0 20 20" fill="none"><rect x="3" y="4" width="14" height="5" rx="1.5" stroke="currentColor" stroke-width="1.5"/><rect x="3" y="11" width="14" height="5" rx="1.5" stroke="currentColor" stroke-width="1.5"/><path d="M6 6.5h.01M6 13.5h.01" stroke="currentColor" stroke-width="1.8" stroke-linecap="round"/></svg>`;
    const titles = node("div", undefined, "node-card-titles");
    titles.append(
      node("div", n.label || n.name, "node-card-name"),
      node("div", n.is_local ? "local · 本机内核" : (n.name + " · " + (isCallback(n)?"邀请回连":n.ssh_target || n.url || "")), "node-card-sub")
    );
    idBox.append(ic, titles);

    const headRight = node("div", undefined, "node-card-head-right");
    const conn = node("span", undefined, "node-conn-pill " + (n.online ? "on" : n.state === "auth_error" ? "bad" : ""));
    conn.append(
      node("i", undefined, "node-dot " + (n.online ? "online" : "offline")),
      node("span", n.online ? ("在线 · "+n.latency_ms+"ms") : deviceStatus(n))
    );
    const useBtn = node("button", "打开终端", "primary");
    useBtn.type = "button";
    useBtn.disabled=!n.online;useBtn.onclick = async () => {await switchActiveNode(n.name);panel("overview")};
    headRight.append(conn, useBtn);
    head.append(idBox, headRight);
    card.append(head);
    if(assistLabel(n))card.append(node("p",assistNote(n),"ag-ver"));

    // 2. Compact Badges Row (OS colored badge + Chip/Cores + Mode + optional GPU + Refresh)
    const badgeRow = node("div", undefined, "node-badge-row");
    const badges = node("div", undefined, "node-badges");
    const osBadge = shortOSName(tel?.os_version, n.runtime);
    if (osBadge.text) {
      badges.append(node("span", osBadge.text, "node-badge " + osBadge.cls));
    }
    const cpuShort = shortCPUName(tel?.cpu_model);
    const cores = tel?.cpu_cores || n.runtime?.cpus || 0;
    if (cpuShort || cores) {
      badges.append(node("span", (cpuShort ? cpuShort + (cores ? " · " + cores + "核" : "") : cores + "核"), "node-badge"));
    }
    const modeLabel = n.is_local ? "本机" : isCallback(n)?"邀请回连": n.mode === "reliable_ssh" ? "稳定直连" : n.mode === "ssh" ? "极速直连" : n.mode === "ssh_tunnel" ? "SSH 隧道" : n.mode === "tailscale" ? "Tailnet 网关" : "HTTP 网关";
    const modeBadge = node("span", modeLabel, "node-badge nb-mode");
    modeBadge.title = n.is_local ? "本机直接执行" : n.mode === "reliable_ssh" ? "断网自动续跑，远端免装" : n.mode === "ssh" ? "普通 SSH 直连" : "通过远端网关接入";
    badges.append(modeBadge);
    if(n.runtime?.service_role==="server"||n.runtime?.service_role==="desktop")badges.append(node("span",n.runtime.service_role==="server"?"服务器服务":"桌面服务","node-badge"));

    const telCtrl = node("div", undefined, "node-tel-ctrl");
    telCtrl.append(node("span", isLoading ? "采样中" : (isGateway(n)||isCallback(n))&&!tel?"按需采样":fmtSampleAge(tel?.sampled_at)));
    const telBtn = node("button", undefined, "node-tel-btn" + (isLoading ? " spinning" : ""));
    telBtn.type = "button";
    telBtn.disabled = isLoading;
    telBtn.title = "刷新该节点状态";
    telBtn.innerHTML = `<svg viewBox="0 0 16 16" width="12" height="12" fill="none"><path d="M13.5 8a5.5 5.5 0 1 1-1.6-3.9M13.5 2v3h-3" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/></svg>`;
    telBtn.onclick = () => refreshNodeTelemetry(n.name);
    telCtrl.append(telBtn);
    badgeRow.append(badges, telCtrl);
    card.append(badgeRow);

    // 3. Compact 2-Row Telemetry Box (Row 1: CPU / 内存 / 硬盘; Row 2: 显卡 / 下载 / 上传)
    const mBox = node("div", undefined, "node-metrics-box");
    const mRow1 = node("div", undefined, "node-metrics-row");
    const mRow2 = node("div", undefined, "node-metrics-row sub");
    if (tel && !tel.error) {
      const cpuKnown = Number.isFinite(tel.cpu_percent);
      const cpuPct = cpuKnown ? Math.round(tel.cpu_percent) : null;
      mRow1.append(makeInlineMetric("CPU", "", cpuPct != null ? (cpuPct + "%") : "—", cpuPct, "bar-cpu", cpuPct == null));

      const memKnown = Number.isFinite(tel.mem_percent);
      const memPct = memKnown ? Math.round(tel.mem_percent)
        : (Number.isFinite(tel.memory_pressure_free) ? Math.max(0, Math.min(100, Math.round(100 - tel.memory_pressure_free))) : null);
      const memSub = tel.mem_total_mb > 0
        ? (memKnown ? (fmtCompactSize(tel.mem_used_mb) + "/" + fmtCompactSize(tel.mem_total_mb)) : fmtCompactSize(tel.mem_total_mb))
        : "";
      mRow1.append(makeInlineMetric("内存", memSub, memPct != null ? (memPct + "%") : "—", memPct, "bar-mem", memPct == null && !tel.mem_total_mb));

      const diskKnown = Number.isFinite(tel.disk_percent);
      const diskPct = diskKnown ? Math.round(tel.disk_percent) : null;
      const diskSub = tel.disk_total_gb > 0 ? (fmtCompactDisk(tel.disk_used_gb) + "/" + fmtCompactDisk(tel.disk_total_gb)) : "";
      mRow1.append(makeInlineMetric("硬盘", diskSub, diskPct != null ? (diskPct + "%") : "—", diskPct, "bar-disk", !diskKnown));

      if (tel.vram_total_mb > 0 && !tel.vram_unified && Number.isFinite(tel.vram_used_mb)) {
        const vramPct = Math.round((tel.vram_used_mb / tel.vram_total_mb) * 100);
        const gpuEl = makeInlineMetric("显存", fmtCompactSize(tel.vram_used_mb) + "/" + fmtCompactSize(tel.vram_total_mb), vramPct + "%", vramPct, "bar-gpu", false);
        if (tel.gpu_model) gpuEl.title = tel.gpu_model;
        mRow2.append(gpuEl);
      } else if (tel.vram_unified && (tel.vram_total_mb > 0 || tel.mem_total_mb > 0)) {
        const uSize = fmtCompactSize(tel.vram_total_mb > 0 ? tel.vram_total_mb : tel.mem_total_mb);
        const gpuEl = makeInlineStat("显卡", "共享 " + uSize, "stat-gpu");
        gpuEl.title = "统一内存架构（与系统共享显存）";
        mRow2.append(gpuEl);
      } else {
        mRow2.append(makeInlineStat("显卡", tel.gpu_model || "—", "muted"));
      }

      const rxKnown = Number.isFinite(tel.net_rx_bps);
      const txKnown = Number.isFinite(tel.net_tx_bps);
      mRow2.append(
        makeInlineStat("下载", rxKnown ? ("↓ " + fmtNetRate(tel.net_rx_bps)) : "—", rxKnown ? "stat-rx" : "muted"),
        makeInlineStat("上传", txKnown ? ("↑ " + fmtNetRate(tel.net_tx_bps)) : "—", txKnown ? "stat-tx" : "muted")
      );
    } else {
      const msg = isLoading ? "采集中" : "—";
      mRow1.append(
        makeInlineMetric("CPU", "", msg, null, "bar-cpu", true),
        makeInlineMetric("内存", "", msg, null, "bar-mem", true),
        makeInlineMetric("硬盘", "", msg, null, "bar-disk", true)
      );
      mRow2.append(
        makeInlineStat("显卡", msg, "muted"),
        makeInlineStat("下载", msg, "muted"),
        makeInlineStat("上传", msg, "muted")
      );
    }
    mBox.append(mRow1);
    const detail=node("details",undefined,"device-metrics-details");detail.open=deviceMetricsExpanded.has(n.name);
    detail.append(node("summary","显卡与网络"),mRow2);detail.ontoggle=()=>{if(detail.open)deviceMetricsExpanded.add(n.name);else deviceMetricsExpanded.delete(n.name)};
    mBox.append(detail);
    card.append(mBox);

    // 4. Compact Footer: Left = 直接 sudo switch | Right = 目录 / 编辑 / 移除
    const foot = node("div", undefined, "node-card-foot");
    if (me?.admin && (n.is_local || ["ssh", "reliable_ssh"].includes(n.mode))) {
      const sudoBtn = node("button", undefined, "sudo-toggle" + (n.sudo_enabled ? " on" : ""));
      sudoBtn.type = "button";
      sudoBtn.title = n.sudo_enabled ? "已开启管理员权限（点击关闭）" : "点击开启管理员权限（免密直接开，需密码时弹窗验证一次）";
      sudoBtn.append(node("i", undefined, "sudo-dot"), node("span", n.sudo_enabled ? "管理员权限 · 已开" : "管理员权限"));
      sudoBtn.disabled = sudoRequests.has(n.name);
      if (sudoBtn.disabled) sudoBtn.lastChild.textContent = "验证中…";
      sudoBtn.onclick = () => toggleNodeSudo(n, sudoBtn);
      foot.append(sudoBtn);
    } else {
      foot.append(document.createElement("span"));
    }

    const acts = node("div", undefined, "node-foot-acts");
    const dirs = node("button", "高级配置", "ag-link");
    dirs.type = "button";
    dirs.onclick = async () => { await switchActiveNode(n.name); panel("workspaces", "directories"); };
    acts.append(dirs);

    if (!n.is_local && me?.admin) {
      const editBtn = node("button", "编辑", "ag-link");
      editBtn.type = "button";
      editBtn.onclick = () => startEditNode(n);
      const delBtn = node("button", assistLabel(n)?"停止协助":"移除", "ag-link");
      delBtn.type = "button";
      delBtn.style.color = "var(--red)";
      delBtn.onclick = async () => {
        if (!confirm(assistLabel(n)?"停止协助「"+n.name+"」？将撤销执行授权，远端受控任务会尝试停止。":isGateway(n)?"断开网关「"+n.name+"」？远端网关及其终端不会被删除。":"确定移除终端「"+n.name+"」吗？")) return;
        try {
          await api("/nodes/" + encodeURIComponent(n.name), "DELETE");
          if (activeNode === n.name) await switchActiveNode("local");
          await refreshFleet(false);
          toast((assistLabel(n)?"已撤销协助授权：":"已移除节点：") + n.name);
        } catch (e) { showError(e); }
      };
      acts.append(editBtn, delBtn);
    }
    foot.append(acts);
    card.append(foot);

    if(isGateway(n)){
      const section=node("section",undefined,"gateway-group");section.dataset.gateway=n.name;section.append(card);
      const add=node("button","＋ 添加设备","primary");add.type="button";add.disabled=!n.online;add.onclick=()=>startAddChild(n);if(me?.admin)section.append(add);
      gatewayEl.append(section)
    } else listEl.append(card);
  }
}

async function refreshFleet(withTailscale = false) {
  const tasks = [api("/topology")];
  if (withTailscale && me?.admin) {
    tasks.push(api("/tailscale"));
    tasks.push(api("/ssh-hosts"));
  }
  const [nr, tr, sr] = await Promise.allSettled(tasks);
  if (nr.status === "fulfilled") {
    applyTopology(nr.value);
  }
  if (tr && tr.status === "fulfilled") { tsInfo = tr.value; renderTailscaleCard(); }
  if (sr && sr.status === "fulfilled") { sshHosts = sr.value || []; }
  populateNodeSelects();
  populateDeviceVia();
  renderSSHHostCandidates();
  renderNodesMatrix();
  if(me?.admin && currentPanel==="workspaces") await refreshPendingInvites().catch(()=>{});
}

function selectNodeMode(m) {
  nodeFormMode = m;
  const callback=m.startsWith("callback_"), setup=m==="gateway_setup", native = ["reliable_ssh","ssh"].includes(m), tunnel=m==="ssh_tunnel";
  $("node-user-field").hidden=!(native||setup||tunnel);
  $("node-password-field").hidden=!(native||setup)||!!$("node-editing-id").value;
  $("node-setup-note").hidden=!setup&&!native;
  $("node-setup-note").textContent=setup?"通过 SSH 投递引导命令；远端自动下载、启动并回连。密码只用于本次连接。":"无需安装组件。使用密码时会为设备登记独立 SSH 公钥，之后不保存密码。";
  $("node-connection-options").hidden=callback||setup;
  $("node-tags-field").hidden=callback||setup;
  for (const b of document.querySelectorAll("#node-mode-tabs .seg")) {
    b.hidden = ["reliable_ssh","ssh"].includes(b.dataset.nmode)!==native;
    b.classList.toggle("active",b.dataset.nmode===m);
  }
  $("node-ssh-row").hidden=!(native||tunnel||setup);
  $("node-ssh-target").required=native||tunnel||setup;
  $("node-ssh-advanced").hidden=!(native||tunnel||setup);
  $("node-cwd-field").hidden=!native;
  $("node-remote-port-row").hidden=!tunnel;
  $("node-url-row").hidden=native||tunnel||callback||setup;
  $("node-url").required=!native&&!tunnel&&!callback&&!setup;
  $("node-token-wrap").hidden=native||callback||setup;
  $("remote-boot-bar").hidden=native||callback||setup;
  $("remote-boot-hint").textContent=tunnel?"magterm serve --addr 127.0.0.1:"+($("node-remote-port").value||18780):"magterm serve --addr 127.0.0.1:18780";
  $("node-token").required=!native&&!callback&&!setup&&!$("node-editing-id").value;
  $("remote-boot-note").textContent=tunnel?"通过 SSH 转发，无需公开管理端口。":"仅启动回环服务；主动 HTTP/Tailnet 连接须使用已配置的私网监听或 HTTPS 代理。";
  if(!native||$("node-parent-gateway").value)$("ssh-hosts-wrap").hidden=true;
}

function resetNodeEditor() {
 clearInviteResult();
 wizardStep=1;wizardRoute="local";wizardGatewayKind="execution";wizardEditing=false;wizardBusy=false;wizardSettled=false;relayDeployFailed=false;
 $("wizard-relay-log").hidden=true;$("wizard-relay-log").replaceChildren();
 $("node-form").reset();$("device-invite-form").reset();$("wizard-relay-form").reset();$("wizard-relay-deploy-form").reset();delete $("wizard-relay-node").dataset.key;delete $("wizard-relay-node").dataset.manual;$("wizard-relay-advanced").open=false;
 $("node-editing-id").value="";$("node-parent-gateway").value="";
 $("node-name").disabled=false;$("invite-hub").value="";
 $("device-via-relay").checked=false;
 $("node-editor-title").textContent="添加设备";
 for(const id of ["node-connection-options","node-identity-options","node-ssh-advanced","invite-identity-options","device-hub-options"])$(id).open=false;
 $("node-submit-btn").textContent="连接";
 deviceRole="terminal";deviceMethod="direct";
 populateDeviceVia();$("device-via").value="";
 setDeviceChoice("terminal","direct");setWizardRoute("local");showWizardStep(1);
}
function startEditNode(n,g=null) {
  resetNodeEditor();
  $("node-editor-card").showModal();
  wizardEditing=true;$("device-direct-form").hidden=false;$("device-invite-form").hidden=true;$("wizard-relay-form").hidden=true;$("wizard-relay-deploy-form").hidden=true;
  $("device-add-choices").hidden=true;
  $("device-via-row").hidden=true;
  $("device-hub-options").hidden=true;
  $("node-parent-gateway").value=g?.name||"";
  $("node-editing-id").value = n.name;
  $("node-editor-title").textContent = (g?"编辑网关终端":isGateway(n)?"编辑网关":"编辑终端")+"："+(n.label||n.name);
  $("node-editor-hint").textContent=g?"SSH 配置以远端网关所在机器为准。":isGateway(n)?"更新网关连接方式；留空令牌则保留原令牌。":"编辑终端连接与默认目录。";
  $("node-name").value = n.name;
  $("node-name").disabled = true;
  $("node-label").value = n.label || n.name;
  $("node-tags").value = (n.tags || []).join(", ");
  $("node-ssh-target").value=n.ssh_target||"";
  $("node-ssh-port").value=n.ssh_port||0;
  $("node-ssh-identity").value=n.ssh_identity||"";
  $("node-ssh-config").value=n.ssh_config||"";
  $("node-default-cwd").value=n.default_cwd||"~";
  $("node-remote-port").value=n.remote_port||18780;
  $("node-url").value=n.url||"";
  selectNodeMode(n.mode);
  $("node-connection-options").open=!isCallback(n)&&isGateway(n);
  $("ssh-hosts-wrap").hidden=true;
  $("node-submit-btn").textContent = "保存修改";
  showWizardStep(4);
}

let relayDeployFailed=false;
let deviceRole="terminal",deviceMethod="direct",currentInvite=null,inviteTimer=null;
let wizardStep=1,wizardRoute="local",wizardGatewayKind="execution",wizardEditing=false,wizardBusy=false,wizardSettled=false,wizardAttempt=0;
const wizardDialog=$("node-editor-card");
const wizardRelayOnly=()=>["register-relay","deploy-relay"].includes(wizardRoute);
const wizardCarrier=()=>wizardRoute==="relay"||(wizardRoute==="gateway"&&$("device-via-relay").checked);
const wizardParent=()=>wizardRoute==="gateway"?$("device-via").value:"";
function validateWizardRoute(){
 if(wizardRoute==="gateway"&&!fleetNodes.some(n=>n.name===wizardParent()&&n.online&&isGateway(n)))throw Error("请选择一个在线的执行网关。");
 if(wizardCarrier()&&!configuredRelay)throw Error("请先登记一个公网中继。");
}
function wizardError(e){$("wizard-error").textContent=e?.message||String(e);$("wizard-error").hidden=false}
function clearWizardError(){$("wizard-error").hidden=true}
function wizardRouteLabel(){
 if(wizardRelayOnly())return "公网中继";
 if(wizardRoute==="gateway"){const g=fleetNodes.find(n=>n.name===wizardParent());return (g?.label||wizardParent()||"执行网关")+(wizardCarrier()?" · 经公网中继":"")}
 return wizardRoute==="relay"?"公网中继":"本机直连"
}
function showWizardStep(step){
 wizardStep=step;clearWizardError();
 const relayOnly=wizardRelayOnly(), deploy=wizardRoute==="deploy-relay", carrier=wizardCarrier();
 $("device-add-choices").hidden=wizardEditing||step>3;
 for(const el of wizardDialog.querySelectorAll("[data-wizard-step]"))el.hidden=Number(el.dataset.wizardStep)!==step;
 $("wizard-steps").hidden=wizardEditing;
 $("wizard-gateway-kind").hidden=deviceRole!=="gateway";
 for(const b of wizardDialog.querySelectorAll("[data-gateway-kind]"))b.setAttribute("aria-pressed",String(b.dataset.gatewayKind===wizardGatewayKind));
 $("wizard-route-title").textContent=relayOnly?"如何配置公网中继？":"如何连接？";
 [...$("wizard-steps").children].forEach((el,i)=>{const n=i+1;el.classList.toggle("done",n<step);if(n===step)el.setAttribute("aria-current","step");else el.removeAttribute("aria-current");el.hidden=relayOnly&&n===3});
 $("node-editor-hint").textContent=wizardEditing?"仅修改这台设备的配置。":(relayOnly?"公网中继 · "+(step>2?step-1:step)+" / 4":"第 "+step+" 步，共 5 步");
 $("wizard-back").hidden=wizardEditing||step===1||step===5;
 $("wizard-next").hidden=step>=4||wizardEditing;
 $("node-submit-btn").hidden=step!==4||(!wizardEditing&&(relayOnly||deviceMethod!=="direct"));
 $("create-invite-btn").hidden=step!==4||wizardEditing||relayOnly||deviceMethod!=="invite";
 $("wizard-relay-submit").hidden=step!==4||!relayOnly||deploy||wizardEditing;
 $("wizard-relay-deploy-submit").hidden=step!==4||!deploy||wizardEditing;
 $("wizard-done").hidden=step!==5||!wizardSettled;
 $("wizard-relay-retry").hidden=step!==5||!relayDeployFailed;
 $("wizard-relay-log").hidden=step!==5||!deploy||!$("wizard-relay-log").childElementCount;
 $("cancel-node-edit").hidden=step===5&&wizardSettled;
 $("cancel-node-edit").disabled=wizardBusy;
 $("wizard-close").disabled=wizardBusy;
 $("cancel-node-edit").textContent=currentInvite?"取消邀请":"取消";
 $("wizard-context").hidden=wizardEditing;
 $("wizard-context").textContent=relayOnly?(deploy?"网关 · 主动部署公网中继":"网关 · 登记已有公网中继"):(deviceRole==="gateway"?"网关":"终端")+"  /  "+wizardRouteLabel()+"  /  "+(deviceMethod==="direct"?"主动连接":"邀请回连");
 if(!wizardEditing){
  $("device-direct-form").hidden=relayOnly||deviceMethod!=="direct";
  $("device-invite-form").hidden=relayOnly||deviceMethod!=="invite";
  $("wizard-relay-form").hidden=!relayOnly||deploy;
  $("wizard-relay-deploy-form").hidden=!deploy;
  if(deploy)populateRelayHosts();
  $("device-hub-options").hidden=relayOnly||carrier||!(deviceMethod==="invite"||deviceRole==="gateway");
  $("device-via-row").hidden=wizardRoute!=="gateway";
  $("wizard-relay-summary").hidden=!carrier;
  $("wizard-relay-summary").textContent=configuredRelay?"已配置中继："+configuredRelay.split("#")[0]:"尚未登记公网中继。请先添加网关 → 公网中继 → 主动部署。";
  $("wizard-method-note").textContent=carrier?"公网中继不能主动访问目标设备，只支持邀请回连。":deviceRole==="gateway"?"主动连接会通过 SSH 自动部署 Magterm 并建立回连。":"主动连接不需要在终端安装 Magterm。";
 }
 $("wizard-body").scrollTop=0;
}
function setWizardRoute(route){
 if(deviceRole==="gateway"&&wizardGatewayKind==="relay"){if(!["register-relay","deploy-relay"].includes(route))route="deploy-relay"}
 else if(["register-relay","deploy-relay"].includes(route)||(deviceRole==="gateway"&&route==="gateway"))route="local";
 if(wizardRoute!==route){$("wizard-relay-password").value="";$("node-ssh-password").value="";$("invite-hub").value="";$("device-via-relay").checked=false}
 wizardRoute=route;
 for(const b of wizardDialog.querySelectorAll("[data-device-route]")){b.hidden=wizardRelayOnly()?!["register-relay","deploy-relay"].includes(b.dataset.deviceRoute):["register-relay","deploy-relay"].includes(b.dataset.deviceRoute)||(b.dataset.deviceRoute==="gateway"&&deviceRole==="gateway");b.setAttribute("aria-pressed",String(b.dataset.deviceRoute===route))}
 setDeviceVia(route==="gateway"?$("device-via").value:"");
 if(wizardCarrier())setDeviceChoice(deviceRole,"invite");
 const b=wizardDialog.querySelector('[data-device-method="direct"]');b.disabled=wizardCarrier();b.title=b.disabled?"公网中继不能主动 SSH":"";
 showWizardStep(wizardStep);
}
function openDeviceWizard(parent=""){
 if(wizardDialog.open)return;
 resetNodeEditor();
 wizardDialog.showModal();
 if(parent){wizardRoute="gateway";populateDeviceVia();$("device-via").value=parent;setWizardRoute("gateway");showWizardStep(3)}
 else showWizardStep(1);
}
function closeDeviceWizard(){
 wizardAttempt++;
 if(wizardDialog.open)wizardDialog.close();
 resetNodeEditor();
}
function finishWizard(v,parent="",label="设备"){
 const route=parent?parent+"/"+v.name:v.name;
 if(v.online){
  closeDeviceWizard();deviceSelection=route;renderNodesMatrix();toast("设备已连接："+(v.label||label));return;
 }
 wizardSettled=true;
 $("wizard-progress").hidden=false;$("wizard-progress").classList.add("settled");
 $("wizard-progress-title").textContent=v.state==="waiting"?"已发送部署命令，等待设备回连":"设备已保存，当前未连接";
 $("wizard-progress-note").textContent=v.message||"可在设备列表查看状态，连接恢复后会自动更新。";
 $("invite-result").hidden=true;
 showWizardStep(5);
}
function wizardProgress(title,note){
 wizardBusy=true;wizardSettled=false;relayDeployFailed=false;
 $("wizard-relay-log").replaceChildren();$("wizard-relay-log").hidden=true;
 $("wizard-progress").hidden=false;$("wizard-progress").classList.remove("settled");
 $("wizard-progress-title").textContent=title;$("wizard-progress-note").textContent=note;
 showWizardStep(5);
}
$("open-add-node").onclick=()=>{panel("workspaces");openDeviceWizard()};
$("wizard-back").onclick=()=>showWizardStep(wizardStep===4&&wizardRelayOnly()?2:wizardStep-1);
$("wizard-next").onclick=()=>{
 if(wizardStep===2){
  try{validateWizardRoute()}catch(e){wizardError(e);return}
  if(wizardRelayOnly()){if(wizardRoute==="register-relay"&&!$("wizard-relay-url").value)$("wizard-relay-url").value=configuredRelay;showWizardStep(4);return}
 }
 showWizardStep(wizardStep+1);
};
for(const b of wizardDialog.querySelectorAll("[data-device-route]"))b.onclick=()=>setWizardRoute(b.dataset.deviceRoute);
$("device-via-relay").onchange=()=>setWizardRoute(wizardRoute);
$("wizard-done").onclick=closeDeviceWizard;
$("wizard-close").onclick=()=>cancelDeviceWizard();
wizardDialog.addEventListener("cancel",e=>{e.preventDefault();cancelDeviceWizard()});
async function cancelDeviceWizard(){
 if(wizardBusy)return;
 if(!currentInvite){closeDeviceWizard();return}
 const inv=currentInvite;
 if(inv.invalid){closeDeviceWizard();return}
 if(!inv.code){
  closeDeviceWizard();deviceSelection=inv.parent||"local";renderNodesMatrix();toast("请在待连接列表确认该邀请，再选择撤销。");await refreshPendingInvites().catch(()=>{});return
 }
 wizardBusy=true;showWizardStep(5);
 try{
  const res=await api(inviteEndpoint(inv.parent)+"/"+encodeURIComponent(inv.name),"DELETE",inv.code?{code:inv.code}:undefined);
  closeDeviceWizard();
  toast(res.registered?"设备已登记，无法取消邀请；已保留设备。":res.registered===false?"邀请已取消，原命令失效。":"已请求撤销待登记邀请；已登记设备会保留。");
  await refreshFleet(false);
 }catch(e){wizardError(e)}
 finally{wizardBusy=false;if(wizardDialog.open){$("cancel-node-edit").disabled=false;$("wizard-close").disabled=false}}
}
function inviteEndpoint(parent){return parent?"/nodes/"+encodeURIComponent(parent)+"/invites":"/device-invites"}
function populateRelayHosts(){
 const select=$("wizard-relay-node"),prev=select.value;
 const hosts=fleetNodes.filter(n=>["ssh","reliable_ssh"].includes(n.mode)&&n.runtime?.os==="linux");
 const key=JSON.stringify(hosts.map(n=>[n.name,n.label,n.online]));
 if(select.dataset.key!==key||!select.options.length){
  select.dataset.key=key;select.replaceChildren();
  for(const n of hosts){const o=new Option((n.label||n.name)+(n.online?"":" · 离线"),n.name);o.disabled=!n.online;select.add(o)}
  select.add(new Option("输入其他 SSH 服务器",""));
  if([...select.options].some(o=>o.value===prev&&!o.disabled)&&prev)select.value=prev;
  else select.value=select.dataset.manual==="1"?"":(hosts.find(n=>n.online)?.name||"");
 }
 const manual=!select.value;
 $("wizard-relay-new-host").hidden=!manual;
 $("wizard-relay-ssh-port-row").hidden=!manual;
 $("wizard-relay-ssh").required=manual;
 if(!manual)$("wizard-relay-password").value="";
}
$("wizard-relay-node").onchange=()=>{const manual=!$("wizard-relay-node").value;$("wizard-relay-node").dataset.manual=manual?"1":"0";$("wizard-relay-new-host").hidden=!manual;$("wizard-relay-ssh-port-row").hidden=!manual;$("wizard-relay-ssh").required=manual;$("wizard-relay-password").value="";};
const relayStageLabels={resolve:"解析服务器与公网地址",connecting:"连接可信 SSH 服务器",ssh:"SSH 已连接，检查系统及权限",environment:"确认系统环境与端口",reuse:"复用已有中继服务",cache:"复用已验证的本机制品缓存",local_download:"本机下载正式发行制品",local_verify:"本机验证发行签名与校验和",transfer:"通过可信 SSH 传输制品",upload:"服务器接收制品",remote_fallback:"本机下载失败，尝试远端下载",download:"服务器下载正式发行制品",verify:"校验签名、校验和与 HTTPS 能力",install:"安装独立中继二进制",service:"启动 systemd 后台服务",identity:"获取可信 HTTPS 公钥",public:"验证公网连通性与 HTTPS 身份",register:"保存中继配置",done:"部署并登记成功"};
let relayStageRow=null,relayStageStart=0;
function relayStage(stage){
 const label=relayStageLabels[stage];if(!label)return;
 if(relayStageRow){relayStageRow.dataset.state=stage==="remote_fallback"?"failed":"ok";relayStageRow.lastChild.textContent=((performance.now()-relayStageStart)/1000).toFixed(1)+"s";if(stage==="remote_fallback")relayStageRow.firstChild.textContent="!"}
 const row=node("li",undefined,"relay-log-row");
 row.dataset.state=stage==="done"?"ok":"running";
 row.append(node("span",stage==="done"?"✓":"›","relay-log-icon"),node("span",label),node("span",stage==="done"?"完成":"进行中","relay-log-time"));
 $("wizard-relay-log").hidden=false;$("wizard-relay-log").append(row);
 relayStageRow=row;relayStageStart=performance.now();
 for(const r of $("wizard-relay-log").querySelectorAll('[data-state="ok"] .relay-log-icon'))r.textContent="✓";
}
async function streamRelayDeploy(body){
 const requestToken=token;
 const response=await fetch("/api/v1/device-relay/deploy",{method:"POST",headers:{Authorization:"Bearer "+requestToken,"Content-Type":"application/json",Accept:"application/x-ndjson"},body:JSON.stringify(body)});
 if(!response.ok){const v=await response.json();if(response.status===401&&token===requestToken)logout();throw Error(v.error||("HTTP "+response.status))}
 if(!response.headers.get("content-type")?.includes("application/x-ndjson"))throw Error("当前服务不支持部署回执，请先更新 Magterm。");
 const reader=response.body.getReader(),decoder=new TextDecoder();let buffer="",result=null;
 try{
  for(;;){
   const {value,done}=await reader.read();
   buffer+=decoder.decode(value||new Uint8Array(),{stream:!done});
   const lines=buffer.split("\n");buffer=lines.pop();
   if(done&&buffer.trim())lines.push(buffer);
   for(const line of lines){if(!line.trim())continue;const event=JSON.parse(line);
    if(event.stage)relayStage(event.stage);
    if(event.error)throw Error(event.error);
    if(event.online===true&&typeof event.address==="string"&&event.address)result=event;
   }
   if(done)break;
  }
 }finally{await reader.cancel().catch(()=>{})}
 if(!result)throw Error("未收到最终登记回执，请检查中继状态或重试。");
 return result;
}
$("wizard-relay-retry").onclick=()=>{relayDeployFailed=false;wizardSettled=false;showWizardStep(4)};
$("wizard-relay-deploy-form").onsubmit=async e=>{
 e.preventDefault();if(wizardBusy)return;
 const owner=$("wizard-relay-node").value;
 const body={node:owner,ssh_target:owner?"":$("wizard-relay-ssh").value.trim(),ssh_port:owner?0:Number($("wizard-relay-ssh-port").value||0),password:owner?"":$("wizard-relay-password").value,host:$("wizard-relay-host").value.trim(),port:Number($("wizard-relay-port").value||18444)};
 $("wizard-relay-password").value="";
 wizardProgress("正在部署公网中继…","下方步骤来自 SSH 与本机的真实回执。");
 relayStageRow=null;
 try{
  const v=await streamRelayDeploy(body);
  selectRegisteredRelay(v.address);wizardBusy=false;wizardSettled=true;
  $("wizard-progress").classList.add("settled");$("wizard-progress-title").textContent="公网中继已连接";
  $("wizard-progress-note").textContent=v.address.split("#")[0];
  showWizardStep(5);await refreshFleet(false);
 }catch(e){
  wizardBusy=false;wizardSettled=true;relayDeployFailed=true;
  if(relayStageRow){relayStageRow.dataset.state="failed";relayStageRow.firstChild.textContent="!";relayStageRow.lastChild.textContent="未确认完成"}
  $("wizard-progress").classList.add("settled");$("wizard-progress-title").textContent="部署未完成";$("wizard-progress-note").textContent="保留已确认步骤，可返回配置重试。";
  showWizardStep(5);wizardError(e);
 }finally{wizardBusy=false;body.password=""}
};
$("wizard-relay-form").onsubmit=async e=>{
 e.preventDefault();if(wizardBusy)return;
 wizardProgress("正在验证中继…","检查公网入口是否为可达的 Magterm 中继。");
 try{
  const v=await api("/device-relay","PUT",{address:$("wizard-relay-url").value.trim()});
  selectRegisteredRelay(v.address);closeDeviceWizard();await refreshFleet(false);toast("公网中继已登记");
 }catch(e){wizardBusy=false;showWizardStep(4);wizardError(e)}
 finally{wizardBusy=false}
};
function generatedDeviceName(label,target=""){
 const slug=String(label||target).toLowerCase().replace(/[^a-z0-9_-]+/g,"-").replace(/^[^a-z0-9]+|[-_]+$/g,"").slice(0,40);
 const base=slug||"device-"+Math.random().toString(36).slice(2,10);
 return fleetNodes.some(n=>n.name===base)?base+"-"+Math.random().toString(36).slice(2,8):base;
}
function clearInviteResult(){
  if(inviteTimer){clearInterval(inviteTimer);inviteTimer=null}
  currentInvite=null;renderInviteCredential(null);$("invite-result").hidden=true;
}
function populateDeviceVia(){
 const select=$("device-via"),prev=select.value;
 const gs=fleetNodes.filter(isGateway);
 const key=JSON.stringify(gs.map(n=>[n.name,n.label,n.online]));
 if(select.dataset.key===key)return;
 select.dataset.key=key;select.replaceChildren(new Option("请选择网关",""));
 for(const g of gs){const o=new Option((g.label||g.name)+(g.online?"":" · 离线"),g.name);o.disabled=!g.online;select.add(o)}
 if([...select.options].some(o=>o.value===prev))select.value=prev;
}
function setDeviceVia(name){
 $("node-parent-gateway").value=name;
 const gateway=fleetNodes.find(n=>n.name===name);
 $("device-via-hint").textContent=gateway?"由「"+(gateway.label||name)+"」管理目标终端。":"选择目标设备所在网络的执行网关。";
 renderSSHHostCandidates();
}
$("device-via").onchange=()=>{$("node-ssh-password").value="";$("invite-hub").value="";setDeviceVia(wizardParent());showWizardStep(wizardStep)};
async function refreshRelaySettings(){
 if(!me?.admin)return;
 const v=await api("/device-relay");
 $("relay-setting-url").value=v.address||"";
 $("relay-setting-status").textContent=v.address?(v.online?"网关可达":"网关不可达"):"未配置";
}
$("relay-setting-form").onsubmit=async e=>{e.preventDefault();try{await api("/device-relay","PUT",{address:$("relay-setting-url").value.trim()});await refreshRelaySettings();await refreshFleet(false);toast("跨网网关设置已保存")}catch(e){showError(e)}};
$("relay-setting-clear").onclick=async()=>{try{await api("/device-relay","PUT",{address:""});await refreshRelaySettings();await refreshFleet(false)}catch(e){showError(e)}};
function renderDeviceIngress(v){
 $("device-ingress-badge").textContent=v.online?"· 本机可达":"· 未就绪";
 $("device-ingress-status").textContent=(v.address?v.address+" · ":"")+(v.source==="saved"?"已保存 · ":"")+(v.online?"本机探测 "+v.latency_ms+"ms；远端连通性以接入时验证为准。":v.error||"未配置");
}
async function refreshDeviceIngress(){
 if(!me?.admin)return;
 if(wizardParent()){$("device-ingress-badge").textContent="";$("device-ingress-status").textContent="默认使用所选网关的回连入口；可填写该网关的可达 HTTPS 地址。";return}
 try{renderDeviceIngress(await api("/device-ingress"))}catch(e){$("device-ingress-status").textContent=e.message}
}
$("device-hub-options").ontoggle=()=>{if($("device-hub-options").open)refreshDeviceIngress()};
function inviteLifetimePolicy(){
 if(deviceRole==="gateway")return {};
 const mode=$("invite-lifetime").value;
 if(mode==="persistent")return {};
 if(mode==="once")return {lifetime:mode,duration_sec:0};
 const sec=mode==="custom"?Number($("invite-hours").value)*3600:Number(mode);
 if(!Number.isInteger(sec)||sec<60||sec>86400)throw Error("请选择 1–24 小时的协助时间");
 return {lifetime:"timed",duration_sec:sec};
}
function renderInviteLifetime(){
 const gateway=deviceRole==="gateway", mode=gateway?"persistent":$("invite-lifetime").value;
 $("invite-lifetime-options").hidden=gateway;
 $("invite-custom-duration").hidden=mode!=="custom";$("invite-hours").disabled=mode!=="custom";
 $("invite-install-policy").textContent=mode==="persistent"?"按需安装":"不持久安装";
 $("invite-autostart-policy").textContent=mode==="persistent"?"目标明确授权后启用":"关闭";
 $("invite-lifetime-note").textContent=gateway?"执行网关使用长期连接；下属终端可选择临时协助。":mode==="persistent"?"长期连接允许断线恢复；自启动需要目标明确授权。":mode==="once"?"单次前台协助，最长 8 小时。双方可停止。": "从目标启动协助起计时，到期自动停止；双方可提前结束。";
}
$("invite-lifetime").onchange=renderInviteLifetime;
function setDeviceChoice(role,method){
 if(deviceMethod!==method){
  if(method==="invite"){$("invite-label").value=$("node-label").value;$("invite-name").value=$("node-name").value;$("node-ssh-password").value=""}
  else{$("node-label").value=$("invite-label").value;$("node-name").value=$("invite-name").value}
 }
 deviceRole=role;deviceMethod=method;renderInviteLifetime();
 for(const b of wizardDialog.querySelectorAll("[data-device-role]"))b.setAttribute("aria-pressed",String(b.dataset.deviceRole===role));
 for(const b of wizardDialog.querySelectorAll("[data-device-method]"))b.setAttribute("aria-pressed",String(b.dataset.deviceMethod===method));
 if(method==="direct"){
  selectNodeMode(role==="terminal"?"reliable_ssh":"gateway_setup");
  $("node-connection-options").open=false;
 }
 setDeviceVia(wizardParent());
}
for(const b of wizardDialog.querySelectorAll("[data-device-role]"))b.onclick=()=>{setDeviceChoice(b.dataset.deviceRole,deviceMethod);setWizardRoute(wizardRoute)};
for(const b of wizardDialog.querySelectorAll("[data-gateway-kind]"))b.onclick=()=>{wizardGatewayKind=b.dataset.gatewayKind;setWizardRoute(wizardRoute)};
for(const b of wizardDialog.querySelectorAll("[data-device-method]"))b.onclick=()=>{setDeviceChoice(deviceRole,b.dataset.deviceMethod);showWizardStep(wizardStep)};
function shellArg(s){return "'"+String(s).replace(/'/g,"'\"'\"'")+"'"}
function updateInviteCountdown(){
 const inv=currentInvite;if(!inv||inv.invalid||inv.registered||!inv.code)return;
 const seconds=Math.max(0,Math.ceil((inv.expires-Date.now())/1000));
 if(!seconds){
  renderInviteCredential(null);
  $("invite-result-title").textContent="邀请有效期已结束";
  $("invite-result-status").textContent="正在确认设备是否已登记。";
 }else if(!inv.unconfirmed)$("invite-result-status").textContent="剩余 "+Math.floor(seconds/60)+":"+String(seconds%60).padStart(2,"0")+" · 等待目标确认邀请";
}
function invalidateWizardInvite(inv,reason){
 inv.invalid=true;
 $("invite-result-title").textContent=reason;
 $("invite-result-status").textContent="请关闭窗口，再从设备列表确认或重新生成邀请。";
 renderInviteCredential(null);
 $("cancel-node-edit").textContent="关闭";
 if(inviteTimer){clearInterval(inviteTimer);inviteTimer=null}
}
async function refreshPendingRevocations(){
 const box=$("pending-revocations");
 try{
  const data=await api("/relay-revocations");
  box.replaceChildren();box.hidden=!data.total;
  if(!data.total)return;
  box.append(node("div","已撤销本地授权 · "+data.total+" 个远端确认待处理","device-section-head"));
  for(const v of data.items){
   const r=node("div",undefined,"device-pending-row"),w=node("div",undefined,"who");
   w.append(node("b",v.name),node("div","等待远端确认 · 已尝试 "+v.attempts+" 次","ag-ver"));r.append(w);box.append(r)
  }
  if(data.total>data.items.length)box.append(node("div","仅显示最近 "+data.items.length+" 项","ag-ver"));
 }catch(e){
  box.replaceChildren(node("div","远端撤销确认状态暂不可用；不代表已完成","ag-ver"));box.hidden=false
 }
}
async function refreshPendingInvites(){
 void refreshPendingRevocations();
 const active=currentInvite;
 const parent=active?active.parent:(fleetNodes.some(n=>n.name===deviceSelection&&isGateway(n)&&n.online)?deviceSelection:"");
 const endpoint=inviteEndpoint(parent);
 const data=await api(endpoint);if(active!==currentInvite)return;
 const box=$("pending-invites");
 box.replaceChildren();box.hidden=!data.length;
 if(data.length)box.append(node("div","待连接 · "+data.length,"device-section-head"));
 for(const v of data){
  const r=node("div",undefined,"device-pending-row"),w=node("div",undefined,"who");
  w.append(node("b",v.label),node("div",(assistLabel(v)||(v.role==="gateway"?"网关":"终端"))+" · 等待回连 · "+new Date(v.expires).toLocaleTimeString()+" 过期","ag-ver"));
  const del=node("button","撤销","ag-link");del.type="button";del.onclick=async()=>{try{if(currentInvite?.name===v.name&&currentInvite.parent===parent){await cancelDeviceWizard();return}const result=await api(endpoint+"/"+encodeURIComponent(v.name),"DELETE");toast(result.registered?"设备已登记，已保留":"邀请已撤销");await refreshPendingInvites()}catch(e){showError(e)}};
  r.append(w,del);box.append(r);
 }
 if(!active||active!==currentInvite||wizardBusy||active.invalid)return;
 const seen=[...fleetNodes,...routedDevices].find(n=>n.name===(parent?parent+"/"+active.name:active.name)&&isCallback(n));
 if(seen){
  if(seen.online){closeDeviceWizard();deviceSelection=seen.name;renderNodesMatrix();toast("设备已连接："+seen.label);return}
  active.registered=true;
  $("cancel-node-edit").textContent="关闭";
  $("invite-result-title").textContent="设备已登记，等待在线";
  $("invite-result-status").textContent="目标服务启动后将自动连接。";
  renderInviteCredential(null);
 }else{
  const pending=data.find(v=>v.name===active.name);
  if(pending&&active.revision&&pending.revision&&active.revision!==pending.revision){
   invalidateWizardInvite(active,"邀请已被重新生成");return;
  }
  if(!pending&&Date.now()>=active.expires){invalidateWizardInvite(active,"邀请已过期或撤销");return;}
  if(!pending){
   active.unconfirmed=true;
   renderInviteCredential(null);
   $("invite-result-title").textContent="邀请已消费或撤销";
   $("invite-result-status").textContent="正在确认设备登记状态。";
   return;
  }
  if(active.unconfirmed&&Date.now()<active.expires){active.unconfirmed=false;$("invite-result-title").textContent="等待设备回连";renderInviteCredential(active)}
  updateInviteCountdown();
 }
}
$("device-invite-form").onsubmit=async e=>{
 e.preventDefault();if(wizardBusy)return;
 try{validateWizardRoute()}catch(e){wizardError(e);return}
 const parent=wizardParent(),endpoint=inviteEndpoint(parent);
 const hub=wizardCarrier()?"":$("invite-hub").value.trim().replace(/\/$/,"");
 let lifetime;try{lifetime=inviteLifetimePolicy()}catch(e){wizardError(e);return}
 const payload={...lifetime,name:$("invite-name").value.trim()||generatedDeviceName($("invite-label").value),label:$("invite-label").value.trim(),role:deviceRole,hub,transport:wizardCarrier()?"relay":"direct",relayaddr:wizardCarrier()?configuredRelay:""};
 if(!payload.label){wizardError("请输入设备名称");return}
 wizardProgress("正在生成邀请…","创建十分钟有效的一次性连接凭证。");
 const attempt=++wizardAttempt;
 try{
  const v=await api(endpoint,"POST",payload);
  if(attempt!==wizardAttempt)return;
  clearInviteResult();currentInvite={...v,parent};wizardBusy=false;
  $("wizard-progress").hidden=true;
  $("invite-result-title").textContent="等待设备回连";
  $("invite-result-status").textContent="有效至 "+new Date(v.expires).toLocaleTimeString();
  renderInviteCredential(v);$("invite-result").hidden=false;
  showWizardStep(5);
  let busy=false;inviteTimer=setInterval(async()=>{updateInviteCountdown();if(busy||!me?.admin||!currentInvite)return;busy=true;try{await refreshFleet(false)}catch{}finally{busy=false}},1000);
  await refreshPendingInvites();
 }catch(e){if(attempt!==wizardAttempt)return;wizardBusy=false;if(currentInvite){wizardError(e)}else if(!e.status){currentInvite={name:payload.name,parent,expires:Date.now()+600000};$("invite-result").hidden=true;$("wizard-progress-title").textContent="邀请结果未知";$("wizard-progress-note").textContent="服务请求没有返回结果。关闭后请在待连接列表中核对可能已创建的邀请。";$("wizard-progress").classList.add("settled");showWizardStep(5);wizardError(e)}else{showWizardStep(4);wizardError(e)}}
};
function renderInviteCredential(v){
 const modern=!!v?.invitation;
 $("invite-command").textContent=v?(v.invitation||v.command||""):"";
 $("copy-invite-command").hidden=!v;
 $("copy-invite-command").textContent=modern?"复制邀请":"复制命令";
 $("invite-help").textContent=modern?(v.lifetime==="once"||v.lifetime==="timed"?"将邀请交给目标设备。已有 Magterm 可执行 magterm join --invite TOKEN（不要加后台参数）；没有则使用下方自动引导命令。Ctrl+C 或停止协助可结束；邀请十分钟有效。":"将邀请交给目标设备。已有 Magterm 可执行 magterm join --invite TOKEN --background；目标明确授权后可使用 --autostart。邀请十分钟有效。"):"请在目标设备终端执行完整命令。邀请码十分钟有效、仅可登记一次。";
 $("invite-bootstrap-options").hidden=!modern||!v?.command;
 $("invite-bootstrap-options").open=false;
 $("invite-bootstrap-command").textContent=modern?(v.command||""):"";
}
$("copy-invite-command").onclick=async()=>{try{await navigator.clipboard.writeText($("invite-command").textContent);toast("已复制邀请")}catch(e){wizardError(e)}};
$("copy-invite-bootstrap").onclick=async()=>{try{await navigator.clipboard.writeText($("invite-bootstrap-command").textContent);toast("已复制引导命令")}catch(e){wizardError(e)}};
$("cancel-node-edit").onclick=cancelDeviceWizard;
$("node-remote-port").oninput=()=>{if(nodeFormMode==="ssh_tunnel")selectNodeMode("ssh_tunnel")};
$("refresh-nodes-btn").onclick = () => refreshFleet(true).then(()=>toast("已刷新设备状态")).catch(showError);
for (const b of document.querySelectorAll("#node-mode-tabs .seg")) b.onclick = () => selectNodeMode(b.dataset.nmode);

$("copy-remote-boot").onclick = async () => {
  try { await navigator.clipboard.writeText($("remote-boot-hint").textContent); toast("已复制远端启动命令"); } catch {}
};
$("copy-remote-token").onclick = async()=>{try{await navigator.clipboard.writeText("magterm token");toast("已复制取令牌命令")}catch(e){showError(e)}};
$("copy-serve-cmd").onclick = async () => {
  const port = tsInfo?.scoped_mcp_port || me?.scoped_mcp_port || 18781;
  try { await navigator.clipboard.writeText(tsInfo?.serve_command || ("tailscale serve --bg http://127.0.0.1:" + port)); toast("已复制 Serve 命令"); } catch {}
};
$("copy-funnel-cmd").onclick = async () => {
  try { await navigator.clipboard.writeText($("ts-funnel-cmd").textContent); toast("已复制 Funnel 命令"); } catch {}
};
$("copy-aperture-btn").onclick = async () => {
  try { await navigator.clipboard.writeText($("ts-aperture-pre").textContent); toast("已复制 Aperture 配置"); } catch {}
};

$("node-form").onsubmit = async e => {
  e.preventDefault();
  if(wizardBusy)return;clearWizardError();
  const btn = $("node-submit-btn");
  btn.disabled = true;
  const editing = $("node-editing-id").value;
  const setup=nodeFormMode==="gateway_setup";
  const isNativeSSH = nodeFormMode === "reliable_ssh" || nodeFormMode === "ssh";
  if(!editing){try{validateWizardRoute()}catch(e){btn.disabled=false;wizardError(e);return}}
  const parent = editing?$("node-parent-gateway").value:wizardParent();
  const payload = {
    name: (editing || $("node-name").value).trim()||generatedDeviceName($("node-label").value,$("node-ssh-target").value),
    label: $("node-label").value.trim(),
    mode: nodeFormMode,
    tags: $("node-tags").value.split(",").map(x => x.trim()).filter(Boolean)
  };
  if (isNativeSSH || nodeFormMode==="ssh_tunnel"||setup) {
    const host=$("node-ssh-target").value.trim(),user=$("node-ssh-user").value.trim();
    payload.ssh_target = user&&!host.includes("@")?user+"@"+host:host;
    payload.ssh_port = Number($("node-ssh-port").value) || 0;
    payload.ssh_identity=$("node-ssh-identity").value.trim();
    payload.ssh_config=$("node-ssh-config").value.trim();
    if(isNativeSSH)payload.default_cwd = $("node-default-cwd").value.trim() || "~";
    else if(!setup)payload.remote_port=Number($("node-remote-port").value)||18780;
  }
  if(!isNativeSSH&&!setup&&!nodeFormMode.startsWith("callback_")){
    if(nodeFormMode!=="ssh_tunnel")payload.url=$("node-url").value.trim();
    payload.token=$("node-token").value.trim();
  }
  if(!payload.label){btn.disabled=false;wizardError("请输入设备名称");return}
  if(!editing)$("node-name").value=payload.name;
  if(!editing)wizardProgress(setup?"正在部署网关…":"正在连接设备…","正在验证目标身份与连接状态，请勿重复提交。");else{wizardBusy=true;$("cancel-node-edit").disabled=true;$("wizard-close").disabled=true}
  try {
    const path=parent?gatewayPath(parent):"/nodes";
    let v;
    if(!editing&&(setup||isNativeSSH)){
      const endpoint=parent?"/nodes/"+encodeURIComponent(parent)+"/device-setup":"/device-setup";
      const password=$("node-ssh-password").value;
      $("node-ssh-password").value="";
      btn.textContent=setup?"正在远端部署…":"正在连接…";
      v=await api(endpoint,"POST",{...payload,role:setup?"gateway":"terminal",password,hub:setup?$("invite-hub").value.trim():"",transport:"direct"});
    }else v=await api(path+(editing?"/"+encodeURIComponent(editing):""),editing?"PATCH":"POST",payload);
    if(parent){await loadGatewayChildren(parent)}else await refreshFleet(false);
    wizardBusy=false;
    if(editing){closeDeviceWizard();toast("已保存设备修改");}
    else finishWizard(v,parent,payload.label);
  } catch (err) { wizardBusy=false;showWizardStep(4);wizardError(err); } finally { wizardBusy=false;btn.disabled = false;btn.textContent=editing&&wizardDialog.open?"保存修改":"连接"; }
};

/* ==================== WORKSPACE ROWS (MAGPIE STYLE) ==================== */
async function toggleWorkspaceShell(w) {
  try {
    await api(nodePath("/workspaces/" + encodeURIComponent(w.name)), "PATCH", {
      root: w.root,
      shell: !w.shell,
      programs: w.programs || []
    });
    toast((!w.shell ? "已开启完整原生 Shell：" : "已切换为白名单模式：") + w.name);
    await refresh(true);
  } catch (e) { showError(e); }
}

async function startNewSession(mode = "pty", wsName = "") {
  clearError();
  const targetWs = wsName || $("workspace").value || workspaces.find(w => w.shell)?.name || workspaces[0]?.name;
  if (!targetWs) { showError(new Error("没有可用的工作区目录")); return; }
  try {
    const res = await api(nodePath("/sessions"), "POST", { workspace: targetWs, mode: mode === "pty" ? "pty" : "stream", cols: 120, rows: 36 });
    toast("已开启持久 " + (mode === "pty" ? "PTY 终端" : "Pipe 会话") + " @" + activeNode);
    await refresh();
    await openJob((res.job || res.session || res).id);
  } catch (e) { showError(e); }
}

$("quick-new-pty").onclick = () => startNewSession("pty");
$("new-pty-session").onclick = () => startNewSession("pty");
$("new-pipe-session").onclick = () => startNewSession("stream");

function renderWorkspaces() {
  fillSelect($("workspace"));
  if (activeNode === "local") {
    fillSelect($("client-workspace"));
    fillSelect($("edit-client-workspace"));
  }
  fillSelect($("job-ws-filter"), "全部目录");
  policy();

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
    const st = node("div", undefined, "ag-st " + (w.shell ? "on" : "wait"));
    st.append(
      node("i", undefined, "ag-dot"),
      node("span", w.shell ? "已授予完整登录 Shell 与 PTY 权限" : ("仅白名单程序: " + ((w.programs || []).join(", ") || "无")), "ag-st-t")
    );
    who.append(tLine, st);
    row.append(who);

    if (w.shell) {
      const ptyBtn = node("button", "开启终端", "secondary");
      ptyBtn.type = "button";
      ptyBtn.onclick = () => startNewSession("pty", w.name);
      row.append(ptyBtn);
    }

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
      row.append(editBtn, delBtn, makeSwitch(!!w.shell, "完整 Shell 权限", () => toggleWorkspaceShell(w)));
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
  $("ws-programs").value = (w.programs || []).join(", ");
  $("ws-shell").checked = !!w.shell;
  $("ws-submit-btn").textContent = "保存修改";
}

function resetWorkspaceEditor() {
  $("ws-editing-name").value = "";
  $("ws-form-title").textContent = "添加工作区目录";
  $("ws-name").disabled = false;
  $("workspace-form").reset();
  $("ws-shell").checked = true;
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
    root: $("ws-root").value.trim(),
    shell: $("ws-shell").checked,
    programs: $("ws-programs").value.split(",").map(x => x.trim()).filter(Boolean)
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

function renderJobs() {
  const activeJobs = jobs.filter(active);
  const activeSessions = activeJobs.filter(j => j.persistent);
 const rpcActive=activeJobs.filter(j=>j.mode==="mcp").length;
  $("stat-active").textContent = activeJobs.length;
  $("slot-label").textContent = (activeJobs.length-rpcActive)+" / 16 · MCP "+rpcActive+" / 16";
  $("stat-active-sub").textContent = activeSessions.length + " 个持久会话 · " + (activeJobs.length - activeSessions.length) + " 个运行中任务";
  $("badge-jobs").textContent = activeJobs.length || jobs.length;

  const feed = $("recent-feed");
  feed.replaceChildren();
  for (const j of jobs.slice(0, 5)) {
    const r = node("div", undefined, "row");
    r.style.cursor = "pointer";
    const who = node("div", undefined, "who");
    const dur = formatDuration((active(j) ? Date.now() : j.updated) - j.created);
    who.append(
      node("span", commandLabel(j), "name"),
      node("div", (j.mode==="mcp"?(j.node+" · "+j.actor):(j.cwd || j.spec.workspace)) + (j.pid ? " · PID " + j.pid : "") + (dur ? " · " + dur : ""), "ag-ver")
    );
    const stText = active(j) && j.persistent ? "会话在线" : stateLabel(j.state);
    r.append(who, node("span", stText, "tag " + j.state));
    r.onclick = () => openJob(j.id);
    feed.append(r);
  }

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

  const jobList = $("job-list");
  jobList.replaceChildren();
  $("jobs-empty").hidden = filtered.length > 0;
  for (const j of filtered) {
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
    stMsg += " · " + (j.mode==="mcp"?(j.node+" · "+j.actor):(j.cwd || j.spec.workspace)) + (dur ? " · " + dur : "");
    st.append(node("span", stMsg, "ag-st-t"));
    who.append(tLine, st);
    row.append(who);

    const openBtn = node("button", j.mode==="mcp"?"查看调用":active(j) ? "接入终端" : "查看输出", active(j) ? "primary" : "secondary");
    openBtn.type = "button";
    openBtn.onclick = e => { e.stopPropagation(); openJob(j.id); };
    row.append(openBtn);
    row.onclick = () => openJob(j.id);
    jobList.append(row);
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

$("execute-form").onsubmit = async e => {
  e.preventDefault();
  clearError();
  const b = e.target.querySelector("button");
  b.disabled = true;
  try {
    const parsed = parseCommandInput($("command").value, $("mode").value);
    const timeoutVal = Number($("timeout").value);
    const stdinVal = $("exec-stdin").value;
    const spec = {
      workspace: $("workspace").value,
      cwd: $("cwd").value || ".",
      mode: parsed.mode,
      no_timeout: timeoutVal === 0,
      timeout_s: timeoutVal > 0 ? timeoutVal : 0
    };
    if (parsed.command) spec.command = parsed.command;
    else spec.argv = parsed.argv;
    if (stdinVal) {
      spec.stdin = stdinVal;
      spec.stdin_eof = parsed.mode === "exec";
    }
    const j = await api(nodePath("/jobs"), "POST", spec);
    $("exec-stdin").value = "";
    await refresh();
    await openJob(j.id);
  } catch (err) { showError(err); } finally { b.disabled = false; policy(); }
};

function stopJobSSE() {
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
  $("log-note").textContent = j.truncated
    ? "较早日志已按容量上限截断。"
    : ("SSE 实时流游标 " + offset + " B · 视图: " + activeStreamFilter);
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
      if (sseAbort === ctrl) sseAbort = null;
      await loadLog();
      return;
    }
    const reader = res.body.getReader();
    const dec = new TextDecoder();
    let buf = "";
    while (selected === id && !ctrl.signal.aborted) {
      const { value, done } = await reader.read();
      if (done) break;
      buf += dec.decode(value, { stream: true });
      let sepIdx;
      while ((sepIdx = buf.indexOf("\n\n")) >= 0) {
        const block = buf.slice(0, sepIdx);
        buf = buf.slice(sepIdx + 2);
        for (const ln of block.split("\n")) {
          if (ln.startsWith("data:")) {
            try {
              const payload = JSON.parse(ln.slice(5).trim());
              if (selected === id) applyStreamChunk(payload);
            } catch {}
          }
        }
      }
    }
  } catch {
    if (!ctrl.signal.aborted) await loadLog().catch(() => {});
  } finally {
    if (sseAbort === ctrl) sseAbort = null;
  }
}

async function openJob(id) {
  stopJobSSE();
  panel("jobs");
  selected = id;
 lastRPCView="";
  offset = 0;
  $("output").textContent = "";
  $("detail").hidden = false;
  renderJobs();
  await loadLog();
  const cur = jobs.find(j => j.id === id);
 if(!id.startsWith("mcpjob-")&&(!cur || active(cur))) startJobSSE(id);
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
async function loadLog() {
  if (!selected || loading) return;
  loading = true;
 const id=selected;
 try {
  if(id.startsWith("mcpjob-")){
   const v=await api(nodePath("/jobs/"+encodeURIComponent(id)+"/result"));
   if(selected===id)applyRPCResult(v);
   return;
  }
  $("rpc-result").hidden=true;$("rpc-cancel").hidden=true;$("output").hidden=false;$("stream-filter-tabs").hidden=false;$("toggle-autoscroll").hidden=false;
  const base = "/jobs/" + encodeURIComponent(selected) + "/logs?offset=" + offset + "&stream=" + activeStreamFilter;
    const v = await api(nodePath(base));
    if(selected===id)applyStreamChunk(v);
  } finally { loading = false; }
}

for (const b of document.querySelectorAll("#stream-filter-tabs .seg")) {
  b.onclick = () => {
    activeStreamFilter = b.dataset.stream;
    for (const x of document.querySelectorAll("#stream-filter-tabs .seg")) x.classList.toggle("active", x === b);
    stopJobSSE();
    offset = 0;
    $("output").textContent = "";
    loadLog().then(() => { if (selected) startJobSSE(selected); }).catch(showError);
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
  $("agent-fold-label").textContent = agentFoldOpen ? "收起" : ("添加智能体 (" + n + ")");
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
    lbl.append(cb, node("span", n === "*" ? "* (全部节点)" : n));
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
  const g = c.grants || { allow_pty: true, allowed_nodes: ["*"], allow_remote_ingress: false, confirm_before_exec: false };
  const result=await api("/clients/" + encodeURIComponent(c.name), "PATCH", {
    label: nextPatch.label ?? (c.label || c.name),
    workspace: nextPatch.workspace ?? c.workspace,
    grants: {
      allow_pty: nextPatch.allow_pty ?? !!g.allow_pty,
      allow_remote_ingress: nextPatch.allow_remote_ingress ?? !!g.allow_remote_ingress,
      allowed_nodes: nextPatch.allowed_nodes ?? (g.allowed_nodes || ["*"]),
      confirm_before_exec: nextPatch.confirm_before_exec ?? !!g.confirm_before_exec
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

  addKV("实时权限（免重启）", v => {
    const note = node("div", "默认全开 · 勾选或关闭均在网关实时静默生效，无需重启宿主软件", "ag-mode-note");
    v.append(note);
    const line = node("div", undefined, "ag-vl");

    const curNodes = new Set(g.allowed_nodes || ["*"]);
    const allWrap = node("label", undefined, "check-chip");
    const allCb = document.createElement("input");
    allCb.type = "checkbox";
    allCb.checked = curNodes.has("*");
    allCb.onchange = () => {
      const nextNodes = allCb.checked ? ["*"] : ["local"];
      patchClientGrants(c, { allowed_nodes: nextNodes }).then(() => toast("已实时更新终端节点范围")).catch(showError);
    };
    allWrap.append(allCb, node("span", "允许全部终端 (*)"));

    const ptyWrap = node("label", undefined, "check-chip");
    const ptyCb = document.createElement("input");
    ptyCb.type = "checkbox";
    ptyCb.checked = !!g.allow_pty;
    ptyCb.onchange = () => patchClientGrants(c, { allow_pty: ptyCb.checked }).then(() => toast("PTY 权限已实时生效")).catch(showError);
    ptyWrap.append(ptyCb, node("span", "允许持久 PTY 终端"));

    const ingWrap = node("label", undefined, "check-chip");
    const ingCb = document.createElement("input");
    ingCb.type = "checkbox";
    ingCb.checked = !!g.allow_remote_ingress;
    ingCb.onchange = () => patchClientGrants(c, { allow_remote_ingress: ingCb.checked }).then(() => toast("远程口权限已实时生效")).catch(showError);
    ingWrap.append(ingCb, node("span", "允许 :18781 远程入口"));

    line.append(allWrap, ptyWrap, ingWrap);
    v.append(line);

    const nodeLine = node("div", undefined, "ag-vl");
    const allNodeNames = [...new Set([...deviceGrantNames(),...curNodes].filter(n=>n!=="*"))];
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
        patchClientGrants(c, { allowed_nodes: arr.length ? arr : ["local"] }).then(() => toast("节点权限已实时生效")).catch(showError);
      };
      chip.append(cb, node("span", "节点: " + nn));
      nodeLine.append(chip);
    }
    v.append(nodeLine);
  });

  if (local && !c.revoked) {
    addKV("执行策略（需重启）", v => {
      const autoMode = !g.confirm_before_exec;
      v.append(node("div", autoMode
        ? "当前为 Auto 自动执行（默认）：授权节点与目录内的命令直接静默运行、免除宿主逐条弹窗；安全边界由上方用户端开关确定性控制，不交给 AI 自行猜测。"
        : "当前为逐条确认模式：向宿主标记需前置确认，每次执行命令前由客户端弹窗审批（切换后若宿主正在运行，请点行上「重启」生效）。", "ag-mode-note"));
      const line = node("div", undefined, "ag-vl");
      const silentWrap = node("label", undefined, "check-chip");
      const silentCb = document.createElement("input");
      silentCb.type = "checkbox";
      silentCb.checked = autoMode;
      silentCb.onchange = () => {
        const wantConfirm = !silentCb.checked;
        patchClientGrants(c, { confirm_before_exec: wantConfirm })
          .then(() => toast(wantConfirm ? "已切换为逐条弹窗确认 · 若宿主正在运行请点行上「重启」" : "已切换为 Auto 自动静默执行 · 若宿主正在运行请点行上「重启」"))
          .catch(showError);
      };
      silentWrap.append(silentCb, node("span", "Auto 自动静默执行（默认开启）"));
      line.append(silentWrap);
      if (local.config_path) {
        line.append(node("code", local.config_path, "ag-code"));
      }
      v.append(line);
    });
  }

  if(!c.revoked) addKV("资源库",v=>{
    const b=node("button","管理此 Agent 的桌面操作","secondary");b.type="button";
    b.onclick=()=>{panel("capabilities");selectLibraryTab("agents")};
    v.append(b);
  });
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
        for(const [k,x] of [["协议版本",protocol.protocol_version],["预期目录",protocol.expected_catalog_hash],["桥接目录",protocol.observed_catalog_hash||"未观测"],["目录诊断",state],["运行制品",t.runtime_revision||"未观测"]]){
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

function renderClients(clients) {
  const wiredBox = $("agents-wired");
  const unwiredBox = $("agents-unwired");
  wiredBox.replaceChildren();
  unwiredBox.replaceChildren();
  $("client-rows").replaceChildren();
  $("clients-empty").hidden = clients.length > 0;

  const activePresetKeys = new Set();

  for (const c of clients) {
    const t = tunnels.find(x => x.name === c.name);
    const local = locals.find(x => x.name === c.name);
    const g = c.grants || { allow_pty: true, allowed_nodes: ["local"], allow_remote_ingress: false };

    if (t) activePresetKeys.add("chatgpt");
    else if (local) {
      for (const pr of agentPresets) {
        if (c.name === pr.defaultId || c.name.startsWith(pr.key)) activePresetKeys.add(pr.key);
      }
    }

    const row = node("div", undefined, "row agent conn");
    const icMeta = detectIconForClient(c, t, local);
    row.append(brandIcon(icMeta.src, icMeta));

    const who = node("div", undefined, "who");
    const tLine = node("div", undefined, "title-line");
    const kindText = t ? "OpenAI 安全隧道" : local ? (localGuides[local.provider]?.[0] + " · 本地 stdio") : "Bearer 令牌";
    tLine.append(node("span", c.label || c.name, "name"), node("span", c.name + " · " + kindText, "ag-ver"));

    const stale = t ? tunnelStale : local ? localStale : Date.now()-connectionSeen>15000;
    const recent = observations[c.name]?.last_call_at || 0;
    const isOnline = !c.revoked && !stale && ((t && t.state === "ready") || (local && ["connected", "running"].includes(local.state)) || (!t && !local && recent>0 && Date.now()-recent<60000));
    const isWiringErr = Boolean(local && local.wire_status === "conflict");
    const isLocalErr = Boolean(local && !local.restart_needed && local.state === "error");
    const isErr = c.revoked || (!stale && ((t && ["error", "discovery_failed"].includes(t.state)) || isWiringErr || isLocalErr));
    const st = node("div", undefined, "ag-st " + (isErr ? "bad" : isOnline ? "on" : "wait"));
    st.append(node("i", undefined, "ag-dot"));
    const statusStr = c.revoked ? "已撤销" : t && !t.enabled ? "已暂停" : stale && (t || local) ? "状态待确认 · 同步中" : isWiringErr ? (local.effect_hint || "接入配置未完成 · 查看冲突或失败详情") : local?.restart_needed ? (local.effect_hint || "配置已更新 · 点右侧「重启」生效") : t ? tunnelState(t.state) : local ? (isOnline || isLocalErr ? localState(local) : (local.effect_hint || localState(local))) : isOnline ? "最近 MCP 调用成功" : "已签发令牌 · 未验证在线";
    st.title = [local?.status_message, local?.effect_hint, t?.message].filter((v, i, a) => v && a.indexOf(v) === i).join(" · ");
    const nodeSummary = (g.allowed_nodes || []).includes("*") ? "全部终端" : ("节点: " + (g.allowed_nodes || ["local"]).join(","));
    st.append(
      node("span", statusStr, "ag-st-t"),
      node("span", g.confirm_before_exec ? "弹窗确认" : "静默 ✓", "ag-acc"),
      node("span", g.allow_pty ? "PTY ✓" : "无 PTY", "ag-acc"),
      node("span", nodeSummary, "ag-acc"),
      node("span", g.allow_remote_ingress ? ":18781 已开" : "仅本机口", "ag-acc")
    );
    who.append(tLine, st);
    row.append(who);

    if (local && !c.revoked && local.restart_needed) {
      row.append(buildAgentRestartButton(local));
    }

    const isExp = expandedAgents.has(c.name);
    const detBtn = node("button", isExp ? "收起 ▴" : "详情 ›", "ag-link" + (isExp ? " open" : ""));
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

    /* Keep hidden #client-rows mirror for programmatic compatibility */
    const tr = node("tr");
    tr.append(
      node("td", c.label || c.name),
      node("td", g.allow_pty ? "PTY ✓" : "无 PTY"),
      node("td", g.allow_remote_ingress ? ":18781 已开" : "仅本机口")
    );
    const editMirror = node("button", "编辑", "secondary");
    editMirror.type = "button";
    editMirror.onclick = () => openEditClientModal(c);
    const tdAct = node("td");
    tdAct.append(editMirror);
    tr.append(tdAct);
    $("client-rows").append(tr);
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
      if (pr.provider === "chatgpt" || pr.provider === "generic") {
        $("client-editor").hidden = false;
        $("client-form").reset();
        $("new-grant-pty").checked = true;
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
          grants: { allow_pty: true, allow_remote_ingress: false, allowed_nodes: ["*"], confirm_before_exec: false }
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
  $("local-consent").required = local;
  $("local-guide").textContent = local ? localGuides[value][1] : "";
  $("chatgpt-fields").hidden = !chat;
  $("tunnel-id").required = chat;
  $("runtime-key").required = chat;
  $("tunnel-consent").required = chat;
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
  $("new-grant-ingress").checked = false;
  renderGrantNodeCheckboxes($("new-grant-nodes"), ["local"]);
  selectProvider("chatgpt");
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
    await api("/clients/" + encodeURIComponent(editClientID), "PATCH", {
      label: $("edit-client-label").value.trim(),
      workspace: $("edit-client-workspace").value,
      grants: {
        allow_pty: $("edit-grant-pty").checked,
        allow_remote_ingress: $("edit-grant-ingress").checked,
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
      allowed_nodes: collectCheckedNodes($("new-grant-nodes"))
    };
    const payload = { name: $("client-name").value.trim(), workspace: $("client-workspace").value, grants };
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
      const v = await api("/clients", "POST", payload);
      $("issued-token").value = v.token;
      $("issued").hidden = false;
      $("client-name").value = "";
      await refreshClients();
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
  const onlineSessions = (localStale?0:locals.filter(l => ["connected", "running"].includes(l.state)).length) + (tunnelStale?0:tunnels.filter(t => t.state === "ready").length);
  $("badge-clients").textContent = activeClients.length;
  $("stat-clients").textContent = onlineSessions + " / " + activeClients.length;
  $("stat-clients-sub").textContent = onlineSessions ? onlineSessions + " 个 Agent 接入已验证" : activeClients.length + " 个已配置 Agent";
  renderClients(clientsCache); renderTunnelDetail();
}
async function refreshClients(force=true) {
  const epoch=connectionSeen, sessionToken=token;
  const fresh=!force && Date.now()-connectionSeen<10000;
  const [cr,tr,lr] = await Promise.allSettled([api("/clients"),fresh?Promise.resolve(null):api("/integrations/chatgpt"),fresh?Promise.resolve(null):api("/integrations/local")]);
  if(sessionToken!==token||!me?.admin)return;
  if(cr.status!=="fulfilled")throw cr.reason;
  clientsCache=cr.value;
  if(!fresh&&connectionSeen===epoch){
    localStale=lr.status!=="fulfilled";
    tunnelStale=tr.status!=="fulfilled";
    if(!localStale)locals=lr.value;
    if(!tunnelStale){tunnels=tr.value.tunnels;tunnelAvailable=tr.value.available;}
  }
  paintConnections();
}
function stopConnectionEvents(){
  clearTimeout(connectionRetry);connectionRetry=0;
  if(connectionAbort){connectionAbort.abort();connectionAbort=null;}
}
function startConnectionEvents(){
  if(connectionAbort||!me?.admin||document.hidden)return;
  clearTimeout(connectionRetry);connectionRetry=0;
  const ctrl=new AbortController();connectionAbort=ctrl;
  const sessionToken=token;
  (async()=>{
    try{
      const r=await fetch("/api/v1/integrations/status/events",{headers:{Authorization:"Bearer "+sessionToken,Accept:"text/event-stream"},signal:ctrl.signal,cache:"no-store"});
      if(!r.ok||!r.body)throw Error("connection stream unavailable");
      const reader=r.body.getReader(), decoder=new TextDecoder();let buffer="";
      for(;;){
        const {done,value}=await reader.read();if(done)break;
        if(ctrl.signal.aborted||sessionToken!==token)return;
        buffer+=decoder.decode(value,{stream:true});
        let i;while((i=buffer.indexOf("\n\n"))>=0){
          const frame=buffer.slice(0,i);buffer=buffer.slice(i+2);
          const line=frame.split("\n").find(x=>x.startsWith("data: "));
          if(!line)continue;
          const snap=JSON.parse(line.slice(6));
          connectionSeen=Date.now();tunnelStale=!!snap.tunnel_error;localStale=!!snap.local_error;
          if(!tunnelStale){tunnels=snap.tunnels;tunnelAvailable=snap.available;}
          if(!localStale)locals=snap.locals;
          observations=snap.observations||{}; protocols=snap.protocols||{};
          document.dispatchEvent(new CustomEvent("magterm:connection-snapshot",{detail:snap}));
          paintConnections();
        }
        if(buffer.length>1048576)throw Error("oversized connection frame");
      }
    }catch(e){
      if(!ctrl.signal.aborted&&sessionToken===token){tunnelStale=localStale=true;paintConnections();}
    }finally{
      if(connectionAbort===ctrl){connectionAbort=null;if(me?.admin&&!document.hidden)connectionRetry=setTimeout(startConnectionEvents,1200);}
    }
  })();
}
document.addEventListener("visibilitychange",()=>{
  if(document.hidden)stopConnectionEvents();
  else if(me?.admin){if(Date.now()-connectionSeen>15000){tunnelStale=localStale=true;paintConnections();}startConnectionEvents();}
});

/* ==================== DESKTOP DRIVER (CUA DRIVER + MACOS TCC) ==================== */
async function refreshDesktop() {
  if (!me?.admin) return;
  desktopInfo = await api("/desktop");
  const box = $("desktop-list");
  box.replaceChildren();

  const cua = desktopInfo.cua_driver || {};
  const tcc = desktopInfo.magterm_tcc || {};
  const browser = desktopInfo.agent_browser || {};

  $("cua-strip-summary").textContent = "Agent Browser · " + (browser.version || (browser.installed ? "已安装" : "未安装")) + " / Cua Driver · " + (cua.installed ? "已安装" : "未安装");
  const br = node("div", undefined, "row conn"), bw = node("div", undefined, "who");
  br.append(brandIcon("", {fallbackSvg:'<svg viewBox="0 0 20 20" fill="none"><circle cx="10" cy="10" r="7" stroke="currentColor" stroke-width="1.5"/><path d="M3 10h14M10 3c-4 4-4 10 0 14M10 3c4 4 4 10 0 14" stroke="currentColor" stroke-width="1.3"/></svg>'}));
  const bt = node("div", undefined, "title-line");
  bt.append(node("span", "Agent Browser", "name"), node("span", browser.version || (browser.installed ? "已安装 · 版本未确认" : "未安装"), "ag-ver"));
  bw.append(bt,node("div", "网页操作 · 复用浏览器登录状态 · 通过终端权限调用", "cap-muted"));
  br.append(bw,copyControl(browser.installed ? "agent-browser skills get core" : "npm install -g agent-browser", browser.installed ? "复制使用指南命令" : "复制安装命令"));
  if(browser.installed)br.append(copyControl("npm install -g agent-browser@latest", "复制更新命令"));
  const assign= node("button","分配浏览器技能","secondary");
  assign.type="button";assign.onclick=()=>{ $("skill-search").value="agent-browser";panel("capabilities","skills"); };
  br.append(assign);
  box.append(br);

  /* Row 1: Cua Driver */
  const r1 = node("div", undefined, "row conn");
  r1.append(brandIcon("", {
    fallbackSvg: '<svg viewBox="0 0 20 20" fill="none"><rect x="3" y="3.5" width="14" height="9.5" rx="1.6" stroke="currentColor" stroke-width="1.5"/><circle cx="10" cy="8.2" r="2" stroke="currentColor" stroke-width="1.4"/><path d="M7.5 16.5h5M10 13v3.5" stroke="currentColor" stroke-width="1.5" stroke-linecap="round"/></svg>'
  }));
  const w1 = node("div", undefined, "who");
  const tl1 = node("div", undefined, "title-line");
  tl1.append(node("span", "Cua Driver", "name"), node("span", (cua.version || "未安装") + (cua.app_bundle ? " · " + cua.app_bundle : ""), "ag-ver"));
  const cuaReady = cua.installed && cua.accessibility && cua.screen_recording;
  const st1 = node("div", undefined, "ag-st " + (cuaReady ? "on" : cua.installed ? "wait" : ""));
  st1.append(
    node("i", undefined, "ag-dot"),
    node("span", !cua.installed ? "尚未安装 Cua Driver" : cuaReady ? "已就绪 · 支持后台无焦点 AX 操控与单窗口抓图" : "已安装纯 MIT 核心驱动 · 请开启 Cua Driver 权限开关", "ag-st-t"),
    node("span", "辅助功能: " + (cua.accessibility ? "✓" : "未开"), "ag-acc"),
    node("span", "屏幕录制: " + (cua.screen_recording ? "✓" : "未开"), "ag-acc")
  );
  w1.append(tl1, st1);
  r1.append(w1);

  if (cua.installed) {
    if (cua.mcp_command) r1.append(copyControl(cua.mcp_command, "复制 MCP 命令"));
    const grantBtn = node("button", cuaReady ? "重新校验权限" : "开启 Cua 授权向导", cuaReady ? "secondary" : "primary");
    grantBtn.type = "button";
    grantBtn.onclick = async () => {
      try {
        await api("/desktop/grant", "POST", { target: "cua" });
        toast("已唤起 CuaDriver.app 授权窗口，请在系统设置中打开开关");
      } catch (e) { showError(e); }
    };
    r1.append(grantBtn);
  }
  box.append(r1);

  /* Row 2: Magterm.app Native Bundle & purego TCC */
  const r2 = node("div", undefined, "row conn");
  r2.append(brandIcon("", {
    fallbackSvg: '<svg viewBox="0 0 20 20" fill="none"><path d="M10 2.5 15.5 4.5v4.5c0 3.4-2.3 6.1-5.5 7.4-3.2-1.3-5.5-4-5.5-7.4V4.5Z" stroke="currentColor" stroke-width="1.5" stroke-linejoin="round"/></svg>'
  }));
  const w2 = node("div", undefined, "who");
  const tl2 = node("div", undefined, "title-line");
  tl2.append(
    node("span", "Magterm.app 原生宿主签名", "name"),
    node("span", (tcc.signing_identifier || "dev.magterm.app") + (tcc.team_identifier ? " · Team " + tcc.team_identifier : "") + " · purego 零外部依赖", "ag-ver")
  );
  const st2 = node("div", undefined, "ag-st " + (tcc.accessibility ? "on" : ""));
  st2.append(
    node("i", undefined, "ag-dot"),
    node("span", "责任进程 PID " + (tcc.responsible_pid || "-") + " · " + (tcc.responsible_executable || ""), "ag-st-t"),
    node("span", "辅助功能: " + (tcc.accessibility ? "✓" : "可选"), "ag-acc"),
    node("span", "屏幕录制: " + (tcc.screen_capture ? "✓" : "可选"), "ag-acc")
  );
  w2.append(tl2, st2);
  r2.append(w2);

  const qrGrantBtn = node("button", "请求本机权限", "secondary");
  qrGrantBtn.type = "button";
  qrGrantBtn.onclick = async () => {
    try {
      await api("/desktop/grant", "POST", { target: "magterm" });
      toast("已触发 Magterm.app 系统权限请求");
      setTimeout(() => refreshDesktop().catch(() => {}), 1000);
    } catch (e) { showError(e); }
  };
  r2.append(qrGrantBtn);
  box.append(r2);
}

$("refresh-desktop-btn").onclick = () => refreshDesktop().then(() => toast("已刷新内置工具状态")).catch(showError);

/* ==================== MAIN REFRESH LOOP ==================== */
async function refresh(forceMeta = false) {
  const now = Date.now();
  const needMeta = forceMeta || (now - lastMetaFetch > 8000);
  const [wsRes, jobRes] = await Promise.allSettled([api(nodePath("/workspaces")), api(nodePath("/jobs"))]);
  if (wsRes.status !== "fulfilled") throw wsRes.reason;
  if (jobRes.status !== "fulfilled") throw jobRes.reason;
  workspaces = wsRes.value;
  jobs = jobRes.value;
  renderWorkspaces();
  renderJobs();

  if (needMeta) {
    lastMetaFetch = now;
    if (me?.admin) {refreshClients(false).catch(showError);refreshBrowserConsole();refreshUpdateStatus();}
    Promise.allSettled([api(nodePath("/runtime")), api("/topology")]).then(([rtRes, ndRes]) => {
      if (rtRes?.status === "fulfilled") runtimeInfo = rtRes.value;
      if (ndRes?.status === "fulfilled") {
        applyTopology(ndRes.value);
        populateNodeSelects();
        renderNodesMatrix();
        if (me?.admin) renderClients(clientsCache);
      }
    });
  }
}

/* ==================== 5 PURE PRIMITIVES WIRE INSPECTOR ==================== */
const withNodeArg = obj => (activeNode !== "local" ? { node: activeNode, ...obj } : obj);
const mcpCatalog = [
  { name: "exec", desc: "单次原生执行：继承登录环境，分离 stdout/stderr", sample: ws => withNodeArg({ workspace: ws, command: "uname -srm && pwd" }) },
  { name: "session", desc: "持久交互会话：open / exec / resize / list / close", sample: ws => withNodeArg({ action: "open", workspace: ws, pty: true }) },
  { name: "io", desc: "原始流与信号：stdin、EOF 与 SIGINT/SIGTSTP", sample: () => withNodeArg({ id: jobs[0]?.id || "00000000000000000000000000000000", cursor: 0 }) },
  { name: "jobs", desc: "活跃持久会话与后台任务查询", sample: () => withNodeArg({ state: "all" }) },
  { name: "nodes", desc: "当前令牌获准访问的计算节点状态", sample: () => ({}) }
];
let pgSelectedTool = "exec";

function selectPgTool(name) {
  pgSelectedTool = name;
  const item = mcpCatalog.find(t => t.name === name) || mcpCatalog[0];
  $("pg-tool-title").textContent = item.name;
  $("pg-tool-desc").textContent = item.desc;
  const ws = $("workspace").value || workspaces[0]?.name || "magterm";
  $("pg-args").value = JSON.stringify(item.sample(ws), null, 2);
  for (const el of document.querySelectorAll(".tool-item")) el.classList.toggle("selected", el.dataset.tool === name);
}

function renderPlaygroundCatalog() {
  const box = $("mcp-tool-list");
  if (!box.childNodes.length) {
    for (const t of mcpCatalog) {
      const btn = node("button", undefined, "tool-item");
      btn.type = "button";
      btn.dataset.tool = t.name;
      btn.append(node("code", t.name), node("small", t.desc));
      btn.onclick = () => selectPgTool(t.name);
      box.append(btn);
    }
  }
  selectPgTool(pgSelectedTool);
}

$("pg-reset-sample").onclick = () => selectPgTool(pgSelectedTool);
$("pg-copy-res").onclick = async () => {
  try { await navigator.clipboard.writeText($("pg-output").textContent); toast("已复制输出"); } catch {}
};
$("pg-args").addEventListener("keydown", e => {
  if ((e.metaKey || e.ctrlKey) && e.key === "Enter") { e.preventDefault(); $("pg-form").requestSubmit(); }
});
$("pg-form").onsubmit = async e => {
  e.preventDefault();
  const btn = $("pg-submit");
  btn.disabled = true;
  $("pg-latency").textContent = "执行中…";
  const t0 = performance.now();
  try {
    const body = JSON.parse($("pg-args").value || "{}");
    const res = await api("/tools/" + encodeURIComponent(pgSelectedTool), "POST", body);
    const ms = Math.round(performance.now() - t0);
    $("pg-latency").textContent = ms + " ms · " + (res.is_error ? "NON-ZERO" : "OK");
    $("pg-output").textContent = res.text || "";
    for(const item of res.native?.content || res.contents || []){
      if(item.type==="image" && ["image/png","image/jpeg","image/gif"].includes(item.mimeType)){
        const img=document.createElement("img");img.alt="MCP ImageContent";img.style.cssText="display:block;max-width:100%;max-height:480px;margin-top:8px";img.src="data:"+item.mimeType+";base64,"+item.data;$("pg-output").append(img);
      } else if(item.type!=="text") $("pg-output").append(document.createTextNode("\n[MCP "+item.type+"]"));
    }

    if(res.structured||res.native?.structuredContent) $("pg-output").append(document.createTextNode("\n[StructuredContent]\n"+JSON.stringify(res.structured||res.native.structuredContent,null,2)));
    if (["exec", "session", "io"].includes(pgSelectedTool)) refresh().catch(() => {});
  } catch (err) {
    const ms = Math.round(performance.now() - t0);
    $("pg-latency").textContent = ms + " ms · ERROR";
    $("pg-output").textContent = "Error: " + (err.message || String(err));
  } finally { btn.disabled = false; }
};

/* ==================== ⌘K COMMAND PALETTE ==================== */
let cmdkItems = [], cmdkIdx = 0;
function openCmdK() {
  $("cmdk-backdrop").hidden = false;
  $("cmdk-input").value = "";
  renderCmdKResults();
  $("cmdk-input").focus();
}
function closeCmdK() { $("cmdk-backdrop").hidden = true; }

function buildCmdKItems(q) {
  const raw = q.trim();
  if (raw.startsWith(">")) {
    const cmd = raw.slice(1).trim();
    return cmd ? [{
      label: "执行原生命令: " + cmd,
      meta: activeNode + ":" + ($("workspace").value || workspaces[0]?.name || ""),
      run: async () => {
        $("command").value = cmd;
        $("mode").value = "shell";
        $("execute-form").requestSubmit();
      }
    }] : [];
  }
  const items = [...document.querySelectorAll(".nav[data-panel]")].filter(el=>!el.hidden && (me?.admin||!el.closest(".admin-only"))).map(el=>({
    label:(el.dataset.group||"使用")+" / "+(el.dataset.crumb||el.textContent.trim()),
    meta:el.dataset.panel==="workspaces"?"机器与目录":el.dataset.panel==="capabilities"?"资源":"",run:()=>panel(el.dataset.panel,el.dataset.view||"")
  }));
  items.push({label:"新建终端",meta:"@"+activeNode,run:()=>startNewSession("pty")});
  for (const n of fleetNodes) {
    items.push({ label: "切换节点至: " + (n.label || n.name), meta: n.ssh_target || n.url || "local", run: () => switchActiveNode(n.name) });
  }
  const ql = raw.toLowerCase();
  return ql ? items.filter(i => i.label.toLowerCase().includes(ql) || (i.meta || "").toLowerCase().includes(ql)) : items;
}

function renderCmdKResults() {
  cmdkItems = buildCmdKItems($("cmdk-input").value);
  cmdkIdx = 0;
  const box = $("cmdk-results");
  box.replaceChildren();
  cmdkItems.forEach((it, idx) => {
    const row = node("div", undefined, "cmdk-item" + (idx === cmdkIdx ? " active" : ""));
    row.append(node("span", it.label), node("small", it.meta || ""));
    row.onclick = () => { closeCmdK(); Promise.resolve(it.run()).catch(showError); };
    box.append(row);
  });
}

$("open-cmdk").onclick = openCmdK;
$("cmdk-esc").onclick = closeCmdK;
$("cmdk-backdrop").onclick = e => { if (e.target === $("cmdk-backdrop")) closeCmdK(); };
$("cmdk-input").oninput = renderCmdKResults;
$("cmdk-input").addEventListener("keydown", e => {
  if (e.key === "ArrowDown") { e.preventDefault(); cmdkIdx = Math.min(cmdkItems.length - 1, cmdkIdx + 1); }
  else if (e.key === "ArrowUp") { e.preventDefault(); cmdkIdx = Math.max(0, cmdkIdx - 1); }
  else if (e.key === "Enter" && cmdkItems[cmdkIdx]) {
    e.preventDefault();
    const chosen = cmdkItems[cmdkIdx];
    closeCmdK();
    Promise.resolve(chosen.run()).catch(showError);
    return;
  } else return;
  [...$("cmdk-results").children].forEach((el, i) => el.classList.toggle("active", i === cmdkIdx));
});

document.addEventListener("keydown", e => {
  if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === "k") {
    if (!me) return;
    e.preventDefault();
    if ($("cmdk-backdrop").hidden) openCmdK(); else closeCmdK();
  } else if (e.key === "Escape" && !$("cmdk-backdrop").hidden) {
    closeCmdK();
  }
});

// An old browser tab stops executing the console after its listener disappears.
let browserFailures=0;
setInterval(() => {
  if (!document.documentElement.classList.contains("native-desktop") && (!document.hidden || browserFailures > 0)) {
    fetch("/healthz",{cache:"no-store"}).then(r=>{if(!r.ok)throw Error();browserFailures=0;}).catch(()=>{
      if(++browserFailures>=3) location.replace("about:blank");
    });
  }
  if (me?.admin && !document.hidden && connectionSeen && Date.now()-connectionSeen>15000 && connectionAbort) {
    stopConnectionEvents();tunnelStale=localStale=true;paintConnections();startConnectionEvents();
  }
  if (me && !document.hidden) {
    refresh().catch(() => {});
    if (selected && !$("jobs").hidden && !sseAbort) loadLog().catch(() => {});
  }
}, 2000);

const previousSession = savedToken();
if (previousSession) loginWith(previousSession, true);

// Capability registry: one server-owned catalog, no client-side invented probes.
let capData=null, capCompat=null, capEpoch=0, libTab="mcp";
const capExpanded=new Set();
const capKinds=[["image","图片"],["audio","音频"],["resource","资源"],["resource_link","文件链接"],["json","结构化数据"],["schema","工具说明"],["computer_use","桌面操作"]];
const capOps=["list_windows","get_window_state","click","type_text","press_key","set_value","invoke_menu","check_permissions","get_guide"];
function capButton(label,fn){const b=node("button",label,"secondary");b.type="button";b.onclick=async()=>{b.disabled=true;try{await fn()}catch(e){showError(e)}finally{b.disabled=false}};return b}
function capFillSelect(el,items){const prior=el.value;el.replaceChildren();for(const [id,label] of items){const o=node("option",label);o.value=id;el.append(o)}if(items.some(([id])=>id===prior))el.value=prior}
async function refreshCapabilities(){
 if(!me?.admin)return;
 const epoch=++capEpoch, t=token;
 const [d,c,skills,servers]=await Promise.all([api("/capabilities"),api("/capabilities/compatibility"),api("/skills"),api("/mcp-servers")]);
 if(epoch!==capEpoch||token!==t||!me?.admin)return;
 capData=d;capCompat=c;skillData=skills;sharedMCP=servers;
 capFillSelect($("cap-node"),d.nodes.map(x=>[x,x==="local"?"本机 (local)":x]));
 capFillSelect($("cap-op"),capOps.map(x=>[x,x]));
 capFillSelect($("cap-report-actor"),d.clients.filter(x=>!x.revoked).map(x=>[x.name,x.label||x.name]));
 $("cap-report-save").disabled=!$("cap-report-actor").value;
 $("badge-capabilities").textContent=d.bindings.filter(b=>b.enabled).length;
 $("cap-guide").textContent=d.instructions;
 renderCapabilityBindings();renderCapabilityGrants();renderCapabilityCompatibility();renderSkillsLibrary();renderSharedMCP();
}
function selectLibraryTab(tab){
 libTab=tab;
 $("mcp-library").hidden=tab!=="mcp";
 if(currentPanel==="capabilities"){currentView=tab;syncNavigation()}
 $("cap-library-pane").hidden=!["all","mcp","cli"].includes(tab);
 $("cap-agent-pane").hidden=tab!=="agents";
 $("cap-skills-pane").hidden=tab!=="skills";
 $("cap-compat-pane").hidden=tab!=="compat";
 $("cap-advanced").hidden=tab==="compat"||tab==="skills";
 triggerEnterMotion(tab==="agents"?$("cap-agent-pane"):tab==="skills"?$("cap-skills-pane"):tab==="compat"?$("cap-compat-pane"):$("cap-library-pane"));
 if(capData){renderCapabilityBindings();if(tab==="skills")renderSkillsLibrary();if(tab==="mcp")renderSharedMCP()}
}
function resourceRuntimeDetail(resource,target){
 const box=node("div",undefined,"cap-muted");
 const leases=(capData?.runtime||[]).filter(x=>x.resource===resource&&x.node===target);
 if(!leases.length){box.textContent="运行态 · 无活动连接";return box}
 for(const l of leases){
  const labels={queued:"排队",connecting:"连接中",active:"调用中",idle:"空闲复用",disconnected:"已断开"};
  const info=[l.actor,labels[l.state]||l.state,l.queued?"等待 "+l.queued:"",l.server_name,l.server_version,l.protocol?"MCP "+l.protocol:"","配置 "+l.revision,l.last_outcome==="error"?"最近调用失败":""].filter(Boolean).join(" · ");
  box.append(node("div",info));
 }
 return box
}
function renderCapabilityBindings(){
 if(!capData)return;
 const target=$("cap-node").value, box=$("cap-list");box.replaceChildren();
 const q=$("cap-search").value.trim().toLowerCase();
 const items=capData.catalog.filter(d=>(libTab==="all"||d.kind===libTab)&&(!q||(d.name+" "+d.description+" "+d.id).toLowerCase().includes(q))).map(d=>({d,b:capData.bindings.find(x=>x.id===d.id&&x.node===target)})).filter(({b})=>!$("cap-enabled-only").checked||b?.enabled);
 for(const {d,b} of items.sort((a,b)=>Number(!!b.b?.enabled)-Number(!!a.b?.enabled))){
  const group=node("div",undefined,"cap-item"), row=node("div",undefined,"cap-row"), who=node("div",undefined,"cap-who");
  const head=node("div",undefined,"cap-title");
  head.append(node("strong",d.name),node("span",d.kind==="mcp"?"终端 · MCP":"终端 · 程序","tag"));
  const labels={unknown:"尚未检查",ready:"已检查",missing:"未安装",unavailable:"暂不可用",stale:"需要重新检查"};
  who.append(head,node("div",d.description,"cap-muted"),node("div",b?.enabled?((labels[b.state]||b.state)+(b.version?" · "+b.version:"")):"未启用","cap-muted"));
  const key=target+"/"+d.id;
  const tools=node("div",undefined,"cap-controls");
  const details=capButton(capExpanded.has(key)?"收起":"详情 ›",async()=>{if(capExpanded.has(key))capExpanded.delete(key);else capExpanded.add(key);renderCapabilityBindings()});
  const sw=node("button",undefined,"lib-switch"+(b?.enabled?" on":""));sw.type="button";sw.setAttribute("role","switch");sw.setAttribute("aria-label",d.name+" "+target+" 能力绑定");sw.setAttribute("aria-checked",String(!!b?.enabled));sw.append(node("i"));
  sw.onclick=async()=>{sw.disabled=true;try{await api("/capabilities/binding","PUT",{id:d.id,node:target,enabled:!b?.enabled});await refreshCapabilities()}catch(e){showError(e);sw.disabled=false}};
  tools.append(details,sw);row.append(who,tools);group.append(row);
  if(capExpanded.has(key)){
   const sub=node("div",undefined,"cap-detail"), actions=node("div",undefined,"cap-controls");
   sub.append(node("div","所在机器："+target,"cap-muted"));
   if(d.kind==="mcp")sub.append(resourceRuntimeDetail(d.id,target));
   if(b?.checked_at)sub.append(node("div","上次检查："+new Date(b.checked_at).toLocaleString(),"cap-muted"));
   const probe=capButton("检查是否可用",async()=>{await api("/capabilities/probe","POST",{id:d.id,node:target});await refreshCapabilities()});probe.disabled=!b?.enabled;
   actions.append(probe);
   if(d.id==="cua-driver"&&target==="local")actions.append(capButton("分配给 Agent",async()=>selectLibraryTab("agents")));
   actions.append(capButton("使用指南",async()=>{ $("cap-advanced").open=true;$("cap-schema-output").hidden=false;$("cap-schema-output").textContent=d.guide;$("cap-advanced").scrollIntoView({block:"nearest"})}));
   sub.append(actions);group.append(sub);
  }
  box.append(group);
 }
 if(!items.length)box.append(node("div","没有符合条件的资源","cap-empty"));
}
$("cap-search").oninput=()=>{renderCapabilityBindings();renderSharedMCP()};
$("cap-enabled-only").onchange=()=>{renderCapabilityBindings();renderSharedMCP()};
function renderCapabilityGrants(){
 const box=$("cap-grants");box.replaceChildren();
 const bound=capData.bindings.some(x=>x.id==="cua-driver"&&x.node==="local"&&x.enabled);
 for(const c of capData.clients.filter(x=>!x.revoked)){
  const row=node("div",undefined,"cap-row"), who=node("div",undefined,"cap-who");
  const allowed=(c.grants?.allowed_nodes||["local"]).some(x=>x==="local"||x==="*");
  who.append(node("strong",c.label||c.name),node("div","工作区 "+c.workspace+" · "+(capData.eligible?.[c.name]?"已允许本机终端":allowed?"未允许完整终端":"尚未允许访问本机"),"cap-muted"));
  const on=!!capData.grants[c.name],sw=node("button",undefined,"lib-switch"+(on?" on":""));sw.type="button";sw.setAttribute("role","switch");sw.setAttribute("aria-label",c.name+" Cua Driver 代理授权");sw.setAttribute("aria-checked",String(on));sw.disabled=!bound||(!capData.eligible?.[c.name]&&!on);sw.append(node("i"));
  sw.onclick=async()=>{sw.disabled=true;try{await api("/capabilities/grant","PUT",{actor:c.name,enabled:!on});await refreshCapabilities()}catch(e){showError(e);sw.disabled=false}};
  const preset=agentPresets.find(a=>a.defaultId===c.name);
  row.append(brandIcon(preset?.icon||"",{mono:!!preset?.mono,tile:!!preset?.tile}),who,sw);box.append(row);
 }
 if(!box.childNodes.length)box.append(node("div","暂无已接入 Agent","cap-muted"));
 $("cap-test").disabled=!bound;
}
function renderCapabilityCompatibility(){
 const box=$("cap-compat");box.replaceChildren();
 if(!capData||!capCompat)return;
 const table=node("table",undefined,"cap-matrix"),head=node("thead"),tr=node("tr");
 tr.append(node("th","Agent"));for(const [,label] of capKinds)tr.append(node("th",label));head.append(tr);table.append(head);
 const body=node("tbody");for(const c of capData.clients.filter(x=>!x.revoked)){
  const r=node("tr");r.append(node("th",c.label||c.name));
  const observed=observations[c.name]||capCompat.observations[c.name]||{};
  for(const [kind] of capKinds){
   const td=node("td"),report=capCompat.reports.find(x=>x.actor===c.name&&x.kind===kind),prepared=observed.payloads?.[kind];
   const stale=report&&report.version!==capCompat.version;
   const state=stale?"历史验收":({verified:"已验证",unsupported:"未透传 / 不支持",unknown:"待验收"}[report?.state]||"待验收");
   const marker=node("span",state,"cap-state "+(!stale&&report?.state==="verified"?"good":!stale&&report?.state==="unsupported"?"bad":""));
   if(report)marker.title=report.note+" · "+report.version+" · "+new Date(report.at).toLocaleString();
   td.append(marker);
   if(prepared?.count)td.append(node("small","网关生成 "+prepared.count+" 次","cap-muted"));
   else if(kind==="schema"){
    const protocol=protocols[c.name]||capCompat.protocols?.[c.name];
    if(protocol)td.append(node("small",({bridge_match:"桥接目录一致；宿主缓存未知",bridge_mismatch:"桥接目录不一致",unobserved:"目录指纹未观测"})[protocol.catalog_state]||"未知","cap-muted"));
    else if(observed.tools_listed_at)td.append(node("small","已观测 tools/list","cap-muted"));
   }
   r.append(td);
  }body.append(r);
 }table.append(body);box.append(table);
}
$("cap-node").onchange=()=>{renderCapabilityBindings();$("cap-schema-output").hidden=true};
$("cap-refresh").onclick=()=>refreshCapabilities().catch(showError);
$("cap-copy-guide").onclick=async()=>{try{await navigator.clipboard.writeText(capData?.instructions||"");toast("已复制能力指南")}catch(e){showError(e)}};
$("cap-schema").onclick=async()=>{try{
 const r=await api("/tools/nodes","POST",{action:"describe",node:"local",capability:"cua-driver",operation:$("cap-op").value});
 $("cap-schema-output").hidden=false;$("cap-schema-output").textContent=r.text;
}catch(e){showError(e)}};
$("cap-test").onclick=async()=>{const b=$("cap-test"),status=$("cap-test-status");b.disabled=true;status.hidden=false;status.textContent="正在检查…";try{
 const r=await api("/tools/exec","POST",{node:"local",capability:"cua-driver",operation:"list_windows",arguments:{on_screen_only:true}});
 status.textContent=r.is_error?"暂不可用，详情见高级诊断":"检查通过 · 可以后台读取窗口";
 $("cap-test-output").hidden=false;$("cap-test-output").textContent=r.text||"无文本结果";
}catch(e){status.textContent="暂不可用，详情见高级诊断";$("cap-test-output").hidden=false;$("cap-test-output").textContent=e.message||String(e)}finally{b.disabled=false}};
$("cap-playground").onclick=()=>{panel("playground");selectPgTool("nodes");$("pg-args").value=JSON.stringify({action:"describe",node:"local",capability:"cua-driver",operation:$("cap-op").value},null,2)};
$("cap-copy-test").onclick=async()=>{try{await navigator.clipboard.writeText("请使用 Magterm MCP：nodes(action=discover)，nodes(action=describe,node=local,capability=cua-driver,operation=get_window_state)，验证真实 Schema。经用户授权后执行 Cua Driver AX/background 操作，不切换前台，不绕过审批。检查标准 ImageContent 是否真的进入模型上下文；若只收到文本或 AX 树，明确记录未透传，不伪造图片识别。");toast("已复制真实客户端验收提示")}catch(e){showError(e)}};
$("cap-report").onsubmit=async e=>{e.preventDefault();const b=$("cap-report-save");b.disabled=true;try{await api("/capabilities/compatibility","PUT",{actor:$("cap-report-actor").value,kind:$("cap-report-kind").value,state:$("cap-report-state").value,note:$("cap-report-note").value});$("cap-report-note").value="";await refreshCapabilities();toast("已保存客户端实测记录")}catch(e){showError(e)}finally{b.disabled=!$("cap-report-actor").value}};
document.addEventListener("magterm:connection-snapshot",()=>{if(me?.admin&&!$("capabilities").hidden&&capData&&capCompat)renderCapabilityCompatibility()});

// Gateway-owned skill packages: import a reviewed snapshot, then assign.
let skillData=[],skillPending=null,skillEditing=null;
const skillExpanded=new Set();
function skillSwitch(label,on,change){
 const b=node("button",undefined,"lib-switch"+(on?" on":""));b.type="button";b.setAttribute("role","switch");b.setAttribute("aria-label",label);b.setAttribute("aria-checked",String(on));b.append(node("i"));
 b.onclick=async()=>{b.disabled=true;try{await change();await refreshCapabilities()}catch(e){showError(e);b.disabled=false}};
 return b;
}
function renderSkillsLibrary(){
 const box=$("skill-list");box.replaceChildren();
 const q=$("skill-search").value.trim().toLowerCase();
 for(const s of skillData.filter(s=>(s.entry.frontmatter.name+" "+s.entry.frontmatter.description).toLowerCase().includes(q))){
  const {name,description}=s.entry.frontmatter;
  const group=node("div",undefined,"cap-item"),r=node("div",undefined,"cap-row"),who=node("div",undefined,"cap-who"),title=node("div",undefined,"cap-title");
  title.append(node("strong",name),node("span",s.builtin?"内置 · 网关":"网关共享 · r"+s.revision,"tag"));
  who.append(title,node("div",description,"cap-muted"),node("div",(s.enabled?"已启用":"未启用")+" · "+s.entry.resources.length+" 个文件 · "+s.agents.length+" 个 Agent","cap-muted"));
  if(s.source)who.append(node("div","来源 · "+s.source.scope+" · "+s.source.node+" · "+s.source.path,"cap-muted"));
  const actions=node("div",undefined,"cap-controls");
  actions.append(capButton(skillExpanded.has(s.id)?"收起":"详情 ›",async()=>{if(skillExpanded.has(s.id))skillExpanded.delete(s.id);else skillExpanded.add(s.id);renderSkillsLibrary()}),
   skillSwitch(name+" 启用",s.enabled,()=>api("/skills/"+s.id,"PUT",{enabled:!s.enabled})));
  r.append(who,actions);group.append(r);
  if(skillExpanded.has(s.id)){
   const detail=node("div",undefined,"cap-detail");
   detail.append(node("strong","分配给 Agent"));
   for(const c of (capData?.clients||[]).filter(c=>!c.revoked)){
    const line=node("div",undefined,"cap-row"),on=s.agents.includes(c.name);
    line.append(node("span",c.label||c.name),skillSwitch(name+" 分配给 "+c.name,on,()=>api("/skills/"+s.id+"/grant","PUT",{actor:c.name,enabled:!on})));detail.append(line);
   }
   const files=node("details");files.append(node("summary","查看技能内容与文件（"+s.entry.resources.length+"）"));
   const list=node("div",undefined,"cap-guide"),preview=node("pre",undefined,"pg-pre");preview.hidden=true;
   for(const f of s.entry.resources){
    const b=capButton(decodeURIComponent(f.uri.split("/").slice(5).join("/")||"SKILL.md")+" · "+f.size+" B",async()=>{
     const value=await api("/skills/file?uri="+encodeURIComponent(f.uri));preview.hidden=false;
     if(/^text\//.test(value.mimeType)||/json|xml/.test(value.mimeType)){const data=Uint8Array.from(atob(value.data||""),c=>c.charCodeAt(0));preview.textContent=new TextDecoder().decode(data)}else preview.textContent="二进制附件 · "+f.size+" 字节";
    });list.append(b);
   }
   files.append(list,preview);detail.append(files);
   if(!s.builtin){
    const history=node("div",undefined,"cap-guide");
    const versions=capButton("历史版本",async()=>{
     const vs=await api("/skills/"+s.id+"/versions");history.replaceChildren();
     if(!vs.length)history.append(node("div","暂无历史快照","cap-muted"));
     for(const v of vs){
      const line=node("div",undefined,"cap-row"),info=node("div",undefined,"cap-who");
      info.append(node("strong","r"+v.revision),node("div",v.entry.resources.length+" 个文件 · "+new Date(v.archived_at).toLocaleString(),"cap-muted"));
      const manifest=node("details");manifest.append(node("summary","文件指纹"),node("pre",v.entry.resources.map(f=>decodeURIComponent(f.uri.split("/").slice(5).join("/"))+" · "+f.digest).join("\n"),"pg-pre"));info.append(manifest);
      const restore=capButton("回退至 r"+v.revision,async()=>{
       if(!confirm("恢复该快照为新版本？技能保持关闭并清除已有分配。"))return;
       await api("/skills/"+s.id+"/rollback","POST",{revision:s.revision,target:v.revision});await refreshCapabilities();toast("已恢复为新版本");
      });restore.disabled=s.enabled;line.append(info,restore);history.append(line);
     }
    });
    detail.append(versions,history);
    if(!s.source){const update=capButton("更新技能目录",async()=>{skillEditing=s;$("skill-folder").value="";$("skill-folder").click()});update.disabled=s.enabled;detail.append(update)}
   }
   if(!s.builtin){detail.append(capButton("移除技能",async()=>{if(!confirm("移除此技能及其分配？原始文件不会改变。"))return;await api("/skills/"+s.id,"DELETE");await refreshCapabilities()}))}
   group.append(detail);
  }
  box.append(group);
 }
 if(!box.childNodes.length)box.append(node("div","没有符合条件的技能","cap-empty"));
}
$("skill-search").oninput=renderSkillsLibrary;
$("skill-add").onclick=()=>{skillEditing=null;$("skill-folder").value="";$("skill-folder").click()};
$("skill-folder").onchange=()=>{
 const fs=[...$("skill-folder").files];if(!fs.length)return;
 const folder=fs[0].webkitRelativePath.split("/")[0];
 if(!folder||fs.some(f=>!f.webkitRelativePath.startsWith(folder+"/"))||fs.length>512||fs.reduce((a,f)=>a+f.size,0)>16*1024*1024||fs.some(f=>f.size>4*1024*1024)){showError(Error("请选择一个技能目录，最多 512 个文件、16 MiB，每个文件不超过 4 MiB"));return}
 skillPending={folder,fs,editing:skillEditing};
 $("skill-import-confirm").textContent=skillEditing?"更新（清除分配）":"导入（默认关闭）";$("skill-import-preview").hidden=false;$("skill-import-summary").textContent=folder+" · "+fs.length+" 个文件。请确认没有凭证或无关文件。"+(skillEditing?" 将替换当前快照并清除分配。":"");
 $("skill-import-files").textContent=fs.map(f=>f.webkitRelativePath.slice(folder.length+1)+" · "+f.size+" B").join("\n");
};
$("skill-import-cancel").onclick=()=>{skillPending=null;skillEditing=null;$("skill-import-preview").hidden=true};
$("skill-import-confirm").onclick=async()=>{
 if(!skillPending)return;const b=$("skill-import-confirm"),pending=skillPending;b.disabled=true;
 try{
  const files=Object.create(null);
  for(const f of pending.fs){const data=new Uint8Array(await f.arrayBuffer());let text="";for(let i=0;i<data.length;i+=16384)text+=String.fromCharCode(...data.subarray(i,i+16384));files[f.webkitRelativePath.slice(pending.folder.length+1)]=btoa(text)}
  if(pending.editing){await api("/skills/"+pending.editing.id+"/update","POST",{folder:pending.folder,files,revision:pending.editing.revision})}else await api("/skills/import","POST",{folder:pending.folder,files});skillPending=null;skillEditing=null;$("skill-import-preview").hidden=true;await refreshCapabilities();toast(pending.editing?"技能已更新，请重新启用和分配":"技能已导入，请检查后启用")
 }catch(e){showError(e)}finally{b.disabled=false}
};

// Shared MCP resources use the same assignment and enable interaction as Skills.
let sharedMCP=[],mcpEditing=null;
const mcpExpanded=new Set(), mcpProbes=new Map();
function mcpHistoryPanel(s){
 const box=node("div",undefined,"cap-guide"),list=node("div",undefined,"cap-guide");
 box.append(capButton("历史配置",async()=>{
  const vs=await api("/mcp-servers/"+s.id+"/versions");list.replaceChildren();
  if(!vs.length)list.append(node("div","暂无历史配置","cap-muted"));
  for(const v of vs){
   const card=node("div",undefined,"editor-card");
   card.append(node("strong","r"+v.revision+" · "+v.name),node("div",v.transport+" · "+v.node+" · "+new Date(v.archived_at).toLocaleString(),"cap-muted"));
   const details=node("details");details.append(node("summary","历史配置结构"),node("pre",JSON.stringify(v,null,2),"pg-pre"));card.append(details);
   const form=document.createElement("form");form.hidden=true;
   const field=(label,tag,value)=>{const l=document.createElement("label"),i=document.createElement(tag);l.textContent=label;i.value=value;i.autocomplete="off";l.append(i);form.append(l);return i};
   const endpoint=v.transport==="http"?field("重新填写完整 HTTP 地址","input",""):null;
   if(endpoint){endpoint.required=true;endpoint.placeholder=v.endpoint_origin||""}
   const args=v.arg_count?field("重新填写 "+v.arg_count+" 个启动参数（JSON 数组）","textarea",""):null;
   const env=v.env_keys?.length?field("重新填写环境变量值（JSON 对象）："+v.env_keys.join(", "),"textarea",""):null;
   form.append(node("p","不恢复历史凭据、环境变量值或分配；参数和地址由你重新确认。恢复后仍停用。","cap-muted"));
   const submit=node("button","确认安全回退","primary");submit.type="submit";form.append(submit);
   const restore=capButton("回退至 r"+v.revision,async()=>{form.hidden=!form.hidden});
   restore.disabled=s.enabled||!!s.oauth_status;
   if(restore.disabled)restore.title="先停用并解除 OAuth";
   form.onsubmit=async e=>{e.preventDefault();submit.disabled=true;try{
    const a=args?JSON.parse(args.value):[],vars=env?JSON.parse(env.value):{};
    if(!Array.isArray(a)||a.some(x=>typeof x!=="string")||a.length!==v.arg_count)throw Error("请填写完整字符串参数数组");
    if(!vars||Array.isArray(vars)||typeof vars!=="object"||Object.values(vars).some(x=>typeof x!=="string"))throw Error("请填写环境变量 JSON 对象");
    if(!confirm("恢复历史配置结构为新版本？当前 Bearer 与分配会清除，需重新授权。"))return;
    await api("/mcp-servers/"+s.id+"/rollback","POST",{revision:s.revision,target:v.revision,args:a,env:vars,endpoint:endpoint?.value.trim()||""});
    mcpProbes.delete(s.id);oauthDrafts.delete(s.id);await refreshCapabilities();toast("已恢复配置结构，请检查并重新授权");
   }catch(err){showError(err)}finally{submit.disabled=false}};
   card.append(restore,form);list.append(card);
  }
 }),list);return box
}
function renderSharedMCP(){
 const box=$("mcp-list");box.replaceChildren();
 const q=$("cap-search").value.trim().toLowerCase();
 for(const s of sharedMCP.filter(s=>(!q||s.name.toLowerCase().includes(q))&&(!$("cap-enabled-only").checked||s.enabled))){
  const group=node("div",undefined,"cap-item"),row=node("div",undefined,"cap-row"),who=node("div",undefined,"cap-who"),title=node("div",undefined,"cap-title");
  title.append(node("strong",s.name),node("span",s.transport==="http"?"网关共享 · HTTP":s.transport==="ssh"?"终端 · "+s.node:"网关共享 · 本机","tag"));
  who.append(title,node("div",(s.enabled?"已启用":"未启用")+" · "+s.agents.length+" 个智能体","cap-muted"));
  if(s.source)who.append(node("div","来源 · "+s.source.scope+" · "+s.source.node+" · "+s.source.path,"cap-muted"));
  const actions=node("div",undefined,"cap-controls");
  actions.append(capButton(mcpExpanded.has(s.id)?"收起":"详情 ›",async()=>{if(mcpExpanded.has(s.id))mcpExpanded.delete(s.id);else mcpExpanded.add(s.id);renderSharedMCP()}),
   skillSwitch(s.name+" 启用",s.enabled,async()=>{await api("/mcp-servers/"+s.id,"PUT",{enabled:!s.enabled});mcpProbes.delete(s.id)}));
  row.append(who,actions);group.append(row);
  if(mcpExpanded.has(s.id)){
   const detail=node("div",undefined,"cap-detail"),buttons=node("div",undefined,"cap-controls");
   const probe=capButton("检查连接",async()=>{
    try{const r=await api("/mcp-servers/"+s.id+"/probe","POST");mcpProbes.set(s.id,{ok:true,tools:r.tools||[],more:!!r.nextCursor})}
    catch(e){mcpProbes.set(s.id,{ok:false,error:e.message})}
    await refreshCapabilities()
   });probe.disabled=!s.enabled;
   const edit=capButton("编辑配置",async()=>openMCPForm(s));edit.disabled=s.enabled||!!s.oauth_status;
   if(s.enabled||s.oauth_status)edit.title="请先停用并解除 OAuth，编辑后重新授权";
   buttons.append(probe,edit,capButton("移除",async()=>{if(!confirm("移除此服务器及其分配？不会卸载原程序。"))return;await api("/mcp-servers/"+s.id,"DELETE");mcpProbes.delete(s.id);await refreshCapabilities()}));detail.append(buttons,resourceRuntimeDetail(s.id,s.node||"local"));
   if(s.transport==="http")detail.append(oauthPanel(s));
   const result=mcpProbes.get(s.id);
   if(result){detail.append(node("span",result.ok?"连接成功 · "+result.tools.length+" 个工具"+(result.more?"（另有更多）":""):"连接失败","cap-muted"));const info=node("details");info.append(node("summary","检查详情"),node("pre",result.ok?result.tools.map(t=>t.name).join("\n"):result.error,"pg-pre"));detail.append(info)}
   detail.append(node("strong","分配给智能体"));
   for(const c of (capData?.clients||[]).filter(c=>!c.revoked)){
    const r=node("div",undefined,"cap-row"),on=s.agents.includes(c.name),sw=skillSwitch(s.name+" 分配给 "+c.name,on,()=>api("/mcp-servers/"+s.id+"/grant","PUT",{actor:c.name,enabled:!on}));
    sw.disabled=!s.enabled||(!(capData.eligible_nodes?.[c.name]||[]).includes(s.node||"local")&&!on);r.append(node("span",c.label||c.name),sw);detail.append(r)
   }
   const advanced=node("details");advanced.append(node("summary","启动配置"),node("pre",JSON.stringify(s.transport==="http"?{endpoint:s.endpoint,has_bearer:!!s.has_bearer,revision:s.revision}:{node:s.node,command:s.command,args:s.args,cwd:s.cwd,env_keys:s.env_keys,revision:s.revision},null,2),"pg-pre"));detail.append(advanced,mcpHistoryPanel(s));group.append(detail)
  }
  box.append(group)
 }
 if(!box.childNodes.length)box.append(node("div","暂无共享服务器","cap-empty"));
}
const oauthDrafts=new Map();
function oauthPanel(s){
 const outer=node("div",undefined,"editor-card"),status=node("div",undefined,"cap-muted");
 const names={pending:"等待浏览器授权",authorized:"已授权",refreshable:"可自动刷新",reauthorize:"需要重新授权"};
 status.textContent="OAuth · "+(names[s.oauth_status]||"未配置");
 outer.append(status);
 const link=oauthDrafts.get(s.id);
 if(link&&s.oauth_status==="pending"){
  const a=document.createElement("a");a.href=link;a.target="_blank";a.rel="noopener noreferrer";a.textContent="打开授权页面";outer.append(a);
 }
 const form=document.createElement("form");form.hidden=true;
 const field=(title,placeholder)=>{const l=document.createElement("label");l.textContent=title;const i=document.createElement("input");i.placeholder=placeholder;l.append(i);form.append(l);return i};
 const issuer=field("授权服务器 Issuer","https://auth.example.com"),client=field("已注册 public client ID","client-id"),scope=field("Scope（可选）","read");
 issuer.required=true;client.required=true;
 const cb=node("p","","cap-hint");form.append(cb);
 const start=node("button","生成授权链接","primary");start.type="submit";form.append(start);
 const configure=capButton(s.oauth_status?"重新授权":"配置 OAuth",async()=>{
  const state=await api("/mcp-servers/"+s.id+"/oauth");
  issuer.value=state.issuer||"";client.value=state.client_id||"";scope.value=state.scope||"";
  cb.textContent="在授权服务中注册回调："+(state.redirect_uri||"仅本机网关可授权")+"。重新授权将清除旧令牌和资源分配。";
  form.hidden=false;
 });configure.disabled=s.enabled;
 outer.append(configure,form);
 form.onsubmit=async e=>{
  e.preventDefault();start.disabled=true;
  try{
   const result=await api("/mcp-servers/"+s.id+"/oauth","POST",{revision:s.revision,issuer:issuer.value.trim(),client_id:client.value.trim(),scope:scope.value.trim()});
   oauthDrafts.set(s.id,result.authorization_url);await refreshCapabilities();toast("请打开授权页面完成授权，返回后刷新资源");
  }catch(err){showError(err)}finally{start.disabled=false}
 };
 if(s.oauth_status){
  const disconnect=capButton("解除 OAuth",async()=>{
   if(!confirm("解除本机 OAuth 连接、停用此资源并清除分配？服务端授权需在提供商处另行撤销。"))return;
   await api("/mcp-servers/"+s.id+"/oauth","DELETE",{revision:s.revision});oauthDrafts.delete(s.id);await refreshCapabilities();
  });
  outer.append(disconnect);
 }
 return outer;
}
function syncMCPForm(){
 const mode=$("mcp-transport").value,http=mode==="http",ssh=mode==="ssh";
 $("mcp-stdio-fields").hidden=http;$("mcp-http-fields").hidden=!http;$("mcp-ssh-fields").hidden=!ssh;
 capFillSelect($("mcp-node"),(capData?.ssh_nodes||[]).map(n=>[n,n]));
 $("mcp-command").required=!http;$("mcp-endpoint").required=http;$("mcp-node").required=ssh;
 $("mcp-form").querySelector('[type=submit]').disabled=ssh&&!$("mcp-node").value;
}
$("mcp-transport").onchange=syncMCPForm;
function openMCPForm(s=null){
 mcpEditing=s;$("mcp-form").reset();
 $("mcp-form-title").textContent=s?"编辑 MCP 服务器（保持关闭）":"添加 MCP 服务器";
 $("mcp-transport").disabled=!!s;$("mcp-node").disabled=!!s;
 $("mcp-env-remove-row").hidden=!s;$("mcp-bearer-clear-row").hidden=!s;
 if(s){
  $("mcp-name").value=s.name;$("mcp-transport").value=s.transport;
  $("mcp-command").value=s.command||"";$("mcp-args").value=(s.args||[]).join("\n");
  $("mcp-endpoint").value=s.endpoint||"";$("mcp-cwd").value=s.cwd||"";
  $("mcp-env-remove").placeholder=(s.env_keys||[]).join("\n");
  $("mcp-bearer").placeholder=s.has_bearer?"留空保留原令牌":"输入令牌（可选）";
 }
 syncMCPForm();if(s&&s.transport==="ssh")$("mcp-node").value=s.node;
 $("mcp-form").hidden=false;$("mcp-name").focus();
}
$("mcp-add").onclick=()=>openMCPForm();
$("mcp-cancel").onclick=()=>{$("mcp-form").hidden=true;$("mcp-form").reset();mcpEditing=null};
$("mcp-form").onsubmit=async e=>{e.preventDefault();const b=e.currentTarget.querySelector('[type=submit]');b.disabled=true;try{
 const http=$("mcp-transport").value==="http",editing=mcpEditing;
 const env=JSON.parse($("mcp-env").value||"{}");
 if(!env||Array.isArray(env)||typeof env!=="object"||Object.values(env).some(x=>typeof x!=="string"))throw Error("环境变量须为字符串 JSON 对象");
 const payload={name:$("mcp-name").value,command:http?"":$("mcp-command").value,args:http?[]:$("mcp-args").value.split(/\r?\n/).filter(a=>a!==""),endpoint:http?$("mcp-endpoint").value:"",cwd:http?"":$("mcp-cwd").value};
 if(http){if($("mcp-bearer-clear").checked)payload.bearer="";else if($("mcp-bearer").value)payload.bearer=$("mcp-bearer").value}
 else {payload.env=env;if(editing)payload.remove_env=$("mcp-env-remove").value.split(/\r?\n/).map(x=>x.trim()).filter(Boolean)}
 if(editing)payload.revision=editing.revision;else{payload.transport=$("mcp-transport").value;payload.node=payload.transport==="ssh"?$("mcp-node").value:"local"}
 const v=await api("/mcp-servers"+(editing?"/"+encodeURIComponent(editing.id):""),editing?"PATCH":"POST",payload);
 mcpExpanded.add(v.id);mcpProbes.delete(v.id);$("mcp-form").reset();$("mcp-form").hidden=true;mcpEditing=null;await refreshCapabilities();toast(editing?"配置已更新，请重新启用并授权":"服务器已添加")
}catch(e){showError(e)}finally{b.disabled=false}};

// Discovery stays outside periodic library refresh: explicit scope, reviewed
// candidates, and content fingerprints; no private resource background scan.
let discoveryScope=null,discoveryItems=[],discoveryEpoch=0;
const discoverySelected=new Set();
function resetResourceDiscovery(){
 discoveryEpoch++;discoveryScope=null;discoveryItems=[];discoverySelected.clear();
 $("resource-discover-list").replaceChildren();$("resource-discover-status").textContent="";
 $("resource-discover-import").disabled=true;
}
async function syncDiscoveryWorkspace(){
 resetResourceDiscovery();
 const project=$("resource-discover-scope").value==="project",target=$("resource-discover-node").value;
 $("resource-discover-workspace-row").hidden=!project;
 if(!project)return;
 const epoch=discoveryEpoch;
 const ws=target==="local"?await api("/workspaces"):[{name:"remote",root:"远端默认目录"}];
 if(epoch!==discoveryEpoch)return;
 capFillSelect($("resource-discover-workspace"),ws.map(w=>[w.name,w.name+" · "+w.root]));
}
$("resource-discover-open").onclick=async()=>{
 try{
  $("resource-discover-pane").hidden=false;
  capFillSelect($("resource-discover-node"),[["local","本机"],...(capData?.ssh_nodes||[]).map(n=>[n,n])]);
  await syncDiscoveryWorkspace();
 }catch(e){showError(e)}
};
$("resource-discover-close").onclick=()=>{resetResourceDiscovery();$("resource-discover-pane").hidden=true};
$("resource-discover-node").onchange=$("resource-discover-scope").onchange=()=>syncDiscoveryWorkspace().catch(showError);
$("resource-discover-workspace").onchange=resetResourceDiscovery;
function renderResourceDiscovery(){
 const box=$("resource-discover-list");box.replaceChildren();
 const labels={ready:"可导入",blocked:"暂不支持",available:"已安装",imported:"已导入",changed:"来源已变化"};
 for(const c of discoveryItems){
  const row=node("div",undefined,"cap-item"),line=node("div",undefined,"cap-row"),who=node("div",undefined,"cap-who");
  const title=node("div",undefined,"cap-title");
  title.append(node("strong",c.name),node("span",c.kind+" · "+(labels[c.state]||c.state),"tag"));
  who.append(title,node("div",c.summary,"cap-muted"),node("div",c.origin.node+" · "+c.origin.path,"cap-muted"));
  if(c.message)who.append(node("div",c.message,"cap-muted"));
  if(c.files?.length){
   const files=node("details");files.append(node("summary","文件清单（"+c.files.length+"）"));
   files.append(node("pre",c.files.map(f=>decodeURIComponent(f.uri.split("/").slice(5).join("/"))+" · "+f.size+" B").join("\n"),"pg-pre"));who.append(files);
  }
  line.append(who);
  if(c.state==="ready"||(c.state==="changed"&&c.can_update)){
   const cb=document.createElement("input");cb.type="checkbox";cb.checked=discoverySelected.has(c.origin.key);
   cb.setAttribute("aria-label","选择 "+c.name);
   cb.onchange=()=>{if(cb.checked)discoverySelected.add(c.origin.key);else discoverySelected.delete(c.origin.key);$("resource-discover-import").disabled=!discoverySelected.size||discoverySelected.size>20;};
   line.append(cb);
  }
  row.append(line);box.append(row);
 }
 $("resource-discover-import").disabled=!discoverySelected.size||discoverySelected.size>20;
}
$("resource-discover-form").onsubmit=async e=>{
 e.preventDefault();resetResourceDiscovery();
 const epoch=discoveryEpoch,b=e.currentTarget.querySelector('[type=submit]');
 const scope={scope:$("resource-discover-scope").value,node:$("resource-discover-node").value};
 if(scope.scope==="project")scope.workspace=$("resource-discover-workspace").value;
 b.disabled=true;$("resource-discover-status").textContent="读取所选来源…";
 try{
  const v=await api("/resources/discover","POST",scope);if(epoch!==discoveryEpoch)return;
  discoveryScope=scope;discoveryItems=v.candidates||[];
  $("resource-discover-status").textContent=discoveryItems.length+" 项资源"+(v.warnings?.length?" · "+v.warnings.join("；"):"");
  renderResourceDiscovery();
 }catch(e){if(epoch===discoveryEpoch)$("resource-discover-status").textContent=e.message||String(e)}
 finally{b.disabled=false}
};
$("resource-discover-import").onclick=async()=>{
 const b=$("resource-discover-import"),epoch=discoveryEpoch,scope=discoveryScope;
 if(!scope||!discoverySelected.size||discoverySelected.size>20)return;
 b.disabled=true;
 try{
  const selected=discoveryItems.filter(c=>discoverySelected.has(c.origin.key)).map(c=>({key:c.origin.key,digest:c.origin.digest,revision:c.revision||0,update:c.state==="changed"}));
  if(selected.some(x=>x.update)&&!confirm("更新所选已导入资源？将替换当前配置或快照，清除已有分配并保持关闭。"))return;
  const res=await api("/resources/import","POST",{...scope,selected});
  if(epoch!==discoveryEpoch)return;
  const v=await api("/resources/discover","POST",scope);if(epoch!==discoveryEpoch)return;
  discoveryItems=v.candidates||[];discoverySelected.clear();renderResourceDiscovery();
  $("resource-discover-status").textContent=(res.results||[]).map(x=>x.state==="updated"?"已更新":x.state==="imported"?"已导入":x.state==="already_imported"?"已存在":x.message).join("；")+(v.warnings?.length?" · "+v.warnings.join("；"):"");
  await refreshCapabilities();
 }catch(e){showError(e)}finally{if(epoch===discoveryEpoch)b.disabled=!discoverySelected.size||discoverySelected.size>20}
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
async function loadUpgradeNotes(u){
 const epoch=++releaseNotesEpoch,box=$("update-modal-notes"),status=$("update-history-status");
 renderReleaseNotes(box,[{version:u.latest,notes:u.notes}]);status.hidden=false;status.textContent="正在读取跨版本说明…";
 try{
  const result=await api("/update/history?scope=upgrade&target="+encodeURIComponent(u.latest));
  if(epoch!==releaseNotesEpoch||$("update-backdrop").hidden)return;
  const releases=result.releases||[];
  if(!releases.some(x=>x.version===u.latest))releases.unshift({version:u.latest,notes:u.notes});
  renderReleaseNotes(box,releases);
  status.hidden=!!result.complete;status.textContent=result.message||"部分历史说明暂不可用。";
 }catch(e){if(epoch===releaseNotesEpoch&&!$("update-backdrop").hidden)status.textContent="历史说明暂不可用，已保留目标版本说明。"}
}
async function loadReleaseHistory(){
 const epoch=++releaseHistoryEpoch,box=$("release-history-content"),status=$("release-history-status");
 box.replaceChildren();status.textContent="正在读取更新历史…";
 try{
  const result=await api("/update/history?scope=recent&limit="+encodeURIComponent($("release-history-limit").value));
  if(epoch!==releaseHistoryEpoch||$("release-history-backdrop").hidden)return;
  renderReleaseNotes(box,result.releases||[]);status.textContent=result.message||"正式版本 · 由新到旧";
 }catch(e){if(epoch===releaseHistoryEpoch)status.textContent="更新历史暂不可用，请稍后重试。"}
}
$("release-history-open").onclick=()=>{$("release-history-backdrop").hidden=false;loadReleaseHistory()};
$("release-history-close").onclick=()=>{++releaseHistoryEpoch;$("release-history-backdrop").hidden=true};
$("release-history-limit").onchange=loadReleaseHistory;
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
    else {updateWaitingReload=false;if(!updateReloadIssued)refreshUpdateStatus()}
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
