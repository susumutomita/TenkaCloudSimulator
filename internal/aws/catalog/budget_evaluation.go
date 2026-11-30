package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/billingusage"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// Children and history belong to the budget creation sequence. Deleting the
// native budget also deletes its runtime state, including on a same-name retry.
const budgetSchema = `CREATE TABLE IF NOT EXISTS aws_budget_runtime(
 budget_arn TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 budget_seq INTEGER NOT NULL, document TEXT NOT NULL)`

type budgetNotification struct {
	Rule        map[string]any
	Subscribers []map[string]any
	Alarm       bool
	SentPeriod  string
}
type budgetAction struct {
	Detail          map[string]any
	Identity        BudgetTargetIdentity
	History         []map[string]any
	TriggeredPeriod string
}
type BudgetTargetIdentity struct{ ExecutionRoleID, TargetRoleID, PolicyID string }
type BudgetNotice struct {
	ID           int64          `json:"id"`
	Period       string         `json:"period"`
	At           string         `json:"at"`
	Bytes        int64          `json:"bytes"`
	Notification map[string]any `json:"notification"`
	Recipients   []string       `json:"recipients"`
	ActionID     string         `json:"actionId,omitempty"`
}
type budgetRuntime struct {
	Notifications []budgetNotification
	Actions       []budgetAction
	Notices       []BudgetNotice
	NextEvent     int64
	Period        string
	Bytes         int64
}

func loadBudgetRuntime(tx *sql.Tx, r row) (budgetRuntime, error) {
	var state budgetRuntime
	var generation int64
	var raw string
	err := tx.QueryRow("SELECT budget_seq,document FROM aws_budget_runtime WHERE budget_arn=?", r.ARN).Scan(&generation, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	if generation != r.Seq {
		return state, errors.New("budget runtime belongs to a different generation")
	}
	if err := json.Unmarshal([]byte(raw), &state); err != nil {
		return state, err
	}
	return state, nil
}
func saveBudgetRuntime(tx *sql.Tx, r row, state budgetRuntime) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if len(raw) > 1<<20 {
		return Failure("CreationLimitExceededException", "Local budget records exceed the per-budget storage limit.")
	}
	return exactlyOne(tx.Exec(`INSERT INTO aws_budget_runtime(budget_arn,budget_seq,document) VALUES(?,?,?)
ON CONFLICT(budget_arn) DO UPDATE SET document=excluded.document WHERE budget_seq=excluded.budget_seq`, r.ARN, r.Seq, string(raw)))
}
func budgetInvalid(message string) error { return Failure("InvalidParameterException", message) }
func budgetNumber(v any) (*big.Rat, bool) {
	raw := fmt.Sprint(v)
	if len(raw) > 32 {
		return nil, false
	}
	// Limit the exponent before allocating a rational from untrusted decimal text.
	if _, exp, found := strings.Cut(strings.ToLower(raw), "e"); found {
		n, err := strconv.Atoi(exp)
		if err != nil || n < -300 || n > 300 {
			return nil, false
		}
	}
	if _, err := strconv.ParseFloat(raw, 64); err != nil {
		return nil, false
	}
	n, ok := new(big.Rat).SetString(raw)
	return n, ok && n.Sign() >= 0
}
func budgetEligible(doc map[string]any) bool {
	limit, _ := doc["BudgetLimit"].(map[string]any)
	if doc["BudgetType"] != "USAGE" || doc["TimeUnit"] != "MONTHLY" || limit["Unit"] != billingusage.Unit {
		return false
	}
	for _, k := range []string{"PlannedBudgetLimits", "CostTypes", "Metrics", "FilterExpression", "AutoAdjustData", "BillingViewArn"} {
		if _, present := doc[k]; present {
			return false
		}
	}
	filters, _ := doc["CostFilters"].(map[string]any)
	for k, values := range filters {
		vs, _ := values.([]any)
		if len(vs) == 0 {
			return false
		}
		switch k {
		case "UsageType":
			if len(vs) != 1 || vs[0] != billingusage.UsageType {
				return false
			}
		case "Service":
			if len(vs) != 1 || vs[0] != "Amazon Simple Storage Service" {
				return false
			}
		case "Region":
		default:
			return false
		}
	}
	return true
}
func (q *request) budgetGrant(action, arn string) error {
	if q.budgetPolicy == nil {
		return errors.New("budget operation requires a caller policy snapshot")
	}
	return q.checkDecision(q.budgetPolicy(action, arn))
}
func (q *request) evaluateBudget(tx *sql.Tx, r *row) error {
	if q.op.Name == "UpdateBudget" {
		if errors.Is(q.budgetOwnerError, sql.ErrNoRows) || q.budgetOwnerError == nil && r.Seq != q.budgetOwner.Seq {
			return Failure("NotFoundException", "The originally selected budget does not exist.")
		}
		if q.budgetOwnerError != nil {
			return q.budgetOwnerError
		}
	}
	state, err := loadBudgetRuntime(tx, *r)
	if err != nil {
		return err
	}
	inline, _ := q.input["NotificationsWithSubscribers"].([]any)
	eligible := budgetEligible(r.Document)
	if !eligible {
		if len(inline)+len(state.Notifications)+len(state.Actions) > 0 {
			return budgetInvalid("Notifications and actions require a current monthly native S3 usage budget in Bytes.")
		}
		delete(r.Document, "CalculatedSpend")
		return nil
	}
	now := q.now().UTC()
	if p, _ := r.Document["TimePeriod"].(map[string]any); p != nil {
		for key, raw := range p {
			t, err := time.Parse(time.RFC3339Nano, dataText(raw))
			if err != nil {
				return budgetInvalid("Invalid stored budget time period.")
			}
			if key == "Start" && now.Before(t) || key == "End" && !now.Before(t) {
				return budgetInvalid("The observation must fall in the budget time period.")
			}
		}
	}
	limit, _ := r.Document["BudgetLimit"].(map[string]any)
	max, ok := budgetNumber(limit["Amount"])
	if !ok || max.Sign() <= 0 {
		return budgetInvalid("A positive fixed budget amount in Bytes is required.")
	}
	if err := q.budgetGrant("s3:ListAllMyBuckets", "*"); err != nil {
		return err
	}
	usage, err := billingusage.Measure(q.ctx, tx, "")
	if err != nil {
		return err
	}
	filters, _ := r.Document["CostFilters"].(map[string]any)
	regions, _ := filters["Region"].([]any)
	var total int64
	for _, b := range usage {
		if len(regions) > 0 && !slices.Contains(regions, any(b.Region)) {
			continue
		}
		if err := q.budgetGrant("s3:ListBucket", "arn:aws:s3:::"+b.Bucket); err != nil {
			return err
		}
		total += b.Bytes
	}
	state.Bytes, state.Period = total, now.Format("2006-01")
	for _, item := range inline {
		cfg, _ := item.(map[string]any)
		if err := state.addNotification(cfg["Notification"], cfg["Subscribers"]); err != nil {
			return err
		}
	}
	r.Document["CalculatedSpend"] = map[string]any{"ActualSpend": map[string]any{"Amount": strconv.FormatInt(total, 10), "Unit": billingusage.Unit}}
	if err := q.refreshBudgetRules(tx, &state, max, now); err != nil {
		return err
	}
	return saveBudgetRuntime(tx, *r, state)
}
func matchesBudgetThreshold(actual int64, limit *big.Rat, rule map[string]any) (bool, error) {
	threshold, ok := budgetNumber(rule["Threshold"])
	if !ok {
		return false, budgetInvalid("Invalid budget notification threshold.")
	}
	if rule["ThresholdType"] == "PERCENTAGE" {
		threshold.Mul(threshold, limit)
		threshold.Quo(threshold, big.NewRat(100, 1))
	}
	cmp := big.NewRat(actual, 1).Cmp(threshold)
	switch rule["ComparisonOperator"] {
	case "GREATER_THAN":
		return cmp > 0, nil
	case "LESS_THAN":
		return cmp < 0, nil
	case "EQUAL_TO":
		return cmp == 0, nil
	}
	return false, budgetInvalid("An explicit threshold comparison is required.")
}
func (s *budgetRuntime) notice(rule map[string]any, subscribers []map[string]any, actionID string, now time.Time) {
	s.NextEvent++
	notice := BudgetNotice{ID: s.NextEvent, Period: s.Period, At: now.Format(time.RFC3339Nano), Bytes: s.Bytes, Notification: rule, ActionID: actionID}
	for _, subscriber := range subscribers {
		notice.Recipients = append(notice.Recipients, dataText(subscriber["Address"]))
	}
	s.Notices = append(s.Notices, notice)
	if len(s.Notices) > 100 {
		s.Notices = s.Notices[len(s.Notices)-100:]
	}
}
func (q *request) refreshBudgetRules(tx *sql.Tx, s *budgetRuntime, limit *big.Rat, now time.Time) error {
	for i := range s.Notifications {
		n := &s.Notifications[i]
		alarm, err := matchesBudgetThreshold(s.Bytes, limit, n.Rule)
		if err != nil {
			return err
		}
		n.Alarm = alarm
		if alarm && n.SentPeriod != s.Period {
			s.notice(n.Rule, n.Subscribers, "", now)
			n.SentPeriod = s.Period
		}
	}
	return q.refreshBudgetActions(tx, s, limit, now)
}

// BudgetNotices reads the simulator's local receipt log under the same
// budget-scoped policy as the native DescribeNotificationsForBudget operation.
func (e *Engine) BudgetNotices(ctx context.Context, principal, name string) ([]BudgetNotice, error) {
	if name == "" || len(name) > 100 || strings.ContainsAny(name, ":\\") || strings.Contains(name, "/action/") {
		return nil, core.Fail("InvalidParameterException", "Invalid budget name.")
	}
	arn := "arn:aws:budgets::" + e.cfg.Account + ":budget/" + name
	decision, err := e.cfg.Authorize(ctx, principal, "budgets:ViewBudget", arn)
	if err != nil {
		return nil, err
	}
	if decision != "allowed" {
		return nil, core.Fail("AccessDeniedException", "Budget notification access is denied.")
	}
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	r, err := findARN(tx, "budgets", arn)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, core.Fail("NotFoundException", "The budget does not exist.")
	}
	if err != nil {
		return nil, err
	}
	s, err := loadBudgetRuntime(tx, r)
	if err != nil {
		return nil, err
	}
	if s.Notices == nil {
		s.Notices = []BudgetNotice{}
	}
	return s.Notices, nil
}
