package catalog

import (
	"database/sql"
	"errors"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/organizations"
)

func (q *request) conductorEraAt(tx *sql.Tx, g conductorGroup, account string, at time.Time) (bool, error) {
	m, err := organizations.ReadAccountMembershipAt(q.ctx, tx, account, at)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return m.Active && m.OrganizationID == g.org && m.Generation == g.members[account] && m.ManagementID == q.e.cfg.Account, nil
}

// Observations have second precision and membership events have millisecond
// precision. The complete capture second must belong to this same generation.
func (q *request) conductorSampleEligible(tx *sql.Tx, g conductorGroup, at int64) (bool, error) {
	for _, account := range []string{g.primary, q.e.cfg.Account} {
		for _, instant := range []time.Time{time.Unix(at, 0), time.Unix(at, 999999999)} {
			eligible, err := q.conductorEraAt(tx, g, account, instant)
			if err != nil || !eligible {
				return false, err
			}
		}
	}
	return true, nil
}

func (q *request) conductorObservedCost(tx *sql.Tx, g conductorGroup, start, through time.Time) (int64, bool, error) {
	if g.members[q.e.cfg.Account] == "" {
		return 0, false, nil
	}
	// A team that has never opted into CUR price observation has no
	// captured usage. A previously enabled team retains its real samples.
	var recorded bool
	if err := tx.QueryRowContext(q.ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='aws_ce_observations')").Scan(&recorded); err != nil || !recorded {
		return 0, false, err
	}
	samples, err := ceSamples(q.ctx, tx, start.Unix(), through.Unix())
	if err != nil {
		return 0, false, err
	}
	// ceSamples validates the bucket records and orders captures by second.
	// The newest eligible capture for a date replaces the previous one.
	latest := make(map[int64]int64)
	for _, s := range samples {
		if s.Rate < 1 || s.Rate > 1_000_000 {
			return 0, false, errors.New("invalid captured synthetic byte-day price")
		}
		eligible, err := q.conductorSampleEligible(tx, g, s.At)
		if err != nil {
			return 0, false, err
		}
		if !eligible {
			continue
		}
		var cost int64
		for _, bucket := range s.Buckets {
			cost += bucket.Bytes * s.Rate
		}
		latest[ceDay(time.Unix(s.At, 0)).Unix()] = cost
	}
	var sum int64
	for _, amount := range latest {
		sum += amount
	}
	return sum, len(latest) != 0, nil
}

func (q *request) conductorFactor(tx *sql.Tx, plan string) (*big.Rat, error) {
	rows, err := tx.QueryContext(q.ctx, "SELECT rule FROM aws_conductor_plan_rules WHERE plan=? ORDER BY rule", plan)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var rules []string
	for rows.Next() {
		var arn string
		if err := rows.Scan(&arn); err != nil {
			return nil, err
		}
		rules = append(rules, arn)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	factor := big.NewRat(1, 1)
	if len(rules) == 0 {
		return factor, nil
	}
	if len(rules) != 1 {
		return nil, Failure("ValidationException", "A local cost report supports at most one GLOBAL customer price adjustment.")
	}
	rule, err := q.conductorResource(tx, "pricingRule", rules[0])
	if err != nil {
		return nil, err
	}
	micros, ok := conductorMicros(rule.Document["ModifierPercentage"])
	typ := dataText(rule.Document["Type"])
	if !ok || rule.Document["Scope"] != "GLOBAL" || (typ != "MARKUP" && typ != "DISCOUNT") || typ == "DISCOUNT" && micros > 100_000_000 {
		return nil, Failure("ValidationException", "Use a GLOBAL markup or discount with up to six decimal places for this local report.")
	}
	adjustment := big.NewRat(micros, 100_000_000)
	if typ == "DISCOUNT" {
		return factor.Sub(factor, adjustment), nil
	}
	return factor.Add(factor, adjustment), nil
}

func conductorDecimal(v *big.Rat) string {
	// 6 places of micro-USD and 6 places of percent divided by 100.
	s := strings.TrimRight(strings.TrimRight(v.FloatString(14), "0"), ".")
	if s == "-0" {
		return "0"
	}
	return s
}

func (q *request) conductorReportRows(tx *sql.Tx, arn string, start, through time.Time, groupBy []any) ([]any, error) {
	group, err := q.loadConductorGroup(tx, arn)
	if err != nil {
		return nil, err
	}
	factor, err := q.conductorFactor(tx, group.plan)
	if err != nil {
		return nil, err
	}
	base, measured, err := q.conductorObservedCost(tx, group, start, through)
	if err != nil {
		return nil, err
	}
	var fees int64
	var count int
	err = tx.QueryRowContext(q.ctx, "SELECT count(*),coalesce(sum(micros),0) FROM aws_conductor_charges WHERE group_arn=? AND period=?", arn, start.Format("2006-01")).Scan(&count, &fees)
	if err != nil {
		return nil, err
	}
	rows := []any{}
	if !measured && count == 0 {
		return rows, nil
	}
	cost := big.NewRat(base, 1_000_000)
	prices := new(big.Rat).Mul(cost, factor)
	custom := big.NewRat(fees, 1_000_000)
	emit := func(product string, actual, proforma *big.Rat) {
		item := map[string]any{"Arn": arn, "AWSCost": conductorDecimal(actual), "ProformaCost": conductorDecimal(proforma), "Margin": conductorDecimal(new(big.Rat).Sub(proforma, actual)), "Currency": "USD"}
		if len(groupBy) > 0 {
			attrs := make([]any, 0, len(groupBy))
			for _, field := range groupBy {
				value := product
				if field == "BILLING_PERIOD" {
					value = start.Format("Jan 2006")
				}
				attrs = append(attrs, map[string]any{"Key": field, "Value": value})
			}
			item["Attributes"] = attrs
		}
		rows = append(rows, item)
	}
	if slices.Contains(groupBy, any("PRODUCT_NAME")) {
		if measured {
			emit("S3", cost, prices)
		}
		if count > 0 {
			emit("AWSBillingConductor", new(big.Rat), custom)
		}
	} else {
		emit("", cost, new(big.Rat).Add(prices, custom))
	}
	return rows, nil
}

func (q *request) conductorCostReport() (map[string]any, error) {
	single := q.op.Name == "GetBillingGroupCostReport"
	arn := "*"
	if single {
		arn = q.conductorARN("billingGroup", dataText(q.input["Arn"]))
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	now := q.now()
	period, err := q.currentConductorMonth(now)
	if err != nil {
		return nil, err
	}
	start, end := conductorMonthBounds(now)
	through := time.Unix(min(end.Unix(), now.Unix()+1), 0)
	if bounds, ok := q.input["BillingPeriodRange"]; ok && !conductorSinglePeriod(bounds, now) {
		return nil, Failure("ValidationException", "Only the current UTC calendar month can be reported.")
	}
	groupBy, _ := q.input["GroupBy"].([]any)
	if len(groupBy) > 2 || (len(groupBy) == 2 && groupBy[0] == groupBy[1]) {
		return nil, Failure("ValidationException", "Each supported report grouping may be supplied once.")
	}
	filters, _ := q.input["Filters"].(map[string]any)
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		arns := []string{arn}
		member := "BillingGroupCostReportResults"
		if !single {
			member = "BillingGroupCostReports"
			arns = nil
			rows, err := tx.QueryContext(q.ctx, `SELECT g.arn FROM aws_conductor_groups g
              JOIN aws_org_directory d ON d.id=g.org WHERE d.management=? ORDER BY g.arn`, q.e.cfg.Account)
			if err != nil {
				return err
			}
			for rows.Next() {
				var group string
				if err := rows.Scan(&group); err != nil {
					rows.Close()
					return err
				}
				if q.conductorIdentifierMatches("billingGroup", filters["BillingGroupArns"], group) {
					arns = append(arns, group)
				}
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
		}
		items := []any{}
		for _, group := range arns {
			rows, err := q.conductorReportRows(tx, group, start, through, groupBy)
			if err != nil {
				return err
			}
			items = append(items, rows...)
		}
		basis := fingerprint(map[string]any{"group": arn, "filters": filters, "groupBy": groupBy})
		out, err = q.conductorPage(period, basis, member, items)
		return err
	})
	return out, err
}
