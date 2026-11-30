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
}
type ceQuery struct {
	Start, End time.Time
	Metrics    []string
	Groups     []ceKey
	Filters    []ceComparison
	Tags       bool
}

func ceDimension(key string) bool {
	return key == "SERVICE" || key == "REGION" || key == "USAGE_TYPE" || key == "LINKED_ACCOUNT"
}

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

func (query *ceQuery) filter(raw any, allowAnd bool) error {
	expr, ok := raw.(map[string]any)
	if !ok || len(expr) != 1 {
		return invalid("A cost expression needs exactly one supported operator.")
	}
	if and, ok := expr["And"]; ok {
		terms, _ := and.([]any)
		if !allowAnd || len(terms) < 2 || len(terms) > 4 {
			return invalid("A local And accepts two to four comparisons.")
		}
		for _, term := range terms {
			if err := query.filter(term, false); err != nil {
				return err
			}
		}
		return nil
	}
	kind, raw := "DIMENSION", expr["Dimensions"]
	if v, ok := expr["Tags"]; ok {
		kind, raw = "TAG", v
	}
	clause, ok := raw.(map[string]any)
	if !ok {
		return invalid("Only exact dimension and tag comparisons are supported.")
	}
	for field := range clause {
		if field != "Key" && field != "Values" && field != "MatchOptions" {
			return invalid("Unsupported cost filter member %s.", field)
		}
	}
	if opts, present := clause["MatchOptions"]; present {
		values, err := ceStrings(opts, 1)
		if err != nil || values[0] != "EQUALS" {
			return invalid("Only the EQUALS cost filter option is supported.")
		}
	}
	key := dataText(clause["Key"])
	if kind == "DIMENSION" && !ceDimension(key) || key == "" || len(key) > 128 {
		return invalid("Unsupported cost query key.")
	}
	vals, err := ceStrings(clause["Values"], 16)
	if err != nil {
		return err
	}
	query.Filters = append(query.Filters, ceComparison{ceKey{kind, key}, vals})
	query.Tags = query.Tags || kind == "TAG"
	return nil
}

func (query ceQuery) includes(bucket ceBucket, account string) bool {
	for _, f := range query.Filters {
		v, ok := f.value(bucket, account)
		if !ok || !slices.Contains(f.Values, v) {
			return false
		}
	}
	return true
}

func readCEQuery(action string, input map[string]any, now time.Time) (ceQuery, error) {
	query := ceQuery{Tags: action == "GetTags"}
	var err error
	period, _ := input["TimePeriod"].(map[string]any)
	query.Start, err = time.Parse(time.DateOnly, dataText(period["Start"]))
	if err != nil {
		return query, invalid("TimePeriod.Start must be a UTC date.")
	}
	query.End, err = time.Parse(time.DateOnly, dataText(period["End"]))
	if err != nil || !query.End.After(query.Start) {
		return query, invalid("TimePeriod.End must be an exclusive later UTC date.")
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
		if err = query.filter(filter, true); err != nil {
			return query, err
		}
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
