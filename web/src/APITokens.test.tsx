import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, expect, it, vi } from "vitest";
import { APITokens } from "./APITokens";
import { api } from "./api";

vi.mock("./api", () => {
  class ApiError extends Error {}
  return {
    ApiError,
    messageOf: (err: unknown, fallback: string) =>
      err instanceof ApiError ? err.message : fallback,
    api: { tokens: vi.fn(), createToken: vi.fn(), revokeToken: vi.fn() },
  };
});

const mocked = vi.mocked(api);
const token = {
  id: "token-id",
  name: "Automation",
  prefix: "visible",
  scopes: [],
  created_at: "2026-09-05T12:00:00Z",
};

beforeEach(() => {
  vi.resetAllMocks();
  mocked.tokens.mockResolvedValue([]);
});

it("shows a new secret once and waits for acknowledgement before another creation", async () => {
  const user = userEvent.setup();
  mocked.createToken.mockResolvedValue({ ...token, token: "upk_secret" });
  render(<APITokens />);
  await user.type(screen.getByLabelText("Token name"), "Automation");
  await user.selectOptions(screen.getByLabelText("Token expiry"), "365");
  await user.click(screen.getByRole("button", { name: "Create token" }));
  expect(mocked.createToken).toHaveBeenCalledWith("Automation", 365, [
    "read",
    "write",
  ]);
  expect(await screen.findByLabelText("New API token")).toHaveValue(
    "upk_secret",
  );
  expect(screen.getByRole("button", { name: "Create token" })).toBeDisabled();
  await user.click(screen.getByRole("button", { name: "I saved the token" }));
  expect(screen.queryByDisplayValue("upk_secret")).not.toBeInTheDocument();
});

it("revokes a selected token after confirmation", async () => {
  const user = userEvent.setup();
  mocked.tokens.mockResolvedValue([token]);
  mocked.revokeToken.mockResolvedValue(undefined);
  render(<APITokens />);
  await screen.findByText("Automation");
  await user.click(screen.getByRole("button", { name: "Revoke" }));
  const dialog = await screen.findByRole("dialog");
  expect(mocked.revokeToken).not.toHaveBeenCalled();
  await user.click(within(dialog).getByRole("button", { name: "Revoke" }));
  expect(mocked.revokeToken).toHaveBeenCalledWith("token-id");
});

it("keeps the secret visible when refreshing the list fails", async () => {
  const user = userEvent.setup();
  mocked.createToken.mockResolvedValue({ ...token, token: "upk_secret" });
  render(<APITokens />);
  await screen.findByText("No API tokens.");
  mocked.tokens.mockRejectedValue(new Error("offline"));
  await user.type(screen.getByLabelText("Token name"), "Automation");
  await user.click(screen.getByRole("button", { name: "Create token" }));
  expect(await screen.findByLabelText("New API token")).toHaveValue(
    "upk_secret",
  );
  expect(screen.getByText("Could not load API tokens.")).toBeInTheDocument();
});

it("creates a read-only token when that access is chosen", async () => {
  const user = userEvent.setup();
  mocked.createToken.mockResolvedValue({ ...token, token: "upk_secret" });
  render(<APITokens />);
  await user.type(screen.getByLabelText("Token name"), "Dashboard");
  await user.selectOptions(screen.getByLabelText("Access"), "read");
  await user.click(screen.getByRole("button", { name: "Create token" }));
  expect(mocked.createToken).toHaveBeenCalledWith("Dashboard", 90, ["read"]);
});

it("adds the admin scope only when it is asked for", async () => {
  const user = userEvent.setup();
  mocked.createToken.mockResolvedValue({ ...token, token: "upk_secret" });
  render(<APITokens />);
  await user.type(screen.getByLabelText("Token name"), "Provisioning");
  await user.click(screen.getByRole("checkbox"));
  await user.click(screen.getByRole("button", { name: "Create token" }));
  expect(mocked.createToken).toHaveBeenCalledWith("Provisioning", 90, [
    "read",
    "write",
    "admin",
  ]);
});

it("describes a token stored before scopes as read and write", async () => {
  mocked.tokens.mockResolvedValue([{ ...token, scopes: [] }]);
  render(<APITokens />);
  expect(await screen.findByText(/read, write/)).toBeInTheDocument();
});
