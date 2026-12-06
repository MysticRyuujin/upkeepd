import { useCallback, useEffect, useState } from "react";
import {
  ApiError,
  api,
  type Asset,
  type Attachment,
  type TaskCategory,
  type Meter,
  type Occurrence,
  type TaskDetail as TaskDetailData,
} from "./api";
import { Attachments } from "./Attachments";
import {
  Alert,
  BackLink,
  Button,
  Card,
  Field,
  IconButton,
  LinkifiedText,
  List,
  Notice,
  PageHeader,
  Pill,
  SectionTitle,
  formatRelativeDay,
  Spinner,
  inputClass,
  selectClass,
  useConfirm,
} from "./ui";
import { PencilIcon, TrashIcon } from "./icons";
import { OccurrenceActions, useOccurrenceActions } from "./occurrenceActions";
import {
  ScheduleFields,
  buildSchedule,
  describeSchedule,
  draftFromRevision,
  type ScheduleDraft,
} from "./ScheduleForm";

export function TaskDetail({
  householdID,
  taskID,
  onBack,
  onOpenAsset,
}: {
  householdID: string;
  taskID: string;
  onBack: () => void;
  onOpenAsset: (assetID: string) => void;
}) {
  const [data, setData] = useState<TaskDetailData | null>(null);
  const [categories, setCategories] = useState<TaskCategory[]>([]);
  const [assets, setAssets] = useState<Asset[]>([]);
  const [meters, setMeters] = useState<Meter[]>([]);
  const [attachments, setAttachments] = useState<Attachment[]>([]);
  const [error, setError] = useState("");
  const [saved, setSaved] = useState("");
  const [editing, setEditing] = useState(false);
  const { confirm, dialog } = useConfirm();

  const load = useCallback(async () => {
    try {
      const [detail, cats, assetList, meterList, files] = await Promise.all([
        api.task(householdID, taskID),
        api.taskCategories(householdID),
        api.assets(householdID),
        api.meters(householdID),
        api.attachments(householdID),
      ]);
      setData(detail);
      setCategories(cats);
      setAssets(assetList);
      setMeters(meterList);
      setAttachments(files.filter((f) => f.task_id === taskID));
      setError("");
    } catch (err) {
      setError(
        err instanceof ApiError ? err.message : "Could not load that task.",
      );
    }
  }, [householdID, taskID]);

  useEffect(() => {
    void load();
  }, [load]);

  const actions = useOccurrenceActions(load);

  if (!data) {
    return (
      <div className="space-y-4">
        <BackLink onClick={onBack}>Back</BackLink>
        <Alert>{error}</Alert>
        {!error && <Spinner label="Loading the task…" />}
      </div>
    );
  }

  const { task } = data;
  const category = categories.find((c) => c.id === task.task_category_id);
  const asset = assets.find((a) => a.id === task.asset_id);

  // The screen that shows a late chore should be able to clear it. Making the
  // agenda the only place with Done meant opening a task to read the part
  // number, then going back to tick it off.
  const open = data.occurrences.find(
    (occ) => occ.state === "open" || occ.state === "snoozed",
  );
  const openEntry = open
    ? {
        occurrence: open,
        task,
        overdue: new Date(open.due_at) < new Date(),
        actionable: true,
        household_id: householdID,
        ...(category
          ? {
              category: {
                id: category.id,
                name: category.name,
                color: category.color,
              },
            }
          : {}),
        ...(asset ? { asset: { id: asset.id, name: asset.name } } : {}),
      }
    : null;

  return (
    <div className="space-y-5">
      <PageHeader
        back={<BackLink onClick={onBack}>Back</BackLink>}
        title={task.title}
        meta={
          <span className="flex flex-wrap items-center gap-2">
            <span>
              {describeSchedule(data.schedule, data.meter_conditions, meters)}
            </span>
            {task.archived_at && <Pill tone="neutral">Archived</Pill>}
          </span>
        }
        actions={
          <>
            {openEntry && !editing && (
              <OccurrenceActions
                entry={openEntry}
                busy={actions.busy}
                onComplete={actions.complete}
                onSnooze={actions.startSnooze}
                onSkip={actions.skip}
              />
            )}
            <Button
              variant="secondary"
              size="sm"
              onClick={() => setEditing((v) => !v)}
            >
              {editing ? (
                "Cancel"
              ) : (
                <>
                  <PencilIcon size={15} />
                  Edit
                </>
              )}
            </Button>
            <IconButton
              icon={<TrashIcon size={16} />}
              label="Delete this task"
              size="sm"
              variant="danger"
              onClick={async () => {
                if (
                  !(await confirm(
                    "Delete this task?",
                    `"${task.title}" and its history will be removed. This cannot be undone.`,
                  ))
                ) {
                  return;
                }
                try {
                  await api.deleteTask(householdID, task.id);
                  onBack();
                } catch (err) {
                  setError(
                    err instanceof ApiError ? err.message : "Delete failed.",
                  );
                }
              }}
            />
          </>
        }
      />

      <Alert>{error || actions.error}</Alert>
      {saved && <Notice tone="success">{saved}</Notice>}

      {editing ? (
        <EditTask
          householdID={householdID}
          data={data}
          categories={categories}
          assets={assets}
          meters={meters}
          onCancel={() => setEditing(false)}
          onSaved={async (message) => {
            setEditing(false);
            setSaved(message);
            setTimeout(() => setSaved(""), 4000);
            await load();
          }}
        />
      ) : (
        <>
          <Card>
            {task.notes ? (
              <p className="max-w-prose text-sm leading-relaxed whitespace-pre-wrap text-ink-muted">
                <LinkifiedText text={task.notes} />
              </p>
            ) : (
              <p className="text-sm text-ink-faint">
                No notes. Edit the task to record the part number, the supplier,
                or where the tools live.
              </p>
            )}

            <dl className="mt-5 grid gap-x-6 gap-y-4 border-t border-line-soft pt-5 text-sm sm:grid-cols-2 lg:grid-cols-3">
              <Detail label="Last completed">
                {data.last_completion ? (
                  <span
                    title={new Date(
                      data.last_completion.performed_at,
                    ).toLocaleString()}
                  >
                    {formatRelativeDay(data.last_completion.performed_at)}
                  </span>
                ) : (
                  <span className="text-ink-faint">Never</span>
                )}
              </Detail>
              <Detail label="Schedule">
                {describeSchedule(data.schedule, data.meter_conditions, meters)}
              </Detail>
              <Detail label="Category">
                {category ? (
                  <span className="inline-flex items-center gap-2">
                    <span
                      aria-hidden="true"
                      className="size-2 rounded-full bg-line-strong ring-1 ring-inset ring-ink/10"
                      style={
                        category.color
                          ? { backgroundColor: category.color }
                          : undefined
                      }
                    />
                    {category.name}
                  </span>
                ) : (
                  <span className="text-ink-faint">None</span>
                )}
              </Detail>
              <Detail label="Applies to">
                {asset ? (
                  <button
                    type="button"
                    className="rounded-sm text-left text-accent underline decoration-accent/35 underline-offset-2 hover:decoration-accent"
                    onClick={() => onOpenAsset(asset.id)}
                  >
                    {asset.name}
                  </button>
                ) : (
                  <span className="text-ink-faint">Nothing in particular</span>
                )}
              </Detail>
              <Detail label="Snooze default">
                {task.snooze_default_days
                  ? `${task.snooze_default_days} ${task.snooze_default_days === 1 ? "day" : "days"}`
                  : "1 day (instance default)"}
              </Detail>
              {data.schedule && (
                <Detail label="Timezone">{data.schedule.timezone}</Detail>
              )}
            </dl>
          </Card>

          <Attachments
            householdID={householdID}
            owner={{ taskID: task.id }}
            attachments={attachments}
            title="Files and links"
            emptyHint="Receipts, photos of the work, a quote, or a link to the manual."
            onChanged={load}
            onError={setError}
          />

          <Occurrences occurrences={data.occurrences} />
        </>
      )}

      {dialog}
      {actions.dialog}
    </div>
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

function EditTask({
  householdID,
  data,
  categories,
  assets,
  meters,
  onCancel,
  onSaved,
}: {
  householdID: string;
  data: TaskDetailData;
  categories: TaskCategory[];
  assets: Asset[];
  meters: Meter[];
  onCancel: () => void;
  onSaved: (message: string) => void;
}) {
  const { task } = data;
  const [title, setTitle] = useState(task.title);
  const [notes, setNotes] = useState(task.notes ?? "");
  const [categoryID, setCategoryID] = useState(task.task_category_id ?? "");
  const [assetID, setAssetID] = useState(task.asset_id ?? "");
  const [snoozeDays, setSnoozeDays] = useState(
    task.snooze_default_days ? String(task.snooze_default_days) : "",
  );
  const [archived, setArchived] = useState(Boolean(task.archived_at));
  const [draft, setDraft] = useState<ScheduleDraft>(() =>
    draftFromRevision(data.schedule, data.meter_conditions),
  );
  const [changeSchedule, setChangeSchedule] = useState(false);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const availableMeters = meters.filter((meter) => meter.asset_id === assetID);

  function changeAsset(nextAssetID: string) {
    setAssetID(nextAssetID);
    if (
      !meters.some(
        (meter) => meter.id === draft.meterID && meter.asset_id === nextAssetID,
      )
    ) {
      setDraft({ ...draft, meterID: "" });
    }
  }

  async function submit(e: React.FormEvent) {
    e.preventDefault();
    setBusy(true);
    setError("");
    try {
      await api.updateTask(householdID, task.id, {
        title,
        notes: notes.trim() === "" ? null : notes,
        task_category_id: categoryID || null,
        asset_id: assetID || null,
        archived,
        snooze_default_days:
          snoozeDays.trim() === "" ? null : Number(snoozeDays),
      });

      // Rescheduling re-projects every future occurrence, so it is a separate
      // call behind a separate switch: renaming a chore should not silently
      // move when it is next due.
      if (changeSchedule) {
        await api.reschedule(householdID, task.id, buildSchedule(draft));
        onSaved("Saved, and future occurrences were re-projected.");
        return;
      }
      onSaved("Saved.");
    } catch (err) {
      setError(err instanceof ApiError ? err.message : "Could not save.");
    } finally {
      setBusy(false);
    }
  }

  return (
    <Card>
      <form onSubmit={submit} className="space-y-4">
        <Alert>{error}</Alert>

        <Field label="Title">
          <input
            className={inputClass}
            required
            autoFocus
            value={title}
            onChange={(e) => setTitle(e.target.value)}
          />
        </Field>

        <Field label="Notes">
          <textarea
            className={inputClass}
            rows={3}
            value={notes}
            onChange={(e) => setNotes(e.target.value)}
          />
        </Field>

        <div className="grid gap-4 sm:grid-cols-2">
          <Field label="Category">
            <select
              className={selectClass}
              value={categoryID}
              onChange={(e) => setCategoryID(e.target.value)}
            >
              <option value="">None</option>
              {categories.map((c) => (
                <option key={c.id} value={c.id}>
                  {c.name}
                </option>
              ))}
            </select>
          </Field>

          <Field label="Applies to">
            <select
              className={selectClass}
              value={assetID}
              onChange={(e) => changeAsset(e.target.value)}
            >
              <option value="">Nothing in particular</option>
              {assets.map((a) => (
                <option key={a.id} value={a.id}>
                  {a.name}
                </option>
              ))}
            </select>
          </Field>
        </div>

        <Field
          label="Snooze this task by"
          hint="Days the Snooze button moves it. Leave empty to use one day."
        >
          <input
            className={inputClass}
            type="number"
            min={1}
            max={365}
            placeholder="1"
            value={snoozeDays}
            onChange={(e) => setSnoozeDays(e.target.value)}
          />
        </Field>

        <label className="flex items-center gap-2 text-sm">
          <input
            type="checkbox"
            checked={archived}
            onChange={(e) => setArchived(e.target.checked)}
          />
          Archived, so it stops appearing on the agenda
        </label>

        <div className="border-t border-line-soft pt-4">
          <label className="flex items-center gap-2 text-sm font-medium">
            <input
              type="checkbox"
              checked={changeSchedule}
              onChange={(e) => setChangeSchedule(e.target.checked)}
            />
            Change the schedule
          </label>
          <p className="mt-1 text-xs text-ink-faint">
            This replaces every occurrence that has not happened yet.
          </p>

          {changeSchedule && (
            <div className="mt-4">
              <ScheduleFields
                draft={draft}
                meters={availableMeters}
                meterOwnerSelected={Boolean(assetID)}
                householdID={householdID}
                onChange={setDraft}
              />
            </div>
          )}
        </div>

        <div className="flex gap-2">
          <Button
            type="submit"
            disabled={
              busy ||
              (changeSchedule && draft.kind === "meter" && !draft.meterID)
            }
          >
            {busy ? "Saving…" : "Save"}
          </Button>
          <Button type="button" variant="secondary" onClick={onCancel}>
            Cancel
          </Button>
        </div>
      </form>
    </Card>
  );
}

function Occurrences({ occurrences }: { occurrences: Occurrence[] }) {
  if (occurrences.length === 0) return null;
  return (
    <section className="space-y-2.5">
      <SectionTitle count={occurrences.length}>Occurrences</SectionTitle>
      <List>
        {occurrences.map((occ) => (
          <li
            key={occ.id}
            className="flex items-center justify-between gap-3 px-4 py-2.5 text-sm"
          >
            <span className="tnum tabular-nums text-ink">
              {occ.all_day
                ? new Date(occ.due_at).toLocaleDateString(undefined, {
                    weekday: "short",
                    day: "numeric",
                    month: "short",
                    year: "numeric",
                    timeZone: occ.due_timezone,
                  })
                : new Date(occ.due_at).toLocaleString(undefined, {
                    weekday: "short",
                    day: "numeric",
                    month: "short",
                    year: "numeric",
                    hour: "numeric",
                    minute: "2-digit",
                    timeZone: occ.due_timezone,
                  })}
            </span>
            <StateBadge state={occ.state} />
          </li>
        ))}
      </List>
    </section>
  );
}

/** The state a person would say out loud, not the column value. "superseded"
 *  is a scheduler word; "replaced" is what happened. */
const stateLabels: Record<string, string> = {
  planned: "Planned",
  open: "Open",
  snoozed: "Snoozed",
  completed: "Done",
  skipped: "Skipped",
  cancelled: "Cancelled",
  superseded: "Replaced",
};

function StateBadge({ state }: { state: Occurrence["state"] }) {
  const tones: Record<string, "neutral" | "accent" | "success" | "warn"> = {
    completed: "success",
    skipped: "neutral",
    snoozed: "warn",
    cancelled: "neutral",
    superseded: "neutral",
  };
  return (
    <Pill tone={tones[state] ?? "accent"}>{stateLabels[state] ?? state}</Pill>
  );
}
