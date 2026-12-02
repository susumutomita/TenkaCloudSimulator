package aws

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

func appScalingText(v map[string]any, key string) string { s, _ := v[key].(string); return s }
func appScalingOnly(v map[string]any, keys ...string) error {
	allowed := map[string]bool{}
	for _, k := range keys {
		allowed[k] = true
	}
	for k := range v {
		if !allowed[k] {
			return aspInvalid("Unsupported field in this workflow: " + k + ".")
		}
	}
	return nil
}
func appScalingBound(v map[string]any, key string, defaultValue int64) (int64, error) {
	value, ok := v[key]
	if !ok {
		return defaultValue, nil
	}
	n, ok := value.(int64)
	if !ok || n < 1 || n > maxAutoScalingCapacity {
		return 0, aspInvalid(key + " must be between 1 and 40000 capacity units.")
	}
	return n, nil
}
func appScalingDimension(s string) bool {
	return s == autoScalingReadDimension || s == autoScalingWriteDimension
}
func appScalingResource(s string) bool {
	return strings.HasPrefix(s, "table/") && dynamoTableName.MatchString(aspTableName(s))
}
func appScalingCheck(decide func(string, string) string, action, arn string) error {
	if decide(action, arn) != "allowed" {
		return aspFailure{"AccessDeniedException", "Application Auto Scaling access denied."}
	}
	return nil
}

func (s *ApplicationScaling) Invoke(ctx context.Context, principal, region, op string, input map[string]any) (map[string]any, string, error) {
	result, err := s.invoke(ctx, principal, region, op, input)
	var wire aspFailure
	if errors.As(err, &wire) {
		return nil, wire.code, err
	}
	return result, "", err
}
func (s *ApplicationScaling) invoke(ctx context.Context, principal, region, op string, input map[string]any) (map[string]any, error) {
	decide, err := s.snapshot(ctx, principal)
	if err != nil {
		return nil, err
	}
	if decide == nil {
		return nil, errors.New("missing Application Auto Scaling policy evaluator")
	}
	action := "application-autoscaling:" + op
	if strings.HasPrefix(op, "Describe") {
		if err = appScalingCheck(decide, action, "*"); err != nil {
			return nil, err
		}
		return s.list(ctx, principal, region, op, input)
	}
	resource, dimension := appScalingText(input, "ResourceId"), appScalingText(input, "ScalableDimension")
	if input["ServiceNamespace"] != "dynamodb" || !appScalingResource(resource) || !appScalingDimension(dimension) {
		return nil, aspInvalid("Expected an existing DynamoDB table and its read or write capacity dimension.")
	}
	raw, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	tx := &appScalingWrite{Tx: raw}
	defer tx.Rollback()
	target, err := loadAppScalingTarget(ctx, tx.Tx, region, resource, dimension)
	missing := errors.Is(err, sql.ErrNoRows)
	if err != nil && !missing {
		return nil, err
	}
	if missing {
		target.UID, err = ssmNewCommandID()
		if err != nil {
			return nil, err
		}
	}
	if err = appScalingCheck(decide, action, target.arn()); err != nil {
		return nil, err
	}
	if missing && op != "RegisterScalableTarget" {
		return nil, aspNotFound("The scalable target does not exist.")
	}
	if op == "RegisterScalableTarget" || op == "PutScheduledAction" || op == "PutScalingPolicy" {
		if err = appScalingCheck(decide, "dynamodb:UpdateTable", "arn:aws:dynamodb:"+region+":000000000000:"+resource); err != nil {
			return nil, err
		}
		if op != "RegisterScalableTarget" {
			table, err := appScalingTable(ctx, tx, target)
			if err != nil {
				return nil, err
			}
			tx.expectTable(table)
		}
	}
	now := s.now().UTC()
	out := map[string]any{}
	if op != "RegisterScalableTarget" && op != "DeregisterScalableTarget" {
		tx.expectTarget(target)
	}
	switch op {
	case "RegisterScalableTarget":
		err = s.register(ctx, tx, target, missing, input, now)
		out["ScalableTargetARN"] = target.arn()
	case "DeregisterScalableTarget":
		err = appScalingExec(ctx, tx, `DELETE FROM aws_app_scaling_targets WHERE uid=?`, target.UID)
		tx.expect(`SELECT NOT EXISTS(SELECT 1 FROM aws_app_scaling_targets WHERE uid=? OR (region=? AND resource=? AND dimension=?))
             AND NOT EXISTS(SELECT 1 FROM aws_app_scaling_schedules WHERE target_uid=?)
             AND NOT EXISTS(SELECT 1 FROM aws_app_scaling_policies WHERE target_uid=?)`, target.UID, target.Region, target.Resource, target.Dimension, target.UID, target.UID)
	case "PutScalingPolicy":
		var arn string
		arn, err = s.putPolicy(ctx, tx, target, input, now)
		out["PolicyARN"] = arn
		out["Alarms"] = []any{}
	case "PutScheduledAction":
		err = s.putSchedule(ctx, tx, target, input, now)
	case "DeleteScalingPolicy", "DeleteScheduledAction":
		table, nameField := "aws_app_scaling_policies", "PolicyName"
		if op == "DeleteScheduledAction" {
			table, nameField = "aws_app_scaling_schedules", "ScheduledActionName"
		}
		name := appScalingText(input, nameField)
		var uid string
		err = tx.QueryRowContext(ctx, "SELECT uid FROM "+table+" WHERE target_uid=? AND name=?", target.UID, name).Scan(&uid)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, aspNotFound("The named scaling policy or schedule does not exist.")
		}
		if err == nil {
			err = appScalingExec(ctx, tx, "DELETE FROM "+table+" WHERE target_uid=? AND name=? AND uid=?", target.UID, name, uid)
			tx.expect("SELECT NOT EXISTS(SELECT 1 FROM "+table+" WHERE (target_uid=? AND name=?) OR uid=?)", target.UID, name, uid)
		}
	default:
		return nil, aspInvalid("Unsupported Application Auto Scaling operation.")
	}
	if err != nil {
		return nil, err
	}
	if err = tx.commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}
func (s *ApplicationScaling) register(ctx context.Context, tx *appScalingWrite, t appScalingTarget, create bool, input map[string]any, now time.Time) error {
	if err := appScalingOnly(input, "ServiceNamespace", "ResourceId", "ScalableDimension", "MinCapacity", "MaxCapacity"); err != nil {
		return err
	}
	lower, err := appScalingBound(input, "MinCapacity", t.Min)
	if err != nil {
		return err
	}
	upper, err := appScalingBound(input, "MaxCapacity", t.Max)
	if err != nil {
		return err
	}
	if lower == 0 || upper < lower {
		return aspInvalid("Provide ordered minimum and maximum capacities on registration.")
	}
	var table DynamoDBTable
	if create {
		var targets, claims int
		err = tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM aws_app_scaling_targets),(SELECT count(*) FROM aws_autoscaling_plan_resources WHERE region=? AND namespace='dynamodb' AND resource_id=? AND dimension=?)`, t.Region, t.Resource, t.Dimension).Scan(&targets, &claims)
		if err != nil {
			return err
		}
		if claims != 0 {
			return aspInvalid("An existing Auto Scaling plan owns this dimension.")
		}
		if targets >= 100 {
			return aspFailure{"LimitExceededException", "Local scalable target quota exceeded."}
		}
		table, err = readDynamoTable(tx, t.Region, aspTableName(t.Resource))
		var missing dynamoFailure
		if errors.As(err, &missing) || err == nil && table.BillingMode != "PROVISIONED" {
			return aspInvalid("Provide an existing provisioned DynamoDB table.")
		}
		if err != nil {
			return err
		}
		t.TableID, t.Min, t.Max, t.Created = table.TableID, lower, upper, now.UnixMilli()
		if err = appScalingExec(ctx, tx, `INSERT INTO aws_app_scaling_targets(region,resource,dimension,uid,table_id,min_cap,max_cap,created_ms) VALUES(?,?,?,?,?,?,?,?)`, t.Region, t.Resource, t.Dimension, t.UID, t.TableID, t.Min, t.Max, t.Created); err != nil {
			return err
		}
	} else {
		table, err = appScalingTable(ctx, tx, t)
		if err != nil {
			return err
		}
	}
	return applyAppScalingBounds(ctx, tx, t, table, lower, upper, "Registered or updated scalable target bounds", now)
}

var appScalingEntryName = regexp.MustCompile(`^[A-Za-z0-9_. -]{1,128}$`)

func appScalingName(s string) bool {
	return appScalingEntryName.MatchString(s) && strings.TrimSpace(s) != ""
}
func appScalingConfig(input map[string]any, resource string) (string, error) {
	if err := appScalingOnly(input, "ServiceNamespace", "ResourceId", "ScalableDimension", "PolicyName", "PolicyType", "TargetTrackingScalingPolicyConfiguration"); err != nil {
		return "", err
	}
	if input["PolicyType"] != "TargetTrackingScaling" || !appScalingName(appScalingText(input, "PolicyName")) {
		return "", aspInvalid("Expected a named target tracking policy.")
	}
	c, _ := input["TargetTrackingScalingPolicyConfiguration"].(map[string]any)
	if err := appScalingOnly(c, "TargetValue", "CustomizedMetricSpecification", "DisableScaleIn", "ScaleOutCooldown", "ScaleInCooldown"); err != nil {
		return "", err
	}
	target, ok := c["TargetValue"].(float64)
	if !ok || !isAppScalingPercent(target) || target == 0 {
		return "", aspInvalid("TargetValue must be a positive percentage no greater than 100.")
	}
	for _, field := range []string{"ScaleInCooldown", "ScaleOutCooldown"} {
		if bound, ok := c[field].(int64); ok && (bound < 0 || bound > 86400) {
			return "", aspInvalid("Local cooldowns must be between 0 and 86400 seconds.")
		}
	}
	m, _ := c["CustomizedMetricSpecification"].(map[string]any)
	if err := appScalingOnly(m, "MetricName", "Namespace", "Dimensions", "Statistic", "Unit"); err != nil {
		return "", err
	}
	ns, name := appScalingText(m, "Namespace"), appScalingText(m, "MetricName")
	dims, _ := m["Dimensions"].([]any)
	if len(ns) > 255 || strings.TrimSpace(ns) == "" || strings.HasPrefix(ns, ":") || strings.HasPrefix(ns, "AWS/") || strings.IndexFunc(ns, func(r rune) bool { return r < 32 || r > 126 }) >= 0 || strings.TrimSpace(name) == "" || utf8.RuneCountInString(name) > 255 || strings.ContainsFunc(name, func(r rune) bool { return unicode.IsControl(r) || r == 0xfffe || r == 0xffff }) || m["Statistic"] != "Average" || m["Unit"] != "Percent" || len(dims) != 1 {
		return "", aspInvalid("Expected one custom Percent/Average metric with a TableName dimension.")
	}
	d, _ := dims[0].(map[string]any)
	if d["Name"] != "TableName" || d["Value"] != aspTableName(resource) {
		return "", aspInvalid("The metric TableName must match this target.")
	}
	raw, err := json.Marshal(c)
	return string(raw), err
}
func isAppScalingPercent(v float64) bool { return !math.IsNaN(v) && v >= 0 && v <= 100 }
func (s *ApplicationScaling) putPolicy(ctx context.Context, tx *appScalingWrite, t appScalingTarget, input map[string]any, now time.Time) (string, error) {
	config, err := appScalingConfig(input, t.Resource)
	if err != nil {
		return "", err
	}
	name := appScalingText(input, "PolicyName")
	var prior, uid, oldConfig string
	var created, updated, minute, lastChange int64
	err = tx.QueryRowContext(ctx, `SELECT name,uid,config,created_ms,updated_ms,last_minute,last_change_ms FROM aws_app_scaling_policies WHERE target_uid=?`, t.UID).Scan(&prior, &uid, &oldConfig, &created, &updated, &minute, &lastChange)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		created, updated = now.UnixMilli(), now.UnixMilli()
		uid, err = ssmNewCommandID()
		if err == nil {
			err = appScalingExec(ctx, tx, `INSERT INTO aws_app_scaling_policies(target_uid,name,uid,config,created_ms,updated_ms) VALUES(?,?,?,?,?,?)`, t.UID, name, uid, config, created, updated)
		}
	case err != nil:
		return "", err
	case prior != name:
		return "", aspFailure{"LimitExceededException", "Only one active target tracking policy may control this dimension."}
	case config != oldConfig:
		updated, minute, lastChange = now.UnixMilli(), 0, 0
		err = appScalingExec(ctx, tx, `UPDATE aws_app_scaling_policies SET config=?,updated_ms=?,last_minute=0,last_change_ms=0 WHERE target_uid=? AND uid=?`, config, updated, t.UID, uid)
	}
	tx.expectPolicy(t, name, uid, config, created, updated, minute, lastChange)
	return t.dependentARN("scalingPolicy", uid, name), err
}
