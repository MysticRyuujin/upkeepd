import { useCallback, useEffect, useState } from "react";
import { ApiError, api, type TaskCategory } from "./api";
import { Alert, Button, Card, Field, inputClass, useConfirm } from "./ui";

/** TaskCategories manages the labels that group tasks in the agenda and scope
 *  a calendar feed. They do not apply to assets, which carry an asset type. */
export function TaskCategories({
  householdID,
  canManage,
}: {
  householdID: string;
  canManage: boolean;
}) {
  const [categories, setCategories] = useState<TaskCategory[]>([]);
  const [name, setName] = useState("");
  const [error, setError] = useState("");

  const load = useCallback(async () => {
    try {
      setCategories(await api.taskCategories(householdID));
      setError("");
    } catch (err) {
      setError(messageOf(err, "Could not load task categories."));
    }
  }, [householdID]);

  useEffect(() => {
    void load();
  }, [load]);

  return (
    <Card>
      <h2 className="text-base font-semibold text-ink">Task categories</h2>
      <p className="mt-1 text-sm text-ink-muted">
        Categories group tasks in the agenda and the calendar. They apply to
        tasks only.
      </p>
      {!canManage && (
        <p className="mt-2 text-sm text-ink-muted">
          Every member sees these, so only an owner or admin can change them.
        </p>
      )}
      <Alert>{error}</Alert>

      {canManage && (
        <form
          className="mt-3 flex items-end gap-2"
          onSubmit={async (event) => {
            event.preventDefault();
            try {
              await api.createTaskCategory(householdID, name);
              setName("");
              await load();
            } catch (err) {
              setError(messageOf(err, "Could not add the category."));
            }
          }}
        >
          <div className="flex-1">
            <Field label="New category">
              <input
                className={inputClass}
                required
                value={name}
                onChange={(e) => setName(e.target.value)}
              />
            </Field>
          </div>
          <Button type="submit">Add</Button>
        </form>
      )}

      <ul className="mt-4 divide-y divide-line-soft border-t border-line-soft">
        {categories.map((category) => (
          <CategoryRow
            key={category.id}
            householdID={householdID}
            category={category}
            canManage={canManage}
            onChanged={load}
            onError={setError}
          />
        ))}
      </ul>
    </Card>
  );
}

function CategoryRow({
  householdID,
  category,
  canManage,
  onChanged,
  onError,
}: {
  householdID: string;
  category: TaskCategory;
  canManage: boolean;
  onChanged: () => Promise<void>;
  onError: (message: string) => void;
}) {
  const [name, setName] = useState(category.name);
  const { confirm, dialog } = useConfirm();
  const changed = name.trim() !== category.name;

  return (
    <li className="flex items-center gap-2 py-2 last:pb-0">
      <input
        className={inputClass}
        aria-label={`Category name for ${category.name}`}
        value={name}
        disabled={!canManage}
        onChange={(event) => setName(event.target.value)}
      />
      {canManage && (
        <>
          <Button
            variant="secondary"
            disabled={!changed || !name.trim()}
            onClick={async () => {
              try {
                await api.updateTaskCategory(householdID, {
                  ...category,
                  name: name.trim(),
                });
                await onChanged();
              } catch (err) {
                onError(messageOf(err, "Could not rename the category."));
              }
            }}
          >
            Save
          </Button>
          <Button
            variant="danger"
            onClick={async () => {
              // A task losing its category is harmless. A category-scoped feed
              // is deleted with it, and whoever subscribed to that calendar
              // simply stops receiving it, so both counts are named first.
              let body = `"${category.name}" will be removed.`;
              try {
                const use = await api.taskCategoryUse(householdID, category.id);
                const parts: string[] = [];
                if (use.tasks > 0) {
                  parts.push(
                    `${use.tasks} task${use.tasks === 1 ? "" : "s"} will become uncategorized`,
                  );
                }
                if (use.feeds > 0) {
                  parts.push(
                    `${use.feeds} calendar feed${use.feeds === 1 ? "" : "s"} scoped to it will be deleted, and any calendar subscribed to those stops updating`,
                  );
                }
                if (parts.length > 0) body += ` ${parts.join(", and ")}.`;
              } catch {
                body += " Its tasks will become uncategorized.";
              }
              if (!(await confirm("Delete this category?", body))) return;
              try {
                await api.deleteTaskCategory(householdID, category.id);
                await onChanged();
              } catch (err) {
                onError(messageOf(err, "Could not delete the category."));
              }
            }}
          >
            Delete
          </Button>
        </>
      )}
      {dialog}
    </li>
  );
}

function messageOf(err: unknown, fallback: string): string {
  return err instanceof ApiError ? err.message : fallback;
}
