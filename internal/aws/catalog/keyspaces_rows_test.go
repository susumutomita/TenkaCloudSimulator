package catalog

import (
	"bytes"
	"testing"
	"time"
)

// Stored keys compare as bytes, so the bytes of each type have to follow the
// order that Cassandra gives its values.
func TestCQLKeysFollowTheOrderOfTheirValues(t *testing.T) {
	for name, values := range map[string][]string{
		"int":                        {"-2147483648", "-1", "0", "1", "2147483647"},
		"text":                       {"''", "'a'", "'a\x00'", "'a\x00b'", "'aa'", "'b'"},
		"double":                     {"-Infinity", "-1.5", "-0.0", "0.0", "1e-300", "2", "Infinity", "NaN"},
		"varint":                     {"-100000000000000000000", "-256", "-255", "-1", "0", "1", "255", "256", "100000000000000000000"},
		"decimal":                    {"-1e20", "-12.5", "-12", "-0.001", "0", "0.001", "0.01", "12", "12.5", "1e20"},
		"date":                       {"'1969-12-31'", "'1970-01-01'", "'2026-12-24'"},
		"timestamp":                  {"'1969-12-31'", "0", "'2026-12-24 10:00:00.001+0000'"},
		"timeuuid":                   {"00000000-0001-1000-8000-000000000000", "ffffffff-0001-1000-8000-000000000000", "00000000-0002-1000-8080-000000000000", "00000000-0002-1000-8000-000000000000"},
		"frozen<list<int>>":          {"[]", "[-1]", "[-1, 5]", "[0]"},
		"frozen<set<text>>":          {"{'a'}", "{'b', 'a'}", "{'b'}"},
		"tuple<int, text>":           {"(null, null)", "(null, 'b')", "(1)", "(1, 'a')", "(2, null)"},
		"frozen<map<text, tinyint>>": {"{}", "{'a': -1}", "{'a': 1}", "{'b': -1}"},
	} {
		typ, err := (&cqlTypes{}).parse(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, desc := range []bool{false, true} {
			column, last := &cqlColumn{name: "k", t: typ, desc: desc}, []byte(nil)
			for i, text := range values {
				p := &cqlParser{text: text, terms: cqlMaxTerms, stmt: &cqlStatement{}}
				p.next()
				part, _, err := column.part(p.term(), &cqlEnv{now: time.Unix(0, 0)})
				if err != nil || p.err != nil {
					t.Fatalf("%s %s: %v %v", name, text, err, p.err)
				}
				if order := bytes.Compare(last, part); i > 0 && (order >= 0) != desc || bytes.HasPrefix(part, last) && i > 0 {
					t.Errorf("%s: %s and %s compare as %d, descending %v", name, values[i-1], text, order, desc)
				}
				last = part
			}
		}
	}
}
