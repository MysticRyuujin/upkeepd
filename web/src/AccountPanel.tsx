import { useState } from "react";
import { ApiError, api, type Capabilities, type User } from "./api";
import { Avatar } from "./Avatar";
import { SignOutIcon } from "./icons";
import {
  Alert,
  Button,
  Card,
  Field,
  Notice,
  cx,
  inputClass,
  useConfirm,
} from "./ui";

/** Your own account: name, address, picture.
 *
 * Distinct from the admin screen, which is about other people's accounts.
 * Renaming yourself needs no privilege beyond being signed in.
 */
export function AccountPanel({
  user,
  capabilities,
  onChanged,
  onSignedOut,
}: {
  user: User;
  capabilities: Capabilities;
  onChanged: () => void;
  onSignedOut: () => void;
}) {
  const [editing, setEditing] = useState(false);
  const [displayName, setDisplayName] = useState(user.display_name);
  const [email, setEmail] = useState(user.email);
  const [notice, setNotice] = useState("");
  const [error, setError] = useState("");
  const { confirm, dialog } = useConfirm();
  const [busy, setBusy] = useState(false);

  async function save(e: React.FormEvent) {
    e.preventDefault();
    setBusy(true);
    setError("");
    setNotice("");
    try {
      const body: { display_name?: string; email?: string } = {};
      if (displayName !== user.display_name) body.display_name = displayName;
      if (email !== user.email) body.email = email;
      if (Object.keys(body).length === 0) {
        setEditing(false);
        return;
      }
      await api.updateProfile(body);
      setNotice(
        body.email
          ? "Saved. Confirm your new address from the link we sent."
          : "Saved.",
      );
      setEditing(false);
      onChanged();
    } catch (err) {
      setError(err instanceof ApiError ? err.message : "Could not save.");
    } finally {
      setBusy(false);
    }
  }

  async function pickAvatar(file: File) {
    setError("");
    setBusy(true);
    try {
      await api.setAvatar(file);
      setNotice("Picture updated.");
      onChanged();
    } catch (err) {
      setError(err instanceof ApiError ? err.message : "Could not upload it.");
    } finally {
      setBusy(false);
    }
  }

  return (
    <Card>
      {dialog}
      <div className="flex items-start gap-4">
        {/* The picture and the two things you can do to it sit together, on
            one line. Stacked under the avatar they read as a caption on the
            person rather than as controls. */}
        <div className="shrink-0">
          <Avatar
            userID={user.id}
            name={user.display_name}
            size={56}
            updatedAt={user.avatar_updated_at}
          />
        </div>

        <div className="min-w-0 flex-1">
          <h2 className="text-base font-semibold text-ink">Account</h2>
          {editing ? (
            <form className="mt-3 space-y-3" onSubmit={save}>
              <Field label="Your name">
                <input
                  className={inputClass}
                  required
                  autoFocus
                  value={displayName}
                  onChange={(e) => setDisplayName(e.target.value)}
                />
              </Field>
              <Field
                label="Email"
                hint="Changing this needs a fresh confirmation."
              >
                <input
                  className={inputClass}
                  type="email"
                  required
                  value={email}
                  onChange={(e) => setEmail(e.target.value)}
                />
              </Field>
              <div className="flex gap-2">
                <Button type="submit" disabled={busy}>
                  {busy ? "Saving…" : "Save"}
                </Button>
                <Button
                  type="button"
                  variant="secondary"
                  onClick={() => {
                    setDisplayName(user.display_name);
                    setEmail(user.email);
                    setEditing(false);
                    setError("");
                  }}
                >
                  Cancel
                </Button>
              </div>
            </form>
          ) : (
            <>
              <p className="mt-1 text-sm text-ink-muted">{user.display_name}</p>
              <p className="text-sm text-ink-faint">{user.email}</p>
              <div className="mt-3.5 flex flex-wrap items-center gap-2">
                <Button
                  variant="secondary"
                  size="sm"
                  onClick={() => setEditing(true)}
                >
                  Edit profile
                </Button>
                <label
                  className={cx(
                    "ui-btn inline-flex h-8 cursor-pointer items-center rounded-md px-2.5 text-xs font-medium",
                    "text-ink-muted transition-colors hover:bg-surface-hover hover:text-ink",
                    busy && "pointer-events-none opacity-50",
                  )}
                >
                  Change picture
                  <input
                    type="file"
                    className="sr-only"
                    accept="image/jpeg,image/png,image/webp,image/gif"
                    disabled={busy}
                    onChange={(e) => {
                      const file = e.target.files?.[0];
                      e.target.value = "";
                      if (file) void pickAvatar(file);
                    }}
                  />
                </label>
                {user.avatar_updated_at && (
                  <Button
                    variant="danger"
                    size="sm"
                    onClick={async () => {
                      if (
                        !(await confirm(
                          "Remove your picture?",
                          "Your initials are shown instead. You can upload another at any time.",
                          "Remove",
                        ))
                      ) {
                        return;
                      }
                      setError("");
                      try {
                        await api.deleteAvatar();
                        onChanged();
                      } catch (err) {
                        setError(
                          err instanceof ApiError
                            ? err.message
                            : "Could not remove it.",
                        );
                      }
                    }}
                  >
                    Remove picture
                  </Button>
                )}
                <Button
                  variant="ghost"
                  size="sm"
                  className="ml-auto"
                  onClick={async () => {
                    await api.logout();
                    onSignedOut();
                  }}
                >
                  <SignOutIcon size={15} />
                  Sign out
                </Button>
              </div>
            </>
          )}
        </div>
      </div>

      {(!user.email_verified || user.pending_email) && (
        <div className="mt-4 space-y-2">
          <Notice tone="warn">
            {user.pending_email
              ? `Your address changes to ${user.pending_email} when you follow the link sent there. Until then it stays ${user.email}.`
              : "Your email address has not been confirmed."}
          </Notice>
          {capabilities.mail ? (
            <Button
              variant="secondary"
              size="sm"
              onClick={async () => {
                setError("");
                try {
                  await api.sendVerification();
                  setNotice("Confirmation link sent. Check your inbox.");
                } catch (err) {
                  setError(
                    err instanceof ApiError
                      ? err.message
                      : "Could not send it.",
                  );
                }
              }}
            >
              Send a confirmation link
            </Button>
          ) : (
            <p className="text-sm text-ink-faint">
              This instance cannot send email, so there is no way to confirm it
              yet. An administrator can set that up under Admin.
            </p>
          )}
        </div>
      )}

      {notice && (
        <div className="mt-3">
          <Notice tone="success">{notice}</Notice>
        </div>
      )}
      {error && (
        <div className="mt-3">
          <Alert>{error}</Alert>
        </div>
      )}
    </Card>
  );
}
