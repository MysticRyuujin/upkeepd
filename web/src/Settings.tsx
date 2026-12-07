import { useCallback, useEffect, useState } from "react";
import {
  ApiError,
  api,
  type Capabilities,
  type Invite,
  type Membership,
  type Role,
  type TotpEnrolment,
  type TotpStatus,
  type User,
} from "./api";
import { Integrations } from "./Integrations";
import { AccountPanel } from "./AccountPanel";
import { HouseholdPanel } from "./HouseholdPanel";
import { Passkeys } from "./Passkeys";
import { APITokens } from "./APITokens";
import { Transfer } from "./Transfer";
import {
  Alert,
  Button,
  Card,
  Field,
  HouseholdScope,
  PageHeader,
  Notice,
  Pill,
  SectionTitle,
  inputClass,
  selectClass,
  useConfirm,
} from "./ui";
import { AdminIcon, PlusIcon } from "./icons";
import type { Theme } from "./theme";

/** Two questions, split by what they are actually about.
 *
 * Almost all of this screen is your own account and follows you between
 * households: your name, your passkeys, your second factor, your tokens.
 * Exactly one group is about a household, so exactly one group carries a
 * household control, and it says so. Scoping the whole screen implied your
 * password was a property of the house. */
const groups = [
  { id: "you", label: "Your account" },
  { id: "household", label: "Household" },
] as const;

export function Settings({
  user,
  householdID,
  households,
  onHouseholdChange,
  capabilities,
  theme,
  onThemeChange,
  onNewHousehold,
  onOpenAdmin,
  onChanged,
  onSignedOut,
}: {
  user: User;
  householdID: string;
  households: Membership[];
  onHouseholdChange: (next: string) => void;
  capabilities: Capabilities;
  theme: Theme;
  onThemeChange: (theme: Theme) => void;
  onNewHousehold: () => void;
  onOpenAdmin?: () => void;
  onChanged: () => void;
  onSignedOut: () => void;
}) {
  return (
    <div>
      <PageHeader
        title="Settings"
        meta="Your account, and the household you share chores with."
        actions={
          onOpenAdmin && (
            <Button variant="secondary" size="sm" onClick={onOpenAdmin}>
              <AdminIcon size={15} />
              Server admin
            </Button>
          )
        }
      />

      <div className="lg:grid lg:grid-cols-[9rem_minmax(0,1fr)] lg:gap-10">
        {/* An index rather than a scrollbar. Ten panels is enough that
            "where do I change my password" should be answerable without
            reading all of them. */}
        <nav
          aria-label="Settings sections"
          className="mb-6 hidden lg:sticky lg:top-8 lg:mb-0 lg:block lg:self-start"
        >
          <ul className="space-y-0.5">
            {groups.map((group) => (
              <li key={group.id}>
                <a
                  href={`#settings-${group.id}`}
                  className="block rounded-md px-2.5 py-1.5 text-sm text-ink-muted transition-colors hover:bg-surface-hover hover:text-ink"
                >
                  {group.label}
                </a>
              </li>
            ))}
          </ul>
        </nav>

        <div className="space-y-8">
          <SettingsGroup
            id="you"
            title="Your account"
            note="These follow you into every household you are part of."
          >
            <AccountPanel
              user={user}
              capabilities={capabilities}
              onChanged={onChanged}
              onSignedOut={onSignedOut}
            />
            <Appearance theme={theme} onChange={onThemeChange} />
            <Passkeys available={capabilities.passkeys} />
            <TwoFactor mailConfigured={capabilities.mail} />
            <APITokens />
          </SettingsGroup>

          {/* The only part of this screen that belongs to a household, and
              therefore the only part that offers to change which one. */}
          <SettingsGroup
            id="household"
            title="Household"
            note="A household is who you share chores with, not where they are."
            scope={
              <HouseholdScope
                value={householdID}
                households={households}
                onChange={onHouseholdChange}
              />
            }
          >
            <HouseholdPanel
              key={householdID}
              householdID={householdID}
              households={households}
              currentUser={user}
              capabilities={capabilities}
              onChanged={onChanged}
            />
            <Invites
              key={householdID}
              householdID={householdID}
              capabilities={capabilities}
            />
            <Integrations
              key={householdID}
              householdID={householdID}
              privateCalDAV={capabilities.caldav_private}
            />
            <Transfer
              key={householdID}
              householdID={householdID}
              onImported={onChanged}
            />
            <AnotherHousehold
              count={households.length}
              onNewHousehold={onNewHousehold}
            />
          </SettingsGroup>

          <p className="border-t border-line-soft pt-6 text-sm text-ink-faint">
            Upkeepd is free software under the AGPL-3.0-or-later. You can get
            the source, including any changes running on this server, from{" "}
            <a
              className="text-accent underline decoration-accent/35 underline-offset-2 hover:decoration-accent"
              href="https://github.com/MysticRyuujin/upkeepd"
            >
              the project repository
            </a>
            .
          </p>
        </div>
      </div>
    </div>
  );
}

/** Joining a second household is a decision about people, not a variation on
 *  editing the one you have.
 *
 * The test comes before the button, because the wrong test ("is it somewhere
 * else?") is the one everybody reaches for, and by the time the create form
 * explains it you have already decided to go. */
function AnotherHousehold({
  count,
  onNewHousehold,
}: {
  count: number;
  onNewHousehold: () => void;
}) {
  return (
    <div className="rounded-lg border border-dashed border-line px-4 py-4 sm:px-5">
      <div className="flex flex-wrap items-start justify-between gap-x-4 gap-y-3">
        <div className="min-w-0 max-w-prose">
          <h3 className="text-sm font-medium text-ink">Another household</h3>
          <p className="mt-1 text-sm text-ink-muted">
            Add one only if a{" "}
            <strong className="font-medium text-ink">
              different set of people
            </strong>{" "}
            should see it: a parent's house you look after with a sibling, a
            place you co-parent from, a rental you share with a co-owner.
          </p>
          <p className="mt-1.5 text-xs text-ink-faint">
            Somewhere else you look after alone is not one. Your cabin and your
            car belong in the household you already have, as assets, and one
            agenda covers them.
          </p>
        </div>
        <Button variant="secondary" size="sm" onClick={onNewHousehold}>
          <PlusIcon size={15} />
          Add a household
        </Button>
      </div>
      {count > 1 && (
        <p className="tnum mt-3 border-t border-line-soft pt-3 text-xs tabular-nums text-ink-faint">
          You are in {count} households.
        </p>
      )}
    </div>
  );
}

function SettingsGroup({
  id,
  title,
  note,
  scope,
  children,
}: {
  id: string;
  title: string;
  note?: string;
  scope?: React.ReactNode;
  children: React.ReactNode;
}) {
  return (
    <section
      id={`settings-${id}`}
      aria-labelledby={`settings-${id}-title`}
      className="scroll-mt-8 space-y-3"
    >
      <div className="space-y-2">
        <SectionTitle>
          <span id={`settings-${id}-title`}>{title}</span>
        </SectionTitle>
        <div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-2">
          {note && <p className="text-sm text-ink-muted">{note}</p>}
          {scope}
        </div>
      </div>
      {children}
    </section>
  );
}

function Appearance({
  theme,
  onChange,
}: {
  theme: Theme;
  onChange: (t: Theme) => void;
}) {
  return (
    <Card>
      <h2 className="text-base font-semibold text-ink">Appearance</h2>
      <p className="mt-1 text-sm text-ink-muted">
        Following the system means Upkeepd changes with your phone or desktop at
        dusk.
      </p>
      <div className="mt-3">
        <Field label="Theme">
          <select
            className={selectClass}
            value={theme}
            onChange={(e) => onChange(e.target.value as Theme)}
          >
            <option value="system">Follow the system</option>
            <option value="light">Light</option>
            <option value="dark">Dark</option>
          </select>
        </Field>
      </div>
    </Card>
  );
}

function Invites({
  householdID,
  capabilities,
}: {
  householdID: string;
  capabilities: Capabilities;
}) {
  const [invites, setInvites] = useState<Invite[]>([]);
  const [email, setEmail] = useState("");
  const [role, setRole] = useState<Role>("member");
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");
  const [busy, setBusy] = useState(false);
  const { confirm, dialog } = useConfirm();

  const load = useCallback(async () => {
    try {
      setInvites(await api.invites(householdID));
    } catch {
      // A member rather than an admin cannot list invites, which is not an
      // error worth showing: the section simply has nothing in it.
      setInvites([]);
    }
  }, [householdID]);

  useEffect(() => {
    void load();
  }, [load]);

  return (
    <Card>
      <h2 className="text-base font-semibold text-ink">Invitations</h2>
      <p className="mt-1 text-sm text-ink-muted">
        Invite someone by email. The link works once and expires in seven days.
      </p>

      {!capabilities.mail && (
        <div className="mt-3">
          <Notice>
            This instance cannot send email yet, so invitations are unavailable.
            An administrator needs to configure SMTP.
          </Notice>
        </div>
      )}

      <Alert>{error}</Alert>
      {notice && (
        <div className="mt-3">
          <Notice tone="success">{notice}</Notice>
        </div>
      )}

      {capabilities.mail && (
        <form
          className="mt-3 grid gap-3 sm:grid-cols-[1fr_auto_auto]"
          onSubmit={async (e) => {
            e.preventDefault();
            setBusy(true);
            setError("");
            setNotice("");
            try {
              await api.createInvite(householdID, email, role);
              setNotice(`Invitation sent to ${email}.`);
              setEmail("");
              await load();
            } catch (err) {
              setError(
                err instanceof ApiError
                  ? err.message
                  : "Could not send the invitation.",
              );
            } finally {
              setBusy(false);
            }
          }}
        >
          <Field label="Email">
            <input
              className={inputClass}
              type="email"
              required
              placeholder="them@example.com"
              value={email}
              onChange={(e) => setEmail(e.target.value)}
            />
          </Field>
          <Field label="Role">
            <select
              className={selectClass}
              value={role}
              onChange={(e) => setRole(e.target.value as Role)}
            >
              <option value="member">Member</option>
              <option value="admin">Admin</option>
              <option value="owner">Owner</option>
            </select>
          </Field>
          <div className="flex items-end">
            <Button type="submit" disabled={busy}>
              {busy ? "Sending…" : "Invite"}
            </Button>
          </div>
        </form>
      )}

      {invites.length > 0 && (
        <ul className="mt-4 space-y-2 border-t border-line-soft pt-4">
          {invites.map((invite) => (
            <li
              key={invite.id}
              className="flex flex-wrap items-center gap-3 text-sm"
            >
              <span className="mr-auto">
                {invite.email}{" "}
                <span className="text-ink-faint">as {invite.role}</span>
              </span>
              <span className="text-xs text-ink-faint">
                expires {new Date(invite.expires_at).toLocaleDateString()}
              </span>
              <Button
                variant="ghost"
                onClick={async () => {
                  if (
                    !(await confirm(
                      "Withdraw this invitation? ",
                      `The link sent to ${invite.email} will stop working.`,
                      "Withdraw",
                    ))
                  ) {
                    return;
                  }
                  try {
                    await api.revokeInvite(householdID, invite.id);
                    await load();
                  } catch (err) {
                    setError(
                      err instanceof ApiError
                        ? err.message
                        : "Could not withdraw it.",
                    );
                  }
                }}
              >
                Withdraw
              </Button>
            </li>
          ))}
        </ul>
      )}

      {dialog}
    </Card>
  );
}

function TwoFactor({ mailConfigured }: { mailConfigured: boolean }) {
  const [status, setStatus] = useState<TotpStatus | null>(null);
  const [enrolment, setEnrolment] = useState<TotpEnrolment | null>(null);
  const [showSecret, setShowSecret] = useState(false);
  const [code, setCode] = useState("");
  const [codes, setCodes] = useState<string[] | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [loadError, setLoadError] = useState("");
  const { confirm, dialog } = useConfirm();

  // Asked of the server rather than remembered in this component, which is
  // discarded the moment you look at another tab. Without it the panel could
  // only ever offer to set up an enrolment that already exists.
  const load = useCallback(async () => {
    try {
      setStatus(await api.totpStatus());
      setLoadError("");
    } catch (err) {
      setStatus(null);
      setLoadError(
        err instanceof ApiError
          ? err.message
          : "Could not load the two-factor status.",
      );
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  async function start() {
    setError("");
    setBusy(true);
    try {
      setShowSecret(false);
      setEnrolment(await api.beginTotp());
    } catch (err) {
      setError(
        err instanceof ApiError ? err.message : "Could not start enrolment.",
      );
    } finally {
      setBusy(false);
    }
  }

  return (
    <Card>
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="min-w-0">
          <h2 className="text-base font-semibold text-ink">
            Two-factor authentication
          </h2>
          <p className="mt-1 text-sm text-ink-muted">
            A code from an authenticator app, on top of your password.
          </p>
        </div>
        {status && <Pill>{status.enabled ? "On" : "Off"}</Pill>}
      </div>

      <Alert>{error || loadError}</Alert>

      {codes ? (
        <RecoveryCodes
          codes={codes}
          onDone={async () => {
            setCodes(null);
            await load();
          }}
        />
      ) : enrolment ? (
        <form
          className="mt-3 space-y-3"
          onSubmit={async (e) => {
            e.preventDefault();
            setError("");
            setBusy(true);
            try {
              const res = await api.confirmTotp(code.trim());
              setCodes(res.recovery_codes);
              setEnrolment(null);
              setCode("");
            } catch (err) {
              setError(
                err instanceof ApiError
                  ? err.message
                  : "That code was not accepted.",
              );
            } finally {
              setBusy(false);
            }
          }}
        >
          <p className="text-sm text-ink-muted">
            Scan this with your authenticator app, then enter the code it shows.
            It is not readable again after you leave this page.
          </p>
          <div className="flex flex-wrap items-start gap-4">
            <img
              // Rendered on a white plate whatever the theme: a QR code needs
              // light quiet zones around it to scan, and the dark theme would
              // otherwise invert them.
              className="rounded-md bg-white p-2"
              src={enrolment.qr}
              alt="QR code for your authenticator app"
              width={176}
              height={176}
            />
            <div className="min-w-0 flex-1 space-y-2">
              <button
                type="button"
                className="text-sm rounded-sm text-ink-muted underline decoration-line-strong/60 underline-offset-2 transition-colors hover:text-ink hover:decoration-ink"
                onClick={() => setShowSecret((shown) => !shown)}
              >
                {showSecret ? "Hide the code" : "Cannot scan it?"}
              </button>
              {showSecret && (
                <>
                  <p className="text-sm text-ink-muted">
                    Enter this in your app by hand instead.
                  </p>
                  <code className="block break-all rounded-md bg-surface-sunken p-3 font-mono text-sm">
                    {enrolment.secret}
                  </code>
                </>
              )}
            </div>
          </div>
          <Field label="Code from the app">
            <input
              className={inputClass}
              autoComplete="one-time-code"
              required
              value={code}
              onChange={(e) => setCode(e.target.value)}
            />
          </Field>
          <div className="flex gap-2">
            <Button type="submit" disabled={busy}>
              {busy ? "Checking…" : "Turn on"}
            </Button>
            <Button
              type="button"
              variant="secondary"
              onClick={() => {
                setEnrolment(null);
                setCode("");
                setError("");
              }}
            >
              Cancel
            </Button>
          </div>
        </form>
      ) : status?.enabled ? (
        <div className="mt-3 space-y-3">
          <p className="text-sm text-ink-muted">
            On since{" "}
            {status.confirmed_at
              ? new Date(status.confirmed_at).toLocaleDateString()
              : "recently"}
            . {status.recovery_codes_remaining} recovery{" "}
            {status.recovery_codes_remaining === 1 ? "code" : "codes"} left.
          </p>
          {status.recovery_codes_remaining <= 2 && (
            <Notice>
              You are nearly out of recovery codes. Generate a fresh set while
              you can still sign in.
            </Notice>
          )}

          {mailConfigured && (
            <div className="rounded-md border border-line-soft p-3">
              <label className="flex items-start gap-2 text-sm text-ink">
                <input
                  type="checkbox"
                  className="mt-0.5"
                  checked={status.email_backup}
                  disabled={busy}
                  onChange={async (e) => {
                    const next = e.target.checked;
                    setError("");
                    setBusy(true);
                    try {
                      setStatus(await api.setEmailBackup(next));
                    } catch (err) {
                      setError(
                        err instanceof ApiError
                          ? err.message
                          : "Could not change it.",
                      );
                    } finally {
                      setBusy(false);
                    }
                  }}
                />
                <span>
                  Let me sign in with a code sent to my email
                  <span className="mt-1 block text-xs text-ink-faint">
                    A way back in if you lose your authenticator and your
                    recovery codes. It also means anyone who can read your email
                    and knows your password can sign in, so leave it off if your
                    mailbox is the weaker of the two. An administrator can still
                    reset your second factor if you are locked out.
                  </span>
                </span>
              </label>
            </div>
          )}
          <div className="flex flex-wrap gap-2">
            <Button
              variant="secondary"
              disabled={busy}
              onClick={async () => {
                if (
                  !(await confirm(
                    "Generate new recovery codes?",
                    "The codes you have now will stop working immediately.",
                    "Generate",
                  ))
                ) {
                  return;
                }
                setError("");
                setBusy(true);
                try {
                  const res = await api.regenerateRecoveryCodes();
                  setCodes(res.recovery_codes);
                } catch (err) {
                  setError(
                    err instanceof ApiError
                      ? err.message
                      : "Could not generate them.",
                  );
                } finally {
                  setBusy(false);
                }
              }}
            >
              New recovery codes
            </Button>
            <Button
              variant="ghost"
              disabled={busy}
              onClick={async () => {
                if (
                  !(await confirm(
                    "Turn off two-factor authentication?",
                    "Your account will be protected by its password alone.",
                    "Turn off",
                  ))
                ) {
                  return;
                }
                setError("");
                try {
                  await api.disableTotp();
                  await load();
                } catch (err) {
                  setError(
                    err instanceof ApiError
                      ? err.message
                      : "Could not turn it off.",
                  );
                }
              }}
            >
              Turn off
            </Button>
          </div>
        </div>
      ) : loadError ? (
        <div className="mt-3">
          <Button variant="secondary" onClick={() => void load()}>
            Try again
          </Button>
        </div>
      ) : (
        <div className="mt-3">
          <Button disabled={busy} onClick={start}>
            Set up
          </Button>
        </div>
      )}

      {dialog}
    </Card>
  );
}

/** RecoveryCodes shows a set once and makes it possible to keep.
 *
 *  Only the hashes are stored, so this is the only time these exist anywhere
 *  readable. Leaving the panel is what loses them, so leaving it takes a
 *  deliberate acknowledgement rather than a stray click on another tab.
 */
function RecoveryCodes({
  codes,
  onDone,
}: {
  codes: string[];
  onDone: () => void;
}) {
  const [copied, setCopied] = useState(false);
  const [acknowledged, setAcknowledged] = useState(false);

  const text = codes.join("\n");

  return (
    <div className="mt-3 space-y-3">
      <p className="text-sm font-medium text-ink">
        Save these recovery codes now.
      </p>
      <p className="text-sm text-ink-muted">
        Each one signs you in once if you lose your authenticator. They are
        shown here and nowhere else: only their hashes are stored, so leaving
        this page without a copy means generating a new set.
      </p>

      <ul className="grid grid-cols-2 gap-1 rounded-md bg-surface-sunken p-3 font-mono text-sm">
        {codes.map((c) => (
          <li key={c}>{c}</li>
        ))}
      </ul>

      <div className="flex flex-wrap gap-2">
        <Button
          variant="secondary"
          onClick={async () => {
            try {
              await navigator.clipboard.writeText(text);
              setCopied(true);
            } catch {
              // Clipboard access can be refused outright, and a download is
              // the fallback that always works.
              setCopied(false);
            }
          }}
        >
          {copied ? "Copied" : "Copy"}
        </Button>
        <Button
          variant="secondary"
          onClick={() => {
            const url = URL.createObjectURL(
              new Blob([text + "\n"], { type: "text/plain" }),
            );
            const link = document.createElement("a");
            link.href = url;
            link.download = "upkeepd-recovery-codes.txt";
            link.click();
            URL.revokeObjectURL(url);
          }}
        >
          Download
        </Button>
      </div>

      <label className="flex items-start gap-2 text-sm text-ink-muted">
        <input
          type="checkbox"
          className="mt-0.5"
          checked={acknowledged}
          onChange={(e) => setAcknowledged(e.target.checked)}
        />
        I have saved these somewhere safe.
      </label>

      <Button disabled={!acknowledged} onClick={onDone}>
        Done
      </Button>
    </div>
  );
}
