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

// Native HTML <dialog> confirmation helper that works reliably inside macOS
// WKWebView (where window.confirm silently returns false without WKUIDelegate).
export function confirmDialog(message, { confirmText = "确定", cancelText = "取消", danger = false } = {}) {
  return new Promise(resolve => {
    const dlg = document.createElement("dialog");
    dlg.style.cssText = "padding:18px 20px;border-radius:12px;border:1px solid var(--line,#333);background:var(--card,#1c1c1e);color:var(--fg,#f2f2f7);max-width:420px;width:calc(100vw - 32px);box-shadow:0 16px 40px rgba(0,0,0,.45);";
    const body = node("p", String(message || ""), undefined);
    body.style.cssText = "margin:0 0 16px;white-space:pre-wrap;line-height:1.5;font-size:13.5px;color:var(--fg,#f2f2f7);";
    const acts = node("div", undefined, undefined);
    acts.style.cssText = "display:flex;justify-content:flex-end;gap:8px;";
    const cancelBtn = node("button", cancelText, "quiet");
    cancelBtn.type = "button";
    const okBtn = node("button", confirmText, danger ? "danger" : "primary");
    okBtn.type = "button";
    let settled = false;
    const finish = val => {
      if (settled) return;
      settled = true;
      try { if (dlg.open) dlg.close(); } catch {}
      dlg.remove();
      resolve(val);
    };
    cancelBtn.onclick = () => finish(false);
    okBtn.onclick = () => finish(true);
    dlg.addEventListener("cancel", e => { e.preventDefault(); finish(false); });
    dlg.addEventListener("click", e => { if (e.target === dlg) finish(false); });
    acts.append(cancelBtn, okBtn);
    dlg.append(body, acts);
    document.body.append(dlg);
    if (typeof dlg.showModal === "function") {
      dlg.showModal();
    } else {
      dlg.setAttribute("open", "");
    }
    okBtn.focus();
  });
}

// Native HTML <dialog> form helper that works reliably inside macOS WKWebView
// (where window.prompt silently returns null without WKUIDelegate).
export function formDialog(title, fields, { confirmText = "确定", cancelText = "取消" } = {}) {
  return new Promise(resolve => {
    const dlg = document.createElement("dialog");
    dlg.style.cssText = "padding:18px 20px;border-radius:12px;border:1px solid var(--line,#333);background:var(--card,#1c1c1e);color:var(--fg,#f2f2f7);max-width:440px;width:calc(100vw - 32px);box-shadow:0 16px 40px rgba(0,0,0,.45);";
    const form = document.createElement("form");
    form.method = "dialog";
    form.style.cssText = "margin:0;display:flex;flex-direction:column;gap:12px;";
    if (title) {
      const hd = node("div", String(title), undefined);
      hd.style.cssText = "font-size:14.5px;font-weight:600;color:var(--fg,#f2f2f7);margin-bottom:2px;";
      form.append(hd);
    }
    const controls = new Map();
    let firstInput = null;
    for (const f of fields || []) {
      const wrap = node("label", undefined, undefined);
      wrap.style.cssText = "display:flex;flex-direction:column;gap:5px;font-size:12.5px;color:var(--muted,#a1a1aa);";
      if (f.label) wrap.append(node("span", String(f.label)));
      let ctl;
      if (Array.isArray(f.options)) {
        ctl = document.createElement("select");
        for (const opt of f.options) {
          const val = typeof opt === "object" ? String(opt.value ?? "") : String(opt);
          const text = typeof opt === "object" ? String(opt.label ?? val) : String(opt);
          const o = document.createElement("option");
          o.value = val;
          o.textContent = text;
          if (val === String(f.value ?? "")) o.selected = true;
          ctl.append(o);
        }
      } else {
        ctl = document.createElement("input");
        ctl.type = f.type || "text";
        ctl.value = String(f.value ?? "");
        if (f.placeholder) ctl.placeholder = String(f.placeholder);
        if (f.min !== undefined) ctl.min = String(f.min);
        if (f.max !== undefined) ctl.max = String(f.max);
      }
      ctl.style.cssText = "padding:8px 10px;border-radius:8px;border:1px solid var(--line,#3a3a3c);background:var(--bg,#111113);color:var(--fg,#f2f2f7);font-size:13px;width:100%;box-sizing:border-box;";
      wrap.append(ctl);
      form.append(wrap);
      controls.set(f.key, ctl);
      if (!firstInput) firstInput = ctl;
    }
    const acts = node("div", undefined, undefined);
    acts.style.cssText = "display:flex;justify-content:flex-end;gap:8px;margin-top:4px;";
    const cancelBtn = node("button", cancelText, "quiet");
    cancelBtn.type = "button";
    const okBtn = node("button", confirmText, "primary");
    okBtn.type = "submit";
    let settled = false;
    const finish = val => {
      if (settled) return;
      settled = true;
      try { if (dlg.open) dlg.close(); } catch {}
      dlg.remove();
      resolve(val);
    };
    cancelBtn.onclick = () => finish(null);
    form.onsubmit = e => {
      e.preventDefault();
      const out = {};
      for (const [k, ctl] of controls.entries()) out[k] = ctl.value;
      finish(out);
    };
    dlg.addEventListener("cancel", e => { e.preventDefault(); finish(null); });
    dlg.addEventListener("click", e => { if (e.target === dlg) finish(null); });
    acts.append(cancelBtn, okBtn);
    form.append(acts);
    dlg.append(form);
    document.body.append(dlg);
    if (typeof dlg.showModal === "function") {
      dlg.showModal();
    } else {
      dlg.setAttribute("open", "");
    }
    if (firstInput) firstInput.focus();
  });
}
