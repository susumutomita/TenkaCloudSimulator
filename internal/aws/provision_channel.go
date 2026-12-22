package aws

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

const (
	provisionName = "tenka-provision"
	snsVersion    = "2010-03-31"
	channelCall   = 20 * time.Second // for one call to the queue or one answer
	answerLimit   = 4096             // CloudFormation's limit for an answer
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
	deadline time.Duration // for the work of one request
	pause    time.Duration // the shortest time between a request and its answer

	opening gate
	mu      sync.Mutex
	topics  map[string]string // region to topic ARN while a worker runs
	drains  map[string]bool   // regions whose queue drain looks for
	// answers holds the result of each request whose message is still queued.
	// The queue can deliver a message again, but its work runs once.
	answers map[[sha256.Size]byte][]byte
}

func newProvisionChannel(emulator *localEmulator) *provisionChannel {
	ctx, stop := context.WithCancel(context.Background())
	return &provisionChannel{emulator: emulator, ctx: ctx, stop: stop, patience: 10 * time.Second, deadline: deploymentDeadline, pause: answerPause, topics: map[string]string{}, drains: map[string]bool{}, answers: map[[sha256.Size]byte][]byte{}}
}

func (c *provisionChannel) close() {
	c.mu.Lock()
	c.stop() // No worker starts after this.
	c.mu.Unlock()
	c.workers.Wait()
}

func (c *provisionChannel) sqs(ctx context.Context, region, operation string, input, output any) error {
	ctx, cancel := context.WithTimeout(ctx, channelCall)
	defer cancel()
	return c.emulator.jsonCall(ctx, region, "sqs", sqsMedia, operation, input, output)
}

func (e *localEmulator) jsonCall(ctx context.Context, region, service, media, operation string, input, output any) error {
	body, err := json.Marshal(input)
	if err != nil {
		return err
	}
	data, status, err := readEmulator(e.invoke(ctx, region, service, http.MethodPost, "/", media, routeTargets[service]+operation, body))
	if err != nil {
		return publicly(unanswered(provision.Word(operation), "", 0), err)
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
	return publicly(unanswered(provision.Word(operation), "", status), json.Unmarshal(data, output))
}

// emulatorFailure is an error that the AWS Emulator reported for one call.
type emulatorFailure struct{ operation, code, message string }

var failureCode = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9.]{0,99}$`)

// Unwrap leaves the message out. It answers a call of the operator, but whoever
// may read the events of a stack can read the reason of a failure.
func (e emulatorFailure) Unwrap() error {
	code := provision.Word(e.code)
	if !failureCode.MatchString(e.code) {
		code = "unknown error"
	}
	return provision.NewFault(provision.Word(e.operation), "", code)
}

func (e emulatorFailure) Error() string { return e.Unwrap().Error() }

// resume restarts the worker for a region that already has a queue. An
// emulator without one has no custom resources of this channel.
func (c *provisionChannel) resume(ctx context.Context, region string) error {
	var queue struct{ QueueUrls []string }
	if err := c.sqs(ctx, region, "ListQueues", map[string]string{"QueueNamePrefix": provisionName}, &queue); err != nil {
		return err
	}
	if !slices.ContainsFunc(queue.QueueUrls, func(address string) bool { return strings.HasSuffix(address, "/"+provisionName) }) {
		return nil
	}
	_, err := c.open(ctx, region)
	return err
}

// drain resumes the worker of a region in the background after a stack began
// to change. The stack can hold resources of this channel from an earlier
// process, even if the policy now gives no type to Tenka. Their messages wait
// in the queue.
func (c *provisionChannel) drain(region string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() != nil || c.drains[region] || c.topics[region] != "" {
		return
	}
	c.drains[region] = true
	c.workers.Add(1)
	go func() {
		defer c.workers.Done()
		for wait := time.Second; c.resume(c.ctx, region) != nil && c.ctx.Err() == nil; wait = min(2*wait, 30*time.Second) {
			select {
			case <-c.ctx.Done():
			case <-time.After(wait):
			}
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.drains, region)
	}()
}

// open creates or finds the topic, queue and subscription, then starts the
// region's worker. Every step is idempotent.
func (c *provisionChannel) open(ctx context.Context, region string) (string, error) {
	release, err := c.opening.write(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	c.mu.Lock()
	running := c.topics[region]
	c.mu.Unlock()
	if running != "" {
		return running, nil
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
	operator, err := c.emulator.operator(ctx, region)
	if err != nil {
		return "", err
	}
	topicPolicy, queuePolicy := provisionPolicies(topic.ARN, queueARN, operator)
	var queue struct{ QueueUrl string }
	if err := c.sqs(ctx, region, "CreateQueue", map[string]string{"QueueName": provisionName}, &queue); err != nil || queue.QueueUrl == "" {
		return "", failed
	}
	if err := c.sqs(ctx, region, "SetQueueAttributes", map[string]any{"QueueUrl": queue.QueueUrl, "Attributes": map[string]string{"Policy": queuePolicy, "VisibilityTimeout": "30"}}, nil); err != nil {
		return "", failed
	}
	if _, status, err = c.emulator.query(ctx, region, "sns", url.Values{"Action": {"SetTopicAttributes"}, "Version": {snsVersion}, "TopicArn": {topic.ARN}, "AttributeName": {"Policy"}, "AttributeValue": {topicPolicy}}); err != nil || status != http.StatusOK {
		return "", failed
	}
	_, status, err = c.emulator.query(ctx, region, "sns", url.Values{"Action": {"Subscribe"}, "Version": {snsVersion}, "TopicArn": {topic.ARN}, "Protocol": {"sqs"}, "Endpoint": {queueARN},
		"Attributes.entry.1.key": {"RawMessageDelivery"}, "Attributes.entry.1.value": {"true"}})
	if err != nil || status != http.StatusOK {
		return "", failed
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() != nil {
		return "", c.ctx.Err() // close waits only for the workers it knows.
	}
	c.topics[region] = topic.ARN
	c.workers.Add(1)
	go func() {
		defer c.workers.Done()
		c.serve(region, topic.ARN, queue.QueueUrl)
	}()
	return topic.ARN, nil
}

// provisionPolicies keep everybody but the emulator's CloudFormation from
// sending a request, and everybody but this simulator from reading one.
// CloudFormation sends without asking the policy of the topic. A call that it
// makes for somebody names it in aws:CalledVia.
func provisionPolicies(topic, queue, operator string) (forTopic, forQueue string) {
	others := map[string]any{"ArnNotEquals": map[string]string{"aws:PrincipalArn": operator}}
	return policyDocument(
			policyStatement{"Sid": "OnlyCloudFormationPublishes", "Effect": "Deny", "Principal": "*", "Action": "sns:Publish", "Resource": topic, "Condition": map[string]any{"Null": map[string]string{"aws:CalledVia": "true"}}},
			policyStatement{"Sid": "OnlyTheOperatorManages", "Effect": "Deny", "Principal": "*", "Resource": topic, "Condition": others,
				"Action": []string{"sns:SetTopicAttributes", "sns:AddPermission", "sns:RemovePermission", "sns:DeleteTopic", "sns:Subscribe"}},
		), policyDocument(
			policyStatement{"Effect": "Allow", "Principal": map[string]string{"Service": "sns.amazonaws.com"}, "Action": "sqs:SendMessage", "Resource": queue, "Condition": map[string]any{"ArnEquals": map[string]string{"aws:SourceArn": topic}}},
			policyStatement{"Effect": "Deny", "Principal": "*", "Action": "sqs:SendMessage", "Resource": queue, "Condition": map[string]any{"ArnNotEquals": map[string]string{"aws:SourceArn": topic}}},
			policyStatement{"Effect": "Deny", "Principal": "*", "NotAction": "sqs:SendMessage", "Resource": queue, "Condition": others},
		)
}

type policyStatement map[string]any

func policyDocument(statements ...policyStatement) string {
	data, _ := json.Marshal(map[string]any{"Version": "2012-10-17", "Statement": statements})
	return string(data)
}

// operator returns the ARN that the AWS Emulator gives to this simulator.
func (e *localEmulator) operator(ctx context.Context, region string) (string, error) {
	data, status, err := e.query(ctx, region, "sts", url.Values{"Action": {"GetCallerIdentity"}, "Version": {routeVersions["sts"]}})
	var identity struct {
		ARN string `xml:"GetCallerIdentityResult>Arn"`
	}
	if err != nil || status != http.StatusOK || xml.Unmarshal(data, &identity) != nil || !strings.HasPrefix(identity.ARN, "arn:aws:iam::") {
		return "", errors.New("cannot read the identity of this simulator in the AWS Emulator")
	}
	return identity.ARN, nil
}

func (c *provisionChannel) serve(region, topic, queue string) {
	for c.ctx.Err() == nil {
		var batch struct {
			Messages []struct{ Body, ReceiptHandle string }
		}
		if err := c.sqs(c.ctx, region, "ReceiveMessage", map[string]any{"QueueUrl": queue, "MaxNumberOfMessages": 1, "WaitTimeSeconds": 5}, &batch); err != nil {
			select {
			case <-c.ctx.Done():
			case <-time.After(time.Second):
			}
			continue
		}
		for _, message := range batch.Messages {
			// An unanswered request becomes visible again and is retried. Copying
			// files can take longer than the queue hides a message.
			hidden := c.deadline + 2*channelCall
			_ = c.sqs(c.ctx, region, "ChangeMessageVisibility", map[string]any{"QueueUrl": queue, "ReceiptHandle": message.ReceiptHandle, "VisibilityTimeout": int(hidden / time.Second)}, nil)
			if c.answer(c.ctx, region, topic, []byte(message.Body)) == nil &&
				c.sqs(c.ctx, region, "DeleteMessage", map[string]string{"QueueUrl": queue, "ReceiptHandle": message.ReceiptHandle}, nil) == nil {
				c.forget([]byte(message.Body))
			}
		}
	}
}

// customRequest is the CloudFormation custom resource request.
type customRequest struct {
	RequestType, ResponseURL, StackId, RequestId, ResourceType, LogicalResourceId, PhysicalResourceId string
	ResourceProperties, OldResourceProperties                                                         json.RawMessage
}

// timeout returns the ServiceTimeout of the template, or CloudFormation's
// default. The stack goes on without the resource after that time.
func (r customRequest) timeout() time.Duration {
	var properties struct{ ServiceTimeout any }
	_ = json.Unmarshal(r.ResourceProperties, &properties)
	seconds, err := strconv.Atoi(fmt.Sprint(properties.ServiceTimeout))
	if err != nil || seconds < 1 || seconds > 3600 {
		seconds = 3600
	}
	return time.Duration(seconds) * time.Second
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
	body, err := c.result(ctx, region, request, message)
	if err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Until(received.Add(c.pause))):
	}
	// Work that ran out of time still has to tell the stack that it failed.
	ctx, cancel := context.WithTimeout(ctx, channelCall)
	defer cancel()
	put, err := http.NewRequestWithContext(ctx, http.MethodPut, request.ResponseURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	accepted, err := c.emulator.transport.RoundTrip(put)
	if err != nil {
		return err
	}
	defer accepted.Body.Close()
	switch status := accepted.StatusCode; {
	case status/100 == 2:
		return nil
	case status/100 == 4 && status != http.StatusRequestTimeout && status != http.StatusTooManyRequests:
		return nil // The address takes no answer any more.
	default:
		return fmt.Errorf("the AWS Emulator did not accept the answer (HTTP %d)", status)
	}
}

// result does the work of a request, or returns the answer from an earlier
// delivery of the same message.
func (c *provisionChannel) result(ctx context.Context, region string, request customRequest, message []byte) ([]byte, error) {
	id := sha256.Sum256(message)
	c.mu.Lock()
	body := c.answers[id]
	c.mu.Unlock()
	if body != nil {
		return body, nil
	}
	response := customResponse{Status: "SUCCESS", PhysicalResourceId: request.PhysicalResourceId, StackId: request.StackId, RequestId: request.RequestId, LogicalResourceId: request.LogicalResourceId}
	work, stop := context.WithTimeout(ctx, min(c.deadline, request.timeout()))
	defer stop()
	physical, data, err := c.provision(work, region, request)
	// A change that failed leaves the stack with the resource it had.
	if response.Data = data; physical != "" && (err == nil || request.PhysicalResourceId == "") {
		response.PhysicalResourceId = physical
	}
	if err != nil {
		response.fail(err)
	}
	if response.PhysicalResourceId == "" {
		response.PhysicalResourceId = request.LogicalResourceId
	}
	body, err = json.Marshal(response)
	if err == nil && len(body) > answerLimit {
		response.fail(provision.NewFault(answers, "Data", "the result is longer than the 4096 bytes that CloudFormation accepts"))
		body, err = json.Marshal(response)
	}
	if err != nil {
		return nil, err
	}
	if ctx.Err() == nil { // After a stop, the next process does the work again.
		c.mu.Lock()
		c.answers[id] = body
		c.mu.Unlock()
	}
	return body, nil
}

// answers names the work of the channel in the text of a failure.
const answers = "CustomResource"

// fail shows only a provision.Fault. Any other error can hold a value of the
// request or a text of another service.
func (r *customResponse) fail(err error) {
	fault := provision.NewFault(answers, "", "an unexpected error")
	errors.As(err, &fault)
	r.Status, r.Reason, r.Data = "FAILED", "TenkaCloud Simulator: "+fault.Error(), nil
}

func (c *provisionChannel) forget(message []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.answers, sha256.Sum256(message))
}

func (c *provisionChannel) provision(ctx context.Context, region string, request customRequest) (physical string, data map[string]any, err error) {
	status := map[string]string{"Create": "CREATE_IN_PROGRESS", "Update": "UPDATE_IN_PROGRESS", "Delete": "DELETE_IN_PROGRESS"}[request.RequestType]
	switch {
	case status == "":
		return "", nil, provision.NewFault(answers, "RequestType", "unknown request type")
	case request.RequestType != "Create" && request.PhysicalResourceId == "":
		return "", nil, provision.NewFault(answers, "PhysicalResourceId", "an update or a deletion needs a physical resource ID")
	case !provision.Sealed(request.ResourceProperties, provision.RequestSeal(c.emulator.secret, request.StackId, request.ResourceType, request.LogicalResourceId)):
		return "", nil, provision.NewFault(answers, "TenkaSeal", "the request does not come from a template that Tenka prepared for this stack")
	case request.ResourceType == provision.DeploymentType:
		return c.deployBucket(ctx, region, request, status)
	case request.ResourceType != provision.MFAType && request.ResourceType != provision.TagsType:
		return "", nil, provision.NewFault(answers, "ResourceType", "unknown resource type")
	case request.ResourceType == provision.TagsType && request.RequestType == "Delete":
		return request.PhysicalResourceId, nil, c.untagTarget(ctx, region, request)
	case request.RequestType == "Delete":
		// The MFA policy ends with the pool. A pool that stays keeps it.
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
		return "", provision.NewFault("SetUserPoolMfaConfig", "ResourceProperties", "invalid MFA policy")
	}
	if !c.asks(ctx, region, request, status) || !c.owns(ctx, region, request.StackId, strings.TrimSuffix(request.LogicalResourceId, provision.MFASuffix), "AWS::Cognito::UserPool", policy.UserPoolId) {
		return "", provision.NewFault("SetUserPoolMfaConfig", "UserPoolId", "the user pool does not belong to a stack that is changing it")
	}
	return c.applyPoolMFA(ctx, region, policy.UserPoolId, policy.MfaConfiguration)
}

type stackResource struct {
	Logical  string `xml:"LogicalResourceId"`
	Physical string `xml:"PhysicalResourceId"`
	Type     string `xml:"ResourceType"`
	Status   string `xml:"ResourceStatus"`
}

// owns waits for a stack to have a resource with this type and physical ID. The
// emulator starts a custom resource shortly before it lists the others.
func (c *provisionChannel) owns(ctx context.Context, region, stack, logical, kind, physical string) bool {
	return physical != "" && c.poll(ctx, func() bool {
		resource, ok := c.listed(ctx, region, stack, logical)
		return ok && resource.Type == kind && resource.Physical == physical && !strings.HasPrefix(resource.Status, "DELETE_")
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
// A message can arrive again when its stack is at rest. Then it has no effect.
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

type stackFunction struct{ FunctionArn, Role string }

// stackFunction reads a function of a stack. It returns none if the function
// does not exist. The emulator writes the tag, and no caller can.
func (c *provisionChannel) stackFunction(ctx context.Context, region, stack, name string) (stackFunction, error) {
	var none stackFunction
	data, status, err := c.emulator.rest(ctx, region, "lambda", http.MethodGet, "/2015-03-31/functions/"+name, nil, nil)
	if err != nil || status == http.StatusNotFound {
		return none, err
	}
	var function struct {
		Configuration stackFunction
		Tags          map[string]string
	}
	if status != http.StatusOK || json.Unmarshal(data, &function) != nil {
		return none, fmt.Errorf("cannot read the function %s (HTTP %d)", name, status)
	}
	if function.Tags["aws:cloudformation:stack-id"] != stack {
		return none, fmt.Errorf("the function %s does not belong to the stack", name)
	}
	return function.Configuration, nil
}

var userPoolID = regexp.MustCompile(`^[a-z0-9-]{1,32}_[0-9a-zA-Z]{1,55}$`)

func (c *provisionChannel) applyPoolMFA(ctx context.Context, region, pool, mode string) (string, error) {
	if !userPoolID.MatchString(pool) || !strings.HasPrefix(pool, region+"_") || mode != "ON" && mode != "OPTIONAL" && mode != "OFF" {
		return "", provision.NewFault("SetUserPoolMfaConfig", "ResourceProperties", "invalid MFA policy")
	}
	physical := pool + "|mfa"
	input := map[string]any{"UserPoolId": pool, "MfaConfiguration": mode}
	if mode != "OFF" {
		input["SoftwareTokenMfaConfiguration"] = map[string]bool{"Enabled": true}
	}
	release, err := c.emulator.pools.read(ctx)
	if err != nil {
		return physical, err
	}
	defer release()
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
		return physical, provision.NewFault("GetUserPoolMfaConfig", "MfaConfiguration", "the user pool did not keep its MFA policy")
	}
	return physical, nil
}
