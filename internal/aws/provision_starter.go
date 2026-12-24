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

// stackOperation is an operation in the events of a stack.
type stackOperation struct {
	id, kind   string
	start, end time.Time // Without an end, it still runs.
	rollback   string    // the ID of a later rollback that can have the same caller
}

func (o stackOperation) deletes() bool { return o.kind == "DELETE_STACK" }

// starters returns the access keys of the calls that can have started the
// running operation of a stack. The right one is always among them. The
// emulator's own records decide, so it also holds for a call that did not
// pass this simulator and for a template of an earlier caller. CloudTrail in
// the emulator names the operator for every call, but keeps the right key.
func (c *provisionChannel) starters(ctx context.Context, region, stack string) (keys []string, err error) {
	unknown := errors.New("cannot find out who changes the stack")
	operation, before, settled, err := c.running(ctx, region, stack)
	if err != nil {
		return nil, unknown
	}
	err = pollFor(ctx, c.patience+max(0, time.Until(settled)), func(ctx context.Context) error {
		if keys = c.callers(ctx, region, stack, operation, before, settled); len(keys) == 0 {
			return unknown
		}
		return nil
	})
	return keys, err
}

// running returns the newest operation of a stack that a call started, and the
// earlier ones whose calls can be mistaken for that call. The emulator drops
// the older events of a large stack. Then these operations can be missing, and
// only from settled on is it certain that every call has its record.
func (c *provisionChannel) running(ctx context.Context, region, stack string) (operation stackOperation, before []stackOperation, settled time.Time, err error) {
	var found []stackOperation // the newest one first
	complete := false
	err = c.events(ctx, region, stack, "", func(event stackEvent) bool {
		if event.Kind == "CREATE_CHANGESET" || slices.ContainsFunc(found, func(operation stackOperation) bool { return operation.id == event.Operation }) {
			return true
		}
		found = append(found, stackOperation{id: event.Operation, kind: event.Kind, start: event.Start, end: event.End})
		operation, before, complete = called(found)
		return !complete
	})
	switch {
	case err == nil && operation.id == "":
		err = errUnread
	case err == nil && !complete:
		settled = found[0].start.Add(trailDelay)
		if operation.kind == "ROLLBACK" && operation.id == found[len(found)-1].id {
			operation, err = c.rolledBack(ctx, region, stack, operation.id)
		}
	}
	return operation, before, settled, err
}

// rolledBack returns the operation that a rollback undoes, without its events.
func (c *provisionChannel) rolledBack(ctx context.Context, region, stack, rollback string) (stackOperation, error) {
	last, err := c.lastChange(ctx, region, stack)
	if err != nil || len(last.Operations) < 2 || last.Operations[0].ID != rollback {
		return stackOperation{}, errUnread
	}
	return stackOperation{id: last.Operations[1].ID, kind: last.Operations[1].Kind, start: last.start(), rollback: rollback}, nil
}

// stackChange is what a stack tells about its last change without its events.
// A rollback belongs to the change that it undoes.
type stackChange struct {
	Created    time.Time `xml:"DescribeStacksResult>Stacks>member>CreationTime"`
	Updated    time.Time `xml:"DescribeStacksResult>Stacks>member>LastUpdatedTime"`
	Operations []struct {
		ID   string `xml:"OperationId"`
		Kind string `xml:"OperationType"`
	} `xml:"DescribeStacksResult>Stacks>member>LastOperations>member"`
}

func (s stackChange) start() time.Time {
	if s.Updated.After(s.Created) {
		return s.Updated
	}
	return s.Created
}

func (c *provisionChannel) lastChange(ctx context.Context, region, stack string) (last stackChange, err error) {
	if err = c.describe(ctx, region, "DescribeStacks", stack, &last); err == nil && last.Created.IsZero() {
		err = errUnread
	}
	return last, err
}

// called returns the newest operation that a call started, and the ones of the
// same kind before it, as long as the record of each call can come after the
// start of the next one. It is complete if older events change nothing.
func called(found []stackOperation) (operation stackOperation, before []stackOperation, complete bool) {
	var next stackOperation
	for i, one := range found {
		// CloudFormation itself starts a rollback when the operation before it
		// ends. That rollback belongs to the caller of the operation.
		if one.kind == "ROLLBACK" && i+1 < len(found) && (found[i+1].end.IsZero() || !found[i+1].end.Before(one.start)) {
			continue
		}
		switch {
		case operation.id == "":
			operation, next = one, one
		case one.start.Before(next.start.Add(-trailSlack - trailDelay)):
			return operation, before, true
		case one.deletes() == operation.deletes():
			before, next = append(before, one), one
		}
		if one.kind == "CREATE_STACK" {
			return operation, before, true // It is the first one.
		}
	}
	return operation, before, false
}

// callers returns the access keys of the calls that can have started an
// operation, or nothing if a record can still be missing. CloudTrail relates
// most calls to their operation. The others name only the stack. They count
// when every operation that they can belong to has its call.
func (c *provisionChannel) callers(ctx context.Context, region, stack string, operation stackOperation, before []stackOperation, settled time.Time) []string {
	since, until, related := operation.start, operation.start.Add(trailDelay), 0
	if len(before) != 0 {
		since = before[len(before)-1].start
	}
	if settled.After(until) {
		until = settled
	}
	input := map[string]any{"StartTime": since.Add(-trailSlack).Unix(), "EndTime": until.Unix(),
		"LookupAttributes": []any{map[string]string{"AttributeKey": "EventSource", "AttributeValue": "cloudformation.amazonaws.com"}}}
	var keys, exact []string
	for {
		var page struct {
			Events    []struct{ CloudTrailEvent string }
			NextToken string
		}
		if c.emulator.jsonCall(ctx, region, "cloudtrail", cognitoMedia, lookupEvents, input, &page) != nil {
			return nil
		}
		for _, event := range page.Events {
			var call stackCall
			if json.Unmarshal([]byte(event.CloudTrailEvent), &call) != nil {
				return nil
			}
			if call.ErrorCode != "" || !slices.Contains(stackCalls, call.EventName) {
				continue
			}
			if id := call.ResponseElements.OperationId; id == operation.id && operation.rollback == "" {
				return []string{call.UserIdentity.AccessKeyId}
			} else if id != "" && (id == operation.id || id == operation.rollback) {
				// Nobody can tell whether CloudFormation started the rollback.
				exact = append(exact, call.UserIdentity.AccessKeyId)
				continue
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
				return nil
			}
			if named {
				related++
				keys = append(keys, call.UserIdentity.AccessKeyId)
			}
		}
		if page.NextToken == "" {
			break
		}
		if page.NextToken == input["NextToken"] {
			return nil // The pages have no end.
		}
		input["NextToken"] = page.NextToken
	}
	switch {
	case time.Now().Before(settled):
		return nil
	case len(exact) != 0:
		return exact
	case related <= len(before):
		return nil
	}
	return keys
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
