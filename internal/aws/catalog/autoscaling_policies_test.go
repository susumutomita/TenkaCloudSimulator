package catalog

import (
	"fmt"
	"math"
	"regexp"
	"strings"
	"testing"
	"time"
)

func simplePairs(name, kind, adjustment string, extra ...string) []string {
	return append([]string{"AutoScalingGroupName", "web-asg", "PolicyName", name, "AdjustmentType", kind, "ScalingAdjustment", adjustment}, extra...)
}

// stepPairs builds a step scaling policy from lower:upper:adjustment triples;
// an empty bound is the documented null.
func stepPairs(name, kind string, steps ...string) []string {
	pairs := []string{"AutoScalingGroupName", "web-asg", "PolicyName", name, "PolicyType", "StepScaling", "AdjustmentType", kind}
	for i, step := range steps {
		parts := strings.Split(step, ":")
		prefix := fmt.Sprintf("StepAdjustments.member.%d.", i+1)
		if parts[0] != "" {
			pairs = append(pairs, prefix+"MetricIntervalLowerBound", parts[0])
		}
		if parts[1] != "" {
			pairs = append(pairs, prefix+"MetricIntervalUpperBound", parts[1])
		}
		pairs = append(pairs, prefix+"ScalingAdjustment", parts[2])
	}
	return pairs
}

func (h *harness) policies(pairs ...string) []*xnode {
	h.t.Helper()
	return h.scaling("DescribePolicies", pairs...).result(h.t, "DescribePolicies").get("ScalingPolicies").all("member")
}

func policyFixture(t *testing.T, cooldown ...string) *harness {
	t.Helper()
	h := asgFixture(t)
	seconds := "60"
	if len(cooldown) == 1 {
		seconds = cooldown[0]
	}
	h.scaling("CreateAutoScalingGroup", groupPairs("web-asg", "MinSize", "0", "MaxSize", "100", "DesiredCapacity", "10", "DefaultCooldown", seconds)...).result(t, "CreateAutoScalingGroup")
	return h
}

func TestAutoScalingPolicyLifecycleOverTheWire(t *testing.T) {
	h := policyFixture(t)
	put := h.scaling("PutScalingPolicy", simplePairs("out", "PercentChangeInCapacity", "25", "MinAdjustmentMagnitude", "2", "Cooldown", "30", "Enabled", "true")...)
	result := put.result(t, "PutScalingPolicy")
	arn := result.get("PolicyARN").text
	if !regexp.MustCompile(`^arn:aws:autoscaling:us-east-1:000000000000:scalingPolicy:[0-9a-f-]{36}:autoScalingGroupName/web-asg:policyName/out$`).MatchString(arn) ||
		result.get("Alarms") == nil || len(result.get("Alarms").kids) != 0 {
		t.Fatalf("put %s", put.raw)
	}
	h.scaling("PutScalingPolicy", append(stepPairs("steps", "ChangeInCapacity", "0:10:1", "10::3"), "EstimatedInstanceWarmup", "45")...).result(t, "PutScalingPolicy")
	listed := h.policies()
	if len(listed) != 2 {
		t.Fatalf("policies %d", len(listed))
	}
	simple, steps := listed[0], listed[1]
	for member, want := range map[string]string{"AutoScalingGroupName": "web-asg", "PolicyName": "out", "PolicyARN": arn, "PolicyType": "SimpleScaling",
		"AdjustmentType": "PercentChangeInCapacity", "MinAdjustmentMagnitude": "2", "ScalingAdjustment": "25", "Cooldown": "30", "Enabled": "true"} {
		if got := simple.get(member); got == nil || got.text != want {
			t.Errorf("simple %s = %v, want %s", member, got, want)
		}
	}
	if simple.get("Alarms") == nil || len(simple.get("Alarms").kids) != 0 || simple.get("StepAdjustments") != nil || simple.get("MetricAggregationType") != nil ||
		simple.get("TargetTrackingConfiguration") != nil || simple.get("MinAdjustmentStep") != nil {
		t.Fatalf("simple policy %s", h.scaling("DescribePolicies").raw)
	}
	adjustments := steps.get("StepAdjustments").all("member")
	if steps.get("PolicyType").text != "StepScaling" || steps.get("MetricAggregationType").text != "Average" || steps.get("EstimatedInstanceWarmup").text != "45" ||
		steps.get("Enabled").text != "true" || steps.get("ScalingAdjustment") != nil || steps.get("Cooldown") != nil || len(adjustments) != 2 ||
		adjustments[0].get("MetricIntervalLowerBound").text != "0" || adjustments[0].get("MetricIntervalUpperBound").text != "10" || adjustments[0].get("ScalingAdjustment").text != "1" ||
		adjustments[1].get("MetricIntervalLowerBound").text != "10" || adjustments[1].get("MetricIntervalUpperBound") != nil || adjustments[1].get("ScalingAdjustment").text != "3" {
		t.Fatalf("step policy %s", h.scaling("DescribePolicies").raw)
	}

	// Putting an existing name replaces the whole configuration and keeps the ARN.
	replaced := h.scaling("PutScalingPolicy", simplePairs("out", "ExactCapacity", "7", "Enabled", "false")...).result(t, "PutScalingPolicy")
	if replaced.get("PolicyARN").text != arn {
		t.Fatalf("replacement ARN %s, want %s", replaced.get("PolicyARN").text, arn)
	}
	simple = h.policies("PolicyNames.member.1", "out")[0]
	if simple.get("AdjustmentType").text != "ExactCapacity" || simple.get("ScalingAdjustment").text != "7" || simple.get("Enabled").text != "false" ||
		simple.get("Cooldown") != nil || simple.get("MinAdjustmentMagnitude") != nil {
		t.Fatalf("replaced policy %v", simple)
	}
	// A simple policy can become a step policy and what Describe returns can be put again.
	h.scaling("PutScalingPolicy", append(stepPairs("out", "ExactCapacity", ":0:1", "0::2"), "MetricAggregationType", "Maximum", "MinAdjustmentMagnitude", "4")...).result(t, "PutScalingPolicy")
	if got := h.policies("PolicyNames.member.1", "out")[0]; got.get("PolicyType").text != "StepScaling" || got.get("MetricAggregationType").text != "Maximum" ||
		got.get("ScalingAdjustment") != nil || got.get("MinAdjustmentMagnitude").text != "4" || got.get("PolicyARN").text != arn {
		t.Fatalf("retyped policy %v", got)
	}

	// The same name in another group is another policy; a bare name is then ambiguous.
	h.scaling("CreateAutoScalingGroup", groupPairs("other")...).result(t, "CreateAutoScalingGroup")
	second := h.scaling("PutScalingPolicy", "AutoScalingGroupName", "other", "PolicyName", "out", "AdjustmentType", "ChangeInCapacity", "ScalingAdjustment", "1").result(t, "PutScalingPolicy").get("PolicyARN").text
	if second == arn || !strings.HasSuffix(second, ":autoScalingGroupName/other:policyName/out") {
		t.Fatalf("second ARN %s", second)
	}
	expectFault(t, h.scaling("ExecutePolicy", "PolicyName", "out"), 400, "ValidationError")
	expectFault(t, h.scaling("DeletePolicy", "PolicyName", "out"), 400, "ValidationError")
	if len(h.policies()) != 3 {
		t.Fatal("an ambiguous delete removed a policy")
	}
	// Describe filters: by group, by name (unknown names are ignored), by type.
	if got := h.policies("AutoScalingGroupName", "other"); len(got) != 1 || got[0].get("PolicyARN").text != second {
		t.Fatalf("policies of other %v", got)
	}
	if got := h.policies("AutoScalingGroupName", "missing"); len(got) != 0 {
		t.Fatalf("policies of a missing group %d", len(got))
	}
	if got := h.policies("PolicyNames.member.1", "steps", "PolicyNames.member.2", "unknown"); len(got) != 1 || got[0].get("PolicyName").text != "steps" {
		t.Fatalf("by name %v", got)
	}
	if got := h.policies("PolicyNames.member.1", arn); len(got) != 0 {
		t.Fatalf("DescribePolicies matched an ARN as a name: %d", len(got))
	}
	if got := h.policies("PolicyTypes.member.1", "SimpleScaling"); len(got) != 1 || got[0].get("PolicyARN").text != second {
		t.Fatalf("by type %v", got)
	}
	if got := h.policies("PolicyTypes.member.1", "StepScaling", "PolicyTypes.member.2", "TargetTrackingScaling", "AutoScalingGroupName", "web-asg", "PolicyNames.member.1", "out"); len(got) != 1 {
		t.Fatalf("combined filters %d", len(got))
	}

	// Delete by ARN, by group and name, and by a name that is unique.
	deleted := h.scaling("DeletePolicy", "PolicyName", second)
	if deleted.status != 200 || deleted.root.name != "DeletePolicyResponse" {
		t.Fatalf("delete %d %s", deleted.status, deleted.raw)
	}
	expectFault(t, h.scaling("DeletePolicy", "PolicyName", second), 400, "ValidationError")
	expectFault(t, h.scaling("DeletePolicy", "AutoScalingGroupName", "other", "PolicyName", "out"), 400, "ValidationError")
	expectFault(t, h.scaling("DeletePolicy", "AutoScalingGroupName", "other", "PolicyName", arn), 400, "ValidationError")
	expectFault(t, h.scaling("ExecutePolicy", "AutoScalingGroupName", "missing", "PolicyName", "out"), 400, "ValidationError")
	h.scaling("DeletePolicy", "AutoScalingGroupName", "web-asg", "PolicyName", arn).result(t, "DeletePolicy")
	h.scaling("DeletePolicy", "PolicyName", "steps").result(t, "DeletePolicy")
	if left := h.policies(); len(left) != 0 {
		t.Fatalf("%d policies left", len(left))
	}
}

func TestAutoScalingPutScalingPolicyRefusalsChangeNothing(t *testing.T) {
	h := policyFixture(t)
	h.scaling("PutScalingPolicy", simplePairs("out", "ChangeInCapacity", "1")...).result(t, "PutScalingPolicy")
	before := asgSnapshot(h)
	for _, pairs := range [][]string{
		simplePairs("p", "ChangeInCapacity", "1", "PolicyType", "TargetTrackingScaling", "TargetTrackingConfiguration.TargetValue", "50"),
		simplePairs("p", "ChangeInCapacity", "1", "PolicyType", "PredictiveScaling"),
		simplePairs("p", "ChangeInCapacity", "1", "PolicyType", "Scheduled"),
		simplePairs("p", "ChangeInCapacity", "1", "TargetTrackingConfiguration.TargetValue", "50"),
		simplePairs("p", "ChangeInCapacity", "1", "PredictiveScalingConfiguration.MetricSpecifications.member.1.TargetValue", "50"),
		simplePairs("p", "ChangeInCapacity", "1", "MinAdjustmentStep", "1"),
		simplePairs("arn:aws:policy", "ChangeInCapacity", "1"),
		simplePairs("p", "Doubling", "1"),
		{"AutoScalingGroupName", "web-asg", "PolicyName", "p", "ScalingAdjustment", "1"},
		{"AutoScalingGroupName", "web-asg", "PolicyName", "p", "AdjustmentType", "ChangeInCapacity"},
		simplePairs("p", "ExactCapacity", "-1"),
		simplePairs("p", "ChangeInCapacity", "2147483648"),
		simplePairs("p", "ChangeInCapacity", "-2147483648"),
		simplePairs("p", "ChangeInCapacity", "1", "Cooldown", "-1"),
		simplePairs("p", "ChangeInCapacity", "1", "MinAdjustmentMagnitude", "-1"),
		simplePairs("p", "ChangeInCapacity", "1", "MetricAggregationType", "Average"),
		simplePairs("p", "ChangeInCapacity", "1", "EstimatedInstanceWarmup", "5"),
		simplePairs("p", "ChangeInCapacity", "1", "StepAdjustments.member.1.MetricIntervalLowerBound", "0", "StepAdjustments.member.1.ScalingAdjustment", "1"),
		append(stepPairs("p", "ChangeInCapacity", "0::1"), "ScalingAdjustment", "1"),
		append(stepPairs("p", "ChangeInCapacity", "0::1"), "Cooldown", "5"),
		append(stepPairs("p", "ChangeInCapacity", "0::1"), "MetricAggregationType", "Median"),
		append(stepPairs("p", "ChangeInCapacity", "0::1"), "EstimatedInstanceWarmup", "-1"),
		stepPairs("p", "ChangeInCapacity"),
		stepPairs("p", "ExactCapacity", "0::-1"),
		stepPairs("p", "ChangeInCapacity", "0::2147483648"),
		// The documented step adjustment rules.
		stepPairs("p", "ChangeInCapacity", "::1"),
		stepPairs("p", "ChangeInCapacity", "10:10:1"),
		stepPairs("p", "ChangeInCapacity", "10:5:1"),
		stepPairs("p", "ChangeInCapacity", "0:10:1", "5::2"),
		stepPairs("p", "ChangeInCapacity", "0:10:1", "20::2"),
		stepPairs("p", "ChangeInCapacity", ":0:1", ":10:2"),
		stepPairs("p", "ChangeInCapacity", "0::1", "10::2"),
		stepPairs("p", "ChangeInCapacity", "-10:0:1"),
		stepPairs("p", "ChangeInCapacity", "0:10:1"),
		stepPairs("p", "ChangeInCapacity", ":-5:1", "-5:5:2"),
	} {
		if reply := h.scaling("PutScalingPolicy", pairs...); reply.status != 400 || reply.code() != "ValidationError" {
			t.Errorf("%v: %d %s", pairs[3:], reply.status, reply.raw)
		}
	}
	expectFault(t, h.scaling("PutScalingPolicy", stepPairs("p", "ChangeInCapacity", "0:NaN:1")...), 400, "InvalidParameterValue")
	expectFault(t, h.scaling("PutScalingPolicy", simplePairs("p", "ChangeInCapacity", "1", "AutoScalingGroupName", "x")...), 400, "InvalidParameterValue")
	// Shapes the rules accept: scale-in below the threshold, scale-out above it, both at once.
	for i, steps := range [][]string{{"-10:0:0", "-20:-10:-1", ":-20:-3"}, {"0:10:0", "10:20:1", "20::3"}, {":0:-1", "0::1"}, {":0:-1"}, {"0::1"}, {":-5:-2", "-5::1"}} {
		h.scaling("PutScalingPolicy", stepPairs(fmt.Sprintf("ok%d", i), "ChangeInCapacity", steps...)...).result(t, "PutScalingPolicy")
		h.scaling("DeletePolicy", "PolicyName", fmt.Sprintf("ok%d", i)).result(t, "DeletePolicy")
	}
	// Twenty step adjustments are the documented quota.
	var twenty []string
	for i := 0; i < 20; i++ {
		upper := fmt.Sprint(i + 1)
		if i == 19 {
			upper = ""
		}
		twenty = append(twenty, fmt.Sprintf("%d:%s:%d", i, upper, i))
	}
	h.scaling("PutScalingPolicy", stepPairs("twenty", "ChangeInCapacity", twenty...)...).result(t, "PutScalingPolicy")
	h.scaling("DeletePolicy", "PolicyName", "twenty").result(t, "DeletePolicy")
	twenty[19] = "19:20:19"
	expectFault(t, h.scaling("PutScalingPolicy", stepPairs("twentyone", "ChangeInCapacity", append(twenty, "20::20")...)...), 400, "LimitExceeded")
	for _, pairs := range [][]string{{"MaxRecords", "0"}, {"MaxRecords", "101"}, {"PolicyTypes.member.1", "Scheduled"}} {
		expectFault(t, h.scaling("DescribePolicies", pairs...), 400, "ValidationError")
	}
	var names []string
	for i := 1; i <= 51; i++ {
		names = append(names, fmt.Sprintf("PolicyNames.member.%d", i), "out")
	}
	expectFault(t, h.scaling("DescribePolicies", names...), 400, "ValidationError")
	if got := h.policies(names[:100]...); len(got) != 1 {
		t.Fatalf("50 names listed %d policies", len(got))
	}
	if after := asgSnapshot(h); after != before {
		t.Fatalf("a refused call changed state:\n%s\n%s", before, after)
	}
}

func TestAutoScalingPolicyQuotaAndPagination(t *testing.T) {
	h := policyFixture(t)
	for i := 0; i < asgMaxPolicies; i++ {
		h.scaling("PutScalingPolicy", simplePairs(fmt.Sprintf("p%02d", i), "ChangeInCapacity", "1")...).result(t, "PutScalingPolicy")
	}
	expectFault(t, h.scaling("PutScalingPolicy", simplePairs("over", "ChangeInCapacity", "1")...), 400, "LimitExceeded")
	// Replacing an existing policy is not a new one, and another group has its own quota.
	h.scaling("PutScalingPolicy", simplePairs("p00", "ChangeInCapacity", "2")...).result(t, "PutScalingPolicy")
	h.scaling("CreateAutoScalingGroup", groupPairs("other")...).result(t, "CreateAutoScalingGroup")
	h.scaling("PutScalingPolicy", "AutoScalingGroupName", "other", "PolicyName", "over", "AdjustmentType", "ChangeInCapacity", "ScalingAdjustment", "1").result(t, "PutScalingPolicy")
	h.scaling("DeletePolicy", "AutoScalingGroupName", "web-asg", "PolicyName", "p49").result(t, "DeletePolicy")
	h.scaling("PutScalingPolicy", simplePairs("over", "ChangeInCapacity", "1")...).result(t, "PutScalingPolicy")

	first := h.scaling("DescribePolicies").result(t, "DescribePolicies")
	if len(first.get("ScalingPolicies").all("member")) != 50 || first.get("NextToken") == nil {
		t.Fatalf("default page %d", len(first.get("ScalingPolicies").all("member")))
	}
	rest := h.scaling("DescribePolicies", "NextToken", first.get("NextToken").text).result(t, "DescribePolicies")
	if len(rest.get("ScalingPolicies").all("member")) != 1 || rest.get("NextToken") != nil {
		t.Fatalf("second page %v", rest)
	}
	var seen []string
	token := ""
	for pages := 0; pages < 30; pages++ {
		pairs := []string{"AutoScalingGroupName", "web-asg", "MaxRecords", "20"}
		if token != "" {
			pairs = append(pairs, "NextToken", token)
		}
		result := h.scaling("DescribePolicies", pairs...).result(t, "DescribePolicies")
		for _, policy := range result.get("ScalingPolicies").all("member") {
			seen = append(seen, policy.get("PolicyName").text)
		}
		if result.get("NextToken") == nil {
			break
		}
		token = result.get("NextToken").text
		// A token of this request is refused by a request with other filters.
		expectFault(t, h.scaling("DescribePolicies", "AutoScalingGroupName", "other", "NextToken", token), 400, "InvalidNextToken")
		expectFault(t, h.scaling("DescribePolicies", "NextToken", token), 400, "InvalidNextToken")
		expectFault(t, h.scaling("DescribeAutoScalingGroups", "NextToken", token), 400, "InvalidNextToken")
	}
	if len(seen) != 50 || seen[0] != "p00" || seen[49] != "over" {
		t.Fatalf("paged %d policies: %v", len(seen), seen)
	}
	expectFault(t, h.scaling("DescribePolicies", "NextToken", "nonsense"), 400, "InvalidNextToken")
}

func TestAutoScalingAdjustmentArithmeticFollowsTheDocumentedRounding(t *testing.T) {
	for _, tc := range []struct {
		kind                               string
		desired, adjustment, minimum, want int64
	}{
		{"ChangeInCapacity", 3, 5, 0, 8}, {"ChangeInCapacity", 3, -5, 0, -2}, {"ExactCapacity", 3, 5, 0, 5}, {"ExactCapacity", 3, 0, 9, 0},
		{"PercentChangeInCapacity", 10, 10, 0, 11},                                                 // the reference example: 10 percent of 10
		{"PercentChangeInCapacity", 11, 30, 0, 14},                                                 // 3.3 is rounded down to 3
		{"PercentChangeInCapacity", 14, -10, 0, 13},                                                // -1.4 is rounded up to -1
		{"PercentChangeInCapacity", 13, -30, 0, 10},                                                // -3.9 is rounded up to -3
		{"PercentChangeInCapacity", 100, 127, 0, 227}, {"PercentChangeInCapacity", 10, 127, 0, 22}, // 12.7 is rounded to 12
		{"PercentChangeInCapacity", 1, 67, 0, 2},                                                    // .67 is rounded to 1
		{"PercentChangeInCapacity", 1, -58, 0, 0},                                                   // -.58 is rounded to -1
		{"PercentChangeInCapacity", 100, -667, 0, -567}, {"PercentChangeInCapacity", 10, -67, 0, 4}, // -6.7 is rounded to -6
		{"PercentChangeInCapacity", 4, 25, 2, 6}, // the MinAdjustmentMagnitude example
		{"PercentChangeInCapacity", 4, -25, 2, 2}, {"PercentChangeInCapacity", 4, 100, 2, 8}, {"PercentChangeInCapacity", 4, -100, 2, 0},
		{"PercentChangeInCapacity", 0, 50, 0, 0}, {"PercentChangeInCapacity", 0, 50, 3, 3}, {"PercentChangeInCapacity", 5, 0, 3, 5},
		{"PercentChangeInCapacity", 200, 1, 0, 202}, {"PercentChangeInCapacity", 100, -1, 0, 99},
		{"PercentChangeInCapacity", math.MaxInt32, math.MaxInt32, 0, math.MaxInt32 + int64(math.MaxInt32)*math.MaxInt32/100},
		{"PercentChangeInCapacity", math.MaxInt32, -math.MaxInt32, 0, math.MaxInt32 - int64(math.MaxInt32)*math.MaxInt32/100},
	} {
		if got := asgTarget(tc.kind, tc.desired, tc.adjustment, tc.minimum); got != tc.want {
			t.Errorf("%s of %d by %d (minimum %d) = %d, want %d", tc.kind, tc.desired, tc.adjustment, tc.minimum, got, tc.want)
		}
	}
}

func TestAutoScalingExecutePolicyAppliesOneBoundedCapacityChange(t *testing.T) {
	h := policyFixture(t)
	execute := func(name string, extra ...string) queryReply {
		return h.scaling("ExecutePolicy", append([]string{"AutoScalingGroupName", "web-asg", "PolicyName", name}, extra...)...)
	}
	run := func(name, want string, extra ...string) {
		t.Helper()
		reply := execute(name, extra...)
		if reply.status != 200 || reply.root.name != "ExecutePolicyResponse" || reply.root.get("ExecutePolicyResult") != nil {
			t.Fatalf("ExecutePolicy %s: %d %s", name, reply.status, reply.raw)
		}
		if got := h.desired("web-asg"); got != want {
			t.Fatalf("after %s DesiredCapacity = %s, want %s", name, got, want)
		}
	}
	h.scaling("PutScalingPolicy", simplePairs("add5", "ChangeInCapacity", "5")...).result(t, "PutScalingPolicy")
	h.scaling("PutScalingPolicy", simplePairs("exact40", "ExactCapacity", "40")...).result(t, "PutScalingPolicy")
	h.scaling("PutScalingPolicy", simplePairs("pct30", "PercentChangeInCapacity", "30", "Cooldown", "10")...).result(t, "PutScalingPolicy")
	h.scaling("PutScalingPolicy", simplePairs("pct-min", "PercentChangeInCapacity", "1", "MinAdjustmentMagnitude", "4")...).result(t, "PutScalingPolicy")
	h.scaling("PutScalingPolicy", simplePairs("drop", "ChangeInCapacity", "-1000")...).result(t, "PutScalingPolicy")
	h.scaling("PutScalingPolicy", simplePairs("surge", "ExactCapacity", "5000")...).result(t, "PutScalingPolicy")
	h.scaling("PutScalingPolicy", simplePairs("off", "ChangeInCapacity", "1", "Enabled", "false")...).result(t, "PutScalingPolicy")

	run("add5", "15", "HonorCooldown", "true")
	// The change started the group's default cooldown of 60 seconds.
	before := asgSnapshot(h)
	h.now = h.now.Add(59*time.Second + 999*time.Millisecond)
	expectFault(t, execute("add5", "HonorCooldown", "true"), 400, "ScalingActivityInProgress")
	expectFault(t, execute("off"), 400, "ValidationError")
	expectFault(t, execute("add5", "MetricValue", "1", "BreachThreshold", "0"), 400, "ValidationError")
	expectFault(t, execute("add5", "MetricValue", "1"), 400, "ValidationError")
	expectFault(t, execute("missing"), 400, "ValidationError")
	if asgSnapshot(h) != before {
		t.Fatal("a refused execution changed state")
	}
	// Without HonorCooldown the policy runs inside the cooldown.
	run("exact40", "40")
	h.now = h.now.Add(time.Minute)
	// A policy's own Cooldown overrides the default: 30 percent of 40 is 12.
	run("pct30", "52", "HonorCooldown", "true")
	h.now = h.now.Add(9*time.Second + 999*time.Millisecond)
	expectFault(t, execute("add5", "HonorCooldown", "true"), 400, "ScalingActivityInProgress")
	h.now = h.now.Add(time.Millisecond)
	run("pct-min", "56", "HonorCooldown", "true") // 1 percent of 52 rounds to 1 and is raised to 4
	// After a policy without its own Cooldown the default applies again.
	h.now = h.now.Add(11 * time.Second)
	expectFault(t, execute("pct30", "HonorCooldown", "true"), 400, "ScalingActivityInProgress")
	h.now = h.now.Add(49 * time.Second)
	// A policy never leaves the limits of the group.
	run("surge", "100", "HonorCooldown", "true")
	generation := h.rows("SELECT generation FROM aws_catalog_resources WHERE kind='autoScalingGroup'")
	h.now = h.now.Add(time.Hour)
	run("surge", "100")
	// No change: nothing is rewritten and no cooldown starts.
	if got := h.rows("SELECT generation FROM aws_catalog_resources WHERE kind='autoScalingGroup'"); got != generation {
		t.Fatal("an execution that changed nothing rewrote the group")
	}
	run("drop", "0", "HonorCooldown", "true")
	h.scaling("UpdateAutoScalingGroup", "AutoScalingGroupName", "web-asg", "MinSize", "3", "MaxSize", "20").result(t, "UpdateAutoScalingGroup")
	h.now = h.now.Add(time.Hour)
	run("drop", "3")
	run("exact40", "20")
	// Enabling the policy again lets it run.
	h.scaling("PutScalingPolicy", simplePairs("off", "ChangeInCapacity", "-1")...).result(t, "PutScalingPolicy")
	run("off", "19")
	// By ARN, with and without the group name.
	arn := h.policies("PolicyNames.member.1", "add5")[0].get("PolicyARN").text
	if reply := h.scaling("ExecutePolicy", "PolicyName", arn); reply.status != 200 || h.desired("web-asg") != "20" {
		t.Fatalf("execute by ARN: %d %s", reply.status, reply.raw)
	}
	expectFault(t, h.scaling("ExecutePolicy", "AutoScalingGroupName", "nope", "PolicyName", arn), 400, "ValidationError")
	expectFault(t, h.scaling("ExecutePolicy", "PolicyName", arn+"x"), 400, "ValidationError")
	expectFault(t, h.scaling("ExecutePolicy", "PolicyName", strings.Replace(arn, "us-east-1", "ap-northeast-1", 1)), 400, "ValidationError")
	expectFault(t, h.scalingIn("ap-northeast-1", "ExecutePolicy", "PolicyName", arn), 400, "ValidationError")
	expectFault(t, h.scalingIn("ap-northeast-1", "DeletePolicy", "PolicyName", "add5"), 400, "ValidationError")
	if got := h.scalingIn("ap-northeast-1", "DescribePolicies").result(t, "DescribePolicies").get("ScalingPolicies").all("member"); len(got) != 0 {
		t.Fatalf("other Region lists %d policies", len(got))
	}
	if h.desired("web-asg") != "20" || len(h.policies()) != 7 {
		t.Fatal("a refused or foreign call changed the group")
	}
}

func TestAutoScalingStepPolicyPicksTheStepOfTheBreach(t *testing.T) {
	h := policyFixture(t, "600")
	// The reference example around a threshold of 50.
	h.scaling("PutScalingPolicy", stepPairs("out", "PercentChangeInCapacity", "0:10:0", "10:20:10", "20::30")...).result(t, "PutScalingPolicy")
	h.scaling("PutScalingPolicy", stepPairs("in", "PercentChangeInCapacity", "-10:0:0", "-20:-10:-10", ":-20:-30")...).result(t, "PutScalingPolicy")
	h.scaling("PutScalingPolicy", stepPairs("both", "ExactCapacity", ":0:7", "0::70")...).result(t, "PutScalingPolicy")
	h.scaling("PutScalingPolicy", stepPairs("upper", "ExactCapacity", ":0:33")...).result(t, "PutScalingPolicy")
	run := func(name, metric, want string) {
		t.Helper()
		h.scaling("ExecutePolicy", "PolicyName", name, "MetricValue", metric, "BreachThreshold", "50").result(t, "ExecutePolicy")
		if got := h.desired("web-asg"); got != want {
			t.Fatalf("%s at %s: DesiredCapacity = %s, want %s", name, metric, got, want)
		}
	}
	run("out", "50", "10")   // [0,10) includes the threshold itself: unchanged
	run("out", "59.9", "10") // still the first step
	run("out", "60", "11")   // the lower bound is inclusive above the threshold
	run("out", "69.999", "12")
	run("out", "70", "15") // 30 percent of 12 is 3.6, rounded down to 3
	run("out", "1e300", "19")
	run("in", "50", "19")   // (-10,0] includes the threshold: unchanged
	run("in", "40.1", "19") // the lower bound is exclusive below the threshold
	run("in", "40", "18")   // the upper bound is inclusive below the threshold
	run("in", "30.5", "17")
	run("in", "30", "12") // 30 percent of 17 is 5.1, rounded up to -5
	run("in", "-1e300", "9")
	// At the threshold the inclusive lower bound wins over the inclusive upper bound.
	run("both", "50", "70")
	run("both", "49.5", "7")
	run("both", "50.5", "70")
	run("upper", "50", "33")
	before := asgSnapshot(h)
	for _, pairs := range [][]string{
		{"PolicyName", "out", "MetricValue", "49", "BreachThreshold", "50"}, // below every step
		{"PolicyName", "in", "MetricValue", "51", "BreachThreshold", "50"},  // above every step
		{"PolicyName", "upper", "MetricValue", "50.001", "BreachThreshold", "50"},
		{"PolicyName", "out", "MetricValue", "60"},
		{"PolicyName", "out", "BreachThreshold", "50"},
		{"PolicyName", "out"},
		{"PolicyName", "out", "MetricValue", "60", "BreachThreshold", "50", "HonorCooldown", "false"},
		{"PolicyName", "out", "MetricValue", "60", "BreachThreshold", "50", "HonorCooldown", "true"},
	} {
		expectFault(t, h.scaling("ExecutePolicy", pairs...), 400, "ValidationError")
	}
	expectFault(t, h.scaling("ExecutePolicy", "PolicyName", "out", "MetricValue", "Infinity", "BreachThreshold", "50"), 400, "InvalidParameterValue")
	if asgSnapshot(h) != before {
		t.Fatal("a refused step execution changed state")
	}
	// A step policy runs inside the cooldown its own change started, and that
	// cooldown still stops a simple policy that honors it.
	h.scaling("PutScalingPolicy", simplePairs("simple", "ChangeInCapacity", "1")...).result(t, "PutScalingPolicy")
	run("out", "60", "36")
	expectFault(t, h.scaling("ExecutePolicy", "PolicyName", "simple", "HonorCooldown", "true"), 400, "ScalingActivityInProgress")
	h.now = h.now.Add(10 * time.Minute)
	h.scaling("ExecutePolicy", "PolicyName", "simple", "HonorCooldown", "true").result(t, "ExecutePolicy")
}

func TestAutoScalingDamagedPolicyRowsFailClosed(t *testing.T) {
	for _, damage := range []string{
		"UPDATE aws_catalog_resources SET document=json_remove(document,'$.Enabled') WHERE name='out'",
		"UPDATE aws_catalog_resources SET document=json_remove(document,'$.AutoScalingGroupName') WHERE name='out'",
		"UPDATE aws_catalog_resources SET document=json_set(document,'$.AdjustmentType','Doubling') WHERE name='out'",
		"UPDATE aws_catalog_resources SET document=json_set(document,'$.PolicyType','TargetTrackingScaling') WHERE name='out'",
		"UPDATE aws_catalog_resources SET document=json_set(document,'$.ScalingAdjustment','many') WHERE name='out'",
		"UPDATE aws_catalog_resources SET document=json_set(document,'$.ScalingAdjustment',99999999999) WHERE name='out'",
		"UPDATE aws_catalog_resources SET document=json_set(document,'$.Cooldown',-5) WHERE name='out'",
		"UPDATE aws_catalog_resources SET document=json_set(document,'$.MinAdjustmentMagnitude',-5) WHERE name='out'",
		"UPDATE aws_catalog_resources SET document=json_remove(document,'$.StepAdjustments') WHERE name='steps'",
		"UPDATE aws_catalog_resources SET document=json_set(document,'$.StepAdjustments',json('[]')) WHERE name='steps'",
		"UPDATE aws_catalog_resources SET document=json_set(document,'$.StepAdjustments',json('[7]')) WHERE name='steps'",
		"UPDATE aws_catalog_resources SET document=json_set(document,'$.StepAdjustments[0].MetricIntervalLowerBound','low') WHERE name='steps'",
		"UPDATE aws_catalog_resources SET document=json_set(document,'$.StepAdjustments[0].MetricIntervalUpperBound','high') WHERE name='steps'",
		"UPDATE aws_catalog_resources SET document=json_set(document,'$.StepAdjustments[0].MetricIntervalUpperBound',-4) WHERE name='steps'",
		"UPDATE aws_catalog_resources SET document=json_remove(document,'$.StepAdjustments[0].ScalingAdjustment') WHERE name='steps'",
		"UPDATE aws_catalog_resources SET document=json_set(document,'$.StepAdjustments[0].ScalingAdjustment',99999999999) WHERE name='steps'",
	} {
		h := policyFixture(t)
		h.scaling("PutScalingPolicy", simplePairs("out", "ChangeInCapacity", "1", "Cooldown", "5", "MinAdjustmentMagnitude", "1")...).result(t, "PutScalingPolicy")
		h.scaling("PutScalingPolicy", stepPairs("steps", "ChangeInCapacity", "0:10:1", "10::2")...).result(t, "PutScalingPolicy")
		inject(t, h.db, damage)
		before := asgSnapshot(h)
		name := "out"
		pairs := []string{"PolicyName", name}
		if strings.Contains(damage, "'steps'") {
			name, pairs = "steps", []string{"PolicyName", "steps", "MetricValue", "5", "BreachThreshold", "0"}
		}
		for _, reply := range []queryReply{h.scaling("ExecutePolicy", pairs...), h.scaling("DescribePolicies")} {
			if reply.status != 500 || reply.code() != "InternalFailure" {
				t.Errorf("after %q: %d %s", damage, reply.status, reply.raw)
			}
		}
		if asgSnapshot(h) != before {
			t.Fatalf("a failed call changed a damaged policy after %q", damage)
		}
		// A damaged policy can be replaced or deleted.
		h.scaling("PutScalingPolicy", simplePairs(name, "ChangeInCapacity", "1")...).result(t, "PutScalingPolicy")
		h.scaling("ExecutePolicy", "PolicyName", name).result(t, "ExecutePolicy")
		h.scaling("DeletePolicy", "PolicyName", name).result(t, "DeletePolicy")
	}
}
