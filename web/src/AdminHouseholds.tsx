import { useCallback, useEffect, useState } from "react";
import {
  ApiError,
  api,
  type AccountSummary,
  type AdminHouseholdDetail,
  type AuditEntry,
  type HouseholdSummary,
  type Role,
} from "./api";
import {
  Alert,
  Button,
  Card,
  Field,
  Modal,
  Notice,
  Pill,
  SectionTitle,
  Spinner,
  inputClass,
  selectClass,
  useConfirm,
} from "./ui";

function when(iso: string): string {
  return new Date(iso).toLocaleString();
}

/** The household registry.
 *
 * The reason this screen exists is the household with no members left. Every
 * household-scoped route checks membership before anything else, so such a
 * household cannot be opened, renamed or deleted by anybody: it is invisible
 * to its own owner, who no longer exists. Nothing but this can reach it.
 *
 * What it shows is names, counts and membership. Seeing a household's actual
 * chores is a separate, deliberate act, and one the household is told about.
 */
export function AdminHouseholds({ onChanged }: { onChanged?: () => void }) {
  const [households, setHouseholds] = useState<HouseholdSummary[] | null>(null);
  const [open, setOpen] = useState<HouseholdSummary | null>(null);
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");

  const load = useCallback(async () => {
    try {
      setHouseholds(await api.adminHouseholds());
      setError("");
    } catch (err) {
      setError(
        err instanceof ApiError
          ? err.message
          : "Could not load the households.",
      );
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  if (!households) {
    return (
      <Card>
        <Alert>{error}</Alert>
        {!error && <Spinner />}
      </Card>
    );
  }

  const orphans = households.filter((h) => h.orphaned).length;

  return (
    <div className="space-y-3">
      <SectionTitle count={households.length}>Households</SectionTitle>

      {error && <Alert>{error}</Alert>}
      {notice && <Notice>{notice}</Notice>}

      {orphans > 0 && (
        <Notice tone="warn">
          {orphans === 1
            ? "One household has no members left."
            : `${orphans} households have no members left.`}{" "}
          Nobody can reach a household without a member, including its previous
          owner. Grant one a member, or delete it.
        </Notice>
      )}

      <Card className="p-0">
        <table className="w-full text-sm">
          <thead>
            <tr className="border-b border-line text-left text-2xs uppercase tracking-wide text-ink-faint">
              <th className="px-4 py-2 font-semibold">Household</th>
              <th className="px-4 py-2 font-semibold">Members</th>
              <th className="px-4 py-2 font-semibold">Created</th>
              <th className="px-4 py-2" />
            </tr>
          </thead>
          <tbody className="divide-y divide-line-soft">
            {households.map((h) => (
              <tr key={h.id}>
                <td className="px-4 py-2.5">
                  <span className="font-medium text-ink">{h.name}</span>
                  <span className="ml-2 text-xs text-ink-faint">
                    {h.timezone}
                  </span>
                  {h.orphaned && (
                    <span className="ml-2">
                      <Pill tone="warn">No members</Pill>
                    </span>
                  )}
                  {!h.orphaned && h.owners === 0 && (
                    <span className="ml-2">
                      <Pill tone="warn">No owner</Pill>
                    </span>
                  )}
                </td>
                <td className="px-4 py-2.5 tnum tabular-nums text-ink-muted">
                  {h.members}
                </td>
                <td className="px-4 py-2.5 text-ink-muted">
                  {new Date(h.created_at).toLocaleDateString()}
                </td>
                <td className="px-4 py-2.5 text-right">
                  <Button size="sm" variant="ghost" onClick={() => setOpen(h)}>
                    Manage
                  </Button>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </Card>

      {open && (
        <HouseholdDrawer
          summary={open}
          onClose={() => setOpen(null)}
          onChanged={(message) => {
            setNotice(message);
            void load();
            onChanged?.();
          }}
          onDeleted={(message) => {
            setNotice(message);
            setOpen(null);
            void load();
            onChanged?.();
          }}
        />
      )}
    </div>
  );
}

function HouseholdDrawer({
  summary,
  onClose,
  onChanged,
  onDeleted,
}: {
  summary: HouseholdSummary;
  onClose: () => void;
  onChanged: (message: string) => void;
  onDeleted: (message: string) => void;
}) {
  const [detail, setDetail] = useState<AdminHouseholdDetail | null>(null);
  const [accounts, setAccounts] = useState<AccountSummary[]>([]);
  const [error, setError] = useState("");
  const [addUser, setAddUser] = useState("");
  const [addRole, setAddRole] = useState<Role>("owner");
  const [confirmName, setConfirmName] = useState("");
  const [reason, setReason] = useState("");
  const [busy, setBusy] = useState(false);
  const { confirm, dialog } = useConfirm();

  const load = useCallback(async () => {
    try {
      const [d, a] = await Promise.all([
        api.adminHousehold(summary.id),
        api.adminAccounts(),
      ]);
      setDetail(d);
      setAccounts(a);
      setError("");
    } catch (err) {
      setError(
        err instanceof ApiError ? err.message : "Could not load the household.",
      );
    }
  }, [summary.id]);

  useEffect(() => {
    void load();
  }, [load]);

  async function run(action: () => Promise<void>, message: string) {
    setBusy(true);
    setError("");
    try {
      await action();
      await load();
      onChanged(message);
    } catch (err) {
      setError(err instanceof ApiError ? err.message : "That did not work.");
    } finally {
      setBusy(false);
    }
  }

  const members = detail?.members ?? [];
  const inHousehold = new Set(members.map((m) => m.user_id));
  const candidates = accounts.filter((a) => !inHousehold.has(a.id));

  return (
    <Modal title={summary.name} onClose={onClose}>
      {dialog}
      <div className="space-y-5">
        {error && <Alert>{error}</Alert>}

        {!detail && <Spinner />}

        {detail && (
          <>
            <div className="grid grid-cols-2 gap-2 text-sm sm:grid-cols-4">
              {(
                [
                  ["Assets", detail.impact.assets],
                  ["Tasks", detail.impact.tasks],
                  ["Readings", detail.impact.readings],
                  ["Files", detail.impact.attachments],
                ] as const
              ).map(([label, value]) => (
                <div key={label} className="rounded-md bg-surface-sunken p-2.5">
                  <div className="text-2xs uppercase tracking-wide text-ink-faint">
                    {label}
                  </div>
                  <div className="tnum tabular-nums text-lg text-ink">
                    {value}
                  </div>
                </div>
              ))}
            </div>

            <div className="space-y-2">
              <SectionTitle count={members.length}>Members</SectionTitle>
              {members.length === 0 && (
                <Notice tone="warn">
                  Nobody is in this household. Until somebody is, it cannot be
                  opened, renamed or deleted by anyone but an administrator.
                </Notice>
              )}
              {members.map((m) => (
                <div
                  key={m.user_id}
                  className="flex flex-wrap items-center justify-between gap-2 rounded-md border border-line-soft px-3 py-2"
                >
                  <div className="min-w-0">
                    <div className="truncate text-sm text-ink">
                      {m.display_name}
                    </div>
                    <div className="truncate text-xs text-ink-faint">
                      {m.email}
                    </div>
                  </div>
                  <div className="flex items-center gap-2">
                    <select
                      className={selectClass + " w-28"}
                      value={m.role}
                      disabled={busy}
                      onChange={(e) =>
                        void run(
                          () =>
                            api.adminSetHouseholdMemberRole(
                              summary.id,
                              m.user_id,
                              e.target.value as Role,
                            ),
                          `${m.display_name} is now ${e.target.value}.`,
                        )
                      }
                    >
                      <option value="owner">owner</option>
                      <option value="admin">admin</option>
                      <option value="member">member</option>
                    </select>
                    <Button
                      size="sm"
                      variant="danger"
                      disabled={busy}
                      onClick={async () => {
                        if (
                          await confirm(
                            "Remove this member?",
                            `${m.display_name} loses access to ${summary.name}. Their own account is not affected.`,
                            "Remove",
                          )
                        ) {
                          void run(
                            () =>
                              api.adminRemoveHouseholdMember(
                                summary.id,
                                m.user_id,
                              ),
                            `${m.display_name} was removed.`,
                          );
                        }
                      }}
                    >
                      Remove
                    </Button>
                  </div>
                </div>
              ))}

              <div className="flex flex-wrap items-end gap-2">
                <div className="min-w-48 flex-1">
                  <Field label="Add an account">
                    <select
                      className={selectClass}
                      value={addUser}
                      onChange={(e) => setAddUser(e.target.value)}
                    >
                      <option value="">Choose an account…</option>
                      {candidates.map((a) => (
                        <option key={a.id} value={a.id}>
                          {a.display_name} ({a.email})
                        </option>
                      ))}
                    </select>
                  </Field>
                </div>
                <select
                  className={selectClass + " w-28"}
                  value={addRole}
                  onChange={(e) => setAddRole(e.target.value as Role)}
                >
                  <option value="owner">owner</option>
                  <option value="admin">admin</option>
                  <option value="member">member</option>
                </select>
                <Button
                  disabled={!addUser || busy}
                  onClick={() =>
                    void run(async () => {
                      await api.adminAddHouseholdMember(summary.id, {
                        user_id: addUser,
                        role: addRole,
                      });
                      setAddUser("");
                    }, "Added to the household.")
                  }
                >
                  Add
                </Button>
              </div>
            </div>

            <div className="space-y-2">
              <SectionTitle>Open this household</SectionTitle>
              <p className="text-sm text-ink-muted">
                Everything above is names and counts. Opening the household lets
                you see its assets and tasks for an hour. The reason you give is
                stored, and the household&rsquo;s own members can see that you
                came in.
              </p>
              <p className="text-sm text-ink-muted">
                It does not let you change who is in the household, delete it,
                export it, or connect an integration. Those outlive the hour, so
                they stay here.
              </p>
              <Field label="Why are you opening it?">
                <input
                  className={inputClass}
                  value={reason}
                  maxLength={500}
                  placeholder="Investigating a reported problem"
                  onChange={(e) => setReason(e.target.value)}
                />
              </Field>
              <Button
                disabled={!reason.trim() || busy}
                onClick={() =>
                  void run(async () => {
                    await api.adminOpenHousehold(summary.id, reason.trim());
                    setReason("");
                  }, `${summary.name} is open for an hour. It appears in your household switcher.`)
                }
              >
                Open for an hour
              </Button>
            </div>

            <div className="space-y-2">
              <SectionTitle tone="danger">Delete this household</SectionTitle>
              <p className="text-sm text-ink-muted">
                Everything in it goes: {detail.impact.assets} assets,{" "}
                {detail.impact.tasks} tasks, {detail.impact.attachments} files.
                This cannot be undone. Type{" "}
                <span className="font-medium text-ink">{summary.name}</span> to
                confirm.
              </p>
              <input
                className={inputClass}
                value={confirmName}
                placeholder={summary.name}
                onChange={(e) => setConfirmName(e.target.value)}
              />
              <Button
                variant="danger"
                disabled={confirmName !== summary.name || busy}
                onClick={async () => {
                  if (
                    await confirm(
                      `Delete ${summary.name}?`,
                      "Every asset, task, reading and file in it is destroyed. Nothing survives, and it cannot be undone.",
                      "Delete for ever",
                    )
                  ) {
                    setBusy(true);
                    try {
                      await api.adminDeleteHousehold(summary.id, confirmName);
                      onDeleted(`${summary.name} was deleted.`);
                    } catch (err) {
                      setError(
                        err instanceof ApiError
                          ? err.message
                          : "Could not delete it.",
                      );
                      setBusy(false);
                    }
                  }
                }}
              >
                Delete this household
              </Button>
            </div>
          </>
        )}
      </div>
    </Modal>
  );
}

/** What administration has done, across every household. */
export function AdminAudit() {
  const [entries, setEntries] = useState<AuditEntry[] | null>(null);
  const [error, setError] = useState("");

  useEffect(() => {
    api
      .adminAudit()
      .then(setEntries)
      .catch((err: unknown) =>
        setError(
          err instanceof ApiError ? err.message : "Could not load the record.",
        ),
      );
  }, []);

  if (error) return <Alert>{error}</Alert>;
  if (!entries) return <Spinner />;

  return (
    <div className="space-y-3">
      <SectionTitle count={entries.length}>
        What administration did
      </SectionTitle>
      {entries.length === 0 ? (
        <Card>
          <p className="text-sm text-ink-muted">
            Nothing yet. Opening a household, changing its membership, or
            deleting one is recorded here.
          </p>
        </Card>
      ) : (
        <Card className="p-0">
          <ul className="divide-y divide-line-soft">
            {entries.map((e, i) => (
              <li key={i} className="px-4 py-2.5 text-sm">
                <div className="flex flex-wrap items-baseline justify-between gap-2">
                  <span className="font-medium text-ink">{e.action}</span>
                  <span className="text-xs text-ink-faint">
                    {when(e.occurred_at)}
                  </span>
                </div>
                <div className="text-xs text-ink-muted">
                  {e.actor_name || "a deleted account"}
                  {typeof e.detail.household_name === "string" &&
                    ` · ${e.detail.household_name}`}
                  {typeof e.detail.reason === "string" &&
                    ` · ${e.detail.reason}`}
                </div>
              </li>
            ))}
          </ul>
        </Card>
      )}
    </div>
  );
}
