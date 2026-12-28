package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// Copy a recorded local origin if one exists. On legacy databases the scalar
// subquery returns NULL and reads omit the unknown historical creation date.
func initStandaloneAccount(db *sql.DB, id string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS aws_account_profile(
		account_id TEXT PRIMARY KEY, name TEXT NOT NULL,
		created_ms INTEGER, contact TEXT)`); err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO aws_account_profile(account_id,name,created_ms)
		VALUES(?, 'Local simulator account', (SELECT created_ms FROM aws_catalog_origin WHERE id=1))
		ON CONFLICT(account_id) DO NOTHING`, id)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (q *request) accountARN() string {
	return "arn:aws:account::" + q.e.cfg.Account + ":account"
}

// A legacy alternate-contact ARN grants access to its own type only. Evaluate
// both names using one policy snapshot so an explicit deny still wins.
func (q *request) authorizeAlternateContact(legacyARN string) error {
	if q.e.cfg.AuthorizeSnapshot == nil {
		return errors.New("alternate contact authorization requires a policy snapshot")
	}
	decide, err := q.e.cfg.AuthorizeSnapshot(q.ctx, q.principal)
	if err != nil {
		return err
	}
	if decide == nil {
		return errors.New("alternate contact authorization received an empty policy snapshot")
	}
	action := "account:" + q.op.action()
	current, legacy := decide(action, q.accountARN()), decide(action, legacyARN)
	for _, decision := range []string{current, legacy} {
		if decision != "allowed" && decision != "implicitDeny" && decision != core.BoundaryDeny {
			return q.checkDecision(decision)
		}
	}
	if current == "allowed" || legacy == "allowed" {
		return q.checkDecision("allowed")
	}
	return q.checkDecision("implicitDeny")
}

func accountProfile(q *request) (map[string]any, error) {
	if err := q.authorize(q.accountARN()); err != nil {
		return nil, err
	}
	db, id := q.e.store.db, q.e.cfg.Account
	switch q.op.Name {
	case "GetAccountInformation":
		var name string
		var created sql.NullInt64
		err := db.QueryRowContext(q.ctx, "SELECT name,created_ms FROM aws_account_profile WHERE account_id=?", id).Scan(&name, &created)
		if err != nil {
			return nil, err
		}
		out := map[string]any{"AccountId": id, "AccountName": name}
		if created.Valid {
			out["AccountCreatedDate"] = time.UnixMilli(created.Int64).UTC().Format(time.RFC3339Nano)
		}
		return out, nil
	case "GetContactInformation":
		var contact sql.NullString
		err := db.QueryRowContext(q.ctx, "SELECT contact FROM aws_account_profile WHERE account_id=?", id).Scan(&contact)
		if err != nil {
			return nil, err
		}
		if !contact.Valid {
			return nil, Failure("ResourceNotFoundException", "The standalone account has no saved primary contact.")
		}
		var value map[string]any
		if err := json.Unmarshal([]byte(contact.String), &value); err != nil || value == nil {
			return nil, errors.New("invalid stored account contact")
		}
		if _, err := (&decoder{model: q.b.model}).decode("ContactInformation", value, "ContactInformation", 0); err != nil {
			return nil, errors.New("invalid stored account contact")
		}
		return map[string]any{"ContactInformation": value}, nil
	case "PutAccountName":
		return q.updateAccountProfile("UPDATE aws_account_profile SET name=? WHERE account_id=?", q.input["AccountName"])
	case "PutContactInformation":
		// Replace the complete object so removed optional fields stay absent.
		value, err := json.Marshal(q.input["ContactInformation"])
		if err != nil {
			return nil, err
		}
		return q.updateAccountProfile("UPDATE aws_account_profile SET contact=? WHERE account_id=?", string(value))
	default:
		return nil, errors.New("unknown account profile operation")
	}
}

func (q *request) updateAccountProfile(statement string, value any) (map[string]any, error) {
	err := q.commit(func(tx *sql.Tx) error {
		result, err := tx.ExecContext(q.ctx, statement, value, q.e.cfg.Account)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err == nil && n != 1 {
			return errors.New("standalone account profile is missing")
		}
		return err
	})
	return nil, err
}
