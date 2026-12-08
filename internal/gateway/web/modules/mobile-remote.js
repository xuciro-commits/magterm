import {node} from "./dom.js";

export function createMobileRemote({api, toast, showError, refresh, getMe}) {
  const $ = id => document.getElementById(id);
  let webPushConfig = { public_key: "", subscriptions: [] };
  let mobileRemoteState = null;
  let lastMobileStamp = null;

  function formatRelativeTime(ms) {
    if (!ms) return "";
    const sec = Math.max(0, Math.floor((Date.now() - ms) / 1000));
    if (sec < 60) return "刚刚活跃";
    if (sec < 3600) return Math.floor(sec / 60) + " 分钟前活跃";
    if (sec < 86400) return Math.floor(sec / 3600) + " 小时前活跃";
    return Math.floor(sec / 86400) + " 天前活跃";
  }

  function renderMobileRemote() {
    const st = mobileRemoteState;
    if (!st) return;
    const sw = $("mobile-remote-switch"), pill = $("mobile-remote-pill"), msg = $("mobile-remote-msg");
    const hero = $("mobile-qr-ready"), needRelay = $("mobile-need-relay"), disHint = $("mobile-disabled-hint");
    const en = Boolean(st.enabled);
    const hasChannel = Boolean(st.base_url);
    if (sw) {
      sw.className = "lib-switch" + (en ? " on" : "");
      sw.setAttribute("aria-checked", String(en));
    }
    if (pill) {
      if (!en) { pill.textContent = "已关闭"; pill.className = "gate-pill"; }
      else if (st.online) { pill.textContent = "外网已就绪"; pill.className = "gate-pill ok"; }
      else if (hasChannel) { pill.textContent = "正在连接中转站"; pill.className = "gate-pill"; }
      else { pill.textContent = "待配置中转站"; pill.className = "gate-pill"; }
    }
    if (msg) msg.textContent = st.message || "";
    if (disHint) disHint.hidden = en;
    if (needRelay) needRelay.hidden = !en || hasChannel;
    if (hero) hero.hidden = !en || !hasChannel;

    if (en && hasChannel) {
      const qrBox = $("mobile-qr-box");
      if (qrBox && st.qr_svg) {
        qrBox.replaceChildren();
        const img = document.createElement("img");
        img.alt = "手机扫码免密登录";
        img.src = "data:image/svg+xml;utf8," + encodeURIComponent(st.qr_svg);
        qrBox.append(img);
      }
      if ($("mobile-base-url")) $("mobile-base-url").textContent = st.base_url;
      if ($("mobile-pin-code")) {
        const p = String(st.pin_code || "");
        $("mobile-pin-code").textContent = p.length === 6 ? (p.slice(0, 3) + " " + p.slice(3)) : (p || "------");
      }
    }

    const devBox = $("mobile-devices-list");
    const devs = st.devices || [];
    if (devBox) {
      devBox.replaceChildren();
      for (const d of devs) {
        const row = node("div", undefined, "cap-row");
        const who = node("div", undefined, "cap-who");
        const chNote = d.push_channel === "fcm" ? "（自有直连实时提醒已就绪；熄屏离线走 Google FCM）" : (d.push_channel === "apns" ? "（苹果 APNs 锁屏直推已就绪）" : "");
        const age = d.last_seen_at ? Math.max(0, Date.now() - d.last_seen_at) : Infinity;
        const activity = age < 60000 ? "最近在线" : "已绑定 · 非实时活跃";
        const statusText = activity + (d.last_seen_at ? (" · " + formatRelativeTime(d.last_seen_at)) : "") + (d.push_subscribed ? (" · 手机通知已开启" + chNote) : " · 未开启锁屏通知");
        const label = d.label || "手机设备";
        const details = [d.model, d.platform].filter(Boolean).filter(x => x !== label);
        who.append(node("strong", details.length ? label + " · " + details.join(" / ") : label), node("div", statusText, "cap-muted"));
        const acts = node("div", undefined, "row");
        if (d.push_subscribed && d.push_sub_id) {
          const testBtn = node("button", "测试此设备", "quiet");
          testBtn.type = "button";
          testBtn.onclick = async () => {
            testBtn.disabled = true;
            try {
              const r = await api("/web-push/test", "POST", { subscription_id: d.push_sub_id });
              toast(r.service_accepted ? "推送网关已接收该设备测试通知（请在手机锁屏核实实际展示）" : "该设备推送网关未接收，请检查订阅与网络");
            } catch (e) { showError(e); } finally { testBtn.disabled = false; }
          };
          acts.append(testBtn);
        }
        const del = node("button", "解除绑定", "quiet");
        del.type = "button";
        del.onclick = async () => {
          try {
            mobileRemoteState = await api("/mobile-remote/devices/" + encodeURIComponent(d.id), "DELETE");
            renderMobileRemote();
            await refreshWebPushConfig();
            toast("已解除该手机绑定并收回访问权限");
          } catch (e) { showError(e); }
        };
        acts.append(del);
        row.append(who, acts);
        devBox.append(row);
      }
    }
    syncMobileBadges();
  }

  function syncMobileBadges() {
    const badge = $("web-push-badge"), mobBadge = $("badge-mobile"), tbtn = $("web-push-test-btn");
    const devs = mobileRemoteState?.devices || [];
    const subs = webPushConfig.subscriptions || [];
    const totalBound = Math.max(devs.length, subs.length);
    if (badge) {
      if (devs.length > 0) badge.textContent = "已绑定 " + devs.length + " 台手机/iPad";
      else if (subs.length > 0) badge.textContent = "已开启 " + subs.length + " 个通知订阅";
      else badge.textContent = "暂未绑定手机";
    }
    if (mobBadge) mobBadge.textContent = totalBound ? String(totalBound) : "";
    if (tbtn) tbtn.disabled = (devs.length === 0 && subs.length === 0);
  }

  async function refreshMobileRemote(forceNewPair = false) {
    if (!getMe()?.admin) return;
    mobileRemoteState = forceNewPair ? await api("/mobile-remote/pair", "POST", {}) : await api("/mobile-remote");
    renderMobileRemote();
  }

  if ($("mobile-remote-switch")) {
    $("mobile-remote-switch").onclick = async () => {
      const btn = $("mobile-remote-switch");
      btn.disabled = true;
      try {
        const next = !(mobileRemoteState?.enabled);
        mobileRemoteState = await api("/mobile-remote", "PUT", { enabled: next });
        renderMobileRemote();
        toast(next ? "已开启手机远程访问并生成新配对二维码" : "已关闭手机远程访问");
      } catch (e) { showError(e); } finally { btn.disabled = false; }
    };
  }
  if ($("mobile-qr-refresh")) {
    $("mobile-qr-refresh").onclick = async () => {
      try {
        await refreshMobileRemote(true);
        toast("已刷新二维码与 6 位配对码");
      } catch (e) { showError(e); }
    };
  }
  if ($("mobile-copy-pair-url")) {
    $("mobile-copy-pair-url").onclick = () => {
      if (mobileRemoteState?.pair_url) {
        navigator.clipboard.writeText(mobileRemoteState.pair_url).then(() => toast("已复制一次性免密绑定链接（发给自己的手机点开即可登录）")).catch(() => {});
      }
    };
  }
  if ($("mobile-copy-base-url")) {
    $("mobile-copy-base-url").onclick = () => {
      if (mobileRemoteState?.base_url) {
        navigator.clipboard.writeText(mobileRemoteState.base_url).then(() => toast("已复制手机控制台网址")).catch(() => {});
      }
    };
  }

  function urlBase64ToUint8Array(b64) {
    const pad = "=".repeat((4 - (b64.length % 4)) % 4);
    const raw = atob((b64 + pad).replace(/-/g, "+").replace(/_/g, "/"));
    const out = new Uint8Array(raw.length);
    for (let i = 0; i < raw.length; i++) out[i] = raw.charCodeAt(i);
    return out;
  }

  function renderWebPushConfig() {
    const list = $("web-push-subs-list");
    const subs = webPushConfig.subscriptions || [];
    syncMobileBadges();
    if (!list) return;
    list.replaceChildren();
    const boundSubIDs = new Set((mobileRemoteState?.devices || []).filter(d => d.push_subscribed && d.push_sub_id).map(d => d.push_sub_id));
    for (const s of subs) {
      if (boundSubIDs.has(s.id)) continue;
      const row = node("div", undefined, "cap-row");
      const who = node("div", undefined, "cap-who");
      let host = s.endpoint;
      try { host = new URL(s.endpoint).host; } catch {}
      who.append(node("strong", s.label || s.id), node("div", "推送通道 " + host, "cap-muted"));
      const acts = node("div", undefined, "row");
      const testBtn = node("button", "测试此订阅", "quiet");
      testBtn.type = "button";
      testBtn.onclick = async () => {
        testBtn.disabled = true;
        try {
          const r = await api("/web-push/test", "POST", { subscription_id: s.id });
          toast(r.service_accepted ? "推送网关已接收该订阅测试通知（请在设备锁屏核实实际展示）" : "该订阅推送网关未接收");
        } catch (e) { showError(e); } finally { testBtn.disabled = false; }
      };
      const del = node("button", "移除", "quiet");
      del.type = "button";
      del.onclick = async () => {
        try {
          await api("/web-push/subscriptions/" + encodeURIComponent(s.id), "DELETE");
          toast("已移除该推送设备");
          await refreshWebPushConfig();
        } catch (e) { showError(e); }
      };
      acts.append(testBtn, del);
      row.append(who, acts);
      list.append(row);
    }
  }

  async function refreshWebPushConfig() {
    if (!getMe()?.admin) return;
    webPushConfig = await api("/web-push/config");
    renderWebPushConfig();
  }

  if ($("web-push-subscribe-btn")) {
    $("web-push-subscribe-btn").onclick = async () => {
      try {
        if (!("serviceWorker" in navigator) || !("PushManager" in window)) {
          throw new Error("当前浏览器不支持 Web Push（iOS 请先添加到主屏幕后从桌面图标打开）");
        }
        if (!webPushConfig.public_key) await refreshWebPushConfig();
        const perm = await Notification.requestPermission();
        if (perm !== "granted") throw new Error("通知权限未允许");
        const reg = await navigator.serviceWorker.register("/sw.js");
        await navigator.serviceWorker.ready;
        const sub = await reg.pushManager.subscribe({
          userVisibleOnly: true,
          applicationServerKey: urlBase64ToUint8Array(webPushConfig.public_key)
        });
        const j = sub.toJSON();
        const uaLabel = navigator.platform ? ("设备 · " + navigator.platform) : "浏览器订阅";
        await api("/web-push/subscribe", "POST", { label: uaLabel, endpoint: j.endpoint, keys: j.keys });
        toast("已开启本设备端到端加密锁屏通知");
        await refreshWebPushConfig();
      } catch (e) { showError(e); }
    };
  }

  if ($("web-push-test-btn")) {
    $("web-push-test-btn").onclick = async () => {
      try {
        const r = await api("/web-push/test", "POST", { broadcast: true });
        toast(r.service_accepted ? ("全局广播：推送服务已接收 " + r.push_accepted + "/" + r.push_attempted + " 条（非真机锁屏回执，请在各设备锁屏核实）") : "仅网页提醒或推送网关未接收，请检查手机订阅与网络");
        await refreshWebPushConfig();
      } catch (e) { showError(e); }
    };
  }

  function onStamp(stamp) {
    if (stamp === lastMobileStamp) return;
    const prev = lastMobileStamp;
    lastMobileStamp = stamp;
    if (prev !== null) { refreshMobileRemote().catch(() => {}); refreshWebPushConfig().catch(() => {}); }
  }

  return { refreshMobileRemote, refreshWebPushConfig, onStamp };
}
