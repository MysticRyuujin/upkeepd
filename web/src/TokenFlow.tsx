import { useCallback, useEffect, useState } from "react";
import { ApiError, api, type InvitePreview } from "./api";
import {
  Alert,
  AuthShell,
  Button,
  Card,
  Field,
  Notice,
  Spinner,
  inputClass,
} from "./ui";

export type TokenKind = "invite" | "reset" | "verify";

/** tokenFromLocation reads an emailed link.
 *
 * The token lives in the fragment, not the query string: a fragment is never
 * sent to the server, so it stays out of access logs and out of the Referer
 * header of anything the page later loads.
 */
export function tokenFromLocation(): { kind: TokenKind; token: string } | null {
  const path = window.location.pathname.replace(/\/+$/, "");
  const segment = path.slice(path.lastIndexOf("/") + 1);

  const kind: TokenKind | null =
    segment === "invite"
      ? "invite"
      : segment === "reset"
        ? "reset"
        : segment === "verify"
          ? "verify"
          : null;
  if (!kind) return null;

  const token = new URLSearchParams(window.location.hash.replace(/^#/, "")).get(
    "token",
  );
  return token ? { kind, token } : null;
}

/** clearLink removes the token from the address bar once it has been used, so
 * a bookmark or a shared screenshot does not carry a live credential. */
export function clearLink() {
  window.history.replaceState(
    null,
    "",
    new URL(".", window.location.href).pathname,
  );
}

export function TokenFlow({
  kind,
  token,
  signedIn,
  signedInAs,
  onSignedOut,
  onDone,
}: {
  kind: TokenKind;
  token: string;
  signedIn: boolean;
  /** The address of the account that is signed in, for an invitation. */
  signedInAs?: string;
  /** Called after signing out, with the link kept, so the invitation can be
   *  accepted from the sign-in screen by the account it was sent to. */
  onSignedOut?: () => void;
  onDone: (householdID?: string) => void;
}) {
  return (
    <AuthShell
      title={
        kind === "reset"
          ? "Choose a new password"
          : kind === "verify"
            ? "Confirm your address"
            : "You have been invited"
      }
    >
      {kind === "reset" && <ResetPassword token={token} onDone={onDone} />}
      {kind === "verify" && <VerifyEmail token={token} onDone={onDone} />}
      {kind === "invite" && (
        <AcceptInvite
          token={token}
          signedIn={signedIn}
          signedInAs={signedInAs}
          onSignedOut={onSignedOut}
          onDone={onDone}
        />
      )}
    </AuthShell>
  );
}

function ResetPassword({
  token,
  onDone,
}: {
  token: string;
  onDone: () => void;
}) {
  const [password, setPassword] = useState("");
  const [confirm, setConfirm] = useState("");
  const [error, setError] = useState("");
  const [done, setDone] = useState(false);
  const [busy, setBusy] = useState(false);

  if (done) {
    return (
      <Card>
        <Notice tone="success">
          Your password is set. Every other session has been signed out.
        </Notice>
        <Button
          className="mt-4 w-full"
          onClick={() => {
            clearLink();
            onDone();
          }}
        >
          Sign in
        </Button>
      </Card>
    );
  }

  return (
    <Card>
      <form
        className="space-y-4"
        onSubmit={async (e) => {
          e.preventDefault();
          if (password !== confirm) {
            setError("Those two passwords are different.");
            return;
          }
          setBusy(true);
          setError("");
          try {
            await api.resetPassword(token, password);
            setDone(true);
          } catch (err) {
            setError(
              err instanceof ApiError
                ? err.message
                : "Could not reset the password.",
            );
          } finally {
            setBusy(false);
          }
        }}
      >
        <h2 className="text-base font-semibold">Set a new password</h2>
        <Alert>{error}</Alert>

        <Field label="New password" hint="At least 12 characters.">
          <input
            className={inputClass}
            type="password"
            required
            minLength={12}
            autoComplete="new-password"
            autoFocus
            value={password}
            onChange={(e) => setPassword(e.target.value)}
          />
        </Field>
        <Field label="Confirm it">
          <input
            className={inputClass}
            type="password"
            required
            autoComplete="new-password"
            value={confirm}
            onChange={(e) => setConfirm(e.target.value)}
          />
        </Field>

        <Button type="submit" className="w-full" disabled={busy}>
          {busy ? "Saving…" : "Set password"}
        </Button>
      </form>
    </Card>
  );
}

function VerifyEmail({ token, onDone }: { token: string; onDone: () => void }) {
  const [state, setState] = useState<"working" | "done" | "failed">("working");
  const [error, setError] = useState("");

  const run = useCallback(async () => {
    try {
      await api.verifyEmail(token);
      setState("done");
    } catch (err) {
      setError(
        err instanceof ApiError
          ? err.message
          : "Could not confirm that address.",
      );
      setState("failed");
    }
  }, [token]);

  useEffect(() => {
    void run();
  }, [run]);

  return (
    <Card>
      <h2 className="mb-3 text-base font-semibold">Confirming your address</h2>
      {state === "working" && <Spinner label="One moment…" />}
      {state === "done" && (
        <Notice tone="success">Your email address is confirmed.</Notice>
      )}
      {state === "failed" && <Alert>{error}</Alert>}
      {state !== "working" && (
        <Button
          className="mt-4 w-full"
          onClick={() => {
            clearLink();
            onDone();
          }}
        >
          Continue
        </Button>
      )}
    </Card>
  );
}

function AcceptInvite({
  token,
  signedIn,
  signedInAs,
  onSignedOut,
  onDone,
}: {
  token: string;
  signedIn: boolean;
  signedInAs?: string;
  onSignedOut?: () => void;
  onDone: (householdID?: string) => void;
}) {
  const [preview, setPreview] = useState<InvitePreview | null>(null);
  const [error, setError] = useState("");
  const [wrongAccount, setWrongAccount] = useState(false);
  const [busy, setBusy] = useState(false);

  async function signOut() {
    setBusy(true);
    try {
      await api.logout();
    } catch {
      // A session that is already gone is the outcome wanted here.
    }
    setBusy(false);
    onSignedOut?.();
  }

  const load = useCallback(async () => {
    try {
      setPreview(await api.previewInvite(token));
    } catch (err) {
      setError(
        err instanceof ApiError
          ? err.message
          : "That invitation could not be read.",
      );
    }
  }, [token]);

  useEffect(() => {
    void load();
  }, [load]);

  if (error) {
    return (
      <Card>
        <Alert>{error}</Alert>
        <Button
          className="mt-4 w-full"
          variant="secondary"
          onClick={() => {
            clearLink();
            onDone();
          }}
        >
          Continue to Upkeepd
        </Button>
      </Card>
    );
  }

  if (!preview)
    return (
      <Card>
        <Spinner />
      </Card>
    );

  // Checked before the button rather than only from the server's refusal: an
  // error with no way forward left the invited person stuck in the wrong
  // account, with nothing on the page that would sign them out.
  const mismatch =
    wrongAccount ||
    (signedIn &&
      signedInAs !== undefined &&
      signedInAs.toLowerCase() !== preview.email.toLowerCase());

  if (mismatch) {
    return (
      <Card>
        <h2 className="text-base font-semibold">
          Join {preview.household_name}
        </h2>
        <p className="mt-2 text-sm text-ink-muted">
          This invitation is for <strong>{preview.email}</strong>
          {signedInAs ? (
            <>
              , but you are signed in as <strong>{signedInAs}</strong>
            </>
          ) : null}
          . Sign out, then sign in with that address to accept it.
        </p>
        <Button
          className="mt-4 w-full"
          disabled={busy || !onSignedOut}
          onClick={() => void signOut()}
        >
          {busy ? "Signing out…" : "Sign out and continue"}
        </Button>
        <Button
          className="mt-2 w-full"
          variant="secondary"
          disabled={busy}
          onClick={() => {
            clearLink();
            onDone();
          }}
        >
          Stay signed in
        </Button>
      </Card>
    );
  }

  return (
    <Card>
      <h2 className="text-base font-semibold">Join {preview.household_name}</h2>
      <p className="mt-2 text-sm text-ink-muted">
        You were invited as {preview.role}, at {preview.email}.
      </p>

      {!signedIn && (
        <p className="mt-3 text-sm text-ink-faint">
          {preview.account_exists
            ? "Sign in with that address to accept."
            : "Create an account with that address to accept."}
        </p>
      )}

      <Button
        className="mt-4 w-full"
        disabled={busy || !signedIn}
        onClick={async () => {
          setBusy(true);
          setError("");
          try {
            const result = await api.acceptInvite(token);
            clearLink();
            onDone(result.household_id);
          } catch (err) {
            if (
              err instanceof ApiError &&
              err.code === "invite_wrong_recipient"
            ) {
              setWrongAccount(true);
              return;
            }
            setError(
              err instanceof ApiError
                ? err.message
                : "Could not accept the invitation.",
            );
          } finally {
            setBusy(false);
          }
        }}
      >
        {busy
          ? "Joining…"
          : signedIn
            ? "Accept the invitation"
            : "Sign in first"}
      </Button>
    </Card>
  );
}
