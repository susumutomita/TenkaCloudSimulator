package catalog

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// ngHarness drives the Neptune Analytics wire protocol.
type ngHarness struct{ *harness }

func newNG(t *testing.T) ngHarness {
	h := ngHarness{newHarness(t, neptuneAnalytics)}
	// Non-zero milliseconds, so a revert to second precision is noticed.
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	return h
}

func (h ngHarness) in(region, method, path string, input any, graph string) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	if graph != "" {
		req.Header.Set("graphIdentifier", graph)
	}
	sign(req, "neptune-graph", region)
	return h.do(req)
}

func (h ngHarness) call(method, path string, input any) reply {
	h.t.Helper()
	return h.in("us-east-1", method, path, input, "")
}

// settle moves the engine clock past one asynchronous step.
func (h ngHarness) settle() { h.harness.now = h.harness.now.Add(ngSettle + 7*time.Millisecond) }

func (h ngHarness) createGraph(name string, extra map[string]any) string {
	h.t.Helper()
	input := map[string]any{"graphName": name, "provisionedMemory": 16}
	for k, v := range extra {
		input[k] = v
	}
	r := h.call("POST", "/graphs", input)
	expect(h.t, r, 201, "")
	return str(r.body["id"])
}

// availableGraph creates an unprotected graph and waits until it is AVAILABLE.
func (h ngHarness) availableGraph(name string) string {
	h.t.Helper()
	id := h.createGraph(name, map[string]any{"deletionProtection": false})
	h.settle()
	return id
}

func (h ngHarness) query(region, graph, text string, params map[string]any) reply {
	h.t.Helper()
	input := map[string]any{"query": text, "language": "OPEN_CYPHER"}
	if params != nil {
		input["parameters"] = params
	}
	return h.in(region, "POST", "/queries", input, graph)
}

// results runs a query that must succeed and returns its result rows.
func (h ngHarness) results(graph, text string, params map[string]any) []any {
	h.t.Helper()
	r := h.query("us-east-1", graph, text, params)
	expect(h.t, r, 200, "")
	rows, ok := r.body["results"].([]any)
	if !ok {
		h.t.Fatalf("no results in %s", r.raw)
	}
	return rows
}

func (h ngHarness) status(graph string) string {
	h.t.Helper()
	r := h.call("GET", "/graphs/"+graph, nil)
	expect(h.t, r, 200, "")
	return str(r.body["status"])
}

func (h ngHarness) graphData(graph string) string {
	h.t.Helper()
	var data string
	if err := h.db.QueryRow("SELECT data FROM aws_ng_graphs WHERE id=?", graph).Scan(&data); err != nil {
		h.t.Fatal(err)
	}
	return data
}

func ngTagPath(arn string) string { return "/tags/" + url.PathEscape(arn) }

func TestNeptuneGraphLifecycleOverTheWire(t *testing.T) {
	h := newNG(t)
	created := h.call("POST", "/graphs", map[string]any{"graphName": "social", "provisionedMemory": 32,
		"vectorSearchConfiguration": map[string]any{"dimension": 384}, "tags": map[string]any{"team": "a"}})
	expect(t, created, 201, "")
	id := str(created.body["id"])
	if len(id) != 12 || !strings.HasPrefix(id, "g-") || created.body["arn"] != "arn:aws:neptune-graph:us-east-1:000000000000:graph/"+id {
		t.Fatalf("identity %v", created.body)
	}
	// Documented defaults: one replica, no public endpoint; deletion protection on.
	if created.body["status"] != "CREATING" || created.body["replicaCount"] != json.Number("1") || created.body["publicConnectivity"] != false ||
		created.body["deletionProtection"] != true || created.body["provisionedMemory"] != json.Number("32") ||
		created.body["vectorSearchConfiguration"].(map[string]any)["dimension"] != json.Number("384") {
		t.Fatalf("created %v", created.body)
	}
	// createTime is epoch seconds with milliseconds on the wire.
	if created.body["createTime"] != json.Number("1793966400.123") {
		t.Fatalf("createTime %#v", created.body["createTime"])
	}
	for _, absent := range []string{"endpoint", "kmsKeyIdentifier", "buildNumber", "statusReason", "sourceSnapshotId"} {
		if _, ok := created.body[absent]; ok {
			t.Fatalf("invented %s: %v", absent, created.body)
		}
	}
	h.harness.now = h.harness.now.Add(ngSettle - time.Millisecond)
	if s := h.status(id); s != "CREATING" {
		t.Fatalf("settled early: %s", s)
	}
	h.harness.now = h.harness.now.Add(time.Millisecond)
	if s := h.status(id); s != "AVAILABLE" {
		t.Fatalf("not settled: %s", s)
	}
	list := h.call("GET", "/graphs", nil)
	expect(t, list, 200, "")
	graphs := list.body["graphs"].([]any)
	if len(graphs) != 1 || graphs[0].(map[string]any)["status"] != "AVAILABLE" || graphs[0].(map[string]any)["id"] != id {
		t.Fatalf("list %v", list.body)
	}
	if _, ok := graphs[0].(map[string]any)["createTime"]; ok {
		t.Fatal("summary carries a member GraphSummary does not model")
	}
	// A deletionProtection change applies at once; a memory change updates.
	upd := h.call("PATCH", "/graphs/"+id, map[string]any{"deletionProtection": false})
	expect(t, upd, 200, "")
	if upd.body["status"] != "AVAILABLE" || upd.body["deletionProtection"] != false {
		t.Fatalf("update %v", upd.body)
	}
	upd = h.call("PATCH", "/graphs/"+id, map[string]any{"provisionedMemory": 64, "publicConnectivity": true})
	if upd.body["status"] != "UPDATING" || upd.body["provisionedMemory"] != json.Number("64") || upd.body["publicConnectivity"] != true {
		t.Fatalf("update %v", upd.body)
	}
	expect(t, h.call("POST", "/graphs/"+id+"/stop", nil), 409, "ConflictException")
	h.settle()
	// Stop and start follow the documented transitions.
	stop := h.call("POST", "/graphs/"+id+"/stop", nil)
	expect(t, stop, 200, "")
	if stop.body["status"] != "STOPPING" {
		t.Fatalf("stop %v", stop.body)
	}
	expect(t, h.call("POST", "/graphs/"+id+"/start", nil), 409, "ConflictException")
	h.settle()
	if s := h.status(id); s != "STOPPED" {
		t.Fatalf("not stopped: %s", s)
	}
	expect(t, h.call("POST", "/graphs/"+id+"/stop", nil), 409, "ConflictException")
	expect(t, h.call("PATCH", "/graphs/"+id, map[string]any{"deletionProtection": true}), 409, "ConflictException")
	start := h.call("POST", "/graphs/"+id+"/start", nil)
	if start.body["status"] != "STARTING" {
		t.Fatalf("start %v", start.body)
	}
	// A second period settles too.
	h.harness.now = h.harness.now.Add(time.Hour)
	if s := h.status(id); s != "AVAILABLE" {
		t.Fatalf("not started: %s", s)
	}
	expect(t, h.call("PATCH", "/graphs/"+id, map[string]any{"deletionProtection": true}), 200, "")
	protected := h.call("DELETE", "/graphs/"+id+"?skipSnapshot=true", nil)
	expect(t, protected, 400, "ValidationException")
	if protected.body["reason"] != "CONSTRAINT_VIOLATION" {
		t.Fatalf("reason %s", protected.raw)
	}
	expect(t, h.call("PATCH", "/graphs/"+id, map[string]any{"deletionProtection": false}), 200, "")
	final := h.call("DELETE", "/graphs/"+id+"?skipSnapshot=false", nil)
	expect(t, final, 400, "ValidationException")
	if final.body["reason"] != "UNSUPPORTED_OPERATION" {
		t.Fatalf("reason %s", final.raw)
	}
	gone := h.call("DELETE", "/graphs/"+id+"?skipSnapshot=true", nil)
	expect(t, gone, 200, "")
	if gone.body["status"] != "DELETING" || gone.body["id"] != id {
		t.Fatalf("delete %v", gone.body)
	}
	expect(t, h.call("GET", "/graphs/"+id, nil), 404, "ResourceNotFoundException")
	expect(t, h.call("DELETE", "/graphs/"+id+"?skipSnapshot=true", nil), 404, "ResourceNotFoundException")
}

func ngResultRow(t *testing.T, rows []any, i int) map[string]any {
	t.Helper()
	if i >= len(rows) {
		t.Fatalf("row %d of %v", i, rows)
	}
	return rows[i].(map[string]any)
}

func TestNeptuneGraphOpenCypherSubsetOverTheWire(t *testing.T) {
	h := newNG(t)
	id := h.availableGraph("people")
	created := h.results(id, "CREATE (a:Person {name: 'Ann', age: 30, score: 2.0})-[r:KNOWS {since: 2020}]->(b:Person:Admin {name: $name, age: $age}) RETURN a, r, b",
		map[string]any{"name": "Bob", "age": 41})
	row := ngResultRow(t, created, 0)
	a, r, b := row["a"].(map[string]any), row["r"].(map[string]any), row["b"].(map[string]any)
	if a["~entityType"] != "node" || a["~labels"].([]any)[0] != "Person" || a["~properties"].(map[string]any)["age"] != json.Number("30") ||
		a["~properties"].(map[string]any)["score"] != json.Number("2.0") || len(b["~labels"].([]any)) != 2 ||
		b["~properties"].(map[string]any)["age"] != json.Number("41") {
		t.Fatalf("nodes %v", row)
	}
	if r["~entityType"] != "relationship" || r["~type"] != "KNOWS" || r["~start"] != a["~id"] || r["~end"] != b["~id"] {
		t.Fatalf("relationship %v", r)
	}
	h.results(id, "MATCH (b:Person {name: 'Bob'}) CREATE (c:Person {name: 'Cy', age: 25})-[:KNOWS]->(b)", nil)
	// WHERE, ORDER BY, SKIP and LIMIT.
	rows := h.results(id, "MATCH (p:Person) WHERE p.age >= 25 AND NOT p.name = 'Cy' RETURN p.name AS name, p.age ORDER BY p.age DESC", nil)
	if len(rows) != 2 || ngResultRow(t, rows, 0)["name"] != "Bob" || ngResultRow(t, rows, 1)["p.age"] != json.Number("30") {
		t.Fatalf("where %v", rows)
	}
	rows = h.results(id, "MATCH (p:Person) RETURN p.name ORDER BY p.name SKIP 1 LIMIT 1", nil)
	if len(rows) != 1 || ngResultRow(t, rows, 0)["p.name"] != "Bob" {
		t.Fatalf("skip/limit %v", rows)
	}
	// Incoming patterns, counts and null logic.
	rows = h.results(id, "MATCH (b {name: 'Bob'})<-[:KNOWS]-(x) RETURN count(*) AS knows, count(x.score) AS scored", nil)
	if ngResultRow(t, rows, 0)["knows"] != json.Number("2") || ngResultRow(t, rows, 0)["scored"] != json.Number("1") {
		t.Fatalf("count %v", rows)
	}
	rows = h.results(id, "MATCH (p:Person) WHERE p.score IS NULL OR p.score > 5 RETURN p.name ORDER BY p.name", nil)
	if len(rows) != 2 || ngResultRow(t, rows, 0)["p.name"] != "Bob" {
		t.Fatalf("is null %v", rows)
	}
	// SET changes and removes properties.
	h.results(id, "MATCH (p {name: 'Cy'}) SET p.age = 26, p.nick = 'c'", nil)
	h.results(id, "MATCH (p {name: 'Cy'}) SET p.nick = null", nil)
	rows = h.results(id, "MATCH (p {name: 'Cy'}) RETURN p", nil)
	props := ngResultRow(t, rows, 0)["p"].(map[string]any)["~properties"].(map[string]any)
	if props["age"] != json.Number("26") || props["nick"] != nil {
		t.Fatalf("set %v", props)
	}
	// A node with relationships needs DETACH DELETE; the refusal changes nothing.
	before := h.graphData(id)
	refused := h.query("us-east-1", id, "MATCH (p {name: 'Bob'}) DELETE p", nil)
	expect(t, refused, 400, "ValidationException")
	if refused.body["reason"] != "CONSTRAINT_VIOLATION" || h.graphData(id) != before {
		t.Fatalf("delete refusal %s", refused.raw)
	}
	rows = h.results(id, "MATCH (p {name: 'Bob'}) DETACH DELETE p RETURN count(p) AS removed", nil)
	if ngResultRow(t, rows, 0)["removed"] != json.Number("1") {
		t.Fatalf("detach %v", rows)
	}
	rows = h.results(id, "MATCH ()-[r]->() RETURN count(r) AS edges", nil)
	if ngResultRow(t, rows, 0)["edges"] != json.Number("0") {
		t.Fatalf("edges left %v", rows)
	}
	// A vertex without labels, properties or edges does not exist.
	h.results(id, "CREATE (n)", nil)
	h.results(id, "CREATE (n {tmp: 1})", nil)
	h.results(id, "MATCH (n {tmp: 1}) SET n.tmp = null", nil)
	rows = h.results(id, "MATCH (n) RETURN count(n) AS nodes", nil)
	if ngResultRow(t, rows, 0)["nodes"] != json.Number("2") {
		t.Fatalf("bare vertices kept %v", rows)
	}
	// The summary is computed from the stored data.
	sum := h.in("us-east-1", "GET", "/summary?mode=DETAILED", nil, id)
	expect(t, sum, 200, "")
	gs := sum.body["graphSummary"].(map[string]any)
	if gs["numNodes"] != json.Number("2") || gs["numEdges"] != json.Number("0") || gs["nodeLabels"].([]any)[0] != "Person" ||
		gs["totalNodePropertyValues"] != json.Number("5") || len(gs["nodeStructures"].([]any)) != 2 || sum.body["version"] != "v1" ||
		sum.body["lastStatisticsComputationTime"] != "2026-11-06T12:00:02.130Z" {
		t.Fatalf("summary %s", sum.raw)
	}
	basic := h.in("us-east-1", "GET", "/summary", nil, id)
	if _, ok := basic.body["graphSummary"].(map[string]any)["nodeStructures"]; ok {
		t.Fatalf("basic summary has structures: %s", basic.raw)
	}
}

func TestNeptuneGraphRefusesQueriesOutsideTheSubsetWithoutChanges(t *testing.T) {
	h := newNG(t)
	id := h.availableGraph("refusals")
	h.results(id, "CREATE (:City {name: 'Oslo'})", nil)
	before := h.graphData(id)
	cases := map[string]string{
		"MERGE (n:City {name: 'Rome'})":        "UNSUPPORTED_OPERATION",
		"MATCH (n) WITH n RETURN n":            "UNSUPPORTED_OPERATION",
		"MATCH (n)-[*]->(m) RETURN m":          "UNSUPPORTED_OPERATION",
		"MATCH (n)--(m) RETURN m":              "UNSUPPORTED_OPERATION",
		"MATCH (n) RETURN n.name, count(*)":    "UNSUPPORTED_OPERATION",
		"CREATE (n {`~id`: 'x'})":              "UNSUPPORTED_OPERATION",
		"CREATE (n {tags: ['a']})":             "UNSUPPORTED_OPERATION",
		"MATCH (n) RETURN toUpper(n.name)":     "UNSUPPORTED_OPERATION",
		"MATCH (n:City) RETURN":                "MALFORMED_QUERY",
		"MATCH (n:City)":                       "MALFORMED_QUERY",
		"MATCH (n) RETURN m":                   "MALFORMED_QUERY",
		"CREATE (a)-[:R]-(b)":                  "UNSUPPORTED_OPERATION",
		"CREATE (a)-[]->(b)":                   "MALFORMED_QUERY",
		"MATCH (n) CREATE (n:Extra)":           "MALFORMED_QUERY",
		"CREATE (n:City {name: 'x\u0000'})":    "MALFORMED_QUERY",
		"CREATE (n {v: 99999999999999999999})": "MALFORMED_QUERY",
		"MATCH (n {name: $missing}) RETURN n":  "ILLEGAL_ARGUMENT",
	}
	for text, reason := range cases {
		r := h.query("us-east-1", id, text, nil)
		if r.status != 400 || r.code() != "ValidationException" || r.body["reason"] != reason {
			t.Fatalf("%q: reason %s", text, r.raw)
		}
		if h.graphData(id) != before {
			t.Fatalf("%q changed the graph", text)
		}
	}
	// The same comparison sees a change that is made.
	expect(t, h.query("us-east-1", id, "MATCH (n:City) SET n.name = 'Bergen' RETURN n.nothing", nil), 200, "")
	if h.graphData(id) == before {
		t.Fatal("control query changed nothing")
	}
	big := h.query("us-east-1", id, "MATCH (n) RETURN n //"+strings.Repeat("x", ngMaxQueryBytes), nil)
	expect(t, big, 400, "ValidationException")
	if big.body["reason"] != "QUERY_TOO_LARGE" {
		t.Fatalf("size %s", big.raw)
	}
	for _, input := range []map[string]any{
		{"query": "MATCH (n) RETURN n", "language": "OPEN_CYPHER", "explain": "STATIC"},
		{"query": "MATCH (n) RETURN n", "language": "OPEN_CYPHER", "planCache": "ENABLED"},
		{"query": "MATCH (n) RETURN n", "language": "OPEN_CYPHER", "queryTimeoutMilliseconds": 0},
		{"query": "MATCH (n {a: $p}) RETURN n", "language": "OPEN_CYPHER", "parameters": map[string]any{"p": json.Number("9223372036854775808")}},
		{"query": "MATCH (n {a: $p}) RETURN n", "language": "OPEN_CYPHER", "parameters": map[string]any{"p": json.Number("1e999")}},
		{"query": "MATCH (n {a: $p}) RETURN n", "language": "OPEN_CYPHER", "parameters": map[string]any{"p": map[string]any{"x": 1}}},
		{"query": "MATCH (n) RETURN n", "language": "SPARQL"},
	} {
		expect(t, h.in("us-east-1", "POST", "/queries", input, id), 400, "ValidationException")
	}
	ok := h.in("us-east-1", "POST", "/queries", map[string]any{"query": "MATCH (n {name: $p}) RETURN n.name", "language": "OPEN_CYPHER",
		"planCache": "DISABLED", "queryTimeoutMilliseconds": 60000, "parameters": map[string]any{"p": "Bergen"}}, id)
	expect(t, ok, 200, "")
	if len(ok.body["results"].([]any)) != 1 {
		t.Fatalf("parameter query %s", ok.raw)
	}
	// A graph that does not exist: ExecuteQuery models no ResourceNotFoundException.
	expect(t, h.query("us-east-1", "g-0000000000", "MATCH (n) RETURN n", nil), 400, "ValidationException")
	expect(t, h.in("us-east-1", "GET", "/summary", nil, "g-0000000000"), 404, "ResourceNotFoundException")
	// Queries run only while the graph has compute.
	expect(t, h.call("POST", "/graphs/"+id+"/stop", nil), 200, "")
	stopped := h.query("us-east-1", id, "MATCH (n) RETURN n", nil)
	expect(t, stopped, 400, "ValidationException")
	if stopped.body["reason"] != "BAD_REQUEST" {
		t.Fatalf("stopped %s", stopped.raw)
	}
	expect(t, h.in("us-east-1", "GET", "/summary", nil, id), 400, "ValidationException")
}

func TestNeptuneGraphStorageLimitsRefuseWithoutChanges(t *testing.T) {
	h := newNG(t)
	id := h.availableGraph("limits")
	// Requests are bounded at 256 KiB, so the data grows in 200 KB steps.
	big := strings.Repeat("x", 200_000)
	for i := 0; i < 20; i++ {
		h.results(id, "CREATE (:Blob {v: $v})", map[string]any{"v": big})
	}
	before := h.graphData(id)
	r := h.query("us-east-1", id, "CREATE (:Blob {v: $v}), (:Blob {v: $v})", map[string]any{"v": big})
	expect(t, r, 422, "UnprocessableException")
	if r.body["reason"] != "STORAGE_LIMIT_EXCEEDED" || h.graphData(id) != before {
		t.Fatalf("storage %s", r.raw)
	}
	h.results(id, "MATCH (n:Blob) DETACH DELETE n", nil)
	for i := 0; i < 3; i++ {
		h.results(id, "CREATE (:N), (:N), (:N), (:N), (:N), (:N), (:N), (:N), (:N), (:N)", nil)
	}
	// Labels alone keep a vertex. 30 x 30 x 30 rows exceed the row limit.
	h.results(id, "MATCH (a:N) CREATE (a)-[:E]->(:M {k: 1})", nil)
	rows := h.query("us-east-1", id, "MATCH (a:N), (b:N), (c:N) RETURN count(*)", nil)
	expect(t, rows, 422, "UnprocessableException")
	if rows.body["reason"] != "INTERNAL_LIMIT_EXCEEDED" {
		t.Fatalf("rows %s", rows.raw)
	}
}
