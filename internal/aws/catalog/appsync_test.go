package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

const appSyncShop = `schema { query: Query mutation: Mutation }
"""An order."""
type Order @aws_iam { id: ID! total: Float items: [Item!]! when: AWSDateTime state: State }
type Item { sku: String! }
enum State { OPEN CLOSED }
input NewOrder { total: Float = 1.5, tags: [String] = ["a", "b"] }
type Query { a: Order b: Order c: Order d: Order e: Order f: Order g: Order order(id: ID!): Order }
type Mutation { create(input: NewOrder!): Order }
`

type appSyncLab struct{ *harness }

func newAppSyncLab(t *testing.T) *appSyncLab { return &appSyncLab{newHarness(t, appSync)} }

func (l *appSyncLab) in(region, method, path string, input any) reply {
	l.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "appsync", region)
	return l.do(req)
}

func (l *appSyncLab) call(method, path string, input any) reply {
	l.t.Helper()
	return l.in("us-east-1", method, path, input)
}

func (l *appSyncLab) api(name string) string {
	l.t.Helper()
	r := l.call("POST", "/v1/apis", map[string]any{"name": name, "authenticationType": "API_KEY"})
	expect(l.t, r, 200, "")
	return r.body["graphqlApi"].(map[string]any)["apiId"].(string)
}

func (l *appSyncLab) schema(id, definition string) reply {
	l.t.Helper()
	return l.call("POST", "/v1/apis/"+id+"/schemacreation", map[string]any{"definition": base64.StdEncoding.EncodeToString([]byte(definition))})
}

// shop creates an API with the shop schema and a NONE data source.
func (l *appSyncLab) shop() string {
	l.t.Helper()
	id := l.api("shop")
	if r := l.schema(id, appSyncShop); r.status != 200 || r.body["status"] != "SUCCESS" {
		l.t.Fatalf("schema: %d %s", r.status, r.raw)
	}
	expect(l.t, l.call("POST", "/v1/apis/"+id+"/datasources", map[string]any{"name": "none", "type": "NONE"}), 200, "")
	return id
}

func appSyncVTL(extra map[string]any) map[string]any {
	in := map[string]any{"fieldName": "order", "dataSourceName": "none",
		"requestMappingTemplate": "{\n  \"version\": \"2018-05-29\",\n  \"payload\": $util.toJson($context.arguments)\n}", "responseMappingTemplate": "$util.toJson($context.result)"}
	for k, v := range extra {
		if v == nil {
			delete(in, k)
		} else {
			in[k] = v
		}
	}
	return in
}

// appSyncDump is every stored row of the service, for no-side-effect checks.
func appSyncDump(t *testing.T, db *sql.DB) string {
	t.Helper()
	var out strings.Builder
	for _, query := range []string{
		"SELECT arn || ' ' || document || ' ' || tags || ' ' || generation FROM aws_catalog_resources ORDER BY seq",
		"SELECT api || ' ' || coalesce(hex(definition),'-') || ' ' || status || ' ' || details FROM aws_appsync_schemas ORDER BY api",
		"SELECT seq || ' ' || api || ' ' || type_name || ' ' || field_name || ' ' || data_source || ' ' || document FROM aws_appsync_resolvers ORDER BY seq",
	} {
		rows, err := db.Query(query)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			out.WriteString(line + "\n")
		}
		rows.Close()
	}
	return out.String()
}

func TestAppSyncSchemaAndResolverWorkflowOverTheWire(t *testing.T) {
	l := newAppSyncLab(t)
	id := l.api("shop")
	base := "/v1/apis/" + id
	status := l.call("GET", base+"/schemacreation", nil)
	expect(t, status, 200, "")
	if status.raw != `{"status":"NOT_APPLICABLE"}` {
		t.Fatal(status.raw)
	}
	expect(t, l.call("GET", base+"/schema?format=SDL", nil), 404, "NotFoundException")
	started := l.schema(id, appSyncShop)
	expect(t, started, 200, "")
	if started.raw != `{"status":"SUCCESS"}` {
		t.Fatal(started.raw)
	}
	status = l.call("GET", base+"/schemacreation", nil)
	if status.body["status"] != "SUCCESS" || status.body["details"] != "The schema was stored with 6 types." {
		t.Fatal(status.raw)
	}
	// schema is the response payload: the body is the uploaded document itself.
	got := l.call("GET", base+"/schema?format=SDL&includeDirectives=true", nil)
	expect(t, got, 200, "")
	if got.raw != appSyncShop {
		t.Fatal(got.raw)
	}
	expect(t, l.call("POST", base+"/datasources", map[string]any{"name": "none", "type": "NONE"}), 200, "")
	created := l.call("POST", base+"/types/Query/resolvers", appSyncVTL(map[string]any{"maxBatchSize": 0, "metricsConfig": "ENABLED",
		"cachingConfig": map[string]any{"ttl": 60, "cachingKeys": []any{"$context.arguments.id"}},
		"syncConfig":    map[string]any{"conflictDetection": "VERSION", "conflictHandler": "LAMBDA", "lambdaConflictHandlerConfig": map[string]any{"lambdaConflictHandlerArn": "arn:aws:lambda:us-east-1:000000000000:function:f"}}}))
	expect(t, created, 200, "")
	resolver := created.body["resolver"].(map[string]any)
	want := map[string]any{"typeName": "Query", "fieldName": "order", "dataSourceName": "none", "kind": "UNIT", "metricsConfig": "ENABLED",
		"resolverArn":            "arn:aws:appsync:us-east-1:000000000000:apis/" + id + "/types/Query/resolvers/order",
		"requestMappingTemplate": "{\n  \"version\": \"2018-05-29\",\n  \"payload\": $util.toJson($context.arguments)\n}", "responseMappingTemplate": "$util.toJson($context.result)"}
	for k, v := range want {
		if resolver[k] != v {
			t.Fatalf("%s = %v, want %v", k, resolver[k], v)
		}
	}
	for _, part := range []string{`"maxBatchSize":0,`, `"cachingConfig":{"cachingKeys":["$context.arguments.id"],"ttl":60}`,
		`"syncConfig":{"conflictDetection":"VERSION","conflictHandler":"LAMBDA","lambdaConflictHandlerConfig":{"lambdaConflictHandlerArn":"arn:aws:lambda:us-east-1:000000000000:function:f"}}`} {
		if !strings.Contains(created.raw, part) {
			t.Fatalf("missing %s in %s", part, created.raw)
		}
	}
	read := l.call("GET", base+"/types/Query/resolvers/order", nil)
	expect(t, read, 200, "")
	if read.raw != created.raw {
		t.Fatalf("read differs from create:\n%s\n%s", read.raw, created.raw)
	}
	// UpdateResolver replaces the resolver: members left out are removed.
	updated := l.call("POST", base+"/types/Query/resolvers/order", map[string]any{"dataSourceName": "none", "code": "export function request(ctx) { return {}; }\nexport function response(ctx) { return ctx.result; }",
		"runtime": map[string]any{"name": "APPSYNC_JS", "runtimeVersion": "1.0.0"}})
	expect(t, updated, 200, "")
	resolver = updated.body["resolver"].(map[string]any)
	for _, gone := range []string{"requestMappingTemplate", "responseMappingTemplate", "cachingConfig", "syncConfig", "maxBatchSize", "metricsConfig"} {
		if _, ok := resolver[gone]; ok {
			t.Fatalf("%s survived the replacement: %s", gone, updated.raw)
		}
	}
	if resolver["kind"] != "UNIT" || fmt.Sprint(resolver["runtime"]) != "map[name:APPSYNC_JS runtimeVersion:1.0.0]" || !strings.HasPrefix(resolver["code"].(string), "export function request") {
		t.Fatal(updated.raw)
	}
	listed := l.call("GET", base+"/types/Query/resolvers", nil)
	if items := listed.body["resolvers"].([]any); len(items) != 1 || items[0].(map[string]any)["fieldName"] != "order" || listed.body["nextToken"] != nil {
		t.Fatal(listed.raw)
	}
	if other := l.call("GET", base+"/types/Mutation/resolvers", nil); other.raw != `{"resolvers":[]}` {
		t.Fatal(other.raw)
	}
	deleted := l.call("DELETE", base+"/types/Query/resolvers/order", nil)
	expect(t, deleted, 200, "")
	if deleted.raw != "{}" {
		t.Fatal(deleted.raw)
	}
	expect(t, l.call("GET", base+"/types/Query/resolvers/order", nil), 404, "NotFoundException")
	expect(t, l.call("DELETE", base+"/types/Query/resolvers/order", nil), 404, "NotFoundException")
	expect(t, l.call("POST", base+"/types/Query/resolvers/order", appSyncVTL(map[string]any{"fieldName": nil})), 404, "NotFoundException")
	expect(t, l.call("DELETE", base+"/datasources/none", nil), 200, "")
}

func TestAppSyncSchemaLanguageRules(t *testing.T) {
	deepType := "type Query { a: " + strings.Repeat("[", 33) + "Int" + strings.Repeat("]", 33) + " }"
	deepValue := "type Query { a(x: Int = " + strings.Repeat("[", 34) + strings.Repeat("]", 34) + "): Int }"
	accepted := []string{
		"type Query { a: String }",
		"\xef\xbb\xbf# comment\ntype Query { a: String, b: Int }\r\n",
		`"desc" interface Node { id: ID! }
"""multi
line \""" x"""
type A implements Node & Other @key(fields: ["id"], n: 1, f: -1.5e3, g: 0.5, h: 2E+1, o: {a: true, b: null, c: ENUM}) { id: ID! "d" x(a: Int = 1, b: In): [[String!]!] }
interface Other { id: ID! }
type B implements & Node { id: ID! }
union U = | A | B
union V @d = A
enum E { "v" X @deprecated(reason: "no") Y }
input In { a: E = X b: [In!] }
directive @key(fields: [String!]!, n: Int, f: Float, g: Float, h: Float, o: In) repeatable on OBJECT | FIELD_DEFINITION
directive @k2 on | OBJECT
type Query { u: U n: Node e: E a: A t: AWSTimestamp j: AWSJSON }
type Subscription { s: A }`,
		"schema @d { query: Q } type Q { a: Int }",
		`type Query { a(x: String = "q\"\\\/\b\f\n\r\t\u00e9\u00AF"): Int }`,
		"type Query { a: Int }\ntype Mutation { b: Int }",
	}
	for _, document := range accepted {
		if _, err := parseSDL([]byte(document)); err != nil {
			t.Errorf("%q was refused: %v", document, err)
		}
	}
	refused := []struct{ document, want string }{
		{"", "line 1: the document holds no type system definition"},
		{" # only a comment\n", "holds no type system definition"},
		{"\xff", "line 1: the document is not valid UTF-8"},
		{"type Query { a: String", `expected a field name but found "end of document"`},
		{"type Query { a String }", `expected ":" but found "String"`},
		{"query { a }", `expected a type system definition but found "query"`},
		{"{ a }", `expected a type system definition but found "{"`},
		{"scalar Date type Query { a: Date }", "scalar Date: AWS AppSync does not support user-defined scalars"},
		{"type AWSThing { a: Int } type Query { a: Int }", "object type AWSThing: AWS cannot be used as a prefix for custom object types"},
		{"extend type Query { b: Int }", "type system extensions are not applied by the simulator"},
		{"type Query { a: Missing }", "type Missing is not defined"},
		{"type Query { a: [Missing!]! }", "type Missing is not defined"},
		{"type Query { a: In } input In { x: Int }", "input type In cannot be the type of an output field"},
		{"type Query { a(x: Query): Int }", "Query is not an input type"},
		{"input In { x: Query } type Query { a: Int }", "Query is not an input type"},
		{"union U = Query input In { x: U } type Query { a: Int }", "U is not an input type"},
		{"type Query { a: Int } type Query { b: Int }", "type Query is defined more than once"},
		{"enum String { A } type Query { a: Int }", "String is a built-in scalar and cannot be defined"},
		{"type Query { a: Int a: Int }", "type Query repeats the field a"},
		{"type Query { a(x: Int, x: Int): Int }", "field Query.a repeats x"},
		{"input In { x: Int x: Int } type Query { a: Int }", "input type In repeats x"},
		{"enum E { A A } type Query { a: Int }", "enum E repeats the value A"},
		{"enum E { true } type Query { a: Int }", "true cannot be an enum value"},
		{"enum E { false } type Query { a: Int }", "false cannot be an enum value"},
		{"enum E { null } type Query { a: Int }", "null cannot be an enum value"},
		{"enum E type Query { a: Int }", `expected "{" but found "type"`},
		{"type Query { __a: Int }", "the name __a is reserved"},
		{"type __Q { a: Int } type Query { a: Int }", "the name __Q is reserved"},
		{"type Query { a(__x: Int): Int }", "the name __x is reserved"},
		{"type Query", "type Query must define one or more fields"},
		{"type Query {}", `expected a field name but found "}"`},
		{"input In type Query { a: Int }", "input type In must define one or more fields"},
		{"union U type Query { a: Int }", "union U must include one or more member types"},
		{"union U = Query | Query type Query { a: Int }", "union U repeats the member Query"},
		{"union U = E enum E { A } type Query { a: Int }", "union U includes E, which is not a defined object type"},
		{"union U = Nope type Query { a: Int }", "union U includes Nope, which is not a defined object type"},
		{"type A implements Query { a: Int } type Query { a: Int }", "type A implements Query, which is not a defined interface"},
		{"type A implements Nope { a: Int } type Query { a: Int }", "type A implements Nope, which is not a defined interface"},
		{"type A { a: Int }", "line 1: the schema needs a query root operation type"},
		{"interface Query { a: Int }", "the query root operation type Query is not a defined object type"},
		{"schema { query: Missing } type Query { a: Int }", "the query root operation type Missing is not a defined object type"},
		{"schema { query: Query mutation: Query } type Query { a: Int }", "type Query cannot be both the query and the mutation root operation type"},
		{"schema { query: Query } schema { query: Query } type Query { a: Int }", "the document has more than one schema definition"},
		{"schema { query: Query query: Query } type Query { a: Int }", "the schema definition repeats query"},
		{"schema { fetch: Query } type Query { a: Int }", "fetch is not a root operation type"},
		{"schema { mutation: M } type M { a: Int } type Query { a: Int }", "the schema needs a query root operation type"},
		{"schema { query: 1 } type Query { a: Int }", `expected a type name but found "1"`},
		{"directive @a on NOWHERE type Query { a: Int }", "NOWHERE is not a directive location"},
		{"directive @a on OBJECT directive @a on OBJECT type Query { a: Int }", "directive @a is defined more than once"},
		{"directive @a OBJECT type Query { a: Int }", `expected "on" but found "OBJECT"`},
		{"directive a on OBJECT type Query { a: Int }", `expected "@" but found "a"`},
		{"type Query { a(x: Int = $v): Int }", `expected a constant value but found "$"`},
		{"type Query @d(a: 1, a: 2) { a: Int }", "the directive repeats the argument a"},
		{"type Query { a(x: In = {a: 1, a: 2}): Int } input In { a: Int }", "the object value repeats the field a"},
		{"type Query { a: Int } %", `unexpected character '%'`},
		{"type Query { a: Int } ...", `expected a type system definition but found "..."`},
		{"type Query { a: Int } ..", `unexpected character '.'`},
		{"type Query { a: Int } é", `unexpected character 'é'`},
		{"# a\x01\ntype Query { a: Int }", "a control character is not allowed in a comment"},
		{"type Query { a(x: Int = 01): Int }", "a number must not have a leading zero"},
		{"type Query { a(x: Float = 1.): Int }", "a fraction needs a digit"},
		{"type Query { a(x: Float = 1e): Int }", "an exponent needs a digit"},
		{"type Query { a(x: Int = -): Int }", "a number needs a digit"},
		{"type Query { a(x: Int = 1a): Int }", "a number must not be followed by a name or a dot"},
		{"type Query { a(x: Float = 1.5.2): Int }", "a number must not be followed by a name or a dot"},
		{`type Query { a(x: String = "abc`, "the string is not terminated"},
		{`type Query { a(x: String = "abc\`, "the string is not terminated"},
		{"type Query { a(x: String = \"a\nb\"): Int }", "a string must end on the line it starts on"},
		{`type Query { a(x: String = "\q"): Int }`, "unknown string escape"},
		{`type Query { a(x: String = "\u12g4"): Int }`, `\u needs four hexadecimal digits`},
		{`type Query { a(x: String = "\u12`, `\u needs four hexadecimal digits`},
		{`"""abc`, "the block string is not terminated"},
		{"\"\"\"a\x00b\"\"\" type Query { a: Int }", "a control character is not allowed in a block string"},
		{deepType, "list types nest deeper than 32"},
		{deepValue, "values nest deeper than 32"},
		{"type Query " + strings.Repeat("@d ", 49997) + "{ a: Int }", "the document has more than 100000 tokens"},
		{"type Query {\n a: Int\n b: Missing\n}", "line 3: type Missing is not defined"},
		{"\"\"\"\na\n\"\"\"\ntype Query {\r\n a: Missing }", "line 5: type Missing is not defined"},
		{"\"\"\"\r\na\ra\"\"\"\ntype Query { a: Missing }", "line 4: type Missing is not defined"},
		{"type Query {\r a: Missing }", "line 2: type Missing is not defined"},
	}
	for _, c := range refused {
		_, err := parseSDL([]byte(c.document))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			shown := c.document
			if len(shown) > 80 {
				shown = shown[:80]
			}
			t.Errorf("%q: got %v, want %q", shown, err, c.want)
		}
	}
	// The bounds themselves are accepted: 32 levels and 100000 tokens.
	for _, document := range []string{
		"type Query { a: " + strings.Repeat("[", 32) + "Int" + strings.Repeat("]", 32) + " }",
		"type Query { a(x: Int = " + strings.Repeat("[", 33) + strings.Repeat("]", 33) + "): Int }",
		"type Query " + strings.Repeat("@d ", 49996) + "{ a: Int! }",
	} {
		if _, err := parseSDL([]byte(document)); err != nil {
			t.Errorf("a document at the bound was refused: %v", err)
		}
	}
	schema, err := parseSDL([]byte(appSyncShop))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		typeName, field  string
		typeFound, found bool
	}{{"Query", "order", true, true}, {"Query", "nope", true, false}, {"Mutation", "create", true, true}, {"Order", "id", true, true},
		{"State", "OPEN", false, false}, {"NewOrder", "total", false, false}, {"Missing", "a", false, false}} {
		if typeFound, found := schema.hasField(c.typeName, c.field); typeFound != c.typeFound || found != c.found {
			t.Errorf("%s.%s: %v %v", c.typeName, c.field, typeFound, found)
		}
	}
}

func TestAppSyncFailedSchemaKeepsTheAcceptedDefinitionAndResolvers(t *testing.T) {
	l := newAppSyncLab(t)
	id := l.shop()
	base := "/v1/apis/" + id
	expect(t, l.call("POST", base+"/types/Query/resolvers", appSyncVTL(nil)), 200, "")
	failed := l.schema(id, "type Query {\n a: Missing }")
	expect(t, failed, 200, "")
	if failed.raw != `{"status":"FAILED"}` {
		t.Fatal(failed.raw)
	}
	status := l.call("GET", base+"/schemacreation", nil)
	if status.body["status"] != "FAILED" || status.body["details"] != "Failed to parse the schema document: line 2: type Missing is not defined" {
		t.Fatal(status.raw)
	}
	if got := l.call("GET", base+"/schema?format=SDL", nil); got.raw != appSyncShop {
		t.Fatal(got.raw)
	}
	// A valid schema that drops a field with a resolver fails too, and nothing else changes.
	before := appSyncDump(t, l.db)
	dropped := l.schema(id, "type Query { other: String }")
	if dropped.body["status"] != "FAILED" {
		t.Fatal(dropped.raw)
	}
	status = l.call("GET", base+"/schemacreation", nil)
	if status.body["details"] != "The schema does not define the field Query.order, which has a resolver. Delete the resolver first." {
		t.Fatal(status.raw)
	}
	if after := appSyncDump(t, l.db); strings.ReplaceAll(after, "The schema does not define the field Query.order, which has a resolver. Delete the resolver first.", "Failed to parse the schema document: line 2: type Missing is not defined") != before {
		t.Fatalf("a failed schema changed more than its status:\n%s\n%s", before, after)
	}
	expect(t, l.call("GET", base+"/types/Query/resolvers/order", nil), 200, "")
	// A field that only moved to a non-object type is dropped as well.
	if moved := l.schema(id, "interface Query2 { order: String } type Query { other: String }"); moved.body["status"] != "FAILED" {
		t.Fatal(moved.raw)
	}
	expect(t, l.call("DELETE", base+"/types/Query/resolvers/order", nil), 200, "")
	if replaced := l.schema(id, "type Query { other: String }"); replaced.body["status"] != "SUCCESS" {
		t.Fatal(replaced.raw)
	}
	if got := l.call("GET", base+"/schema?format=SDL", nil); got.raw != "type Query { other: String }" {
		t.Fatal(got.raw)
	}
	expect(t, l.call("POST", base+"/types/Query/resolvers", appSyncVTL(nil)), 404, "NotFoundException")
	// A first attempt that fails leaves the API without a schema.
	fresh := l.api("fresh")
	if r := l.schema(fresh, "nonsense"); r.body["status"] != "FAILED" {
		t.Fatal(r.raw)
	}
	expect(t, l.call("GET", "/v1/apis/"+fresh+"/schema?format=SDL", nil), 404, "NotFoundException")
	expect(t, l.call("POST", "/v1/apis/"+fresh+"/datasources", map[string]any{"name": "none", "type": "NONE"}), 200, "")
	expect(t, l.call("POST", "/v1/apis/"+fresh+"/types/Query/resolvers", appSyncVTL(nil)), 404, "NotFoundException")
}

func TestAppSyncRefusalsChangeNothing(t *testing.T) {
	l := newAppSyncLab(t)
	id := l.shop()
	base := "/v1/apis/" + id
	expect(t, l.call("POST", base+"/datasources", map[string]any{"name": "fn", "type": "AWS_LAMBDA", "lambdaConfig": map[string]any{"lambdaFunctionArn": "arn:aws:lambda:us-east-1:000000000000:function:f"}}), 200, "")
	expect(t, l.call("POST", base+"/types/Mutation/resolvers", appSyncVTL(map[string]any{"fieldName": "create"})), 200, "")
	event := l.call("POST", "/v2/apis", map[string]any{"name": "events"})
	expect(t, event, 200, "")
	eventID := event.body["api"].(map[string]any)["apiId"].(string)
	merged := l.call("POST", "/v1/apis", map[string]any{"name": "merged", "authenticationType": "AWS_IAM", "apiType": "MERGED", "mergedApiExecutionRoleArn": "arn:aws:iam::000000000000:role/m"})
	expect(t, merged, 200, "")
	mergedID := merged.body["graphqlApi"].(map[string]any)["apiId"].(string)
	keys := make([]any, 26)
	for i := range keys {
		keys[i] = fmt.Sprintf("$context.arguments.k%d", i)
	}
	js := map[string]any{"name": "APPSYNC_JS", "runtimeVersion": "1.0.0"}
	resolvers := base + "/types/Query/resolvers"
	cases := []struct {
		name, method, path string
		input              any
		status             int
		code, message      string
	}{
		{"pipeline kind", "POST", resolvers, appSyncVTL(map[string]any{"kind": "PIPELINE"}), 400, "BadRequestException", "Pipeline resolvers run functions"},
		{"pipeline config", "POST", resolvers, appSyncVTL(map[string]any{"pipelineConfig": map[string]any{"functions": []any{"f"}}}), 400, "BadRequestException", "Pipeline resolvers run functions"},
		{"no data source", "POST", resolvers, appSyncVTL(map[string]any{"dataSourceName": nil}), 400, "BadRequestException", "A UNIT resolver needs dataSourceName."},
		{"code without runtime", "POST", resolvers, appSyncVTL(map[string]any{"code": "x"}), 400, "BadRequestException", "code and runtime must be specified together."},
		{"runtime without code", "POST", resolvers, appSyncVTL(map[string]any{"runtime": js}), 400, "BadRequestException", "code and runtime must be specified together."},
		{"runtime version", "POST", resolvers, appSyncVTL(map[string]any{"code": "x", "runtime": map[string]any{"name": "APPSYNC_JS", "runtimeVersion": "2.0.0"}}), 400, "BadRequestException", "The only allowed runtimeVersion is 1.0.0."},
		{"runtime name", "POST", resolvers, appSyncVTL(map[string]any{"code": "x", "runtime": map[string]any{"name": "NODE", "runtimeVersion": "1.0.0"}}), 400, "BadRequestException", "must be one of APPSYNC_JS"},
		{"ttl zero", "POST", resolvers, appSyncVTL(map[string]any{"cachingConfig": map[string]any{"ttl": 0}}), 400, "BadRequestException", "cachingConfig.ttl must be 1 to 3600 seconds."},
		{"ttl above an hour", "POST", resolvers, appSyncVTL(map[string]any{"cachingConfig": map[string]any{"ttl": 3601}}), 400, "BadRequestException", "cachingConfig.ttl must be 1 to 3600 seconds."},
		{"too many caching keys", "POST", resolvers, appSyncVTL(map[string]any{"cachingConfig": map[string]any{"ttl": 1, "cachingKeys": keys}}), 400, "BadRequestException", "at most 25 caching keys"},
		{"caching key of another map", "POST", resolvers, appSyncVTL(map[string]any{"cachingConfig": map[string]any{"ttl": 1, "cachingKeys": []any{"$context.stash.a"}}}), 400, "BadRequestException", "is not an entry of $context.arguments"},
		{"caching key that is only the map", "POST", resolvers, appSyncVTL(map[string]any{"cachingConfig": map[string]any{"ttl": 1, "cachingKeys": []any{"$context.identity."}}}), 400, "BadRequestException", "is not an entry of"},
		{"caching key with NUL", "POST", resolvers, appSyncVTL(map[string]any{"cachingConfig": map[string]any{"ttl": 1, "cachingKeys": []any{"$context.source.a\x00"}}}), 400, "BadRequestException", "is not an entry of"},
		{"NUL in request template", "POST", resolvers, appSyncVTL(map[string]any{"requestMappingTemplate": "a\x00b"}), 400, "BadRequestException", "requestMappingTemplate must not contain the character U+0000."},
		{"NUL in response template", "POST", resolvers, appSyncVTL(map[string]any{"responseMappingTemplate": "\x00"}), 400, "BadRequestException", "responseMappingTemplate must not contain"},
		{"NUL in code", "POST", resolvers, appSyncVTL(map[string]any{"code": "a\x00", "runtime": js}), 400, "BadRequestException", "code must not contain"},
		{"batch size above the model", "POST", resolvers, appSyncVTL(map[string]any{"maxBatchSize": 2001}), 400, "BadRequestException", "maxBatchSize"},
		{"code above the model", "POST", resolvers, appSyncVTL(map[string]any{"code": strings.Repeat("a", 32769), "runtime": js}), 400, "BadRequestException", "code"},
		{"unknown member", "POST", resolvers, appSyncVTL(map[string]any{"surprise": true}), 400, "BadRequestException", "surprise"},
		{"missing type", "POST", base + "/types/Nope/resolvers", appSyncVTL(nil), 404, "NotFoundException", "The schema of the GraphQL API has no object type named Nope."},
		{"enum is not an object type", "POST", base + "/types/State/resolvers", appSyncVTL(map[string]any{"fieldName": "OPEN"}), 404, "NotFoundException", "no object type named State"},
		{"input is not an object type", "POST", base + "/types/NewOrder/resolvers", appSyncVTL(map[string]any{"fieldName": "total"}), 404, "NotFoundException", "no object type named NewOrder"},
		{"missing field", "POST", resolvers, appSyncVTL(map[string]any{"fieldName": "nope"}), 404, "NotFoundException", "No field named nope was found on type Query."},
		{"missing data source", "POST", resolvers, appSyncVTL(map[string]any{"dataSourceName": "nope"}), 404, "NotFoundException", "Data source nope was not found."},
		{"no request template on NONE", "POST", resolvers, appSyncVTL(map[string]any{"requestMappingTemplate": nil}), 400, "BadRequestException", "A VTL resolver on a NONE data source needs requestMappingTemplate and responseMappingTemplate."},
		{"no response template on NONE", "POST", resolvers, appSyncVTL(map[string]any{"responseMappingTemplate": nil}), 400, "BadRequestException", "A VTL resolver on a NONE data source needs"},
		{"second resolver on a field", "POST", base + "/types/Mutation/resolvers", appSyncVTL(map[string]any{"fieldName": "create"}), 400, "BadRequestException", "Only one resolver is allowed per field."},
		{"update of a missing resolver", "POST", resolvers + "/order", appSyncVTL(map[string]any{"fieldName": nil}), 404, "NotFoundException", "Resolver Query.order was not found."},
		{"update with a missing data source", "POST", base + "/types/Mutation/resolvers/create", appSyncVTL(map[string]any{"fieldName": nil, "dataSourceName": "nope"}), 404, "NotFoundException", "Data source nope was not found."},
		{"update without templates", "POST", base + "/types/Mutation/resolvers/create", map[string]any{"dataSourceName": "none"}, 400, "BadRequestException", "needs requestMappingTemplate"},
		{"update to a pipeline", "POST", base + "/types/Mutation/resolvers/create", appSyncVTL(map[string]any{"fieldName": nil, "kind": "PIPELINE"}), 400, "BadRequestException", "Pipeline resolvers"},
		{"unknown API", "POST", "/v1/apis/nope/types/Query/resolvers", appSyncVTL(nil), 404, "NotFoundException", "GraphQL API nope was not found."},
		{"API by name", "POST", "/v1/apis/shop/types/Query/resolvers", appSyncVTL(nil), 404, "NotFoundException", "GraphQL API shop was not found."},
		{"Event API", "POST", "/v1/apis/" + eventID + "/types/Query/resolvers", appSyncVTL(nil), 404, "NotFoundException", "was not found."},
		{"Event API schema", "POST", "/v1/apis/" + eventID + "/schemacreation", map[string]any{"definition": "dHlwZSBRdWVyeSB7IGE6IEludCB9"}, 404, "NotFoundException", "was not found."},
		{"Event API status", "GET", "/v1/apis/" + eventID + "/schemacreation", nil, 404, "NotFoundException", "was not found."},
		{"status by name", "GET", "/v1/apis/shop/schemacreation", nil, 404, "NotFoundException", "GraphQL API shop was not found."},
		{"schema by name", "GET", "/v1/apis/shop/schema?format=SDL", nil, 404, "NotFoundException", "GraphQL API shop was not found."},
		{"schema of a merged API", "POST", "/v1/apis/" + mergedID + "/schemacreation", map[string]any{"definition": "dHlwZSBRdWVyeSB7IGE6IEludCB9"}, 400, "BadRequestException", "The schema of a merged API comes from its source APIs"},
		{"resolver of a merged API", "POST", "/v1/apis/" + mergedID + "/types/Query/resolvers", appSyncVTL(nil), 404, "NotFoundException", "no object type named Query"},
		{"API read by name", "GET", "/v1/apis/shop", nil, 404, "NotFoundException", ""},
		{"API update by name", "POST", "/v1/apis/shop", map[string]any{"name": "shop", "authenticationType": "AWS_IAM"}, 404, "NotFoundException", ""},
		{"API delete by name", "DELETE", "/v1/apis/shop", nil, 404, "NotFoundException", ""},
		{"schema without definition", "POST", base + "/schemacreation", map[string]any{}, 400, "BadRequestException", "definition"},
		{"schema that is not base64", "POST", base + "/schemacreation", map[string]any{"definition": "***"}, 400, "BadRequestException", "base64"},
		{"JSON introspection", "GET", base + "/schema?format=JSON", nil, 400, "ValidationException", "The simulator returns the schema only in SDL format."},
		{"introspection without directives", "GET", base + "/schema?format=SDL&includeDirectives=false", nil, 400, "ValidationException", "cannot leave out its directives"},
		{"introspection without format", "GET", base + "/schema", nil, 400, "", "format"},
		{"get of a missing resolver", "GET", resolvers + "/order", nil, 404, "NotFoundException", "Resolver Query.order was not found."},
		{"get in a missing API", "GET", "/v1/apis/nope/types/Query/resolvers/order", nil, 404, "NotFoundException", "GraphQL API nope was not found."},
		{"list in a missing API", "GET", "/v1/apis/nope/types/Query/resolvers", nil, 404, "NotFoundException", "GraphQL API nope was not found."},
		{"delete of a missing resolver", "DELETE", resolvers + "/order", nil, 404, "NotFoundException", "Resolver Query.order was not found."},
		{"delete in a missing API", "DELETE", "/v1/apis/nope/types/Query/resolvers/order", nil, 404, "NotFoundException", "GraphQL API nope was not found."},
		{"type name outside the pattern", "GET", base + "/types/Qu%20ery/resolvers/order", nil, 400, "", "typeName"},
		{"delete of a data source in use", "DELETE", base + "/datasources/none", nil, 400, "BadRequestException", "Data source none is used by 1 resolver(s)."},
		{"data source update without its configuration", "POST", base + "/datasources/fn", map[string]any{"type": "AWS_LAMBDA"}, 400, "BadRequestException", "AWS_LAMBDA data sources need lambdaConfig."},
		{"data source update without type", "POST", base + "/datasources/fn", map[string]any{"description": "d"}, 400, "BadRequestException", "type"},
		{"update of a missing data source", "POST", base + "/datasources/nope", map[string]any{"type": "NONE"}, 404, "NotFoundException", ""},
	}
	before := appSyncDump(t, l.db)
	for _, c := range cases {
		r := l.call(c.method, c.path, c.input)
		if r.status != c.status || c.code != "" && r.code() != c.code || !strings.Contains(str(r.body["message"]), c.message) {
			t.Errorf("%s: got %d %s %s, want %d %s %q", c.name, r.status, r.code(), r.raw, c.status, c.code, c.message)
		}
		if after := appSyncDump(t, l.db); after != before {
			t.Fatalf("%s changed stored state:\n%s\n%s", c.name, before, after)
		}
	}
}

func TestAppSyncDataSourceRulesFollowTheResolversThatUseIt(t *testing.T) {
	l := newAppSyncLab(t)
	id := l.shop()
	base := "/v1/apis/" + id
	lambda := map[string]any{"type": "AWS_LAMBDA", "serviceRoleArn": "arn:aws:iam::000000000000:role/r", "description": "first",
		"lambdaConfig": map[string]any{"lambdaFunctionArn": "arn:aws:lambda:us-east-1:000000000000:function:f"}}
	create := map[string]any{"name": "fn"}
	for k, v := range lambda {
		create[k] = v
	}
	expect(t, l.call("POST", base+"/datasources", create), 200, "")
	// A Lambda data source needs no VTL templates (direct Lambda resolver).
	expect(t, l.call("POST", base+"/types/Query/resolvers", map[string]any{"fieldName": "a", "dataSourceName": "fn"}), 200, "")
	expect(t, l.call("POST", base+"/types/Query/resolvers", map[string]any{"fieldName": "b", "dataSourceName": "fn", "requestMappingTemplate": "{}"}), 200, "")
	before := appSyncDump(t, l.db)
	r := l.call("POST", base+"/datasources/fn", map[string]any{"type": "NONE"})
	expect(t, r, 400, "BadRequestException")
	if !strings.Contains(r.raw, "Resolver Query.a has no VTL request and response mapping templates, which a NONE data source requires.") {
		t.Fatal(r.raw)
	}
	if appSyncDump(t, l.db) != before {
		t.Fatal("a refused data source update changed stored state")
	}
	// The same type stays possible, and it replaces the data source: members left out are removed.
	updated := l.call("POST", base+"/datasources/fn", map[string]any{"type": "AWS_LAMBDA", "lambdaConfig": map[string]any{"lambdaFunctionArn": "arn:aws:lambda:us-east-1:000000000000:function:g"}})
	expect(t, updated, 200, "")
	source := updated.body["dataSource"].(map[string]any)
	if _, ok := source["description"]; ok || source["serviceRoleArn"] != nil || source["name"] != "fn" || !strings.HasSuffix(source["dataSourceArn"].(string), "/datasources/fn") ||
		source["lambdaConfig"].(map[string]any)["lambdaFunctionArn"] != "arn:aws:lambda:us-east-1:000000000000:function:g" {
		t.Fatal(updated.raw)
	}
	// With templates on every resolver the type can change, and the old configuration goes away.
	for _, field := range []string{"a", "b"} {
		expect(t, l.call("POST", base+"/types/Query/resolvers/"+field, map[string]any{"dataSourceName": "fn", "requestMappingTemplate": "{}", "responseMappingTemplate": "{}"}), 200, "")
	}
	changed := l.call("POST", base+"/datasources/fn", map[string]any{"type": "HTTP", "httpConfig": map[string]any{"endpoint": "https://example.com"}})
	expect(t, changed, 200, "")
	source = l.call("GET", base+"/datasources/fn", nil).body["dataSource"].(map[string]any)
	if source["type"] != "HTTP" || source["lambdaConfig"] != nil || source["httpConfig"].(map[string]any)["endpoint"] != "https://example.com" {
		t.Fatal(source)
	}
	// A resolver with code needs no templates on any data source type.
	expect(t, l.call("POST", base+"/types/Query/resolvers/a", map[string]any{"dataSourceName": "fn", "code": "export function request() {}", "runtime": map[string]any{"name": "APPSYNC_JS", "runtimeVersion": "1.0.0"}}), 200, "")
	expect(t, l.call("POST", base+"/datasources/fn", map[string]any{"type": "NONE"}), 200, "")
	// Moving a resolver to another data source releases the first one.
	expect(t, l.call("DELETE", base+"/datasources/fn", nil), 400, "BadRequestException")
	for _, field := range []string{"a", "b"} {
		expect(t, l.call("POST", base+"/types/Query/resolvers/"+field, appSyncVTL(map[string]any{"fieldName": nil})), 200, "")
	}
	expect(t, l.call("DELETE", base+"/datasources/fn", nil), 200, "")
	expect(t, l.call("DELETE", base+"/datasources/none", nil), 400, "BadRequestException")
	// A data source of another API with the same name is not counted.
	other := l.shop()
	expect(t, l.call("DELETE", "/v1/apis/"+other+"/datasources/none", nil), 200, "")
	// A damaged resolver row is reported by the update that reads it.
	inject(t, l.db, "UPDATE aws_appsync_resolvers SET document='[]'")
	expect(t, l.call("POST", base+"/datasources/none", map[string]any{"type": "NONE"}), 500, "")
}

func TestAppSyncResolverPaginationAndLimit(t *testing.T) {
	l := newAppSyncLab(t)
	id := l.shop()
	base := "/v1/apis/" + id
	fields := []string{"a", "b", "c", "d", "e", "f", "g"}
	for _, field := range fields {
		expect(t, l.call("POST", base+"/types/Query/resolvers", appSyncVTL(map[string]any{"fieldName": field})), 200, "")
	}
	expect(t, l.call("POST", base+"/types/Mutation/resolvers", appSyncVTL(map[string]any{"fieldName": "create"})), 200, "")
	var seen []string
	token, pages := "", 0
	for {
		path := base + "/types/Query/resolvers?maxResults=3"
		if token != "" {
			path += "&nextToken=" + token
		}
		page := l.call("GET", path, nil)
		expect(t, page, 200, "")
		for _, item := range page.body["resolvers"].([]any) {
			seen = append(seen, item.(map[string]any)["fieldName"].(string))
		}
		pages++
		if token = str(page.body["nextToken"]); token == "" {
			break
		}
		// A token belongs to its operation, Region, API and type.
		expect(t, l.call("GET", base+"/types/Mutation/resolvers?nextToken="+token, nil), 400, "BadRequestException")
		expect(t, l.in("ap-northeast-1", "GET", base+"/types/Query/resolvers?nextToken="+token, nil), 400, "BadRequestException")
	}
	if strings.Join(seen, "") != "abcdefg" || pages != 3 {
		t.Fatalf("paged %v in %d pages", seen, pages)
	}
	// Exactly a full page has no token; the default page is the model maximum of 25.
	if full := l.call("GET", base+"/types/Query/resolvers?maxResults=7", nil); len(full.body["resolvers"].([]any)) != 7 || full.body["nextToken"] != nil {
		t.Fatal(full.raw)
	}
	if all := l.call("GET", base+"/types/Query/resolvers", nil); len(all.body["resolvers"].([]any)) != 7 || all.body["nextToken"] != nil {
		t.Fatal(all.raw)
	}
	// The model's minimum is 0; 0 reads as the default page size.
	if zero := l.call("GET", base+"/types/Query/resolvers?maxResults=0", nil); zero.status != 200 || len(zero.body["resolvers"].([]any)) != 7 || zero.body["nextToken"] != nil {
		t.Fatal(zero.raw)
	}
	expect(t, l.call("GET", base+"/types/Query/resolvers?maxResults=26", nil), 400, "BadRequestException")
	expect(t, l.call("GET", base+"/types/Query/resolvers?nextToken=garbage", nil), 400, "BadRequestException")
	// The simulator's bound of 200 resolvers per API counts stored rows inside the write.
	var api string
	if err := l.db.QueryRow("SELECT arn FROM aws_catalog_resources WHERE id=?", id).Scan(&api); err != nil {
		t.Fatal(err)
	}
	for i := 8; i < appSyncMaxResolvers-1; i++ {
		inject(t, l.db, fmt.Sprintf(`INSERT INTO aws_appsync_resolvers(api,type_name,field_name,data_source,document) VALUES('%s','Filler','f%d','none','{"kind":"UNIT","dataSourceName":"none"}')`, api, i))
	}
	expect(t, l.call("POST", base+"/types/Query/resolvers", appSyncVTL(nil)), 200, "")
	expect(t, l.call("DELETE", base+"/types/Query/resolvers/order", nil), 200, "")
	expect(t, l.call("POST", base+"/types/Query/resolvers", appSyncVTL(nil)), 200, "")
	expect(t, l.call("DELETE", base+"/types/Query/resolvers/a", nil), 200, "")
	inject(t, l.db, fmt.Sprintf(`INSERT INTO aws_appsync_resolvers(api,type_name,field_name,data_source,document) VALUES('%s','Filler','last','none','{"kind":"UNIT","dataSourceName":"none"}')`, api))
	full := l.call("POST", base+"/types/Query/resolvers", appSyncVTL(map[string]any{"fieldName": "a"}))
	expect(t, full, 400, "BadRequestException")
	if zero := l.call("GET", base+"/types/Filler/resolvers?maxResults=0", nil); zero.status != 200 || len(zero.body["resolvers"].([]any)) != 25 || zero.body["nextToken"] == nil {
		t.Fatalf("maxResults 0 is not the default page of 25: %d %.200s", zero.status, zero.raw)
	}
	if !strings.Contains(full.raw, "The simulator stores at most 200 resolvers per GraphQL API.") {
		t.Fatal(full.raw)
	}
	// Another API is not counted.
	other := l.shop()
	expect(t, l.call("POST", "/v1/apis/"+other+"/types/Query/resolvers", appSyncVTL(nil)), 200, "")
}

func TestAppSyncAuthorizationPrecedesDisclosureAndMutation(t *testing.T) {
	l := newAppSyncLab(t)
	id := l.shop()
	base := "/v1/apis/" + id
	expect(t, l.call("POST", base+"/types/Mutation/resolvers", appSyncVTL(map[string]any{"fieldName": "create"})), 200, "")
	definition := map[string]any{"definition": base64.StdEncoding.EncodeToString([]byte("type Query { a: Int }"))}
	cases := []struct {
		action, method, path string
		input                any
	}{
		{"StartSchemaCreation", "POST", "/schemacreation", definition},
		{"GetSchemaCreationStatus", "GET", "/schemacreation", nil},
		{"GetIntrospectionSchema", "GET", "/schema?format=SDL", nil},
		{"CreateResolver", "POST", "/types/Query/resolvers", appSyncVTL(nil)},
		{"GetResolver", "GET", "/types/Mutation/resolvers/create", nil},
		{"ListResolvers", "GET", "/types/Mutation/resolvers", nil},
		{"UpdateResolver", "POST", "/types/Mutation/resolvers/create", appSyncVTL(map[string]any{"fieldName": nil})},
		{"DeleteResolver", "DELETE", "/types/Mutation/resolvers/create", nil},
	}
	before := appSyncDump(t, l.db)
	for _, c := range cases {
		// An explicit deny answers alike for an API that exists and one that does not.
		l.policy.deny["appsync:"+c.action] = true
		for _, target := range []string{base, "/v1/apis/missing"} {
			l.policy.calls = nil
			r := l.call(c.method, target+c.path, c.input)
			expect(t, r, 403, "AccessDeniedException")
			if r.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" || r.raw != `{"message":"IAM evaluation: explicit-deny"}` {
				t.Fatalf("%s: %v %s", c.action, r.header, r.raw)
			}
			// Exactly the one action of the service authorization reference, on "*".
			if len(l.policy.calls) != 1 || l.policy.calls[0] != "simulator-admin appsync:"+c.action+" *" {
				t.Fatalf("%s authorized %v", c.action, l.policy.calls)
			}
		}
		if after := appSyncDump(t, l.db); after != before {
			t.Fatalf("a denied %s changed stored state", c.action)
		}
		delete(l.policy.deny, "appsync:"+c.action)
	}
	// A deny of another action does not reach these operations, and an allowed
	// call authorizes exactly one action.
	l.policy.deny["appsync:GetResolver"] = true
	for _, c := range cases {
		if c.action == "GetResolver" {
			continue
		}
		l.policy.calls = nil
		r := l.call(c.method, base+c.path, c.input)
		if r.status != 200 && !(c.action == "CreateResolver" && r.status == 404) {
			t.Fatalf("%s: %d %s", c.action, r.status, r.raw)
		}
		if r.header.Get("X-Simulator-IAM-Decision") != "allowed" || len(l.policy.calls) != 1 || l.policy.calls[0] != "simulator-admin appsync:"+c.action+" *" {
			t.Fatalf("%s authorized %v", c.action, l.policy.calls)
		}
	}
	// A policy that grants nothing is an implicit deny.
	cfg := l.engine.cfg
	cfg.Authorize = func(context.Context, string, string, string) (string, error) { return "implicitDeny", nil }
	silent, err := New(l.db, cfg, []*Service{appSync})
	if err != nil {
		t.Fatal(err)
	}
	l.engine = silent
	before = appSyncDump(t, l.db)
	for _, c := range cases {
		r := l.call(c.method, base+c.path, c.input)
		expect(t, r, 403, "AccessDeniedException")
		if r.header.Get("X-Simulator-IAM-Decision") != "implicitDeny" {
			t.Fatalf("%s: %v", c.action, r.header)
		}
	}
	if appSyncDump(t, l.db) != before {
		t.Fatal("an implicit deny changed stored state")
	}
	// Input the request alone refuses is refused before the authorizer runs.
	expect(t, l.call("POST", base+"/types/Query/resolvers", appSyncVTL(map[string]any{"kind": "PIPELINE"})), 400, "BadRequestException")
	// The data source operations added here keep the catalog's generic authorization.
	l.engine.cfg.Authorize = l.policy.authorize
	l.policy.deny = map[string]bool{"appsync:UpdateDataSource": true}
	expect(t, l.call("POST", base+"/datasources/none", map[string]any{"type": "NONE"}), 403, "AccessDeniedException")
	l.policy.deny = map[string]bool{"appsync:DeleteDataSource": true}
	expect(t, l.call("DELETE", base+"/datasources/none", nil), 403, "AccessDeniedException")
}

func TestAppSyncStateSurvivesRestartWithRowsOfThePreviousRelease(t *testing.T) {
	l := newAppSyncLab(t)
	// A GraphQL API and a data source exactly as the release before this one stored them.
	inject(t, l.db, `INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES
	('appsync','us-east-1','graphqlApi','','geqk509jdqwkjjhgpe5lpkluuf','legacy','arn:aws:appsync:us-east-1:000000000000:apis/geqk509jdqwkjjhgpe5lpkluuf',
	'{"apiId":"geqk509jdqwkjjhgpe5lpkluuf","apiType":"GRAPHQL","arn":"arn:aws:appsync:us-east-1:000000000000:apis/geqk509jdqwkjjhgpe5lpkluuf","authenticationType":"API_KEY","introspectionConfig":"ENABLED","name":"legacy","owner":"000000000000","queryDepthLimit":0,"resolverCountLimit":0,"visibility":"GLOBAL","xrayEnabled":false}','{"team":"old"}',1,1),
	('appsync','us-east-1','dataSource','geqk509jdqwkjjhgpe5lpkluuf','fn','fn','arn:aws:appsync:us-east-1:000000000000:apis/geqk509jdqwkjjhgpe5lpkluuf/datasources/fn',
	'{"dataSourceArn":"arn:aws:appsync:us-east-1:000000000000:apis/geqk509jdqwkjjhgpe5lpkluuf/datasources/fn","lambdaConfig":{"lambdaFunctionArn":"arn:aws:lambda:us-east-1:000000000000:function:f"},"name":"fn","serviceRoleArn":"arn:aws:iam::000000000000:role/r","type":"AWS_LAMBDA"}','{}',2,1)`,
		"UPDATE aws_catalog_sequence SET next=3 WHERE id=1")
	reopen := func() {
		t.Helper()
		reopened, err := New(l.db, l.engine.cfg, []*Service{appSync})
		if err != nil {
			t.Fatal(err)
		}
		l.engine = reopened
	}
	reopen()
	base := "/v1/apis/geqk509jdqwkjjhgpe5lpkluuf"
	if status := l.call("GET", base+"/schemacreation", nil); status.raw != `{"status":"NOT_APPLICABLE"}` {
		t.Fatal(status.raw)
	}
	if r := l.schema("geqk509jdqwkjjhgpe5lpkluuf", appSyncShop); r.body["status"] != "SUCCESS" {
		t.Fatal(r.raw)
	}
	created := l.call("POST", base+"/types/Query/resolvers", map[string]any{"fieldName": "order", "dataSourceName": "fn"})
	expect(t, created, 200, "")
	// The legacy data source can be replaced by the operation added here.
	expect(t, l.call("POST", base+"/datasources/fn", map[string]any{"type": "AWS_LAMBDA", "lambdaConfig": map[string]any{"lambdaFunctionArn": "arn:aws:lambda:us-east-1:000000000000:function:g"}}), 200, "")
	if r := l.schema("geqk509jdqwkjjhgpe5lpkluuf", "broken"); r.body["status"] != "FAILED" {
		t.Fatal(r.raw)
	}
	stored := appSyncDump(t, l.db)
	reopen()
	if appSyncDump(t, l.db) != stored {
		t.Fatal("a restart changed stored state")
	}
	if read := l.call("GET", base+"/types/Query/resolvers/order", nil); read.raw != created.raw {
		t.Fatalf("%s\n%s", read.raw, created.raw)
	}
	if got := l.call("GET", base+"/schema?format=SDL", nil); got.raw != appSyncShop {
		t.Fatal(got.raw)
	}
	if status := l.call("GET", base+"/schemacreation", nil); status.body["status"] != "FAILED" || !strings.HasPrefix(str(status.body["details"]), "Failed to parse the schema document: line 1:") {
		t.Fatal(status.raw)
	}
	if api := l.call("GET", base, nil); api.status != 200 || api.body["graphqlApi"].(map[string]any)["tags"].(map[string]any)["team"] != "old" {
		t.Fatal(api.raw)
	}
	// Damaged rows are reported, never repaired or hidden.
	inject(t, l.db, "UPDATE aws_appsync_resolvers SET document='not json'")
	expect(t, l.call("GET", base+"/types/Query/resolvers/order", nil), 500, "")
	expect(t, l.call("GET", base+"/types/Query/resolvers", nil), 500, "")
	inject(t, l.db, "UPDATE aws_appsync_resolvers SET document='null'")
	expect(t, l.call("GET", base+"/types/Query/resolvers/order", nil), 500, "")
	inject(t, l.db, "UPDATE aws_appsync_schemas SET definition=x'7b'")
	expect(t, l.call("POST", base+"/types/Query/resolvers", map[string]any{"fieldName": "a", "dataSourceName": "fn"}), 500, "")
	if n := count(t, l.db, "SELECT count(*) FROM aws_appsync_resolvers WHERE document='null'"); n != 1 {
		t.Fatal("a damaged row was rewritten")
	}
	// Deleting the API removes its schema, resolvers and data sources.
	expect(t, l.call("DELETE", base, nil), 200, "")
	if n := count(t, l.db, "SELECT (SELECT count(*) FROM aws_appsync_schemas)+(SELECT count(*) FROM aws_appsync_resolvers)+(SELECT count(*) FROM aws_catalog_resources)"); n != 0 {
		t.Fatalf("%d rows outlived their API", n)
	}
}

func count(t *testing.T, db *sql.DB, query string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestAppSyncRegionsAreIsolated(t *testing.T) {
	l := newAppSyncLab(t)
	id := l.shop()
	base := "/v1/apis/" + id
	expect(t, l.call("POST", base+"/types/Query/resolvers", appSyncVTL(nil)), 200, "")
	before := appSyncDump(t, l.db)
	for _, c := range []struct {
		method, path string
		input        any
	}{
		{"POST", "/schemacreation", map[string]any{"definition": "dHlwZSBRdWVyeSB7IGE6IEludCB9"}}, {"GET", "/schemacreation", nil}, {"GET", "/schema?format=SDL", nil},
		{"POST", "/types/Query/resolvers", appSyncVTL(map[string]any{"fieldName": "a"})}, {"GET", "/types/Query/resolvers/order", nil}, {"GET", "/types/Query/resolvers", nil},
		{"POST", "/types/Query/resolvers/order", appSyncVTL(map[string]any{"fieldName": nil})}, {"DELETE", "/types/Query/resolvers/order", nil},
		{"POST", "/datasources/none", map[string]any{"type": "NONE"}},
	} {
		expect(t, l.in("ap-northeast-1", c.method, base+c.path, c.input), 404, "NotFoundException")
	}
	if appSyncDump(t, l.db) != before {
		t.Fatal("a request of another Region changed stored state")
	}
	// The same workflow in the other Region has its own rows and ARNs.
	other := l.in("ap-northeast-1", "POST", "/v1/apis", map[string]any{"name": "shop", "authenticationType": "API_KEY"})
	expect(t, other, 200, "")
	otherBase := "/v1/apis/" + other.body["graphqlApi"].(map[string]any)["apiId"].(string)
	expect(t, l.in("ap-northeast-1", "POST", otherBase+"/schemacreation", map[string]any{"definition": base64.StdEncoding.EncodeToString([]byte(appSyncShop))}), 200, "")
	expect(t, l.in("ap-northeast-1", "POST", otherBase+"/datasources", map[string]any{"name": "none", "type": "NONE"}), 200, "")
	created := l.in("ap-northeast-1", "POST", otherBase+"/types/Query/resolvers", appSyncVTL(nil))
	expect(t, created, 200, "")
	if arn := created.body["resolver"].(map[string]any)["resolverArn"].(string); !strings.HasPrefix(arn, "arn:aws:appsync:ap-northeast-1:000000000000:apis/") {
		t.Fatal(arn)
	}
	expect(t, l.call("GET", otherBase+"/types/Query/resolvers/order", nil), 404, "NotFoundException")
	expect(t, l.in("ap-northeast-1", "DELETE", otherBase, nil), 200, "")
	expect(t, l.call("GET", base+"/types/Query/resolvers/order", nil), 200, "")
}

func TestAppSyncConcurrentWritesNeverFailInternally(t *testing.T) {
	l := newAppSyncLab(t)
	id := l.shop()
	base := "/v1/apis/" + id
	send := func(method, path string, input any) int {
		body, _ := json.Marshal(input)
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		sign(req, "appsync", "us-east-1")
		w := httptest.NewRecorder()
		l.engine.ServeHTTP(w, req)
		return w.Code
	}
	var wg sync.WaitGroup
	results := make([]int, 48)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			switch i % 4 {
			case 0, 1:
				results[i] = send("POST", base+"/types/Query/resolvers", appSyncVTL(nil))
			case 2:
				results[i] = send("POST", base+"/schemacreation", map[string]any{"definition": base64.StdEncoding.EncodeToString([]byte("type Query { other: Int }"))})
			case 3:
				results[i] = send("DELETE", base+"/datasources/none", nil)
			}
		}()
	}
	wg.Wait()
	created := 0
	for i, status := range results {
		if status != 200 && status != 400 && status != 404 {
			t.Fatalf("request %d answered %d", i, status)
		}
		if i%4 < 2 && status == 200 {
			created++
		}
	}
	if created > 1 {
		t.Fatalf("%d resolvers were created on one field", created)
	}
	// Whatever order won, no resolver is left on a field or data source that is gone.
	resolvers := count(t, l.db, "SELECT count(*) FROM aws_appsync_resolvers")
	sources := count(t, l.db, "SELECT count(*) FROM aws_catalog_resources WHERE kind='dataSource'")
	dropped := count(t, l.db, "SELECT count(*) FROM aws_appsync_schemas WHERE definition=CAST('type Query { other: Int }' AS BLOB)")
	if resolvers != created || resolvers == 1 && (sources != 1 || dropped != 0) {
		t.Fatalf("resolvers=%d created=%d sources=%d dropped=%d", resolvers, created, sources, dropped)
	}
}

func TestAppSyncStorageFaultsLeaveNoPartialWrite(t *testing.T) {
	for name, request := range map[string]func(base string) (string, string, any){
		"create resolver": func(base string) (string, string, any) {
			return "POST", base + "/types/Query/resolvers", appSyncVTL(nil)
		},
		"update resolver": func(base string) (string, string, any) {
			return "POST", base + "/types/Mutation/resolvers/create", appSyncVTL(map[string]any{"fieldName": nil, "maxBatchSize": 5})
		},
		"delete resolver": func(base string) (string, string, any) {
			return "DELETE", base + "/types/Mutation/resolvers/create", nil
		},
		"schema": func(base string) (string, string, any) {
			return "POST", base + "/schemacreation", map[string]any{"definition": base64.StdEncoding.EncodeToString([]byte(appSyncShop + "# again\n"))}
		},
		"delete data source": func(base string) (string, string, any) { return "DELETE", base + "/datasources/spare", nil },
		"data source": func(base string) (string, string, any) {
			return "POST", base + "/datasources/none", map[string]any{"type": "NONE", "description": "d"}
		},
	} {
		setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
			now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
			cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return now },
				Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
			e, err := New(db, cfg, []*Service{appSync})
			if err != nil {
				t.Fatal(err)
			}
			l := &appSyncLab{&harness{t: t, db: db, engine: e, policy: &policy{deny: map[string]bool{}}}}
			base := "/v1/apis/" + l.shop()
			expect(t, l.call("POST", base+"/types/Mutation/resolvers", appSyncVTL(map[string]any{"fieldName": "create"})), 200, "")
			expect(t, l.call("POST", base+"/datasources", map[string]any{"name": "spare", "type": "NONE"}), 200, "")
			method, path, input := request(base)
			return func(ctx context.Context) error {
				var data []byte
				if input != nil {
					data, _ = json.Marshal(input)
				}
				req := httptest.NewRequest(method, path, bytes.NewReader(data)).WithContext(ctx)
				sign(req, "appsync", "us-east-1")
				w := httptest.NewRecorder()
				e.ServeHTTP(w, req)
				if w.Code != 200 {
					return context.DeadlineExceeded
				}
				return nil
			}
		}
		t.Run(name+"/atomic", func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup) })
		t.Run(name+"/recover", func(t *testing.T) { sweepFaultsMode(t, faultRecover, setup) })
	}
	// Reads report a storage fault as well.
	read := func(path string) func(*testing.T, *sql.DB) func(context.Context) error {
		return func(t *testing.T, db *sql.DB) func(context.Context) error {
			cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: time.Now,
				Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
			e, err := New(db, cfg, []*Service{appSync})
			if err != nil {
				t.Fatal(err)
			}
			l := &appSyncLab{&harness{t: t, db: db, engine: e, policy: &policy{deny: map[string]bool{}}}}
			base := "/v1/apis/" + l.shop()
			expect(t, l.call("POST", base+"/types/Query/resolvers", appSyncVTL(nil)), 200, "")
			return func(ctx context.Context) error {
				req := httptest.NewRequest("GET", base+path, nil).WithContext(ctx)
				sign(req, "appsync", "us-east-1")
				w := httptest.NewRecorder()
				e.ServeHTTP(w, req)
				if w.Code != 200 {
					return context.DeadlineExceeded
				}
				return nil
			}
		}
	}
	for _, path := range []string{"/schemacreation", "/schema?format=SDL", "/types/Query/resolvers/order", "/types/Query/resolvers"} {
		t.Run("read "+path, func(t *testing.T) { sweepFaultsMode(t, faultReported, read(path)) })
	}
}

func TestAppSyncUnboundOperationsAnswer501(t *testing.T) {
	l := newAppSyncLab(t)
	id := l.shop()
	base := "/v1/apis/" + id
	before := appSyncDump(t, l.db)
	for _, c := range []struct {
		method, path string
		input        any
	}{
		{"POST", "/v1/dataplane-evaluatecode", map[string]any{"runtime": map[string]any{"name": "APPSYNC_JS", "runtimeVersion": "1.0.0"}, "code": "x", "context": "{}"}},
		{"POST", "/v1/dataplane-evaluatetemplate", map[string]any{"template": "x", "context": "{}"}},
		{"POST", base + "/functions", map[string]any{"name": "f", "dataSourceName": "none"}},
		{"GET", base + "/functions", nil},
		{"GET", base + "/functions/abc/resolvers", nil},
		{"POST", base + "/types", map[string]any{"definition": "type A { a: Int }", "format": "SDL"}},
		{"GET", base + "/types?format=SDL", nil},
		{"GET", base + "/types/Query?format=SDL", nil},
		{"POST", base + "/types/Query", map[string]any{"format": "SDL"}},
		{"DELETE", base + "/types/Query", nil},
		{"POST", base + "/apikeys", map[string]any{}},
		{"GET", base + "/apikeys", nil},
		{"POST", base + "/ApiCaches", map[string]any{"ttl": 60, "apiCachingBehavior": "FULL_REQUEST_CACHING", "type": "SMALL"}},
		{"DELETE", base + "/FlushCache", nil},
		{"GET", base + "/environmentVariables", nil},
		{"GET", base + "/sourceApiAssociations", nil},
		{"POST", "/v1/datasources/introspections", map[string]any{}},
		{"POST", "/v1/domainnames", map[string]any{"domainName": "example.com", "certificateArn": "arn:aws:acm:us-east-1:000000000000:certificate/0f2a6d5c-3b1e-4c7d-9a8b-1c2d3e4f5a6b"}},
	} {
		r := l.call(c.method, c.path, c.input)
		expect(t, r, 501, "UnknownOperationException")
	}
	if appSyncDump(t, l.db) != before {
		t.Fatal("an unbound operation changed stored state")
	}
}

func TestAppSyncMappingTemplatesKeepTheModelLength(t *testing.T) {
	l := newAppSyncLab(t)
	id := l.shop()
	base := "/v1/apis/" + id
	// 65536 characters over several lines are accepted; one more is not.
	long := strings.Repeat("a\n", 32768)
	created := l.call("POST", base+"/types/Query/resolvers", appSyncVTL(map[string]any{"requestMappingTemplate": long}))
	expect(t, created, 200, "")
	if created.body["resolver"].(map[string]any)["requestMappingTemplate"] != long {
		t.Fatal("the template was not stored as sent")
	}
	expect(t, l.call("POST", base+"/types/Query/resolvers/order", appSyncVTL(map[string]any{"fieldName": nil, "responseMappingTemplate": long + "a"})), 400, "BadRequestException")
	expect(t, l.call("POST", base+"/types/Query/resolvers/order", appSyncVTL(map[string]any{"fieldName": nil, "responseMappingTemplate": ""})), 400, "BadRequestException")
}

func TestAppSyncRegionHoldsTheDocumentedFiftyGraphqlAPIs(t *testing.T) {
	l := newAppSyncLab(t)
	for i := 0; i < 50; i++ {
		l.api(fmt.Sprintf("api%d", i))
	}
	over := l.call("POST", "/v1/apis", map[string]any{"name": "one-more", "authenticationType": "API_KEY"})
	expect(t, over, 429, "LimitExceededException")
	expect(t, l.in("ap-northeast-1", "POST", "/v1/apis", map[string]any{"name": "elsewhere", "authenticationType": "API_KEY"}), 200, "")
}

// TestAppSyncPassedRolesNeedIAMPassRole checks the dependent iam:PassRole of
// the service authorization reference on each role member, for an allowed,
// an explicitly denied and an implicitly denied caller.
func TestAppSyncPassedRolesNeedIAMPassRole(t *testing.T) {
	l := newAppSyncLab(t)
	id := l.shop()
	base := "/v1/apis/" + id
	role := "arn:aws:iam::000000000000:role/appsync-pass"
	event := l.call("POST", "/v2/apis", map[string]any{"name": "events"})
	expect(t, event, 200, "")
	eventID := event.body["api"].(map[string]any)["apiId"].(string)
	eventConfig := func(role string) map[string]any {
		mode := []any{map[string]any{"authType": "API_KEY"}}
		return map[string]any{"authProviders": mode, "connectionAuthModes": mode, "defaultPublishAuthModes": mode, "defaultSubscribeAuthModes": mode,
			"logConfig": map[string]any{"logLevel": "ALL", "cloudWatchLogsRoleArn": role}}
	}
	cases := []struct {
		name, method, path string
		input              map[string]any
		roles              []string
	}{
		{"CreateDataSource", "POST", base + "/datasources", map[string]any{"name": "fn", "type": "NONE", "serviceRoleArn": role}, []string{role}},
		{"UpdateDataSource", "POST", base + "/datasources/none", map[string]any{"type": "NONE", "serviceRoleArn": role + "2"}, []string{role + "2"}},
		{"CreateGraphqlApi", "POST", "/v1/apis", map[string]any{"name": "merged", "authenticationType": "AWS_IAM", "apiType": "MERGED",
			"mergedApiExecutionRoleArn": role + "m", "logConfig": map[string]any{"fieldLogLevel": "ALL", "cloudWatchLogsRoleArn": role + "l"}}, []string{role + "l", role + "m"}},
		{"UpdateGraphqlApi", "POST", base, map[string]any{"name": "shop", "authenticationType": "API_KEY",
			"logConfig": map[string]any{"fieldLogLevel": "ERROR", "cloudWatchLogsRoleArn": role + "u"}}, []string{role + "u"}},
		{"CreateApi", "POST", "/v2/apis", map[string]any{"name": "logged", "eventConfig": eventConfig(role + "e")}, []string{role + "e"}},
		{"UpdateApi", "POST", "/v2/apis/" + eventID, map[string]any{"name": "events", "eventConfig": eventConfig(role + "f")}, []string{role + "f"}},
	}
	passes := func() []string {
		var out []string
		for _, call := range l.policy.calls {
			if strings.Contains(call, " iam:PassRole ") {
				out = append(out, strings.TrimPrefix(call, "simulator-admin iam:PassRole "))
			}
		}
		return out
	}
	allow := l.engine.cfg.Authorize
	for _, c := range cases {
		for _, denied := range c.roles {
			// An explicit deny of iam:PassRole on one role refuses the call and stores nothing.
			before := appSyncDump(t, l.db)
			l.policy.deny = map[string]bool{"iam:PassRole " + denied: true}
			r := l.call(c.method, c.path, c.input)
			expect(t, r, 403, "AccessDeniedException")
			if r.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" || appSyncDump(t, l.db) != before {
				t.Fatalf("%s with PassRole denied on %s: %v %s", c.name, denied, r.header, r.raw)
			}
			// A caller whose policies do not grant iam:PassRole is refused too.
			l.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
				if action == "iam:PassRole" && resource == denied {
					return "implicitDeny", nil
				}
				return allow(ctx, principal, action, resource)
			}
			r = l.call(c.method, c.path, c.input)
			expect(t, r, 403, "AccessDeniedException")
			if r.header.Get("X-Simulator-IAM-Decision") != "implicitDeny" || appSyncDump(t, l.db) != before {
				t.Fatalf("%s with PassRole not granted on %s: %v %s", c.name, denied, r.header, r.raw)
			}
			l.engine.cfg.Authorize = allow
		}
		l.policy.deny = map[string]bool{}
		l.policy.calls = nil
		r := l.call(c.method, c.path, c.input)
		expect(t, r, 200, "")
		got := passes()
		sort.Strings(got)
		if strings.Join(got, ",") != strings.Join(c.roles, ",") {
			t.Fatalf("%s passed roles %v, want %v", c.name, got, c.roles)
		}
	}
	// A request that passes no role asks for no iam:PassRole.
	l.policy.calls = nil
	expect(t, l.call("POST", base+"/datasources/none", map[string]any{"type": "NONE"}), 200, "")
	expect(t, l.call("POST", base+"/datasources", map[string]any{"name": "plain", "type": "NONE"}), 200, "")
	if got := passes(); len(got) != 0 {
		t.Fatalf("no role, but PassRole on %v", got)
	}
}

// TestAppSyncCreateGraphqlApiTagsNeedTagResource checks the dependent
// appsync:TagResource of CreateGraphqlApi when tags are supplied.
func TestAppSyncCreateGraphqlApiTagsNeedTagResource(t *testing.T) {
	l := newAppSyncLab(t)
	tagged := map[string]any{"name": "tagged", "authenticationType": "API_KEY", "tags": map[string]any{"team": "a"}}
	before := appSyncDump(t, l.db)
	l.policy.deny = map[string]bool{"appsync:TagResource": true}
	r := l.call("POST", "/v1/apis", tagged)
	expect(t, r, 403, "AccessDeniedException")
	if r.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" || appSyncDump(t, l.db) != before {
		t.Fatalf("denied TagResource: %v %s", r.header, r.raw)
	}
	// Without tags the deny does not apply and TagResource is not asked for.
	l.policy.calls = nil
	expect(t, l.call("POST", "/v1/apis", map[string]any{"name": "plain", "authenticationType": "API_KEY"}), 200, "")
	for _, call := range l.policy.calls {
		if strings.Contains(call, "TagResource") {
			t.Fatalf("untagged create asked for %s", call)
		}
	}
	l.policy.deny = map[string]bool{}
	l.policy.calls = nil
	r = l.call("POST", "/v1/apis", tagged)
	expect(t, r, 200, "")
	arn := r.body["graphqlApi"].(map[string]any)["arn"].(string)
	if !slices.Contains(l.policy.calls, "simulator-admin appsync:TagResource "+arn) {
		t.Fatalf("tagged create authorized %v", l.policy.calls)
	}
}

// TestAppSyncEventAPITaggedCreatesNeedTagResource checks the dependent
// appsync:TagResource that the service authorization reference lists for
// CreateApi and CreateChannelNamespace, on the new resource, when tags are
// supplied: a denial stores nothing, and an untagged create does not ask.
func TestAppSyncEventAPITaggedCreatesNeedTagResource(t *testing.T) {
	l := newAppSyncLab(t)
	event := l.call("POST", "/v2/apis", map[string]any{"name": "events"})
	expect(t, event, 200, "")
	eventID := event.body["api"].(map[string]any)["apiId"].(string)
	cases := []struct {
		name, path, wrapper, arnMember string
	}{
		{"CreateApi", "/v2/apis", "api", "apiArn"},
		{"CreateChannelNamespace", "/v2/apis/" + eventID + "/channelNamespaces", "channelNamespace", "channelNamespaceArn"},
	}
	for _, c := range cases {
		tagged := map[string]any{"name": "tagged", "tags": map[string]any{"team": "a"}}
		before := appSyncDump(t, l.db)
		l.policy.deny = map[string]bool{"appsync:TagResource": true}
		l.policy.calls = nil
		r := l.call("POST", c.path, tagged)
		expect(t, r, 403, "AccessDeniedException")
		if r.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" || appSyncDump(t, l.db) != before {
			t.Fatalf("%s with TagResource denied: %v %s", c.name, r.header, r.raw)
		}
		// Without tags the deny does not apply and TagResource is not asked for.
		l.policy.calls = nil
		expect(t, l.call("POST", c.path, map[string]any{"name": "plain"}), 200, "")
		for _, call := range l.policy.calls {
			if strings.Contains(call, "TagResource") {
				t.Fatalf("untagged %s asked for %s", c.name, call)
			}
		}
		l.policy.deny = map[string]bool{}
		l.policy.calls = nil
		r = l.call("POST", c.path, tagged)
		expect(t, r, 200, "")
		arn := r.body[c.wrapper].(map[string]any)[c.arnMember].(string)
		if !slices.Contains(l.policy.calls, "simulator-admin appsync:TagResource "+arn) {
			t.Fatalf("tagged %s authorized %v", c.name, l.policy.calls)
		}
	}
}

// TestAppSyncLostRaceAnswersConcurrentModification changes the row between
// the read and the write of each generic write: the call answers the modeled
// ConcurrentModificationException (HTTP 409) and writes nothing.
func TestAppSyncLostRaceAnswersConcurrentModification(t *testing.T) {
	l := newAppSyncLab(t)
	id := l.shop()
	event := l.call("POST", "/v2/apis", map[string]any{"name": "events"})
	expect(t, event, 200, "")
	eventID := event.body["api"].(map[string]any)["apiId"].(string)
	expect(t, l.call("POST", "/v2/apis/"+eventID+"/channelNamespaces", map[string]any{"name": "chat"}), 200, "")
	cases := []struct {
		action, kind, method, path string
		input                      any
	}{
		{"UpdateGraphqlApi", "graphqlApi", "POST", "/v1/apis/" + id, map[string]any{"name": "shop2", "authenticationType": "API_KEY"}},
		{"UpdateDataSource", "dataSource", "POST", "/v1/apis/" + id + "/datasources/none", map[string]any{"type": "NONE", "description": "d"}},
		{"UpdateApi", "api", "POST", "/v2/apis/" + eventID, map[string]any{"name": "events2"}},
		{"UpdateChannelNamespace", "channelNamespace", "POST", "/v2/apis/" + eventID + "/channelNamespaces/chat", map[string]any{"codeHandlers": "x"}},
		{"DeleteDataSource", "dataSource", "DELETE", "/v1/apis/" + id + "/datasources/none", nil},
	}
	inner := l.engine.cfg.Authorize
	defer func() { l.engine.cfg.Authorize = inner }()
	for _, c := range cases {
		l.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
			if action == "appsync:"+c.action {
				if _, err := l.db.Exec("UPDATE aws_catalog_resources SET generation=generation+1 WHERE service='appsync' AND kind=?", c.kind); err != nil {
					t.Fatal(err)
				}
			}
			return inner(ctx, principal, action, resource)
		}
		// The stored rows without their generations, which the test raises.
		rows := func() string {
			var out string
			if err := l.db.QueryRow("SELECT coalesce(group_concat(line, char(10)), '') FROM (SELECT arn || ' ' || document || ' ' || tags AS line FROM aws_catalog_resources WHERE service='appsync' ORDER BY seq)").Scan(&out); err != nil {
				t.Fatal(err)
			}
			return out
		}
		before := rows()
		r := l.call(c.method, c.path, c.input)
		expect(t, r, 409, "ConcurrentModificationException")
		if !strings.Contains(r.raw, "changed concurrently") {
			t.Fatalf("%s lost race: %s", c.action, r.raw)
		}
		if after := rows(); after != before {
			t.Fatalf("%s lost race changed the rows:\n%s\n%s", c.action, before, after)
		}
		l.engine.cfg.Authorize = inner
	}
}

// TestAppSyncStoredTextRefusesNUL refuses U+0000 in every stored text member
// with BadRequestException and changes nothing.
func TestAppSyncStoredTextRefusesNUL(t *testing.T) {
	l := newAppSyncLab(t)
	id := l.shop()
	base := "/v1/apis/" + id
	cases := []struct {
		name, method, path string
		input              map[string]any
		member             string
	}{
		{"resolver sync config", "POST", base + "/types/Query/resolvers", appSyncVTL(map[string]any{"syncConfig": map[string]any{"conflictHandler": "LAMBDA",
			"lambdaConflictHandlerConfig": map[string]any{"lambdaConflictHandlerArn": "a\x00"}}}), "syncConfig.lambdaConflictHandlerConfig.lambdaConflictHandlerArn"},
		{"API name", "POST", "/v1/apis", map[string]any{"name": "a\x00", "authenticationType": "API_KEY"}, "name"},
		{"API tag key", "POST", "/v1/apis", map[string]any{"name": "t", "authenticationType": "API_KEY", "tags": map[string]any{"k\x00": "v"}}, "tags.key"},
		{"API update", "POST", base, map[string]any{"name": "shop", "authenticationType": "API_KEY", "ownerContact": "x\x00"}, "ownerContact"},
		{"data source description", "POST", base + "/datasources", map[string]any{"name": "d", "type": "NONE", "description": "\x00"}, "description"},
		{"data source update", "POST", base + "/datasources/none", map[string]any{"type": "HTTP", "httpConfig": map[string]any{"endpoint": "https://a\x00"}}, "httpConfig.endpoint"},
		{"list element", "POST", "/v1/apis", map[string]any{"name": "l", "authenticationType": "API_KEY",
			"additionalAuthenticationProviders": []any{map[string]any{"authenticationType": "OPENID_CONNECT", "openIDConnectConfig": map[string]any{"issuer": "i\x00"}}}}, "additionalAuthenticationProviders[0].openIDConnectConfig.issuer"},
	}
	before := appSyncDump(t, l.db)
	for _, c := range cases {
		r := l.call(c.method, c.path, c.input)
		expect(t, r, 400, "BadRequestException")
		if !strings.Contains(r.raw, c.member+" must not contain the character U+0000.") {
			t.Fatalf("%s: %s", c.name, r.raw)
		}
	}
	var arn string
	if err := l.db.QueryRow("SELECT arn FROM aws_catalog_resources WHERE id=?", id).Scan(&arn); err != nil {
		t.Fatal(err)
	}
	r := l.call("POST", "/v1/tags/"+url.PathEscape(arn), map[string]any{"tags": map[string]any{"k": "\x00"}})
	expect(t, r, 400, "BadRequestException")
	if appSyncDump(t, l.db) != before {
		t.Fatal("a refused NUL changed stored state")
	}
}

// TestAppSyncTagKeysFollowTheModelPattern applies the full TagKey pattern
// ^(?!aws:)[ a-zA-Z+-=._:/]+$ on create and TagResource, while a key stored
// by an earlier release can still be removed.
func TestAppSyncTagKeysFollowTheModelPattern(t *testing.T) {
	l := newAppSyncLab(t)
	id := l.api("tags")
	var arn string
	if err := l.db.QueryRow("SELECT arn FROM aws_catalog_resources WHERE id=?", id).Scan(&arn); err != nil {
		t.Fatal(err)
	}
	tagPath := "/v1/tags/" + url.PathEscape(arn)
	before := appSyncDump(t, l.db)
	for _, key := range []string{"aws:x", "k@x", "a#b", "\u00e9"} {
		for _, r := range []reply{
			l.call("POST", "/v1/apis", map[string]any{"name": "t", "authenticationType": "API_KEY", "tags": map[string]any{key: "v"}}),
			l.call("POST", tagPath, map[string]any{"tags": map[string]any{key: "v"}}),
			l.call("POST", "/v2/apis", map[string]any{"name": "e", "tags": map[string]any{key: "v"}}),
		} {
			expect(t, r, 400, "BadRequestException")
			if !strings.Contains(r.raw, "must not start with aws:") {
				t.Fatalf("%q: %s", key, r.raw)
			}
		}
	}
	if appSyncDump(t, l.db) != before {
		t.Fatal("a refused tag key changed stored state")
	}
	// Every character of the class, including the + to = range, and "aws" without the colon.
	for _, key := range []string{"has space", "a+b,c-d.e/f0:9;<=", "AWS:x", "awsx", "_.", strings.Repeat("k", 128)} {
		expect(t, l.call("POST", tagPath, map[string]any{"tags": map[string]any{key: "v"}}), 200, "")
	}
	expect(t, l.call("POST", "/v1/apis", map[string]any{"name": "t", "authenticationType": "API_KEY", "tags": map[string]any{"has space": "v"}}), 200, "")
	expect(t, l.call("POST", "/v2/apis", map[string]any{"name": "e", "tags": map[string]any{"k:x": "v"}}), 200, "")
	// A key an earlier release stored stays removable.
	inject(t, l.db, `UPDATE aws_catalog_resources SET tags='{"aws:old":"1"}' WHERE arn='`+arn+`'`)
	expect(t, l.call("DELETE", tagPath+"?tagKeys=aws%3Aold", nil), 200, "")
	if r := l.call("GET", tagPath, nil); len(r.body["tags"].(map[string]any)) != 0 {
		t.Fatal(r.raw)
	}
}
