package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

const iotAccountARN = "arn:aws:iot:us-east-1:000000000000:"

// iotHarness binds the registry and the Jobs data plane with a clock that
// has non-zero milliseconds.
func iotHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, iotCore, iotJobsData)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	return h
}

func (h *harness) iot(method, path string, body any) reply {
	h.t.Helper()
	return h.rest("iot", method, path, body)
}

func (h *harness) device(method, path string, body any) reply {
	h.t.Helper()
	return h.rest("iot-jobs-data", method, path, body)
}

func (h *harness) iotThing(names ...string) {
	h.t.Helper()
	for _, name := range names {
		expect(h.t, h.iot("POST", "/things/"+name, map[string]any{}), 200, "")
	}
}

func (h *harness) iotGroup(name string, things ...string) {
	h.t.Helper()
	expect(h.t, h.iot("POST", "/thing-groups/"+name, map[string]any{}), 200, "")
	for _, thing := range things {
		expect(h.t, h.iot("PUT", "/thing-groups/addThingToThingGroup", map[string]any{"thingGroupName": name, "thingName": thing}), 200, "")
	}
}

func (h *harness) iotJob(id string, targets ...string) reply {
	h.t.Helper()
	list := []any{}
	for _, target := range targets {
		list = append(list, iotAccountARN+target)
	}
	return h.iot("PUT", "/jobs/"+id, map[string]any{"targets": list, "document": `{"operation":"reboot"}`})
}

func (h *harness) iotJobBody(id string) map[string]any {
	h.t.Helper()
	r := h.iot("GET", "/jobs/"+id, nil)
	expect(h.t, r, 200, "")
	return r.body["job"].(map[string]any)
}

func (h *harness) iotExecution(job, thing string) map[string]any {
	h.t.Helper()
	r := h.iot("GET", "/things/"+thing+"/jobs/"+job, nil)
	expect(h.t, r, 200, "")
	return r.body["execution"].(map[string]any)
}

func (h *harness) iotUpdate(job, thing, status string, extra ...any) reply {
	h.t.Helper()
	body := map[string]any{"status": status}
	for i := 0; i+1 < len(extra); i += 2 {
		body[extra[i].(string)] = extra[i+1]
	}
	return h.device("POST", "/things/"+thing+"/jobs/"+job, body)
}

// iotRestart opens a new engine on the same database, as a restarted process does.
func (h *harness) iotRestart() {
	h.t.Helper()
	engine, err := New(h.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{iotCore, iotJobsData})
	if err != nil {
		h.t.Fatal(err)
	}
	h.engine = engine
}

func iotNames(r reply, member string) []string {
	var out []string
	items, _ := r.body[member].([]any)
	for _, item := range items {
		switch v := item.(type) {
		case string:
			out = append(out, v)
		case map[string]any:
			for _, key := range []string{"groupName", "jobId", "thingArn"} {
				if s, ok := v[key].(string); ok {
					out = append(out, strings.TrimPrefix(s, iotAccountARN+"thing/"))
					break
				}
			}
		}
	}
	return out
}

func (h *harness) iotRows(table string) int {
	h.t.Helper()
	var n int
	if err := h.db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func TestIoTJobRunsOnEveryTargetThingAndCompletes(t *testing.T) {
	h := iotHarness(t)
	h.iotThing("pump-1", "pump-2", "pump-3")
	h.iotGroup("line-a", "pump-1", "pump-2")
	created := h.iot("PUT", "/jobs/firmware-1", map[string]any{"targets": []any{iotAccountARN + "thinggroup/line-a", iotAccountARN + "thing/pump-2", iotAccountARN + "thing/pump-3"},
		"document": "{\n\t\"version\": \"2.0\"\n}", "description": "Firmware 2.0"})
	expect(t, created, 200, "")
	if created.body["jobArn"] != iotAccountARN+"job/firmware-1" || created.body["jobId"] != "firmware-1" || created.body["description"] != "Firmware 2.0" {
		t.Fatalf("create %s", created.raw)
	}
	job := h.iotJobBody("firmware-1")
	details := job["jobProcessDetails"].(map[string]any)
	if job["status"] != "IN_PROGRESS" || job["targetSelection"] != "SNAPSHOT" || details["numberOfQueuedThings"] != json.Number("3") || job["completedAt"] != nil || job["isConcurrent"] != false {
		t.Fatalf("job %v", job)
	}
	if created, ok := job["createdAt"].(json.Number); !ok || created.String() != "1793966400.123" {
		t.Fatalf("createdAt is epoch seconds with milliseconds: %v", job["createdAt"])
	}
	if got := iotNames(h.iot("GET", "/jobs/firmware-1/things", nil), "executionSummaries"); strings.Join(got, ",") != "pump-1,pump-2,pump-3" {
		t.Fatalf("executions %v", got)
	}
	doc := h.iot("GET", "/jobs/firmware-1/job-document", nil)
	if doc.body["document"] != "{\n\t\"version\": \"2.0\"\n}" {
		t.Fatalf("document %s", doc.raw)
	}

	// The device takes the next pending execution, reports progress and finishes.
	h.now = h.now.Add(time.Second)
	next := h.device("PUT", "/things/pump-1/jobs/$next", map[string]any{"statusDetails": map[string]any{"step": "download"}})
	expect(t, next, 200, "")
	execution := next.body["execution"].(map[string]any)
	if execution["jobId"] != "firmware-1" || execution["status"] != "IN_PROGRESS" || execution["versionNumber"] != json.Number("2") ||
		execution["jobDocument"] != "{\n\t\"version\": \"2.0\"\n}" || execution["statusDetails"].(map[string]any)["step"] != "download" || execution["startedAt"] != json.Number("1793966401") || execution["queuedAt"] != json.Number("1793966400") {
		t.Fatalf("start next %s", next.raw)
	}
	again := h.device("PUT", "/things/pump-1/jobs/$next", map[string]any{"statusDetails": map[string]any{"step": "ignored"}})
	if again.body["execution"].(map[string]any)["versionNumber"] != json.Number("2") || again.body["execution"].(map[string]any)["statusDetails"].(map[string]any)["step"] != "download" {
		t.Fatalf("an IN_PROGRESS execution is returned unchanged %s", again.raw)
	}
	updated := h.iotUpdate("firmware-1", "pump-1", "SUCCEEDED", "expectedVersion", 2, "includeJobExecutionState", true, "includeJobDocument", true)
	expect(t, updated, 200, "")
	if state := updated.body["executionState"].(map[string]any); state["status"] != "SUCCEEDED" || state["versionNumber"] != json.Number("3") || updated.body["jobDocument"] == nil {
		t.Fatalf("update %s", updated.raw)
	}
	for _, thing := range []string{"pump-2", "pump-3"} {
		expect(t, h.iotUpdate("firmware-1", thing, "IN_PROGRESS"), 200, "")
	}
	h.now = h.now.Add(time.Second)
	expect(t, h.iotUpdate("firmware-1", "pump-2", "FAILED"), 200, "")
	if h.iotJobBody("firmware-1")["status"] != "IN_PROGRESS" {
		t.Fatal("a job with a pending execution is not complete")
	}
	h.now = h.now.Add(time.Second)
	expect(t, h.iotUpdate("firmware-1", "pump-3", "REJECTED", "statusDetails", map[string]any{"reason": "battery low"}), 200, "")
	job = h.iotJobBody("firmware-1")
	details = job["jobProcessDetails"].(map[string]any)
	if job["status"] != "COMPLETED" || details["numberOfSucceededThings"] != json.Number("1") || details["numberOfFailedThings"] != json.Number("1") || details["numberOfRejectedThings"] != json.Number("1") ||
		details["numberOfQueuedThings"] != json.Number("0") || job["completedAt"].(json.Number).String() != "1793966403.123" {
		t.Fatalf("completed job %v", job)
	}
	rejected := h.iotExecution("firmware-1", "pump-3")
	if rejected["status"] != "REJECTED" || rejected["statusDetails"].(map[string]any)["detailsMap"].(map[string]any)["reason"] != "battery low" || rejected["thingArn"] != iotAccountARN+"thing/pump-3" || rejected["executionNumber"] != json.Number("1") {
		t.Fatalf("execution %v", rejected)
	}
	if listed := h.iot("GET", "/jobs?status=COMPLETED", nil); len(iotNames(listed, "jobs")) != 1 {
		t.Fatalf("completed list %s", listed.raw)
	}
	if listed := h.iot("GET", "/jobs?status=IN_PROGRESS", nil); len(iotNames(listed, "jobs")) != 0 {
		t.Fatalf("in-progress list %s", listed.raw)
	}

	// The state survives a restart of the engine on the same database.
	h.iotRestart()
	if h.iotJobBody("firmware-1")["status"] != "COMPLETED" || h.iotExecution("firmware-1", "pump-1")["status"] != "SUCCEEDED" {
		t.Fatal("state after restart")
	}
	expect(t, h.iot("DELETE", "/jobs/firmware-1", nil), 200, "")
	expect(t, h.iot("GET", "/jobs/firmware-1", nil), 404, "ResourceNotFoundException")
	if h.iotRows("aws_iot_job_executions") != 0 {
		t.Fatal("executions of a deleted job remain")
	}
}

func TestIoTUnsupportedOperationsReturn501(t *testing.T) {
	h := iotHarness(t)
	expect(t, h.iot("POST", "/dynamic-thing-groups/dyn", map[string]any{"queryString": "*"}), 501, "UnknownOperationException")
	expect(t, h.iot("PUT", "/job-templates/tpl", map[string]any{"description": "d"}), 501, "UnknownOperationException")
	expect(t, h.iot("POST", "/jobs/firmware/targets", map[string]any{"targets": []any{iotAccountARN + "thing/a"}}), 501, "UnknownOperationException")
	expect(t, h.iot("PUT", "/thing-groups/updateThingGroupsForThing", map[string]any{"thingName": "a"}), 501, "UnknownOperationException")
	expect(t, h.device("POST", "/command-executions", map[string]any{"targetArn": iotAccountARN + "thing/a", "commandArn": "arn:aws:iot:us-east-1:000000000000:command/c"}), 501, "UnknownOperationException")
}

func TestIoTThingGroupMembershipIsBoundedAndFollowsTheRegistry(t *testing.T) {
	h := iotHarness(t)
	h.iotThing("sensor-1", "sensor-2")
	for i := range 11 {
		expect(t, h.iot("POST", fmt.Sprintf("/thing-groups/g%02d", i), map[string]any{}), 200, "")
	}
	add := func(group, thing string, extra ...any) reply {
		body := map[string]any{"thingGroupName": group, "thingName": thing}
		for i := 0; i+1 < len(extra); i += 2 {
			body[extra[i].(string)] = extra[i+1]
		}
		return h.iot("PUT", "/thing-groups/addThingToThingGroup", body)
	}
	for i := range 10 {
		expect(t, add(fmt.Sprintf("g%02d", i), "sensor-1"), 200, "")
	}
	expect(t, add("g00", "sensor-1"), 200, "") // already a member
	full := add("g10", "sensor-1")
	expect(t, full, 400, "InvalidRequestException")
	if !strings.Contains(str(full.body["message"]), "10 thing groups") {
		t.Fatalf("limit message %s", full.raw)
	}
	if h.iotRows("aws_iot_group_members") != 10 {
		t.Fatalf("members %d", h.iotRows("aws_iot_group_members"))
	}
	// By ARN, and with both identifiers naming the same resources.
	expect(t, h.iot("PUT", "/thing-groups/addThingToThingGroup", map[string]any{"thingGroupArn": iotAccountARN + "thinggroup/g10", "thingArn": iotAccountARN + "thing/sensor-2"}), 200, "")
	expect(t, add("g00", "sensor-2", "thingArn", iotAccountARN+"thing/sensor-2", "thingGroupArn", iotAccountARN+"thinggroup/g00", "overrideDynamicGroups", true), 200, "")
	before := h.iotRows("aws_iot_group_members")
	for _, refused := range []map[string]any{
		{"thingGroupName": "g01", "thingName": "sensor-2", "thingArn": iotAccountARN + "thing/sensor-1"},
		{"thingGroupName": "g01", "thingGroupArn": iotAccountARN + "thinggroup/g02", "thingName": "sensor-2"},
		{"thingGroupName": "g01"},
		{"thingName": "sensor-2"},
	} {
		expect(t, h.iot("PUT", "/thing-groups/addThingToThingGroup", refused), 400, "InvalidRequestException")
	}
	for _, missing := range []map[string]any{
		{"thingGroupName": "g01", "thingName": "nobody"},
		{"thingGroupName": "nogroup", "thingName": "sensor-2"},
		{"thingGroupArn": "arn:aws:iot:ap-northeast-1:000000000000:thinggroup/g01", "thingName": "sensor-2"},
		{"thingGroupArn": "arn:aws:iot:us-east-1:111111111111:thinggroup/g01", "thingName": "sensor-2"},
		{"thingGroupArn": iotAccountARN + "thing/sensor-1", "thingName": "sensor-2"},
	} {
		expect(t, h.iot("PUT", "/thing-groups/addThingToThingGroup", missing), 404, "ResourceNotFoundException")
	}
	if h.iotRows("aws_iot_group_members") != before {
		t.Fatal("a refused request changed membership")
	}
	things := iotNames(h.iot("GET", "/thing-groups/g00/things", nil), "things")
	if strings.Join(things, ",") != "sensor-1,sensor-2" {
		t.Fatalf("things in g00 %v", things)
	}
	groups := h.iot("GET", "/things/sensor-2/thing-groups", nil)
	if got := iotNames(groups, "thingGroups"); strings.Join(got, ",") != "g10,g00" || groups.body["thingGroups"].([]any)[0].(map[string]any)["groupArn"] != iotAccountARN+"thinggroup/g10" {
		t.Fatalf("groups of sensor-2 %s", groups.raw)
	}
	// Paging with signed tokens.
	var paged []string
	path := "/things/sensor-1/thing-groups?maxResults=4"
	pages := 0
	for {
		r := h.iot("GET", path, nil)
		expect(t, r, 200, "")
		paged = append(paged, iotNames(r, "thingGroups")...)
		pages++
		token, ok := r.body["nextToken"].(string)
		if !ok {
			break
		}
		path = "/things/sensor-1/thing-groups?maxResults=4&nextToken=" + url.QueryEscape(token)
		expect(t, h.iot("GET", "/thing-groups/g00/things?maxResults=4&nextToken="+url.QueryEscape(token), nil), 400, "InvalidRequestException")
	}
	if len(paged) != 10 || pages != 3 || paged[0] != "g00" || paged[9] != "g09" {
		t.Fatalf("pages %d %v", pages, paged)
	}
	expect(t, h.iot("GET", "/thing-groups/nogroup/things", nil), 404, "ResourceNotFoundException")
	expect(t, h.iot("GET", "/things/nobody/thing-groups", nil), 404, "ResourceNotFoundException")
	if got := iotNames(h.iot("GET", "/thing-groups/g00/things?recursive=true", nil), "things"); len(got) != 2 {
		t.Fatalf("recursive %v", got)
	}

	// Removing is idempotent; deleting a thing or a group ends its memberships.
	remove := func(group, thing string) reply {
		return h.iot("PUT", "/thing-groups/removeThingFromThingGroup", map[string]any{"thingGroupName": group, "thingName": thing})
	}
	expect(t, remove("g00", "sensor-2"), 200, "")
	expect(t, remove("g00", "sensor-2"), 200, "")
	expect(t, remove("g00", "nobody"), 404, "ResourceNotFoundException")
	expect(t, h.iot("DELETE", "/thing-groups/g01", nil), 200, "")
	expect(t, h.iot("POST", "/thing-groups/g01", map[string]any{}), 200, "")
	if got := iotNames(h.iot("GET", "/thing-groups/g01/things", nil), "things"); len(got) != 0 {
		t.Fatalf("a new group of the same name has members %v", got)
	}
	expect(t, add("g10", "sensor-1"), 200, "") // the deleted group no longer counts
	expect(t, h.iot("DELETE", "/things/sensor-1", nil), 200, "")
	h.iotThing("sensor-1")
	if got := iotNames(h.iot("GET", "/things/sensor-1/thing-groups", nil), "thingGroups"); len(got) != 0 {
		t.Fatalf("a new thing of the same name has groups %v", got)
	}
	if got := iotNames(h.iot("GET", "/thing-groups/g00/things", nil), "things"); len(got) != 0 {
		t.Fatalf("a deleted thing is listed %v", got)
	}
}

func TestIoTCreateJobRefusesWhatItDoesNotSimulateWithoutStoring(t *testing.T) {
	h := iotHarness(t)
	h.iotThing("pump-1")
	h.iotGroup("line-a", "pump-1")
	target := []any{iotAccountARN + "thing/pump-1"}
	h.policy.calls = nil
	refused := map[string]map[string]any{}
	for member, value := range map[string]any{
		"documentSource": "https://s3.amazonaws.com/b/k", "presignedUrlConfig": map[string]any{"expiresInSec": 60},
		"jobExecutionsRolloutConfig": map[string]any{"maximumPerMinute": 10}, "abortConfig": map[string]any{"criteriaList": []any{map[string]any{"failureType": "FAILED", "action": "CANCEL", "thresholdPercentage": 50, "minNumberOfExecutedThings": 1}}},
		"timeoutConfig": map[string]any{"inProgressTimeoutInMinutes": 10}, "namespaceId": "ns", "jobTemplateArn": "arn:aws:iot:us-east-1:000000000000:jobtemplate/t",
		"jobExecutionsRetryConfig": map[string]any{"criteriaList": []any{map[string]any{"failureType": "FAILED", "numberOfRetries": 1}}},
		"documentParameters":       map[string]any{"a": "b"}, "schedulingConfig": map[string]any{"endBehavior": "CANCEL"},
		"destinationPackageVersions": []any{"arn:aws:iot:us-east-1:000000000000:package/p/version/v"}, "tags": []any{map[string]any{"Key": "a", "Value": "b"}},
		"targetSelection": "CONTINUOUS",
	} {
		refused[member] = map[string]any{"targets": target, "document": "{}", member: value}
	}
	refused["no document"] = map[string]any{"targets": target}
	refused["document control"] = map[string]any{"targets": target, "document": "{\x00}"}
	refused["description control"] = map[string]any{"targets": target, "document": "{}", "description": "a\u0007b"}
	refused["bad target"] = map[string]any{"targets": []any{"arn:aws:iot:us-east-1:000000000000:policy/p"}, "document": "{}"}
	refused["bad name"] = map[string]any{"targets": []any{iotAccountARN + "thing/a b"}, "document": "{}"}
	refused["not an arn"] = map[string]any{"targets": []any{"pump-1"}, "document": "{}"}
	for name, body := range refused {
		r := h.iot("PUT", "/jobs/refused", body)
		expect(t, r, 400, "InvalidRequestException")
		if name != "no document" && name != "document control" && name != "description control" && !strings.Contains(r.raw, "not supported") && !strings.Contains(r.raw, "must be the ARN") {
			t.Fatalf("%s: %s", name, r.raw)
		}
	}
	many := []any{}
	for i := range 101 {
		many = append(many, fmt.Sprintf("%sthing/t%d", iotAccountARN, i))
	}
	expect(t, h.iot("PUT", "/jobs/refused", map[string]any{"targets": many, "document": "{}"}), 410, "LimitExceededException")
	expect(t, h.iot("PUT", "/jobs/refused", map[string]any{"targets": []any{}, "document": "{}"}), 400, "InvalidRequestException")
	if len(h.policy.calls) != 0 {
		t.Fatalf("refused requests reached IAM: %v", h.policy.calls)
	}
	for _, missing := range [][]any{
		{iotAccountARN + "thing/nobody"}, {iotAccountARN + "thinggroup/nogroup"},
		{"arn:aws:iot:ap-northeast-1:000000000000:thing/pump-1"}, {"arn:aws:iot:us-east-1:111111111111:thing/pump-1"},
		{iotAccountARN + "thing/pump-1", iotAccountARN + "thing/nobody"},
	} {
		expect(t, h.iot("PUT", "/jobs/refused", map[string]any{"targets": missing, "document": "{}"}), 404, "ResourceNotFoundException")
	}
	if h.iotRows("aws_iot_jobs") != 0 || h.iotRows("aws_iot_job_executions") != 0 {
		t.Fatal("a refused job was stored")
	}
	// Duplicate targets and a thing reached twice give one execution.
	expect(t, h.iot("PUT", "/jobs/dup", map[string]any{"targets": []any{iotAccountARN + "thing/pump-1", iotAccountARN + "thing/pump-1", iotAccountARN + "thinggroup/line-a"}, "document": "{}", "targetSelection": "SNAPSHOT"}), 200, "")
	if h.iotRows("aws_iot_job_executions") != 1 || len(h.iotJobBody("dup")["targets"].([]any)) != 2 {
		t.Fatalf("executions %d", h.iotRows("aws_iot_job_executions"))
	}
	expect(t, h.iotJob("dup", "thing/pump-1"), 409, "ResourceAlreadyExistsException")
	// A group with no members gives a job without executions, which is complete.
	h.iotGroup("empty")
	expect(t, h.iotJob("none", "thinggroup/empty"), 200, "")
	if job := h.iotJobBody("none"); job["status"] != "COMPLETED" || job["completedAt"] == nil {
		t.Fatalf("empty job %v", job)
	}
	expect(t, h.iot("GET", "/jobs/missing", nil), 404, "ResourceNotFoundException")
	expect(t, h.iot("GET", "/jobs/missing/job-document", nil), 404, "ResourceNotFoundException")
}

func TestIoTJobAndExecutionStateTransitions(t *testing.T) {
	h := iotHarness(t)
	h.iotThing("a", "b", "c", "d")
	expect(t, h.iotJob("j", "thing/a", "thing/b", "thing/c", "thing/d"), 200, "")
	expect(t, h.iotUpdate("j", "b", "IN_PROGRESS"), 200, "")
	expect(t, h.iotUpdate("j", "c", "IN_PROGRESS"), 200, "")
	expect(t, h.iotUpdate("j", "c", "SUCCEEDED"), 200, "")

	// Execution cancel: QUEUED, IN_PROGRESS only with force, terminal never.
	expect(t, h.iot("PUT", "/things/b/jobs/j/cancel", map[string]any{}), 409, "InvalidStateTransitionException")
	expect(t, h.iot("PUT", "/things/c/jobs/j/cancel?force=true", map[string]any{}), 409, "InvalidStateTransitionException")
	expect(t, h.iot("PUT", "/things/a/jobs/j/cancel", map[string]any{"expectedVersion": 2}), 409, "VersionConflictException")
	expect(t, h.iot("PUT", "/things/a/jobs/j/cancel", map[string]any{"expectedVersion": 1, "statusDetails": map[string]any{"why": "spare"}}), 200, "")
	if x := h.iotExecution("j", "a"); x["status"] != "CANCELED" || x["forceCanceled"] != false || x["versionNumber"] != json.Number("2") || x["statusDetails"].(map[string]any)["detailsMap"].(map[string]any)["why"] != "spare" {
		t.Fatalf("canceled execution %v", x)
	}
	expect(t, h.iotUpdate("j", "a", "IN_PROGRESS"), 409, "InvalidStateTransitionException")
	expect(t, h.iot("PUT", "/things/zz/jobs/j/cancel", map[string]any{}), 404, "ResourceNotFoundException")

	// Device statuses and the documented transitions.
	for _, status := range []string{"QUEUED", "TIMED_OUT", "REMOVED", "CANCELED", "DONE"} {
		expect(t, h.iotUpdate("j", "d", status), 400, "InvalidRequestException")
	}
	for _, status := range []string{"SUCCEEDED", "FAILED", "REJECTED"} {
		expect(t, h.iotUpdate("j", "d", status), 409, "InvalidStateTransitionException")
	}
	expect(t, h.iotUpdate("j", "c", "IN_PROGRESS"), 409, "InvalidStateTransitionException")
	expect(t, h.iotUpdate("j", "d", "IN_PROGRESS", "expectedVersion", 5), 400, "InvalidRequestException")
	expect(t, h.iotUpdate("j", "d", "IN_PROGRESS", "executionNumber", 2), 404, "ResourceNotFoundException")
	expect(t, h.iotUpdate("j", "d", "IN_PROGRESS", "stepTimeoutInMinutes", 5), 400, "InvalidRequestException")
	expect(t, h.iotUpdate("j", "d", "IN_PROGRESS", "statusDetails", map[string]any{"bad key": "x"}), 400, "InvalidRequestException")
	expect(t, h.iotUpdate("j", "d", "IN_PROGRESS", "statusDetails", map[string]any{"k": strings.Repeat("v", 1025)}), 400, "InvalidRequestException")
	eleven := map[string]any{}
	for i := range 11 {
		eleven[fmt.Sprintf("k%d", i)] = "v"
	}
	expect(t, h.iotUpdate("j", "d", "IN_PROGRESS", "statusDetails", eleven), 400, "InvalidRequestException")
	if x := h.iotExecution("j", "d"); x["status"] != "QUEUED" || x["versionNumber"] != json.Number("1") {
		t.Fatalf("refused updates changed the execution %v", x)
	}
	expect(t, h.iotUpdate("j", "d", "IN_PROGRESS", "statusDetails", map[string]any{"k": strings.Repeat("v", 1024)}), 200, "")
	expect(t, h.iotUpdate("j", "d", "IN_PROGRESS", "expectedVersion", 2), 200, "")
	if x := h.iotExecution("j", "d"); x["versionNumber"] != json.Number("3") || x["statusDetails"] == nil {
		t.Fatalf("details are kept when an update sends none %v", x)
	}

	// Job cancel without force leaves IN_PROGRESS executions to their devices.
	expect(t, h.iot("DELETE", "/jobs/j", nil), 409, "InvalidStateTransitionException")
	canceled := h.iot("PUT", "/jobs/j/cancel", map[string]any{"reasonCode": "OPERATOR_STOP", "comment": "stop"})
	expect(t, canceled, 200, "")
	job := h.iotJobBody("j")
	if job["status"] != "CANCELED" || job["forceCanceled"] != false || job["reasonCode"] != "OPERATOR_STOP" || job["comment"] != "stop" {
		t.Fatalf("canceled job %v", job)
	}
	expect(t, h.iot("PUT", "/jobs/j/cancel?force=true", map[string]any{}), 400, "InvalidRequestException")
	expect(t, h.iot("PUT", "/jobs/j/cancel", map[string]any{"reasonCode": "lower"}), 400, "InvalidRequestException")
	expect(t, h.iotUpdate("j", "b", "SUCCEEDED"), 200, "")
	expect(t, h.iot("DELETE", "/things/d/jobs/j/executionNumber/1", nil), 409, "InvalidStateTransitionException")
	expect(t, h.iot("DELETE", "/things/d/jobs/j/executionNumber/2?force=true", nil), 404, "ResourceNotFoundException")
	expect(t, h.iot("DELETE", "/things/d/jobs/j/executionNumber/1?force=true", nil), 200, "")
	expect(t, h.iot("DELETE", "/things/c/jobs/j/executionNumber/1", nil), 200, "")
	expect(t, h.iot("GET", "/things/c/jobs/j", nil), 404, "ResourceNotFoundException")
	expect(t, h.iot("DELETE", "/jobs/j", nil), 200, "")

	// Job cancel with force cancels IN_PROGRESS executions; the device can no longer update them.
	expect(t, h.iotJob("k", "thing/a", "thing/b"), 200, "")
	expect(t, h.iotUpdate("k", "a", "IN_PROGRESS"), 200, "")
	h.now = h.now.Add(time.Minute)
	expect(t, h.iot("PATCH", "/jobs/k", map[string]any{"description": "renamed"}), 200, "")
	if job := h.iotJobBody("k"); job["description"] != "renamed" || job["lastUpdatedAt"].(json.Number).String() != "1793966460.123" {
		t.Fatalf("updated job %v", job)
	}
	for member, value := range map[string]any{"timeoutConfig": map[string]any{"inProgressTimeoutInMinutes": 5}, "abortConfig": map[string]any{"criteriaList": []any{map[string]any{"failureType": "FAILED", "action": "CANCEL", "thresholdPercentage": 50, "minNumberOfExecutedThings": 1}}}} {
		expect(t, h.iot("PATCH", "/jobs/k", map[string]any{member: value}), 400, "InvalidRequestException")
	}
	expect(t, h.iot("PATCH", "/jobs/nojob", map[string]any{"description": "x"}), 404, "ResourceNotFoundException")
	expect(t, h.iot("PATCH", "/jobs/k", map[string]any{}), 200, "")
	if job := h.iotJobBody("k"); job["description"] != "renamed" || job["lastUpdatedAt"].(json.Number).String() != "1793966460.123" {
		t.Fatalf("an empty update changes nothing %v", job)
	}
	expect(t, h.iot("GET", "/things/a/jobs/k?executionNumber=2", nil), 404, "ResourceNotFoundException")
	if x := h.iot("GET", "/things/a/jobs/k?executionNumber=1", nil); x.status != 200 {
		t.Fatalf("execution 1 %s", x.raw)
	}
	expect(t, h.iot("PUT", "/jobs/k/cancel?force=true", map[string]any{}), 200, "")
	if x := h.iotExecution("k", "a"); x["status"] != "CANCELED" || x["forceCanceled"] != true {
		t.Fatalf("force-canceled execution %v", x)
	}
	if job := h.iotJobBody("k"); job["forceCanceled"] != true || job["jobProcessDetails"].(map[string]any)["numberOfCanceledThings"] != json.Number("2") {
		t.Fatalf("force-canceled job %v", job)
	}
	expect(t, h.iotUpdate("k", "a", "SUCCEEDED"), 409, "InvalidStateTransitionException")
	expect(t, h.iot("DELETE", "/jobs/k?namespaceId=ns", nil), 400, "InvalidRequestException")
	expect(t, h.iot("DELETE", "/jobs/k", nil), 200, "")
	expect(t, h.iot("DELETE", "/jobs/k", nil), 404, "ResourceNotFoundException")

	// DeleteJob with force removes an IN_PROGRESS job.
	expect(t, h.iotJob("m", "thing/a"), 200, "")
	expect(t, h.iot("DELETE", "/jobs/m?force=true", nil), 200, "")
	if h.iotRows("aws_iot_jobs") != 0 || h.iotRows("aws_iot_job_executions") != 0 {
		t.Fatal("rows remain")
	}
}

func TestIoTDevicePicksInProgressFirstThenOldestQueued(t *testing.T) {
	h := iotHarness(t)
	h.iotThing("dev", "other")
	for i, id := range []string{"first", "second", "third"} {
		h.now = h.now.Add(time.Duration(i) * time.Second)
		expect(t, h.iotJob(id, "thing/dev"), 200, "")
	}
	pending := h.device("GET", "/things/dev/jobs", nil)
	if strings.Join(iotNames(pending, "queuedJobs"), ",") != "first,second,third" || len(iotNames(pending, "inProgressJobs")) != 0 {
		t.Fatalf("pending %s", pending.raw)
	}
	expect(t, h.iotUpdate("second", "dev", "IN_PROGRESS"), 200, "")
	next := h.device("GET", "/things/dev/jobs/$next", nil)
	if next.body["execution"].(map[string]any)["jobId"] != "second" || next.body["execution"].(map[string]any)["jobDocument"] == nil {
		t.Fatalf("describe $next %s", next.raw)
	}
	plain := h.device("GET", "/things/dev/jobs/first?includeJobDocument=false", nil)
	if plain.body["execution"].(map[string]any)["status"] != "QUEUED" || plain.body["execution"].(map[string]any)["jobDocument"] != nil {
		t.Fatalf("describe without document %s", plain.raw)
	}
	started := h.device("PUT", "/things/dev/jobs/$next", map[string]any{})
	if started.body["execution"].(map[string]any)["jobId"] != "second" {
		t.Fatalf("an IN_PROGRESS execution comes first %s", started.raw)
	}
	expect(t, h.iotUpdate("second", "dev", "SUCCEEDED"), 200, "")
	if got := h.device("PUT", "/things/dev/jobs/$next", map[string]any{}).body["execution"].(map[string]any); got["jobId"] != "first" || got["status"] != "IN_PROGRESS" {
		t.Fatalf("then the oldest QUEUED one %v", got)
	}
	pending = h.device("GET", "/things/dev/jobs", nil)
	if strings.Join(iotNames(pending, "inProgressJobs"), ",") != "first" || strings.Join(iotNames(pending, "queuedJobs"), ",") != "third" {
		t.Fatalf("pending %s", pending.raw)
	}
	if got := h.device("PUT", "/things/other/jobs/$next", map[string]any{}); got.status != 200 || got.body["execution"] != nil {
		t.Fatalf("no pending execution %s", got.raw)
	}
	if got := h.device("GET", "/things/other/jobs/$next", nil); got.status != 200 || got.body["execution"] != nil {
		t.Fatalf("no pending execution %s", got.raw)
	}
	expect(t, h.device("GET", "/things/other/jobs/first", nil), 404, "ResourceNotFoundException")
	expect(t, h.device("GET", "/things/nobody/jobs", nil), 404, "ResourceNotFoundException")
	expect(t, h.device("PUT", "/things/dev/jobs/$next", map[string]any{"stepTimeoutInMinutes": 3}), 400, "InvalidRequestException")
	succeeded := h.device("GET", "/things/dev/jobs/second", nil)
	if succeeded.body["execution"].(map[string]any)["status"] != "SUCCEEDED" {
		t.Fatalf("a terminal execution is described %s", succeeded.raw)
	}
}

func TestIoTDeletedThingRemovesItsPendingExecutions(t *testing.T) {
	h := iotHarness(t)
	h.iotThing("keep", "gone", "done")
	expect(t, h.iotJob("j", "thing/keep", "thing/gone", "thing/done"), 200, "")
	expect(t, h.iotUpdate("j", "done", "IN_PROGRESS"), 200, "")
	expect(t, h.iotUpdate("j", "done", "SUCCEEDED"), 200, "")
	expect(t, h.iot("DELETE", "/things/gone", nil), 200, "")
	expect(t, h.iot("DELETE", "/things/done", nil), 200, "")
	if x := h.iotExecution("j", "gone"); x["status"] != "REMOVED" {
		t.Fatalf("a pending execution of a deleted thing %v", x)
	}
	if x := h.iotExecution("j", "done"); x["status"] != "SUCCEEDED" {
		t.Fatalf("a finished execution of a deleted thing %v", x)
	}
	if got := iotNames(h.iot("GET", "/jobs/j/things?status=REMOVED", nil), "executionSummaries"); strings.Join(got, ",") != "gone" {
		t.Fatalf("removed list %v", got)
	}
	expect(t, h.iot("PUT", "/things/gone/jobs/j/cancel", map[string]any{}), 409, "InvalidStateTransitionException")
	h.iotThing("gone")
	expect(t, h.iotUpdate("j", "gone", "IN_PROGRESS"), 404, "ResourceNotFoundException")
	expect(t, h.device("GET", "/things/gone/jobs/j", nil), 404, "ResourceNotFoundException")
	expect(t, h.device("GET", "/things/keep/jobs/j?executionNumber=7", nil), 404, "ResourceNotFoundException")
	if got := h.device("GET", "/things/gone/jobs", nil); len(iotNames(got, "queuedJobs")) != 0 {
		t.Fatalf("a new thing of the same name inherits executions %s", got.raw)
	}
	expect(t, h.iot("PUT", "/jobs/j/cancel", map[string]any{}), 200, "")
	if x := h.iotExecution("j", "gone"); x["status"] != "REMOVED" {
		t.Fatalf("cancel leaves a removed execution %v", x)
	}
	expect(t, h.iotUpdate("j", "keep", "IN_PROGRESS"), 409, "InvalidStateTransitionException")
	job := h.iotJobBody("j")
	if details := job["jobProcessDetails"].(map[string]any); details["numberOfRemovedThings"] != json.Number("1") || details["numberOfCanceledThings"] != json.Number("1") {
		t.Fatalf("counts %v", job)
	}
	h2 := iotHarness(t)
	h2.iotThing("x")
	expect(t, h2.iotJob("only", "thing/x"), 200, "")
	h2.now = h2.now.Add(time.Hour)
	expect(t, h2.iot("DELETE", "/things/x", nil), 200, "")
	if job := h2.iotJobBody("only"); job["status"] != "COMPLETED" || job["completedAt"].(json.Number).String() != "1793966400.123" {
		t.Fatalf("a job whose only thing was deleted %v", job)
	}
}

func TestIoTJobListsFilterAndPage(t *testing.T) {
	h := iotHarness(t)
	h.iotThing("a", "b")
	h.iotGroup("grp", "a")
	for i := range 5 {
		h.now = h.now.Add(time.Second)
		expect(t, h.iotJob(fmt.Sprintf("job-%d", i), "thing/a"), 200, "")
	}
	expect(t, h.iotJob("by-group", "thinggroup/grp"), 200, "")
	expect(t, h.iot("PUT", "/jobs/job-0/cancel", map[string]any{}), 200, "")
	list := func(query string) []string {
		r := h.iot("GET", "/jobs"+query, nil)
		expect(t, r, 200, "")
		return iotNames(r, "jobs")
	}
	if got := list(""); len(got) != 6 || got[0] != "job-0" {
		t.Fatalf("all %v", got)
	}
	if got := list("?status=CANCELED"); strings.Join(got, ",") != "job-0" {
		t.Fatalf("canceled %v", got)
	}
	if got := list("?status=IN_PROGRESS"); len(got) != 5 {
		t.Fatalf("in progress %v", got)
	}
	if got := list("?targetSelection=CONTINUOUS"); len(got) != 0 {
		t.Fatalf("continuous %v", got)
	}
	if got := list("?targetSelection=SNAPSHOT&thingGroupName=grp"); strings.Join(got, ",") != "by-group" {
		t.Fatalf("group %v", got)
	}
	var groupID string
	if err := h.db.QueryRow("SELECT id FROM aws_catalog_resources WHERE kind='thingGroup' AND name='grp'").Scan(&groupID); err != nil {
		t.Fatal(err)
	}
	if got := list("?thingGroupId=" + groupID); strings.Join(got, ",") != "by-group" {
		t.Fatalf("group id %v", got)
	}
	if got := list("?thingGroupId=" + groupID + "&thingGroupName=other"); len(got) != 0 {
		t.Fatalf("group id and another name %v", got)
	}
	if got := list("?thingGroupId=00000000-0000-0000-0000-000000000000"); len(got) != 0 {
		t.Fatalf("unknown group id %v", got)
	}
	expect(t, h.iot("GET", "/jobs?namespaceId=ns", nil), 400, "InvalidRequestException")
	var paged []string
	query := "?maxResults=4"
	for {
		r := h.iot("GET", "/jobs"+query, nil)
		expect(t, r, 200, "")
		paged = append(paged, iotNames(r, "jobs")...)
		token, ok := r.body["nextToken"].(string)
		if !ok {
			break
		}
		query = "?maxResults=4&nextToken=" + url.QueryEscape(token)
		expect(t, h.iot("GET", "/jobs?maxResults=4&status=CANCELED&nextToken="+url.QueryEscape(token), nil), 400, "InvalidRequestException")
	}
	if len(paged) != 6 {
		t.Fatalf("paged %v", paged)
	}
	if got := iotNames(h.iot("GET", "/things/a/jobs?status=CANCELED", nil), "executionSummaries"); strings.Join(got, ",") != "job-0" {
		t.Fatalf("thing executions %v", got)
	}
	if got := iotNames(h.iot("GET", "/things/a/jobs?jobId=by-group", nil), "executionSummaries"); strings.Join(got, ",") != "by-group" {
		t.Fatalf("thing executions of one job %v", got)
	}
	thingPages := 0
	query = "?maxResults=2"
	for {
		r := h.iot("GET", "/things/a/jobs"+query, nil)
		expect(t, r, 200, "")
		thingPages++
		token, ok := r.body["nextToken"].(string)
		if !ok {
			break
		}
		query = "?maxResults=2&nextToken=" + url.QueryEscape(token)
	}
	if thingPages != 3 {
		t.Fatalf("thing pages %d", thingPages)
	}
	expect(t, h.iot("GET", "/things/a/jobs?namespaceId=ns", nil), 400, "InvalidRequestException")
	expect(t, h.iot("GET", "/jobs/nojob/things", nil), 404, "ResourceNotFoundException")
	if got := iotNames(h.iot("GET", "/things/b/jobs", nil), "executionSummaries"); len(got) != 0 {
		t.Fatalf("b has no executions %v", got)
	}
	if got := iotNames(h.iot("GET", "/jobs/job-1/things?status=QUEUED&maxResults=1", nil), "executionSummaries"); strings.Join(got, ",") != "a" {
		t.Fatalf("job executions %v", got)
	}
}

func TestIoTJobsAuthorizeEveryDocumentedResource(t *testing.T) {
	h := iotHarness(t)
	h.iotThing("a")
	h.iotGroup("g")
	h.policy.calls = nil
	expect(t, h.iot("PUT", "/thing-groups/addThingToThingGroup", map[string]any{"thingGroupName": "g", "thingName": "a"}), 200, "")
	expect(t, h.iot("PUT", "/jobs/j", map[string]any{"targets": []any{iotAccountARN + "thing/a", iotAccountARN + "thinggroup/g"}, "document": "{}"}), 200, "")
	expect(t, h.iot("GET", "/things/a/jobs/j", nil), 200, "")
	expect(t, h.device("POST", "/things/a/jobs/j", map[string]any{"status": "IN_PROGRESS"}), 200, "")
	expect(t, h.iot("GET", "/jobs", nil), 200, "")
	want := []string{
		"iot:AddThingToThingGroup " + iotAccountARN + "thing/a", "iot:AddThingToThingGroup " + iotAccountARN + "thinggroup/g",
		"iot:CreateJob " + iotAccountARN + "job/j", "iot:CreateJob " + iotAccountARN + "thing/a", "iot:CreateJob " + iotAccountARN + "thinggroup/g",
		"iot:DescribeJobExecution " + iotAccountARN + "job/j", "iot:DescribeJobExecution " + iotAccountARN + "thing/a",
		"iotjobsdata:UpdateJobExecution " + iotAccountARN + "thing/a", "iot:ListJobs *",
	}
	var got []string
	for _, call := range h.policy.calls {
		got = append(got, strings.SplitN(call, " ", 2)[1])
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("IAM calls\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// A deny on any one resource refuses the request before anything is read or written.
	for _, deny := range []string{"iot:CreateJob " + iotAccountARN + "thinggroup/g", "iot:CreateJob " + iotAccountARN + "job/k"} {
		h.policy.deny = map[string]bool{deny: true}
		expect(t, h.iot("PUT", "/jobs/k", map[string]any{"targets": []any{iotAccountARN + "thing/a", iotAccountARN + "thinggroup/g"}, "document": "{}"}), 403, "AccessDeniedException")
	}
	for _, deny := range []string{"iot:RemoveThingFromThingGroup " + iotAccountARN + "thing/a", "iot:RemoveThingFromThingGroup " + iotAccountARN + "thinggroup/g"} {
		h.policy.deny = map[string]bool{deny: true}
		expect(t, h.iot("PUT", "/thing-groups/removeThingFromThingGroup", map[string]any{"thingGroupName": "g", "thingName": "a"}), 403, "AccessDeniedException")
	}
	h.policy.deny = map[string]bool{"iotjobsdata:UpdateJobExecution": true}
	expect(t, h.device("POST", "/things/a/jobs/j", map[string]any{"status": "SUCCEEDED"}), 403, "AccessDeniedException")
	h.policy.deny = map[string]bool{"iot:CancelJobExecution " + iotAccountARN + "thing/a": true}
	expect(t, h.iot("PUT", "/things/a/jobs/j/cancel?force=true", map[string]any{}), 403, "AccessDeniedException")
	// Denied callers learn nothing about missing resources.
	for action, request := range map[string]func() reply{
		"iot:DescribeJob":                     func() reply { return h.iot("GET", "/jobs/missing", nil) },
		"iot:ListThingsInThingGroup":          func() reply { return h.iot("GET", "/thing-groups/missing/things", nil) },
		"iotjobsdata:GetPendingJobExecutions": func() reply { return h.device("GET", "/things/missing/jobs", nil) },
		"iot:DeleteJobExecution":              func() reply { return h.iot("DELETE", "/things/missing/jobs/missing/executionNumber/1", nil) },
		"iot:ListJobs":                        func() reply { return h.iot("GET", "/jobs", nil) },
		"iot:CancelJob":                       func() reply { return h.iot("PUT", "/jobs/missing/cancel", map[string]any{}) },
		"iot:DescribeJobExecution":            func() reply { return h.iot("GET", "/things/missing/jobs/missing", nil) },
		"iot:ListJobExecutionsForJob":         func() reply { return h.iot("GET", "/jobs/missing/things", nil) },
	} {
		h.policy.deny = map[string]bool{action: true}
		expect(t, request(), 403, "AccessDeniedException")
	}
	h.policy.deny = map[string]bool{}
	if h.iotRows("aws_iot_group_members") != 1 || h.iotRows("aws_iot_jobs") != 1 || h.iotExecution("j", "a")["status"] != "IN_PROGRESS" {
		t.Fatal("a denied request changed state")
	}
}

func TestIoTJobsAreRegional(t *testing.T) {
	h := iotHarness(t)
	h.iotThing("a")
	expect(t, h.iotJob("j", "thing/a"), 200, "")
	other := func(signing, method, path string, body any) reply {
		var data []byte
		if body != nil {
			data, _ = json.Marshal(body)
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(data))
		sign(req, signing, "ap-northeast-1")
		return h.do(req)
	}
	expect(t, other("iot", "GET", "/jobs/j", nil), 404, "ResourceNotFoundException")
	expect(t, other("iot-jobs-data", "GET", "/things/a/jobs", nil), 404, "ResourceNotFoundException")
	if got := other("iot", "GET", "/jobs", nil); len(iotNames(got, "jobs")) != 0 {
		t.Fatalf("jobs of another Region %s", got.raw)
	}
	expect(t, other("iot", "POST", "/things/a", map[string]any{}), 200, "")
	expect(t, other("iot", "PUT", "/jobs/j", map[string]any{"targets": []any{"arn:aws:iot:ap-northeast-1:000000000000:thing/a"}, "document": "{}"}), 200, "")
	expect(t, other("iot-jobs-data", "POST", "/things/a/jobs/j", map[string]any{"status": "IN_PROGRESS"}), 200, "")
	if x := h.iotExecution("j", "a"); x["status"] != "QUEUED" {
		t.Fatalf("an update in another Region changed this one %v", x)
	}
}

func TestIoTConcurrentDeviceUpdatesNeverFail(t *testing.T) {
	h := iotHarness(t)
	h.iotThing("a")
	expect(t, h.iotJob("j", "thing/a"), 200, "")
	expect(t, h.iotUpdate("j", "a", "IN_PROGRESS"), 200, "")
	var wg sync.WaitGroup
	statuses := make(chan int, 40)
	for i := range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var r reply
			switch i % 4 {
			case 0:
				r = h.iotUpdate("j", "a", "IN_PROGRESS", "expectedVersion", 2)
			case 1:
				r = h.device("PUT", "/things/a/jobs/$next", map[string]any{})
			case 2:
				r = h.iot("PUT", "/things/a/jobs/j/cancel?force=true", map[string]any{})
			default:
				r = h.iot("PUT", "/thing-groups/addThingToThingGroup", map[string]any{"thingGroupName": "none", "thingName": "a"})
			}
			statuses <- r.status
		}()
	}
	wg.Wait()
	close(statuses)
	for status := range statuses {
		if status >= 500 {
			t.Fatalf("status %d", status)
		}
	}
	if x := h.iotExecution("j", "a"); x["status"] != "CANCELED" {
		t.Fatalf("final %v", x)
	}
}

func TestIoTJobLimits(t *testing.T) {
	h := iotHarness(t)
	h.iotThing("a")
	expect(t, h.iotJob("first", "thing/a"), 200, "")
	// Fill the Region's job document budget with rows written as CreateJob writes them.
	big := strings.Repeat("x", 1<<20)
	for i := range 32 {
		document := big
		if i == 31 {
			document = big[20000:]
		}
		inject(t, h.db, fmt.Sprintf(`INSERT INTO aws_iot_jobs(region, job_id, status, force_canceled, targets, document, created_ms, updated_ms) VALUES('us-east-1','fill-%d','IN_PROGRESS',0,'[]','%s',1,1)`, i, document))
	}
	r := h.iot("PUT", "/jobs/over", map[string]any{"targets": []any{iotAccountARN + "thing/a"}, "document": strings.Repeat("y", 32768)})
	expect(t, r, 410, "LimitExceededException")
	if !strings.Contains(r.raw, "bytes") {
		t.Fatalf("budget message %s", r.raw)
	}
	expect(t, h.iotJob("small", "thing/a"), 200, "")
	inject(t, h.db, "DELETE FROM aws_iot_jobs WHERE job_id LIKE 'fill-%'")
	inject(t, h.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d)
		INSERT INTO aws_iot_job_executions(region, job_id, thing_name, thing_id, status, force_canceled, queued_ms, updated_ms, version)
		SELECT 'us-east-1','first','t'||i,'x','SUCCEEDED',0,1,1,1 FROM n`, iotMaxExecutions-2))
	r = h.iotJob("over", "thing/a")
	expect(t, r, 410, "LimitExceededException")
	if !strings.Contains(r.raw, "executions") {
		t.Fatalf("execution limit message %s", r.raw)
	}
	inject(t, h.db, "DELETE FROM aws_iot_job_executions WHERE thing_name LIKE 't%'")
	inject(t, h.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d)
		INSERT INTO aws_iot_jobs(region, job_id, status, force_canceled, targets, document, created_ms, updated_ms) SELECT 'us-east-1','n'||i,'CANCELED',0,'[]','',1,1 FROM n`, iotMaxJobs-2))
	r = h.iotJob("over", "thing/a")
	expect(t, r, 410, "LimitExceededException")
	if !strings.Contains(r.raw, "jobs") {
		t.Fatalf("job limit message %s", r.raw)
	}
	if got := h.iotRows("aws_iot_jobs"); got != iotMaxJobs {
		t.Fatalf("jobs %d", got)
	}
}

func TestIoTJobsAreAtomicUnderStorageFaults(t *testing.T) {
	serve := func(e *Engine, signing, method, path string, body any) func(context.Context) error {
		return func(ctx context.Context) error {
			var data []byte
			if body != nil {
				data, _ = json.Marshal(body)
			}
			req := httptest.NewRequest(method, path, bytes.NewReader(data)).WithContext(ctx)
			sign(req, signing, "us-east-1")
			recorder := httptest.NewRecorder()
			e.ServeHTTP(recorder, req)
			if recorder.Code != 200 {
				return fmt.Errorf("status %d: %s", recorder.Code, recorder.Body.String())
			}
			return nil
		}
	}
	scene := func(t *testing.T, db *sql.DB) *Engine {
		now := time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
		e, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
			Authorize: (&policy{deny: map[string]bool{}}).authorize, Now: func() time.Time { return now }}, []*Service{iotCore, iotJobsData})
		if err != nil {
			t.Fatal(err)
		}
		for _, step := range []func(context.Context) error{
			serve(e, "iot", "POST", "/things/a", map[string]any{}), serve(e, "iot", "POST", "/things/b", map[string]any{}),
			serve(e, "iot", "POST", "/thing-groups/g", map[string]any{}),
			serve(e, "iot", "PUT", "/thing-groups/addThingToThingGroup", map[string]any{"thingGroupName": "g", "thingName": "a"}),
			serve(e, "iot", "PUT", "/jobs/live", map[string]any{"targets": []any{iotAccountARN + "thing/a", iotAccountARN + "thing/b"}, "document": "{}"}),
			serve(e, "iot-jobs-data", "POST", "/things/b/jobs/live", map[string]any{"status": "IN_PROGRESS"}),
		} {
			if err := step(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		return e
	}
	for name, request := range map[string]func(e *Engine) func(context.Context) error{
		"create job": func(e *Engine) func(context.Context) error {
			return serve(e, "iot", "PUT", "/jobs/new", map[string]any{"targets": []any{iotAccountARN + "thinggroup/g", iotAccountARN + "thing/b"}, "document": "{}"})
		},
		"cancel job": func(e *Engine) func(context.Context) error {
			return serve(e, "iot", "PUT", "/jobs/live/cancel?force=true", map[string]any{"comment": "c"})
		},
		"start next": func(e *Engine) func(context.Context) error {
			return serve(e, "iot-jobs-data", "PUT", "/things/a/jobs/$next", map[string]any{})
		},
		"update": func(e *Engine) func(context.Context) error {
			return serve(e, "iot-jobs-data", "POST", "/things/b/jobs/live", map[string]any{"status": "SUCCEEDED"})
		},
		"add member": func(e *Engine) func(context.Context) error {
			return serve(e, "iot", "PUT", "/thing-groups/addThingToThingGroup", map[string]any{"thingGroupName": "g", "thingName": "b"})
		},
		"delete job": func(e *Engine) func(context.Context) error {
			return serve(e, "iot", "DELETE", "/jobs/live?force=true", nil)
		},
		"cancel exec": func(e *Engine) func(context.Context) error {
			return serve(e, "iot", "PUT", "/things/a/jobs/live/cancel", map[string]any{})
		},
	} {
		t.Run(name, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error { return request(scene(t, db)) })
		})
	}
	for name, request := range map[string]func(e *Engine) func(context.Context) error{
		"describe job": func(e *Engine) func(context.Context) error { return serve(e, "iot", "GET", "/jobs/live", nil) },
		"list jobs":    func(e *Engine) func(context.Context) error { return serve(e, "iot", "GET", "/jobs", nil) },
		"list execs":   func(e *Engine) func(context.Context) error { return serve(e, "iot", "GET", "/jobs/live/things", nil) },
		"thing execs":  func(e *Engine) func(context.Context) error { return serve(e, "iot", "GET", "/things/a/jobs", nil) },
		"pending": func(e *Engine) func(context.Context) error {
			return serve(e, "iot-jobs-data", "GET", "/things/a/jobs", nil)
		},
		"describe next": func(e *Engine) func(context.Context) error {
			return serve(e, "iot-jobs-data", "GET", "/things/b/jobs/$next", nil)
		},
		"group members": func(e *Engine) func(context.Context) error {
			return serve(e, "iot", "GET", "/thing-groups/g/things", nil)
		},
		"describe exec": func(e *Engine) func(context.Context) error { return serve(e, "iot", "GET", "/things/b/jobs/live", nil) },
		"group of thing": func(e *Engine) func(context.Context) error {
			return serve(e, "iot", "GET", "/things/a/thing-groups", nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			sweepFaultsMode(t, faultReported, func(t *testing.T, db *sql.DB) func(context.Context) error { return request(scene(t, db)) })
		})
	}
}

func TestIoTDamagedRowsAnswerInternalErrorAndStayAsTheyWere(t *testing.T) {
	h := iotHarness(t)
	h.iotThing("a")
	expect(t, h.iotJob("j", "thing/a"), 200, "")
	inject(t, h.db, "UPDATE aws_iot_jobs SET targets='not json' WHERE job_id='j'", "UPDATE aws_iot_job_executions SET details='[' WHERE job_id='j'")
	expect(t, h.iot("GET", "/jobs/j", nil), 500, "")
	expect(t, h.iot("GET", "/things/a/jobs/j", nil), 500, "")
	expect(t, h.iotUpdate("j", "a", "IN_PROGRESS"), 500, "")
	var targets, details string
	if err := h.db.QueryRow("SELECT j.targets, x.details FROM aws_iot_jobs j JOIN aws_iot_job_executions x USING(region, job_id)").Scan(&targets, &details); err != nil || targets != "not json" || details != "[" {
		t.Fatalf("damaged rows were rewritten: %q %q %v", targets, details, err)
	}
}
