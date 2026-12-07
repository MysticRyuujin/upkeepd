package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/store"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// ExportVersion is the format number carried in every export.
//
// A reader that does not recognize it refuses rather than guessing, which is
// the whole point of writing one down: Centriq shut down and took its users'
// data with it, and the tools that rescued them did it by reading a file.
// Version 3 adds asset type catalog metadata and removes asset type icons.
// Older pre-release formats have no reader.
const ExportVersion = 3

// Export is one household, whole, in a form that can be read back.
//
// Deliberately excluded: occurrences, which are projections and are rebuilt on
// import; calendar accounts and feed tokens, which are credentials tied to
// this instance; and attachment bytes, which travel as files beside the JSON
// rather than base64 inside it.
type Export struct {
	Version    int       `json:"version"`
	ExportedAt time.Time `json:"exported_at"`
	Instance   string    `json:"instance,omitempty"`

	Household      ExportHousehold      `json:"household"`
	TaskCategories []ExportTaskCategory `json:"task_categories"`
	AssetTypes     []ExportAssetType    `json:"asset_types"`
	Assets         []ExportAsset        `json:"assets"`
	Meters         []ExportMeter        `json:"meters"`
	Tasks          []ExportTask         `json:"tasks"`
	Attachments    []ExportAttachment   `json:"attachments"`
}

type ExportHousehold struct {
	Name       string `json:"name"`
	Timezone   string `json:"timezone"`
	Locale     string `json:"locale"`
	UnitSystem string `json:"unit_system"`
	WeekStart  int16  `json:"week_start"`
	// Absent from exports made before the setting existed, which then
	// import with it off, the default.
	RollOverdueEvents bool `json:"roll_overdue_events"`
}

type ExportTaskCategory struct {
	// Ref is the identifier other records point at, unique within the file.
	// Real uuids are not reused on import, so a file can be loaded into an
	// instance that already holds those ids.
	Ref        string  `json:"ref"`
	Name       string  `json:"name"`
	Icon       *string `json:"icon,omitempty"`
	Color      *string `json:"color,omitempty"`
	SeededSlug *string `json:"seeded_slug,omitempty"`
	SortOrder  int32   `json:"sort_order"`
}

type ExportAssetType struct {
	Ref             string           `json:"ref"`
	Name            string           `json:"name"`
	Fields          []AssetTypeField `json:"fields"`
	CatalogSlug     *string          `json:"catalog_slug,omitempty"`
	CatalogRevision *int32           `json:"catalog_revision,omitempty"`
}

type ExportAsset struct {
	Ref          string  `json:"ref"`
	Name         string  `json:"name"`
	Notes        *string `json:"notes,omitempty"`
	AssetTypeRef string  `json:"asset_type_ref"`
	ParentRef    *string `json:"parent_ref,omitempty"`
	// Attributes carries former values too, which is why the importer accepts
	// keys the type does not define.
	Attributes map[string]any `json:"attributes,omitempty"`
	Archived   bool           `json:"archived,omitempty"`
}

type ExportMeter struct {
	Ref        string               `json:"ref"`
	AssetRef   string               `json:"asset_ref"`
	Name       string               `json:"name"`
	Unit       string               `json:"unit"`
	Cumulative bool                 `json:"cumulative"`
	Readings   []ExportMeterReading `json:"readings"`
}

type ExportMeterReading struct {
	// Ref and SupersedesRef carry corrections: a reading that names another
	// replaces it. ResetFrom marks a replaced or rolled-over counter. All
	// three are absent from files written before they existed.
	Ref           string    `json:"ref,omitempty"`
	Value         float64   `json:"value"`
	ObservedAt    time.Time `json:"observed_at"`
	Source        string    `json:"source,omitempty"`
	Note          *string   `json:"note,omitempty"`
	SupersedesRef *string   `json:"supersedes_ref,omitempty"`
	ResetFrom     *float64  `json:"reset_from,omitempty"`
}

type ExportTask struct {
	Ref               string             `json:"ref"`
	Title             string             `json:"title"`
	Notes             *string            `json:"notes,omitempty"`
	TaskCategoryRef   *string            `json:"task_category_ref,omitempty"`
	AssetRef          *string            `json:"asset_ref,omitempty"`
	SnoozeDefaultDays *int32             `json:"snooze_default_days,omitempty"`
	Archived          bool               `json:"archived,omitempty"`
	Schedule          ExportSchedule     `json:"schedule"`
	Completions       []ExportCompletion `json:"completions"`
}

type ExportSchedule struct {
	Kind              string                 `json:"kind"`
	Timezone          string                 `json:"timezone"`
	AllDay            bool                   `json:"all_day,omitempty"`
	LocalTime         string                 `json:"local_time,omitempty"`
	RRule             string                 `json:"rrule,omitempty"`
	DueOn             string                 `json:"due_on,omitempty"`
	IntervalDays      int                    `json:"interval_days,omitempty"`
	WindowDays        int                    `json:"window_days,omitempty"`
	Shift             string                 `json:"shift,omitempty"`
	SeasonStart       string                 `json:"season_start,omitempty"`
	SeasonEnd         string                 `json:"season_end,omitempty"`
	MeterConditions   []ExportMeterCondition `json:"meter_conditions,omitempty"`
	MeterIntervalDays int                    `json:"meter_interval_days,omitempty"`
}

type ExportMeterCondition struct {
	MeterRef  string  `json:"meter_ref"`
	Threshold float64 `json:"threshold"`
}

// ExportCompletion is the history that makes a completion-anchored schedule
// mean anything. Without it an imported "every 90 days after it is done" task
// has no anchor and comes due immediately.
type ExportCompletion struct {
	PerformedAt time.Time `json:"performed_at"`
	Note        *string   `json:"note,omitempty"`
	MeterValue  *float64  `json:"meter_value,omitempty"`
}

// ExportAttachment records a file's metadata. The bytes are fetched
// separately; storage_key is what names them in the archive.
// ExportAttachment is a stored file or a link. A file carries the metadata
// that lets a restore match it to the bytes beside the JSON; a link carries
// only its URL, because there are no bytes to match.
type ExportAttachment struct {
	AssetRef    *string `json:"asset_ref,omitempty"`
	TaskRef     *string `json:"task_ref,omitempty"`
	Filename    *string `json:"filename,omitempty"`
	ContentType *string `json:"content_type,omitempty"`
	ByteSize    *int64  `json:"byte_size,omitempty"`
	Checksum    *string `json:"checksum,omitempty"`
	StorageKey  *string `json:"storage_key,omitempty"`
	LinkURL     *string `json:"link_url,omitempty"`
	Title       *string `json:"title,omitempty"`
	Note        *string `json:"note,omitempty"`
}

// Transfer exports and imports whole households.
type Transfer struct {
	db      *store.Pool
	tasks   *Tasks
	files   *Attachments
	clock   domain.Clock
	baseURL string
}

// NewTransfer builds the service.
func NewTransfer(
	db *store.Pool, tasks *Tasks, files *Attachments, clock domain.Clock, baseURL string,
) *Transfer {
	if clock == nil {
		clock = domain.SystemClock()
	}
	return &Transfer{db: db, tasks: tasks, files: files, clock: clock, baseURL: baseURL}
}

// Export reads one household into a portable document.
func (t *Transfer) Export(ctx context.Context, householdID uuid.UUID) (Export, error) {
	// Every collection starts empty rather than nil, so a household with no
	// meters exports "meters": [] instead of null and a reader never has to
	// handle both shapes.
	out := Export{
		Version:        ExportVersion,
		ExportedAt:     t.clock.Now().UTC(),
		Instance:       t.baseURL,
		TaskCategories: []ExportTaskCategory{},
		AssetTypes:     []ExportAssetType{},
		Assets:         []ExportAsset{},
		Meters:         []ExportMeter{},
		Tasks:          []ExportTask{},
		Attachments:    []ExportAttachment{},
	}

	err := t.db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		hh, err := q.GetHousehold(ctx, householdID)
		if err != nil {
			return err
		}
		out.Household = ExportHousehold{
			Name: hh.Name, Timezone: hh.Timezone, Locale: hh.Locale,
			UnitSystem: hh.UnitSystem, WeekStart: hh.WeekStart,
			RollOverdueEvents: hh.RollOverdueEvents,
		}

		cats, err := q.ListTaskCategories(ctx, householdID)
		if err != nil {
			return err
		}
		for _, c := range cats {
			out.TaskCategories = append(out.TaskCategories, ExportTaskCategory{
				Ref: c.ID.String(), Name: c.Name, Icon: c.Icon, Color: c.Color,
				SeededSlug: c.SeededSlug, SortOrder: c.SortOrder,
			})
		}

		types, err := q.ListAssetTypes(ctx, householdID)
		if err != nil {
			return err
		}
		for _, at := range types {
			fields, err := decodeFields(at.Fields)
			if err != nil {
				return fmt.Errorf("asset type %s: %w", at.ID, err)
			}
			out.AssetTypes = append(out.AssetTypes, ExportAssetType{
				Ref: at.ID.String(), Name: at.Name, Fields: fields,
				CatalogSlug: at.CatalogSlug, CatalogRevision: at.CatalogRevision,
			})
		}

		assets, err := q.ListAssets(ctx, dbgen.ListAssetsParams{
			HouseholdID: householdID, IncludeArchived: true,
		})
		if err != nil {
			return err
		}
		for _, a := range assets {
			attrs := map[string]any{}
			if len(a.Attributes) > 0 {
				if err := json.Unmarshal(a.Attributes, &attrs); err != nil {
					return fmt.Errorf("decode attributes for asset %s: %w", a.ID, err)
				}
			}
			out.Assets = append(out.Assets, ExportAsset{
				Ref: a.ID.String(), Name: a.Name, Notes: a.Notes,
				AssetTypeRef: a.AssetTypeID.String(), ParentRef: refOf(a.ParentID),
				Attributes: attrs, Archived: a.ArchivedAt.Valid,
			})
		}

		meters, err := q.ListMeters(ctx, householdID)
		if err != nil {
			return err
		}
		for _, m := range meters {
			readings, err := q.ListAllMeterReadings(ctx, dbgen.ListAllMeterReadingsParams{
				HouseholdID: householdID, MeterID: m.ID,
			})
			if err != nil {
				return err
			}
			exported := ExportMeter{
				Ref: m.ID.String(), AssetRef: m.AssetID.String(), Name: m.Name,
				Unit: m.Unit, Cumulative: m.Cumulative,
				Readings: []ExportMeterReading{},
			}
			for _, r := range readings {
				reading := ExportMeterReading{
					Ref: r.ID.String(), Value: NumericFloat(r.Value), ObservedAt: r.ObservedAt.Time,
					Source: string(r.Source), Note: r.Note, SupersedesRef: refOf(r.SupersedesID),
				}
				if r.ResetFrom.Valid {
					from := NumericFloat(r.ResetFrom)
					reading.ResetFrom = &from
				}
				exported.Readings = append(exported.Readings, reading)
			}
			out.Meters = append(out.Meters, exported)
		}

		tasks, err := q.ListTasks(ctx, dbgen.ListTasksParams{
			HouseholdID: householdID, IncludeArchived: true,
		})
		if err != nil {
			return err
		}
		for _, task := range tasks {
			exported := ExportTask{
				Ref: task.ID.String(), Title: task.Title, Notes: task.Notes,
				TaskCategoryRef: refOf(task.TaskCategoryID), AssetRef: refOf(task.AssetID),
				SnoozeDefaultDays: task.SnoozeDefaultDays,
				Archived:          task.ArchivedAt.Valid,
				Completions:       []ExportCompletion{},
			}

			rev, err := q.GetCurrentSchedule(ctx, dbgen.GetCurrentScheduleParams{
				HouseholdID: householdID, ID: task.ID,
			})
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if err == nil {
				exported.Schedule = exportSchedule(rev)

				conds, err := q.ListMeterConditions(ctx, dbgen.ListMeterConditionsParams{
					HouseholdID: householdID, ScheduleRevisionID: rev.ID,
				})
				if err != nil {
					return err
				}
				for _, c := range conds {
					exported.Schedule.MeterConditions = append(
						exported.Schedule.MeterConditions,
						ExportMeterCondition{MeterRef: c.MeterID.String(), Threshold: NumericFloat(c.Threshold)})
				}
			}

			out.Tasks = append(out.Tasks, exported)
		}

		files, err := q.ListHouseholdAttachments(ctx, householdID)
		if err != nil {
			return err
		}
		for _, f := range files {
			out.Attachments = append(out.Attachments, ExportAttachment{
				AssetRef: refOf(f.AssetID), TaskRef: refOf(f.TaskID),
				Filename: f.Filename, ContentType: f.ContentType,
				ByteSize: f.ByteSize, Checksum: f.Checksum, StorageKey: f.StorageKey,
				LinkURL: f.LinkUrl, Title: f.Title, Note: f.Note,
			})
		}
		return nil
	})
	if err != nil {
		return Export{}, err
	}

	// Completion history is read per task, after the scoped pass, because it
	// walks a second table per row and would otherwise hold one transaction
	// open across the whole export.
	for i := range out.Tasks {
		taskID, err := uuid.Parse(out.Tasks[i].Ref)
		if err != nil {
			continue
		}
		history, err := t.completionsFor(ctx, householdID, taskID)
		if err != nil {
			return Export{}, err
		}
		if history != nil {
			out.Tasks[i].Completions = history
		}
	}

	return out, nil
}

func (t *Transfer) completionsFor(
	ctx context.Context, householdID, taskID uuid.UUID,
) ([]ExportCompletion, error) {
	out := []ExportCompletion{}
	err := t.db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		rows, err := dbgen.New(tx).ListCompletionsForTask(ctx, dbgen.ListCompletionsForTaskParams{
			HouseholdID: householdID, TaskID: taskID,
		})
		if err != nil {
			return err
		}
		for _, r := range rows {
			entry := ExportCompletion{PerformedAt: r.PerformedAt.Time, Note: r.Note}
			if r.MeterValue.Valid {
				v := NumericFloat(r.MeterValue)
				entry.MeterValue = &v
			}
			out = append(out, entry)
		}
		return nil
	})
	return out, err
}

func exportSchedule(rev dbgen.ScheduleRevision) ExportSchedule {
	out := ExportSchedule{
		Kind:        string(rev.Kind),
		Timezone:    rev.Timezone,
		AllDay:      rev.AllDay,
		RRule:       derefString(rev.Rrule),
		WindowDays:  int(rev.WindowDays),
		Shift:       string(rev.Shift),
		SeasonStart: derefString(rev.SeasonStart),
		SeasonEnd:   derefString(rev.SeasonEnd),
	}
	// One column carries both intervals, because a schedule is never both
	// completion-anchored and meter-driven. Which one it means follows from
	// the kind.
	if rev.Kind == dbgen.ScheduleKindMeter {
		out.MeterIntervalDays = int(derefInt32(rev.IntervalDays))
	} else {
		out.IntervalDays = int(derefInt32(rev.IntervalDays))
	}
	if rev.LocalTime.Valid {
		d := time.Duration(rev.LocalTime.Microseconds) * time.Microsecond
		out.LocalTime = fmt.Sprintf("%02d:%02d", int(d.Hours()), int(d.Minutes())%60)
	}
	if rev.DueOn.Valid {
		out.DueOn = rev.DueOn.Time.Format("2006-01-02")
	}
	return out
}

func refOf(id *uuid.UUID) *string {
	if id == nil {
		return nil
	}
	s := id.String()
	return &s
}

func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func derefInt32(v *int32) int32 {
	if v == nil {
		return 0
	}
	return *v
}
