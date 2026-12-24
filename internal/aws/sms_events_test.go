package aws

import (
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// A message goes from queued through pending to its number's outcome as the
// clock moves, and each state reaches the event destinations that match it.
func TestSMSMessageStatesReachTheEventDestinationsAsTheClockMoves(t *testing.T) {
	db, _, identities := lambdaState(t)
	fine := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	queues, err := NewSQSStore(db.Database())
	fine(err)
	topics, err := NewSNSStore(db.Database())
	fine(err)
	roles, err := NewIAMRoleStore(db.Database())
	fine(err)
	logs, err := NewCloudWatchLogsStore(db.Database())
	fine(err)
	now := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	services := slices.DeleteFunc(catalog.Services(), func(s *catalog.Service) bool { return s.Model != "pinpoint-sms-voice-v2" })
	engine, err := catalog.New(db.Database(), catalog.Config{Regions: Regions, Account: "000000000000", DefaultPrincipal: core.Administrator, Now: func() time.Time { return now },
		Authorize: identities.DecisionContext, SMSEvents: LocalSMSEvents(nil, logs)}, services)
	fine(err)
	gateway := &Gateway{Store: db, Identities: identities, Catalog: engine, CatalogOwns: engine.Owns}
	call := func(principal string, status int, op, body string) string {
		t.Helper()
		r := httptest.NewRequest("POST", "http://127.0.0.1/", strings.NewReader(body))
		for header, value := range map[string]string{"X-Amz-Target": "PinpointSMSVoiceV2." + op, "X-Simulator-Region": "us-east-1", "X-Simulator-Principal": principal, "Content-Type": "application/x-amz-json-1.0"} {
			r.Header.Set(header, value)
		}
		w := httptest.NewRecorder()
		gateway.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s: want %d, got %d %s", op, body, status, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	builder, err := core.ParsePolicy([]byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sms-voice:*","Resource":"*"}]}`))
	fine(err)
	fine(identities.Set("builder", builder))
	topic, _, err := topics.CreateTopic("us-east-1", "sms", "", false)
	fine(err)
	fine(topics.setNotificationPolicy(t.Context(), topic.ARN, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"sms-voice.amazonaws.com"},"Action":"SNS:Publish","Resource":"`+topic.ARN+`"}]}`))
	_, err = queues.CreateQueue("us-east-1", SQSQueue{Name: "inbox", VisibilityTimeout: 30, RetentionSeconds: 345600})
	fine(err)
	_, err = topics.Subscribe(topic, "sqs", "arn:aws:sqs:us-east-1:000000000000:inbox")
	fine(err)
	fine(logs.CreateGroup(t.Context(), "us-east-1", "/sms"))
	for _, role := range []string{"writer", "idle"} {
		_, err = roles.Create(t.Context(), role, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"sms-voice.amazonaws.com"}}]}`, "", 3600)
		fine(err)
	}
	fine(roles.PutPolicy(t.Context(), "writer", "logs", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["logs:CreateLogStream","logs:PutLogEvents"],"Resource":"arn:aws:logs:us-east-1:000000000000:log-group:/sms:*"}]}`))

	call(core.Administrator, 200, "RequestSenderId", `{"SenderId":"Shop","IsoCountryCode":"AT"}`)
	call(core.Administrator, 200, "CreateConfigurationSet", `{"ConfigurationSetName":"alerts"}`)
	log := func(name, types, role string) string {
		return `{"ConfigurationSetName":"alerts","EventDestinationName":"` + name + `","MatchingEventTypes":[` + types + `],"CloudWatchLogsDestination":{"IamRoleArn":"arn:aws:iam::000000000000:role/` + role + `","LogGroupArn":"arn:aws:logs:us-east-1:000000000000:log-group:/sms"}}`
	}
	if refused := call(core.Administrator, 400, "CreateEventDestination", log("log", `"TEXT_SENT"`, "writer")); !strings.Contains(refused, "INVALID_PARAMETER") {
		t.Fatal("an event type that AWS does not support was not named", refused)
	}
	if denied := call("builder", 400, "CreateEventDestination", log("log", `"TEXT_ALL"`, "writer")); !strings.Contains(denied, "AccessDeniedException") {
		t.Fatal("a role was passed without iam:PassRole", denied)
	}
	call(core.Administrator, 200, "CreateEventDestination", log("log", `"TEXT_SUCCESSFUL","TEXT_UNKNOWN"`, "writer"))
	call(core.Administrator, 200, "CreateEventDestination", log("powerless", `"TEXT_QUEUED"`, "idle"))
	call("builder", 200, "CreateEventDestination", `{"ConfigurationSetName":"alerts","EventDestinationName":"topic","MatchingEventTypes":["TEXT_ALL"],"SnsDestination":{"TopicArn":"`+topic.ARN+`"}}`)
	call("builder", 200, "SendTextMessage", `{"DestinationPhoneNumber":"+43676800442032","OriginationIdentity":"Shop","MessageBody":"lost"}`)
	call("builder", 200, "SendTextMessage", `{"DestinationPhoneNumber":"+43676800442031","OriginationIdentity":"Shop","MessageBody":"1234 ✓","ConfigurationSetName":"alerts"}`)

	for i, want := range []string{"TEXT_QUEUED/QUEUED", "TEXT_PENDING/PENDING", "TEXT_SUCCESSFUL/SUCCESSFUL"} {
		engine.PublishSMSEvents(t.Context())
		engine.PublishSMSEvents(t.Context()) // Nothing is due twice.
		sink, err := engine.SMSSinkList(t.Context(), "us-east-1")
		if err != nil || len(sink) != 2 || len(sink[0].History) != i+1 || (sink[0].Outcome == "SUCCESS") != (i == 2) || !strings.Contains(sink[0].StatusDescription, "not sent to a carrier") {
			t.Fatalf("after %d seconds: %+v %v", i, sink, err)
		}
		state, last := sink[0].History[i], sink[1].History[i]
		published := []string{}
		for _, p := range state.Publications {
			published = append(published, p.EventDestination+" "+p.Status)
		}
		expected := []string{"powerless FAILED,topic PUBLISHED", "topic PUBLISHED", "log PUBLISHED,topic PUBLISHED"}[i]
		if state.EventType+"/"+state.Status != want || state.Final != (i == 2) || strings.Join(published, ",") != expected || len(last.Publications) != 0 || state.Final && (last.EventType != "TEXT_UNKNOWN" || sink[1].Outcome != "FAILURE") {
			t.Fatalf("after %d seconds: %+v, failing number %+v", i, state, last)
		}
		messages, err := queues.Receive("us-east-1", SQSQueue{Name: "inbox"}, 10, 30)
		if err != nil || len(messages) != 1 {
			t.Fatalf("after %d seconds the queue got %+v %v", i, messages, err)
		}
		var envelope struct{ Message string }
		var event map[string]any
		if json.Unmarshal([]byte(messages[0].Body), &envelope) != nil || json.Unmarshal([]byte(envelope.Message), &event) != nil || event["eventType"] != state.EventType || event["messageId"] != sink[0].MessageID ||
			event["originationPhoneNumber"] != "Shop" || event["messageEncoding"] != "Unicode" || event["totalMessageParts"] != 1.0 || event["eventTimestamp"] != float64(now.UnixMilli()) || event["messageStatusDescription"] != sink[0].StatusDescription {
			t.Fatalf("event %s", messages[0].Body)
		}
		now = now.Add(time.Second)
	}
	var written, waiting int
	if err := db.Database().QueryRow("SELECT (SELECT count(*) FROM aws_logs_events WHERE stream_name='alerts/log' AND message LIKE '%TEXT_SUCCESSFUL%'),(SELECT count(*) FROM aws_sms_progress)").Scan(&written, &waiting); err != nil || written != 1 || waiting != 0 {
		t.Fatalf("%d log events, %d waiting messages, %v", written, waiting, err)
	}
}
