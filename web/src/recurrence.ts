/** A recurrence rule as a form can hold it.
 *
 * RFC 5545 is far larger than a household needs, and asking someone to type
 * `FREQ=MONTHLY;BYDAY=1SA` to mean "the first Saturday" is asking them to
 * learn a serialization format to sweep a chimney. This module covers the
 * shapes people actually pick, and the raw field stays for the rest.
 *
 * Times are deliberately absent: the schedule carries its own local_time, and
 * BYHOUR in the rule would be ignored, so the builder never emits one.
 */

export type Freq = "DAILY" | "WEEKLY" | "MONTHLY" | "YEARLY";

/** Weekdays in RFC 5545 order, which starts on Monday. */
export const weekdays = ["MO", "TU", "WE", "TH", "FR", "SA", "SU"] as const;
export type Weekday = (typeof weekdays)[number];

export const weekdayNames: Record<Weekday, string> = {
  MO: "Monday",
  TU: "Tuesday",
  WE: "Wednesday",
  TH: "Thursday",
  FR: "Friday",
  SA: "Saturday",
  SU: "Sunday",
};

export const monthNames = [
  "January",
  "February",
  "March",
  "April",
  "May",
  "June",
  "July",
  "August",
  "September",
  "October",
  "November",
  "December",
];

/** Which week of the month. -1 is the last, whether that is the fourth or the
 *  fifth, which is what people mean by "the last Friday". */
export const ordinals: [number, string][] = [
  [1, "first"],
  [2, "second"],
  [3, "third"],
  [4, "fourth"],
  [-1, "last"],
];

export interface Recurrence {
  freq: Freq;
  interval: number;
  /** WEEKLY: which days. Empty means the rule falls back to the start date. */
  byDay: Weekday[];
  /** MONTHLY: by date, or by weekday of a week. */
  monthlyMode: "day" | "weekday";
  /** MONTHLY by date, and YEARLY. */
  monthDay: number;
  /** MONTHLY by weekday. */
  nth: number;
  nthDay: Weekday;
  /** YEARLY: 1 to 12. */
  month: number;
}

export function defaultRecurrence(): Recurrence {
  return {
    freq: "WEEKLY",
    interval: 1,
    byDay: ["TU"],
    monthlyMode: "day",
    monthDay: 1,
    nth: 1,
    nthDay: "SA",
    month: 3,
  };
}

/** toRRule serializes to RFC 5545. Only the parts that differ from the
 *  default are emitted, so a simple rule stays readable in the advanced box. */
export function toRRule(r: Recurrence): string {
  const parts = [`FREQ=${r.freq}`];
  if (r.interval > 1) parts.push(`INTERVAL=${r.interval}`);

  switch (r.freq) {
    case "WEEKLY":
      if (r.byDay.length > 0) {
        // Sorted into week order so two equivalent rules serialize the same.
        const ordered = weekdays.filter((d) => r.byDay.includes(d));
        parts.push(`BYDAY=${ordered.join(",")}`);
      }
      break;
    case "MONTHLY":
      if (r.monthlyMode === "weekday") parts.push(`BYDAY=${r.nth}${r.nthDay}`);
      else parts.push(`BYMONTHDAY=${r.monthDay}`);
      break;
    case "YEARLY":
      parts.push(`BYMONTH=${r.month}`);
      parts.push(`BYMONTHDAY=${r.monthDay}`);
      break;
    case "DAILY":
      break;
  }
  return parts.join(";");
}

/** fromRRule reads a rule back into the builder, or returns null when it uses
 *  something the builder cannot show.
 *
 *  Returning null is the useful answer: the caller switches to the advanced
 *  field rather than quietly dropping the part it did not understand. */
export function fromRRule(rule: string): Recurrence | null {
  const parts = new Map<string, string>();
  for (const chunk of rule.trim().toUpperCase().split(";")) {
    if (chunk === "") continue;
    const eq = chunk.indexOf("=");
    if (eq < 0) return null;
    parts.set(chunk.slice(0, eq), chunk.slice(eq + 1));
  }

  const freq = parts.get("FREQ");
  if (
    freq !== "DAILY" &&
    freq !== "WEEKLY" &&
    freq !== "MONTHLY" &&
    freq !== "YEARLY"
  ) {
    return null;
  }
  parts.delete("FREQ");

  const out = defaultRecurrence();
  out.freq = freq;

  const interval = parts.get("INTERVAL");
  if (interval !== undefined) {
    const n = Number(interval);
    if (!Number.isInteger(n) || n < 1 || n > 999) return null;
    out.interval = n;
    parts.delete("INTERVAL");
  } else {
    out.interval = 1;
  }

  const byDay = parts.get("BYDAY");
  const byMonthDay = parts.get("BYMONTHDAY");
  const byMonth = parts.get("BYMONTH");

  if (freq === "WEEKLY") {
    if (byDay !== undefined) {
      const days: Weekday[] = [];
      for (const raw of byDay.split(",")) {
        if (!isWeekday(raw)) return null;
        days.push(raw);
      }
      out.byDay = days;
      parts.delete("BYDAY");
    } else {
      out.byDay = [];
    }
  } else if (freq === "MONTHLY") {
    if (byDay !== undefined) {
      // One ordinal weekday only. A list such as 1MO,3WE is valid RFC 5545
      // and has no control here, so it belongs in the advanced field.
      const m = /^(-?\d+)(MO|TU|WE|TH|FR|SA|SU)$/.exec(byDay);
      if (!m) return null;
      const nth = Number(m[1]);
      if (![1, 2, 3, 4, -1].includes(nth)) return null;
      out.monthlyMode = "weekday";
      out.nth = nth;
      out.nthDay = m[2] as Weekday;
      parts.delete("BYDAY");
    } else if (byMonthDay !== undefined) {
      const n = Number(byMonthDay);
      if (!Number.isInteger(n) || n < 1 || n > 31) return null;
      out.monthlyMode = "day";
      out.monthDay = n;
      parts.delete("BYMONTHDAY");
    } else {
      return null;
    }
  } else if (freq === "YEARLY") {
    if (byMonth === undefined || byMonthDay === undefined) return null;
    const m = Number(byMonth);
    const d = Number(byMonthDay);
    if (!Number.isInteger(m) || m < 1 || m > 12) return null;
    if (!Number.isInteger(d) || d < 1 || d > 31) return null;
    out.month = m;
    out.monthDay = d;
    parts.delete("BYMONTH");
    parts.delete("BYMONTHDAY");
  }

  // Anything left is a part the builder has no control for. Showing the
  // builder would silently drop it on the next save.
  if (parts.size > 0) return null;
  return out;
}

/** describe puts the rule in a sentence, so someone can check it without
 *  reading the serialization. */
export function describe(r: Recurrence): string {
  const every = (unit: string) =>
    r.interval === 1 ? `Every ${unit}` : `Every ${r.interval} ${unit}s`;

  switch (r.freq) {
    case "DAILY":
      return every("day");
    case "WEEKLY": {
      if (r.byDay.length === 0) return every("week");
      const ordered = weekdays.filter((d) => r.byDay.includes(d));
      return `${every("week")} on ${list(ordered.map((d) => weekdayNames[d]))}`;
    }
    case "MONTHLY":
      if (r.monthlyMode === "weekday") {
        const label = ordinals.find(([n]) => n === r.nth)?.[1] ?? "first";
        return `${every("month")} on the ${label} ${weekdayNames[r.nthDay]}`;
      }
      return `${every("month")} on day ${r.monthDay}`;
    case "YEARLY":
      return `${every("year")} on ${monthNames[r.month - 1]} ${r.monthDay}`;
  }
}

/** A month shorter than the chosen day skips that month rather than moving
 *  the date. Worth saying, because "the 31st" quietly means eight months. */
export function monthDayWarning(r: Recurrence): string | null {
  if (r.freq !== "MONTHLY" || r.monthlyMode !== "day") return null;
  if (r.monthDay === 31) {
    return "Only seven months have a 31st, so this skips the other five. Use the last day of the month instead if you meant every month.";
  }
  if (r.monthDay === 30) {
    return "February has no 30th, so this skips it.";
  }
  if (r.monthDay === 29) {
    return "February has a 29th only in a leap year, so this usually skips it.";
  }
  return null;
}

function isWeekday(v: string): v is Weekday {
  return (weekdays as readonly string[]).includes(v);
}

function list(items: string[]): string {
  if (items.length <= 1) return items[0] ?? "";
  if (items.length === 2) return `${items[0]} and ${items[1]}`;
  return `${items.slice(0, -1).join(", ")}, and ${items[items.length - 1]}`;
}
