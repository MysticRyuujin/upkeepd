package jobs

import (
	"context"
	"crypto/rand"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/store"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

func randomHash(t *testing.T) []byte {
	t.Helper()
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("random hash: %v", err)
	}
	return b
}

func pruneUser(t *testing.T, db *store.Pool) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	var user dbgen.User
	if err := db.Unscoped(ctx, func(tx pgx.Tx) error {
		var err error
		user, err = dbgen.New(tx).CreateUser(ctx, dbgen.CreateUserParams{
			Email: uuid.NewString() + "@example.com", DisplayName: "Prune",
		})
		return err
	}); err != nil {
		t.Fatalf("create user: %v", err)
	}
	return user.ID
}

func runPrune(t *testing.T, db *store.Pool) {
	t.Helper()
	r := NewReminders(db, NewQueue(db), domain.SystemClock(), discard(), "https://upkeepd.test")
	if err := r.handlePrune(context.Background(), Job{}); err != nil {
		t.Fatalf("handlePrune: %v", err)
	}
}

func TestPruneRemovesSpentAuthTokens(t *testing.T) {
	db := store.OpenTestPool(t)
	ctx := context.Background()
	user := pruneUser(t, db)
	expired, consumed, live := randomHash(t), randomHash(t), randomHash(t)

	if err := db.Unscoped(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			`INSERT INTO auth_tokens (token_hash, purpose, user_id, expires_at, consumed_at) VALUES
			     ($1, 'password_reset', $4, now() - interval '1 minute', NULL),
			     ($2, 'email_verify', $4, now() + interval '1 hour', now()),
			     ($3, 'password_reset', $4, now() + interval '1 hour', NULL)`,
			expired, consumed, live, user)
		return err
	}); err != nil {
		t.Fatalf("seed auth tokens: %v", err)
	}

	runPrune(t, db)

	if err := db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		for name, hash := range map[string][]byte{"expired": expired, "consumed": consumed} {
			if _, err := q.GetAuthToken(ctx, hash); !errors.Is(err, pgx.ErrNoRows) {
				t.Errorf("the %s token is still there: %v", name, err)
			}
		}
		// The resend interval is measured against this row.
		if _, err := q.GetLiveAuthTokenFor(ctx, dbgen.GetLiveAuthTokenForParams{
			UserID: &user, Purpose: dbgen.TokenPurposePasswordReset,
		}); err != nil {
			t.Errorf("the live token was pruned: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("read auth tokens: %v", err)
	}
}

func TestPruneRemovesExpiredAuthChallenges(t *testing.T) {
	db := store.OpenTestPool(t)
	ctx := context.Background()
	expired, live := randomHash(t), randomHash(t)

	if err := db.Unscoped(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			`INSERT INTO auth_challenges (challenge_hash, kind, expires_at) VALUES
			     ($1, 'sso', now() - interval '1 minute'),
			     ($2, 'sso', now() + interval '10 minutes')`,
			expired, live)
		return err
	}); err != nil {
		t.Fatalf("seed auth challenges: %v", err)
	}

	runPrune(t, db)

	remaining := map[string]bool{}
	if err := db.Unscoped(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx,
			`SELECT challenge_hash FROM auth_challenges WHERE challenge_hash = ANY ($1)`,
			[][]byte{expired, live})
		if err != nil {
			return err
		}
		hashes, err := pgx.CollectRows(rows, pgx.RowTo[[]byte])
		for _, h := range hashes {
			remaining[string(h)] = true
		}
		return err
	}); err != nil {
		t.Fatalf("read auth challenges: %v", err)
	}
	if remaining[string(expired)] {
		t.Error("the expired challenge is still there")
	}
	if !remaining[string(live)] {
		t.Error("the live challenge was pruned")
	}
}

// oauth_states is under forced row-level security, so a sweep in the wrong
// scope reports success and deletes nothing.
func TestPruneRemovesExpiredOAuthStates(t *testing.T) {
	db := store.OpenTestPool(t)
	ctx := context.Background()
	user := pruneUser(t, db)
	householdID := uuid.New()
	expired, live := randomHash(t), randomHash(t)

	if err := db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		if _, err := dbgen.New(tx).CreateHousehold(ctx, dbgen.CreateHouseholdParams{
			ID: householdID, Name: "Prune", Timezone: "UTC",
			Locale: "en-US", UnitSystem: "metric",
		}); err != nil {
			return err
		}
		_, err := tx.Exec(ctx,
			`INSERT INTO oauth_states
			     (state_hash, household_id, user_id, provider, code_verifier, redirect_uri, surfaces, expires_at)
			 VALUES
			     ($1, $3, $4, 'google', 'v', 'https://upkeepd.test/cb', 'events', now() - interval '1 minute'),
			     ($2, $3, $4, 'google', 'v', 'https://upkeepd.test/cb', 'events', now() + interval '10 minutes')`,
			expired, live, householdID, user)
		return err
	}); err != nil {
		t.Fatalf("seed oauth states: %v", err)
	}

	runPrune(t, db)

	remaining := map[string]bool{}
	if err := db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT state_hash FROM oauth_states WHERE household_id = $1`, householdID)
		if err != nil {
			return err
		}
		hashes, err := pgx.CollectRows(rows, pgx.RowTo[[]byte])
		for _, h := range hashes {
			remaining[string(h)] = true
		}
		return err
	}); err != nil {
		t.Fatalf("read oauth states: %v", err)
	}
	if remaining[string(expired)] {
		t.Error("the expired state is still there")
	}
	if !remaining[string(live)] {
		t.Error("the live state was pruned")
	}
}

// Both tables admit a delete only inside a household scope.
func TestPruneRemovesExpiredTombstonesAndCompletionTokens(t *testing.T) {
	db := store.OpenTestPool(t)
	ctx := context.Background()
	householdID, occurrenceID := seedOccurrence(t, db, time.Now().Add(time.Hour))
	oldTombstone, liveTombstone := uuid.New(), uuid.New()
	oldToken, liveToken := randomHash(t), randomHash(t)

	if err := db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`INSERT INTO occurrence_tombstones (occurrence_id, household_id, task_title, reason, expires_at) VALUES
			     ($1, $3, 'Old', 'test', now() - interval '1 minute'),
			     ($2, $3, 'Live', 'test', now() + interval '1 day')`,
			oldTombstone, liveTombstone, householdID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx,
			`INSERT INTO completion_tokens (token_hash, household_id, occurrence_id, schedule_revision_id, expires_at)
			 SELECT h.hash, o.household_id, o.id, o.schedule_revision_id, h.expires
			 FROM task_occurrences o,
			      (VALUES ($1::bytea, now() - interval '31 days'), ($2::bytea, now() + interval '1 day')) AS h (hash, expires)
			 WHERE o.id = $3`,
			oldToken, liveToken, occurrenceID)
		return err
	}); err != nil {
		t.Fatalf("seed tombstones and tokens: %v", err)
	}

	runPrune(t, db)

	var tombstones []uuid.UUID
	var tokens [][]byte
	if err := db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT occurrence_id FROM occurrence_tombstones WHERE household_id = $1`, householdID)
		if err != nil {
			return err
		}
		if tombstones, err = pgx.CollectRows(rows, pgx.RowTo[uuid.UUID]); err != nil {
			return err
		}
		rows, err = tx.Query(ctx, `SELECT token_hash FROM completion_tokens WHERE household_id = $1`, householdID)
		if err != nil {
			return err
		}
		tokens, err = pgx.CollectRows(rows, pgx.RowTo[[]byte])
		return err
	}); err != nil {
		t.Fatalf("read tombstones and tokens: %v", err)
	}
	if len(tombstones) != 1 || tombstones[0] != liveTombstone {
		t.Errorf("tombstones left = %v, want only the live one, %s", tombstones, liveTombstone)
	}
	if len(tokens) != 1 || string(tokens[0]) != string(liveToken) {
		t.Errorf("%d completion tokens left, want only the live one", len(tokens))
	}
}

func TestPruneRemovesOldRowsOfInstanceTables(t *testing.T) {
	db := store.OpenTestPool(t)
	ctx := context.Background()
	user := pruneUser(t, db)
	_, occurrenceID := seedOccurrence(t, db, time.Now().Add(time.Hour))
	oldSession, liveSession := randomHash(t), randomHash(t)
	email := uuid.NewString() + "@example.com"
	var oldJob, liveJob int64

	if err := db.Unscoped(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`INSERT INTO sessions (token_hash, user_id, expires_at) VALUES
			     ($1, $3, now() - interval '31 days'),
			     ($2, $3, now() + interval '1 day')`,
			oldSession, liveSession, user); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO login_attempts (email_norm, succeeded, attempted_at) VALUES
			     ($1, false, now() - interval '8 days'),
			     ($1, false, now())`, email); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO reminder_log (occurrence_id, user_id, kind, sent_at) VALUES
			     ($1, $2, 'old', now() - interval '91 days'),
			     ($1, $2, 'live', now())`, occurrenceID, user); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx,
			`INSERT INTO jobs (kind, state, updated_at)
			 VALUES ('test.prune', 'succeeded', now() - interval '8 days') RETURNING id`).Scan(&oldJob); err != nil {
			return err
		}
		return tx.QueryRow(ctx,
			`INSERT INTO jobs (kind, state) VALUES ('test.prune', 'succeeded') RETURNING id`).Scan(&liveJob)
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	runPrune(t, db)

	if err := db.Unscoped(ctx, func(tx pgx.Tx) error {
		for what, query := range map[string]string{
			"sessions":       `SELECT count(*) FROM sessions WHERE token_hash = ANY ($1)`,
			"login attempts": `SELECT count(*) FROM login_attempts WHERE email_norm = $2`,
			"reminder log":   `SELECT count(*) FROM reminder_log WHERE user_id = $3`,
			"finished jobs":  `SELECT count(*) FROM jobs WHERE id = ANY ($4)`,
		} {
			var n int
			// Every statement names all four, so each is given a use.
			query += ` AND ($1::bytea[], $2::text, $3::uuid, $4::bigint[]) IS NOT NULL`
			if err := tx.QueryRow(ctx, query,
				[][]byte{oldSession, liveSession}, email, user, []int64{oldJob, liveJob}).Scan(&n); err != nil {
				return err
			}
			if n != 1 {
				t.Errorf("%s: %d rows left, want only the live one", what, n)
			}
		}
		var live bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM sessions WHERE token_hash = $1)
			    AND EXISTS (SELECT 1 FROM jobs WHERE id = $2)
			    AND EXISTS (SELECT 1 FROM reminder_log WHERE user_id = $3 AND kind = 'live')`,
			liveSession, liveJob, user).Scan(&live); err != nil {
			return err
		}
		if !live {
			t.Error("a live session, job, or reminder log row was pruned")
		}
		return nil
	}); err != nil {
		t.Fatalf("read: %v", err)
	}
}
