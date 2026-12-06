package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/MysticRyuujin/upkeepd/internal/auth"
	"github.com/MysticRyuujin/upkeepd/internal/calendar/google"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// WebhookPath is where Google posts change notifications.
const WebhookPath = "/api/v1/webhooks/google"

// renewBefore is how far ahead of expiry a channel is replaced.
//
// Generous, because the new channel has to exist before the old one lapses or
// there is a window with no notifications at all. Overlap is harmless: a
// notification is only a hint to resync, so a duplicate costs one extra read.
const renewBefore = 24 * time.Hour

// ErrPushUnavailable reports an instance Google cannot reach.
var ErrPushUnavailable = errors.New("push notifications need a public HTTPS address")

// PushSupported reports whether this instance can receive Google notifications.
//
// Google requires a publicly reachable HTTPS endpoint with a certificate it
// trusts. A LAN-only install, which is a common way to run Upkeepd, simply
// cannot receive push, so it polls instead. Saying so plainly beats letting
// the user wonder why nothing arrives.
func (g *Google) PushSupported() bool {
	u, err := url.Parse(g.baseURL)
	if err != nil || u.Scheme != "https" {
		return false
	}
	host := u.Hostname()
	return host != "localhost" && !strings.HasSuffix(host, ".local") &&
		!strings.HasSuffix(host, ".internal")
}

// EnsureWatch opens a push channel for an account, if this instance can
// receive one.
func (g *Google) EnsureWatch(ctx context.Context, account dbgen.CalendarAccount) error {
	if !g.PushSupported() {
		return ErrPushUnavailable
	}
	// Push is a Calendar API feature and Tasks has none, so an account that
	// writes only tasks has nothing to watch. It also has no Upkeepd calendar,
	// so the calendar id below would fall back to the account's own primary
	// calendar: a channel over everything in somebody's personal calendar, to
	// carry changes to events Upkeepd never wrote.
	if !WritesEvents(account.Surfaces) || !hasScope(account.Scopes, google.ScopeCalendar) {
		return ErrPushUnavailable
	}

	calendarID, hasCalendar := eventCalendarID(account)
	if !hasCalendar {
		return ErrPushUnavailable
	}

	token, err := g.AccessToken(ctx, account)
	if err != nil {
		return err
	}
	client := g.endpoints.Client(token)

	channelID := uuid.NewString()
	verification, verificationHash, err := auth.NewToken()
	if err != nil {
		return err
	}

	resp, err := client.Watch(ctx, calendarID, google.WatchRequest{
		ID:      channelID,
		Address: g.baseURL + WebhookPath,
		// Echoed back in every notification, so one forged for another
		// household's channel is rejected.
		Token: verification,
	})
	if err != nil {
		return fmt.Errorf("open watch channel: %w", err)
	}

	// The expiration Google returns is authoritative. The default TTL is seven
	// days, not the thirty it is easy to assume, and renewing on an assumed
	// schedule means the channel lapses and notifications stop with nothing
	// logged to say so.
	expires, err := resp.ExpiresAt()
	if err != nil {
		return err
	}

	return g.db.InHousehold(ctx, []string{account.HouseholdID.String()}, func(tx pgx.Tx) error {
		_, err := dbgen.New(tx).CreateWatchChannel(ctx, dbgen.CreateWatchChannelParams{
			HouseholdID:       account.HouseholdID,
			AccountID:         account.ID,
			CalendarID:        calendarID,
			ChannelID:         resp.ID,
			ResourceID:        resp.ResourceID,
			VerificationToken: verificationHash,
			ExpiresAt:         pgtype.Timestamptz{Time: expires, Valid: true},
		})
		return err
	})
}

// RenewWatches replaces channels approaching expiry.
func (g *Google) RenewWatches(ctx context.Context, log *slog.Logger) error {
	if !g.PushSupported() {
		return nil
	}

	var expiring []dbgen.WatchChannel
	if err := g.db.Maintenance(ctx, func(tx pgx.Tx) error {
		var err error
		expiring, err = dbgen.New(tx).ListExpiringWatchChannels(ctx, dbgen.ListExpiringWatchChannelsParams{
			Before:  pgtype.Timestamptz{Time: g.clock.Now().Add(renewBefore), Valid: true},
			MaxRows: 100,
		})
		return err
	}); err != nil {
		return err
	}

	for _, channel := range expiring {
		var account dbgen.CalendarAccount
		if err := g.db.InHousehold(ctx, []string{channel.HouseholdID.String()}, func(tx pgx.Tx) error {
			var err error
			account, err = dbgen.New(tx).GetCalendarAccount(ctx, dbgen.GetCalendarAccountParams{
				HouseholdID: channel.HouseholdID, ID: channel.AccountID,
			})
			return err
		}); err != nil {
			continue
		}

		if err := g.EnsureWatch(ctx, account); err != nil {
			// An account that stopped writing events has no push to renew.
			// That is the configuration working, not a fault, so it must not
			// be reported as one: the channel is left to expire on its own.
			if errors.Is(err, ErrPushUnavailable) {
				continue
			}
			// Renewal failing costs latency, never correctness: polling still
			// carries the load. Marking it degraded means the UI can say so
			// rather than the integration going quietly silent.
			log.Warn("watch channel renewal failed, falling back to polling",
				"account", account.ID, "error", err)
			if err := g.db.InHousehold(ctx, []string{channel.HouseholdID.String()}, func(tx pgx.Tx) error {
				return dbgen.New(tx).MarkWatchDegraded(ctx, channel.ChannelID)
			}); err != nil {
				log.Warn("mark watch channel degraded", "account", account.ID, "error", err)
			}
			continue
		}

		// The old channel is stopped only after the new one exists, so there
		// is never a window with no coverage.
		if token, err := g.AccessToken(ctx, account); err == nil {
			// A channel Google has already dropped is the desired end state,
			// so a failure here only leaves it to expire on its own.
			if err := g.endpoints.Client(token).StopWatch(ctx, channel.ChannelID, channel.ResourceID); err != nil {
				log.Warn("stop watch channel", "account", account.ID, "error", err)
			}
		}
		if err := g.db.InHousehold(ctx, []string{channel.HouseholdID.String()}, func(tx pgx.Tx) error {
			return dbgen.New(tx).DeleteWatchChannel(ctx, dbgen.DeleteWatchChannelParams{
				HouseholdID: channel.HouseholdID, ChannelID: channel.ChannelID,
			})
		}); err != nil {
			log.Warn("delete watch channel", "account", account.ID, "error", err)
		}
	}
	return nil
}

// Notification is a verified Google push.
type Notification struct {
	AccountID   uuid.UUID
	HouseholdID uuid.UUID
}

// VerifyNotification checks a webhook and reports which account it concerns.
//
// The payload carries no change data at all: a notification says only that
// something moved. The response to one is always to run an incremental sync,
// never to trust anything in the request.
func (g *Google) VerifyNotification(ctx context.Context, channelID, resourceID, token string) (Notification, error) {
	var out Notification

	err := g.db.ByToken(ctx, func(tx pgx.Tx) error {
		// The webhook arrives with only a channel id, before any household is
		// known, so this read uses the narrow credential-lookup mode.
		channel, err := dbgen.New(tx).GetWatchChannel(ctx, channelID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		// Constant time, and required: without it anyone who learns a channel
		// id can make an instance resync on demand.
		if !auth.EqualTokens(channel.VerificationToken, auth.HashToken(token)) {
			return ErrNotFound
		}
		if resourceID != "" && channel.ResourceID != resourceID {
			return ErrNotFound
		}
		out = Notification{AccountID: channel.AccountID, HouseholdID: channel.HouseholdID}
		return nil
	})
	return out, err
}
