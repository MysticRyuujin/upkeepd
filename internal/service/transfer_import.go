package service

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// ImportResult summarises what was read in.
type ImportResult struct {
	HouseholdID    uuid.UUID `json:"household_id"`
	TaskCategories int       `json:"task_categories"`
	AssetTypes     int       `json:"asset_types"`
	Assets         int       `json:"assets"`
	Meters         int       `json:"meters"`
	Readings       int       `json:"meter_readings"`
	Tasks          int       `json:"tasks"`
	Completions    int       `json:"completions"`
	// Links restored, and stored files that could not be: their bytes travel
	// beside the document rather than in it.
	Links        int `json:"links"`
	SkippedFiles int `json:"skipped_files"`
	// Incomplete counts assets that landed missing a required value. Import
	// does not enforce required fields, because rejecting the record would
	// lose it; the asset arrives and the list flags it as needing details.
	Incomplete int `json:"incomplete_assets"`
	// Warnings names what was skipped and why, rather than failing the whole
	// import over one unreadable task.
	Warnings []string `json:"warnings"`
}

// Import creates a new household from an export.
//
// Always a new household, never a merge into an existing one. Merging needs a
// rule for every collision, and getting one wrong silently corrupts data that
// somebody trusted enough to back up.
func (t *Transfer) Import(ctx context.Context, owner uuid.UUID, doc Export) (ImportResult, error) {
	if doc.Version != ExportVersion {
		return ImportResult{}, badInput(fmt.Sprintf(
			"this file is version %d and this instance reads version %d", doc.Version, ExportVersion))
	}
	name, err := requiredText(doc.Household.Name, "household name", 100)
	if err != nil {
		return ImportResult{}, err
	}
	if _, err := time.LoadLocation(doc.Household.Timezone); err != nil {
		return ImportResult{}, badInput(fmt.Sprintf("unknown timezone %q", doc.Household.Timezone))
	}

	unitSystem := doc.Household.UnitSystem
	if unitSystem != "metric" && unitSystem != "imperial" {
		unitSystem = "metric"
	}

	if len(doc.AssetTypes) == 0 {
		return ImportResult{}, badInput("this file defines no asset types, so its assets have nowhere to go")
	}

	result := ImportResult{HouseholdID: uuid.New(), Warnings: []string{}}

	// Refs in the file are remapped to fresh ids, so a file can be loaded into
	// the instance it came from without colliding with the original.
	var (
		categoryIDs = map[string]uuid.UUID{}
		typeIDs     = map[string]uuid.UUID{}
		typeFields  = map[uuid.UUID][]AssetTypeField{}
		assetIDs    = map[string]uuid.UUID{}
		taskIDs     = map[string]uuid.UUID{}
		meterIDs    = map[string]uuid.UUID{}
	)

	err = t.db.InHousehold(ctx, result.HouseholdID, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		if _, err := q.CreateHousehold(ctx, dbgen.CreateHouseholdParams{
			ID:         result.HouseholdID,
			Name:       name,
			Timezone:   doc.Household.Timezone,
			Locale:     doc.Household.Locale,
			UnitSystem: unitSystem,
			WeekStart:  doc.Household.WeekStart,

			RollOverdueEvents: doc.Household.RollOverdueEvents,
		}); err != nil {
			return fmt.Errorf("create household: %w", err)
		}
		if _, err := q.AddMember(ctx, dbgen.AddMemberParams{
			HouseholdID: result.HouseholdID, UserID: owner, Role: dbgen.MemberRoleOwner,
		}); err != nil {
			return fmt.Errorf("add owner: %w", err)
		}

		for _, c := range doc.TaskCategories {
			var row dbgen.TaskCategory
			if err := attempt(ctx, tx, func(q *dbgen.Queries) error {
				var err error
				row, err = q.CreateTaskCategory(ctx, dbgen.CreateTaskCategoryParams{
					HouseholdID: result.HouseholdID,
					Name:        c.Name,
					Icon:        c.Icon,
					Color:       c.Color,
					SeededSlug:  c.SeededSlug,
					SortOrder:   c.SortOrder,
				})
				return err
			}); err != nil {
				result.Warnings = append(result.Warnings,
					fmt.Sprintf("task category %q skipped: %v", c.Name, err))
				continue
			}
			categoryIDs[c.Ref] = row.ID
			result.TaskCategories++
		}

		for _, at := range doc.AssetTypes {
			fields, err := validateFields(at.Fields)
			if err != nil {
				result.Warnings = append(result.Warnings,
					fmt.Sprintf("asset type %q skipped: %v", at.Name, err))
				continue
			}
			var row dbgen.AssetType
			if err := attempt(ctx, tx, func(q *dbgen.Queries) error {
				var err error
				row, err = q.CreateAssetType(ctx, dbgen.CreateAssetTypeParams{
					HouseholdID:     result.HouseholdID,
					Name:            at.Name,
					Fields:          fields,
					CatalogSlug:     at.CatalogSlug,
					CatalogRevision: at.CatalogRevision,
				})
				return err
			}); err != nil {
				result.Warnings = append(result.Warnings,
					fmt.Sprintf("asset type %q skipped: %v", at.Name, err))
				continue
			}
			// The normalized list, not the file's: validateFields trims and
			// lowercases every key before storing it, so validating an asset
			// against the raw list would miss a value the row does define.
			normalized, err := decodeFields(fields)
			if err != nil {
				result.Warnings = append(result.Warnings,
					fmt.Sprintf("asset type %q skipped: %v", at.Name, err))
				continue
			}
			typeIDs[at.Ref] = row.ID
			typeFields[row.ID] = normalized
			result.AssetTypes++
		}
		if len(typeIDs) == 0 {
			return badInput("none of the file's asset types could be read")
		}

		// Assets are inserted parentless, then re-parented, because a child
		// can appear before its parent in the file and the foreign key does
		// not care what order a human wrote them in.
		for _, a := range doc.Assets {
			typeID, ok := typeIDs[a.AssetTypeRef]
			if !ok {
				result.Warnings = append(result.Warnings,
					fmt.Sprintf("asset %q skipped: its asset type is not in the file", a.Name))
				continue
			}
			attrs := a.Attributes
			if attrs == nil {
				attrs = map[string]any{}
			}
			// Import mode: values are checked against the type, but a missing
			// required value is reported rather than refused, and a key the
			// type no longer defines arrives as a former value.
			fields := typeFields[typeID]
			if err := validateAttributes(fields, attrs, nil, WriteImport); err != nil {
				result.Warnings = append(result.Warnings,
					fmt.Sprintf("asset %q skipped: %v", a.Name, err))
				continue
			}
			if len(MissingDetails(fields, attrs)) > 0 && !a.Archived {
				result.Incomplete++
			}
			encoded, err := json.Marshal(attrs)
			if err != nil {
				result.Warnings = append(result.Warnings,
					fmt.Sprintf("asset %q skipped: bad attributes", a.Name))
				continue
			}

			var row dbgen.Asset
			if err := attempt(ctx, tx, func(q *dbgen.Queries) error {
				var err error
				row, err = q.CreateAsset(ctx, dbgen.CreateAssetParams{
					HouseholdID: result.HouseholdID,
					AssetTypeID: typeID,
					Name:        a.Name,
					Notes:       a.Notes,
					Attributes:  encoded,
				})
				return err
			}); err != nil {
				result.Warnings = append(result.Warnings,
					fmt.Sprintf("asset %q skipped: %v", a.Name, err))
				continue
			}
			assetIDs[a.Ref] = row.ID
			result.Assets++
		}

		for _, a := range doc.Assets {
			id, ok := assetIDs[a.Ref]
			if !ok || a.ParentRef == nil {
				continue
			}
			parent := lookupRef(assetIDs, a.ParentRef)
			if parent == nil {
				result.Warnings = append(result.Warnings,
					fmt.Sprintf("asset %q: parent not found in the file, left at the top level", a.Name))
				continue
			}
			current, err := q.GetAsset(ctx, dbgen.GetAssetParams{HouseholdID: result.HouseholdID, ID: id})
			if err != nil {
				continue
			}
			if err := attempt(ctx, tx, func(q *dbgen.Queries) error {
				_, err := q.UpdateAsset(ctx, dbgen.UpdateAssetParams{
					HouseholdID: result.HouseholdID,
					ID:          id,
					AssetTypeID: current.AssetTypeID,
					ParentID:    parent,
					Name:        current.Name,
					Notes:       current.Notes,
					Attributes:  current.Attributes,
					ArchivedAt:  current.ArchivedAt,
				})
				return err
			}); err != nil {
				result.Warnings = append(result.Warnings,
					fmt.Sprintf("asset %q: could not set its parent: %v", a.Name, err))
			}
		}

		// Archived assets come back archived. Reviving something the source
		// household deliberately hid would put it back on every picker.
		for _, a := range doc.Assets {
			id, ok := assetIDs[a.Ref]
			if !ok || !a.Archived {
				continue
			}
			current, err := q.GetAsset(ctx, dbgen.GetAssetParams{HouseholdID: result.HouseholdID, ID: id})
			if err != nil {
				continue
			}
			if err := attempt(ctx, tx, func(q *dbgen.Queries) error {
				_, err := q.UpdateAsset(ctx, dbgen.UpdateAssetParams{
					HouseholdID: result.HouseholdID,
					ID:          id,
					AssetTypeID: current.AssetTypeID,
					ParentID:    current.ParentID,
					Name:        current.Name,
					Notes:       current.Notes,
					Attributes:  current.Attributes,
					ArchivedAt:  pgtype.Timestamptz{Time: t.clock.Now(), Valid: true},
				})
				return err
			}); err != nil {
				result.Warnings = append(result.Warnings,
					fmt.Sprintf("asset %q: could not restore its archived state: %v", a.Name, err))
			}
		}

		for _, m := range doc.Meters {
			assetID, ok := assetIDs[m.AssetRef]
			if !ok {
				result.Warnings = append(result.Warnings,
					fmt.Sprintf("meter %q skipped: its asset is not in the file", m.Name))
				continue
			}
			var row dbgen.Meter
			if err := attempt(ctx, tx, func(q *dbgen.Queries) error {
				var err error
				row, err = q.CreateMeter(ctx, dbgen.CreateMeterParams{
					HouseholdID: result.HouseholdID,
					AssetID:     assetID,
					Name:        m.Name,
					Unit:        m.Unit,
					Cumulative:  m.Cumulative,
				})
				return err
			}); err != nil {
				result.Warnings = append(result.Warnings,
					fmt.Sprintf("meter %q skipped: %v", m.Name, err))
				continue
			}
			meterIDs[m.Ref] = row.ID
			result.Meters++

			readingIDs := map[string]uuid.UUID{}
			inserted := make([]*uuid.UUID, len(m.Readings))
			for i, reading := range m.Readings {
				var value, resetFrom pgtype.Numeric
				if err := value.Scan(formatNumeric(reading.Value)); err != nil {
					result.Warnings = append(result.Warnings,
						fmt.Sprintf("meter %q: reading %d skipped: %v", m.Name, i+1, err))
					continue
				}
				if reading.ResetFrom != nil {
					if err := resetFrom.Scan(formatNumeric(*reading.ResetFrom)); err != nil {
						result.Warnings = append(result.Warnings,
							fmt.Sprintf("meter %q: reading %d skipped: %v", m.Name, i+1, err))
						continue
					}
				}
				// Readings carry the same source enum completions do. An
				// unrecognised value from another instance becomes "import",
				// which is what it is.
				source := dbgen.CompletionSourceImport
				switch dbgen.CompletionSource(reading.Source) {
				case dbgen.CompletionSourceWeb, dbgen.CompletionSourceApi,
					dbgen.CompletionSourceLink, dbgen.CompletionSourceCaldav,
					dbgen.CompletionSourceGoogle:
					source = dbgen.CompletionSource(reading.Source)
				}
				var added dbgen.MeterReading
				if err := attempt(ctx, tx, func(q *dbgen.Queries) error {
					var err error
					added, err = q.AddMeterReading(ctx, dbgen.AddMeterReadingParams{
						HouseholdID: result.HouseholdID,
						MeterID:     row.ID,
						Value:       value,
						ObservedAt:  pgtype.Timestamptz{Time: reading.ObservedAt, Valid: true},
						Source:      source,
						Note:        reading.Note,
						ResetFrom:   resetFrom,
					})
					return err
				}); err != nil {
					result.Warnings = append(result.Warnings,
						fmt.Sprintf("meter %q: reading %d skipped: %v", m.Name, i+1, err))
					continue
				}
				result.Readings++
				inserted[i] = &added.ID
				if reading.Ref != "" {
					readingIDs[reading.Ref] = added.ID
				}
			}

			// Corrections are linked once every reading exists. The file
			// orders readings by observation time, so a correction can come
			// before the reading it replaces.
			for i, reading := range m.Readings {
				if inserted[i] == nil || reading.SupersedesRef == nil {
					continue
				}
				replaced, ok := readingIDs[*reading.SupersedesRef]
				if !ok || replaced == *inserted[i] {
					result.Warnings = append(result.Warnings, fmt.Sprintf(
						"meter %q: reading %d corrects a reading that is not in the file, so both readings count",
						m.Name, i+1))
					continue
				}
				if err := q.SetReadingSupersedes(ctx, dbgen.SetReadingSupersedesParams{
					HouseholdID: result.HouseholdID, ID: *inserted[i], SupersedesID: &replaced,
				}); err != nil {
					return fmt.Errorf("link meter reading correction: %w", err)
				}
			}
		}
		return nil
	})
	if err != nil {
		return ImportResult{}, err
	}

	// Tasks go through the ordinary create path rather than raw inserts, so an
	// imported schedule is validated and its occurrences projected exactly as
	// a hand-entered one would be.
	for _, task := range doc.Tasks {
		schedule, err := importSchedule(task.Schedule, doc.Household.Timezone, meterIDs)
		if err != nil {
			result.Warnings = append(result.Warnings,
				fmt.Sprintf("task %q skipped: %v", task.Title, err))
			continue
		}

		created, err := t.tasks.Create(ctx, NewTaskInput{
			HouseholdID:    result.HouseholdID,
			TaskCategoryID: lookupRef(categoryIDs, task.TaskCategoryRef),
			AssetID:        lookupRef(assetIDs, task.AssetRef),
			Title:          task.Title,
			Notes:          derefString(task.Notes),
			Schedule:       schedule,
		})
		if err != nil {
			result.Warnings = append(result.Warnings,
				fmt.Sprintf("task %q skipped: %v", task.Title, err))
			continue
		}
		result.Tasks++
		taskIDs[task.Ref] = created.ID

		// Without this a completion-anchored schedule has no anchor and comes
		// due immediately, which is exactly the history the export format
		// says it carries for this reason.
		if n, err := t.importCompletions(ctx, result.HouseholdID, created.ID, task.Completions); err != nil {
			result.Warnings = append(result.Warnings,
				fmt.Sprintf("task %q: history not restored: %v", task.Title, err))
		} else {
			result.Completions += n
			// Create projected against no history, so it put the first
			// occurrence at the import time. Now that the history is here, a
			// completion-anchored schedule counts forward from when the work
			// was last done instead.
			if n > 0 {
				if err := t.tasks.Reproject(ctx, result.HouseholdID, created.ID); err != nil {
					result.Warnings = append(result.Warnings,
						fmt.Sprintf("task %q: not rescheduled from its history: %v", task.Title, err))
				}
			}
		}

		if task.SnoozeDefaultDays != nil || task.Archived {
			if err := t.restoreTaskState(
				ctx, result.HouseholdID, created.ID, task.SnoozeDefaultDays, task.Archived,
			); err != nil {
				result.Warnings = append(result.Warnings,
					fmt.Sprintf("task %q: snooze default or archived state not restored: %v", task.Title, err))
			}
		}
	}

	result.Links, result.SkippedFiles = t.importLinks(
		ctx, result.HouseholdID, owner, doc.Attachments, assetIDs, taskIDs, &result.Warnings)

	return result, nil
}

// importLinks restores the attachments that are only a URL.
//
// A stored file cannot come back from the JSON: its bytes travel beside the
// document, not in it, and the row is refused without them by the check that
// makes an attachment exactly a file or exactly a link. A link has no bytes at
// all, so dropping it lost the whole record rather than only its contents,
// which is what the export writing them and the import ignoring them did.
func (t *Transfer) importLinks(
	ctx context.Context,
	householdID, owner uuid.UUID,
	files []ExportAttachment,
	assetIDs, taskIDs map[string]uuid.UUID,
	warnings *[]string,
) (links int, skippedFiles int) {
	for _, f := range files {
		if f.LinkURL == nil {
			skippedFiles++
			continue
		}
		assetID := lookupRef(assetIDs, f.AssetRef)
		taskID := lookupRef(taskIDs, f.TaskRef)
		if assetID == nil && taskID == nil {
			*warnings = append(*warnings,
				fmt.Sprintf("link %q skipped: it names no asset or task that was imported", *f.LinkURL))
			continue
		}
		if _, err := t.files.AddLink(ctx, householdID, LinkInput{
			AssetID: assetID,
			TaskID:  taskID,
			URL:     *f.LinkURL,
			Title:   derefString(f.Title),
			Note:    derefString(f.Note),
			// The row references a real user, so the importer owns what they
			// brought in rather than whoever uploaded it on the far instance.
			UploadedBy: owner,
		}); err != nil {
			*warnings = append(*warnings, fmt.Sprintf("link %q skipped: %v", *f.LinkURL, err))
			continue
		}
		links++
	}
	if skippedFiles > 0 {
		*warnings = append(*warnings, fmt.Sprintf(
			"%d stored file(s) were not imported: their bytes travel beside the "+
				"document rather than in it", skippedFiles))
	}
	return links, skippedFiles
}

// importCompletions replays a task's history.
//
// Each entry gets its own already-closed occurrence, dated when the work was
// performed. The source instance's occurrence ids mean nothing here, and
// completions carries UNIQUE (occurrence_id), so hanging the whole history off
// one occurrence would record the first entry and reject every later one. A
// resolved row never reaches an agenda and never blocks the live-slot index,
// so what this restores is history and nothing else.
func (t *Transfer) importCompletions(
	ctx context.Context, householdID, taskID uuid.UUID, history []ExportCompletion,
) (int, error) {
	if len(history) == 0 {
		return 0, nil
	}

	var recorded int
	err := t.db.InHousehold(ctx, householdID, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		task, err := q.GetTask(ctx, dbgen.GetTaskParams{HouseholdID: householdID, ID: taskID})
		if err != nil {
			return err
		}
		if task.CurrentRevisionID == nil {
			return nil
		}
		rev, err := q.GetScheduleRevision(ctx, dbgen.GetScheduleRevisionParams{
			HouseholdID: householdID, ID: *task.CurrentRevisionID,
		})
		if err != nil {
			return err
		}
		for _, entry := range history {
			var meterValue pgtype.Numeric
			if entry.MeterValue != nil {
				if err := meterValue.Scan(formatNumeric(*entry.MeterValue)); err != nil {
					continue
				}
			}

			occ, err := q.ImportOccurrence(ctx, dbgen.ImportOccurrenceParams{
				HouseholdID:        householdID,
				TaskID:             taskID,
				ScheduleRevisionID: rev.ID,
				DueAt:              pgtype.Timestamptz{Time: entry.PerformedAt, Valid: true},
				DueLocal:           localStamp(entry.PerformedAt, rev.Timezone),
				DueTimezone:        rev.Timezone,
				AllDay:             rev.AllDay,
			})
			if err != nil {
				return err
			}
			if _, err := q.ImportCompletion(ctx, dbgen.ImportCompletionParams{
				HouseholdID:  householdID,
				OccurrenceID: occ.ID,
				TaskID:       taskID,
				PerformedAt:  pgtype.Timestamptz{Time: entry.PerformedAt, Valid: true},
				Note:         entry.Note,
				MeterValue:   meterValue,
			}); err != nil {
				return err
			}
			recorded++
		}
		if recorded == 0 {
			return nil
		}
		return q.ClearMeterBaselines(ctx, dbgen.ClearMeterBaselinesParams{
			HouseholdID: householdID, TaskID: taskID,
		})
	})
	return recorded, err
}

// restoreTaskState puts back what Create cannot express: the snooze default,
// and whether the task was archived. Reviving something the source household
// deliberately hid would put it back on the agenda.
func (t *Transfer) restoreTaskState(
	ctx context.Context, householdID, taskID uuid.UUID, days *int32, archived bool,
) error {
	return t.db.InHousehold(ctx, householdID, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		current, err := q.GetTask(ctx, dbgen.GetTaskParams{HouseholdID: householdID, ID: taskID})
		if err != nil {
			return err
		}
		archivedAt := current.ArchivedAt
		if archived && !archivedAt.Valid {
			archivedAt = pgtype.Timestamptz{Time: t.clock.Now(), Valid: true}
		}

		updated, err := q.UpdateTask(ctx, dbgen.UpdateTaskParams{
			HouseholdID:       householdID,
			ID:                taskID,
			TaskCategoryID:    current.TaskCategoryID,
			AssetID:           current.AssetID,
			AssignedTo:        current.AssignedTo,
			Title:             current.Title,
			Notes:             current.Notes,
			ArchivedAt:        archivedAt,
			SnoozeDefaultDays: days,
		})
		if err != nil {
			return err
		}
		// Create projected the task as a live one. An archived task must not
		// keep those occurrences on the agenda and in every calendar.
		return t.tasks.ApplyArchive(ctx, q, householdID, updated, current.ArchivedAt.Valid)
	})
}

func importSchedule(
	in ExportSchedule, householdTZ string, meterIDs map[string]uuid.UUID,
) (ScheduleInput, error) {
	timezone := in.Timezone
	if timezone == "" {
		timezone = householdTZ
	}

	out := ScheduleInput{
		Kind:              domain.ScheduleKind(in.Kind),
		Timezone:          timezone,
		AllDay:            in.AllDay,
		RRule:             in.RRule,
		IntervalDays:      in.IntervalDays,
		WindowDays:        in.WindowDays,
		Shift:             domain.DayShift(in.Shift),
		SeasonStart:       in.SeasonStart,
		SeasonEnd:         in.SeasonEnd,
		MeterIntervalDays: in.MeterIntervalDays,
	}

	if in.LocalTime != "" {
		parsed, err := time.Parse("15:04", in.LocalTime)
		if err != nil {
			return ScheduleInput{}, fmt.Errorf("local_time %q is not HH:MM", in.LocalTime)
		}
		out.LocalTime = time.Duration(parsed.Hour())*time.Hour + time.Duration(parsed.Minute())*time.Minute
	}
	if in.DueOn != "" {
		parsed, err := time.Parse("2006-01-02", in.DueOn)
		if err != nil {
			return ScheduleInput{}, fmt.Errorf("due_on %q is not a date", in.DueOn)
		}
		out.DueOn = parsed
	}

	for _, c := range in.MeterConditions {
		id, ok := meterIDs[c.MeterRef]
		if !ok {
			return ScheduleInput{}, fmt.Errorf("meter %s is not in the file", c.MeterRef)
		}
		out.MeterConditions = append(out.MeterConditions, MeterConditionInput{
			MeterID: id, Threshold: c.Threshold,
		})
	}
	return out, nil
}

func lookupRef(table map[string]uuid.UUID, ref *string) *uuid.UUID {
	if ref == nil {
		return nil
	}
	id, ok := table[*ref]
	if !ok {
		return nil
	}
	return &id
}
