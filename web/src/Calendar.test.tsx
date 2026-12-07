import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { Calendar } from "./Calendar";
import { noFilter } from "./AgendaFilters";
import { api, type AgendaEntry, type Occurrence } from "./api";

// Local midday, so the date is the same in UTC for any ordinary test zone.
function middayIn(days: number): string {
  const d = new Date();
  d.setDate(d.getDate() + days);
  d.setHours(12, 0, 0, 0);
  return d.toISOString();
}

function entry(occurrence: Partial<Occurrence>): AgendaEntry {
  return {
    occurrence: {
      id: "occ-1",
      task_id: "task-1",
      due_at: middayIn(0),
      due_timezone: "UTC",
      all_day: false,
      window_end_at: null,
      snoozed_until: null,
      state: "pending",
      terminal_reason: null,
      ...occurrence,
    },
    task: { id: "task-1", title: "Change the filter" },
    overdue: false,
    actionable: true,
    household_id: "h1",
  } as AgendaEntry;
}

function show(entries: AgendaEntry[]) {
  vi.spyOn(api, "globalAgenda").mockResolvedValue({
    entries,
    unscheduled: [],
    locations: [],
    task_categories: [],
    households: [{ id: "h1", name: "Home", timezone: "UTC" }],
  });
  render(
    <Calendar
      filter={noFilter}
      onFilterChange={vi.fn()}
      onOpenTask={vi.fn()}
    />,
  );
}

describe("Calendar", () => {
  beforeEach(() => {
    vi.restoreAllMocks();
  });

  it("offers no actions on a completed occurrence", async () => {
    show([entry({ state: "completed" })]);

    expect(
      await screen.findByRole("button", { name: "Change the filter" }),
    ).toBeInTheDocument();
    expect(screen.getByText("Done")).toBeInTheDocument();
    expect(
      screen.queryByRole("button", { name: 'Mark "Change the filter" done' }),
    ).not.toBeInTheDocument();
  });

  it("shows the time in the occurrence's zone", async () => {
    const due = middayIn(0);
    show([entry({ due_at: due })]);

    const expected = new Date(due).toLocaleTimeString(undefined, {
      hour: "numeric",
      minute: "2-digit",
      timeZone: "UTC",
    });
    expect(await screen.findByText(expected)).toBeInTheDocument();
  });

  it("moves a snoozed occurrence off its due date", async () => {
    show([entry({ state: "snoozed", snoozed_until: middayIn(3) })]);

    expect(await screen.findByText("Nothing due.")).toBeInTheDocument();
  });

  it("says where repeating chores stop, and pages on to a year", async () => {
    show([]);

    const next = await screen.findByRole("button", { name: "Next month" });
    const note = /Repeating chores are scheduled about six months ahead/;
    expect(screen.queryByText(note)).not.toBeInTheDocument();
    let pages = 0;
    while (!next.hasAttribute("disabled") && pages < 24) {
      await userEvent.click(next);
      pages++;
      if (pages === 7) expect(screen.getByText(note)).toBeInTheDocument();
    }
    expect(pages).toBeGreaterThanOrEqual(11);
    expect(pages).toBeLessThanOrEqual(12);
  });
});
