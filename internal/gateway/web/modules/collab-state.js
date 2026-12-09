export function collabStateInfo(w) {
  if (w.lifecycle) {
    if (w.lifecycle === "disconnected") return {dot:"offline",tagCls:"",text:"已断开"};
    if (w.lifecycle === "done") return {dot:"remote",tagCls:"succeeded",text:"已完工 ✓"};
    if (w.lifecycle === "onboarding") {
      return {dot:"online",tagCls:"warning",text:(w.onboard_reminds >= 3 ? "未登记" : "待入职")};
    }
    if (w.lifecycle === "working") {
      if (w.executing && w.connection_state === "offline") return {dot:"remote",tagCls:"warning",text:"会话已离线 · 后台任务运行中"};
      if (w.executing && w.active_waiter) return {dot:"online",tagCls:"running",text:"执行中 · 监听中"};
      if (w.executing) return {dot:"online",tagCls:"running",text:"执行中"};
      if (w.active_waiter) return {dot:"online",tagCls:"active",text:"监听中"};
      if (w.inflight > 0) return {dot:"online",tagCls:"active",text:"工具调用中"};
      return {dot:"remote",tagCls:"",text:"最近活跃"};
    }
    return {dot:"remote",tagCls:"",text:w.last_seen_at ? "最近活跃" : "等指令"};
  }
  if (w.executing && w.connection_state === "offline") return {dot:"remote",tagCls:"warning",text:"会话已离线 · 后台任务运行中"};
  if (w.executing || w.state === "running") return {dot:"online",tagCls:"running",text:w.active_waiter?"执行中 · 监听中":"执行中"};
  if (w.active_waiter || w.state === "listening") return {dot:"online",tagCls:"active",text:"监听中"};
  if (w.reception_state === "inflight_opportunity" || w.inflight > 0) return {dot:"online",tagCls:"active",text:"工具调用中"};
  if (w.connection_state === "offline") return {dot:"offline",tagCls:"",text:"离线"};
  if (w.state === "active" || w.recent_activity) return {dot:"online",tagCls:"active",text:"近期活跃"};
  if (w.connection_state === "unknown" && w.state === "offline") return {dot:"remote",tagCls:"",text:"连接未知"};
  return {dot:"remote",tagCls:"",text:"空闲"};
}

export function collabRelativeTime(at, now = Date.now()) {
  if (!Number.isFinite(at) || at <= 0) return "";
  const sec = Math.max(0, Math.floor((now - at) / 1000));
  if (sec < 10) return "刚刚";
  if (sec < 60) return sec + "秒前";
  if (sec < 3600) return Math.floor(sec / 60) + "分钟前";
  if (sec < 86400) return Math.floor(sec / 3600) + "小时前";
  return Math.floor(sec / 86400) + "天前";
}

export function collabBadgeText(w, now = Date.now()) {
  const state = collabStateInfo(w).text;
  const done = w.lifecycle === "done" && w.done_at > 0;
  const age = collabRelativeTime(done ? w.done_at : w.last_seen_at, now);
  const activity = age ? (done || state === "最近活跃" ? age : "最后调用 " + age) : "";
  return [state, activity, ...collabMailText(w)].filter(Boolean).join(" · ");
}

const badgeWorkers = new WeakMap();
export function bindCollabBadge(el, worker, now = Date.now()) {
  badgeWorkers.set(el, worker);
  el.dataset.collabStatus = "";
  el.dataset.statusTone = collabWorkerTone(worker);
  el.textContent = collabBadgeText(worker, now);
}
export function refreshCollabBadges(root, now = Date.now()) {
  if (!root) return;
  for (const el of root.querySelectorAll("[data-collab-status]")) {
    const worker = badgeWorkers.get(el);
    if (!worker) continue;
    const text = collabBadgeText(worker, now);
    if (el.textContent !== text) el.textContent = text;
  }
}

export function collabPartitionWorkers(workers) {
  const list = Array.isArray(workers) ? workers : [];
  const primary = [], archived = [];
  for (const w of list) {
    const hasPending = Boolean(w.queued_count || w.pending_ack_count || w.wake_pending || w.executing || w.active_waiter || w.inflight > 0);
    if (w.archived && !hasPending) archived.push(w);
    else primary.push(w);
  }
  return {primary, archived};
}

export function collabWakeText(w) {
  if (!w.wake_pending) return "";
  return ({verifying:"正在核验",dispatching:"正在唤醒",wake_dispatched:"等待唤醒确认",uncertain:"唤醒结果不确定",manual_notified:"待人工唤醒"})[w.wake_state] || "待唤醒";
}

export function collabMailText(w) {
  return [w.queued_count ? "待收 "+w.queued_count : "",w.pending_ack_count ? "待确认 "+w.pending_ack_count : "",collabWakeText(w)].filter(Boolean);
}

export function collabSummary(workers) {
  const ready=workers.filter(w=>w.active_waiter).length;
  const inflight=workers.filter(w=>!w.active_waiter&&w.inflight>0).length;
  const pending=workers.filter(w=>w.queued_count || w.pending_ack_count).length;
  const archived=workers.filter(w=>w.archived && !w.queued_count && !w.pending_ack_count && !w.wake_pending).length;
  return workers.length+" 个会话"+(archived?"（"+archived+" 已归档）":"")+" · "+ready+" 个监听中"+(inflight?" · "+inflight+" 个随工具返回收信":"")+(pending?" · "+pending+" 个有待处理消息":"");
}

export function collabSendNotice(state) {
  if(state==="reused")return "已存在同一消息，无需重复发送";
  if(state==="delivered_owner")return "已存入主人收件箱，等待查看";
  if(state==="woke_waiter") return "已通知等待中的调用，尚未确认";
  if(state==="inflight_opportunity") return "消息已存入信箱，可随工具结果投递";
  return "已存入信箱；当前无即时接收通道，等待下次调用";
}

export function collabWorkerTone(w) {
  if (w.wake_pending && w.wake_state === "uncertain") return "error";
  if (w.queued_count || w.pending_ack_count || (w.wake_pending && w.wake_state === "manual_notified") || w.lifecycle === "onboarding" || (w.executing && w.connection_state === "offline")) return "attention";
  if (w.executing || w.active_waiter || w.inflight > 0 || w.state === "running") return "normal";
  return "neutral";
}

export function collabMsgStateInfo(m) {
  if(m.state==="replied"&&m.replied_by_id==="owner:resolved")return {text:"已线下处理",tone:"normal",tip:"主人显式标记已处理，未发送文字回复"};
  if(m.state==="delivered"&&m.to_actor==="owner")return {text:"待主人确认",tone:"attention",tip:"已存入主人收件箱，尚未显式确认"};
  if (m.state === "replied") return {text:"已回复 ↩",tone:"normal",tip:m.replied_by_id ? "已由 "+m.replied_by_id+" 引用回复" : "已被引用回复"};
  if (m.state === "acknowledged") return {text:"已确认",tone:"normal",tip:["question","task","review"].includes(m.kind)?"已确认收到，尚待业务回复":"接收方显式确认消息 ID"};
  if(m.state==="delivered"&&m.from_kind==="peer")return {text:"已投递",tone:"normal",tip:m.transport_seen?"同一会话已续调，传输回执已自动记录；不等于模型已读或业务已处理":"网关已发出，后续调用自动记录传输回执；无需手动确认"};
  if(m.state==="delivered"&&m.transport_seen&&m.ack_required)return {text:"已续调 · 待确认",tone:"attention",tip:"投递后同一会话发生了后续工具调用；不代表模型已读或接受任务"};
  if (m.state === "delivered") return {text:m.ack_required?"已投递 · 待确认":"已投递",tone:m.ack_required?"attention":"normal",tip:m.ack_required?"已随响应发出，尚待回执":"网关已发出；不等于模型已读"};
  if (m.state === "inflight") return {text:"投递中",tone:"normal",tip:"消息已被领取，正在准备响应"};
  if (m.state === "withdrawn") return {text:"已撤回",tone:"neutral",tip:"发送方在领取前撤回消息"};
  if (m.state === "expired") return {text:"已过期",tone:"error",tip:"超时未领取或目标工牌已移除"};
  return {text:"待领取",tone:"attention",tip:"消息已存入信箱，等待接收方领取"};
}

export function collabSelectedTargets(sel) {
  return [...sel.options].filter(o=>o.selected&&!o.disabled).map(o=>o.value).filter(Boolean);
}
export function collabRestoreTargets(sel, previous, initial=false) {
  for(const o of sel.options){
    o.disabled=sel.multiple&&!/^.+#[1-9]\d*$/.test(o.value);
    o.selected=false;
  }
  sel.selectedIndex=-1;
  const wanted=new Set(previous);
  const available=[...sel.options].filter(o=>!o.disabled&&wanted.has(o.value));
  for(const o of sel.multiple?available:available.slice(0,1))o.selected=true;
  if(initial&&!available.length&&!sel.multiple){
    const first=[...sel.options].find(o=>o.value!=="*"&&!o.disabled);
    if(first)first.selected=true;
  }
}
export function collabSetMulti(sel,enabled){
  const previous=collabSelectedTargets(sel);
  sel.multiple=!!enabled;
  sel.size=enabled?3:1;
  collabRestoreTargets(sel,previous);
}
export function collabPickTarget(sel,id){
  const opt=[...sel.options].find(o=>o.value===id&&!o.disabled);
  if(!opt)return;
  if(sel.multiple)opt.selected=!opt.selected;
  else sel.value=id;
}
export function collabRecipientPayload(sel,replyTo=""){
  const ids=collabSelectedTargets(sel);
  if(replyTo)return {reply_to:replyTo};
  if(!ids.length)throw new Error("请先选择接收会话");
  if(!sel.multiple)return {to:ids[0]};
  if(ids.some(id=>!/^.+#[1-9]\d*$/.test(id)))throw new Error("多人发送仅支持具体会话");
  return {to_workers:ids};
}
export function collabSendResultNotice(r){
  if(Array.isArray(r.recipients)&&r.recipients.length>1)
    return "已存入 "+r.recipients.length+" 个会话信箱，等待各自确认";
  return collabSendNotice(r.delivery_state);
}


export function collabOrderWorkers(workers, savedOrder = []) {
  const list = Array.isArray(workers) ? workers.slice() : [];
  const rank = new Map();
  if (Array.isArray(savedOrder)) {
    savedOrder.forEach((id, idx) => { if (id && !rank.has(id)) rank.set(id, idx); });
  }
  return list.sort((a, b) => {
    const ra = rank.has(a.id) ? rank.get(a.id) : Number.MAX_SAFE_INTEGER;
    const rb = rank.has(b.id) ? rank.get(b.id) : Number.MAX_SAFE_INTEGER;
    if (ra !== rb) return ra - rb;
    const ca = Number(a.created_at) || 0, cb = Number(b.created_at) || 0;
    if (ca !== cb) return ca - cb;
    return String(a.id || "").localeCompare(String(b.id || ""));
  });
}

export function isTransientMobileConnText(text) {
  const s = String(text || "").trim();
  return !s || s === "正在连接…" || s === "等待绑定" || s.startsWith("电脑暂未在线");
}

export function normalizeMobileConnName(text, fallback = "家里电脑") {
  const s = String(text || "").trim();
  return isTransientMobileConnText(s) ? fallback : s;
}
