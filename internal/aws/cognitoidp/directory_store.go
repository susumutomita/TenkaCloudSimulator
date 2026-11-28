package cognitoidp

import (
	"bytes"
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"time"
)

const MembershipLimit = 100

var (
	errNoUser            = errors.New("native directory user not found")
	errUserExists        = errors.New("native directory user already exists")
	errPassword          = errors.New("invalid temporary password")
	errMembershipLimit   = errors.New("group membership limit")
	errDirectoryMutation = errors.New("directory state did not match the transaction")
	subPattern           = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
)

var directorySchema = []string{
	`CREATE TABLE IF NOT EXISTS aws_cognito_directory_subjects (
	account TEXT NOT NULL,region TEXT NOT NULL,pool_id TEXT NOT NULL,sub TEXT NOT NULL,
	PRIMARY KEY(account,region,pool_id,sub),
	FOREIGN KEY(account,region,pool_id) REFERENCES aws_cognito_user_pools(account,region,pool_id) ON DELETE CASCADE)`,
	`CREATE TABLE IF NOT EXISTS aws_cognito_native_users (
	account TEXT NOT NULL,region TEXT NOT NULL,pool_id TEXT NOT NULL,username TEXT NOT NULL,sub TEXT NOT NULL,
	created_ms INTEGER NOT NULL,enabled INTEGER NOT NULL,status TEXT NOT NULL,salt BLOB NOT NULL,verifier BLOB NOT NULL,
	PRIMARY KEY(account,region,pool_id,sub),UNIQUE(account,region,pool_id,username),
	FOREIGN KEY(account,region,pool_id) REFERENCES aws_cognito_user_pools(account,region,pool_id) ON DELETE CASCADE)`,
	`CREATE TABLE IF NOT EXISTS aws_cognito_membership_groups (
	account TEXT NOT NULL,region TEXT NOT NULL,pool_id TEXT NOT NULL,name TEXT NOT NULL,generation TEXT NOT NULL,
	PRIMARY KEY(account,region,pool_id,name),UNIQUE(account,region,pool_id,generation),
	FOREIGN KEY(account,region,pool_id,name) REFERENCES aws_cognito_groups(account,region,pool_id,name) ON DELETE CASCADE)`,
	`CREATE TABLE IF NOT EXISTS aws_cognito_memberships (
	account TEXT NOT NULL,region TEXT NOT NULL,pool_id TEXT NOT NULL,generation TEXT NOT NULL,sub TEXT NOT NULL,
	PRIMARY KEY(account,region,pool_id,generation,sub),
	FOREIGN KEY(account,region,pool_id,generation) REFERENCES aws_cognito_membership_groups(account,region,pool_id,generation) ON DELETE CASCADE,
	FOREIGN KEY(account,region,pool_id,sub) REFERENCES aws_cognito_native_users(account,region,pool_id,sub) ON DELETE CASCADE)`,
	`CREATE INDEX IF NOT EXISTS aws_cognito_memberships_by_user ON aws_cognito_memberships(account,region,pool_id,sub,generation)`,
}

// Existing read-only directories need a transaction only for reading. SQLite
// treats INSERT ... SELECT as a write even when it would select zero rows.
func reserveExistingSubjects(tx *sql.Tx) error {
	const missing = `SELECT u.account,u.region,u.pool_id,u.sub FROM aws_cognito_native_users u
	WHERE NOT EXISTS (SELECT 1 FROM aws_cognito_directory_subjects d WHERE d.account=u.account AND d.region=u.region AND d.pool_id=u.pool_id AND d.sub=u.sub)`
	var needsMigration bool
	if err := tx.QueryRow("SELECT EXISTS(" + missing + ")").Scan(&needsMigration); err != nil || !needsMigration {
		return err
	}
	_, err := tx.Exec("INSERT INTO aws_cognito_directory_subjects(account,region,pool_id,sub) " + missing)
	return err
}

func newDirectoryID() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&15 | 64
	b[8] = b[8]&63 | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

type directoryUser struct {
	name, sub string
	created   int64
	modified  int64
	enabled   bool
	status    string
}

const userCols = "username,sub,created_ms,enabled,status,modified_ms"

func (u directoryUser) wire(attr string) map[string]any {
	when := float64(u.created) / 1000
	return map[string]any{"Username": u.name, attr: []map[string]string{{"Name": "sub", "Value": u.sub}}, "Enabled": u.enabled, "UserStatus": u.status, "UserCreateDate": when, "UserLastModifiedDate": float64(u.modified) / 1000}
}
func readDirectoryUser(row interface{ Scan(...any) error }) (directoryUser, error) {
	var u directoryUser
	if err := row.Scan(&u.name, &u.sub, &u.created, &u.enabled, &u.status, &u.modified); err != nil {
		return u, err
	}
	if !groupNameRE.MatchString(u.name) || !subPattern.MatchString(u.sub) || u.created < 0 || !u.enabled || u.modified < u.created || (u.status != "FORCE_CHANGE_PASSWORD" && u.status != "UNCONFIRMED" && u.status != "CONFIRMED") {
		return u, errDirectoryMutation
	}
	return u, nil
}
func findDirectoryUser(ctx context.Context, tx *sql.Tx, s Scope, pool, id string) (directoryUser, error) {
	u, err := readDirectoryUser(tx.QueryRowContext(ctx, "SELECT "+userCols+" FROM aws_cognito_native_users WHERE "+groupParent+" AND (username=? OR sub=?)", s.Account, s.Region, pool, id, id))
	if errors.Is(err, sql.ErrNoRows) {
		return u, errNoUser
	}
	return u, err
}
func directoryChanges(ctx context.Context, tx *sql.Tx) (int64, error) {
	var v int64
	err := tx.QueryRowContext(ctx, "SELECT total_changes()").Scan(&v)
	return v, err
}
func exactDirectoryChanges(ctx context.Context, tx *sql.Tx, before, delta int64) error {
	v, err := directoryChanges(ctx, tx)
	if err != nil {
		return err
	}
	if v-before != delta {
		return errDirectoryMutation
	}
	return nil
}

func createDirectoryUser(ctx context.Context, tx *sql.Tx, s Scope, in directoryInput) (directoryUser, error) {
	return persistDirectoryUser(ctx, tx, s, in, "FORCE_CHANGE_PASSWORD", time.Now().UnixMilli())
}
func persistDirectoryUser(ctx context.Context, tx *sql.Tx, s Scope, in directoryInput, status string, now int64) (directoryUser, error) {
	var empty directoryUser
	if _, err := findDirectoryUser(ctx, tx, s, in.pool, in.username); err == nil {
		return empty, errUserExists
	} else if !errors.Is(err, errNoUser) {
		return empty, err
	}
	// A service-issued subject can never become another user's login name, even
	// after its original row is removed. Ordinary UUID-shaped usernames remain valid.
	var reserved bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM aws_cognito_directory_subjects WHERE "+groupParent+" AND sub=?)", s.Account, s.Region, in.pool, in.username).Scan(&reserved); err != nil {
		return empty, err
	}
	if reserved {
		return empty, errUserExists
	}
	u := directoryUser{name: in.username, sub: newDirectoryID(), created: now, modified: now, enabled: true, status: status}
	if _, err := findDirectoryUser(ctx, tx, s, in.pool, u.sub); err == nil || u.sub == in.username {
		return empty, errDirectoryMutation
	} else if !errors.Is(err, errNoUser) {
		return empty, err
	}
	password := in.password
	if password == "" {
		password = "Aa1!" + rand.Text()
	}
	var salt [16]byte
	rand.Read(salt[:])
	digest, err := pbkdf2.Key(sha256.New, password, salt[:], 600000, 32)
	if err != nil {
		return empty, err
	}
	before, err := directoryChanges(ctx, tx)
	if err != nil {
		return empty, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO aws_cognito_directory_subjects(account,region,pool_id,sub) VALUES(?,?,?,?)", s.Account, s.Region, in.pool, u.sub); err != nil {
		return empty, err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO aws_cognito_native_users(account,region,pool_id,username,sub,created_ms,enabled,status,salt,verifier,modified_ms) VALUES(?,?,?,?,?,?,?,?,?,?,?)", s.Account, s.Region, in.pool, u.name, u.sub, u.created, u.enabled, u.status, salt[:], digest, u.modified)
	if err != nil {
		return empty, err
	}
	if err = exactDirectoryChanges(ctx, tx, before, 2); err != nil {
		return empty, err
	}
	got, err := findDirectoryUser(ctx, tx, s, in.pool, in.username)
	if err != nil {
		return empty, err
	}
	if got != u {
		return empty, errDirectoryMutation
	}
	if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM aws_cognito_directory_subjects WHERE "+groupParent+" AND sub=?)", s.Account, s.Region, in.pool, u.sub).Scan(&reserved); err != nil {
		return empty, err
	}
	if !reserved {
		return empty, errDirectoryMutation
	}
	var savedSalt, savedVerifier []byte
	err = tx.QueryRowContext(ctx, "SELECT salt,verifier FROM aws_cognito_native_users WHERE "+groupParent+" AND sub=?", s.Account, s.Region, in.pool, u.sub).Scan(&savedSalt, &savedVerifier)
	if err != nil {
		return empty, err
	}
	if !bytes.Equal(savedSalt, salt[:]) || !bytes.Equal(savedVerifier, digest) {
		return empty, errDirectoryMutation
	}
	return u, nil
}

func deleteDirectoryUser(ctx context.Context, tx *sql.Tx, s Scope, pool string, u directoryUser) error {
	var edges int64
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM aws_cognito_memberships WHERE "+groupParent+" AND sub=?", s.Account, s.Region, pool, u.sub).Scan(&edges); err != nil {
		return err
	}
	var families int64
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM aws_cognito_password_families WHERE "+groupParent+" AND sub=?", s.Account, s.Region, pool, u.sub).Scan(&families); err != nil {
		return err
	}
	before, err := directoryChanges(ctx, tx)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM aws_cognito_native_users WHERE "+groupParent+" AND sub=?", s.Account, s.Region, pool, u.sub); err != nil {
		return err
	}
	if err = exactDirectoryChanges(ctx, tx, before, 1+edges+families); err != nil {
		return err
	}
	if _, err = findDirectoryUser(ctx, tx, s, pool, u.sub); !errors.Is(err, errNoUser) {
		return errDirectoryMutation
	}
	return nil
}

func groupGeneration(ctx context.Context, tx *sql.Tx, s Scope, pool, name string) (string, error) {
	var id string
	err := tx.QueryRowContext(ctx, "SELECT generation FROM aws_cognito_membership_groups WHERE "+groupParent+" AND name=?", s.Account, s.Region, pool, name).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err == nil && !subPattern.MatchString(id) {
		return "", errDirectoryMutation
	}
	return id, err
}

func changeMembership(ctx context.Context, tx *sql.Tx, s Scope, in directoryInput, u directoryUser, add bool) error {
	g, err := groupGeneration(ctx, tx, s, in.pool, in.group)
	if err != nil {
		return err
	}
	var exists bool
	query := "SELECT EXISTS(SELECT 1 FROM aws_cognito_memberships WHERE " + groupParent + " AND generation=? AND sub=?)"
	if err = tx.QueryRowContext(ctx, query, s.Account, s.Region, in.pool, g, u.sub).Scan(&exists); err != nil {
		return err
	}
	if exists == add {
		return nil
	}
	before, err := directoryChanges(ctx, tx)
	if err != nil {
		return err
	}
	delta := int64(1)
	if add {
		var count int
		if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM aws_cognito_memberships WHERE "+groupParent+" AND sub=?", s.Account, s.Region, in.pool, u.sub).Scan(&count); err != nil {
			return err
		}
		if count >= MembershipLimit {
			return errMembershipLimit
		}
		if g == "" {
			g = newDirectoryID()
			if _, err = tx.ExecContext(ctx, "INSERT INTO aws_cognito_membership_groups(account,region,pool_id,name,generation) VALUES(?,?,?,?,?)", s.Account, s.Region, in.pool, in.group, g); err != nil {
				return err
			}
			delta++
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO aws_cognito_memberships(account,region,pool_id,generation,sub) VALUES(?,?,?,?,?)", s.Account, s.Region, in.pool, g, u.sub)
	} else {
		_, err = tx.ExecContext(ctx, "DELETE FROM aws_cognito_memberships WHERE "+groupParent+" AND generation=? AND sub=?", s.Account, s.Region, in.pool, g, u.sub)
	}
	if err != nil {
		return err
	}
	if err = exactDirectoryChanges(ctx, tx, before, delta); err != nil {
		return err
	}
	gen, err := groupGeneration(ctx, tx, s, in.pool, in.group)
	if err != nil {
		return err
	}
	if gen != g {
		return errDirectoryMutation
	}
	if err = tx.QueryRowContext(ctx, query, s.Account, s.Region, in.pool, g, u.sub).Scan(&exists); err != nil {
		return err
	}
	if exists != add {
		return errDirectoryMutation
	}
	return nil
}

// A group's membership identity is materialized on its first membership write.
// Group deletion cascades to that identity and all its edges within the same DB.
func groupDeleteChanges(ctx context.Context, tx *sql.Tx, s Scope, pool, name string) (int64, error) {
	g, err := groupGeneration(ctx, tx, s, pool, name)
	if err != nil {
		return 0, err
	}
	if g == "" {
		return 1, nil
	}
	var n int64
	err = tx.QueryRowContext(ctx, "SELECT count(*) FROM aws_cognito_memberships WHERE "+groupParent+" AND generation=?", s.Account, s.Region, pool, g).Scan(&n)
	return n + 2, err
}
