package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/service"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// scoped runs fn inside the household the URL names, after checking the
// caller's role. Handlers never open a transaction themselves, so a query can
// never run outside a tenant scope by omission.
func (s *Server) scoped(
	w http.ResponseWriter, r *http.Request, need dbgen.MemberRole,
	fn func(q *dbgen.Queries, householdID uuid.UUID, sess service.Session) (any, int, error),
) {
	householdID, sess, err := s.householdFromPath(r, need)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	var body any
	status := http.StatusOK

	err = s.db.InHousehold(r.Context(), []string{householdID.String()}, func(tx pgx.Tx) error {
		var err error
		body, status, err = fn(dbgen.New(tx), householdID, sess)
		return err
	})
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	if status == http.StatusNoContent {
		w.WriteHeader(status)
		return
	}
	writeJSON(w, status, body)
}

func (s *Server) handleCreateHousehold(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	if err := s.mayCreateHousehold(r); err != nil {
		writeError(w, r, s.log, err)
		return
	}

	var body struct {
		Name       string `json:"name"`
		Timezone   string `json:"timezone"`
		Locale     string `json:"locale"`
		UnitSystem string `json:"unit_system"`
		WeekStart  int16  `json:"week_start"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	if body.Timezone == "" {
		body.Timezone = "UTC"
	}

	hh, err := s.households.Create(r.Context(), service.NewHouseholdInput{
		Name:       body.Name,
		Timezone:   body.Timezone,
		Locale:     body.Locale,
		UnitSystem: body.UnitSystem,
		WeekStart:  body.WeekStart,
		OwnerID:    sess.User.ID,
	})
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusCreated, hh)
}

func (s *Server) handleGetHousehold(w http.ResponseWriter, r *http.Request) {
	s.scoped(w, r, dbgen.MemberRoleMember, func(q *dbgen.Queries, id uuid.UUID, _ service.Session) (any, int, error) {
		hh, err := q.GetHousehold(r.Context(), id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, 0, service.ErrNotFound
		}
		return hh, http.StatusOK, err
	})
}

func (s *Server) handleListMembers(w http.ResponseWriter, r *http.Request) {
	s.scoped(w, r, dbgen.MemberRoleMember, func(q *dbgen.Queries, id uuid.UUID, _ service.Session) (any, int, error) {
		rows, err := q.ListMembers(r.Context(), id)
		if err != nil {
			return nil, 0, err
		}
		out := make([]map[string]any, 0, len(rows))
		for _, row := range rows {
			out = append(out, map[string]any{
				"user":      userView(row.User),
				"role":      row.HouseholdMember.Role,
				"joined_at": row.HouseholdMember.JoinedAt.Time,
			})
		}
		return out, http.StatusOK, nil
	})
}

func (s *Server) handleRemoveMember(w http.ResponseWriter, r *http.Request) {
	householdID, _, actor, err := s.householdAsMemberWithRole(r, dbgen.MemberRoleAdmin)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	userID, err := uuid.Parse(chiURLParam(r, "userID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}
	if err := s.households.RemoveMember(r.Context(), householdID, userID, actor, s.cleanupAccount); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleListTaskCategories(w http.ResponseWriter, r *http.Request) {
	s.scoped(w, r, dbgen.MemberRoleMember, func(q *dbgen.Queries, id uuid.UUID, _ service.Session) (any, int, error) {
		rows, err := q.ListTaskCategories(r.Context(), id)
		return rows, http.StatusOK, err
	})
}

// Task categories are a shared definition: renaming one changes every
// member's agenda, so writing them is an admin action.
func (s *Server) handleCreateTaskCategory(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name      string  `json:"name"`
		Icon      *string `json:"icon"`
		Color     *string `json:"color"`
		SortOrder int32   `json:"sort_order"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	name, err := requiredText(body.Name, "name", 100)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	body.Name = name
	if err := validateCategoryDetails(body.Icon, body.Color); err != nil {
		writeError(w, r, s.log, err)
		return
	}

	s.scoped(w, r, dbgen.MemberRoleAdmin, func(q *dbgen.Queries, id uuid.UUID, _ service.Session) (any, int, error) {
		row, err := q.CreateTaskCategory(r.Context(), dbgen.CreateTaskCategoryParams{
			HouseholdID: id,
			Name:        body.Name,
			Icon:        body.Icon,
			Color:       body.Color,
			SortOrder:   body.SortOrder,
		})
		return row, http.StatusCreated, taskCategoryWriteError(err)
	})
}

func (s *Server) handleUpdateTaskCategory(w http.ResponseWriter, r *http.Request) {
	categoryID, err := uuid.Parse(chiURLParam(r, "taskCategoryID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}
	var body struct {
		Name      string  `json:"name"`
		Icon      *string `json:"icon"`
		Color     *string `json:"color"`
		SortOrder int32   `json:"sort_order"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	name, err := requiredText(body.Name, "name", 100)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	body.Name = name
	if err := validateCategoryDetails(body.Icon, body.Color); err != nil {
		writeError(w, r, s.log, err)
		return
	}

	s.scoped(w, r, dbgen.MemberRoleAdmin, func(q *dbgen.Queries, id uuid.UUID, _ service.Session) (any, int, error) {
		row, err := q.UpdateTaskCategory(r.Context(), dbgen.UpdateTaskCategoryParams{
			HouseholdID: id,
			ID:          categoryID,
			Name:        body.Name,
			Icon:        body.Icon,
			Color:       body.Color,
			SortOrder:   body.SortOrder,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, 0, service.ErrNotFound
		}
		return row, http.StatusOK, taskCategoryWriteError(err)
	})
}

func validateCategoryDetails(icon, color *string) error {
	if icon != nil && len([]rune(*icon)) > 50 {
		return badRequest("icon must not exceed 50 characters")
	}
	if color == nil {
		return nil
	}
	if len(*color) != 7 || (*color)[0] != '#' {
		return badRequest("color must use #RRGGBB format")
	}
	if _, err := strconv.ParseUint((*color)[1:], 16, 24); err != nil {
		return badRequest("color must use #RRGGBB format")
	}
	return nil
}

func taskCategoryWriteError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.ConstraintName == "task_categories_household_name_key" {
		return badRequest("task category name is already in use")
	}
	return err
}

// handleTaskCategoryUse reports what deleting one would change. Tasks become
// uncategorized, which is benign, but a category-scoped calendar feed is
// deleted with it and every subscriber loses the calendar.
func (s *Server) handleTaskCategoryUse(w http.ResponseWriter, r *http.Request) {
	categoryID, err := uuid.Parse(chiURLParam(r, "taskCategoryID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}
	s.scoped(w, r, dbgen.MemberRoleMember, func(q *dbgen.Queries, id uuid.UUID, _ service.Session) (any, int, error) {
		row, err := q.CountTaskCategoryUse(r.Context(), dbgen.CountTaskCategoryUseParams{
			HouseholdID: id, TaskCategoryID: &categoryID,
		})
		if err != nil {
			return nil, 0, err
		}
		return map[string]any{"tasks": row.Tasks, "feeds": row.Feeds}, http.StatusOK, nil
	})
}

func (s *Server) handleDeleteTaskCategory(w http.ResponseWriter, r *http.Request) {
	categoryID, err := uuid.Parse(chiURLParam(r, "taskCategoryID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}
	s.scoped(w, r, dbgen.MemberRoleAdmin, func(q *dbgen.Queries, id uuid.UUID, _ service.Session) (any, int, error) {
		n, err := q.DeleteTaskCategory(r.Context(), dbgen.DeleteTaskCategoryParams{
			HouseholdID: id,
			ID:          categoryID,
		})
		if err != nil {
			return nil, 0, err
		}
		if n == 0 {
			return nil, 0, service.ErrNotFound
		}
		return nil, http.StatusNoContent, nil
	})
}

func (s *Server) handleListAssets(w http.ResponseWriter, r *http.Request) {
	includeArchived := r.URL.Query().Get("archived") == "true"
	s.scoped(w, r, dbgen.MemberRoleMember, func(q *dbgen.Queries, id uuid.UUID, _ service.Session) (any, int, error) {
		rows, err := q.ListAssets(r.Context(), dbgen.ListAssetsParams{
			HouseholdID: id, IncludeArchived: includeArchived,
		})
		if err != nil {
			return nil, 0, err
		}
		types, err := q.ListAssetTypes(r.Context(), id)
		if err != nil {
			return nil, 0, err
		}
		return assetViewsWithDetails(rows, types), http.StatusOK, nil
	})
}

func (s *Server) handleListMeters(w http.ResponseWriter, r *http.Request) {
	s.scoped(w, r, dbgen.MemberRoleMember, func(q *dbgen.Queries, id uuid.UUID, _ service.Session) (any, int, error) {
		rows, err := q.ListMeters(r.Context(), id)
		return rows, http.StatusOK, err
	})
}

func (s *Server) handleCreateMeter(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AssetID    uuid.UUID `json:"asset_id"`
		Name       string    `json:"name"`
		Unit       string    `json:"unit"`
		Cumulative *bool     `json:"cumulative"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	name, err := requiredText(body.Name, "name", 100)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	unit, err := requiredText(body.Unit, "unit", 20)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	body.Name, body.Unit = name, unit
	cumulative := true
	if body.Cumulative != nil {
		cumulative = *body.Cumulative
	}

	s.scoped(w, r, dbgen.MemberRoleMember, func(q *dbgen.Queries, id uuid.UUID, _ service.Session) (any, int, error) {
		row, err := q.CreateMeter(r.Context(), dbgen.CreateMeterParams{
			HouseholdID: id,
			AssetID:     body.AssetID,
			Name:        body.Name,
			Unit:        body.Unit,
			Cumulative:  cumulative,
		})
		return row, http.StatusCreated, err
	})
}

func (s *Server) handleAddReading(w http.ResponseWriter, r *http.Request) {
	meterID, err := uuid.Parse(chiURLParam(r, "meterID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}

	var body struct {
		Value      float64    `json:"value"`
		ObservedAt *time.Time `json:"observed_at"`
		Note       *string    `json:"note"`
		// ConfirmReset accepts a cumulative reading lower than the last one.
		// Without it that is refused: a mistyped odometer is far more likely
		// than a replaced one, and recording the drop silently rewrites the
		// baseline every meter-driven forecast depends on.
		ConfirmReset bool `json:"confirm_reset"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}

	// A reading written down last week and typed in today is still last
	// week's reading, so the observation time is what the engine uses.
	observed := s.clock.Now()
	if body.ObservedAt != nil {
		observed = *body.ObservedAt
	}

	s.scoped(w, r, dbgen.MemberRoleMember, func(q *dbgen.Queries, id uuid.UUID, _ service.Session) (any, int, error) {
		meter, err := q.GetMeter(r.Context(), dbgen.GetMeterParams{HouseholdID: id, ID: meterID})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, 0, service.ErrNotFound
		}
		if err != nil {
			return nil, 0, err
		}

		var resetFrom pgtype.Numeric
		if previous, err := q.LatestMeterReading(r.Context(), dbgen.LatestMeterReadingParams{
			HouseholdID: id, MeterID: meterID,
		}); err == nil {
			span := service.ReadingSpan{
				Previous:   service.NumericFloat(previous.Value),
				Next:       body.Value,
				Cumulative: meter.Cumulative,
			}
			// A cumulative counter that went backwards was replaced or rolled
			// over. Recording that stops the drop being read as negative usage
			// and skewing every forecast, but it is rare enough that it has to
			// be meant rather than assumed.
			if span.IsReset() {
				if !body.ConfirmReset {
					return nil, 0, fmt.Errorf("%w: the last %s reading was %s. Confirm to record this as a replaced or rolled-over meter.",
						service.ErrMeterWentBackwards, meter.Unit,
						strconv.FormatFloat(span.Previous, 'f', -1, 64))
				}
				resetFrom = previous.Value
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return nil, 0, err
		}

		var value pgtype.Numeric
		if err := value.Scan(strconv.FormatFloat(body.Value, 'f', -1, 64)); err != nil {
			return nil, 0, badRequest("value is not a number")
		}

		row, err := q.AddMeterReading(r.Context(), dbgen.AddMeterReadingParams{
			HouseholdID: id,
			MeterID:     meterID,
			Value:       value,
			ObservedAt:  pgtype.Timestamptz{Time: observed, Valid: true},
			Source:      dbgen.CompletionSourceWeb,
			Note:        body.Note,
			ResetFrom:   resetFrom,
		})
		return row, http.StatusCreated, err
	})
}

// scheduleRevisionJSON sends local_time as the "HH:MM" the write API takes.
// pgtype.Time has no JSON form of its own, so the raw column reached clients
// as {"Microseconds":…,"Valid":…}. The outer field shadows the embedded one.
type scheduleRevisionJSON struct {
	dbgen.ScheduleRevision
	LocalTime *string `json:"local_time"`
}

func scheduleRevisionView(rev dbgen.ScheduleRevision) scheduleRevisionJSON {
	view := scheduleRevisionJSON{ScheduleRevision: rev}
	if rev.LocalTime.Valid {
		minutes := rev.LocalTime.Microseconds / int64(time.Minute/time.Microsecond)
		hhmm := fmt.Sprintf("%02d:%02d", minutes/60, minutes%60)
		view.LocalTime = &hhmm
	}
	return view
}

func (s *Server) handleListTasks(w http.ResponseWriter, r *http.Request) {
	includeArchived := r.URL.Query().Get("archived") == "true"
	s.scoped(w, r, dbgen.MemberRoleMember, func(q *dbgen.Queries, id uuid.UUID, _ service.Session) (any, int, error) {
		rows, err := q.ListTasks(r.Context(), dbgen.ListTasksParams{
			HouseholdID: id, IncludeArchived: includeArchived,
		})
		return rows, http.StatusOK, err
	})
}

// scheduleBody is the wire shape of a schedule, shared by create and edit.
type scheduleBody struct {
	Kind         string `json:"kind"`
	Timezone     string `json:"timezone"`
	AllDay       bool   `json:"all_day"`
	LocalTime    string `json:"local_time"`
	RRule        string `json:"rrule"`
	DueOn        string `json:"due_on"`
	IntervalDays int    `json:"interval_days"`
	WindowDays   int    `json:"window_days"`
	Shift        string `json:"shift"`
	SeasonStart  string `json:"season_start"`
	SeasonEnd    string `json:"season_end"`

	MeterConditions []struct {
		MeterID   uuid.UUID `json:"meter_id"`
		Threshold float64   `json:"threshold"`
	} `json:"meter_conditions"`
	MeterIntervalDays int `json:"meter_interval_days"`
}

func (b scheduleBody) toInput(fallbackZone string) (service.ScheduleInput, error) {
	in := service.ScheduleInput{
		Kind:              domain.ScheduleKind(b.Kind),
		Timezone:          b.Timezone,
		AllDay:            b.AllDay,
		RRule:             b.RRule,
		IntervalDays:      b.IntervalDays,
		WindowDays:        b.WindowDays,
		Shift:             domain.DayShift(b.Shift),
		SeasonStart:       b.SeasonStart,
		SeasonEnd:         b.SeasonEnd,
		MeterIntervalDays: b.MeterIntervalDays,
	}
	if in.Timezone == "" {
		// Fall back to the household's zone rather than the server's: a
		// recurrence rule is wall-clock, and the server's zone is an accident
		// of where it is hosted.
		in.Timezone = fallbackZone
	}
	if in.Shift == "" {
		in.Shift = domain.ShiftNone
	}

	if !b.AllDay {
		t, err := time.Parse("15:04", b.LocalTime)
		if err != nil {
			return in, badRequest("local_time must look like 09:00")
		}
		in.LocalTime = time.Duration(t.Hour())*time.Hour + time.Duration(t.Minute())*time.Minute
	}
	if b.DueOn != "" {
		d, err := time.Parse("2006-01-02", b.DueOn)
		if err != nil {
			return in, badRequest("due_on must look like 2026-10-04")
		}
		in.DueOn = d
	}
	for _, c := range b.MeterConditions {
		in.MeterConditions = append(in.MeterConditions, service.MeterConditionInput{
			MeterID: c.MeterID, Threshold: c.Threshold,
		})
	}
	return in, nil
}

func (s *Server) handleCreateTask(w http.ResponseWriter, r *http.Request) {
	var body struct {
		TaskCategoryID *uuid.UUID   `json:"task_category_id"`
		AssetID        *uuid.UUID   `json:"asset_id"`
		AssignedTo     *uuid.UUID   `json:"assigned_to"`
		Title          string       `json:"title"`
		Notes          string       `json:"notes"`
		Schedule       scheduleBody `json:"schedule"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}

	householdID, _, err := s.householdFromPath(r, dbgen.MemberRoleMember)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	zone, err := s.householdZone(r, householdID)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	schedule, err := body.Schedule.toInput(zone)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	task, err := s.tasks.Create(r.Context(), service.NewTaskInput{
		HouseholdID:    householdID,
		TaskCategoryID: body.TaskCategoryID,
		AssetID:        body.AssetID,
		AssignedTo:     body.AssignedTo,
		Title:          body.Title,
		Notes:          body.Notes,
		Schedule:       schedule,
	})
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusCreated, task)
}

func (s *Server) householdZone(r *http.Request, householdID uuid.UUID) (string, error) {
	var zone string
	err := s.db.InHousehold(r.Context(), []string{householdID.String()}, func(tx pgx.Tx) error {
		hh, err := dbgen.New(tx).GetHousehold(r.Context(), householdID)
		if err != nil {
			return err
		}
		zone = hh.Timezone
		return nil
	})
	return zone, err
}

func (s *Server) handleGetTask(w http.ResponseWriter, r *http.Request) {
	taskID, err := uuid.Parse(chiURLParam(r, "taskID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}

	s.scoped(w, r, dbgen.MemberRoleMember, func(q *dbgen.Queries, id uuid.UUID, _ service.Session) (any, int, error) {
		task, err := q.GetTask(r.Context(), dbgen.GetTaskParams{HouseholdID: id, ID: taskID})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, 0, service.ErrNotFound
		}
		if err != nil {
			return nil, 0, err
		}

		occs, err := q.ListOccurrencesForTask(r.Context(), dbgen.ListOccurrencesForTaskParams{
			HouseholdID: id, TaskID: taskID, MaxRows: 50,
		})
		if err != nil {
			return nil, 0, err
		}

		out := map[string]any{"task": task, "occurrences": occs}
		// The occurrence list is long and ordered for scanning what is coming,
		// so the one fact people actually want from a chore's page, when it was
		// last done, was at the bottom of it.
		if last, err := q.LatestCompletion(r.Context(), dbgen.LatestCompletionParams{
			HouseholdID: id, TaskID: taskID,
		}); err == nil {
			out["last_completion"] = last
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return nil, 0, err
		}
		if task.CurrentRevisionID != nil {
			if rev, err := q.GetScheduleRevision(r.Context(), dbgen.GetScheduleRevisionParams{
				HouseholdID: id, ID: *task.CurrentRevisionID,
			}); err == nil {
				out["schedule"] = scheduleRevisionView(rev)

				// The thresholds live in their own table, so a client editing
				// a meter schedule without them would save the form's default
				// over whatever was actually configured.
				conditions, err := q.ListMeterConditions(r.Context(), dbgen.ListMeterConditionsParams{
					HouseholdID: id, ScheduleRevisionID: rev.ID,
				})
				if err != nil {
					return nil, 0, err
				}
				views := make([]map[string]any, 0, len(conditions))
				for _, c := range conditions {
					views = append(views, map[string]any{
						"meter_id":  c.MeterID,
						"threshold": service.NumericFloat(c.Threshold),
					})
				}
				out["meter_conditions"] = views
			}
		}
		return out, http.StatusOK, nil
	})
}

func (s *Server) handleUpdateTask(w http.ResponseWriter, r *http.Request) {
	taskID, err := uuid.Parse(chiURLParam(r, "taskID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}

	// Every nullable field is an optional, because a plain pointer cannot tell
	// JSON null from an omitted key: both unmarshal to nil, so "clear the
	// notes" and "leave them alone" would be the same request and the editor
	// could never empty a field.
	var body struct {
		TaskCategoryID optional[uuid.UUID] `json:"task_category_id"`
		AssetID        optional[uuid.UUID] `json:"asset_id"`
		AssignedTo     optional[uuid.UUID] `json:"assigned_to"`
		Title          optional[string]    `json:"title"`
		Notes          optional[string]    `json:"notes"`
		Archived       optional[bool]      `json:"archived"`
		// Absent keeps the value, null clears it back to the instance default,
		// and a number sets it.
		SnoozeDefaultDays optional[int32] `json:"snooze_default_days"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}

	s.scoped(w, r, dbgen.MemberRoleMember, func(q *dbgen.Queries, id uuid.UUID, _ service.Session) (any, int, error) {
		current, err := q.GetTask(r.Context(), dbgen.GetTaskParams{HouseholdID: id, ID: taskID})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, 0, service.ErrNotFound
		}
		if err != nil {
			return nil, 0, err
		}

		// PATCH semantics: an omitted field keeps its value rather than being
		// cleared, so a partial update cannot silently drop the notes.
		params := dbgen.UpdateTaskParams{
			HouseholdID:       id,
			ID:                taskID,
			TaskCategoryID:    current.TaskCategoryID,
			AssetID:           current.AssetID,
			AssignedTo:        current.AssignedTo,
			Title:             current.Title,
			Notes:             current.Notes,
			ArchivedAt:        current.ArchivedAt,
			SnoozeDefaultDays: current.SnoozeDefaultDays,
		}
		if body.TaskCategoryID.Set {
			params.TaskCategoryID = body.TaskCategoryID.Value
		}
		if body.AssetID.Set {
			params.AssetID = body.AssetID.Value
		}
		if body.AssignedTo.Set {
			params.AssignedTo = body.AssignedTo.Value
			if err := service.RequireAssignee(r.Context(), q, id, params.AssignedTo); err != nil {
				return nil, 0, err
			}
		} else if err := service.RequireAssignee(r.Context(), q, id, params.AssignedTo); errors.Is(err, service.ErrInvalidInput) {
			// The assignee read above left the household before this write.
			// Writing the value back would undo what their removal cleared.
			params.AssignedTo = nil
		} else if err != nil {
			return nil, 0, err
		}
		if body.Title.Set {
			// A task has to have a title, so null is a request the field
			// cannot honour rather than one to ignore quietly.
			if body.Title.Value == nil {
				return nil, 0, badRequest("title cannot be null")
			}
			title, err := requiredText(*body.Title.Value, "title", 300)
			if err != nil {
				return nil, 0, err
			}
			params.Title = title
		}
		if body.Notes.Set {
			params.Notes = body.Notes.Value
		}
		if body.Archived.Set {
			if body.Archived.Value == nil {
				return nil, 0, badRequest("archived cannot be null")
			}
			if *body.Archived.Value {
				params.ArchivedAt = pgtype.Timestamptz{Time: s.clock.Now(), Valid: true}
			} else {
				params.ArchivedAt = pgtype.Timestamptz{}
			}
		}
		if body.SnoozeDefaultDays.Set {
			days := body.SnoozeDefaultDays.Value
			if days != nil && (*days < 1 || *days > 365) {
				return nil, 0, badRequest("snooze_default_days must be between 1 and 365")
			}
			params.SnoozeDefaultDays = days
		}

		updated, err := q.UpdateTask(r.Context(), params)
		if err != nil {
			return nil, 0, err
		}
		if err := s.tasks.ApplyArchive(r.Context(), q, id, updated, current.ArchivedAt.Valid); err != nil {
			return nil, 0, err
		}
		return updated, http.StatusOK, nil
	})
}

func (s *Server) handleReschedule(w http.ResponseWriter, r *http.Request) {
	taskID, err := uuid.Parse(chiURLParam(r, "taskID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}

	var body scheduleBody
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}

	householdID, _, err := s.householdFromPath(r, dbgen.MemberRoleMember)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	zone, err := s.householdZone(r, householdID)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	schedule, err := body.toInput(zone)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	if err := s.tasks.Reschedule(r.Context(), householdID, taskID, schedule); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleDeleteTask(w http.ResponseWriter, r *http.Request) {
	taskID, err := uuid.Parse(chiURLParam(r, "taskID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}

	householdID, _, err := s.householdFromPath(r, dbgen.MemberRoleMember)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	if err := s.tasks.Delete(r.Context(), householdID, taskID, s.removeFiles); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleAgenda(w http.ResponseWriter, r *http.Request) {
	days := 30
	if raw := r.URL.Query().Get("days"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 400 {
			writeError(w, r, s.log, badRequest("days must be between 1 and 400"))
			return
		}
		days = n
	}

	s.scoped(w, r, dbgen.MemberRoleMember, func(q *dbgen.Queries, id uuid.UUID, _ service.Session) (any, int, error) {
		now := s.clock.Now()
		rows, err := q.ListAgenda(r.Context(), dbgen.ListAgendaParams{
			HouseholdID: id,
			Until:       pgtype.Timestamptz{Time: now.AddDate(0, 0, days), Valid: true},
			MaxRows:     500,
		})
		if err != nil {
			return nil, 0, err
		}

		out := make([]map[string]any, 0, len(rows))
		for _, row := range rows {
			occ := domain.Occurrence{
				State:       domain.OccurrenceState(row.TaskOccurrence.State),
				DueAt:       row.TaskOccurrence.DueAt.Time,
				WindowEndAt: row.TaskOccurrence.WindowEndAt.Time,
			}
			if row.TaskOccurrence.SnoozedUntil.Valid {
				occ.SnoozedUntil = row.TaskOccurrence.SnoozedUntil.Time
			}
			out = append(out, map[string]any{
				"occurrence": row.TaskOccurrence,
				"task":       row.Task,
				// Derived rather than stored, so it can never disagree with
				// the due date beside it.
				"overdue":    occ.Overdue(now),
				"actionable": occ.Actionable(now),
			})
		}
		return out, http.StatusOK, nil
	})
}

func (s *Server) occurrenceFromPath(r *http.Request) (uuid.UUID, uuid.UUID, service.Session, error) {
	householdID, sess, err := s.householdFromPath(r, dbgen.MemberRoleMember)
	if err != nil {
		return uuid.Nil, uuid.Nil, sess, err
	}
	occID, err := uuid.Parse(chiURLParam(r, "occurrenceID"))
	if err != nil {
		return uuid.Nil, uuid.Nil, sess, service.ErrNotFound
	}
	return householdID, occID, sess, nil
}

func (s *Server) handleComplete(w http.ResponseWriter, r *http.Request) {
	householdID, occID, sess, err := s.occurrenceFromPath(r)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	var body struct {
		PerformedAt *time.Time `json:"performed_at"`
		Note        string     `json:"note"`
		MeterValue  *float64   `json:"meter_value"`
	}
	if err := decodeOptionalJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}

	var performed time.Time
	if body.PerformedAt != nil {
		performed = *body.PerformedAt
		if performed.After(s.clock.Now().Add(time.Minute)) {
			writeError(w, r, s.log, badRequest("performed_at cannot be in the future"))
			return
		}
	}

	source := dbgen.CompletionSourceWeb
	if sess.APIToken {
		source = dbgen.CompletionSourceApi
	}
	res, err := s.tasks.Complete(r.Context(), service.CompleteInput{
		HouseholdID:  householdID,
		OccurrenceID: occID,
		PerformedAt:  performed,
		ActorUserID:  &sess.User.ID,
		Source:       source,
		Note:         body.Note,
		MeterValue:   body.MeterValue,
	})
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	out := map[string]any{
		"occurrence":       res.Occurrence,
		"already_complete": res.AlreadyComplete,
	}
	if res.NextDue != nil {
		out["next_due"] = *res.NextDue
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleSkip(w http.ResponseWriter, r *http.Request) {
	householdID, occID, _, err := s.occurrenceFromPath(r)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	var body struct {
		Reason string `json:"reason"`
	}
	if err := decodeOptionalJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}

	occ, err := s.tasks.Skip(r.Context(), householdID, occID, body.Reason)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusOK, occ)
}

func (s *Server) handleSnooze(w http.ResponseWriter, r *http.Request) {
	householdID, occID, _, err := s.occurrenceFromPath(r)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	var body struct {
		Until *time.Time `json:"until"`
		Days  int        `json:"days"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}

	var until time.Time
	switch {
	case body.Until != nil:
		until = *body.Until
	case body.Days > 0:
		until = s.clock.Now().AddDate(0, 0, body.Days)
	default:
		// Neither given means "use this chore's own default", which is what
		// the agenda's plain Snooze button sends.
		days, err := s.snoozeDefaultFor(r, householdID, occID)
		if err != nil {
			writeError(w, r, s.log, err)
			return
		}
		until = s.clock.Now().AddDate(0, 0, days)
	}

	occ, err := s.tasks.Snooze(r.Context(), householdID, occID, until)
	if err != nil {
		if err.Error() != "" && errors.Is(err, service.ErrNotFound) {
			writeError(w, r, s.log, err)
			return
		}
		// %v, not %w: writeError tests for *domain.TransitionError before it
		// tests for errBadRequest, so wrapping the cause here would turn a
		// snooze on a resolved occurrence from 400 into 409.
		writeError(w, r, s.log, fmt.Errorf("%w: %v", errBadRequest, err)) //nolint:errorlint
		return
	}
	writeJSON(w, http.StatusOK, occ)
}

// DefaultSnoozeDays is how far a plain "Snooze" moves a chore when the task
// names no preference of its own.
const DefaultSnoozeDays = 1

// snoozeDefaultFor reads the task's own snooze preference, falling back to the
// instance default.
func (s *Server) snoozeDefaultFor(r *http.Request, householdID, occID uuid.UUID) (int, error) {
	days := DefaultSnoozeDays
	err := s.db.InHousehold(r.Context(), []string{householdID.String()}, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		occ, err := q.GetOccurrence(r.Context(), dbgen.GetOccurrenceParams{
			HouseholdID: householdID, ID: occID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return service.ErrNotFound
		}
		if err != nil {
			return err
		}
		task, err := q.GetTask(r.Context(), dbgen.GetTaskParams{
			HouseholdID: householdID, ID: occ.TaskID,
		})
		if err != nil {
			return err
		}
		if task.SnoozeDefaultDays != nil && *task.SnoozeDefaultDays > 0 {
			days = int(*task.SnoozeDefaultDays)
		}
		return nil
	})
	return days, err
}

// handleSchedulePreview answers "when would this actually run?".
//
// A recurrence rule is hard to read and easy to get wrong, so the form shows
// the dates rather than asking someone to picture them. It runs the real
// NextDue on the real schedule, so the preview cannot drift from the task.
func (s *Server) handleSchedulePreview(w http.ResponseWriter, r *http.Request) {
	var body scheduleBody
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	householdID, _, err := s.householdFromPath(r, dbgen.MemberRoleMember)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	zone, err := s.householdZone(r, householdID)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	in, err := body.toInput(zone)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	dates, err := service.PreviewSchedule(in, 5, s.clock.Now())
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	loc, _ := time.LoadLocation(in.Timezone)
	if loc == nil {
		loc = time.UTC
	}
	out := make([]string, 0, len(dates))
	for _, d := range dates {
		out = append(out, d.In(loc).Format(time.RFC3339))
	}
	// A meter schedule cannot be predicted from a rule alone: it also waits on
	// usage nobody has recorded yet, so these are the time limit only.
	writeJSON(w, http.StatusOK, map[string]any{
		"dates":    out,
		"forecast": in.Kind == domain.KindMeter,
	})
}

// cleanupAccount is the hook member removal calls inside its transaction for
// each calendar account it revokes.
func (s *Server) cleanupAccount(ctx context.Context, tx pgx.Tx, householdID, accountID uuid.UUID) error {
	if s.sync == nil {
		return nil
	}
	return s.sync.EnqueueCleanup(ctx, tx, householdID, accountID)
}
