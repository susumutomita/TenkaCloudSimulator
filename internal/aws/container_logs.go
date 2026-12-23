package aws

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

const (
	// containerTaskService assumes the execution role of a container on Fargate.
	containerTaskService = "ecs-tasks.amazonaws.com"
	// batchLogStreams is how many attempts of AWS Batch jobs keep their log
	// stream. The store holds 1,000 streams for everything the team runs.
	batchLogStreams = 100
)

// batchStreamName is the last part of the stream names of job attempts, which
// are "<job definition>/default/<32 hexadecimal digits>". The catalog starts no
// Amazon ECS task whose stream would have such a name in the group of AWS Batch.
var batchStreamName = "*/default/" + strings.Repeat("[0-9a-f]", 32)

// LocalContainerLog keeps the output of AWS Batch jobs and Amazon ECS tasks in
// the native CloudWatch Logs store. It is nil when CloudWatch Logs is delegated
// to another backend, because the log groups are not here then.
func LocalContainerLog(routes *ServiceRoutes, logs *CloudWatchLogsStore) func(context.Context, *sql.Tx, catalog.ContainerLog) error {
	if routes != nil && routes.external["logs"] {
		return nil
	}
	return logs.putContainerLog
}

// putContainerLog creates the log stream of a run or, with messages, writes its
// output, with the execution role of the job or task. A new stream of an AWS
// Batch job takes the place of the oldest ones over their limit, in whichever
// Region they are.
func (s *CloudWatchLogsStore) putContainerLog(ctx context.Context, tx *sql.Tx, to catalog.ContainerLog) error {
	refuse := func(reason string) error { return &catalog.EventDeliveryFailure{Reason: reason} }
	allowed, err := serviceRoleDecision(ctx, tx, to.Role, containerTaskService,
		refuse("The role "+to.Role+" must exist in this account and trust "+containerTaskService+" without a condition."))
	if err != nil {
		return err
	}
	need := func(action, target string) error {
		if allowed(action, target) {
			return nil
		}
		return refuse("The role " + to.Role + " is not allowed to perform " + action + " on " + target + ".")
	}
	stream := logsStreamARN(to.Region, to.Group, to.Stream)
	if to.Messages != nil {
		if err := need("logs:PutLogEvents", stream); err != nil {
			return err
		}
		return deliveryRefusal(s.writeContainerLog(ctx, tx, to))
	}
	if err := need("logs:CreateLogStream", stream); err != nil {
		return err
	}
	if to.ServiceLinked {
		if _, err := tx.ExecContext(ctx, `DELETE FROM aws_logs_streams WHERE rowid IN (SELECT rowid FROM aws_logs_streams
 WHERE group_name=? AND name GLOB ? ORDER BY created DESC, rowid DESC LIMIT -1 OFFSET ?)`, to.Group, batchStreamName, batchLogStreams-1); err != nil {
			return err
		}
	}
	// The group is created only when the stream finds none.
	err = s.createCatalogEntry(ctx, tx, to.Region, to.Group, &to.Stream)
	var missing logsFailure
	if to.CreateGroup && errors.As(err, &missing) && missing.code == "ResourceNotFoundException" {
		if !to.ServiceLinked {
			if err := need("logs:CreateLogGroup", logsGroupARN(to.Region, to.Group)); err != nil {
				return err
			}
		}
		if err = s.createCatalogEntry(ctx, tx, to.Region, to.Group, nil); err == nil {
			err = s.createCatalogEntry(ctx, tx, to.Region, to.Group, &to.Stream)
		}
	}
	return deliveryRefusal(err)
}

func (s *CloudWatchLogsStore) writeContainerLog(ctx context.Context, tx *sql.Tx, to catalog.ContainerLog) error {
	now := s.now().UnixMilli()
	events := make([]LogsInputEvent, len(to.Messages))
	for i, message := range to.Messages {
		events[i] = LogsInputEvent{Timestamp: now, Message: message}
	}
	plan, err := planLogsIngest(events, now)
	if err != nil {
		return err
	}
	return s.ingestTx(ctx, tx, to.Region, to.Group, to.Stream, plan, now)
}
