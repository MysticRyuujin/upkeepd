package service

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// attempt runs one fallible step inside a savepoint.
//
// Postgres aborts the whole transaction at the first statement error, so
// ignoring the error from a statement does not make it harmless: every later
// statement fails with "current transaction is aborted", and so does the
// commit. Anything genuinely best-effort has to run in here, or its failure
// takes down the work it was meant not to disturb.
func attempt(ctx context.Context, tx pgx.Tx, fn func(q *dbgen.Queries) error) error {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return err
	}
	if err := fn(dbgen.New(sp)); err != nil {
		// Rolling back to the savepoint is what leaves the outer transaction
		// usable; the error reported is the one from fn.
		_ = sp.Rollback(ctx)
		return err
	}
	return sp.Commit(ctx)
}
