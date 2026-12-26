package workflows

import (
	"strings"
	"testing"
)

// The build says what is wrong with a source and where.
func TestSourcesThatDoNotBuild(t *testing.T) {
	for source, want := range map[string]string{
		"\xff": "not valid UTF-8", "": "the source is empty", "a: [": "line 1", "- a: {return: 1}\n---\n- b: {return: 1}": "more than one YAML document",
		`"a"`: "must be a list of steps, or a map with main", `{"main":{"steps":[{"a":{"return":1}}]},"1a":{"steps":[]}}`: "not a valid name of a subworkflow",
		`{"other":{"steps":[{"a":{"return":1}}]}}`: "the main workflow is missing", `{"main":{}}`: "has no steps", `{"main":1}`: "must be a map",
		`{"main":{"steps":[],"steps":[]}}`: "is there twice", `{"main":{"step":[]}}`: `unexpected "step"`, `{? [a] : 1}`: "the key of a map must be a text",
		`{"main":{"params":1,"steps":[{"a":{"return":1}}]}}`:               "params must be a list",
		`{"main":{"params":[1a],"steps":[{"a":{"return":1}}]}}`:            "a parameter must be a name",
		`{"main":{"params":["a","b"],"steps":[{"a":{"return":1}}]}}`:       "takes one parameter",
		`{"main":{"params":[{a: "${1}"}],"steps":[{"a":{"return":1}}]}}`:   "cannot be an expression",
		`{"main":{"params":[{a: ["${1}"]}],"steps":[{"a":{"return":1}}]}}`: "cannot be an expression",
		`{"main":{"steps":[]}}`: "at least one step", `[1]`: "with its name as the only key", `[{"":{"return":1}}]`: "not a valid name of a step",
		`[{"a":{"return":1}},{"a":{"return":1}}]`: "is there twice in the workflow", `[{"a":1}]`: "a map with what it does", `[{"a":{}}]`: "a step must have one of",
		`[{"a":{"return":1,"raise":2}}]`: "a step has either", `[{"a":{"return":1,"color":2}}]`: `unexpected "color"`, `[{"a":{"steps":1}}]`: "steps must be a list",
		`[{"a":{"next":[]}}]`: "must be the name of a step", `[{"a":{"next":"b"}}]`: `no step "b"`, `[{"a":{"next":"break"}}]`: "outside of a loop",
		`[{"a":{"parallel":{"branches":[{"b":{"steps":[{"c":{"next":"end"}}]}},{"d":{"steps":[{"e":{"return":1}}]}}]}}}]`: "cannot stand in a parallel step",
		`[{"a":{"parallel":{"for":{"value":"v","in":[1],"steps":[{"c":{"next":"break"}}]}}}}]`:                            "cannot leave a parallel step",
		`[{"a":{"assign":[1]}}]`: "a map with one variable", `[{"a":{"assign":[{"x":"${1 +}"}]}}]`: "expression",
		`[{"a":{"assign":[{"1 + 1":1}]}}]`: "not a variable or an element of one", `[{"a":{"assign":[{"x[":1}]}}]`: "error in step a",
		`[{"a":{"switch":[1]}}]`: "a map with a condition", `[{"a":{"switch":[{"condition":"${y}","next":"end"}]}}]`: "'y' is neither", `[{"a":{"switch":[{"condition":true,"next":[]}]}}]`: "must be the name of a step",
		`[{"a":{"switch":[{"condition":true,"color":1}]}}]`: `unexpected "color"`,
		`[{"a":{"for":1}}]`: "the loop must be a map", `[{"a":{"for":{"value":"v"}}}]`: "either in or range", `[{"a":{"for":{"value":"v","index":"i","range":[1,2],"steps":[]}}}]`: "has no index",
		`[{"a":{"for":{"value":"1","in":[1],"steps":[]}}}]`: "must be the name of a variable", `[{"a":{"for":{"value":"v","index":"1","in":[1],"steps":[]}}}]`: "must be the name of a variable",
		`[{"a":{"for":{"value":"v","in":"${y}","steps":[{"b":{"return":1}}]}}}]`: "'y' is neither",
		`[{"a":{"parallel":1}}]`: "must be a map", `[{"a":{"parallel":{"exception_policy":"stop"}}}]`: "continueAll", `[{"a":{"parallel":{"concurrency_limit":"${y}","for":{"value":"v","in":[1],"steps":[{"b":{"assign":[{"y":1}]}}]}}}}]`: "'y' is neither",
		`[{"a":{"parallel":{"shared":1}}}]`: "a list of variables", `[{"a":{"parallel":{"shared":["1"]}}}]`: "a list of variables", `[{"a":{"parallel":{}}}]`: "either branches or for",
		`[{"a":{"parallel":{"branches":[1,2]}}}]`: "a branch must be a map", `[{"a":{"parallel":{"branches":[{"b":1},{"c":1}]}}}]`: "a map with what it does",
		`[{"a":{"try":{"return":1}}}]`: "retry, except or both", `[{"a":{"try":{"color":1},"except":{"as":"e"}}}]`: "color", `[{"a":{"try":{"return":1},"except":{}}}]`: "must have as",
		`[{"a":{"try":{"return":1},"except":{"as":"1"}}}]`: "must be the name of a variable", `[{"a":{"try":{"for":{"value":"v","in":[1],"steps":[{"b":{"return":1}}]}},"except":{"as":"e"}}}]`: "loop step name",
		`[{"a":{"try":{"return":1},"retry":{"color":1}}}]`: `unexpected "color"`, `[{"a":{"try":{"return":1},"retry":{"max_retries":1}}}]`: "must have a predicate",
		`[{"a":{"try":{"return":1},"retry":{"predicate":"${http.default_retry_predicate}","backoff":{"color":1}}}}]`: `unexpected "color"`,
		`[{"a":{"try":{"return":1},"retry":{"predicate":"${http.default_retry_predicate}","backoff":1}}}]`:           "backoff must be a map",
		`[{"a":{"try":{"return":1},"retry":{"predicate":"${http.default_retry_predicate}","max_retries":"${y}"}}}]`:  "'y' is neither",
		`[{"a":{"try":{"return":1},"retry":{"predicate":"a"}}}]`:                                                     "must be ${name}", `[{"a":{"try":{"return":1},"retry":"${len}"}}]`: "retry must be a map", `[{"a":{"try":{"return":1},"retry":{"predicate":"${len}"}}}]`: "a subworkflow with one parameter",
		`[{"a":{"call":[]}}]`: "must be the name of a function", `[{"a":{"call":"nothing"}}]`: "'nothing' is neither a function", `[{"a":{"call":"sys.log","args":1}}]`: "a map or a list", `[{"a":{"call":"sys.sleep","args":{"seconds":"${y}"}}}]`: "'y' is neither",
		`[{"a":{"call":"sys.sleep","args":{"${1}":1}}}]`: "cannot be an expression", `[{"a":{"call":"sys.sleep","args":[1,2]}}]`: "takes 1 arguments, not 2", `[{"a":{"call":"sys.sleep","args":{"minutes":1}}}]`: "minutes",
		`[{"a":{"call":"sys.sleep","args":{"seconds":1},"result":"1"}}]`: "must be the name of a variable",
		`[{"a":{"return":.inf}}]`: "must be finite", `[{"a":{"return":!!int "x"}}]`: "not an integer", `[{"a":{"return":!!float "x"}}]`: "not a double", `[{"a":{"return":!!bool "x"}}]`: "not a boolean",
		`[{"a":{"return":!own x}}]`: "YAML tag",
	} {
		got, _ := result(t, source, "null")
		if !strings.Contains(got, want) {
			t.Errorf("%s\nis %s\nwithout %q", source, got, want)
		}
	}
}

// What a value or an operand cannot be is known only in the run.
func TestRunsThatFail(t *testing.T) {
	for expression, want := range map[string]string{
		`not 1`: "The operand of 'not' must be a boolean", `-"a"`: "The operand of '-' must be a number", `-(-9223372036854775807 - 1)`: "OverflowError", `true and 1`: "must be booleans",
		`m[1]`: "The key of a map must be a string", `m.b["a"]`: "The index of a list must be an integer", `m.b.c.d`: "The index of a list must be an integer", `1[0]`: "Only a list or a map has elements", `m.a.c.d`: "Only a list or a map has elements", `1 in m`: "The key of a map must be a string", `9 in m.b`: "false",
		`true == true`: "true", `true == 1`: "Cannot compare", `1 <= 1`: "true", `1 >= 2`: "false", `1e308 * 10`: "OverflowError", `"\t\r\\/"`: `\t`,
		`"a`: "has no end", `"\q"`: "unknown escape", `"\u12"`: "incomplete", `"\ud800"`: "not a character", `1 $ 2`: "unexpected character", `99999999999999999999`: "not an integer", `1e999`: "not a double",
		`m.1`: "unexpected", `m b`: "unexpected", `(1`: "expected", `[1`: "expected", `[1 2]`: "expected", `len(m`: "expected", `(len)(m)`: "only a function can be called", `m[`: "unexpected", `)`: "unexpected", `1 +`: "unexpected",
	} {
		got, _ := result(t, `{"main":{"params":["m"],"steps":[{"s":{"return":`+quote(t, "${"+expression+"}")+`}}]}}`, `{"b":[2,3],"a":{"c":7}}`)
		if !strings.Contains(got, want) {
			t.Errorf("%s: %s, want %s", expression, got, want)
		}
	}
	for steps, want := range map[string]string{
		`{"a":{"raise":"${m.x}"}}`: "KeyError", `{"a":{"raise":1}}`: "Only a string or a map can be raised", `{"a":{"return":{"${m.b[0]}":1}}}`: "The key of a map must be a string", `{"a":{"return":["${m.x}"]}}`: "KeyError",
		`{"a":{"assign":[{"x":"${m.x}"}]}}`: "KeyError", `{"a":{"assign":[{"x":1},{"x.y":1}]}}`: "Only an element of a list or a map", `{"a":{"assign":[{"x":{}},{"x.y.z":1}]}}`: "KeyError", `{"a":{"assign":[{"x":{}},{"x[1]":1}]}}`: "The key of a map must be a string",
		`{"a":{"assign":[{"x":[1]},{"x[5]":1}]}}`: "IndexError", `{"a":{"assign":[{"x":[1]},{"x[m.x]":1}]}}`: "KeyError", `{"a":{"assign":[{"x":[1]},{"x[\"a\"]":1}]}}`: "must be an integer",
		`{"a":{"call":"len","args":"${m.x}","result":"r"}}`: "KeyError", `{"a":{"call":"len","args":"${1 + 1}","result":"r"}}`: "The arguments of a call must be a map or a list",
		`{"a":{"switch":[{"condition":"${m.x}","next":"end"}]}}`: "KeyError", `{"a":{"switch":[{"condition":"${m.b[0]}","next":"end"}]}}`: "The condition must be a boolean", `{"a":{"switch":[{"condition":"${m.b[0] == 2}"}]}}`: "null",
		`{"a":{"for":{"value":"v","in":"${m}","steps":[{"b":{"return":1}}]}}}`: "A loop runs over a list", `{"a":{"for":{"value":"v","range":[1],"steps":[{"b":{"return":1}}]}}}`: "a list of two numbers", `{"a":{"for":{"value":"v","range":["a",1],"steps":[{"b":{"return":1}}]}}}`: "two numbers; got: string",
		`{"a":{"for":{"value":"v","range":[2,1],"steps":[{"b":{"return":1}}]}}}`: "null", `{"a":{"for":{"value":"v","range":[0.5,2],"steps":[{"b":{"return":"${v}"}}]}}}`: "0.5", `{"a":{"for":{"value":"v","range":"${m.x}","steps":[{"b":{"return":1}}]}}}`: "KeyError",
		`{"a":{"parallel":{"concurrency_limit":"${m.b[0] - 2}","for":{"value":"v","in":[1],"steps":[{"b":{"assign":[{"y":1}]}}]}}}}`: "must be a positive integer", `{"a":{"parallel":{"concurrency_limit":"${m.x}","for":{"value":"v","in":[1],"steps":[{"b":{"assign":[{"y":1}]}}]}}}}`: "KeyError",
		`{"a":{"parallel":{"for":{"value":"v","in":[],"steps":[{"b":{"assign":[{"y":1}]}}]}}}}`: "null", `{"a":{"parallel":{"for":{"value":"v","in":"${m}","steps":[{"b":{"assign":[{"y":1}]}}]}}}}`: "A loop runs over a list",
		`{"a":{"try":{"raise":"no"},"retry":{"predicate":"${http.default_retry_predicate}","max_retries":"${-m.b[0]}"}}}`: "max_retries must be an integer", `{"a":{"try":{"raise":"no"},"retry":{"predicate":"${http.default_retry_predicate}","max_retries":"${m.x}"}}}`: "KeyError",
		`{"a":{"try":{"raise":"no"},"retry":{"predicate":"${again}"}}}`: "must return a boolean", `{"a":{"try":{"raise":"no"},"retry":{"predicate":"${http.default_retry_predicate}","max_retries":0}}}`: "no",
		`{"a":{"try":{"raise":{"code":503}},"retry":{"predicate":"${http.default_retry_predicate}","backoff":{"initial_delay":"${-m.b[0]}"}}}}`: "initial_delay must be a number", `{"a":{"try":{"raise":{"code":503}},"retry":{"predicate":"${http.default_retry_predicate}","backoff":{"max_delay":"${m.x}"}}}}`: "KeyError",
	} {
		got, _ := result(t, `{"main":{"params":["m"],"steps":[`+steps+`]},"again":{"params":["e"],"steps":[{"z":{"return":1}}]}}`, `{"b":[2,3],"a":{"c":7}}`)
		if !strings.Contains(got, want) {
			t.Errorf("%s: %s, want %s", steps, got, want)
		}
	}
}
