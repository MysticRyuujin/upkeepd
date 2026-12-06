import { useCallback, useEffect, useState } from "react";
import {
  ApiError,
  api,
  type Asset,
  type AssetDetail as AssetDetailData,
  type AssetType,
  type AssetTypeField,
  type FieldType,
  type DeleteImpact,
} from "./api";
import { Attachments } from "./Attachments";
import { AssetTypeCatalogPicker } from "./AssetTypes";
import {
  Alert,
  BackLink,
  Button,
  Card,
  Field,
  IconButton,
  LinkifiedText,
  List,
  Modal,
  Notice,
  PageHeader,
  Pill,
  SectionTitle,
  Spinner,
  cx,
  inputClass,
  selectClass,
  useConfirm,
} from "./ui";
import { ChevronRightIcon, PencilIcon, TrashIcon } from "./icons";

export function AssetDetail({
  householdID,
  assetID,
  canManage,
  onBack,
  onOpenAsset,
  onOpenTask,
}: {
  householdID: string;
  assetID: string;
  canManage: boolean;
  onBack: () => void;
  onOpenAsset: (id: string) => void;
  onOpenTask: (id: string) => void;
}) {
  const [data, setData] = useState<AssetDetailData | null>(null);
  const [allAssets, setAllAssets] = useState<Asset[]>([]);
  const [types, setTypes] = useState<AssetType[]>([]);
  const [error, setError] = useState("");
  const [saved, setSaved] = useState("");
  const [editing, setEditing] = useState(false);
  const [confirmingDelete, setConfirmingDelete] = useState<DeleteImpact | null>(
    null,
  );
  const { confirm, dialog } = useConfirm();

  const load = useCallback(async () => {
    try {
      const [detail, assets, assetTypes] = await Promise.all([
        api.asset(householdID, assetID),
        api.assets(householdID, true),
        api.assetTypes(householdID),
      ]);
      setData(detail);
      setAllAssets(assets);
      setTypes(assetTypes);
      setError("");
    } catch (err) {
      setError(
        err instanceof ApiError ? err.message : "Could not load that asset.",
      );
    }
  }, [householdID, assetID]);

  useEffect(() => {
    void load();
  }, [load]);

  if (!data) {
    return (
      <div className="space-y-4">
        <BackLink onClick={onBack}>Back</BackLink>
        <Alert>{error}</Alert>
        {!error && <Spinner label="Loading the asset…" />}
      </div>
    );
  }

  const { asset, asset_type: assetType } = data;

  return (
    <div className="space-y-5">
      <PageHeader
        back={
          <div className="flex flex-wrap items-center gap-x-1.5 gap-y-1 text-sm">
            <BackLink onClick={onBack}>Back</BackLink>
            {data.ancestors.length > 0 && (
              <nav
                aria-label="Breadcrumb"
                className="flex flex-wrap items-center gap-x-1.5"
              >
                <span aria-hidden="true" className="text-ink-faint">
                  ·
                </span>
                {data.ancestors.map((a) => (
                  <span key={a.id} className="flex items-center gap-1.5">
                    <button
                      type="button"
                      className="rounded-sm text-ink-muted underline decoration-line-strong/60 underline-offset-2 transition-colors hover:text-ink hover:decoration-ink"
                      onClick={() => onOpenAsset(a.id)}
                    >
                      {a.name}
                    </button>
                    <span aria-hidden="true" className="text-ink-faint">
                      /
                    </span>
                  </span>
                ))}
              </nav>
            )}
          </div>
        }
        title={asset.name}
        meta={
          <span className="flex flex-wrap items-center gap-2">
            <span>{assetType.name}</span>
            {asset.needs_details && <Pill tone="warn">Needs details</Pill>}
            {asset.archived && <Pill tone="neutral">Archived</Pill>}
          </span>
        }
        actions={
          <>
            <Button
              variant="secondary"
              size="sm"
              onClick={() => setEditing((v) => !v)}
            >
              {editing ? (
                "Cancel"
              ) : (
                <>
                  <PencilIcon size={15} />
                  Edit
                </>
              )}
            </Button>
            <IconButton
              icon={<TrashIcon size={16} />}
              label="Delete this asset"
              size="sm"
              variant="danger"
              onClick={async () => {
                // A first attempt with no name. It succeeds when only children
                // and tasks are affected, because both survive unlinked. If
                // meters or files would go too, the server refuses with the
                // counts and the typed-name dialog opens on those numbers,
                // which are the ones the server will enforce.
                const impact = data.delete_impact;
                const survives: string[] = [];
                if (impact.children > 0) {
                  survives.push(
                    `${impact.children} contained asset${impact.children === 1 ? "" : "s"} will move to the top level`,
                  );
                }
                if (impact.tasks > 0) {
                  survives.push(
                    `${impact.tasks} task${impact.tasks === 1 ? "" : "s"} will be kept but unlinked`,
                  );
                }
                if (!impact.meters && !impact.attachments) {
                  const body = survives.length
                    ? `"${asset.name}" will be removed. ${survives.join(", and ")}.`
                    : `"${asset.name}" will be removed.`;
                  if (!(await confirm("Delete this asset?", body))) return;
                }
                try {
                  await api.deleteAsset(householdID, asset.id);
                  onBack();
                } catch (err) {
                  if (err instanceof ApiError && err.needsDeleteConfirmation) {
                    setConfirmingDelete(err.deleteImpact ?? impact);
                    return;
                  }
                  setError(
                    err instanceof ApiError ? err.message : "Delete failed.",
                  );
                }
              }}
            />
          </>
        }
      />

      <Alert>{error}</Alert>
      {saved && <Notice tone="success">{saved}</Notice>}

      {editing ? (
        <EditAsset
          householdID={householdID}
          asset={asset}
          assetType={assetType}
          types={types}
          allAssets={allAssets}
          canManage={canManage}
          onTypeInstalled={(installed) =>
            setTypes((current) => [...current, installed])
          }
          onCancel={() => setEditing(false)}
          onSaved={async () => {
            setEditing(false);
            setSaved("Saved.");
            setTimeout(() => setSaved(""), 4000);
            await load();
          }}
        />
      ) : (
        <>
          <Card className="space-y-4 p-4 sm:p-5">
            {data.missing_details && data.missing_details.length > 0 && (
              <Notice tone="warn">
                {`This asset is missing ${data.missing_details.join(", ")}. Edit it to fill them in.`}
              </Notice>
            )}
            {asset.notes && (
              <p className="max-w-prose text-sm leading-relaxed whitespace-pre-wrap text-ink-muted">
                <LinkifiedText text={asset.notes} />
              </p>
            )}
            <AttributeList asset={asset} assetType={assetType} />
          </Card>

          <Meters
            householdID={householdID}
            data={data}
            onChanged={load}
            onError={setError}
          />

          <Attachments
            householdID={householdID}
            owner={{ assetID: asset.id }}
            attachments={data.attachments}
            title="Photos and documents"
            emptyHint="A photo of the model plate, the manual, a receipt."
            accept="image/*"
            onChanged={load}
            onError={setError}
          />

          <div className="grid gap-5 lg:grid-cols-2">
            {data.children.length > 0 && (
              <section className="space-y-2.5">
                <SectionTitle count={data.children.length}>
                  Inside this
                </SectionTitle>
                <List>
                  {data.children.map((child) => (
                    <RelatedRow
                      key={child.id}
                      label={child.name}
                      onOpen={() => onOpenAsset(child.id)}
                    />
                  ))}
                </List>
              </section>
            )}

            {data.tasks.length > 0 && (
              <section className="space-y-2.5">
                <SectionTitle count={data.tasks.length}>
                  Maintenance
                </SectionTitle>
                <List>
                  {data.tasks.map((task) => (
                    <RelatedRow
                      key={task.id}
                      label={task.title}
                      onOpen={() => onOpenTask(task.id)}
                    />
                  ))}
                </List>
              </section>
            )}
          </div>
        </>
      )}

      {confirmingDelete && (
        <ConfirmDestructiveDelete
          assetName={asset.name}
          impact={confirmingDelete}
          onCancel={() => setConfirmingDelete(null)}
          onConfirm={async (name) => {
            try {
              await api.deleteAsset(householdID, asset.id, name);
              onBack();
            } catch (err) {
              setConfirmingDelete(null);
              setError(
                err instanceof ApiError ? err.message : "Delete failed.",
              );
            }
          }}
        />
      )}

      {dialog}
    </div>
  );
}

/** RelatedRow links to another asset or a task from this one. */
function RelatedRow({ label, onOpen }: { label: string; onOpen: () => void }) {
  return (
    <li>
      <button
        type="button"
        onClick={onOpen}
        className={cx(
          "group flex w-full items-center gap-3 px-3 py-2.5 text-left sm:px-4",
          "transition-colors duration-150 hover:bg-surface-hover",
        )}
      >
        <span className="min-w-0 flex-1 truncate text-sm font-medium text-ink">
          {label}
        </span>
        <ChevronRightIcon
          size={16}
          className="shrink-0 text-ink-faint/60 transition-colors group-hover:text-ink-faint"
        />
      </button>
    </li>
  );
}

/** ConfirmDestructiveDelete asks for the asset's name.
 *
 * Children and tasks come back by hand; meter history and uploaded files do
 * not. Typing the name is the difference between the two, so the dialog is
 * reserved for the case that destroys something. */
function ConfirmDestructiveDelete({
  assetName,
  impact,
  onCancel,
  onConfirm,
}: {
  assetName: string;
  impact: DeleteImpact;
  onCancel: () => void;
  onConfirm: (name: string) => Promise<void>;
}) {
  const [typed, setTyped] = useState("");
  const [busy, setBusy] = useState(false);

  const gone: string[] = [];
  if (impact.meters > 0) {
    gone.push(
      `${impact.meters} meter${impact.meters === 1 ? "" : "s"} and ${impact.readings} reading${impact.readings === 1 ? "" : "s"}`,
    );
  }
  if (impact.attachments > 0) {
    gone.push(
      `${impact.attachments} file${impact.attachments === 1 ? "" : "s"}`,
    );
  }
  const kept: string[] = [];
  if (impact.children > 0) {
    kept.push(
      `${impact.children} contained asset${impact.children === 1 ? "" : "s"} move to the top level`,
    );
  }
  if (impact.tasks > 0) {
    kept.push(
      `${impact.tasks} task${impact.tasks === 1 ? "" : "s"} are kept but unlinked`,
    );
  }

  return (
    <Modal title="Delete this asset?" onClose={onCancel}>
      <p className="mb-3 text-sm text-ink-muted">
        {`Deleting "${assetName}" permanently removes ${gone.join(" and ")}. That cannot be undone.`}
      </p>
      {kept.length > 0 && (
        <p className="mb-3 text-sm text-ink-muted">
          {`${kept.join(", and ")}.`}
        </p>
      )}
      <form
        onSubmit={async (e) => {
          e.preventDefault();
          setBusy(true);
          await onConfirm(typed);
          setBusy(false);
        }}
      >
        <Field label={`Type "${assetName}" to confirm`}>
          <input
            className={inputClass}
            autoFocus
            value={typed}
            onChange={(e) => setTyped(e.target.value)}
          />
        </Field>
        <div className="mt-5 flex justify-end gap-2">
          <Button type="button" variant="secondary" onClick={onCancel}>
            Cancel
          </Button>
          <Button
            type="submit"
            variant="danger"
            disabled={busy || typed !== assetName}
          >
            {busy ? "Deleting…" : "Delete"}
          </Button>
        </div>
      </form>
    </Modal>
  );
}

/** AttributeList renders the type's fields in order, then whatever is left.
 *
 * A field the type no longer defines keeps its value, so it shows under Former
 * details rather than vanishing without the user having deleted anything. */
function AttributeList({
  asset,
  assetType,
}: {
  asset: Asset;
  assetType: AssetType;
}) {
  const current: ValueEntry[] = [];
  const seen = new Set<string>();

  for (const field of assetType.fields) {
    const value = asset.attributes[field.key];
    seen.add(field.key);
    if (value === undefined || value === null || value === "") continue;
    current.push({
      key: field.key,
      label: field.label,
      value,
      type: field.type,
    });
  }

  // A former value has no field left, so there is no type to render it by.
  const former: ValueEntry[] = [];
  for (const [key, value] of Object.entries(asset.attributes)) {
    if (seen.has(key) || value === null || value === "") continue;
    former.push({ key, label: humanKey(key), value });
  }

  if (current.length === 0 && former.length === 0) return null;

  return (
    <>
      {current.length > 0 && <ValueGrid entries={current} />}
      {former.length > 0 && (
        <section className="mt-4 border-t border-line-soft pt-4">
          <h3 className="text-xs font-medium uppercase tracking-wide text-ink-faint">
            {`Former details (${former.length})`}
          </h3>
          <p className="mt-1 text-sm text-ink-faint">
            Kept from a field this type no longer defines.
          </p>
          <ValueGrid entries={former} />
        </section>
      )}
    </>
  );
}

interface ValueEntry {
  key: string;
  label: string;
  value: unknown;
  type?: FieldType;
}

function ValueGrid({ entries }: { entries: ValueEntry[] }) {
  return (
    <dl className="mt-4 grid gap-3 border-t border-line-soft pt-4 text-sm sm:grid-cols-2">
      {entries.map(({ key, label, value, type }) => (
        <div key={key}>
          <dt className="text-xs font-medium uppercase tracking-wide text-ink-faint">
            {label}
          </dt>
          <dd className="mt-0.5 whitespace-pre-wrap break-words text-ink">
            {type === "note" && typeof value === "string" ? (
              <LinkifiedText text={value} />
            ) : (
              renderValue(value)
            )}
          </dd>
          {type === "address" && typeof value === "string" && (
            <AddressLinks address={value} />
          )}
        </div>
      ))}
    </dl>
  );
}

/** humanKey labels a value whose field definition is gone. The key is all
 *  that is left of it, so model_number reads as "model number". */
function humanKey(key: string): string {
  return key.replace(/_/g, " ");
}

/** AddressLinks turns an address into somewhere to go with it.
 *
 * Both are ordinary public search URLs, so there is no API to sign up for, no
 * key to store, and nothing to break when a plan changes. Zillow carries the
 * public record: assessed value, lot size, permit and sale history. */
function AddressLinks({ address }: { address: string }) {
  const q = encodeURIComponent(address.trim().replace(/\s+/g, " "));
  const links: [string, string][] = [
    ["Zillow", `https://www.zillow.com/homes/${q}_rb/`],
    ["Maps", `https://www.google.com/maps/search/?api=1&query=${q}`],
  ];
  return (
    <span className="inline-flex gap-3 text-xs">
      {links.map(([label, href]) => (
        <a
          key={label}
          className="text-accent underline decoration-accent/35 underline-offset-2 hover:decoration-accent"
          href={href}
          target="_blank"
          rel="noreferrer noopener"
        >
          {`Look up on ${label}`}
        </a>
      ))}
    </span>
  );
}

function renderValue(value: unknown) {
  if (typeof value === "boolean") return value ? "Yes" : "No";
  const text = String(value);
  if (/^https?:\/\//.test(text)) {
    return (
      <a
        className="text-accent underline decoration-accent/35 underline-offset-2 hover:decoration-accent"
        href={text}
        target="_blank"
        rel="noreferrer"
      >
        {text}
      </a>
    );
  }
  return text;
}

function EditAsset({
  householdID,
  asset,
  assetType,
  types,
  allAssets,
  canManage,
  onTypeInstalled,
  onCancel,
  onSaved,
}: {
  householdID: string;
  asset: Asset;
  assetType: AssetType;
  types: AssetType[];
  allAssets: Asset[];
  canManage: boolean;
  onTypeInstalled: (assetType: AssetType) => void;
  onCancel: () => void;
  onSaved: () => void;
}) {
  const [name, setName] = useState(asset.name);
  const [notes, setNotes] = useState(asset.notes ?? "");
  const [assetTypeID, setAssetTypeID] = useState(asset.asset_type_id);
  const [parentID, setParentID] = useState(asset.parent_id ?? "");
  const [archived, setArchived] = useState(asset.archived);
  const [attributes, setAttributes] = useState<Record<string, unknown>>(
    asset.attributes,
  );
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const [showCatalog, setShowCatalog] = useState(false);

  // Switching type shows the new type's fields. Values already stored stay
  // put: one whose key the new type also defines carries over, and the rest
  // become former values rather than being deleted.
  const active = types.find((t) => t.id === assetTypeID) ?? assetType;
  const activeKeys = new Set(active.fields.map((f) => f.key));
  const former = Object.keys(attributes)
    .filter((key) => !activeKeys.has(key))
    .sort();

  // Changing type is a review step rather than a second endpoint: the form
  // already holds both field lists, so it can name what is about to move out
  // of view before the save that moves it.
  const leaving =
    assetTypeID !== asset.asset_type_id
      ? assetType.fields.filter(
          (f) => !activeKeys.has(f.key) && attributes[f.key] !== undefined,
        )
      : [];

  // An asset cannot be moved inside itself or its own descendants, so those
  // are removed from the picker rather than offered and then rejected.
  const forbidden = descendantsOf(asset.id, allAssets);
  const parentChoices = allAssets.filter(
    (a) => a.id !== asset.id && !forbidden.has(a.id),
  );

  const setAttr = (key: string, value: unknown) =>
    setAttributes((prev) => {
      const next = { ...prev };
      if (value === "" || value === undefined) delete next[key];
      else next[key] = value;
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
            await api.updateAsset(householdID, asset.id, {
              name,
              notes: notes.trim() === "" ? null : notes,
              asset_type_id: assetTypeID,
              parent_id: parentID || null,
              attributes,
              archived,
            });
            onSaved();
          } catch (err) {
            setError(err instanceof ApiError ? err.message : "Could not save.");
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
            value={name}
            onChange={(e) => setName(e.target.value)}
          />
        </Field>

        <div className="grid gap-4 sm:grid-cols-2">
          <Field label="Asset type">
            <select
              className={selectClass}
              required
              value={assetTypeID}
              onChange={(e) => setAssetTypeID(e.target.value)}
            >
              {types.map((t) => (
                <option key={t.id} value={t.id}>
                  {t.name}
                </option>
              ))}
            </select>
          </Field>

          <Field label="Part of">
            <select
              className={selectClass}
              value={parentID}
              onChange={(e) => setParentID(e.target.value)}
            >
              <option value="">Nothing</option>
              {parentChoices.map((a) => (
                <option key={a.id} value={a.id}>
                  {a.name}
                </option>
              ))}
            </select>
          </Field>
        </div>

        {canManage && (
          <Button
            type="button"
            variant="secondary"
            onClick={() => setShowCatalog(true)}
          >
            Add type from catalog
          </Button>
        )}

        {leaving.length > 0 && (
          <Notice tone="warn">
            {`Changing the type moves ${leaving.map((f) => f.label).join(", ")} to Former details. Nothing is deleted, and you can move the asset back to keep using them.`}
          </Notice>
        )}

        {active.fields.length > 0 && (
          <fieldset className="space-y-4 rounded-md bg-surface-sunken p-3">
            <legend className="px-1 text-sm font-medium text-ink">
              {active.name} details
            </legend>
            {active.fields.map((field) => (
              <AttributeInput
                key={field.key}
                field={field}
                value={attributes[field.key]}
                onChange={(v) => setAttr(field.key, v)}
              />
            ))}
          </fieldset>
        )}

        {former.length > 0 && (
          <fieldset className="space-y-2 rounded-md border border-line p-3">
            <legend className="px-1 text-sm font-medium text-ink">
              {`Former details (${former.length})`}
            </legend>
            <p className="text-sm text-ink-faint">
              Values whose field this type no longer defines. They are kept as
              they were. Remove one to free room: an asset holds at most 100
              values in total.
            </p>
            {former.map((key) => (
              <div key={key} className="flex items-center gap-2 text-sm">
                <span className="flex-1 text-ink-muted">
                  <span className="font-medium text-ink">{humanKey(key)}</span>
                  {`: ${String(attributes[key])}`}
                </span>
                <Button
                  type="button"
                  variant="ghost"
                  onClick={() => setAttr(key, undefined)}
                >
                  Remove
                </Button>
              </div>
            ))}
          </fieldset>
        )}

        <Field label="Notes">
          <textarea
            className={inputClass}
            rows={3}
            value={notes}
            onChange={(e) => setNotes(e.target.value)}
          />
        </Field>

        <label className="flex items-center gap-2 text-sm">
          <input
            type="checkbox"
            checked={archived}
            onChange={(e) => setArchived(e.target.checked)}
          />
          Archived
        </label>

        <div className="flex gap-2">
          <Button type="submit" disabled={busy}>
            {busy ? "Saving…" : "Save"}
          </Button>
          <Button type="button" variant="secondary" onClick={onCancel}>
            Cancel
          </Button>
        </div>
      </form>
      {showCatalog && (
        <AssetTypeCatalogPicker
          householdID={householdID}
          onClose={() => setShowCatalog(false)}
          onInstalled={(installed) => {
            onTypeInstalled(installed);
            setAssetTypeID(installed.id);
            setShowCatalog(false);
          }}
        />
      )}
    </Card>
  );
}

/** descendantsOf collects everything below an asset, so the parent picker
 * cannot offer a move that would make a cycle. */
function descendantsOf(rootID: string, assets: Asset[]): Set<string> {
  const out = new Set<string>();
  let frontier = [rootID];
  // Bounded by the number of assets: a cycle already in the data would
  // otherwise loop here forever.
  for (let depth = 0; depth < assets.length && frontier.length > 0; depth++) {
    const next: string[] = [];
    for (const a of assets) {
      if (a.parent_id && frontier.includes(a.parent_id) && !out.has(a.id)) {
        out.add(a.id);
        next.push(a.id);
      }
    }
    frontier = next;
  }
  return out;
}

export function AttributeInput({
  field,
  value,
  onChange,
}: {
  field: AssetTypeField;
  value: unknown;
  onChange: (value: unknown) => void;
}) {
  // Only a primitive has a sensible text form. Anything else is a value the
  // field's type does not allow, and "[object Object]" in the box is worse
  // than an empty one.
  const text =
    typeof value === "string" ||
    typeof value === "number" ||
    typeof value === "boolean"
      ? String(value)
      : "";

  if (field.type === "boolean") {
    return (
      <label className="flex items-center gap-2 text-sm">
        <input
          type="checkbox"
          checked={value === true}
          onChange={(e) => onChange(e.target.checked ? true : "")}
        />
        {field.label}
      </label>
    );
  }

  if (field.type === "note" || field.type === "address") {
    return (
      <Field label={field.label} hint={field.hint}>
        <textarea
          className={inputClass}
          rows={2}
          required={field.required}
          value={text}
          onChange={(e) => onChange(e.target.value)}
        />
        {field.type === "address" && text.trim() !== "" && (
          <span className="mt-1 block">
            <AddressLinks address={text} />
          </span>
        )}
      </Field>
    );
  }

  if (field.type === "select") {
    return (
      <Field label={field.label} hint={field.hint}>
        <select
          className={selectClass}
          required={field.required}
          value={text}
          onChange={(e) => onChange(e.target.value)}
        >
          <option value="">Not set</option>
          {(field.options ?? []).map((option) => (
            <option key={option} value={option}>
              {option}
            </option>
          ))}
        </select>
      </Field>
    );
  }

  const inputType =
    field.type === "number"
      ? "number"
      : field.type === "date"
        ? "date"
        : field.type === "url"
          ? "url"
          : "text";

  return (
    <Field label={field.label} hint={field.hint}>
      <input
        className={inputClass}
        type={inputType}
        required={field.required}
        value={text}
        onChange={(e) =>
          onChange(
            field.type === "number" && e.target.value !== ""
              ? Number(e.target.value)
              : e.target.value,
          )
        }
      />
    </Field>
  );
}

function Meters({
  householdID,
  data,
  onChanged,
  onError,
}: {
  householdID: string;
  data: AssetDetailData;
  onChanged: () => Promise<void>;
  onError: (message: string) => void;
}) {
  const [adding, setAdding] = useState(false);
  const [name, setName] = useState("Odometer");
  const [unit, setUnit] = useState("mi");
  const { confirm, dialog } = useConfirm();

  return (
    <section className="space-y-2">
      {dialog}
      <div className="flex items-center justify-between">
        <SectionTitle count={data.meters.length}>Meters</SectionTitle>
        <Button variant="secondary" onClick={() => setAdding((v) => !v)}>
          {adding ? "Cancel" : "Add meter"}
        </Button>
      </div>

      {adding && (
        <Card>
          <form
            className="grid gap-3 sm:grid-cols-3"
            onSubmit={async (e) => {
              e.preventDefault();
              try {
                await api.createMeter(householdID, {
                  asset_id: data.asset.id,
                  name,
                  unit,
                });
                setAdding(false);
                await onChanged();
              } catch (err) {
                onError(
                  err instanceof ApiError
                    ? err.message
                    : "Could not add the meter.",
                );
              }
            }}
          >
            <Field label="Name">
              <input
                className={inputClass}
                required
                value={name}
                onChange={(e) => setName(e.target.value)}
              />
            </Field>
            <Field label="Unit">
              <input
                className={inputClass}
                required
                value={unit}
                onChange={(e) => setUnit(e.target.value)}
              />
            </Field>
            <div className="flex items-end">
              <Button type="submit">Add</Button>
            </div>
          </form>
        </Card>
      )}

      {data.meters.length === 0 && !adding && (
        <p className="text-sm text-ink-faint">
          An odometer, an hour meter, a filter pressure gauge.
        </p>
      )}

      {data.meters.map((meter) => (
        <Card key={meter.id}>
          <div className="flex flex-wrap items-end gap-3">
            <div className="mr-auto">
              <p className="text-sm font-medium">
                {meter.name}{" "}
                <span className="font-normal text-ink-faint">
                  ({meter.unit})
                </span>
              </p>
              <LatestReading
                reading={data.latest_readings[meter.id]}
                unit={meter.unit}
              />
            </div>

            <ReadingForm
              householdID={householdID}
              meterID={meter.id}
              meterName={meter.name}
              onSaved={onChanged}
              onError={onError}
            />

            <Button
              variant="danger"
              onClick={async () => {
                if (
                  !(await confirm(
                    "Remove this meter?",
                    `"${meter.name}" and every reading recorded against it are ` +
                      "removed. Chores that fall due on this meter stop being " +
                      "scheduled. This cannot be undone.",
                    "Remove",
                  ))
                ) {
                  return;
                }
                try {
                  await api.deleteMeter(householdID, meter.id);
                  await onChanged();
                } catch (err) {
                  onError(
                    err instanceof ApiError
                      ? err.message
                      : "Could not remove the meter.",
                  );
                }
              }}
            >
              Remove
            </Button>
          </div>
        </Card>
      ))}
    </section>
  );
}

function LatestReading({
  reading,
  unit,
}: {
  reading: { value: number; observed_at: string } | undefined;
  unit: string;
}) {
  return (
    <p className="text-sm text-ink-faint">
      {reading
        ? `${reading.value.toLocaleString()} ${unit}, read ${new Date(
            reading.observed_at,
          ).toLocaleDateString()}`
        : "No readings yet"}
    </p>
  );
}

function ReadingForm({
  householdID,
  meterID,
  meterName,
  onSaved,
  onError,
}: {
  householdID: string;
  meterID: string;
  meterName: string;
  onSaved: () => Promise<void>;
  onError: (message: string) => void;
}) {
  const [value, setValue] = useState("");
  const [saved, setSaved] = useState(false);
  // A reading lower than the last one is refused until it is confirmed. A
  // mistyped odometer is far more likely than a replaced one, and recording
  // the drop silently rewrites the baseline every forecast is built on.
  const [wentBackwards, setWentBackwards] = useState<string | null>(null);

  async function save(parsed: number, confirmReset: boolean) {
    try {
      await api.addReading(householdID, meterID, parsed, { confirmReset });
      setValue("");
      setWentBackwards(null);
      setSaved(true);
      setTimeout(() => setSaved(false), 2000);
      await onSaved();
    } catch (err) {
      if (err instanceof ApiError && err.needsResetConfirmation) {
        setWentBackwards(err.message);
        return;
      }
      onError(
        err instanceof ApiError ? err.message : "Could not save the reading.",
      );
    }
  }

  return (
    <>
      <form
        className="flex items-end gap-2"
        onSubmit={async (e) => {
          e.preventDefault();
          const parsed = Number(value);
          if (!Number.isFinite(parsed)) return;
          await save(parsed, false);
        }}
      >
        {/* The width sits on a wrapper: inputClass carries w-full, which
            comes later in the stylesheet and would beat a w-32 beside it. */}
        <div className="w-32 shrink-0">
          <input
            className={cx(inputClass, "h-10")}
            type="number"
            step="any"
            placeholder="Reading"
            value={value}
            onChange={(e) => setValue(e.target.value)}
            aria-label={`Current ${meterName}`}
          />
        </div>
        <Button variant="secondary" type="submit" disabled={!value}>
          {saved ? "Saved" : "Record"}
        </Button>
      </form>

      {wentBackwards && (
        <Modal
          title={`${meterName} went backwards`}
          onClose={() => setWentBackwards(null)}
        >
          <p className="text-sm text-ink-muted">{wentBackwards}</p>
          <p className="mt-3 text-sm text-ink-muted">
            If you mistyped it, cancel and enter the reading again. Recording it
            anyway tells Upkeepd the counter was replaced or rolled over, and
            usage is measured from the new figure onwards.
          </p>
          <div className="mt-5 flex justify-end gap-2">
            <Button variant="secondary" onClick={() => setWentBackwards(null)}>
              Cancel
            </Button>
            <Button
              onClick={async () => {
                const parsed = Number(value);
                if (Number.isFinite(parsed)) await save(parsed, true);
              }}
            >
              Record as a new meter
            </Button>
          </div>
        </Modal>
      )}
    </>
  );
}
