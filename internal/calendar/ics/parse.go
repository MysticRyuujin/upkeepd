package ics

import "strings"

// Parsed is what a pulled calendar object says about an Upkeepd occurrence.
//
// Deliberately narrow. A full iCalendar reader is a large thing to own, and
// nothing here needs one: the only question a sync pass asks of an object the
// server hands back is which occurrence it is and whether somebody has ticked
// it off.
type Parsed struct {
	// UID is the object's UID property, which for an event Upkeepd wrote is
	// the occurrence id followed by "@upkeepd".
	UID string
	// Completed is true when the object carries a completion, however the
	// client chose to express it.
	Completed bool
	// Cancelled is true for STATUS:CANCELLED. A cancellation is not a
	// completion: somebody clearing their calendar has not done the chore.
	Cancelled bool
}

// Parse reads the few properties a sync pass needs out of one object.
func Parse(data string) Parsed {
	var out Parsed
	for _, line := range unfold(data) {
		name, value, ok := splitLine(line)
		if !ok {
			continue
		}
		switch strings.ToUpper(name) {
		case "UID":
			out.UID = unescape(value)
		case "STATUS":
			switch strings.ToUpper(strings.TrimSpace(value)) {
			case "CANCELLED":
				out.Cancelled = true
			case "COMPLETED":
				// VTODO's own completed status, for a client that writes one.
				out.Completed = true
			}
		case "X-UPKEEPD-COMPLETED":
			// Never assigned, only raised. Properties arrive in whatever order
			// a client wrote them, and clearing a completion another property
			// already established would lose a real one.
			if strings.EqualFold(strings.TrimSpace(value), "TRUE") {
				out.Completed = true
			}
		case "COMPLETED":
			// A timestamp. Its presence is the completion.
			if strings.TrimSpace(value) != "" {
				out.Completed = true
			}
		case "PERCENT-COMPLETE":
			// Done means done. Half finished is not finished, and treating any
			// non-zero value as a completion closes chores nobody completed.
			if strings.TrimSpace(value) == "100" {
				out.Completed = true
			}
		}
	}
	return out
}

// OccurrenceID recovers the occurrence a UID names, or "" for a UID that did
// not come from Upkeepd.
func OccurrenceID(uid string) string {
	id, ok := strings.CutSuffix(uid, "@upkeepd")
	if !ok {
		return ""
	}
	return id
}

// unfold joins continuation lines, which iCalendar marks by beginning a line
// with a space or a tab. A property longer than 75 octets is split this way, so
// reading lines without joining them first truncates exactly the long values.
func unfold(data string) []string {
	raw := strings.Split(strings.ReplaceAll(data, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(raw))
	for _, line := range raw {
		if len(line) > 0 && (line[0] == ' ' || line[0] == '\t') && len(out) > 0 {
			out[len(out)-1] += line[1:]
			continue
		}
		out = append(out, line)
	}
	return out
}

// splitLine separates a property name from its value, discarding any
// parameters between them.
func splitLine(line string) (name, value string, ok bool) {
	colon := strings.IndexByte(line, ':')
	if colon < 0 {
		return "", "", false
	}
	name = line[:colon]
	// Parameters follow the name after a semicolon, as in DTSTART;TZID=...
	if semi := strings.IndexByte(name, ';'); semi >= 0 {
		name = name[:semi]
	}
	return strings.TrimSpace(name), line[colon+1:], true
}

// unescape reverses the text escaping the writer applies.
func unescape(s string) string {
	return strings.NewReplacer(`\\`, `\`, `\;`, `;`, `\,`, `,`, `\n`, "\n", `\N`, "\n").Replace(s)
}
