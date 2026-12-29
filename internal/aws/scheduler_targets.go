package aws

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// SchedulerTargets lets EventBridge Scheduler assume execution roles and invoke
// the native queues, topics and functions. gateway is read per function run.
func SchedulerTargets(gateway func() *Gateway) *catalog.SchedulerTargets {
	return &catalog.SchedulerTargets{
		Role: func(ctx context.Context, tx *sql.Tx, roleARN string) (func(action, resource string) bool, error) {
			return serviceRoleDecision(ctx, tx, roleARN, "scheduler.amazonaws.com", &catalog.SchedulerRefusal{Code: "AccessDeniedException",
				Message: "The execution role must exist in this account and trust scheduler.amazonaws.com without a condition."})
		},
		Send: func(_ context.Context, tx *sql.Tx, region, queue, body string, attributes map[string]string) (string, error) {
			var typed map[string]SQSMessageAttribute
			for name, value := range attributes {
				if typed == nil {
					typed = map[string]SQSMessageAttribute{}
				}
				typed[name] = SQSMessageAttribute{DataType: "String", StringValue: &value}
			}
			message, err := sqsSendTx(tx, region, queue, body, typed, -1)
			return message.ID, schedulerRefusal(err)
		},
		Publish: func(ctx context.Context, tx *sql.Tx, topicARN, message string, allowed func(action, resource string) bool) (string, error) {
			if err := snsStandardNotificationTopic(tx, topicARN); err != nil {
				return "", schedulerRefusal(err)
			}
			// As for an SNS Publish call, the publisher needs access to every
			// subscribed queue: the simulator has no queue policies.
			id, err := snsServicePublishTx(ctx, tx, topicARN, message, func(queue string) error {
				if allowed("sqs:SendMessage", queue) {
					return nil
				}
				return ssmFailure{"AuthorizationErrorException", "The execution role is not allowed to call sqs:SendMessage on the subscribed queue " + queue + "."}
			})
			return id, schedulerRefusal(err)
		},
		Function: func(ctx context.Context, tx *sql.Tx, functionARN string) error {
			_, err := schedulerFunction(ctx, tx, functionARN)
			return err
		},
		Run: func(ctx context.Context, functionARN string, event []byte) error {
			return gateway().runScheduledFunction(ctx, functionARN, event)
		},
	}
}

// schedulerRefusal turns the API error of a native store into the refusal of a
// target; other errors stay what they are.
func schedulerRefusal(err error) error {
	var queue sqsFailure
	var other ssmFailure
	switch {
	case errors.As(err, &queue):
		return &catalog.SchedulerRefusal{Code: queue.code, Message: queue.message}
	case errors.As(err, &other):
		return &catalog.SchedulerRefusal{Code: other.code, Message: other.message}
	}
	return err
}

// schedulerFunction reads a function that Lambda would accept an event for.
func schedulerFunction(ctx context.Context, tx *sql.Tx, functionARN string) (LambdaFunction, error) {
	missing := &catalog.SchedulerRefusal{Code: "ResourceNotFoundException", Message: "Function not found: " + functionARN}
	parts := elbFnARNPattern.FindStringSubmatch(functionARN)
	if parts == nil {
		return LambdaFunction{}, missing
	}
	saved, err := lambdaSavedFunction(ctx, tx, parts[1], parts[2])
	if errors.Is(err, sql.ErrNoRows) {
		return LambdaFunction{}, missing
	}
	if err != nil {
		return LambdaFunction{}, err
	}
	return saved, schedulerRefusal(iamExecutionRole(ctx, tx, saved.Role))
}

// runScheduledFunction runs the function with its own role. Its output may
// hold anything, so an error of the function is reported without it.
func (g *Gateway) runScheduledFunction(ctx context.Context, functionARN string, event []byte) error {
	tx, err := g.Lambdas.db.BeginTx(ctx, nil)
	if err != nil {
		return errors.New("the simulator stopped or could not read it before it ran")
	}
	defer tx.Rollback()
	saved, err := schedulerFunction(ctx, tx, functionARN)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	runner, err := g.Lambdas.runner(ctx)
	if err != nil {
		return errors.New("the local Lambda runtime is not available")
	}
	run := g.savedInvocation(saved, event, time.Duration(saved.Timeout)*time.Second)
	run.Background = true
	result, err := g.runFunction(ctx, runner, saved, run)
	if err != nil {
		return errors.New("its execution stopped: time, memory, output, cancellation or sandbox limit")
	}
	if result.FunctionError {
		return errors.New("it raised an error")
	}
	return nil
}
