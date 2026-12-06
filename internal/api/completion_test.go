package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// feedFor creates a private feed and returns its subscribe URL.
func (c *client) feedFor(householdID string, actionLinks bool) string {
	c.t.Helper()
	resp, body := c.do(http.MethodPost, "/api/v1/households/"+householdID+"/feeds", map[string]any{
		"name":         "Test feed",
		"scope":        "household",
		"visibility":   "private",
		"action_links": actionLinks,
	})
	if resp.StatusCode != http.StatusCreated {
		c.t.Fatalf("create feed: %d %v", resp.StatusCode, body)
	}
	return body["url"].(string)
}

// fetch performs a plain request against an absolute path, returning status
// and body. Used for the unauthenticated feed and completion paths.
func (c *client) fetch(method, path string) (*http.Response, string) {
	c.t.Helper()
	req, err := http.NewRequest(method, c.server.URL+path, nil)
	if err != nil {
		c.t.Fatalf("NewRequest: %v", err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp, string(raw)
}

func (c *client) seedTask(householdID, title string) {
	c.t.Helper()
	resp, body := c.do(http.MethodPost, "/api/v1/households/"+householdID+"/tasks", map[string]any{
		"title": title,
		"schedule": map[string]any{
			"kind": "fixed", "local_time": "07:00", "rrule": "FREQ=WEEKLY;BYDAY=TU",
		},
	})
	if resp.StatusCode != http.StatusCreated {
		c.t.Fatalf("create task: %d %v", resp.StatusCode, body)
	}
}

var completionLinkPattern = regexp.MustCompile(`/d/([A-Za-z0-9_-]+)`)

// unfold reverses RFC 5545 line folding. Content lines are broken at 75 octets
// and continued with a leading space, so a completion link is routinely split
// across lines. Every real client unfolds before parsing.
func unfold(feed string) string {
	return strings.ReplaceAll(feed, "\r\n ", "")
}

func TestFeedIsServedAsCalendar(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()
	c.seedTask(hh, "Bins out")

	url := c.feedFor(hh, true)
	path := url[strings.Index(url, "/feed/"):]

	resp, body := c.fetch(http.MethodGet, path)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("feed = %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/calendar") {
		t.Errorf("Content-Type = %q, want text/calendar", ct)
	}
	// A feed body lists every task in scope, so no shared cache may keep it.
	if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	for _, want := range []string{"BEGIN:VCALENDAR", "BEGIN:VEVENT", "Bins out", "END:VCALENDAR"} {
		if !strings.Contains(body, want) {
			t.Errorf("feed is missing %q", want)
		}
	}
}

func TestUnknownFeedTokenIs404(t *testing.T) {
	c := newTestServer(t)
	resp, _ := c.fetch(http.MethodGet, "/feed/not-a-real-token.ics")
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown feed = %d, want 404", resp.StatusCode)
	}
}

// TestSharedFeedCarriesNoActionLinks is the rule with no override: publishing
// a feed of completion links to other people is publishing write access.
func TestSharedFeedCarriesNoActionLinks(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()
	c.seedTask(hh, "Bins out")

	resp, body := c.do(http.MethodPost, "/api/v1/households/"+hh+"/feeds", map[string]any{
		"name": "Shared", "scope": "household", "visibility": "shared",
		// Asking for them explicitly must not be enough.
		"action_links": true,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create feed: %d %v", resp.StatusCode, body)
	}
	if body["action_links"] != false {
		t.Error("a shared feed was created with action links")
	}

	url := body["url"].(string)
	_, raw := c.fetch(http.MethodGet, url[strings.Index(url, "/feed/"):])
	feed := unfold(raw)
	if completionLinkPattern.MatchString(feed) {
		t.Error("a shared feed contains a completion link")
	}
}

func TestPrivateFeedCarriesActionLinks(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()
	c.seedTask(hh, "Bins out")

	url := c.feedFor(hh, true)
	_, raw := c.fetch(http.MethodGet, url[strings.Index(url, "/feed/"):])
	feed := unfold(raw)

	if !completionLinkPattern.MatchString(feed) {
		t.Fatal("a private feed carries no completion link")
	}
	// The link belongs in DESCRIPTION only. LOCATION has different semantics
	// in several clients, and a second copy doubles the exposure.
	for _, line := range strings.Split(feed, "\r\n") {
		if strings.HasPrefix(line, "LOCATION:") && strings.Contains(line, "/d/") {
			t.Error("a completion link was written into LOCATION as well")
		}
	}
}

// TestGetOnCompletionLinkNeverCompletes is the property the whole design rests
// on. Prefetchers, mail gateways, calendar previewers, and antivirus scanners
// all follow URLs they find.
func TestGetOnCompletionLinkNeverCompletes(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()
	c.seedTask(hh, "Bins out")

	url := c.feedFor(hh, true)
	_, raw := c.fetch(http.MethodGet, url[strings.Index(url, "/feed/"):])
	feed := unfold(raw)
	match := completionLinkPattern.FindStringSubmatch(feed)
	if match == nil {
		t.Fatal("no completion link in the feed")
	}
	link := "/d/" + match[1]

	// Follow it the way a scanner would, several times.
	for range 3 {
		resp, page := c.fetch(http.MethodGet, link)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET completion link = %d", resp.StatusCode)
		}
		if !strings.Contains(page, "Mark this done?") {
			t.Error("the confirmation page was not rendered")
		}
	}

	// Nothing may have been completed by any of that.
	_, agenda := c.fetch(http.MethodGet, "/api/v1/households/"+hh+"/agenda?days=60")
	var entries []map[string]any
	json.Unmarshal([]byte(agenda), &entries)
	if len(entries) == 0 {
		t.Fatal("agenda is empty; a GET appears to have completed the task")
	}
	for _, e := range entries {
		occ := e["occurrence"].(map[string]any)
		if occ["state"] == "completed" {
			t.Fatal("a GET on the completion link completed the occurrence")
		}
	}
}

func TestCompletionPageIsHardened(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()
	c.seedTask(hh, "Bins out")

	url := c.feedFor(hh, true)
	_, raw := c.fetch(http.MethodGet, url[strings.Index(url, "/feed/"):])
	feed := unfold(raw)
	match := completionLinkPattern.FindStringSubmatch(feed)
	if match == nil {
		t.Fatal("no completion link in the feed")
	}

	resp, page := c.fetch(http.MethodGet, "/d/"+match[1])

	// The token is in the URL, so it must not be cached or passed onward.
	if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	if rp := resp.Header.Get("Referrer-Policy"); rp != "no-referrer" {
		t.Errorf("Referrer-Policy = %q, want no-referrer", rp)
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") {
		t.Errorf("CSP = %q, want default-src 'none'", csp)
	}
	if !strings.Contains(resp.Header.Get("X-Robots-Tag"), "noindex") {
		t.Error("the page is not marked noindex")
	}

	// A third-party asset here would hand the URL, and with it the
	// capability, to whoever served it.
	for _, bad := range []string{"http://", "https://", "<script"} {
		if strings.Contains(page, bad) {
			t.Errorf("the confirmation page references %q; it must load nothing", bad)
		}
	}
}

func TestPostOnCompletionLinkCompletesAndIsIdempotent(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()
	c.seedTask(hh, "Bins out")

	url := c.feedFor(hh, true)
	_, raw := c.fetch(http.MethodGet, url[strings.Index(url, "/feed/"):])
	feed := unfold(raw)
	token := completionLinkPattern.FindStringSubmatch(feed)[1]

	post := func() (*http.Response, string) {
		req, _ := http.NewRequest(http.MethodPost, c.server.URL+"/d/"+token, nil)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		resp, err := c.http.Do(req)
		if err != nil {
			t.Fatalf("POST: %v", err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp, string(raw)
	}

	resp, page := post()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST completion = %d: %s", resp.StatusCode, page)
	}
	if !strings.Contains(page, "Done") {
		t.Errorf("completion page does not confirm: %s", page)
	}

	// Following the link twice must be harmless. Users do it, and so do
	// clients that retry.
	resp, page = post()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("replayed POST = %d", resp.StatusCode)
	}
	if !strings.Contains(page, "Already done") {
		t.Errorf("a replayed completion was not reported as already done: %s", page)
	}
}

func TestCrossSiteCompletionIsRefused(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()
	c.seedTask(hh, "Bins out")

	url := c.feedFor(hh, true)
	_, raw := c.fetch(http.MethodGet, url[strings.Index(url, "/feed/"):])
	feed := unfold(raw)
	token := completionLinkPattern.FindStringSubmatch(feed)[1]

	req, _ := http.NewRequest(http.MethodPost, c.server.URL+"/d/"+token, nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	resp, err := c.http.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("cross-site completion = %d, want 403", resp.StatusCode)
	}
}

// TestRescheduleRetiresLinksAlreadyPublished covers the case the plan called
// out: a token printed into a calendar event before an edit must stop working.
func TestRescheduleRetiresLinksAlreadyPublished(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	resp, task := c.do(http.MethodPost, "/api/v1/households/"+hh+"/tasks", map[string]any{
		"title": "Bins out",
		"schedule": map[string]any{
			"kind": "fixed", "local_time": "07:00", "rrule": "FREQ=WEEKLY;BYDAY=TU",
		},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create task = %d %v", resp.StatusCode, task)
	}
	taskID := task["id"].(string)

	url := c.feedFor(hh, true)
	_, raw := c.fetch(http.MethodGet, url[strings.Index(url, "/feed/"):])
	feed := unfold(raw)
	token := completionLinkPattern.FindStringSubmatch(feed)[1]

	// The link is live before the edit.
	if resp, _ := c.fetch(http.MethodGet, "/d/"+token); resp.StatusCode != http.StatusOK {
		t.Fatalf("link before reschedule = %d, want 200", resp.StatusCode)
	}

	resp, _ = c.do(http.MethodPut, "/api/v1/households/"+hh+"/tasks/"+taskID+"/schedule", map[string]any{
		"kind": "fixed", "local_time": "07:00", "rrule": "FREQ=WEEKLY;BYDAY=TH",
	})
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("reschedule = %d", resp.StatusCode)
	}

	// After the edit the old link must be gone, and must say why rather than
	// returning a bare 404 that reads as a broken app.
	resp, page := c.fetch(http.MethodGet, "/d/"+token)
	if resp.StatusCode != http.StatusGone {
		t.Errorf("link after reschedule = %d, want 410", resp.StatusCode)
	}
	if !strings.Contains(page, "no longer") {
		t.Errorf("the retired link gives no explanation: %s", page)
	}

	// And it must not be completable.
	req, _ := http.NewRequest(http.MethodPost, c.server.URL+"/d/"+token, nil)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	postResp, err := c.http.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer postResp.Body.Close()
	if postResp.StatusCode == http.StatusOK {
		t.Error("a retired completion link still completed the occurrence")
	}
}

func TestFeedListNeverLeaksTheSecret(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	url := c.feedFor(hh, true)
	secret := url[strings.LastIndex(url, "/feed/")+len("/feed/"):]

	_, listing := c.fetch(http.MethodGet, "/api/v1/households/"+hh+"/feeds")
	// The URL is shown once at creation. Being able to read it back would
	// make storing only the hash pointless.
	if strings.Contains(listing, strings.TrimSuffix(secret, ".ics")) {
		t.Error("the feed listing returned the feed secret")
	}
}

func TestRevokedFeedStopsAnswering(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	resp, body := c.do(http.MethodPost, "/api/v1/households/"+hh+"/feeds", map[string]any{
		"name": "Temporary", "scope": "household", "visibility": "private",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create feed = %d", resp.StatusCode)
	}
	feedID := body["id"].(string)
	path := body["url"].(string)
	path = path[strings.Index(path, "/feed/"):]

	if resp, _ := c.fetch(http.MethodGet, path); resp.StatusCode != http.StatusOK {
		t.Fatalf("feed before revoke = %d", resp.StatusCode)
	}

	resp, _ = c.do(http.MethodDelete, "/api/v1/households/"+hh+"/feeds/"+feedID, nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("revoke = %d", resp.StatusCode)
	}

	// The URL may be pasted anywhere, so revocation is the only way to take it
	// back.
	if resp, _ := c.fetch(http.MethodGet, path); resp.StatusCode != http.StatusNotFound {
		t.Errorf("revoked feed = %d, want 404", resp.StatusCode)
	}
}

// A missed chore stays visible in a calendar. With roll_overdue_events on,
// an open overdue occurrence is shown on today, even one missed long before
// the feed's look-back window.
func TestOverdueChoreRollsOntoToday(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	// The server clock is 2026-09-01; this is six weeks before it.
	resp, task := c.do(http.MethodPost, "/api/v1/households/"+hh+"/tasks", map[string]any{
		"title":    "Replace the furnace filter",
		"schedule": map[string]any{"kind": "one_time", "all_day": true, "due_on": "2026-07-20"},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create task: %d %v", resp.StatusCode, task)
	}
	occurrence := c.firstOccurrence(hh, task["id"].(string))
	if err := c.db.InHousehold(context.Background(), []string{hh}, func(tx pgx.Tx) error {
		_, err := tx.Exec(context.Background(),
			`UPDATE task_occurrences SET state = 'open' WHERE id = $1`, occurrence)
		return err
	}); err != nil {
		t.Fatalf("open occurrence: %v", err)
	}

	url := c.feedFor(hh, false)
	path := url[strings.Index(url, "/feed/"):]

	_, before := c.fetch(http.MethodGet, path)
	if strings.Contains(before, "Replace the furnace filter") {
		t.Fatal("with the setting off, a chore missed six weeks ago is still in the feed")
	}

	_, household := c.do(http.MethodGet, "/api/v1/households/"+hh+"/", nil)
	resp, updated := c.do(http.MethodPatch, "/api/v1/households/"+hh+"/", map[string]any{
		"name":                household["name"],
		"timezone":            household["timezone"],
		"unit_system":         household["unit_system"],
		"roll_overdue_events": true,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("enable roll_overdue_events: %d %v", resp.StatusCode, updated)
	}
	if updated["roll_overdue_events"] != true {
		t.Errorf("roll_overdue_events = %v, want true", updated["roll_overdue_events"])
	}

	_, after := c.fetch(http.MethodGet, path)
	feed := unfold(after)
	if !strings.Contains(feed, "Replace the furnace filter") {
		t.Fatal("the overdue chore is missing from the feed")
	}
	if !strings.Contains(feed, "DTSTART;VALUE=DATE:20260901") {
		t.Errorf("the overdue chore is not on today:\n%s", feed)
	}

	// Saving the form without the field leaves the setting alone.
	resp, renamed := c.do(http.MethodPatch, "/api/v1/households/"+hh+"/", map[string]any{
		"name": "Renamed", "timezone": household["timezone"], "unit_system": household["unit_system"],
	})
	if resp.StatusCode != http.StatusOK || renamed["roll_overdue_events"] != true {
		t.Errorf("a save without the field turned it off: %d %v", resp.StatusCode, renamed["roll_overdue_events"])
	}
}

// Archiving a chore takes it out of every calendar. It used to only stamp the
// task, so its next occurrence stayed planned and synced calendars kept it.
func TestArchivingAChoreRetiresItsOccurrences(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	resp, task := c.do(http.MethodPost, "/api/v1/households/"+hh+"/tasks", map[string]any{
		"title": "Replace the smoke alarm batteries",
		"schedule": map[string]any{
			"kind": "after_completion", "all_day": true, "due_on": "2026-10-01", "interval_days": 365,
		},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create task: %d %v", resp.StatusCode, task)
	}
	taskID := task["id"].(string)

	states := func() map[string]int {
		t.Helper()
		out := map[string]int{}
		if err := c.db.InHousehold(context.Background(), []string{hh}, func(tx pgx.Tx) error {
			rows, err := tx.Query(context.Background(),
				`SELECT state::text FROM task_occurrences WHERE task_id = $1`, taskID)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var s string
				if err := rows.Scan(&s); err != nil {
					return err
				}
				out[s]++
			}
			return rows.Err()
		}); err != nil {
			t.Fatalf("read occurrences: %v", err)
		}
		return out
	}

	patch := func(archived bool) {
		t.Helper()
		resp, body := c.do(http.MethodPatch, "/api/v1/households/"+hh+"/tasks/"+taskID,
			map[string]any{"archived": archived})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("archived=%v: %d %v", archived, resp.StatusCode, body)
		}
	}

	if got := states(); got["planned"] != 1 {
		t.Fatalf("before archiving: %v, want one planned occurrence", got)
	}

	patch(true)
	if got := states(); got["planned"]+got["open"]+got["snoozed"] != 0 || got["superseded"] != 1 {
		t.Errorf("after archiving: %v, want the occurrence superseded", got)
	}

	patch(false)
	if got := states(); got["planned"]+got["open"] != 1 {
		t.Errorf("after restoring: %v, want one live occurrence again", got)
	}
}
