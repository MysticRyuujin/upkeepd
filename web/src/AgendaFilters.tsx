import { useMemo, useState } from "react";
import type { AgendaEntry, GlobalAgenda, UnscheduledAgendaEntry } from "./api";
import { Button, cx, Pill } from "./ui";
import { FilterIcon } from "./icons";

/** What the agenda and the calendar are both narrowed by.
 *
 * Location is the top-level asset a chore's asset sits under: the house, the
 * cabin, the truck. "Nowhere in particular" is a real choice, not a gap: a
 * dentist appointment or a passport renewal belongs to no place at all.
 */
export interface AgendaFilter {
  locationID: string | null;
  categoryID: string | null;
  householdID: string | null;
  /** Only what is late. The question people open the app to ask. */
  overdueOnly: boolean;
  /** Show chores already done. Off by default: the agenda answers what needs
   *  doing, and a finished chore is context for that rather than part of it.
   *  Unlike the rest of this filter it is not client-side, because the server
   *  does not send completed occurrences unless they are asked for. */
  includeCompleted: boolean;
}

export const noFilter: AgendaFilter = {
  locationID: null,
  categoryID: null,
  householdID: null,
  overdueOnly: false,
  includeCompleted: false,
};

const NO_LOCATION = "__none__";

export function applyFilter(
  entries: AgendaEntry[],
  filter: AgendaFilter,
): AgendaEntry[] {
  return entries.filter((entry) => {
    if (filter.overdueOnly && !entry.overdue) return false;
    return matchesContext(entry, filter);
  });
}

export function applyUnscheduledFilter(
  entries: UnscheduledAgendaEntry[],
  filter: AgendaFilter,
): UnscheduledAgendaEntry[] {
  if (filter.overdueOnly) return [];
  return entries.filter((entry) => matchesContext(entry, filter));
}

function matchesContext(
  entry: AgendaEntry | UnscheduledAgendaEntry,
  filter: AgendaFilter,
): boolean {
  if (filter.householdID && entry.household_id !== filter.householdID)
    return false;
  if (filter.categoryID && entry.category?.id !== filter.categoryID)
    return false;
  if (filter.locationID === NO_LOCATION && entry.location) return false;
  if (
    filter.locationID &&
    filter.locationID !== NO_LOCATION &&
    entry.location?.id !== filter.locationID
  ) {
    return false;
  }
  return true;
}

export function isFiltered(filter: AgendaFilter): boolean {
  return Boolean(
    filter.locationID ||
    filter.categoryID ||
    filter.householdID ||
    filter.overdueOnly ||
    filter.includeCompleted,
  );
}

export function AgendaFilters({
  data,
  filter,
  onChange,
  showOverdueToggle = false,
  trailing,
}: {
  data: GlobalAgenda;
  filter: AgendaFilter;
  onChange: (next: AgendaFilter) => void;
  /** The agenda folds "overdue" into its scope control, so only the calendar
   *  needs the standalone toggle. Two controls for one idea is what made the
   *  agenda's toolbar read as two unrelated rows. */
  showOverdueToggle?: boolean;
  trailing?: React.ReactNode;
}) {
  const [open, setOpen] = useState(false);
  const allEntries = useMemo(
    () => [...data.entries, ...data.unscheduled],
    [data.entries, data.unscheduled],
  );

  // Only offer a location that actually has something due. A filter that
  // yields an empty list teaches nothing.
  const usedLocations = useMemo(() => {
    const seen = new Set(allEntries.map((e) => e.location?.id).filter(Boolean));
    return data.locations.filter((l) => seen.has(l.id));
  }, [allEntries, data.locations]);

  const hasUnplaced = useMemo(
    () => allEntries.some((e) => !e.location),
    [allEntries],
  );

  const usedCategories = useMemo(() => {
    const seen = new Set(allEntries.map((e) => e.category?.id).filter(Boolean));
    return data.task_categories.filter((c) => seen.has(c.id));
  }, [allEntries, data.task_categories]);

  const overdue = data.entries.filter((e) => e.overdue).length;
  const set = <K extends keyof AgendaFilter>(key: K, value: AgendaFilter[K]) =>
    onChange({ ...filter, [key]: value });

  const narrowed =
    (filter.locationID ? 1 : 0) +
    (filter.categoryID ? 1 : 0) +
    (filter.householdID ? 1 : 0);

  const nothingToFilter =
    usedLocations.length === 0 &&
    !hasUnplaced &&
    usedCategories.length === 0 &&
    data.households.length <= 1;

  return (
    <div className="space-y-3">
      <div className="flex flex-wrap items-center gap-2">
        {trailing}

        {showOverdueToggle && overdue > 0 && (
          <Button
            size="sm"
            variant={filter.overdueOnly ? "primary" : "secondary"}
            onClick={() => set("overdueOnly", !filter.overdueOnly)}
            aria-pressed={filter.overdueOnly}
          >
            Overdue
            <span className="tnum tabular-nums opacity-70">{overdue}</span>
          </Button>
        )}

        {/* Not one of the client-side narrowings beside it: turning this on
            asks the server for occurrences it does not otherwise send. */}
        <Button
          size="sm"
          variant={filter.includeCompleted ? "primary" : "secondary"}
          onClick={() => set("includeCompleted", !filter.includeCompleted)}
          aria-pressed={filter.includeCompleted}
        >
          Completed
        </Button>

        {!nothingToFilter && (
          <Button
            size="sm"
            variant={open || narrowed > 0 ? "subtle" : "ghost"}
            onClick={() => setOpen((v) => !v)}
            aria-expanded={open}
          >
            <FilterIcon size={15} />
            Filter
            {narrowed > 0 && (
              <span className="tnum tabular-nums text-accent">{narrowed}</span>
            )}
          </Button>
        )}

        {/* What is currently narrowed, always visible, so a filter left on
            days ago cannot masquerade as an empty agenda. */}
        {isFiltered(filter) && (
          <span className="flex flex-wrap items-center gap-1.5">
            {filter.locationID && (
              <Pill tone="accent">
                {filter.locationID === NO_LOCATION
                  ? "Nowhere in particular"
                  : (usedLocations.find((l) => l.id === filter.locationID)
                      ?.name ?? "Location")}
              </Pill>
            )}
            {filter.categoryID && (
              <Pill tone="accent">
                {usedCategories.find((c) => c.id === filter.categoryID)?.name ??
                  "Category"}
              </Pill>
            )}
            {filter.householdID && (
              <Pill tone="accent">
                {data.households.find((h) => h.id === filter.householdID)
                  ?.name ?? "Household"}
              </Pill>
            )}
            <Button
              size="sm"
              variant="ghost"
              onClick={() => onChange(noFilter)}
            >
              Clear
            </Button>
          </span>
        )}
      </div>

      {open && !nothingToFilter && (
        <div className="space-y-4 rounded-lg border border-line bg-surface p-4 shadow-e1">
          {(usedLocations.length > 0 || hasUnplaced) && (
            <FilterRow label="Where">
              <Chip
                active={filter.locationID === null}
                onClick={() => set("locationID", null)}
              >
                Everywhere
              </Chip>
              {usedLocations.map((location) => (
                <Chip
                  key={location.id}
                  active={filter.locationID === location.id}
                  onClick={() => set("locationID", location.id)}
                >
                  {location.name}
                </Chip>
              ))}
              {hasUnplaced && (
                <Chip
                  active={filter.locationID === NO_LOCATION}
                  onClick={() => set("locationID", NO_LOCATION)}
                >
                  Nowhere in particular
                </Chip>
              )}
            </FilterRow>
          )}

          {usedCategories.length > 0 && (
            <FilterRow label="Category">
              <Chip
                active={filter.categoryID === null}
                onClick={() => set("categoryID", null)}
              >
                All
              </Chip>
              {usedCategories.map((category) => (
                <Chip
                  key={category.id}
                  active={filter.categoryID === category.id}
                  onClick={() => set("categoryID", category.id)}
                  color={category.color}
                >
                  {category.name}
                </Chip>
              ))}
            </FilterRow>
          )}

          {data.households.length > 1 && (
            <FilterRow label="Household">
              <Chip
                active={filter.householdID === null}
                onClick={() => set("householdID", null)}
              >
                All
              </Chip>
              {data.households.map((household) => (
                <Chip
                  key={household.id}
                  active={filter.householdID === household.id}
                  onClick={() => set("householdID", household.id)}
                >
                  {household.name}
                </Chip>
              ))}
            </FilterRow>
          )}
        </div>
      )}
    </div>
  );
}

function FilterRow({
  label,
  children,
}: {
  label: string;
  children: React.ReactNode;
}) {
  return (
    <div>
      <p className="mb-2 text-2xs font-semibold uppercase tracking-[0.09em] text-ink-faint">
        {label}
      </p>
      <div className="flex flex-wrap gap-1.5">{children}</div>
    </div>
  );
}

function Chip({
  active,
  onClick,
  color,
  children,
}: {
  active: boolean;
  onClick: () => void;
  color?: string | null;
  children: React.ReactNode;
}) {
  return (
    <button
      type="button"
      onClick={onClick}
      aria-pressed={active}
      className={cx(
        "ui-btn inline-flex items-center gap-1.5 rounded-full border px-3 py-1.5 text-sm",
        "transition-colors duration-150 ease-out",
        active
          ? "border-accent bg-accent text-accent-ink"
          : "border-line bg-surface text-ink-muted hover:border-line-strong/50 hover:bg-surface-hover hover:text-ink",
      )}
    >
      {color && (
        <span
          aria-hidden="true"
          className="size-2 rounded-full ring-1 ring-inset ring-ink/10"
          style={{ backgroundColor: color }}
        />
      )}
      {children}
    </button>
  );
}
