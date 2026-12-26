package expression

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func evaluate(text string, dialect Dialect, budget *Budget) (any, error) {
	node, err := Parse(text, dialect)
	if err != nil {
		return nil, err
	}
	return (&Scope{Budget: budget, Library: TemplateLibrary}).Eval(node)
}

func bounded(steps, text int) *Budget {
	return NewBudget(context.Background(), 5*time.Second, steps, text)
}

// The expected values are those of the official function reference.
func TestTemplateFunctions(t *testing.T) {
	for text, want := range map[string]string{
		`concat('prefix', '-', 5, 'it''s')`:                                      `"prefix-5it's"`,
		`contains(createObject('one', 'a'), 'ONE')`:                              `true`,
		`contains('OneTwoThree', 'one')`:                                         `false`,
		`indexOf('TEST', 't')`:                                                   `0`,
		`lastIndexOf('test', 'T')`:                                               `3`,
		`union(json('{"a":{"b":1}}'), json('{"a":{"c":2}}'))`:                    `{"a":{"b":1,"c":2}}`,
		`intersection(createArray(1, 2, 3), createArray(3, 2))`:                  `[2,3]`,
		`if(equals(1, 1), 'yes', div(1, 0))`:                                     `"yes"`,
		`format('{0}, {1}. Formatted number: {2:N0}', 'Hello', 'User', 8175133)`: `"Hello, User. Formatted number: 8,175,133"`,
		`format('{0,5}|{1:D3}|{{x}}', 'ab', 7)`:                                  `"   ab|007|{x}"`,
		`padLeft(123, 5, '0')`:                                                   `"00123"`,
		`split('one;two,three', createArray(',', ';'))`:                          `["one","two","three"]`,
		`dateTimeAdd('2024-01-01 00:00:00Z', 'P1Y')`:                             `"2024-12-31T00:00:00Z"`,
		`dateTimeAdd('2020-04-07 14:53:14Z', '-P9D', 'd')`:                       `"03/29/2020"`,
		`dateTimeToEpoch('2023-05-02T15:16:13Z')`:                                `1683040573`,
		`parseCidr('10.144.0.0/20')`:                                             `{"broadcast":"10.144.15.255","cidr":20,"firstUsable":"10.144.0.1","lastUsable":"10.144.15.254","netmask":"255.255.240.0","network":"10.144.0.0"}`,
		`cidrSubnet('fdad:3236:5555::/48', 52, 4)`:                               `"fdad:3236:5555:4000::/52"`,
		`cidrHost('10.144.3.0/24', 0)`:                                           `"10.144.3.1"`,
		`uri('http://contoso.org/firstpath/azuredeploy.json', 'myscript.sh')`:    `"http://contoso.org/firstpath/myscript.sh"`,
		`reduce(range(0, 4), 0, lambda('cur', 'next', 'i', if(equals(mod(lambdaVariables('i'), 2), 0), add(lambdaVariables('cur'), lambdaVariables('next')), lambdaVariables('cur'))))`: `2`,
		`sort(createArray(3, 1, 2), lambda('a', 'b', less(lambdaVariables('a'), lambdaVariables('b'))))`:                                                                                `[1,2,3]`,
		`map(filter(range(0, 6), lambda('i', greater(lambdaVariables('i'), 3))), lambda('x', 'i', createObject('v', lambdaVariables('x'), 'at', lambdaVariables('i'))))[1].v`:           `5`,
		`tryGet(createObject('a', createArray(1)), 'a', 7)`: `null`,
		`length(guid('a', 'b'))`:                            `36`,
	} {
		value, err := evaluate(text, Template, bounded(1000, 10000))
		if err != nil {
			t.Errorf("%s: %v", text, err)
			continue
		}
		if got, _ := json.Marshal(value); string(got) != want {
			t.Errorf("%s = %s, want %s", text, got, want)
		}
	}
}

// The library searches text itself, so that no search can run unpaid. It must
// find what the standard library finds, also where a part overlaps itself.
func TestSearch(t *testing.T) {
	words := []string{""}
	for i := 0; len(words[i]) < 8; i++ {
		words = append(words, words[i]+"a", words[i]+"b")
	}
	list := func(parts []string) []any {
		out := []any{}
		for _, part := range parts {
			out = append(out, part)
		}
		return out
	}
	for _, part := range words[1:31] { // up to four letters
		for _, text := range words {
			for name, want := range map[string]any{
				"contains": strings.Contains(text, part), "indexof": int64(strings.Index(text, part)), "lastindexof": int64(strings.LastIndex(text, part)),
				"split": list(strings.Split(text, part)), "replace": strings.ReplaceAll(text, part, "-"),
			} {
				args := []any{text, part}
				if name == "replace" {
					args = append(args, "-")
				}
				if got, err := common[name].Call(&Scope{Budget: bounded(1000, 1000)}, args); err != nil || !reflect.DeepEqual(got, want) {
					t.Fatalf("%s(%q, %q) = %v, want %v: %v", name, text, part, got, want, err)
				}
			}
		}
	}
	long := strings.Repeat("ab", 1<<16)
	if found, err := bounded(1000, 1<<20).Contains(long, long[1:]); err == nil {
		t.Errorf("a search of %d characters was not paid: %v", len(long), found)
	}
}

// A short expression can ask for unbounded work or size. Every such request
// must fail with a language error, and quickly.
func TestEvaluationIsBounded(t *testing.T) {
	started := time.Now()
	double := `'0123456789'`
	for i := 0; i < 12; i++ {
		double = "concat(" + double + "," + double + ")"
	}
	share := `reduce(range(0, 60), 'x', lambda('a', 'b', createArray(lambdaVariables('a'), lambdaVariables('a'))))`
	for name, text := range map[string]string{
		"long":     "'" + strings.Repeat("a", MaxLength) + "'",
		"deep":     strings.Repeat("not(", 100) + "true()" + strings.Repeat(")", 100),
		"parts":    "createArray(" + strings.Repeat("1,", maxNodes) + "1)",
		"text":     double,
		"shared":   "json(string(" + share + "))",
		"member":   "'x'[" + share + "]",
		"try":      "tryGet('x', " + share + ")",
		"width":    `format(join(map(range(0, 2000), lambda('i', '{0,1000}')), ''), 'x')`,
		"loops":    `map(range(0, 10000), lambda('a', map(range(0, 10000), lambda('b', 1))))`,
		"range":    `range(0, 2000000000)`,
		"padding":  `padLeft('a', 2000000000)`,
		"replace":  `replace('` + strings.Repeat("a", 10000) + `', 'a', '` + strings.Repeat("b", 1000) + `')`,
		"overflow": `mul(9223372036854775807, 2)`,
		"index":    `createArray(1)[9223372036854775807]`,
	} {
		_, err := evaluate(text, Template, bounded(20000, 100000))
		var fault *Error
		if !errors.As(err, &fault) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if spent := time.Since(started); spent > 10*time.Second {
		t.Errorf("refusing took %v", spent)
	}
}
