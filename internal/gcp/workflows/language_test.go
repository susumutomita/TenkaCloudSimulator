package workflows

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// result runs a source whose waits take no time and returns the result as
// JSON, or the message of the error.
func result(t *testing.T, source, argument string) (string, *machine) {
	t.Helper()
	p, err := build(source)
	if err != nil {
		return err.Error(), nil
	}
	arg, err := decodeJSON([]byte(argument))
	if err != nil {
		t.Fatal(err)
	}
	began := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	m := &machine{program: p, seed: []byte("seed"), began: began, now: began, clock: time.Now, environment: map[string]string{"GOOGLE_CLOUD_LOCATION": "us-central1"},
		wait: func(until time.Time) (time.Time, error) { return until, nil }}
	v, err := m.run(arg)
	if r := (*raised)(nil); errors.As(err, &r) {
		return r.context(), m
	}
	if err != nil {
		t.Fatal(err)
	}
	if m.used != 0 || m.held != 0 || len(m.threads) != 0 || m.active != 0 {
		t.Errorf("the run left %d and %d bytes, %d threads and %d branches", m.used, m.held, len(m.threads), m.active)
	}
	text, err := encodeJSON(v, "", "")
	if err != nil {
		return err.Error(), m
	}
	return text, m
}

// The expected values are the ones of the reference of Workflows, where it has
// an example.
func TestExpressions(t *testing.T) {
	for expression, want := range map[string]string{
		`1 + 2 * 3 - 4`: `3`, `7 / 2`: `3.5`, `-7 // 2`: `-4`, `7 % 4`: `3`, `2 * 1.5`: `3`, `"a" + 1 + true + 2.5`: `"a1true2.5"`,
		`(1 + 2) * 3`: `9`, `not (1 == 2) and 1.0 == 1`: `true`, `false or 2 > 1`: `true`, `null == 1`: `false`, `"b" in m`: `true`, `3 in m.b`: `true`,
		`m.b[1] + m["b"][0]`: `5`, `"\u0041\"\n"`: `"A\"\n"`, `len("héllo")`: `5`, `keys(m)`: `["a","b"]`,
		`if(1 < 2, "y", "n")`: `"y"`, `default(map.get(m, "x"), "none")`: `"none"`, `map.get(m, ["a", "c"])`: `7`, `int("42") + int(2.9)`: `44`, `double("2.5")`: `2.5`,
		`get_type(m)`: `"map"`, `get_type(1.0)`: `"double"`, `string(1.5)`: `"1.5"`, `sys.get_env("GOOGLE_CLOUD_LOCATION")`: `"us-central1"`, `sys.get_env("X", "d")`: `"d"`,
		`base64.encode(hash.compute_checksum(text.encode("Hello World"), "SHA256"))`:                          `"pZGm1Av0IEBKARczz7exkNYsZb8LzaMrV7J32a2fFG4="`,
		`base64.encode(hash.compute_hmac(text.encode("key"), text.encode("Hello World", "UTF-8"), "SHA256"))`: `"QidPcoCDkuWLV9co1+PA5RY+rwfRZdwDEF9iq74afRE="`,
		`text.decode(base64.decode("SGVsbG8gV29ybGQ="))`:                                                      `"Hello World"`, `json.decode("{\"n\": [1, 2.5, null]}")`: `{"n":[1,2.5,null]}`, `json.encode_to_string(m.a)`: `"{\"c\":7}"`,
		`list.concat([1], 2)`: `[1,2]`, `list.concat(m.b, 4)`: `[2,3,4]`, `list.prepend(m.b, 4)`: `[4,2,3]`,
		`3 in [1, 2 + 1]`: `true`, `[]`: `[]`, `[1, "a"][1]`: `"a"`,
		`map.delete(m, "b")`: `{"a":{"c":7}}`, `map.merge(m, m.a)`: `{"a":{"c":7},"b":[2,3],"c":7}`, `map.merge_nested(m, json.decode("{\"a\":{\"d\":1}}"))`: `{"a":{"c":7,"d":1},"b":[2,3]}`,
		`math.abs(-123)`: `123`, `math.floor(-23.67)`: `-24`, `math.max(123, -456.7)`: `123`, `math.min(1, 2)`: `1`,
		`text.find_all("00000", "00")`: `[0,2]`, `text.find_all("Hello World", "l")`: `[2,3,9]`, `text.find_all_regex("HelloWorld", "Hello|World")`: `[{"index":0,"match":"Hello"},{"index":5,"match":"World"}]`,
		`text.match_regex("HelloWorld", "Goodbye")`: `false`, `text.replace_all("Hello World", "Hello", "Goodbye")`: `"Goodbye World"`, `text.replace_all_regex("one two", "one|two", "three")`: `"three three"`,
		`text.replace_all("ab", "", "-")`: `"-a-b-"`, `text.split("baaab", "aa")`: `["b","ab"]`, `text.substring("hello", 2, 4)`: `"ll"`, `text.substring("hello", -10, 10)`: `"hello"`, `text.to_upper("aé")`: `"AÉ"`,
		`text.url_decode("a%2Fb%2Fc%3Fitem%3Dd%2Be")`: `"a/b/c?item=d+e"`, `text.url_encode("a/b/c?item=d+e f")`: `"a%2Fb%2Fc%3Fitem%3Dd%2Be%20f"`, `text.url_encode_plus("a/b/c?item=d+e f")`: `"a%2Fb%2Fc%3Fitem%3Dd%2Be+f"`,
		`time.format(1720788633, "GMT")`: `"2024-07-12T12:50:33.000000Z"`, `time.format(1720788633, "Europe/Paris")`: `"2024-07-12T14:50:33.000000+02:00"`, `time.parse("2024-05-08T12:01:00.000000Z")`: `1715169660`,
		`sys.now()`: `1767323045`, `http.default_retry_predicate(json.decode("{\"code\":503}"))`: `true`,

		`1 / 0`: `ZeroDivisionError: division by zero`, `m.zz`: `KeyError: key not found: zz`, `m.b[2]`: `IndexError: index out of range: 2 of 2 elements`, `9223372036854775807 + 1`: `OverflowError: the result does not fit into a number`,
		`1 + true`: `Cannot use '+' with integer and boolean`, `"a" < "b"`: `The operands of '<' must be numbers; got: string and string`, `m == m`: `Cannot compare map and map with '=='`, `1 in null`: `The argument of 'in' must be a dict or an array; got: null`,
		`base64.decode("*")`: `The data is not valid Base64`, `text.encode("é", "US-ASCII")`: `The charset does not have the character 'é'`, `text.encode("e")`: `Bytes cannot be encoded as JSON. Encode them with base64.encode or decode them with text.decode`,
		`time.format(1, "localtime")`: `The timezone is not one of the tz database: "localtime"`,
		`text.match_regex("a", "(")`:  `The regular expression is not valid`, `text.split("a", "")`: `The separator must not be an empty string`,
		`nothing + 1`:                     `failed to build: error in step s: error evaluating return value: symbol 'nothing' is neither a variable nor a sub-workflow name`,
		`text.substring("a", 1)`:          `failed to build: error in step s: error evaluating return value: text.substring needs the argument "end"`,
		`http.get("https://example.com")`: `failed to build: error in step s: error evaluating return value: The simulator makes no HTTP requests from a workflow. It cannot call http.get`,
		`sys.log("a")`:                    `failed to build: error in step s: error evaluating return value: sys.log waits or writes, so only a call step can call it`,
		strings.Repeat(" ", 400) + "1":    `failed to build: error in step s: error parsing return value: the expression has more than 400 characters`,
	} {
		source := `{"main": {"params": ["m"], "steps": [{"s": {"return": ` + quote(t, "${"+expression+"}") + `}}]}}`
		got, _ := result(t, source, `{"b": [2, 3], "a": {"c": 7}}`)
		if got, _, _ = strings.Cut(got, "\nin step"); got != want {
			t.Errorf("%.80s: %s, want %s", expression, got, want)
		}
	}
}

// An expression cannot call a subworkflow that waits, also not through others
// that call each other.
func TestAnExpressionDoesNotWait(t *testing.T) {
	for last, want := range map[string]string{
		`{"call":"sys.sleep","args":{"seconds":1}}`: "failed to build: error in step e: error evaluating return value: a waits or writes, so only a call step can call it",
		`{"return":1}`: "1",
	} {
		source := `{"main":{"steps":[{"e":{"return":"${a()}"}}]},"a":{"steps":[{"s":{"call":"b","result":"r"}},{"t":{"return":"${r}"}}]},
			"b":{"steps":[{"u":{"switch":[{"condition":"${1 == 2}","call":"a"}]}},{"v":{"call":"c","result":"r"}},{"w":{"return":"${r}"}}]},"c":{"steps":[{"x":` + last + `}]}}`
		if got, _ := result(t, source, "null"); got != want {
			t.Errorf("%s, want %s", got, want)
		}
	}
}

func quote(t *testing.T, s string) string {
	t.Helper()
	text, err := encodeJSON(s, "", "")
	if err != nil {
		t.Fatal(err)
	}
	return text
}

// Each source has the result, or the first line of the error, above it.
func TestSteps(t *testing.T) {
	const cases = `
#= ["Value0","Value1",6,null,{"myKey":"changed"},"LastValue"]
- a:
    assign:
      - my_list: [0, 1, 2, 3, 4, 5]
      - idx: 0
      - my_list[0]: "Value0"
      - my_list[idx + 1]: "Value1"
      - my_list[len(my_list) - 1]: "LastValue"
      - number: 5
      - my_map: {"myKey": "myValue"}
      - my_list[2]: "${number+1}"
      - my_list[3]:
      - my_list[4]: "${my_map}"
      - my_list[4].myKey: changed
- b:
    switch:
      - condition: ${my_map.myKey == "myValue"}
        next: c
- skipped:
    raise: "a value was not copied"
- c:
    return: ${my_list}
#= {"total":60,"seen":[2,4],"i":1}
main:
  steps:
    - init:
        assign:
          - total: 0
          - seen: []
          - i: 0
    - loop:
        for:
          value: v
          index: at
          in: [10, 20, 30, 40]
          steps:
            - skip:
                switch:
                  - condition: ${v == 40}
                    next: break
            - nested:
                steps:
                  - add:
                      assign:
                        - total: ${total + v}
                        - local: ${at}
    - range:
        for:
          value: v
          range: [1, 4]
          steps:
            - odd:
                switch:
                  - condition: ${v % 2 == 1}
                    steps:
                      - next_one:
                          next: continue
            - keep:
                call: append
                args: {to: "${seen}", what: "${v}"}
                result: seen
    - again:
        switch:
          - condition: ${i == 0}
            assign:
              - i: ${i + 1}
        next: check
    - check:
        switch:
          - condition: ${i == 0}
            next: again
    - done:
        return:
          total: ${total}
          seen: ${seen}
          ${"i"}: ${i}
append:
  params: [to, what, unused: 5]
  steps:
    - r:
        return: ${list.concat(to, what)}
#= {"tries":3,"waited":3,"caught":"KeyError","message":"boom"}
main:
  steps:
    - init:
        assign:
          - n: 0
          - began: ${sys.now()}
          - out: {}
    - retried:
        try:
          steps:
            - count:
                assign:
                  - n: ${n + 1}
            - fail:
                switch:
                  - condition: ${n < 3}
                    raise: {code: 503, message: "${\"try \" + n}"}
        retry:
          predicate: ${busy}
          max_retries: 5
          backoff: {initial_delay: 1, max_delay: 60, multiplier: 2}
    - measured:
        assign:
          - out.tries: ${n}
          - out.waited: ${sys.now() - began}
    - caught:
        try:
          assign:
            - x: ${out.missing}
        except:
          as: e
          steps:
            - look:
                assign:
                  - out.caught: ${e.tags[0]}
    - again:
        try:
          call: thrower
        except:
          as: e
          assign:
            - out.message: ${e}
    - r:
        return: ${out}
busy:
  params: [e]
  steps:
    - r:
        return: ${e.code == 503}
thrower:
  steps:
    - t:
        raise: boom
#= {"order":["b","a","c"],"sum":10,"waited":3}
- init:
    assign:
      - order: []
      - sum: 0
      - began: ${sys.now()}
- branches:
    parallel:
      shared: [order]
      branches:
        - one:
            steps:
              - s1:
                  call: sys.sleep
                  args: {seconds: 2}
              - a1:
                  assign:
                    - order: ${list.concat(order, "a")}
        - two:
            steps:
              - s2:
                  call: sys.sleep
                  args: {seconds: 1}
              - a2:
                  assign:
                    - order: ${list.concat(order, "b")}
        - three:
            call: sys.sleep
            args: [3]
- late:
    assign:
      - order: ${list.concat(order, "c")}
- each:
    parallel:
      shared: [sum]
      concurrency_limit: 2
      for:
        value: v
        in: [1, 2, 3, 4]
        steps:
          - add:
              assign:
                - sum: ${sum + v}
- r:
    return: {order: "${order}", sum: "${sum}", waited: "${sys.now() - began}"}
#= {"ids":["1","3"],"context":"RuntimeError: \"how odd!\"\nin step \"check\", routine \"main\", line: 11","tags":["UnhandledBranchError","RuntimeError"]}
- failing:
    try:
      steps:
        - odd:
            parallel:
              for:
                value: n
                range: [0, 3]
                steps:
                  - check:
                      switch: [{condition: "${n % 2 != 0}", raise: "how odd!"}]
    except:
      as: e
      return: {ids: ["${e.branches[0].id}", "${e.branches[1].id}"], context: "${e.branches[0].error.context}", tags: "${e.tags}"}
#= null
- a:
    next: c
- b:
    raise: "not reached"
- c:
    steps:
      - d:
          next: end
      - e:
          raise: "not reached"
#= RecursionError: the calls are more than 20 deep
main:
  steps: [{a: {call: main}}]
#= failed to build: error in step r: error evaluating return value: symbol 'e' is neither a variable nor a sub-workflow name
- a:
    try: {raise: x}
    except: {as: e}
- r:
    return: ${e}
#= failed to build: error in step b: variable 'x' is assigned in a parallel step and must be in its shared list
- a:
    assign: [{x: 1}]
- p:
    parallel:
      for: {value: v, in: [1], steps: [{b: {assign: [{x: 2}]}}]}
#= failed to build: error in step b: next: no step "a" is in the list of this step or in one around it; a jump cannot enter or leave a loop or a branch
- a:
    for: {value: v, in: [1], steps: [{b: {next: a}}]}
#= failed to build: error in step a: loop step name should not be empty
- a:
    try: {for: {value: v, in: [1], steps: [{b: {next: continue}}]}}
    except: {as: e}
#= failed to build: line 1: the simulator does not read YAML anchors and aliases
- a: &x {return: 1}
#= failed to build: error in step b: return cannot stand in a parallel step
- a:
    parallel: {for: {value: v, in: [1], steps: [{b: {return: 1}}]}}
`
	for _, one := range strings.Split(cases, "\n#= ")[1:] {
		want, source, _ := strings.Cut(one, "\n")
		got, _ := result(t, source, "null")
		if !strings.HasPrefix(want, "{") {
			got, _, _ = strings.Cut(got, "\nin step")
		}
		var a, b value
		if strings.HasPrefix(want, "{") {
			a, _ = decodeJSON([]byte(got))
			b, _ = decodeJSON([]byte(want))
		}
		if a != nil {
			got, _ = encodeJSON(a, "", "")
			want, _ = encodeJSON(b, "", "")
		}
		if got != want {
			t.Errorf("%s\ngot  %s\nwant %s", source, got, want)
		}
	}
}

// Whatever a source multiplies, a run ends soon and holds a bounded memory.
func TestARunIsBounded(t *testing.T) {
	double := func(expression string) string {
		return `[{"a":{"assign":[{"x":"` + strings.Repeat("a", 1000) + `"},{"l":[1]}]}},{"b":{"assign":[` + expression + `],"next":"b"}}]`
	}
	loop := func(step string) string {
		return `[{"a":{"assign":[{"s":""},{"l":[]}]}},{"f":{"for":{"value":"i","range":[1,100000000000],"steps":[` + step + `]}}}]`
	}
	many := func(count int, item string) string { return strings.TrimSuffix(strings.Repeat(item+",", count), ",") }
	parallel := func(inner string) string {
		return `{"p%d":{"parallel":{"for":{"value":"v%d","in":[1],"steps":[` + inner + `]}}}}`
	}
	branch := make([]string, maxBranches+1)
	for i := range branch {
		branch[i] = fmt.Sprintf(`{"b%d":{"steps":[{"s%d":{"assign":[{"x":1}]}}]}}`, i, i)
	}
	// Two subworkflows that call each other as often as a source has room for.
	calls := func(name string) string {
		sum := `{"x":"${` + strings.TrimSuffix(strings.Repeat(name+"()+", 78), "+") + `}"}`
		return `{"steps":[{"` + name + `1":{"assign":[` + many(50, sum) + `]}},{"` + name + `2":{"assign":[` + many(50, sum) + `]}},{"` + name + `3":{"assign":[` + many(50, sum) + `]}}]}`
	}
	names := make([]string, 8000)
	for i := range names {
		names[i] = fmt.Sprintf(`"p%d":1`, i)
	}
	text := strings.Repeat("a", 1<<16)
	members := `{"m":{` + strings.Join(names, ",") + `}}`
	for name, c := range map[string]struct{ source, want string }{
		"source":      {"#" + strings.Repeat("x", maxSource) + "\n" + `[{"r":{"return":1}}]`, "failed to build: the source is larger than"},
		"values":      {`[{"r":{"return":[` + many(maxNodes, "1") + `]}}]`, "failed to build: the simulator reads at most 50000 values"},
		"assignments": {`[{"a":{"assign":[` + many(maxAssignments+1, `{"x":1}`) + `]}}]`, "failed to build: error in step a: line 1: assign must be a list of 1 to 50"},
		"conditions":  {`[{"a":{"switch":[` + many(maxConditions+1, `{"condition":true,"next":"end"}`) + `]}}]`, "failed to build: error in step a: line 1: switch must be a list of 1 to 50"},
		"branches":    {`[{"a":{"parallel":{"branches":[` + strings.Join(branch, ",") + `]}}}]`, "failed to build: error in step a: line 1: branches must be a list of 2 to 10"},
		"levels":      {"[" + fmt.Sprintf(parallel(parallel(parallel(`{"s":{"assign":[{"x":1}]}}`))), 1, 1, 2, 2, 3, 3) + "]", "failed to build: error in step p3: parallel steps stand at most 2 deep"},
		"level calls": {`{"main":{"steps":[{"m":{"call":"again","result":"r"}},{"e":{"return":"${r}"}}]},"again":{"steps":[{"i":{"assign":[{"m":""}]}},
			{"p":{"parallel":{"shared":["m"],"for":{"value":"v","in":[1],"steps":[{"c":{"try":{"steps":[{"k":{"call":"again","result":"r"}},{"w":{"assign":[{"m":"${r}"}]}}]},
			"except":{"as":"e","steps":[{"o":{"assign":[{"m":"${e.message}"}]}}]}}}]}}}},{"z":{"return":"${m}"}}]}}`, `"Parallel steps run at most 2 deep`},
		"text":          {double(`{"x":"${x + x}"}`), "The string is larger than the limit"},
		"list":          {double(`{"l":["${l}","${l}"]}`), "The value is larger than the memory limit"},
		"variables":     {double(`{"l":"${list.concat(l, x)}"}`), "The variables are larger than the memory limit"},
		"replace":       {double(`{"x":"${text.replace_all(x, \"\", x)}"}`), "The string is larger than the limit"},
		"replace regex": {double(`{"x":"${text.replace_all_regex(x, \"a\", x)}"}`), "The string is larger than the limit"},
		"pattern":       {double(`{"y":"${text.match_regex(x, x + \"a\")}"}`), "The simulator accepts a regular expression of at most 1000 bytes"},
		"depth":         {double(`{"l":["${l}"]}`), "The simulator holds at most 100 lists and maps in one another"},
		"steps":         {loop(`{"n":{"assign":[{"s":"${i}"}]}}`), "The execution ran more than 100000 steps"},
		"copies":        {loop(`{"n":{"assign":[{"l":"${list.concat(l, null)}"}]}}`), "The execution needs more computation"},
		"regex":         {double(`{"y":"${text.find_all_regex(x + x, \"(a?){500}(a{0,500}){2}b\")}"}`), "The execution needs more computation"},
		"regex matches": {double(`{"y":"${text.find_all_regex(x + x, \"a*b|a\")}"}`), "The execution needs more computation"},
		"one regex":     {`[{"a":{"assign":[{"x":"` + text + `"}]}},{"r":{"return":"${text.find_all_regex(x + x, \"a*b|a\")}"}}]`, "The execution needs more computation"},
		"long search":   {`[{"a":{"assign":[{"x":"` + text + `"},{"y":"${text.substring(x + x, 0, 131064) + \"oy}.'gwD\"}"},{"x":"${x + x + x + x}"}]}},{"b":{"assign":[{"l":"${len(text.replace_all(x, y, \"\")) + len(text.split(x, y)) + len(text.find_all(x, y))}"}],"next":"b"}}]`, "The execution needs more computation"},
		"equal texts":   {`[{"a":{"assign":[{"x":"` + text + `"},{"y":"${x + x}"},{"z":"${x + x}"}]}},{"b":{"assign":[{"l":"${y == z and z == y and y == z}"}],"next":"b"}}]`, "The execution needs more computation"},
		"member":        {`[{"a":{"assign":[{"x":"` + text + `"},{"m":{}},{"m[x]":1}]}},{"b":{"assign":[` + many(50, `{"l":"${x in m and m[x] == 1}"}`) + `],"next":"b"}}]`, "The execution needs more computation"},
		"keys":          {`[{"a":{"assign":[` + members + `]}},{"b":{"assign":[{"l":"${keys(m)}"}],"next":"b"}}]`, "The execution needs more computation"},
		"arguments":     {`{"main":{"steps":[{"a":{"assign":[` + members + `]}},{"b":{"try":{"call":"f","args":"${m}"},"except":{"as":"e","steps":[{"n":{"next":"b"}}]}}}]},"f":{"params":["p0"],"steps":[{"r":{"return":1}}]}}`, "The execution needs more computation"},
		"parameters":    {`{"main":{"steps":[{"r":{"return":1}}]},"f":{"params":[` + strings.ReplaceAll(strings.Join(names, ","), ":1", "") + `],"steps":[{"r":{"return":1}}]}}`, "failed to build: line 1: the simulator takes at most 50 parameters"},
		"zones":         {loop(`{"n":{"assign":[{"s":"${time.format(i, \"Asia/Tokyo\")}"}]}}`), "The execution ran more than 100000 steps"},
		"many calls":    {`{"main":{"steps":[{"r":{"return":1}}]},"aa":` + calls("bb") + `,"bb":` + calls("aa") + `}`, "1"},
		"iterations":    {`[{"p":{"parallel":{"for":{"value":"i","range":[1,1000000000],"steps":[{"r":{"raise":"no"}}]}}}}]`, "The execution has more than 100 unhandled exceptions"},
		"jumps":         {double(`{"l":["${l[0]}"]}`), "The execution ran more than"},
		"nesting":       {strings.Repeat("[", 200) + strings.Repeat("]", 200), "failed to build: the simulator reads at most 100 lists and maps"},
	} {
		began := time.Now()
		got, _ := result(t, c.source, "null")
		if !strings.HasPrefix(got, c.want) {
			t.Errorf("%s: %.200s, want %s", name, got, c.want)
		}
		took := time.Since(began)
		t.Logf("%s: %s", name, took)
		if took > time.Minute {
			t.Errorf("%s took %s", name, took)
		}
	}
}

// The search charges for each character. It must find what package regexp finds.
func TestTheSearchFindsWhatPackageRegexpFinds(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	pick := func(of ...string) string { return of[random.IntN(len(of))] }
	var pattern func(depth int) string
	pattern = func(depth int) string {
		if depth == 0 {
			return pick("a", "b", "é", ".", "[ab]", "[^a]", `\b`, `\B`, "^", "$", "(?m:^)", "(?m:$)", `\z`, "", "(?i:A)", `\w`, "(?s:.)", `\n`)
		}
		x, y := pattern(depth-1), pattern(depth-1)
		return pick(x+y, x+y, "(?:"+x+"|"+y+")", "("+x+")*", "(?:"+x+")+", "(?:"+x+")?", "(?:"+x+")*?", "(?:"+x+"){1,3}", "(?:"+x+"){2}"+y)
	}
	runs := &thread{m: &machine{}}
	for range 20000 {
		p, s := pattern(random.IntN(4)), ""
		for range random.IntN(9) {
			s += pick("a", "b", "é", "\n", "A", " ", "\xff")
		}
		compiled, err := regexp.Compile(p)
		if err != nil {
			t.Fatalf("%q: %v", p, err)
		}
		compiled.Longest()
		for _, most := range []int{-1, 1} {
			runs.m.work = 0
			found, err := runs.search(s, p, most)
			got := [][]int{}
			for _, m := range found {
				got = append(got, []int{m.from, m.to})
			}
			if want := compiled.FindAllStringIndex(s, most); err != nil || fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("%q in %q, at most %d: %v %v, want %v", p, s, most, got, err, want)
			}
		}
	}
}

// The same for the search of a text, which reads each character once.
func TestTheSearchFindsWhatPackageStringsFinds(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	some := func(most int) (s string) {
		for range random.IntN(most) {
			s += []string{"a", "a", "b", "é"}[random.IntN(4)]
		}
		return s
	}
	runs := &thread{m: &machine{}}
	for range 20000 {
		runs.m.work = 0
		s, sub := some(20), some(5)
		found, err := runs.places(s, sub)
		if err != nil {
			t.Fatal(err)
		}
		got, err := replaced(s, found, "-")
		if want := strings.ReplaceAll(s, sub, "-"); err != nil || got != want {
			t.Fatalf("%q in %q: %v %v, want %v", sub, s, got, err, want)
		}
	}
}

// A tag can make something else than a text of what looks like an expression.
func TestTagsOfTheSource(t *testing.T) {
	for source, want := range map[string]string{
		`{!!bool "${x}": 1}`:          "failed to build: error in step a: line 1: the key of a map must be a text",
		`{!!null "${x}": "${1 + 1}"}`: "failed to build: error in step a: line 1: the key of a map must be a text",
		`{!!int "7": 1}`:              `{"7":1}`,
		`{!!str "${string(1)}": 1}`:   `{"1":1}`,
		`!!bool "${x}"`:               "failed to build: error in step a: line 1: ${x} is not a boolean",
		`!!null "${x}"`:               "null",
		`[true, FALSE, !!str true]`:   `[true,false,"true"]`,
		`!!binary aGk=`:               "failed to build: error in step a: line 1: the simulator does not read the YAML tag !!binary",
	} {
		if got, _ := result(t, "- a: {return: "+source+"}", "null"); got != want {
			t.Errorf("%s: %s, want %s", source, got, want)
		}
	}
	if got, _ := result(t, `- a: {call: sys.sleep, args: {!!bool "${x}": 1}}`, "null"); !strings.Contains(got, "must be a text") {
		t.Error(got)
	}
}

// The values that no variable holds yet count too, so that two executions
// cannot fill the memory of the simulator.
func TestAnExecutionHoldsLittle(t *testing.T) {
	const f = `"f":{"params":["p"],"steps":[{"r":{"return":"${json.encode_to_string(p[0], p[1])}"}}]}`
	list := func(count int, item string) string { return strings.TrimSuffix(strings.Repeat(item+",", count), ",") }
	assign := `{"a":{"assign":[{"h":"` + strings.Repeat(" ", 1<<14) + `"},{"h":"${h + h + h + h}"},{"p":[[1],{"prefix":"${h}"}]}]}},`
	some := `\"` + strings.Repeat("a", 32) + `\"`
	text := `text.replace_all(text.replace_all(` + some + "+" + some + `, \"a\", ` + some + `), \"a\", ` + some + `)`
	keys := make([]string, 3000)
	for i := range keys {
		keys[i] = fmt.Sprintf(`"${f(p) + \"%d\"}":1`, i)
	}
	for name, source := range map[string]string{
		"items": `{"main":{"steps":[` + assign + `{"b":{"assign":[{"x":[` + list(8000, `"${f(p)}"`) + `]}]}}]},` + f + `}`,
		"parts": `{"main":{"steps":[` + assign + `{"b":{"assign":[{"x":[` + list(3000, `[["${f(p)}"]]`) + `]}]}}]},` + f + `}`,
		"keys":  `{"main":{"steps":[` + assign + `{"b":{"assign":[{"x":{` + strings.Join(keys, ",") + `}}]}}]},` + f + `}`,
		"loops": `{"main":{"steps":[{"b":{"call":"g"}}]},"g":{"steps":[{"l":{"for":{"value":"v","in":["${` + text + `}","${` + text + `}"],"steps":[{"c":{"call":"g"}}]}}}]}}`,
	} {
		done, most := make(chan struct{}), uint64(0)
		var watch sync.WaitGroup
		runtime.GC()
		watch.Go(func() {
			for {
				var now runtime.MemStats
				runtime.ReadMemStats(&now)
				most = max(most, now.HeapAlloc)
				select {
				case <-done:
					return
				case <-time.After(2 * time.Millisecond):
				}
			}
		})
		began := time.Now()
		got, _ := result(t, source, "null")
		close(done)
		watch.Wait()
		t.Logf("%s: %.120s after %s with at most %d MiB", name, got, time.Since(began), most>>20)
		if !strings.Contains(got, "memory limit") || most > 200<<20 {
			t.Errorf("%s: %.200s with %d MiB", name, got, most>>20)
		}
	}
}
