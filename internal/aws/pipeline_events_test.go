package aws

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

func TestAServiceNeedsAGrant(t *testing.T) {
	build := serviceRequest{service: "codebuild.amazonaws.com", action: "sts:AssumeRole", source: "arn:aws:codebuild:us-east-1:000000000000:project/tide"}
	topic := serviceRequest{service: "events.amazonaws.com", action: "sns:Publish", resource: "arn:aws:sns:us-east-1:000000000000:tides", source: "arn:aws:events:us-east-1:000000000000:rule/tide"}
	statement := func(effect, principal, more string) string {
		return `{"Effect":"` + effect + `","Principal":` + principal + more + `}`
	}
	const builds, events = `{"Service":"codebuild.amazonaws.com"}`, `{"Service":["events.amazonaws.com","sns.amazonaws.com"]}`
	const assume, publish = `,"Action":"sts:AssumeRole"`, `,"Action":["SNS:Pub*"],"Resource":"arn:aws:sns:us-east-1:000000000000:tides"`
	when := func(conditions string) string { return `,"Condition":{` + conditions + `}` }
	for name, test := range map[string]struct {
		request    serviceRequest
		statements string
		want       bool
	}{
		"a plain trust":            {build, statement("Allow", builds, assume), true},
		"another service":          {build, statement("Allow", events, assume), false},
		"this project":             {build, statement("Allow", builds, assume+when(`"StringEquals":{"aws:SourceAccount":"000000000000"},"ArnEquals":{"aws:SourceArn":["arn:aws:codebuild:us-east-1:000000000000:project/wind","arn:aws:codebuild:us-east-1:000000000000:project/tide"]}`)), true},
		"a pattern":                {build, statement("Allow", builds, assume+when(`"ArnLike":{"AWS:SourceArn":"arn:aws:codebuild:*:000000000000:project/t?d*"}`)), true},
		"a pattern beyond a colon": {build, statement("Allow", builds, assume+when(`"ArnLike":{"aws:SourceArn":"arn:aws:codebuild:*:project/tide"}`)), false},
		"another project":          {build, statement("Allow", builds, assume+when(`"ArnEquals":{"aws:SourceArn":"arn:aws:codebuild:us-east-1:000000000000:project/wind"}`)), false},
		"another account":          {build, statement("Allow", builds, assume+when(`"StringEquals":{"aws:SourceAccount":"111111111111"}`)), false},
		"an unknown key":           {build, statement("Allow", builds, assume+when(`"StringEquals":{"aws:SourceOrgID":"o-1"}`)), false},
		"a denied project":         {build, statement("Allow", builds, assume) + "," + statement("Deny", builds, assume+when(`"ArnEquals":{"aws:SourceArn":"arn:aws:codebuild:us-east-1:000000000000:project/tide"}`)), false},
		"a denial for another one": {build, statement("Allow", builds, assume) + "," + statement("Deny", builds, assume+when(`"ArnEquals":{"aws:SourceArn":"arn:aws:codebuild:us-east-1:000000000000:project/wind"}`)), true},
		"an unknown denial":        {build, statement("Allow", builds, assume) + "," + statement("Deny", builds, assume+when(`"Null":{"aws:SourceArn":"true"}`)), false},
		"a user beside it":         {build, statement("Allow", builds, assume) + "," + statement("Allow", `{"AWS":"arn:aws:iam::000000000000:root"}`, assume), true},
		"a topic":                  {topic, statement("Allow", events, publish), true},
		"a topic with TLS only":    {topic, statement("Allow", events, publish) + "," + statement("Deny", `"*"`, publish+when(`"Bool":{"aws:SecureTransport":"false"}`)), true},
		"a topic closed for all":   {topic, statement("Allow", events, publish) + "," + statement("Deny", `"*"`, publish), false},
		"a topic open for all":     {topic, statement("Allow", `"*"`, publish), false},
		"another topic":            {topic, statement("Allow", events, `,"Action":"sns:Publish","Resource":"arn:aws:sns:us-east-1:000000000000:winds"`), false},
		"all but one action":       {topic, statement("Allow", events, `,"NotAction":"sns:Subscribe","Resource":"*"`), false},
	} {
		if got := test.request.grants(`{"Version":"2012-10-17","Statement":[` + test.statements + `]}`); got != test.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// eventCloud is an emulator with a function, a topic and rules on its bus.
type eventCloud struct {
	*pipelineCloud
	policy string // of the topic
	rules  []map[string]any
	sent   []string
}

func newEventCloud(t *testing.T) *eventCloud {
	c := &eventCloud{pipelineCloud: newPipelineCloud(t), policy: `{"Statement":{"Effect":"Allow","Principal":{"Service":["codestar-notifications.amazonaws.com","events.amazonaws.com"]},"Action":"sns:Publish","Resource":"*","Condition":{"StringEquals":{"aws:SourceAccount":"000000000000"}}}}`}
	c.more = func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
		var input map[string]any
		_ = json.Unmarshal(body, &input)
		answer := func(value any) bool { _ = json.NewEncoder(w).Encode(value); return true }
		switch operation {
		case "ListRules":
			if input["NextToken"] == nil {
				return answer(map[string]any{"Rules": c.rules[:1], "NextToken": "more"})
			}
			return answer(map[string]any{"Rules": c.rules[1:]})
		case "TestEventPattern":
			return answer(map[string]any{"Result": strings.Contains(input["Event"].(string), input["EventPattern"].(string))})
		case "ListTargetsByRule":
			for _, rule := range c.rules {
				if rule["Name"] == input["Rule"] {
					return answer(map[string]any{"Targets": rule["targets"]})
				}
			}
		case "GET /2015-03-31/functions/guard/policy":
			return answer(map[string]string{"Policy": `{"Statement":[{"Effect":"Allow","Principal":{"Service":"events.amazonaws.com"},"Action":"lambda:InvokeFunction","Resource":"arn:aws:lambda:us-east-1:000000000000:function:guard","Condition":{"ArnLike":{"AWS:SourceArn":"arn:aws:events:us-east-1:000000000000:rule/first"}}}]}`})
		case "POST /2015-03-31/functions/guard/invocations":
			c.sent = append(c.sent, "guard "+r.Header.Get("X-Amz-Invocation-Type")+" "+string(body))
			w.WriteHeader(http.StatusAccepted)
			return true
		case "GetTopicAttributes":
			_, _ = io.WriteString(w, "<R><GetTopicAttributesResult><Attributes><entry><key>Policy</key><value>"+strings.ReplaceAll(c.policy, `"`, "&quot;")+"</value></entry></Attributes></GetTopicAttributesResult></R>")
			return true
		case "Publish":
			c.sent = append(c.sent, form.Get("TopicArn")[strings.LastIndex(form.Get("TopicArn"), ":")+1:]+" "+form.Get("Message"))
			return true
		}
		return false
	}
	return c
}

func (c *eventCloud) events(t *testing.T) catalog.PipelineEvents {
	t.Helper()
	routes := &ServiceRoutes{external: map[string]bool{"codepipeline": false, "events": true}, emulator: c.channel.emulator, channel: c.channel}
	state, _ := s3TestState(t)
	send, err := routes.ConfigurePipelineEvents(state.Database())
	if err != nil || send == nil {
		t.Fatal(send, err)
	}
	return send
}

func tideEvent(kind, state, category string) catalog.PipelineEvent {
	return catalog.PipelineEvent{ID: strings.Repeat("ab", 16), Region: "us-east-1", Pipeline: "arn:aws:codepipeline:us-east-1:000000000000:tide", Time: time.Date(2026, 12, 27, 1, 2, 3, 0, time.UTC),
		DetailType: "CodePipeline " + kind + " Execution State Change", State: state, Category: category, Detail: map[string]any{"state": state}}
}

func TestEventsReachTheRulesOfTheEmulator(t *testing.T) {
	c := newEventCloud(t)
	const function, topic = "arn:aws:lambda:us-east-1:000000000000:function:guard", "arn:aws:sns:us-east-1:000000000000:tides"
	rule := func(name, state, pattern string, targets ...map[string]any) map[string]any {
		return map[string]any{"Name": name, "Arn": "arn:aws:events:us-east-1:000000000000:rule/" + name, "State": state, "EventPattern": pattern, "targets": targets}
	}
	c.rules = []map[string]any{
		rule("first", "ENABLED", `"STARTED"`, map[string]any{"Id": "1", "Arn": function}, map[string]any{"Id": "2", "Arn": topic, "Input": "constant"}),
		rule("off", "DISABLED", `"STARTED"`, map[string]any{"Id": "1", "Arn": topic}),
		rule("other", "ENABLED", `"FAILED"`, map[string]any{"Id": "1", "Arn": topic}),
		// The function does not let this rule in, and the others are not evaluated.
		rule("second", "ENABLED", `"STARTED"`, map[string]any{"Id": "1", "Arn": function}, map[string]any{"Id": "2", "Arn": topic, "InputPath": "$.detail"}, map[string]any{"Id": "3", "Arn": "arn:aws:sqs:us-east-1:000000000000:tides"}),
	}
	send := c.events(t)
	if err := send(t.Context(), tideEvent("Pipeline", "STARTED", "")); err != nil {
		t.Fatal(err)
	}
	want := []string{`guard Event {"account":"000000000000","detail":{"state":"STARTED"},"detail-type":"CodePipeline Pipeline Execution State Change","id":"abababab-abab-abab-abab-abababababab","region":"us-east-1","resources":["arn:aws:codepipeline:us-east-1:000000000000:tide"],"source":"aws.codepipeline","time":"2026-12-27T01:02:03Z","version":"0"}`, "tides constant"}
	if !slices.Equal(c.sent, want) {
		t.Errorf("%q", c.sent)
	}
	// Without an answer about the rules, the event has to come again.
	c.failing["ListRules"] = 1
	if err := send(t.Context(), tideEvent("Pipeline", "STARTED", "")); err == nil {
		t.Error("an event was given up")
	}
}

func TestANotificationRuleFollowsItsStack(t *testing.T) {
	c := newEventCloud(t)
	c.rules = []map[string]any{{"State": "DISABLED"}}
	send := c.events(t)
	for _, name := range []string{"tide", "wind"} {
		if got := c.askFor(t, provision.PipelineType, name, "Create", "CREATE_IN_PROGRESS", "", flow("Name", name), nil); got.Status != "SUCCESS" {
			t.Fatalf("%+v", got)
		}
		c.id += "r"
	}
	properties := func(change ...any) map[string]any {
		all := map[string]any{"ServiceToken": testTopic, "Name": "tide-events", "DetailType": "FULL", "Resource": "arn:aws:codepipeline:us-east-1:000000000000:tide", "Status": "ENABLED",
			"EventTypeIds": []string{"codepipeline-pipeline-pipeline-execution-started", "codepipeline-pipeline-manual-approval-needed"},
			"Targets":      []any{map[string]string{"TargetType": "SNS", "TargetAddress": "arn:aws:sns:us-east-1:000000000000:tides"}}}
		for i := 0; i < len(change); i += 2 {
			all[change[i].(string)] = change[i+1]
		}
		return all
	}
	ask := func(kind, status, physical string, wanted map[string]any) customResponse {
		t.Helper()
		c.id += "r"
		return c.askFor(t, provision.NotificationRuleType, "Rule", kind, status, physical, wanted, nil)
	}
	for field, value := range map[string]any{"Name": "a b", "DetailType": "ALL", "Status": "ON", "EventTypeIds": []string{"codebuild-project-build-state-failed"}, "Resource": "arn:aws:codepipeline:us-east-1:000000000000:absent",
		"Targets": []any{map[string]string{"TargetType": "AWSChatbotSlack", "TargetAddress": "arn:aws:chatbot::000000000000:chat-configuration/slack-channel/a"}}} {
		if got := ask("Create", "CREATE_IN_PROGRESS", "", properties(field, value)); got.Status != "FAILED" || !strings.Contains(got.Reason, field) {
			t.Errorf("%s: %+v", field, got)
		}
	}
	closed := c.policy
	c.policy = `{"Statement":[]}`
	if got := ask("Create", "CREATE_IN_PROGRESS", "", properties()); got.Status != "FAILED" || !strings.Contains(got.Reason, "policy of the topic") {
		t.Errorf("%+v", got)
	}
	c.policy = closed
	made := ask("Create", "CREATE_IN_PROGRESS", "", properties())
	arn := made.PhysicalResourceId
	if made.Status != "SUCCESS" || !strings.HasPrefix(arn, "arn:aws:codestar-notifications:us-east-1:000000000000:notificationrule/") || made.Data["Arn"] != arn {
		t.Fatalf("%+v", made)
	}
	if got := ask("Create", "CREATE_IN_PROGRESS", "", properties()); got.PhysicalResourceId != arn {
		t.Errorf("the same request made another rule: %+v", got)
	}
	notices := func(events ...catalog.PipelineEvent) string {
		t.Helper()
		c.sent = nil
		for _, event := range events {
			if err := send(t.Context(), event); err != nil {
				t.Fatal(err)
			}
		}
		text := []string{}
		for _, one := range c.sent {
			var message map[string]any
			topic, body, _ := strings.Cut(one, " ")
			if err := json.Unmarshal([]byte(body), &message); err != nil || message["notificationRuleArn"] != arn {
				t.Errorf("%v %s", err, one)
			}
			text = append(text, topic+" "+fmt.Sprint(message["detail"], message["additionalAttributes"]))
		}
		return strings.Join(text, ",")
	}
	all := []catalog.PipelineEvent{tideEvent("Pipeline", "STARTED", ""), tideEvent("Action", "STARTED", "Approval"), tideEvent("Action", "STARTED", "Build"), tideEvent("Pipeline", "FAILED", "")}
	if got := notices(all...); got != "tides map[state:STARTED] map[],tides map[state:STARTED] map[]" {
		t.Error(got)
	}
	if got := ask("Update", "UPDATE_IN_PROGRESS", arn, properties("EventTypeIds", []string{"codepipeline-pipeline-pipeline-execution-failed"}, "DetailType", "BASIC")); got.PhysicalResourceId != arn || got.Status != "SUCCESS" {
		t.Errorf("%+v", got)
	}
	if got := notices(all...); got != "tides map[state:FAILED] <nil>" {
		t.Error(got)
	}
	// Another pipeline needs another rule, whose name must be free.
	other := []any{"Resource", "arn:aws:codepipeline:us-east-1:000000000000:wind"}
	if got := ask("Update", "UPDATE_IN_PROGRESS", arn, properties(other...)); got.Status != "FAILED" || !strings.Contains(got.Reason, "already exists") {
		t.Errorf("%+v", got)
	}
	moved := ask("Update", "UPDATE_IN_PROGRESS", arn, properties(append(other, "Name", "wind-events")...))
	if moved.Status != "SUCCESS" || moved.PhysicalResourceId == arn {
		t.Errorf("%+v", moved)
	}
	if got := ask("Update", "UPDATE_ROLLBACK_IN_PROGRESS", moved.PhysicalResourceId, properties("Status", "DISABLED")); got.PhysicalResourceId != arn {
		t.Errorf("%+v", got)
	}
	left := func() int {
		found, err := c.channel.notices.of(t.Context(), "stack=?", testStack)
		if err != nil {
			t.Fatal(err)
		}
		return len(found)
	}
	if ask("Delete", "UPDATE_ROLLBACK_COMPLETE_CLEANUP_IN_PROGRESS", "s-Rule-1", properties()); left() != 1 || notices(all...) != "" {
		t.Errorf("%d rules, %v", left(), c.sent)
	}
	if ask("Delete", "UPDATE_ROLLBACK_COMPLETE_CLEANUP_IN_PROGRESS", "s-Rule-1", properties()); left() != 1 {
		t.Error("the rule of the stack was deleted")
	}
	if got := ask("Delete", "DELETE_IN_PROGRESS", arn, properties()); got.Status != "SUCCESS" || left() != 0 {
		t.Errorf("%+v, %d rules", got, left())
	}
}

func TestNotificationRulesHaveRegionalNames(t *testing.T) {
	state, _ := s3TestState(t)
	notices, err := newPipelineNotices(state.Database())
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		region, id string
		want       bool
	}{{"us-east-1", "a", true}, {"eu-west-1", "b", true}, {"eu-west-1", "c", false}} {
		one := pipelineNotice{ARN: "arn:aws:codestar-notifications:" + test.region + ":000000000000:notificationrule/" + test.id, Name: "tide", Stack: test.id}
		if err := notices.save(t.Context(), one); (err == nil) != test.want {
			t.Errorf("%+v: %v", test, err)
		}
	}
}
