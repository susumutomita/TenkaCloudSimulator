package aws

import (
	"context"
	"database/sql"
	"errors"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// batchTaskService assumes the execution role of a job on Fargate resources.
const batchTaskService = "ecs-tasks.amazonaws.com"

// LocalBatchLog keeps the output of AWS Batch jobs in the native CloudWatch
// Logs store. It is nil when CloudWatch Logs is delegated to another backend,
// because the log group is not here then.
func LocalBatchLog(routes *ServiceRoutes, logs *CloudWatchLogsStore) func(context.Context, *sql.Tx, catalog.BatchLog) error {
	if routes != nil && routes.external["logs"] {
		return nil
	}
	return logs.putBatchLog
}

// putBatchLog creates the log stream of an attempt or, with messages, writes
// its output, with the execution role of the job. The log group is the one that
// AWS Batch creates with its service-linked role.
func (s *CloudWatchLogsStore) putBatchLog(ctx context.Context, tx *sql.Tx, to catalog.BatchLog) error {
	refuse := func(reason string) error { return &catalog.EventDeliveryFailure{Reason: reason} }
	allowed, err := serviceRoleDecision(ctx, tx, to.Role, batchTaskService,
		refuse("The role "+to.Role+" must exist in this account and trust "+batchTaskService+" without a condition."))
	if err != nil {
		return err
	}
	action := "logs:PutLogEvents"
	if to.Messages == nil {
		action = "logs:CreateLogStream"
	}
	if target := logsStreamARN(to.Region, to.Group, to.Stream); !allowed(action, target) {
		return refuse("The role " + to.Role + " is not allowed to perform " + action + " on " + target + ".")
	}
	if to.Messages == nil {
		var failure logsFailure
		if err := s.createCatalogEntry(ctx, tx, to.Region, to.Group, nil); err != nil && !(errors.As(err, &failure) && failure.code == "ResourceAlreadyExistsException") {
			return deliveryRefusal(err)
		}
		return deliveryRefusal(s.createCatalogEntry(ctx, tx, to.Region, to.Group, &to.Stream))
	}
	now := s.now().UnixMilli()
	events := make([]LogsInputEvent, len(to.Messages))
	for i, message := range to.Messages {
		events[i] = LogsInputEvent{Timestamp: now, Message: message}
	}
	plan, err := planLogsIngest(events, now)
	if err == nil {
		err = s.ingestTx(ctx, tx, to.Region, to.Group, to.Stream, plan, now)
	}
	return deliveryRefusal(err)
}
