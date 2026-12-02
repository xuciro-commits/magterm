export function node(tag, text, cls) {
  const n = document.createElement(tag);
  if (text !== undefined) n.textContent = text;
  if (cls) n.className = cls;
  return n;
}
export function makeSwitch(isOn, label, onToggle) {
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
export function brandIcon(src, { tile = false, mono = false, fallbackSvg = "" } = {}) {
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

export const active = j => ["starting", "running", "waiting_for_human"].includes(j.state);
export const stateLabel = s => ({
  starting: "启动中", running: "运行中", waiting_for_human: "等待人工回复", succeeded: "已完成",
  failed: "非零退出", cancelled: "已终止", timed_out: "已超时", lost: "已失联", interrupted:"已中断（远端结果未知）"
}[s] || s);

export function formatDuration(ms) {
  if (!Number.isFinite(ms) || ms < 0) return "";
  if (ms < 1000) return ms + "ms";
  if (ms < 60000) return (ms / 1000).toFixed(1) + "s";
  return Math.floor(ms / 60000) + "m" + Math.round((ms % 60000) / 1000) + "s";
}
