import { useCallback, useEffect, useState } from "react";
import {
  ApiError,
  api,
  type AccountSummary,
  type AdminOverview,
  type SMTPSettings,
  type User,
} from "./api";
import {
  Alert,
  Button,
  Card,
  Code,
  Field,
  List,
  Notice,
  PageHeader,
  Pill,
  SectionTitle,
  Spinner,
  inputClass,
  selectClass,
  useConfirm,
} from "./ui";
import { AdminAudit, AdminHouseholds } from "./AdminHouseholds";

/** Instance administration.
 *
 * Account management only, on purpose. Row-level security applies to an admin
 * exactly as it does to anyone else, so nothing here reads a household's
 * chores: an admin who wants to see one has to be invited into it.
 */
export function Admin({
  currentUser,
  onHouseholdsChanged,
}: {
  currentUser: User;
  /** Called when administration changes who is in a household, so the shell can
   *  re-read the caller's own list: adding yourself to one is how an
   *  administrator gets into a household nobody was left in. */
  onHouseholdsChanged?: () => void;
}) {
  const [overview, setOverview] = useState<AdminOverview | null>(null);
  const [accounts, setAccounts] = useState<AccountSummary[]>([]);
  const [error, setError] = useState("");
  const [accountError, setAccountError] = useState("");
  const [notice, setNotice] = useState("");
  const { confirm, dialog } = useConfirm();

  const load = useCallback(async () => {
    try {
      const [o, a] = await Promise.all([
        api.adminOverview(),
        api.adminAccounts(),
      ]);
      setOverview(o);
      setAccounts(a);
      setError("");
    } catch (err) {
      setError(
        err instanceof ApiError
          ? err.message
          : "Could not load the admin screen.",
      );
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  if (!overview) {
    return (
      <div className="space-y-4">
        <Alert>{error}</Alert>
        {!error && <Spinner />}
      </div>
    );
  }

  const enabledAdmins = accounts.filter(
    (a) => a.is_admin && !a.disabled,
  ).length;

  async function change(
    userID: string,
    body: { is_admin?: boolean; disabled?: boolean },
  ) {
    setAccountError("");
    try {
      await api.adminUpdateAccount(userID, body);
      await load();
    } catch (err) {
      setAccountError(
        err instanceof ApiError ? err.message : "That change was refused.",
      );
    }
  }

  return (
    <div className="space-y-6">
      <PageHeader
        title="Server admin"
        meta={
          <span className="flex flex-wrap items-center gap-x-2.5 gap-y-1">
            <span className="tnum tabular-nums">
              {overview.stats.users}{" "}
              {overview.stats.users === 1 ? "account" : "accounts"}
            </span>
            <span aria-hidden="true" className="text-ink-faint">
              ·
            </span>
            <span className="tnum tabular-nums">
              {overview.stats.admins}{" "}
              {overview.stats.admins === 1 ? "admin" : "admins"}
            </span>
            <Pill tone={overview.mail.configured ? "success" : "neutral"}>
              Email {overview.mail.configured ? "on" : "off"}
            </Pill>
            <Pill tone={overview.sso.configured ? "success" : "neutral"}>
              Single sign-on {overview.sso.configured ? "on" : "off"}
            </Pill>
          </span>
        }
      />

      <Alert>{error}</Alert>
      {notice && <Notice tone="success">{notice}</Notice>}

      <MailPanel
        overview={overview}
        onSaved={setOverview}
        onSent={(to) => {
          setNotice(`Test message sent to ${to}.`);
          setTimeout(() => setNotice(""), 6000);
        }}
        onError={setError}
      />

      <AccessPanel
        overview={overview}
        onSaved={setOverview}
        onError={setError}
      />
      <SSOPanel overview={overview} onSaved={setOverview} onError={setError} />

      <section className="space-y-2.5">
        <SectionTitle count={accounts.length}>Accounts</SectionTitle>
        {/* Here, not at the top of the page: a refusal printed above the mail
            and sign-on panels is off screen, and the button looks dead. */}
        <Alert>{accountError}</Alert>

        <List>
          {accounts.map((account) => {
            const retireBlocked = whyNotRetire(
              account,
              currentUser.id,
              enabledAdmins,
            );
            return (
              <li
                key={account.id}
                className={account.disabled ? "opacity-70" : undefined}
              >
                <div className="px-3 py-3 sm:px-4">
                  <div className="flex flex-wrap items-start gap-3">
                    <div className="min-w-0 flex-1">
                      <p className="text-sm font-medium text-ink">
                        {account.display_name}
                        {account.id === currentUser.id && (
                          <span className="ml-2 text-xs font-normal text-ink-faint">
                            you
                          </span>
                        )}
                      </p>
                      <p className="truncate text-sm text-ink-faint">
                        {account.email}
                      </p>
                      <p className="tnum mt-1 flex flex-wrap items-center gap-x-2 gap-y-1 text-xs tabular-nums text-ink-faint">
                        <span>
                          {account.household_count}{" "}
                          {account.household_count === 1
                            ? "household"
                            : "households"}
                        </span>
                        <span aria-hidden="true">·</span>
                        <span>
                          {account.last_seen_at
                            ? `last seen ${new Date(account.last_seen_at).toLocaleDateString()}`
                            : "never signed in"}
                        </span>
                      </p>

                      {/* Both states are named on every row. Marking only the
                        unconfirmed ones made a silent row ambiguous: confirmed,
                        or not reported? */}
                      <p className="mt-2 flex flex-wrap items-center gap-1.5">
                        <Pill
                          tone={account.email_verified ? "success" : "warn"}
                        >
                          {account.email_verified
                            ? "Email confirmed"
                            : "Email unconfirmed"}
                        </Pill>
                        <Pill
                          tone={account.second_factor ? "success" : "neutral"}
                        >
                          {account.second_factor ? "2FA on" : "2FA off"}
                        </Pill>
                      </p>
                    </div>

                    <div className="flex flex-wrap items-center gap-2">
                      {account.is_admin && <Pill tone="accent">Admin</Pill>}
                      {account.disabled && <Pill tone="danger">Disabled</Pill>}

                      <Button
                        variant="secondary"
                        size="sm"
                        disabled={account.is_admin && retireBlocked !== ""}
                        title={account.is_admin ? retireBlocked : undefined}
                        onClick={() =>
                          change(account.id, { is_admin: !account.is_admin })
                        }
                      >
                        {account.is_admin ? "Remove admin" : "Make admin"}
                      </Button>
                      <Button
                        variant="secondary"
                        size="sm"
                        disabled={!account.disabled && retireBlocked !== ""}
                        title={!account.disabled ? retireBlocked : undefined}
                        onClick={() =>
                          change(account.id, { disabled: !account.disabled })
                        }
                      >
                        {account.disabled ? "Enable" : "Disable"}
                      </Button>
                      <Button
                        variant="secondary"
                        size="sm"
                        disabled={!account.second_factor}
                        title={
                          account.second_factor
                            ? "Clear their authenticator and recovery codes"
                            : "This account has no authenticator app set up"
                        }
                        onClick={async () => {
                          if (
                            !(await confirm(
                              "Reset two-factor authentication?",
                              `${account.email} will be able to sign in with their password alone until they set it up again. Do this when somebody has lost their authenticator and their recovery codes. Their passkeys are left alone.`,
                              "Reset",
                            ))
                          ) {
                            return;
                          }
                          setError("");
                          setNotice("");
                          try {
                            const res = await api.adminResetSecondFactor(
                              account.id,
                            );
                            setNotice(
                              res.was_enrolled
                                ? `Two-factor authentication was reset for ${account.email}.`
                                : `${account.email} did not have two-factor authentication on.`,
                            );
                            await load();
                          } catch (err) {
                            setError(
                              err instanceof ApiError
                                ? err.message
                                : "Could not reset it.",
                            );
                          }
                        }}
                      >
                        Reset 2FA
                      </Button>
                      <Button
                        variant="danger"
                        size="sm"
                        disabled={retireBlocked !== ""}
                        title={retireBlocked}
                        onClick={async () => {
                          if (
                            !(await confirm(
                              "Delete this account?",
                              `${account.email} will be removed permanently. Their households are not deleted.`,
                            ))
                          ) {
                            return;
                          }
                          setAccountError("");
                          try {
                            await api.adminDeleteAccount(account.id);
                            await load();
                          } catch (err) {
                            setAccountError(
                              err instanceof ApiError
                                ? err.message
                                : "Could not delete the account.",
                            );
                          }
                        }}
                      >
                        Delete
                      </Button>
                    </div>
                  </div>
                  {/* A disabled button cannot say why on a touch screen, and a
                    title is easy to miss with a mouse, so the reason is text. */}
                  {retireBlocked && (
                    <p className="mt-2 text-xs text-ink-faint">
                      {retireBlocked}
                    </p>
                  )}
                </div>
              </li>
            );
          })}
        </List>
      </section>

      <AdminHouseholds onChanged={onHouseholdsChanged} />

      <AdminAudit />

      {dialog}
    </div>
  );
}

/** The outbound mail relay, editable here rather than only in a file.
 *
 * The environment still wins where it is set: a value pinned by a file is
 * shown read-only rather than offering an edit that would be refused, because
 * a half-file half-database configuration is the kind nobody can debug.
 */
/** Why this account cannot be demoted, disabled, or deleted, or "" when it
 *  can. Mirrors the server's refusals, which are what actually enforce it. */
function whyNotRetire(
  account: AccountSummary,
  currentUserID: string,
  enabledAdmins: number,
): string {
  if (account.configured_admin) {
    return "Set by UPKEEPD_ADMIN_EMAIL. Change that setting to retire this account.";
  }
  if (account.id === currentUserID) {
    return "You cannot remove admin from, disable, or delete your own account.";
  }
  if (account.is_admin && !account.disabled && enabledAdmins <= 1) {
    return "The instance must keep at least one administrator.";
  }
  return "";
}

function MailPanel({
  overview,
  onSaved,
  onSent,
  onError,
}: {
  overview: AdminOverview;
  onSaved: (next: AdminOverview) => void;
  onSent: (to: string) => void;
  onError: (message: string) => void;
}) {
  const stored = overview.mail.settings;
  const pinned = overview.mail.from_env;

  const [editing, setEditing] = useState(false);
  const [host, setHost] = useState(stored.host);
  const [port, setPort] = useState(stored.port ? String(stored.port) : "");
  const [username, setUsername] = useState(stored.username);
  const [password, setPassword] = useState("");
  const [from, setFrom] = useState(stored.from);
  const [fromName, setFromName] = useState(stored.from_name || "Upkeepd");
  const [tls, setTls] = useState<SMTPSettings["tls"]>(stored.tls || "starttls");
  const [skipVerify, setSkipVerify] = useState(stored.insecure_skip_verify);
  const [to, setTo] = useState("");
  const [busy, setBusy] = useState(false);

  // The server does not send the saved password to a different relay, so the
  // form asks for it again instead of failing on save.
  const effectivePort = port ? Number(port) : tls === "implicit" ? 465 : 587;
  const relayChanged =
    host.trim().toLowerCase() !== stored.host.toLowerCase() ||
    effectivePort !== stored.port ||
    tls !== stored.tls ||
    (skipVerify && !stored.insecure_skip_verify);
  const keepsPassword = stored.has_password && !relayChanged;
  const needsPassword = username.trim() !== "" && !keepsPassword;

  return (
    <section className="space-y-2">
      <SectionTitle>Email</SectionTitle>
      <Card>
        {pinned ? (
          <>
            <Notice>
              Set by the environment on this instance, so it cannot be changed
              here. Edit <code>UPKEEPD_SMTP_*</code> and restart.
            </Notice>
            <p className="mt-3 text-sm text-ink-muted">
              Sending from <strong>{stored.from}</strong> through{" "}
              <strong>
                {stored.host}:{stored.port}
              </strong>
              .
            </p>
          </>
        ) : editing ? (
          <form
            className="space-y-4"
            onSubmit={async (e) => {
              e.preventDefault();
              setBusy(true);
              onError("");
              try {
                const next = await api.adminSaveSMTP({
                  host,
                  port: port ? Number(port) : undefined,
                  username,
                  password,
                  from,
                  from_name: fromName,
                  tls,
                  insecure_skip_verify: skipVerify,
                });
                setPassword("");
                setEditing(false);
                onSaved(next);
              } catch (err) {
                onError(
                  err instanceof ApiError ? err.message : "Could not save.",
                );
              } finally {
                setBusy(false);
              }
            }}
          >
            <div className="grid gap-4 sm:grid-cols-[2fr_1fr]">
              <Field label="Relay hostname">
                <input
                  className={inputClass}
                  required
                  autoFocus
                  placeholder="smtp.example.com"
                  value={host}
                  onChange={(e) => setHost(e.target.value)}
                />
              </Field>
              <Field
                label="Port"
                hint="Blank picks 587, or 465 for implicit TLS."
              >
                <input
                  className={inputClass}
                  type="number"
                  min={1}
                  max={65535}
                  value={port}
                  onChange={(e) => setPort(e.target.value)}
                />
              </Field>
            </div>

            <Field label="Encryption">
              <select
                className={selectClass}
                value={tls}
                onChange={(e) => setTls(e.target.value as SMTPSettings["tls"])}
              >
                <option value="starttls">STARTTLS (usual, port 587)</option>
                <option value="implicit">Implicit TLS (port 465)</option>
                <option value="none">None (private network only)</option>
              </select>
            </Field>

            <div className="grid gap-4 sm:grid-cols-2">
              <Field label="Username" hint="Leave empty for an open relay.">
                <input
                  className={inputClass}
                  autoComplete="off"
                  value={username}
                  onChange={(e) => setUsername(e.target.value)}
                />
              </Field>
              <Field
                label="Password"
                hint={
                  keepsPassword
                    ? "Leave empty to keep the saved one."
                    : stored.has_password && needsPassword
                      ? "The relay changed, so enter its password again."
                      : undefined
                }
              >
                <input
                  className={inputClass}
                  type="password"
                  autoComplete="new-password"
                  required={needsPassword}
                  placeholder={keepsPassword ? "••••••••" : ""}
                  value={password}
                  onChange={(e) => setPassword(e.target.value)}
                />
              </Field>
            </div>

            <div className="grid gap-4 sm:grid-cols-2">
              <Field label="From address">
                <input
                  className={inputClass}
                  type="email"
                  required
                  placeholder="upkeepd@example.com"
                  value={from}
                  onChange={(e) => setFrom(e.target.value)}
                />
              </Field>
              <Field label="From name">
                <input
                  className={inputClass}
                  value={fromName}
                  onChange={(e) => setFromName(e.target.value)}
                />
              </Field>
            </div>

            <label className="flex items-center gap-2 text-sm">
              <input
                type="checkbox"
                checked={skipVerify}
                onChange={(e) => setSkipVerify(e.target.checked)}
              />
              Accept a self-signed certificate
            </label>

            <div className="flex gap-2">
              <Button type="submit" disabled={busy}>
                {busy ? "Saving…" : "Save"}
              </Button>
              <Button
                type="button"
                variant="secondary"
                onClick={() => setEditing(false)}
              >
                Cancel
              </Button>
            </div>
          </form>
        ) : overview.mail.configured ? (
          <>
            <p className="text-sm text-ink-muted">
              Sending from <strong>{stored.from}</strong> through{" "}
              <strong>
                {stored.host}:{stored.port}
              </strong>
              . Invitations, password resets, and address confirmation all work.
            </p>
            <form
              className="mt-3 flex flex-wrap items-end gap-2"
              onSubmit={async (e) => {
                e.preventDefault();
                setBusy(true);
                onError("");
                try {
                  const res = await api.adminTestMail(to || undefined);
                  onSent(res.sent_to);
                  setTo("");
                } catch (err) {
                  onError(
                    err instanceof ApiError
                      ? err.message
                      : "Could not send the test.",
                  );
                } finally {
                  setBusy(false);
                }
              }}
            >
              <div className="min-w-48 flex-1">
                <Field
                  label="Send a test to"
                  hint="Leave empty to send to yourself."
                >
                  <input
                    className={inputClass}
                    type="email"
                    value={to}
                    onChange={(e) => setTo(e.target.value)}
                  />
                </Field>
              </div>
              <Button type="submit" disabled={busy}>
                {busy ? "Sending…" : "Send"}
              </Button>
              <Button
                type="button"
                variant="secondary"
                onClick={() => setEditing(true)}
              >
                Edit
              </Button>
              <Button
                type="button"
                variant="danger"
                onClick={async () => {
                  onError("");
                  try {
                    await api.adminClearSMTP();
                    onSaved(await api.adminOverview());
                  } catch (err) {
                    onError(
                      err instanceof ApiError
                        ? err.message
                        : "Could not remove it.",
                    );
                  }
                }}
              >
                Remove
              </Button>
            </form>
          </>
        ) : (
          <>
            <p className="text-sm text-ink-muted">
              No relay is configured, so invitations, password resets, and
              address confirmation are all unavailable.
            </p>
            <div className="mt-3">
              <Button onClick={() => setEditing(true)}>Set up email</Button>
            </div>
          </>
        )}
      </Card>
    </section>
  );
}

/** Single sign-on, editable here for the same reason. */
function AccessPanel({
  overview,
  onSaved,
  onError,
}: {
  overview: AdminOverview;
  onSaved: (next: AdminOverview) => void;
  onError: (message: string) => void;
}) {
  const stored = overview.access;
  const [registration, setRegistration] = useState(stored.registration);
  const [householdCreation, setHouseholdCreation] = useState(
    stored.household_creation,
  );
  const [busy, setBusy] = useState(false);

  const pinned = (
    <span className="text-xs text-ink-faint">
      Set by the environment, so it cannot be changed here.
    </span>
  );

  return (
    <section className="space-y-2">
      <SectionTitle>Who may join</SectionTitle>
      <Card>
        <form
          className="space-y-4"
          onSubmit={async (e) => {
            e.preventDefault();
            setBusy(true);
            onError("");
            try {
              onSaved(
                await api.adminSaveAccess({
                  registration,
                  household_creation: householdCreation,
                }),
              );
            } catch (err) {
              onError(
                err instanceof ApiError ? err.message : "Could not save.",
              );
            } finally {
              setBusy(false);
            }
          }}
        >
          <Field
            label="Registration"
            hint="Invite only means an account can be made only by following an invitation, and the address must match the one it was sent to."
          >
            {stored.registration_from_env ? (
              <p className="text-sm text-ink">
                {stored.registration} · {pinned}
              </p>
            ) : (
              <select
                className={selectClass}
                value={registration}
                onChange={(e) =>
                  setRegistration(
                    e.target.value as AdminOverview["access"]["registration"],
                  )
                }
              >
                <option value="open">Anyone may register</option>
                <option value="invite">Invitation only</option>
                <option value="closed">Nobody may register</option>
              </select>
            )}
          </Field>

          <Field
            label="New households"
            hint="Who may start a household, once they have an account."
          >
            {stored.household_creation_from_env ? (
              <p className="text-sm text-ink">
                {stored.household_creation} · {pinned}
              </p>
            ) : (
              <select
                className={selectClass}
                value={householdCreation}
                onChange={(e) =>
                  setHouseholdCreation(
                    e.target
                      .value as AdminOverview["access"]["household_creation"],
                  )
                }
              >
                <option value="anyone">Anyone with an account</option>
                <option value="admins">Administrators only</option>
              </select>
            )}
          </Field>

          {stored.registration_from_env &&
          stored.household_creation_from_env ? null : (
            <Button type="submit" disabled={busy}>
              {busy ? "Saving…" : "Save"}
            </Button>
          )}
        </form>
      </Card>
    </section>
  );
}

function SSOPanel({
  overview,
  onSaved,
  onError,
}: {
  overview: AdminOverview;
  onSaved: (next: AdminOverview) => void;
  onError: (message: string) => void;
}) {
  const stored = overview.sso.settings;
  const pinned = overview.sso.from_env;

  const [editing, setEditing] = useState(false);
  const [issuer, setIssuer] = useState(stored.issuer);
  const [clientID, setClientID] = useState(stored.client_id);
  const [clientSecret, setClientSecret] = useState("");
  const [label, setLabel] = useState(stored.label || "Sign in with SSO");
  const [allowSignup, setAllowSignup] = useState(stored.allow_signup);
  const [busy, setBusy] = useState(false);

  // The server does not send the saved secret to a different issuer.
  const keepsSecret =
    stored.has_secret && issuer.trim().replace(/\/$/, "") === stored.issuer;

  return (
    <section className="space-y-2">
      <SectionTitle>Single sign-on</SectionTitle>
      <Card>
        <p className="text-sm text-ink-muted">
          The provider must allow this exact redirect URI:
        </p>
        <Code className="mt-2">{overview.sso.redirect_uri}</Code>

        {pinned ? (
          <div className="mt-3">
            <Notice>
              Set by the environment on this instance, so it cannot be changed
              here. Edit <code>UPKEEPD_OIDC_*</code> and restart.
            </Notice>
          </div>
        ) : editing ? (
          <form
            className="mt-4 space-y-4"
            onSubmit={async (e) => {
              e.preventDefault();
              setBusy(true);
              onError("");
              try {
                const next = await api.adminSaveSSO({
                  issuer,
                  client_id: clientID,
                  client_secret: clientSecret,
                  label,
                  allow_signup: allowSignup,
                });
                setClientSecret("");
                setEditing(false);
                onSaved(next);
              } catch (err) {
                onError(
                  err instanceof ApiError ? err.message : "Could not save.",
                );
              } finally {
                setBusy(false);
              }
            }}
          >
            <Field
              label="Issuer"
              hint="Any provider with a discovery document: Google, Authelia, Authentik, Keycloak."
            >
              <input
                className={inputClass}
                required
                autoFocus
                placeholder="https://accounts.google.com"
                value={issuer}
                onChange={(e) => setIssuer(e.target.value)}
              />
            </Field>

            <div className="grid gap-4 sm:grid-cols-2">
              <Field label="Client ID">
                <input
                  className={inputClass}
                  required
                  autoComplete="off"
                  value={clientID}
                  onChange={(e) => setClientID(e.target.value)}
                />
              </Field>
              <Field
                label="Client secret"
                hint={
                  keepsSecret
                    ? "Leave empty to keep the saved one."
                    : stored.has_secret
                      ? "The issuer changed, so enter its client secret again."
                      : undefined
                }
              >
                <input
                  className={inputClass}
                  type="password"
                  autoComplete="new-password"
                  required={!keepsSecret}
                  placeholder={keepsSecret ? "••••••••" : ""}
                  value={clientSecret}
                  onChange={(e) => setClientSecret(e.target.value)}
                />
              </Field>
            </div>

            <Field label="Button label">
              <input
                className={inputClass}
                value={label}
                onChange={(e) => setLabel(e.target.value)}
              />
            </Field>

            <label className="flex items-start gap-2 text-sm">
              <input
                type="checkbox"
                className="mt-1"
                checked={allowSignup}
                onChange={(e) => setAllowSignup(e.target.checked)}
              />
              <span>
                Let an unrecognised identity create an account
                <span className="block text-xs text-ink-faint">
                  Off means sign-on only signs in accounts that already exist
                  here, which is what a private instance usually wants: your
                  provider may have far more users than this Upkeepd should.
                </span>
              </span>
            </label>

            <div className="flex gap-2">
              <Button type="submit" disabled={busy}>
                {busy ? "Saving…" : "Save"}
              </Button>
              <Button
                type="button"
                variant="secondary"
                onClick={() => setEditing(false)}
              >
                Cancel
              </Button>
            </div>
          </form>
        ) : overview.sso.configured ? (
          <>
            <p className="mt-3 text-sm text-ink-muted">
              The sign-in screen offers <strong>{overview.sso.label}</strong>,
              against <strong>{stored.issuer}</strong>. New accounts{" "}
              {stored.allow_signup ? "may" : "may not"} be created this way.
            </p>
            <div className="mt-3 flex gap-2">
              <Button variant="secondary" onClick={() => setEditing(true)}>
                Edit
              </Button>
              <Button
                variant="danger"
                onClick={async () => {
                  onError("");
                  try {
                    await api.adminClearSSO();
                    onSaved(await api.adminOverview());
                  } catch (err) {
                    onError(
                      err instanceof ApiError
                        ? err.message
                        : "Could not remove it.",
                    );
                  }
                }}
              >
                Remove
              </Button>
            </div>
          </>
        ) : (
          <>
            <p className="mt-3 text-sm text-ink-muted">
              Not configured. One provider per instance.
            </p>
            <div className="mt-3">
              <Button onClick={() => setEditing(true)}>
                Set up single sign-on
              </Button>
            </div>
          </>
        )}
      </Card>
    </section>
  );
}
