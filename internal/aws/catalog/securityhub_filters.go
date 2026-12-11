package catalog

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// shFilterPaths maps each GetFindings filter attribute the simulator evaluates
// to the ASFF attribute it reads. A path segment ending in [] walks a list.
// Every other filter attribute of AwsSecurityFindingFilters is refused.
var shFilterPaths = map[string]string{
	"ProductArn": "ProductArn", "AwsAccountId": "AwsAccountId", "Id": "Id", "GeneratorId": "GeneratorId", "Region": "Region",
	"Type": "Types[]", "SeverityLabel": "Severity.Label", "Title": "Title", "Description": "Description",
	"RecommendationText": "Remediation.Recommendation.Text", "SourceUrl": "SourceUrl", "ProductName": "ProductName",
	"CompanyName": "CompanyName", "AwsAccountName": "AwsAccountName",
	"ResourceType": "Resources[].Type", "ResourceId": "Resources[].Id", "ResourcePartition": "Resources[].Partition",
	"ResourceRegion": "Resources[].Region", "ResourceApplicationName": "Resources[].ApplicationName",
	"ResourceApplicationArn": "Resources[].ApplicationArn", "ResourceTags": "Resources[].Tags",
	"ComplianceStatus": "Compliance.Status", "ComplianceSecurityControlId": "Compliance.SecurityControlId",
	"ComplianceAssociatedStandardsId": "Compliance.AssociatedStandards[].StandardsId",
	"VerificationState":               "VerificationState", "WorkflowState": "WorkflowState", "WorkflowStatus": "Workflow.Status",
	"RecordState": "RecordState", "RelatedFindingsProductArn": "RelatedFindings[].ProductArn", "RelatedFindingsId": "RelatedFindings[].Id",
	"NoteText": "Note.Text", "NoteUpdatedBy": "Note.UpdatedBy", "NoteUpdatedAt": "Note.UpdatedAt",
	"FindingProviderFieldsConfidence": "FindingProviderFields.Confidence", "FindingProviderFieldsCriticality": "FindingProviderFields.Criticality",
	"FindingProviderFieldsRelatedFindingsId":         "FindingProviderFields.RelatedFindings[].Id",
	"FindingProviderFieldsRelatedFindingsProductArn": "FindingProviderFields.RelatedFindings[].ProductArn",
	"FindingProviderFieldsSeverityLabel":             "FindingProviderFields.Severity.Label",
	"FindingProviderFieldsSeverityOriginal":          "FindingProviderFields.Severity.Original",
	"FindingProviderFieldsTypes":                     "FindingProviderFields.Types[]",
	"FirstObservedAt":                                "FirstObservedAt", "LastObservedAt": "LastObservedAt", "CreatedAt": "CreatedAt", "UpdatedAt": "UpdatedAt",
	"SeverityProduct": "Severity.Product", "SeverityNormalized": "Severity.Normalized", "Confidence": "Confidence", "Criticality": "Criticality",
	"ProductFields": "ProductFields", "UserDefinedFields": "UserDefinedFields",
}

// shSortFields are the top-level ASFF attributes SortCriteria may name.
var shSortFields = map[string]string{
	"Id": "text", "ProductArn": "text", "GeneratorId": "text", "AwsAccountId": "text", "Title": "text", "RecordState": "text",
	"Confidence": "number", "Criticality": "number",
	"CreatedAt": "date", "UpdatedAt": "date", "FirstObservedAt": "date", "LastObservedAt": "date",
}

var shTimestamp = regexp.MustCompile(`^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})(\.\d{1,9})?(Z|[+-]\d{2}(?::?\d{2})?)$`)

// shParseTime reads a timestamp in the formats the Security Hub API reference
// lists, rounds it to milliseconds as documented, and returns the text to
// store: unchanged, or with the rounded fraction when it was finer.
func shParseTime(text string) (time.Time, string, bool) {
	m := shTimestamp.FindStringSubmatch(text)
	if m == nil {
		return time.Time{}, "", false
	}
	var n [6]int
	for i := range n {
		n[i], _ = strconv.Atoi(m[i+1])
	}
	offset := 0
	if zone := m[8]; zone != "Z" {
		hours, _ := strconv.Atoi(zone[1:3])
		minutes := 0
		if digits := strings.TrimPrefix(zone[3:], ":"); digits != "" {
			minutes, _ = strconv.Atoi(digits)
		}
		// The documented bound of the offset is +/-18:00.
		if minutes > 59 || hours*60+minutes > 18*60 {
			return time.Time{}, "", false
		}
		offset = (hours*60 + minutes) * 60
		if zone[0] == '-' {
			offset = -offset
		}
	}
	nanos := 0
	if m[7] != "" {
		nanos, _ = strconv.Atoi((m[7][1:] + "000000000")[:9])
	}
	location := time.FixedZone("", offset)
	parsed := time.Date(n[0], time.Month(n[1]), n[2], n[3], n[4], n[5], nanos, location)
	// time.Date normalizes an impossible date or time; refuse those instead.
	if parsed.Year() != n[0] || int(parsed.Month()) != n[1] || parsed.Day() != n[2] || parsed.Hour() != n[3] || parsed.Minute() != n[4] || parsed.Second() != n[5] {
		return time.Time{}, "", false
	}
	if len(m[7]) > 4 {
		parsed = parsed.Round(time.Millisecond)
		text = parsed.Format("2006-01-02T15:04:05.000") + m[8]
	}
	// A rounded fraction or the offset can carry the time out of the years
	// 0001 to 9999, which the documented formats and the SDKs cannot read.
	if utc := parsed.UTC(); parsed.Year() > 9999 || utc.Year() < 1 || utc.Year() > 9999 {
		return time.Time{}, "", false
	}
	return parsed.UTC(), text, true
}

// shValues collects the values at a path of a finding document.
func shValues(value any, path string) []any {
	if path == "" {
		if value == nil {
			return nil
		}
		return []any{value}
	}
	segment, rest, _ := strings.Cut(path, ".")
	object, _ := value.(map[string]any)
	if name, list := strings.CutSuffix(segment, "[]"); list {
		var out []any
		for _, item := range anyList(object[name]) {
			out = append(out, shValues(item, rest)...)
		}
		return out
	}
	return shValues(object[segment], rest)
}

// shKeyValueFilters are the filter attributes whose values are string maps;
// their entries are stored in aws_securityhub_finding_field.
var shKeyValueFilters = []string{"ProductFields", "ResourceTags", "UserDefinedFields"}

// shAttributes renders the values of every other filter attribute of a
// finding, keyed by the attribute name, for the attributes column. Sort fields
// are filter attributes with a top-level path, so they are included.
func shAttributes(document map[string]any) string {
	out := map[string][]any{}
	for name, path := range shFilterPaths {
		if slices.Contains(shKeyValueFilters, name) {
			continue
		}
		if values := shValues(document, path); len(values) > 0 {
			out[name] = values
		}
	}
	return shJSON(out)
}

// shStoreFields replaces the key and value entries of a finding.
func shStoreFields(tx *sql.Tx, seq int64, document map[string]any) error {
	if _, err := tx.Exec("DELETE FROM aws_securityhub_finding_field WHERE seq=?", seq); err != nil {
		return err
	}
	for _, name := range shKeyValueFilters {
		for _, entry := range shValues(document, shFilterPaths[name]) {
			fields, _ := entry.(map[string]any)
			for key, value := range fields {
				if text, ok := value.(string); ok {
					if _, err := tx.Exec("INSERT INTO aws_securityhub_finding_field(seq,attribute,key,value) VALUES(?,?,?,?)", seq, name, key, text); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

// shDecodeValues reads the stored values of one attribute, keeping numbers exact.
func shDecodeValues(text string) ([]any, error) {
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	var values []any
	if err := decoder.Decode(&values); err != nil {
		return nil, fmt.Errorf("stored Security Hub finding attributes are corrupt")
	}
	return values, nil
}

// shMatcher tests the values of one filter attribute. A key and value filter
// has pairs instead: the findings that hold one of them are looked up first,
// and include says whether those findings are kept or dropped.
type shMatcher struct {
	name    string
	match   func(found []any) bool
	pairs   [][2]string
	include bool
	hits    map[int64]bool
}

// shQuery is a validated GetFindings request.
type shQuery struct {
	matchers []shMatcher
	sorts    []shSort
}

// attributes lists the attribute names the query reads, each once.
func (s *shQuery) attributes() []string {
	var names []string
	for _, m := range s.matchers {
		if m.match != nil && !slices.Contains(names, m.name) {
			names = append(names, m.name)
		}
	}
	for _, criterion := range s.sorts {
		if !slices.Contains(names, criterion.field) {
			names = append(names, criterion.field)
		}
	}
	return names
}

type shSort struct {
	field, kind string
	descending  bool
}

// shCompile validates Filters and SortCriteria against the rules the API
// reference states and the subset the simulator evaluates.
func shCompile(input map[string]any, now time.Time) (*shQuery, error) {
	query := &shQuery{}
	filters, _ := input["Filters"].(map[string]any)
	if len(filters) > shFilterAttributes {
		return nil, shInvalid("Filters names %d finding attributes; at most %d are allowed.", len(filters), shFilterAttributes)
	}
	names := make([]string, 0, len(filters))
	for name := range filters {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if _, supported := shFilterPaths[name]; !supported {
			return nil, shInvalid("The simulator does not evaluate the %s filter.", name)
		}
		values := anyList(filters[name])
		if len(values) == 0 || len(values) > shFilterValues {
			return nil, shInvalid("The %s filter needs 1 to %d values.", name, shFilterValues)
		}
		var matcher func([]any) bool
		var err error
		switch {
		case slices.Contains(shKeyValueFilters, name):
			pairs, include, err := shMapFilter(name, values)
			if err != nil {
				return nil, err
			}
			query.matchers = append(query.matchers, shMatcher{name: name, pairs: pairs, include: include})
			continue
		case name == "SeverityProduct" || name == "SeverityNormalized" || strings.HasSuffix(name, "Confidence") || strings.HasSuffix(name, "Criticality"):
			matcher, err = shNumberMatcher(name, values)
		case strings.HasSuffix(name, "At"):
			matcher, err = shDateMatcher(name, values, now)
		default:
			matcher, err = shStringMatcher(name, values)
		}
		if err != nil {
			return nil, err
		}
		query.matchers = append(query.matchers, shMatcher{name: name, match: matcher})
	}
	for _, item := range anyList(input["SortCriteria"]) {
		criterion, _ := item.(map[string]any)
		field, _ := criterion["Field"].(string)
		order, ordered := criterion["SortOrder"].(string)
		kind, supported := shSortFields[field]
		if !supported || !ordered {
			return nil, shInvalid("SortCriteria needs a SortOrder and one of the Field values the simulator sorts by; %q is not one.", field)
		}
		// A later criterion on a field already named only compares findings
		// whose keys for that field are equal, so it cannot change the order;
		// it is dropped, which bounds the sort to the twelve fields.
		if !slices.ContainsFunc(query.sorts, func(s shSort) bool { return s.field == field }) {
			query.sorts = append(query.sorts, shSort{field: field, kind: kind, descending: order == "desc"})
		}
	}
	return query, nil
}

// resolveFields finds, for each key and value filter, the stored findings
// that hold one of its pairs; the Region and expiry are applied by the caller,
// which only tests the findings it reads.
func (s *shQuery) resolveFields(tx *sql.Tx) error {
	for i := range s.matchers {
		m := &s.matchers[i]
		if m.match != nil {
			continue
		}
		where := make([]string, len(m.pairs))
		args := []any{m.name}
		for j, p := range m.pairs {
			where[j] = "(key=? AND value=?)"
			args = append(args, p[0], p[1])
		}
		rows, err := tx.Query("SELECT DISTINCT seq FROM aws_securityhub_finding_field WHERE attribute=? AND ("+strings.Join(where, " OR ")+")", args...)
		if err != nil {
			return err
		}
		m.hits = map[int64]bool{}
		for rows.Next() {
			var seq int64
			if err := rows.Scan(&seq); err != nil {
				rows.Close()
				return err
			}
			m.hits[seq] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}
	return nil
}

func (s *shQuery) matches(seq int64, values map[string][]any) bool {
	for _, matcher := range s.matchers {
		if matcher.match == nil {
			if matcher.hits[seq] != matcher.include {
				return false
			}
			continue
		}
		if !matcher.match(values[matcher.name]) {
			return false
		}
	}
	return true
}

// shStringMatcher applies the documented combination rules: EQUALS and PREFIX
// filters on one attribute are joined by OR, NOT_EQUALS and PREFIX_NOT_EQUALS
// by AND, and the exclusions are applied after the inclusions.
func shStringMatcher(name string, values []any) (func([]any) bool, error) {
	type condition struct {
		value  string
		prefix bool
	}
	var include, exclude []condition
	equals, negated := false, false
	for _, item := range values {
		filter, _ := item.(map[string]any)
		value, hasValue := filter["Value"].(string)
		comparison, _ := filter["Comparison"].(string)
		if !hasValue {
			return nil, shInvalid("Each %s filter needs a Value.", name)
		}
		switch comparison {
		case "EQUALS":
			equals = true
			include = append(include, condition{value, false})
		case "PREFIX":
			include = append(include, condition{value, true})
		case "NOT_EQUALS":
			negated = true
			exclude = append(exclude, condition{value, false})
		case "PREFIX_NOT_EQUALS":
			negated = true
			exclude = append(exclude, condition{value, true})
		case "CONTAINS", "NOT_CONTAINS":
			return nil, shInvalid("The %s comparison of the %s filter can be used only with automation rules.", comparison, name)
		case "CONTAINS_WORD":
			return nil, shInvalid("The CONTAINS_WORD comparison of the %s filter is supported only by the V2 operations.", name)
		default:
			return nil, shInvalid("Each %s filter needs a Comparison.", name)
		}
	}
	if equals && negated {
		return nil, shInvalid("The %s filter combines EQUALS with NOT_EQUALS or PREFIX_NOT_EQUALS.", name)
	}
	hit := func(found []any, conditions []condition) bool {
		for _, value := range found {
			text, _ := value.(string)
			for _, c := range conditions {
				if c.prefix && strings.HasPrefix(text, c.value) || !c.prefix && text == c.value {
					return true
				}
			}
		}
		return false
	}
	return func(found []any) bool {
		return (len(include) == 0 || hit(found, include)) && !hit(found, exclude)
	}, nil
}

// shNumberMatcher joins the conditions of one NumberFilter by AND and the
// filters of one attribute by OR.
func shNumberMatcher(name string, values []any) (func([]any) bool, error) {
	type bound struct {
		op    string
		value float64
	}
	var filters [][]bound
	for _, item := range values {
		filter, _ := item.(map[string]any)
		var bounds []bound
		for _, op := range []string{"Gte", "Lte", "Eq", "Gt", "Lt"} {
			if value, sent := Number(filter[op]); sent {
				bounds = append(bounds, bound{op, value})
			}
		}
		if len(bounds) == 0 {
			return nil, shInvalid("Each %s filter needs at least one of Gte, Lte, Eq, Gt and Lt.", name)
		}
		filters = append(filters, bounds)
	}
	holds := func(number float64, bounds []bound) bool {
		for _, b := range bounds {
			switch b.op {
			case "Gte":
				if number < b.value {
					return false
				}
			case "Lte":
				if number > b.value {
					return false
				}
			case "Eq":
				if number != b.value {
					return false
				}
			case "Gt":
				if number <= b.value {
					return false
				}
			default:
				if number >= b.value {
					return false
				}
			}
		}
		return true
	}
	return func(found []any) bool {
		for _, value := range found {
			number, ok := Number(value)
			for _, bounds := range filters {
				if ok && holds(number, bounds) {
					return true
				}
			}
		}
		return false
	}, nil
}

// shDateMatcher accepts either Start and End, both inclusive, or a DateRange
// that ends at the engine clock. The filters of one attribute are joined by OR.
func shDateMatcher(name string, values []any, now time.Time) (func([]any) bool, error) {
	type window struct{ start, end time.Time }
	var windows []window
	for _, item := range values {
		filter, _ := item.(map[string]any)
		start, hasStart := filter["Start"].(string)
		end, hasEnd := filter["End"].(string)
		relative, hasRange := filter["DateRange"].(map[string]any)
		switch {
		case hasRange && !hasStart && !hasEnd:
			days, sent := Number(relative["Value"])
			if unit, _ := relative["Unit"].(string); unit != "DAYS" || !sent || days < 1 || days > 36500 {
				return nil, shInvalid("The DateRange of the %s filter needs the Unit DAYS and a Value from 1 to 36500.", name)
			}
			windows = append(windows, window{now.Add(-time.Duration(days) * 24 * time.Hour), now})
		case hasStart && hasEnd && !hasRange:
			from, _, okFrom := shParseTime(start)
			to, _, okTo := shParseTime(end)
			if !okFrom || !okTo || to.Before(from) {
				return nil, shInvalid("Start and End of the %s filter must be timestamps in a documented format, with End not before Start.", name)
			}
			windows = append(windows, window{from, to})
		default:
			return nil, shInvalid("Each %s filter needs either Start and End or a DateRange.", name)
		}
	}
	return func(found []any) bool {
		for _, value := range found {
			text, _ := value.(string)
			at, _, ok := shParseTime(text)
			for _, w := range windows {
				if ok && !at.Before(w.start) && !at.After(w.end) {
					return true
				}
			}
		}
		return false
	}, nil
}

// shMapFilter follows the string rules for one key: EQUALS filters are joined
// by OR and NOT_EQUALS filters by AND. A finding is kept when it holds one of
// the EQUALS pairs (include) or none of the NOT_EQUALS pairs.
func shMapFilter(name string, values []any) (pairs [][2]string, include bool, err error) {
	var equals, negated bool
	for _, item := range values {
		filter, _ := item.(map[string]any)
		key, hasKey := filter["Key"].(string)
		value, hasValue := filter["Value"].(string)
		if !hasKey || !hasValue {
			return nil, false, shInvalid("Each %s filter needs a Key and a Value.", name)
		}
		switch comparison, _ := filter["Comparison"].(string); comparison {
		case "EQUALS":
			equals = true
		case "NOT_EQUALS":
			negated = true
		case "CONTAINS", "NOT_CONTAINS":
			return nil, false, shInvalid("The %s comparison of the %s filter can be used only with automation rules.", comparison, name)
		default:
			return nil, false, shInvalid("Each %s filter needs a Comparison.", name)
		}
		pairs = append(pairs, [2]string{key, value})
	}
	if equals && negated {
		return nil, false, shInvalid("The %s filter combines EQUALS with NOT_EQUALS.", name)
	}
	return pairs, equals, nil
}

// shSortKey renders a sortable key; a finding without the attribute sorts
// after every finding that has it, in either order.
func shSortKey(values map[string][]any, s shSort) (string, bool) {
	var value any
	if found := values[s.field]; len(found) > 0 {
		value = found[0]
	}
	switch s.kind {
	case "number":
		if number, ok := Number(value); ok {
			return fmt.Sprintf("%020.6f", number+1e9), true
		}
	case "date":
		text, _ := value.(string)
		if at, _, ok := shParseTime(text); ok {
			return at.Format("2006-01-02T15:04:05.000"), true
		}
	default:
		if text, ok := value.(string); ok {
			return text, true
		}
	}
	return "", false
}

type shFound struct {
	seq    int64
	values map[string][]any
}

func (s *shQuery) order(found []shFound) {
	sort.SliceStable(found, func(i, j int) bool {
		for _, criterion := range s.sorts {
			a, hasA := shSortKey(found[i].values, criterion)
			b, hasB := shSortKey(found[j].values, criterion)
			if hasA != hasB {
				return hasA
			}
			if a != b {
				return a < b != criterion.descending
			}
		}
		return found[i].seq < found[j].seq
	})
}

// shDecodeDocument reads a stored finding, keeping numbers exact.
func shDecodeDocument(text string) (map[string]any, error) {
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	var document map[string]any
	if err := decoder.Decode(&document); err != nil || document == nil {
		return nil, fmt.Errorf("stored Security Hub finding is corrupt")
	}
	return document, nil
}
