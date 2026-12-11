package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

func (h *harness) scalingIn(region, action string, pairs ...string) queryReply {
	h.t.Helper()
	form := url.Values{"Action": {action}, "Version": {"2011-01-01"}}
	for i := 0; i+1 < len(pairs); i += 2 {
		form.Add(pairs[i], pairs[i+1])
	}
	req := httptest.NewRequest("POST", "/", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	sign(req, "autoscaling", region)
	return h.send(req)
}

// groupPairs is a minimal group; a member given in extra replaces the default.
func groupPairs(name string, extra ...string) []string {
	pairs := []string{"AutoScalingGroupName", name}
	for _, base := range [][2]string{{"LaunchConfigurationName", "web"}, {"MinSize", "1"}, {"MaxSize", "10"}} {
		given := false
		for i := 0; i+1 < len(extra); i += 2 {
			given = given || extra[i] == base[0]
		}
		if !given {
			pairs = append(pairs, base[0], base[1])
		}
	}
	return append(pairs, extra...)
}

// asgFixture creates the launch configuration the group tests reference. The
// clock has non-zero milliseconds so that timestamps cannot round unnoticed.
func asgFixture(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, autoScaling)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	h.scaling("CreateLaunchConfiguration", launchPairs("web")...).result(t, "CreateLaunchConfiguration")
	return h
}

func (h *harness) groups(pairs ...string) []*xnode {
	h.t.Helper()
	return h.scaling("DescribeAutoScalingGroups", pairs...).result(h.t, "DescribeAutoScalingGroups").get("AutoScalingGroups").all("member")
}

func (h *harness) group(name string) *xnode {
	h.t.Helper()
	found := h.groups("AutoScalingGroupNames.member.1", name)
	if len(found) != 1 {
		h.t.Fatalf("group %s: %d found", name, len(found))
	}
	return found[0]
}

func (h *harness) desired(name string) string {
	h.t.Helper()
	return h.group(name).get("DesiredCapacity").text
}

// asgSnapshot is every stored Auto Scaling row with its generation.
func asgSnapshot(h *harness) string {
	h.t.Helper()
	var sum sql.NullString
	if err := h.db.QueryRow("SELECT group_concat(arn || document || tags || generation, '|') FROM (SELECT * FROM aws_catalog_resources ORDER BY seq)").Scan(&sum); err != nil {
		h.t.Fatal(err)
	}
	return sum.String
}

func TestAutoScalingGroupLifecycleOverTheWire(t *testing.T) {
	h := asgFixture(t)
	created := h.scaling("CreateAutoScalingGroup", groupPairs("web-asg", "DesiredCapacity", "2", "DefaultCooldown", "120",
		"AvailabilityZones.member.1", "us-east-1a", "AvailabilityZones.member.2", "us-east-1b", "VPCZoneIdentifier", "subnet-1,subnet-2",
		"HealthCheckType", "EC2,ELB", "HealthCheckGracePeriod", "30", "PlacementGroup", "pg", "TerminationPolicies.member.1", "OldestInstance",
		"TerminationPolicies.member.2", "arn:aws:lambda:us-east-1:000000000000:function:pick:prod", "NewInstancesProtectedFromScaleIn", "true",
		"CapacityRebalance", "true", "MaxInstanceLifetime", "86400", "Context", "ctx", "DesiredCapacityType", "units", "DefaultInstanceWarmup", "60",
		"Tags.member.1.Key", "team", "Tags.member.1.Value", "web", "Tags.member.1.PropagateAtLaunch", "true",
		"Tags.member.1.ResourceId", "web-asg", "Tags.member.1.ResourceType", "auto-scaling-group", "Tags.member.2.Key", "bare")...)
	if created.status != 200 || created.root.name != "CreateAutoScalingGroupResponse" || created.root.get("CreateAutoScalingGroupResult") != nil ||
		created.root.attrs["xmlns"] != "http://autoscaling.amazonaws.com/doc/2011-01-01/" {
		t.Fatalf("create %d %s", created.status, created.raw)
	}
	g := h.group("web-asg")
	arn := g.get("AutoScalingGroupARN").text
	if !regexp.MustCompile(`^arn:aws:autoscaling:us-east-1:000000000000:autoScalingGroup:[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}:autoScalingGroupName/web-asg$`).MatchString(arn) {
		t.Fatalf("ARN %s", arn)
	}
	for member, want := range map[string]string{"AutoScalingGroupName": "web-asg", "LaunchConfigurationName": "web", "MinSize": "1", "MaxSize": "10", "DesiredCapacity": "2",
		"DefaultCooldown": "120", "HealthCheckType": "EC2,ELB", "HealthCheckGracePeriod": "30", "PlacementGroup": "pg", "VPCZoneIdentifier": "subnet-1,subnet-2",
		"NewInstancesProtectedFromScaleIn": "true", "CapacityRebalance": "true", "MaxInstanceLifetime": "86400", "Context": "ctx", "DesiredCapacityType": "units",
		"DefaultInstanceWarmup": "60", "CreatedTime": "2026-11-06T12:00:00.123Z"} {
		if got := g.get(member); got == nil || got.text != want {
			t.Errorf("%s = %v, want %s", member, got, want)
		}
	}
	zones, policies, tags := g.get("AvailabilityZones").all("member"), g.get("TerminationPolicies").all("member"), g.get("Tags").all("member")
	if len(zones) != 2 || zones[1].text != "us-east-1b" || len(policies) != 2 || policies[0].text != "OldestInstance" || len(tags) != 2 {
		t.Fatalf("lists %s", h.scaling("DescribeAutoScalingGroups").raw)
	}
	if tags[0].get("Key").text != "team" || tags[0].get("Value").text != "web" || tags[0].get("PropagateAtLaunch").text != "true" ||
		tags[0].get("ResourceId").text != "web-asg" || tags[0].get("ResourceType").text != "auto-scaling-group" ||
		tags[1].get("Key").text != "bare" || tags[1].get("Value").text != "" || tags[1].get("PropagateAtLaunch") != nil || tags[1].get("ResourceId").text != "web-asg" {
		t.Fatalf("tags %s", h.scaling("DescribeAutoScalingGroups").raw)
	}
	// Nothing is launched: no instance, load balancer, process, metric or role is reported.
	for _, empty := range []string{"Instances", "LoadBalancerNames", "TargetGroupARNs", "SuspendedProcesses", "EnabledMetrics", "TrafficSources"} {
		if node := g.get(empty); node == nil || len(node.kids) != 0 {
			t.Errorf("%s = %v, want an empty list", empty, node)
		}
	}
	for _, absent := range []string{"ServiceLinkedRoleARN", "LaunchTemplate", "MixedInstancesPolicy", "Status", "WarmPoolSize", "PredictedCapacity", "CooldownUntil"} {
		if g.get(absent) != nil {
			t.Errorf("%s is reported", absent)
		}
	}
	if without := h.groups("IncludeInstances", "false")[0]; without.get("Instances") != nil || without.get("AutoScalingGroupName").text != "web-asg" {
		t.Fatalf("IncludeInstances=false %v", without)
	}
	if with := h.groups("IncludeInstances", "true")[0]; with.get("Instances") == nil {
		t.Fatal("IncludeInstances=true omits Instances")
	}

	// Documented defaults of a minimal group.
	h.scaling("CreateAutoScalingGroup", groupPairs("plain")...).result(t, "CreateAutoScalingGroup")
	plain := h.group("plain")
	for member, want := range map[string]string{"DesiredCapacity": "1", "DefaultCooldown": "300", "HealthCheckType": "EC2", "HealthCheckGracePeriod": "0", "NewInstancesProtectedFromScaleIn": "false"} {
		if got := plain.get(member); got == nil || got.text != want {
			t.Errorf("default %s = %v, want %s", member, got, want)
		}
	}
	if defaults := plain.get("TerminationPolicies").all("member"); len(defaults) != 1 || defaults[0].text != "Default" || len(plain.get("AvailabilityZones").kids) != 0 ||
		len(plain.get("Tags").kids) != 0 || plain.get("PlacementGroup") != nil || plain.get("MaxInstanceLifetime") != nil || plain.get("DefaultInstanceWarmup") != nil {
		t.Fatalf("defaults %v", plain)
	}
	expectFault(t, h.scaling("CreateAutoScalingGroup", groupPairs("plain")...), 400, "AlreadyExists")

	// Update changes only what it names and clears what the reference says it clears.
	h.scaling("CreateLaunchConfiguration", launchPairs("web-v2")...).result(t, "CreateLaunchConfiguration")
	updated := h.scaling("UpdateAutoScalingGroup", "AutoScalingGroupName", "web-asg", "LaunchConfigurationName", "web-v2", "PlacementGroup", "",
		"MaxInstanceLifetime", "0", "DefaultInstanceWarmup", "-1", "HealthCheckType", "EC2", "AvailabilityZones.member.1", "us-east-1c", "CapacityRebalance", "false")
	if updated.status != 200 || updated.root.name != "UpdateAutoScalingGroupResponse" {
		t.Fatalf("update %d %s", updated.status, updated.raw)
	}
	g = h.group("web-asg")
	if g.get("LaunchConfigurationName").text != "web-v2" || g.get("PlacementGroup") != nil || g.get("MaxInstanceLifetime") != nil || g.get("DefaultInstanceWarmup") != nil ||
		g.get("HealthCheckType").text != "EC2" || len(g.get("AvailabilityZones").all("member")) != 1 || g.get("CapacityRebalance").text != "false" ||
		g.get("DesiredCapacity").text != "2" || g.get("Context").text != "ctx" || g.get("AutoScalingGroupARN").text != arn || len(g.get("Tags").all("member")) != 2 {
		t.Fatalf("after update %s", h.scaling("DescribeAutoScalingGroups").raw)
	}
	// Everything Describe returns that Update accepts round-trips.
	h.scaling("UpdateAutoScalingGroup", "AutoScalingGroupName", "web-asg", "MinSize", "1", "MaxSize", "10", "DesiredCapacity", "2", "DefaultCooldown", "120",
		"HealthCheckGracePeriod", "30", "VPCZoneIdentifier", "subnet-1,subnet-2", "TerminationPolicies.member.1", "OldestInstance",
		"NewInstancesProtectedFromScaleIn", "true", "Context", "ctx", "DesiredCapacityType", "units").result(t, "UpdateAutoScalingGroup")

	// A launch configuration a group references cannot be deleted.
	expectFault(t, h.scaling("DeleteLaunchConfiguration", "LaunchConfigurationName", "web-v2"), 400, "ResourceInUse")
	expectFault(t, h.scaling("DeleteLaunchConfiguration", "LaunchConfigurationName", "web"), 400, "ResourceInUse")
	if len(h.scaling("DescribeLaunchConfigurations").result(t, "DescribeLaunchConfigurations").get("LaunchConfigurations").all("member")) != 2 {
		t.Fatal("a refused delete removed a launch configuration")
	}

	// Delete removes the group and its policies; the name is free again and gets a new ARN.
	h.scaling("PutScalingPolicy", "AutoScalingGroupName", "web-asg", "PolicyName", "out", "AdjustmentType", "ChangeInCapacity", "ScalingAdjustment", "1").result(t, "PutScalingPolicy")
	deleted := h.scaling("DeleteAutoScalingGroup", "AutoScalingGroupName", "web-asg", "ForceDelete", "true")
	if deleted.status != 200 || deleted.root.name != "DeleteAutoScalingGroupResponse" {
		t.Fatalf("delete %d %s", deleted.status, deleted.raw)
	}
	if left := h.groups(); len(left) != 1 || h.rows("SELECT count(*) FROM aws_catalog_resources WHERE kind='scalingPolicy'") != 0 {
		t.Fatalf("after delete: %d groups", len(left))
	}
	expectFault(t, h.scaling("DeleteAutoScalingGroup", "AutoScalingGroupName", "web-asg"), 400, "ValidationError")
	expectFault(t, h.scaling("UpdateAutoScalingGroup", "AutoScalingGroupName", "web-asg", "MaxSize", "3"), 400, "ValidationError")
	expectFault(t, h.scaling("SetDesiredCapacity", "AutoScalingGroupName", "web-asg", "DesiredCapacity", "1"), 400, "ValidationError")
	h.scaling("DeleteLaunchConfiguration", "LaunchConfigurationName", "web-v2").result(t, "DeleteLaunchConfiguration")
	h.scaling("CreateAutoScalingGroup", groupPairs("web-asg")...).result(t, "CreateAutoScalingGroup")
	if again := h.group("web-asg").get("AutoScalingGroupARN").text; again == arn {
		t.Fatal("a recreated group reuses the ARN of the deleted one")
	}
	// Unknown names select nothing.
	if got := h.groups("AutoScalingGroupNames.member.1", "missing"); len(got) != 0 {
		t.Fatalf("unknown name listed %d groups", len(got))
	}
}

func TestAutoScalingGroupRefusalsChangeNothing(t *testing.T) {
	h := asgFixture(t)
	h.scaling("CreateAutoScalingGroup", groupPairs("web-asg", "DesiredCapacity", "5")...).result(t, "CreateAutoScalingGroup")
	before := asgSnapshot(h)
	create := func(name string, extra ...string) queryReply {
		return h.scaling("CreateAutoScalingGroup", groupPairs(name, extra...)...)
	}
	update := func(extra ...string) queryReply {
		return h.scaling("UpdateAutoScalingGroup", append([]string{"AutoScalingGroupName", "web-asg"}, extra...)...)
	}
	// The documented name rule: ASCII 33 to 126 and no colon.
	for _, name := range []string{"has space", "co:lon", "tab\tname", "del\x7f", "café"} {
		expectFault(t, create(name), 400, "ValidationError")
	}
	h.scaling("CreateAutoScalingGroup", groupPairs("!~punct/@#")...).result(t, "CreateAutoScalingGroup")
	h.scaling("DeleteAutoScalingGroup", "AutoScalingGroupName", "!~punct/@#").result(t, "DeleteAutoScalingGroup")
	for _, pairs := range [][]string{
		{"LaunchTemplate.LaunchTemplateName", "template"}, {"MixedInstancesPolicy.LaunchTemplate.LaunchTemplateSpecification.LaunchTemplateName", "template"},
		{"InstanceId", "i-0123456789abcdef0"}, {"LoadBalancerNames.member.1", "elb"}, {"TargetGroupARNs.member.1", "arn:aws:elasticloadbalancing:us-east-1:000000000000:targetgroup/t/1"},
		{"TrafficSources.member.1.Identifier", "x"}, {"LifecycleHookSpecificationList.member.1.LifecycleHookName", "hook", "LifecycleHookSpecificationList.member.1.LifecycleTransition", "autoscaling:EC2_INSTANCE_LAUNCHING"},
		{"ServiceLinkedRoleARN", "arn:aws:iam::000000000000:role/aws-service-role/autoscaling.amazonaws.com/AWSServiceRoleForAutoScaling"},
		{"InstanceMaintenancePolicy.MinHealthyPercentage", "90"}, {"AvailabilityZoneDistribution.CapacityDistributionStrategy", "balanced-only"},
		{"AvailabilityZoneImpairmentPolicy.ZonalShiftEnabled", "true"}, {"SkipZonalShiftValidation", "true"},
		{"CapacityReservationSpecification.CapacityReservationPreference", "default"}, {"InstanceLifecyclePolicy.RetentionTriggers.TerminateHookAbandon", "retain"},
	} {
		if reply := create("refused", pairs...); reply.status != 400 || reply.code() != "ValidationError" {
			t.Errorf("create with %s: %d %s", pairs[0], reply.status, reply.raw)
		}
		if pairs[0] == "InstanceId" || strings.HasPrefix(pairs[0], "LoadBalancer") || strings.HasPrefix(pairs[0], "TargetGroup") || strings.HasPrefix(pairs[0], "TrafficSources") || strings.HasPrefix(pairs[0], "LifecycleHook") {
			continue // not members of UpdateAutoScalingGroup
		}
		if reply := update(pairs...); reply.status != 400 || reply.code() != "ValidationError" {
			t.Errorf("update with %s: %d %s", pairs[0], reply.status, reply.raw)
		}
	}
	for _, pairs := range [][]string{
		{"MinSize", "-1"}, {"MaxSize", "2147483648"}, {"MinSize", "11"}, {"MaxSize", "0"}, {"DesiredCapacity", "0"}, {"DesiredCapacity", "11"},
		{"DefaultCooldown", "-1"}, {"HealthCheckGracePeriod", "-1"}, {"DefaultInstanceWarmup", "-2"}, {"DefaultInstanceWarmup", "2147483648"},
		{"MaxInstanceLifetime", "86399"}, {"MaxInstanceLifetime", "-1"}, {"MaxInstanceLifetime", "2147483648"},
		{"HealthCheckType", "EC2,PING"}, {"HealthCheckType", "ec2"}, {"DesiredCapacityType", "gpu"},
		{"TerminationPolicies.member.1", "Random"}, {"TerminationPolicies.member.1", "arn:aws:lambda:us-east-1:000000000000:function:no-alias"},
	} {
		if reply := create("refused", pairs...); reply.status != 400 || reply.code() != "ValidationError" {
			t.Errorf("create with %v: %d %s", pairs, reply.status, reply.raw)
		}
		if reply := update(pairs...); reply.status != 400 || reply.code() != "ValidationError" {
			t.Errorf("update with %v: %d %s", pairs, reply.status, reply.raw)
		}
	}
	expectFault(t, h.scaling("CreateAutoScalingGroup", "AutoScalingGroupName", "no-launch", "MinSize", "1", "MaxSize", "2"), 400, "ValidationError")
	expectFault(t, h.scaling("CreateAutoScalingGroup", "AutoScalingGroupName", "no-sizes", "LaunchConfigurationName", "web"), 400, "InvalidParameterValue")
	expectFault(t, h.scaling("CreateAutoScalingGroup", "AutoScalingGroupName", "ghost", "LaunchConfigurationName", "missing", "MinSize", "1", "MaxSize", "2"), 400, "ValidationError")
	expectFault(t, update("LaunchConfigurationName", "missing", "MaxSize", "20"), 400, "ValidationError")
	expectFault(t, update("Unknown", "x"), 400, "InvalidParameterValue")
	// Tag restrictions.
	for _, pairs := range [][]string{
		{"Tags.member.1.Key", "aws:reserved"}, {"Tags.member.1.Key", "AWS:reserved"}, {"Tags.member.1.Key", "aWs:"},
		{"Tags.member.1.Key", "a", "Tags.member.1.Value", "aws:value"}, {"Tags.member.1.Key", "a", "Tags.member.1.Value", "Aws:value"},
		{"Tags.member.1.Key", "a", "Tags.member.2.Key", "a"},
		{"Tags.member.1.Key", "a", "Tags.member.1.ResourceId", "other"}, {"Tags.member.1.Key", "a", "Tags.member.1.ResourceType", "launch-configuration"},
	} {
		expectFault(t, create("tagged", pairs...), 400, "ValidationError")
	}
	expectFault(t, create("tagged", "Tags.member.1.Key", strings.Repeat("k", 129)), 400, "InvalidParameterValue")
	var many []string
	for i := 1; i <= 51; i++ {
		many = append(many, fmt.Sprintf("Tags.member.%d.Key", i), fmt.Sprintf("k%d", i))
	}
	expectFault(t, create("tagged", many...), 400, "LimitExceeded")
	// Only the prefix is reserved: "aws" without the colon and "aws:" inside a key or value are ordinary text.
	create("tagged", append(many[:96], "Tags.member.49.Key", "awsome", "Tags.member.49.Value", "x-aws:y", "Tags.member.50.Key", "my:aws:key", "Tags.member.50.Value", "aws")...).result(t, "CreateAutoScalingGroup")
	h.scaling("DeleteAutoScalingGroup", "AutoScalingGroupName", "tagged").result(t, "DeleteAutoScalingGroup")
	// Describe input.
	for _, pairs := range [][]string{
		{"MaxRecords", "0"}, {"MaxRecords", "101"}, {"Filters.member.1.Name", "name", "Filters.member.1.Values.member.1", "x"},
		{"Filters.member.1.Name", "tag:", "Filters.member.1.Values.member.1", "x"}, {"Filters.member.1.Name", "tag-key"},
		{"MaxRecords", "1", "AutoScalingGroupNames.member.1", "a", "AutoScalingGroupNames.member.2", "b"},
	} {
		expectFault(t, h.scaling("DescribeAutoScalingGroups", pairs...), 400, "ValidationError")
	}
	var names []string
	for i := 1; i <= 51; i++ {
		names = append(names, fmt.Sprintf("AutoScalingGroupNames.member.%d", i), "web-asg")
	}
	expectFault(t, h.scaling("DescribeAutoScalingGroups", names...), 400, "ValidationError")
	if got := h.groups(append(names, "MaxRecords", "51")...); len(got) != 1 {
		t.Fatalf("51 names with MaxRecords 51 listed %d", len(got))
	}
	if after := asgSnapshot(h); after != before {
		t.Fatalf("a refused call changed state:\n%s\n%s", before, after)
	}
}

func TestAutoScalingDesiredCapacityStaysInsideTheLimitsAndHonorsCooldowns(t *testing.T) {
	h := asgFixture(t)
	h.scaling("CreateAutoScalingGroup", groupPairs("web-asg", "MinSize", "2", "MaxSize", "6", "DefaultCooldown", "60")...).result(t, "CreateAutoScalingGroup")
	set := func(capacity string, extra ...string) queryReply {
		return h.scaling("SetDesiredCapacity", append([]string{"AutoScalingGroupName", "web-asg", "DesiredCapacity", capacity}, extra...)...)
	}
	// A new group is not cooling down.
	first := set("4", "HonorCooldown", "true")
	if first.status != 200 || first.root.name != "SetDesiredCapacityResponse" || h.desired("web-asg") != "4" {
		t.Fatalf("set %d %s", first.status, first.raw)
	}
	before := asgSnapshot(h)
	expectFault(t, set("1"), 400, "ValidationError")
	expectFault(t, set("7"), 400, "ValidationError")
	expectFault(t, set("-1"), 400, "ValidationError")
	expectFault(t, set("2147483648"), 400, "ValidationError")
	expectFault(t, h.scaling("SetDesiredCapacity", "AutoScalingGroupName", "web-asg"), 400, "InvalidParameterValue")
	// The change started a cooldown of DefaultCooldown seconds, evaluated on read.
	h.now = h.now.Add(59*time.Second + 999*time.Millisecond)
	expectFault(t, set("5", "HonorCooldown", "true"), 400, "ScalingActivityInProgress")
	if asgSnapshot(h) != before {
		t.Fatal("a refused capacity change altered the group")
	}
	h.now = h.now.Add(time.Millisecond)
	set("5", "HonorCooldown", "true").result(t, "SetDesiredCapacity")
	// A second period behaves like the first, and manual scaling ignores it by default.
	h.now = h.now.Add(30 * time.Second)
	expectFault(t, set("6", "HonorCooldown", "true"), 400, "ScalingActivityInProgress")
	set("6", "HonorCooldown", "false").result(t, "SetDesiredCapacity")
	h.now = h.now.Add(59 * time.Second)
	expectFault(t, set("3", "HonorCooldown", "true"), 400, "ScalingActivityInProgress")
	set("3").result(t, "SetDesiredCapacity")
	// Setting the capacity the group already has is no change and starts no cooldown.
	h.now = h.now.Add(time.Hour)
	generation := h.rows("SELECT generation FROM aws_catalog_resources WHERE kind='autoScalingGroup'")
	set("3").result(t, "SetDesiredCapacity")
	set("4", "HonorCooldown", "true").result(t, "SetDesiredCapacity")
	if got := h.rows("SELECT generation FROM aws_catalog_resources WHERE kind='autoScalingGroup'"); got != generation+1 {
		t.Fatalf("generation %d -> %d: the unchanged capacity was rewritten", generation, got)
	}

	// UpdateAutoScalingGroup: new limits without DesiredCapacity move it to the bound.
	h.now = h.now.Add(time.Hour)
	h.scaling("UpdateAutoScalingGroup", "AutoScalingGroupName", "web-asg", "MinSize", "5").result(t, "UpdateAutoScalingGroup")
	if h.desired("web-asg") != "5" {
		t.Fatalf("raised MinSize left DesiredCapacity %s", h.desired("web-asg"))
	}
	expectFault(t, set("6", "HonorCooldown", "true"), 400, "ScalingActivityInProgress")
	h.now = h.now.Add(time.Minute)
	h.scaling("UpdateAutoScalingGroup", "AutoScalingGroupName", "web-asg", "MinSize", "0", "MaxSize", "3", "DefaultCooldown", "10").result(t, "UpdateAutoScalingGroup")
	if h.desired("web-asg") != "3" {
		t.Fatalf("lowered MaxSize left DesiredCapacity %s", h.desired("web-asg"))
	}
	h.now = h.now.Add(9 * time.Second)
	expectFault(t, set("2", "HonorCooldown", "true"), 400, "ScalingActivityInProgress")
	h.now = h.now.Add(time.Second)
	// With DesiredCapacity the limits are checked, not applied silently.
	expectFault(t, h.scaling("UpdateAutoScalingGroup", "AutoScalingGroupName", "web-asg", "MaxSize", "2", "DesiredCapacity", "3"), 400, "ValidationError")
	expectFault(t, h.scaling("UpdateAutoScalingGroup", "AutoScalingGroupName", "web-asg", "MinSize", "4"), 400, "ValidationError")
	// An update that leaves the capacity alone starts no cooldown.
	h.scaling("UpdateAutoScalingGroup", "AutoScalingGroupName", "web-asg", "MaxSize", "8", "DesiredCapacity", "3").result(t, "UpdateAutoScalingGroup")
	set("8", "HonorCooldown", "true").result(t, "SetDesiredCapacity")
	g := h.group("web-asg")
	if g.get("MinSize").text != "0" || g.get("MaxSize").text != "8" || g.get("DesiredCapacity").text != "8" || len(g.get("Instances").kids) != 0 {
		t.Fatalf("final group %v", g)
	}
}

func TestAutoScalingGroupsPageFilterAndStayInTheirRegion(t *testing.T) {
	h := asgFixture(t)
	for i := 0; i < 7; i++ {
		tag := "blue"
		if i%2 == 1 {
			tag = "green"
		}
		h.scaling("CreateAutoScalingGroup", groupPairs(fmt.Sprintf("g%d", i), "Tags.member.1.Key", "color", "Tags.member.1.Value", tag,
			"Tags.member.2.Key", fmt.Sprintf("only%d", i), "Tags.member.2.Value", "x")...).result(t, "CreateAutoScalingGroup")
	}
	page := func(pairs ...string) ([]string, string) {
		t.Helper()
		result := h.scaling("DescribeAutoScalingGroups", pairs...).result(t, "DescribeAutoScalingGroups")
		var names []string
		for _, g := range result.get("AutoScalingGroups").all("member") {
			names = append(names, g.get("AutoScalingGroupName").text)
		}
		token := ""
		if node := result.get("NextToken"); node != nil {
			token = node.text
		}
		return names, token
	}
	first, token := page("MaxRecords", "3")
	second, token2 := page("MaxRecords", "3", "NextToken", token)
	third, token3 := page("MaxRecords", "3", "NextToken", token2)
	if strings.Join(first, ",") != "g0,g1,g2" || strings.Join(second, ",") != "g3,g4,g5" || strings.Join(third, ",") != "g6" || token == "" || token3 != "" {
		t.Fatalf("pages %v %v %v", first, second, third)
	}
	// A page that ends exactly at the last group has no token.
	if all, end := page("MaxRecords", "7"); len(all) != 7 || end != "" {
		t.Fatalf("exact page %v %q", all, end)
	}
	// A token is bound to its operation, Region and filters.
	expectFault(t, h.scaling("DescribeAutoScalingGroups", "NextToken", token, "AutoScalingGroupNames.member.1", "g0"), 400, "InvalidNextToken")
	expectFault(t, h.scaling("DescribePolicies", "NextToken", token), 400, "InvalidNextToken")
	expectFault(t, h.scalingIn("ap-northeast-1", "DescribeAutoScalingGroups", "NextToken", token), 400, "InvalidNextToken")
	for _, bad := range []string{"nonsense", "!!!", "YWJj", "YWJjOjE"} {
		expectFault(t, h.scaling("DescribeAutoScalingGroups", "NextToken", bad), 400, "InvalidNextToken")
	}
	// Filters: values of one filter are alternatives, filters combine.
	filtered := func(pairs ...string) string {
		t.Helper()
		names, _ := page(pairs...)
		return strings.Join(names, ",")
	}
	if got := filtered("Filters.member.1.Name", "tag:color", "Filters.member.1.Values.member.1", "green"); got != "g1,g3,g5" {
		t.Fatalf("tag:color=green: %s", got)
	}
	if got := filtered("Filters.member.1.Name", "tag-key", "Filters.member.1.Values.member.1", "only2", "Filters.member.1.Values.member.2", "only5"); got != "g2,g5" {
		t.Fatalf("tag-key: %s", got)
	}
	if got := filtered("Filters.member.1.Name", "tag-value", "Filters.member.1.Values.member.1", "blue"); got != "g0,g2,g4,g6" {
		t.Fatalf("tag-value: %s", got)
	}
	if got := filtered("Filters.member.1.Name", "tag-key", "Filters.member.1.Values.member.1", "only2", "Filters.member.1.Values.member.2", "only3",
		"Filters.member.2.Name", "tag:color", "Filters.member.2.Values.member.1", "green"); got != "g3" {
		t.Fatalf("combined filters: %s", got)
	}
	// A tag key is not a tag value, and tag:<key> compares the value of that key only.
	if got := filtered("Filters.member.1.Name", "tag-value", "Filters.member.1.Values.member.1", "color"); got != "" {
		t.Fatalf("tag-value matched a key: %s", got)
	}
	if got := filtered("Filters.member.1.Name", "tag:only1", "Filters.member.1.Values.member.1", "green"); got != "" {
		t.Fatalf("tag:only1=green matched: %s", got)
	}
	if got := filtered("AutoScalingGroupNames.member.1", "g4", "AutoScalingGroupNames.member.2", "g1", "AutoScalingGroupNames.member.3", "nope"); got != "g1,g4" {
		t.Fatalf("names: %s", got)
	}

	// The other Region sees nothing and has its own launch configurations and names.
	if got := h.scalingIn("ap-northeast-1", "DescribeAutoScalingGroups").result(t, "DescribeAutoScalingGroups").get("AutoScalingGroups").all("member"); len(got) != 0 {
		t.Fatalf("other Region lists %d groups", len(got))
	}
	expectFault(t, h.scalingIn("ap-northeast-1", "CreateAutoScalingGroup", groupPairs("g0")...), 400, "ValidationError")
	expectFault(t, h.scalingIn("ap-northeast-1", "SetDesiredCapacity", "AutoScalingGroupName", "g0", "DesiredCapacity", "2"), 400, "ValidationError")
	expectFault(t, h.scalingIn("ap-northeast-1", "PutScalingPolicy", "AutoScalingGroupName", "g0", "PolicyName", "p", "AdjustmentType", "ExactCapacity", "ScalingAdjustment", "1"), 400, "ValidationError")
	h.scalingIn("ap-northeast-1", "CreateLaunchConfiguration", launchPairs("web")...).result(t, "CreateLaunchConfiguration")
	h.scalingIn("ap-northeast-1", "CreateAutoScalingGroup", groupPairs("g0", "MaxSize", "20")...).result(t, "CreateAutoScalingGroup")
	h.scalingIn("ap-northeast-1", "SetDesiredCapacity", "AutoScalingGroupName", "g0", "DesiredCapacity", "9").result(t, "SetDesiredCapacity")
	h.scalingIn("ap-northeast-1", "DeleteAutoScalingGroup", "AutoScalingGroupName", "g0").result(t, "DeleteAutoScalingGroup")
	if h.desired("g0") != "1" || len(h.groups()) != 7 {
		t.Fatal("a call in the other Region changed this Region")
	}
	tokyo := h.scalingIn("ap-northeast-1", "DescribeLaunchConfigurations").result(t, "DescribeLaunchConfigurations").get("LaunchConfigurations").all("member")
	if len(tokyo) != 1 || !strings.Contains(tokyo[0].get("LaunchConfigurationARN").text, ":ap-northeast-1:") {
		t.Fatalf("other Region launch configurations %v", tokyo)
	}
	// A group in another Region does not hold a launch configuration here.
	h.scalingIn("ap-northeast-1", "CreateAutoScalingGroup", groupPairs("holder")...).result(t, "CreateAutoScalingGroup")
	for i := 0; i < 7; i++ {
		h.scaling("DeleteAutoScalingGroup", "AutoScalingGroupName", fmt.Sprintf("g%d", i)).result(t, "DeleteAutoScalingGroup")
	}
	h.scaling("DeleteLaunchConfiguration", "LaunchConfigurationName", "web").result(t, "DeleteLaunchConfiguration")
	expectFault(t, h.scalingIn("ap-northeast-1", "DeleteLaunchConfiguration", "LaunchConfigurationName", "web"), 400, "ResourceInUse")
}

func TestAutoScalingGroupQuotaCountsLiveGroupsPerRegion(t *testing.T) {
	h := asgFixture(t)
	for i := 0; i < asgMaxGroups; i++ {
		h.scaling("CreateAutoScalingGroup", groupPairs(fmt.Sprintf("g%03d", i))...).result(t, "CreateAutoScalingGroup")
	}
	expectFault(t, h.scaling("CreateAutoScalingGroup", groupPairs("over")...), 400, "LimitExceeded")
	if h.rows("SELECT count(*) FROM aws_catalog_resources WHERE kind='autoScalingGroup'") != asgMaxGroups {
		t.Fatal("a refused create stored a group")
	}
	// The quota is per Region and a deleted group frees a place.
	h.scalingIn("ap-northeast-1", "CreateLaunchConfiguration", launchPairs("web")...).result(t, "CreateLaunchConfiguration")
	h.scalingIn("ap-northeast-1", "CreateAutoScalingGroup", groupPairs("over")...).result(t, "CreateAutoScalingGroup")
	h.scaling("DeleteAutoScalingGroup", "AutoScalingGroupName", "g000").result(t, "DeleteAutoScalingGroup")
	h.scaling("CreateAutoScalingGroup", groupPairs("over")...).result(t, "CreateAutoScalingGroup")
	// The default page is 50 groups and the largest 100.
	first := h.scaling("DescribeAutoScalingGroups").result(t, "DescribeAutoScalingGroups")
	if len(first.get("AutoScalingGroups").all("member")) != 50 || first.get("NextToken") == nil {
		t.Fatalf("default page %d", len(first.get("AutoScalingGroups").all("member")))
	}
	seen := 0
	token := ""
	for pages := 0; pages < 6; pages++ {
		pairs := []string{"MaxRecords", "100"}
		if token != "" {
			pairs = append(pairs, "NextToken", token)
		}
		result := h.scaling("DescribeAutoScalingGroups", pairs...).result(t, "DescribeAutoScalingGroups")
		seen += len(result.get("AutoScalingGroups").all("member"))
		if result.get("NextToken") == nil {
			break
		}
		token = result.get("NextToken").text
	}
	if seen != asgMaxGroups {
		t.Fatalf("paged through %d groups", seen)
	}
}

func TestAutoScalingAuthorizationPrecedesDisclosureAndMutation(t *testing.T) {
	h := asgFixture(t)
	h.scaling("CreateAutoScalingGroup", groupPairs("web-asg")...).result(t, "CreateAutoScalingGroup")
	put := []string{"AutoScalingGroupName", "web-asg", "PolicyName", "out", "AdjustmentType", "ChangeInCapacity", "ScalingAdjustment", "1"}
	policyARN := h.scaling("PutScalingPolicy", put...).result(t, "PutScalingPolicy").get("PolicyARN").text
	arn := h.group("web-asg").get("AutoScalingGroupARN").text
	before := asgSnapshot(h)
	cases := []struct {
		action   string
		pairs    []string
		resource string
	}{
		{"CreateAutoScalingGroup", groupPairs("new"), "arn:aws:autoscaling:us-east-1:000000000000:autoScalingGroup:*:autoScalingGroupName/new"},
		{"CreateAutoScalingGroup", groupPairs("web-asg"), "arn:aws:autoscaling:us-east-1:000000000000:autoScalingGroup:*:autoScalingGroupName/web-asg"},
		{"CreateAutoScalingGroup", []string{"AutoScalingGroupName", "new", "LaunchConfigurationName", "missing", "MinSize", "1", "MaxSize", "1"}, "arn:aws:autoscaling:us-east-1:000000000000:autoScalingGroup:*:autoScalingGroupName/new"},
		{"DescribeAutoScalingGroups", nil, "*"},
		{"DescribePolicies", nil, "*"},
		{"UpdateAutoScalingGroup", []string{"AutoScalingGroupName", "web-asg", "MaxSize", "20"}, arn},
		{"UpdateAutoScalingGroup", []string{"AutoScalingGroupName", "missing", "MaxSize", "20"}, "arn:aws:autoscaling:us-east-1:000000000000:autoScalingGroup:*:autoScalingGroupName/missing"},
		{"SetDesiredCapacity", []string{"AutoScalingGroupName", "web-asg", "DesiredCapacity", "3"}, arn},
		{"SetDesiredCapacity", []string{"AutoScalingGroupName", "missing", "DesiredCapacity", "3"}, "arn:aws:autoscaling:us-east-1:000000000000:autoScalingGroup:*:autoScalingGroupName/missing"},
		{"DeleteAutoScalingGroup", []string{"AutoScalingGroupName", "web-asg"}, arn},
		{"DeleteAutoScalingGroup", []string{"AutoScalingGroupName", "missing"}, "arn:aws:autoscaling:us-east-1:000000000000:autoScalingGroup:*:autoScalingGroupName/missing"},
		{"PutScalingPolicy", append(append([]string{}, put...), "Cooldown", "5"), arn},
		{"PutScalingPolicy", []string{"AutoScalingGroupName", "missing", "PolicyName", "out", "AdjustmentType", "ChangeInCapacity", "ScalingAdjustment", "1"}, "arn:aws:autoscaling:us-east-1:000000000000:autoScalingGroup:*:autoScalingGroupName/missing"},
		{"ExecutePolicy", []string{"AutoScalingGroupName", "web-asg", "PolicyName", "out"}, arn},
		{"ExecutePolicy", []string{"PolicyName", policyARN}, arn},
		{"ExecutePolicy", []string{"PolicyName", "out"}, arn},
		{"ExecutePolicy", []string{"AutoScalingGroupName", "web-asg", "PolicyName", "missing"}, "arn:aws:autoscaling:us-east-1:000000000000:autoScalingGroup:*:autoScalingGroupName/web-asg"},
		{"ExecutePolicy", []string{"PolicyName", "missing"}, "arn:aws:autoscaling:us-east-1:000000000000:autoScalingGroup:*:autoScalingGroupName/*"},
		{"DeletePolicy", []string{"AutoScalingGroupName", "web-asg", "PolicyName", "out"}, arn},
		{"DeletePolicy", []string{"PolicyName", policyARN}, arn},
		{"DeletePolicy", []string{"PolicyName", "missing"}, "arn:aws:autoscaling:us-east-1:000000000000:autoScalingGroup:*:autoScalingGroupName/*"},
	}
	allow := h.engine.cfg.Authorize
	for _, tc := range cases {
		// An explicit deny of the action, a deny scoped to the documented
		// resource, and a missing allow all stop the call with HTTP 403.
		for _, key := range []string{"autoscaling:" + tc.action, "autoscaling:" + tc.action + " " + tc.resource} {
			h.policy.deny[key] = true
			reply := h.scaling(tc.action, tc.pairs...)
			delete(h.policy.deny, key)
			if reply.status != 403 || reply.code() != "AccessDenied" || reply.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" {
				t.Errorf("%s %v with deny %q: %d %s", tc.action, tc.pairs, key, reply.status, reply.raw)
			}
		}
		h.engine.cfg.Authorize = func(context.Context, string, string, string) (string, error) { return "implicit-deny", nil }
		reply := h.scaling(tc.action, tc.pairs...)
		h.engine.cfg.Authorize = allow
		if reply.status != 403 || reply.header.Get("X-Simulator-IAM-Decision") != "implicit-deny" {
			t.Errorf("%s %v without an allow: %d %s", tc.action, tc.pairs, reply.status, reply.raw)
		}
	}
	if after := asgSnapshot(h); after != before {
		t.Fatal("a denied call changed state")
	}
	// Exactly the action of the service authorization reference is evaluated,
	// once, on the group ARN (list operations on "*"), tags or not.
	h.scaling("CreateLaunchConfiguration", launchPairs("other")...).result(t, "CreateLaunchConfiguration")
	for _, tc := range []struct {
		action string
		pairs  []string
		want   string
	}{
		{"CreateAutoScalingGroup", groupPairs("untagged"), "simulator-admin autoscaling:CreateAutoScalingGroup arn:aws:autoscaling:us-east-1:000000000000:autoScalingGroup:*:autoScalingGroupName/untagged"},
		{"DescribeAutoScalingGroups", nil, "simulator-admin autoscaling:DescribeAutoScalingGroups *"},
		{"DescribePolicies", []string{"AutoScalingGroupName", "web-asg"}, "simulator-admin autoscaling:DescribePolicies *"},
		{"UpdateAutoScalingGroup", []string{"AutoScalingGroupName", "web-asg", "LaunchConfigurationName", "other"}, "simulator-admin autoscaling:UpdateAutoScalingGroup " + arn},
		{"SetDesiredCapacity", []string{"AutoScalingGroupName", "web-asg", "DesiredCapacity", "3"}, "simulator-admin autoscaling:SetDesiredCapacity " + arn},
		{"PutScalingPolicy", put, "simulator-admin autoscaling:PutScalingPolicy " + arn},
		{"ExecutePolicy", []string{"PolicyName", policyARN}, "simulator-admin autoscaling:ExecutePolicy " + arn},
		{"DeletePolicy", []string{"PolicyName", "out"}, "simulator-admin autoscaling:DeletePolicy " + arn},
		{"DeleteAutoScalingGroup", []string{"AutoScalingGroupName", "web-asg"}, "simulator-admin autoscaling:DeleteAutoScalingGroup " + arn},
	} {
		h.policy.calls = nil
		if reply := h.scaling(tc.action, tc.pairs...); reply.status != 200 || reply.header.Get("X-Simulator-IAM-Decision") != "allowed" {
			t.Fatalf("%s: %d %s", tc.action, reply.status, reply.raw)
		}
		if len(h.policy.calls) != 1 || h.policy.calls[0] != tc.want {
			t.Errorf("%s authorized %v, want %s", tc.action, h.policy.calls, tc.want)
		}
	}
}

// The service authorization reference lists autoscaling:CreateOrUpdateTags as
// a second action of CreateAutoScalingGroup when the request carries tags.
func TestAutoScalingCreateWithTagsAlsoNeedsCreateOrUpdateTags(t *testing.T) {
	h := asgFixture(t)
	pattern := "arn:aws:autoscaling:us-east-1:000000000000:autoScalingGroup:*:autoScalingGroupName/"
	tagged := func(name string) queryReply {
		return h.scaling("CreateAutoScalingGroup", groupPairs(name, "Tags.member.1.Key", "team", "Tags.member.1.Value", "web")...)
	}
	allow := h.engine.cfg.Authorize
	for label, deny := range map[string]func(){
		"explicit deny of the action":   func() { h.policy.deny["autoscaling:CreateOrUpdateTags"] = true },
		"explicit deny on the resource": func() { h.policy.deny["autoscaling:CreateOrUpdateTags "+pattern+"g"] = true },
		"no allow": func() {
			h.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
				if action == "autoscaling:CreateOrUpdateTags" {
					return "implicit-deny", nil
				}
				return allow(ctx, principal, action, resource)
			}
		},
	} {
		deny()
		before := asgSnapshot(h)
		// A missing launch configuration is not disclosed to the denied caller either.
		for _, reply := range []queryReply{tagged("g"), h.scaling("CreateAutoScalingGroup", "AutoScalingGroupName", "g", "LaunchConfigurationName", "missing", "MinSize", "1", "MaxSize", "1", "Tags.member.1.Key", "k")} {
			if reply.status != 403 || reply.code() != "AccessDenied" {
				t.Fatalf("%s: tagged create answered %d %s", label, reply.status, reply.raw)
			}
		}
		if asgSnapshot(h) != before || len(h.groups()) != 0 {
			t.Fatalf("%s: a refused tagged create stored something", label)
		}
		// Without tags, and with an empty tag list, the second action is not evaluated.
		h.scaling("CreateAutoScalingGroup", groupPairs("plain")...).result(t, "CreateAutoScalingGroup")
		h.scaling("CreateAutoScalingGroup", groupPairs("empty", "Tags", "")...).result(t, "CreateAutoScalingGroup")
		for _, name := range []string{"plain", "empty"} {
			h.scaling("DeleteAutoScalingGroup", "AutoScalingGroupName", name).result(t, "DeleteAutoScalingGroup")
		}
		h.engine.cfg.Authorize = allow
		delete(h.policy.deny, "autoscaling:CreateOrUpdateTags")
		delete(h.policy.deny, "autoscaling:CreateOrUpdateTags "+pattern+"g")
	}
	// Allowed: both actions are evaluated on the group ARN, the create first.
	h.policy.calls = nil
	tagged("g").result(t, "CreateAutoScalingGroup")
	want := []string{"simulator-admin autoscaling:CreateAutoScalingGroup " + pattern + "g", "simulator-admin autoscaling:CreateOrUpdateTags " + pattern + "g"}
	if fmt.Sprint(h.policy.calls) != fmt.Sprint(want) {
		t.Fatalf("authorized %v, want %v", h.policy.calls, want)
	}
	if tags := h.group("g").get("Tags").all("member"); len(tags) != 1 || tags[0].get("Key").text != "team" {
		t.Fatalf("tags %v", tags)
	}
	// A deny of the create itself is answered before the tag action is evaluated.
	h.policy.deny["autoscaling:CreateAutoScalingGroup"] = true
	h.policy.calls = nil
	if reply := tagged("h"); reply.status != 403 || len(h.policy.calls) != 1 {
		t.Fatalf("denied create: %d, authorized %v", reply.status, h.policy.calls)
	}
}

// A group that is deleted and recreated while the caller waits for the
// authorization decision is a different group: the write answers not found.
func TestAutoScalingWritesRefuseAGroupReplacedDuringAuthorization(t *testing.T) {
	for _, tc := range []struct {
		action string
		pairs  []string
	}{
		{"UpdateAutoScalingGroup", []string{"AutoScalingGroupName", "web-asg", "MaxSize", "20"}},
		{"SetDesiredCapacity", []string{"AutoScalingGroupName", "web-asg", "DesiredCapacity", "3"}},
		{"DeleteAutoScalingGroup", []string{"AutoScalingGroupName", "web-asg"}},
		{"PutScalingPolicy", []string{"AutoScalingGroupName", "web-asg", "PolicyName", "new", "AdjustmentType", "ExactCapacity", "ScalingAdjustment", "2"}},
		{"ExecutePolicy", []string{"AutoScalingGroupName", "web-asg", "PolicyName", "out"}},
		{"DeletePolicy", []string{"AutoScalingGroupName", "web-asg", "PolicyName", "out"}},
	} {
		t.Run(tc.action, func(t *testing.T) {
			h := asgFixture(t)
			fresh := func() {
				h.scaling("CreateAutoScalingGroup", groupPairs("web-asg")...).result(t, "CreateAutoScalingGroup")
				h.scaling("PutScalingPolicy", "AutoScalingGroupName", "web-asg", "PolicyName", "out", "AdjustmentType", "ChangeInCapacity", "ScalingAdjustment", "1").result(t, "PutScalingPolicy")
			}
			fresh()
			allow := h.engine.cfg.Authorize
			swapped := false
			h.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
				if !swapped && action == "autoscaling:"+tc.action {
					swapped = true
					h.scaling("DeleteAutoScalingGroup", "AutoScalingGroupName", "web-asg").result(t, "DeleteAutoScalingGroup")
					fresh()
				}
				return allow(ctx, principal, action, resource)
			}
			reply := h.scaling(tc.action, tc.pairs...)
			h.engine.cfg.Authorize = allow
			if !swapped || reply.status != 400 || reply.code() != "ValidationError" {
				t.Fatalf("%s on a replaced group: %d %s", tc.action, reply.status, reply.raw)
			}
			g := h.group("web-asg")
			policies := h.scaling("DescribePolicies").result(t, "DescribePolicies").get("ScalingPolicies").all("member")
			if g.get("MaxSize").text != "10" || g.get("DesiredCapacity").text != "1" || len(policies) != 1 || policies[0].get("PolicyName").text != "out" {
				t.Fatalf("the replacement group was changed: %v %v", g, policies)
			}
		})
	}
}

func TestAutoScalingGroupsSurviveRestartAndRowsOfThePreviousRelease(t *testing.T) {
	h := asgFixture(t)
	h.scaling("CreateAutoScalingGroup", groupPairs("web-asg", "DefaultCooldown", "60", "Tags.member.1.Key", "team", "Tags.member.1.Value", "web")...).result(t, "CreateAutoScalingGroup")
	h.scaling("PutScalingPolicy", "AutoScalingGroupName", "web-asg", "PolicyName", "steps", "PolicyType", "StepScaling", "AdjustmentType", "ChangeInCapacity",
		"StepAdjustments.member.1.MetricIntervalLowerBound", "0", "StepAdjustments.member.1.MetricIntervalUpperBound", "10.5", "StepAdjustments.member.1.ScalingAdjustment", "1",
		"StepAdjustments.member.2.MetricIntervalLowerBound", "10.5", "StepAdjustments.member.2.ScalingAdjustment", "3").result(t, "PutScalingPolicy")
	h.scaling("SetDesiredCapacity", "AutoScalingGroupName", "web-asg", "DesiredCapacity", "4").result(t, "SetDesiredCapacity")
	described := h.scaling("DescribeAutoScalingGroups").raw
	policies := h.scaling("DescribePolicies").raw
	reopen := func() {
		reopened, err := New(h.db, h.engine.cfg, []*Service{autoScaling})
		if err != nil {
			t.Fatal(err)
		}
		h.engine = reopened
	}
	reopen()
	strip := regexp.MustCompile(`<RequestId>[^<]*</RequestId>`)
	if got := h.scaling("DescribeAutoScalingGroups").raw; strip.ReplaceAllString(got, "") != strip.ReplaceAllString(described, "") {
		t.Fatalf("groups changed across a restart:\n%s\n%s", described, got)
	}
	if got := h.scaling("DescribePolicies").raw; strip.ReplaceAllString(got, "") != strip.ReplaceAllString(policies, "") {
		t.Fatalf("policies changed across a restart:\n%s\n%s", policies, got)
	}
	// The cooldown and the policy keep working from stored state.
	h.now = h.now.Add(59 * time.Second)
	expectFault(t, h.scaling("SetDesiredCapacity", "AutoScalingGroupName", "web-asg", "DesiredCapacity", "5", "HonorCooldown", "true"), 400, "ScalingActivityInProgress")
	h.now = h.now.Add(time.Second)
	reopen()
	h.scaling("SetDesiredCapacity", "AutoScalingGroupName", "web-asg", "DesiredCapacity", "5", "HonorCooldown", "true").result(t, "SetDesiredCapacity")
	h.scaling("ExecutePolicy", "PolicyName", "steps", "MetricValue", "61", "BreachThreshold", "50").result(t, "ExecutePolicy")
	if h.desired("web-asg") != "8" {
		t.Fatalf("after restart the step policy set %s", h.desired("web-asg"))
	}

	// A launch configuration row exactly as the previous release stored it
	// (it had no groups): it loads, can be referenced and start-up writes nothing.
	old := newHarness(t, autoScaling)
	inject(t, old.db, `INSERT INTO aws_catalog_resources(service, region, kind, parent, id, name, arn, document, tags, seq, generation) VALUES(
		'autoscaling','us-east-1','launchConfiguration','','5b0d1c8a-93f2-4d57-8a1e-0c9f6d2b7e41','legacy',
		'arn:aws:autoscaling:us-east-1:000000000000:launchConfiguration:5b0d1c8a-93f2-4d57-8a1e-0c9f6d2b7e41:launchConfigurationName/legacy',
		'{"BlockDeviceMappings":[],"ClassicLinkVPCSecurityGroups":[],"CreatedTime":"2026-11-06T12:00:00Z","EbsOptimized":false,"ImageId":"ami-0123456789abcdef0","InstanceMonitoring":{"Enabled":true},"InstanceType":"t3.micro","LaunchConfigurationARN":"arn:aws:autoscaling:us-east-1:000000000000:launchConfiguration:5b0d1c8a-93f2-4d57-8a1e-0c9f6d2b7e41:launchConfigurationName/legacy","LaunchConfigurationName":"legacy","SecurityGroups":[]}',
		'{}',1,1)`, "UPDATE aws_catalog_sequence SET next=2")
	reopened, err := New(old.db, old.engine.cfg, []*Service{autoScaling})
	if err != nil {
		t.Fatalf("start-up on a database of the previous release: %v", err)
	}
	old.engine = reopened
	if got := old.rows("SELECT count(*) FROM aws_catalog_resources"); got != 1 {
		t.Fatalf("start-up left %d rows", got)
	}
	legacy := old.scaling("DescribeLaunchConfigurations").result(t, "DescribeLaunchConfigurations").get("LaunchConfigurations").all("member")
	if len(legacy) != 1 || legacy[0].get("LaunchConfigurationName").text != "legacy" || legacy[0].get("ImageId").text != "ami-0123456789abcdef0" {
		t.Fatalf("legacy launch configuration %v", legacy)
	}
	old.scaling("CreateAutoScalingGroup", "AutoScalingGroupName", "on-legacy", "LaunchConfigurationName", "legacy", "MinSize", "0", "MaxSize", "1").result(t, "CreateAutoScalingGroup")
	expectFault(t, old.scaling("DeleteLaunchConfiguration", "LaunchConfigurationName", "legacy"), 400, "ResourceInUse")
	old.scaling("DeleteAutoScalingGroup", "AutoScalingGroupName", "on-legacy").result(t, "DeleteAutoScalingGroup")
	old.scaling("DeleteLaunchConfiguration", "LaunchConfigurationName", "legacy").result(t, "DeleteLaunchConfiguration")
	fresh := newHarness(t, autoScaling)
	if got := fresh.rows("SELECT count(*) FROM aws_catalog_resources"); got != 0 {
		t.Fatalf("start-up wrote %d rows", got)
	}
}

func TestAutoScalingDamagedRowsFailClosed(t *testing.T) {
	for _, damage := range []string{
		"UPDATE aws_catalog_resources SET document=json_remove(document,'$.DesiredCapacity') WHERE kind='autoScalingGroup'",
		"UPDATE aws_catalog_resources SET document=json_set(document,'$.DesiredCapacity',99) WHERE kind='autoScalingGroup'",
		"UPDATE aws_catalog_resources SET document=json_set(document,'$.MinSize','two') WHERE kind='autoScalingGroup'",
		"UPDATE aws_catalog_resources SET document=json_set(document,'$.MaxSize',1.5) WHERE kind='autoScalingGroup'",
		"UPDATE aws_catalog_resources SET document=json_set(document,'$.DefaultCooldown',-1) WHERE kind='autoScalingGroup'",
		"UPDATE aws_catalog_resources SET document=json_remove(document,'$.CooldownUntil') WHERE kind='autoScalingGroup'",
	} {
		h := asgFixture(t)
		h.scaling("CreateAutoScalingGroup", groupPairs("web-asg")...).result(t, "CreateAutoScalingGroup")
		h.scaling("PutScalingPolicy", "AutoScalingGroupName", "web-asg", "PolicyName", "out", "AdjustmentType", "ChangeInCapacity", "ScalingAdjustment", "1").result(t, "PutScalingPolicy")
		inject(t, h.db, damage)
		before := asgSnapshot(h)
		for _, call := range [][]string{{"DescribeAutoScalingGroups"}, {"UpdateAutoScalingGroup", "AutoScalingGroupName", "web-asg", "MaxSize", "20"},
			{"SetDesiredCapacity", "AutoScalingGroupName", "web-asg", "DesiredCapacity", "2"}, {"ExecutePolicy", "PolicyName", "out"},
			{"PutScalingPolicy", "AutoScalingGroupName", "web-asg", "PolicyName", "new", "AdjustmentType", "ExactCapacity", "ScalingAdjustment", "2"}} {
			if reply := h.scaling(call[0], call[1:]...); reply.status != 500 || reply.code() != "InternalFailure" {
				t.Errorf("%s after %q: %d %s", call[0], damage, reply.status, reply.raw)
			}
		}
		if asgSnapshot(h) != before {
			t.Fatalf("a failed call changed a damaged row after %q", damage)
		}
		// The damaged group can still be deleted.
		h.scaling("DeleteAutoScalingGroup", "AutoScalingGroupName", "web-asg").result(t, "DeleteAutoScalingGroup")
	}
}

func TestAutoScalingUnboundOperationsStayUnimplemented(t *testing.T) {
	h := newHarness(t, autoScaling)
	for _, action := range []string{"AttachInstances", "AttachLoadBalancerTargetGroups", "AttachLoadBalancers", "AttachTrafficSources", "BatchDeleteScheduledAction",
		"BatchPutScheduledUpdateGroupAction", "CancelInstanceRefresh", "CompleteLifecycleAction", "CreateOrUpdateTags", "DeleteLifecycleHook", "DeleteNotificationConfiguration",
		"DeleteScheduledAction", "DeleteTags", "DeleteWarmPool", "DescribeAccountLimits", "DescribeAdjustmentTypes", "DescribeAutoScalingInstances",
		"DescribeAutoScalingNotificationTypes", "DescribeInstanceRefreshes", "DescribeLifecycleHookTypes", "DescribeLifecycleHooks", "DescribeLoadBalancerTargetGroups",
		"DescribeLoadBalancers", "DescribeMetricCollectionTypes", "DescribeNotificationConfigurations", "DescribeScalingActivities", "DescribeScalingProcessTypes",
		"DescribeScheduledActions", "DescribeTags", "DescribeTerminationPolicyTypes", "DescribeTrafficSources", "DescribeWarmPool", "DetachInstances",
		"DetachLoadBalancerTargetGroups", "DetachLoadBalancers", "DetachTrafficSources", "DisableMetricsCollection", "EnableMetricsCollection", "EnterStandby", "ExitStandby",
		"GetPredictiveScalingForecast", "LaunchInstances", "PutLifecycleHook", "PutNotificationConfiguration", "PutScheduledUpdateGroupAction", "PutWarmPool",
		"RecordLifecycleActionHeartbeat", "ResumeProcesses", "RollbackInstanceRefresh", "SetInstanceHealth", "SetInstanceProtection", "StartInstanceRefresh",
		"SuspendProcesses", "TerminateInstanceInAutoScalingGroup"} {
		expectFault(t, h.scaling(action), 501, "UnknownOperationException")
	}
	// 12 bound operations and 54 unbound ones are the 66 of the pinned model.
	if bound := len(autoScaling.Ops); bound != 12 || len(h.binding("autoscaling").model.Routes) != 66 {
		t.Fatalf("%d bound operations of %d", bound, len(h.binding("autoscaling").model.Routes))
	}
	// A name the pinned model does not have is not an operation at all.
	expectFault(t, h.scaling("DescribeEverything"), 400, "InvalidAction")
}

func TestAutoScalingConcurrentWritesNeverFail(t *testing.T) {
	h := asgFixture(t)
	h.scaling("CreateAutoScalingGroup", groupPairs("web-asg", "MaxSize", "1000")...).result(t, "CreateAutoScalingGroup")
	h.scaling("PutScalingPolicy", "AutoScalingGroupName", "web-asg", "PolicyName", "out", "AdjustmentType", "ChangeInCapacity", "ScalingAdjustment", "1").result(t, "PutScalingPolicy")
	var wg sync.WaitGroup
	statuses := make(chan int, 16*8)
	var executed sync.Map
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			run := h.scaling("ExecutePolicy", "PolicyName", "out")
			executed.Store(i, run.status)
			statuses <- run.status
			statuses <- h.scaling("SetDesiredCapacity", "AutoScalingGroupName", "web-asg", "DesiredCapacity", "500").status
			statuses <- h.scaling("UpdateAutoScalingGroup", "AutoScalingGroupName", "web-asg", "HealthCheckGracePeriod", fmt.Sprint(i)).status
			statuses <- h.scaling("PutScalingPolicy", "AutoScalingGroupName", "web-asg", "PolicyName", "shared", "AdjustmentType", "ExactCapacity", "ScalingAdjustment", fmt.Sprint(i)).status
			statuses <- h.scaling("CreateAutoScalingGroup", groupPairs("racing")...).status
			statuses <- h.scaling("DeleteAutoScalingGroup", "AutoScalingGroupName", "racing").status
			statuses <- h.scaling("DeletePolicy", "AutoScalingGroupName", "web-asg", "PolicyName", "shared").status
			statuses <- h.scaling("DeleteLaunchConfiguration", "LaunchConfigurationName", "web").status
		}(i)
	}
	wg.Wait()
	close(statuses)
	counts := map[int]int{}
	for status := range statuses {
		counts[status]++
	}
	if counts[500] != 0 || counts[200] == 0 {
		t.Fatalf("concurrent writes answered %v", counts)
	}
	if h.rows("SELECT count(*) FROM aws_catalog_resources WHERE kind='autoScalingGroup' AND name='racing'") > 1 ||
		h.rows("SELECT count(*) FROM aws_catalog_resources WHERE kind='scalingPolicy' AND name='shared'") > 1 ||
		h.rows("SELECT count(*) FROM aws_catalog_resources WHERE kind='launchConfiguration'") != 1 {
		t.Fatal("concurrent writes left duplicate or dangling rows")
	}
}

// A storage fault at any step leaves every row as it was: a group never loses
// its policies halfway and a capacity change is stored whole or not at all.
func TestAutoScalingWritesAreAtomicUnderStorageFaults(t *testing.T) {
	cases := map[string][]string{
		"create":  append([]string{"CreateAutoScalingGroup"}, groupPairs("new", "Tags.member.1.Key", "a")...),
		"update":  {"UpdateAutoScalingGroup", "AutoScalingGroupName", "web-asg", "MinSize", "3", "LaunchConfigurationName", "web"},
		"set":     {"SetDesiredCapacity", "AutoScalingGroupName", "web-asg", "DesiredCapacity", "4"},
		"delete":  {"DeleteAutoScalingGroup", "AutoScalingGroupName", "web-asg"},
		"put":     {"PutScalingPolicy", "AutoScalingGroupName", "web-asg", "PolicyName", "new", "AdjustmentType", "ExactCapacity", "ScalingAdjustment", "2"},
		"replace": {"PutScalingPolicy", "AutoScalingGroupName", "web-asg", "PolicyName", "out", "AdjustmentType", "ExactCapacity", "ScalingAdjustment", "2"},
		"execute": {"ExecutePolicy", "AutoScalingGroupName", "web-asg", "PolicyName", "out"},
		"drop":    {"DeletePolicy", "AutoScalingGroupName", "web-asg", "PolicyName", "out"},
	}
	for name, call := range cases {
		t.Run(name, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
				h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)}
				engine, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{autoScaling})
				if err != nil {
					t.Fatal(err)
				}
				h.engine = engine
				h.scaling("CreateLaunchConfiguration", launchPairs("web")...).result(t, "CreateLaunchConfiguration")
				h.scaling("CreateAutoScalingGroup", groupPairs("web-asg")...).result(t, "CreateAutoScalingGroup")
				h.scaling("PutScalingPolicy", "AutoScalingGroupName", "web-asg", "PolicyName", "out", "AdjustmentType", "ChangeInCapacity", "ScalingAdjustment", "1").result(t, "PutScalingPolicy")
				return func(context.Context) error {
					r := h.scaling(call[0], call[1:]...)
					if r.status == 200 {
						return nil
					}
					if r.status != 500 {
						t.Fatalf("storage fault misreported: %d %s", r.status, r.raw)
					}
					return fmt.Errorf("%s: %s", name, r.raw)
				}
			})
		})
	}
}
