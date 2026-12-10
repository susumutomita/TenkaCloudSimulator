package catalog

import (
	"database/sql"
	"encoding/json"
)

func jsonMarshal(v any) ([]byte, error) { return json.Marshal(v) }

// mqUserTarget resolves the broker and requires an ActiveMQ broker, since the
// user operations do not apply to RabbitMQ.
func (q *request) mqUserTarget() (row, mqBroker, error) {
	r, b, err := q.mqTarget()
	if err != nil {
		return r, b, err
	}
	if b.EngineType != "ACTIVEMQ" {
		return r, b, invalid("User operations apply to Amazon MQ for ActiveMQ brokers only.")
	}
	return r, b, nil
}

type mqUserRow struct {
	console bool
	groups  []string
}

func (q *request) mqUser(db querier, broker, name string) (mqUserRow, bool, error) {
	var console int
	var groups string
	err := db.QueryRow("SELECT console, groups FROM aws_mq_users WHERE broker=? AND username=?", broker, name).Scan(&console, &groups)
	if err == sql.ErrNoRows {
		return mqUserRow{}, false, nil
	}
	if err != nil {
		return mqUserRow{}, false, err
	}
	u := mqUserRow{console: console == 1}
	if err := json.Unmarshal([]byte(groups), &u.groups); err != nil {
		return u, false, errInvalidMQ("user")
	}
	return u, true, nil
}

func mqCreateUser(q *request) (map[string]any, error) {
	r, b, err := q.mqUserTarget()
	if err != nil {
		return nil, err
	}
	name, _ := q.input["Username"].(string)
	u, err := mqCheckUser(b.EngineType, q.input, name)
	if err != nil {
		return nil, err
	}
	if err := q.mqWritable(b); err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		if _, found, err := q.mqUser(tx, r.ARN, name); err != nil || found {
			if err != nil {
				return err
			}
			return mqConflict("User %s already exists.", name)
		}
		var n int
		if err := tx.QueryRow("SELECT count(*) FROM aws_mq_users WHERE broker=?", r.ARN).Scan(&n); err != nil {
			return err
		}
		if n >= mqMaxUsers {
			return &fault{kind: "limit", message: "The simulator supports at most 100 users per broker."}
		}
		// Bump the broker generation so a concurrent delete cannot orphan the user.
		if err := updateRow(tx, r); err != nil {
			return err
		}
		return mqInsertUser(tx, r.ARN, u)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func mqDescribeUser(q *request) (map[string]any, error) {
	r, _, err := q.mqUserTarget()
	if err != nil {
		return nil, err
	}
	name, _ := q.input["Username"].(string)
	u, found, err := q.mqUser(q.e.store.db, r.ARN, name)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, mqNotFound("User " + name)
	}
	return q.mqOutput(map[string]any{"BrokerId": r.ID, "Username": name, "ConsoleAccess": u.console, "Groups": u.groups})
}

func mqListUsers(q *request) (map[string]any, error) {
	r, _, err := q.mqUserTarget()
	if err != nil {
		return nil, err
	}
	limit, after, err := q.mqPage(r.ID)
	if err != nil {
		return nil, err
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT id, username FROM aws_mq_users WHERE broker=? AND id>? ORDER BY id LIMIT ?", r.ARN, after, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items, more, last := []any{}, false, int64(0)
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		if len(items) == limit {
			more = true
			break
		}
		items, last = append(items, map[string]any{"Username": name}), id
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{"BrokerId": r.ID, "Users": items, "MaxResults": limit}
	q.mqNext(r.ID, more, last, out)
	return q.mqOutput(out)
}

func mqUpdateUser(q *request) (map[string]any, error) {
	r, b, err := q.mqUserTarget()
	if err != nil {
		return nil, err
	}
	name, _ := q.input["Username"].(string)
	in, err := mqCheckUser(b.EngineType, q.input, name)
	if err != nil {
		return nil, err
	}
	if err := q.mqWritable(b); err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		cur, found, err := q.mqUser(tx, r.ARN, name)
		if err != nil {
			return err
		}
		if !found {
			return mqNotFound("User " + name)
		}
		if _, ok := q.input["ConsoleAccess"]; !ok {
			in.Console = cur.console
		}
		if _, ok := q.input["Groups"]; !ok {
			in.Groups = cur.groups
		}
		groups, _ := jsonMarshal(in.Groups)
		console := 0
		if in.Console {
			console = 1
		}
		if err := updateRow(tx, r); err != nil {
			return err
		}
		return exactlyOne(tx.Exec("UPDATE aws_mq_users SET console=?, groups=? WHERE broker=? AND username=?", console, string(groups), r.ARN, name))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func mqDeleteUser(q *request) (map[string]any, error) {
	r, b, err := q.mqUserTarget()
	if err != nil {
		return nil, err
	}
	if err := q.mqWritable(b); err != nil {
		return nil, err
	}
	name, _ := q.input["Username"].(string)
	err = q.commit(func(tx *sql.Tx) error {
		if _, found, err := q.mqUser(tx, r.ARN, name); err != nil || !found {
			if err != nil {
				return err
			}
			return mqNotFound("User " + name)
		}
		if err := updateRow(tx, r); err != nil {
			return err
		}
		return exactlyOne(tx.Exec("DELETE FROM aws_mq_users WHERE broker=? AND username=?", r.ARN, name))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}
