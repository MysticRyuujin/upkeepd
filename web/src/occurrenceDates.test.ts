import { describe, expect, it } from "vitest";
import type { AgendaEntry, Occurrence } from "./api";
import {
  bucketOf,
  occurrenceDayKey,
  tomorrowLocal,
  zonedDayKey,
  zonedStartOfDay,
} from "./occurrenceDates";

function entry(occurrence: Partial<Occurrence>, overdue = false): AgendaEntry {
  return {
    occurrence: {
      id: "occ-1",
      task_id: "task-1",
      due_at: "2026-06-10T15:00:00Z",
      due_timezone: "UTC",
      all_day: false,
      window_end_at: null,
      snoozed_until: null,
      state: "pending",
      terminal_reason: null,
      ...occurrence,
    },
    overdue,
  } as AgendaEntry;
}

describe("zonedDayKey", () => {
  it("gives the date in the named zone, not in UTC", () => {
    const at = new Date("2026-06-10T02:00:00Z");
    expect(zonedDayKey(at, "UTC")).toBe("2026-06-10");
    expect(zonedDayKey(at, "America/Los_Angeles")).toBe("2026-06-09");
    expect(zonedDayKey(at, "Pacific/Auckland")).toBe("2026-06-10");
  });
});

describe("occurrenceDayKey", () => {
  it("places an all-day occurrence on its own zone's date", () => {
    // Midnight on the 11th in Auckland is midday on the 10th in UTC.
    const all = entry({
      due_at: "2026-06-10T12:00:00Z",
      due_timezone: "Pacific/Auckland",
      all_day: true,
    });
    expect(occurrenceDayKey(all)).toBe("2026-06-11");
  });

  it("places a snoozed occurrence on the day it comes back", () => {
    const snoozed = entry({
      state: "snoozed",
      snoozed_until: "2026-06-14T09:00:00Z",
    });
    expect(occurrenceDayKey(snoozed)).toBe("2026-06-14");
  });
});

describe("bucketOf", () => {
  const now = new Date("2026-06-10T08:00:00Z");

  it("keeps a completed occurrence out of today", () => {
    expect(bucketOf(entry({ state: "completed" }), now)).toBe("done");
  });

  it("puts what the server calls overdue first", () => {
    expect(bucketOf(entry({}, true), now)).toBe("overdue");
  });

  it("sorts by day into today, this week and later", () => {
    expect(bucketOf(entry({}), now)).toBe("today");
    expect(bucketOf(entry({ due_at: "2026-06-17T23:00:00Z" }), now)).toBe(
      "soon",
    );
    expect(bucketOf(entry({ due_at: "2026-06-18T00:30:00Z" }), now)).toBe(
      "later",
    );
  });

  it("places a snoozed occurrence by its snooze date", () => {
    const snoozed = entry({
      state: "snoozed",
      snoozed_until: "2026-06-13T09:00:00Z",
    });
    expect(bucketOf(snoozed, now)).toBe("soon");
  });

  it("compares days in the occurrence's zone", () => {
    // 11:00 UTC on the 10th is already the 11th in Auckland, where it is
    // 20:00 on the 10th now. In UTC both instants are on the 10th.
    const tomorrowThere = entry({
      due_at: "2026-06-10T13:00:00Z",
      due_timezone: "Pacific/Auckland",
    });
    expect(bucketOf(tomorrowThere, now)).toBe("soon");
    expect(bucketOf(entry({ due_at: "2026-06-10T13:00:00Z" }), now)).toBe(
      "today",
    );
  });
});

describe("snooze dates", () => {
  it("offers tomorrow in local time, across a year end", () => {
    expect(tomorrowLocal(new Date(2026, 11, 31, 23, 30))).toBe("2027-01-01");
    expect(tomorrowLocal(new Date(2026, 5, 9, 0, 5))).toBe("2026-06-10");
  });

  it("starts the day in the occurrence zone", () => {
    expect(zonedStartOfDay("2026-06-14", "UTC")).toBe(
      "2026-06-14T00:00:00.000Z",
    );
    expect(zonedStartOfDay("2026-06-14", "Europe/Berlin")).toBe(
      "2026-06-13T22:00:00.000Z",
    );
    expect(zonedStartOfDay("2026-11-01", "America/Chicago")).toBe(
      "2026-11-01T05:00:00.000Z",
    );
    expect(zonedStartOfDay("2026-03-29", "Europe/Berlin")).toBe(
      "2026-03-28T23:00:00.000Z",
    );
  });
});
