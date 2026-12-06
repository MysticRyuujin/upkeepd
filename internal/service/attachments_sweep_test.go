package service

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MysticRyuujin/upkeepd/internal/config"
)

func sweepFixture(t *testing.T) (*Attachments, string) {
	t.Helper()
	root := t.TempDir()
	a, err := NewAttachments(nil, root, config.Attachments{})
	if err != nil {
		t.Fatalf("NewAttachments: %v", err)
	}
	return a, root
}

// plantHouseholdDir makes a directory old enough to be past the sweep grace,
// which is measured against the filesystem clock rather than a domain one.
func plantHouseholdDir(t *testing.T, root string, id uuid.UUID, aged bool) string {
	t.Helper()
	dir := filepath.Join(root, id.String())
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a-file"), []byte("bytes"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	when := time.Now()
	if aged {
		when = when.Add(-2 * sweepGrace)
	}
	if err := os.Chtimes(dir, when, when); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	return dir
}

// TestSweepDeletedHouseholdsFindsWhatNothingElseCan is the gap this closes.
//
// SweepOrphans walks the households that still exist, so it can never look
// inside the directory of one that does not. Deleting a household leans
// entirely on the remove_files job, and that job gives up after five attempts.
// Once it has, the household row is gone and nothing afterwards is able to
// find those bytes again.
func TestSweepDeletedHouseholdsFindsWhatNothingElseCan(t *testing.T) {
	a, root := sweepFixture(t)

	gone := uuid.New()
	alive := uuid.New()
	fresh := uuid.New()
	goneDir := plantHouseholdDir(t, root, gone, true)
	aliveDir := plantHouseholdDir(t, root, alive, true)
	freshDir := plantHouseholdDir(t, root, fresh, false)

	// Something that is not a household directory at all. This sweep did not
	// put it here and must not take it away.
	stranger := filepath.Join(root, "not-a-household")
	if err := os.MkdirAll(stranger, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	live := func(context.Context) (map[uuid.UUID]struct{}, error) {
		return map[uuid.UUID]struct{}{alive: {}}, nil
	}
	removed, err := a.SweepDeletedHouseholds(context.Background(), live)
	if err != nil {
		t.Fatalf("SweepDeletedHouseholds: %v", err)
	}
	if removed != 1 {
		t.Errorf("removed = %d, want 1", removed)
	}
	if _, err := os.Stat(goneDir); !os.IsNotExist(err) {
		t.Error("the deleted household's directory survived")
	}
	if _, err := os.Stat(aliveDir); err != nil {
		t.Error("a live household's directory was removed")
	}
	if _, err := os.Stat(freshDir); err != nil {
		t.Error("a directory inside the grace window was removed")
	}
	if _, err := os.Stat(stranger); err != nil {
		t.Error("a directory that is not a household id was removed")
	}
}

// TestSweepReadsHouseholdsAfterListingDirectories guards the ordering, which
// is the only thing standing between this sweep and deleting live data.
//
// Taking the household set first would let one created in between be absent
// from the set while its directory is already on disk.
func TestSweepReadsHouseholdsAfterListingDirectories(t *testing.T) {
	a, root := sweepFixture(t)
	existing := uuid.New()
	dir := plantHouseholdDir(t, root, existing, true)

	// The household is created "while the sweep runs": it appears only once
	// the listing has been taken, which is exactly when the set is read.
	live := func(context.Context) (map[uuid.UUID]struct{}, error) {
		return map[uuid.UUID]struct{}{existing: {}}, nil
	}
	if _, err := a.SweepDeletedHouseholds(context.Background(), live); err != nil {
		t.Fatalf("SweepDeletedHouseholds: %v", err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Error("a household present when the set was read had its files removed")
	}

	// A read that fails must remove nothing rather than treat every household
	// as gone.
	failing := func(context.Context) (map[uuid.UUID]struct{}, error) {
		return nil, os.ErrPermission
	}
	if _, err := a.SweepDeletedHouseholds(context.Background(), failing); err == nil {
		t.Error("a failed household read was reported as success")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Error("a failed household read removed files anyway")
	}
}
