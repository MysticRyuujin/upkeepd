package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/calendar/caldav"
	"github.com/MysticRyuujin/upkeepd/internal/store"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// A calendar account is revoked when the member who connected it leaves the
// household. Nothing is written to it after that. A cleanup job, separate from
// the sync job so the two cannot be merged in the queue, takes out of the
// provider everything Upkeepd put there and then drops the credentials.

// accountRevoked reports whether a sync's account was revoked while it ran.
//
// A sync reads it inside the transaction that records a write it has just
// made at the provider, lets that transaction commit, and then stops. The
// record is what the cleanup job deletes by, so the write that was in flight
// when the member left is not stranded in their calendar.
func accountRevoked(ctx context.Context, q *dbgen.Queries, account dbgen.CalendarAccount) (bool, error) {
	revoked, err := q.CalendarAccountRevoked(ctx, dbgen.CalendarAccountRevokedParams{
		HouseholdID: account.HouseholdID, ID: account.ID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	return revoked, err
}

// stopIfRevoked is accountRevoked for a step that has written nothing yet.
func stopIfRevoked(ctx context.Context, q *dbgen.Queries, account dbgen.CalendarAccount) error {
	revoked, err := accountRevoked(ctx, q, account)
	if err == nil && revoked {
		return ErrAccountDisconnected
	}
	return err
}

// checkNotRevoked is stopIfRevoked for a step that writes through another
// service and so has no transaction of its own to check in.
func checkNotRevoked(ctx context.Context, db *store.Pool, account dbgen.CalendarAccount) error {
	return db.InHousehold(ctx, []string{account.HouseholdID.String()}, func(tx pgx.Tx) error {
		return stopIfRevoked(ctx, dbgen.New(tx), account)
	})
}

// cleanupBatch bounds one read of the mappings still to delete.
const cleanupBatch = 200

// tombstoneRevoked retires every mapping of an account that is still revoked,
// and reports false, having changed nothing, for one that is not.
//
// The cleanup job read the account some time ago. An administrator may have
// connected it again since, and a sync of the restored account may have
// written new mappings. The account row is locked here so that the reconnect
// either came first and is seen, or waits until the mappings are retired and
// then starts from a state its own sync repairs.
func tombstoneRevoked(ctx context.Context, db *store.Pool, account dbgen.CalendarAccount) (bool, error) {
	err := db.InHousehold(ctx, []string{account.HouseholdID.String()}, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		if _, err := q.LockRevokedCalendarAccount(ctx, dbgen.LockRevokedCalendarAccountParams{
			HouseholdID: account.HouseholdID, ID: account.ID,
		}); err != nil {
			return err
		}
		return q.TombstoneAccountEvents(ctx, dbgen.TombstoneAccountEventsParams{
			HouseholdID: account.HouseholdID, AccountID: account.ID,
		})
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// stillRevoked is read before each batch of remote deletions, so a cleanup
// stops soon after the account it is emptying is connected again.
func stillRevoked(ctx context.Context, db *store.Pool, account dbgen.CalendarAccount) (bool, error) {
	var revoked bool
	err := db.InHousehold(ctx, []string{account.HouseholdID.String()}, func(tx pgx.Tx) error {
		var err error
		revoked, err = accountRevoked(ctx, dbgen.New(tx), account)
		return err
	})
	return revoked, err
}

func tombstonedEvents(ctx context.Context, db *store.Pool, account dbgen.CalendarAccount) ([]dbgen.ExternalEvent, error) {
	var out []dbgen.ExternalEvent
	err := db.InHousehold(ctx, []string{account.HouseholdID.String()}, func(tx pgx.Tx) error {
		var err error
		out, err = dbgen.New(tx).ListTombstonedEvents(ctx, dbgen.ListTombstonedEventsParams{
			AccountID: account.ID, MaxRows: cleanupBatch,
		})
		return err
	})
	return out, err
}

// errRemoteLeft reports mappings whose remote object could not be deleted.
func errRemoteLeft(ctx context.Context, db *store.Pool, account dbgen.CalendarAccount) error {
	left, err := tombstonedEvents(ctx, db, account)
	if err != nil {
		return err
	}
	if len(left) > 0 {
		return fmt.Errorf("%d or more items could not be removed from the provider", len(left))
	}
	return nil
}

// RemoveRemote deletes every event and task Upkeepd wrote through a revoked
// Google account. It returns an error while any is left, and nil as soon as
// the account is no longer revoked.
func (g *Google) RemoveRemote(ctx context.Context, log *slog.Logger, account dbgen.CalendarAccount) error {
	// Again, although the revocation already did it: a sync that was running
	// then may have recorded a mapping since.
	if revoked, err := tombstoneRevoked(ctx, g.db, account); err != nil || !revoked {
		return err
	}
	token, err := g.AccessToken(ctx, account)
	if err != nil {
		return err
	}
	client := g.endpoints.Client(token)

	var res SyncResult
	for {
		if revoked, err := stillRevoked(ctx, g.db, account); err != nil || !revoked {
			return err
		}
		before := res.Deleted
		if err := g.pushDeletions(ctx, log, client, account, "", &res); err != nil {
			return err
		}
		if res.Deleted == before {
			break
		}
	}
	return errRemoteLeft(ctx, g.db, account)
}

// ForgetRevoked drops a revoked account and withdraws its grant at Google.
//
// It does nothing to an account that is no longer revoked, so a reconnect
// that lands while the cleanup runs keeps what it restored.
func (g *Google) ForgetRevoked(ctx context.Context, account dbgen.CalendarAccount) error {
	var deleted dbgen.CalendarAccount
	err := g.db.InHousehold(ctx, []string{account.HouseholdID.String()}, func(tx pgx.Tx) error {
		var err error
		deleted, err = dbgen.New(tx).DeleteRevokedCalendarAccount(ctx, dbgen.DeleteRevokedCalendarAccountParams{
			HouseholdID: account.HouseholdID, ID: account.ID,
		})
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// Only for a Google account, as in Disconnect: a CalDAV row holds a
	// password in the same column.
	if isGoogleProvider(deleted.Provider) && deleted.RefreshToken != nil {
		if plain, err := g.cipher.Decrypt(deleted.RefreshToken, deleted.ID[:]); err == nil {
			_ = g.endpoints.Revoke(ctx, string(plain))
		}
	}
	return nil
}

// RemoveRemote deletes every object Upkeepd wrote through a revoked CalDAV
// account. It returns an error while any is left, and nil as soon as the
// account is no longer revoked.
func (c *CalDAV) RemoveRemote(ctx context.Context, log *slog.Logger, account dbgen.CalendarAccount) error {
	if revoked, err := tombstoneRevoked(ctx, c.db, account); err != nil || !revoked {
		return err
	}
	client, err := c.clientFor(account)
	if err != nil {
		return err
	}

	for {
		if revoked, err := stillRevoked(ctx, c.db, account); err != nil || !revoked {
			return err
		}
		pending, err := tombstonedEvents(ctx, c.db, account)
		if err != nil {
			return err
		}
		deleted := 0
		for _, mapping := range pending {
			// No If-Match. The object is being withdrawn whatever was done to
			// it on the server since, and a stale ETag must not keep it there.
			err := client.Delete(ctx, mapping.ExternalID, "")
			if errors.Is(err, caldav.ErrUnauthorized) {
				return ErrAccountDisconnected
			}
			if err != nil {
				log.Warn("delete caldav object", "href", mapping.ExternalID, "error", err)
				continue
			}
			if err := c.db.InHousehold(ctx, []string{account.HouseholdID.String()}, func(tx pgx.Tx) error {
				return dbgen.New(tx).DeleteExternalEvent(ctx, dbgen.DeleteExternalEventParams{
					HouseholdID: account.HouseholdID, ID: mapping.ID,
				})
			}); err != nil {
				return err
			}
			deleted++
		}
		if deleted == 0 {
			break
		}
	}
	return errRemoteLeft(ctx, c.db, account)
}

// recordWrite stores the mapping for something a sync has just written at the
// provider, and returns ErrAccountDisconnected when the sync must stop there.
func recordWrite(
	ctx context.Context, db *store.Pool, account dbgen.CalendarAccount, mapping dbgen.UpsertExternalEventParams,
) error {
	var revoked bool
	err := db.InHousehold(ctx, []string{account.HouseholdID.String()}, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		if _, err := q.UpsertExternalEvent(ctx, mapping); err != nil {
			return err
		}
		var err error
		revoked, err = accountRevoked(ctx, q, account)
		return err
	})
	if err == nil && revoked {
		return ErrAccountDisconnected
	}
	return err
}
