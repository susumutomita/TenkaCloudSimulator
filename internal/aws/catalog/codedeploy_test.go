package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	cdRole  = "arn:aws:iam::000000000000:role/deploy"
	cdGroup = "arn:aws:codedeploy:us-east-1:000000000000:deploymentgroup:web/prod"
)

type cdTest struct{ *harness }

func newCDTest(t *testing.T) *cdTest {
	t.Helper()
	c := &cdTest{newHarness(t, codeDeploy)}
	// Non-zero milliseconds, so a comparison in whole seconds is noticed.
	c.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	return c
}

// send performs one request signed for a Region. It never calls t.Fatal, so
// it is safe in goroutines.
func (c *cdTest) send(region, op string, input any) reply {
	return cdSend(context.Background(), c.engine, region, op, input)
}

func cdSend(ctx context.Context, e *Engine, region, op string, input any) reply {
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data)).WithContext(ctx)
	req.Header.Set("X-Amz-Target", "CodeDeploy_20141006."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	sign(req, "codedeploy", region)
	recorder := httptest.NewRecorder()
	e.ServeHTTP(recorder, req)
	out := reply{status: recorder.Code, header: recorder.Header(), raw: recorder.Body.String()}
	decoder := json.NewDecoder(bytes.NewReader(recorder.Body.Bytes()))
	decoder.UseNumber()
	_ = decoder.Decode(&out.body)
	return out
}

func (c *cdTest) call(op string, input any) reply { return c.send("us-east-1", op, input) }

func (c *cdTest) ok(op string, input any) map[string]any {
	c.t.Helper()
	r := c.call(op, input)
	expect(c.t, r, 200, "")
	return r.body
}

func cdRevision() map[string]any {
	return map[string]any{"revisionType": "S3", "s3Location": map[string]any{"bucket": "artifacts", "key": "web.zip", "bundleType": "zip"}}
}

func cdGroupInput(extra map[string]any) map[string]any {
	input := map[string]any{"applicationName": "web", "deploymentGroupName": "prod", "serviceRoleArn": cdRole}
	for k, v := range extra {
		input[k] = v
	}
	return input
}

func cdDeployInput(extra map[string]any) map[string]any {
	input := map[string]any{"applicationName": "web", "deploymentGroupName": "prod", "revision": cdRevision()}
	for k, v := range extra {
		input[k] = v
	}
	return input
}

// seed creates the application web and its deployment group prod.
func (c *cdTest) seed(extra map[string]any) {
	c.t.Helper()
	c.ok("CreateApplication", map[string]any{"applicationName": "web"})
	c.ok("CreateDeploymentGroup", cdGroupInput(extra))
}

func (c *cdTest) deploy(extra map[string]any) string {
	c.t.Helper()
	return str(c.ok("CreateDeployment", cdDeployInput(extra))["deploymentId"])
}

func (c *cdTest) info(id string) map[string]any {
	c.t.Helper()
	return c.ok("GetDeployment", map[string]any{"deploymentId": id})["deploymentInfo"].(map[string]any)
}

func (c *cdTest) dump() string {
	c.t.Helper()
	var out strings.Builder
	for _, query := range []string{"SELECT * FROM aws_catalog_resources ORDER BY seq", "SELECT * FROM aws_codedeploy_deployments ORDER BY seq", "SELECT * FROM aws_catalog_sequence"} {
		rows, err := c.db.Query(query)
		if err != nil {
			c.t.Fatal(err)
		}
		columns, _ := rows.Columns()
		for rows.Next() {
			values := make([]any, len(columns))
			pointers := make([]any, len(columns))
			for i := range values {
				pointers[i] = &values[i]
			}
			if err := rows.Scan(pointers...); err != nil {
				c.t.Fatal(err)
			}
			fmt.Fprintln(&out, values...)
		}
		rows.Close()
	}
	return out.String()
}

func (c *cdTest) restart() {
	c.t.Helper()
	engine, err := New(c.db, c.engine.cfg, []*Service{codeDeploy})
	if err != nil {
		c.t.Fatal(err)
	}
	c.engine = engine
}

func cdEpoch(t time.Time) json.Number {
	return json.Number(strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.3f", float64(t.UnixMilli())/1000), "0"), "."))
}

func TestCodeDeployDeploymentGroupLifecycleOverTheWire(t *testing.T) {
	c := newCDTest(t)
	c.ok("CreateApplication", map[string]any{"applicationName": "web"})
	created := c.ok("CreateDeploymentGroup", cdGroupInput(map[string]any{
		"ec2TagFilters":                []any{map[string]any{"Key": "Name", "Value": "web", "Type": "KEY_AND_VALUE"}},
		"onPremisesInstanceTagFilters": []any{map[string]any{"Key": "rack", "Type": "KEY_ONLY"}},
		"autoRollbackConfiguration":    map[string]any{"enabled": true, "events": []any{"DEPLOYMENT_FAILURE"}},
		"deploymentStyle":              map[string]any{"deploymentType": "IN_PLACE", "deploymentOption": "WITHOUT_TRAFFIC_CONTROL"},
		"outdatedInstancesStrategy":    "IGNORE", "terminationHookEnabled": false, "autoScalingGroups": []any{}, "triggerConfigurations": []any{}, "ecsServices": []any{},
		"tags": []any{map[string]any{"Key": "team", "Value": "a"}},
	}))
	id := str(created["deploymentGroupId"])
	if len(id) != 36 || len(created) != 1 {
		t.Fatalf("CreateDeploymentGroup output %v", created)
	}
	info := c.ok("GetDeploymentGroup", map[string]any{"applicationName": "web", "deploymentGroupName": "prod"})["deploymentGroupInfo"].(map[string]any)
	want := map[string]any{"applicationName": "web", "deploymentGroupName": "prod", "deploymentGroupId": id, "serviceRoleArn": cdRole,
		"deploymentConfigName": "CodeDeployDefault.OneAtATime", "computePlatform": "Server", "outdatedInstancesStrategy": "IGNORE", "terminationHookEnabled": false}
	for key, value := range want {
		if info[key] != value {
			t.Fatalf("%s = %v, want %v in %v", key, info[key], value, info)
		}
	}
	if fmt.Sprint(info["ec2TagFilters"]) != "[map[Key:Name Type:KEY_AND_VALUE Value:web]]" || fmt.Sprint(info["autoRollbackConfiguration"]) != "map[enabled:true events:[DEPLOYMENT_FAILURE]]" ||
		fmt.Sprint(info["deploymentStyle"]) != "map[deploymentOption:WITHOUT_TRAFFIC_CONTROL deploymentType:IN_PLACE]" {
		t.Fatalf("stored members are not echoed: %v", info)
	}
	for _, absent := range []string{"lastAttemptedDeployment", "lastSuccessfulDeployment", "targetRevision", "alarmConfiguration", "loadBalancerInfo", "tags"} {
		if _, ok := info[absent]; ok {
			t.Fatalf("%s must not be reported: %v", absent, info)
		}
	}
	tags := c.ok("ListTagsForResource", map[string]any{"ResourceArn": cdGroup})
	if fmt.Sprint(tags["Tags"]) != "[map[Key:team Value:a]]" {
		t.Fatalf("group tags %v", tags)
	}
	c.ok("TagResource", map[string]any{"ResourceArn": cdGroup, "Tags": []any{map[string]any{"Key": "env", "Value": "p"}}})
	// TagResource and CreateApplication apply the documented tag sizes of creation.
	for name, tag := range map[string]map[string]any{
		"key of 129 characters":   {"Key": strings.Repeat("u", 129), "Value": "v"},
		"key of 129 multi-byte":   {"Key": strings.Repeat("\u00fc", 129), "Value": "v"},
		"empty key":               {"Key": "", "Value": "v"},
		"value of 257 characters": {"Key": "k", "Value": strings.Repeat("\u8a9e", 257)},
	} {
		r := c.call("TagResource", map[string]any{"ResourceArn": cdGroup, "Tags": []any{tag}})
		if r.status != 400 || r.code() != "InvalidTagsToAddException" {
			t.Fatalf("TagResource (%s): %d %s", name, r.status, r.raw)
		}
		if r = c.call("CreateApplication", map[string]any{"applicationName": "tagged", "tags": []any{tag}}); r.status != 400 || r.code() != "InvalidTagsToAddException" {
			t.Fatalf("CreateApplication (%s): %d %s", name, r.status, r.raw)
		}
	}
	twice := []any{map[string]any{"Key": "k", "Value": "1"}, map[string]any{"Key": "k", "Value": "2"}}
	if r := c.call("TagResource", map[string]any{"ResourceArn": cdGroup, "Tags": twice}); r.status != 400 || r.code() != "InvalidTagsToAddException" {
		t.Fatalf("TagResource with a repeated key: %d %s", r.status, r.raw)
	}
	c.ok("TagResource", map[string]any{"ResourceArn": cdGroup, "Tags": []any{map[string]any{"Key": strings.Repeat("\u00fc", 128), "Value": strings.Repeat("\u8a9e", 256)}}})
	c.ok("UntagResource", map[string]any{"ResourceArn": cdGroup, "TagKeys": []any{strings.Repeat("\u00fc", 128)}})
	expect(t, c.call("GetApplication", map[string]any{"applicationName": "tagged"}), 400, "ApplicationDoesNotExistException")
	c.ok("UntagResource", map[string]any{"ResourceArn": cdGroup, "TagKeys": []any{"team"}})
	if tags = c.ok("ListTagsForResource", map[string]any{"ResourceArn": cdGroup}); fmt.Sprint(tags["Tags"]) != "[map[Key:env Value:p]]" {
		t.Fatalf("group tags after change %v", tags)
	}

	// A group without optional members reports only what was stored.
	c.ok("CreateDeploymentGroup", cdGroupInput(map[string]any{"deploymentGroupName": "plain"}))
	plain := c.ok("GetDeploymentGroup", map[string]any{"applicationName": "web", "deploymentGroupName": "plain"})["deploymentGroupInfo"].(map[string]any)
	if len(plain) != 6 {
		t.Fatalf("a plain group reports exactly its six stored members: %v", plain)
	}
	list := c.ok("ListDeploymentGroups", map[string]any{"applicationName": "web"})
	if list["applicationName"] != "web" || fmt.Sprint(list["deploymentGroups"]) != "[prod plain]" || list["nextToken"] != nil {
		t.Fatalf("ListDeploymentGroups %v", list)
	}

	expect(t, c.call("CreateDeploymentGroup", cdGroupInput(nil)), 400, "DeploymentGroupAlreadyExistsException")
	expect(t, c.call("CreateDeploymentGroup", cdGroupInput(map[string]any{"applicationName": "nope"})), 400, "ApplicationDoesNotExistException")
	expect(t, c.call("GetDeploymentGroup", map[string]any{"applicationName": "nope", "deploymentGroupName": "prod"}), 400, "ApplicationDoesNotExistException")
	expect(t, c.call("GetDeploymentGroup", map[string]any{"applicationName": "web", "deploymentGroupName": "nope"}), 400, "DeploymentGroupDoesNotExistException")
	expect(t, c.call("ListDeploymentGroups", map[string]any{"applicationName": "nope"}), 400, "ApplicationDoesNotExistException")

	deleted := c.ok("DeleteDeploymentGroup", map[string]any{"applicationName": "web", "deploymentGroupName": "prod"})
	if hooks, ok := deleted["hooksNotCleanedUp"].([]any); !ok || len(hooks) != 0 {
		t.Fatalf("DeleteDeploymentGroup output %v", deleted)
	}
	expect(t, c.call("GetDeploymentGroup", map[string]any{"applicationName": "web", "deploymentGroupName": "prod"}), 400, "DeploymentGroupDoesNotExistException")
	// The operation models no not-found error: a repeated delete succeeds.
	before := c.dump()
	c.ok("DeleteDeploymentGroup", map[string]any{"applicationName": "web", "deploymentGroupName": "prod"})
	c.ok("DeleteDeploymentGroup", map[string]any{"applicationName": "nope", "deploymentGroupName": "prod"})
	if c.dump() != before {
		t.Fatal("deleting a missing group changed state")
	}
}

func TestCodeDeployRefusesGroupInputWithoutSideEffects(t *testing.T) {
	c := newCDTest(t)
	c.ok("CreateApplication", map[string]any{"applicationName": "web"})
	c.ok("CreateApplication", map[string]any{"applicationName": "fn", "computePlatform": "Lambda"})
	c.ok("CreateApplication", map[string]any{"applicationName": "a/b"})
	c.ok("CreateDeploymentConfig", map[string]any{"deploymentConfigName": "lambda-canary", "computePlatform": "Lambda",
		"trafficRoutingConfig": map[string]any{"type": "AllAtOnce"}})
	before := c.dump()
	filters := func(n int) []any {
		out := make([]any, n)
		for i := range out {
			out[i] = map[string]any{"Key": fmt.Sprint("k", i), "Type": "KEY_ONLY"}
		}
		return out
	}
	tags := func(n int) []any {
		out := make([]any, n)
		for i := range out {
			out[i] = map[string]any{"Key": fmt.Sprint("k", i), "Value": "v"}
		}
		return out
	}
	cases := []struct {
		name  string
		extra map[string]any
		code  string
	}{
		{"role of another form", map[string]any{"serviceRoleArn": "arn:aws:iam::000000000000:user/deploy"}, "InvalidRoleException"},
		{"role without account", map[string]any{"serviceRoleArn": "arn:aws:iam:::role/deploy"}, "InvalidRoleException"},
		{"role with a space", map[string]any{"serviceRoleArn": "arn:aws:iam::000000000000:role/de ploy"}, "InvalidRoleException"},
		{"role with a suffix", map[string]any{"serviceRoleArn": cdRole + "\n"}, "InvalidRoleException"},
		{"auto scaling group", map[string]any{"autoScalingGroups": []any{"asg"}}, "InvalidAutoScalingGroupException"},
		{"trigger", map[string]any{"triggerConfigurations": []any{map[string]any{"triggerName": "t"}}}, "InvalidTriggerConfigException"},
		{"alarms", map[string]any{"alarmConfiguration": map[string]any{"enabled": false}}, "InvalidAlarmConfigException"},
		{"blue green options", map[string]any{"blueGreenDeploymentConfiguration": map[string]any{}}, "InvalidBlueGreenDeploymentConfigurationException"},
		{"load balancer", map[string]any{"loadBalancerInfo": map[string]any{}}, "InvalidLoadBalancerInfoException"},
		{"ecs services", map[string]any{"ecsServices": []any{map[string]any{"serviceName": "s", "clusterName": "c"}}}, "InvalidECSServiceException"},
		{"termination hook", map[string]any{"terminationHookEnabled": true}, "InvalidInputException"},
		{"blue green type", map[string]any{"deploymentStyle": map[string]any{"deploymentType": "BLUE_GREEN"}}, "InvalidDeploymentStyleException"},
		{"traffic control", map[string]any{"deploymentStyle": map[string]any{"deploymentOption": "WITH_TRAFFIC_CONTROL"}}, "InvalidDeploymentStyleException"},
		{"ec2 filters and set", map[string]any{"ec2TagFilters": []any{}, "ec2TagSet": map[string]any{}}, "InvalidEC2TagCombinationException"},
		{"on-premises filters and set", map[string]any{"onPremisesInstanceTagFilters": []any{}, "onPremisesTagSet": map[string]any{}}, "InvalidOnPremisesTagCombinationException"},
		{"eleven ec2 filters", map[string]any{"ec2TagFilters": filters(11)}, "InvalidEC2TagException"},
		{"eleven on-premises filters", map[string]any{"onPremisesInstanceTagFilters": filters(11)}, "InvalidTagException"},
		{"four ec2 tag groups", map[string]any{"ec2TagSet": map[string]any{"ec2TagSetList": []any{filters(1), filters(1), filters(1), filters(1)}}}, "TagSetListLimitExceededException"},
		{"four on-premises tag groups", map[string]any{"onPremisesTagSet": map[string]any{"onPremisesTagSetList": []any{filters(1), filters(1), filters(1), filters(1)}}}, "TagSetListLimitExceededException"},
		{"eleven filters in a tag group", map[string]any{"ec2TagSet": map[string]any{"ec2TagSetList": []any{filters(11)}}}, "InvalidInputException"},
		{"rollback without events", map[string]any{"autoRollbackConfiguration": map[string]any{"enabled": true}}, "InvalidAutoRollbackConfigException"},
		{"rollback with empty events", map[string]any{"autoRollbackConfiguration": map[string]any{"enabled": true, "events": []any{}}}, "InvalidAutoRollbackConfigException"},
		{"empty tag key", map[string]any{"tags": []any{map[string]any{"Key": "", "Value": "v"}}}, "InvalidTagsToAddException"},
		{"long tag key", map[string]any{"tags": []any{map[string]any{"Key": strings.Repeat("k", 129), "Value": "v"}}}, "InvalidTagsToAddException"},
		{"long tag value", map[string]any{"tags": []any{map[string]any{"Key": "k", "Value": strings.Repeat("v", 257)}}}, "InvalidTagsToAddException"},
		{"long multi-byte tag key", map[string]any{"tags": []any{map[string]any{"Key": strings.Repeat("é", 129), "Value": "v"}}}, "InvalidTagsToAddException"},
		{"long multi-byte tag value", map[string]any{"tags": []any{map[string]any{"Key": "k", "Value": strings.Repeat("語", 257)}}}, "InvalidTagsToAddException"},
		{"asterisk in group name", map[string]any{"deploymentGroupName": "a*"}, "InvalidDeploymentGroupNameException"},
		{"question mark in group name", map[string]any{"deploymentGroupName": "x?"}, "InvalidDeploymentGroupNameException"},
		{"asterisk in application name", map[string]any{"applicationName": "w*"}, "InvalidApplicationNameException"},
		{"question mark in application name", map[string]any{"applicationName": "we?"}, "InvalidApplicationNameException"},
		{"unknown predefined configuration", map[string]any{"deploymentConfigName": "CodeDeployDefault.Nope"}, "InvalidDeploymentConfigNameException"},
		{"long multi-byte name", map[string]any{"deploymentGroupName": strings.Repeat("é", 101)}, "InvalidInputException"},
		{"repeated tag key", map[string]any{"tags": []any{map[string]any{"Key": "k", "Value": "1"}, map[string]any{"Key": "k", "Value": "2"}}}, "InvalidTagsToAddException"},
		{"fifty-one tags", map[string]any{"tags": tags(51)}, "InvalidTagsToAddException"},
		{"slash in group name", map[string]any{"deploymentGroupName": "a/b"}, "InvalidDeploymentGroupNameException"},
		{"slash in application name", map[string]any{"applicationName": "a/b"}, "InvalidApplicationNameException"},
		{"lambda application", map[string]any{"applicationName": "fn"}, "InvalidInputException"},
		{"missing configuration", map[string]any{"deploymentConfigName": "nope"}, "DeploymentConfigDoesNotExistException"},
		{"predefined lambda configuration", map[string]any{"deploymentConfigName": "CodeDeployDefault.LambdaAllAtOnce"}, "InvalidDeploymentConfigNameException"},
		{"custom lambda configuration", map[string]any{"deploymentConfigName": "lambda-canary"}, "InvalidDeploymentConfigNameException"},
		{"unknown member", map[string]any{"color": "blue"}, "InvalidInputException"},
		{"long name", map[string]any{"deploymentGroupName": strings.Repeat("g", 101)}, "InvalidInputException"},
	}
	for _, tc := range cases {
		r := c.call("CreateDeploymentGroup", cdGroupInput(tc.extra))
		if r.status != 400 || r.code() != tc.code {
			t.Fatalf("%s: want 400 %s, got %d %s", tc.name, tc.code, r.status, r.raw)
		}
	}
	expect(t, c.call("CreateDeploymentGroup", map[string]any{"applicationName": "web", "deploymentGroupName": "prod"}), 400, "InvalidInputException")
	if c.dump() != before {
		t.Fatal("a refused CreateDeploymentGroup changed state")
	}
	// The boundaries themselves are accepted.
	c.ok("CreateDeploymentGroup", cdGroupInput(map[string]any{"ec2TagFilters": filters(10), "onPremisesTagSet": map[string]any{"onPremisesTagSetList": []any{filters(10), filters(1), filters(1)}},
		"autoRollbackConfiguration": map[string]any{"enabled": false}, "serviceRoleArn": "arn:aws:iam::123456789012:role/path/de+p=l,o.y@_-",
		"tags": []any{map[string]any{"Key": strings.Repeat("k", 128), "Value": strings.Repeat("v", 256)}}, "deploymentConfigName": "CodeDeployDefault.HalfAtATime"}))
	c.ok("CreateDeploymentGroup", cdGroupInput(map[string]any{"deploymentGroupName": "fifty", "tags": tags(50), "deploymentConfigName": "CodeDeployDefault.AllAtOnce"}))
	// Limits are counted in characters, not bytes: 128 and 256 multi-byte
	// characters are a valid tag, and 100 a valid name.
	wide := strings.Repeat("é", 100)
	c.ok("CreateDeploymentGroup", cdGroupInput(map[string]any{"deploymentGroupName": wide,
		"tags": []any{map[string]any{"Key": strings.Repeat("é", 128), "Value": strings.Repeat("語", 256)}}}))
	if info := c.ok("GetDeploymentGroup", map[string]any{"applicationName": "web", "deploymentGroupName": wide})["deploymentGroupInfo"].(map[string]any); info["deploymentGroupName"] != wide {
		t.Fatalf("a multi-byte group name: %v", info)
	}
	// Other punctuation and non-ASCII letters are accepted (AWS's character set is unverified).
	c.ok("CreateDeploymentGroup", cdGroupInput(map[string]any{"deploymentGroupName": "a:b#c ünï"}))
	// A wildcard name never reaches the authorizer through any operation that takes the names.
	c.policy.calls = nil
	for op, input := range map[string]map[string]any{
		"GetDeploymentGroup":    {"applicationName": "web", "deploymentGroupName": "*"},
		"DeleteDeploymentGroup": {"applicationName": "web", "deploymentGroupName": "pro?"},
		"ListDeploymentGroups":  {"applicationName": "*"},
		"ListDeployments":       {"applicationName": "w*", "deploymentGroupName": "prod"},
		"CreateDeployment":      cdDeployInput(map[string]any{"deploymentGroupName": "*"}),
	} {
		if r := c.call(op, input); r.status != 400 || !strings.HasPrefix(r.code(), "Invalid") {
			t.Fatalf("%s with a wildcard name: %d %s", op, r.status, r.raw)
		}
	}
	if len(c.policy.calls) != 0 {
		t.Fatalf("a wildcard name was authorized: %v", c.policy.calls)
	}
}

func TestCodeDeployDeploymentFailsWithNoInstancesOnTheEngineClock(t *testing.T) {
	c := newCDTest(t)
	c.seed(map[string]any{"deploymentStyle": map[string]any{"deploymentType": "IN_PLACE"}})
	created := c.now
	id := c.deploy(map[string]any{"description": "first"})
	if !codeDeployID.MatchString(id) {
		t.Fatalf("deployment ID %q", id)
	}
	info := c.info(id)
	want := map[string]any{"deploymentId": id, "applicationName": "web", "deploymentGroupName": "prod", "deploymentConfigName": "CodeDeployDefault.OneAtATime",
		"status": "Created", "creator": "user", "computePlatform": "Server", "description": "first", "fileExistsBehavior": "DISALLOW",
		"ignoreApplicationStopFailures": false, "updateOutdatedInstancesOnly": false, "createTime": cdEpoch(created)}
	for key, value := range want {
		if info[key] != value {
			t.Fatalf("%s = %v (%T), want %v in %v", key, info[key], info[key], value, info)
		}
	}
	if fmt.Sprint(info["revision"]) != "map[revisionType:S3 s3Location:map[bucket:artifacts bundleType:zip key:web.zip]]" ||
		fmt.Sprint(info["deploymentStyle"]) != "map[deploymentType:IN_PLACE]" ||
		fmt.Sprint(info["deploymentOverview"]) != "map[Failed:0 InProgress:0 Pending:0 Ready:0 Skipped:0 Succeeded:0]" {
		t.Fatalf("deployment info %v", info)
	}
	for _, absent := range []string{"startTime", "completeTime", "errorInformation", "rollbackInfo", "autoRollbackConfiguration", "previousRevision", "targetInstances"} {
		if _, ok := info[absent]; ok {
			t.Fatalf("%s must not be reported for a new deployment: %v", absent, info)
		}
	}
	steps := []struct {
		after         time.Duration
		status        string
		start, finish bool
	}{
		{1999 * time.Millisecond, "Created", false, false},
		{2000 * time.Millisecond, "InProgress", true, false},
		{9999 * time.Millisecond, "InProgress", true, false},
		{10000 * time.Millisecond, "Failed", true, true},
		{40 * 24 * time.Hour, "Failed", true, true},
	}
	for _, step := range steps {
		c.now = created.Add(step.after)
		info = c.info(id)
		start, started := info["startTime"]
		finish, finished := info["completeTime"]
		if info["status"] != step.status || started != step.start || finished != step.finish {
			t.Fatalf("after %v: %v", step.after, info)
		}
		if started && start != cdEpoch(created.Add(2*time.Second)) || finished && finish != cdEpoch(created.Add(10*time.Second)) {
			t.Fatalf("after %v: times %v %v", step.after, start, finish)
		}
		failure, failed := info["errorInformation"].(map[string]any)
		if failed != (step.status == "Failed") || failed && (failure["code"] != "NO_INSTANCES" || failure["message"] != codeDeployNoInstances) {
			t.Fatalf("after %v: errorInformation %v", step.after, info["errorInformation"])
		}
		group := c.ok("GetDeploymentGroup", map[string]any{"applicationName": "web", "deploymentGroupName": "prod"})["deploymentGroupInfo"].(map[string]any)
		last := group["lastAttemptedDeployment"].(map[string]any)
		end, ended := last["endTime"]
		if last["deploymentId"] != id || last["status"] != step.status || last["createTime"] != cdEpoch(created) || ended != step.finish || ended && end != finish {
			t.Fatalf("after %v: lastAttemptedDeployment %v", step.after, last)
		}
		if _, ok := group["lastSuccessfulDeployment"]; ok {
			t.Fatal("no deployment ever succeeds")
		}
	}
	// A later deployment becomes the last attempted one.
	second := c.deploy(nil)
	group := c.ok("GetDeploymentGroup", map[string]any{"applicationName": "web", "deploymentGroupName": "prod"})["deploymentGroupInfo"].(map[string]any)
	if last := group["lastAttemptedDeployment"].(map[string]any); last["deploymentId"] != second || last["status"] != "Created" {
		t.Fatalf("lastAttemptedDeployment %v", last)
	}
}

func TestCodeDeployRefusesDeploymentInputWithoutSideEffects(t *testing.T) {
	c := newCDTest(t)
	c.seed(nil)
	c.ok("CreateDeploymentConfig", map[string]any{"deploymentConfigName": "lambda-canary", "computePlatform": "Lambda",
		"trafficRoutingConfig": map[string]any{"type": "AllAtOnce"}})
	before := c.dump()
	s3 := func(location map[string]any) map[string]any {
		return map[string]any{"revision": map[string]any{"revisionType": "S3", "s3Location": location}}
	}
	cases := []struct {
		name  string
		extra map[string]any
		code  string
	}{
		{"missing application", map[string]any{"applicationName": "nope"}, "ApplicationDoesNotExistException"},
		{"missing group", map[string]any{"deploymentGroupName": "nope"}, "DeploymentGroupDoesNotExistException"},
		{"slash in group", map[string]any{"deploymentGroupName": "a/b"}, "InvalidDeploymentGroupNameException"},
		{"github revision", map[string]any{"revision": map[string]any{"revisionType": "GitHub", "gitHubLocation": map[string]any{"repository": "o/r", "commitId": "abc"}}}, "InvalidRevisionException"},
		{"appspec revision", map[string]any{"revision": map[string]any{"revisionType": "AppSpecContent", "appSpecContent": map[string]any{"content": "{}"}}}, "InvalidRevisionException"},
		{"s3 type without location", map[string]any{"revision": map[string]any{"revisionType": "S3"}}, "InvalidRevisionException"},
		{"two locations", map[string]any{"revision": map[string]any{"revisionType": "S3", "s3Location": map[string]any{"bucket": "b", "key": "k"}, "gitHubLocation": map[string]any{}}}, "InvalidRevisionException"},
		{"location without type", map[string]any{"revision": map[string]any{"s3Location": map[string]any{"bucket": "b", "key": "k"}}}, "InvalidRevisionException"},
		{"no bucket", s3(map[string]any{"key": "k"}), "InvalidRevisionException"},
		{"no key", s3(map[string]any{"bucket": "b"}), "InvalidRevisionException"},
		{"long bucket", s3(map[string]any{"bucket": strings.Repeat("b", 64), "key": "k"}), "InvalidRevisionException"},
		{"long multi-byte bucket", s3(map[string]any{"bucket": strings.Repeat("é", 64), "key": "k"}), "InvalidRevisionException"},
		{"long multi-byte key", s3(map[string]any{"bucket": "b", "key": strings.Repeat("語", 1025)}), "InvalidRevisionException"},
		{"long multi-byte version", s3(map[string]any{"bucket": "b", "key": "k", "version": strings.Repeat("語", 1025)}), "InvalidRevisionException"},
		{"long multi-byte etag", s3(map[string]any{"bucket": "b", "key": "k", "eTag": strings.Repeat("語", 1025)}), "InvalidRevisionException"},
		{"unknown predefined configuration", map[string]any{"deploymentConfigName": "CodeDeployDefault.LambdaAllAtOnce"}, "InvalidDeploymentConfigNameException"},
		{"long key", s3(map[string]any{"bucket": "b", "key": strings.Repeat("k", 1025)}), "InvalidRevisionException"},
		{"long version", s3(map[string]any{"bucket": "b", "key": "k", "version": strings.Repeat("v", 1025)}), "InvalidRevisionException"},
		{"long etag", s3(map[string]any{"bucket": "b", "key": "k", "eTag": strings.Repeat("e", 1025)}), "InvalidRevisionException"},
		{"long description", map[string]any{"description": strings.Repeat("d", 4097)}, "DescriptionTooLongException"},
		{"target instances", map[string]any{"targetInstances": map[string]any{}}, "InvalidTargetInstancesException"},
		{"alarm override", map[string]any{"overrideAlarmConfiguration": map[string]any{"enabled": false}}, "InvalidAlarmConfigException"},
		{"rollback without events", map[string]any{"autoRollbackConfiguration": map[string]any{"enabled": true}}, "InvalidAutoRollbackConfigException"},
		{"missing configuration", map[string]any{"deploymentConfigName": "nope"}, "DeploymentConfigDoesNotExistException"},
		{"lambda configuration", map[string]any{"deploymentConfigName": "lambda-canary"}, "InvalidDeploymentConfigNameException"},
	}
	for _, tc := range cases {
		r := c.call("CreateDeployment", cdDeployInput(tc.extra))
		if r.status != 400 || r.code() != tc.code {
			t.Fatalf("%s: want 400 %s, got %d %s", tc.name, tc.code, r.status, r.raw)
		}
	}
	expect(t, c.call("CreateDeployment", map[string]any{"applicationName": "web", "revision": cdRevision()}), 400, "DeploymentGroupNameRequiredException")
	expect(t, c.call("CreateDeployment", map[string]any{"applicationName": "web", "deploymentGroupName": "prod"}), 400, "RevisionRequiredException")
	for _, id := range []string{"d-abcdefghi", "d-ABCDEFGH", "d-ABCDEFGHIJ", "x-ABCDEFGHI", "d-ABCDEFGH!", "d-ABCDEFGHI\n"} {
		expect(t, c.call("GetDeployment", map[string]any{"deploymentId": id}), 400, "InvalidDeploymentIdException")
		expect(t, c.call("StopDeployment", map[string]any{"deploymentId": id}), 400, "InvalidDeploymentIdException")
		expect(t, c.call("BatchGetDeployments", map[string]any{"deploymentIds": []any{id}}), 400, "InvalidDeploymentIdException")
	}
	expect(t, c.call("GetDeployment", map[string]any{"deploymentId": "d-ABCDEFGH1"}), 400, "DeploymentDoesNotExistException")
	expect(t, c.call("StopDeployment", map[string]any{"deploymentId": "d-ABCDEFGH1"}), 400, "DeploymentDoesNotExistException")
	if c.dump() != before {
		t.Fatal("a refused deployment call changed state")
	}
	// The boundaries themselves are accepted and echoed.
	id := c.deploy(map[string]any{"description": strings.Repeat("d", 4096), "deploymentConfigName": "CodeDeployDefault.AllAtOnce", "ignoreApplicationStopFailures": true,
		"updateOutdatedInstancesOnly": true, "fileExistsBehavior": "RETAIN",
		"revision": map[string]any{"revisionType": "S3", "s3Location": map[string]any{"bucket": strings.Repeat("b", 63), "key": strings.Repeat("k", 1024), "version": strings.Repeat("v", 1024), "eTag": strings.Repeat("e", 1024)}}})
	info := c.info(id)
	if info["deploymentConfigName"] != "CodeDeployDefault.AllAtOnce" || info["ignoreApplicationStopFailures"] != true || info["updateOutdatedInstancesOnly"] != true || info["fileExistsBehavior"] != "RETAIN" {
		t.Fatalf("supplied members are not echoed: %v", info)
	}
	// The same limits in multi-byte characters: counted as characters, not bytes.
	c.ok("StopDeployment", map[string]any{"deploymentId": id})
	c.deploy(map[string]any{"revision": map[string]any{"revisionType": "S3", "s3Location": map[string]any{"bucket": strings.Repeat("é", 63), "key": strings.Repeat("語", 1024), "version": strings.Repeat("語", 1024), "eTag": strings.Repeat("語", 1024)}}})
}

func TestCodeDeployStopAndRollbackStateAreDeterministic(t *testing.T) {
	onFailure := map[string]any{"enabled": true, "events": []any{"DEPLOYMENT_FAILURE"}}
	onStop := map[string]any{"enabled": true, "events": []any{"DEPLOYMENT_STOP_ON_REQUEST", "DEPLOYMENT_STOP_ON_ALARM"}}
	disabled := map[string]any{"enabled": false, "events": []any{"DEPLOYMENT_FAILURE", "DEPLOYMENT_STOP_ON_REQUEST"}}
	cases := []struct {
		name            string
		group, override map[string]any
		stop            any // nil: run to failure; true/false: autoRollbackEnabled; "": stop without it
		rollback        bool
	}{
		{"failure without configuration", nil, nil, nil, false},
		{"failure with the group's failure event", onFailure, nil, nil, true},
		{"failure with only stop events", onStop, nil, nil, false},
		{"failure with a disabled configuration", disabled, nil, nil, false},
		{"failure with the deployment's override", onStop, onFailure, nil, true},
		{"failure with a disabling override", onFailure, disabled, nil, false},
		{"stop without configuration", nil, nil, "", false},
		{"stop with the stop event", onStop, nil, "", true},
		{"stop with only the failure event", onFailure, nil, "", false},
		{"stop with a disabled configuration", disabled, nil, "", false},
		{"stop asking for a rollback", nil, nil, true, true},
		{"stop declining the configured rollback", onStop, nil, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newCDTest(t)
			extra := map[string]any{}
			if tc.group != nil {
				extra["autoRollbackConfiguration"] = tc.group
			}
			c.seed(extra)
			extra = map[string]any{}
			if tc.override != nil {
				extra["autoRollbackConfiguration"] = tc.override
			}
			created := c.now
			id := c.deploy(extra)
			wantStatus := "Failed"
			if tc.stop == nil {
				c.now = created.Add(10 * time.Second)
			} else {
				c.now = created.Add(3 * time.Second)
				input := map[string]any{"deploymentId": id}
				if enabled, ok := tc.stop.(bool); ok {
					input["autoRollbackEnabled"] = enabled
				}
				stopped := c.ok("StopDeployment", input)
				if stopped["status"] != "Succeeded" || len(stopped) != 1 {
					t.Fatalf("StopDeployment output %v", stopped)
				}
				wantStatus = "Stopped"
			}
			for _, later := range []time.Duration{0, time.Hour, 90 * 24 * time.Hour} {
				c.now = c.now.Add(later)
				info := c.info(id)
				rollback, rolled := info["rollbackInfo"].(map[string]any)
				if info["status"] != wantStatus || rolled != tc.rollback {
					t.Fatalf("after %v: status %v rollbackInfo %v", later, info["status"], info["rollbackInfo"])
				}
				if rolled && (len(rollback) != 1 || rollback["rollbackMessage"] != codeDeployNoRollback) {
					t.Fatalf("rollbackInfo %v", rollback)
				}
				if _, failed := info["errorInformation"]; failed != (wantStatus == "Failed") {
					t.Fatalf("errorInformation %v", info["errorInformation"])
				}
			}
			var count int
			if err := c.db.QueryRow("SELECT count(*) FROM aws_codedeploy_deployments").Scan(&count); err != nil || count != 1 {
				t.Fatalf("a rollback must not create a deployment: %d %v", count, err)
			}
		})
	}
}

func TestCodeDeployStopTimesAndCompletedDeployments(t *testing.T) {
	c := newCDTest(t)
	c.seed(nil)
	created := c.now
	early := c.deploy(nil)
	c.now = created.Add(1500 * time.Millisecond)
	c.ok("StopDeployment", map[string]any{"deploymentId": early})
	info := c.info(early)
	if _, started := info["startTime"]; started || info["status"] != "Stopped" || info["completeTime"] != cdEpoch(c.now) {
		t.Fatalf("a deployment stopped before it started: %v", info)
	}
	before := c.dump()
	expect(t, c.call("StopDeployment", map[string]any{"deploymentId": early}), 400, "DeploymentAlreadyCompletedException")
	// The stopped deployment no longer occupies the group.
	second := c.deploy(nil)
	begun := c.now
	c.now = begun.Add(2 * time.Second)
	c.ok("StopDeployment", map[string]any{"deploymentId": second})
	info = c.info(second)
	if info["startTime"] != cdEpoch(begun.Add(2*time.Second)) || info["completeTime"] != cdEpoch(c.now) || info["status"] != "Stopped" {
		t.Fatalf("a deployment stopped while in progress: %v", info)
	}
	third := c.deploy(nil)
	c.now = c.now.Add(10 * time.Second)
	before = c.dump()
	expect(t, c.call("StopDeployment", map[string]any{"deploymentId": third, "autoRollbackEnabled": true}), 400, "DeploymentAlreadyCompletedException")
	if c.dump() != before {
		t.Fatal("a refused stop changed state")
	}
	if info = c.info(third); info["status"] != "Failed" || info["rollbackInfo"] != nil {
		t.Fatalf("a refused stop must not record a rollback request: %v", info)
	}
}

func TestCodeDeployConcurrencyQuotasCountLiveDeploymentsOnly(t *testing.T) {
	c := newCDTest(t)
	c.seed(nil)
	c.ok("CreateDeploymentGroup", cdGroupInput(map[string]any{"deploymentGroupName": "stage"}))
	first := c.deploy(nil)
	busy := c.call("CreateDeployment", cdDeployInput(nil))
	expect(t, busy, 400, "DeploymentLimitExceededException")
	if !strings.Contains(busy.raw, first) {
		t.Fatalf("the refusal names the active deployment: %s", busy.raw)
	}
	// Another group of the application is independent.
	other := c.deploy(map[string]any{"deploymentGroupName": "stage"})
	c.now = c.now.Add(9999 * time.Millisecond)
	expect(t, c.call("CreateDeployment", cdDeployInput(nil)), 400, "DeploymentLimitExceededException")
	c.now = c.now.Add(time.Millisecond)
	c.deploy(nil)
	c.ok("StopDeployment", map[string]any{"deploymentId": c.deploy(map[string]any{"deploymentGroupName": "stage"})})
	c.deploy(map[string]any{"deploymentGroupName": "stage"})
	_ = other

	// The account quota counts the Region's live deployments inside the write.
	q := newCDTest(t)
	q.seed(nil)
	q.ok("CreateDeploymentGroup", cdGroupInput(map[string]any{"deploymentGroupName": "stage"}))
	fill := func(count int, created time.Time, region string, stopped string) {
		inject(t, q.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d)
 INSERT INTO aws_codedeploy_deployments(seq,id,region,group_arn,created_ms,stopped_ms,document)
 SELECT 100000+i+(SELECT count(*) FROM aws_codedeploy_deployments), printf('d-X%%08d', i+(SELECT count(*) FROM aws_codedeploy_deployments)), '%s', '%s', %d, %s, '{}' FROM n`,
			count, region, strings.Replace(cdGroup, "prod", "stage", 1), created.UnixMilli(), stopped))
	}
	fill(1299, q.now, "us-east-1", "NULL")
	fill(50, q.now.Add(-10*time.Second), "us-east-1", "NULL")   // failed
	fill(50, q.now, "us-east-1", fmt.Sprint(q.now.UnixMilli())) // stopped
	fill(50, q.now, "ap-northeast-1", "NULL")                   // another Region
	id := q.deploy(nil)
	q.ok("StopDeployment", map[string]any{"deploymentId": id})
	fill(1, q.now, "us-east-1", "NULL")
	before := q.dump()
	full := q.call("CreateDeployment", cdDeployInput(nil))
	expect(t, full, 400, "DeploymentLimitExceededException")
	if !strings.Contains(full.raw, "1300") || q.dump() != before {
		t.Fatalf("the account quota refusal: %s", full.raw)
	}
}

func TestCodeDeployListsDeploymentsWithFiltersAndBoundTokens(t *testing.T) {
	c := newCDTest(t)
	c.seed(nil)
	c.ok("CreateDeploymentGroup", cdGroupInput(map[string]any{"deploymentGroupName": "stage"}))
	t0 := c.now
	failed := c.deploy(nil)
	c.now = t0.Add(20 * time.Second)
	t1 := c.now
	stopped := c.deploy(nil)
	c.ok("StopDeployment", map[string]any{"deploymentId": stopped})
	c.now = t0.Add(40 * time.Second)
	t2 := c.now
	running := c.deploy(nil)
	staged := c.deploy(map[string]any{"deploymentGroupName": "stage"})
	c.now = t2.Add(3 * time.Second)
	ids := func(input map[string]any) string {
		t.Helper()
		return fmt.Sprint(c.ok("ListDeployments", input)["deployments"])
	}
	prod := map[string]any{"applicationName": "web", "deploymentGroupName": "prod"}
	with := func(extra map[string]any) map[string]any {
		out := map[string]any{"applicationName": "web", "deploymentGroupName": "prod"}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	sec := func(at time.Time) float64 { return float64(at.UnixMilli()) / 1000 }
	checks := []struct {
		name  string
		input map[string]any
		want  []string
	}{
		{"whole Region, newest first", map[string]any{}, []string{staged, running, stopped, failed}},
		{"one group", prod, []string{running, stopped, failed}},
		{"failed only", with(map[string]any{"includeOnlyStatuses": []any{"Failed"}}), []string{failed}},
		{"stopped or in progress", with(map[string]any{"includeOnlyStatuses": []any{"Stopped", "InProgress"}}), []string{running, stopped}},
		{"status nobody has", with(map[string]any{"includeOnlyStatuses": []any{"Succeeded", "Created"}}), nil},
		{"from the second creation", with(map[string]any{"createTimeRange": map[string]any{"start": sec(t1)}}), []string{running, stopped}},
		{"just after the second creation", with(map[string]any{"createTimeRange": map[string]any{"start": sec(t1.Add(time.Millisecond))}}), []string{running}},
		{"until the second creation", with(map[string]any{"createTimeRange": map[string]any{"end": sec(t1)}}), []string{stopped, failed}},
		{"just before the second creation", with(map[string]any{"createTimeRange": map[string]any{"end": sec(t1.Add(-time.Millisecond))}}), []string{failed}},
		{"exactly one creation time", with(map[string]any{"createTimeRange": map[string]any{"start": sec(t1), "end": sec(t1)}}), []string{stopped}},
		{"external resource", with(map[string]any{"externalId": "stack"}), nil},
		{"external resource in the Region", map[string]any{"externalId": "stack"}, nil},
	}
	for _, check := range checks {
		if got := ids(check.input); got != fmt.Sprint(check.want) && !(len(check.want) == 0 && got == "[]") {
			t.Fatalf("%s: got %s, want %v", check.name, got, check.want)
		}
	}
	// A createTime read from the wire selects its own deployment.
	wire, _ := c.info(stopped)["createTime"].(json.Number).Float64()
	if got := ids(with(map[string]any{"createTimeRange": map[string]any{"start": wire, "end": wire}})); got != fmt.Sprint([]string{stopped}) {
		t.Fatalf("a wire createTime as its own filter: %s", got)
	}
	expect(t, c.call("ListDeployments", with(map[string]any{"createTimeRange": map[string]any{"start": sec(t1), "end": sec(t0)}})), 400, "InvalidTimeRangeException")
	expect(t, c.call("ListDeployments", map[string]any{"applicationName": "web"}), 400, "DeploymentGroupNameRequiredException")
	expect(t, c.call("ListDeployments", map[string]any{"deploymentGroupName": "prod"}), 400, "ApplicationNameRequiredException")
	expect(t, c.call("ListDeployments", map[string]any{"applicationName": "nope", "deploymentGroupName": "prod"}), 400, "ApplicationDoesNotExistException")
	expect(t, c.call("ListDeployments", map[string]any{"applicationName": "web", "deploymentGroupName": "nope"}), 400, "DeploymentGroupDoesNotExistException")
	expect(t, c.call("ListDeployments", map[string]any{"includeOnlyStatuses": []any{"Done"}}), 400, "")

	batch := c.ok("BatchGetDeployments", map[string]any{"deploymentIds": []any{failed, "d-ZZZZZZZZZ", staged, failed}})["deploymentsInfo"].([]any)
	if len(batch) != 2 || batch[0].(map[string]any)["deploymentId"] != failed || batch[0].(map[string]any)["status"] != "Failed" ||
		batch[1].(map[string]any)["deploymentId"] != staged || batch[1].(map[string]any)["deploymentGroupName"] != "stage" {
		t.Fatalf("BatchGetDeployments %v", batch)
	}
	expect(t, c.call("BatchGetDeployments", map[string]any{"deploymentIds": []any{}}), 400, "DeploymentIdRequiredException")
	many := make([]any, 26)
	for i := range many {
		many[i] = fmt.Sprintf("d-%09d", i)
	}
	expect(t, c.call("BatchGetDeployments", map[string]any{"deploymentIds": many}), 400, "BatchLimitExceededException")
	expect(t, c.call("BatchGetDeployments", map[string]any{"deploymentIds": many[:25]}), 200, "")
}

func TestCodeDeployPagesWithTokensBoundToTheRequest(t *testing.T) {
	c := newCDTest(t)
	c.seed(nil)
	c.ok("CreateDeploymentGroup", cdGroupInput(map[string]any{"deploymentGroupName": "stage"}))
	c.ok("CreateApplication", map[string]any{"applicationName": "api"})
	stage := strings.Replace(cdGroup, "prod", "stage", 1)
	inject(t, c.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<250)
 INSERT INTO aws_codedeploy_deployments(seq,id,region,group_arn,created_ms,stopped_ms,document)
 SELECT 100000+i, printf('d-P%%08d', i), 'us-east-1', CASE WHEN i%%5=0 THEN '%s' ELSE '%s' END, %d, CASE WHEN i%%2=0 THEN %d END, '{}' FROM n`, stage, cdGroup, c.now.UnixMilli(), c.now.UnixMilli()))
	inject(t, c.db, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<249)
 INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
 SELECT service,region,kind,parent,'g'||i,printf('g%03d',i),arn||i,document,tags,200000+i,1 FROM aws_catalog_resources, n WHERE name='stage'`)
	walk := func(op, member string, input map[string]any) []string {
		t.Helper()
		var all []string
		for page := 0; ; page++ {
			out := c.ok(op, input)
			items := out[member].([]any)
			for _, item := range items {
				all = append(all, item.(string))
			}
			token, more := out["nextToken"].(string)
			if !more {
				return all
			}
			if len(items) != 100 || page > 5 {
				t.Fatalf("%s page %d holds %d items", op, page, len(items))
			}
			next := map[string]any{"nextToken": token}
			for k, v := range input {
				if k != "nextToken" {
					next[k] = v
				}
			}
			input = next
		}
	}
	distinct := func(items []string) int {
		seen := map[string]bool{}
		for _, item := range items {
			seen[item] = true
		}
		return len(seen)
	}
	if all := walk("ListDeployments", "deployments", map[string]any{}); len(all) != 250 || distinct(all) != 250 || all[0] != "d-P00000250" || all[249] != "d-P00000001" {
		t.Fatalf("Region list: %d items, first %s", len(all), all[0])
	}
	if all := walk("ListDeployments", "deployments", map[string]any{"applicationName": "web", "deploymentGroupName": "prod"}); len(all) != 200 || distinct(all) != 200 {
		t.Fatalf("group list: %d items", len(all))
	}
	// A status filter skips rows without ending a page early.
	if all := walk("ListDeployments", "deployments", map[string]any{"includeOnlyStatuses": []any{"Stopped"}}); len(all) != 125 || distinct(all) != 125 {
		t.Fatalf("stopped list: %d items", len(all))
	}
	if all := walk("ListDeploymentGroups", "deploymentGroups", map[string]any{"applicationName": "web"}); len(all) != 251 || distinct(all) != 251 || all[0] != "prod" || all[250] != "g249" {
		t.Fatalf("groups: %d items", len(all))
	}
	token := str(c.ok("ListDeployments", map[string]any{})["nextToken"])
	groupToken := str(c.ok("ListDeploymentGroups", map[string]any{"applicationName": "web"})["nextToken"])
	refused := []struct {
		op    string
		input map[string]any
	}{
		{"ListDeployments", map[string]any{"nextToken": "garbage"}},
		{"ListDeployments", map[string]any{"nextToken": groupToken}},
		{"ListDeployments", map[string]any{"nextToken": token, "applicationName": "web", "deploymentGroupName": "prod"}},
		{"ListDeployments", map[string]any{"nextToken": token, "includeOnlyStatuses": []any{"Stopped"}}},
		{"ListDeployments", map[string]any{"nextToken": token, "createTimeRange": map[string]any{"start": 1}}},
		{"ListDeploymentGroups", map[string]any{"applicationName": "web", "nextToken": token}},
		{"ListDeploymentGroups", map[string]any{"applicationName": "api", "nextToken": groupToken}},
	}
	for _, r := range refused {
		expect(t, c.call(r.op, r.input), 400, "InvalidNextTokenException")
	}
	expect(t, c.send("ap-northeast-1", "ListDeployments", map[string]any{"nextToken": token}), 400, "InvalidNextTokenException")
	expect(t, c.call("ListDeployments", map[string]any{"nextToken": token}), 200, "")
}

func TestCodeDeployRegionsAreIsolatedAndStateSurvivesRestart(t *testing.T) {
	c := newCDTest(t)
	c.seed(map[string]any{"autoRollbackConfiguration": map[string]any{"enabled": true, "events": []any{"DEPLOYMENT_FAILURE"}}})
	created := c.now
	id := c.deploy(nil)
	tokyo := func(op string, input any) reply { return c.send("ap-northeast-1", op, input) }
	expect(t, tokyo("GetDeployment", map[string]any{"deploymentId": id}), 400, "DeploymentDoesNotExistException")
	expect(t, tokyo("StopDeployment", map[string]any{"deploymentId": id}), 400, "DeploymentDoesNotExistException")
	expect(t, tokyo("GetDeploymentGroup", map[string]any{"applicationName": "web", "deploymentGroupName": "prod"}), 400, "ApplicationDoesNotExistException")
	expect(t, tokyo("CreateDeployment", cdDeployInput(nil)), 400, "ApplicationDoesNotExistException")
	if r := tokyo("BatchGetDeployments", map[string]any{"deploymentIds": []any{id}}); r.status != 200 || len(r.body["deploymentsInfo"].([]any)) != 0 {
		t.Fatalf("another Region's batch read: %s", r.raw)
	}
	if r := tokyo("ListDeployments", map[string]any{}); r.status != 200 || len(r.body["deployments"].([]any)) != 0 {
		t.Fatalf("another Region lists the deployment: %s", r.raw)
	}
	// The same names in another Region are a separate application and group,
	// and a custom configuration is resolved in the request's Region only.
	c.ok("CreateDeploymentConfig", map[string]any{"deploymentConfigName": "two", "minimumHealthyHosts": map[string]any{"type": "HOST_COUNT", "value": 2}})
	expect(t, tokyo("CreateApplication", map[string]any{"applicationName": "web"}), 200, "")
	expect(t, tokyo("CreateDeploymentGroup", cdGroupInput(map[string]any{"deploymentConfigName": "two"})), 400, "DeploymentConfigDoesNotExistException")
	expect(t, tokyo("CreateDeploymentGroup", cdGroupInput(nil)), 200, "")
	other := tokyo("CreateDeployment", cdDeployInput(nil))
	expect(t, other, 200, "")
	expect(t, c.call("StopDeployment", map[string]any{"deploymentId": str(other.body["deploymentId"])}), 400, "DeploymentDoesNotExistException")
	if got := fmt.Sprint(c.ok("ListDeployments", map[string]any{})["deployments"]); got != "["+id+"]" {
		t.Fatalf("us-east-1 lists %s", got)
	}
	expect(t, tokyo("DeleteDeploymentGroup", map[string]any{"applicationName": "web", "deploymentGroupName": "prod"}), 200, "")
	if c.info(id)["status"] != "Created" {
		t.Fatal("deleting a group in another Region removed this Region's deployment")
	}

	c.now = created.Add(5 * time.Second)
	before := c.dump()
	c.restart()
	if c.dump() != before {
		t.Fatal("a restart changed stored state")
	}
	if info := c.info(id); info["status"] != "InProgress" || info["createTime"] != cdEpoch(created) {
		t.Fatalf("state must survive a restart: %v", info)
	}
	c.now = created.Add(10 * time.Second)
	c.restart()
	if info := c.info(id); info["status"] != "Failed" || info["rollbackInfo"].(map[string]any)["rollbackMessage"] != codeDeployNoRollback {
		t.Fatalf("a failed deployment after a restart: %v", info)
	}
	next := c.deploy(nil)
	if next <= id {
		t.Fatalf("deployment IDs must keep growing after a restart: %s then %s", id, next)
	}
}

func TestCodeDeployDeletingGroupsAndApplicationsRemovesTheirDeployments(t *testing.T) {
	c := newCDTest(t)
	c.seed(nil)
	c.ok("CreateDeploymentGroup", cdGroupInput(map[string]any{"deploymentGroupName": "stage"}))
	prod, stage := c.deploy(nil), c.deploy(map[string]any{"deploymentGroupName": "stage"})
	c.ok("DeleteDeploymentGroup", map[string]any{"applicationName": "web", "deploymentGroupName": "prod"})
	expect(t, c.call("GetDeployment", map[string]any{"deploymentId": prod}), 400, "DeploymentDoesNotExistException")
	if c.info(stage)["status"] != "Created" {
		t.Fatal("deleting one group removed another group's deployment")
	}
	// A recreated group starts without deployments and is free at once.
	c.ok("CreateDeploymentGroup", cdGroupInput(nil))
	if got := fmt.Sprint(c.ok("ListDeployments", map[string]any{"applicationName": "web", "deploymentGroupName": "prod"})["deployments"]); got != "[]" {
		t.Fatalf("a recreated group lists %s", got)
	}
	again := c.deploy(nil)
	c.ok("DeleteApplication", map[string]any{"applicationName": "web"})
	for _, id := range []string{stage, again} {
		expect(t, c.call("GetDeployment", map[string]any{"deploymentId": id}), 400, "DeploymentDoesNotExistException")
	}
	var rows int
	if err := c.db.QueryRow("SELECT (SELECT count(*) FROM aws_codedeploy_deployments)+(SELECT count(*) FROM aws_catalog_resources)").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("DeleteApplication left %d rows (%v)", rows, err)
	}
}

func TestCodeDeployConfigurationInUseAndQuotas(t *testing.T) {
	c := newCDTest(t)
	c.ok("CreateApplication", map[string]any{"applicationName": "web"})
	c.ok("CreateDeploymentConfig", map[string]any{"deploymentConfigName": "two", "minimumHealthyHosts": map[string]any{"type": "HOST_COUNT", "value": 2}})
	c.ok("CreateDeploymentConfig", map[string]any{"deploymentConfigName": "idle", "minimumHealthyHosts": map[string]any{"type": "HOST_COUNT", "value": 1}})
	c.ok("CreateDeploymentGroup", cdGroupInput(map[string]any{"deploymentConfigName": "two"}))
	expect(t, c.send("ap-northeast-1", "CreateDeploymentConfig", map[string]any{"deploymentConfigName": "two", "minimumHealthyHosts": map[string]any{"type": "HOST_COUNT", "value": 2}}), 200, "")
	before := c.dump()
	expect(t, c.call("DeleteDeploymentConfig", map[string]any{"deploymentConfigName": "two"}), 400, "DeploymentConfigInUseException")
	if c.dump() != before {
		t.Fatal("a refused DeleteDeploymentConfig changed state")
	}
	// The same name in another Region and an unused configuration are free.
	expect(t, c.send("ap-northeast-1", "DeleteDeploymentConfig", map[string]any{"deploymentConfigName": "two"}), 200, "")
	c.ok("DeleteDeploymentConfig", map[string]any{"deploymentConfigName": "idle"})
	if info := c.info(c.deploy(nil)); info["deploymentConfigName"] != "two" {
		t.Fatalf("a deployment uses its group's configuration: %v", info)
	}
	c.ok("DeleteDeploymentGroup", map[string]any{"applicationName": "web", "deploymentGroupName": "prod"})
	c.ok("DeleteDeploymentConfig", map[string]any{"deploymentConfigName": "two"})

	// Documented quotas: 1,000 deployment groups per application, 50 custom configurations.
	c.ok("CreateDeploymentGroup", cdGroupInput(nil))
	c.ok("CreateApplication", map[string]any{"applicationName": "api"})
	inject(t, c.db, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<998)
 INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
 SELECT service,region,kind,parent,'g'||i,'g'||i,arn||i,document,tags,200000+i,1 FROM aws_catalog_resources, n WHERE name='prod'`)
	c.ok("CreateDeploymentGroup", cdGroupInput(map[string]any{"deploymentGroupName": "last"}))
	before = c.dump()
	expect(t, c.call("CreateDeploymentGroup", cdGroupInput(map[string]any{"deploymentGroupName": "over"})), 400, "DeploymentGroupLimitExceededException")
	if c.dump() != before {
		t.Fatal("a refused group changed state")
	}
	c.ok("CreateDeploymentGroup", cdGroupInput(map[string]any{"applicationName": "api", "deploymentGroupName": "over"}))
	for i := range 50 {
		c.ok("CreateDeploymentConfig", map[string]any{"deploymentConfigName": fmt.Sprint("c", i), "minimumHealthyHosts": map[string]any{"type": "HOST_COUNT", "value": 1}})
	}
	expect(t, c.call("CreateDeploymentConfig", map[string]any{"deploymentConfigName": "c50", "minimumHealthyHosts": map[string]any{"type": "HOST_COUNT", "value": 1}}), 400, "DeploymentConfigLimitExceededException")
}

// cdPolicy allows exactly the listed "action resource" pairs and explicitly
// denies the pairs in deny; everything else is an implicit denial.
type cdPolicy struct {
	mu          sync.Mutex
	allow, deny map[string]bool
	calls       []string
	hook        func(action string)
}

func (p *cdPolicy) authorize(_ context.Context, _ string, action, resource string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, action+" "+resource)
	if p.hook != nil {
		p.hook(action)
	}
	switch key := action + " " + resource; {
	case p.deny[key]:
		return "explicit-deny", nil
	case p.allow == nil || p.allow[key]:
		return "allowed", nil
	}
	return "implicit-deny", nil
}

func (c *cdTest) withPolicy(p *cdPolicy) {
	c.engine.cfg.Authorize = p.authorize
}

func TestCodeDeployAuthorizesExactlyTheReferenceActionsBeforeDisclosure(t *testing.T) {
	c := newCDTest(t)
	c.seed(nil)
	id := c.deploy(nil)
	const (
		app      = "arn:aws:codedeploy:us-east-1:000000000000:application:web"
		config   = "arn:aws:codedeploy:us-east-1:000000000000:deploymentconfig:CodeDeployDefault.OneAtATime"
		wildcard = "arn:aws:codedeploy:us-east-1:000000000000:deploymentgroup:*"
		fresh    = "arn:aws:codedeploy:us-east-1:000000000000:deploymentgroup:web/new"
	)
	names := map[string]any{"applicationName": "web", "deploymentGroupName": "prod"}
	cases := []struct {
		op    string
		input map[string]any
		calls []string
	}{
		{"CreateApplication", map[string]any{"applicationName": "plain"}, []string{"codedeploy:CreateApplication arn:aws:codedeploy:us-east-1:000000000000:application:plain"}},
		{"CreateApplication", map[string]any{"applicationName": "tagged", "tags": []any{map[string]any{"Key": "k", "Value": "v"}}},
			[]string{"codedeploy:CreateApplication arn:aws:codedeploy:us-east-1:000000000000:application:tagged", "codedeploy:TagResource arn:aws:codedeploy:us-east-1:000000000000:application:tagged"}},
		{"CreateDeploymentGroup", cdGroupInput(map[string]any{"deploymentGroupName": "new"}), []string{"codedeploy:CreateDeploymentGroup " + fresh, "iam:PassRole " + cdRole}},
		{"DeleteDeploymentGroup", map[string]any{"applicationName": "web", "deploymentGroupName": "new"}, []string{"codedeploy:DeleteDeploymentGroup " + fresh}},
		{"CreateDeploymentGroup", cdGroupInput(map[string]any{"deploymentGroupName": "new", "tags": []any{map[string]any{"Key": "k", "Value": "v"}}}),
			[]string{"codedeploy:CreateDeploymentGroup " + fresh, "iam:PassRole " + cdRole, "codedeploy:TagResource " + fresh}},
		{"GetDeploymentGroup", names, []string{"codedeploy:GetDeploymentGroup " + cdGroup}},
		{"ListDeploymentGroups", map[string]any{"applicationName": "web"}, []string{"codedeploy:ListDeploymentGroups " + app}},
		{"GetDeployment", map[string]any{"deploymentId": id}, []string{"codedeploy:GetDeployment " + cdGroup}},
		{"GetDeployment", map[string]any{"deploymentId": "d-ZZZZZZZZZ"}, []string{"codedeploy:GetDeployment " + wildcard}},
		{"BatchGetDeployments", map[string]any{"deploymentIds": []any{id, "d-ZZZZZZZZZ"}}, []string{"codedeploy:BatchGetDeployments " + cdGroup, "codedeploy:BatchGetDeployments " + wildcard}},
		{"ListDeployments", names, []string{"codedeploy:ListDeployments " + cdGroup}},
		{"ListDeployments", map[string]any{}, []string{"codedeploy:ListDeployments *"}},
		{"StopDeployment", map[string]any{"deploymentId": id}, []string{"codedeploy:StopDeployment *"}},
		{"CreateDeployment", cdDeployInput(nil), []string{"codedeploy:CreateDeployment " + cdGroup, "codedeploy:GetDeploymentConfig " + config,
			"codedeploy:GetApplicationRevision " + app, "codedeploy:RegisterApplicationRevision " + app}},
		{"StopDeployment", map[string]any{"deploymentId": "d-ZZZZZZZZZ"}, []string{"codedeploy:StopDeployment *"}},
		{"CreateDeployment", cdDeployInput(map[string]any{"deploymentConfigName": "CodeDeployDefault.AllAtOnce", "deploymentGroupName": "new"}), []string{"codedeploy:CreateDeployment " + fresh,
			"codedeploy:GetDeploymentConfig arn:aws:codedeploy:us-east-1:000000000000:deploymentconfig:CodeDeployDefault.AllAtOnce",
			"codedeploy:GetApplicationRevision " + app, "codedeploy:RegisterApplicationRevision " + app}},
	}
	for _, tc := range cases {
		// Allowed: exactly the listed checks, in order.
		p := &cdPolicy{}
		c.withPolicy(p)
		r := c.call(tc.op, tc.input)
		if fmt.Sprint(p.calls) != fmt.Sprint(tc.calls) {
			t.Fatalf("%s %v: checks %v, want %v (%d %s)", tc.op, tc.input, p.calls, tc.calls, r.status, r.raw)
		}
		if r.status != 200 && r.code() != "DeploymentDoesNotExistException" {
			t.Fatalf("%s: %d %s", tc.op, r.status, r.raw)
		}
	}
	// Each check alone refuses the call, implicitly and explicitly, with no
	// change and the same answer whether or not the target exists.
	c.withPolicy(&cdPolicy{})
	c.ok("DeleteDeploymentGroup", map[string]any{"applicationName": "web", "deploymentGroupName": "new"})
	c.now = c.now.Add(time.Minute)
	live := c.deploy(nil)
	denials := []struct {
		op    string
		input map[string]any
		calls []string
	}{
		{"CreateApplication", map[string]any{"applicationName": "t2", "tags": []any{map[string]any{"Key": "k", "Value": "v"}}},
			[]string{"codedeploy:CreateApplication arn:aws:codedeploy:us-east-1:000000000000:application:t2", "codedeploy:TagResource arn:aws:codedeploy:us-east-1:000000000000:application:t2"}},
		{"CreateDeploymentGroup", cdGroupInput(map[string]any{"deploymentGroupName": "new", "tags": []any{map[string]any{"Key": "k", "Value": "v"}}}),
			[]string{"codedeploy:CreateDeploymentGroup " + fresh, "iam:PassRole " + cdRole, "codedeploy:TagResource " + fresh}},
		{"GetDeploymentGroup", names, []string{"codedeploy:GetDeploymentGroup " + cdGroup}},
		{"GetDeploymentGroup", map[string]any{"applicationName": "web", "deploymentGroupName": "new"}, []string{"codedeploy:GetDeploymentGroup " + fresh}},
		{"ListDeploymentGroups", map[string]any{"applicationName": "web"}, []string{"codedeploy:ListDeploymentGroups " + app}},
		{"DeleteDeploymentGroup", names, []string{"codedeploy:DeleteDeploymentGroup " + cdGroup}},
		{"GetDeployment", map[string]any{"deploymentId": live}, []string{"codedeploy:GetDeployment " + cdGroup}},
		{"GetDeployment", map[string]any{"deploymentId": "d-ZZZZZZZZZ"}, []string{"codedeploy:GetDeployment " + wildcard}},
		{"BatchGetDeployments", map[string]any{"deploymentIds": []any{live}}, []string{"codedeploy:BatchGetDeployments " + cdGroup}},
		{"BatchGetDeployments", map[string]any{"deploymentIds": []any{"d-ZZZZZZZZZ"}}, []string{"codedeploy:BatchGetDeployments " + wildcard}},
		{"ListDeployments", names, []string{"codedeploy:ListDeployments " + cdGroup}},
		{"ListDeployments", map[string]any{}, []string{"codedeploy:ListDeployments *"}},
		{"StopDeployment", map[string]any{"deploymentId": live}, []string{"codedeploy:StopDeployment *"}},
		{"CreateDeployment", cdDeployInput(nil), []string{"codedeploy:CreateDeployment " + cdGroup, "codedeploy:GetDeploymentConfig " + config,
			"codedeploy:GetApplicationRevision " + app, "codedeploy:RegisterApplicationRevision " + app}},
	}
	c.ok("StopDeployment", map[string]any{"deploymentId": live})
	live2 := c.deploy(nil)
	for i := range denials {
		for k, v := range denials[i].input {
			if v == live {
				denials[i].input[k] = live2
			}
		}
		if ids, ok := denials[i].input["deploymentIds"].([]any); ok && ids[0] == live {
			ids[0] = live2
		}
	}
	c.ok("StopDeployment", map[string]any{"deploymentId": live2})
	live3 := c.deploy(nil)
	for i := range denials {
		if denials[i].op == "StopDeployment" {
			denials[i].input["deploymentId"] = live3
		}
		if denials[i].op == "CreateDeployment" {
			denials[i].input["deploymentGroupName"] = "idle"
			for j := range denials[i].calls {
				denials[i].calls[j] = strings.Replace(denials[i].calls[j], cdGroup, strings.Replace(cdGroup, "prod", "idle", 1), 1)
			}
		}
	}
	c.ok("CreateDeploymentGroup", cdGroupInput(map[string]any{"deploymentGroupName": "idle"}))
	before := c.dump()
	for _, tc := range denials {
		for _, denied := range tc.calls {
			for _, explicit := range []bool{false, true} {
				p := &cdPolicy{allow: map[string]bool{}, deny: map[string]bool{}}
				for _, call := range tc.calls {
					p.allow[call] = call != denied
				}
				want := "implicit-deny"
				if explicit {
					p.allow[denied], p.deny[denied], want = true, true, "explicit-deny"
				}
				c.withPolicy(p)
				r := c.call(tc.op, tc.input)
				if r.status != 403 || r.code() != "AccessDeniedException" || r.header.Get("X-Simulator-IAM-Decision") != want {
					t.Fatalf("%s without %s (%s): %d %s", tc.op, denied, want, r.status, r.raw)
				}
				if strings.Contains(r.raw, "exist") || strings.Contains(r.raw, "status") {
					t.Fatalf("%s disclosed state to a denied caller: %s", tc.op, r.raw)
				}
			}
		}
		// With exactly the listed pairs allowed the call is not denied.
		p := &cdPolicy{allow: map[string]bool{}}
		for _, call := range tc.calls {
			p.allow[call] = true
		}
		c.withPolicy(p)
		if c.dump() != before {
			t.Fatalf("a denied %s changed state", tc.op)
		}
	}
	// A caller scoped to another group cannot read this group's deployment,
	// and gets the same answer for an unknown deployment.
	scoped := &cdPolicy{allow: map[string]bool{"codedeploy:GetDeployment " + fresh: true, "codedeploy:BatchGetDeployments " + fresh: true}}
	c.withPolicy(scoped)
	known, unknown := c.call("GetDeployment", map[string]any{"deploymentId": live3}), c.call("GetDeployment", map[string]any{"deploymentId": "d-ZZZZZZZZZ"})
	if known.status != 403 || unknown.status != 403 || known.raw != unknown.raw {
		t.Fatalf("a scoped caller can tell deployments apart: %s / %s", known.raw, unknown.raw)
	}
	expect(t, c.call("BatchGetDeployments", map[string]any{"deploymentIds": []any{live3}}), 403, "AccessDeniedException")
}

func TestCodeDeployCreateDeploymentRechecksTheGroupItAuthorized(t *testing.T) {
	c := newCDTest(t)
	c.seed(nil)
	c.ok("CreateDeploymentConfig", map[string]any{"deploymentConfigName": "two", "minimumHealthyHosts": map[string]any{"type": "HOST_COUNT", "value": 2}})
	// While the dependent actions are being authorized, the group is replaced
	// by another one with the same name and the same configuration.
	p := &cdPolicy{}
	p.hook = func(action string) {
		if action != "codedeploy:GetDeploymentConfig" {
			return
		}
		p.hook = nil
		inject(t, c.db, `UPDATE aws_catalog_resources SET id='replaced', document=json_set(document,'$.deploymentGroupId','replaced') WHERE name='prod'`)
	}
	c.withPolicy(p)
	r := c.call("CreateDeployment", cdDeployInput(nil))
	expect(t, r, 400, "DeploymentGroupDoesNotExistException")
	// Counted, not searched for in a dump: a random UUID can contain "d-0".
	deployments := func(want int) {
		t.Helper()
		var n int
		if err := c.db.QueryRow("SELECT count(*) FROM aws_codedeploy_deployments").Scan(&n); err != nil || n != want {
			t.Fatalf("%d deployments, want %d: %v\n%s", n, want, err, c.dump())
		}
	}
	deployments(0)
	// The same group with a changed configuration is refused too: the caller
	// was authorized for the old configuration only.
	c.withPolicy(&cdPolicy{})
	p = &cdPolicy{}
	p.hook = func(action string) {
		if action == "codedeploy:RegisterApplicationRevision" {
			inject(t, c.db, `UPDATE aws_catalog_resources SET document=json_set(document,'$.deploymentConfigName','CodeDeployDefault.AllAtOnce') WHERE name='prod'`)
		}
	}
	c.withPolicy(p)
	expect(t, c.call("CreateDeployment", cdDeployInput(nil)), 400, "DeploymentGroupDoesNotExistException")
	// An explicit configuration in the request does not depend on the group's.
	deployments(0)
	expect(t, c.call("CreateDeployment", cdDeployInput(map[string]any{"deploymentConfigName": "two"})), 200, "")
	deployments(1)
}

func TestCodeDeployConcurrentCallsNeverFailWithServerErrors(t *testing.T) {
	c := newCDTest(t)
	c.seed(nil)
	const workers = 24
	run := func(call func(i int) reply, refusal string) int {
		t.Helper()
		var wg sync.WaitGroup
		replies := make([]reply, workers)
		for i := range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				replies[i] = call(i)
			}()
		}
		wg.Wait()
		won := 0
		for _, r := range replies {
			switch {
			case r.status == 200:
				won++
			case r.status == 400 && r.code() == refusal:
			default:
				t.Fatalf("unexpected reply %d %s", r.status, r.raw)
			}
		}
		return won
	}
	if won := run(func(int) reply { return c.call("CreateDeployment", cdDeployInput(nil)) }, "DeploymentLimitExceededException"); won != 1 {
		t.Fatalf("%d concurrent deployments were created in one group", won)
	}
	id := fmt.Sprint(c.ok("ListDeployments", map[string]any{})["deployments"].([]any)[0])
	if won := run(func(i int) reply {
		return c.call("StopDeployment", map[string]any{"deploymentId": id, "autoRollbackEnabled": i%2 == 0})
	}, "DeploymentAlreadyCompletedException"); won != 1 {
		t.Fatalf("%d concurrent stops succeeded", won)
	}
	if won := run(func(int) reply {
		return c.call("CreateDeploymentGroup", cdGroupInput(map[string]any{"deploymentGroupName": "same"}))
	}, "DeploymentGroupAlreadyExistsException"); won != 1 {
		t.Fatalf("%d concurrent groups were created with one name", won)
	}
	if won := run(func(i int) reply {
		if i%2 == 0 {
			return c.call("DeleteDeploymentGroup", map[string]any{"applicationName": "web", "deploymentGroupName": "same"})
		}
		r := c.call("GetDeploymentGroup", map[string]any{"applicationName": "web", "deploymentGroupName": "same"})
		return r
	}, "DeploymentGroupDoesNotExistException"); won < workers/2 {
		t.Fatalf("only %d concurrent deletes and reads succeeded", won)
	}
}

func TestCodeDeployUnboundAndUnknownOperations(t *testing.T) {
	c := newCDTest(t)
	c.seed(nil)
	before := c.dump()
	for _, op := range []string{"UpdateDeploymentGroup", "UpdateApplication", "BatchGetDeploymentGroups", "BatchGetApplications", "ContinueDeployment",
		"RegisterApplicationRevision", "GetApplicationRevision", "ListApplicationRevisions", "BatchGetApplicationRevisions", "ListDeploymentTargets", "GetDeploymentTarget",
		"BatchGetDeploymentTargets", "ListDeploymentInstances", "GetDeploymentInstance", "BatchGetDeploymentInstances", "SkipWaitTimeForInstanceTermination",
		"PutLifecycleEventHookExecutionStatus", "RegisterOnPremisesInstance", "DeregisterOnPremisesInstance", "GetOnPremisesInstance", "ListOnPremisesInstances",
		"BatchGetOnPremisesInstances", "AddTagsToOnPremisesInstances", "RemoveTagsFromOnPremisesInstances", "ListGitHubAccountTokenNames", "DeleteGitHubAccountToken",
		"DeleteResourcesByExternalId"} {
		expect(t, c.call(op, map[string]any{}), 501, "UnknownOperationException")
	}
	// A name the pinned model does not have is not an official operation.
	expect(t, c.call("RollbackDeployment", map[string]any{}), 400, "UnknownOperationException")
	if c.dump() != before {
		t.Fatal("unbound operations changed state")
	}
	if len(c.binding("codedeploy").model.Routes) != 47 || len(c.binding("codedeploy").ops) != 20 {
		t.Fatalf("the pinned model has 47 operations and 20 are bound: %d %d", len(c.binding("codedeploy").model.Routes), len(c.binding("codedeploy").ops))
	}
}

// Applications and deployment configurations were the only rows the previous
// release stored. They are written here exactly as that release wrote them.
func TestCodeDeployRowsOfThePreviousReleaseStillServe(t *testing.T) {
	c := newCDTest(t)
	inject(t, c.db,
		`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES
 ('codedeploy','us-east-1','application','','6a8f9d0c-0000-4000-8000-000000000001','web','arn:aws:codedeploy:us-east-1:000000000000:application:web',
  '{"applicationId":"6a8f9d0c-0000-4000-8000-000000000001","applicationName":"web","computePlatform":"Server","createTime":"2026-11-01T00:00:00Z","linkedToGitHub":false}','{"team":"a"}',1,1),
 ('codedeploy','us-east-1','application','','6a8f9d0c-0000-4000-8000-000000000002','svc','arn:aws:codedeploy:us-east-1:000000000000:application:svc',
  '{"applicationId":"6a8f9d0c-0000-4000-8000-000000000002","applicationName":"svc","computePlatform":"ECS","createTime":"2026-11-01T00:00:00Z","linkedToGitHub":false}','{}',2,1),
 ('codedeploy','us-east-1','application','','6a8f9d0c-0000-4000-8000-000000000003','old','arn:aws:codedeploy:us-east-1:000000000000:application:old',
  '{"applicationId":"6a8f9d0c-0000-4000-8000-000000000003","applicationName":"old"}','{}',3,1),
 ('codedeploy','us-east-1','deploymentConfig','','6a8f9d0c-0000-4000-8000-000000000004','half','arn:aws:codedeploy:us-east-1:000000000000:deploymentconfig:half',
  '{"computePlatform":"Server","createTime":"2026-11-01T00:00:00Z","deploymentConfigId":"6a8f9d0c-0000-4000-8000-000000000004","deploymentConfigName":"half","minimumHealthyHosts":{"type":"FLEET_PERCENT","value":50}}','{}',4,1)`,
		`UPDATE aws_catalog_sequence SET next=5`)
	c.restart()
	if app := c.ok("GetApplication", map[string]any{"applicationName": "web"})["application"].(map[string]any); app["applicationId"] != "6a8f9d0c-0000-4000-8000-000000000001" {
		t.Fatalf("stored application %v", app)
	}
	c.ok("CreateDeploymentGroup", cdGroupInput(map[string]any{"deploymentConfigName": "half"}))
	if info := c.info(c.deploy(nil)); info["deploymentConfigName"] != "half" || info["status"] != "Created" {
		t.Fatalf("a deployment on a stored application: %v", info)
	}
	// A stored application of another platform, or without one, keeps loading
	// and is not promoted to a Server application.
	before := c.dump()
	for _, name := range []string{"svc", "old"} {
		c.ok("GetApplication", map[string]any{"applicationName": name})
		expect(t, c.call("CreateDeploymentGroup", cdGroupInput(map[string]any{"applicationName": name})), 400, "InvalidInputException")
	}
	if c.dump() != before {
		t.Fatal("a refused group on a stored application changed state")
	}
	c.ok("DeleteApplication", map[string]any{"applicationName": "svc"})
}

func TestCodeDeployDamagedDeploymentRowsAreReportedAndPreserved(t *testing.T) {
	c := newCDTest(t)
	c.seed(nil)
	id := c.deploy(nil)
	for _, damage := range []string{"not json", "null", "[]"} {
		inject(t, c.db, fmt.Sprintf(`UPDATE aws_codedeploy_deployments SET document='%s'`, damage))
		c.restart() // start-up never fails on a stored row
		before := c.dump()
		for op, input := range map[string]map[string]any{
			"GetDeployment":       {"deploymentId": id},
			"BatchGetDeployments": {"deploymentIds": []any{id}},
			"ListDeployments":     {},
			"StopDeployment":      {"deploymentId": id},
			"GetDeploymentGroup":  {"applicationName": "web", "deploymentGroupName": "prod"},
		} {
			if r := c.call(op, input); r.status != 500 {
				t.Fatalf("%s on a damaged row (%s): %d %s", op, damage, r.status, r.raw)
			}
		}
		if c.dump() != before {
			t.Fatal("a damaged row was changed")
		}
	}
}

func TestCodeDeployWritesAreAtomicUnderStorageFaults(t *testing.T) {
	steps := []struct {
		op    string
		input func(id string) map[string]any
		write bool
	}{
		{"CreateDeploymentGroup", func(string) map[string]any {
			return cdGroupInput(map[string]any{"deploymentGroupName": "new", "tags": []any{map[string]any{"Key": "k", "Value": "v"}}})
		}, true},
		{"CreateDeployment", func(string) map[string]any { return cdDeployInput(map[string]any{"deploymentGroupName": "idle"}) }, true},
		{"StopDeployment", func(id string) map[string]any { return map[string]any{"deploymentId": id} }, true},
		{"DeleteDeploymentGroup", func(string) map[string]any {
			return map[string]any{"applicationName": "web", "deploymentGroupName": "prod"}
		}, true},
		{"DeleteApplication", func(string) map[string]any { return map[string]any{"applicationName": "web"} }, true},
		{"GetDeployment", func(id string) map[string]any { return map[string]any{"deploymentId": id} }, false},
		{"BatchGetDeployments", func(id string) map[string]any { return map[string]any{"deploymentIds": []any{id}} }, false},
		{"ListDeployments", func(string) map[string]any {
			return map[string]any{"applicationName": "web", "deploymentGroupName": "prod"}
		}, false},
		{"GetDeploymentGroup", func(string) map[string]any {
			return map[string]any{"applicationName": "web", "deploymentGroupName": "prod"}
		}, false},
		{"ListDeploymentGroups", func(string) map[string]any { return map[string]any{"applicationName": "web"} }, false},
	}
	for _, s := range steps {
		t.Run(s.op, func(t *testing.T) {
			setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
				cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC) },
					Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
				e, err := New(db, cfg, []*Service{codeDeploy})
				if err != nil {
					t.Fatal(err)
				}
				must := func(op string, input any) map[string]any {
					r := cdSend(context.Background(), e, "us-east-1", op, input)
					if r.status != 200 {
						t.Fatal(op, r.raw)
					}
					return r.body
				}
				must("CreateApplication", map[string]any{"applicationName": "web"})
				must("CreateDeploymentGroup", cdGroupInput(nil))
				must("CreateDeploymentGroup", cdGroupInput(map[string]any{"deploymentGroupName": "idle"}))
				id := str(must("CreateDeployment", cdDeployInput(nil))["deploymentId"])
				return func(ctx context.Context) error {
					if r := cdSend(ctx, e, "us-east-1", s.op, s.input(id)); r.status != 200 {
						return errors.New(r.raw)
					}
					return nil
				}
			}
			mode := faultReported
			if s.write {
				mode = faultAtomic
			}
			sweepFaultsMode(t, mode, setup)
		})
	}
}

func TestCodeDeployDeletingAnApplicationRemovesOnlyItsOwnGroups(t *testing.T) {
	c := newCDTest(t)
	c.seed(nil)
	c.ok("CreateApplication", map[string]any{"applicationName": "api"})
	c.ok("CreateDeploymentGroup", cdGroupInput(map[string]any{"applicationName": "api"}))
	expect(t, c.send("ap-northeast-1", "CreateApplication", map[string]any{"applicationName": "web"}), 200, "")
	expect(t, c.send("ap-northeast-1", "CreateDeploymentGroup", cdGroupInput(nil)), 200, "")
	kept := str(c.ok("CreateDeployment", cdDeployInput(map[string]any{"applicationName": "api"}))["deploymentId"])
	// A row of another service or kind with the application's identifier is
	// not an application of CodeDeploy.
	inject(t, c.db,
		`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
 SELECT 'other',region,kind,parent,id,name,'arn:other:'||id,'{}','{}',900001,1 FROM aws_catalog_resources WHERE service='codedeploy' AND kind='application' AND name='web' AND region='us-east-1'`,
		`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
 SELECT service,region,'deploymentConfig',parent,id,'shadow','arn:shadow:'||id,'{}','{}',900002,1 FROM aws_catalog_resources WHERE service='codedeploy' AND kind='application' AND name='web' AND region='us-east-1'`,
		`DELETE FROM aws_catalog_resources WHERE seq IN (900001,900002)`)
	c.ok("GetDeploymentGroup", map[string]any{"applicationName": "web", "deploymentGroupName": "prod"})
	c.ok("DeleteApplication", map[string]any{"applicationName": "web"})
	expect(t, c.call("GetDeploymentGroup", map[string]any{"applicationName": "web", "deploymentGroupName": "prod"}), 400, "ApplicationDoesNotExistException")
	c.ok("GetDeploymentGroup", map[string]any{"applicationName": "api", "deploymentGroupName": "prod"})
	expect(t, c.send("ap-northeast-1", "GetDeploymentGroup", map[string]any{"applicationName": "web", "deploymentGroupName": "prod"}), 200, "")
	if c.info(kept)["status"] != "Created" {
		t.Fatal("another application's deployment was removed")
	}
	var groups int
	if err := c.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE kind='deploymentGroup'").Scan(&groups); err != nil || groups != 2 {
		t.Fatalf("%d deployment groups remain (%v), want 2", groups, err)
	}
	// A recreated application starts without the deleted one's groups.
	c.ok("CreateApplication", map[string]any{"applicationName": "web"})
	if list := c.ok("ListDeploymentGroups", map[string]any{"applicationName": "web"}); len(list["deploymentGroups"].([]any)) != 0 {
		t.Fatalf("a recreated application lists %v", list)
	}
}
