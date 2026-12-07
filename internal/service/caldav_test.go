package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/notify"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// fakeCalDAV answers discovery for one calendar at /cal/chores/ and records
// every write and every GET.
type fakeCalDAV struct {
	srv *httptest.Server

	mu     sync.Mutex
	writes []string
	// onPut runs before each PUT is answered, onDelete before each DELETE.
	onPut, onDelete func()
	// calendarHref replaces the href of the one calendar in the home.
	calendarHref string
	// handle answers a request in place of the defaults when it returns true.
	handle func(w http.ResponseWriter, r *http.Request) bool
}

func newFakeCalDAV(t *testing.T) *fakeCalDAV {
	t.Helper()
	f := &fakeCalDAV{}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeCalDAV) serve(w http.ResponseWriter, r *http.Request) {
	prop := func(href, inner string) {
		w.WriteHeader(http.StatusMultiStatus)
		fmt.Fprintf(w, `<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">
  <d:response><d:href>%s</d:href><d:propstat><d:prop>%s</d:prop>
    <d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>
</d:multistatus>`, href, inner)
	}

	if r.Method == http.MethodGet {
		f.mu.Lock()
		f.writes = append(f.writes, r.Method+" "+r.URL.Path)
		f.mu.Unlock()
	}

	switch {
	case r.Method == http.MethodPut || r.Method == http.MethodDelete:
		f.mu.Lock()
		f.writes = append(f.writes, r.Method+" "+r.URL.Path+" if-match="+r.Header.Get("If-Match"))
		hook := f.onPut
		if r.Method == http.MethodDelete {
			hook = f.onDelete
		}
		handle := f.handle
		f.mu.Unlock()
		if hook != nil {
			hook()
		}
		if handle != nil && handle(w, r) {
			return
		}
		if r.Method == http.MethodPut {
			w.Header().Set("ETag", `"v1"`)
			w.WriteHeader(http.StatusCreated)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case f.handle != nil && f.handle(w, r):
	case r.Method == "PROPFIND" && r.URL.Path == "/":
		prop("/", `<d:current-user-principal><d:href>/p/</d:href></d:current-user-principal>`)
	case r.Method == "PROPFIND" && r.URL.Path == "/p/":
		prop("/p/", `<c:calendar-home-set><d:href>/cal/</d:href></c:calendar-home-set>`)
	case r.Method == "PROPFIND" && r.URL.Path == "/cal/":
		href := "/cal/chores/"
		if f.calendarHref != "" {
			href = f.calendarHref
		}
		prop(href, `<d:resourcetype><d:collection/><c:calendar/></d:resourcetype>`)
	default:
		// An empty collection, to the sync report and to the listing alike.
		w.WriteHeader(http.StatusMultiStatus)
		fmt.Fprint(w, `<?xml version="1.0"?><d:multistatus xmlns:d="DAV:"/>`)
	}
}

func (f *fakeCalDAV) written(method string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, w := range f.writes {
		if strings.HasPrefix(w, method+" ") {
			out = append(out, w)
		}
	}
	return out
}

func caldavForTest(t *testing.T, f *fixture, allowPrivate bool) *CalDAV {
	t.Helper()
	secret := make([]byte, 32)
	c, err := NewCalDAV(f.db, NewLinks(f.db, f.tasks, f.clock, secret), f.clock, secret,
		"https://upkeepd.test", allowPrivate)
	if err != nil {
		t.Fatalf("NewCalDAV: %v", err)
	}
	return c
}

func TestCalDAVPrivateNetworkNeedsTheInstanceSetting(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	server := newFakeCalDAV(t)

	in := ConnectInput{
		HouseholdID: f.household, UserID: f.user,
		ServerURL: server.srv.URL + "/", Username: "u", Password: "p", AllowPrivate: true,
	}

	forbidding := caldavForTest(t, f, false)
	_, err := forbidding.Connect(ctx, in)
	if !errors.Is(err, ErrInvalidInput) || !strings.Contains(err.Error(), "UPKEEPD_CALDAV_ALLOW_PRIVATE") {
		t.Fatalf("connect with allow_private on an instance that forbids it = %v", err)
	}

	account, err := caldavForTest(t, f, true).Connect(ctx, in)
	if err != nil {
		t.Fatalf("connect on an instance that allows it: %v", err)
	}
	if !account.AllowPrivate {
		t.Fatal("the account did not keep allow_private")
	}

	// The same stored account, after the operator turns the setting off.
	_, err = forbidding.Sync(ctx, discardLog(), account, false)
	if !errors.Is(err, notify.ErrBlockedAddress) {
		t.Fatalf("sync of a private account on an instance that forbids it = %v, want ErrBlockedAddress", err)
	}
}

// A sync that was already running when its account was revoked stops at its
// next write, and what it did write is still recorded, so the cleanup can
// delete it.
func TestRunningCalDAVSyncStopsWhenItsAccountIsRevoked(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	member := f.addMember(t, dbgen.MemberRoleAdmin)
	server := newFakeCalDAV(t)
	c := caldavForTest(t, f, true)

	if _, err := f.tasks.Create(ctx, NewTaskInput{
		HouseholdID: f.household,
		Title:       "Bins out",
		Schedule: ScheduleInput{
			Kind: domain.KindFixed, Timezone: "America/Chicago",
			LocalTime: 9 * time.Hour, RRule: "FREQ=WEEKLY;BYDAY=TU",
		},
	}); err != nil {
		t.Fatalf("create task: %v", err)
	}
	account, err := c.Connect(ctx, ConnectInput{
		HouseholdID: f.household, UserID: member,
		ServerURL: server.srv.URL + "/", Username: "u", Password: "p", AllowPrivate: true,
	})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}

	var queued []uuid.UUID
	var once sync.Once
	server.onPut = func() {
		once.Do(func() {
			err := NewHouseholds(f.db).RemoveMember(ctx, f.household, member, dbgen.MemberRoleOwner,
				func(_ context.Context, _ pgx.Tx, _, accountID uuid.UUID) error {
					queued = append(queued, accountID)
					return nil
				})
			if err != nil {
				t.Errorf("RemoveMember: %v", err)
			}
		})
	}

	if _, err := c.Sync(ctx, discardLog(), account, false); !errors.Is(err, ErrAccountDisconnected) {
		t.Fatalf("sync across the revocation = %v, want ErrAccountDisconnected", err)
	}
	if puts := server.written(http.MethodPut); len(puts) != 1 {
		t.Fatalf("PUTs = %d, want the sync to stop after the one in flight:\n%s",
			len(puts), strings.Join(puts, "\n"))
	}
	if len(queued) != 1 || queued[0] != account.ID {
		t.Fatalf("cleanup queued for %v, want %s", queued, account.ID)
	}

	if err := c.RemoveRemote(ctx, discardLog(), account); err != nil {
		t.Fatalf("RemoveRemote: %v", err)
	}
	deletes := server.written(http.MethodDelete)
	if len(deletes) != 1 {
		t.Fatalf("DELETEs = %d, want one for the object the sync wrote", len(deletes))
	}
	put := strings.TrimSuffix(strings.TrimPrefix(server.written(http.MethodPut)[0], "PUT "), " if-match=")
	if deletes[0] != "DELETE "+put+" if-match=" {
		t.Errorf("cleanup sent %q, want an unconditional delete of %s", deletes[0], put)
	}
	if left := liveMappings(t, f.db, f.household, account.ID); len(left) != 0 {
		t.Errorf("mappings left after the cleanup: %v", left)
	}
}
