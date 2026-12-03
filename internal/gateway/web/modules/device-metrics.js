import {node} from "./dom.js";

export function fmtSampleAge(ts) {
  if (!ts) return "未采样";
  const sec = Math.max(0, Math.floor((Date.now() - ts) / 1000));
  if (sec < 60) return "刚刚";
  const min = Math.floor(sec / 60);
  return min < 60 ? (min + " 分钟前") : (Math.floor(min / 60) + " 小时前");
}
export function shortCPUName(m) {
  if (!m) return "";
  return m.replace(/\(R\)|\(TM\)|CPU|Processor/gi, "").replace(/\s+/g, " ").trim().slice(0, 22);
}
export function shortOSName(osVer, rt) {
  const raw = (osVer || rt?.os || "").toLowerCase();
  if (raw.includes("macos") || raw.includes("darwin")) return { text: osVer || "macOS", cls: "nb-macos" };
  if (raw.includes("windows") || raw.includes("win32")) return { text: osVer || "Windows", cls: "nb-windows" };
  if (raw.includes("android")) return { text: osVer || "Android", cls: "nb-linux" };
  if (raw.includes("openwrt")) return { text: (osVer || "OpenWrt").replace(/-SNAPSHOT/i, ""), cls: "nb-openwrt" };
  if (raw.includes("linux") || raw.includes("ubuntu") || raw.includes("debian")) return { text: osVer || "Linux", cls: "nb-linux" };
  return { text: osVer || rt?.os || "", cls: "nb-other" };
}
export function fmtCompactSize(mb) {
  if (!mb || mb <= 0) return "0 GB";
  if (mb >= 1024) {
    const gb = mb / 1024;
    return (gb >= 100 ? Math.round(gb) : Number(gb.toFixed(1))) + " GB";
  }
  return Math.round(mb) + " MB";
}
export function fmtCompactDisk(gb) {
  if (!Number.isFinite(gb) || gb < 0) return "0 GB";
  if (gb >= 1000) return Number((gb / 1024).toFixed(1)) + " TB";
  if (gb >= 100) return Math.round(gb) + " GB";
  return Number(gb.toFixed(1)) + " GB";
}
export function fmtNetRate(bps) {
  if (!bps || bps < 1024) return "0 KB/s";
  if (bps >= 1048576) return (bps / 1048576).toFixed(1) + " MB/s";
  return Math.round(bps / 1024) + " KB/s";
}
export function makeInlineStat(label, value, valCls = "") {
  const el = node("div", undefined, "node-stat");
  el.append(node("span", label, "node-stat-k"), node("span", value, "node-stat-v " + valCls));
  return el;
}
export function makeInlineMetric(label, ratioText, pctText, pct, barCls, muted = false) {
  const el = node("div", undefined, "node-metric" + (muted ? " muted" : ""));
  const top = node("div", undefined, "node-metric-top");
  const left = node("span", label, "node-metric-k");
  const right = node("span", undefined, "node-metric-v");
  if (ratioText) right.append(node("span", ratioText));
  if (pctText) {
    if (ratioText) right.append(node("span", " · "));
    right.append(node("b", pctText));
  }
  top.append(left, right);
  const track = node("div", undefined, "node-bar-track");
  const sev = (pct != null && pct >= 92) ? " crit" : (pct != null && pct >= 80) ? " warn" : "";
  const fill = node("div", undefined, "node-bar-fill " + barCls + sev);
  fill.style.width = (!muted && pct != null ? Math.max(3, Math.min(100, pct)) : 0) + "%";
  track.append(fill);
  el.append(top, track);
  return el;
}
