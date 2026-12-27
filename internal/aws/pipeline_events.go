package aws

import (
	"context"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// ConfigurePipelineEvents returns the delivery of the events of Tenka's pipelines
// to the rules on the default bus of the AWS Emulator and to the notification
// rules of its stacks. The emulator accepts no event of an AWS service from
// outside, so Tenka asks it for the rules that match, and calls their targets. It
// returns nil if there is no such pipeline or no such bus.
func (routes *ServiceRoutes) ConfigurePipelineEvents(db *sql.DB) (catalog.PipelineEvents, error) {
	if routes == nil || routes.emulator == nil || !routes.enabled("codepipeline") || routes.delegated("codepipeline") || !routes.delegated("events") {
		return nil, nil
	}
	notices, err := newPipelineNotices(db)
	if err != nil {
		return nil, err
	}
	if routes.channel != nil {
		routes.channel.notices = notices
	}
	e := routes.emulator
	return func(ctx context.Context, event catalog.PipelineEvent) error {
		return errors.Join(e.sendToRules(ctx, event), e.sendNotices(ctx, notices, event))
	}, nil
}

type eventTarget struct {
	ID    string `json:"Id"`
	ARN   string `json:"Arn"`
	Input string
}

// sendToRules calls the targets of every rule that matches. It returns an error
// only if the rules cannot be read.
func (e *localEmulator) sendToRules(ctx context.Context, event catalog.PipelineEvent) error {
	body, err := event.JSON(localAccount)
	if err != nil {
		return err
	}
	call := func(operation string, input, output any) error {
		return e.jsonCall(ctx, event.Region, "events", cognitoMedia, operation, input, output)
	}
	for token := ""; ; {
		var page struct {
			Rules     []struct{ Name, Arn, State, EventPattern string }
			NextToken string
		}
		input := map[string]any{}
		if token != "" {
			input["NextToken"] = token
		}
		if err := call("ListRules", input, &page); err != nil {
			return err
		}
		for _, rule := range page.Rules {
			if !strings.HasPrefix(rule.State, "ENABLED") || rule.EventPattern == "" {
				continue
			}
			var test struct{ Result bool }
			if err := call("TestEventPattern", map[string]string{"EventPattern": rule.EventPattern, "Event": body}, &test); err != nil {
				return err
			}
			if !test.Result {
				continue
			}
			for more := ""; ; {
				var list struct {
					Targets   []json.RawMessage
					NextToken string
				}
				input := map[string]any{"Rule": rule.Name}
				if more != "" {
					input["NextToken"] = more
				}
				if err := call("ListTargetsByRule", input, &list); err != nil {
					return err
				}
				for _, raw := range list.Targets {
					if err := e.sendToTarget(ctx, event.Region, rule.Arn, raw, body); err != nil {
						slog.Warn("A rule did not deliver an event of a pipeline", "rule", rule.Arn, "pipeline", event.Pipeline, "state", event.State, "error", err)
					}
				}
				if more = list.NextToken; more == "" {
					break
				}
			}
		}
		if token = page.NextToken; token == "" {
			return nil
		}
	}
}

// sendToTarget calls a target as EventBridge, whose resource policy must let the
// rule in.
func (e *localEmulator) sendToTarget(ctx context.Context, region, rule string, raw json.RawMessage, body string) error {
	var target eventTarget
	var all map[string]any
	if json.Unmarshal(raw, &target) != nil || json.Unmarshal(raw, &all) != nil {
		return errors.New("the AWS Emulator returned an invalid target")
	}
	for name := range all {
		// A retry policy and a queue for failures matter only after a failure.
		if !slices.Contains([]string{"Id", "Arn", "Input", "RetryPolicy", "DeadLetterConfig"}, name) {
			return fmt.Errorf("the target %s has %s, which the simulator does not evaluate for this event", target.ID, name)
		}
	}
	if target.Input != "" {
		body = target.Input
	}
	const service = "events.amazonaws.com"
	switch parts := strings.Split(target.ARN, ":"); {
	case len(parts) >= 7 && parts[2] == "lambda" && parts[3] == region && parts[5] == "function":
		return e.sendToFunction(ctx, region, target.ARN, serviceRequest{service: service, source: rule}, body)
	case len(parts) == 6 && parts[2] == "sns" && parts[3] == region:
		return e.sendToTopic(ctx, region, target.ARN, serviceRequest{service: service, source: rule}, body)
	}
	return fmt.Errorf("the simulator sends such an event to Lambda functions and SNS topics only, not to %s", target.ARN)
}

func (e *localEmulator) sendToFunction(ctx context.Context, region, function string, request serviceRequest, body string) error {
	parts := strings.Split(function, ":")
	path, query := "/2015-03-31/functions/"+parts[6], url.Values{}
	if len(parts) == 8 {
		query.Set("Qualifier", parts[7])
	}
	data, status, err := e.rest(ctx, region, "lambda", http.MethodGet, path+"/policy", query, nil)
	if err != nil {
		return err
	}
	var answer struct{ Policy string }
	request.action, request.resource = "lambda:InvokeFunction", function
	if status != http.StatusOK || json.Unmarshal(data, &answer) != nil || !request.grants(answer.Policy) {
		return errors.New("the policy of " + function + " does not allow " + request.service + " to invoke it")
	}
	headers := http.Header{"Content-Type": {"application/json"}, "X-Amz-Invocation-Type": {"Event"}}
	if _, status, err = readEmulator(e.signedWith(ctx, signer{e.key, e.secret, ""}, region, "lambda", http.MethodPost, path+"/invocations", query, headers, []byte(body))); err == nil && status != http.StatusAccepted {
		err = fmt.Errorf("the AWS Emulator refused to invoke %s: %d", function, status)
	}
	return err
}

// topicAllows asks a topic for its policy.
func (e *localEmulator) topicAllows(ctx context.Context, region, topic string, request serviceRequest) error {
	data, status, err := e.query(ctx, region, "sns", url.Values{"Action": {"GetTopicAttributes"}, "Version": {snsVersion}, "TopicArn": {topic}})
	if err != nil {
		return err
	}
	var answer struct {
		Entries []struct {
			Key   string `xml:"key"`
			Value string `xml:"value"`
		} `xml:"GetTopicAttributesResult>Attributes>entry"`
	}
	request.action, request.resource = "sns:Publish", topic
	if status == http.StatusOK && xml.Unmarshal(data, &answer) == nil {
		for _, one := range answer.Entries {
			if one.Key == "Policy" && request.grants(one.Value) {
				return nil
			}
		}
	}
	return errors.New("the policy of " + topic + " does not allow " + request.service + " to publish")
}

func (e *localEmulator) sendToTopic(ctx context.Context, region, topic string, request serviceRequest, body string) error {
	if err := e.topicAllows(ctx, region, topic, request); err != nil {
		return err
	}
	_, status, err := e.query(ctx, region, "sns", url.Values{"Action": {"Publish"}, "Version": {snsVersion}, "TopicArn": {topic}, "Message": {body}})
	if err == nil && status != http.StatusOK {
		err = fmt.Errorf("the AWS Emulator refused to publish on %s: %d", topic, status)
	}
	return err
}

// sendNotices publishes an event on the topics of the notification rules of its
// pipeline.
func (e *localEmulator) sendNotices(ctx context.Context, notices *PipelineNotices, event catalog.PipelineEvent) error {
	kind := noticeType(event)
	rules, err := notices.of(ctx, "pipeline=?", event.Pipeline)
	if err != nil {
		return err
	}
	for _, rule := range rules {
		if !rule.Enabled || !slices.Contains(rule.Events, kind) {
			continue
		}
		body := map[string]any{"account": localAccount, "detailType": event.DetailType, "region": event.Region, "source": "aws.codepipeline", "time": event.Time.Format("2006-01-02T15:04:05Z"),
			"notificationRuleArn": rule.ARN, "detail": event.Detail, "resources": []string{event.Pipeline}}
		if rule.DetailType == "FULL" {
			body["additionalAttributes"] = map[string]any{}
		}
		message, err := json.Marshal(body)
		if err != nil {
			return err
		}
		for _, topic := range rule.Topics {
			if err := e.sendToTopic(ctx, event.Region, topic, serviceRequest{service: noticeService, source: rule.ARN}, string(message)); err != nil {
				slog.Warn("A notification rule did not deliver an event of a pipeline", "rule", rule.ARN, "pipeline", event.Pipeline, "state", event.State, "error", err)
			}
		}
	}
	return nil
}
