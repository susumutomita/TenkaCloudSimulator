package catalog

import (
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"
)

// DescribeEvents reports what the RDS operations of this simulator did. An
// operation stores its events in its own transaction. Texts and categories are
// those of "Amazon RDS event categories and event messages", under the event
// ID that the page gives them; an operation without a text there records none.
// An event that becomes true later, when a transition ends on the engine
// clock, is stored with that time and is not shown before it.

const (
	rdsEventSchema = `CREATE TABLE IF NOT EXISTS aws_rds_events(
		seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, at_ms INTEGER NOT NULL,
		arn TEXT NOT NULL, source_type TEXT NOT NULL, source TEXT NOT NULL,
		category TEXT NOT NULL, message TEXT NOT NULL);
		CREATE INDEX IF NOT EXISTS aws_rds_events_by_time ON aws_rds_events(region, at_ms)`
	// rdsEventWindow is "for the past 14 days" of DescribeEvents, and
	// rdsEventDuration its default Duration, in minutes.
	rdsEventWindow   = 14 * 24 * time.Hour
	rdsEventDuration = 60
	// rdsEventLimit is a simulator limit per Region; the oldest events go.
	rdsEventLimit = 1000
)

var (
	rdsEventTexts = map[string][2]string{
		"RDS-EVENT-0003": {"deletion", "DB instance deleted."},
		"RDS-EVENT-0004": {"availability", "DB instance shutdown."},
		"RDS-EVENT-0005": {"creation", "DB instance created."},
		"RDS-EVENT-0006": {"availability", "DB instance restarted."},
		"RDS-EVENT-0037": {"configuration change", "Updated parameter %s to %s with apply method %s."},
		"RDS-EVENT-0040": {"creation", "Creating manual snapshot."},
		"RDS-EVENT-0041": {"deletion", "Deleted user snapshot."},
		"RDS-EVENT-0042": {"creation", "Manual snapshot created."},
		"RDS-EVENT-0043": {"restoration", "Restored from snapshot %s."},
		"RDS-EVENT-0074": {"backup", "Creating manual cluster snapshot."},
		"RDS-EVENT-0075": {"backup", "Manual cluster snapshot created."},
		"RDS-EVENT-0087": {"notification", "DB instance stopped."},
		"RDS-EVENT-0150": {"notification", "DB cluster stopped."},
		"RDS-EVENT-0151": {"notification", "DB cluster started."},
		"RDS-EVENT-0153": {"notification", "DB cluster is being started due to it exceeding the maximum allowed time being stopped."},
		"RDS-EVENT-0154": {"notification", "DB instance is being started due to it exceeding the maximum allowed time being stopped."},
		"RDS-EVENT-0170": {"creation", "DB cluster created."},
		"RDS-EVENT-0171": {"deletion", "DB cluster deleted."},
	}
	rdsEventSources = map[string]string{"dbInstance": "db-instance", "dbCluster": "db-cluster", "dbSnapshot": "db-snapshot", "dbClusterSnapshot": "db-cluster-snapshot",
		"dbParameterGroup": "db-parameter-group"}
	// rdsEventsOf lists the events of an operation and how long after it each
	// one becomes true. An operation listed here also takes back the events
	// that its resource still expected.
	rdsEventsOf = map[string][]struct {
		id    string
		after time.Duration
	}{
		"CreateDBInstance":              {{"RDS-EVENT-0005", docdbTransitionMS * time.Millisecond}},
		"RebootDBInstance":              {{"RDS-EVENT-0004", 0}, {"RDS-EVENT-0006", docdbTransitionMS * time.Millisecond}},
		"StopDBInstance":                {{"RDS-EVENT-0087", 0}, {"RDS-EVENT-0154", rdsStopLimit}},
		"StartDBInstance":               {},
		"DeleteDBInstance":              {{"RDS-EVENT-0003", 0}},
		"CreateDBSnapshot":              {{"RDS-EVENT-0040", 0}, {"RDS-EVENT-0042", rdsSnapshotTransition}},
		"DeleteDBSnapshot":              {{"RDS-EVENT-0041", 0}},
		"CreateDBCluster":               {{"RDS-EVENT-0170", docdbTransitionMS * time.Millisecond}},
		"RestoreDBClusterFromSnapshot":  {{"RDS-EVENT-0170", docdbTransitionMS * time.Millisecond}},
		"RestoreDBClusterToPointInTime": {{"RDS-EVENT-0170", docdbTransitionMS * time.Millisecond}},
		"StopDBCluster": {{"RDS-EVENT-0150", docdbTransitionMS * time.Millisecond}, {"RDS-EVENT-0153", docdbTransitionMS*time.Millisecond + docdbAutoStart},
			{"RDS-EVENT-0151", 2*docdbTransitionMS*time.Millisecond + docdbAutoStart}},
		"StartDBCluster":          {{"RDS-EVENT-0151", docdbTransitionMS * time.Millisecond}},
		"DeleteDBCluster":         {{"RDS-EVENT-0171", 0}},
		"CreateDBClusterSnapshot": {{"RDS-EVENT-0074", 0}, {"RDS-EVENT-0075", docdbTransitionMS * time.Millisecond}},
	}
)

// rdsEvent stores one event of a resource, and drops what is older than the
// window or beyond the limit.
func (q *request) rdsEvent(tx *sql.Tx, r row, after time.Duration, id string, values ...any) error {
	text, now := rdsEventTexts[id], q.now()
	message := text[1]
	if len(values) > 0 {
		message = fmt.Sprintf(message, values...)
	}
	if _, err := tx.ExecContext(q.ctx, "INSERT INTO aws_rds_events(region,at_ms,arn,source_type,source,category,message) VALUES(?,?,?,?,?,?,?)",
		r.Region, now.Add(after).UnixMilli(), r.ARN, rdsEventSources[r.Kind], r.Name, text[0], message); err != nil {
		return err
	}
	_, err := tx.ExecContext(q.ctx, `DELETE FROM aws_rds_events WHERE region=?1 AND (at_ms<?2 OR seq IN
		(SELECT seq FROM aws_rds_events WHERE region=?1 ORDER BY at_ms DESC, seq DESC LIMIT -1 OFFSET ?3))`, r.Region, now.Add(-rdsEventWindow).UnixMilli(), rdsEventLimit)
	return err
}

// rdsEvents stores the events of an operation on r, in its transaction. A
// record without a lifecycle is never created completely, so its creation is
// no event, and AWS documents the deletion event of a DB cluster only for the
// engines that have a lifecycle here.
func (q *request) rdsEvents(tx *sql.Tx, r row, operation string) error {
	events, listed := rdsEventsOf[operation]
	if r.Service != "rds" || !listed {
		return nil
	}
	if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_rds_events WHERE region=? AND arn=? AND at_ms>?", r.Region, r.ARN, q.now().UnixMilli()); err != nil {
		return err
	}
	tracked := auroraTracked(r.Document) || docdbTracked(r.Document)
	for _, event := range events {
		switch event.id {
		case "RDS-EVENT-0005", "RDS-EVENT-0170", "RDS-EVENT-0171":
			if !tracked {
				continue
			}
		}
		if err := q.rdsEvent(tx, r, event.after, event.id); err != nil {
			return err
		}
	}
	return nil
}

func rdsDescribeEventsInput(input map[string]any) error {
	_ = rdsNoFilters(input)
	if _, given := input["Filters"]; given {
		return invalid("Filters is not supported: the API reference states that DescribeEvents does not support it currently.")
	}
	lowerMember(input, "SourceIdentifier")
	_, named := input["SourceIdentifier"]
	if _, typed := input["SourceType"]; named && !typed {
		return invalid("SourceType is required with SourceIdentifier.")
	}
	start, starts := input["StartTime"].(time.Time)
	end, ends := input["EndTime"].(time.Time)
	if starts && ends && end.Before(start) {
		return invalid("EndTime must not be before StartTime.")
	}
	if minutes, given := input["Duration"].(int64); given && (starts || minutes < 1 || minutes > int64(rdsEventWindow/time.Minute)) {
		return invalid("Duration is 1 to %d minutes and cannot be combined with StartTime.", int64(rdsEventWindow/time.Minute))
	}
	return rdsMaxRecords(input)
}

// rdsDescribeEvents lists the events of an interval, oldest first.
func rdsDescribeEvents(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	now := q.now()
	end := now
	if given, ok := q.input["EndTime"].(time.Time); ok && given.Before(now) {
		end = given
	}
	start, given := q.input["StartTime"].(time.Time)
	if !given {
		minutes, ok := q.input["Duration"].(int64)
		if !ok {
			minutes = rdsEventDuration
		}
		start = end.Add(-time.Duration(minutes) * time.Minute)
	}
	where := []string{"region=?", "at_ms>=?", "at_ms>=?", "at_ms<=?"}
	args := []any{q.region, start.UnixMilli(), now.Add(-rdsEventWindow).UnixMilli(), end.UnixMilli()}
	for member, column := range map[string]string{"SourceType": "source_type", "SourceIdentifier": "source"} {
		if value, given := q.input[member]; given {
			where, args = append(where, column+"=?"), append(args, value)
		}
	}
	scope := fingerprint(q.input, "Marker", "MaxRecords")
	if token, given := q.input["Marker"].(string); given && token != "" {
		after, ok := pageAfter(token, q.op.Name, q.region, scope)
		if !ok {
			return nil, &fault{kind: "token", message: "Invalid pagination token for this request."}
		}
		var at int64
		if err := q.readStore().QueryRow("SELECT at_ms FROM aws_rds_events WHERE seq=?", after).Scan(&at); err != nil {
			return nil, missingAs(err, &fault{kind: "token", message: "The event that this pagination token continues after is no longer stored."})
		}
		where, args = append(where, "(at_ms, seq)>(?,?)"), append(args, at, after)
	}
	rows, err := q.readStore().Query("SELECT seq,at_ms,arn,source_type,source,category,message FROM aws_rds_events WHERE "+strings.Join(where, " AND ")+" ORDER BY at_ms, seq", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	limit := 100
	if n, given := q.input["MaxRecords"].(int64); given {
		limit = int(n)
	}
	categories, _ := q.input["EventCategories"].([]any)
	listed, last, out := []any{}, int64(0), map[string]any{}
	for rows.Next() {
		var seq, at int64
		var arn, kind, source, category, message string
		if err := rows.Scan(&seq, &at, &arn, &kind, &source, &category, &message); err != nil {
			return nil, err
		}
		if len(categories) > 0 && !slices.Contains(categories, any(category)) {
			continue
		}
		if len(listed) == limit {
			out["Marker"] = pageToken(q.op.Name, q.region, scope, last)
			break
		}
		listed = append(listed, map[string]any{"SourceIdentifier": source, "SourceType": kind, "SourceArn": arn, "Message": message,
			"EventCategories": []any{category}, "Date": time.UnixMilli(at).UTC().Format("2006-01-02T15:04:05.000Z")})
		last = seq
	}
	out["Events"] = listed
	return out, rows.Err()
}
