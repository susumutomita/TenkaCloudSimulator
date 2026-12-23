package server

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"testing"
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
	if !reflect.DeepEqual(record["requestParameters"], any(parameters)) {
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

// A refused change is recorded with its error code and changes nothing.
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
		{"lambda", "UpdateFunctionCode20150331v2", "defender", "ResourceNotFoundException", function("absent"), [][2]string{{"AWS::Lambda::Function", "absent"}}},
		{"iam", "UpdateAccessKey", "bystander", "AccessDenied", map[string]any{"userName": "deployer", "accessKeyId": n.keyID, "status": "Inactive"}, [][2]string{deployer, key}},
		{"iam", "UpdateAccessKey", "defender", "NoSuchEntity", map[string]any{"userName": "nobody", "accessKeyId": n.keyID, "status": "Inactive"}, [][2]string{{"AWS::IAM::User", "nobody"}, key}},
		{"iam", "UpdateAccessKey", "defender", "NoSuchEntity", map[string]any{"userName": "deployer", "status": "Inactive"}, [][2]string{deployer}},
	} {
		n.check(events[len(events)-1-i], want.source+".amazonaws.com", want.name, "us-east-1", want.principal, want.code, requests[i].Get("X-Amzn-RequestId"), want.parameters, want.resources...)
	}
	if last := n.record(events[0]); last["requestParameters"] != nil || last["errorCode"] != "ValidationError" || len(events[0]["Resources"].([]any)) != 0 {
		t.Fatalf("malformed key change: %v", events[0])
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
		map[string]any{"bucketName": "absent-bucket", "PublicAccessBlockConfiguration": map[string]any{"BlockPublicAcls": true, "IgnorePublicAcls": true, "BlockPublicPolicy": false, "RestrictPublicBuckets": false}},
		[2]string{"AWS::S3::Bucket", "absent-bucket"})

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
	n.iam("defender", url.Values{"Action": {"UpdateAccessKey"}, "UserName": {"deployer"}, "AccessKeyId": {n.secret}, "Status": {"Inactive"}}, 404)
	events := n.events("us-east-1")
	if len(events) != 2 || events[1]["AccessKeyId"] != "TCSIMDEFENDER" {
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
