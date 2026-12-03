package aws

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

const appScalingClock = "2006-01-02T15:04:05"

func (s *ApplicationScaling) putSchedule(ctx context.Context, tx *appScalingWrite, t appScalingTarget, input map[string]any, now time.Time) error {
	if err := appScalingOnly(input, "ServiceNamespace", "ResourceId", "ScalableDimension", "ScheduledActionName", "Schedule", "Timezone", "ScalableTargetAction"); err != nil {
		return err
	}
	name := appScalingText(input, "ScheduledActionName")
	if !appScalingName(name) {
		return aspInvalid("A scheduled action needs a printable local name of up to 128 characters.")
	}
	if tz, ok := input["Timezone"]; ok && tz != "UTC" && tz != "Etc/UTC" {
		return aspInvalid("One-time local schedules use UTC.")
	}
	var uid string
	var at, created int64
	var lower, upper sql.NullInt64
	var executed bool
	err := tx.QueryRowContext(ctx, `SELECT uid,at_ms,min_cap,max_cap,created_ms,executed FROM aws_app_scaling_schedules WHERE target_uid=? AND name=?`, t.UID, name).Scan(&uid, &at, &lower, &upper, &created, &executed)
	create := errors.Is(err, sql.ErrNoRows)
	if err != nil && !create {
		return err
	}
	if text, ok := input["Schedule"].(string); ok {
		clock := strings.TrimSuffix(strings.TrimPrefix(text, "at("), ")")
		dt, err := time.Parse(appScalingClock, clock)
		if err != nil || text != "at("+dt.Format(appScalingClock)+")" || dt.Year() < 1970 || dt.Year() > 9999 {
			return aspInvalid("Expected a single UTC at(YYYY-MM-DDTHH:MM:SS) instant.")
		}
		if at != dt.UnixMilli() {
			at = dt.UnixMilli()
			executed = false
		}
	}
	if at == 0 || (at <= now.UnixMilli() && !executed) {
		return aspInvalid("A new scheduled action requires a future UTC instant.")
	}
	if fields, ok := input["ScalableTargetAction"].(map[string]any); ok {
		if len(fields) == 0 {
			return aspInvalid("Provide a minimum or maximum for the scheduled action.")
		}
		if err = appScalingOnly(fields, "MinCapacity", "MaxCapacity"); err != nil {
			return err
		}
		lo, err := appScalingBound(fields, "MinCapacity", 0)
		if err != nil {
			return err
		}
		hi, err := appScalingBound(fields, "MaxCapacity", 0)
		if err != nil {
			return err
		}
		lower = sql.NullInt64{Int64: lo, Valid: lo != 0}
		upper = sql.NullInt64{Int64: hi, Valid: hi != 0}
	}
	if !lower.Valid && !upper.Valid {
		return aspInvalid("A new action requires a minimum or maximum capacity.")
	}
	lo, hi := t.Min, t.Max
	if lower.Valid {
		lo = lower.Int64
	}
	if upper.Valid {
		hi = upper.Int64
	}
	if lo > hi {
		return aspInvalid("Scheduled bounds must be ordered with the current target bounds.")
	}
	if create {
		var count int
		if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM aws_app_scaling_schedules WHERE target_uid=?`, t.UID).Scan(&count); err != nil {
			return err
		}
		if count >= 50 {
			return aspFailure{"LimitExceededException", "Local quota is 50 scheduled actions per target."}
		}
		uid, err = ssmNewCommandID()
		if err != nil {
			return err
		}
		created = now.UnixMilli()
		err = appScalingExec(ctx, tx, `INSERT INTO aws_app_scaling_schedules(target_uid,name,uid,at_ms,min_cap,max_cap,created_ms) VALUES(?,?,?,?,?,?,?)`, t.UID, name, uid, at, lower, upper, created)
	} else {
		err = appScalingExec(ctx, tx, `UPDATE aws_app_scaling_schedules SET at_ms=?,min_cap=?,max_cap=?,executed=? WHERE target_uid=? AND name=? AND uid=?`, at, lower, upper, executed, t.UID, name, uid)
	}
	tx.expectSchedule(t, name, uid, at, created, lower, upper, executed)
	return err
}
