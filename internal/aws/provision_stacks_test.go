package aws

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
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

	mu        sync.Mutex
	calls     []string          // "<access key> <operation>"
	policies  map[string]string // ARN to document
	layers    []map[string]string
	objects   map[string]string
	stack     url.Values
	template  string
	messages  []string
	answers   []customResponse
	mfa       string
	ignored   bool // accept an MFA policy without keeping it
	polls     int
	resources map[string]string
	roles     map[string]fakeRole // name to role
	unlisted  int                 // how many times the pool is not listed yet
	rollback  bool                // a rollback lists no resource
	earlier   string              // more events of the running operation
	state     string              // of the stack
	batches   []any               // sizes that ReceiveMessage asked for
	hidden    []any               // seconds that a request in progress stays hidden
	status    map[string]int      // operation to a forced failure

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
		fmt.Fprintf(w, "<Role><Arn>%s</Arn><RoleId>%s</RoleId><PermissionsBoundary><PermissionsBoundaryArn>%s</PermissionsBoundaryArn></PermissionsBoundary><Tags>", role.arn, role.id, role.boundary)
		for key, value := range role.tags {
			fmt.Fprintf(w, "<member><Key>%s</Key><Value>%s</Value></member>", key, value)
		}
		fmt.Fprint(w, "</Tags></Role>")
	case "ListRolePolicies":
		fmt.Fprint(w, "<PolicyNames><member>keys</member></PolicyNames>")
	case "GetRolePolicy":
		if form.Get("PolicyName") != "keys" {
			f.t.Errorf("asked for the policy %q", form.Get("PolicyName"))
		}
		document := role.inline
		if document == "" {
			document = askingFor("*", role.keys...)
		}
		fmt.Fprintf(w, "<PolicyDocument>%s</PolicyDocument>", url.PathEscape(document))
	case "ListAttachedRolePolicies":
		fmt.Fprint(w, "<AttachedPolicies>")
		for _, arn := range role.attached {
			fmt.Fprintf(w, "<member><PolicyArn>%s</PolicyArn></member>", arn)
		}
		fmt.Fprint(w, "</AttachedPolicies>")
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
	f := &fakeEmulator{t: t, state: "UPDATE_IN_PROGRESS", policies: map[string]string{}, objects: map[string]string{}, status: map[string]int{}, roles: map[string]fakeRole{}}
	f.server = httptest.NewTLSServer(f)
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeEmulator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	_, credential, _ := strings.Cut(r.Header.Get("Authorization"), "Credential=")
	key, _, _ := strings.Cut(credential, "/")
	form, _ := url.ParseQuery(string(body))
	_, target, _ := strings.Cut(r.Header.Get("X-Amz-Target"), ".")
	operation := form.Get("Action") + target
	if operation == "" {
		operation = r.Method + " " + r.URL.Path
	}
	if operation == "ReceiveMessage" {
		f.polls++
	} else {
		f.calls = append(f.calls, key+" "+operation)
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
	case "GetRole", "ListRolePolicies", "GetRolePolicy", "ListAttachedRolePolicies", "GetContextKeysForCustomPolicy", "SimulatePrincipalPolicy":
		f.answerRole(w, operation, form)
	case "GetPolicy":
		if f.policies[form.Get("PolicyArn")] == "" {
			w.WriteHeader(http.StatusNotFound)
		}
		fmt.Fprint(w, "<GetPolicyResponse><GetPolicyResult><Policy><DefaultVersionId>v2</DefaultVersionId></Policy></GetPolicyResult></GetPolicyResponse>")
	case "GetPolicyVersion":
		if form.Get("VersionId") != "v2" {
			w.WriteHeader(http.StatusNotFound)
		}
		fmt.Fprintf(w, "<GetPolicyVersionResponse><GetPolicyVersionResult><PolicyVersion><Document>%s</Document></PolicyVersion></GetPolicyVersionResult></GetPolicyVersionResponse>", url.PathEscape(f.policies[form.Get("PolicyArn")]))
	case "DescribeStackResource", "DescribeStackEvents":
		if form.Get("StackName") != "arn:aws:cloudformation:us-east-1:000000000000:stack/s/1" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if operation == "DescribeStackEvents" {
			fmt.Fprintf(w, "<R><DescribeStackEventsResult>%s</DescribeStackEventsResult></R>", f.events(form.Get("NextToken")))
			return
		}
		if f.unlisted--; f.unlisted >= 0 || f.rollback || f.resources[form.Get("LogicalResourceId")] == "" {
			w.WriteHeader(http.StatusBadRequest)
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
		fmt.Fprint(w, "<R><GetCallerIdentityResult><Account>000000000000</Account></GetCallerIdentityResult></R>")
	case "CreateTopic":
		fmt.Fprintf(w, "<R><CreateTopicResult><TopicArn>%s</TopicArn></CreateTopicResult></R>", testTopic)
	case "Subscribe", "DeleteMessage":
	case "ChangeMessageVisibility":
		f.hidden = append(f.hidden, input["VisibilityTimeout"])
	case "CreateQueue":
		answer(map[string]string{"QueueUrl": "queue"})
	case "ListQueues":
		answer(map[string][]string{"QueueUrls": {"queue"}})
	case "ReceiveMessage":
		f.batches = append(f.batches, input["MaxNumberOfMessages"])
		var batch []map[string]string
		for _, message := range f.messages {
			batch = append(batch, map[string]string{"Body": message, "ReceiptHandle": "h"})
		}
		if f.messages = nil; batch == nil {
			f.mu.Unlock()
			time.Sleep(10 * time.Millisecond)
			f.mu.Lock()
		}
		answer(map[string]any{"Messages": batch})
	case "SetUserPoolMfaConfig":
		if !f.ignored {
			f.mfa, _ = input["MfaConfiguration"].(string)
		}
	case "GetUserPoolMfaConfig":
		answer(map[string]any{"MfaConfiguration": f.mfa, "SoftwareTokenMfaConfiguration": map[string]bool{"Enabled": f.mfa != "OFF"}})
	case "GET /2018-10-31/layers":
		for _, layer := range f.layers {
			if layer["LayerVersionArn"] == r.URL.Query().Get("Arn") {
				answer(map[string]any{"Content": map[string]string{"CodeSha256": layer["sha256"]}})
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	case "GET /2018-10-31/layers/Tools/versions", "GET /2018-10-31/layers/tenka-node-compat/versions", "GET /2018-10-31/layers/tenka-python-compat/versions", "GET /2018-10-31/layers/tenka-node-egress/versions":
		answer(map[string]any{"LayerVersions": f.layers})
	case "POST /2018-10-31/layers/Tools/versions", "POST /2018-10-31/layers/tenka-node-compat/versions", "POST /2018-10-31/layers/tenka-python-compat/versions", "POST /2018-10-31/layers/tenka-node-egress/versions":
		arn := fmt.Sprintf("arn:aws:lambda:us-east-1:000000000000:layer:%s:%d", strings.Split(r.URL.Path, "/")[3], len(f.layers)+1)
		archive, _ := base64.StdEncoding.DecodeString(object(input["Content"])["ZipFile"].(string))
		digest := sha256.Sum256(archive)
		f.layers = append(f.layers, map[string]string{"LayerVersionArn": arn, "Description": input["Description"].(string), "sha256": base64.StdEncoding.EncodeToString(digest[:]), "archive": string(archive)})
		w.WriteHeader(http.StatusCreated)
		answer(map[string]string{"LayerVersionArn": arn})
	case "PUT /answer":
		var response customResponse
		_ = json.Unmarshal(body, &response)
		f.answers = append(f.answers, response)
	case "CreateStack", "UpdateStack", "CreateChangeSet":
		f.stack = form
		fmt.Fprint(w, "<R/>")
	case "GetTemplate":
		fmt.Fprintf(w, "<R><GetTemplateResult><TemplateBody>%s</TemplateBody></GetTemplateResult></R>", xmlText(f.template))
	case "DescribeStacks", "DeleteStack":
		fmt.Fprintf(w, "<R><DescribeStacksResult><Stacks><member><StackStatus>%s</StackStatus></member></Stacks></DescribeStacksResult></R>", f.state)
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

var resourceStatus = regexp.MustCompile(`<ResourceStatus>[A-Z_]*</ResourceStatus>`)

// events returns one of two pages of the events of the stack, the newest ones
// first. Each resource has its state in the running operation. The emulator can
// record an end ahead of time. Older operations had every other state.
func (f *fakeEmulator) events(page string) string {
	const stack = "<member><LogicalResourceId>s</LogicalResourceId><PhysicalResourceId>arn:aws:cloudformation:us-east-1:000000000000:stack/s/1</PhysicalResourceId><ResourceStatus>%s</ResourceStatus></member>"
	event := func(logical, resource, status string) string {
		if status != "" {
			resource = resourceStatus.ReplaceAllString(resource, "<ResourceStatus>"+status+"</ResourceStatus>")
		}
		return "<member><LogicalResourceId>" + logical + "</LogicalResourceId>" + resource + "</member>"
	}
	out := ""
	if page == "" {
		out = fmt.Sprintf(stack, "UPDATE_ROLLBACK_IN_PROGRESS")
		for logical, resource := range f.resources {
			out += event(logical, resource, "DELETE_COMPLETE")
		}
		return "<StackEvents>" + out + "</StackEvents><NextToken>older</NextToken>"
	}
	for logical, resource := range f.resources {
		out += event(logical, resource, "")
	}
	out += f.earlier + fmt.Sprintf(stack, "UPDATE_IN_PROGRESS")
	for logical, resource := range f.resources {
		for _, status := range []string{"CREATE_IN_PROGRESS", "UPDATE_IN_PROGRESS", "DELETE_IN_PROGRESS", "CREATE_COMPLETE"} {
			out += event(logical, resource, status)
		}
	}
	return "<StackEvents>" + out + "</StackEvents>"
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
	routes := &ServiceRoutes{
		external: map[string]bool{"cloudformation": true, "sts": true},
		roles:    &emulatorRoleGrants{},
		emulator: &localEmulator{host: f.server.Listener.Addr().String(), key: "EmulatorOperator", secret: "operator-secret", transport: f.server.Client().Transport.(*http.Transport).Clone()},
	}
	if err := routes.ConfigureProvisioning(provision.Types, layers); err != nil {
		t.Fatal(err)
	}
	if routes.provisioner.channel.pause != answerPause {
		t.Fatal("the emulator could miss an early answer")
	}
	routes.provisioner.channel.pause = 0
	t.Cleanup(routes.Close)
	return routes
}

// operatorCall sends a CloudFormation query as the verified operator.
func operatorCall(t *testing.T, routes *ServiceRoutes, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "https://127.0.0.1/", strings.NewReader(form.Encode()))
	r.URL = &url.URL{Path: "/"}
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("X-Amz-Date", time.Now().UTC().Format("20060102T150405Z"))
	signature := sdkSignature{key: "TCSIMOPERATOR", service: "cloudformation", region: "us-east-1", date: time.Now().UTC().Format("20060102"), headers: "content-type;host;x-amz-date"}
	signature.scope = signature.date + "/us-east-1/cloudformation/aws4_request"
	w := httptest.NewRecorder()
	if !routes.Forward(w, r.WithContext(context.WithValue(r.Context(), routedSignatureKey{}, signature))) {
		t.Fatal("CloudFormation was not delegated")
	}
	return w
}

func createStack(template string) url.Values {
	return url.Values{"Action": {"CreateStack"}, "Version": {"2010-05-15"}, "StackName": {"s"}, "TemplateBody": {template}}
}

func TestProvisioningPublishesLayersTheEmulatorCanRun(t *testing.T) {
	f := newFakeEmulator(t)
	native := zipFile(t, "python/pydantic_core/_pydantic_core.cpython-313-aarch64-linux-gnu.so")
	if w := operatorCall(t, provisioningRoutes(t, f, testLayer+"="+native), createStack(testTemplate(testFunction))); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	archive := f.layers[0]["archive"]
	published, err := zip.NewReader(strings.NewReader(archive), int64(len(archive)))
	if err != nil {
		t.Fatal(err)
	}
	if len(published.File) != 1 || published.File[0].Name != "python/pydantic_core/_pydantic_core.py" {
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
	if got := object(object(resources["PoolTenkaMfa"])["Properties"])["ServiceToken"]; got != testTopic {
		t.Errorf("topic: %v", got)
	}
	for _, operation := range []string{"CreatePolicy", "POST /2018-10-31/layers/Tools/versions", "CreateTopic"} {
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
	f.layers[0]["sha256"] = "other"
	if w := operatorCall(t, provisioningRoutes(t, f, testLayer+"="+zipFile(t)), createStack(testTemplate(testFunction))); w.Code != http.StatusOK || len(f.layers) != 2 {
		t.Errorf("a layer with other content was used: %d %v", w.Code, f.layers)
	}
	f.policies[testCopy] = `{"Statement":[{"Effect":"Allow","Action":"*","Resource":"*"}]}`
	if w := operatorCall(t, provisioningRoutes(t, f), createStack(testTemplate(testRole))); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "different permissions") {
		t.Errorf("a policy with other permissions was used: %d %s", w.Code, w.Body)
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
	operatorCall(t, routes, createStack(testTemplate(`"P":{"Type":"AWS::Lambda::Function","Properties":{"Runtime":"python3.13"}}`)))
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
	f.status = map[string]int{"POST /2018-10-31/layers/Tools/versions": http.StatusRequestEntityTooLarge}
	if w := operatorCall(t, provisioningRoutes(t, f, testLayer+"="+zipFile(t)), createStack(testTemplate(testFunction))); !strings.Contains(w.Body.String(), "too large") {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

func TestProvisioningKeepsTheCallersRole(t *testing.T) {
	const key, secret, token = "ExampleRole01", "synthetic-role-secret", "synthetic-only-session"
	const location = "https://s3.us-east-1.amazonaws.com/templates/app/t.json"
	f := newFakeEmulator(t)
	f.objects["/templates/app/t.json"] = testTemplate(testRole)
	routes := provisioningRoutes(t, f)
	grant := func(key string) {
		if !routes.roles.remember(nil, fmt.Appendf(nil, "<AssumeRoleResponse><AssumeRoleResult><Credentials><AccessKeyId>%s</AccessKeyId><SecretAccessKey>%s</SecretAccessKey><SessionToken>%s</SessionToken><Expiration>%s</Expiration></Credentials></AssumeRoleResult></AssumeRoleResponse>",
			key, secret, token, time.Now().Add(time.Hour).UTC().Format(time.RFC3339)), false, time.Now()) {
			t.Fatal("grant refused")
		}
	}
	grant(key)
	grant("DeniedRole01")
	age := time.Duration(0)
	send := func(as signer, form url.Values) *httptest.ResponseRecorder {
		body := []byte(form.Encode())
		now := time.Now().UTC().Add(-age)
		s := sdkSignature{service: "cloudformation", region: "us-east-1", date: now.Format("20060102"), headers: "content-type;host;x-amz-date;x-amz-security-token"}
		s.scope = s.date + "/us-east-1/cloudformation/aws4_request"
		r := httptest.NewRequest(http.MethodPost, "https://127.0.0.1:443/", bytes.NewReader(body))
		r.URL, r.TLS = &url.URL{Path: "/"}, &tls.ConnectionState{}
		r.Header = http.Header{"Content-Type": {"application/x-www-form-urlencoded"}, "X-Amz-Date": {now.Format("20060102T150405Z")}, "X-Amz-Security-Token": {as.token}}
		signLikeSDK(r, as, s, body)
		w := httptest.NewRecorder()
		if !routes.ForwardEmulatorRole(w, r) {
			t.Fatal("the role request was not delegated")
		}
		return w
	}
	form := url.Values{"Action": {"CreateChangeSet"}, "StackName": {"s"}, "ChangeSetName": {"c"}, "TemplateURL": {location}}
	if w := send(signer{key, "another secret", token}, form); w.Code != http.StatusForbidden || len(f.calls) != 0 {
		t.Fatalf("a wrong signature reached the emulator: %d %v", w.Code, f.calls)
	}
	for _, age = range []time.Duration{6 * time.Minute, -6 * time.Minute} {
		if w := send(signer{key, secret, token}, form); w.Code != http.StatusForbidden || len(f.calls) != 0 {
			t.Fatalf("a signature %v old was accepted: %d %v", age, w.Code, f.calls)
		}
	}
	age = 0
	if w := send(signer{"DeniedRole01", secret, token}, form); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "Access Denied") || f.called("CreateChangeSet") != 0 {
		t.Fatalf("a template the role cannot read was used: %d %s", w.Code, w.Body)
	}
	if w := send(signer{key, secret, token}, form); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if f.called(key+" CreateChangeSet") != 1 || f.called(key+" GET /templates/app/t.json") != 1 {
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
}

func signLikeSDK(r *http.Request, as signer, s sdkSignature, body []byte) {
	payload := sha256.Sum256(body)
	mac := signatureMAC(s, as.secret, r.Header.Get("X-Amz-Date"), r.Method, "/", "", signedHeaderBlock(r, strings.Split(s.headers, ";")), hex.EncodeToString(payload[:]))
	r.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%x", as.key, s.scope, s.headers, mac))
}

func TestRoleKeysAreKeptOnlyForProvisioning(t *testing.T) {
	const key, token = "ExampleRole01", "synthetic-session"
	now := time.Now()
	secret := func(g *emulatorRoleGrants, token string) string {
		grant, _ := g.find(key, token, now)
		return grant.secret
	}
	grant := fmt.Appendf(nil, "<AssumeRoleResponse><AssumeRoleResult><Credentials><AccessKeyId>%s</AccessKeyId><SecretAccessKey>s</SecretAccessKey><SessionToken>%s</SessionToken><Expiration>%s</Expiration></Credentials></AssumeRoleResult></AssumeRoleResponse>", key, token, now.Add(200*time.Millisecond).UTC().Format(time.RFC3339Nano))
	grants := &emulatorRoleGrants{}
	if !grants.remember(nil, grant, false, now) || secret(grants, token) != "" {
		t.Error("a signing key was kept without provisioning")
	}
	grants = &emulatorRoleGrants{keep: true}
	if !grants.remember(nil, grant, false, now) || secret(grants, token) != "s" || secret(grants, "other-session") != "" {
		t.Error("the signing key does not belong to its grant")
	}
	for deadline := now.Add(5 * time.Second); secret(grants, token) != ""; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("an expired signing key was kept")
		}
	}
}

func TestProvisionChannelAnswersOnlyTheEmulator(t *testing.T) {
	f := newFakeEmulator(t)
	routes := provisioningRoutes(t, f)
	channel := routes.provisioner.channel
	channel.patience = 300 * time.Millisecond
	const asking = "<ResourceType>Custom::TenkaUserPoolMfa</ResourceType><ResourceStatus>CREATE_IN_PROGRESS</ResourceStatus>"
	f.resources = map[string]string{"Pool": "<PhysicalResourceId>us-east-1_Abc123</PhysicalResourceId><ResourceType>AWS::Cognito::UserPool</ResourceType>", "PoolTenkaMfa": asking}
	home := "https://" + f.server.Listener.Addr().String() + "/answer"
	request := func(change func(map[string]any)) []byte {
		value := map[string]any{"RequestType": "Create", "ResponseURL": home, "StackId": "arn:aws:cloudformation:us-east-1:000000000000:stack/s/1", "RequestId": "r", "LogicalResourceId": "PoolTenkaMfa",
			"ResourceType": provision.MFAType, "ResourceProperties": map[string]any{"UserPoolId": "us-east-1_Abc123", "MfaConfiguration": "OPTIONAL"}}
		change(value)
		data, err := json.Marshal(value)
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
		if err := channel.answer(t.Context(), "us-east-1", testTopic, message); err != nil || len(f.calls) != 0 {
			t.Errorf("%s: %v %v", name, err, f.calls)
		}
	}
	for name, test := range map[string]struct {
		change           func(map[string]any)
		status, physical string
	}{
		"create":                {func(map[string]any) {}, "SUCCESS", "us-east-1_Abc123|mfa"},
		"off":                   {set("ResourceProperties", map[string]any{"UserPoolId": "us-east-1_Abc123", "MfaConfiguration": "OFF"}), "SUCCESS", "us-east-1_Abc123|mfa"},
		"unknown type":          {set("ResourceType", "Custom::Other"), "FAILED", "PoolTenkaMfa"},
		"foreign pool":          {set("ResourceProperties", map[string]any{"UserPoolId": "eu-west-1_Abc123", "MfaConfiguration": "ON"}), "FAILED", "PoolTenkaMfa"},
		"pool of another stack": {set("StackId", "arn:aws:cloudformation:us-east-1:000000000000:stack/s/2"), "FAILED", "PoolTenkaMfa"},
		"another pool":          {set("ResourceProperties", map[string]any{"UserPoolId": "us-east-1_Other1", "MfaConfiguration": "OFF"}), "FAILED", "PoolTenkaMfa"},
		"unknown mode":          {set("ResourceProperties", map[string]any{"UserPoolId": "us-east-1_Abc123", "MfaConfiguration": "MAYBE"}), "FAILED", "PoolTenkaMfa"},
		"malformed":             {set("ResourceProperties", "x"), "FAILED", "PoolTenkaMfa"},
	} {
		f.answers, f.unlisted = nil, 1
		if err := channel.answer(t.Context(), "us-east-1", testTopic, request(test.change)); err != nil || len(f.answers) != 1 {
			t.Fatalf("%s: %v %v", name, err, f.answers)
		}
		if got := f.answers[0]; got.Status != test.status || got.PhysicalResourceId != test.physical || got.RequestId != "r" || (got.Reason == "") != (test.status == "SUCCESS") {
			t.Errorf("%s: %+v", name, got)
		}
	}
	before := f.called("SetUserPoolMfaConfig")
	for _, idle := range []string{strings.Replace(asking, "CREATE_IN_PROGRESS", "CREATE_COMPLETE", 1), strings.Replace(asking, "CREATE_IN_PROGRESS", "UPDATE_IN_PROGRESS", 1), strings.Replace(asking, "CREATE_IN_PROGRESS", "DELETE_IN_PROGRESS", 1), strings.Replace(asking, "Custom::TenkaUserPoolMfa", "Custom::Other", 1)} {
		f.answers, f.resources["PoolTenkaMfa"] = nil, idle
		if err := channel.answer(t.Context(), "us-east-1", testTopic, request(func(map[string]any) {})); err != nil || f.answers[0].Status != "FAILED" || f.called("SetUserPoolMfaConfig") != before {
			t.Errorf("a message that no stack sent changed a pool: %v %+v", err, f.answers)
		}
	}
	f.answers, f.resources["PoolTenkaMfa"], f.state = nil, asking, "UPDATE_COMPLETE"
	if err := channel.answer(t.Context(), "us-east-1", testTopic, request(func(map[string]any) {})); err != nil || f.answers[0].Status != "FAILED" || f.called("SetUserPoolMfaConfig") != before {
		t.Errorf("a request changed a pool of an idle stack: %v %+v", err, f.answers)
	}
	f.state = "UPDATE_IN_PROGRESS"
	f.answers, channel.pause = nil, 250*time.Millisecond
	begun := time.Now()
	if err := channel.answer(t.Context(), "us-east-1", testTopic, request(func(map[string]any) {})); err != nil || len(f.answers) != 1 || time.Since(begun) < channel.pause {
		t.Errorf("an answer after %v: %v %+v", time.Since(begun), err, f.answers)
	}
	stopped, stop := context.WithCancel(t.Context())
	stop()
	if err := channel.answer(stopped, "us-east-1", testTopic, request(func(map[string]any) {})); err == nil || len(f.answers) != 1 {
		t.Errorf("an answer after the end of the simulator: %v %+v", err, f.answers)
	}
	channel.pause, before = 0, f.called("SetUserPoolMfaConfig")
	for _, kind := range []string{"DELETE", "delete", ""} {
		f.answers, f.resources["PoolTenkaMfa"] = nil, strings.Replace(asking, "CREATE_IN_PROGRESS", "DELETE_IN_PROGRESS", 1)
		if err := channel.answer(t.Context(), "us-east-1", testTopic, request(func(m map[string]any) { m["RequestType"] = kind })); err != nil || f.answers[0].Status != "FAILED" || !strings.Contains(f.answers[0].Reason, "unknown request type") || f.called("SetUserPoolMfaConfig") != before {
			t.Errorf("request type %q changed a pool: %v %+v", kind, err, f.answers)
		}
	}
	f.resources["PoolTenkaMfa"] = asking
	f.answers = nil
	if err := channel.answer(t.Context(), "us-east-1", testTopic, request(func(r map[string]any) { r["RequestType"], r["PhysicalResourceId"] = "Delete", "p" })); err != nil || len(f.answers) != 1 || f.answers[0].Status != "SUCCESS" || f.answers[0].PhysicalResourceId != "p" || f.called("SetUserPoolMfaConfig") != before {
		t.Errorf("delete changed a pool: %v %+v", err, f.answers)
	}
	for _, kept := range []string{"OFF", "ON"} {
		f.mfa, f.ignored, f.answers = kept, true, nil
		if err := channel.answer(t.Context(), "us-east-1", testTopic, request(func(map[string]any) {})); err != nil || f.answers[0].Status != "FAILED" || !strings.Contains(f.answers[0].Reason, "did not keep") {
			t.Errorf("a pool that stayed %s was reported as OPTIONAL: %v %+v", kept, err, f.answers)
		}
	}
	f.status = map[string]int{"SetUserPoolMfaConfig": 400}
	f.answers = nil
	if err := channel.answer(t.Context(), "us-east-1", testTopic, request(func(map[string]any) {})); err != nil || f.answers[0].Status != "FAILED" {
		t.Errorf("%v %+v", err, f.answers)
	}
	f.status = map[string]int{"PUT /answer": 500}
	if err := channel.answer(t.Context(), "us-east-1", testTopic, request(func(map[string]any) {})); err == nil {
		t.Error("an unaccepted answer was not retried")
	}
}

func TestProvisionChannelServesTheQueueAfterRestart(t *testing.T) {
	f := newFakeEmulator(t)
	routes := provisioningRoutes(t, f)
	f.messages = []string{fmt.Sprintf(`{"RequestType":"Delete","ResponseURL":"https://%s/answer","StackId":"arn:aws:cloudformation:us-east-1:000000000000:stack/s/1","ResourceType":%q,"PhysicalResourceId":"p"}`, f.server.Listener.Addr(), provision.MFAType)}
	if w := operatorCall(t, routes, url.Values{"Action": {"DeleteStack"}, "StackName": {"s"}}); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	for deadline := time.Now().Add(5 * time.Second); f.called("DeleteMessage") == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the queue was not served")
		}
	}
	routes.Close()
	if f.called("PUT /answer") != 1 {
		t.Errorf("answers: %v", f.calls)
	}
	// A request that takes minutes keeps no other one waiting out its own time,
	// and no second reader receives it meanwhile.
	f.mu.Lock()
	if f.batches[0] != 1.0 || !reflect.DeepEqual(f.hidden, []any{deploymentDeadline.Seconds()}) {
		t.Errorf("batches of %v, hidden for %v", f.batches[0], f.hidden)
	}
	f.mu.Unlock()
	polls := func() int { f.mu.Lock(); defer f.mu.Unlock(); return f.polls }
	stopped := polls()
	if time.Sleep(100 * time.Millisecond); polls() != stopped {
		t.Error("the queue was still read after Close")
	}
}

func TestParseTemplateURL(t *testing.T) {
	for location, want := range map[string]templateObject{
		"https://s3.us-east-1.amazonaws.com/bucket/a/b.json":           {bucket: "bucket", key: "a/b.json", host: "s3.us-east-1.amazonaws.com", pathStyle: true},
		"https://s3.amazonaws.com/bucket/b.json?versionId=v1":          {bucket: "bucket", key: "b.json", version: "v1", host: "s3.amazonaws.com", pathStyle: true},
		"https://bucket.s3.us-east-1.amazonaws.com/a/b.json":           {bucket: "bucket", key: "a/b.json", host: "bucket.s3.us-east-1.amazonaws.com"},
		"https://127.0.0.1:9000/bucket/b.json":                         {bucket: "bucket", key: "b.json", host: "127.0.0.1:9000", pathStyle: true},
		"http://s3.amazonaws.com/bucket/b.json":                        {},
		"https://user@s3.amazonaws.com/bucket/b.json":                  {},
		"https://s3.amazonaws.com/bucket/b.json?x=1":                   {},
		"https://s3.amazonaws.com/bucket":                              {},
		"https://s3.amazonaws.com/bucket/a//b":                         {},
		"https://s3.amazonaws.com/bucket/a/../b":                       {},
		"https://s3.amazonaws.com/bucket/./b":                          {},
		"https://s3.amazonaws.com/bucket/" + strings.Repeat("k", 1001): {},
		"https://example.com/bucket/b.json":                            {},
		"https://s3.amazonaws.com.example.com/bucket/b.json":           {},
		"https://s3.amazonaws.com/bucket/b.json#x":                     {},
		"https://s3.amazonaws.com/" + strings.Repeat("b", 5120):        {},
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
		return &ServiceRoutes{external: map[string]bool{"cloudformation": true}, emulator: &localEmulator{}}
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
