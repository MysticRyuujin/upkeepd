import type { AgendaEntry } from "./api";

export type Bucket = "overdue" | "today" | "soon" | "later" | "done";

/** zonedDayKey is the YYYY-MM-DD of an instant in a named zone. */
export function zonedDayKey(at: Date, timeZone: string): string {
  const parts = new Intl.DateTimeFormat("en-US", {
    timeZone,
    year: "numeric",
    month: "2-digit",
    day: "2-digit",
  }).formatToParts(at);
  const value = (type: Intl.DateTimeFormatPartTypes) =>
    parts.find((part) => part.type === type)?.value ?? "";
  return `${value("year")}-${value("month")}-${value("day")}`;
}

/** A snoozed chore belongs to the day it comes back, not the day it was
 *  first due. */
function placedAt(entry: AgendaEntry): Date {
  const { state, snoozed_until, due_at } = entry.occurrence;
  return new Date(
    state === "snoozed" && snoozed_until ? snoozed_until : due_at,
  );
}

export function occurrenceDayKey(entry: AgendaEntry): string {
  return zonedDayKey(placedAt(entry), entry.occurrence.due_timezone);
}

/** Days are compared in the occurrence's zone. An all-day chore is stored as
 *  midnight there, which is the day before for a viewer further west. */
export function bucketOf(entry: AgendaEntry, now: Date): Bucket {
  if (entry.occurrence.state === "completed") return "done";
  if (entry.overdue) return "overdue";
  const zone = entry.occurrence.due_timezone;
  const day = occurrenceDayKey(entry);
  if (day <= zonedDayKey(now, zone)) return "today";
  const week = new Date(now.getTime() + 7 * 24 * 60 * 60 * 1000);
  return day <= zonedDayKey(week, zone) ? "soon" : "later";
}

/** tomorrowLocal is the viewer's next date. toISOString() would give UTC's,
 *  which is the wrong minimum for anyone whose local date differs. */
export function tomorrowLocal(now: Date = new Date()): string {
  const next = new Date(now.getFullYear(), now.getMonth(), now.getDate() + 1);
  const pad = (n: number) => String(n).padStart(2, "0");
  return `${next.getFullYear()}-${pad(next.getMonth() + 1)}-${pad(next.getDate())}`;
}

/** zonedStartOfDay turns a YYYY-MM-DD into the instant that day starts in a
 *  named zone. The agenda and the calendar place a chore by its own zone, so
 *  the viewer's midnight would land on the day before or after there. */
export function zonedStartOfDay(date: string, timeZone: string): string {
  const wall = Date.parse(`${date}T00:00:00Z`);
  const offsetAt = (instant: number) => {
    const parts = new Intl.DateTimeFormat("en-US", {
      timeZone,
      hourCycle: "h23",
      year: "numeric",
      month: "2-digit",
      day: "2-digit",
      hour: "2-digit",
      minute: "2-digit",
    }).formatToParts(new Date(instant));
    const value = (type: Intl.DateTimeFormatPartTypes) =>
      Number(parts.find((part) => part.type === type)?.value);
    return (
      Date.UTC(
        value("year"),
        value("month") - 1,
        value("day"),
        value("hour"),
        value("minute"),
      ) - instant
    );
  };
  // Twice, because the offset at the first guess can be the one from the
  // other side of a clock change.
  const guess = wall - offsetAt(wall);
  return new Date(wall - offsetAt(guess)).toISOString();
}
