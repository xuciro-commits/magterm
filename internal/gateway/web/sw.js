"use strict";

const MOBILE_SHELL_CACHE = "magterm-mobile-shell-v2";
const MOBILE_PRECACHE_REL = [
  "./",
  "./mobile.js",
  "./modules/status.css",
  "./modules/memo-panel.css",
  "./modules/issue-panel.css",
  "./modules/collab-state.js",
  "./modules/owner-inbox.js",
  "./modules/issue-panel.js",
  "./modules/issue-mining.js",
  "./modules/dom.js",
  "./icon-192.png",
  "./favicon.svg",
  "./icons/card-gemini-1.jpg",
  "./icons/card-gemini-2.jpg",
  "./icons/card-chatgpt-1.jpg",
  "./icons/card-chatgpt-2.jpg",
  "./icons/card-claude-1.jpg",
  "./icons/gemini-color.svg",
  "./icons/openai.svg",
  "./icons/codex-color.svg",
  "./icons/claude-color.svg",
  "./icons/antigravity-color.svg"
];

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

self.addEventListener("install", event => {
  self.skipWaiting();
  if (isMobileScope()) {
    event.waitUntil(
      caches.open(MOBILE_SHELL_CACHE).then(cache =>
        Promise.allSettled(MOBILE_PRECACHE_REL.map(rel => cache.add(scopeURL(rel))))
      ).catch(() => {})
    );
  }
});

self.addEventListener("activate", event => {
  event.waitUntil((async () => {
    if (isMobileScope()) {
      const keys = await caches.keys().catch(() => []);
      await Promise.all(
        keys
          .filter(k => k.startsWith("magterm-mobile-shell-") && k !== MOBILE_SHELL_CACHE)
          .map(k => caches.delete(k))
      );
    }
    await self.clients.claim();
  })());
});

// Instant Local App-Shell & Portrait Cache for Mobile (/m/ scope only)
self.addEventListener("fetch", event => {
  if (!isMobileScope()) return;
  const req = event.request;
  if (req.method !== "GET") return;
  let url;
  try { url = new URL(req.url); } catch { return; }
  if (url.origin !== self.location.origin) return;

  const p = url.pathname;
  if (!p.startsWith("/m/")) return;
  // Never cache dynamic API, Service Worker script, manifest, or pairing/boot query URLs
  if (
    p.startsWith("/m/api/") ||
    p.endsWith("/sw.js") ||
    p.endsWith("/manifest.webmanifest") ||
    url.searchParams.has("p") ||
    url.searchParams.has("b")
  ) {
    return;
  }

  // Immutable-like visual assets (portraits & icons): Cache-First (0ms read)
  if (p.includes("/m/icons/") || p.endsWith("/icon-192.png") || p.endsWith("/favicon.svg")) {
    event.respondWith((async () => {
      const cache = await caches.open(MOBILE_SHELL_CACHE);
      const hit = await cache.match(req);
      if (hit) return hit;
      const net = await fetch(req);
      if (net && net.ok) cache.put(req, net.clone()).catch(() => {});
      return net;
    })());
    return;
  }

  // App Shell HTML / JS / CSS: Stale-While-Revalidate (instant local shell + background check)
  event.respondWith((async () => {
    const cache = await caches.open(MOBILE_SHELL_CACHE);
    const cached = await cache.match(req);
    const oldEtag = cached?.headers?.get("ETag") || "";

    const revalidatePromise = fetch(req).then(async net => {
      if (net && net.ok) {
        const newEtag = net.headers.get("ETag") || "";
        await cache.put(req, net.clone()).catch(() => {});
        if (cached && oldEtag && newEtag && oldEtag !== newEtag && (p === "/m/" || p.endsWith("/mobile.js"))) {
          const all = await self.clients.matchAll({ type: "window" });
          for (const c of all) c.postMessage({ type: "MAGTERM_SHELL_UPDATED" });
        }
      }
      return net;
    }).catch(() => null);

    if (cached) {
      event.waitUntil(revalidatePromise);
      return cached;
    }
    const fresh = await revalidatePromise;
    return fresh || new Response("网络连接不可用", { status: 503 });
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
