import { useState } from "react";
import { ApiError, api, type AgendaEntry } from "./api";
import { Button, Field, Modal, cx, inputClass } from "./ui";
import { CheckIcon, ClockIcon, SkipIcon } from "./icons";

/** Done, Snooze and Skip, shared by the agenda and the calendar.
 *
 * The calendar showed a chore but offered nothing to do about it, which made
 * it a read-only curiosity. The same three actions belong wherever an
 * occurrence is visible.
 */
export function useOccurrenceActions(onChanged: () => Promise<void> | void) {
  const [busy, setBusy] = useState<string | null>(null);
  const [error, setError] = useState("");
  const [snoozing, setSnoozing] = useState<AgendaEntry | null>(null);

  async function run(entry: AgendaEntry, fn: () => Promise<unknown>) {
    setBusy(entry.occurrence.id);
    setError("");
    try {
      await fn();
      await onChanged();
    } catch (err) {
      setError(err instanceof ApiError ? err.message : "That did not work.");
    } finally {
      setBusy(null);
    }
  }

  const complete = (entry: AgendaEntry) =>
    run(entry, () => api.complete(entry.household_id, entry.occurrence.id));

  const skip = (entry: AgendaEntry) =>
    run(entry, () =>
      api.skip(entry.household_id, entry.occurrence.id, "skipped"),
    );

  const dialog = snoozing ? (
    <SnoozeDialog
      entry={snoozing}
      onClose={() => setSnoozing(null)}
      onSnooze={async (opts) => {
        const entry = snoozing;
        setSnoozing(null);
        await run(entry, () =>
          api.snooze(entry.household_id, entry.occurrence.id, opts),
        );
      }}
    />
  ) : null;

  return {
    busy,
    error,
    setError,
    complete,
    skip,
    startSnooze: setSnoozing,
    dialog,
  };
}

/** Actions renders the three things you can do to one occurrence.
 *
 * Drawn glyphs rather than three worded buttons. A word costs about eighty
 * pixels of row, and a filled accent button repeated down a list of twenty
 * chores stops meaning "the important one". The names are still there for a
 * screen reader and for a cursor that rests. */
export function OccurrenceActions({
  entry,
  busy,
  onComplete,
  onSnooze,
  onSkip,
  compact = false,
}: {
  entry: AgendaEntry;
  busy: string | null;
  onComplete: (entry: AgendaEntry) => void;
  onSnooze: (entry: AgendaEntry) => void;
  onSkip: (entry: AgendaEntry) => void;
  compact?: boolean;
}) {
  const working = busy === entry.occurrence.id;
  const box = compact ? "size-8" : "size-9";
  const glyph = compact ? 16 : 18;

  if (working) {
    return (
      <div
        className={cx("flex items-center justify-center", box)}
        role="status"
        aria-label="Working"
      >
        <svg
          width={glyph}
          height={glyph}
          viewBox="0 0 24 24"
          fill="none"
          aria-hidden="true"
          className="animate-spin text-ink-faint"
        >
          <circle
            cx="12"
            cy="12"
            r="9"
            stroke="currentColor"
            strokeOpacity="0.25"
            strokeWidth="2.5"
          />
          <path
            d="M21 12a9 9 0 0 0-9-9"
            stroke="currentColor"
            strokeWidth="2.5"
            strokeLinecap="round"
          />
        </svg>
      </div>
    );
  }

  const base = cx(
    "ui-btn flex items-center justify-center rounded-md",
    "transition-colors duration-150 ease-out",
    box,
  );

  return (
    <div className="flex items-center gap-0.5">
      <button
        type="button"
        onClick={() => onComplete(entry)}
        aria-label={`Mark "${entry.task.title}" done`}
        title="Done"
        className={cx(
          base,
          "text-ink-faint hover:bg-accent-wash hover:text-accent",
        )}
      >
        <CheckIcon size={glyph} />
      </button>
      <button
        type="button"
        onClick={() => onSnooze(entry)}
        aria-label={`Snooze "${entry.task.title}"`}
        title="Snooze"
        className={cx(
          base,
          "text-ink-faint hover:bg-surface-hover hover:text-ink",
        )}
      >
        <ClockIcon size={glyph} />
      </button>
      <button
        type="button"
        onClick={() => onSkip(entry)}
        aria-label={`Skip "${entry.task.title}"`}
        title="Skip"
        className={cx(
          base,
          "text-ink-faint hover:bg-surface-hover hover:text-ink",
        )}
      >
        <SkipIcon size={glyph} />
      </button>
    </div>
  );
}

function SnoozeDialog({
  entry,
  onClose,
  onSnooze,
}: {
  entry: AgendaEntry;
  onClose: () => void;
  onSnooze: (opts: { days?: number; until?: string }) => void;
}) {
  const [date, setDate] = useState("");

  const preset = entry.task.snooze_default_days;
  const choices: [string, number][] = [
    ["Tomorrow", 1],
    ["In 3 days", 3],
    ["Next week", 7],
    ["In a month", 30],
  ];

  return (
    <Modal title={`Snooze "${entry.task.title}"`} onClose={onClose}>
      <div className="space-y-4">
        {preset && (
          <Button className="w-full" onClick={() => onSnooze({})}>
            Use this task's default, {preset} {preset === 1 ? "day" : "days"}
          </Button>
        )}

        <div className="grid grid-cols-2 gap-2">
          {choices.map(([label, days]) => (
            <Button
              key={days}
              variant="secondary"
              onClick={() => onSnooze({ days })}
            >
              {label}
            </Button>
          ))}
        </div>

        <form
          className="flex items-end gap-2 border-t border-line pt-4"
          onSubmit={(e) => {
            e.preventDefault();
            if (!date) return;
            // Midday, so a timezone offset either way stays on the chosen day.
            onSnooze({ until: new Date(`${date}T12:00:00`).toISOString() });
          }}
        >
          <div className="flex-1">
            <Field label="Or pick a date">
              <input
                className={inputClass}
                type="date"
                value={date}
                min={todayLocal()}
                onChange={(e) => setDate(e.target.value)}
              />
            </Field>
          </div>
          <Button type="submit" disabled={!date}>
            Snooze
          </Button>
        </form>
      </div>
    </Modal>
  );
}

/** todayLocal is the viewer's date. toISOString() would give UTC's, which is
 *  the wrong minimum for anyone whose local date differs. */
function todayLocal(): string {
  const now = new Date();
  const pad = (n: number) => String(n).padStart(2, "0");
  return `${now.getFullYear()}-${pad(now.getMonth() + 1)}-${pad(now.getDate())}`;
}
