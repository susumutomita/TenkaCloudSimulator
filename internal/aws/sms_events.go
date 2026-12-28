package aws

import (
	"context"
	"database/sql"
	"errors"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// LocalSMSEvents publishes AWS End User Messaging SMS events in the native SNS
// and CloudWatch Logs stores. A service that is delegated to another backend
// gets no events, because its topics and log groups are not here.
func LocalSMSEvents(routes *ServiceRoutes, logs *CloudWatchLogsStore) catalog.SMSEventTargets {
	targets := catalog.SMSEventTargets{Publish: localEventPublisher(snsSMSService), Log: logs.putSMSEvent}
	if routes != nil && routes.external["sns"] {
		targets.Publish = nil
	}
	if routes != nil && routes.external["logs"] {
		targets.Log = nil
	}
	return targets
}

// putSMSEvent writes one event with the role of an event destination, which
// needs logs:PutLogEvents on the stream, and logs:CreateLogStream to create it.
func (s *CloudWatchLogsStore) putSMSEvent(ctx context.Context, tx *sql.Tx, region, group, stream, roleARN, event string) (string, error) {
	allowed, err := serviceRoleDecision(ctx, tx, roleARN, snsSMSService,
		&catalog.EventDeliveryFailure{Reason: "The role " + roleARN + " must exist in this account and trust " + snsSMSService + " without a condition."})
	if err != nil {
		return "", err
	}
	target := logsStreamARN(region, group, stream)
	if !allowed("logs:PutLogEvents", target) {
		return "", &catalog.EventDeliveryFailure{Reason: "The role " + roleARN + " is not allowed to perform logs:PutLogEvents on " + target + "."}
	}
	return target, s.putRoleEvent(ctx, tx, region, group, stream, event, allowed)
}

// putRoleEvent writes one event to a stream, which it creates when the role is
// allowed to.
func (s *CloudWatchLogsStore) putRoleEvent(ctx context.Context, tx *sql.Tx, region, group, stream, event string, allowed func(action, resource string) bool) error {
	if allowed("logs:CreateLogStream", logsStreamARN(region, group, stream)) {
		var failure logsFailure
		if err := s.createCatalogEntry(ctx, tx, region, group, &stream); err != nil && !(errors.As(err, &failure) && failure.code == "ResourceAlreadyExistsException") {
			return deliveryRefusal(err)
		}
	}
	now := s.now().UnixMilli()
	plan, err := planLogsIngest([]LogsInputEvent{{Timestamp: now, Message: event}}, now, 0)
	if err == nil {
		err = s.ingestTx(ctx, tx, region, group, stream, plan, now)
	}
	return deliveryRefusal(err)
}
