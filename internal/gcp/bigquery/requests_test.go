package bigquery

import (
	"strings"
	"testing"
)

// One table with the edge values of every type, asked in GoogleSQL.
func TestQueriesFollowGoogleSQL(t *testing.T) {
	s := start(t)
	s.call("POST", "datasets", `{"datasetReference":{"datasetId":"shop"}}`, 200)
	s.call("POST", "datasets/shop/tables", `{"tableReference":{"tableId":"t"},"schema":{"fields":[{"name":"i","type":"INT64"},{"name":"f","type":"FLOAT64"},
		{"name":"s","type":"STRING"},{"name":"b","type":"BOOL"},{"name":"d","type":"DATE"},{"name":"moment","type":"TIMESTAMP"}]}}`, 200)
	s.call("POST", "datasets/shop/tables/t/insertAll", `{"rows":[{"json":{"i":"9223372036854775807","f":"NaN","s":"a_c%","b":true,"d":"2024-02-29","moment":"2024-01-01 09:00:00+09:00"}},
		{"json":{"i":-3,"f":"-Infinity","s":"b","b":false}},{"json":{"i":2,"f":null,"s":"ab"}},{"json":{"i":7}}]}`, 200)
	greatest := cells("9223372036854775807")
	for sql, want := range map[string]string{
		"SELECT * FROM t WHERE i = 2":                                                         cells("2", "", "ab", "", "", ""),
		"SELECT x.* FROM t AS x WHERE x.i < 0":                                                cells("-3", "-Infinity", "b", "false", "", ""),
		"SELECT a.i, b.i FROM t a JOIN t b ON a.i = b.i WHERE a.f IS NULL":                    cells("2", "2") + "," + cells("7", "7"),
		"SELECT -f, -i FROM t WHERE i = -3":                                                   cells("Infinity", "3"),
		"SELECT i - 1, i * 1, i + 0 FROM t WHERE i > 100":                                     cells("9223372036854775806", "9223372036854775807", "9223372036854775807"),
		"SELECT 3 * -2, 7 - 9, 1.5 + 2, 1.5 - 2, 1.5 * 2, 0x10, .5":                           cells("-6", "-2", "3.5", "-0.5", "3.0", "16", "0.5"),
		`SELECT s FROM t WHERE s LIKE 'a\\_c\\%'`:                                             cells("a_c%"),
		"SELECT s FROM t WHERE s LIKE '_b'":                                                   cells("ab"),
		"SELECT s FROM t WHERE s LIKE '%c%' OR s NOT LIKE '%'":                                cells("a_c%"),
		"SELECT i FROM t WHERE b IS TRUE":                                                     greatest,
		"SELECT i FROM t WHERE b IS FALSE":                                                    cells("-3"),
		"SELECT i FROM t WHERE b IS NOT TRUE ORDER BY i":                                      cells("-3") + "," + cells("2") + "," + cells("7"),
		"SELECT i FROM t WHERE NOT b":                                                         cells("-3"),
		"SELECT i FROM t WHERE i NOT BETWEEN 0 AND 5 ORDER BY i DESC":                         greatest + "," + cells("7") + "," + cells("-3"),
		"SELECT i FROM t WHERE i IN (2, NULL)":                                                cells("2"),
		"SELECT COUNT(*) FROM t WHERE i NOT IN (3, NULL)":                                     cells("0"),
		"SELECT i FROM t WHERE f = f":                                                         cells("-3"),
		"SELECT i FROM t WHERE f != 1":                                                        greatest + "," + cells("-3"),
		"SELECT i FROM t WHERE f < 1":                                                         cells("-3"),
		"SELECT NULL = 1, TRUE, FALSE, NULL":                                                  cells("", "true", "false", ""),
		"SELECT DATE '2024-01-02', TIMESTAMP '2024-01-02 03:04:05.5-03:30'":                   cells("2024-01-02", "1.7041772455E9"),
		"SELECT AVG(i), AVG(f), SUM(f), MIN(f), MAX(f) FROM t":                                cells("2.305843009213694E18", "NaN", "NaN", "NaN", "NaN"),
		"SELECT AVG(f), AVG(i), SUM(i) FROM t WHERE i < 5":                                    cells("-Infinity", "-0.5", "-1"),
		"SELECT f, COUNT(*) FROM t GROUP BY f ORDER BY f NULLS LAST":                          cells("NaN", "1") + "," + cells("-Infinity", "1") + "," + cells("", "2"),
		"SELECT s, COUNT(*) c FROM t GROUP BY 1 ORDER BY s DESC NULLS FIRST LIMIT 2 OFFSET 1": cells("b", "1") + "," + cells("ab", "1"),
		"SELECT 1 AS a, /* two */ 2 AS a # the end":                                           cells("1", "2"),
		`SELECT 'a\n\x41\u00e9\101\'"', "b"`:                                                  cells(`a\nAéA'\"`, "b"),
		"SELECT i <> 2, FROM shop.t WHERE i = 2":                                              cells("false"),
	} {
		s.query(sql, 200, `"rows":[`+want+`]`)
	}
	for sql, refusal := range map[string]string{
		"SELECT y.* FROM t":                       "* must follow a table of the FROM clause at [1:8]",
		"SELECT i FROM t a JOIN t b ON TRUE":      "Column name i is ambiguous at [1:8]",
		"SELECT 1 FROM t a JOIN t a ON TRUE":      "Duplicate table alias a in the same FROM clause",
		"SELECT a.zz FROM t a":                    "Name zz not found inside a at [1:8]",
		"SELECT zz.a FROM t":                      "Unrecognized name: zz at [1:8]",
		"SELECT i FROM t WHERE i":                 "WHERE clause should return type BOOL, but returns type INT64 at [1:23]",
		"SELECT i FROM t WHERE SUM(i) > 1":        "Aggregate function SUM not allowed in WHERE clause at [1:23]",
		"SELECT i FROM t WHERE s = 1":             "for argument types: STRING, INT64 at [1:25]",
		"SELECT i + s FROM t":                     "for argument types: INT64, STRING at [1:10]",
		"SELECT -s FROM t":                        "for argument types: STRING at [1:8]",
		"SELECT i + 1 FROM t WHERE i > 100":       "int64 overflow: 9223372036854775807 + 1",
		"SELECT i * 2 FROM t WHERE i > 100":       "int64 overflow: 9223372036854775807 * 2",
		"SELECT SUM(i) FROM t":                    "int64 overflow in aggregate function SUM",
		"SELECT 1e308 * 10":                       "double overflow",
		"SELECT 1e400":                            "Invalid number literal: 1e400 at [1:8]",
		`SELECT s FROM t WHERE s LIKE 'a\\'`:      "LIKE pattern ends with a backslash",
		"SELECT DATE '2024-13-01'":                "Invalid DATE literal at [1:8]",
		"SELECT i FROM t GROUP BY 'x'":            "Cannot GROUP BY literal values at [1:26]",
		"SELECT SUM(i) FROM t GROUP BY 1":         "A GROUP BY item cannot name a literal or an aggregate function at [1:31]",
		"SELECT i FROM t HAVING i > 1":            "The HAVING clause requires GROUP BY or aggregation to be present at [1:26]",
		"SELECT i FROM t ORDER BY SUM(i)":         "The ORDER BY clause only allows aggregation if GROUP BY",
		"SELECT i FROM t ORDER BY 3":              "from 1 to 1 at [1:26]",
		"SELECT 1 /* open":                        "Unclosed comment at [1:10]",
		"SELECT 1a":                               "A number must be separated from the name after it at [1:8]",
		"SELECT ?":                                `Unexpected \"?\"`,
		"SELECT '''x'''":                          "Triple-quoted strings are not supported",
		"SELECT ``":                               "Invalid empty identifier at [1:8]",
		`SELECT '\xZZ'`:                           "Illegal escape sequence at [1:9]",
		"SELECT 'open":                            "Unclosed string or identifier literal at [1:8]",
		"SELECT 1 FROM t AS":                      "Unexpected end of statement",
		"SELECT 1 LIMIT x":                        `Unexpected \"x\"`,
		"SELECT 1 FROM a.b.c.d":                   "A table is named project.dataset.table",
		"SELECT 1 FROM `shop.t*`":                 "wildcard tables are not supported",
		"SELECT i FROM t WHERE i IS 3":            "Unexpected number 3",
		"SELECT i FROM t WHERE i NOT = 3":         `Unexpected \"=\"`,
		"SELECT UPPER('a')":                       "Function not supported by the simulator: UPPER at [1:8]",
		"SELECT 1 FROM t ORDER BY i NULLS":        "Unexpected end of statement",
		"SELECT " + strings.Repeat("(", 40) + "1": "nested at most 32 deep",
		"SELECT '" + strings.Repeat("x", 16<<10):  "The query is longer than 16 KiB",
	} {
		s.query(sql, 400, refusal, `"reason":"invalidQuery"`)
	}
}

// Datasets, tables, rows and jobs refuse what BigQuery refuses, with its reasons.
func TestRequestsAreChecked(t *testing.T) {
	s := start(t)
	table := func(fields string) string {
		return `{"tableReference":{"tableId":"t"},"schema":{"fields":[` + fields + `]}}`
	}
	const others = `,{"name":"d","type":"DATE"},{"name":"b","type":"BOOL"},{"name":"moment","type":"TIMESTAMP"}`
	const query = `"configuration":{"query":{"useLegacySql":false,"query":"SELECT 1 AS n"}}}`
	for _, step := range []struct {
		method, path, body string
		code               int
		part               string
	}{
		{"POST", "datasets", `{"datasetReference":{"datasetId":"shop"},"friendlyName":"Shop","description":"Orders","labels":{"team":"red","old":"x"}}`, 200, `"description":"Orders"`},
		{"POST", "datasets", `{"datasetReference":{"datasetId":"shop"}}`, 409, "Already Exists: Dataset tenkacloud-local:shop"},
		{"POST", "datasets", `{"datasetReference":{"datasetId":"a-b"}}`, 400, "Invalid dataset ID a-b."},
		{"POST", "datasets", `{"datasetReference":{"datasetId":"iowa"},"location":"mars"}`, 400, "Location mars is not simulated."},
		{"POST", "datasets", `{"datasetReference":{"datasetId":"iowa"},"location":"us-central1"}`, 200, `"location":"us-central1"`},
		{"POST", "datasets", `[1]`, 400, "must be one JSON object"},
		{"GET", "datasets/shop", "", 200, `"friendlyName":"Shop"`},
		{"GET", "datasets/shop?fields=id,location", "", 200, `{"id":"tenkacloud-local:shop","location":"US"}`},
		{"GET", "datasets/shop?fields=a(b)", "", 400, "top-level members"},
		{"GET", "datasets/none", "", 404, "Not found: Dataset tenkacloud-local:none"},
		{"GET", "datasets?maxResults=1", "", 200, `"nextPageToken"`},
		{"PATCH", "datasets/shop", `{"friendlyName":null,"labels":{"old":null,"env":"dev"}}`, 200, `"labels":{"env":"dev","team":"red"}`},
		{"PATCH", "datasets/shop", `{"location":"EU"}`, 400, "Cannot change the location of a dataset."},
		{"PATCH", "datasets/shop", `{"labels":{"Bad":"x"}}`, 400, "Invalid label Bad"},
		{"PATCH", "datasets/shop", `{"datasetReference":{"datasetId":"iowa"}}`, 400, "does not match the path"},
		{"PUT", "datasets/shop", `{}`, 501, `"reason":"notImplemented"`},

		{"POST", "datasets/shop/tables", table(`{"name":"a","type":"GEOGRAPHY"}`), 400, "Type GEOGRAPHY of field a is not supported"},
		{"POST", "datasets/shop/tables", table(`{"name":"1a","type":"STRING"}`), 400, "Invalid field name 1a"},
		{"POST", "datasets/shop/tables", table(`{"name":"a","type":"STRING"},{"name":"A","type":"STRING"}`), 400, "Field A already exists in schema"},
		{"POST", "datasets/shop/tables", table(`{"name":"a","type":"STRING","mode":"REPEATED"}`), 400, "Mode REPEATED of field a is not supported"},
		{"POST", "datasets/shop/tables", table(""), 400, "1 to 100 columns"},
		{"POST", "datasets/shop/tables", `{"tableReference":{"tableId":"t"}}`, 400, `"reason":"required"`},
		{"POST", "datasets/shop/tables", table(`{"name":"i","type":"INT64"}` + others), 200, `"numRows":"0"`},
		{"POST", "datasets/shop/tables", table(`{"name":"i","type":"INT64"}`), 409, "Already Exists: Table tenkacloud-local:shop.t"},
		{"PATCH", "datasets/shop/tables/t", table(`{"name":"i","type":"STRING"}` + others), 400, "Field i has changed type from INTEGER to STRING"},
		{"PATCH", "datasets/shop/tables/t", table(`{"name":"i","type":"INT64","mode":"REQUIRED"}` + others), 400, "changed mode from NULLABLE to REQUIRED"},
		{"PATCH", "datasets/shop/tables/t", table(`{"name":"i","type":"INT64"}` + others + `,{"name":"n","type":"INT64","mode":"REQUIRED"}`), 400, "Cannot add required fields to an existing schema. (field: n)"},
		{"PATCH", "datasets/shop/tables/t", `{"tableReference":{"tableId":"u"}}`, 400, "does not match the path"},
		{"GET", "datasets/shop/tables", "", 200, `"tableReference":{"datasetId":"shop","projectId":"tenkacloud-local","tableId":"t"}`},
		{"GET", "datasets/shop/tables?maxResults=0", "", 200, `"totalItems":1`},

		{"POST", "datasets/shop/tables/t/insertAll", `{"rows":[{"json":{"i":"x"}},{"json":{"d":"2024-02-30"}},{"json":{"b":3}},{"json":{"moment":"soon"}},{"json":[]}],"skipInvalidRows":true}`, 200, "Cannot convert value to INT64 (bad value)."},
		{"POST", "datasets/shop/tables/t/insertAll", `{"rows":[{"json":{"zz":1}}]}`, 200, `"message":"no such field: zz."`},
		{"POST", "datasets/shop/tables/t/insertAll", `{"rows":[{"json":{"i":7,"zz":1}}],"ignoreUnknownValues":true}`, 200, `{"kind":"bigquery#tableDataInsertAllResponse"}`},
		{"POST", "datasets/shop/tables/t/insertAll", `{"rows":[]}`, 400, "1 to 10,000 rows"},
		{"GET", "datasets/shop/tables/t/data", "", 200, `"rows":[` + cells("7", "", "", "") + `]`},
		{"GET", "datasets/shop/tables/t/data?pageToken=zz", "", 400, "Invalid page token for this list."},
		{"GET", "datasets/shop/tables/t/data?maxResults=-1", "", 400, "Invalid value for maxResults."},
		{"GET", "datasets/shop/tables/t/data?maxResults=1&maxResults=2", "", 400, "must appear once"},
		{"GET", "datasets/shop/tables/t/data?why=1", "", 400, "is not supported by this method"},

		{"POST", "queries", `{"useLegacySql":false,"query":"SELECT i FROM t"}`, 400, "Table t must be qualified with a dataset (e.g. dataset.table) at [1:15]"},
		{"POST", "queries", `{"useLegacySql":false}`, 400, "Required parameter is missing: query"},
		{"POST", "queries", `{"useLegacySql":false,"query":"SELECT 1","maxResults":-1}`, 400, "Invalid value for maxResults."},
		{"POST", "queries", `{"useLegacySql":false,"query":"SELECT 1","jobCreationMode":"MAYBE"}`, 400, "Invalid value for jobCreationMode."},
		{"POST", "queries", `{"useLegacySql":false,"query":"SELECT TIMESTAMP '2024-01-01 00:00:00+00'","formatOptions":{"useInt64Timestamp":true}}`, 200, cells("1704067200000000")},
		{"POST", "queries", `{"useLegacySql":false,"query":"SELECT 1 FROM iowa.x","location":"US"}`, 404, "was not found in location US"},
		{"POST", "jobs", `{}`, 400, "Required parameter is missing: configuration"},
		{"POST", "jobs", `{"configuration":{"query":{"useLegacySql":false,"query":"SELECT 1","priority":"BATCH"}}}`, 400, "INTERACTIVE"},
		{"POST", "jobs", `{"jobReference":{"projectId":"other"},` + query, 400, "does not match the path"},
		{"POST", "jobs", `{"jobReference":{"jobId":"a b"},` + query, 400, "Invalid job ID"},
		{"POST", "jobs", `{"jobReference":{"jobId":"one"},"configuration":{"labels":{"a":"b"},"query":{"useLegacySql":false,"defaultDataset":{"datasetId":"shop","projectId":"tenkacloud-local"},"query":"SELECT i FROM t"}}}`, 200, `"labels":{"a":"b"}`},
		{"POST", "jobs", `{"jobReference":{"jobId":"one"},` + query, 409, "Already Exists: Job tenkacloud-local:US.one"},
		{"POST", "jobs", `{"configuration":{"dryRun":true,"query":{"useLegacySql":false,"query":"SELECT 1 AS n"}}}`, 200, `"schema":{"fields":[{"name":"n","type":"INTEGER","mode":"NULLABLE"}]}`},
		{"GET", "jobs/one?projection=full&location=US", "", 200, `"id":"tenkacloud-local:US.one"`},
		{"GET", "jobs/one?location=mars", "", 400, "Location mars is not simulated."},
		{"GET", "jobs/two", "", 404, "Not found: Job tenkacloud-local:US.two"},
		{"GET", "jobs?stateFilter=running", "", 200, `{"kind":"bigquery#jobList"}`},
		{"GET", "jobs?projection=some", "", 400, "projection must be minimal or full"},

		{"DELETE", "datasets/shop/tables/t", "", 204, ""},
		{"DELETE", "datasets/shop/tables/t", "", 404, "Not found: Table tenkacloud-local:shop.t"},
		{"DELETE", "datasets/iowa", "", 204, ""},
	} {
		s.call(step.method, step.path, step.body, step.code, step.part)
	}
}
