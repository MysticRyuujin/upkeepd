import { useState } from "react";
import { ApiError, api } from "./api";
import {
  Alert,
  AuthShell,
  Button,
  Card,
  Field,
  Notice,
  inputClass,
} from "./ui";

export function NewHousehold({
  canCancel = false,
  email,
  onCancel,
  onCreated,
  onOpenAdmin,
}: {
  canCancel?: boolean;
  /** Signed-in address. Shown when this screen is the whole app, which is the
   *  one place it is reachable without a nav bar to say who you are. */
  email?: string;
  onCancel?: () => void;
  onCreated: (id: string) => void;
  /** Offered to an instance administrator with no household of their own.
   *  Without it they are stuck here, and the administrator recovering an
   *  orphaned household is exactly the person who has none. */
  onOpenAdmin?: () => void;
}) {
  // The browser knows the user's zone, and a recurrence rule is wall-clock, so
  // starting from it beats making everyone pick from a list of 400.
  const guessedZone = Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC";

  const [name, setName] = useState("");
  const [timezone, setTimezone] = useState(guessedZone);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);

  async function submit(e: React.FormEvent) {
    e.preventDefault();
    setBusy(true);
    setError("");
    try {
      const hh = await api.createHousehold(name, timezone);
      onCreated(hh.id);
    } catch (err) {
      setError(err instanceof ApiError ? err.message : "Something went wrong.");
      setBusy(false);
    }
  }

  return (
    <AuthShell
      title={canCancel ? "Create another household" : "Create a household"}
      subtitle="A household is who you share chores with, not where they are."
    >
      <Card className="p-5 shadow-e2 sm:p-6">
        <form onSubmit={submit} className="space-y-4">
          {/* The single most common misreading, answered before it happens: the
            first thing people try is a household per building.
            The rule is stated as a question about people rather than a
            principle about places, because "is it a different place" is the
            test everyone reaches for and it is the wrong one. */}
          {canCancel && (
            <Notice tone="warn">
              Only add one if a <strong>different set of people</strong> should
              see it. Your home, your cabin and your car all belong in the
              household you already have, as assets, and one agenda covers them
              all.
            </Notice>
          )}
          <Notice>
            {canCancel
              ? "A second household is right for a parent's house you look after with a sibling, a place you co-parent from, or a rental you share with a co-owner: the chores are real, but the people are not the same."
              : "A household is who you share chores with. Your home, your cabin and your car live inside it as assets, so one agenda covers them all."}
          </Notice>

          <Alert>{error}</Alert>

          <Field
            label="Name"
            hint="Whose chores these are: a surname, a household, a team."
          >
            <input
              className={inputClass}
              required
              autoFocus
              placeholder="Home"
              value={name}
              onChange={(e) => setName(e.target.value)}
            />
          </Field>

          <Field
            label="Time zone"
            hint="Schedules are wall-clock, so this decides when they fall."
          >
            <input
              className={inputClass}
              required
              value={timezone}
              onChange={(e) => setTimezone(e.target.value)}
            />
          </Field>

          <div className="flex gap-2">
            <Button type="submit" disabled={busy} className="flex-1">
              {busy ? "Creating…" : "Create household"}
            </Button>
            {canCancel && (
              <Button type="button" variant="secondary" onClick={onCancel}>
                Cancel
              </Button>
            )}
          </div>
        </form>
      </Card>

      {/* Reached with no household, this screen IS the app: no nav, no
          account menu, and creating one is the only control on it. Somebody
          who arrives here after signing in as the wrong account otherwise has
          no way to say who they are or to leave. */}
      {!canCancel && (
        <p className="mt-4 text-center text-xs text-ink-faint">
          {email ? <>Signed in as {email}. </> : null}
          {onOpenAdmin && (
            <>
              <button
                type="button"
                className="underline underline-offset-2 hover:text-ink"
                onClick={onOpenAdmin}
              >
                Server admin
              </button>
              {" · "}
            </>
          )}
          <button
            type="button"
            className="underline underline-offset-2 hover:text-ink"
            onClick={() =>
              void api.logout().then(() => window.location.reload())
            }
          >
            Sign out
          </button>
        </p>
      )}
    </AuthShell>
  );
}
