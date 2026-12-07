package caldav

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/MysticRyuujin/upkeepd/internal/calendar/ics"
	"github.com/MysticRyuujin/upkeepd/internal/notify"
)

// TEST_CALDAV_URL points at a real server, which CI supplies as a Radicale
// container. The protocol tests below run against a stub as well, because a
// stub can produce the responses a real server will not on demand: a 412, a
// deletion inside a sync report, a missing component set.
func liveClient(t *testing.T) *Client {
	t.Helper()
	base := os.Getenv("TEST_CALDAV_URL")
	if base == "" {
		t.Skip("TEST_CALDAV_URL not set")
	}
	c, err := New(Config{
		ServerURL:       base,
		Username:        envOr("TEST_CALDAV_USER", "upkeepd"),
		Password:        envOr("TEST_CALDAV_PASSWORD", "upkeepd"),
		PlainHTTPClient: privateOnly(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func stub(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	c, err := New(Config{ServerURL: srv.URL, Username: "u", Password: "p", PlainHTTPClient: privateOnly()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

func privateOnly() *http.Client {
	return notify.NewPrivateOnlyClient(45 * time.Second).HTTPClient()
}

func TestPlainHTTPNeedsAPlainHTTPClient(t *testing.T) {
	// Basic auth sends the password in clear over http.
	if _, err := New(Config{ServerURL: "http://dav.example.com/"}); !errors.Is(err, ErrPlainHTTP) {
		t.Errorf("New over http with no plain client = %v, want ErrPlainHTTP", err)
	}
	if _, err := New(Config{ServerURL: "https://dav.example.com/"}); err != nil {
		t.Errorf("New over https: %v", err)
	}
}

func TestPlainHTTPToAPublicAddressIsRefusedAtDial(t *testing.T) {
	c, err := New(Config{ServerURL: "http://1.1.1.1/", Username: "u", Password: "p", PlainHTTPClient: privateOnly()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := c.Principal(context.Background()); !errors.Is(err, notify.ErrBlockedAddress) {
		t.Fatalf("Principal on a public address over http = %v, want ErrBlockedAddress", err)
	}
}

func TestRejectsNonHTTPSchemes(t *testing.T) {
	// A user supplies this address, so anything but http or https is either a
	// mistake or an attempt to reach something that is not a CalDAV server.
	for _, raw := range []string{"file:///etc/passwd", "gopher://x/", "ftp://x/"} {
		if _, err := New(Config{ServerURL: raw}); err == nil {
			t.Errorf("New accepted %q", raw)
		}
	}
}

func TestDiscoveryChain(t *testing.T) {
	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusMultiStatus)

		switch {
		case r.URL.Path == "/" || r.URL.Path == "":
			fmt.Fprint(w, `<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:"><d:response>
  <d:href>/</d:href>
  <d:propstat><d:status>HTTP/1.1 200 OK</d:status>
    <d:prop><d:current-user-principal><d:href>/p/alice/</d:href></d:current-user-principal></d:prop>
  </d:propstat>
</d:response></d:multistatus>`)
		case strings.HasPrefix(r.URL.Path, "/p/"):
			fmt.Fprint(w, `<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav"><d:response>
  <d:href>/p/alice/</d:href>
  <d:propstat><d:status>HTTP/1.1 200 OK</d:status>
    <d:prop><c:calendar-home-set><d:href>/cal/alice/</d:href></c:calendar-home-set></d:prop>
  </d:propstat>
</d:response></d:multistatus>`)
		}
	})

	principal, err := c.Principal(context.Background())
	if err != nil {
		t.Fatalf("Principal: %v", err)
	}
	if principal != "/p/alice/" {
		t.Errorf("principal = %q, want /p/alice/", principal)
	}

	home, err := c.CalendarHome(context.Background(), principal)
	if err != nil {
		t.Fatalf("CalendarHome: %v", err)
	}
	if home != "/cal/alice/" {
		t.Errorf("home = %q, want /cal/alice/", home)
	}
}

func TestCalendarCapabilityDetection(t *testing.T) {
	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusMultiStatus)
		fmt.Fprint(w, `<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav" xmlns:cs="http://calendarserver.org/ns/">
  <d:response>
    <d:href>/cal/alice/events/</d:href>
    <d:propstat><d:status>HTTP/1.1 200 OK</d:status><d:prop>
      <d:resourcetype><d:collection/><c:calendar/></d:resourcetype>
      <d:displayname>Events</d:displayname>
      <cs:getctag>ctag-1</cs:getctag>
      <c:supported-calendar-component-set><c:comp name="VEVENT"/></c:supported-calendar-component-set>
    </d:prop></d:propstat>
  </d:response>
  <d:response>
    <d:href>/cal/alice/todos/</d:href>
    <d:propstat><d:status>HTTP/1.1 200 OK</d:status><d:prop>
      <d:resourcetype><d:collection/><c:calendar/></d:resourcetype>
      <d:displayname>Tasks</d:displayname>
      <c:supported-calendar-component-set><c:comp name="VTODO"/></c:supported-calendar-component-set>
    </d:prop></d:propstat>
  </d:response>
  <d:response>
    <d:href>/cal/alice/unspecified/</d:href>
    <d:propstat><d:status>HTTP/1.1 200 OK</d:status><d:prop>
      <d:resourcetype><d:collection/><c:calendar/></d:resourcetype>
      <d:displayname>Anything</d:displayname>
    </d:prop></d:propstat>
  </d:response>
  <d:response>
    <d:href>/cal/alice/</d:href>
    <d:propstat><d:status>HTTP/1.1 200 OK</d:status><d:prop>
      <d:resourcetype><d:collection/></d:resourcetype>
    </d:prop></d:propstat>
  </d:response>
</d:multistatus>`)
	})

	cals, err := c.ListCalendars(context.Background(), "/cal/alice/")
	if err != nil {
		t.Fatalf("ListCalendars: %v", err)
	}
	// The plain collection is not a calendar and must not appear.
	if len(cals) != 3 {
		t.Fatalf("found %d calendars, want 3", len(cals))
	}

	byName := map[string]Calendar{}
	for _, cal := range cals {
		byName[cal.DisplayName] = cal
	}

	if !byName["Events"].SupportsVEVENT || byName["Events"].SupportsVTODO {
		t.Error("the events calendar was not detected as VEVENT only")
	}
	// VTODO is what allows a real task with a completion status rather than an
	// event that merely looks like one.
	if !byName["Tasks"].SupportsVTODO {
		t.Error("the task calendar was not detected as supporting VTODO")
	}
	// RFC 4791: an absent component set means the server supports everything.
	if !byName["Anything"].SupportsVEVENT || !byName["Anything"].SupportsVTODO {
		t.Error("an unspecified component set was not treated as supporting all")
	}
	if byName["Events"].CTag != "ctag-1" {
		t.Errorf("ctag = %q, want ctag-1", byName["Events"].CTag)
	}
}

func TestPutUsesConditionalHeaders(t *testing.T) {
	var seen http.Header
	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Clone()
		w.Header().Set("ETag", `"etag-2"`)
		w.WriteHeader(http.StatusCreated)
	})

	// Creating: If-None-Match: * means the write only lands if nothing is
	// there, so a retry after a lost response cannot overwrite the resource
	// the first attempt already created.
	etag, err := c.Put(context.Background(), "/cal/a/x.ics", "BEGIN:VCALENDAR", "", true)
	if err != nil {
		t.Fatalf("Put create: %v", err)
	}
	if seen.Get("If-None-Match") != "*" {
		t.Error("a create did not send If-None-Match: *")
	}
	if seen.Get("If-Match") != "" {
		t.Error("a create sent If-Match as well")
	}
	// As the server gave it. The quotes are part of the entity tag, and a
	// server compares If-Match with them.
	if etag != `"etag-2"` {
		t.Errorf("etag = %q, want the quoted \"etag-2\"", etag)
	}

	// Updating: If-Match means the write only lands if the resource is still
	// what was read, so an edit made on the server is reported, not discarded.
	if _, err := c.Put(context.Background(), "/cal/a/x.ics", "BEGIN:VCALENDAR", `"etag-1"`, false); err != nil {
		t.Fatalf("Put update: %v", err)
	}
	if seen.Get("If-Match") != `"etag-1"` {
		t.Errorf("If-Match = %q, want the quoted \"etag-1\"", seen.Get("If-Match"))
	}
	if seen.Get("If-None-Match") != "" {
		t.Error("an update sent If-None-Match as well")
	}
}

func TestIfMatchValue(t *testing.T) {
	for stored, want := range map[string]string{
		`"abc"`: `"abc"`,
		// Stored before the quotes were kept.
		"abc": `"abc"`,
		// A weak validator never satisfies If-Match, whole or with the
		// closing quote lost to the old trim.
		`W/"abc"`: "",
		`W/"abc`:  "",
		"":        "",
	} {
		if got := IfMatch(stored); got != want {
			t.Errorf("IfMatch(%q) = %q, want %q", stored, got, want)
		}
	}

	var seen http.Header
	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Clone()
		w.WriteHeader(http.StatusNoContent)
	})
	if _, err := c.Put(context.Background(), "/cal/a/x.ics", "BEGIN:VCALENDAR", `W/"abc"`, false); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if _, sent := seen["If-Match"]; sent {
		t.Errorf("a weak validator was sent as If-Match: %q", seen.Get("If-Match"))
	}
	if err := c.Delete(context.Background(), "/cal/a/x.ics", "abc"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if seen.Get("If-Match") != `"abc"` {
		t.Errorf("Delete If-Match = %q, want the quoted \"abc\"", seen.Get("If-Match"))
	}
}

func TestPreconditionFailedIsDistinct(t *testing.T) {
	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusPreconditionFailed)
	})

	// A 412 is a conflict, not a generic failure: somebody changed the
	// resource since it was read, and the caller has to re-read and merge
	// rather than retry the same write.
	_, err := c.Put(context.Background(), "/cal/a/x.ics", "data", "old-etag", false)
	if !errors.Is(err, ErrPreconditionFailed) {
		t.Errorf("err = %v, want ErrPreconditionFailed", err)
	}
}

func TestUnauthorizedIsDistinct(t *testing.T) {
	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	})
	// Retrying cannot fix a rejected credential; the user has to fix it.
	if _, err := c.Get(context.Background(), "/cal/a/x.ics"); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("err = %v, want ErrUnauthorized", err)
	}
}

// A 403 refuses one request. Only a 401 says the credentials are bad, and
// only that disconnects an account.
func TestForbiddenIsNotUnauthorized(t *testing.T) {
	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	})
	_, err := c.Get(context.Background(), "/cal/a/x.ics")
	if !errors.Is(err, ErrForbidden) || errors.Is(err, ErrUnauthorized) {
		t.Errorf("err = %v, want ErrForbidden and not ErrUnauthorized", err)
	}
}

func TestDeleteIsIdempotent(t *testing.T) {
	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	// Already gone is the desired end state.
	if err := c.Delete(context.Background(), "/cal/a/x.ics", ""); err != nil {
		t.Errorf("Delete on a missing resource = %v, want nil", err)
	}
}

func TestSyncCollectionReportsDeletions(t *testing.T) {
	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusMultiStatus)
		fmt.Fprint(w, `<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:">
  <d:response>
    <d:href>/cal/a/kept.ics</d:href>
    <d:propstat><d:status>HTTP/1.1 200 OK</d:status>
      <d:prop><d:getetag>"e1"</d:getetag></d:prop></d:propstat>
  </d:response>
  <d:response>
    <d:href>/cal/a/gone.ics</d:href>
    <d:status>HTTP/1.1 404 Not Found</d:status>
  </d:response>
  <d:sync-token>token-2</d:sync-token>
</d:multistatus>`)
	})

	res, err := c.SyncCollection(context.Background(), "/cal/a/", "token-1")
	if err != nil {
		t.Fatalf("SyncCollection: %v", err)
	}

	if len(res.Changed) != 1 || res.Changed[0].ETag != `"e1"` {
		t.Errorf("changed = %+v, want one object with the quoted etag \"e1\"", res.Changed)
	}
	// This is why sync-collection is preferred over an ETag listing: a
	// deletion is announced explicitly rather than inferred from absence.
	if len(res.Deleted) != 1 || res.Deleted[0] != "/cal/a/gone.ics" {
		t.Errorf("deleted = %v, want the removed href", res.Deleted)
	}
	if res.NextToken != "token-2" {
		t.Errorf("next token = %q, want token-2", res.NextToken)
	}
}

func TestListObjectETagsSkipsTheCollectionItself(t *testing.T) {
	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusMultiStatus)
		fmt.Fprint(w, `<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:">
  <d:response><d:href>/cal/a/</d:href>
    <d:propstat><d:status>HTTP/1.1 200 OK</d:status><d:prop></d:prop></d:propstat></d:response>
  <d:response><d:href>/cal/a/one.ics</d:href>
    <d:propstat><d:status>HTTP/1.1 200 OK</d:status>
      <d:prop><d:getetag>"e1"</d:getetag></d:prop></d:propstat></d:response>
</d:multistatus>`)
	})

	objects, err := c.ListObjectETags(context.Background(), "/cal/a/")
	if err != nil {
		t.Fatalf("ListObjectETags: %v", err)
	}
	// The collection appears in its own Depth: 1 listing and is not an object.
	if len(objects) != 1 || objects[0].Href != "/cal/a/one.ics" {
		t.Errorf("objects = %+v, want only the calendar object", objects)
	}
}

func TestMultiGetReturnsCalendarData(t *testing.T) {
	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusMultiStatus)
		fmt.Fprint(w, `<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">
  <d:response><d:href>/cal/a/one.ics</d:href>
    <d:propstat><d:status>HTTP/1.1 200 OK</d:status><d:prop>
      <d:getetag>"e1"</d:getetag>
      <c:calendar-data>BEGIN:VCALENDAR
END:VCALENDAR</c:calendar-data>
    </d:prop></d:propstat></d:response>
</d:multistatus>`)
	})

	objects, err := c.MultiGet(context.Background(), "/cal/a/", []string{"/cal/a/one.ics"})
	if err != nil {
		t.Fatalf("MultiGet: %v", err)
	}
	if len(objects) != 1 {
		t.Fatalf("got %d objects, want 1", len(objects))
	}
	if !strings.Contains(objects[0].Data, "BEGIN:VCALENDAR") {
		t.Errorf("calendar data = %q", objects[0].Data)
	}
}

func TestMultiGetWithNoHrefsMakesNoRequest(t *testing.T) {
	var called bool
	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusMultiStatus)
	})

	if _, err := c.MultiGet(context.Background(), "/cal/a/", nil); err != nil {
		t.Fatalf("MultiGet: %v", err)
	}
	if called {
		t.Error("an empty multiget still sent a request")
	}
}

// TestAgainstRealServer runs the whole cycle against a live CalDAV server,
// which is the only way to know the requests are actually well formed.
func TestAgainstRealServer(t *testing.T) {
	c := liveClient(t)
	ctx := context.Background()

	principal, err := c.Principal(ctx)
	if err != nil {
		t.Fatalf("Principal: %v", err)
	}
	home, err := c.CalendarHome(ctx, principal)
	if err != nil {
		t.Fatalf("CalendarHome: %v", err)
	}
	calendars, err := c.ListCalendars(ctx, home)
	if err != nil {
		t.Fatalf("ListCalendars: %v", err)
	}
	if len(calendars) == 0 {
		t.Skip("the test server exposes no calendars")
	}
	cal := calendars[0]

	href := strings.TrimSuffix(cal.Href, "/") + "/upkeepd-test.ics"
	body := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Upkeepd//Test//EN\r\n" +
		"BEGIN:VEVENT\r\nUID:upkeepd-test@example\r\nDTSTAMP:20260901T120000Z\r\n" +
		"DTSTART:20261006T070000Z\r\nDTEND:20261006T073000Z\r\nSUMMARY:Bins out\r\n" +
		"END:VEVENT\r\nEND:VCALENDAR\r\n"

	if _, err := c.Put(ctx, href, body, "", true); err != nil {
		t.Fatalf("Put: %v", err)
	}
	t.Cleanup(func() { c.Delete(context.Background(), href, "") })

	got, err := c.Get(ctx, href)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !strings.Contains(got.Data, "Bins out") {
		t.Errorf("round trip lost the summary: %q", got.Data)
	}
	if got.ETag == "" {
		t.Error("the server returned no ETag, so conditional writes are impossible")
	}

	objects, err := c.ListObjectETags(ctx, cal.Href)
	if err != nil {
		t.Fatalf("ListObjectETags: %v", err)
	}
	var found bool
	for _, o := range objects {
		if strings.HasSuffix(o.Href, "upkeepd-test.ics") {
			found = true
		}
	}
	if !found {
		t.Error("the written object did not appear in the collection listing")
	}

	// A stale ETag must be refused rather than silently overwriting.
	if _, err := c.Put(ctx, href, body, "definitely-not-the-current-etag", false); !errors.Is(err, ErrPreconditionFailed) {
		t.Errorf("stale conditional write err = %v, want ErrPreconditionFailed", err)
	}

	// The current one, exactly as read, must be accepted for an update and
	// for a delete. Sent without its quotes, a real server refuses both.
	updated, err := c.Put(ctx, href, strings.Replace(body, "Bins out", "Bins in", 1), got.ETag, false)
	if err != nil {
		t.Fatalf("update with the ETag just read: %v", err)
	}
	if updated == "" {
		if got, err = c.Get(ctx, href); err != nil {
			t.Fatalf("Get after update: %v", err)
		}
		updated = got.ETag
	}
	if err := c.Delete(ctx, href, updated); err != nil {
		t.Fatalf("Delete with the current ETag: %v", err)
	}
	if _, err := c.Get(ctx, href); !errors.Is(err, ErrNotFound) {
		t.Errorf("after delete, Get = %v, want ErrNotFound", err)
	}
}

func TestTimeoutIsBounded(t *testing.T) {
	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(50 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	// A server that stops responding must not hold a worker indefinitely.
	if _, err := c.Get(ctx, "/cal/a/x.ics"); err == nil {
		t.Error("a request outlived its context")
	}
}

// A completion made on the server has to survive the round trip Upkeepd's pull
// actually performs: sync-collection returns ETags only, so the body comes back
// through a multiget, and the completion lives inside that body.
func TestCompletionSurvivesTheSyncRoundTrip(t *testing.T) {
	c := liveClient(t)
	ctx := context.Background()

	principal, err := c.Principal(ctx)
	if err != nil {
		t.Fatalf("Principal: %v", err)
	}
	home, err := c.CalendarHome(ctx, principal)
	if err != nil {
		t.Fatalf("CalendarHome: %v", err)
	}
	calendars, err := c.ListCalendars(ctx, home)
	if err != nil {
		t.Fatalf("ListCalendars: %v", err)
	}
	if len(calendars) == 0 {
		t.Skip("the test server exposes no calendars")
	}
	cal := calendars[0]

	const occurrenceID = "3f2b1c9e-1111-2222-3333-444455556666"
	href := strings.TrimSuffix(cal.Href, "/") + "/upkeepd-completion.ics"
	body := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Upkeepd//Test//EN\r\n" +
		"BEGIN:VEVENT\r\nUID:" + occurrenceID + "@upkeepd\r\n" +
		"DTSTAMP:20260901T120000Z\r\nDTSTART:20261006T070000Z\r\n" +
		"DTEND:20261006T073000Z\r\nSUMMARY:Bins out\r\n" +
		"STATUS:CONFIRMED\r\nX-UPKEEPD-COMPLETED:TRUE\r\n" +
		"END:VEVENT\r\nEND:VCALENDAR\r\n"

	if _, err := c.Put(ctx, href, body, "", true); err != nil {
		t.Fatalf("Put: %v", err)
	}
	t.Cleanup(func() { c.Delete(context.Background(), href, "") })

	// A first sync with no token reports every object as changed, carrying an
	// ETag and no body, which is why the multiget below is not optional.
	sync, err := c.SyncCollection(ctx, cal.Href, "")
	if err != nil {
		t.Fatalf("SyncCollection: %v", err)
	}
	var found bool
	for _, obj := range sync.Changed {
		if !strings.HasSuffix(obj.Href, "upkeepd-completion.ics") {
			continue
		}
		found = true
		if strings.TrimSpace(obj.Data) != "" {
			t.Error("sync-collection returned a body, so the multiget would be redundant")
		}
	}
	if !found {
		t.Fatalf("the new object was not reported as changed: %+v", sync.Changed)
	}

	objects, err := c.MultiGet(ctx, cal.Href, []string{href})
	if err != nil {
		t.Fatalf("MultiGet: %v", err)
	}
	if len(objects) != 1 {
		t.Fatalf("MultiGet returned %d objects, want 1", len(objects))
	}

	parsed := ics.Parse(objects[0].Data)
	if got := ics.OccurrenceID(parsed.UID); got != occurrenceID {
		t.Errorf("occurrence = %q, want %q", got, occurrenceID)
	}
	if !parsed.Completed {
		t.Error("the completion did not survive the round trip")
	}
	if parsed.Cancelled {
		t.Error("a completed event reads as cancelled")
	}
}

// credentialSink is a server that must never be sent the password.
func credentialSink(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, _, ok := r.BasicAuth(); ok {
			t.Errorf("%s %s reached another origin with the credentials", r.Method, r.URL)
		}
		w.WriteHeader(http.StatusMultiStatus)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestForeignHrefIsNotRequested(t *testing.T) {
	foreign := credentialSink(t)

	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusMultiStatus)
		fmt.Fprintf(w, `<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:">
  <d:response><d:href>/</d:href><d:propstat>
    <d:prop><d:current-user-principal><d:href>%s/principals/u/</d:href></d:current-user-principal></d:prop>
    <d:status>HTTP/1.1 200 OK</d:status>
  </d:propstat></d:response>
</d:multistatus>`, foreign.URL)
	})

	principal, err := c.Principal(context.Background())
	if err != nil {
		t.Fatalf("Principal: %v", err)
	}
	// Both stubs are on 127.0.0.1, so only the port tells them apart.
	if _, err := c.CalendarHome(context.Background(), principal); !errors.Is(err, ErrForeignOrigin) {
		t.Fatalf("CalendarHome on another origin = %v, want ErrForeignOrigin", err)
	}
	if _, err := c.Get(context.Background(), foreign.URL+"/cal/event.ics"); !errors.Is(err, ErrForeignOrigin) {
		t.Fatalf("Get on another origin = %v, want ErrForeignOrigin", err)
	}
}

func TestRedirectToAnotherPortIsRefused(t *testing.T) {
	foreign := credentialSink(t)

	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, foreign.URL+r.URL.Path, http.StatusTemporaryRedirect)
	})

	if _, err := c.Principal(context.Background()); !errors.Is(err, ErrForeignOrigin) {
		t.Fatalf("Principal behind a redirect to another port = %v, want ErrForeignOrigin", err)
	}
}

func TestRedirectWithinTheOriginIsFollowed(t *testing.T) {
	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/caldav" {
			http.Redirect(w, r, "/dav/", http.StatusTemporaryRedirect)
			return
		}
		if _, _, ok := r.BasicAuth(); !ok || r.URL.Path != "/dav/" {
			t.Errorf("%s %s, authenticated = %v", r.Method, r.URL.Path, ok)
		}
		w.WriteHeader(http.StatusMultiStatus)
		fmt.Fprint(w, `<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:">
  <d:response><d:href>/dav/</d:href><d:propstat>
    <d:prop><d:current-user-principal><d:href>/dav/principals/u/</d:href></d:current-user-principal></d:prop>
    <d:status>HTTP/1.1 200 OK</d:status>
  </d:propstat></d:response>
</d:multistatus>`)
	})
	c.base.Path = "/.well-known/caldav"

	principal, err := c.Principal(context.Background())
	if err != nil || principal != "/dav/principals/u/" {
		t.Fatalf("Principal = %q, %v", principal, err)
	}
}

// iCloud answers discovery on one host and names a per-account host as the
// calendar home.
func TestForHomeBindsToTheHomeOrigin(t *testing.T) {
	var homeRequests int
	home := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		homeRequests++
		if _, _, ok := r.BasicAuth(); !ok {
			t.Error("the home origin was asked without credentials")
		}
		w.WriteHeader(http.StatusMultiStatus)
		fmt.Fprint(w, `<?xml version="1.0"?><d:multistatus xmlns:d="DAV:"/>`)
	}))
	t.Cleanup(home.Close)

	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("%s %s reached the discovery origin", r.Method, r.URL)
	})

	same, err := c.ForHome("/calendars/u/")
	if err != nil || same != c {
		t.Fatalf("ForHome on the same origin = %p, %v, want the same client", same, err)
	}

	moved, err := c.ForHome(home.URL + "/calendars/u/")
	if err != nil {
		t.Fatalf("ForHome: %v", err)
	}
	if _, err := moved.ListCalendars(context.Background(), home.URL+"/calendars/u/"); err != nil {
		t.Fatalf("ListCalendars at the home: %v", err)
	}
	if homeRequests != 1 {
		t.Fatalf("home requests = %d, want 1", homeRequests)
	}
	// Bound to the home now, and to nothing else: not even the origin that
	// named it.
	if _, err := moved.Get(context.Background(), c.base.String()+"/x.ics"); !errors.Is(err, ErrForeignOrigin) {
		t.Fatalf("Get back on the discovery origin = %v, want ErrForeignOrigin", err)
	}
}

func TestForHomeRefusesADowngrade(t *testing.T) {
	c, err := New(Config{ServerURL: "https://dav.example.com/", Username: "u", Password: "p"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := c.ForHome("http://home.example.com/calendars/u/"); !errors.Is(err, ErrForeignOrigin) {
		t.Fatalf("ForHome from https to http = %v, want ErrForeignOrigin", err)
	}
}
