package catalog

import (
	"strings"
	"testing"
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
	// A schema that refers to itself terminates with a violation, not a hang.
	loop, err := acCompileSchema(`{"definitions":{"a":{"$ref":"#/definitions/a"}},"$ref":"#/definitions/a"}`)
	if err != nil {
		t.Fatal(err)
	}
	if v := check(t, loop, `1`); len(v) == 0 {
		t.Fatal("recursive reference reported no violation")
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
