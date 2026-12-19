package catalog

import (
	"context"
	"database/sql"
	"errors"
)

// BuildIdentity comes from the admitted build, never from a worker request.
type BuildIdentity struct{ Region, Role, Project string }

// BuildSession lets the provider check the role against the same snapshot
// as the build. Release the snapshot before executing any SDK operation.
type BuildSession func(context.Context, func(*sql.Tx, BuildIdentity) error) error

func (q *request) cbSession(id string) BuildSession {
	return func(ctx context.Context, check func(*sql.Tx, BuildIdentity) error) error {
		tx, err := q.e.store.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		now := q.now().UnixMilli()
		b, err := cbFind(tx, q.region, id, now)
		if err != nil || b.view(now).complete {
			return errors.New("no active build")
		}
		identity := BuildIdentity{Region: q.region, Role: dataText(b.snapshot["serviceRole"]), Project: b.project}
		if err := check(tx, identity); err != nil {
			return err
		}
		return tx.Rollback()
	}
}
