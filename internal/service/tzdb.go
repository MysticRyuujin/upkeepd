package service

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// tzdbVersion reports the IANA time zone database release in use.
//
// Stored on every schedule revision. CorrectZoneDrift finds the revisions
// that carry another release.
var tzdbVersion = sync.OnceValue(func() string {
	// The Go runtime exposes no accessor for this, so read the version file
	// shipped alongside the zoneinfo the binary is using.
	for _, path := range []string{
		os.Getenv("ZONEINFO"),
		"/usr/share/zoneinfo/+VERSION",
		"/usr/share/zoneinfo/tzdata.zi",
	} {
		if path == "" || strings.HasSuffix(path, ".zip") {
			continue
		}
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if v := parseTZDBVersion(string(b)); v != "" {
			return v
		}
	}
	return "unknown"
})

func parseTZDBVersion(s string) string {
	for line := range strings.SplitSeq(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// tzdata.zi opens with a comment naming the release.
		if after, ok := strings.CutPrefix(line, "# version"); ok {
			return strings.TrimSpace(after)
		}
		if !strings.HasPrefix(line, "#") {
			// A bare +VERSION file holds just the release, such as "2026a".
			if len(line) <= 16 {
				return line
			}
			return ""
		}
	}
	return ""
}

// zoneDriftBatch bounds the revisions one pass corrects, so a household with
// many tasks is worked through over several ticks.
const zoneDriftBatch = 200

// CorrectZoneDrift moves future occurrences back to the wall-clock time the
// user set, after the time zone database changed.
//
// A chore set for 08:00 stays at 08:00 local, so its instant moves. The
// instant comes from Go's zone data, the data that projected it. Postgres has
// its own copy, and the two can differ.
//
// Past, open, and closed occurrences keep their instant: that is when they
// were due.
func (s *Tasks) CorrectZoneDrift(ctx context.Context, log *slog.Logger, householdID uuid.UUID) error {
	version := tzdbVersion()
	return s.db.InHousehold(ctx, householdID, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		revs, err := q.RevisionsWithOtherTzdb(ctx, dbgen.RevisionsWithOtherTzdbParams{
			HouseholdID: householdID, TzdbVersion: version, MaxRows: zoneDriftBatch,
		})
		if err != nil || len(revs) == 0 {
			return err
		}

		now := pgtype.Timestamptz{Time: s.clock.Now(), Valid: true}
		corrected, moved := 0, 0
		for _, rev := range revs {
			zone, err := time.LoadLocation(rev.Timezone)
			if err != nil {
				// Left on its old release. A build that has the zone corrects it.
				continue
			}
			occs, err := q.FutureLiveOccurrences(ctx, dbgen.FutureLiveOccurrencesParams{
				HouseholdID: householdID, ScheduleRevisionID: rev.ID, Now: now,
			})
			if err != nil {
				return err
			}
			for _, occ := range occs {
				// Compared as wall clocks. due_local holds no seconds, and a
				// time in a fall-back overlap has two instants: neither is drift.
				if localStamp(occ.DueAt.Time, rev.Timezone).Time.Equal(occ.DueLocal.Time) {
					continue
				}
				seconds := occ.DueAt.Time.Sub(occ.DueAt.Time.Truncate(time.Minute))
				due := domain.AtWallClock(occ.DueLocal.Time, zone).Add(seconds)
				windowEnd := occ.WindowEndAt
				if windowEnd.Valid {
					windowEnd.Time = windowEnd.Time.Add(due.Sub(occ.DueAt.Time))
				}
				var changed int64
				err := attempt(ctx, tx, func(q *dbgen.Queries) error {
					var err error
					changed, err = q.SetOccurrenceInstant(ctx, dbgen.SetOccurrenceInstantParams{
						HouseholdID: householdID,
						ID:          occ.ID,
						DueAt:       pgtype.Timestamptz{Time: due, Valid: true},
						WindowEndAt: windowEnd,
						Was:         occ.DueAt,
					})
					return err
				})
				if isUniqueViolation(err) {
					// A projection under the new rules already put an
					// occurrence on this date, so this one is the extra.
					if err := s.supersedeDrifted(ctx, q, householdID, occ); err != nil {
						return err
					}
					continue
				}
				if err != nil {
					return err
				}
				moved += int(changed)
			}
			if err := q.SetRevisionTzdbVersion(ctx, dbgen.SetRevisionTzdbVersionParams{
				HouseholdID: householdID, ID: rev.ID, TzdbVersion: version,
			}); err != nil {
				return err
			}
			corrected++
		}
		if corrected > 0 {
			log.Info("time zone data changed",
				"household", householdID, "tzdb", version, "schedules", corrected, "occurrences_moved", moved)
		}
		return nil
	})
}

func (s *Tasks) supersedeDrifted(
	ctx context.Context, q *dbgen.Queries, householdID uuid.UUID, occ dbgen.TaskOccurrence,
) error {
	reason := "time zone data changed"
	changed, err := q.SupersedeLiveOccurrence(ctx, dbgen.SupersedeLiveOccurrenceParams{
		HouseholdID:    householdID,
		ID:             occ.ID,
		TerminalReason: &reason,
		Was:            occ.DueAt,
	})
	if err != nil || changed == 0 {
		return err
	}
	task, err := q.GetTask(ctx, dbgen.GetTaskParams{HouseholdID: householdID, ID: occ.TaskID})
	if err != nil {
		return err
	}
	return retire(ctx, q, householdID, occ.ID, task.Title, reason)
}
