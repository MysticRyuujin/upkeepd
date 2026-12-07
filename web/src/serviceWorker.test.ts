/// <reference types="vite/client" />

import { beforeEach, describe, expect, it } from "vitest";
import source from "../public/sw.js?raw";

type Listener = (event: FakeFetchEvent) => void;

interface FakeFetchEvent {
  request: { url: string; method: string; mode: string };
  respondWith: (response: Promise<unknown>) => void;
  waitUntil: (work: Promise<unknown>) => void;
}

interface FakeResponse {
  ok: boolean;
  redirected: boolean;
  body: string;
  clone: () => FakeResponse;
}

const origin = "https://home.example";

function response(body: string, ok = true): FakeResponse {
  const res: FakeResponse = { ok, redirected: false, body, clone: () => res };
  return res;
}

/** Runs the real worker file against a fake global scope mounted at mount. */
function startWorker(mount: string) {
  const listeners = new Map<string, Listener>();
  const stored = new Map<string, FakeResponse>();
  const named = new Map([[`upkeepd-shell-v3 ${mount}`, stored]]);
  const network = new Map<string, FakeResponse>();
  const resolve = (target: unknown) => {
    const raw =
      typeof target === "string" ? target : (target as { url: string }).url;
    return new URL(raw, origin + mount + "sw.js").href;
  };

  const caches = {
    open: (name: string) => {
      const entries = named.get(name) ?? new Map<string, FakeResponse>();
      named.set(name, entries);
      return Promise.resolve({
        addAll: () => Promise.resolve(),
        put: (key: unknown, res: FakeResponse) => {
          entries.set(resolve(key), res);
          return Promise.resolve();
        },
        match: (key: unknown) => Promise.resolve(entries.get(resolve(key))),
      });
    },
    keys: () => Promise.resolve([...named.keys()]),
    delete: (name: string) => Promise.resolve(named.delete(name)),
  };
  const fetch = (target: unknown) => {
    const res = network.get(resolve(target));
    return res ? Promise.resolve(res) : Promise.reject(new Error("offline"));
  };
  const self = {
    location: { href: origin + mount + "sw.js", origin },
    addEventListener: (type: string, fn: Listener) => listeners.set(type, fn),
    clients: { claim: () => Promise.resolve() },
  };
  // eslint-disable-next-line @typescript-eslint/no-implied-eval -- the worker is a classic script with no exports, so the test has to evaluate the file it ships
  const run = new Function("self", "caches", "fetch", source) as (
    ...scope: unknown[]
  ) => void;
  run(self, caches, fetch);

  async function request(path: string, mode = "navigate") {
    let answer: Promise<unknown> | undefined;
    const pending: Promise<unknown>[] = [];
    listeners.get("fetch")?.({
      request: { url: origin + path, method: "GET", mode },
      respondWith: (r) => {
        answer = r;
      },
      waitUntil: (work) => {
        pending.push(work);
      },
    });
    const result = answer ? ((await answer) as FakeResponse | undefined) : null;
    await Promise.all(pending);
    return result;
  }

  async function activate() {
    const pending: Promise<unknown>[] = [];
    listeners.get("activate")?.({
      request: { url: origin + mount, method: "GET", mode: "" },
      respondWith: () => undefined,
      waitUntil: (work) => {
        pending.push(work);
      },
    });
    await Promise.all(pending);
  }

  return { request, activate, stored, named, network };
}

describe.each(["/", "/upkeep/"])("service worker mounted at %s", (mount) => {
  let worker: ReturnType<typeof startWorker>;
  beforeEach(() => {
    worker = startWorker(mount);
    worker.network.set(origin + mount, response("shell"));
  });

  it("leaves the API alone, also where a path names assets", async () => {
    const path = mount + "api/v1/households/h1/assets/a1";
    worker.network.set(origin + path, response("private"));
    expect(await worker.request(path, "cors")).toBeNull();
    expect(worker.stored.size).toBe(0);
  });

  it.each(["d/token", "feed/token", "docs", "api-docs.html"])(
    "leaves the server page %s alone",
    async (page) => {
      worker.network.set(origin + mount + page, response("private"));
      expect(await worker.request(mount + page)).toBeNull();
      expect(worker.stored.size).toBe(0);
    },
  );

  it("stores the shell from its own URL, never from a navigation", async () => {
    worker.network.set(origin + mount + "tasks", response("navigation"));
    const res = await worker.request(mount + "tasks");
    expect(res?.body).toBe("navigation");
    expect([...worker.stored.keys()]).toEqual([origin + mount]);
    expect(worker.stored.get(origin + mount)?.body).toBe("shell");
  });

  it("opens the app from the cached shell when offline", async () => {
    worker.network.set(origin + mount + "tasks", response("navigation"));
    await worker.request(mount + "tasks");
    worker.network.clear();
    expect((await worker.request(mount + "tasks"))?.body).toBe("shell");
    expect(await worker.request(mount + "d/token")).toBeNull();
  });

  it("caches a hashed asset only when the response is good", async () => {
    const good = mount + "assets/app-1.js";
    const missing = mount + "assets/app-0.js";
    worker.network.set(origin + good, response("code"));
    worker.network.set(origin + missing, response("not found", false));

    expect((await worker.request(good, "no-cors"))?.body).toBe("code");
    expect((await worker.request(missing, "no-cors"))?.ok).toBe(false);
    expect([...worker.stored.keys()]).toEqual([origin + good]);

    worker.network.clear();
    expect((await worker.request(good, "no-cors"))?.body).toBe("code");
  });

  it("deletes only this mount's old caches on activate", async () => {
    const parent = mount === "/" ? [] : ["upkeepd-shell-v2 /"];
    const kept = [
      `upkeepd-shell-v3 ${mount}`,
      `upkeepd-shell-v2 ${mount}-test/`,
      ...parent,
      "other-app",
      "upkeepd-shell-v2",
    ];
    for (const name of [...kept, `upkeepd-shell-v2 ${mount}`]) {
      worker.named.set(name, new Map());
    }
    await worker.activate();
    expect([...worker.named.keys()].sort()).toEqual([...kept].sort());
  });
});
