// Work activity, lifecycle, transport, unread mail and wake requests are independent facts.
export function collabStateInfo(w) {
  if (w.lifecycle) {
    if (w.lifecycle === "disconnected") return {dot:"offline",tagCls:"",text:"已断开"};
    if (w.lifecycle === "done") return {dot:"remote",tagCls:"succeeded",text:"已完工 ✓"};
    if (w.lifecycle === "onboarding") {
      return {dot:"online",tagCls:"warning",text:(w.onboard_reminds >= 3 ? "未登记" : "待入职")};
    }
    if (w.lifecycle === "working") {
      if (w.executing && w.active_waiter) return {dot:"online",tagCls:"running",text:"执行中 · 监听中"};
      if (w.executing) return {dot:"online",tagCls:"running",text:"执行中"};
      if (w.active_waiter) return {dot:"online",tagCls:"active",text:"监听中"};
      if (w.inflight > 0) return {dot:"online",tagCls:"active",text:"工具调用中"};
      return {dot:"remote",tagCls:"",text:"最近活跃"};
    }
    return {dot:"remote",tagCls:"",text:w.last_seen_at ? "最近活跃" : "等指令"};
  }
  if (w.executing || w.state === "running") return {dot:"online",tagCls:"running",text:w.active_waiter?"执行中 · 监听中":"执行中"};
  if (w.active_waiter || w.state === "listening") return {dot:"online",tagCls:"active",text:"监听中"};
  if (w.reception_state === "inflight_opportunity" || w.inflight > 0) return {dot:"online",tagCls:"active",text:"工具调用中"};
  if (w.connection_state === "offline") return {dot:"offline",tagCls:"",text:"离线"};
  if (w.state === "active" || w.recent_activity) return {dot:"online",tagCls:"active",text:"近期活跃"};
  if (w.connection_state === "unknown" && w.state === "offline") return {dot:"remote",tagCls:"",text:"连接未知"};
  return {dot:"remote",tagCls:"",text:"空闲"};
}

// Relative time is derived from the observed tool-call timestamp, never from
// bridge heartbeats or the duration of model thinking / command execution.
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

// Update only the existing label, not its surrounding card, selection or
// expanded history. Both UIs reuse their existing ticks; no network polling.
const badgeWorkers = new WeakMap();
export function bindCollabBadge(el, worker, now = Date.now()) {
  badgeWorkers.set(el, worker);
  el.dataset.collabStatus = "";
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
  const ready=workers.filter(w=>w.active_waiter || w.inflight>0).length;
  const pending=workers.filter(w=>w.queued_count || w.pending_ack_count).length;
  const archived=workers.filter(w=>w.archived && !w.queued_count && !w.pending_ack_count && !w.wake_pending).length;
  return workers.length+" 个会话"+(archived?"（"+archived+" 已归档）":"")+" · "+ready+" 个可即时收信"+(pending?" · "+pending+" 个有待处理消息":"");
}

export function collabSendNotice(state) {
  if(state==="woke_waiter") return "已通知监听通道，等待确认";
  if(state==="inflight_opportunity") return "消息已存入信箱，可随工具结果投递";
  return "消息已存入信箱，等待会话领取";
}
