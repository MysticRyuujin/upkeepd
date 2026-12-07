// Upkeepd service worker.
//
// Deliberately small. It caches the app shell so the interface opens without a
// network. It does not cache API responses. Showing a stale chore list is
// worse than showing none, because a task that looks done might not be.

// The app can be mounted under a path, so every check is relative to where
// this worker is served from.
const root = new URL("./", self.location.href).pathname;

// Cache storage is shared by the whole origin, so the name carries the mount.
// A path cannot hold a space, so the suffix of one mount never matches another.
const SHELL_PREFIX = "upkeepd-shell-";
const SHELL_SUFFIX = ` ${root}`;
const SHELL_CACHE = `${SHELL_PREFIX}v3${SHELL_SUFFIX}`;
// The server redirects index.html to the directory, and a browser refuses a
// redirected response for a navigation, so the shell is cached as "./".
const SHELL_URL = "./";
const SHELL = [SHELL_URL, "./manifest.webmanifest", "./icon.svg"];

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
  // index that references asset names which no longer exist. Caches of other
  // mounts, and the unscoped v2 cache they may still use, stay.
  event.waitUntil(
    caches
      .keys()
      .then((keys) =>
        Promise.all(
          keys
            .filter(
              (k) =>
                k !== SHELL_CACHE &&
                k.startsWith(SHELL_PREFIX) &&
                k.endsWith(SHELL_SUFFIX),
            )
            .map((k) => caches.delete(k)),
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
        () => caches.open(SHELL_CACHE).then((c) => c.match(SHELL_URL)),
      ),
    );
    return;
  }

  // Hashed assets are immutable, so a cache hit is always correct.
  if (path.startsWith("assets/")) {
    event.respondWith(
      caches.open(SHELL_CACHE).then((cache) =>
        cache.match(event.request).then(
          (hit) =>
            hit ??
            fetch(event.request).then((res) => {
              if (res.ok) event.waitUntil(cache.put(event.request, res.clone()));
              return res;
            }),
        ),
      ),
    );
  }
});
