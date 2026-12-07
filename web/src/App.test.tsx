import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { App } from "./App";
import { ApiError, api } from "./api";

describe("the first load of the session", () => {
  beforeEach(() => {
    vi.restoreAllMocks();
    vi.spyOn(api, "authOptions").mockResolvedValue({
      password_reset: false,
      passkeys: false,
      registration: "closed",
      sso: { enabled: false, label: "" },
    });
  });

  it("shows the sign-in page when the server says signed out", async () => {
    vi.spyOn(api, "me").mockRejectedValue(
      new ApiError(401, "unauthenticated", "Sign in first."),
    );
    render(<App />);

    expect(await screen.findByLabelText("Password")).toBeInTheDocument();
    expect(
      screen.queryByRole("button", { name: "Retry" }),
    ).not.toBeInTheDocument();
  });

  it("shows an error, not the sign-in page, when the server fails", async () => {
    vi.spyOn(api, "me").mockRejectedValue(
      new ApiError(500, "internal", "Something went wrong."),
    );
    render(<App />);

    expect(await screen.findByRole("alert")).toHaveTextContent(
      "Something went wrong.",
    );
    expect(screen.queryByLabelText("Password")).not.toBeInTheDocument();
  });

  it("retries after a network failure", async () => {
    const me = vi
      .spyOn(api, "me")
      .mockRejectedValueOnce(new TypeError("Failed to fetch"))
      .mockRejectedValue(new ApiError(401, "unauthenticated", "Sign in."));
    render(<App />);

    expect(await screen.findByRole("alert")).toHaveTextContent(
      "Could not reach the server.",
    );
    await userEvent.click(screen.getByRole("button", { name: "Retry" }));

    expect(await screen.findByLabelText("Password")).toBeInTheDocument();
    expect(me).toHaveBeenCalledTimes(2);
  });
});
