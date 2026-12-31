package aws

import (
	"archive/zip"
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

const (
	testInsights = "arn:aws:iam::aws:policy/CloudWatchLambdaInsightsExecutionRolePolicy"
	testCopy     = "arn:aws:iam::000000000000:policy/tenka/aws-managed/tenka.CloudWatchLambdaInsightsExecutionRolePolicy"
	testLayer    = "arn:aws:lambda:us-east-1:017000801446:layer:Tools:46"
	testTopic    = "arn:aws:sns:us-east-1:000000000000:tenka-provision"
	testPool     = `"Pool":{"Type":"AWS::Cognito::UserPool","Properties":{"MfaConfiguration":"ON","EnabledMfas":["SOFTWARE_TOKEN_MFA"]}}`
	testRole     = `"Role":{"Type":"AWS::IAM::Role","Properties":{"ManagedPolicyArns":["` + testInsights + `"]}}`
	testFunction = `"Fn":{"Type":"AWS::Lambda::Function","Properties":{"Layers":["` + testLayer + `"]}}`
)

func testTemplate(resources ...string) string {
	return `{"Resources":{` + strings.Join(resources, ",") + `}}`
}

// fakeEmulator answers the calls stack provisioning makes and records them.
type fakeEmulator struct {
	t      *testing.T
	server *httptest.Server

	mu                       sync.Mutex
	calls                    []string          // "<access key> <operation>"
	policies                 map[string]string // ARN to document
	layers                   []map[string]string
	objects                  map[string]string
	stack                    url.Values
	received                 string // the signature of the last stack request
	template                 string
	processed                string // the template after its transforms, if it has any
	messages                 []string
	posted                   time.Time // of the messages; without one, they are new
	receipts                 int       // messages that were received
	removed                  []string  // the receipts that were deleted
	subscriptions            string    // more members of the topic's subscriptions
	answers                  []customResponse
	mfa                      string
	ignored                  bool // accept an MFA policy without keeping it
	polls                    int
	resources                map[string]string
	roles                    map[string]fakeRole // name to role
	unlisted                 int                 // how many times the pool is not listed yet
	rollback                 bool                // a rollback lists no resource
	operations               []fakeOperation     // of the stack, the newest one first
	renamed                  string              // another ID for the running operation in the description
	dropped                  int                 // how many of the oldest ones have no event any more
	state                    string              // of the stack
	batches                  []any               // sizes that ReceiveMessage asked for
	hidden                   []any               // seconds that a request in progress stays hidden
	topicPolicy, queuePolicy string
	serviceRole              string            // of the stack
	tagged                   map[string]string // of the scalable target
	trail                    []trailEvent      // the calls that CloudTrail keeps, the newest one first
	changeSets               map[string]string // ARN to stack
	queues                   []string          // the queues of the account
	secrets                  map[string]string // access key to the secret that must sign its requests
	signed                   map[string]int    // access key to the number of verified requests
	status                   map[string]int    // operation to a forced failure
	failing                  map[string]int    // operation to the number of calls that still fail

	// more answers the operations of one test before the shared ones.
	more func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool
}

type fakeRole struct {
	inline            string   // its inline policy; without one, the policy asks for keys
	attached          []string // its managed policies
	arn, id, boundary string
	tags              map[string]string
	keys              []string // condition keys of its policies
	allowed           func(action, resource string, stated map[string]string) bool
}

// askingFor is a policy whose only statement asks for condition keys.
func askingFor(action string, keys ...string) string {
	asked := map[string]string{}
	for _, key := range keys {
		asked[key] = "true"
	}
	document, _ := json.Marshal(map[string]any{"Version": "2012-10-17", "Statement": map[string]any{
		"Effect": "Allow", "Action": action, "Resource": "*", "Condition": map[string]any{"Null": asked}}})
	return string(document)
}

// answerRole answers what IAM knows about roles.
func (f *fakeEmulator) answerRole(w http.ResponseWriter, operation string, form url.Values) {
	name := form.Get("RoleName")
	if arn := form.Get("PolicySourceArn"); arn != "" {
		name = arn[strings.LastIndex(arn, "/")+1:]
	}
	role, ok := f.roles[name]
	if !ok && operation != "GetContextKeysForCustomPolicy" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	list := func(keys []string) (members string) {
		for _, key := range keys {
			members += "<member>" + xmlText(key) + "</member>"
		}
		return "<ContextKeyNames>" + members + "</ContextKeyNames>"
	}
	fmt.Fprintf(w, "<%sResponse><%[1]sResult>", operation)
	switch operation {
	case "GetRole":
		fmt.Fprintf(w, "<Role><Arn>%s</Arn><RoleId>%s</RoleId>", role.arn, role.id)
		if role.boundary != "" {
			fmt.Fprintf(w, "<PermissionsBoundary><PermissionsBoundaryArn>%s</PermissionsBoundaryArn></PermissionsBoundary>", role.boundary)
		}
		fmt.Fprint(w, "<Tags>")
		for key, value := range role.tags {
			fmt.Fprintf(w, "<member><Key>%s</Key><Value>%s</Value></member>", key, value)
		}
		fmt.Fprint(w, "</Tags></Role>")
	case "ListRolePolicies":
		fmt.Fprint(w, "<PolicyNames><member>keys</member></PolicyNames><IsTruncated>false</IsTruncated>")
	case "GetRolePolicy":
		if form.Get("PolicyName") != "keys" {
			f.t.Errorf("asked for the policy %q", form.Get("PolicyName"))
		}
		document := role.inline
		if document == "" {
			document = askingFor("*", role.keys...)
		}
		fmt.Fprintf(w, "<RoleName>%s</RoleName><PolicyName>keys</PolicyName><PolicyDocument>%s</PolicyDocument>", name, url.PathEscape(document))
	case "ListAttachedRolePolicies":
		fmt.Fprint(w, "<AttachedPolicies>")
		for _, arn := range role.attached {
			fmt.Fprintf(w, "<member><PolicyArn>%s</PolicyArn></member>", arn)
		}
		fmt.Fprint(w, "</AttachedPolicies><IsTruncated>false</IsTruncated>")
	case "GetContextKeysForCustomPolicy":
		if !form.Has("PolicyInputList.member.1") {
			f.t.Error("asked for the keys of no policy")
		}
		var keys []string
		for i := 1; form.Has(fmt.Sprintf("PolicyInputList.member.%d", i)); i++ {
			var policy struct {
				Statement []struct{ Condition map[string]map[string]string }
			}
			if err := json.Unmarshal([]byte(form.Get(fmt.Sprintf("PolicyInputList.member.%d", i))), &policy); err != nil {
				f.t.Error(err)
			}
			for _, statement := range policy.Statement {
				keys = slices.AppendSeq(keys, maps.Keys(statement.Condition["Null"]))
			}
		}
		fmt.Fprint(w, list(keys))
	case "SimulatePrincipalPolicy":
		stated := map[string]string{}
		for i := 1; form.Has(fmt.Sprintf("ContextEntries.member.%d.ContextKeyName", i)); i++ {
			entry := fmt.Sprintf("ContextEntries.member.%d.", i)
			stated[form.Get(entry+"ContextKeyName")] = form.Get(entry+"ContextKeyType") + " " + form.Get(entry+"ContextKeyValues.member.1")
		}
		action := form.Get("ActionNames.member.1")
		fmt.Fprintf(w, "<EvaluationResults><member><EvalActionName>%s</EvalActionName><ResourceSpecificResults>", action)
		for i := 1; form.Has(fmt.Sprintf("ResourceArns.member.%d", i)); i++ {
			resource, decision := form.Get(fmt.Sprintf("ResourceArns.member.%d", i)), "implicitDeny"
			if role.allowed(action, resource, stated) {
				decision = "allowed"
			}
			fmt.Fprintf(w, "<member><EvalResourceName>%s</EvalResourceName><EvalResourceDecision>%s</EvalResourceDecision></member>", xmlText(resource), decision)
		}
		fmt.Fprint(w, "</ResourceSpecificResults></member></EvaluationResults>")
	}
	fmt.Fprintf(w, "</%sResult></%[1]sResponse>", operation)
}

func newFakeEmulator(t *testing.T) *fakeEmulator {
	f := &fakeEmulator{t: t, state: "UPDATE_IN_PROGRESS", trail: startedBy("EmulatorOperator"), operations: []fakeOperation{{"running", "UPDATE_STACK", trailStart.Add(5900 * time.Millisecond), time.Time{}}, {"older", "CREATE_STACK", trailStart.Add(-time.Hour), trailStart.Add(-time.Minute)}}, policies: map[string]string{}, objects: map[string]string{}, status: map[string]int{}, failing: map[string]int{}, roles: map[string]fakeRole{}, secrets: map[string]string{"EmulatorOperator": "operator-secret"}, signed: map[string]int{}, queues: []string{"https://emulator.invalid/000000000000/tenka-provision-other", "https://emulator.invalid/000000000000/tenka-provision"}}
	f.server = httptest.NewTLSServer(f)
	t.Cleanup(f.server.Close)
	return f
}

// fakeTargets are the operation prefixes of services that Tenka calls but that
// have no route of their own.
var fakeTargets = map[string]string{"cloudtrail": "com.amazonaws.cloudtrail.v20131101.CloudTrail_20131101.", "tagging": "ResourceGroupsTaggingAPI_20170126."}

func (f *fakeEmulator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	_, credential, _ := strings.Cut(r.Header.Get("Authorization"), "Credential=")
	key, _, _ := strings.Cut(credential, "/")
	if secret := f.secrets[key]; secret != "" {
		if err := checkSignature(r, body, secret); err != nil {
			f.t.Errorf("%s %s as %s: %v", r.Method, r.URL, key, err)
		}
		f.signed[key]++
	}
	form, _ := url.ParseQuery(string(body))
	target := r.Header.Get("X-Amz-Target")
	prefix, name := target[:strings.LastIndexByte(target, '.')+1], target[strings.LastIndexByte(target, '.')+1:]
	if scope := strings.Split(credential, "/"); target != "" && (len(scope) < 4 || prefix != cmp.Or(routeTargets[scope[3]], fakeTargets[scope[3]])) {
		f.t.Errorf("the target %q names no operation of the signed service in %q", target, credential)
	}
	operation := form.Get("Action") + name
	if operation == "" {
		operation = r.Method + " " + r.URL.Path
	}
	if operation == "ReceiveMessage" {
		f.polls++
	} else {
		f.calls = append(f.calls, key+" "+operation)
	}
	if f.failing[operation]--; f.failing[operation] >= 0 {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if status := f.status[operation]; status != 0 {
		w.WriteHeader(status)
		return
	}
	if f.more != nil && f.more(w, r, operation, form, body) {
		return
	}
	var input map[string]any
	_ = json.Unmarshal(body, &input)
	answer := func(value any) { _ = json.NewEncoder(w).Encode(value) }
	switch operation {
	case "LookupEvents":
		answer(f.lookup(input))
	case "DescribeChangeSet":
		if stack := f.changeSets[form.Get("ChangeSetName")]; stack != "" && !form.Has("StackName") {
			fmt.Fprintf(w, "<R><DescribeChangeSetResult><StackId>%s</StackId></DescribeChangeSetResult></R>", stack)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	case "ListRoles":
		fmt.Fprint(w, "<ListRolesResponse><ListRolesResult><Roles>")
		for _, role := range f.roles {
			fmt.Fprintf(w, "<member><RoleId>%s</RoleId><Arn>%s</Arn></member>", role.id, role.arn)
		}
		fmt.Fprint(w, "</Roles></ListRolesResult></ListRolesResponse>")
	case "GetRole", "ListRolePolicies", "GetRolePolicy", "ListAttachedRolePolicies", "GetContextKeysForCustomPolicy", "SimulatePrincipalPolicy":
		f.answerRole(w, operation, form)
	case "GetPolicy":
		if f.policies[form.Get("PolicyArn")] == "" {
			w.WriteHeader(http.StatusNotFound)
		}
		fmt.Fprintf(w, "<GetPolicyResponse><GetPolicyResult><Policy><Arn>%s</Arn><DefaultVersionId>v2</DefaultVersionId></Policy></GetPolicyResult></GetPolicyResponse>", form.Get("PolicyArn"))
	case "GetPolicyVersion":
		if form.Get("VersionId") != "v2" {
			w.WriteHeader(http.StatusNotFound)
		}
		fmt.Fprintf(w, "<GetPolicyVersionResponse><GetPolicyVersionResult><PolicyVersion><Document>%s</Document><VersionId>v2</VersionId></PolicyVersion></GetPolicyVersionResult></GetPolicyVersionResponse>", url.PathEscape(f.policies[form.Get("PolicyArn")]))
	case "DescribeStackResource", "DescribeEvents":
		if form.Get("StackName") != "arn:aws:cloudformation:us-east-1:000000000000:stack/s/1" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if operation == "DescribeEvents" {
			f.answerEvents(w, form.Get("OperationId"), form.Get("NextToken"))
			return
		}
		if f.unlisted--; f.unlisted >= 0 || f.rollback || f.resources[form.Get("LogicalResourceId")] == "" {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, "<ErrorResponse><Error><Code>ValidationError</Code><Message>Resource %s does not exist for stack %s</Message></Error></ErrorResponse>", form.Get("LogicalResourceId"), form.Get("StackName"))
			return
		}
		fmt.Fprintf(w, "<R><DescribeStackResourceResult><StackResourceDetail>%s</StackResourceDetail></DescribeStackResourceResult></R>", f.resources[form.Get("LogicalResourceId")])
	case "CreatePolicy":
		arn := "arn:aws:iam::000000000000:policy" + form.Get("Path") + form.Get("PolicyName")
		if f.policies[arn] != "" {
			w.WriteHeader(http.StatusConflict)
			return
		}
		f.policies[arn] = form.Get("PolicyDocument")
		fmt.Fprintf(w, "<CreatePolicyResponse><CreatePolicyResult><Policy><Arn>%s</Arn></Policy></CreatePolicyResult></CreatePolicyResponse>", arn)
	case "GetCallerIdentity":
		fmt.Fprint(w, "<R><GetCallerIdentityResult><Account>000000000000</Account><Arn>arn:aws:iam::000000000000:user/emulator</Arn></GetCallerIdentityResult></R>")
	case "CreateTopic":
		fmt.Fprintf(w, "<R><CreateTopicResult><TopicArn>%s</TopicArn></CreateTopicResult></R>", testTopic)
	case "Subscribe":
	case "ListSubscriptionsByTopic":
		fmt.Fprintf(w, "<R><ListSubscriptionsByTopicResult><Subscriptions><member><Protocol>sqs</Protocol><Endpoint>arn:aws:sqs:us-east-1:000000000000:tenka-provision</Endpoint><SubscriptionArn>%s:1</SubscriptionArn></member>%s</Subscriptions></ListSubscriptionsByTopicResult></R>", testTopic, f.subscriptions)
	case "GetSubscriptionAttributes":
		fmt.Fprint(w, "<R><GetSubscriptionAttributesResult><Attributes><entry><key>RawMessageDelivery</key><value>true</value></entry></Attributes></GetSubscriptionAttributesResult></R>")
	case "DeleteMessage":
		f.removed = append(f.removed, fmt.Sprint(input["ReceiptHandle"]))
	case "SetTopicAttributes":
		if form.Get("AttributeName") == "Policy" && form.Get("TopicArn") == testTopic {
			f.topicPolicy = form.Get("AttributeValue")
		}
	case "SetQueueAttributes":
		f.queuePolicy, _ = object(input["Attributes"])["Policy"].(string)
	case "ChangeMessageVisibility":
		f.hidden = append(f.hidden, input["VisibilityTimeout"])
	case "CreateQueue":
		answer(map[string]string{"QueueUrl": "queue"})
	case "GetQueueUrl":
		for _, queue := range f.queues {
			if strings.HasSuffix(queue, fmt.Sprint("/", input["QueueName"])) {
				answer(map[string]string{"QueueUrl": queue})
				return
			}
		}
		w.WriteHeader(http.StatusBadRequest)
		answer(map[string]string{"__type": "com.amazonaws.sqs#QueueDoesNotExist", "message": "The specified queue does not exist."})
	case "ReceiveMessage":
		f.batches = append(f.batches, input["MaxNumberOfMessages"])
		if len(f.messages) == 0 {
			f.mu.Unlock()
			time.Sleep(10 * time.Millisecond)
			f.mu.Lock()
			answer(map[string]any{})
			return
		}
		sent := f.posted
		if sent.IsZero() {
			sent = time.Now()
		}
		f.receipts++
		message := map[string]any{"Body": f.messages[0], "ReceiptHandle": fmt.Sprint("h", f.receipts)}
		if reflect.DeepEqual(input["MessageSystemAttributeNames"], []any{"SentTimestamp"}) {
			message["Attributes"] = map[string]string{"SentTimestamp": fmt.Sprint(sent.UnixMilli())}
		}
		f.messages = f.messages[1:]
		answer(map[string]any{"Messages": []any{message}})
	case "SetUserPoolMfaConfig":
		if !f.ignored {
			f.mfa, _ = input["MfaConfiguration"].(string)
		}
	case "GetUserPoolMfaConfig":
		answer(map[string]any{"MfaConfiguration": f.mfa, "SoftwareTokenMfaConfiguration": map[string]bool{"Enabled": f.mfa != "OFF"}})
	case "GET /2018-10-31/layers":
		for _, layer := range f.layers {
			if layer["LayerVersionArn"] == r.URL.Query().Get("Arn") {
				answer(map[string]any{"LayerVersionArn": layer["LayerVersionArn"], "Content": map[string]string{"CodeSha256": layer["sha256"]}})
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	case "GET /2018-10-31/layers/Tools/versions", "GET /2018-10-31/layers/tenka-node-compat/versions", "GET /2018-10-31/layers/tenka-python-compat/versions", "GET /2018-10-31/layers/tenka-node-egress/versions":
		name := ":" + strings.Split(r.URL.Path, "/")[3] + ":"
		answer(map[string]any{"LayerVersions": slices.DeleteFunc(append([]map[string]string{}, f.layers...), func(layer map[string]string) bool {
			return !strings.Contains(layer["LayerVersionArn"], name)
		})})
	case "POST /2018-10-31/layers/Tools/versions", "POST /2018-10-31/layers/tenka-node-compat/versions", "POST /2018-10-31/layers/tenka-python-compat/versions", "POST /2018-10-31/layers/tenka-node-egress/versions":
		arn := fmt.Sprintf("arn:aws:lambda:us-east-1:000000000000:layer:%s:%d", strings.Split(r.URL.Path, "/")[3], len(f.layers)+1)
		archive, _ := base64.StdEncoding.DecodeString(object(input["Content"])["ZipFile"].(string))
		digest := sha256.Sum256(archive)
		f.layers = append(f.layers, map[string]string{"LayerVersionArn": arn, "Description": input["Description"].(string), "sha256": base64.StdEncoding.EncodeToString(digest[:]), "archive": string(archive)})
		w.WriteHeader(http.StatusCreated)
		answer(map[string]any{"LayerVersionArn": arn, "Content": map[string]string{"CodeSha256": f.layers[len(f.layers)-1]["sha256"]}})
	case "PUT /answer":
		var response customResponse
		_ = json.Unmarshal(body, &response)
		f.answers = append(f.answers, response)
	case "CreateStack", "UpdateStack", "CreateChangeSet":
		f.stack, f.received = form, r.Header.Get("Authorization")
		fmt.Fprint(w, "<R/>")
	case "GetTemplate":
		if f.template == "" {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, "<ErrorResponse><Error><Code>ValidationError</Code><Message>Stack with id %s does not exist</Message></Error></ErrorResponse>", form.Get("StackName"))
			return
		}
		text := f.template
		if form.Get("TemplateStage") != "Original" {
			text = cmp.Or(f.processed, text)
		}
		fmt.Fprintf(w, "<R><GetTemplateResult><TemplateBody>%s</TemplateBody></GetTemplateResult></R>", xmlText(text))
	case "DescribeStacks":
		f.answerStack(w)
	case "DeleteStack", "ExecuteChangeSet", "RollbackStack", "ContinueUpdateRollback", "CancelUpdateStack", "DescribeStackEvents", "ListStackResources":
		fmt.Fprint(w, "<R/>")
	default:
		if r.Method == http.MethodPut {
			f.objects[r.URL.Path] = string(body)
			return
		}
		text, ok := f.objects[r.URL.Path]
		if key == "DeniedRole01" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if !ok {
			w.WriteHeader(http.StatusNotFound)
		}
		fmt.Fprint(w, text)
	}
}

// checkSignature verifies a request as AWS does. It shares no code with the
// simulator.
func checkSignature(r *http.Request, body []byte, secret string) error {
	parts := regexp.MustCompile(`^AWS4-HMAC-SHA256 Credential=[^/]+/(([0-9]{8})/([^/]+)/([^/]+)/aws4_request), SignedHeaders=([^,]+), Signature=([0-9a-f]{64})$`).FindStringSubmatch(r.Header.Get("Authorization"))
	if parts == nil {
		return fmt.Errorf("malformed authorization %q", r.Header.Get("Authorization"))
	}
	sum := func(data []byte) string { digest := sha256.Sum256(data); return hex.EncodeToString(digest[:]) }
	path := r.URL.EscapedPath()
	if parts[4] != "s3" {
		path = strings.ReplaceAll(strictEscape(path), "%2F", "/")
	}
	canonical := []string{r.Method, path, strings.ReplaceAll(r.URL.Query().Encode(), "+", "%20")}
	names := strings.Split(parts[5], ";")
	for name := range r.Header {
		if lower := strings.ToLower(name); strings.HasPrefix(lower, "x-amz-") && !slices.Contains(names, lower) {
			return fmt.Errorf("%s is not signed", name)
		}
	}
	spaces := regexp.MustCompile(`[ \t]+`)
	for _, name := range names {
		value := strings.Join(r.Header.Values(name), ",")
		if name == "host" {
			value = r.Host
		}
		canonical = append(canonical, name+":"+spaces.ReplaceAllString(strings.Trim(value, " \t"), " "))
	}
	canonical = append(canonical, "", parts[5], sum(body))
	key := []byte("AWS4" + secret)
	for _, part := range []string{parts[2], parts[3], parts[4], "aws4_request", strings.Join([]string{"AWS4-HMAC-SHA256", r.Header.Get("X-Amz-Date"), parts[1], sum([]byte(strings.Join(canonical, "\n")))}, "\n")} {
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(part))
		key = mac.Sum(nil)
	}
	if hex.EncodeToString(key) != parts[6] {
		return errors.New("the signature does not match")
	}
	return nil
}

// tagging answers the calls for the tags of the scalable target.
func (f *fakeEmulator) tagging(w http.ResponseWriter, operation string, body []byte) bool {
	var input struct {
		Tags    map[string]string
		TagKeys []string
	}
	_ = json.Unmarshal(body, &input)
	switch operation {
	case "ListTagsForResource":
		_ = json.NewEncoder(w).Encode(map[string]any{"Tags": f.tagged})
		return true
	case "TagResource":
		f.tagged = maps.Clone(f.tagged)
		if f.tagged == nil {
			f.tagged = map[string]string{}
		}
		maps.Copy(f.tagged, input.Tags)
	case "UntagResource":
		maps.DeleteFunc(f.tagged, func(key, _ string) bool { return slices.Contains(input.TagKeys, key) })
	default:
		return false
	}
	fmt.Fprint(w, "{}")
	return true
}

// trailStart is the time from which a trailEvent counts.
var trailStart = time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

// trailEvent is a call that CloudTrail keeps.
type trailEvent struct {
	second int
	event  string
}

// lookup returns the calls in a span of time on pages of one event.
func (f *fakeEmulator) lookup(input map[string]any) any {
	start, end := input["StartTime"].(float64), input["EndTime"].(float64)
	if attributes, _ := json.Marshal(input["LookupAttributes"]); string(attributes) != `[{"AttributeKey":"EventSource","AttributeValue":"cloudformation.amazonaws.com"}]` {
		f.t.Errorf("looked up %s", attributes)
	}
	page, _ := input["NextToken"].(string)
	skip, _ := strconv.Atoi(page)
	events := []any{}
	for _, call := range f.trail {
		at := float64(trailStart.Unix() + int64(call.second))
		if at < start || at >= end {
			continue
		}
		if skip--; skip == -1 {
			events = append(events, map[string]string{"CloudTrailEvent": call.event})
		} else if skip < -1 {
			next, _ := strconv.Atoi(page)
			return map[string]any{"Events": events, "NextToken": strconv.Itoa(next + 1)}
		}
	}
	return map[string]any{"Events": events}
}

// fakeOperation is an operation of the stack. Without an end, it still runs.
type fakeOperation struct {
	id, kind   string
	start, end time.Time
}

func stamp(name string, at time.Time) string {
	if at.IsZero() {
		return ""
	}
	return "<" + name + ">" + at.UTC().Format(time.RFC3339Nano) + "</" + name + ">"
}

func (f *fakeEmulator) answerStack(w io.Writer) {
	created, updated, last := time.Time{}, time.Time{}, ""
	for i := len(f.operations) - 1; i >= 0; i-- {
		switch one := f.operations[i]; one.kind {
		case "CREATE_STACK":
			created = one.start
		case "UPDATE_STACK":
			updated = one.start
		}
	}
	for i, one := range f.operations {
		if i == 0 || i == 1 && f.operations[0].kind == "ROLLBACK" {
			last += "<member><OperationType>" + one.kind + "</OperationType><OperationId>" + cmp.Or(map[int]string{0: f.renamed}[i], one.id) + "</OperationId></member>"
		}
	}
	fmt.Fprintf(w, "<R><DescribeStacksResult><Stacks><member><StackStatus>%s</StackStatus><RoleARN>%s</RoleARN>%s<LastOperations>%s</LastOperations></member></Stacks></DescribeStacksResult></R>", f.state, f.serviceRole, stamp("CreationTime", created)+stamp("LastUpdatedTime", updated), last)
}

// answerEvents returns one event on each page. The emulator has dropped the
// first event of each operation, and all events of the dropped operations.
func (f *fakeEmulator) answerEvents(w io.Writer, operation, page string) {
	operations := slices.DeleteFunc(slices.Clone(f.operations), func(one fakeOperation) bool { return operation != "" && one.id != operation })
	operations = operations[:max(0, len(operations)-f.dropped)]
	at, _ := strconv.Atoi(page)
	members, next := "", ""
	if at < len(operations) {
		one := operations[at]
		members = "<member><OperationId>" + one.id + "</OperationId><OperationType>" + one.kind + "</OperationType><LogicalResourceId>Other</LogicalResourceId>" + stamp("Timestamp", one.start.Add(time.Hour)) + stamp("StartTime", one.start) + stamp("EndTime", one.end) + "</member>"
	}
	if at+1 < len(operations) {
		next = "<NextToken>" + strconv.Itoa(at+1) + "</NextToken>"
	}
	fmt.Fprintf(w, "<R><DescribeEventsResult><OperationEvents>%s</OperationEvents>%s</DescribeEventsResult></R>", members+members, next)
}

// set changes the emulator while the worker of an earlier stack can call it.
func (f *fakeEmulator) set(change func()) { f.mu.Lock(); defer f.mu.Unlock(); change() }

// changes returns the calls that do more than read.
func (f *fakeEmulator) changes() (found []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, call := range f.calls {
		if _, operation, _ := strings.Cut(call, " "); !strings.HasPrefix(operation, "Get") && !strings.HasPrefix(operation, "List") {
			found = append(found, call)
		}
	}
	return found
}

func (f *fakeEmulator) called(operation string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	count := 0
	for _, call := range f.calls {
		if call == operation || strings.HasSuffix(call, " "+operation) {
			count++
		}
	}
	return count
}

func (f *fakeEmulator) sent() map[string]any {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	var template map[string]any
	if err := json.Unmarshal([]byte(f.stack.Get("TemplateBody")), &template); err != nil {
		f.t.Fatalf("no JSON template was sent: %v", err)
	}
	return object(template["Resources"])
}

func zipFile(t *testing.T, names ...string) string {
	t.Helper()
	if names == nil {
		names = []string{"python/tool.py"}
	}
	var data bytes.Buffer
	archive := zip.NewWriter(&data)
	for _, name := range names {
		if file, err := archive.Create(name); err != nil {
			t.Fatal(err)
		} else if _, err = file.Write([]byte("pass")); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "layer.zip")
	if err := os.WriteFile(path, data.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func provisioningRoutes(t *testing.T, f *fakeEmulator, layers ...string) *ServiceRoutes {
	t.Helper()
	return typedRoutes(t, f, provision.Types, layers...)
}

func typedRoutes(t *testing.T, f *fakeEmulator, types []string, layers ...string) *ServiceRoutes {
	t.Helper()
	routes := &ServiceRoutes{
		external: map[string]bool{"cloudformation": true, "sts": true},
		browser:  true,
		roles:    &emulatorRoleGrants{},
		emulator: &localEmulator{host: f.server.Listener.Addr().String(), key: "EmulatorOperator", secret: "operator-secret", transport: f.server.Client().Transport.(*http.Transport).Clone()},
	}
	if err := routes.ConfigureProvisioning(types, layers); err != nil {
		t.Fatal(err)
	}
	if routes.channel.pause != answerPause {
		t.Fatal("the emulator could miss an early answer")
	}
	routes.channel.pause = 0
	t.Cleanup(routes.Close)
	return routes
}

// compositeRoutes also divide the stacks with web ACLs.
func compositeRoutes(t *testing.T, f *fakeEmulator, types []string) *ServiceRoutes {
	t.Helper()
	routes := typedRoutes(t, f, types)
	routes.stacks = &routedStacks{edge: true, waf: true, plans: map[string]*routedPlan{}}
	if err := routes.ConfigureProvisioning(types, nil); err != nil {
		t.Fatal(err)
	}
	routes.channel.pause = 0
	return routes
}

// operatorCall sends a CloudFormation query as the verified operator.
func operatorCall(t *testing.T, routes *ServiceRoutes, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	if !routes.Forward(w, operatorRequest(t.Context(), "cloudformation", "", form.Encode())) {
		t.Fatal("CloudFormation was not delegated")
	}
	return w
}

// grantRole is what an AssumeRole of the emulator leaves behind.
func grantRole(t *testing.T, routes *ServiceRoutes, as signer, end time.Time) {
	t.Helper()
	if !routes.roles.remember(nil, fmt.Appendf(nil, "<AssumeRoleResponse><AssumeRoleResult><Credentials><AccessKeyId>%s</AccessKeyId><SecretAccessKey>%s</SecretAccessKey><SessionToken>%s</SessionToken><Expiration>%s</Expiration></Credentials></AssumeRoleResult></AssumeRoleResponse>",
		as.key, as.secret, as.token, end.UTC().Format(time.RFC3339Nano)), false, time.Now()) {
		t.Fatal("grant refused")
	}
}

// roleRequest is a request that a role signed at a time.
func roleRequest(ctx context.Context, as signer, service, operation, body string, at time.Time) *http.Request {
	now := at.UTC()
	s := sdkSignature{service: service, region: "us-east-1", date: now.Format("20060102"), headers: "content-type;host;x-amz-date;x-amz-security-token"}
	s.scope = s.date + "/us-east-1/" + service + "/aws4_request"
	r := httptest.NewRequest(http.MethodPost, "https://127.0.0.1:443/", strings.NewReader(body)).WithContext(ctx)
	r.URL, r.TLS = &url.URL{Path: "/"}, &tls.ConnectionState{}
	r.Header = http.Header{"Content-Type": {"application/x-www-form-urlencoded"}, "X-Amz-Date": {now.Format("20060102T150405Z")}, "X-Amz-Security-Token": {as.token}}
	if operation != "" {
		r.Header.Set("Content-Type", "application/x-amz-json-1.1")
		r.Header.Set("X-Amz-Target", routeTargets[service]+operation)
		s.headers += ";x-amz-target"
	}
	signLikeSDK(r, as, s, []byte(body))
	return r
}

// operatorRequest is a request whose signature the simulator has verified.
func operatorRequest(ctx context.Context, service, operation, body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "https://127.0.0.1/", strings.NewReader(body))
	r.URL = &url.URL{Path: "/"}
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if operation != "" {
		r.Header.Set("Content-Type", "application/x-amz-json-1.1")
		r.Header.Set("X-Amz-Target", routeTargets[service]+operation)
	}
	r.Header.Set("X-Amz-Date", time.Now().UTC().Format("20060102T150405Z"))
	signature := sdkSignature{key: "TCSIMOPERATOR", service: service, region: "us-east-1", date: time.Now().UTC().Format("20060102"), headers: "content-type;host;x-amz-date"}
	signature.scope = signature.date + "/us-east-1/" + service + "/aws4_request"
	return r.WithContext(context.WithValue(ctx, routedSignatureKey{}, signature))
}

// Whoever could send to the topic or to its queue could ask for a change that
// no stack wants. Only the emulator's CloudFormation may publish.
func TestOnlyCloudFormationSendsRequests(t *testing.T) {
	f := newFakeEmulator(t)
	if w := operatorCall(t, provisioningRoutes(t, f), createStack(testTemplate(testPool))); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	const queue, others = "arn:aws:sqs:us-east-1:000000000000:tenka-provision", `{"ArnNotEquals":{"aws:PrincipalArn":"arn:aws:iam::000000000000:user/emulator"}}`
	for name, policy := range map[string][2]string{
		"topic": {f.topicPolicy, `{"Statement":[
			{"Action":"sns:Publish","Condition":{"Null":{"aws:CalledVia":"true"}},"Effect":"Deny","Principal":"*","Resource":"` + testTopic + `","Sid":"OnlyCloudFormationPublishes"},
			{"Action":["sns:SetTopicAttributes","sns:AddPermission","sns:RemovePermission","sns:DeleteTopic","sns:Subscribe"],"Condition":` + others + `,"Effect":"Deny","Principal":"*","Resource":"` + testTopic + `","Sid":"OnlyTheOperatorManages"}],"Version":"2012-10-17"}`},
		"queue": {f.queuePolicy, `{"Statement":[
			{"Action":"sqs:SendMessage","Condition":{"ArnEquals":{"aws:SourceArn":"` + testTopic + `"}},"Effect":"Allow","Principal":{"Service":"sns.amazonaws.com"},"Resource":"` + queue + `"},
			{"Action":"sqs:SendMessage","Condition":{"ArnNotEquals":{"aws:SourceArn":"` + testTopic + `"}},"Effect":"Deny","Principal":"*","Resource":"` + queue + `"},
			{"Condition":` + others + `,"Effect":"Deny","NotAction":"sqs:SendMessage","Principal":"*","Resource":"` + queue + `"}],"Version":"2012-10-17"}`},
	} {
		var want bytes.Buffer
		if err := json.Compact(&want, []byte(policy[1])); err != nil || policy[0] != want.String() {
			t.Errorf("policy of the %s: %s %v", name, policy[0], err)
		}
	}
	// Nothing listens before both policies are set.
	last := slices.IndexFunc(f.calls, func(call string) bool { return strings.HasSuffix(call, " Subscribe") })
	for _, operation := range []string{"SetTopicAttributes", "SetQueueAttributes"} {
		if set := slices.IndexFunc(f.calls, func(call string) bool { return strings.HasSuffix(call, " "+operation) }); set < 0 || set > last {
			t.Errorf("%s was call %d, Subscribe was %d", operation, set, last)
		}
	}
}

// contentHash is a CodeSha256 as Lambda writes it.
func contentHash(content string) string {
	digest := sha256.Sum256([]byte(content))
	return base64.StdEncoding.EncodeToString(digest[:])
}

// testAsking has a resource that asks Tenka for its work.
var testAsking = testTemplate(`"PoolTenkaMfa":{"Type":"Custom::TenkaUserPoolMfa","Properties":{"ServiceToken":"` + testTopic + `","TenkaSeal":"one"}}`)

func createStack(template string) url.Values {
	return url.Values{"Action": {"CreateStack"}, "Version": {"2010-05-15"}, "StackName": {"s"}, "TemplateBody": {template}}
}

func TestProvisioningPublishesLayersTheEmulatorCanRun(t *testing.T) {
	f := newFakeEmulator(t)
	const module = "python/pydantic_core/_pydantic_core.cpython-313-aarch64-linux-gnu.so"
	older := zipFile(t, module, "python/pydantic_core-2.41.5.dist-info/METADATA")
	if w := operatorCall(t, provisioningRoutes(t, f, testLayer+"="+older), createStack(testTemplate(testFunction))); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "can only replace the versions 2.50.4 and 2.50.5") || len(f.layers) != 0 {
		t.Errorf("published a layer with another pydantic_core: %d %s", w.Code, w.Body)
	}
	native := zipFile(t, module, "python/pydantic_core-2.50.5.dist-info/METADATA")
	if w := operatorCall(t, provisioningRoutes(t, f, testLayer+"="+native), createStack(testTemplate(testFunction))); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	archive := f.layers[0]["archive"]
	published, err := zip.NewReader(strings.NewReader(archive), int64(len(archive)))
	if err != nil {
		t.Fatal(err)
	}
	if len(published.File) != 2 || published.File[0].Name != "python/pydantic_core/_pydantic_core.py" {
		t.Errorf("the layer keeps its native module: %v", published.File[0].Name)
	}
}

func TestProvisioningSuppliesWhatTheEmulatorLacks(t *testing.T) {
	f := newFakeEmulator(t)
	routes := provisioningRoutes(t, f, testLayer+"="+zipFile(t))
	source := testTemplate(testRole, testFunction, testPool)
	for range 2 {
		if w := operatorCall(t, routes, createStack(source)); w.Code != http.StatusOK {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	}
	resources := f.sent()
	if got := object(object(resources["Role"])["Properties"])["ManagedPolicyArns"]; !reflect.DeepEqual(got, []any{testCopy}) {
		t.Errorf("policy: %v", got)
	}
	if got := object(object(resources["Fn"])["Properties"])["Layers"]; !reflect.DeepEqual(got, []any{"arn:aws:lambda:us-east-1:000000000000:layer:Tools:1"}) {
		t.Errorf("layer: %v", got)
	}
	seal := provision.RequestSeal("operator-secret", testStack, provision.MFAType, "PoolTenkaMfa")
	if got := object(object(resources["PoolTenkaMfa"])["Properties"]); got["ServiceToken"] != testTopic || got["TenkaSeal"] != seal {
		t.Errorf("topic and seal: %v", got)
	}
	for _, operation := range []string{"CreatePolicy", "POST /2018-10-31/layers/Tools/versions"} {
		if count := f.called(operation); count != 1 {
			t.Errorf("%s was called %d times", operation, count)
		}
	}
	f.template = f.stack.Get("TemplateBody")
	if w := operatorCall(t, routes, url.Values{"Action": {"GetTemplate"}, "StackName": {"s"}}); !strings.Contains(w.Body.String(), "<TemplateBody>"+xmlText(source)+"</TemplateBody>") {
		t.Errorf("the original template was not returned: %s", w.Body)
	}
	// Another process finds the copies of the first one.
	again := provisioningRoutes(t, f, testLayer+"="+zipFile(t))
	if w := operatorCall(t, again, createStack(testTemplate(testRole, testFunction))); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if got := object(object(f.sent()["Role"])["Properties"])["ManagedPolicyArns"]; !reflect.DeepEqual(got, []any{testCopy}) {
		t.Errorf("existing policy copy: %v", got)
	}
	if len(f.layers) != 1 {
		t.Errorf("the layer was published %d times", len(f.layers))
	}
	// Neither a name nor a description proves what a copy contains.
	f.layers[0]["sha256"] = contentHash("other")
	if w := operatorCall(t, provisioningRoutes(t, f, testLayer+"="+zipFile(t)), createStack(testTemplate(testFunction))); w.Code != http.StatusOK || len(f.layers) != 2 {
		t.Errorf("a layer with other content was used: %d %v", w.Code, f.layers)
	}
	f.policies[testCopy] = `{"Statement":[{"Effect":"Allow","Action":"*","Resource":"*"}]}`
	if w := operatorCall(t, provisioningRoutes(t, f), createStack(testTemplate(testRole))); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "different permissions") {
		t.Errorf("a policy with other permissions was used: %d %s", w.Code, w.Body)
	}
}

// The WAF extension takes its resources out of a template. What remains still
// needs what the policy gives to Tenka.
func TestProvisioningPreparesACompositeStack(t *testing.T) {
	const acl = `"Acl":{"Type":"AWS::WAFv2::WebACL","Properties":{"Scope":"REGIONAL","DefaultAction":{"Allow":{}},"VisibilityConfig":{"SampledRequestsEnabled":true,"CloudWatchMetricsEnabled":true,"MetricName":"m"}}}`
	const group = `"Group":{"Type":"AWS::Logs::LogGroup","Properties":{"LogGroupName":"aws-waf-logs-a"}}`
	const logging = `"Logging":{"Type":"AWS::WAFv2::LoggingConfiguration","Properties":{"ResourceArn":{"Fn::GetAtt":["Acl","Arn"]},"LogDestinationConfigs":[{"Fn::GetAtt":["Group","Arn"]}]}}`
	f := newFakeEmulator(t)
	f.more = func(w http.ResponseWriter, _ *http.Request, operation string, form url.Values, _ []byte) bool {
		if operation != "CreateChangeSet" {
			return false
		}
		f.stack = form
		fmt.Fprintf(w, "<CreateChangeSetResponse><CreateChangeSetResult><StackId>%s</StackId><Id>%s</Id></CreateChangeSetResult></CreateChangeSetResponse>", testStack, strings.Replace(testStack, "stack/s", "changeSet/c", 1))
		return true
	}
	routes := provisioningRoutes(t, f)
	routes.stacks = &routedStacks{waf: true, plans: map[string]*routedPlan{}}
	if err := routes.ConfigureProvisioning(provision.Types, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(routes.Close)
	change := func(resources ...string) url.Values {
		return url.Values{"Action": {"CreateChangeSet"}, "Version": {"2010-05-15"}, "StackName": {"s"}, "ChangeSetName": {"c"}, "ChangeSetType": {"CREATE"}, "TemplateBody": {testTemplate(resources...)}}
	}
	if w := operatorCall(t, routes, change(acl, group, logging, strings.Replace(testRole, testInsights, "arn:aws:iam::aws:policy/NoSuchPolicy", 1))); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "NoSuchPolicy") || len(f.stack) != 0 {
		t.Errorf("a policy that nobody has was accepted: %d %s", w.Code, w.Body)
	}
	// A composite stack holds the resources that it takes out of the template by
	// their names, too. So those must differ from every name that Tenka adds.
	const scale = `"Scale":{"Type":"AWS::ApplicationAutoScaling::ScalableTarget","Properties":{"MaxCapacity":2,"Tags":[{"Key":"a","Value":"b"}]}}`
	global := strings.Replace(acl, `"REGIONAL"`, `"CLOUDFRONT","Name":"global"`, 1)
	for id, source := range map[string]string{provision.MFASuffix: testPool, provision.TagsSuffix: scale} {
		id = map[bool]string{true: "Pool", false: "Scale"}[source == testPool] + id
		for name, test := range map[string]struct {
			resources []string
			edge      bool
		}{
			"logging": {[]string{acl, group, strings.Replace(logging, `"Logging"`, `"`+id+`"`, 1), source}, false}, "a global web ACL": {[]string{strings.Replace(global, `"Acl"`, `"`+id+`"`, 1), source}, true},
		} {
			routes.stacks.edge = test.edge
			if w := operatorCall(t, routes, change(test.resources...)); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "logical ID "+id+" is reserved") || len(f.stack) != 0 {
				t.Errorf("%s with the name %s was accepted: %d %s", name, id, w.Code, w.Body)
			}
		}
	}
	routes.stacks.edge = true
	if w := operatorCall(t, routes, change(global, testPool, scale)); w.Code != http.StatusOK || len(routes.stacks.plans) != 1 {
		t.Errorf("distinct names: %d %s", w.Code, w.Body)
	}
	// Every reader understands the escapes of JSON, in the caller's template and in
	// the one that Tenka prepared.
	for _, text := range []string{"東京", "🚀", `\ud83d\ude80`, `a\/b`} {
		var want string
		if err := json.Unmarshal([]byte(`"`+text+`"`), &want); err != nil {
			t.Fatal(err)
		}
		if rest, pools, err := planRoutedPoolMFA(`{"Description":"` + text + `","Resources":{` + testPool + `}}`); err != nil || len(pools) != 1 || !strings.Contains(rest, want) {
			t.Errorf("a pool with %s: %s, %v", text, rest, err)
		}
		for name, edge := range map[string]bool{"a global web ACL": true, "logging": false} {
			routes.stacks.edge, f.stack = edge, nil
			clear(routes.stacks.plans)
			form := change(acl, group, logging, testPool)
			if edge {
				form = change(global, testPool, scale)
			}
			form.Set("TemplateBody", strings.Replace(form.Get("TemplateBody"), "{", `{"Description":"`+text+`",`, 1))
			w := operatorCall(t, routes, form)
			var sent struct{ Description string }
			if err := json.Unmarshal([]byte(f.stack.Get("TemplateBody")), &sent); w.Code != http.StatusOK || err != nil || sent.Description != want {
				t.Errorf("%s with %s: %d %s, sent %q", name, text, w.Code, w.Body, sent.Description)
			}
		}
	}
	routes.stacks.edge, f.stack = false, nil
	clear(routes.stacks.plans)
	// The caller's own template is within the limit.
	padded := func(size int) []string {
		return []string{acl, group, logging, testRole, testPool, `"Large":{"Type":"AWS::SSM::Parameter","Properties":{"Type":"String","Value":"` + strings.Repeat("x", size) + `"}}`}
	}
	size := inlineTemplateLimit - len(testTemplate(padded(0)...))
	if w := operatorCall(t, routes, change(padded(size)...)); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "exceeds 51200 bytes") || len(f.stack) != 0 {
		t.Errorf("a prepared template over the limit was sent: %d %.200s", w.Code, w.Body)
	}
	if f.called("CreateTopic")+f.called("CreateQueue")+f.called("GetQueueUrl") != 0 || routes.channel.reads() {
		t.Errorf("a refused stack or a change set needed the queue: %v", f.calls)
	}
	source := change(acl, group, logging, testRole, testPool)
	if w := operatorCall(t, routes, source); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	sent := f.sent()
	if got := object(object(sent["Role"])["Properties"])["ManagedPolicyArns"]; !reflect.DeepEqual(got, []any{testCopy}) || sent["Logging"] != nil ||
		object(object(sent["PoolTenkaMfa"])["Properties"])["TenkaSeal"] != provision.RequestSeal("operator-secret", testStack, provision.MFAType, "PoolTenkaMfa") {
		t.Errorf("the delegated part was not prepared: %v", sent)
	}
	var kinds []string
	for _, plan := range routes.stacks.plans {
		for id := range plan.delegates {
			kinds = append(kinds, id)
		}
	}
	if slices.Sort(kinds); !reflect.DeepEqual(kinds, []string{"Acl", "Group", "Pool", "PoolTenkaMfa", "Role"}) {
		t.Errorf("expected resources: %v", kinds)
	}
	if w := operatorCall(t, routes, url.Values{"Action": {"GetTemplate"}, "Version": {"2010-05-15"}, "StackName": {"s"}}); !strings.Contains(w.Body.String(), "<TemplateBody>"+xmlText(source.Get("TemplateBody"))+"</TemplateBody>") {
		t.Errorf("the original template was not returned: %s", w.Body)
	}
}

func TestGetTemplateTrustsOnlySealedOriginals(t *testing.T) {
	f := newFakeEmulator(t)
	routes := provisioningRoutes(t, f)
	source := testTemplate(testPool)
	operatorCall(t, routes, createStack(source))
	sealed := f.stack.Get("TemplateBody")
	// Without a policy, a caller can store any metadata, also through TemplateURL.
	routes.provisioner = nil
	for template, want := range map[string]string{
		sealed: source,
		strings.Replace(sealed, `"Resources":{`, `"Resources":{"Admin":{"Type":"AWS::IAM::Role"},`, 1):                                 "",
		`{"Metadata":{"TenkaProvisioning":{"Source":"H4sIAAAAAAAA/ytJLS4BAAx+f9gEAAAA"}},"Resources":{"R":{"Type":"AWS::IAM::Role"}}}`: "",
	} {
		if want == "" {
			want = template
		}
		f.template = template
		if w := operatorCall(t, routes, url.Values{"Action": {"GetTemplate"}, "StackName": {"s"}}); !strings.Contains(w.Body.String(), "<TemplateBody>"+xmlText(want)+"</TemplateBody>") {
			t.Errorf("stored %s, got %s", template, w.Body)
		}
	}
}

// A transform changes the template that the emulator returns without a stage.
// The operator then reads the original stage, too. The processed stage shows what
// the stack really has.
func TestATemplateWithATransformComesBackAsItWas(t *testing.T) {
	role := signer{"ExampleRole01", "synthetic-role-secret", "synthetic-only-session"}
	const loop = `"Fn::ForEach::Topics":["Name",["A"],{"Topic${Name}":{"Type":"AWS::SNS::Topic"}}]`
	source := strings.Replace(testTemplate(loop, testPool), "{", `{"Transform":"AWS::LanguageExtensions",`, 1)
	for caller, key := range map[string]string{"the operator": "EmulatorOperator", "a role": role.key} {
		f := newFakeEmulator(t)
		f.secrets[role.key] = role.secret
		routes := provisioningRoutes(t, f)
		grantRole(t, routes, role, time.Now().Add(time.Hour))
		if w := operatorCall(t, routes, createStack(source)); w.Code != http.StatusOK {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		sealed := f.stack.Get("TemplateBody")
		expanded := strings.Replace(sealed, loop, `"TopicA":{"Type":"AWS::SNS::Topic"}`, 1)
		if expanded == sealed {
			t.Fatalf("no loop in %s", sealed)
		}
		for name, test := range map[string]struct {
			stage, stored, processed string
			status, refused          int // the answer, and the one of the emulator for the original stage
			want                     string
			questions                int
		}{
			"no stage":                    {"", sealed, expanded, 200, 0, source, 2},
			"no stage, without transform": {"", sealed, "", 200, 0, source, 1},
			"original":                    {"Original", sealed, expanded, 200, 0, source, 1},
			"processed":                   {"Processed", sealed, expanded, 200, 0, expanded, 1},
			"processed, no transform":     {"Processed", sealed, "", 200, 0, sealed, 1},
			"another record":              {"", strings.Replace(sealed, "SNS", "SQS", 1), expanded, 200, 0, expanded, 2},
			"a template of somebody else": {"", loop, "{}", 200, 0, "{}", 1},
			"no original stage":           {"", sealed, expanded, 502, 503, "", 2},
		} {
			f.set(func() {
				f.template, f.processed, f.calls = test.stored, test.processed, nil
				f.more = func(w http.ResponseWriter, _ *http.Request, operation string, form url.Values, _ []byte) bool {
					failed := test.refused != 0 && operation == "GetTemplate" && form.Get("TemplateStage") == "Original"
					if failed {
						w.WriteHeader(test.refused)
					}
					return failed
				}
			})
			form := url.Values{"Action": {"GetTemplate"}, "Version": {"2010-05-15"}, "StackName": {"s"}}
			if test.stage != "" {
				form.Set("TemplateStage", test.stage)
			}
			w := httptest.NewRecorder()
			if caller == "a role" {
				routes.ForwardEmulatorRole(w, roleRequest(t.Context(), role, "cloudformation", "", form.Encode(), time.Now()))
			} else {
				routes.Forward(w, operatorRequest(t.Context(), "cloudformation", "", form.Encode()))
			}
			if w.Code != test.status || test.status == 200 && !strings.Contains(w.Body.String(), "<TemplateBody>"+xmlText(test.want)+"</TemplateBody>") || len(f.calls) != test.questions || !strings.HasPrefix(f.calls[0], key+" GetTemplate") || test.questions == 2 && !strings.HasPrefix(f.calls[1], "EmulatorOperator GetTemplate") {
				t.Errorf("%s, %s: %d %s, calls %v", caller, name, w.Code, w.Body, f.calls)
			}
		}
	}
}

func TestTheQuestionForTheOriginalTemplateEndsWithTheFirstOne(t *testing.T) {
	f := newFakeEmulator(t)
	routes := provisioningRoutes(t, f)
	if w := operatorCall(t, routes, createStack(testTemplate(testPool))); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	f.template, f.calls = f.stack.Get("TemplateBody"), nil
	changed := strings.Replace(f.template, `"Resources":{`, `"Resources":{"T":{"Type":"AWS::SNS::Topic"},`, 1)
	form := url.Values{"Action": {"GetTemplate"}, "Version": {"2010-05-15"}, "StackName": {"s"}}
	for ended, want := range map[bool]int{false: http.StatusOK, true: http.StatusBadGateway} {
		first, cancel := context.WithCancel(t.Context())
		if ended {
			cancel()
		}
		request := operatorRequest(t.Context(), "cloudformation", "", form.Encode())
		w := httptest.NewRecorder()
		operator := roleGrant{signer: signer{routes.emulator.key, routes.emulator.secret, ""}}
		routes.finish(w, request, sdkSignature{service: "cloudformation", region: "eu-west-1"}, operator, []byte(form.Encode()), func() (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK, Header: http.Header{}, Request: request.WithContext(first),
				Body: io.NopCloser(strings.NewReader("<R><GetTemplateResult><TemplateBody>" + xmlText(changed) + "</TemplateBody></GetTemplateResult></R>")),
			}, nil
		})
		cancel()
		if w.Code != want {
			t.Errorf("first question ended %t: %d %s", ended, w.Code, w.Body)
		}
	}
}

func TestProvisioningLeavesSupportedTemplatesAlone(t *testing.T) {
	f := newFakeEmulator(t)
	f.policies[testInsights] = "{}"
	routes := provisioningRoutes(t, f)
	for name, template := range map[string]string{
		"the emulator has the policy": testTemplate(testRole), "no selected type": testTemplate(`"T":{"Type":"AWS::SNS::Topic"}`), "not a template": "text",
	} {
		if w := operatorCall(t, routes, createStack(template)); w.Code != http.StatusOK || f.stack.Get("TemplateBody") != template {
			t.Errorf("%s: %d %s", name, w.Code, f.stack.Get("TemplateBody"))
		}
	}
	// An answer about another policy says nothing about this one.
	f.more = func(w http.ResponseWriter, _ *http.Request, operation string, _ url.Values, _ []byte) bool {
		if operation == "GetPolicy" {
			_, _ = io.WriteString(w, "<GetPolicyResponse><GetPolicyResult><Policy><Arn>arn:aws:iam::aws:policy/Other</Arn></Policy></GetPolicyResult></GetPolicyResponse>")
		}
		return operation == "GetPolicy"
	}
	if w := operatorCall(t, routes, createStack(testTemplate(testRole))); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "cannot look up "+testInsights) {
		t.Errorf("an answer about another policy: %d %s", w.Code, w.Body)
	}
	f.more = nil
	const provider = `"P":{"Type":"AWS::Cognito::UserPoolIdentityProvider","Properties":{"ProviderDetails":{"IDPInit":%s}}}`
	if operatorCall(t, routes, createStack(testTemplate(fmt.Sprintf(provider, `"true"`)))); f.stack.Get("TemplateBody") != testTemplate(fmt.Sprintf(provider, `"true"`)) {
		t.Errorf("text details changed: %s", f.stack.Get("TemplateBody"))
	}
	if operatorCall(t, routes, createStack(testTemplate(fmt.Sprintf(provider, "true")))); object(object(object(f.sent()["P"])["Properties"])["ProviderDetails"])["IDPInit"] != "true" {
		t.Errorf("a boolean detail was not written as text: %s", f.stack.Get("TemplateBody"))
	}
	f.layers = nil
	node := createStack(testTemplate(`"N":{"Type":"AWS::Lambda::Function","Properties":{"Runtime":"nodejs24.x"}}`))
	for range 2 {
		operatorCall(t, routes, node)
	}
	if got := object(object(f.sent()["N"])["Properties"])["Layers"]; len(f.layers) != 1 || !reflect.DeepEqual(got, []any{"arn:aws:lambda:us-east-1:000000000000:layer:tenka-node-compat:1"}) {
		t.Errorf("Node.js layer: %v, published %d times", got, len(f.layers))
	}
	operatorCall(t, routes, createStack(testTemplate(`"P":{"Type":"AWS::Lambda::Function","Properties":{"Runtime":"python3.13","Handler":"app/index.handler"}},"C":{"Type":"AWS::Lambda::Function","Properties":{"Runtime":"python3.13","Handler":{"Ref":"Entry"}}}`)))
	for name, want := range map[string]any{"P": "tenka_python/app/index.handler", "C": map[string]any{"Ref": "Entry"}} {
		if got := object(object(f.sent()[name])["Properties"])["Handler"]; !reflect.DeepEqual(got, want) {
			t.Errorf("handler of %s: %v", name, got)
		}
	}
	if got := object(object(f.sent()["P"])["Properties"])["Layers"]; len(f.layers) != 2 || !reflect.DeepEqual(got, []any{"arn:aws:lambda:us-east-1:000000000000:layer:tenka-python-compat:2"}) {
		t.Errorf("Python layer: %v, published %d times", got, len(f.layers))
	}
	f.template = "<plain>"
	if w := operatorCall(t, routes, url.Values{"Action": {"GetTemplate"}}); !strings.Contains(w.Body.String(), xmlText(f.template)) {
		t.Errorf("a plain template changed: %s", w.Body)
	}
}

func TestProvisioningRefusesBeforeTheStackExists(t *testing.T) {
	for name, test := range map[string]struct {
		template, reason string
		status           map[string]int
	}{
		"unknown policy":     {strings.Replace(testTemplate(testRole), "CloudWatchLambdaInsights", "Unknown", 1), "neither emulator has", nil},
		"missing archive":    {testTemplate(testFunction), "--aws-lambda-layer", nil},
		"nested stack":       {testTemplate(testRole, `"N":{"Type":"AWS::CloudFormation::Stack"}`), "nested stack", nil},
		"reserved name":      {testTemplate(testPool, `"PoolTenkaMfa":{"Type":"AWS::SNS::Topic"}`), "is reserved", nil},
		"too large":          {testTemplate(testRole, `"Pad":{"Type":"X","Properties":{"V":"`+strings.Repeat("x", 51000)+`"}}`), "TemplateURL", nil},
		"reserved metadata":  {`{"Metadata":{"TenkaProvisioning":{}},"Resources":{}}`, "reserved metadata", nil},
		"node layer":         {testTemplate(`"N":{"Type":"AWS::Lambda::Function","Properties":{"Runtime":"nodejs24.x"}}`), "cannot publish the layer tenka-node-compat", map[string]int{"POST /2018-10-31/layers/tenka-node-compat/versions": 500}},
		"duplicate key":      {`{"Metadata":{"\u0054enkaProvisioning":{}},"Metadata":{},"Resources":{}}`, "duplicate key", nil},
		"lookup failure":     {testTemplate(testRole), "cannot look up", map[string]int{"GetPolicy": 500}},
		"copy failure":       {testTemplate(testRole), "cannot copy", map[string]int{"CreatePolicy": 500}},
		"queue failure":      {testTemplate(testPool), "provisioning queue", map[string]int{"Subscribe": 500}},
		"open topic":         {testTemplate(testPool), "provisioning queue", map[string]int{"SetTopicAttributes": 500}},
		"open queue":         {testTemplate(testPool), "provisioning queue", map[string]int{"SetQueueAttributes": 500}},
		"unknown account":    {testTemplate(testPool), "cannot read the AWS Emulator account", map[string]int{"GetCallerIdentity": 500}},
		"topic failure":      {testTemplate(testPool), "provisioning queue", map[string]int{"CreateTopic": 500}},
		"queue call refused": {testTemplate(testPool), "provisioning queue", map[string]int{"CreateQueue": 400}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeEmulator(t)
			f.status = test.status
			w := operatorCall(t, provisioningRoutes(t, f), createStack(test.template))
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), test.reason) || f.called("CreateStack") != 0 {
				t.Errorf("%d %s", w.Code, w.Body)
			}
		})
	}
	f := newFakeEmulator(t)
	f.more = func(w http.ResponseWriter, _ *http.Request, operation string, _ url.Values, _ []byte) bool {
		if operation == "GetCallerIdentity" {
			fmt.Fprint(w, "<R><GetCallerIdentityResult><Account>000000000000</Account></GetCallerIdentityResult></R>")
		}
		return operation == "GetCallerIdentity"
	}
	if w := operatorCall(t, provisioningRoutes(t, f), createStack(testTemplate(testPool))); !strings.Contains(w.Body.String(), "cannot read the identity") || f.called("CreateStack") != 0 {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	f = newFakeEmulator(t)
	f.status = map[string]int{"POST /2018-10-31/layers/Tools/versions": http.StatusRequestEntityTooLarge}
	if w := operatorCall(t, provisioningRoutes(t, f, testLayer+"="+zipFile(t)), createStack(testTemplate(testFunction))); !strings.Contains(w.Body.String(), "too large") {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

// A template that Tenka would send in another form than the caller's stays with
// the caller.
func TestProvisioningRefusesYAMLWithoutAnExactForm(t *testing.T) {
	const role = "Resources:\n  Role:\n    Type: AWS::IAM::Role\n    Properties:\n      ManagedPolicyArns: [" + testInsights + "]\n"
	for name, template := range map[string]string{
		"two documents":   role + "---\nResources: {}\n",
		"two after JSON":  testTemplate(testPool) + "\n---\nResources: {}\n",
		"two objects":     testTemplate(testPool) + testTemplate(),
		"another version": "%YAML 1.2\n---\n" + role,
		"an anchor":       role + "  T: &topic\n    Type: AWS::SNS::Topic\n",
		"a merge":         role + "  T:\n    <<: {Type: AWS::SNS::Topic}\n",
		"a list as a key": role + "Metadata:\n  ? [a, b]\n  : c\n",
		"a tagged key":    role + "Metadata:\n  !Ref a: c\n",
		"a set":           role + "Metadata:\n  a: !!set {b: null}\n",
		"ordered pairs":   role + "Metadata:\n  a: !!omap [b: c]\n",
		"bytes":           role + "Metadata:\n  a: !!binary aGk=\n",
		"a tagged date":   role + "Metadata:\n  a: !!timestamp 2012-10-17\n",
		"an unknown tag":  role + "Metadata:\n  a: !<tag:example.com,2000:x> b\n",
		"a tagged list":   role + "Metadata:\n  a: !!str [b]\n",
		"a tagged number": role + "Metadata:\n  !!int 0x10: c\n",
		"another boolean": role + "Metadata:\n  a: !!bool yes\n",
		"another null":    role + "Metadata:\n  a: !!null none\n",
		"no integer":      role + "Metadata:\n  a: !!int 1.5\n",
		"no number":       role + "Metadata:\n  a: !!int 'true'\n",
		"a tagged octal":  role + "Metadata:\n  a: !!int 010\n",
	} {
		f := newFakeEmulator(t)
		if w := operatorCall(t, provisioningRoutes(t, f), createStack(template)); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "unsupported JSON or YAML") || len(f.calls) != 0 {
			t.Errorf("%s: %d %s %v", name, w.Code, w.Body, f.calls)
		}
		if w := operatorCall(t, provisioningRoutes(t, f), updateStack(template)); w.Code != http.StatusBadRequest || len(f.calls) != 0 {
			t.Errorf("an update with %s: %d %s %v", name, w.Code, w.Body, f.calls)
		}
	}
	for name, half := range map[string]string{"a value": testTemplate(testPool, `"T":{"Type":"AWS::SNS::Topic","Metadata":"\ud800"}`), "a name": testTemplate(testPool, `"\ud800":{"Type":"AWS::SNS::Topic"}`), "bytes": testTemplate(testPool, "\"T\":{\"Type\":\"AWS::SNS::Topic\",\"Metadata\":\"\xff\"}")} {
		f := newFakeEmulator(t)
		if w := operatorCall(t, provisioningRoutes(t, f), createStack(half)); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "not UTF-8, or with half of a surrogate pair") || len(f.calls) != 0 {
			t.Errorf("%s without a character: %d %s %v", name, w.Code, w.Body, f.calls)
		}
	}
	f := newFakeEmulator(t)
	numbers := role + "Metadata: {hexadecimal: 0x10, octal: 0o10, large: 123456789012345678901234567890, decimal: 1.50, date: 2012-10-17, text: '7', whole: -42, share: 0.25, one: 1.0, zero: -0, tiny: 0.0001, account: 012345678901, infinity: .inf, billion: 1000000000, signed: +9007199254740993.0, grouped: 9_007_199_254_740_993, short: -.5, open: 5.e3, tagged: !!int '5', word: !!str 5, yes: !!bool 'True', list: !!seq [!!null '']}\n"
	if w := operatorCall(t, provisioningRoutes(t, f), createStack(numbers)); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	// Only a number that CloudFormation prints in the same way stays a number.
	for _, want := range []string{`"hexadecimal":"0x10"`, `"octal":"0o10"`, `"large":"123456789012345678901234567890"`, `"decimal":"1.50"`, `"date":"2012-10-17"`, `"text":"7"`,
		`"whole":-42`, `"share":0.25`, `"one":1.0`, `"zero":"-0"`, `"tiny":"0.0001"`, `"account":"012345678901"`, `"infinity":".inf"`, `"billion":"1000000000"`,
		`"signed":"+9007199254740993.0"`, `"grouped":"9_007_199_254_740_993"`, `"short":"-.5"`, `"open":"5.e3"`, `"tagged":5`, `"word":"5"`, `"yes":true`, `"list":[null]`} {
		if !strings.Contains(f.stack.Get("TemplateBody"), want) {
			t.Errorf("%s is missing in %s", want, f.stack.Get("TemplateBody"))
		}
	}
}

// A template that looks like JSON is YAML if a comment follows it.
func TestACommentAfterATemplateKeepsItsPreparation(t *testing.T) {
	const comment = " # note\n"
	f := newFakeEmulator(t)
	routes := provisioningRoutes(t, f)
	renamed := testTemplate(`"Pool":{"Type":"AWS::Cognito::UserPool","Properties":{"UserPoolName":"n"}}`) + comment
	change := updateStack(renamed)
	change.Set("Action", "CreateChangeSet")
	for _, form := range []url.Values{createStack(testTemplate(testPool) + comment), updateStack(renamed), change} {
		if w := operatorCall(t, routes, form); w.Code != http.StatusOK || object(object(f.sent()["PoolTenkaMfa"])["Properties"])["MfaConfiguration"] != "ON" {
			t.Fatalf("%s: %d %s, sent %s", form.Get("Action"), w.Code, w.Body, f.stack.Get("TemplateBody"))
		}
		f.template = f.stack.Get("TemplateBody")
		if w := operatorCall(t, routes, url.Values{"Action": {"GetTemplate"}, "StackName": {"s"}}); !strings.Contains(w.Body.String(), "<TemplateBody>"+xmlText(form.Get("TemplateBody"))+"</TemplateBody>") {
			t.Errorf("%s: the original template was not returned: %s", form.Get("Action"), w.Body)
		}
	}
}

// The preparation compresses the original template, so its result can be
// smaller than the source.
func TestProvisioningLeavesOversizedSourcesToTheEmulator(t *testing.T) {
	padded := func(size int) string {
		empty := len(testTemplate(testRole)) + len("\n")
		return testTemplate(testRole) + strings.Repeat("\n", size-empty+1)
	}
	for size, prepared := range map[int]bool{inlineTemplateLimit: true, inlineTemplateLimit + 1: false} {
		f := newFakeEmulator(t)
		source := padded(size)
		if w := operatorCall(t, provisioningRoutes(t, f), createStack(source)); w.Code != http.StatusOK || len(source) != size || (f.stack.Get("TemplateBody") != source) != prepared {
			t.Errorf("%d bytes: %d, sent %d bytes", size, w.Code, len(f.stack.Get("TemplateBody")))
		}
	}
	// The prepared object has the limit of an object.
	for name, test := range map[string]struct {
		source string
		status int
	}{
		"too large when prepared": {testTemplate(testRole, `"Pad":{"Type":"X","Properties":{"V":"`+noise(1<<20-2000)+`"}}`), http.StatusBadRequest},
		"too large at once":       {testTemplate(testRole, `"Pad":{"Type":"X","Properties":{"V":"`+noise(1<<20)+`"}}`), http.StatusOK},
	} {
		f := newFakeEmulator(t)
		f.objects["/templates/t.json"] = test.source
		form := url.Values{"Action": {"CreateStack"}, "StackName": {"s"}, "TemplateURL": {"https://s3.us-east-1.amazonaws.com/templates/t.json"}}
		if w := operatorCall(t, provisioningRoutes(t, f), form); w.Code != test.status || len(f.objects) != 1 || test.status == http.StatusOK && f.stack.Get("TemplateURL") != form.Get("TemplateURL") {
			t.Errorf("%s: %d %s, %d objects", name, w.Code, w.Body, len(f.objects))
		}
	}
}

// noise is text that does not compress to much less than its size.
func noise(size int) string {
	var text strings.Builder
	for block := sha256.Sum256(nil); text.Len() < size; block = sha256.Sum256(block[:]) {
		text.WriteString(base64.StdEncoding.EncodeToString(block[:]))
	}
	return text.String()[:size]
}

// Nothing is published for a function that cannot load the layer.
func TestProvisioningPublishesOnlyLayersInUse(t *testing.T) {
	five := `"Layers":[` + strings.TrimSuffix(strings.Repeat(`{"Ref":"L"},`, 5), ",") + `]`
	for name, properties := range map[string]string{
		"five layers":          `"Runtime":"python3.13",` + five,
		"computed layers":      `"Runtime":"python3.13","Layers":{"Fn::Split":[",",{"Ref":"L"}]}`,
		"computed environment": `"Runtime":"nodejs24.x","Environment":{"Fn::If":["C",{"Variables":{}},{"Ref":"AWS::NoValue"}]}`,
		"computed variables":   `"Runtime":"nodejs24.x","Environment":{"Variables":{"Ref":"V"}}`,
		"another runtime":      `"Runtime":"java21"`,
	} {
		f := newFakeEmulator(t)
		source := testTemplate(`"F":{"Type":"AWS::Lambda::Function","Properties":{` + properties + `}}`)
		if w := operatorCall(t, provisioningRoutes(t, f), createStack(source)); w.Code != http.StatusOK || f.stack.Get("TemplateBody") != source || len(f.calls) != 1 {
			t.Errorf("%s: %d %s, calls %v", name, w.Code, f.stack.Get("TemplateBody"), f.calls)
		}
	}
}

func TestProvisioningRepeatsNoLayer(t *testing.T) {
	const versions = "/2018-10-31/layers/Tools/versions"
	source := createStack(testTemplate(testFunction))
	layerOf := func(f *fakeEmulator) any {
		layers, _ := object(object(f.sent()["Fn"])["Properties"])["Layers"].([]any)
		return layers[0]
	}
	f := newFakeEmulator(t)
	routes := provisioningRoutes(t, f, testLayer+"="+zipFile(t))
	if w := operatorCall(t, routes, source); w.Code != http.StatusOK || len(f.layers) != 1 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	// Somebody deletes the copy between two updates.
	f.layers[0]["LayerVersionArn"] = "arn:aws:lambda:us-east-1:000000000000:layer:Tools:9"
	f.layers[0]["Description"] = ""
	if w := operatorCall(t, routes, source); w.Code != http.StatusOK || len(f.layers) != 2 || layerOf(f) != f.layers[1]["LayerVersionArn"] {
		t.Errorf("%d %s, layers %v", w.Code, w.Body, f.layers)
	}
	// Another process finds the copy on the second page.
	f.more = func(w http.ResponseWriter, r *http.Request, operation string, _ url.Values, _ []byte) bool {
		if operation != "GET "+versions {
			return false
		}
		page := map[string]any{"NextMarker": "more", "LayerVersions": f.layers[:1]}
		if r.URL.Query().Get("Marker") == "more" {
			page = map[string]any{"LayerVersions": f.layers[1:]}
		}
		_ = json.NewEncoder(w).Encode(page)
		return true
	}
	if w := operatorCall(t, provisioningRoutes(t, f, testLayer+"="+zipFile(t)), source); w.Code != http.StatusOK || len(f.layers) != 2 || layerOf(f) != f.layers[1]["LayerVersionArn"] {
		t.Errorf("%d %s, %d layers", w.Code, w.Body, len(f.layers))
	}
	for name, test := range map[string]struct {
		operation string
		status    int
		body      string
	}{
		"a throttled lookup":  {"GET /2018-10-31/layers", http.StatusTooManyRequests, ""},
		"a failed lookup":     {"GET /2018-10-31/layers", http.StatusServiceUnavailable, ""},
		"a throttled list":    {"GET " + versions, http.StatusTooManyRequests, ""},
		"a forbidden list":    {"GET " + versions, http.StatusForbidden, ""},
		"a malformed list":    {"GET " + versions, http.StatusOK, "x"},
		"no list":             {"GET " + versions, http.StatusOK, "{}"},
		"a list that is null": {"GET " + versions, http.StatusOK, "null"},
		"versions of null":    {"GET " + versions, http.StatusOK, `{"LayerVersions":null}`},
		"no ARN":              {"GET " + versions, http.StatusOK, `{"LayerVersions":[{"Description":"Local copy of ` + testLayer + `"}]}`},
		"no version":          {"GET " + versions, http.StatusOK, `{"LayerVersions":[{"LayerVersionArn":"arn:aws:lambda:us-east-1:000000000000:layer:Tools"}]}`},
		"another layer":       {"GET " + versions, http.StatusOK, `{"LayerVersions":[{"LayerVersionArn":"arn:aws:lambda:us-east-1:000000000000:layer:Other:1"}]}`},
		"another region":      {"GET " + versions, http.StatusOK, `{"LayerVersions":[{"LayerVersionArn":"arn:aws:lambda:eu-west-1:000000000000:layer:Tools:1"}]}`},
		"another account":     {"GET " + versions, http.StatusOK, `{"LayerVersions":[{"LayerVersionArn":"` + testLayer + `"}]}`},
		// An unknown layer has an empty list, so this answer is about something else.
		"a list that is not found": {"GET " + versions, http.StatusNotFound, ""},
		"a lookup without a layer": {"GET /2018-10-31/layers", http.StatusOK, "{}"},
		"a lookup of another":      {"GET /2018-10-31/layers", http.StatusOK, `{"LayerVersionArn":"arn:aws:lambda:us-east-1:017000801446:layer:Tools:47","Content":{"CodeSha256":"` + contentHash("other") + `"}}`},
		"a malformed publication":  {"POST " + versions, http.StatusCreated, "x"},
		// The account of the ARN is not the one of the emulator, so only the
		// identity can tell what the refusal means.
		"an unread account": {"GetCallerIdentity", http.StatusServiceUnavailable, ""},
	} {
		f := newFakeEmulator(t)
		f.status["GET /2018-10-31/layers"] = http.StatusForbidden
		f.more = func(w http.ResponseWriter, _ *http.Request, operation string, _ url.Values, _ []byte) bool {
			if operation == test.operation {
				w.WriteHeader(test.status)
				_, _ = io.WriteString(w, test.body)
			}
			return operation == test.operation
		}
		if test.operation == "GET /2018-10-31/layers" {
			delete(f.status, test.operation)
		}
		if w := operatorCall(t, provisioningRoutes(t, f, testLayer+"="+zipFile(t)), source); w.Code != http.StatusBadRequest || len(f.layers) != 0 || f.called("CreateStack") != 0 {
			t.Errorf("%s: %d %s, published %d layers", name, w.Code, w.Body, len(f.layers))
		}
	}
	// A version with the right description can be the copy, so it has to be read.
	const copied = "arn:aws:lambda:us-east-1:000000000000:layer:Tools:1"
	version := func(arn, digest string) string {
		return `{"LayerVersionArn":"` + arn + `","Content":{"CodeSha256":"` + digest + `"}}`
	}
	for name, test := range map[string]struct {
		status    int
		body      string
		published bool
	}{
		"throttled": {http.StatusTooManyRequests, "", false}, "failed": {http.StatusServiceUnavailable, "", false}, "forbidden": {http.StatusForbidden, "", false},
		"malformed": {http.StatusOK, "x", false}, "without a digest": {http.StatusOK, version(copied, ""), false},
		"with a short digest": {http.StatusOK, version(copied, "b3RoZXI="), false}, "with a digest that is no base64": {http.StatusOK, version(copied, "?"), false},
		"without its ARN": {http.StatusOK, version("", contentHash("other")), false}, "another version": {http.StatusOK, version(copied+"0", contentHash("other")), false},
		"deleted": {http.StatusNotFound, "", true}, "other content": {http.StatusOK, version(copied, contentHash("other")), true},
	} {
		f := newFakeEmulator(t)
		archive := testLayer + "=" + zipFile(t)
		operatorCall(t, provisioningRoutes(t, f, archive), source)
		f.stack = nil
		f.set(func() {
			f.more = func(w http.ResponseWriter, r *http.Request, operation string, _ url.Values, _ []byte) bool {
				asked := operation == "GET /2018-10-31/layers" && r.URL.Query().Get("Arn") == copied
				if asked {
					w.WriteHeader(test.status)
					_, _ = io.WriteString(w, test.body)
				}
				return asked
			}
		})
		if w := operatorCall(t, provisioningRoutes(t, f, archive), source); (w.Code == http.StatusOK) != test.published || (len(f.layers) == 2) != test.published || (f.stack != nil) != test.published {
			t.Errorf("the copy is %s: %d %s, %d layers", name, w.Code, w.Body, len(f.layers))
		}
	}
	// The copy can be on a page that nobody read.
	for name, test := range map[string]struct {
		status int
		body   string
	}{
		"not found": {http.StatusNotFound, ""}, "failed": {http.StatusServiceUnavailable, ""}, "without a list": {http.StatusOK, "{}"}, "with a list of null": {http.StatusOK, `{"LayerVersions":null}`},
	} {
		f := newFakeEmulator(t)
		f.more = func(w http.ResponseWriter, r *http.Request, operation string, _ url.Values, _ []byte) bool {
			if operation != "GET "+versions {
				return false
			}
			if r.URL.Query().Get("Marker") == "" {
				_, _ = io.WriteString(w, `{"NextMarker":"2","LayerVersions":[]}`)
				return true
			}
			w.WriteHeader(test.status)
			_, _ = io.WriteString(w, test.body)
			return true
		}
		if w := operatorCall(t, provisioningRoutes(t, f, testLayer+"="+zipFile(t)), source); w.Code != http.StatusBadRequest || len(f.layers) != 0 || f.called("GET "+versions) != 2 || f.called("CreateStack") != 0 {
			t.Errorf("the second page is %s: %d %s, %d layers", name, w.Code, w.Body, len(f.layers))
		}
	}
	// Only the version that holds the archive takes the place of the layer.
	data, err := os.ReadFile(zipFile(t))
	if err != nil {
		t.Fatal(err)
	}
	for body, used := range map[string]bool{
		version(copied, contentHash(string(data))):                                                     true,
		version(strings.Replace(copied, "Tools", "Other", 1), contentHash(string(data))):               false,
		version(strings.Replace(copied, "us-east-1", "eu-west-1", 1), contentHash(string(data))):       false,
		version(strings.Replace(copied, "000000000000", "017000801446", 1), contentHash(string(data))): false,
		version(copied+"x", contentHash(string(data))):                                                 false,
		version(copied, contentHash("other")):                                                          false,
		"":                                                                                             false, // The whole answer, but with the status of a failure.
		`{"LayerVersionArn":"` + copied + `"}`:                                                         false,
	} {
		status := http.StatusCreated
		if body == "" {
			status, body = http.StatusInternalServerError, version(copied, contentHash(string(data)))
		}
		f := newFakeEmulator(t)
		f.more = func(w http.ResponseWriter, _ *http.Request, operation string, _ url.Values, _ []byte) bool {
			if operation == "POST "+versions {
				w.WriteHeader(status)
				_, _ = io.WriteString(w, body)
			}
			return operation == "POST "+versions
		}
		w := operatorCall(t, provisioningRoutes(t, f, testLayer+"="+zipFile(t)), source)
		if (w.Code == http.StatusOK) != used || (f.called("CreateStack") == 1) != used || used && layerOf(f) != copied {
			t.Errorf("published as %s: %d %s", body, w.Code, w.Body)
		}
	}
	// Two pages that name each other have no end, and the copy can be on another.
	f = newFakeEmulator(t)
	f.more = func(w http.ResponseWriter, r *http.Request, operation string, _ url.Values, _ []byte) bool {
		if operation != "GET "+versions {
			return false
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"LayerVersions": []any{}, "NextMarker": map[string]string{"": "a", "a": "b", "b": "a"}[r.URL.Query().Get("Marker")]})
		return true
	}
	if w := operatorCall(t, provisioningRoutes(t, f, testLayer+"="+zipFile(t)), source); w.Code != http.StatusBadRequest || len(f.layers) != 0 || f.called("GET "+versions) != 3 {
		t.Errorf("%d %s, %d layers after %d pages", w.Code, w.Body, len(f.layers), f.called("GET "+versions))
	}
	// Lambda refuses a layer of an account that it does not know. For a layer of
	// the own account, the same answer says nothing.
	for arn, supplied := range map[string]bool{testLayer: true, "arn:aws:lambda:us-east-1:000000000000:layer:Tools:46": false} {
		for _, status := range []int{http.StatusBadRequest, http.StatusForbidden} {
			f := newFakeEmulator(t)
			f.status["GET /2018-10-31/layers"] = status
			if w := operatorCall(t, provisioningRoutes(t, f, arn+"="+zipFile(t)), createStack(testTemplate(strings.Replace(testFunction, testLayer, arn, 1)))); (w.Code == http.StatusOK) != supplied || (len(f.layers) == 1) != supplied {
				t.Errorf("%s, HTTP %d: %d %s, %d layers", arn, status, w.Code, w.Body, len(f.layers))
			}
		}
	}
}

// A process that runs for days sees the same changes as a new one.
func TestProvisioningComparesItsCopiesOnEveryUpdate(t *testing.T) {
	f := newFakeEmulator(t)
	path := zipFile(t)
	routes := provisioningRoutes(t, f, testLayer+"="+path)
	source := createStack(testTemplate(testRole, testFunction))
	used := func() []any {
		t.Helper()
		if w := operatorCall(t, routes, source); w.Code != http.StatusOK {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		sent := f.sent()
		return []any{object(object(sent["Role"])["Properties"])["ManagedPolicyArns"].([]any)[0], object(object(sent["Fn"])["Properties"])["Layers"].([]any)[0]}
	}
	replace := func(names ...string) {
		t.Helper()
		data, err := os.ReadFile(zipFile(t, names...))
		if err == nil {
			err = os.WriteFile(path, data, 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	const copied = "arn:aws:lambda:us-east-1:000000000000:layer:Tools:"
	if got := used(); !reflect.DeepEqual(got, []any{testCopy, copied + "1"}) {
		t.Fatalf("copies: %v", got)
	}
	replace("python/other.py")
	if got := used(); got[1] != copied+"2" {
		t.Errorf("the archive changed, and the stack got %v", got[1])
	}
	replace("python/pydantic_core/_pydantic_core.so", "python/pydantic_core-2.41.5.dist-info/METADATA")
	if w := operatorCall(t, routes, source); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "can only replace the versions") {
		t.Errorf("another pydantic_core was accepted: %d %s", w.Code, w.Body)
	}
	replace("python/other.py")
	document := f.policies[testCopy]
	f.policies[testCopy] = `{"Statement":[{"Effect":"Allow","Action":"*","Resource":"*"}]}`
	if w := operatorCall(t, routes, source); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "different permissions") {
		t.Errorf("a policy with other permissions was used: %d %s", w.Code, w.Body)
	}
	f.policies[testCopy] = document
	f.set(func() { f.status["GetPolicyVersion"] = http.StatusServiceUnavailable })
	if w := operatorCall(t, routes, source); w.Code != http.StatusBadRequest || strings.Contains(w.Body.String(), "different permissions") {
		t.Errorf("a policy that nobody read was compared: %d %s", w.Code, w.Body)
	}
	f.set(func() { delete(f.status, "GetPolicyVersion") })
	delete(f.policies, testCopy)
	if got := used(); got[0] != testCopy || f.policies[testCopy] == "" {
		t.Errorf("a deleted copy was not made again: %v", got[0])
	}
	// The emulator gains both originals.
	f.policies[testInsights] = "{}"
	f.layers = append(f.layers, map[string]string{"LayerVersionArn": testLayer, "sha256": contentHash("original")})
	if w := operatorCall(t, routes, source); w.Code != http.StatusOK || f.stack.Get("TemplateBody") != source.Get("TemplateBody") {
		t.Errorf("the originals were still replaced: %d %s", w.Code, f.stack.Get("TemplateBody"))
	}
}

func TestProvisioningUsesOnlyThePolicyThatItMade(t *testing.T) {
	for _, arn := range []string{"", testInsights, strings.Replace(testCopy, "000000000000", "111111111111", 1), testCopy + "2"} {
		f := newFakeEmulator(t)
		f.more = func(w http.ResponseWriter, _ *http.Request, operation string, _ url.Values, _ []byte) bool {
			if operation == "CreatePolicy" {
				fmt.Fprintf(w, "<CreatePolicyResponse><CreatePolicyResult><Policy><Arn>%s</Arn></Policy></CreatePolicyResult></CreatePolicyResponse>", arn)
			}
			return operation == "CreatePolicy"
		}
		if w := operatorCall(t, provisioningRoutes(t, f), createStack(testTemplate(testRole))); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "cannot copy "+testInsights) || f.stack != nil {
			t.Errorf("a copy with the ARN %q was used: %d %s", arn, w.Code, w.Body)
		}
	}
}

func TestLayerArchivesHaveTheirLimitWhenRead(t *testing.T) {
	data, err := os.ReadFile(zipFile(t))
	if err != nil {
		t.Fatal(err)
	}
	// The file grew after its size was looked up.
	if _, err := layerArchive("layer.zip", io.MultiReader(bytes.NewReader(make([]byte, layerArchiveLimit)), bytes.NewReader(data))); err == nil || !strings.Contains(err.Error(), "exceeds 50 MiB") {
		t.Errorf("an archive over the limit: %v", err)
	}
	// The module that replaces a native one is larger than this one was.
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	for _, name := range []string{"python/pydantic_core/_pydantic_core.so", "python/pydantic_core-2.50.5.dist-info/METADATA", "python/data"} {
		file, err := writer.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
		if err == nil && name == "python/data" {
			_, err = file.Write(make([]byte, layerArchiveLimit-2000))
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(t.TempDir(), "layer.zip")
	if err := errors.Join(writer.Close(), os.WriteFile(path, archive.Bytes(), 0o600)); err != nil || archive.Len() > layerArchiveLimit {
		t.Fatalf("%v, %d bytes", err, archive.Len())
	}
	f := newFakeEmulator(t)
	if w := operatorCall(t, provisioningRoutes(t, f, testLayer+"="+path), createStack(testTemplate(testFunction))); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "after its native module") || f.called("GET /2018-10-31/layers/Tools/versions") != 0 {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

func updateStack(template string) url.Values {
	form := createStack(template)
	form.Set("Action", "UpdateStack")
	return form
}

// The emulator resets the MFA policy of a pool with each update of the pool.
func TestAPoolKeepsItsMFAThroughUpdatesThatLeaveItOut(t *testing.T) {
	f := newFakeEmulator(t)
	routes := provisioningRoutes(t, f)
	pool := func(properties string) string {
		return testTemplate(`"Pool":{"Type":"AWS::Cognito::UserPool","Properties":{` + properties + `}}`)
	}
	send := func(routes *ServiceRoutes, form url.Values) *httptest.ResponseRecorder {
		t.Helper()
		f.stack = nil
		w := operatorCall(t, routes, form)
		if f.stack != nil {
			f.template = f.stack.Get("TemplateBody")
		}
		return w
	}
	if w := send(routes, createStack(testTemplate(testPool))); w.Code != http.StatusOK || f.called("GetTemplate") != 0 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	// Without the MFA properties and with another change, then the same once
	// more, then a third change as a change set.
	change := url.Values{"Action": {"CreateChangeSet"}, "StackName": {"s"}, "ChangeSetName": {"c"}, "TemplateBody": {pool(`"UserPoolName":"c"`)}}
	for name, form := range map[string][]url.Values{"a": {updateStack(pool(`"UserPoolName":"a"`)), updateStack(pool(`"UserPoolName":"a"`))}, "c": {change}} {
		var sent string
		for _, form := range form {
			if w := send(routes, form); w.Code != http.StatusOK {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
			properties := object(object(f.sent()["PoolTenkaMfa"])["Properties"])
			if properties["MfaConfiguration"] != "ON" || object(properties["Pool"])["UserPoolName"] != name || object(object(f.sent()["Pool"])["Properties"])["MfaConfiguration"] != nil {
				t.Errorf("%s: helper %v", name, properties)
			}
			if original, ok := provision.Original([]byte(f.template), "operator-secret"); !ok || string(original) != form.Get("TemplateBody") {
				t.Errorf("%s: original %s", name, original)
			}
			if resources, _ := json.Marshal(f.sent()); sent != "" && sent != string(resources) {
				t.Errorf("an update without a change sends %s after %s", resources, sent)
			} else {
				sent = string(resources)
			}
		}
	}
	// The condition decides in the emulator whether the pool loses its policy.
	const perhapsOff = `"MfaConfiguration":{"Fn::If":["TurnOff","OFF",{"Ref":"AWS::NoValue"}]}`
	if w := send(routes, updateStack(pool(`"UserPoolName":"b",`+perhapsOff))); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "Pool: the template leaves out MfaConfiguration") || f.stack != nil {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	// A policy that no longer gives pools to Tenka cannot keep it.
	for name, types := range map[string][]string{"another type": {"AWS::IAM::Role"}, "no type": nil} {
		other := typedRoutes(t, f, types)
		for _, form := range []url.Values{updateStack(pool(`"UserPoolName":"b"`)), change} {
			if w := send(other, form); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "Pool: the template no longer states the MFA policy") || f.stack != nil {
				t.Errorf("%s: %d %s", name, w.Code, w.Body)
			}
		}
		prepared := f.template
		if w := send(other, updateStack(pool(`"UserPoolName":"b",`+perhapsOff))); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "Pool: the template leaves out MfaConfiguration") || f.stack != nil {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
		for _, form := range []url.Values{updateStack(pool(`"MfaConfiguration":"OFF"`)), {"Action": {"UpdateStack"}, "StackName": {"s"}, "UsePreviousTemplate": {"true"}}} {
			if w := send(other, form); w.Code != http.StatusOK || f.stack.Encode() != form.Encode() {
				t.Errorf("%s: %d %s, sent %v", name, w.Code, w.Body, f.stack)
			}
			f.template = prepared
		}
		f.set(func() { f.status["GetTemplate"] = http.StatusServiceUnavailable })
		if w := send(other, updateStack(pool(""))); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "cannot read the present template") || f.stack != nil {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
		f.set(func() { delete(f.status, "GetTemplate") })
	}
	// The template can come from S3, and a stack that does not exist has none.
	f.objects["/templates/t.json"] = pool(`"UserPoolName":"b"`)
	remote := url.Values{"Action": {"UpdateStack"}, "StackName": {"s"}, "TemplateURL": {"https://s3.us-east-1.amazonaws.com/templates/t.json"}}
	if w := send(typedRoutes(t, f, nil), remote); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "no longer states") || f.stack != nil {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	// Only a complete answer about this stack says that there is none. Every other
	// one refuses the update, although the stack can really be missing.
	failure := func(code, message string) string {
		return "<ErrorResponse><Error><Code>" + code + "</Code><Message>" + message + "</Message></Error></ErrorResponse>"
	}
	for _, test := range []struct {
		stack   string
		status  int
		body    string
		missing bool
	}{
		{"s", 400, failure("ValidationError", "Stack with id s does not exist"), true},
		{"s", 400, failure("ValidationError", "Stack 's' does not exist"), true},
		{"s", 400, failure("ValidationError", "Stack [s] does not exist"), true},
		{testStack, 400, failure("ValidationError", "Stack with id "+testStack+" does not exist"), true},
		{"s", 200, failure("ValidationError", "Stack with id s does not exist"), false},
		{"s", 400, failure("ValidationError", "Stack with id t does not exist"), false},
		{"s", 400, failure("ValidationError", "Stack with id "+testStack+" does not exist"), false},
		{"s", 400, failure("ValidationError", "Resource R does not exist for stack s"), false},
		{"s", 400, failure("ValidationError", "Resource  does not exist for stack s"), false},
		{"s", 400, failure("ValidationError", "The request is invalid"), false},
		{"s", 400, failure("ValidationError", ""), false},
		{"s", 400, failure("ValidationError", "Template does not exist for stack [s] in CREATE_FAILED state"), false},
		{"s", 400, failure("ChangeSetNotFound", "ChangeSet [] does not exist"), false},
		{"s", 400, failure("Throttling", "Stack with id s does not exist"), false},
		{"s", 400, "<ErrorResponse><Error><Code>ValidationError</Code><Message>Stack with id s does not exist</Message>", false},
		{"s", 500, "<R><GetTemplateResult><TemplateBody>" + pool("") + "</TemplateBody></GetTemplateResult></R>", false},
		{"s", 200, "<R><GetTemplateResult><TemplateBody>" + pool("") + "</TemplateBody>", false},
		{"s", 200, "<R><GetTemplateResult><TemplateBody>{</TemplateBody></GetTemplateResult></R>", false},
		{"s", 200, "<R><GetTemplateResult><TemplateBody>{}</TemplateBody></GetTemplateResult></R>", false},
		{"s", 200, "<R/>", false},
	} {
		f.set(func() {
			f.more = func(w http.ResponseWriter, _ *http.Request, operation string, _ url.Values, _ []byte) bool {
				if operation == "GetTemplate" {
					w.WriteHeader(test.status)
					_, _ = io.WriteString(w, test.body)
				}
				return operation == "GetTemplate"
			}
		})
		for name, types := range map[string][]string{"every type": provision.Types, "no type": nil} {
			form := updateStack(pool(""))
			form.Set("StackName", test.stack)
			w := send(typedRoutes(t, f, types), form)
			if (w.Code == http.StatusOK) != test.missing || (f.stack != nil) != test.missing || !test.missing && !strings.Contains(w.Body.String(), "cannot read the present template") {
				t.Errorf("%s, HTTP %d %s: %d %s", name, test.status, test.body, w.Code, w.Body)
			}
		}
	}
	f.set(func() { f.more = nil })
	// A stack that Tenka never prepared goes to the emulator as before. That
	// includes a template in a form that Tenka never writes.
	for _, types := range [][]string{provision.Types, nil} {
		for _, present := range []string{pool(""), `{"Resources":{},"Resources":{}}`, "Resources:\n  T: &topic\n    Type: AWS::SNS::Topic\n", "%YAML 1.2\n---\nResources: {}\n", "{\"Resources\": {}, # a comment\n  \"Description\": \"\\/\"}"} {
			f.template = present
			if w := send(typedRoutes(t, f, types), updateStack(pool(`"UserPoolName":"b"`))); w.Code != http.StatusOK || f.stack.Get("TemplateBody") != pool(`"UserPoolName":"b"`) {
				t.Errorf("%s: %d %s", present, w.Code, w.Body)
			}
		}
	}
}

// reads reports whether a call started to read the queue of a region.
func (c *provisionChannel) reads() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.looked)+len(c.serving) != 0
}

func TestACompositeStackEndsWithoutAQueue(t *testing.T) {
	f := newFakeEmulator(t)
	routes := typedRoutes(t, f, nil)
	routes.channel, routes.stacks = nil, &routedStacks{waf: true, plans: map[string]*routedPlan{}}
	if w := operatorCall(t, routes, url.Values{"Action": {"DeleteStack"}, "Version": {"2010-05-15"}, "StackName": {"s"}}); w.Code != http.StatusOK || f.called("DeleteStack") != 1 {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

func TestADeploymentKeepsItsOwnerIfItsEndDeletesFiles(t *testing.T) {
	deploy := func(retain string) string {
		return testTemplate(`"Fn":{"Type":"AWS::Lambda::Function","Properties":{}}`, `"Deploy":{"Type":"Custom::CDKBucketDeployment","Properties":{"ServiceToken":{"Fn::GetAtt":["Fn","Arn"]},"RetainOnDelete":`+retain+`}}`)
	}
	f := newFakeEmulator(t)
	if w := operatorCall(t, provisioningRoutes(t, f), createStack(deploy("false"))); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	byTenka := f.stack.Get("TemplateBody")
	if w := operatorCall(t, provisioningRoutes(t, f), createStack(deploy("true"))); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	kept := f.stack.Get("TemplateBody")
	for name, test := range map[string]struct {
		present, next string
		types         []string
		allowed       bool
	}{
		"to Tenka":                       {deploy("false"), deploy("false"), provision.Types, false},
		"to Tenka with the files":        {deploy("true"), deploy("true"), provision.Types, true},
		"to the emulator":                {byTenka, deploy("false"), []string{"AWS::IAM::Role"}, false},
		"to the emulator without types":  {byTenka, deploy("false"), nil, false},
		"to the emulator with the files": {kept, deploy("true"), nil, true},
		"the same owner":                 {byTenka, deploy("false"), provision.Types, true},
	} {
		for _, composite := range []bool{false, true} {
			f := newFakeEmulator(t)
			f.template = test.present
			routes := typedRoutes(t, f, test.types)
			if composite {
				routes = compositeRoutes(t, f, test.types)
			}
			form := updateStack(test.next)
			form.Set("Version", "2010-05-15")
			w := operatorCall(t, routes, form)
			if routes.channel.reads() != test.allowed {
				t.Errorf("%s: the queue is read: %v", name, !test.allowed)
			}
			if (w.Code == http.StatusOK) != test.allowed || (f.stack != nil) != test.allowed || !test.allowed && (!strings.Contains(w.Body.String(), "Deploy: this bucket deployment changes its owner") || f.changes() != nil) {
				t.Errorf("%s: %d %s, changes %v", name, w.Code, w.Body, f.changes())
			}
		}
	}
}

// deletedStack is the answer about testStack after its deletion.
const deletedStack = "<DescribeStacksResponse><DescribeStacksResult><Stacks><member><StackId>" + testStack + "</StackId><StackName>s</StackName><StackStatus>DELETE_COMPLETE</StackStatus></member></Stacks></DescribeStacksResult></DescribeStacksResponse>"

// A composite stack can refuse a request, too.
func TestARefusedChangeOfACompositeStackReadsNoQueue(t *testing.T) {
	for name, test := range map[string]struct {
		change  url.Values
		allowed bool
	}{
		"a new web ACL in an update": {url.Values{"Action": {"UpdateStack"}, "StackName": {"t"}, "TemplateBody": {edgeTemplate}}, false},
		"an update":                  {url.Values{"Action": {"UpdateStack"}, "StackName": {"s"}, "UsePreviousTemplate": {"true"}}, false},
		"a deletion with a role":     {url.Values{"Action": {"DeleteStack"}, "StackName": {"s"}, "RoleARN": {"arn:aws:iam::000000000000:role/r"}}, false},
		"a deletion":                 {url.Values{"Action": {"DeleteStack"}, "StackName": {"s"}}, true},
	} {
		f := newFakeEmulator(t)
		deleted := false
		f.more = func(w http.ResponseWriter, _ *http.Request, operation string, _ url.Values, _ []byte) bool {
			switch {
			case operation == "DeleteStack":
				deleted = true
				fmt.Fprint(w, "<DeleteStackResponse/>")
			case operation == "DescribeStacks" && deleted:
				fmt.Fprint(w, deletedStack)
			default:
				return false
			}
			return true
		}
		f.template = testAsking
		routes := compositeRoutes(t, f, nil)
		routes.stacks.plans[testStack] = &routedPlan{region: "us-east-1", name: "s", id: testStack, created: "2026-01-01T00:00:00Z"}
		test.change.Set("Version", "2010-05-15")
		if w := operatorCall(t, routes, test.change); (w.Code == http.StatusOK) != test.allowed || routes.channel.reads() != test.allowed || (f.changes() == nil) == test.allowed {
			t.Errorf("%s: %d %s, changes %v, the queue is read: %v", name, w.Code, w.Body, f.changes(), routes.channel.reads())
		}
	}
}

// Tenka releases its own part of a composite stack only when the emulator can end
// the rest. A deletion that is refused for its queue leaves the stack usable.
func TestADeletionWithoutAQueueKeepsACompositeStack(t *testing.T) {
	config := map[string]any{"ResourceArn": "arn:aws:wafv2:us-east-1:000000000000:regional/webacl/a/00000000-0000-4000-8000-000000000001", "LogDestinationConfigs": []any{"arn:aws:logs:us-east-1:000000000000:log-group:aws-waf-logs-a"}}
	f := newFakeEmulator(t)
	f.template = testAsking
	subscribed, deleted := false, false
	f.more = func(w http.ResponseWriter, _ *http.Request, operation string, _ url.Values, _ []byte) bool {
		switch operation {
		case "ListSubscriptionsByTopic":
			if !subscribed {
				_, _ = io.WriteString(w, "<R><ListSubscriptionsByTopicResult><Subscriptions/></ListSubscriptionsByTopicResult></R>")
			}
			return !subscribed
		case "GetLoggingConfiguration":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"__type":"WAFNonexistentItemException"}`)
		case "DeleteStack":
			deleted = true
			_, _ = io.WriteString(w, "<DeleteStackResponse/>")
		case "DescribeStacks":
			if deleted {
				_, _ = io.WriteString(w, deletedStack)
			}
			return deleted
		default:
			return false
		}
		return true
	}
	routes := compositeRoutes(t, f, nil)
	routes.channel.patience = 50 * time.Millisecond
	plan := &routedPlan{region: "us-east-1", name: "s", id: testStack, created: "2026-01-01T00:00:00Z", owned: []map[string]any{config}}
	routes.stacks.plans[testStack] = plan
	if w := operatorCall(t, routes, changesOfStack()["DeleteStack"]); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "lists no subscription") || plan.failed || len(plan.owned) != 1 || f.called("GetLoggingConfiguration")+f.called("DeleteStack") != 0 {
		t.Errorf("%d %s, failed %v, calls %v", w.Code, w.Body, plan.failed, f.calls)
	}
	f.set(func() { subscribed = true })
	if w := operatorCall(t, routes, changesOfStack()["DeleteStack"]); w.Code != http.StatusOK || f.called("DeleteStack") != 1 || len(plan.owned)+len(routes.stacks.plans) != 0 {
		t.Errorf("%d %s, calls %v", w.Code, w.Body, f.calls)
	}
}

// The channel sees the template that the emulator gets, and decides before it.
func TestACompositeStackIsCreatedOnlyIfItsRequestsArrive(t *testing.T) {
	f := newFakeEmulator(t)
	routes := compositeRoutes(t, f, nil)
	var seen []byte
	var refusal error
	routes.stacks.poolMFA, routes.stacks.expect = true, func(_ context.Context, _ string, _ url.Values, template []byte) error {
		seen = template
		return refusal
	}
	create := cfnFields("CreateStack", "s")
	create.Set("TemplateBody", totpPoolStack)
	refusal = errors.New("no queue")
	if w := operatorCall(t, routes, create); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "no queue") || len(f.stack)+len(routes.stacks.plans) != 0 {
		t.Errorf("%d %s, calls %v", w.Code, w.Body, f.calls)
	}
	refusal, seen = nil, nil
	if operatorCall(t, routes, create); len(seen) == 0 || f.stack.Get("TemplateBody") != string(seen) || strings.Contains(string(seen), "MfaConfiguration") {
		t.Errorf("announced %q, sent %q", seen, f.stack.Get("TemplateBody"))
	}
}

// The owner would refuse these requests. Tenka must not choose one of their
// values, or store a copy for them, before that.
func TestProvisioningRefusesAmbiguousRequests(t *testing.T) {
	const location = "https://s3.us-east-1.amazonaws.com/templates/t.json"
	source := testTemplate(testRole)
	paths := map[string]func(f *fakeEmulator) (*ServiceRoutes, func(form url.Values) *httptest.ResponseRecorder){}
	for name, types := range map[string][]string{"every type": provision.Types, "no type": nil} {
		for kind, configure := range map[string]func(*testing.T, *fakeEmulator, []string) *ServiceRoutes{
			"ordinary": func(t *testing.T, f *fakeEmulator, types []string) *ServiceRoutes { return typedRoutes(t, f, types) }, "composite": compositeRoutes,
		} {
			paths["the operator, "+kind+", "+name] = func(f *fakeEmulator) (*ServiceRoutes, func(form url.Values) *httptest.ResponseRecorder) {
				routes := configure(t, f, types)
				return routes, func(form url.Values) *httptest.ResponseRecorder { return operatorCall(t, routes, form) }
			}
			paths["a role, "+kind+", "+name] = func(f *fakeEmulator) (*ServiceRoutes, func(form url.Values) *httptest.ResponseRecorder) {
				routes := configure(t, f, types)
				send := roleSender(t, routes)
				return routes, func(form url.Values) *httptest.ResponseRecorder {
					return send(t.Context(), "cloudformation", "", form.Encode())
				}
			}
		}
	}
	with := func(name string, values ...string) url.Values {
		form := createStack(source)
		if form[name] = values; values == nil {
			delete(form, name)
		}
		return form
	}
	for name, form := range map[string]url.Values{
		"two bodies": with("TemplateBody", source, "{}"), "two actions": with("Action", "DescribeStacks", "CreateStack"), "two stacks": with("StackName", "s", "t"),
		"two regions": with("NotificationARNs.member.1", "a", "b"), "a body and an object": with("TemplateURL", location), "a body and the earlier one": with("UsePreviousTemplate", "true"),
		"an object and the earlier one": {"Action": {"UpdateStack"}, "StackName": {"s"}, "TemplateURL": {location}, "UsePreviousTemplate": {"true"}}, "no stack": with("StackName"),
		"an update with two bodies": {"Action": {"UpdateStack"}, "StackName": {"s"}, "TemplateBody": {source, "{}"}}, "an update with two objects": {"Action": {"UpdateStack"}, "StackName": {"s"}, "TemplateURL": {location, location}},
		"an update with both": {"Action": {"UpdateStack"}, "StackName": {"s"}, "TemplateBody": {source}, "TemplateURL": {location}}, "a change set with both": {"Action": {"CreateChangeSet"}, "StackName": {"s"}, "ChangeSetName": {"c"}, "TemplateBody": {source}, "TemplateURL": {location}},
		"two deletions": {"Action": {"DeleteStack"}, "StackName": {"s", "t"}}, "a question and a deletion": {"Action": {"DescribeStacks", "DeleteStack"}, "StackName": {"s"}},
	} {
		if !form.Has("Version") {
			form.Set("Version", "2010-05-15")
		}
		for path, open := range paths {
			f := newFakeEmulator(t)
			f.objects["/templates/t.json"] = source
			routes, send := open(f)
			if w := send(form); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "ValidationError") || len(f.calls) != 0 || routes.channel.reads() {
				t.Errorf("%s from %s: %d %s, calls %v", name, path, w.Code, w.Body, f.calls)
			}
		}
	}
	for name, form := range map[string]url.Values{
		"the earlier template": {"Action": {"UpdateStack"}, "StackName": {"s"}, "UsePreviousTemplate": {"true"}},
		"no template":          {"Action": {"UpdateStack"}, "StackName": {"s"}, "UsePreviousTemplate": {"false"}},
	} {
		form.Set("Version", "2010-05-15")
		for path, open := range paths {
			f := newFakeEmulator(t)
			f.state = "UPDATE_COMPLETE"
			_, send := open(f)
			if w := send(form); w.Code != http.StatusOK || f.stack.Encode() != form.Encode() || f.called("GetTemplate") != 1 || f.called("GetPolicy") != 0 {
				t.Errorf("%s from %s: %d %s, sent %v", name, path, w.Code, w.Body, f.stack)
			}
		}
	}
	f := newFakeEmulator(t)
	if w := operatorCall(t, provisioningRoutes(t, f), with("UsePreviousTemplate", "false")); w.Code != http.StatusOK || f.called("CreatePolicy") != 1 {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

// Tenka would replace the section, so nobody would see that it is invalid.
func TestProvisioningRefusesMetadataThatIsNoObject(t *testing.T) {
	for _, source := range []string{
		strings.Replace(testTemplate(testRole), "{", `{"Metadata":[1],`, 1),
		strings.Replace(testTemplate(testRole), "{", `{"Metadata":"text",`, 1),
		"Metadata: [1]\nResources:\n  Role: {Type: AWS::IAM::Role, Properties: {ManagedPolicyArns: [" + testInsights + "]}}\n",
		"Metadata:\nResources:\n  Role: {Type: AWS::IAM::Role, Properties: {ManagedPolicyArns: [" + testInsights + "]}}\n",
	} {
		f := newFakeEmulator(t)
		if w := operatorCall(t, provisioningRoutes(t, f), createStack(source)); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "Metadata section") || len(f.calls) != 0 {
			t.Errorf("%s: %d %s, calls %v", source, w.Code, w.Body, f.calls)
		}
		// The owner validates the caller's own text.
		validate := url.Values{"Action": {"ValidateTemplate"}, "TemplateBody": {source}}
		f.more = func(_ http.ResponseWriter, _ *http.Request, operation string, form url.Values, _ []byte) bool {
			f.stack = form
			return operation == "ValidateTemplate"
		}
		if w := operatorCall(t, provisioningRoutes(t, f), validate); w.Code != http.StatusOK || f.stack.Encode() != validate.Encode() {
			t.Errorf("%s: %d %v", source, w.Code, f.stack)
		}
	}
}

// A client sees the framing of the emulator if Tenka changes nothing, and gets
// an answer that took longer than the server gives other requests.
func TestAnUnchangedTemplateKeepsItsLength(t *testing.T) {
	for name, types := range map[string][]string{"every type": provision.Types, "no type": nil} {
		f := newFakeEmulator(t)
		source := testTemplate(testRole)
		operatorCall(t, provisioningRoutes(t, f), createStack(source))
		prepared := f.stack.Get("TemplateBody")
		f.set(func() {
			f.more = func(w http.ResponseWriter, _ *http.Request, operation string, _ url.Values, _ []byte) bool {
				if operation != "GetTemplate" {
					return false
				}
				time.Sleep(300 * time.Millisecond)
				body := "<R><GetTemplateResult><TemplateBody>" + xmlText(f.template) + "</TemplateBody></GetTemplateResult></R>"
				w.Header().Set("Content-Length", fmt.Sprint(len(body)))
				_, _ = io.WriteString(w, body)
				return true
			}
		})
		routes := typedRoutes(t, f, types)
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			routes.Forward(w, operatorRequest(t.Context(), "cloudformation", "", "Action=GetTemplate&StackName=s"))
		}))
		server.Config.WriteTimeout = 100 * time.Millisecond
		server.Start()
		for template, original := range map[string]string{testTemplate(`"T":{"Type":"AWS::SNS::Topic","Metadata":"` + strings.Repeat("x", 8<<10) + `"}`): "", prepared: source} {
			f.template = template
			response, err := http.Get(server.URL)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			body, err := io.ReadAll(response.Body)
			response.Body.Close()
			if original == "" {
				if original = template; response.ContentLength != int64(len(body)) || len(response.TransferEncoding) != 0 {
					t.Errorf("%s: length %d of %d bytes, %v", name, response.ContentLength, len(body), response.TransferEncoding)
				}
			}
			if err != nil || !strings.Contains(string(body), "<TemplateBody>"+xmlText(original)+"</TemplateBody>") {
				t.Errorf("%s: %v %.200s", name, err, body)
			}
		}
		server.Close()
	}
}

// changesOfStack are the calls that can cause a request of a stack that exists.
// They bring no template of their own.
func changesOfStack() map[string]url.Values {
	forms := map[string]url.Values{}
	for _, action := range []string{"DeleteStack", "RollbackStack", "CancelUpdateStack", "ContinueUpdateRollback"} {
		forms[action] = url.Values{"Action": {action}, "Version": {"2010-05-15"}, "StackName": {"s"}}
	}
	forms["UpdateStack"] = url.Values{"Action": {"UpdateStack"}, "Version": {"2010-05-15"}, "StackName": {"s"}, "UsePreviousTemplate": {"true"}}
	forms["ExecuteChangeSet"] = url.Values{"Action": {"ExecuteChangeSet"}, "Version": {"2010-05-15"}, "StackName": {"s"}, "ChangeSetName": {"c"}}
	return forms
}

// The change of a stack at rest that asks nothing of Tenka makes no queue, also if
// nobody can say what its template is.
func TestOrdinaryStacksNeedNoQueue(t *testing.T) {
	plain := testTemplate(`"T":{"Type":"AWS::SNS::Topic"}`)
	forms := changesOfStack()
	forms["CreateStack"], forms["UpdateStack with a template"] = createStack(plain), updateStack(plain)
	for _, types := range [][]string{provision.Types, nil} {
		for _, present := range []string{
			"", plain, `{"Resources":{},"Resources":{}}`, "Resources:\n  T: &topic\n    Type: AWS::SNS::Topic\n",
			testTemplate(`"C":{"Type":"Custom::Own","Properties":{"ServiceToken":"` + testTopic + `-other"}}`),
			testTemplate(`"C":{"Type":"Custom::Own","Properties":{"ServiceToken":"arn:aws:sns:us-east-1:000000000000:own-tenka-provision"}}`),
			testTemplate(`"C":{"Type":"Custom::Own","Properties":{"ServiceToken":"arn:aws:lambda:us-east-1:000000000000:function:tenka-provision"}}`),
		} {
			for name, form := range forms {
				f := newFakeEmulator(t)
				f.template, f.queues, f.state = present, f.queues[:1], []string{"CREATE_COMPLETE", "UPDATE_COMPLETE", "UPDATE_ROLLBACK_COMPLETE", "REVIEW_IN_PROGRESS"}[len(present)%4]
				w := operatorCall(t, typedRoutes(t, f, types), form)
				allowed := []string{"EmulatorOperator " + form.Get("Action"), "EmulatorOperator GetTemplate", "EmulatorOperator DescribeStacks"}
				if w.Code != http.StatusOK || f.called(form.Get("Action")) != 1 || slices.ContainsFunc(f.calls, func(call string) bool { return !slices.Contains(allowed, call) }) {
					t.Errorf("%s of %q: %d %s, calls %v", name, present, w.Code, w.Body, f.calls)
				}
				if name == "DeleteStack" && f.called("GetTemplate") != 1 {
					t.Errorf("read the template %d times", f.called("GetTemplate"))
				}
			}
		}
	}
}

// A stack waits for the answer to each of its requests. So a call that can cause
// one is sent only after the topic serves the queue again. Otherwise it is
// refused, although the stack could perhaps do without this request.
func TestAChangeIsSentOnlyIfItsRequestsArrive(t *testing.T) {
	const change = "arn:aws:cloudformation:us-east-1:000000000000:changeSet/c/1"
	plain := testTemplate(`"T":{"Type":"AWS::SNS::Topic"}`)
	type call struct {
		form             url.Values
		state            string
		present, brought string // the templates of the stack and of its change set
	}
	const rest = "UPDATE_COMPLETE"
	calls := map[string]call{"a change set that ends the last one": {changesOfStack()["ExecuteChangeSet"], rest, testAsking, plain}, "a template without the last one": {updateStack(plain), rest, testAsking, ""}}
	for action, form := range changesOfStack() {
		calls[action] = call{form, rest, testAsking, ""}
		// A resource can have left the template. So this also refuses the change of a
		// stack that never asked Tenka for something.
		calls[action+" after a failed rollback"] = call{form, "UPDATE_ROLLBACK_FAILED", plain, plain}
	}
	for _, state := range []string{"UPDATE_COMPLETE_CLEANUP_IN_PROGRESS", "UPDATE_IN_PROGRESS", "DELETE_FAILED"} {
		calls["DeleteStack in "+state] = call{changesOfStack()["DeleteStack"], state, plain, ""}
	}
	calls["ExecuteChangeSet"] = call{changesOfStack()["ExecuteChangeSet"], rest, plain, testAsking}
	calls["a new stack"] = call{changesOfStack()["ExecuteChangeSet"], "REVIEW_IN_PROGRESS", "", testAsking}
	calls["a change set by its ARN"] = call{url.Values{"Action": {"ExecuteChangeSet"}, "ChangeSetName": {change}}, rest, plain, testAsking}
	calls["the ARN of a change set that ends the last one"] = call{url.Values{"Action": {"ExecuteChangeSet"}, "ChangeSetName": {change}}, rest, testAsking, plain}
	calls["the ARN of a change set after a failure"] = call{url.Values{"Action": {"ExecuteChangeSet"}, "ChangeSetName": {change}}, "UPDATE_FAILED", plain, plain}
	for name, call := range calls {
		for variant := range 16 {
			restarted, restored, role, types := variant&1 != 0, variant&2 != 0, variant&4 != 0, provision.Types
			if variant&8 != 0 {
				types = nil // A later policy gives nothing to Tenka.
			}
			f := newFakeEmulator(t)
			routes := typedRoutes(t, f, types)
			if !restarted {
				if err := routes.channel.open(t.Context(), "us-east-1"); err != nil {
					t.Fatal(err)
				}
			}
			if !restored {
				routes.channel.patience = 50 * time.Millisecond
			}
			action, subscribed, sent := call.form.Get("Action"), false, 0
			f.set(func() {
				f.template, f.state = call.present, call.state
				f.queues = f.queues[:1] // Somebody has deleted the queue.
				f.more = func(w http.ResponseWriter, _ *http.Request, operation string, form url.Values, _ []byte) bool {
					switch operation {
					case "GetTemplate":
						template := call.present
						if form.Get("ChangeSetName") != "" {
							template = call.brought
						}
						if stack := form.Get("StackName"); stack != "s" && stack != testStack {
							t.Errorf("%s: asked for the template of %q", name, stack)
						}
						if template == "" {
							return false
						}
						fmt.Fprintf(w, "<R><GetTemplateResult><TemplateBody>%s</TemplateBody></GetTemplateResult></R>", xmlText(template))
						return true
					case "DescribeChangeSet":
						if form.Has("StackName") || form.Get("ChangeSetName") != change {
							t.Errorf("%s: asked for %v", name, form)
						}
						fmt.Fprintf(w, "<R><DescribeChangeSetResult><StackId>%s</StackId></DescribeChangeSetResult></R>", testStack)
						return true
					case "Subscribe":
						subscribed = restored
					case "ListSubscriptionsByTopic":
						if !subscribed {
							_, _ = io.WriteString(w, "<R><ListSubscriptionsByTopicResult><Subscriptions/></ListSubscriptionsByTopicResult></R>")
						}
						return !subscribed
					case action:
						if sent++; !subscribed {
							t.Errorf("%s was sent before the queue had its subscription", name)
						}
					}
					return false
				}
			})
			send := func() *httptest.ResponseRecorder { return operatorCall(t, routes, call.form) }
			if role {
				caller := roleSender(t, routes)
				send = func() *httptest.ResponseRecorder {
					return caller(t.Context(), "cloudformation", "", call.form.Encode())
				}
			}
			w := send()
			if restored && (w.Code != http.StatusOK || sent != 1) || !restored && (w.Code != http.StatusBadRequest || sent != 0 || !strings.Contains(w.Body.String(), "subscription")) {
				t.Errorf("%s, restarted %v, restored %v, a role %v, types %v: %d %s, sent %d times", name, restarted, restored, role, types, w.Code, w.Body, sent)
			}
		}
	}
}

// A template that Tenka prepared can come back in another request, also after a
// later policy gives nothing to Tenka. The stack then asks this simulator.
func TestASavedTemplateIsSentOnlyIfItsRequestsArrive(t *testing.T) {
	const object, location = "/templates/saved.json", "https://s3.us-east-1.amazonaws.com/templates/saved.json"
	plain := testTemplate(`"T":{"Type":"AWS::SNS::Topic"}`)
	computed := strings.Replace(testAsking, `"`+testTopic+`"`, `{"Fn::Sub":"arn:aws:sns:${AWS::Region}:000000000000:tenka-provision"}`, 1)
	unread := "%YAML 1.2\n---\n" + testAsking
	for _, action := range []string{"CreateStack", "UpdateStack"} {
		for _, saved := range []string{testAsking, computed, unread, plain} {
			for _, byURL := range []bool{false, true} {
				for _, role := range []bool{false, true} {
					for _, present := range []string{plain, ""} {
						f := newFakeEmulator(t)
						f.state, f.template, f.objects[object] = "UPDATE_COMPLETE", present, saved
						routes := typedRoutes(t, f, nil)
						form := url.Values{"Action": {action}, "Version": {"2010-05-15"}, "StackName": {"s"}, "TemplateBody": {saved}}
						if byURL {
							form.Del("TemplateBody")
							form.Set("TemplateURL", location)
						}
						send, reader := func() *httptest.ResponseRecorder { return operatorCall(t, routes, form) }, "EmulatorOperator"
						if role {
							caller := roleSender(t, routes)
							send, reader = func() *httptest.ResponseRecorder {
								return caller(t.Context(), "cloudformation", "", form.Encode())
							}, "ExampleRole01"
						}
						w := send()
						name := fmt.Sprintf("%s of %s, by URL %v, a role %v, present %v", action, saved, byURL, role, present != "")
						if opened := f.called("CreateQueue") == 1; w.Code != http.StatusOK || opened != (saved != plain) || f.called(action) != 1 {
							t.Errorf("%s: %d %s, calls %v", name, w.Code, w.Body, f.calls)
						}
						if read := f.called(reader + " GET " + object); byURL && read == 0 || read != f.called("GET "+object) {
							t.Errorf("%s: read by somebody else, calls %v", name, f.calls)
						}
						if !byURL {
							continue
						}
						// Without the template, nobody knows whether a request comes.
						f.set(func() { delete(f.objects, object) })
						if w := send(); w.Code != http.StatusBadRequest || f.called(action) != 1 {
							t.Errorf("%s, without its object: %d %s, calls %v", name, w.Code, w.Body, f.calls)
						}
					}
				}
			}
		}
	}
}

// Somebody can replace the object at any time. Every decision about a request must
// be about the same text.
func TestATemplateObjectIsReadOncePerRequest(t *testing.T) {
	f := newFakeEmulator(t)
	if w := operatorCall(t, provisioningRoutes(t, f), createStack(testTemplate(testPool))); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	managed := f.stack.Get("TemplateBody")
	for _, action := range []string{"CreateStack", "UpdateStack", "CreateChangeSet"} {
		for name, types := range map[string][]string{"every type": provision.Types, "another type": {"AWS::IAM::Role"}, "no type": nil} {
			for _, role := range []bool{false, true} {
				f := newFakeEmulator(t)
				f.template, f.state, f.objects["/templates/t.json"] = managed, "UPDATE_COMPLETE", testTemplate(`"Pool":{"Type":"AWS::Cognito::UserPool","Properties":{"MfaConfiguration":"OFF"}}`)
				routes := typedRoutes(t, f, types)
				form := url.Values{"Action": {action}, "Version": {"2010-05-15"}, "StackName": {"s"}, "TemplateURL": {"https://s3.us-east-1.amazonaws.com/templates/t.json"}}
				if action == "CreateChangeSet" {
					form.Set("ChangeSetName", "c")
				}
				send := func() *httptest.ResponseRecorder { return operatorCall(t, routes, form) }
				if role {
					caller := roleSender(t, routes)
					send = func() *httptest.ResponseRecorder { return caller(t.Context(), "cloudformation", "", form.Encode()) }
				}
				if w := send(); w.Code != http.StatusOK || f.called("GET /templates/t.json") != 1 {
					t.Errorf("%s, %s, a role %v: %d %s, calls %v", action, name, role, w.Code, w.Body, f.calls)
				}
			}
		}
	}
}

// Without the status and the templates, nobody knows whether a request comes.
func TestAChangeOfAnUnreadableStackIsRefused(t *testing.T) {
	const change = "arn:aws:cloudformation:us-east-1:000000000000:changeSet/c/1"
	missing := func(text string) string {
		return "<ErrorResponse><Error><Code>ChangeSetNotFound</Code><Message>ChangeSet [" + text + "] does not exist</Message></Error></ErrorResponse>"
	}
	execute := changesOfStack()["ExecuteChangeSet"]
	byARN := url.Values{"Action": {"ExecuteChangeSet"}, "ChangeSetName": {change}}
	for name, test := range map[string]struct {
		form      url.Values
		operation string
		changeSet bool // only the question about the change set gets this answer
		status    int
		body      string
		sent      bool
	}{
		"no answer about a deleted stack": {changesOfStack()["DeleteStack"], "GetTemplate", false, 503, "", false}, "half a template": {changesOfStack()["DeleteStack"], "GetTemplate", false, 200, "<R><GetTemplateResult><TemplateBody>{</TemplateBody></GetTemplateResult></R>", false},
		"no answer about a change set": {execute, "GetTemplate", true, 503, "", false}, "no such change set": {execute, "GetTemplate", true, 404, missing("c"), true}, "another change set": {execute, "GetTemplate", true, 404, missing("d"), false},
		"no owner of a change set": {byARN, "DescribeChangeSet", false, 503, "", false}, "an empty owner": {byARN, "DescribeChangeSet", false, 200, "<R/>", false}, "no such ARN": {byARN, "DescribeChangeSet", false, 404, missing(change), true},
		"no answer about the status": {changesOfStack()["ContinueUpdateRollback"], "DescribeStacks", false, 503, "", false}, "no status": {changesOfStack()["DeleteStack"], "DescribeStacks", false, 200, "<R/>", false},
		"no such stack": {changesOfStack()["ContinueUpdateRollback"], "DescribeStacks", false, 400, "<ErrorResponse><Error><Code>ValidationError</Code><Message>Stack with id s does not exist</Message></Error></ErrorResponse>", true},
	} {
		f := newFakeEmulator(t)
		f.state = "UPDATE_COMPLETE"
		f.more = func(w http.ResponseWriter, _ *http.Request, operation string, form url.Values, _ []byte) bool {
			if operation != test.operation || test.changeSet && !form.Has("ChangeSetName") {
				return false
			}
			w.WriteHeader(test.status)
			_, _ = io.WriteString(w, test.body)
			return true
		}
		w := operatorCall(t, provisioningRoutes(t, f), test.form)
		if (w.Code == http.StatusOK) != test.sent || (f.called(test.form.Get("Action")) == 1) != test.sent || f.called("CreateTopic")+f.called("CreateQueue") != 0 {
			t.Errorf("%s: %d %s, calls %v", name, w.Code, w.Body, f.calls)
		}
	}
	// The emulator processes no template with a macro that it does not know. Such
	// a stack must still end.
	f := newFakeEmulator(t)
	f.more = func(w http.ResponseWriter, _ *http.Request, operation string, form url.Values, _ []byte) bool {
		if operation != "GetTemplate" || form.Get("TemplateStage") == "Original" {
			return false
		}
		w.WriteHeader(http.StatusNotImplemented)
		return true
	}
	f.template = `{"Transform":"Other","Resources":{}}`
	if w := operatorCall(t, provisioningRoutes(t, f), changesOfStack()["DeleteStack"]); w.Code != http.StatusOK || f.called("DeleteStack") != 1 {
		t.Errorf("%d %s, calls %v", w.Code, w.Body, f.calls)
	}
}

// Tenka can refuse a template after it has prepared it, or not store the result.
// Nothing of the queue has changed then. A change set asks for nothing before
// somebody executes it.
func TestAPreparationAloneTouchesNoQueue(t *testing.T) {
	large := func(size int) string {
		return testTemplate(testPool, `"Pad":{"Type":"AWS::SSM::Parameter","Properties":{"Type":"String","Value":"`+strings.Repeat("x", size)+`"}}`)
	}
	remote := url.Values{"Action": {"CreateStack"}, "StackName": {"s"}, "TemplateURL": {"https://s3.us-east-1.amazonaws.com/templates/t.json"}}
	small := large(1)
	for name, test := range map[string]struct {
		form   url.Values
		object string
		reason string
	}{
		"a result over the limit of a body":    {createStack(large(50500)), "", "exceeds 51200 bytes"},
		"a result over the limit of an object": {remote, large(1<<20 - 300), "the prepared template exceeds"},
		"a result that nobody can store":       {remote, small, "Cannot store the prepared template"},
		"a change set":                         {url.Values{"Action": {"CreateChangeSet"}, "StackName": {"s"}, "ChangeSetName": {"c"}, "TemplateBody": {small}}, "", ""},
	} {
		f := newFakeEmulator(t)
		f.objects["/templates/t.json"] = test.object
		f.more = func(w http.ResponseWriter, r *http.Request, _ string, _ url.Values, _ []byte) bool {
			if r.Method == http.MethodPut {
				w.WriteHeader(http.StatusForbidden)
			}
			return r.Method == http.MethodPut
		}
		routes := provisioningRoutes(t, f)
		w := operatorCall(t, routes, test.form)
		if (w.Code == http.StatusOK) != (test.reason == "") || !strings.Contains(w.Body.String(), test.reason) || (f.stack == nil) != (test.reason != "") {
			t.Errorf("%s: %d %.300s", name, w.Code, w.Body)
		}
		if f.called("CreateTopic")+f.called("CreateQueue")+f.called("SetQueueAttributes")+f.called("GetQueueUrl") != 0 || routes.channel.reads() {
			t.Errorf("%s: calls %v", name, f.calls)
		}
	}
}

// Each call checks the queue, but all of them share the reader of the region.
func TestARegionHasOneReader(t *testing.T) {
	f := newFakeEmulator(t)
	reading, most := 0, 0
	f.more = func(w http.ResponseWriter, _ *http.Request, operation string, _ url.Values, _ []byte) bool {
		if operation != "ReceiveMessage" {
			return false
		}
		reading++
		most = max(most, reading)
		f.mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		f.mu.Lock()
		reading--
		_, _ = io.WriteString(w, "{}")
		return true
	}
	routes := provisioningRoutes(t, f)
	opened := make(chan error, 4)
	for range cap(opened) {
		go func() { opened <- routes.channel.open(t.Context(), "us-east-1") }()
	}
	for range cap(opened) {
		if err := soon(t, "an open queue", opened); err != nil {
			t.Fatal(err)
		}
	}
	f.until(t, 5*time.Second, "some polls", func() bool { return f.polls > 5 })
	routes.Close()
	if most != 1 {
		t.Errorf("%d readers at the same time", most)
	}
}

// soon returns the next value of a channel. A test ends here if there is none.
func soon[T any](t *testing.T, what string, values <-chan T) (value T) {
	t.Helper()
	select {
	case value = <-values:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: nothing after five seconds", what)
	}
	return value
}

// A client asks many times. One look for the queue of its region is enough.
func TestQuestionsAboutStacksLookForTheQueueOnce(t *testing.T) {
	f := newFakeEmulator(t)
	f.queues = f.queues[:1]
	routes := provisioningRoutes(t, f)
	settled := func() {
		t.Helper()
		done := make(chan struct{})
		go func() {
			defer close(done)
			routes.channel.workers.Wait()
		}()
		soon(t, "the end of the look for a queue", done)
	}
	for range 3 {
		for _, action := range []string{"DescribeStacks", "DescribeStackEvents"} {
			if w := operatorCall(t, routes, url.Values{"Action": {action}, "StackName": {"s"}}); w.Code != http.StatusOK {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
		}
		settled()
	}
	if looks := f.called("GetQueueUrl"); looks != 1 || f.called("CreateQueue") != 0 {
		t.Errorf("looked %d times, calls %v", looks, f.calls)
	}
	_ = routes.channel.expect(t.Context(), "eu-west-1", url.Values{"Action": {"DescribeStacks"}}, nil)
	settled()
	if looks := f.called("GetQueueUrl"); looks != 2 {
		t.Errorf("looked %d times", looks)
	}
	// The question can be about all stacks, with a composite one among them.
	f = newFakeEmulator(t)
	routes = compositeRoutes(t, f, nil)
	routes.stacks.plans[testStack] = &routedPlan{region: "us-east-1", name: "s", id: testStack, created: "2026-01-01T00:00:00Z"}
	operatorCall(t, routes, url.Values{"Action": {"DescribeStacks"}, "Version": {"2010-05-15"}})
	f.until(t, 5*time.Second, "the look", func() bool { return slices.Contains(f.calls, "EmulatorOperator GetQueueUrl") })
}

// A stack keeps its original template under every later policy and spelling.
func TestEveryPolicyReturnsTheOriginalTemplate(t *testing.T) {
	f := newFakeEmulator(t)
	source := testTemplate(testRole)
	if w := operatorCall(t, provisioningRoutes(t, f), createStack(source)); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	f.template = f.stack.Get("TemplateBody")
	routes := typedRoutes(t, f, nil)
	for _, body := range []string{"Action=GetTemplate&StackName=s", "Action=Get%54emplate&StackName=s"} {
		r := httptest.NewRequest(http.MethodPost, "https://127.0.0.1/", strings.NewReader(body))
		r.URL = &url.URL{Path: "/"}
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("X-Amz-Date", time.Now().UTC().Format("20060102T150405Z"))
		signature := sdkSignature{key: "TCSIMOPERATOR", service: "cloudformation", region: "us-east-1", date: time.Now().UTC().Format("20060102"), headers: "content-type;host;x-amz-date"}
		signature.scope = signature.date + "/us-east-1/cloudformation/aws4_request"
		w := httptest.NewRecorder()
		if !routes.Forward(w, r.WithContext(context.WithValue(r.Context(), routedSignatureKey{}, signature))) || !strings.Contains(w.Body.String(), "<TemplateBody>"+xmlText(source)+"</TemplateBody>") {
			t.Errorf("%s: %d %s", body, w.Code, w.Body)
		}
	}
}

func TestProvisioningKeepsTheCallersRole(t *testing.T) {
	const key, secret, token = "ExampleRole01", "synthetic-role-secret", "synthetic-only-session"
	const other, otherSecret, otherToken = "DeniedRole01", "synthetic-denied-secret", "synthetic-denied-session"
	const location = "https://s3.us-east-1.amazonaws.com/templates/app/t.json"
	f := newFakeEmulator(t)
	f.secrets[key], f.secrets[other] = secret, otherSecret
	f.objects["/templates/app/t.json"] = testTemplate(testRole)
	routes := provisioningRoutes(t, f)
	grantRole(t, routes, signer{key, secret, token}, time.Now().Add(time.Hour))
	grantRole(t, routes, signer{other, otherSecret, otherToken}, time.Now().Add(time.Hour))
	age := time.Duration(0)
	sent := "" // the last signature of a role
	send := func(as signer, form url.Values) *httptest.ResponseRecorder {
		r := roleRequest(t.Context(), as, "cloudformation", "", form.Encode(), time.Now().Add(-age))
		sent = r.Header.Get("Authorization")
		w := httptest.NewRecorder()
		if !routes.ForwardEmulatorRole(w, r) {
			t.Fatal("the role request was not delegated")
		}
		return w
	}
	form := url.Values{"Action": {"CreateChangeSet"}, "StackName": {"s"}, "ChangeSetName": {"c"}, "TemplateURL": {location}}
	for _, ambiguous := range []url.Values{{"TemplateURL": {location, location}}, {"TemplateBody": {"{}"}}, {"UsePreviousTemplate": {"true"}}} {
		merged := maps.Clone(form)
		maps.Copy(merged, ambiguous)
		if w := send(signer{key, secret, token}, merged); w.Code != http.StatusBadRequest || len(f.calls) != 0 {
			t.Fatalf("an ambiguous request was prepared: %d %s %v", w.Code, w.Body, f.calls)
		}
	}
	if w := send(signer{key, "another secret", token}, form); w.Code != http.StatusForbidden || len(f.calls) != 0 {
		t.Fatalf("a wrong signature reached the emulator: %d %v", w.Code, f.calls)
	}
	for _, age = range []time.Duration{6 * time.Minute, -6 * time.Minute} {
		if w := send(signer{key, secret, token}, form); w.Code != http.StatusForbidden || len(f.calls) != 0 {
			t.Fatalf("a signature %v old was accepted: %d %v", age, w.Code, f.calls)
		}
	}
	age = 0
	if w := send(signer{other, otherSecret, otherToken}, form); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "Access Denied") || f.called("CreateChangeSet") != 0 || f.signed[other] != 1 {
		t.Fatalf("a template the role cannot read was used: %d %s", w.Code, w.Body)
	}
	if w := send(signer{key, secret, token}, form); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if f.called(key+" CreateChangeSet") != 1 || f.called(key+" GET /templates/app/t.json") != 1 || f.signed[key] != 2 {
		t.Errorf("the role's identity was not kept: %v", f.calls)
	}
	prepared := strings.TrimPrefix(f.stack.Get("TemplateURL"), "https://s3.us-east-1.amazonaws.com")
	if !strings.HasPrefix(prepared, "/templates/app/t.json.tenka-") || !strings.Contains(f.objects[prepared], testCopy) || f.called("EmulatorOperator PUT "+prepared) != 1 {
		t.Errorf("prepared template %q: %s", prepared, f.objects[prepared])
	}
	f.status = map[string]int{"PUT " + prepared: 403}
	if w := send(signer{key, secret, token}, form); !strings.Contains(w.Body.String(), "Cannot store the prepared template") {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	// An unchanged request keeps the role's own signature.
	if w := send(signer{key, secret, token}, url.Values{"Action": {"DescribeStacks"}}); w.Code != http.StatusOK || f.called(key+" DescribeStacks") != 1 {
		t.Errorf("%d %v", w.Code, f.calls)
	}
	plain := url.Values{"Action": {"CreateStack"}, "StackName": {"s"}, "TemplateBody": {testTemplate(`"T":{"Type":"AWS::SNS::Topic"}`)}}
	if w := send(signer{key, secret, token}, plain); w.Code != http.StatusOK || f.stack.Encode() != plain.Encode() || f.received != sent {
		t.Errorf("%d, received %s, sent %s", w.Code, f.received, sent)
	}
	f.template = strings.Repeat("x", 8<<10)
	f.set(func() {
		f.more = func(w http.ResponseWriter, _ *http.Request, operation string, _ url.Values, _ []byte) bool {
			if operation == "GetTemplate" {
				w.Header().Set("Content-Length", fmt.Sprint(len(f.template)))
				_, _ = io.WriteString(w, f.template)
			}
			return operation == "GetTemplate"
		}
	})
	if w := send(signer{key, secret, token}, url.Values{"Action": {"GetTemplate"}, "StackName": {"s"}}); w.Body.String() != f.template || w.Header().Get("Content-Length") != fmt.Sprint(len(f.template)) {
		t.Errorf("an unchanged template of %d bytes has the length %q", w.Body.Len(), w.Header().Get("Content-Length"))
	}
}

func signLikeSDK(r *http.Request, as signer, s sdkSignature, body []byte) {
	payload := sha256.Sum256(body)
	query := strings.ReplaceAll(r.URL.Query().Encode(), "+", "%20")
	path := r.URL.EscapedPath()
	if s.service != "s3" {
		path = strings.ReplaceAll(path, "%", "%25")
	}
	mac := signatureMAC(s, as.secret, r.Header.Get("X-Amz-Date"), r.Method, path, query, signedHeaderBlock(r, strings.Split(s.headers, ";")), hex.EncodeToString(payload[:]))
	r.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%x", as.key, s.scope, s.headers, mac))
}

// The routes decide it. A policy that gives types to Tenka is not needed.
func TestRoleKeysAreKeptIfTheEmulatorOwnsCloudFormation(t *testing.T) {
	as := signer{"ExampleRole01", "synthetic-role-secret", "synthetic-only-session"}
	for name, kept := range map[string]bool{
		"": false, "cloudformation=tenka": false, "cloudformation=aws-emulator": true,
		"cloudformation=aws-emulator wafv2=aws-emulator logs=aws-emulator cloudformation.resources=tenka": true,
	} {
		routes, err := assignRoutes(append(strings.Fields(name), "sts=aws-emulator", "iam=aws-emulator", "sts.assumed-roles=aws-emulator"))
		if err != nil {
			t.Fatal(err)
		}
		f := newFakeEmulator(t)
		routes.emulator = &localEmulator{host: f.server.Listener.Addr().String(), transport: f.server.Client().Transport.(*http.Transport).Clone()}
		if err := routes.ConfigureProvisioning(nil, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(routes.Close)
		grantRole(t, routes, as, time.Now().Add(time.Hour))
		if got, live := routes.roles.find(as.key, as.token, time.Now()); !live || (got.signer == as) != kept || got.secret != "" && !kept {
			t.Errorf("%s: %+v, live %v", name, got.signer, live)
		}
		// With the key, Tenka checks the signature of a stack request itself.
		service, body := "iam", "Action=GetUser&Version=2010-05-08"
		if kept {
			service, body = "cloudformation", "Action=DescribeStacks&Version=2010-05-15&StackName=s"
		}
		forged := as
		forged.secret = "another secret"
		w := httptest.NewRecorder()
		if !routes.ForwardEmulatorRole(w, roleRequest(t.Context(), forged, service, "", body, time.Now())) || (len(f.calls) == 0) != kept || (w.Code == http.StatusForbidden) != kept {
			t.Errorf("%s: %d %s, calls %v", name, w.Code, w.Body, f.calls)
		}
	}
}

func TestARoleKeyEndsWithItsGrant(t *testing.T) {
	const key, token = "ExampleRole01", "synthetic-session"
	now := time.Now()
	grant := fmt.Appendf(nil, "<AssumeRoleResponse><AssumeRoleResult><Credentials><AccessKeyId>%s</AccessKeyId><SecretAccessKey>s</SecretAccessKey><SessionToken>%s</SessionToken><Expiration>%s</Expiration></Credentials></AssumeRoleResult></AssumeRoleResponse>", key, token, now.Add(200*time.Millisecond).UTC().Format(time.RFC3339Nano))
	secret := func(g *emulatorRoleGrants, token string, at time.Time) string {
		found, live := g.find(key, token, at)
		if live != at.Before(found.until) || live && (found.key != key || found.token != token) || !live && found != (roleGrant{}) {
			t.Errorf("%+v, live %v", found, live)
		}
		return found.secret
	}
	grants := &emulatorRoleGrants{}
	if !grants.remember(nil, grant, false, now) || secret(grants, token, now) != "" {
		t.Error("a signing key was kept without provisioning")
	}
	grants = &emulatorRoleGrants{keep: true}
	if !grants.remember(nil, grant, false, now) || secret(grants, token, now) != "s" || secret(grants, "other-session", now) != "" || secret(grants, token, now.Add(200*time.Millisecond)) != "" {
		t.Error("the signing key does not belong to its grant")
	}
	// Without one key, every request for a stack would fail later.
	for name, secrets := range map[string]string{"none": "", "an empty one": "<SecretAccessKey></SecretAccessKey>", "two": "<SecretAccessKey>s</SecretAccessKey><SecretAccessKey>s</SecretAccessKey>"} {
		routes := provisioningRoutes(t, newFakeEmulator(t))
		routes.emulator.transport.CloseIdleConnections()
		body := bytes.Replace(grant, []byte("<SecretAccessKey>s</SecretAccessKey>"), []byte(secrets), 1)
		body = bytes.Replace(body, []byte(now.Add(200*time.Millisecond).UTC().Format(time.RFC3339Nano)), []byte(now.Add(time.Hour).UTC().Format(time.RFC3339Nano)), 1)
		issuer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) }))
		routes.emulator.host, routes.emulator.transport = issuer.Listener.Addr().String(), issuer.Client().Transport.(*http.Transport)
		w := httptest.NewRecorder()
		if !routes.Forward(w, operatorRequest(t.Context(), "sts", "", "Action=AssumeRole&Version=2011-06-15")) || w.Code != http.StatusBadGateway || len(routes.roles.grants) != 0 {
			t.Errorf("%s: HTTP %d %s, %d grants", name, w.Code, w.Body, len(routes.roles.grants))
		}
		if unused := (&emulatorRoleGrants{}); !unused.remember(nil, body, false, now) {
			t.Errorf("%s: refused although Tenka needs no key", name)
		}
		issuer.Close()
	}
	kept := func() int { grants.mu.Lock(); defer grants.mu.Unlock(); return len(grants.grants) }
	for deadline := now.Add(5 * time.Second); kept() != 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("an expired signing key was kept")
		}
	}
	// The end of the first grant leaves a later one of the same session alone.
	until := func(end time.Time) []byte { return []byte(end.UTC().Format(time.RFC3339Nano)) }
	first := until(now.Add(200 * time.Millisecond))
	now = time.Now()
	grant, later := bytes.Replace(grant, first, until(now.Add(200*time.Millisecond)), 1), bytes.Replace(grant, first, until(now.Add(time.Hour)), 1)
	grants = &emulatorRoleGrants{keep: true}
	if !grants.remember(nil, grant, false, now) || !grants.remember(nil, later, false, now.Add(300*time.Millisecond)) {
		t.Fatal("grant refused")
	}
	time.Sleep(time.Until(now.Add(400 * time.Millisecond)))
	if secret(grants, token, time.Now()) != "s" {
		t.Error("the end of an earlier grant removed the key of a later one")
	}
}

// sealed is a request from a template that the simulator prepared.
func sealed(request map[string]any) map[string]any {
	properties, ok := request["ResourceProperties"].(map[string]any)
	if !ok || properties["TenkaSeal"] != nil {
		return request
	}
	request, properties = maps.Clone(request), maps.Clone(properties)
	properties["TenkaSeal"] = provision.RequestSeal("operator-secret", fmt.Sprint(request["StackId"]), fmt.Sprint(request["ResourceType"]), fmt.Sprint(request["LogicalResourceId"]))
	request["ResourceProperties"] = properties
	return request
}

func TestProvisionChannelAnswersOnlyTheEmulator(t *testing.T) {
	f := newFakeEmulator(t)
	routes := provisioningRoutes(t, f)
	channel := routes.provisioner.channel
	channel.patience, channel.deadline = 100*time.Millisecond, time.Second
	const asking = "<ResourceType>Custom::TenkaUserPoolMfa</ResourceType><ResourceStatus>CREATE_IN_PROGRESS</ResourceStatus>"
	f.resources = map[string]string{"Pool": listed("AWS::Cognito::UserPool", "CREATE_COMPLETE", "us-east-1_Abc123"), "PoolTenkaMfa": asking,
		"Far": listed("AWS::Cognito::UserPool", "CREATE_COMPLETE", "eu-west-1_Abc123"), "FarTenkaMfa": asking}
	home := "https://" + f.server.Listener.Addr().String() + "/answer"
	answer := func(message []byte) error {
		defer channel.forget(message)
		return channel.answer(t.Context(), "us-east-1", time.Now(), message)
	}
	request := func(change func(map[string]any)) []byte {
		value := map[string]any{"RequestType": "Create", "ResponseURL": home, "StackId": "arn:aws:cloudformation:us-east-1:000000000000:stack/s/1", "RequestId": "r", "LogicalResourceId": "PoolTenkaMfa",
			"ResourceType": provision.MFAType, "ResourceProperties": map[string]any{"UserPoolId": "us-east-1_Abc123", "MfaConfiguration": "OPTIONAL"}}
		change(value)
		data, err := json.Marshal(sealed(value))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	set := func(name string, value any) func(map[string]any) {
		return func(request map[string]any) { request[name] = value }
	}
	for name, message := range map[string][]byte{
		"not JSON": []byte("x"), "another host": request(set("ResponseURL", "https://127.0.0.1:1/answer")), "plain HTTP": request(set("ResponseURL", strings.Replace(home, "https", "http", 1))),
		"user info": request(set("ResponseURL", strings.Replace(home, "//", "//u@", 1))), "another region": request(set("StackId", "arn:aws:cloudformation:eu-west-1:000000000000:stack/s/1")),
	} {
		if err := answer(message); err != nil || len(f.calls) != 0 {
			t.Errorf("%s: %v %v", name, err, f.calls)
		}
	}
	for name, test := range map[string]struct {
		change           func(map[string]any)
		status, physical string
	}{
		"create":       {func(map[string]any) {}, "SUCCESS", "us-east-1_Abc123|mfa"},
		"off":          {set("ResourceProperties", map[string]any{"UserPoolId": "us-east-1_Abc123", "MfaConfiguration": "OFF"}), "SUCCESS", "us-east-1_Abc123|mfa"},
		"unknown type": {set("ResourceType", "Custom::Other"), "FAILED", "PoolTenkaMfa"},
		"foreign pool": {set("ResourceProperties", map[string]any{"UserPoolId": "eu-west-1_Abc123", "MfaConfiguration": "ON"}), "FAILED", "PoolTenkaMfa"},
		"pool of another region": {func(request map[string]any) {
			request["LogicalResourceId"], request["ResourceProperties"] = "FarTenkaMfa", map[string]any{"UserPoolId": "eu-west-1_Abc123", "MfaConfiguration": "ON"}
		}, "FAILED", "FarTenkaMfa"},
		"pool of another stack": {set("StackId", "arn:aws:cloudformation:us-east-1:000000000000:stack/s/2"), "FAILED", "PoolTenkaMfa"},
		"another pool":          {set("ResourceProperties", map[string]any{"UserPoolId": "us-east-1_Other1", "MfaConfiguration": "OFF"}), "FAILED", "PoolTenkaMfa"},
		"unknown mode":          {set("ResourceProperties", map[string]any{"UserPoolId": "us-east-1_Abc123", "MfaConfiguration": "MAYBE"}), "FAILED", "PoolTenkaMfa"},
		"malformed":             {set("ResourceProperties", "x"), "FAILED", "PoolTenkaMfa"},
		"no seal":               {set("ResourceProperties", map[string]any{"UserPoolId": "us-east-1_Abc123", "MfaConfiguration": "OFF", "TenkaSeal": ""}), "FAILED", "PoolTenkaMfa"},
	} {
		// The list can take longer than one wait, as with many tables.
		f.answers, f.unlisted = nil, 3
		if err := answer(request(test.change)); err != nil || len(f.answers) != 1 {
			t.Fatalf("%s: %v %v", name, err, f.answers)
		}
		if got := f.answers[0]; got.Status != test.status || got.PhysicalResourceId != test.physical || got.RequestId != "r" || (got.Reason == "") != (test.status == "SUCCESS") {
			t.Errorf("%s: %+v", name, got)
		}
	}
	idle := customRequest{StackId: testStack}
	f.resources["New"] = "<ResourceType>AWS::Cognito::UserPool</ResourceType>"
	if channel.owns(t.Context(), "us-east-1", idle, "New", "AWS::Cognito::UserPool", "") != errForeign {
		t.Error("a stack owns a user pool without an ID")
	}
	f.resources["Old"] = "<PhysicalResourceId>us-east-1_Old123</PhysicalResourceId><ResourceType>AWS::Cognito::UserPool</ResourceType><ResourceStatus>DELETE_COMPLETE</ResourceStatus>"
	if channel.owns(t.Context(), "us-east-1", idle, "Old", "AWS::Cognito::UserPool", "us-east-1_Old123") != errForeign {
		t.Error("a stack owns a user pool that it has deleted")
	}
	before := f.called("SetUserPoolMfaConfig")
	f.answers, f.state = nil, "UPDATE_COMPLETE"
	if err := answer(request(func(map[string]any) {})); err != nil || f.answers[0].Status != "FAILED" || f.called("SetUserPoolMfaConfig") != before {
		t.Errorf("a request changed a pool of an idle stack: %v %+v", err, f.answers)
	}
	f.answers, f.state, channel.pause = nil, "UPDATE_IN_PROGRESS", 250*time.Millisecond
	begun := time.Now()
	if err := answer(request(func(map[string]any) {})); err != nil || len(f.answers) != 1 || time.Since(begun) < channel.pause {
		t.Errorf("an answer after %v: %v %+v", time.Since(begun), err, f.answers)
	}
	stopped, stop := context.WithCancel(t.Context())
	stop()
	if err := channel.answer(stopped, "us-east-1", time.Now(), request(func(map[string]any) {})); err == nil || len(f.answers) != 1 {
		t.Errorf("an answer after the end of the simulator: %v %+v", err, f.answers)
	}
	channel.pause, before = 0, f.called("SetUserPoolMfaConfig")
	for _, kind := range []string{"DELETE", "delete", ""} {
		f.answers, f.resources["PoolTenkaMfa"] = nil, strings.Replace(asking, "CREATE_IN_PROGRESS", "DELETE_IN_PROGRESS", 1)
		if err := answer(request(func(m map[string]any) { m["RequestType"] = kind })); err != nil || f.answers[0].Status != "FAILED" || !strings.Contains(f.answers[0].Reason, "unknown request type") || f.called("SetUserPoolMfaConfig") != before {
			t.Errorf("request type %q changed a pool: %v %+v", kind, err, f.answers)
		}
	}
	f.resources["PoolTenkaMfa"] = asking
	f.answers = nil
	if err := answer(request(func(r map[string]any) { r["RequestType"], r["PhysicalResourceId"] = "Delete", "p" })); err != nil || len(f.answers) != 1 || f.answers[0].Status != "SUCCESS" || f.answers[0].PhysicalResourceId != "p" || f.called("SetUserPoolMfaConfig") != before {
		t.Errorf("delete changed a pool: %v %+v", err, f.answers)
	}
	for _, kept := range []string{"OFF", "ON"} {
		f.mfa, f.ignored, f.answers = kept, true, nil
		if err := answer(request(func(map[string]any) {})); err != nil || f.answers[0].Status != "FAILED" || !strings.Contains(f.answers[0].Reason, "did not keep") {
			t.Errorf("a pool that stayed %s was reported as OPTIONAL: %v %+v", kept, err, f.answers)
		}
	}
	// Whoever may read the stack's events can read the reason.
	for body, reason := range map[string]string{
		`{"__type":"com.example#InvalidParameterException","message":"for the operator"}`: "TenkaCloud Simulator: SetUserPoolMfaConfig failed: InvalidParameterException",
		`{"__type":"for the operator"}`: "TenkaCloud Simulator: SetUserPoolMfaConfig failed: unknown error",
		`for the operator`:              "TenkaCloud Simulator: SetUserPoolMfaConfig failed: unknown error",
	} {
		f.answers, f.more = nil, func(w http.ResponseWriter, _ *http.Request, operation string, _ url.Values, _ []byte) bool {
			if operation == "SetUserPoolMfaConfig" {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, body)
			}
			return operation == "SetUserPoolMfaConfig"
		}
		if err := answer(request(func(map[string]any) {})); err != nil || f.answers[0].Status != "FAILED" || f.answers[0].Reason != reason {
			t.Errorf("%v %+v", err, f.answers)
		}
	}
}

func TestProvisionChannelServesTheQueueAfterRestart(t *testing.T) {
	// The new template can drop the last resource that needs the queue and
	// still need other changes. The stack then waits for the deletion.
	update := createStack(testTemplate(testRole))
	update.Set("Action", "UpdateStack")
	forms := map[string]url.Values{"UpdateStack": update}
	// The change can have begun before the restart. Then the client only asks.
	for _, action := range []string{"DeleteStack", "ExecuteChangeSet", "RollbackStack", "ContinueUpdateRollback", "CancelUpdateStack", "DescribeStacks", "DescribeStackEvents", "ListStackResources"} {
		forms[action] = url.Values{"Action": {action}, "StackName": {"s"}}
	}
	// The first look can end without an answer about this queue. Another look must
	// follow without a new question.
	unclear := map[string]string{"DescribeStacks": "null", "DescribeStackEvents": `{"QueueUrl":"https://emulator.invalid/000000000000/tenka-provision-other"}`, "ListStackResources": `{"QueueUrl":`, "without types": `{"__type":"com.amazonaws.sqs#QueueDoesNotEx`}
	for name, form := range forms {
		t.Run(name, func(t *testing.T) { serveQueueAfterRestart(t, form, provision.Types, unclear[name], true) })
	}
	// The new policy can give no resource type to Tenka.
	t.Run("without types", func(t *testing.T) { serveQueueAfterRestart(t, forms["DeleteStack"], nil, "", true) })
	t.Run("a question without types", func(t *testing.T) {
		serveQueueAfterRestart(t, forms["DescribeStacks"], nil, unclear["without types"], true)
	})
	t.Run("without a seal", func(t *testing.T) { serveQueueAfterRestart(t, forms["DeleteStack"], provision.Types, "", false) })
}

func serveQueueAfterRestart(t *testing.T, form url.Values, types []string, unclear string, isSealed bool) {
	f := newFakeEmulator(t)
	f.resources, f.template = map[string]string{}, testAsking
	f.holdsPool("UPDATE_IN_PROGRESS")
	ended := make(chan struct{}, 1)
	f.more = func(w http.ResponseWriter, r *http.Request, operation string, _ url.Values, _ []byte) bool {
		if operation == "ReceiveMessage" && len(f.messages) == 0 {
			// An empty queue holds the request as long as the reader asked.
			f.mu.Unlock()
			defer f.mu.Lock()
			select {
			case <-r.Context().Done():
				ended <- struct{}{}
			case <-time.After(5 * time.Second):
			}
			return true
		}
		if operation != "GetQueueUrl" || unclear == "" {
			return false
		}
		_, _ = io.WriteString(w, unclear)
		unclear = ""
		return true
	}
	routes := typedRoutes(t, f, types)
	f.messages = []string{f.updateMFA(t, "r", "ON")}
	want, policy := customResponse{Status: "SUCCESS", PhysicalResourceId: requestPool + "|mfa", StackId: testStack, RequestId: "r", LogicalResourceId: "PoolTenkaMfa"}, "ON"
	if !isSealed {
		f.messages[0] = strings.Replace(f.messages[0], "TenkaSeal", "Seal", 1)
		want.Status, want.Reason, policy = "FAILED", "TenkaCloud Simulator: CustomResource failed: TenkaSeal: the request does not come from a template that Tenka prepared for this stack", ""
	}
	if w := operatorCall(t, routes, form); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	// The second request waits at the queue now. Without that, it could arrive
	// after Close, although it was sent before.
	f.until(t, 5*time.Second, "the queue", func() bool { return len(f.removed) == 1 && f.polls == 2 })
	routes.Close()
	soon(t, "the end of the request that waited at the queue", ended)
	if !reflect.DeepEqual(f.answers, []customResponse{want}) || f.mfa != policy {
		t.Errorf("answers %+v, MFA %q", f.answers, f.mfa)
	}
	// A message that waits for a free worker stays in the queue.
	if f.batches[0] != 1.0 {
		t.Errorf("batches of %v", f.batches[0])
	}
	polls := func() int { f.mu.Lock(); defer f.mu.Unlock(); return f.polls }
	if time.Sleep(100 * time.Millisecond); polls() != 2 {
		t.Error("the queue was still read after Close")
	}
}

func TestParseTemplateURL(t *testing.T) {
	for location, want := range map[string]templateObject{
		"https://s3.us-east-1.amazonaws.com/bucket/a/b.json":             {bucket: "bucket", key: "a/b.json", host: "s3.us-east-1.amazonaws.com", pathStyle: true},
		"https://s3.amazonaws.com/bucket/b.json?versionId=v1":            {bucket: "bucket", key: "b.json", version: "v1", host: "s3.amazonaws.com", pathStyle: true},
		"https://bucket.s3.us-east-1.amazonaws.com/a/b.json":             {bucket: "bucket", key: "a/b.json", host: "bucket.s3.us-east-1.amazonaws.com"},
		"https://127.0.0.1:9000/bucket/b.json":                           {bucket: "bucket", key: "b.json", host: "127.0.0.1:9000", pathStyle: true},
		"http://s3.amazonaws.com/bucket/b.json":                          {},
		"https://user@s3.amazonaws.com/bucket/b.json":                    {},
		"https://s3.amazonaws.com/bucket/b.json?x=1":                     {},
		"https://s3.amazonaws.com/bucket/b.json?versionId=a+b%2Fc":       {bucket: "bucket", key: "b.json", version: "a b/c", host: "s3.amazonaws.com", pathStyle: true},
		"https://s3.amazonaws.com/bucket/b.json?versionId=":              {},
		"https://s3.amazonaws.com/bucket/b.json?versionId":               {},
		"https://s3.amazonaws.com/bucket/b.json?versionId=a&versionId=b": {},
		"https://s3.amazonaws.com/bucket/b.json?versionId=%zz":           {},
		"https://s3.amazonaws.com/bucket/b.json?versionId=a;b":           {},
		"https://s3.amazonaws.com/bucket":                                {},
		"https://s3.amazonaws.com/bucket/a//b":                           {},
		"https://s3.amazonaws.com/bucket/a/../b":                         {},
		"https://s3.amazonaws.com/bucket/./b":                            {},
		"https://s3.amazonaws.com/bucket/" + strings.Repeat("k", 1001):   {},
		"https://example.com/bucket/b.json":                              {},
		"https://s3.amazonaws.com.example.com/bucket/b.json":             {},
		"https://s3.amazonaws.com/bucket/b.json#x":                       {},
		"https://s3.amazonaws.com/" + strings.Repeat("b", 5120):          {},
	} {
		got, err := parseTemplateURL(location)
		if got != want || (err == nil) != (want.bucket != "") {
			t.Errorf("%s: %+v, %v", location, got, err)
		}
		if err == nil && got.version == "" && got.url() != location {
			t.Errorf("%s became %s", location, got.url())
		}
	}
}

func TestConfigureProvisioningRefusals(t *testing.T) {
	archive := zipFile(t)
	text := filepath.Join(t.TempDir(), "text")
	if err := os.WriteFile(text, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	emulated := func() *ServiceRoutes {
		return &ServiceRoutes{external: map[string]bool{"cloudformation": true}, browser: true, emulator: &localEmulator{}}
	}
	for name, test := range map[string]struct {
		routes        *ServiceRoutes
		types, layers []string
		fails         bool
	}{
		"nothing":            {nil, nil, nil, false},
		"layer without type": {emulated(), nil, []string{testLayer + "=" + archive}, true},
		"layer for roles":    {emulated(), provision.Types[:1], []string{testLayer + "=" + archive}, true},
		"no routes":          {nil, provision.Types, nil, true},
		"native stacks":      {&ServiceRoutes{external: map[string]bool{}, emulator: &localEmulator{}}, provision.Types, nil, true},
		"no path":            {emulated(), provision.Types, []string{testLayer}, true},
		"not an ARN":         {emulated(), provision.Types, []string{"Tools=" + archive}, true},
		"repeated":           {emulated(), provision.Types, []string{testLayer + "=" + archive, testLayer + "=" + archive}, true},
		"missing file":       {emulated(), provision.Types, []string{testLayer + "=" + text + "x"}, true},
		"directory":          {emulated(), provision.Types, []string{testLayer + "=" + filepath.Dir(text)}, true},
		"not a zip":          {emulated(), provision.Types, []string{testLayer + "=" + text}, true},
		"valid":              {emulated(), provision.Types, []string{testLayer + "=" + archive}, false},
	} {
		if err := test.routes.ConfigureProvisioning(test.types, test.layers); (err != nil) != test.fails {
			t.Errorf("%s: %v", name, err)
		}
	}
	routes := emulated()
	routes.stacks = &routedStacks{poolMFA: true}
	if err := routes.ConfigureProvisioning([]string{"AWS::Cognito::UserPool"}, nil); err != nil || routes.stacks.poolMFA {
		t.Errorf("two owners for user pools: %v", err)
	}
	routes.stacks.poolMFA = true
	if err := routes.ConfigureProvisioning([]string{"AWS::IAM::Role"}, nil); err != nil || !routes.stacks.poolMFA {
		t.Errorf("an unrelated type changed the pool owner: %v", err)
	}
}

func TestLargeStackStrings(t *testing.T) {
	var parts, want []string
	for j := range 20 {
		parts = append(parts, fmt.Sprintf(`{"Fn::Sub": "${AWS::Region}-%d"}`, j))
		want = append(want, fmt.Sprintf("us-east-1-%d", j))
	}
	for _, n := range []int{80, 120, 200, 498} {
		for _, action := range []string{"CreateStack", "UpdateStack", "CreateChangeSet", "disabled"} {
			f := newFakeEmulator(t)
			routes := provisioningRoutes(t, f)
			resources := []string{`"Vpc":{"Type":"AWS::EC2::VPC","Properties":{"CidrBlock":"10.0.0.0/16"}}`, `"Subnet":{"Type":"AWS::EC2::Subnet","Properties":{"VpcId":{"Ref":"Vpc"},"CidrBlock":"10.0.0.0/24"}}`}
			value := "first"
			if action == "UpdateStack" {
				value = "second"
				f.template = testTemplate(resources...)
				f.state = "CREATE_COMPLETE"
			}
			for i := range n {
				resources = append(resources, fmt.Sprintf(`"Parameter%d":{"Type":"AWS::SSM::Parameter","Properties":{"Type":"String","Value":{"Fn::Join":[",",[%s,"%s"]]}}}`, i, strings.Join(parts, ", "), value))
			}
			source := testTemplate(resources...)
			f.objects["/templates/t.json"] = source
			form := url.Values{"Action": {action}, "StackName": {"s"}, "TemplateURL": {"https://s3.us-east-1.amazonaws.com/templates/t.json"}}
			if action == "disabled" {
				routes.DisableStackFolding()
				form.Set("Action", "CreateStack")
			}
			if action == "CreateChangeSet" {
				form.Set("ChangeSetName", "plan")
				form.Set("ChangeSetType", "CREATE")
			}
			if w := operatorCall(t, routes, form); w.Code != 200 {
				t.Fatalf("%s: %d %.200s", action, w.Code, w.Body.String())
			}
			prepared := f.objects[strings.TrimPrefix(f.stack.Get("TemplateURL"), "https://s3.us-east-1.amazonaws.com")]
			t.Logf("%s %d resources %d -> %d bytes", action, n+2, len(source), len(prepared))
			if action == "disabled" {
				if prepared != source {
					t.Fatal("disabled folding changed source")
				}
				continue
			}
			if strings.Count(prepared, `"Value":"`+strings.Join(want, ",")+","+value+`"`) != n || !strings.Contains(prepared, `"VpcId":{"Ref":"Vpc"}`) {
				t.Fatalf("%s: wrong properties", action)
			}
			f.template = prepared
			if w := operatorCall(t, routes, url.Values{"Action": {"GetTemplate"}, "StackName": {"s"}, "TemplateStage": {"Original"}}); w.Code != 200 || !strings.Contains(w.Body.String(), xmlText(source)) {
				t.Fatalf("%s: original lost", action)
			}
		}
	}
}

func TestLargeStackDependencies(t *testing.T) {
	f := newFakeEmulator(t)
	routes := provisioningRoutes(t, f)
	resources := []string{`"Vpc":{"Type":"AWS::EC2::VPC","Properties":{"CidrBlock":"10.0.0.0/16"}}`}
	for i := range 499 {
		resources = append(resources, fmt.Sprintf(`"P%d":{"Type":"AWS::SSM::Parameter","Properties":{"Type":"String","Value":{"Fn::Join":[",",[{"Ref":"Vpc"},{"Fn::GetAtt":["Vpc","CidrBlock"]},{"Ref":"Input"}]]},"Description":{"Fn::Sub":"{{resolve:ssm:example:1}}"}}}`, i))
	}
	source := strings.Replace(testTemplate(resources...), `{"Resources"`, `{"Parameters":{"Input":{"Type":"String","NoEcho":true}},"Resources"`, 1)
	f.objects["/templates/t.json"] = source
	form := url.Values{"Action": {"CreateStack"}, "StackName": {"s"}, "TemplateURL": {"https://s3.us-east-1.amazonaws.com/templates/t.json"}, "Parameters.member.1.ParameterKey": {"Input"}, "Parameters.member.1.ParameterValue": {"synthetic-input"}}
	if w := operatorCall(t, routes, form); w.Code != 200 || f.stack.Get("TemplateURL") != form.Get("TemplateURL") || len(f.objects) != 1 || f.objects["/templates/t.json"] != source {
		t.Fatal("dependent properties must pass through unchanged")
	}
}
