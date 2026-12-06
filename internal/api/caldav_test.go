package api

import (
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/MysticRyuujin/upkeepd/internal/service"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

func caldavTarget(t *testing.T) (url, user, pass string) {
	t.Helper()
	url = os.Getenv("TEST_CALDAV_URL")
	if url == "" {
		t.Skip("TEST_CALDAV_URL not set")
	}
	return url, envOrDefault("TEST_CALDAV_USER", "upkeepd"),
		envOrDefault("TEST_CALDAV_PASSWORD", "upkeepd")
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// TestConnectCalDAVAgainstRealServer proves the connect path end to end, which
// is the only way to know discovery and the credential check actually work.
func TestConnectCalDAVAgainstRealServer(t *testing.T) {
	url, user, pass := caldavTarget(t)

	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	resp, body := c.do(http.MethodPost, "/api/v1/households/"+hh+"/calendar-accounts/caldav",
		map[string]any{
			"display_name": "Radicale",
			"server_url":   url,
			"username":     user,
			"password":     pass,
			// The test server is on loopback, which the SSRF guard blocks by
			// default. A home lab server is the same shape.
			"allow_private": true,
		})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("connect = %d %v", resp.StatusCode, body)
	}
	if body["provider"] != "caldav" {
		t.Errorf("provider = %v, want caldav", body["provider"])
	}

	// The limits ride along so the UI can be honest about what the provider
	// can do, rather than letting the user discover it by disappointment.
	limits, ok := body["limits"].(map[string]any)
	if !ok {
		t.Fatal("no limits reported for the account")
	}
	if limits["completion_via"] == "" {
		t.Error("the limits do not say how a chore gets marked done")
	}

	resp, _ = c.do(http.MethodGet, "/api/v1/households/"+hh+"/calendar-accounts", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list accounts = %d", resp.StatusCode)
	}
}

func TestConnectCalDAVRejectsBadCredentials(t *testing.T) {
	url, user, _ := caldavTarget(t)

	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	resp, body := c.do(http.MethodPost, "/api/v1/households/"+hh+"/calendar-accounts/caldav",
		map[string]any{
			"server_url": url, "username": user, "password": "definitely-wrong",
			"allow_private": true,
		})
	// Verified at connect time rather than stored and left to fail silently on
	// the first background sync.
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("connect with a bad password = %d, want 400 (%v)", resp.StatusCode, body)
	}
}

// TestConnectCalDAVRefusesPrivateByDefault covers the SSRF guard. The server
// address comes from a form, which makes the server a request proxy for
// whatever somebody types.
func TestConnectCalDAVRefusesPrivateByDefault(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	for _, target := range []string{
		"http://127.0.0.1:5232/",
		"http://169.254.169.254/",
		"http://192.168.1.10/",
		"file:///etc/passwd",
	} {
		resp, _ := c.do(http.MethodPost, "/api/v1/households/"+hh+"/calendar-accounts/caldav",
			map[string]any{
				"server_url": target, "username": "u", "password": "p",
			})
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("connect to %s = %d, want 400", target, resp.StatusCode)
		}
	}
}

func TestCalDAVConnectNeedsAdmin(t *testing.T) {
	url, user, pass := caldavTarget(t)

	owner := newTestServer(t)
	owner.register()
	hh := owner.createHousehold()

	// A member who is not an admin must not be able to attach a calendar
	// account to the whole household.
	stranger := &client{t: t, server: owner.server, jar: newJar(), http: &http.Client{Jar: newJar()}}
	stranger.http.Jar = stranger.jar
	stranger.register()

	resp, _ := stranger.do(http.MethodPost, "/api/v1/households/"+hh+"/calendar-accounts/caldav",
		map[string]any{
			"server_url": url, "username": user, "password": pass, "allow_private": true,
		})
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("non-member connect = %d, want 404", resp.StatusCode)
	}
}

func TestLimitsAreHonestPerProvider(t *testing.T) {
	google := service.LimitsFor(dbgen.CalendarAccount{
		Provider: dbgen.CalendarProviderGoogle,
	})
	// Google Calendar has no completed state, so completion has to come from
	// somewhere else, and the UI should say which.
	if !strings.Contains(google.CompletionVia, "Tasks") {
		t.Errorf("google completion_via = %q, want it to name Tasks", google.CompletionVia)
	}

	icloud := service.LimitsFor(dbgen.CalendarAccount{
		Provider:   dbgen.CalendarProviderCaldav,
		ExternalID: "https://caldav.icloud.com/|someone@icloud.com",
	})
	// iCloud Reminders are not reachable over CalDAV, so the event link is the
	// only way. Claiming otherwise would be the sort of promise that generates
	// bug reports nobody can fix.
	if icloud.TwoWay {
		t.Error("iCloud was reported as two-way")
	}
	if !strings.Contains(strings.ToLower(strings.Join(icloud.Caveats, " ")), "reminders") {
		t.Error("the iCloud caveats do not mention Reminders")
	}

	generic := service.LimitsFor(dbgen.CalendarAccount{
		Provider:   dbgen.CalendarProviderCaldav,
		ExternalID: "https://nextcloud.example.com/|alice",
	})
	if !generic.TwoWay {
		t.Error("a generic CalDAV server was not reported as two-way")
	}
	if !strings.Contains(generic.CompletionVia, "VTODO") {
		t.Errorf("generic completion_via = %q, want it to name VTODO", generic.CompletionVia)
	}
}

// A tasks-only Google account writes no events, so caveats about events are
// not just noise: they describe a surface that is not there. The date-only
// limit is the one that matters, and it belongs to the Tasks API rather than
// to Google Tasks, which shows a time of day in Google's own apps.
func TestGoogleLimitsFollowTheSurface(t *testing.T) {
	tasks := service.LimitsFor(dbgen.CalendarAccount{
		Provider: dbgen.CalendarProviderGoogle,
		Surfaces: dbgen.CalendarSurfaceTasks,
	})
	joined := strings.ToLower(strings.Join(tasks.Caveats, " "))
	if strings.Contains(joined, "event") {
		t.Errorf("tasks-only caveats mention events: %q", tasks.Caveats)
	}
	if !strings.Contains(joined, "tasks api") {
		t.Errorf("tasks-only caveats do not blame the API for the missing time: %q", tasks.Caveats)
	}
	if strings.Contains(tasks.CompletionVia, "link") {
		t.Errorf("tasks-only completion_via = %q, want no completion link", tasks.CompletionVia)
	}

	events := service.LimitsFor(dbgen.CalendarAccount{
		Provider: dbgen.CalendarProviderGoogle,
		Surfaces: dbgen.CalendarSurfaceEvents,
	})
	if strings.Contains(events.CompletionVia, "Tasks") {
		t.Errorf("events-only completion_via = %q, want it not to promise Tasks", events.CompletionVia)
	}

	both := service.LimitsFor(dbgen.CalendarAccount{
		Provider: dbgen.CalendarProviderGoogle,
		Surfaces: dbgen.CalendarSurfaceBoth,
	})
	if !strings.Contains(strings.ToLower(strings.Join(both.Caveats, " ")), "twice") {
		t.Errorf("both caveats do not warn about the duplicate: %q", both.Caveats)
	}
}

// allow_private in the request is a household admin's choice. On a shared
// instance the network it opens belongs to the operator, so the request counts
// only where the operator has allowed it.
func TestConnectCalDAVPrivateNeedsTheInstanceSetting(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	_, me := c.do(http.MethodGet, "/api/v1/me", nil)
	if got := me["capabilities"].(map[string]any)["caldav_private"]; got != true {
		t.Errorf("caldav_private = %v on an instance that allows it, want true", got)
	}

	forbidding, err := service.NewCalDAV(c.db, c.srv.links, c.srv.clock, make([]byte, 32), "http://upkeepd.test", false)
	if err != nil {
		t.Fatalf("NewCalDAV: %v", err)
	}
	c.srv.caldav = forbidding
	c.srv.cfg.CalDAVAllowPrivate = false

	resp, body := c.do(http.MethodPost, "/api/v1/households/"+hh+"/calendar-accounts/caldav",
		map[string]any{
			"server_url": "http://127.0.0.1:5232/", "username": "u", "password": "p",
			"allow_private": true,
		})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("connect with allow_private = %d %v, want 400", resp.StatusCode, body)
	}
	if message, _ := body["error"].(map[string]any)["message"].(string); !strings.Contains(message, "UPKEEPD_CALDAV_ALLOW_PRIVATE") {
		t.Errorf("the refusal does not name the setting: %v", body)
	}

	_, me = c.do(http.MethodGet, "/api/v1/me", nil)
	if got := me["capabilities"].(map[string]any)["caldav_private"]; got != false {
		t.Errorf("caldav_private = %v on an instance that forbids it, want false", got)
	}
}
