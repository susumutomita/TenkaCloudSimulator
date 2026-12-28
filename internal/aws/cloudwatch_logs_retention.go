package aws

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"slices"
	"time"
)

// logsRetentionDays are the values of PutRetentionPolicy.
var logsRetentionDays = []int{1, 3, 5, 7, 14, 30, 60, 90, 120, 150, 180, 365, 400, 545, 731, 1096, 1827, 2192, 2557, 2922, 3288, 3653}

const logsDay = int64(24 * time.Hour / time.Millisecond)

// SetRetention limits how long a group keeps its events. Without days they stay.
func (s *CloudWatchLogsStore) SetRetention(ctx context.Context, region, group string, days *int) error {
	if err := validLogsRegion(region); err != nil {
		return err
	}
	if !logsGroupName.MatchString(group) {
		return logsInvalid("Invalid log group name.")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.setRetentionTx(ctx, tx, region, group, days); err != nil {
		return err
	}
	return tx.Commit()
}

func logsRetention(days int) error {
	if !slices.Contains(logsRetentionDays, days) {
		return logsInvalid("The retention in days must be one of 1, 3, 5, 7, 14, 30, 60, 90, 120, 150, 180, 365, 400, 545, 731, 1096, 1827, 2192, 2557, 2922, 3288 and 3653.")
	}
	return nil
}

func (s *CloudWatchLogsStore) setRetentionTx(ctx context.Context, tx *sql.Tx, region, group string, days *int) error {
	if days != nil {
		if err := logsRetention(*days); err != nil {
			return err
		}
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM aws_logs_groups WHERE region=? AND name=?)", region, group).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return logsMissing()
	}
	if days == nil {
		_, err := tx.ExecContext(ctx, "DELETE FROM aws_logs_retention WHERE region=? AND name=?", region, group)
		return err
	}
	return logsExactlyOne(tx.ExecContext(ctx, "INSERT INTO aws_logs_retention(region,name,days) VALUES(?,?,?) ON CONFLICT(region,name) DO UPDATE SET days=excluded.days", region, group, *days))
}

// logsOldest is the earliest timestamp that a group keeps, or 0.
func logsOldest(ctx context.Context, tx *sql.Tx, region, group string, now int64) (int64, error) {
	var days int64
	err := tx.QueryRowContext(ctx, "SELECT days FROM aws_logs_retention WHERE region=? AND name=?", region, group).Scan(&days)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return now - days*logsDay, err
}

// ExpireEvents removes the events that are older than the retention of their group.
func (s *CloudWatchLogsStore) ExpireEvents(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM aws_logs_events WHERE id IN (SELECT e.id FROM aws_logs_retention r
 JOIN aws_logs_events e ON e.region=r.region AND e.group_name=r.name WHERE e.timestamp<?-r.days*?)`, s.now().UnixMilli(), logsDay)
	return err
}

// RetentionLoop applies the retention of the groups now and every tick until
// ctx ends. A failure removes nothing and is tried again.
func (s *CloudWatchLogsStore) RetentionLoop(ctx context.Context, tick time.Duration) {
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	for {
		if err := s.ExpireEvents(ctx); err != nil && ctx.Err() == nil {
			slog.Error("CloudWatch Logs retention could not be applied", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
