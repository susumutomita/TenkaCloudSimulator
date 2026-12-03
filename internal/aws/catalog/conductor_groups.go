package catalog

import (
	"database/sql"
	"errors"
	"slices"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/organizations"
)

// Every membership refers to an actual local account generation and its org.
// A billing group owns its membership rows. A referenced customer plan survives
// attempts to delete it as long as an active or historical group still uses it.
const conductorGroupsSchema = `
CREATE TABLE IF NOT EXISTS aws_conductor_groups (
 arn TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 plan TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE RESTRICT,
 org TEXT NOT NULL, primary_account TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS aws_conductor_accounts (
 group_arn TEXT NOT NULL REFERENCES aws_conductor_groups(arn) ON DELETE CASCADE,
 org TEXT NOT NULL, account TEXT NOT NULL, generation TEXT NOT NULL,
 PRIMARY KEY(org,account,generation));
CREATE INDEX IF NOT EXISTS aws_conductor_group_members ON aws_conductor_accounts(group_arn);
CREATE TABLE IF NOT EXISTS aws_conductor_observations (
 day INTEGER NOT NULL, start_event INTEGER NOT NULL, end_event INTEGER NOT NULL,
 observed INTEGER NOT NULL, micros INTEGER NOT NULL CHECK(micros >= 0),
 PRIMARY KEY(day,start_event,end_event));
CREATE TABLE IF NOT EXISTS aws_conductor_charges (
 arn TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 group_arn TEXT NOT NULL REFERENCES aws_conductor_groups(arn) ON DELETE RESTRICT,
 account TEXT NOT NULL, generation TEXT NOT NULL, period TEXT NOT NULL,
 micros INTEGER NOT NULL CHECK(micros BETWEEN -1000000000000 AND 1000000000000));
CREATE INDEX IF NOT EXISTS aws_conductor_group_charges ON aws_conductor_charges(group_arn,period);`

func checkConductorGroup(input map[string]any) error {
	group, _ := input["AccountGrouping"].(map[string]any)
	accounts, _ := group["LinkedAccountIds"].([]any)
	primary := dataText(input["PrimaryAccountId"])
	if group["AutoAssociate"] == true || group["ResponsibilityTransferArn"] != nil {
		return Failure("ValidationException", "Only explicitly linked accounts in a standard local billing group are supported.")
	}
	if primary == "" || len(accounts) == 0 || len(accounts) > 33 || !slices.Contains(accounts, any(primary)) {
		return Failure("ValidationException", "Supply a primary member and between one and 33 distinct local accounts that include that member.")
	}
	seen := map[string]bool{}
	for _, value := range accounts {
		id := dataText(value)
		if seen[id] {
			return Failure("ValidationException", "Each linked account must appear once.")
		}
		seen[id] = true
	}
	return nil
}

func (q *request) prepareConductorGroup(r *row) error {
	pref := q.input["ComputationPreference"].(map[string]any)
	plan := q.conductorARN("pricingPlan", dataText(pref["PricingPlanArn"]))
	if err := q.authorize(plan); err != nil {
		return err
	}
	r.Document["ComputationPreference"] = map[string]any{"PricingPlanArn": plan}
	r.Document["AccountGrouping"] = map[string]any{"AutoAssociate": false}
	r.Document["BillingGroupType"] = "STANDARD"
	r.Document["CreationTime"] = q.now().Unix()
	r.Document["LastModifiedTime"] = r.Document["CreationTime"]
	return nil
}

func (q *request) currentConductorMember(tx *sql.Tx, account string) (organizations.AccountMembership, error) {
	m, err := organizations.ReadAccountMembership(q.ctx, tx, account)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (!m.Active || m.ManagementID != q.e.cfg.Account) {
		return m, Failure("ValidationException", "The account must belong to the current local organization.")
	}
	return m, err
}

func (q *request) attachConductorGroup(tx *sql.Tx, r row) error {
	primary := dataText(r.Document["PrimaryAccountId"])
	payer, err := q.currentConductorMember(tx, q.e.cfg.Account)
	if err != nil {
		return err
	}
	if !payer.Management || primary == payer.AccountID {
		return Failure("ValidationException", "The primary account must be an enrolled nonpayer member of this organization.")
	}
	plan := dataText(r.Document["ComputationPreference"].(map[string]any)["PricingPlanArn"])
	if _, err := q.conductorResource(tx, "pricingPlan", plan); err != nil {
		return err
	}
	if _, err = tx.ExecContext(q.ctx, "INSERT INTO aws_conductor_groups(arn,plan,org,primary_account) VALUES(?,?,?,?)", r.ARN, plan, payer.OrganizationID, primary); err != nil {
		return err
	}
	members := q.input["AccountGrouping"].(map[string]any)["LinkedAccountIds"].([]any)
	snapshot := conductorGroup{org: payer.OrganizationID, primary: primary, plan: plan, members: make(map[string]string, len(members))}
	for _, raw := range members {
		m, err := q.currentConductorMember(tx, dataText(raw))
		if err != nil {
			return err
		}
		if m.OrganizationID != payer.OrganizationID {
			return Failure("ValidationException", "All linked accounts must belong to the same local organization.")
		}
		var inUse bool
		if err = tx.QueryRowContext(q.ctx, "SELECT EXISTS(SELECT 1 FROM aws_conductor_accounts WHERE org=? AND account=? AND generation=?)", m.OrganizationID, m.AccountID, m.Generation).Scan(&inUse); err != nil {
			return err
		}
		if inUse {
			return conductorMissingOrConflict("ConflictException", "An account is already associated with a local billing group.", "account", m.AccountID)
		}
		snapshot.members[m.AccountID] = m.Generation
		if _, err = tx.ExecContext(q.ctx, "INSERT INTO aws_conductor_accounts(group_arn,org,account,generation) VALUES(?,?,?,?)", r.ARN, m.OrganizationID, m.AccountID, m.Generation); err != nil {
			return err
		}
	}
	q.expectConductorGroup(r.ARN, snapshot)
	return nil
}

func (q *request) expectConductorGroup(arn string, group conductorGroup) {
	q.expectConductor("SELECT EXISTS(SELECT 1 FROM aws_conductor_groups WHERE arn=? AND plan=? AND org=? AND primary_account=?)", arn, group.plan, group.org, group.primary)
	q.expectConductor("SELECT count(*)=? FROM aws_conductor_accounts WHERE group_arn=?", len(group.members), arn)
	for account, generation := range group.members {
		q.expectConductor("SELECT EXISTS(SELECT 1 FROM aws_conductor_accounts WHERE group_arn=? AND org=? AND account=? AND generation=?)", arn, group.org, account, generation)
	}
}

func conductorPlanDeletable(tx querier, r row) error {
	var inUse bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM aws_conductor_groups WHERE plan=?)", r.ARN).Scan(&inUse); err != nil {
		return err
	}
	if inUse {
		return Failure("ConflictException", "Delete the billing groups associated with this customer pricing plan first.")
	}
	return nil
}

func (q *request) listConductorGroups() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	period, err := q.currentConductorMonth(q.now())
	if err != nil {
		return nil, err
	}
	if _, ok := q.input["Filters"]; ok {
		return nil, Failure("ValidationException", "Billing group list filters are unavailable.")
	}
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		groups, err := list(tx, "billingconductor", q.region, "billingGroup", "")
		if err != nil {
			return err
		}
		items := make([]any, 0, len(groups))
		for _, group := range groups {
			var current bool
			if err := tx.QueryRowContext(q.ctx, `SELECT EXISTS(SELECT 1 FROM aws_conductor_groups g JOIN aws_org_directory d ON d.id=g.org WHERE g.arn=? AND d.management=?)`, group.ARN, q.e.cfg.Account).Scan(&current); err != nil {
				return err
			}
			if !current {
				continue
			}
			// Check current membership in this store as well as the retained
			// account generation. A left or recreated primary does not qualify.
			var present bool
			var count int
			err = tx.QueryRowContext(q.ctx, `SELECT count(*),coalesce(max(a.account=g.primary_account),0)
				FROM aws_conductor_groups g JOIN aws_conductor_accounts a ON a.group_arn=g.arn
				JOIN aws_org_members m ON m.account=a.account AND m.org=g.org
				JOIN aws_org_accounts id ON id.id=a.account AND id.generation=a.generation
				WHERE g.arn=?`, group.ARN).Scan(&count, &present)
			if err != nil {
				return err
			}
			group.Document["Size"] = count
			group.Document["Status"] = "PRIMARY_ACCOUNT_MISSING"
			if present {
				group.Document["Status"] = "ACTIVE"
			}
			items = append(items, group.Document)
		}
		out, err = q.conductorPage(period, "groups", "BillingGroups", items)
		return err
	})
	return out, err
}

func (q *request) listConductorAccounts() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	period, err := q.currentConductorMonth(q.now())
	if err != nil {
		return nil, err
	}
	filter, _ := q.input["Filters"].(map[string]any)
	association := dataText(filter["Association"])
	if association != "" && association != "MONITORED" && association != "UNMONITORED" {
		association = q.conductorARN("billingGroup", association)
	}
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(q.ctx, `SELECT m.account,id.name,id.email,g.arn
			FROM aws_org_directory d JOIN aws_org_members m ON m.org=d.id
			JOIN aws_org_accounts id ON id.id=m.account
			LEFT JOIN aws_conductor_accounts a ON a.account=m.account AND a.org=m.org AND a.generation=id.generation
			LEFT JOIN aws_conductor_groups g ON g.arn=a.group_arn
			WHERE d.management=? AND (?='' OR m.account=?) ORDER BY m.account`, q.e.cfg.Account, dataText(filter["AccountId"]), dataText(filter["AccountId"]))
		if err != nil {
			return err
		}
		defer rows.Close()
		items := []any{}
		for rows.Next() {
			var account string
			var name, email, group sql.NullString
			if err := rows.Scan(&account, &name, &email, &group); err != nil {
				return err
			}
			if !conductorMatches(filter["AccountIds"], account) || association == "MONITORED" && !group.Valid || association == "UNMONITORED" && group.Valid || association != "" && association != "MONITORED" && association != "UNMONITORED" && group.String != association {
				continue
			}
			item := map[string]any{"AccountId": account}
			if name.Valid {
				item["AccountName"] = name.String
			}
			if email.Valid {
				item["AccountEmail"] = email.String
			}
			if group.Valid {
				item["BillingGroupArn"] = group.String
			}
			items = append(items, item)
		}
		if err = rows.Err(); err != nil {
			return err
		}
		out, err = q.conductorPage(period, fingerprint(filter), "LinkedAccounts", items)
		return err
	})
	return out, err
}
