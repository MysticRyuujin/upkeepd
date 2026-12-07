import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { SecondFactor } from "./SecondFactor";
import { ApiError, api } from "./api";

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
      verifySecondFactor: vi.fn(),
      secondFactorOptions: vi.fn(),
      sendSecondFactorEmail: vi.fn(),
      beginSecondFactorPasskey: vi.fn(),
      finishSecondFactorPasskey: vi.fn(),
    },
  };
});

const mocked = vi.mocked(api);

beforeEach(() => {
  vi.clearAllMocks();
  mocked.secondFactorOptions.mockResolvedValue({
    passkey: false,
    email: false,
  });
});

describe("SecondFactor", () => {
  it("trims the code before verifying", async () => {
    const user = userEvent.setup();
    const onVerified = vi.fn();
    mocked.verifySecondFactor.mockResolvedValue(undefined);

    render(<SecondFactor onVerified={onVerified} />);
    await user.type(
      screen.getByRole("textbox", { name: /code/i }),
      "  123456  ",
    );
    await user.click(screen.getByRole("button", { name: "Verify" }));

    expect(mocked.verifySecondFactor).toHaveBeenCalledWith("123456");
    expect(onVerified).toHaveBeenCalledOnce();
  });

  it("shows a wrong code instead of advancing", async () => {
    const user = userEvent.setup();
    const onVerified = vi.fn();
    mocked.verifySecondFactor.mockRejectedValue(
      new ApiError(400, "bad_code", "Wrong code."),
    );

    render(<SecondFactor onVerified={onVerified} />);
    await user.type(screen.getByRole("textbox", { name: /code/i }), "000000");
    await user.click(screen.getByRole("button", { name: "Verify" }));

    expect(await screen.findByRole("alert")).toHaveTextContent("Wrong code.");
    expect(onVerified).not.toHaveBeenCalled();
  });

  it("offers the email fallback only when the server does", async () => {
    const user = userEvent.setup();
    mocked.secondFactorOptions.mockResolvedValue({
      passkey: false,
      email: true,
    });
    mocked.sendSecondFactorEmail.mockResolvedValue({ message: "Sent." });

    render(<SecondFactor onVerified={() => {}} />);
    await user.click(await screen.findByText(/email me a code/i));
    expect(await screen.findByText("Sent.")).toBeInTheDocument();
  });
});
