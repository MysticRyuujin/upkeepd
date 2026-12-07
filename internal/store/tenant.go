package store

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Settings the row-level security policies read.
const (
	HouseholdKey = "upkeepd.household_ids"
	UserKey      = "upkeepd.user_id"
	// TokenLookupKey opens the narrow read-only mode used to resolve a feed
	// URL or a completion link, where the token is what names the household
	// and so no scope can exist yet.
	TokenLookupKey = "upkeepd.token_lookup"
	// MaintenanceKey opens instance-wide background work. It admits listing
	// households and nothing else, so a maintenance pass still has to enter a
	// household scope before it touches anything tenant-owned.
	MaintenanceKey = "upkeepd.maintenance"
	// InstanceAdminKey opens the account and household lists. It admits reading
	// membership rows across households, which is what "belongs to 3
	// households" needs, the households themselves, and the audit entries
	// administration wrote. It admits no domain table.
	InstanceAdminKey = "upkeepd.instance_admin"
)

// Scope is the identity a transaction runs under.
//
// Two dimensions, because they answer different questions. HouseholdIDs says
// which tenant's data is in view. UserID says who is acting, and exists so a
// user can read their own membership rows before any household scope is
// known: that lookup is what determines the scope in the first place.
type Scope struct {
	UserID       uuid.UUID
	HouseholdIDs []uuid.UUID
	// TokenLookup admits a credential lookup by hash. Deliberately explicit:
	// a query that forgets to set it sees nothing, so the mode cannot be
	// entered by accident.
	TokenLookup bool
	// Maintenance admits listing households, for background work that spans
	// tenants. It grants nothing else.
	Maintenance bool
	// InstanceAdmin admits reading membership rows, the household list, and
	// the audit entries administration itself wrote, all instance-wide. It
	// admits no domain table, so an administrator still cannot read a
	// household's chores: that needs a household scope, and the grant that
	// justifies one is a separate, expiring, audited act.
	InstanceAdmin bool
}

// Tx runs fn in a transaction with the given scope applied.
//
// The scope is set with set_config bound to the transaction, so it cannot leak
// to the next user of a pooled connection. It uses bind parameters because
// SET LOCAL takes none, which would otherwise make this an injection site.
func (p *Pool) Tx(ctx context.Context, s Scope, fn func(pgx.Tx) error) error {
	return p.scopedTx(ctx, pgx.TxOptions{}, s, fn)
}

// InHouseholdSnapshot runs fn scoped to one household in a read-only
// transaction that sees one snapshot for its whole length, so a reader that
// walks several tables gets rows that belong together.
func (p *Pool) InHouseholdSnapshot(ctx context.Context, householdID uuid.UUID, fn func(pgx.Tx) error) error {
	return p.scopedTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly},
		Scope{HouseholdIDs: []uuid.UUID{householdID}}, fn)
}

func (p *Pool) scopedTx(ctx context.Context, opts pgx.TxOptions, s Scope, fn func(pgx.Tx) error) error {
	tx, err := p.pool.BeginTx(ctx, opts)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// true = local to this transaction.
	if len(s.HouseholdIDs) > 0 {
		// The isolation policies parse this list, so the format is fixed:
		// canonical uuids joined by commas.
		ids := make([]string, len(s.HouseholdIDs))
		for i, id := range s.HouseholdIDs {
			ids[i] = id.String()
		}
		if _, err := tx.Exec(ctx, "SELECT set_config($1, $2, true)",
			HouseholdKey, strings.Join(ids, ",")); err != nil {
			return fmt.Errorf("set household scope: %w", err)
		}
	}
	if s.UserID != uuid.Nil {
		if _, err := tx.Exec(ctx, "SELECT set_config($1, $2, true)",
			UserKey, s.UserID.String()); err != nil {
			return fmt.Errorf("set user scope: %w", err)
		}
	}
	if s.TokenLookup {
		if _, err := tx.Exec(ctx, "SELECT set_config($1, 'on', true)",
			TokenLookupKey); err != nil {
			return fmt.Errorf("set token lookup mode: %w", err)
		}
	}
	if s.Maintenance {
		if _, err := tx.Exec(ctx, "SELECT set_config($1, 'on', true)",
			MaintenanceKey); err != nil {
			return fmt.Errorf("set maintenance mode: %w", err)
		}
	}
	if s.InstanceAdmin {
		if _, err := tx.Exec(ctx, "SELECT set_config($1, 'on', true)",
			InstanceAdminKey); err != nil {
			return fmt.Errorf("set instance admin mode: %w", err)
		}
	}

	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// InHousehold runs fn scoped to one household.
func (p *Pool) InHousehold(ctx context.Context, householdID uuid.UUID, fn func(pgx.Tx) error) error {
	return p.Tx(ctx, Scope{HouseholdIDs: []uuid.UUID{householdID}}, fn)
}

// InHouseholds runs fn scoped to several households at once.
func (p *Pool) InHouseholds(ctx context.Context, householdIDs []uuid.UUID, fn func(pgx.Tx) error) error {
	if len(householdIDs) == 0 {
		return fmt.Errorf("InHouseholds: no household given")
	}
	return p.Tx(ctx, Scope{HouseholdIDs: householdIDs}, fn)
}

// AsUser runs fn as a user with no household scope. It is for the paths that
// precede a household: login, sign-up, and membership lookup.
func (p *Pool) AsUser(ctx context.Context, userID uuid.UUID, fn func(pgx.Tx) error) error {
	return p.Tx(ctx, Scope{UserID: userID}, fn)
}

// Unscoped runs fn with no scope at all, for instance-wide background work.
// Row-level security still hides every tenant-scoped row, so this is not a way
// around isolation.
func (p *Pool) Unscoped(ctx context.Context, fn func(pgx.Tx) error) error {
	return p.Tx(ctx, Scope{}, fn)
}

// Maintenance runs fn in instance-wide background mode, which admits listing
// households. Everything tenant-owned still requires a household scope, so a
// maintenance pass reads the tenant list and then works through it one
// household at a time.
func (p *Pool) Maintenance(ctx context.Context, fn func(pgx.Tx) error) error {
	return p.Tx(ctx, Scope{Maintenance: true}, fn)
}

// AsInstanceAdmin runs fn with instance-wide account administration.
//
// It admits reading membership rows, the household list, and the entries
// administration itself wrote. Every domain table keeps its ordinary policy, so
// this is not a way to read a household's data: seeing that needs a household
// scope, which AsUserInHousehold gives and this does not.
//
// The acting user is set as well, so a row this transaction writes can name who
// wrote it.
func (p *Pool) AsInstanceAdmin(ctx context.Context, userID uuid.UUID, fn func(pgx.Tx) error) error {
	return p.Tx(ctx, Scope{UserID: userID, InstanceAdmin: true}, fn)
}

// AsUserInHousehold runs fn as one user inside one household.
//
// The same scope an ordinary member gets, plus the acting user, which is what
// an audit row needs to name an actor. Deliberately not combined with
// InstanceAdmin: a write only ever needs the household scope, and adding the
// admin flag would widen every read in the transaction for nothing.
func (p *Pool) AsUserInHousehold(
	ctx context.Context, userID, householdID uuid.UUID, fn func(pgx.Tx) error,
) error {
	return p.Tx(ctx, Scope{UserID: userID, HouseholdIDs: []uuid.UUID{householdID}}, fn)
}

// ByToken runs fn in credential-lookup mode, for resolving a feed URL or a
// completion link. It admits reading the row that identifies the household,
// and nothing tenant-scoped beyond it: the domain tables keep their ordinary
// policies, so the caller must still open a scoped transaction to read a task.
func (p *Pool) ByToken(ctx context.Context, fn func(pgx.Tx) error) error {
	return p.Tx(ctx, Scope{TokenLookup: true}, fn)
}

// AsInstanceAdminIn runs fn as an instance administrator acting inside one
// household.
//
// Both the household scope and the admin flag, which is more than a write
// needs to reach the rows: member_write and the audit policy key on the
// household alone. The flag is here because audit_log refuses to let anything
// set by_instance_admin unless the transaction can prove it is administration.
// That column is what the instance-wide audit view keys on, so making it
// settable from an ordinary household scope would let a household put a row of
// its own choosing in front of every administrator.
//
// Use AsUserInHousehold for administration that writes no audit entry.
func (p *Pool) AsInstanceAdminIn(
	ctx context.Context, userID, householdID uuid.UUID, fn func(pgx.Tx) error,
) error {
	return p.Tx(ctx, Scope{
		UserID:        userID,
		InstanceAdmin: true,
		HouseholdIDs:  []uuid.UUID{householdID},
	}, fn)
}
