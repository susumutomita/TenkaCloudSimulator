package catalog

import (
	"encoding/json"
	"net/url"
	"reflect"
	"slices"
	"testing"
)

// An audit evaluates the stored certificates and policies with the enabled
// checks only, and its findings are readable afterwards.
func TestIoTDefenderAudit(t *testing.T) {
	h := iotHarness(t)
	certificate, _ := h.iotRegister("us-east-1", "ACTIVE") // valid until 2036-01-01
	h.iotRegister("us-east-1", "INACTIVE")
	h.iotPolicy("broad")
	expect(t, h.iot("POST", "/policies/own", map[string]any{"policyDocument": `{"Statement":{"Effect":"Allow","Action":["iot:Connect","iot:Publish"],"Resource":["arn:aws:iot:us-east-1:000000000000:client/${iot:Connection.Thing.ThingName}","arn:aws:iot:us-east-1:000000000000:topic/sensors/*"]}}`}), 200, "")
	start := map[string]any{"targetCheckNames": []any{"IOT_POLICY_OVERLY_PERMISSIVE_CHECK", "DEVICE_CERTIFICATE_EXPIRING_CHECK"}}
	expect(t, h.iot("POST", "/audit/tasks", start), 400, "InvalidRequestException")
	configuration := func(name string, setting map[string]any) map[string]any {
		return map[string]any{"roleArn": "arn:aws:iam::000000000000:role/audit", "auditCheckConfigurations": map[string]any{name: setting}}
	}
	policies := configuration("IOT_POLICY_OVERLY_PERMISSIVE_CHECK", map[string]any{"enabled": true})
	h.policy.deny["iam:PassRole"] = true
	expect(t, h.iot("PATCH", "/audit/configuration", policies), 403, "AccessDeniedException")
	delete(h.policy.deny, "iam:PassRole")
	for _, refused := range []map[string]any{{"auditCheckConfigurations": policies["auditCheckConfigurations"]}, {"roleArn": policies["roleArn"]},
		configuration("LOGGING_DISABLED_CHECK", map[string]any{"enabled": true}),
		configuration("DEVICE_CERTIFICATE_EXPIRING_CHECK", map[string]any{"enabled": true, "configuration": map[string]any{"CERT_EXPIRATION_THRESHOLD_IN_DAYS": "29"}})} {
		expect(t, h.iot("PATCH", "/audit/configuration", refused), 400, "InvalidRequestException")
	}
	expect(t, h.iot("PATCH", "/audit/configuration", policies), 200, "")
	expiring := configuration("DEVICE_CERTIFICATE_EXPIRING_CHECK", map[string]any{"enabled": true, "configuration": map[string]any{"CERT_EXPIRATION_THRESHOLD_IN_DAYS": "3652"}})
	expect(t, h.iot("PATCH", "/audit/configuration", expiring), 200, "")
	checks := h.iot("GET", "/audit/configuration", nil).body["auditCheckConfigurations"].(map[string]any)
	if len(checks) != 17 || !reflect.DeepEqual(checks["IOT_POLICY_OVERLY_PERMISSIVE_CHECK"], map[string]any{"enabled": true}) {
		t.Fatal("configuration", checks)
	}
	started := h.iot("POST", "/audit/tasks", start)
	expect(t, started, 200, "")
	task := str(started.body["taskId"])
	audit := h.iot("GET", "/audit/tasks/"+task, nil)
	expect(t, audit, 200, "")
	if detail := lookupPath(audit.body, "auditDetails.DEVICE_CERTIFICATE_EXPIRING_CHECK").(map[string]any); audit.body["taskStatus"] != "COMPLETED" || detail["checkRunStatus"] != "COMPLETED_NON_COMPLIANT" || detail["totalResourcesCount"] != json.Number("1") {
		t.Fatal("audit", audit.raw)
	}
	findings := h.iot("POST", "/audit/findings", map[string]any{"taskId": task})
	list := findings.body["findings"].([]any)
	if len(list) != 2 {
		t.Fatal("findings", findings.raw)
	}
	one := h.iot("POST", "/audit/findings", map[string]any{"taskId": task, "resourceIdentifier": map[string]any{"deviceCertificateId": certificate}})
	finding := one.body["findings"].([]any)[0].(map[string]any)
	if finding["reasonForNonComplianceCode"] != "CERTIFICATE_APPROACHING_EXPIRATION" || !reflect.DeepEqual(h.iot("GET", "/audit/findings/"+str(finding["findingId"]), nil).body["finding"], any(finding)) {
		t.Fatal("finding", one.raw)
	}
	expect(t, h.iot("POST", "/audit/findings", map[string]any{"checkName": "DEVICE_CERTIFICATE_AGE_CHECK"}), 400, "InvalidRequestException")
	expect(t, h.iot("GET", "/audit/tasks?startTime=2026-08-01T00:00:00Z&endTime=2026-11-06T00:00:00Z", nil), 400, "InvalidRequestException") // 97 days ago
	// The examples of the official page "AWS IoT policies overly permissive".
	scope := iotAuditScope{region: "us-east-1", account: "000000000000"}
	for resource, broad := range map[string][]string{"client/*": {"iot:Connect"}, "client/${iot:ClientId}": {"iot:Connect"}, "client/sensor-*": nil, "topic/$aws/things/*": {"iot:Publish"},
		"topicfilter/$aws/things/+/shadow/update": {"iot:Subscribe"}, "topicfilter/$aws/things/${iot:Connection.Thing.ThingName}/shadow/*": nil, "thing/MyThing1": nil} {
		if got := iotFleetActions(scope, `{"Statement":[{"Effect":"Allow","Action":"iot:*","Resource":"arn:aws:iot:us-east-1:000000000000:`+resource+`"}]}`); !slices.Equal(got, broad) {
			t.Errorf("%s: %v", resource, got)
		}
	}
}

// Reported metrics raise and clear violations of the behaviors that cover the
// thing, and a changed behavior or a detached profile ends them.
func TestIoTDefenderViolations(t *testing.T) {
	h := iotHarness(t)
	h.iotThing("a")
	h.iotGroup("line", "a")
	const group = "arn:aws:iot:us-east-1:000000000000:thinggroup/line"
	behavior := func(name, metric, operator string, value map[string]any, toAlarm int) map[string]any {
		return map[string]any{"name": name, "metric": metric, "criteria": map[string]any{"comparisonOperator": operator, "value": value, "consecutiveDatapointsToAlarm": toAlarm}}
	}
	ports := behavior("ports", "aws:listening-tcp-ports", "in-port-set", map[string]any{"ports": []any{443}}, 1)
	peers := behavior("peers", "aws:destination-ip-addresses", "not-in-cidr-set", map[string]any{"cidrs": []any{"198.51.100.0/24"}}, 2)
	expect(t, h.iot("POST", "/security-profiles/base", map[string]any{"behaviors": []any{ports, peers}}), 200, "")
	attach := "/security-profiles/base/targets?" + url.Values{"securityProfileTargetArn": {group}}.Encode()
	h.policy.deny["iot:AttachSecurityProfile "+group] = true
	expect(t, h.iot("PUT", attach, nil), 403, "AccessDeniedException")
	clear(h.policy.deny)
	expect(t, h.iot("PUT", attach, nil), 200, "")
	report := func(metrics string) []IoTBehaviorResult {
		t.Helper()
		var values map[string]json.RawMessage
		if err := json.Unmarshal([]byte(metrics), &values); err != nil {
			t.Fatal(err)
		}
		out, err := h.engine.IoTReportDeviceMetrics(t.Context(), IoTMetricReport{Region: "us-east-1", ThingName: "a", Metrics: values})
		if err != nil {
			t.Fatal(err)
		}
		return out.Behaviors
	}
	active := func(want int) []any {
		t.Helper()
		r := h.iot("GET", "/active-violations?thingName=a&securityProfileName=base", nil)
		list, _ := r.body["activeViolations"].([]any)
		if r.status != 200 || len(list) != want {
			t.Fatalf("active violations, want %d: %s", want, r.raw)
		}
		return list
	}
	bad := `{"aws:listening-tcp-ports":{"ports":[443,23]},"aws:destination-ip-addresses":{"cidrs":["198.51.100.7"]}}`
	if got := report(bad); got[0].Result != "BREACHING" || got[0].ViolationID == "" || got[1].Result != "BREACHING" || got[1].ViolationID != "" {
		t.Fatal("first report", got)
	}
	report(bad)
	if v := active(2)[1].(map[string]any); lookupPath(v, "behavior.name") != "ports" || v["verificationState"] != "UNKNOWN" {
		t.Fatal("violation", v)
	}
	if got := report(`{"aws:listening-tcp-ports":{"ports":[443]}}`); got[0].Result != "NORMAL" || got[1].Result != "NOT_EVALUATED" {
		t.Fatal("clearing report", got)
	}
	active(1)
	events := h.iot("GET", "/violation-events?startTime=2026-11-06T00:00:00Z&endTime=2026-11-07T00:00:00Z", nil)
	if list, _ := events.body["violationEvents"].([]any); len(list) != 3 || list[0].(map[string]any)["violationEventType"] != "alarm-cleared" {
		t.Fatal("events", events.raw)
	}
	expect(t, h.iot("PATCH", "/security-profiles/base", map[string]any{"behaviors": []any{ports}}), 200, "")
	active(0)
	report(bad)
	active(1)
	expect(t, h.iot("DELETE", attach, nil), 200, "")
	active(0)
}
