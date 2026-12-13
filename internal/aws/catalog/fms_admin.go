package catalog

import (
	"database/sql"
	"errors"
	"slices"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/organizations"
)

// AWS Firewall Manager default administrator account.
//
// The association is one row for the whole team account: the Firewall Manager
// default administrator has full administrative scope in every Region. It
// records the local organization it was made in, so an association that
// outlived its organization is reported as absent on read instead of being
// promoted into the organization that replaced it.

const fmsSchema = `CREATE TABLE IF NOT EXISTS aws_fms_admin(
	id INTEGER PRIMARY KEY CHECK(id=1),
	account TEXT NOT NULL,
	organization TEXT NOT NULL,
	associated_ms INTEGER NOT NULL);`

// fmsOperationFault is InvalidOperationException: the request was valid but
// the operation was not possible in the current state.
func fmsOperationFault(message string) error {
	return &fault{kind: "conflict", code: "InvalidOperationException", message: message}
}

func fmsMissing(message string) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: message}
}

var errFMSNoAdmin = fmsMissing("No Firewall Manager default administrator account is set.")

// fmsOrganization returns the ID of the local organization whose management
// account is the simulator account, or "" when there is none.
func (q *request) fmsOrganization(tx *sql.Tx) (string, error) {
	var ledger bool
	if err := tx.QueryRowContext(q.ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='aws_org_events')").Scan(&ledger); err != nil || !ledger {
		return "", err
	}
	m, err := organizations.ReadAccountMembership(q.ctx, tx, q.e.cfg.Account)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (!m.Active || !m.Management) {
		return "", nil
	}
	return m.OrganizationID, err
}

// fmsMember reports whether the account is an active member of the
// organization in the local Organizations ledger.
func (q *request) fmsMember(tx *sql.Tx, organization, account string) (bool, error) {
	m, err := organizations.ReadAccountMembership(q.ctx, tx, account)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && m.Active && m.OrganizationID == organization, err
}

// fmsStoredAdmin reads the association row: the administrator account and the
// organization it was associated in. found is false when no row is stored.
func (q *request) fmsStoredAdmin(tx *sql.Tx) (account, organization string, found bool, err error) {
	err = tx.QueryRowContext(q.ctx, "SELECT account,organization FROM aws_fms_admin WHERE id=1").Scan(&account, &organization)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	return account, organization, err == nil, err
}

// fmsAdmin returns the default administrator account that is in force: the
// stored association, when the organization it was made in is still the
// local organization. Otherwise it reports errFMSNoAdmin.
func (q *request) fmsAdmin(tx *sql.Tx) (string, error) {
	account, organization, found, err := q.fmsStoredAdmin(tx)
	if err != nil {
		return "", err
	}
	current, err := q.fmsOrganization(tx)
	if err != nil {
		return "", err
	}
	if !found || current == "" || organization != current {
		return "", errFMSNoAdmin
	}
	return account, nil
}

// fmsRequireAdmin refuses a policy or compliance operation unless the
// simulator account is the default administrator in force. The refusal is
// InvalidOperationException where the operation models it; ListComplianceStatus
// models only ResourceNotFoundException.
func (q *request) fmsRequireAdmin(tx *sql.Tx) (string, error) {
	admin, err := q.fmsAdmin(tx)
	if err == errFMSNoAdmin {
		message := "The account is not a Firewall Manager administrator: set the default administrator account with AssociateAdminAccount first."
		if !slices.Contains(q.official.Errors, "InvalidOperationException") {
			return "", fmsMissing(message)
		}
		return "", fmsOperationFault(message)
	}
	return admin, err
}

// fmsDeletePolicies removes every Firewall Manager policy of the account, in
// all Regions, with its tags.
func fmsDeletePolicies(tx *sql.Tx) error {
	_, err := tx.Exec("DELETE FROM aws_catalog_resources WHERE service='fms' AND kind='policy'")
	return err
}

func fmsAssociateAdminAccount(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	wanted, _ := q.input["AdminAccount"].(string)
	return nil, q.commit(func(tx *sql.Tx) error {
		organization, err := q.fmsOrganization(tx)
		if err != nil {
			return err
		}
		if organization == "" {
			return fmsOperationFault("The account is not the management account of an organization. Create the organization with AWS Organizations first.")
		}
		if wanted != q.e.cfg.Account {
			member, err := q.fmsMember(tx, organization, wanted)
			if err != nil {
				return err
			}
			if !member {
				return Failure("InvalidInputException", "AdminAccount is not an account of the organization.")
			}
			return fmsOperationFault("The simulator has no caller in a member account, so only the account " + q.e.cfg.Account + " can be the Firewall Manager default administrator here.")
		}
		_, stored, found, err := q.fmsStoredAdmin(tx)
		if err != nil {
			return err
		}
		if found && stored == organization {
			return fmsOperationFault("The account is already the Firewall Manager default administrator.")
		}
		// A row left by an organization that no longer exists is replaced, and
		// the policies made under it are removed with it.
		if err := fmsDeletePolicies(tx); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM aws_fms_admin"); err != nil {
			return err
		}
		return exactlyOne(tx.Exec("INSERT INTO aws_fms_admin VALUES(1,?,?,?)", wanted, organization, q.now().UnixMilli()))
	})
}

func fmsGetAdminAccount(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	var admin string
	err := q.fmsRead(func(tx *sql.Tx) (err error) {
		admin, err = q.fmsAdmin(tx)
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"AdminAccount": admin, "RoleStatus": "READY"}, nil
}

func fmsDisassociateAdminAccount(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	return nil, q.commit(func(tx *sql.Tx) error {
		if _, err := q.fmsAdmin(tx); err != nil {
			return err
		}
		if err := fmsDeletePolicies(tx); err != nil {
			return err
		}
		return exactlyOne(tx.Exec("DELETE FROM aws_fms_admin WHERE id=1"))
	})
}

// fmsRead runs several reads in one transaction, so a policy, the
// administrator association, the Shield Advanced subscription and the local
// resources are one consistent view. Nothing is written.
func (q *request) fmsRead(read func(*sql.Tx) error) error {
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return read(tx)
}
