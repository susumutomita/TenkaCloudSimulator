package cognitoidp

import (
	"context"
	"database/sql"
)

func (s *Store) listMemberships(ctx context.Context, tx *sql.Tx, scope Scope, actor Actor, op string, in directoryInput, u directoryUser) (map[string]any, error) {
	groups := op == "AdminListGroupsForUser"
	selector := u.sub
	field := "Groups"
	query := `SELECT g.pool_id,g.name,g.description,g.precedence,g.created_ms,g.modified_ms
	FROM aws_cognito_memberships e
	JOIN aws_cognito_membership_groups m USING(account,region,pool_id,generation)
	JOIN aws_cognito_groups g ON g.account=m.account AND g.region=m.region AND g.pool_id=m.pool_id AND g.name=m.name
	WHERE e.account=? AND e.region=? AND e.pool_id=? AND e.sub=? AND g.name>? ORDER BY g.name LIMIT ?`
	if !groups {
		var err error
		selector, err = groupGeneration(ctx, tx, scope, in.pool, in.group)
		if err != nil {
			return nil, err
		}
		field = "Users"
		query = `SELECT u.username,u.sub,u.created_ms,u.enabled,u.status,u.modified_ms FROM aws_cognito_memberships e
		JOIN aws_cognito_native_users u USING(account,region,pool_id,sub)
		WHERE e.account=? AND e.region=? AND e.pool_id=? AND e.generation=? AND u.username>? ORDER BY u.username LIMIT ?`
	}
	// Bind the token to the immutable incarnation, including when the selector
	// was a username. A recreated same-name group or subject cannot resume it.
	purpose := op + "/" + selector
	cursor, err := s.groupCursorFor(purpose, in.token, groupCursor{Scope: scope, Actor: actor, Pool: in.pool, Limit: in.limit})
	if err != nil {
		return nil, err
	}
	page := make([]map[string]any, 0, in.limit)
	out := map[string]any{field: page}
	if in.limit == 0 {
		return out, nil
	}
	rows, err := tx.QueryContext(ctx, query, scope.Account, scope.Region, in.pool, selector, cursor.After, in.limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var value map[string]any
		var name string
		if groups {
			g, err := readGroupRow(rows)
			if err != nil {
				return nil, err
			}
			value = g.detail()
			name = g.name
		} else {
			user, err := readDirectoryUser(rows)
			if err != nil {
				return nil, err
			}
			value = user.wire("Attributes")
			name = user.name
		}
		if len(page) == in.limit {
			out["NextToken"] = s.encodeGroupCursor(purpose, cursor)
			break
		}
		page = append(page, value)
		cursor.After = name
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	out[field] = page
	return out, nil
}
