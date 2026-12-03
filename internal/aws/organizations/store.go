// Package organizations owns the local organization tree, member account
// identities, attachments and their history in the team's provider database.
package organizations

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net/mail"
	"regexp"
	"strings"
	"time"
)

const managedPolicy = "p-FullAWSAccess"
const policyType = "SERVICE_CONTROL_POLICY"
const homeRegion = "us-east-1"
const schema = `
CREATE TABLE IF NOT EXISTS aws_org_accounts (
 id TEXT PRIMARY KEY, generation TEXT NOT NULL UNIQUE, email TEXT UNIQUE COLLATE NOCASE, name TEXT, created INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS aws_org_directory (
 singleton INTEGER PRIMARY KEY CHECK(singleton=1), id TEXT UNIQUE NOT NULL, root TEXT NOT NULL UNIQUE, management TEXT NOT NULL REFERENCES aws_org_accounts(id));
CREATE TABLE IF NOT EXISTS aws_org_units (
 id TEXT PRIMARY KEY, org TEXT NOT NULL REFERENCES aws_org_directory(id) ON DELETE CASCADE, parent TEXT NOT NULL, name TEXT NOT NULL,
 UNIQUE(org,parent,name));
CREATE TABLE IF NOT EXISTS aws_org_members (
 account TEXT PRIMARY KEY REFERENCES aws_org_accounts(id), org TEXT NOT NULL REFERENCES aws_org_directory(id) ON DELETE CASCADE,
 parent TEXT NOT NULL, joined INTEGER NOT NULL, changed INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS aws_org_events (
 seq INTEGER PRIMARY KEY AUTOINCREMENT, org TEXT NOT NULL, root TEXT NOT NULL, management TEXT NOT NULL,
 account TEXT NOT NULL REFERENCES aws_org_accounts(id), parent TEXT NOT NULL, event TEXT NOT NULL, at INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS aws_org_event_account ON aws_org_events(account,seq);
CREATE INDEX IF NOT EXISTS aws_org_event_time ON aws_org_events(at);
CREATE TABLE IF NOT EXISTS aws_org_policies (
 id TEXT PRIMARY KEY, org TEXT NOT NULL REFERENCES aws_org_directory(id) ON DELETE CASCADE, name TEXT NOT NULL, description TEXT NOT NULL, content TEXT NOT NULL,
 managed INTEGER NOT NULL, UNIQUE(org,name));
CREATE TABLE IF NOT EXISTS aws_org_attached (
 policy TEXT NOT NULL REFERENCES aws_org_policies(id) ON DELETE CASCADE, target TEXT NOT NULL, PRIMARY KEY(policy,target));
CREATE TABLE IF NOT EXISTS aws_org_requests (
 id TEXT PRIMARY KEY, org TEXT NOT NULL REFERENCES aws_org_directory(id) ON DELETE CASCADE, name TEXT NOT NULL, email TEXT NOT NULL COLLATE NOCASE,
 requested INTEGER NOT NULL, completed INTEGER, account TEXT REFERENCES aws_org_accounts(id), failure TEXT);
CREATE TABLE IF NOT EXISTS aws_org_principals(principal TEXT PRIMARY KEY, email TEXT NOT NULL UNIQUE COLLATE NOCASE);
CREATE TABLE IF NOT EXISTS aws_org_key(id INTEGER PRIMARY KEY CHECK(id=1), secret BLOB NOT NULL CHECK(length(secret)=32));
INSERT OR IGNORE INTO aws_org_key VALUES(1,randomblob(32));`

type Snapshot func(context.Context, string) (func(string, string) string, error)
type Store struct {
	db         *sql.DB
	management string
	auth       Snapshot
	wake       chan struct{}
	now        func() time.Time
}
type fault struct{ code, msg string }

func (e fault) Error() string     { return e.msg }
func fail(code, msg string) error { return fault{code, msg} }
func bad(msg string) error        { return fail("InvalidInputException", msg) }
func deny() error {
	return fail("AccessDeniedException", "The caller cannot perform this Organizations operation.")
}
func limit(msg string) error { return fail("ConstraintViolationException", msg) }
func mustOne(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("Organizations expected one affected row")
	}
	return nil
}

var accountPattern = regexp.MustCompile("^[0-9]{12}$")
var principalPattern = regexp.MustCompile("^[A-Za-z0-9+=,.@_-]{1,64}$")

func validEmail(s string) bool {
	a, e := mail.ParseAddress(s)
	return e == nil && a.Address == s && len(s) <= 64 && strings.Contains(s, "@") && !strings.ContainsAny(s, " <>\t\r\n")
}
func New(db *sql.DB, management string, bindings []string, auth Snapshot) (*Store, error) {
	if db == nil || !accountPattern.MatchString(management) || auth == nil {
		return nil, errors.New("Organizations needs a team database, management account and IAM evaluator")
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(schema); err != nil {
		return nil, err
	}
	for _, raw := range bindings {
		email, principal, ok := strings.Cut(raw, "=")
		if !ok || !validEmail(email) || !principalPattern.MatchString(principal) || principal == "simulator-admin" {
			return nil, errors.New("supply one member email and non-administrator exercise principal")
		}
		var prior string
		err := tx.QueryRow("SELECT email FROM aws_org_principals WHERE principal=?", principal).Scan(&prior)
		if errors.Is(err, sql.ErrNoRows) {
			err = mustOne(tx.Exec("INSERT INTO aws_org_principals(principal,email) VALUES(?,?)", principal, strings.ToLower(email)))
		} else if err == nil && !strings.EqualFold(prior, email) {
			return nil, errors.New("Organizations principal belongs to a different member address")
		}
		if err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &Store{db: db, management: management, auth: auth, wake: make(chan struct{}, 1), now: time.Now}, nil
}
func id(prefix string, size int) (string, error) {
	b := make([]byte, size)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(b), nil
}
func accountID() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(900000000000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%012d", n.Int64()+100000000000), nil
}

// AccountMembership is the last real membership transition for this local
// account. Generation identifies the account across moves and opt-out.
type AccountMembership struct {
	AccountID, Generation, OrganizationID, RootID, ManagementID, ParentID string
	Management, Active                                                    bool
	JoinedAt, ChangedAt                                                   time.Time
}

func ReadAccountMembership(ctx context.Context, tx *sql.Tx, account string) (AccountMembership, error) {
	return readMembership(ctx, tx, account, nil)
}

// ReadAccountMembershipAt returns the last committed transition effective at
// the supplied instant (inclusive). Before the first join it returns sql.ErrNoRows.
func ReadAccountMembershipAt(ctx context.Context, tx *sql.Tx, account string, at time.Time) (AccountMembership, error) {
	return readMembership(ctx, tx, account, at.UnixMilli())
}

func readMembership(ctx context.Context, tx *sql.Tx, account string, effective any) (AccountMembership, error) {
	var m AccountMembership
	var at, joined int64
	var event string
	err := tx.QueryRowContext(ctx, `SELECT a.id,a.generation,e.org,e.root,e.management,e.parent,e.event,e.at,
 (SELECT j.at FROM aws_org_events j WHERE j.account=a.id AND j.org=e.org AND j.event='JOIN' AND j.seq<=e.seq ORDER BY seq DESC LIMIT 1)
 FROM aws_org_accounts a JOIN aws_org_events e ON e.account=a.id WHERE a.id=? AND (? IS NULL OR e.at<=?) ORDER BY e.seq DESC LIMIT 1`, account, effective, effective).Scan(&m.AccountID, &m.Generation, &m.OrganizationID, &m.RootID, &m.ManagementID, &m.ParentID, &event, &at, &joined)
	if err != nil {
		return AccountMembership{}, err
	}
	m.Active = event != "LEAVE"
	m.Management = m.AccountID == m.ManagementID
	m.JoinedAt = time.UnixMilli(joined).UTC()
	m.ChangedAt = time.UnixMilli(at).UTC()
	return m, nil
}

type directory struct{ org, root, management string }

func (d directory) arn(kind, id string) string {
	base := "arn:aws:organizations::" + d.management + ":"
	switch kind {
	case "organization":
		return base + "organization/" + d.org
	case "account":
		return base + "account/" + d.org + "/" + id
	case "ou":
		return base + "ou/" + d.org + "/" + id
	case "root":
		return base + "root/" + d.org + "/" + id
	case "policy":
		if id == managedPolicy {
			return "arn:aws:organizations::aws:policy/service_control_policy/" + id
		}
		return base + "policy/" + d.org + "/service_control_policy/" + id
	}
	return ""
}
func (d directory) kind(target string) string {
	if target == d.root {
		return "root"
	}
	if strings.HasPrefix(target, "ou-") {
		return "ou"
	}
	if accountPattern.MatchString(target) {
		return "account"
	}
	return ""
}

type request struct {
	ctx   context.Context
	tx    *sql.Tx
	store *Store
	directory
	op, principal string
	in            map[string]any
	decide        func(string, string) string
	now           int64
}

func (q *request) str(k string) string { v, _ := q.in[k].(string); return v }
func (q *request) allow(resources ...string) error {
	for _, res := range resources {
		if q.decide("organizations:"+q.op, res) != "allowed" {
			return deny()
		}
	}
	return nil
}
func (q *request) one(query string, args ...any) error {
	return mustOne(q.tx.ExecContext(q.ctx, query, args...))
}
func (q *request) number(query string, args ...any) (int, error) {
	var n int
	err := q.tx.QueryRowContext(q.ctx, query, args...).Scan(&n)
	return n, err
}
func (q *request) logEvent(account, parent, kind string) error {
	return q.one("INSERT INTO aws_org_events(org,root,management,account,parent,event,at) VALUES(?,?,?,?,?,?,?)", q.org, q.root, q.management, account, parent, kind, q.now)
}
func (q *request) max(query string, max int, args ...any) error {
	n, e := q.number(query, args...)
	if e != nil {
		return e
	}
	if n >= max {
		return limit("The local Organizations limit was reached.")
	}
	return nil
}

// Check the original caller before publishing. database/sql can still be
// delivering cancellation to the transaction's derived context.
func (q *request) commit() error {
	if err := q.ctx.Err(); err != nil {
		return err
	}
	return q.tx.Commit()
}

func (q *request) post(action func() error) (map[string]any, error) {
	return map[string]any{}, action()
}
func (q *request) load() error {
	err := q.tx.QueryRowContext(q.ctx, "SELECT id,root,management FROM aws_org_directory WHERE singleton=1").Scan(&q.org, &q.root, &q.management)
	if errors.Is(err, sql.ErrNoRows) {
		return fail("AWSOrganizationsNotInUseException", "This local account does not belong to an organization.")
	}
	return err
}
