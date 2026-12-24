package catalog

import (
	"slices"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/billingusage"
)

const ceS3 = "Amazon Simple Storage Service"

type ceKey struct{ Kind, Key string }
type ceComparison struct {
	ceKey
	Values []string
	Not    bool
}

// accepts reports whether a value passes the comparison. A subject without
// the dimension or tag equals none of the values.
func (f ceComparison) accepts(value string, present bool) bool {
	return (present && slices.Contains(f.Values, value)) != f.Not
}

// ceFilterShape is the part of the Expression language an operation accepts.
type ceFilterShape struct {
	Dimensions []string
	And        int  // most operands of And
	Tags       bool // exact tag comparisons
	Not        bool // Not around one Dimensions expression
	Once       bool // a dimension appears in one comparison only
}

var ceCostFilter = ceFilterShape{Dimensions: []string{"SERVICE", "REGION", "USAGE_TYPE", "LINKED_ACCOUNT"}, And: 4, Tags: true}

type ceQuery struct {
	Start, End time.Time
	Metrics    []string
	Groups     []ceKey
	Filters    []ceComparison
	Tags       bool
}

func ceDimension(key string) bool { return slices.Contains(ceCostFilter.Dimensions, key) }

func (key ceKey) value(bucket ceBucket, account string) (string, bool) {
	if key.Kind == "TAG" {
		value, ok := bucket.Tags[key.Key]
		return value, ok
	}
	switch key.Key {
	case "SERVICE":
		return ceS3, true
	case "REGION":
		return bucket.Region, true
	case "USAGE_TYPE":
		return billingusage.UsageType, true
	case "LINKED_ACCOUNT":
		return account, true
	}
	return "", false
}

func ceStrings(v any, max int) ([]string, error) {
	values, ok := v.([]any)
	if !ok || len(values) == 0 || len(values) > max {
		return nil, invalid("The local Cost Explorer value list is outside its limit.")
	}
	out := make([]string, 0, len(values))
	for _, raw := range values {
		value, ok := raw.(string)
		if !ok || len(value) > 256 || slices.Contains(out, value) {
			return nil, invalid("Cost Explorer list values must be distinct strings of at most 256 bytes.")
		}
		out = append(out, value)
	}
	return out, nil
}

// read returns the comparisons of an expression. A subject passes when every
// one of them accepts it.
func (shape ceFilterShape) read(raw any, nested bool) ([]ceComparison, error) {
	expr, ok := raw.(map[string]any)
	if !ok || len(expr) != 1 {
		return nil, invalid("A cost expression needs exactly one supported operator.")
	}
	if and, ok := expr["And"]; ok {
		terms, _ := and.([]any)
		if nested || len(terms) < 2 || len(terms) > shape.And {
			return nil, invalid("And accepts two to %d comparisons and no other And.", shape.And)
		}
		var all []ceComparison
		for _, term := range terms {
			one, err := shape.read(term, true)
			if err != nil {
				return nil, err
			}
			if shape.Once && slices.ContainsFunc(all, func(f ceComparison) bool { return f.ceKey == one[0].ceKey }) {
				return nil, invalid("The dimension %s can appear only once in this filter.", one[0].Key)
			}
			all = append(all, one...)
		}
		return all, nil
	}
	if not, ok := expr["Not"]; ok && shape.Not {
		if inner, _ := not.(map[string]any); inner["Dimensions"] == nil {
			return nil, invalid("Not accepts one Dimensions expression.")
		}
		one, err := shape.read(not, true)
		if err != nil {
			return nil, err
		}
		one[0].Not = true
		return one, nil
	}
	kind, raw := "DIMENSION", expr["Dimensions"]
	if v, ok := expr["Tags"]; ok && shape.Tags {
		kind, raw = "TAG", v
	}
	clause, ok := raw.(map[string]any)
	if !ok {
		return nil, invalid("The filter uses an expression this operation does not support.")
	}
	for field := range clause {
		if field != "Key" && field != "Values" && field != "MatchOptions" {
			return nil, invalid("Unsupported cost filter member %s.", field)
		}
	}
	if opts, present := clause["MatchOptions"]; present {
		values, err := ceStrings(opts, 1)
		if err != nil || values[0] != "EQUALS" {
			return nil, invalid("Only the EQUALS cost filter option is supported.")
		}
	}
	key := dataText(clause["Key"])
	if kind == "DIMENSION" && !slices.Contains(shape.Dimensions, key) || key == "" || len(key) > 128 {
		return nil, invalid("Unsupported cost query key.")
	}
	vals, err := ceStrings(clause["Values"], 16)
	if err != nil {
		return nil, err
	}
	return []ceComparison{{ceKey: ceKey{kind, key}, Values: vals}}, nil
}

func (query ceQuery) includes(bucket ceBucket, account string) bool {
	for _, f := range query.Filters {
		if !f.accepts(f.value(bucket, account)) {
			return false
		}
	}
	return true
}

// cePeriod reads TimePeriod, whose End is exclusive.
func cePeriod(input map[string]any) (start, end time.Time, err error) {
	period, _ := input["TimePeriod"].(map[string]any)
	if start, err = time.Parse(time.DateOnly, dataText(period["Start"])); err != nil {
		return start, end, invalid("TimePeriod.Start must be a UTC date.")
	}
	if end, err = time.Parse(time.DateOnly, dataText(period["End"])); err != nil || !end.After(start) {
		return start, end, invalid("TimePeriod.End must be an exclusive later UTC date.")
	}
	return start, end, nil
}

func readCEQuery(action string, input map[string]any, now time.Time) (ceQuery, error) {
	query := ceQuery{Tags: action == "GetTags"}
	var err error
	if query.Start, query.End, err = cePeriod(input); err != nil {
		return query, err
	}
	today := ceDay(now)
	if action == "GetCostForecast" {
		if !query.Start.Equal(today) || query.End.After(today.AddDate(0, 0, 7)) || input["Metric"] != "UNBLENDED_COST" || input["Granularity"] != "DAILY" {
			return query, invalid("Local forecasts accept UNBLENDED_COST, DAILY and one to seven days starting today.")
		}
		if _, present := input["PredictionIntervalLevel"]; present {
			return query, invalid("The local two-observation forecast has no prediction interval.")
		}
	} else if query.Start.Before(today.AddDate(0, 0, -30)) || query.End.After(today.AddDate(0, 0, 1)) {
		return query, invalid("Cost Explorer reads the last 31 UTC days including today.")
	}
	if filter, present := input["Filter"]; present {
		if query.Filters, err = ceCostFilter.read(filter, false); err != nil {
			return query, err
		}
		query.Tags = query.Tags || slices.ContainsFunc(query.Filters, func(f ceComparison) bool { return f.Kind == "TAG" })
	}
	switch action {
	case "GetCostAndUsage":
		if input["Granularity"] != "DAILY" {
			return query, invalid("Only DAILY cost observations are available.")
		}
		query.Metrics, err = ceStrings(input["Metrics"], 2)
		if err != nil {
			return query, err
		}
		for _, m := range query.Metrics {
			if m != "UsageQuantity" && m != "UnblendedCost" {
				return query, invalid("Only UsageQuantity and UnblendedCost are available.")
			}
		}
		if raw, present := input["GroupBy"]; present {
			groups, _ := raw.([]any)
			if len(groups) > 2 {
				return query, invalid("Cost Explorer supports up to two grouping keys.")
			}
			for _, v := range groups {
				obj, _ := v.(map[string]any)
				g := ceKey{dataText(obj["Type"]), dataText(obj["Key"])}
				if g.Key == "" || len(g.Key) > 128 || slices.Contains(query.Groups, g) || g.Kind != "TAG" && (g.Kind != "DIMENSION" || !ceDimension(g.Key) || g.Key == "REGION") {
					return query, invalid("Unsupported or duplicated cost grouping.")
				}
				query.Groups = append(query.Groups, g)
				query.Tags = query.Tags || g.Kind == "TAG"
			}
		}
	case "GetDimensionValues", "GetTags":
		if action == "GetDimensionValues" && (!ceDimension(dataText(input["Dimension"])) || input["Context"] != nil && input["Context"] != "COST_AND_USAGE") {
			return query, invalid("This dimension or context is unavailable for local cost and usage.")
		}
		if _, present := input["SortBy"]; present {
			return query, invalid("Sorting by a billing metric is unavailable.")
		}
		if action == "GetTags" && input["MaxResults"] != nil {
			return query, invalid("GetTags MaxResults requires a supported SortBy.")
		}
		if key, ok := input["TagKey"].(string); ok && (key == "" || len(key) > 128) {
			return query, invalid("TagKey must be a nonempty local S3 tag key.")
		}
		if search, ok := input["SearchString"].(string); ok && (len(search) > 256 || strings.ContainsRune(search, '\x00')) {
			return query, invalid("Invalid cost suggestion search string.")
		}
	}
	return query, nil
}
