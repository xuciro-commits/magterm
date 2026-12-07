"use strict";

// Only public, immutable-version shell assets may enter CacheStorage.
const MOBILE_PRECACHE_REL = [
  "./", "./mobile.js",
  "./modules/status.css", "./modules/memo-panel.css", "./modules/issue-panel.css",
  "./modules/collab-state.js", "./modules/owner-inbox.js", "./modules/issue-panel.js",
  "./modules/issue-mining.js", "./modules/dom.js"
];
const MOBILE_VISUAL_REL = [
  "./icon-192.png", "./favicon.svg",
  "./icons/card-gemini-1.jpg", "./icons/card-gemini-2.jpg",
  "./icons/card-chatgpt-1.jpg", "./icons/card-chatgpt-2.jpg", "./icons/card-claude-1.jpg",
  "./icons/gemini-color.svg", "./icons/openai.svg", "./icons/codex-color.svg",
  "./icons/claude-color.svg", "./icons/antigravity-color.svg", "./icons/claudecode-color.svg",
  "./icons/cursor.svg", "./icons/geminicli-color.svg", "./icons/opencode.svg",
  "./icons/vscode.svg", "./icons/zed.svg"
];

function scopeURL(rel) {
  return new URL(rel, self.registration.scope || self.location.href).href;
}
function isMobileScope() {
  const p = new URL(scopeURL("./")).pathname;
  return p === "/m/" || /^\/m\/in_[a-zA-Z0-9_-]+\/$/.test(p);
}
const mobileRevision = typeof MOBILE_SHELL_REV === "string" ? MOBILE_SHELL_REV : "";
const mobileCachePrefix = "magterm-mobile-shell-v3:" + scopeURL("./") + ":";
const mobileCacheName = mobileCachePrefix + mobileRevision;
const shellURLs = new Set(MOBILE_PRECACHE_REL.map(scopeURL));
const visualURLs = new Set(MOBILE_VISUAL_REL.map(scopeURL));

async function fetchPublicAsset(url) {
  const response = await fetch(url, {cache:"reload", credentials:"omit", redirect:"error"});
  if (!response.ok || response.headers.get("X-Magterm-Shell-Revision") !== mobileRevision) {
    throw new Error("mobile shell revision unavailable");
  }
  return response;
}

self.addEventListener("install", event => {
  if (!isMobileScope() || !mobileRevision) return;
  // Do not force activation over a previous live page: it owns its old bundle.
  event.waitUntil((async () => {
    const cache = await caches.open(mobileCacheName);
    try {
      await Promise.all(MOBILE_PRECACHE_REL.map(async rel => {
        const url = scopeURL(rel);
        await cache.put(url, await fetchPublicAsset(url));
      }));
    } catch (error) {
      await caches.delete(mobileCacheName);
      throw error;
    }
    // 立绘与图标同样只取一次；失败不阻断安装，首次使用时再按需补缓存
    await Promise.all(MOBILE_VISUAL_REL.map(async rel => {
      const url = scopeURL(rel);
      try { await cache.put(url, await fetchPublicAsset(url)); } catch {}
    }));
  })());
});

self.addEventListener("activate", event => {
  if (!isMobileScope() || !mobileRevision) return;
  event.waitUntil((async () => {
    const keys = await caches.keys();
    await Promise.all(keys.filter(k =>
      k === "magterm-mobile-shell-v2" ||
      (k.startsWith(mobileCachePrefix) && k !== mobileCacheName)
    ).map(k => caches.delete(k)));
    await self.clients.claim();
  })());
});

self.addEventListener("fetch", event => {
  if (!isMobileScope() || !mobileRevision || event.request.method !== "GET") return;
  const url = new URL(event.request.url);
  // Exact scope-relative allowlist, including relay prefixes. Every API,
  // manifest, pair/boot URL, or unknown resource stays network-only.
  if (url.search || url.hash || (!shellURLs.has(url.href) && !visualURLs.has(url.href))) return;
  event.respondWith((async () => {
    const cache = await caches.open(mobileCacheName);
    const hit = await cache.match(url.href);
    if (hit) return hit;
    try {
      const fresh = await fetchPublicAsset(url.href);
      await cache.put(url.href, fresh.clone());
      return fresh;
    } catch {
      return new Response("界面资源暂不可用，请重新连接", {status:503});
    }
  })());
});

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
