package monitoring

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/budget"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

const (
	maxPage   = 100_000 // the limit of Cloud Monitoring
	maxReply  = 10 << 20
	chunk     = 2000 // points that are read from SQLite at once
	pointJSON = 120  // bytes of a point in a reply besides its value
	maxFields = 50   // of a grouping
	maxPeriod = 104 * 7 * 24 * time.Hour
	// before is a time before that of every point.
	before = math.MinInt64 + 1
)

var listParameters = []string{"filter", "interval.startTime", "interval.endTime", "view", "orderBy", "pageSize", "pageToken",
	"aggregation.alignmentPeriod", "aggregation.perSeriesAligner", "aggregation.crossSeriesReducer", "aggregation.groupByFields",
	"secondaryAggregation.alignmentPeriod", "secondaryAggregation.perSeriesAligner", "secondaryAggregation.crossSeriesReducer", "secondaryAggregation.groupByFields"}

// readAggregation reads the parameters of an aggregation.
func readAggregation(q *rest.Request, prefix string) (*aggregation, error) {
	aligner, err := q.Enum(prefix+".perSeriesAligner", aligners)
	if err != nil {
		return nil, err
	}
	reducer, err := q.Enum(prefix+".crossSeriesReducer", reducers)
	if err != nil {
		return nil, err
	}
	a := &aggregation{aligner: strings.TrimPrefix(aligner, "ALIGN_"), reducer: strings.TrimPrefix(reducer, "REDUCE_")}
	if a.aligner == "NONE" {
		if a.reducer != "NONE" {
			return nil, rest.Invalid("%s.crossSeriesReducer needs a perSeriesAligner other than ALIGN_NONE.", prefix)
		}
		return a, nil // without an aligner the other parameters are ignored, as the reference says
	}
	var period rest.Duration
	if err := period.UnmarshalJSON([]byte(strconv.Quote(q.Query.Get(prefix + ".alignmentPeriod")))); err != nil {
		return nil, rest.Invalid("%s.alignmentPeriod must be a duration such as 60s.", prefix)
	}
	if length := time.Duration(period); length < time.Minute || length > maxPeriod || length%time.Second != 0 {
		return nil, rest.Invalid("%s.alignmentPeriod must be from 60 seconds to 104 weeks, and whole seconds in the simulator.", prefix)
	}
	a.period = time.Duration(period).Microseconds()
	if text := q.Query.Get(prefix + ".groupByFields"); text != "" && a.reducer != "NONE" {
		if err := json.Unmarshal([]byte(text), &a.fields); err != nil { // the list that ServeHTTP wrote
			return nil, err
		}
		if len(a.fields) > maxFields {
			return nil, rest.Invalid("%s.groupByFields can have at most %d fields in the simulator.", prefix, maxFields)
		}
	}
	return a, nil
}

// token is the place of the last point of a page: its time series and time.
type token struct {
	Request, Series string // hashes of what the page belongs to
	Ended           int64
}

func hash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return base64.RawURLEncoding.EncodeToString(sum[:12])
}

// page collects the time series of a reply until it is full.
type page struct {
	headers     bool // the view without points, where each time series counts as one
	size        int
	request     string
	from        *token // where the page begins
	series      []*timeSeries[any]
	last        token
	count, used int
	next        string
}

func newPage(q *rest.Request) (*page, error) {
	view, err := q.Enum("view", []string{"FULL", "HEADERS"})
	if err != nil {
		return nil, err
	}
	size := 0
	if text := q.Query.Get("pageSize"); text != "" {
		if size, err = strconv.Atoi(text); err != nil || size < 0 {
			return nil, rest.Invalid("pageSize must be a whole number that is not negative.")
		}
	}
	same := []string{}
	for _, name := range listParameters {
		if name != "pageSize" && name != "pageToken" {
			same = append(same, q.Query.Get(name))
		}
	}
	key, err := json.Marshal(same)
	if err != nil {
		return nil, err
	}
	p := &page{headers: view == "HEADERS", size: min(cmp.Or(size, maxPage), maxPage), request: hash(string(key))}
	if text := q.Query.Get("pageToken"); text != "" {
		raw, err := base64.RawURLEncoding.DecodeString(text)
		if err != nil || json.Unmarshal(raw, &p.from) != nil || p.from == nil || p.from.Request != p.request {
			return nil, rest.Invalid("The page token is not one of this list. Every other parameter must stay the same.")
		}
	}
	return p, nil
}

// begin tells up to which time the points of a time series belong to this page,
// if any do.
func (p *page) begin(key string, end int64) (int64, bool) {
	if p.from == nil {
		return end, true
	}
	if p.from.Series != hash(key) {
		return 0, false
	}
	at := p.from.Ended - 1
	p.from = nil
	return min(at, end), at > before
}

// add adds a point, of the time series of the last one if s is that one. It
// reports false when the page is full.
func (p *page) add(s *timeSeries[any], key string, began, ended int64, value any, size int) bool {
	if p.count == p.size || p.used > maxReply {
		raw, _ := json.Marshal(p.last) // cannot fail: texts and a number
		p.next = base64.RawURLEncoding.EncodeToString(raw)
		return false
	}
	if len(p.series) == 0 || p.series[len(p.series)-1] != s {
		p.series = append(p.series, s)
		p.used += len(key) + len(s.Metric.Type)
	}
	p.count++
	if p.last = (token{p.request, hash(key), ended}); p.headers {
		p.last.Ended = before
		return true
	}
	p.used += size + pointJSON
	s.Points = append(s.Points, point[any]{interval{&rest.Time{Time: time.UnixMicro(began)}, &rest.Time{Time: time.UnixMicro(ended)}}, value})
	return true
}

// stored is a time series in the database.
type stored struct {
	id  int64
	key string
	identity
}

func (id *identity) head(kind metricKind, of valueType) *timeSeries[any] {
	return &timeSeries[any]{Metric: metric{id.Metric, id.MetricLabels}, Resource: metric{id.Resource, id.ResourceLabels}, MetricKind: kind, ValueType: of}
}

// list returns the points of the selected time series, the latest first.
func (e *Engine) list(q *rest.Request) (any, error) {
	filter, err := parse(q.Query.Get("filter"), seriesObjects...)
	if err != nil {
		return nil, err
	}
	name, err := metricType(filter)
	if err != nil {
		return nil, err
	}
	if q.Query.Get("orderBy") != "" {
		return nil, rest.Invalid("orderBy must be left blank.")
	}
	var times [2]rest.Time
	for i, name := range []string{"interval.startTime", "interval.endTime"} {
		if err := times[i].UnmarshalJSON([]byte(strconv.Quote(q.Query.Get(name)))); err != nil {
			return nil, rest.Invalid("%s must be an RFC 3339 time such as 2026-01-02T03:04:05Z.", name)
		}
	}
	start, end := times[0].UnixMicro(), times[1].UnixMicro()
	if start >= end {
		return nil, rest.Invalid("interval.startTime must be before interval.endTime. A point at the start time is not in the interval.")
	}
	first, err := readAggregation(q, "aggregation")
	if err != nil {
		return nil, err
	}
	second, err := readAggregation(q, "secondaryAggregation")
	if err != nil {
		return nil, err
	}
	if first.aligner == "NONE" && second.aligner != "NONE" {
		return nil, rest.Invalid("secondaryAggregation needs an aggregation.")
	}
	p, err := newPage(q)
	if err != nil {
		return nil, err
	}
	release, err := e.reading.Take(q.Context)
	if err != nil {
		return nil, err
	}
	defer release()
	b, cancel := budget.New(q.Context)
	defer cancel()
	d, all, err := e.series(b.Context, name)
	if err != nil {
		return nil, b.Over(err)
	}
	selected := []*stored{}
	for _, s := range all {
		found, err := e.selects(b, filter, &s.identity)
		if err != nil {
			return nil, err
		}
		if found {
			selected = append(selected, s)
		}
	}
	unit := d.Unit
	if first.aligner == "NONE" {
		err = e.raw(b, p, d, selected, start, end)
	} else {
		unit = ""
		err = e.aggregated(b, p, d, selected, start, end, first, second)
	}
	if err != nil {
		return nil, b.Over(err)
	}
	if p.from != nil {
		return nil, rest.Invalid("The time series that the page token names is gone. Begin again with the first page.")
	}
	return struct {
		TimeSeries []*timeSeries[any] `json:"timeSeries,omitempty"`
		Next       string             `json:"nextPageToken,omitempty"`
		Unit       string             `json:"unit,omitempty"`
	}{p.series, p.next, unit}, nil
}

// series returns the descriptor and the time series of a metric.
func (e *Engine) series(ctx context.Context, name string) (d *descriptor, all []*stored, err error) {
	err = e.inside(ctx, func(tx *sql.Tx) error {
		if d, err = e.descriptor(tx, name); err != nil {
			return err
		}
		if d == nil {
			return noMetric(name)
		}
		rows, err := tx.QueryContext(ctx, "SELECT id, identity FROM gcp_metric_series WHERE project=? AND type=? ORDER BY identity", e.api.Config.Project, name)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			s := &stored{}
			if err := rows.Scan(&s.id, &s.key); err != nil {
				return err
			}
			if err := json.Unmarshal([]byte(s.key), &s.identity); err != nil {
				return err
			}
			s.Metric = name
			all = append(all, s)
		}
		return rows.Err()
	})
	return d, all, err
}

var errFull = errors.New("the page is full")

// raw fills a page with the points as they were written.
func (e *Engine) raw(b *budget.Budget, p *page, d *descriptor, all []*stored, start, end int64) error {
	for _, s := range all {
		until, some := p.begin(s.key, end)
		if !some {
			continue
		}
		most := p.size - p.count + 1 // one more tells whether there is a next page
		if p.headers {
			most = 1
		}
		head := s.head(d.MetricKind, d.ValueType)
		if err := e.points(b, s.id, start, until, most, func(began, ended int64, value []byte) error {
			if !p.add(head, s.key, began, ended, json.RawMessage(value), len(value)) {
				return errFull
			}
			return nil
		}); errors.Is(err, errFull) {
			return nil
		} else if err != nil {
			return err
		}
	}
	return nil
}

// points calls each for points of a time series after one time and up to
// another, the latest first, and at most this many. No SQLite transaction stays
// open while each looks at a point.
func (e *Engine) points(b *budget.Budget, id, after, until int64, most int, each func(began, ended int64, value []byte) error) error {
	type point struct {
		began, ended int64
		value        []byte
	}
	for most > 0 {
		found, limit := []point{}, min(most, chunk)
		if err := e.inside(b.Context, func(tx *sql.Tx) error {
			rows, err := tx.QueryContext(b.Context, "SELECT began, ended, value FROM gcp_metric_points WHERE series=? AND ended>? AND ended<=? ORDER BY ended DESC LIMIT ?", id, after, until, limit)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var p point
				if err := rows.Scan(&p.began, &p.ended, &p.value); err != nil {
					return err
				}
				if err := b.Spend(len(p.value) + rowBytes); err != nil {
					return err
				}
				found = append(found, p)
			}
			return rows.Err()
		}); err != nil {
			return err
		}
		for _, p := range found {
			if err := each(p.began, p.ended, p.value); err != nil {
				return err
			}
		}
		if len(found) < limit {
			return nil
		}
		most, until = most-limit, found[limit-1].ended-1
	}
	return nil
}

// aggregated fills a page with points that are computed from the stored ones.
// Every page computes all of them.
func (e *Engine) aggregated(b *budget.Budget, p *page, d *descriptor, all []*stored, start, end int64, first, second *aggregation) error {
	steps := []*aggregation{first}
	if second.aligner != "NONE" {
		steps = append(steps, second)
	}
	// The first period of the last step can begin before the interval, and what
	// it reads has periods of its own.
	divisions, from := make([]periods, len(steps)), start
	for i := len(steps) - 1; i >= 0; i-- {
		divisions[i] = newPeriods(from, end, steps[i].period)
		if from = divisions[i].begin; divisions[i].n > maxPeriods {
			return rest.Invalid("The interval has more than %d alignment periods. Make it shorter, or the periods longer.", maxPeriods)
		}
	}
	rows := []*row{}
	for _, s := range all {
		r := &row{identity: s.identity, kind: d.MetricKind, of: d.ValueType}
		collect := func(began, ended int64, value []byte) error {
			v, err := readSample(value)
			r.points = append(r.points, reading{began, ended, v})
			return err
		}
		if err := e.points(b, s.id, from, end, math.MaxInt, collect); err != nil {
			return err
		}
		if len(r.points) == 0 {
			continue
		}
		// The point before the first period tells what a counter began with.
		if err := e.points(b, s.id, before, from, 1, collect); err != nil {
			return err
		}
		slices.Reverse(r.points)
		rows = append(rows, r)
	}
	for i, step := range steps {
		var err error
		if rows, err = step.apply(b, rows, divisions[i]); err != nil {
			return err
		}
	}
	for _, r := range rows {
		key, err := json.Marshal(r.identity)
		if err != nil {
			return err
		}
		until, some := p.begin(string(key), end)
		if !some {
			continue
		}
		head := r.head(r.kind, r.of)
		for _, at := range slices.Backward(r.points) {
			if at.ended > until {
				continue
			}
			value, size := at.value(r.of), 0
			if at.d != nil {
				size = 8 * len(at.d.Buckets) // about
			}
			if !p.add(head, string(key), at.began, at.ended, value, size) {
				return nil
			}
			if p.headers {
				break
			}
		}
	}
	return nil
}
