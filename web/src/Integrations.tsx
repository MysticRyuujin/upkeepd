import { useCallback, useEffect, useState } from "react";
import {
  ApiError,
  api,
  type CalendarAccount,
  type CalendarSurface,
  type CalendarFeed,
  type GoogleGuide,
} from "./api";
import { Alert, Button, Card, Field, cx, inputClass, useConfirm } from "./ui";

export function Integrations({
  householdID,
  privateCalDAV,
}: {
  householdID: string;
  privateCalDAV: boolean;
}) {
  const [accounts, setAccounts] = useState<CalendarAccount[]>([]);
  const [feeds, setFeeds] = useState<CalendarFeed[]>([]);
  const [guide, setGuide] = useState<GoogleGuide | null>(null);
  const [error, setError] = useState("");

  const load = useCallback(async () => {
    try {
      const [nextAccounts, nextFeeds, nextGuide] = await Promise.all([
        api.calendarAccounts(householdID),
        api.feeds(householdID),
        api.googleGuide(),
      ]);
      setAccounts(nextAccounts);
      setFeeds(nextFeeds);
      setGuide(nextGuide);
      setError("");
    } catch (err) {
      setError(messageOf(err, "Could not load calendar settings."));
    }
  }, [householdID]);

  useEffect(() => {
    void load();
  }, [load]);

  return (
    <div className="space-y-4">
      <Alert>{error}</Alert>
      <GoogleCard
        householdID={householdID}
        guide={guide}
        onChanged={load}
        onError={setError}
      />
      <CalDAVCard
        householdID={householdID}
        privateAllowed={privateCalDAV}
        onChanged={load}
        onError={setError}
      />
      <AccountsCard
        householdID={householdID}
        accounts={accounts}
        onChanged={load}
        onError={setError}
      />
      <FeedsCard
        householdID={householdID}
        feeds={feeds}
        onChanged={load}
        onError={setError}
      />
    </div>
  );
}

function GoogleCard({
  householdID,
  guide,
  onChanged,
  onError,
}: {
  householdID: string;
  guide: GoogleGuide | null;
  onChanged: () => Promise<void>;
  onError: (message: string) => void;
}) {
  const [clientID, setClientID] = useState("");
  const [clientSecret, setClientSecret] = useState("");
  const [busy, setBusy] = useState(false);
  const [surfaces, setSurfaces] = useState<CalendarSurface>("tasks");

  return (
    <Card>
      <h2 className="text-base font-semibold text-ink">
        Google Calendar and Tasks
      </h2>
      <p className="mt-1 text-sm text-ink-muted">
        The instance uses its own Google OAuth client. Credentials stay on this
        server.
      </p>

      {guide && !guide.configured && (
        <>
          <ol className="mt-3 list-decimal space-y-1 pl-5 text-sm text-ink-muted">
            {guide.steps.map((step) => (
              <li key={step}>{step}</li>
            ))}
          </ol>
          <ul className="mt-3 list-disc space-y-1 pl-5 text-sm text-ink-faint">
            {guide.notes.map((note) => (
              <li key={note}>{note}</li>
            ))}
          </ul>
          <p className="mt-3 break-all rounded-md bg-surface-sunken p-2 font-mono text-xs">
            {guide.redirect_uri}
          </p>
          <form
            className="mt-3 space-y-3"
            onSubmit={async (event) => {
              event.preventDefault();
              setBusy(true);
              onError("");
              try {
                await api.configureGoogle(clientID, clientSecret);
                setClientSecret("");
                await onChanged();
              } catch (err) {
                onError(messageOf(err, "Could not save Google credentials."));
              } finally {
                setBusy(false);
              }
            }}
          >
            <Field label="Client ID">
              <input
                className={inputClass}
                required
                value={clientID}
                onChange={(e) => setClientID(e.target.value)}
              />
            </Field>
            <Field label="Client secret">
              <input
                className={inputClass}
                type="password"
                required
                value={clientSecret}
                onChange={(e) => setClientSecret(e.target.value)}
              />
            </Field>
            <Button type="submit" disabled={busy}>
              {busy ? "Saving…" : "Save credentials"}
            </Button>
          </form>
        </>
      )}

      {guide?.configured && (
        <div className="mt-3 space-y-3">
          <SurfaceChoice
            value={surfaces}
            onChange={setSurfaces}
            hint="What Upkeepd writes when you connect. Google asks for both permissions either way, so leaving both ticked lets you change this later without reconnecting."
          />
          <div className="flex flex-wrap gap-2">
            <Button
              onClick={async () => {
                onError("");
                const popup = window.open("", "upkeepd-google");
                if (popup) popup.opener = null;
                try {
                  const result = await api.connectGoogle(householdID, surfaces);
                  if (popup) {
                    popup.location.href = result.authorization_url;
                  } else {
                    window.location.assign(result.authorization_url);
                  }
                } catch (err) {
                  popup?.close();
                  onError(
                    messageOf(err, "Could not start Google authorization."),
                  );
                }
              }}
            >
              Connect Google
            </Button>
            <Button variant="secondary" onClick={() => void onChanged()}>
              Refresh status
            </Button>
          </div>
        </div>
      )}
    </Card>
  );
}

function CalDAVCard({
  householdID,
  privateAllowed,
  onChanged,
  onError,
}: {
  householdID: string;
  privateAllowed: boolean;
  onChanged: () => Promise<void>;
  onError: (message: string) => void;
}) {
  const [open, setOpen] = useState(false);
  const [displayName, setDisplayName] = useState("");
  const [serverURL, setServerURL] = useState("");
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [allowPrivate, setAllowPrivate] = useState(false);

  return (
    <Card>
      <div className="flex items-start gap-3">
        <div className="mr-auto">
          <h2 className="text-base font-semibold text-ink">
            CalDAV and iCloud
          </h2>
          <p className="mt-1 text-sm text-ink-muted">
            Connect Nextcloud, Fastmail, Radicale, or iCloud with an app
            password.
          </p>
        </div>
        <Button variant="secondary" onClick={() => setOpen((value) => !value)}>
          {open ? "Cancel" : "Connect"}
        </Button>
      </div>
      {open && (
        <form
          className="mt-3 space-y-3"
          onSubmit={async (event) => {
            event.preventDefault();
            onError("");
            try {
              await api.connectCalDAV(householdID, {
                display_name: displayName,
                server_url: serverURL,
                username,
                password,
                allow_private: allowPrivate,
              });
              setPassword("");
              setOpen(false);
              await onChanged();
            } catch (err) {
              onError(messageOf(err, "Could not connect the CalDAV account."));
            }
          }}
        >
          <Field label="Display name">
            <input
              className={inputClass}
              value={displayName}
              onChange={(e) => setDisplayName(e.target.value)}
            />
          </Field>
          <Field label="Server URL">
            <input
              className={inputClass}
              type="url"
              required
              value={serverURL}
              onChange={(e) => setServerURL(e.target.value)}
            />
          </Field>
          <div className="grid gap-3 sm:grid-cols-2">
            <Field label="Username">
              <input
                className={inputClass}
                required
                value={username}
                onChange={(e) => setUsername(e.target.value)}
              />
            </Field>
            <Field label="Password">
              <input
                className={inputClass}
                type="password"
                required
                value={password}
                onChange={(e) => setPassword(e.target.value)}
              />
            </Field>
          </div>
          {privateAllowed && (
            <label className="flex gap-2 text-sm text-ink-muted">
              <input
                type="checkbox"
                checked={allowPrivate}
                onChange={(e) => setAllowPrivate(e.target.checked)}
              />
              Allow a server on this private network
            </label>
          )}
          <Button type="submit">Connect CalDAV</Button>
        </form>
      )}
    </Card>
  );
}

function AccountsCard({
  householdID,
  accounts,
  onChanged,
  onError,
}: {
  householdID: string;
  accounts: CalendarAccount[];
  onChanged: () => Promise<void>;
  onError: (message: string) => void;
}) {
  if (accounts.length === 0) return null;
  return (
    <Card>
      <h2 className="text-base font-semibold text-ink">Connected calendars</h2>
      <ul className="mt-3 divide-y divide-line-soft">
        {accounts.map((account) => (
          <li key={account.id} className="py-3 first:pt-0 last:pb-0">
            <div className="flex flex-wrap items-center gap-2">
              <div className="mr-auto min-w-0">
                <p className="font-medium">{account.display_name}</p>
                <p className="text-sm text-ink-faint">
                  {account.limits.completion_via}
                </p>
                {account.needs_reconnect_because && (
                  <p className="text-sm text-danger">
                    {account.needs_reconnect_because}
                  </p>
                )}
                {account.sync_error && (
                  <p className="text-sm text-danger">{account.sync_error}</p>
                )}
              </div>
              <Button
                variant="secondary"
                onClick={async () => {
                  try {
                    await api.syncCalendar(householdID, account.id);
                    onError("");
                  } catch (err) {
                    onError(messageOf(err, "Could not queue a sync."));
                  }
                }}
              >
                Sync
              </Button>
              <Button
                variant="danger"
                onClick={async () => {
                  if (!confirm(`Disconnect ${account.display_name}?`)) return;
                  try {
                    await api.disconnectCalendar(householdID, account.id);
                    onError("");
                    await onChanged();
                  } catch (err) {
                    onError(
                      messageOf(err, "Could not disconnect the account."),
                    );
                  }
                }}
              >
                Disconnect
              </Button>
            </div>

            {account.provider === "google" && account.surfaces && (
              <div className="mt-3">
                <SurfaceChoice
                  value={account.surfaces}
                  permitted={account.surfaces_permitted}
                  hint="Turning one off takes back what it already wrote, so the events or tasks are removed from Google rather than left behind."
                  onChange={async (next) => {
                    try {
                      await api.setCalendarSurfaces(
                        householdID,
                        account.id,
                        next,
                      );
                      onError("");
                      await onChanged();
                    } catch (err) {
                      onError(
                        messageOf(err, "Could not change what is written."),
                      );
                    }
                  }}
                />
              </div>
            )}
          </li>
        ))}
      </ul>
    </Card>
  );
}

function FeedsCard({
  householdID,
  feeds,
  onChanged,
  onError,
}: {
  householdID: string;
  feeds: CalendarFeed[];
  onChanged: () => Promise<void>;
  onError: (message: string) => void;
}) {
  const [name, setName] = useState("Household chores");
  const [actionLinks, setActionLinks] = useState(true);
  const [createdURL, setCreatedURL] = useState("");
  const { confirm, dialog } = useConfirm();

  return (
    <Card>
      {dialog}
      <h2 className="text-base font-semibold text-ink">Calendar feeds</h2>
      <p className="mt-1 text-sm text-ink-muted">
        Use a feed for Proton Calendar or any calendar that accepts an ICS
        subscription.
      </p>
      {createdURL && (
        <div className="mt-3 rounded-md bg-warn-wash p-3">
          <p className="text-sm font-medium text-warn">
            Copy this URL now. It is shown once.
          </p>
          <input
            className={cx(inputClass, "mt-2 font-mono")}
            readOnly
            value={createdURL}
            onFocus={(e) => e.currentTarget.select()}
          />
        </div>
      )}
      <form
        className="mt-3 space-y-3"
        onSubmit={async (event) => {
          event.preventDefault();
          onError("");
          try {
            const feed = await api.createFeed(householdID, name, actionLinks);
            setCreatedURL(feed.url);
            await onChanged();
          } catch (err) {
            onError(messageOf(err, "Could not create the feed."));
          }
        }}
      >
        <Field label="Feed name">
          <input
            className={inputClass}
            required
            value={name}
            onChange={(e) => setName(e.target.value)}
          />
        </Field>
        <label className="flex gap-2 text-sm text-ink-muted">
          <input
            type="checkbox"
            checked={actionLinks}
            onChange={(e) => setActionLinks(e.target.checked)}
          />
          Let anyone with this private feed mark tasks done
        </label>
        <Button type="submit">Create feed</Button>
      </form>
      {feeds.length > 0 && (
        <ul className="mt-4 divide-y divide-line-soft border-t border-line-soft">
          {feeds.map((feed) => (
            <li
              key={feed.id}
              className="flex items-center gap-2 py-3 last:pb-0"
            >
              <div className="mr-auto">
                <p className="text-sm font-medium">{feed.name}</p>
                <p className="text-xs text-ink-faint">
                  {feed.action_links ? "Action links on" : "Read only"}
                </p>
              </div>
              <Button
                variant="danger"
                onClick={async () => {
                  if (
                    !(await confirm(
                      "Revoke this feed?",
                      `"${feed.name}" stops working immediately. Any calendar ` +
                        "subscribed to it keeps the chores it already fetched " +
                        "and never updates again. The URL cannot be reissued.",
                      "Revoke",
                    ))
                  ) {
                    return;
                  }
                  try {
                    await api.revokeFeed(householdID, feed.id);
                    onError("");
                    await onChanged();
                  } catch (err) {
                    onError(messageOf(err, "Could not revoke the feed."));
                  }
                }}
              >
                Revoke
              </Button>
            </li>
          ))}
        </ul>
      )}
    </Card>
  );
}

function messageOf(err: unknown, fallback: string): string {
  return err instanceof ApiError ? err.message : fallback;
}

/** Which Google surfaces a chore is written to.
 *
 * They are not interchangeable, and the difference is easy to get wrong, so it
 * is spelled out rather than left to a pair of checkboxes. A task carries the
 * tick box Calendar has none of, and ticking it is what completes the chore
 * back in Upkeepd without following a link. An event is the only one that can
 * carry a time of day: Google's own apps can put a time on a task, but the
 * Tasks API cannot read or write it, so a task Upkeepd writes is date-only.
 */
function SurfaceChoice({
  value,
  onChange,
  hint,
  permitted = "both",
  disabled = false,
}: {
  value: CalendarSurface;
  onChange: (next: CalendarSurface) => void;
  hint?: string;
  permitted?: CalendarSurface;
  disabled?: boolean;
}) {
  const options: { key: CalendarSurface; label: string; body: string }[] = [
    {
      key: "tasks",
      label: "Google Tasks",
      body: "A real tick box, and ticking it completes the chore here. Shows as a date, with no time of day: the Tasks API cannot set one.",
    },
    {
      key: "events",
      label: "Calendar events",
      body: "Shows at the time you set and blocks the slot. Completing needs the link in the event.",
    },
    {
      key: "both",
      label: "Both",
      body: "The time blocked out and something to tick. Every chore appears twice in Google Calendar.",
    },
  ];

  // Widening past what Google granted needs the consent screen, so an option
  // that cannot work is shown disabled with the reason rather than hidden.
  const allows = (k: CalendarSurface) =>
    permitted === "both" ||
    k === permitted ||
    (k === "events" && permitted === "events") ||
    (k === "tasks" && permitted === "tasks");

  return (
    <fieldset className="space-y-1.5">
      <legend className="mb-1.5 text-xs font-semibold tracking-wide text-ink-muted">
        What to write
      </legend>
      {options.map((o) => {
        const usable = !disabled && allows(o.key);
        return (
          <label
            key={o.key}
            className={cx(
              "flex cursor-pointer gap-2.5 rounded-md border p-2.5",
              value === o.key
                ? "border-accent/40 bg-accent-wash"
                : "border-line-soft",
              !usable && "cursor-not-allowed opacity-55",
            )}
          >
            <input
              type="radio"
              className="mt-0.5"
              checked={value === o.key}
              disabled={!usable}
              onChange={() => onChange(o.key)}
            />
            <span className="min-w-0">
              <span className="block text-sm text-ink">{o.label}</span>
              <span className="block text-xs text-ink-muted">{o.body}</span>
              {!usable && !disabled && (
                <span className="mt-0.5 block text-xs text-warn">
                  Reconnect to allow this: Google was not asked for the
                  permission.
                </span>
              )}
            </span>
          </label>
        );
      })}
      {hint && <p className="text-xs text-ink-faint">{hint}</p>}
    </fieldset>
  );
}
