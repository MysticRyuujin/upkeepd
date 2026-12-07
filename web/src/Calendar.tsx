import { useCallback, useEffect, useMemo, useState } from "react";
import { ApiError, api, type AgendaEntry, type GlobalAgenda } from "./api";
import {
  Alert,
  Dot,
  IconButton,
  List,
  PageHeader,
  Pill,
  SectionTitle,
  Spinner,
  cx,
} from "./ui";
import { CheckIcon, ChevronLeftIcon, ChevronRightIcon } from "./icons";
import { AgendaFilters, applyFilter, type AgendaFilter } from "./AgendaFilters";
import { Context } from "./Agenda";
import { OccurrenceActions, useOccurrenceActions } from "./occurrenceActions";
import { occurrenceDayKey } from "./occurrenceDates";

/** A month of chores.
 *
 * Deliberately a view and not a second place to create things: Upkeepd's whole
 * argument is that a chore is not an appointment. What a grid is good for is
 * the question the list cannot answer, "what does October look like", and for
 * seeing a week that is quietly overloaded before you get to it.
 *
 * A day cell shows the work rather than a row of anonymous dots: the first few
 * titles, color-coded by category, so the month is readable without clicking
 * into each day. Everything is actionable here for the same reason it is on
 * the agenda; a calendar you cannot tick things off in is a poster.
 *
 * On a wide screen the chosen day sits beside the grid rather than under it,
 * because a month squeezed into a phone column truncates every title it has
 * and then hides the day you clicked below the fold.
 */
export function Calendar({
  filter,
  onFilterChange,
  onOpenTask,
}: {
  filter: AgendaFilter;
  onFilterChange: (next: AgendaFilter) => void;
  onOpenTask: (householdID: string, taskID: string) => void;
}) {
  const [data, setData] = useState<GlobalAgenda | null>(null);
  const [loadError, setLoadError] = useState("");
  const [month, setMonth] = useState(() => startOfMonth(new Date()));
  const [selected, setSelected] = useState<string>(() => dayKey(new Date()));
  // Read once, like the two above. Reading the clock during render makes the
  // same state produce different output on every pass.
  const [mountedAt] = useState(() => Date.now());

  const load = useCallback(async () => {
    try {
      setData(await api.globalAgenda(agendaDays, filter.includeCompleted));
      setLoadError("");
    } catch (err) {
      setLoadError(
        err instanceof ApiError ? err.message : "Could not load the calendar.",
      );
    }
    // Completed occurrences are fetched rather than filtered out, so the
    // toggle has to reload rather than narrow what is already here.
  }, [filter.includeCompleted]);

  useEffect(() => {
    void load();
  }, [load]);

  const actions = useOccurrenceActions(load);

  const visible = useMemo(
    () => (data ? applyFilter(data.entries, filter) : []),
    [data, filter],
  );

  const byDay = useMemo(() => {
    const map = new Map<string, AgendaEntry[]>();
    for (const entry of visible) {
      const key = occurrenceDayKey(entry);
      map.set(key, [...(map.get(key) ?? []), entry]);
    }
    return map;
  }, [visible]);

  if (!data) {
    return (
      <div className="space-y-4">
        <PageHeader title="Calendar" />
        <Alert>{loadError}</Alert>
        {!loadError && <Spinner label="Loading the calendar…" />}
      </div>
    );
  }

  const weeks = buildGrid(month);
  const today = dayKey(new Date(mountedAt));
  const selectedEntries = byDay.get(selected) ?? [];

  // The last month the loaded window actually covers.
  const horizon = startOfMonth(
    new Date(mountedAt + agendaDays * 24 * 60 * 60 * 1000),
  );
  const withinRange = month < horizon;
  const projected =
    month <
    startOfMonth(new Date(mountedAt + projectionDays * 24 * 60 * 60 * 1000));

  const inMonthCount = weeks
    .filter((d) => d.getMonth() === month.getMonth())
    .reduce((n, d) => n + (byDay.get(dayKey(d))?.length ?? 0), 0);

  return (
    <div className="space-y-5">
      <PageHeader
        title={`${month.toLocaleDateString(undefined, { month: "long" })} ${month.getFullYear()}`}
        meta={
          `${inMonthCount} ${inMonthCount === 1 ? "chore" : "chores"} this month` +
          (projected
            ? ""
            : ". Repeating chores are scheduled about six months ahead.")
        }
        actions={
          <div className="flex items-center gap-1">
            <IconButton
              icon={<ChevronLeftIcon size={18} />}
              label="Previous month"
              size="sm"
              variant="secondary"
              onClick={() => setMonth(addMonths(month, -1))}
            />
            <button
              type="button"
              onClick={() => {
                setMonth(startOfMonth(new Date()));
                setSelected(today);
              }}
              className="ui-btn h-8 rounded-md border border-line-strong/60 bg-surface px-3 text-xs font-medium text-ink shadow-e1 transition-colors hover:bg-surface-hover"
            >
              Today
            </button>
            <IconButton
              icon={<ChevronRightIcon size={18} />}
              label="Next month"
              size="sm"
              variant="secondary"
              disabled={!withinRange}
              title={
                withinRange
                  ? "Next month"
                  : "The agenda is loaded a year ahead, so there is nothing further to show."
              }
              onClick={() => setMonth(addMonths(month, 1))}
            />
          </div>
        }
      />

      <Alert>{loadError || actions.error}</Alert>

      <AgendaFilters
        data={data}
        filter={filter}
        onChange={onFilterChange}
        showOverdueToggle
      />

      <div className="grid gap-5 lg:grid-cols-[minmax(0,1fr)_22rem] lg:items-start">
        <div className="overflow-hidden rounded-lg border border-line bg-surface shadow-e1">
          <div className="grid grid-cols-7 border-b border-line bg-surface-sunken">
            {weekdayLabels().map((label, i) => (
              <div
                key={i}
                className="py-2 text-center text-2xs font-semibold uppercase tracking-[0.09em] text-ink-faint"
              >
                {label}
              </div>
            ))}
          </div>

          <div className="grid grid-cols-7">
            {weeks.map((day, index) => {
              const key = dayKey(day);
              const items = byDay.get(key) ?? [];
              const inMonth = day.getMonth() === month.getMonth();
              const isToday = key === today;
              const isSelected = key === selected;
              const overdue = items.filter((e) => e.overdue).length;
              const due = items.filter(
                (e) => e.occurrence.state !== "completed",
              ).length;
              const shown = items.slice(0, 3);

              return (
                <button
                  key={key}
                  type="button"
                  onClick={() => setSelected(key)}
                  aria-label={`${day.toLocaleDateString(undefined, { dateStyle: "full" })}, ${due} due`}
                  aria-current={isToday ? "date" : undefined}
                  className={cx(
                    "group relative flex min-h-24 flex-col gap-1 p-1.5 text-left sm:min-h-28 lg:min-h-30",
                    "border-b border-r border-line-soft transition-colors duration-150",
                    index % 7 === 6 && "border-r-0",
                    index >= weeks.length - 7 && "border-b-0",
                    isSelected
                      ? "bg-accent-wash ring-1 ring-accent ring-inset"
                      : "hover:bg-surface-hover",
                    !inMonth && "opacity-45",
                  )}
                >
                  <span className="flex items-center gap-1.5">
                    <span
                      className={cx(
                        "tnum flex size-6 items-center justify-center rounded-full text-xs font-semibold tabular-nums",
                        isToday ? "bg-accent text-accent-ink" : "text-ink",
                      )}
                    >
                      {day.getDate()}
                    </span>
                    {overdue > 0 && (
                      <span
                        aria-hidden="true"
                        className="size-1.5 rounded-full bg-danger"
                        title={`${overdue} overdue`}
                      />
                    )}
                  </span>

                  {/* The work itself, not a dot standing in for it. */}
                  <span className="flex min-w-0 flex-col gap-0.5">
                    {shown.map((entry) => (
                      <span
                        key={entry.occurrence.id}
                        className={cx(
                          "flex min-w-0 items-center gap-1 rounded-sm px-1 py-0.5 text-2xs leading-tight",
                          entry.overdue
                            ? "bg-danger-wash text-danger"
                            : "bg-surface-sunken text-ink-muted",
                        )}
                      >
                        <span
                          aria-hidden="true"
                          className="size-1.5 shrink-0 rounded-full bg-ink-faint"
                          style={
                            entry.category?.color
                              ? { backgroundColor: entry.category.color }
                              : undefined
                          }
                        />
                        <span className="truncate">{entry.task.title}</span>
                      </span>
                    ))}
                    {items.length > shown.length && (
                      <span className="tnum px-1 text-2xs tabular-nums text-ink-faint">
                        +{items.length - shown.length} more
                      </span>
                    )}
                  </span>
                </button>
              );
            })}
          </div>
        </div>

        <section className="space-y-2.5 lg:sticky lg:top-6">
          <div className="flex flex-wrap items-center gap-2">
            <SectionTitle count={selectedEntries.length}>
              {new Date(`${selected}T12:00:00`).toLocaleDateString(undefined, {
                weekday: "long",
                day: "numeric",
                month: "long",
              })}
            </SectionTitle>
            {selected === today && <Pill tone="accent">Today</Pill>}
          </div>

          {selectedEntries.length === 0 ? (
            <p className="rounded-lg border border-dashed border-line px-4 py-6 text-center text-sm text-ink-faint">
              Nothing due.
            </p>
          ) : (
            <List>
              {selectedEntries.map((entry) => (
                <li key={entry.occurrence.id}>
                  <div className="flex items-start gap-2.5 px-3 py-2.5">
                    <span className="mt-1.5">
                      <Dot color={entry.category?.color} />
                    </span>
                    <div className="min-w-0 flex-1">
                      <button
                        type="button"
                        onClick={() =>
                          onOpenTask(entry.household_id, entry.task.id)
                        }
                        className="rounded-sm text-left text-sm font-medium text-ink hover:underline"
                      >
                        {entry.task.title}
                      </button>
                      <p className="tnum mt-0.5 text-xs tabular-nums text-ink-muted">
                        {entry.occurrence.state === "snoozed" ? (
                          "Snoozed"
                        ) : entry.occurrence.all_day ? (
                          entry.overdue ? (
                            <span className="font-medium text-danger">
                              Overdue
                            </span>
                          ) : (
                            "All day"
                          )
                        ) : (
                          <span
                            className={
                              entry.overdue ? "font-medium text-danger" : ""
                            }
                          >
                            {new Date(
                              entry.occurrence.due_at,
                            ).toLocaleTimeString(undefined, {
                              hour: "numeric",
                              minute: "2-digit",
                              timeZone: entry.occurrence.due_timezone,
                            })}
                          </span>
                        )}
                      </p>
                      <Context
                        entry={entry}
                        showHousehold={data.households.length > 1}
                      />
                    </div>

                    {/* The same three actions as the agenda. A calendar that
                        only displays is a poster. A done chore gets none, for
                        the reason the agenda gives. */}
                    {entry.occurrence.state === "completed" ? (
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
                        compact
                      />
                    )}
                  </div>
                </li>
              ))}
            </List>
          )}
        </section>
      </div>

      {actions.dialog}
    </div>
  );
}

/** How far ahead the calendar loads, and therefore how far it will page.
 *
 * The two have to agree. Fetching a year while letting the arrows run forever
 * shows empty months that look like "nothing due" but mean "no data", which is
 * the worse of the two lies a calendar can tell. */
const agendaDays = 365;

/** The server's projection window (projectionWindow in
 * internal/service/tasks.go), which the API does not report. A repeating chore
 * has no occurrences past it; a one-time chore can. */
const projectionDays = 180;

function startOfMonth(d: Date): Date {
  return new Date(d.getFullYear(), d.getMonth(), 1);
}

function addMonths(d: Date, n: number): Date {
  return new Date(d.getFullYear(), d.getMonth() + n, 1);
}

/** dayKey is a local-time YYYY-MM-DD. toISOString would shift the date across
 *  the international date line for anyone east or west of UTC. */
function dayKey(d: Date): string {
  const pad = (n: number) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}`;
}

/** buildGrid returns the weeks that cover a month, padded with the
 *  neighbouring days so every row has seven cells.
 *
 *  Five weeks cover most months and six cover the rest. Always drawing six
 *  left a whole empty row of next month below every short month, which reads
 *  as a week with nothing in it rather than as padding. */
function buildGrid(month: Date): Date[] {
  const first = startOfMonth(month);
  const start = new Date(first);
  start.setDate(first.getDate() - first.getDay());

  const daysNeeded =
    first.getDay() +
    new Date(month.getFullYear(), month.getMonth() + 1, 0).getDate();
  const weeks = Math.ceil(daysNeeded / 7);

  return Array.from({ length: weeks * 7 }, (_, i) => {
    const d = new Date(start);
    d.setDate(start.getDate() + i);
    return d;
  });
}

function weekdayLabels(): string[] {
  // Built from a known Sunday so the labels follow the viewer's locale
  // without hardcoding English.
  const sunday = new Date(2024, 0, 7);
  return Array.from({ length: 7 }, (_, i) => {
    const d = new Date(sunday);
    d.setDate(sunday.getDate() + i);
    return d.toLocaleDateString(undefined, { weekday: "short" });
  });
}
