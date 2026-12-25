package monitoring

import (
	"encoding/json"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// The limit of Cloud Monitoring for the buckets of a distribution.
const maxBuckets = 200

// double is a double in protobuf JSON, which writes what is not a number as text.
type double float64

func (d double) MarshalJSON() ([]byte, error) {
	switch n := float64(d); {
	case math.IsNaN(n):
		return []byte(`"NaN"`), nil
	case math.IsInf(n, 0):
		return json.Marshal(map[bool]string{true: "Infinity", false: "-Infinity"}[n > 0])
	default:
		return json.Marshal(n)
	}
}

func (d *double) UnmarshalJSON(raw []byte) error {
	if string(raw) == "null" {
		return nil
	}
	text := strings.Trim(string(raw), `"`)
	if len(text) > 64 || strings.ContainsAny(text, "xXpP_ ") {
		text = ""
	}
	n, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return jsonwire.Refusal("A double must be a number, \"NaN\", \"Infinity\" or \"-Infinity\".")
	}
	*d = double(n)
	return nil
}

// typedValue is a TypedValue message.
type typedValue struct {
	Bool         *bool           `json:"boolValue,omitempty"`
	Int64        *jsonwire.Int64 `json:"int64Value,omitempty"`
	Double       *double         `json:"doubleValue,omitempty"`
	String       *string         `json:"stringValue,omitempty"`
	Distribution *distribution   `json:"distributionValue,omitempty"`
}

// check returns the type of a value to write.
func (v *typedValue) check() (valueType, error) {
	types := []valueType{}
	if v.Bool != nil {
		types = append(types, "BOOL")
	}
	if v.Int64 != nil {
		types = append(types, "INT64")
	}
	if v.Double != nil {
		types = append(types, "DOUBLE")
	}
	if v.String != nil {
		return "", rest.Invalid("A user-defined metric cannot have text values.")
	}
	if v.Distribution != nil {
		if err := v.Distribution.check(); err != nil {
			return "", err
		}
		types = append(types, "DISTRIBUTION")
	}
	if len(types) != 1 {
		return "", rest.Invalid("The value of a point must have exactly one of boolValue, int64Value, doubleValue and distributionValue.")
	}
	return types[0], nil
}

// distribution is a Distribution message.
type distribution struct {
	Count   jsonwire.Int64 `json:"count,omitempty"`
	Mean    double         `json:"mean,omitempty"`
	Squares double         `json:"sumOfSquaredDeviation,omitempty"`
	Options struct {
		Linear *struct {
			Finite int32  `json:"numFiniteBuckets"`
			Width  double `json:"width"`
			Offset double `json:"offset"`
		} `json:"linearBuckets,omitempty"`
		Exponential *struct {
			Finite int32  `json:"numFiniteBuckets"`
			Growth double `json:"growthFactor"`
			Scale  double `json:"scale"`
		} `json:"exponentialBuckets,omitempty"`
		Explicit *struct {
			Bounds []double `json:"bounds"`
		} `json:"explicitBuckets,omitempty"`
	} `json:"bucketOptions"`
	Buckets []jsonwire.Int64 `json:"bucketCounts,omitempty"`

	Range     any `json:"range,omitempty"`     // ignored, as by Cloud Monitoring
	Exemplars any `json:"exemplars,omitempty"` // refused
}

// bounds returns the limits between the buckets, nil if there are no valid ones.
func (d *distribution) bounds() []float64 {
	o, bounds := d.Options, []float64{}
	finite := func(n int32) int { return min(int(n), maxBuckets) } // more is refused
	switch {
	case o.Linear != nil && o.Exponential == nil && o.Explicit == nil:
		for i := 0; o.Linear.Finite > 0 && i <= finite(o.Linear.Finite); i++ {
			bounds = append(bounds, float64(o.Linear.Offset)+float64(o.Linear.Width)*float64(i))
		}
	case o.Linear == nil && o.Exponential != nil && o.Explicit == nil:
		for i := 0; o.Exponential.Finite > 0 && i <= finite(o.Exponential.Finite); i++ {
			bounds = append(bounds, float64(o.Exponential.Scale)*math.Pow(float64(o.Exponential.Growth), float64(i)))
		}
	case o.Linear == nil && o.Exponential == nil && o.Explicit != nil:
		for _, bound := range o.Explicit.Bounds[:min(len(o.Explicit.Bounds), maxBuckets)] {
			bounds = append(bounds, float64(bound))
		}
	}
	for i, bound := range bounds {
		if math.IsNaN(bound) || math.IsInf(bound, 0) || i > 0 && bound <= bounds[i-1] {
			return nil
		}
	}
	return bounds
}

func (d *distribution) check() error {
	bounds, sum := d.bounds(), jsonwire.Int64(0)
	if len(bounds) == 0 || len(bounds) >= maxBuckets {
		return rest.Invalid("A distribution needs bucketOptions of one form, with limits that grow and at most %d buckets.", maxBuckets)
	}
	for _, n := range d.Buckets {
		if sum += n; n < 0 || sum < 0 {
			return rest.Invalid("A count in bucketCounts must not be negative or too large.")
		}
	}
	switch {
	case len(d.Buckets) > len(bounds)+1:
		return rest.Invalid("bucketCounts has more counts than bucketOptions has buckets.")
	case sum != d.Count:
		return rest.Invalid("The sum of bucketCounts must be the count of the distribution.")
	case d.Count == 0 && (d.Mean != 0 || d.Squares != 0):
		return rest.Invalid("The mean and sumOfSquaredDeviation of a distribution without values must be 0.")
	case !(d.Squares >= 0) || math.IsInf(float64(d.Mean+d.Squares), 0) || math.IsNaN(float64(d.Mean)):
		return rest.Invalid("The mean and sumOfSquaredDeviation of a distribution must be finite, and the latter not negative.")
	case d.Exemplars != nil:
		return rest.Invalid("The simulator does not store exemplars.")
	}
	d.Range = nil
	return nil
}

// plus returns the distribution of the values of both, or with sign -1 of those
// that d has more than other.
func (d *distribution) plus(other *distribution, sign jsonwire.Int64) (*distribution, error) {
	if !slices.Equal(d.bounds(), other.bounds()) {
		return nil, rest.Invalid("The distributions have different buckets, so the simulator cannot put them together.")
	}
	sum := &distribution{Options: d.Options, Count: d.Count + sign*other.Count, Buckets: make([]jsonwire.Int64, max(len(d.Buckets), len(other.Buckets)))}
	copy(sum.Buckets, d.Buckets)
	for i, n := range other.Buckets {
		sum.Buckets[i] += sign * n
	}
	if sum.Count == 0 {
		return sum, nil
	}
	n, m, all := float64(d.Count), float64(other.Count), float64(sum.Count)
	sum.Mean = double((n*float64(d.Mean) + float64(sign)*m*float64(other.Mean)) / all)
	// The formula of Chan, and for sign -1 the same one solved for the other part.
	apart := float64(other.Mean - d.Mean)
	if sign < 0 {
		apart = float64(other.Mean - sum.Mean)
		sum.Squares = double(max(float64(d.Squares-other.Squares)-apart*apart*all*m/n, 0))
	} else {
		sum.Squares = d.Squares + other.Squares + double(apart*apart*n*m/all)
	}
	return sum, nil
}

// less reports whether d has fewer values than other somewhere, so it cannot
// have grown from it.
func (d *distribution) less(other *distribution) bool {
	for i, n := range other.Buckets {
		if i >= len(d.Buckets) && n > 0 || i < len(d.Buckets) && d.Buckets[i] < n {
			return true
		}
	}
	return false
}

// percentile estimates where the part p of the values lies below. The values of
// a bucket are taken as evenly spread, and those outside all finite buckets as
// lying at the nearest limit.
func (d *distribution) percentile(p float64) float64 {
	bounds, rank, below := d.bounds(), p*float64(d.Count), 0.0
	for i, n := range d.Buckets {
		if n == 0 || below+float64(n) < rank {
			below += float64(n)
			continue
		}
		if i == 0 {
			return bounds[0]
		}
		if i == len(bounds) {
			break
		}
		return bounds[i-1] + (bounds[i]-bounds[i-1])*(rank-below)/float64(n)
	}
	return bounds[len(bounds)-1]
}
