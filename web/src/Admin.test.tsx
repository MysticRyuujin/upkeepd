import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { Admin } from "./Admin";
import {
  api,
  type AccountSummary,
  type AdminOverview,
  type User,
} from "./api";

const overview: AdminOverview = {
  stats: { users: 1, admins: 1, mail_configured: true, sso_configured: true },
  version: "test",
  mail: {
    configured: true,
    from: "upkeepd@example.com",
    from_env: false,
    settings: {
      host: "smtp.example.com",
      port: 587,
      username: "upkeepd",
      from: "upkeepd@example.com",
      from_name: "Upkeepd",
      tls: "starttls",
      insecure_skip_verify: false,
      has_password: true,
    },
  },
  sso: {
    configured: true,
    label: "Sign in with SSO",
    redirect_uri: "https://upkeepd.test/api/v1/auth/sso/callback",
    from_env: false,
    settings: {
      issuer: "https://accounts.example.com",
      client_id: "abc",
      label: "Sign in with SSO",
      allow_signup: false,
      has_secret: true,
    },
  },
  access: {
    registration: "invite",
    household_creation: "anyone",
    registration_from_env: false,
    household_creation_from_env: false,
  },
  attachments: { max_bytes: 1, quota_bytes: 1 },
};

describe("saved secrets in the admin settings", () => {
  beforeEach(() => {
    vi.restoreAllMocks();
    vi.spyOn(api, "adminOverview").mockResolvedValue(overview);
    vi.spyOn(api, "adminAccounts").mockResolvedValue([]);
    vi.spyOn(api, "adminHouseholds").mockResolvedValue([]);
    vi.spyOn(api, "adminAudit").mockResolvedValue([] as never);
  });

  const user = { id: "u1", email: "admin@example.com" } as User;

  // Email comes before single sign-on on the page.
  const openEditor = async (panel: 0 | 1) => {
    const edit = (await screen.findAllByRole("button", { name: "Edit" }))[panel];
    if (!edit) throw new Error("no Edit button");
    await userEvent.click(edit);
  };

  it("asks for the relay password again when the relay changes", async () => {
    render(<Admin currentUser={user} />);
    await openEditor(0);

    const password = screen.getByLabelText(/^Password/);
    expect(password).not.toBeRequired();

    const host = screen.getByLabelText("Relay hostname");
    await userEvent.clear(host);
    await userEvent.type(host, "smtp.elsewhere.example");
    expect(password).toBeRequired();

    await userEvent.clear(host);
    await userEvent.type(host, "smtp.example.com");
    expect(password).not.toBeRequired();

    await userEvent.type(screen.getByLabelText(/^Port/), "0");
    expect(password).toBeRequired();
  });

  it("asks for the client secret again when the issuer changes", async () => {
    render(<Admin currentUser={user} />);
    await openEditor(1);

    const secret = screen.getByLabelText(/^Client secret/);
    expect(secret).not.toBeRequired();

    await userEvent.type(screen.getByLabelText(/^Issuer/), ".evil.example");
    expect(secret).toBeRequired();
  });

  it("reloads the accounts after a two-factor reset", async () => {
    const account = {
      id: "u2",
      email: "member@example.com",
      display_name: "Member",
      is_admin: false,
      configured_admin: false,
      disabled: false,
      email_verified: true,
      second_factor: true,
      household_count: 1,
      created_at: "2026-01-01T00:00:00Z",
      last_seen_at: null,
    } as AccountSummary;
    const accounts = vi
      .spyOn(api, "adminAccounts")
      .mockResolvedValueOnce([account])
      .mockResolvedValue([{ ...account, second_factor: false }]);
    vi.spyOn(api, "adminResetSecondFactor").mockResolvedValue({
      was_enrolled: true,
    });

    render(<Admin currentUser={user} />);
    expect(await screen.findByText("2FA on")).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Reset 2FA" }));
    await userEvent.click(screen.getByRole("button", { name: "Reset" }));

    expect(await screen.findByText("2FA off")).toBeInTheDocument();
    expect(accounts).toHaveBeenCalledTimes(2);
  });
});
