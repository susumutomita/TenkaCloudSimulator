package bigquery

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/test/storagefault"
)

type service struct {
	*Engine
	t       *testing.T
	db      *storagefault.DB
	subject string
	direct  bool // serves requests once, without storage faults
}

// start serves an empty database.
func start(t *testing.T) *service {
	db := storagefault.Open(t)
	s := &service{t: t, db: db, subject: "owner"}
	var err error
	s.Engine, err = New(db.DB, Config{Project: "tenkacloud-local", Owner: "owner", Regions: []string{"us-central1"},
		Subject: func(context.Context) (string, bool) { return s.subject, true }})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// call checks the status and that the reply, as compact JSON with sorted members, holds the parts.
func (s *service) call(method, path, body string, code int, parts ...string) {
	s.t.Helper()
	r := httptest.NewRequest(method, "/bigquery/v2/projects/tenkacloud-local/"+path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	if s.direct {
		s.ServeHTTP(w, r)
	} else {
		s.db.Serve(s, w, r)
	}
	if w.Code != code {
		s.t.Fatalf("%s %s %s: %d %s", method, path, body, w.Code, w.Body)
	}
	for _, part := range parts {
		if !strings.Contains(w.Body.String(), part) {
			s.t.Fatalf("%s %s %s: no %s in %s", method, path, body, part, w.Body)
		}
	}
}

func (s *service) query(sql string, code int, parts ...string) {
	s.t.Helper()
	text, _ := json.Marshal(sql)
	s.call("POST", "queries", `{"useLegacySql":false,"defaultDataset":{"datasetId":"shop"},"query":`+string(text)+`}`, code, parts...)
}

func cells(values ...string) string { // one row; "" is NULL
	for i, v := range values {
		if values[i] = `{"v":"` + v + `"}`; v == "" {
			values[i] = `{"v":null}`
		}
	}
	return `{"f":[` + strings.Join(values, ",") + `]}`
}

func TestQueriesReadStoredTables(t *testing.T) {
	s := start(t)
	call, query := s.call, s.query
	call("POST", "datasets", `{"datasetReference":{"datasetId":"shop"},"labels":{"team":"red"}}`, 200, `"location":"US"`)
	call("POST", "datasets/shop/tables", `{"tableReference":{"tableId":"orders"},"schema":{"fields":[{"name":"id","type":"INT64","mode":"REQUIRED"},
		{"name":"user","type":"STRING"},{"name":"price","type":"FLOAT64"},{"name":"day","type":"DATE"},{"name":"at","type":"TIMESTAMP"}]}}`, 200, `"type":"INTEGER"`)
	call("POST", "datasets/shop/tables", `{"tableReference":{"tableId":"users"},"schema":{"fields":[{"name":"name","type":"STRING"},{"name":"vip","type":"BOOL"}]}}`, 200)
	rows := `{"rows":[{"insertId":"a","json":{"id":1,"user":"ann","price":2.5,"day":"2024-01-02","at":"2024-01-01T00:00:00Z"}},
		{"insertId":"b","json":{"id":"2","user":"ann","price":10}},{"insertId":"c","json":{"id":3,"user":"bob","price":"1e10"}},{"insertId":"d","json":{"id":4}}]}`
	call("POST", "datasets/shop/tables/orders/insertAll", rows, 200)
	call("POST", "datasets/shop/tables/orders/insertAll", rows, 200) // the same insertIds
	call("POST", "datasets/shop/tables/orders/insertAll", `{"rows":[{"json":{"user":"eve"}},{"json":{"id":5}}]}`, 200, `Missing required field: id.`, `"reason":"stopped"`)
	call("POST", "datasets/shop/tables/users/insertAll", `{"rows":[{"json":{"name":"ann","vip":true}},{"json":{"name":"cid","vip":"false"}}]}`, 200)
	call("PATCH", "datasets/shop/tables/users", `{"schema":{"fields":[{"name":"name","type":"STRING"},{"name":"vip","type":"BOOLEAN"},{"name":"age","type":"INTEGER"}]}}`, 200, `"name":"age"`)
	call("PATCH", "datasets/shop/tables/users", `{"schema":{"fields":[{"name":"name","type":"STRING"}]}}`, 400, "missing in new schema")
	call("GET", "datasets/shop/tables/orders", "", 200, `"numRows":"4"`)
	call("GET", "datasets/shop/tables/orders/data?maxResults=1", "", 200, cells("1", "ann", "2.5", "2024-01-02", "1.7040672E9"), `"pageToken"`)
	call("GET", "datasets/shop/tables/orders/data?maxResults=1&formatOptions.useInt64Timestamp=True", "", 200, `"1704067200000000"`)

	query("SELECT u.vip, COUNT(*) AS n, SUM(o.price) AS total, AVG(u.age), MIN(id) FROM shop.orders AS o LEFT JOIN users u ON o.user = u.name\n"+
		"GROUP BY u.vip HAVING n > 0 ORDER BY total DESC, 1 LIMIT 5;", 200, `"rows":[`+cells("", "2", "1.0E10", "", "3")+","+cells("true", "2", "12.5", "", "1")+`]`,
		`"name":"f0_"`, `"totalRows":"2"`, `"totalBytesProcessed":"83"`)
	query("SELECT id, price / 4 AS part FROM `tenkacloud-local.shop.orders` WHERE day >= '2024-01-01' AND user LIKE 'a%' AND id NOT IN (7, 8) OR user IS NULL ORDER BY id DESC -- all", 200,
		`"rows":[`+cells("4", "")+","+cells("1", "0.625")+`]`)
	query("SELECT COUNT(DISTINCT user), MAX(`at`) FROM orders WHERE id BETWEEN 1 AND 3", 200, cells("2", "1.7040672E9"))
	query("SELECT id FROM orders WHERE 1 / (id - 2) > 0", 400, "division by zero", `"reason":"invalidQuery"`)
	query("SELECT user, id FROM orders GROUP BY user", 400, "neither grouped nor aggregated at [1:14]")
	query("DELETE FROM orders WHERE true", 400, `"reason":"invalidQuery"`)
	query("SELECT id FROM orders UNION ALL SELECT 1", 400, "Unexpected", "[1:23]")
	query("SELECT * FROM missing", 404, "Not found: Table tenkacloud-local:shop.missing was not found in location US")
	call("POST", "queries", `{"query":"SELECT 1"}`, 400, "legacy SQL")
	call("POST", "jobs", `{"configuration":{"load":{}}}`, 400, "configuration.load is not supported")

	call("POST", "jobs", `{"jobReference":{"jobId":"mine"},"configuration":{"query":{"useLegacySql":false,"query":"SELECT id FROM shop.orders ORDER BY id"}}}`, 200, `"state":"DONE"`)
	call("GET", "queries/mine?maxResults=2&startIndex=1", "", 200, `"rows":[`+cells("2")+","+cells("3")+`]`, `"totalRows":"4"`, `"pageToken"`)
	call("POST", "jobs", `{"jobReference":{"jobId":"wrong"},"configuration":{"query":{"useLegacySql":false,"query":"SELECT nothing"}}}`, 200, `"errorResult":{"location":"query"`)
	call("GET", "queries/wrong", "", 400, "Unrecognized name: nothing at [1:8]")
	call("GET", "jobs?maxResults=2&projection=full", "", 200, `"jobId":"wrong"`, `"jobId":"mine"`, `"nextPageToken"`)

	call("DELETE", "datasets/shop", "", 400, `"reason":"resourceInUse"`)
	s.subject = "player"
	call("GET", "datasets/shop/tables/orders/data", "", 403, `"reason":"accessDenied"`, "bigquery.tables.getData")
	s.subject = "owner"
	call("DELETE", "datasets/shop?deleteContents=true", "", 204)
	call("GET", "datasets", "", 200, `{"kind":"bigquery#datasetList"}`)
}

// In HAVING and ORDER BY a SELECT alias overrides a column of the same name.
func TestAliasInAggregateArgument(t *testing.T) {
	s := start(t)
	s.call("POST", "datasets", `{"datasetReference":{"datasetId":"shop"}}`, 200)
	s.call("POST", "datasets/shop/tables", `{"tableReference":{"tableId":"orders"},"schema":{"fields":[{"name":"user","type":"STRING"},{"name":"price","type":"INT64"}]}}`, 200)
	s.call("POST", "datasets/shop/tables/orders/insertAll", `{"rows":[{"json":{"user":"ann","price":2}},{"json":{"user":"ann","price":10}},{"json":{"user":"bob","price":3}}]}`, 200)
	const refused = "does not support the SELECT alias price inside an aggregate function"
	s.query("SELECT -price AS price FROM shop.orders WHERE price IS NOT NULL GROUP BY price HAVING SUM(price) > 0", 400, refused, "at [1:91]")
	s.query("SELECT user, SUM(price) AS price FROM orders GROUP BY user HAVING SUM(price) > 10", 400, refused)
	s.query("SELECT user, SUM(price) AS price FROM orders GROUP BY user ORDER BY MAX(1 + price)", 400, refused)
	s.query("SELECT user, SUM(price) AS price FROM orders GROUP BY user HAVING SUM(orders.price) > 10", 200, `"rows":[`+cells("ann", "12")+`]`)
	s.query("SELECT price FROM orders GROUP BY price HAVING SUM(price) > 2 ORDER BY SUM(price) DESC", 200, `"rows":[`+cells("10")+","+cells("3")+`]`)
	s.query("SELECT user AS price FROM orders GROUP BY user HAVING MAX(price) = 'bob'", 200, `"rows":[`+cells("bob")+`]`)
	s.query("SELECT COUNT(*)", 400, "without a FROM clause at [1:8]")
	s.query("SELECT 1 ORDER BY 1", 400, "at [1:10]")
}

func TestWaitForTurnEnds(t *testing.T) {
	s := start(t)
	s.wait = time.Millisecond
	s.turn <- struct{}{} // Another query runs.
	s.query("SELECT 1", 503, `"reason":"backendError"`)
	<-s.turn
	s.call("GET", "jobs", "", 200, `{"kind":"bigquery#jobList"}`)
	s.query("SELECT 1", 200, cells("1"))
}

func TestStopEndsRunningQuery(t *testing.T) {
	s := start(t)
	s.call("POST", "datasets", `{"datasetReference":{"datasetId":"shop"}}`, 200)
	s.call("POST", "datasets/shop/tables", `{"tableReference":{"tableId":"numbers"},"schema":{"fields":[{"name":"n","type":"INT64"}]}}`, 200)
	s.call("POST", "datasets/shop/tables/numbers/insertAll", `{"rows":[`+strings.Repeat(`{"json":{"n":1}},`, 1999)+`{"json":{"n":1}}]}`, 200)
	var stop context.CancelFunc
	s.config.Stop, stop = context.WithCancel(context.Background())
	defer stop()
	s.config.Now = func() time.Time { stop(); return time.Now() } // A query reads the time once it has its turn.
	s.direct = true                                               // An attempt with a fault would stop the service before the query.
	s.query("SELECT COUNT(*) FROM numbers AS a JOIN numbers AS b ON a.n + b.n < 0", 503, `"reason":"backendError"`, "is stopping")
	s.call("GET", "jobs", "", 200, `{"kind":"bigquery#jobList"}`)
}
