package catalog

import (
	"math"
	"strings"
	"testing"
	"time"
)

var fraudTestTypes = map[string]string{"amount": "FLOAT", "count": "INTEGER", "email": "STRING", "country": "STRING", "vip": "BOOLEAN", "seen": "DATETIME"}

func fraudTestEnv(t *testing.T, values map[string]string) *fraudEnv {
	t.Helper()
	env := &fraudEnv{values: map[string]fraudValue{}, now: time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)}
	for name, text := range values {
		value, ok := fraudParseValue(fraudTestTypes[name], text)
		if !ok {
			t.Fatalf("test value %s=%q", name, text)
		}
		env.values[name] = value
	}
	if _, sent := env.values["seen"]; !sent {
		env.values["seen"] = fraudValue{kind: fraudDatetime, null: true}
	}
	return env
}

func TestFraudExpressionsEvaluateTheDocumentedLanguage(t *testing.T) {
	env := fraudTestEnv(t, map[string]string{"amount": "120.5", "count": "7", "email": "Jane@Gmail.com", "country": "US", "vip": "true"})
	cases := map[string]bool{
		`$count < 100`:                          true,
		`$count in [5, 7, 25, 100]`:             true,
		`$count not in [5, 7]`:                  false,
		`$country != "US"`:                      false,
		`$count == 7`:                           true,
		`$amount >= 120.5 and $amount <= 120.5`: true,
		`$count > 7 or $amount > 100`:           true,
		`$count + $amount < 10`:                 false,
		`$count - 2 == 5 and $count * 2 == 14 and $count % 4 == 3`: true,
		`$count / 2 == 3.5`: true,
		`7.5 % 2 == 1.5 and $amount * 2 == 241.0 and $amount - 0.5 == 120`:   true,
		`regex_match(".*@gmail\.com", lowercase($email))`:                    true,
		`regex_match(".*@gmail\.com", $email)`:                               false,
		`regex_match("Jane", $email)`:                                        false,
		`regex_match("^Jane.*", $email)`:                                     true,
		`uppercase($country) == "US" and lowercase($country) == "us"`:        true,
		`$email in ["a@b.c", "Jane@Gmail.com"]`:                              true,
		`$seen == null`:                                                      true,
		`$seen != null`:                                                      false,
		`$email != null and null != $count`:                                  true,
		`null == null`:                                                       true,
		`$count < 100 and $country != "US" or ($count * 100.0 > $amount)`:    true,
		`!($count < 100)`:                                                    false,
		`!$vip or $vip`:                                                      true,
		`$vip == "True"`:                                                     true,
		`$vip != "False" and $vip == $vip`:                                   true,
		`-$count == -7 and - 3 < $count and $count in [-1, 7]`:               true,
		"# high value\n$amount > 100 # trailing":                             true,
		`getcurrentdatetime() == "2026-11-06T12:00:00Z"`:                     true,
		`isbefore(getcurrentdatetime(), "2019-11-30T01:01:01Z") == "False"`:  true,
		`isafter(getcurrentdatetime(), "2019-11-30T01:01:01Z") == "True"`:    true,
		`isbefore(getcurrentdatetime(), "2050-11-30T01:05:01.5Z")`:           true,
		`getepochmilliseconds("2019-11-30T01:01:01Z") == 1575075661000`:      true,
		`getepochmilliseconds(getcurrentdatetime()) - 1000 == 1793966399000`: true,
		`"a\"b" == "a\"b" and "a\\.b" != "a.b"`:                              true,
		`9007199254740993 == 9007199254740992.0`:                             false,
		`9007199254740993 > 9007199254740992.0`:                              true,
		`$count == 7.0 and 7.0 in [7]`:                                       true,
		// An or stops at the first true value and an and at the first false one.
		`$count == 7 or $count / 0 > 1`:  true,
		`$count != 7 and $count % 0 > 1`: false,
	}
	for expression, want := range cases {
		node, err := fraudCompile(expression, fraudTestTypes)
		if err != nil {
			t.Errorf("%s: %v", expression, err)
			continue
		}
		got, err := node.eval(env)
		if err != nil || got.b != want {
			t.Errorf("%s = %v, %v; want %v", expression, got.b, err, want)
		}
	}
	seen := fraudTestEnv(t, map[string]string{"seen": "2026-11-06T11:59:59.999Z", "count": "1", "amount": "1", "email": "x", "country": "x", "vip": "false"})
	for expression, want := range map[string]bool{`isbefore($seen, getcurrentdatetime())`: true, `isafter($seen, getcurrentdatetime())`: false, `$seen == "2026-11-06T11:59:59.999Z"`: true,
		`$seen == null`: false, `$vip == "True"`: false, `getepochmilliseconds($seen) == 1793966399999`: true} {
		node, err := fraudCompile(expression, fraudTestTypes)
		if err != nil {
			t.Fatalf("%s: %v", expression, err)
		}
		if got, err := node.eval(seen); err != nil || got.b != want {
			t.Errorf("%s = %v, %v; want %v", expression, got.b, err, want)
		}
	}
}

func TestFraudExpressionsRefuseWhatTheReferenceDoesNotShow(t *testing.T) {
	cases := map[string]string{
		``:                                       "expected a value",
		`$count`:                                 "must evaluate to a Boolean",
		`$count + 1`:                             "must evaluate to a Boolean",
		`$unknown > 1`:                           "not a variable of the detector's event type",
		`$ > 1`:                                  "must be followed by a name",
		`!(`:                                     "expected a value",
		`-(`:                                     "expected a value",
		`($count >`:                              "expected a value",
		`lowercase($count +) == "x"`:             "expected a value",
		`$count > 1 and`:                         "expected a value",
		`$count > 1 $count`:                      "unexpected",
		`($count > 1`:                            `expected ")"`,
		`$count > 1)`:                            "unexpected",
		`$count < 1 < 2`:                         "unexpected",
		`$count > "a"`:                           "compares numbers",
		`$email < "b"`:                           "compares numbers",
		`$email == 1`:                            "cannot compare",
		`$vip == 1`:                              "cannot compare",
		`$vip == "true"`:                         `"True" or "False"`,
		`$seen == "yesterday"`:                   "ISO 8601",
		`$seen == "2026-11-06T12:00:00+09:00"`:   "ISO 8601",
		`$seen == $email`:                        "cannot compare",
		`$seen > $seen`:                          "compares numbers",
		`$email + "x" == "x"`:                    "needs numbers",
		`-$email == "x"`:                         "needs a number",
		`!$count`:                                "needs a Boolean",
		`$count and $vip`:                        "must be Boolean",
		`$vip or 1`:                              "must be Boolean",
		`$count in @blocked`:                     "stores list metadata without entries",
		`@blocked == 1`:                          `can only follow "in"`,
		`$count in [1, "a"]`:                     "cannot look for",
		`$email in [1]`:                          "cannot look for",
		`$vip in ["True"]`:                       "cannot look for",
		`$count in [$count]`:                     "holds numbers or strings",
		`$count in [null]`:                       "holds numbers or strings",
		`$count in []`:                           "expected a value",
		`$count in [1`:                           `expected "]"`,
		`$count in 1`:                            `expected "["`,
		`$count not 1`:                           `expected "in"`,
		`null < 1`:                               "compares numbers",
		`regex_match("(", $email)`:               "valid RE2",
		`regex_match($email, $email)`:            "string literal",
		`regex_match("a", $count)`:               "must be String",
		`regex_match("a")`:                       "takes 2 argument(s)",
		`regex_match("a" $email)`:                `expected ","`,
		`lowercase($count) == "x"`:               "must be String",
		`getcurrentdatetime(1) == null`:          "takes 0 argument(s)",
		`isbefore("soon", getcurrentdatetime())`: "ISO 8601",
		`isbefore($email, getcurrentdatetime())`: "must be DateTime",
		`getepochmilliseconds($count) > 1`:       "must be DateTime",
		`contains($email, "x")`:                  "not a function or keyword",
		`true`:                                   "not a function or keyword",
		`$count > 1 AND $count < 3`:              "unexpected",
		`lowercase $email == "x"`:                `expected "("`,
		`$email == 'x'`:                          `unexpected "'"`,
		`$count > 1 && $vip`:                     `unexpected "&"`,
		`$count = 1`:                             `unexpected "="`,
		`$email == "x`:                           "is not closed",
		`$count > 1.`:                            "not a whole number or a decimal",
		`$count > 1e3`:                           "not a whole number or a decimal",
		`$count > 1.2.3`:                         "not a whole number or a decimal",
		`$count > 99999999999999999999`:          "does not fit a 64-bit Integer",
		`$amount > ` + strings.Repeat("9", 400) + `.0`: "does not fit a Float",
	}
	for expression, want := range cases {
		_, err := fraudCompile(expression, fraudTestTypes)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want an error containing %q", expression, err, want)
		}
	}
}

func TestFraudExpressionsRefuseResultsTheyCannotRepresent(t *testing.T) {
	smallest := "-9223372036854775808"
	cases := []struct {
		expression string
		values     map[string]string
		want       string
	}{
		{`$count / 0 > 1`, map[string]string{"count": "1"}, "division by zero"},
		{`$count % 0 > 1`, map[string]string{"count": "1"}, "division by zero"},
		{`$amount / 0.0 > 1`, map[string]string{"amount": "1"}, "division by zero"},
		{`$amount % 0 > 1`, map[string]string{"amount": "1"}, "division by zero"},
		{`-$count > 1`, map[string]string{"count": smallest}, "does not fit 64 bits"},
		{`$count - 1 < 1`, map[string]string{"count": smallest}, "does not fit 64 bits"},
		{`$count + 1 > 1`, map[string]string{"count": "9223372036854775807"}, "does not fit 64 bits"},
		{`$count * 2 > 1`, map[string]string{"count": "9223372036854775807"}, "does not fit 64 bits"},
		{`$amount * $amount > 1`, map[string]string{"amount": "1e308"}, "not a finite number"},
		{`isbefore($seen, getcurrentdatetime())`, nil, "$seen has no value"},
		{`getepochmilliseconds($seen) > 1`, nil, "$seen has no value"},
	}
	for _, c := range cases {
		node, err := fraudCompile(c.expression, fraudTestTypes)
		if err != nil {
			t.Fatalf("%s: %v", c.expression, err)
		}
		if _, err := node.eval(fraudTestEnv(t, c.values)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", c.expression, err, c.want)
		}
	}
	// The smallest Integer divides and takes a remainder without overflow.
	for expression, want := range map[string]bool{`$count % -1 == 0`: true, `$count / -1 == 9223372036854775808.0`: true, `$count < -9223372036854775807`: true} {
		node, err := fraudCompile(expression, fraudTestTypes)
		if err != nil {
			t.Fatalf("%s: %v", expression, err)
		}
		if got, err := node.eval(fraudTestEnv(t, map[string]string{"count": smallest})); err != nil || got.b != want {
			t.Errorf("%s = %v, %v", expression, got.b, err)
		}
	}
}

func TestFraudValuesParseOnlyTheirDataType(t *testing.T) {
	accepted := map[string][]string{
		"STRING":   {"", "abc", "1D3B"},
		"INTEGER":  {"0", "-1", "9223372036854775807", "-9223372036854775808"},
		"FLOAT":    {"0.0", "4.01", "-0.10", "7", "1e3"},
		"BOOLEAN":  {"True", "False", "true", "FALSE"},
		"DATETIME": {"2019-11-30T13:01:01Z", "2019-11-30T13:01:01.123456789Z"},
	}
	refused := map[string][]string{
		"INTEGER":  {"", "1.0", "abc", "9223372036854775808", " 1"},
		"FLOAT":    {"", "abc", "NaN", "Inf", "-Inf", "1e999"},
		"BOOLEAN":  {"", "1", "yes", "T"},
		"DATETIME": {"", "2019-11-30", "2019-11-30T13:01:01", "2019-11-30T13:01:01+00:00", "2019-11-30 13:01:01Z", "2019-13-30T13:01:01Z"},
		"UNKNOWN":  {"x"},
	}
	for dataType, values := range accepted {
		for _, text := range values {
			if _, ok := fraudParseValue(dataType, text); !ok {
				t.Errorf("%s refused %q", dataType, text)
			}
		}
	}
	for dataType, values := range refused {
		for _, text := range values {
			if _, ok := fraudParseValue(dataType, text); ok {
				t.Errorf("%s accepted %q", dataType, text)
			}
		}
	}
	if v, _ := fraudParseValue("FLOAT", "1e3"); v.f != 1000 || math.IsNaN(v.f) {
		t.Fatalf("float %v", v)
	}
	if v, _ := fraudParseValue("DATETIME", "2019-11-30T13:01:01Z"); v.t.UnixMilli() != 1575118861000 {
		t.Fatalf("datetime %v", v.t)
	}
}
