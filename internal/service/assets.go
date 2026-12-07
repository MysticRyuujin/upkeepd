package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/MysticRyuujin/upkeepd/internal/store"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// FieldType is what an asset type field accepts. The set is deliberately
// short: every extra type is a form control, a validator, and a way to render
// the value, and these cover what a home inventory actually records.
type FieldType string

const (
	FieldText   FieldType = "text"
	FieldNumber FieldType = "number"
	FieldDate   FieldType = "date"
	FieldURL    FieldType = "url"
	FieldBool   FieldType = "boolean"
	FieldSelect FieldType = "select"
	FieldNote   FieldType = "note"
	// FieldAddress is text with somewhere to look it up. It is its own type
	// rather than plain text because an address is the one value a client can
	// do something with: open a map, or pull the public record.
	FieldAddress FieldType = "address"
)

// AssetTypeField is one entry in an asset type's field list.
type AssetTypeField struct {
	// Key is what the value is stored under in assets.attributes. Stable
	// across renames, so the label can change without orphaning data.
	Key   string    `json:"key"`
	Label string    `json:"label"`
	Type  FieldType `json:"type"`
	// Options is the choice list for a select field, ignored otherwise.
	Options  []string `json:"options,omitempty"`
	Required bool     `json:"required,omitempty"`
	// Hint is help text shown under the input.
	Hint string `json:"hint,omitempty"`
}

var fieldKeyPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,39}$`)

// maxAssetAttributes bounds one asset's stored values. Former values count
// toward it, so a household that keeps changing types eventually has to clear
// some before adding more.
const maxAssetAttributes = 100

func validateFields(raw []AssetTypeField) ([]byte, error) {
	if len(raw) > 40 {
		return nil, badInput("an asset type may define at most 40 fields")
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]AssetTypeField, 0, len(raw))

	for i, f := range raw {
		f.Key = strings.TrimSpace(strings.ToLower(f.Key))
		if !fieldKeyPattern.MatchString(f.Key) {
			return nil, badInput(fmt.Sprintf(
				"field %d: key must start with a letter and use only lowercase letters, digits, and underscores", i+1))
		}
		if _, dup := seen[f.Key]; dup {
			return nil, badInput(fmt.Sprintf("field key %q is used twice", f.Key))
		}
		seen[f.Key] = struct{}{}

		label, err := requiredText(f.Label, fmt.Sprintf("field %d label", i+1), 60)
		if err != nil {
			return nil, err
		}
		f.Label = label

		switch f.Type {
		case FieldText, FieldNumber, FieldDate, FieldURL, FieldBool, FieldNote, FieldAddress:
			f.Options = nil
		case FieldSelect:
			if len(f.Options) == 0 {
				return nil, badInput(fmt.Sprintf("field %q is a select and needs at least one option", f.Key))
			}
			if len(f.Options) > 50 {
				return nil, badInput(fmt.Sprintf("field %q has more than 50 options", f.Key))
			}
		default:
			return nil, badInput(fmt.Sprintf("field %q has unknown type %q", f.Key, f.Type))
		}

		if len([]rune(f.Hint)) > 200 {
			return nil, badInput(fmt.Sprintf("field %q hint must not exceed 200 characters", f.Key))
		}
		out = append(out, f)
	}

	encoded, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("encode asset type fields: %w", err)
	}
	return encoded, nil
}

func decodeFields(raw []byte) ([]AssetTypeField, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var fields []AssetTypeField
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, fmt.Errorf("decode asset type fields: %w", err)
	}
	return fields, nil
}

func decodeAttributes(raw []byte) (map[string]any, error) {
	if len(raw) == 0 {
		return map[string]any{}, nil
	}
	attrs := map[string]any{}
	if err := json.Unmarshal(raw, &attrs); err != nil {
		return nil, fmt.Errorf("decode asset attributes: %w", err)
	}
	return attrs, nil
}

// WriteMode selects which of the shared attribute rules apply.
//
// The rules live in one function because two callers need them and only one
// of those goes through this service: the transfer importer writes rows with
// dbgen directly, so a flag on Create would never reach it.
type WriteMode int

const (
	// WriteInteractive is a person filling in the form. Everything applies.
	WriteInteractive WriteMode = iota
	// WriteArchive is a write that archives, or edits an already archived,
	// asset. Required fields are skipped: archiving is the only way out of an
	// asset whose type gained a field nobody can supply.
	WriteArchive
	// WriteImport is a transfer import. Required fields are skipped and keys
	// the type does not define arrive as former values, because an export
	// carries them and rejecting them would make it unimportable.
	WriteImport
)

func (m WriteMode) skipsRequired() bool { return m == WriteArchive || m == WriteImport }
func (m WriteMode) allowsUnknown() bool { return m == WriteImport }

var dateOnlyPattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// validateValue checks one submitted value against the field that defines it.
func validateValue(f AssetTypeField, value any) error {
	fail := func(want string) error {
		return badInput(fmt.Sprintf("%s must be %s", f.Label, want))
	}
	switch f.Type {
	case FieldText, FieldNote, FieldAddress:
		s, ok := value.(string)
		if !ok {
			return fail("text")
		}
		if len([]rune(s)) > 2000 {
			return fail("at most 2000 characters")
		}
	case FieldNumber:
		n, ok := value.(float64)
		if !ok {
			return fail("a number")
		}
		if math.IsInf(n, 0) || math.IsNaN(n) {
			return fail("a finite number")
		}
	case FieldDate:
		s, ok := value.(string)
		if !ok || !dateOnlyPattern.MatchString(s) {
			return fail("a date in YYYY-MM-DD form")
		}
		if _, err := time.Parse("2006-01-02", s); err != nil {
			return fail("a real calendar date")
		}
	case FieldURL:
		s, ok := value.(string)
		if !ok || !(strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://")) {
			return fail("a link starting with http:// or https://")
		}
		if len([]rune(s)) > 2000 {
			return fail("at most 2000 characters")
		}
	case FieldBool:
		if _, ok := value.(bool); !ok {
			return fail("yes or no")
		}
	case FieldSelect:
		s, ok := value.(string)
		if !ok {
			return fail("one of the listed choices")
		}
		for _, opt := range f.Options {
			if opt == s {
				return nil
			}
		}
		return fail("one of the listed choices")
	}
	return nil
}

// present reports whether a submitted value satisfies a required field. A
// number of zero and a boolean false are answers; a blank string is not.
func present(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case string:
		return strings.TrimSpace(v) != ""
	default:
		return true
	}
}

// validateAttributes applies the type's rules to a submitted attribute map.
//
// stored is the asset's current attributes, or nil on create. Unknown keys are
// the delta rule: a key the type does not define passes only when it is
// already stored with the same value, which is what keeps former values
// editable without letting a client invent new ones.
func validateAttributes(
	fields []AssetTypeField, submitted, stored map[string]any, mode WriteMode,
) error {
	if len(submitted) > maxAssetAttributes {
		return badInput(fmt.Sprintf("an asset may carry at most %d values", maxAssetAttributes))
	}

	byKey := make(map[string]AssetTypeField, len(fields))
	for _, f := range fields {
		byKey[f.Key] = f
	}

	for key, value := range submitted {
		if !fieldKeyPattern.MatchString(key) {
			return badInput(fmt.Sprintf("value key %q must use lowercase letters, digits, and underscores", key))
		}
		f, active := byKey[key]
		if active {
			if value == nil {
				continue
			}
			if err := validateValue(f, value); err != nil {
				return err
			}
			continue
		}
		if mode.allowsUnknown() {
			if s, ok := value.(string); ok && len([]rune(s)) > 2000 {
				return badInput(fmt.Sprintf("former value %q must not exceed 2000 characters", key))
			}
			continue
		}
		// A former value may stay, but only exactly as it was stored.
		old, existed := stored[key]
		if !existed || !sameJSON(old, value) {
			return badInput(fmt.Sprintf("%q is not a field of this asset type", key))
		}
	}

	if mode.skipsRequired() {
		return nil
	}
	for _, f := range fields {
		if !f.Required {
			continue
		}
		if !present(submitted[f.Key]) {
			return badInput(fmt.Sprintf("%s is required", f.Label))
		}
	}
	return nil
}

// sameJSON compares two decoded JSON values. Former values are round-tripped
// through the database, so comparing the encoded form avoids float and map
// ordering differences that reflect.DeepEqual would report as a change.
func sameJSON(a, b any) bool {
	ab, err := json.Marshal(a)
	if err != nil {
		return false
	}
	bb, err := json.Marshal(b)
	if err != nil {
		return false
	}
	return string(ab) == string(bb)
}

// MissingDetails lists the labels an asset still needs. It is derived on read
// rather than stored, so changing a type updates every asset at once.
func MissingDetails(fields []AssetTypeField, attrs map[string]any) []string {
	var missing []string
	for _, f := range fields {
		value, ok := attrs[f.Key]
		if f.Required && !present(value) {
			missing = append(missing, f.Label)
			continue
		}
		if ok && value != nil && present(value) {
			if err := validateValue(f, value); err != nil {
				missing = append(missing, f.Label)
			}
		}
	}
	return missing
}

func seedAssetTypes(ctx context.Context, q *dbgen.Queries, householdID uuid.UUID) error {
	for _, t := range DefaultAssetTypes {
		// validateFields rather than a plain marshal: a type with no fields
		// must store [] and not null, or every reader has to handle both.
		encoded, err := validateFields(t.Fields)
		if err != nil {
			return fmt.Errorf("encode asset type %q: %w", t.Slug, err)
		}
		slug, revision := t.Slug, t.Revision
		if _, err := q.CreateAssetType(ctx, dbgen.CreateAssetTypeParams{
			HouseholdID:     householdID,
			Name:            t.Name,
			Fields:          encoded,
			CatalogSlug:     &slug,
			CatalogRevision: &revision,
		}); err != nil {
			return fmt.Errorf("seed asset type %q: %w", t.Slug, err)
		}
	}
	return nil
}

// Assets holds the rules for the asset tree, its types, and its meters.
type Assets struct {
	db *store.Pool
}

// NewAssets builds the asset service.
func NewAssets(db *store.Pool) *Assets { return &Assets{db: db} }

// AssetInput is the writable shape of an asset. Every field is present, so a
// write replaces the record rather than merging into it: the form always
// sends the whole thing, and a partial merge makes "clear this field"
// impossible to express.
type AssetInput struct {
	Name        string
	Notes       *string
	AssetTypeID uuid.UUID
	ParentID    *uuid.UUID
	Attributes  map[string]any
	Archived    bool
}

func (in *AssetInput) normalize() error {
	name, err := requiredText(in.Name, "name", 200)
	if err != nil {
		return err
	}
	in.Name = name

	if in.AssetTypeID == uuid.Nil {
		return badInput("an asset type is required")
	}

	if in.Notes != nil {
		notes := strings.TrimSpace(*in.Notes)
		if len([]rune(notes)) > 5000 {
			return badInput("notes must not exceed 5000 characters")
		}
		if notes == "" {
			in.Notes = nil
		} else {
			in.Notes = &notes
		}
	}
	if in.Attributes == nil {
		in.Attributes = map[string]any{}
	}
	return nil
}

// ErrAssetCycle is returned when a parent change would make an asset its own
// ancestor. The database refuses it too; this turns that into a message.
var ErrAssetCycle = errors.New("an asset cannot be placed inside itself")

// ErrAssetFieldKeyInUse is returned when a type would gain a field whose key
// holds former values on its assets. The wrapper names the field.
var ErrAssetFieldKeyInUse = errors.New("field key in use")

// ErrAssetTypeInUse is returned when a type still has assets, or is the last
// one a household has.
var ErrAssetTypeInUse = errors.New("this asset type is still in use")

// ErrAssetDeleteNeedsConfirmation is returned when a permanent delete would
// destroy meters, readings, or files. The caller repeats the request with the
// asset's exact name.
var ErrAssetDeleteNeedsConfirmation = errors.New("this delete removes data that cannot be recovered")

func assetWriteError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		if pgErr.Code == "23514" {
			switch {
			case strings.Contains(pgErr.Message, "ancestor"), pgErr.ConstraintName == "assets_parent_not_self":
				return ErrAssetCycle
			case strings.Contains(pgErr.Message, "deeper than"):
				return badInput("the asset hierarchy is limited to 32 levels")
			}
		}
		// The composite key covers the type and the parent alike, so the
		// message names both rather than guessing which one was wrong.
		if pgErr.Code == "23503" {
			return badInput("the asset type or parent does not belong to this household")
		}
	}
	return err
}

// loadTypeFields reads one asset type's field list and confirms it belongs to
// the household. A type from another household reads as not found.
func loadTypeFields(
	ctx context.Context, q *dbgen.Queries, householdID, typeID uuid.UUID,
) ([]AssetTypeField, error) {
	row, err := q.GetAssetType(ctx, dbgen.GetAssetTypeParams{HouseholdID: householdID, ID: typeID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, badInput("that asset type does not exist in this household")
	}
	if err != nil {
		return nil, err
	}
	return decodeFields(row.Fields)
}

// Create adds an asset.
func (a *Assets) Create(ctx context.Context, householdID uuid.UUID, in AssetInput) (dbgen.Asset, error) {
	if err := in.normalize(); err != nil {
		return dbgen.Asset{}, err
	}

	var out dbgen.Asset
	err := a.db.InHousehold(ctx, householdID, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		fields, err := loadTypeFields(ctx, q, householdID, in.AssetTypeID)
		if err != nil {
			return err
		}
		mode := WriteInteractive
		if in.Archived {
			mode = WriteArchive
		}
		if err := validateAttributes(fields, in.Attributes, nil, mode); err != nil {
			return err
		}
		attrs, err := json.Marshal(in.Attributes)
		if err != nil {
			return fmt.Errorf("encode attributes: %w", err)
		}

		out, err = q.CreateAsset(ctx, dbgen.CreateAssetParams{
			HouseholdID: householdID,
			AssetTypeID: in.AssetTypeID,
			ParentID:    in.ParentID,
			Name:        in.Name,
			Notes:       in.Notes,
			Attributes:  attrs,
		})
		return assetWriteError(err)
	})
	return out, err
}

// Update replaces an asset.
func (a *Assets) Update(ctx context.Context, householdID, assetID uuid.UUID, in AssetInput) (dbgen.Asset, error) {
	if err := in.normalize(); err != nil {
		return dbgen.Asset{}, err
	}
	if in.ParentID != nil && *in.ParentID == assetID {
		return dbgen.Asset{}, ErrAssetCycle
	}

	var out dbgen.Asset
	err := a.db.InHousehold(ctx, householdID, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		current, err := q.GetAsset(ctx, dbgen.GetAssetParams{HouseholdID: householdID, ID: assetID})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}

		fields, err := loadTypeFields(ctx, q, householdID, in.AssetTypeID)
		if err != nil {
			return err
		}
		stored, err := decodeAttributes(current.Attributes)
		if err != nil {
			return err
		}
		// An asset on its way into the archive, or already there, is exempt
		// from required fields. Otherwise a type change could trap it in the
		// active list with no way to satisfy the new field.
		mode := WriteInteractive
		if in.Archived || current.ArchivedAt.Valid {
			mode = WriteArchive
		}
		if err := validateAttributes(fields, in.Attributes, stored, mode); err != nil {
			return err
		}
		attrs, err := json.Marshal(in.Attributes)
		if err != nil {
			return fmt.Errorf("encode attributes: %w", err)
		}

		// Archiving stamps the moment it happened; unarchiving clears it.
		// Re-archiving keeps the original stamp, so the date means "archived
		// since" rather than "last touched".
		archivedAt := current.ArchivedAt
		switch {
		case in.Archived && !archivedAt.Valid:
			archivedAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
		case !in.Archived:
			archivedAt = pgtype.Timestamptz{}
		}

		out, err = q.UpdateAsset(ctx, dbgen.UpdateAssetParams{
			HouseholdID: householdID,
			ID:          assetID,
			AssetTypeID: in.AssetTypeID,
			ParentID:    in.ParentID,
			Name:        in.Name,
			Notes:       in.Notes,
			Attributes:  attrs,
			ArchivedAt:  archivedAt,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return assetWriteError(err)
	})
	return out, err
}

// DeleteImpact is what a permanent asset delete will change. Children and
// tasks survive as unlinked records; meters, readings, and attachments do not.
type DeleteImpact struct {
	Children    int64 `json:"children"`
	Tasks       int64 `json:"tasks"`
	Meters      int64 `json:"meters"`
	Readings    int64 `json:"readings"`
	Attachments int64 `json:"attachments"`
}

// Destructive reports whether the delete removes anything unrecoverable.
func (d DeleteImpact) Destructive() bool { return d.Meters > 0 || d.Attachments > 0 }

// Delete removes an asset.
//
// Children and tasks survive: the composite foreign keys unlink them, so they
// surface at the top level rather than disappearing with their history. Meters,
// readings, and attachments cascade, which cannot be undone, so that case needs
// the asset's exact name. The count is taken inside the same transaction as the
// delete, so a meter added while the dialog was open still forces confirmation.
//
// The attachment files are removed by a job enqueued in this transaction. A
// crash after the commit then loses nothing: the job is committed with the
// delete and the worker picks it up.
func (a *Assets) Delete(
	ctx context.Context, householdID, assetID uuid.UUID, confirmName string, enqueue EnqueueInTx,
) (DeleteImpact, error) {
	var impact DeleteImpact
	err := a.db.InHousehold(ctx, householdID, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		asset, err := q.GetAsset(ctx, dbgen.GetAssetParams{HouseholdID: householdID, ID: assetID})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}

		row, err := q.AssetDeleteImpact(ctx, dbgen.AssetDeleteImpactParams{
			HouseholdID: householdID, ParentID: &assetID,
		})
		if err != nil {
			return err
		}
		impact = DeleteImpact{
			Children: row.Children, Tasks: row.Tasks, Meters: row.Meters,
			Readings: row.Readings, Attachments: row.Attachments,
		}
		if impact.Destructive() && confirmName != asset.Name {
			return ErrAssetDeleteNeedsConfirmation
		}

		// The same lock an upload takes. Without it a file committed between
		// the key query and the delete is cascaded with its key unseen, and
		// its bytes wait for the next daily sweep. Holding it means an upload
		// racing this either commits first, and is collected, or blocks and
		// then fails on the foreign key with its own file already cleaned up.
		if err := q.LockHouseholdQuota(ctx, householdID.String()); err != nil {
			return err
		}

		keys, err := q.ListAssetAttachmentKeys(ctx, dbgen.ListAssetAttachmentKeysParams{
			HouseholdID: householdID, AssetID: &assetID,
		})
		if err != nil {
			return err
		}

		n, err := q.DeleteAsset(ctx, dbgen.DeleteAssetParams{HouseholdID: householdID, ID: assetID})
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
		if len(keys) > 0 && enqueue != nil {
			return enqueue(ctx, tx, householdID, keys)
		}
		return nil
	})
	return impact, err
}

// EnqueueInTx hands orphaned attachment keys to the job queue inside the
// deleting transaction. The service takes it as a function so the asset
// package does not depend on the job package.
type EnqueueInTx func(ctx context.Context, tx pgx.Tx, householdID uuid.UUID, storageKeys []string) error

// CreateAssetType adds an asset type.
func (a *Assets) CreateAssetType(
	ctx context.Context, householdID uuid.UUID, name string, fields []AssetTypeField,
) (dbgen.AssetType, error) {
	name, err := requiredText(name, "name", 100)
	if err != nil {
		return dbgen.AssetType{}, err
	}
	encoded, err := validateFields(fields)
	if err != nil {
		return dbgen.AssetType{}, err
	}

	var out dbgen.AssetType
	err = a.db.InHousehold(ctx, householdID, func(tx pgx.Tx) error {
		var err error
		out, err = dbgen.New(tx).CreateAssetType(ctx, dbgen.CreateAssetTypeParams{
			HouseholdID: householdID,
			Name:        name,
			Fields:      encoded,
		})
		return assetTypeWriteError(err)
	})
	return out, err
}

// UpdateAssetType replaces a type's definition. Existing assets keep the
// values they already hold: a removed field stops being shown but its value
// stays in attributes as a former value, so removing a field by mistake loses
// nothing.
func (a *Assets) UpdateAssetType(
	ctx context.Context, householdID, typeID uuid.UUID, name string, fields []AssetTypeField,
) (dbgen.AssetType, error) {
	name, err := requiredText(name, "name", 100)
	if err != nil {
		return dbgen.AssetType{}, err
	}
	encoded, err := validateFields(fields)
	if err != nil {
		return dbgen.AssetType{}, err
	}

	var out dbgen.AssetType
	err = a.db.InHousehold(ctx, householdID, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		row, err := q.GetAssetType(ctx, dbgen.GetAssetTypeParams{HouseholdID: householdID, ID: typeID})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		before, err := decodeFields(row.Fields)
		if err != nil {
			return err
		}
		after, err := decodeFields(encoded)
		if err != nil {
			return err
		}
		if err := refuseFormerKeys(ctx, q, householdID, typeID, before, after); err != nil {
			return err
		}
		out, err = q.UpdateAssetType(ctx, dbgen.UpdateAssetTypeParams{
			HouseholdID: householdID,
			ID:          typeID,
			Name:        name,
			Fields:      encoded,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return assetTypeWriteError(err)
	})
	return out, err
}

// refuseFormerKeys refuses a field that is new to the type when an asset of
// the type holds a value under its key. That is a former value, and the new
// field would show it as its own.
func refuseFormerKeys(
	ctx context.Context, q *dbgen.Queries, householdID, typeID uuid.UUID, before, after []AssetTypeField,
) error {
	known := make(map[string]bool, len(before))
	for _, f := range before {
		known[f.Key] = true
	}
	var added []string
	for _, f := range after {
		if !known[f.Key] {
			added = append(added, f.Key)
		}
	}
	if len(added) == 0 {
		return nil
	}
	held, err := q.ListAssetAttributeKeysInUse(ctx, dbgen.ListAssetAttributeKeysInUseParams{
		HouseholdID: householdID, AssetTypeID: typeID, Keys: added,
	})
	if err != nil || len(held) == 0 {
		return err
	}
	for _, f := range after {
		if f.Key == held[0] {
			return fmt.Errorf("%w: Assets of this type hold former values with the key %q. "+
				"Choose another label for the field %q.", ErrAssetFieldKeyInUse, f.Key, f.Label)
		}
	}
	return nil
}

// AssetTypeUse is why a type cannot be deleted yet.
type AssetTypeUse struct {
	Assets int64 `json:"assets"`
	Last   bool  `json:"last"`
}

// DeleteAssetType removes a type. The database would refuse a type still in
// use, but the count is read first so the message can name it. A household
// always keeps one type, because an asset cannot be created without one.
func (a *Assets) DeleteAssetType(
	ctx context.Context, householdID, typeID uuid.UUID,
) (AssetTypeUse, error) {
	var use AssetTypeUse
	err := a.db.InHousehold(ctx, householdID, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		count, err := q.CountAssetsOfType(ctx, dbgen.CountAssetsOfTypeParams{
			HouseholdID: householdID, AssetTypeID: typeID,
		})
		if err != nil {
			return err
		}
		total, err := q.CountAssetTypes(ctx, householdID)
		if err != nil {
			return err
		}
		if count > 0 || total <= 1 {
			use = AssetTypeUse{Assets: count, Last: total <= 1}
			return ErrAssetTypeInUse
		}

		n, err := q.DeleteAssetType(ctx, dbgen.DeleteAssetTypeParams{
			HouseholdID: householdID, ID: typeID,
		})
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
		return nil
	})
	return use, err
}

func assetTypeWriteError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.ConstraintName == "asset_types_household_name_key" {
		return badInput("an asset type with that name already exists")
	}
	return err
}

// UpdateMeter renames a meter or changes its unit.
func (a *Assets) UpdateMeter(
	ctx context.Context, householdID, meterID uuid.UUID, name, unit string, cumulative bool,
) (dbgen.Meter, error) {
	name, err := requiredText(name, "name", 100)
	if err != nil {
		return dbgen.Meter{}, err
	}
	unit, err = requiredText(unit, "unit", 20)
	if err != nil {
		return dbgen.Meter{}, err
	}

	var out dbgen.Meter
	err = a.db.InHousehold(ctx, householdID, func(tx pgx.Tx) error {
		var err error
		out, err = dbgen.New(tx).UpdateMeter(ctx, dbgen.UpdateMeterParams{
			HouseholdID: householdID,
			ID:          meterID,
			Name:        name,
			Unit:        unit,
			Cumulative:  cumulative,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	})
	return out, err
}

// DeleteMeter removes a meter and its readings. A task with a threshold on it
// keeps its schedule; the condition simply stops matching, which surfaces in
// the task as a meter that no longer exists rather than a silent change of
// due date.
func (a *Assets) DeleteMeter(ctx context.Context, householdID, meterID uuid.UUID) error {
	return a.db.InHousehold(ctx, householdID, func(tx pgx.Tx) error {
		n, err := dbgen.New(tx).DeleteMeter(ctx, dbgen.DeleteMeterParams{
			HouseholdID: householdID, ID: meterID,
		})
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
		return nil
	})
}
