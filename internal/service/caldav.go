package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/MysticRyuujin/upkeepd/internal/auth"
	"github.com/MysticRyuujin/upkeepd/internal/calendar/caldav"
	"github.com/MysticRyuujin/upkeepd/internal/calendar/ics"
	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/notify"
	"github.com/MysticRyuujin/upkeepd/internal/store"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// iCloudHost is Apple's CalDAV endpoint.
//
// iCloud accepts an app-specific password and serves events fine, but
// Reminders upgraded on the primary account are not reachable over CalDAV. So
// completion on iCloud rests on the link inside the event, not on VTODO, and
// the UI says so rather than letting people expect otherwise.
const iCloudHost = "caldav.icloud.com"

// CalDAV owns connections to CalDAV servers.
type CalDAV struct {
	db      *store.Pool
	links   *Links
	clock   domain.Clock
	cipher  *auth.Cipher
	baseURL string
	// allowPrivate is the operator's permission for servers on a private
	// network. An account's own flag counts only while this is set.
	allowPrivate bool
}

func NewCalDAV(
	db *store.Pool, links *Links, clock domain.Clock, instanceSecret []byte, baseURL string, allowPrivate bool,
) (*CalDAV, error) {
	if clock == nil {
		clock = domain.SystemClock()
	}
	cipher, err := auth.NewCipher(instanceSecret, "provider-credentials")
	if err != nil {
		return nil, err
	}
	return &CalDAV{
		db: db, links: links, clock: clock, cipher: cipher,
		baseURL:      strings.TrimSuffix(baseURL, "/"),
		allowPrivate: allowPrivate,
	}, nil
}

// ConnectInput describes a CalDAV server to connect.
type ConnectInput struct {
	HouseholdID uuid.UUID
	UserID      uuid.UUID
	DisplayName string
	ServerURL   string
	Username    string
	Password    string
	// AllowPrivate permits a server on a private network. Home lab users run
	// Nextcloud and Radicale on their own LAN, so this has to be possible, but
	// it is opt-in rather than the default.
	AllowPrivate bool
}

// httpClient builds a guarded client for a user-supplied server address.
//
// The address comes from a form, which makes the server a request proxy for
// whatever somebody types. The guard checks at dial time, because a hostname
// can resolve to a private address and DNS can change between a pre-flight
// check and the connection.
func (c *CalDAV) httpClient(allowPrivate bool) *http.Client {
	safe := notify.NewSafeClient(45*time.Second, allowPrivate)
	return safe.HTTPClient()
}

// plainHTTPClient is the client for an http server URL, or nil when the
// account may not use a private network. Basic auth sends the password in
// clear, so the client dials only private addresses.
func (c *CalDAV) plainHTTPClient(allowPrivate bool) *http.Client {
	if !allowPrivate {
		return nil
	}
	return notify.NewPrivateOnlyClient(45 * time.Second).HTTPClient()
}

// Connect verifies credentials and stores the account.
func (c *CalDAV) Connect(ctx context.Context, in ConnectInput) (dbgen.CalendarAccount, error) {
	if in.AllowPrivate && !c.allowPrivate {
		return dbgen.CalendarAccount{}, badInput(
			"this instance does not allow CalDAV servers on a private network. " +
				"Its operator can set UPKEEPD_CALDAV_ALLOW_PRIVATE.")
	}
	if err := notify.ValidateURL(in.ServerURL, in.AllowPrivate); err != nil {
		return dbgen.CalendarAccount{}, fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}

	client, err := caldav.New(caldav.Config{
		ServerURL:       in.ServerURL,
		Username:        in.Username,
		Password:        in.Password,
		HTTPClient:      c.httpClient(in.AllowPrivate),
		PlainHTTPClient: c.plainHTTPClient(in.AllowPrivate),
	})
	if err != nil {
		return dbgen.CalendarAccount{}, fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}

	// Prove the credentials work now rather than storing something that fails
	// silently on the first background sync.
	principal, err := client.Principal(ctx)
	if err != nil {
		if errors.Is(err, caldav.ErrUnauthorized) {
			return dbgen.CalendarAccount{}, fmt.Errorf(
				"%w: the server rejected that username or password", ErrInvalidInput)
		}
		return dbgen.CalendarAccount{}, fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	home, err := client.CalendarHome(ctx, principal)
	if err != nil {
		return dbgen.CalendarAccount{}, fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	// The one point where the credentials may move to another origin, and
	// only to the one the user's own server named as the calendar home.
	homeClient, err := client.ForHome(home)
	if err != nil {
		return dbgen.CalendarAccount{}, fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	calendars, err := homeClient.ListCalendars(ctx, home)
	if err != nil {
		return dbgen.CalendarAccount{}, fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}

	// The href comes from the server's response, and every later sync sends
	// the password to it, so it is held to the bound origin like any other.
	target := ""
	for _, cal := range calendars {
		if cal.SupportsVEVENT {
			if target, err = homeClient.Absolute(cal.Href); err != nil {
				return dbgen.CalendarAccount{}, fmt.Errorf("%w: %w", ErrInvalidInput, err)
			}
			break
		}
	}
	if target == "" {
		return dbgen.CalendarAccount{}, fmt.Errorf(
			"%w: that account has no calendar Upkeepd can write events to", ErrInvalidInput)
	}
	origin, path := splitBoundHref(target)
	var homeOrigin *string
	if homeClient == client {
		target = path
	} else {
		homeOrigin = &origin
	}

	accountID := uuid.New()
	sealed, err := c.cipher.Encrypt([]byte(in.Password), accountID[:])
	if err != nil {
		return dbgen.CalendarAccount{}, err
	}

	display := in.DisplayName
	if display == "" {
		display = in.Username
	}

	var account dbgen.CalendarAccount
	err = c.db.InHousehold(ctx, in.HouseholdID, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		// Beside the write, because discovery waited on the provider and the
		// user may have been demoted or removed in that time.
		if err := requireMember(ctx, q, in.HouseholdID, in.UserID, dbgen.MemberRoleAdmin); err != nil {
			return err
		}

		var err error
		account, err = q.UpsertCalendarAccount(ctx, dbgen.UpsertCalendarAccountParams{
			ID:          accountID,
			HouseholdID: in.HouseholdID,
			UserID:      &in.UserID,
			Provider:    dbgen.CalendarProviderCaldav,
			// The server URL plus the username identifies the account, so
			// reconnecting the same one updates rather than duplicates.
			ExternalID:  in.ServerURL + "|" + in.Username,
			DisplayName: display,
			// The password rides in the refresh token column: it is the
			// long-lived credential this provider has.
			RefreshToken:     sealed,
			Scopes:           []string{"caldav"},
			TargetCalendarID: &target,
			HomeOrigin:       homeOrigin,
			AllowPrivate:     in.AllowPrivate,
			// CalDAV decides from what the server advertises rather than from
			// a user choice, so this column says "whatever the server can
			// hold" and the sync narrows it.
			Surfaces: dbgen.CalendarSurfaceBoth,
		})
		if err != nil || account.ID == accountID {
			return err
		}

		// The ciphertext is bound to the row id, so an upsert onto an existing
		// row has to reseal or the password becomes undecryptable. In this
		// transaction, so the membership lock covers it.
		resealed, err := c.cipher.Encrypt([]byte(in.Password), account.ID[:])
		if err != nil {
			return err
		}
		account, err = q.ResealCalendarAccount(ctx, dbgen.ResealCalendarAccountParams{
			HouseholdID: in.HouseholdID, ID: account.ID, RefreshToken: resealed,
		})
		return err
	})
	if err != nil {
		return dbgen.CalendarAccount{}, err
	}
	return account, nil
}

// clientFor rebuilds a client for a stored account.
func (c *CalDAV) clientFor(account dbgen.CalendarAccount) (*caldav.Client, error) {
	server, username, ok := strings.Cut(account.ExternalID, "|")
	if !ok {
		return nil, errors.New("caldav account has a malformed identifier")
	}
	if account.RefreshToken == nil {
		return nil, ErrAccountDisconnected
	}
	password, err := c.cipher.Decrypt(account.RefreshToken, account.ID[:])
	if err != nil {
		return nil, fmt.Errorf("%w: stored credential cannot be decrypted", ErrAccountDisconnected)
	}

	// The choice made at connect time, not a blanket allowance. Dialling every
	// stored account with the guard off would honour the user's answer once
	// and then discard it: a public hostname that later resolves inside the
	// network would be handed this password on the next sync.
	//
	// And only while the operator still permits it, so turning the instance
	// setting off stops the accounts already connected.
	allowPrivate := account.AllowPrivate && c.allowPrivate
	bind := func(server string) (*caldav.Client, error) {
		client, err := caldav.New(caldav.Config{
			ServerURL:       server,
			Username:        username,
			Password:        string(password),
			HTTPClient:      c.httpClient(allowPrivate),
			PlainHTTPClient: c.plainHTTPClient(allowPrivate),
		})
		if err != nil || account.TargetCalendarID == nil {
			return client, err
		}
		if _, err := client.Absolute(*account.TargetCalendarID); err != nil {
			return nil, err
		}
		return client, nil
	}

	// The stored calendar is on the server the user typed, or on the calendar
	// home recorded when they connected. The password goes nowhere else,
	// whatever URL the row holds. A server typed as http may have named an
	// https home, which then still works without the private network.
	client, err := bind(server)
	if (errors.Is(err, caldav.ErrForeignOrigin) || errors.Is(err, caldav.ErrPlainHTTP)) &&
		account.HomeOrigin != nil {
		return bind(*account.HomeOrigin)
	}
	return client, err
}

// splitBoundHref reads a stored target calendar. A calendar on the server the
// user typed is stored as the path that server gave, and the origin is empty.
// One whose calendar home was on another origin is stored as a full URL, and
// that origin is then the only place a sync sends the password.
func splitBoundHref(target string) (origin, href string) {
	u, err := url.Parse(target)
	if err != nil || !u.IsAbs() {
		return "", target
	}
	return u.Scheme + "://" + u.Host, u.EscapedPath()
}

// IsApple reports an account on iCloud, whose limits differ.
func IsApple(account dbgen.CalendarAccount) bool {
	return strings.Contains(account.ExternalID, iCloudHost)
}

// Sync pushes occurrences to a CalDAV server and reads changes back.
//
// giveUp is set on the last attempt of a sync job. A change read from the
// server that still cannot be applied is then logged and dropped, so one
// object cannot hold the sync position, and the push behind it, for ever.
func (c *CalDAV) Sync(
	ctx context.Context, log *slog.Logger, account dbgen.CalendarAccount, giveUp bool,
) (SyncResult, error) {
	var res SyncResult

	client, err := c.clientFor(account)
	if err != nil {
		return res, err
	}
	if account.TargetCalendarID == nil || *account.TargetCalendarID == "" {
		return res, errors.New("caldav account has no target calendar")
	}
	_, calendarHref := splitBoundHref(*account.TargetCalendarID)

	if err := c.pull(ctx, log, client, account, calendarHref, giveUp, &res); err != nil {
		return res, err
	}
	// Before the push, so a chore that moved does not show twice.
	deleted, err := c.deleteTombstoned(ctx, log, client, account)
	res.Deleted += deleted
	if errors.Is(err, caldav.ErrUnauthorized) {
		c.markDisconnected(ctx, account, "the server rejected the stored credentials")
		return res, ErrAccountDisconnected
	}
	if err != nil {
		return res, err
	}
	if err := c.push(ctx, log, client, account, calendarHref, &res); err != nil {
		return res, err
	}
	return res, nil
}

func (c *CalDAV) push(
	ctx context.Context,
	log *slog.Logger,
	client *caldav.Client,
	account dbgen.CalendarAccount,
	calendarHref string,
	res *SyncResult,
) error {
	type work struct {
		occ   dbgen.TaskOccurrence
		body  string
		href  string
		prior *dbgen.ExternalEvent
	}
	var pending []work

	err := c.db.InHousehold(ctx, account.HouseholdID, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		now := c.clock.Now()

		household, err := q.GetHousehold(ctx, account.HouseholdID)
		if err != nil {
			return err
		}
		rows, err := q.FeedOccurrences(ctx, dbgen.FeedOccurrencesParams{
			HouseholdID:        account.HouseholdID,
			Since:              pgtype.Timestamptz{Time: now.Add(-7 * 24 * time.Hour), Valid: true},
			Until:              pgtype.Timestamptz{Time: now.Add(syncHorizon), Valid: true},
			IncludeOpenOverdue: household.RollOverdueEvents,
			MaxRows:            300,
		})
		if err != nil {
			return err
		}

		mappings, err := q.ListExternalEventsForAccount(ctx, dbgen.ListExternalEventsForAccountParams{
			HouseholdID: account.HouseholdID, AccountID: account.ID,
		})
		if err != nil {
			return err
		}
		priors := make(map[uuid.UUID]*dbgen.ExternalEvent, len(mappings))
		for i := range mappings {
			priors[*mappings[i].OccurrenceID] = &mappings[i]
		}

		existing := map[uuid.UUID]string{}
		for _, row := range rows {
			occ := row.TaskOccurrence
			state := domain.OccurrenceState(occ.State)
			if household.RollOverdueEvents {
				occ = rolledToToday(occ, now)
			}

			var notes []string
			if row.Task.Notes != nil && *row.Task.Notes != "" {
				notes = append(notes, *row.Task.Notes)
			}
			if !state.IsResolved() {
				secret, err := c.links.IssueFor(ctx, q, account.HouseholdID, household.LinkEpoch, occ.ID, occ.ScheduleRevisionID, existing)
				if err != nil {
					return err
				}
				// On iCloud this link is the only way to complete from a
				// calendar, because Reminders are not reachable over CalDAV.
				notes = append(notes, "Mark done: "+c.baseURL+"/d/"+secret)
			}

			start := occ.DueAt.Time
			end := start.Add(30 * time.Minute)
			if occ.WindowEndAt.Valid {
				end = occ.WindowEndAt.Time
			}
			if occ.AllDay {
				start, end = allDayBounds(occ)
			}

			body := ics.Render(ics.Calendar{
				Name:   "Upkeepd",
				Stored: true,
				Events: []ics.Event{{
					// Stable for the life of the occurrence. A CalDAV server
					// matches on UID, so changing it reads as delete plus
					// insert and loses any local edits.
					UID:         occ.ID.String() + "@upkeepd",
					Summary:     row.Task.Title,
					Description: strings.Join(notes, "\n\n"),
					Start:       start,
					End:         end,
					AllDay:      occ.AllDay,
					Timezone:    occ.DueTimezone,
					Created:     occ.CreatedAt.Time,
					Modified:    occ.UpdatedAt.Time,
					Cancelled:   state == domain.StateCancelled || state == domain.StateSuperseded,
					Completed:   state == domain.StateCompleted,
				}},
			})

			item := work{
				occ:   occ,
				body:  string(body),
				href:  strings.TrimSuffix(calendarHref, "/") + "/" + occ.ID.String() + ".ics",
				prior: priors[occ.ID],
			}
			if state.IsResolved() && item.prior == nil {
				// Its object was deleted when it closed, or never written.
				// Writing one now would put the deleted event back.
				continue
			}
			if state.IsResolved() && state != domain.StateCompleted {
				// A mapping recorded after the occurrence closed, by a push
				// that read it while it was open. The next pass deletes it.
				if err := q.TombstoneExternalEventByID(ctx, dbgen.TombstoneExternalEventByIDParams{
					HouseholdID: account.HouseholdID, ID: item.prior.ID,
				}); err != nil {
					return err
				}
				continue
			}
			pending = append(pending, item)
		}
		return nil
	})
	if err != nil {
		return err
	}

	for _, item := range pending {
		href := item.href
		if item.prior != nil {
			href = item.prior.ExternalID
		}
		sum := sha256.Sum256([]byte(item.body))
		hash := sum[:]

		// The server holds this object as it was last written: the pull clears
		// the hash when the server reports another validator. A mapping with
		// no validator gives the pull nothing to compare, so it is written.
		if item.prior != nil && item.prior.Etag != nil && !item.prior.RemoteDeletedAt.Valid &&
			bytes.Equal(item.prior.PayloadHash, hash) {
			continue
		}

		etag, created, err := writeObject(ctx, client, href, item.body, item.prior)
		switch {
		case errors.Is(err, caldav.ErrPreconditionFailed) && created:
			// The object is there and Upkeepd has no record of it: a write
			// whose response was lost. It is recorded with its current
			// validator, and the next pass updates it.
			current, getErr := client.Get(ctx, href)
			if getErr != nil {
				log.Warn("caldav get", "occurrence", item.occ.ID, "error", getErr)
				continue
			}
			etag = current.ETag
			hash = nil
		case errors.Is(err, caldav.ErrPreconditionFailed):
			// Somebody changed it on the server since it was read. The next
			// pull stores the new validator, and the push after it writes.
			log.Info("caldav conflict, deferring to the server copy",
				"occurrence", item.occ.ID, "href", href)
			continue
		case errors.Is(err, caldav.ErrUnauthorized):
			c.markDisconnected(ctx, account, "the server rejected the stored credentials")
			return ErrAccountDisconnected
		case err != nil:
			log.Warn("caldav put", "occurrence", item.occ.ID, "error", err)
			continue
		case created:
			res.Created++
		default:
			res.Updated++
		}

		occurrenceID := item.occ.ID
		if err := recordWrite(ctx, c.db, account, dbgen.UpsertExternalEventParams{
			HouseholdID:  account.HouseholdID,
			AccountID:    account.ID,
			OccurrenceID: &occurrenceID,
			ExternalID:   href,
			CalendarID:   calendarHref,
			Etag:         strOrNil(etag),
			PayloadHash:  hash,
		}); err != nil {
			return err
		}
	}
	return nil
}

// writeObject puts one object and returns the validator to store for it. An
// empty one means the server gave none, and the next write reads it first.
//
// created reports a write sent as a create: there is no mapping, or the object
// was deleted on the server, which is written again as on Google.
func writeObject(
	ctx context.Context, client *caldav.Client, href, body string, prior *dbgen.ExternalEvent,
) (etag string, created bool, err error) {
	create := prior == nil || prior.RemoteDeletedAt.Valid
	ifMatch := ""
	if !create {
		if prior.Etag != nil {
			ifMatch = caldav.IfMatch(*prior.Etag)
		}
		if ifMatch == "" {
			// No stored validator that If-Match can carry, so the current one
			// is read. A server that gives only a weak one gets an
			// unconditional write.
			current, err := client.Get(ctx, href)
			switch {
			case errors.Is(err, caldav.ErrNotFound):
				create = true
			case err != nil:
				return "", false, err
			default:
				ifMatch = caldav.IfMatch(current.ETag)
			}
		}
	}

	etag, err = client.Put(ctx, href, body, ifMatch, create)
	if err != nil {
		return "", create, err
	}
	if etag == "" {
		// Read back. The validator stored before this write no longer names
		// the object, so keeping it would refuse the next update.
		if current, err := client.Get(ctx, href); err == nil {
			etag = current.ETag
		}
	}
	return etag, create, nil
}

// deleteTombstoned removes from the server the objects of retired mappings,
// one batch of them, and reports how many it removed. A rejected credential
// comes back as caldav.ErrUnauthorized.
func (c *CalDAV) deleteTombstoned(
	ctx context.Context, log *slog.Logger, client *caldav.Client, account dbgen.CalendarAccount,
) (int, error) {
	pending, err := tombstonedEvents(ctx, c.db, account)
	if err != nil {
		return 0, err
	}
	deleted := 0
	for _, mapping := range pending {
		// No If-Match. The object is being withdrawn whatever was done to it
		// on the server since, and a stale ETag must not keep it there.
		err := client.Delete(ctx, mapping.ExternalID, "")
		if errors.Is(err, caldav.ErrUnauthorized) {
			return deleted, err
		}
		if err != nil {
			log.Warn("delete caldav object", "href", mapping.ExternalID, "error", err)
			continue
		}
		if err := c.db.InHousehold(ctx, account.HouseholdID, func(tx pgx.Tx) error {
			return dbgen.New(tx).DeleteExternalEvent(ctx, dbgen.DeleteExternalEventParams{
				HouseholdID: account.HouseholdID, ID: mapping.ID,
			})
		}); err != nil {
			return deleted, err
		}
		deleted++
	}
	return deleted, nil
}

// pull reads server-side changes.
//
// sync-collection is used where the server has it, because a deletion is
// announced explicitly. Where it is missing, an ETag listing is the fallback,
// and a deletion has to be inferred from absence.
func (c *CalDAV) pull(
	ctx context.Context,
	log *slog.Logger,
	client *caldav.Client,
	account dbgen.CalendarAccount,
	calendarHref string,
	giveUp bool,
	res *SyncResult,
) error {
	var cursor dbgen.SyncCursor
	if err := c.db.InHousehold(ctx, account.HouseholdID, func(tx pgx.Tx) error {
		row, err := dbgen.New(tx).GetSyncCursor(ctx, dbgen.GetSyncCursorParams{
			AccountID: account.ID, CalendarID: calendarHref,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		cursor = row
		return err
	}); err != nil {
		return err
	}

	token := ""
	if cursor.SyncToken != nil {
		token = *cursor.SyncToken
	}

	sync, err := client.SyncCollection(ctx, calendarHref, token)
	if err != nil {
		// Not every server implements RFC 6578. Falling back to an ETag
		// listing keeps those working, at the cost of inferring deletions.
		log.Debug("sync-collection unavailable, falling back to an ETag listing",
			"account", account.ID, "error", err)

		objects, listErr := client.ListObjectETags(ctx, calendarHref)
		if listErr != nil {
			if errors.Is(listErr, caldav.ErrUnauthorized) {
				c.markDisconnected(ctx, account, "the server rejected the stored credentials")
				return ErrAccountDisconnected
			}
			return listErr
		}
		sync = caldav.SyncResult{Changed: objects}
	}

	for _, href := range sync.Deleted {
		// A deletion is a deletion, not a completion, exactly as on Google.
		if err := c.db.InHousehold(ctx, account.HouseholdID, func(tx pgx.Tx) error {
			return dbgen.New(tx).MarkRemoteDeleted(ctx, dbgen.MarkRemoteDeletedParams{
				AccountID: account.ID, ExternalID: href,
			})
		}); err != nil {
			return err
		}
		res.Pulled++
	}
	// Changed objects have to be read, not merely counted. A sync-collection
	// report asks for ETags only, so every body still has to be fetched, and
	// the completion state that makes this sync worth running is inside it.
	var applyFailures []error
	for chunk := range slices.Chunk(sync.Changed, multiGetBatch) {
		hrefs := make([]string, 0, len(chunk))
		etags := make([]string, 0, len(chunk))
		for _, obj := range chunk {
			hrefs = append(hrefs, obj.Href)
			etags = append(etags, obj.ETag)
		}
		// The validator of every object the server lists, so an edit made
		// there does not refuse every later write of that object.
		if err := c.db.InHousehold(ctx, account.HouseholdID, func(tx pgx.Tx) error {
			return dbgen.New(tx).RefreshExternalEventETags(ctx, dbgen.RefreshExternalEventETagsParams{
				HouseholdID: account.HouseholdID, AccountID: account.ID,
				ExternalIds: hrefs, Etags: etags,
			})
		}); err != nil {
			return err
		}
		// One request per batch rather than one per object: a first sync of a
		// full calendar is hundreds of objects, and a home server on a
		// domestic connection feels every round trip.
		objects, err := client.MultiGet(ctx, calendarHref, hrefs)
		if err != nil {
			if errors.Is(err, caldav.ErrUnauthorized) {
				c.markDisconnected(ctx, account, "the server rejected the stored credentials")
				return ErrAccountDisconnected
			}
			return err
		}

		bodies := make(map[string]caldav.Object, len(objects))
		for _, obj := range objects {
			bodies[obj.Href] = obj
		}

		for _, want := range chunk {
			obj, ok := bodies[want.Href]
			if !ok || strings.TrimSpace(obj.Data) == "" {
				// The multiget said nothing about an href the report had just
				// listed. Ask for it directly rather than treating silence as
				// "nothing changed": the sync token is about to move past it.
				fetched, err := client.Get(ctx, want.Href)
				switch {
				case errors.Is(err, caldav.ErrNotFound):
					// Deleted between the report and now. The next report
					// announces the deletion, so there is nothing to hold the
					// token back for.
					continue
				case errors.Is(err, caldav.ErrUnauthorized):
					c.markDisconnected(ctx, account, "the server rejected the stored credentials")
					return ErrAccountDisconnected
				case err != nil:
					log.Warn("fetch caldav object", "href", want.Href, "error", err)
					applyFailures = append(applyFailures, fmt.Errorf("%s: %w", want.Href, err))
					continue
				}
				obj = fetched
			}

			if err := c.applyRemote(ctx, log, account, obj); err != nil {
				if errors.Is(err, ErrAccountDisconnected) {
					return err
				}
				log.Warn("apply caldav object", "href", obj.Href, "error", err)
				applyFailures = append(applyFailures, fmt.Errorf("%s: %w", want.Href, err))
				continue
			}
			res.Pulled++
		}
	}
	if len(applyFailures) > 0 {
		// The token is a high-water mark, so advancing it past an object that
		// was not applied drops that change for good.
		if !giveUp {
			return errors.Join(applyFailures...)
		}
		log.Error("giving up on caldav changes that cannot be applied",
			"account", account.ID, "error", errors.Join(applyFailures...))
	}

	if sync.NextToken != "" {
		if err := c.db.InHousehold(ctx, account.HouseholdID, func(tx pgx.Tx) error {
			_, err := dbgen.New(tx).UpsertSyncCursor(ctx, dbgen.UpsertSyncCursorParams{
				AccountID:   account.ID,
				HouseholdID: account.HouseholdID,
				CalendarID:  calendarHref,
				SyncToken:   &sync.NextToken,
				Generation:  max(cursor.Generation, 1),
			})
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

func (c *CalDAV) markDisconnected(ctx context.Context, account dbgen.CalendarAccount, reason string) {
	// Best effort. The caller is already returning the underlying failure, and
	// the next sync attempt records the same reason again.
	_ = c.db.InHousehold(ctx, account.HouseholdID, func(tx pgx.Tx) error {
		return dbgen.New(tx).DisconnectAccount(ctx, dbgen.DisconnectAccountParams{
			HouseholdID: account.HouseholdID, ID: account.ID, LastError: &reason,
		})
	})
}

// multiGetBatch bounds one calendar-multiget request. Large enough that a full
// calendar is a handful of round trips, small enough that no single response
// has to be held whole in memory.
const multiGetBatch = 50

// Limits describes what a provider can and cannot do, so the UI can say so
// rather than letting people discover it by being disappointed.
type Limits struct {
	Provider string `json:"provider"`
	// TwoWay is true when the provider can report a completion back.
	TwoWay bool `json:"two_way"`
	// CompletionVia names how a chore gets marked done from the calendar.
	CompletionVia string   `json:"completion_via"`
	Caveats       []string `json:"caveats"`
}

// LimitsFor reports what an account can actually do.
func LimitsFor(account dbgen.CalendarAccount) Limits {
	switch {
	case account.Provider == dbgen.CalendarProviderGoogle:
		lim := Limits{Provider: "google", TwoWay: true}
		noTimeOfDay := "A task shows as a date with no time of day. Google's " +
			"own apps can put a time on a task, but the Tasks API discards it."
		switch account.Surfaces {
		case dbgen.CalendarSurfaceTasks:
			lim.CompletionVia = "ticking the task in Google Tasks"
			lim.Caveats = []string{noTimeOfDay}
		case dbgen.CalendarSurfaceEvents:
			lim.CompletionVia = "the link in the event"
			lim.Caveats = []string{
				"A Google Calendar event has no completed state, so a chore is " +
					"completed by the link in the event.",
				"Deleting an event does not mark the chore done.",
			}
		default:
			lim.CompletionVia = "Google Tasks, or the link in the event"
			lim.Caveats = []string{
				"Every chore appears twice: once as an event and once as a task.",
				"A Google Calendar event has no completed state, so completion " +
					"comes from a companion task in Google Tasks.",
				noTimeOfDay,
				"Deleting an event does not mark the chore done.",
			}
		}
		return lim
	case IsApple(account):
		return Limits{
			Provider:      "icloud",
			TwoWay:        false,
			CompletionVia: "the link in the event",
			Caveats: []string{
				"Upkeepd writes events to iCloud, not Reminders. Reminders that " +
					"were upgraded on your primary iCloud account are not " +
					"reachable over CalDAV, so they cannot be used.",
				"Mark a chore done by tapping the link in the event.",
			},
		}
	default:
		return Limits{
			Provider:      "caldav",
			TwoWay:        true,
			CompletionVia: "VTODO where the server supports it, or the link in the event",
			Caveats: []string{
				"An event moved or edited on the server is written over at the next sync.",
				"Deleting an event does not mark the chore done.",
			},
		}
	}
}

// applyRemote reflects one changed calendar object back into Upkeepd.
//
// Only objects Upkeepd wrote are acted on: the UID carries the occurrence, and
// anything else in the calendar belongs to the user. A cancellation is not a
// completion, exactly as on Google, because somebody tidying their calendar
// has not done the chore.
func (c *CalDAV) applyRemote(
	ctx context.Context,
	log *slog.Logger,
	account dbgen.CalendarAccount,
	obj caldav.Object,
) error {
	if strings.TrimSpace(obj.Data) == "" {
		// A server that answered the multiget without a body has nothing to
		// say about this object. Skipping beats guessing.
		return nil
	}

	parsed := ics.Parse(obj.Data)
	raw := ics.OccurrenceID(parsed.UID)
	if raw == "" {
		return nil
	}
	occurrenceID, err := uuid.Parse(raw)
	if err != nil {
		return nil
	}
	if parsed.Cancelled || !parsed.Completed {
		return nil
	}
	if err := checkNotRevoked(ctx, c.db, account); err != nil {
		return err
	}

	result, err := c.links.tasks.Complete(ctx, CompleteInput{
		HouseholdID:  account.HouseholdID,
		OccurrenceID: occurrenceID,
		ActorUserID:  account.UserID,
		Source:       dbgen.CompletionSourceCaldav,
	})
	if err != nil {
		var transition *domain.TransitionError
		if errors.As(err, &transition) || errors.Is(err, ErrNotFound) {
			// Already resolved, or the occurrence is gone. Nothing to do.
			return nil
		}
		return err
	}
	if !result.AlreadyComplete {
		log.Info("completed from caldav", "occurrence", occurrenceID)
	}
	return nil
}
