package catalog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"math/bits"
	"regexp"
	"regexp/syntax"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// AppConfig documents JSON Schema draft 4 for free-form validators. The
// simulator implements the bounded subset below and refuses every other
// keyword when the validator is stored, so a schema never silently ignores a
// constraint that a caller believes is enforced.
const (
	acSchemaMaxDepth     = 32
	acInstanceMaxDepth   = 64
	acInstanceMaxNodes   = 100000
	acMaxViolations      = 50
	acSchemaMaxNodes     = 2000
	acValuePreviewLength = 200
	// acValidationSteps bounds the work of one validation, whatever the schema.
	acValidationSteps = 1_000_000
	// acMaxPatternProgram bounds the compiled size of one pattern; acRegexpUnit
	// converts instruction visits into steps.
	acMaxPatternProgram = 2000
	acRegexpUnit        = 8
)

// acAnnotations never constrain an instance.
var acAnnotations = map[string]bool{"$schema": true, "id": true, "title": true, "description": true, "default": true, "definitions": true}

type acSchema struct {
	types                      []string
	properties                 map[string]*acSchema
	required                   []string
	additional                 *acSchema
	additionalFalse            bool
	items                      *acSchema
	enum                       []any
	hasEnum                    bool
	enumCost                   int
	minimum, maximum           *float64
	exclusiveMin, exclusiveMax bool
	minLength, maxLength       *int
	pattern                    *regexp.Regexp
	patternText                string
	patternCost                int
	minItems, maxItems         *int
	uniqueItems                bool
	minProperties              *int
	maxProperties              *int
	allOf, anyOf, oneOf        []*acSchema
	not                        *acSchema
	ref                        string
	target                     *acSchema
}

type acCompiler struct {
	definitions map[string]*acSchema
	pending     []*acSchema
	nodes       int
}

// acCompileSchema parses and checks one JSON Schema document.
func acCompileSchema(text string) (*acSchema, error) {
	raw, err := acParseJSON([]byte(text))
	if err != nil {
		return nil, err
	}
	object, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("a JSON Schema validator must be a JSON object")
	}
	c := &acCompiler{definitions: map[string]*acSchema{}}
	if defs, ok := object["definitions"]; ok {
		table, ok := defs.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("definitions must be an object")
		}
		names := make([]string, 0, len(table))
		for name := range table {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			schema, err := c.compile(table[name], "#/definitions/"+name, 1)
			if err != nil {
				return nil, err
			}
			c.definitions[name] = schema
		}
	}
	root, err := c.compile(object, "#", 0)
	if err != nil {
		return nil, err
	}
	for _, s := range c.pending {
		name, ok := strings.CutPrefix(s.ref, "#/definitions/")
		target := c.definitions[name]
		if !ok || target == nil {
			return nil, fmt.Errorf("$ref %q must name an entry of the schema's own definitions", s.ref)
		}
		s.target = target
	}
	// References must not form a cycle, and the schema expanded through its
	// references must stay small, so that no instance can make a validation
	// exceed the bound that the stored schema was accepted under.
	sizes := map[*acSchema]int{}
	visiting := map[*acSchema]bool{}
	var expand func(*acSchema) (int, error)
	expand = func(s *acSchema) (int, error) {
		if n, done := sizes[s]; done {
			return n, nil
		}
		visiting[s] = true
		defer delete(visiting, s)
		total := 1
		children := []*acSchema{s.additional, s.items, s.not, s.target}
		for _, sub := range s.properties {
			children = append(children, sub)
		}
		children = append(children, s.allOf...)
		children = append(children, s.anyOf...)
		children = append(children, s.oneOf...)
		for _, child := range children {
			if child == nil {
				continue
			}
			if visiting[child] {
				return 0, fmt.Errorf("recursive $ref %q is not supported by the simulator", s.ref)
			}
			n, err := expand(child)
			if err != nil {
				return 0, err
			}
			total += n
			if total > acSchemaMaxNodes {
				return 0, fmt.Errorf("the JSON Schema expands through its references beyond %d nodes", acSchemaMaxNodes)
			}
		}
		sizes[s] = total
		return total, nil
	}
	if _, err := expand(root); err != nil {
		return nil, err
	}
	for _, name := range acSortedKeys(c.definitions) {
		if _, err := expand(c.definitions[name]); err != nil {
			return nil, err
		}
	}
	return root, nil
}

func (c *acCompiler) compile(raw any, at string, depth int) (*acSchema, error) {
	c.nodes++
	if c.nodes > acSchemaMaxNodes || depth > acSchemaMaxDepth {
		return nil, fmt.Errorf("the JSON Schema exceeds the simulator's bounded size or nesting at %s", at)
	}
	object, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("the schema at %s must be a JSON object", at)
	}
	s := &acSchema{}
	keys := make([]string, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		value := object[key]
		var err error
		switch key {
		case "type":
			s.types, err = acTypes(value, at)
		case "properties":
			table, ok := value.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("properties at %s must be an object", at)
			}
			s.properties = map[string]*acSchema{}
			for name, sub := range table {
				if s.properties[name], err = c.compile(sub, at+"/properties/"+name, depth+1); err != nil {
					return nil, err
				}
			}
		case "required":
			list, ok := value.([]any)
			if !ok || len(list) == 0 {
				return nil, fmt.Errorf("required at %s must be a non-empty array", at)
			}
			for _, item := range list {
				name, ok := item.(string)
				if !ok || slices.Contains(s.required, name) {
					return nil, fmt.Errorf("required at %s must list distinct strings", at)
				}
				s.required = append(s.required, name)
			}
		case "additionalProperties":
			if allowed, ok := value.(bool); ok {
				s.additionalFalse = !allowed
			} else if s.additional, err = c.compile(value, at+"/additionalProperties", depth+1); err != nil {
				return nil, err
			}
		case "items":
			if _, tuple := value.([]any); tuple {
				return nil, fmt.Errorf("tuple items at %s are not supported by the simulator", at)
			}
			s.items, err = c.compile(value, at+"/items", depth+1)
		case "enum":
			list, ok := value.([]any)
			if !ok || len(list) == 0 {
				return nil, fmt.Errorf("enum at %s must be a non-empty array", at)
			}
			s.enum, s.hasEnum = list, true
			for _, candidate := range list {
				s.enumCost += acNodes(candidate)
			}
		case "minimum", "maximum":
			number, ok := acNumber(value)
			if !ok {
				return nil, fmt.Errorf("%s at %s must be a number", key, at)
			}
			if key == "minimum" {
				s.minimum = &number
			} else {
				s.maximum = &number
			}
		case "exclusiveMinimum", "exclusiveMaximum":
			flag, ok := value.(bool)
			if !ok {
				return nil, fmt.Errorf("%s at %s must be a boolean", key, at)
			}
			if key == "exclusiveMinimum" {
				s.exclusiveMin = flag
			} else {
				s.exclusiveMax = flag
			}
		case "minLength", "maxLength", "minItems", "maxItems", "minProperties", "maxProperties":
			n, ok := acNumber(value)
			if !ok || n < 0 || n != math.Trunc(n) || n > 1<<31 {
				return nil, fmt.Errorf("%s at %s must be a non-negative integer", key, at)
			}
			count := int(n)
			switch key {
			case "minLength":
				s.minLength = &count
			case "maxLength":
				s.maxLength = &count
			case "minItems":
				s.minItems = &count
			case "maxItems":
				s.maxItems = &count
			case "minProperties":
				s.minProperties = &count
			default:
				s.maxProperties = &count
			}
		case "pattern":
			text, ok := value.(string)
			if !ok {
				return nil, fmt.Errorf("pattern at %s must be a string", at)
			}
			if s.pattern, err = regexp.Compile(text); err != nil {
				return nil, fmt.Errorf("pattern at %s is not a supported RE2 expression", at)
			}
			if s.patternCost, err = acPatternCost(text); err != nil || s.patternCost > acMaxPatternProgram {
				return nil, fmt.Errorf("pattern at %s compiles to more than %d RE2 instructions", at, acMaxPatternProgram)
			}
			s.patternText = text
		case "uniqueItems":
			flag, ok := value.(bool)
			if !ok {
				return nil, fmt.Errorf("uniqueItems at %s must be a boolean", at)
			}
			s.uniqueItems = flag
		case "allOf", "anyOf", "oneOf":
			list, ok := value.([]any)
			if !ok || len(list) == 0 {
				return nil, fmt.Errorf("%s at %s must be a non-empty array", key, at)
			}
			var subs []*acSchema
			for i, item := range list {
				sub, err := c.compile(item, fmt.Sprintf("%s/%s/%d", at, key, i), depth+1)
				if err != nil {
					return nil, err
				}
				subs = append(subs, sub)
			}
			switch key {
			case "allOf":
				s.allOf = subs
			case "anyOf":
				s.anyOf = subs
			default:
				s.oneOf = subs
			}
		case "not":
			s.not, err = c.compile(value, at+"/not", depth+1)
		case "$ref":
			text, ok := value.(string)
			if !ok || !strings.HasPrefix(text, "#/definitions/") {
				return nil, fmt.Errorf("$ref at %s must be a local #/definitions/<name> reference", at)
			}
			s.ref = text
			c.pending = append(c.pending, s)
		default:
			if !acAnnotations[key] {
				return nil, fmt.Errorf("the JSON Schema keyword %q at %s is not supported by the simulator", key, at)
			}
		}
		if err != nil {
			return nil, err
		}
	}
	return s, nil
}

func acSortedKeys(m map[string]*acSchema) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// acPatternCost is the number of instructions of the compiled RE2 program.
func acPatternCost(text string) (int, error) {
	parsed, err := syntax.Parse(text, syntax.Perl)
	if err != nil {
		return 0, err
	}
	program, err := syntax.Compile(parsed.Simplify())
	if err != nil {
		return 0, err
	}
	return len(program.Inst), nil
}

func acTypes(value any, at string) ([]string, error) {
	valid := []string{"string", "number", "integer", "boolean", "object", "array", "null"}
	var names []string
	switch v := value.(type) {
	case string:
		names = []string{v}
	case []any:
		for _, item := range v {
			name, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("type at %s must name JSON Schema types", at)
			}
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("type at %s must name JSON Schema types", at)
	}
	for _, name := range names {
		if !slices.Contains(valid, name) {
			return nil, fmt.Errorf("type %q at %s is not a JSON Schema type", name, at)
		}
	}
	return names, nil
}

func acNumber(value any) (float64, bool) {
	n, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	f, err := n.Float64()
	return f, err == nil && !math.IsInf(f, 0)
}

// acParseJSON reads exactly one bounded JSON value, keeping numbers exact.
func acParseJSON(data []byte) (any, error) {
	if !utf8.Valid(data) {
		return nil, fmt.Errorf("the content is not valid UTF-8 JSON")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, fmt.Errorf("the content is not valid JSON")
	}
	if decoder.More() {
		return nil, fmt.Errorf("the content is not a single JSON value")
	}
	nodes := 0
	var walk func(any, int) error
	walk = func(v any, depth int) error {
		nodes++
		if nodes > acInstanceMaxNodes || depth > acInstanceMaxDepth {
			return fmt.Errorf("the JSON content exceeds the simulator's bounded size or nesting")
		}
		switch x := v.(type) {
		case map[string]any:
			for _, item := range x {
				if err := walk(item, depth+1); err != nil {
					return err
				}
			}
		case []any:
			for _, item := range x {
				if err := walk(item, depth+1); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(value, 0); err != nil {
		return nil, err
	}
	return value, nil
}

// acViolation is one InvalidConfigurationDetail.
type acViolation struct{ Constraint, Location, Reason, Value string }

type acRun struct {
	violations []acViolation
	steps      *int
	exhausted  bool
}

// spend charges n units of work to the validation budget and reports whether
// the validation may continue. Every loop over the instance or the schema is
// charged, so the cap bounds the whole validation, not only its recursion.
func (r *acRun) spend(n int) bool {
	*r.steps += n
	if r.exhausted || *r.steps > acValidationSteps {
		if !r.exhausted {
			r.add("bound", "#", "the validation exceeds the simulator's bounded work", nil)
		}
		r.exhausted = true
		return false
	}
	return true
}

func (r *acRun) add(constraint, at, reason string, value any) {
	if len(r.violations) >= acMaxViolations {
		return
	}
	encoded, _ := json.Marshal(value)
	text := string(encoded)
	if len(text) > acValuePreviewLength {
		text = text[:acValuePreviewLength]
		for !utf8.ValidString(text) {
			text = text[:len(text)-1]
		}
	}
	r.violations = append(r.violations, acViolation{Constraint: constraint, Location: at, Reason: reason, Value: text})
}

// acValidate checks one parsed instance and returns every violation found,
// in a deterministic order, up to a fixed cap.
func (s *acSchema) validate(value any) []acViolation {
	steps := 0
	run := &acRun{steps: &steps}
	s.check(value, "#", run, 0)
	if run.exhausted && !slices.ContainsFunc(run.violations, func(v acViolation) bool { return v.Constraint == "bound" }) {
		run.violations = append(run.violations, acViolation{Constraint: "bound", Location: "#", Reason: "the validation exceeds the simulator's bounded work"})
	}
	return run.violations
}

func acTypeOf(value any) string {
	switch v := value.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case json.Number:
		if f, ok := acNumber(v); ok && f == math.Trunc(f) {
			return "integer"
		}
		return "number"
	case string:
		return "string"
	case []any:
		return "array"
	}
	return "object"
}

func (s *acSchema) matches(value any, run *acRun, depth int) bool {
	probe := &acRun{steps: run.steps}
	s.check(value, "#", probe, depth+1)
	run.exhausted = run.exhausted || probe.exhausted
	return len(probe.violations) == 0
}

func (s *acSchema) check(value any, at string, run *acRun, depth int) {
	if !run.spend(1) || depth > 4*acSchemaMaxDepth+acInstanceMaxDepth {
		if !run.exhausted {
			run.add("bound", at, "the validation exceeds the simulator's bounded depth", nil)
		}
		run.exhausted = true
		return
	}
	if s.target != nil {
		s.target.check(value, at, run, depth+1)
	}
	kind := acTypeOf(value)
	if len(s.types) > 0 {
		ok := false
		for _, want := range s.types {
			if want == kind || want == "number" && kind == "integer" {
				ok = true
			}
		}
		if !ok {
			run.add("type: "+strings.Join(s.types, ","), at, fmt.Sprintf("expected type %s, found %s", strings.Join(s.types, " or "), kind), value)
		}
	}
	if s.hasEnum {
		if !run.spend(s.enumCost) {
			return
		}
		found := false
		for _, candidate := range s.enum {
			if acEqual(candidate, value) {
				found = true
			}
		}
		if !found {
			run.add("enum", at, "the value is not one of the allowed enum values", value)
		}
	}
	if f, ok := acNumber(value); ok {
		if s.minimum != nil && (f < *s.minimum || s.exclusiveMin && f == *s.minimum) {
			run.add(fmt.Sprintf("minimum: %v", *s.minimum), at, fmt.Sprintf("the value is below the %sminimum %v", acExclusive(s.exclusiveMin), *s.minimum), value)
		}
		if s.maximum != nil && (f > *s.maximum || s.exclusiveMax && f == *s.maximum) {
			run.add(fmt.Sprintf("maximum: %v", *s.maximum), at, fmt.Sprintf("the value is above the %smaximum %v", acExclusive(s.exclusiveMax), *s.maximum), value)
		}
	}
	if text, ok := value.(string); ok {
		// Matching is linear in the text times the compiled program, so both are charged.
		if !run.spend(len(text)/16+1) || s.pattern != nil && !run.spend(len(text)*s.patternCost/acRegexpUnit+1) {
			return
		}
		length := utf8.RuneCountInString(text)
		if s.minLength != nil && length < *s.minLength {
			run.add(fmt.Sprintf("minLength: %d", *s.minLength), at, "the string is shorter than minLength", value)
		}
		if s.maxLength != nil && length > *s.maxLength {
			run.add(fmt.Sprintf("maxLength: %d", *s.maxLength), at, "the string is longer than maxLength", value)
		}
		if s.pattern != nil && !s.pattern.MatchString(text) {
			run.add("pattern: "+s.patternText, at, "the string does not match the pattern", value)
		}
	}
	if list, ok := value.([]any); ok {
		if !run.spend(len(list)) {
			return
		}
		if s.minItems != nil && len(list) < *s.minItems {
			run.add(fmt.Sprintf("minItems: %d", *s.minItems), at, "the array has fewer items than minItems", value)
		}
		if s.maxItems != nil && len(list) > *s.maxItems {
			run.add(fmt.Sprintf("maxItems: %d", *s.maxItems), at, "the array has more items than maxItems", value)
		}
		if s.uniqueItems {
			seen := map[string]int{}
			for i, item := range list {
				key, ok := acCanonical(item, run)
				if !ok {
					return
				}
				if first, duplicate := seen[key]; duplicate {
					run.add("uniqueItems", at, fmt.Sprintf("items %d and %d are equal", first, i), value)
					break
				}
				seen[key] = i
			}
		}
		if s.items != nil {
			for i, item := range list {
				s.items.check(item, fmt.Sprintf("%s/%d", at, i), run, depth+1)
			}
		}
	}
	if object, ok := value.(map[string]any); ok {
		if s.minProperties != nil && len(object) < *s.minProperties {
			run.add(fmt.Sprintf("minProperties: %d", *s.minProperties), at, "the object has fewer properties than minProperties", value)
		}
		if s.maxProperties != nil && len(object) > *s.maxProperties {
			run.add(fmt.Sprintf("maxProperties: %d", *s.maxProperties), at, "the object has more properties than maxProperties", value)
		}
		if !run.spend(len(s.required) + len(object)) {
			return
		}
		for _, name := range s.required {
			if _, present := object[name]; !present {
				run.add("required: "+name, at, fmt.Sprintf("required property %s is missing", name), value)
			}
		}
		if len(s.properties) > 0 || s.additionalFalse || s.additional != nil {
			// Sorting costs n log n, so each key is charged the bit length of the count.
			if !run.spend(len(object) * bits.Len(uint(len(object)))) {
				return
			}
			names := make([]string, 0, len(object))
			for name := range object {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				child := at + "/" + acPointer.Replace(name)
				if sub, declared := s.properties[name]; declared {
					sub.check(object[name], child, run, depth+1)
				} else if s.additionalFalse {
					run.add("additionalProperties: false", child, fmt.Sprintf("property %s is not allowed", name), object[name])
				} else if s.additional != nil {
					s.additional.check(object[name], child, run, depth+1)
				}
			}
		}
	}
	for _, sub := range s.allOf {
		sub.check(value, at, run, depth+1)
	}
	if len(s.anyOf) > 0 && !slices.ContainsFunc(s.anyOf, func(sub *acSchema) bool { return sub.matches(value, run, depth) }) {
		run.add("anyOf", at, "the value matches none of the anyOf schemas", value)
	}
	if len(s.oneOf) > 0 {
		count := 0
		for _, sub := range s.oneOf {
			if sub.matches(value, run, depth) {
				count++
			}
		}
		if count != 1 {
			run.add("oneOf", at, fmt.Sprintf("the value matches %d of the oneOf schemas instead of exactly one", count), value)
		}
	}
	if s.not != nil && s.not.matches(value, run, depth) {
		run.add("not", at, "the value matches the forbidden not schema", value)
	}
}

func acExclusive(flag bool) string {
	if flag {
		return "exclusive "
	}
	return ""
}

// acEqual compares two parsed JSON values; numbers compare by value.
func acEqual(a, b any) bool {
	switch x := a.(type) {
	case json.Number:
		y, ok := b.(json.Number)
		if !ok {
			return false
		}
		fx, okx := acNumber(x)
		fy, oky := acNumber(y)
		return okx && oky && fx == fy
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !acEqual(x[i], y[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for key, item := range x {
			other, present := y[key]
			if !present || !acEqual(item, other) {
				return false
			}
		}
		return true
	}
	return a == b
}

var acPointer = strings.NewReplacer("~", "~0", "/", "~1")

// acNodes counts the values of a parsed JSON value.
func acNodes(value any) int {
	total := 1
	switch v := value.(type) {
	case []any:
		for _, item := range v {
			total += acNodes(item)
		}
	case map[string]any:
		for _, item := range v {
			total += acNodes(item)
		}
	}
	return total
}

// acCanonical renders a parsed JSON value so that equal values (numbers by
// value, objects by sorted keys) give equal text, charging the run one unit
// per node. It reports false when the validation budget is exhausted.
func acCanonical(value any, run *acRun) (string, bool) {
	var b strings.Builder
	var walk func(any) bool
	walk = func(v any) bool {
		if !run.spend(1) {
			return false
		}
		switch x := v.(type) {
		case nil:
			b.WriteString("null")
		case bool:
			b.WriteString(strconv.FormatBool(x))
		case json.Number:
			f, _ := acNumber(x)
			if f == 0 {
				f = 0
			}
			b.WriteString(strconv.FormatFloat(f, 'g', -1, 64))
		case string:
			b.WriteString(strconv.Quote(x))
		case []any:
			b.WriteByte('[')
			for _, item := range x {
				if !walk(item) {
					return false
				}
				b.WriteByte(',')
			}
			b.WriteByte(']')
		case map[string]any:
			keys := make([]string, 0, len(x))
			for key := range x {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			b.WriteByte('{')
			for _, key := range keys {
				b.WriteString(strconv.Quote(key))
				b.WriteByte(':')
				if !walk(x[key]) {
					return false
				}
				b.WriteByte(',')
			}
			b.WriteByte('}')
		}
		return true
	}
	if !walk(value) {
		return "", false
	}
	return b.String(), true
}
