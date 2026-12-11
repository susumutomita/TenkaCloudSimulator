package catalog

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

var ngTestIDs int

// ngRun evaluates a query over data with sequential identifiers.
func ngRun(t *testing.T, data *ngGraphData, text string, params map[string]any) ([]map[string]any, error) {
	t.Helper()
	query, err := parseCypher(text)
	if err != nil {
		return nil, err
	}
	converted, err := ngParams(params)
	if err != nil {
		return nil, err
	}
	e := &ngEval{query: query, params: converted, data: data, newID: func() (string, error) { ngTestIDs++; return fmt.Sprintf("id%04d", ngTestIDs), nil }}
	raw, err := e.run()
	if err != nil {
		return nil, err
	}
	var out struct {
		Results []map[string]any `json:"results"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	return out.Results, nil
}

func ngReason(err error) string {
	var c *cypherError
	if errors.As(err, &c) {
		return c.reason
	}
	var f *fault
	if errors.As(err, &f) {
		return fmt.Sprint(f.fields["reason"])
	}
	return ""
}

func TestCypherLexerReadsLiteralsCommentsAndEscapes(t *testing.T) {
	data := &ngGraphData{}
	rows, err := ngRun(t, data, "CREATE (n:`Odd Label` {s: 'a\\'b\\n\\u00e9\\\\', d: \"q\\\"\", f: 1.5e2, g: -2, h: -0.5, t: TRUE, z: null}) // trailing\n/* block */ RETURN n;", nil)
	if err != nil {
		t.Fatal(err)
	}
	props := rows[0]["n"].(map[string]any)["~properties"].(map[string]any)
	if props["s"] != "a'b\né\\" || props["d"] != "q\"" || props["f"] != 150.0 || props["g"] != -2.0 || props["h"] != -0.5 || props["t"] != true {
		t.Fatalf("props %v", props)
	}
	if _, ok := props["z"]; ok {
		t.Fatal("a null property was stored")
	}
	if rows[0]["n"].(map[string]any)["~labels"].([]any)[0] != "Odd Label" {
		t.Fatalf("labels %v", rows)
	}
	for text, reason := range map[string]string{
		"CREATE (n {s: 'open})":                        "MALFORMED_QUERY",
		"CREATE (n {s: 'bad \\q'})":                    "MALFORMED_QUERY",
		"CREATE (n {s: '\\u00'})":                      "MALFORMED_QUERY",
		"CREATE (n {s: '\\ud800'})":                    "MALFORMED_QUERY",
		"CREATE (n {s: '\\'})":                         "MALFORMED_QUERY",
		"CREATE (n:`open)":                             "MALFORMED_QUERY",
		"CREATE (n:``)":                                "MALFORMED_QUERY",
		"/* open":                                      "MALFORMED_QUERY",
		"CREATE (n {v: 12abc})":                        "MALFORMED_QUERY",
		"CREATE (n {v: $})":                            "MALFORMED_QUERY",
		"CREATE (n {v: 1e999})":                        "MALFORMED_QUERY",
		"CREATE (n {v: 1}) RETURN n % 2":               "UNSUPPORTED_OPERATION",
		"CREATE (n {a: 1, a: 2})":                      "MALFORMED_QUERY",
		"\xff":                                         "MALFORMED_QUERY",
		"":                                             "MALFORMED_QUERY",
		"MATCH (n) RETURN n, n":                        "MALFORMED_QUERY",
		"MATCH (n) RETURN n LIMIT -1":                  "UNSUPPORTED_OPERATION",
		"MATCH (n) RETURN n LIMIT 1e2":                 "UNSUPPORTED_OPERATION",
		"MATCH (n) RETURN * ORDER BY n":                "UNSUPPORTED_OPERATION",
		"MATCH (n) RETURN n ORDER BY m":                "UNSUPPORTED_OPERATION",
		"MATCH (n) RETURN count(*) AS c ORDER BY c":    "UNSUPPORTED_OPERATION",
		"MATCH (n) WHERE n.flag RETURN n":              "MALFORMED_QUERY",
		"MATCH (n) RETURN count(1)":                    "UNSUPPORTED_OPERATION",
		"MATCH (n) RETURN 1":                           "UNSUPPORTED_OPERATION",
		"RETURN 1":                                     "UNSUPPORTED_OPERATION",
		"MATCH p = (n) RETURN n":                       "UNSUPPORTED_OPERATION",
		"MATCH (n)<-[r]->(m) RETURN n":                 "MALFORMED_QUERY",
		"MATCH (n)-[r:A|B]->(m) RETURN n":              "UNSUPPORTED_OPERATION",
		"MATCH (n)-[r]->(m), (a)-[r]->(b) RETURN n":    "MALFORMED_QUERY",
		"MATCH (n)-[n]->(m) RETURN n":                  "MALFORMED_QUERY",
		"MATCH (n) WHERE n.a IS 1 RETURN n":            "MALFORMED_QUERY",
		"MATCH (n) WHERE (n.a = 1 RETURN n":            "MALFORMED_QUERY",
		"MATCH (n) WHERE m.a = 1 RETURN n":             "MALFORMED_QUERY",
		"MATCH (n) WHERE n.a IN [1] RETURN n":          "UNSUPPORTED_OPERATION",
		"MATCH (n) SET m.a = 1":                        "MALFORMED_QUERY",
		"MATCH (n) SET n = 1":                          "MALFORMED_QUERY",
		"MATCH (n) DELETE m":                           "MALFORMED_QUERY",
		"MATCH (n) DETACH n":                           "MALFORMED_QUERY",
		"MATCH (n) RETURN n extra":                     "MALFORMED_QUERY",
		"CREATE (a:X), (a:Y)":                          "MALFORMED_QUERY",
		"MATCH (r) CREATE (a)-[r:T]->(b)":              "MALFORMED_QUERY",
		"CREATE (a)-[:T]->(b)<-[:U]->(c)":              "MALFORMED_QUERY",
		"CREATE (a {v: -'x'})":                         "MALFORMED_QUERY",
		"CREATE (a {v: [1]})":                          "UNSUPPORTED_OPERATION",
		"CREATE (a {v: 99999999999999999999})":         "MALFORMED_QUERY",
		"MATCH (n) RETURN n SKIP 99999999999999999999": "MALFORMED_QUERY",
		"MATCH (n) RETURN n ORDER n":                   "MALFORMED_QUERY",
		"MATCH (n) RETURN n AS":                        "MALFORMED_QUERY",
		"MATCH (n) RETURN count(*":                     "MALFORMED_QUERY",
		"MATCH (n:MATCH) RETURN n":                     "MALFORMED_QUERY",
		"MATCH (n {a 1}) RETURN n":                     "MALFORMED_QUERY",
		"MATCH (n)-[r {a: 1]->(m) RETURN n":            "MALFORMED_QUERY",
		"OPTIONAL MATCH (n) RETURN n":                  "UNSUPPORTED_OPERATION",
		"CREATE (n) RETURN #":                          "UNSUPPORTED_OPERATION",
	} {
		_, err := ngRun(t, &ngGraphData{}, text, nil)
		if got := ngReason(err); got != reason {
			t.Errorf("%q: reason %q (%v), want %s", text, got, err, reason)
		}
	}
}

func TestCypherEvaluationSemantics(t *testing.T) {
	data := &ngGraphData{}
	if _, err := ngRun(t, data, "CREATE (a:P {n: 'a', v: 1})-[:R {w: 1}]->(b:P {n: 'b', v: 2.5}), (b)-[:R {w: 2}]->(c:P {n: 'c', flag: true}), (c)-[:R]->(a)", nil); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		query string
		want  string
	}{
		// Three-valued logic: a missing property compares as null.
		{"MATCH (x:P) WHERE x.v < 2 OR x.flag = true RETURN x.n ORDER BY x.n", "a,c"},
		{"MATCH (x:P) WHERE NOT x.v = 1 RETURN x.n", "b"},
		{"MATCH (x:P) WHERE x.v <> 1 AND x.v >= 2 RETURN x.n", "b"},
		{"MATCH (x:P) WHERE x.v > 0 AND x.flag = true RETURN x.n", ""},
		{"MATCH (x:P) WHERE x.v <= 1.0 RETURN x.n", "a"},
		{"MATCH (x:P) WHERE x.n > 'a' RETURN x.n ORDER BY x.n DESC", "c,b"},
		{"MATCH (x:P) WHERE x.n = 1 RETURN x.n", ""},
		{"MATCH (x:P) WHERE x.flag = 1 OR x.flag <> true RETURN x.n", ""},
		{"MATCH (x:P) WHERE x.v IS NOT NULL RETURN x.n ORDER BY x.n", "a,b"},
		{"MATCH (x:P) WHERE (x.v = 1 OR x.v = 2.5) AND x.n <> 'b' RETURN x.n", "a"},
		// Patterns: chains, both directions, relationship properties, joins, repeated nodes.
		{"MATCH (x)-[:R]->(y)-[:R]->(z) WHERE x.n = 'a' RETURN z.n", "c"},
		{"MATCH (x)<-[r:R {w: 2}]-(y) RETURN x.n", "c"},
		{"MATCH (x)-[r]->(y), (y)-[s]->(x) RETURN x.n", ""},
		{"MATCH (x)-[]->(y)-[]->(z)-[]->(x) RETURN x.n ORDER BY x.n LIMIT 1", "a"},
		{"MATCH (x {n: 'a'}), (y {n: 'b'}) WHERE x <> y RETURN y.n", "b"},
		{"MATCH (x {n: 'a'}), (y {n: 'a'}) WHERE x = y RETURN y.n", "a"},
		{"MATCH (x {n: null}) RETURN x.n", ""},
		{"MATCH (x)-[r]->(y) WHERE r.w IS NULL RETURN x.n", "c"},
		// ORDER BY across types and nulls, then SKIP beyond the end.
		{"MATCH (x:P) RETURN x.v AS v ORDER BY v", "1,2.5,"},
		{"MATCH (x:P) RETURN x.v AS v ORDER BY v DESC", ",2.5,1"},
		{"MATCH (x:P) RETURN x.flag AS f ORDER BY f", "true,,"},
		{"MATCH (x:P) RETURN x.n SKIP 5", ""},
	}
	for _, c := range cases {
		rows, err := ngRun(t, data, c.query, nil)
		if err != nil {
			t.Fatalf("%s: %v", c.query, err)
		}
		var got []string
		for _, row := range rows {
			for _, v := range row {
				if v == nil {
					got = append(got, "")
				} else {
					got = append(got, fmt.Sprint(v))
				}
			}
		}
		if strings.Join(got, ",") != c.want {
			t.Errorf("%s: got %q want %q", c.query, strings.Join(got, ","), c.want)
		}
	}
	// RETURN * lists named variables; relationships are returned whole.
	rows, err := ngRun(t, data, "MATCH (x {n: 'a'})-[r]->(y) RETURN *", nil)
	if err != nil || len(rows) != 1 || rows[0]["r"].(map[string]any)["~type"] != "R" || rows[0]["y"].(map[string]any)["~entityType"] != "node" {
		t.Fatalf("return * %v %v", rows, err)
	}
	// SET on a relationship and on a variable bound to nothing in a row.
	if _, err := ngRun(t, data, "MATCH ()-[r {w: 1}]->() SET r.w = 10", nil); err != nil {
		t.Fatal(err)
	}
	if rows, _ := ngRun(t, data, "MATCH ()-[r]->() WHERE r.w = 10 RETURN count(r) AS c", nil); rows[0]["c"] != 1.0 {
		t.Fatalf("relationship set %v", rows)
	}
	// Deleting a relationship and both its ends in one DELETE needs no DETACH.
	if _, err := ngRun(t, data, "MATCH (x {n: 'a'})-[r]->(y {n: 'b'}) DELETE r", nil); err != nil {
		t.Fatal(err)
	}
	rows, err = ngRun(t, data, "MATCH (x {n: 'b'})-[r]->(y) DELETE x, r, y RETURN x, r", nil)
	if err == nil || ngReason(err) != "CONSTRAINT_VIOLATION" {
		t.Fatalf("delete with a remaining edge: %v %v", rows, err)
	}
	rows, err = ngRun(t, data, "MATCH (x {n: 'b'})-[r]->(y)-[s]->(z) DELETE x, r, s RETURN x, r", nil)
	if err != nil || rows[0]["x"] != nil || rows[0]["r"] != nil {
		t.Fatalf("deleted entities returned: %v %v", rows, err)
	}
	if len(data.Nodes) != 2 || len(data.Edges) != 0 {
		t.Fatalf("left %d nodes %d edges", len(data.Nodes), len(data.Edges))
	}
	if _, err := ngRun(t, data, "MATCH (x) CREATE (x)-[:Q]->(y) RETURN count(*)", nil); err != nil {
		t.Fatal(err)
	}
	if len(data.Nodes) != 4 {
		t.Fatalf("a vertex reached only by an edge must exist: %d", len(data.Nodes))
	}
}

func TestCypherParametersAndLimits(t *testing.T) {
	data := &ngGraphData{}
	rows, err := ngRun(t, data, "CREATE (n:P {i: $i, f: $f, b: $b, s: $s}) RETURN n", map[string]any{"i": json.Number("3"), "f": json.Number("2.5"), "b": false, "s": "x", "unused": "y"})
	if err != nil {
		t.Fatal(err)
	}
	props := rows[0]["n"].(map[string]any)["~properties"].(map[string]any)
	if props["i"] != 3.0 || props["f"] != 2.5 || props["b"] != false || props["s"] != "x" {
		t.Fatalf("props %v", props)
	}
	raw, _ := json.Marshal(data)
	if !strings.Contains(string(raw), `"i":3,`) || !strings.Contains(string(raw), `"f":2.5`) {
		t.Fatalf("integer and float kept apart: %s", raw)
	}
	for reason, params := range map[string]map[string]any{
		"ILLEGAL_ARGUMENT":      {"i": json.Number("-9223372036854775809")},
		"UNSUPPORTED_OPERATION": {"i": []any{1.0}},
	} {
		_, err := ngRun(t, &ngGraphData{}, "CREATE (n:P {i: $i})", params)
		if ngReason(err) != reason {
			t.Fatalf("%v: %v", params, err)
		}
	}
	if _, err := ngParams(map[string]any{"s": "a\x00"}); ngReason(err) != "ILLEGAL_ARGUMENT" {
		t.Fatalf("NUL parameter: %v", err)
	}
	// An expired deadline stops the evaluation with QUERY_TIMEOUT.
	for i := 0; i < 300; i++ {
		data.Nodes = append(data.Nodes, &ngNode{ID: fmt.Sprintf("n%d", i), Labels: []string{"L"}})
	}
	query, _ := parseCypher("MATCH (a:L) RETURN count(a)")
	e := &ngEval{query: query, data: data, deadline: time.Now().Add(-time.Second)}
	if _, err := e.run(); ngReason(err) != "QUERY_TIMEOUT" {
		t.Fatalf("timeout %v", err)
	}
	// Too many nodes after a CREATE.
	full := &ngGraphData{}
	for i := 0; i < ngMaxNodes; i++ {
		full.Nodes = append(full.Nodes, &ngNode{ID: fmt.Sprintf("n%d", i), Labels: []string{"L"}})
	}
	if _, err := ngRun(t, full, "CREATE (:L)", nil); ngReason(err) != "STORAGE_LIMIT_EXCEEDED" {
		t.Fatalf("node limit %v", err)
	}
	// A result larger than the bound is refused.
	wide := &ngGraphData{}
	text := strings.Repeat("x", 200_000)
	for i := 0; i < 100; i++ {
		wide.Nodes = append(wide.Nodes, &ngNode{ID: fmt.Sprintf("n%d", i), Labels: []string{"L"}, Props: ngProps{"t": text}})
	}
	if _, err := ngRun(t, wide, "MATCH (a:L) RETURN a", nil); ngReason(err) != "INTERNAL_LIMIT_EXCEEDED" {
		t.Fatalf("result limit %v", err)
	}
}

func TestNeptuneGraphStoredDataIsChecked(t *testing.T) {
	for _, text := range []string{
		"{", `{"nodes":[null]}`, `{"nodes":[{"id":"a"},{"id":"a"}]}`, `{"nodes":[{"id":"a"}],"edges":[{"id":"e","type":"","start":"a","end":"a"}]}`,
		`{"nodes":[{"id":"a","props":{"x":[1]}}]}`, `{"nodes":[{"id":"a","props":{"x":1.5e999}}]}`, `{"nodes":[{"id":"a","props":{"x":99999999999999999999}}]}`,
		`{"nodes":[{"id":"a","props":[]}]}`,
	} {
		if _, err := ngDecodeData(text); err == nil {
			t.Errorf("accepted %s", text)
		}
	}
	data, err := ngDecodeData("")
	if err != nil || len(data.Nodes) != 0 {
		t.Fatal(err)
	}
}

func TestCypherPatternFiltersAndOrdering(t *testing.T) {
	data := &ngGraphData{}
	for _, q := range []string{
		"CREATE (a:K {n: 'a', ok: true})-[:R]->(b:K {n: 'b', ok: false})",
		"MATCH (a {n: 'a'}), (b {n: 'b'}) CREATE (a)-[:S {w: 1}]->(b), (b)<-[:R {w: 2}]-(c:Other {n: 'c'})",
	} {
		if _, err := ngRun(t, data, q, nil); err != nil {
			t.Fatal(q, err)
		}
	}
	// Stored data written without properties reads back with none; SET adds them.
	raw, _ := json.Marshal(data)
	reloaded, err := ngDecodeData(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	reloaded.Nodes = append(reloaded.Nodes, &ngNode{ID: "bare", Labels: []string{"Bare"}})
	reloaded.Edges = append(reloaded.Edges, &ngEdge{ID: "e-bare", Type: "T", Start: "bare", End: "bare"})
	if _, err := ngRun(t, reloaded, "MATCH (x:Bare)-[r:T]->(x) SET x.v = 1, r.v = 2", nil); err != nil {
		t.Fatal(err)
	}
	if reloaded.Nodes[len(reloaded.Nodes)-1].Props["v"] != int64(1) || reloaded.Edges[len(reloaded.Edges)-1].Props["v"] != int64(2) {
		t.Fatal("SET on a property-less node or relationship")
	}
	cases := []struct{ query, want string }{
		// The relationship type, the far node's pattern and relationship uniqueness filter matches.
		{"MATCH (x {n: 'a'})-[:S]->(y) RETURN y.n", "b"},
		{"MATCH (x:Other)-[]->(y {n: 'b'}) RETURN x.n", "c"},
		{"MATCH (x {n: 'a'})-[]->(y:Other) RETURN y.n", ""},
		{"MATCH (x {n: 'a'})-[r1:R]->(y {n: 'b'})<-[r2:R]-(x) RETURN y.n", ""},
		{"MATCH (x {n: 'a'})-[r1]->(y {n: 'b'})<-[r2]-(x) RETURN count(*)", "2"},
		{"MATCH (x)<-[r {w: 2}]-(y) RETURN x.n", "b"},
		// Booleans, nodes and mixed types order deterministically.
		{"MATCH (x:K) RETURN x.ok AS ok ORDER BY ok", "false,true"},
		{"MATCH (x:K) RETURN x.ok AS ok ORDER BY ok DESC", "true,false"},
		{"MATCH (x) RETURN x.ok AS v, x.n AS n ORDER BY v, n", "false,b,true,a,,c"},
		{"MATCH (x) WHERE x.n = 'a' OR x.n = 'b' RETURN x.n ORDER BY x.n DESC", "b,a"},
		{"MATCH (x:K) WHERE x.ok = false OR x.ok = true RETURN count(x) AS c", "2"},
		{"MATCH (x:Nothing) DELETE x", ""},
		{"MATCH (x:Nothing) SET x.a = 1", ""},
	}
	for _, c := range cases {
		rows, err := ngRun(t, data, c.query, nil)
		if err != nil {
			t.Fatalf("%s: %v", c.query, err)
		}
		var got []string
		for _, row := range rows {
			for _, key := range []string{"y.n", "x.n", "count(*)", "ok", "v", "n", "c"} {
				if v, ok := row[key]; ok {
					if v == nil {
						got = append(got, "")
					} else {
						got = append(got, fmt.Sprint(v))
					}
				}
			}
		}
		if strings.Join(got, ",") != c.want {
			t.Errorf("%s: got %q want %q", c.query, strings.Join(got, ","), c.want)
		}
	}
	// Nodes and relationships order by type, then identifier.
	rows, err := ngRun(t, data, "MATCH (x)-[r]->(y) RETURN r, x ORDER BY x, r", nil)
	if err != nil || len(rows) != 3 || rows[0]["x"].(map[string]any)["~id"].(string) > rows[2]["x"].(map[string]any)["~id"].(string) {
		t.Fatalf("node order %v %v", rows, err)
	}
	if _, err := ngRun(t, data, "MATCH (:K) RETURN *", nil); ngReason(err) != "MALFORMED_QUERY" {
		t.Fatalf("RETURN * without names: %v", err)
	}
	// Remaining lexer forms.
	rows, err = ngRun(t, &ngGraphData{}, "CREATE (n:L {a: 'x\\ty\\rz\\b\\f', e: 1e+2, f: FALSE}) RETURN n.a AS a, n.e AS e, n.f AS f // no newline", nil)
	if err != nil || rows[0]["a"] != "x\ty\rz\b\f" || rows[0]["e"] != 100.0 || rows[0]["f"] != false {
		t.Fatalf("lexer %v %v", rows, err)
	}
	for _, text := range []string{"CREATE (n {s: 'abc\\u12'})", "CREATE (n {s: 'abc\\", "MATCH (a)<-[r]->(b) RETURN a", "MATCH (a)-[r]-(b) RETURN a", "MATCH (a)-[r]>(b) RETURN a",
		"RETURN n", "SET n.a = 1 RETURN n", "MATCH (a {b: 1, c}) RETURN a"} {
		if _, err := ngRun(t, &ngGraphData{}, text, nil); err == nil {
			t.Errorf("%q accepted", text)
		}
	}
}

// Each malformed query stops at a different parser step; the refusal carries
// its reason and nothing is evaluated.
func TestCypherParserRefusesMalformedQueriesAtEachStep(t *testing.T) {
	for text, reason := range map[string]string{
		"CREATE (n {s: '\\u00":                        "MALFORMED_QUERY",       // \u escape cut short by the end of the query
		"MATCH (n) SET 1 = 2":                         "MALFORMED_QUERY",       // SET without a variable
		"MATCH (n) SET n.( = 2":                       "MALFORMED_QUERY",       // SET without a property name
		"MATCH (n) SET n.a 2":                         "MALFORMED_QUERY",       // SET without =
		"MATCH (n) SET n.a = )":                       "MALFORMED_QUERY",       // SET without a value
		"MATCH (n) DELETE 1":                          "MALFORMED_QUERY",       // DELETE without a variable
		"MATCH (n)<-[r]- >(m) RETURN n":               "MALFORMED_QUERY",       // a relationship pointing both ways
		"MATCH (n)-[r]->m RETURN n":                   "MALFORMED_QUERY",       // a path ending without a node
		"MATCH n RETURN n":                            "MALFORMED_QUERY",       // a path starting without a node
		"MATCH (RETURN) RETURN 1":                     "MALFORMED_QUERY",       // a keyword as a node variable
		"MATCH (n:) RETURN n":                         "MALFORMED_QUERY",       // a label without a name
		"MATCH (n)-[RETURN]->(m) RETURN n":            "MALFORMED_QUERY",       // a keyword as a relationship variable
		"MATCH (n)-[:1]->(m) RETURN n":                "MALFORMED_QUERY",       // a relationship type without a name
		"CREATE (n {1: 2})":                           "MALFORMED_QUERY",       // a property map key that is not a name
		"MATCH (n) WHERE n.a = 1 OR RETURN n":         "MALFORMED_QUERY",       // OR without a right side
		"MATCH (n) WHERE n.a = 1 AND RETURN n":        "MALFORMED_QUERY",       // AND without a right side
		"MATCH (n) WHERE NOT RETURN n":                "MALFORMED_QUERY",       // NOT without an operand
		"MATCH (n) WHERE (RETURN) RETURN n":           "MALFORMED_QUERY",       // parentheses without a condition
		"MATCH (n) WHERE ) RETURN n":                  "MALFORMED_QUERY",       // a condition without a left operand
		"MATCH (n) WHERE n.a = ) RETURN n":            "MALFORMED_QUERY",       // a comparison without a right operand
		"MATCH (n) WHERE n.) = 1 RETURN n":            "MALFORMED_QUERY",       // a property access without a name
		"MATCH (n) RETURN count n":                    "MALFORMED_QUERY",       // count without (
		"MATCH (n) RETURN count())":                   "MALFORMED_QUERY",       // count without an argument
		"MATCH (n) RETURN n ORDER BY )":               "MALFORMED_QUERY",       // ORDER BY without a column
		"MATCH (a)-[r]->(b), (r) RETURN a":            "MALFORMED_QUERY",       // a relationship variable reused as a node
		"MATCH (a)-[r]->(b) CREATE (r)":               "MALFORMED_QUERY",       // a relationship variable created as a node
		"MATCH (a)-[r]->(b) CREATE (a)-[:T]->(r)":     "MALFORMED_QUERY",       // the same, at the end of a created path
		"MATCH (n) CREATE (n)-[n:T]->(:A) RETURN n":   "MALFORMED_QUERY",       // a node variable reused as a created relationship
		"CREATE (a:X)-[r:T]->(b:Y), (c:Z)-[r:T]->(a)": "MALFORMED_QUERY",       // a created relationship variable reused
		"MATCH (n) RETURN n ORDER BY n.a":             "UNSUPPORTED_OPERATION", // ORDER BY on a column that is not returned
		"MATCH (n) RETURN n LIMIT -1":                 "UNSUPPORTED_OPERATION", // LIMIT below zero
		"MATCH (n)-[r:T|U]->(m) RETURN n":             "UNSUPPORTED_OPERATION", // | is not a token of the subset
		"MATCH (n)-[r:T:U]->(m) RETURN n":             "UNSUPPORTED_OPERATION",
		"MATCH (n)-[*]->(m) RETURN n":                 "UNSUPPORTED_OPERATION",
		"MATCH (n) WHERE size(n) = 1 RETURN n":        "UNSUPPORTED_OPERATION",
		"MATCH (n) RETURN count(1)":                   "UNSUPPORTED_OPERATION",
	} {
		_, err := ngRun(t, &ngGraphData{}, text, nil)
		if got := ngReason(err); got != reason {
			t.Errorf("%q: reason %q (%v), want %s", text, got, err, reason)
		}
	}
	// An empty property map is valid and stores nothing for the node.
	data := &ngGraphData{}
	rows, err := ngRun(t, data, "CREATE (n:A {}) RETURN n", nil)
	if err != nil || len(rows) != 1 {
		t.Fatalf("empty map: %v %v", rows, err)
	}
}
