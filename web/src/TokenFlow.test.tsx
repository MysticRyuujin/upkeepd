import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { TokenFlow, tokenFromLocation } from "./TokenFlow";
import { api } from "./api";

vi.mock("./api", () => {
  class ApiError extends Error {
    constructor(
      readonly status: number,
      readonly code: string,
      message: string,
      readonly field?: string,
    ) {
      super(message);
      this.name = "ApiError";
    }
  }
  return {
    ApiError,
    messageOf: (err: unknown, fallback: string) =>
      err instanceof ApiError ? err.message : fallback,
    api: {
      resetPassword: vi.fn(),
      verifyEmail: vi.fn(),
      previewInvite: vi.fn(),
      acceptInvite: vi.fn(),
    },
  };
});

const mocked = vi.mocked(api);

beforeEach(() => {
  vi.clearAllMocks();
});

function at(path: string) {
  window.history.replaceState(null, "", path);
}

describe("tokenFromLocation", () => {
  it("reads the kind from the path and the token from the fragment", () => {
    at("/reset#token=abc123");
    expect(tokenFromLocation()).toEqual({ kind: "reset", token: "abc123" });
    at("/invite#token=xyz");
    expect(tokenFromLocation()).toEqual({ kind: "invite", token: "xyz" });
  });

  it("returns null without a known page or a token", () => {
    at("/reset");
    expect(tokenFromLocation()).toBeNull();
    at("/settings#token=abc123");
    expect(tokenFromLocation()).toBeNull();
  });
});

describe("ResetPassword", () => {
  const fields = async (first: string, second: string) => {
    const user = userEvent.setup();
    render(
      <TokenFlow kind="reset" token="tok" signedIn={false} onDone={() => {}} />,
    );
    // Non-exact: the "at least 12 characters" hint lives in the same label.
    await user.type(
      screen.getByLabelText("New password", { exact: false }),
      first,
    );
    await user.type(screen.getByLabelText("Confirm it"), second);
    await user.click(screen.getByRole("button", { name: "Set password" }));
  };

  it("refuses mismatched passwords without calling the server", async () => {
    await fields("a-long-enough-password", "something-else-entirely");
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "Those two passwords are different.",
    );
    expect(mocked.resetPassword).not.toHaveBeenCalled();
  });

  it("confirms once the password is set", async () => {
    mocked.resetPassword.mockResolvedValue(undefined);
    await fields("a-long-enough-password", "a-long-enough-password");
    expect(mocked.resetPassword).toHaveBeenCalledWith(
      "tok",
      "a-long-enough-password",
    );
    expect(
      await screen.findByText("Your password is set.", { exact: false }),
    ).toBeInTheDocument();
  });
});
