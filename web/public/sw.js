// Upkeepd service worker.
//
// Deliberately small. It caches the app shell so the interface opens without a
// network. It does not cache API responses. Showing a stale chore list is
// worse than showing none, because a task that looks done might not be.

const SHELL_CACHE = "upkeepd-shell-v2";
// The server redirects index.html to the directory, and a browser refuses a
// redirected response for a navigation, so the shell is cached as "./".
const SHELL_URL = "./";
const SHELL = [SHELL_URL, "./manifest.webmanifest", "./icon.svg"];

// The app can be mounted under a path, so every check is relative to where
// this worker is served from.
const root = new URL("./", self.location.href).pathname;

// Paths inside the scope that the server answers itself. The API is never
// cached. The pages are not the app: a completion page holds one household's
// task details, and the shell must not stand in for any of them offline.
const SERVER_PREFIXES = ["api/", "d/", "feed/"];
const SERVER_PAGES = [
  "docs",
  "api-docs.html",
  "openapi.json",
  "openapi.yaml",
  "llms.txt",
  "llms-full.txt",
  "api-guide.md",
  "known-issues.md",
  "healthz",
  "readyz",
];

function refreshShell() {
  return fetch(SHELL_URL)
    .then((res) => {
      if (!res.ok || res.redirected) return undefined;
      return caches.open(SHELL_CACHE).then((c) => c.put(SHELL_URL, res));
    })
    .catch(() => undefined);
}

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
  if (event.request.method !== "GET") return;
  const url = new URL(event.request.url);
  if (url.origin !== self.location.origin) return;
  if (!url.pathname.startsWith(root)) return;

  const path = url.pathname.slice(root.length);
  if (SERVER_PREFIXES.some((prefix) => path.startsWith(prefix))) return;
  if (SERVER_PAGES.includes(path)) return;

  // Navigations fall back to the cached shell so the app opens offline. The
  // response to a navigation is never stored: the shell is fetched by its own
  // URL, so the cache can only ever hold the shell.
  if (event.request.mode === "navigate") {
    event.respondWith(
      fetch(event.request).then(
        (res) => {
          if (res.ok) event.waitUntil(refreshShell());
          return res;
        },
        () => caches.match(SHELL_URL),
      ),
    );
    return;
  }

  // Hashed assets are immutable, so a cache hit is always correct.
  if (path.startsWith("assets/")) {
    event.respondWith(
      caches.match(event.request).then(
        (hit) =>
          hit ??
          fetch(event.request).then((res) => {
            if (res.ok) {
              const copy = res.clone();
              event.waitUntil(
                caches.open(SHELL_CACHE).then((c) => c.put(event.request, copy)),
              );
            }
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
