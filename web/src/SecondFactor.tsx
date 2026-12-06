import { useEffect, useState } from "react";
import { ApiError, api } from "./api";
import {
  Alert,
  AuthShell,
  Button,
  Card,
  cx,
  Field,
  Notice,
  inputClass,
} from "./ui";
import { authenticate, describe, passkeysSupported } from "./webauthn";

export function SecondFactor({ onVerified }: { onVerified: () => void }) {
  const [code, setCode] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  // Asked of the server rather than carried over from the login response,
  // which is gone after a reload lands back on this screen.
  const [keyOffered, setKeyOffered] = useState(false);
  const [emailOffered, setEmailOffered] = useState(false);
  const [sent, setSent] = useState("");

  useEffect(() => {
    api
      .secondFactorOptions()
      .then((options) => {
        setKeyOffered(options.passkey && passkeysSupported());
        setEmailOffered(options.email);
      })
      .catch(() => {
        setKeyOffered(false);
        setEmailOffered(false);
      });
  }, []);

  async function submit(e: React.FormEvent) {
    e.preventDefault();
    setBusy(true);
    setError("");
    try {
      await api.verifySecondFactor(code.trim());
      onVerified();
    } catch (err) {
      setError(err instanceof ApiError ? err.message : "Something went wrong.");
    } finally {
      setBusy(false);
    }
  }

  async function emailACode() {
    setBusy(true);
    setError("");
    setSent("");
    try {
      const res = await api.sendSecondFactorEmail();
      setSent(res.message);
    } catch (err) {
      setError(err instanceof ApiError ? err.message : "Could not send it.");
    } finally {
      setBusy(false);
    }
  }

  async function useSecurityKey() {
    setBusy(true);
    setError("");
    try {
      await api.finishSecondFactorPasskey(
        await authenticate(await api.beginSecondFactorPasskey()),
      );
      onVerified();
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

  return (
    <AuthShell
      title="Two-factor code"
      subtitle="One more step before you are in."
    >
      <Card className="p-5 shadow-e2 sm:p-6">
        <form onSubmit={submit} className="space-y-4">
          <Alert>{error}</Alert>
          {sent && <Notice tone="success">{sent}</Notice>}

          {keyOffered && (
            <>
              <Button
                type="button"
                className="w-full"
                disabled={busy}
                onClick={useSecurityKey}
              >
                Use a security key
              </Button>
              <div className="flex items-center gap-3 text-xs uppercase tracking-wide text-ink-faint">
                <span className="h-px flex-1 bg-line" />
                or
                <span className="h-px flex-1 bg-line" />
              </div>
            </>
          )}

          <Field
            label="Code"
            hint={
              emailOffered
                ? "From your app, or a recovery code, or one we email you."
                : "Six digits from your app, or one recovery code."
            }
          >
            <input
              // Important, because the text-sm in inputClass comes later in
              // the stylesheet and would otherwise win.
              className={cx(inputClass, "text-center text-lg! tracking-widest")}
              // One-time-code lets a phone offer the code from the keyboard.
              autoComplete="one-time-code"
              inputMode="text"
              autoFocus
              required
              value={code}
              onChange={(e) => setCode(e.target.value)}
            />
          </Field>

          <Button type="submit" disabled={busy} className="w-full">
            {busy ? "Checking…" : "Verify"}
          </Button>

          {emailOffered && (
            <Button
              type="button"
              variant="secondary"
              className="w-full"
              disabled={busy}
              onClick={emailACode}
            >
              Email me a code instead
            </Button>
          )}

          <Button
            type="button"
            variant="ghost"
            className="w-full"
            onClick={() => api.logout().then(() => window.location.reload())}
          >
            Sign out
          </Button>
        </form>
      </Card>
    </AuthShell>
  );
}
