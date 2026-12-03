package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"
)

// The foreign keys bind customer-owned resources to their actual persisted ARN.
// Counts change with memberships in the same SQLite transaction, including a
// plan deletion that cascades through its rules.
const conductorPricingSchema = `CREATE TABLE IF NOT EXISTS aws_conductor_plan_rules (
 plan TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 rule TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE RESTRICT,
 PRIMARY KEY(plan, rule));
CREATE INDEX IF NOT EXISTS aws_conductor_rule_plans ON aws_conductor_plan_rules(rule,plan);
CREATE TRIGGER IF NOT EXISTS aws_conductor_attach AFTER INSERT ON aws_conductor_plan_rules BEGIN
 UPDATE aws_catalog_resources SET generation=generation+1,
 document=json_set(document,'$.Size',(SELECT count(*) FROM aws_conductor_plan_rules WHERE plan=NEW.plan)) WHERE arn=NEW.plan;
 UPDATE aws_catalog_resources SET generation=generation+1,
 document=json_set(document,'$.AssociatedPricingPlanCount',(SELECT count(*) FROM aws_conductor_plan_rules WHERE rule=NEW.rule)) WHERE arn=NEW.rule;
END;
CREATE TRIGGER IF NOT EXISTS aws_conductor_detach AFTER DELETE ON aws_conductor_plan_rules BEGIN
 UPDATE aws_catalog_resources SET generation=generation+1,
 document=json_set(document,'$.Size',(SELECT count(*) FROM aws_conductor_plan_rules WHERE plan=OLD.plan)) WHERE arn=OLD.plan;
 UPDATE aws_catalog_resources SET generation=generation+1,
 document=json_set(document,'$.AssociatedPricingPlanCount',(SELECT count(*) FROM aws_conductor_plan_rules WHERE rule=OLD.rule)) WHERE arn=OLD.rule;
END;`

// Plan ARNs survive renames. Keep the unique-name index and the official
// response document current in the same transaction as the generation CAS.
// Each check runs after all catalog, token, membership and trigger writes in
// the same transaction. SQLite can accept a statement whose triggers suppress
// or reverse its effect.
type conductorCheck func(*sql.Tx) error

var errConductorPublication = errors.New("Billing Conductor did not persist the requested change")

func (q *request) expectConductor(query string, args ...any) {
	q.conductorChecks = append(q.conductorChecks, func(tx *sql.Tx) error {
		var ok bool
		if err := tx.QueryRowContext(q.ctx, query, args...).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return errConductorPublication
		}
		return nil
	})
}

func (q *request) expectConductorRow(want row, generation int64) {
	// SQLite's json_set can reorder object keys. Compare both documents
	// after the ordinary catalog decoder and canonical JSON encoder.
	want.Document = maps.Clone(want.Document)
	want.Tags = maps.Clone(want.Tags)
	q.conductorChecks = append(q.conductorChecks, func(tx *sql.Tx) error {
		actual, err := findARN(tx, want.Service, want.ARN)
		if errors.Is(err, sql.ErrNoRows) {
			return errConductorPublication
		}
		if err != nil {
			return err
		}
		doc, tags, err := encodeRow(actual)
		if err != nil {
			return err
		}
		wantDoc, wantTags, err := encodeRow(want)
		if err != nil {
			return err
		}
		if actual.Region != want.Region || actual.Kind != want.Kind || actual.Parent != want.Parent || actual.ID != want.ID ||
			actual.Name != want.Name || actual.Seq != want.Seq || actual.Generation != generation || doc != wantDoc || tags != wantTags {
			return errConductorPublication
		}
		return nil
	})
}

const conductorPlansForRule = "SELECT plan FROM aws_conductor_plan_rules WHERE rule=? ORDER BY plan"
const conductorRulesForPlan = "SELECT rule FROM aws_conductor_plan_rules WHERE plan=? ORDER BY rule"

func (q *request) conductorEdges(tx *sql.Tx, query, arn string) ([]string, error) {
	rows, err := tx.QueryContext(q.ctx, query, arn)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var edges []string
	for rows.Next() {
		var edge string
		if err := rows.Scan(&edge); err != nil {
			return nil, err
		}
		edges = append(edges, edge)
	}
	return edges, rows.Err()
}

func (q *request) expectConductorEdges(tx *sql.Tx, query, arn string, changes map[string]bool, add bool) (int, error) {
	current, err := q.conductorEdges(tx, query, arn)
	if err != nil {
		return 0, err
	}
	expected := make([]string, 0, len(current)+len(changes))
	for _, edge := range current {
		if add || !changes[edge] {
			expected = append(expected, edge)
		}
	}
	if add {
		for edge := range changes {
			expected = append(expected, edge)
		}
		slices.Sort(expected)
	}
	q.conductorChecks = append(q.conductorChecks, func(tx *sql.Tx) error {
		actual, err := q.conductorEdges(tx, query, arn)
		if err != nil {
			return err
		}
		if !slices.Equal(actual, expected) {
			return errConductorPublication
		}
		return nil
	})
	return len(expected), nil
}

func (q *request) expectConductorRuleCount(tx *sql.Tx, rule row, plan string, add bool) error {
	count, err := q.expectConductorEdges(tx, conductorPlansForRule, rule.ARN, map[string]bool{plan: true}, add)
	if err != nil {
		return err
	}
	rule.Document = maps.Clone(rule.Document)
	rule.Document["AssociatedPricingPlanCount"] = count
	q.expectConductorRow(rule, rule.Generation+1)
	return nil
}

func (q *request) checkConductorDelete(tx *sql.Tx, r row) error {
	q.expectConductor("SELECT NOT EXISTS(SELECT 1 FROM aws_catalog_resources WHERE service=? AND (arn=? OR seq=?))", r.Service, r.ARN, r.Seq)
	switch r.Kind {
	case "billingGroup":
		q.expectConductor(`SELECT NOT EXISTS(SELECT 1 FROM aws_conductor_groups WHERE arn=?) AND
            NOT EXISTS(SELECT 1 FROM aws_conductor_accounts WHERE group_arn=?) AND
            NOT EXISTS(SELECT 1 FROM aws_conductor_charges WHERE group_arn=?)`, r.ARN, r.ARN, r.ARN)
	case "customLineItem":
		q.expectConductor("SELECT NOT EXISTS(SELECT 1 FROM aws_conductor_charges WHERE arn=?)", r.ARN)
	case "pricingRule":
		q.expectConductor("SELECT NOT EXISTS(SELECT 1 FROM aws_conductor_plan_rules WHERE rule=?)", r.ARN)
	case "pricingPlan":
		q.expectConductor("SELECT NOT EXISTS(SELECT 1 FROM aws_conductor_plan_rules WHERE plan=?)", r.ARN)
		rows, err := tx.QueryContext(q.ctx, "SELECT rule FROM aws_conductor_plan_rules WHERE plan=?", r.ARN)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var arn string
			if err := rows.Scan(&arn); err != nil {
				return err
			}
			rule, err := q.conductorResource(tx, "pricingRule", arn)
			if err != nil {
				return err
			}
			if err := q.expectConductorRuleCount(tx, rule, r.ARN, false); err != nil {
				return err
			}
		}
		return rows.Err()
	}
	return nil
}

func (q *request) updateConductorPlanName(tx *sql.Tx, r row) error {
	name := dataText(r.Document["Name"])
	if name == r.Name {
		return nil
	}
	exists, err := nameTaken(tx, r.Service, r.Region, r.Kind, r.Parent, name)
	if err != nil {
		return err
	}
	if exists {
		return Failure("ConflictException", "A pricing plan already has that name.")
	}
	return exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_catalog_resources SET name=? WHERE arn=? AND seq=? AND generation=?", name, r.ARN, r.Seq, r.Generation))
}

func conductorRuleDeletable(tx querier, r row) error {
	var linked bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM aws_conductor_plan_rules WHERE rule=?)", r.ARN).Scan(&linked); err != nil {
		return err
	}
	if linked {
		return Failure("ConflictException", "Remove the pricing rule from its pricing plans before deleting it.")
	}
	return nil
}

// The official ARN shape also accepts the ten-character short ID. An ARN from
// another account must never be reinterpreted as an identifier in this store.
func (q *request) conductorARN(kind, identifier string) string {
	if strings.HasPrefix(identifier, "arn:") {
		return identifier
	}
	res := q.b.spec.resource(kind)
	return q.formatARN(res, identifier, identifier, nil)
}

func (q *request) authorizeConductorRules(planArn string) error {
	rules, _ := q.input["PricingRuleArns"].([]any)
	if q.e.cfg.AuthorizeSnapshot == nil {
		return errors.New("pricing plan mutation requires a caller policy snapshot")
	}
	decide, err := q.e.cfg.AuthorizeSnapshot(q.ctx, q.principal)
	if err != nil {
		return err
	}
	action := "billingconductor:" + q.op.Name
	if planArn == "" && len(rules) == 0 {
		planArn = "*"
	}
	if planArn != "" {
		if err := q.checkDecision(decide(action, planArn)); err != nil {
			return err
		}
	}
	for _, value := range rules {
		arn := q.conductorARN("pricingRule", dataText(value))
		if err := q.checkDecision(decide(action, arn)); err != nil {
			return err
		}
	}
	return nil
}

func (q *request) conductorResource(tx *sql.Tx, kind, arn string) (row, error) {
	resource, err := findARN(tx, "billingconductor", arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (resource.Kind != kind || resource.Region != q.region) {
		return row{}, conductorMissingOrConflict("ResourceNotFoundException", "The specified customer pricing resource does not exist.", kind, arn)
	}
	return resource, err
}

func (q *request) changeConductorRules(tx *sql.Tx, plan row, adding bool) error {
	input, _ := q.input["PricingRuleArns"].([]any)
	if len(input) == 0 {
		return nil
	}
	var count int
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_conductor_plan_rules WHERE plan=?", plan.ARN).Scan(&count); err != nil {
		return err
	}
	seen := make(map[string]bool, len(input))
	for _, value := range input {
		arn := q.conductorARN("pricingRule", dataText(value))
		if seen[arn] {
			return Failure("ValidationException", "Supply each pricing rule only once.")
		}
		seen[arn] = true
		rule, err := q.conductorResource(tx, "pricingRule", arn)
		if err != nil {
			return err
		}
		var exists bool
		if err := tx.QueryRowContext(q.ctx, "SELECT EXISTS(SELECT 1 FROM aws_conductor_plan_rules WHERE plan=? AND rule=?)", plan.ARN, arn).Scan(&exists); err != nil {
			return err
		}
		if err := q.expectConductorRuleCount(tx, rule, plan.ARN, adding); err != nil {
			return err
		}
		if adding == exists {
			return conductorMissingOrConflict("ConflictException", "The association does not have the required starting state.", "pricingRule", arn)
		}
	}
	if adding && len(input)+count > 30 {
		return Failure("ServiceLimitExceededException", "A local plan can contain up to 30 customer pricing rules.")
	}
	targetSize, err := q.expectConductorEdges(tx, conductorRulesForPlan, plan.ARN, seen, adding)
	if err != nil {
		return err
	}
	for _, value := range input {
		arn := q.conductorARN("pricingRule", dataText(value))
		statement := "DELETE FROM aws_conductor_plan_rules WHERE plan=? AND rule=?"
		if adding {
			statement = "INSERT INTO aws_conductor_plan_rules(plan,rule) VALUES(?,?)"
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, statement, plan.ARN, arn)); err != nil {
			return err
		}
	}
	now := q.now().Unix()
	plan.Document = maps.Clone(plan.Document)
	plan.Document["Size"] = targetSize
	plan.Document["LastModifiedTime"] = now
	q.expectConductorRow(plan, max(int64(1), plan.Generation)+int64(len(input)))
	return exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_catalog_resources SET document=json_set(document,'$.LastModifiedTime',?) WHERE arn=? AND seq=?", now, plan.ARN, plan.Seq))
}

func (q *request) currentConductorMonth(now time.Time) (string, error) {
	period := now.Format("2006-01")
	if requested, ok := q.input["BillingPeriod"]; ok && requested != period {
		return "", Failure("ValidationException", "Only the current UTC billing period has a local pricing configuration.")
	}
	return period, nil
}

func (q *request) listConductorPlans() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	period, err := q.currentConductorMonth(q.now())
	if err != nil {
		return nil, err
	}
	if _, ok := q.input["Filters"]; ok {
		return nil, Failure("ValidationException", "Pricing plan list filters are unavailable.")
	}
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		records, err := list(tx, "billingconductor", q.region, "pricingPlan", "")
		if err != nil {
			return err
		}
		plans := make([]any, 0, len(records))
		for _, r := range records {
			plans = append(plans, r.Document)
		}
		out, err = q.conductorPage(period, "plans", "PricingPlans", plans)
		return err
	})
	return out, err
}

func (q *request) conductorMembership() (map[string]any, error) {
	kind := "pricingPlan"
	if q.op.Name == "ListPricingPlansAssociatedWithPricingRule" {
		kind = "pricingRule"
	}
	arn := q.conductorARN(kind, dataText(q.input[q.op.Lookup]))
	write := q.op.Name == "AssociatePricingRules" || q.op.Name == "DisassociatePricingRules"
	if write {
		if err := q.authorizeConductorRules(arn); err != nil {
			return nil, err
		}
	} else if err := q.authorize(arn); err != nil {
		return nil, err
	}

	period, err := q.currentConductorMonth(q.now())
	if err != nil {
		return nil, err
	}
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		owner, err := q.conductorResource(tx, kind, arn)
		if err != nil {
			return err
		}
		if write {
			out = map[string]any{"Arn": owner.ARN}
			return q.changeConductorRules(tx, owner, q.op.Name == "AssociatePricingRules")
		}
		column, statement := "PricingRuleArns", "SELECT rule FROM aws_conductor_plan_rules WHERE plan=? ORDER BY rule"
		if kind == "pricingRule" {
			column, statement = "PricingPlanArns", "SELECT plan FROM aws_conductor_plan_rules WHERE rule=? ORDER BY plan"
		}
		rows, err := tx.QueryContext(q.ctx, statement, arn)
		if err != nil {
			return err
		}
		defer rows.Close()
		items := []any{}
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				return err
			}
			items = append(items, name)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		out, err = q.conductorPage(period, owner.ARN, column, items)
		if err == nil {
			out[q.op.Lookup] = owner.ARN
		}
		return err
	})
	return out, err
}

func (q *request) conductorPage(period, owner, member string, items []any) (map[string]any, error) {
	scope := fingerprint(map[string]any{"owner": owner, "period": period, "items": items, "principal": q.principal})
	start := int64(0)
	if token, ok := q.input["NextToken"].(string); ok && token != "" {
		var valid bool
		start, valid = pageAfter(token, q.op.Name, q.region, scope)
		if !valid || start < 0 || start > int64(len(items)) {
			return nil, Failure("ValidationException", "Invalid token for this current pricing result.")
		}
	}
	limit := int64(100)
	if value, ok := q.input["MaxResults"].(int64); ok {
		limit = value
	}
	stop := min(start+limit, int64(len(items)))
	out := map[string]any{member: slices.Clone(items[start:stop])}
	if _, exists := q.b.model.shape(q.official.Output).Members["BillingPeriod"]; exists {
		out["BillingPeriod"] = period
	}
	if stop < int64(len(items)) {
		out["NextToken"] = pageToken(q.op.Name, q.region, scope, stop)
	}
	return out, nil
}

// Attach the failed dependency to its own error. In a multi-rule request
// this can differ from the plan addressed by the caller.
type conductorReferenceError struct {
	cause    *fault
	kind, id string
}

func (e *conductorReferenceError) Error() string { return e.cause.Error() }
func (e *conductorReferenceError) Unwrap() error { return e.cause }
func conductorMissingOrConflict(code, message, kind, id string) error {
	return &conductorReferenceError{cause: &fault{kind: "validation", code: code, message: message}, kind: kind, id: id}
}

// The three modeled exceptions below require structured members in addition
// to Message. Emit only request identifiers or an already authorized reference.
func (q *request) writeConductorFault(err error) bool {
	var failure *fault
	if !errors.As(err, &failure) {
		return false
	}
	code, status := q.b.errorCode(q.op.Name, failure.kind)
	if failure.code != "" && slices.Contains(q.official.Errors, failure.code) {
		code = failure.code
		status = q.b.status(code, failure.kind)
	}
	body := map[string]string{"Message": failure.message}
	switch code {
	case "ConflictException", "ResourceNotFoundException":
		kind, id := q.op.Resource, dataText(q.input[q.op.Lookup])
		var ref *conductorReferenceError
		if errors.As(err, &ref) {
			kind, id = ref.kind, ref.id
		} else if id == "" {
			// Names are unique per resource kind for create operations.
			id = dataText(q.input["Name"])
		}
		if kind == "" {
			// The three tag operations take a full resource ARN.
			for _, res := range q.b.spec.Resources {
				if strings.Contains(id, ":"+strings.ToLower(res.Kind)+"/") {
					kind = res.Kind
					break
				}
			}
		}
		if kind == "" || id == "" {
			return false
		}
		body["ResourceId"] = id
		body["ResourceType"] = kind
	case "ServiceLimitExceededException":
		body["ServiceCode"] = "billingconductor"
		body["LimitCode"] = "local-" + q.op.Resource + "-count"
		if failure.code == code {
			body["LimitCode"] = "local-pricing-rules-per-plan"
		}
	default:
		return false
	}
	q.w.Header().Set("Content-Type", contentType(q.b.model))
	q.w.Header().Set("X-Amzn-ErrorType", code)
	q.w.WriteHeader(status)
	_ = json.NewEncoder(q.w).Encode(body)
	return true
}
