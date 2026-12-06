package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/store"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

var (
	ErrNotMember   = errors.New("not a member of this household")
	ErrLastOwner   = errors.New("a household must keep at least one owner")
	ErrForbidden   = errors.New("insufficient role for this action")
	ErrNotFound    = errors.New("not found")
	ErrInvalidZone = errors.New("unknown time zone")
)

// Households owns household membership and the tenant bootstrap.
type Households struct {
	db *store.Pool
}

func NewHouseholds(db *store.Pool) *Households { return &Households{db: db} }

// NewHouseholdInput describes a household to create.
type NewHouseholdInput struct {
	Name       string
	Timezone   string
	Locale     string
	UnitSystem string
	WeekStart  int16
	OwnerID    uuid.UUID
}

// Create makes a household, its owner membership, and its default categories.
//
// The id is generated here rather than by the database because row-level
// security has to be scoped to the new household before the insert, and the
// policy cannot admit a row whose id nothing has been scoped to yet.
func (h *Households) Create(ctx context.Context, in NewHouseholdInput) (dbgen.Household, error) {
	name, err := requiredText(in.Name, "name", 200)
	if err != nil {
		return dbgen.Household{}, err
	}
	in.Name = name
	if _, err := time.LoadLocation(in.Timezone); err != nil {
		return dbgen.Household{}, fmt.Errorf("%w: %q", ErrInvalidZone, in.Timezone)
	}
	if in.Locale == "" {
		in.Locale = "en-US"
	}
	if in.UnitSystem == "" {
		in.UnitSystem = "metric"
	}
	if in.UnitSystem != "metric" && in.UnitSystem != "imperial" {
		return dbgen.Household{}, badInput("unit_system must be metric or imperial")
	}
	if in.WeekStart < 0 || in.WeekStart > 6 {
		return dbgen.Household{}, badInput("week_start must be between 0 and 6")
	}

	id := uuid.New()
	var created dbgen.Household

	err = h.db.InHousehold(ctx, []string{id.String()}, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		var err error
		created, err = q.CreateHousehold(ctx, dbgen.CreateHouseholdParams{
			ID:         id,
			Name:       in.Name,
			Timezone:   in.Timezone,
			Locale:     in.Locale,
			UnitSystem: in.UnitSystem,
			WeekStart:  in.WeekStart,
		})
		if err != nil {
			return fmt.Errorf("create household: %w", err)
		}

		if _, err := q.AddMember(ctx, dbgen.AddMemberParams{
			HouseholdID: id,
			UserID:      in.OwnerID,
			Role:        dbgen.MemberRoleOwner,
		}); err != nil {
			return fmt.Errorf("add owner: %w", err)
		}

		if err := seedTaskCategories(ctx, q, id); err != nil {
			return err
		}
		return seedAssetTypes(ctx, q, id)
	})
	if err != nil {
		return dbgen.Household{}, err
	}
	return created, nil
}

func seedTaskCategories(ctx context.Context, q *dbgen.Queries, householdID uuid.UUID) error {
	for i, c := range DefaultTaskCategories {
		slug := c.Slug
		icon := c.Icon
		color := c.Color
		if _, err := q.CreateTaskCategory(ctx, dbgen.CreateTaskCategoryParams{
			HouseholdID: householdID,
			Name:        c.Name,
			Icon:        &icon,
			Color:       &color,
			SeededSlug:  &slug,
			SortOrder:   int32(i),
		}); err != nil {
			return fmt.Errorf("seed task category %q: %w", c.Slug, err)
		}
	}
	return nil
}

// Membership is a user's role in one household.
type Membership struct {
	HouseholdID uuid.UUID
	Role        dbgen.MemberRole
}

// MembershipsFor lists the households a user belongs to.
//
// It filters on the authenticated user id, never on a household the request
// named, so it cannot be used to reach into somebody else's household.
func (h *Households) MembershipsFor(ctx context.Context, userID uuid.UUID) ([]Membership, error) {
	var out []Membership
	// Runs as the user, not scoped to a household: this is the query that
	// discovers the scope, so it must work before one exists. The
	// member_self_read policy admits exactly a user's own membership rows.
	err := h.db.AsUser(ctx, userID, func(tx pgx.Tx) error {
		rows, err := dbgen.New(tx).ListHouseholdIDsForUser(ctx, userID)
		if err != nil {
			return err
		}
		out = make([]Membership, 0, len(rows))
		for _, r := range rows {
			out = append(out, Membership{HouseholdID: r.HouseholdID, Role: r.Role})
		}
		return nil
	})
	return out, err
}

// Authorize reports the caller's role in a household, or ErrNotMember.
func (h *Households) Authorize(ctx context.Context, userID, householdID uuid.UUID) (dbgen.MemberRole, error) {
	memberships, err := h.MembershipsFor(ctx, userID)
	if err != nil {
		return "", err
	}
	for _, m := range memberships {
		if m.HouseholdID == householdID {
			return m.Role, nil
		}
	}
	return "", ErrNotMember
}

// RoleAtLeast reports whether have meets the need threshold.
func RoleAtLeast(have, need dbgen.MemberRole) bool {
	rank := map[dbgen.MemberRole]int{
		dbgen.MemberRoleMember: 1,
		dbgen.MemberRoleAdmin:  2,
		dbgen.MemberRoleOwner:  3,
	}
	return rank[have] >= rank[need]
}

// EnqueueCleanupInTx queues the removal of everything written to a revoked
// calendar account, inside the transaction that revokes it.
type EnqueueCleanupInTx func(ctx context.Context, tx pgx.Tx, householdID, accountID uuid.UUID) error

// RemoveMember drops a membership, refusing to remove the last owner.
//
// Without that check a household can be orphaned: no one left who can invite,
// change roles, or delete it, and no way to recover without database access.
func (h *Households) RemoveMember(
	ctx context.Context, householdID, userID uuid.UUID, actor dbgen.MemberRole, enqueue EnqueueCleanupInTx,
) error {
	return h.db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		return RemoveMemberTx(ctx, tx, householdID, userID, actor, enqueue)
	})
}

// RemoveMemberTx is RemoveMember inside a transaction the caller owns, for
// callers that must commit something else with it. Instance administration
// writes its audit entry that way: a removal recorded in a second transaction
// can be lost while the removal stands.
//
// Everything the member could still reach the household through goes in the
// same transaction: the membership row alone leaves their feed URLs, the
// completion links they have seen, and the calendar accounts they connected.
func RemoveMemberTx(
	ctx context.Context, tx pgx.Tx, householdID, userID uuid.UUID, actor dbgen.MemberRole,
	enqueue EnqueueCleanupInTx,
) error {
	q := dbgen.New(tx)

	// Taken before the count below, so two removals racing for the last two
	// owners cannot both see two and both succeed.
	if err := q.LockHouseholdOwners(ctx, householdID.String()); err != nil {
		return err
	}

	member, err := q.GetMembership(ctx, dbgen.GetMembershipParams{
		HouseholdID: householdID,
		UserID:      userID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}

	// Nobody removes somebody who outranks them. Without this an admin can
	// remove the owners one by one, and the role above them means nothing.
	if !RoleAtLeast(actor, member.Role) {
		return ErrForbidden
	}

	if member.Role == dbgen.MemberRoleOwner {
		owners, err := q.CountOwners(ctx, householdID)
		if err != nil {
			return err
		}
		if owners <= 1 {
			return ErrLastOwner
		}
	}

	return revokeMember(ctx, tx, householdID, userID, enqueue)
}

// revokeMember deletes a membership and everything the member could still
// reach the household through. It applies none of the rules about who may
// remove whom: the caller does.
func revokeMember(
	ctx context.Context, tx pgx.Tx, householdID, userID uuid.UUID, enqueue EnqueueCleanupInTx,
) error {
	q := dbgen.New(tx)

	// The membership row goes first. A write that gives this member something
	// holds a share lock on it, so by the time the delete returns that write
	// has committed and the statements below see it.
	n, err := q.RemoveMember(ctx, dbgen.RemoveMemberParams{
		HouseholdID: householdID,
		UserID:      userID,
	})
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	// Membership is what entitles somebody to hear about this household's
	// chores, and notification_settings is keyed on the pair rather than
	// on the membership row, so nothing else would stop the reminders.
	if _, err := q.DeleteNotificationSettings(ctx, dbgen.DeleteNotificationSettingsParams{
		UserID: userID, HouseholdID: householdID,
	}); err != nil {
		return err
	}

	if err := q.RevokeFeedsForUser(ctx, dbgen.RevokeFeedsForUserParams{
		HouseholdID: householdID, UserID: userID,
	}); err != nil {
		return err
	}
	// Unconditional, unlike a feed revoke: the member also saw the links in
	// feeds and calendars that stay.
	if err := q.BumpLinkEpoch(ctx, householdID); err != nil {
		return err
	}
	if err := q.ClearTaskAssignments(ctx, dbgen.ClearTaskAssignmentsParams{
		HouseholdID: householdID, AssignedTo: &userID,
	}); err != nil {
		return err
	}

	accounts, err := q.RevokeCalendarAccountsForUser(ctx, dbgen.RevokeCalendarAccountsForUserParams{
		HouseholdID: householdID, UserID: &userID,
	})
	if err != nil {
		return err
	}
	for _, accountID := range accounts {
		if err := q.TombstoneAccountEvents(ctx, dbgen.TombstoneAccountEventsParams{
			HouseholdID: householdID, AccountID: accountID,
		}); err != nil {
			return err
		}
		if enqueue == nil {
			continue
		}
		if err := enqueue(ctx, tx, householdID, accountID); err != nil {
			return err
		}
	}
	return nil
}

// requireMember refuses a user who is not in the household, or whose role is
// below need.
//
// It is called beside every write that gives a user a way to reach the
// household: a feed URL, a calendar account. The API checked the membership
// before the request got here, and the member may have been removed since.
// The row stays locked until the caller's transaction ends, so the removal
// either waits for the write and then revokes it, or deletes the row first and
// the write is refused.
func requireMember(
	ctx context.Context, q *dbgen.Queries, householdID, userID uuid.UUID, need dbgen.MemberRole,
) error {
	if err := q.LockMemberUser(ctx, userID); err != nil {
		return err
	}
	role, err := q.LockMembership(ctx, dbgen.LockMembershipParams{
		HouseholdID: householdID, UserID: userID,
	})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !RoleAtLeast(role, need)) {
		return ErrForbidden
	}
	return err
}

// UpdateHouseholdInput is the writable shape of a household.
type UpdateHouseholdInput struct {
	Name       string
	Timezone   string
	Locale     string
	UnitSystem string
	WeekStart  int16
	// RollOverdueEvents shows an open overdue chore on today in synced and
	// subscribed calendars.
	RollOverdueEvents bool
}

// Update renames a household or changes how its schedules are interpreted.
//
// Changing the timezone does not rewrite existing occurrences. They were
// projected in the old zone and stay where they were put; the new zone applies
// from the next projection. Silently shifting a year of history because
// somebody corrected a typo would be worse than the inconsistency.
func (h *Households) Update(
	ctx context.Context, householdID uuid.UUID, in UpdateHouseholdInput,
) (dbgen.Household, error) {
	name, err := requiredText(in.Name, "name", 100)
	if err != nil {
		return dbgen.Household{}, err
	}
	if _, err := time.LoadLocation(in.Timezone); err != nil {
		return dbgen.Household{}, fmt.Errorf("%w: unknown timezone %q", ErrInvalidZone, in.Timezone)
	}
	if in.UnitSystem != "metric" && in.UnitSystem != "imperial" {
		return dbgen.Household{}, badInput("unit_system must be metric or imperial")
	}
	if in.WeekStart < 0 || in.WeekStart > 6 {
		return dbgen.Household{}, badInput("week_start must be between 0 and 6")
	}

	var out dbgen.Household
	err = h.db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		var err error
		out, err = dbgen.New(tx).UpdateHousehold(ctx, dbgen.UpdateHouseholdParams{
			ID:                householdID,
			Name:              name,
			Timezone:          in.Timezone,
			Locale:            in.Locale,
			UnitSystem:        in.UnitSystem,
			WeekStart:         in.WeekStart,
			RollOverdueEvents: in.RollOverdueEvents,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	})
	return out, err
}

// SetMemberRole promotes or demotes a member.
//
// Demoting the last owner is refused for the same reason removing them is:
// it leaves a household nobody can administer, with no way back short of SQL.
func (h *Households) SetMemberRole(
	ctx context.Context, householdID, userID uuid.UUID, role, actor dbgen.MemberRole,
) (dbgen.HouseholdMember, error) {
	var out dbgen.HouseholdMember
	err := h.db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		var err error
		out, err = SetMemberRoleTx(ctx, dbgen.New(tx), householdID, userID, role, actor)
		return err
	})
	return out, err
}

// SetMemberRoleTx is SetMemberRole inside a transaction the caller owns. See
// RemoveMemberTx for why instance administration needs it.
func SetMemberRoleTx(
	ctx context.Context, q *dbgen.Queries, householdID, userID uuid.UUID, role, actor dbgen.MemberRole,
) (dbgen.HouseholdMember, error) {
	switch role {
	case dbgen.MemberRoleOwner, dbgen.MemberRoleAdmin, dbgen.MemberRoleMember:
	default:
		return dbgen.HouseholdMember{}, badInput("role must be owner, admin, or member")
	}

	// Same lock as removal: demoting the last owner and removing them are
	// the same invariant, so they have to contend on the same thing.
	if err := q.LockHouseholdOwners(ctx, householdID.String()); err != nil {
		return dbgen.HouseholdMember{}, err
	}

	member, err := q.GetMembership(ctx, dbgen.GetMembershipParams{
		HouseholdID: householdID, UserID: userID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return dbgen.HouseholdMember{}, ErrNotFound
	}
	if err != nil {
		return dbgen.HouseholdMember{}, err
	}
	if member.Role == role {
		return member, nil
	}

	// Neither the role being taken away nor the one being granted may be
	// above the actor's own. Otherwise an admin promotes themselves to
	// owner and then does the owner-only things, and the hierarchy is
	// decoration.
	if !RoleAtLeast(actor, member.Role) || !RoleAtLeast(actor, role) {
		return dbgen.HouseholdMember{}, ErrForbidden
	}

	if member.Role == dbgen.MemberRoleOwner {
		owners, err := q.CountOwners(ctx, householdID)
		if err != nil {
			return dbgen.HouseholdMember{}, err
		}
		if owners <= 1 {
			return dbgen.HouseholdMember{}, ErrLastOwner
		}
	}

	out, err := q.SetMemberRole(ctx, dbgen.SetMemberRoleParams{
		HouseholdID: householdID, UserID: userID, Role: role,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return dbgen.HouseholdMember{}, ErrNotFound
	}
	return out, err
}

// Get reads one household, for the callers that need its current values before
// writing a partial update.
func (h *Households) Get(ctx context.Context, householdID uuid.UUID) (dbgen.Household, error) {
	var out dbgen.Household
	err := h.db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		var err error
		out, err = dbgen.New(tx).GetHousehold(ctx, householdID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	})
	return out, err
}

// ErrHouseholdDeleteNeedsConfirmation is returned when a delete arrives
// without the household's exact name. Unlike an asset, nothing in a household
// survives its deletion, so the name is always required rather than only when
// the impact happens to be destructive.
var ErrHouseholdDeleteNeedsConfirmation = errors.New(
	"deleting a household cannot be undone")

// ErrHouseholdNotEmpty is returned when other people are still members.
//
// Deletion is the one household action that destroys other people's data, and
// it cannot be undone. Removing the others first is reversible, takes one
// click each, and makes the act deliberate rather than unilateral: by the time
// the household is yours alone, nobody else loses anything they did not
// already lose.
var ErrHouseholdNotEmpty = errors.New(
	"remove the other members before deleting a household")

// HouseholdDeleteImpact is what deleting a household destroys. Every count is
// permanent: the foreign keys cascade and nothing is unlinked and kept.
type HouseholdDeleteImpact struct {
	Assets      int64 `json:"assets"`
	Tasks       int64 `json:"tasks"`
	Readings    int64 `json:"readings"`
	Attachments int64 `json:"attachments"`
	// Members includes the caller, so "yours alone" is Members == 1.
	Members int64 `json:"members"`
}

// DeleteImpact reports what a delete would destroy, so the confirmation can
// say it before anyone types anything.
func (h *Households) DeleteImpact(
	ctx context.Context, householdID uuid.UUID,
) (HouseholdDeleteImpact, error) {
	var out HouseholdDeleteImpact
	err := h.db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		row, err := dbgen.New(tx).HouseholdDeleteImpact(ctx, householdID)
		if err != nil {
			return err
		}
		out = HouseholdDeleteImpact{
			Assets: row.Assets, Tasks: row.Tasks, Readings: row.Readings,
			Attachments: row.Attachments, Members: row.Members,
		}
		return nil
	})
	return out, err
}

// Delete removes a household and everything in it, permanently.
//
// The caller must already have been authorized as an owner: this is the one
// action a household admin does not get, because an admin manages people and
// integrations while this destroys the thing they were managing.
//
// Instance administrators are deliberately not given a way in either. Row-level
// security applies to them exactly as it does to anyone else, so an instance
// admin cannot read a household they were not invited into, and a delete they
// cannot preview is not one they should be able to perform.
//
// The impact is counted inside the deleting transaction, so a task added while
// the dialog was open is included in what the caller confirmed. The attachment
// files are removed by a job enqueued in the same transaction, which is what
// makes a crash after the commit lose nothing.
func (h *Households) Delete(
	ctx context.Context, householdID uuid.UUID, confirmName string, enqueue EnqueueInTx,
) (HouseholdDeleteImpact, error) {
	var impact HouseholdDeleteImpact
	err := h.db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		household, err := q.GetHousehold(ctx, householdID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}

		row, err := q.HouseholdDeleteImpact(ctx, householdID)
		if err != nil {
			return err
		}
		impact = HouseholdDeleteImpact{
			Assets: row.Assets, Tasks: row.Tasks, Readings: row.Readings,
			Attachments: row.Attachments, Members: row.Members,
		}

		if impact.Members > 1 {
			return ErrHouseholdNotEmpty
		}
		if confirmName != household.Name {
			return ErrHouseholdDeleteNeedsConfirmation
		}

		keys, err := q.ListHouseholdAttachmentKeys(ctx, householdID)
		if err != nil {
			return err
		}

		n, err := q.DeleteHousehold(ctx, householdID)
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
		if len(keys) > 0 && enqueue != nil {
			return enqueue(ctx, tx, householdID, keys)
		}
		return nil
	})
	return impact, err
}
