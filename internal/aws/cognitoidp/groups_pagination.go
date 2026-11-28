package cognitoidp

import (
	"context"
	"crypto/hmac"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"strings"
)

type groupCursor struct {
	Scope       Scope
	Actor       Actor
	Limit       int
	Pool, After string
}

func (s *Store) groupPage(ctx context.Context, tx *sql.Tx, scope Scope, actor Actor, in groupRequest) (map[string]any, error) {
	expected := groupCursor{Scope: scope, Actor: actor, Limit: in.limit, Pool: in.pool}
	if in.token != "" {
		body, mac, ok := strings.Cut(in.token, ".")
		raw, err := base64.RawURLEncoding.Strict().DecodeString(body)
		signature, macErr := base64.RawURLEncoding.Strict().DecodeString(mac)
		var got groupCursor
		if !ok || err != nil || macErr != nil || !hmac.Equal(signature, s.cursorMAC("ListGroups", raw)) ||
			json.Unmarshal(raw, &got) != nil || !groupNameRE.MatchString(got.After) {
			return nil, errInvalid
		}
		expected.After = got.After
		if got != expected {
			return nil, errInvalid
		}
	}
	groups := make([]map[string]any, 0, in.limit)
	out := map[string]any{"Groups": groups}
	if in.limit == 0 {
		return out, nil
	}
	rows, err := tx.QueryContext(ctx, "SELECT "+groupColumns+" FROM aws_cognito_groups WHERE "+groupParent+" AND name>? ORDER BY name LIMIT ?", scope.Account, scope.Region, in.pool, expected.After, in.limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		g, err := readGroupRow(rows)
		if err != nil {
			return nil, err
		}
		if len(groups) == in.limit {
			b, err := json.Marshal(expected)
			if err != nil {
				return nil, err
			}
			out["NextToken"] = base64.RawURLEncoding.EncodeToString(b) + "." + base64.RawURLEncoding.EncodeToString(s.cursorMAC("ListGroups", b))
			break
		}
		groups = append(groups, g.detail())
		expected.After = g.name
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out["Groups"] = groups
	return out, nil
}
