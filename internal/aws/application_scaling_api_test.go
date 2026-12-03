package aws

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

type appScalingHarness struct {
	legacy *aspHarness
	app    *ApplicationScaling
	input  map[string]any
}

func newScalingFixture(t *testing.T) *appScalingHarness {
	t.Helper()
	h := aspSetup(t)
	s, err := NewApplicationScaling(h.db.Database(), h.plans, h.ids.DecisionSnapshot)
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return h.clock }
	h.table(t, "us-east-1", "orders", "PROVISIONED", 3, 6)
	return &appScalingHarness{h, s, map[string]any{"ResourceId": "table/orders", "ServiceNamespace": "dynamodb", "ScalableDimension": autoScalingReadDimension}}
}
func (h *appScalingHarness) callAs(t *testing.T, principal, op, want string, in map[string]any) map[string]any {
	t.Helper()
	out, code, err := h.app.Invoke(t.Context(), principal, "us-east-1", op, in)
	if code != want || (err == nil) != (want == "") {
		t.Fatalf("%s got %#v %s %v, want %s", op, out, code, err, want)
	}
	return out
}
func (h *appScalingHarness) mutate(t *testing.T, op, want string, extra map[string]any) map[string]any {
	t.Helper()
	in := maps.Clone(h.input)
	maps.Copy(in, extra)
	return h.callAs(t, core.Administrator, op, want, in)
}
func appScalingTestPolicy(name string) map[string]any {
	return map[string]any{"PolicyName": name, "PolicyType": "TargetTrackingScaling", "TargetTrackingScalingPolicyConfiguration": map[string]any{"TargetValue": float64(50), "CustomizedMetricSpecification": map[string]any{"Namespace": "Training/Scaling", "MetricName": "ReadLoad", "Statistic": "Average", "Unit": "Percent", "Dimensions": []any{map[string]any{"Name": "TableName", "Value": "orders"}}}}}
}
func TestApplicationScalingTwoOwnersAndTableGeneration(t *testing.T) {
	h := newScalingFixture(t)
	x := h.legacy
	in := map[string]any{"MinCapacity": int64(5), "MaxCapacity": int64(9)}
	original, _ := x.dynamo.GetTable("us-east-1", "orders")
	x.must(t, "CreateScalingPlan", aspCreateJSON("existing", aspTags("one"), aspInstructionJSON("orders", autoScalingReadDimension, 2, 8, "")))
	h.mutate(t, "RegisterScalableTarget", "ValidationException", in)
	x.must(t, "DeleteScalingPlan", `{"ScalingPlanName":"existing","ScalingPlanVersion":1}`)
	target := h.mutate(t, "RegisterScalableTarget", "", in)["ScalableTargetARN"]
	if target != h.mutate(t, "RegisterScalableTarget", "", in)["ScalableTargetARN"] {
		t.Fatal("in-bounds retry replaced target")
	}
	r, w := x.units(t, "us-east-1", "orders")
	if r != 5 || w != 6 {
		t.Fatal(r, w)
	}
	x.fails(t, 400, "ValidationException", "CreateScalingPlan", aspCreateJSON("another", aspTags("two"), aspInstructionJSON("orders", autoScalingReadDimension, 1, 2, "")))
	x.must(t, "CreateScalingPlan", aspCreateJSON("other-dimension", aspTags("other"), aspInstructionJSON("orders", autoScalingWriteDimension, 8, 10, "")))
	if _, err := x.dynamo.DeleteTable("us-east-1", "orders"); err != nil {
		t.Fatal(err)
	}
	x.table(t, "us-east-1", "orders", "PROVISIONED", 2, 3)
	current, _ := x.dynamo.GetTable("us-east-1", "orders")
	if original.TableID == current.TableID {
		t.Fatal("table generation reused")
	}
	h.mutate(t, "RegisterScalableTarget", "ObjectNotFoundException", in)
	h.mutate(t, "PutScalingPolicy", "ObjectNotFoundException", appScalingTestPolicy("read"))
	h.mutate(t, "DeregisterScalableTarget", "", nil)
	newTarget := h.mutate(t, "RegisterScalableTarget", "", in)["ScalableTargetARN"]
	if target == newTarget {
		t.Fatal("generation reused target")
	}
	r, w = x.units(t, "us-east-1", "orders")
	if r != 5 || w != 3 {
		t.Fatal(r, w)
	}
}
func TestApplicationScalingPoliciesSchedulesAndHistory(t *testing.T) {
	h := newScalingFixture(t)
	x := h.legacy
	bounds := map[string]any{"MinCapacity": int64(4), "MaxCapacity": int64(10)}
	base := map[string]any{"ServiceNamespace": "dynamodb"}
	h.mutate(t, "RegisterScalableTarget", "", bounds)
	req := appScalingTestPolicy("on-load")
	policy := h.mutate(t, "PutScalingPolicy", "", req)["PolicyARN"]
	if h.mutate(t, "PutScalingPolicy", "", req)["PolicyARN"] != policy {
		t.Fatal("policy retry changed ARN")
	}
	h.mutate(t, "PutScalingPolicy", "LimitExceededException", appScalingTestPolicy("other"))
	req["TargetTrackingScalingPolicyConfiguration"].(map[string]any)["DisableScaleIn"] = true
	h.mutate(t, "PutScalingPolicy", "", req)
	at := x.clock.Add(time.Hour).Truncate(time.Second)
	schedule := map[string]any{"ScheduledActionName": "up", "Schedule": "at(" + at.UTC().Format(appScalingClock) + ")", "ScalableTargetAction": map[string]any{"MinCapacity": int64(7)}}
	h.mutate(t, "PutScheduledAction", "", schedule)
	h.mutate(t, "PutScheduledAction", "", map[string]any{"ScheduledActionName": "up", "ScalableTargetAction": map[string]any{"MinCapacity": int64(8)}})
	for op, member := range map[string]string{"DescribeScalableTargets": "ScalableTargets", "DescribeScalingPolicies": "ScalingPolicies", "DescribeScheduledActions": "ScheduledActions", "DescribeScalingActivities": "ScalingActivities"} {
		v := h.callAs(t, core.Administrator, op, "", base)[member].([]map[string]any)
		if len(v) != 1 || v[0]["ResourceId"] != "table/orders" {
			t.Fatal(op, v)
		}
	}
	h.mutate(t, "DeleteScheduledAction", "ObjectNotFoundException", map[string]any{"ScheduledActionName": "absent"})
	h.mutate(t, "DeleteScheduledAction", "", map[string]any{"ScheduledActionName": "up"})
	h.mutate(t, "DeleteScalingPolicy", "", map[string]any{"PolicyName": "on-load"})
	h.mutate(t, "PutScalingPolicy", "", req)
	h.mutate(t, "PutScheduledAction", "", schedule)
	h.mutate(t, "DeregisterScalableTarget", "", nil)
	for op, k := range map[string]string{"DescribeScalableTargets": "ScalableTargets", "DescribeScalingPolicies": "ScalingPolicies", "DescribeScheduledActions": "ScheduledActions"} {
		if v := h.callAs(t, core.Administrator, op, "", base)[k].([]map[string]any); len(v) != 0 {
			t.Fatal(v)
		}
	}
	if r, w := x.units(t, "us-east-1", "orders"); r != 4 || w != 6 {
		t.Fatal(r, w)
	}
}
func TestApplicationScalingFaultRollbackAndPermissions(t *testing.T) {
	h := newScalingFixture(t)
	x := h.legacy
	native := "arn:aws:dynamodb:us-east-1:000000000000:table/orders"
	allowNative := false
	targetARN := ""
	h.app.snapshot = func(_ context.Context, who string) (func(string, string) string, error) {
		return func(action, arn string) string {
			if who != "owner" {
				return "implicitDeny"
			}
			if action == "dynamodb:UpdateTable" && arn == native && allowNative || action == "application-autoscaling:RegisterScalableTarget" && strings.HasPrefix(arn, "arn:aws:application-autoscaling:us-east-1:000000000000:scalable-target/") || action == "application-autoscaling:PutScalingPolicy" && arn == targetARN || action == "application-autoscaling:DescribeScalableTargets" && arn == "*" {
				return "allowed"
			}
			return "implicitDeny"
		}, nil
	}
	q := maps.Clone(h.input)
	q["MinCapacity"], q["MaxCapacity"] = int64(7), int64(10)
	h.callAs(t, "peer", "RegisterScalableTarget", "AccessDeniedException", q)
	h.callAs(t, "owner", "RegisterScalableTarget", "AccessDeniedException", q)
	allowNative = true
	db := x.db.Database()
	if _, err := db.Exec(`CREATE TRIGGER lost_activity BEFORE INSERT ON aws_app_scaling_activities BEGIN SELECT RAISE(IGNORE); END`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.app.Invoke(t.Context(), "owner", "us-east-1", "RegisterScalableTarget", q); err == nil {
		t.Fatal("lost activity acknowledged")
	}
	if r, w := x.units(t, "us-east-1", "orders"); r != 3 || w != 6 {
		t.Fatal(r, w)
	}
	base := map[string]any{"ServiceNamespace": "dynamodb"}
	if v := h.callAs(t, "owner", "DescribeScalableTargets", "", base)["ScalableTargets"].([]map[string]any); len(v) != 0 {
		t.Fatal(v)
	}
	if _, err := db.Exec(`DROP TRIGGER lost_activity`); err != nil {
		t.Fatal(err)
	}
	targetARN = h.callAs(t, "owner", "RegisterScalableTarget", "", q)["ScalableTargetARN"].(string)
	policy := maps.Clone(h.input)
	maps.Copy(policy, appScalingTestPolicy("read"))
	h.callAs(t, "owner", "PutScalingPolicy", "", policy)
	h.callAs(t, "peer", "PutScalingPolicy", "AccessDeniedException", policy)
}

func TestApplicationScalingFiltersTokensAndQuota(t *testing.T) {
	h := newScalingFixture(t)
	bounds := map[string]any{"MinCapacity": int64(2), "MaxCapacity": int64(12)}
	h.mutate(t, "RegisterScalableTarget", "", bounds)
	h.input["ScalableDimension"] = autoScalingWriteDimension
	h.mutate(t, "RegisterScalableTarget", "", bounds)
	filters := map[string]any{"ServiceNamespace": "dynamodb", "MaxResults": int64(1)}
	first := h.callAs(t, core.Administrator, "DescribeScalableTargets", "", filters)
	next := first["NextToken"].(string)
	filters["NextToken"] = next
	second := h.callAs(t, core.Administrator, "DescribeScalableTargets", "", filters)
	if first["ScalableTargets"].([]map[string]any)[0]["ScalableTargetARN"] == second["ScalableTargets"].([]map[string]any)[0]["ScalableTargetARN"] || second["NextToken"] != nil {
		t.Fatal(first, second)
	}
	h.callAs(t, core.Administrator, "DescribeScheduledActions", "InvalidNextTokenException", filters)
	for _, bad := range []string{"", next + "!", "bad"} {
		filters["NextToken"] = bad
		h.callAs(t, core.Administrator, "DescribeScalableTargets", "InvalidNextTokenException", filters)
	}
	filters["NextToken"] = next
	filters["ResourceIds"] = []any{"table/missing"}
	h.callAs(t, core.Administrator, "DescribeScalableTargets", "InvalidNextTokenException", filters)
	delete(filters, "ResourceIds")
	h.legacy.clock = h.legacy.clock.Add(16 * time.Minute)
	h.callAs(t, core.Administrator, "DescribeScalableTargets", "InvalidNextTokenException", filters)
	delete(filters, "NextToken")
	filters["ResourceIds"] = []any{"table/other"}
	v := h.callAs(t, core.Administrator, "DescribeScalableTargets", "", filters)["ScalableTargets"].([]map[string]any)
	if len(v) != 0 {
		t.Fatal(v)
	}
	for _, in := range []map[string]any{{"MaxResults": int64(51)}, {"ResourceIds": []any{}}, {"ResourceIds": []any{"index/foo"}}, {"ScalableDimension": "ecs:service:DesiredCount"}, {"ServiceNamespace": "ecs"}} {
		q := map[string]any{"ServiceNamespace": "dynamodb"}
		maps.Copy(q, in)
		h.callAs(t, core.Administrator, "DescribeScalableTargets", "ValidationException", q)
	}
	for _, extra := range []map[string]any{{"RoleARN": "arn:aws:iam::000000000000:role/other"}, {"SuspendedState": map[string]any{}}, {"MinCapacity": int64(15), "MaxCapacity": int64(1)}, {"MinCapacity": int64(0)}, {"MaxCapacity": int64(40001)}} {
		h.mutate(t, "RegisterScalableTarget", "ValidationException", extra)
	}
	db := h.legacy.db.Database()
	_, err := db.Exec(`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<98) INSERT INTO aws_app_scaling_targets(region,resource,dimension,uid,table_id,min_cap,max_cap,created_ms) SELECT 'us-east-1','table/quota-'||i,'dynamodb:table:WriteCapacityUnits','quota-'||i,'absent',1,2,0 FROM n`)
	if err != nil {
		t.Fatal(err)
	}
	h.input["ResourceId"] = "table/unused"
	h.mutate(t, "RegisterScalableTarget", "LimitExceededException", bounds)
}
func TestApplicationScalingRejectsUnsupportedPolicyAndSchedule(t *testing.T) {
	h := newScalingFixture(t)
	h.mutate(t, "RegisterScalableTarget", "", map[string]any{"MinCapacity": int64(2), "MaxCapacity": int64(8)})
	for _, extra := range []map[string]any{{"PolicyType": "StepScaling"}, {"PolicyName": "bad/name"}, {"TargetTrackingScalingPolicyConfiguration": map[string]any{}}, {"StepScalingPolicyConfiguration": map[string]any{}}} {
		p := appScalingTestPolicy("read")
		maps.Copy(p, extra)
		h.mutate(t, "PutScalingPolicy", "ValidationException", p)
	}
	for _, extra := range []map[string]any{{"TargetValue": float64(0)}, {"TargetValue": float64(101)}, {"ScaleInCooldown": int64(-1)}, {"ScaleOutCooldown": int64(86401)}, {"PredefinedMetricSpecification": map[string]any{}}, {"CustomizedMetricSpecification": map[string]any{}}} {
		p := appScalingTestPolicy("read")
		maps.Copy(p["TargetTrackingScalingPolicyConfiguration"].(map[string]any), extra)
		h.mutate(t, "PutScalingPolicy", "ValidationException", p)
	}
	for _, extra := range []map[string]any{{"Namespace": "AWS/DynamoDB"}, {"MetricName": " "}, {"Statistic": "Sum"}, {"Unit": "Count"}, {"Dimensions": []any{map[string]any{"Name": "Other", "Value": "orders"}}}, {"Metrics": []any{}}} {
		p := appScalingTestPolicy("read")
		m := p["TargetTrackingScalingPolicyConfiguration"].(map[string]any)["CustomizedMetricSpecification"].(map[string]any)
		maps.Copy(m, extra)
		h.mutate(t, "PutScalingPolicy", "ValidationException", p)
	}
	schedule := map[string]any{"ScheduledActionName": "one", "Schedule": "at(" + h.legacy.clock.Add(time.Hour).UTC().Format(appScalingClock) + ")", "ScalableTargetAction": map[string]any{"MinCapacity": int64(3)}}
	for _, extra := range []map[string]any{{"Schedule": "cron(0 * * * ? *)"}, {"Schedule": "at(2000-01-01T00:00:00)"}, {"Timezone": "Asia/Tokyo"}, {"StartTime": h.legacy.clock}, {"ScheduledActionName": "bad/name"}, {"ScalableTargetAction": map[string]any{}}, {"ScalableTargetAction": map[string]any{"MinCapacity": int64(9)}}, {"ScalableTargetAction": map[string]any{"MaxCapacity": int64(0)}}} {
		p := maps.Clone(schedule)
		maps.Copy(p, extra)
		h.mutate(t, "PutScheduledAction", "ValidationException", p)
	}
	h.mutate(t, "PutScheduledAction", "ValidationException", map[string]any{"ScheduledActionName": "one"})
	delete(schedule, "ScalableTargetAction")
	h.mutate(t, "PutScheduledAction", "ValidationException", schedule)
	h.mutate(t, "DeregisterScalableTarget", "", nil)
	h.mutate(t, "DeleteScalingPolicy", "ObjectNotFoundException", map[string]any{"PolicyName": "none"})
	h.mutate(t, "RegisterScalableTarget", "ValidationException", map[string]any{"MaxCapacity": int64(1)})
	h.legacy.table(t, "us-east-1", "ondemand", "PAY_PER_REQUEST", 0, 0)
	h.input["ResourceId"] = "table/ondemand"
	h.mutate(t, "RegisterScalableTarget", "ValidationException", map[string]any{"MinCapacity": int64(1), "MaxCapacity": int64(2)})
}

func TestApplicationScalingActivityStatusUpgradeAndRestart(t *testing.T) {
	h := aspSetup(t)
	db := h.db.Database()
	ctx := t.Context()
	_, err := db.Exec(`CREATE TABLE aws_app_scaling_activities(seq INTEGER PRIMARY KEY AUTOINCREMENT,uid TEXT NOT NULL UNIQUE,region TEXT NOT NULL,resource TEXT NOT NULL,dimension TEXT NOT NULL,cause TEXT NOT NULL,description TEXT NOT NULL,at_ms INTEGER NOT NULL)`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO aws_app_scaling_activities(uid,region,resource,dimension,cause,description,at_ms) VALUES('prior','us-east-1','table/orders',?,'register','increased read capacity',?)`, autoScalingReadDimension, h.clock.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	a, err := NewApplicationScaling(db, h.plans, h.ids.DecisionSnapshot)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	target := appScalingTarget{Region: "us-east-1", Resource: "table/orders", Dimension: autoScalingReadDimension}
	write := &appScalingWrite{Tx: tx}
	if err = recordAppScalingActivity(ctx, write, target, "schedule conflict", "The resulting minimum exceeds the maximum.", "Failed", h.clock.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err = write.commit(ctx); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewApplicationScaling(db, h.plans, h.ids.DecisionSnapshot)
	if err != nil || reopened.pageKey != a.pageKey {
		t.Fatal(err)
	}
	result, _, err := reopened.Invoke(ctx, core.Administrator, "us-east-1", "DescribeScalingActivities", map[string]any{"ServiceNamespace": "dynamodb"})
	if err != nil {
		t.Fatal(err)
	}
	rows := result["ScalingActivities"].([]map[string]any)
	if len(rows) != 2 || rows[0]["StatusCode"] != "Failed" || rows[0]["StatusMessage"] != "The resulting minimum exceeds the maximum." || rows[1]["StatusCode"] != "Successful" || rows[1]["ActivityId"] != "prior" {
		t.Fatal(rows)
	}
}

func TestApplicationScalingScheduleQuotaAllowsReplacement(t *testing.T) {
	h := newScalingFixture(t)
	h.mutate(t, "RegisterScalableTarget", "", map[string]any{"MinCapacity": int64(2), "MaxCapacity": int64(8)})
	one := map[string]any{
		"Schedule":             "at(" + h.legacy.clock.Add(time.Hour).UTC().Format(appScalingClock) + ")",
		"ScalableTargetAction": map[string]any{"MinCapacity": int64(4)},
	}
	for i := range 50 {
		one["ScheduledActionName"] = fmt.Sprintf("action-%02d", i)
		h.mutate(t, "PutScheduledAction", "", one)
	}
	one["ScheduledActionName"] = "additional"
	h.mutate(t, "PutScheduledAction", "LimitExceededException", one)
	one["ScheduledActionName"] = "action-13"
	one["ScalableTargetAction"] = map[string]any{"MinCapacity": int64(6)}
	h.mutate(t, "PutScheduledAction", "", one)
	query := map[string]any{"ServiceNamespace": "dynamodb", "ScheduledActionNames": []any{"action-13", "additional"}}
	rows := h.callAs(t, core.Administrator, "DescribeScheduledActions", "", query)["ScheduledActions"].([]map[string]any)
	if len(rows) != 1 || rows[0]["ScheduledActionName"] != "action-13" || rows[0]["ScalableTargetAction"].(map[string]int64)["MinCapacity"] != int64(6) {
		t.Fatalf("unexpected actions after reaching quota: %v", rows)
	}
	h.mutate(t, "DeleteScheduledAction", "", map[string]any{"ScheduledActionName": "action-05"})
	one["ScheduledActionName"] = "additional"
	h.mutate(t, "PutScheduledAction", "", one)
	rows = h.callAs(t, core.Administrator, "DescribeScheduledActions", "", query)["ScheduledActions"].([]map[string]any)
	if len(rows) != 2 {
		t.Fatalf("replacement slot was not available: %v", rows)
	}
}

func TestApplicationScalingHistoryLimitIncludesFailedActivities(t *testing.T) {
	h := newScalingFixture(t)
	db := h.legacy.db.Database()
	_, err := db.Exec(`WITH RECURSIVE history(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM history WHERE i<1024)
		INSERT INTO aws_app_scaling_activities(uid,region,resource,dimension,cause,description,at_ms,status)
		SELECT 'history-'||i,'us-east-1','table/orders',?,'scheduled','prior activity',i,
		CASE WHEN i%2=0 THEN 'Successful' ELSE 'Failed' END FROM history`, autoScalingReadDimension)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TRIGGER block_history_trim BEFORE DELETE ON aws_app_scaling_activities BEGIN SELECT RAISE(IGNORE); END;`)
	if err != nil {
		t.Fatal(err)
	}
	bounds := maps.Clone(h.input)
	bounds["MinCapacity"], bounds["MaxCapacity"] = int64(5), int64(9)
	_, _, err = h.app.Invoke(t.Context(), core.Administrator, "us-east-1", "RegisterScalableTarget", bounds)
	if err == nil {
		t.Fatal("registration acknowledged a capacity change with an untrimmed history")
	}
	if r, w := h.legacy.units(t, "us-east-1", "orders"); r != 3 || w != 6 {
		t.Fatal(r, w)
	}
	_, err = db.Exec(`DROP TRIGGER block_history_trim`)
	if err != nil {
		t.Fatal(err)
	}
	h.callAs(t, core.Administrator, "RegisterScalableTarget", "", bounds)
	var total, failed, oldest, second int
	err = db.QueryRow(`SELECT count(*),sum(status='Failed'),sum(uid='history-1'),sum(uid='history-2') FROM aws_app_scaling_activities`).Scan(&total, &failed, &oldest, &second)
	if err != nil || total != 1024 || failed != 511 || oldest != 0 || second != 1 {
		t.Fatalf("history after retry: total %d failed %d earliest %d next %d: %v", total, failed, oldest, second, err)
	}
}
