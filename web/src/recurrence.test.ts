import { describe as it_describe, expect, it } from "vitest";
import {
  defaultRecurrence,
  describe,
  fromRRule,
  monthDayWarning,
  toRRule,
  type Recurrence,
} from "./recurrence";

function r(patch: Partial<Recurrence>): Recurrence {
  return { ...defaultRecurrence(), ...patch };
}

it_describe("toRRule", () => {
  it("omits an interval of one, which is the default", () => {
    expect(toRRule(r({ freq: "DAILY", interval: 1 }))).toBe("FREQ=DAILY");
    expect(toRRule(r({ freq: "DAILY", interval: 3 }))).toBe(
      "FREQ=DAILY;INTERVAL=3",
    );
  });

  it("writes weekdays in week order, so two equal rules match", () => {
    expect(toRRule(r({ freq: "WEEKLY", byDay: ["FR", "MO"] }))).toBe(
      "FREQ=WEEKLY;BYDAY=MO,FR",
    );
  });

  it("writes a monthly weekday as an ordinal", () => {
    expect(
      toRRule(
        r({ freq: "MONTHLY", monthlyMode: "weekday", nth: -1, nthDay: "FR" }),
      ),
    ).toBe("FREQ=MONTHLY;BYDAY=-1FR");
  });

  it("writes a yearly rule as a month and a day", () => {
    expect(toRRule(r({ freq: "YEARLY", month: 3, monthDay: 15 }))).toBe(
      "FREQ=YEARLY;BYMONTH=3;BYMONTHDAY=15",
    );
  });
});

it_describe("fromRRule", () => {
  it("round trips everything the builder can produce", () => {
    const cases: Recurrence[] = [
      r({ freq: "DAILY", interval: 1 }),
      r({ freq: "DAILY", interval: 10 }),
      r({ freq: "WEEKLY", interval: 2, byDay: ["MO", "TH"] }),
      r({ freq: "MONTHLY", monthlyMode: "day", monthDay: 15 }),
      r({ freq: "MONTHLY", monthlyMode: "weekday", nth: 2, nthDay: "SA" }),
      r({ freq: "YEARLY", month: 11, monthDay: 1 }),
    ];
    for (const original of cases) {
      const parsed = fromRRule(toRRule(original));
      expect(parsed, toRRule(original)).not.toBeNull();
      expect(toRRule(parsed!)).toBe(toRRule(original));
    }
  });

  it("reads a rule the app already seeded", () => {
    expect(fromRRule("FREQ=MONTHLY;BYMONTHDAY=1")).toMatchObject({
      freq: "MONTHLY",
      monthlyMode: "day",
      monthDay: 1,
    });
    expect(fromRRule("FREQ=YEARLY;BYMONTH=3,11;BYMONTHDAY=1")).toBeNull();
  });

  it("is case insensitive, because a typed rule is not always shouted", () => {
    expect(fromRRule("freq=weekly;byday=mo")).toMatchObject({
      freq: "WEEKLY",
      byDay: ["MO"],
    });
  });

  // Returning null is what sends the form to the advanced field. Quietly
  // dropping the part it cannot show would change the rule on the next save.
  it("refuses anything it has no control for", () => {
    const beyond = [
      "FREQ=WEEKLY;COUNT=10",
      "FREQ=WEEKLY;UNTIL=20261231T000000Z",
      "FREQ=MONTHLY;BYDAY=MO;BYSETPOS=1",
      "FREQ=MONTHLY;BYDAY=1MO,3WE",
      "FREQ=WEEKLY;WKST=SU",
      "FREQ=HOURLY",
      "FREQ=MONTHLY",
      "BYDAY=MO",
      "",
      "nonsense",
      "FREQ=WEEKLY;INTERVAL=0",
      "FREQ=YEARLY;BYMONTH=13;BYMONTHDAY=1",
      "FREQ=MONTHLY;BYMONTHDAY=32",
    ];
    for (const rule of beyond) {
      expect(fromRRule(rule), rule).toBeNull();
    }
  });
});

it_describe("describe", () => {
  it("puts the rule in a sentence", () => {
    expect(describe(r({ freq: "DAILY", interval: 1 }))).toBe("Every day");
    expect(describe(r({ freq: "DAILY", interval: 2 }))).toBe("Every 2 days");
    expect(describe(r({ freq: "WEEKLY", byDay: ["TU"] }))).toBe(
      "Every week on Tuesday",
    );
    expect(
      describe(r({ freq: "WEEKLY", interval: 2, byDay: ["MO", "WE", "FR"] })),
    ).toBe("Every 2 weeks on Monday, Wednesday, and Friday");
    expect(
      describe(
        r({ freq: "MONTHLY", monthlyMode: "weekday", nth: -1, nthDay: "SU" }),
      ),
    ).toBe("Every month on the last Sunday");
    expect(describe(r({ freq: "YEARLY", month: 3, monthDay: 15 }))).toBe(
      "Every year on March 15",
    );
  });
});

it_describe("monthDayWarning", () => {
  // The trap this exists for: "every month on the 31st" runs seven times a
  // year, and nothing in the rule says so.
  it("warns on the days most months do not have", () => {
    expect(monthDayWarning(r({ freq: "MONTHLY", monthDay: 31 }))).toMatch(
      /seven/,
    );
    expect(monthDayWarning(r({ freq: "MONTHLY", monthDay: 30 }))).toMatch(
      /February/,
    );
    expect(monthDayWarning(r({ freq: "MONTHLY", monthDay: 29 }))).toMatch(
      /leap/,
    );
    expect(monthDayWarning(r({ freq: "MONTHLY", monthDay: 28 }))).toBeNull();
    expect(monthDayWarning(r({ freq: "YEARLY", monthDay: 31 }))).toBeNull();
  });
});
