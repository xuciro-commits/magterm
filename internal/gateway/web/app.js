"use strict";
const $ = id => document.getElementById(id);

let token = "", me = null, activeNode = "local";
let workspaces = [], jobs = [], runtimeInfo = null, fleetNodes = [], tsInfo = null, sshHosts = [];
let selected = "", offset = 0, loading = false, polling = false, autoScroll = true, sseAbort = null;
let jobFilterState = "all", activeStreamFilter = "all", lastMetaFetch = 0, nodeFormMode = "reliable_ssh";
const sessionKey = "quickrun.console.session";
const themeKey = "quickrun.console.theme";

/* ==================== THEME & TOASTS ==================== */
function applyTheme(t) {
  document.documentElement.dataset.theme = t === "light" ? "light" : "dark";
  try { localStorage.setItem(themeKey, document.documentElement.dataset.theme); } catch {}
}
try {
  const savedTheme = localStorage.getItem(themeKey);
  if (savedTheme) applyTheme(savedTheme);
} catch {}
$("theme-toggle").onclick = () => {
  applyTheme(document.documentElement.dataset.theme === "light" ? "dark" : "light");
};

function toast(msg) {
  const stack = $("toast-stack");
  if (!stack) return;
  const el = node("div", msg, "toast");
  stack.append(el);
  setTimeout(() => el.remove(), 2800);
}

function savedToken() { try { return sessionStorage.getItem(sessionKey) || ""; } catch { return ""; } }
function rememberToken(value) {
  try {
    if (value) sessionStorage.setItem(sessionKey, value);
    else sessionStorage.removeItem(sessionKey);
  } catch {}
}

const active = j => ["starting", "running"].includes(j.state);
const stateLabel = s => ({
  starting: "启动中",
  running: "运行中",
  succeeded: "成功",
  failed: "非零退出",
  cancelled: "已终止",
  timed_out: "已超时",
  lost: "已失联"
}[s] || s);

function formatDuration(ms) {
  if (!Number.isFinite(ms) || ms < 0) return "";
  if (ms < 1000) return ms + "ms";
  if (ms < 60000) return (ms / 1000).toFixed(1) + "s";
  return Math.floor(ms / 60000) + "m" + Math.round((ms % 60000) / 1000) + "s";
}

function node(tag, text, cls) {
  const n = document.createElement(tag);
  if (text !== undefined) n.textContent = text;
  if (cls) n.className = cls;
  return n;
}
function showError(e) { $("error").textContent = e.message || String(e); $("error").hidden = false; }
function clearError() { $("error").hidden = true; }

function nodePath(path) {
  if (!activeNode || activeNode === "local") return path;
  return path + (path.includes("?") ? "&" : "?") + "node=" + encodeURIComponent(activeNode);
}

async function api(path, method = "GET", body) {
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

/* ==================== NAVIGATION, NODE SWITCHING & AUTH ==================== */
function panel(name) {
  if (name === "clients" && !me?.admin) return;
  for (const el of document.querySelectorAll(".panel")) el.hidden = el.id !== name;
  for (const el of document.querySelectorAll(".nav")) el.classList.toggle("selected", el.dataset.panel === name);
  clearError();
  if (name === "workspaces") refreshFleet(true).catch(() => {});
  if (name === "clients") renderGrantNodeCheckboxes($("new-grant-nodes"), ["local"]);
  if (name === "playground") renderPlaygroundCatalog();
}

function syncActiveNodeChrome() {
  const isRemote = activeNode !== "local";
  const info = fleetNodes.find(n => n.name === activeNode);
  const switcher = $("active-node-select").closest(".node-switcher");
  if (switcher) switcher.classList.toggle("is-remote", isRemote);
  $("active-node-dot").className = "node-dot " + (!info || info.online ? (isRemote ? "remote" : "online") : "offline");

  $("daemon-pill").classList.toggle("is-remote", isRemote);
  $("daemon-label").textContent = isRemote
    ? ("远端节点: " + (info?.label || activeNode))
    : ("主控在线 :" + (location.port || "18780"));
  $("slot-title").textContent = isRemote ? ("节点 " + activeNode + " 槽位") : "并发进程槽位";
  $("ws-layer-node").textContent = activeNode;
  $("remote-context-bar").hidden = !isRemote;
  if (isRemote) {
    $("remote-banner-title").textContent = "正在操控远端节点：" + (info?.label || activeNode);
    $("remote-banner-sub").textContent = (info?.url || "") + (info?.latency_ms ? " · 延迟 " + info.latency_ms + "ms" : "") + " · 原生命令与 PTY 终端语义与本机完全一致";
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

function logout() {
  rememberToken("");
  closeEditClient();
  closeRotate();
  resetWorkspaceEditor();
  resetNodeEditor();
  detailName = "";
  tunnels = [];
  locals = [];
  clientsCache = [];
  fleetNodes = [];
  activeNode = "local";
  $("runtime-key").value = "";
  $("client-editor").hidden = true;
  $("client-detail").hidden = true;
  $("node-editor-card").hidden = true;
  token = "";
  me = null;
  stopJobSSE();
  selected = "";
  offset = 0;
  $("issued-token").value = "";
  $("issued").hidden = true;
  $("output").textContent = "";
  $("console").hidden = true;
  $("top-omnibox-wrap").hidden = true;
  $("login").hidden = false;
  $("logout").hidden = true;
  $("identity").textContent = "";
  $("token").value = "";
}
$("logout").onclick = logout;

$("copy-cli-cmd").onclick = async () => {
  try { await navigator.clipboard.writeText("quickrun token"); toast("已复制：quickrun token"); } catch {}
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

async function loginWith(value, restoring = false) {
  const form = $("login-form"), button = form.querySelector("button");
  button.disabled = true;
  $("token").disabled = true;
  $("login-error").textContent = restoring ? "正在恢复登录会话…" : "";
  token = value;
  try {
    me = await api("/me");
    rememberToken(value);
    $("token").value = "";
    $("login").hidden = true;
    $("console").hidden = false;
    $("top-omnibox-wrap").hidden = false;
    $("logout").hidden = false;
    $("identity").textContent = me.admin ? "本机管理员" : me.name;
    if (me.version) {
      $("version-badge").textContent = "KERNEL v" + me.version;
      $("footer-ver").textContent = "v" + me.version;
    }
    const shBase = (me.shell || "/bin/zsh").split("/").pop();
    $("stat-shell").textContent = shBase;
    const scopedPort = me.scoped_mcp_port || 18781;
    $("admin-listen-url").textContent = location.host;
    $("scoped-mcp-url").textContent = "127.0.0.1:" + scopedPort + "/mcp";
    $("ts-scoped-port").textContent = ":" + scopedPort + "/mcp";
    $("stat-ingress-sub").textContent = (me.allow_remote ? "已开内网监听" : "管理口仅回环") + " · 受限口 :" + scopedPort;
    for (const el of document.querySelectorAll(".admin-only")) el.hidden = !me.admin;
    syncActiveNodeChrome();
    panel("overview");
  } catch (err) {
    if (!restoring || err.status === 401 || err.status === 403) logout();
    else { token = ""; me = null; }
    $("login-error").textContent = restoring && err.status !== 401 && err.status !== 403
      ? "暂时无法恢复登录，请重试或刷新页面。"
      : err.message;
    return;
  } finally {
    button.disabled = false;
    $("token").disabled = false;
  }
  try { await refresh(true); } catch (err) { showError(err); }
}

$("login-form").onsubmit = e => {
  e.preventDefault();
  const value = $("token").value.trim();
  if (value) loginWith(value);
};

for (const el of document.querySelectorAll(".nav")) el.onclick = () => panel(el.dataset.panel);
$("goto-all-jobs").onclick = () => panel("jobs");
$("stat-session-card").onclick = () => panel("jobs");
$("stat-client-card").onclick = () => { if (me?.admin) panel("clients"); };
$("stat-node-card").onclick = () => panel("workspaces");
$("stat-ingress-card").onclick = () => panel("workspaces");
$("refresh").onclick = () => refresh(true).then(() => toast("已同步最新状态")).catch(showError);
$("refresh-env-btn").onclick = async () => {
  try {
    const r = await api("/env/refresh", "POST");
    toast("已重新加载用户登录环境 (" + r.vars + " 项变量)");
  } catch (e) { showError(e); }
};
$("copy-scoped-endpoint").onclick = async () => {
  try {
    await navigator.clipboard.writeText("http://" + $("scoped-mcp-url").textContent);
    toast("已复制受限远程 MCP 地址");
  } catch {}
};

/* ==================== COMMAND PARSER & WORKSPACE POLICY ==================== */
function tokenizeArgv(input) {
  const out = [];
  let cur = "", quote = "", escaped = false;
  for (let i = 0; i < input.length; i++) {
    const ch = input[i];
    if (escaped) { cur += ch; escaped = false; continue; }
    if (ch === "\\" && quote !== "'") { escaped = true; continue; }
    if (quote) {
      if (ch === quote) quote = "";
      else cur += ch;
      continue;
    }
    if (ch === "'" || ch === '"') { quote = ch; continue; }
    if (/\s/.test(ch)) {
      if (cur.length) { out.push(cur); cur = ""; }
      continue;
    }
    cur += ch;
  }
  if (cur.length) out.push(cur);
  return out;
}

function parseCommandInput(raw, uiMode) {
  const trimmed = raw.trim();
  if (!trimmed) throw new Error("请输入原生命令。");
  if (trimmed.startsWith("[")) {
    const parsed = JSON.parse(trimmed);
    if (!Array.isArray(parsed) || !parsed.length || parsed.some(x => typeof x !== "string")) {
      throw new Error("请输入由字符串组成的非空 JSON 数组。");
    }
    return { argv: parsed, mode: uiMode === "pty" ? "pty" : uiMode === "stream" ? "stream" : "exec" };
  }
  if (uiMode === "argv") {
    const argv = tokenizeArgv(trimmed);
    if (!argv.length) throw new Error("无法分词命令参数。");
    return { argv, mode: "exec" };
  }
  return {
    command: raw,
    mode: uiMode === "pty" ? "pty" : uiMode === "stream" ? "stream" : "exec"
  };
}

function fillSelect(el, allowAllLabel) {
  if (!el) return;
  const prev = el.value;
  el.replaceChildren();
  if (allowAllLabel) {
    const allOpt = node("option", allowAllLabel);
    allOpt.value = "";
    el.append(allOpt);
  } else if (!workspaces.length) {
    const o = node("option", "暂无工作区");
    o.value = "";
    el.append(o);
  }
  for (const w of workspaces) {
    const o = node("option", w.name);
    o.value = w.name;
    el.append(o);
  }
  if ([...el.options].some(o => o.value === prev)) el.value = prev;
}

function currentWorkspace() {
  return workspaces.find(w => w.name === $("workspace").value);
}

function policy() {
  const w = currentWorkspace();
  const modeSel = $("mode");
  for (const opt of modeSel.options) {
    if (opt.value !== "argv") opt.disabled = !w?.shell;
  }
  const syncKey = activeNode + ":" + (w?.name || "");
  if (w?.shell && modeSel.dataset.wsSynced !== syncKey) {
    modeSel.value = "shell";
    modeSel.dataset.wsSynced = syncKey;
  } else if (!w?.shell) {
    modeSel.value = "argv";
    modeSel.dataset.wsSynced = syncKey;
  }
  $("launcher-mode-pill").textContent = (activeNode !== "local" ? activeNode + " · " : "") + (w?.shell ? "⚡ 原生登录环境" : "受限白名单");
  $("policy").replaceChildren();
  if (!w) {
    $("policy").textContent = "请先在「目录与节点」添加至少一个工作区目录。";
  } else {
    $("policy").append(node("span", "[" + activeNode + "] 根目录：" + w.root + " · " + (w.shell ? "已开启完整 Shell / PTY" : "白名单程序：" + ((w.programs || []).join(", ") || "未配置"))));
    if (!w.shell && me?.admin) {
      const up = node("span", " · 一键开启完整 Shell →", "text-action");
      up.onclick = () => enableWorkspaceShell(w);
      $("policy").append(up);
    }
  }
  document.querySelector("#execute-form button").disabled = !w;
}

$("workspace").onchange = () => { $("mode").dataset.wsSynced = ""; policy(); renderCircuit(); };
$("command").addEventListener("keydown", e => {
  if ((e.metaKey || e.ctrlKey) && e.key === "Enter") {
    e.preventDefault();
    $("execute-form").requestSubmit();
  }
});

/* ==================== FLEET NODES, TAILSCALE & WORKSPACES ==================== */
function populateNodeSelects() {
  const list = fleetNodes.length ? fleetNodes : [{ name: "local", label: "本机 (local)", online: true, is_local: true }];
  const topSel = $("active-node-select");
  topSel.replaceChildren();
  for (const n of list) {
    const o = node("option", (n.is_local ? "🖥 " : (n.online ? "🟢 " : "🔴 ")) + (n.label || n.name));
    o.value = n.name;
    topSel.append(o);
  }
  if ([...topSel.options].some(o => o.value === activeNode)) topSel.value = activeNode;
  else { activeNode = "local"; topSel.value = "local"; }

  const onlineCount = list.filter(n => n.online).length;
  $("stat-nodes").textContent = onlineCount + " / " + list.length;
  const remOnline = list.filter(n => !n.is_local && n.online);
  $("stat-nodes-sub").textContent = remOnline.length
    ? ("本机 0ms · 远端 " + remOnline.map(n => n.name + " " + n.latency_ms + "ms").join(", "))
    : "本机直连 0ms · 点击挂载远端设备";
  $("badge-infra").textContent = list.length;
  syncActiveNodeChrome();
}

function renderTailscaleCard() {
  if (!tsInfo || !me?.admin) return;
  const badge = $("ts-state-badge");
  const st = tsInfo.backend_state || "NotInstalled";
  badge.textContent = st === "Running"
    ? ("Tailnet 在线" + (tsInfo.self_dns_name ? " · " + tsInfo.self_dns_name : ""))
    : st === "NotInstalled" ? "未装 Tailscale CLI · 受限入口已就绪" : ("Tailscale: " + st);
  badge.className = "tag push-right " + (st === "Running" ? "active" : "running");
  $("ts-scoped-port").textContent = ":" + tsInfo.scoped_mcp_port + "/mcp";
  $("ts-funnel-cmd").textContent = tsInfo.funnel_command;
  $("ts-aperture-pre").textContent = tsInfo.aperture_snippet || "";

  const peersWrap = $("ts-peers-wrap"), peersList = $("ts-peers-list");
  peersList.replaceChildren();
  const peers = tsInfo.peers || [];
  peersWrap.hidden = !peers.length;
  for (const p of peers) {
    const ip = (p.tailscale_ips || [])[0] || p.dns_name;
    const chip = node("span", (p.online ? "🟢 " : "⚪ ") + p.hostname + " (" + p.os + " · " + ip + ")", "chip-btn");
    chip.onclick = () => {
      resetNodeEditor();
      $("node-editor-card").hidden = false;
      selectNodeMode("reliable_ssh");
      const safeName = p.hostname.toLowerCase().replace(/[^a-z0-9_-]/g, "-").slice(0, 48);
      $("node-name").value = safeName;
      $("node-label").value = p.hostname + " (" + p.os + ")";
      $("node-ssh-target").value = sshHosts.find(h => h.alias === p.hostname) ? p.hostname : ip;
      $("node-tags").value = ["tailnet", p.os].filter(Boolean).join(", ");
      $("node-submit-btn").focus();
    };
    peersList.append(chip);
  }
}

function renderSSHHostCandidates() {
  const wrap = $("ssh-hosts-wrap"), box = $("ssh-hosts-list");
  if (!wrap || !box) return;
  box.replaceChildren();
  const registered = new Set(fleetNodes.map(n => n.name));
  if (!sshHosts.length) { wrap.hidden = true; return; }
  wrap.hidden = false;
  for (const h of sshHosts) {
    const safeId = h.alias.toLowerCase().replace(/[^a-z0-9_-]/g, "-").replace(/^[^a-z0-9]+/, "n").slice(0, 48) || "ssh-host";
    const target = h.source === "ssh_config" ? h.alias : (h.user ? h.user + "@" + h.hostname : h.hostname);
    const labelTxt = (registered.has(safeId) ? "✓ " : "⚡ ") + h.alias + (h.hostname && h.hostname !== h.alias ? " (" + (h.user ? h.user + "@" : "") + h.hostname + ")" : "");
    const chip = node("span", labelTxt, "chip-btn");
    chip.onclick = () => {
      resetNodeEditor();
      $("node-editor-card").hidden = false;
      selectNodeMode("reliable_ssh");
      $("node-name").value = safeId;
      $("node-label").value = h.alias + (h.os ? " (" + h.os + ")" : " 远程主机");
      $("node-ssh-target").value = target;
      $("node-ssh-port").value = h.port || 0;
      $("node-default-cwd").value = "~";
      $("node-tags").value = [h.source === "tailscale" ? "tailnet" : "ssh", h.os || ""].filter(Boolean).join(", ");
      $("node-submit-btn").focus();
    };
    box.append(chip);
  }
}

const connStateText = s => ({
  ready: "复用就绪",
  connecting: "握手中",
  reconnecting: "自动重连中",
  offline: "离线待命",
  idle: "空闲"
}[s] || s);

function renderNodesMatrix() {
  const grid = $("node-cards");
  if (!grid) return;
  grid.replaceChildren();
  const list = fleetNodes.length ? fleetNodes : [{
    name: "local", label: "本机 (local)", mode: "local", url: location.origin,
    is_local: true, online: true, state: "online", conn_state: "ready", latency_ms: 0, runtime: runtimeInfo, workspaces
  }];
  for (const n of list) {
    const isCur = n.name === activeNode;
    const card = node("article", undefined, "ws-card" + (isCur ? (n.is_local ? " active-target" : " remote-target") : ""));
    const top = node("div", undefined, "ws-top");
    const tWrap = node("div");
    tWrap.append(
      node("h3", (n.label || n.name) + (n.is_local ? " · 本机主控" : "")),
      node("div", n.name + " · " + (n.url || n.ssh_target || ""), "ws-root-path")
    );
    const tagCls = n.online ? "active" : n.state === "auth_error" ? "failed" : "running";
    const statusBadge = n.online
      ? ((n.is_local ? "本机 " : connStateText(n.conn_state || "ready") + " · ") + n.latency_ms + "ms")
      : (connStateText(n.conn_state || "offline") + (n.message ? " · " + n.message : ""));
    top.append(tWrap, node("span", statusBadge, "tag " + tagCls));
    card.append(top);

    const pills = node("div", undefined, "stack-row");
    const mLabel = n.mode === "reliable_ssh" ? "⚡ Reliable SSH · 断网续跑"
      : n.mode === "ssh" ? "⚡ Native SSH · 免装直连"
      : n.mode === "tailscale" ? "Tailscale 网关"
      : n.mode === "direct" ? "HTTP 网关"
      : "Local";
    pills.append(node("span", mLabel, "tool-pill"));
    if (n.runtime) {
      pills.append(
        node("span", n.runtime.os + "/" + n.runtime.arch + " · " + n.runtime.cpus + " 核", "tool-pill"),
        node("span", (n.runtime.shell || "sh").split("/").pop(), "tool-pill"),
        node("span", n.runtime.version === "native-ssh" ? "ControlMaster 复用" : ("v" + n.runtime.version), "tool-pill")
      );
    }
    for (const w of n.workspaces || []) pills.append(node("span", "📁 " + (w.root || w.name), "tool-pill"));
    card.append(pills);

    const foot = node("div", undefined, "ws-footer");
    const useBtn = node("button", isCur ? "✓ 当前观测节点" : "切换至此节点", isCur ? "primary small-btn" : "secondary small-btn");
    useBtn.type = "button";
    useBtn.onclick = () => switchActiveNode(n.name);
    foot.append(useBtn);

    if (!n.is_local) {
      const pingBtn = node("button", "探测延迟", "quiet small-btn");
      pingBtn.type = "button";
      pingBtn.onclick = async () => {
        try {
          const v = await api("/nodes/" + encodeURIComponent(n.name) + "/ping", "POST");
          toast(n.name + ": " + (v.message || v.state));
          await refreshFleet(false);
        } catch (e) { showError(e); }
      };
      foot.append(pingBtn);
      if (me?.admin) {
        const editBtn = node("button", "编辑", "quiet small-btn");
        editBtn.type = "button";
        editBtn.onclick = () => startEditNode(n);
        const delBtn = node("button", "移除", "danger small-btn");
        delBtn.type = "button";
        delBtn.onclick = async () => {
          if (!confirm("确定移除节点「" + n.name + "」吗？")) return;
          try {
            await api("/nodes/" + encodeURIComponent(n.name), "DELETE");
            if (activeNode === n.name) await switchActiveNode("local");
            await refreshFleet(false);
            toast("已移除节点：" + n.name);
          } catch (e) { showError(e); }
        };
        foot.append(editBtn, delBtn);
      }
    }
    card.append(foot);
    grid.append(card);
  }
}

async function refreshFleet(withTailscale = false) {
  const tasks = [api("/nodes")];
  if (withTailscale && me?.admin) {
    tasks.push(api("/tailscale"));
    tasks.push(api("/ssh-hosts"));
  }
  const [nr, tr, sr] = await Promise.allSettled(tasks);
  if (nr.status === "fulfilled") fleetNodes = nr.value;
  if (tr && tr.status === "fulfilled") { tsInfo = tr.value; renderTailscaleCard(); }
  if (sr && sr.status === "fulfilled") { sshHosts = sr.value || []; }
  populateNodeSelects();
  renderSSHHostCandidates();
  renderNodesMatrix();
  renderCircuit();
}

function selectNodeMode(m) {
  nodeFormMode = m;
  for (const b of document.querySelectorAll("#node-mode-tabs .seg")) b.classList.toggle("active", b.dataset.nmode === m);
  const isNativeSSH = m === "reliable_ssh" || m === "ssh";
  $("node-ssh-row").hidden = !isNativeSSH;
  $("node-ssh-target").required = isNativeSSH;
  $("node-url-row").hidden = isNativeSSH;
  $("node-url").required = !isNativeSSH;
  $("node-token-wrap").hidden = isNativeSSH;
  $("remote-boot-bar").hidden = isNativeSSH;
  const editing = Boolean($("node-editing-id").value);
  $("node-token").required = !isNativeSSH && !editing;
}

function resetNodeEditor() {
  $("node-editing-id").value = "";
  $("node-editor-title").textContent = "一键挂载远端计算机节点";
  $("node-name").disabled = false;
  $("node-form").reset();
  $("node-default-cwd").value = "~";
  $("node-ssh-port").value = "0";
  $("node-token").placeholder = "粘贴远端 QuickRun 节点的令牌";
  $("node-submit-btn").textContent = "探测 SSH 复用延迟并挂载节点";
  selectNodeMode("reliable_ssh");
}

function startEditNode(n) {
  resetNodeEditor();
  $("node-editor-card").hidden = false;
  $("node-editing-id").value = n.name;
  $("node-editor-title").textContent = "编辑节点：" + n.name;
  $("node-name").value = n.name;
  $("node-name").disabled = true;
  $("node-label").value = n.label || n.name;
  $("node-tags").value = (n.tags || []).join(", ");
  const modeVal = ["reliable_ssh", "ssh", "tailscale"].includes(n.mode) ? n.mode : "tailscale";
  selectNodeMode(modeVal);
  if (modeVal === "reliable_ssh" || modeVal === "ssh") {
    $("node-ssh-target").value = n.ssh_target || "";
    $("node-ssh-port").value = n.ssh_port || 0;
    $("node-default-cwd").value = n.default_cwd || "~";
  } else {
    $("node-url").value = n.url || "";
  }
  $("node-token").required = false;
  $("node-token").placeholder = "留空保持原令牌不变";
  $("node-submit-btn").textContent = "保存节点修改";
}

$("open-add-node").onclick = () => {
  panel("workspaces");
  resetNodeEditor();
  $("node-editor-card").hidden = false;
  renderSSHHostCandidates();
  $("node-name").focus();
};
$("cancel-node-edit").onclick = () => { resetNodeEditor(); $("node-editor-card").hidden = true; };
$("refresh-nodes-btn").onclick = () => refreshFleet(true).then(() => toast("已完成节点探测")).catch(showError);
for (const b of document.querySelectorAll("#node-mode-tabs .seg")) b.onclick = () => selectNodeMode(b.dataset.nmode);
$("copy-remote-boot").onclick = async () => { try { await navigator.clipboard.writeText($("remote-boot-hint").textContent); toast("已复制远端启动命令"); } catch {} };
$("copy-funnel-cmd").onclick = async () => { try { await navigator.clipboard.writeText(tsInfo?.funnel_command || $("ts-funnel-cmd").textContent); toast("已复制 Funnel 命令"); } catch {} };
$("copy-serve-cmd").onclick = async () => {
  const cmd = tsInfo?.serve_command || $("ts-funnel-cmd").textContent.replace("funnel", "serve");
  try { await navigator.clipboard.writeText(cmd); toast("已复制 Serve 命令"); } catch {}
};
$("copy-aperture-btn").onclick = async () => { try { await navigator.clipboard.writeText($("ts-aperture-pre").textContent); toast("已复制 Aperture 配置"); } catch {} };

$("node-form").onsubmit = async e => {
  e.preventDefault();
  clearError();
  const btn = $("node-submit-btn");
  btn.disabled = true;
  const editing = $("node-editing-id").value;
  const isNativeSSH = nodeFormMode === "reliable_ssh" || nodeFormMode === "ssh";
  const payload = {
    name: (editing || $("node-name").value).trim(),
    label: $("node-label").value.trim(),
    mode: nodeFormMode,
    tags: $("node-tags").value.split(",").map(x => x.trim()).filter(Boolean)
  };
  if (isNativeSSH) {
    payload.ssh_target = $("node-ssh-target").value.trim();
    payload.ssh_port = Number($("node-ssh-port").value) || 0;
    payload.default_cwd = ($("node-default-cwd").value || "~").trim();
  } else {
    payload.url = $("node-url").value.trim();
    payload.token = $("node-token").value.trim();
  }
  try {
    const v = editing
      ? await api("/nodes/" + encodeURIComponent(editing), "PATCH", payload)
      : await api("/nodes", "POST", payload);
    resetNodeEditor();
    $("node-editor-card").hidden = true;
    await refreshFleet(false);
    toast((editing ? "已更新节点 " : "已挂载节点 ") + v.name + " (" + (v.message || v.state) + ")");
  } catch (err) { showError(err); } finally { btn.disabled = false; }
};

/* Workspaces */
let clientsCache = [];

function renderCircuit() {
  const cBox = $("circuit-clients"), nBox = $("circuit-nodes"), wBox = $("circuit-workspaces");
  cBox.replaceChildren();
  nBox.replaceChildren();
  wBox.replaceChildren();

  if (!me?.admin) {
    const n = node("div", undefined, "circuit-node selected");
    n.append(node("i", undefined, "online"), node("span", me?.name || "当前客户端"), node("small", me?.workspace || ""));
    cBox.append(n);
  } else if (!clientsCache.filter(c => !c.revoked).length) {
    const addBtn = node("div", "＋ 分步添加首个 AI 客户端", "circuit-node");
    addBtn.onclick = () => { panel("clients"); $("add-client").click(); };
    cBox.append(addBtn);
  } else {
    for (const c of clientsCache) {
      if (c.revoked) continue;
      const t = tunnels.find(x => x.name === c.name);
      const l = locals.find(x => x.name === c.name);
      const isOnline = (t && t.state === "ready") || (l && ["connected", "running"].includes(l.state));
      const isBusy = l && l.state === "running";
      const g = c.grants || { allow_pty: true, allowed_nodes: ["local"], allow_remote_ingress: false };
      const summary = [
        g.allow_pty ? "PTY" : "NoPTY",
        (g.allowed_nodes || ["local"]).join(","),
        g.allow_remote_ingress ? ":18781✓" : "仅本机"
      ].join("·");
      const item = node("div", undefined, "circuit-node");
      item.append(
        node("i", undefined, isBusy ? "busy" : isOnline ? "online" : ""),
        node("span", c.label || c.name),
        node("small", summary)
      );
      item.onclick = () => { detailName = c.name; panel("clients"); renderTunnelDetail(); };
      cBox.append(item);
    }
  }

  const nodesList = fleetNodes.length ? fleetNodes : [{ name: "local", online: true, is_local: true }];
  for (const fn of nodesList) {
    const chip = node("div", undefined, "circuit-node" + (!fn.is_local ? " is-remote" : "") + (fn.name === activeNode ? " selected" : ""));
    chip.append(
      node("i", undefined, fn.online ? (fn.is_local ? "online" : "busy") : "offline"),
      node("span", fn.is_local ? "本机 (local)" : fn.name),
      node("small", fn.is_local ? "0ms" : (fn.online ? fn.latency_ms + "ms" : "离线"))
    );
    chip.onclick = () => switchActiveNode(fn.name);
    nBox.append(chip);
  }

  const curWs = $("workspace").value;
  if (!workspaces.length) {
    const addWs = node("div", "＋ 添加工作区目录", "circuit-node");
    addWs.onclick = () => panel("workspaces");
    wBox.append(addWs);
  } else {
    for (const w of workspaces) {
      const item = node("div", undefined, "circuit-node" + (w.name === curWs ? " selected" : ""));
      item.append(
        node("i", undefined, w.shell ? "online" : ""),
        node("span", w.name),
        node("small", w.shell ? "完整 Shell" : "白名单")
      );
      item.onclick = () => { $("workspace").value = w.name; $("workspace").onchange(); };
      wBox.append(item);
    }
  }
}

async function enableWorkspaceShell(w) {
  try {
    await api(nodePath("/workspaces/" + encodeURIComponent(w.name)), "PATCH", {
      name: w.name, root: w.root, shell: true, programs: w.programs || []
    });
    toast("已为目录「" + w.name + "」开启完整原生 Shell 权限");
    await refresh(true);
  } catch (e) { showError(e); }
}

async function startNewSession(mode = "pty", wsName = "") {
  const targetWs = wsName || $("workspace").value || workspaces.find(w => w.shell)?.name || workspaces[0]?.name;
  if (!targetWs) { showError(new Error("请先添加开启了完整 Shell 的工作区目录")); return; }
  try {
    const ch = await api(nodePath("/sessions"), "POST", { workspace: targetWs, mode });
    toast("已开启持久 " + (mode === "pty" ? "PTY 交互终端" : "Pipe 会话"));
    await refresh();
    await openJob(ch.job.id);
    $("term-stdin-input").focus();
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

  const grid = $("workspace-cards");
  grid.replaceChildren();
  for (const w of workspaces) {
    const card = node("article", undefined, "ws-card");
    const top = node("div", undefined, "ws-top");
    const titleWrap = node("div");
    titleWrap.append(
      node("h3", w.name + (activeNode !== "local" ? " @ " + activeNode : "")),
      node("div", w.root, "ws-root-path")
    );
    top.append(titleWrap, node("span", w.shell ? "⚡ 完整 Shell / PTY" : "仅白名单程序", "tag " + (w.shell ? "active" : "running")));
    card.append(top);

    if (!w.shell && (w.programs || []).length) {
      const row = node("div", undefined, "stack-row");
      for (const p of w.programs) row.append(node("span", p, "tool-pill"));
      card.append(row);
    }

    const foot = node("div", undefined, "ws-footer");
    if (w.shell) {
      const ptyBtn = node("button", "开启 PTY 终端", "primary small-btn");
      ptyBtn.type = "button";
      ptyBtn.onclick = () => startNewSession("pty", w.name);
      foot.append(ptyBtn);
    }
    const runBtn = node("button", "去执行命令 ↗", "secondary small-btn");
    runBtn.type = "button";
    runBtn.onclick = () => {
      $("workspace").value = w.name;
      $("workspace").onchange();
      panel("overview");
      $("command").focus();
    };
    foot.append(runBtn);

    if (me?.admin) {
      if (!w.shell) {
        const shBtn = node("button", "开启完整 Shell", "secondary small-btn");
        shBtn.type = "button";
        shBtn.onclick = () => enableWorkspaceShell(w);
        foot.append(shBtn);
      }
      const editBtn = node("button", "编辑", "quiet small-btn");
      editBtn.type = "button";
      editBtn.onclick = () => startEditWorkspace(w);
      const delBtn = node("button", "移除", "danger small-btn");
      delBtn.type = "button";
      delBtn.onclick = async () => {
        if (!confirm("确定移除工作区「" + w.name + "」吗？")) return;
        try {
          await api(nodePath("/workspaces/" + encodeURIComponent(w.name)), "DELETE");
          toast("已移除工作区：" + w.name);
          await refresh(true);
        } catch (e) { showError(e); }
      };
      foot.append(editBtn, delBtn);
    }
    card.append(foot);
    grid.append(card);
  }
  renderCircuit();
}

function startEditWorkspace(w) {
  $("ws-editing-name").value = w.name;
  $("ws-form-title").textContent = "编辑工作区：" + w.name;
  $("ws-name").value = w.name;
  $("ws-name").disabled = true;
  $("ws-root").value = w.root;
  $("ws-programs").value = (w.programs || []).join(", ");
  $("ws-shell").checked = !!w.shell;
  $("ws-submit-btn").textContent = "保存工作区修改";
  $("ws-cancel-edit").hidden = false;
  $("ws-editor-box").scrollIntoView({ behavior: "smooth", block: "nearest" });
}

function resetWorkspaceEditor() {
  $("ws-editing-name").value = "";
  $("ws-form-title").textContent = "添加工作区目录";
  $("ws-name").disabled = false;
  $("workspace-form").reset();
  $("ws-shell").checked = true;
  $("ws-submit-btn").textContent = "保存工作区配置";
  $("ws-cancel-edit").hidden = true;
}

$("ws-cancel-edit").onclick = resetWorkspaceEditor;
$("focus-add-ws").onclick = () => { panel("workspaces"); resetWorkspaceEditor(); $("ws-name").focus(); };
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

/* ==================== LIVE TERMINAL, STREAM SEPARATION & SIGNALS ==================== */
function commandLabel(j) {
  if (j.persistent) return "持久会话 (" + (j.mode || "pty").toUpperCase() + ") · " + (j.spec.command || "shell");
  return j.spec.command || j.spec.argv?.join(" ") || "";
}

function updateSlotMeter(activeCount) {
  $("slot-label").textContent = activeCount + " / 16";
  const leds = $("slot-leds").querySelectorAll("i");
  const litLeds = Math.min(8, Math.ceil(activeCount / 2));
  leds.forEach((el, idx) => el.classList.toggle("lit", idx < litLeds));
}

function renderJobs() {
  const activeJobs = jobs.filter(active);
  const activeSessions = activeJobs.filter(j => j.persistent);
  $("stat-active").textContent = activeJobs.length;
  $("stat-active-sub").textContent = activeSessions.length + " 个持久会话 · " + (activeJobs.length - activeSessions.length) + " 个后台命令 (共 16 槽位)";
  $("badge-jobs").textContent = activeJobs.length || jobs.length;
  updateSlotMeter(activeJobs.length);

  const feed = $("recent-feed");
  feed.replaceChildren();
  if (!jobs.length) {
    feed.append(node("p", "暂无会话或执行记录。点击右上角「开启持久 PTY 终端」或在左侧执行原生命令。", "empty"));
  } else {
    for (const j of jobs.slice(0, 6)) {
      const item = node("div", undefined, "feed-item");
      const main = node("div", undefined, "feed-main");
      const dur = formatDuration((active(j) ? Date.now() : j.updated) - j.created);
      main.append(
        node("div", commandLabel(j), "feed-cmd"),
        node("div", (j.cwd || j.spec.workspace) + (j.pid ? " · PID " + j.pid : "") + (dur ? " · " + dur : ""), "feed-sub")
      );
      const right = node("div", undefined, "feed-right");
      const stText = active(j) && j.persistent ? "会话在线" : stateLabel(j.state) + (j.signal ? " (" + j.signal + ")" : "");
      right.append(node("span", stText, "tag " + j.state));
      item.append(main, right);
      item.onclick = () => openJob(j.id);
      feed.append(item);
    }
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

  $("job-rows").replaceChildren();
  $("jobs-empty").hidden = filtered.length > 0;
  for (const j of filtered) {
    const tr = node("tr", undefined, j.id === selected ? "active-row" : "");
    tr.dataset.job = j.id;
    const cmdCell = node("td", commandLabel(j));
    cmdCell.title = commandLabel(j);
    const modeCell = node("td");
    modeCell.append(
      node("strong", (j.persistent ? "SESSION·" : "") + (j.mode || "exec").toUpperCase()),
      node("div", j.cwd || j.spec.workspace, "hint")
    );
    const stateCell = node("td");
    let badgeText = active(j) && j.persistent ? "在线交互" : stateLabel(j.state);
    if (!active(j) && j.exit_code !== undefined) badgeText += " (exit=" + j.exit_code + ")";
    if (j.signal) badgeText += " [" + j.signal + "]";
    stateCell.append(node("span", badgeText, "tag " + j.state));

    const dur = formatDuration((active(j) ? Date.now() : j.updated) - j.created);
    const actTd = node("td", undefined, "client-actions");
    const openBtn = node("button", active(j) ? "接入终端" : "查看输出", active(j) ? "primary small-btn" : "secondary small-btn");
    openBtn.type = "button";
    openBtn.onclick = e => { e.stopPropagation(); openJob(j.id); };
    actTd.append(openBtn);

    tr.append(cmdCell, modeCell, stateCell, node("td", dur), actTd);
    tr.onclick = () => openJob(j.id);
    $("job-rows").append(tr);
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
  } catch (err) {
    showError(err);
  } finally {
    policy();
  }
};

function stopJobSSE() {
  if (sseAbort) {
    sseAbort.abort();
    sseAbort = null;
  }
}

function applyStreamChunk(v) {
  const j = v.job;
  offset = v.next_cursor ?? v.offset ?? offset;
  const dur = formatDuration((active(j) ? Date.now() : j.updated) - j.created);
  $("detail-title").textContent = commandLabel(j);
  const metaParts = [
    j.node && j.node !== "local" ? "[" + j.node + "]" : (activeNode !== "local" ? "[" + activeNode + "]" : "local"),
    (j.mode || "exec").toUpperCase(),
    j.pid ? "PID " + j.pid : "",
    j.cwd || j.spec.workspace,
    stateLabel(j.state),
    j.exit_code !== undefined ? "exit=" + j.exit_code : "",
    j.last_exit !== undefined ? "last_exit=" + j.last_exit : "",
    j.signal ? "signal=" + j.signal : "",
    dur
  ].filter(Boolean);
  $("detail-meta").textContent = metaParts.join(" · ");

  const isRunning = active(j);
  $("term-signal-bar").hidden = !isRunning;
  const canWriteStdin = isRunning && (j.persistent || j.mode === "pty" || j.mode === "stream");
  $("term-input-form").hidden = !canWriteStdin;
  if (canWriteStdin) {
    const shortCwd = (j.cwd || "").split("/").slice(-2).join("/") || "~";
    $("term-prompt-cwd").textContent = shortCwd + " $";
  }
  $("resize-pty-btn").hidden = j.mode !== "pty";
  if (j.mode === "pty") {
    $("resize-pty-btn").textContent = "窗口 " + (j.cols || 120) + "×" + (j.rows || 36);
  }

  const chunkText = activeStreamFilter === "stdout" ? (v.stdout || "") : activeStreamFilter === "stderr" ? (v.stderr || "") : (v.text || "");
  if (chunkText) {
    $("output").textContent = ($("output").textContent + chunkText).slice(-350000);
    if (autoScroll) $("output").scrollTop = $("output").scrollHeight;
  }
  $("log-note").textContent = [
    j.error || "",
    "SSE 实时流游标 " + offset + " B",
    j.truncated ? "日志已达 128 MiB 上限" : ""
  ].filter(Boolean).join(" · ");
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
  } catch (e) {
    if (!ctrl.signal.aborted) await loadLog().catch(() => {});
  } finally {
    if (sseAbort === ctrl) sseAbort = null;
  }
}

async function openJob(id) {
  stopJobSSE();
  selected = id;
  offset = 0;
  $("output").textContent = "";
  $("log-note").textContent = "";
  $("detail").hidden = false;
  panel("jobs");
  renderJobs();
  await loadLog().catch(showError);
  const j = jobs.find(x => x.id === id);
  if (!j || active(j)) startJobSSE(id);
}

async function loadLog() {
  if (!selected || polling || !me) return;
  polling = true;
  const id = selected;
  try {
    const v = await api(nodePath("/jobs/" + id + "/logs?offset=" + offset + "&stream=" + activeStreamFilter));
    if (id !== selected) return;
    applyStreamChunk(v);
  } finally {
    polling = false;
  }
}

for (const b of document.querySelectorAll("#stream-filter-tabs .seg")) {
  b.onclick = async () => {
    activeStreamFilter = b.dataset.stream;
    for (const x of document.querySelectorAll("#stream-filter-tabs .seg")) x.classList.toggle("active", x === b);
    stopJobSSE();
    offset = 0;
    $("output").textContent = "";
    await loadLog().catch(showError);
    if (selected) startJobSSE(selected);
  };
}

$("term-input-form").onsubmit = async e => {
  e.preventDefault();
  if (!selected) return;
  const raw = $("term-stdin-input").value;
  $("term-stdin-input").value = "";
  try {
    await api(nodePath("/jobs/" + selected + "/io"), "POST", {
      stdin: raw + "\n",
      cursor: offset,
      stream: activeStreamFilter,
      wait_ms: 180
    });
    await loadLog();
    await refresh();
  } catch (err) { showError(err); }
};

for (const btn of document.querySelectorAll("#term-signal-bar [data-sig]")) {
  btn.onclick = async () => {
    if (!selected) return;
    try {
      await api(nodePath("/jobs/" + selected + "/io"), "POST", {
        signal: btn.dataset.sig,
        cursor: offset,
        wait_ms: 150
      });
      toast("已发送信号：" + btn.dataset.sig);
      await loadLog();
      await refresh();
    } catch (e) { showError(e); }
  };
}

$("resize-pty-btn").onclick = async () => {
  const j = jobs.find(x => x.id === selected);
  if (!j) return;
  const cur = (j.cols || 120) + "x" + (j.rows || 36);
  const input = prompt("输入新的伪终端尺寸 (列x行，触发 SIGWINCH)：", cur === "120x36" ? "160x48" : "120x36");
  if (!input) return;
  const m = input.trim().match(/^(\d+)\s*[xX×,]\s*(\d+)$/);
  if (!m) { showError(new Error("格式示例：160x48")); return; }
  try {
    await api(nodePath("/jobs/" + selected + "/io"), "POST", { cols: Number(m[1]), rows: Number(m[2]) });
    toast("已调整 PTY 窗口尺寸为 " + m[1] + "×" + m[2]);
    await loadLog();
  } catch (e) { showError(e); }
};

$("stop-job").onclick = async () => {
  try {
    await api(nodePath("/jobs/" + selected + "/stop"), "POST");
    toast("已发送终止请求");
    await loadLog();
    await refresh();
  } catch (e) { showError(e); }
};
$("copy-output").onclick = async () => {
  try { await navigator.clipboard.writeText($("output").textContent); toast("已复制终端输出"); } catch {}
};
$("toggle-autoscroll").onclick = () => {
  autoScroll = !autoScroll;
  $("toggle-autoscroll").classList.toggle("active", autoScroll);
};

async function refresh(forceMeta = false) {
  if (!me || loading) return;
  loading = true;
  try {
    const [wsList, jobList] = await Promise.all([
      api(nodePath("/workspaces")),
      api(nodePath("/jobs"))
    ]);
    workspaces = wsList;
    jobs = jobList;
    renderWorkspaces();
    renderJobs();
    const now = Date.now();
    if (forceMeta || now - lastMetaFetch > 6000) {
      lastMetaFetch = now;
      api(nodePath("/runtime")).then(rt => {
        runtimeInfo = rt;
        $("host-mini-meta").textContent = (rt.os || "") + "/" + (rt.arch || "") + " · " + (rt.hostname || activeNode);
      }).catch(() => {});
      refreshFleet(forceMeta).catch(() => {});
    }
    if (me.admin) await refreshClients();
  } finally {
    loading = false;
  }
}

/* ==================== CLIENTS & INDEPENDENT THREE-PILLAR GRANTS ==================== */
const localGuides = {
  gemini: ["Gemini", "在 Gemini Mac App 中进入自定义关联应用 → 本地 MCP，粘贴下方零密钥启动命令即可。"],
  claude: ["Claude Desktop", "将下方 mcpServers 条目合并至 claude_desktop_config.json 并重载。"],
  codex: ["Codex", "在 Codex MCP 设置中添加命令，或将下方 TOML 追加到 ~/.codex/config.toml。"],
  cursor: ["Cursor", "在 Cursor MCP 设置中添加本地 MCP，或合并到 ~/.cursor/mcp.json。"],
  vscode: ["VS Code", "在 VS Code 添加 MCP 服务器入口选择 Command (stdio)，粘贴启动命令。"]
};
let locals = [];
const geminiSetupFeedback = new Map();
const isLocal = p => Object.hasOwn(localGuides, p);

function renderGrantNodeCheckboxes(container, selectedNodes = ["local"]) {
  if (!container) return;
  container.replaceChildren();
  const candidates = ["local"];
  for (const fn of fleetNodes) {
    if (!fn.is_local && !candidates.includes(fn.name)) candidates.push(fn.name);
  }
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
    revoked: "已撤销", connected: "在线", running: "执行中",
    disconnected: "已断开", error: "连接超时", awaiting: "等待客户端接入"
  })[c.state] || "未知";
}
function localTag(c) {
  return ["connected", "running"].includes(c.state) ? "active" : c.state === "error" ? "failed" : c.state === "awaiting" ? "running" : "";
}
function copyControl(text, label) {
  const b = node("button", label, "secondary");
  b.type = "button";
  b.onclick = async () => {
    try { await navigator.clipboard.writeText(text); b.textContent = "已复制"; toast("已复制到剪贴板"); } catch (e) { showError(e); }
  };
  return b;
}
function configFor(c) {
  const n = "quickrun-" + c.name, v = { command: c.executable, args: c.args };
  if (c.provider === "codex") return "[mcp_servers." + JSON.stringify(n) + "]\ncommand = " + JSON.stringify(v.command) + "\nargs = " + JSON.stringify(v.args);
  if (["claude", "cursor"].includes(c.provider)) return JSON.stringify({ mcpServers: { [n]: v } }, null, 2);
  return "";
}

function renderLocalDetail(c, el) {
  const head = node("div", undefined, "card-head compact"), title = node("div");
  title.append(node("h2", c.name), node("p", localGuides[c.provider][0] + " · 本地 stdio MCP"));
  const close = node("button", "关闭", "quiet");
  close.type = "button";
  close.onclick = () => { detailName = ""; renderTunnelDetail(); };
  head.append(title, close);
  el.append(
    head,
    node("span", localState(c), "tag " + localTag(c)),
    node("p", c.status_message || ""),
    node("p", "在线会话：" + (c.session_count || 0) + " · 活跃任务：" + (c.active_jobs || 0)),
    node("p", c.last_seen ? "最近心跳：" + new Date(c.last_seen).toLocaleString("zh-CN") : "尚未收到此客户端的 MCP 握手或调用。")
  );
  if (c.revoked) return;
  el.append(node("p", localGuides[c.provider][1]));
  if (c.provider === "gemini") {
    const block = node("div", undefined, "connection");
    block.append(node("label", "快捷接入"));
    const actRow = node("div", undefined, "client-actions");
    const launch = node("button", "复制命令并打开 Gemini", "primary");
    launch.type = "button";
    const check = node("button", "检查本地配置", "secondary");
    check.type = "button";
    const msg = node("p", geminiSetupFeedback.get(c.name) || "一键复制命令并唤起 Gemini Mac App。", "hint");
    const report = t => { geminiSetupFeedback.set(c.name, t); msg.textContent = t; };
    launch.onclick = async () => {
      try {
        await navigator.clipboard.writeText(c.command);
        await api("/integrations/local/" + encodeURIComponent(c.name) + "/open-gemini", "POST");
        report("命令已复制，Gemini 已打开；在本地 MCP 中粘贴并点击 Next。");
      } catch (e) { report(e.message || String(e)); }
    };
    check.onclick = async () => {
      try {
        const v = await api("/integrations/local/" + encodeURIComponent(c.name) + "/gemini-config");
        report(v.message + (v.count ? " 匹配记录：" + v.count : ""));
      } catch (e) { report(e.message || String(e)); }
    };
    actRow.append(launch, check);
    block.append(actRow, msg);
    el.append(block);
  }
  const row = node("div", undefined, "connection");
  row.append(node("label", "启动命令"), node("code", c.command), copyControl(c.command, "复制完整命令"));
  el.append(row);
  const cfg = configFor(c);
  if (cfg) {
    const block = node("div", undefined, "connection");
    block.append(node("label", "配置片段"), node("pre", cfg), copyControl(cfg, "复制配置"));
    el.append(block);
  }
}

let provider = "chatgpt", tunnelAvailable = false, tunnels = [], detailName = "", rotateName = "", clientSubmitting = false;
const tunnelState = s => ({
  ready: "MCP 已发现", awaiting: "隧道在线 · 等待发现", discovery_failed: "工具发现异常",
  starting: "启动中", connecting: "连接中", stopped: "已停止", revoked: "已撤销", error: "异常"
}[s] || s);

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
  $("client-name").placeholder = chat ? "chatgpt-personal" : local ? value + "-local" : "tailscale-mcp";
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
  const b = e.target.querySelector("button");
  b.disabled = true;
  try {
    const v = await api("/integrations/chatgpt/" + encodeURIComponent(rotateName) + "/rotate", "POST", { runtime_key: $("rotate-key").value.trim() });
    closeRotate();
    await refreshClients();
    if (v.state === "error") showError(new Error(v.message));
  } catch (err) { showError(err); } finally { b.disabled = false; }
};

function renderTunnelDetail() {
  const t = tunnels.find(x => x.name === detailName), c = $("client-detail");
  c.replaceChildren();
  const local = locals.find(x => x.name === detailName);
  c.hidden = !t && !local;
  if (local) { renderLocalDetail(local, c); return; }
  if (!t) return;
  const head = node("div", undefined, "card-head compact"), title = node("div");
  title.append(node("h2", t.name), node("p", "ChatGPT · OpenAI 安全 MCP 隧道"));
  const close = node("button", "关闭", "quiet");
  close.type = "button";
  close.onclick = () => { closeRotate(); detailName = ""; renderTunnelDetail(); };
  head.append(title, close);
  c.append(head, node("span", tunnelState(t.state), "tag " + (t.state === "ready" ? "active" : ["error", "discovery_failed"].includes(t.state) ? "failed" : "running")), node("p", t.message || ""));
  const row = node("div", undefined, "connection"), id = node("code", t.tunnel_id), copy = node("button", "复制隧道 ID", "secondary");
  copy.type = "button";
  copy.onclick = async () => { try { await navigator.clipboard.writeText(t.tunnel_id); copy.textContent = "已复制"; } catch (e) { showError(e); } };
  row.append(node("label", "隧道 ID"), id, copy);
  c.append(row);
  if (!t.revoked) {
    const rotate = node("button", "更新运行时密钥", "secondary");
    rotate.type = "button";
    rotate.onclick = () => {
      rotateName = t.name;
      $("rotate-name").textContent = t.name;
      $("rotate-key").value = "";
      $("rotate-card").hidden = false;
      $("rotate-key").focus();
    };
    c.append(rotate);
  }
  const link = node("a", "打开 ChatGPT 插件设置 ↗", "secondary link-button");
  link.href = "https://chatgpt.com/#settings/Connectors";
  link.target = "_blank";
  link.rel = "noopener noreferrer";
  c.append(link);
}

async function refreshClients() {
  const [cr, tr, lr] = await Promise.allSettled([api("/clients"), api("/integrations/chatgpt"), api("/integrations/local")]);
  if (cr.status !== "fulfilled") throw cr.reason;
  clientsCache = cr.value;
  if (lr.status === "fulfilled") locals = lr.value;
  if (tr.status === "fulfilled") { tunnels = tr.value.tunnels; tunnelAvailable = tr.value.available; }
  $("tunnel-availability").textContent = tunnelAvailable
    ? "已检测到官方 tunnel-client，可自动启动托管服务。"
    : "未检测到 tunnel-client。请安装：brew install openai/tools/tunnel-client";
  $("client-submit").disabled = clientSubmitting || (provider === "chatgpt" && !tunnelAvailable);

  const activeClients = clientsCache.filter(c => !c.revoked);
  const onlineSessions = locals.filter(l => ["connected", "running"].includes(l.state)).length + tunnels.filter(t => t.state === "ready").length;
  $("badge-clients").textContent = activeClients.length;
  $("stat-clients").textContent = onlineSessions + " / " + activeClients.length;
  $("stat-clients-sub").textContent = onlineSessions ? (onlineSessions + " 个客户端实时在线") : (activeClients.length + " 个已授权客户端待命");

  renderClients(clientsCache);
  renderTunnelDetail();
  renderCircuit();
  if (tr.status === "rejected" || lr.status === "rejected") {
    throw new Error("部分连接状态读取失败，已保留客户端列表，请重试。");
  }
}

let editClientID = "";
function closeEditClient() { editClientID = ""; $("edit-client-card").hidden = true; }
$("edit-client-cancel").onclick = closeEditClient;
$("edit-client-form").onsubmit = async e => {
  e.preventDefault();
  const b = e.target.querySelector("button");
  b.disabled = true;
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
    toast("已更新客户端及独立权限开关");
    await refreshClients();
  } catch (err) { showError(err); } finally { b.disabled = false; }
};

function renderClients(clients) {
  $("client-rows").replaceChildren();
  $("clients-empty").hidden = clients.length > 0;
  for (const c of clients) {
    const t = tunnels.find(x => x.name === c.name), local = locals.find(x => x.name === c.name), tr = node("tr");
    const nameCell = node("td");
    nameCell.append(node("strong", c.label || c.name));
    if (c.label && c.label !== c.name) nameCell.append(node("div", c.name, "hint"));
    tr.append(nameCell, node("td", t ? "ChatGPT" : local ? localGuides[local.provider][0] : "远程/通用令牌"), node("td", c.workspace));

    const g = c.grants || { allow_pty: true, allowed_nodes: ["local"], allow_remote_ingress: false };
    const grantsTd = node("td");
    const gWrap = node("div", undefined, "grant-badges");
    gWrap.append(
      node("span", g.allow_pty ? "PTY ✓" : "无 PTY", "grant-pill " + (g.allow_pty ? "on" : "")),
      node("span", "节点: " + (g.allowed_nodes || ["local"]).join(","), "grant-pill " + ((g.allowed_nodes || []).some(n => n !== "local") ? "blue" : "")),
      node("span", g.allow_remote_ingress ? ":18781 已开" : "仅本机口", "grant-pill " + (g.allow_remote_ingress ? "warn" : ""))
    );
    grantsTd.append(gWrap);
    tr.append(grantsTd);

    const state = node("td");
    const stateText = t ? tunnelState(t.state) : local ? localState(local) : c.revoked ? "已撤销" : "已授权";
    const tagCls = c.revoked ? "" : t ? (t.state === "ready" ? "active" : ["error", "discovery_failed"].includes(t.state) ? "failed" : "running") : local ? localTag(local) : "active";
    state.append(node("span", stateText, "tag " + tagCls));
    tr.append(state);

    const td = node("td", undefined, "client-actions");
    if (!c.revoked) {
      const b = node("button", "编辑", "secondary");
      b.type = "button";
      b.onclick = () => {
        editClientID = c.name;
        $("edit-client-id").textContent = "内部 ID：" + c.name;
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
      };
      td.append(b);
    }
    if (local) {
      const detail = node("button", "接入配置", "secondary");
      detail.type = "button";
      detail.onclick = () => { detailName = c.name; renderTunnelDetail(); };
      td.append(detail);
    }
    if (t) {
      const detail = node("button", "连接详情", "secondary");
      detail.type = "button";
      detail.onclick = () => { detailName = c.name; renderTunnelDetail(); };
      td.append(detail);
      if (!c.revoked) {
        const action = t.enabled ? "stop" : "start";
        const b = node("button", action === "stop" ? "停止" : "启动", "secondary");
        b.type = "button";
        b.onclick = async () => {
          b.disabled = true;
          try {
            const v = await api("/integrations/chatgpt/" + encodeURIComponent(c.name) + "/" + action, "POST");
            if (v.state === "error") throw new Error(v.message);
            await refreshClients();
          } catch (e) { showError(e); } finally { b.disabled = false; }
        };
        td.append(b);
      }
    }
    if (!c.revoked) {
      const b = node("button", "撤销", "danger");
      b.type = "button";
      b.onclick = async () => {
        if (!confirm("确定撤销此客户端授权并终止其活跃任务吗？")) return;
        try { await api("/clients/" + encodeURIComponent(c.name) + "/revoke", "POST"); await refreshClients(); } catch (e) { showError(e); }
      };
      td.append(b);
    }
    const del = node("button", "删除", "danger");
    del.type = "button";
    del.onclick = async () => {
      if (!confirm("确定删除此客户端吗？")) return;
      try {
        await api("/clients/" + encodeURIComponent(c.name), "DELETE");
        if (detailName === c.name) { detailName = ""; closeRotate(); }
        if (editClientID === c.name) closeEditClient();
        await refreshClients();
      } catch (e) { showError(e); }
    };
    td.append(del);
    tr.append(td);
    $("client-rows").append(tr);
  }
}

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
      await refreshClients();
      if (v.state === "error") showError(new Error(v.message));
    } else if (isLocal(provider)) {
      payload.provider = provider;
      const v = await api("/integrations/local", "POST", payload);
      $("client-form").reset();
      $("client-editor").hidden = true;
      detailName = v.name;
      await refreshClients();
    } else {
      const v = await api("/clients", "POST", payload);
      $("issued-token").value = v.token;
      $("issued").hidden = false;
      $("client-name").value = "";
      await refreshClients();
    }
  } catch (err) {
    showError(err);
  } finally {
    clientSubmitting = false;
    b.disabled = provider === "chatgpt" && !tunnelAvailable;
  }
};

$("copy-token").onclick = async () => {
  try {
    await navigator.clipboard.writeText($("issued-token").value);
    $("copy-token").textContent = "已复制";
    toast("已复制客户端令牌");
  } catch { $("issued-token").select(); }
};

/* ==================== 5 PURE PRIMITIVES WIRE INSPECTOR ==================== */
const withNodeArg = obj => (activeNode !== "local" ? { node: activeNode, ...obj } : obj);
const mcpCatalog = [
  { name: "exec", desc: "单次原生执行：继承登录环境，分离 stdout/stderr，支持 stdin 与 Base64 无损二进制", sample: ws => withNodeArg({ workspace: ws, command: "uname -srm && pwd && git status -sb" }) },
  { name: "session", desc: "持久化交互会话：open / exec / resize / list / close，完整保留 cd、export、PTY 与作业控制", sample: ws => withNodeArg({ action: "open", workspace: ws, pty: true }) },
  { name: "io", desc: "原始流与信号控制：写入 stdin/Base64、关闭 EOF、发送 SIGINT/SIGTSTP/SIGCONT 及偏移读取", sample: () => withNodeArg({ id: jobs[0]?.id || "00000000000000000000000000000000", cursor: 0 }) },
  { name: "jobs", desc: "查看活跃持久会话与后台进程状态列表", sample: () => withNodeArg({ state: "all" }) },
  { name: "nodes", desc: "查看当前令牌显式获准访问的计算节点状态与延迟", sample: () => ({}) }
];
let pgSelectedTool = "exec";

function selectPgTool(name) {
  pgSelectedTool = name;
  const item = mcpCatalog.find(t => t.name === name) || mcpCatalog[0];
  $("pg-tool-title").textContent = item.name;
  $("pg-tool-desc").textContent = item.desc;
  const ws = $("workspace").value || workspaces[0]?.name || "quickrun";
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
  try { await navigator.clipboard.writeText($("pg-output").textContent); toast("已复制纯文本返回"); } catch {}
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
    if (["exec", "session", "io"].includes(pgSelectedTool)) refresh().catch(() => {});
  } catch (err) {
    const ms = Math.round(performance.now() - t0);
    $("pg-latency").textContent = ms + " ms · ERROR";
    $("pg-output").textContent = "Error: " + (err.message || String(err));
  } finally {
    btn.disabled = false;
  }
};

/* ==================== ⌘K QUICK COMMAND PALETTE ==================== */
let cmdkItems = [], cmdkIdx = 0;
function openCmdK() {
  if (!me) return;
  $("cmdk-backdrop").hidden = false;
  $("cmdk-input").value = "";
  renderCmdKResults();
  $("cmdk-input").focus();
}
function closeCmdK() { $("cmdk-backdrop").hidden = true; }

function buildCmdKItems(q) {
  const items = [];
  if (q.startsWith(">")) {
    const rawCmd = q.slice(1).trim();
    const w = currentWorkspace() || workspaces[0];
    if (rawCmd && w) {
      items.push({
        label: "⚡ 在 [" + activeNode + "] 执行：" + rawCmd,
        meta: w.name,
        run: async () => {
          const parsed = parseCommandInput(rawCmd, w.shell ? "shell" : "argv");
          const j = await api(nodePath("/jobs"), "POST", { workspace: w.name, cwd: ".", timeout_s: 600, ...parsed });
          await refresh();
          await openJob(j.id);
        }
      });
    }
  }
  items.push({ label: "＋ 开启持久 PTY 交互终端", meta: activeNode, run: () => startNewSession("pty") });
  items.push({ label: "＋ 开启持久 Pipe 会话", meta: activeNode, run: () => startNewSession("stream") });
  for (const fn of fleetNodes) {
    if (fn.name !== activeNode) {
      items.push({ label: "⇄ 切换计算节点：" + (fn.label || fn.name), meta: fn.name, run: () => switchActiveNode(fn.name) });
    }
  }
  const navs = [
    ["overview", "前往：状态总览", "Overview"],
    ["jobs", "前往：实时终端与进程管理", "PTY / Stream"],
    ["workspaces", "前往：目录边界、计算节点与网络入口", "3 Layers"],
    ["playground", "前往：AI 视角 5 项纯净原语验证", "5 Tools"]
  ];
  if (me?.admin) navs.push(["clients", "前往：客户端与独立三权授权", "Grants"]);
  for (const [id, label, meta] of navs) items.push({ label, meta, run: () => panel(id) });

  const lower = q.toLowerCase();
  return lower && !q.startsWith(">")
    ? items.filter(it => it.label.toLowerCase().includes(lower) || (it.meta || "").toLowerCase().includes(lower))
    : items;
}

function renderCmdKResults() {
  cmdkItems = buildCmdKItems($("cmdk-input").value.trim()).slice(0, 18);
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

setInterval(() => {
  if (me) {
    refresh().catch(showError);
    if (selected && !$("jobs").hidden && !sseAbort) loadLog().catch(showError);
  }
}, 1500);

const previousSession = savedToken();
if (previousSession) loginWith(previousSession, true);
