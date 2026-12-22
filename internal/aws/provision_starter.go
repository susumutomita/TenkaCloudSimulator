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
	start       time.Time
	first, last string
}

func (o stackOperation) deletes() bool { return o.first == "DELETE_IN_PROGRESS" }

// starter returns the access key that started the running operation of a stack.
// The emulator's own records decide, so it also holds for a call that did not
// pass this simulator and for a template of an earlier caller. CloudTrail in
// the emulator names the operator for every call, but keeps the right key.
func (c *provisionChannel) starter(ctx context.Context, region, stack string) (key string, err error) {
	unknown := errors.New("cannot find out who changes the stack")
	operation, before, err := c.running(ctx, region, stack)
	if err != nil {
		return "", unknown
	}
	err = c.poll(ctx, func(ctx context.Context) error {
		if key = c.caller(ctx, region, stack, operation, before); key == "" {
			return unknown
		}
		return nil
	})
	return key, err
}

// running returns the newest operation of a stack that a call started, and the
// earlier ones whose calls can be mistaken for that call.
func (c *provisionChannel) running(ctx context.Context, region, stack string) (operation stackOperation, before []stackOperation, err error) {
	var found []stackOperation // the newest one first
	complete := false
	err = c.events(ctx, region, stack, func(event stackEvent) bool {
		at := slices.IndexFunc(found, func(operation stackOperation) bool { return operation.id == event.Operation })
		if at < 0 {
			at, found = len(found), append(found, stackOperation{id: event.Operation})
		}
		found[at].start = event.Time
		if event.Physical != stack {
			return true
		}
		if found[at].first = event.Status; found[at].last == "" {
			found[at].last = event.Status
		}
		operation, before, complete = called(found)
		return !complete
	})
	if err != nil {
		return stackOperation{}, nil, err
	}
	if !complete {
		// These are all events. A stack without one has no operation.
		if operation, before, _ = called(found); operation.id == "" || slices.ContainsFunc(found, func(o stackOperation) bool { return o.last == "" }) {
			return stackOperation{}, nil, errUnread
		}
	}
	return operation, before, nil
}

// called returns the newest operation that a call started, and the ones of the
// same kind before it, as long as the record of each call can come after the
// start of the next one. It is complete if older events change nothing.
func called(found []stackOperation) (operation stackOperation, before []stackOperation, complete bool) {
	var next stackOperation
	for i, one := range found {
		if one.last == "" {
			return operation, before, false
		}
		// CloudFormation itself starts a rollback while the operation before it
		// has not ended. That rollback belongs to the caller of the operation.
		if i+1 < len(found) && strings.HasSuffix(one.first, "ROLLBACK_IN_PROGRESS") && strings.HasSuffix(found[i+1].last, "_IN_PROGRESS") {
			continue
		}
		if operation.id == "" {
			operation, next = one, one
			continue
		}
		if one.start.Before(next.start.Add(-trailSlack - trailDelay)) {
			return operation, before, true
		}
		if one.deletes() == operation.deletes() && one.first != "REVIEW_IN_PROGRESS" {
			before, next = append(before, one), one
		}
	}
	return operation, before, false
}

// caller returns the access key of the call that started an operation, or
// nothing if the records do not tell. CloudTrail relates most calls to their
// operation. The others name only the stack. Such a call counts when every
// operation that it can belong to has its call, and all of them have one key.
func (c *provisionChannel) caller(ctx context.Context, region, stack string, operation stackOperation, before []stackOperation) string {
	since, related, key := operation.start, 0, ""
	if len(before) != 0 {
		since = before[len(before)-1].start
	}
	input := map[string]any{"StartTime": since.Add(-trailSlack).Unix(), "EndTime": operation.start.Add(trailDelay).Unix(),
		"LookupAttributes": []any{map[string]string{"AttributeKey": "EventSource", "AttributeValue": "cloudformation.amazonaws.com"}}}
	several := false
	for {
		var page struct {
			Events    []struct{ CloudTrailEvent string }
			NextToken string
		}
		if c.emulator.jsonCall(ctx, region, "cloudtrail", cognitoMedia, lookupEvents, input, &page) != nil {
			return ""
		}
		for _, event := range page.Events {
			var call stackCall
			if json.Unmarshal([]byte(event.CloudTrailEvent), &call) != nil {
				return ""
			}
			if call.ErrorCode != "" || !slices.Contains(stackCalls, call.EventName) {
				continue
			}
			if id := call.ResponseElements.OperationId; id == operation.id {
				return call.UserIdentity.AccessKeyId
			} else if id != "" {
				if slices.ContainsFunc(before, func(o stackOperation) bool { return o.id == id }) {
					related++
				}
				continue
			}
			if (call.EventName == "DeleteStack") != operation.deletes() {
				continue
			}
			named, err := c.names(ctx, region, stack, call)
			if err != nil {
				return ""
			}
			if named {
				related++
				several = several || key != "" && key != call.UserIdentity.AccessKeyId
				key = call.UserIdentity.AccessKeyId
			}
		}
		if page.NextToken == "" {
			break
		}
		if page.NextToken == input["NextToken"] {
			return "" // The pages have no end.
		}
		input["NextToken"] = page.NextToken
	}
	if several || related <= len(before) {
		return ""
	}
	return key
}

// names reports whether a call names a stack. The ARN of a change set does not
// show its stack.
func (c *provisionChannel) names(ctx context.Context, region, stack string, call stackCall) (bool, error) {
	name := call.RequestParameters.StackName
	if name == "" && strings.HasPrefix(call.RequestParameters.ChangeSetName, "arn:") {
		var set struct {
			Stack string `xml:"DescribeChangeSetResult>StackId"`
		}
		if err := c.describe(ctx, region, "DescribeChangeSet", "", &set, "ChangeSetName", call.RequestParameters.ChangeSetName); err != nil {
			return false, err
		}
		name = set.Stack
	}
	return name == stack || name == strings.Split(stack, "/")[1], nil
}
