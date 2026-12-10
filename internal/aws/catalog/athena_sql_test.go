package catalog

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

const athenaSales = "SimulatorLocal.demo.sales"

func TestAthenaSupportedStatementsAreEvaluatedOverTheBundledRows(t *testing.T) {
	h := newAthenaLab(t)
	h.athenaGroup("us-east-1", "wg")
	all := [][]string{{"order_id", "product", "region", "quantity"},
		{"1", "keyboard", "tokyo", "3"}, {"2", "mouse", "osaka", "10"}, {"3", "monitor", "tokyo", "2"}, {"4", "keyboard", "nagoya", "1"},
		{"5", "laptop", "osaka", "4"}, {"6", "mouse", "tokyo", "7"}, {"7", "monitor", "fukuoka", "5"}, {"8", "laptop", "tokyo", "1"},
		{"9", "keyboard", "osaka", "6"}, {"10", "mouse", "nagoya", "12"}, {"11", "laptop", "fukuoka", "2"}, {"12", "monitor", "osaka", "8"}}
	ids := func(values ...string) [][]string {
		out := [][]string{{"order_id"}}
		for _, v := range values {
			out = append(out, []string{v})
		}
		return out
	}
	qualified := map[string]any{"Catalog": "SimulatorLocal", "Database": "demo"}
	cases := []struct {
		name, statement string
		context         map[string]any
		want            [][]string
	}{
		{"star", "SELECT * FROM " + athenaSales, nil, all},
		{"keywords and names in any case", `select PRODUCT, "Quantity" from "SIMULATORLOCAL"."Demo".SALES where REGION = 'tokyo' and quantity >= 2 order by QUANTITY desc`, nil,
			[][]string{{"product", "quantity"}, {"mouse", "7"}, {"keyboard", "3"}, {"monitor", "2"}}},
		{"AND binds tighter than OR", "SELECT order_id FROM " + athenaSales + " WHERE region = 'nagoya' OR region = 'fukuoka' AND quantity > 2", nil, ids("4", "7", "10")},
		{"OR after AND", "SELECT order_id FROM " + athenaSales + " WHERE region = 'fukuoka' AND quantity > 2 OR region = 'nagoya'", nil, ids("4", "7", "10")},
		{"parentheses", "SELECT order_id FROM " + athenaSales + " WHERE (region = 'nagoya' OR region = 'fukuoka') AND quantity > 2", nil, ids("7", "10")},
		{"nested parentheses", "SELECT order_id FROM " + athenaSales + " WHERE ((quantity = 1) OR (product = 'mouse' AND (region = 'osaka')))", nil, ids("2", "4", "8")},
		{"both inequality spellings", "SELECT order_id FROM " + athenaSales + " WHERE product <> 'mouse' AND product != 'laptop' AND quantity < 3", nil, ids("3", "4")},
		{"less or equal", "SELECT order_id FROM " + athenaSales + " WHERE quantity <= 1", nil, ids("4", "8")},
		{"greater", "SELECT order_id FROM " + athenaSales + " WHERE quantity > 8", nil, ids("2", "10")},
		{"negative literal", "SELECT order_id FROM " + athenaSales + " WHERE quantity > -1 LIMIT 2", nil, ids("1", "2")},
		{"spaced negative literal", "SELECT order_id FROM " + athenaSales + " WHERE quantity >= - 0 LIMIT 1", nil, ids("1")},
		{"smallest integer", "SELECT order_id FROM " + athenaSales + " WHERE order_id = -9223372036854775808", nil, ids()},
		{"largest integer", "SELECT order_id FROM " + athenaSales + " WHERE order_id < 9223372036854775807 LIMIT 9223372036854775807", nil, ids("1", "2", "3", "4", "5", "6", "7", "8", "9", "10", "11", "12")},
		{"integers compare as numbers", "SELECT order_id FROM " + athenaSales + " WHERE order_id > 9 ORDER BY quantity", nil, ids("11", "12", "10")},
		{"several sort keys", "SELECT region, product FROM " + athenaSales + " ORDER BY region ASC, product DESC LIMIT 4", nil,
			[][]string{{"region", "product"}, {"fukuoka", "monitor"}, {"fukuoka", "laptop"}, {"nagoya", "mouse"}, {"nagoya", "keyboard"}}},
		{"sort by a column that is not selected", "SELECT product FROM " + athenaSales + " ORDER BY quantity DESC, order_id LIMIT 2", nil, [][]string{{"product"}, {"mouse"}, {"mouse"}}},
		{"ties keep the table order", "SELECT order_id FROM " + athenaSales + " ORDER BY product LIMIT 3", nil, ids("1", "4", "9")},
		{"limit after sort", "SELECT order_id FROM " + athenaSales + " ORDER BY order_id DESC LIMIT 1", nil, ids("12")},
		{"limit zero", "SELECT order_id FROM " + athenaSales + " LIMIT 0", nil, ids()},
		{"doubled quote in a string", "SELECT order_id FROM " + athenaSales + " WHERE product = 'it''s'", nil, ids()},
		{"strings compare by code point", "SELECT order_id FROM " + athenaSales + " WHERE product < 'l'", nil, ids("1", "4", "9")},
		{"string values keep their case", "SELECT order_id FROM " + athenaSales + " WHERE region = 'Tokyo'", nil, ids()},
		{"non-ASCII string", "SELECT order_id FROM " + athenaSales + " WHERE region > '東京' OR region = 'nagoya'", nil, ids("4", "10")},
		{"repeated column", "SELECT region, region FROM " + athenaSales + " LIMIT 1", nil, [][]string{{"region", "region"}, {"tokyo", "tokyo"}}},
		{"trailing semicolon and line breaks", "SELECT\torder_id\r\nFROM " + athenaSales + "\nWHERE quantity = 12 ;\n", nil, ids("10")},
		{"no spaces around symbols", "SELECT order_id,quantity FROM " + athenaSales + " WHERE(quantity>=10)AND(order_id<>2)", nil, [][]string{{"order_id", "quantity"}, {"10", "12"}}},
		{"table from the context", "SELECT order_id FROM sales LIMIT 1", qualified, ids("1")},
		{"database and table with the catalog from the context", "SELECT order_id FROM demo.sales LIMIT 1", map[string]any{"Catalog": "SIMULATORLOCAL", "Database": "elsewhere"}, ids("1")},
		{"a qualified name ignores the context", "SELECT order_id FROM " + athenaSales + " LIMIT 1", map[string]any{"Catalog": "AwsDataCatalog", "Database": "default"}, ids("1")},
		{"quoted keyword as a name part", `SELECT order_id FROM "simulatorlocal"."demo"."sales" WHERE "quantity" = 12`, nil, ids("10")},
	}
	for _, c := range cases {
		input := map[string]any{"WorkGroup": "wg", "QueryString": c.statement}
		if c.context != nil {
			input["QueryExecutionContext"] = c.context
		}
		started := h.athena("StartQueryExecution", input)
		if started.status != 200 {
			t.Fatalf("%s: %s", c.name, started.raw)
		}
		h.wait(2 * time.Second)
		if got := athenaCells(t, h.athena("GetQueryResults", map[string]any{"QueryExecutionId": started.body["QueryExecutionId"]})); !reflect.DeepEqual(got, c.want) {
			t.Fatalf("%s:\n got %v\nwant %v", c.name, got, c.want)
		}
	}
	// 32 nested parentheses are the deepest the engine takes.
	deep := "SELECT order_id FROM " + athenaSales + " WHERE " + strings.Repeat("(", athenaMaxDepth) + "quantity = 12" + strings.Repeat(")", athenaMaxDepth)
	h.athenaStarted("wg", deep)
}

func TestAthenaStatementsOutsideTheSubsetAreRefusedAtStart(t *testing.T) {
	h := newAthenaLab(t)
	h.athenaGroup("us-east-1", "wg")
	h.athenaStarted("wg", athenaTestSQL)
	before := athenaStored(t, h.db)
	from := " FROM " + athenaSales
	statements := map[string]string{
		"insert": "INSERT INTO " + athenaSales + " VALUES (1)", "ddl": "CREATE TABLE t (a int)", "utility": "SHOW TABLES", "explain": "EXPLAIN SELECT *" + from,
		"no table": "SELECT 1", "no from": "SELECT order_id", "empty from": "SELECT * FROM", "only whitespace": " \n\t",
		"select keyword only": "SELECT", "missing list": "SELECT" + from, "star and column": "SELECT *, product" + from, "column and star": "SELECT product, *" + from,
		"trailing comma": "SELECT product," + from, "alias": "SELECT product AS p" + from, "bare alias": "SELECT product p" + from, "expression": "SELECT quantity + 1" + from,
		"function": "SELECT count(*)" + from, "literal column": "SELECT 'x'" + from, "number column": "SELECT 1" + from, "qualified column": "SELECT sales.product" + from,
		"distinct": "SELECT DISTINCT product" + from, "reserved word as column": "SELECT select" + from, "unknown column": "SELECT price" + from,
		"unknown column in where": "SELECT *" + from + " WHERE price = 1", "unknown column in order": "SELECT *" + from + " ORDER BY price",
		"four name parts": "SELECT * FROM a.simulatorlocal.demo.sales", "table alias": "SELECT *" + from + " s", "two tables": "SELECT *" + from + ", " + athenaSales,
		"join": "SELECT *" + from + " JOIN " + athenaSales + " ON 1 = 1", "empty quoted name": `SELECT * FROM SimulatorLocal.demo.""`, "dangling dot": "SELECT * FROM SimulatorLocal.demo.",
		"backtick name": "SELECT * FROM `simulatorlocal`.demo.sales", "string as table": "SELECT * FROM 'sales'",
		"other catalog": "SELECT * FROM AwsDataCatalog.demo.sales", "other database": "SELECT * FROM SimulatorLocal.other.sales", "default database": "SELECT * FROM SimulatorLocal.default.sales",
		"string for integer": "SELECT *" + from + " WHERE quantity = '3'", "integer for string": "SELECT *" + from + " WHERE product = 3",
		"integer too large": "SELECT *" + from + " WHERE quantity = 9223372036854775808", "integer too small": "SELECT *" + from + " WHERE quantity = -9223372036854775809",
		"decimal literal": "SELECT *" + from + " WHERE quantity = 1.5", "negated string": "SELECT *" + from + " WHERE product = -'x'", "double minus": "SELECT *" + from + " WHERE quantity = --1",
		"column on both sides": "SELECT *" + from + " WHERE quantity = order_id", "literal on the left": "SELECT *" + from + " WHERE 3 = quantity",
		"missing operator": "SELECT *" + from + " WHERE quantity 1", "missing literal": "SELECT *" + from + " WHERE quantity =", "word operator": "SELECT *" + from + " WHERE product LIKE 'm%'",
		"in list": "SELECT *" + from + " WHERE quantity IN (1)", "between": "SELECT *" + from + " WHERE quantity BETWEEN 1 AND 2", "is null": "SELECT *" + from + " WHERE product IS NULL",
		"not": "SELECT *" + from + " WHERE NOT quantity = 1", "boolean literal": "SELECT *" + from + " WHERE quantity = true", "empty where": "SELECT *" + from + " WHERE",
		"dangling and": "SELECT *" + from + " WHERE quantity = 1 AND", "dangling or": "SELECT *" + from + " WHERE quantity = 1 OR", "unclosed parenthesis": "SELECT *" + from + " WHERE (quantity = 1",
		"extra parenthesis": "SELECT *" + from + " WHERE quantity = 1)", "empty parentheses": "SELECT *" + from + " WHERE ()", "bare exclamation": "SELECT *" + from + " WHERE quantity ! 1",
		"too deep":         "SELECT *" + from + " WHERE " + strings.Repeat("(", athenaMaxDepth+1) + "quantity = 1" + strings.Repeat(")", athenaMaxDepth+1),
		"order without by": "SELECT *" + from + " ORDER quantity", "order by position": "SELECT *" + from + " ORDER BY 1", "order by nothing": "SELECT *" + from + " ORDER BY",
		"order trailing comma": "SELECT *" + from + " ORDER BY quantity,", "nulls first": "SELECT *" + from + " ORDER BY quantity NULLS FIRST", "both directions": "SELECT *" + from + " ORDER BY quantity ASC DESC",
		"limit all": "SELECT *" + from + " LIMIT ALL", "negative limit": "SELECT *" + from + " LIMIT -1", "limit too large": "SELECT *" + from + " LIMIT 9223372036854775808", "limit string": "SELECT *" + from + " LIMIT '1'",
		"missing limit": "SELECT *" + from + " LIMIT", "offset": "SELECT *" + from + " LIMIT 1 OFFSET 1", "limit before order": "SELECT *" + from + " LIMIT 1 ORDER BY quantity", "where after order": "SELECT *" + from + " ORDER BY quantity WHERE quantity = 1",
		"group by": "SELECT product" + from + " GROUP BY product", "union": "SELECT *" + from + " UNION SELECT *" + from, "two statements": "SELECT *" + from + "; SELECT *" + from,
		"two semicolons": "SELECT *" + from + ";;", "line comment": "SELECT *" + from + " -- all", "block comment": "SELECT * /* all */" + from, "parameter": "SELECT *" + from + " WHERE quantity = ?",
		"unclosed string": "SELECT *" + from + " WHERE product = 'mouse", "unclosed name": `SELECT * FROM SimulatorLocal.demo."sales`, "non-ASCII outside quotes": "SELECT *" + from + " WHERE product = \u3000'x'",
		"control character": "SELECT *" + from + "\x00",
	}
	for name, statement := range statements {
		r := h.athena("StartQueryExecution", map[string]any{"WorkGroup": "wg", "QueryString": statement})
		if r.status != 400 || r.code() != "InvalidRequestException" {
			t.Fatalf("%s: %q was not refused: %d %s", name, statement, r.status, r.raw)
		}
	}
	// A statement about a missing table is refused for the same syntax errors.
	for _, statement := range []string{"SELECT a, FROM SimulatorLocal.demo.missing", "SELECT a FROM SimulatorLocal.demo.missing WHERE b", "SELECT a FROM SimulatorLocal.demo.missing ORDER BY", "SELECT a FROM SimulatorLocal.demo.missing LIMIT x"} {
		expect(t, h.athena("StartQueryExecution", map[string]any{"WorkGroup": "wg", "QueryString": statement}), 400, "InvalidRequestException")
	}
	if after := athenaStored(t, h.db); after != before {
		t.Fatalf("refused statements changed the store\n%s\n%s", before, after)
	}
}

func TestAthenaParserLocatesWhatItRefuses(t *testing.T) {
	for statement, position := range map[string]string{
		"SELECT *\n FROM SimulatorLocal.demo.sales\n WHERE quantity # 1":   "line 3:17",
		"SELECT * FROM SimulatorLocal.demo.sales WHERE '東京' = 1":           "line 1:47",
		"SELECT * FROM SimulatorLocal.demo.sales WHERE product = '東' x":    "line 1:61",
		"SELECT * FROM SimulatorLocal.demo.sales WHERE product = 'a\nb' x": "line 2:4",
		"SELECT price FROM SimulatorLocal.demo.sales":                      "line 1:8",
	} {
		_, err := athenaParse(statement, athenaDefaultCatalog, athenaDefaultDatabase)
		if err == nil || !strings.Contains(err.Error(), position) {
			t.Fatalf("%q: want %s in %v", statement, position, err)
		}
	}
}

func TestAthenaEngineReadsOnlyItsOwnRows(t *testing.T) {
	h := newAthenaLab(t)
	plan, err := athenaParse("SELECT * FROM SimulatorLocal.demo.sales", athenaDefaultCatalog, athenaDefaultDatabase)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := h.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	rows, err := athenaRun(context.Background(), tx, plan)
	if err != nil || len(rows) != len(athenaSalesRows) {
		t.Fatalf("%d rows, %v", len(rows), err)
	}
	for i, row := range rows {
		for j, cell := range row {
			if want := fmt.Sprint(athenaSalesRows[i][j]); cell != want {
				t.Fatalf("row %d column %d: %q, want %q", i, j, cell, want)
			}
		}
	}
	var stored int
	if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_resources").Scan(&stored); err != nil || stored != 0 {
		t.Fatalf("the bundled table was stored: %d %v", stored, err)
	}
}
