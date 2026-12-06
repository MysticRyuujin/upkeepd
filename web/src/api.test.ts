import { describe, expect, it, vi } from "vitest";
import { ApiError, api } from "./api";

function stubFetch(res: Response) {
  const fetch = vi.fn().mockResolvedValue(res);
  vi.stubGlobal("fetch", fetch);
  return fetch;
}

function json(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  });
}

describe("ApiError", () => {
  it("flags signed-out sessions for a redirect", () => {
    expect(new ApiError(401, "whatever", "x").needsAuth).toBe(true);
    expect(new ApiError(200, "unauthenticated", "x").needsAuth).toBe(true);
    expect(new ApiError(403, "forbidden", "x").needsAuth).toBe(false);
  });

  it("flags half-authenticated sessions for the second factor", () => {
    expect(
      new ApiError(200, "second_factor_required", "x").needsSecondFactor,
    ).toBe(true);
    expect(new ApiError(200, "other", "x").needsSecondFactor).toBe(false);
  });

  it("exposes the other stable codes callers branch on", () => {
    expect(new ApiError(400, "mail_not_configured", "x").needsMail).toBe(true);
    expect(
      new ApiError(400, "meter_went_backwards", "x").needsResetConfirmation,
    ).toBe(true);
    expect(
      new ApiError(400, "pinned", "set by the environment").isPinnedByEnv,
    ).toBe(true);
  });
});

describe("request", () => {
  it("sends JSON with the session cookie attached", async () => {
    const fetch = stubFetch(json({ user: { id: "1" } }));
    await api.login("a@example.com", "a-long-enough-password");
    expect(fetch).toHaveBeenCalledOnce();
    const [url, init] = fetch.mock.calls[0]! as [string, RequestInit];
    expect(url.endsWith("/auth/login")).toBe(true);
    expect(init.method).toBe("POST");
    expect(init.credentials).toBe("same-origin");
    expect(JSON.parse(init.body as string)).toEqual({
      email: "a@example.com",
      password: "a-long-enough-password",
    });
  });

  it("resolves a 204 as undefined", async () => {
    stubFetch(new Response(null, { status: 204 }));
    await expect(api.logout()).resolves.toBeUndefined();
  });

  it("turns the error envelope into an ApiError", async () => {
    stubFetch(
      json(
        {
          error: {
            code: "weak_password",
            message: "Too short.",
            field: "password",
          },
        },
        400,
      ),
    );
    const err = await api
      .register("a@example.com", "", "short")
      .catch((e: unknown) => e);
    expect(err).toBeInstanceOf(ApiError);
    const apiErr = err as ApiError;
    expect(apiErr.code).toBe("weak_password");
    expect(apiErr.message).toBe("Too short.");
    expect(apiErr.field).toBe("password");
  });

  it("falls back when the failure is not JSON", async () => {
    stubFetch(new Response("<html>down</html>", { status: 502 }));
    const err = (await api
      .login("a@example.com", "x")
      .catch((e: unknown) => e)) as ApiError;
    expect(err.code).toBe("unknown");
    expect(err.message).toContain("502");
  });
});
