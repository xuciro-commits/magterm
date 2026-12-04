"use strict";

self.addEventListener("install", () => {
  self.skipWaiting();
});

self.addEventListener("activate", event => {
  event.waitUntil(self.clients.claim());
});

function scopeURL(rel) {
  try {
    return new URL(rel, self.registration.scope || self.location.href).href;
  } catch {
    return rel;
  }
}

function isMobileScope() {
  try {
    const p = new URL(self.registration.scope || self.location.href).pathname;
    return p === "/m/" || p.startsWith("/m/");
  } catch {
    return false;
  }
}

self.addEventListener("push", event => {
  let data = {};
  try {
    data = event.data ? event.data.json() : {};
  } catch {
    data = { title: "Magterm 提醒", body: event.data ? event.data.text() : "" };
  }
  const actions = data.kind === "human_ask"
    ? [
        { action: "approve", title: data.allow_input ? "打开填入验证码" : "同意继续" },
        { action: "deny", title: "不同意" }
      ]
    : [];
  const icon = isMobileScope() ? scopeURL("icon-192.png") : scopeURL("favicon.svg");
  event.waitUntil(
    self.registration.showNotification(data.title || "Magterm 提醒", {
      body: data.body || "",
      icon,
      badge: icon,
      tag: data.tag || data.job_id || "magterm-push",
      timestamp: data.created_at || Date.now(),
      renotify: true,
      data,
      actions
    })
  );
});

self.addEventListener("notificationclick", event => {
  event.notification.close();
  const data = event.notification.data || {};
  if ((event.action === "approve" || event.action === "deny") && data.job_id && data.subscription_id && data.action_token) {
    if (event.action === "approve" && data.allow_input && !event.reply) {
      event.waitUntil(openOrFocusApp());
      return;
    }
    const replyURL = isMobileScope()
      ? scopeURL("api/push-reply")
      : ("/api/v1/human-asks/" + encodeURIComponent(data.job_id) + "/push-reply");
    event.waitUntil(
      fetch(replyURL, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          job_id: data.job_id,
          subscription_id: data.subscription_id,
          action_token: data.action_token,
          approved: event.action === "approve",
          reply: event.reply || ""
        })
      }).then(r => { if (!r.ok) return openOrFocusApp(); }).catch(() => openOrFocusApp())
    );
    return;
  }
  if (!event.action && data.takeover_url && self.clients.openWindow) {
    event.waitUntil(self.clients.openWindow(data.takeover_url));
    return;
  }
  event.waitUntil(openOrFocusApp());
});

async function openOrFocusApp() {
  const scope = self.registration.scope || "/";
  const all = await self.clients.matchAll({ type: "window", includeUncontrolled: true });
  for (const client of all) {
    if (client.url.startsWith(scope) && "focus" in client) {
      return client.focus();
    }
  }
  for (const client of all) {
    if ("focus" in client) {
      return client.focus();
    }
  }
  if (self.clients.openWindow) {
    return self.clients.openWindow(scope);
  }
}
