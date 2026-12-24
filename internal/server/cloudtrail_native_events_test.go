package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// nativeTrail drives the natively served calls that enter the CloudTrail event
// history, and reads the history back through LookupEvents.
type nativeTrail struct {
	t                   *testing.T
	s                   *httptest.Server
	keyID, secret       string
	source, replacement string
}

const allowPublicPolicy = `<PublicAccessBlockConfiguration><BlockPublicAcls>true</BlockPublicAcls><IgnorePublicAcls>true</IgnorePublicAcls><BlockPublicPolicy>false</BlockPublicPolicy></PublicAccessBlockConfiguration>`

func newNativeTrail(t *testing.T) *nativeTrail {
	t.Helper()
	n := &nativeTrail{t: t, s: instance(t), source: "def handler(event, context):\n    return 'before-source'\n", replacement: "def handler(event, context):\n    return 'after-source'\n"}
	lambdaRole(t, n.s)
	n.policy("defender", `{"Effect":"Allow","Action":["lambda:UpdateFunctionCode","iam:UpdateAccessKey","s3:PutBucketPublicAccessBlock"],"Resource":"*"}`)
	n.policy("bystander", `{"Effect":"Allow","Action":"sqs:ListQueues","Resource":"*"}`)
	n.policy("auditor", `{"Effect":"Allow","Action":"cloudtrail:LookupEvents","Resource":"*"}`)
	lambdaCall(t, n.s, "POST", functionRoot, lambdaInput(t, "checkout", n.source), 201, nil)
	status(t, n.s, "PUT", "/practice-records", `<CreateBucketConfiguration><LocationConstraint>ap-northeast-1</LocationConstraint></CreateBucketConfiguration>`, 200, nil)
	n.iam("", url.Values{"Action": {"CreateUser"}, "UserName": {"deployer"}}, 200)
	_, created := n.iam("", url.Values{"Action": {"CreateAccessKey"}, "UserName": {"deployer"}}, 200)
	n.keyID = regexp.MustCompile(`<AccessKeyId>([^<]+)`).FindStringSubmatch(created)[1]
	n.secret = regexp.MustCompile(`<SecretAccessKey>([^<]+)`).FindStringSubmatch(created)[1]
	return n
}

func (n *nativeTrail) policy(principal, statement string) {
	n.t.Helper()
	status(n.t, n.s, "PUT", "/_simulator/v1/iam/principals/"+principal+"/policy", `{"Version":"2012-10-17","Statement":[`+statement+`]}`, 200, nil)
}

func (n *nativeTrail) send(principal, method, path, body string, want int, headers map[string]string) (http.Header, string) {
	n.t.Helper()
	all := map[string]string{"X-Simulator-Principal": principal, "User-Agent": "native-trail/1.0"}
	for k, v := range headers {
		all[k] = v
	}
	resp, data := call(n.t, n.s, method, path, body, all)
	if resp.StatusCode != want {
		n.t.Fatalf("%s %s: want %d got %d %s", method, path, want, resp.StatusCode, data)
	}
	return resp.Header, string(data)
}

func (n *nativeTrail) iam(principal string, input url.Values, want int) (http.Header, string) {
	n.t.Helper()
	input.Set("Version", "2010-05-08")
	return n.send(principal, "POST", "/", input.Encode(), want, map[string]string{"X-Simulator-Service": "iam", "Content-Type": "application/x-www-form-urlencoded"})
}

func (n *nativeTrail) code(principal, function, source string, want int) http.Header {
	n.t.Helper()
	body, _ := json.Marshal(map[string]any{"ZipFile": lambdaZIP(n.t, source)})
	header, _ := n.send(principal, "PUT", functionRoot+"/"+function+"/code", string(body), want, map[string]string{"X-Simulator-Service": "lambda", "Content-Type": "application/json"})
	return header
}

// events returns the native events of a Region, newest first.
func (n *nativeTrail) events(region string) []map[string]any {
	n.t.Helper()
	_, data := n.send("auditor", "POST", "/", `{}`, 200, map[string]string{"Content-Type": "application/x-amz-json-1.1", "X-Simulator-Region": region,
		"X-Amz-Target": "com.amazonaws.cloudtrail.v20131101.CloudTrail_20131101.LookupEvents", "X-Simulator-Service": "cloudtrail"})
	var out struct{ Events []map[string]any }
	if err := json.Unmarshal([]byte(data), &out); err != nil {
		n.t.Fatal(err)
	}
	native := []map[string]any{}
	for _, event := range out.Events {
		if event["EventSource"] != "cloudtrail.amazonaws.com" {
			native = append(native, event)
		}
	}
	return native
}

func (n *nativeTrail) record(event map[string]any) map[string]any {
	n.t.Helper()
	var record map[string]any
	if err := json.Unmarshal([]byte(event["CloudTrailEvent"].(string)), &record); err != nil {
		n.t.Fatal(err)
	}
	return record
}

// check compares everything an investigator reads from one event.
func (n *nativeTrail) check(event map[string]any, source, name, region, principal, code, requestID string, parameters map[string]any, resources ...[2]string) {
	n.t.Helper()
	record := n.record(event)
	wanted := []any{}
	for _, r := range resources {
		wanted = append(wanted, map[string]any{"ResourceType": r[0], "ResourceName": r[1]})
	}
	if event["EventName"] != name || event["EventSource"] != source || event["Username"] != principal || event["ReadOnly"] != "false" || !reflect.DeepEqual(event["Resources"], wanted) {
		n.t.Fatalf("%s: event %v", name, event)
	}
	if record["eventName"] != name || record["eventSource"] != source || record["awsRegion"] != region || record["readOnly"] != false || record["eventID"] != event["EventId"] ||
		record["eventCategory"] != "Management" || record["managementEvent"] != true || record["userAgent"] != "native-trail/1.0" || record["responseElements"] != nil {
		n.t.Fatalf("%s: record %v", name, record)
	}
	if len(parameters) == 0 && record["requestParameters"] != nil || len(parameters) > 0 && !reflect.DeepEqual(record["requestParameters"], any(parameters)) {
		n.t.Fatalf("%s: parameters %v", name, record["requestParameters"])
	}
	if requestID == "" || record["requestID"] != requestID {
		n.t.Fatalf("%s: record names request %v, the response names %q", name, record["requestID"], requestID)
	}
	if got, _ := record["errorCode"].(string); got != code {
		n.t.Fatalf("%s: error code %q, want %q", name, got, code)
	}
	if _, ok := record["errorMessage"]; ok {
		n.t.Fatalf("%s: a native event must not repeat an error message: %v", name, record)
	}
	identity := record["userIdentity"].(map[string]any)
	if identity["type"] != "Unknown" || identity["userName"] != principal || identity["arn"] != nil {
		n.t.Fatalf("%s: identity %v", name, identity)
	}
}

// The three changes are recorded from their real handlers, once each, in the
// Region AWS uses, with the identity, the target and the ID of the response.
func TestCloudTrailRecordsNativeSecurityChanges(t *testing.T) {
	n := newNativeTrail(t)
	if got := n.events("us-east-1"); len(got) != 0 {
		t.Fatalf("setup calls were recorded: %v", got)
	}
	code := n.code("defender", "checkout", n.replacement, 200)
	keys, body := n.iam("defender", url.Values{"Action": {"UpdateAccessKey"}, "UserName": {"deployer"}, "AccessKeyId": {n.keyID}, "Status": {"Inactive"}}, 200)
	if !strings.Contains(body, "<RequestId>"+keys.Get("X-Amzn-RequestId")+"</RequestId>") {
		t.Fatalf("the header and the body name different requests: %v %s", keys, body)
	}
	put, _ := n.send("defender", "PUT", "/practice-records?publicAccessBlock", allowPublicPolicy, 200, nil)
	remove, _ := n.send("defender", "DELETE", "/practice-records?publicAccessBlock", "", 204, nil)

	global := n.events("us-east-1")
	if len(global) != 2 {
		t.Fatalf("us-east-1: %v", global)
	}
	n.check(global[1], "lambda.amazonaws.com", "UpdateFunctionCode20150331v2", "us-east-1", "defender", "", code.Get("X-Amzn-RequestId"),
		map[string]any{"functionName": "checkout"}, [2]string{"AWS::Lambda::Function", "checkout"})
	n.check(global[0], "iam.amazonaws.com", "UpdateAccessKey", "us-east-1", "defender", "", keys.Get("X-Amzn-RequestId"),
		map[string]any{"userName": "deployer", "accessKeyId": n.keyID, "status": "Inactive"}, [2]string{"AWS::IAM::User", "deployer"}, [2]string{"AWS::IAM::AccessKey", n.keyID})
	// The bucket was changed through a request without a Region: the event is in the Region of the bucket.
	tokyo := n.events("ap-northeast-1")
	if len(tokyo) != 2 {
		t.Fatalf("ap-northeast-1: %v", tokyo)
	}
	n.check(tokyo[1], "s3.amazonaws.com", "PutBucketPublicAccessBlock", "ap-northeast-1", "defender", "", put.Get("X-Amz-Request-Id"),
		map[string]any{"bucketName": "practice-records", "PublicAccessBlockConfiguration": map[string]any{"BlockPublicAcls": true, "IgnorePublicAcls": true, "BlockPublicPolicy": false, "RestrictPublicBuckets": false}},
		[2]string{"AWS::S3::Bucket", "practice-records"})
	n.check(tokyo[0], "s3.amazonaws.com", "DeleteBucketPublicAccessBlock", "ap-northeast-1", "defender", "", remove.Get("X-Amz-Request-Id"),
		map[string]any{"bucketName": "practice-records"}, [2]string{"AWS::S3::Bucket", "practice-records"})
}

// A refused change is recorded with its error code and changes nothing. A name
// is recorded only when it names something that exists.
func TestCloudTrailRecordsRefusedNativeSecurityChanges(t *testing.T) {
	n := newNativeTrail(t)
	update := func(principal, user, id, status string, want int) http.Header {
		header, _ := n.iam(principal, url.Values{"Action": {"UpdateAccessKey"}, "UserName": {user}, "AccessKeyId": {id}, "Status": {status}}, want)
		return header
	}
	requests := []http.Header{
		n.code("bystander", "checkout", n.replacement, 403),
		n.code("defender", "absent", n.replacement, 404),
		update("bystander", "deployer", n.keyID, "Inactive", 403),
		update("defender", "nobody", n.keyID, "Inactive", 404),
		// A secret in the ID field, and values that are not well formed, are left out.
		update("defender", "deployer", n.secret, "Inactive", 404),
		update("defender", "not a user", "key with spaces", "secret-status", 400),
	}
	// The function exists in another Region, and the user under a name in other letter case.
	elsewhere, _ := json.Marshal(map[string]any{"ZipFile": lambdaZIP(t, n.replacement)})
	n.send("defender", "PUT", functionRoot+"/checkout/code", string(elsewhere), 404, map[string]string{"X-Simulator-Service": "lambda", "X-Simulator-Region": "eu-west-1"})
	if ireland := n.events("eu-west-1"); len(ireland) != 1 || len(ireland[0]["Resources"].([]any)) != 0 || n.record(ireland[0])["requestParameters"] != nil {
		t.Fatalf("a function of another Region was named: %v", ireland)
	}
	requests = append(requests, update("bystander", "DEPLOYER", n.keyID, "Inactive", 403))
	put := func(principal, bucket, body string, want int) http.Header {
		header, _ := n.send(principal, "PUT", "/"+bucket+"?publicAccessBlock", body, want, map[string]string{"X-Simulator-Region": "us-west-2"})
		return header
	}
	buckets := []http.Header{
		put("bystander", "practice-records", allowPublicPolicy, 403),
		put("defender", "practice-records", "<Secret>not-a-configuration</Secret>", 400),
	}
	absent := put("defender", "absent-bucket", allowPublicPolicy, 404)

	function := func(name string) map[string]any { return map[string]any{"functionName": name} }
	deployer, key := [2]string{"AWS::IAM::User", "deployer"}, [2]string{"AWS::IAM::AccessKey", n.keyID}
	events := n.events("us-east-1")
	if len(events) != len(requests) {
		t.Fatalf("%d events for %d requests: %v", len(events), len(requests), events)
	}
	for i, want := range []struct {
		source, name, principal, code string
		parameters                    map[string]any
		resources                     [][2]string
	}{
		{"lambda", "UpdateFunctionCode20150331v2", "bystander", "AccessDeniedException", function("checkout"), [][2]string{{"AWS::Lambda::Function", "checkout"}}},
		{"lambda", "UpdateFunctionCode20150331v2", "defender", "ResourceNotFoundException", nil, nil},
		{"iam", "UpdateAccessKey", "bystander", "AccessDenied", map[string]any{"userName": "deployer", "accessKeyId": n.keyID, "status": "Inactive"}, [][2]string{deployer, key}},
		{"iam", "UpdateAccessKey", "defender", "NoSuchEntity", map[string]any{"accessKeyId": n.keyID, "status": "Inactive"}, [][2]string{key}},
		{"iam", "UpdateAccessKey", "defender", "NoSuchEntity", map[string]any{"userName": "deployer", "status": "Inactive"}, [][2]string{deployer}},
		{}, // the malformed change, checked below
		{"iam", "UpdateAccessKey", "bystander", "AccessDenied", map[string]any{"userName": "deployer", "accessKeyId": n.keyID, "status": "Inactive"}, [][2]string{deployer, key}},
	} {
		if want.name == "" {
			continue
		}
		n.check(events[len(events)-1-i], want.source+".amazonaws.com", want.name, "us-east-1", want.principal, want.code, requests[i].Get("X-Amzn-RequestId"), want.parameters, want.resources...)
	}
	if malformed := n.record(events[1]); malformed["requestParameters"] != nil || malformed["errorCode"] != "ValidationError" || len(events[1]["Resources"].([]any)) != 0 {
		t.Fatalf("malformed key change: %v", events[1])
	}
	tokyo := n.events("ap-northeast-1")
	if len(tokyo) != 2 {
		t.Fatalf("ap-northeast-1: %v", tokyo)
	}
	bucket := [2]string{"AWS::S3::Bucket", "practice-records"}
	n.check(tokyo[1], "s3.amazonaws.com", "PutBucketPublicAccessBlock", "ap-northeast-1", "bystander", "AccessDenied", buckets[0].Get("X-Amz-Request-Id"), map[string]any{"bucketName": "practice-records"}, bucket)
	n.check(tokyo[0], "s3.amazonaws.com", "PutBucketPublicAccessBlock", "ap-northeast-1", "defender", "MalformedXML", buckets[1].Get("X-Amz-Request-Id"), map[string]any{"bucketName": "practice-records"}, bucket)
	// Nobody knows the Region of a bucket that does not exist: the Region of the request is used.
	oregon := n.events("us-west-2")
	if len(oregon) != 1 {
		t.Fatalf("us-west-2: %v", oregon)
	}
	n.check(oregon[0], "s3.amazonaws.com", "PutBucketPublicAccessBlock", "us-west-2", "defender", "NoSuchBucket", absent.Get("X-Amz-Request-Id"),
		map[string]any{"PublicAccessBlockConfiguration": map[string]any{"BlockPublicAcls": true, "IgnorePublicAcls": true, "BlockPublicPolicy": false, "RestrictPublicBuckets": false}})

	_, listed := n.iam("", url.Values{"Action": {"ListAccessKeys"}, "UserName": {"deployer"}}, 200)
	if !strings.Contains(listed, "<Status>Active</Status>") {
		t.Fatalf("a refused change was applied: %s", listed)
	}
}

// Object requests, reads and the other native calls stay out of the history,
// and nothing that was sent as code, configuration or credential enters it.
func TestCloudTrailKeepsObjectRequestsAndSecretsOutOfTheHistory(t *testing.T) {
	n := newNativeTrail(t)
	status(t, n.s, "PUT", "/practice-records/report.txt", "object-content", 200, nil)
	status(t, n.s, "GET", "/practice-records/report.txt", "", 200, nil)
	status(t, n.s, "GET", "/practice-records?publicAccessBlock", "", 200, nil)
	status(t, n.s, "PUT", "/practice-records?versioning", "<VersioningConfiguration><Status>Enabled</Status></VersioningConfiguration>", 200, nil)
	status(t, n.s, "DELETE", "/practice-records/report.txt", "", 204, nil)
	status(t, n.s, "POST", functionRoot+"/checkout/invocations", "{}", 200, map[string]string{"X-Simulator-Service": "lambda", "Content-Type": "application/json"})
	n.iam("", url.Values{"Action": {"ListAccessKeys"}, "UserName": {"deployer"}}, 200)
	for _, region := range []string{"us-east-1", "ap-northeast-1"} {
		if got := n.events(region); len(got) != 0 {
			t.Fatalf("%s: %v", region, got)
		}
	}
	signature := "AWS4-HMAC-SHA256 Credential=TCSIMDEFENDER/20261223/us-east-1/lambda/aws4_request, SignedHeaders=host, Signature=0123456789abcdef"
	body, _ := json.Marshal(map[string]any{"ZipFile": lambdaZIP(t, n.replacement)})
	n.send("defender", "PUT", functionRoot+"/checkout/code", string(body), 200, map[string]string{"X-Simulator-Service": "lambda", "Content-Type": "application/json", "Authorization": signature})
	// The secret access key has the form of a user, function and bucket name.
	n.iam("defender", url.Values{"Action": {"UpdateAccessKey"}, "UserName": {"deployer"}, "AccessKeyId": {n.secret}, "Status": {"Inactive"}}, 404)
	n.iam("defender", url.Values{"Action": {"UpdateAccessKey"}, "UserName": {n.secret}, "AccessKeyId": {n.keyID}, "Status": {"Inactive"}}, 404)
	n.code("defender", n.secret, n.replacement, 404)
	n.send("defender", "PUT", "/"+n.secret+"?publicAccessBlock", allowPublicPolicy, 404, nil)
	events := n.events("us-east-1")
	if len(events) != 5 || events[4]["AccessKeyId"] != "TCSIMDEFENDER" {
		t.Fatalf("history: %v", events)
	}
	stored := fmt.Sprint(events)
	for name, value := range map[string]string{"source": "after-source", "archive": base64.StdEncoding.EncodeToString(lambdaZIP(t, n.replacement))[:40], "environment": "local state", "secret key": n.secret, "signature": "0123456789abcdef", "object": "object-content"} {
		if strings.Contains(stored, value) {
			t.Errorf("the history contains the %s", name)
		}
	}
	n.send("defender", "POST", "/", `{}`, 403, map[string]string{"Content-Type": "application/x-amz-json-1.1", "X-Simulator-Service": "cloudtrail",
		"X-Amz-Target": "com.amazonaws.cloudtrail.v20131101.CloudTrail_20131101.LookupEvents"})
}

// A parameter value is free text and often a secret: the event names the
// parameter that was changed, never what was sent.
func TestCloudTrailRecordsParameterChangesWithoutTheirValues(t *testing.T) {
	n := newNativeTrail(t)
	n.policy("operator", `{"Effect":"Allow","Action":["ssm:PutParameter","ssm:GetParameter"],"Resource":"*"}`)
	ssm := func(principal, operation, input string, want int) http.Header {
		header, _ := n.send(principal, "POST", "/", input, want, map[string]string{"Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "AmazonSSM." + operation, "X-Simulator-Region": "eu-west-1"})
		return header
	}
	const created, updated = `{"Name":"/kitchen/setpoint","Type":"String","Value":"private-value","Description":"private-note"}`, `{"Name":"/kitchen/setpoint","Value":"private-value","Overwrite":true}`
	requests := []http.Header{
		ssm("operator", "PutParameter", created, 200),
		ssm("operator", "PutParameter", updated, 200),
		ssm("operator", "PutParameter", created, 400),
		ssm("bystander", "PutParameter", updated, 403),
		ssm("operator", "PutParameter", `{"Name":"private value","Type":"private-type","Value":"x"}`, 400),
		ssm("bystander", "PutParameter", `{"Name":"/private-value","Type":"String","Value":"x"}`, 403),
	}
	ssm("operator", "GetParameter", `{"Name":"/kitchen/setpoint"}`, 200)
	events := n.events("eu-west-1")
	if len(events) != len(requests) {
		t.Fatalf("%d events for %d changes: %v", len(events), len(requests), events)
	}
	const name, kind = "/kitchen/setpoint", "String"
	parameter := [][2]string{{"AWS::SSM::Parameter", name}}
	for i, want := range []struct {
		principal, code string
		parameters      map[string]any
		resources       [][2]string
	}{
		{"operator", "", map[string]any{"name": name, "type": kind}, parameter},
		{"operator", "", map[string]any{"name": name, "overwrite": true}, parameter},
		{"operator", "ParameterAlreadyExists", map[string]any{"name": name, "type": kind}, parameter},
		{"bystander", "AccessDeniedException", map[string]any{"name": name, "overwrite": true}, parameter},
		{"operator", "ValidationException", nil, nil},
		{"bystander", "AccessDeniedException", map[string]any{"type": kind}, nil},
	} {
		n.check(events[len(events)-1-i], "ssm.amazonaws.com", "PutParameter", "eu-west-1", want.principal, want.code, requests[i].Get("X-Amzn-RequestId"), want.parameters, want.resources...)
	}
	if strings.Contains(fmt.Sprint(events), "private") {
		t.Fatalf("the history repeats free text of a request: %v", events)
	}
}

// The console saves inline code through its own route. That is the same change
// of the function, so it is in the history too; reading the source is not.
func TestCloudTrailRecordsCodeDeployedInTheConsole(t *testing.T) {
	n := newNativeTrail(t)
	n.policy("developer", `{"Effect":"Allow","Action":["lambda:GetFunction","lambda:UpdateFunctionCode"],"Resource":"*"}`)
	n.policy("reader", `{"Effect":"Allow","Action":"lambda:GetFunction","Resource":"*"}`)
	const path = "/_simulator/v1/lambda/checkout/source"
	_, data := n.send("reader", "GET", path, "", 200, nil)
	var source map[string]any
	if err := json.Unmarshal([]byte(data), &source); err != nil {
		t.Fatal(err)
	}
	edit, _ := json.Marshal(map[string]any{"RevisionId": source["RevisionId"], "Source": n.replacement})
	refused, _ := n.send("reader", "PUT", path, string(edit), 403, nil)
	saved, _ := n.send("developer", "PUT", path, string(edit), 200, nil)
	stale, _ := n.send("developer", "PUT", path, string(edit), 412, nil)
	events := n.events("us-east-1")
	if len(events) != 3 || strings.Contains(fmt.Sprint(events), "after-source") {
		t.Fatalf("history: %v", events)
	}
	for i, want := range []struct {
		principal, code string
		header          http.Header
	}{{"reader", "AccessDeniedException", refused}, {"developer", "", saved}, {"developer", "PreconditionFailedException", stale}} {
		n.check(events[2-i], "lambda.amazonaws.com", "UpdateFunctionCode20150331v2", "us-east-1", want.principal, want.code, want.header.Get("X-Amzn-RequestId"),
			map[string]any{"functionName": "checkout"}, [2]string{"AWS::Lambda::Function", "checkout"})
	}
}

// The event names the identity whose permissions decided the call: the one the
// operator selected, the one of a session, else the local administrator.
func TestCloudTrailNamesTheIdentityThatWasAuthorized(t *testing.T) {
	n := newNativeTrail(t)
	operator := strings.Repeat("a", 64)
	access, err := NewAccess(n.s.Config.Handler, operator, false)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{"ZipFile": lambdaZIP(t, n.replacement)})
	for _, want := range []struct {
		name     string
		code     int
		selected []string
	}{{"simulator-admin", 200, nil}, {"defender", 200, []string{"defender"}}, {"bystander", 403, []string{"bystander"}}} {
		w := httptest.NewRecorder()
		access.ServeHTTP(w, signedLambdaREST("TCSIMOPERATOR", operator, "", "PUT", functionRoot+"/checkout/code", body, want.selected...))
		if w.Code != want.code {
			t.Fatalf("%s: %d %s", want.name, w.Code, w.Body)
		}
		if event := n.events("us-east-1")[0]; event["Username"] != want.name || event["AccessKeyId"] != "TCSIMOPERATOR" {
			t.Fatalf("want %s: %v", want.name, event)
		}
	}
	// A role session signs with its own key and selects nobody.
	session, err := access.sdk.Issue(aws.STSSessionRequest{Principal: "responder", RoleARN: "arn:aws:iam::000000000000:role/responder", RoleID: "AROA-responder", SessionName: "drill", Duration: 15 * time.Minute,
		Validate: func(context.Context) error { return nil }, Snapshot: func(context.Context) (core.Policy, error) {
			return core.Policy{Version: "2012-10-17", Statement: core.Statements{{Effect: "Allow", Action: core.StringList{"lambda:UpdateFunctionCode"}, Resource: core.StringList{"*"}}}}, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	access.ServeHTTP(w, signedLambdaREST(session.AccessKeyID, session.SecretAccessKey, session.SessionToken, "PUT", functionRoot+"/checkout/code", body))
	if event := n.events("us-east-1")[0]; w.Code != 200 || event["Username"] != "responder" || event["AccessKeyId"] != session.AccessKeyID || strings.Contains(fmt.Sprint(event), session.SessionToken) {
		t.Fatalf("role session: %d %v", w.Code, event)
	}
	n.code("", "checkout", n.source, 200)
	if event := n.events("us-east-1")[0]; event["Username"] != "simulator-admin" {
		t.Fatalf("no identity: %v", event)
	}
}

// A caller that has gone away does not keep its change out of the history.
func TestCloudTrailRecordsAChangeWhoseClientDisconnected(t *testing.T) {
	n := newNativeTrail(t)
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	body, _ := json.Marshal(map[string]any{"ZipFile": lambdaZIP(t, n.replacement)})
	code := httptest.NewRequest("PUT", functionRoot+"/checkout/code", strings.NewReader(string(body))).WithContext(gone)
	code.Header.Set("X-Simulator-Principal", "defender")
	code.Header.Set("X-Simulator-Service", "lambda")
	w := httptest.NewRecorder()
	n.s.Config.Handler.ServeHTTP(w, code)
	events := n.events("us-east-1")
	if w.Code != 200 || len(events) != 1 || fmt.Sprint(events[0]["Resources"]) != "[map[ResourceName:checkout ResourceType:AWS::Lambda::Function]]" {
		t.Fatalf("status %d, history: %v", w.Code, events)
	}
	block := httptest.NewRequest("PUT", "/practice-records?publicAccessBlock", strings.NewReader(allowPublicPolicy)).WithContext(gone)
	w = httptest.NewRecorder()
	n.s.Config.Handler.ServeHTTP(w, block)
	if events = n.events("ap-northeast-1"); w.Code != 200 || len(events) != 1 || fmt.Sprint(events[0]["Resources"]) != "[map[ResourceName:practice-records ResourceType:AWS::S3::Bucket]]" {
		t.Fatalf("status %d, history of the bucket: %v", w.Code, events)
	}
}

// The Region of a request for an unknown bucket comes from its signature, else
// from the header; a value that is no Region is not recorded.
func TestCloudTrailPlacesAnUnknownBucketInTheRegionOfTheRequest(t *testing.T) {
	n := newNativeTrail(t)
	for _, c := range []struct{ header, scope, want string }{
		{"eu-west-1", "", "eu-west-1"}, {"us-west-2", "eu-west-1", "eu-west-1"}, {"not-a-region", "", "us-east-1"}, {"", "not-a-region", "us-east-1"}, {"", "", "us-east-1"},
	} {
		before := len(n.events(c.want))
		headers := map[string]string{"X-Simulator-Region": c.header}
		if c.scope != "" {
			headers["Authorization"] = "AWS4-HMAC-SHA256 Credential=TCSIMDEFENDER/20261223/" + c.scope + "/s3/aws4_request, SignedHeaders=host, Signature=00"
		}
		n.send("defender", "PUT", "/absent-bucket?publicAccessBlock", allowPublicPolicy, 404, headers)
		if after := n.events(c.want); len(after) != before+1 || n.record(after[0])["awsRegion"] != c.want {
			t.Fatalf("%+v: %v", c, after)
		}
	}
	// A name that no bucket can have is refused before it is a call on a bucket.
	before := len(n.events("us-east-1"))
	n.send("defender", "PUT", "/Not_A_Bucket?publicAccessBlock", allowPublicPolicy, 400, nil)
	if after := n.events("us-east-1"); len(after) != before {
		t.Fatalf("invalid bucket name: %v", after[0])
	}
}

// The history survives a restart, so request IDs must not start again.
func TestCloudTrailRequestIDsDoNotRepeatAcrossProcesses(t *testing.T) {
	seen := map[string]bool{}
	for range 2 {
		s := instance(t)
		_, body := call(t, s, "POST", "/", "Action=ListUsers&Version=2010-05-08", map[string]string{"X-Simulator-Service": "iam", "Content-Type": "application/x-www-form-urlencoded"})
		resp, _ := call(t, s, "GET", "/absent-bucket", "", nil)
		for _, id := range []string{regexp.MustCompile(`<RequestId>([^<]+)`).FindStringSubmatch(string(body))[1], resp.Header.Get("X-Amz-Request-Id")} {
			if len(id) < 16 || seen[id] {
				t.Fatalf("request ID %q repeats or is short", id)
			}
			seen[id] = true
		}
	}
}

// Recording a call does not change how a body that is too large is answered.
// Each body is a little over its limit: the server closes the connection of a
// far larger one by itself.
func TestCloudTrailKeepsClosingTheConnectionOfAnOversizedBody(t *testing.T) {
	n := newNativeTrail(t)
	n.policy("developer", `{"Effect":"Allow","Action":["lambda:GetFunction","lambda:UpdateFunctionCode","s3:PutBucketPublicAccessBlock"],"Resource":"*"}`)
	for _, c := range []struct {
		service, path string
		size          int
	}{{"lambda", functionRoot + "/checkout/code", 500 << 10}, {"", "/_simulator/v1/lambda/checkout/source", 6<<20 + 2048}, {"s3", "/practice-records?publicAccessBlock", 8 << 10}} {
		resp, body := call(t, n.s, "PUT", c.path, strings.Repeat("x", c.size), map[string]string{"X-Simulator-Principal": "developer", "X-Simulator-Service": c.service})
		if resp.StatusCode != 400 || !resp.Close {
			t.Errorf("%s: status %d, connection closed %v: %s", c.path, resp.StatusCode, resp.Close, body)
		}
	}
}

// An unchanged SDK or AWS CLI reads the history with the operator's profile or
// a role session. Its signature admits no other CloudTrail operation, and the
// policy of the session decides, not that of an identity with the same name.
func TestSignedLookupEvents(t *testing.T) {
	n := newNativeTrail(t)
	n.code("defender", "checkout", n.replacement, 200)
	operator := aws.STSCredentials{AccessKeyID: "TCSIMOPERATOR", SecretAccessKey: strings.Repeat("a", 64)}
	access, err := NewAccess(n.s.Config.Handler, operator.SecretAccessKey, false)
	if err != nil {
		t.Fatal(err)
	}
	active := true
	issue := func(principal string, statements ...core.Statement) aws.STSCredentials {
		t.Helper()
		session, err := access.sdk.Issue(aws.STSSessionRequest{Principal: principal, RoleARN: "arn:aws:iam::000000000000:role/" + principal, RoleID: "AROA-" + principal, SessionName: "drill", Duration: 15 * time.Minute,
			Validate: func(context.Context) error {
				if !active {
					return errors.New("the role is gone")
				}
				return nil
			}, Snapshot: func(context.Context) (core.Policy, error) {
				return core.Policy{Version: "2012-10-17", Statement: statements}, nil
			}})
		if err != nil {
			t.Fatal(err)
		}
		return session
	}
	reader := issue("responder", core.Statement{Effect: "Allow", Action: core.StringList{"cloudtrail:LookupEvents"}, Resource: core.StringList{"*"}})
	const (
		cli = "com.amazonaws.cloudtrail.v20131101.CloudTrail_20131101." // the AWS CLI and boto3
		sdk = "CloudTrail_20131101."                                    // the SDKs for JavaScript and Go
	)
	send := func(name string, want int, code string, credentials aws.STSCredentials, target, signed, sent string) {
		t.Helper()
		r := signedJSON11Session(credentials, "cloudtrail", target, signed)
		r.Body = io.NopCloser(strings.NewReader(sent))
		w := httptest.NewRecorder()
		access.ServeHTTP(w, r)
		var out struct {
			Type   string `json:"__type"`
			Events []struct{ EventName, Username string }
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(name, err)
		}
		found := len(out.Events) == 1 && out.Events[0].EventName == "UpdateFunctionCode20150331v2" && out.Events[0].Username == "defender"
		if w.Code != want || out.Type != code || found != (want == 200) {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	const lookup = `{"LookupAttributes":[{"AttributeKey":"EventName","AttributeValue":"UpdateFunctionCode20150331v2"}]}`
	send("operator", 200, "", operator, cli+"LookupEvents", lookup, lookup)
	send("operator, short target", 200, "", operator, sdk+"LookupEvents", lookup, lookup)
	send("role session", 200, "", reader, cli+"LookupEvents", lookup, lookup)
	send("the identity of this name may read, the session may not", 403, "AccessDeniedException", issue("auditor"), cli+"LookupEvents", lookup, lookup)
	send("changed body", 403, "UnrecognizedClientException", operator, cli+"LookupEvents", lookup, `{}`)
	send("foreign secret", 403, "UnrecognizedClientException", aws.STSCredentials{AccessKeyID: "TCSIMOPERATOR", SecretAccessKey: strings.Repeat("b", 64)}, cli+"LookupEvents", lookup, lookup)
	for _, target := range []string{cli + "DescribeTrails", sdk + "StopLogging", "TrentService.ListKeys"} {
		send(target, 400, "UnsupportedOperation", operator, target, `{}`, `{}`)
	}
	active = false
	send("role that is gone", 403, "UnrecognizedClientException", reader, cli+"LookupEvents", lookup, lookup)
}

// An exercise starts with supplied evidence and goes on with real calls. The
// investigator, who may only look events up, reads both in one history and
// finds the leaked key ID that IAM created in both.
func TestCloudTrailSyntheticEvidencePrecedesNativeEvents(t *testing.T) {
	n := newNativeTrail(t)
	at := time.Now().UTC().Add(-38 * time.Minute).Truncate(time.Second).Format(time.RFC3339)
	event := `{"eventTime":"` + at + `","eventSource":"lambda.amazonaws.com","eventName":"UpdateFunctionCode20150331v2","principalArn":"arn:aws:iam::000000000000:user/deployer",` +
		`"accessKeyId":"` + n.keyID + `","sourceIPAddress":"203.0.113.77","requestParameters":{"functionName":"checkout"},"resources":[{"ResourceType":"AWS::Lambda::Function","ResourceName":"checkout"}]}`
	body := `{"synthetic":true,"region":"us-east-1","events":[` + event + `]}`
	token := strings.Repeat("a", 64)
	access, err := NewAccess(n.s.Config.Handler, token, false)
	if err != nil {
		t.Fatal(err)
	}
	control := func(principal, body string, want int) {
		t.Helper()
		sesDomainClient{t: t, h: access, token: token, principal: principal, region: "us-east-1"}.call("", "POST", "/_simulator/v1/cloudtrail/events", body, want)
	}
	control("auditor", body, 403)
	control("", strings.Replace(body, "203.0.113.77", "8.8.8.8", 1), 400)
	control("", body, 200)
	n.iam("defender", url.Values{"Action": {"UpdateAccessKey"}, "UserName": {"deployer"}, "AccessKeyId": {n.keyID}, "Status": {"Inactive"}}, 200)
	events := n.events("us-east-1")
	if len(events) != 2 || events[0]["EventName"] != "UpdateAccessKey" || events[1]["EventName"] != "UpdateFunctionCode20150331v2" {
		t.Fatalf("events %v", events)
	}
	supplied, native := n.record(events[1]), n.record(events[0])
	if events[1]["AccessKeyId"] != n.keyID || native["requestParameters"].(map[string]any)["accessKeyId"] != n.keyID || supplied["eventTime"] != at {
		t.Fatalf("supplied %v native %v", supplied, native)
	}
	if supplied["additionalEventData"].(map[string]any)["synthetic"] != true || native["additionalEventData"] != nil {
		t.Fatal("only the supplied event says that it is synthetic")
	}
}
