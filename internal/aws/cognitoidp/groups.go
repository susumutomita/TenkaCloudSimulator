package cognitoidp

import (
	"context"
	"database/sql"
	"errors"

	"regexp"
	"time"
	"unicode/utf8"
)

// GroupLimit is the documented nonadjustable number of groups per user pool.
const GroupLimit = 10_000

const groupSchema = `CREATE TABLE IF NOT EXISTS aws_cognito_groups (
	account TEXT NOT NULL, region TEXT NOT NULL, pool_id TEXT NOT NULL, name TEXT NOT NULL,
	description TEXT, precedence INTEGER, created_ms INTEGER NOT NULL, modified_ms INTEGER NOT NULL,
	PRIMARY KEY(account, region, pool_id, name),
	FOREIGN KEY(account, region, pool_id) REFERENCES aws_cognito_user_pools(account, region, pool_id) ON DELETE CASCADE
)`

const groupColumns = "pool_id,name,description,precedence,created_ms,modified_ms"
const groupParent = "account=? AND region=? AND pool_id=?"

var (
	groupNameRE       = regexp.MustCompile(`^[\p{L}\p{M}\p{S}\p{N}\p{P}]{1,128}$`)
	errDuplicateGroup = errors.New("a group with this name already exists")
)

type groupRecord struct {
	pool, name        string
	description       sql.NullString
	precedence        sql.NullInt32
	created, modified int64
}

func (r groupRecord) detail() map[string]any {
	group := map[string]any{"UserPoolId": r.pool, "GroupName": r.name, "CreationDate": float64(r.created) / 1000, "LastModifiedDate": float64(r.modified) / 1000}
	if r.description.Valid {
		group["Description"] = r.description.String
	}
	if r.precedence.Valid {
		group["Precedence"] = r.precedence.Int32
	}
	return group
}

func readGroupRow(row interface{ Scan(...any) error }) (groupRecord, error) {
	var g groupRecord
	err := row.Scan(&g.pool, &g.name, &g.description, &g.precedence, &g.created, &g.modified)
	if err != nil {
		return g, err
	}
	if !groupNameRE.MatchString(g.name) || !utf8.ValidString(g.description.String) ||
		utf8.RuneCountInString(g.description.String) > 2048 || g.precedence.Int32 < 0 ||
		g.created < 0 || g.modified < g.created {
		return g, errors.New("invalid saved group")
	}
	return g, nil
}

func fetchGroup(ctx context.Context, tx *sql.Tx, scope Scope, pool, name string) (groupRecord, error) {
	return readGroupRow(tx.QueryRowContext(ctx, "SELECT "+groupColumns+" FROM aws_cognito_groups WHERE "+groupParent+" AND name=?", scope.Account, scope.Region, pool, name))
}

// operateGroup checks the canonical parent and returns its response only after
// the transaction commits. A later pool deletion cascades to this table.
func (s *Store) operateGroup(ctx context.Context, scope Scope, actor Actor, op string, in groupRequest) (any, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var present bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM aws_cognito_user_pools WHERE "+groupParent+")", scope.Account, scope.Region, in.pool).Scan(&present); err != nil {
		return nil, err
	}
	if !present {
		return nil, errMissing
	}
	if op == "ListGroups" {
		out, err := s.groupPage(ctx, tx, scope, actor, in)
		if err != nil {
			return nil, err
		}
		if err = tx.Commit(); err != nil {
			return nil, err
		}
		return out, nil
	}
	g, err := fetchGroup(ctx, tx, scope, in.pool, in.name)
	missing := errors.Is(err, sql.ErrNoRows)
	if err != nil && !missing {
		return nil, err
	}
	if op == "CreateGroup" && !missing {
		return nil, errDuplicateGroup
	}
	if op != "CreateGroup" && missing {
		return nil, errMissing
	}

	var result sql.Result
	expectedChanges := int64(1)
	var before int64
	if op != "GetGroup" {
		if err := tx.QueryRowContext(ctx, "SELECT total_changes()").Scan(&before); err != nil {
			return nil, err
		}
	}
	switch op {
	case "CreateGroup":
		now := time.Now().UnixMilli()
		g = groupRecord{in.pool, in.name, in.description, in.precedence, now, now}
		result, err = tx.ExecContext(ctx, `INSERT INTO aws_cognito_groups(account,region,pool_id,name,description,precedence,created_ms,modified_ms)
			SELECT ?,?,?,?,?,?,?,? WHERE (SELECT count(*) FROM aws_cognito_groups WHERE `+groupParent+`)< ?`,
			scope.Account, scope.Region, g.pool, g.name, g.description, g.precedence, g.created, g.modified, scope.Account, scope.Region, g.pool, GroupLimit)
	case "UpdateGroup":
		if in.description.Valid {
			g.description = in.description
		}
		if in.precedence.Valid {
			g.precedence = in.precedence
		}
		g.modified = max(g.modified, time.Now().UnixMilli())
		result, err = tx.ExecContext(ctx, "UPDATE aws_cognito_groups SET description=?,precedence=?,modified_ms=? WHERE "+groupParent+" AND name=?",
			g.description, g.precedence, g.modified, scope.Account, scope.Region, g.pool, g.name)
	case "DeleteGroup":
		expectedChanges, err = groupDeleteChanges(ctx, tx, scope, in.pool, in.name)
		if err != nil {
			return nil, err
		}
		result, err = tx.ExecContext(ctx, "DELETE FROM aws_cognito_groups WHERE "+groupParent+" AND name=?", scope.Account, scope.Region, g.pool, g.name)
	case "GetGroup":
	default:
		return nil, errInvalid
	}
	if err != nil {
		return nil, err
	}
	if result != nil {
		changed, err := result.RowsAffected()
		if err != nil {
			return nil, err
		}
		if changed == 0 && op == "CreateGroup" {
			var full bool
			err := tx.QueryRowContext(ctx, "SELECT count(*)>=? FROM aws_cognito_groups WHERE "+groupParent, GroupLimit, scope.Account, scope.Region, g.pool).Scan(&full)
			if err != nil {
				return nil, err
			}
			if full {
				return nil, errQuota
			}
		}
		var after int64
		if err := tx.QueryRowContext(ctx, "SELECT total_changes()").Scan(&after); err != nil {
			return nil, err
		}
		if changed != 1 || after-before != expectedChanges {
			return nil, errors.New("unexpected group mutation count")
		}
		got, err := fetchGroup(ctx, tx, scope, in.pool, in.name)
		if op == "DeleteGroup" {
			if !errors.Is(err, sql.ErrNoRows) {
				return nil, errors.New("deleted group could not be confirmed absent")
			}
		} else if err != nil || got != g {
			return nil, errors.New("saved group differs from requested state")
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if op == "DeleteGroup" {
		return nil, nil
	}
	return map[string]any{"Group": g.detail()}, nil
}
