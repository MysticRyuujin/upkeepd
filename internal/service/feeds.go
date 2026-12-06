package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/MysticRyuujin/upkeepd/internal/auth"
	"github.com/MysticRyuujin/upkeepd/internal/calendar/ics"
	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/store"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

const (
	// feedPast keeps recently finished work visible, so a shared calendar
	// shows what was done rather than only what is left.
	feedPast = 30 * 24 * time.Hour
	// feedFuture matches the projection window: there is nothing beyond it to
	// publish.
	feedFuture = 190 * 24 * time.Hour

	// feedRefreshHint is what the feed asks clients to poll at. Apple honours
	// it, Google ignores it entirely.
	feedRefreshHint = time.Hour

	// defaultEventMinutes gives a chore a visible block in a day view. A
	// zero-length event is invisible in several clients.
	defaultEventMinutes = 30

	maxFeedEvents = 2000
)

var ErrFeedUnknown = errors.New("feed not found")

// Feeds publishes calendar feeds.
type Feeds struct {
	db      *store.Pool
	links   *Links
	clock   domain.Clock
	baseURL string
}

func NewFeeds(db *store.Pool, links *Links, clock domain.Clock, baseURL string) *Feeds {
	if clock == nil {
		clock = domain.SystemClock()
	}
	return &Feeds{db: db, links: links, clock: clock, baseURL: strings.TrimSuffix(baseURL, "/")}
}

// NewFeedInput describes a feed to publish.
type NewFeedInput struct {
	HouseholdID    uuid.UUID
	Name           string
	Scope          dbgen.FeedScope
	Visibility     dbgen.FeedVisibility
	UserID         *uuid.UUID
	TaskCategoryID *uuid.UUID
	ActionLinks    bool
	CreatedBy      uuid.UUID
}

// Create publishes a feed and returns its URL, which is shown exactly once.
func (f *Feeds) Create(ctx context.Context, in NewFeedInput) (dbgen.IcsFeed, string, error) {
	name, err := requiredText(in.Name, "name", 100)
	if err != nil {
		return dbgen.IcsFeed{}, "", err
	}
	in.Name = name
	switch in.Scope {
	case dbgen.FeedScopeHousehold:
		if in.UserID != nil || in.TaskCategoryID != nil {
			return dbgen.IcsFeed{}, "", badInput("a household feed cannot select a user or category")
		}
	case dbgen.FeedScopeUser:
		if in.UserID == nil || in.TaskCategoryID != nil {
			return dbgen.IcsFeed{}, "", badInput("a user feed needs only user_id")
		}
	case dbgen.FeedScopeCategory:
		if in.TaskCategoryID == nil || in.UserID != nil {
			return dbgen.IcsFeed{}, "", badInput("a category feed needs only task_category_id")
		}
	default:
		return dbgen.IcsFeed{}, "", badInput("unknown feed scope")
	}
	// A shared feed never carries action links. The database enforces this too,
	// but rejecting it here gives a clear error rather than a constraint
	// violation, and makes the rule visible where feeds are made.
	if in.Visibility == dbgen.FeedVisibilityShared {
		in.ActionLinks = false
	}

	secret, hash, err := auth.NewToken()
	if err != nil {
		return dbgen.IcsFeed{}, "", err
	}
	lookup := secret[:16]

	var feed dbgen.IcsFeed
	err = f.db.InHousehold(ctx, []string{in.HouseholdID.String()}, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		if err := requireMember(ctx, q, in.HouseholdID, in.CreatedBy, dbgen.MemberRoleMember); err != nil {
			return err
		}
		if in.UserID != nil {
			if err := q.LockMemberUser(ctx, *in.UserID); err != nil {
				return err
			}
			if _, err := q.LockMembership(ctx, dbgen.LockMembershipParams{
				HouseholdID: in.HouseholdID, UserID: *in.UserID,
			}); errors.Is(err, pgx.ErrNoRows) {
				return badInput("user_id must be a member of this household")
			} else if err != nil {
				return err
			}
		}
		var err error
		feed, err = q.CreateFeed(ctx, dbgen.CreateFeedParams{
			HouseholdID:    in.HouseholdID,
			TokenHash:      hash,
			Lookup:         lookup,
			Name:           in.Name,
			Scope:          in.Scope,
			Visibility:     in.Visibility,
			UserID:         in.UserID,
			TaskCategoryID: in.TaskCategoryID,
			ActionLinks:    in.ActionLinks,
			CreatedBy:      &in.CreatedBy,
		})
		return err
	})
	if err != nil {
		return dbgen.IcsFeed{}, "", fmt.Errorf("create feed: %w", err)
	}
	return feed, f.URL(secret), nil
}

// URL builds the subscribe URL for a feed secret.
//
// The .ics suffix is not decoration: several clients decide how to handle a
// subscription from the extension before they look at the content type.
func (f *Feeds) URL(secret string) string {
	return f.baseURL + "/feed/" + secret + ".ics"
}

// Render produces the iCalendar body for a feed secret.
func (f *Feeds) Render(ctx context.Context, secret string) ([]byte, error) {
	lookup := secret
	if len(lookup) > 16 {
		lookup = lookup[:16]
	}

	var feed dbgen.IcsFeed
	err := f.db.ByToken(ctx, func(tx pgx.Tx) error {
		// Credential lookup: the token names the household, so no scope
		// exists before this lookup. The clear prefix only narrows the row; the
		// full secret is verified against the hash below.
		found, err := dbgen.New(tx).GetFeedByLookup(ctx, lookup)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrFeedUnknown
		}
		if err != nil {
			return err
		}
		// Constant time, so a wrong secret sharing a prefix cannot be found by
		// timing the comparison.
		if !auth.EqualTokens(found.TokenHash, auth.HashToken(secret)) {
			return ErrFeedUnknown
		}
		feed = found
		return nil
	})
	if err != nil {
		return nil, err
	}

	now := f.clock.Now()
	var events []ics.Event
	var household dbgen.Household

	err = f.db.InHousehold(ctx, []string{feed.HouseholdID.String()}, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		// The feed was live in the transaction above, which has ended. Taken
		// again here under a lock, before the epoch is read, so a revoke either
		// finished first and this stops, or waits and withdraws what this
		// issues.
		if _, err := q.LockLiveFeed(ctx, dbgen.LockLiveFeedParams{
			HouseholdID: feed.HouseholdID, ID: feed.ID,
		}); errors.Is(err, pgx.ErrNoRows) {
			return ErrFeedUnknown
		} else if err != nil {
			return err
		}

		household, err = q.GetHousehold(ctx, feed.HouseholdID)
		if err != nil {
			return err
		}

		rows, err := q.FeedOccurrences(ctx, dbgen.FeedOccurrencesParams{
			HouseholdID:        feed.HouseholdID,
			Since:              pgtype.Timestamptz{Time: now.Add(-feedPast), Valid: true},
			Until:              pgtype.Timestamptz{Time: now.Add(feedFuture), Valid: true},
			UserID:             feed.UserID,
			TaskCategoryID:     feed.TaskCategoryID,
			IncludeOpenOverdue: household.RollOverdueEvents,
			MaxRows:            maxFeedEvents,
		})
		if err != nil {
			return err
		}

		// Reuse the live token for each occurrence so a republished feed keeps
		// the same links. Minting new ones every render would leave every
		// already-published event pointing at a dead link, and a calendar that
		// refreshes slowly would carry the dead ones for hours.
		existing := map[uuid.UUID]string{}

		for _, row := range rows {
			if household.RollOverdueEvents {
				row.TaskOccurrence = rolledToToday(row.TaskOccurrence, now)
			}
			event, err := f.eventFor(ctx, q, feed, household.LinkEpoch, row, existing)
			if err != nil {
				return err
			}
			events = append(events, event)
		}

		return q.TouchFeed(ctx, feed.ID)
	})
	if err != nil {
		return nil, err
	}

	return ics.Render(ics.Calendar{
		Name:            feed.Name,
		Description:     "Chores and maintenance from Upkeepd.",
		RefreshInterval: feedRefreshHint,
		Timezone:        household.Timezone,
		Events:          events,
	}), nil
}

func (f *Feeds) eventFor(
	ctx context.Context,
	q *dbgen.Queries,
	feed dbgen.IcsFeed,
	epoch int32,
	row dbgen.FeedOccurrencesRow,
	existing map[uuid.UUID]string,
) (ics.Event, error) {
	occ := row.TaskOccurrence
	state := domain.OccurrenceState(occ.State)

	start := occ.DueAt.Time
	end := start.Add(defaultEventMinutes * time.Minute)
	if occ.WindowEndAt.Valid {
		end = occ.WindowEndAt.Time
	}
	if occ.AllDay {
		start, end = allDayBounds(occ)
	}

	event := ics.Event{
		// Stable for the life of the occurrence. A calendar matches on this,
		// so changing it would read as a delete plus an insert.
		UID:       occ.ID.String() + "@upkeepd",
		Summary:   row.Task.Title,
		Start:     start,
		End:       end,
		AllDay:    occ.AllDay,
		Timezone:  occ.DueTimezone,
		Created:   occ.CreatedAt.Time,
		Modified:  occ.UpdatedAt.Time,
		Cancelled: state == domain.StateCancelled || state == domain.StateSuperseded,
		Completed: state == domain.StateCompleted,
	}

	var parts []string
	if row.Task.Notes != nil && *row.Task.Notes != "" {
		parts = append(parts, *row.Task.Notes)
	}
	if state == domain.StateSkipped {
		parts = append(parts, "Skipped.")
	}

	// Action links go in DESCRIPTION only. LOCATION has different semantics in
	// several clients, and putting the capability in two fields would double
	// its exposure for no benefit.
	if feed.ActionLinks && !state.IsResolved() {
		secret, err := f.links.IssueFor(ctx, q, feed.HouseholdID, epoch, occ.ID, occ.ScheduleRevisionID, existing)
		if err != nil {
			return ics.Event{}, err
		}
		parts = append(parts, "Mark done: "+f.baseURL+"/d/"+secret)
	}

	event.Description = strings.Join(parts, "\n\n")
	return event, nil
}

// List returns the feeds for a household. Secrets are never included: they are
// shown once at creation and cannot be recovered.
func (f *Feeds) List(ctx context.Context, householdID uuid.UUID) ([]dbgen.IcsFeed, error) {
	var out []dbgen.IcsFeed
	err := f.db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		var err error
		out, err = dbgen.New(tx).ListFeeds(ctx, householdID)
		return err
	})
	return out, err
}

// Revoke stops a feed answering. The URL is a bearer capability that may be
// pasted anywhere, so revocation is the only way to take it back.
//
// The completion links the feed carried are capabilities of their own, already
// copied to wherever the feed was read, so a feed that had them takes the
// household's links with it. Every other feed and calendar gets new ones on its
// next render or sync.
func (f *Feeds) Revoke(ctx context.Context, householdID, feedID uuid.UUID) error {
	return f.db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		actionLinks, err := q.RevokeFeed(ctx, dbgen.RevokeFeedParams{
			HouseholdID: householdID, ID: feedID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if !actionLinks {
			return nil
		}
		return q.BumpLinkEpoch(ctx, householdID)
	})
}
