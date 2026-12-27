package expression

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"
)

// More values of the function reference, and of .NET for the formats.
var referenceValues = map[string]string{
	`and(true(), not(false()))`: `true`, `or(false(), equals('a', 'A'))`: `false`, `bool('true')`: `true`, `bool(0)`: `false`, `bool('0')`: `false`,
	`min(createArray(0, 3, 2, 5, 4))`: `0`, `max(0, 3, 2, 5, 4)`: `5`, `sub(7, 3)`: `4`, `div(8, 3)`: `2`, `mod(7, 3)`: `1`, `mul(5, 3)`: `15`,
	`int('4')`: `4`, `float('3.5')`: `3.5`, `equals(createArray(1, createObject('a', 2)), createArray(1, createObject('a', 2)))`: `true`,
	`equals(createObject('a', 1), createObject('a', 2))`: `false`, `equals(createArray(1), createArray(1, 2))`: `false`, `equals(null(), 1)`: `false`,
	`less('A', 'a')`: `true`, `greaterOrEquals('A', 'a')`: `false`, `lessOrEquals(1, 2)`: `true`,
	`concat(createArray('1-1'), createArray('2-1', '2-2'))`: `["1-1","2-1","2-2"]`, `contains(createArray('one', 'two'), 'two')`: `true`,
	`length(createObject('a', 1, 'b', 2))`: `2`, `empty(createArray())`: `true`, `empty(json('{}'))`: `true`, `empty('')`: `true`, `empty(null())`: `true`,
	`first(createArray('one', 'two'))`: `"one"`, `last('One Two')`: `"o"`, `first('')`: `""`, `last(createArray())`: `null`, `last(createArray(1, 2))`: `2`,
	`skip('one two three', 4)`: `"two three"`, `skip(createArray(1, 2, 3), 2)`: `[3]`, `take('one two three', 2)`: `"on"`, `take(createArray(1, 2, 3), 2)`: `[1,2]`,
	`union(createArray('one', 'two'), createArray('two', 'three'))`:              `["one","two","three"]`,
	`intersection(json('{"one":"a","two":"b"}'), json('{"one":"a","two":"z"}'))`: `{"one":"a"}`,
	`indexOf(createArray('a', 'b', 'a'), 'a')`:                                   `0`, `lastIndexOf(createArray('a', 'b', 'a'), 'a')`: `2`,
	`substring('one two three', 4, 3)`: `"two"`, `substring('one two', 4)`: `"two"`, `distinct(createArray(1, 1, 2))`: `[1,2]`,
	`string(true())`: `"True"`, `string(null())`: `""`, `join(createArray('a', 'b'), '-')`: `"a-b"`, `toUpper('a')`: `"A"`, `trim(' a ')`: `"a"`,
	`base64ToString(base64('one'))`: `"one"`, `base64ToJson(base64('{"a":1}'))`: `{"a":1}`, `uriComponentToString(uriComponent('a b/c'))`: `"a b/c"`,
	`length(uniqueString('a'))`: `13`, `like('Contoso', 'con*o')`: `true`, `like('abc', 'a?d')`: `false`,
	`objectKeys(json('{"b":1,"a":2}'))`: `["a","b"]`, `items(json('{"b":1,"a":2}'))`: `[{"key":"a","value":2},{"key":"b","value":1}]`,
	`shallowMerge(createArray(json('{"a":{"b":1}}'), json('{"a":{"c":2}}')))`:            `{"a":{"c":2}}`,
	`groupBy(createArray('ab', 'ac', 'b'), lambda('x', first(lambdaVariables('x'))))`:    `{"a":["ab","ac"],"b":["b"]}`,
	`toObject(createArray('a', 'b'), lambda('x', lambdaVariables('x')), lambda('x', 1))`: `{"a":1,"b":1}`,
	`mapValues(json('{"a":1}'), lambda('v', add(lambdaVariables('v'), 1)))`:              `{"a":2}`, `dateTimeFromEpoch(1683040573)`: `"2023-05-02T15:16:13Z"`,
	`dateTimeAdd('2020-04-07 14:53:14Z', 'PT3H', 'yyyy-MM-ddTHH:mm:ssZ')`:               `"2020-04-07T17:53:14Z"`,
	`dateTimeAdd('2020-04-07 14:53:14Z', '-PT1S', 'dddd ddd MMMM MMM yy h:m:s tt fff')`: `"Tuesday Tue April Apr 20 2:53:13 PM 000"`,
	`format('{0:F1} {1:P0} {2:X} {3:x4} {4:G}', 5, 1, 255, 10, 3)`:                      `"5.0 100 % FF 000a 3"`, `format('{0,-4}|{1:N2}', 'ab', -1234)`: `"ab  |-1,234.00"`,
	`parseCidr('10.0.0.0/30').lastUsable`: `"10.0.0.2"`, `if(false(), 1, 2)`: `2`,
}

func TestMoreTemplateFunctions(t *testing.T) {
	for text, want := range referenceValues {
		value, err := evaluate(text, Template, bounded(1000, 10000))
		if got, _ := json.Marshal(value); err != nil || string(got) != want {
			t.Errorf("%s = %s, want %s: %v", text, got, want, err)
		}
	}
}

// Wherever the steps or the text of an expression run out, the expression ends
// with an error of the language. It never has another value.
func TestABudgetCanEndAnywhere(t *testing.T) {
	for text, want := range referenceValues {
		for _, budget := range []func(n int) *Budget{
			func(n int) *Budget { return bounded(n, 10000) }, func(n int) *Budget { return bounded(1000, n) },
		} {
			for n := 0; ; n++ {
				b := budget(n)
				value, err := evaluate(text, Template, b)
				if err == nil {
					if got, _ := json.Marshal(value); string(got) != want {
						t.Errorf("%s = %s with a budget of %d, want %s", text, got, n, want)
					}
					break
				}
				if fault := (*Error)(nil); !errors.As(err, &fault) || b.Spent() == nil || n == 1000 {
					t.Fatalf("%s with a budget of %d: %v", text, n, err)
				}
			}
		}
	}
}

// Every function answers arguments of any kind with a value that JSON can
// carry or with an error of the language.
func TestFunctionsTakeOrRefuseAnyArguments(t *testing.T) {
	samples := []any{nil, true, int64(-1), int64(3), 2.5, "", "a", "10.0.0.0/8", "2024-01-01 00:00:00Z", []any{}, []any{"a", int64(1)}, map[string]any{"a": int64(1)}}
	for name, f := range TemplateLibrary {
		for count := f.Min; count <= min(3, max(f.Max, f.Min+1)); count++ {
			at := make([]int, count)
			for {
				call := &Node{Name: name}
				for _, i := range at {
					call.Args = append(call.Args, &Node{Literal: samples[i]})
				}
				value, err := (&Scope{Budget: bounded(1000, 10000), Library: TemplateLibrary}).Eval(call)
				if fault := (*Error)(nil); err != nil && !errors.As(err, &fault) {
					t.Fatalf("%s of %v: %v", name, at, err)
				}
				if _, bad := json.Marshal(value); bad != nil {
					t.Fatalf("%s of %v: %v", name, at, bad)
				}
				i := slices.IndexFunc(at, func(i int) bool { return i < len(samples)-1 })
				if i < 0 {
					break
				}
				at[i]++
				clear(at[:i])
			}
		}
	}
}

func TestFormats(t *testing.T) {
	at := time.Date(2026, 3, 4, 5, 6, 7, 120_000_000, time.FixedZone("", 9*3600))
	for format, want := range map[string]string{
		"yyyy-MM-dd HH:mm:ss.fff": "2026-03-04 05:06:07.120", "FFF": "12", "%h": "5", "'at' H \\H": "at 5 H", "zzz": "+09:00", "%z": "+09", "%K": "+09:00", "K": "", "t tt": "A AM",
		"o":     "2026-03-04T05:06:07.1200000+09:00",
		"'open": "", "ffffffff": "", "?": "", "K'": "",
	} {
		got, err := FormatDate(at, format)
		if want == "" && format != "?" && err == nil || want != "" && (err != nil || got != want) {
			t.Errorf("%s: %q, want %q: %v", format, got, want, err)
		}
	}
	for _, c := range []struct {
		value        any
		format, want string
	}{{int64(-5), "D3", "-005"}, {1234.5, "N1", "1,234.5"}, {-2.0, "F", "-2.00"}, {0.5, "P", "50.00 %"}, {int64(-1), "X", "FFFFFFFF"}, {int64(-3), "C", "(¤3.00)"}, {int64(3), "C0", "¤3"}, {2.5, "G", "2.5"}, {2.5, "", "2.5"},
		{2.5, "D", ""}, {"a", "D", ""}, {int64(1), "Q", ""}, {int64(1), "Dx", ""}} {
		if got, err := FormatNumber(c.value, c.format); got != c.want || (err == nil) != (c.want != "") {
			t.Errorf("%v as %q: %q, want %q: %v", c.value, c.format, got, c.want, err)
		}
	}
	for text, want := range map[string]time.Duration{"P1DT2H3M4S": 26*time.Hour + 184*time.Second, "-PT1.5S": -1500 * time.Millisecond, "P": 0, "PT": 0, "P1": 0, "P1S": 0, "PT1M1H": 0, "x": 0, "P99999999Y": 0, "P1W": 7 * 24 * time.Hour} {
		if got, err := Duration(text); got != want || (err == nil) != (want != 0) {
			t.Errorf("%s: %v, want %v: %v", text, got, want, err)
		}
	}
}
