package aws

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const appSyncTestSchema = `type Query { post(id: ID!, tags: [String!] = ["new"]): Post @aws_api_key @aws_iam  secret: String @aws_iam  old: String  loop: Loop  deep(x: Deep): Int  wide(x: W0 = {}): Int  echo(n: Int, p: Pair): Int }
input Pair { x: Int y: Int }
type Post @aws_api_key @aws_iam { id: ID!  title: String  ups: Int  meta: AWSJSON  related: [Post!]  author: Author  hidden: Int @aws_iam }
interface Author { name: String }
type Human implements Author @aws_api_key @aws_iam { name: String  email: AWSEmail }
interface Loop { a: Loop b: Loop }
type End implements Loop { a: Int b: Int }
input Deep { in: Deep = {in: null} }
input W30 { a: Int = 1 }`

// A query runs a direct Lambda resolver with the caller's authorization mode
// and the service role of the data source, and nothing runs without either. A
// small request that asks for gigabytes is refused before they are built.
func TestAppSyncQueryRunsADirectLambdaResolver(t *testing.T) {
	db, functions, identities := lambdaState(t)
	roles, err := NewIAMRoleStore(db.Database())
	if err != nil {
		t.Fatal(err)
	}
	const trust = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"appsync.amazonaws.com"},"Action":"sts:AssumeRole"}]}`
	if _, err = roles.Create(t.Context(), "appsync-worker", trust, "", 3600); err != nil {
		t.Fatal(err)
	}
	var gateway *Gateway
	services := slices.DeleteFunc(catalog.Services(), func(s *catalog.Service) bool { return s.Model != "appsync" })
	engine, err := catalog.New(db.Database(), catalog.Config{Regions: Regions, Account: "000000000000", DefaultPrincipal: core.Administrator,
		Authorize: identities.DecisionContext, AuthorizeSnapshot: identities.DecisionSnapshot, AppSyncLambda: AppSyncLambda(func() *Gateway { return gateway })}, services)
	if err != nil {
		t.Fatal(err)
	}
	gateway = &Gateway{Store: db, Identities: identities, Lambdas: functions, Roles: roles, Catalog: engine, CatalogOwns: engine.Owns}
	reader, err := core.ParsePolicy([]byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"appsync:GraphQL","Resource":"arn:aws:appsync:*:*:apis/*/types/Query/fields/post"}]}`))
	if err != nil || identities.Set("reader", reader) != nil {
		t.Fatal("reader identity", err)
	}
	send := func(principal, key, method, path string, body any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		r := httptest.NewRequest(method, "http://127.0.0.1"+path, strings.NewReader(string(raw)))
		for name, value := range map[string]string{"X-Simulator-Service": "appsync", "X-Simulator-Region": "us-east-1", "X-Simulator-Principal": principal, "Content-Type": "application/json", "X-Custom": "nadia"} {
			r.Header.Set(name, value)
		}
		if key != "" {
			r.Header.Set("x-api-key", key)
		}
		w := httptest.NewRecorder()
		gateway.ServeHTTP(w, r)
		return w
	}
	call := func(path string, body map[string]any) map[string]any {
		t.Helper()
		w, out := send(core.Administrator, "", "POST", path, body), map[string]any{}
		if err := json.Unmarshal(w.Body.Bytes(), &out); w.Code != 200 || err != nil {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
		return out
	}
	source := `import json
def handler(event, context):
    if event['arguments']['id'] == 'bad':
        raise ValueError('no such post')
    if event['arguments']['id'] == 'many':
        return {'related': [{}] * 20000}
    seen = {'tags': event['arguments']['tags'], 'list': event['info']['selectionSetList'], 'custom': event['request']['headers']['x-custom'],
            'keys': 'x-api-key' in event['request']['headers'], 'user': (event['identity'] or {}).get('username')}
    return {'id': 7, 'title': event['info']['fieldName'], 'ups': '100', 'meta': seen, 'related': [{'id': 'r1'}, {'title': 'no id'}],
            'author': {'__typename': 'Human', 'name': 'N', 'email': 'not an address'}}
`
	function := LambdaFunction{Name: "posts", Region: "us-east-1", Role: "arn:aws:iam::000000000000:role/executor", Handler: "app.handler", Timeout: 10, Code: elbZIP(t, source)}
	if err := functions.save(&function, true, ""); err != nil {
		t.Fatal(err)
	}
	api := call("/v1/apis", map[string]any{"name": "shop", "authenticationType": "API_KEY", "additionalAuthenticationProviders": []any{map[string]any{"authenticationType": "AWS_IAM"}}})["graphqlApi"].(map[string]any)["apiId"].(string)
	base, endpoint := "/v1/apis/"+api, "/_appsync/us-east-1/"+api+"/graphql"
	upload := func(definition, want string) {
		t.Helper()
		call(base+"/schemacreation", map[string]any{"definition": base64.StdEncoding.EncodeToString([]byte(definition))})
		var details string
		if err := db.Database().QueryRow("SELECT details FROM aws_appsync_schemas").Scan(&details); err != nil || !strings.Contains(details, want) {
			t.Fatalf("%.300s\nwant %s, got %s %v", definition, want, details, err)
		}
	}
	schema := appSyncTestSchema
	var doubling strings.Builder
	for i := range 30 {
		schema += fmt.Sprintf("\ninput W%d { a: W%d = {} b: W%d = {} }", i, i+1, i+1) // 2^30 values.
		fmt.Fprintf(&doubling, " fragment F%d on Loop { a { ...F%d } b { ...F%d } }", i, i+1, i+1)
	}
	upload(schema, "The schema was stored")
	call(base+"/datasources", map[string]any{"name": "posts", "type": "AWS_LAMBDA", "serviceRoleArn": "arn:aws:iam::000000000000:role/appsync-worker", "lambdaConfig": map[string]any{"lambdaFunctionArn": lambdaARN("us-east-1", "posts")}})
	call(base+"/types/Query/resolvers", map[string]any{"fieldName": "post", "dataSourceName": "posts"})
	call(base+"/types/Query/resolvers", map[string]any{"fieldName": "loop", "dataSourceName": "posts"})
	call(base+"/types/Query/resolvers", map[string]any{"fieldName": "old", "dataSourceName": "posts", "requestMappingTemplate": "{}"})
	key := call(base+"/apikeys", map[string]any{})["apiKey"].(map[string]any)["id"].(string)
	answer := func(principal, key, query string, variables map[string]any, status int, want string) {
		t.Helper()
		w := send(principal, key, "POST", endpoint, map[string]any{"query": query, "variables": variables})
		if w.Code != status || !strings.Contains(w.Body.String(), want) {
			t.Fatalf("%.300s\nwant %d %s\ngot %d %.300s", query, status, want, w.Code, w.Body.String())
		}
	}

	query := `query Q($id: ID!, $all: Boolean = false) { first: post(id: $id) { __typename id ...Text author @include(if: $all) { name } } } fragment Text on Post { name: title ups }`
	denied := `"data":null,"errorType":"AccessDeniedException"`
	answer("", key, query, map[string]any{"id": 7}, 200, denied) // The service role allows nothing yet.
	if err := roles.PutPolicy(t.Context(), "appsync-worker", "invoke", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"lambda:InvokeFunction","Resource":"`+lambdaARN("us-east-1", "posts")+`"}]}`); err != nil {
		t.Fatal(err)
	}
	answer("", key, query, map[string]any{"id": 7}, 200, `{"data":{"first":{"__typename":"Post","id":"7","name":"post","ups":100}}}`)
	answer("reader", "", `{ post(id: "a") { meta } }`, nil, 200, `{\"custom\":\"nadia\",\"keys\":false,\"list\":[\"meta\"],\"tags\":[\"new\"],\"user\":\"reader\"}`)
	answer("", key, `{ post(id: 1) { related { id } author { name ... on Human { email } } } }`, nil, 200, `{"data":{"post":{"related":null,"author":{"name":"N","email":null}}},"errors":[{"path":["post","related",1,"id"],"locations":null,`)
	answer("", key, `{ post(id: "bad") { id } }`, nil, 200, `{"data":{"post":null},"errors":[{"path":["post"],"data":null,"errorType":"ValueError","errorInfo":null,"locations":[{"column":3,"line":1,"sourceName":null}],"message":"no such post"}]}`)

	answer("reader", "", `{ secret }`, nil, 200, `"errorType":"Unauthorized"`) // IAM allows only Query.post.
	answer("", key, `{ secret }`, nil, 200, `Not Authorized to access secret on type Query`)
	answer("", "da2-unknown", `{ post(id: 1) { id } }`, nil, 401, `"errorType":"UnauthorizedException"`)
	answer("", key, `{ post(id: 1) { id } old }`, nil, 501, "it has requestMappingTemplate")
	answer("", key, `{ post(id: 1) { missing } }`, nil, 200, `{"data":null,"errors":[{"path":null,"locations":[{"column":17,"line":1,"sourceName":null}],"message":"Validation error: Field missing is not defined on type Post."}]}`)

	// Equal arguments merge in any order, and JSON's 1.0 is an integer.
	const merged = `query($n: Int) { echo(n: $n, p: {x: 1, y: 2}) echo(p: {y: 2, x: 1}, n: $n) }`
	answer("", key, merged, map[string]any{"n": json.RawMessage("1.0")}, 200, `{"data":{"echo":null}}`)
	answer("", key, merged, map[string]any{"n": json.RawMessage("1.5")}, 200, "the value is not a valid Int")
	answer("", key, `{ echo(n: 1.0) }`, nil, 200, "the value is not a valid Int")
	answer("", key, `{ echo(p: {x: 1}) echo(p: {x: 2}) }`, nil, 200, "differ in their field or arguments")

	// Without the bounds these build 6 MB to 600 MB, or double 30 times.
	const large, steps = `"errorType":"RequestTooLargeException"`, "takes more than 524288 steps to check"
	aliases := func(field string, count int) string {
		var out strings.Builder
		for i := range count {
			fmt.Fprintf(&out, " f%d: %s", i, field)
		}
		return out.String()
	}
	answer("", key, `{ post(id: 1) { `+strings.Repeat("k", 150000)+`: related {`+aliases("id", 4000)+` } } }`, nil, 200, steps)
	answer("", key, `{ loop { ...F0 } } fragment F30 on Loop { a { __typename } }`+doubling.String(), nil, 200, steps)
	answer("", key, `query($v: String!) { post(id: 1, tags: [`+strings.Repeat("$v,", 4000)+`]) { id } }`, map[string]any{"v": strings.Repeat("v", 100000)}, 200, large)
	answer("", key, `{ `+strings.Repeat("k", 60000)+`: post(id: 1) {`+aliases("hidden", 100)+` } }`, nil, 400, "The response is larger than 5 MiB")
	nested := map[string]any{}
	for range 9000 {
		nested = map[string]any{"in": nested}
	}
	answer("", key, `query($v: Deep) { deep(x: $v) }`, map[string]any{"v": nested}, 200, "nest deeper than 32")
	answer("", key, `{ wide }`, nil, 200, steps)
	// Every error looks up its line.
	answer("", key, strings.Repeat("\r\n", 60000)+`{ post(id: "many") { related { hidden } } }`, nil, 200, `"locations":[{"column":32,"line":60001,"sourceName":null}]`)

	// A default that contains itself is refused, and stops in a stored schema.
	const endless = `input A { a: A = {} } type Query { f(x: A = {}): String }`
	upload(endless, "the default value of the input field A.a contains itself")
	upload(`input A { b: [B] = [{}] } input B { a: A = {} } type Query { f: Int }`, "A.b contains itself")
	store := func(definition string) {
		t.Helper()
		if _, err := db.Database().Exec("UPDATE aws_appsync_schemas SET definition=?", []byte(definition)); err != nil {
			t.Fatal(err)
		}
	}
	store(endless)
	answer("", key, `{ f }`, nil, 200, "nest deeper than 32")

	// A default of 25,000 small objects, decoded at every use.
	store("type Query { f(x: AWSJSON = \"\"\"[" + strings.Repeat(`{"":0},`, 24999) + "{}]\"\"\"): ID }")
	answer("", key, `{ `+aliases("f", 23)+` }`, nil, 200, steps)

	// Two unions of 5300 types that share the last one, and 7480 fragments.
	var types, u, v strings.Builder
	for i := range 5300 {
		fmt.Fprintf(&types, " type A%d { a: ID } type B%d { a: ID }", i, i)
		fmt.Fprintf(&u, "A%d | ", i)
		fmt.Fprintf(&v, "B%d | ", i)
	}
	store(`type Query { u: U } type Z { a: ID } union U = ` + u.String() + `Z union V = ` + v.String() + `Z` + types.String())
	answer("", key, `{ u { `+strings.Repeat("...F ", 7480)+`} } fragment F on V { __typename }`, nil, 200, steps)

	// 4990 types whose field x has the same 14980 selections.
	types.Reset()
	for i := range 4990 {
		fmt.Fprintf(&types, " type T%d implements I { x: E }", i)
	}
	store(`type Query { i: I } interface E { a: ID } interface I { x: E }` + types.String())
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	answer("", key, `{ i { x { `+strings.Repeat("a ", 14980)+`} } }`, nil, 200, `{"data":{"i":null}}`)
	if runtime.ReadMemStats(&after); after.TotalAlloc-before.TotalAlloc > 200<<20 {
		t.Fatalf("the query allocated %d MiB", (after.TotalAlloc-before.TotalAlloc)>>20)
	}
}
