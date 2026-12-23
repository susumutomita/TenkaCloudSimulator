package catalog

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The bounded FHIR R4 subset of AWS HealthLake data stores: which elements a
// resource may carry and what their values look like. The tables follow the R4
// structure definitions (https://hl7.org/fhir/R4/). They are not a FHIR
// validator: profiles, invariants, terminology and the content of the types
// that map to nil are not checked.

// fhirElement is one element of a resource or datatype.
type fhirElement struct {
	kind           string
	list, required bool
	codes          []string
	// choice names the [x] element this alternative belongs to.
	choice string
}

func fhirOne(kind string, codes ...string) fhirElement { return fhirElement{kind: kind, codes: codes} }

func fhirNeed(kind string, codes ...string) fhirElement {
	return fhirElement{kind: kind, required: true, codes: codes}
}

func fhirMany(kind string) fhirElement { return fhirElement{kind: kind, list: true} }

// fhirOf completes a table with the elements every type of its sort has, and
// with one member for each alternative of an [x] element.
func fhirOf(elements map[string]fhirElement, common map[string]fhirElement, choices map[string][]string) map[string]fhirElement {
	maps.Copy(elements, common)
	for name, kinds := range choices {
		for _, kind := range kinds {
			elements[name+strings.ToUpper(kind[:1])+kind[1:]] = fhirElement{kind: kind, choice: name + "[x]"}
		}
	}
	return elements
}

var (
	fhirElementCommon  = map[string]fhirElement{"id": fhirOne("string"), "extension": fhirMany("Extension")}
	fhirResourceCommon = map[string]fhirElement{"resourceType": fhirNeed("code"), "id": fhirOne("id"), "meta": fhirOne("Meta"), "language": fhirOne("code"),
		"text": fhirOne("Narrative"), "extension": fhirMany("Extension"), "identifier": fhirMany("Identifier")}
)

// fhirTypes holds the accepted elements of each resource type and datatype.
// contained, implicitRules, modifierExtension and meta.profile are absent on
// purpose: they change what a resource means and would have to be understood.
var fhirTypes = map[string]map[string]fhirElement{
	"Patient": fhirOf(map[string]fhirElement{
		"active": fhirOne("boolean"), "name": fhirMany("HumanName"), "telecom": fhirMany("ContactPoint"),
		"gender": fhirOne("code", "male", "female", "other", "unknown"), "birthDate": fhirOne("date"), "address": fhirMany("Address"),
		"maritalStatus": fhirOne("CodeableConcept"), "photo": fhirMany("Attachment"), "contact": fhirMany("BackboneElement"),
		"communication": fhirMany("BackboneElement"), "generalPractitioner": fhirMany("Reference"),
		"managingOrganization": fhirOne("Reference"), "link": fhirMany("BackboneElement"),
	}, fhirResourceCommon, map[string][]string{"deceased": {"boolean", "dateTime"}, "multipleBirth": {"boolean", "integer"}}),
	"Encounter": fhirOf(map[string]fhirElement{
		"status":        fhirNeed("code", "planned", "arrived", "triaged", "in-progress", "onleave", "finished", "cancelled", "entered-in-error", "unknown"),
		"statusHistory": fhirMany("BackboneElement"), "class": fhirNeed("Coding"), "classHistory": fhirMany("BackboneElement"),
		"type": fhirMany("CodeableConcept"), "serviceType": fhirOne("CodeableConcept"), "priority": fhirOne("CodeableConcept"),
		"subject": fhirOne("Reference"), "episodeOfCare": fhirMany("Reference"), "basedOn": fhirMany("Reference"),
		"participant": fhirMany("BackboneElement"), "appointment": fhirMany("Reference"), "period": fhirOne("Period"), "length": fhirOne("Quantity"),
		"reasonCode": fhirMany("CodeableConcept"), "reasonReference": fhirMany("Reference"), "diagnosis": fhirMany("BackboneElement"),
		"account": fhirMany("Reference"), "hospitalization": fhirOne("BackboneElement"), "location": fhirMany("BackboneElement"),
		"serviceProvider": fhirOne("Reference"), "partOf": fhirOne("Reference"),
	}, fhirResourceCommon, nil),
	"Observation": fhirOf(map[string]fhirElement{
		"basedOn": fhirMany("Reference"), "partOf": fhirMany("Reference"),
		"status":   fhirNeed("code", "registered", "preliminary", "final", "amended", "corrected", "cancelled", "entered-in-error", "unknown"),
		"category": fhirMany("CodeableConcept"), "code": fhirNeed("CodeableConcept"), "subject": fhirOne("Reference"), "focus": fhirMany("Reference"),
		"encounter": fhirOne("Reference"), "issued": fhirOne("instant"), "performer": fhirMany("Reference"), "dataAbsentReason": fhirOne("CodeableConcept"),
		"interpretation": fhirMany("CodeableConcept"), "note": fhirMany("Annotation"), "bodySite": fhirOne("CodeableConcept"),
		"method": fhirOne("CodeableConcept"), "specimen": fhirOne("Reference"), "device": fhirOne("Reference"),
		"referenceRange": fhirMany("BackboneElement"), "hasMember": fhirMany("Reference"), "derivedFrom": fhirMany("Reference"),
		"component": fhirMany("BackboneElement"),
		// effectiveTiming is absent: a search by date could not find it.
	}, fhirResourceCommon, map[string][]string{"effective": {"dateTime", "Period", "instant"},
		"value": {"Quantity", "CodeableConcept", "string", "boolean", "integer", "Range", "Ratio", "SampledData", "time", "dateTime", "Period"}}),
	"Condition": fhirOf(map[string]fhirElement{
		"clinicalStatus": fhirOne("CodeableConcept"), "verificationStatus": fhirOne("CodeableConcept"), "category": fhirMany("CodeableConcept"),
		"severity": fhirOne("CodeableConcept"), "code": fhirOne("CodeableConcept"), "bodySite": fhirMany("CodeableConcept"),
		"subject": fhirNeed("Reference"), "encounter": fhirOne("Reference"), "recordedDate": fhirOne("dateTime"), "recorder": fhirOne("Reference"),
		"asserter": fhirOne("Reference"), "stage": fhirMany("BackboneElement"), "evidence": fhirMany("BackboneElement"), "note": fhirMany("Annotation"),
	}, fhirResourceCommon, map[string][]string{"onset": {"dateTime", "Age", "Period", "Range", "string"}, "abatement": {"dateTime", "Age", "Period", "Range", "string"}}),

	"Meta": fhirOf(map[string]fhirElement{"versionId": fhirOne("id"), "lastUpdated": fhirOne("instant"), "source": fhirOne("uri"),
		"security": fhirMany("Coding"), "tag": fhirMany("Coding")}, fhirElementCommon, nil),
	"Identifier": fhirOf(map[string]fhirElement{"use": fhirOne("code", "usual", "official", "temp", "secondary", "old"), "type": fhirOne("CodeableConcept"),
		"system": fhirOne("uri"), "value": fhirOne("string"), "period": fhirOne("Period"), "assigner": fhirOne("Reference")}, fhirElementCommon, nil),
	"HumanName": fhirOf(map[string]fhirElement{"use": fhirOne("code", "usual", "official", "temp", "nickname", "anonymous", "old", "maiden"),
		"text": fhirOne("string"), "family": fhirOne("string"), "given": fhirMany("string"), "prefix": fhirMany("string"), "suffix": fhirMany("string"),
		"period": fhirOne("Period")}, fhirElementCommon, nil),
	"ContactPoint": fhirOf(map[string]fhirElement{"system": fhirOne("code", "phone", "fax", "email", "pager", "url", "sms", "other"), "value": fhirOne("string"),
		"use": fhirOne("code", "home", "work", "temp", "old", "mobile"), "rank": fhirOne("integer"), "period": fhirOne("Period")}, fhirElementCommon, nil),
	"Address": fhirOf(map[string]fhirElement{"use": fhirOne("code", "home", "work", "temp", "old", "billing"), "type": fhirOne("code", "postal", "physical", "both"),
		"text": fhirOne("string"), "line": fhirMany("string"), "city": fhirOne("string"), "district": fhirOne("string"), "state": fhirOne("string"),
		"postalCode": fhirOne("string"), "country": fhirOne("string"), "period": fhirOne("Period")}, fhirElementCommon, nil),
	"CodeableConcept": fhirOf(map[string]fhirElement{"coding": fhirMany("Coding"), "text": fhirOne("string")}, fhirElementCommon, nil),
	"Coding": fhirOf(map[string]fhirElement{"system": fhirOne("uri"), "version": fhirOne("string"), "code": fhirOne("code"), "display": fhirOne("string"),
		"userSelected": fhirOne("boolean")}, fhirElementCommon, nil),
	"Reference": fhirOf(map[string]fhirElement{"reference": fhirOne("string"), "type": fhirOne("uri"), "identifier": fhirOne("Identifier"),
		"display": fhirOne("string")}, fhirElementCommon, nil),
	"Period":   fhirOf(map[string]fhirElement{"start": fhirOne("dateTime"), "end": fhirOne("dateTime")}, fhirElementCommon, nil),
	"Quantity": fhirQuantity(), "Age": fhirQuantity(),
	"Range":      fhirOf(map[string]fhirElement{"low": fhirOne("Quantity"), "high": fhirOne("Quantity")}, fhirElementCommon, nil),
	"Ratio":      fhirOf(map[string]fhirElement{"numerator": fhirOne("Quantity"), "denominator": fhirOne("Quantity")}, fhirElementCommon, nil),
	"Annotation": fhirOf(map[string]fhirElement{"time": fhirOne("dateTime"), "text": fhirNeed("string")}, fhirElementCommon, map[string][]string{"author": {"Reference", "string"}}),

	// The content of these types is stored as sent; only the JSON rules of
	// FHIR apply to it.
	"BackboneElement": nil, "Narrative": nil, "Extension": nil, "Attachment": nil, "SampledData": nil,
}

func fhirQuantity() map[string]fhirElement {
	return fhirOf(map[string]fhirElement{"value": fhirOne("decimal"), "comparator": fhirOne("code", "<", "<=", ">=", ">"), "unit": fhirOne("string"),
		"system": fhirOne("uri"), "code": fhirOne("code")}, fhirElementCommon, nil)
}

var (
	fhirID      = regexp.MustCompile(`^[A-Za-z0-9.-]{1,64}$`)
	fhirCode    = regexp.MustCompile(`^\S+( \S+)*$`)
	fhirURI     = regexp.MustCompile(`^\S+$`)
	fhirInteger = regexp.MustCompile(`^(0|-?[1-9][0-9]*)$`)
	fhirClock   = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]:[0-5][0-9](\.[0-9]+)?$`)
)

// fhirPrimitives tells whether a JSON value is one of a primitive type.
var fhirPrimitives = map[string]func(any) bool{
	"boolean":  func(v any) bool { _, ok := v.(bool); return ok },
	"decimal":  func(v any) bool { _, ok := v.(json.Number); return ok },
	"string":   func(v any) bool { _, ok := v.(string); return ok },
	"id":       fhirText(fhirID.MatchString),
	"code":     fhirText(fhirCode.MatchString),
	"uri":      fhirText(fhirURI.MatchString),
	"time":     fhirText(fhirClock.MatchString),
	"date":     fhirText(func(s string) bool { at, ok := fhirMoment(s); return ok && at.precision <= fhirDay }),
	"dateTime": fhirText(func(s string) bool { at, ok := fhirMoment(s); return ok && at.stored() }),
	"instant":  fhirText(func(s string) bool { at, ok := fhirMoment(s); return ok && at.stored() && at.precision > fhirDay }),
	"integer": func(v any) bool {
		n, ok := v.(json.Number)
		if !ok || !fhirInteger.MatchString(n.String()) {
			return false
		}
		_, err := strconv.ParseInt(n.String(), 10, 32)
		return err == nil
	},
}

func fhirText(valid func(string) bool) func(any) bool {
	return func(v any) bool { s, ok := v.(string); return ok && valid(s) }
}

// fhirPeriod is the span of time a FHIR date value covers: from its first
// instant up to, but not including, until. A nil end is open.
type fhirPeriod struct {
	from, until *time.Time
	precision   int
	zoned       bool
}

const (
	fhirYear = iota
	fhirMonth
	fhirDay
	fhirMinute
	fhirSecond
)

var fhirLayouts = []struct {
	layout    string
	precision int
	zoned     bool
}{
	{"2006", fhirYear, false}, {"2006-01", fhirMonth, false}, {"2006-01-02", fhirDay, false},
	{"2006-01-02T15:04", fhirMinute, false}, {"2006-01-02T15:04Z07:00", fhirMinute, true},
	{"2006-01-02T15:04:05", fhirSecond, false}, {"2006-01-02T15:04:05Z07:00", fhirSecond, true},
}

// fhirMoment reads a date, dateTime or instant. A value without a time zone is
// taken as UTC.
func fhirMoment(text string) (fhirPeriod, bool) {
	for _, l := range fhirLayouts {
		from, err := time.Parse(l.layout, text)
		if err != nil || from.Year() < 1 || strings.Contains(text, ",") {
			continue
		}
		var until time.Time
		switch l.precision {
		case fhirYear:
			until = from.AddDate(1, 0, 0)
		case fhirMonth:
			until = from.AddDate(0, 1, 0)
		case fhirDay:
			until = from.AddDate(0, 0, 1)
		case fhirMinute:
			until = from.Add(time.Minute)
		default:
			width := time.Second
			if _, fraction, ok := strings.Cut(text, "."); ok {
				for range min(len(fraction)-len(strings.TrimLeft(fraction, "0123456789")), 9) {
					width /= 10
				}
			}
			until = from.Add(width)
		}
		return fhirPeriod{&from, &until, l.precision, l.zoned}, true
	}
	return fhirPeriod{}, false
}

// stored reports whether the value may stand in a dateTime element, whose time
// needs seconds and a time zone. Search values may leave them out.
func (p fhirPeriod) stored() bool {
	return p.precision <= fhirDay || p.precision == fhirSecond && p.zoned
}

// fhirFault is a refusal of the FHIR endpoint: an HTTP status and the one
// issue of its OperationOutcome.
type fhirFault struct {
	status        int
	code, message string
}

func (f *fhirFault) Error() string { return f.message }

func (f *fhirFault) outcome() map[string]any {
	return map[string]any{"resourceType": "OperationOutcome",
		"issue": []any{map[string]any{"severity": "error", "code": f.code, "diagnostics": f.message}}}
}

func fhirRefuse(status int, code, format string, args ...any) *fhirFault {
	return &fhirFault{status, code, fmt.Sprintf(format, args...)}
}

func fhirInvalid(code, format string, args ...any) error {
	return fhirRefuse(http.StatusBadRequest, code, format, args...)
}

// fhirDecode reads one JSON resource of a served type and checks it.
func fhirDecode(data []byte) (string, map[string]any, error) {
	if len(data) > healthLakeResourceBytes {
		return "", nil, fhirRefuse(http.StatusRequestEntityTooLarge, "too-long", "The simulator accepts a resource of at most %d bytes.", healthLakeResourceBytes)
	}
	resource, ok := openSearchObject(data)
	if !ok {
		return "", nil, fhirInvalid("invalid", "The resource must be one JSON object in UTF-8 without repeated members.")
	}
	if at, ok := fhirJSON(resource, ""); !ok {
		return "", nil, fhirInvalid("invalid", "%s is null, empty or holds control characters, which FHIR JSON does not allow.", at)
	}
	kind, _ := resource["resourceType"].(string)
	if _, served := fhirSearches[kind]; !served {
		return "", nil, fhirInvalid("not-supported", "resourceType must be one the simulator serves: %s.", strings.Join(fhirServed(), ", "))
	}
	return kind, resource, fhirCheck(kind, resource, kind)
}

// fhirJSON applies the JSON rules of FHIR to a value: nothing is empty and
// null stands only in lists. It names the first value that breaks them.
func fhirJSON(value any, at string) (string, bool) {
	switch v := value.(type) {
	case nil:
		return at, false
	case string:
		return at, strings.TrimSpace(v) != "" && !strings.ContainsFunc(v, func(r rune) bool { return r < ' ' && r != '\t' && r != '\n' && r != '\r' })
	case []any:
		for i, item := range v {
			if item == nil {
				continue
			}
			if where, ok := fhirJSON(item, fmt.Sprintf("%s[%d]", at, i)); !ok {
				return where, false
			}
		}
		return at, len(v) > 0
	case map[string]any:
		for _, name := range slices.Sorted(maps.Keys(v)) {
			if where, ok := fhirJSON(v[name], strings.TrimPrefix(at+"."+name, ".")); !ok {
				return where, false
			}
		}
		return at, len(v) > 0
	}
	return at, true
}

// fhirCheck compares a value with the table of its type.
func fhirCheck(kind string, value any, at string) error {
	if valid, primitive := fhirPrimitives[kind]; primitive {
		if !valid(value) {
			return fhirInvalid("value", "%s is not a FHIR %s.", at, kind)
		}
		return nil
	}
	object, ok := value.(map[string]any)
	elements, known := fhirTypes[kind]
	if !ok || !known {
		return fhirInvalid("structure", "%s must be a JSON object of type %s.", at, kind)
	}
	if elements == nil {
		return nil
	}
	chosen := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(object)) {
		element, known := elements[strings.TrimPrefix(name, "_")]
		where := at + "." + name
		_, primitive := fhirPrimitives[element.kind]
		if !known || strings.HasPrefix(name, "_") && !primitive {
			return fhirInvalid("structure", "%s is not an R4 element that the simulator accepts.", where)
		}
		if strings.HasPrefix(name, "_") {
			// The id and extensions of a primitive value.
			continue
		}
		if other := chosen[element.choice]; element.choice != "" && other != "" {
			return fhirInvalid("structure", "%s and %s.%s are alternatives of %s; only one may be present.", where, at, other, element.choice)
		}
		chosen[element.choice] = name
		items, list := object[name].([]any)
		if list != element.list {
			return fhirInvalid("structure", "%s must %sbe a list.", where, map[bool]string{false: "not "}[element.list])
		}
		if !list {
			items = []any{object[name]}
		}
		for i, item := range items {
			if list {
				where = fmt.Sprintf("%s.%s[%d]", at, name, i)
			}
			if err := fhirCheck(element.kind, item, where); err != nil {
				return err
			}
			if code, _ := item.(string); len(element.codes) > 0 && !slices.Contains(element.codes, code) {
				return fhirInvalid("code-invalid", "%s must be one of %s.", where, strings.Join(element.codes, ", "))
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(elements)) {
		if _, present := object[name]; elements[name].required && !present {
			return fhirInvalid("required", "%s.%s is required.", at, name)
		}
	}
	return nil
}
