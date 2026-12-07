import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { SignIn } from "./SignIn";
import { heldVerifyToken } from "./verifyToken";
import { api, type User } from "./api";

const signedInUser: User = {
  id: "user-1",
  email: "a@example.com",
  display_name: "A",
  is_admin: false,
  email_verified: true,
  avatar_updated_at: null,
};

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
      authOptions: vi.fn(),
      login: vi.fn(),
      register: vi.fn(),
      forgotPassword: vi.fn(),
      beginPasskeyLogin: vi.fn(),
      finishPasskeyLogin: vi.fn(),
      ssoStartURL: vi.fn(),
    },
  };
});

const mocked = vi.mocked(api);

beforeEach(() => {
  vi.clearAllMocks();
  mocked.authOptions.mockResolvedValue({
    password_reset: true,
    passkeys: false,
    registration: "open",
    sso: { enabled: false, label: "" },
  });
});

describe("SignIn", () => {
  it("signs in and reports the session", async () => {
    const user = userEvent.setup();
    const onSignedIn = vi.fn();
    mocked.login.mockResolvedValue({
      user: signedInUser,
      second_factor_required: false,
    });

    render(<SignIn onSignedIn={onSignedIn} />);
    await user.type(screen.getByLabelText("Email"), "a@example.com");
    await user.type(
      screen.getByLabelText("Password"),
      "a-long-enough-password",
    );
    await user.click(screen.getByRole("button", { name: "Sign in" }));

    expect(mocked.login).toHaveBeenCalledWith(
      "a@example.com",
      "a-long-enough-password",
    );
    expect(onSignedIn).toHaveBeenCalledOnce();
  });

  it("shows a server rejection instead of navigating", async () => {
    const user = userEvent.setup();
    mocked.login.mockRejectedValue(new Error("That did not work."));

    render(<SignIn onSignedIn={() => {}} />);
    await user.type(screen.getByLabelText("Email"), "a@example.com");
    await user.type(screen.getByLabelText("Password"), "wrong");
    await user.click(screen.getByRole("button", { name: "Sign in" }));

    expect(await screen.findByRole("alert")).toHaveTextContent(
      "That did not work.",
    );
  });

  it("switches to registration with the password rules", async () => {
    const user = userEvent.setup();
    render(<SignIn onSignedIn={() => {}} />);

    // findBy: the register link appears only once the instance has said it
    // accepts registrations.
    await user.click(
      await screen.findByRole("button", { name: "Create an account" }),
    );
    expect(screen.getByLabelText("Your name")).toBeInTheDocument();
    expect(screen.getByText("At least 12 characters.")).toBeInTheDocument();

    mocked.register.mockResolvedValue(signedInUser);
    mocked.login.mockResolvedValue({
      user: signedInUser,
      second_factor_required: false,
    });
    await user.type(screen.getByLabelText("Email"), "new@example.com");
    // Non-exact: the registration hint lives inside the same label.
    await user.type(
      screen.getByLabelText("Password", { exact: false }),
      "a-long-enough-password",
    );
    await user.click(screen.getByRole("button", { name: "Create account" }));
    expect(mocked.register).toHaveBeenCalledWith(
      "new@example.com",
      "",
      "a-long-enough-password",
      undefined,
    );
  });

  it("sends a reset link in forgot mode", async () => {
    const user = userEvent.setup();
    mocked.forgotPassword.mockResolvedValue({ message: "Check your inbox." });

    render(<SignIn onSignedIn={() => {}} />);
    // The link appears once the auth options load.
    await user.click(
      await screen.findByRole("button", { name: "Forgot your password?" }),
    );
    await user.type(screen.getByLabelText("Email"), "a@example.com");
    await user.click(screen.getByRole("button", { name: "Send a reset link" }));

    expect(mocked.forgotPassword).toHaveBeenCalledWith("a@example.com");
    expect(await screen.findByText("Check your inbox.")).toBeInTheDocument();
  });
});

describe("SignIn registration policy", () => {
  it("hides the register link when the instance is invite only", async () => {
    mocked.authOptions.mockResolvedValue({
      password_reset: true,
      passkeys: false,
      registration: "invite",
      sso: { enabled: false, label: "" },
    });
    render(<SignIn onSignedIn={vi.fn()} />);

    expect(
      await screen.findByText("Forgot your password?"),
    ).toBeInTheDocument();
    expect(screen.queryByText("Create an account")).not.toBeInTheDocument();
  });

  it("offers it anyway to whoever followed an invitation", async () => {
    mocked.authOptions.mockResolvedValue({
      password_reset: true,
      passkeys: false,
      registration: "invite",
      sso: { enabled: false, label: "" },
    });
    render(<SignIn onSignedIn={vi.fn()} inviteToken="invite-secret" />);

    expect(await screen.findByText("Create an account")).toBeInTheDocument();
  });

  it("sends the invitation along with the registration", async () => {
    const user = userEvent.setup();
    mocked.authOptions.mockResolvedValue({
      password_reset: true,
      passkeys: false,
      registration: "invite",
      sso: { enabled: false, label: "" },
    });
    mocked.register.mockResolvedValue(signedInUser);
    mocked.login.mockResolvedValue({
      user: signedInUser,
      second_factor_required: false,
    });
    render(<SignIn onSignedIn={vi.fn()} inviteToken="invite-secret" />);

    await user.click(await screen.findByText("Create an account"));
    await user.type(screen.getByLabelText("Email"), "invited@example.com");
    await user.type(
      screen.getByLabelText(/^Password/),
      "a-long-enough-password",
    );
    await user.click(screen.getByRole("button", { name: "Create account" }));

    expect(mocked.register).toHaveBeenCalledWith(
      "invited@example.com",
      "",
      "a-long-enough-password",
      "invite-secret",
    );
  });
});

describe("SignIn after a failed SSO round trip", () => {
  it("shows fixed text for the code and takes it out of the address bar", async () => {
    window.history.replaceState(null, "", "/?sso_error=wrong_browser");
    render(<SignIn onSignedIn={vi.fn()} />);

    expect(
      await screen.findByText(/started in a different browser/),
    ).toBeInTheDocument();
    expect(window.location.search).toBe("");
  });

  it("treats a code that names an Object member as unknown", async () => {
    window.history.replaceState(null, "", "/?sso_error=__proto__");
    render(<SignIn onSignedIn={vi.fn()} />);

    expect(
      await screen.findByText("Single sign-on did not complete. Try again."),
    ).toBeInTheDocument();
  });

  it("never shows text that arrived in the address bar", async () => {
    window.history.replaceState(
      null,
      "",
      "/?sso_error=" + encodeURIComponent("Call 555-0100 to unlock"),
    );
    render(<SignIn onSignedIn={vi.fn()} />);

    expect(
      await screen.findByText("Single sign-on did not complete. Try again."),
    ).toBeInTheDocument();
    expect(screen.queryByText(/555-0100/)).not.toBeInTheDocument();
  });
});

describe("SignIn with a confirmation link waiting", () => {
  it("keeps the link when the browser leaves for single sign-on", async () => {
    window.history.replaceState(null, "", "/");
    window.sessionStorage.clear();
    mocked.authOptions.mockResolvedValue({
      password_reset: true,
      passkeys: false,
      registration: "open",
      sso: { enabled: true, label: "Sign in with SSO" },
    });
    mocked.ssoStartURL.mockReturnValue("#sso");
    const user = userEvent.setup();
    render(<SignIn onSignedIn={vi.fn()} verifyToken="verify-tok" />);

    expect(
      await screen.findByText("Sign in to confirm your email address."),
    ).toBeInTheDocument();
    expect(heldVerifyToken()).toBeNull();

    await user.click(screen.getByRole("button", { name: "Sign in with SSO" }));
    expect(heldVerifyToken()).toBe("verify-tok");
  });
});
