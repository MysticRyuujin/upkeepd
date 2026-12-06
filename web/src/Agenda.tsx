import { useCallback, useEffect, useState } from "react";
import {
  ApiError,
  api,
  type AgendaEntry,
  type GlobalAgenda,
  type UnscheduledAgendaEntry,
} from "./api";
import {
  Alert,
  Button,
  Dot,
  Empty,
  List,
  PageHeader,
  SectionTitle,
  Segmented,
  Spinner,
  cx,
} from "./ui";
import { CalendarIcon, CheckIcon, ChevronRightIcon } from "./icons";
import {
  AgendaFilters,
  applyFilter,
  applyUnscheduledFilter,
  isFiltered,
  type AgendaFilter,
} from "./AgendaFilters";
import { OccurrenceActions, useOccurrenceActions } from "./occurrenceActions";

/** Groups the agenda the way people actually think about chores: what is late,
 *  what is today, and what is coming. A flat date-sorted list buries the
 *  overdue items among next month's. */
type Bucket = "overdue" | "today" | "soon" | "later";

/** One control for "which of these do I want to see". Overdue used to be a
 *  separate toggle on its own row, which read as a second, unrelated filter
 *  bar sitting above the first. */
type AgendaScope = "all" | "overdue" | "dated" | "unscheduled";

function bucketOf(entry: AgendaEntry, now: Date): Bucket {
  if (entry.overdue) return "overdue";
  const due = new Date(entry.occurrence.due_at);
  const endOfToday = new Date(now);
  endOfToday.setHours(23, 59, 59, 999);
  if (due <= endOfToday) return "today";
  const week = new Date(now);
  week.setDate(week.getDate() + 7);
  return due <= week ? "soon" : "later";
}

const bucketLabels: Record<Bucket, string> = {
  overdue: "Overdue",
  today: "Today",
  soon: "This week",
  later: "Later",
};

/** One agenda for everything.
 *
 * It spans every household rather than one, because a household is who you
 * share with and not where a thing is. Locations are assets, so "just the
 * cabin" is a filter here rather than a different workspace to switch into.
 */
export function Agenda({
  filter,
  onFilterChange,
  onOpenTask,
  onOpenCalendar,
}: {
  filter: AgendaFilter;
  onFilterChange: (next: AgendaFilter) => void;
  onOpenTask: (householdID: string, taskID: string) => void;
  onOpenCalendar?: () => void;
}) {
  const [data, setData] = useState<GlobalAgenda | null>(null);
  const [loadError, setLoadError] = useState("");
  const [scope, setScope] = useState<AgendaScope>("all");

  const load = useCallback(async () => {
    try {
      setData(await api.globalAgenda(90, filter.includeCompleted));
      setLoadError("");
    } catch (err) {
      setLoadError(
        err instanceof ApiError ? err.message : "Could not load the agenda.",
      );
    }
    // Completed occurrences are fetched rather than filtered out, so the
    // toggle has to reload rather than narrow what is already here.
  }, [filter.includeCompleted]);

  useEffect(() => {
    void load();
  }, [load]);

  const actions = useOccurrenceActions(load);

  if (!data) {
    return (
      <div className="space-y-4">
        <PageHeader title="Agenda" />
        <Alert>{loadError}</Alert>
        {!loadError && <Spinner label="Loading the agenda…" />}
      </div>
    );
  }

  const dated = applyFilter(data.entries, filter);
  const unscheduled = applyUnscheduledFilter(data.unscheduled ?? [], filter);
  const overdueEntries = dated.filter((entry) => entry.overdue);

  const visible =
    scope === "unscheduled" ? [] : scope === "overdue" ? overdueEntries : dated;
  const visibleUnscheduled = scope === "all" ? unscheduled : [];
  const now = new Date();

  const grouped = new Map<Bucket, AgendaEntry[]>();
  for (const entry of visible) {
    const bucket = bucketOf(entry, now);
    grouped.set(bucket, [...(grouped.get(bucket) ?? []), entry]);
  }

  const order: Bucket[] = ["overdue", "today", "soon", "later"];
  const dueToday = dated.filter(
    (entry) => !entry.overdue && bucketOf(entry, now) === "today",
  ).length;

  const showHousehold = data.households.length > 1;
  const nothingVisible =
    visible.length === 0 && visibleUnscheduled.length === 0;

  return (
    <div className="space-y-5">
      <PageHeader
        title="Agenda"
        meta={
          <AgendaSummary overdue={overdueEntries.length} today={dueToday} />
        }
        actions={
          onOpenCalendar && (
            <Button variant="secondary" size="sm" onClick={onOpenCalendar}>
              <CalendarIcon size={15} />
              Month view
            </Button>
          )
        }
      />

      <Alert>{loadError || actions.error}</Alert>

      <AgendaFilters
        data={data}
        filter={filter}
        onChange={onFilterChange}
        trailing={
          <Segmented
            label="Which chores to show"
            value={scope}
            onChange={setScope}
            options={[
              {
                value: "all",
                label: "All",
                count: dated.length + unscheduled.length,
              },
              ...(overdueEntries.length > 0
                ? [
                    {
                      value: "overdue" as const,
                      label: "Overdue",
                      count: overdueEntries.length,
                    },
                  ]
                : []),
              { value: "dated", label: "Dated", count: dated.length },
              {
                value: "unscheduled",
                label: "No date",
                count: unscheduled.length,
              },
            ]}
          />
        }
      />

      {nothingVisible &&
        (scope === "overdue" ? (
          <Empty
            title="Nothing is late"
            hint="Everything with a due date is still ahead of you."
            action={
              <Button variant="secondary" onClick={() => setScope("all")}>
                Show everything
              </Button>
            }
          />
        ) : scope === "unscheduled" ? (
          <Empty
            title="No tasks without due dates"
            hint="Tasks with no schedule wait here until you give them one."
            action={
              <Button variant="secondary" onClick={() => setScope("all")}>
                Show everything
              </Button>
            }
          />
        ) : isFiltered(filter) ? (
          <Empty
            title="Nothing matches that"
            hint="Clear the filter to see the rest of the agenda."
          />
        ) : (
          <Empty
            title="Nothing due"
            hint="Add a task and it will show up here when it comes round."
          />
        ))}

      {order.map((bucket) => {
        const items = grouped.get(bucket);
        if (!items?.length) return null;
        return (
          <section key={bucket} className="space-y-2.5">
            <SectionTitle
              count={items.length}
              tone={bucket === "overdue" ? "danger" : "neutral"}
            >
              {bucketLabels[bucket]}
            </SectionTitle>

            <List>
              {items.map((entry) => (
                <EntryRow
                  key={entry.occurrence.id}
                  entry={entry}
                  showHousehold={showHousehold}
                  onOpen={() => onOpenTask(entry.household_id, entry.task.id)}
                  due={<DueLabel entry={entry} />}
                  // A done chore is shown for context, not to be acted on.
                  // Offering Complete and Skip beside one invites both.
                  actions={
                    entry.occurrence.state === "completed" ? (
                      <span className="inline-flex items-center gap-1 text-xs font-medium text-success">
                        <CheckIcon size={14} />
                        Done
                      </span>
                    ) : (
                      <OccurrenceActions
                        entry={entry}
                        busy={actions.busy}
                        onComplete={actions.complete}
                        onSnooze={actions.startSnooze}
                        onSkip={actions.skip}
                      />
                    )
                  }
                />
              ))}
            </List>
          </section>
        );
      })}

      {visibleUnscheduled.length > 0 && (
        <section className="space-y-2.5">
          <SectionTitle count={visibleUnscheduled.length}>
            No due date
          </SectionTitle>
          <List>
            {visibleUnscheduled.map((entry) => (
              <EntryRow
                key={entry.task.id}
                entry={entry}
                showHousehold={showHousehold}
                onOpen={() => onOpenTask(entry.household_id, entry.task.id)}
                due={<span className="text-ink-faint">No due date</span>}
              />
            ))}
          </List>
        </section>
      )}

      {actions.dialog}
    </div>
  );
}

/** The one line the agenda exists to answer, before any of the rows. */
function AgendaSummary({ overdue, today }: { overdue: number; today: number }) {
  if (overdue === 0 && today === 0) return <>Nothing needs you today.</>;
  return (
    <span className="tnum tabular-nums">
      {overdue > 0 && (
        <span className="font-medium text-danger">{overdue} overdue</span>
      )}
      {overdue > 0 && today > 0 && <span className="text-ink-faint"> · </span>}
      {today > 0 && <>{today} due today</>}
    </span>
  );
}

/** One row of the ledger: what it is, where it lives, when it is due, and the
 *  three things you can do to it. The whole row opens the task; the actions
 *  stop the click, so the fast path and the detour do not fight. */
function EntryRow({
  entry,
  showHousehold,
  onOpen,
  due,
  actions,
}: {
  entry: AgendaEntry | UnscheduledAgendaEntry;
  showHousehold: boolean;
  onOpen: () => void;
  due: React.ReactNode;
  actions?: React.ReactNode;
}) {
  return (
    <li className="group relative transition-colors duration-150 hover:bg-surface-hover">
      <div className="flex items-center gap-3 px-3 py-2.5 sm:px-4">
        <button
          type="button"
          onClick={onOpen}
          className="flex min-w-0 flex-1 items-start gap-2.5 text-left focus:outline-none"
        >
          {/* The whole row is the target; the ring is drawn on the row so it
              does not cut across the actions sitting beside it. */}
          <span
            aria-hidden="true"
            className="absolute inset-0 rounded-none group-focus-within:ring-2 group-focus-within:ring-accent group-focus-within:ring-inset"
          />
          <span className="mt-1.5">
            <Dot color={entry.category?.color} />
          </span>
          <span className="min-w-0">
            <span
              className={cx(
                "block truncate text-sm font-medium",
                "occurrence" in entry && entry.occurrence.state === "completed"
                  ? "text-ink-muted line-through decoration-ink-faint/60"
                  : "text-ink",
              )}
            >
              {entry.task.title}
            </span>
            <Context entry={entry} showHousehold={showHousehold} />
            {entry.task.notes && (
              <span className="mt-0.5 block truncate text-xs text-ink-faint">
                {entry.task.notes}
              </span>
            )}
          </span>
        </button>

        <div className="flex shrink-0 items-center gap-1 sm:gap-3">
          <span className="tnum hidden tabular-nums text-xs whitespace-nowrap text-ink-muted sm:block">
            {due}
          </span>
          {actions ?? (
            <ChevronRightIcon
              size={16}
              className="text-ink-faint/60 transition-colors group-hover:text-ink-faint"
            />
          )}
        </div>
      </div>

      {/* On a phone the date moves under the title rather than competing with
          the actions for a 360px row. */}
      <p className="tnum -mt-1 pb-2.5 pl-8.5 text-xs tabular-nums text-ink-muted sm:hidden">
        {due}
      </p>
    </li>
  );
}

/** Context says where a chore belongs, which is what the old
 *  household-switching model hid. */
export function Context({
  entry,
  showHousehold,
}: {
  entry: AgendaEntry | UnscheduledAgendaEntry;
  showHousehold: boolean;
}) {
  const parts = [
    entry.location?.name,
    entry.asset && entry.asset.name !== entry.location?.name
      ? entry.asset.name
      : null,
    showHousehold ? entry.household_name : null,
  ].filter(Boolean);

  if (parts.length === 0) return null;
  return (
    <span className="mt-0.5 block truncate text-xs text-ink-faint">
      {parts.join(" · ")}
    </span>
  );
}

function DueLabel({ entry }: { entry: AgendaEntry }) {
  const due = new Date(entry.occurrence.due_at);
  const formatted = entry.occurrence.all_day
    ? due.toLocaleDateString(undefined, {
        weekday: "short",
        day: "numeric",
        month: "short",
        timeZone: entry.occurrence.due_timezone,
      })
    : due.toLocaleString(undefined, {
        weekday: "short",
        day: "numeric",
        month: "short",
        hour: "numeric",
        minute: "2-digit",
        timeZone: entry.occurrence.due_timezone,
      });

  if (entry.occurrence.state === "snoozed" && entry.occurrence.snoozed_until) {
    const until = new Date(entry.occurrence.snoozed_until);
    return (
      <span className="text-ink-faint">
        Snoozed to{" "}
        {until.toLocaleDateString(undefined, {
          day: "numeric",
          month: "short",
        })}
      </span>
    );
  }
  if (entry.overdue) {
    return <span className={cx("font-medium text-danger")}>{formatted}</span>;
  }
  return <>{formatted}</>;
}
