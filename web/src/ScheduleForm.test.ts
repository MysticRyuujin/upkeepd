import { describe, expect, it } from "vitest";
import type { ScheduleRevision } from "./api";
import {
  buildSchedule,
  describeSchedule,
  draftFromRevision,
  emptyDraft,
} from "./ScheduleForm";

describe("task schedule form", () => {
  it("creates an all-day schedule by default", () => {
    const schedule = buildSchedule(emptyDraft());

    expect(schedule.all_day).toBe(true);
    expect(schedule.local_time).toBeUndefined();
  });

  it("keeps the first due date for completion-based schedules", () => {
    const draft = emptyDraft();
    draft.dueOn = "2026-10-12";

    expect(buildSchedule(draft).due_on).toBe("2026-10-12");
  });

  it("adds a time only when requested", () => {
    const draft = emptyDraft();
    draft.allDay = false;
    draft.localTime = "14:30";

    const schedule = buildSchedule(draft);
    expect(schedule.all_day).toBe(false);
    expect(schedule.local_time).toBe("14:30");
  });

  // The edit form used to read {Valid, Microseconds} objects, so a saved
  // time fell back to the default and a saved first due date was dropped.
  it("loads the time and first due date the server returns", () => {
    const rev: ScheduleRevision = {
      kind: "after_completion",
      timezone: "America/Chicago",
      all_day: false,
      local_time: "07:30",
      rrule: null,
      due_on: "2026-10-12",
      interval_days: 30,
      window_days: 0,
      shift: "none",
      season_start: null,
      season_end: null,
    };

    const draft = draftFromRevision(rev);
    expect(draft.localTime).toBe("07:30");
    expect(draft.dueOn).toBe("2026-10-12");
  });

  it("names the day of a one-time task", () => {
    const text = describeSchedule({
      kind: "one_time",
      timezone: "America/Chicago",
      all_day: true,
      local_time: null,
      rrule: null,
      due_on: "2026-10-12",
      interval_days: null,
      window_days: 0,
      shift: "none",
      season_start: null,
      season_end: null,
    });
    expect(text).toMatch(/12/);
    expect(text).not.toBe("Once");
  });
});
