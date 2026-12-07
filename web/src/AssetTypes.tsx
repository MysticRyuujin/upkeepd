import { useEffect, useMemo, useState } from "react";
import {
  ApiError,
  api,
  type AssetType,
  type AssetTypeCatalogEntry,
  type AssetTypeCatalogUpdatePreview,
  type AssetTypeField,
  type FieldType,
} from "./api";
import {
  Alert,
  Button,
  Card,
  Empty,
  Field,
  Modal,
  Pill,
  SectionTitle,
  Spinner,
  inputClass,
  selectClass,
  useConfirm,
} from "./ui";

const fieldTypeLabels: Record<FieldType, string> = {
  text: "Text",
  number: "Number",
  date: "Date",
  url: "Link",
  boolean: "Yes or no",
  select: "Choice",
  note: "Long text",
  address: "Address",
};

interface EditorDraft {
  assetType: AssetType | null;
  name: string;
  fields: AssetTypeField[];
}

export function AssetTypes({
  householdID,
  types,
  canManage,
  onChanged,
}: {
  householdID: string;
  types: AssetType[];
  canManage: boolean;
  onChanged: () => Promise<void>;
}) {
  const [editing, setEditing] = useState<EditorDraft | null>(null);
  const [showCatalog, setShowCatalog] = useState(false);
  const [updating, setUpdating] = useState<AssetType | null>(null);
  const [error, setError] = useState("");
  const { confirm, dialog } = useConfirm();

  if (editing) {
    return (
      <AssetTypeEditor
        householdID={householdID}
        assetType={editing.assetType}
        initialName={editing.name}
        initialFields={editing.fields}
        onCancel={() => setEditing(null)}
        onSaved={async () => {
          setEditing(null);
          await onChanged();
        }}
      />
    );
  }

  return (
    <div className="space-y-4">
      <Alert>{error}</Alert>

      <div className="flex items-center justify-between gap-3">
        <SectionTitle count={types.length}>Asset types</SectionTitle>
        {canManage && (
          <div className="flex gap-2">
            <Button variant="secondary" onClick={() => setShowCatalog(true)}>
              Add from catalog
            </Button>
            <Button
              onClick={() =>
                setEditing({ assetType: null, name: "", fields: [] })
              }
            >
              New custom type
            </Button>
          </div>
        )}
      </div>

      <p className="text-sm text-ink-faint">
        A type decides which details an asset carries: a vehicle has a VIN, an
        appliance has a model number. Edit any of these, or add your own.
      </p>

      {!canManage && (
        <p className="text-sm text-ink-muted">
          Every member's asset forms use these, so only an owner or admin can
          change them.
        </p>
      )}

      {types.length === 0 && (
        <Empty
          title="No types yet"
          hint="Add one to start recording details on your assets."
        />
      )}

      <ul className="space-y-2">
        {types.map((assetType) => (
          <li key={assetType.id}>
            <Card>
              <div className="flex items-start gap-3">
                <div className="min-w-0 flex-1">
                  <div className="flex items-center gap-2">
                    <p className="font-medium">{assetType.name}</p>
                    {assetType.catalog_slug && <Pill>Catalog</Pill>}
                  </div>
                  <p className="mt-0.5 text-sm text-ink-faint">
                    {assetType.fields.length === 0
                      ? "No fields"
                      : assetType.fields.map((f) => f.label).join(", ")}
                  </p>
                </div>
                {canManage && (
                  <>
                    <Button
                      variant="secondary"
                      onClick={() =>
                        setEditing({
                          assetType,
                          name: assetType.name,
                          fields: assetType.fields,
                        })
                      }
                    >
                      Edit
                    </Button>
                    <Button
                      variant="secondary"
                      onClick={() =>
                        setEditing({
                          assetType: null,
                          name: `${assetType.name} copy`,
                          fields: assetType.fields.map((field) => ({
                            ...field,
                            ...(field.options
                              ? { options: [...field.options] }
                              : {}),
                          })),
                        })
                      }
                    >
                      Duplicate
                    </Button>
                    {assetType.catalog_update_available && (
                      <Button
                        variant="secondary"
                        onClick={() => setUpdating(assetType)}
                      >
                        Review update
                      </Button>
                    )}
                    <Button
                      variant="danger"
                      onClick={async () => {
                        if (
                          !(await confirm(
                            "Delete this type?",
                            `"${assetType.name}" will be removed. A type still in use cannot be deleted, so move its assets to another type first.`,
                          ))
                        ) {
                          return;
                        }
                        try {
                          await api.deleteAssetType(householdID, assetType.id);
                          await onChanged();
                        } catch (err) {
                          setError(
                            err instanceof ApiError
                              ? err.message
                              : "Could not delete it.",
                          );
                        }
                      }}
                    >
                      Delete
                    </Button>
                  </>
                )}
              </div>
            </Card>
          </li>
        ))}
      </ul>

      {dialog}
      {showCatalog && (
        <AssetTypeCatalogPicker
          householdID={householdID}
          onClose={() => setShowCatalog(false)}
          onInstalled={async () => {
            setShowCatalog(false);
            await onChanged();
          }}
        />
      )}
      {updating && (
        <CatalogUpdateDialog
          householdID={householdID}
          assetType={updating}
          onClose={() => setUpdating(null)}
          onApplied={async () => {
            setUpdating(null);
            await onChanged();
          }}
        />
      )}
    </div>
  );
}

export function AssetTypeCatalogPicker({
  householdID,
  onClose,
  onInstalled,
}: {
  householdID: string;
  onClose: () => void;
  onInstalled: (assetType: AssetType) => void | Promise<void>;
}) {
  const [entries, setEntries] = useState<AssetTypeCatalogEntry[] | null>(null);
  const [search, setSearch] = useState("");
  const [selected, setSelected] = useState<AssetTypeCatalogEntry | null>(null);
  const [name, setName] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    api
      .assetTypeCatalog(householdID)
      .then(setEntries)
      .catch((err) =>
        setError(
          err instanceof ApiError ? err.message : "Could not load the catalog.",
        ),
      );
  }, [householdID]);

  const filtered = useMemo(() => {
    const query = search.trim().toLowerCase();
    return (entries ?? []).filter(
      (item) =>
        !query ||
        item.name.toLowerCase().includes(query) ||
        item.family.toLowerCase().includes(query),
    );
  }, [entries, search]);
  const families = [...new Set(filtered.map((item) => item.family))];

  if (selected) {
    return (
      <Modal title={`Add ${selected.name}`} onClose={onClose}>
        <form
          className="space-y-4"
          onSubmit={async (event) => {
            event.preventDefault();
            setBusy(true);
            setError("");
            try {
              const installed = await api.installAssetTypeCatalogEntry(
                householdID,
                selected.slug,
                name.trim() === selected.name ? undefined : name,
              );
              await onInstalled(installed);
            } catch (err) {
              setError(
                err instanceof ApiError
                  ? err.message
                  : "Could not install that type.",
              );
            } finally {
              setBusy(false);
            }
          }}
        >
          <Alert>{error}</Alert>
          <Field label="Installed name">
            <input
              className={inputClass}
              required
              autoFocus
              value={name}
              onChange={(event) => setName(event.target.value)}
            />
          </Field>
          <p className="text-sm text-ink-faint">
            {selected.fields.length === 0
              ? "This type has no fields."
              : selected.fields.map((field) => field.label).join(", ")}
          </p>
          <div className="flex gap-2">
            <Button type="submit" disabled={busy}>
              {busy ? "Installing…" : "Install"}
            </Button>
            <Button
              type="button"
              variant="secondary"
              onClick={() => setSelected(null)}
            >
              Back
            </Button>
          </div>
        </form>
      </Modal>
    );
  }

  return (
    <Modal title="Add from catalog" onClose={onClose}>
      <div className="space-y-4">
        <Alert>{error}</Alert>
        <Field label="Search">
          <input
            className={inputClass}
            autoFocus
            value={search}
            onChange={(event) => setSearch(event.target.value)}
            placeholder="Refrigerator"
          />
        </Field>
        {!entries && !error && <Spinner />}
        {entries && filtered.length === 0 && (
          <Empty title="No matching types" hint="Try a broader name." />
        )}
        <div className="max-h-[60vh] space-y-5 overflow-y-auto pr-1">
          {families.map((family) => (
            <section key={family} className="space-y-2">
              <h3 className="text-sm font-semibold text-ink">{family}</h3>
              {filtered
                .filter((item) => item.family === family)
                .map((item) => (
                  <Card key={item.slug}>
                    <div className="flex items-start gap-3">
                      <div className="min-w-0 flex-1">
                        <p className="font-medium">{item.name}</p>
                        <p className="mt-1 text-sm text-ink-faint">
                          {item.fields.length === 0
                            ? "No fields"
                            : item.fields
                                .map((field) => field.label)
                                .join(", ")}
                        </p>
                      </div>
                      {item.installed_asset_type_id ? (
                        <Pill tone="success">Installed</Pill>
                      ) : (
                        <Button
                          variant="secondary"
                          onClick={() => {
                            setSelected(item);
                            setName(item.name);
                            setError("");
                          }}
                        >
                          Select
                        </Button>
                      )}
                    </div>
                  </Card>
                ))}
            </section>
          ))}
        </div>
      </div>
    </Modal>
  );
}

function CatalogUpdateDialog({
  householdID,
  assetType,
  onClose,
  onApplied,
}: {
  householdID: string;
  assetType: AssetType;
  onClose: () => void;
  onApplied: () => void | Promise<void>;
}) {
  const [preview, setPreview] = useState<AssetTypeCatalogUpdatePreview | null>(
    null,
  );
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    api
      .assetTypeCatalogUpdate(householdID, assetType.id)
      .then(setPreview)
      .catch((err) =>
        setError(
          err instanceof ApiError ? err.message : "Could not load the update.",
        ),
      );
  }, [householdID, assetType.id]);

  const count = (value: number) =>
    preview?.counts_capped ? `${value} or more` : String(value);

  return (
    <Modal title={`Update ${assetType.name}`} onClose={onClose}>
      <div className="space-y-4">
        <Alert>{error}</Alert>
        {!preview && !error && <Spinner />}
        {preview && !preview.available && (
          <p className="text-sm text-ink-muted">This type is current.</p>
        )}
        {preview?.available && (
          <>
            <p className="text-sm text-ink-muted">
              This replaces the installed field list. Your type name stays the
              same.
            </p>
            <ul className="space-y-1 text-sm text-ink-muted">
              {preview.changes.map((change) => (
                <li key={`${change.kind}-${change.key}`}>
                  {change.kind === "added" &&
                    `Add ${change.after?.label ?? change.key}`}
                  {change.kind === "removed" &&
                    `Remove ${change.before?.label ?? change.key}`}
                  {change.kind === "changed" &&
                    `Change ${change.after?.label ?? change.key}`}
                </li>
              ))}
            </ul>
            <div className="rounded-md bg-surface-sunken p-3 text-sm text-ink-muted">
              <p>{count(preview.affected_asset_count)} affected assets</p>
              <p>
                {count(preview.former_value_count)} values move to Former
                details
              </p>
              <p>{count(preview.invalid_value_count)} values need correction</p>
            </div>
            <div className="flex gap-2">
              <Button
                disabled={busy || preview.target_revision === null}
                onClick={async () => {
                  if (preview.target_revision === null) return;
                  setBusy(true);
                  setError("");
                  try {
                    await api.applyAssetTypeCatalogUpdate(
                      householdID,
                      assetType.id,
                      preview.target_revision,
                    );
                    await onApplied();
                  } catch (err) {
                    setError(
                      err instanceof ApiError
                        ? err.message
                        : "Could not apply the update.",
                    );
                  } finally {
                    setBusy(false);
                  }
                }}
              >
                {busy ? "Updating…" : "Apply update"}
              </Button>
              <Button variant="secondary" onClick={onClose}>
                Cancel
              </Button>
            </div>
          </>
        )}
      </div>
    </Modal>
  );
}

function AssetTypeEditor({
  householdID,
  assetType,
  initialName,
  initialFields,
  onCancel,
  onSaved,
}: {
  householdID: string;
  assetType: AssetType | null;
  initialName: string;
  initialFields: AssetTypeField[];
  onCancel: () => void;
  onSaved: () => Promise<void>;
}) {
  const [name, setName] = useState(initialName);
  const [fields, setFields] = useState<AssetTypeField[]>(initialFields);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);

  const removedRequired = (assetType?.fields ?? []).some(
    (before) =>
      !fields.some((after) => after.key === before.key) ||
      fields.some(
        (after) =>
          after.key === before.key &&
          (after.type !== before.type ||
            (after.required && !before.required) ||
            (after.type === "select" &&
              (before.options ?? []).some(
                (o) => !(after.options ?? []).includes(o),
              ))),
      ),
  );

  // A key that came with the form is what stored values are filed under, so
  // it never changes. A field added here has nothing stored and follows its
  // label. The type's removed fields count as taken: their values move to
  // Former details under the old key, and a reused key would claim them.
  const frozenKeys = new Set(initialFields.map((f) => f.key));
  const keyFor = (index: number, label: string) =>
    uniqueKey(slugKey(label), [
      ...fields.filter((_, i) => i !== index).map((f) => f.key),
      ...initialFields.map((f) => f.key),
      ...(assetType?.fields ?? []).map((f) => f.key),
    ]);

  const update = (index: number, patch: Partial<AssetTypeField>) =>
    setFields((prev) =>
      prev.map((f, i) => (i === index ? { ...f, ...patch } : f)),
    );

  const move = (index: number, delta: number) =>
    setFields((prev) => {
      const target = index + delta;
      if (target < 0 || target >= prev.length) return prev;
      const next = [...prev];
      const moved = next[target];
      const here = next[index];
      if (!moved || !here) return prev;
      next[target] = here;
      next[index] = moved;
      return next;
    });

  return (
    <Card>
      <form
        className="space-y-4"
        onSubmit={async (e) => {
          e.preventDefault();
          setBusy(true);
          setError("");
          try {
            const body = { name, fields };
            if (assetType)
              await api.updateAssetType(householdID, assetType.id, body);
            else await api.createAssetType(householdID, body);
            await onSaved();
          } catch (err) {
            setError(
              err instanceof ApiError
                ? err.message
                : "Could not save the type.",
            );
          } finally {
            setBusy(false);
          }
        }}
      >
        <Alert>{error}</Alert>

        <Field label="Name">
          <input
            className={inputClass}
            required
            autoFocus
            placeholder="Vehicle"
            value={name}
            onChange={(e) => setName(e.target.value)}
          />
        </Field>

        {assetType && removedRequired && (
          <p className="rounded-md border border-line bg-surface-sunken p-3 text-sm text-ink-muted">
            This change can leave existing assets needing details. Removing a
            field keeps its values, which move to Former details. Assets that no
            longer satisfy the type appear in the list marked Needs details.
          </p>
        )}

        <div className="space-y-3">
          <SectionTitle count={fields.length}>Fields</SectionTitle>

          {fields.map((field, index) => (
            <div
              key={index}
              className="space-y-3 rounded-md border border-line p-3"
            >
              <div className="grid gap-3 sm:grid-cols-2">
                <Field label="Label">
                  <input
                    className={inputClass}
                    required
                    value={field.label}
                    onChange={(e) => {
                      const label = e.target.value;
                      update(index, {
                        label,
                        ...(frozenKeys.has(field.key)
                          ? {}
                          : { key: keyFor(index, label) }),
                      });
                    }}
                  />
                </Field>
                <Field label="Data type">
                  <select
                    className={selectClass}
                    value={field.type}
                    onChange={(e) =>
                      update(index, { type: e.target.value as FieldType })
                    }
                  >
                    {(Object.keys(fieldTypeLabels) as FieldType[]).map((t) => (
                      <option key={t} value={t}>
                        {fieldTypeLabels[t]}
                      </option>
                    ))}
                  </select>
                </Field>
              </div>

              {field.type === "select" && (
                <Field label="Choices" hint="One per line.">
                  <textarea
                    className={inputClass}
                    rows={3}
                    value={(field.options ?? []).join("\n")}
                    onChange={(e) =>
                      update(index, {
                        options: e.target.value
                          .split("\n")
                          .map((s) => s.trim())
                          .filter(Boolean),
                      })
                    }
                  />
                </Field>
              )}

              <Field label="Help text" hint="Shown under the input. Optional.">
                <input
                  className={inputClass}
                  value={field.hint ?? ""}
                  onChange={(e) => update(index, { hint: e.target.value })}
                />
              </Field>

              <div className="flex flex-wrap items-center gap-2">
                <label className="mr-auto flex items-center gap-2 text-sm">
                  <input
                    type="checkbox"
                    checked={Boolean(field.required)}
                    onChange={(e) =>
                      update(index, { required: e.target.checked })
                    }
                  />
                  Required
                </label>
                <code className="text-xs text-ink-faint">{field.key}</code>
                <Button
                  type="button"
                  variant="ghost"
                  onClick={() => move(index, -1)}
                >
                  ↑<span className="sr-only">Move up</span>
                </Button>
                <Button
                  type="button"
                  variant="ghost"
                  onClick={() => move(index, 1)}
                >
                  ↓<span className="sr-only">Move down</span>
                </Button>
                <Button
                  type="button"
                  variant="danger"
                  onClick={() =>
                    setFields((prev) => prev.filter((_, i) => i !== index))
                  }
                >
                  Remove
                </Button>
              </div>
            </div>
          ))}

          <Button
            type="button"
            variant="secondary"
            onClick={() =>
              setFields((prev) => [
                ...prev,
                { key: "", label: "", type: "text" },
              ])
            }
          >
            Add a field
          </Button>
        </div>

        <div className="flex gap-2">
          <Button type="submit" disabled={busy}>
            {busy ? "Saving…" : "Save type"}
          </Button>
          <Button type="button" variant="secondary" onClick={onCancel}>
            Cancel
          </Button>
        </div>
      </form>
    </Card>
  );
}

/** slugKey makes a storage key out of a label. The server rejects anything
 * outside this shape, so the same rules are applied here to avoid a round
 * trip for a name the user cannot see anyway. */
function slugKey(label: string): string {
  const slug = label
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, "_")
    .replace(/^_+|_+$/g, "")
    .slice(0, 40);
  return /^[a-z]/.test(slug) ? slug : `f_${slug}`.slice(0, 40);
}

/** uniqueKey adds a numbered suffix until the key is not one already taken,
 *  inside the same 40 characters slugKey keeps to. */
function uniqueKey(base: string, taken: string[]): string {
  let key = base;
  for (let n = 2; taken.includes(key); n++) {
    const suffix = `_${n}`;
    key = base.slice(0, 40 - suffix.length) + suffix;
  }
  return key;
}
