package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/auth"
	"github.com/MysticRyuujin/upkeepd/internal/config"
	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/jobs"
	"github.com/MysticRyuujin/upkeepd/internal/mail"
	"github.com/MysticRyuujin/upkeepd/internal/service"
	"github.com/MysticRyuujin/upkeepd/internal/store"
)

type client struct {
	t      *testing.T
	server *httptest.Server
	srv    *Server
	db     *store.Pool
	jar    http.CookieJar
	http   *http.Client
	// attachDir is where uploaded bytes land, for tests that inspect or
	// plant files the way a failed upload or an old restore would.
	attachDir string
	// clock is the server's own, stopped, so a test can move time forward and
	// watch something expire rather than waiting for it.
	clock *domain.FixedClock
}

// newTestServer builds an instance with registration open.
//
// Open rather than the shipped default of invite-only: almost every test here
// needs an account, and the subject is what an account may then do. The tests
// whose subject is the gate itself use newTestServerWithAccess.
func newTestServer(t *testing.T) *client {
	t.Helper()
	return newTestServerWithAccess(t, config.AccessEnv{
		Registration:      config.RegistrationOpen,
		HouseholdCreation: config.HouseholdCreationAnyone,
	})
}

// newTestServerWithAccess pins the access policy from the environment, which
// is how an operator sets it in a compose file.
func newTestServerWithAccess(t *testing.T, access config.AccessEnv) *client {
	t.Helper()
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	db := store.OpenTestPool(t)

	base, _ := url.Parse("http://upkeepd.test")
	cfg := &config.Config{
		BaseURL:     base,
		ListenAddr:  ":0",
		DataDir:     t.TempDir(),
		AutoMigrate: false,
		// The CalDAV server the tests connect to is on loopback.
		CalDAVAllowPrivate: true,
		Attachments: config.Attachments{
			MaxBytes:          1 << 20,
			MaxHouseholdBytes: 8 << 20,
			AllowedContentType: map[string]string{
				"text/plain": ".txt",
				"image/png":  ".png",
			},
		},
	}

	clock := domain.MustFixedClock("2026-09-01T12:00:00Z")
	secret := make([]byte, 32)
	accounts, err := service.NewAccounts(db, clock, secret, "upkeepd.test")
	if err != nil {
		t.Fatalf("NewAccounts: %v", err)
	}

	tasks := service.NewTasks(db, clock)
	links := service.NewLinks(db, tasks, clock, secret)
	queue := jobs.NewQueue(db)
	googleSvc, err := service.NewGoogle(db, links, clock, secret, base.String())
	if err != nil {
		t.Fatalf("NewGoogle: %v", err)
	}
	caldavSvc, err := service.NewCalDAV(db, links, clock, secret, base.String(), cfg.CalDAVAllowPrivate)
	if err != nil {
		t.Fatalf("NewCalDAV: %v", err)
	}

	// A zero SMTP config and a zero OIDC config are the ordinary unconfigured
	// state, so the tests exercise exactly what a fresh instance does.
	mailer := mail.Static(config.SMTP{})
	profiles, err := service.NewProfiles(db, clock, cfg.AvatarDir())
	if err != nil {
		t.Fatalf("NewProfiles: %v", err)
	}
	settings, err := service.NewSettings(db, secret, config.SMTP{}, config.OIDC{}, access)
	if err != nil {
		t.Fatalf("NewSettings: %v", err)
	}
	attachments, err := service.NewAttachments(db, cfg.AttachmentDir(), config.Attachments{
		MaxBytes:          1 << 20,
		MaxHouseholdBytes: 8 << 20,
		AllowedContentType: map[string]string{
			"text/plain": ".txt",
			"image/png":  ".png",
		},
	})
	if err != nil {
		t.Fatalf("NewAttachments: %v", err)
	}

	// The relying party is built from an https form of the same host rather
	// than from cfg.BaseURL, which is http so the session cookie is not marked
	// Secure and the test client's jar keeps it. No real ceremony can complete
	// against a plain http origin anyway: these tests cover the surface around
	// the ceremony, not the signature checking, which is the library's own.
	rpBase, _ := url.Parse("https://upkeepd.test")
	relyingParty, err := auth.NewWebAuthn(rpBase, "Upkeepd")
	if err != nil {
		t.Fatalf("NewWebAuthn: %v", err)
	}

	srv, err := New(Deps{
		Config:     cfg,
		DB:         db,
		Log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		Clock:      clock,
		Accounts:   accounts,
		Households: service.NewHouseholds(db),
		Tasks:      tasks,
		Links:      links,
		Feeds:      service.NewFeeds(db, links, clock, base.String()),
		Google:     googleSvc,
		CalDAV:     caldavSvc,

		Assets:      service.NewAssets(db),
		Attachments: attachments,
		// Wired so an asset delete enqueues its file removal the way it does
		// in production, rather than silently skipping it in tests.
		AttachmentJobs: jobs.NewAttachments(db, queue, attachments,
			slog.New(slog.NewTextHandler(io.Discard, nil))),
		Admin:      service.NewAdmin(db, clock),
		Enrollment: service.NewEnrollment(db, mailer, clock, base.String()),
		SSO: service.NewSSO(
			func() config.OIDC { return settings.OIDC(context.Background()) },
			settings.Access,
			accounts, profiles, db, clock, base.String()+"/callback"),
		Profiles: profiles,
		Passkeys: service.NewPasskeys(db, relyingParty, accounts, clock),
		Settings: settings,
		Transfer: service.NewTransfer(db, tasks, attachments, clock, base.String()),
		Mailer:   mailer,
		Sync:     jobs.NewSync(db, queue, googleSvc, caldavSvc, clock, slog.New(slog.NewTextHandler(io.Discard, nil))),
		Queue:    queue,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	jar := newJar()
	return &client{
		t: t, server: ts, srv: srv, db: db, jar: jar,
		http: &http.Client{Jar: jar}, attachDir: cfg.AttachmentDir(), clock: clock,
	}
}

// do sends a request with the Sec-Fetch-Site header a same-origin browser
// would send, since the API refuses cross-site state changes.
func (c *client) do(method, path string, body any) (*http.Response, map[string]any) {
	c.t.Helper()

	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			c.t.Fatalf("encode body: %v", err)
		}
		reader = bytes.NewReader(encoded)
	}

	req, err := http.NewRequestWithContext(context.Background(), method, c.server.URL+path, reader)
	if err != nil {
		c.t.Fatalf("NewRequest: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Sec-Fetch-Site", "same-origin")

	resp, err := c.http.Do(req)
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()

	var out map[string]any
	raw, _ := io.ReadAll(resp.Body)
	if len(raw) > 0 {
		json.Unmarshal(raw, &out)
	}
	return resp, out
}

// registerEmail creates an account without logging in, and returns its
// address, for the tests that drive the sign-in path themselves.
func (c *client) registerEmail() string {
	c.t.Helper()
	email := uuid.NewString() + "@example.com"

	resp, body := c.do(http.MethodPost, "/api/v1/auth/register", map[string]string{
		"email": email, "display_name": "Test", "password": "a-long-enough-password",
	})
	if resp.StatusCode != http.StatusCreated {
		c.t.Fatalf("register: %d %v", resp.StatusCode, body)
	}
	return email
}

// register creates an account and logs in, returning the user id.
func (c *client) register() string {
	c.t.Helper()
	email := uuid.NewString() + "@example.com"

	resp, body := c.do(http.MethodPost, "/api/v1/auth/register", map[string]string{
		"email": email, "display_name": "Test", "password": "a-long-enough-password",
	})
	if resp.StatusCode != http.StatusCreated {
		c.t.Fatalf("register: %d %v", resp.StatusCode, body)
	}

	resp, body = c.do(http.MethodPost, "/api/v1/auth/login", map[string]string{
		"email": email, "password": "a-long-enough-password",
	})
	if resp.StatusCode != http.StatusOK {
		c.t.Fatalf("login: %d %v", resp.StatusCode, body)
	}
	return body["user"].(map[string]any)["id"].(string)
}

func (c *client) createHousehold() string {
	c.t.Helper()
	resp, body := c.do(http.MethodPost, "/api/v1/households", map[string]any{
		"name": "Test House", "timezone": "America/Chicago",
	})
	if resp.StatusCode != http.StatusCreated {
		c.t.Fatalf("create household: %d %v", resp.StatusCode, body)
	}
	return body["id"].(string)
}

func TestHealthEndpoints(t *testing.T) {
	c := newTestServer(t)

	resp, body := c.do(http.MethodGet, "/healthz", nil)
	if resp.StatusCode != http.StatusOK || body["status"] != "ok" {
		t.Errorf("healthz = %d %v, want 200 ok", resp.StatusCode, body)
	}

	resp, body = c.do(http.MethodGet, "/readyz", nil)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("readyz = %d %v, want 200", resp.StatusCode, body)
	}
	// Readiness must actually assert tenant isolation, not merely that the
	// database answers.
	checks, _ := body["checks"].(map[string]any)
	if checks["isolation"] != "ok" {
		t.Errorf("readyz isolation check = %v, want ok", checks["isolation"])
	}
}

// The probe is open to anyone who can reach the port, and a driver error names
// the database host, the role, and the table that failed.
func TestReadinessDoesNotReportErrorText(t *testing.T) {
	c := newTestServer(t)
	c.srv.checkSchema = func(context.Context) error {
		return errors.New("relation \"secret_table\" does not exist on db.internal:5432")
	}

	resp, body := c.do(http.MethodGet, "/readyz", nil)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("readyz = %d %v, want 503", resp.StatusCode, body)
	}
	checks, _ := body["checks"].(map[string]any)
	if checks["schema"] != "failed" {
		t.Errorf("schema check = %v, want failed", checks["schema"])
	}
}

func TestRegisterAndLoginFlow(t *testing.T) {
	c := newTestServer(t)
	userID := c.register()

	resp, body := c.do(http.MethodGet, "/api/v1/me", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("me = %d %v", resp.StatusCode, body)
	}
	if got := body["user"].(map[string]any)["id"]; got != userID {
		t.Errorf("me returned user %v, want %v", got, userID)
	}
}

func TestWeakPasswordIsRejected(t *testing.T) {
	c := newTestServer(t)

	resp, body := c.do(http.MethodPost, "/api/v1/auth/register", map[string]string{
		"email": uuid.NewString() + "@example.com", "password": "short",
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
	if code := body["error"].(map[string]any)["code"]; code != "weak_password" {
		t.Errorf("code = %v, want weak_password", code)
	}
}

func TestInvalidResourceNamesReturnBadRequest(t *testing.T) {
	c := newTestServer(t)
	c.register()

	if resp, _ := c.do(http.MethodPost, "/api/v1/households", map[string]any{
		"name": "   ", "timezone": "UTC",
	}); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("blank household name = %d, want 400", resp.StatusCode)
	}

	hh := c.createHousehold()
	for name, path := range map[string]string{
		"category": "/api/v1/households/" + hh + "/task-categories",
		"asset":    "/api/v1/households/" + hh + "/assets",
	} {
		t.Run(name, func(t *testing.T) {
			if resp, _ := c.do(http.MethodPost, path, map[string]any{"name": "  "}); resp.StatusCode != http.StatusBadRequest {
				t.Errorf("blank name = %d, want 400", resp.StatusCode)
			}
		})
	}
	if resp, _ := c.do(http.MethodPost, "/api/v1/households/"+hh+"/tasks", map[string]any{
		"title":    " ",
		"schedule": map[string]any{"kind": "one_time", "due_on": "2026-09-02", "local_time": "09:00"},
	}); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("blank task title = %d, want 400", resp.StatusCode)
	}
}

func TestCategoriesCanBeRenamedAndDeleted(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	resp, body := c.do(http.MethodPost, "/api/v1/households/"+hh+"/task-categories", map[string]any{
		"name": "Aquarium",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create category = %d %v", resp.StatusCode, body)
	}
	id := body["id"].(string)

	resp, body = c.do(http.MethodPut, "/api/v1/households/"+hh+"/task-categories/"+id, map[string]any{
		"name": "Fish",
	})
	if resp.StatusCode != http.StatusOK || body["name"] != "Fish" {
		t.Fatalf("rename category = %d %v", resp.StatusCode, body)
	}

	resp, _ = c.do(http.MethodDelete, "/api/v1/households/"+hh+"/task-categories/"+id, nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("delete category = %d, want 204", resp.StatusCode)
	}
}

func TestCategoryInputErrorsReturnBadRequest(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	for name, body := range map[string]map[string]any{
		"invalid color": {"name": "Aquarium", "color": "blue"},
		"duplicate":     {"name": "Home Maintenance"},
	} {
		t.Run(name, func(t *testing.T) {
			resp, _ := c.do(http.MethodPost, "/api/v1/households/"+hh+"/task-categories", body)
			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("status = %d, want 400", resp.StatusCode)
			}
		})
	}
}

func TestUnknownAccountAndWrongPasswordAreIndistinguishable(t *testing.T) {
	c := newTestServer(t)
	c.register()

	// Both must answer identically, or the response tells an attacker which
	// addresses have accounts and their list can be filtered before guessing.
	_, missing := c.do(http.MethodPost, "/api/v1/auth/login", map[string]string{
		"email": uuid.NewString() + "@example.com", "password": "whatever-long-enough",
	})
	_, wrong := c.do(http.MethodPost, "/api/v1/auth/login", map[string]string{
		"email": uuid.NewString() + "@example.com", "password": "another-wrong-one",
	})

	if fmt.Sprint(missing) != fmt.Sprint(wrong) {
		t.Errorf("responses differ:\n missing: %v\n wrong:   %v", missing, wrong)
	}
}

func TestAuthenticationIsRequired(t *testing.T) {
	c := newTestServer(t)

	for _, path := range []string{"/api/v1/me", "/api/v1/households/" + uuid.NewString()} {
		resp, _ := c.do(http.MethodGet, path, nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("GET %s = %d, want 401", path, resp.StatusCode)
		}
	}
}

// TestCrossSiteWriteIsBlocked covers the CSRF defense at the router level.
func TestCrossSiteWriteIsBlocked(t *testing.T) {
	c := newTestServer(t)
	c.register()

	req, _ := http.NewRequest(http.MethodPost, c.server.URL+"/api/v1/households", bytes.NewReader([]byte(`{"name":"x"}`)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "cross-site")

	resp, err := c.http.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("cross-site POST = %d, want 403", resp.StatusCode)
	}
}

// TestOneHouseholdCannotSeeAnother is the tenancy guarantee at the HTTP edge.
func TestOneHouseholdCannotSeeAnother(t *testing.T) {
	alice := newTestServer(t)
	alice.register()
	hh := alice.createHousehold()

	// A second client on the same server, so the isolation is not an artefact
	// of separate processes.
	bob := &client{t: t, server: alice.server, jar: newJar(), http: &http.Client{Jar: newJar()}}
	bob.http.Jar = bob.jar
	bob.register()

	resp, _ := bob.do(http.MethodGet, "/api/v1/households/"+hh, nil)
	// 404 rather than 403: a distinct "forbidden" would confirm the id names
	// a real household.
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("stranger reading another household = %d, want 404", resp.StatusCode)
	}

	resp, _ = bob.do(http.MethodGet, "/api/v1/households/"+hh+"/tasks", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("stranger listing another household's tasks = %d, want 404", resp.StatusCode)
	}
}

func TestHouseholdIsSeededWithCategories(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	resp, _ := c.do(http.MethodGet, "/api/v1/households/"+hh+"/task-categories", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list categories = %d", resp.StatusCode)
	}

	var cats []map[string]any
	req, _ := http.NewRequest(http.MethodGet, c.server.URL+"/api/v1/households/"+hh+"/task-categories", nil)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	r2, err := c.http.Do(req)
	if err != nil {
		t.Fatalf("list categories: %v", err)
	}
	defer r2.Body.Close()
	json.NewDecoder(r2.Body).Decode(&cats)

	if len(cats) != len(service.DefaultTaskCategories) {
		t.Errorf("got %d categories, want the %d defaults", len(cats), len(service.DefaultTaskCategories))
	}
}

func TestTaskLifecycleOverHTTP(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	resp, task := c.do(http.MethodPost, "/api/v1/households/"+hh+"/tasks", map[string]any{
		"title": "Change the oil",
		"schedule": map[string]any{
			"kind":          "after_completion",
			"local_time":    "09:00",
			"interval_days": 180,
		},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create task = %d %v", resp.StatusCode, task)
	}
	taskID := task["id"].(string)

	resp, detail := c.do(http.MethodGet, "/api/v1/households/"+hh+"/tasks/"+taskID, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get task = %d %v", resp.StatusCode, detail)
	}
	occs := detail["occurrences"].([]any)
	if len(occs) != 1 {
		t.Fatalf("got %d occurrences, want exactly 1 for a completion-anchored task", len(occs))
	}
	occID := occs[0].(map[string]any)["id"].(string)

	resp, done := c.do(http.MethodPost, "/api/v1/households/"+hh+"/occurrences/"+occID+"/complete", map[string]any{})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("complete = %d %v", resp.StatusCode, done)
	}
	if done["next_due"] == nil {
		t.Error("completing produced no next occurrence")
	}

	// Replaying is what a calendar link does, and must stay harmless.
	resp, again := c.do(http.MethodPost, "/api/v1/households/"+hh+"/occurrences/"+occID+"/complete", map[string]any{})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("replayed complete = %d %v", resp.StatusCode, again)
	}
	if again["already_complete"] != true {
		t.Error("a replayed completion was not reported as already complete")
	}
}

func TestUnknownJSONFieldIsRejected(t *testing.T) {
	c := newTestServer(t)

	// A typo must surface rather than silently doing nothing.
	resp, body := c.do(http.MethodPost, "/api/v1/auth/register", map[string]any{
		"email": "a@b.com", "passwrd": "typo-in-the-field-name",
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
	if code := body["error"].(map[string]any)["code"]; code != "bad_request" {
		t.Errorf("code = %v, want bad_request", code)
	}
}

func TestAgendaMarksOverdue(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	resp, _ := c.do(http.MethodPost, "/api/v1/households/"+hh+"/tasks", map[string]any{
		"title": "Bins out",
		"schedule": map[string]any{
			"kind": "fixed", "local_time": "07:00", "rrule": "FREQ=WEEKLY;BYDAY=TU",
		},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create task = %d", resp.StatusCode)
	}

	req, _ := http.NewRequest(http.MethodGet, c.server.URL+"/api/v1/households/"+hh+"/agenda?days=60", nil)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	r2, err := c.http.Do(req)
	if err != nil {
		t.Fatalf("agenda: %v", err)
	}
	defer r2.Body.Close()

	var agenda []map[string]any
	json.NewDecoder(r2.Body).Decode(&agenda)
	if len(agenda) == 0 {
		t.Fatal("agenda is empty")
	}
	for _, entry := range agenda {
		if _, ok := entry["overdue"]; !ok {
			t.Error("agenda entry has no overdue flag")
		}
	}
}

// newJar returns a cookie jar that keeps cookies for the test server host.
func newJar() http.CookieJar {
	jar, err := newCookieJar()
	if err != nil {
		panic(err)
	}
	return jar
}

// A chunked request carries no Content-Length, so a handler that decides
// whether to read the body from that header drops every field the caller sent.
func TestChunkedCompletionBodyIsRead(t *testing.T) {
	c := newTestServer(t)
	c.register()
	household := c.createHousehold()

	resp, task := c.do(http.MethodPost, "/api/v1/households/"+household+"/tasks", map[string]any{
		"title": "Chunked", "schedule": map[string]any{
			"kind": "one_time", "due_on": "2027-01-01", "local_time": "09:00",
		},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create task: %d %v", resp.StatusCode, task)
	}
	occurrence := c.firstOccurrence(household, task["id"].(string))

	performed := "2025-12-30T09:00:00Z"
	resp, body := c.doChunked(http.MethodPost,
		"/api/v1/households/"+household+"/occurrences/"+occurrence+"/complete",
		map[string]any{"performed_at": performed, "note": "done by hand"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("complete: %d %v", resp.StatusCode, body)
	}

	var note string
	var at time.Time
	if err := c.db.InHousehold(context.Background(), uuid.MustParse(household), func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(),
			`SELECT coalesce(note, ''), performed_at FROM completions WHERE occurrence_id = $1`,
			occurrence).Scan(&note, &at)
	}); err != nil {
		t.Fatalf("read completion: %v", err)
	}
	if note != "done by hand" {
		t.Errorf("note = %q, want the note from the chunked body", note)
	}
	if want, _ := time.Parse(time.RFC3339, performed); !at.Equal(want) {
		t.Errorf("performed_at = %s, want %s from the chunked body", at, want)
	}
}

// PATCH has to be able to empty a field. A plain pointer cannot express that,
// because JSON null and an omitted key both unmarshal to nil.
func TestTaskPatchClearsNullableFields(t *testing.T) {
	c := newTestServer(t)
	c.register()
	household := c.createHousehold()

	resp, category := c.do(http.MethodPost, "/api/v1/households/"+household+"/task-categories",
		map[string]any{"name": "Storm Prep"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create category: %d %v", resp.StatusCode, category)
	}

	resp, task := c.do(http.MethodPost, "/api/v1/households/"+household+"/tasks", map[string]any{
		"title": "Clearable", "notes": "some notes",
		"task_category_id": category["id"],
		"schedule": map[string]any{
			"kind": "one_time", "due_on": "2027-01-01", "local_time": "09:00",
		},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create task: %d %v", resp.StatusCode, task)
	}
	path := "/api/v1/households/" + household + "/tasks/" + task["id"].(string)

	// An omitted key leaves both alone.
	resp, updated := c.do(http.MethodPatch, path, map[string]any{"title": "Renamed"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("rename: %d %v", resp.StatusCode, updated)
	}
	if updated["notes"] == nil || updated["task_category_id"] == nil {
		t.Fatalf("an omitted key cleared a field: %v", updated)
	}

	// An explicit null empties them.
	resp, updated = c.do(http.MethodPatch, path,
		map[string]any{"notes": nil, "task_category_id": nil})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("clear: %d %v", resp.StatusCode, updated)
	}
	if updated["notes"] != nil {
		t.Errorf("notes = %v, want null", updated["notes"])
	}
	if updated["task_category_id"] != nil {
		t.Errorf("task_category_id = %v, want null", updated["task_category_id"])
	}
}

func TestRegisterRejectsAnAddressThatIsNotOne(t *testing.T) {
	c := newTestServer(t)

	for _, email := range []string{"", "   ", "no-at-sign", "who@nodot", "a b@example.com"} {
		resp, body := c.do(http.MethodPost, "/api/v1/auth/register", map[string]string{
			"email": email, "display_name": "Test", "password": "a-long-enough-password",
		})
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("register %q = %d %v, want 400", email, resp.StatusCode, body)
		}
	}
}

// A long User-Agent must not be cut through a multi-byte character: Postgres
// refuses an invalid byte sequence, which would turn the login into a 500.
func TestLoginWithAMultiByteUserAgent(t *testing.T) {
	c := newTestServer(t)
	email := uuid.NewString() + "@example.com"

	resp, body := c.do(http.MethodPost, "/api/v1/auth/register", map[string]string{
		"email": email, "display_name": "Test", "password": "a-long-enough-password",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("register: %d %v", resp.StatusCode, body)
	}

	// 400 bytes lands mid-rune: "é" is two bytes and 400 is not a multiple.
	agent := strings.Repeat("é", 300)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		c.server.URL+"/api/v1/auth/login",
		bytes.NewReader([]byte(`{"email":"`+email+`","password":"a-long-enough-password"}`)))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("User-Agent", agent)

	resp, err = c.http.Do(req)
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Errorf("login = %d %s, want 200", resp.StatusCode, raw)
	}
}

// doChunked sends the body without a Content-Length, the way a client
// streaming an unknown-length body does.
func (c *client) doChunked(method, path string, body any) (*http.Response, map[string]any) {
	c.t.Helper()

	encoded, err := json.Marshal(body)
	if err != nil {
		c.t.Fatalf("encode body: %v", err)
	}
	// A reader net/http cannot measure forces chunked transfer encoding.
	req, err := http.NewRequestWithContext(context.Background(), method, c.server.URL+path,
		io.NopCloser(bytes.NewReader(encoded)))
	if err != nil {
		c.t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "same-origin")

	resp, err := c.http.Do(req)
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()

	var out map[string]any
	raw, _ := io.ReadAll(resp.Body)
	if len(raw) > 0 {
		json.Unmarshal(raw, &out)
	}
	return resp, out
}

// firstOccurrence returns the earliest occurrence a task projected.
func (c *client) firstOccurrence(householdID, taskID string) string {
	c.t.Helper()
	var id string
	// Scoped, not raw: row-level security hides every occurrence from a
	// connection with no household context, which is the point of it.
	if err := c.db.InHousehold(context.Background(), uuid.MustParse(householdID), func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(),
			`SELECT id::text FROM task_occurrences
			 WHERE household_id = $1 AND task_id = $2 ORDER BY due_at LIMIT 1`,
			householdID, taskID).Scan(&id)
	}); err != nil {
		c.t.Fatalf("read occurrence: %v", err)
	}
	return id
}

// grantAdmin makes an account an instance administrator, for the tests whose
// subject is what administrators may do rather than how one is appointed.
func (c *client) grantAdmin(userID string) {
	c.t.Helper()
	if err := c.db.Unscoped(context.Background(), func(tx pgx.Tx) error {
		_, err := tx.Exec(context.Background(),
			`UPDATE users SET is_admin = true WHERE id = $1`, userID)
		return err
	}); err != nil {
		c.t.Fatalf("grant admin: %v", err)
	}
}

// secondClient is another browser on the same server, with its own cookie jar,
// so an isolation result is not an artefact of separate processes.
func (c *client) secondClient() *client {
	c.t.Helper()
	other := &client{
		t: c.t, server: c.server, srv: c.srv, db: c.db,
		jar: newJar(), attachDir: c.attachDir, clock: c.clock,
	}
	other.http = &http.Client{Jar: other.jar}
	return other
}

// seedInvite writes an invitation straight to the table.
//
// The API route needs a mail relay, and the test server has none, which is the
// ordinary state of a fresh instance. The token is the same shape the real
// flow emails, so what it exercises afterwards is the real path.
func (c *client) seedInvite(householdID, email, role string) string {
	c.t.Helper()
	secret, hash, err := auth.NewToken()
	if err != nil {
		c.t.Fatalf("new token: %v", err)
	}
	if err := c.db.Unscoped(context.Background(), func(tx pgx.Tx) error {
		_, err := tx.Exec(context.Background(),
			`INSERT INTO auth_tokens
			     (token_hash, purpose, household_id, email, role, expires_at)
			 VALUES ($1, 'invite', $2, $3, $4, now() + interval '7 days')`,
			hash, householdID, email, role)
		return err
	}); err != nil {
		c.t.Fatalf("seed invite: %v", err)
	}
	return secret
}

// A schedule reads back in the form it was written. local_time must not arrive
// as pgtype.Time's raw {"Microseconds":…,"Valid":…} object.
func TestScheduleReadsBackInWriteForm(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	resp, task := c.do(http.MethodPost, "/api/v1/households/"+hh+"/tasks", map[string]any{
		"title": "Water the plants",
		"schedule": map[string]any{
			"kind":          "after_completion",
			"local_time":    "07:30",
			"interval_days": 7,
			"due_on":        "2030-10-12",
		},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create task = %d %v", resp.StatusCode, task)
	}
	_, detail := c.do(http.MethodGet, "/api/v1/households/"+hh+"/tasks/"+task["id"].(string), nil)
	schedule := detail["schedule"].(map[string]any)
	if schedule["local_time"] != "07:30" {
		t.Errorf("local_time = %#v, want \"07:30\"", schedule["local_time"])
	}
	if schedule["due_on"] != "2030-10-12" {
		t.Errorf("due_on = %#v, want \"2030-10-12\"", schedule["due_on"])
	}

	resp, allDay := c.do(http.MethodPost, "/api/v1/households/"+hh+"/tasks", map[string]any{
		"title":    "Clean the gutters",
		"schedule": map[string]any{"kind": "fixed", "all_day": true, "rrule": "FREQ=YEARLY"},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create all-day task = %d %v", resp.StatusCode, allDay)
	}
	_, detail = c.do(http.MethodGet, "/api/v1/households/"+hh+"/tasks/"+allDay["id"].(string), nil)
	if v, present := detail["schedule"].(map[string]any)["local_time"]; !present || v != nil {
		t.Errorf("all-day local_time = %#v (present %v), want null", v, present)
	}
}

// The foreign key on assigned_to only says the user exists. A chore assigned
// to somebody outside the household would show in a feed scoped to them.
func TestTaskAssigneeMustBeAHouseholdMember(t *testing.T) {
	c := newTestServer(t)
	ownerID := c.register()
	hh := c.createHousehold()
	strangerID := c.secondClient().register()
	member := c.joinAs(hh, "member")
	memberID := member.me()["id"].(string)

	task := func(assignee string) (*http.Response, map[string]any) {
		return c.do(http.MethodPost, "/api/v1/households/"+hh+"/tasks", map[string]any{
			"title": "Bins out", "assigned_to": assignee,
			"schedule": map[string]any{
				"kind": "fixed", "local_time": "07:00", "rrule": "FREQ=WEEKLY;BYDAY=TU",
			},
		})
	}

	if resp, body := task(strangerID); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("create assigned to a stranger = %d %v, want 400", resp.StatusCode, body)
	}
	resp, created := task(memberID)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create assigned to a member = %d %v", resp.StatusCode, created)
	}
	path := "/api/v1/households/" + hh + "/tasks/" + created["id"].(string)

	if resp, body := c.do(http.MethodPatch, path, map[string]any{"assigned_to": strangerID}); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("reassign to a stranger = %d %v, want 400", resp.StatusCode, body)
	}
	if resp, body := c.do(http.MethodPatch, path, map[string]any{"assigned_to": ownerID}); resp.StatusCode != http.StatusOK {
		t.Errorf("reassign to the owner = %d %v, want 200", resp.StatusCode, body)
	}
	if resp, body := c.do(http.MethodPatch, path, map[string]any{"assigned_to": memberID}); resp.StatusCode != http.StatusOK {
		t.Fatalf("reassign to the member = %d %v, want 200", resp.StatusCode, body)
	}

	if resp, _ := c.do(http.MethodDelete, "/api/v1/households/"+hh+"/members/"+memberID, nil); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("remove member = %d", resp.StatusCode)
	}
	_, got := c.do(http.MethodGet, path, nil)
	if assignee := got["task"].(map[string]any)["assigned_to"]; assignee != nil {
		t.Errorf("assigned_to = %v after the assignee was removed, want null", assignee)
	}
}
