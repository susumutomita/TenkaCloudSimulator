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

func (s *Store) groupCursorFor(purpose, token string, expected groupCursor) (groupCursor, error) {
	if token != "" {
		body, mac, ok := strings.Cut(token, ".")
		raw, err := base64.RawURLEncoding.Strict().DecodeString(body)
		signature, macErr := base64.RawURLEncoding.Strict().DecodeString(mac)
		var got groupCursor
		if !ok || err != nil || macErr != nil || !hmac.Equal(signature, s.cursorMAC(purpose, raw)) ||
			json.Unmarshal(raw, &got) != nil || !groupNameRE.MatchString(got.After) {
			return expected, errInvalid
		}
		expected.After = got.After
		if got != expected {
			return expected, errInvalid
		}
	}
	return expected, nil
}

func (s *Store) encodeGroupCursor(purpose string, c groupCursor) string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b) + "." + base64.RawURLEncoding.EncodeToString(s.cursorMAC(purpose, b))
}

func (s *Store) groupPage(ctx context.Context, tx *sql.Tx, scope Scope, actor Actor, in groupRequest) (map[string]any, error) {
	expected, err := s.groupCursorFor("ListGroups", in.token, groupCursor{Scope: scope, Actor: actor, Limit: in.limit, Pool: in.pool})
	if err != nil {
		return nil, err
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
			out["NextToken"] = s.encodeGroupCursor("ListGroups", expected)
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
