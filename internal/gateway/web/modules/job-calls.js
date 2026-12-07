import {node} from "./dom.js";

const fmt = ms => ms < 1000 ? Math.max(0, ms) + " ms" : (ms / 1000).toFixed(1) + " 秒";

export function createJobCalls({api, root, getMe}) {
  let currentId = "", lastFetch = 0, flight = false, signature = "", timer = 0;
  const details = new Map();
  const openCalls = new Set();
  const pre = text => node("pre", text || "（无文本内容）", "pg-pre");

  async function loadCall(r) {
    const k = r.id + ":" + r.started + ":" + (r.ended || 0);
    if (details.has(k)) return details.get(k);
    const v = await api("/plugins/routing/calls/" + r.id + "?started=" + r.started);
    if (details.size >= 128) details.delete(details.keys().next().value);
    details.set(k, v);
    return v;
  }

  async function fill(box, r) {
    const waited = r.waited_ms !== undefined && r.waited_ms !== null ? fmt(r.waited_ms) : "未单独测量";
    box.append(node("div", "选择节点 " + (r.routed_at ? fmt(r.routed_at - r.started) : "未选择") + " · 调用总耗时 " + (r.ended ? fmt(r.ended - r.started) : "等待中") + " · 节点选择后 " + (r.ended && r.routed_at ? fmt(r.ended - r.routed_at) : "—") + "（含执行与等待） · 本地等待 " + waited, "job-call-meta"));
    if (!r.routed) { box.append(node("p", "未授权或未选择节点；没有请求内容。", "cap-muted")); return; }
    try {
      const v = await loadCall(r);
      if (!box.isConnected) return;
      box.append(node("small", "发送请求", "job-call-meta"), pre(JSON.stringify(v.request || {}, null, 2)), node("small", "返回结果", "job-call-meta"), pre(v.response));
      if (v.response_truncated) box.append(node("p", "返回预览已截断。", "cap-muted"));
    } catch (e) {
      if (box.isConnected) box.append(node("p", "调用明细不可用：" + (e.message || e), "cap-muted"));
    }
  }

  function render(calls) {
    root.replaceChildren();
    root.hidden = calls.length === 0;
    if (!calls.length) return;
    root.append(node("div", "调用明细 · " + calls.length + " 次", "job-call-h"));
    for (const r of calls) {
      const code = r.exit_code !== undefined && r.exit_code !== null ? "Exit " + r.exit_code : (r.ended ? "已返回" : "等待中");
      const label = r.tool + (r.task ? " · " + r.task : "") + " · " + code + " · " + (r.ended ? fmt(r.ended - r.started) : "等待中");
      if (calls.length === 1) {
        const box = node("div", undefined, "job-call");
        box.append(node("div", label, "job-call-title"));
        root.append(box);
        fill(box, r);
      } else {
        const d = document.createElement("details");
        d.className = "job-call";
        d.open = openCalls.has(r.id);
        d.append(node("summary", label, "job-call-title"));
        let loaded = false;
        const expand = () => {
          if (d.open) openCalls.add(r.id); else openCalls.delete(r.id);
          if (d.open && !loaded) { loaded = true; fill(d, r); }
        };
        d.addEventListener("toggle", expand);
        root.append(d);
        if (d.open) expand();
      }
    }
  }

  function clear() {
    clearTimeout(timer); timer = 0;
    currentId = ""; signature = ""; lastFetch = 0;
    openCalls.clear();
    root.hidden = true;
    root.replaceChildren();
  }

  async function show(j) {
    if (!getMe()?.admin || !j?.id) return;
    if (j.id !== currentId) { clear(); currentId = j.id; }
    const now = Date.now();
    if (flight || now - lastFetch < 2000) {
      if (!timer) timer = setTimeout(() => { timer = 0; if (currentId === j.id) show(j); }, 2100);
      return;
    }
    lastFetch = now; flight = true;
    try {
      const q = new URLSearchParams();
      if (j.node) q.set("node", j.node);
      if (j.actor) q.set("actor", j.actor);
      const qs = q.toString();
      const data = await api("/plugins/routing/job-calls/" + encodeURIComponent(j.id) + (qs ? "?" + qs : ""));
      if (currentId !== j.id) return;
      const calls = (data.calls || []).sort((a, b) => a.started - b.started || a.id - b.id);
      const sig = JSON.stringify(calls);
      if (sig === signature) return;
      signature = sig;
      render(calls);
    } catch {
      if (currentId === j.id) root.hidden = true;
    } finally { flight = false; }
  }

  return { show, clear };
}
