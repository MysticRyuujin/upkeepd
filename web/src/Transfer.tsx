import { useState } from "react";
import { ApiError, api, type ImportResult } from "./api";
import { Alert, Card, Notice } from "./ui";

/** Export and import a whole household.
 *
 * The argument for this is not convenience. Centriq shut down in January 2025
 * and took its users' data with it; the tools that rescued those users did it
 * by reading a file. A self-hosted app that cannot hand your data back is only
 * a nicer kind of lock-in.
 */
export function Transfer({
  householdID,
  onImported,
}: {
  householdID: string;
  onImported: () => void;
}) {
  const [error, setError] = useState("");
  const [result, setResult] = useState<ImportResult | null>(null);
  const [busy, setBusy] = useState(false);

  return (
    <Card>
      <h2 className="text-base font-semibold text-ink">Export and import</h2>
      <p className="mt-1 text-sm text-ink-muted">
        The export is plain JSON: every asset, meter reading, task, schedule,
        and completion. Importing one always creates a new household, so it
        never overwrites what you have.
      </p>

      <Alert>{error}</Alert>

      {result && (
        <div className="mt-3 space-y-2">
          <Notice tone="success">
            Imported {result.assets} assets, {result.meters} meters,{" "}
            {result.meter_readings} readings, and {result.tasks} tasks into a
            new household.
          </Notice>
          {result.warnings.length > 0 && (
            <div className="rounded-md bg-warn-wash p-3 text-sm text-warn">
              <p className="font-medium">Some records were skipped:</p>
              <ul className="mt-1 list-disc space-y-0.5 pl-5">
                {result.warnings.map((w, i) => (
                  <li key={i}>{w}</li>
                ))}
              </ul>
            </div>
          )}
        </div>
      )}

      <div className="mt-3 flex flex-wrap gap-2">
        {/* A plain link, not a fetch: the browser's own download handling gets
 the filename from Content-Disposition and streams to disk. */}
        <a
          className="inline-flex items-center rounded-md border border-line bg-surface px-3 py-2 text-sm font-medium text-ink transition hover:bg-surface-sunken"
          href={api.exportURL(householdID)}
        >
          Export this household
        </a>

        <label className="inline-flex cursor-pointer items-center rounded-md border border-line bg-surface px-3 py-2 text-sm font-medium text-ink transition hover:bg-surface-sunken">
          {busy ? "Importing…" : "Import a file"}
          <input
            type="file"
            accept="application/json,.json"
            className="sr-only"
            disabled={busy}
            onChange={async (e) => {
              const file = e.target.files?.[0];
              e.target.value = "";
              if (!file) return;

              setBusy(true);
              setError("");
              setResult(null);
              try {
                const doc: unknown = JSON.parse(await file.text());
                setResult(await api.importHousehold(doc));
                onImported();
              } catch (err) {
                if (err instanceof ApiError) setError(err.message);
                else if (err instanceof SyntaxError)
                  setError("That file is not valid JSON.");
                else setError("Could not read that file.");
              } finally {
                setBusy(false);
              }
            }}
          />
        </label>
      </div>

      <p className="mt-3 text-xs text-ink-faint">
        Photos and documents are not in the JSON. They live on the server's data
        volume, which the backup script covers.
      </p>
    </Card>
  );
}
