// Work activity, lifecycle, transport, unread mail and wake requests are independent facts.
export function collabStateInfo(w) {
  if (w.lifecycle) {
    if (w.lifecycle === "disconnected") return {dot:"offline",tagCls:"",text:"已断开"};
    if (w.lifecycle === "done") return {dot:"remote",tagCls:"succeeded",text:"已完工 ✓"};
    if (w.lifecycle === "onboarding") {
      return {dot:"online",tagCls:"warning",text:(w.onboard_reminds >= 3 ? "未登记" : "待入职")};
    }
    if (w.lifecycle === "working") {
      if (w.executing && w.active_waiter) return {dot:"online",tagCls:"running",text:"干活中 · 监听"};
      if (w.executing) return {dot:"online",tagCls:"running",text:"干活中 · 执行"};
      if (w.active_waiter) return {dot:"online",tagCls:"active",text:"干活中 · 监听"};
      return {dot:"online",tagCls:"active",text:"干活中"};
    }
    return {dot:"remote",tagCls:"",text:"等指令"};
  }
  if (w.executing || w.state === "running") return {dot:"online",tagCls:"running",text:w.active_waiter?"执行中 · 监听中":"执行中"};
  if (w.active_waiter || w.state === "listening") return {dot:"online",tagCls:"active",text:"监听中"};
  if (w.reception_state === "inflight_opportunity" || w.inflight > 0) return {dot:"online",tagCls:"active",text:"工具调用中"};
  if (w.connection_state === "offline") return {dot:"offline",tagCls:"",text:"离线"};
  if (w.state === "active" || w.recent_activity) return {dot:"online",tagCls:"active",text:"近期活跃"};
  if (w.connection_state === "unknown" && w.state === "offline") return {dot:"remote",tagCls:"",text:"连接未知"};
  return {dot:"remote",tagCls:"",text:"空闲"};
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
