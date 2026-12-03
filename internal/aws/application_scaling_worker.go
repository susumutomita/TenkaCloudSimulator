package aws

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

// Run recovers due work at startup and advances it independently of SDK reads.
func (s *ApplicationScaling) Run(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		// Each target commits independently. Pending work is retried on the
		// next tick if the database was busy or the transaction failed.
		s.runAppScalingDue(ctx, s.now().UTC())
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

type appWorkerKey struct {
	region, resource, dimension, uid string
	due                              int
}

func (s *ApplicationScaling) runAppScalingDue(ctx context.Context, now time.Time) error {
	minute := now.Unix() / 60
	rows, err := s.db.QueryContext(ctx, `SELECT region,resource,dimension,uid,
        (SELECT count(*) FROM aws_app_scaling_schedules s WHERE s.target_uid=t.uid AND s.executed=0 AND s.at_ms<=?) AS due
        FROM aws_app_scaling_targets t WHERE due>0
		OR EXISTS (SELECT 1 FROM aws_app_scaling_policies p WHERE p.target_uid=t.uid AND p.last_minute<?)
		ORDER BY region,resource,dimension`, now.UnixMilli(), minute)
	if err != nil {
		return err
	}
	var keys []appWorkerKey
	for rows.Next() {
		var key appWorkerKey
		if err := rows.Scan(&key.region, &key.resource, &key.dimension, &key.uid, &key.due); err != nil {
			rows.Close()
			return err
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	// Fully consume the read cursor before starting a transaction, including
	// on the normal single-connection SQLite store.
	var first error
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.runAppScalingTarget(ctx, key, now, minute); err != nil && first == nil {
			first = err
		}
	}
	return first
}

func (s *ApplicationScaling) runAppScalingTarget(ctx context.Context, key appWorkerKey, now time.Time, minute int64) error {
	// Limit this pass to the work observed on entry plus the policy evaluation.
	// Each transaction rereads the oldest due action under the current bounds.
	for n := 0; n <= key.due; n++ {
		more, err := s.runNextAppScalingAction(ctx, key, now, minute)
		if err != nil || !more {
			return err
		}
	}
	return nil
}

func (s *ApplicationScaling) runNextAppScalingAction(ctx context.Context, key appWorkerKey, now time.Time, minute int64) (bool, error) {
	raw, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	tx := &appScalingWrite{Tx: raw}
	defer tx.Rollback()
	target, err := loadAppScalingTarget(ctx, tx.Tx, key.region, key.resource, key.dimension)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if target.UID != key.uid {
		return false, nil
	} // the original registration was replaced
	var name, uid string
	var at, created int64
	var lower, upper sql.NullInt64
	err = tx.QueryRowContext(ctx, `SELECT name,uid,at_ms,created_ms,min_cap,max_cap FROM aws_app_scaling_schedules WHERE target_uid=? AND executed=0 AND at_ms<=? ORDER BY at_ms,name LIMIT 1`, key.uid, now.UnixMilli()).Scan(&name, &uid, &at, &created, &lower, &upper)
	if errors.Is(err, sql.ErrNoRows) {
		if err = appEvaluateTracking(ctx, tx, target, now, minute); err != nil {
			return false, err
		}
		return false, tx.commit(ctx)
	}
	if err != nil {
		return false, err
	}
	lo, hi := target.Min, target.Max
	if lower.Valid {
		lo = lower.Int64
	}
	if upper.Valid {
		hi = upper.Int64
	}
	cause := "Scheduled action " + name
	// A validation conflict is terminal for this one-time action. The original
	// native table generation must still be checked even when bounds conflict.
	table, err := appScalingTable(ctx, tx, target)
	var unavailable aspFailure
	switch {
	case errors.As(err, &unavailable) && unavailable.code == "ObjectNotFoundException":
		tx.expectTarget(target)
		err = recordAppScalingActivity(ctx, tx, target, cause, unavailable.message, "Failed", now)
	case err != nil:
		return false, err
	case lo > hi:
		tx.expectTarget(target)
		tx.expectTable(table)
		description := fmt.Sprintf("The scheduled minimum %d exceeds the maximum %d after applying the current target bounds.", lo, hi)
		err = recordAppScalingActivity(ctx, tx, target, cause, description, "Failed", now)
	default:
		err = applyAppScalingBounds(ctx, tx, target, table, lo, hi, cause, now)
	}
	// Treat every failure during publication as transient, including an ignored
	// activity insert. Nothing is acknowledged until the whole action commits.
	if err != nil {
		return false, err
	}
	if err = appScalingExec(ctx, tx, `UPDATE aws_app_scaling_schedules SET executed=1 WHERE target_uid=? AND name=? AND uid=? AND executed=0`, key.uid, name, uid); err != nil {
		return false, err
	}
	tx.expectSchedule(target, name, uid, at, created, lower, upper, true)
	return true, tx.commit(ctx)
}

type appWorkerPolicy struct {
	TargetValue                   float64
	CustomizedMetricSpecification struct {
		Namespace, MetricName, Statistic, Unit string
		Dimensions                             []struct{ Name, Value string }
	}
	DisableScaleIn                    bool
	ScaleInCooldown, ScaleOutCooldown int64
}

func appEvaluateTracking(ctx context.Context, tx *appScalingWrite, target appScalingTarget, now time.Time, minute int64) error {
	var name, uid, config string
	var created, updated, lastMinute, lastChange int64
	err := tx.QueryRowContext(ctx, `SELECT name,uid,config,created_ms,updated_ms,last_minute,last_change_ms FROM aws_app_scaling_policies WHERE target_uid=? AND last_minute<?`, target.UID, minute).Scan(&name, &uid, &config, &created, &updated, &lastMinute, &lastChange)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var policy appWorkerPolicy
	if err := json.Unmarshal([]byte(config), &policy); err != nil {
		return err
	}
	metric := policy.CustomizedMetricSpecification
	table := strings.TrimPrefix(target.Resource, "table/")
	if !(policy.TargetValue > 0) || math.IsInf(policy.TargetValue, 0) || metric.Statistic != "Average" || metric.Unit != "Percent" || metric.Namespace == "" || metric.MetricName == "" || len(metric.Dimensions) != 1 || metric.Dimensions[0].Name != "TableName" || metric.Dimensions[0].Value != table {
		return errors.New("invalid stored custom target tracking metric")
	}
	dimensions, err := json.Marshal(map[string]string{"TableName": table})
	if err != nil {
		return err
	}
	// last_minute identifies the minute boundary at which the preceding
	// buckets closed. A later PutMetricData cannot replay a consumed window.
	end := now.UTC().Truncate(time.Minute)
	start := end.Add(-15 * time.Minute)
	cutoff := time.UnixMilli(max(target.Created, updated))
	if cutoff.After(start) {
		start = cutoff
	}
	rows, err := tx.QueryContext(ctx, `SELECT at_ns / ? AS sample_minute, AVG(value) FROM aws_cloudwatch_samples
		WHERE region=? AND namespace=? AND metric=? AND dimensions=? AND unit='Percent' AND at_ns>=? AND at_ns<?
		GROUP BY sample_minute ORDER BY sample_minute DESC`, int64(time.Minute), target.Region, metric.Namespace, metric.MetricName, string(dimensions), start.UnixNano(), end.UnixNano())
	if err != nil {
		return err
	}
	var averages []float64
	for rows.Next() {
		var bucket int64
		var avg float64
		if err := rows.Scan(&bucket, &avg); err != nil {
			rows.Close()
			return err
		}
		if bucket == minute-1-int64(len(averages)) {
			averages = append(averages, avg)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	native, err := appScalingTable(ctx, tx, target)
	if err != nil {
		return err
	}
	current := target.capacity(native)
	desired := appTrackingDesired(current, target, policy, averages, now, lastChange)
	tx.expectTarget(target)
	if desired != current {
		if err := setAppScalingCapacity(ctx, tx, target, native, desired, "Target tracking policy "+name, now); err != nil {
			return err
		}
		lastChange = now.UnixMilli()
	} else {
		tx.expectTable(native)
	}
	tx.expectPolicy(target, name, uid, config, created, updated, minute, lastChange)
	return appScalingExec(ctx, tx, `UPDATE aws_app_scaling_policies SET last_minute=?,last_change_ms=? WHERE target_uid=? AND uid=? AND last_minute=?`, minute, lastChange, target.UID, uid, lastMinute)
}

func appTrackingDesired(current int64, target appScalingTarget, policy appWorkerPolicy, means []float64, now time.Time, lastChange int64) int64 {
	if len(means) < 2 {
		return current
	}
	out := means[0] > policy.TargetValue
	needed, cooldown := 15, policy.ScaleInCooldown
	if out {
		needed, cooldown = 2, policy.ScaleOutCooldown
	} else if policy.DisableScaleIn {
		return current
	}
	if len(means) < needed || (lastChange > 0 && now.Sub(time.UnixMilli(lastChange)) < time.Duration(cooldown)*time.Second) {
		return current
	}
	for _, v := range means[:needed] {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || out && v <= policy.TargetValue || !out && v >= policy.TargetValue {
			return current
		}
	}
	units := math.Ceil(float64(current) * means[0] / policy.TargetValue)
	if units >= float64(target.Max) {
		return target.Max
	}
	if units <= float64(target.Min) {
		return target.Min
	}
	return int64(units)
}
