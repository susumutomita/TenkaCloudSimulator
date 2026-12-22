package aws

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
)

const (
	lookupEvents = "com.amazonaws.cloudtrail.v20131101.CloudTrail_20131101.LookupEvents"
	// trailSlack covers the seconds to which CloudTrail rounds a time.
	trailSlack = 2 * time.Second
	// trailDelay is how much later a busy emulator can record a call.
	trailDelay = 30 * time.Second
	// trailSettle is how long a call can stay unrecorded after its operation
	// began, when an earlier call can be mistaken for it.
	trailSettle = 5 * time.Second
)

// stackCalls are the calls that start an operation of a stack.
var stackCalls = []string{"CreateStack", "UpdateStack", "DeleteStack", "ExecuteChangeSet", "RollbackStack", "ContinueUpdateRollback"}

// stackCall is what CloudTrail keeps of a CloudFormation call.
type stackCall struct {
	EventName, ErrorCode string
	UserIdentity         struct{ AccessKeyId string }
	RequestParameters    struct{ StackName, ChangeSetName string }
	ResponseElements     struct{ OperationId string }
}

// stackOperation is an operation in the events of a stack, with the first and
// the last status that the stack had in it.
type stackOperation struct {
	id          string
	start, end  time.Time
	first, last string
	crowded     bool // Another one of this kind ended just before it.
}

func (o stackOperation) deletes() bool { return o.first == "DELETE_IN_PROGRESS" }

// starter returns the access key that started the running operation of a stack.
// The emulator's own records decide, so it also holds for a call that did not
// pass this simulator and for a template of an earlier caller. CloudTrail in
// the emulator names the operator for every call, but keeps the right key.
func (c *provisionChannel) starter(ctx context.Context, region, stack string) (string, error) {
	operation, ok := c.running(ctx, region, stack)
	var keys []string
	begun := time.Now()
	if !ok || !c.poll(ctx, func() bool {
		found, exact, ok := c.starters(ctx, region, stack, operation)
		keys = found
		return ok && len(keys) != 0 && (exact || !operation.crowded || time.Since(begun) >= c.settle)
	}) || len(keys) != 1 {
		return "", errors.New("cannot find out who changes the stack")
	}
	return keys[0], nil
}

// running returns the newest operation of a stack that a call started.
// CloudFormation itself starts a rollback while the operation before it has
// not ended. That rollback belongs to the caller of the operation.
func (c *provisionChannel) running(ctx context.Context, region, stack string) (stackOperation, bool) {
	var found []stackOperation // the newest one first
	for token := ""; ; {
		var page struct {
			Events []struct {
				Operation string    `xml:"OperationId"`
				Time      time.Time `xml:"Timestamp"`
				Resource  string    `xml:"PhysicalResourceId"`
				Status    string    `xml:"ResourceStatus"`
			} `xml:"DescribeStackEventsResult>StackEvents>member"`
			Next string `xml:"DescribeStackEventsResult>NextToken"`
		}
		if !c.describe(ctx, region, "DescribeStackEvents", stack, &page, "NextToken", token) {
			return stackOperation{}, false
		}
		for _, event := range page.Events {
			at := slices.IndexFunc(found, func(operation stackOperation) bool { return operation.id == event.Operation })
			if at < 0 {
				at, found = len(found), append(found, stackOperation{id: event.Operation, end: event.Time})
			}
			operation := &found[at]
			operation.start = event.Time
			if event.Resource != stack {
				continue
			}
			if operation.first = event.Status; operation.last == "" {
				operation.last = event.Status
			}
			if at == 0 {
				continue
			}
			if !strings.HasSuffix(found[0].first, "ROLLBACK_IN_PROGRESS") || !strings.HasSuffix(operation.last, "_IN_PROGRESS") {
				found[0].crowded = operation.last != "REVIEW_IN_PROGRESS" && strings.HasPrefix(operation.last, "DELETE_") == found[0].deletes() && found[0].start.Sub(operation.end) < trailSlack
				return found[0], found[0].id != ""
			}
			found = found[at:]
		}
		if page.Next == "" || page.Next == token {
			if len(found) != 1 || found[0].id == "" {
				return stackOperation{}, false
			}
			return found[0], true
		}
		token = page.Next
	}
}

// starters returns the access keys of the calls that can have started an
// operation. CloudTrail relates most calls to their operation. If it relates
// none, a call counts that names the stack and came at the time of the start.
// Such a result is not exact.
func (c *provisionChannel) starters(ctx context.Context, region, stack string, operation stackOperation) (keys []string, exact, ok bool) {
	input := map[string]any{"StartTime": operation.start.Add(-trailSlack).Unix(), "EndTime": operation.start.Add(trailDelay).Unix(),
		"LookupAttributes": []any{map[string]string{"AttributeKey": "EventSource", "AttributeValue": "cloudformation.amazonaws.com"}}}
	for {
		var page struct {
			Events    []struct{ CloudTrailEvent string }
			NextToken string
		}
		if err := c.emulator.jsonCall(ctx, region, "cloudtrail", cognitoMedia, lookupEvents, input, &page); err != nil {
			return nil, false, false
		}
		for _, event := range page.Events {
			var call stackCall
			if json.Unmarshal([]byte(event.CloudTrailEvent), &call) != nil {
				return nil, false, false
			}
			if call.ErrorCode != "" || !slices.Contains(stackCalls, call.EventName) {
				continue
			}
			key := call.UserIdentity.AccessKeyId
			if id := call.ResponseElements.OperationId; id == operation.id {
				return []string{key}, true, true
			} else if id != "" || (call.EventName == "DeleteStack") != operation.deletes() {
				continue
			}
			named, ok := c.names(ctx, region, stack, call)
			if !ok {
				return nil, false, false
			}
			if named && !slices.Contains(keys, key) {
				keys = append(keys, key)
			}
		}
		if page.NextToken == "" || page.NextToken == input["NextToken"] {
			return keys, false, true
		}
		input["NextToken"] = page.NextToken
	}
}

// names reports whether a call names a stack. The ARN of a change set does not
// show its stack.
func (c *provisionChannel) names(ctx context.Context, region, stack string, call stackCall) (named, ok bool) {
	name := call.RequestParameters.StackName
	if name == "" && strings.HasPrefix(call.RequestParameters.ChangeSetName, "arn:") {
		var set struct {
			Stack string `xml:"DescribeChangeSetResult>StackId"`
		}
		if !c.describe(ctx, region, "DescribeChangeSet", "", &set, "ChangeSetName", call.RequestParameters.ChangeSetName) {
			return false, false
		}
		name = set.Stack
	}
	return name == stack || name == strings.Split(stack, "/")[1], true
}
