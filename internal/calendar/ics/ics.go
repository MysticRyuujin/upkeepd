// Package ics writes RFC 5545 calendar feeds.
//
// The feed is Upkeepd's universal reach: every calendar can subscribe to one,
// including Proton, which offers no API at all. It is one-way and the provider
// controls how often it refreshes, so it carries visibility rather than
// reminders.
package ics

import (
	"fmt"
	"strings"
	"time"
)

// MaxFeedBytes caps a published feed.
//
// Proton refuses a subscribed calendar over 1 MB, and a household with years
// of history can exceed that. Truncating with a marker beats serving a feed
// Proton silently drops.
const MaxFeedBytes = 900 * 1024

// productID identifies the writer, as RFC 5545 requires.
const productID = "-//Upkeepd//Upkeepd//EN"

// Event is one occurrence, ready to write.
type Event struct {
	// UID must be stable for the life of an occurrence. A calendar matches on
	// it, so a changed UID appears as a delete plus an insert, which loses any
	// local edits and makes a reminder fire again.
	UID         string
	Summary     string
	Description string
	Start       time.Time
	End         time.Time
	AllDay      bool
	// Timezone is the IANA zone the local time belongs to.
	Timezone string
	// Sequence increments on every change to an event a client already has.
	// Without it many clients ignore the update.
	Sequence int
	// Cancelled publishes a tombstone so a subscriber removes the event
	// instead of keeping a ghost of a task that no longer exists.
	Cancelled bool
	// Completed marks work already done, shown so a shared calendar reflects
	// reality rather than a permanent to-do.
	Completed bool
	Created   time.Time
	Modified  time.Time
}

// Calendar is a feed to render.
type Calendar struct {
	Name        string
	Description string
	// RefreshInterval is a hint under RFC 7986. It is a suggested minimum
	// polling interval, not a promise: Google ignores it entirely and refreshes
	// on its own schedule, which is measured in hours.
	RefreshInterval time.Duration
	Timezone        string
	Events          []Event
	// Stored renders an object for a CalDAV collection instead of a feed. RFC
	// 4791, 4.1 forbids METHOD in a stored object, and some servers refuse it.
	Stored bool
}

// Render writes the calendar as an iCalendar stream.
//
// It stops early and appends a notice if the output would exceed MaxFeedBytes,
// so a large household degrades to a partial feed rather than an unusable one.
func Render(c Calendar) []byte {
	var b strings.Builder
	b.Grow(4096)

	write(&b, "BEGIN", "VCALENDAR")
	write(&b, "VERSION", "2.0")
	write(&b, "PRODID", productID)
	write(&b, "CALSCALE", "GREGORIAN")
	if !c.Stored {
		// PUBLISH rather than REQUEST: this is a one-way feed, not an
		// invitation that expects a reply.
		write(&b, "METHOD", "PUBLISH")
	}
	write(&b, "X-WR-CALNAME", c.Name)
	write(&b, "NAME", c.Name)
	if c.Description != "" {
		write(&b, "X-WR-CALDESC", c.Description)
		write(&b, "DESCRIPTION", c.Description)
	}
	if c.Timezone != "" {
		write(&b, "X-WR-TIMEZONE", c.Timezone)
	}
	if c.RefreshInterval > 0 {
		d := iso8601Duration(c.RefreshInterval)
		write(&b, "REFRESH-INTERVAL;VALUE=DURATION", d)
		// The older Apple property, still honoured by some clients.
		write(&b, "X-PUBLISHED-TTL", d)
	}

	truncated := false
	for i, e := range c.Events {
		if b.Len() > MaxFeedBytes {
			truncated = true
			c.Events = c.Events[:i]
			break
		}
		writeEvent(&b, e)
	}

	if truncated {
		writeEvent(&b, Event{
			UID:     "truncated@upkeepd",
			Summary: "Upkeepd: this feed was truncated",
			Description: "This calendar exceeded the size some providers accept, " +
				"so older entries were left out. Narrow the feed by category or " +
				"person in Upkeepd to see everything.",
			Start:    time.Now().UTC(),
			End:      time.Now().UTC().Add(time.Hour),
			Created:  time.Now().UTC(),
			Modified: time.Now().UTC(),
		})
	}

	write(&b, "END", "VCALENDAR")
	return []byte(b.String())
}

func writeEvent(b *strings.Builder, e Event) {
	write(b, "BEGIN", "VEVENT")
	write(b, "UID", e.UID)
	write(b, "DTSTAMP", utcStamp(e.Modified))

	switch {
	case e.AllDay:
		// A date value, not midnight. Writing midnight makes an all-day task
		// land at 00:00 for anyone in another zone.
		write(b, "DTSTART;VALUE=DATE", e.Start.Format("20060102"))
		write(b, "DTEND;VALUE=DATE", e.End.Format("20060102"))
	case e.Timezone != "" && e.Timezone != "UTC":
		// TZID keeps the wall-clock meaning, so a client in another zone shows
		// the time the household actually meant.
		write(b, "DTSTART;TZID="+e.Timezone, localStamp(e.Start, e.Timezone))
		write(b, "DTEND;TZID="+e.Timezone, localStamp(e.End, e.Timezone))
	default:
		write(b, "DTSTART", utcStamp(e.Start))
		write(b, "DTEND", utcStamp(e.End))
	}

	write(b, "SUMMARY", e.Summary)
	if e.Description != "" {
		write(b, "DESCRIPTION", e.Description)
	}
	if !e.Created.IsZero() {
		write(b, "CREATED", utcStamp(e.Created))
		write(b, "LAST-MODIFIED", utcStamp(e.Modified))
	}
	if e.Sequence > 0 {
		write(b, "SEQUENCE", fmt.Sprint(e.Sequence))
	}

	switch {
	case e.Cancelled:
		write(b, "STATUS", "CANCELLED")
	case e.Completed:
		write(b, "STATUS", "CONFIRMED")
		// Not every client shows it, but those that do can strike it through.
		write(b, "X-UPKEEPD-COMPLETED", "TRUE")
	default:
		write(b, "STATUS", "CONFIRMED")
	}

	// Marks the events Upkeepd owns, so a later reconciliation can tell its
	// own entries from ones a user added by hand.
	write(b, "X-UPKEEPD", "1")
	// Busy time is wrong for a chore: it should not make somebody look
	// unavailable for a meeting.
	write(b, "TRANSP", "TRANSPARENT")
	write(b, "END", "VEVENT")
}

// write emits one folded, escaped content line.
func write(b *strings.Builder, name, value string) {
	fold(b, name+":"+escape(value))
}

// escape applies RFC 5545 text escaping.
//
// The CRLF handling matters beyond tidiness: an unescaped newline in a task
// title would end the content line and let the rest be read as new iCalendar
// properties, which is injection into every subscriber's calendar.
func escape(s string) string {
	r := strings.NewReplacer(
		"\\", "\\\\",
		";", "\\;",
		",", "\\,",
		"\r\n", "\\n",
		"\n", "\\n",
		"\r", "\\n",
	)
	return r.Replace(s)
}

// fold breaks a line at 75 octets, as RFC 5545 requires, continuing with a
// leading space.
//
// The limit counts octets excluding the CRLF, and the continuation space is
// part of the next line, so a continued line carries only 74 octets of
// content. Folding counts bytes rather than runes so a multi-byte character is
// never split across the boundary.
func fold(b *strings.Builder, line string) {
	const limit = 75

	budget := limit
	for len(line) > budget {
		cut := budget
		// Step back to a rune boundary. Splitting mid-character produces a
		// mojibake title in every client that reads the feed.
		for cut > 0 && !utf8Boundary(line[cut]) {
			cut--
		}
		if cut == 0 {
			// A single rune longer than the budget cannot be split safely;
			// emit it whole rather than corrupting it.
			cut = budget
			for cut < len(line) && !utf8Boundary(line[cut]) {
				cut++
			}
		}
		b.WriteString(line[:cut])
		b.WriteString("\r\n ")
		line = line[cut:]
		budget = limit - 1
	}
	b.WriteString(line)
	b.WriteString("\r\n")
}

// utf8Boundary reports whether a byte starts a UTF-8 sequence.
func utf8Boundary(c byte) bool { return c&0xC0 != 0x80 }

func utcStamp(t time.Time) string {
	if t.IsZero() {
		t = time.Now()
	}
	return t.UTC().Format("20060102T150405Z")
}

func localStamp(t time.Time, zone string) string {
	loc, err := time.LoadLocation(zone)
	if err != nil {
		return utcStamp(t)
	}
	return t.In(loc).Format("20060102T150405")
}

// iso8601Duration renders a duration in the form RFC 5545 expects.
func iso8601Duration(d time.Duration) string {
	minutes := int(d.Minutes())
	if minutes < 1 {
		// Never advertise a sub-minute poll. An hour is the shortest interval
		// worth suggesting for a feed of household chores, and a tighter hint
		// would just invite providers to ignore it.
		return "PT1H"
	}
	days, rem := minutes/1440, minutes%1440
	hours, mins := rem/60, rem%60

	var b strings.Builder
	b.WriteString("P")
	if days > 0 {
		fmt.Fprintf(&b, "%dD", days)
	}
	if hours > 0 || mins > 0 {
		b.WriteString("T")
		if hours > 0 {
			fmt.Fprintf(&b, "%dH", hours)
		}
		if mins > 0 {
			fmt.Fprintf(&b, "%dM", mins)
		}
	}
	if b.Len() == 1 {
		return "PT1H"
	}
	return b.String()
}
