import { describe, expect, it } from "vitest";
import {
  describe as describeErr,
  passkeysSupported,
  platformAuthenticatorAvailable,
} from "./webauthn";

describe("webauthn helpers", () => {
  it("reports no support where WebAuthn is absent", () => {
    expect(passkeysSupported()).toBe(false);
  });

  it("reports no platform authenticator where WebAuthn is absent", async () => {
    await expect(platformAuthenticatorAvailable()).resolves.toBe(false);
  });

  it("maps a cancelled ceremony to a retry hint", () => {
    expect(
      describeErr(new DOMException("nope", "NotAllowedError"), "fallback"),
    ).toBe("That was cancelled, or it timed out. Try again.");
  });

  it("maps an already-registered key", () => {
    expect(
      describeErr(new DOMException("nope", "InvalidStateError"), "fallback"),
    ).toBe("That authenticator is already registered on this account.");
  });

  it("prefers a real message and falls back otherwise", () => {
    expect(describeErr(new Error("boom"), "fallback")).toBe("boom");
    expect(describeErr(new Error(""), "fallback")).toBe("fallback");
    expect(describeErr("a string", "fallback")).toBe("fallback");
  });
});
