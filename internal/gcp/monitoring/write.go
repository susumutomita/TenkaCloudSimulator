package monitoring

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

const schema = `CREATE TABLE IF NOT EXISTS gcp_metric_descriptors(
 project TEXT NOT NULL, type TEXT NOT NULL, document BLOB NOT NULL, PRIMARY KEY(project, type));
CREATE TABLE IF NOT EXISTS gcp_metric_series(
 id INTEGER PRIMARY KEY, project TEXT NOT NULL, type TEXT NOT NULL, identity TEXT NOT NULL, began INTEGER NOT NULL, ended INTEGER NOT NULL,
 UNIQUE(project, type, identity), FOREIGN KEY(project, type) REFERENCES gcp_metric_descriptors(project, type) ON DELETE CASCADE);
CREATE INDEX IF NOT EXISTS gcp_metric_series_ended ON gcp_metric_series(ended);
CREATE TABLE IF NOT EXISTS gcp_metric_points(
 series INTEGER NOT NULL REFERENCES gcp_metric_series(id) ON DELETE CASCADE, ended INTEGER NOT NULL, began INTEGER NOT NULL, size INTEGER NOT NULL, value BLOB NOT NULL,
 PRIMARY KEY(series, ended)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS gcp_metric_points_ended ON gcp_metric_points(ended, size)`

const (
	maxWrite  = 200 // the limits of Cloud Monitoring for a request to write,
	oldest    = 25 * time.Hour
	newest    = 5 * time.Minute
	apart     = 5 * time.Second      // and for the points of a time series
	retention = 730 * 24 * time.Hour // 24 months
	maxSeries = 1000                 // local bounds from here on
	maxPoints = 100_000
	maxBytes  = 64 << 20
	rowBytes  = 64             // what a point takes besides its value
	idle      = 24 * time.Hour // after which a time series makes room for a new one
)

// inside runs work in a SQLite transaction.
func (e *Engine) inside(ctx context.Context, work func(*sql.Tx) error) error {
	tx, err := e.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := work(tx); err != nil {
		return err
	}
	return tx.Commit()
}

const unread = "the simulator reads only the members in its Cloud Monitoring reference."

type metric struct {
	Type   string     `json:"type"`
	Labels rest.Texts `json:"labels,omitempty"`
}

type interval struct {
	Start *rest.Time `json:"startTime,omitempty"`
	End   *rest.Time `json:"endTime,omitempty"`
}

type point[V any] struct {
	Interval interval `json:"interval"`
	Value    V        `json:"value"`
}

// timeSeries is a TimeSeries message.
type timeSeries[V any] struct {
	Metric      metric     `json:"metric"`
	Resource    metric     `json:"resource"` // a MonitoredResource has the same form
	MetricKind  metricKind `json:"metricKind,omitempty"`
	ValueType   valueType  `json:"valueType,omitempty"`
	Points      []point[V] `json:"points,omitempty"`
	Unit        string     `json:"unit,omitempty"`
	Description string     `json:"description,omitempty"`
	Metadata    any        `json:"metadata,omitempty"` // ignored, as the reference says
}

// addition is one time series of a request with its new point, checked as far
// as that needs no other data.
type addition struct {
	*timeSeries[*typedValue]
	identity     string
	began, ended int64 // microseconds since 1970
	value        []byte
}

func (e *Engine) check(given *timeSeries[*typedValue], now time.Time) (*addition, error) {
	if len(given.Points) != 1 || given.Points[0].Value == nil || given.Points[0].Interval.End == nil {
		return nil, rest.Invalid("A time series must have exactly one point, with a value and interval.endTime.")
	}
	at, a := given.Points[0], &addition{timeSeries: given}
	kind, err := at.Value.check()
	if err != nil {
		return nil, err
	}
	if given.ValueType = cmp.Or(given.ValueType, kind); given.ValueType != kind {
		return nil, rest.Invalid("The valueType is %s, but the value of the point is %s.", given.ValueType, kind)
	}
	if a.value, err = json.Marshal(at.Value); err != nil {
		return nil, err
	}
	end := at.Interval.End.Time
	if end.Before(now.Add(-oldest)) || end.After(now.Add(newest)) {
		return nil, rest.Invalid("The end time of a point must not be more than 25 hours in the past or 5 minutes in the future.")
	}
	a.began, a.ended = end.UnixMicro(), end.UnixMicro()
	if at.Interval.Start != nil {
		if a.began = at.Interval.Start.UnixMicro(); a.began > a.ended {
			return nil, rest.Invalid("The start time of a point must not be after its end time.")
		}
	}
	labels := resourceLabels(given.Resource.Type)
	if labels == nil {
		return nil, rest.Invalid("The simulator has no monitored resource of the type %.64q. Points of user-defined metrics can have those that monitoredResourceDescriptors.list returns.", given.Resource.Type)
	}
	id := identity{MetricLabels: rest.Texts{}, Resource: given.Resource.Type, ResourceLabels: rest.Texts{"project_id": e.api.Config.Project}}
	for key, text := range given.Resource.Labels {
		if !slices.Contains(labels, key) || len(text) > maxLabelValue || key == "project_id" && text != e.api.Config.Project && text != e.number {
			return nil, rest.Invalid("The label %.64q of the resource is not one of the type %s, or its value is not valid.", key, given.Resource.Type)
		}
		if key != "project_id" {
			id.ResourceLabels[key] = text
		}
	}
	if len(id.ResourceLabels) != len(labels) {
		return nil, rest.Invalid("The resource must have all labels of the type %s: %v.", given.Resource.Type, labels)
	}
	if len(given.Unit) > maxText || len(given.Description) > maxText {
		return nil, rest.Invalid("The unit or the description of the metric is longer than %d bytes.", maxText)
	}
	for key, text := range given.Metric.Labels {
		if len(key) > maxLabelKey || !labelKey.MatchString(key) || len(text) > maxLabelValue {
			return nil, rest.Invalid("The key of a label must have at most %d letters, digits and underscores, and its value at most %d bytes.", maxLabelKey, maxLabelValue)
		}
		if text != "" { // the same as no label
			id.MetricLabels[key] = text
		}
	}
	key, err := json.Marshal(id)
	a.identity = string(key)
	return a, err
}

// write adds a point to each of several time series. As in Cloud Monitoring,
// those that are not valid do not stop the others.
func (e *Engine) write(q *rest.Request) (any, error) {
	var body struct {
		TimeSeries []timeSeries[*typedValue] `json:"timeSeries"`
	}
	if err := q.Decode("CreateTimeSeriesRequest", unread, &body); err != nil {
		return nil, err
	}
	if n := len(body.TimeSeries); n == 0 || n > maxWrite {
		return nil, rest.Invalid("timeSeries must have 1 to %d time series.", maxWrite)
	}
	failures := []*rest.Error{}
	failed := func(err error) error {
		var refusal *rest.Error
		if !errors.As(err, &refusal) {
			return err
		}
		failures = append(failures, refusal)
		return nil
	}
	additions := []*addition{}
	for i := range body.TimeSeries {
		a, err := e.check(&body.TimeSeries[i], q.Now)
		if err == nil {
			additions = append(additions, a)
		} else if err := failed(err); err != nil {
			return nil, err
		}
	}
	if err := e.inside(q.Context, func(tx *sql.Tx) error {
		known, seen := map[string]*descriptor{}, map[[2]string]bool{}
		for _, a := range additions {
			key := [2]string{a.Metric.Type, a.identity}
			err := error(nil)
			if seen[key] {
				err = rest.Invalid("A request can have only one point for a time series.")
			} else {
				err = e.add(tx, a, additions, known, q.Now)
			}
			seen[key] = true
			if err := failed(err); err != nil {
				return err
			}
		}
		return e.trim(tx, q.Now)
	}); err != nil {
		return nil, err
	}
	if len(failures) == 0 {
		return struct{}{}, nil
	}
	first := *failures[0]
	first.Message = "One or more time series could not be written: " + first.Message
	reasons := []any{}
	for _, f := range failures {
		code := map[string]int{"INVALID_ARGUMENT": 3, "RESOURCE_EXHAUSTED": 8}[f.Status]
		reasons = append(reasons, map[string]any{"status": map[string]any{"code": code, "message": f.Message}, "pointCount": 1})
	}
	first.Details = []any{map[string]any{"@type": "type.googleapis.com/google.monitoring.v3.CreateTimeSeriesSummary",
		"totalPointCount": len(body.TimeSeries), "successPointCount": len(body.TimeSeries) - len(failures), "errors": reasons}}
	return nil, &first
}

// add stores one point if it passes all checks. A metric that has no descriptor
// gets one, also when there is no room for the time series. known are the
// descriptors that the request has used.
func (e *Engine) add(tx *sql.Tx, a *addition, all []*addition, known map[string]*descriptor, now time.Time) error {
	d, isNew, err := known[a.Metric.Type], false, error(nil)
	if d == nil {
		d, err = e.descriptor(tx, a.Metric.Type)
	}
	if err == nil && d == nil {
		isNew = true
		d, err = implied(a, all)
	}
	if err == nil {
		err = d.accepts(a)
	}
	if err == nil && isNew {
		err = e.keep(tx, d, true)
	}
	if err != nil {
		return err
	}
	known[a.Metric.Type] = d
	var id, began, ended int64
	switch err := tx.QueryRow("SELECT id, began, ended FROM gcp_metric_series WHERE project=? AND type=? AND identity=?", e.api.Config.Project, d.Type, a.identity).Scan(&id, &began, &ended); {
	case errors.Is(err, sql.ErrNoRows):
		if id, err = e.newSeries(tx, a, now); err != nil {
			return err
		}
	case err != nil:
		return err
	case a.ended <= ended:
		return rest.Invalid("The point is not later than the last one of its time series. Points must be written in the order of time.")
	case a.ended < ended+apart.Microseconds():
		return rest.Invalid("The points of a time series must be at least 5 seconds apart.")
	case d.MetricKind == "CUMULATIVE" && a.began != began && a.began < ended+time.Millisecond.Microseconds():
		return rest.Invalid("The start time of a cumulative point must be that of the point before, or at least a millisecond after its end time.")
	}
	if a.Unit != "" && d.Unit == "" {
		d.Unit = a.Unit
		if err := e.keep(tx, d, false); err != nil {
			return err
		}
	}
	if _, err := tx.Exec("UPDATE gcp_metric_series SET began=?, ended=? WHERE id=?", a.began, a.ended, id); err != nil {
		return err
	}
	_, err = tx.Exec("INSERT INTO gcp_metric_points(series, ended, began, size, value) VALUES(?,?,?,?,?)", id, a.ended, a.began, len(a.value)+rowBytes, a.value)
	return err
}

// implied is the descriptor of a metric that a request is the first to name. It
// has the labels of all its time series in this request.
func implied(a *addition, all []*addition) (*descriptor, error) {
	d := &descriptor{Type: a.Metric.Type, MetricKind: cmp.Or(a.MetricKind, "GAUGE"), ValueType: a.ValueType, Unit: a.Unit, Description: cmp.Or(a.Description, "Auto created custom metric.")}
	for _, other := range all {
		if other.Metric.Type == d.Type {
			for key := range other.Metric.Labels {
				if !d.has(key) {
					d.Labels = append(d.Labels, label{Key: key})
				}
			}
		}
	}
	slices.SortFunc(d.Labels, func(a, b label) int { return cmp.Compare(a.Key, b.Key) })
	return d, d.check()
}

// accepts checks a point against the descriptor of its metric.
func (d *descriptor) accepts(a *addition) error {
	kind := cmp.Or(a.MetricKind, d.MetricKind)
	switch {
	case kind != d.MetricKind || a.ValueType != d.ValueType:
		return rest.Invalid("The metric %s is %s with values of the type %s, not %s with %s.", d.Type, d.MetricKind, d.ValueType, kind, a.ValueType)
	case a.Unit != "" && d.Unit != "" && a.Unit != d.Unit:
		return rest.Invalid("The metric %s has another unit.", d.Type)
	case kind == "GAUGE" && a.began != a.ended:
		return rest.Invalid("The start time of a point of a GAUGE metric must be its end time, or absent.")
	case kind == "CUMULATIVE" && a.began == a.ended:
		return rest.Invalid("A point of a CUMULATIVE metric must have a start time before its end time.")
	}
	for key, text := range a.Metric.Labels {
		i := slices.IndexFunc(d.Labels, func(l label) bool { return l.Key == key })
		if i < 0 {
			return rest.Invalid("The metric %s has no label %.100q. Add it with metricDescriptors.create.", d.Type, key)
		}
		_, number := strconv.ParseInt(text, 10, 64)
		if of := d.Labels[i].ValueType; text != "" && (of == "INT64" && number != nil || of == "BOOL" && text != "true" && text != "false") {
			return rest.Invalid("The value of the label %s must be of the type %s.", key, of)
		}
	}
	return nil
}

// newSeries makes a time series. When there are too many, the one that has been
// idle for the longest time goes.
func (e *Engine) newSeries(tx *sql.Tx, a *addition, now time.Time) (int64, error) {
	var n int
	if err := tx.QueryRow("SELECT count(*) FROM gcp_metric_series").Scan(&n); err != nil {
		return 0, err
	}
	if n >= maxSeries {
		result, err := tx.Exec("DELETE FROM gcp_metric_series WHERE id=(SELECT id FROM gcp_metric_series WHERE ended<? ORDER BY ended LIMIT 1)", now.Add(-idle).UnixMicro())
		if err != nil {
			return 0, err
		}
		if gone, err := result.RowsAffected(); err != nil {
			return 0, err
		} else if gone == 0 {
			return 0, rest.Exhausted("The simulator stores at most %d time series that had a point in the last 24 hours. Delete a metric descriptor, or use fewer values of labels.", maxSeries)
		}
	}
	result, err := tx.Exec("INSERT INTO gcp_metric_series(project, type, identity, began, ended) VALUES(?,?,?,?,?)", e.api.Config.Project, a.Metric.Type, a.identity, a.began, a.ended)
	if err != nil {
		return 0, err
	}
	return result.LastInsertId()
}

// trim forgets the oldest points once there are too many or they are too old,
// and the time series that have none left.
func (e *Engine) trim(tx *sql.Tx, now time.Time) error {
	result, err := tx.Exec("DELETE FROM gcp_metric_points WHERE ended<?", now.Add(-retention).UnixMicro())
	if err != nil {
		return err
	}
	gone, err := result.RowsAffected()
	if err != nil {
		return err
	}
	for {
		var points, bytes int
		if err := tx.QueryRow("SELECT count(*), coalesce(sum(size), 0) FROM gcp_metric_points").Scan(&points, &bytes); err != nil {
			return err
		}
		if points <= maxPoints && bytes <= maxBytes {
			break
		}
		// A tenth at a time, so that not every request has to make room.
		if _, err := tx.Exec("DELETE FROM gcp_metric_points WHERE ended<=(SELECT ended FROM gcp_metric_points ORDER BY ended LIMIT 1 OFFSET ?)", points/10); err != nil {
			return err
		}
		gone++
	}
	if gone > 0 {
		_, err = tx.Exec("DELETE FROM gcp_metric_series WHERE NOT EXISTS (SELECT 1 FROM gcp_metric_points WHERE series=id)")
	}
	return err
}
