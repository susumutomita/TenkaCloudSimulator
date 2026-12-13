package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// ccHarness binds Amazon Connect with a clock that has non-zero milliseconds.
func ccHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, connect)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	return h
}

func (h *harness) ccIn(region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "connect", region)
	return h.do(req)
}

func (h *harness) cc(method, path string, input any) reply {
	h.t.Helper()
	return h.ccIn("us-east-1", method, path, input)
}

func ccInstance(t *testing.T, h *harness, alias string) string {
	t.Helper()
	created := h.cc("PUT", "/instance", map[string]any{"IdentityManagementType": "CONNECT_MANAGED", "InstanceAlias": alias, "InboundCallsEnabled": true, "OutboundCallsEnabled": false})
	expect(t, created, 200, "")
	return str(created.body["Id"])
}

func ccQueue(t *testing.T, h *harness, instance, name string, max int) string {
	t.Helper()
	input := map[string]any{"Name": name, "HoursOfOperationId": "hours"}
	if max > 0 {
		input["MaxContacts"] = max
	}
	created := h.cc("PUT", "/queues/"+instance, input)
	expect(t, created, 200, "")
	return str(created.body["QueueId"])
}

func ccJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// ccRouting is a flow that sets attributes, compares the tier, sets the target
// queue, queues the task and, when the queue is full, marks and disconnects it.
func ccRouting(queue string) map[string]any {
	return map[string]any{
		"Version": "2019-10-30", "StartAction": "set",
		"Metadata": map[string]any{"EntryPointPosition": map[string]any{"x": 1, "y": 2}},
		"Actions": []any{
			map[string]any{"Identifier": "set", "Type": "UpdateContactAttributes",
				"Parameters":  map[string]any{"Attributes": map[string]any{"routed": "yes"}, "TargetContact": "Current"},
				"Transitions": map[string]any{"NextAction": "tier", "Errors": []any{map[string]any{"NextAction": "bye", "ErrorType": "NoMatchingError"}}}},
			map[string]any{"Identifier": "tier", "Type": "Compare", "Parameters": map[string]any{"ComparisonValue": "$.Attributes.tier"},
				"Transitions": map[string]any{
					"Conditions": []any{map[string]any{"NextAction": "queue", "Condition": map[string]any{"Operator": "Equals", "Operands": []any{"gold"}}}},
					"Errors":     []any{map[string]any{"NextAction": "basic", "ErrorType": "NoMatchingCondition"}}}},
			map[string]any{"Identifier": "basic", "Type": "UpdateContactAttributes",
				"Parameters":  map[string]any{"Attributes": map[string]any{"path": "basic"}, "TargetContact": "Current"},
				"Transitions": map[string]any{"NextAction": "bye"}},
			map[string]any{"Identifier": "queue", "Type": "UpdateContactTargetQueue", "Parameters": map[string]any{"QueueId": queue},
				"Transitions": map[string]any{"NextAction": "transfer", "Errors": []any{map[string]any{"NextAction": "bye", "ErrorType": "NoMatchingError"}}}},
			map[string]any{"Identifier": "transfer", "Type": "TransferContactToQueue",
				"Transitions": map[string]any{"Errors": []any{map[string]any{"NextAction": "full", "ErrorType": "QueueAtCapacity"}, map[string]any{"NextAction": "bye", "ErrorType": "NoMatchingError"}}}},
			map[string]any{"Identifier": "full", "Type": "UpdateContactAttributes",
				"Parameters":  map[string]any{"Attributes": map[string]any{"overflow": "yes"}, "TargetContact": "Current"},
				"Transitions": map[string]any{"NextAction": "bye"}},
			map[string]any{"Identifier": "bye", "Type": "DisconnectParticipant", "Parameters": map[string]any{}, "Transitions": map[string]any{}},
		},
	}
}

func ccFlow(t *testing.T, h *harness, instance, name string, content any, extra map[string]any) reply {
	t.Helper()
	input := map[string]any{"Name": name, "Type": "CONTACT_FLOW", "Content": ccJSON(t, content)}
	for key, value := range extra {
		input[key] = value
	}
	return h.cc("PUT", "/contact-flows/"+instance, input)
}

func ccStart(h *harness, instance, flow string, extra map[string]any) reply {
	h.t.Helper()
	input := map[string]any{"InstanceId": instance, "ContactFlowId": flow, "Name": "task"}
	for key, value := range extra {
		input[key] = value
	}
	return h.cc("PUT", "/contact/task", input)
}

func ccContact(t *testing.T, h *harness, instance, id string) map[string]any {
	t.Helper()
	got := h.cc("GET", "/contacts/"+instance+"/"+id, nil)
	expect(t, got, 200, "")
	contact, _ := got.body["Contact"].(map[string]any)
	return contact
}

func ccContactRows(t *testing.T, h *harness) int {
	t.Helper()
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_connect_contacts").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// ccEpoch is the rest-json wire value of a time: epoch seconds with milliseconds.
func ccEpoch(at time.Time) json.Number {
	return json.Number(fmt.Sprintf("%d.%03d", at.Unix(), at.Nanosecond()/1e6))
}

func TestConnectTaskContactRunsPublishedFlowThroughQueueAndStop(t *testing.T) {
	h := ccHarness(t)
	instance := ccInstance(t, h, "center")
	if got := h.cc("GET", "/instance/"+instance, nil).body["Instance"].(map[string]any); got["InstanceStatus"] != "ACTIVE" {
		t.Fatalf("instance %v", got)
	}
	queue := ccQueue(t, h, instance, "support", 1)
	created := ccFlow(t, h, instance, "routing", ccRouting(queue), map[string]any{"Description": "tasks"})
	expect(t, created, 200, "")
	flowID := str(created.body["ContactFlowId"])
	flowARN := "arn:aws:connect:us-east-1:000000000000:instance/" + instance + "/contact-flow/" + flowID
	content := ccJSON(t, ccRouting(queue))
	if created.body["ContactFlowArn"] != flowARN || created.body["FlowContentSha256"] != connectSHA256(content) || len(str(created.body["FlowContentSha256"])) != 64 {
		t.Fatalf("create flow %v", created.body)
	}
	described := h.cc("GET", "/contact-flows/"+instance+"/"+flowID, nil).body["ContactFlow"].(map[string]any)
	if described["Status"] != "PUBLISHED" || described["State"] != "ACTIVE" || described["Content"] != content || described["Id"] != flowID ||
		described["Arn"] != flowARN || described["Type"] != "CONTACT_FLOW" || described["Description"] != "tasks" || described["LastModifiedTime"] != ccEpoch(h.now) {
		t.Fatalf("describe flow %v", described)
	}

	gold := ccStart(h, instance, flowID, map[string]any{"Attributes": map[string]any{"tier": "gold"}, "Description": "first"})
	expect(t, gold, 200, "")
	goldID := str(gold.body["ContactId"])
	contact := ccContact(t, h, instance, goldID)
	queueInfo, _ := contact["QueueInfo"].(map[string]any)
	attributes, _ := contact["Attributes"].(map[string]any)
	if contact["Arn"] != "arn:aws:connect:us-east-1:000000000000:instance/"+instance+"/contact/"+goldID || contact["Channel"] != "TASK" ||
		contact["InitiationMethod"] != "API" || contact["InitialContactId"] != goldID || contact["Description"] != "first" ||
		contact["InitiationTimestamp"] != ccEpoch(h.now) || contact["DisconnectTimestamp"] != nil || contact["DisconnectReason"] != nil ||
		queueInfo["Id"] != queue || queueInfo["EnqueueTimestamp"] != ccEpoch(h.now) || attributes["routed"] != "yes" || attributes["tier"] != "gold" || attributes["path"] != nil {
		t.Fatalf("queued contact %v", contact)
	}

	// The queue holds MaxContacts=1 task, so the second gold task takes the
	// QueueAtCapacity branch and the flow disconnects it.
	h.now = h.now.Add(1500 * time.Millisecond)
	full := ccStart(h, instance, flowID, map[string]any{"Attributes": map[string]any{"tier": "gold"}})
	expect(t, full, 200, "")
	contact = ccContact(t, h, instance, str(full.body["ContactId"]))
	attributes, _ = contact["Attributes"].(map[string]any)
	if contact["QueueInfo"] != nil || contact["DisconnectReason"] != "CONTACT_FLOW_DISCONNECT" || contact["DisconnectTimestamp"] != ccEpoch(h.now) || attributes["overflow"] != "yes" {
		t.Fatalf("overflow contact %v", contact)
	}
	// A task without the gold tier takes the NoMatchingCondition branch.
	basic := ccStart(h, instance, flowID, nil)
	contact = ccContact(t, h, instance, str(basic.body["ContactId"]))
	attributes, _ = contact["Attributes"].(map[string]any)
	if contact["DisconnectReason"] != "CONTACT_FLOW_DISCONNECT" || attributes["path"] != "basic" || attributes["routed"] != "yes" {
		t.Fatalf("basic contact %v", contact)
	}
	expect(t, h.cc("POST", "/contact/stop", map[string]any{"InstanceId": instance, "ContactId": str(basic.body["ContactId"])}), 410, "ContactNotFoundException")

	h.now = h.now.Add(time.Second)
	expect(t, h.cc("POST", "/contact/stop", map[string]any{"InstanceId": instance, "ContactId": goldID}), 200, "")
	contact = ccContact(t, h, instance, goldID)
	if contact["DisconnectReason"] != "API" || contact["DisconnectTimestamp"] != ccEpoch(h.now) || contact["LastUpdateTimestamp"] != ccEpoch(h.now) {
		t.Fatalf("stopped contact %v", contact)
	}
	expect(t, h.cc("POST", "/contact/stop", map[string]any{"InstanceId": instance, "ContactId": goldID}), 410, "ContactNotFoundException")
	// The queue has room again after the stop.
	again := ccStart(h, instance, flowID, map[string]any{"Attributes": map[string]any{"tier": "gold"}})
	if contact = ccContact(t, h, instance, str(again.body["ContactId"])); contact["QueueInfo"] == nil {
		t.Fatalf("requeued contact %v", contact)
	}

	// Attributes of ongoing and completed contacts can be read and updated.
	got := h.cc("GET", "/contact/attributes/"+instance+"/"+goldID, nil)
	if attributes, _ = got.body["Attributes"].(map[string]any); attributes["tier"] != "gold" {
		t.Fatalf("attributes %v", got.body)
	}
	expect(t, h.cc("POST", "/contact/attributes", map[string]any{"InstanceId": instance, "InitialContactId": goldID, "Attributes": map[string]any{"note": "done", "tier": ""}}), 200, "")
	if attributes = ccContact(t, h, instance, goldID)["Attributes"].(map[string]any); attributes["note"] != "done" || attributes["tier"] != "" || attributes["routed"] != "yes" {
		t.Fatalf("updated attributes %v", attributes)
	}
	expect(t, h.cc("POST", "/contact/attributes", map[string]any{"InstanceId": instance, "InitialContactId": goldID, "Attributes": map[string]any{"bad key": "x"}}), 400, "InvalidParameterException")
	expect(t, h.cc("POST", "/contact/attributes", map[string]any{"InstanceId": instance, "InitialContactId": goldID, "Attributes": map[string]any{"big": strings.Repeat("x", 32760)}}), 400, "InvalidParameterException")
	if attributes = ccContact(t, h, instance, goldID)["Attributes"].(map[string]any); attributes["big"] != nil {
		t.Fatalf("refused update stored %v", attributes)
	}
	expect(t, h.cc("GET", "/contact/attributes/"+instance+"/00000000-0000-4000-8000-000000000000", nil), 404, "ResourceNotFoundException")
}

func TestConnectFlowValidationReportsProblemsAndChangesNothing(t *testing.T) {
	h := ccHarness(t)
	instance := ccInstance(t, h, "center")
	base := func() map[string]any { return ccRouting("q") }
	mutate := map[string]func(map[string]any){
		"version":      func(f map[string]any) { f["Version"] = "2020-01-01" },
		"start":        func(f map[string]any) { f["StartAction"] = "nowhere" },
		"top member":   func(f map[string]any) { f["Settings"] = map[string]any{} },
		"metadata":     func(f map[string]any) { f["Metadata"] = "text" },
		"no actions":   func(f map[string]any) { f["Actions"] = []any{} },
		"unknown type": func(f map[string]any) { f["Actions"].([]any)[2].(map[string]any)["Type"] = "MessageParticipant" },
		"dangling": func(f map[string]any) {
			f["Actions"].([]any)[2].(map[string]any)["Transitions"] = map[string]any{"NextAction": "gone"}
		},
		"cycle": func(f map[string]any) {
			f["Actions"].([]any)[2].(map[string]any)["Transitions"] = map[string]any{"NextAction": "set"}
		},
		"identifier":  func(f map[string]any) { f["Actions"].([]any)[6].(map[string]any)["Identifier"] = "b$ye" },
		"reserved id": func(f map[string]any) { f["Actions"].([]any)[6].(map[string]any)["Identifier"] = "constructor" },
		"long id": func(f map[string]any) {
			f["Actions"].([]any)[6].(map[string]any)["Identifier"] = strings.Repeat("a", 51)
		},
		"duplicate id": func(f map[string]any) { f["Actions"].([]any)[5].(map[string]any)["Identifier"] = "bye" },
		"dynamic value": func(f map[string]any) {
			f["Actions"].([]any)[0].(map[string]any)["Parameters"].(map[string]any)["Attributes"] = map[string]any{"a": "$.Name"}
		},
		"attribute key": func(f map[string]any) {
			f["Actions"].([]any)[0].(map[string]any)["Parameters"].(map[string]any)["Attributes"] = map[string]any{"a.b": "x"}
		},
		"related target": func(f map[string]any) {
			f["Actions"].([]any)[0].(map[string]any)["Parameters"].(map[string]any)["TargetContact"] = "Related"
		},
		"compare path": func(f map[string]any) {
			f["Actions"].([]any)[1].(map[string]any)["Parameters"] = map[string]any{"ComparisonValue": "$.Name"}
		},
		"operator": func(f map[string]any) {
			f["Actions"].([]any)[1].(map[string]any)["Transitions"].(map[string]any)["Conditions"] = []any{map[string]any{"NextAction": "queue", "Condition": map[string]any{"Operator": "Matches", "Operands": []any{"x"}}}}
		},
		"two operands": func(f map[string]any) {
			f["Actions"].([]any)[1].(map[string]any)["Transitions"].(map[string]any)["Conditions"] = []any{map[string]any{"NextAction": "queue", "Condition": map[string]any{"Operator": "Equals", "Operands": []any{"x", "y"}}}}
		},
		"error type": func(f map[string]any) {
			f["Actions"].([]any)[0].(map[string]any)["Transitions"].(map[string]any)["Errors"] = []any{map[string]any{"NextAction": "bye", "ErrorType": "QueueAtCapacity"}}
		},
		"conditions": func(f map[string]any) {
			f["Actions"].([]any)[2].(map[string]any)["Transitions"] = map[string]any{"Conditions": []any{map[string]any{}}}
		},
		"transfer next": func(f map[string]any) {
			f["Actions"].([]any)[4].(map[string]any)["Transitions"] = map[string]any{"NextAction": "bye"}
		},
		"disconnect next": func(f map[string]any) {
			f["Actions"].([]any)[6].(map[string]any)["Transitions"] = map[string]any{"NextAction": "set"}
		},
		"agent queue": func(f map[string]any) {
			f["Actions"].([]any)[3].(map[string]any)["Parameters"] = map[string]any{"AgentId": "a"}
		},
		"dynamic queue": func(f map[string]any) {
			f["Actions"].([]any)[3].(map[string]any)["Parameters"] = map[string]any{"QueueId": "$.Attributes.q"}
		},
		"extra member":    func(f map[string]any) { f["Actions"].([]any)[6].(map[string]any)["Comment"] = "x" },
		"no transitions":  func(f map[string]any) { delete(f["Actions"].([]any)[2].(map[string]any), "Transitions") },
		"parameters type": func(f map[string]any) { f["Actions"].([]any)[6].(map[string]any)["Parameters"] = "x" },
		"empty attributes": func(f map[string]any) {
			f["Actions"].([]any)[0].(map[string]any)["Parameters"].(map[string]any)["Attributes"] = map[string]any{}
		},
		"action not object": func(f map[string]any) { f["Actions"] = append(f["Actions"].([]any), "x") },
		"transitions type":  func(f map[string]any) { f["Actions"].([]any)[2].(map[string]any)["Transitions"] = []any{} },
		"transition member": func(f map[string]any) {
			f["Actions"].([]any)[2].(map[string]any)["Transitions"] = map[string]any{"NextAction": "bye", "Else": "bye"}
		},
		"empty next": func(f map[string]any) {
			f["Actions"].([]any)[2].(map[string]any)["Transitions"] = map[string]any{"NextAction": ""}
		},
		"errors type": func(f map[string]any) {
			f["Actions"].([]any)[2].(map[string]any)["Transitions"] = map[string]any{"Errors": "bye"}
		},
		"conditions type": func(f map[string]any) {
			f["Actions"].([]any)[1].(map[string]any)["Transitions"].(map[string]any)["Conditions"] = "x"
		},
		"error twice": func(f map[string]any) {
			f["Actions"].([]any)[0].(map[string]any)["Transitions"].(map[string]any)["Errors"] = []any{map[string]any{"NextAction": "bye", "ErrorType": "NoMatchingError"}, map[string]any{"NextAction": "basic", "ErrorType": "NoMatchingError"}}
		},
		"many conditions": func(f map[string]any) {
			conditions := []any{}
			for i := 0; i <= connectFlowMaxConditions; i++ {
				conditions = append(conditions, map[string]any{"NextAction": "queue", "Condition": map[string]any{"Operator": "Equals", "Operands": []any{fmt.Sprint(i)}}})
			}
			f["Actions"].([]any)[1].(map[string]any)["Transitions"].(map[string]any)["Conditions"] = conditions
		},
		"no conditions": func(f map[string]any) {
			delete(f["Actions"].([]any)[1].(map[string]any)["Transitions"].(map[string]any), "Conditions")
		},
		"attribute type": func(f map[string]any) {
			f["Actions"].([]any)[0].(map[string]any)["Parameters"].(map[string]any)["Attributes"] = map[string]any{"a": 1}
		},
		"attribute ctrl": func(f map[string]any) {
			f["Actions"].([]any)[0].(map[string]any)["Parameters"].(map[string]any)["Attributes"] = map[string]any{"a": "x\x00"}
		},
	}
	for name, change := range mutate {
		flow := base()
		change(flow)
		got := ccFlow(t, h, instance, "bad-"+strings.ReplaceAll(name, " ", "-"), flow, nil)
		expect(t, got, 400, "InvalidContactFlowException")
		problems, _ := got.body["problems"].([]any)
		if len(problems) == 0 || str(problems[0].(map[string]any)["message"]) == "" {
			t.Fatalf("%s: problems %s", name, got.raw)
		}
	}
	// At most ten problems are reported, each at most 256 characters.
	lots := base()
	for _, action := range lots["Actions"].([]any) {
		action.(map[string]any)["Type"] = "Wait"
	}
	got := ccFlow(t, h, instance, "lots", lots, nil)
	expect(t, got, 400, "InvalidContactFlowException")
	lots["Actions"] = append(lots["Actions"].([]any), lots["Actions"].([]any)...)
	for i, action := range lots["Actions"].([]any) {
		copied := map[string]any{}
		for key, value := range action.(map[string]any) {
			copied[key] = value
		}
		copied["Identifier"] = fmt.Sprint("w", i)
		lots["Actions"].([]any)[i] = copied
	}
	got = ccFlow(t, h, instance, "lots", lots, nil)
	if problems, _ := got.body["problems"].([]any); len(problems) != connectProblemsShown {
		t.Fatalf("problems %s", got.raw)
	}
	long := base()
	long["Actions"].([]any)[0].(map[string]any)["Parameters"].(map[string]any)["Attributes"] = map[string]any{strings.Repeat("k", 300) + ".": "x"}
	got = ccFlow(t, h, instance, "long", long, nil)
	if problems, _ := got.body["problems"].([]any); len(problems) != 1 || len([]rune(str(problems[0].(map[string]any)["message"]))) != connectProblemMax {
		t.Fatalf("long problem %s", got.raw)
	}
	expect(t, h.cc("PUT", "/contact-flows/"+instance, map[string]any{"Name": "empty", "Type": "CONTACT_FLOW", "Content": ""}), 400, "InvalidParameterException")
	expect(t, h.cc("PUT", "/contact-flows/"+instance, map[string]any{"Name": "tag", "Type": "CONTACT_FLOW", "Content": ccJSON(t, base()), "Tags": map[string]any{"k": "a\x00"}}), 400, "InvalidParameterException")
	many := base()
	actions := []any{}
	for i := 0; i < 251; i++ {
		actions = append(actions, map[string]any{"Identifier": fmt.Sprint("d", i), "Type": "DisconnectParticipant", "Transitions": map[string]any{}})
	}
	many["Actions"], many["StartAction"] = actions, "d0"
	expect(t, ccFlow(t, h, instance, "many", many, nil), 400, "InvalidContactFlowException")
	for name, content := range map[string]string{"trailing": `{"Version":"2019-10-30"}]`, "array": `[]`, "text": `flow`} {
		expect(t, h.cc("PUT", "/contact-flows/"+instance, map[string]any{"Name": name, "Type": "CONTACT_FLOW", "Content": content}), 400, "InvalidContactFlowException")
	}
	expect(t, h.cc("PUT", "/contact-flows/"+instance, map[string]any{"Name": "huge", "Type": "CONTACT_FLOW", "Content": strings.Repeat("x", connectContentMaxBytes+1)}), 400, "InvalidParameterException")
	expect(t, h.cc("PUT", "/contact-flows/"+instance, map[string]any{"Name": "nul\x00", "Type": "CONTACT_FLOW", "Content": ccJSON(t, base())}), 400, "InvalidParameterException")
	expect(t, h.cc("PUT", "/contact-flows/"+instance, map[string]any{"Name": "nul", "Type": "CONTACT_FLOW", "Status": "SAVED", "Content": "a\x00b"}), 400, "InvalidParameterException")
	if list := items(t, h.cc("GET", "/contact-flows-summary/"+instance, nil), "ContactFlowSummaryList"); len(list) != 0 {
		t.Fatalf("refused flows stored %v", list)
	}

	// A SAVED flow is stored without validation and cannot start a task;
	// UpdateContactFlowContent validates and publishes.
	saved := h.cc("PUT", "/contact-flows/"+instance, map[string]any{"Name": "draft", "Type": "CONTACT_FLOW", "Status": "SAVED", "Content": "work in progress"})
	expect(t, saved, 200, "")
	draft := str(saved.body["ContactFlowId"])
	expect(t, ccStart(h, instance, draft, nil), 400, "InvalidRequestException")
	expect(t, h.cc("POST", "/contact-flows/"+instance+"/"+draft+"/content", map[string]any{"Content": `{"Version":"2019-10-30"}`}), 400, "InvalidContactFlowException")
	if got := h.cc("GET", "/contact-flows/"+instance+"/"+draft, nil).body["ContactFlow"].(map[string]any); got["Status"] != "SAVED" || got["Content"] != "work in progress" {
		t.Fatalf("refused content update stored %v", got)
	}
	simple := map[string]any{"Version": "2019-10-30", "StartAction": "bye", "Actions": []any{map[string]any{"Identifier": "bye", "Type": "DisconnectParticipant", "Transitions": map[string]any{}}}}
	h.now = h.now.Add(time.Minute)
	expect(t, h.cc("POST", "/contact-flows/"+instance+"/"+draft+"/content", map[string]any{"Content": ccJSON(t, simple)}), 200, "")
	published := h.cc("GET", "/contact-flows/"+instance+"/"+draft, nil).body["ContactFlow"].(map[string]any)
	if published["Status"] != "PUBLISHED" || published["FlowContentSha256"] != connectSHA256(ccJSON(t, simple)) || published["LastModifiedTime"] != ccEpoch(h.now) {
		t.Fatalf("published %v", published)
	}
	ended := ccStart(h, instance, draft, nil)
	expect(t, ended, 200, "")
	if contact := ccContact(t, h, instance, str(ended.body["ContactId"])); contact["DisconnectReason"] != "CONTACT_FLOW_DISCONNECT" {
		t.Fatalf("contact %v", contact)
	}
	// Other flow types store but cannot start a task.
	whisper := ccFlow(t, h, instance, "whisper", simple, map[string]any{"Type": "AGENT_WHISPER"})
	expect(t, whisper, 200, "")
	expect(t, ccStart(h, instance, str(whisper.body["ContactFlowId"]), nil), 400, "InvalidRequestException")
	// Aliases and versions are refused explicitly.
	expect(t, h.cc("GET", "/contact-flows/"+instance+"/"+draft+":$SAVED", nil), 400, "InvalidRequestException")
	expect(t, h.cc("POST", "/contact-flows/"+instance+"/"+draft+":1/content", map[string]any{"Content": ccJSON(t, simple)}), 400, "InvalidRequestException")
}

func TestConnectFlowNamesListsFiltersAndDeletion(t *testing.T) {
	h := ccHarness(t)
	instance := ccInstance(t, h, "center")
	simple := map[string]any{"Version": "2019-10-30", "StartAction": "bye", "Actions": []any{map[string]any{"Identifier": "bye", "Type": "DisconnectParticipant", "Transitions": map[string]any{}}}}
	ids := []string{}
	for i, kind := range []string{"CONTACT_FLOW", "AGENT_WHISPER", "CONTACT_FLOW"} {
		created := ccFlow(t, h, instance, fmt.Sprint("flow-", i), simple, map[string]any{"Type": kind})
		expect(t, created, 200, "")
		ids = append(ids, str(created.body["ContactFlowId"]))
	}
	expect(t, ccFlow(t, h, instance, "flow-0", simple, nil), 409, "DuplicateResourceException")
	expect(t, h.cc("POST", "/contact-flows/"+instance+"/"+ids[1]+"/name", map[string]any{"Name": "flow-0"}), 409, "DuplicateResourceException")
	expect(t, h.cc("POST", "/contact-flows/"+instance+"/"+ids[1]+"/name", map[string]any{"Name": "whisper", "Description": "agent side"}), 200, "")
	got := h.cc("GET", "/contact-flows/"+instance+"/"+ids[1], nil).body["ContactFlow"].(map[string]any)
	if got["Name"] != "whisper" || got["Description"] != "agent side" || got["Type"] != "AGENT_WHISPER" {
		t.Fatalf("renamed %v", got)
	}
	// A flow is looked up by ID or ARN, never by name.
	expect(t, h.cc("GET", "/contact-flows/"+instance+"/whisper", nil), 404, "ResourceNotFoundException")

	page := h.cc("GET", "/contact-flows-summary/"+instance+"?maxResults=1", nil)
	first := items(t, page, "ContactFlowSummaryList")
	if len(first) != 1 || first[0].(map[string]any)["Id"] != ids[0] || first[0].(map[string]any)["ContactFlowType"] != "CONTACT_FLOW" ||
		first[0].(map[string]any)["ContactFlowState"] != "ACTIVE" || first[0].(map[string]any)["ContactFlowStatus"] != "PUBLISHED" || first[0].(map[string]any)["Arn"] == nil {
		t.Fatalf("first page %s", page.raw)
	}
	second := h.cc("GET", "/contact-flows-summary/"+instance+"?maxResults=1&nextToken="+str(page.body["NextToken"]), nil)
	third := h.cc("GET", "/contact-flows-summary/"+instance+"?maxResults=1&nextToken="+str(second.body["NextToken"]), nil)
	if list := items(t, second, "ContactFlowSummaryList"); len(list) != 1 || list[0].(map[string]any)["Id"] != ids[1] {
		t.Fatalf("second page %s", second.raw)
	}
	if list := items(t, third, "ContactFlowSummaryList"); len(list) != 1 || list[0].(map[string]any)["Id"] != ids[2] || third.body["NextToken"] != nil {
		t.Fatalf("third page %s", third.raw)
	}
	typed := items(t, h.cc("GET", "/contact-flows-summary/"+instance+"?contactFlowTypes=AGENT_WHISPER", nil), "ContactFlowSummaryList")
	if len(typed) != 1 || typed[0].(map[string]any)["Id"] != ids[1] {
		t.Fatalf("filtered %v", typed)
	}
	both := items(t, h.cc("GET", "/contact-flows-summary/"+instance+"?contactFlowTypes=AGENT_WHISPER&contactFlowTypes=CONTACT_FLOW", nil), "ContactFlowSummaryList")
	if len(both) != 3 {
		t.Fatalf("two types %v", both)
	}
	// A token is bound to its filter.
	expect(t, h.cc("GET", "/contact-flows-summary/"+instance+"?maxResults=1&contactFlowTypes=CONTACT_FLOW&nextToken="+str(page.body["NextToken"]), nil), 400, "")

	expect(t, h.cc("DELETE", "/contact-flows/"+instance+"/"+ids[2], nil), 200, "")
	expect(t, h.cc("GET", "/contact-flows/"+instance+"/"+ids[2], nil), 404, "ResourceNotFoundException")
	expect(t, ccStart(h, instance, ids[2], nil), 404, "ResourceNotFoundException")

	// A rename frees the old name and takes the new one.
	expect(t, ccFlow(t, h, instance, "flow-1", simple, nil), 200, "")
	expect(t, ccFlow(t, h, instance, "whisper", simple, nil), 409, "DuplicateResourceException")

	// Deleting the instance deletes its flows and contacts.
	started := ccStart(h, instance, ids[0], nil)
	expect(t, started, 200, "")
	if ccContactRows(t, h) != 1 {
		t.Fatal("contact not stored")
	}
	expect(t, h.cc("DELETE", "/instance/"+instance, nil), 200, "")
	if n := ccContactRows(t, h); n != 0 {
		t.Fatalf("contacts left after instance deletion: %d", n)
	}
	expect(t, h.cc("GET", "/contacts/"+instance+"/"+str(started.body["ContactId"]), nil), 404, "ResourceNotFoundException")
}

func TestConnectTaskExpiresAfterSevenDaysAndIsDeletedAfterTwentyFourMonths(t *testing.T) {
	h := ccHarness(t)
	instance := ccInstance(t, h, "center")
	queue := ccQueue(t, h, instance, "support", 1)
	flow := str(ccFlow(t, h, instance, "routing", ccRouting(queue), nil).body["ContactFlowId"])
	start := h.now
	queued := str(ccStart(h, instance, flow, map[string]any{"Attributes": map[string]any{"tier": "gold"}}).body["ContactId"])

	h.now = start.Add(connectTaskDuration - time.Millisecond)
	if contact := ccContact(t, h, instance, queued); contact["DisconnectTimestamp"] != nil {
		t.Fatalf("expired early %v", contact)
	}
	// The queue is still full one millisecond before expiry.
	second := ccStart(h, instance, flow, map[string]any{"Attributes": map[string]any{"tier": "gold"}})
	if contact := ccContact(t, h, instance, str(second.body["ContactId"])); contact["DisconnectReason"] != "CONTACT_FLOW_DISCONNECT" {
		t.Fatalf("queue not full %v", contact)
	}
	h.now = start.Add(connectTaskDuration)
	contact := ccContact(t, h, instance, queued)
	if contact["DisconnectReason"] != "EXPIRED" || contact["DisconnectTimestamp"] != ccEpoch(start.Add(connectTaskDuration)) || contact["LastUpdateTimestamp"] != ccEpoch(start.Add(connectTaskDuration)) {
		t.Fatalf("expired %v", contact)
	}
	expect(t, h.cc("POST", "/contact/stop", map[string]any{"InstanceId": instance, "ContactId": queued}), 410, "ContactNotFoundException")
	// The expired task frees its queue slot.
	third := str(ccStart(h, instance, flow, map[string]any{"Attributes": map[string]any{"tier": "gold"}}).body["ContactId"])
	if contact := ccContact(t, h, instance, third); contact["QueueInfo"] == nil {
		t.Fatalf("queue slot not freed %v", contact)
	}
	// Well past one period the third task expires too, at its own deadline.
	h.now = start.Add(3 * connectTaskDuration)
	if contact := ccContact(t, h, instance, third); contact["DisconnectTimestamp"] != ccEpoch(start.Add(2*connectTaskDuration)) {
		t.Fatalf("third %v", contact)
	}

	h.now = start.AddDate(0, connectContactMonths, 0).Add(-time.Millisecond)
	ccContact(t, h, instance, queued)
	h.now = start.AddDate(0, connectContactMonths, 0)
	expect(t, h.cc("GET", "/contacts/"+instance+"/"+queued, nil), 404, "ResourceNotFoundException")
	expect(t, h.cc("GET", "/contact/attributes/"+instance+"/"+queued, nil), 404, "ResourceNotFoundException")
	expect(t, h.cc("POST", "/contact/attributes", map[string]any{"InstanceId": instance, "InitialContactId": queued, "Attributes": map[string]any{"a": "b"}}), 404, "ResourceNotFoundException")
	before := ccContactRows(t, h)
	ccStart(h, instance, flow, nil)
	// The next start deletes the first contact, whose retention ended, and
	// adds one; the others were initiated later and are kept.
	var kept int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_connect_contacts WHERE id=?", queued).Scan(&kept); err != nil || kept != 0 {
		t.Fatalf("expired contact kept %d %v", kept, err)
	}
	if after := ccContactRows(t, h); after != before {
		t.Fatalf("rows %d -> %d", before, after)
	}
}

func TestConnectTaskContactAuthorizationPrecedesDisclosureAndWrites(t *testing.T) {
	h := ccHarness(t)
	instance := ccInstance(t, h, "center")
	simple := map[string]any{"Version": "2019-10-30", "StartAction": "bye", "Actions": []any{map[string]any{"Identifier": "bye", "Type": "DisconnectParticipant", "Transitions": map[string]any{}}}}
	flow := str(ccFlow(t, h, instance, "simple", simple, nil).body["ContactFlowId"])
	base := "arn:aws:connect:us-east-1:000000000000:instance/" + instance

	h.policy.deny["connect:StartTaskContact "+base+"/contact-flow/"+flow] = true
	expect(t, ccStart(h, instance, flow, nil), 403, "AccessDeniedException")
	// A denied caller learns nothing about a missing flow or instance.
	expect(t, ccStart(h, instance, "missing", map[string]any{}), 404, "ResourceNotFoundException")
	h.policy.deny["connect:StartTaskContact"] = true
	expect(t, ccStart(h, "00000000-0000-4000-8000-000000000000", "missing", nil), 403, "AccessDeniedException")
	if ccContactRows(t, h) != 0 {
		t.Fatal("denied start stored a contact")
	}
	delete(h.policy.deny, "connect:StartTaskContact")
	delete(h.policy.deny, "connect:StartTaskContact "+base+"/contact-flow/"+flow)

	// The new contact ARN is authorized too.
	h.policy.calls = nil
	started := ccStart(h, instance, flow, nil)
	expect(t, started, 200, "")
	contact := str(started.body["ContactId"])
	want := []string{"simulator-admin connect:StartTaskContact " + base + "/contact-flow/" + flow, "simulator-admin connect:StartTaskContact " + base + "/contact/" + contact}
	if fmt.Sprint(h.policy.calls) != fmt.Sprint(want) {
		t.Fatalf("calls %v", h.policy.calls)
	}

	for _, op := range []struct{ action, method, path string }{
		{"DescribeContact", "GET", "/contacts/" + instance + "/" + contact},
		{"GetContactAttributes", "GET", "/contact/attributes/" + instance + "/" + contact},
		{"DescribeContact", "GET", "/contacts/" + instance + "/00000000-0000-4000-8000-000000000000"},
	} {
		h.policy.deny["connect:"+op.action] = true
		expect(t, h.cc(op.method, op.path, nil), 403, "AccessDeniedException")
		delete(h.policy.deny, "connect:"+op.action)
	}
	h.policy.deny["connect:UpdateContactAttributes"] = true
	expect(t, h.cc("POST", "/contact/attributes", map[string]any{"InstanceId": instance, "InitialContactId": contact, "Attributes": map[string]any{"x": "y"}}), 403, "AccessDeniedException")
	delete(h.policy.deny, "connect:UpdateContactAttributes")
	if attrs := ccContact(t, h, instance, contact)["Attributes"].(map[string]any); len(attrs) != 0 {
		t.Fatalf("denied update stored %v", attrs)
	}

	// Implicit deny (no allow) refuses as well.
	queue := ccQueue(t, h, instance, "q", 0)
	routed := str(ccFlow(t, h, instance, "routing", ccRouting(queue), nil).body["ContactFlowId"])
	active := str(ccStart(h, instance, routed, map[string]any{"Attributes": map[string]any{"tier": "gold"}}).body["ContactId"])
	authorize := h.engine.cfg.Authorize
	h.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
		if action == "connect:StopContact" {
			return "implicitDeny", nil
		}
		return authorize(ctx, principal, action, resource)
	}
	expect(t, h.cc("POST", "/contact/stop", map[string]any{"InstanceId": instance, "ContactId": active}), 403, "AccessDeniedException")
	h.engine.cfg.Authorize = authorize
	if ccContact(t, h, instance, active)["DisconnectTimestamp"] != nil {
		t.Fatal("denied stop ended the contact")
	}
	h.policy.deny["connect:StopContact "+base+"/contact/"+active] = true
	expect(t, h.cc("POST", "/contact/stop", map[string]any{"InstanceId": instance, "ContactId": active}), 403, "AccessDeniedException")
	delete(h.policy.deny, "connect:StopContact "+base+"/contact/"+active)
	expect(t, h.cc("POST", "/contact/stop", map[string]any{"InstanceId": instance, "ContactId": active}), 200, "")

	// Tags on CreateContactFlow also need connect:TagResource on the new flow.
	h.policy.deny["connect:TagResource"] = true
	expect(t, ccFlow(t, h, instance, "tagged", simple, map[string]any{"Tags": map[string]any{"team": "a"}}), 403, "AccessDeniedException")
	expect(t, ccFlow(t, h, instance, "untagged", simple, nil), 200, "")
	expect(t, h.cc("PUT", "/queues/"+instance, map[string]any{"Name": "tagged-queue", "HoursOfOperationId": "h", "Tags": map[string]any{"team": "a"}}), 403, "AccessDeniedException")
	expect(t, h.cc("PUT", "/instance", map[string]any{"IdentityManagementType": "CONNECT_MANAGED", "InstanceAlias": "tagged", "InboundCallsEnabled": true, "OutboundCallsEnabled": false, "Tags": map[string]any{"team": "a"}}), 403, "AccessDeniedException")
	if list := items(t, h.cc("GET", "/queues-summary/"+instance, nil), "QueueSummaryList"); len(list) != 1 {
		t.Fatalf("denied queue stored %v", list)
	}
	delete(h.policy.deny, "connect:TagResource")
	tagged := ccFlow(t, h, instance, "tagged", simple, map[string]any{"Tags": map[string]any{"team": "a"}})
	expect(t, tagged, 200, "")
	h.policy.deny["connect:CreateContactFlow"] = true
	expect(t, ccFlow(t, h, instance, "denied", simple, nil), 403, "AccessDeniedException")
	delete(h.policy.deny, "connect:CreateContactFlow")
	for _, name := range []string{"denied"} {
		if list := items(t, h.cc("GET", "/contact-flows-summary/"+instance, nil), "ContactFlowSummaryList"); strings.Contains(ccJSON(t, list), name) {
			t.Fatalf("denied flow %s stored", name)
		}
	}
	tags := h.cc("GET", "/tags/"+url.PathEscape(str(tagged.body["ContactFlowArn"])), nil)
	if tagMap, _ := tags.body["tags"].(map[string]any); tagMap["team"] != "a" {
		t.Fatalf("tags %s", tags.raw)
	}
}

func TestConnectTaskContactRefusesUnsupportedInputWithoutWriting(t *testing.T) {
	h := ccHarness(t)
	instance := ccInstance(t, h, "center")
	simple := map[string]any{"Version": "2019-10-30", "StartAction": "bye", "Actions": []any{map[string]any{"Identifier": "bye", "Type": "DisconnectParticipant", "Transitions": map[string]any{}}}}
	flow := str(ccFlow(t, h, instance, "simple", simple, nil).body["ContactFlowId"])
	for member, value := range map[string]any{
		"PreviousContactId": "c", "RelatedContactId": "c", "References": map[string]any{"r": map[string]any{"Value": "v", "Type": "URL"}},
		"ScheduledTime": 1800000000, "TaskTemplateId": "t", "QuickConnectId": "q", "SegmentAttributes": map[string]any{"connect:x": map[string]any{"ValueString": "v"}},
	} {
		expect(t, ccStart(h, instance, flow, map[string]any{member: value}), 400, "InvalidRequestException")
	}
	expect(t, h.cc("PUT", "/contact/task", map[string]any{"InstanceId": instance, "Name": "task"}), 400, "InvalidRequestException")
	expect(t, ccStart(h, instance, flow, map[string]any{"Name": "a\x00b"}), 400, "InvalidParameterException")
	expect(t, ccStart(h, instance, flow, map[string]any{"Description": "a\x01b"}), 400, "InvalidParameterException")
	expect(t, ccStart(h, instance, flow, map[string]any{"Attributes": map[string]any{"a b": "x"}}), 400, "InvalidParameterException")
	expect(t, ccStart(h, instance, flow, map[string]any{"Attributes": map[string]any{"a": strings.Repeat("x", 32768)}}), 400, "InvalidParameterException")
	expect(t, ccStart(h, instance, flow, map[string]any{"Attributes": map[string]any{"a": strings.Repeat("x", 32767)}}), 200, "")
	if ccContactRows(t, h) != 1 {
		t.Fatal("refused starts stored contacts")
	}
	started := str(ccStart(h, instance, flow, nil).body["ContactId"])
	expect(t, h.cc("POST", "/contact/stop", map[string]any{"InstanceId": instance, "ContactId": started, "DisconnectReason": map[string]any{"Code": "x"}}), 400, "InvalidParameterException")
	// Operations outside the bounded scope answer 501.
	for _, path := range []string{"/contact/chat", "/contact/outbound-voice"} {
		expect(t, h.cc("PUT", path, map[string]any{"InstanceId": instance, "ContactFlowId": flow, "ParticipantDetails": map[string]any{"DisplayName": "x"}, "DestinationPhoneNumber": "+15555550100"}), 501, "UnknownOperationException")
	}
	expect(t, h.cc("POST", "/contact-flows/"+instance+"/"+flow+"/metadata", map[string]any{"ContactFlowState": "ARCHIVED"}), 501, "UnknownOperationException")
	// Tag keys follow the model pattern, including what RE2 cannot compile.
	arn := "arn:aws:connect:us-east-1:000000000000:instance/" + instance + "/contact-flow/" + flow
	for _, key := range []string{"aws:x", "k#x", "", strings.Repeat("k", 129)} {
		expect(t, h.cc("POST", "/tags/"+url.PathEscape(arn), map[string]any{"tags": map[string]any{key: "v"}}), 400, "")
	}
	expect(t, h.cc("POST", "/tags/"+url.PathEscape(arn), map[string]any{"tags": map[string]any{"has space@x:/=+-_.": "v"}}), 200, "")
	expect(t, ccFlow(t, h, instance, "tagged", simple, map[string]any{"Tags": map[string]any{"k#x": "v"}}), 400, "InvalidParameterException")
	expect(t, h.cc("PUT", "/queues/"+instance, map[string]any{"Name": "q", "HoursOfOperationId": "h", "Tags": map[string]any{"aws:x": "v"}}), 400, "")
}

func TestConnectTaskClientTokenReplaysOneContact(t *testing.T) {
	h := ccHarness(t)
	instance := ccInstance(t, h, "center")
	simple := map[string]any{"Version": "2019-10-30", "StartAction": "set", "Actions": []any{
		map[string]any{"Identifier": "set", "Type": "UpdateContactAttributes", "Parameters": map[string]any{"Attributes": map[string]any{"a": "1"}, "TargetContact": "Current"}, "Transitions": map[string]any{"NextAction": "bye"}},
		map[string]any{"Identifier": "bye", "Type": "DisconnectParticipant", "Transitions": map[string]any{}}}}
	flow := str(ccFlow(t, h, instance, "simple", simple, nil).body["ContactFlowId"])
	first := ccStart(h, instance, flow, map[string]any{"ClientToken": "token-1"})
	replay := ccStart(h, instance, flow, map[string]any{"ClientToken": "token-1"})
	if first.body["ContactId"] == nil || replay.body["ContactId"] != first.body["ContactId"] || ccContactRows(t, h) != 1 {
		t.Fatalf("replay %v %v", first.body, replay.body)
	}
	expect(t, ccStart(h, instance, flow, map[string]any{"ClientToken": "token-1", "Name": "other"}), 400, "InvalidRequestException")
	other := ccStart(h, instance, flow, map[string]any{"ClientToken": "token-2"})
	if other.body["ContactId"] == first.body["ContactId"] || ccContactRows(t, h) != 2 {
		t.Fatal("second token reused a contact")
	}
	// After the retention ends the token starts a new contact.
	h.now = h.now.AddDate(0, connectContactMonths, 0)
	again := ccStart(h, instance, flow, map[string]any{"ClientToken": "token-1"})
	expect(t, again, 200, "")
	if again.body["ContactId"] == first.body["ContactId"] {
		t.Fatal("token outlived its contact")
	}
}

func TestConnectTaskContactsAreRegionalAndSurviveRestart(t *testing.T) {
	h := ccHarness(t)
	instance := ccInstance(t, h, "center")
	simple := map[string]any{"Version": "2019-10-30", "StartAction": "bye", "Actions": []any{map[string]any{"Identifier": "bye", "Type": "DisconnectParticipant", "Transitions": map[string]any{}}}}
	flow := str(ccFlow(t, h, instance, "simple", simple, nil).body["ContactFlowId"])
	contact := str(ccStart(h, instance, flow, map[string]any{"Attributes": map[string]any{"k": "v"}}).body["ContactId"])
	expect(t, h.ccIn("ap-northeast-1", "GET", "/contacts/"+instance+"/"+contact, nil), 404, "ResourceNotFoundException")
	expect(t, h.ccIn("ap-northeast-1", "GET", "/contact-flows/"+instance+"/"+flow, nil), 404, "ResourceNotFoundException")
	expect(t, h.ccIn("ap-northeast-1", "PUT", "/contact/task", map[string]any{"InstanceId": instance, "ContactFlowId": flow, "Name": "x"}), 404, "ResourceNotFoundException")
	expect(t, h.ccIn("ap-northeast-1", "POST", "/contact/stop", map[string]any{"InstanceId": instance, "ContactId": contact}), 404, "ResourceNotFoundException")
	// An instance ARN of another Region names nothing here.
	other := "arn:aws:connect:ap-northeast-1:000000000000:instance/" + instance
	expect(t, h.cc("GET", "/contacts/"+strings.ReplaceAll(other, "/", "%2F")+"/"+contact, nil), 404, "ResourceNotFoundException")
	expect(t, h.cc("PUT", "/contact/task", map[string]any{"InstanceId": other, "ContactFlowId": flow, "Name": "x"}), 404, "ResourceNotFoundException")
	// The own instance ARN is accepted.
	own := "arn:aws:connect:us-east-1:000000000000:instance/" + instance
	expect(t, h.cc("PUT", "/contact/task", map[string]any{"InstanceId": own, "ContactFlowId": flow, "Name": "x"}), 200, "")

	restarted, err := New(h.db, h.engine.cfg, []*Service{connect})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = restarted
	got := ccContact(t, h, instance, contact)
	if got["DisconnectReason"] != "CONTACT_FLOW_DISCONNECT" || got["Attributes"].(map[string]any)["k"] != "v" {
		t.Fatalf("after restart %v", got)
	}
	if list := items(t, h.cc("GET", "/contact-flows-summary/"+instance, nil), "ContactFlowSummaryList"); len(list) != 1 {
		t.Fatalf("flows after restart %v", list)
	}
}

func TestConnectInstanceStoredByPreviousVersionStaysAsStored(t *testing.T) {
	h := ccHarness(t)
	// The previous release stored new instances as CREATION_IN_PROGRESS.
	id := "11111111-1111-4111-8111-111111111111"
	arn := "arn:aws:connect:us-east-1:000000000000:instance/" + id
	document := `{"Arn":"` + arn + `","Id":"` + id + `","CreatedTime":"2026-11-01T00:00:00Z","IdentityManagementType":"CONNECT_MANAGED","InboundCallsEnabled":true,"InstanceAlias":"legacy","InstanceStatus":"CREATION_IN_PROGRESS","OutboundCallsEnabled":true}`
	inject(t, h.db, `INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('connect','us-east-1','instance','','`+id+`','legacy','`+arn+`','`+document+`','{}',90,1)`)
	restarted, err := New(h.db, h.engine.cfg, []*Service{connect})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = restarted
	if got := h.cc("GET", "/instance/"+id, nil).body["Instance"].(map[string]any); got["InstanceStatus"] != "CREATION_IN_PROGRESS" || got["InstanceAlias"] != "legacy" {
		t.Fatalf("legacy instance %v", got)
	}
	simple := map[string]any{"Version": "2019-10-30", "StartAction": "bye", "Actions": []any{map[string]any{"Identifier": "bye", "Type": "DisconnectParticipant", "Transitions": map[string]any{}}}}
	flow := ccFlow(t, h, id, "simple", simple, nil)
	expect(t, flow, 200, "")
	expect(t, ccStart(h, id, str(flow.body["ContactFlowId"]), nil), 400, "InvalidRequestException")
	if ccContactRows(t, h) != 0 {
		t.Fatal("refused start stored a contact")
	}
}

func TestConnectTaskQuotasCountActiveContacts(t *testing.T) {
	h := ccHarness(t)
	instance := ccInstance(t, h, "center")
	queue := ccQueue(t, h, instance, "unbounded", 0)
	flow := str(ccFlow(t, h, instance, "routing", ccRouting(queue), nil).body["ContactFlowId"])
	arn := "arn:aws:connect:us-east-1:000000000000:instance/" + instance
	insert := func(n int, active bool, offset int) {
		tx, err := h.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < n; i++ {
			var disconnected any
			if !active {
				disconnected = h.now.UnixMilli()
			}
			id := fmt.Sprintf("seed-%d", offset+i)
			if _, err := tx.Exec(`INSERT INTO aws_connect_contacts(arn,instance_arn,id,name,flow_id,attributes,initiated_ms,updated_ms,disconnected_ms,fingerprint) VALUES(?,?,?,?,?,?,?,?,?,?)`,
				arn+"/contact/"+id, arn, id, "seed", flow, "{}", h.now.UnixMilli(), h.now.UnixMilli(), disconnected, "x"); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	insert(connectActiveTasks-1, true, 0)
	expect(t, ccStart(h, instance, flow, map[string]any{"Attributes": map[string]any{"tier": "gold"}}), 200, "")
	expect(t, ccStart(h, instance, flow, nil), 402, "ServiceQuotaExceededException")
	// Ended contacts do not count toward the active quota.
	inject(t, h.db, "UPDATE aws_connect_contacts SET disconnected_ms=initiated_ms WHERE id LIKE 'seed-%'")
	insert(connectStoredContacts-connectActiveTasks, false, connectActiveTasks)
	expect(t, ccStart(h, instance, flow, nil), 402, "ServiceQuotaExceededException")
	inject(t, h.db, "DELETE FROM aws_connect_contacts WHERE id='seed-0'")
	expect(t, ccStart(h, instance, flow, nil), 200, "")
}

func TestConnectConcurrentTaskStartsRespectQueueCapacity(t *testing.T) {
	h := ccHarness(t)
	instance := ccInstance(t, h, "center")
	queue := ccQueue(t, h, instance, "support", 3)
	flow := str(ccFlow(t, h, instance, "routing", ccRouting(queue), nil).body["ContactFlowId"])
	var wg sync.WaitGroup
	results := make(chan reply, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- ccStart(h, instance, flow, map[string]any{"Attributes": map[string]any{"tier": "gold"}})
		}()
	}
	wg.Wait()
	close(results)
	ids := []string{}
	for r := range results {
		if r.status != 200 {
			t.Fatalf("concurrent start %d %s", r.status, r.raw)
		}
		ids = append(ids, str(r.body["ContactId"]))
	}
	var queued int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_connect_contacts WHERE queue_id IS NOT NULL").Scan(&queued); err != nil || queued != 3 {
		t.Fatalf("queued %d %v", queued, err)
	}
	stops := make(chan reply, len(ids)*2)
	for _, id := range ids {
		for j := 0; j < 2; j++ {
			wg.Add(1)
			go func(id string) {
				defer wg.Done()
				stops <- h.cc("POST", "/contact/stop", map[string]any{"InstanceId": instance, "ContactId": id})
			}(id)
		}
	}
	wg.Wait()
	close(stops)
	ok := 0
	for r := range stops {
		switch r.status {
		case 200:
			ok++
		case 410:
		default:
			t.Fatalf("concurrent stop %d %s", r.status, r.raw)
		}
	}
	if ok != 3 {
		t.Fatalf("stops %d", ok)
	}
}

func TestConnectCompareOperatorsFollowTheFlowLanguageTable(t *testing.T) {
	cases := []struct {
		operator, operand, value string
		want                     bool
	}{
		{"Equals", "gold", "gold", true}, {"Equals", "gold", "Gold", false},
		{"TextStartsWith", "go", "gold", true}, {"TextStartsWith", "ld", "gold", false},
		{"TextEndsWith", "ld", "gold", true}, {"TextEndsWith", "go", "gold", false},
		{"TextContains", "ol", "gold", true}, {"TextContains", "x", "gold", false},
		{"NumberGreaterThan", "2", "10", true}, {"NumberGreaterThan", "10", "10", false},
		{"NumberGreaterOrEqualTo", "10", "10", true}, {"NumberGreaterOrEqualTo", "11", "10", false},
		{"NumberLessThan", "2", "1.5", true}, {"NumberLessThan", "1", "1.5", false},
		{"NumberLessOrEqualTo", "-1e1", "-10", true}, {"NumberLessOrEqualTo", "1", "2", false},
		{"NumberGreaterThan", "1", "abc", false}, {"NumberLessThan", "Inf", "1", false},
		{"NumberLessThan", "2", " 1", false}, {"NumberLessThan", "2", "0x1", false}, {"NumberGreaterThan", "1", "1e999", false},
	}
	for _, c := range cases {
		if got := connectCompare(c.operator, c.operand, c.value); got != c.want {
			t.Errorf("%s(%q, %q) = %v", c.operator, c.value, c.operand, got)
		}
	}
}

func TestConnectFlowAttributeOverflowTakesTheErrorBranch(t *testing.T) {
	h := ccHarness(t)
	instance := ccInstance(t, h, "center")
	flow := map[string]any{"Version": "2019-10-30", "StartAction": "big", "Actions": []any{
		map[string]any{"Identifier": "big", "Type": "UpdateContactAttributes", "Parameters": map[string]any{"Attributes": map[string]any{"b": strings.Repeat("y", 100)}, "TargetContact": "Current"},
			"Transitions": map[string]any{"NextAction": "bye", "Errors": []any{map[string]any{"NextAction": "mark", "ErrorType": "NoMatchingError"}}}},
		map[string]any{"Identifier": "mark", "Type": "UpdateContactAttributes", "Parameters": map[string]any{"Attributes": map[string]any{"e": "1"}, "TargetContact": "Current"}, "Transitions": map[string]any{}},
		map[string]any{"Identifier": "bye", "Type": "DisconnectParticipant", "Transitions": map[string]any{}}}}
	id := str(ccFlow(t, h, instance, "big", flow, nil).body["ContactFlowId"])
	// 32,700 bytes start the task; 100 more would exceed 32,768.
	started := ccStart(h, instance, id, map[string]any{"Attributes": map[string]any{"a": strings.Repeat("x", 32699)}})
	expect(t, started, 200, "")
	contact := ccContact(t, h, instance, str(started.body["ContactId"]))
	attributes := contact["Attributes"].(map[string]any)
	if attributes["b"] != nil || attributes["e"] != "1" || contact["DisconnectReason"] != "CONTACT_FLOW_DISCONNECT" {
		t.Fatalf("overflow %v", contact)
	}
	small := ccStart(h, instance, id, nil)
	if attributes := ccContact(t, h, instance, str(small.body["ContactId"]))["Attributes"].(map[string]any); attributes["b"] == nil || attributes["e"] != nil {
		t.Fatalf("no overflow %v", attributes)
	}
}

func TestConnectFlowRuntimeErrorsFollowDocumentedBranches(t *testing.T) {
	h := ccHarness(t)
	instance := ccInstance(t, h, "center")
	queue := ccQueue(t, h, instance, "support", 1)
	mark := func(id, key string) map[string]any {
		return map[string]any{"Identifier": id, "Type": "UpdateContactAttributes", "Parameters": map[string]any{"Attributes": map[string]any{key: "1"}, "TargetContact": "Current"}, "Transitions": map[string]any{}}
	}
	run := func(name string, actions ...any) map[string]any {
		t.Helper()
		created := ccFlow(t, h, instance, name, map[string]any{"Version": "2019-10-30", "StartAction": actions[0].(map[string]any)["Identifier"], "Actions": actions}, nil)
		expect(t, created, 200, "")
		started := ccStart(h, instance, str(created.body["ContactFlowId"]), nil)
		expect(t, started, 200, "")
		return ccContact(t, h, instance, str(started.body["ContactId"]))
	}
	// A queue that does not exist takes NoMatchingError.
	contact := run("missing-queue",
		map[string]any{"Identifier": "q", "Type": "UpdateContactTargetQueue", "Parameters": map[string]any{"QueueId": "00000000-0000-4000-8000-000000000000"},
			"Transitions": map[string]any{"NextAction": "t", "Errors": []any{map[string]any{"NextAction": "err", "ErrorType": "NoMatchingError"}}}},
		map[string]any{"Identifier": "t", "Type": "TransferContactToQueue", "Transitions": map[string]any{}},
		mark("err", "missing"))
	if contact["Attributes"].(map[string]any)["missing"] != "1" || contact["DisconnectReason"] != "CONTACT_FLOW_DISCONNECT" || contact["QueueInfo"] != nil {
		t.Fatalf("missing queue %v", contact)
	}
	// A transfer without a target queue takes NoMatchingError.
	contact = run("no-target",
		map[string]any{"Identifier": "t", "Type": "TransferContactToQueue", "Transitions": map[string]any{"Errors": []any{map[string]any{"NextAction": "err", "ErrorType": "NoMatchingError"}}}},
		mark("err", "untargeted"))
	if contact["Attributes"].(map[string]any)["untargeted"] != "1" {
		t.Fatalf("no target %v", contact)
	}
	// The queue is named by its ARN; at capacity without a QueueAtCapacity
	// branch the NoMatchingError branch is taken.
	queueARN := "arn:aws:connect:us-east-1:000000000000:instance/" + instance + "/queue/" + queue
	target := func(next map[string]any) []any {
		return []any{map[string]any{"Identifier": "q", "Type": "UpdateContactTargetQueue", "Parameters": map[string]any{"QueueId": queueARN}, "Transitions": map[string]any{"NextAction": "t"}},
			map[string]any{"Identifier": "t", "Type": "TransferContactToQueue", "Transitions": next}}
	}
	contact = run("fill", target(map[string]any{})...)
	if info, _ := contact["QueueInfo"].(map[string]any); info["Id"] != queue {
		t.Fatalf("queued by ARN %v", contact)
	}
	contact = run("fallback", append(target(map[string]any{"Errors": []any{map[string]any{"NextAction": "err", "ErrorType": "NoMatchingError"}}}), mark("err", "fallback"))...)
	if contact["Attributes"].(map[string]any)["fallback"] != "1" || contact["QueueInfo"] != nil {
		t.Fatalf("fallback %v", contact)
	}
	// Without any error branch the flow ends and so does the contact.
	contact = run("unhandled", target(map[string]any{})...)
	if contact["DisconnectReason"] != "CONTACT_FLOW_DISCONNECT" || contact["QueueInfo"] != nil {
		t.Fatalf("unhandled %v", contact)
	}
	// Request attributes are bounded in total, not only per value.
	expect(t, ccStart(h, instance, "x", map[string]any{"Attributes": map[string]any{"a": strings.Repeat("x", 20000), "b": strings.Repeat("y", 20000)}}), 400, "InvalidParameterException")
	expect(t, ccStart(h, instance, "x", map[string]any{"Attributes": map[string]any{"a": "\x00"}}), 400, "InvalidParameterException")
}

func TestConnectTaskContactDeniedOnTheNewContactStoresNothing(t *testing.T) {
	h := ccHarness(t)
	instance := ccInstance(t, h, "center")
	simple := map[string]any{"Version": "2019-10-30", "StartAction": "bye", "Actions": []any{map[string]any{"Identifier": "bye", "Type": "DisconnectParticipant", "Transitions": map[string]any{}}}}
	flow := str(ccFlow(t, h, instance, "simple", simple, nil).body["ContactFlowId"])
	authorize := h.engine.cfg.Authorize
	h.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
		if action == "connect:StartTaskContact" && strings.Contains(resource, "/contact/") {
			return "explicitDeny", nil
		}
		return authorize(ctx, principal, action, resource)
	}
	expect(t, ccStart(h, instance, flow, nil), 403, "AccessDeniedException")
	h.engine.cfg.Authorize = authorize
	if ccContactRows(t, h) != 0 {
		t.Fatal("denied start stored a contact")
	}
}

func TestConnectDamagedContactAndFlowRowsAnswerInternalErrorAndStayAsStored(t *testing.T) {
	h := ccHarness(t)
	instance := ccInstance(t, h, "center")
	simple := map[string]any{"Version": "2019-10-30", "StartAction": "bye", "Actions": []any{map[string]any{"Identifier": "bye", "Type": "DisconnectParticipant", "Transitions": map[string]any{}}}}
	flow := str(ccFlow(t, h, instance, "simple", simple, nil).body["ContactFlowId"])
	contact := str(ccStart(h, instance, flow, nil).body["ContactId"])
	inject(t, h.db, "UPDATE aws_connect_contacts SET attributes='[' WHERE id='"+contact+"'")
	expect(t, h.cc("GET", "/contacts/"+instance+"/"+contact, nil), 500, "")
	expect(t, h.cc("POST", "/contact/attributes", map[string]any{"InstanceId": instance, "InitialContactId": contact, "Attributes": map[string]any{"a": "b"}}), 500, "")
	var attributes string
	if err := h.db.QueryRow("SELECT attributes FROM aws_connect_contacts WHERE id=?", contact).Scan(&attributes); err != nil || attributes != "[" {
		t.Fatalf("damaged row changed %q %v", attributes, err)
	}
	// A published flow whose stored content no longer validates is not run.
	inject(t, h.db, `UPDATE aws_catalog_resources SET document=json_set(document,'$.Content','{}') WHERE kind='contactFlow'`)
	expect(t, ccStart(h, instance, flow, nil), 500, "")
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_connect_contacts").Scan(&n); err != nil || n != 1 {
		t.Fatalf("contacts %d %v", n, err)
	}
}

func TestConnectFlowIsNamedByIDOrItsOwnARNAndQualifiersAreRefused(t *testing.T) {
	h := ccHarness(t)
	instance := ccInstance(t, h, "center")
	other := ccInstance(t, h, "other")
	simple := map[string]any{"Version": "2019-10-30", "StartAction": "bye", "Actions": []any{map[string]any{"Identifier": "bye", "Type": "DisconnectParticipant", "Transitions": map[string]any{}}}}
	created := ccFlow(t, h, instance, "simple", simple, nil)
	flow, arn := str(created.body["ContactFlowId"]), str(created.body["ContactFlowArn"])
	path := func(instance, id string) string { return "/contact-flows/" + instance + "/" + url.PathEscape(id) }
	if got := h.cc("GET", path(instance, arn), nil); got.status != 200 || got.body["ContactFlow"].(map[string]any)["Id"] != flow {
		t.Fatalf("describe by ARN %d %s", got.status, got.raw)
	}
	expect(t, h.cc("POST", path(instance, arn)+"/name", map[string]any{"Name": "renamed"}), 200, "")
	started := ccStart(h, instance, arn, nil)
	expect(t, started, 200, "")
	// The ARN of another Region, account or instance names nothing here.
	for _, foreign := range []string{
		strings.Replace(arn, "us-east-1", "ap-northeast-1", 1),
		strings.Replace(arn, "000000000000", "111111111111", 1),
		strings.Replace(arn, instance, other, 1),
	} {
		expect(t, h.cc("GET", path(instance, foreign), nil), 404, "ResourceNotFoundException")
		expect(t, h.cc("DELETE", path(instance, foreign), nil), 404, "ResourceNotFoundException")
		expect(t, ccStart(h, instance, foreign, nil), 404, "ResourceNotFoundException")
	}
	expect(t, h.cc("GET", path(other, flow), nil), 404, "ResourceNotFoundException")
	// $SAVED and versions are refused on the ID and on the ARN.
	for _, qualified := range []string{flow + ":$SAVED", flow + ":1", arn + ":$SAVED", arn + ":2"} {
		expect(t, h.cc("GET", path(instance, qualified), nil), 400, "InvalidRequestException")
		expect(t, h.cc("POST", path(instance, qualified)+"/content", map[string]any{"Content": ccJSON(t, simple)}), 400, "InvalidRequestException")
		expect(t, h.cc("DELETE", path(instance, qualified), nil), 400, "InvalidRequestException")
	}
	expect(t, h.cc("DELETE", path(instance, arn), nil), 200, "")
	expect(t, h.cc("GET", path(instance, flow), nil), 404, "ResourceNotFoundException")
}

func TestConnectInstanceAliasFollowsTheModelPattern(t *testing.T) {
	h := ccHarness(t)
	for _, alias := range []string{"d-abc", "a_b", "abc-", "-abc", "has space", "k@x"} {
		expect(t, h.cc("PUT", "/instance", map[string]any{"IdentityManagementType": "CONNECT_MANAGED", "InstanceAlias": alias, "InboundCallsEnabled": true, "OutboundCallsEnabled": false}), 400, "InvalidRequestException")
	}
	for _, alias := range []string{"a", "a--b", "D-abc", "dx-1", "Center2"} {
		expect(t, h.cc("PUT", "/instance", map[string]any{"IdentityManagementType": "CONNECT_MANAGED", "InstanceAlias": alias, "InboundCallsEnabled": true, "OutboundCallsEnabled": false}), 200, "")
	}
}

// ccFaultEngine binds Amazon Connect to a fault-injecting database with an
// instance, a queue, a routing flow and contacts prepared before the sweep.
func ccFaultEngine(t *testing.T, db *sql.DB) (*Engine, func(context.Context, string, string, any) error, map[string]string) {
	t.Helper()
	now := time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return now },
		Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
	e, err := New(db, cfg, []*Service{connect})
	if err != nil {
		t.Fatal(err)
	}
	call := func(ctx context.Context, method, path string, input any) (map[string]any, error) {
		var body []byte
		if input != nil {
			body, _ = json.Marshal(input)
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(body)).WithContext(ctx)
		sign(req, "connect", "us-east-1")
		w := httptest.NewRecorder()
		e.ServeHTTP(w, req)
		if w.Code != 200 {
			return nil, errors.New(w.Body.String())
		}
		out := map[string]any{}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return out, nil
	}
	must := func(method, path string, input any) map[string]any {
		out, err := call(context.Background(), method, path, input)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	ids := map[string]string{}
	ids["instance"] = must("PUT", "/instance", map[string]any{"IdentityManagementType": "CONNECT_MANAGED", "InstanceAlias": "fault", "InboundCallsEnabled": true, "OutboundCallsEnabled": false})["Id"].(string)
	ids["queue"] = must("PUT", "/queues/"+ids["instance"], map[string]any{"Name": "q", "HoursOfOperationId": "h", "MaxContacts": 5})["QueueId"].(string)
	ids["flow"] = must("PUT", "/contact-flows/"+ids["instance"], map[string]any{"Name": "routing", "Type": "CONTACT_FLOW", "Content": ccJSON(t, ccRouting(ids["queue"]))})["ContactFlowId"].(string)
	ids["contact"] = must("PUT", "/contact/task", map[string]any{"InstanceId": ids["instance"], "ContactFlowId": ids["flow"], "Name": "queued", "Attributes": map[string]any{"tier": "gold"}})["ContactId"].(string)
	// A contact past its 24-month retention, which the next start purges.
	arn := "arn:aws:connect:us-east-1:000000000000:instance/" + ids["instance"]
	old := now.AddDate(-3, 0, 0).UnixMilli()
	if _, err := db.Exec(`INSERT INTO aws_connect_contacts(arn,instance_arn,id,name,flow_id,attributes,initiated_ms,updated_ms,disconnected_ms,disconnect_reason,fingerprint) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		arn+"/contact/old", arn, "old", "old", ids["flow"], "{}", old, old, old, "API", "x"); err != nil {
		t.Fatal(err)
	}
	op := func(ctx context.Context, method, path string, input any) error {
		_, err := call(ctx, method, path, input)
		return err
	}
	return e, op, ids
}

func TestConnectTaskContactWritesAreAtomicUnderStorageFaults(t *testing.T) {
	cases := map[string]func(map[string]string) (string, string, any){
		"start": func(ids map[string]string) (string, string, any) {
			return "PUT", "/contact/task", map[string]any{"InstanceId": ids["instance"], "ContactFlowId": ids["flow"], "Name": "fault", "ClientToken": "fault-token", "Attributes": map[string]any{"tier": "gold"}}
		},
		"stop": func(ids map[string]string) (string, string, any) {
			return "POST", "/contact/stop", map[string]any{"InstanceId": ids["instance"], "ContactId": ids["contact"]}
		},
		"attributes": func(ids map[string]string) (string, string, any) {
			return "POST", "/contact/attributes", map[string]any{"InstanceId": ids["instance"], "InitialContactId": ids["contact"], "Attributes": map[string]any{"note": "x"}}
		},
	}
	for name, request := range cases {
		t.Run(name, func(t *testing.T) {
			setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
				_, op, ids := ccFaultEngine(t, db)
				method, path, input := request(ids)
				return func(ctx context.Context) error { return op(ctx, method, path, input) }
			}
			sweepFaultsMode(t, faultAtomic, setup)
			sweepFaultsMode(t, faultRecover, setup)
		})
	}
}

func TestConnectTaskContactReadsReportStorageFaults(t *testing.T) {
	for name, path := range map[string]func(map[string]string) string{
		"describe": func(ids map[string]string) string { return "/contacts/" + ids["instance"] + "/" + ids["contact"] },
		"attributes": func(ids map[string]string) string {
			return "/contact/attributes/" + ids["instance"] + "/" + ids["contact"]
		},
	} {
		t.Run(name, func(t *testing.T) {
			sweepFaultsMode(t, faultReported, func(t *testing.T, db *sql.DB) func(context.Context) error {
				_, op, ids := ccFaultEngine(t, db)
				return func(ctx context.Context) error { return op(ctx, "GET", path(ids), nil) }
			})
		})
	}
}
