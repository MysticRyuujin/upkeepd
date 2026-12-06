import { useEffect, useState } from "react";
import { ApiError, api, type AuthOptions } from "./api";
import {
  Alert,
  AuthShell,
  Button,
  Card,
  Field,
  Notice,
  inputClass,
} from "./ui";
import { holdVerifyToken } from "./verifyToken";
import { authenticate, describe, passkeysSupported } from "./webauthn";

type Mode = "sign-in" | "register" | "forgot";

// The callback sends a code and this page owns the wording, so text from the
// address bar is never shown.
// A Map, because the code comes from the address bar: a plain object would
// answer "__proto__" with its prototype.
const ssoFailed = "Single sign-on did not complete. Try again.";
const ssoErrors = new Map([
  ["failed", ssoFailed],
  ["denied", "The sign-in was cancelled at your identity provider."],
  ["expired", "That sign-in link has expired. Try again."],
  [
    "wrong_browser",
    "That sign-in was started in a different browser. Start it again here.",
  ],
  ["no_account", "That account is not registered on this instance."],
  [
    "email_unverified",
    "Your identity provider did not confirm your email address.",
  ],
  ["disabled", "That account is disabled."],
  [
    "invite_failed",
    "Your account was created, but that invitation could not be used. Ask for a new one.",
  ],
]);

export function SignIn({
  onSignedIn,
  inviteToken,
  verifyToken,
}: {
  onSignedIn: (inviteConsumed?: boolean) => void;
  inviteToken?: string;
  /** An address-confirmation link that is waiting for a session. */
  verifyToken?: string;
}) {
  const [mode, setMode] = useState<Mode>("sign-in");
  const [email, setEmail] = useState("");
  const [displayName, setDisplayName] = useState("");
  const [password, setPassword] = useState("");
  const [error, setError] = useState("");
  const [sent, setSent] = useState("");
  const [busy, setBusy] = useState(false);
  const [options, setOptions] = useState<AuthOptions | null>(null);

  // A failed SSO round trip comes back as a query parameter, because the
  // browser left this page entirely and there is no state left to carry it.
  const [ssoError] = useState(() => {
    const code = new URLSearchParams(window.location.search).get("sso_error");
    return code === null ? null : (ssoErrors.get(code) ?? ssoFailed);
  });

  useEffect(() => {
    const url = new URL(window.location.href);
    if (!url.searchParams.has("sso_error")) return;
    url.searchParams.delete("sso_error");
    window.history.replaceState(null, "", url.pathname + url.search + url.hash);
  }, []);

  useEffect(() => {
    api
      .authOptions()
      .then(setOptions)
      .catch(() =>
        setOptions({
          password_reset: false,
          passkeys: false,
          // Assume the stricter policy when the instance cannot be asked, so a
          // failed request never advertises a form that would be refused.
          registration: "closed",
          sso: { enabled: false, label: "" },
        }),
      );
  }, []);

  // A passkey signs in on its own: the credential says which account it
  // belongs to, so no address is typed first and no password follows.
  async function signInWithPasskey() {
    setBusy(true);
    setError("");
    setSent("");
    try {
      await api.finishPasskeyLogin(
        await authenticate(await api.beginPasskeyLogin()),
      );
      onSignedIn();
    } catch (err) {
      setError(
        err instanceof ApiError
          ? err.message
          : describe(err, "That did not work."),
      );
    } finally {
      setBusy(false);
    }
  }

  async function submit(e: React.FormEvent) {
    e.preventDefault();
    setBusy(true);
    setError("");
    setSent("");
    try {
      if (mode === "forgot") {
        const res = await api.forgotPassword(email);
        setSent(res.message);
        return;
      }
      // Registering with an invitation consumes it, so the caller must stop
      // treating the link as outstanding. Read before the calls, because the
      // mode is what says which of the two paths ran.
      const consumedInvite = mode === "register" && Boolean(inviteToken);
      if (mode === "register") {
        await api.register(email, displayName, password, inviteToken);
      }
      await api.login(email, password);
      onSignedIn(consumedInvite);
    } catch (err) {
      setError(err instanceof ApiError ? err.message : "That did not work.");
    } finally {
      setBusy(false);
    }
  }

  const heading =
    mode === "register"
      ? "Create your account"
      : mode === "forgot"
        ? "Reset your password"
        : "Sign in to Upkeepd";
  const subheading =
    mode === "register"
      ? "One account covers every household you are part of."
      : mode === "forgot"
        ? "We will email you a link that works once."
        : "Everything the house is owed, in one list.";

  return (
    <AuthShell title={heading} subtitle={subheading}>
      <Card className="p-5 shadow-e2 sm:p-6">
        {ssoError && (
          <div className="mb-4">
            <Alert>{ssoError}</Alert>
          </div>
        )}

        {verifyToken && (
          <div className="mb-4">
            <Notice>Sign in to confirm your email address.</Notice>
          </div>
        )}

        {inviteToken && (
          <div className="mb-4">
            <Notice>
              You have an invitation waiting. Sign in or register with the
              address it was sent to.
            </Notice>
          </div>
        )}

        {mode !== "forgot" &&
          (options?.sso.enabled ||
            (options?.passkeys && passkeysSupported())) && (
            <div className="mb-4 space-y-3">
              {options.sso.enabled && (
                <Button
                  size="lg"
                  className="w-full"
                  onClick={() => {
                    if (verifyToken) holdVerifyToken(verifyToken);
                    window.location.href = api.ssoStartURL(inviteToken);
                  }}
                >
                  {options.sso.label}
                </Button>
              )}
              {options.passkeys && passkeysSupported() && (
                <Button
                  variant={options.sso.enabled ? "secondary" : "primary"}
                  size="lg"
                  className="w-full"
                  disabled={busy}
                  onClick={signInWithPasskey}
                >
                  Sign in with a passkey
                </Button>
              )}
              <div className="flex items-center gap-3 text-2xs font-semibold uppercase tracking-[0.09em] text-ink-faint">
                <span className="h-px flex-1 bg-line" />
                or
                <span className="h-px flex-1 bg-line" />
              </div>
            </div>
          )}

        <form onSubmit={submit} className="space-y-4">
          <Alert>{error}</Alert>
          {sent && <Notice tone="success">{sent}</Notice>}

          <Field label="Email">
            <input
              className={inputClass}
              type="email"
              required
              autoFocus
              autoComplete="email"
              value={email}
              onChange={(e) => setEmail(e.target.value)}
            />
          </Field>

          {mode === "register" && (
            <Field label="Your name">
              <input
                className={inputClass}
                value={displayName}
                autoComplete="name"
                placeholder="Optional"
                onChange={(e) => setDisplayName(e.target.value)}
              />
            </Field>
          )}

          {mode !== "forgot" && (
            <Field
              label="Password"
              hint={mode === "register" ? "At least 12 characters." : undefined}
            >
              <input
                className={inputClass}
                type="password"
                required
                minLength={mode === "register" ? 12 : undefined}
                autoComplete={
                  mode === "register" ? "new-password" : "current-password"
                }
                value={password}
                onChange={(e) => setPassword(e.target.value)}
              />
            </Field>
          )}

          <Button type="submit" size="lg" className="w-full" disabled={busy}>
            {busy
              ? "Working…"
              : mode === "register"
                ? "Create account"
                : mode === "forgot"
                  ? "Send a reset link"
                  : "Sign in"}
          </Button>
        </form>

        <div className="mt-5 flex flex-wrap justify-between gap-x-4 gap-y-2 border-t border-line-soft pt-4 text-sm">
          {/* An invitation is itself the permission to register, so the form
              stays reachable on an invite-only instance for whoever followed
              one. Otherwise it is offered only where it would work. */}
          {(options?.registration === "open" || Boolean(inviteToken)) && (
            <button
              type="button"
              className="rounded-sm text-ink-muted underline decoration-line-strong/60 underline-offset-2 transition-colors hover:text-ink hover:decoration-ink"
              onClick={() => {
                setMode(mode === "register" ? "sign-in" : "register");
                setError("");
                setSent("");
              }}
            >
              {mode === "register"
                ? "I already have an account"
                : "Create an account"}
            </button>
          )}

          {/* Only offered when the instance can actually send the email. */}
          {options?.password_reset && mode !== "forgot" && (
            <button
              type="button"
              className="rounded-sm text-ink-muted underline decoration-line-strong/60 underline-offset-2 transition-colors hover:text-ink hover:decoration-ink"
              onClick={() => {
                setMode("forgot");
                setError("");
              }}
            >
              Forgot your password?
            </button>
          )}
          {mode === "forgot" && (
            <button
              type="button"
              className="rounded-sm text-ink-muted underline decoration-line-strong/60 underline-offset-2 transition-colors hover:text-ink hover:decoration-ink"
              onClick={() => {
                setMode("sign-in");
                setError("");
                setSent("");
              }}
            >
              Back to sign in
            </button>
          )}
        </div>
      </Card>
    </AuthShell>
  );
}
