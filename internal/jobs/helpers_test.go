package jobs

import (
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

func strp(s string) *string { return &s }

func pgtypeTS(t time.Time) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: t, Valid: true}
}

func pgtypeTSNoZone(t time.Time) pgtype.Timestamp {
	return pgtype.Timestamp{Time: t.UTC(), Valid: true}
}

func pgtypeTime(d time.Duration) pgtype.Time {
	return pgtype.Time{Microseconds: int64(d / time.Microsecond), Valid: true}
}
