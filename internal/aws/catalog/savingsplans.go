package catalog

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const spSchema = `
CREATE TABLE IF NOT EXISTS aws_sp_plans(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	id TEXT NOT NULL UNIQUE,
	offering TEXT NOT NULL,
	commitment TEXT NOT NULL,
	upfront TEXT NOT NULL,
	recurring TEXT NOT NULL,
	start_ms INTEGER NOT NULL,
	end_ms INTEGER NOT NULL,
	status TEXT NOT NULL CHECK(status IN ('queued','active','queued-deleted','returned')),
	returned_ms INTEGER,
	tags TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS aws_sp_tokens(
	operation TEXT NOT NULL, token TEXT NOT NULL, fingerprint TEXT NOT NULL,
	result TEXT NOT NULL, created INTEGER NOT NULL, PRIMARY KEY(operation, token));
`

const (
	// Local bounds, the simulator's own choices unless stated otherwise.
	spMaxPlans       = 200
	spDefaultPage    = 100
	spMaxIDLength    = 128
	spMaxNamed       = 100
	spMaxTagKey      = 128
	spMaxTagValue    = 256
	spReturnDays     = 7   // user guide: purchased in the last seven days
	spReturnMonthly  = 100 // user guide: hourly commitment of $100 or less
	spReturnsPerYear = 10  // quotas page: ten returns per calendar year
	spMaxQueueYears  = 94608000 * time.Second
	spAmountDecimals = 5
	spTimeLayout     = "2006-01-02T15:04:05.000Z"
)

var (
	spPlanID      = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-5][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	spCommitment  = regexp.MustCompile(`^[0-9]{1,7}(\.[0-9]{1,5})?$`)
	spUpfrontText = regexp.MustCompile(`^[0-9]{1,12}$`)
)

var savingsPlans = &Service{
	Model: "savingsplans", Title: "AWS Savings Plans", IAMPrefix: "savingsplans", Issues: []int{102}, Global: true,
	// The resource only names the plan kind for descriptors; every operation is
	// native, so the generic console cannot list or edit plans and the
	// service panel does.
	Resources: []*Resource{
		{Kind: "savingsPlan", Shape: "SavingsPlan", ID: "uuid", ARN: "arn:{partition}:savingsplans::{account}:savingsplan/{id}",
			IDMember: "savingsPlanId", ARNMember: "savingsPlanArn", Limit: spMaxPlans, Unsearched: "kept in aws_sp_plans"},
	},
	Ops: []Op{
		{Name: "CreateSavingsPlan", Kind: Native, Handle: spHandle},
		{Name: "DeleteQueuedSavingsPlan", Kind: Native, Handle: spHandle},
		{Name: "ReturnSavingsPlan", Kind: Native, Handle: spHandle},
		{Name: "DescribeSavingsPlans", Kind: Native, Handle: spHandle},
		{Name: "DescribeSavingsPlanRates", Kind: Native, Handle: spHandle},
		{Name: "DescribeSavingsPlansOfferings", Kind: Native, Handle: spHandle},
		{Name: "DescribeSavingsPlansOfferingRates", Kind: Native, Handle: spHandle},
		{Name: "TagResource", Kind: Native, Handle: spHandle},
		{Name: "UntagResource", Kind: Native, Handle: spHandle},
		{Name: "ListTagsForResource", Kind: Native, Handle: spHandle},
	},
	Bounds: []string{
		"Savings Plans offerings and offering rates are AWS price data that no operation lets a caller author, so the simulator has none of its own: they come only from a JSON file the operator names with --savingsplans-offerings-file, and every offering and rate in it is operator-supplied synthetic data, not an AWS price. The file is validated whole at start-up (a bad file stops the start), is read once, and cannot be changed while the process runs. Without the file DescribeSavingsPlansOfferings and DescribeSavingsPlansOfferingRates return empty lists and CreateSavingsPlan with any offering ID answers ResourceNotFoundException.",
		"A purchase is a stored record: no payment, invoice, refund, billing or usage discount exists. Cost Explorer reports how much of the stored commitments the operator's synthetic hourly usage consumed (GetSavingsPlansUtilization), only when the offerings file supplies that usage; coverage reports are not available. A plan keeps a snapshot of its offering and rates, so it stays described after a restart without the file. CreateSavingsPlan without purchaseTime is active at once from the engine clock; a purchaseTime up to 94,608,000 seconds ahead queues the purchase and it becomes active when the clock reaches it, with no background process: the state is evaluated on every read. A plan is retired once its term ends. purchaseTime before the current second is refused. The states payment-pending, payment-failed and pending-return are never reported because no payment exists.",
		"DeleteQueuedSavingsPlan accepts only a plan whose purchase has not started and reports it as queued-deleted. ReturnSavingsPlan follows the user guide: the plan must be active, have an hourly commitment of 100 or less, have started within the last seven days of the same UTC calendar month, and at most ten plans can be returned per UTC calendar year (ServiceQuotaExceededException); any other refusal is ValidationException (the API reference does not say which exception each reason uses, so this is the simulator's choice). A returned plan is reported as returned at once. The limit of 100 applies to the commitment amount in either currency, although the user guide states it as $100 (CNY is not verified). Which error a missing purchaser or seller of record would raise is not simulated.",
		"CreateSavingsPlan checks commitment (0.001 to 1,000,000, at most five decimal places) and, for the Partial Upfront payment option only, requires a whole-number upfrontPaymentAmount of 50 to 99 percent of commitment times the term in hours; other payment options refuse it. The API reference does not say whether the amount is required for Partial Upfront, so the simulator requires it rather than choose a default. upfrontPaymentAmount and recurringPaymentAmount of a plan are derived from commitment and term (All Upfront pays the whole term up front, No Upfront pays the commitment hourly, Partial Upfront pays the remainder per hour) and are printed with at most five decimals; the exact AWS formatting and meaning of recurringPaymentAmount are not verified. start and end are written as UTC timestamps with milliseconds; their exact AWS format is not verified. returnableUntil is the earlier of seven days after start and the end of start's UTC month for an hourly commitment of 100 or less, otherwise start.",
		"ClientToken makes CreateSavingsPlan and ReturnSavingsPlan idempotent for 24 hours per operation: the same token with the same parameters answers the first result and a different request answers ValidationException (the pinned model has no idempotency exception). At most 10,000 tokens are kept. At most 200 plans exist per team database including queued-deleted and returned ones, which stay listed (a local limit that answers ServiceQuotaExceededException), and at most 50 tags per plan; tag keys are 1 to 128 and values at most 256 characters (local limits).",
		"DescribeSavingsPlans combines savingsPlanArns, savingsPlanIds, states and filters with AND and the values of each with OR; the AWS combination rule is not documented. Filter names region, ec2-instance-family, savings-plan-type, payment-option and term (seconds) match exactly; commitment, upfront, start and end are refused with ValidationException because their matching rules are not documented. maxResults is 1 to 1,000 and defaults to 100 (a simulator choice); a page token is bound to its operation and filters. Offering and rate listings treat maxResults 0 as the default page size and filter name productId of the rate listing is refused because the simulator holds no product identifier.",
		"The service is global with ARNs without a Region and is served at us-east-1 only: a request signed for another Region answers HTTP 400 ValidationException, whereas the AWS global endpoint most likely answers a signature error (not verified); plan state is not isolated per Region because it does not exist per Region. IAM actions are checked as the service authorization reference lists them: CreateSavingsPlan and the two offering operations on *, with savingsplans:TagResource also checked on the new plan when a purchase carries tags, and every other operation on a savingsplan resource. DescribeSavingsPlans is checked on each plan named by savingsPlanArns or savingsPlanIds (at most 100 IDs, a local limit), or on arn:aws:savingsplans::<account>:savingsplan/* when it names none (the simulator's interpretation, not verified against AWS), so a policy that allows only some plans lists only requests that name them. Condition keys (aws:RequestTag, aws:ResourceTag, aws:TagKeys) are not evaluated. A plan ID longer than 128 characters is refused with ValidationException. DeleteQueuedSavingsPlan, TagResource and UntagResource answer HTTP 200 with an empty body, as the API reference documents. An offering rate in the operator file must use the service code and unit that fit its product type (EC2: AmazonEC2 and Hrs; Fargate: AmazonECS or AmazonEKS and Hrs; Lambda: AWSLambda with Lambda-GB-Second or Request; SageMaker: AmazonSageMaker and Hrs), which the simulator derived from the user guide and the model enums. A path that names no official operation answers HTTP 404 UnknownOperationException.",
	},
}

// ---- state ----

type spPlan struct {
	seq                int64
	id                 string
	offering           SavingsPlansOffering
	commitment         string
	upfront, recurring string
	start, end         time.Time
	status             string
	returned           *time.Time
	tags               map[string]string
}

// state evaluates the stored status against the clock: a queued purchase
// starts and a term ends without any stored change.
func (p *spPlan) state(now time.Time) string {
	switch p.status {
	case "queued", "active":
		if !now.Before(p.end) {
			return "retired"
		}
		if !now.Before(p.start) {
			return "active"
		}
		return "queued"
	}
	return p.status
}

func spFormat(t time.Time) string { return t.UTC().Format(spTimeLayout) }

func spAmount(value *big.Rat) string {
	text := value.FloatString(spAmountDecimals)
	text = strings.TrimRight(text, "0")
	if strings.HasSuffix(text, ".") {
		text += "0"
	}
	return text
}

// returnableUntil is the end of the documented return window.
func (p *spPlan) returnableUntil() time.Time {
	if spDecimal(p.commitment).Cmp(big.NewRat(spReturnMonthly, 1)) > 0 {
		return p.start
	}
	limit := p.start.Add(spReturnDays * 24 * time.Hour)
	monthEnd := time.Date(p.start.Year(), p.start.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	if monthEnd.Before(limit) {
		return monthEnd
	}
	return limit
}

func (p *spPlan) view(arn string, now time.Time) map[string]any {
	o := p.offering
	out := map[string]any{
		"offeringId": o.OfferingID, "savingsPlanId": p.id, "savingsPlanArn": arn, "description": o.Description,
		"start": spFormat(p.start), "end": spFormat(p.end), "state": p.state(now),
		"savingsPlanType": o.PlanType, "paymentOption": o.PaymentOption, "productTypes": spList(o.ProductTypes),
		"currency": o.Currency, "commitment": p.commitment, "upfrontPaymentAmount": p.upfront,
		"recurringPaymentAmount": p.recurring, "termDurationInSeconds": o.DurationSeconds,
		"tags": spTags(p.tags), "returnableUntil": spFormat(p.returnableUntil()),
	}
	for _, property := range o.Properties {
		switch property.Name {
		case "region":
			out["region"] = property.Value
		case "instanceFamily":
			out["ec2InstanceFamily"] = property.Value
		}
	}
	return out
}

func spList(values []string) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}

func spTags(tags map[string]string) map[string]any {
	out := make(map[string]any, len(tags))
	for k, v := range tags {
		out[k] = v
	}
	return out
}

func spProps(properties []SavingsPlansProperty) []any {
	out := make([]any, len(properties))
	for i, p := range properties {
		out[i] = map[string]any{"name": p.Name, "value": p.Value}
	}
	return out
}

func spScan(row interface{ Scan(...any) error }) (*spPlan, error) {
	var p spPlan
	var offering, tags string
	var start, end int64
	var returned sql.NullInt64
	if err := row.Scan(&p.seq, &p.id, &offering, &p.commitment, &p.upfront, &p.recurring, &start, &end, &p.status, &returned, &tags); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(offering), &p.offering); err != nil {
		return nil, errors.New("invalid stored Savings Plan offering")
	}
	if err := json.Unmarshal([]byte(tags), &p.tags); err != nil || p.tags == nil {
		return nil, errors.New("invalid stored Savings Plan tags")
	}
	p.start, p.end = time.UnixMilli(start).UTC(), time.UnixMilli(end).UTC()
	if returned.Valid {
		t := time.UnixMilli(returned.Int64).UTC()
		p.returned = &t
	}
	return &p, nil
}

// spReader is satisfied by both a database handle and a transaction.
type spReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

const spColumns = "seq,id,offering,commitment,upfront,recurring,start_ms,end_ms,status,returned_ms,tags"

func (q *request) spFind(db spReader, id string) (*spPlan, error) {
	p, err := spScan(db.QueryRowContext(q.ctx, "SELECT "+spColumns+" FROM aws_sp_plans WHERE id=?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &fault{kind: "notfound", code: "ResourceNotFoundException", message: "The Savings Plan does not exist."}
	}
	return p, err
}

func (q *request) spPlans(db spReader) ([]*spPlan, error) {
	rows, err := db.QueryContext(q.ctx, "SELECT "+spColumns+" FROM aws_sp_plans ORDER BY seq")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*spPlan
	for rows.Next() {
		p, err := spScan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (q *request) spARN(id string) string {
	return "arn:aws:savingsplans::" + q.e.cfg.Account + ":savingsplan/" + id
}

// ---- helpers over decoded input ----

func spStrings(value any) []string {
	items, _ := value.([]any)
	out := make([]string, 0, len(items))
	for _, item := range items {
		if text, ok := item.(string); ok {
			out = append(out, text)
		}
	}
	return out
}

// spAllows treats an absent or empty list as no restriction.
func spAllows(list []string, value string) bool {
	return len(list) == 0 || slices.Contains(list, value)
}

type spFilter struct {
	name   string
	values []string
}

func spFilters(value any) ([]spFilter, error) {
	items, _ := value.([]any)
	out := make([]spFilter, 0, len(items))
	for _, item := range items {
		entry, _ := item.(map[string]any)
		name, _ := entry["name"].(string)
		values := spStrings(entry["values"])
		if name == "" || len(values) == 0 {
			return nil, invalid("Each filter needs a name and at least one value.")
		}
		out = append(out, spFilter{name, values})
	}
	return out, nil
}

func spProperty(properties []SavingsPlansProperty, name string) (string, bool) {
	for _, p := range properties {
		if p.Name == name {
			return p.Value, true
		}
	}
	return "", false
}

func spInvalid(message string) error {
	return &fault{kind: "validation", code: "ValidationException", message: message}
}

// ---- paging ----

type spItem struct {
	seq   int64
	value map[string]any
}

func (q *request) spPage(items []spItem, scope string, member string, out map[string]any) error {
	limit := int64(spDefaultPage)
	if n, ok := q.input["maxResults"].(int64); ok && n > 0 {
		limit = n
	}
	after := int64(0)
	if token, ok := q.input["nextToken"].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, "", scope); !valid {
			return spInvalid("The next token does not match this request.")
		}
	}
	page := []any{}
	next := int64(0)
	more := false
	for _, item := range items {
		if item.seq <= after {
			continue
		}
		if int64(len(page)) == limit {
			more = true
			break
		}
		page = append(page, item.value)
		next = item.seq
	}
	out[member] = page
	if more {
		out["nextToken"] = pageToken(q.op.Name, "", scope, next)
	}
	return nil
}

// ---- idempotency ----

func (q *request) spOnce(tx *sql.Tx, change func() (map[string]any, error)) (map[string]any, error) {
	token, _ := q.input["clientToken"].(string)
	digest := fingerprint(q.input, "clientToken")
	created := q.now().Unix()
	if token != "" {
		var saved, raw string
		err := tx.QueryRowContext(q.ctx, "SELECT fingerprint,result FROM aws_sp_tokens WHERE operation=? AND token=? AND created>?", q.op.Name, token, created-idempotencyLifetime).Scan(&saved, &raw)
		if err == nil {
			if saved != digest {
				return nil, spInvalid("The client token was already used with different parameters.")
			}
			var replayed map[string]any
			return replayed, json.Unmarshal([]byte(raw), &replayed)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	out, err := change()
	if err != nil || token == "" {
		return out, err
	}
	if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_sp_tokens WHERE created<=?", created-idempotencyLifetime); err != nil {
		return nil, err
	}
	var n int
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_sp_tokens").Scan(&n); err != nil {
		return nil, err
	}
	if n >= maxIdempotencyRows {
		return nil, &fault{kind: "limit", message: "The simulator client-token budget is exhausted."}
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	return out, exactlyOne(tx.ExecContext(q.ctx, "INSERT OR REPLACE INTO aws_sp_tokens VALUES(?,?,?,?,?)", q.op.Name, token, digest, string(raw), created))
}

// ---- operations ----

func spHandle(q *request) (map[string]any, error) {
	switch q.op.Name {
	case "CreateSavingsPlan":
		return q.spCreate()
	case "DescribeSavingsPlansOfferings":
		return q.spOfferings()
	case "DescribeSavingsPlansOfferingRates":
		return q.spOfferingRates()
	case "DescribeSavingsPlans":
		return q.spDescribe()
	}
	return q.spOnPlan()
}

// spTarget names the plan an operation addresses: by ARN or by plan ID.
func (q *request) spTarget() (id, arn string, err error) {
	if text, ok := q.input["resourceArn"].(string); ok {
		prefix := q.spARN("")
		id, found := strings.CutPrefix(text, prefix)
		if !found || !spPlanID.MatchString(id) {
			// An ARN of another account, Region form or shape names no plan here.
			return "", text, nil
		}
		return id, text, nil
	}
	id, _ = q.input["savingsPlanId"].(string)
	if len(id) > spMaxIDLength {
		return "", "", spInvalid(fmt.Sprintf("A Savings Plan ID is at most %d characters.", spMaxIDLength))
	}
	return id, q.spARN(id), nil
}

func (q *request) spOnPlan() (map[string]any, error) {
	id, arn, err := q.spTarget()
	if err != nil {
		return nil, err
	}
	tags, err := spTagInput(q.input)
	if err != nil {
		return nil, err
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	var out map[string]any
	if q.op.Name == "DescribeSavingsPlanRates" {
		return q.spRates(id)
	}
	err = q.commit(func(tx *sql.Tx) error {
		p, err := q.spFind(tx, id)
		if err != nil {
			return err
		}
		switch q.op.Name {
		case "ListTagsForResource":
			out = map[string]any{"tags": spTags(p.tags)}
			return nil
		case "TagResource", "UntagResource":
			return q.spRetag(tx, p, tags)
		}
		out, err = q.spOnce(tx, func() (map[string]any, error) { return q.spTransition(tx, p) })
		return err
	})
	if out == nil && err == nil {
		out = map[string]any{}
	}
	return out, err
}

// spTagInput validates the tag members of a request before authorization:
// they depend on no stored state.
func spTagInput(input map[string]any) (map[string]string, error) {
	tags := map[string]string{}
	if raw, ok := input["tags"].(map[string]any); ok {
		for key, value := range raw {
			text, _ := value.(string)
			if key == "" || len(key) > spMaxTagKey || len(text) > spMaxTagValue {
				return nil, spInvalid(fmt.Sprintf("A tag key is 1 to %d characters and a tag value at most %d.", spMaxTagKey, spMaxTagValue))
			}
			tags[key] = text
		}
	}
	return tags, nil
}

func (q *request) spRetag(tx *sql.Tx, p *spPlan, tags map[string]string) error {
	if q.op.Name == "TagResource" {
		for k, v := range tags {
			p.tags[k] = v
		}
	} else {
		for _, key := range spStrings(q.input["tagKeys"]) {
			delete(p.tags, key)
		}
	}
	if len(p.tags) > maxTagsPerResource {
		return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: fmt.Sprintf("At most %d tags are supported per Savings Plan.", maxTagsPerResource)}
	}
	raw, err := json.Marshal(p.tags)
	if err != nil {
		return err
	}
	return exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_sp_plans SET tags=? WHERE id=?", string(raw), p.id))
}

// spTransition applies DeleteQueuedSavingsPlan or ReturnSavingsPlan.
func (q *request) spTransition(tx *sql.Tx, p *spPlan) (map[string]any, error) {
	now := q.now()
	state := p.state(now)
	if q.op.Name == "DeleteQueuedSavingsPlan" {
		if state != "queued" {
			return nil, spInvalid(fmt.Sprintf("Only a queued Savings Plan can be deleted; this one is %s.", state))
		}
		return map[string]any{}, exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_sp_plans SET status='queued-deleted' WHERE id=? AND status='queued'", p.id))
	}
	switch {
	case state != "active":
		return nil, spInvalid(fmt.Sprintf("Only an active Savings Plan can be returned; this one is %s.", state))
	case spDecimal(p.commitment).Cmp(big.NewRat(spReturnMonthly, 1)) > 0:
		return nil, spInvalid(fmt.Sprintf("A Savings Plan with an hourly commitment above %d cannot be returned.", spReturnMonthly))
	case now.Sub(p.start) > spReturnDays*24*time.Hour || p.start.Year() != now.Year() || p.start.Month() != now.Month():
		return nil, spInvalid("A Savings Plan can be returned only within seven days of its start and in the same UTC calendar month.")
	}
	yearStart := time.Date(now.Year(), 1, 1, 0, 0, 0, 0, time.UTC)
	var returned int
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_sp_plans WHERE status='returned' AND returned_ms>=?", yearStart.UnixMilli()).Scan(&returned); err != nil {
		return nil, err
	}
	if returned >= spReturnsPerYear {
		return nil, &fault{kind: "limit", code: "ServiceQuotaExceededException", message: fmt.Sprintf("At most %d Savings Plans can be returned per calendar year.", spReturnsPerYear)}
	}
	err := exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_sp_plans SET status='returned', returned_ms=? WHERE id=? AND status IN ('queued','active')", now.UnixMilli(), p.id))
	return map[string]any{"savingsPlanId": p.id}, err
}

func (q *request) spCreate() (map[string]any, error) {
	commitmentText, _ := q.input["commitment"].(string)
	if !spCommitment.MatchString(commitmentText) {
		return nil, spInvalid("commitment must be a decimal with at most five decimal places.")
	}
	commitment := spDecimal(commitmentText)
	if commitment.Cmp(big.NewRat(1, 1000)) < 0 || commitment.Cmp(big.NewRat(1000000, 1)) > 0 {
		return nil, spInvalid("commitment must be between 0.001 and 1 million.")
	}
	upfrontText, hasUpfront := q.input["upfrontPaymentAmount"].(string)
	if hasUpfront && !spUpfrontText.MatchString(upfrontText) {
		return nil, spInvalid("upfrontPaymentAmount must be a whole number.")
	}
	tags, err := spTagInput(q.input)
	if err != nil {
		return nil, err
	}
	if len(tags) > maxTagsPerResource {
		return nil, &fault{kind: "limit", code: "ServiceQuotaExceededException", message: fmt.Sprintf("At most %d tags are supported per Savings Plan.", maxTagsPerResource)}
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	id, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	// The service authorization reference lists TagResource for a tagged
	// purchase, on the plan the request creates (or, for a replayed client
	// token, on the plan the first request created). The authorizer cannot run
	// in the write transaction, so the token is read before it to pick the ARN
	// and again inside it to decide. When the two disagree (the token expired,
	// or another request stored it, in between), nothing is written and the
	// plan the transaction would answer is authorized instead.
	for attempt := 0; ; attempt++ {
		authorized := ""
		if len(tags) > 0 {
			authorized = id
			if replayed := q.spReplayedID(); replayed != "" {
				authorized = replayed
			}
			if err := q.authorizeAction("savingsplans:TagResource", q.spARN(authorized)); err != nil {
				return nil, err
			}
		}
		var out map[string]any
		err = q.commit(func(tx *sql.Tx) error {
			var err error
			out, err = q.spOnce(tx, func() (map[string]any, error) {
				return q.spInsert(tx, id, commitment, commitmentText, upfrontText, hasUpfront, tags)
			})
			if err == nil && authorized != "" && out["savingsPlanId"] != authorized {
				return errSPTokenMoved
			}
			return err
		})
		if !errors.Is(err, errSPTokenMoved) {
			return out, err
		}
		if attempt == 2 {
			return nil, &fault{kind: "internal", message: "The client token changed while the purchase was authorized; retry the request."}
		}
	}
}

// errSPTokenMoved rolls back a tagged purchase whose client token answers a
// different plan in the write transaction than the one authorized before it.
var errSPTokenMoved = errors.New("savings plans client token moved during authorization")

// spReplayedID is the plan an earlier request with the same client token and
// parameters created, or "" when there is none.
func (q *request) spReplayedID() string {
	token, _ := q.input["clientToken"].(string)
	if token == "" {
		return ""
	}
	var saved, raw string
	err := q.e.store.db.QueryRowContext(q.ctx, "SELECT fingerprint,result FROM aws_sp_tokens WHERE operation=? AND token=? AND created>?",
		q.op.Name, token, q.now().Unix()-idempotencyLifetime).Scan(&saved, &raw)
	var result struct {
		ID string `json:"savingsPlanId"`
	}
	if err != nil || saved != fingerprint(q.input, "clientToken") || json.Unmarshal([]byte(raw), &result) != nil {
		return ""
	}
	return result.ID
}

func (q *request) spInsert(tx *sql.Tx, id string, commitment *big.Rat, commitmentText, upfrontText string, hasUpfront bool, tags map[string]string) (map[string]any, error) {
	offeringID, _ := q.input["savingsPlanOfferingId"].(string)
	var offering *SavingsPlansOffering
	if q.e.spCatalog != nil {
		for i := range q.e.spCatalog.Offerings {
			if q.e.spCatalog.Offerings[i].OfferingID == offeringID {
				offering = &q.e.spCatalog.Offerings[i]
			}
		}
	}
	if offering == nil {
		return nil, &fault{kind: "notfound", code: "ResourceNotFoundException", message: "The Savings Plans offering does not exist in this simulator."}
	}
	now := q.now().Truncate(time.Second)
	start := now
	status := "active"
	if purchase, ok := q.input["purchaseTime"].(time.Time); ok {
		purchase = purchase.UTC()
		switch {
		case purchase.Truncate(time.Second).Before(now):
			return nil, spInvalid("purchaseTime must not be in the past.")
		case purchase.Sub(now) > spMaxQueueYears:
			return nil, spInvalid("A purchase can be queued at most three years (94,608,000 seconds) ahead.")
		case purchase.Truncate(time.Second).After(now):
			start, status = purchase.Truncate(time.Second), "queued"
		}
	}
	hours := big.NewRat(offering.DurationSeconds, 3600)
	total := new(big.Rat).Mul(commitment, hours)
	var upfront, recurring *big.Rat
	switch offering.PaymentOption {
	case "All Upfront":
		upfront, recurring = total, new(big.Rat)
	case "No Upfront":
		upfront, recurring = new(big.Rat), commitment
	default:
		if !hasUpfront {
			return nil, spInvalid("upfrontPaymentAmount is required for the Partial Upfront payment option.")
		}
		upfront = spDecimal(upfrontText)
		low, high := new(big.Rat).Mul(total, big.NewRat(50, 100)), new(big.Rat).Mul(total, big.NewRat(99, 100))
		if upfront.Cmp(low) < 0 || upfront.Cmp(high) > 0 {
			return nil, spInvalid("upfrontPaymentAmount must be between 50 and 99 percent of the total value of the Savings Plan.")
		}
		recurring = new(big.Rat).Quo(new(big.Rat).Sub(total, upfront), hours)
	}
	if hasUpfront && offering.PaymentOption != "Partial Upfront" {
		return nil, spInvalid("upfrontPaymentAmount is supported only for the Partial Upfront payment option.")
	}
	var count int
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_sp_plans").Scan(&count); err != nil {
		return nil, err
	}
	if count >= spMaxPlans {
		return nil, &fault{kind: "limit", code: "ServiceQuotaExceededException", message: fmt.Sprintf("At most %d Savings Plans are supported by this simulator.", spMaxPlans)}
	}
	snapshot, err := json.Marshal(offering)
	if err != nil {
		return nil, err
	}
	rawTags, err := json.Marshal(tags)
	if err != nil {
		return nil, err
	}
	end := start.Add(time.Duration(offering.DurationSeconds) * time.Second)
	err = exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_sp_plans(id,offering,commitment,upfront,recurring,start_ms,end_ms,status,tags) VALUES(?,?,?,?,?,?,?,?,?)",
		id, string(snapshot), spAmount(commitment), spAmount(upfront), spAmount(recurring), start.UnixMilli(), end.UnixMilli(), status, string(rawTags)))
	return map[string]any{"savingsPlanId": id}, err
}

// spAuthorizeDescribe evaluates DescribeSavingsPlans on the savingsplan
// resource type, as the service authorization reference lists it. A request
// that names plans (by ARN or ID) is checked on each named plan; one that names
// none is checked on every plan, arn:...:savingsplan/*; that target is the
// simulator's interpretation and is not verified against AWS.
func (q *request) spAuthorizeDescribe(arns, ids []string) error {
	targets := append([]string{}, arns...)
	for _, id := range ids {
		targets = append(targets, q.spARN(id))
	}
	if len(targets) == 0 {
		targets = []string{q.spARN("*")}
	}
	for _, target := range targets {
		if err := q.authorize(target); err != nil {
			return err
		}
	}
	return nil
}

func (q *request) spDescribe() (map[string]any, error) {
	arns, ids := spStrings(q.input["savingsPlanArns"]), spStrings(q.input["savingsPlanIds"])
	if len(ids) > spMaxNamed {
		return nil, spInvalid(fmt.Sprintf("At most %d plan IDs can be named in one request.", spMaxNamed))
	}
	for _, id := range ids {
		if len(id) > spMaxIDLength {
			return nil, spInvalid(fmt.Sprintf("A Savings Plan ID is at most %d characters.", spMaxIDLength))
		}
	}
	if err := q.spAuthorizeDescribe(arns, ids); err != nil {
		return nil, err
	}
	filters, err := spFilters(q.input["filters"])
	if err != nil {
		return nil, err
	}
	for _, f := range filters {
		switch f.name {
		case "region", "ec2-instance-family", "savings-plan-type", "payment-option", "term":
		default:
			return nil, spInvalid(fmt.Sprintf("The simulator does not support the %s filter: its matching rule is not documented.", f.name))
		}
	}
	states := spStrings(q.input["states"])
	var wanted []string
	for _, arn := range arns {
		id, found := strings.CutPrefix(arn, q.spARN(""))
		if !found {
			id = ""
		}
		wanted = append(wanted, id)
	}
	plans, err := q.spPlans(q.e.store.db)
	if err != nil {
		return nil, err
	}
	now := q.now()
	items := []spItem{}
	for _, p := range plans {
		if len(arns) > 0 && !slices.Contains(wanted, p.id) || !spAllows(ids, p.id) || !spAllows(states, p.state(now)) {
			continue
		}
		view := p.view(q.spARN(p.id), now)
		match := true
		for _, f := range filters {
			var value string
			switch f.name {
			case "region":
				value, _ = view["region"].(string)
			case "ec2-instance-family":
				value, _ = view["ec2InstanceFamily"].(string)
			case "savings-plan-type":
				value = p.offering.PlanType
			case "payment-option":
				value = p.offering.PaymentOption
			case "term":
				value = strconv.FormatInt(p.offering.DurationSeconds, 10)
			}
			match = match && slices.Contains(f.values, value)
		}
		if match {
			items = append(items, spItem{p.seq, view})
		}
	}
	out := map[string]any{}
	return out, q.spPage(items, fingerprint(q.input, "nextToken", "maxResults"), "savingsPlans", out)
}

func (q *request) spRates(id string) (map[string]any, error) {
	filters, err := spFilters(q.input["filters"])
	if err != nil {
		return nil, err
	}
	p, err := q.spFind(q.e.store.db, id)
	if err != nil {
		return nil, err
	}
	items := []spItem{}
	for i, rate := range p.offering.Rates {
		match := true
		for _, f := range filters {
			var value string
			switch f.name {
			case "productType":
				value = rate.ProductType
			case "serviceCode":
				value = rate.ServiceCode
			case "usageType":
				value = rate.UsageType
			case "operation":
				value = rate.Operation
			default:
				value, _ = spProperty(rate.Properties, f.name)
			}
			match = match && slices.Contains(f.values, value)
		}
		if match {
			items = append(items, spItem{int64(i + 1), map[string]any{
				"rate": rate.Rate, "currency": p.offering.Currency, "unit": rate.Unit, "productType": rate.ProductType,
				"serviceCode": rate.ServiceCode, "usageType": rate.UsageType, "operation": rate.Operation, "properties": spProps(rate.Properties)}})
		}
	}
	out := map[string]any{"savingsPlanId": p.id}
	return out, q.spPage(items, fingerprint(q.input, "nextToken", "maxResults"), "searchResults", out)
}

func (q *request) spOfferings() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	filters, err := spFilters(q.input["filters"])
	if err != nil {
		return nil, err
	}
	for _, f := range filters {
		if f.name != "region" && f.name != "instanceFamily" {
			return nil, spInvalid("An offering filter name is region or instanceFamily.")
		}
	}
	var durations []string
	for _, d := range spInts(q.input["durations"]) {
		durations = append(durations, strconv.FormatInt(d, 10))
	}
	product, _ := q.input["productType"].(string)
	items := []spItem{}
	if q.e.spCatalog != nil {
		for i, o := range q.e.spCatalog.Offerings {
			ok := spAllows(spStrings(q.input["offeringIds"]), o.OfferingID) &&
				spAllows(spStrings(q.input["paymentOptions"]), o.PaymentOption) &&
				spAllows(spStrings(q.input["planTypes"]), o.PlanType) &&
				spAllows(durations, strconv.FormatInt(o.DurationSeconds, 10)) &&
				spAllows(spStrings(q.input["currencies"]), o.Currency) &&
				spAllows(spStrings(q.input["descriptions"]), o.Description) &&
				spAllows(spStrings(q.input["serviceCodes"]), o.ServiceCode) &&
				spAllows(spStrings(q.input["usageTypes"]), o.UsageType) &&
				spAllows(spStrings(q.input["operations"]), o.Operation) &&
				(product == "" || slices.Contains(o.ProductTypes, product))
			for _, f := range filters {
				value, _ := spProperty(o.Properties, f.name)
				ok = ok && slices.Contains(f.values, value)
			}
			if ok {
				items = append(items, spItem{int64(i + 1), spOfferingView(o)})
			}
		}
	}
	out := map[string]any{}
	return out, q.spPage(items, fingerprint(q.input, "nextToken", "maxResults")+q.e.spDigest, "searchResults", out)
}

func spOfferingView(o SavingsPlansOffering) map[string]any {
	return map[string]any{"offeringId": o.OfferingID, "productTypes": spList(o.ProductTypes), "planType": o.PlanType,
		"description": o.Description, "paymentOption": o.PaymentOption, "durationSeconds": o.DurationSeconds,
		"currency": o.Currency, "serviceCode": o.ServiceCode, "usageType": o.UsageType, "operation": o.Operation,
		"properties": spProps(o.Properties)}
}

func spInts(value any) []int64 {
	items, _ := value.([]any)
	out := make([]int64, 0, len(items))
	for _, item := range items {
		if n, ok := item.(int64); ok {
			out = append(out, n)
		}
	}
	return out
}

func (q *request) spOfferingRates() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	filters, err := spFilters(q.input["filters"])
	if err != nil {
		return nil, err
	}
	for _, f := range filters {
		if f.name == "productId" {
			return nil, spInvalid("The simulator holds no product identifier, so the productId filter is not supported.")
		}
	}
	items := []spItem{}
	seq := int64(0)
	if q.e.spCatalog != nil {
		for _, o := range q.e.spCatalog.Offerings {
			for _, r := range o.Rates {
				seq++
				ok := spAllows(spStrings(q.input["savingsPlanOfferingIds"]), o.OfferingID) &&
					spAllows(spStrings(q.input["savingsPlanPaymentOptions"]), o.PaymentOption) &&
					spAllows(spStrings(q.input["savingsPlanTypes"]), o.PlanType) &&
					spAllows(spStrings(q.input["products"]), r.ProductType) &&
					spAllows(spStrings(q.input["serviceCodes"]), r.ServiceCode) &&
					spAllows(spStrings(q.input["usageTypes"]), r.UsageType) &&
					spAllows(spStrings(q.input["operations"]), r.Operation)
				for _, f := range filters {
					value, found := spProperty(r.Properties, f.name)
					if !found {
						value, _ = spProperty(o.Properties, f.name)
					}
					ok = ok && slices.Contains(f.values, value)
				}
				if ok {
					items = append(items, spItem{seq, map[string]any{
						"savingsPlanOffering": map[string]any{"offeringId": o.OfferingID, "paymentOption": o.PaymentOption, "planType": o.PlanType,
							"durationSeconds": o.DurationSeconds, "currency": o.Currency, "planDescription": o.Description},
						"rate": r.Rate, "unit": r.Unit, "productType": r.ProductType, "serviceCode": r.ServiceCode,
						"usageType": r.UsageType, "operation": r.Operation, "properties": spProps(r.Properties)}})
				}
			}
		}
	}
	out := map[string]any{}
	return out, q.spPage(items, fingerprint(q.input, "nextToken", "maxResults")+q.e.spDigest, "searchResults", out)
}

// initSavingsPlans creates the service tables and keeps the validated
// operator catalog for reads. It writes no row.
func (e *Engine) initSavingsPlans() error {
	if e.cfg.SavingsPlans != nil {
		if err := e.cfg.SavingsPlans.validate(); err != nil {
			return fmt.Errorf("Savings Plans offerings: %w", err)
		}
		raw, err := json.Marshal(e.cfg.SavingsPlans)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(raw)
		e.spCatalog, e.spDigest = e.cfg.SavingsPlans, hex.EncodeToString(sum[:8])
	}
	_, err := e.store.db.Exec(spSchema)
	return err
}
