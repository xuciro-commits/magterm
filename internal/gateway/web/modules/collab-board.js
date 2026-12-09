import {collabPartitionWorkers,collabOrderWorkers,collabSummary,bindCollabBadge,collabMsgStateInfo,collabSendResultNotice} from "./collab-state.js";
import {createOwnerInboxPanel} from "./owner-inbox.js";
import {node,brandIcon,confirmDialog,formDialog} from "./dom.js";
import {agentPresets} from "./agents.js";

function collabClientPreset(actor) {
  const a = String(actor || "").toLowerCase();
  if (!a) return null;
  const hit = agentPresets.find(x => x.icon && (x.defaultId === a || x.key === a)) || agentPresets.find(x => x.icon && (a.startsWith(x.key + "-") || a.startsWith(x.defaultId + "-")));
  return hit || null;
}

export function createCollabBoard({api, toast, showError, friendlyNodeName, getMe, getToken, getCurrentPanel, getClientsCache}) {
  const $ = id => document.getElementById(id);
  let collabBoard = { workers: [], messages: [], observed_meta: [] };
  let lastCollabSeq = null;
  const collabDrafts = new Map();
  const sending = new Set();
  const collabReplyOpen = new Set();
  const collabRowsOpen = new Set();
  const collabDetailOpen = new Set();
  const collabContinuityOpen = new Set();
  let collabContinuityRevealId = "";
  const continuityDrafts = new Map();
  let archivedWorkersOpen = false;
  const detailScrollTop = new Map();
  const rowScrollTop = new Map();
  let msgListScrollTop = 0;
  let collabMsgTab = "all";
  let collabFocusKey = "";
  let pendingBoardRender = false;
  const collabMsgLimit = 60;
  let olderCollabMsgs = [];
  let olderHasMore = true;
  let loadingOlderMsgs = false;
  let draggingWorkerId = "";
  const WORKER_ORDER_KEY = "magterm.collab.workerOrder.v1";
  const loadWorkerOrder = () => {
    try { const raw = localStorage.getItem(WORKER_ORDER_KEY); const arr = raw ? JSON.parse(raw) : []; return Array.isArray(arr) ? arr.filter(x => typeof x === "string") : []; } catch { return []; }
  };
  const saveWorkerOrder = ids => {
    try { localStorage.setItem(WORKER_ORDER_KEY, JSON.stringify(ids)); } catch {}
  };
  let workerOrder = loadWorkerOrder();

  function cardContains(el) {
    const c = $("collab-board-card");
    return Boolean(c && el && el.isConnected && c.contains(el));
  }

  function collabFocusWorker(id) {
    collabFocusKey = "w:" + id;
    renderCollabBoard();
  }

  function collabComposer({key, placeholder, submit, onClose, label = "发送"}) {
    const form = node("form", undefined, "collab-composer");
    const inp = document.createElement("textarea");
    inp.rows = 2; inp.autocomplete = "off"; inp.required = true;
    inp.placeholder = placeholder;
    inp.dataset.composerKey = key;
    inp.value = collabDrafts.get(key) || "";
    inp.oninput = () => collabDrafts.set(key, inp.value);
    inp.addEventListener("compositionstart", () => { inp.dataset.composing = "1"; });
    inp.addEventListener("compositionend", () => { inp.dataset.composing = ""; collabDrafts.set(key, inp.value); });
    inp.onblur = e => {
      if (inp.dataset.composing === "1") return;
      if (e.relatedTarget && form.contains(e.relatedTarget)) return;
      if (pendingBoardRender) requestAnimationFrame(() => {
        const active = document.activeElement;
        if (active?.dataset?.composerKey && cardContains(active)) return;
        renderCollabBoard();
      });
    };
    const btn = node("button", label, "primary");
    btn.type = "submit";
    btn.disabled = sending.has(key);
    btn.onmousedown = e => e.preventDefault();
    form.append(inp, btn);
    if (onClose) {
      const cancel = node("button", "取消", "quiet");
      cancel.type = "button";
      cancel.onclick = onClose;
      form.append(cancel);
    }
    inp.addEventListener("keydown",e=>{if(e.key==="Enter"&&!e.shiftKey&&!e.isComposing){e.preventDefault();form.requestSubmit();}});
    form.onsubmit = async e => {
      e.preventDefault();
      const body = inp.value;
      if (!body.trim()) return;
      if(sending.has(key))return;
      sending.add(key);btn.disabled = true;
      try {
        const r = await api("/collab/send", "POST", { ...submit, body });
        if((collabDrafts.get(key)||"")===body){collabDrafts.delete(key);inp.value="";}
        toast(collabSendResultNotice(r));
        onClose?.();
        await refreshCollabBoard();
      } catch (err) { showError(err); } finally { sending.delete(key);btn.disabled = false; }
    };
    if (collabFocusKey === key) {
      collabFocusKey = "";
      requestAnimationFrame(() => { if(inp.isConnected){inp.focus();inp.setSelectionRange(inp.value.length,inp.value.length);} });
    }
    return form;
  }

  function renderCollabContinuity(workers,links) {
    const panel=$("collab-continuity");
    if(panel)panel.hidden=true;
    return;
    const form=$("collab-continuity-form"), list=$("collab-continuity-links");
    if(!panel||!form||!list)return;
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
      if(prior&&prior.predecessor!==predecessor&&!(await confirmDialog("更换 "+successor+" 的前任为 "+predecessor+"？")))return;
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
  const collabReceptionText = w => w.active_waiter ? "监听接收" : (w.reception_state === "inflight_opportunity" || w.inflight > 0) ? "随工具结果投递" : "未监听 · 信箱暂存";
  const collabConnText = w => ({ online: "连接在线", offline: "连接离线" })[w.connection_state] || "连接未知";
  const collabWakeLabel = w => w.wake_pending ? (({ verifying: "核验中", dispatching: "唤醒中", wake_dispatched: "等待确认", uncertain: "结果不确定", manual_notified: "待人工唤醒", circuit_open: "已熔断" })[w.wake_state] || "待唤醒") : "暂无请求";
  const wakeToastText = state => ({ manual_notified: "仅登记待人工激活，宿主尚未唤醒", wake_dispatched: "已发起续接，等待对方显式 ACK", uncertain: "续接结果不确定，请勿重复启动", budget_exhausted: "协作额度已耗尽，请续签", circuit_open: "全局自动唤醒轮次已达熔断上限，请先重置", awaiting_ack: "会话已续调，等待明确确认，无需重复唤醒", not_pending: "消息已结束，无需激活", woke_waiter: "已通知等待通道", confirmed: "对方已显式 ACK 确认" })[state] || "消息仍在接收流程中";
  const collabShortDir = cwd => String(cwd || "").split("/").filter(Boolean).pop() || String(cwd || "");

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
      sec("会话身份", [["工程师", w.engineer_name ? w.engineer_name + (w.engineer_gender === "male" ? "（男）" : w.engineer_gender === "female" ? "（女）" : "") : ""], ["客户端", w.actor], ["会话 ID", w.id], ["身份级别", kind ? kind + (w.identity_kind === "handle" ? (w.handle_confirmed ? "（已确认）" : "（未确认）") : "") : ""], ["用户备注", w.owner_alias], ["登记角色", w.role], ["宿主", w.host_kind ? w.host_kind + (w.locator_verified ? " · 已绑定" : " · 尚未绑定") : "尚未绑定"]]),
      sec("执行状态", [["生命周期", collabLifecycleText(w)], ["命令执行", w.executing ? "正在执行" : "未在执行"], ["MCP 连接", collabConnText(w)], ...(w.active_waiter ? [["监听通道", "等待中"]] : []), ["最近调用", collabAgo(w.last_seen_at)], ["最近工具", w.last_tool], ["进行中的工具调用", w.inflight > 0 ? w.inflight : ""], ["当前任务编号", w.active_job], ["活动详情", w.activity_detail], ["入职提醒", w.lifecycle === "onboarding" && w.onboard_reminds ? w.onboard_reminds + " 次" : ""]]),
      sec("信箱", [["待领取", w.queued_count || 0], ["待确认", w.pending_ack_count || 0], ["接收方式", collabReceptionText(w)], ["宿主激活", collabWakeLabel(w)]]),
      sec("命令与目录", [["最近记录的命令", w.last_command ? "$ " + w.last_command : ""], ["工作目录", w.cwd], ["关注文件", claims]]),
      sec("完工", [["完工总结", w.done_summary], ["完工时间", collabClock(w.done_at)]]),
      sec("其他", [["创建时间", collabClock(w.created_at)], ["调用序号", w.call_seq]]),
    ].filter(Boolean);
  }

  const collabSeenMsgs = new Set();
  let collabSeenReady = false;
  let collabReceiptsOpen = false;

  function collabOutstandingItems(workers, messages) {
    const items = [];
    for (const w of workers) {
      const modelBadge = (w.actor_label || w.actor || "AI") + (w.slot ? " #" + w.slot : "");
      const name = w.engineer_name ? (w.engineer_name + " (" + modelBadge + ")") : (w.display_title || w.id);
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
          collabMsgTab = "owner";
          renderCollabBoard();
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
    const onActivityPage = getCurrentPanel() === "collab";
    if (!getMe()?.admin || !onActivityPage) { card.hidden = true; return; }
    const focused = document.activeElement;
    // Do not detach a composer during typing, IME/voice composition, or while submitting inside the card.
    const typingInCard = Boolean(focused?.dataset?.composerKey && focused.isConnected && card.contains(focused));
    const preserveComposer = typingInCard && (!collabFocusKey || collabFocusKey === focused.dataset.composerKey);
    // Defer only the subtree containing the active composer. A focused worker
    // input must not freeze incoming messages or the receipt for its own send.
    const pickerFocus = focused?.closest?.("[data-continuity-picker]");
    const preservePicker = Boolean(pickerFocus && wBox.contains(pickerFocus) && collabContinuityOpen.has(pickerFocus.dataset.continuityPicker));
    const preserveWorkers = (preserveComposer && wBox.contains(focused)) || preservePicker;
    const preserveMessages = preserveComposer && mBox.contains(focused);
    if (preserveComposer) collabFocusKey = "";
    pendingBoardRender = preserveWorkers || preserveMessages;
    const workers = collabBoard.workers || [];
    const liveMessages = collabBoard.messages || [];
    const seenMsgIds = new Set(liveMessages.map(m => m.id));
    const messages = [...liveMessages, ...olderCollabMsgs.filter(m => !seenMsgIds.has(m.id))].sort((a, b) => (b.created_at - a.created_at) || String(b.id).localeCompare(String(a.id)));
    renderCollabContinuity(workers,collabBoard.continuity_links||[]);
    const budgetBox=$("collab-budgets-list");
    if(budgetBox){
      const budgets=collabBoard.budgets||[];
      budgetBox.replaceChildren();budgetBox.hidden=!budgets.length;
      const byId=new Map(workers.map(w=>[w.id,w]));
      const fmtParty=id=>{const w=byId.get(id);return w?.engineer_name?(w.engineer_name+" ("+id+")"):id;};
      for(const b of budgets){
        const line=node("div",undefined,"collab-msg-row");
        const label=b.rounds===0?"已关闭":b.expires_at<=Date.now()?"已到期":b.messages_used>=b.rounds*2?"已用完":"有效";
        line.append(node("span",fmtParty(b.a)+" ↔ "+fmtParty(b.b)+" · 消息 "+b.messages_used+"/"+(b.rounds*2)+" · 唤醒 "+b.wakes_used+"/"+b.rounds+" · "+label));
        const renew=node("button","续签","quiet");renew.type="button";renew.disabled=!b.rounds;
        renew.onclick=async()=>{try{await api("/collab/budget/renew","POST",{a:b.a,b:b.b,generation:b.generation});await refreshCollabBoard();}catch(e){showError(e);}};
        line.append(renew);budgetBox.append(line);
      }
    }
    const budgetBtn=$("collab-budget-btn");
    if(budgetBtn)budgetBtn.onclick=async()=>{
      if(workers.length<2){toast("需要两个已确认身份的会话");return;}
      const opts=workers.map(w=>{
        const badge=(w.actor_label||w.actor||"AI")+(w.slot?" #"+w.slot:"");
        const lead=w.engineer_name?(w.engineer_name+" · "+badge):badge;
        const note=String(w.owner_alias||w.role||"").trim();
        return {value:w.id,label:note?lead+" · "+note.slice(0,22):lead};
      });
      const vals=await formDialog("配置同伴协作配额",[
        {key:"a",label:"第一个会话工牌",value:opts[0].value,options:opts},
        {key:"b",label:"第二个会话工牌",value:(opts.find(x=>x.value!==opts[0].value)||opts[0]).value,options:opts},
        {key:"rounds",label:"允许协作轮数（每轮两条消息，最多一次主动续接；0 关闭，默认 8 小时）",type:"number",value:"30",min:0,max:100}
      ],{confirmText:"保存配额"});
      if(!vals)return;
      const a=String(vals.a||"").trim(),b=String(vals.b||"").trim(),rounds=Number(vals.rounds);
      if(!a||!b||a===b){toast("请选择两个不同的会话工牌");return;}
      if(!Number.isInteger(rounds)||rounds<0||rounds>100){toast("请输入 0–100 整数");return;}
      try{await api("/collab/budget","PUT",{a,b,rounds,ttl_s:28800});toast(rounds>0?"已开启协作配额":"已关闭协作配额");await refreshCollabBoard();}catch(e){showError(e);}
    };

    const emptyHint = $("collab-empty");
    if (emptyHint) emptyHint.hidden = true;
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
      const modelBadge = client + (w.slot ? " #" + w.slot : "");
      const name = w.engineer_name || modelBadge;
      const genderPrefix = w.engineer_gender === "male" ? "男 · " : w.engineer_gender === "female" ? "女 · " : "";
      const offline = w.state === "offline" || w.lifecycle === "disconnected";
      const chip = node("div", undefined, "collab-worker-chip" + (offline ? " offline" : ""));

      const aliasAction = async () => {
        const vals = await formDialog("设置工程师姓名与职责备注", [
          { key: "engineer_name", label: "工程师姓名（留空则由系统名册重新分配不重名姓名）", value: w.engineer_name || "" },
          { key: "engineer_gender", label: "性别设定", value: w.engineer_gender || "female", options: [{ value: "female", label: "女工程师" }, { value: "male", label: "男工程师" }] },
          { key: "alias", label: "职责备注（可选）", value: w.owner_alias || "" }
        ], { confirmText: "保存" });
        if (!vals) return;
        try {
          await api("/collab/workers/" + encodeURIComponent(w.id), "PATCH", {
            engineer_name: String(vals.engineer_name || "").trim(),
            engineer_gender: String(vals.engineer_gender || "").trim(),
            owner_alias: String(vals.alias || "").trim()
          });
          await refreshCollabBoard();
        } catch (e) { showError(e); }
      };
      const bindAction = async () => {
        const knownKinds = ["chatgpt-web", "gemini-macos", "codex-cli", "claude-cli", "gemini-cli"];
        if (w.host_kind && !knownKinds.includes(w.host_kind)) knownKinds.unshift(w.host_kind);
        const vals = await formDialog("绑定真实会话定位符", [
          { key: "kind", label: "宿主类型", value: w.host_kind || "chatgpt-web", options: knownKinds },
          { key: "locator", label: "真实会话定位符（对话 URL、AX 标识或 CLI 会话 UUID）", value: w.host_locator || "" }
        ], { confirmText: "绑定" });
        if (!vals || !String(vals.locator || "").trim()) return;
        const locator = String(vals.locator).trim(), kind = String(vals.kind || "").trim();
        try { await api("/collab/workers/" + encodeURIComponent(w.id) + "/locator", "PUT", { host_kind: kind, host_locator: locator }); await refreshCollabBoard(); } catch (e) { showError(e); }
      };

      const popBody = () => {
        const box = node("div", undefined, "collab-detail-body");
        box.dataset.workerId = w.id;
        box.append(...collabPopSections(w));
        const links = collabBoard.continuity_links || [];
        const curLink = links.find(l => l.successor === w.id);
        if (curLink) {
          const linkRow = node("div", undefined, "collab-inline-continuity");
          linkRow.append(node("span", "已接续前任：" + curLink.predecessor, "collab-w-meta"));
          const unBtn = node("button", "解除接续", "quiet");
          unBtn.type = "button";
          unBtn.onclick = async () => {
            try { await api("/collab/continuity/" + encodeURIComponent(w.id), "DELETE"); toast("已解除接续"); await refreshCollabBoard(); } catch (e) { showError(e); }
          };
          linkRow.append(unBtn);
          box.append(linkRow);
        }
        const acts = node("div", undefined, "collab-detail-acts");
        const aliasBtn = node("button", "改名 / 备注", "chip-btn");
        aliasBtn.type = "button";
        aliasBtn.onclick = () => aliasAction();
        const bindBtn = node("button", w.locator_verified ? "重新定位" : "绑定会话", "chip-btn");
        bindBtn.type = "button";
        bindBtn.onclick = () => bindAction();
        acts.append(aliasBtn, bindBtn);
        const others = workers.filter(x => x.id !== w.id);
        if (others.length) {
          const isContOpen = collabContinuityOpen.has(w.id);
          const contBtn = node("button", isContOpen ? "收起接续" : (curLink ? "更换前任" : "接续前任"), "chip-btn");
          contBtn.type = "button";
          contBtn.onclick = () => {
            if (collabContinuityOpen.has(w.id)) {
              collabContinuityOpen.delete(w.id);
              continuityDrafts.delete(w.id);
              if (collabContinuityRevealId === w.id) collabContinuityRevealId = "";
            } else {
              collabContinuityOpen.add(w.id);
              collabContinuityRevealId = w.id;
            }
            renderCollabBoard();
          };
          acts.append(contBtn);
        }
        if (w.locator_verified && w.host_kind === "chatgpt-web" && /^https:\/\/chatgpt\.com\/c\/[0-9a-f-]{36}$/i.test(w.host_locator || "")) {
          const openBtn = node("button", "打开对话", "chip-btn");
          openBtn.type = "button";
          openBtn.onclick = () => window.open(w.host_locator, "_blank", "noopener,noreferrer");
          acts.append(openBtn);
        }
        box.append(acts);
        if (collabContinuityOpen.has(w.id) && others.length) {
          const picker = node("div", undefined, "collab-inline-continuity");
          picker.dataset.continuityPicker = w.id;
          const sel = document.createElement("select");
          sel.className = "std-select";
          sel.append(new Option("选择要接续的前任会话…", ""));
          for (const ow of others) {
            const label = (ow.display_title && ow.display_title !== ow.id ? ow.display_title : ow.id) + (ow.state === "offline" || ow.lifecycle === "disconnected" ? " · 离线" : "") + (ow.archived ? " · 已归档" : "");
            sel.append(new Option(label, ow.id));
          }
          sel.value = continuityDrafts.get(w.id) ?? curLink?.predecessor ?? "";
          sel.onchange = () => continuityDrafts.set(w.id, sel.value);
          const okBtn = node("button", "确认接续", "primary");
          okBtn.type = "button";
          okBtn.disabled = sending.has("continuity:" + w.id);
          okBtn.onclick = async () => {
            if (!sel.value) { toast("请先选择前任会话"); return; }
            const key = "continuity:" + w.id;
            if (sending.has(key)) return;
            sending.add(key);
            okBtn.disabled = true;
            try {
              await api("/collab/continuity/" + encodeURIComponent(w.id), "PUT", { predecessor: sel.value });
              collabContinuityOpen.delete(w.id);
              continuityDrafts.delete(w.id);
              toast("已记录工作接续");
              await refreshCollabBoard();
            } catch (e) { showError(e); } finally { sending.delete(key); okBtn.disabled = false; }
          };
          const cancelBtn = node("button", "取消", "quiet");
          cancelBtn.type = "button";
          cancelBtn.onclick = () => { collabContinuityOpen.delete(w.id); continuityDrafts.delete(w.id); renderCollabBoard(); };
          picker.append(sel, okBtn, cancelBtn);
          box.append(picker);
        }
        return box;
      };

      const head = node("div", undefined, "collab-w-head");
      const idwrap = node("div", undefined, "collab-w-id");
      const preset = collabClientPreset(w.actor);
      const avatar = node("span", preset ? undefined : (Array.from(client.trim())[0] || "?"), "collab-avatar" + (preset ? " has-logo" : ""));
      if (preset) avatar.append(brandIcon(preset.icon, { mono: !!preset.mono }));
      const connectionDot = node("span", undefined, "collab-connection-dot");
      connectionDot.dataset.connection = w.connection_state || "unknown";
      avatar.append(connectionDot);
      const who = node("div", undefined, "collab-w-who");
      const nameRow = node("div", undefined, "collab-w-namerow");
      nameRow.append(node("span", name, "collab-w-name"));
      if (w.engineer_name) nameRow.append(node("span", genderPrefix + modelBadge, "collab-alias"));
      if (w.owner_alias && w.owner_alias !== w.engineer_name) nameRow.append(node("span", w.owner_alias, "collab-alias"));
      who.append(nameRow, node("div", friendlyNodeName(w.node || "local") + (w.cwd ? " · " + collabShortDir(w.cwd) : ""), "collab-w-sub"));
      idwrap.append(avatar, who);
      const disBtn = node("button", "×", "collab-dismiss-btn");
      disBtn.type = "button";
      disBtn.title = "移除此工牌（会话已结束或上下文已满不再使用时点此清理）";
      disBtn.onclick = async () => {
        if (w.state === "running" && !(await confirmDialog("工位「" + w.id + "」当前正在执行命令，确定移除它的工牌吗？"))) return;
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
          const fullEl = node("div", full, "collab-row-full" + (mono ? " mono" : "")); fullEl.dataset.rowKey = rk; row.append(sm, fullEl);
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
      const wakeKey = "wake:" + w.id;
      const testWakeBtn = node("button", sending.has(wakeKey) ? "唤醒中…" : "测试唤醒", "quiet");
      testWakeBtn.type = "button";
      testWakeBtn.disabled = sending.has(wakeKey);
      testWakeBtn.title = w.locator_verified
        ? "复用 /collab/wake 触发真实宿主续接，等待对方模型显式 ACK（不替 AI 伪造确认）"
        : "请先绑定会话定位符后再测试唤醒";
      testWakeBtn.onclick = async () => {
        if (sending.has(wakeKey)) return;
        if (!w.locator_verified) {
          await bindAction();
          return;
        }
        sending.add(wakeKey);
        testWakeBtn.disabled = true;
        testWakeBtn.textContent = "唤醒中…";
        try {
          const now = Date.now();
          const pendingMsg = messages.find(m => m.to_worker === w.id && (!m.expires_at || m.expires_at > now) &&
            (m.state === "queued" || m.state === "inflight" || (m.state === "delivered" && !m.acknowledged_at && !m.replied_at && (m.ack_required || m.body === "唤醒连通性测试：请调用 collab/inbox 查收并显式 ACK。"))));
          let msgId = pendingMsg?.id || "";
          if (!msgId) {
            const sent = await api("/collab/send", "POST", { to: w.id, kind: "steer", body: "唤醒连通性测试：请调用 collab/inbox 查收并显式 ACK。" });
            msgId = sent?.message?.id || "";
          }
          if (!msgId) {
            toast("未能生成待唤醒消息");
            return;
          }
          const r = await api("/collab/wake", "POST", { worker: w.id, message_id: msgId });
          toast(wakeToastText(r.wake?.state));
        } catch (e) { showError(e); } finally {
          sending.delete(wakeKey);
          await refreshCollabBoard().catch(e => {
            renderCollabBoard();
            showError(e);
          });
        }
      };
      foot.append(collabComposer({
        key: "w:" + w.id,
        label: "捎句话",
        placeholder: "对 " + name + " 说一句话…",
        submit: { to: w.id, kind: "steer" },
      }));
      if (!w.archived) foot.append(testWakeBtn);
      foot.append(detailBtn);
      chip.append(foot);
      return chip;
    };

    if (!preserveWorkers) {
      for (const el of wBox.querySelectorAll(".collab-detail-body[data-worker-id]")) {
      detailScrollTop.set(el.dataset.workerId, el.scrollTop);
    }
    for (const el of wBox.querySelectorAll(".collab-row-full[data-row-key]")) {
      rowScrollTop.set(el.dataset.rowKey, el.scrollTop);
    }
    msgListScrollTop = mBox.scrollTop;
    wBox.replaceChildren();
      const {primary: rawPrimary, archived: archivedWorkers} = collabPartitionWorkers(workers);
      const primaryWorkers = collabOrderWorkers(rawPrimary, workerOrder);
      const primaryIds = primaryWorkers.map(w => w.id);
      if (primaryIds.length && primaryIds.some(id => !workerOrder.includes(id))) {
        workerOrder = [...workerOrder.filter(id => primaryIds.includes(id) || workers.some(w => w.id === id)), ...primaryIds.filter(id => !workerOrder.includes(id))];
        saveWorkerOrder(workerOrder);
      }
      for (const w of primaryWorkers) {
        const chip = buildWorkerChip(w);
        chip.dataset.workerId = w.id;
        chip.draggable = true;
        chip.addEventListener("dragstart", e => {
          if (e.target?.closest?.("input,textarea,select,button,summary,a")) { e.preventDefault(); return; }
          draggingWorkerId = w.id;
          chip.classList.add("dragging");
          e.dataTransfer?.setData("text/plain", w.id);
        });
        chip.addEventListener("dragend", () => {
          draggingWorkerId = "";
          chip.classList.remove("dragging");
          for (const el of wBox.querySelectorAll(".collab-worker-chip.drag-over")) el.classList.remove("drag-over");
        });
        chip.addEventListener("dragover", e => {
          if (!draggingWorkerId || draggingWorkerId === w.id) return;
          e.preventDefault();
          chip.classList.add("drag-over");
        });
        chip.addEventListener("dragleave", () => chip.classList.remove("drag-over"));
        chip.addEventListener("drop", e => {
          e.preventDefault();
          chip.classList.remove("drag-over");
          const srcId = draggingWorkerId || e.dataTransfer?.getData("text/plain");
          if (!srcId || srcId === w.id) return;
          const order = primaryWorkers.map(x => x.id);
          const from = order.indexOf(srcId), to = order.indexOf(w.id);
          if (from < 0 || to < 0) return;
          order.splice(from, 1);
          order.splice(to, 0, srcId);
          workerOrder = order;
          saveWorkerOrder(workerOrder);
          renderCollabBoard();
        });
        wBox.append(chip);
      }
      if (!workers.length) {
        const empty = node("div", undefined, "collab-board-empty");
        empty.append(node("strong", "还没有 AI 在岗"), node("span", "任意 AI 通过 Magterm 执行第一条命令后，它的工牌会自动出现在这里；也可以先在上方留口信，它上线后会收到。"));
        wBox.append(empty);
      }
      if (archivedWorkers.length) {
        const fold = document.createElement("details");
        fold.className = "collab-archive-fold";
        fold.open = archivedWorkersOpen;
        fold.ontoggle = () => { if (fold.isConnected) archivedWorkersOpen = fold.open; };
        const foldSum = document.createElement("summary");
        foldSum.className = "collab-w-meta";
        foldSum.style.cursor = "pointer";
        foldSum.textContent = "已归档与完工会话 (" + archivedWorkers.length + ")";
        fold.append(foldSum);
        for (const w of archivedWorkers) fold.append(buildWorkerChip(w));
        wBox.append(fold);
      }

    }
    if (preserveMessages) return;
    const recent = messages;
    mBox.hidden = recent.length === 0;
    mBox.replaceChildren();
    const buildMsgRow = m => {
      const row = node("div", undefined, "collab-msg-row" + (collabSeenReady && !collabSeenMsgs.has(m.id) ? " collab-enter" : ""));
      collabSeenMsgs.add(m.id);
      const head = node("div", undefined, "collab-msg-head");
      const route = node("div", undefined, "collab-msg-route");
      const makeMiniAvatar = (actor, isOwner, isAll) => {
        const av = node("span", undefined, "collab-msg-avatar" + (isOwner ? " owner" : ""));
        if (isOwner) {
          av.textContent = "主";
          return av;
        }
        if (isAll) {
          av.textContent = "全";
          return av;
        }
        const preset = collabClientPreset(actor);
        if (preset) {
          av.classList.add("has-logo");
          av.append(brandIcon(preset.icon, { mono: !!preset.mono }));
          return av;
        }
        av.textContent = Array.from(String(actor || "A").trim())[0]?.toUpperCase() || "?";
        return av;
      };
      const fromIsOwner = m.from_kind === "owner";
      const toIsOwner = m.to_actor === "owner";
      const toIsAll = m.to_actor === "*";
      const workerById = new Map(workers.map(w => [w.id, w]));
      const fmtMsgWorker = (wid, fallbackActor, role) => {
        const w = wid ? workerById.get(wid) : null;
        if (w?.engineer_name) return w.engineer_name + " (" + ((w.actor_label || w.actor || "AI") + (w.slot ? " #" + w.slot : "")) + ")";
        return (wid || fallbackActor) + (role ? (" (" + role + ")") : "");
      };
      const fromStr = fromIsOwner ? (m.from_actor?.startsWith("mobile:") ? "手机端" : "主人") : fmtMsgWorker(m.from_worker, m.from_actor, m.from_role);
      const toStr = toIsOwner ? "主人" : (m.to_worker ? fmtMsgWorker(m.to_worker, m.to_actor, "") : (toIsAll ? (m.to_cwd ? ("目录广播 " + m.to_cwd) : "全部在岗 AI") : m.to_actor));
      const fromActor = fromIsOwner ? "" : (m.from_actor || String(m.from_worker || "").split("#")[0]);
      const toActor = (toIsOwner || toIsAll) ? "" : (m.to_actor || String(m.to_worker || "").split("#")[0]);
      const fromWrap = node("span", undefined, "collab-msg-party");
      fromWrap.append(makeMiniAvatar(fromActor, fromIsOwner, false), node("span", fromStr, fromIsOwner ? "collab-owner-badge" : undefined));
      const toWrap = node("span", undefined, "collab-msg-party");
      toWrap.append(makeMiniAvatar(toActor, toIsOwner, toIsAll), node("span", toStr, toIsOwner ? "collab-owner-badge" : undefined));
      route.append(fromWrap, node("span", "→", "collab-msg-arrow"), toWrap);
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
      if(m.to_worker && (m.state==="queued" || m.state==="inflight" || m.state==="delivered"&&m.ack_required&&!m.transport_seen)){
        const target=workers.find(w=>w.id===m.to_worker);
        const wakeBtn=node("button",target?.wake_supported||target?.active_waiter||target?.inflight>0?"请求激活":"登记待激活","chip-btn");wakeBtn.type="button";
        wakeBtn.title=target?.wake_supported?"请求已核验的宿主续接":"没有已核验的宿主唤醒能力时，仅登记待人工续接，不会假装激活";
        wakeBtn.onclick=async()=>{try{const r=await api("/collab/wake","POST",{worker:m.to_worker,message_id:m.id});toast(wakeToastText(r.wake?.state));await refreshCollabBoard();}catch(e){showError(e);}};
        right.append(wakeBtn);
        const copyWake=node("button","复制续接语","quiet");copyWake.type="button";
        copyWake.onclick=()=>navigator.clipboard.writeText("请调用 collab/inbox 查收 "+m.id).then(()=>toast("已复制续接语")).catch(showError);
        right.append(copyWake);
        if(target?.locator_verified&&target.host_kind==="chatgpt-web"&&/^https:\/\/chatgpt\.com\/c\/[0-9a-f-]{36}$/i.test(target.host_locator||"")){
          const open=node("a","打开原会话","quiet");open.href=target.host_locator;open.target="_blank";open.rel="noopener noreferrer";right.append(open);
        }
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
          onClose: () => {
            collabReplyOpen.delete(m.id);
            if (document.activeElement?.dataset?.composerKey === "m:" + m.id) document.activeElement.blur();
            renderCollabBoard();
          },
        }));
      }
      return row;
    };
    const settledStates = new Set(["replied", "acknowledged", "withdrawn"]);
    const isExpired = m => m.state === "expired";
    const isSettled = m => !isExpired(m) && (settledStates.has(m.state) || (m.state === "delivered" && !m.ack_required && m.to_actor !== "owner"));
    const isPending = m => !isExpired(m) && !isSettled(m);
    const pendingCnt = recent.filter(isPending).length;
    const expiredCnt = recent.filter(isExpired).length;
    const ownerTodoCnt = Number(collabBoard.owner_inbox_counts?.owner_unacked || 0) + Number(collabBoard.owner_inbox_counts?.owner_awaiting_reply || 0);

    const tabsBox = $("collab-msg-tabs");
    const ownerCard = $("owner-inbox-card");
    if (tabsBox) {
      tabsBox.hidden = recent.length === 0 && ownerTodoCnt === 0;
      tabsBox.replaceChildren();
      const defs = [
        ["all", "全部 (" + recent.length + ")"],
        ["pending", "待处理" + (pendingCnt ? " (" + pendingCnt + ")" : "")],
        ["settled", "已处理"],
        ["expired", "已过期" + (expiredCnt ? " (" + expiredCnt + ")" : "")],
        ["owner", "我的待办" + (ownerTodoCnt ? " (" + ownerTodoCnt + ")" : "")],
      ];
      for (const [key, label] of defs) {
        const b = node("button", label, "seg" + (collabMsgTab === key ? " active" : ""));
        b.type = "button";
        b.dataset.tab = key;
        b.onclick = () => {
          collabMsgTab = key;
          if (key === "owner" && ownerCard) ownerCard.open = true;
          renderCollabBoard();
          if (key === "owner") ownerInboxPanel.refreshIfOpen();
        };
        tabsBox.append(b);
      }
    }

    if (collabMsgTab === "owner") {
      mBox.hidden = true;
      if (ownerCard) { ownerCard.hidden = false; ownerCard.open = true; }
    } else {
      if (ownerCard) ownerCard.hidden = true;
      const filtered = collabMsgTab === "pending" ? recent.filter(isPending)
        : collabMsgTab === "settled" ? recent.filter(isSettled)
        : collabMsgTab === "expired" ? recent.filter(isExpired)
        : recent;
      mBox.hidden = recent.length === 0 && filtered.length === 0;
      if (!filtered.length && recent.length > 0) {
        mBox.append(node("div", "当前分类下暂无消息", "collab-w-meta"));
      }
      for (const m of filtered) mBox.append(buildMsgRow(m));
      if (olderHasMore && messages.length > 0 && (collabBoard.has_more || messages.length >= collabMsgLimit)) {
        const moreBtn = node("button", loadingOlderMsgs ? "正在加载更早历史…" : ("加载更早历史（已显示 " + messages.length + " 条）"), "quiet collab-load-more");
        moreBtn.type = "button";
        moreBtn.disabled = loadingOlderMsgs;
        moreBtn.onclick = async () => {
          const oldest = messages.at(-1);
          if (!oldest || loadingOlderMsgs) return;
          const sessionToken = getToken(), session = api.stamp();
          loadingOlderMsgs = true;
          moreBtn.disabled = true;
          try {
            const q = new URLSearchParams({ limit: String(collabMsgLimit), before_ts: String(oldest.created_at || 0), before_id: String(oldest.id || "") });
            const r = await api("/collab/messages?" + q.toString());
            if (getToken() !== sessionToken || api.stamp() !== session || !getMe()?.admin) return;
            const batch = Array.isArray(r?.messages) ? r.messages : [];
            if (batch.length) {
              const seen = new Set(olderCollabMsgs.map(x => x.id));
              olderCollabMsgs = [...olderCollabMsgs, ...batch.filter(x => !seen.has(x.id))];
            }
            olderHasMore = Boolean(r?.has_more) && batch.length > 0;
          } catch (e) { showError(e); } finally {
            loadingOlderMsgs = false;
            if (getToken() === sessionToken && api.stamp() === session && getMe()?.admin) renderCollabBoard();
          }
        };
        mBox.append(moreBtn);
      }
    }
    for (const el of wBox.querySelectorAll(".collab-detail-body[data-worker-id]")) {
      const wid = el.dataset.workerId;
      if (collabContinuityRevealId && wid === collabContinuityRevealId) {
        el.scrollTop = el.scrollHeight;
        detailScrollTop.set(wid, el.scrollTop);
        el.querySelector(".collab-inline-continuity select")?.focus();
        collabContinuityRevealId = "";
        continue;
      }
      const saved = detailScrollTop.get(wid);
      if (saved) el.scrollTop = saved;
    }
    for (const el of wBox.querySelectorAll(".collab-row-full[data-row-key]")) {
      const saved = rowScrollTop.get(el.dataset.rowKey);
      if (saved) el.scrollTop = saved;
    }
    if (msgListScrollTop && !mBox.hidden) mBox.scrollTop = msgListScrollTop;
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
    if (!getMe()?.admin) return;
    const sessionToken = getToken(), session = api.stamp();
    const snap = await api("/collab/board?include_idle=1&limit=" + collabMsgLimit);
    if (getToken() !== sessionToken || api.stamp() !== session || !getMe()?.admin) return;
    const prevLive = collabBoard.messages || [];
    const nextLive = snap?.messages || [];
    if (prevLive.length) {
      const nextIds = new Set(nextLive.map(m => m.id));
      const olderIds = new Set(olderCollabMsgs.map(m => m.id));
      const rolledOut = prevLive.filter(m => !nextIds.has(m.id) && !olderIds.has(m.id));
      if (rolledOut.length) olderCollabMsgs = [...rolledOut, ...olderCollabMsgs];
    }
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
    const badge = (w.actor_label || w.actor || "AI") + (w.slot ? " #" + w.slot : "");
    return w.engineer_name ? (w.engineer_name + " · " + badge) : badge;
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
      (!needle || [w.engineer_name, w.id, w.actor_label, w.actor, w.owner_alias, w.summary, w.cwd].some(v => String(v || "").toLowerCase().includes(needle)))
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
      if(e.key==="Enter"&&st.open&&!st.items.length){e.preventDefault();toast("请先选择有效的 @ 会话");return;}
      if (e.key === "Escape" && st.open) { e.preventDefault(); closeCollabMention(); return; }
      if (e.key === "Enter" && !e.shiftKey && !st.open) { e.preventDefault(); $("collab-send-form").requestSubmit(); return; }
      if (e.key === "Backspace" && !collabBodyInput.value && collabMentions.length) { collabMentions.pop(); renderCollabMentionChips(); }
    });
  }
  renderCollabMentionChips();

  if ($("collab-send-form")) {
    $("collab-send-form").onsubmit = async e => {
      e.preventDefault();
      const inp = $("collab-send-body"), btn = $("collab-send-submit");
      const body = inp.value;
      if (!body.trim() || btn.disabled) return;
      if (collabMentionQuery(inp)) {toast("请先选择有效的 @ 会话");return;}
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

  function reset() {
    ownerInboxPanel.reset();
    pendingBoardRender=false;collabSeenMsgs.clear();collabSeenReady=false;collabReceiptsOpen=false;
    collabDrafts.clear();collabReplyOpen.clear();collabRowsOpen.clear();collabDetailOpen.clear();collabContinuityOpen.clear();collabContinuityRevealId="";continuityDrafts.clear();archivedWorkersOpen=false;detailScrollTop.clear();rowScrollTop.clear();msgListScrollTop=0;collabMsgTab="all";sending.clear();collabMentions.length=0;collabFocusKey="";
    if($("collab-send-body"))$("collab-send-body").value="";
    renderCollabMentionChips();closeCollabMention();
    lastCollabSeq = null;
    olderCollabMsgs = []; olderHasMore = true; loadingOlderMsgs = false;
    collabBoard = { workers: [], messages: [] };
    for (const id of ["collab-workers-list", "collab-messages-list"]) $(id)?.replaceChildren();
    if ($("collab-board-card")) $("collab-board-card").hidden = true;
  }

  function onSeq(seq) {
    if (seq === lastCollabSeq) return;
    const prev = lastCollabSeq;
    lastCollabSeq = seq;
    if (prev !== null) refreshCollabBoard().catch(() => {});
  }

  return { render: renderCollabBoard, refresh: refreshCollabBoard, reset, onSeq, ownerInboxPanel };
}
