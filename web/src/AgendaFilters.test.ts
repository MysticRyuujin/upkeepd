import { describe, expect, it } from "vitest";
import type { UnscheduledAgendaEntry } from "./api";
import { applyUnscheduledFilter, noFilter } from "./AgendaFilters";

const entry: UnscheduledAgendaEntry = {
  task: {
    id: "task-1",
    title: "Organize the garage",
    notes: null,
    task_category_id: null,
    asset_id: null,
    assigned_to: null,
    archived_at: null,
    snooze_default_days: null,
  },
  household_id: "household-1",
};

describe("unscheduled agenda filters", () => {
  it("shows tasks without due dates in the normal agenda", () => {
    expect(applyUnscheduledFilter([entry], noFilter)).toEqual([entry]);
  });

  it("hides tasks without due dates from the overdue view", () => {
    expect(
      applyUnscheduledFilter([entry], { ...noFilter, overdueOnly: true }),
    ).toEqual([]);
  });
});
