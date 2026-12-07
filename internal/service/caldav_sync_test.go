package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/MysticRyuujin/upkeepd/internal/calendar/caldav"
	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/notify"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// liveCalDAV connects the fixture's household to the real server that
// TEST_CALDAV_URL names, and returns a second client for looking at what the
// sync left there.
func liveCalDAV(t *testing.T, f *fixture) (*CalDAV, dbgen.CalendarAccount, *caldav.Client) {
	t.Helper()
	base := os.Getenv("TEST_CALDAV_URL")
	if base == "" {
		t.Skip("TEST_CALDAV_URL not set")
	}
	user, password := os.Getenv("TEST_CALDAV_USER"), os.Getenv("TEST_CALDAV_PASSWORD")
	if user == "" {
		user, password = "upkeepd", "upkeepd"
	}

	c := caldavForTest(t, f, true)
	account, err := c.Connect(context.Background(), ConnectInput{
		HouseholdID: f.household, UserID: f.user,
		ServerURL: base, Username: user, Password: password, AllowPrivate: true,
	})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	raw, err := caldav.New(caldav.Config{
		ServerURL: base, Username: user, Password: password,
		PlainHTTPClient: notify.NewPrivateOnlyClient(45 * time.Second).HTTPClient(),
	})
	if err != nil {
		t.Fatalf("caldav.New: %v", err)
	}
	t.Cleanup(func() {
		for _, m := range caldavMappings(t, f, account.ID) {
			_ = raw.Delete(context.Background(), m.ExternalID, "")
		}
	})
	return c, account, raw
}

func caldavMappings(t *testing.T, f *fixture, accountID uuid.UUID) []dbgen.ExternalEvent {
	t.Helper()
	ctx := context.Background()
	var out []dbgen.ExternalEvent
	if err := f.db.InHousehold(ctx, f.household, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx,
			`SELECT * FROM external_events WHERE household_id = $1 AND account_id = $2
			 ORDER BY created_at`, f.household, accountID)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, pgx.RowToStructByName[dbgen.ExternalEvent])
		return err
	}); err != nil {
		t.Fatalf("read mappings: %v", err)
	}
	return out
}

func (f *fixture) oneTimeTask(t *testing.T, title string) dbgen.Task {
	t.Helper()
	task, err := f.tasks.Create(context.Background(), NewTaskInput{
		HouseholdID: f.household,
		Title:       title,
		Schedule: ScheduleInput{
			Kind: domain.KindOneTime, Timezone: "America/Chicago", AllDay: true,
			DueOn: time.Date(2026, 9, 5, 0, 0, 0, 0, time.UTC),
		},
	})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	return task
}

func (f *fixture) retitle(t *testing.T, taskID uuid.UUID, title string) {
	t.Helper()
	ctx := context.Background()
	if err := f.db.InHousehold(ctx, f.household, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE tasks SET title = $2 WHERE id = $1`, taskID, title)
		return err
	}); err != nil {
		t.Fatalf("retitle the task: %v", err)
	}
}

func mustSync(t *testing.T, c *CalDAV, account dbgen.CalendarAccount) SyncResult {
	t.Helper()
	res, err := c.Sync(context.Background(), discardLog(), account, false)
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	return res
}

// The whole life of one object on a real server: created, updated, updated
// again after somebody edited it there, and deleted. A real server compares
// If-Match with the quoted entity tag, so every write after the first is
// refused when the tag is sent bare.
func TestCalDAVUpdatesAndDeletesOnARealServer(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	c, account, raw := liveCalDAV(t, f)
	task := f.oneTimeTask(t, "Test the sump pump")

	if res := mustSync(t, c, account); res.Created != 1 {
		t.Fatalf("first sync Created = %d, want 1", res.Created)
	}
	mappings := caldavMappings(t, f, account.ID)
	if len(mappings) != 1 {
		t.Fatalf("mappings after the first sync = %d, want 1", len(mappings))
	}
	href := mappings[0].ExternalID
	written, err := raw.Get(ctx, href)
	if err != nil {
		t.Fatalf("the object is not on the server: %v", err)
	}
	if strings.Contains(written.Data, "METHOD") {
		t.Errorf("the stored object carries METHOD:\n%s", written.Data)
	}

	if res := mustSync(t, c, account); res.Created+res.Updated != 0 {
		t.Fatalf("sync with no change wrote %d objects, want 0", res.Created+res.Updated)
	}
	f.retitle(t, task.ID, "Test the sump pump twice")
	if res := mustSync(t, c, account); res.Updated != 1 {
		t.Fatalf("sync after a change Updated = %d, want 1: the server refused the update", res.Updated)
	}

	// Somebody edits the event in their calendar. The pull has to take the
	// new validator, or this object is never written again.
	current, err := raw.Get(ctx, href)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	edited := strings.Replace(current.Data, "Test the sump pump twice", "Edited on the server", 1)
	if _, err := raw.Put(ctx, href, edited, current.ETag, false); err != nil {
		t.Fatalf("edit on the server: %v", err)
	}
	if res := mustSync(t, c, account); res.Updated != 1 {
		t.Fatalf("sync after a server edit Updated = %d, want 1", res.Updated)
	}
	if current, err = raw.Get(ctx, href); err != nil || !strings.Contains(current.Data, "Test the sump pump twice") {
		t.Fatalf("the object was not written again after a server edit: %v\n%s", err, current.Data)
	}
	if res := mustSync(t, c, account); res.Created+res.Updated != 0 {
		t.Fatalf("sync after the correction wrote %d objects, want 0", res.Created+res.Updated)
	}

	open := f.unresolved(t, task.ID)
	if len(open) != 1 {
		t.Fatalf("open occurrences = %d, want 1", len(open))
	}
	if _, err := f.tasks.Skip(ctx, f.household, open[0].ID, ""); err != nil {
		t.Fatalf("Skip: %v", err)
	}
	if res := mustSync(t, c, account); res.Deleted != 1 {
		t.Fatalf("sync after a skip Deleted = %d, want 1", res.Deleted)
	}
	if _, err := raw.Get(ctx, href); !errors.Is(err, caldav.ErrNotFound) {
		t.Fatalf("after the skip, Get = %v, want ErrNotFound", err)
	}
}

// Every way a chore stops being due has to take its object out of the
// calendar, and the next sync must not put it back: the occurrence is still
// read by the push for a month after it closes.
func TestCalDAVRetiredObjectsAreRemovedAndStayRemoved(t *testing.T) {
	archive := func(t *testing.T, f *fixture, task dbgen.Task) {
		ctx := context.Background()
		if err := f.db.InHousehold(ctx, f.household, func(tx pgx.Tx) error {
			q := dbgen.New(tx)
			archived, err := q.UpdateTask(ctx, dbgen.UpdateTaskParams{
				HouseholdID: f.household, ID: task.ID, Title: task.Title,
				ArchivedAt: pgtype.Timestamptz{Time: f.clock.Now(), Valid: true},
			})
			if err != nil {
				return err
			}
			return f.tasks.ApplyArchive(ctx, q, f.household, archived, false)
		}); err != nil {
			t.Fatalf("archive: %v", err)
		}
	}

	for name, retire := range map[string]func(*testing.T, *fixture, dbgen.Task){
		"skip": func(t *testing.T, f *fixture, task dbgen.Task) {
			if _, err := f.tasks.Skip(context.Background(), f.household, f.unresolved(t, task.ID)[0].ID, ""); err != nil {
				t.Fatalf("Skip: %v", err)
			}
		},
		"reschedule": func(t *testing.T, f *fixture, task dbgen.Task) {
			if err := f.tasks.Reschedule(context.Background(), f.household, task.ID, ScheduleInput{
				Kind: domain.KindOneTime, Timezone: "America/Chicago", AllDay: true,
				DueOn: time.Date(2026, 9, 12, 0, 0, 0, 0, time.UTC),
			}); err != nil {
				t.Fatalf("Reschedule: %v", err)
			}
		},
		"archive": archive,
		"task delete": func(t *testing.T, f *fixture, task dbgen.Task) {
			if err := f.tasks.Delete(context.Background(), f.household, task.ID, nil); err != nil {
				t.Fatalf("Delete: %v", err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			ctx := context.Background()
			c, account, raw := liveCalDAV(t, f)
			task := f.oneTimeTask(t, "Clean the gutters")

			mustSync(t, c, account)
			mappings := caldavMappings(t, f, account.ID)
			if len(mappings) != 1 {
				t.Fatalf("mappings after the first sync = %d, want 1", len(mappings))
			}
			href := mappings[0].ExternalID
			if _, err := raw.Get(ctx, href); err != nil {
				t.Fatalf("the object is not on the server: %v", err)
			}

			retire(t, f, task)

			for pass := 1; pass <= 2; pass++ {
				mustSync(t, c, account)
				if _, err := raw.Get(ctx, href); !errors.Is(err, caldav.ErrNotFound) {
					t.Fatalf("sync %d after the change: Get = %v, want ErrNotFound", pass, err)
				}
				for _, m := range caldavMappings(t, f, account.ID) {
					if m.ExternalID == href {
						t.Fatalf("sync %d after the change: the mapping is still there", pass)
					}
				}
			}
		})
	}
}

// A completed chore keeps its object, marked done. Deleting the task takes
// that one out too, although the cascade leaves no occurrence to find it by.
func TestCalDAVCompletedObjectIsKeptUntilItsTaskIsDeleted(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	c, account, raw := liveCalDAV(t, f)
	task := f.oneTimeTask(t, "Descale the kettle")

	mustSync(t, c, account)
	href := caldavMappings(t, f, account.ID)[0].ExternalID

	if _, err := f.tasks.Complete(ctx, CompleteInput{
		HouseholdID: f.household, OccurrenceID: f.unresolved(t, task.ID)[0].ID,
		Source: dbgen.CompletionSourceWeb, ActorUserID: &f.user,
	}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	for pass := 1; pass <= 2; pass++ {
		f.retitle(t, task.ID, fmt.Sprintf("Test the sump pump, pass %d", pass))
		mustSync(t, c, account)
		kept, err := raw.Get(ctx, href)
		if err != nil {
			t.Fatalf("sync %d after the completion: the object is gone: %v", pass, err)
		}
		if !strings.Contains(kept.Data, "X-UPKEEPD-COMPLETED:TRUE") {
			t.Fatalf("sync %d after the completion: the object is not marked done:\n%s", pass, kept.Data)
		}
	}

	if err := f.tasks.Delete(ctx, f.household, task.ID, nil); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	mustSync(t, c, account)
	if _, err := raw.Get(ctx, href); !errors.Is(err, caldav.ErrNotFound) {
		t.Fatalf("after the task was deleted, Get = %v, want ErrNotFound", err)
	}
}

// fakeObject makes the fake server answer for one stored object: a GET gives
// getETag, and a PUT gives putETag, each left out when empty.
type fakeObject struct {
	getETag, putETag string
	lastPut          http.Header
}

func (o *fakeObject) handle(w http.ResponseWriter, r *http.Request) bool {
	switch r.Method {
	case http.MethodGet:
		if o.getETag != "" {
			w.Header().Set("ETag", o.getETag)
		}
		w.WriteHeader(http.StatusOK)
	case http.MethodPut:
		o.lastPut = r.Header.Clone()
		if o.putETag != "" {
			w.Header().Set("ETag", o.putETag)
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		return false
	}
	return true
}

func fakeCalDAVAccount(t *testing.T, f *fixture) (*CalDAV, *fakeCalDAV, dbgen.CalendarAccount) {
	t.Helper()
	server := newFakeCalDAV(t)
	c := caldavForTest(t, f, true)
	account, err := c.Connect(context.Background(), ConnectInput{
		HouseholdID: f.household, UserID: f.user,
		ServerURL: server.srv.URL + "/", Username: "u", Password: "p", AllowPrivate: true,
	})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	return c, server, account
}

// setStoredETag also clears the payload hash, so the next sync writes.
func (f *fixture) setStoredETag(t *testing.T, accountID uuid.UUID, etag *string) {
	t.Helper()
	ctx := context.Background()
	if err := f.db.InHousehold(ctx, f.household, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			`UPDATE external_events SET etag = $2, payload_hash = NULL WHERE account_id = $1`, accountID, etag)
		return err
	}); err != nil {
		t.Fatalf("set the stored etag: %v", err)
	}
}

func TestCalDAVSendsAStoredETagTheServerCanMatch(t *testing.T) {
	f := newFixture(t)
	c, server, account := fakeCalDAVAccount(t, f)
	f.oneTimeTask(t, "Test the sump pump")

	object := &fakeObject{putETag: `"v1"`}
	server.handle = object.handle
	mustSync(t, c, account)
	if got := caldavMappings(t, f, account.ID)[0].Etag; got == nil || *got != `"v1"` {
		t.Fatalf("stored etag = %v, want the quoted \"v1\" as the server sent it", got)
	}

	str := func(s string) *string { return &s }
	for name, tc := range map[string]struct {
		stored    *string
		getETag   string
		wantMatch string
		wantRead  bool
	}{
		"as the server sent it":            {str(`"v1"`), "", `"v1"`, false},
		"bare, from before the quotes":     {str("v1"), "", `"v1"`, false},
		"weak, cut by the old trim":        {str(`W/"v1`), `"current"`, `"current"`, true},
		"none stored":                      {nil, `"current"`, `"current"`, true},
		"none stored, server is weak only": {nil, `W/"current"`, "", true},
	} {
		t.Run(name, func(t *testing.T) {
			f.setStoredETag(t, account.ID, tc.stored)
			object.getETag = tc.getETag
			before := len(server.written(http.MethodGet))

			if res := mustSync(t, c, account); res.Updated != 1 {
				t.Fatalf("Updated = %d, want 1", res.Updated)
			}
			if got := object.lastPut.Get("If-Match"); got != tc.wantMatch {
				t.Errorf("If-Match = %q, want %q", got, tc.wantMatch)
			}
			if got := object.lastPut.Get("If-None-Match"); got != "" {
				t.Errorf("an update sent If-None-Match: %q", got)
			}
			if read := len(server.written(http.MethodGet)) > before; read != tc.wantRead {
				t.Errorf("read the current validator first = %v, want %v", read, tc.wantRead)
			}
		})
	}
}

// A server may answer a PUT with no ETag. The validator is then read back,
// and the mapping is not left with the one the write has just replaced.
func TestCalDAVReadsBackTheETagAPutDidNotReturn(t *testing.T) {
	f := newFixture(t)
	c, server, account := fakeCalDAVAccount(t, f)
	task := f.oneTimeTask(t, "Test the sump pump")

	object := &fakeObject{getETag: `"read-back"`}
	server.handle = object.handle
	for pass := 1; pass <= 2; pass++ {
		f.retitle(t, task.ID, fmt.Sprintf("Test the sump pump, pass %d", pass))
		mustSync(t, c, account)
		if got := caldavMappings(t, f, account.ID)[0].Etag; got == nil || *got != `"read-back"` {
			t.Fatalf("sync %d: stored etag = %v, want the one read back", pass, got)
		}
	}
	if got := object.lastPut.Get("If-Match"); got != `"read-back"` {
		t.Errorf("the update sent If-Match %q, want the validator read back", got)
	}
}

// An object that is already there when Upkeepd creates it is one whose first
// write was not recorded. It is adopted, not refused on every sync after.
func TestCalDAVAdoptsAnObjectItAlreadyWrote(t *testing.T) {
	f := newFixture(t)
	c, server, account := fakeCalDAVAccount(t, f)
	f.oneTimeTask(t, "Test the sump pump")

	object := &fakeObject{getETag: `"there"`, putETag: `"next"`}
	server.handle = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPut && r.Header.Get("If-None-Match") == "*" {
			w.WriteHeader(http.StatusPreconditionFailed)
			return true
		}
		return object.handle(w, r)
	}

	mustSync(t, c, account)
	mappings := caldavMappings(t, f, account.ID)
	if len(mappings) != 1 || mappings[0].Etag == nil || *mappings[0].Etag != `"there"` {
		t.Fatalf("mappings after a refused create = %+v, want the object adopted", mappings)
	}
	if res := mustSync(t, c, account); res.Updated != 1 {
		t.Fatalf("Updated = %d, want the adopted object written", res.Updated)
	}
	if got := object.lastPut.Get("If-Match"); got != `"there"` {
		t.Errorf("If-Match = %q, want the adopted validator", got)
	}
}

// An object is written when its content changes, when the server reports
// another validator for it, when the server reports it deleted, and when the
// mapping has no hash yet. No other sync sends a PUT.
func TestCalDAVWritesOnlyWhatChanged(t *testing.T) {
	f := newFixture(t)
	c, server, account := fakeCalDAVAccount(t, f)
	task := f.oneTimeTask(t, "Test the sump pump")

	// report is the one response of the next sync-collection report.
	var report string
	putStatus := http.StatusNoContent
	putETag := `"v1"`
	server.handle = func(w http.ResponseWriter, r *http.Request) bool {
		switch r.Method {
		case "REPORT":
			w.WriteHeader(http.StatusMultiStatus)
			fmt.Fprintf(w, `<?xml version="1.0"?><d:multistatus xmlns:d="DAV:">%s</d:multistatus>`, report)
		case http.MethodPut:
			if putStatus == http.StatusNoContent {
				w.Header().Set("ETag", putETag)
			}
			w.WriteHeader(putStatus)
		default:
			return false
		}
		return true
	}
	puts := func() int { return len(server.written(http.MethodPut)) }
	syncPuts := func() int {
		t.Helper()
		before := puts()
		mustSync(t, c, account)
		return puts() - before
	}

	if got := syncPuts(); got != 1 {
		t.Fatalf("first sync sent %d PUT requests, want 1", got)
	}
	href := caldavMappings(t, f, account.ID)[0].ExternalID
	if got := syncPuts(); got != 0 {
		t.Fatalf("sync with no change sent %d PUT requests, want 0", got)
	}

	f.retitle(t, task.ID, "Test the sump pump twice")
	putETag = `"v2"`
	if got := syncPuts(); got != 1 {
		t.Fatalf("sync after a change sent %d PUT requests, want 1", got)
	}
	if got := syncPuts(); got != 0 {
		t.Fatalf("sync after the change was written sent %d PUT requests, want 0", got)
	}

	// The server lists the validator Upkeepd stored: its own write.
	listed := func(etag string) string {
		return fmt.Sprintf(`<d:response><d:href>%s</d:href><d:propstat>
<d:status>HTTP/1.1 200 OK</d:status><d:prop><d:getetag>%s</d:getetag></d:prop></d:propstat></d:response>`,
			href, etag)
	}
	report = listed(`"v2"`)
	if got := syncPuts(); got != 0 {
		t.Fatalf("sync that lists its own write sent %d PUT requests, want 0", got)
	}

	// Somebody edits the object on the server.
	report = listed(`"edited"`)
	putETag = `"v3"`
	if got := syncPuts(); got != 1 {
		t.Fatalf("sync after a server edit sent %d PUT requests, want 1", got)
	}
	writes := server.written(http.MethodPut)
	if last := writes[len(writes)-1]; !strings.HasSuffix(last, `if-match="edited"`) {
		t.Errorf("the correction was sent as %q, want If-Match \"edited\"", last)
	}
	report = ""
	if got := syncPuts(); got != 0 {
		t.Fatalf("sync after the correction sent %d PUT requests, want 0", got)
	}

	// Somebody deletes the object on the server.
	report = fmt.Sprintf(`<d:response><d:href>%s</d:href><d:status>HTTP/1.1 404 Not Found</d:status></d:response>`, href)
	if got := syncPuts(); got != 1 {
		t.Fatalf("sync after a server deletion sent %d PUT requests, want 1", got)
	}
	report = ""
	if got := syncPuts(); got != 0 {
		t.Fatalf("sync after the object was written again sent %d PUT requests, want 0", got)
	}

	// A write that fails is sent again.
	f.retitle(t, task.ID, "Test the sump pump three times")
	putStatus = http.StatusInternalServerError
	if got := syncPuts(); got != 1 {
		t.Fatalf("sync with a failing server sent %d PUT requests, want 1", got)
	}
	putStatus = http.StatusNoContent
	if got := syncPuts(); got != 1 {
		t.Fatalf("sync after a failed write sent %d PUT requests, want 1", got)
	}

	// A mapping from before the hash was stored is written once.
	stored := `"v3"`
	f.setStoredETag(t, account.ID, &stored)
	if got := syncPuts(); got != 1 {
		t.Fatalf("sync of a mapping with no hash sent %d PUT requests, want 1", got)
	}
	if got := syncPuts(); got != 0 {
		t.Fatalf("second sync of that mapping sent %d PUT requests, want 0", got)
	}
}

func TestCalDAVOnlyARejectedCredentialDisconnects(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	c, server, account := fakeCalDAVAccount(t, f)
	f.oneTimeTask(t, "Test the sump pump")

	disconnected := func() bool {
		var row dbgen.CalendarAccount
		if err := f.db.InHousehold(ctx, f.household, func(tx pgx.Tx) error {
			var err error
			row, err = dbgen.New(tx).GetCalendarAccount(ctx, dbgen.GetCalendarAccountParams{
				HouseholdID: f.household, ID: account.ID,
			})
			return err
		}); err != nil {
			t.Fatalf("read the account: %v", err)
		}
		return row.DisconnectedAt.Valid
	}
	status := http.StatusForbidden
	server.handle = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPut {
			return false
		}
		w.WriteHeader(status)
		return true
	}

	if _, err := c.Sync(ctx, discardLog(), account, false); err != nil {
		t.Fatalf("sync with a 403 on one object = %v, want nil", err)
	}
	if disconnected() {
		t.Fatal("a 403 on one object disconnected the account")
	}

	status = http.StatusUnauthorized
	if _, err := c.Sync(ctx, discardLog(), account, false); !errors.Is(err, ErrAccountDisconnected) {
		t.Fatalf("sync with a 401 = %v, want ErrAccountDisconnected", err)
	}
	if !disconnected() {
		t.Fatal("a 401 did not disconnect the account")
	}
}

// One object that cannot be read holds the sync token, so the job retries.
// On the job's last attempt the change is dropped and the token moves, or
// that object would stop every later sync of the account.
func TestCalDAVGivesUpOnAChangeOnTheLastAttempt(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	c, server, account := fakeCalDAVAccount(t, f)

	server.handle = func(w http.ResponseWriter, r *http.Request) bool {
		switch r.Method {
		case "REPORT":
			w.WriteHeader(http.StatusMultiStatus)
			fmt.Fprint(w, `<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:">
  <d:response><d:href>/cal/chores/broken.ics</d:href>
    <d:propstat><d:status>HTTP/1.1 200 OK</d:status>
      <d:prop><d:getetag>"e1"</d:getetag></d:prop></d:propstat></d:response>
  <d:sync-token>token-2</d:sync-token>
</d:multistatus>`)
		case http.MethodGet:
			w.WriteHeader(http.StatusInternalServerError)
		default:
			return false
		}
		return true
	}
	token := func() string {
		var cursor dbgen.SyncCursor
		err := f.db.InHousehold(ctx, f.household, func(tx pgx.Tx) error {
			var err error
			cursor, err = dbgen.New(tx).GetSyncCursor(ctx, dbgen.GetSyncCursorParams{
				AccountID: account.ID, CalendarID: "/cal/chores/",
			})
			return err
		})
		if errors.Is(err, pgx.ErrNoRows) || cursor.SyncToken == nil {
			return ""
		}
		if err != nil {
			t.Fatalf("read the cursor: %v", err)
		}
		return *cursor.SyncToken
	}

	if _, err := c.Sync(ctx, discardLog(), account, false); err == nil {
		t.Fatal("a sync that could not apply a change reported success")
	}
	if got := token(); got != "" {
		t.Fatalf("sync token = %q, want none stored while the change is retried", got)
	}

	if _, err := c.Sync(ctx, discardLog(), account, true); err != nil {
		t.Fatalf("sync on the last attempt = %v, want nil", err)
	}
	if got := token(); got != "token-2" {
		t.Fatalf("sync token = %q, want token-2", got)
	}
}
