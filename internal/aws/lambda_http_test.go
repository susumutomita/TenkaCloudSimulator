package aws

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/guesthttp"
)

// The grader reports each answer as the original graders see it: the status and
// body of a response or of an HTTPError, or the reason of a URLError.
const httpGrader = `import json, urllib.error, urllib.request
def ask(url, method='GET', data=None, headers={}, timeout=20):
    request = urllib.request.Request(url, data=data, headers=headers, method=method)
    try:
        with urllib.request.urlopen(request, timeout=timeout) as answer:
            return [answer.status, answer.read().decode(), dict(answer.headers)]
    except urllib.error.HTTPError as error:
        return [error.code, error.read().decode(), dict(error.headers)]
    except urllib.error.URLError as error:
        return [0, type(error.reason).__name__, str(error.reason)]
    except Exception as error:
        return [-1, type(error).__name__, str(error)]
def handler(event, context):
    return [ask(url, method, data.encode() if data is not None else None, headers, timeout) for url, method, data, headers, timeout in event]
`

const httpApplication = `import json, time, urllib.request
def handler(event, context):
    path = event['path']
    headers = {k.lower(): v for k, v in event['headers'].items()}
    if path == '/redirect':
        return {'statusCode': 302, 'headers': {'Location': event['queryStringParameters']['to']}, 'body': ''}
    if path == '/large':
        return {'statusCode': 200, 'headers': {}, 'body': 'x' * 45000}
    if path == '/slow':
        time.sleep(8)
    if path == '/nested':
        try:
            urllib.request.urlopen('https://' + event['requestContext']['apiId'] + '.execute-api.us-east-1.amazonaws.com/prod/ok')
        except OSError as error:
            return {'statusCode': 200, 'body': str(error)}
        return {'statusCode': 500, 'body': 'nested request answered'}
    status = 200 if headers.get('authorization') == 'Bearer app' else 401
    return {'statusCode': status, 'headers': {'Content-Type': 'application/json', 'X-Kind': 'app'},
            'body': json.dumps({'method': event['httpMethod'], 'path': path, 'body': event['body'], 'query': event['queryStringParameters'],
                                'leaked': sorted(k for k in headers if k == 'cookie' or k.startswith('x-simulator')), 'role': context.function_name})}
`

func lambdaHTTPFixture(t *testing.T) (*Gateway, string) {
	t.Helper()
	ctx := t.Context()
	db, functions, identities := lambdaState(t)
	save := func(name, source string) {
		var code bytes.Buffer
		archive := zip.NewWriter(&code)
		file, err := archive.Create("app.py")
		if err == nil {
			_, err = file.Write([]byte(source))
		}
		if err == nil {
			err = archive.Close()
		}
		if err == nil {
			err = functions.save(&LambdaFunction{Name: name, Region: "us-east-1", Role: "arn:aws:iam::000000000000:role/executor", Handler: "app.handler", Timeout: 25, Code: code.Bytes()}, true, "")
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	save("grader", httpGrader)
	save("application", httpApplication)
	permissions, err := NewLambdaPermissionStore(db.Database())
	if err != nil {
		t.Fatal(err)
	}
	api, err := NewAPIGatewayStore(db.Database())
	if err != nil {
		t.Fatal(err)
	}
	metadata, err := api.CreateAPI(ctx, "us-east-1", "graded", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := api.CreateResource(ctx, "us-east-1", metadata.ID, metadata.RootResourceID, "{proxy+}")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = api.PutMethod(ctx, "us-east-1", metadata.ID, proxy.ID, "ANY", nil); err != nil {
		t.Fatal(err)
	}
	if _, err = api.PutIntegration(ctx, "us-east-1", metadata.ID, proxy.ID, "ANY", "arn:aws:apigateway:us-east-1:lambda:path/2015-03-31/functions/"+lambdaARN("us-east-1", "application")+"/invocations"); err != nil {
		t.Fatal(err)
	}
	deployment, err := api.CreateDeployment(ctx, "us-east-1", metadata.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = api.CreateStage(ctx, "us-east-1", metadata.ID, "prod", deployment.ID, nil); err != nil {
		t.Fatal(err)
	}
	if _, err = permissions.Add(ctx, "us-east-1", "application", "api", "apigateway.amazonaws.com", "lambda:InvokeFunction", "arn:aws:execute-api:us-east-1:000000000000:"+metadata.ID+"/*/*/*", ""); err != nil {
		t.Fatal(err)
	}
	if _, err = functions.runner(ctx); err != nil {
		t.Fatal(err)
	}
	return &Gateway{Store: db, Identities: identities, Lambdas: functions, APIGateway: api, LambdaPermissions: permissions}, "https://" + metadata.ID + ".execute-api.us-east-1.amazonaws.com/prod"
}

func (g *Gateway) testGrade(t *testing.T, requests ...[]any) [][]any {
	t.Helper()
	function, err := g.Lambdas.get("us-east-1", "grader")
	if err != nil {
		t.Fatal(err)
	}
	event, _ := json.Marshal(requests)
	runner, err := g.Lambdas.runner(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	result, err := runner.Run(t.Context(), g.savedInvocation(function, event, 25*time.Second))
	var answers [][]any
	if err != nil || result.FunctionError || json.Unmarshal(result.Payload, &answers) != nil || len(answers) != len(requests) {
		t.Errorf("grader: %v %s", err, result.Payload)
		return make([][]any, len(requests))
	}
	return answers
}

func TestGuestHTTPReachesOnlyLocalStages(t *testing.T) {
	g, stage := lambdaHTTPFixture(t)
	none := map[string]string{}
	answers := g.testGrade(t,
		[]any{stage + "/v1/item?a=1&a=2", "POST", `{"x":1}`, map[string]string{"Authorization": "Bearer app", "Cookie": "simulator=1", "X-Simulator-Principal": "Administrator"}, 20},
		[]any{stage + "/v1/item", "GET", nil, none, 20},
		[]any{stage + "/nested", "GET", nil, none, 20},
		[]any{stage + "/redirect?to=http://169.254.169.254/latest/meta-data/", "GET", nil, none, 20},
		[]any{stage + "/large", "GET", nil, none, 20},
		[]any{stage + "/slow", "GET", nil, none, 1},
	)
	if got := answers[0]; got[0] != 200.0 || got[1] != `{"method": "POST", "path": "/v1/item", "body": "{\"x\":1}", "query": {"a": "2"}, "leaked": [], "role": "application"}` || got[2].(map[string]any)["X-Kind"] != "app" {
		t.Error("answer", got)
	}
	if got := answers[1]; got[0] != 401.0 || !strings.Contains(got[1].(string), `"method": "GET"`) {
		t.Error("HTTPError must keep the status and body", got)
	}
	if got := answers[2]; got[0] != 200.0 || !strings.Contains(got[1].(string), "reaches only") {
		t.Error("a function behind a guest request has no HTTP of its own", got)
	}
	if got := answers[3]; got[0] != 0.0 || got[1] != "ConnectionRefusedError" {
		t.Error("redirect to metadata", got)
	}
	if got := answers[4]; got[0] != -1.0 || !strings.Contains(got[2].(string), "at most 40 KiB") {
		t.Error("large answer", got)
	}
	if got := answers[5]; got[0] != -1.0 || got[1] != "TimeoutError" {
		t.Error("timeout of the caller", got)
	}
	refused := []string{"http://127.0.0.1:4566/_simulator/v1/capabilities", "https://169.254.169.254/latest/meta-data/", "https://example.com/", "https://abcdefghij.execute-api.us-east-1.amazonaws.com/prod/ok",
		strings.Replace(stage, "https", "http", 1) + "/ok", strings.Replace(stage, "us-east-1", "us-west-2", 1) + "/ok", strings.Replace(stage, ".com", ".com:8443", 1) + "/ok", strings.Replace(stage, "https://", "https://user@example.com:443/", 1)}
	var requests [][]any
	for _, url := range refused {
		requests = append(requests, []any{url, "GET", nil, none, 5})
	}
	for i, got := range g.testGrade(t, requests...) {
		if got == nil || got[0] != 0.0 || got[1] != "ConnectionRefusedError" {
			t.Error(refused[i], got)
		}
	}
}

// Two graders hold both ordinary sandboxes while each waits for the same API.
func TestGuestHTTPConcurrentGradersDoNotWaitForEachOther(t *testing.T) {
	g, stage := lambdaHTTPFixture(t)
	ask := []any{stage + "/v1/item", "GET", nil, map[string]string{"Authorization": "Bearer app"}, 20}
	var graders sync.WaitGroup
	for range 2 {
		graders.Go(func() {
			for _, got := range g.testGrade(t, ask, ask, ask) {
				if got == nil || got[0] != 200.0 {
					t.Error(got)
				}
			}
		})
	}
	graders.Wait()
}

func TestGuestHTTPWireAndBudget(t *testing.T) {
	g, stage := lambdaHTTPFixture(t)
	host := strings.Split(stage, "/")[2]
	function := LambdaFunction{Name: "grader", Region: "us-east-1", Role: "arn:aws:iam::000000000000:role/executor"}
	send := func(exchange func(context.Context, json.RawMessage) (json.RawMessage, error), host, raw string) string {
		t.Helper()
		message, _ := json.Marshal(map[string]any{"service": "http", "operation": "Send", "scheme": "https", "host": host, "port": 443, "timeout": 5, "request": []byte(raw)})
		reply, err := exchange(t.Context(), message)
		if err != nil {
			t.Fatal(err)
		}
		var answer struct {
			Result struct{ Response []byte }
			Error  struct{ Code string }
		}
		if err = json.Unmarshal(reply, &answer); err != nil {
			t.Fatal(err)
		}
		return answer.Error.Code + strings.SplitN(string(answer.Result.Response), "\r\n", 2)[0]
	}
	exchange := g.lambdaExchange(function, "us-east-1")
	for name, raw := range map[string]string{
		"other host":    "GET /prod/ok HTTP/1.1\r\nHost: example.com\r\n\r\n",
		"second":        "GET /prod/ok HTTP/1.1\r\nHost: " + host + "\r\n\r\nGET /prod/ok HTTP/1.1\r\nHost: " + host + "\r\n\r\n",
		"absolute form": "GET https://example.com/prod/ok HTTP/1.1\r\nHost: " + host + "\r\n\r\n",
		"too large":     "POST /prod/ok HTTP/1.1\r\nHost: " + host + "\r\nContent-Length: 41000\r\n\r\n" + strings.Repeat("x", 41000),
		"not HTTP":      base64.StdEncoding.EncodeToString([]byte(host)),
	} {
		if got := send(exchange, host, raw); got != guesthttp.Failed {
			t.Error(name, got)
		}
	}
	missing := "GET /missing/ok HTTP/1.1\r\nHost: " + host + "\r\n\r\n"
	if got := send(exchange, host, missing); got != "HTTP/1.1 404 "+http.StatusText(404) {
		t.Fatal("unknown stage", got)
	}
	for range lambdaHTTPRequests - 1 {
		send(exchange, host, missing)
	}
	if got := send(exchange, host, missing); got != guesthttp.Refused {
		t.Fatal("request budget", got)
	}
	if got := send(g.lambdaExchange(LambdaFunction{Region: "us-east-1", Role: function.Role}, "us-east-1"), host, missing); got != guesthttp.Refused {
		t.Fatal("a run that is not a saved function", got)
	}
}
