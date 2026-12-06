package ics

import (
	"testing"
	"time"
)

func TestParseReadsWhatUpkeepdWrote(t *testing.T) {
	body := Render(Calendar{
		Name:     "Test",
		Timezone: "UTC",
		Events: []Event{{
			UID:       "11111111-2222-3333-4444-555555555555@upkeepd",
			Summary:   "Change the filter, and then some, a title long enough to be folded across lines",
			Start:     time.Date(2026, time.March, 5, 9, 0, 0, 0, time.UTC),
			End:       time.Date(2026, time.March, 5, 9, 30, 0, 0, time.UTC),
			Timezone:  "UTC",
			Completed: true,
		}},
	})

	got := Parse(string(body))
	if want := "11111111-2222-3333-4444-555555555555@upkeepd"; got.UID != want {
		t.Errorf("UID = %q, want %q", got.UID, want)
	}
	if !got.Completed {
		t.Error("Completed = false, want true")
	}
	if got.Cancelled {
		t.Error("Cancelled = true, want false")
	}
	if id := OccurrenceID(got.UID); id != "11111111-2222-3333-4444-555555555555" {
		t.Errorf("OccurrenceID = %q", id)
	}
}

func TestParseCancelledIsNotCompleted(t *testing.T) {
	got := Parse("BEGIN:VEVENT\r\nUID:x@upkeepd\r\nSTATUS:CANCELLED\r\nEND:VEVENT\r\n")
	if got.Completed {
		t.Error("a cancelled event reads as completed")
	}
	if !got.Cancelled {
		t.Error("Cancelled = false, want true")
	}
}

func TestParseUnfoldsContinuationLines(t *testing.T) {
	// A UID split the way a 75-octet fold splits one.
	got := Parse("BEGIN:VEVENT\r\nUID:1111111111-2222222222-3333333333-4444\r\n 444444-5555@upkeepd\r\nEND:VEVENT\r\n")
	if want := "1111111111-2222222222-3333333333-4444444444-5555@upkeepd"; got.UID != want {
		t.Errorf("UID = %q, want %q", got.UID, want)
	}
}

func TestParseIgnoresForeignObjects(t *testing.T) {
	got := Parse("BEGIN:VEVENT\r\nUID:someone-elses-event\r\nSTATUS:CONFIRMED\r\nEND:VEVENT\r\n")
	if id := OccurrenceID(got.UID); id != "" {
		t.Errorf("OccurrenceID = %q, want empty for an event Upkeepd did not write", id)
	}
}

func TestParseReadsAVTodoCompletion(t *testing.T) {
	got := Parse("BEGIN:VTODO\r\nUID:y@upkeepd\r\nSTATUS:COMPLETED\r\nPERCENT-COMPLETE:100\r\nEND:VTODO\r\n")
	if !got.Completed {
		t.Error("a completed VTODO does not read as completed")
	}
}

// Properties arrive in whatever order a client wrote them, so a later one must
// not clear a completion an earlier one established.
func TestParseCompletionIsNotClearedByALaterProperty(t *testing.T) {
	got := Parse("BEGIN:VTODO\r\nUID:a@upkeepd\r\nCOMPLETED:20250101T000000Z\r\n" +
		"X-UPKEEPD-COMPLETED:FALSE\r\nEND:VTODO\r\n")
	if !got.Completed {
		t.Error("a real completion was cleared by a later property")
	}
}

// Half done is not done. Treating any non-zero progress as a completion closes
// chores nobody finished.
func TestParsePartialProgressIsNotACompletion(t *testing.T) {
	for _, pct := range []string{"1", "50", "99", "0"} {
		got := Parse("BEGIN:VTODO\r\nUID:a@upkeepd\r\nPERCENT-COMPLETE:" + pct + "\r\nEND:VTODO\r\n")
		if got.Completed {
			t.Errorf("PERCENT-COMPLETE:%s read as completed", pct)
		}
	}
	if !Parse("BEGIN:VTODO\r\nUID:a@upkeepd\r\nPERCENT-COMPLETE:100\r\nEND:VTODO\r\n").Completed {
		t.Error("PERCENT-COMPLETE:100 did not read as completed")
	}
}
