package catalog

import (
	"database/sql"
	"errors"
	"maps"
	"math/big"
	"slices"
	"strings"
	"time"
)

func (q *request) budgetActionIdentity(tx *sql.Tx, d map[string]any) (BudgetTargetIdentity, error) {
	var none BudgetTargetIdentity
	if d["ApprovalModel"] != "MANUAL" || d["NotificationType"] != "ACTUAL" || d["ActionType"] != "APPLY_IAM_POLICY" {
		return none, budgetInvalid("Only manual, actual IAM policy proposals are available for local review.")
	}
	def, _ := d["Definition"].(map[string]any)
	iam, _ := def["IamActionDefinition"].(map[string]any)
	roles, _ := iam["Roles"].([]any)
	groups, _ := iam["Groups"].([]any)
	users, _ := iam["Users"].([]any)
	if len(def) != 1 || len(roles) != 1 || len(groups)+len(users) != 0 {
		return none, budgetInvalid("Select one local target role and a customer-managed policy.")
	}
	execution := dataText(d["ExecutionRoleArn"])
	if q.e.cfg.BudgetActionTargets == nil {
		return none, budgetInvalid("The local IAM proposal target resolver is unavailable.")
	}
	return q.e.cfg.BudgetActionTargets(q.ctx, tx, execution, dataText(roles[0]), dataText(iam["PolicyArn"]))
}
func budgetActionRule(d map[string]any) (map[string]any, error) {
	v, _ := d["ActionThreshold"].(map[string]any)
	return budgetRule(map[string]any{"NotificationType": d["NotificationType"], "ThresholdType": v["ActionThresholdType"], "Threshold": v["ActionThresholdValue"], "ComparisonOperator": "GREATER_THAN"})
}
func budgetHistory(a *budgetAction, event, message string, at time.Time) {
	// The outer action fields are immutable snapshots for each history entry.
	snapshot := maps.Clone(a.Detail)
	a.History = append(a.History, map[string]any{"Timestamp": float64(at.UnixMilli()) / 1000, "Status": snapshot["Status"], "EventType": event, "ActionHistoryDetails": map[string]any{"Message": message, "Action": snapshot}})
	if len(a.History) > 100 {
		a.History = a.History[len(a.History)-100:]
	}
}
func (q *request) refreshBudgetActions(tx *sql.Tx, s *budgetRuntime, limit *big.Rat, now time.Time) error {
	for i := range s.Actions {
		a := &s.Actions[i]
		if a.Detail["Status"] == "PENDING" && a.TriggeredPeriod != s.Period {
			a.Detail["Status"] = "STANDBY"
			budgetHistory(a, "SYSTEM", "The previous local budget period ended.", now)
		}
		if a.Detail["Status"] != "STANDBY" || a.TriggeredPeriod == s.Period {
			continue
		}
		rule, err := budgetActionRule(a.Detail)
		if err != nil {
			return err
		}
		cross, err := matchesBudgetThreshold(s.Bytes, limit, rule)
		if err != nil {
			return err
		}
		if !cross {
			continue
		}
		ownership, err := q.budgetActionIdentity(tx, a.Detail)
		if err != nil {
			return err
		}
		if ownership != a.Identity {
			return budgetInvalid("The proposed IAM resources were replaced. Review the saved action before evaluating it.")
		}
		list, err := budgetSubscriberList(a.Detail["Subscribers"])
		if err != nil {
			return err
		}
		a.Detail["Status"] = "PENDING"
		a.TriggeredPeriod = s.Period
		budgetHistory(a, "SYSTEM", "Actual local S3 usage exceeded the proposal threshold. Manual review is pending.", now)
		s.notice(rule, list, dataText(a.Detail["ActionId"]), now)
	}
	return nil
}
func (q *request) changeBudgetAction(tx *sql.Tx, b row, s *budgetRuntime, id string) (map[string]any, error) {
	out := map[string]any{"AccountId": q.e.cfg.Account, "BudgetName": b.Name}
	switch q.op.Name {
	case "DescribeBudgetActionsForBudget":
		items := []map[string]any{}
		for _, a := range s.Actions {
			items = append(items, a.Detail)
		}
		return q.budgetPage(b, "actions", "Actions", items)
	case "CreateBudgetAction":
		if len(s.Actions) >= 10 {
			return nil, Failure("CreationLimitExceededException", "A budget can have at most ten local proposals.")
		}
		if tags, _ := q.input["ResourceTags"].([]any); len(tags) > 0 {
			return nil, budgetInvalid("Tags on local budget action proposals are unavailable.")
		}
		d := maps.Clone(q.input)
		delete(d, "AccountId")
		delete(d, "ResourceTags")
		d["ActionId"], d["Status"] = id, "STANDBY"
		if _, err := budgetActionRule(d); err != nil {
			return nil, err
		}
		if _, err := budgetSubscriberList(d["Subscribers"]); err != nil {
			return nil, err
		}
		if err := q.budgetGrant("iam:PassRole", dataText(d["ExecutionRoleArn"])); err != nil {
			return nil, err
		}
		identity, err := q.budgetActionIdentity(tx, d)
		if err != nil {
			return nil, err
		}
		a := budgetAction{Detail: d, Identity: identity}
		budgetHistory(&a, "CREATE_ACTION", "A local manual proposal was created.", q.now())
		s.Actions = append(s.Actions, a)
		out["ActionId"] = id
		return out, nil
	}
	i := slices.IndexFunc(s.Actions, func(a budgetAction) bool { return a.Detail["ActionId"] == id })
	if i < 0 {
		return nil, Failure("NotFoundException", "The budget action does not exist.")
	}
	a := &s.Actions[i]
	switch q.op.Name {
	case "DescribeBudgetAction":
		out["Action"] = a.Detail
	case "DeleteBudgetAction":
		out["Action"] = a.Detail
		s.Actions = slices.Delete(s.Actions, i, i+1)
	case "UpdateBudgetAction":
		d := maps.Clone(a.Detail)
		for _, k := range []string{"NotificationType", "ActionThreshold", "Definition", "ExecutionRoleArn", "ApprovalModel", "Subscribers"} {
			if v, ok := q.input[k]; ok {
				d[k] = v
			}
		}
		if _, err := budgetActionRule(d); err != nil {
			return nil, err
		}
		if _, err := budgetSubscriberList(d["Subscribers"]); err != nil {
			return nil, err
		}
		if err := q.budgetGrant("iam:PassRole", dataText(d["ExecutionRoleArn"])); err != nil {
			return nil, err
		}
		identity, err := q.budgetActionIdentity(tx, d)
		if err != nil {
			return nil, err
		}
		if identity != a.Identity {
			return nil, budgetInvalid("Create a new proposal to refer to other IAM resource generations.")
		}
		out["OldAction"] = maps.Clone(a.Detail)
		a.Detail = d
		budgetHistory(a, "UPDATE_ACTION", "The manual proposal was updated.", q.now())
		out["NewAction"] = a.Detail
	case "DescribeBudgetActionHistories":
		period, _ := q.input["TimePeriod"].(map[string]any)
		start, _ := period["Start"].(time.Time)
		end, _ := period["End"].(time.Time)
		if !start.IsZero() && !end.IsZero() && !end.After(start) {
			return nil, budgetInvalid("The history end time must follow its start.")
		}
		items := []map[string]any{}
		for i := len(a.History) - 1; i >= 0; i-- {
			item := a.History[i]
			numeric, ok := item["Timestamp"].(float64)
			if !ok {
				return nil, errors.New("invalid stored action history timestamp")
			}
			at := time.UnixMilli(int64(numeric * 1000))
			if (!start.IsZero() && at.Before(start)) || (!end.IsZero() && !at.Before(end)) {
				continue
			}
			items = append(items, item)
		}
		return q.budgetPage(b, id+strings.Join([]string{start.String(), end.String()}, "/"), "ActionHistories", items)
	default:
		return nil, errors.New("unknown budget proposal operation")
	}
	return out, nil
}
