package google

import (
	"testing"
	"time"
)

func TestTaskCompletionState(t *testing.T) {
	done := Task{Status: "completed", Completed: "2026-09-01T14:30:00.000Z"}
	open := Task{Status: "needsAction"}

	// This flag is the whole reason for the Tasks integration: a Calendar
	// event has no completed state at all.
	if !done.Done() {
		t.Error("a completed task was not recognised")
	}
	if open.Done() {
		t.Error("an outstanding task was read as done")
	}

	at, ok := done.CompletedAt()
	if !ok {
		t.Fatal("no completion time parsed")
	}
	// A real completion time from the user's device, which is what lets a
	// completion-anchored schedule anchor on when the work was actually done.
	if at.UTC().Format("2006-01-02 15:04") != "2026-09-01 14:30" {
		t.Errorf("completed at %s, want 2026-09-01 14:30", at.UTC())
	}

	if _, ok := open.CompletedAt(); ok {
		t.Error("an outstanding task reported a completion time")
	}
	if _, ok := (Task{Completed: "nonsense"}).CompletedAt(); ok {
		t.Error("a malformed completion time was accepted")
	}
}

func TestDueDateIsDateOnly(t *testing.T) {
	at := time.Date(2026, 10, 6, 7, 30, 0, 0, time.UTC)
	got := DueDate(at)

	// Tasks discards the time part. Sending one would come back as midnight,
	// and every later comparison would look like a change.
	if got != "2026-10-06T00:00:00.000Z" {
		t.Errorf("DueDate = %q, want the date at midnight", got)
	}
}

func TestTaskMarkerRoundTrip(t *testing.T) {
	occurrence := "6f1d1c2e-0000-4000-8000-000000000001"
	notes := MarkTaskNotes(occurrence, "https://upkeep.test/d/abc", "Use the blue filter")

	// Tasks has no extended properties, so the notes field is the only place
	// available to mark an item as Upkeepd's own.
	if got := TaskOccurrenceID(notes); got != occurrence {
		t.Errorf("recovered %q, want %q", got, occurrence)
	}
	// The user's own note must survive alongside the marker.
	if !contains(notes, "Use the blue filter") {
		t.Error("the user's note was lost")
	}
	if !contains(notes, "https://upkeep.test/d/abc") {
		t.Error("the completion link was lost")
	}
}

func TestTaskMarkerIgnoresForeignTasks(t *testing.T) {
	// A task the user wrote themselves must never be touched.
	for _, notes := range []string{"", "Buy milk", "upkeep: not the marker"} {
		if got := TaskOccurrenceID(notes); got != "" {
			t.Errorf("TaskOccurrenceID(%q) = %q, want empty", notes, got)
		}
	}
}

func TestMarkTaskNotesWithoutUserNotes(t *testing.T) {
	occurrence := "6f1d1c2e-0000-4000-8000-000000000002"
	notes := MarkTaskNotes(occurrence, "", "")
	if got := TaskOccurrenceID(notes); got != occurrence {
		t.Errorf("recovered %q, want %q", got, occurrence)
	}
}

func contains(s, sub string) bool { return indexOf(s, sub) >= 0 }
