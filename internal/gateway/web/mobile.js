import {createOwnerInboxPanel} from "./modules/owner-inbox.js";
import {createIssuePanel} from "./modules/issue-panel.js";
import {collabPartitionWorkers,collabSummary,collabSendNotice,bindCollabBadge,refreshCollabBadges,collabMsgStateInfo,collabSelectedTargets,collabRestoreTargets,collabSetMulti,collabPickTarget,collabRecipientPayload,collabSendResultNotice,collabBodyValid} from "./modules/collab-state.js";
"use strict";
const $ = id => document.getElementById(id);
const TOKEN_KEY = "magterm.mobile.token";

let token = "";
try { token = localStorage.getItem(TOKEN_KEY) || ""; } catch {}
let pushPublicKey = "";
let pushSubscribed = false;
const draftInputs = new Map();

function saveToken(t) {
  if(token!==t){issuePanel.reset();ownerInboxPanel.reset();}
  token = t || "";
  try {
    if (token) localStorage.setItem(TOKEN_KEY, token);
    else localStorage.removeItem(TOKEN_KEY);
  } catch {}
}

let appliedBootTicket = "";
function updateManifestBoot(boot) {
  if (!boot || boot === appliedBootTicket) return;
  appliedBootTicket = boot;
  const link = $("pwa-manifest");
  if (link) link.href = "./manifest.webmanifest?b=" + encodeURIComponent(boot);
}

let toastTimer = 0;
function toast(msg) {
  const el = $("toast");
  el.textContent = msg;
  el.hidden = false;
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => { el.hidden = true; }, 2600);
}

async function mapi(path, method = "GET", body) {
  const headers = { "Content-Type": "application/json" };
  if (token) headers["Authorization"] = "Bearer " + token;
  const r = await fetch("./api" + path, {
    method,
    headers,
    credentials: "same-origin",
    body: body === undefined ? undefined : JSON.stringify(body)
  });
  const data = await r.json().catch(() => ({}));
  if (!r.ok) {
    const err = new Error(data.error || ("请求失败 (" + r.status + ")"));
    err.status = r.status;
    throw err;
  }
  return data;
}

const ownerInboxPanel=createOwnerInboxPanel({root:$("owner-inbox-panel"),count:$("owner-inbox-count"),request:mapi,notify:toast,onChanged:()=>refreshStatus()});
const issuePanel=createIssuePanel({root:$("issue-panel"),request:mapi,notify:toast});

function isIOS() {
  return /iPad|iPhone|iPod/.test(navigator.userAgent) || (navigator.platform === "MacIntel" && navigator.maxTouchPoints > 1);
}
function isStandalone() {
  return window.matchMedia?.("(display-mode: standalone)")?.matches || window.navigator.standalone === true;
}

function fmtMem(mb) {
  if (!mb || mb <= 0) return "0 GB";
  return mb >= 1024 ? (Number((mb / 1024).toFixed(mb >= 10240 ? 0 : 1)) + " GB") : (Math.round(mb) + " MB");
}
function fmtDisk(gb) {
  if (!Number.isFinite(gb) || gb < 0) return "0 GB";
  if (gb >= 1000) return Number((gb / 1024).toFixed(1)) + " TB";
  return (gb >= 100 ? Math.round(gb) : Number(gb.toFixed(1))) + " GB";
}

function urlBase64ToUint8Array(b64) {
  const pad = "=".repeat((4 - (b64.length % 4)) % 4);
  const raw = atob((b64 + pad).replace(/-/g, "+").replace(/_/g, "/"));
  const out = new Uint8Array(raw.length);
  for (let i = 0; i < raw.length; i++) out[i] = raw.charCodeAt(i);
  return out;
}

function showPairView(errMsg = "") {
  $("app-view").hidden = true;
  $("pair-view").hidden = false;
  $("conn-dot").className = "dot warn";
  $("conn-text").textContent = "等待绑定";
  const errEl = $("pair-err");
  if (errMsg) { errEl.textContent = errMsg; errEl.hidden = false; }
  else { errEl.hidden = true; }
}

function renderPushSection(dev) {
  const iosNeedsHome = isIOS() && !isStandalone();
  $("ios-a2hs-card").hidden = !iosNeedsHome || !!dev.push_subscribed;
  const subbed = !!dev.push_subscribed;
  pushSubscribed = subbed;
  $("push-title").textContent = subbed ? "✓ 已登记系统通知订阅" : "任务完工与协助提醒";
  if (subbed && dev.push_channel === "fcm") {
    $("push-desc").textContent = "Android 锁屏推送使用浏览器的 FCM 通道，须能连接推送服务并允许系统通知。网页实时提醒不等于锁屏推送。";
  } else if (subbed) {
    $("push-desc").textContent = "已绑定「" + dev.label + "」，完工或需要协助时会发送系统通知，锁屏展示由系统设置决定。";
  } else if (iosNeedsHome) {
    $("push-desc").textContent = "添加到主屏幕后从桌面图标打开即可开启苹果原生锁屏推送（当前页面内也可直接收实时提醒）。";
  } else {
    $("push-desc").textContent = "点下方开启系统通知权限，或点右上角「发条测试」立即验证自有加密提醒通道。";
  }
  $("push-enable-btn").hidden = subbed || iosNeedsHome;
  $("push-test-btn").hidden = false;
}

function renderGate(gate, activeTasks) {
  const pBtn = $("gate-pause-btn"), sBtn = $("gate-stop-btn"), desc = $("gate-desc");
  if (gate?.stopped) {
    desc.textContent = "⛔ 已全部停用并锁定（AI 当前无法执行任何操作）";
    pBtn.textContent = "重新允许 AI 操作";
    pBtn.className = "primary";
    sBtn.disabled = true;
  } else if (gate?.paused) {
    desc.textContent = "⏸ 已暂停 AI 操作 · 当前活跃任务 " + (activeTasks || 0) + " 个";
    pBtn.textContent = "恢复 AI 操作";
    pBtn.className = "primary";
    sBtn.disabled = false;
  } else {
    desc.textContent = "✓ 允许 AI 正常操作 · 当前正在运行 " + (activeTasks || 0) + " 个任务";
    pBtn.textContent = "暂停 AI 操作";
    pBtn.className = "";
    sBtn.disabled = false;
  }
}

function renderAsks(asks) {
  const badge = $("asks-badge"), box = $("asks-list");
  badge.textContent = asks.length ? ("待处理 " + asks.length + " 项") : "0 项";
  $("asks-card").classList.toggle("highlight", asks.length > 0);

  for (const inp of box.querySelectorAll("input[data-jid]")) {
    draftInputs.set(inp.dataset.jid, inp.value);
  }
  const activeIDs = new Set(asks.map(a => a.job_id));
  for (const k of [...draftInputs.keys()]) {
    if (!activeIDs.has(k)) draftInputs.delete(k);
  }

  const focused = document.activeElement;
  if (focused && focused.dataset?.jid && activeIDs.has(focused.dataset.jid) && box.children.length === asks.length) {
    return;
  }

  box.replaceChildren();
  if (!asks.length) {
    const p = document.createElement("p");
    p.textContent = "目前没有需要你确认或填验证码的事项。";
    box.append(p);
    return;
  }

  for (const a of asks) {
    const wrap = document.createElement("div");
    wrap.className = "ask-box";
    const head = document.createElement("p");
    head.style.fontWeight = "600";
    head.textContent = "「" + a.actor + "」正在等你确认 · " + (a.node === "local" ? "这台电脑" : a.node);
    const prompt = document.createElement("div");
    prompt.className = "ask-prompt";
    prompt.textContent = a.prompt;
    wrap.append(head, prompt);

    if (a.takeover_url) {
      const link = document.createElement("a");
      link.className = "link-btn";
      link.href = a.takeover_url;
      link.target = "_blank";
      link.rel = "noopener noreferrer";
      link.textContent = "打开电脑画面亲自操作 ↗";
      wrap.append(link);
    }

    let inp = null;
    if (a.allow_input) {
      inp = document.createElement("input");
      inp.type = "text";
      inp.dataset.jid = a.job_id;
      inp.placeholder = "在这里输入验证码或回复内容…";
      inp.value = draftInputs.get(a.job_id) || "";
      inp.oninput = () => draftInputs.set(a.job_id, inp.value);
      wrap.append(inp);
    }

    if (Array.isArray(a.choices) && a.choices.length) {
      const chRow = document.createElement("div");
      chRow.className = "btns";
      for (const ch of a.choices) {
        const b = document.createElement("button");
        b.type = "button";
        b.textContent = ch;
        b.onclick = () => answerAsk(a.job_id, true, ch);
        chRow.append(b);
      }
      wrap.append(chRow);
    }

    const acts = document.createElement("div");
    acts.className = "btns";
    const okBtn = document.createElement("button");
    okBtn.type = "button";
    okBtn.className = "primary";
    okBtn.textContent = a.allow_input ? "同意并发送" : "同意继续";
    okBtn.onclick = () => answerAsk(a.job_id, true, inp ? inp.value.trim() : "");
    const denyBtn = document.createElement("button");
    denyBtn.type = "button";
    denyBtn.className = "danger";
    denyBtn.textContent = "不同意";
    denyBtn.onclick = () => answerAsk(a.job_id, false, inp ? inp.value.trim() : "");
    acts.append(okBtn, denyBtn);
    wrap.append(acts);
    box.append(wrap);
  }
}

function makeMetricBar(label, ratioText, pct, cls) {
  const wrap = document.createElement("div");
  const top = document.createElement("div");
  top.className = "m-top";
  const left = document.createElement("span");
  left.textContent = label;
  const right = document.createElement("span");
  const pctNum = Number.isFinite(pct) ? Math.round(pct) : null;
  right.innerHTML = "";
  if (ratioText) right.append(document.createTextNode(ratioText + (pctNum != null ? " · " : "")));
  if (pctNum != null) {
    const b = document.createElement("b");
    b.textContent = pctNum + "%";
    right.append(b);
  } else if (!ratioText) {
    right.textContent = "—";
  }
  top.append(left, right);
  const bar = document.createElement("div");
  bar.className = "bar " + cls;
  const fill = document.createElement("i");
  fill.style.width = (pctNum != null ? Math.max(3, Math.min(100, pctNum)) : 0) + "%";
  bar.append(fill);
  wrap.append(top, bar);
  return wrap;
}

function renderNodes(nodes) {
  const box = $("nodes-list");
  box.replaceChildren();
  for (const n of (nodes || [])) {
    const item = document.createElement("div");
    item.className = "node-item";
    const top = document.createElement("div");
    top.className = "row";
    const title = document.createElement("strong");
    title.style.fontSize = "14px";
    title.textContent = n.label || (n.is_local ? "家里主电脑" : n.name);
    const pill = document.createElement("span");
    pill.style.fontSize = "12px";
    pill.style.color = n.online ? "var(--green)" : "var(--muted)";
    pill.textContent = n.online ? ("● 在线 · " + (n.latency_ms || 0) + "ms") : "○ 离线";
    top.append(title, pill);
    item.append(top);

    const t = n.telemetry;
    if (t) {
      const m = document.createElement("div");
      m.className = "metrics";
      const cpuRatio = t.cpu_cores ? (t.cpu_cores + " 核") : "";
      const memRatio = t.mem_total_mb > 0 ? ((t.mem_used_mb > 0 ? (fmtMem(t.mem_used_mb) + " / ") : "") + fmtMem(t.mem_total_mb)) : "";
      const diskRatio = t.disk_total_gb > 0 ? (fmtDisk(t.disk_used_gb) + " / " + fmtDisk(t.disk_total_gb)) : "";
      m.append(
        makeMetricBar("CPU", cpuRatio, t.cpu_percent, "cpu"),
        makeMetricBar("内存", memRatio, t.mem_percent, "mem"),
        makeMetricBar("硬盘", diskRatio, t.disk_percent, "disk")
      );
      item.append(m);
    }
    box.append(item);
  }
}

async function answerAsk(jobId, approved, reply) {
  try {
    const r = await mapi("/asks/" + encodeURIComponent(jobId) + "/answer", "POST", { approved, reply });
    draftInputs.delete(jobId);
    toast(r.won_cas ? (approved ? "已发送确认，AI 继续运行" : "已拒绝该操作") : "已在其他设备上处理");
    await refreshStatus();
  } catch (e) { toast(e.message); }
}


let knownNoticeSeq = null;
const shownNoticeIDs = new Set();
let noticeWatchRunning = false;

if ($("live-notice-close")) {
  $("live-notice-close").onclick = () => { $("live-notice-banner").hidden = true; };
}

async function deliverLiveNotice(n) {
  if (!n || !n.id) return;
  if (typeof n.seq === "number" && (knownNoticeSeq === null || n.seq > knownNoticeSeq)) {
    knownNoticeSeq = n.seq;
  }
  if (shownNoticeIDs.has(n.id)) return;
  shownNoticeIDs.add(n.id);

  if ($("live-notice-banner")) {
    $("live-notice-title").textContent = n.title || "收到新提醒";
    $("live-notice-body").textContent = n.body || "";
    $("live-notice-banner").hidden = false;
  }
  try { navigator.vibrate?.([180, 80, 180]); } catch {}

  try {
    if (!pushSubscribed && "Notification" in window && Notification.permission === "granted") {
      if ("serviceWorker" in navigator) {
        const reg = await navigator.serviceWorker.getRegistration("./");
        if (reg && reg.showNotification) {
          await reg.showNotification(n.title || "Magterm 提醒", {
            body: n.body || "",
            icon: "./icon-192.png",
            badge: "./icon-192.png",
            tag: n.id,
            renotify: true
          });
          if (n.kind === "human_ask") refreshStatus();
          return;
        }
      }
      new Notification(n.title || "Magterm 提醒", { body: n.body || "", icon: "./icon-192.png", tag: n.id });
    }
  } catch {}
  if (n.kind === "human_ask") refreshStatus();
}

async function startNoticeWatcher() {
  if (noticeWatchRunning || !token) return;
  noticeWatchRunning = true;
  while (token) {
    try {
      const seq = knownNoticeSeq ?? 0;
      const r = await mapi("/notice-wait?seq=" + encodeURIComponent(String(seq)));
      if (r && typeof r.seq === "number" && r.seq > (knownNoticeSeq ?? 0) && r.notice) {
        await deliverLiveNotice(r.notice);
      } else if (r && typeof r.seq === "number" && knownNoticeSeq === null) {
        knownNoticeSeq = r.seq;
      }
    } catch (e) {
      if (e && (e.status === 401 || e.status === 403)) break;
      await new Promise(res => setTimeout(res, 2500));
    }
  }
  noticeWatchRunning = false;
}

function clientPlatformHint() {
  const p = navigator.userAgentData?.platform || "";
  const mob = navigator.userAgentData?.mobile ? "Mobile" : "";
  return [p, mob].filter(Boolean).join(" ");
}

let gateState = {};
let lastFullStatusAt = 0;
async function refreshStatus(forceFull = false) {
  try {
    const needFull = forceFull || (Date.now() - lastFullStatusAt >= 30000);
    const st = await mapi(needFull ? "/status" : "/status?lite=1&nodes=0");
    if (needFull) lastFullStatusAt = Date.now();
    $("pair-view").hidden = true;
    $("app-view").hidden = false;
    $("conn-dot").className = "dot on";
    $("conn-text").textContent = "已连接电脑";
    pushPublicKey = st.push_public_key || "";
    gateState = st.gate || {};
    if (st.device?.boot_ticket) updateManifestBoot(st.device.boot_ticket);
    if (typeof st.notice_seq === "number") {
      if (knownNoticeSeq === null) knownNoticeSeq = st.notice_seq;
      else if (st.notice_seq > knownNoticeSeq && st.latest_notice) deliverLiveNotice(st.latest_notice);
    }
    startNoticeWatcher();
    renderPushSection(st.device || {});
    renderAsks(st.asks || []);
    renderCollab(st.workers || [], st.collab_messages || []);
    ownerInboxPanel.setCounts(st.owner_inbox_counts);
    ownerInboxPanel.refreshIfOpen();
    renderGate(gateState, st.active_tasks);
    if (Array.isArray(st.nodes)) renderNodes(st.nodes);
  } catch (e) {
    if (e.status === 401) {
      saveToken("");
      showPairView("设备尚未绑定或已被电脑端解绑，请重新扫码或输入 6 位配对码。");
    } else {
      $("conn-dot").className = "dot bad";
      $("conn-text").textContent = "电脑暂未在线";
    }
  }
}

$("pair-form").onsubmit = async e => {
  e.preventDefault();
  const btn = $("pair-submit");
  btn.disabled = true;
  try {
    const r = await mapi("/pair", "POST", {
      code: $("pin-code").value.trim(),
      label: $("dev-label").value.trim(),
      platform: clientPlatformHint()
    });
    saveToken(r.token);
    if (r.boot_ticket) updateManifestBoot(r.boot_ticket);
    $("pin-code").value = "";
    toast("连接成功！");
    await refreshStatus();
  } catch (err) {
    showPairView(err.message);
  } finally {
    btn.disabled = false;
  }
};

$("gate-pause-btn").onclick = async () => {
  const op = gateState.stopped ? "allow" : (gateState.paused ? "resume" : "pause");
  try {
    gateState = await mapi("/gate", "POST", { op });
    toast(op === "pause" ? "已暂停 AI 操作" : "已恢复 AI 操作");
    await refreshStatus();
  } catch (e) { toast(e.message); }
};

$("gate-stop-btn").onclick = async () => {
  if (!confirm("确定立即终止所有正在运行的 AI 任务并锁定吗？")) return;
  try {
    gateState = await mapi("/gate", "POST", { op: "stop" });
    toast("已停止所有任务并锁定");
    await refreshStatus();
  } catch (e) { toast(e.message); }
};

$("push-enable-btn").onclick = async () => {
  const btn = $("push-enable-btn");
  btn.disabled = true;
  try {
    if (!("serviceWorker" in navigator) || !("PushManager" in window)) {
      throw new Error("当前环境不支持推送，请先点底部分享按钮「添加到主屏幕」再打开");
    }
    const perm = await Notification.requestPermission();
    if (perm !== "granted") throw new Error("请在系统弹窗中允许通知权限");
    const reg = await navigator.serviceWorker.register("./sw.js", { scope: "./" });
    await navigator.serviceWorker.ready;
    const sub = await reg.pushManager.subscribe({
      userVisibleOnly: true,
      applicationServerKey: urlBase64ToUint8Array(pushPublicKey)
    });
    const j = sub.toJSON();
    await mapi("/push/subscribe", "POST", { endpoint: j.endpoint, keys: j.keys });
    toast("已开启锁屏加密通知！");
    await refreshStatus();
  } catch (e) {
    toast(e.message);
  } finally {
    btn.disabled = false;
  }
};

$("push-test-btn").onclick = async () => {
  try {
    if ("Notification" in window && Notification.permission === "default") {
      try { await Notification.requestPermission(); } catch {}
    }
    if ("serviceWorker" in navigator) {
      try { await navigator.serviceWorker.register("./sw.js", { scope: "./" }); } catch {}
    }
    const r = await mapi("/push/test", "POST");
    if (r?.notice) await deliverLiveNotice(r.notice);
    toast(r.push_accepted > 0 ? "推送服务已接收，请锁屏确认是否显示" : "仅网页提醒，锁屏推送未获确认；请检查订阅和网络");
  } catch (e) { toast(e.message); }
};

function renderCollab(workers, messages) {
  const badge = $("collab-badge"), wBox = $("collab-workers"), sel = $("collab-target"), recBox = $("collab-recent");
  if (!badge || !wBox || !sel) return;
  badge.textContent = workers.length ? collabSummary(workers) : "待命";

  const prevTargets=collabSelectedTargets(sel).filter(id=>sel.dataset.initialized||id!=="*");
  const initialTargets=!sel.dataset.initialized;
  if (document.activeElement !== sel) {
    sel.replaceChildren();
    for (const w of workers) {
      const opt = document.createElement("option");
      opt.value = w.id;
      opt.textContent = "捎给 " + (w.display_title || w.id) + (w.state === "offline" ? " (离线)" : "");
      sel.append(opt);
    }
    const allOpt = document.createElement("option");
    allOpt.value = "*";
    allOpt.textContent = "全部在岗 AI（顺风广播）";
    sel.append(allOpt);
    collabRestoreTargets(sel,prevTargets,initialTargets);
    if(workers.length)sel.dataset.initialized="true";
  }

  $("collab-multi").onclick=()=>{
    collabSetMulti(sel,!sel.multiple);
    $("collab-multi").setAttribute("aria-pressed",String(sel.multiple));
    renderCollab(workers,messages);
  };
  sel.onchange=()=>renderCollab(workers,messages);
  const buildMobilePill = w => {
    const btn = document.createElement("button");
    btn.type = "button";
    btn.className = "worker-pill" + (collabSelectedTargets(sel).includes(w.id) ? " active" : "");
    if (w.state === "offline" || w.lifecycle === "disconnected") btn.style.opacity = "0.72";
    const top = document.createElement("div");
    top.className = "worker-pill-top";
    const left = document.createElement("span");
    const dot=document.createElement("span");
    dot.className="collab-connection-dot";
    dot.dataset.connection=w.connection_state||"unknown";
    left.className="collab-mobile-name";
    left.append(dot,document.createTextNode(w.display_title||w.id));
    const right = document.createElement("span");
    right.style.fontSize = "12px";
    bindCollabBadge(right, w);
    top.append(left, right);
    const sub = document.createElement("div");
    sub.className = "worker-pill-sub";
    const idLabel = w.identity_kind === "native" ? "原生会话" : (w.handle_confirmed ? "会话票据" : "连接级");
    const parts = [];
    if (w.activity_detail && (w.lifecycle === "onboarding" || w.lifecycle === "done")) parts.push(w.activity_detail);
    parts.push(w.node === "local" ? "家里电脑" : w.node, idLabel);
    parts.push(w.connection_state === "online" ? "连接在线" : w.connection_state === "offline" ? "连接离线" : "连接未知");
    if(w.host_kind) parts.push(w.host_kind+(w.locator_verified?" 已确认":" 待确认"));
    if (w.cwd) parts.push(w.cwd.split("/").slice(-2).join("/"));
    if (w.last_command) parts.push(w.last_command);
    sub.textContent = parts.filter(Boolean).join(" · ");
    btn.append(top, sub);
    btn.onclick = () => {
      collabPickTarget(sel,w.id);
      renderCollab(workers, messages);
      $("collab-input")?.focus();
    };
    return btn;
  };

  wBox.replaceChildren();
  const {primary: primaryWorkers, archived: archivedWorkers} = collabPartitionWorkers(workers);
  for (const w of primaryWorkers) wBox.append(buildMobilePill(w));
  if (archivedWorkers.length) {
    const fold = document.createElement("details");
    const foldSum = document.createElement("summary");
    foldSum.className = "worker-pill-sub";
    foldSum.style.cursor = "pointer";
    foldSum.textContent = "已归档与完工会话 (" + archivedWorkers.length + ")";
    fold.append(foldSum);
    for (const w of archivedWorkers) fold.append(buildMobilePill(w));
    wBox.append(fold);
  }

  if (recBox) {
    recBox.replaceChildren();
    const recent = messages || [];
    for (const m of recent) {
      const row = document.createElement("div");
      row.className = "collab-recent-item";
      const head = document.createElement("div");
      head.className = "collab-recent-head";
      const route = document.createElement("strong");
      const toLabel = m.to_actor === "owner" ? "我" : (m.to_worker || (m.to_actor === "*" ? "全部 AI" : m.to_actor));
      const fromLabel = m.from_kind === "owner" ? "我" : (m.from_worker || m.from_actor);
      const timeStr = m.created_at ? new Date(m.created_at).toLocaleTimeString("zh-CN", { hour12: false }) : "";
      const mAv = (label, isOwn, isAll) => {
        const s = document.createElement("span");
        s.className = "collab-recent-avatar" + (isOwn ? " owner" : "");
        s.textContent = isOwn ? "主" : (isAll ? "全" : (Array.from(String(label || "A").trim())[0]?.toUpperCase() || "?"));
        return s;
      };
      route.className = "collab-recent-route";
      route.append(mAv(fromLabel, m.from_kind === "owner", false), document.createTextNode(fromLabel + " → "), mAv(toLabel, m.to_actor === "owner", m.to_actor === "*"), document.createTextNode(toLabel + (timeStr ? (" · " + timeStr) : "") + (m.reply_to_id ? (" · ↩ " + m.reply_to_id) : "")));
      const st = document.createElement("span");
      st.style.flex = "none";
      st.className="collab-mail-state";
      const state = collabMsgStateInfo(m);
      st.dataset.statusTone = state.tone;
      st.textContent = state.text;
      st.title = state.tip;
      head.append(route, st);
      const bodyEl = document.createElement("div");
      bodyEl.className = "collab-recent-body";
      bodyEl.textContent = m.body;
      row.append(head, bodyEl);
      recBox.append(row);
    }
  }
}

if ($("collab-form")) {
  $("collab-form").onsubmit = async e => {
    e.preventDefault();
    const inp = $("collab-input"), btn = $("collab-submit");
    const body = inp.value.trim();
    if (!body) return;
    if (!collabBodyValid(body)) { toast("口信内容过长（最多 4000 字）"); return; }
    btn.disabled = true;
    try {
      const r = await mapi("/collab/send", "POST", { ...collabRecipientPayload($("collab-target")), kind: "steer", body });
      inp.value = "";
      toast(collabSendResultNotice(r));
      await refreshStatus();
    } catch (err) {
      toast(err.message);
    } finally {
      btn.disabled = false;
    }
  };
}

$("refresh-btn").onclick = () => refreshStatus().then(() => toast("已刷新"));

async function boot() {
  const params = new URLSearchParams(location.search);
  const pairCode = params.get("p");
  const bootCode = params.get("b");
  if (pairCode || bootCode) {
    history.replaceState(null, "", "./");
  }
  if (pairCode) {
    try {
      const r = await mapi("/pair", "POST", { code: pairCode, label: "", platform: clientPlatformHint() });
      saveToken(r.token);
      if (r.boot_ticket) updateManifestBoot(r.boot_ticket);
      toast("扫码绑定成功！");
    } catch (e) {
      if (!token) { showPairView(e.message); return; }
    }
  } else if (bootCode && !token) {
    try {
      const r = await mapi("/boot", "POST", { boot: bootCode });
      saveToken(r.token);
    } catch {}
  }
  await refreshStatus(true);
  setInterval(() => {
    if (!document.hidden && !$("app-view").hidden) {
      refreshCollabBadges($("collab-workers"));
      refreshStatus(false);
    }
  }, 4000);
}

boot();
