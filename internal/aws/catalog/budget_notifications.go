package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net/mail"
	"slices"
	"strings"
)

// The state is provider-generated in Describe responses. Accept a returned
// Notification as an identifier, without letting a caller set its state.
func budgetRule(value any) (map[string]any, error) {
	r, _ := value.(map[string]any)
	if r["NotificationType"] != "ACTUAL" {
		return nil, budgetInvalid("Only actual measured usage is available.")
	}
	comp := dataText(r["ComparisonOperator"])
	if !slices.Contains([]string{"GREATER_THAN", "LESS_THAN", "EQUAL_TO"}, comp) {
		return nil, budgetInvalid("Invalid threshold comparison.")
	}
	typ := dataText(r["ThresholdType"])
	if typ == "" {
		typ = "PERCENTAGE"
	}
	if typ != "PERCENTAGE" && typ != "ABSOLUTE_VALUE" {
		return nil, budgetInvalid("Unknown threshold type.")
	}
	n, ok := budgetNumber(r["Threshold"])
	if !ok || n.Sign() < 0 {
		return nil, budgetInvalid("Invalid threshold amount.")
	}
	return map[string]any{"NotificationType": "ACTUAL", "ComparisonOperator": comp, "ThresholdType": typ, "Threshold": r["Threshold"]}, nil
}
func budgetSubscriber(v any) (map[string]any, error) {
	m, _ := v.(map[string]any)
	address := dataText(m["Address"])
	parsed, err := mail.ParseAddress(address)
	if m["SubscriptionType"] != "EMAIL" || err != nil || parsed.Address != address || !strings.HasSuffix(strings.ToLower(address), ".test") || strings.ContainsAny(address, "\r\n") {
		return nil, budgetInvalid("Use a local .test email address for a notification recipient.")
	}
	return map[string]any{"SubscriptionType": "EMAIL", "Address": address}, nil
}
func subscriberIndex(subs []map[string]any, address string) int {
	return slices.IndexFunc(subs, func(s map[string]any) bool { return strings.EqualFold(dataText(s["Address"]), address) })
}
func budgetSubscriberList(v any) ([]map[string]any, error) {
	raw, _ := v.([]any)
	if len(raw) < 1 || len(raw) > 10 {
		return nil, budgetInvalid("Use one to ten local email subscribers.")
	}
	result := []map[string]any{}
	for _, r := range raw {
		m, err := budgetSubscriber(r)
		if err != nil {
			return nil, err
		}
		if subscriberIndex(result, dataText(m["Address"])) >= 0 {
			return nil, Failure("DuplicateRecordException", "The subscriber already exists.")
		}
		result = append(result, m)
	}
	return result, nil
}
func sameBudgetRule(a, b map[string]any) bool {
	n, ok := budgetNumber(a["Threshold"])
	other, valid := budgetNumber(b["Threshold"])
	return ok && valid && n.Cmp(other) == 0 && a["ThresholdType"] == b["ThresholdType"] && a["ComparisonOperator"] == b["ComparisonOperator"] && a["NotificationType"] == b["NotificationType"]
}
func (s *budgetRuntime) ruleIndex(rule map[string]any) int {
	return slices.IndexFunc(s.Notifications, func(n budgetNotification) bool { return sameBudgetRule(n.Rule, rule) })
}
func (s *budgetRuntime) addNotification(value, recipients any) error {
	r, err := budgetRule(value)
	if err != nil {
		return err
	}
	list, err := budgetSubscriberList(recipients)
	if err != nil {
		return err
	}
	if s.ruleIndex(r) >= 0 {
		return Failure("DuplicateRecordException", "The threshold already exists.")
	}
	if len(s.Notifications) >= 5 {
		return Failure("CreationLimitExceededException", "At most five thresholds are supported per budget.")
	}
	s.Notifications = append(s.Notifications, budgetNotification{Rule: r, Subscribers: list})
	return nil
}
func (q *request) budgetOperation() (map[string]any, error) {
	name := dataText(q.input["BudgetName"])
	arn := q.formatARN(q.resource(), name, name, nil)
	op := q.op.Name
	id := dataText(q.input["ActionId"])
	target := arn
	if op == "CreateBudgetAction" {
		var err error
		id, err = newID("uuid", "")
		if err != nil {
			return nil, err
		}
	}
	if id != "" {
		target = arn + "/action/" + id
	}
	observed, observedErr := q.budgetOwner, q.budgetOwnerError
	if err := q.authorize(target); err != nil {
		return nil, err
	}
	if errors.Is(observedErr, sql.ErrNoRows) {
		return nil, Failure("NotFoundException", "The budget does not exist.")
	}
	if observedErr != nil {
		return nil, observedErr
	}
	var result map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		b, err := findARN(tx, "budgets", arn)
		if errors.Is(err, sql.ErrNoRows) {
			return Failure("NotFoundException", "The budget does not exist.")
		}
		if err != nil {
			return err
		}
		if b.Seq != observed.Seq {
			return Failure("NotFoundException", "The observed budget was replaced.")
		}
		state, err := loadBudgetRuntime(tx, b)
		if err != nil {
			return err
		}
		if strings.Contains(op, "Action") {
			result, err = q.changeBudgetAction(tx, b, &state, id)
		} else {
			result, err = q.changeBudgetNotification(b, &state)
		}
		if err != nil || strings.HasPrefix(op, "Describe") {
			return err
		}
		if !budgetEligible(b.Document) || state.Period == "" {
			return budgetInvalid("Measure a current monthly USAGE budget in Bytes before configuring its thresholds.")
		}
		// Adding or modifying a threshold evaluates against the last observation.
		// A new month requires a fresh native UpdateBudget measurement.
		if state.Period == q.now().Format("2006-01") {
			limit, _ := b.Document["BudgetLimit"].(map[string]any)
			n, valid := budgetNumber(limit["Amount"])
			if !valid {
				return errors.New("invalid stored budget limit")
			}
			if err := q.refreshBudgetRules(tx, &state, n, q.now()); err != nil {
				return err
			}
		}
		return saveBudgetRuntime(tx, b, state)
	})
	return result, err
}
func (q *request) budgetPage(b row, group, key string, entries []map[string]any) (map[string]any, error) {
	scope := fmt.Sprintf("%s/%d/%s/%s", b.ARN, b.Seq, group, fingerprint(map[string]any{"entries": entries}))
	start := int64(0)
	if token := dataText(q.input["NextToken"]); token != "" {
		var ok bool
		start, ok = pageAfter(token, q.op.Name, q.region, scope)
		if !ok || start > int64(len(entries)) {
			return nil, Failure("InvalidNextTokenException", "The page token does not match this budget result.")
		}
	}
	limit := int64(100)
	if amount, ok := q.input["MaxResults"].(int64); ok {
		limit = amount
	}
	stop := min(start+limit, int64(len(entries)))
	out := map[string]any{key: entries[start:stop]}
	if stop < int64(len(entries)) {
		out["NextToken"] = pageToken(q.op.Name, q.region, scope, stop)
	}
	return out, nil
}
func (q *request) changeBudgetNotification(b row, s *budgetRuntime) (map[string]any, error) {
	empty := map[string]any{}
	name := q.op.Name
	switch name {
	case "CreateNotification":
		return empty, s.addNotification(q.input["Notification"], q.input["Subscribers"])
	case "DescribeNotificationsForBudget":
		items := []map[string]any{}
		for _, n := range s.Notifications {
			r := maps.Clone(n.Rule)
			r["NotificationState"] = "OK"
			if n.Alarm {
				r["NotificationState"] = "ALARM"
			}
			items = append(items, r)
		}
		return q.budgetPage(b, "thresholds", "Notifications", items)
	}
	input := "Notification"
	if name == "UpdateNotification" {
		input = "OldNotification"
	}
	rule, err := budgetRule(q.input[input])
	if err != nil {
		return nil, err
	}
	i := s.ruleIndex(rule)
	if i < 0 {
		return nil, Failure("NotFoundException", "The budget notification does not exist.")
	}
	n := &s.Notifications[i]
	switch name {
	case "UpdateNotification":
		replacement, err := budgetRule(q.input["NewNotification"])
		if err != nil {
			return nil, err
		}
		existing := s.ruleIndex(replacement)
		if existing >= 0 && existing != i {
			return nil, Failure("DuplicateRecordException", "The new threshold already exists.")
		}
		if existing != i {
			n.Rule = replacement
			n.SentPeriod = ""
		}
	case "DeleteNotification":
		s.Notifications = slices.Delete(s.Notifications, i, i+1)
	case "DescribeSubscribersForNotification":
		return q.budgetPage(b, fingerprint(n.Rule), "Subscribers", n.Subscribers)
	case "CreateSubscriber", "UpdateSubscriber", "DeleteSubscriber":
		oldKey := "Subscriber"
		if name == "UpdateSubscriber" {
			oldKey = "OldSubscriber"
		}
		sub, err := budgetSubscriber(q.input[oldKey])
		if err != nil {
			return nil, err
		}
		idx := subscriberIndex(n.Subscribers, dataText(sub["Address"]))
		if name == "CreateSubscriber" {
			if idx >= 0 {
				return nil, Failure("DuplicateRecordException", "The subscriber already exists.")
			}
			if len(n.Subscribers) >= 10 {
				return nil, Failure("CreationLimitExceededException", "A notification can have at most ten email subscribers.")
			}
			n.Subscribers = append(n.Subscribers, sub)
			return empty, nil
		}
		if idx < 0 {
			return nil, Failure("NotFoundException", "The subscriber does not exist.")
		}
		if name == "DeleteSubscriber" {
			if len(n.Subscribers) == 1 {
				return nil, budgetInvalid("Delete the notification to remove its final subscriber.")
			}
			n.Subscribers = slices.Delete(n.Subscribers, idx, idx+1)
			return empty, nil
		}
		replacement, err := budgetSubscriber(q.input["NewSubscriber"])
		if err != nil {
			return nil, err
		}
		existing := subscriberIndex(n.Subscribers, dataText(replacement["Address"]))
		if existing >= 0 && existing != idx {
			return nil, Failure("DuplicateRecordException", "The new subscriber already exists.")
		}
		n.Subscribers[idx] = replacement
	default:
		return nil, errors.New("unknown budget notification operation")
	}
	return empty, nil
}
