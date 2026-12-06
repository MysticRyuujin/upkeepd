package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/config"
	"github.com/MysticRyuujin/upkeepd/internal/store"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

func testSettings(t *testing.T, db *store.Pool) *Settings {
	t.Helper()
	s, err := NewSettings(db, make([]byte, 32), config.SMTP{}, config.OIDC{}, config.AccessEnv{})
	if err != nil {
		t.Fatalf("NewSettings: %v", err)
	}
	t.Cleanup(func() { _ = s.ClearSMTP(context.Background()) })
	return s
}

// A save decides from the stored row whether the secret may stay, then writes.
// A clear that deleted the row between the two would leave the save storing an
// authenticated relay with no password.
func TestClearingASettingWaitsForASaveInFlight(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	s := testSettings(t, db)

	locked := make(chan struct{})
	release := make(chan struct{})
	held := make(chan error, 1)
	go func() {
		held <- db.Unscoped(ctx, func(tx pgx.Tx) error {
			if err := dbgen.New(tx).LockInstanceSetting(ctx, "smtp"); err != nil {
				return err
			}
			close(locked)
			<-release
			return nil
		})
	}()
	<-locked

	cleared := make(chan error, 1)
	go func() { cleared <- s.ClearSMTP(ctx) }()

	select {
	case err := <-cleared:
		t.Fatalf("ClearSMTP did not wait for the setting lock: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	if err := <-held; err != nil {
		t.Fatalf("lock holder: %v", err)
	}
	if err := <-cleared; err != nil {
		t.Fatalf("ClearSMTP: %v", err)
	}
}

func TestKeepingASecretThatIsNotStoredInsertsNothing(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	name := "test-" + uuid.NewString()

	err := db.Unscoped(ctx, func(tx pgx.Tx) error {
		_, err := dbgen.New(tx).UpsertInstanceSetting(ctx, dbgen.UpsertInstanceSettingParams{
			Name: name, Config: []byte(`{}`), KeepSecret: true,
		})
		return err
	})
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("upsert = %v, want pgx.ErrNoRows", err)
	}
	err = db.Unscoped(ctx, func(tx pgx.Tx) error {
		_, err := dbgen.New(tx).GetInstanceSetting(ctx, name)
		return err
	})
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("the setting was stored without its secret: %v", err)
	}
}

func TestRelayWithNoUsernameStoresNoPassword(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	s := testSettings(t, db)
	actor := makeUser(t, db, uuid.NewString()+"@example.com")

	if err := s.SaveSMTP(ctx, actor.ID, SMTPInput{
		Host: "relay.internal", Port: 25, From: "upkeepd@example.com",
		TLS: config.TLSNone, Password: "hunter2",
	}); err != nil {
		t.Fatalf("SaveSMTP: %v", err)
	}
	if got := s.SMTP(ctx); got.Host != "relay.internal" || got.Password != "" {
		t.Errorf("stored relay = %q with password %q, want no password", got.Host, got.Password)
	}
}
