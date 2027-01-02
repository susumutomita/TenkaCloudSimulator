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

	answerCall    = 4 * time.Second        // for one attempt to send an answer
	answerRetry   = 200 * time.Millisecond // before the second attempt
	answerReserve = 12 * time.Second       // of a ServiceTimeout, for sending the answer
	answerLimit   = 4096                   // CloudFormation's limit for an answer
	physicalLimit = 1024                   // CloudFormation's limit for a physical ID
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
	naming   distributionNaming
	owned    functionServer // for pipelines, or nil
	notices  *PipelineNotices
	ctx      context.Context
	stop     context.CancelFunc
	workers  sync.WaitGroup
	patience time.Duration // for an answer that the emulator can still change
	deadline time.Duration // for the work of one request
	pause    time.Duration // between a request and its answer, see answerPause
	hidden   time.Duration // see channelHidden

	opening gate
	copying gate // held while the files of a bucket deployment are in memory
	mu      sync.Mutex
	serving map[string]bool // regions with a worker
	looked  map[string]bool // regions whose queue drain has looked for, or still does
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
	deleted      bool   // The queue does not hold the message any more.
}

// ended waits for the end of the work. It reports false if ctx ends before.
func (w *channelWork) ended(ctx context.Context) bool {
	select {
	case <-w.done:
		return true
	case <-ctx.Done():
	}
	select {
	case <-w.done:
		return true
	default:
		return false
	}
}

func newProvisionChannel(emulator *localEmulator) *provisionChannel {
	ctx, stop := context.WithCancel(context.Background())
	return &provisionChannel{emulator: emulator, ctx: ctx, stop: stop, patience: 10 * time.Second, deadline: deploymentDeadline, pause: answerPause, hidden: channelHidden,
		serving: map[string]bool{}, looked: map[string]bool{}, requests: map[[sha256.Size]byte]*channelWork{}, active: map[string][]*channelWork{}, logged: map[string]madeLogging{}}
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
		return emulatorFailure{operation, failure.Type[strings.LastIndexByte(failure.Type, '#')+1:], failure.Message + failure.Upper, status}
	}
	if output == nil {
		return nil
	}
	return publicly(unanswered(provision.Word(operation), "", status), json.Unmarshal(data, output))
}

// emulatorFailure is an error that the AWS Emulator reported for one call.
type emulatorFailure struct {
	operation, code, message string
	status                   int
}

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

// expect gets ready for the requests that a call to CloudFormation can cause.
// It is the last step before the call. A call that Tenka refuses needs no queue,
// and a stack waits for its resources even if the answer to the call gets lost.
// template is the one that the call brings.
func (c *provisionChannel) expect(ctx context.Context, region string, form url.Values, template []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	action := form.Get("Action")
	needed := provision.AsksTenka(template)
	switch action {
	case "CreateStack":
	case "UpdateStack", "DeleteStack", "RollbackStack", "CancelUpdateStack", "ContinueUpdateRollback", "ExecuteChangeSet":
		affected, err := c.affected(ctx, region, form)
		if err != nil {
			return err
		}
		needed = needed || affected
	default:
		if strings.HasPrefix(action, "Describe") || strings.HasPrefix(action, "List") {
			c.drain(region)
		}
		return nil
	}
	if !needed {
		return nil
	}
	return c.open(ctx, region)
}

// affected reports whether the change of a stack that exists can cause a request:
// for a resource that the stack has now, or that the change set brings. The
// templates name every resource only while the stack is at rest. An update that has
// failed or still runs can have left one that is in no template and in no list.
// So in any other state the answer is yes, also for a stack without such a resource.
func (c *provisionChannel) affected(ctx context.Context, region string, form url.Values) (bool, error) {
	stack, change := form.Get("StackName"), form.Get("ChangeSetName")
	if stack == "" && change != "" {
		// The ARN of a change set does not name the stack.
		var answer struct {
			Stack string `xml:"DescribeChangeSetResult>StackId"`
		}
		if err := c.describe(ctx, region, "DescribeChangeSet", "", &answer, "ChangeSetName", change); errors.Is(err, errMissing) {
			return false, nil
		} else if err != nil || answer.Stack == "" {
			return false, errors.New("cannot read the stack of the change set in the AWS Emulator")
		}
		stack = answer.Stack
	}
	var state struct {
		Status string `xml:"DescribeStacksResult>Stacks>member>StackStatus"`
	}
	if err := c.describe(ctx, region, "DescribeStacks", stack, &state); errors.Is(err, errMissing) {
		return false, nil
	} else if err != nil || state.Status == "" {
		return false, errors.New("cannot read the status of the stack in the AWS Emulator")
	}
	if !strings.HasSuffix(state.Status, "_COMPLETE") && state.Status != stackInReview {
		return true, nil
	}
	for _, change := range slices.Compact([]string{"", change}) {
		// This stage exists even if the emulator cannot process the template.
		question := cfnFields("GetTemplate", stack)
		question.Set("TemplateStage", "Original")
		if change != "" {
			question.Set("ChangeSetName", change)
		}
		template, err := c.emulator.presentTemplate(ctx, region, question)
		if err != nil || provision.AsksTenka(template) {
			return err == nil, err
		}
	}
	return false, nil
}

// resume restarts the worker for a region that already has a queue. Without one,
// no request waits there for this simulator.
func (c *provisionChannel) resume(ctx context.Context, region string) error {
	var queue struct{ QueueUrl string }
	err := c.sqs(ctx, region, "GetQueueUrl", map[string]string{"QueueName": provisionName}, &queue)
	var refused emulatorFailure
	switch {
	case errors.As(err, &refused) && refused.code == "QueueDoesNotExist":
		return nil
	case err != nil:
		return err
	case !strings.HasSuffix(queue.QueueUrl, "/"+provisionName):
		return errors.New("cannot look for the provisioning queue in the AWS Emulator")
	}
	return c.open(ctx, region)
}

// drain resumes the worker of a region in the background when a client first
// asks about stacks there. One of them can have begun to change before this
// process started, even if the policy now gives no type to Tenka. Its messages
// wait in the queue.
func (c *provisionChannel) drain(region string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() != nil || c.looked[region] || c.serving[region] {
		return
	}
	c.looked[region] = true
	c.workers.Add(1)
	go func() {
		defer c.workers.Done()
		for wait := time.Second; c.resume(c.ctx, region) != nil && c.ctx.Err() == nil; wait = min(2*wait, 30*time.Second) {
			select {
			case <-c.ctx.Done():
			case <-time.After(wait):
			}
		}
	}()
}

// open creates or finds the topic, queue and subscription, and starts the
// region's worker if it does not run yet. Every step is idempotent, and each
// change repeats them all: somebody can have deleted a part since the last one.
func (c *provisionChannel) open(ctx context.Context, region string) error {
	release, err := c.opening.write(ctx)
	if err != nil {
		return err
	}
	defer release()
	failed := errors.New("cannot prepare the provisioning queue in the AWS Emulator")
	data, status, err := c.emulator.query(ctx, region, "sns", url.Values{"Action": {"CreateTopic"}, "Version": {snsVersion}, "Name": {provisionName}})
	var topic struct {
		ARN string `xml:"CreateTopicResult>TopicArn"`
	}
	if err != nil || status != http.StatusOK || xml.Unmarshal(data, &topic) != nil || !strings.HasSuffix(topic.ARN, ":"+provisionName) {
		return failed
	}
	queueARN := strings.Replace(topic.ARN, ":sns:", ":sqs:", 1)
	operator, err := c.emulator.operator(ctx, region)
	if err != nil {
		return err
	}
	topicPolicy, queuePolicy := provisionPolicies(topic.ARN, queueARN, operator)
	var queue struct{ QueueUrl string }
	if err := c.sqs(ctx, region, "CreateQueue", map[string]string{"QueueName": provisionName}, &queue); err != nil || queue.QueueUrl == "" {
		return failed
	}
	if err := c.sqs(ctx, region, "SetQueueAttributes", map[string]any{"QueueUrl": queue.QueueUrl, "Attributes": map[string]string{"Policy": queuePolicy, "VisibilityTimeout": strconv.Itoa(int(channelHidden / time.Second))}}, nil); err != nil {
		return failed
	}
	if _, status, err = c.emulator.query(ctx, region, "sns", url.Values{"Action": {"SetTopicAttributes"}, "Version": {snsVersion}, "TopicArn": {topic.ARN}, "AttributeName": {"Policy"}, "AttributeValue": {topicPolicy}}); err != nil || status != http.StatusOK {
		return failed
	}
	_, status, err = c.emulator.query(ctx, region, "sns", url.Values{"Action": {"Subscribe"}, "Version": {snsVersion}, "TopicArn": {topic.ARN}, "Protocol": {"sqs"}, "Endpoint": {queueARN},
		"Attributes.entry.1.key": {"RawMessageDelivery"}, "Attributes.entry.1.value": {"true"}})
	if err != nil || status != http.StatusOK {
		return failed
	}
	if err := c.delivers(ctx, region, topic.ARN, queueARN); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() != nil {
		return c.ctx.Err() // close waits only for the workers it knows.
	}
	if c.serving[region] {
		return nil
	}
	c.serving[region] = true
	c.workers.Add(1)
	go func() {
		defer c.workers.Done()
		c.serve(region, queue.QueueUrl)
	}()
	return nil
}

// errSubscriber is a subscription that this simulator did not create.
var errSubscriber = fmt.Errorf("the SNS topic %s has a subscription that TenkaCloud Simulator did not create. Delete it, then try again", provisionName)

// delivers returns nil if every message of the topic reaches the queue as it was
// sent, and reaches nobody else. The emulator may list a new subscription late.
func (c *provisionChannel) delivers(ctx context.Context, region, topic, queue string) error {
	var refused error
	err := c.poll(ctx, func(ctx context.Context) error {
		subscription, err := c.onlySubscription(ctx, region, topic, queue)
		if errors.Is(err, errSubscriber) {
			refused = err
			return nil // Another attempt would find it again.
		} else if err != nil {
			return err
		}
		var answer struct {
			Attributes []struct {
				Key   string `xml:"key"`
				Value string `xml:"value"`
			} `xml:"GetSubscriptionAttributesResult>Attributes>entry"`
		}
		data, status, err := c.emulator.query(ctx, region, "sns", url.Values{"Action": {"GetSubscriptionAttributes"}, "Version": {snsVersion}, "SubscriptionArn": {subscription}})
		if err != nil || status != http.StatusOK || xml.Unmarshal(data, &answer) != nil {
			return errors.New("cannot read the subscription of the provisioning queue in the AWS Emulator")
		}
		attributes := map[string]string{}
		for _, attribute := range answer.Attributes {
			attributes[attribute.Key] = attribute.Value
		}
		filter, filtered := attributes["FilterPolicy"]
		switch {
		case attributes["RawMessageDelivery"] != "true":
			return fmt.Errorf("the subscription of the SQS queue %s does not have raw message delivery. Delete it, then try again", provisionName)
		case filtered && filter != "{}":
			return fmt.Errorf("the subscription of the SQS queue %s has a filter policy, which can hold requests back. Delete it, then try again", provisionName)
		}
		return nil
	})
	return cmp.Or(refused, err)
}

// onlySubscription returns the ARN of the queue's subscription. It refuses a
// topic that somebody subscribed to before it had its policy. That subscriber
// could read every request and answer it.
func (c *provisionChannel) onlySubscription(ctx context.Context, region, topic, queue string) (string, error) {
	own := ""
	for token, seen := "", map[string]bool{}; ; {
		var page struct {
			Result *struct {
				Subscriptions []struct{ Protocol, Endpoint, SubscriptionArn string } `xml:"Subscriptions>member"`
				NextToken     string
			} `xml:"ListSubscriptionsByTopicResult"`
		}
		form := url.Values{"Action": {"ListSubscriptionsByTopic"}, "Version": {snsVersion}, "TopicArn": {topic}}
		if token != "" {
			form.Set("NextToken", token)
		}
		data, status, err := c.emulator.query(ctx, region, "sns", form)
		if err != nil || status != http.StatusOK || xml.Unmarshal(data, &page) != nil || page.Result == nil {
			return "", errors.New("cannot read the subscriptions of the provisioning topic in the AWS Emulator")
		}
		for _, subscription := range page.Result.Subscriptions {
			if subscription.Protocol != "sqs" || subscription.Endpoint != queue {
				return "", errSubscriber
			}
			// An unconfirmed subscription has a text in place of an ARN.
			if strings.HasPrefix(subscription.SubscriptionArn, topic+":") {
				own = subscription.SubscriptionArn
			}
		}
		next := page.Result.NextToken
		if next == "" && own == "" {
			return "", errors.New("the AWS Emulator lists no subscription of the provisioning queue")
		} else if next == "" {
			return own, nil
		}
		if seen[next] {
			return "", errors.New("the AWS Emulator lists the subscriptions of the provisioning topic without an end")
		}
		token, seen[next] = next, true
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
	Attributes          struct{ SenderId, SentTimestamp, ApproximateFirstReceiveTimestamp string }
}

func (m queuedMessage) sent() time.Time { return queueTime(m.Attributes.SentTimestamp) }

// waited returns the time that a message was in the queue. Both ends of it are
// times of the emulator, whose clock can differ from the one of this process. If
// it does not tell when somebody first received the message, this is zero.
func (m queuedMessage) waited() time.Duration {
	return max(0, queueTime(m.Attributes.ApproximateFirstReceiveTimestamp).Sub(m.sent()))
}

func queueTime(text string) time.Time {
	milliseconds, _ := strconv.ParseInt(text, 10, 64)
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
	if c.answer(c.ctx, region, message.sent(), []byte(message.Body)) != nil {
		return
	}
	err := c.sqs(c.ctx, region, "DeleteMessage", map[string]string{"QueueUrl": queue, "ReceiptHandle": message.ReceiptHandle}, nil)
	c.mu.Lock()
	defer c.mu.Unlock()
	if work := c.requests[sha256.Sum256([]byte(message.Body))]; work != nil {
		work.deleted = err == nil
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

// errNoAnswer is a request that gets no answer: its IDs leave no room for one,
// or its stack stopped waiting while another copy was at work.
var errNoAnswer = errors.New("the request gets no answer")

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
	// Each pause and each attempt takes at most half of the time that is left, so
	// there is always time for another attempt. A request that arrives too late
	// gets one attempt: the clock of the emulator can be wrong.
	expiry := request.expiry()
	late := !received.Before(expiry)
	within := func(limit time.Duration) time.Duration {
		if late {
			return limit
		}
		return min(limit, time.Until(expiry)/2)
	}
	for wait, next := time.Until(received.Add(c.pause)), answerRetry; ; wait, next = next, min(2*next, 5*time.Second) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(within(wait)):
		}
		if c.send(ctx, request.ResponseURL, body, within(answerCall)) || !time.Now().Before(expiry) {
			return nil
		}
	}
}

// send reports whether the address took the answer or takes none any more.
func (c *provisionChannel) send(ctx context.Context, address string, body []byte, limit time.Duration) bool {
	ctx, cancel := context.WithTimeout(ctx, limit)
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
	if err := c.check(request); err != nil {
		return request.success(request.PhysicalResourceId, nil).refuse(err)
	}
	// The stack waits until expiry. That time includes the wait for an earlier
	// request, the work and the sending of the answer.
	expiry := request.expiry()
	left := time.Until(expiry)
	working, stop := context.WithTimeout(ctx, min(c.deadline, left-min(answerReserve, left/2)))
	defer stop()
	id, resource := sha256.Sum256(message), request.StackId+" "+request.LogicalResourceId
	work := &channelWork{sent: request.sent, expiry: expiry, stop: stop, done: make(chan struct{})}
	c.mu.Lock()
	if known := c.requests[id]; known != nil {
		c.mu.Unlock()
		waiting, end := context.WithDeadline(ctx, expiry)
		defer end()
		if !known.ended(waiting) {
			return nil, cmp.Or(ctx.Err(), errNoAnswer)
		}
		if known.body == nil {
			return nil, errors.New("the work of this request did not end")
		}
		return known.body, nil
	}
	if !c.keep(id, work) {
		c.mu.Unlock()
		return nil, errors.New("there is no room for another answer")
	}
	before := slices.Clone(c.active[resource])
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
		other.ended(working) // If no time is left, work refuses the request.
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

// keep remembers a request and reports whether there is room for it. It forgets
// the requests whose stacks no longer wait. If there are still too many, it
// forgets the one with the least time left whose message is deleted. The queue
// can deliver any other message again. The caller holds mu.
func (c *provisionChannel) keep(id [sha256.Size]byte, work *channelWork) bool {
	now := time.Now()
	maps.DeleteFunc(c.requests, func(_ [sha256.Size]byte, known *channelWork) bool {
		return known.body != nil && now.After(known.expiry)
	})
	if len(c.requests) >= channelRequests {
		var oldest [sha256.Size]byte
		var first *channelWork
		for id, known := range c.requests {
			if known.deleted && (first == nil || known.expiry.Before(first.expiry)) {
				oldest, first = id, known
			}
		}
		if first == nil {
			return false
		}
		delete(c.requests, oldest)
	}
	c.requests[id] = work
	return true
}

// check returns why a request gets no work. Such a request must not end the work
// for another one of the same resource, so this comes before everything else.
func (c *provisionChannel) check(request customRequest) error {
	// The stack must be able to learn how the work ended.
	if envelope, err := request.success(request.PhysicalResourceId, nil).encode(); err != nil || len(request.PhysicalResourceId) > physicalLimit || len(envelope) > answerLimit-reasonLimit {
		return provision.NewFault(answers, "", "the IDs of the request are longer than CloudFormation allows")
	}
	switch {
	case !slices.Contains([]string{"Create", "Update", "Delete"}, request.RequestType):
		return provision.NewFault(answers, "RequestType", "unknown request type")
	case request.RequestType != "Create" && request.PhysicalResourceId == "":
		return provision.NewFault(answers, "PhysicalResourceId", "an update or a deletion needs a physical resource ID")
	case !provision.Sealed(request.ResourceProperties, provision.RequestSeal(c.emulator.secret, request.StackId, request.ResourceType, request.LogicalResourceId)):
		return provision.NewFault(answers, "TenkaSeal", "the request does not come from a template that Tenka prepared for this stack")
	case !slices.Contains([]string{provision.DeploymentType, provision.MFAType, provision.TagsType,
		provision.FunctionURLType, provision.MethodType, provision.WebACLLoggingType, provision.WebACLSettingsType, provision.DomainType, provision.WAFIDType, provision.PipelineType, provision.NotificationRuleType,
		provision.TableIndexesType, provision.MethodResponsesType}, request.ResourceType):
		return provision.NewFault(answers, "ResourceType", "unknown resource type")
	}
	return nil
}

func (c *provisionChannel) work(ctx context.Context, region string, request customRequest) ([]byte, error) {
	kept := request.success(request.PhysicalResourceId, nil)
	if ctx.Err() != nil {
		return kept.refuse(provision.NewFault(answers, "ServiceTimeout", "too little time is left for this change"))
	}
	physical, data, err := c.provision(ctx, region, request)
	if err == nil {
		var body []byte
		if body, err = request.success(cmp.Or(physical, kept.PhysicalResourceId), data).fit(); err == nil {
			return body, nil
		}
	}
	// A change that failed leaves the stack with the resource it had.
	if request.PhysicalResourceId == "" {
		kept.PhysicalResourceId = cmp.Or(physical, kept.PhysicalResourceId)
	}
	return kept.refuse(err)
}

// success returns the answer for a resource. One without a physical ID gets its
// logical ID.
func (r customRequest) success(physical string, data map[string]any) customResponse {
	return customResponse{Status: "SUCCESS", PhysicalResourceId: cmp.Or(physical, r.LogicalResourceId), StackId: r.StackId, RequestId: r.RequestId, LogicalResourceId: r.LogicalResourceId, Data: data}
}

// fit returns an answer that CloudFormation accepts.
func (r customResponse) fit() ([]byte, error) {
	body, err := r.encode()
	if err == nil && len(body) > answerLimit {
		err = provision.NewFault(answers, "Data", "the result is longer than the 4096 bytes that CloudFormation accepts")
	}
	return body, err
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
	case request.ResourceType == provision.DeploymentType && request.RequestType == "Delete" && !strings.HasPrefix(request.PhysicalResourceId, writtenPrefix):
		// Its properties can be invalid.
		request.keepsFiles("its creation failed")
		return request.PhysicalResourceId, nil, nil
	case request.ResourceType == provision.DeploymentType:
		return c.deployBucket(ctx, region, request)
	case request.ResourceType == provision.MethodType:
		return c.gatewayMethod(ctx, region, request)
	case request.ResourceType == provision.FunctionURLType:
		return c.functionURL(ctx, region, request)
	case request.ResourceType == provision.WebACLLoggingType:
		return c.webACLLogging(ctx, region, request)
	case request.ResourceType == provision.PipelineType:
		return c.pipeline(ctx, region, request)
	case request.ResourceType == provision.NotificationRuleType:
		return c.notificationRule(ctx, region, request)
	case request.ResourceType == provision.WebACLSettingsType:
		return request.PhysicalResourceId, nil, c.webACLSettings(ctx, region, request)
	case request.ResourceType == provision.TableIndexesType:
		return request.PhysicalResourceId, nil, c.tableIndexes(ctx, region, request)
	case request.ResourceType == provision.MethodResponsesType:
		return request.PhysicalResourceId, nil, c.methodResponses(ctx, region, request)
	case request.ResourceType == provision.DomainType:
		return c.distributionDomain(ctx, request)
	case request.ResourceType == provision.WAFIDType:
		return wafID(request)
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
	if _, _, err := c.asks(ctx, region, request); err != nil {
		return "", about("SetUserPoolMfaConfig", "UserPoolId", err)
	}
	if err := c.owns(ctx, region, request, strings.TrimSuffix(request.LogicalResourceId, provision.MFASuffix), "AWS::Cognito::UserPool", policy.UserPoolId); err != nil {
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

// owns waits for the stack of a request to have a resource with this type and physical
// ID. The emulator starts a custom resource first. It lists the other resources only
// after it has created all that need no answer of a custom resource, one table after
// another. So another answer is final only if the operation is over.
func (c *provisionChannel) owns(ctx context.Context, region string, request customRequest, logical, kind, physical string) error {
	if physical == "" {
		return errForeign
	}
	for {
		err := c.poll(ctx, func(ctx context.Context) error {
			resource, err := c.listed(ctx, region, request.StackId, logical)
			if err == nil && (resource.Type != kind || resource.Physical != physical || strings.HasPrefix(resource.Status, "DELETE_")) {
				err = errForeign
			}
			return err
		})
		if !errors.Is(err, errForeign) {
			return err
		}
		if _, _, over := c.asks(ctx, region, request); over != nil {
			return err
		}
	}
}

// listed reads one resource of a stack. It returns none if the stack has none. A
// resource needs a type, a status and, unless it ends, a physical ID.
func (c *provisionChannel) listed(ctx context.Context, region, stack, logical string) (stackResource, error) {
	var answer struct {
		Resource stackResource `xml:"DescribeStackResourceResult>StackResourceDetail"`
	}
	err := c.describe(ctx, region, "DescribeStackResource", stack, &answer, "LogicalResourceId", logical)
	if errors.Is(err, errMissing) {
		return stackResource{}, nil
	}
	found := answer.Resource
	if err == nil && (found.Type == "" || found.Status == "" || found.Physical == "" && !strings.HasPrefix(found.Status, "DELETE_")) {
		err = errUnread
	}
	return found, err
}

// asks waits until the running operation of a stack is the one that sent a
// request. So a message that arrives again when its stack is at rest has no
// effect, and a late one cannot undo a rollback that has begun since. The
// resources of the stack do not suffice: a rollback removes them from the list,
// or leaves them complete, while it still changes them. The events of the
// resource do not either, because the AWS Emulator records them ahead of time
// and drops the older ones of a large stack, even while the operation runs.
// Each event that is left names the start of its operation. asks returns the
// status of the stack and that start.
func (c *provisionChannel) asks(ctx context.Context, region string, request customRequest) (status string, start time.Time, err error) {
	err = c.poll(ctx, func(ctx context.Context) error {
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
		running, began := stack.Operations[0], time.Time{}
		if err := c.events(ctx, region, request.StackId, running, func(event stackEvent) bool { began = event.Start; return false }); err != nil || began.IsZero() {
			return errUnread
		}
		// The queue counts whole milliseconds.
		if !began.Before(request.sent.Add(time.Millisecond)) {
			return errForeign
		}
		status, start = stack.Status, began
		return nil
	})
	return status, start, err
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
	query := cfnFields(action, stack)
	if stack == "" {
		query.Del("StackName")
	}
	for i := 0; i < len(pairs); i += 2 {
		if pairs[i+1] != "" {
			query.Set(pairs[i], pairs[i+1])
		}
	}
	data, status, err := c.emulator.query(ctx, region, "cloudformation", query)
	switch {
	case err != nil:
		return errUnread
	case unknownToStacks(query, status, data):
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

// applyPoolMFA gives a pool its MFA policy. It asks for permission only if the
// policy differs. So the rollback of a refused change needs none.
func (c *provisionChannel) applyPoolMFA(ctx context.Context, region, pool, mode string, allow func() error) (string, error) {
	if poolRegion(pool) != region || mode != "ON" && mode != "OPTIONAL" && mode != "OFF" {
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
