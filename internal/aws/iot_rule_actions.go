package aws

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// LocalIoTRules lets the actions of AWS IoT rules use the native stores.
// gateway is read per function run.
func LocalIoTRules(routes *ServiceRoutes, gateway func() *Gateway, logs *CloudWatchLogsStore) *catalog.IoTRuleTargets {
	return &catalog.IoTRuleTargets{
		Elsewhere: routes.delegated,
		Role: func(ctx context.Context, tx *sql.Tx, roleARN, service string) (func(action, resource string) bool, error) {
			return serviceRoleDecision(ctx, tx, roleARN, service,
				&catalog.EventDeliveryFailure{Reason: "The role " + roleARN + " must exist in this account and trust " + service + " without a condition."})
		},
		Send: func(_ context.Context, tx *sql.Tx, region, queue, body string) error {
			_, err := sqsSendTx(tx, region, queue, body, nil, -1)
			return deliveryRefusal(err)
		},
		Publish: func(ctx context.Context, tx *sql.Tx, topicARN, message string, allowed func(action, resource string) bool) error {
			if err := snsStandardNotificationTopic(tx, topicARN); err != nil {
				return deliveryRefusal(err)
			}
			// As for an SNS Publish call, the publisher needs access to every
			// subscribed queue: the simulator has no queue policies.
			_, err := snsServicePublishTx(ctx, tx, topicARN, message, func(queue string) error {
				if allowed("sqs:SendMessage", queue) {
					return nil
				}
				return &catalog.EventDeliveryFailure{Reason: "The role is not allowed to perform sqs:SendMessage on the subscribed queue " + queue + "."}
			})
			return deliveryRefusal(err)
		},
		PutObject: func(ctx context.Context, tx *sql.Tx, region, bucket, key string, data []byte) error {
			err := writeRegionObject(ctx, tx, region, bucket, key, "application/octet-stream", data)
			var refusal *catalog.ObjectRefusal
			if errors.As(err, &refusal) {
				return &catalog.EventDeliveryFailure{Reason: refusal.Message}
			}
			return err
		},
		PutItem: iotPutItem,
		Log: func(ctx context.Context, tx *sql.Tx, region, group, stream, message string, allowed func(action, resource string) bool) error {
			return logs.putRoleEvent(ctx, tx, region, group, stream, message, allowed)
		},
		Function: func(ctx context.Context, tx *sql.Tx, functionARN, ruleARN string) error {
			saved, err := schedulerFunction(ctx, tx, functionARN)
			var refusal *catalog.SchedulerRefusal
			if errors.As(err, &refusal) {
				return &catalog.EventDeliveryFailure{Reason: refusal.Error()}
			}
			if err != nil {
				return err
			}
			region := elbFnARNPattern.FindStringSubmatch(functionARN)[1]
			policy, _, err := lambdaPolicyRead(ctx, tx, region, saved.Name)
			if err == nil && !lambdaPolicyAllows(policy, region, saved.Name, lambdaIoTPrincipal, ruleARN) {
				err = &catalog.EventDeliveryFailure{Reason: "AccessDeniedException: The resource policy of the function does not let " + lambdaIoTPrincipal + " invoke it for " + ruleARN + "."}
			}
			return err
		},
		Run: func(ctx context.Context, functionARN string, event []byte) error {
			return gateway().runScheduledFunction(ctx, functionARN, event)
		},
	}
}

func iotPutItem(_ context.Context, tx *sql.Tx, region, name string, item map[string]any) error {
	err := func() error {
		// As in PutItem, before the item is encoded: a message can nest deeper
		// than JSON is read back.
		for _, value := range item {
			if err := validateDynamoValue(value, 0); err != nil {
				return err
			}
		}
		table, err := readDynamoTable(tx, region, name)
		if err != nil {
			return err
		}
		pk, sk, err := table.KeyFor(item)
		if err != nil {
			return err
		}
		document, err := json.Marshal(item)
		if err != nil {
			return err
		}
		return dynamoPutTx(tx, table, pk, sk, string(document), "")
	}()
	var refusal dynamoFailure
	if errors.As(err, &refusal) {
		return &catalog.EventDeliveryFailure{Reason: refusal.code + ": " + refusal.message}
	}
	return err
}
