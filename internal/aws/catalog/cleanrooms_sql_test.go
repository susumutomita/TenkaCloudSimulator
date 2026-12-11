package catalog

import (
	"strings"
	"testing"
)

func crTestRule(constraint string, minimum int, functions ...string) crRule {
	var aggregates []any
	for _, f := range functions {
		name, column, _ := strings.Cut(f, ":")
		aggregates = append(aggregates, map[string]any{"function": name, "columnNames": []any{column}})
	}
	return crRule{Type: "AGGREGATION", Policy: map[string]any{"v1": map[string]any{"aggregation": map[string]any{
		"aggregateColumns": aggregates, "joinColumns": []any{}, "dimensionColumns": []any{"name", "score"}, "scalarFunctions": []any{},
		"outputConstraints": []any{map[string]any{"columnName": constraint, "minimum": int64(minimum), "type": "COUNT_DISTINCT"}}}}}}
}

func crRun(t *testing.T, sql string, rule crRule, src crSource, data string) (string, error) {
	t.Helper()
	query, err := crParse(sql)
	if err != nil {
		return "", err
	}
	if err := crCheckRule(query, rule); err != nil {
		return "", err
	}
	rows, err := crRows(src, [][]byte{[]byte(data)})
	if err != nil {
		return "", err
	}
	out, _, err := crEvaluate(query, rule, src, rows)
	return string(out), err
}

func TestCleanRoomsSQLTypesNullsAndLiterals(t *testing.T) {
	src := crSource{Delimiter: '|', Columns: []crColumn{{"id", "int"}, {"name", "string"}, {"score", "double"}, {"big", "bigint"}}}
	data := "1|it's|1.5|10\n2|it's|2.5|-20\n3|other|\\N|x\n4|\"q\"|-0.5|5\n5|it's|1.5\n"
	rule := crTestRule("id", 2, "SUM:score", "AVG:big", "COUNT_DISTINCT:score", "SUM_DISTINCT:score", "COUNT:big", "AVG:score")
	got, err := crRun(t, `SELECT name, SUM(score), AVG(big), COUNT(DISTINCT score), SUM(DISTINCT score), COUNT(big), AVG(score) AS "Mean" FROM t WHERE name <> 'other' GROUP BY name`, rule, src, data)
	if err != nil || got != "name,sum(score),avg(big),count(DISTINCT score),sum(DISTINCT score),count(big),Mean\nit's,5.5,-5,2,4,2,1.8333333333333333\n" {
		t.Fatalf("got %q %v", got, err)
	}
	got, err = crRun(t, `SELECT name, COUNT(big) FROM t WHERE score = -0.5 GROUP BY name`, crTestRule("id", 2, "COUNT:big"), src, data)
	if err != nil || got != "name,count(big)\n" {
		t.Fatalf("a single-row group was released: %q %v", got, err)
	}
	got, err = crRun(t, `SELECT score, COUNT(big) FROM t WHERE name = 'it''s' GROUP BY score`, crTestRule("id", 2, "COUNT:big"), src, data)
	if err != nil || got != "score,count(big)\n1.5,1\n" {
		t.Fatalf("group by a double: %q %v", got, err)
	}
	if _, err := crRun(t, `SELECT SUM(name) FROM t`, crTestRule("id", 2, "SUM:name"), src, data); err == nil || !strings.Contains(err.Error(), "numeric") {
		t.Fatalf("SUM of a string: %v", err)
	}
	if _, err := crRun(t, `SELECT COUNT(big) FROM t WHERE score = 'x'`, crTestRule("id", 2, "COUNT:big"), src, data); err == nil {
		t.Fatal("a string compared with a double")
	}
	if _, err := crRun(t, `SELECT COUNT(big) FROM t WHERE score = 1.2.3`, crTestRule("id", 2, "COUNT:big"), src, data); err == nil {
		t.Fatal("an invalid number literal")
	}
	if _, err := crRun(t, `SELECT COUNT(missing) FROM t`, crTestRule("id", 2, "COUNT:missing"), src, data); err == nil {
		t.Fatal("a column outside the Glue schema")
	}
	if _, err := crRun(t, `SELECT COUNT(big) FROM t`, crTestRule("missing", 2, "COUNT:big"), src, data); err == nil {
		t.Fatal("a constraint column outside the Glue schema")
	}
	got, err = crRun(t, `SELECT SUM(big) FROM t WHERE name = 'none'`, crTestRule("name", 0, "SUM:big"), src, data)
	if err != nil || got != "sum(big)\n\n" {
		t.Fatalf("SUM over no value is NULL: %q %v", got, err)
	}
	got, err = crRun(t, `SELECT AVG(big), COUNT(big) FROM t WHERE name = 'none'`, crTestRule("name", 0, "AVG:big", "COUNT:big"), src, data)
	if err != nil || got != "avg(big),count(big)\n,0\n" {
		t.Fatalf("AVG over no value is NULL and COUNT is 0: %q %v", got, err)
	}
	if cell := crCell("2147483648", "int"); !cell.Null {
		t.Fatal("an int beyond 32 bits is not NULL")
	}
	if cell := crCell("NaN", "double"); !cell.Null {
		t.Fatal("NaN is not NULL")
	}
}

func TestCleanRoomsSQLTokenizerRefusesWhatItCannotRead(t *testing.T) {
	for sql, fragment := range map[string]string{
		`SELECT SUM(a) FROM t WHERE b = 'open`:   "Unterminated string",
		`SELECT SUM("") FROM t`:                  "quoted identifier",
		`SELECT SUM("a) FROM t`:                  "quoted identifier",
		`SELECT SUM(a) FROM t WHERE b > 1`:       "'>'",
		`SELECT SUM(a) FROM t WHERE b = c`:       "literal",
		`SELECT SUM(a) FROM t WHERE b`:           "Only = and <>",
		`SELECT SUM(a) FROM t GROUP b`:           "Expected BY",
		`SELECT SUM(a) t`:                        "Expected FROM",
		`SELECT SUM(a) FROM t; SELECT`:           "SELECT is not supported here",
		`SELECT SUM(a) FROM t extra`:             "Unexpected",
		`SELECT AVG(DISTINCT a) FROM t`:          "AVG(DISTINCT",
		`SELECT SUM(a) AS FROM t`:                "alias",
		`SELECT SUM(a) FROM`:                     "association name",
		`SELECT SUM(a) FROM t WHERE`:             "column in WHERE",
		`SELECT SUM(a) FROM t GROUP BY`:          "GROUP BY",
		`SELECT FROM t`:                          "Expected a column",
	} {
		if _, err := crParse(sql); err == nil || !strings.Contains(err.Error(), fragment) {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	q, err := crParse(`select "Region", count(distinct customer) as n from Orders where region != 'a''b' and amount = -5 group by "Region";`)
	if err != nil || q.Table != "orders" || q.Items[0].Column != "Region" || q.Where[0].Op != "<>" || q.Where[0].Literal.text != "a'b" || q.Where[1].Literal.text != "-5" || q.Items[1].Alias != "n" {
		t.Fatalf("parsed %+v %v", q, err)
	}
}
