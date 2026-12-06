package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// GrantLifetime is how long an administrator's entry into a household lasts.
//
// An hour, because the work it exists for is a repair somebody is in the middle
// of. Long enough to finish, short enough that forgetting to close it is not
// the same as never having closed it.
const GrantLifetime = time.Hour

// Audit actions instance administration writes. Every one of them is stored
// with by_instance_admin set, which is what the administration screen reads and
// what a household-scoped writer cannot forge.
const (
	AuditHouseholdOpen   = "admin.household.open"
	AuditHouseholdClose  = "admin.household.close"
	AuditHouseholdDelete = "admin.household.delete"
	AuditMemberAdd       = "admin.member.add"
	AuditMemberRole      = "admin.member.role"
	AuditMemberRemove    = "admin.member.remove"
)

// HouseholdSummary is one row of the administration household list.
//
// It carries no asset or task count on purpose. Those tables are policy
// protected and this list runs with no household scope, so a count would read
// zero rather than fail. HouseholdDetail reports them from inside the household.
type HouseholdSummary struct {
	ID        uuid.UUID `json:"id"`
	Name      string    `json:"name"`
	Timezone  string    `json:"timezone"`
	Members   int64     `json:"members"`
	Owners    int64     `json:"owners"`
	CreatedAt time.Time `json:"created_at"`
	// Orphaned marks a household nobody can reach through membership. It is the
	// reason this screen exists.
	Orphaned bool `json:"orphaned"`
}

// AdminMember is one member of a household, as administration sees them.
type AdminMember struct {
	UserID      uuid.UUID        `json:"user_id"`
	Email       string           `json:"email"`
	DisplayName string           `json:"display_name"`
	Role        dbgen.MemberRole `json:"role"`
	JoinedAt    time.Time        `json:"joined_at"`
}

// AuditEntry is one recorded action.
type AuditEntry struct {
	HouseholdID *uuid.UUID     `json:"household_id"`
	ActorName   string         `json:"actor_name"`
	Action      string         `json:"action"`
	Subject     string         `json:"subject"`
	SubjectID   *uuid.UUID     `json:"subject_id"`
	ByAdmin     bool           `json:"by_instance_admin"`
	Detail      map[string]any `json:"detail"`
	OccurredAt  time.Time      `json:"occurred_at"`
}

// ListHouseholds returns every household on the instance.
func (a *Admin) ListHouseholds(ctx context.Context) ([]HouseholdSummary, error) {
	var out []HouseholdSummary
	err := a.db.AsInstanceAdmin(ctx, uuid.Nil, func(tx pgx.Tx) error {
		rows, err := dbgen.New(tx).ListHouseholdsForAdmin(ctx)
		if err != nil {
			return err
		}
		out = make([]HouseholdSummary, 0, len(rows))
		for _, r := range rows {
			out = append(out, HouseholdSummary{
				ID:        r.Household.ID,
				Name:      r.Household.Name,
				Timezone:  r.Household.Timezone,
				Members:   r.MemberCount,
				Owners:    r.OwnerCount,
				CreatedAt: r.Household.CreatedAt.Time,
				Orphaned:  r.MemberCount == 0,
			})
		}
		return nil
	})
	return out, err
}

// ListHouseholdMembers returns who is in one household.
//
// Separate from the household's own member list, which requires membership.
// Seeing who is in a household must not require entering it, or an
// administrator would have to break glass to answer "who do I grant this to".
func (a *Admin) ListHouseholdMembers(ctx context.Context, householdID uuid.UUID) ([]AdminMember, error) {
	var out []AdminMember
	err := a.db.AsInstanceAdmin(ctx, uuid.Nil, func(tx pgx.Tx) error {
		rows, err := dbgen.New(tx).ListMembersForAdmin(ctx, householdID)
		if err != nil {
			return err
		}
		out = make([]AdminMember, 0, len(rows))
		for _, r := range rows {
			out = append(out, AdminMember{
				UserID:      r.User.ID,
				Email:       r.User.Email,
				DisplayName: r.User.DisplayName,
				Role:        r.HouseholdMember.Role,
				JoinedAt:    r.HouseholdMember.JoinedAt.Time,
			})
		}
		return nil
	})
	return out, err
}

// HouseholdDetail reports what one household holds.
//
// Counts only, and it opens the household's scope to read them, because every
// table it counts is policy protected. It exposes no row: the screen shows what
// a delete would destroy so somebody can decide, not what the chores are.
func (a *Admin) HouseholdDetail(
	ctx context.Context, actor, householdID uuid.UUID,
) (dbgen.Household, HouseholdDeleteImpact, error) {
	var (
		household dbgen.Household
		impact    HouseholdDeleteImpact
	)
	err := a.db.AsUserInHousehold(ctx, actor, householdID, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		var err error
		household, err = q.GetHousehold(ctx, householdID)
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
		return nil
	})
	return household, impact, err
}

// AddHouseholdMember puts an account into a household.
//
// It refuses somebody who is already a member rather than updating their role.
// AddMember is an upsert, so calling it blindly would let "add Dana as a
// member" silently demote the household's only owner and orphan it. Changing a
// role is SetHouseholdMemberRole, which holds the owner lock.
func (a *Admin) AddHouseholdMember(
	ctx context.Context, actor, householdID, userID uuid.UUID, role dbgen.MemberRole,
) (AdminMember, error) {
	switch role {
	case dbgen.MemberRoleOwner, dbgen.MemberRoleAdmin, dbgen.MemberRoleMember:
	default:
		return AdminMember{}, badInput("role must be owner, admin, or member")
	}

	var out AdminMember
	err := a.db.AsInstanceAdminIn(ctx, actor, householdID, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		user, err := q.GetUserByID(ctx, userID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}

		// The same lock every owner change takes, so an add racing a removal
		// cannot land on a household that has just lost its last owner.
		if err := q.LockHouseholdOwners(ctx, householdID.String()); err != nil {
			return err
		}

		if _, err := q.GetMembership(ctx, dbgen.GetMembershipParams{
			HouseholdID: householdID, UserID: userID,
		}); err == nil {
			return ErrAlreadyMember
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		member, err := q.AddMember(ctx, dbgen.AddMemberParams{
			HouseholdID: householdID, UserID: userID, Role: role,
		})
		if err != nil {
			return err
		}
		out = AdminMember{
			UserID:      user.ID,
			Email:       user.Email,
			DisplayName: user.DisplayName,
			Role:        member.Role,
			JoinedAt:    member.JoinedAt.Time,
		}

		return writeAudit(ctx, q, auditInput{
			HouseholdID: &householdID,
			Actor:       actor,
			Action:      AuditMemberAdd,
			Subject:     "household_member",
			SubjectID:   &userID,
			Detail:      map[string]any{"role": string(role), "email": user.Email},
		})
	})
	return out, err
}

// SetHouseholdMemberRole changes a member's role.
//
// The owner invariant is not waived for an administrator. A household that has
// lost its owners is repaired by granting one, not by removing the last.
func (a *Admin) SetHouseholdMemberRole(
	ctx context.Context, actor, householdID, userID uuid.UUID, role dbgen.MemberRole,
) error {
	return a.db.AsInstanceAdminIn(ctx, actor, householdID, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		before, err := q.GetMembership(ctx, dbgen.GetMembershipParams{
			HouseholdID: householdID, UserID: userID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}

		// Owner as the actor rank: an instance administrator outranks every
		// household role, so the rank checks inside never refuse them. The
		// last-owner check still applies, and that is the one that matters.
		if _, err := SetMemberRoleTx(ctx, q, householdID, userID, role, dbgen.MemberRoleOwner); err != nil {
			return err
		}
		if before.Role == role {
			return nil
		}

		return writeAudit(ctx, q, auditInput{
			HouseholdID: &householdID,
			Actor:       actor,
			Action:      AuditMemberRole,
			Subject:     "household_member",
			SubjectID:   &userID,
			Detail:      map[string]any{"from": string(before.Role), "to": string(role)},
		})
	})
}

// RemoveHouseholdMember drops a membership.
func (a *Admin) RemoveHouseholdMember(
	ctx context.Context, actor, householdID, userID uuid.UUID, enqueue EnqueueCleanupInTx,
) error {
	return a.db.AsInstanceAdminIn(ctx, actor, householdID, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		before, err := q.GetMembership(ctx, dbgen.GetMembershipParams{
			HouseholdID: householdID, UserID: userID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}

		if err := RemoveMemberTx(ctx, tx, householdID, userID, dbgen.MemberRoleOwner, enqueue); err != nil {
			return err
		}

		return writeAudit(ctx, q, auditInput{
			HouseholdID: &householdID,
			Actor:       actor,
			Action:      AuditMemberRemove,
			Subject:     "household_member",
			SubjectID:   &userID,
			Detail:      map[string]any{"role": string(before.Role)},
		})
	})
}

// OpenHousehold grants the caller temporary access to a household's data.
//
// The reason is required and stored, and the audit entry is written into the
// household's own log, so its members can see that somebody came in and why.
func (a *Admin) OpenHousehold(
	ctx context.Context, actor, householdID uuid.UUID, reason string,
) (dbgen.AdminHouseholdGrant, error) {
	reason, err := requiredText(reason, "reason", 500)
	if err != nil {
		return dbgen.AdminHouseholdGrant{}, err
	}

	var out dbgen.AdminHouseholdGrant
	err = a.db.AsInstanceAdminIn(ctx, actor, householdID, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		if _, err := q.GetHousehold(ctx, householdID); errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}

		var err error
		out, err = q.UpsertAdminGrant(ctx, dbgen.UpsertAdminGrantParams{
			UserID:      actor,
			HouseholdID: householdID,
			Reason:      reason,
			ExpiresAt:   pgtype.Timestamptz{Time: a.clock.Now().Add(GrantLifetime), Valid: true},
		})
		if err != nil {
			return err
		}

		return writeAudit(ctx, q, auditInput{
			HouseholdID: &householdID,
			Actor:       actor,
			Action:      AuditHouseholdOpen,
			Subject:     "household",
			SubjectID:   &householdID,
			Detail: map[string]any{
				"reason":     reason,
				"expires_at": out.ExpiresAt.Time,
			},
		})
	})
	return out, err
}

// CloseHousehold ends the caller's access before it expires.
func (a *Admin) CloseHousehold(ctx context.Context, actor, householdID uuid.UUID) error {
	return a.db.AsInstanceAdminIn(ctx, actor, householdID, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		n, err := q.DeleteAdminGrant(ctx, dbgen.DeleteAdminGrantParams{
			UserID: actor, HouseholdID: householdID,
		})
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}

		return writeAudit(ctx, q, auditInput{
			HouseholdID: &householdID,
			Actor:       actor,
			Action:      AuditHouseholdClose,
			Subject:     "household",
			SubjectID:   &householdID,
		})
	})
}

// HouseholdGrant reports whether the user holds a live grant for a household.
//
// A primary-key read with an expiry predicate, called from the authorization
// path only after ordinary membership has already failed, so a member never
// pays for it.
func (a *Admin) HouseholdGrant(ctx context.Context, userID, householdID uuid.UUID) (bool, error) {
	var held bool
	err := a.db.Unscoped(ctx, func(tx pgx.Tx) error {
		_, err := dbgen.New(tx).GetAdminGrant(ctx, dbgen.GetAdminGrantParams{
			UserID: userID, HouseholdID: householdID,
			AsOf: pgtype.Timestamptz{Time: a.clock.Now(), Valid: true},
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		held = true
		return nil
	})
	return held, err
}

// GrantsFor lists the caller's live grants, so the interface can say which
// households it is currently inside.
func (a *Admin) GrantsFor(ctx context.Context, userID uuid.UUID) ([]dbgen.AdminHouseholdGrant, error) {
	var out []dbgen.AdminHouseholdGrant
	err := a.db.Unscoped(ctx, func(tx pgx.Tx) error {
		var err error
		out, err = dbgen.New(tx).ListAdminGrantsForUser(ctx, dbgen.ListAdminGrantsForUserParams{
			UserID: userID,
			AsOf:   pgtype.Timestamptz{Time: a.clock.Now(), Valid: true},
		})
		return err
	})
	return out, err
}

// DeleteHousehold removes a household and everything in it.
//
// This is the recovery path for a household with no members, which nothing else
// can reach: every household-scoped policy keys on membership, so an ownerless
// household is invisible to its own routes.
//
// The audit entry is written with no household id, because audit_log cascades
// on that column and the row would be destroyed by the delete it records. The
// id and the name go in the detail instead.
func (a *Admin) DeleteHousehold(
	ctx context.Context, actor, householdID uuid.UUID, confirmName string, enqueue EnqueueInTx,
) (HouseholdDeleteImpact, error) {
	var impact HouseholdDeleteImpact

	household, impact, err := a.HouseholdDetail(ctx, actor, householdID)
	if err != nil {
		return impact, err
	}
	if confirmName != household.Name {
		return impact, ErrHouseholdDeleteNeedsConfirmation
	}

	err = a.db.AsInstanceAdminIn(ctx, actor, householdID, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		// Counted again inside the transaction, so a task added since the
		// preview is included in what the audit entry records.
		row, err := q.HouseholdDeleteImpact(ctx, householdID)
		if err != nil {
			return err
		}
		impact = HouseholdDeleteImpact{
			Assets: row.Assets, Tasks: row.Tasks, Readings: row.Readings,
			Attachments: row.Attachments, Members: row.Members,
		}

		keys, err := q.ListHouseholdAttachmentKeys(ctx, householdID)
		if err != nil {
			return err
		}

		// Before the delete, or the cascade takes the row with it even without
		// a household id: the actor reference survives, but the insert has to
		// happen while the transaction can still see what it is describing.
		if err := writeAudit(ctx, q, auditInput{
			Actor:     actor,
			Action:    AuditHouseholdDelete,
			Subject:   "household",
			SubjectID: &householdID,
			Detail: map[string]any{
				"household_id":   householdID.String(),
				"household_name": household.Name,
				"assets":         impact.Assets,
				"tasks":          impact.Tasks,
				"members":        impact.Members,
			},
		}); err != nil {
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

// AuditEntries returns what administration has done, newest first.
func (a *Admin) AuditEntries(ctx context.Context, limit int32) ([]AuditEntry, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var out []AuditEntry
	err := a.db.AsInstanceAdmin(ctx, uuid.Nil, func(tx pgx.Tx) error {
		rows, err := dbgen.New(tx).ListAdminAuditEntries(ctx, limit)
		if err != nil {
			return err
		}
		out = make([]AuditEntry, 0, len(rows))
		for _, r := range rows {
			out = append(out, auditView(r.AuditLog, r.ActorName))
		}
		return nil
	})
	return out, err
}

// AuditEntries returns one household's own log, for its members. It is how
// somebody in a household finds out that an administrator opened it.
func (h *Households) AuditEntries(
	ctx context.Context, householdID uuid.UUID, limit int32,
) ([]AuditEntry, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var out []AuditEntry
	err := h.db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		rows, err := dbgen.New(tx).ListHouseholdAuditEntries(ctx, dbgen.ListHouseholdAuditEntriesParams{
			HouseholdID: &householdID, MaxRows: limit,
		})
		if err != nil {
			return err
		}
		out = make([]AuditEntry, 0, len(rows))
		for _, r := range rows {
			out = append(out, auditView(r.AuditLog, r.ActorName))
		}
		return nil
	})
	return out, err
}

func auditView(row dbgen.AuditLog, actor *string) AuditEntry {
	entry := AuditEntry{
		HouseholdID: row.HouseholdID,
		Action:      row.Action,
		Subject:     row.Subject,
		SubjectID:   row.SubjectID,
		ByAdmin:     row.ByInstanceAdmin,
		OccurredAt:  row.OccurredAt.Time,
	}
	if actor != nil {
		entry.ActorName = *actor
	}
	if len(row.Detail) > 0 {
		_ = json.Unmarshal(row.Detail, &entry.Detail)
	}
	return entry
}

type auditInput struct {
	HouseholdID *uuid.UUID
	Actor       uuid.UUID
	Action      string
	Subject     string
	SubjectID   *uuid.UUID
	Detail      map[string]any
}

// writeAudit records one administration action.
//
// It takes the caller's queries rather than opening its own transaction, so the
// entry commits with the change it describes. A record written separately can
// be lost while the change it was recording stands, which is the one failure an
// audit trail must not have.
func writeAudit(ctx context.Context, q *dbgen.Queries, in auditInput) error {
	detail := []byte("{}")
	if len(in.Detail) > 0 {
		encoded, err := json.Marshal(in.Detail)
		if err != nil {
			return fmt.Errorf("audit detail: %w", err)
		}
		detail = encoded
	}

	actor := &in.Actor
	if in.Actor == uuid.Nil {
		actor = nil
	}

	return q.WriteAuditEntry(ctx, dbgen.WriteAuditEntryParams{
		HouseholdID:     in.HouseholdID,
		ActorUserID:     actor,
		Action:          in.Action,
		Subject:         in.Subject,
		SubjectID:       in.SubjectID,
		ByInstanceAdmin: true,
		Detail:          detail,
	})
}
