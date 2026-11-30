package catalog

import (
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"math"
	"slices"
	"strings"
)

const cloud9MembershipSchema = `CREATE TABLE IF NOT EXISTS aws_cloud9_memberships(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	environment_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
	user_arn TEXT NOT NULL, user_id TEXT NOT NULL, permission TEXT NOT NULL CHECK(permission IN ('owner','read-write','read-only')),
	UNIQUE(environment_arn,user_arn));
	CREATE UNIQUE INDEX IF NOT EXISTS aws_cloud9_single_owner ON aws_cloud9_memberships(environment_arn) WHERE permission='owner';
	CREATE TABLE IF NOT EXISTS aws_cloud9_cursor_key(id INTEGER PRIMARY KEY CHECK(id=1), key BLOB NOT NULL CHECK(length(key)=32));
	INSERT OR IGNORE INTO aws_cloud9_cursor_key VALUES(1,randomblob(32));`

const cloud9SharedMemberLimit = 100

func cloud9Missing(what string) error {
	return &fault{kind: "notfound", message: what + " does not exist."}
}

func (q *request) cloud9MemberID(tx *sql.Tx, arn string) (string, error) {
	if !strings.HasPrefix(arn, "arn:aws:sts::"+q.e.cfg.Account+":assumed-role/") {
		return "", invalid("Cloud9 invitations require an issued local STS assumed-role session ARN.")
	}
	if q.e.cfg.Cloud9SessionUserID != nil {
		id, err := q.e.cfg.Cloud9SessionUserID(q.ctx, tx, arn)
		if err != nil || id != "" {
			return id, err
		}
	}
	return "", cloud9Missing("An active session for that native IAM role generation")
}

func (q *request) recordCloud9Owner(tx *sql.Tx, env row) error {
	arn, _ := env.Document["ownerArn"].(string)
	if !strings.HasPrefix(arn, "arn:aws:sts::"+q.e.cfg.Account+":assumed-role/") {
		// Existing environment metadata accepts caller-supplied owner ARNs.
		return nil
	}
	id, err := q.cloud9MemberID(tx, arn)
	if err != nil {
		return err
	}
	return q.insertCloud9Member(tx, env.ARN, arn, id, "owner")
}

func (q *request) insertCloud9Member(tx *sql.Tx, env, arn, id, permission string) error {
	return exactlyOne(tx.ExecContext(q.ctx, `INSERT INTO aws_cloud9_memberships(environment_arn,user_arn,user_id,permission)
		VALUES(?,?,?,?)`, env, arn, id, permission))
}

func (q *request) cloud9EnvironmentARN() (string, error) {
	id, _ := q.input["environmentId"].(string)
	if id == "" {
		return "", invalid("Specify environmentId for this local membership operation.")
	}
	arn := q.formatARN(q.resource(), id, "", nil)
	return arn, q.authorize(arn)
}

func (q *request) cloud9Owner(tx *sql.Tx, arn string) (string, error) {
	env, err := findARN(tx, "cloud9", arn)
	if errors.Is(err, sql.ErrNoRows) {
		return "", cloud9Missing("The environment")
	}
	if err != nil {
		return "", err
	}
	owner, _ := env.Document["ownerArn"].(string)
	return owner, nil
}

func cloud9WriteMembership(q *request) (map[string]any, error) {
	env, err := q.cloud9EnvironmentARN()
	if err != nil {
		return nil, err
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	owner, err := q.cloud9Owner(tx, env)
	if err != nil {
		return nil, err
	}
	user := q.input["userArn"].(string)
	if user == owner {
		return nil, &fault{kind: "conflict", message: "The environment owner's membership is immutable."}
	}
	permission, _ := q.input["permissions"].(string)
	var id string
	err = tx.QueryRowContext(q.ctx, "SELECT user_id FROM aws_cloud9_memberships WHERE environment_arn=? AND user_arn=?", env, user).Scan(&id)
	exists := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if q.op.Kind == Create {
		if exists {
			return nil, &fault{kind: "conflict", message: "The user ARN already has a membership."}
		}
		id, err = q.cloud9MemberID(tx, user)
		if err != nil {
			return nil, err
		}
		var count int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_cloud9_memberships WHERE environment_arn=? AND permission!='owner'", env).Scan(&count); err != nil {
			return nil, err
		}
		if count >= cloud9SharedMemberLimit {
			return nil, &fault{kind: "limit", message: "The local environment has 100 shared members."}
		}
		err = q.insertCloud9Member(tx, env, user, id, permission)
	} else if !exists {
		return nil, cloud9Missing("The environment membership")
	} else if q.op.Kind == Update {
		err = exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_cloud9_memberships SET permission=? WHERE environment_arn=? AND user_arn=?", permission, env, user))
	} else {
		err = exactlyOne(tx.ExecContext(q.ctx, "DELETE FROM aws_cloud9_memberships WHERE environment_arn=? AND user_arn=?", env, user))
	}
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if q.op.Kind == Delete {
		return map[string]any{}, nil
	}
	return map[string]any{"membership": q.cloud9Member(user, id, permission)}, nil
}

func (q *request) cloud9Member(arn, id, permission string) map[string]any {
	return map[string]any{"environmentId": q.input["environmentId"], "userArn": arn, "userId": id, "permissions": permission}
}

func (q *request) cloud9Cursor(key []byte, seq int64) string {
	var position [8]byte
	binary.BigEndian.PutUint64(position[:], uint64(seq))
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(q.region + "\x00" + q.principal + "\x00" + fingerprint(q.input, "maxResults", "nextToken")))
	mac.Write(position[:])
	return base64.RawURLEncoding.EncodeToString(mac.Sum(position[:]))
}

func cloud9DescribeMemberships(q *request) (map[string]any, error) {
	env, err := q.cloud9EnvironmentARN()
	if err != nil {
		return nil, err
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	owner, err := q.cloud9Owner(tx, env)
	if err != nil {
		return nil, err
	}
	user, _ := q.input["userArn"].(string)
	permissions, _ := q.input["permissions"].([]any)
	if (user == "" || user == owner) && (len(permissions) == 0 || slices.Contains(permissions, any("owner"))) {
		var hasOwner bool
		if err := tx.QueryRowContext(q.ctx, "SELECT EXISTS(SELECT 1 FROM aws_cloud9_memberships WHERE environment_arn=? AND user_arn=? AND permission='owner')", env, owner).Scan(&hasOwner); err != nil {
			return nil, err
		}
		if !hasOwner {
			return nil, invalid("The stored owner ARN has no verified user ID. Filter by a shared member ARN or read-only/read-write permissions.")
		}
	}
	var key []byte
	if err := tx.QueryRowContext(q.ctx, "SELECT key FROM aws_cloud9_cursor_key WHERE id=1").Scan(&key); err != nil {
		return nil, err
	}
	var after int64
	if token, supplied := q.input["nextToken"].(string); supplied {
		raw, err := base64.RawURLEncoding.DecodeString(token)
		if err != nil || len(raw) != 8+sha256.Size || binary.BigEndian.Uint64(raw[:8]) > math.MaxInt64 {
			return nil, invalid("Invalid membership continuation token.")
		}
		after = int64(binary.BigEndian.Uint64(raw[:8]))
		if !hmac.Equal([]byte(token), []byte(q.cloud9Cursor(key, after))) {
			return nil, invalid("Invalid membership continuation token.")
		}
	}
	limit := 25
	if size, ok := Number(q.input["maxResults"]); ok {
		limit = int(size)
	}
	members := []map[string]any{}
	out := map[string]any{"memberships": members}
	if limit == 0 {
		return out, nil
	}
	rows, err := tx.QueryContext(q.ctx, `SELECT seq,user_arn,user_id,permission FROM aws_cloud9_memberships WHERE environment_arn=? AND seq>? ORDER BY seq`, env, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var seq int64
		var arn, id, permission string
		if err := rows.Scan(&seq, &arn, &id, &permission); err != nil {
			return nil, err
		}
		if user != "" && user != arn || len(permissions) != 0 && !slices.Contains(permissions, any(permission)) {
			continue
		}
		if len(members) == limit {
			out["nextToken"] = q.cloud9Cursor(key, after)
			break
		}
		members = append(members, q.cloud9Member(arn, id, permission))
		after = seq
	}
	out["memberships"] = members
	return out, rows.Err()
}
