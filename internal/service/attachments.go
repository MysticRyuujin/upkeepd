package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/config"
	"github.com/MysticRyuujin/upkeepd/internal/store"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// Attachments stores photos and documents against an asset or a task.
//
// Bytes go on the data volume, metadata goes in the database. Keeping the
// files out of Postgres keeps a dump small enough to restore quickly, and the
// data volume is already in the backup path because the instance secret lives
// there. The trade is that a backup must cover both, which the backup script
// now does.
type Attachments struct {
	db   *store.Pool
	root string
	cfg  config.Attachments
}

// NewAttachments builds the attachment service rooted at dir.
func NewAttachments(db *store.Pool, dir string, cfg config.Attachments) (*Attachments, error) {
	// Fail at startup rather than at first upload: a data directory that
	// cannot be written is a deployment problem, and it should surface while
	// someone is still watching the logs.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("attachment directory %s: %w", dir, err)
	}
	return &Attachments{db: db, root: dir, cfg: cfg}, nil
}

// ErrAttachmentTooLarge and friends are the refusals a user can act on.
var (
	ErrAttachmentTooLarge = errors.New("that file is too large")
	ErrQuotaExceeded      = errors.New("this household has used all of its attachment storage")
	ErrUnsupportedType    = errors.New("that file type is not accepted")
)

// UploadInput is one incoming file. Exactly one of AssetID and TaskID is set.
type UploadInput struct {
	AssetID     *uuid.UUID
	TaskID      *uuid.UUID
	Filename    string
	ContentType string
	// Title is what to call it in a list. Empty falls back to the filename.
	Title      string
	Note       string
	UploadedBy uuid.UUID
	Body       io.Reader
}

// LinkInput records a document that lives somewhere else: a shared Drive
// folder, a manufacturer's manual, a scan in another system. Exactly one of
// AssetID and TaskID is set.
type LinkInput struct {
	AssetID    *uuid.UUID
	TaskID     *uuid.UUID
	URL        string
	Title      string
	Note       string
	UploadedBy uuid.UUID
}

// details normalizes the title and note both inputs carry.
func details(title, note string) (*string, *string, error) {
	var titlePtr, notePtr *string
	title = strings.TrimSpace(title)
	if title != "" {
		if len([]rune(title)) > 200 {
			return nil, nil, badInput("a title must not exceed 200 characters")
		}
		titlePtr = &title
	}
	note = strings.TrimSpace(note)
	if note != "" {
		if len([]rune(note)) > 2000 {
			return nil, nil, badInput("a note must not exceed 2000 characters")
		}
		notePtr = &note
	}
	return titlePtr, notePtr, nil
}

// AddLink records a link. It stores no bytes, so it uses no quota and there is
// nothing on disk to clean up when it goes.
func (a *Attachments) AddLink(
	ctx context.Context, householdID uuid.UUID, in LinkInput,
) (dbgen.Attachment, error) {
	if (in.AssetID == nil) == (in.TaskID == nil) {
		return dbgen.Attachment{}, badInput("an attachment belongs to exactly one asset or one task")
	}
	link, err := attachmentLink(in.URL)
	if err != nil {
		return dbgen.Attachment{}, err
	}
	title, note, err := details(in.Title, in.Note)
	if err != nil {
		return dbgen.Attachment{}, err
	}

	var out dbgen.Attachment
	err = a.db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		var err error
		out, err = dbgen.New(tx).CreateAttachmentLink(ctx, dbgen.CreateAttachmentLinkParams{
			HouseholdID: householdID,
			AssetID:     in.AssetID,
			TaskID:      in.TaskID,
			LinkUrl:     &link,
			Title:       title,
			Note:        note,
			UploadedBy:  &in.UploadedBy,
		})
		return err
	})
	return out, err
}

func attachmentLink(value string) (string, error) {
	link := strings.TrimSpace(value)
	if !strings.HasPrefix(link, "http://") && !strings.HasPrefix(link, "https://") {
		return "", badInput("a link must start with http:// or https://")
	}
	if len([]rune(link)) > 2000 {
		return "", badInput("a link must not exceed 2000 characters")
	}
	return link, nil
}

// UpdateDetails changes an attachment's display details. It can also change
// the URL when the attachment is a link. Stored file bytes remain immutable.
//
// A nil title or note keeps the stored value. An empty one clears it.
func (a *Attachments) UpdateDetails(
	ctx context.Context, householdID, attachmentID uuid.UUID, titleIn, noteIn, urlIn *string,
) (dbgen.Attachment, error) {
	title, note, err := details(derefString(titleIn), derefString(noteIn))
	if err != nil {
		return dbgen.Attachment{}, err
	}
	var link *string
	if urlIn != nil {
		normalized, err := attachmentLink(*urlIn)
		if err != nil {
			return dbgen.Attachment{}, err
		}
		link = &normalized
	}

	var out dbgen.Attachment
	err = a.db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		if link != nil {
			stored, err := q.GetAttachment(ctx, dbgen.GetAttachmentParams{
				HouseholdID: householdID, ID: attachmentID,
			})
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			if err != nil {
				return err
			}
			if stored.LinkUrl == nil {
				return badInput("a stored file does not have a link URL")
			}
		}

		var err error
		out, err = q.UpdateAttachmentDetails(ctx, dbgen.UpdateAttachmentDetailsParams{
			HouseholdID: householdID, ID: attachmentID,
			SetTitle: titleIn != nil, Title: title,
			SetNote: noteIn != nil, Note: note,
			LinkUrl: link,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	})
	return out, err
}

// Upload writes a file and records it.
func (a *Attachments) Upload(ctx context.Context, householdID uuid.UUID, in UploadInput) (dbgen.Attachment, error) {
	if (in.AssetID == nil) == (in.TaskID == nil) {
		return dbgen.Attachment{}, badInput("an attachment belongs to exactly one asset or one task")
	}

	ext, ok := a.cfg.ExtensionFor(in.ContentType)
	if !ok {
		return dbgen.Attachment{}, fmt.Errorf("%w: %s. Accepted: %s",
			ErrUnsupportedType, in.ContentType, strings.Join(a.cfg.AcceptedTypes(), ", "))
	}

	filename := sanitizeFilename(in.Filename)
	if filename == "" {
		return dbgen.Attachment{}, badInput("the file needs a name")
	}

	// The key embeds the household so a stray file on disk can be traced back
	// to its tenant, and a uuid so two uploads of the same photo never race
	// for one path.
	id := uuid.New()
	key := filepath.Join(householdID.String(), id.String()+ext)
	full := filepath.Join(a.root, key)

	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		return dbgen.Attachment{}, fmt.Errorf("create attachment directory: %w", err)
	}

	title, note, err := details(in.Title, in.Note)
	if err != nil {
		return dbgen.Attachment{}, err
	}

	written, sum, err := a.writeCapped(full, in.Body)
	if err != nil {
		_ = os.Remove(full)
		return dbgen.Attachment{}, err
	}

	var out dbgen.Attachment
	err = a.db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		// Serialized per household. Without the lock, concurrent uploads each
		// read the same total before any of them commits, so they all pass a
		// check that none of them would have passed together.
		if err := q.LockHouseholdQuota(ctx, householdID.String()); err != nil {
			return err
		}

		// Checked after the write rather than before, because the size is not
		// known until the body is drained. The row is what makes a file real,
		// so refusing here and deleting leaves nothing behind.
		used, err := q.SumAttachmentBytes(ctx, householdID)
		if err != nil {
			return err
		}
		if used+written > a.cfg.MaxHouseholdBytes {
			return fmt.Errorf("%w: the limit is %s", ErrQuotaExceeded, a.cfg.HumanQuota())
		}

		out, err = q.CreateAttachment(ctx, dbgen.CreateAttachmentParams{
			HouseholdID: householdID,
			AssetID:     in.AssetID,
			TaskID:      in.TaskID,
			Filename:    &filename,
			ContentType: &in.ContentType,
			ByteSize:    &written,
			Checksum:    &sum,
			StorageKey:  &key,
			Title:       title,
			Note:        note,
			UploadedBy:  &in.UploadedBy,
		})
		return err
	})
	if err != nil {
		_ = os.Remove(full)
		return dbgen.Attachment{}, err
	}
	return out, nil
}

// writeCapped streams to disk, refusing anything past the per-file limit
// without buffering the whole upload in memory first.
func (a *Attachments) writeCapped(path string, body io.Reader) (int64, string, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, "", fmt.Errorf("create attachment file: %w", err)
	}
	defer func() { _ = f.Close() }()

	hash := sha256.New()
	// One byte past the limit is enough to know the file is over it.
	limited := io.LimitReader(body, a.cfg.MaxBytes+1)
	written, err := io.Copy(io.MultiWriter(f, hash), limited)
	if err != nil {
		return 0, "", fmt.Errorf("write attachment: %w", err)
	}
	if written > a.cfg.MaxBytes {
		return 0, "", fmt.Errorf("%w: the limit is %s", ErrAttachmentTooLarge, a.cfg.HumanMaxBytes())
	}
	if written == 0 {
		return 0, "", badInput("the file is empty")
	}
	if err := f.Sync(); err != nil {
		return 0, "", fmt.Errorf("flush attachment: %w", err)
	}
	return written, hex.EncodeToString(hash.Sum(nil)), nil
}

// Open returns the metadata and an open reader for one attachment.
func (a *Attachments) Open(
	ctx context.Context, householdID, attachmentID uuid.UUID,
) (dbgen.Attachment, io.ReadSeekCloser, error) {
	var row dbgen.Attachment
	err := a.db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		var err error
		row, err = dbgen.New(tx).GetAttachment(ctx, dbgen.GetAttachmentParams{
			HouseholdID: householdID, ID: attachmentID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	})
	if err != nil {
		return dbgen.Attachment{}, nil, err
	}

	if row.StorageKey == nil {
		// A link has nothing to stream. The client follows link_url itself.
		return dbgen.Attachment{}, nil, badInput("that attachment is a link, not a stored file")
	}

	f, err := os.Open(a.pathFor(*row.StorageKey))
	if errors.Is(err, os.ErrNotExist) {
		// The row outliving its file means a partial restore. Say so rather
		// than returning a zero-length download that looks like success.
		return dbgen.Attachment{}, nil, fmt.Errorf("%w: the stored file is missing", ErrNotFound)
	}
	if err != nil {
		return dbgen.Attachment{}, nil, err
	}
	return row, f, nil
}

// Delete removes the row and then the file.
func (a *Attachments) Delete(ctx context.Context, householdID, attachmentID uuid.UUID) error {
	var row dbgen.Attachment
	err := a.db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		var err error
		row, err = dbgen.New(tx).DeleteAttachment(ctx, dbgen.DeleteAttachmentParams{
			HouseholdID: householdID, ID: attachmentID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	})
	if err != nil {
		return err
	}
	// The row is gone, so the file is already unreachable. A failure to
	// unlink leaves a stray byte on disk, not a broken reference, and the
	// sweep below catches it later.
	if row.StorageKey == nil {
		return nil
	}
	if err := os.Remove(a.pathFor(*row.StorageKey)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove attachment file: %w", err)
	}
	return nil
}

// RemoveFiles deletes stored files by key, for rows the database has already
// removed by cascade. A key with no file is not an error: the job that calls
// this retries, and a second run finds the file gone.
func (a *Attachments) RemoveFiles(storageKeys []string) error {
	for _, key := range storageKeys {
		if err := os.Remove(a.pathFor(key)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove attachment file: %w", err)
		}
	}
	return nil
}

// pathFor resolves a storage key under the root, refusing anything that
// escapes it. Keys are generated here, never supplied, but a corrupted row
// must not be able to read /etc/passwd.
func (a *Attachments) pathFor(key string) string {
	clean := filepath.Clean(filepath.Join(a.root, key))
	if !strings.HasPrefix(clean, filepath.Clean(a.root)+string(os.PathSeparator)) {
		return filepath.Join(a.root, "refused")
	}
	return clean
}

// sweepGrace is how long a file with no row is left alone. Upload writes the
// bytes before it commits the row, so a sweep that runs in that gap would
// delete a live upload and leave the committed row pointing at nothing.
const sweepGrace = time.Hour

// SweepOrphans deletes files with no row, which is what a failed upload or a
// database restore from an older backup leaves behind.
func (a *Attachments) SweepOrphans(ctx context.Context, householdID uuid.UUID) (int, error) {
	var keys []string
	if err := a.db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		var err error
		keys, err = dbgen.New(tx).ListHouseholdAttachmentKeys(ctx, householdID)
		return err
	}); err != nil {
		return 0, err
	}

	known := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		known[k] = struct{}{}
	}

	dir := filepath.Join(a.root, householdID.String())
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}

	removed := 0
	// Compared against a filesystem mtime, so this reads the host clock
	// rather than the domain clock a test can move.
	cutoff := time.Now().Add(-sweepGrace)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		key := filepath.Join(householdID.String(), e.Name())
		if _, ok := known[key]; ok {
			continue
		}
		info, err := e.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, e.Name())); err == nil {
			removed++
		}
	}
	return removed, nil
}

// SweepDeletedHouseholds removes directories whose household is gone.
//
// SweepOrphans is driven by the households that still exist, so it can never
// look inside the directory of one that does not. Deleting a household relies
// entirely on the remove_files job, and that job is capped at five attempts:
// a full volume or a permissions fault exhausts it, the household row is gone,
// and nothing afterwards is able to find those bytes again. This is what finds
// them.
//
// The directory listing is taken before the household set on purpose. A
// household created between the two reads has no directory in the list, so it
// cannot be judged missing; one deleted between them keeps its directory until
// the next pass, which is the harmless direction to be wrong in.
func (a *Attachments) SweepDeletedHouseholds(
	ctx context.Context, liveHouseholds func(context.Context) (map[uuid.UUID]struct{}, error),
) (int, error) {
	entries, err := os.ReadDir(a.root)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}

	// Read after the listing, not before. Taking it first would let a
	// household created in between be absent from the set while its directory
	// is present in the listing, and this would delete a live household's
	// files.
	live, err := liveHouseholds(ctx)
	if err != nil {
		return 0, err
	}

	removed := 0
	cutoff := time.Now().Add(-sweepGrace)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		id, err := uuid.Parse(e.Name())
		if err != nil {
			// Not a household directory. Something else put it here, so it is
			// not this sweep's to remove.
			continue
		}
		if _, ok := live[id]; ok {
			continue
		}
		info, err := e.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(a.root, e.Name())); err == nil {
			removed++
		}
	}
	return removed, nil
}

// sanitizeFilename keeps the display name harmless: no path separators, no
// leading dots, and bounded length. It never reaches the filesystem, but it
// does reach a Content-Disposition header and a browser's save dialog.
func sanitizeFilename(name string) string {
	name = strings.TrimSpace(name)
	name = strings.ReplaceAll(name, "\\", "/")
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '"' {
			return -1
		}
		return r
	}, name)
	name = strings.TrimLeft(name, ".")
	if len([]rune(name)) > 255 {
		name = string([]rune(name)[:255])
	}
	return strings.TrimSpace(name)
}
