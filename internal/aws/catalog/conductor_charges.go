package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"time"
)

// The local cost contract stores flat amounts as whole micro-USD. Convert the
// normalized official double through its shortest decimal representation.
func conductorMicros(value any) (int64, bool) {
	amount, ok := new(big.Rat).SetString(fmt.Sprint(value))
	if !ok || amount.Sign() < 0 {
		return 0, false
	}
	amount.Mul(amount, big.NewRat(1_000_000, 1))
	if !amount.IsInt() || !amount.Num().IsInt64() {
		return 0, false
	}
	return amount.Num().Int64(), true
}

func conductorMonthBounds(now time.Time) (time.Time, time.Time) {
	y, m, _ := now.UTC().Date()
	start := time.Date(y, m, 1, 0, 0, 0, 0, time.UTC)
	return start, start.AddDate(0, 1, 0)
}

func conductorSinglePeriod(value any, now time.Time) bool {
	period, _ := value.(map[string]any)
	start, end := conductorMonthBounds(now)
	return period["InclusiveStartBillingPeriod"] == start.Format("2006-01") && period["ExclusiveEndBillingPeriod"] == end.Format("2006-01")
}

func (q *request) prepareConductorCharge(r *row) error {
	group := q.conductorARN("billingGroup", dataText(q.input["BillingGroupArn"]))
	if err := q.authorize(group); err != nil {
		return err
	}
	now := q.now()
	if !conductorSinglePeriod(q.input["BillingPeriodRange"], now) || dataText(q.input["AccountId"]) == "" {
		return Failure("ValidationException", "Supply an enrolled account and the current calendar month with an explicit exclusive end.")
	}
	details, _ := q.input["ChargeDetails"].(map[string]any)
	flat, _ := details["Flat"].(map[string]any)
	micros, valid := conductorMicros(flat["ChargeValue"])
	if len(details) != 2 || len(flat) != 1 || !valid || micros > 1_000_000_000_000 || (details["Type"] != "CREDIT" && details["Type"] != "FEE") || q.input["ComputationRule"] != nil || q.input["PresentationDetails"] != nil {
		return Failure("ValidationException", "Only flat USD credits and fees with up to six decimal places are supported.")
	}
	r.Document["BillingGroupArn"] = group
	r.Document["CreationTime"] = now.Unix()
	r.Document["LastModifiedTime"] = r.Document["CreationTime"]
	r.Document["CurrencyCode"] = "USD"
	r.Document["AssociationSize"] = 0
	return nil
}

func (q *request) attachConductorCharge(tx *sql.Tx, r row) error {
	group := dataText(r.Document["BillingGroupArn"])
	owner, err := q.loadConductorGroup(tx, group)
	if err != nil {
		return err
	}
	// A charge can only be admitted while both the designated primary and
	// the actual charge recipient belong to this exact organization and group.
	for _, account := range []string{owner.primary, dataText(r.Document["AccountId"])} {
		member, err := q.currentConductorMember(tx, account)
		if err != nil {
			return err
		}
		if member.OrganizationID != owner.org || owner.members[account] != member.Generation {
			return Failure("ValidationException", "The account must be enrolled in the specified live billing group.")
		}
	}
	details := q.input["ChargeDetails"].(map[string]any)
	micros, _ := conductorMicros(details["Flat"].(map[string]any)["ChargeValue"])
	if details["Type"] == "CREDIT" {
		micros = -micros
	}
	account := dataText(r.Document["AccountId"])
	period := q.input["BillingPeriodRange"].(map[string]any)["InclusiveStartBillingPeriod"]
	q.expectConductor("SELECT EXISTS(SELECT 1 FROM aws_conductor_charges WHERE arn=? AND group_arn=? AND account=? AND generation=? AND period=? AND micros=?)", r.ARN, group, account, owner.members[account], period, micros)
	q.expectConductorGroup(group, owner)
	_, err = tx.ExecContext(q.ctx, "INSERT INTO aws_conductor_charges(arn,group_arn,account,generation,period,micros) VALUES(?,?,?,?,?,?)", r.ARN, group, account, owner.members[account], period, micros)
	return err
}

type conductorGroup struct {
	org, primary, plan string
	members            map[string]string
}

func (q *request) loadConductorGroup(tx *sql.Tx, arn string) (conductorGroup, error) {
	var group conductorGroup
	err := tx.QueryRowContext(q.ctx, `SELECT g.org,g.primary_account,g.plan FROM aws_conductor_groups g
      JOIN aws_org_directory d ON d.id=g.org WHERE g.arn=? AND d.management=?`, arn, q.e.cfg.Account).Scan(&group.org, &group.primary, &group.plan)
	if errors.Is(err, sql.ErrNoRows) {
		return group, conductorMissingOrConflict("ResourceNotFoundException", "The billing group does not belong to the current local organization.", "billingGroup", arn)
	}
	if err != nil {
		return group, err
	}
	rows, err := tx.QueryContext(q.ctx, "SELECT account,generation FROM aws_conductor_accounts WHERE group_arn=? ORDER BY account", arn)
	if err != nil {
		return group, err
	}
	defer rows.Close()
	group.members = map[string]string{}
	for rows.Next() {
		var account, generation string
		if err := rows.Scan(&account, &generation); err != nil {
			return group, err
		}
		group.members[account] = generation
	}
	if err := rows.Err(); err != nil {
		return group, err
	}
	if group.members[group.primary] == "" {
		return group, errors.New("billing group missing primary account generation")
	}
	return group, nil
}

func conductorGroupDeletable(tx querier, group row) error {
	var inUse bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM aws_conductor_charges WHERE group_arn=?)", group.ARN).Scan(&inUse); err != nil {
		return err
	}
	if inUse {
		return Failure("ValidationException", "Delete the custom line items assigned to this billing group first.")
	}
	return nil
}

func conductorMatches(values any, target string) bool {
	if values == nil {
		return true
	}
	items, _ := values.([]any)
	return slices.Contains(items, any(target))
}

func (q *request) conductorIdentifierMatches(kind string, values any, arn string) bool {
	if values == nil {
		return true
	}
	items, _ := values.([]any)
	for _, item := range items {
		if q.conductorARN(kind, dataText(item)) == arn {
			return true
		}
	}
	return false
}

func (q *request) listConductorCharges() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	period, err := q.currentConductorMonth(q.now())
	if err != nil {
		return nil, err
	}
	filters, _ := q.input["Filters"].(map[string]any)
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(q.ctx, `SELECT c.arn FROM aws_conductor_charges c JOIN aws_conductor_groups g ON g.arn=c.group_arn
          JOIN aws_org_directory d ON d.id=g.org WHERE c.period=? AND d.management=? ORDER BY c.arn`, period, q.e.cfg.Account)
		if err != nil {
			return err
		}
		var arns []string
		for rows.Next() {
			var arn string
			if err = rows.Scan(&arn); err != nil {
				rows.Close()
				return err
			}
			arns = append(arns, arn)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		items := []any{}
		for _, arn := range arns {
			item, err := q.conductorResource(tx, "customLineItem", arn)
			if err != nil {
				return err
			}
			if conductorMatches(filters["Names"], item.Name) && q.conductorIdentifierMatches("customLineItem", filters["Arns"], arn) && conductorMatches(filters["AccountIds"], dataText(item.Document["AccountId"])) && q.conductorIdentifierMatches("billingGroup", filters["BillingGroups"], dataText(item.Document["BillingGroupArn"])) {
				items = append(items, item.Document)
			}
		}
		out, err = q.conductorPage(period, fingerprint(filters), "CustomLineItems", items)
		return err
	})
	return out, err
}
