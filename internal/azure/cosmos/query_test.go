package cosmos

import (
	"context"
	"database/sql"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/datatest"
)

// evaluate answers a query without a document. limit changes the limits.
func evaluate(query string, limit func(*evaluator)) (string, error) {
	q, err := parse(query)
	if err != nil {
		return "", err
	}
	ev := &evaluator{ctx: context.Background(), deadline: time.Now().Add(time.Minute), now: time.UnixMilli(1_800_000_000_123), work: maxWork, kept: maxKept, made: maxMade,
		main: q, parameters: &object{}, vars: make([]any, q.slots)}
	if limit != nil {
		limit(ev)
	}
	results := []string{}
	ev.run(q, func(v any) bool {
		results = append(results, string(ev.encode(v, false)))
		return ev.err == nil
	})
	return strings.Join(results, " "), ev.err
}

// The examples of the documentation are among these. An empty result is one
// that is undefined.
var expressions = []struct{ expression, want string }{
	{`1 + 2 * 3`, `7`}, {`(1 + 2) * 3`, `9`}, {`2 - -1`, `3`}, {`-7 % 4`, `-3`}, {`10 / 4`, `2.5`}, {`1 / 0`, ``}, {`"a" + 1`, ``},
	{`0x1F + .5 + 1e3`, `1031.5`}, {`0 * -1`, `0`}, {`1e21`, `1e+21`},
	{`5 & 3`, `1`}, {`5 | 3`, `7`}, {`5 ^ 3`, `6`}, {`1 << 31`, `-2147483648`}, {`-8 >> 1`, `-4`}, {`-1 >>> 0`, `4294967295`}, {`~5`, `-6`},
	{`4294967297 | 0`, `1`}, {`1 << 33`, `2`}, {`"a" | 1`, ``}, {`"a" || "b" || 'c'`, `"abc"`}, {`"a" || 1`, ``},

	{`0 = "true"`, ``}, {`1 = 1.0`, `true`}, {`null = null`, `true`}, {`null < 1`, ``}, {`null <= null`, `true`}, {`undefined = undefined`, ``},
	{`true > false`, `true`}, {`"a" < "b"`, `true`}, {`"a" <> "b"`, `true`}, {`NaN = NaN`, `false`}, {`NaN < 1`, `false`},
	{`[1, {"a": 2}] = [1, {"a": 2}]`, `true`}, {`{"a": 1, "b": 2} = {"b": 2, "a": 1}`, `true`}, {`{"a": 1} = {"b": 1}`, `false`},
	{`[1] != [2]`, ``}, {`[1] < [2]`, ``}, {`[1] = {"a": 1}`, ``},
	{`true AND undefined`, ``}, {`false AND undefined`, `false`}, {`undefined AND false`, `false`}, {`undefined OR true`, `true`}, {`undefined OR false`, ``},
	{`true AND 1`, ``}, {`NOT undefined`, ``}, {`NOT false`, `true`}, {`false AND false OR true`, `true`},
	{`true ? 1 : 2`, `1`}, {`1 ? 1 : 2`, `2`}, {`false ? 1 : true ? 2 : 3`, `2`}, {`undefined ?? 3`, `3`}, {`null ?? 3`, `null`},
	{`2 IN (1, 2)`, `true`}, {`5 in (1, "5")`, `false`}, {`undefined IN (1)`, ``}, {`3 NOT IN (1)`, `true`}, {`5 BETWEEN 1 AND 5`, `true`},
	{`"b" BETWEEN "a" AND "c" AND true`, `true`}, {`5 NOT BETWEEN 1 AND 4`, `true`}, {`5 BETWEEN "a" AND 6`, ``},

	{`"20-30%" LIKE "20-30[%]"`, `true`}, {`"_n" LIKE "[_]n"`, `true`}, {`"[" LIKE "[ [ ]"`, `true`}, {`"]" LIKE "]"`, `true`},
	{`"fruit salad" LIKE "fruit%"`, `true`}, {`"my fruit" LIKE "fruit%"`, `false`}, {`"SOxPS" LIKE "SO[t-z]PS"`, `true`}, {`"SOaPS" LIKE "SO[^abc]PS"`, `false`},
	{`"save 20% now" LIKE "%20^%%" ESCAPE "^"`, `true`}, {`"save 200 now" LIKE "%20^%%" ESCAPE "^"`, `false`}, {`"é" LIKE "_"`, `true`},
	{`"abcabd" LIKE "%abd"`, `true`}, {`"aXbXc" LIKE "a%X_"`, `true`}, {`"a-b" LIKE "a[x-]b"`, `true`}, {`"" LIKE "%"`, `true`}, {`"" LIKE "_"`, `false`},
	{`1 LIKE "1"`, ``}, {`"a" LIKE "[a"`, ``}, {`"x" NOT LIKE "y"`, `true`},

	{`'it\'s \u0041\ud83d\ude00\n'`, `"it's A😀\n"`}, {`{"a": {"b": [1, 2]}}.a.b[1]`, `2`}, {`{"a": 1}["a"]`, `1`}, {`[1][5]`, ``}, {`[1][-1]`, ``},
	{`[1][0.5]`, ``}, {`"abc"[0]`, ``}, {`[1, undefined, NaN, 2]`, `[1,2]`}, {`{a: undefined, order: 2, "x y": 3}`, `{"order":2,"x y":3}`},

	{`IS_DEFINED({}.a)`, `false`}, {`IS_NULL(null)`, `true`}, {`IS_BOOL(1)`, `false`}, {`IS_NUMBER("1")`, `false`}, {`IS_STRING({"name": "Tecozow coat"}.name)`, `true`},
	{`IS_ARRAY([])`, `true`}, {`IS_OBJECT([])`, `false`}, {`IS_PRIMITIVE(undefined)`, `false`}, {`IS_PRIMITIVE(null)`, `true`},
	{`IS_FINITE_NUMBER(8.9 / 0.0)`, `false`}, {`IS_FINITE_NUMBER(1234.567)`, `true`}, {`IS_INTEGER(3454.123)`, `false`},
	{`IS_INTEGER(-9223372036854775808)`, `true`}, {`IS_INTEGER(18446744073709551615)`, `false`},

	{`ABS(-1.5)`, `1.5`}, {`CEILING(-1.5)`, `-1`}, {`FLOOR(-1.5)`, `-2`}, {`SQRT(9)`, `3`}, {`SQUARE(null)`, ``}, {`SIGN(-2)`, `-1`}, {`TRUNC(-2.78)`, `-2`},
	{`TRUNC(PI())`, `3`}, {`POWER(5, 5)`, `3125`}, {`POWER(null, 3)`, ``}, {`ROUND(2.5)`, `3`}, {`ROUND(-0.5)`, `-1`}, {`ROUND(1234567, -2)`, `1234600`},
	{`ROUND(1234.567, -2)`, `1200`}, {`ROUND(1234.567, 2)`, `1234.57`}, {`ROUND(1.5, 400)`, `1.5`},

	{`CONCAT("Ferpal", "Ropes")`, `"FerpalRopes"`}, {`CONCAT("a", 1)`, ``}, {`CONTAINS("AdventureWorks", "adventure")`, `false`},
	{`CONTAINS(CONCAT(REPLICATE("Abc", 100), "d"), CONCAT(REPLICATE("abc", 50), "D"), true)`, `true`}, {`CONTAINS(REPLICATE("abc", 100), CONCAT(REPLICATE("abc", 50), "d"))`, `false`},
	{`INDEX_OF(CONCAT(REPLICATE("éb", 100), "d"), CONCAT(REPLICATE("éb", 50), "d"))`, `100`}, {`REPLACE(CONCAT("-", REPLICATE("ab", 60), "-"), REPLICATE("ab", 20), "xy")`, `"-xyxyxy-"`},
	{`CONTAINS("AdventureWorks", "works", true)`, `true`}, {`CONTAINS("a", "a", 1)`, ``}, {`STARTSWITH("AdventureWorks", "Adventure")`, `true`},
	{`ENDSWITH("AdventureWorks", "works", true)`, `true`}, {`STRINGEQUALS("AdventureWorks", "adventureworks", true)`, `true`},
	{`INDEX_OF("AdventureWorks", "tureW")`, `5`}, {`INDEX_OF("éa", "a")`, `1`}, {`INDEX_OF("AdventureWorks", "Works", 5)`, `9`},
	{`INDEX_OF("AdventureWorks", "Adventure", 5)`, `-1`}, {`LEFT("éab", 2)`, `"éa"`}, {`LEFT("AdventureWorks", 100)`, `"AdventureWorks"`}, {`LEFT("a", -1)`, `""`},
	{`RIGHT("AdventureWorks", 5)`, `"Works"`}, {`RIGHT("a", 0)`, `""`}, {`SUBSTRING("AdventureWorks", 9, 5)`, `"Works"`}, {`SUBSTRING("AdventureWorks", 0, -1)`, `""`},
	{`SUBSTRING("abc", 5, 1)`, `""`}, {`LENGTH("é😀")`, `2`}, {`LOWER("ADVENTURE_WORKS")`, `"adventure_works"`}, {`UPPER("aé")`, `"AÉ"`},
	{`TRIM("  AdventureWorks ")`, `"AdventureWorks"`}, {`TRIM("-- AdventureWorks --", "-")`, `" AdventureWorks "`}, {`TRIM("-_-AdventureWorks-_-", "-_")`, `"AdventureWorks"`},
	{`LTRIM("AdventureWorks", "Works")`, `"AdventureWorks"`}, {`RTRIM("a  ")`, `"a"`}, {`REPLACE("AdventureWorksLT", "LT", "LT2")`, `"AdventureWorksLT2"`}, {`REPLACE("a", "", "b")`, `"a"`},
	{`REPLICATE("Cosmic", 3)`, `"CosmicCosmicCosmic"`}, {`REPLICATE("ab", 5001)`, ``}, {`REPLICATE("a", -1)`, ``}, {`REVERSE("AdventureWorks")`, `"skroWerutnevdA"`},
	{`STRINGTOBOOLEAN(" true ")`, `true`}, {`STRINGTOBOOLEAN("True")`, ``}, {`STRINGTONUMBER("   60   ")`, `60`}, {`STRINGTONUMBER("-1.79769e+308")`, `-1.79769e+308`},
	{`STRINGTONUMBER("Hello")`, ``}, {`STRINGTONUMBER("1 2")`, ``}, {`STRINGTONUMBER("[1]")`, ``}, {`TOSTRING(0.1234)`, `"0.1234"`}, {`TOSTRING([1, 2, 3])`, `"[1,2,3]"`},
	{`TOSTRING({"department": "Bicycles"})`, `"{\"department\":\"Bicycles\"}"`}, {`TOSTRING("Hello World")`, `"Hello World"`}, {`TOSTRING(undefined)`, ``},
	{`TOSTRING(NaN)`, `"NaN"`}, {`TOSTRING(Infinity)`, `"Infinity"`},

	{`ARRAY_CONCAT([1], [2, 3], [])`, `[1,2,3]`}, {`ARRAY_LENGTH([1, 2])`, `2`}, {`ARRAY_CONTAINS(["coats", "jackets"], "coats")`, `true`},
	{`ARRAY_CONTAINS([{category: "shirts", color: "blue"}], {category: "shirts"})`, `false`}, {`ARRAY_CONTAINS([{category: "shirts", color: "blue"}], {category: "shirts"}, true)`, `true`},
	{`ARRAY_CONTAINS([{category: "shirts"}], {category: "shorts"}, true)`, `false`}, {`ARRAY_SLICE([1, 2, 3, 4], 1)`, `[2,3,4]`}, {`ARRAY_SLICE([1, 2, 3, 4], -2, 1)`, `[3]`},
	{`ARRAY_SLICE([1, 2, 3, 4], 0, 12)`, `[1,2,3,4]`}, {`ARRAY_SLICE([1], 5, -1)`, `[]`}, {`ARRAY_SLICE([1, 2], -5)`, `[1,2]`},
	{`IIF("ABC", 123, 456)`, `456`}, {`IIF(true, 1, undefined)`, `1`}, {`GETCURRENTDATETIME()`, `"2027-01-15T08:00:00.1230000Z"`}, {`GETCURRENTTIMESTAMP()`, `1800000000123`},

	{`EXISTS (SELECT VALUE undefined)`, `false`}, {`EXISTS (SELECT undefined)`, `true`}, {`(SELECT VALUE 1)`, `1`}, {`(SELECT VALUE 1 WHERE false)`, ``},
	{`ARRAY(SELECT VALUE n * 2 FROM n IN (SELECT VALUE [1, 2, 3]) WHERE n > 1)`, `[4,6]`}, {`ARRAY(SELECT VALUE n.k FROM n IN (SELECT VALUE [{k: 1}, {k: 3}, {k: 2}]) ORDER BY n.k DESC)`, `[3,2,1]`},
	{`{countScalar: COUNT(1), countExpression: COUNT(2 + 3)}`, `{"countScalar":1,"countExpression":1}`}, {`(SELECT VALUE SUM(n) FROM n IN (SELECT VALUE [1, 2, undefined, 4]))`, `7`},
}

func TestExpressions(t *testing.T) {
	for _, c := range expressions {
		if got, err := evaluate("SELECT VALUE "+c.expression, nil); err != nil || got != c.want {
			t.Errorf("%s: %s %v, want %s", c.expression, got, err, c.want)
		}
	}
}

func shop(t *testing.T) host {
	t.Helper()
	h := newHost(t)
	h.add(`{"id":"1","city":"Oslo","price":50,"tags":["a","b"],"sizes":[{"key":"s","n":1},{"key":"m","n":2}]}`, `{"id":"2","city":"Rome","price":25,"tags":["b"]}`,
		`{"id":"3","city":"Oslo","price":"x"}`, `{"id":"4","city":"Rome","price":null,"tags":[]}`, `{"id":"5","city":"Bern"}`)
	return h
}

func TestQueries(t *testing.T) {
	h := shop(t)
	for _, c := range []struct{ query, want string }{
		{`SELECT VALUE c.id FROM c WHERE c.price >= 25`, `["1","2"]`},
		{`SELECT c.id, c.city AS town, c.price * 2 FROM c WHERE c["city"] = 'Oslo'`, `[{"id":"1","town":"Oslo","$1":100},{"id":"3","town":"Oslo"}]`},
		{`SELECT VALUE food.id FROM food WHERE food.id = "1"`, `["1"]`},
		{`SELECT 1 AS a, 2 AS b`, `[{"a":1,"b":2}]`},
		{`SELECT VALUE c.nothing FROM c`, `[]`},
		{`SELECT VALUE IS_STRING(c._etag) AND c._ts = 1800000000 FROM c WHERE c.id = "5"`, `[true]`},
		{`SELECT VALUE t FROM t IN c.tags`, `["a","b","b"]`},
		{`SELECT c.id, t FROM c JOIN t IN c.tags`, `[{"id":"1","t":"a"},{"id":"1","t":"b"},{"id":"2","t":"b"}]`},
		{`SELECT VALUE s FROM c.sizes[1] s`, `[{"key":"m","n":2}]`},
		{`SELECT VALUE sizes[0].key FROM c.sizes`, `["s"]`},
		{`SELECT VALUE [t, s.key] FROM c JOIN t IN c.tags JOIN s IN c.sizes WHERE s.n = 2`, `[["a","m"],["b","m"]]`},

		{`SELECT VALUE c.id FROM c ORDER BY c.price`, `["5","4","2","1","3"]`},
		{`SELECT VALUE c.id FROM c ORDER BY c.price DESC`, `["3","1","2","4","5"]`},
		{`SELECT VALUE c.id FROM c ORDER BY c.city ASC, c.id DESC`, `["5","3","1","4","2"]`},
		{`SELECT VALUE c.id FROM c ORDER BY c.id DESC OFFSET 1 LIMIT 2`, `["4","3"]`},
		{`SELECT VALUE c.id FROM c OFFSET 1 LIMIT 2`, `["2","3"]`},
		{`SELECT TOP 2 VALUE c.id FROM c`, `["1","2"]`},
		{`SELECT TOP 0 VALUE c.id FROM c`, `[]`},
		{`SELECT DISTINCT VALUE c.city FROM c`, `["Oslo","Rome","Bern"]`},
		{`SELECT DISTINCT c.tags FROM c`, `[{"tags":["a","b"]},{"tags":["b"]},{},{"tags":[]}]`},

		{`SELECT VALUE COUNT(1) FROM c`, `[5]`},
		{`SELECT VALUE COUNT(c.price) FROM c`, `[4]`},
		{`SELECT SUM(c.price) AS s, AVG(c.price) AS a, MIN(c.id) AS lo, MAX(c.id) AS hi FROM c`, `[{"lo":"1","hi":"5"}]`},
		{`SELECT SUM(c.price) AS s, AVG(c.price) AS a, MAX(c.price) - MIN(c.price) AS d FROM c WHERE IS_NUMBER(c.price)`, `[{"s":75,"a":37.5,"d":25}]`},
		{`SELECT MIN(c.price) AS lo, MAX(c.price) AS hi, MAX(c.tags) AS none FROM c`, `[{"lo":null,"hi":"x"}]`},
		{`SELECT COUNT(1) AS n, SUM(1) AS s, AVG(1) AS a, MAX(1) AS m FROM c WHERE false`, `[{"n":0,"s":0}]`},
		{`SELECT c.city, COUNT(1) AS n FROM c GROUP BY c.city`, `[{"city":"Oslo","n":2},{"city":"Rome","n":2},{"city":"Bern","n":1}]`},
		{`SELECT c.nothing, COUNT(1) AS n FROM c GROUP BY c.nothing`, `[{"n":5}]`},
		{`SELECT UPPER(c.city) AS u, SUM(c.price) * 2 AS d FROM c WHERE IS_NUMBER(c.price) GROUP BY UPPER(c.city)`, `[{"u":"OSLO","d":100},{"u":"ROME","d":50}]`},
		{`SELECT VALUE {k: [c.city, c.tags], n: COUNT(1)} FROM c WHERE c.city = "Rome" GROUP BY c.city, c.tags`, `[{"k":["Rome",["b"]],"n":1},{"k":["Rome",[]],"n":1}]`},
		{`SELECT COUNT(1) AS n FROM c WHERE false GROUP BY c.city`, `[]`},

		{`SELECT c.id, ARRAY(SELECT VALUE s.n FROM s IN c.sizes WHERE s.n > 1) AS big FROM c WHERE EXISTS(SELECT VALUE t FROM t IN c.tags WHERE t = "b")`, `[{"id":"1","big":[2]},{"id":"2","big":[]}]`},
		{`SELECT VALUE (SELECT VALUE COUNT(1) FROM t IN c.tags) FROM c`, `[2,1,0,0,0]`},
		{`SELECT VALUE n FROM c JOIN (SELECT VALUE COUNT(1) FROM t IN c.tags) n WHERE n > 0`, `[2,1]`},
		{`SELECT s.n, m.v FROM c JOIN s IN c.sizes JOIN m IN (SELECT VALUE [{k: "s", v: "small"}, {k: "x", v: "large"}]) WHERE s.key = m.k`, `[{"n":1,"v":"small"}]`},
		{`SELECT (SELECT c.city WHERE c.id = "1").city FROM c WHERE c.id < "3"`, `[{"city":"Oslo"},{}]`},
		{`SELECT a.city, a.n, b FROM c JOIN (SELECT c.city, COUNT(1) AS n FROM t IN c.tags GROUP BY c.city) a JOIN (SELECT VALUE MAX(t) FROM t IN c.tags) b`,
			`[{"city":"Oslo","n":2,"b":"b"},{"city":"Rome","n":1,"b":"b"}]`},
	} {
		if got, next := h.results(h.query(queryBody(c.query))); got != c.want || next != "" {
			t.Errorf("%s: %s, want %s", c.query, got, c.want)
		}
	}
	datatest.Check(t, "SELECT *", h.query(queryBody("SELECT * FROM c WHERE c.id = '5'")), 200,
		`{"_rid":"`, `"Documents":[{"id":"5","city":"Bern","_rid":"`, `"_ts":1800000000}],"_count":1}`)
	parameters := queryBody("SELECT TOP @n VALUE c.id FROM c WHERE c.city = @city AND NOT IS_DEFINED(@none)", "@n", 1, "@city", "Oslo")
	if got, _ := h.results(h.query(parameters)); got != `["1"]` {
		t.Fatal(got)
	}
	body := queryBody("SELECT VALUE COUNT(1) FROM c")
	one := h.Call("POST "+orders+"/docs/", body, "Content-Type: application/query+json", "x-ms-documentdb-isquery: true", in(`"Rome"`))
	if got, _ := h.results(one); got != "[2]" {
		t.Fatal(got)
	}
	datatest.Check(t, "no partition", h.query(body, "x-ms-documentdb-query-enablecrosspartition: False"), 400, "enablecrosspartition")
	datatest.Check(t, "media type", h.query(body, "Content-Type: application/json"), 400, "application/query+json")
}

// An error names the place, and never holds a text of the query.
func TestRefusedQueries(t *testing.T) {
	for query, want := range map[string]string{
		`SELECT`: "the end of the query", `SELECT * FROM c WHERE`: "the end of the query", `SELECT "private" "private"`: "a text is not expected here", `SELECT 1 2`: "a number", `UPDATE c`: "'UPDATE'",
		`SELECT VALUE c.order FROM c`: "brackets", `SELECT VALUE x.id FROM c`: "'x'", `SELECT c.id FROM c x`: "'c'", `SELECT *`: "SELECT *", `SELECT * FROM c JOIN t IN c.tags`: "SELECT *",
		`SELECT 1 AS a, 2 AS a`: "'a'", `SELECT VALUE FOO(1)`: "no function 'FOO'", `SELECT VALUE udf.f(1) FROM c`: "'('", `SELECT VALUE ABS(1, 2)`: "ABS",
		`SELECT VALUE 1 FROM c JOIN c IN c.tags`: "two times", `SELECT VALUE 1 FROM c JOIN t IN d.tags`: "'d'", `SELECT VALUE 1 FROM c[c.id]`: "constant",
		`SELECT VALUE 1 FROM c WHERE COUNT(1) > 1`: "COUNT", `SELECT VALUE COUNT(SUM(1))`: "SUM", `SELECT c.id, COUNT(1) FROM c`: "'c'", `SELECT c.id FROM c GROUP BY c.city`: "'c'",
		`SELECT VALUE MAX((SELECT VALUE 1)) + (SELECT VALUE 1)`: "subquery", `SELECT * FROM c ORDER BY c.a + 1`: "ORDER BY", `SELECT * FROM c ORDER BY c`: "ORDER BY",
		`SELECT c.a FROM c GROUP BY c.a ORDER BY c.a`: "ORDER BY", `SELECT c.a FROM c JOIN t IN c.b ORDER BY c.a`: "ORDER BY", `SELECT TOP 1 * FROM c OFFSET 0 LIMIT 1`: "TOP",
		`SELECT TOP -1 * FROM c`: "'-'", `SELECT TOP 1.5 1`: "whole number", `SELECT VALUE 1 = 1 = 1`: "parentheses", `SELECT VALUE 1 & 2 | 3`: "parentheses",
		`SELECT VALUE NOT 1 = 2`: "parentheses", `SELECT VALUE 1 IN (1) IN (1)`: "parentheses", `SELECT VALUE "private`: "no end", `SELECT VALUE "\x"`: "escape", `SELECT VALUE #`: "character",
		`SELECT VALUE 1a`: "number", `SELECT VALUE 0x`: "number", `SELECT VALUE {"a": 1, "a": 2}`: "a text", `SELECT VALUE [1,]`: "']'", `SELECT VALUE "a" LIKE "a" ESCAPE "ab"`: "one character",
		`SELECT VALUE (SELECT VALUE n FROM n IN (SELECT VALUE [1, 2]))`:             "more than one result",
		`SELECT VALUE ` + strings.Repeat("(", 100) + "1" + strings.Repeat(")", 100): "64 levels", `SELECT VALUE ` + strings.Repeat("-", 100) + "1": "64 levels",
		`SELECT VALUE 1` + strings.Repeat("+1", maxTerms): "20,000 terms", `SELECT VALUE 1 FROM c` + strings.Repeat(" JOIN t IN c.t", 11): "10 JOINs",
		`SELECT VALUE 1 FROM c GROUP BY 1` + strings.Repeat(",1", maxKeys): "at most 10", strings.Repeat(" ", maxQuery+1): "512 KiB",
	} {
		_, err := evaluate(query, nil)
		if err == nil || !strings.HasPrefix(err.Error(), "BadRequest") || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "private") {
			t.Errorf("%.80s: %v, want %q", query, err, want)
		}
	}
	h := newHost(t)
	for body, want := range map[string]string{`[]`: "object", `{}`: "query", `{"query":"SELECT 1","x":1}`: "only query", `{"query":"SELECT 1","parameters":{}}`: "array",
		`{"query":"SELECT 1","parameters":[1]}`: "parameter", `{"query":"SELECT 1","parameters":[{"name":"a","value":1}]}`: "@", `{"query":"SELECT 1","parameters":[{"name":"@a"}]}`: "value",
		`{"query":"SELECT 1","parameters":[{"name":"@a","value":1},{"name":"@a","value":1}]}`: "own name"} {
		datatest.Check(t, body, h.query(body), 400, want)
	}
}

func list1000() string {
	return `(SELECT VALUE [` + strings.TrimSuffix(strings.Repeat("1,", 1000), ",") + `])`
}

// ten makes a value that has ten times itself in each step, so its size is far
// above the memory that it takes.
func ten(steps int) string {
	query := ` FROM (SELECT VALUE 1) x0`
	for i := range steps {
		x := "x" + string(rune('0'+i))
		query += ` JOIN (SELECT VALUE [` + strings.TrimSuffix(strings.Repeat(x+",", 10), ",") + `]) x` + string(rune('1'+i))
	}
	return query
}

// Work, time, memory and cancellation end a query, also inside of one value.
func TestQueryLimits(t *testing.T) {
	numbers := list1000()
	million := `SELECT VALUE COUNT(1) FROM a IN ` + numbers + ` JOIN b IN ` + numbers
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, c := range []struct {
		query string
		limit func(*evaluator)
		want  string
	}{
		{million, func(ev *evaluator) { ev.work = 1_000_000 }, "200 million steps"},
		{million, func(ev *evaluator) { ev.deadline = time.Now() }, "5 seconds"},
		{million, func(ev *evaluator) { ev.ctx = cancelled }, "context canceled"},
		{`SELECT VALUE x9 = x9` + ten(9), func(ev *evaluator) { ev.work = 1_000_000 }, "200 million steps"},
		{`SELECT VALUE x9` + ten(9), nil, "larger than 4 MiB"},
		{`SELECT VALUE LENGTH(TOSTRING(x9))` + ten(9), nil, "larger than 4 MiB"},
		{`SELECT DISTINCT VALUE x9` + ten(9), nil, "larger than 4 MiB"},
		{`SELECT VALUE LENGTH(REPLACE(REPLICATE("a", 10000), "a", REPLICATE("b", 10000)))`, nil, "64 MiB from one document"},
		{`SELECT VALUE LENGTH(CONCAT(` + strings.TrimSuffix(strings.Repeat(`REPLICATE("a", 10000),`, 1000), ",") + `))`, func(ev *evaluator) { ev.made = 15_000_000 }, "64 MiB from one document"},
		{`SELECT VALUE ARRAY_LENGTH(ARRAY(SELECT VALUE {} FROM a IN ` + numbers + ` JOIN b IN ` + numbers + `))`, nil, "64 MiB from one document"},
		{`SELECT VALUE COUNT(1) FROM (SELECT VALUE REPLICATE("a", 10000)) s JOIN a IN ` + numbers + ` WHERE CONTAINS(s, "b")`, func(ev *evaluator) { ev.work = 5_000_000 }, "200 million steps"},
		{`SELECT VALUE REPLICATE("a", 10000) LIKE "%a%a%a%b"`, func(ev *evaluator) { ev.work = 35_000 }, "200 million steps"},
		{`SELECT VALUE a FROM a IN ` + numbers + ` ORDER BY a.b`, func(ev *evaluator) { ev.kept = 100_000 }, "keeps more than 64 MiB"},
		{`SELECT DISTINCT VALUE [a, b] FROM a IN ` + numbers + ` JOIN b IN (SELECT VALUE [1, 2])`, func(ev *evaluator) { ev.kept = 100 }, "keeps more than 64 MiB"},
		{`SELECT COUNT(1) FROM a IN ` + numbers + ` GROUP BY a`, func(ev *evaluator) { ev.kept = 300 }, "keeps more than 64 MiB"},
		// What an inner query gives back is not what the outer one keeps.
		{`SELECT DISTINCT VALUE [a, b] FROM a IN (SELECT VALUE [1, 2, 3]) JOIN (SELECT DISTINCT VALUE n FROM n IN (SELECT VALUE [1, 2, 3])) b`,
			func(ev *evaluator) { ev.kept = 1200 }, "keeps more than 64 MiB"},
	} {
		if got, err := evaluate(c.query, c.limit); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%.80s: %.80s %v, want %q", c.query, got, err, c.want)
		}
	}
	// The memory of an inner query is free again after each run of it.
	inner := `SELECT VALUE COUNT(1) FROM a IN ` + numbers + ` WHERE EXISTS(SELECT DISTINCT VALUE b FROM b IN (SELECT VALUE [1, 2]) ORDER BY b.x)`
	if got, err := evaluate(inner, func(ev *evaluator) { ev.kept = 2000 }); got != "1000" || err != nil {
		t.Fatal(got, err)
	}
	// A group takes its memory once, not for each of its rows.
	if got, err := evaluate(`SELECT VALUE COUNT(1) FROM a IN `+numbers+` GROUP BY a, [a, a]`, func(ev *evaluator) { ev.kept = 2000 }); got != "1000" || err != nil {
		t.Fatal(got, err)
	}
}

// A control character takes six bytes in JSON. A text above the limit is not
// written at all.
func TestEncoderKeepsToItsLimit(t *testing.T) {
	for _, v := range []any{strings.Repeat("\x01", 1<<20), []any{"a", strings.Repeat("\x01", 1<<20)}, &object{names: []string{strings.Repeat("\x01", 1<<20)}, values: []any{1.0}}} {
		e := encoder{limit: 1 << 16}
		if e.value(v); !e.over() || cap(e.data) > 8*e.limit {
			t.Errorf("%T: over %t with %d bytes", v, e.over(), cap(e.data))
		}
	}
	e := encoder{limit: 5}
	if e.value("abc"); e.over() || string(e.data) != `"abc"` {
		t.Error(string(e.data))
	}
}

// Each of these makes strings.Index compare the whole part at one byte in
// sixteen, which takes the product of the two lengths.
func TestSearchTakesSteps(t *testing.T) {
	word := "ab" + strings.Repeat("c", 14)
	text, part := strings.Repeat(word, 1<<16), strings.Repeat(word, 1<<15)+"z"
	for _, c := range []struct {
		name string
		args []any
		work int
	}{
		{"CONTAINS", []any{text, part}, 2 * len(part)},
		{"CONTAINS", []any{text, part, true}, 5 * len(part)}, // 3 of them for the lower case
		{"INDEX_OF", []any{text, part}, 2 * len(part)},
		{"REPLACE", []any{text, part, "x"}, 2 * len(part)},
	} {
		ev := &evaluator{ctx: context.Background(), deadline: time.Now().Add(time.Minute), work: c.work, made: maxMade}
		if functions[c.name].eval(ev, c.args); ev.err == nil || !ev.exhausted {
			t.Error(c.name, len(c.args), "did not take its steps:", ev.err)
		}
		ev = &evaluator{ctx: context.Background(), deadline: time.Now().Add(time.Minute), work: 10 * c.work, made: maxMade}
		if functions[c.name].eval(ev, c.args); ev.err != nil {
			t.Error(c.name, len(c.args), ev.err)
		}
	}
}

// pages reads all pages of a query.
func (h host) pages(body string, headers ...string) string {
	h.t.Helper()
	pages, next := []string{}, ""
	for range 20 {
		data, token := h.results(h.query(body, append(headers, "x-ms-continuation: "+next)...))
		pages = append(pages, data)
		if next = token; next == "" {
			return strings.Join(pages, " ")
		}
	}
	h.t.Fatal("the pages have no end")
	return ""
}

func TestPages(t *testing.T) {
	h := shop(t)
	for _, c := range []struct{ query, size, want string }{
		{`SELECT VALUE c.id FROM c`, "2", `["1","2"] ["3","4"] ["5"]`},
		{`SELECT VALUE c.id FROM c`, "5", `["1","2","3","4","5"]`},
		{`SELECT VALUE [c.id, t] FROM c JOIN t IN c.tags`, "1", `[["1","a"]] [["1","b"]] [["2","b"]]`}, // begins inside of a document
		{`SELECT VALUE c.id FROM c ORDER BY c.id DESC`, "2", `["5","4"] ["3","2"] ["1"]`},
		{`SELECT TOP 3 VALUE c.id FROM c`, "2", `["1","2"] ["3"]`},
		{`SELECT c.city FROM c GROUP BY c.city`, "2", `[{"city":"Oslo"},{"city":"Rome"}] [{"city":"Bern"}]`},
		{`SELECT VALUE COUNT(1) FROM c`, "1", `[5]`},
		{`SELECT VALUE n FROM n IN (SELECT VALUE [1, 2, 3])`, "2", `[1,2] [3]`},
	} {
		if got := h.pages(queryBody(c.query), "x-ms-max-item-count: "+c.size); got != c.want {
			t.Errorf("%s: %s, want %s", c.query, got, c.want)
		}
	}
	body := queryBody("SELECT VALUE c.id FROM c")
	_, next := h.results(h.query(body, "x-ms-max-item-count: 1"))
	token := "x-ms-continuation: " + next
	datatest.Check(t, "other query", h.query(queryBody("SELECT VALUE c.id FROM c ORDER BY c.id"), token), 400, "x-ms-continuation")
	datatest.Check(t, "other partition", h.query(body, token, in(`"Rome"`)), 400, "x-ms-continuation")
	datatest.Check(t, "list", h.Call("GET "+orders+"/docs", "", token), 400, "x-ms-continuation")
	_, next = h.results(h.Call("GET "+orders+"/docs", "", "x-ms-max-item-count: 1"))
	datatest.Check(t, "token of a list", h.query(body, "x-ms-continuation: "+next), 400, "x-ms-continuation")
}

// A query that has no steps left ends its page after the last document that it
// finished, and the next page goes on.
func TestPageOfWork(t *testing.T) {
	var opened *Handler
	h := openHost(t, func(db *sql.DB, cfg Config) (http.Handler, error) {
		handler, err := New(db, cfg)
		opened = handler
		return handler, err
	})
	h.add(`{"id":"1","city":"Oslo"}`, `{"id":"2","city":"Oslo"}`, `{"id":"3","city":"Oslo"}`)
	query := queryBody(`SELECT VALUE c.id FROM c WHERE (SELECT VALUE COUNT(1) FROM a IN ` + list1000() + ` JOIN b IN ` + list1000() + `) > 0`)
	opened.work = 50_000_000 // enough for one document and not for two
	pages := h.pages(query)
	if ids := strings.Join(strings.FieldsFunc(pages, func(c rune) bool { return strings.ContainsRune(`[]", `, c) }), ""); ids != "123" || !strings.Contains(pages, "] [") {
		t.Fatal(pages)
	}
	opened.work = 1_000_000
	datatest.Check(t, "too much for one document", h.query(query), 400, "200 million steps")
}
