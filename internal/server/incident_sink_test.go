package server

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const incidentSinkEast = incidentSinkPrefix + "us-east-1/messages"

// incidentCall sends an operation of a service of Incident Manager, or of
// CloudWatch, through the whole server.
func incidentCall(c sesDomainClient, service, path, target, body string, status int) map[string]any {
	c.t.Helper()
	r := httptest.NewRequest("POST", "http://127.0.0.1"+path, strings.NewReader(body))
	r.Header.Set("X-Simulator-Token", c.token)
	r.Header.Set("X-Simulator-Region", c.region)
	r.Header.Set("X-Simulator-Service", service)
	r.Header.Set("Content-Type", "application/json")
	if target != "" {
		r.Header.Set("Content-Type", "application/x-amz-json-1.1")
		r.Header.Set("X-Amz-Target", target)
	} else if service == "monitoring" {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	w := httptest.NewRecorder()
	c.h.ServeHTTP(w, r)
	if w.Code != status {
		c.t.Fatalf("%s %s%s expected %d got %d: %s", service, path, target, status, w.Code, w.Body.String())
	}
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return out
}

func TestIncidentSinkShowsPagesAndAlarmActionsToTheTeamOperatorOnly(t *testing.T) {
	owner, closeOwner := openSESDomainClient(t, filepath.Join(t.TempDir(), "a.db"), "a")
	defer func() { _ = closeOwner() }()
	sink := func(path string) (out struct{ Messages, Notifications, AlarmActions []map[string]any }) {
		t.Helper()
		if err := json.Unmarshal(owner.call("", "GET", path, "", 200), &out); err != nil || out.Messages == nil || out.Notifications == nil || out.AlarmActions == nil {
			t.Fatal("invalid sink", err)
		}
		return out
	}
	contacts := func(op, body string) map[string]any {
		t.Helper()
		return incidentCall(owner, "ssm-contacts", "/", "SSMContacts."+op, body, 200)
	}
	incidentCall(owner, "ssm-incidents", "/createReplicationSet", "", `{"regions":{"us-east-1":{}}}`, 201)
	contact := contacts("CreateContact", `{"Alias":"oncall","Type":"PERSONAL","Plan":{}}`)["ContactArn"].(string)
	channel := contacts("CreateContactChannel", fmt.Sprintf(`{"ContactId":%q,"Name":"mail","Type":"EMAIL","DeliveryAddress":{"SimpleAddress":"a@example.test"}}`, contact))["ContactChannelArn"].(string)
	contacts("ActivateContactChannel", fmt.Sprintf(`{"ContactChannelId":%q,"ActivationCode":%q}`, channel, sink(incidentSinkEast).Messages[0]["code"]))
	contacts("UpdateContact", fmt.Sprintf(`{"ContactId":%q,"Plan":{"Stages":[{"DurationInMinutes":5,"Targets":[{"ChannelTargetInfo":{"ContactChannelId":%q}}]}]}}`, contact, channel))
	plan := incidentCall(owner, "ssm-incidents", "/createResponsePlan", "", fmt.Sprintf(`{"name":"web","incidentTemplate":{"title":"Errors","impact":1,"notificationTargets":[{"snsTopicArn":"arn:aws:sns:us-east-1:000000000000:none"}]},"engagements":[%q]}`, contact), 201)["arn"].(string)

	// An alarm that breaches opens the incident, and the list shows it at once.
	alarm := func(values ...string) {
		t.Helper()
		form := url.Values{"Version": {"2010-08-01"}, "Namespace": {"Web"}}
		for i := 0; i < len(values); i += 2 {
			form.Set(values[i], values[i+1])
		}
		incidentCall(owner, "monitoring", "/", "", form.Encode(), 200)
	}
	alarm("Action", "PutMetricAlarm", "AlarmName", "errors", "MetricName", "Errors", "Unit", "Count", "Statistic", "Sum", "Period", "60", "EvaluationPeriods", "1",
		"Threshold", "0", "ComparisonOperator", "GreaterThanThreshold", "AlarmActions.member.1", plan)
	alarm("Action", "PutMetricData", "MetricData.member.1.MetricName", "Errors", "MetricData.member.1.Unit", "Count", "MetricData.member.1.Value", "3",
		"MetricData.member.1.Timestamp", time.Now().UTC().Truncate(time.Minute).Add(-time.Second).Format(time.RFC3339))
	listed := incidentCall(owner, "ssm-incidents", "/listIncidentRecords", "", `{}`, 200)["incidentRecordSummaries"].([]any)
	if len(listed) != 1 {
		t.Fatalf("incidents %v", listed)
	}
	got := sink(incidentSinkEast)
	if len(got.Messages) != 1 || got.Messages[0]["kind"] != "PAGE" || got.Messages[0]["sent"] != false || !strings.Contains(fmt.Sprint(got.Messages[0]["content"]), "Errors") ||
		len(got.AlarmActions) != 1 || got.AlarmActions[0]["incidentRecordArn"] != listed[0].(map[string]any)["arn"] || len(got.Notifications) != 1 || got.Notifications[0]["failure"] == "" {
		t.Fatalf("sink %+v", got)
	}
	if other := sink(strings.Replace(incidentSinkEast, "us-east-1", "us-west-2", 1)); len(other.Messages)+len(other.Notifications)+len(other.AlarmActions) != 0 {
		t.Fatalf("another Region %+v", other)
	}
	for path, status := range map[string]int{incidentSinkPrefix + "moon-1/messages": 404, incidentSinkPrefix + "us-east-1": 404, incidentSinkEast + "/x": 404, incidentSinkEast + "?x=1": 400} {
		owner.call("", "GET", path, "", status)
	}
	owner.call("", "DELETE", incidentSinkEast, "", 405)

	// The codes stay with the operator, whatever a participant may do.
	owner.call("", "PUT", "/_simulator/v1/iam/principals/member/policy", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"*","Resource":"*"}]}`, 200)
	var session struct{ AccessToken string }
	if err := json.Unmarshal(owner.call("", "POST", "/_simulator/v1/access", `{"Principal":"member"}`, 200), &session); err != nil || session.AccessToken == "" {
		t.Fatal("no participant token")
	}
	participant := owner
	participant.token = session.AccessToken
	participant.call("", "GET", incidentSinkEast, "", 403)
}
