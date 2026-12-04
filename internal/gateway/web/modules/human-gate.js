// 人工确认与权限：管理员权限弹窗、全局暂停与停止、等待人工回复的卡片、侧栏任务徽标。
// 主文件只注入依赖并调用返回的方法；暂停状态、待回复列表与 sudo 请求集合都收在这里。
import {node, active} from "./dom.js";
import {sameProjection} from "./projection.js";

export function createHumanGate({api, toast, showError, friendlyNodeName, clearError, renderNodesMatrix, getMe, getToken, getConsoleEpoch, getJobs, getFleetNodes}) {
  const $ = id => document.getElementById(id);
  const sudoRequests = new Set();
  let sudoTarget = null;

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
      const current = getFleetNodes().find(x => x.name === n.name);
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
      const current = getFleetNodes().find(x => x.name === name);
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

  /* ==================== HUMAN GATE (PAUSE / STOP) ==================== */
  let humanGateState = { paused: false, stopped: false };

  function renderHumanGate() {
    const bar = $("human-gate-bar"), pill = $("gate-state-pill"), tbtn = $("gate-toggle-btn"), sbtn = $("gate-stop-btn");
    if (!bar || !tbtn || !sbtn) return;
    if (!getMe()?.admin) { bar.hidden = true; return; }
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
    if (!getMe()?.admin) return;
    const epoch=getConsoleEpoch(),sessionToken=getToken();
    const value=await api("/human-gate");
    if(epoch!==getConsoleEpoch()||sessionToken!==getToken()||!getMe()?.admin)return;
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
    const runCount = getJobs().filter(active).length;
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
    if (!getMe()?.admin || !pendingHumanAsks.length) {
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
    if (!getMe()?.admin) return;
    const epoch=getConsoleEpoch(),sessionToken=getToken();
    const res = await api("/human-asks");
    if(epoch!==getConsoleEpoch()||sessionToken!==getToken()||!getMe()?.admin)return;
    const next=res?.asks||[];
    if(!sameProjection(pendingHumanAsks,next)){pendingHumanAsks=next;renderHumanAsks();}
  }

  function setAsks(next, force) {
    if (force || !sameProjection(pendingHumanAsks, next)) { pendingHumanAsks = next; renderHumanAsks(); }
  }

  function setGate(next, force) {
    if (force || !sameProjection(humanGateState, next)) { humanGateState = next; renderHumanGate(); }
  }

  function reset() {
    humanGateState = { paused: false, stopped: false };
    pendingHumanAsks = [];
    renderHumanAsks();
  }

  return { reset, setAsks, setGate, refreshAsks: refreshHumanAsks, refreshGate: refreshHumanGate, updateActivityBadge, toggleNodeSudo, sudoBusy: name => sudoRequests.has(name), sudoList: () => [...sudoRequests] };
}
