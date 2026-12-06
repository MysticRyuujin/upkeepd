package service

import (
	"bytes"
	"testing"

	"github.com/MysticRyuujin/upkeepd/internal/calendar/google"
)

// TestTaskMappingsAreDistinguishableFromCalendarOnes pins the classification
// the deletion pass depends on.
//
// One account writes to Calendar and to Tasks, and both record their mappings
// in external_events. The deletion pass reads them all by account and has to
// decide which API owns each row. It used to send every one to the Calendar
// API, so a Tasks deletion always failed; the failure left the row in place,
// so the tombstone stayed for ever, and the mapping went on holding its
// (account, external id) slot while being invisible to the push, which then
// created a second task for the next occurrence to reuse it.
//
// The client base URLs are constants, so this covers the decision rather than
// the request. The request itself is exercised only against real Google.
func TestTaskMappingsAreDistinguishableFromCalendarOnes(t *testing.T) {
	for _, tc := range []struct {
		calendarID string
		wantList   string
		wantIsTask bool
	}{
		{"tasks:MTIzNDU", "MTIzNDU", true},
		{"tasks:", "", true},
		{"primary", "", false},
		{"chase@example.com", "", false},
		// A calendar whose id merely contains the word is not a task list.
		{"my-tasks@group.calendar.google.com", "", false},
	} {
		list, isTask := taskListID(tc.calendarID)
		if isTask != tc.wantIsTask {
			t.Errorf("taskListID(%q) isTask = %v, want %v", tc.calendarID, isTask, tc.wantIsTask)
		}
		if list != tc.wantList {
			t.Errorf("taskListID(%q) list = %q, want %q", tc.calendarID, list, tc.wantList)
		}
	}
}

// TestTaskPayloadHashTracksWhatGoogleCanSee pins the skip that stops every
// sync patching every task.
func TestTaskPayloadHashTracksWhatGoogleCanSee(t *testing.T) {
	base := google.Task{
		Title:  "Change the filter",
		Notes:  "upkeepd: https://upkeepd.test/d/secret",
		Status: "needsAction",
		Due:    "2026-09-08T00:00:00.000Z",
	}

	if !bytes.Equal(taskPayloadHash(base), taskPayloadHash(base)) {
		t.Fatal("the same task hashed differently twice")
	}

	for name, changed := range map[string]google.Task{
		"title":  {Title: "Change the belt", Notes: base.Notes, Status: base.Status, Due: base.Due},
		"notes":  {Title: base.Title, Notes: "different", Status: base.Status, Due: base.Due},
		"status": {Title: base.Title, Notes: base.Notes, Status: "completed", Due: base.Due},
		"due":    {Title: base.Title, Notes: base.Notes, Status: base.Status, Due: "2026-10-08T00:00:00.000Z"},
	} {
		if bytes.Equal(taskPayloadHash(base), taskPayloadHash(changed)) {
			t.Errorf("a changed %s hashed the same, so the push would skip it", name)
		}
	}
}
