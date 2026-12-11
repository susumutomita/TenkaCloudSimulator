package catalog

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"time"
	"unicode/utf8"
)

// Amazon DevOps Guru insights are the output of AWS machine-learning
// analysis of CloudWatch metrics, CloudTrail and CodeDeploy events. No
// operation lets a caller author one and the simulator performs no analysis:
// the insights, their recommendations and their events come only from a file
// the operator names at start-up, and every value in it is operator-supplied
// synthetic data.

const (
	// Local bounds of the operator file, the simulator's choices.
	dgFileLimit       = 1 << 20
	dgMaxInsights     = 500
	dgMaxEvents       = 50
	dgMaxText         = 2048
	dgMaxDepth        = 16
	dgMaxEventID      = 100
	devopsGuruModel   = "devops-guru"
	dgReactive        = "REACTIVE"
	dgProactive       = "PROACTIVE"
	dgInsightResource = "Insight"
)

// DevOpsGuruInsights is the validated content of the operator file.
type DevOpsGuruInsights struct {
	insights []*dgInsight
}

// Regions lists the Regions the file names, for the start-up check against
// the simulator's Regions.
func (c *DevOpsGuruInsights) Regions() []string {
	seen := map[string]bool{}
	var out []string
	for _, insight := range c.insights {
		if !seen[insight.region] {
			seen[insight.region] = true
			out = append(out, insight.region)
		}
	}
	sort.Strings(out)
	return out
}

type dgInsight struct {
	region, kind, id, severity string
	start                      time.Time
	end                        *time.Time
	// summary holds the decoded summary members except Status.
	summary map[string]any
	// detail holds Description and SsmOpsItemId when given.
	detail          map[string]any
	recommendations []any
	events          []*dgEvent
}

type dgEvent struct {
	id       string
	at       time.Time
	document map[string]any
}

var dgEntryMembers = map[string]bool{
	"Region": true, "Type": true, "Id": true, "Name": true, "Severity": true, "Description": true,
	"SsmOpsItemId": true, "InsightTimeRange": true, "PredictionTimeRange": true, "ResourceCollection": true,
	"ServiceCollection": true, "AssociatedResourceArns": true, "Recommendations": true, "Events": true,
}

var dgSummaryMembers = []string{"Id", "Name", "Severity", "InsightTimeRange", "PredictionTimeRange", "ResourceCollection", "ServiceCollection", "AssociatedResourceArns"}

// LoadDevOpsGuruInsights reads and validates the operator file. A file that
// is not a regular file, is too large or has any invalid content is refused
// whole: nothing is loaded from it.
func LoadDevOpsGuruInsights(path string) (*DevOpsGuruInsights, error) {
	info, err := os.Lstat(path)
	if err == nil && !info.Mode().IsRegular() {
		return nil, errors.New("DevOps Guru insights file must be a regular file, not a link or device")
	}
	if err == nil && info.Size() > dgFileLimit {
		return nil, fmt.Errorf("DevOps Guru insights file is larger than %d bytes", dgFileLimit)
	}
	var data []byte
	if err == nil {
		data, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, fmt.Errorf("DevOps Guru insights file: %w", err)
	}
	return ParseDevOpsGuruInsights(data)
}

// ParseDevOpsGuruInsights validates the document of the operator file.
func ParseDevOpsGuruInsights(data []byte) (*DevOpsGuruInsights, error) {
	out, err := parseDevOpsGuru(data)
	if err != nil {
		return nil, fmt.Errorf("DevOps Guru insights file: %w", err)
	}
	return out, nil
}

func parseDevOpsGuru(data []byte) (*DevOpsGuruInsights, error) {
	if len(data) > dgFileLimit {
		return nil, fmt.Errorf("the file is larger than %d bytes", dgFileLimit)
	}
	if !utf8.Valid(data) {
		return nil, errors.New("the file is not UTF-8")
	}
	// encoding/json keeps the last of two equal keys, so refuse duplicates
	// before decoding, and require exactly one document.
	if err := dgStrict(data); err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var document map[string]any
	// dgStrict has proved that exactly one valid document follows.
	if err := decoder.Decode(&document); err != nil || document == nil {
		return nil, errors.New("the file must hold one JSON object")
	}
	for key := range document {
		if key != "Insights" {
			return nil, fmt.Errorf("member %q is not a member of the file", key)
		}
	}
	entries, ok := document["Insights"].([]any)
	if !ok {
		return nil, errors.New("Insights must be a list")
	}
	if len(entries) > dgMaxInsights {
		return nil, fmt.Errorf("at most %d insights are supported", dgMaxInsights)
	}
	model, err := loadModel(devopsGuruModel)
	if err != nil {
		return nil, err
	}
	out := &DevOpsGuruInsights{}
	ids, events := map[string]bool{}, map[string]bool{}
	for i, raw := range entries {
		at := fmt.Sprintf("insight %d", i+1)
		insight, err := dgParseInsight(model, raw, at)
		if err != nil {
			return nil, err
		}
		if ids[insight.id] {
			return nil, fmt.Errorf("%s: Id %s is used twice", at, insight.id)
		}
		ids[insight.id] = true
		for _, event := range insight.events {
			key := insight.region + "\x00" + event.id
			if events[key] {
				return nil, fmt.Errorf("%s: event Id %s is used twice in Region %s", at, event.id, insight.region)
			}
			events[key] = true
		}
		out.insights = append(out.insights, insight)
	}
	return out, nil
}

func dgParseInsight(model *Model, raw any, at string) (*dgInsight, error) {
	entry, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s must be an object", at)
	}
	for key := range entry {
		if !dgEntryMembers[key] {
			return nil, fmt.Errorf("%s: member %q is not a member of an insight entry (Status is computed from the engine clock)", at, key)
		}
	}
	if err := dgCheckText(entry, at); err != nil {
		return nil, err
	}
	region, _ := entry["Region"].(string)
	if region == "" {
		return nil, fmt.Errorf("%s: Region is required", at)
	}
	kind, _ := entry["Type"].(string)
	if kind != dgReactive && kind != dgProactive {
		return nil, fmt.Errorf("%s: Type must be REACTIVE or PROACTIVE", at)
	}
	for _, required := range []string{"Id", "Name", "Severity", "InsightTimeRange"} {
		if entry[required] == nil {
			return nil, fmt.Errorf("%s: %s is required", at, required)
		}
	}
	summaryShape := "ReactiveInsightSummary"
	if kind == dgProactive {
		summaryShape = "ProactiveInsightSummary"
	}
	raws := map[string]any{}
	for _, name := range dgSummaryMembers {
		if value, ok := entry[name]; ok {
			raws[name] = value
		}
	}
	decoded, err := (&decoder{model: model}).decode(summaryShape, raws, at, 0)
	if err != nil {
		return nil, fmt.Errorf("%s: %s", at, err.Error())
	}
	insight := &dgInsight{region: region, kind: kind, summary: decoded.(map[string]any), detail: map[string]any{}}
	insight.id, _ = insight.summary["Id"].(string)
	insight.severity, _ = insight.summary["Severity"].(string)
	timeRange, _ := insight.summary["InsightTimeRange"].(map[string]any)
	insight.start, _ = timeRange["StartTime"].(time.Time)
	if end, ok := timeRange["EndTime"].(time.Time); ok {
		if end.Before(insight.start) {
			return nil, fmt.Errorf("%s: InsightTimeRange.EndTime is before StartTime", at)
		}
		insight.end = &end
	}
	if prediction, ok := insight.summary["PredictionTimeRange"].(map[string]any); ok {
		start, _ := prediction["StartTime"].(time.Time)
		if end, ok := prediction["EndTime"].(time.Time); ok && end.Before(start) {
			return nil, fmt.Errorf("%s: PredictionTimeRange.EndTime is before StartTime", at)
		}
	}
	detail := map[string]any{}
	for _, name := range []string{"Description", "SsmOpsItemId"} {
		if value, ok := entry[name]; ok {
			detail[name] = value
		}
	}
	decodedDetail, err := (&decoder{model: model}).decode("ProactiveInsight", detail, at, 0)
	if err != nil {
		return nil, fmt.Errorf("%s: %s", at, err.Error())
	}
	insight.detail = decodedDetail.(map[string]any)
	if value, ok := entry["Recommendations"]; ok {
		decodedRecommendations, err := (&decoder{model: model}).decode("Recommendations", value, at+".Recommendations", 0)
		if err != nil {
			return nil, fmt.Errorf("%s: %s", at, err.Error())
		}
		// The model's Recommendations list holds at most 10 items.
		insight.recommendations = decodedRecommendations.([]any)
	}
	if value, ok := entry["Events"]; ok {
		list, ok := value.([]any)
		if !ok {
			return nil, fmt.Errorf("%s: Events must be a list", at)
		}
		if len(list) > dgMaxEvents {
			return nil, fmt.Errorf("%s: at most %d events are supported per insight", at, dgMaxEvents)
		}
		for j, item := range list {
			where := fmt.Sprintf("%s.Events[%d]", at, j)
			decodedEvent, err := (&decoder{model: model}).decode("Event", item, where, 0)
			if err != nil {
				return nil, fmt.Errorf("%s: %s", where, err.Error())
			}
			document := decodedEvent.(map[string]any)
			id, _ := document["Id"].(string)
			if id == "" || len(id) > dgMaxEventID {
				return nil, fmt.Errorf("%s: Id is required and has at most %d characters", where, dgMaxEventID)
			}
			moment, ok := document["Time"].(time.Time)
			if !ok {
				return nil, fmt.Errorf("%s: Time is required", where)
			}
			insight.events = append(insight.events, &dgEvent{id: id, at: moment, document: document})
		}
	}
	if err := dgCheckTimes(insight.summary, at); err != nil {
		return nil, err
	}
	for _, event := range insight.events {
		if err := dgCheckTimes(event.document, at); err != nil {
			return nil, err
		}
	}
	return insight, nil
}

var (
	dgEarliest = time.Unix(0, 0).UTC()
	dgLatest   = time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)
)

// dgCheckTimes keeps every timestamp on the wire's millisecond precision and
// inside the years an SDK can represent.
func dgCheckTimes(value any, at string) error {
	switch v := value.(type) {
	case time.Time:
		if v.Before(dgEarliest) || v.After(dgLatest) {
			return fmt.Errorf("%s: timestamps must lie between 1970 and 9999", at)
		}
		if !v.Equal(v.Truncate(time.Millisecond)) {
			return fmt.Errorf("%s: timestamps are limited to millisecond precision", at)
		}
	case map[string]any:
		// Timestamps of an entry sit in objects only (time ranges, event Time).
		for _, item := range v {
			if err := dgCheckTimes(item, at); err != nil {
				return err
			}
		}
	}
	return nil
}

// dgCheckText refuses control characters and over-long text anywhere in an
// entry, including members whose official shape has no length bound. dgStrict
// has already bounded the nesting.
func dgCheckText(value any, at string) error {
	switch v := value.(type) {
	case string:
		if utf8.RuneCountInString(v) > dgMaxText {
			return fmt.Errorf("%s: text is limited to %d characters", at, dgMaxText)
		}
		if dgHasControl(v) {
			return fmt.Errorf("%s: text must not contain control characters", at)
		}
	case map[string]any:
		for key, item := range v {
			if err := dgCheckText(key, at); err != nil {
				return err
			}
			if err := dgCheckText(item, at); err != nil {
				return err
			}
		}
	case []any:
		for _, item := range v {
			if err := dgCheckText(item, at); err != nil {
				return err
			}
		}
	}
	return nil
}

func dgHasControl(text string) bool {
	for _, r := range text {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// dgStrict refuses duplicate keys and excessive nesting.
func dgStrict(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	if err := dgWalk(decoder, 0); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return errors.New("the file must hold exactly one JSON document")
	}
	return nil
}

func dgWalk(decoder *json.Decoder, depth int) error {
	if depth > dgMaxDepth {
		return errors.New("the document is nested too deeply")
	}
	token, err := decoder.Token()
	if err != nil {
		return fmt.Errorf("the file is not valid JSON: %w", err)
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	seen := map[string]bool{}
	for decoder.More() {
		if delim == '{' {
			key, err := decoder.Token()
			if err != nil {
				return fmt.Errorf("the file is not valid JSON: %w", err)
			}
			name, _ := key.(string)
			if seen[name] {
				return fmt.Errorf("member %q appears twice in one object", name)
			}
			seen[name] = true
		}
		if err := dgWalk(decoder, depth+1); err != nil {
			return err
		}
	}
	if _, err := decoder.Token(); err != nil {
		return fmt.Errorf("the file is not valid JSON: %w", err)
	}
	return nil
}
