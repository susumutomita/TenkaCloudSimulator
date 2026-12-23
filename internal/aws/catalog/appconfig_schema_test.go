package catalog

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestAppConfigSchemaSubset(t *testing.T) {
	schema, err := acCompileSchema(`{"$schema":"http://json-schema.org/draft-04/schema#","definitions":{"port":{"type":"integer","minimum":1,"maximum":65535}},
	 "type":"object","required":["name","port"],"additionalProperties":false,
	 "properties":{"name":{"type":"string","minLength":2,"maxLength":5,"pattern":"^[a-z]+$"},"port":{"$ref":"#/definitions/port"},
	  "tags":{"type":"array","items":{"type":"string"},"minItems":1,"maxItems":2,"uniqueItems":true},
	  "mode":{"enum":["a",1,null]},"rate":{"type":"number","minimum":0,"exclusiveMinimum":true},
	  "either":{"anyOf":[{"type":"string"},{"type":"integer"}]},"one":{"oneOf":[{"type":"integer"},{"minimum":5}]},"nope":{"not":{"type":"null"}},
	  "all":{"allOf":[{"type":"integer"},{"maximum":3}]}}}`)
	if err != nil {
		t.Fatal(err)
	}
	ok := `{"name":"abc","port":80,"tags":["x","y"],"mode":1.0,"rate":0.5,"either":3,"one":2,"nope":1,"all":2}`
	if v := check(t, schema, ok); len(v) != 0 {
		t.Fatalf("valid instance refused: %v", v)
	}
	for instance, want := range map[string]string{
		`{"name":"abc"}`:                                "required: port",
		`{"name":"a","port":80}`:                        "minLength",
		`{"name":"ABC","port":80}`:                      "pattern",
		`{"name":"abcdef","port":80}`:                   "maxLength",
		`{"name":"abc","port":0}`:                       "minimum",
		`{"name":"abc","port":80000}`:                   "maximum",
		`{"name":"abc","port":"80"}`:                    "type",
		`{"name":"abc","port":80,"x":1}`:                "additionalProperties",
		`{"name":"abc","port":80,"tags":[]}`:            "minItems",
		`{"name":"abc","port":80,"tags":["a","a"]}`:     "uniqueItems",
		`{"name":"abc","port":80,"tags":["a","b","c"]}`: "maxItems",
		`{"name":"abc","port":80,"mode":2}`:             "enum",
		`{"name":"abc","port":80,"rate":0}`:             "minimum",
		`{"name":"abc","port":80,"either":true}`:        "anyOf",
		`{"name":"abc","port":80,"one":7}`:              "oneOf",
		`{"name":"abc","port":80,"nope":null}`:          "not",
		`{"name":"abc","port":80,"all":5}`:              "maximum",
		`[]`:                                            "type",
	} {
		found := false
		for _, v := range check(t, schema, instance) {
			found = found || strings.Contains(v.Constraint, want)
		}
		if !found {
			t.Errorf("%s: no %s violation", instance, want)
		}
	}
	if _, err := acParseJSON([]byte(`{"a":`)); err == nil {
		t.Fatal("truncated JSON accepted")
	}
	if _, err := acParseJSON([]byte(`{} {}`)); err == nil {
		t.Fatal("two values accepted")
	}
	if _, err := acParseJSON([]byte(strings.Repeat("[", 100) + strings.Repeat("]", 100))); err == nil {
		t.Fatal("deep nesting accepted")
	}
	if _, err := acCompileSchema(`{"$ref":"#/definitions/missing"}`); err == nil {
		t.Fatal("dangling reference accepted")
	}
	// A schema that refers to itself is refused when it is stored.
	if _, err := acCompileSchema(`{"definitions":{"a":{"$ref":"#/definitions/a"}},"$ref":"#/definitions/a"}`); err == nil {
		t.Fatal("recursive reference accepted")
	}
}

func check(t *testing.T, s *acSchema, instance string) []acViolation {
	t.Helper()
	value, err := acParseJSON([]byte(instance))
	if err != nil {
		t.Fatal(err)
	}
	return s.validate(value)
}

func TestAppConfigSchemaTypesAndEquality(t *testing.T) {
	s, err := acCompileSchema(`{"type":["string","null"],"enum":["a",null,[1,{"k":2}],{"x":[true]}],"minProperties":1,"maxProperties":2}`)
	if err != nil {
		t.Fatal(err)
	}
	for _, ok := range []string{`"a"`, `null`} {
		if v := check(t, s, ok); len(v) != 0 {
			t.Errorf("%s: %v", ok, v)
		}
	}
	for _, bad := range []string{`1`, `"b"`, `{"x":[true]}`, `[1,{"k":2}]`} {
		if v := check(t, s, bad); len(v) == 0 {
			t.Errorf("%s accepted", bad)
		}
	}
	both, _ := acCompileSchema(`{"enum":[[1,{"k":2}],{"x":[true]},2.0]}`)
	for _, ok := range []string{`[1,{"k":2}]`, `{"x":[true]}`, `2`} {
		if v := check(t, both, ok); len(v) != 0 {
			t.Errorf("%s: %v", ok, v)
		}
	}
	for _, bad := range []string{`[1,{"k":3}]`, `[1]`, `{"x":[false]}`, `{"y":[true]}`, `{}`} {
		if v := check(t, both, bad); len(v) == 0 {
			t.Errorf("%s accepted", bad)
		}
	}
	props, _ := acCompileSchema(`{"minProperties":1,"maxProperties":1,"additionalProperties":{"type":"integer"}}`)
	if v := check(t, props, `{}`); len(v) == 0 {
		t.Error("empty object accepted")
	}
	if v := check(t, props, `{"a":1,"b":"x"}`); len(v) < 2 {
		t.Errorf("violations %v", v)
	}
	for _, bad := range []string{`{"type":[]}`, `{"type":[1]}`, `{"required":[]}`, `{"required":["a","a"]}`, `{"minLength":-1}`, `{"minimum":"1"}`, `{"exclusiveMinimum":1}`, `{"allOf":[]}`, `{"not":1}`, `{"enum":[]}`, `{"uniqueItems":1}`, `{"properties":[]}`, `{"definitions":[]}`, `{"pattern":1}`, `{"additionalProperties":1}`} {
		if _, err := acCompileSchema(bad); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
	msg := (&acInvalidConfiguration{failure: &fault{message: "m"}}).Error()
	if msg != "m" {
		t.Fatal(msg)
	}
}

func TestAppConfigSchemaWorkIsBounded(t *testing.T) {
	// A reference cycle is refused when the schema is stored, whether it goes
	// through anyOf, allOf or not.
	_, named := acCompileSchema(`{"definitions":{"a":{"anyOf":[{"$ref":"#/definitions/a"}]}},"$ref":"#/definitions/a"}`)
	if named == nil || !strings.Contains(named.Error(), `"#/definitions/a"`) {
		t.Errorf("the refusal does not name the reference: %v", named)
	}
	for _, cyc := range []string{
		`{"definitions":{"a":{"anyOf":[{"$ref":"#/definitions/a"}]}},"$ref":"#/definitions/a"}`,
		`{"definitions":{"a":{"not":{"$ref":"#/definitions/b"}},"b":{"$ref":"#/definitions/a"}}}`,
		`{"definitions":{"a":{"properties":{"x":{"$ref":"#/definitions/a"}}}}}`,
	} {
		if _, err := acCompileSchema(cyc); err == nil {
			t.Errorf("accepted %s", cyc)
		}
	}
	// 23 levels of doubling references expand to millions of nodes.
	var b strings.Builder
	b.WriteString(`{"definitions":{`)
	for i := 0; i < 23; i++ {
		fmt.Fprintf(&b, `"d%d":{"allOf":[{"$ref":"#/definitions/d%d"},{"$ref":"#/definitions/d%d"}]},`, i, i+1, i+1)
	}
	b.WriteString(`"d23":{"type":"integer"}},"$ref":"#/definitions/d0"}`)
	if _, err := acCompileSchema(b.String()); err == nil {
		t.Error("an exponentially expanding schema was accepted")
	}
	// A large instance cannot exceed the step budget under an accepted schema.
	s, err := acCompileSchema(`{"type":"array","items":{"anyOf":[{"not":{"type":"string"}},{"type":"integer"}]}}`)
	if err != nil {
		t.Fatal(err)
	}
	run := &acRun{steps: new(int)}
	instance := make([]any, 0)
	for i := 0; i < acValidationSteps; i++ {
		instance = append(instance, json.Number("1"))
	}
	s.check(instance, "#", run, 0)
	if !run.exhausted {
		t.Fatal("the step budget did not stop the validation")
	}
	if v := s.validate(instance); len(v) == 0 || v[len(v)-1].Constraint != "bound" && v[0].Constraint != "bound" {
		t.Fatalf("an exhausted validation passed: %v", v[:min(len(v), 2)])
	}
	// An exhausted probe under not must not turn into a pass.
	n, _ := acCompileSchema(`{"items":{"not":{"allOf":[{"type":"integer"},{"type":"integer"},{"type":"integer"}]}}}`)
	if v := n.validate(instance); len(v) == 0 {
		t.Fatal("exhaustion passed through not")
	}
}

// Each charge to the step cap is pinned by an input that is expensive only
// through that loop, so removing the charge makes the validation run on. The
// work after the charge finds a violation, so one after "bound" shows that the
// validation ran on after the cap.
func TestAppConfigEachChargeIsPinned(t *testing.T) {
	copies := func(n int, member string) string {
		return `{"allOf":[` + strings.TrimSuffix(strings.Repeat(member+",", n), ",") + `]}`
	}
	run := func(name, schema string, instance any) {
		t.Helper()
		s, err := acCompileSchema(schema)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		done := make(chan []acViolation, 1)
		go func() { done <- s.validate(instance) }()
		select {
		case violations := <-done:
			// The list of violations must not be full, or it hides the later ones.
			if n := len(violations); n == 0 || n >= acMaxViolations || violations[n-1].Constraint != "bound" {
				t.Errorf("%s: the validation did not stop at the step cap (%d violations)", name, n)
			}
		// Only a validation without an end takes this long. The step cap, not
		// the speed of the machine, decides whether the test passes.
		case <-time.After(2 * time.Minute):
			t.Fatalf("%s: the validation does not end", name)
		}
	}
	// A pattern is charged by text length times its compiled program.
	run("pattern", copies(20, `{"pattern":"(a{0,200}){0,1}b{0,200}c{0,200}d$"}`), strings.Repeat("a", 200000))
	if _, err := acCompileSchema(copies(20, `{"pattern":"(a{0,999}){0,1}b{0,999}c{0,999}$"}`)); err == nil {
		t.Error("the 3,000-instruction pattern was accepted")
	}
	if _, err := acCompileSchema(`{"pattern":"(((a{1,50}){1,50}){1,50}){1,50}"}`); err == nil {
		t.Error("an oversized pattern program was accepted")
	}
	// uniqueItems is charged per node it canonicalizes, not only per element.
	wide := make([]any, 20000)
	for i := range wide {
		wide[i] = json.Number("1")
	}
	run("canonical", copies(30, `{"uniqueItems":true}`), []any{wide, wide})
	// An enum is charged by the size of its candidates; 45 references reuse one enum.
	var enum strings.Builder
	enum.WriteString(`{"definitions":{"e":{"enum":[`)
	for i := 0; i < 30000; i++ {
		if i > 0 {
			enum.WriteString(",")
		}
		fmt.Fprint(&enum, i)
	}
	enum.WriteString(`]}},"allOf":[`)
	enum.WriteString(strings.TrimSuffix(strings.Repeat(`{"$ref":"#/definitions/e"},`, 45), ","))
	enum.WriteString(`]}`)
	run("enum", enum.String(), "x")
	// Sorting the keys of a large object is charged n log n. Fourteen copies stay
	// under the cap. The sort of the last copy exceeds it, so that copy must not
	// go on to refuse the keys.
	object := map[string]any{}
	for i := 0; i < 5000; i++ {
		object[fmt.Sprint("k", i)] = json.Number("1")
	}
	run("sort", `{"allOf":[`+strings.Repeat(`{"properties":{"a":{}}},`, 14)+`{"additionalProperties":false}]}`, object)
}

func TestAppConfigPatternAndListChargesArePinnedByRate(t *testing.T) {
	// 300,000 characters under a pattern of about 100 instructions cost 27 million
	// instruction visits: over the cap at 8 per step, under it at 64 per step.
	cost, err := acPatternCost(`a{0,90}`)
	if err != nil || cost < 60 || cost > 200 {
		t.Fatalf("pattern program size %d (%v)", cost, err)
	}
	if visits := 300000 * cost; visits <= acValidationSteps*acRegexpUnit || visits >= acValidationSteps*64 {
		t.Fatalf("the input no longer separates the unit of %d: %d visits", acRegexpUnit, visits)
	}
	s, err := acCompileSchema(`{"pattern":"a{0,90}"}`)
	if err != nil {
		t.Fatal(err)
	}
	violations := s.validate(strings.Repeat("a", 300000))
	found := false
	for _, v := range violations {
		found = found || v.Constraint == "bound"
	}
	if !found {
		t.Error("the pattern charge did not stop a long match")
	}
	// An array is charged per element before any element is looked at.
	long := make([]any, 300000)
	for i := range long {
		long[i] = json.Number("1")
	}
	list, err := acCompileSchema(`{"allOf":[{"minItems":1},{"minItems":1},{"minItems":1},{"minItems":1}]}`)
	if err != nil {
		t.Fatal(err)
	}
	found = false
	for _, v := range list.validate(long) {
		found = found || v.Constraint == "bound"
	}
	if !found {
		t.Error("the array length charge did not stop the validation")
	}
}
