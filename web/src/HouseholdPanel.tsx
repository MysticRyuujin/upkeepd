import { useCallback, useEffect, useState } from "react";
import {
  ApiError,
  api,
  type Capabilities,
  type Household,
  type HouseholdDeleteImpact,
  type AuditEntry,
  type Membership,
  type Role,
  type User,
} from "./api";
import { Avatar } from "./Avatar";
import {
  Alert,
  Button,
  Card,
  Checkbox,
  cx,
  Field,
  Modal,
  Notice,
  Pill,
  inputClass,
  selectClass,
  selectCompactClass,
  useConfirm,
} from "./ui";

const weekdayNames: Record<number, string> = {
  0: "Sunday",
  1: "Monday",
  2: "Tuesday",
  3: "Wednesday",
  4: "Thursday",
  5: "Friday",
  6: "Saturday",
};

const roleLabels: Record<string, string> = {
  owner: "Owner",
  admin: "Admin",
  member: "Member",
};

/* Three short definitions beat one long sentence: the reader is comparing
   roles, and a paragraph makes them hold all three in their head at once. */
const roleHelp: [string, string][] = [
  ["Owner", "Everything, including deleting the household."],
  ["Admin", "Manages members, invitations and integrations."],
  ["Member", "Does the chores."],
];

interface MemberRow {
  user: User;
  role: Role;
  joined_at: string;
}

const unitSystemLabels: Record<string, string> = {
  imperial: "Imperial",
  metric: "Metric",
};

/** The household itself: its name, its zone, who is in it, and what they may
 *  do. One panel, because "edit the household" and "who is in the household"
 *  are the same question asked twice. */
export function HouseholdPanel({
  householdID,
  households,
  currentUser,
  capabilities,
  onChanged,
}: {
  householdID: string;
  households: Membership[];
  currentUser: User;
  capabilities: Capabilities;
  onChanged: () => void;
}) {
  const [household, setHousehold] = useState<Household | null>(null);
  const [members, setMembers] = useState<MemberRow[]>([]);
  const [editing, setEditing] = useState(false);
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");
  const { confirm, dialog } = useConfirm();

  const membership = households.find((h) => h.household_id === householdID);
  // Only an admin or owner may rename the household or change who is in it.
  const canManage =
    membership?.role === "owner" || membership?.role === "admin";
  // Deleting is the one thing an admin does not get: an admin manages the
  // people and the integrations, and this destroys the thing being managed.
  const isOwner = membership?.role === "owner";

  const load = useCallback(async () => {
    try {
      const [hh, rows] = await Promise.all([
        api.household(householdID),
        api.members(householdID),
      ]);
      setHousehold(hh);
      setMembers(rows);
      setError("");
    } catch (err) {
      setError(
        err instanceof ApiError ? err.message : "Could not load the household.",
      );
    }
  }, [householdID]);

  // Reloaded when the signed-in user's picture changes, because that happens
  // in the account panel above and this list holds its own copy of the member
  // rows the change is visible in.
  useEffect(() => {
    void load();
  }, [load, currentUser.avatar_updated_at]);

  async function act(fn: () => Promise<unknown>, message?: string) {
    setError("");
    setNotice("");
    try {
      await fn();
      if (message) setNotice(message);
      await load();
      onChanged();
    } catch (err) {
      setError(err instanceof ApiError ? err.message : "That did not work.");
    }
  }

  return (
    <Card>
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="min-w-0">
          <h2 className="truncate text-base font-semibold text-ink">
            {household?.name ?? "Household"}
          </h2>
          <p className="mt-1 text-sm text-ink-muted">
            {members.length === 1
              ? "Yours alone."
              : `Shared with ${members.length - 1} ${members.length === 2 ? "other person" : "other people"}.`}
          </p>
        </div>
        {/* Only the actions that act on this household. Creating another one
            used to sit here too, one button away from Edit, which is how a
            rename turns into a second tenant nobody wanted. It has its own
            block now, below, where the rule can be stated first. */}
        {canManage && !editing && (
          <Button
            variant="secondary"
            size="sm"
            onClick={() => setEditing(true)}
          >
            Edit
          </Button>
        )}
      </div>

      <Alert>{error}</Alert>
      {notice && (
        <div className="mt-3">
          <Notice tone="success">{notice}</Notice>
        </div>
      )}

      {editing && household ? (
        <EditHousehold
          key={household.id}
          household={household}
          onCancel={() => setEditing(false)}
          onSaved={async () => {
            setEditing(false);
            await act(async () => {}, "Saved.");
          }}
          onError={setError}
        />
      ) : (
        household && (
          <dl className="mt-5 grid gap-x-6 gap-y-4 border-t border-line-soft pt-5 text-sm sm:grid-cols-3">
            <Detail label="Time zone">{household.timezone}</Detail>
            <Detail label="Units">
              {unitSystemLabels[household.unit_system] ?? household.unit_system}
            </Detail>
            <Detail label="Week starts">
              {weekdayNames[household.week_start] ?? "Monday"}
            </Detail>
            <Detail label="Overdue chores in calendars">
              {household.roll_overdue_events
                ? "Moved to today"
                : "Stay on their due date"}
            </Detail>
          </dl>
        )
      )}

      <div className="mt-6 border-t border-line-soft pt-5">
        <div className="flex items-center gap-2.5">
          <h3 className="text-2xs font-semibold uppercase tracking-[0.09em] text-ink-faint">
            Members
          </h3>
          <span className="tnum tabular-nums text-2xs text-ink-faint opacity-75">
            {members.length}
          </span>
          <span aria-hidden="true" className="h-px flex-1 bg-line" />
        </div>

        {!capabilities.mail && canManage && (
          <div className="mt-3">
            <Notice>
              Adding someone means inviting them by email, which needs a mail
              relay. An administrator can set one up under Admin.
            </Notice>
          </div>
        )}

        {/* Two fixed columns on the right, so the role controls line up down
            the list whether or not a row has a Remove beside it. Sizing them
            by content instead left every select at a different offset, which
            reads as a mistake rather than as a list. */}
        <ul className="mt-2 divide-y divide-line-soft">
          {members.map((member) => {
            const isYou = member.user.id === currentUser.id;
            return (
              <li
                key={member.user.id}
                className="flex flex-wrap items-center gap-x-3 gap-y-3 py-3 text-sm"
              >
                <Avatar
                  userID={member.user.id}
                  name={member.user.display_name}
                  size={36}
                  updatedAt={member.user.avatar_updated_at}
                />

                <span className="min-w-0 flex-1">
                  <span className="flex items-center gap-2">
                    <span className="truncate font-medium text-ink">
                      {member.user.display_name}
                    </span>
                    {isYou && (
                      <span className="shrink-0 rounded-full bg-surface-sunken px-1.5 py-0.5 text-2xs font-medium text-ink-muted">
                        You
                      </span>
                    )}
                  </span>
                  <span className="mt-0.5 block truncate text-xs text-ink-faint">
                    {member.user.email}
                  </span>
                </span>

                <span className="flex shrink-0 items-center gap-2">
                  <span className="w-28">
                    {canManage ? (
                      <select
                        className={cx(selectCompactClass, "pl-3")}
                        value={member.role}
                        aria-label={`Role for ${member.user.display_name}`}
                        onChange={(e) =>
                          act(
                            () =>
                              api.setMemberRole(
                                householdID,
                                member.user.id,
                                e.target.value as Role,
                              ),
                            `${member.user.display_name} is now ${e.target.value}.`,
                          )
                        }
                      >
                        <option value="member">Member</option>
                        <option value="admin">Admin</option>
                        <option value="owner">Owner</option>
                      </select>
                    ) : (
                      <Pill>{roleLabels[member.role] ?? member.role}</Pill>
                    )}
                  </span>

                  {/* The cell is here even when the button is not: an empty
                      20px of nothing is what keeps the column straight. */}
                  <span className="flex w-20 justify-end">
                    {canManage && !isYou && (
                      <Button
                        variant="danger"
                        size="sm"
                        onClick={async () => {
                          if (
                            !(await confirm(
                              "Remove from this household?",
                              `${member.user.display_name} will lose access to these chores and assets. Their account is not deleted.`,
                              "Remove",
                            ))
                          ) {
                            return;
                          }
                          await act(
                            () => api.removeMember(householdID, member.user.id),
                            `${member.user.display_name} was removed.`,
                          );
                        }}
                      >
                        Remove
                      </Button>
                    )}
                  </span>
                </span>
              </li>
            );
          })}
        </ul>

        <dl className="mt-5 grid gap-x-6 gap-y-3 border-t border-line-soft pt-4 sm:grid-cols-3">
          {roleHelp.map(([role, what]) => (
            <div key={role}>
              <dt className="text-2xs font-semibold uppercase tracking-[0.09em] text-ink-faint">
                {role}
              </dt>
              <dd className="mt-1 text-xs text-ink-muted">{what}</dd>
            </div>
          ))}
        </dl>
        <p className="mt-3 text-xs text-ink-faint">
          A household always keeps at least one owner.
        </p>
      </div>

      <HouseholdAudit householdID={householdID} />

      {isOwner && (
        <DeleteHousehold
          householdID={householdID}
          name={household?.name ?? ""}
          otherMembers={members.length - 1}
          onDeleted={onChanged}
        />
      )}

      {dialog}
    </Card>
  );
}

/** The one irreversible action on this screen, kept at the bottom behind its
 *  own rule and its own confirmation.
 *
 * Not a button beside Edit: "New household" already sits there, and a delete
 * one click from a create is how you end up with neither the household you
 * wanted nor the one you had. */
function DeleteHousehold({
  householdID,
  name,
  otherMembers,
  onDeleted,
}: {
  householdID: string;
  name: string;
  otherMembers: number;
  onDeleted: () => void;
}) {
  const [impact, setImpact] = useState<HouseholdDeleteImpact | null>(null);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);

  return (
    <div className="mt-5 border-t border-line-soft pt-4">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="min-w-0">
          <h3 className="text-sm font-medium text-ink">
            Delete this household
          </h3>
          <p className="mt-1 max-w-prose text-xs text-ink-faint">
            Everything in it goes: every asset, task, meter reading and file.
            Nothing is kept and nothing can be recovered. Your account and any
            other household you are in are untouched.
          </p>
        </div>
        <Button
          variant="danger"
          size="sm"
          disabled={busy}
          onClick={async () => {
            setError("");
            setBusy(true);
            try {
              setImpact(await api.householdDeleteImpact(householdID));
            } catch (err) {
              setError(
                err instanceof ApiError
                  ? err.message
                  : "Could not work out what that would delete.",
              );
            } finally {
              setBusy(false);
            }
          }}
        >
          Delete household
        </Button>
      </div>

      {error && (
        <div className="mt-3">
          <Alert>{error}</Alert>
        </div>
      )}

      {impact && (
        <ConfirmHouseholdDelete
          name={name}
          impact={impact}
          otherMembers={otherMembers}
          onCancel={() => setImpact(null)}
          onConfirm={async (typed) => {
            setError("");
            try {
              await api.deleteHousehold(householdID, typed);
              setImpact(null);
              onDeleted();
            } catch (err) {
              if (err instanceof ApiError && err.householdNotEmpty) {
                setError(
                  "Somebody else joined while this was open. Remove them first.",
                );
              } else if (
                err instanceof ApiError &&
                err.needsHouseholdConfirmation
              ) {
                setError("That name did not match. Nothing was deleted.");
              } else {
                setError(
                  err instanceof ApiError
                    ? err.message
                    : "Could not delete it.",
                );
              }
              setImpact(null);
            }
          }}
        />
      )}
    </div>
  );
}

function ConfirmHouseholdDelete({
  name,
  impact,
  otherMembers,
  onCancel,
  onConfirm,
}: {
  name: string;
  impact: HouseholdDeleteImpact;
  otherMembers: number;
  onCancel: () => void;
  onConfirm: (typed: string) => Promise<void>;
}) {
  const [typed, setTyped] = useState("");
  const [busy, setBusy] = useState(false);

  const plural = (n: number, one: string, many = one + "s") =>
    `${n} ${n === 1 ? one : many}`;

  const gone = [
    impact.assets > 0 && plural(impact.assets, "asset"),
    impact.tasks > 0 && plural(impact.tasks, "task"),
    impact.readings > 0 && plural(impact.readings, "meter reading"),
    impact.attachments > 0 && plural(impact.attachments, "file"),
  ].filter(Boolean) as string[];

  // The server refuses this too. Saying so here means the owner is told what
  // to do rather than shown a rejection after typing the name out.
  if (otherMembers > 0) {
    return (
      <Modal title="Remove the others first" onClose={onCancel}>
        <p className="text-sm leading-relaxed text-ink-muted">
          {plural(otherMembers, "other person", "other people")} still{" "}
          {otherMembers === 1 ? "belongs" : "belong"} to{" "}
          {name || "this household"}, and deleting it would take their chores
          and history with it.
        </p>
        <p className="mt-3 text-sm leading-relaxed text-ink-muted">
          Remove them from the member list above, then delete. Removing somebody
          can be undone with a new invitation; this cannot.
        </p>
        <div className="mt-5 flex justify-end">
          <Button variant="secondary" onClick={onCancel}>
            Close
          </Button>
        </div>
      </Modal>
    );
  }

  return (
    <Modal title="Delete this household?" onClose={onCancel}>
      <p className="text-sm leading-relaxed text-ink-muted">
        {gone.length > 0
          ? `Deleting "${name}" permanently removes ${gone.join(", ")}. That cannot be undone.`
          : `"${name}" is empty. Deleting it cannot be undone.`}
      </p>
      <form
        className="mt-4"
        onSubmit={async (e) => {
          e.preventDefault();
          setBusy(true);
          await onConfirm(typed);
          setBusy(false);
        }}
      >
        <Field label={`Type "${name}" to confirm`}>
          <input
            className={inputClass}
            autoFocus
            autoComplete="off"
            value={typed}
            onChange={(e) => setTyped(e.target.value)}
          />
        </Field>
        <div className="mt-5 flex justify-end gap-2">
          <Button type="button" variant="secondary" onClick={onCancel}>
            Cancel
          </Button>
          <Button
            type="submit"
            variant="danger"
            disabled={busy || typed !== name}
          >
            {busy ? "Deleting…" : "Delete permanently"}
          </Button>
        </div>
      </form>
    </Modal>
  );
}

function Detail({
  label,
  children,
}: {
  label: string;
  children: React.ReactNode;
}) {
  return (
    <div>
      <dt className="text-2xs font-semibold uppercase tracking-[0.09em] text-ink-faint">
        {label}
      </dt>
      <dd className="mt-1 text-ink">{children}</dd>
    </div>
  );
}

function EditHousehold({
  household,
  onCancel,
  onSaved,
  onError,
}: {
  household: Household;
  onCancel: () => void;
  onSaved: () => void;
  onError: (message: string) => void;
}) {
  const [name, setName] = useState(household.name);
  const [timezone, setTimezone] = useState(household.timezone);
  const [unitSystem, setUnitSystem] = useState(household.unit_system);
  const [rollOverdue, setRollOverdue] = useState(household.roll_overdue_events);
  const [busy, setBusy] = useState(false);

  return (
    <form
      className="mt-3 space-y-4 border-t border-line-soft pt-4"
      onSubmit={async (e) => {
        e.preventDefault();
        setBusy(true);
        onError("");
        try {
          await api.updateHousehold(household.id, {
            name,
            timezone,
            unit_system: unitSystem,
            roll_overdue_events: rollOverdue,
          });
          onSaved();
        } catch (err) {
          onError(err instanceof ApiError ? err.message : "Could not save.");
        } finally {
          setBusy(false);
        }
      }}
    >
      <div className="grid gap-4 sm:grid-cols-3">
        <Field label="Name">
          <input
            className={inputClass}
            required
            autoFocus
            value={name}
            onChange={(e) => setName(e.target.value)}
          />
        </Field>
        <Field label="Time zone" hint="Schedules are wall-clock.">
          <input
            className={inputClass}
            required
            value={timezone}
            onChange={(e) => setTimezone(e.target.value)}
          />
        </Field>
        <Field label="Units">
          <select
            className={selectClass}
            value={unitSystem}
            onChange={(e) => setUnitSystem(e.target.value)}
          >
            <option value="metric">Metric</option>
            <option value="imperial">Imperial</option>
          </select>
        </Field>
      </div>

      <div>
        <Checkbox
          label="Move overdue chores to today in calendars"
          checked={rollOverdue}
          onChange={(e) => setRollOverdue(e.target.checked)}
        />
        <p className="mt-1 pl-6 text-xs text-ink-faint">
          A missed chore otherwise stays on the day it was due, in the past.
          This applies to Google Calendar, CalDAV, and calendar feeds. Google
          Tasks already shows what is overdue.
        </p>
      </div>

      <p className="text-xs text-ink-faint">
        Changing the time zone does not move occurrences already scheduled. They
        stay where they were put; the new zone applies from the next projection.
      </p>

      <div className="flex gap-2">
        <Button type="submit" disabled={busy}>
          {busy ? "Saving…" : "Save"}
        </Button>
        <Button type="button" variant="secondary" onClick={onCancel}>
          Cancel
        </Button>
      </div>
    </form>
  );
}

/** This household's own record of what was done to it.
 *
 * The entry that matters here is an instance administrator opening the
 * household: they can see its chores for an hour, and this is the only place
 * the household is told. It carries the reason they gave, which is the same
 * text they typed into the administration screen.
 */
function HouseholdAudit({ householdID }: { householdID: string }) {
  const [entries, setEntries] = useState<AuditEntry[] | null>(null);

  useEffect(() => {
    api
      .householdAudit(householdID, 20)
      .then(setEntries)
      .catch(() => setEntries([]));
  }, [householdID]);

  if (!entries || entries.length === 0) return null;

  return (
    <div className="mt-6 border-t border-line-soft pt-4">
      <p className="mb-2 text-2xs font-semibold uppercase tracking-[0.09em] text-ink-faint">
        Recent activity
      </p>
      <ul className="space-y-1.5">
        {entries.map((e, i) => (
          <li key={i} className="text-xs text-ink-muted">
            <span className="text-ink">{e.action}</span>
            {" · "}
            {e.actor_name || "a deleted account"}
            {e.by_instance_admin && (
              <span className="ml-1.5">
                <Pill tone="warn">Server admin</Pill>
              </span>
            )}
            {typeof e.detail.reason === "string" && <> · {e.detail.reason}</>}
            <span className="ml-1.5 text-ink-faint">
              {new Date(e.occurred_at).toLocaleString()}
            </span>
          </li>
        ))}
      </ul>
    </div>
  );
}
