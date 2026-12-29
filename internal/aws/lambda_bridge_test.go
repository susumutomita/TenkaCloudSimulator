package aws

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/cfncallback"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func TestLambdaCapabilityUsesSavedRoleAndNativeState(t *testing.T) {
	db, s := s3TestState(t)
	parameters, err := NewParameterStore(db.Database())
	if err != nil {
		t.Fatal(err)
	}
	identities := core.NewIdentities(db)
	policy, err := core.ParsePolicy([]byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["ssm:GetParameter","ssm:GetParameters"],"Resource":"arn:aws:ssm:us-east-1:000000000000:parameter/own/*"},{"Effect":"Allow","Action":["s3:GetObject","s3:PutObject","s3:DeleteObject"],"Resource":["arn:aws:s3:::versions-test/*","arn:aws:s3:::2015-03-31/*"]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err = identities.Set("executor", policy); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{"/own/value": "safe-value", "/private/value": "private-dummy"} {
		if _, err = parameters.Put("us-east-1", name, "String", value, nil, false); err != nil {
			t.Fatal(err)
		}
	}
	if err = s.Create("2015-03-31", "us-east-1"); err != nil {
		t.Fatal(err)
	}
	gateway := &Gateway{Store: db, S3: s, Parameters: parameters, Identities: identities}
	invoke := gateway.lambdaExchange(LambdaFunction{Region: "us-east-1", Role: "arn:aws:iam::000000000000:role/executor"}, "us-east-1")
	call := func(service, op string, args map[string]any) map[string]any {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"service": service, "operation": op, "parameters": args})
		data, err := invoke(context.Background(), body)
		if err != nil {
			t.Fatal(err)
		}
		var result map[string]any
		if json.Unmarshal(data, &result) != nil {
			t.Fatal(string(data))
		}
		return result
	}
	got := call("ssm", "GetParameter", map[string]any{"Name": "/own/value"})
	if !strings.Contains(string(mustBridgeJSON(t, got)), "safe-value") {
		t.Fatal(got)
	}
	denied := call("ssm", "GetParameter", map[string]any{"Name": "/private/value"})
	if denied["error"].(map[string]any)["status"] != float64(403) || strings.Contains(string(mustBridgeJSON(t, denied)), "private-dummy") {
		t.Fatal(denied)
	}
	for _, key := range []string{"incident.json", "nested/../literal.txt", "functions/other/configuration"} {
		bucket := "versions-test"
		if strings.HasPrefix(key, "functions/") {
			bucket = "2015-03-31"
		}
		put := call("s3", "PutObject", map[string]any{"Bucket": bucket, "Key": key, "Body": base64.StdEncoding.EncodeToString([]byte("from-guest")), "ContentType": "text/plain"})
		if put["error"] != nil {
			t.Fatal(put)
		}
		native, err := s.Get(bucket, key, "")
		if err != nil || string(native.Data) != "from-guest" {
			t.Fatal(native, err)
		}
		get := call("s3", "GetObject", map[string]any{"Bucket": bucket, "Key": key})
		if get["error"] != nil || get["result"].(map[string]any)["Body"] != base64.StdEncoding.EncodeToString([]byte("from-guest")) {
			t.Fatal(get)
		}
		if deleted := call("s3", "DeleteObject", map[string]any{"Bucket": bucket, "Key": key}); deleted["error"] != nil {
			t.Fatal(deleted)
		}
		if _, err = s.Get(bucket, key, ""); core.Code(err) != "NoSuchKey" {
			t.Fatal(err)
		}
	}
	for _, args := range []map[string]any{{"Bucket": "other-bucket", "Key": "private"}, {"Bucket": "versions-test", "Key": "x", "principal": "simulator-admin"}} {
		if got = call("s3", "GetObject", args); got["error"] == nil {
			t.Fatal(got)
		}
	}
	multiple := call("ssm", "GetParameters", map[string]any{"Names": []string{"/own/value"}})
	if multiple["error"] != nil {
		t.Fatal(multiple)
	}
	names := []string{"/own/escaped-a", "/own/escaped-b", "/own/escaped-c"}
	for _, name := range names {
		if _, err := parameters.Put("us-east-1", name, "String", strings.Repeat("\x01", 4096), nil, false); err != nil {
			t.Fatal(err)
		}
	}
	largeSSM := call("ssm", "GetParameters", map[string]any{"Names": names})
	failure := largeSSM["error"].(map[string]any)
	if failure["code"] != "EntityTooLarge" || !strings.Contains(failure["message"].(string), "48 KiB") || largeSSM["result"] != nil {
		t.Fatal("oversized encoded SSM values did not produce the documented transport error", largeSSM)
	}
	deniedMultiple := call("ssm", "GetParameters", map[string]any{"Names": []string{"/own/value", "/private/value"}})
	if deniedMultiple["error"] == nil || strings.Contains(string(mustBridgeJSON(t, deniedMultiple)), "safe-value") {
		t.Fatal(deniedMultiple)
	}
	for _, size := range []int{40 << 10, 64 << 10} {
		if _, err = s.Put("versions-test", "large.bin", "application/octet-stream", []byte(strings.Repeat("x", size)), "", ""); err != nil {
			t.Fatal(err)
		}
		result := call("s3", "GetObject", map[string]any{"Bucket": "versions-test", "Key": "large.bin"})
		if result["error"].(map[string]any)["code"] != "EntityTooLarge" {
			t.Fatal(result)
		}
	}
	oversized := call("s3", "PutObject", map[string]any{"Bucket": "versions-test", "Key": "new.bin", "Body": base64.StdEncoding.EncodeToString([]byte(strings.Repeat("x", (32<<10)+1)))})
	if oversized["error"] == nil {
		t.Fatal("oversized SDK write succeeded")
	}
	if _, err = s.Get("versions-test", "new.bin", ""); core.Code(err) != "NoSuchKey" {
		t.Fatal("rejected write left data", err)
	}
	for _, versioned := range []bool{false, true} {
		if versioned {
			s3Enable(t, s, "Enabled")
		}
		if _, err = s.Put("versions-test", "empty-version.txt", "text/plain", []byte("must remain"), "", ""); err != nil {
			t.Fatal(err)
		}
		for _, op := range []string{"GetObject", "DeleteObject"} {
			rejected := call("s3", op, map[string]any{"Bucket": "versions-test", "Key": "empty-version.txt", "VersionId": ""})
			if rejected["error"] == nil {
				t.Fatal("empty explicit selector accepted", op, rejected)
			}
			stored, err := s.Get("versions-test", "empty-version.txt", "")
			if err != nil || string(stored.Data) != "must remain" {
				t.Fatal("invalid selector mutated current object", err)
			}
		}
	}
	s3Enable(t, s, "Enabled")
	putVersion := call("s3", "PutObject", map[string]any{"Bucket": "versions-test", "Key": "version.txt", "Body": base64.StdEncoding.EncodeToString([]byte("retained"))})
	version := putVersion["result"].(map[string]any)["VersionId"]
	marker := call("s3", "DeleteObject", map[string]any{"Bucket": "versions-test", "Key": "version.txt"})
	if marker["result"].(map[string]any)["DeleteMarker"] != true {
		t.Fatal(marker)
	}
	deniedVersion := call("s3", "DeleteObject", map[string]any{"Bucket": "versions-test", "Key": "version.txt", "VersionId": version})
	if deniedVersion["error"].(map[string]any)["status"] != float64(403) {
		t.Fatal("DeleteObject granted DeleteObjectVersion", deniedVersion)
	}
	policy.Statement = append(policy.Statement, core.Statement{Effect: "Allow", Action: []string{"s3:GetObjectVersion"}, Resource: []string{"arn:aws:s3:::versions-test/*"}})
	if err = identities.Set("executor", policy); err != nil {
		t.Fatal(err)
	}
	readVersion := call("s3", "GetObject", map[string]any{"Bucket": "versions-test", "Key": "version.txt", "VersionId": version})
	if readVersion["result"].(map[string]any)["Body"] != base64.StdEncoding.EncodeToString([]byte("retained")) {
		t.Fatal(readVersion)
	}
	unavailable := (&Gateway{}).lambdaExchange(LambdaFunction{Region: "us-east-1", Role: "arn:aws:iam::000000000000:role/executor"}, "us-east-1")
	unavailableResponse, err := unavailable(context.Background(), json.RawMessage(`{"service":"ssm","operation":"GetParameter","parameters":{"Name":"/own/value"}}`))
	if err != nil || !strings.Contains(string(unavailableResponse), "ServiceException") {
		t.Fatal(string(unavailableResponse), err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = invoke(canceled, json.RawMessage(`{}`)); err != context.Canceled {
		t.Fatal(err)
	}

	for _, body := range []string{`null`, `[]`, `{`, `{"service":"ssm","operation":"GetParameter","parameters":null}`, `{"service":"ssm","operation":"GetParameter","parameters":{},"principal":"simulator-admin"}`, `{"service":"ssm","operation":"GetParameter","region":"eu-west-1","parameters":{}}`, `{"service":"iam","operation":"CreateRole","parameters":{}}`, `{"service":"s3","operation":"PutObject","parameters":{"Bucket":"versions-test","Key":"x","Body":"invalid-base64"}}`} {
		reply, err := invoke(context.Background(), json.RawMessage(body))
		if err != nil || !strings.Contains(string(reply), `"error"`) {
			t.Fatal(body, string(reply), err)
		}
	}
	for _, function := range []LambdaFunction{{Region: "us-east-1"}, {Region: "us-east-1", Role: "arn:aws:iam::000000000000:role/simulator-admin"}, {Region: "eu-west-1", Role: "arn:aws:iam::000000000000:role/executor"}} {
		reply, err := gateway.lambdaExchange(function, "us-east-1")(context.Background(), json.RawMessage(`{}`))
		if err != nil || !strings.Contains(string(reply), "AccessDeniedException") {
			t.Fatal(string(reply), err)
		}
	}
}
func mustBridgeJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestLambdaCapabilityIgnoresCallerSessionContext(t *testing.T) {
	db, s := s3TestState(t)
	parameters, err := NewParameterStore(db.Database())
	if err != nil {
		t.Fatal(err)
	}
	identities := core.NewIdentities(db)
	policy, err := core.ParsePolicy([]byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"ssm:GetParameter","Resource":"arn:aws:ssm:us-east-1:000000000000:parameter/own/*"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err = identities.Set("executor", policy); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{"/own/value": "safe-value", "/private/value": "private-dummy"} {
		if _, err = parameters.Put("us-east-1", name, "String", value, nil, false); err != nil {
			t.Fatal(err)
		}
	}
	gateway := &Gateway{Store: db, S3: s, Parameters: parameters, Identities: identities}
	invoke := gateway.lambdaExchange(LambdaFunction{Region: "us-east-1", Role: "arn:aws:iam::000000000000:role/executor"}, "us-east-1")
	read := func(ctx context.Context, name string) string {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"service": "ssm", "operation": "GetParameter", "parameters": map[string]string{"Name": name}})
		data, err := invoke(ctx, body)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	// A caller that may read everything must not lend that authority to the function.
	everything := core.Policy{Version: "2012-10-17", Statement: core.Statements{{Effect: "Allow", Action: core.StringList{"*"}, Resource: core.StringList{"*"}}}}
	broad := context.WithValue(context.Background(), sdkPolicyContextKey{}, everything)
	broad = context.WithValue(broad, sdkIdentityContextKey{}, SDKIdentity{Principal: "caller"})
	if got := read(broad, "/private/value"); !strings.Contains(got, "AccessDenied") || strings.Contains(got, "private-dummy") {
		t.Fatal("caller session policy replaced the execution role", got)
	}
	// A caller that may read nothing, or is bound to one console parameter or one
	// terminal target, does not narrow the function's own role either.
	narrow := context.WithValue(context.Background(), sdkPolicyContextKey{}, core.Policy{Version: "2012-10-17"})
	narrow = context.WithValue(narrow, consoleParameterBoundaryKey{}, consoleParameterBoundary{name: "/other", region: "us-east-1", arn: "arn:aws:ssm:us-east-1:000000000000:parameter/other"})
	narrow = context.WithValue(narrow, terminalBoundaryKey{}, terminalBoundary{"us-east-1", "i-other"})
	if got := read(narrow, "/own/value"); !strings.Contains(got, "safe-value") {
		t.Fatal("caller session boundary replaced the execution role", got)
	}
	canceled, cancel := context.WithCancel(broad)
	cancel()
	if _, err = invoke(canceled, json.RawMessage(`{}`)); err != context.Canceled {
		t.Fatal("cancellation did not reach the capability", err)
	}
	deadline, stop := context.WithTimeout(broad, time.Hour)
	defer stop()
	scoped := executionRoleContext{deadline}
	if scoped.Value(sdkPolicyContextKey{}) != nil || scoped.Value(sdkIdentityContextKey{}) != nil || scoped.Done() != deadline.Done() {
		t.Fatal("execution-role context kept caller values or lost cancellation")
	}
	if when, ok := scoped.Deadline(); !ok || when.IsZero() {
		t.Fatal("execution-role context lost the invocation deadline")
	}
}

func TestStackS3RequestIsScopedToDirectLambdaWrites(t *testing.T) {
	ctx := context.WithValue(t.Context(), sdkIdentityContextKey{}, SDKIdentity{Principal: "caller"})
	ctx = context.WithValue(ctx, stackS3RequestKey{}, cfncallback.Request{LogicalID: "Parent"})
	request := cfncallback.Request{
		Ref:  cfncallback.Ref{StackID: "stack", RequestID: "request", InvocationID: "invocation"},
		Type: "Create", LogicalID: "Seed",
	}
	f := LambdaFunction{Name: "seed", Role: "arn:aws:iam::000000000000:role/executor", Region: "us-east-1"}
	exchange := (&Gateway{}).stackFunctionExchange(f, request)
	forged := json.RawMessage(`{"service":"s3","operation":"DeleteObject","parameters":{"Bucket":"versions-test","Key":"object"},"LogicalResourceId":"Other"}`)
	if reply, err := exchange(ctx, forged); err != nil || !strings.Contains(string(reply), `"code":"InvalidRequest"`) {
		t.Fatal("guest ownership field was not refused", string(reply), err)
	}
	for _, op := range []string{"PutObject", "DeleteObject", "DeleteObjects"} {
		write := lambdaSDKContext(ctx, "s3", op, &request)
		if got, ok := stackS3Request(write); !ok || got != request || write.Done() != ctx.Done() {
			t.Fatalf("%s lost its stack request or cancellation", op)
		}
		if _, ok := SDKIdentityFromContext(write); ok {
			t.Fatal("custom resource kept caller identity")
		}
		for _, other := range []context.Context{
			lambdaSDKContext(write, "s3", op, nil),
			lambdaSDKContext(ctx, "s3", "GetObject", &request),
			lambdaSDKContext(ctx, "ssm", "GetParameter", &request),
			executionRoleContext{write},
		} {
			if _, ok := stackS3Request(other); ok {
				t.Fatal("unrelated request inherited custom resource ownership")
			}
		}
	}
}

// The role of the function decides about each key, and an answer that would not
// fit one exchange comes with fewer keys.
func TestLambdaListsAndDeletesObjects(t *testing.T) {
	db, s := s3TestState(t)
	identities := core.NewIdentities(db)
	policy, err := core.ParsePolicy([]byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:ListBucket","Resource":"arn:aws:s3:::versions-test"},{"Effect":"Allow","Action":["s3:DeleteObject","s3:DeleteObjectVersion"],"Resource":"arn:aws:s3:::versions-test/own/*"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err = identities.Set("executor", policy); err != nil {
		t.Fatal(err)
	}
	if err = s.Create("other-bucket", "us-east-1"); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"own/a<b>&c", "own/b", "own/sub/c", "private"} {
		if _, err = s.Put("versions-test", key, "text/plain", []byte("x"), "", ""); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 90 {
		if _, err = s.Put("versions-test", fmt.Sprintf("z%02d%s", i, strings.Repeat("&", 1000)), "text/plain", nil, "", ""); err != nil {
			t.Fatal(err)
		}
		if _, err = s.Put("versions-test", fmt.Sprintf("y%02d%s", i, strings.Repeat(`\`, 1000)), "text/plain", nil, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	gateway := &Gateway{Store: db, S3: s, Identities: identities}
	invoke := gateway.lambdaExchange(LambdaFunction{Region: "us-east-1", Role: "arn:aws:iam::000000000000:role/executor"}, "us-east-1")
	for _, tc := range []struct{ op, parameters, want string }{
		{"ListObjectsV2", `{"Bucket":"versions-test","Prefix":"own/","Delimiter":"/","MaxKeys":5}`, `"CommonPrefixes":[{"Prefix":"own/sub/"}],"Contents":[{"Key":"own/a<b>&c","LastModified":"`},
		{"ListObjectsV2", `{"Bucket":"versions-test","StartAfter":"own/b","MaxKeys":1}`, `"IsTruncated":true,"KeyCount":1,"Name":"versions-test","NextContinuationToken":"`},
		{"ListObjectsV2", `{"Bucket":"versions-test","MaxKeys":0}`, `{"result":{"IsTruncated":false,"KeyCount":0,"Name":"versions-test","Prefix":"","ResponseMetadata":{"HTTPStatusCode":200}}}`},
		{"ListObjectsV2", `{"Bucket":"versions-test","MaxKeys":1001}`, `"code":"InvalidArgument"`},
		{"ListObjectsV2", `{"Bucket":"versions-test","MaxKeys":-1}`, `"code":"InvalidArgument"`},
		{"ListObjectsV2", `{"Bucket":"versions-test","FetchOwner":true}`, `"code":"InvalidRequest"`},
		{"ListObjectsV2", `{"Bucket":"versions-test","Prefix":null}`, `"code":"InvalidRequest"`},
		{"ListObjectsV2", `{"Bucket":"other-bucket"}`, `"code":"AccessDenied"`},
		{"DeleteObjects", `{"Bucket":"versions-test","Delete":{"Objects":[{"Key":"own/b","ETag":"x"}]}}`, `"code":"InvalidRequest"`},
		{"DeleteObjects", `{"Bucket":"versions-test","Delete":{"Objects":[]}}`, `"code":"MalformedXML"`},
		{"DeleteObjects", `{"Bucket":"versions-test","Delete":{"Objects":[{"Key":"own/b","VersionId":""}]}}`, `"code":"InvalidArgument"`},
		{"DeleteObjects", `{"Bucket":"versions-test","Delete":{"Quiet":true,"Objects":[{"Key":"own/b"}]}}`, `{"result":{"ResponseMetadata":{"HTTPStatusCode":200}}}`},
		{"DeleteObjects", `{"Bucket":"versions-test","Delete":{"Objects":[{"Key":"own/a<b>&c","VersionId":"null"},{"Key":"private"}]}}`,
			`{"result":{"Deleted":[{"Key":"own/a<b>&c","VersionId":"null"}],"Errors":[{"Key":"private","Code":"AccessDenied","Message":"Access Denied"}],"ResponseMetadata":{"HTTPStatusCode":200}}}`},
		{"ListObjectsV2", `{"Bucket":"versions-test","Prefix":"own/"}`, `"Contents":[{"Key":"own/sub/c",`},
		{"DeleteObjects", `{"Bucket":"versions-test","Delete":{"Objects":[{"Key":"own/\u0001"}]}}`, `"code":"InvalidRequest"`},
		{"ListObjectsV2", `{"Bucket":"versions-test","Prefix":"z"}`, `"IsTruncated":true,"KeyCount":6,`},
		{"ListObjectsV2", `{"Bucket":"versions-test","Prefix":"y"}`, `"IsTruncated":true,"KeyCount":12,`}, // shorter in XML than in JSON
	} {
		got, err := invoke(t.Context(), json.RawMessage(`{"service":"s3","operation":"`+tc.op+`","parameters":`+tc.parameters+`}`))
		if err != nil || !strings.Contains(string(got), tc.want) || len(got) > 64<<10 {
			t.Errorf("%s %s: %d bytes, %.400s %v", tc.op, tc.parameters, len(got), got, err)
		}
	}
}
