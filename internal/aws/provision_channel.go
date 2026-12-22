package aws

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"maps"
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
	channelCall   = 20 * time.Second // for one call to the queue

	channelWorkers  = 16   // requests that are served at the same time
	channelRequests = 1024 // requests whose answers are kept

	// channelHidden is how long the queue hides a message from other readers.
	// The reader renews it while it works, so a message whose process ended
	// comes back soon.
	channelHidden = 30 * time.Second

	answerCall    = 4 * time.Second  // for one attempt to send an answer
	answerReserve = 12 * time.Second // of a ServiceTimeout, for sending the answer
	answerLimit   = 4096             // CloudFormation's limit for an answer
	physicalLimit = 1024             // CloudFormation's limit for a physical ID
	reasonLimit   = 1024
	sqsMedia      = "application/x-amz-json-1.0"
	cognitoMedia  = "application/x-amz-json-1.1"
)

// provisionChannel receives custom resource requests from the emulator's
// CloudFormation: it publishes to a topic, and a queue holds the messages
// until this process answers each ResponseURL.
type provisionChannel struct {
	emulator *localEmulator
	roles    *emulatorRoleGrants
	ctx      context.Context
	stop     context.CancelFunc
	workers  sync.WaitGroup
	patience time.Duration // how long a new pool may stay unlisted
	deadline time.Duration // for the work of one request
	pause    time.Duration // the shortest time between a request and its answer
	hidden   time.Duration // see channelHidden

	opening gate
	copying gate // held while the files of a bucket deployment are in memory
	mu      sync.Mutex
	topics  map[string]string // region to topic ARN while a worker runs
	drains  map[string]bool   // regions whose queue drain looks for
	// requests holds the work of each request until its stack stops waiting.
	// The queue can deliver a message again, but its work runs once.
	requests map[[sha256.Size]byte]*channelWork
	active   map[string][]*channelWork // by resource, in the order of arrival
	logged   map[string]madeLogging    // by stack and logical ID
}

// channelWork is the work for one request.
type channelWork struct {
	sent, expiry time.Time
	stop         context.CancelFunc
	done         chan struct{}
	body         []byte // the answer, or nil if the simulator stopped before it
}

func newProvisionChannel(emulator *localEmulator) *provisionChannel {
	ctx, stop := context.WithCancel(context.Background())
	return &provisionChannel{emulator: emulator, ctx: ctx, stop: stop, patience: 10 * time.Second, deadline: deploymentDeadline, pause: answerPause, hidden: channelHidden,
		topics: map[string]string{}, drains: map[string]bool{}, requests: map[[sha256.Size]byte]*channelWork{}, active: map[string][]*channelWork{}, logged: map[string]madeLogging{}}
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
	if err := c.sqs(ctx, region, "SetQueueAttributes", map[string]any{"QueueUrl": queue.QueueUrl, "Attributes": map[string]string{"Policy": queuePolicy, "VisibilityTimeout": strconv.Itoa(int(channelHidden / time.Second))}}, nil); err != nil {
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
	if err := c.onlySubscriber(ctx, region, topic.ARN, queueARN); err != nil {
		return "", err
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
		c.serve(region, queue.QueueUrl)
	}()
	return topic.ARN, nil
}

// onlySubscriber refuses a topic that somebody subscribed to before it had its
// policy. That subscriber could read every request and answer it.
func (c *provisionChannel) onlySubscriber(ctx context.Context, region, topic, queue string) error {
	for token, seen := "", map[string]bool{}; ; {
		var page struct {
			Subscriptions []struct{ Protocol, Endpoint string } `xml:"ListSubscriptionsByTopicResult>Subscriptions>member"`
			Next          string                                `xml:"ListSubscriptionsByTopicResult>NextToken"`
		}
		form := url.Values{"Action": {"ListSubscriptionsByTopic"}, "Version": {snsVersion}, "TopicArn": {topic}}
		if token != "" {
			form.Set("NextToken", token)
		}
		data, status, err := c.emulator.query(ctx, region, "sns", form)
		if err != nil || status != http.StatusOK || xml.Unmarshal(data, &page) != nil {
			return errors.New("cannot read the subscriptions of the provisioning topic in the AWS Emulator")
		}
		for _, subscription := range page.Subscriptions {
			if subscription.Protocol != "sqs" || subscription.Endpoint != queue {
				return fmt.Errorf("the SNS topic %s has a subscription that TenkaCloud Simulator did not create. Delete it, then try again", provisionName)
			}
		}
		if page.Next == "" {
			return nil
		}
		if seen[page.Next] {
			return errors.New("the AWS Emulator lists the subscriptions of the provisioning topic without an end")
		}
		token, seen[page.Next] = page.Next, true
	}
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

// queuedMessage is a message of the queue with the time when it was sent.
type queuedMessage struct {
	Body, ReceiptHandle string
	Attributes          struct{ SentTimestamp string }
}

func (m queuedMessage) sent() time.Time {
	milliseconds, _ := strconv.ParseInt(m.Attributes.SentTimestamp, 10, 64)
	return time.UnixMilli(milliseconds)
}

// serve delivers the messages of a region. Requests of different resources do
// not wait for each other.
func (c *provisionChannel) serve(region, queue string) {
	places := make(chan struct{}, channelWorkers)
	for enter(c.ctx, places) == nil {
		var batch struct{ Messages []queuedMessage }
		err := c.sqs(c.ctx, region, "ReceiveMessage", map[string]any{"QueueUrl": queue, "MaxNumberOfMessages": 1, "WaitTimeSeconds": 5, "MessageSystemAttributeNames": []string{"SentTimestamp"}}, &batch)
		if err != nil || len(batch.Messages) == 0 {
			<-places
			if err != nil {
				select {
				case <-c.ctx.Done():
				case <-time.After(time.Second):
				}
			}
			continue
		}
		c.workers.Add(1)
		go func() {
			defer c.workers.Done()
			defer func() { <-places }()
			c.deliver(region, queue, batch.Messages[0])
		}()
	}
}

// deliver answers the request of one message and deletes the message.
func (c *provisionChannel) deliver(region, queue string, message queuedMessage) {
	finished := make(chan struct{})
	defer close(finished)
	c.workers.Add(1)
	go func() {
		defer c.workers.Done()
		for {
			select {
			case <-finished:
				return
			case <-c.ctx.Done():
				return
			case <-time.After(c.hidden / 3):
				_ = c.sqs(c.ctx, region, "ChangeMessageVisibility", map[string]any{"QueueUrl": queue, "ReceiptHandle": message.ReceiptHandle, "VisibilityTimeout": int(channelHidden / time.Second)}, nil)
			}
		}
	}()
	if c.answer(c.ctx, region, message.sent(), []byte(message.Body)) == nil {
		_ = c.sqs(c.ctx, region, "DeleteMessage", map[string]string{"QueueUrl": queue, "ReceiptHandle": message.ReceiptHandle}, nil)
	}
}

// customRequest is the CloudFormation custom resource request.
type customRequest struct {
	RequestType, ResponseURL, StackId, RequestId, ResourceType, LogicalResourceId, PhysicalResourceId string
	ResourceProperties, OldResourceProperties                                                         json.RawMessage

	sent time.Time // when CloudFormation sent it
}

// expiry is when the stack stops waiting for the answer.
func (r customRequest) expiry() time.Time { return r.sent.Add(r.timeout()) }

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

// errNoAnswer is a request whose IDs leave no room for any answer.
var errNoAnswer = errors.New("no answer fits the limit of CloudFormation")

// answer returns nil when the request needs no further delivery.
func (c *provisionChannel) answer(ctx context.Context, region string, sent time.Time, message []byte) error {
	received := time.Now()
	request := customRequest{sent: sent}
	if json.Unmarshal(message, &request) != nil || !strings.HasPrefix(request.StackId, "arn:aws:cloudformation:"+region+":") {
		return nil
	}
	target, err := url.Parse(request.ResponseURL)
	if err != nil || target.Scheme != "https" || target.Host != c.emulator.host || target.User != nil {
		return nil // Only the pinned emulator can receive an answer.
	}
	body, err := c.result(ctx, region, request, message)
	if errors.Is(err, errNoAnswer) {
		return nil
	} else if err != nil {
		return err
	}
	for wait := max(time.Until(received.Add(c.pause)), 0); ; {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		if c.send(ctx, request.ResponseURL, body) || time.Now().After(request.expiry()) {
			return nil
		}
		wait = min(max(2*wait, 200*time.Millisecond), 5*time.Second)
	}
}

// send reports whether the address took the answer or takes none any more.
func (c *provisionChannel) send(ctx context.Context, address string, body []byte) bool {
	ctx, cancel := context.WithTimeout(ctx, answerCall)
	defer cancel()
	put, err := http.NewRequestWithContext(ctx, http.MethodPut, address, bytes.NewReader(body))
	if err != nil {
		return true
	}
	accepted, err := c.emulator.transport.RoundTrip(put)
	if err != nil {
		return false
	}
	defer accepted.Body.Close()
	status := accepted.StatusCode
	return status/100 == 2 || status/100 == 4 && status != http.StatusRequestTimeout && status != http.StatusTooManyRequests
}

// result does the work of a request, or returns the answer from an earlier
// delivery of the same message.
func (c *provisionChannel) result(ctx context.Context, region string, request customRequest, message []byte) ([]byte, error) {
	// Sending the answer belongs to the time that the stack waits.
	left := time.Until(request.expiry())
	working, stop := context.WithTimeout(ctx, min(c.deadline, left-min(answerReserve, left/2)))
	defer stop()
	id, resource := sha256.Sum256(message), request.StackId+" "+request.LogicalResourceId
	work := &channelWork{sent: request.sent, expiry: request.expiry(), stop: stop, done: make(chan struct{})}
	c.mu.Lock()
	if known := c.requests[id]; known != nil {
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-known.done:
		}
		if known.body == nil {
			return nil, errors.New("the work of this request did not end")
		}
		return known.body, nil
	}
	before := slices.Clone(c.active[resource])
	c.keep(id, work)
	c.active[resource] = append(c.active[resource], work)
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if work.body == nil {
			delete(c.requests, id) // The next process does the work again.
		}
		c.active[resource] = slices.DeleteFunc(c.active[resource], func(other *channelWork) bool { return other == work })
		if len(c.active[resource]) == 0 {
			delete(c.active, resource)
		}
		close(work.done)
	}()
	// A stack that sends a new request has given up the ones before it.
	for _, other := range before {
		if other.sent.Before(work.sent) {
			other.stop()
		}
	}
	for _, other := range before {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-other.done:
		}
	}
	body, err := c.work(working, region, request)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	c.mu.Lock()
	work.body = body
	c.mu.Unlock()
	return body, err
}

// keep remembers a request. It forgets those whose stacks no longer wait, and
// the one with the least time left if there are too many. The caller holds mu.
func (c *provisionChannel) keep(id [sha256.Size]byte, work *channelWork) {
	now := time.Now()
	maps.DeleteFunc(c.requests, func(_ [sha256.Size]byte, known *channelWork) bool {
		return known.body != nil && now.After(known.expiry)
	})
	if len(c.requests) >= channelRequests {
		var oldest [sha256.Size]byte
		var first *channelWork
		for id, known := range c.requests {
			if known.body != nil && (first == nil || known.expiry.Before(first.expiry)) {
				oldest, first = id, known
			}
		}
		delete(c.requests, oldest)
	}
	c.requests[id] = work
}

func (c *provisionChannel) work(ctx context.Context, region string, request customRequest) ([]byte, error) {
	response := customResponse{Status: "SUCCESS", PhysicalResourceId: cmp.Or(request.PhysicalResourceId, request.LogicalResourceId), StackId: request.StackId, RequestId: request.RequestId, LogicalResourceId: request.LogicalResourceId}
	kept := response
	// The stack must be able to learn how the work ended.
	if envelope, err := kept.encode(); err != nil || len(request.PhysicalResourceId) > physicalLimit || len(envelope) > answerLimit-reasonLimit {
		return kept.refuse(provision.NewFault(answers, "", "the IDs of the request are longer than CloudFormation allows"))
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < c.pause {
		return kept.refuse(provision.NewFault(answers, "ServiceTimeout", "too little time is left for this change"))
	}
	physical, data, err := c.provision(ctx, region, request)
	if err == nil {
		response.PhysicalResourceId, response.Data = cmp.Or(physical, kept.PhysicalResourceId), data
		body, failed := response.encode()
		if failed != nil || len(body) <= answerLimit {
			return body, failed
		}
		err = provision.NewFault(answers, "Data", "the result is longer than the 4096 bytes that CloudFormation accepts")
	}
	// A change that failed leaves the stack with the resource it had.
	if request.PhysicalResourceId == "" {
		kept.PhysicalResourceId = cmp.Or(physical, kept.PhysicalResourceId)
	}
	return kept.refuse(err)
}

// encode writes an answer without the escapes that HTML would need.
func (r customResponse) encode() ([]byte, error) {
	var body bytes.Buffer
	encoder := json.NewEncoder(&body)
	encoder.SetEscapeHTML(false)
	err := encoder.Encode(r)
	return bytes.TrimSpace(body.Bytes()), err
}

// answers names the work of the channel in the text of a failure.
const answers = "CustomResource"

// refuse returns the answer for a failure. It shows only a provision.Fault. Any
// other error can hold a value of the request or a text of another service. The
// reason gets the room that the IDs leave.
func (r customResponse) refuse(err error) ([]byte, error) {
	fault := provision.NewFault(answers, "", "an unexpected error")
	errors.As(err, &fault)
	reason := fault.Error()
	r.Status, r.Data = "FAILED", nil
	for limit := reasonLimit; limit > 0; limit /= 2 {
		if len(reason) > limit {
			reason = strings.ToValidUTF8(reason[:limit], "")
		}
		r.Reason = "TenkaCloud Simulator: " + reason
		if body, err := r.encode(); err != nil || len(body) <= answerLimit {
			return body, err
		}
	}
	return nil, errNoAnswer
}

func (c *provisionChannel) provision(ctx context.Context, region string, request customRequest) (physical string, data map[string]any, err error) {
	switch {
	case !slices.Contains([]string{"Create", "Update", "Delete"}, request.RequestType):
		return "", nil, provision.NewFault(answers, "RequestType", "unknown request type")
	case request.RequestType != "Create" && request.PhysicalResourceId == "":
		return "", nil, provision.NewFault(answers, "PhysicalResourceId", "an update or a deletion needs a physical resource ID")
	case !provision.Sealed(request.ResourceProperties, provision.RequestSeal(c.emulator.secret, request.StackId, request.ResourceType, request.LogicalResourceId)):
		return "", nil, provision.NewFault(answers, "TenkaSeal", "the request does not come from a template that Tenka prepared for this stack")
	case request.ResourceType == provision.DeploymentType:
		return c.deployBucket(ctx, region, request)
	case request.ResourceType == provision.FunctionURLType:
		return c.functionURL(ctx, region, request)
	case request.ResourceType == provision.WebACLLoggingType:
		return c.webACLLogging(ctx, region, request)
	case request.ResourceType == provision.DomainType:
		return distributionDomain(request)
	case request.ResourceType != provision.MFAType && request.ResourceType != provision.TagsType:
		return "", nil, provision.NewFault(answers, "ResourceType", "unknown resource type")
	case request.ResourceType == provision.TagsType && request.RequestType == "Delete":
		return request.PhysicalResourceId, nil, c.untagTarget(ctx, region, request)
	case request.RequestType == "Delete":
		// The MFA policy ends with the pool. A pool that stays keeps it.
		return request.PhysicalResourceId, nil, nil
	case request.ResourceType == provision.TagsType:
		physical, err = c.tagTarget(ctx, region, request)
	default:
		physical, err = c.poolMFA(ctx, region, request)
	}
	return physical, nil, err
}

func (c *provisionChannel) poolMFA(ctx context.Context, region string, request customRequest) (string, error) {
	var policy struct{ UserPoolId, MfaConfiguration string }
	if json.Unmarshal(request.ResourceProperties, &policy) != nil {
		return "", provision.NewFault("SetUserPoolMfaConfig", "ResourceProperties", "invalid MFA policy")
	}
	if err := c.asks(ctx, region, request); err != nil {
		return "", about("SetUserPoolMfaConfig", "UserPoolId", err)
	}
	if err := c.owns(ctx, region, request.StackId, strings.TrimSuffix(request.LogicalResourceId, provision.MFASuffix), "AWS::Cognito::UserPool", policy.UserPoolId); err != nil {
		return "", about("SetUserPoolMfaConfig", "UserPoolId", err)
	}
	return c.applyPoolMFA(ctx, region, policy.UserPoolId, policy.MfaConfiguration, func() error {
		account := strings.Split(request.StackId, ":")[4]
		return c.allow(ctx, region, request, "cognito-idp:SetUserPoolMfaConfig", "UserPoolId", "arn:aws:cognito-idp:"+region+":"+account+":userpool/"+policy.UserPoolId, nil)
	})
}

// allow refuses what the stack itself may not do. CloudFormation works as the
// service role of the stack, or else in the name of the caller. If several
// callers are possible, each of them needs the permission. field names the
// property that the resource comes from, and stated has condition keys that only
// this action has.
func (c *provisionChannel) allow(ctx context.Context, region string, request customRequest, action, field provision.Word, resource string, stated map[string]string) error {
	return c.allowAll(ctx, region, request, field, stackAction{action, resource, stated})
}

// stackAction is an action on a resource that a stack needs a permission for.
type stackAction struct {
	name     provision.Word
	resource string
	stated   map[string]string
}

// allowAll is allow for several actions. The first one stands for all of them
// if nobody can be asked.
func (c *provisionChannel) allowAll(ctx context.Context, region string, request customRequest, field provision.Word, actions ...stackAction) error {
	action := actions[0].name
	permit := func(principal rolePrincipal, role provision.Word) error {
		for _, one := range actions {
			principal.stated = one.stated
			if err := c.emulator.permit(ctx, region, principal, role, one.name, field, one.resource); err != nil {
				return err
			}
		}
		return nil
	}
	var stack struct {
		Status string `xml:"DescribeStacksResult>Stacks>member>StackStatus"`
		Role   string `xml:"DescribeStacksResult>Stacks>member>RoleARN"`
	}
	if c.describe(ctx, region, "DescribeStacks", request.StackId, &stack) != nil || stack.Status == "" {
		return provision.NewFault(action, field, "the service role of the stack cannot be read")
	}
	if stack.Role != "" {
		return permit(rolePrincipal{arn: stack.Role, session: "AWSCloudFormation"}, "the service role of the stack")
	}
	keys, err := c.starters(ctx, region, request.StackId)
	if err != nil {
		return provision.NewFault(action, field, "the caller that changes the stack cannot be found")
	}
	const caller = "the role that changes the stack"
	for _, key := range keys {
		if key == c.emulator.key {
			continue // The operator may do everything.
		}
		grant, _ := c.roles.withKey(key, time.Now())
		parts := roleSessionID.FindStringSubmatch(grant.session)
		if parts == nil || grant.limited {
			return provision.NewFault(action, field, "the session that changes the stack cannot be evaluated. Give the stack a service role, or assume the role through the simulator without session policies, tags and MFA")
		}
		arn, err := c.emulator.roleWithID(ctx, region, parts[1])
		if err != nil {
			return provision.NewFault(action, field, caller+" cannot be found")
		}
		if err := permit(rolePrincipal{arn: arn, id: parts[1], session: parts[2], forwarded: true}, caller); err != nil {
			return err
		}
	}
	return nil
}

type stackResource struct {
	Logical  string `xml:"LogicalResourceId"`
	Physical string `xml:"PhysicalResourceId"`
	Type     string `xml:"ResourceType"`
	Status   string `xml:"ResourceStatus"`
}

// unproven says why a request may not change a resource.
type unproven provision.Word

func (u unproven) Error() string { return string(u) }

// errForeign is the answer for a resource that the stack does not have or does
// not change now. errMissing is a stack or a resource that CloudFormation does
// not know. errUnread means that nobody knows.
const (
	errForeign unproven = "it does not belong to a stack that is changing it"
	errMissing unproven = "it does not exist"
	errUnread  unproven = "it cannot be checked, because the AWS Emulator does not describe its stack"
)

// about makes the reason of a refusal public.
func about(operation, field provision.Word, err error) error {
	var reason unproven
	if errors.As(err, &reason) {
		return provision.NewFault(operation, field, provision.Word(reason))
	}
	return err
}

// owns waits for a stack to have a resource with this type and physical ID. The
// emulator starts a custom resource shortly before it lists the others.
func (c *provisionChannel) owns(ctx context.Context, region, stack, logical, kind, physical string) error {
	if physical == "" {
		return errForeign
	}
	return c.poll(ctx, func(ctx context.Context) error {
		resource, err := c.listed(ctx, region, stack, logical)
		if err == nil && (resource.Type != kind || resource.Physical != physical || strings.HasPrefix(resource.Status, "DELETE_")) {
			err = errForeign
		}
		return err
	})
}

// listed reads one resource of a stack. It returns none if the stack has none.
func (c *provisionChannel) listed(ctx context.Context, region, stack, logical string) (stackResource, error) {
	var answer struct {
		Resource stackResource `xml:"DescribeStackResourceResult>StackResourceDetail"`
	}
	err := c.describe(ctx, region, "DescribeStackResource", stack, &answer, "LogicalResourceId", logical)
	if errors.Is(err, errMissing) {
		return stackResource{}, nil
	} else if err == nil && answer.Resource.Type == "" {
		err = errUnread
	}
	return answer.Resource, err
}

// asks waits until the running operation of a stack is the one that sent a
// request. So a message that arrives again when its stack is at rest has no
// effect, and a late one cannot undo a rollback that has begun since. The
// resources of the stack do not suffice: a rollback removes them from the list,
// or leaves them complete, while it still changes them. The events of the
// resource do not either, because the AWS Emulator records them ahead of time
// and drops the older ones of a large stack, even while the operation runs.
// Each event that is left names the start of its operation.
func (c *provisionChannel) asks(ctx context.Context, region string, request customRequest) error {
	return c.poll(ctx, func(ctx context.Context) error {
		var stack struct {
			Status     string   `xml:"DescribeStacksResult>Stacks>member>StackStatus"`
			Operations []string `xml:"DescribeStacksResult>Stacks>member>LastOperations>member>OperationId"`
		}
		if err := c.describe(ctx, region, "DescribeStacks", request.StackId, &stack); err != nil || stack.Status == "" {
			return errUnread
		}
		if !strings.HasSuffix(stack.Status, "_IN_PROGRESS") {
			return errForeign
		}
		if len(stack.Operations) == 0 {
			return errUnread
		}
		running, start := stack.Operations[0], time.Time{}
		if err := c.events(ctx, region, request.StackId, running, func(event stackEvent) bool { start = event.Start; return false }); err != nil || start.IsZero() {
			return errUnread
		}
		// The queue counts whole milliseconds.
		if !start.Before(request.sent.Add(time.Millisecond)) {
			return errForeign
		}
		return nil
	})
}

// stackEvent is an event of a stack or of one of its resources. The events of
// an operation have the same kind, start and end. Without an end, it still runs.
type stackEvent struct {
	stackResource
	Operation string    `xml:"OperationId"`
	Kind      string    `xml:"OperationType"`
	Start     time.Time `xml:"StartTime"`
	End       time.Time `xml:"EndTime"`
}

// events reads the events of a stack, or those of one operation, the newest one
// first, until next wants no more.
func (c *provisionChannel) events(ctx context.Context, region, stack, operation string, next func(stackEvent) bool) error {
	for token, seen := "", map[string]bool{}; ; {
		var page struct {
			Events []stackEvent `xml:"DescribeEventsResult>OperationEvents>member"`
			Next   string       `xml:"DescribeEventsResult>NextToken"`
		}
		if c.describe(ctx, region, "DescribeEvents", stack, &page, "OperationId", operation, "NextToken", token) != nil {
			return errUnread
		}
		for _, event := range page.Events {
			if event.Operation == "" || operation != "" && event.Operation != operation || event.Start.IsZero() {
				return errUnread
			}
			if !next(event) {
				return nil
			}
		}
		if page.Next == "" {
			return nil
		}
		if seen[page.Next] {
			return errUnread // The pages have no end.
		}
		token, seen[page.Next] = page.Next, true
	}
}

// describe calls CloudFormation. A change set with an ARN needs no stack.
func (c *provisionChannel) describe(ctx context.Context, region, action, stack string, answer any, pairs ...string) error {
	query := url.Values{"Action": {action}, "Version": {"2010-05-15"}}
	pairs = append(pairs, "StackName", stack)
	for i := 0; i < len(pairs); i += 2 {
		if pairs[i+1] != "" {
			query.Set(pairs[i], pairs[i+1])
		}
	}
	data, status, err := c.emulator.query(ctx, region, "cloudformation", query)
	var failure struct {
		Code    string `xml:"Error>Code"`
		Message string `xml:"Error>Message"`
	}
	switch {
	case err != nil:
		return errUnread
	case status == http.StatusBadRequest && xml.Unmarshal(data, &failure) == nil && failure.Code == "ValidationError" && strings.Contains(failure.Message, "does not exist"):
		return errMissing
	case status != http.StatusOK || xml.Unmarshal(data, answer) != nil:
		return errUnread
	}
	return nil
}

// poll repeats an attempt until it succeeds. It returns the last failure after
// patience, which also bounds the attempt that still runs.
func (c *provisionChannel) poll(ctx context.Context, attempt func(context.Context) error) error {
	return pollFor(ctx, c.patience, attempt)
}

func pollFor(ctx context.Context, patience time.Duration, attempt func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, patience)
	defer cancel()
	for last := error(nil); ; {
		err := attempt(ctx)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil && last != nil {
			return last // The end of the wait cut this attempt off.
		}
		last = err
		select {
		case <-ctx.Done():
			return err
		case <-time.After(100 * time.Millisecond):
		}
	}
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

// applyPoolMFA gives a pool its MFA policy. It asks for permission only if the
// policy differs. So the rollback of a refused change needs none.
func (c *provisionChannel) applyPoolMFA(ctx context.Context, region, pool, mode string, allow func() error) (string, error) {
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
	applied := func() (bool, error) {
		var now struct {
			MfaConfiguration              string
			SoftwareTokenMfaConfiguration struct{ Enabled bool }
		}
		err := call("GetUserPoolMfaConfig", map[string]string{"UserPoolId": pool}, &now)
		return now.MfaConfiguration == mode && now.SoftwareTokenMfaConfiguration.Enabled == (mode != "OFF"), err
	}
	if done, err := applied(); done || err != nil {
		return physical, err
	}
	if err := allow(); err != nil {
		return physical, err
	}
	if err := call("SetUserPoolMfaConfig", input, nil); err != nil {
		return physical, err
	}
	done, err := applied()
	if err == nil && !done {
		err = provision.NewFault("GetUserPoolMfaConfig", "MfaConfiguration", "the user pool did not keep its MFA policy")
	}
	return physical, err
}
