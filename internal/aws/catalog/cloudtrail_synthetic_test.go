package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const syntheticKey = "SIMK0123456789ABCDEF"

func syntheticEvent(h *harness, before time.Duration) CloudTrailSyntheticEvent {
	return CloudTrailSyntheticEvent{
		EventTime: h.engine.cfg.Now().UTC().Add(-before).Truncate(time.Second), EventSource: "lambda.amazonaws.com", EventName: "UpdateFunctionCode20150331v2",
		PrincipalARN: "arn:aws:iam::" + h.engine.cfg.Account + ":user/operations", AccessKeyID: syntheticKey, SourceIPAddress: "203.0.113.77",
		RequestParameters: json.RawMessage(`{"functionName":"controller"}`), ResponseElements: json.RawMessage(`{"revision":9007199254740993}`),
		Resources: []NativeResource{{Type: "AWS::Lambda::Function", Name: "controller"}},
	}
}

func supply(h *harness, region string, events ...CloudTrailSyntheticEvent) (CloudTrailSyntheticResult, error) {
	return h.engine.SupplyCloudTrailEvents(context.Background(), CloudTrailSyntheticEvents{Synthetic: true, Region: region, Events: events})
}

// Supplied events are read like recorded ones: in time order among them, by key
// ID and by user name, and only in their Region. Each says that it is synthetic.
func TestCloudTrailSyntheticEventsJoinTheHistory(t *testing.T) {
	h := newTrailHarness(t, cloudTrail)
	expect(t, h.json1("cloudtrail", "ListTrails", map[string]any{}), 200, "")
	release := syntheticEvent(h, 21*time.Hour)
	release.PrincipalARN = "arn:aws:sts::" + h.engine.cfg.Account + ":assumed-role/deploy/kitchen-release"
	release.AccessKeyID, release.EventName, release.ResponseElements, release.Resources = "", "PublishVersion20150331", nil, nil
	done, err := supply(h, "us-east-1", syntheticEvent(h, 40*time.Minute), release)
	if err != nil || !done.Synthetic || len(done.EventIDs) != 2 || eventRows(t, h.db) != 3 {
		t.Fatalf("%+v %v", done, err)
	}
	events := lookup(h, map[string]any{})
	if eventNames(events) != "ListTrails,UpdateFunctionCode20150331v2,PublishVersion20150331" {
		t.Fatalf("order %s", eventNames(events))
	}
	for attribute, value := range map[string]string{"AccessKeyId": syntheticKey, "Username": "operations", "EventId": done.EventIDs[0]} {
		found := lookup(h, map[string]any{"LookupAttributes": []any{map[string]any{"AttributeKey": attribute, "AttributeValue": value}}})
		if len(found) != 1 || found[0]["EventId"] != done.EventIDs[0] {
			t.Errorf("%s: %v", attribute, found)
		}
	}
	if session := events[2]; session["Username"] != "kitchen-release" || session["AccessKeyId"] != nil {
		t.Errorf("session %v", session)
	}
	var record map[string]any
	if err := json.Unmarshal([]byte(str(events[1]["CloudTrailEvent"])), &record); err != nil {
		t.Fatal(err)
	}
	identity := map[string]any{"type": "IAMUser", "principalId": "operations", "userName": "operations", "accessKeyId": syntheticKey,
		"accountId": h.engine.cfg.Account, "arn": "arn:aws:iam::" + h.engine.cfg.Account + ":user/operations"}
	if !reflect.DeepEqual(record["userIdentity"], identity) || !reflect.DeepEqual(record["additionalEventData"], map[string]any{"synthetic": true}) ||
		!strings.Contains(str(events[1]["CloudTrailEvent"]), `"requestParameters":{"functionName":"controller"}`) ||
		!strings.Contains(str(events[1]["CloudTrailEvent"]), `"responseElements":{"revision":9007199254740993}`) || record["eventID"] != done.EventIDs[0] {
		t.Errorf("record %v", record)
	}
	other := trailCall(h, "ap-northeast-1", "TCSIMEXAMPLE", "LookupEvents", map[string]any{})
	expect(t, other, 200, "")
	if events := other.body["Events"].([]any); len(events) != 0 {
		t.Errorf("another Region reads %v", events)
	}
}

// A refusal names the event that is wrong and stores none of the request.
func TestCloudTrailSyntheticEventsAreRefusedWhole(t *testing.T) {
	h := newTrailHarness(t, cloudTrail)
	refuse := func(name string, region string, change func(*CloudTrailSyntheticEvent), want string) {
		t.Helper()
		event := syntheticEvent(h, time.Minute)
		change(&event)
		_, err := supply(h, region, syntheticEvent(h, time.Hour), event)
		var refused *ControlError
		if !errors.As(err, &refused) || refused.Status != 400 || !strings.Contains(refused.Message, want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	type event = CloudTrailSyntheticEvent
	refuse("Region", "mars-1", func(*event) {}, "mars-1")
	refuse("future", "us-east-1", func(e *event) { e.EventTime = e.EventTime.Add(time.Hour) }, "events[1]: eventTime")
	refuse("expired", "us-east-1", func(e *event) { e.EventTime = e.EventTime.Add(-cloudTrailRetention) }, "eventTime")
	refuse("no time", "us-east-1", func(e *event) { e.EventTime = time.Time{} }, "eventTime")
	refuse("source", "us-east-1", func(e *event) { e.EventSource = "lambda.example.com" }, "eventSource")
	refuse("name", "us-east-1", func(e *event) { e.EventName = "" }, "eventName")
	refuse("account", "us-east-1", func(e *event) { e.PrincipalARN = "arn:aws:iam::111122223333:user/operations" }, "principalArn")
	refuse("root", "us-east-1", func(e *event) { e.PrincipalARN = "arn:aws:iam::" + h.engine.cfg.Account + ":root" }, "principalArn")
	refuse("operator key", "us-east-1", func(e *event) { e.AccessKeyID = "TCSIMOPERATOR" }, "accessKeyId")
	refuse("AWS key", "us-east-1", func(e *event) { e.AccessKeyID = "AKIAIOSFODNN7EXAMPLE" }, "accessKeyId")
	refuse("real address", "us-east-1", func(e *event) { e.SourceIPAddress = "8.8.8.8" }, "sourceIPAddress")
	refuse("resource type", "us-east-1", func(e *event) { e.Resources = []NativeResource{{Type: "AWS::", Name: "b"}} }, "resource")
	refuse("resource name", "us-east-1", func(e *event) { e.Resources = []NativeResource{{Type: "AWS::S3::Bucket", Name: "b\x1b"}} }, "resource")
	refuse("parameters", "us-east-1", func(e *event) { e.RequestParameters = json.RawMessage(`["b"]`) }, "requestParameters")
	refuse("nesting", "us-east-1", func(e *event) {
		e.RequestParameters = json.RawMessage(`{"a":` + strings.Repeat("[", 1100) + strings.Repeat("]", 1100) + `}`)
	}, "events[1]: the values are nested too deeply")
	for name, set := range map[string]CloudTrailSyntheticEvents{
		"not synthetic": {Region: "us-east-1", Events: []event{syntheticEvent(h, time.Hour)}},
		"empty":         {Synthetic: true, Region: "us-east-1"},
		"too many":      {Synthetic: true, Region: "us-east-1", Events: make([]event, cloudTrailSyntheticLimit+1)},
	} {
		var refused *ControlError
		if _, err := h.engine.SupplyCloudTrailEvents(context.Background(), set); !errors.As(err, &refused) || refused.Status != 400 {
			t.Errorf("%s: %v", name, err)
		}
	}
	if n := eventRows(t, h.db); n != 0 {
		t.Fatalf("%d events are stored", n)
	}
	h.engine.cloudTrailEvents = false
	var refused *ControlError
	if _, err := supply(h, "us-east-1", syntheticEvent(h, time.Hour)); !errors.As(err, &refused) || refused.Status != 409 {
		t.Errorf("without a history: %v", err)
	}
}

// Supplied and recorded events have bounds of their own: filling one never
// pushes out an event of the other.
func TestCloudTrailSyntheticEventsHaveTheirOwnBound(t *testing.T) {
	h := newTrailHarness(t, cloudTrail)
	h.faults = nil // The first request of an engine is a special one.
	inject(t, h.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d)
		INSERT INTO aws_cloudtrail_events(region,event_id,event_s,source,name,read_only,username,access_key,record)
		SELECT 'us-east-1','recorded-'||i,%d,'cloudtrail.amazonaws.com','ListTrails','true','simulator-admin','','{}' FROM n`, cloudTrailEventLimit, h.now.Unix()))
	count := func(synthetic int) (n int) {
		t.Helper()
		if err := h.db.QueryRow("SELECT count(*) FROM aws_cloudtrail_events WHERE region='us-east-1' AND synthetic=?", synthetic).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	full := slices.Repeat([]CloudTrailSyntheticEvent{syntheticEvent(h, time.Hour)}, cloudTrailSyntheticLimit)
	for range cloudTrailSyntheticStored / cloudTrailSyntheticLimit {
		if _, err := supply(h, "us-east-1", full...); err != nil {
			t.Fatal(err)
		}
	}
	_, err := supply(h, "us-east-1", full[0])
	var refused *ControlError
	if !errors.As(err, &refused) || refused.Status != 409 || count(1) != cloudTrailSyntheticStored || count(0) != cloudTrailEventLimit {
		t.Fatalf("beyond the bound: %v, %d supplied and %d recorded", err, count(1), count(0))
	}
	if _, err := supply(h, "ap-northeast-1", full[0]); err != nil {
		t.Fatalf("another Region: %v", err)
	}
	// The first recorded event of the engine prunes the recorded ones only.
	expect(t, h.json1("cloudtrail", "ListTrails", map[string]any{}), 200, "")
	if count(1) != cloudTrailSyntheticStored || count(0) != cloudTrailEventLimit {
		t.Fatalf("after pruning: %d supplied and %d recorded", count(1), count(0))
	}
	// Supplied events that no lookup returns any more leave their places.
	h.now = h.now.Add(cloudTrailRetention)
	if _, err := supply(h, "us-east-1", syntheticEvent(h, time.Hour)); err != nil || count(1) != 1 {
		t.Fatalf("after 90 days: %v, %d supplied", err, count(1))
	}
}

// A database of the previous release has no supplied events and prunes by an
// index that did not know them.
func TestCloudTrailSyntheticEventsJoinAnEarlierDatabase(t *testing.T) {
	h := newTrailHarness(t, cloudTrail)
	expect(t, h.json1("cloudtrail", "ListTrails", map[string]any{}), 200, "")
	for _, statement := range []string{"DROP INDEX aws_cloudtrail_events_recorded", "ALTER TABLE aws_cloudtrail_events DROP COLUMN synthetic",
		"CREATE INDEX aws_cloudtrail_events_bound ON aws_cloudtrail_events(region, seq)"} {
		inject(t, h.db, statement)
	}
	for range 2 {
		engine, err := New(h.db, h.engine.cfg, []*Service{cloudTrail})
		if err != nil {
			t.Fatal(err)
		}
		h.engine = engine
	}
	if _, err := supply(h, "us-east-1", syntheticEvent(h, time.Hour)); err != nil {
		t.Fatal(err)
	}
	if names := eventNames(lookup(h, map[string]any{})); names != "ListTrails,UpdateFunctionCode20150331v2" {
		t.Fatalf("events %s", names)
	}
	var old int
	if err := h.db.QueryRow("SELECT count(*) FROM sqlite_master WHERE name='aws_cloudtrail_events_bound'").Scan(&old); err != nil || old != 0 {
		t.Fatalf("the earlier index: %d %v", old, err)
	}
}

// Supplied evidence neither makes a GuardDuty finding, nor hides the finding of
// a recorded call, nor breaks the reading of findings.
func TestCloudTrailSyntheticEventsAreNoFindings(t *testing.T) {
	h := newTrailHarness(t, cloudTrail, guardDuty)
	trail := map[string]any{"Name": "audit"}
	expect(t, h.json1("cloudtrail", "CreateTrail", map[string]any{"Name": "audit", "S3BucketName": "logs"}), 200, "")
	detector := h.gdDetector("us-east-1")
	h.now = h.now.Add(time.Hour)
	expect(t, h.json1("cloudtrail", "StopLogging", trail), 200, "")
	named := func(source, name, parameters string) CloudTrailSyntheticEvent {
		event := syntheticEvent(h, 0)
		event.EventSource, event.EventName, event.RequestParameters = source+".amazonaws.com", name, json.RawMessage(parameters)
		return event
	}
	if _, err := supply(h, "us-east-1", named("cloudtrail", "StopLogging", `{}`), named("guardduty", "DeleteDetector", `{}`),
		named("s3", "PutBucketPublicAccessBlock", `{"PublicAccessBlockConfiguration":{"xmlns":"http://s3.amazonaws.com/doc/2006-03-01/","BlockPublicAcls":false}}`)); err != nil {
		t.Fatal(err)
	}
	if ids := h.gdList(detector, map[string]any{}); len(ids) != 1 {
		t.Fatalf("findings %v, want the one of the recorded StopLogging", ids)
	}
}
