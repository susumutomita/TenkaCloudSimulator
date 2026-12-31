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

// serviceLogs bounds what a service logs in groups of its own. It does so without
// a request of the caller, and the groups outlive what logged: the bounds leave
// most of the 100 groups, 1,000 streams and 64 MiB of the store to the team.
type serviceLogs struct {
	groupName, streamName string // what only this service gives
	groups                int
	streams, events       int // of one group
	bytes                 int // of one group
}

// batchStreamName is the last part of the stream names of job attempts, which
// are "<job definition>/default/<32 hexadecimal digits>". The catalog starts no
// Amazon ECS task whose stream would have such a name in the group of AWS Batch.
var batchStreamName = "*/default/" + strings.Repeat("[0-9a-f]", 32)

var (
	// "/aws/apprunner/<service name>/<service ID>/<kind>" and "<kind>/<32 hexadecimal digits>".
	appRunnerLogs = serviceLogs{"/aws/apprunner/*/" + strings.Repeat("[0-9a-f]", 32) + "/*", "*/" + strings.Repeat("[0-9a-f]", 32), 40, 5, 1000, 1 << 20}
	// "/aws/m2/<application ID>/BatchJobLogs" and "<job name>/<execution ID>".
	mainframeLogs = serviceLogs{"/aws/m2/" + strings.Repeat("[0-9a-z]", 10) + "/BatchJobLogs", "*/" + strings.Repeat("[0-9a-z]", 26), 10, 10, 2000, 512 << 10}
)

// LocalContainerLog keeps the output of AWS Batch jobs, Amazon ECS tasks and AWS
// App Runner services in the native CloudWatch Logs store. It is nil when
// CloudWatch Logs is delegated to another backend, because the log groups are
// not here then.
func LocalContainerLog(routes *ServiceRoutes, logs *CloudWatchLogsStore) func(context.Context, *sql.Tx, catalog.ContainerLog) error {
	if routes != nil && routes.external["logs"] {
		return nil
	}
	return logs.putContainerLog
}

// putContainerLog creates the log stream of a run or, with messages, writes its
// output, with the execution role of the job or task. A service of AWS App Runner
// has none. A new stream of an AWS
// Batch job takes the place of the oldest ones over their limit, in whichever
// Region they are.
func (s *CloudWatchLogsStore) putContainerLog(ctx context.Context, tx *sql.Tx, to catalog.ContainerLog) error {
	if to.ServiceOwned {
		return deliveryRefusal(s.writeServiceLog(ctx, tx, to))
	}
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

// writeServiceLog writes to a log group of a service that creates its groups and
// streams itself. What is newest takes the place of what is oldest.
func (s *CloudWatchLogsStore) writeServiceLog(ctx context.Context, tx *sql.Tx, to catalog.ContainerLog) error {
	keep := appRunnerLogs
	if strings.HasPrefix(to.Group, "/aws/m2/") {
		keep = mainframeLogs
	}
	var group, stream bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM aws_logs_groups WHERE region=? AND name=?),
 EXISTS(SELECT 1 FROM aws_logs_streams WHERE region=? AND group_name=? AND name=?)`, to.Region, to.Group, to.Region, to.Group, to.Stream).Scan(&group, &stream); err != nil {
		return err
	}
	if !group {
		if _, err := tx.ExecContext(ctx, `DELETE FROM aws_logs_groups WHERE rowid IN (SELECT rowid FROM aws_logs_groups
 WHERE name GLOB ? ORDER BY created DESC, rowid DESC LIMIT -1 OFFSET ?)`, keep.groupName, keep.groups-1); err != nil {
			return err
		}
		if err := s.createCatalogEntry(ctx, tx, to.Region, to.Group, nil); err != nil {
			return err
		}
	}
	if !stream {
		if _, err := tx.ExecContext(ctx, `DELETE FROM aws_logs_streams WHERE rowid IN (SELECT rowid FROM aws_logs_streams
 WHERE region=? AND group_name=? AND name GLOB ? ORDER BY created DESC, rowid DESC LIMIT -1 OFFSET ?)`, to.Region, to.Group, keep.streamName, keep.streams-1); err != nil {
			return err
		}
		if err := s.createCatalogEntry(ctx, tx, to.Region, to.Group, &to.Stream); err != nil {
			return err
		}
	}
	if err := s.writeContainerLog(ctx, tx, to); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM aws_logs_events WHERE id IN (SELECT id FROM (SELECT id,
 row_number() OVER newest AS events, sum(length(CAST(message AS BLOB))) OVER newest AS bytes
 FROM aws_logs_events WHERE region=? AND group_name=? WINDOW newest AS (ORDER BY id DESC)) WHERE events>? OR bytes>?)`,
		to.Region, to.Group, keep.events, keep.bytes)
	return err
}

func (s *CloudWatchLogsStore) writeContainerLog(ctx context.Context, tx *sql.Tx, to catalog.ContainerLog) error {
	now := s.now().UnixMilli()
	events := make([]LogsInputEvent, len(to.Messages))
	for i, message := range to.Messages {
		events[i] = LogsInputEvent{Timestamp: now, Message: message}
	}
	plan, err := planLogsIngest(events, now, 0)
	if err != nil {
		return err
	}
	return s.ingestTx(ctx, tx, to.Region, to.Group, to.Stream, plan, now)
}
