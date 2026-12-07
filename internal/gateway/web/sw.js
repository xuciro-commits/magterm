"use strict";

// Only public shell & visual assets in the exact allowlist may enter CacheStorage.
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
const scopeRootHref = scopeURL("./");
const mobileCachePrefix = "magterm-mobile-shell-v5:" + scopeRootHref + ":";
const legacyScopePrefixV4 = "magterm-mobile-shell-v4:" + scopeRootHref + ":";
const legacyScopePrefixV3 = "magterm-mobile-shell-v3:" + scopeRootHref + ":";
const mobileCacheName = mobileCachePrefix + mobileRevision;
const shellURLs = new Set(MOBILE_PRECACHE_REL.map(scopeURL));
const visualURLs = new Set(MOBILE_VISUAL_REL.map(scopeURL));

async function runBounded(items, concurrency, fn) {
  const queue = items.slice();
  let failed = null;
  const workers = Array.from({ length: Math.min(concurrency, queue.length) }, async () => {
    while (queue.length > 0 && !failed) {
      const item = queue.shift();
      if (item === undefined) break;
      try {
        await fn(item);
      } catch (err) {
        failed = err || new Error("bounded task failed");
        break;
      }
    }
  });
  await Promise.all(workers);
  if (failed) throw failed;
}

// Revalidate via If-None-Match (304) instead of forcing full WAN byte reload,
// while strictly verifying X-Magterm-Shell-Revision consistency.
async function fetchShellAsset(url) {
  const response = await fetch(url, { cache: "no-cache", credentials: "omit", redirect: "error" });
  if (!response.ok || response.headers.get("X-Magterm-Shell-Revision") !== mobileRevision) {
    throw new Error("mobile shell revision unavailable");
  }
  return response;
}

// Visual assets (portraits & icons) are standalone static images (max-age=86400),
// decoupled from JS shell revision headers so upgrades never cause 503 broken images.
async function fetchVisualAsset(url) {
  const response = await fetch(url, { cache: "default", credentials: "omit", redirect: "error" });
  if (!response.ok) {
    throw new Error("mobile visual asset unavailable");
  }
  const ct = (response.headers.get("Content-Type") || "").toLowerCase();
  if (ct.startsWith("text/html") || ct.startsWith("application/json")) {
    throw new Error("unexpected visual content-type");
  }
  return response;
}

async function reuseCachedVisual(url) {
  const keys = await caches.keys();
  for (const k of keys) {
    if (
      k !== mobileCacheName &&
      (k.startsWith(mobileCachePrefix) || k.startsWith(legacyScopePrefixV4) || k.startsWith(legacyScopePrefixV3))
    ) {
      const oldCache = await caches.open(k);
      const hit = await oldCache.match(url);
      if (hit) return hit;
    }
  }
  return null;
}

async function precacheVisualsBounded(cache) {
  const urls = MOBILE_VISUAL_REL.map(scopeURL);
  await runBounded(urls, 2, async url => {
    try {
      const reused = await reuseCachedVisual(url);
      if (reused) {
        await cache.put(url, reused);
        return;
      }
      await cache.put(url, await fetchVisualAsset(url));
    } catch {
      // Non-fatal: runtime fetch caches visual assets on first use.
    }
  });
}

function resolveCacheTarget(request) {
  const url = new URL(request.url);
  if (url.hash) return null;

  // Installed Chrome/iOS PWAs launch with start_url "./?b=mboot_<ticket>".
  // GET /m/{$} always serves identical static mobile.html bytes while client JS
  // reads location.search, so serve cached shell HTML immediately on navigate.
  if (request.mode === "navigate" && url.search) {
    const rootURL = new URL(scopeRootHref);
    if (url.origin === rootURL.origin && url.pathname === rootURL.pathname) {
      const keys = [...url.searchParams.keys()];
      const bVal = url.searchParams.get("b") || "";
      if (keys.length === 1 && /^mboot_[a-zA-Z0-9_-]+$/.test(bVal)) {
        return { cacheURL: scopeRootHref, isShell: true, isVisual: false };
      }
    }
    return null;
  }

  if (url.search) return null;
  if (shellURLs.has(url.href)) return { cacheURL: url.href, isShell: true, isVisual: false };
  if (visualURLs.has(url.href)) return { cacheURL: url.href, isShell: false, isVisual: true };
  return null;
}

self.addEventListener("install", event => {
  if (!isMobileScope() || !mobileRevision) return;
  event.waitUntil((async () => {
    const cache = await caches.open(mobileCacheName);
    try {
      // Bound shell precache concurrency to 2 to match mcp_ingress warm reverse slots.
      await runBounded(MOBILE_PRECACHE_REL, 2, async rel => {
        const url = scopeURL(rel);
        await cache.put(url, await fetchShellAsset(url));
      });
    } catch (error) {
      await caches.delete(mobileCacheName);
      throw error;
    }
    await precacheVisualsBounded(cache);
    if (typeof self.skipWaiting === "function") {
      await self.skipWaiting();
    }
  })());
});

self.addEventListener("activate", event => {
  if (!isMobileScope() || !mobileRevision) return;
  event.waitUntil((async () => {
    const keys = await caches.keys();
    await Promise.all(keys.filter(k =>
      k === "magterm-mobile-shell-v2" ||
      k.startsWith(legacyScopePrefixV3) ||
      k.startsWith(legacyScopePrefixV4) ||
      (k.startsWith(mobileCachePrefix) && k !== mobileCacheName)
    ).map(k => caches.delete(k)));
    await self.clients.claim();
    if (typeof self.clients.matchAll === "function") {
      const clients = await self.clients.matchAll({ type: "window" });
      for (const client of clients) {
        try {
          client.postMessage?.({ type: "MAGTERM_SHELL_ACTIVATED", rev: mobileRevision });
        } catch {}
      }
    }
  })());
});

self.addEventListener("fetch", event => {
  if (!isMobileScope() || !mobileRevision || event.request.method !== "GET") return;
  const target = resolveCacheTarget(event.request);
  if (!target) return;

  event.respondWith((async () => {
    const cache = await caches.open(mobileCacheName);
    const hit = await cache.match(target.cacheURL);
    if (hit) return hit;
    try {
      const fresh = target.isVisual
        ? await fetchVisualAsset(target.cacheURL)
        : await fetchShellAsset(target.cacheURL);
      await cache.put(target.cacheURL, fresh.clone());
      return fresh;
    } catch {
      try {
        return await fetch(event.request);
      } catch {
        return new Response("界面资源暂不可用，请重新连接", { status: 503 });
      }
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
