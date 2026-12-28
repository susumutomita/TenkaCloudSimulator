package aws

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

const functionURLTemplate = `Resources:
  Role:
    Type: AWS::IAM::Role
    Properties:
      AssumeRolePolicyDocument: ` + lambdaServiceTrust + `
      ManagedPolicyArns: ['arn:aws:iam::aws:policy/service-role/AWSLambdaBasicExecutionRole']
  Function:
    Type: AWS::Lambda::Function
    Properties:
      Runtime: python3.12
      Handler: index.handler
      Timeout: 10
      Role: !GetAtt Role.Arn
      Code: {ZipFile: "def handler(event, context):\n  import time\n  time.sleep(2 if event['rawPath'] == '/slow' else 0)\n  return event['nothing'] if event['rawPath'] == '/error' else event"}
  Url:
    Type: AWS::Lambda::Url
    Properties: {TargetFunctionArn: !GetAtt Function.Arn, AuthType: NONE}
  UseUrl:
    Type: AWS::Lambda::Permission
    Properties: {FunctionName: !Ref Function, Action: 'lambda:InvokeFunctionUrl', Principal: '*', FunctionUrlAuthType: NONE}
  RunFunction:
    Type: AWS::Lambda::Permission
    Properties: {FunctionName: !Ref Function, Action: 'lambda:InvokeFunction', Principal: '*', InvokedViaFunctionUrl: true}
Outputs:
  Url: {Value: !GetAtt Url.FunctionUrl}
  Arn: {Value: !Ref Url}
`

// A stack creates a URL that runs its function for everyone, only while the
// resource policy grants both actions, and takes the URL away with it.
func TestFunctionURLOfAStack(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	db, functions, identities := lambdaState(t)
	permissions, err := NewLambdaPermissionStore(db.Database())
	if err != nil {
		t.Fatal(err)
	}
	stacks, err := NewStackStore(db.Database())
	if err != nil {
		t.Fatal(err)
	}
	gateway := &Gateway{Store: db, Identities: identities, Lambdas: functions, LambdaPermissions: permissions, Stacks: stacks}
	record := cfnIAMCompile(t, functionURLTemplate)
	if err = stacks.Create(record); err != nil {
		t.Fatal(err)
	}
	address, err := url.Parse(record.Outputs["Url"])
	id, zone, _ := strings.Cut(address.Host, ".")
	if err != nil || !lambdaURLID.MatchString(id) || zone != "lambda-url.us-east-1.on.aws" || !strings.HasPrefix(record.Outputs["Arn"], "arn:aws:lambda:us-east-1:") {
		t.Fatal(record.Outputs, err)
	}
	name := stackPermissionFunction("us-east-1", record.Outputs["Arn"])
	send := func(method, target, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, target, strings.NewReader(body)).WithContext(ctx)
		r.Header.Set("Cookie", "local=secret")
		r.Header.Set("Content-Type", "application/json")
		if strings.HasPrefix(target, lambdaURLAPI) {
			r.Header.Set("X-Simulator-Service", "lambda")
		}
		w := httptest.NewRecorder()
		gateway.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatal(method, target, w.Code, w.Body.String())
		}
		return w
	}
	if _, err = functions.runner(ctx); err != nil {
		t.Fatal(err)
	}
	local := lambdaURLTraffic + "us-east-1/" + id
	answer := send("POST", local+"/a%20b?x=1&x=2", `{"k":1}`, 200)
	var event struct {
		Version, RawPath, Body string
		Headers                map[string]string
		QueryStringParameters  map[string]string
		RequestContext         struct {
			AccountID, DomainName string
			HTTP                  struct{ Method string }
		}
	}
	if err = json.Unmarshal(answer.Body.Bytes(), &event); err != nil || event.Version != "2.0" || event.RawPath != "/a%20b" || event.Body != `{"k":1}` || event.QueryStringParameters["x"] != "1,2" ||
		event.RequestContext.AccountID != "anonymous" || event.RequestContext.DomainName != address.Host || event.RequestContext.HTTP.Method != "POST" || event.Headers["cookie"] != "" {
		t.Fatal(answer.Body.String(), err)
	}
	if answer.Header().Get("Content-Type") != "application/octet-stream" {
		t.Fatal("the answer of a function can run on the origin of the console", answer.Header())
	}
	send("GET", local+"/error", "", 502)
	send("GET", local+"/?a=1;b=2", "", 400)
	// The server gives up before a slow function does, except for its answer.
	server := httptest.NewUnstartedServer(gateway)
	server.Config.WriteTimeout = time.Second
	server.Start()
	defer server.Close()
	slow, err := http.Get(server.URL + local + "/slow")
	if err != nil {
		t.Fatal(err)
	}
	if slow.Body.Close(); slow.StatusCode != 200 {
		t.Fatal(slow.Status)
	}
	configuration := lambdaURLAPI + "/" + name + "/url"
	if !strings.Contains(send("GET", configuration, "", 200).Body.String(), record.Outputs["Url"]) {
		t.Fatal("the API does not know the URL of the stack")
	}
	send("POST", configuration, `{"AuthType":"NONE"}`, 409)
	send("POST", configuration, `{"AuthType":"AWS_IAM"}`, 501)
	send("POST", configuration, `{"AuthType":"NONE","Cors":{}}`, 400)
	policy, _, err := permissions.Policy(ctx, "us-east-1", name)
	if err != nil || len(policy.Statement) != 2 {
		t.Fatal(policy, err)
	}
	for _, statement := range policy.Statement {
		if err = permissions.Remove(ctx, "us-east-1", name, statement.Sid, ""); err != nil {
			t.Fatal(err)
		}
		send("GET", local+"/a%20b", "", 403)
		grant := lambdaGrant{Principal: "*", Action: statement.Action, FunctionURLAuthType: statement.Condition["StringEquals"]["lambda:FunctionUrlAuthType"], InvokedViaFunctionURL: statement.Condition["Bool"] != nil}
		if _, err = permissions.add(ctx, "us-east-1", name, statement.Sid, grant, ""); err != nil {
			t.Fatal(err)
		}
	}
	send("GET", local+"/a%20b", "", 200)
	second, err := compileStack("us-east-1", "second", "Resources:\n  Url:\n    Type: AWS::Lambda::Url\n    Properties: {TargetFunctionArn: "+name+", AuthType: NONE}\n", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	var refused ssmFailure
	if err = stacks.Create(second); !errors.As(err, &refused) || refused.code != "AlreadyExistsException" {
		t.Fatal("two stacks own one function URL", err)
	}
	// A URL that goes away while the request arrives runs nothing.
	late := httptest.NewRequest("POST", local+"/a%20b", readerFunc(func([]byte) (int, error) {
		send("DELETE", configuration, "", 204)
		return 0, io.EOF
	})).WithContext(ctx)
	w := httptest.NewRecorder()
	if gateway.ServeHTTP(w, late); w.Code != 404 {
		t.Fatal(w.Code, w.Body.String())
	}
	// A URL made by hand in place of the one of the stack is not the stack's to delete.
	send("POST", configuration, `{"AuthType":"NONE"}`, 201)
	if err = stacks.Delete("us-east-1", record.ID); err == nil {
		t.Fatal("the stack deleted a function URL that it did not create")
	}
	send("DELETE", configuration, "", 204)
	if err = stacks.Delete("us-east-1", record.ID); err != nil {
		t.Fatal(err)
	}
	send("GET", local+"/a%20b", "", 404)
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(data []byte) (int, error) { return f(data) }

// Everyone may get nothing but a function URL, and only settings that the
// simulator serves are stored.
func TestFunctionURLRefusesWhatItCannotServe(t *testing.T) {
	for _, change := range [][2]string{
		{"AuthType: NONE}", "AuthType: AWS_IAM}"},
		{"AuthType: NONE}\n  UseUrl", "AuthType: NONE, InvokeMode: RESPONSE_STREAM}\n  UseUrl"},
		{"AuthType: NONE}\n  UseUrl", "AuthType: NONE, Cors: {AllowOrigins: ['*']}}\n  UseUrl"},
		{", FunctionUrlAuthType: NONE", ""},
		{", InvokedViaFunctionUrl: true", ""},
		{"InvokedViaFunctionUrl: true", "InvokedViaFunctionUrl: false"},
		{"Principal: '*', InvokedViaFunctionUrl", "Principal: '000000000000', InvokedViaFunctionUrl"},
		{"InvokedViaFunctionUrl: true", "InvokedViaFunctionUrl: true, SourceArn: 'arn:aws:s3:::bucket'"},
	} {
		body := strings.Replace(functionURLTemplate, change[0], change[1], 1)
		if body == functionURLTemplate {
			t.Fatal("the change does not apply", change)
		}
		if _, err := compileStack("us-east-1", "refused", body, nil, "CAPABILITY_NAMED_IAM"); err == nil {
			t.Error("accepted", change[1])
		}
	}
	for payload, want := range map[string]struct {
		status int
		body   string
	}{
		`"text"`:             {200, `"text"`},
		`{"a":1}`:            {200, `{"a":1}`},
		`{"statusCode":404}`: {404, ""},
		`{"statusCode":201,"body":"aGk=","isBase64Encoded":true,"cookies":["a=b"]}`: {201, "hi"},
		`{"statusCode":"200"}`:                                 {},
		`{"statusCode":200,"cookies":"a=b"}`:                   {},
		`{"statusCode":200,"body":"*","isBase64Encoded":true}`: {},
		`{"statusCode":200,"multiValueHeaders":{"a":["b"]}}`:   {},
	} {
		response, err := lambdaURLResponse([]byte(payload))
		if (err != nil) != (want.status == 0) || response.StatusCode != want.status || response.Body != want.body {
			t.Error(payload, response, err)
		}
	}
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	event, err := lambdaURLEvent(r, LambdaURL{}, "/", []byte("a=1"), time.Now())
	if err != nil || !strings.Contains(string(event), `"body":"YT0x"`) || !strings.Contains(string(event), `"isBase64Encoded":true`) {
		t.Fatal(string(event), err)
	}
}
