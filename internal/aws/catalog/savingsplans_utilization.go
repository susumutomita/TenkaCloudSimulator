package catalog

import (
	"cmp"
	"context"
	"errors"
	"math/big"
	"slices"
	"time"
)

// Cost Explorer reports how much of the stored Savings Plans commitments the
// operator's synthetic hourly usage consumed. Nothing here is stored: every
// answer is computed from the plans and the operator's file at request time.

const (
	// spProvenance names the source of every utilization answer.
	spProvenance       = "synthetic: stored local Savings Plans applied by the simulator to operator-supplied hourly usage; not AWS billing data"
	spProvenanceHeader = "X-Simulator-Provenance"
	spUsageScale       = 20 // decimals kept of a partly covered quantity
	ceDetailsPage      = 20 // the documented default of MaxResults
	ceHistoryMonths    = 13 // the documented age limit of Start
)

var (
	spUtilizationFilter = ceFilterShape{Dimensions: []string{"LINKED_ACCOUNT", "SAVINGS_PLAN_ARN", "SAVINGS_PLANS_TYPE", "REGION", "PAYMENT_OPTION", "INSTANCE_TYPE_FAMILY"},
		And: 6, Not: true, Once: true}
	spAmountGroups = []string{"Utilization", "Savings", "AmortizedCommitment"}
	spFigures      = map[string][]string{
		"Utilization":         {"TotalCommitment", "UsedCommitment", "UnusedCommitment", "UtilizationPercentage"},
		"Savings":             {"NetSavings", "OnDemandCostEquivalent"},
		"AmortizedCommitment": {"AmortizedRecurringCommitment", "AmortizedUpfrontCommitment", "TotalAmortizedCommitment"},
	}
	spDataTypes      = map[string]string{"UTILIZATION": "Utilization", "SAVINGS": "Savings", "AMORTIZED_COMMITMENT": "AmortizedCommitment"}
	spSortKeys       = []string{"UtilizationPercentage", "TotalCommitment", "UsedCommitment", "UnusedCommitment", "NetSavings"}
	spDetailSortKeys = []string{"AmortizedRecurringCommitment", "AmortizedUpfrontCommitment"}
)

// spSpend adds up what plans cost and covered.
type spSpend struct{ commitment, upfront, used, onDemand big.Rat }

func (s *spSpend) add(more *spSpend) {
	s.commitment.Add(&s.commitment, &more.commitment)
	s.upfront.Add(&s.upfront, &more.upfront)
	s.used.Add(&s.used, &more.used)
	s.onDemand.Add(&s.onDemand, &more.onDemand)
}

// figures derives every documented amount from the four sums, rounded once, so
// that used and unused always add up to the total and so do the amortized parts.
// The commitment is above zero: a percentage of nothing is never reported.
func (s *spSpend) figures() map[string]*big.Rat {
	total, used, upfront, onDemand := &s.commitment, spRounded(&s.used, spAmountDecimals), spRounded(&s.upfront, spAmountDecimals), spRounded(&s.onDemand, spAmountDecimals)
	percent := new(big.Rat).Quo(used, total)
	return map[string]*big.Rat{
		"TotalCommitment": total, "UsedCommitment": used, "UnusedCommitment": new(big.Rat).Sub(total, used),
		"UtilizationPercentage":  percent.Mul(percent, big.NewRat(100, 1)),
		"OnDemandCostEquivalent": onDemand, "NetSavings": new(big.Rat).Sub(onDemand, total),
		"AmortizedUpfrontCommitment": upfront, "AmortizedRecurringCommitment": new(big.Rat).Sub(total, upfront), "TotalAmortizedCommitment": total,
	}
}

func spRounded(value *big.Rat, decimals int) *big.Rat { return spDecimal(value.FloatString(decimals)) }

// committed is the span of whole UTC hours the plan is paid for: as many as
// its term has, from the hour it starts in. A returned plan is refunded in
// full and a deleted purchase never started, so neither has any hour.
func (p *spPlan) committed() (from, to time.Time) {
	from = p.start.Truncate(time.Hour)
	if p.status == "returned" || p.status == "queued-deleted" {
		return from, from
	}
	return from, from.Add(p.end.Sub(p.start))
}

// spDimensions are the values Cost Explorer knows a plan by. A Compute or
// SageMaker plan is bound to no Region and no instance family.
func (q *request) spDimensions(p *spPlan) map[string]any {
	out := map[string]any{"LINKED_ACCOUNT": q.e.cfg.Account, "SAVINGS_PLAN_ARN": q.spARN(p.id),
		"SAVINGS_PLANS_TYPE": p.offering.PlanType + "SavingsPlans", "PAYMENT_OPTION": p.offering.PaymentOption}
	for name, dimension := range map[string]string{"region": "REGION", "instanceFamily": "INSTANCE_TYPE_FAMILY"} {
		if value, ok := spProperty(p.offering.Properties, name); ok {
			out[dimension] = value
		}
	}
	return out
}

// spCover is one plan's rate for one usage of the operator's file.
type spCover struct {
	plan, line, group int
	rate, share       *big.Rat // share is the rate divided by the On-Demand rate
}

// spLedger applies plans to the operator's usage.
type spLedger struct {
	plans           []*spPlan
	hourly, upfront []*big.Rat // per plan: its commitment and the part paid up front
	usage           *SavingsPlansUsage
	covers          []spCover
}

// newSPLedger orders every combination of a plan and a usage it covers the way
// the user guide applies them: EC2 Instance plans before the others, then the
// highest savings percentage, then the lowest rate. The guide does not order
// equal combinations; the simulator takes the older plan and the file's order.
func newSPLedger(plans []*spPlan, usage *SavingsPlansUsage) (*spLedger, error) {
	l := &spLedger{plans: plans, usage: usage}
	for i, p := range plans {
		hourly, upfront := spDecimal(p.commitment), spDecimal(p.upfront)
		if hourly == nil || upfront == nil || hourly.Sign() <= 0 || p.offering.DurationSeconds <= 0 {
			return nil, errors.New("invalid stored Savings Plan amounts")
		}
		l.hourly, l.upfront = append(l.hourly, hourly), append(l.upfront, upfront.Quo(upfront, big.NewRat(p.offering.DurationSeconds, 3600)))
		group := 1
		if p.offering.PlanType == "EC2Instance" {
			group = 0
		}
		for j := range usage.Hourly {
			if found := p.offering.rateFor(&usage.Hourly[j].SavingsPlansProduct); found != nil && p.offering.Currency == usage.currency {
				rate := spDecimal(found.Rate)
				l.covers = append(l.covers, spCover{i, j, group, rate, new(big.Rat).Quo(rate, usage.Hourly[j].listPrice)})
			}
		}
	}
	slices.SortStableFunc(l.covers, func(a, b spCover) int {
		return cmp.Or(cmp.Compare(a.group, b.group), a.share.Cmp(b.share), a.rate.Cmp(b.rate))
	})
	return l, nil
}

// spend adds up each plan's hours from one time to another. Between two
// changes of a plan or a usage every hour is the same, so it is applied once.
func (l *spLedger) spend(ctx context.Context, from, to time.Time) ([]spSpend, error) {
	cuts := []time.Time{from, to}
	cut := func(times ...time.Time) {
		for _, at := range times {
			if at.After(from) && at.Before(to) {
				cuts = append(cuts, at)
			}
		}
	}
	for _, p := range l.plans {
		cut(p.committed())
	}
	for i := range l.usage.Hourly {
		cut(l.usage.Hourly[i].from, l.usage.Hourly[i].to)
	}
	slices.SortFunc(cuts, time.Time.Compare)
	cuts = slices.CompactFunc(cuts, time.Time.Equal)
	out := make([]spSpend, len(l.plans))
	for i, at := range cuts[:len(cuts)-1] {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		l.apply(at, big.NewRat(int64(cuts[i+1].Sub(at)/time.Hour), 1), out)
	}
	return out, nil
}

// apply adds the given number of hours that are all like the one at a time.
func (l *spLedger) apply(at time.Time, hours *big.Rat, out []spSpend) {
	during := func(from, to time.Time) bool { return !at.Before(from) && at.Before(to) }
	grow := func(sum, amount *big.Rat) { sum.Add(sum, new(big.Rat).Mul(amount, hours)) }
	money, units := make([]*big.Rat, len(l.plans)), make([]*big.Rat, len(l.usage.Hourly))
	for i, p := range l.plans {
		if money[i] = new(big.Rat); during(p.committed()) {
			money[i].Set(l.hourly[i])
			grow(&out[i].commitment, l.hourly[i])
			grow(&out[i].upfront, l.upfront[i])
		}
	}
	for i := range l.usage.Hourly {
		if units[i] = new(big.Rat); during(l.usage.Hourly[i].from, l.usage.Hourly[i].to) {
			units[i].Set(l.usage.Hourly[i].units)
		}
	}
	for _, c := range l.covers {
		left, use := money[c.plan], units[c.line]
		if left.Sign() == 0 || use.Sign() == 0 {
			continue
		}
		covered, cost := new(big.Rat).Set(use), new(big.Rat).Mul(use, c.rate)
		if cost.Cmp(left) > 0 {
			cost.Set(left)
			covered = spRounded(new(big.Rat).Quo(left, c.rate), spUsageScale)
		}
		left.Sub(left, cost)
		use.Sub(use, covered)
		grow(&out[c.plan].used, cost)
		grow(&out[c.plan].onDemand, covered.Mul(covered, l.usage.Hourly[c.line].listPrice))
	}
}

func spUnavailable(message string) error { return Failure("DataUnavailableException", message) }

// spReport is a validated utilization request.
type spReport struct {
	details     bool
	start, end  time.Time
	granularity string // "" reports the total only
	filters     []ceComparison
	attributes  bool     // a detail names the plan's attributes
	amounts     []string // the reported groups of amounts
	sortKey     string
	descending  bool
}

func readSPReport(action string, input map[string]any, today time.Time) (spReport, error) {
	r := spReport{details: action == "GetSavingsPlansUtilizationDetails", granularity: dataText(input["Granularity"])}
	var err error
	if r.start, r.end, err = cePeriod(input); err != nil {
		return r, err
	}
	oldest := today.AddDate(0, -ceHistoryMonths, 0)
	if oldest.Day() != today.Day() { // The month is shorter, and the date ran into the next one.
		oldest = oldest.AddDate(0, 0, -oldest.Day())
	}
	if r.start.Before(oldest) || r.start.After(today) {
		return r, invalid("TimePeriod.Start must be within the last %d months and not after the current UTC date.", ceHistoryMonths)
	}
	if !r.details && !r.end.Before(today) {
		return r, invalid("TimePeriod.End must be before the current UTC date.")
	}
	if r.granularity == "HOURLY" {
		return r, invalid("Only the DAILY and MONTHLY granularities are supported.")
	}
	if raw, ok := input["Filter"]; ok {
		if r.filters, err = spUtilizationFilter.read(raw, false); err != nil {
			return r, err
		}
	}
	if order, ok := input["SortBy"].(map[string]any); ok {
		r.sortKey, r.descending = dataText(order["Key"]), order["SortOrder"] == "DESCENDING"
		if !slices.Contains(spSortKeys, r.sortKey) && !(r.details && slices.Contains(spDetailSortKeys, r.sortKey)) {
			return r, invalid("SortBy.Key is not an amount this operation sorts by.")
		}
	}
	for _, kind := range spStrings(input["DataType"]) {
		if kind == "ATTRIBUTES" {
			r.attributes = true
		} else if group := spDataTypes[kind]; !slices.Contains(r.amounts, group) {
			r.amounts = append(r.amounts, group)
		}
	}
	if !r.attributes && len(r.amounts) == 0 {
		r.attributes, r.amounts = true, spAmountGroups
	}
	if r.sortKey != "" && len(r.amounts) == 0 {
		return r, invalid("SortBy sorts by an amount, which DataType ATTRIBUTES alone does not read.")
	}
	return r, nil
}

// span is the result period a day belongs to: the day, its calendar month or,
// without a granularity, the whole request.
func (r *spReport) span(at time.Time) (from, to time.Time) {
	switch r.granularity {
	case "DAILY":
		return at, at.AddDate(0, 0, 1)
	case "MONTHLY":
		first := time.Date(at.Year(), at.Month(), 1, 0, 0, 0, 0, time.UTC)
		return first, first.AddDate(0, 1, 0)
	}
	return r.start, r.end
}

// spRow is one reported period or plan. It exists only with a commitment.
type spRow struct {
	spent   *spSpend
	figures map[string]*big.Rat
	out     map[string]any
}

func newSPRow(spent *spSpend, out map[string]any) spRow { return spRow{spent, spent.figures(), out} }

// view is the row with the requested groups of amounts.
func (row spRow) view(groups []string) map[string]any {
	for _, group := range groups {
		amounts := map[string]any{}
		for _, name := range spFigures[group] {
			amounts[name] = spAmount(row.figures[name])
		}
		row.out[group] = amounts
	}
	return row.out
}

func spViews(rows []spRow, groups []string) []any {
	out := make([]any, len(rows))
	for i, row := range rows {
		out[i] = row.view(groups)
	}
	return out
}

func spTotal(rows []spRow) map[string]any {
	sum := new(spSpend)
	for _, row := range rows {
		sum.add(row.spent)
	}
	return newSPRow(sum, map[string]any{}).view(spAmountGroups)
}

func spPeriod(start, end time.Time) map[string]any {
	return map[string]any{"Start": start.Format(time.DateOnly), "End": end.Format(time.DateOnly)}
}

// savingsPlansUtilization serves GetSavingsPlansUtilization and
// GetSavingsPlansUtilizationDetails. The service authorization reference lists
// no resource for either action.
func (q *request) savingsPlansUtilization() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	now := q.now()
	report, err := readSPReport(q.op.Name, q.input, ceDay(now))
	if err != nil {
		return nil, err
	}
	if q.e.spCatalog == nil || q.e.spCatalog.Usage == nil {
		return nil, spUnavailable("The operator's Savings Plans offerings file supplies no usage, so there is no utilization.")
	}
	usage := q.e.spCatalog.Usage
	// The first day without complete data is today or the end of the usage.
	complete := usage.to
	if today := ceDay(now); today.Before(complete) {
		complete = today
	}
	// Attributes come from the stored plans alone, so they need no usage day.
	if len(report.amounts) > 0 {
		// Only the details answer with the period they used, so only they may
		// shorten it.
		if report.details && report.end.After(complete) {
			report.end = complete
		}
		if report.start.Before(usage.from) || report.end.After(complete) || !report.end.After(report.start) {
			return nil, spUnavailable("The operator's synthetic Savings Plans usage does not cover this period with complete days.")
		}
	}
	plans, err := q.spPlans(q.e.store.db)
	if err != nil {
		return nil, err
	}
	ledger, err := newSPLedger(plans, usage)
	if err != nil {
		return nil, err
	}
	// Every plan takes its share of the usage; the filter only chooses which
	// plans are reported.
	chosen := make([]map[string]any, len(plans))
	for i, p := range plans {
		values := q.spDimensions(p)
		if !now.Before(p.start) && !slices.ContainsFunc(report.filters, func(f ceComparison) bool {
			value, ok := values[f.Key].(string)
			return !f.accepts(value, ok)
		}) {
			chosen[i] = values
		}
	}
	var rows []spRow
	for from := report.start; from.Before(report.end); {
		first, next := report.span(from)
		until := next
		if report.end.Before(until) {
			until = report.end
		}
		spent, err := ledger.spend(q.ctx, from, until)
		if err != nil {
			return nil, err
		}
		sum := new(spSpend)
		for i := range plans {
			if chosen[i] == nil || spent[i].commitment.Sign() == 0 {
				continue
			}
			if plans[i].offering.Currency != usage.currency {
				return nil, spUnavailable("A Savings Plan of this period has another currency than the operator's synthetic usage.")
			}
			sum.add(&spent[i])
			if !report.details {
				continue
			}
			out := map[string]any{"SavingsPlanArn": q.spARN(plans[i].id)}
			if report.attributes {
				chosen[i][taProvenance] = spProvenance
				out["Attributes"] = chosen[i]
			}
			rows = append(rows, newSPRow(&spent[i], out))
		}
		if !report.details && sum.commitment.Sign() > 0 {
			if complete.Before(next) {
				next = complete
			}
			rows = append(rows, newSPRow(sum, map[string]any{"TimePeriod": spPeriod(first, next)}))
		}
		from = until
	}
	if len(rows) == 0 {
		return nil, spUnavailable("No Savings Plan that matches the request had a commitment in this period.")
	}
	if report.sortKey != "" {
		slices.SortStableFunc(rows, func(a, b spRow) int {
			if report.descending {
				a, b = b, a
			}
			return a.figures[report.sortKey].Cmp(b.figures[report.sortKey])
		})
	}
	q.w.Header().Set(spProvenanceHeader, spProvenance)
	if report.details {
		return q.spDetailPage(&report, rows)
	}
	out := map[string]any{"Total": spTotal(rows)}
	if report.granularity != "" {
		out["SavingsPlansUtilizationsByTime"] = spViews(rows, spAmountGroups)
	}
	return out, nil
}

// spDetailPage answers one page of plans. Total covers the page only, as the
// API reference says.
func (q *request) spDetailPage(report *spReport, rows []spRow) (map[string]any, error) {
	limit, after := int64(ceDetailsPage), int64(0)
	if n, ok := q.input["MaxResults"].(int64); ok {
		limit = n
	}
	views := spViews(rows, report.amounts)
	// A plan that changed between two pages could move the others, so the
	// token is bound to the rows it continues.
	scope := fingerprint(q.input, "NextToken", "MaxResults") + fingerprint(map[string]any{"rows": views})
	if token, ok := q.input["NextToken"].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, "", scope); !valid || after < 1 || after >= int64(len(rows)) {
			return nil, Failure("InvalidNextTokenException", "The Savings Plans page token is not valid for this request, or its plans changed.")
		}
	}
	last := after + min(limit, int64(len(rows))-after)
	out := map[string]any{"SavingsPlansUtilizationDetails": views[after:last], "TimePeriod": spPeriod(report.start, report.end)}
	if len(report.amounts) > 0 {
		out["Total"] = spTotal(rows[after:last])
	}
	if last < int64(len(rows)) {
		out["NextToken"] = pageToken(q.op.Name, "", scope, last)
	}
	return out, nil
}
