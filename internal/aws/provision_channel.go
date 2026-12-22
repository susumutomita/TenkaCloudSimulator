package aws

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

const (
	provisionName = "tenka-provision"
	snsVersion    = "2010-03-31"
	sqsMedia      = "application/x-amz-json-1.0"
	cognitoMedia  = "application/x-amz-json-1.1"
)

// provisionChannel receives custom resource requests from the emulator's
// CloudFormation: it publishes to a topic, and a queue holds the messages
// until this process answers each ResponseURL.
type provisionChannel struct {
	emulator *localEmulator
	ctx      context.Context
	stop     context.CancelFunc
	workers  sync.WaitGroup
	patience time.Duration // how long a new pool may stay unlisted
	pause    time.Duration // the shortest time between a request and its answer

	mu     sync.Mutex
	topics map[string]string // region to topic ARN while a worker runs
}

func newProvisionChannel(emulator *localEmulator) *provisionChannel {
	ctx, stop := context.WithCancel(context.Background())
	return &provisionChannel{emulator: emulator, ctx: ctx, stop: stop, patience: 10 * time.Second, pause: answerPause, topics: map[string]string{}}
}

func (c *provisionChannel) close() {
	c.stop()
	c.workers.Wait()
}

func (c *provisionChannel) sqs(ctx context.Context, region, operation string, input, output any) error {
	return c.emulator.jsonCall(ctx, region, "sqs", sqsMedia, operation, input, output)
}

func (e *localEmulator) jsonCall(ctx context.Context, region, service, media, operation string, input, output any) error {
	body, err := json.Marshal(input)
	if err != nil {
		return err
	}
	data, status, err := readEmulator(e.invoke(ctx, region, service, http.MethodPost, "/", media, routeTargets[service]+operation, body))
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		var failure struct {
			Type    string `json:"__type"`
			Message string `json:"message"`
			Upper   string `json:"Message"`
		}
		_ = json.Unmarshal(data, &failure)
		return emulatorFailure{operation, failure.Type[strings.LastIndexByte(failure.Type, '#')+1:], failure.Message + failure.Upper}
	}
	if output == nil {
		return nil
	}
	return json.Unmarshal(data, output)
}

// emulatorFailure is an error that the AWS Emulator reported for one call.
type emulatorFailure struct{ operation, code, message string }

func (e emulatorFailure) Error() string {
	return e.operation + " failed: " + e.code + " " + e.message
}

// resume restarts the worker for a region that already has a queue. An
// emulator without one has no custom resources of this channel.
func (c *provisionChannel) resume(ctx context.Context, region string) error {
	c.mu.Lock()
	running := c.topics[region] != ""
	c.mu.Unlock()
	if running {
		return nil
	}
	var queue struct{ QueueUrls []string }
	if err := c.sqs(ctx, region, "ListQueues", map[string]string{"QueueNamePrefix": provisionName}, &queue); err != nil || len(queue.QueueUrls) == 0 {
		return err
	}
	_, err := c.open(ctx, region)
	return err
}

// open creates or finds the topic, queue and subscription, then starts the
// region's worker. Every step is idempotent.
func (c *provisionChannel) open(ctx context.Context, region string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if topic := c.topics[region]; topic != "" {
		return topic, nil
	}
	failed := errors.New("cannot prepare the provisioning queue in the AWS Emulator")
	data, status, err := c.emulator.query(ctx, region, "sns", url.Values{"Action": {"CreateTopic"}, "Version": {snsVersion}, "Name": {provisionName}})
	var topic struct {
		ARN string `xml:"CreateTopicResult>TopicArn"`
	}
	if err != nil || status != http.StatusOK || xml.Unmarshal(data, &topic) != nil || !strings.HasSuffix(topic.ARN, ":"+provisionName) {
		return "", failed
	}
	queueARN := strings.Replace(topic.ARN, ":sns:", ":sqs:", 1)
	policy, err := json.Marshal(map[string]any{"Version": "2012-10-17", "Statement": []any{map[string]any{
		"Effect": "Allow", "Principal": map[string]string{"Service": "sns.amazonaws.com"}, "Action": "sqs:SendMessage", "Resource": queueARN,
		"Condition": map[string]any{"ArnEquals": map[string]string{"aws:SourceArn": topic.ARN}}}}})
	if err != nil {
		return "", err
	}
	var queue struct{ QueueUrl string }
	if err := c.sqs(ctx, region, "CreateQueue", map[string]any{"QueueName": provisionName, "Attributes": map[string]string{"Policy": string(policy), "VisibilityTimeout": "30"}}, &queue); err != nil || queue.QueueUrl == "" {
		return "", failed
	}
	_, status, err = c.emulator.query(ctx, region, "sns", url.Values{"Action": {"Subscribe"}, "Version": {snsVersion}, "TopicArn": {topic.ARN}, "Protocol": {"sqs"}, "Endpoint": {queueARN},
		"Attributes.entry.1.key": {"RawMessageDelivery"}, "Attributes.entry.1.value": {"true"}})
	if err != nil || status != http.StatusOK {
		return "", failed
	}
	c.topics[region] = topic.ARN
	c.workers.Add(1)
	go func() {
		defer c.workers.Done()
		c.serve(region, topic.ARN, queue.QueueUrl)
	}()
	return topic.ARN, nil
}

func (c *provisionChannel) serve(region, topic, queue string) {
	for c.ctx.Err() == nil {
		var batch struct {
			Messages []struct{ Body, ReceiptHandle string }
		}
		call, cancel := context.WithTimeout(c.ctx, 20*time.Second)
		err := c.sqs(call, region, "ReceiveMessage", map[string]any{"QueueUrl": queue, "MaxNumberOfMessages": 1, "WaitTimeSeconds": 5}, &batch)
		cancel()
		if err != nil {
			select {
			case <-c.ctx.Done():
			case <-time.After(time.Second):
			}
			continue
		}
		for _, message := range batch.Messages {
			call, cancel := context.WithTimeout(c.ctx, deploymentDeadline)
			// An unanswered request becomes visible again and is retried. Copying
			// files can take longer than the queue hides a message.
			_ = c.sqs(call, region, "ChangeMessageVisibility", map[string]any{"QueueUrl": queue, "ReceiptHandle": message.ReceiptHandle, "VisibilityTimeout": int(deploymentDeadline / time.Second)}, nil)
			if c.answer(call, region, topic, []byte(message.Body)) == nil {
				_ = c.sqs(call, region, "DeleteMessage", map[string]string{"QueueUrl": queue, "ReceiptHandle": message.ReceiptHandle}, nil)
			}
			cancel()
		}
	}
}

// customRequest is the CloudFormation custom resource request.
type customRequest struct {
	RequestType, ResponseURL, StackId, RequestId, ResourceType, LogicalResourceId, PhysicalResourceId string
	ResourceProperties, OldResourceProperties                                                         json.RawMessage
}

type customResponse struct {
	Status, PhysicalResourceId, StackId, RequestId, LogicalResourceId string
	Reason                                                            string         `json:",omitempty"`
	Data                                                              map[string]any `json:",omitempty"`
}

// answerPause is the time that the AWS Emulator needs before it can take an
// answer. After an earlier one it sometimes never continues the stack, although
// it accepts the answer.
const answerPause = 500 * time.Millisecond

// answer returns nil when the request needs no further delivery.
func (c *provisionChannel) answer(ctx context.Context, region, topic string, message []byte) error {
	received := time.Now()
	var request customRequest
	if json.Unmarshal(message, &request) != nil || !strings.HasPrefix(request.StackId, "arn:aws:cloudformation:"+region+":") {
		return nil
	}
	target, err := url.Parse(request.ResponseURL)
	if err != nil || target.Scheme != "https" || target.Host != c.emulator.host || target.User != nil {
		return nil // Only the pinned emulator can receive an answer.
	}
	response := customResponse{Status: "SUCCESS", PhysicalResourceId: request.PhysicalResourceId, StackId: request.StackId, RequestId: request.RequestId, LogicalResourceId: request.LogicalResourceId}
	physical, data, err := c.provision(ctx, region, request)
	if response.Data = data; physical != "" {
		response.PhysicalResourceId = physical
	}
	if err != nil {
		response.Status, response.Reason = "FAILED", "TenkaCloud Simulator: "+err.Error()
	}
	if response.PhysicalResourceId == "" {
		response.PhysicalResourceId = request.LogicalResourceId
	}
	body, err := json.Marshal(response)
	if err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Until(received.Add(c.pause))):
	}
	put, err := http.NewRequestWithContext(ctx, http.MethodPut, request.ResponseURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	result, err := c.emulator.transport.RoundTrip(put)
	if err != nil {
		return err
	}
	defer result.Body.Close()
	if result.StatusCode >= 500 {
		return errors.New("the AWS Emulator did not accept the answer")
	}
	return nil
}

func (c *provisionChannel) provision(ctx context.Context, region string, request customRequest) (physical string, data map[string]any, err error) {
	status := map[string]string{"Create": "CREATE_IN_PROGRESS", "Update": "UPDATE_IN_PROGRESS", "Delete": "DELETE_IN_PROGRESS"}[request.RequestType]
	switch {
	case status == "":
		return "", nil, fmt.Errorf("unknown request type %s", request.RequestType)
	case request.ResourceType == provision.DeploymentType:
		return c.deployBucket(ctx, region, request, status)
	case request.ResourceType == provision.FunctionURLType:
		return c.functionURL(ctx, region, request, status)
	case request.ResourceType != provision.MFAType && request.ResourceType != provision.TagsType:
		return "", nil, fmt.Errorf("unknown resource type %s", request.ResourceType)
	case request.RequestType == "Delete":
		// The MFA policy and the tags end with the pool and the target. One
		// that stays keeps them.
		return request.PhysicalResourceId, nil, nil
	case request.ResourceType == provision.TagsType:
		physical, err = c.tagTarget(ctx, region, request, status)
	default:
		physical, err = c.poolMFA(ctx, region, request, status)
	}
	return physical, nil, err
}

func (c *provisionChannel) poolMFA(ctx context.Context, region string, request customRequest, status string) (string, error) {
	var policy struct{ UserPoolId, MfaConfiguration string }
	if json.Unmarshal(request.ResourceProperties, &policy) != nil {
		return "", errors.New("invalid MFA policy")
	}
	if !c.asks(ctx, region, request, status) || !c.owns(ctx, region, request.StackId, strings.TrimSuffix(request.LogicalResourceId, provision.MFASuffix), "AWS::Cognito::UserPool", policy.UserPoolId) {
		return "", errors.New("the user pool does not belong to a stack that is changing it")
	}
	return c.applyPoolMFA(ctx, region, policy.UserPoolId, policy.MfaConfiguration)
}

type stackResource struct {
	Logical  string `xml:"LogicalResourceId"`
	Physical string `xml:"PhysicalResourceId"`
	Type     string `xml:"ResourceType"`
	Status   string `xml:"ResourceStatus"`
}

// owns waits for a stack to list a resource with this type and physical ID. The
// emulator starts a custom resource shortly before it lists the others.
func (c *provisionChannel) owns(ctx context.Context, region, stack, logical, kind, physical string) bool {
	return physical != "" && c.poll(ctx, func() bool {
		resource, ok := c.listed(ctx, region, stack, logical)
		return ok && resource.Type == kind && resource.Physical == physical
	})
}

// listed reads one resource of a stack.
func (c *provisionChannel) listed(ctx context.Context, region, stack, logical string) (stackResource, bool) {
	var answer struct {
		Resource stackResource `xml:"DescribeStackResourceResult>StackResourceDetail"`
	}
	ok := c.describe(ctx, region, "DescribeStackResource", stack, &answer, "LogicalResourceId", logical)
	return answer.Resource, ok
}

// asks waits until the stack of a request changes its resource in this way.
// Any caller who may create stacks or publish messages can address the topic,
// so no other request may have an effect.
func (c *provisionChannel) asks(ctx context.Context, region string, request customRequest, status string) bool {
	return c.poll(ctx, func() bool {
		return slices.ContainsFunc(c.operation(ctx, region, request), func(event stackResource) bool { return event.Status == status })
	})
}

// operation returns the events of the resource since the running operation of
// its stack began, the newest one first. It returns none for an idle stack. The
// list of resources does not suffice: a rollback removes them from it, or
// leaves them complete, while it still changes them. The newest event does not
// either, because the emulator can record the end of a change ahead of time.
func (c *provisionChannel) operation(ctx context.Context, region string, request customRequest) []stackResource {
	var stack struct {
		Status string `xml:"DescribeStacksResult>Stacks>member>StackStatus"`
	}
	if !c.describe(ctx, region, "DescribeStacks", request.StackId, &stack) || !strings.HasSuffix(stack.Status, "_IN_PROGRESS") {
		return nil
	}
	var found []stackResource
	for token := ""; ; {
		var page struct {
			Events []stackResource `xml:"DescribeStackEventsResult>StackEvents>member"`
			Next   string          `xml:"DescribeStackEventsResult>NextToken"`
		}
		if !c.describe(ctx, region, "DescribeStackEvents", request.StackId, &page, "NextToken", token) {
			return nil
		}
		for _, event := range page.Events {
			switch {
			case event.Physical == request.StackId && slices.Contains([]string{"CREATE_IN_PROGRESS", "UPDATE_IN_PROGRESS", "DELETE_IN_PROGRESS"}, event.Status):
				return found
			case event.Logical == request.LogicalResourceId && event.Type == request.ResourceType:
				found = append(found, event)
			}
		}
		if page.Next == "" || page.Next == token {
			return found
		}
		token = page.Next
	}
}

// describe calls CloudFormation and reports whether it answered.
func (c *provisionChannel) describe(ctx context.Context, region, action, stack string, answer any, pairs ...string) bool {
	query := url.Values{"Action": {action}, "Version": {"2010-05-15"}, "StackName": {stack}}
	for i := 0; i < len(pairs); i += 2 {
		if pairs[i+1] != "" {
			query.Set(pairs[i], pairs[i+1])
		}
	}
	data, status, err := c.emulator.query(ctx, region, "cloudformation", query)
	return err == nil && status == http.StatusOK && xml.Unmarshal(data, answer) == nil
}

func (c *provisionChannel) poll(ctx context.Context, done func() bool) bool {
	for deadline := time.Now().Add(c.patience); !done(); {
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(100 * time.Millisecond):
		}
	}
	return true
}

var userPoolID = regexp.MustCompile(`^[a-z0-9-]{1,32}_[0-9a-zA-Z]{1,55}$`)

func (c *provisionChannel) applyPoolMFA(ctx context.Context, region, pool, mode string) (string, error) {
	if !userPoolID.MatchString(pool) || !strings.HasPrefix(pool, region+"_") || mode != "ON" && mode != "OPTIONAL" && mode != "OFF" {
		return "", errors.New("invalid MFA policy")
	}
	physical := pool + "|mfa"
	input := map[string]any{"UserPoolId": pool, "MfaConfiguration": mode}
	if mode != "OFF" {
		input["SoftwareTokenMfaConfiguration"] = map[string]bool{"Enabled": true}
	}
	c.emulator.pools.RLock()
	defer c.emulator.pools.RUnlock()
	call := func(operation string, input, output any) error {
		return c.emulator.jsonCall(ctx, region, "cognito-idp", cognitoMedia, operation, input, output)
	}
	if err := call("SetUserPoolMfaConfig", input, nil); err != nil {
		return physical, err
	}
	var applied struct {
		MfaConfiguration              string
		SoftwareTokenMfaConfiguration struct{ Enabled bool }
	}
	if err := call("GetUserPoolMfaConfig", map[string]string{"UserPoolId": pool}, &applied); err != nil {
		return physical, err
	}
	if applied.MfaConfiguration != mode || applied.SoftwareTokenMfaConfiguration.Enabled != (mode != "OFF") {
		return physical, errors.New("the user pool did not keep its MFA policy")
	}
	return physical, nil
}
