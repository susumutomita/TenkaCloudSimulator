package organizations

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

func (q *request) account(a string) (map[string]any, error) {
	var name, email sql.NullString
	var joined int64
	err := q.tx.QueryRowContext(q.ctx, `SELECT a.name,a.email,m.joined FROM aws_org_members m JOIN aws_org_accounts a ON a.id=m.account WHERE a.id=? AND m.org=?`, a, q.org).Scan(&name, &email, &joined)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fail("AccountNotFoundException", "The account is not in this organization.")
	}
	if err != nil {
		return nil, err
	}
	doc := map[string]any{"Id": a, "Arn": q.arn("account", a), "State": "ACTIVE", "JoinedTimestamp": float64(joined) / 1000}
	if name.Valid {
		doc["Name"] = name.String
	}
	if email.Valid {
		doc["Email"] = email.String
	}
	if a != q.management {
		doc["JoinedMethod"] = "CREATED"
	}
	return doc, nil
}
func (q *request) createAccount() (map[string]any, error) {
	if e := q.allow("*"); e != nil {
		return nil, e
	}
	for _, k := range []string{"RoleName", "IamUserAccessToBilling"} {
		if _, sent := q.in[k]; sent {
			return nil, bad("Explicit IAM roles and billing access are unsupported.")
		}
	}
	email, name := q.str("Email"), q.str("AccountName")
	if !validEmail(email) || !label(name, 1, 50) {
		return nil, bad("Supply a 1–50 byte account name and a valid email address.")
	}
	if e := q.max("SELECT count(*) FROM aws_org_requests WHERE org=?", 256, q.org); e != nil {
		return nil, e
	}
	receipt, e := id("car-", 16)
	if e != nil {
		return nil, e
	}
	if e = q.one("INSERT INTO aws_org_requests(id,org,name,email,requested) VALUES(?,?,?,?,?)", receipt, q.org, name, strings.ToLower(email), q.now); e != nil {
		return nil, e
	}
	doc, e := q.creation(receipt)
	return map[string]any{"CreateAccountStatus": doc}, e
}
func (q *request) creation(receipt string) (map[string]any, error) {
	var name string
	var requested int64
	var completed sql.NullInt64
	var account, reason sql.NullString
	e := q.tx.QueryRowContext(q.ctx, "SELECT name,requested,completed,account,failure FROM aws_org_requests WHERE org=? AND id=?", q.org, receipt).Scan(&name, &requested, &completed, &account, &reason)
	if errors.Is(e, sql.ErrNoRows) {
		return nil, fail("CreateAccountStatusNotFoundException", "Unknown account creation request.")
	}
	if e != nil {
		return nil, e
	}
	out := map[string]any{"Id": receipt, "AccountName": name, "State": "IN_PROGRESS", "RequestedTimestamp": float64(requested) / 1000}
	if completed.Valid {
		out["CompletedTimestamp"] = float64(completed.Int64) / 1000
		if account.Valid {
			out["State"] = "SUCCEEDED"
			out["AccountId"] = account.String
		} else if reason.Valid {
			out["State"] = "FAILED"
			out["FailureReason"] = reason.String
		} else {
			return nil, errors.New("invalid account creation receipt")
		}
	}
	return out, nil
}
func (q *request) describeCreation() (map[string]any, error) {
	if e := q.allow("*"); e != nil {
		return nil, e
	}
	doc, e := q.creation(q.str("CreateAccountRequestId"))
	return map[string]any{"CreateAccountStatus": doc}, e
}

// Run processes committed intents after API admission and picks them up again
// when the same team restarts. The new identity, membership and terminal status
// share one transaction. A failed storage operation leaves the intent pending.
func (s *Store) Run(ctx context.Context) {
	// Poll only when a storage fault leaves work outstanding. Startup and each
	// successful admission wake the worker, including after process restart.
	retry := time.NewTimer(0)
	defer retry.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-retry.C:
		case <-s.wake:
		}
		rows, err := s.db.QueryContext(ctx, "SELECT id FROM aws_org_requests WHERE completed IS NULL ORDER BY requested,id LIMIT 256")
		if err != nil {
			retry.Reset(250 * time.Millisecond)
			continue
		}
		var jobs []string
		for rows.Next() {
			var id string
			if err = rows.Scan(&id); err != nil {
				break
			}
			jobs = append(jobs, id)
		}
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
		if err != nil {
			retry.Reset(250 * time.Millisecond)
			continue
		}
		for _, job := range jobs {
			if ctx.Err() != nil {
				return
			}
			if err := s.complete(ctx, job); err != nil {
				retry.Reset(250 * time.Millisecond)
			}
		}
	}
}
func (s *Store) complete(ctx context.Context, job string) error {
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	q := request{ctx: ctx, tx: tx, store: s, now: s.now().UnixMilli()}
	if e = q.load(); e != nil {
		return e
	}
	var name, email string
	e = tx.QueryRowContext(ctx, "SELECT name,email FROM aws_org_requests WHERE id=? AND org=? AND completed IS NULL", job, q.org).Scan(&name, &email)
	if errors.Is(e, sql.ErrNoRows) {
		return nil
	}
	if e != nil {
		return e
	}
	duplicate, e := q.number("SELECT count(*) FROM aws_org_accounts WHERE email=?", email)
	if e != nil {
		return e
	}
	active, e := q.number("SELECT count(*) FROM aws_org_members WHERE org=? AND account<>?", q.org, q.management)
	if e != nil {
		return e
	}
	failure := ""
	if duplicate > 0 {
		failure = "EMAIL_ALREADY_EXISTS"
	} else if active >= 32 {
		failure = "ACCOUNT_LIMIT_EXCEEDED"
	}
	if failure != "" {
		if e := q.one("UPDATE aws_org_requests SET completed=?,failure=? WHERE id=? AND completed IS NULL", q.now, failure, job); e != nil {
			return e
		}
		return q.commit()
	}
	account, e := accountID()
	if e != nil {
		return e
	}
	generation, e := id("", 16)
	if e != nil {
		return e
	}
	if e = q.one("INSERT INTO aws_org_accounts VALUES(?,?,?,?,?)", account, generation, email, name, q.now); e != nil {
		return e
	}
	if e = q.join(account); e != nil {
		return e
	}
	if e = q.one("UPDATE aws_org_requests SET completed=?,account=? WHERE id=? AND completed IS NULL", q.now, account, job); e != nil {
		return e
	}
	return q.commit()
}
