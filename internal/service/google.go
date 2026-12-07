package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/MysticRyuujin/upkeepd/internal/auth"
	"github.com/MysticRyuujin/upkeepd/internal/calendar/google"
	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/store"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

var (
	ErrProviderNotConfigured = errors.New("this provider is not configured on this instance")
	ErrAccountDisconnected   = errors.New("this calendar account needs reconnecting")
)

// Google owns the Google Calendar integration.
type Google struct {
	db      *store.Pool
	links   *Links
	clock   domain.Clock
	cipher  *auth.Cipher
	baseURL string
	// Tests replace this with a stub server.
	endpoints google.Endpoints
}

func NewGoogle(db *store.Pool, links *Links, clock domain.Clock, instanceSecret []byte, baseURL string) (*Google, error) {
	if clock == nil {
		clock = domain.SystemClock()
	}
	// Provider credentials get their own key, so a ciphertext cannot be moved
	// between this and the TOTP store.
	cipher, err := auth.NewCipher(instanceSecret, "provider-credentials")
	if err != nil {
		return nil, err
	}
	return &Google{
		db: db, links: links, clock: clock, cipher: cipher,
		baseURL:   strings.TrimSuffix(baseURL, "/"),
		endpoints: google.Production,
	}, nil
}

// Configure stores the instance's own Google OAuth credentials.
func (g *Google) Configure(ctx context.Context, clientID, clientSecret string, by uuid.UUID) error {
	if strings.TrimSpace(clientID) == "" || strings.TrimSpace(clientSecret) == "" {
		return badInput("client id and secret are both required")
	}

	// The provider row is instance-wide, so there is no household to bind the
	// ciphertext to. The provider name serves instead, which still stops a
	// secret being moved between providers.
	sealed, err := g.cipher.Encrypt([]byte(clientSecret), []byte(dbgen.CalendarProviderGoogle))
	if err != nil {
		return err
	}

	return g.db.Unscoped(ctx, func(tx pgx.Tx) error {
		_, err := dbgen.New(tx).UpsertProviderCredentials(ctx, dbgen.UpsertProviderCredentialsParams{
			Provider:     dbgen.CalendarProviderGoogle,
			ClientID:     clientID,
			ClientSecret: sealed,
			ConfiguredBy: &by,
		})
		return err
	})
}

// Configured reports whether the instance has Google credentials.
func (g *Google) Configured(ctx context.Context) (bool, error) {
	_, _, err := g.credentials(ctx)
	if errors.Is(err, ErrProviderNotConfigured) {
		return false, nil
	}
	return err == nil, err
}

func (g *Google) credentials(ctx context.Context) (clientID, clientSecret string, err error) {
	err = g.db.Unscoped(ctx, func(tx pgx.Tx) error {
		row, err := dbgen.New(tx).GetProviderCredentials(ctx, dbgen.CalendarProviderGoogle)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrProviderNotConfigured
		}
		if err != nil {
			return err
		}
		plain, err := g.cipher.Decrypt(row.ClientSecret, []byte(dbgen.CalendarProviderGoogle))
		if err != nil {
			return fmt.Errorf("decrypt client secret: %w", err)
		}
		clientID, clientSecret = row.ClientID, string(plain)
		return nil
	})
	return clientID, clientSecret, err
}

// SetupGuide is what the wizard shows.
type SetupGuide struct {
	RedirectURI string   `json:"redirect_uri"`
	Steps       []string `json:"steps"`
	Notes       []string `json:"notes"`
	Configured  bool     `json:"configured"`
}

// Guide returns the setup instructions for this instance.
func (g *Google) Guide(ctx context.Context) (SetupGuide, error) {
	configured, err := g.Configured(ctx)
	if err != nil && !errors.Is(err, ErrProviderNotConfigured) {
		return SetupGuide{}, err
	}
	return SetupGuide{
		RedirectURI: google.RedirectURI(g.baseURL),
		Steps:       google.SetupSteps(g.baseURL),
		Notes:       google.SetupNotes(),
		Configured:  configured,
	}, nil
}

// BeginAuth starts an authorization and returns the consent URL.
func (g *Google) BeginAuth(
	ctx context.Context, householdID, userID uuid.UUID, surfaces dbgen.CalendarSurface,
) (string, error) {
	clientID, _, err := g.credentials(ctx)
	if err != nil {
		return "", err
	}

	pkce, err := google.NewPKCE()
	if err != nil {
		return "", err
	}
	state, stateHash, err := auth.NewToken()
	if err != nil {
		return "", err
	}
	redirect := google.RedirectURI(g.baseURL)

	// Both surface scopes every time, whatever was chosen here. Google's
	// consent screen has a tick box per scope, so asking for both is what lets
	// somebody grant exactly what they meant to; asking only for the scopes of
	// the option picked on this page takes that decision away from the screen
	// built for it. The choice made here is stored and narrowed by what comes
	// back, so granting more than was asked for still writes only what was
	// asked for.
	//
	// The email scope is not a surface. It names the account, and it is
	// requested unconditionally so identity survives a grant that unticks
	// Calendar.
	scopes := []string{
		google.ScopeCalendar,
		google.ScopeTasks,
		google.ScopeUserinfoEmail,
	}

	if err := g.db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		return dbgen.New(tx).CreateOAuthState(ctx, dbgen.CreateOAuthStateParams{
			StateHash:    stateHash,
			HouseholdID:  householdID,
			UserID:       userID,
			Provider:     dbgen.CalendarProviderGoogle,
			CodeVerifier: pkce.Verifier,
			Surfaces:     surfaces,
			// Stored and compared on the way back, so a callback that names a
			// different redirect than the one the flow started with is refused.
			RedirectUri: redirect,
			ExpiresAt: pgtype.Timestamptz{
				Time: g.clock.Now().Add(google.StateLifetime()), Valid: true,
			},
		})
	}); err != nil {
		return "", err
	}

	return google.AuthURL(google.AuthURLInput{
		ClientID:    clientID,
		RedirectURI: redirect,
		State:       state,
		Challenge:   pkce.Challenge,
		Scopes:      scopes,
	}), nil
}

// CompleteAuth finishes an authorization from the callback.
//
// userID is whoever is signed in to the browser the callback arrived in. It
// must be the user who started the flow: the state parameter travels in a URL,
// and a URL can be handed to somebody else, whose Google account would then be
// connected to a household they never chose.
func (g *Google) CompleteAuth(
	ctx context.Context, userID uuid.UUID, state, code string,
) (dbgen.CalendarAccount, error) {
	clientID, clientSecret, err := g.credentials(ctx)
	if err != nil {
		return dbgen.CalendarAccount{}, err
	}

	var flow dbgen.OauthState
	// The callback carries only the state parameter, so the row that says which
	// household this belongs to has to be read before any scope exists.
	// Consuming it in the same statement makes the state single use, which is
	// what stops a replayed callback.
	if err := g.db.ByToken(ctx, func(tx pgx.Tx) error {
		row, err := dbgen.New(tx).ConsumeOAuthState(ctx, auth.HashToken(state))
		if errors.Is(err, pgx.ErrNoRows) {
			return google.ErrStateInvalid
		}
		if err != nil {
			return err
		}
		if row.UserID != userID {
			return google.ErrStateInvalid
		}
		flow = row
		return nil
	}); err != nil {
		return dbgen.CalendarAccount{}, err
	}

	token, err := g.endpoints.Exchange(ctx, google.ExchangeInput{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		Code:         code,
		RedirectURI:  flow.RedirectUri,
		Verifier:     flow.CodeVerifier,
	})
	if err != nil {
		return dbgen.CalendarAccount{}, err
	}
	// A user can untick individual permissions on the consent screen, so what
	// was asked for is only ever an upper bound. Both surfaces unticked leaves
	// nothing to write with, which is the one grant that cannot be honoured.
	surfaces := NarrowSurfaces(flow.Surfaces, SurfacesFromScopes(token.Scopes()))
	if surfaces == "" {
		return dbgen.CalendarAccount{}, badInput(
			"Google did not grant the access this connection needs. Reconnect, and " +
				"leave ticked the permission that matches what you chose to write.")
	}

	client := g.endpoints.Client(token.AccessToken)

	// Identity first, and not from the calendar list: a Tasks-only grant has
	// no calendar to read, and the account still has to be told apart from the
	// next one in the same household.
	email, err := client.UserInfo(ctx)
	if err != nil {
		return dbgen.CalendarAccount{}, fmt.Errorf("identify account: %w", err)
	}

	// Only reachable with the Calendar scope, and only needed when events are
	// being written. Chores go in a calendar of their own, so they never mix
	// into a work calendar and the whole lot can be hidden with one toggle.
	var target *string
	if WritesEvents(surfaces) {
		if created, err := client.CreateCalendar(ctx, "Upkeepd", "UTC"); err == nil {
			target = &created.ID
		}
	}

	accountID := uuid.New()
	sealedRefresh, err := g.cipher.Encrypt([]byte(token.RefreshToken), accountID[:])
	if err != nil {
		return dbgen.CalendarAccount{}, err
	}
	sealedAccess, err := g.cipher.Encrypt([]byte(token.AccessToken), accountID[:])
	if err != nil {
		return dbgen.CalendarAccount{}, err
	}

	var account dbgen.CalendarAccount
	err = g.db.InHousehold(ctx, []string{flow.HouseholdID.String()}, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		// Checked again here, beside the write. The role was checked when the
		// flow started, and the user may have been demoted or removed while
		// they sat on the consent screen.
		if err := requireMember(ctx, q, flow.HouseholdID, flow.UserID, dbgen.MemberRoleAdmin); err != nil {
			return err
		}

		var err error
		account, err = q.UpsertCalendarAccount(ctx, dbgen.UpsertCalendarAccountParams{
			ID:               accountID,
			HouseholdID:      flow.HouseholdID,
			UserID:           &flow.UserID,
			Provider:         dbgen.CalendarProviderGoogle,
			ExternalID:       email,
			DisplayName:      email,
			RefreshToken:     sealedRefresh,
			AccessToken:      sealedAccess,
			TokenExpiresAt:   pgtype.Timestamptz{Time: token.ExpiresAt, Valid: true},
			Scopes:           token.Scopes(),
			TargetCalendarID: target,
			Surfaces:         surfaces,
		})
		if err != nil || account.ID == accountID {
			return err
		}

		// The upsert matched an existing row, whose id differs from the one
		// the tokens were sealed against. The ciphertext is bound to the row
		// id as associated data, so a secret lifted from one row cannot be
		// pasted into another, and the tokens must be sealed again or the next
		// sync cannot decrypt them.
		//
		// In this transaction, under the membership lock. As a second upsert
		// in a transaction of its own, it restored a row that the member's
		// removal had revoked in between.
		refresh, err := g.cipher.Encrypt([]byte(token.RefreshToken), account.ID[:])
		if err != nil {
			return err
		}
		access, err := g.cipher.Encrypt([]byte(token.AccessToken), account.ID[:])
		if err != nil {
			return err
		}
		// The stored row is returned, because the copy from the upsert holds
		// ciphertext bound to the id that was discarded. Handing that copy on
		// left the connect callback unable to decrypt anything, so the push
		// channel was never opened and the account fell back to polling.
		account, err = q.ResealCalendarAccount(ctx, dbgen.ResealCalendarAccountParams{
			HouseholdID: flow.HouseholdID, ID: account.ID, RefreshToken: refresh, AccessToken: access,
		})
		return err
	})
	if err != nil {
		return dbgen.CalendarAccount{}, err
	}
	return account, nil
}

// AccessToken returns a usable access token, refreshing when it has lapsed.
func (g *Google) AccessToken(ctx context.Context, account dbgen.CalendarAccount) (string, error) {
	if account.DisconnectedAt.Valid {
		return "", ErrAccountDisconnected
	}

	if account.AccessToken != nil && account.TokenExpiresAt.Valid &&
		account.TokenExpiresAt.Time.After(g.clock.Now()) {
		plain, err := g.cipher.Decrypt(account.AccessToken, account.ID[:])
		if err == nil {
			return string(plain), nil
		}
		// A ciphertext that will not open means the instance secret changed or
		// the row was restored without it. Reconnecting is the only fix.
		return "", fmt.Errorf("%w: stored credential cannot be decrypted", ErrAccountDisconnected)
	}

	clientID, clientSecret, err := g.credentials(ctx)
	if err != nil {
		return "", err
	}
	if account.RefreshToken == nil {
		return "", ErrAccountDisconnected
	}
	refresh, err := g.cipher.Decrypt(account.RefreshToken, account.ID[:])
	if err != nil {
		return "", fmt.Errorf("%w: stored credential cannot be decrypted", ErrAccountDisconnected)
	}

	token, err := g.endpoints.Refresh(ctx, clientID, clientSecret, string(refresh))
	if err != nil {
		var tokenErr *google.TokenError
		if errors.As(err, &tokenErr) && tokenErr.NeedsReconsent() {
			// The refresh token is dead: revoked, or expired because the
			// Google project was left in Testing. Mark it so the UI can ask
			// for a reconnect instead of failing every sync silently.
			g.markDisconnected(ctx, account, tokenErr.Error())
			return "", ErrAccountDisconnected
		}
		return "", err
	}

	sealed, err := g.cipher.Encrypt([]byte(token.AccessToken), account.ID[:])
	if err != nil {
		return "", err
	}
	if err := g.db.InHousehold(ctx, []string{account.HouseholdID.String()}, func(tx pgx.Tx) error {
		return dbgen.New(tx).UpdateAccountTokens(ctx, dbgen.UpdateAccountTokensParams{
			HouseholdID:    account.HouseholdID,
			ID:             account.ID,
			AccessToken:    sealed,
			TokenExpiresAt: pgtype.Timestamptz{Time: token.ExpiresAt, Valid: true},
		})
	}); err != nil {
		return "", err
	}
	return token.AccessToken, nil
}

func (g *Google) markDisconnected(ctx context.Context, account dbgen.CalendarAccount, reason string) {
	// Best effort, as in the CalDAV path: the caller still returns the
	// underlying failure.
	_ = g.db.InHousehold(ctx, []string{account.HouseholdID.String()}, func(tx pgx.Tx) error {
		return dbgen.New(tx).DisconnectAccount(ctx, dbgen.DisconnectAccountParams{
			HouseholdID: account.HouseholdID,
			ID:          account.ID,
			LastError:   &reason,
		})
	})
}

// accountFault handles a failure that concerns the whole account and not the
// one item being written. It returns the error the sync stops with, or nil
// for a failure of that item alone.
func (g *Google) accountFault(ctx context.Context, account dbgen.CalendarAccount, err error) error {
	var apiErr *google.APIError
	if !errors.As(err, &apiErr) {
		return nil
	}
	switch {
	case apiErr.AuthFailed():
		g.markDisconnected(ctx, account, apiErr.Error())
		return ErrAccountDisconnected
	case apiErr.NotConfigured():
		// The grant is good, so the account stays connected. Google's own
		// message names the API and the page that enables it.
		reason := "An API that Upkeepd needs is not enabled in the Google Cloud project. " +
			"Enable it there, then sync again. Google said: " + apiErr.Message
		_ = g.setAccountError(ctx, account, &reason)
		return err
	case apiErr.QuotaExceeded():
		// Returned so the job backs off. Every further request in this pass
		// would fail the same way and count against the same quota.
		return err
	}
	return nil
}

func (g *Google) setAccountError(ctx context.Context, account dbgen.CalendarAccount, reason *string) error {
	return g.db.InHousehold(ctx, []string{account.HouseholdID.String()}, func(tx pgx.Tx) error {
		return dbgen.New(tx).SetCalendarAccountError(ctx, dbgen.SetCalendarAccountErrorParams{
			HouseholdID: account.HouseholdID, ID: account.ID, LastError: reason,
		})
	})
}

// ClearError removes the fault an earlier sync recorded, after one that
// worked.
func (g *Google) ClearError(ctx context.Context, account dbgen.CalendarAccount) error {
	return g.setAccountError(ctx, account, nil)
}

// Disconnect withdraws access at Google and forgets the account.
// isGoogleProvider reports whether an account's secret is a Google token.
func isGoogleProvider(p dbgen.CalendarProvider) bool {
	return p == dbgen.CalendarProviderGoogle || p == dbgen.CalendarProviderGoogleTasks
}

func (g *Google) Disconnect(ctx context.Context, householdID, accountID uuid.UUID) error {
	var account dbgen.CalendarAccount
	if err := g.db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		var err error
		account, err = dbgen.New(tx).GetCalendarAccount(ctx, dbgen.GetCalendarAccountParams{
			HouseholdID: householdID, ID: accountID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}); err != nil {
		return err
	}

	// Tell Google to invalidate the grant, so disconnecting here actually
	// withdraws access rather than merely forgetting it locally.
	//
	// Only for a Google account. Every provider keeps its secret in the same
	// column under the same key, so a CalDAV account reaches here holding an
	// iCloud app password, and revoking it would post that password to Google.
	if isGoogleProvider(account.Provider) && account.RefreshToken != nil {
		if plain, err := g.cipher.Decrypt(account.RefreshToken, account.ID[:]); err == nil {
			// A grant Google refuses to revoke must not block forgetting the
			// account here, or a broken integration can never be removed.
			_ = g.endpoints.Revoke(ctx, string(plain))
		}
	}

	return g.db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		n, err := dbgen.New(tx).DeleteCalendarAccount(ctx, dbgen.DeleteCalendarAccountParams{
			HouseholdID: householdID, ID: accountID,
		})
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// ListAccounts returns the connected calendar accounts for a household.
func (g *Google) ListAccounts(ctx context.Context, householdID uuid.UUID) ([]dbgen.CalendarAccount, error) {
	var out []dbgen.CalendarAccount
	err := g.db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		var err error
		out, err = dbgen.New(tx).ListCalendarAccounts(ctx, householdID)
		return err
	})
	return out, err
}

// payloadHash fingerprints the fields Upkeepd manages.
//
// Compared before every write so a sync that changes nothing a provider can
// see makes no request at all, which keeps a household well inside Google's
// quota even with a busy schedule.
func payloadHash(e google.Event) []byte {
	sum := sha256.Sum256([]byte(strings.Join([]string{
		e.Summary, e.Description, e.Status,
		e.Start.Date, e.Start.DateTime, e.Start.TimeZone,
		e.End.Date, e.End.DateTime, e.End.TimeZone,
	}, "\x00")))
	return sum[:]
}

// eventIDFor derives the Google event id for an occurrence.
//
// Deterministic, and generated before the first insert, so every retry uses
// the same id. That is what stops a lost response from creating a second
// event: the retry collides with the first attempt instead of duplicating it.
//
// Google requires the id to be base32hex without padding, lowercase, between 5
// and 1024 characters, so a hex digest of the occurrence id fits.
func eventIDFor(occurrenceID uuid.UUID) string {
	sum := sha256.Sum256(append([]byte("upkeepd-event-"), occurrenceID[:]...))
	// Hex is a subset of base32hex's alphabet, so this is always valid.
	return hex.EncodeToString(sum[:16])
}

// eventFor builds the Google event for an occurrence.
func (g *Google) eventFor(
	ctx context.Context,
	q *dbgen.Queries,
	householdID uuid.UUID,
	epoch int32,
	occ dbgen.TaskOccurrence,
	task dbgen.Task,
	withLink bool,
	existing map[uuid.UUID]string,
) (google.Event, error) {
	start := occ.DueAt.Time
	end := start.Add(30 * time.Minute)
	if occ.WindowEndAt.Valid {
		end = occ.WindowEndAt.Time
	}

	event := google.Event{
		ID:      eventIDFor(occ.ID),
		Summary: task.Title,
		// Chores should not make anyone look unavailable for a meeting.
		Transparency: "transparent",
		Status:       "confirmed",
		ExtendedProperties: &google.ExtendedProperties{
			Private: map[string]string{
				google.MarkerKey:        "1",
				google.MarkerOccurrence: occ.ID.String(),
			},
		},
		Reminders: &google.Reminders{UseDefault: false},
	}

	if occ.AllDay {
		start, end = allDayBounds(occ)
		event.Start = google.EventTime{Date: start.Format("2006-01-02")}
		event.End = google.EventTime{Date: end.Format("2006-01-02")}
	} else {
		event.Start = google.EventTime{
			DateTime: start.Format(time.RFC3339), TimeZone: occ.DueTimezone,
		}
		event.End = google.EventTime{
			DateTime: end.Format(time.RFC3339), TimeZone: occ.DueTimezone,
		}
	}

	var parts []string
	if task.Notes != nil && *task.Notes != "" {
		parts = append(parts, *task.Notes)
	}
	if withLink {
		secret, err := g.links.IssueFor(ctx, q, householdID, epoch, occ.ID, occ.ScheduleRevisionID, existing)
		if err != nil {
			return google.Event{}, err
		}
		parts = append(parts, "Mark done: "+g.baseURL+"/d/"+secret)
	}
	event.Description = strings.Join(parts, "\n\n")

	return event, nil
}

// SurfacesFromScopes reports which surfaces an account may write to, given
// what Google actually granted.
//
// Derived rather than stored separately, so the ceiling cannot drift from the
// permission it describes. This is the upper bound and not the decision:
// NarrowSurfaces applies the user's own choice underneath it.
//
// Returns the empty surface when neither scope was granted. It used to return
// events for that case, by falling through a default, which read as "calendar
// only" and would have let a grant of nothing at all pass for one that could
// write events.
func SurfacesFromScopes(scopes []string) dbgen.CalendarSurface {
	calendar := hasScope(scopes, google.ScopeCalendar)
	tasks := hasScope(scopes, google.ScopeTasks)
	switch {
	case calendar && tasks:
		return dbgen.CalendarSurfaceBoth
	case tasks:
		return dbgen.CalendarSurfaceTasks
	case calendar:
		return dbgen.CalendarSurfaceEvents
	default:
		return ""
	}
}

// NarrowSurfaces keeps what was chosen, minus what Google withheld.
//
// The choice and the grant answer different questions. SurfacesFromScopes
// reports what an account is permitted to write; this reports what it should
// write. Somebody who picks Tasks and then leaves both permissions ticked has
// still picked Tasks, and reading the grant alone silently overrode them.
//
// Returns the empty surface when nothing survives, which the caller reports
// rather than storing: an account that may write neither is not connected.
func NarrowSurfaces(want, permitted dbgen.CalendarSurface) dbgen.CalendarSurface {
	events := WritesEvents(want) && WritesEvents(permitted)
	tasks := WritesTasks(want) && WritesTasks(permitted)
	switch {
	case events && tasks:
		return dbgen.CalendarSurfaceBoth
	case events:
		return dbgen.CalendarSurfaceEvents
	case tasks:
		return dbgen.CalendarSurfaceTasks
	default:
		return ""
	}
}

// WritesEvents and WritesTasks say whether a surface choice covers each one.
func WritesEvents(s dbgen.CalendarSurface) bool {
	return s == dbgen.CalendarSurfaceEvents || s == dbgen.CalendarSurfaceBoth
}

func WritesTasks(s dbgen.CalendarSurface) bool {
	return s == dbgen.CalendarSurfaceTasks || s == dbgen.CalendarSurfaceBoth
}

// ErrSurfaceNotGranted refuses a widening the account has no permission for.
var ErrSurfaceNotGranted = errors.New(
	"reconnect the account to allow that: Google has not granted the scope this needs")

// SetSurfaces changes which surfaces an account writes to.
//
// Narrowing retires what was written to the surface being dropped. Without
// that, turning tasks off would abandon every task already in somebody's list:
// Upkeepd would stop touching them, and nothing else knows they came from
// here, so they would sit there being ticked off for ever.
//
// Widening is refused unless Google already granted the scope. The consent
// screen is the only place that can be changed, so the honest answer is to say
// so rather than to store an intent that every sync then ignores.
func (g *Google) SetSurfaces(
	ctx context.Context, householdID, accountID uuid.UUID, want dbgen.CalendarSurface,
) (dbgen.CalendarAccount, error) {
	switch want {
	case dbgen.CalendarSurfaceEvents, dbgen.CalendarSurfaceTasks, dbgen.CalendarSurfaceBoth:
	default:
		return dbgen.CalendarAccount{}, badInput("surfaces must be events, tasks, or both")
	}

	var out dbgen.CalendarAccount
	err := g.db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		account, err := q.GetCalendarAccount(ctx, dbgen.GetCalendarAccountParams{
			HouseholdID: householdID, ID: accountID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}

		permitted := SurfacesFromScopes(account.Scopes)
		if (WritesEvents(want) && !WritesEvents(permitted)) ||
			(WritesTasks(want) && !WritesTasks(permitted)) {
			return ErrSurfaceNotGranted
		}
		if account.Surfaces == want {
			out = account
			return nil
		}

		// Retire the surface being dropped, before the change, so the rows are
		// still identifiable as belonging to it.
		if WritesEvents(account.Surfaces) && !WritesEvents(want) {
			if _, err := q.TombstoneAccountSurface(ctx, dbgen.TombstoneAccountSurfaceParams{
				HouseholdID: householdID, AccountID: accountID, Tasks: false,
			}); err != nil {
				return err
			}
		}
		if WritesTasks(account.Surfaces) && !WritesTasks(want) {
			if _, err := q.TombstoneAccountSurface(ctx, dbgen.TombstoneAccountSurfaceParams{
				HouseholdID: householdID, AccountID: accountID, Tasks: true,
			}); err != nil {
				return err
			}
		}

		out, err = q.SetCalendarAccountSurfaces(ctx, dbgen.SetCalendarAccountSurfacesParams{
			HouseholdID: householdID, ID: accountID, Surfaces: want,
		})
		return err
	})
	return out, err
}

// eventCalendarID is the Upkeepd calendar an account writes events to.
//
// There is deliberately no fallback to the account's primary calendar. That
// fallback put chores among somebody's personal events, where they can be
// neither hidden with one toggle nor shared without sharing everything else.
func eventCalendarID(account dbgen.CalendarAccount) (string, bool) {
	if account.TargetCalendarID == nil || *account.TargetCalendarID == "" {
		return "", false
	}
	return *account.TargetCalendarID, true
}

func needsEventCalendar(account dbgen.CalendarAccount) bool {
	_, has := eventCalendarID(account)
	return !has && WritesEvents(account.Surfaces) &&
		hasScope(account.Scopes, google.ScopeCalendar)
}

// EnsureEventCalendar gives an account that writes events a calendar of its
// own.
//
// Connecting creates one only when events are chosen at that moment and the
// create succeeds. An account connected for tasks and widened to events later,
// or one whose create failed, had none, so its events went to the primary
// calendar.
func (g *Google) EnsureEventCalendar(
	ctx context.Context, account dbgen.CalendarAccount,
) (dbgen.CalendarAccount, error) {
	if !needsEventCalendar(account) {
		return account, nil
	}
	token, err := g.AccessToken(ctx, account)
	if err != nil {
		return account, err
	}
	client := g.endpoints.Client(token)
	return g.adoptEventCalendar(ctx, account, func(ctx context.Context) (string, error) {
		created, err := client.CreateCalendar(ctx, "Upkeepd", "UTC")
		return created.ID, err
	})
}

// adoptEventCalendar is EnsureEventCalendar after the Google call, which the
// tests replace: the client's base URL is a constant.
func (g *Google) adoptEventCalendar(
	ctx context.Context,
	account dbgen.CalendarAccount,
	create func(context.Context) (string, error),
) (dbgen.CalendarAccount, error) {
	if !needsEventCalendar(account) {
		return account, nil
	}
	id, err := create(ctx)
	if err != nil {
		return account, fmt.Errorf("create the Upkeepd calendar: %w", err)
	}
	if err := g.db.InHousehold(ctx, []string{account.HouseholdID.String()}, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		if err := q.SetAccountTargetCalendar(ctx, dbgen.SetAccountTargetCalendarParams{
			HouseholdID: account.HouseholdID, ID: account.ID, TargetCalendarID: &id,
		}); err != nil {
			return err
		}
		// Events already written sit in the primary calendar. Retiring them
		// lets the deletion pass take them out of it, and the push writes them
		// again in the new one.
		_, err := q.TombstoneAccountSurface(ctx, dbgen.TombstoneAccountSurfaceParams{
			HouseholdID: account.HouseholdID, AccountID: account.ID, Tasks: false,
		})
		return err
	}); err != nil {
		return account, err
	}
	account.TargetCalendarID = &id
	return account, nil
}
