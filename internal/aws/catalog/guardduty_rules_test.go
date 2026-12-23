package catalog

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"
)

// publicAccessCall runs a public access change as the S3 handlers report it.
func publicAccessCall(h *harness, name string, settings map[string]any, status int) {
	h.t.Helper()
	w, done := h.engine.AuditNative(httptest.NewRecorder(), httptest.NewRequest("PUT", "/practice", nil), "intruder", NativeCall{
		Source: "s3.amazonaws.com", Name: name, Region: "us-east-1", Parameters: map[string]any{"bucketName": "practice"}})
	if settings != nil {
		NoteParameter(w, "PublicAccessBlockConfiguration", settings)
	}
	if status >= 400 {
		NoteError(w, "AccessDenied", "")
	}
	w.WriteHeader(status)
	done()
}

// Repeating the request that made the detector with its token starts nothing
// anew. A deleted detector leaves nothing to the next one of the same second.
func TestGuardDutyRepeatedCreationKeepsPendingEvents(t *testing.T) {
	h := newTrailHarness(t, cloudTrail, guardDuty)
	create := func() string {
		created := h.gd("POST", "/detector", map[string]any{"enable": true, "clientToken": "once"})
		expect(t, created, 200, "")
		return str(created.body["detectorId"])
	}
	expect(t, h.json1("cloudtrail", "CreateTrail", map[string]any{"Name": "audit", "S3BucketName": "logs"}), 200, "")
	old := h.gdDetector("us-east-1")
	expect(t, h.json1("cloudtrail", "StopLogging", map[string]any{"Name": "audit"}), 200, "")
	expect(t, h.gd("DELETE", "/detector/"+old, nil), 200, "")
	detector := create()
	if ids := h.gdList(detector, map[string]any{}); len(ids) != 0 {
		t.Fatalf("findings of the deleted detector: %v", ids)
	}
	for _, wait := range []time.Duration{0, time.Minute} {
		h.now = h.now.Add(wait)
		expect(t, h.json1("cloudtrail", "StopLogging", map[string]any{"Name": "audit"}), 200, "")
		if again := create(); again != detector {
			t.Fatalf("replayed %q, not %q", again, detector)
		}
	}
	if ids := h.gdList(detector, map[string]any{}); len(ids) != 2 {
		t.Fatalf("findings after the repeated creation: %v", ids)
	}
}

// Only a successful recorded call that disables a trail or a public access
// block gives a finding, once, with the event it was made from.
func TestGuardDutyRulesFindRecordedEventsOnce(t *testing.T) {
	h := newTrailHarness(t, cloudTrail, guardDuty)
	trail := map[string]any{"Name": "audit"}
	expect(t, h.json1("cloudtrail", "CreateTrail", map[string]any{"Name": "audit", "S3BucketName": "logs"}), 200, "")
	expect(t, h.json1("cloudtrail", "StopLogging", trail), 200, "") // before the detector, in the same second
	detector := h.gdDetector("us-east-1")
	h.policy.deny["cloudtrail:StopLogging"] = true
	expect(t, h.json1("cloudtrail", "StopLogging", trail), 403, "AccessDeniedException")
	h.policy.deny = map[string]bool{}
	expect(t, h.json1("cloudtrail", "StopLogging", map[string]any{"Name": "missing"}), 400, "TrailNotFoundException")
	expect(t, h.json1("cloudtrail", "StartLogging", trail), 200, "")
	on, off := map[string]any{"BlockPublicAcls": true, "BlockPublicPolicy": false}, map[string]any{"BlockPublicAcls": false, "BlockPublicPolicy": false}
	publicAccessCall(h, "PutBucketPublicAccessBlock", on, 200)
	publicAccessCall(h, "PutBucketPublicAccessBlock", off, 403)
	if ids := h.gdList(detector, map[string]any{}); len(ids) != 0 {
		t.Fatalf("findings without a matching event: %v", ids)
	}

	expect(t, h.json1("cloudtrail", "StopLogging", trail), 200, "")
	expect(t, h.gd("POST", "/detector", map[string]any{"enable": true}), 400, "BadRequestException") // starts nothing anew
	event := lookup(h, map[string]any{"LookupAttributes": []any{map[string]any{"AttributeKey": "EventName", "AttributeValue": "StopLogging"}}})[0]
	// The rule is stored after the event, so it archives only what follows.
	rule := criterion("resource.resourceType", map[string]any{"eq": []any{"AccessKey"}})
	rule["name"], rule["action"] = "quiet", "ARCHIVE"
	expect(t, h.gd("POST", "/detector/"+detector+"/filter", rule), 200, "")
	h.now = h.now.Add(time.Minute)
	publicAccessCall(h, "PutBucketPublicAccessBlock", off, 200)

	h.policy.deny["guardduty:ListFindings"] = true
	expect(t, h.gd("POST", "/detector/"+detector+"/findings", map[string]any{}), 403, "AccessDeniedException")
	h.policy.deny = map[string]bool{}
	ids := h.gdList(detector, map[string]any{})
	if again := h.gdList(detector, map[string]any{}); len(ids) != 2 || len(again) != 2 || again[0] != ids[0] || again[1] != ids[1] {
		t.Fatalf("one finding per event: %v, then %v", ids, again)
	}
	// The finding keeps its event when the history no longer holds it.
	inject(t, h.db, "DELETE FROM aws_cloudtrail_events WHERE name='StopLogging'")
	findings := h.gdFindings(detector, ids)
	stopped, opened := findings["Stealth:IAMUser/CloudTrailLoggingDisabled"], findings["Policy:S3/BucketBlockPublicAccessDisabled"]
	if stopped == nil || opened == nil {
		t.Fatalf("finding types %v", findings)
	}
	service := stopped["service"].(map[string]any)
	var source struct {
		SimulatorRule   string
		CloudTrailEvent map[string]any
	}
	if err := json.Unmarshal([]byte(str(service["additionalInfo"].(map[string]any)["value"])), &source); err != nil || source.SimulatorRule != "trail-logging-stopped" || source.CloudTrailEvent["eventID"] != event["EventId"] {
		t.Fatalf("source %+v of event %v: %v", source, event["EventId"], err)
	}
	call := service["action"].(map[string]any)["awsApiCallAction"].(map[string]any)
	if call["api"] != "StopLogging" || call["serviceName"] != "cloudtrail.amazonaws.com" || service["archived"] != false || stopped["createdAt"] != "2026-11-06T12:00:00.000Z" ||
		stopped["resource"].(map[string]any)["accessKeyDetails"].(map[string]any)["userName"] != "simulator-admin" {
		t.Fatalf("finding %v", stopped)
	}
	bucket := opened["resource"].(map[string]any)["s3BucketDetails"].([]any)[0].(map[string]any)
	if bucket["name"] != "practice" || opened["service"].(map[string]any)["archived"] != true || opened["createdAt"] != "2026-11-06T12:01:00.000Z" {
		t.Fatalf("finding %v", opened)
	}

	// A new detector starts without the past, and an expired event stays expired.
	expect(t, h.gd("DELETE", "/detector/"+detector, nil), 200, "")
	detector = h.gdDetector("us-east-1")
	publicAccessCall(h, "DeleteBucketPublicAccessBlock", nil, 200)
	if ids = h.gdList(detector, map[string]any{}); len(ids) != 1 {
		t.Fatalf("findings of the new detector: %v", ids)
	}
	h.now = h.now.Add(guardDutyRetention)
	h.gdSample(detector, gdLow)
	if left := h.gdList(detector, map[string]any{}); len(left) != 1 || left[0] == ids[0] {
		t.Fatalf("findings after the retention period: %v", left)
	}
}
