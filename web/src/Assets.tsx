import { useCallback, useEffect, useMemo, useState } from "react";
import { ApiError, api, type Asset, type AssetType } from "./api";
import { AttributeInput } from "./AssetDetail";
import { AssetTypeCatalogPicker } from "./AssetTypes";
import {
  Alert,
  Checkbox,
  List,
  PageHeader,
  Pill,
  Button,
  Card,
  Empty,
  Field,
  Spinner,
  inputClass,
  selectClass,
} from "./ui";
import { ChevronRightIcon, PlusIcon } from "./icons";

/** Assets are a tree: a home contains an HVAC system which contains a filter.
 * The list renders that shape, because a flat list of forty things loses the
 * one fact that makes them navigable. */
export function Assets({
  householdID,
  scope,
  canManage,
  onOpenAsset,
  onManageTypes,
}: {
  householdID: string;
  /** Which household owns these. See the note on TaskList. */
  scope?: React.ReactNode;
  canManage: boolean;
  onOpenAsset: (assetID: string) => void;
  onManageTypes: () => void;
}) {
  const [assets, setAssets] = useState<Asset[] | null>(null);
  const [types, setTypes] = useState<AssetType[]>([]);
  const [error, setError] = useState("");
  const [adding, setAdding] = useState(false);
  const [showArchived, setShowArchived] = useState(false);

  const load = useCallback(async () => {
    try {
      const [a, t] = await Promise.all([
        api.assets(householdID, showArchived),
        api.assetTypes(householdID),
      ]);
      setAssets(a);
      setTypes(t);
      setError("");
    } catch (err) {
      setError(
        err instanceof ApiError ? err.message : "Could not load assets.",
      );
    }
  }, [householdID, showArchived]);

  useEffect(() => {
    void load();
  }, [load]);

  const tree = useMemo(() => buildTree(assets ?? []), [assets]);
  const rows = useMemo(() => flatten(tree), [tree]);

  if (!assets) {
    return (
      <div className="space-y-4">
        <PageHeader title="Assets" />
        <Alert>{error}</Alert>
        {!error && <Spinner label="Loading assets…" />}
      </div>
    );
  }

  return (
    <div className="space-y-5">
      <PageHeader
        title="Assets"
        count={assets.length}
        meta={
          <span className="flex flex-wrap items-center gap-x-3 gap-y-2">
            <span>
              Everything looked after here, and what sits inside what.
            </span>
            {scope}
          </span>
        }
        actions={
          <>
            <Button variant="ghost" size="sm" onClick={onManageTypes}>
              Types
            </Button>
            <Button size="sm" onClick={() => setAdding((v) => !v)}>
              {adding ? (
                "Cancel"
              ) : (
                <>
                  <PlusIcon size={15} />
                  New asset
                </>
              )}
            </Button>
          </>
        }
      />

      <Alert>{error}</Alert>

      {adding && (
        <NewAsset
          householdID={householdID}
          assets={assets}
          types={types}
          canManage={canManage}
          onTypeInstalled={(assetType) =>
            setTypes((current) => [...current, assetType])
          }
          onCreated={() => {
            setAdding(false);
            void load();
          }}
        />
      )}

      {assets.length === 0 && !adding && (
        <Empty
          title="No assets yet"
          hint="A car, a boiler, a pet. Anything with maintenance of its own."
          action={
            <Button onClick={() => setAdding(true)}>Add the first asset</Button>
          }
        />
      )}

      {rows.length > 0 && (
        <List>
          {rows.map(({ node, depth }) => (
            <AssetRow
              key={node.asset.id}
              node={node}
              depth={depth}
              types={types}
              onOpen={onOpenAsset}
            />
          ))}
        </List>
      )}

      <Checkbox
        checked={showArchived}
        onChange={(e) => setShowArchived(e.target.checked)}
        label="Show archived"
      />
    </div>
  );
}

interface TreeNode {
  asset: Asset;
  children: TreeNode[];
}

/** buildTree groups children under parents. An asset whose parent is missing
 * from the list (archived and hidden, say) surfaces at the top level rather
 * than disappearing. */
function buildTree(assets: Asset[]): TreeNode[] {
  const byID = new Map(
    assets.map((a) => [a.id, { asset: a, children: [] as TreeNode[] }]),
  );
  const roots: TreeNode[] = [];

  for (const node of byID.values()) {
    const parent = node.asset.parent_id
      ? byID.get(node.asset.parent_id)
      : undefined;
    if (parent) parent.children.push(node);
    else roots.push(node);
  }
  return roots;
}

/** flatten turns the tree into rows carrying their depth, so the whole thing
 *  renders as one list with one set of alignments. Nesting <ul>s inside cards
 *  put every level on its own indented island and broke the columns. */
function flatten(
  nodes: TreeNode[],
  depth = 0,
): { node: TreeNode; depth: number }[] {
  return nodes.flatMap((node) => [
    { node, depth },
    ...flatten(node.children, depth + 1),
  ]);
}

function AssetRow({
  node,
  depth,
  types,
  onOpen,
}: {
  node: TreeNode;
  depth: number;
  types: AssetType[];
  onOpen: (id: string) => void;
}) {
  const assetType = types.find((t) => t.id === node.asset.asset_type_id);
  return (
    <li className={node.asset.archived ? "opacity-55" : undefined}>
      <button
        type="button"
        onClick={() => onOpen(node.asset.id)}
        className="group flex w-full items-center gap-3 py-2.5 pr-3 text-left transition-colors duration-150 hover:bg-surface-hover sm:pr-4"
        style={{ paddingLeft: `${0.75 + depth * 1.25}rem` }}
      >
        {/* A hairline rather than an indent alone: at three levels deep, blank
            space stops saying "inside" and starts looking like a mistake. */}
        {depth > 0 && (
          <span
            aria-hidden="true"
            className="-ml-2.5 h-4 w-2 shrink-0 rounded-bl-sm border-b border-l border-line"
          />
        )}
        <span className="min-w-0 flex-1">
          <span className="block truncate text-sm font-medium text-ink">
            {node.asset.name}
          </span>
          <span className="mt-0.5 block truncate text-xs text-ink-faint">
            {[assetType?.name, node.asset.archived ? "Archived" : null]
              .filter(Boolean)
              .join(" · ")}
          </span>
        </span>
        {node.asset.needs_details && <Pill tone="warn">Needs details</Pill>}
        {node.children.length > 0 && (
          <span className="tnum hidden text-xs tabular-nums text-ink-faint sm:block">
            {node.children.length} inside
          </span>
        )}
        <ChevronRightIcon
          size={16}
          className="shrink-0 text-ink-faint/60 transition-colors group-hover:text-ink-faint"
        />
      </button>
    </li>
  );
}

function NewAsset({
  householdID,
  assets,
  types,
  canManage,
  onTypeInstalled,
  onCreated,
}: {
  householdID: string;
  assets: Asset[];
  types: AssetType[];
  canManage: boolean;
  onTypeInstalled: (assetType: AssetType) => void;
  onCreated: () => void;
}) {
  // Every asset needs a type, and the list puts General first, so the form
  // opens on a choice that works for anything.
  const [assetTypeID, setAssetTypeID] = useState(types[0]?.id ?? "");
  const [name, setName] = useState("");
  const [notes, setNotes] = useState("");
  const [parentID, setParentID] = useState("");
  const [attributes, setAttributes] = useState<Record<string, unknown>>({});
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const [showCatalog, setShowCatalog] = useState(false);

  const assetType = types.find((t) => t.id === assetTypeID);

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
            await api.createAsset(householdID, {
              name,
              notes: notes.trim() === "" ? null : notes,
              asset_type_id: assetTypeID,
              parent_id: parentID || null,
              attributes,
            });
            onCreated();
          } catch (err) {
            setError(
              err instanceof ApiError
                ? err.message
                : "Could not create the asset.",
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
            placeholder="The truck"
            value={name}
            onChange={(e) => setName(e.target.value)}
          />
        </Field>

        <div className="grid gap-4 sm:grid-cols-2">
          <Field label="Asset type" hint="Decides which details it can carry.">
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

          <Field label="Part of" hint="Leave empty for a top-level asset.">
            <select
              className={selectClass}
              value={parentID}
              onChange={(e) => setParentID(e.target.value)}
            >
              <option value="">Nothing</option>
              {assets.map((a) => (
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

        {assetType && assetType.fields.length > 0 && (
          <fieldset className="space-y-4 rounded-md bg-surface-sunken p-3">
            <legend className="px-1 text-sm font-medium text-ink">
              {assetType.name} details
            </legend>
            {assetType.fields.map((field) => (
              <AttributeInput
                key={field.key}
                field={field}
                value={attributes[field.key]}
                onChange={(v) => setAttr(field.key, v)}
              />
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

        <Button type="submit" disabled={busy}>
          {busy ? "Creating…" : "Create"}
        </Button>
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
