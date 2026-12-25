package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const fisRole = "arn:aws:iam::000000000000:role/fis"

type fisLab struct {
	*harness
	t *testing.T
}

// newFISLab starts at a clock with non-zero milliseconds, so a timestamp
// that lost its fraction is noticed.
func newFISLab(t *testing.T) *fisLab {
	t.Helper()
	h := newHarness(t, faultInjection, kinesis)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	return &fisLab{harness: h, t: t}
}

func fisStreamARN(region, name string) string {
	return "arn:aws:kinesis:" + region + ":000000000000:stream/" + name
}

func (l *fisLab) kinesisIn(region, op string, input map[string]any) reply {
	l.t.Helper()
	b := l.binding("kinesis")
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", strings.NewReader(string(data)))
	req.Header.Set("X-Amz-Target", b.model.Metadata.TargetPrefix+"."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	sign(req, b.signingName(), region)
	return l.do(req)
}

func (l *fisLab) stream(region, name string) string {
	l.t.Helper()
	expect(l.t, l.kinesisIn(region, "CreateStream", map[string]any{"StreamName": name, "ShardCount": 1}), 200, "")
	return fisStreamARN(region, name)
}

func (l *fisLab) put(region, name string) reply {
	l.t.Helper()
	return l.kinesisIn(region, "PutRecord", map[string]any{"StreamName": name, "PartitionKey": "k", "Data": "aGVsbG8="})
}

func fisTarget(arns ...string) map[string]any {
	list := []any{}
	for _, arn := range arns {
		list = append(list, arn)
	}
	return map[string]any{"resourceType": "aws:kinesis:stream", "resourceArns": list, "selectionMode": "ALL"}
}

func fisThrottleAction(target, duration string, after ...string) map[string]any {
	action := map[string]any{"actionId": fisThrottle, "parameters": map[string]any{"duration": duration, "percentage": "100"}, "targets": map[string]any{"KinesisStreams": target}}
	if len(after) > 0 {
		list := []any{}
		for _, name := range after {
			list = append(list, name)
		}
		action["startAfter"] = list
	}
	return action
}

func fisWaitAction(duration string, after ...string) map[string]any {
	action := map[string]any{"actionId": fisWait, "parameters": map[string]any{"duration": duration}}
	if len(after) > 0 {
		list := []any{}
		for _, name := range after {
			list = append(list, name)
		}
		action["startAfter"] = list
	}
	return action
}

var fisTemplateCount int

func fisTemplateBody(targets, actions map[string]any) map[string]any {
	fisTemplateCount++
	body := map[string]any{"clientToken": fmt.Sprintf("template-%d", fisTemplateCount), "description": "local fault", "roleArn": fisRole,
		"stopConditions": []any{map[string]any{"source": "none"}}, "actions": actions}
	if targets != nil {
		body["targets"] = targets
	}
	return body
}

func (l *fisLab) templateIn(region string, body map[string]any) string {
	l.t.Helper()
	r := l.in(region, "fis", "POST", "/experimentTemplates", body)
	expect(l.t, r, 200, "")
	return str(r.body["experimentTemplate"].(map[string]any)["id"])
}

func (l *fisLab) template(targets, actions map[string]any) string {
	l.t.Helper()
	return l.templateIn("us-east-1", fisTemplateBody(targets, actions))
}

var fisTokenCount int

func (l *fisLab) startIn(region, template string, extra map[string]any) reply {
	l.t.Helper()
	fisTokenCount++
	body := map[string]any{"clientToken": fmt.Sprintf("start-%d", fisTokenCount), "experimentTemplateId": template}
	for key, value := range extra {
		body[key] = value
	}
	return l.in(region, "fis", "POST", "/experiments", body)
}

func (l *fisLab) start(template string) map[string]any {
	l.t.Helper()
	r := l.startIn("us-east-1", template, nil)
	expect(l.t, r, 200, "")
	return r.body["experiment"].(map[string]any)
}

func (l *fisLab) get(id string) map[string]any {
	l.t.Helper()
	r := l.rest("fis", "GET", "/experiments/"+id, nil)
	expect(l.t, r, 200, "")
	return r.body["experiment"].(map[string]any)
}

func fisStatus(experiment map[string]any) string {
	return str(experiment["state"].(map[string]any)["status"])
}

func fisActionStatus(experiment map[string]any, name string) string {
	return str(experiment["actions"].(map[string]any)[name].(map[string]any)["state"].(map[string]any)["status"])
}

func (l *fisLab) count(query string, args ...any) int {
	l.t.Helper()
	var n int
	if err := l.db.QueryRow(query, args...).Scan(&n); err != nil {
		l.t.Fatal(err)
	}
	return n
}

func (l *fisLab) experiments() int {
	return l.count("SELECT count(*) FROM aws_catalog_resources WHERE service='fis' AND kind='experiment'")
}

func (l *fisLab) faults() int { return l.count("SELECT count(*) FROM aws_fis_faults") }

func fisSeconds(t *testing.T, value any) float64 {
	t.Helper()
	number, ok := value.(json.Number)
	if !ok {
		t.Fatalf("timestamp %v (%T) is not a JSON number", value, value)
	}
	f, err := number.Float64()
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestFISExperimentThrottlesTheTargetedKinesisStreamForTheActionWindow(t *testing.T) {
	l := newFISLab(t)
	orders := l.stream("us-east-1", "orders")
	l.stream("us-east-1", "audit")
	l.stream("ap-northeast-1", "orders")
	expect(t, l.put("us-east-1", "orders"), 200, "")
	iterator := l.kinesisIn("us-east-1", "GetShardIterator", map[string]any{"StreamName": "orders", "ShardId": kinesisShardID(0), "ShardIteratorType": "TRIM_HORIZON"})
	expect(t, iterator, 200, "")
	template := l.template(map[string]any{"streams": fisTarget(orders)}, map[string]any{"settle": fisWaitAction("PT1M"), "throttle": fisThrottleAction("streams", "PT2M", "settle")})
	begin := l.now
	started := l.start(template)
	id := str(started["id"])
	if !strings.HasPrefix(id, "EXP") || started["arn"] != "arn:aws:fis:us-east-1:000000000000:experiment/"+id || started["experimentTemplateId"] != template || started["roleArn"] != fisRole {
		t.Fatalf("experiment identity %v", started)
	}
	want := float64(begin.UnixMilli()) / 1000
	if fisSeconds(t, started["creationTime"]) != want || fisSeconds(t, started["startTime"]) != want {
		t.Fatalf("times %v %v, want %v", started["creationTime"], started["startTime"], want)
	}
	if _, ended := started["endTime"]; ended || fisStatus(started) != "running" || fisActionStatus(started, "settle") != "running" || fisActionStatus(started, "throttle") != "pending" {
		t.Fatalf("started state %v", started)
	}
	options := started["experimentOptions"].(map[string]any)
	if options["actionsMode"] != "run-all" || options["accountTargeting"] != "single-account" || options["emptyTargetResolutionMode"] != "fail" {
		t.Fatalf("options %v", options)
	}
	// The wait action injects nothing.
	expect(t, l.put("us-east-1", "orders"), 200, "")
	l.now = begin.Add(time.Minute - time.Millisecond)
	expect(t, l.put("us-east-1", "orders"), 200, "")
	l.now = begin.Add(time.Minute)
	for _, call := range []struct {
		op    string
		input map[string]any
	}{
		{"PutRecord", map[string]any{"StreamName": "orders", "PartitionKey": "k", "Data": "aGVsbG8="}},
		{"PutRecords", map[string]any{"StreamName": "orders", "Records": []any{map[string]any{"PartitionKey": "k", "Data": "aGVsbG8="}}}},
		{"GetShardIterator", map[string]any{"StreamName": "orders", "ShardId": kinesisShardID(0), "ShardIteratorType": "TRIM_HORIZON"}},
		{"GetRecords", map[string]any{"ShardIterator": iterator.body["ShardIterator"]}},
	} {
		expect(t, l.kinesisIn("us-east-1", call.op, call.input), 400, "ProvisionedThroughputExceededException")
	}
	// Operations the action does not list, other streams and other Regions keep working.
	expect(t, l.kinesisIn("us-east-1", "DescribeStreamSummary", map[string]any{"StreamName": "orders"}), 200, "")
	expect(t, l.kinesisIn("us-east-1", "ListShards", map[string]any{"StreamName": "orders"}), 200, "")
	expect(t, l.put("us-east-1", "audit"), 200, "")
	expect(t, l.put("ap-northeast-1", "orders"), 200, "")
	running := l.get(id)
	if fisStatus(running) != "running" || fisActionStatus(running, "settle") != "completed" || fisActionStatus(running, "throttle") != "running" {
		t.Fatalf("running state %v", running)
	}
	settle := running["actions"].(map[string]any)["settle"].(map[string]any)
	if fisSeconds(t, settle["startTime"]) != want || fisSeconds(t, settle["endTime"]) != want+60 {
		t.Fatalf("settle window %v", settle)
	}
	l.now = begin.Add(3*time.Minute - time.Millisecond)
	expect(t, l.put("us-east-1", "orders"), 400, "ProvisionedThroughputExceededException")
	l.now = begin.Add(3 * time.Minute)
	expect(t, l.put("us-east-1", "orders"), 200, "")
	for _, later := range []time.Duration{3 * time.Minute, 30 * time.Hour} {
		l.now = begin.Add(later)
		done := l.get(id)
		throttle := done["actions"].(map[string]any)["throttle"].(map[string]any)
		if fisStatus(done) != "completed" || fisActionStatus(done, "throttle") != "completed" || fisSeconds(t, done["endTime"]) != want+180 || fisSeconds(t, throttle["startTime"]) != want+60 || fisSeconds(t, throttle["endTime"]) != want+180 {
			t.Fatalf("completed state after %v: %v", later, done)
		}
		expect(t, l.put("us-east-1", "orders"), 200, "")
	}
	expect(t, l.rest("fis", "DELETE", "/experiments/"+id, nil), 400, "ValidationException")
}

func TestFISStopExperimentEndsTheFaultAndCancelsLaterActions(t *testing.T) {
	l := newFISLab(t)
	orders := l.stream("us-east-1", "orders")
	template := l.template(map[string]any{"streams": fisTarget(orders)}, map[string]any{
		"settle": fisWaitAction("PT1M"), "throttle": fisThrottleAction("streams", "PT10M", "settle"), "again": fisThrottleAction("streams", "PT5M", "throttle")})
	begin := l.now
	id := str(l.start(template)["id"])
	l.now = begin.Add(2*time.Minute + 500*time.Millisecond)
	expect(t, l.put("us-east-1", "orders"), 400, "ProvisionedThroughputExceededException")
	expect(t, l.rest("fis", "DELETE", "/experiments/EXPmissing", nil), 404, "ResourceNotFoundException")
	if l.faults() != 2 {
		t.Fatalf("a missing experiment changed the fault windows: %d", l.faults())
	}
	stopped := l.rest("fis", "DELETE", "/experiments/"+id, nil)
	expect(t, stopped, 200, "")
	experiment := stopped.body["experiment"].(map[string]any)
	at := float64(l.now.UnixMilli()) / 1000
	throttle := experiment["actions"].(map[string]any)["throttle"].(map[string]any)
	if fisStatus(experiment) != "stopped" || fisSeconds(t, experiment["endTime"]) != at || fisActionStatus(experiment, "settle") != "completed" || fisActionStatus(experiment, "throttle") != "stopped" || fisSeconds(t, throttle["endTime"]) != at || fisActionStatus(experiment, "again") != "cancelled" {
		t.Fatalf("stopped state %v", experiment)
	}
	if _, ran := experiment["actions"].(map[string]any)["again"].(map[string]any)["startTime"]; ran {
		t.Fatal("a cancelled action reports a start time")
	}
	expect(t, l.put("us-east-1", "orders"), 200, "")
	// The second action's window would have opened later; it must never open.
	for _, later := range []time.Duration{12 * time.Minute, 20 * time.Hour} {
		l.now = begin.Add(later)
		expect(t, l.put("us-east-1", "orders"), 200, "")
		if after := l.get(id); fisStatus(after) != "stopped" || fisActionStatus(after, "again") != "cancelled" {
			t.Fatalf("state after stop %v", after)
		}
	}
	expect(t, l.rest("fis", "DELETE", "/experiments/"+id, nil), 400, "ValidationException")
}

func TestFISStartExperimentRefusesWhatItCannotRunAndStoresNothing(t *testing.T) {
	l := newFISLab(t)
	orders := l.stream("us-east-1", "orders")
	target := map[string]any{"streams": fisTarget(orders)}
	with := func(base map[string]any, key string, value any) map[string]any {
		out := map[string]any{}
		for k, v := range base {
			out[k] = v
		}
		out[key] = value
		return out
	}
	parameters := func(values map[string]any) map[string]any {
		return map[string]any{"a": map[string]any{"actionId": fisThrottle, "parameters": values, "targets": map[string]any{"KinesisStreams": "streams"}}}
	}
	wide := map[string]any{}
	for i := 0; i < 11; i++ {
		wide[fmt.Sprintf("w%02d", i)] = fisWaitAction("PT1M")
	}
	cases := []struct {
		name    string
		targets map[string]any
		actions map[string]any
		patch   func(body map[string]any)
		status  int
		code    string
	}{
		{"an action the simulator cannot run", nil, map[string]any{"a": map[string]any{"actionId": "aws:ec2:stop-instances"}}, nil, 400, "ValidationException"},
		{"a sampled percentage", target, parameters(map[string]any{"duration": "PT1M", "percentage": "50"}), nil, 400, "ValidationException"},
		{"percentage zero", target, parameters(map[string]any{"duration": "PT1M", "percentage": "0"}), nil, 400, "ValidationException"},
		{"percentage above 100", target, parameters(map[string]any{"duration": "PT1M", "percentage": "101"}), nil, 400, "ValidationException"},
		{"percentage with a leading zero", target, parameters(map[string]any{"duration": "PT1M", "percentage": "0100"}), nil, 400, "ValidationException"},
		{"percentage that is no number", target, parameters(map[string]any{"duration": "PT1M", "percentage": "all"}), nil, 400, "ValidationException"},
		{"a missing percentage", target, parameters(map[string]any{"duration": "PT1M"}), nil, 400, "ValidationException"},
		{"a missing duration", target, parameters(map[string]any{"percentage": "100"}), nil, 400, "ValidationException"},
		{"an unknown parameter", target, parameters(map[string]any{"duration": "PT1M", "percentage": "100", "service": "kinesis"}), nil, 400, "ValidationException"},
		{"a parameter the wait action lacks", nil, map[string]any{"a": map[string]any{"actionId": fisWait, "parameters": map[string]any{"duration": "PT1M", "percentage": "100"}}}, nil, 400, "ValidationException"},
		{"a duration below one minute", nil, map[string]any{"a": fisWaitAction("PT59S")}, nil, 400, "ValidationException"},
		{"a duration above 12 hours", nil, map[string]any{"a": fisWaitAction("PT12H1S")}, nil, 400, "ValidationException"},
		{"a duration without the time designator", nil, map[string]any{"a": fisWaitAction("P1M")}, nil, 400, "ValidationException"},
		{"a duration without a component", nil, map[string]any{"a": fisWaitAction("PT")}, nil, 400, "ValidationException"},
		{"a fractional duration", nil, map[string]any{"a": fisWaitAction("PT1.5M")}, nil, 400, "ValidationException"},
		{"a duration with trailing text", nil, map[string]any{"a": fisWaitAction("PT1Mx")}, nil, 400, "ValidationException"},
		{"components out of order", nil, map[string]any{"a": fisWaitAction("PT1M1H")}, nil, 400, "ValidationException"},
		{"a wait action with a target", target, map[string]any{"a": with(fisWaitAction("PT1M"), "targets", map[string]any{"KinesisStreams": "streams"})}, nil, 400, "ValidationException"},
		{"a throttle action under another target key", target, map[string]any{"a": with(fisThrottleAction("streams", "PT1M"), "targets", map[string]any{"Streams": "streams"})}, nil, 400, "ValidationException"},
		{"a throttle action with two targets", target, map[string]any{"a": with(fisThrottleAction("streams", "PT1M"), "targets", map[string]any{"KinesisStreams": "streams", "Streams": "streams"})}, nil, 400, "ValidationException"},
		{"a throttle action naming no template target", target, map[string]any{"a": fisThrottleAction("other", "PT1M")}, nil, 400, "ValidationException"},
		{"a target of another resource type", map[string]any{"streams": with(fisTarget(orders), "resourceType", "aws:ec2:instance")}, map[string]any{"a": fisWaitAction("PT1M")}, nil, 400, "ValidationException"},
		{"a target resolved by tags", map[string]any{"streams": map[string]any{"resourceType": "aws:kinesis:stream", "resourceTags": map[string]any{"env": "prod"}, "selectionMode": "ALL"}}, map[string]any{"a": fisWaitAction("PT1M")}, nil, 400, "ValidationException"},
		{"a target with filters", map[string]any{"streams": with(fisTarget(orders), "filters", []any{map[string]any{"path": "StreamStatus", "values": []any{"ACTIVE"}}})}, map[string]any{"a": fisWaitAction("PT1M")}, nil, 400, "ValidationException"},
		{"a target with parameters", map[string]any{"streams": with(fisTarget(orders), "parameters", map[string]any{"x": "y"})}, map[string]any{"a": fisWaitAction("PT1M")}, nil, 400, "ValidationException"},
		{"a sampled selection mode", map[string]any{"streams": with(fisTarget(orders), "selectionMode", "COUNT(1)")}, map[string]any{"a": fisWaitAction("PT1M")}, nil, 400, "ValidationException"},
		{"a target without ARNs", map[string]any{"streams": map[string]any{"resourceType": "aws:kinesis:stream", "selectionMode": "ALL"}}, map[string]any{"a": fisWaitAction("PT1M")}, nil, 400, "ValidationException"},
		{"startAfter an unknown action", nil, map[string]any{"a": fisWaitAction("PT1M", "b")}, nil, 400, "ValidationException"},
		{"startAfter itself", nil, map[string]any{"a": fisWaitAction("PT1M", "a")}, nil, 400, "ValidationException"},
		{"a startAfter cycle", nil, map[string]any{"a": fisWaitAction("PT1M", "b"), "b": fisWaitAction("PT1M", "a")}, nil, 400, "ValidationException"},
		{"a CloudWatch alarm stop condition", nil, map[string]any{"a": fisWaitAction("PT1M")}, func(body map[string]any) {
			body["stopConditions"] = []any{map[string]any{"source": "aws:cloudwatch:alarm", "value": "arn:aws:cloudwatch:us-east-1:000000000000:alarm:high"}}
		}, 400, "ValidationException"},
		{"a log configuration", nil, map[string]any{"a": fisWaitAction("PT1M")}, func(body map[string]any) {
			body["logConfiguration"] = map[string]any{"logSchemaVersion": 2, "s3Configuration": map[string]any{"bucketName": "logs-bucket"}}
		}, 400, "ValidationException"},
		{"a report configuration", nil, map[string]any{"a": fisWaitAction("PT1M")}, func(body map[string]any) {
			body["experimentReportConfiguration"] = map[string]any{"outputs": map[string]any{"s3Configuration": map[string]any{"bucketName": "reports-bucket"}}}
		}, 400, "ValidationException"},
		{"no action", nil, map[string]any{}, nil, 400, "ValidationException"},
		{"more than 12 hours of chained actions", nil, map[string]any{"a": fisWaitAction("PT12H"), "b": fisWaitAction("PT1M", "a")}, nil, 402, "ServiceQuotaExceededException"},
		{"more than ten parallel actions", nil, wide, nil, 402, "ServiceQuotaExceededException"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := fisTemplateBody(tc.targets, tc.actions)
			if tc.patch != nil {
				tc.patch(body)
			}
			template := l.templateIn("us-east-1", body)
			expect(t, l.startIn("us-east-1", template, nil), tc.status, tc.code)
			if l.experiments() != 0 || l.faults() != 0 || l.count("SELECT count(*) FROM aws_catalog_idempotency WHERE operation='StartExperiment'") != 0 {
				t.Fatal("a refused StartExperiment stored state")
			}
			expect(t, l.put("us-east-1", "orders"), 200, "")
		})
	}
	expect(t, l.startIn("us-east-1", "EXTmissing", nil), 404, "ResourceNotFoundException")
	expect(t, l.startIn("us-east-1", l.template(nil, map[string]any{"a": fisWaitAction("PT1M")}), map[string]any{"experimentOptions": map[string]any{"actionsMode": "some"}}), 400, "ValidationException")
	expect(t, l.rest("fis", "POST", "/experiments", map[string]any{"experimentTemplateId": "EXTmissing"}), 400, "ValidationException")
	if l.experiments() != 0 {
		t.Fatal("a refused StartExperiment stored an experiment")
	}
	// The boundaries themselves run: exactly 12 hours, ten parallel actions and every duration unit.
	delete(wide, "w10")
	for _, actions := range []map[string]any{{"a": fisWaitAction("PT12H")}, wide, {"a": fisWaitAction("PT1H1M1S")}, {"a": fisWaitAction("PT60S")}} {
		id := str(l.start(l.template(nil, actions))["id"])
		expect(t, l.rest("fis", "DELETE", "/experiments/"+id, nil), 200, "")
	}
}

func TestFISExperimentFailsWhenATargetARNDoesNotResolve(t *testing.T) {
	l := newFISLab(t)
	orders := l.stream("us-east-1", "orders")
	tokyo := l.stream("ap-northeast-1", "tokyo")
	for name, arns := range map[string][]string{"missing": {orders, fisStreamARN("us-east-1", "gone")}, "another Region": {tokyo}, "another service": {"arn:aws:sqs:us-east-1:000000000000:orders"}} {
		t.Run(name, func(t *testing.T) {
			for _, mode := range []string{"fail", "skip"} {
				body := fisTemplateBody(map[string]any{"streams": fisTarget(arns...)}, map[string]any{"throttle": fisThrottleAction("streams", "PT5M")})
				body["experimentOptions"] = map[string]any{"emptyTargetResolutionMode": mode}
				started := l.start(l.templateIn("us-east-1", body))
				state := started["state"].(map[string]any)
				failure, _ := state["error"].(map[string]any)
				if state["status"] != "failed" || failure["code"] != "InvalidTarget" || failure["location"] != "Target streams" || failure["accountId"] != "000000000000" || fisActionStatus(started, "throttle") != "pending" {
					t.Fatalf("failed state %v", started)
				}
				if fisSeconds(t, started["endTime"]) != fisSeconds(t, started["startTime"]) {
					t.Fatalf("a failed experiment must end when it starts: %v", started)
				}
				listed := l.rest("fis", "GET", "/experiments/"+str(started["id"])+"/resolvedTargets", nil)
				expect(t, listed, 200, "")
				if len(listed.body["resolvedTargets"].([]any)) != 0 || l.faults() != 0 {
					t.Fatalf("a failed experiment kept targets %v or faults %d", listed.body, l.faults())
				}
				expect(t, l.rest("fis", "DELETE", "/experiments/"+str(started["id"]), nil), 400, "ValidationException")
			}
		})
	}
	expect(t, l.put("us-east-1", "orders"), 200, "")
	expect(t, l.put("ap-northeast-1", "tokyo"), 200, "")
}

func TestFISSkipAllPreviewsTargetsWithoutInjecting(t *testing.T) {
	l := newFISLab(t)
	orders, audit := l.stream("us-east-1", "orders"), l.stream("us-east-1", "audit")
	template := l.template(map[string]any{"b": fisTarget(orders, audit, orders), "a": fisTarget(audit)}, map[string]any{"throttle": fisThrottleAction("b", "PT5M"), "wait": fisWaitAction("PT1M")})
	r := l.startIn("us-east-1", template, map[string]any{"experimentOptions": map[string]any{"actionsMode": "skip-all"}, "tags": map[string]any{"purpose": "preview"}})
	expect(t, r, 200, "")
	preview := r.body["experiment"].(map[string]any)
	id := str(preview["id"])
	if fisStatus(preview) != "completed" || fisActionStatus(preview, "throttle") != "skipped" || fisActionStatus(preview, "wait") != "skipped" || preview["experimentOptions"].(map[string]any)["actionsMode"] != "skip-all" || preview["tags"].(map[string]any)["purpose"] != "preview" {
		t.Fatalf("preview %v", preview)
	}
	if l.faults() != 0 {
		t.Fatal("skip-all stored a fault window")
	}
	expect(t, l.put("us-east-1", "orders"), 200, "")
	names := func(r reply) []string {
		t.Helper()
		expect(t, r, 200, "")
		out := []string{}
		for _, item := range r.body["resolvedTargets"].([]any) {
			target := item.(map[string]any)
			if target["resourceType"] != "aws:kinesis:stream" {
				t.Fatalf("resolved target %v", target)
			}
			out = append(out, str(target["targetName"])+"="+str(target["targetInformation"].(map[string]any)["arn"]))
		}
		return out
	}
	all := l.rest("fis", "GET", "/experiments/"+id+"/resolvedTargets", nil)
	if got := names(all); fmt.Sprint(got) != fmt.Sprint([]string{"a=" + audit, "b=" + orders, "b=" + audit}) {
		t.Fatalf("resolved targets %v", got)
	}
	if got := names(l.rest("fis", "GET", "/experiments/"+id+"/resolvedTargets?targetName=a", nil)); fmt.Sprint(got) != fmt.Sprint([]string{"a=" + audit}) {
		t.Fatalf("filtered targets %v", got)
	}
	if got := names(l.rest("fis", "GET", "/experiments/"+id+"/resolvedTargets?targetName=none", nil)); len(got) != 0 {
		t.Fatalf("unknown target name listed %v", got)
	}
	// Pages follow the token; a token belongs to its experiment and filter.
	first := l.rest("fis", "GET", "/experiments/"+id+"/resolvedTargets?maxResults=2", nil)
	token := str(first.body["nextToken"])
	if got := names(first); len(got) != 2 || token == "" {
		t.Fatalf("first page %v %q", got, token)
	}
	second := l.rest("fis", "GET", "/experiments/"+id+"/resolvedTargets?maxResults=2&nextToken="+token, nil)
	if got := names(second); fmt.Sprint(got) != fmt.Sprint([]string{"b=" + audit}) || second.body["nextToken"] != nil {
		t.Fatalf("second page %v", second.body)
	}
	expect(t, l.rest("fis", "GET", "/experiments/"+id+"/resolvedTargets?targetName=b&nextToken="+token, nil), 400, "ValidationException")
	expect(t, l.rest("fis", "GET", "/experiments/"+id+"/resolvedTargets?nextToken=0000", nil), 400, "ValidationException")
	expect(t, l.rest("fis", "GET", "/experiments/"+id+"/resolvedTargets?maxResults=0", nil), 400, "ValidationException")
	expect(t, l.rest("fis", "GET", "/experiments/"+id+"/resolvedTargets?maxResults=101", nil), 400, "ValidationException")
	expect(t, l.rest("fis", "GET", "/experiments/EXPmissing/resolvedTargets", nil), 404, "ResourceNotFoundException")
}

func TestFISClientTokenReplaysTheSameExperiment(t *testing.T) {
	l := newFISLab(t)
	template := l.template(nil, map[string]any{"wait": fisWaitAction("PT5M")})
	body := map[string]any{"clientToken": "once", "experimentTemplateId": template, "tags": map[string]any{"a": "b"}}
	first := l.rest("fis", "POST", "/experiments", body)
	expect(t, first, 200, "")
	id := str(first.body["experiment"].(map[string]any)["id"])
	l.now = l.now.Add(6 * time.Minute)
	again := l.rest("fis", "POST", "/experiments", body)
	expect(t, again, 200, "")
	replay := again.body["experiment"].(map[string]any)
	if replay["id"] != id || fisStatus(replay) != "completed" || l.experiments() != 1 {
		t.Fatalf("replay %v with %d experiments", replay, l.experiments())
	}
	body["tags"] = map[string]any{"a": "c"}
	expect(t, l.rest("fis", "POST", "/experiments", body), 409, "ConflictException")
	// The token is scoped to its Region.
	other := l.templateIn("ap-northeast-1", fisTemplateBody(nil, map[string]any{"wait": fisWaitAction("PT5M")}))
	expect(t, l.in("ap-northeast-1", "fis", "POST", "/experiments", map[string]any{"clientToken": "once", "experimentTemplateId": other}), 200, "")
	if l.experiments() != 2 {
		t.Fatalf("experiments %d", l.experiments())
	}
	inject(t, l.db, "DELETE FROM aws_catalog_resources WHERE service='fis' AND kind='experiment' AND region='us-east-1'")
	body["tags"] = map[string]any{"a": "b"}
	expect(t, l.rest("fis", "POST", "/experiments", body), 409, "ConflictException")
}

func TestFISActiveExperimentQuotaCountsRunningExperimentsOfTheRegion(t *testing.T) {
	l := newFISLab(t)
	gone := fisStreamARN("us-east-1", "gone")
	short := l.template(nil, map[string]any{"wait": fisWaitAction("PT1M")})
	long := l.template(nil, map[string]any{"wait": fisWaitAction("PT1H")})
	failing := l.template(map[string]any{"s": fisTarget(gone)}, map[string]any{"t": fisThrottleAction("s", "PT1H")})
	tokyo := l.templateIn("ap-northeast-1", fisTemplateBody(nil, map[string]any{"wait": fisWaitAction("PT1H")}))
	// Failed, previewed and other Regions' experiments are not active here.
	for i := 0; i < 6; i++ {
		l.start(failing)
		expect(t, l.startIn("us-east-1", long, map[string]any{"experimentOptions": map[string]any{"actionsMode": "skip-all"}}), 200, "")
		if i < 5 {
			expect(t, l.startIn("ap-northeast-1", tokyo, nil), 200, "")
		}
	}
	expect(t, l.startIn("ap-northeast-1", tokyo, nil), 402, "ServiceQuotaExceededException")
	first := str(l.start(short)["id"])
	var stoppable string
	for i := 0; i < 4; i++ {
		stoppable = str(l.start(long)["id"])
	}
	before := l.experiments()
	expect(t, l.startIn("us-east-1", long, nil), 402, "ServiceQuotaExceededException")
	if l.experiments() != before {
		t.Fatal("a refused start stored an experiment")
	}
	expect(t, l.rest("fis", "DELETE", "/experiments/"+stoppable, nil), 200, "")
	l.start(long)
	expect(t, l.startIn("us-east-1", long, nil), 402, "ServiceQuotaExceededException")
	// The one-minute experiment completes by the clock alone and frees its slot.
	l.now = l.now.Add(time.Minute)
	if fisStatus(l.get(first)) != "completed" {
		t.Fatal("the short experiment did not complete")
	}
	l.start(long)
	expect(t, l.startIn("us-east-1", long, nil), 402, "ServiceQuotaExceededException")
}

func TestFISExperimentsAreRemoved120DaysAfterTheyEnd(t *testing.T) {
	l := newFISLab(t)
	orders := l.stream("us-east-1", "orders")
	template := l.template(map[string]any{"s": fisTarget(orders)}, map[string]any{"t": fisThrottleAction("s", "PT1M")})
	begin := l.now
	started := l.start(template)
	id, arn := str(started["id"]), str(started["arn"])
	end := begin.Add(time.Minute)
	l.now = end.Add(fisRetention - time.Millisecond)
	if fisStatus(l.get(id)) != "completed" {
		t.Fatal("the experiment must be retained for 120 days")
	}
	expect(t, l.rest("fis", "GET", "/tags/"+url.PathEscape(arn), nil), 200, "")
	if listed := l.rest("fis", "GET", "/experiments", nil).body["experiments"].([]any); len(listed) != 1 {
		t.Fatalf("listed %v", listed)
	}
	l.now = end.Add(fisRetention)
	expect(t, l.rest("fis", "GET", "/experiments/"+id, nil), 404, "ResourceNotFoundException")
	expect(t, l.rest("fis", "GET", "/experiments/"+id+"/resolvedTargets", nil), 404, "ResourceNotFoundException")
	expect(t, l.rest("fis", "DELETE", "/experiments/"+id, nil), 404, "ResourceNotFoundException")
	expect(t, l.rest("fis", "GET", "/tags/"+url.PathEscape(arn), nil), 404, "ResourceNotFoundException")
	expect(t, l.rest("fis", "POST", "/tags/"+url.PathEscape(arn), map[string]any{"tags": map[string]any{"a": "b"}}), 404, "ResourceNotFoundException")
	if listed := l.rest("fis", "GET", "/experiments", nil).body["experiments"].([]any); len(listed) != 0 {
		t.Fatalf("an expired experiment is listed: %v", listed)
	}
	if l.experiments() != 1 || l.faults() != 1 {
		t.Fatal("reads must not delete rows")
	}
	// The next start in the Region removes the row and, with it, its fault window.
	other := l.templateIn("ap-northeast-1", fisTemplateBody(nil, map[string]any{"wait": fisWaitAction("PT1M")}))
	expect(t, l.startIn("ap-northeast-1", other, nil), 200, "")
	if l.experiments() != 2 {
		t.Fatal("a start in another Region removed this Region's experiment")
	}
	l.start(template)
	if l.count("SELECT count(*) FROM aws_catalog_resources WHERE id=?", id) != 0 || l.faults() != 1 {
		t.Fatalf("expired experiment kept: rows %d faults %d", l.experiments(), l.faults())
	}
}

func TestFISAuthorizationPrecedesDisclosureAndNamesTheOfficialResources(t *testing.T) {
	l := newFISLab(t)
	orders := l.stream("us-east-1", "orders")
	body := fisTemplateBody(map[string]any{"s": fisTarget(orders)}, map[string]any{"t": fisThrottleAction("s", "PT5M"), "w": fisWaitAction("PT1M")})
	waitARN, throttleARN := "arn:aws:fis:us-east-1:000000000000:action/"+fisWait, "arn:aws:fis:us-east-1:000000000000:action/"+fisThrottle
	// A template write is authorized on every action it names.
	for _, denied := range []string{"fis:CreateExperimentTemplate", "fis:CreateExperimentTemplate " + waitARN, "fis:CreateExperimentTemplate " + throttleARN} {
		l.policy.deny[denied] = true
		expect(t, l.rest("fis", "POST", "/experimentTemplates", body), 403, "AccessDeniedException")
		delete(l.policy.deny, denied)
	}
	if l.count("SELECT count(*) FROM aws_catalog_resources WHERE service='fis'") != 0 {
		t.Fatal("a denied create stored a template")
	}
	template := l.templateIn("us-east-1", body)
	templateARN := "arn:aws:fis:us-east-1:000000000000:experiment-template/" + template
	l.policy.deny["fis:UpdateExperimentTemplate "+waitARN] = true
	expect(t, l.rest("fis", "PATCH", "/experimentTemplates/"+template, map[string]any{"actions": map[string]any{"w": fisWaitAction("PT2M")}}), 403, "AccessDeniedException")
	expect(t, l.rest("fis", "PATCH", "/experimentTemplates/EXTmissing", map[string]any{"actions": map[string]any{"w": fisWaitAction("PT2M")}}), 403, "AccessDeniedException")
	expect(t, l.rest("fis", "PATCH", "/experimentTemplates/"+template, map[string]any{"description": "no action named"}), 200, "")
	delete(l.policy.deny, "fis:UpdateExperimentTemplate "+waitARN)

	// StartExperiment needs the template and the experiment.
	for _, denied := range []string{"fis:StartExperiment", "fis:StartExperiment " + templateARN} {
		l.policy.deny[denied] = true
		expect(t, l.startIn("us-east-1", template, nil), 403, "AccessDeniedException")
		expect(t, l.startIn("us-east-1", "EXTmissing", nil), map[bool]int{true: 403, false: 404}[denied == "fis:StartExperiment"], "")
		delete(l.policy.deny, denied)
	}
	if l.experiments() != 0 || l.faults() != 0 {
		t.Fatal("a denied start stored state")
	}
	l.policy.calls = nil
	start := map[string]any{"clientToken": "authz", "experimentTemplateId": template}
	started := l.rest("fis", "POST", "/experiments", start)
	expect(t, started, 200, "")
	id := str(started.body["experiment"].(map[string]any)["id"])
	arn := "arn:aws:fis:us-east-1:000000000000:experiment/" + id
	if want := []string{"simulator-admin fis:StartExperiment " + templateARN, "simulator-admin fis:StartExperiment " + arn}; fmt.Sprint(l.policy.calls) != fmt.Sprint(want) {
		t.Fatalf("authorization calls %v, want %v", l.policy.calls, want)
	}
	// A replayed token is authorized on the experiment it names.
	l.policy.deny["fis:StartExperiment "+arn] = true
	expect(t, l.rest("fis", "POST", "/experiments", start), 403, "AccessDeniedException")
	delete(l.policy.deny, "fis:StartExperiment "+arn)
	expect(t, l.rest("fis", "POST", "/experiments", start), 200, "")

	missing := "arn:aws:fis:us-east-1:000000000000:experiment/EXPmissing"
	for _, call := range []struct{ action, method, path, missing string }{
		{"fis:GetExperiment", "GET", "/experiments/", ""},
		{"fis:ListExperimentResolvedTargets", "GET", "/experiments/", "/resolvedTargets"},
		{"fis:StopExperiment", "DELETE", "/experiments/", ""},
	} {
		for _, denied := range []string{call.action, call.action + " " + arn} {
			l.policy.deny[denied] = true
			expect(t, l.rest("fis", call.method, call.path+id+call.missing, nil), 403, "AccessDeniedException")
			delete(l.policy.deny, denied)
		}
		// A denied caller cannot learn that an experiment does not exist.
		l.policy.deny[call.action+" "+missing] = true
		expect(t, l.rest("fis", call.method, call.path+"EXPmissing"+call.missing, nil), 403, "AccessDeniedException")
		delete(l.policy.deny, call.action+" "+missing)
		expect(t, l.rest("fis", call.method, call.path+"EXPmissing"+call.missing, nil), 404, "ResourceNotFoundException")
	}
	if fisStatus(l.get(id)) != "running" {
		t.Fatal("a denied StopExperiment stopped the experiment")
	}
	expect(t, l.put("us-east-1", "orders"), 400, "ProvisionedThroughputExceededException")
	l.policy.deny["fis:ListExperiments *"] = true
	expect(t, l.rest("fis", "GET", "/experiments", nil), 403, "AccessDeniedException")
	delete(l.policy.deny, "fis:ListExperiments *")
	expect(t, l.rest("fis", "GET", "/experiments", nil), 200, "")
	for _, call := range []struct {
		action, method string
		input          any
	}{{"fis:TagResource", "POST", map[string]any{"tags": map[string]any{"a": "b"}}}, {"fis:ListTagsForResource", "GET", nil}} {
		l.policy.deny[call.action+" "+arn] = true
		expect(t, l.rest("fis", call.method, "/tags/"+url.PathEscape(arn), call.input), 403, "AccessDeniedException")
		delete(l.policy.deny, call.action+" "+arn)
		expect(t, l.rest("fis", call.method, "/tags/"+url.PathEscape(arn), call.input), 200, "")
	}
	l.policy.deny["fis:UntagResource "+arn] = true
	expect(t, l.rest("fis", "DELETE", "/tags/"+url.PathEscape(arn)+"?tagKeys=a", nil), 403, "AccessDeniedException")
	delete(l.policy.deny, "fis:UntagResource "+arn)
	if tags := l.get(id)["tags"].(map[string]any); tags["a"] != "b" {
		t.Fatalf("tags %v", tags)
	}
	expect(t, l.rest("fis", "DELETE", "/tags/"+url.PathEscape(arn)+"?tagKeys=a", nil), 200, "")
	if tags := l.get(id)["tags"].(map[string]any); len(tags) != 0 {
		t.Fatalf("tags %v", tags)
	}
}

func TestFISListExperimentsPagesFiltersAndIsolatesRegions(t *testing.T) {
	l := newFISLab(t)
	one := l.template(nil, map[string]any{"wait": fisWaitAction("PT1M")})
	two := l.template(nil, map[string]any{"wait": fisWaitAction("PT2M")})
	tokyo := l.templateIn("ap-northeast-1", fisTemplateBody(nil, map[string]any{"wait": fisWaitAction("PT1M")}))
	ids := []string{str(l.start(one)["id"]), str(l.start(two)["id"]), str(l.start(one)["id"])}
	far := l.startIn("ap-northeast-1", tokyo, nil)
	expect(t, far, 200, "")
	farID := str(far.body["experiment"].(map[string]any)["id"])
	page := func(query string) ([]string, string) {
		t.Helper()
		r := l.rest("fis", "GET", "/experiments"+query, nil)
		expect(t, r, 200, "")
		out := []string{}
		for _, item := range r.body["experiments"].([]any) {
			summary := item.(map[string]any)
			if _, full := summary["actions"]; full || fisStatus(summary) != "running" || summary["experimentOptions"] == nil {
				t.Fatalf("summary %v", summary)
			}
			fisSeconds(t, summary["creationTime"])
			out = append(out, str(summary["id"]))
		}
		return out, str(r.body["nextToken"])
	}
	if all, token := page(""); fmt.Sprint(all) != fmt.Sprint(ids) || token != "" {
		t.Fatalf("all %v %q", all, token)
	}
	first, token := page("?maxResults=1")
	second, token2 := page("?maxResults=1&nextToken=" + token)
	third, token3 := page("?maxResults=1&nextToken=" + token2)
	if fmt.Sprint(first, second, third) != fmt.Sprint(ids[:1], ids[1:2], ids[2:]) || token == "" || token2 == "" || token3 != "" {
		t.Fatalf("pages %v %v %v", first, second, third)
	}
	if only, _ := page("?experimentTemplateId=" + one); fmt.Sprint(only) != fmt.Sprint([]string{ids[0], ids[2]}) {
		t.Fatalf("filtered %v", only)
	}
	if none, _ := page("?experimentTemplateId=EXTmissing"); len(none) != 0 {
		t.Fatalf("unknown template listed %v", none)
	}
	expect(t, l.rest("fis", "GET", "/experiments?experimentTemplateId="+one+"&nextToken="+token, nil), 400, "ValidationException")
	expect(t, l.in("ap-northeast-1", "fis", "GET", "/experiments?nextToken="+token, nil), 400, "ValidationException")
	expect(t, l.rest("fis", "GET", "/experiments?nextToken=nope", nil), 400, "ValidationException")
	expect(t, l.rest("fis", "GET", "/experiments?maxResults=0", nil), 400, "ValidationException")
	expect(t, l.rest("fis", "GET", "/experiments?maxResults=101", nil), 400, "ValidationException")
	// Regions do not see each other's experiments.
	remote := l.in("ap-northeast-1", "fis", "GET", "/experiments", nil)
	if listed := remote.body["experiments"].([]any); len(listed) != 1 || listed[0].(map[string]any)["id"] != farID {
		t.Fatalf("remote list %v", remote.body)
	}
	expect(t, l.in("ap-northeast-1", "fis", "GET", "/experiments/"+ids[0], nil), 404, "ResourceNotFoundException")
	expect(t, l.in("ap-northeast-1", "fis", "DELETE", "/experiments/"+ids[0], nil), 404, "ResourceNotFoundException")
	expect(t, l.in("ap-northeast-1", "fis", "GET", "/experiments/"+ids[0]+"/resolvedTargets", nil), 404, "ResourceNotFoundException")
	expect(t, l.in("ap-northeast-1", "fis", "POST", "/experiments", map[string]any{"clientToken": "x", "experimentTemplateId": one}), 404, "ResourceNotFoundException")
	if fisStatus(l.get(ids[0])) != "running" {
		t.Fatal("another Region stopped the experiment")
	}
}

func TestFISExperimentAndFaultSurviveARestart(t *testing.T) {
	l := newFISLab(t)
	orders := l.stream("us-east-1", "orders")
	template := l.template(map[string]any{"s": fisTarget(orders)}, map[string]any{"t": fisThrottleAction("s", "PT5M")})
	before := l.start(template)
	reopened, err := New(l.db, l.engine.cfg, []*Service{faultInjection, kinesis})
	if err != nil {
		t.Fatal(err)
	}
	l.engine = reopened
	after := l.get(str(before["id"]))
	if fmt.Sprint(after) != fmt.Sprint(before) {
		t.Fatalf("experiment changed across a restart:\n%v\n%v", before, after)
	}
	expect(t, l.put("us-east-1", "orders"), 400, "ProvisionedThroughputExceededException")
	l.now = l.now.Add(5 * time.Minute)
	expect(t, l.put("us-east-1", "orders"), 200, "")
	if fisStatus(l.get(str(before["id"]))) != "completed" {
		t.Fatal("experiment did not complete after the restart")
	}
}

func TestFISFaultFollowsTheResolvedStreamIncarnation(t *testing.T) {
	l := newFISLab(t)
	orders := l.stream("us-east-1", "orders")
	template := l.template(map[string]any{"s": fisTarget(orders)}, map[string]any{"t": fisThrottleAction("s", "PT5M")})
	l.start(template)
	expect(t, l.put("us-east-1", "orders"), 400, "ProvisionedThroughputExceededException")
	expect(t, l.kinesisIn("us-east-1", "DeleteStream", map[string]any{"StreamName": "orders"}), 200, "")
	l.stream("us-east-1", "orders")
	expect(t, l.put("us-east-1", "orders"), 200, "")
}

func TestFISUnboundOperationsAnswer501(t *testing.T) {
	l := newFISLab(t)
	for _, call := range [][2]string{{"GET", "/actions"}, {"GET", "/actions/aws:fis:wait"}, {"GET", "/targetResourceTypes"}, {"GET", "/targetResourceTypes/aws:kinesis:stream"},
		{"GET", "/safetyLevers/default"}, {"PATCH", "/safetyLevers/default/state"}, {"GET", "/experiments/EXP1/targetAccountConfigurations"}, {"GET", "/experiments/EXP1/targetAccountConfigurations/000000000000"},
		{"GET", "/experimentTemplates/EXT1/targetAccountConfigurations"}, {"POST", "/experimentTemplates/EXT1/targetAccountConfigurations/000000000000"},
		{"PATCH", "/experimentTemplates/EXT1/targetAccountConfigurations/000000000000"}, {"DELETE", "/experimentTemplates/EXT1/targetAccountConfigurations/000000000000"},
		{"GET", "/experimentTemplates/EXT1/targetAccountConfigurations/000000000000"}} {
		expect(t, l.rest("fis", call[0], call[1], nil), 501, "UnknownOperationException")
	}
}

func TestFISTemplateQuotasAndOptionUpdates(t *testing.T) {
	l := newFISLab(t)
	actions := map[string]any{}
	for i := 0; i < 21; i++ {
		actions[fmt.Sprintf("a%02d", i)] = fisWaitAction("PT1M")
	}
	expect(t, l.rest("fis", "POST", "/experimentTemplates", fisTemplateBody(nil, actions)), 402, "ServiceQuotaExceededException")
	delete(actions, "a20")
	template := l.template(nil, actions)
	conditions := []any{}
	for i := 0; i < 6; i++ {
		conditions = append(conditions, map[string]any{"source": "aws:cloudwatch:alarm", "value": fmt.Sprintf("arn:aws:cloudwatch:us-east-1:000000000000:alarm:a%d", i)})
	}
	expect(t, l.rest("fis", "PATCH", "/experimentTemplates/"+template, map[string]any{"stopConditions": conditions}), 402, "ServiceQuotaExceededException")
	actions["a20"] = fisWaitAction("PT1M")
	expect(t, l.rest("fis", "PATCH", "/experimentTemplates/"+template, map[string]any{"actions": actions}), 402, "ServiceQuotaExceededException")
	expect(t, l.rest("fis", "PATCH", "/experimentTemplates/"+template, map[string]any{"stopConditions": conditions[:5]}), 200, "")
	// What GetExperimentTemplate returns goes back through UpdateExperimentTemplate.
	updated := l.rest("fis", "PATCH", "/experimentTemplates/"+template, map[string]any{"experimentOptions": map[string]any{"emptyTargetResolutionMode": "skip"}})
	expect(t, updated, 200, "")
	options := l.rest("fis", "GET", "/experimentTemplates/"+template, nil).body["experimentTemplate"].(map[string]any)["experimentOptions"].(map[string]any)
	if options["emptyTargetResolutionMode"] != "skip" || options["accountTargeting"] != "single-account" {
		t.Fatalf("options %v", options)
	}
	expect(t, l.rest("fis", "PATCH", "/experimentTemplates/"+template, map[string]any{"experimentOptions": map[string]any{"emptyTargetResolutionMode": "sometimes"}}), 400, "ValidationException")
}

// A template stored by the release before experiments existed: the generic
// create wrote exactly these members, and any action identifier was accepted.
func TestFISTemplatesStoredByThePreviousReleaseStillLoadAndAreJudgedOnStart(t *testing.T) {
	l := newFISLab(t)
	arn := "arn:aws:fis:us-east-1:000000000000:experiment-template/EXTprevious00001"
	inject(t, l.db, `INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('fis','us-east-1','experimentTemplate','','EXTprevious00001','','`+arn+`',
	 '{"actions":{"stop":{"actionId":"aws:ec2:stop-instances"}},"arn":"`+arn+`","creationTime":"2026-11-01T00:00:00Z","description":"stop instances","experimentOptions":{"accountTargeting":"single-account","emptyTargetResolutionMode":"fail"},"id":"EXTprevious00001","lastUpdateTime":"2026-11-01T00:00:00Z","roleArn":"arn:aws:iam::000000000000:role/fis","stopConditions":[{"source":"none"}],"targetAccountConfigurationsCount":0}',
	 '{"team":"a"}',900,1)`)
	reopened, err := New(l.db, l.engine.cfg, []*Service{faultInjection, kinesis})
	if err != nil {
		t.Fatal(err)
	}
	l.engine = reopened
	got := l.rest("fis", "GET", "/experimentTemplates/EXTprevious00001", nil)
	expect(t, got, 200, "")
	if template := got.body["experimentTemplate"].(map[string]any); template["description"] != "stop instances" || template["tags"].(map[string]any)["team"] != "a" {
		t.Fatalf("template %v", template)
	}
	if listed := l.rest("fis", "GET", "/experimentTemplates", nil).body["experimentTemplates"].([]any); len(listed) != 1 {
		t.Fatalf("listed %v", listed)
	}
	expect(t, l.startIn("us-east-1", "EXTprevious00001", nil), 400, "ValidationException")
	if l.experiments() != 0 {
		t.Fatal("an old template the simulator cannot run started an experiment")
	}
	expect(t, l.rest("fis", "POST", "/tags/"+url.PathEscape(arn), map[string]any{"tags": map[string]any{"team": "b"}}), 200, "")
	// Rows the previous release accepted but this one would refuse to store are refused on start, never run.
	for id, change := range map[string]string{
		"EXTprevious00002": `json_set(document,'$.stopConditions',json('[{"source":"none"},{"source":"none"},{"source":"none"},{"source":"none"},{"source":"none"},{"source":"none"}]'),'$.actions',json('{"wait":{"actionId":"aws:fis:wait","parameters":{"duration":"PT1M"}}}'))`,
		"EXTprevious00003": `json_set(document,'$.experimentOptions.accountTargeting','multi-account','$.actions',json('{"wait":{"actionId":"aws:fis:wait","parameters":{"duration":"PT1M"}}}'))`,
	} {
		inject(t, l.db, `INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) SELECT service,region,kind,parent,'`+id+`',name,'arn:aws:fis:us-east-1:000000000000:experiment-template/`+id+`',`+change+`,tags,seq+substr('`+id+`',-1),1 FROM aws_catalog_resources WHERE id='EXTprevious00001'`)
		expect(t, l.startIn("us-east-1", id, nil), 400, "ValidationException")
	}
	if l.experiments() != 0 {
		t.Fatal("an old template the simulator cannot run started an experiment")
	}
	expect(t, l.rest("fis", "PATCH", "/experimentTemplates/EXTprevious00001", map[string]any{"actions": map[string]any{"wait": fisWaitAction("PT1M")}}), 200, "")
	if fisStatus(l.start("EXTprevious00001")) != "running" {
		t.Fatal("the updated template did not start")
	}
}

func TestFISDamagedExperimentRowsAnswer500AndStayUntouched(t *testing.T) {
	for name, damage := range map[string]string{
		"unknown outcome":    `json_set(document,'$.outcome','paused')`,
		"window not a pair":  `json_set(document,'$.windows.wait','soon')`,
		"missing window":     `json_remove(document,'$.windows.wait')`,
		"stray window":       `json_set(document,'$.windows.other',json('{"start":1,"end":2}'))`,
		"inverted window":    `json_set(document,'$.windows.wait.end',1)`,
		"no experiment":      `json_remove(document,'$.experiment')`,
		"end before start":   `json_set(document,'$.ends',1)`,
		"failed, no reason":  `json_set(document,'$.outcome','failed')`,
		"stop time mismatch": `json_set(document,'$.outcome','stopped','$.stopped',json_extract(document,'$.start'))`,
	} {
		t.Run(name, func(t *testing.T) {
			l := newFISLab(t)
			template := l.template(nil, map[string]any{"wait": fisWaitAction("PT5M")})
			id := str(l.start(template)["id"])
			inject(t, l.db, "UPDATE aws_catalog_resources SET document="+damage+" WHERE id='"+id+"'")
			var before string
			if err := l.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE id=?", id).Scan(&before); err != nil {
				t.Fatal(err)
			}
			for _, call := range [][2]string{{"GET", "/experiments/" + id}, {"GET", "/experiments"}, {"DELETE", "/experiments/" + id}, {"GET", "/experiments/" + id + "/resolvedTargets"}} {
				if r := l.rest("fis", call[0], call[1], nil); r.status != 500 {
					t.Fatalf("%s %s: %d %s", call[0], call[1], r.status, r.raw)
				}
			}
			var after string
			if err := l.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE id=?", id).Scan(&after); err != nil || after != before {
				t.Fatalf("damaged row changed: %v", err)
			}
			// Tags of a damaged experiment stay readable, and start-up does not fail on it.
			expect(t, l.rest("fis", "GET", "/tags/"+url.PathEscape("arn:aws:fis:us-east-1:000000000000:experiment/"+id), nil), 200, "")
			if _, err := New(l.db, l.engine.cfg, []*Service{faultInjection, kinesis}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestFISConcurrentStartsAndStopsNeverAnswer500(t *testing.T) {
	l := newFISLab(t)
	orders := l.stream("us-east-1", "orders")
	template := l.template(map[string]any{"s": fisTarget(orders)}, map[string]any{"t": fisThrottleAction("s", "PT5M")})
	run := func(n int, call func(i int) reply) map[int]int {
		var wg sync.WaitGroup
		var mu sync.Mutex
		seen := map[int]int{}
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r := call(i)
				mu.Lock()
				seen[r.status]++
				mu.Unlock()
			}()
		}
		wg.Wait()
		return seen
	}
	// One token: every caller gets the same experiment or is told to retry.
	same := run(12, func(int) reply {
		return l.rest("fis", "POST", "/experiments", map[string]any{"clientToken": "shared", "experimentTemplateId": template})
	})
	if same[200] == 0 || same[200]+same[409] != 12 || l.experiments() != 1 {
		t.Fatalf("shared token %v with %d experiments", same, l.experiments())
	}
	// Distinct tokens: the quota of five active experiments holds.
	distinct := run(12, func(i int) reply {
		return l.rest("fis", "POST", "/experiments", map[string]any{"clientToken": fmt.Sprintf("own-%d", i), "experimentTemplateId": template})
	})
	if distinct[200] != 4 || distinct[402] != 8 || l.experiments() != 5 {
		t.Fatalf("distinct tokens %v with %d experiments", distinct, l.experiments())
	}
	id := str(l.rest("fis", "POST", "/experiments", map[string]any{"clientToken": "shared", "experimentTemplateId": template}).body["experiment"].(map[string]any)["id"])
	stops := run(12, func(int) reply { return l.rest("fis", "DELETE", "/experiments/"+id, nil) })
	if stops[200] != 1 || stops[400] != 11 {
		t.Fatalf("stops %v", stops)
	}
}

func TestFISStorageFailuresLeaveNoPartialExperiment(t *testing.T) {
	for _, op := range []string{"StartExperiment", "StopExperiment"} {
		t.Run(op, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
				now := time.Date(2026, 11, 1, 1, 2, 3, 4_000_000, time.UTC)
				cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return now }, Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
				e, err := New(db, cfg, []*Service{faultInjection, kinesis})
				if err != nil {
					t.Fatal(err)
				}
				call := func(ctx context.Context, model, operation string, input map[string]any) (map[string]any, error) {
					for _, b := range e.bindings {
						if b.spec.Model == model {
							q := &request{e: e, b: b, op: b.ops[operation], official: b.model.Operations[operation], principal: "simulator-admin", ctx: ctx, w: httptest.NewRecorder(), region: "us-east-1", input: input}
							return q.execute()
						}
					}
					return nil, fmt.Errorf("no model %s", model)
				}
				must := func(model, operation string, input map[string]any) map[string]any {
					t.Helper()
					out, err := call(t.Context(), model, operation, input)
					if err != nil {
						t.Fatal(err)
					}
					return out
				}
				must("kinesis", "CreateStream", map[string]any{"StreamName": "orders", "ShardCount": int64(1)})
				template := must("fis", "CreateExperimentTemplate", map[string]any{"clientToken": "t", "description": "d", "roleArn": fisRole, "stopConditions": []any{map[string]any{"source": "none"}},
					"targets": map[string]any{"s": fisTarget(fisStreamARN("us-east-1", "orders"))}, "actions": map[string]any{"t": fisThrottleAction("s", "PT5M")}})["experimentTemplate"].(map[string]any)
				start := map[string]any{"clientToken": "s", "experimentTemplateId": template["id"]}
				if op == "StartExperiment" {
					return func(ctx context.Context) error {
						_, err := call(ctx, "fis", "StartExperiment", start)
						return err
					}
				}
				id := must("fis", "StartExperiment", start)["experiment"].(map[string]any)["id"]
				return func(ctx context.Context) error {
					_, err := call(ctx, "fis", "StopExperiment", map[string]any{"id": id})
					return err
				}
			})
		})
	}
}

func TestFISDurationParsesWholeHoursMinutesAndSeconds(t *testing.T) {
	for text, want := range map[string]time.Duration{"PT1M": time.Minute, "PT90S": 90 * time.Second, "PT2H": 2 * time.Hour, "PT1H30M": 90 * time.Minute, "PT1H2M3S": time.Hour + 2*time.Minute + 3*time.Second, "PT0S": 0} {
		if got, ok := fisDuration(text); !ok || got != want {
			t.Errorf("%s: %v %v", text, got, ok)
		}
	}
	for _, text := range []string{"", "PT", "P1D", "PT1D", "1M", "PT-1M", "PT1.5M", "pt1m", " PT1M", "PT1M ", "PT1S1M", "PT1M1M", "PT123456M", "P1DT1M"} {
		if _, ok := fisDuration(text); ok {
			t.Errorf("%q was accepted", text)
		}
	}
}

// The service authorization reference lists iam:PassRole and fis:TagResource
// as dependent actions of CreateExperimentTemplate, iam:PassRole of
// UpdateExperimentTemplate and fis:TagResource of StartExperiment.
func TestFISDependentActionsOfTheServiceAuthorizationReference(t *testing.T) {
	l := newFISLab(t)
	body := func() map[string]any {
		b := fisTemplateBody(nil, map[string]any{"w": fisWaitAction("PT1M")})
		b["tags"] = map[string]any{"team": "red"}
		return b
	}
	stored := func() int {
		return l.count("SELECT count(*) FROM aws_catalog_resources WHERE service='fis' AND kind='experimentTemplate'")
	}
	for _, denied := range []string{"iam:PassRole", "iam:PassRole " + fisRole, "fis:TagResource"} {
		l.policy.deny[denied] = true
		r := l.rest("fis", "POST", "/experimentTemplates", body())
		expect(t, r, 403, "AccessDeniedException")
		if r.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" || stored() != 0 {
			t.Fatalf("%s: decision %q, %d templates", denied, r.header.Get("X-Simulator-IAM-Decision"), stored())
		}
		delete(l.policy.deny, denied)
	}
	// Without tags no TagResource is needed; with an allowed role the create succeeds.
	l.policy.deny["fis:TagResource"] = true
	untagged := body()
	delete(untagged, "tags")
	l.policy.calls = nil
	r := l.rest("fis", "POST", "/experimentTemplates", untagged)
	expect(t, r, 200, "")
	if !slices.Contains(l.policy.calls, "simulator-admin iam:PassRole "+fisRole) {
		t.Fatalf("create calls %v", l.policy.calls)
	}
	delete(l.policy.deny, "fis:TagResource")
	l.policy.calls = nil
	r = l.rest("fis", "POST", "/experimentTemplates", body())
	expect(t, r, 200, "")
	template := str(r.body["experimentTemplate"].(map[string]any)["id"])
	templateARN := "arn:aws:fis:us-east-1:000000000000:experiment-template/" + template
	if !slices.Contains(l.policy.calls, "simulator-admin fis:TagResource "+templateARN) {
		t.Fatalf("tagged create calls %v", l.policy.calls)
	}

	// UpdateExperimentTemplate passes the role it names, and only then.
	other := "arn:aws:iam::000000000000:role/other"
	l.policy.deny["iam:PassRole "+other] = true
	expect(t, l.rest("fis", "PATCH", "/experimentTemplates/"+template, map[string]any{"roleArn": other}), 403, "AccessDeniedException")
	if got := l.rest("fis", "GET", "/experimentTemplates/"+template, nil).body["experimentTemplate"].(map[string]any)["roleArn"]; got != fisRole {
		t.Fatalf("a denied update changed the role to %v", got)
	}
	expect(t, l.rest("fis", "PATCH", "/experimentTemplates/"+template, map[string]any{"description": "no role named"}), 200, "")
	delete(l.policy.deny, "iam:PassRole "+other)
	l.policy.calls = nil
	expect(t, l.rest("fis", "PATCH", "/experimentTemplates/"+template, map[string]any{"roleArn": other}), 200, "")
	if !slices.Contains(l.policy.calls, "simulator-admin iam:PassRole "+other) {
		t.Fatalf("update calls %v", l.policy.calls)
	}

	// StartExperiment with tags needs fis:TagResource on the experiment.
	for _, denied := range []string{"fis:TagResource"} {
		l.policy.deny[denied] = true
		expect(t, l.startIn("us-east-1", template, map[string]any{"tags": map[string]any{"k": "v"}}), 403, "AccessDeniedException")
		if l.experiments() != 0 {
			t.Fatal("a start denied tagging stored an experiment")
		}
		expect(t, l.startIn("us-east-1", template, nil), 200, "")
		delete(l.policy.deny, denied)
	}
	l.policy.calls = nil
	started := l.startIn("us-east-1", template, map[string]any{"tags": map[string]any{"k": "v"}})
	expect(t, started, 200, "")
	arn := str(started.body["experiment"].(map[string]any)["arn"])
	if !slices.Contains(l.policy.calls, "simulator-admin fis:TagResource "+arn) || slices.Contains(l.policy.calls, "simulator-admin iam:PassRole "+fisRole) {
		t.Fatalf("start calls %v", l.policy.calls)
	}
}

// One page of ListExperiments and one StartExperiment read only the rows they
// need: decoding is limited to the page, so a damaged experiment outside the
// page does not fail it, and the index row follows the experiment's end time.
func TestFISListExperimentsDecodesOnlyThePageAndTheIndexFollowsTheExperiment(t *testing.T) {
	l := newFISLab(t)
	l.harness.faults = nil // The test damages the stored state.
	template := l.template(nil, map[string]any{"wait": fisWaitAction("PT1M")})
	ids := []string{}
	for range 4 {
		ids = append(ids, str(l.start(template)["id"]))
	}
	// Damage the last experiment: the first page of two never reads it.
	inject(t, l.db, "UPDATE aws_catalog_resources SET document=json_set(document,'$.outcome','paused') WHERE id='"+ids[3]+"'")
	r := l.rest("fis", "GET", "/experiments?maxResults=2", nil)
	expect(t, r, 200, "")
	if listed := r.body["experiments"].([]any); len(listed) != 2 || listed[0].(map[string]any)["id"] != ids[0] || str(r.body["nextToken"]) == "" {
		t.Fatalf("first page %v", r.body)
	}
	r = l.rest("fis", "GET", "/experiments?maxResults=1&nextToken="+str(r.body["nextToken"]), nil)
	expect(t, r, 200, "")
	if listed := r.body["experiments"].([]any); len(listed) != 1 || listed[0].(map[string]any)["id"] != ids[2] {
		t.Fatalf("second page %v", r.body)
	}
	if r := l.rest("fis", "GET", "/experiments?maxResults=1&nextToken="+str(r.body["nextToken"]), nil); r.status != 500 {
		t.Fatalf("the page holding the damaged row answered %d", r.status)
	}
	var ends int64
	if err := l.db.QueryRow("SELECT ends FROM aws_fis_experiments WHERE id=?", ids[0]).Scan(&ends); err != nil || ends != l.now.Add(time.Minute).UnixMilli() {
		t.Fatalf("index end %d, %v", ends, err)
	}
	expect(t, l.rest("fis", "DELETE", "/experiments/"+ids[0], nil), 200, "")
	if err := l.db.QueryRow("SELECT ends FROM aws_fis_experiments WHERE id=?", ids[0]).Scan(&ends); err != nil || ends != l.now.UnixMilli() {
		t.Fatalf("index end after stop %d, %v", ends, err)
	}
	// A stopped experiment no longer counts towards the active quota.
	// Three run; two more reach the quota of five.
	expect(t, l.startIn("us-east-1", template, nil), 200, "")
	expect(t, l.startIn("us-east-1", template, nil), 200, "")
	expect(t, l.startIn("us-east-1", template, nil), 402, "ServiceQuotaExceededException")
}

func TestFISStartExperimentRefusesNULInTheClientTokenAndTags(t *testing.T) {
	l := newFISLab(t)
	template := l.template(nil, map[string]any{"wait": fisWaitAction("PT1M")})
	for _, body := range []map[string]any{
		{"clientToken": "a\x00b", "experimentTemplateId": template},
		{"clientToken": "nul-key", "experimentTemplateId": template, "tags": map[string]any{"k\x00": "v"}},
		{"clientToken": "nul-value", "experimentTemplateId": template, "tags": map[string]any{"k": "a\x00b"}},
	} {
		expect(t, l.rest("fis", "POST", "/experiments", body), 400, "ValidationException")
	}
	if l.experiments() != 0 || l.count("SELECT count(*) FROM aws_catalog_idempotency WHERE service='fis' AND operation='StartExperiment'") != 0 {
		t.Fatal("a refused start stored state")
	}
	// Other control characters match the model's patterns and are kept.
	r := l.rest("fis", "POST", "/experiments", map[string]any{"clientToken": "a\x01b", "experimentTemplateId": template, "tags": map[string]any{"k": "a\x01b"}})
	expect(t, r, 200, "")
	if tags := r.body["experiment"].(map[string]any)["tags"].(map[string]any); tags["k"] != "a\x01b" {
		t.Fatalf("tags %v", tags)
	}
}

func TestFISServedReferenceListsTheModeledErrorStatuses(t *testing.T) {
	l := newFISLab(t)
	spec := l.binding("fis").openAPI()
	responses := spec["paths"].(map[string]any)["/experiments"].(map[string]any)["post"].(map[string]any)["responses"].(map[string]any)
	for _, status := range []string{"200", "400", "402", "403", "404", "409"} {
		if _, ok := responses[status]; !ok {
			t.Fatalf("POST /experiments documents %v, missing %s", slices.Sorted(maps.Keys(responses)), status)
		}
	}
	// The wire answers the documented statuses.
	template := l.template(nil, map[string]any{"wait": fisWaitAction("PT1M")})
	expect(t, l.rest("fis", "POST", "/experiments", map[string]any{"clientToken": "dup", "experimentTemplateId": template}), 200, "")
	for range 4 {
		expect(t, l.startIn("us-east-1", template, nil), 200, "")
	}
	expect(t, l.startIn("us-east-1", template, nil), 402, "ServiceQuotaExceededException")
	expect(t, l.rest("fis", "POST", "/experiments", map[string]any{"clientToken": "dup", "experimentTemplateId": template, "tags": map[string]any{"x": "y"}}), 409, "ConflictException")
}
