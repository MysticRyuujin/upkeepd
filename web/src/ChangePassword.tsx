import { useState, type FormEvent } from "react";
import { ApiError, api } from "./api";
import { Alert, AuthShell, Button, Field, inputClass } from "./ui";

/** The forced password change after a generated one.
 *
 * Shown ahead of every other gate, because the password it replaces was
 * written to a log in full. Deliberately offers no way past: an account still
 * holding that password is a way in for anyone who can read the log.
 */
export function ChangePassword({ onChanged }: { onChanged: () => void }) {
  const [current, setCurrent] = useState("");
  const [next, setNext] = useState("");
  const [confirm, setConfirm] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  async function submit(e: FormEvent) {
    e.preventDefault();
    if (next !== confirm) {
      setError("The two new passwords do not match.");
      return;
    }
    setBusy(true);
    setError("");
    try {
      await api.changePassword(current, next);
      onChanged();
    } catch (err) {
      setError(
        err instanceof ApiError
          ? err.message
          : "Could not change the password.",
      );
      setBusy(false);
    }
  }

  return (
    <AuthShell
      title="Choose a password"
      subtitle="The one you signed in with was written to the server log, so it cannot stay."
    >
      <form onSubmit={submit} className="space-y-4">
        <Alert>{error}</Alert>

        <Field label="Current password">
          <input
            className={inputClass}
            type="password"
            required
            autoFocus
            autoComplete="current-password"
            value={current}
            onChange={(e) => setCurrent(e.target.value)}
          />
        </Field>

        <Field label="New password" hint="At least 12 characters.">
          <input
            className={inputClass}
            type="password"
            required
            minLength={12}
            autoComplete="new-password"
            value={next}
            onChange={(e) => setNext(e.target.value)}
          />
        </Field>

        <Field label="Confirm new password">
          <input
            className={inputClass}
            type="password"
            required
            minLength={12}
            autoComplete="new-password"
            value={confirm}
            onChange={(e) => setConfirm(e.target.value)}
          />
        </Field>

        <Button type="submit" size="lg" className="w-full" disabled={busy}>
          {busy ? "Saving…" : "Change password"}
        </Button>
      </form>
    </AuthShell>
  );
}
