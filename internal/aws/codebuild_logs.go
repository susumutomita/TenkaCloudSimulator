package aws

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// CodeBuildLogs never writes to a different backend from the one serving Logs.
func (routes *ServiceRoutes) CodeBuildLogs(store *CloudWatchLogsStore) catalog.BuildLogWriter {
	if routes.CodeBuildSource() == nil || !routes.enabled("logs") || store == nil || (routes.external["logs"] && !routes.delegatedProjects) {
		return nil
	}
	return func(ctx context.Context, tx *sql.Tx, event catalog.BuildLogEvent) (func(context.Context), error) {
		return store.writeBuildLog(ctx, tx, event, routes)
	}
}

func (s *CloudWatchLogsStore) writeBuildLog(ctx context.Context, tx *sql.Tx, event catalog.BuildLogEvent, routes *ServiceRoutes) (func(context.Context), error) {
	policy, err := routes.codeBuildRolePolicy(ctx, tx, event.Region, event.Role)
	if err != nil || policy == nil {
		return nil, err
	}
	group := logsGroupARN(event.Region, event.Group)
	stream := logsStreamARN(event.Region, event.Group, event.Stream)
	if core.Evaluate(*policy, "logs:PutLogEvents", stream) != "allowed" {
		return nil, nil
	}
	if event.Status == "IN_PROGRESS" && core.Evaluate(*policy, "logs:CreateLogStream", stream) != "allowed" {
		return nil, nil
	}
	createGroup := core.Evaluate(*policy, "logs:CreateLogGroup", group) == "allowed"
	if routes.external["logs"] {
		// Never make a write to the other store until admission commits.
		return func(ctx context.Context) {
			routes.deliverBuildEvent(ctx, event, createGroup, s.now().UnixMilli())
		}, nil
	}
	if event.Status == "IN_PROGRESS" {
		if createGroup {
			err := s.CreateGroupTx(ctx, tx, event.Region, event.Group)
			var f logsFailure
			if err != nil && !(errors.As(err, &f) && f.code == "ResourceAlreadyExistsException") {
				return nil, err
			}
		}
		if err := s.createCatalogEntry(ctx, tx, event.Region, event.Group, &event.Stream); err != nil {
			var f logsFailure
			if errors.As(err, &f) {
				return nil, nil
			}
			return nil, err
		}
	}
	// PutEvents owns its transaction. Deliver only once the build transaction
	// has committed, using the same ingestion and quota checks as the API.
	return func(ctx context.Context) {
		// Delivery is best effort. Log deletion or exhausted quota cannot
		// roll back an admitted build or rewrite the actual worker exit.
		_, _ = s.PutEvents(ctx, event.Region, event.Group, event.Stream, []LogsInputEvent{{
			Timestamp: s.now().UnixMilli(), Message: "Build " + event.Status,
		}})
	}, nil
}

// All request fields come from the admitted build. Only the service-generated
// lifecycle event can be delivered. As with native ingestion this is best effort.
func (routes *ServiceRoutes) deliverBuildEvent(ctx context.Context, event catalog.BuildLogEvent, createGroup bool, timestamp int64) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	send := func(operation string, data map[string]any) bool {
		now := time.Now().UTC()
		date := now.Format("20060102")
		scope := sdkSignature{service: "logs", region: event.Region, date: date, scope: date + "/" + event.Region + "/logs/aws4_request", headers: "content-type;x-amz-date;x-amz-target"}
		h := make(http.Header)
		h.Set("X-Amz-Date", now.Format("20060102T150405Z"))
		h.Set("Content-Type", "application/x-amz-json-1.1")
		h.Set("X-Amz-Target", routeTargets["logs"]+operation)
		body, err := json.Marshal(data)
		if err != nil {
			return false
		}
		resp, err := routes.emulator.send(ctx, scope, "POST", "/", "", h, body)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		result, err := io.ReadAll(io.LimitReader(resp.Body, 8193))
		if err != nil || len(result) > 8192 {
			return false
		}
		if resp.StatusCode == http.StatusOK {
			return true
		}
		var failure struct {
			Type string `json:"__type"`
		}
		return operation == "CreateLogGroup" && resp.StatusCode == http.StatusBadRequest && json.Unmarshal(result, &failure) == nil &&
			(failure.Type == "ResourceAlreadyExistsException" || failure.Type == "com.amazonaws.logs#ResourceAlreadyExistsException")
	}
	request := map[string]any{"logGroupName": event.Group, "logStreamName": event.Stream}
	if event.Status == "IN_PROGRESS" {
		if createGroup && !send("CreateLogGroup", map[string]any{"logGroupName": event.Group}) {
			return
		}
		if !send("CreateLogStream", request) {
			return
		}
	}
	request["logEvents"] = []map[string]any{{"timestamp": timestamp, "message": "Build " + event.Status}}
	send("PutLogEvents", request)
}
