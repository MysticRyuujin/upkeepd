// Upkeepd service worker.
//
// Deliberately small. It caches the app shell so the interface opens without a
// network. It does not cache API responses. Showing a stale chore list is
// worse than showing none, because a task that looks done might not be.

const SHELL_CACHE = "upkeepd-shell-v1";
const SHELL = ["./", "./index.html", "./manifest.webmanifest", "./icon.svg"];

self.addEventListener("install", (event) => {
  event.waitUntil(
    caches.open(SHELL_CACHE).then((cache) => cache.addAll(SHELL)),
  );
  self.skipWaiting();
});

self.addEventListener("activate", (event) => {
  // Drop caches from older versions, or an upgrade leaves clients holding an
  // index that references asset names which no longer exist.
  event.waitUntil(
    caches
      .keys()
      .then((keys) =>
        Promise.all(
          keys.filter((k) => k !== SHELL_CACHE).map((k) => caches.delete(k)),
        ),
      )
      .then(() => self.clients.claim()),
  );
});

self.addEventListener("fetch", (event) => {
  const url = new URL(event.request.url);

  // Never serve the API from cache, and never cache a signed-in response.
  if (url.pathname.startsWith("/api/")) return;

  // Navigations fall back to the cached shell so the app opens offline.
  if (event.request.mode === "navigate") {
    event.respondWith(
      fetch(event.request).catch(() => caches.match("./index.html")),
    );
    return;
  }

  // Hashed assets are immutable, so a cache hit is always correct.
  if (url.pathname.includes("/assets/")) {
    event.respondWith(
      caches.match(event.request).then(
        (hit) =>
          hit ??
          fetch(event.request).then((res) => {
            const copy = res.clone();
            caches.open(SHELL_CACHE).then((c) => c.put(event.request, copy));
            return res;
          }),
      ),
    );
  }
});

// Push notifications. The payload shape matches internal/notify/webpush.go.
self.addEventListener("push", (event) => {
  if (!event.data) return;
  let payload;
  try {
    payload = event.data.json();
  } catch {
    return;
  }

  event.waitUntil(
    self.registration.showNotification(payload.title ?? "Upkeepd", {
      body: payload.body ?? "",
      // The tag replaces an earlier reminder for the same task rather than
      // stacking a new one every hour.
      tag: payload.tag || undefined,
      data: { url: payload.url },
      requireInteraction: Boolean(payload.urgent),
      icon: "./icon-192.png",
      badge: "./icon-192.png",
    }),
  );
});

self.addEventListener("notificationclick", (event) => {
  event.notification.close();
  const target = event.notification.data?.url;
  if (!target) return;

  // Focus an open tab rather than opening a second one.
  event.waitUntil(
    self.clients.matchAll({ type: "window", includeUncontrolled: true }).then((clients) => {
      for (const client of clients) {
        if (client.url === target && "focus" in client) return client.focus();
      }
      return self.clients.openWindow(target);
    }),
  );
});
