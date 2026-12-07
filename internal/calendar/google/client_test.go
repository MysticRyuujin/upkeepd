package google

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// withServer points the client at a stub standing in for Google.
func withServer(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	return Endpoints{CalendarURL: srv.URL, TasksURL: srv.URL}.Client("test-token")
}

func TestAPIErrorClassification(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		reason string
		check  func(*APIError) bool
		want   bool
	}{
		// A 410 means the stored sync token is too old. It is a normal event,
		// not a fault, and the answer is a full resync.
		"410 invalidates the sync token": {410, "", (*APIError).SyncTokenInvalid, true},
		"404 does not":                   {404, "", (*APIError).SyncTokenInvalid, false},
		"429 is worth retrying":          {429, "", (*APIError).RateLimited, true},
		"503 is worth retrying":          {503, "", (*APIError).RateLimited, true},
		"400 is not":                     {400, "", (*APIError).RateLimited, false},
		"401 needs the user":             {401, "", (*APIError).AuthFailed, true},
		"403 for a missing scope does":   {403, "insufficientPermissions", (*APIError).AuthFailed, true},
		"403 for a permission does":      {403, "forbidden", (*APIError).AuthFailed, true},
		// Google answers 403 for these too, and a reconnect fixes none of them.
		"403 rate limit is not auth":      {403, "rateLimitExceeded", (*APIError).AuthFailed, false},
		"403 user rate limit is not auth": {403, "userRateLimitExceeded", (*APIError).AuthFailed, false},
		"403 quota is not auth":           {403, "quotaExceeded", (*APIError).AuthFailed, false},
		"403 daily limit is not auth":     {403, "dailyLimitExceeded", (*APIError).AuthFailed, false},
		"403 disabled API is not auth":    {403, "accessNotConfigured", (*APIError).AuthFailed, false},
		"403 with no reason is not auth":  {403, "", (*APIError).AuthFailed, false},
		"403 rate limit is a quota":       {403, "rateLimitExceeded", (*APIError).QuotaExceeded, true},
		"403 user rate limit is a quota":  {403, "userRateLimitExceeded", (*APIError).QuotaExceeded, true},
		"403 quota is a quota":            {403, "quotaExceeded", (*APIError).QuotaExceeded, true},
		"403 daily limit is a quota":      {403, "dailyLimitExceeded", (*APIError).QuotaExceeded, true},
		"429 is a quota":                  {429, "", (*APIError).QuotaExceeded, true},
		"403 for a permission is not":     {403, "forbidden", (*APIError).QuotaExceeded, false},
		"403 disabled API":                {403, "accessNotConfigured", (*APIError).NotConfigured, true},
		"403 disabled API, newer reason":  {403, "SERVICE_DISABLED", (*APIError).NotConfigured, true},
		"403 quota is not a disabled API": {403, "quotaExceeded", (*APIError).NotConfigured, false},
		"409 is a duplicate":              {409, "", (*APIError).Duplicate, true},
		"400 duplicate is a duplicate":    {400, "duplicate", (*APIError).Duplicate, true},
	} {
		t.Run(name, func(t *testing.T) {
			err := &APIError{Status: tc.status, Reason: tc.reason}
			if got := tc.check(err); got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

// Google sends two error bodies. Both must give the reason the
// classification reads, or a quota failure in the newer one would read as a
// 403 with no reason.
func TestAPIErrorReasonIsReadFromBothBodies(t *testing.T) {
	for name, tc := range map[string]struct {
		body   string
		reason string
		check  func(*APIError) bool
	}{
		"older body": {
			`{"error":{"code":403,"message":"Rate Limit Exceeded",
			  "errors":[{"domain":"usageLimits","reason":"rateLimitExceeded"}]}}`,
			"rateLimitExceeded", (*APIError).QuotaExceeded,
		},
		"newer body with a details reason": {
			`{"error":{"code":403,"message":"Google Tasks API has not been used in project 1 before or it is disabled.",
			  "status":"PERMISSION_DENIED",
			  "details":[{"@type":"type.googleapis.com/google.rpc.Help"},
			    {"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"SERVICE_DISABLED"}]}}`,
			"SERVICE_DISABLED", (*APIError).NotConfigured,
		},
		"both, where the older reason wins": {
			`{"error":{"code":403,"message":"disabled","status":"PERMISSION_DENIED",
			  "errors":[{"reason":"accessNotConfigured"}],
			  "details":[{"reason":"SERVICE_DISABLED"}]}}`,
			"accessNotConfigured", (*APIError).NotConfigured,
		},
		"newer body with a status only": {
			`{"error":{"code":403,"message":"Request had insufficient authentication scopes.",
			  "status":"PERMISSION_DENIED"}}`,
			"PERMISSION_DENIED", (*APIError).AuthFailed,
		},
		"newer body for a spent quota": {
			`{"error":{"code":403,"message":"Quota exceeded","status":"RESOURCE_EXHAUSTED",
			  "details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED"}]}}`,
			"RATE_LIMIT_EXCEEDED", (*APIError).QuotaExceeded,
		},
	} {
		t.Run(name, func(t *testing.T) {
			var apiErr *APIError
			if err := parseAPIError(403, []byte(tc.body)); !errors.As(err, &apiErr) {
				t.Fatalf("parseAPIError = %v, want an APIError", err)
			}
			if apiErr.Reason != tc.reason {
				t.Errorf("reason = %q, want %q", apiErr.Reason, tc.reason)
			}
			if !tc.check(apiErr) {
				t.Errorf("%+v was not classified as expected", apiErr)
			}
		})
	}
}

// TestDuplicateInsertIsRecoverable covers the lost-response case: Google
// created the event, the response never arrived, and the retry must not
// produce a second one.
func TestDuplicateInsertIsRecoverable(t *testing.T) {
	var inserts int
	c := withServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/events") {
			inserts++
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{
					"message": "The requested identifier already exists.",
					"errors":  []map[string]string{{"reason": "duplicate"}},
				},
			})
			return
		}
		// The read-back that resolves it.
		json.NewEncoder(w).Encode(Event{ID: "fixed-id", Summary: "Bins out"})
	})

	_, err := c.InsertEvent(context.Background(), "cal", Event{ID: "fixed-id"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || !apiErr.Duplicate() {
		t.Fatalf("insert error = %v, want a duplicate", err)
	}

	// Reading it back is what turns the duplicate into success, rather than
	// generating a new id and leaving two events for one chore.
	got, err := c.GetEvent(context.Background(), "cal", "fixed-id")
	if err != nil {
		t.Fatalf("GetEvent: %v", err)
	}
	if got.Summary != "Bins out" {
		t.Errorf("read back %q, want the existing event", got.Summary)
	}
	if inserts != 1 {
		t.Errorf("%d inserts, want 1", inserts)
	}
}

func TestSyncTokenOnlyStoredFromTheLastPage(t *testing.T) {
	pages := []EventPage{
		{Items: []Event{{ID: "a"}}, NextPageToken: "p2"},
		{Items: []Event{{ID: "b"}}, NextPageToken: "p3"},
		// Only the final page carries the token.
		{Items: []Event{{ID: "c"}}, NextSyncToken: "final-token"},
	}
	var served int

	c := withServer(t, func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(pages[served])
		served++
	})

	var seen []string
	pageToken := ""
	var sync string
	for {
		page, err := c.ListEvents(context.Background(), ListEventsInput{
			CalendarID: "cal", PageToken: pageToken,
		})
		if err != nil {
			t.Fatalf("ListEvents: %v", err)
		}
		for _, e := range page.Items {
			seen = append(seen, e.ID)
		}
		if page.NextPageToken != "" {
			pageToken = page.NextPageToken
			// A sync token must not appear before the last page; storing one
			// early would permanently skip the remaining pages.
			if page.NextSyncToken != "" {
				t.Error("a non-final page carried a sync token")
			}
			continue
		}
		sync = page.NextSyncToken
		break
	}

	if len(seen) != 3 {
		t.Errorf("saw %d events across pages, want 3", len(seen))
	}
	if sync != "final-token" {
		t.Errorf("sync token = %q, want final-token", sync)
	}
}

func TestSyncTokenExcludesOtherFilters(t *testing.T) {
	var query url.Values
	c := withServer(t, func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.Query()
		json.NewEncoder(w).Encode(EventPage{})
	})

	_, err := c.ListEvents(context.Background(), ListEventsInput{
		CalendarID: "cal",
		SyncToken:  "tok",
		// Ignored: a sync token is only valid for the exact query that
		// produced it, and adding a filter invalidates it.
		TimeMin: time.Now(),
	})
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if query.Get("syncToken") != "tok" {
		t.Errorf("syncToken = %q, want tok", query.Get("syncToken"))
	}
	if query.Get("timeMin") != "" {
		t.Error("timeMin was sent alongside a sync token, which invalidates it")
	}
}

func TestDeletedEventsAreRequested(t *testing.T) {
	var query url.Values
	c := withServer(t, func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.Query()
		json.NewEncoder(w).Encode(EventPage{})
	})

	if _, err := c.ListEvents(context.Background(), ListEventsInput{CalendarID: "cal"}); err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	// Without showDeleted a removal is invisible, and Upkeepd would keep
	// believing an event exists that the user deleted.
	if query.Get("showDeleted") != "true" {
		t.Error("showDeleted was not requested")
	}
}

func TestWatchExpirationIsParsedFromTheResponse(t *testing.T) {
	want := time.Now().Add(7 * 24 * time.Hour).Truncate(time.Second)
	resp := WatchResponse{Expiration: "0"}
	resp.Expiration = itoa(want.UnixMilli())

	got, err := resp.ExpiresAt()
	if err != nil {
		t.Fatalf("ExpiresAt: %v", err)
	}
	// The returned value is authoritative. Assuming thirty days when the
	// default is seven means the channel lapses and notifications stop with
	// nothing logged.
	if !got.Equal(want.UTC()) {
		t.Errorf("expiry = %s, want %s", got, want.UTC())
	}

	if _, err := (WatchResponse{Expiration: "not-a-number"}).ExpiresAt(); err == nil {
		t.Error("a malformed expiration was accepted")
	}
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

func TestDeleteIsIdempotent(t *testing.T) {
	c := withServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]any{"message": "Not Found"},
		})
	})

	// Already gone is the desired end state, so deleting twice must not fail.
	if err := c.DeleteEvent(context.Background(), "cal", "missing"); err != nil {
		t.Errorf("DeleteEvent on a missing event = %v, want nil", err)
	}
}

func TestUpkeepdMarker(t *testing.T) {
	ours := Event{ExtendedProperties: &ExtendedProperties{Private: map[string]string{
		MarkerKey: "1", MarkerOccurrence: "occ-1",
	}}}
	theirs := Event{Summary: "Dentist"}

	// The marker is how reconciliation tells Upkeepd's events from ones the
	// user created. Without it a sync would happily delete somebody's dentist
	// appointment.
	if !ours.IsUpkeepd() {
		t.Error("an Upkeepd event was not recognised")
	}
	if theirs.IsUpkeepd() {
		t.Error("a user's own event was claimed as Upkeepd's")
	}
	if ours.OccurrenceID() != "occ-1" {
		t.Errorf("occurrence = %q, want occ-1", ours.OccurrenceID())
	}
}

func TestCancelledMeansDeletedNotDone(t *testing.T) {
	// Google has no completed state. Reading "cancelled" as done would mark a
	// chore complete whenever somebody tidied their calendar.
	e := Event{Status: "cancelled"}
	if !e.Cancelled() {
		t.Error("a cancelled event was not detected")
	}
	confirmed := Event{Status: "confirmed"}
	if confirmed.Cancelled() {
		t.Error("a confirmed event was read as cancelled")
	}
}

func TestAuthURLRequestsOfflineConsent(t *testing.T) {
	raw := AuthURL(AuthURLInput{
		ClientID: "cid", RedirectURI: "https://x.test/cb",
		State: "st", Challenge: "ch", Scopes: []string{ScopeCalendar},
	})
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	q := u.Query()

	// Without access_type=offline there is no refresh token at all, and the
	// integration stops working when the first access token expires.
	if q.Get("access_type") != "offline" {
		t.Error("access_type=offline was not requested")
	}
	// Google issues a refresh token only on first consent, so a reconnect
	// after revoking would otherwise produce an account that cannot refresh.
	if q.Get("prompt") != "consent" {
		t.Error("prompt=consent was not requested")
	}
	if q.Get("code_challenge_method") != "S256" {
		t.Error("PKCE challenge method is not S256")
	}
	if q.Get("state") != "st" {
		t.Error("state was not included")
	}
}

func TestPKCEVerifierMatchesItsChallenge(t *testing.T) {
	a, err := NewPKCE()
	if err != nil {
		t.Fatalf("NewPKCE: %v", err)
	}
	b, _ := NewPKCE()

	if a.Verifier == "" || a.Challenge == "" {
		t.Fatal("empty PKCE pair")
	}
	if a.Verifier == a.Challenge {
		t.Error("the challenge is the verifier, so it is not hashed")
	}
	if a.Verifier == b.Verifier {
		t.Error("two PKCE verifiers are identical")
	}
}

func TestSetupGuideInsistsOnProductionPublishing(t *testing.T) {
	steps := strings.Join(SetupSteps("https://upkeep.example.com"), " ")

	// The trap: a project left in Testing expires refresh tokens after seven
	// days, so the integration breaks about a week after it was set up and
	// working, which reads as an Upkeepd fault.
	if !strings.Contains(steps, "In Production") {
		t.Error("the guide does not tell the user to publish the project")
	}
	if !strings.Contains(steps, "seven days") {
		t.Error("the guide does not explain what happens if they do not")
	}
	if !strings.Contains(steps, RedirectPath) {
		t.Error("the guide does not give the exact redirect URI")
	}
	// Both, because the default surface is Tasks and it is a separate API.
	for _, api := range []string{"Google Calendar API", "Google Tasks API"} {
		if !strings.Contains(steps, api) {
			t.Errorf("the guide does not tell the user to enable the %s", api)
		}
	}
}

// TestRestoreEventUndeletes covers an id taken by a deleted event. Google
// keeps it as cancelled, so the write must set the status again.
func TestRestoreEventUndeletes(t *testing.T) {
	var sent map[string]any
	c := withServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch || !strings.HasSuffix(r.URL.Path, "/events/fixed-id") {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		json.NewDecoder(r.Body).Decode(&sent)
		json.NewEncoder(w).Encode(Event{ID: "fixed-id", Status: "confirmed", Summary: "Bins out"})
	})

	got, err := c.RestoreEvent(context.Background(), "cal", "fixed-id", Event{ID: "fixed-id", Summary: "Bins out"})
	if err != nil {
		t.Fatalf("RestoreEvent: %v", err)
	}
	if sent["status"] != "confirmed" {
		t.Errorf("status sent = %v, want confirmed", sent["status"])
	}
	if got.Cancelled() {
		t.Error("the restored event is still cancelled")
	}
}
