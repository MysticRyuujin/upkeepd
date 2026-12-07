import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { ChangePassword } from "./ChangePassword";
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
    api: { changePassword: vi.fn() },
  };
});

const changePassword = vi.mocked(api.changePassword);

async function fill(current: string, next: string, confirm: string) {
  const user = userEvent.setup();
  // Anchored: Field wraps its input in the label, so the hint text lands in
  // the accessible name too.
  await user.type(screen.getByLabelText(/^Current password/), current);
  await user.type(screen.getByLabelText(/^New password/), next);
  await user.type(screen.getByLabelText(/^Confirm new password/), confirm);
  await user.click(screen.getByRole("button", { name: "Change password" }));
}

describe("ChangePassword", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    changePassword.mockResolvedValue(undefined);
  });

  it("sends both passwords and reports back", async () => {
    const onChanged = vi.fn();
    render(<ChangePassword onChanged={onChanged} />);

    await fill(
      "generated-one",
      "a-chosen-long-password",
      "a-chosen-long-password",
    );

    expect(changePassword).toHaveBeenCalledWith(
      "generated-one",
      "a-chosen-long-password",
    );
    expect(onChanged).toHaveBeenCalled();
  });

  it("catches a mistyped confirmation before asking the server", async () => {
    render(<ChangePassword onChanged={vi.fn()} />);

    await fill(
      "generated-one",
      "a-chosen-long-password",
      "a-chosen-long-passwerd",
    );

    expect(changePassword).not.toHaveBeenCalled();
    expect(
      screen.getByText("The two new passwords do not match."),
    ).toBeTruthy();
  });

  it("offers no way past, because the old password is in a log", () => {
    render(<ChangePassword onChanged={vi.fn()} />);

    expect(screen.getAllByRole("button")).toHaveLength(1);
    expect(
      screen.getByRole("button", { name: "Change password" }),
    ).toBeTruthy();
  });
});
