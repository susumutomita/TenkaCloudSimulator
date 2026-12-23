package aws

import (
	"context"
	"database/sql"
	"errors"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// LocalPipes connects EventBridge Pipes to the native SQS, SNS, Lambda and IAM
// stores. gateway is read per invocation.
func LocalPipes(gateway func() *Gateway) *catalog.PipesServices {
	return &catalog.PipesServices{
		Role: pipesRole,
		Queue: func(ctx context.Context, tx *sql.Tx, region, queue string) error {
			_, err := sqsQueueContextTx(ctx, tx, region, queue)
			return deliveryRefusal(err)
		},
		Receive: pipesReceive,
		Delete: func(_ context.Context, tx *sql.Tx, region, queue, receipt string) error {
			return deliveryRefusal(sqsDeleteTx(tx, region, queue, receipt))
		},
		Publish: func(ctx context.Context, tx *sql.Tx, topicARN, message string, allowQueue func(string) error) error {
			_, err := snsServicePublishTx(ctx, tx, topicARN, message, allowQueue)
			if errors.Is(err, sql.ErrNoRows) {
				return &catalog.EventDeliveryFailure{Reason: "The topic " + topicARN + " does not exist."}
			}
			return deliveryRefusal(err)
		},
		Invoke: func(ctx context.Context, region, roleARN, function string, event []byte) ([]byte, error) {
			if len(event) > elbEventBytes {
				return nil, &catalog.EventDeliveryFailure{Reason: "The batch exceeds the local 256 KiB Lambda event limit; use a smaller BatchSize."}
			}
			refuse := func(reason string) ([]byte, error) {
				return nil, &catalog.EventDeliveryFailure{Reason: "The function " + function + " " + reason}
			}
			name, err := elbFunctionName(region, function)
			if err != nil {
				return refuse("is not a function of this Region and account.")
			}
			result, err := gateway().runLambda(ctx, region, name, event, 0, 0, func(tx *sql.Tx) error {
				allowed, err := pipesRole(ctx, tx, roleARN)
				if err == nil && !allowed("lambda:InvokeFunction", function) {
					err = &catalog.EventDeliveryFailure{Reason: "The pipe's role is not allowed to perform lambda:InvokeFunction on " + function + "."}
				}
				return err
			})
			var failure ssmFailure
			switch {
			case errors.Is(err, errLambdaMissing):
				return refuse("does not exist.")
			case errors.Is(err, errLambdaStopped):
				return refuse("was stopped by the sandbox or timed out.")
			case errors.As(err, &failure):
				return refuse("has no usable execution role.")
			case err != nil:
				return nil, err
			case result.FunctionError:
				return refuse("failed.")
			}
			return result.Payload, nil
		},
	}
}

func pipesRole(ctx context.Context, tx *sql.Tx, roleARN string) (func(action, resource string) bool, error) {
	return serviceRoleDecision(ctx, tx, roleARN, "pipes.amazonaws.com",
		&catalog.EventDeliveryFailure{Reason: "The pipe's role must exist in this account and trust pipes.amazonaws.com without a condition."})
}

// pipesReceive claims messages like ReceiveMessage and renders the documented
// SQS event of EventBridge Pipes.
func pipesReceive(ctx context.Context, tx *sql.Tx, region, queue string, max int) ([]catalog.PipesMessage, error) {
	q, err := sqsQueueContextTx(ctx, tx, region, queue)
	if err != nil {
		return nil, deliveryRefusal(err)
	}
	received, err := sqsReceiveTx(tx, region, queue, max, q.VisibilityTimeout)
	if err != nil {
		return nil, deliveryRefusal(err)
	}
	var messages []catalog.PipesMessage
	for _, m := range received {
		attributes, supplied := map[string]any{}, map[string]any{}
		for name, value := range sqsSystemAttributes(m) {
			attributes[name] = value
		}
		for name, a := range m.Attributes {
			value := map[string]any{"dataType": a.DataType, "stringListValues": []any{}, "binaryListValues": []any{}}
			if a.StringValue != nil {
				value["stringValue"] = *a.StringValue
			}
			if a.BinaryValue != nil {
				value["binaryValue"] = *a.BinaryValue
			}
			supplied[name] = value
		}
		messages = append(messages, catalog.PipesMessage{ID: m.ID, Receipt: m.ReceiptHandle, Record: map[string]any{
			"messageId": m.ID, "receiptHandle": m.ReceiptHandle, "body": m.Body, "attributes": attributes, "messageAttributes": supplied, "md5OfBody": m.MD5OfBody,
			"eventSource": "aws:sqs", "eventSourceARN": "arn:aws:sqs:" + region + ":000000000000:" + queue, "awsRegion": region}})
	}
	return messages, nil
}
