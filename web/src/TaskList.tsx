import { useCallback, useEffect, useMemo, useState } from "react";
import {
  ApiError,
  api,
  type Asset,
  type TaskCategory,
  type Meter,
  type Task,
} from "./api";
import {
  Alert,
  Button,
  Card,
  Dot,
  Empty,
  Field,
  List,
  PageHeader,
  SectionTitle,
  Spinner,
  cx,
  inputClass,
  selectClass,
} from "./ui";
import { ChevronRightIcon, PlusIcon, SearchIcon } from "./icons";
import {
  ScheduleFields,
  buildSchedule,
  emptyDraft,
  type ScheduleDraft,
} from "./ScheduleForm";

export function TaskList({
  householdID,
  scope,
  onOpenTask,
  onManageCategories,
}: {
  householdID: string;
  /** Which household these tasks belong to. Rendered under the heading it
   *  qualifies rather than in the nav, because it is the subject of the
   *  screen and not a way to move between screens. */
  scope?: React.ReactNode;
  onOpenTask: (taskID: string) => void;
  onManageCategories: () => void;
}) {
  const [tasks, setTasks] = useState<Task[] | null>(null);
  const [categories, setCategories] = useState<TaskCategory[]>([]);
  const [assets, setAssets] = useState<Asset[]>([]);
  const [meters, setMeters] = useState<Meter[]>([]);
  const [error, setError] = useState("");
  const [adding, setAdding] = useState(false);
  const [filter, setFilter] = useState("");

  const load = useCallback(async () => {
    try {
      const [t, c, a, m] = await Promise.all([
        api.tasks(householdID),
        api.taskCategories(householdID),
        api.assets(householdID),
        api.meters(householdID),
      ]);
      setTasks(t);
      setCategories(c);
      setAssets(a);
      setMeters(m);
      setError("");
    } catch (err) {
      setError(err instanceof ApiError ? err.message : "Could not load tasks.");
    }
  }, [householdID]);

  useEffect(() => {
    void load();
  }, [load]);

  const needle = filter.trim().toLowerCase();
  const visible = useMemo(() => {
    if (!tasks) return [];
    if (!needle) return tasks;
    return tasks.filter(
      (t) =>
        t.title.toLowerCase().includes(needle) ||
        (t.notes ?? "").toLowerCase().includes(needle),
    );
  }, [tasks, needle]);

  /* Grouped by category rather than flat and alphabetical. A list of forty
     chores sorted by title is a phone book: everything is findable and nothing
     is legible. The groups are the household's own words for its work. */
  const groups = useMemo(() => {
    const byCategory = new Map<string | null, Task[]>();
    for (const task of visible) {
      const key = task.task_category_id ?? null;
      byCategory.set(key, [...(byCategory.get(key) ?? []), task]);
    }
    const ordered = categories
      .filter((c) => byCategory.has(c.id))
      .map((c) => ({
        id: c.id,
        name: c.name,
        color: c.color,
        tasks: byCategory.get(c.id)!,
      }));
    const uncategorised = byCategory.get(null);
    return uncategorised
      ? [
          ...ordered,
          {
            id: null,
            name: "Uncategorised",
            color: null,
            tasks: uncategorised,
          },
        ]
      : ordered;
  }, [visible, categories]);

  if (!tasks) {
    return (
      <div className="space-y-4">
        <PageHeader title="Tasks" />
        <Alert>{error}</Alert>
        {!error && <Spinner label="Loading tasks…" />}
      </div>
    );
  }

  return (
    <div className="space-y-5">
      <PageHeader
        title="Tasks"
        count={tasks.length}
        meta={
          <span className="flex flex-wrap items-center gap-x-3 gap-y-2">
            <span>Every standing job here, whether or not it is due.</span>
            {scope}
          </span>
        }
        actions={
          <>
            <Button variant="ghost" size="sm" onClick={onManageCategories}>
              Categories
            </Button>
            <Button size="sm" onClick={() => setAdding((v) => !v)}>
              {adding ? (
                "Cancel"
              ) : (
                <>
                  <PlusIcon size={15} />
                  New task
                </>
              )}
            </Button>
          </>
        }
      />

      <Alert>{error}</Alert>

      {adding && (
        <NewTask
          householdID={householdID}
          categories={categories}
          assets={assets}
          meters={meters}
          onCreated={() => {
            setAdding(false);
            void load();
          }}
        />
      )}

      {tasks.length > 6 && (
        <div className="relative">
          <SearchIcon
            size={16}
            className="pointer-events-none absolute top-1/2 left-3 -translate-y-1/2 text-ink-faint"
          />
          <input
            className={cx(inputClass, "pl-9")}
            type="search"
            placeholder="Search tasks and notes"
            value={filter}
            onChange={(e) => setFilter(e.target.value)}
            aria-label="Search tasks"
          />
        </div>
      )}

      {tasks.length === 0 && !adding && (
        <Empty
          title="No tasks yet"
          hint="A task is a job that comes back: a filter to change, a bill to pay, a dog to worm."
          action={
            <Button onClick={() => setAdding(true)}>Add the first task</Button>
          }
        />
      )}

      {tasks.length > 0 && visible.length === 0 && (
        <Empty
          title="Nothing matches that"
          hint={`No task mentions "${filter.trim()}".`}
          action={
            <Button variant="secondary" onClick={() => setFilter("")}>
              Clear the search
            </Button>
          }
        />
      )}

      {groups.map((group) => (
        <section key={group.id ?? "none"} className="space-y-2.5">
          <SectionTitle count={group.tasks.length}>{group.name}</SectionTitle>
          <List>
            {group.tasks.map((task) => {
              const asset = assets.find((a) => a.id === task.asset_id);
              return (
                <li key={task.id}>
                  <button
                    type="button"
                    onClick={() => onOpenTask(task.id)}
                    className="group flex w-full items-center gap-3 px-3 py-2.5 text-left transition-colors duration-150 hover:bg-surface-hover sm:px-4"
                  >
                    <span className="mt-0.5 self-start pt-1">
                      <Dot color={group.color} />
                    </span>
                    <span className="min-w-0 flex-1">
                      <span className="block truncate text-sm font-medium text-ink">
                        {task.title}
                      </span>
                      {task.notes && (
                        <span className="mt-0.5 block truncate text-xs text-ink-faint">
                          {task.notes}
                        </span>
                      )}
                    </span>
                    {asset && (
                      <span className="hidden max-w-[12rem] truncate text-xs text-ink-muted sm:block">
                        {asset.name}
                      </span>
                    )}
                    <ChevronRightIcon
                      size={16}
                      className="shrink-0 text-ink-faint/60 transition-colors group-hover:text-ink-faint"
                    />
                  </button>
                </li>
              );
            })}
          </List>
        </section>
      ))}
    </div>
  );
}

function NewTask({
  householdID,
  categories,
  assets,
  meters,
  onCreated,
}: {
  householdID: string;
  categories: TaskCategory[];
  assets: Asset[];
  meters: Meter[];
  onCreated: () => void;
}) {
  const [title, setTitle] = useState("");
  const [notes, setNotes] = useState("");
  const [categoryID, setCategoryID] = useState("");
  const [assetID, setAssetID] = useState("");
  const [draft, setDraft] = useState<ScheduleDraft>(emptyDraft);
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
      await api.createTask(householdID, {
        title,
        schedule: buildSchedule(draft),
        ...(notes.trim() ? { notes } : {}),
        ...(categoryID ? { task_category_id: categoryID } : {}),
        ...(assetID ? { asset_id: assetID } : {}),
      });
      onCreated();
    } catch (err) {
      setError(
        err instanceof ApiError ? err.message : "Could not create the task.",
      );
    } finally {
      setBusy(false);
    }
  }

  return (
    <Card>
      <form onSubmit={submit} className="space-y-4">
        <h2 className="text-base font-semibold text-ink">New task</h2>
        <Alert>{error}</Alert>

        <Field label="Title">
          <input
            className={inputClass}
            required
            autoFocus
            placeholder="Change the oil"
            value={title}
            onChange={(e) => setTitle(e.target.value)}
          />
        </Field>

        <Field label="Notes">
          <textarea
            className={inputClass}
            rows={2}
            placeholder="Filter part number, where the tools live"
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

        <ScheduleFields
          draft={draft}
          meters={availableMeters}
          meterOwnerSelected={Boolean(assetID)}
          householdID={householdID}
          onChange={setDraft}
        />

        <div className="flex justify-end border-t border-line-soft pt-4">
          <Button
            type="submit"
            disabled={busy || (draft.kind === "meter" && !draft.meterID)}
          >
            {busy ? "Creating…" : "Create task"}
          </Button>
        </div>
      </form>
    </Card>
  );
}
