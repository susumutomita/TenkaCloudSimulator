package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
)

// A scaling policy is a stored record of its group. Only simple and step
// scaling policies exist: they are the two types ExecutePolicy can run from
// its own input, without a CloudWatch metric or alarm. Nothing invokes a
// policy but ExecutePolicy.
var (
	asgPolicyTypes     = []string{"SimpleScaling", "StepScaling", "TargetTrackingScaling", "PredictiveScaling"}
	asgAdjustmentTypes = []string{"ChangeInCapacity", "ExactCapacity", "PercentChangeInCapacity"}
	asgAggregations    = []string{"Minimum", "Maximum", "Average"}
	// asgPolicyStored are the policy members stored as the caller gave them.
	asgPolicyStored = []string{"AdjustmentType", "MinAdjustmentMagnitude", "ScalingAdjustment", "Cooldown", "MetricAggregationType", "StepAdjustments", "EstimatedInstanceWarmup", "Enabled"}
)

// asgStep is one step adjustment; a nil bound is the documented infinity.
type asgStep struct {
	Lower, Upper *float64
	Adjustment   int64
}

func asgBound(value any) (*float64, error) {
	switch v := value.(type) {
	case nil:
		return nil, nil
	case float64:
		return &v, nil
	case json.Number:
		f, err := v.Float64()
		return &f, err
	}
	return nil, errors.New("stored step bound is not a number")
}

// asgSteps reads step adjustments from a request or a stored document, sorted
// by lower bound with the null lower bound (negative infinity) first.
func asgSteps(value any) ([]asgStep, error) {
	items, ok := value.([]any)
	if !ok {
		return nil, errors.New("stored step adjustments are missing")
	}
	steps := make([]asgStep, 0, len(items))
	for _, item := range items {
		object, ok := item.(map[string]any)
		if !ok {
			return nil, errors.New("stored step adjustment is not an object")
		}
		var step asgStep
		var err error
		if step.Lower, err = asgBound(object["MetricIntervalLowerBound"]); err != nil {
			return nil, err
		}
		if step.Upper, err = asgBound(object["MetricIntervalUpperBound"]); err != nil {
			return nil, err
		}
		if step.Adjustment, err = asgNumber(object, "ScalingAdjustment"); err != nil {
			return nil, err
		}
		steps = append(steps, step)
	}
	sort.SliceStable(steps, func(i, j int) bool {
		a, b := steps[i].Lower, steps[j].Lower
		return a == nil && b != nil || a != nil && b != nil && *a < *b
	})
	return steps, nil
}

// asgStepRules applies the documented rules for the step adjustments of one
// step scaling policy.
func asgStepRules(steps []asgStep) error {
	for i, step := range steps {
		if step.Lower == nil && step.Upper == nil {
			return asgInvalid("The upper and lower bound can't be null in the same step adjustment.")
		}
		if step.Lower != nil && step.Upper != nil && *step.Upper <= *step.Lower {
			return asgInvalid("The upper bound of a step adjustment must be greater than its lower bound.")
		}
		if i == 0 {
			continue
		}
		previous := steps[i-1]
		if step.Lower == nil {
			return asgInvalid("At most one step adjustment can have a null lower bound.")
		}
		if previous.Upper == nil {
			return asgInvalid("At most one step adjustment can have a null upper bound, and the ranges of step adjustments can't overlap.")
		}
		if *previous.Upper != *step.Lower {
			return asgInvalid("The ranges of step adjustments can't overlap or have a gap.")
		}
	}
	first, last := steps[0], steps[len(steps)-1]
	for _, step := range steps {
		if step.Lower != nil && *step.Lower < 0 && first.Lower != nil {
			return asgInvalid("If one step adjustment has a negative lower bound, there must be a step adjustment with a null lower bound.")
		}
		if step.Upper != nil && *step.Upper > 0 && last.Upper != nil {
			return asgInvalid("If one step adjustment has a positive upper bound, there must be a step adjustment with a null upper bound.")
		}
	}
	return nil
}

// asgAdjustment checks one ScalingAdjustment: it fits the model's 32-bit
// integer, and for exact capacity it is not negative, as documented.
func asgAdjustment(kind string, n int64) error {
	if n < -math.MaxInt32 || n > math.MaxInt32 {
		return asgInvalid("ScalingAdjustment must be from %d to %d.", -math.MaxInt32, math.MaxInt32)
	}
	if kind == "ExactCapacity" && n < 0 {
		return asgInvalid("For ExactCapacity, ScalingAdjustment must be a non-negative value.")
	}
	return nil
}

func asgPutPolicy(input map[string]any) error {
	kind, given := input["PolicyType"].(string)
	if !given {
		kind = "SimpleScaling"
	}
	if !slices.Contains(asgPolicyTypes, kind) {
		return asgInvalid("PolicyType must be one of %s.", strings.Join(asgPolicyTypes, ", "))
	}
	if kind != "SimpleScaling" && kind != "StepScaling" {
		return asgInvalid("%s policies are not supported by the simulator: it has no CloudWatch metric, alarm or forecast to scale on.", kind)
	}
	if err := asgRefused("PutScalingPolicy", input, []string{"TargetTrackingConfiguration", "PredictiveScalingConfiguration", "MinAdjustmentStep"}); err != nil {
		return err
	}
	if name, _ := input["PolicyName"].(string); strings.HasPrefix(name, "arn:") {
		return asgInvalid("PolicyName must not start with arn: in the simulator, which tells policy names from policy ARNs by that prefix.")
	}
	adjustment, ok := input["AdjustmentType"].(string)
	if !ok {
		return asgInvalid("AdjustmentType is required if the policy type is StepScaling or SimpleScaling.")
	}
	if !slices.Contains(asgAdjustmentTypes, adjustment) {
		return asgInvalid("AdjustmentType must be one of %s.", strings.Join(asgAdjustmentTypes, ", "))
	}
	if err := asgRange(input, "MinAdjustmentMagnitude", 0); err != nil {
		return err
	}
	// Members documented as "Valid only if" or "Not used with any other"
	// policy type are refused for the other type instead of being dropped.
	if kind == "SimpleScaling" {
		for _, member := range []string{"StepAdjustments", "MetricAggregationType", "EstimatedInstanceWarmup"} {
			if _, ok := input[member]; ok {
				return asgInvalid("%s is not valid for a SimpleScaling policy.", member)
			}
		}
		n, ok := input["ScalingAdjustment"].(int64)
		if !ok {
			return asgInvalid("ScalingAdjustment is required if the policy type is SimpleScaling.")
		}
		if err := asgRange(input, "Cooldown", 0); err != nil {
			return err
		}
		return asgAdjustment(adjustment, n)
	}
	for _, member := range []string{"ScalingAdjustment", "Cooldown"} {
		if _, ok := input[member]; ok {
			return asgInvalid("%s is not valid for a StepScaling policy.", member)
		}
	}
	if aggregation, ok := input["MetricAggregationType"].(string); ok && !slices.Contains(asgAggregations, aggregation) {
		return asgInvalid("MetricAggregationType must be one of %s.", strings.Join(asgAggregations, ", "))
	}
	if err := asgRange(input, "EstimatedInstanceWarmup", 0); err != nil {
		return err
	}
	items, _ := input["StepAdjustments"].([]any)
	if len(items) == 0 {
		return asgInvalid("StepAdjustments is required if the policy type is StepScaling.")
	}
	if len(items) > asgMaxSteps {
		return &fault{kind: "limit", code: "LimitExceededFault", message: fmt.Sprintf("A step scaling policy has at most %d step adjustments.", asgMaxSteps)}
	}
	steps, err := asgSteps(items)
	if err != nil {
		return err
	}
	for _, step := range steps {
		if err := asgAdjustment(adjustment, step.Adjustment); err != nil {
			return err
		}
	}
	return asgStepRules(steps)
}

func asgDescribePolicies(input map[string]any) error {
	if _, err := asgPageSize(input); err != nil {
		return err
	}
	if names, _ := input["PolicyNames"].([]any); len(names) > 50 {
		return asgInvalid("At most 50 policy names may be specified.")
	}
	kinds, _ := input["PolicyTypes"].([]any)
	for _, kind := range kinds {
		if name, _ := kind.(string); !slices.Contains(asgPolicyTypes, name) {
			return asgInvalid("PolicyTypes accepts %s.", strings.Join(asgPolicyTypes, ", "))
		}
	}
	return nil
}

func (q *request) asgPolicyARN(id, group, name string) string {
	return "arn:aws:autoscaling:" + q.region + ":" + q.e.cfg.Account + ":scalingPolicy:" + id + ":autoScalingGroupName/" + group + ":policyName/" + name
}

func (q *request) asgPutScalingPolicy() (map[string]any, error) {
	groupName, _ := q.input["AutoScalingGroupName"].(string)
	name, _ := q.input["PolicyName"].(string)
	authorized, err := q.asgAuthorized(groupName)
	if err != nil {
		return nil, err
	}
	kind, given := q.input["PolicyType"].(string)
	if !given {
		kind = "SimpleScaling"
	}
	var arn string
	err = q.commit(func(tx *sql.Tx) error {
		group, _, err := q.asgCurrent(tx, authorized)
		if err != nil {
			return err
		}
		document := map[string]any{"AutoScalingGroupName": groupName, "PolicyName": name, "PolicyType": kind, "Enabled": true}
		if kind == "StepScaling" {
			// "If the aggregation type is null, the value is treated as Average."
			document["MetricAggregationType"] = "Average"
		}
		for _, member := range asgPolicyStored {
			if value, ok := q.input[member]; ok {
				document[member] = stored(value)
			}
		}
		existing, err := findBy(tx, "autoscaling", q.region, asgPolicyKind, group.ID, name, "name")
		if err == nil {
			// An update replaces the whole configuration and keeps the ARN.
			arn = existing.ARN
			document["PolicyARN"] = arn
			existing.Document = document
			return updateRow(tx, existing)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		count, err := countKind(tx, "autoscaling", q.region, asgPolicyKind, group.ID)
		if err != nil {
			return err
		}
		if count >= asgMaxPolicies {
			return &fault{kind: "limit", code: "LimitExceededFault", message: fmt.Sprintf("An Auto Scaling group has at most %d scaling policies.", asgMaxPolicies)}
		}
		id, err := newID("uuid", "")
		if err != nil {
			return err
		}
		arn = q.asgPolicyARN(id, groupName, name)
		document["PolicyARN"] = arn
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		return insertRow(tx, row{Service: "autoscaling", Region: q.region, Kind: asgPolicyKind, Parent: group.ID, ID: id, Name: name, ARN: arn, Document: document, Tags: map[string]string{}, Seq: seq})
	})
	if err != nil {
		return nil, err
	}
	return q.asgProject(map[string]any{"PolicyARN": arn, "Alarms": []any{}})
}

// asgPolicies lists the policies of this Region, oldest first, optionally of
// one group.
func (q *request) asgPolicies(db querier, group string) ([]row, error) {
	clause, args := "", []any{q.region}
	if group != "" {
		clause, args = " AND json_extract(document,'$.AutoScalingGroupName')=?", append(args, group)
	}
	rows, err := db.Query("SELECT "+columns+" FROM aws_catalog_resources WHERE service='autoscaling' AND region=? AND kind='"+asgPolicyKind+"'"+clause+" ORDER BY seq", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []row{}
	for rows.Next() {
		r, err := scanRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (q *request) asgDescribePolicies() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	after, err := q.asgToken()
	if err != nil {
		return nil, err
	}
	limit, _ := asgPageSize(q.input)
	group, _ := q.input["AutoScalingGroupName"].(string)
	rows, err := q.asgPolicies(q.readStore(), group)
	if err != nil {
		return nil, err
	}
	want := func(member string) (map[string]bool, bool) {
		set := map[string]bool{}
		items, _ := q.input[member].([]any)
		for _, item := range items {
			set[item.(string)] = true
		}
		return set, len(set) > 0
	}
	names, named := want("PolicyNames")
	kinds, typed := want("PolicyTypes")
	policies := []any{}
	var last int64
	more := false
	for _, r := range rows {
		kind, _ := r.Document["PolicyType"].(string)
		// An unknown policy name is ignored with no error, as documented.
		if r.Seq <= after || named && !names[r.Name] || typed && !kinds[kind] {
			continue
		}
		if len(policies) == limit {
			more = true
			break
		}
		if _, err := asgPolicyOf(r); err != nil {
			return nil, err
		}
		description := map[string]any{"Alarms": []any{}}
		for key, value := range r.Document {
			description[key] = value
		}
		policies = append(policies, description)
		last = r.Seq
	}
	out := map[string]any{"ScalingPolicies": policies}
	if more {
		out["NextToken"] = q.asgMint(last)
	}
	return q.asgProject(out)
}

// asgPolicyView is a stored policy as ExecutePolicy needs it. A row that the
// rules of PutScalingPolicy would refuse is reported, never executed.
type asgPolicyView struct {
	Kind, Adjustment  string
	Enabled           bool
	Scaling, Minimum  int64
	Cooldown          *int64
	Steps             []asgStep
	groupName, policy string
}

func asgPolicyOf(r row) (asgPolicyView, error) {
	view := asgPolicyView{policy: r.Name}
	view.Kind, _ = r.Document["PolicyType"].(string)
	view.Adjustment, _ = r.Document["AdjustmentType"].(string)
	view.groupName, _ = r.Document["AutoScalingGroupName"].(string)
	enabled, hasEnabled := r.Document["Enabled"].(bool)
	view.Enabled = enabled
	if !hasEnabled || view.groupName == "" || !slices.Contains(asgAdjustmentTypes, view.Adjustment) {
		return asgPolicyView{}, errors.New("stored scaling policy is damaged")
	}
	var err error
	if _, ok := r.Document["MinAdjustmentMagnitude"]; ok {
		if view.Minimum, err = asgNumber(r.Document, "MinAdjustmentMagnitude"); err != nil || view.Minimum < 0 || view.Minimum > math.MaxInt32 {
			return asgPolicyView{}, errors.New("stored scaling policy minimum adjustment is damaged")
		}
	}
	switch view.Kind {
	case "SimpleScaling":
		if view.Scaling, err = asgNumber(r.Document, "ScalingAdjustment"); err != nil || asgAdjustment(view.Adjustment, view.Scaling) != nil {
			return asgPolicyView{}, errors.New("stored scaling adjustment is damaged")
		}
		if _, ok := r.Document["Cooldown"]; ok {
			cooldown, err := asgNumber(r.Document, "Cooldown")
			if err != nil || cooldown < 0 || cooldown > math.MaxInt32 {
				return asgPolicyView{}, errors.New("stored policy cooldown is damaged")
			}
			view.Cooldown = &cooldown
		}
	case "StepScaling":
		if view.Steps, err = asgSteps(r.Document["StepAdjustments"]); err != nil || len(view.Steps) == 0 || asgStepRules(view.Steps) != nil {
			return asgPolicyView{}, errors.New("stored step adjustments are damaged")
		}
		for _, step := range view.Steps {
			if asgAdjustment(view.Adjustment, step.Adjustment) != nil {
				return asgPolicyView{}, errors.New("stored step adjustment is damaged")
			}
		}
	default:
		return asgPolicyView{}, errors.New("stored scaling policy type is damaged")
	}
	return view, nil
}

// asgStepFor selects the step adjustment for the difference between the
// metric value and the breach threshold. Above the threshold the lower bound
// is inclusive and the upper bound exclusive; below it the lower bound is
// exclusive and the upper bound inclusive. A metric equal to the threshold
// uses the first rule and, when no step holds it that way, the second.
func asgStepFor(steps []asgStep, difference float64) (asgStep, bool) {
	above := func(s asgStep) bool {
		return (s.Lower == nil || *s.Lower <= difference) && (s.Upper == nil || difference < *s.Upper)
	}
	below := func(s asgStep) bool {
		return (s.Lower == nil || *s.Lower < difference) && (s.Upper == nil || difference <= *s.Upper)
	}
	rules := []func(asgStep) bool{above, below}
	if difference < 0 {
		rules = rules[1:]
	} else if difference > 0 {
		rules = rules[:1]
	}
	for _, rule := range rules {
		for _, step := range steps {
			if rule(step) {
				return step, true
			}
		}
	}
	return asgStep{}, false
}

// asgTarget is the desired capacity an adjustment asks for, before the
// group's limits apply. PercentChangeInCapacity rounds as documented: a
// result above 1 down, between 0 and 1 to 1, between 0 and -1 to -1 and below
// -1 up; MinAdjustmentMagnitude then raises a smaller change to its value.
func asgTarget(kind string, desired, adjustment, minimum int64) int64 {
	switch kind {
	case "ExactCapacity":
		return adjustment
	case "ChangeInCapacity":
		return desired + adjustment
	}
	product := desired * adjustment
	change := product / 100
	if product%100 != 0 && change == 0 {
		change = 1
		if product < 0 {
			change = -1
		}
	}
	if adjustment > 0 && change < minimum {
		change = minimum
	}
	if adjustment < 0 && change > -minimum {
		change = -minimum
	}
	return desired + change
}

// asgPolicyTarget resolves the policy ExecutePolicy and DeletePolicy name by
// "the name or ARN of the policy" and authorizes the operation on its group's
// ARN before disclosing whether the policy exists.
func (q *request) asgPolicyTarget() (row, row, error) {
	identifier, _ := q.input["PolicyName"].(string)
	groupName, hasGroup := q.input["AutoScalingGroupName"].(string)
	missing := func() (row, row, error) {
		pattern := "*"
		if hasGroup {
			pattern = groupName
		}
		if err := q.authorize(q.asgGroupARN("*", pattern)); err != nil {
			return row{}, row{}, err
		}
		return row{}, row{}, asgMissingPolicy(identifier)
	}
	db := q.readStore()
	rows, err := q.asgPolicies(db, groupName)
	if err != nil {
		return row{}, row{}, err
	}
	byARN := strings.HasPrefix(identifier, "arn:")
	var matches []row
	for _, r := range rows {
		if byARN && r.ARN == identifier || !byARN && r.Name == identifier {
			matches = append(matches, r)
		}
	}
	if len(matches) == 0 {
		return missing()
	}
	var policy, group row
	for _, candidate := range matches {
		owner, err := findBy(db, "autoscaling", q.region, asgGroupKind, "", candidate.Parent, "id")
		if errors.Is(err, sql.ErrNoRows) {
			// The group was deleted between the two reads.
			return missing()
		}
		if err != nil {
			return row{}, row{}, err
		}
		if err := q.authorize(owner.ARN); err != nil {
			return row{}, row{}, err
		}
		policy, group = candidate, owner
	}
	if len(matches) > 1 {
		return row{}, row{}, asgInvalid("Several Auto Scaling groups have a policy named %s: specify AutoScalingGroupName or the policy ARN.", identifier)
	}
	return policy, group, nil
}

func asgMissingPolicy(identifier string) error {
	return asgInvalid("No scaling policy %s exists for this request in this Region.", identifier)
}

// asgCurrentPolicy re-reads an authorized policy inside the write
// transaction: a policy that was deleted or replaced is not found.
func (q *request) asgCurrentPolicy(tx *sql.Tx, authorized row) (row, error) {
	current, err := findARN(tx, "autoscaling", authorized.ARN)
	if errors.Is(err, sql.ErrNoRows) || err == nil && current.Seq != authorized.Seq {
		identifier, _ := q.input["PolicyName"].(string)
		return row{}, asgMissingPolicy(identifier)
	}
	return current, err
}

func (q *request) asgDeletePolicy() (map[string]any, error) {
	policy, _, err := q.asgPolicyTarget()
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		current, err := q.asgCurrentPolicy(tx, policy)
		if err != nil {
			return err
		}
		return deleteRow(tx, current)
	})
	return map[string]any{}, err
}

func (q *request) asgExecutePolicy() (map[string]any, error) {
	policy, group, err := q.asgPolicyTarget()
	if err != nil {
		return nil, err
	}
	honor, hasHonor := q.input["HonorCooldown"].(bool)
	metric, hasMetric := q.input["MetricValue"].(float64)
	threshold, hasThreshold := q.input["BreachThreshold"].(float64)
	now := q.now()
	err = q.commit(func(tx *sql.Tx) error {
		live, err := q.asgCurrentPolicy(tx, policy)
		if err != nil {
			return err
		}
		current, state, err := q.asgCurrent(tx, group)
		if err != nil {
			return err
		}
		view, err := asgPolicyOf(live)
		if err != nil {
			return err
		}
		if !view.Enabled {
			return asgInvalid("Scaling policy %s is disabled and does not change the capacity of the group.", view.policy)
		}
		adjustment, cooldown := view.Scaling, state.DefaultCooldown
		if view.Kind == "SimpleScaling" {
			if hasMetric || hasThreshold {
				return asgInvalid("MetricValue and BreachThreshold are supported only if the policy type is StepScaling.")
			}
			if honor && state.cooling(now) {
				return asgCoolingDown(current.Name, state)
			}
			if view.Cooldown != nil {
				cooldown = *view.Cooldown
			}
		} else {
			if hasHonor {
				return asgInvalid("HonorCooldown is valid only if the policy type is SimpleScaling.")
			}
			if !hasMetric || !hasThreshold {
				return asgInvalid("MetricValue and BreachThreshold are required if the policy type is StepScaling.")
			}
			step, ok := asgStepFor(view.Steps, metric-threshold)
			if !ok {
				return asgInvalid("The metric value does not correspond to a step adjustment of policy %s.", view.policy)
			}
			adjustment = step.Adjustment
		}
		// A scaling policy cannot take the desired capacity below the
		// minimum or above the maximum size of the group.
		target := min(max(asgTarget(view.Adjustment, state.Desired, adjustment, view.Minimum), state.Min), state.Max)
		return q.asgApply(tx, current, state, target, cooldown, now)
	})
	return map[string]any{}, err
}
