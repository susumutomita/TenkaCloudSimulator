package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"
)

const incAlarm = "arn:aws:cloudwatch:us-east-1:000000000000:alarm:errors"

func incOpen(h *harness) []map[string]any {
	h.t.Helper()
	got := incPost(h, "listIncidentRecords", map[string]any{})
	expect(h.t, got, 200, "")
	out := []map[string]any{}
	for _, item := range got.body["incidentRecordSummaries"].([]any) {
		out = append(out, item.(map[string]any))
	}
	return out
}

func TestIncidentStartEngagesTheContactsOfThePlanOrTellsWhoWasNot(t *testing.T) {
	h := incHarness(t)
	incSet(t, h, "us-east-1")
	contact, _ := h.person("oncall")
	made := incPost(h, "createResponsePlan", map[string]any{"name": "page", "incidentTemplate": map[string]any{"title": "Outage", "impact": 1}, "engagements": []any{contact},
		"actions": []any{map[string]any{"ssmAutomation": map[string]any{"roleArn": "arn:aws:iam::000000000000:role/r", "documentName": "AWS-RestartEC2Instance"}}}})
	expect(t, made, 201, "")
	plan := str(made.body["arn"])
	// Incident Manager engages with the permissions of the caller.
	h.policy.deny["ssm-contacts:StartEngagement "+contact] = true
	expect(t, incPost(h, "startIncident", map[string]any{"responsePlanArn": plan}), 403, "AccessDeniedException")
	delete(h.policy.deny, "ssm-contacts:StartEngagement "+contact)
	incident := incStart(t, h, plan, nil)
	held := h.contactOK("ListEngagements", map[string]any{"IncidentId": incident})["Engagements"].([]any)
	if len(held) != 1 || held[0].(map[string]any)["ContactArn"] != contact || held[0].(map[string]any)["Sender"] != "simulator-admin" || len(h.messages()) != 1 {
		t.Fatalf("engagements %v, messages %v", held, h.messages())
	}
	events := incPost(h, "listTimelineEvents", map[string]any{"incidentRecordArn": incident, "sortOrder": "ASCENDING"}).body["eventSummaries"].([]any)
	if len(events) != 2 || events[1].(map[string]any)["eventType"] != incidentsNotStarted {
		t.Fatalf("the timeline must tell that the runbook did not run: %v", events)
	}
	expect(t, incPost(h, "deleteTimelineEvent", map[string]any{"incidentRecordArn": incident, "eventId": events[1].(map[string]any)["eventId"]}), 400, "ValidationException")
	h.contactOK("DeleteContact", map[string]any{"ContactId": contact})
	alone := incStart(t, h, plan, nil)
	events = incPost(h, "listTimelineEvents", map[string]any{"incidentRecordArn": alone, "sortOrder": "ASCENDING"}).body["eventSummaries"].([]any)
	if len(events) != 3 || events[2].(map[string]any)["eventType"] != incidentsNotEngaged {
		t.Fatalf("the timeline must tell that nobody was engaged: %v", events)
	}
}

func TestIncidentUpdatesArePublishedAndRefusalsAreKept(t *testing.T) {
	h := incHarness(t)
	incSet(t, h, "us-east-1")
	const open, closed = "arn:aws:sns:us-east-1:000000000000:open", "arn:aws:sns:us-east-1:000000000000:closed"
	var published []string
	h.engine.cfg.IncidentPublish = func(_ context.Context, _ *sql.Tx, topic, message string) (string, error) {
		if topic == closed {
			return "", &EventDeliveryFailure{Reason: "the topic policy refuses"}
		}
		published = append(published, message)
		return "id", nil
	}
	incident := incStart(t, h, incPlan(t, h, "told", map[string]any{"notificationTargets": []any{map[string]any{"snsTopicArn": open}, map[string]any{"snsTopicArn": closed}}}), nil)
	expect(t, incPost(h, "updateIncidentRecord", map[string]any{"arn": incident, "status": "RESOLVED"}), 204, "")
	got, err := h.engine.IncidentAttempts("us-east-1")
	if err != nil || len(published) != 2 || !strings.Contains(published[1], `"status":"RESOLVED"`) || len(got.Notifications) != 4 ||
		got.Notifications[0]["topicArn"] != closed || got.Notifications[0]["failure"] != "the topic policy refuses" || got.Notifications[1]["failure"] != "" {
		t.Fatalf("%v: published %v, kept %v", err, published, got.Notifications)
	}
	expect(t, incPost(h, "deleteIncidentRecord", map[string]any{"arn": incident}), 204, "")
	if got, _ := h.engine.IncidentAttempts("us-east-1"); len(got.Notifications) != 0 {
		t.Fatalf("the attempts of a deleted incident remain: %v", got.Notifications)
	}
}

func TestIncidentAlarmsStartOneIncidentOfEachPlanAndKeepWhatWasRefused(t *testing.T) {
	h := incHarness(t)
	plan, other := incPlan(t, h, "alarmed", nil), incPlan(t, h, "also", nil)
	perform := func(plan string) {
		t.Helper()
		tx, err := h.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := h.engine.StartAlarmIncident(t.Context(), tx, incAlarm, plan, 0); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	alarm := func() { t.Helper(); perform(plan) }
	alarm() // Refused: there is no replication set.
	incSet(t, h, "us-east-1")
	alarm()
	h.now = h.now.Add(time.Minute)
	alarm() // Absorbed by the open incident of the same alarm.
	opened := incOpen(h)
	if len(opened) != 1 {
		t.Fatalf("incidents %v", opened)
	}
	source := opened[0]["incidentRecordSource"].(map[string]any)
	if source["source"] != "aws.cloudwatch" || source["resourceArn"] != incAlarm || source["invokedBy"] != "cloudwatch.amazonaws.com" {
		t.Fatalf("source %v", source)
	}
	kept, err := h.engine.IncidentAttempts("us-east-1")
	if err != nil || len(kept.AlarmActions) != 3 || !strings.Contains(str(kept.AlarmActions[2]["failure"]), "replication set") || kept.AlarmActions[0]["incidentRecordArn"] != opened[0]["arn"] {
		t.Fatalf("%v: %v", err, kept.AlarmActions)
	}
	expect(t, incPost(h, "updateIncidentRecord", map[string]any{"arn": opened[0]["arn"], "status": "RESOLVED"}), 204, "")
	alarm()
	if got := incOpen(h); len(got) != 2 {
		t.Fatalf("a resolved incident absorbed the alarm: %v", got)
	}
	perform(other)
	if got := incOpen(h); len(got) != 3 {
		t.Fatalf("the open incident of one plan absorbed the start of another: %v", got)
	}
	// Without room for an incident the alarm still changes its state, and the
	// refusal is kept.
	expect(t, incPost(h, "updateIncidentRecord", map[string]any{"arn": incOpen(h)[2]["arn"], "status": "RESOLVED"}), 204, "")
	h.exhaust()
	perform(other)
	if kept, err := h.engine.IncidentAttempts("us-east-1"); err != nil || !strings.Contains(str(kept.AlarmActions[0]["failure"]), "budget") {
		t.Fatalf("%v: %v", err, kept.AlarmActions)
	}
	incident, long := opened[0]["arn"], strings.Repeat("x", 500)
	item := map[string]any{"identifier": map[string]any{"type": "OTHER", "value": map[string]any{"url": "https://example.test/" + long}}}
	for op, input := range map[string]map[string]any{
		"createTimelineEvent":  {"incidentRecordArn": incident, "eventTime": "2026-11-06T12:00:00Z", "eventType": "Note", "eventData": long},
		"updateRelatedItems":   {"incidentRecordArn": incident, "relatedItemsUpdate": map[string]any{"itemToAdd": item}},
		"updateIncidentRecord": {"arn": incident, "summary": long},
	} {
		if got := incPost(h, op, input); got.status < 400 || !strings.Contains(got.raw, "budget") {
			t.Errorf("%s without room: %d %s", op, got.status, got.raw)
		}
	}
}

func TestEventRulesStartIncidentsOfAResponsePlan(t *testing.T) {
	h := newHarness(t, eventBridge, incidentManager, incidentContacts)
	h.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) {
		return func(action, _ string) string {
			if h.policy.deny[action] {
				return "explicit-deny"
			}
			return "allowed"
		}, nil
	}
	incSet(t, h, "us-east-1")
	plan := incPlan(t, h, "evented", nil)
	h.bus("ops")
	h.rule("ops", "broken", `{"source":["shop"]}`)
	expect(t, h.target("ops", "broken", map[string]any{"Id": "1", "Arn": plan, "Input": "{}"}), 400, "ValidationException")
	h.policy.deny["ssm-incidents:StartIncident "+plan] = true
	expect(t, h.target("ops", "broken", map[string]any{"Id": "1", "Arn": plan}), 403, "AccessDeniedException")
	delete(h.policy.deny, "ssm-incidents:StartIncident "+plan)
	expect(t, h.target("ops", "broken", map[string]any{"Id": "1", "Arn": plan}), 200, "")
	event := entry("ops", "shop", "Failed", `{}`)
	event["Resources"] = []any{"arn:aws:ec2:us-east-1:000000000000:instance/i-1"}
	h.policy.deny["ssm-incidents:StartIncident"] = true
	expect(t, h.put(event), 200, "")
	if got := incOpen(h); len(got) != 0 {
		t.Fatalf("a caller without StartIncident started %v", got)
	}
	delete(h.policy.deny, "ssm-incidents:StartIncident")
	expect(t, h.put(event, event), 200, "")
	opened := incOpen(h)
	if len(opened) != 1 || opened[0]["incidentRecordSource"].(map[string]any)["source"] != "aws.events" {
		t.Fatalf("incidents %v", opened)
	}
	items := incPost(h, "listRelatedItems", map[string]any{"incidentRecordArn": opened[0]["arn"]}).body["relatedItems"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["identifier"].(map[string]any)["type"] != "INVOLVED_RESOURCE" {
		t.Fatalf("related items %v", items)
	}

	// One request starts a limited number of incidents, and says so of the rest.
	many := make([]any, incidentsMaxRelatedItems)
	for i := range many {
		many[i] = fmt.Sprintf("arn:aws:ec2:us-east-1:000000000000:instance/i-%d", i)
	}
	h.bus("wide")
	for rule := range incidentsMaxStarts/eventsMaxTargetsPerRule + 1 {
		var targets []map[string]any
		for i := range eventsMaxTargetsPerRule {
			name := fmt.Sprintf("wide-%d", i)
			if rule == 0 {
				incPlan(t, h, name, nil)
			}
			targets = append(targets, map[string]any{"Id": name, "Arn": strings.Replace(plan, "evented", name, 1)})
		}
		h.rule("wide", fmt.Sprint("r", rule), `{"source":["shop"]}`)
		expect(t, h.target("wide", fmt.Sprint("r", rule), targets...), 200, "")
	}
	event["EventBusName"], event["Resources"] = "wide", many
	began := time.Now()
	expect(t, h.put(event), 200, "")
	t.Logf("%d incidents of %d related items in %v", incidentsMaxStarts, len(many), time.Since(began))
	refused := 0
	for _, d := range h.deliveries() {
		if d.Bus == "wide" && d.Status == "FAILED" && strings.Contains(d.Detail, "at most 50 starts") {
			refused++
		}
	}
	if got := len(incOpen(h)); got != 1+incidentsMaxStarts || refused != eventsMaxTargetsPerRule {
		t.Fatalf("%d incidents, %d refused", got, refused)
	}
}
