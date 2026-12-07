import { useEffect, useState } from "react";
import {
  ApiError,
  api,
  type Meter,
  type MeterCondition,
  type Schedule,
  type ScheduleKind,
  type ScheduleRevision,
} from "./api";
import {
  defaultRecurrence,
  describe as describeRecurrence,
  fromRRule,
  monthDayWarning,
  monthNames,
  ordinals,
  toRRule,
  weekdayNames,
  weekdays,
  type Freq,
  type Recurrence,
  type Weekday,
} from "./recurrence";
import { Button, Field, Notice, inputClass, selectClass } from "./ui";

export const kindLabels: Record<ScheduleKind, string> = {
  after_completion: "Every N days after it is done",
  fixed: "On a fixed schedule",
  meter: "At a usage threshold",
  one_time: "Once, on a date",
  unscheduled: "No due date",
};

/** What a saved schedule actually does, in words.
 *
 * kindLabels names the choices in the picker, where "Every N days after it is
 * done" is a description of an option. Printed against a stored schedule it
 * leaks the placeholder: the task says every ninety days, and the screen said
 * N. */
export function describeSchedule(
  schedule: ScheduleRevision | undefined,
  conditions?: MeterCondition[],
  meters?: Meter[],
): string {
  if (!schedule) return "Not scheduled";

  switch (schedule.kind) {
    case "unscheduled":
      return "No due date";
    case "one_time": {
      // A bare date parses as UTC midnight, which is the day before west of
      // Greenwich, so read it as local midnight instead.
      const on = schedule.due_on
        ? new Date(`${schedule.due_on.slice(0, 10)}T00:00:00`)
        : null;
      return on
        ? `Once, on ${on.toLocaleDateString(undefined, {
            day: "numeric",
            month: "short",
            year: "numeric",
          })}`
        : "Once";
    }
    case "after_completion": {
      const days = schedule.interval_days;
      if (!days) return "After it is done";
      return days === 1
        ? "The day after it is done"
        : `Every ${days} days after it is done`;
    }
    case "fixed": {
      if (!schedule.rrule) return "On a fixed schedule";
      const recurrence = fromRRule(schedule.rrule);
      return recurrence
        ? describeRecurrence(recurrence)
        : "On a fixed schedule";
    }
    case "meter": {
      const first = conditions?.[0];
      if (!first) return "At a usage threshold";
      const meter = meters?.find((m) => m.id === first.meter_id);
      const unit = meter?.unit ? ` ${meter.unit}` : "";
      const where = meter?.name ? ` on the ${meter.name}` : "";
      return `Every ${first.threshold.toLocaleString()}${unit}${where}`;
    }
  }
}

export const kindHints: Record<ScheduleKind, string> = {
  after_completion:
    "Doing it late moves everything after it. Right for oil changes and filters.",
  fixed: "Missing one does not move the next. Right for bin day.",
  meter: "Triggers on distance or hours used, with an optional time limit.",
  one_time: "Happens once, then it is done.",
  unscheduled: "A backlog item to pick up whenever.",
};

/** ScheduleDraft is the form's own state. It keeps every field alive while the
 * kind changes, so switching from fixed to meter and back does not lose the
 * recurrence rule that was already typed. */
export interface ScheduleDraft {
  kind: ScheduleKind;
  allDay: boolean;
  localTime: string;
  intervalDays: number;
  rrule: string;
  dueOn: string;
  meterID: string;
  threshold: number;
  meterIntervalDays: number;
  windowDays: number;
  shift: "none" | "next_business_day" | "previous_business_day";
  seasonStart: string;
  seasonEnd: string;
}

export function emptyDraft(): ScheduleDraft {
  return {
    kind: "after_completion",
    allDay: true,
    localTime: "09:00",
    intervalDays: 90,
    rrule: "FREQ=WEEKLY;BYDAY=TU",
    dueOn: todayLocal(),
    meterID: "",
    threshold: 5000,
    meterIntervalDays: 180,
    windowDays: 0,
    shift: "none",
    seasonStart: "",
    seasonEnd: "",
  };
}

/** draftFromRevision rebuilds the form from what the server stored, so opening
 * an existing task shows its real schedule rather than the defaults. */
export function draftFromRevision(
  rev: ScheduleRevision | undefined,
  conditions?: MeterCondition[],
): ScheduleDraft {
  const draft = emptyDraft();
  if (!rev) return draft;

  draft.kind = rev.kind;
  draft.allDay = rev.all_day;
  draft.windowDays = rev.window_days ?? 0;
  draft.shift = (rev.shift as ScheduleDraft["shift"]) ?? "none";
  draft.seasonStart = rev.season_start ?? "";
  draft.seasonEnd = rev.season_end ?? "";
  draft.rrule = rev.rrule ?? draft.rrule;

  if (rev.local_time) draft.localTime = rev.local_time;
  if (rev.due_on) draft.dueOn = rev.due_on.slice(0, 10);
  // The thresholds come from their own table. Without them the form starts
  // empty, and saving would replace a real threshold with the default.
  const first = conditions?.[0];
  if (first) {
    draft.meterID = first.meter_id;
    draft.threshold = first.threshold;
  }
  // One column carries both intervals, because a schedule is never both
  // completion-anchored and meter-driven.
  if (rev.interval_days != null) {
    if (rev.kind === "meter") draft.meterIntervalDays = rev.interval_days;
    else draft.intervalDays = rev.interval_days;
  }
  return draft;
}

export function buildSchedule(draft: ScheduleDraft): Schedule {
  const base: Schedule = { kind: draft.kind, all_day: draft.allDay };
  if (!draft.allDay) base.local_time = draft.localTime;
  if (draft.windowDays > 0) base.window_days = draft.windowDays;
  if (draft.shift !== "none") base.shift = draft.shift;
  if (draft.seasonStart && draft.seasonEnd) {
    base.season_start = draft.seasonStart;
    base.season_end = draft.seasonEnd;
  }

  switch (draft.kind) {
    case "fixed":
      return { ...base, rrule: draft.rrule };
    case "one_time":
      return { ...base, due_on: draft.dueOn };
    case "after_completion":
      return {
        ...base,
        due_on: draft.dueOn,
        interval_days: draft.intervalDays,
      };
    case "meter":
      return {
        ...base,
        meter_conditions: draft.meterID
          ? [{ meter_id: draft.meterID, threshold: draft.threshold }]
          : [],
        meter_interval_days: draft.meterIntervalDays,
      };
    case "unscheduled":
      return { kind: "unscheduled", all_day: true };
  }
}

export function ScheduleFields({
  draft,
  meters,
  meterOwnerSelected = true,
  householdID,
  onChange,
}: {
  draft: ScheduleDraft;
  meters: Meter[];
  meterOwnerSelected?: boolean;
  /** When given, the form shows the dates this schedule would produce. */
  householdID?: string;
  onChange: (next: ScheduleDraft) => void;
}) {
  const [showAdvanced, setShowAdvanced] = useState(
    draft.windowDays > 0 ||
      draft.shift !== "none" ||
      Boolean(draft.seasonStart),
  );
  const set = <K extends keyof ScheduleDraft>(
    key: K,
    value: ScheduleDraft[K],
  ) => onChange({ ...draft, [key]: value });

  return (
    <div className="space-y-4">
      <Field label="How often" hint={kindHints[draft.kind]}>
        <select
          className={selectClass}
          value={draft.kind}
          onChange={(e) => set("kind", e.target.value as ScheduleKind)}
        >
          {(Object.keys(kindLabels) as ScheduleKind[]).map((k) => (
            <option key={k} value={k}>
              {kindLabels[k]}
            </option>
          ))}
        </select>
      </Field>

      {draft.kind === "after_completion" && (
        <div className="grid gap-4 sm:grid-cols-2">
          <Field label="First due">
            <input
              className={inputClass}
              type="date"
              required
              value={draft.dueOn}
              onChange={(e) => set("dueOn", e.target.value)}
            />
          </Field>
          <Field label="Days after completion">
            <input
              className={inputClass}
              type="number"
              min={1}
              required
              value={draft.intervalDays}
              onChange={(e) => set("intervalDays", Number(e.target.value))}
            />
          </Field>
        </div>
      )}

      {draft.kind === "fixed" && (
        <RecurrenceField
          rrule={draft.rrule}
          onChange={(next) => set("rrule", next)}
        />
      )}

      {draft.kind === "one_time" && (
        <Field label="Date">
          <input
            className={inputClass}
            type="date"
            required
            value={draft.dueOn}
            onChange={(e) => set("dueOn", e.target.value)}
          />
        </Field>
      )}

      {draft.kind === "meter" && (
        <div className="space-y-4 rounded-md bg-surface-sunken p-3">
          {!meterOwnerSelected ? (
            <p className="text-sm text-ink-muted">
              Choose an asset before you choose its meter.
            </p>
          ) : meters.length === 0 ? (
            <p className="text-sm text-ink-muted">
              This asset has no meters. Add one under Assets.
            </p>
          ) : (
            <>
              <Field label="Meter">
                <select
                  className={selectClass}
                  required
                  value={draft.meterID}
                  onChange={(e) => set("meterID", e.target.value)}
                >
                  <option value="">Choose a meter</option>
                  {meters.map((m) => (
                    <option key={m.id} value={m.id}>
                      {m.name} ({m.unit})
                    </option>
                  ))}
                </select>
              </Field>
              <div className="grid gap-4 sm:grid-cols-2">
                <Field label="Every">
                  <input
                    className={inputClass}
                    type="number"
                    min={1}
                    value={draft.threshold}
                    onChange={(e) => set("threshold", Number(e.target.value))}
                  />
                </Field>
                <Field label="Or every N days" hint="Whichever comes first.">
                  <input
                    className={inputClass}
                    type="number"
                    min={0}
                    value={draft.meterIntervalDays}
                    onChange={(e) =>
                      set("meterIntervalDays", Number(e.target.value))
                    }
                  />
                </Field>
              </div>
            </>
          )}
        </div>
      )}

      {draft.kind !== "unscheduled" && (
        <div className="space-y-3">
          <label className="flex items-center gap-2 text-sm">
            <input
              type="checkbox"
              checked={!draft.allDay}
              onChange={(e) => set("allDay", !e.target.checked)}
            />
            Set a time
          </label>
          {!draft.allDay && (
            <Field label="Time of day">
              <input
                className={inputClass}
                type="time"
                required
                value={draft.localTime}
                onChange={(e) => set("localTime", e.target.value)}
              />
            </Field>
          )}
        </div>
      )}

      {householdID && draft.kind !== "unscheduled" && (
        <NextDates householdID={householdID} draft={draft} />
      )}

      {draft.kind !== "unscheduled" && (
        <div>
          <button
            type="button"
            onClick={() => setShowAdvanced((v) => !v)}
            className="rounded-sm text-sm text-ink-faint underline decoration-line-strong/60 underline-offset-2 transition-colors hover:text-ink hover:decoration-ink"
          >
            {showAdvanced ? "Hide" : "Show"} seasons and day shifting
          </button>

          {showAdvanced && (
            <div className="mt-3 space-y-4 rounded-md bg-surface-sunken p-3">
              <Field
                label="Due window"
                hint="Days after the due date it still counts as on time. 0 means the day itself."
              >
                <input
                  className={inputClass}
                  type="number"
                  min={0}
                  value={draft.windowDays}
                  onChange={(e) => set("windowDays", Number(e.target.value))}
                />
              </Field>

              <Field label="If it lands on a weekend">
                <select
                  className={selectClass}
                  value={draft.shift}
                  onChange={(e) =>
                    set("shift", e.target.value as ScheduleDraft["shift"])
                  }
                >
                  <option value="none">Leave it there</option>
                  <option value="next_business_day">
                    Move to the next working day
                  </option>
                  <option value="previous_business_day">
                    Move to the previous working day
                  </option>
                </select>
              </Field>

              <div className="grid gap-4 sm:grid-cols-2">
                <Field
                  label="Season starts"
                  hint="MM-DD, or leave both empty for all year."
                >
                  <input
                    className={inputClass}
                    placeholder="03-01"
                    value={draft.seasonStart}
                    onChange={(e) => set("seasonStart", e.target.value)}
                  />
                </Field>
                <Field label="Season ends" hint="MM-DD">
                  <input
                    className={inputClass}
                    placeholder="11-30"
                    value={draft.seasonEnd}
                    onChange={(e) => set("seasonEnd", e.target.value)}
                  />
                </Field>
              </div>
            </div>
          )}
        </div>
      )}
    </div>
  );
}

/** todayLocal is the viewer's date, not UTC's.
 *
 * toISOString() converts to UTC first, so anyone east or west of it creating a
 * one-time task near midnight would get yesterday or tomorrow by default. */
function todayLocal(): string {
  const now = new Date();
  const pad = (n: number) => String(n).padStart(2, "0");
  return `${now.getFullYear()}-${pad(now.getMonth() + 1)}-${pad(now.getDate())}`;
}

const freqUnits: Record<Freq, string> = {
  DAILY: "day",
  WEEKLY: "week",
  MONTHLY: "month",
  YEARLY: "year",
};

// Spelled out rather than built from the unit above: "day" plus "ly" is
// "dayly".
const freqLabels: Record<Freq, string> = {
  DAILY: "Daily",
  WEEKLY: "Weekly",
  MONTHLY: "Monthly",
  YEARLY: "Yearly",
};

/** Common patterns, so the usual answer is one click rather than a rule.
 *
 * These are the chores a household actually has. Anything not here is two or
 * three controls away in the builder below. */
const presets: [string, string][] = [
  ["Every day", "FREQ=DAILY"],
  ["Every week", "FREQ=WEEKLY;BYDAY=MO"],
  ["Every 2 weeks", "FREQ=WEEKLY;INTERVAL=2;BYDAY=MO"],
  ["Weekdays", "FREQ=WEEKLY;BYDAY=MO,TU,WE,TH,FR"],
  ["Every month", "FREQ=MONTHLY;BYMONTHDAY=1"],
  ["Every 3 months", "FREQ=MONTHLY;INTERVAL=3;BYMONTHDAY=1"],
  ["First Saturday", "FREQ=MONTHLY;BYDAY=1SA"],
  ["Last day-ish (28th)", "FREQ=MONTHLY;BYMONTHDAY=28"],
  ["Every 6 months", "FREQ=MONTHLY;INTERVAL=6;BYMONTHDAY=1"],
  ["Every year", "FREQ=YEARLY;BYMONTH=3;BYMONTHDAY=15"],
];

/** RecurrenceField builds the rule with controls, and keeps the raw field for
 *  the rest of RFC 5545.
 *
 *  It opens in advanced mode when the stored rule uses something the builder
 *  has no control for, because showing the builder would drop that part on
 *  the next save. */
function RecurrenceField({
  rrule,
  onChange,
}: {
  rrule: string;
  onChange: (rrule: string) => void;
}) {
  const parsed = fromRRule(rrule);
  // Whether the user asked for the raw field. A rule the builder cannot show
  // forces it regardless: rendering controls for a rule they do not describe
  // would replace it the moment anyone touched one.
  const [preferAdvanced, setPreferAdvanced] = useState(false);
  const [showHelp, setShowHelp] = useState(false);
  const advanced = preferAdvanced || parsed === null;
  const recurrence = parsed ?? defaultRecurrence();

  const set = <K extends keyof Recurrence>(key: K, value: Recurrence[K]) =>
    onChange(toRRule({ ...recurrence, [key]: value }));

  const toggleDay = (day: Weekday) => {
    const has = recurrence.byDay.includes(day);
    const next = has
      ? recurrence.byDay.filter((d) => d !== day)
      : [...recurrence.byDay, day];
    // Never all-off: a weekly rule with no day falls back to the start date,
    // which is not something anyone picks on purpose.
    if (next.length === 0) return;
    set("byDay", next);
  };

  const warning = parsed ? monthDayWarning(parsed) : null;

  return (
    <div className="space-y-3 rounded-md bg-surface-sunken p-3">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <span className="text-sm font-medium text-ink">Repeats</span>
        <div className="flex gap-3 text-xs">
          <button
            type="button"
            className="rounded-sm text-ink-muted underline decoration-line-strong/60 underline-offset-2 transition-colors hover:text-ink hover:decoration-ink"
            onClick={() => setShowHelp((v) => !v)}
          >
            {showHelp ? "Hide examples" : "Examples"}
          </button>
          <button
            type="button"
            className="rounded-sm text-ink-muted underline decoration-line-strong/60 underline-offset-2 transition-colors hover:text-ink hover:decoration-ink"
            onClick={() => {
              if (!advanced) {
                setPreferAdvanced(true);
                return;
              }
              // Going back to the picker from a rule it cannot show has to
              // replace that rule, so say what it becomes by doing it visibly
              // rather than leaving controls that disagree with the rule.
              setPreferAdvanced(false);
              if (parsed === null) onChange(toRRule(defaultRecurrence()));
            }}
          >
            {advanced ? "Use the picker" : "Advanced"}
          </button>
        </div>
      </div>

      {!advanced && (
        <>
          <div className="flex flex-wrap gap-1">
            {presets.map(([label, rule]) => (
              <button
                key={label}
                type="button"
                className={
                  "rounded-full border px-2.5 py-1 text-xs transition " +
                  (rrule === rule
                    ? "border-accent bg-accent-wash text-accent"
                    : "border-line text-ink-muted hover:bg-surface-hover")
                }
                onClick={() => onChange(rule)}
              >
                {label}
              </button>
            ))}
          </div>

          <div className="grid gap-3 sm:grid-cols-2">
            <Field label="Frequency">
              <select
                className={selectClass}
                value={recurrence.freq}
                onChange={(e) => {
                  const freq = e.target.value as Freq;
                  // Monthly needs one of its two shapes chosen, and a fresh
                  // yearly rule needs a month, so rebuild from the default
                  // rather than carrying half a rule across.
                  onChange(
                    toRRule({ ...defaultRecurrence(), ...recurrence, freq }),
                  );
                }}
              >
                {(Object.keys(freqLabels) as Freq[]).map((f) => (
                  <option key={f} value={f}>
                    {freqLabels[f]}
                  </option>
                ))}
              </select>
            </Field>

            <Field
              label={`Every N ${freqUnits[recurrence.freq]}s`}
              hint="1 means every one."
            >
              <input
                className={inputClass}
                type="number"
                min={1}
                max={999}
                value={recurrence.interval}
                onChange={(e) =>
                  set("interval", Math.max(1, Number(e.target.value) || 1))
                }
              />
            </Field>
          </div>

          {recurrence.freq === "WEEKLY" && (
            <fieldset>
              <legend className="mb-1 text-sm font-medium text-ink">On</legend>
              <div className="flex flex-wrap gap-1">
                {weekdays.map((day) => (
                  <button
                    key={day}
                    type="button"
                    aria-pressed={recurrence.byDay.includes(day)}
                    className={
                      "rounded-md border px-2.5 py-1 text-xs transition " +
                      (recurrence.byDay.includes(day)
                        ? "border-accent bg-accent-wash text-accent"
                        : "border-line text-ink-muted hover:bg-surface-hover")
                    }
                    onClick={() => toggleDay(day)}
                  >
                    {weekdayNames[day].slice(0, 3)}
                  </button>
                ))}
              </div>
            </fieldset>
          )}

          {recurrence.freq === "MONTHLY" && (
            <div className="space-y-3">
              <div className="flex flex-wrap gap-4 text-sm">
                {(["day", "weekday"] as const).map((mode) => (
                  <label key={mode} className="flex items-center gap-2">
                    <input
                      type="radio"
                      checked={recurrence.monthlyMode === mode}
                      onChange={() => set("monthlyMode", mode)}
                    />
                    {mode === "day" ? "On a date" : "On a weekday"}
                  </label>
                ))}
              </div>

              {recurrence.monthlyMode === "day" ? (
                <Field label="Day of the month">
                  <input
                    className={inputClass}
                    type="number"
                    min={1}
                    max={31}
                    value={recurrence.monthDay}
                    onChange={(e) =>
                      set(
                        "monthDay",
                        Math.min(31, Math.max(1, Number(e.target.value) || 1)),
                      )
                    }
                  />
                </Field>
              ) : (
                <div className="grid gap-3 sm:grid-cols-2">
                  <Field label="Which one">
                    <select
                      className={selectClass}
                      value={recurrence.nth}
                      onChange={(e) => set("nth", Number(e.target.value))}
                    >
                      {ordinals.map(([n, label]) => (
                        <option key={n} value={n}>
                          {label.replace(/^./, (c) => c.toUpperCase())}
                        </option>
                      ))}
                    </select>
                  </Field>
                  <Field label="Weekday">
                    <select
                      className={selectClass}
                      value={recurrence.nthDay}
                      onChange={(e) => set("nthDay", e.target.value as Weekday)}
                    >
                      {weekdays.map((d) => (
                        <option key={d} value={d}>
                          {weekdayNames[d]}
                        </option>
                      ))}
                    </select>
                  </Field>
                </div>
              )}
            </div>
          )}

          {recurrence.freq === "YEARLY" && (
            <div className="grid gap-3 sm:grid-cols-2">
              <Field label="Month">
                <select
                  className={selectClass}
                  value={recurrence.month}
                  onChange={(e) => set("month", Number(e.target.value))}
                >
                  {monthNames.map((name, i) => (
                    <option key={name} value={i + 1}>
                      {name}
                    </option>
                  ))}
                </select>
              </Field>
              <Field label="Day">
                <input
                  className={inputClass}
                  type="number"
                  min={1}
                  max={31}
                  value={recurrence.monthDay}
                  onChange={(e) =>
                    set(
                      "monthDay",
                      Math.min(31, Math.max(1, Number(e.target.value) || 1)),
                    )
                  }
                />
              </Field>
            </div>
          )}

          {parsed && (
            <p className="text-sm text-ink">
              <span className="text-ink-faint">Rule: </span>
              {describeRecurrence(parsed)}
            </p>
          )}
          {warning && <Notice tone="warn">{warning}</Notice>}
        </>
      )}

      {advanced && parsed === null && rrule.trim() !== "" && (
        <p className="text-xs text-ink-faint">
          The picker has no control for this rule, so it is shown as written.
          Switching to the picker will replace it.
        </p>
      )}

      {advanced && (
        <Field
          label="Recurrence rule"
          hint="RFC 5545 RRULE. The time of day comes from the field above, so BYHOUR and BYMINUTE are ignored. A rule has no start date, so COUNT counts from 1970."
        >
          <input
            className={inputClass}
            required
            spellCheck={false}
            value={rrule}
            onChange={(e) => onChange(e.target.value)}
          />
        </Field>
      )}

      {showHelp && <RecurrenceHelp onPick={onChange} />}
    </div>
  );
}

/** RecurrenceHelp is the reference someone needs the first time. Each example
 *  is a button, because reading the rule is the hard part and copying it by
 *  hand is the other hard part. */
function RecurrenceHelp({ onPick }: { onPick: (rrule: string) => void }) {
  const rows: [string, string][] = [
    ["Every day", "FREQ=DAILY"],
    ["Every third day", "FREQ=DAILY;INTERVAL=3"],
    ["Every Tuesday", "FREQ=WEEKLY;BYDAY=TU"],
    ["Every Monday and Thursday", "FREQ=WEEKLY;BYDAY=MO,TH"],
    ["Every other Friday", "FREQ=WEEKLY;INTERVAL=2;BYDAY=FR"],
    ["The 1st of each month", "FREQ=MONTHLY;BYMONTHDAY=1"],
    ["The first Saturday of each month", "FREQ=MONTHLY;BYDAY=1SA"],
    ["The last Friday of each month", "FREQ=MONTHLY;BYDAY=-1FR"],
    ["Quarterly, on the 1st", "FREQ=MONTHLY;INTERVAL=3;BYMONTHDAY=1"],
    ["March 15 each year", "FREQ=YEARLY;BYMONTH=3;BYMONTHDAY=15"],
    ["March and November, on the 1st", "FREQ=YEARLY;BYMONTH=3,11;BYMONTHDAY=1"],
  ];

  return (
    <div className="space-y-2 rounded-md border border-line p-3">
      <p className="text-sm text-ink-muted">
        A recurrence rule says when something comes round. Pick one to use it,
        then adjust it.
      </p>
      <ul className="divide-y divide-line-soft text-sm">
        {rows.map(([label, rule]) => (
          <li key={rule} className="flex items-center gap-3 py-1.5">
            <span className="flex-1">{label}</span>
            <code className="hidden text-xs text-ink-faint sm:block">
              {rule}
            </code>
            <Button
              type="button"
              variant="ghost"
              size="sm"
              onClick={() => onPick(rule)}
            >
              Use
            </Button>
          </li>
        ))}
      </ul>
      <p className="text-xs text-ink-faint">
        The full grammar is{" "}
        <a
          className="text-accent underline decoration-accent/35 underline-offset-2 hover:decoration-accent"
          href="https://www.rfc-editor.org/rfc/rfc5545#section-3.3.10"
          target="_blank"
          rel="noreferrer noopener"
        >
          RFC 5545 section 3.3.10
        </a>
        . Upkeepd takes the dates a rule produces and applies the time of day
        from this form, so BYHOUR and BYMINUTE do nothing. A rule has no start
        date, so COUNT is counted from 1970 and will not do what you expect;
        UNTIL takes a real date and works.
      </p>
    </div>
  );
}

/** NextDates answers "so when does it actually run?".
 *
 * The dates come from the server, which runs the same NextDue the scheduler
 * runs on the same schedule the task would store. Computing them here would be
 * a second implementation of the recurrence rules, and the one people trust is
 * whichever is on screen. */
function NextDates({
  householdID,
  draft,
}: {
  householdID: string;
  draft: ScheduleDraft;
}) {
  const [dates, setDates] = useState<string[]>([]);
  const [forecast, setForecast] = useState(false);
  const [error, setError] = useState("");

  // Serialized so the effect re-runs on a real change rather than on every
  // keystroke that rebuilds an equal object.
  const key = JSON.stringify(buildSchedule(draft));

  useEffect(() => {
    let cancelled = false;
    // Debounced: the rule is edited a character at a time in advanced mode.
    const timer = setTimeout(async () => {
      try {
        const out = await api.previewSchedule(
          householdID,
          JSON.parse(key) as Schedule,
        );
        if (cancelled) return;
        setDates(out.dates);
        setForecast(out.forecast);
        setError("");
      } catch (err) {
        if (cancelled) return;
        setDates([]);
        setError(
          err instanceof ApiError ? err.message : "That schedule is not valid.",
        );
      }
    }, 300);
    return () => {
      cancelled = true;
      clearTimeout(timer);
    };
  }, [householdID, key]);

  if (error) return <Notice tone="warn">{error}</Notice>;
  if (dates.length === 0) return null;

  // Only a fixed rule and a one-time date are knowable in advance. The other
  // two depend on something that has not happened yet, and a bare list of
  // dates would read as a promise the schedule does not make.
  const heading =
    draft.kind === "one_time"
      ? "Due"
      : draft.kind === "after_completion"
        ? "Due first"
        : forecast
          ? "Next, if usage stays flat"
          : "Next";

  return (
    <div className="rounded-md border border-line p-3">
      <p className="text-xs font-medium uppercase tracking-wide text-ink-faint">
        {heading}
      </p>
      <ul className="mt-1 space-y-0.5 text-sm text-ink">
        {dates.map((iso) => (
          <li key={iso}>{formatDue(iso, draft.allDay)}</li>
        ))}
      </ul>
      {draft.kind === "after_completion" && (
        <p className="mt-1 text-xs text-ink-faint">
          {`After the first due date, it comes round ${draft.intervalDays} day${draft.intervalDays === 1 ? "" : "s"} from each time it is marked done.`}
        </p>
      )}
      {forecast && (
        <p className="mt-1 text-xs text-ink-faint">
          A usage schedule also waits on readings nobody has entered yet, so
          these are the time limit only.
        </p>
      )}
    </div>
  );
}

function formatDue(iso: string, allDay: boolean): string {
  // The server writes the date in the household's zone. Parsing the whole
  // instant would move an all-day date by the viewer's own offset.
  const d = new Date(allDay ? `${iso.slice(0, 10)}T00:00:00` : iso);
  if (Number.isNaN(d.getTime())) return iso;
  if (allDay) {
    return d.toLocaleDateString(undefined, {
      weekday: "short",
      year: "numeric",
      month: "short",
      day: "numeric",
    });
  }
  return d.toLocaleString(undefined, {
    weekday: "short",
    year: "numeric",
    month: "short",
    day: "numeric",
    hour: "numeric",
    minute: "2-digit",
  });
}
