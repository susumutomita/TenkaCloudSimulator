package catalog

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// An Auto Scaling group is a stored record that references one launch
// configuration and keeps three sizes. The simulator launches no instance, so
// a group never has instances or scaling activities: the only capacity
// transition is a change of DesiredCapacity inside MinSize and MaxSize, and
// the cooldown that follows it is evaluated on read against the engine clock.
const (
	asgGroupKind  = "autoScalingGroup"
	asgPolicyKind = "scalingPolicy"
	asgLaunchKind = "launchConfiguration"
	// Documented quotas ("Quotas for Auto Scaling resources and groups").
	asgMaxGroups   = 500
	asgMaxPolicies = 50
	asgMaxSteps    = 20
	asgMaxTags     = 50
	// asgDefaultCooldown is the documented default of DefaultCooldown.
	asgDefaultCooldown = 300
	asgDefaultPage     = 50
	asgMaxPage         = 100
	asgTagResourceType = "auto-scaling-group"
	// asgCooldownMember is kept beside the official members: the engine-clock
	// millisecond at which the cooldown of the last capacity change ends.
	asgCooldownMember = "CooldownUntil"
)

var (
	asgHealthChecks        = []string{"EC2", "EBS", "ELB", "VPC_LATTICE"}
	asgCapacityTypes       = []string{"units", "vcpu", "memory-mib"}
	asgTerminationPolicies = []string{"Default", "AllocationStrategy", "ClosestToNextInstanceHour", "NewestInstance", "OldestInstance", "OldestLaunchConfiguration", "OldestLaunchTemplate"}
	// asgTerminationFunction is the documented custom termination policy form
	// arn:aws:lambda:region:account-id:function:my-function:my-alias.
	asgTerminationFunction = regexp.MustCompile(`^arn:aws:lambda:[a-z0-9-]+:[0-9]{12}:function:[A-Za-z0-9_-]+:[A-Za-z0-9_$-]+$`)
	// Members the simulator has nothing to apply to. They are refused so that
	// a stored group never claims a setting that was dropped.
	asgCreateRefused = []string{"LaunchTemplate", "MixedInstancesPolicy", "InstanceId", "LoadBalancerNames", "TargetGroupARNs", "TrafficSources",
		"LifecycleHookSpecificationList", "ServiceLinkedRoleARN", "InstanceMaintenancePolicy", "AvailabilityZoneDistribution",
		"AvailabilityZoneImpairmentPolicy", "SkipZonalShiftValidation", "CapacityReservationSpecification", "InstanceLifecyclePolicy"}
	asgUpdateRefused = []string{"LaunchTemplate", "MixedInstancesPolicy", "ServiceLinkedRoleARN", "InstanceMaintenancePolicy", "AvailabilityZoneDistribution",
		"AvailabilityZoneImpairmentPolicy", "SkipZonalShiftValidation", "CapacityReservationSpecification", "InstanceLifecyclePolicy"}
	// asgStored are the group members stored as the caller gave them.
	asgStored = []string{"LaunchConfigurationName", "MinSize", "MaxSize", "DesiredCapacity", "DefaultCooldown", "AvailabilityZones", "HealthCheckType",
		"HealthCheckGracePeriod", "PlacementGroup", "VPCZoneIdentifier", "TerminationPolicies", "NewInstancesProtectedFromScaleIn", "CapacityRebalance",
		"MaxInstanceLifetime", "Context", "DesiredCapacityType", "DefaultInstanceWarmup"}
)

// asgInvalid is the documented common error ValidationError (HTTP 400): the
// input does not meet the required format or constraints.
func asgInvalid(format string, args ...any) error {
	return &fault{kind: "missing", code: "ValidationError", message: fmt.Sprintf(format, args...)}
}

func asgRefused(operation string, input map[string]any, members []string) error {
	for _, member := range members {
		if _, ok := input[member]; ok {
			return asgInvalid("%s is not supported by %s in the simulator.", member, operation)
		}
	}
	return nil
}

// asgRange checks an integer the model leaves unbounded: it must fit the
// model's 32-bit integer and be at least low.
func asgRange(input map[string]any, member string, low int64) error {
	n, ok := input[member].(int64)
	if ok && (n < low || n > math.MaxInt32) {
		return asgInvalid("%s must be from %d to %d.", member, low, math.MaxInt32)
	}
	return nil
}

// asgGroupName applies the documented name rule: ASCII 33 to 126, no colon.
func asgGroupName(name string) error {
	for _, c := range name {
		if c < 33 || c > 126 || c == ':' {
			return asgInvalid("AutoScalingGroupName can contain only ASCII characters 33 to 126 and no colon.")
		}
	}
	return nil
}

// asgSettings checks the members CreateAutoScalingGroup and
// UpdateAutoScalingGroup share.
func asgSettings(input map[string]any) error {
	for _, member := range []string{"MinSize", "MaxSize", "DesiredCapacity", "DefaultCooldown", "HealthCheckGracePeriod"} {
		if err := asgRange(input, member, 0); err != nil {
			return err
		}
	}
	// -1 removes a default instance warmup that was set, as documented.
	if err := asgRange(input, "DefaultInstanceWarmup", -1); err != nil {
		return err
	}
	if n, ok := input["MaxInstanceLifetime"].(int64); ok && (n != 0 && n < 86400 || n > math.MaxInt32) {
		return asgInvalid("MaxInstanceLifetime must be 0 or at least 86400 seconds.")
	}
	if text, ok := input["HealthCheckType"].(string); ok {
		for _, kind := range strings.Split(text, ",") {
			if !slices.Contains(asgHealthChecks, kind) {
				return asgInvalid("HealthCheckType is a comma-separated list of %s.", strings.Join(asgHealthChecks, ", "))
			}
		}
	}
	if kind, ok := input["DesiredCapacityType"].(string); ok && !slices.Contains(asgCapacityTypes, kind) {
		return asgInvalid("DesiredCapacityType must be one of %s.", strings.Join(asgCapacityTypes, ", "))
	}
	policies, _ := input["TerminationPolicies"].([]any)
	for _, policy := range policies {
		if name, _ := policy.(string); !slices.Contains(asgTerminationPolicies, name) && !asgTerminationFunction.MatchString(name) {
			return asgInvalid("TerminationPolicies accepts %s or the ARN of a Lambda function alias.", strings.Join(asgTerminationPolicies, ", "))
		}
	}
	return nil
}

func asgCreateGroup(input map[string]any) error {
	if err := asgRefused("CreateAutoScalingGroup", input, asgCreateRefused); err != nil {
		return err
	}
	name, _ := input["AutoScalingGroupName"].(string)
	if err := asgGroupName(name); err != nil {
		return err
	}
	if _, ok := input["LaunchConfigurationName"]; !ok {
		return asgInvalid("LaunchConfigurationName is required: the simulator has no launch template or instance to take the configuration from.")
	}
	if err := asgSettings(input); err != nil {
		return err
	}
	low, high := input["MinSize"].(int64), input["MaxSize"].(int64)
	desired, given := input["DesiredCapacity"].(int64)
	if !given {
		desired = low
	}
	if err := asgSizes(low, high, desired); err != nil {
		return err
	}
	return asgTags(name, input)
}

func asgUpdateGroup(input map[string]any) error {
	if err := asgRefused("UpdateAutoScalingGroup", input, asgUpdateRefused); err != nil {
		return err
	}
	return asgSettings(input)
}

// asgSizes applies the documented rule MinSize <= DesiredCapacity <= MaxSize.
func asgSizes(low, high, desired int64) error {
	if low > high {
		return asgInvalid("MinSize must be less than or equal to MaxSize.")
	}
	if desired < low || desired > high {
		return asgInvalid("DesiredCapacity must be greater than or equal to MinSize and less than or equal to MaxSize.")
	}
	return nil
}

// asgReservedTag reports the aws: prefix in any combination of upper and
// lower case.
func asgReservedTag(text string) bool {
	return len(text) >= 4 && strings.EqualFold(text[:4], "aws:")
}

// asgTags applies the documented tag restrictions to the tags of a new group.
func asgTags(group string, input map[string]any) error {
	tags, _ := input["Tags"].([]any)
	if len(tags) > asgMaxTags {
		return &fault{kind: "limit", code: "LimitExceededFault", message: fmt.Sprintf("An Auto Scaling group has at most %d tags.", asgMaxTags)}
	}
	seen := map[string]bool{}
	for _, item := range tags {
		tag := item.(map[string]any)
		key, _ := tag["Key"].(string)
		value, _ := tag["Value"].(string)
		if asgReservedTag(key) || asgReservedTag(value) {
			return asgInvalid("Tag keys and values must not use the reserved aws: prefix.")
		}
		if seen[key] {
			return asgInvalid("Tag key %s is given more than once.", key)
		}
		seen[key] = true
		if id, ok := tag["ResourceId"].(string); ok && id != group {
			return asgInvalid("Tag ResourceId must be the name of the Auto Scaling group.")
		}
		if kind, ok := tag["ResourceType"].(string); ok && kind != asgTagResourceType {
			return asgInvalid("Tag ResourceType must be %s.", asgTagResourceType)
		}
	}
	return nil
}

func asgDescribeGroups(input map[string]any) error {
	limit, err := asgPageSize(input)
	if err != nil {
		return err
	}
	// "By default, you can only specify up to 50 names. You can optionally
	// increase this limit using the MaxRecords property."
	if names, _ := input["AutoScalingGroupNames"].([]any); len(names) > limit {
		return asgInvalid("At most %d Auto Scaling group names may be specified with this MaxRecords.", limit)
	}
	filters, _ := input["Filters"].([]any)
	for _, item := range filters {
		filter := item.(map[string]any)
		name, _ := filter["Name"].(string)
		if name != "tag-key" && name != "tag-value" && (!strings.HasPrefix(name, "tag:") || name == "tag:") {
			return asgInvalid("Filter names are tag-key, tag-value and tag:<key>.")
		}
		if values, _ := filter["Values"].([]any); len(values) == 0 {
			return asgInvalid("Filter %s needs at least one value.", name)
		}
	}
	return nil
}

// asgPageSize is MaxRecords: "The default value is 50 and the maximum value is 100".
func asgPageSize(input map[string]any) (int, error) {
	n, ok := input["MaxRecords"].(int64)
	if !ok {
		return asgDefaultPage, nil
	}
	if n < 1 || n > asgMaxPage {
		return 0, asgInvalid("MaxRecords must be from 1 to %d.", asgMaxPage)
	}
	return int(n), nil
}

func asgSetDesired(input map[string]any) error {
	return asgRange(input, "DesiredCapacity", 0)
}

func (q *request) asgGroupARN(id, name string) string {
	return "arn:aws:autoscaling:" + q.region + ":" + q.e.cfg.Account + ":autoScalingGroup:" + id + ":autoScalingGroupName/" + name
}

// asgNumber reads an integer member of a stored document.
func asgNumber(document map[string]any, member string) (int64, error) {
	switch v := document[member].(type) {
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return 0, fmt.Errorf("stored %s is not an integer", member)
		}
		return n, nil
	case int64:
		return v, nil
	}
	return 0, fmt.Errorf("stored %s is missing or not an integer", member)
}

// asgCapacity is the validated capacity state of a stored group. A row whose
// sizes are damaged is reported, never repaired or served.
type asgCapacity struct {
	Min, Max, Desired, DefaultCooldown, CooldownUntil int64
}

func asgState(r row) (asgCapacity, error) {
	var c asgCapacity
	var err error
	for member, target := range map[string]*int64{"MinSize": &c.Min, "MaxSize": &c.Max, "DesiredCapacity": &c.Desired, "DefaultCooldown": &c.DefaultCooldown, asgCooldownMember: &c.CooldownUntil} {
		if *target, err = asgNumber(r.Document, member); err != nil {
			return asgCapacity{}, err
		}
	}
	if c.Min < 0 || c.Min > c.Desired || c.Desired > c.Max || c.Max > math.MaxInt32 || c.DefaultCooldown < 0 || c.CooldownUntil < 0 {
		return asgCapacity{}, errors.New("stored Auto Scaling group sizes are damaged")
	}
	return c, nil
}

// cooling reports whether the cooldown of the last capacity change still runs.
func (c asgCapacity) cooling(now time.Time) bool { return now.UnixMilli() < c.CooldownUntil }

// asgGroup resolves a group by its name, the only identifier the operations
// document. The boolean is false when no such group exists.
func (q *request) asgGroup(db querier, name string) (row, bool, error) {
	r, err := findBy(db, "autoscaling", q.region, asgGroupKind, "", name, "name")
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, false, nil
	}
	return r, err == nil, err
}

// asgAuthorized resolves the named group and authorizes the operation on its
// ARN before disclosing whether it exists.
func (q *request) asgAuthorized(name string) (row, error) {
	found, ok, err := q.asgGroup(q.readStore(), name)
	if err != nil {
		return row{}, err
	}
	if !ok {
		if err := q.authorize(q.asgGroupARN("*", name)); err != nil {
			return row{}, err
		}
		return row{}, asgMissingGroup(name)
	}
	return found, q.authorize(found.ARN)
}

func asgMissingGroup(name string) error {
	return asgInvalid("AutoScalingGroup name not found - no Auto Scaling group named %s exists in this Region.", name)
}

// asgCurrent re-reads an authorized group inside the write transaction: a
// group that was deleted or replaced since authorization is not found.
func (q *request) asgCurrent(tx *sql.Tx, authorized row) (row, asgCapacity, error) {
	current, ok, err := q.asgGroup(tx, authorized.Name)
	if err != nil {
		return row{}, asgCapacity{}, err
	}
	if !ok || current.Seq != authorized.Seq {
		return row{}, asgCapacity{}, asgMissingGroup(authorized.Name)
	}
	state, err := asgState(current)
	return current, state, err
}

// asgLaunchConfiguration requires the named launch configuration to exist in
// this Region, inside the transaction that stores the reference.
func (q *request) asgLaunchConfiguration(tx *sql.Tx, name string) error {
	_, err := findBy(tx, "autoscaling", q.region, asgLaunchKind, "", name, "name")
	if errors.Is(err, sql.ErrNoRows) {
		return asgInvalid("Launch configuration name not found - no launch configuration named %s exists in this Region.", name)
	}
	return err
}

// asgLaunchInUse refuses deleting a launch configuration a group references.
func asgLaunchInUse(q *request, tx querier, r row) error {
	groups, err := list(tx, "autoscaling", r.Region, asgGroupKind, "")
	if err != nil {
		return err
	}
	for _, group := range groups {
		if group.Document["LaunchConfigurationName"] == r.Name {
			return &fault{kind: "dependents", code: "ResourceInUseFault", message: fmt.Sprintf("Cannot delete launch configuration %s because it is attached to AutoScalingGroup %s.", r.Name, group.Name)}
		}
	}
	return nil
}

func (q *request) asgCreate() (map[string]any, error) {
	name, _ := q.input["AutoScalingGroupName"].(string)
	if err := q.authorize(q.asgGroupARN("*", name)); err != nil {
		return nil, err
	}
	// The service authorization reference lists autoscaling:CreateOrUpdateTags
	// for CreateAutoScalingGroup when the request carries tags.
	if tags, _ := q.input["Tags"].([]any); len(tags) > 0 {
		if err := q.authorizeAction("autoscaling:CreateOrUpdateTags", q.asgGroupARN("*", name)); err != nil {
			return nil, err
		}
	}
	launch, _ := q.input["LaunchConfigurationName"].(string)
	now := q.now()
	err := q.commit(func(tx *sql.Tx) error {
		if err := q.asgLaunchConfiguration(tx, launch); err != nil {
			return err
		}
		if taken, err := nameTaken(tx, "autoscaling", q.region, asgGroupKind, "", name); err != nil {
			return err
		} else if taken {
			return &fault{kind: "conflict", code: "AlreadyExistsFault", message: fmt.Sprintf("AutoScalingGroup by this name already exists - A group with the name %s already exists.", name)}
		}
		count, err := countKind(tx, "autoscaling", q.region, asgGroupKind, "")
		if err != nil {
			return err
		}
		if count >= asgMaxGroups {
			return &fault{kind: "limit", code: "LimitExceededFault", message: fmt.Sprintf("The quota of %d Auto Scaling groups per Region is reached.", asgMaxGroups)}
		}
		id, err := newID("uuid", "")
		if err != nil {
			return err
		}
		arn := q.asgGroupARN(id, name)
		document := map[string]any{"AutoScalingGroupName": name, "AutoScalingGroupARN": arn, "CreatedTime": now.Format(time.RFC3339Nano),
			"DesiredCapacity": q.input["MinSize"], "DefaultCooldown": int64(asgDefaultCooldown), "AvailabilityZones": []any{}, "HealthCheckType": "EC2",
			"HealthCheckGracePeriod": int64(0), "TerminationPolicies": []any{"Default"}, "NewInstancesProtectedFromScaleIn": false, asgCooldownMember: int64(0)}
		for _, member := range asgStored {
			if value, ok := q.input[member]; ok {
				document[member] = stored(value)
			}
		}
		if n, ok := document["DefaultInstanceWarmup"].(int64); ok && n < 0 {
			delete(document, "DefaultInstanceWarmup")
		}
		tags, plain := []any{}, map[string]string{}
		given, _ := q.input["Tags"].([]any)
		for _, item := range given {
			tag := item.(map[string]any)
			described := map[string]any{"ResourceId": name, "ResourceType": asgTagResourceType, "Key": tag["Key"], "Value": ""}
			for _, member := range []string{"Value", "PropagateAtLaunch"} {
				if value, ok := tag[member]; ok {
					described[member] = value
				}
			}
			tags = append(tags, described)
			plain[tag["Key"].(string)], _ = described["Value"].(string)
		}
		document["Tags"] = tags
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		return insertRow(tx, row{Service: "autoscaling", Region: q.region, Kind: asgGroupKind, ID: id, Name: name, ARN: arn, Document: document, Tags: plain, Seq: seq})
	})
	return map[string]any{}, err
}

func (q *request) asgUpdate() (map[string]any, error) {
	name, _ := q.input["AutoScalingGroupName"].(string)
	authorized, err := q.asgAuthorized(name)
	if err != nil {
		return nil, err
	}
	now := q.now()
	err = q.commit(func(tx *sql.Tx) error {
		current, state, err := q.asgCurrent(tx, authorized)
		if err != nil {
			return err
		}
		if launch, ok := q.input["LaunchConfigurationName"].(string); ok {
			if err := q.asgLaunchConfiguration(tx, launch); err != nil {
				return err
			}
		}
		low, high, desired := state.Min, state.Max, state.Desired
		if n, ok := q.input["MinSize"].(int64); ok {
			low = n
		}
		if n, ok := q.input["MaxSize"].(int64); ok {
			high = n
		}
		if low > high {
			return asgInvalid("MinSize must be less than or equal to MaxSize.")
		}
		if n, ok := q.input["DesiredCapacity"].(int64); ok {
			desired = n
		} else {
			// Without DesiredCapacity a new MinSize above, or a new MaxSize
			// below, the current size sets DesiredCapacity to that bound.
			desired = min(max(desired, low), high)
		}
		if err := asgSizes(low, high, desired); err != nil {
			return err
		}
		for _, member := range asgStored {
			if value, ok := q.input[member]; ok {
				current.Document[member] = stored(value)
			}
		}
		current.Document["MinSize"], current.Document["MaxSize"], current.Document["DesiredCapacity"] = low, high, desired
		// The documented ways to clear a value that was set.
		if group, ok := q.input["PlacementGroup"].(string); ok && group == "" {
			delete(current.Document, "PlacementGroup")
		}
		if n, ok := q.input["MaxInstanceLifetime"].(int64); ok && n == 0 {
			delete(current.Document, "MaxInstanceLifetime")
		}
		if n, ok := q.input["DefaultInstanceWarmup"].(int64); ok && n < 0 {
			delete(current.Document, "DefaultInstanceWarmup")
		}
		if desired != state.Desired {
			cooldown, err := asgNumber(current.Document, "DefaultCooldown")
			if err != nil {
				return err
			}
			current.Document[asgCooldownMember] = now.UnixMilli() + cooldown*1000
		}
		return updateRow(tx, current)
	})
	return map[string]any{}, err
}

func (q *request) asgDelete() (map[string]any, error) {
	name, _ := q.input["AutoScalingGroupName"].(string)
	authorized, err := q.asgAuthorized(name)
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		current, ok, err := q.asgGroup(tx, name)
		if err != nil {
			return err
		}
		if !ok || current.Seq != authorized.Seq {
			return asgMissingGroup(name)
		}
		// Deleting the group deletes its scaling policies, as documented.
		if err := deleteChildren(tx, "autoscaling", q.region, current.ID, []string{asgPolicyKind}); err != nil {
			return err
		}
		return deleteRow(tx, current)
	})
	return map[string]any{}, err
}

func (q *request) asgSetDesiredCapacity() (map[string]any, error) {
	name, _ := q.input["AutoScalingGroupName"].(string)
	authorized, err := q.asgAuthorized(name)
	if err != nil {
		return nil, err
	}
	desired := q.input["DesiredCapacity"].(int64)
	honor, _ := q.input["HonorCooldown"].(bool)
	now := q.now()
	err = q.commit(func(tx *sql.Tx) error {
		current, state, err := q.asgCurrent(tx, authorized)
		if err != nil {
			return err
		}
		if desired < state.Min || desired > state.Max {
			return asgInvalid("New SetDesiredCapacity value %d is outside the group's MinSize %d and MaxSize %d.", desired, state.Min, state.Max)
		}
		if honor && state.cooling(now) {
			return asgCoolingDown(name, state)
		}
		return q.asgApply(tx, current, state, desired, state.DefaultCooldown, now)
	})
	return map[string]any{}, err
}

func asgCoolingDown(group string, state asgCapacity) error {
	return &fault{kind: "conflict", code: "ScalingActivityInProgressFault", message: fmt.Sprintf("Scaling activity is in progress and blocks this action: the cooldown of Auto Scaling group %s ends at %s.",
		group, time.UnixMilli(state.CooldownUntil).UTC().Format(time.RFC3339))}
}

// asgApply stores a new DesiredCapacity. A change starts a cooldown of the
// given seconds; setting the capacity the group already has changes nothing.
func (q *request) asgApply(tx *sql.Tx, current row, state asgCapacity, desired, cooldown int64, now time.Time) error {
	if desired == state.Desired {
		return nil
	}
	current.Document["DesiredCapacity"] = desired
	current.Document[asgCooldownMember] = now.UnixMilli() + cooldown*1000
	return updateRow(tx, current)
}

// asgDescription is the AutoScalingGroup shape of a stored group.
func asgDescription(r row, instances bool) (map[string]any, error) {
	if _, err := asgState(r); err != nil {
		return nil, err
	}
	out := map[string]any{"LoadBalancerNames": []any{}, "TargetGroupARNs": []any{}, "SuspendedProcesses": []any{}, "EnabledMetrics": []any{}, "TrafficSources": []any{}}
	for key, value := range r.Document {
		if key != asgCooldownMember {
			out[key] = value
		}
	}
	if instances {
		out["Instances"] = []any{}
	}
	return out, nil
}

// asgTagFilter reports whether the group's tags satisfy one filter: any of
// the filter's values may match.
func asgTagFilter(tags map[string]string, filter map[string]any) bool {
	name, _ := filter["Name"].(string)
	values, _ := filter["Values"].([]any)
	for _, item := range values {
		want, _ := item.(string)
		for key, value := range tags {
			switch {
			case name == "tag-key" && key == want, name == "tag-value" && value == want, name == "tag:"+key && value == want:
				return true
			}
		}
	}
	return false
}

// asgToken is a page position bound to the operation, the Region and the
// request's filters; any other token is the modeled InvalidNextToken.
func (q *request) asgToken() (int64, error) {
	token, ok := q.input["NextToken"].(string)
	if !ok {
		return 0, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	scope, position, cut := strings.Cut(string(raw), ":")
	after, parseErr := strconv.ParseInt(position, 10, 64)
	if err != nil || !cut || scope != q.asgScope() || parseErr != nil || after < 1 {
		return 0, &fault{kind: "token", code: "InvalidNextToken", message: "The NextToken value is not valid for this request."}
	}
	return after, nil
}

func (q *request) asgScope() string {
	bound := map[string]any{"Operation": q.op.Name, "Region": q.region}
	for member, value := range q.input {
		if member != "NextToken" && member != "MaxRecords" {
			bound["Input."+member] = value
		}
	}
	return fingerprint(bound)[:32]
}

func (q *request) asgMint(after int64) string {
	return base64.RawURLEncoding.EncodeToString([]byte(q.asgScope() + ":" + strconv.FormatInt(after, 10)))
}

func (q *request) asgDescribe() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	after, err := q.asgToken()
	if err != nil {
		return nil, err
	}
	limit, _ := asgPageSize(q.input)
	rows, err := list(q.readStore(), "autoscaling", q.region, asgGroupKind, "")
	if err != nil {
		return nil, err
	}
	names, named := map[string]bool{}, false
	if items, ok := q.input["AutoScalingGroupNames"].([]any); ok && len(items) > 0 {
		named = true
		for _, item := range items {
			names[item.(string)] = true
		}
	}
	filters, _ := q.input["Filters"].([]any)
	instances := true
	if include, ok := q.input["IncludeInstances"].(bool); ok {
		instances = include
	}
	groups := []any{}
	var last int64
	more := false
rows:
	for _, r := range rows {
		if r.Seq <= after || named && !names[r.Name] {
			continue
		}
		for _, filter := range filters {
			if !asgTagFilter(r.Tags, filter.(map[string]any)) {
				continue rows
			}
		}
		if len(groups) == limit {
			more = true
			break
		}
		description, err := asgDescription(r, instances)
		if err != nil {
			return nil, err
		}
		groups = append(groups, description)
		last = r.Seq
	}
	out := map[string]any{"AutoScalingGroups": groups}
	if more {
		out["NextToken"] = q.asgMint(last)
	}
	return q.asgProject(out)
}

// asgProject passes a native output through the official output shape.
func (q *request) asgProject(value map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	projected, ok := enc.project(q.official.Output, value, 0)
	if !ok {
		return nil, errors.New("Auto Scaling output does not fit the official shape")
	}
	return projected.(map[string]any), nil
}
