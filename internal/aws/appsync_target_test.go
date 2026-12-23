package aws

import (
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const appSyncTestSchema = `type Query { post(id: ID!, tags: [String!] = ["new"]): Post @aws_api_key @aws_iam  secret: String @aws_iam  old: String }
type Post @aws_api_key @aws_iam { id: ID!  title: String  ups: Int  meta: AWSJSON  related: [Post!]  author: Author }
interface Author { name: String }
type Human implements Author @aws_api_key @aws_iam { name: String  email: AWSEmail }`

// A query runs a direct Lambda resolver with the caller's authorization mode
// and the service role of the data source, and nothing runs without either.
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
		Authorize: identities.DecisionContext, AppSyncLambda: AppSyncLambda(func() *Gateway { return gateway })}, services)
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
	call(base+"/schemacreation", map[string]any{"definition": base64.StdEncoding.EncodeToString([]byte(appSyncTestSchema))})
	call(base+"/datasources", map[string]any{"name": "posts", "type": "AWS_LAMBDA", "serviceRoleArn": "arn:aws:iam::000000000000:role/appsync-worker", "lambdaConfig": map[string]any{"lambdaFunctionArn": lambdaARN("us-east-1", "posts")}})
	call(base+"/types/Query/resolvers", map[string]any{"fieldName": "post", "dataSourceName": "posts"})
	call(base+"/types/Query/resolvers", map[string]any{"fieldName": "old", "dataSourceName": "posts", "requestMappingTemplate": "{}"})
	key := call(base+"/apikeys", map[string]any{})["apiKey"].(map[string]any)["id"].(string)
	answer := func(principal, key, query string, variables map[string]any, status int, want string) {
		t.Helper()
		w := send(principal, key, "POST", endpoint, map[string]any{"query": query, "variables": variables})
		if w.Code != status || !strings.Contains(w.Body.String(), want) {
			t.Fatalf("%s\nwant %d %s\ngot %d %s", query, status, want, w.Code, w.Body.String())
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
}
