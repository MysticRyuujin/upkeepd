package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/service"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// A sync request merges into a sync of the same account that is pending or
// running, and a sync does nothing for a revoked account. So the cleanup that
// a removal queues is a job of its own, and it waits for a running sync to
// stop before it deletes anything.
func TestRevokedAccountIsCleanedUpByItsOwnJob(t *testing.T) {
	queue, db := newQueue(t)
	ctx := context.Background()

	var mu sync.Mutex
	var deletes []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		prop := func(href, inner string) {
			w.WriteHeader(http.StatusMultiStatus)
			fmt.Fprintf(w, `<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">
  <d:response><d:href>%s</d:href><d:propstat><d:prop>%s</d:prop>
    <d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>
</d:multistatus>`, href, inner)
		}
		switch {
		case r.Method == http.MethodDelete:
			mu.Lock()
			deletes = append(deletes, r.URL.Path+" if-match="+r.Header.Get("If-Match"))
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/":
			prop("/", `<d:current-user-principal><d:href>/p/</d:href></d:current-user-principal>`)
		case r.URL.Path == "/p/":
			prop("/p/", `<c:calendar-home-set><d:href>/cal/</d:href></c:calendar-home-set>`)
		case r.URL.Path == "/cal/":
			prop("/cal/chores/", `<d:resourcetype><d:collection/><c:calendar/></d:resourcetype>`)
		default:
			t.Errorf("unexpected request to the CalDAV stub: %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)
	deleted := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), deletes...)
	}

	user := func() uuid.UUID {
		t.Helper()
		var id uuid.UUID
		if err := db.Unscoped(ctx, func(tx pgx.Tx) error {
			u, err := dbgen.New(tx).CreateUser(ctx, dbgen.CreateUserParams{
				Email: uuid.NewString() + "@example.com", DisplayName: "Test",
			})
			id = u.ID
			return err
		}); err != nil {
			t.Fatalf("create user: %v", err)
		}
		return id
	}
	owner, member := user(), user()

	households := service.NewHouseholds(db)
	hh, err := households.Create(ctx, service.NewHouseholdInput{Name: "Cleanup", Timezone: "UTC", OwnerID: owner})
	if err != nil {
		t.Fatalf("create household: %v", err)
	}
	inHousehold := func(fn func(q *dbgen.Queries) error) {
		t.Helper()
		if err := db.InHousehold(ctx, []string{hh.ID.String()}, func(tx pgx.Tx) error {
			return fn(dbgen.New(tx))
		}); err != nil {
			t.Fatal(err)
		}
	}
	inHousehold(func(q *dbgen.Queries) error {
		_, err := q.AddMember(ctx, dbgen.AddMemberParams{
			HouseholdID: hh.ID, UserID: member, Role: dbgen.MemberRoleAdmin,
		})
		return err
	})

	clock := domain.SystemClock()
	secret := make([]byte, 32)
	links := service.NewLinks(db, service.NewTasks(db, clock), clock, secret)
	google, err := service.NewGoogle(db, links, clock, secret, "https://upkeepd.test")
	if err != nil {
		t.Fatalf("NewGoogle: %v", err)
	}
	caldav, err := service.NewCalDAV(db, links, clock, secret, "https://upkeepd.test", true)
	if err != nil {
		t.Fatalf("NewCalDAV: %v", err)
	}
	syncJobs := NewSync(db, queue, google, caldav, clock, discard())

	account, err := caldav.Connect(ctx, service.ConnectInput{
		HouseholdID: hh.ID, UserID: member,
		ServerURL: server.URL + "/", Username: "u", Password: "p", AllowPrivate: true,
	})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	inHousehold(func(q *dbgen.Queries) error {
		_, err := q.UpsertExternalEvent(ctx, dbgen.UpsertExternalEventParams{
			HouseholdID: hh.ID, AccountID: account.ID,
			ExternalID: "/cal/chores/one.ics", CalendarID: "/cal/chores/", Etag: strp("stale"),
		})
		return err
	})

	if err := syncJobs.Enqueue(ctx, hh.ID, account.ID); err != nil {
		t.Fatalf("enqueue sync: %v", err)
	}
	if err := households.RemoveMember(ctx, hh.ID, member, dbgen.MemberRoleOwner, syncJobs.EnqueueCleanup); err != nil {
		t.Fatalf("RemoveMember: %v", err)
	}

	jobState := func(key string) (kind, state string) {
		t.Helper()
		if err := db.Unscoped(ctx, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx,
				`SELECT kind, state::text FROM jobs WHERE dedupe_key = $1`, key).Scan(&kind, &state)
		}); err != nil {
			t.Fatalf("read job %s: %v", key, err)
		}
		return kind, state
	}
	setSyncState := func(state string) {
		t.Helper()
		if err := db.Unscoped(ctx, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx,
				`UPDATE jobs SET state = $2::job_state WHERE dedupe_key = $1`,
				syncKey(account.ID), state)
			return err
		}); err != nil {
			t.Fatalf("set sync job state: %v", err)
		}
	}
	if kind, state := jobState("cleanup:" + account.ID.String()); kind != KindCleanupAccount || state != "pending" {
		t.Fatalf("cleanup job = %s %s, want %s pending", kind, state, KindCleanupAccount)
	}

	raw, err := json.Marshal(SyncAccountPayload{HouseholdID: hh.ID, AccountID: account.ID})
	if err != nil {
		t.Fatal(err)
	}
	job := Job{Payload: raw, Attempts: 1, MaxAttempts: 8}

	var permanent *Permanent
	if err := syncJobs.handleSyncAccount(ctx, job); !errors.As(err, &permanent) {
		t.Fatalf("sync of a revoked account = %v, want a permanent error", err)
	}

	setSyncState("running")
	if err := syncJobs.handleCleanupAccount(ctx, job); err == nil {
		t.Fatal("the cleanup ran while a sync of the account was running")
	}
	if got := deleted(); len(got) != 0 {
		t.Fatalf("the cleanup deleted %v while a sync was running", got)
	}

	setSyncState("dead")
	if err := syncJobs.handleCleanupAccount(ctx, job); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	// No If-Match: the stored ETag is stale, and the object goes regardless.
	if got := deleted(); len(got) != 1 || got[0] != "/cal/chores/one.ics if-match=" {
		t.Errorf("deletes = %v, want one unconditional delete of /cal/chores/one.ics", got)
	}
	inHousehold(func(q *dbgen.Queries) error {
		_, err := q.GetCalendarAccount(ctx, dbgen.GetCalendarAccountParams{HouseholdID: hh.ID, ID: account.ID})
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("revoked account after its cleanup: %v, want it gone", err)
		}
		return nil
	})

	// Again, as a retry after a lost acknowledgement would: nothing is left.
	if err := syncJobs.handleCleanupAccount(ctx, job); err != nil {
		t.Errorf("cleanup of an account already forgotten: %v", err)
	}
}
