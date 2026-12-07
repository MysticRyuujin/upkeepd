package ics

import (
	"strings"
	"testing"
	"time"
)

func render(events ...Event) string {
	return string(Render(Calendar{
		Name:            "Upkeepd",
		RefreshInterval: time.Hour,
		Events:          events,
	}))
}

func TestCalendarStructure(t *testing.T) {
	out := render(Event{
		UID:     "occ-1@upkeepd",
		Summary: "Bins out",
		Start:   time.Date(2026, 10, 6, 7, 0, 0, 0, time.UTC),
		End:     time.Date(2026, 10, 6, 7, 30, 0, 0, time.UTC),
	})

	for _, want := range []string{
		"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:", "METHOD:PUBLISH",
		"BEGIN:VEVENT", "UID:occ-1@upkeepd", "SUMMARY:Bins out",
		"END:VEVENT", "END:VCALENDAR",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output is missing %q", want)
		}
	}
	// A chore must not make somebody look unavailable for a meeting.
	if !strings.Contains(out, "TRANSP:TRANSPARENT") {
		t.Error("events are not marked transparent")
	}
}

// RFC 4791, 4.1: an object stored in a calendar collection carries no METHOD.
func TestStoredObjectHasNoMethod(t *testing.T) {
	out := string(Render(Calendar{Name: "Upkeepd", Stored: true, Events: []Event{{
		UID:     "occ-1@upkeepd",
		Summary: "Bins out",
		Start:   time.Date(2026, 10, 6, 7, 0, 0, 0, time.UTC),
		End:     time.Date(2026, 10, 6, 7, 30, 0, 0, time.UTC),
	}}}))
	if strings.Contains(out, "METHOD") {
		t.Errorf("a stored object carries METHOD:\n%s", out)
	}
	if !strings.Contains(out, "UID:occ-1@upkeepd") {
		t.Errorf("a stored object lost its event:\n%s", out)
	}
}

func TestLinesUseCRLF(t *testing.T) {
	out := render(Event{UID: "a", Summary: "x", Start: time.Now(), End: time.Now()})
	// RFC 5545 requires CRLF. A bare LF is accepted by some parsers and
	// rejected outright by others.
	for _, line := range strings.Split(out, "\r\n") {
		if strings.Contains(line, "\n") {
			t.Fatalf("found a bare newline in %q", line)
		}
	}
	if !strings.HasSuffix(out, "\r\n") {
		t.Error("output does not end with CRLF")
	}
}

// TestTitleCannotInjectProperties is the important one. A task title is user
// input that lands in a file every subscriber's calendar parses.
func TestTitleCannotInjectProperties(t *testing.T) {
	out := render(Event{
		UID:     "evil",
		Summary: "Bins out\r\nATTENDEE:mailto:victim@example.com\r\nX-EVIL:1",
		Start:   time.Now(),
		End:     time.Now(),
	})

	if strings.Contains(out, "\r\nATTENDEE:") {
		t.Error("a newline in a title injected an ATTENDEE property")
	}
	if strings.Contains(out, "\r\nX-EVIL:") {
		t.Error("a newline in a title injected an arbitrary property")
	}
	// It must survive as escaped text rather than vanish.
	if !strings.Contains(out, "\\n") {
		t.Error("the newline was not escaped into the summary text")
	}
}

func TestSpecialCharactersAreEscaped(t *testing.T) {
	out := render(Event{
		UID:     "a",
		Summary: `Oil change; 5,000 km \ due`,
		Start:   time.Now(),
		End:     time.Now(),
	})
	for _, want := range []string{`\;`, `\,`, `\\`} {
		if !strings.Contains(out, want) {
			t.Errorf("output does not contain the escape %q", want)
		}
	}
}

func TestLongLinesAreFolded(t *testing.T) {
	long := strings.Repeat("maintenance ", 40)
	out := render(Event{UID: "a", Summary: long, Start: time.Now(), End: time.Now()})

	for _, line := range strings.Split(out, "\r\n") {
		if len(line) > 75 {
			t.Errorf("line is %d octets, want at most 75: %q", len(line), line[:60])
		}
	}
	// A continuation line starts with a single space.
	if !strings.Contains(out, "\r\n ") {
		t.Error("no folded continuation line found")
	}
}

func TestFoldingKeepsMultiByteCharactersIntact(t *testing.T) {
	// Splitting a UTF-8 sequence across a fold produces mojibake in every
	// client that reads the feed.
	summary := strings.Repeat("café ☕ ", 20)
	out := render(Event{UID: "a", Summary: summary, Start: time.Now(), End: time.Now()})

	unfolded := strings.ReplaceAll(out, "\r\n ", "")
	if !strings.Contains(unfolded, "café ☕") {
		t.Error("multi-byte characters did not survive folding")
	}
	for _, line := range strings.Split(out, "\r\n") {
		if len(line) > 75 {
			t.Errorf("folded line is %d octets", len(line))
		}
	}
}

func TestAllDayUsesDateValues(t *testing.T) {
	out := render(Event{
		UID:    "a",
		AllDay: true,
		Start:  time.Date(2026, 10, 6, 0, 0, 0, 0, time.UTC),
		End:    time.Date(2026, 10, 7, 0, 0, 0, 0, time.UTC),
	})
	// Writing midnight instead of a date value makes an all-day task land at
	// 00:00 for anyone in another zone.
	if !strings.Contains(out, "DTSTART;VALUE=DATE:20261006") {
		t.Error("all-day event does not use a DATE value")
	}
	if strings.Contains(out, "DTSTART:20261006T000000Z") {
		t.Error("all-day event was written as midnight UTC")
	}
}

func TestZonedEventKeepsWallClock(t *testing.T) {
	chicago, err := time.LoadLocation("America/Chicago")
	if err != nil {
		t.Skip("tzdata unavailable")
	}
	start := time.Date(2026, 7, 14, 9, 0, 0, 0, chicago)

	out := render(Event{
		UID:      "a",
		Summary:  "Bins out",
		Timezone: "America/Chicago",
		Start:    start,
		End:      start.Add(30 * time.Minute),
	})
	if !strings.Contains(out, "DTSTART;TZID=America/Chicago:20260714T090000") {
		t.Errorf("zoned start not written as local wall time:\n%s", out)
	}
}

func TestCancelledEventPublishesATombstone(t *testing.T) {
	out := render(Event{
		UID: "gone", Summary: "Removed", Cancelled: true,
		Start: time.Now(), End: time.Now(),
	})
	// Without STATUS:CANCELLED a subscriber keeps showing a task that no
	// longer exists.
	if !strings.Contains(out, "STATUS:CANCELLED") {
		t.Error("a cancelled event was not published as cancelled")
	}
}

func TestRefreshIntervalIsAdvertised(t *testing.T) {
	out := render(Event{UID: "a", Start: time.Now(), End: time.Now()})
	if !strings.Contains(out, "REFRESH-INTERVAL;VALUE=DURATION:PT1H") {
		t.Error("no refresh interval hint")
	}
	// The older Apple property, still honoured by some clients.
	if !strings.Contains(out, "X-PUBLISHED-TTL:PT1H") {
		t.Error("no X-PUBLISHED-TTL hint")
	}
}

func TestFeedIsTruncatedBeforeProtonRejectsIt(t *testing.T) {
	// Proton refuses a subscribed calendar over 1 MB. Truncating with a notice
	// beats serving a feed it silently drops.
	many := make([]Event, 20000)
	for i := range many {
		many[i] = Event{
			UID:         "occ-" + strings.Repeat("x", 30),
			Summary:     strings.Repeat("a long task title ", 5),
			Description: strings.Repeat("some description text ", 10),
			Start:       time.Now(),
			End:         time.Now(),
		}
	}

	out := Render(Calendar{Name: "Big", Events: many})
	if len(out) > MaxFeedBytes+8192 {
		t.Errorf("feed is %d bytes, want it capped near %d", len(out), MaxFeedBytes)
	}
	if !strings.Contains(string(out), "truncated") {
		t.Error("a truncated feed does not say so")
	}
	// It must still be a well-formed calendar.
	if !strings.HasSuffix(string(out), "END:VCALENDAR\r\n") {
		t.Error("truncated feed is not closed properly")
	}
}

func TestISO8601Duration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		time.Hour:        "PT1H",
		30 * time.Minute: "PT30M",
		24 * time.Hour:   "P1D",
		90 * time.Minute: "PT1H30M",
		0:                "PT1H",
		25 * time.Hour:   "P1DT1H",
	} {
		if got := iso8601Duration(d); got != want {
			t.Errorf("iso8601Duration(%s) = %q, want %q", d, got, want)
		}
	}
}
