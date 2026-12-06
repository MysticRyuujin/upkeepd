import { useCallback, useEffect, useId, useState } from "react";
import { ApiError, api, type Passkey } from "./api";
import {
  Alert,
  Button,
  Card,
  Field,
  Notice,
  inputClass,
  useConfirm,
} from "./ui";
import { describe, passkeysSupported, register } from "./webauthn";

/** Passkeys and security keys.
 *
 *  One panel for both, because they are the same credential: a phone or a
 *  password manager makes one that signs in on its own, and a hardware key
 *  makes one that stands as a second factor after a password. What separates
 *  them is what the authenticator can do, not a setting here.
 */
export function Passkeys({ available }: { available: boolean }) {
  const [keys, setKeys] = useState<Passkey[] | null>(null);
  const [name, setName] = useState("");
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");
  const [busy, setBusy] = useState(false);
  const { confirm, dialog } = useConfirm();
  const hintID = useId();

  const supported = passkeysSupported();

  const load = useCallback(async () => {
    try {
      setKeys(await api.passkeys());
    } catch (err) {
      setError(err instanceof ApiError ? err.message : "Could not load them.");
    }
  }, []);

  useEffect(() => {
    if (available) void load();
  }, [available, load]);

  async function add(e: React.FormEvent) {
    e.preventDefault();
    setBusy(true);
    setError("");
    setNotice("");
    try {
      const created = await api.finishPasskeyRegistration(
        name.trim(),
        await register(await api.beginPasskeyRegistration()),
      );
      setName("");
      setNotice(`${created.name} is ready to use.`);
      await load();
    } catch (err) {
      setError(
        err instanceof ApiError
          ? err.message
          : describe(err, "Could not register it."),
      );
    } finally {
      setBusy(false);
    }
  }

  return (
    <Card>
      <h2 className="text-base font-semibold text-ink">
        Passkeys and security keys
      </h2>
      <p className="mt-1 text-sm text-ink-muted">
        A passkey signs you in with a fingerprint, a face, or a device PIN, and
        no password at all. A security key such as a YubiKey does the same, or
        stands in for a two-factor code after your password.
      </p>

      {!available ? (
        <div className="mt-3">
          <Notice>
            Passkeys need this instance to be served over https. Browsers refuse
            them on a plain http address that is not localhost.
          </Notice>
        </div>
      ) : !supported ? (
        <div className="mt-3">
          <Notice>This browser does not support passkeys.</Notice>
        </div>
      ) : (
        <>
          {error && (
            <div className="mt-3">
              <Alert>{error}</Alert>
            </div>
          )}
          {notice && (
            <div className="mt-3">
              <Notice tone="success">{notice}</Notice>
            </div>
          )}

          {keys && keys.length > 0 && (
            <ul className="mt-4 space-y-3 border-t border-line-soft pt-4">
              {keys.map((key) => (
                <li
                  key={key.id}
                  className="flex flex-wrap items-center gap-3 text-sm"
                >
                  <span className="mr-auto min-w-0">
                    <span className="font-medium">{key.name}</span>
                    <span className="block text-xs text-ink-faint">
                      {key.synced
                        ? "Synced, so it survives losing the device"
                        : "Stored on the device itself"}
                      {key.discoverable && " · signs in without a password"}
                      {key.last_used_at
                        ? ` · last used ${new Date(key.last_used_at).toLocaleDateString()}`
                        : " · never used"}
                    </span>
                  </span>

                  <Button
                    variant="secondary"
                    size="sm"
                    onClick={async () => {
                      const next = window.prompt("Rename this key", key.name);
                      if (!next || next === key.name) return;
                      setError("");
                      try {
                        await api.renamePasskey(key.id, next);
                        await load();
                      } catch (err) {
                        setError(
                          err instanceof ApiError
                            ? err.message
                            : "Could not rename it.",
                        );
                      }
                    }}
                  >
                    Rename
                  </Button>

                  <Button
                    variant="danger"
                    size="sm"
                    onClick={async () => {
                      if (
                        !(await confirm(
                          "Remove this key?",
                          `${key.name} will no longer sign you in. If it is the only one you have, make sure you can still get in another way.`,
                          "Remove",
                        ))
                      ) {
                        return;
                      }
                      setError("");
                      setNotice("");
                      try {
                        await api.deletePasskey(key.id);
                        setNotice(`${key.name} was removed.`);
                        await load();
                      } catch (err) {
                        setError(
                          err instanceof ApiError
                            ? err.message
                            : "Could not remove it.",
                        );
                      }
                    }}
                  >
                    Remove
                  </Button>
                </li>
              ))}
            </ul>
          )}

          <form className="mt-4 border-t border-line-soft pt-4" onSubmit={add}>
            {/* The hint sits outside this row on purpose. Inside the Field it
                hangs below the input, and items-end then aligns the button to
                the bottom of the hint instead of the bottom of the box. */}
            <div className="flex flex-wrap items-end gap-2">
              <div className="min-w-48 flex-1">
                <Field label="Name">
                  <input
                    className={inputClass}
                    placeholder="Phone, YubiKey, laptop"
                    maxLength={60}
                    aria-describedby={hintID}
                    value={name}
                    onChange={(e) => setName(e.target.value)}
                  />
                </Field>
              </div>
              <Button type="submit" disabled={busy}>
                {busy ? "Waiting…" : "Add a key"}
              </Button>
            </div>
            <p id={hintID} className="mt-1.5 text-xs text-ink-faint">
              Name it for the device it lives on, so you can tell your keys
              apart later.
            </p>
          </form>
        </>
      )}

      {dialog}
    </Card>
  );
}
