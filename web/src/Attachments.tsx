import { useState } from "react";
import { ApiError, api, type Attachment } from "./api";
import {
  Alert,
  Button,
  Card,
  Field,
  LinkifiedText,
  List,
  Modal,
  SectionTitle,
  cx,
  formatBytes,
  inputClass,
  useConfirm,
} from "./ui";
import {
  DocumentIcon,
  FolderIcon,
  LinkIcon,
  PaperclipIcon,
  SlidesIcon,
  SpreadsheetIcon,
  UploadIcon,
} from "./icons";
import { describeLink, type LinkKind } from "./linkKind";

/** Everything you can hang off a task or an asset: uploaded files, photos, and
 *  links to things that live elsewhere.
 *
 * One component for both owners. Assets grew links, naming and editing while
 * tasks kept a bare upload button, so the same receipt could be filed two
 * different ways depending on which screen you happened to be on, and a file
 * added from a task could never be given a name. The API supported all of it
 * the whole time; only this layer disagreed with itself.
 */
export function Attachments({
  householdID,
  owner,
  attachments,
  title = "Files and links",
  emptyHint,
  accept,
  onChanged,
  onError,
}: {
  householdID: string;
  /** Which record these hang off. Exactly one of the two is set. */
  owner: { assetID: string } | { taskID: string };
  attachments: Attachment[];
  title?: string;
  emptyHint: string;
  /** Assets accept photos of a model plate; a task is usually a receipt. Both
   *  accept the same types, so this only steers the file picker's default. */
  accept?: string;
  onChanged: () => Promise<void>;
  onError: (message: string) => void;
}) {
  const [adding, setAdding] = useState<"file" | "link" | null>(null);
  const [editing, setEditing] = useState<Attachment | null>(null);
  const { confirm, dialog } = useConfirm();
  const [pending, setPending] = useState<File | null>(null);
  const [busy, setBusy] = useState(false);

  const ownerBody =
    "assetID" in owner ? { assetID: owner.assetID } : { taskID: owner.taskID };
  const linkBody =
    "assetID" in owner
      ? { asset_id: owner.assetID }
      : { task_id: owner.taskID };

  // A link has no content type, so it is never a thumbnail. Everything that is
  // not a stored image goes in the list, links included.
  const images = attachments.filter((a) =>
    (a.content_type ?? "").startsWith("image/"),
  );
  const documents = attachments.filter(
    (a) => !(a.content_type ?? "").startsWith("image/"),
  );

  async function remove(file: Attachment) {
    if (
      !(await confirm(
        file.is_link ? "Remove this link?" : "Remove this file?",
        `"${displayName(file)}" is removed from this record. ` +
          (file.is_link
            ? "The page it points at is untouched."
            : "The stored file is deleted and cannot be recovered."),
        "Remove",
      ))
    ) {
      return;
    }
    try {
      await api.deleteAttachment(householdID, file.id);
      await onChanged();
    } catch (err) {
      onError(err instanceof ApiError ? err.message : "Could not remove it.");
    }
  }

  return (
    <section className="space-y-2.5">
      <div className="flex flex-wrap items-center gap-3">
        <SectionTitle count={attachments.length} className="flex-1">
          {title}
        </SectionTitle>
        <div className="flex shrink-0 items-center gap-1">
          <Button
            variant="ghost"
            size="sm"
            onClick={() => setAdding(adding === "link" ? null : "link")}
            aria-expanded={adding === "link"}
          >
            <LinkIcon size={15} />
            Add a link
          </Button>
          <label
            className={cx(
              "ui-btn inline-flex h-8 cursor-pointer items-center gap-1.5 rounded-md px-2.5",
              "text-xs font-medium text-ink-muted transition-colors",
              "hover:bg-surface-hover hover:text-ink",
              busy && "pointer-events-none opacity-50",
            )}
          >
            <UploadIcon size={15} />
            {busy ? "Uploading…" : "Add a file"}
            <input
              type="file"
              className="sr-only"
              accept={accept}
              disabled={busy}
              onChange={(e) => {
                const file = e.target.files?.[0];
                e.target.value = "";
                if (!file) return;
                onError("");
                // The name and the note are asked for before the upload rather
                // than after. A phone calls it IMG_4821.jpg, and nobody goes
                // back to rename it once the row is on the screen.
                setPending(file);
                setAdding("file");
              }}
            />
          </label>
        </div>
      </div>

      {adding === "link" && (
        <AddLink
          householdID={householdID}
          body={linkBody}
          onCancel={() => setAdding(null)}
          onAdded={async () => {
            setAdding(null);
            await onChanged();
          }}
          onError={onError}
        />
      )}

      {adding === "file" && pending && (
        <DescribeUpload
          file={pending}
          busy={busy}
          onCancel={() => {
            setAdding(null);
            setPending(null);
          }}
          onSubmit={async (fields) => {
            setBusy(true);
            try {
              await api.uploadAttachment(householdID, pending, {
                ...ownerBody,
                ...fields,
              });
              setAdding(null);
              setPending(null);
              await onChanged();
            } catch (err) {
              onError(err instanceof ApiError ? err.message : "Upload failed.");
            } finally {
              setBusy(false);
            }
          }}
        />
      )}

      {attachments.length === 0 && !adding && (
        <p className="rounded-lg border border-dashed border-line px-4 py-5 text-center text-sm text-ink-faint">
          {emptyHint}
        </p>
      )}

      {images.length > 0 && (
        <ul className="grid grid-cols-2 gap-2 sm:grid-cols-3">
          {images.map((file) => (
            <li key={file.id} className="group relative">
              <a
                href={api.attachmentURL(householdID, file.id)}
                target="_blank"
                rel="noreferrer"
                className="block overflow-hidden rounded-lg border border-line"
              >
                <img
                  src={api.attachmentURL(householdID, file.id)}
                  alt={displayName(file)}
                  loading="lazy"
                  className="aspect-4/3 w-full bg-surface-sunken object-cover"
                />
              </a>
              <p className="mt-1 truncate text-xs text-ink-muted">
                {displayName(file)}
              </p>
              {file.note && (
                <p className="truncate text-xs text-ink-faint">
                  <LinkifiedText text={file.note} />
                </p>
              )}
              <div className="absolute top-1 right-1 flex gap-1">
                <Button
                  variant="ghost"
                  size="sm"
                  className="bg-surface/90 shadow-e1"
                  onClick={() => setEditing(file)}
                >
                  Edit
                </Button>
                <Button
                  variant="danger"
                  size="sm"
                  className="bg-surface/90 shadow-e1"
                  onClick={() => remove(file)}
                >
                  Remove
                </Button>
              </div>
            </li>
          ))}
        </ul>
      )}

      {documents.length > 0 && (
        <List>
          {documents.map((file) => (
            <li key={file.id} className="px-3 py-2.5 sm:px-4">
              <div className="flex items-center gap-3">
                {file.is_link ? (
                  <LinkKindIcon
                    kind={describeLink(file.link_url).kind}
                    size={16}
                    className="shrink-0 text-ink-faint"
                  />
                ) : (
                  <PaperclipIcon
                    size={16}
                    className="shrink-0 text-ink-faint"
                  />
                )}
                <a
                  className="min-w-0 flex-1 truncate text-sm text-accent underline decoration-accent/35 underline-offset-2 hover:decoration-accent"
                  href={
                    file.is_link
                      ? (file.link_url ?? "#")
                      : api.attachmentURL(householdID, file.id)
                  }
                  target="_blank"
                  rel="noreferrer noopener"
                >
                  {displayName(file)}
                </a>
                <span className="tnum hidden whitespace-nowrap text-xs tabular-nums text-ink-faint sm:block">
                  {file.is_link
                    ? describeLink(file.link_url).label
                    : formatBytes(file.byte_size ?? 0)}
                </span>
                <Button
                  variant="ghost"
                  size="sm"
                  onClick={() => setEditing(file)}
                >
                  Edit
                </Button>
                <Button variant="danger" size="sm" onClick={() => remove(file)}>
                  Remove
                </Button>
              </div>
              {file.note && (
                <p className="mt-1 pl-7 text-xs whitespace-pre-wrap text-ink-muted">
                  <LinkifiedText text={file.note} />
                </p>
              )}
            </li>
          ))}
        </List>
      )}

      {dialog}

      {editing && (
        <EditAttachment
          householdID={householdID}
          file={editing}
          onCancel={() => setEditing(null)}
          onSaved={async () => {
            setEditing(null);
            await onChanged();
          }}
          onError={onError}
        />
      )}
    </section>
  );
}

function LinkKindIcon({
  kind,
  ...rest
}: {
  kind: LinkKind;
  size: number;
  className: string;
}) {
  switch (kind) {
    case "folder":
      return <FolderIcon {...rest} />;
    case "document":
    case "file":
      return <DocumentIcon {...rest} />;
    case "spreadsheet":
      return <SpreadsheetIcon {...rest} />;
    case "slides":
      return <SlidesIcon {...rest} />;
    default:
      return <LinkIcon {...rest} />;
  }
}

/** displayName prefers the title someone gave it. A phone names a photo
 *  IMG_4821.jpg, which says nothing about which model plate it shows. */
export function displayName(file: Attachment): string {
  return file.title ?? file.filename ?? file.link_url ?? "Untitled";
}

/** DescribeUpload asks for the name and note while the file is still in hand.
 *  Both are optional: Enter on an empty form uploads it as it came. */
function DescribeUpload({
  file,
  busy,
  onCancel,
  onSubmit,
}: {
  file: File;
  busy: boolean;
  onCancel: () => void;
  onSubmit: (fields: { title?: string; note?: string }) => Promise<void>;
}) {
  const [title, setTitle] = useState("");
  const [note, setNote] = useState("");

  return (
    <Card>
      <form
        className="space-y-3"
        onSubmit={(e) => {
          e.preventDefault();
          void onSubmit({
            title: title.trim() || undefined,
            note: note.trim() || undefined,
          });
        }}
      >
        <p className="tnum flex flex-wrap items-baseline gap-x-2 text-sm tabular-nums text-ink-muted">
          <span className="font-medium text-ink">{file.name}</span>
          <span className="text-xs text-ink-faint">
            {formatBytes(file.size)}
          </span>
        </p>

        <Field label="Name" hint={`Optional. Empty keeps ${file.name}.`}>
          <input
            className={inputClass}
            autoFocus
            placeholder="Boiler service receipt"
            value={title}
            onChange={(e) => setTitle(e.target.value)}
          />
        </Field>
        <Field label="Note" hint="Optional. What it is, or where it came from.">
          <textarea
            className={inputClass}
            rows={2}
            value={note}
            onChange={(e) => setNote(e.target.value)}
          />
        </Field>

        <div className="flex justify-end gap-2">
          <Button type="button" variant="secondary" onClick={onCancel}>
            Cancel
          </Button>
          <Button type="submit" disabled={busy}>
            {busy ? "Uploading…" : "Upload"}
          </Button>
        </div>
      </form>
    </Card>
  );
}

function AddLink({
  householdID,
  body,
  onCancel,
  onAdded,
  onError,
}: {
  householdID: string;
  body: { asset_id?: string; task_id?: string };
  onCancel: () => void;
  onAdded: () => Promise<void>;
  onError: (message: string) => void;
}) {
  const [url, setUrl] = useState("");
  const [title, setTitle] = useState("");
  const [note, setNote] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  return (
    <Card>
      <form
        className="space-y-3"
        onSubmit={async (e) => {
          e.preventDefault();
          setBusy(true);
          setError("");
          onError("");
          try {
            await api.addAttachmentLink(householdID, {
              url,
              ...body,
              title: title.trim() || undefined,
              note: note.trim() || undefined,
            });
            await onAdded();
          } catch (err) {
            setError(
              err instanceof ApiError ? err.message : "Could not add the link.",
            );
          } finally {
            setBusy(false);
          }
        }}
      >
        <Alert>{error}</Alert>

        <Field
          label="Link"
          hint="A Drive folder, a manufacturer's manual, anything with a URL. It stores no bytes, so it uses none of the household's quota."
        >
          <input
            className={inputClass}
            type="url"
            required
            autoFocus
            placeholder="https://drive.google.com/…"
            value={url}
            onChange={(e) => setUrl(e.target.value)}
          />
        </Field>
        <Field label="Name" hint="Optional. Shown instead of the address.">
          <input
            className={inputClass}
            placeholder="Warranty paperwork"
            value={title}
            onChange={(e) => setTitle(e.target.value)}
          />
        </Field>
        <Field label="Note" hint="Optional.">
          <textarea
            className={inputClass}
            rows={2}
            value={note}
            onChange={(e) => setNote(e.target.value)}
          />
        </Field>

        <div className="flex justify-end gap-2">
          <Button type="button" variant="secondary" onClick={onCancel}>
            Cancel
          </Button>
          <Button type="submit" disabled={busy}>
            {busy ? "Adding…" : "Add the link"}
          </Button>
        </div>
      </form>
    </Card>
  );
}

function EditAttachment({
  householdID,
  file,
  onCancel,
  onSaved,
  onError,
}: {
  householdID: string;
  file: Attachment;
  onCancel: () => void;
  onSaved: () => Promise<void>;
  onError: (message: string) => void;
}) {
  const [title, setTitle] = useState(file.title ?? "");
  const [note, setNote] = useState(file.note ?? "");
  const [url, setURL] = useState(file.link_url ?? "");
  const [busy, setBusy] = useState(false);

  const kind = file.is_link
    ? "link"
    : (file.content_type ?? "").startsWith("image/")
      ? "photo"
      : "file";

  return (
    <Modal title={`Edit this ${kind}`} onClose={onCancel}>
      <form
        className="space-y-3"
        onSubmit={async (e) => {
          e.preventDefault();
          setBusy(true);
          try {
            await api.updateAttachment(householdID, file.id, {
              title,
              note,
              ...(file.is_link ? { url } : {}),
            });
            await onSaved();
          } catch (err) {
            onError(err instanceof ApiError ? err.message : "Could not save.");
            onCancel();
          } finally {
            setBusy(false);
          }
        }}
      >
        {file.is_link && (
          <Field label="Link">
            <input
              className={inputClass}
              type="url"
              required
              autoFocus
              value={url}
              onChange={(e) => setURL(e.target.value)}
            />
          </Field>
        )}
        <Field
          label="Name"
          hint={
            file.filename
              ? `Empty falls back to ${file.filename}.`
              : "Empty falls back to the address."
          }
        >
          <input
            className={inputClass}
            autoFocus={!file.is_link}
            value={title}
            onChange={(e) => setTitle(e.target.value)}
          />
        </Field>
        <Field label="Note" hint="What it is, or where it came from.">
          <textarea
            className={inputClass}
            rows={3}
            value={note}
            onChange={(e) => setNote(e.target.value)}
          />
        </Field>

        <div className="flex justify-end gap-2">
          <Button type="button" variant="secondary" onClick={onCancel}>
            Cancel
          </Button>
          <Button type="submit" disabled={busy}>
            {busy ? "Saving…" : "Save"}
          </Button>
        </div>
      </form>
    </Modal>
  );
}
