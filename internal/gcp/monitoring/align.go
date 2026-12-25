package monitoring

import (
	"encoding/json"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/budget"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// The names of the enums, each at the place of its number.
var (
	aligners = []string{"ALIGN_NONE", "ALIGN_DELTA", "ALIGN_RATE", "ALIGN_INTERPOLATE", "ALIGN_NEXT_OLDER", "", "", "", "", "", "ALIGN_MIN", "ALIGN_MAX", "ALIGN_MEAN", "ALIGN_COUNT", "ALIGN_SUM", "ALIGN_STDDEV",
		"ALIGN_COUNT_TRUE", "ALIGN_FRACTION_TRUE", "ALIGN_PERCENTILE_99", "ALIGN_PERCENTILE_95", "ALIGN_PERCENTILE_50", "ALIGN_PERCENTILE_05", "", "ALIGN_PERCENT_CHANGE", "ALIGN_COUNT_FALSE"}
	reducers = []string{"REDUCE_NONE", "REDUCE_MEAN", "REDUCE_MIN", "REDUCE_MAX", "REDUCE_SUM", "REDUCE_STDDEV", "REDUCE_COUNT", "REDUCE_COUNT_TRUE", "REDUCE_FRACTION_TRUE",
		"REDUCE_PERCENTILE_99", "REDUCE_PERCENTILE_95", "REDUCE_PERCENTILE_50", "REDUCE_PERCENTILE_05", "", "", "REDUCE_COUNT_FALSE"}
)

// operation is what an aligner does with the points of a period, and a reducer
// with those of several time series at one time.
type operation struct {
	kinds           string // of the metrics that an aligner takes
	aligns, reduces string // the types of values that each takes, none if there is no such one
	gives           string // the type of the result, that of the values if empty
}

const (
	numeric      = "INT64 DOUBLE "
	distributed  = "DISTRIBUTION "
	outputCost   = 1024 // what a point of a result takes from the budget
	pointCost    = 64   // and one that goes into it
	maxPeriods   = 20_000
	microseconds = 1_000_000 // of a second
)

var operations = map[string]operation{
	"DELTA":          {"CUMULATIVE DELTA", numeric + distributed, "", ""},
	"RATE":           {"CUMULATIVE DELTA", numeric, "", "DOUBLE"},
	"INTERPOLATE":    {"GAUGE", numeric, "", ""},
	"NEXT_OLDER":     {"GAUGE", numeric + distributed + "BOOL", "", ""},
	"MIN":            {"GAUGE DELTA", numeric, numeric, ""},
	"MAX":            {"GAUGE DELTA", numeric, numeric, ""},
	"MEAN":           {"GAUGE DELTA", numeric, numeric + distributed, "DOUBLE"},
	"SUM":            {"GAUGE DELTA", numeric + distributed, numeric + distributed, ""},
	"STDDEV":         {"GAUGE DELTA", numeric, numeric + distributed, "DOUBLE"},
	"COUNT":          {"GAUGE DELTA", numeric + "BOOL", numeric + distributed + "BOOL", "INT64"},
	"COUNT_TRUE":     {"GAUGE", "BOOL", "BOOL", "INT64"},
	"COUNT_FALSE":    {"GAUGE", "BOOL", "BOOL", "INT64"},
	"FRACTION_TRUE":  {"GAUGE", "BOOL", "BOOL", "DOUBLE"},
	"PERCENTILE_99":  {"GAUGE DELTA", distributed, numeric + distributed, "DOUBLE"},
	"PERCENTILE_95":  {"GAUGE DELTA", distributed, numeric + distributed, "DOUBLE"},
	"PERCENTILE_50":  {"GAUGE DELTA", distributed, numeric + distributed, "DOUBLE"},
	"PERCENTILE_05":  {"GAUGE DELTA", distributed, numeric + distributed, "DOUBLE"},
	"PERCENT_CHANGE": {},
}

// takes reports whether a list of names, as in an operation, has this one.
func takes(list, name string) bool { return slices.Contains(strings.Fields(list), name) }

// sample is a value to compute with: a number, 1 or 0 for true or false, or a
// distribution.
type sample struct {
	n float64
	d *distribution
}

// reading is a point in memory.
type reading struct {
	began, ended int64 // microseconds since 1970
	sample
}

// row is a time series in memory, its points in the order of time.
type row struct {
	identity
	kind   metricKind
	of     valueType
	points []reading
}

// cost is what going through the points takes from the budget. It is more for
// distributions, with all their buckets.
func (r *row) cost() int {
	if r.of == "DISTRIBUTION" {
		return len(r.points) * outputCost
	}
	return len(r.points) * pointCost
}

func readSample(raw []byte) (sample, error) {
	var v typedValue
	if err := json.Unmarshal(raw, &v); err != nil {
		return sample{}, err
	}
	switch {
	case v.Bool != nil && *v.Bool:
		return sample{n: 1}, nil
	case v.Int64 != nil:
		return sample{n: float64(*v.Int64)}, nil
	case v.Double != nil:
		return sample{n: float64(*v.Double)}, nil
	}
	return sample{d: v.Distribution}, nil
}

func (s sample) value(of valueType) *typedValue {
	switch of {
	case "BOOL":
		is := s.n == 1
		return &typedValue{Bool: &is}
	case "INT64":
		// Go leaves the conversion of a larger number to the machine.
		n := jsonwire.Int64(math.MaxInt64)
		if rounded := math.Round(s.n); rounded < math.MaxInt64 {
			n = jsonwire.Int64(max(rounded, math.MinInt64))
		}
		return &typedValue{Int64: &n}
	case "DOUBLE":
		n := double(s.n)
		return &typedValue{Double: &n}
	}
	return &typedValue{Distribution: s.d}
}

// combine makes one value of many. The result is false if there is none, as for
// the mean of a distribution without values.
func combine(op string, values []sample) (sample, bool, error) {
	if values[0].d != nil && op != "COUNT" {
		all, err := values[0].d, error(nil)
		for _, v := range values[1:] {
			if all, err = all.plus(v.d, 1); err != nil {
				return sample{}, false, err
			}
		}
		result := sample{d: all}
		switch op {
		case "MEAN":
			result.n = float64(all.Mean)
		case "STDDEV":
			result.n = math.Sqrt(float64(all.Squares) / float64(all.Count))
		case "SUM":
			return result, true, nil
		default:
			result.n = all.percentile(parts[op])
		}
		return result, all.Count > 0, nil
	}
	least, most, sum, trues, count := math.Inf(1), math.Inf(-1), 0.0, 0.0, float64(len(values))
	for _, v := range values {
		least, most, sum = min(least, v.n), max(most, v.n), sum+v.n
		if v.n == 1 {
			trues++
		}
	}
	n := 0.0
	switch op {
	case "MIN":
		n = least
	case "MAX":
		n = most
	case "MEAN":
		n = sum / count
	case "SUM":
		n = sum
	case "COUNT":
		n = count
	case "COUNT_TRUE":
		n = trues
	case "COUNT_FALSE":
		n = count - trues
	case "FRACTION_TRUE":
		n = trues / count
	case "STDDEV":
		for _, v := range values {
			n += (v.n - sum/count) * (v.n - sum/count)
		}
		n = math.Sqrt(n / count)
	default: // between the two nearest values
		sorted := []float64{}
		for _, v := range values {
			sorted = append(sorted, v.n)
		}
		slices.Sort(sorted)
		whole, part := math.Modf(parts[op] * (count - 1))
		n = sorted[int(whole)]
		if part > 0 {
			n += part * (sorted[int(whole)+1] - n)
		}
	}
	return sample{n: n}, true, nil
}

var parts = map[string]float64{"PERCENTILE_99": 0.99, "PERCENTILE_95": 0.95, "PERCENTILE_50": 0.5, "PERCENTILE_05": 0.05}

// periods are the alignment periods of a request. The last one ends where the
// interval of the request ends, and the first one can begin before it does.
type periods struct {
	begin, length int64
	n             int64
}

func newPeriods(start, end, length int64) periods {
	n := (end - start + length - 1) / length
	return periods{end - n*length, length, n}
}

// of returns the period of a time. A period has its end, but not its beginning.
func (p periods) of(at int64) int64 { return (at-p.begin+p.length-1)/p.length - 1 }

func (p periods) end(i int64) int64 { return p.begin + (i+1)*p.length }

// align gives a time series one point for each period that has data.
func align(b *budget.Budget, r *row, name string, p periods) (*row, error) {
	op := operations[name]
	switch {
	case op.kinds == "":
		return nil, rest.Invalid("The simulator does not compute ALIGN_%s.", name)
	case !takes(op.kinds, string(r.kind)) || !takes(op.aligns, string(r.of)):
		return nil, rest.Invalid("ALIGN_%s cannot be used for a %s metric with values of the type %s.", name, r.kind, r.of)
	}
	out := &row{identity: r.identity, kind: r.kind, of: r.of}
	if op.gives != "" {
		out.of = valueType(op.gives)
	}
	if name == "DELTA" {
		out.kind = "DELTA"
	} else if name == "RATE" || strings.HasPrefix(name, "PERCENTILE") {
		out.kind = "GAUGE"
	}
	give := func(i int64, s sample) error {
		at := reading{p.end(i), p.end(i), s}
		if out.kind == "DELTA" {
			at.began -= p.length
		}
		out.points = append(out.points, at)
		return b.Spend(outputCost)
	}
	if err := b.Spend(r.cost()); err != nil {
		return nil, err
	}
	if name == "DELTA" || name == "RATE" {
		return out, changes(b, r, name, p, give)
	}
	if name == "INTERPOLATE" {
		for i, to := range r.points {
			from := reading{ended: to.ended - 1} // so that the first point only counts at its own time
			if i > 0 {
				from = r.points[i-1]
			}
			// The ends of periods that lie after one point and up to the next.
			for at := max(p.of(from.ended+1), 0); at < p.n && p.end(at) <= to.ended; at++ {
				part := float64(p.end(at)-from.ended) / float64(to.ended-from.ended)
				if err := give(at, sample{n: from.n + (to.n-from.n)*part}); err != nil {
					return nil, err
				}
			}
		}
		return out, nil
	}
	for from := 0; from < len(r.points); {
		period, values := p.of(r.points[from].ended), []sample{}
		for ; from < len(r.points) && p.of(r.points[from].ended) == period; from++ {
			values = append(values, r.points[from].sample)
		}
		if period < 0 || period >= p.n {
			continue
		}
		s, found, err := values[len(values)-1], true, error(nil)
		if name != "NEXT_OLDER" {
			if s, found, err = combine(name, values); err != nil {
				return nil, err
			}
		}
		if found {
			if err := give(period, s); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// changes finds by how much a counter grew in each period, also if it started
// again in between. Between two points it grew evenly. The growth of a
// distribution counts for the period of the later point, as it has no parts.
func changes(b *budget.Budget, r *row, name string, p periods, give func(int64, sample) error) error {
	type change struct {
		sample
		first, last int64 // the time that it was seen in
	}
	found := map[int64]*change{}
	for i, to := range r.points {
		from, grew := to.began, to.sample
		if i > 0 && r.kind == "CUMULATIVE" && r.points[i-1].began == to.began {
			before := r.points[i-1]
			if to.d == nil && to.n >= before.n {
				from, grew.n = before.ended, to.n-before.n
			} else if to.d != nil && !to.d.less(before.d) {
				more, err := to.d.plus(before.d, -1)
				if err != nil {
					return err
				}
				from, grew.d = before.ended, more
			}
		}
		first := max(p.of(from+1), 0)
		if to.d != nil {
			first = max(p.of(to.ended), 0)
		}
		for at := first; at < p.n && p.end(at)-p.length < to.ended; at++ {
			if err := b.Spend(pointCost); err != nil {
				return err
			}
			start, end := max(from, p.end(at)-p.length), min(to.ended, p.end(at))
			c := found[at]
			if c == nil {
				c = &change{first: start}
				found[at] = c
			}
			c.last = end
			if grew.d == nil {
				c.n += grew.n * float64(end-start) / float64(to.ended-from)
				continue
			}
			var err error
			if c.d == nil {
				c.d = grew.d
			} else if c.d, err = c.d.plus(grew.d, 1); err != nil {
				return err
			}
		}
	}
	for _, at := range slices.Sorted(maps.Keys(found)) {
		c := found[at]
		if name == "RATE" {
			c.n /= float64(c.last-c.first) / microseconds
		}
		if err := give(at, c.sample); err != nil {
			return err
		}
	}
	return nil
}

// aggregation is an Aggregation message.
type aggregation struct {
	period           int64  // microseconds
	aligner, reducer string // without the words before the first underscore
	fields           []string
}

// apply aligns time series and reduces them to one for each group.
func (a *aggregation) apply(b *budget.Budget, rows []*row, p periods) ([]*row, error) {
	if a.aligner == "NONE" {
		return rows, nil
	}
	groups := map[string][]*row{}
	for i, r := range rows {
		aligned, err := align(b, r, a.aligner, p)
		if err != nil {
			return nil, err
		}
		if a.reducer == "NONE" {
			rows[i] = aligned
			continue
		}
		if aligned.identity, err = a.group(&r.identity); err != nil {
			return nil, err
		}
		key, err := json.Marshal(aligned.identity)
		if err != nil {
			return nil, err
		}
		groups[string(key)] = append(groups[string(key)], aligned)
	}
	if a.reducer == "NONE" {
		return rows, nil
	}
	reduced := []*row{}
	for _, key := range slices.Sorted(maps.Keys(groups)) {
		one, err := reduce(b, groups[key], a.reducer)
		if err != nil {
			return nil, err
		}
		reduced = append(reduced, one)
	}
	return reduced, nil
}

// group returns what is left of an identity: the type of the resource, its
// project and the fields of the grouping.
func (a *aggregation) group(id *identity) (identity, error) {
	left := identity{Metric: id.Metric, Resource: id.Resource, MetricLabels: rest.Texts{}, ResourceLabels: rest.Texts{}}
	keep := func(from, to rest.Texts, key string) {
		if text, found := from[key]; found {
			to[key] = text
		}
	}
	keep(id.ResourceLabels, left.ResourceLabels, "project_id")
	for _, field := range a.fields {
		parts := labelObject.FindStringSubmatch(field)
		switch {
		case field == "resource.type" || field == "metric.type" || field == "project": // these are always kept
		case parts == nil || parts[2] == "":
			return left, rest.Invalid("groupByFields has %.200q. It can have resource.type, metric.type, resource.labels.{key} and metric.labels.{key}.", field)
		case parts[1] == "metric.label":
			keep(id.MetricLabels, left.MetricLabels, parts[2])
		default:
			keep(id.ResourceLabels, left.ResourceLabels, parts[2])
		}
	}
	return left, nil
}

// reduce makes one time series of several that have the same periods.
func reduce(b *budget.Budget, rows []*row, name string) (*row, error) {
	op, first := operations[name], rows[0]
	if !takes(op.reduces, string(first.of)) {
		return nil, rest.Invalid("REDUCE_%s cannot be used for values of the type %s, which the aligner gives.", name, first.of)
	}
	out := &row{identity: first.identity, kind: first.kind, of: first.of}
	if op.gives != "" {
		out.of = valueType(op.gives)
	}
	at := map[int64][]sample{}
	for _, r := range rows {
		if err := b.Spend(r.cost()); err != nil {
			return nil, err
		}
		for _, point := range r.points {
			at[point.ended] = append(at[point.ended], point.sample)
		}
	}
	length := int64(0) // of a DELTA
	for _, r := range rows {
		if len(r.points) > 0 {
			length = r.points[0].ended - r.points[0].began
		}
	}
	for _, ended := range slices.Sorted(maps.Keys(at)) {
		s, found, err := combine(name, at[ended])
		if err != nil {
			return nil, err
		}
		if found {
			out.points = append(out.points, reading{ended - length, ended, s})
		}
		if err := b.Spend(outputCost); err != nil {
			return nil, err
		}
	}
	return out, nil
}
