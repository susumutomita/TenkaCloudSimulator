package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// FHIR search of a HealthLake data store over the documented subset of
// resource types and search parameters.

const healthLakeSearchPage = 100

// fhirParam is one search parameter: how its values compare and the elements
// its FHIR R4 expression selects. target is the resource type to which that
// expression limits a reference, as in subject.where(resolve() is Patient).
type fhirParam struct {
	kind   string // code, token, string, reference or date
	paths  []string
	target string
}

func fhirBy(kind string, paths ...string) fhirParam { return fhirParam{kind: kind, paths: paths} }

// fhirSearches lists the served resource types with their search parameters.
var fhirSearches = map[string]map[string]fhirParam{
	"Patient": {"identifier": fhirBy("token", "identifier"), "active": fhirBy("code", "active"), "gender": fhirBy("code", "gender"), "birthdate": fhirBy("date", "birthDate"),
		"family": fhirBy("string", "name.family"), "given": fhirBy("string", "name.given"),
		"name": fhirBy("string", "name")},
	"Encounter": {"identifier": fhirBy("token", "identifier"), "status": fhirBy("code", "status"), "class": fhirBy("token", "class"), "date": fhirBy("date", "period"),
		"subject": fhirBy("reference", "subject"), "patient": {"reference", []string{"subject"}, "Patient"}},
	"Observation": {"identifier": fhirBy("token", "identifier"), "status": fhirBy("code", "status"), "code": fhirBy("token", "code"), "category": fhirBy("token", "category"),
		"date":    fhirBy("date", "effectiveDateTime", "effectiveInstant", "effectivePeriod"),
		"subject": fhirBy("reference", "subject"), "patient": {"reference", []string{"subject"}, "Patient"}, "encounter": fhirBy("reference", "encounter")},
	"Condition": {"identifier": fhirBy("token", "identifier"), "code": fhirBy("token", "code"), "category": fhirBy("token", "category"),
		"clinical-status": fhirBy("token", "clinicalStatus"), "onset-date": fhirBy("date", "onsetDateTime", "onsetPeriod"), "recorded-date": fhirBy("date", "recordedDate"),
		"subject": fhirBy("reference", "subject"), "patient": {"reference", []string{"subject"}, "Patient"}, "encounter": fhirBy("reference", "encounter")},
}

// fhirCommon are the parameters of every resource type.
var fhirCommon = map[string]fhirParam{"_id": fhirBy("code", "id"), "_lastUpdated": fhirBy("date", "meta.lastUpdated")}

// fhirModifiers lists the modifiers each kind of parameter takes besides :missing.
var fhirModifiers = map[string][]string{"string": {"exact", "contains"}, "token": {"not"}, "code": {"not"}}

func fhirServed() []string { return slices.Sorted(maps.Keys(fhirSearches)) }

// fhirCriterion selects the resources with an element that passes one of its
// tests; negated, the resources without one.
type fhirCriterion struct {
	paths   []string
	tests   []func(any) bool
	negated bool
}

func (c fhirCriterion) matches(resource map[string]any) bool {
	for _, path := range c.paths {
		for _, element := range fhirElementsAt(resource, strings.Split(path, ".")) {
			for _, test := range c.tests {
				if test(element) {
					return !c.negated
				}
			}
		}
	}
	return c.negated
}

// fhirElementsAt returns the values at a path, looking into every list.
func fhirElementsAt(value any, path []string) []any {
	if list, ok := value.([]any); ok {
		var out []any
		for _, item := range list {
			out = append(out, fhirElementsAt(item, path)...)
		}
		return out
	}
	if len(path) == 0 {
		return []any{value}
	}
	object, _ := value.(map[string]any)
	if next, ok := object[path[0]]; ok {
		return fhirElementsAt(next, path[1:])
	}
	return nil
}

var (
	fhirReference = regexp.MustCompile(`^(?:([A-Z][A-Za-z]{0,63})/)?([A-Za-z0-9.-]{1,64})$`)
	fhirTyped     = regexp.MustCompile(`(?:^|/)([A-Z][A-Za-z]{0,63})/[A-Za-z0-9.-]{1,64}$`)
)

// test returns the comparison of one search value with one element.
func (p fhirParam) test(name, modifier, text string) (func(any) bool, error) {
	if text == "" || strings.Contains(text, `\`) {
		return nil, fhirInvalid("value", "%s has an empty value or a backslash escape, which the simulator does not support.", name)
	}
	switch p.kind {
	case "code":
		// The element implies its code system, so a value cannot name one.
		if strings.Contains(text, "|") {
			return nil, fhirInvalid("value", "%s takes a value without a system.", name)
		}
		return func(v any) bool {
			if flag, ok := v.(bool); ok {
				return strconv.FormatBool(flag) == text
			}
			return v == text
		}, nil
	case "token":
		system, code, systemic := strings.Cut(text, "|")
		if !systemic {
			code = text
		} else if system == "" && code == "" {
			return nil, fhirInvalid("value", "%s needs a system or a code.", name)
		}
		one := func(v any) bool {
			element, _ := v.(map[string]any)
			value := dataText(element["code"])
			if value == "" {
				value = dataText(element["value"])
			}
			return (code == "" || value == code) && (!systemic || dataText(element["system"]) == system)
		}
		// A CodeableConcept matches by its codings, a Coding or Identifier itself.
		return func(v any) bool {
			element, _ := v.(map[string]any)
			codings, _ := element["coding"].([]any)
			return one(v) || slices.ContainsFunc(codings, one)
		}, nil
	case "string":
		want := strings.ToLower(text)
		one := func(v any) bool {
			value := dataText(v)
			switch modifier {
			case "exact":
				return value == text
			case "contains":
				return strings.Contains(strings.ToLower(value), want)
			}
			return strings.HasPrefix(strings.ToLower(value), want)
		}
		// A HumanName matches by any of its string parts.
		return func(v any) bool {
			name, _ := v.(map[string]any)
			return one(v) || slices.ContainsFunc([]string{"family", "given", "text", "prefix", "suffix"}, func(part string) bool {
				return slices.ContainsFunc(fhirElementsAt(name[part], nil), one)
			})
		}, nil
	case "reference":
		want := fhirReference.FindStringSubmatch(text)
		if want == nil {
			return nil, fhirInvalid("value", "%s must be an id or Type/id.", name)
		}
		return func(v any) bool {
			element, _ := v.(map[string]any)
			reference, _, _ := strings.Cut(dataText(element["reference"]), "/_history/")
			have := fhirReference.FindStringSubmatch(reference)
			return have != nil && have[1] != "" && have[2] == want[2] && (want[1] == "" || have[1] == want[1]) && (p.target == "" || have[1] == p.target)
		}, nil
	}
	return fhirDateTest(name, text)
}

// fhirTarget is the resource type that a stored reference names: in its URL,
// relative or absolute, or else as its type.
func fhirTarget(value any) string {
	element, _ := value.(map[string]any)
	reference, _, _ := strings.Cut(dataText(element["reference"]), "/_history/")
	if named := fhirTyped.FindStringSubmatch(reference); named != nil {
		return named[1]
	}
	return dataText(element["type"])
}

// fhirDateTest compares periods as the prefixes of FHIR R4 define.
func fhirDateTest(name, text string) (func(any) bool, error) {
	prefix, date := "eq", text
	if len(text) > 2 && text[0] >= 'a' {
		prefix, date = text[:2], text[2:]
	}
	want, ok := fhirMoment(date)
	if !ok || !slices.Contains([]string{"eq", "ne", "gt", "lt", "ge", "le", "sa", "eb"}, prefix) {
		return nil, fhirInvalid("value", "%s must be a date with one of the prefixes eq, ne, gt, lt, ge, le, sa and eb.", name)
	}
	return func(v any) bool {
		have, ok := fhirSpan(v)
		if !ok {
			return false
		}
		within := have.from != nil && have.until != nil && !have.from.Before(*want.from) && !have.until.After(*want.until)
		later := have.until == nil || have.until.After(*want.until)
		earlier := have.from == nil || have.from.Before(*want.from)
		switch prefix {
		case "ne":
			return !within
		case "gt":
			return later
		case "lt":
			return earlier
		case "ge":
			return later || within
		case "le":
			return earlier || within
		case "sa":
			return have.from != nil && !have.from.Before(*want.until)
		case "eb":
			return have.until != nil && !have.until.After(*want.from)
		}
		return within
	}, nil
}

// fhirSpan is the time a stored date or Period element covers.
func fhirSpan(value any) (fhirPeriod, bool) {
	period, ok := value.(map[string]any)
	if !ok {
		return fhirMoment(dataText(value))
	}
	start, started := fhirMoment(dataText(period["start"]))
	end, ended := fhirMoment(dataText(period["end"]))
	return fhirPeriod{from: start.from, until: end.until}, started || ended
}

// fhirSearch is one parsed search request.
type fhirSearch struct {
	criteria []fhirCriterion
	count    int
	accurate bool
	after    string
	params   url.Values
}

func fhirSearchOf(kind string, params url.Values) (fhirSearch, error) {
	search := fhirSearch{count: healthLakeSearchPage, params: params}
	for _, name := range slices.Sorted(maps.Keys(params)) {
		values := params[name]
		single := values[0]
		switch name {
		case "_count", "_total", "_format", "page":
			if len(values) != 1 {
				return search, fhirInvalid("value", "%s may be given once.", name)
			}
		}
		switch name {
		case "_count":
			n := atoiOr(single, 0)
			if n < 1 || n > healthLakeSearchPage {
				return search, fhirInvalid("value", "_count must be from 1 to %d.", healthLakeSearchPage)
			}
			search.count = n
			continue
		case "_total":
			if single != "accurate" && single != "none" {
				return search, fhirInvalid("value", "_total must be accurate or none.")
			}
			search.accurate = single == "accurate"
			continue
		case "_format":
			if err := fhirFormat(single); err != nil {
				return search, err
			}
			continue
		case "page":
			if !fhirID.MatchString(single) {
				return search, fhirInvalid("value", "page must come from the next link of a search.")
			}
			search.after = single
			continue
		}
		for _, value := range values {
			criterion, err := fhirCriterionOf(kind, name, value)
			if err != nil {
				return search, err
			}
			search.criteria = append(search.criteria, criterion)
		}
	}
	return search, nil
}

func fhirFormat(value string) error {
	if !slices.Contains([]string{"json", "application/json", "application/fhir+json"}, value) {
		return fhirRefuse(http.StatusNotAcceptable, "not-supported", "_format must be json: the simulator serves no other format.")
	}
	return nil
}

func fhirCriterionOf(kind, name, value string) (fhirCriterion, error) {
	base, modifier, modified := strings.Cut(name, ":")
	param, known := fhirSearches[kind][base]
	if !known {
		param, known = fhirCommon[base]
	}
	if !known {
		names := slices.Sorted(maps.Keys(fhirSearches[kind]))
		return fhirCriterion{}, fhirInvalid("not-supported", "The simulator does not support search parameter %s of %s; it supports _id, _lastUpdated, _count, _total, _format, %s.", base, kind, strings.Join(names, ", "))
	}
	criterion := fhirCriterion{paths: param.paths, negated: modifier == "not"}
	if modifier == "missing" {
		if value != "true" && value != "false" {
			return criterion, fhirInvalid("value", "%s must be true or false.", name)
		}
		criterion.negated = value == "true"
		criterion.tests = []func(any) bool{func(v any) bool { return param.target == "" || fhirTarget(v) == param.target }}
		return criterion, nil
	}
	if modified && !slices.Contains(fhirModifiers[param.kind], modifier) {
		return criterion, fhirInvalid("not-supported", "The simulator does not support modifier :%s on %s.", modifier, base)
	}
	// Comma-separated values are alternatives; repeated parameters all apply.
	for _, text := range strings.Split(value, ",") {
		test, err := param.test(name, modifier, text)
		if err != nil {
			return criterion, err
		}
		criterion.tests = append(criterion.tests, test)
	}
	return criterion, nil
}

// run returns the searchset Bundle of one page. Matches are ordered by id, so
// a page starts after the last id of the one before it. The links are searches
// with GET, also for a search with POST, because clients follow them with GET.
func (s fhirSearch) run(ctx context.Context, tx *sql.Tx, datastore, kind, base string) (map[string]any, error) {
	rows, err := tx.QueryContext(ctx, "SELECT id, body FROM aws_healthlake_resources WHERE datastore=? AND type=? AND body IS NOT NULL ORDER BY id", datastore, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	entries, total, last, more := []any{}, 0, "", false
	for rows.Next() {
		var id, body string
		if err := rows.Scan(&id, &body); err != nil {
			return nil, err
		}
		if id <= s.after && !s.accurate {
			continue
		}
		resource, ok := openSearchObject([]byte(body))
		if !ok || slices.ContainsFunc(s.criteria, func(c fhirCriterion) bool { return !c.matches(resource) }) {
			continue
		}
		total++
		if id <= s.after {
			continue
		}
		if len(entries) == s.count {
			more = true
			if !s.accurate {
				break
			}
			continue
		}
		last = id
		entries = append(entries, map[string]any{"fullUrl": base + kind + "/" + id, "resource": json.RawMessage(body), "search": map[string]any{"mode": "match"}})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	links := []any{map[string]any{"relation": "self", "url": fhirLink(base+kind, s.params)}}
	if more {
		next := maps.Clone(s.params)
		next.Set("page", last)
		links = append(links, map[string]any{"relation": "next", "url": fhirLink(base+kind, next)})
	}
	bundle := map[string]any{"resourceType": "Bundle", "type": "searchset", "link": links}
	if s.accurate {
		bundle["total"] = total
	}
	if len(entries) > 0 {
		bundle["entry"] = entries
	}
	return bundle, nil
}

func fhirLink(address string, params url.Values) string {
	if len(params) == 0 {
		return address
	}
	return address + "?" + params.Encode()
}
