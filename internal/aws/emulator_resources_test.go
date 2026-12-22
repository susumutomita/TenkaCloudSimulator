package aws

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

// resourceEmulator answers each operation with its pages, in order of the
// token that the previous page named.
func resourceEmulator(t *testing.T, pages map[string]string) *localEmulator {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, signed, _ := strings.Cut(r.Header.Get("Authorization"), "SignedHeaders=")
		signed, _, _ = strings.Cut(signed, ",")
		for _, name := range strings.Split(signed, ";") {
			if name != "host" && r.Header.Get(name) == "" {
				t.Errorf("signed the header %q without sending it", name)
			}
		}
		body, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(body))
		_, operation, _ := strings.Cut(r.Header.Get("X-Amz-Target"), ".")
		if operation == "" {
			operation = form.Get("Action")
		}
		if operation == "" {
			operation = r.Method + " " + r.URL.RequestURI()
		}
		var input map[string]any
		_ = json.Unmarshal(body, &input)
		for _, name := range []string{"NextToken", "nextToken", "ExclusiveStartTableName", "TableName"} {
			if v, ok := input[name]; ok {
				operation += " " + fmt.Sprint(v)
			}
		}
		operation += form.Get("NextToken") + form.Get("Marker")
		answer, ok := pages[operation]
		if !ok {
			t.Errorf("unexpected call %q", operation)
		}
		if status, rest, found := strings.Cut(answer, "|"); found {
			w.Header().Set("X-Amzn-ErrorType", "TooManyRequestsException:http://internal.amazon.com/")
			w.WriteHeader(map[string]int{"400": 400, "403": 403, "500": 500}[status])
			answer = rest
		}
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(server.Close)
	return &localEmulator{host: server.Listener.Addr().String(), key: "EMULATORONLY", secret: "synthetic", transport: server.Client().Transport.(*http.Transport)}
}

func delegatedToEmulator(emulator *localEmulator) *ServiceRoutes {
	routes := &ServiceRoutes{external: map[string]bool{"codebuild": false, buildProjectGroup: true}, emulator: emulator}
	for service := range resourceListings {
		if service != "codebuild" {
			routes.external[service] = true
		}
	}
	return routes
}

func askResources(routes *ServiceRoutes, method, path string) (int, map[string]any) {
	w := httptest.NewRecorder()
	routes.ServeEmulatorResources(w, httptest.NewRequest(method, path, nil))
	var answer map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &answer)
	return w.Code, answer
}

func TestEmulatorResourcesListEachService(t *testing.T) {
	const day = "2026-12-01T00:00:00Z"
	const seconds = "1796083200"
	for service, tc := range map[string]struct {
		pages map[string]string
		want  []any
	}{
		"cloudformation": {map[string]string{
			"DescribeStacks":   `<R><DescribeStacksResult><Stacks><member><StackName>library</StackName><StackStatus>CREATE_COMPLETE</StackStatus><CreationTime>` + day + `</CreationTime><Outputs><member><OutputValue>x</OutputValue></member></Outputs></member></Stacks><NextToken>p2</NextToken></DescribeStacksResult></R>`,
			"DescribeStacksp2": `<R><DescribeStacksResult><Stacks><member><StackName>shelf</StackName><StackStatus>ROLLBACK_COMPLETE</StackStatus><Description>books</Description></member></Stacks></DescribeStacksResult></R>`,
		}, []any{
			map[string]any{"name": "library", "status": "CREATE_COMPLETE", "created": day, "modified": "", "description": ""},
			map[string]any{"name": "shelf", "status": "ROLLBACK_COMPLETE", "created": "", "modified": "", "description": "books"},
		}},
		"iam": {map[string]string{
			"ListRoles":   `<R><ListRolesResult><IsTruncated>true</IsTruncated><Marker>m2</Marker><Roles><member><RoleName>reader</RoleName><Path>/desk/</Path><CreateDate>` + day + `</CreateDate></member></Roles></ListRolesResult></R>`,
			"ListRolesm2": `<R><ListRolesResult><IsTruncated>false</IsTruncated><Marker>stale</Marker><Roles><member><RoleName>writer</RoleName><Path>/</Path></member></Roles></ListRolesResult></R>`,
		}, []any{
			map[string]any{"name": "reader", "path": "/desk/", "created": day, "description": ""},
			map[string]any{"name": "writer", "path": "/", "created": "", "description": ""},
		}},
		"s3": {map[string]string{
			"GET /?max-buckets=500":                       `<R><Buckets><Bucket><Name>books</Name><CreationDate>` + day + `</CreationDate><BucketRegion>us-east-1</BucketRegion></Bucket></Buckets><ContinuationToken>c2</ContinuationToken></R>`,
			"GET /?continuation-token=c2&max-buckets=500": `<R><Buckets><Bucket><Name>covers</Name></Bucket></Buckets></R>`,
		}, []any{map[string]any{"name": "books", "region": "us-east-1", "created": day}, map[string]any{"name": "covers", "region": "", "created": ""}}},
		"lambda": {map[string]string{
			"GET /2015-03-31/functions":           `{"Functions":[{"FunctionName":"lend","Runtime":"python3.13","MemorySize":256,"Timeout":30,"LastModified":"` + day + `","Environment":{"Variables":{"TOKEN":"private"}}}],"NextMarker":"n2"}`,
			"GET /2015-03-31/functions?Marker=n2": `{"Functions":[{"FunctionName":"print","PackageType":"Image","MemorySize":128,"Timeout":3}]}`,
		}, []any{
			map[string]any{"name": "lend", "runtime": "python3.13", "memory": 256.0, "timeout": 30.0, "modified": day, "description": ""},
			map[string]any{"name": "print", "runtime": "Image", "memory": 128.0, "timeout": 3.0, "modified": "", "description": ""},
		}},
		"dynamodb": {map[string]string{
			"ListTables":          `{"TableNames":["books","gone"],"LastEvaluatedTableName":"gone"}`,
			"ListTables gone":     `{"TableNames":["loans"]}`,
			"DescribeTable books": `{"Table":{"TableStatus":"ACTIVE","ItemCount":7,"CreationDateTime":` + seconds + `.5,"BillingModeSummary":{"BillingMode":"PAY_PER_REQUEST"}}}`,
			"DescribeTable gone":  `400|{"__type":"com.amazonaws.dynamodb.v20120810#ResourceNotFoundException"}`,
			"DescribeTable loans": `{"Table":{"TableStatus":"CREATING","ProvisionedThroughput":{"ReadCapacityUnits":5}}}`,
		}, []any{
			map[string]any{"name": "books", "status": "ACTIVE", "items": 7.0, "billing": "PAY_PER_REQUEST", "created": day},
			map[string]any{"name": "loans", "status": "CREATING", "items": 0.0, "billing": "PROVISIONED", "created": ""},
		}},
		"cognito-idp": {map[string]string{
			"ListUserPools": `{"UserPools":[{"Id":"us-east-1_A","Name":"readers","CreationDate":` + seconds + `,"LastModifiedDate":` + seconds + `}]}`,
		}, []any{map[string]any{"name": "readers", "id": "us-east-1_A", "created": day, "modified": day}}},
		"codebuild": {map[string]string{
			"ListProjects":     `{"projects":["bind"],"nextToken":"t2"}`,
			"ListProjects t2":  `{"projects":[]}`,
			"BatchGetProjects": `{"projects":[{"name":"bind","source":{"type":"S3"},"environment":{"image":"standard:7.0","environmentVariables":[{"name":"K","value":"private"}]},"created":` + seconds + `}]}`,
		}, []any{map[string]any{"name": "bind", "source": "S3", "image": "standard:7.0", "created": day, "modified": "", "description": ""}}},
		"states": {map[string]string{
			"ListStateMachines": `{"stateMachines":[{"name":"lending","type":"STANDARD","creationDate":` + seconds + `,"stateMachineArn":"arn:aws:states:us-east-1:000000000000:stateMachine:lending"}]}`,
		}, []any{map[string]any{"name": "lending", "type": "STANDARD", "created": day, "arn": "arn:aws:states:us-east-1:000000000000:stateMachine:lending"}}},
		"logs": {map[string]string{
			"DescribeLogGroups": `{"logGroups":[{"logGroupName":"/desk","retentionInDays":30,"storedBytes":9,"creationTime":` + seconds + `000}]}`,
		}, []any{map[string]any{"name": "/desk", "retention": 30.0, "bytes": 9.0, "created": day}}},
	} {
		t.Run(service, func(t *testing.T) {
			status, answer := askResources(delegatedToEmulator(resourceEmulator(t, tc.pages)), http.MethodGet, EmulatorResourcesPath+service+"?region=us-east-1")
			if status != http.StatusOK || !reflect.DeepEqual(answer["Items"], tc.want) || answer["Truncated"] != false {
				t.Fatalf("%d %v\nwant %v", status, answer, tc.want)
			}
		})
	}
}

func TestEmulatorResourcesFollowTheDelegation(t *testing.T) {
	want := map[string]string{"codebuild": "part"}
	for service := range resourceListings {
		if service != "codebuild" {
			want[service] = "all"
		}
	}
	routes := delegatedToEmulator(&localEmulator{})
	routes.external["ssm"] = true
	if got := routes.EmulatorResources(); !reflect.DeepEqual(got, want) {
		t.Fatalf("%v", got)
	}
	routes.external["lambda"], routes.external["codebuild"] = false, true
	delete(want, "lambda")
	want["codebuild"] = "all"
	delete(routes.external, buildProjectGroup)
	if got := routes.EmulatorResources(); !reflect.DeepEqual(got, want) {
		t.Fatalf("after the delegation changed: %v", got)
	}
	routes.external["codebuild"] = false
	if got := routes.EmulatorResources()["codebuild"]; got != "" {
		t.Errorf("projects of a Tenka service: %s", got)
	}
	var none *ServiceRoutes
	if len(none.EmulatorResources()) != 0 || len(delegatedToEmulator(nil).EmulatorResources()) != 0 {
		t.Error("listed services without an emulator")
	}
}

func TestEmulatorResourcesReportFailures(t *testing.T) {
	const lambda = EmulatorResourcesPath + "lambda?region=us-east-1"
	native := delegatedToEmulator(&localEmulator{})
	native.external["lambda"] = false
	stopped := resourceEmulator(t, nil)
	stopped.host = "127.0.0.1:1"
	roles := EmulatorResourcesPath + "iam?region=us-east-1"
	for name, tc := range map[string]struct {
		routes       *ServiceRoutes
		method, path string
		status       int
		text         string
	}{
		"write":           {delegatedToEmulator(&localEmulator{}), http.MethodPost, lambda, http.StatusMethodNotAllowed, "read-only"},
		"another service": {delegatedToEmulator(&localEmulator{}), http.MethodGet, EmulatorResourcesPath + "ec2?region=us-east-1", http.StatusNotFound, "cannot be listed"},
		"no Region":       {delegatedToEmulator(&localEmulator{}), http.MethodGet, EmulatorResourcesPath + "lambda", http.StatusBadRequest, "Region"},
		"address":         {delegatedToEmulator(&localEmulator{}), http.MethodGet, EmulatorResourcesPath + "lambda?region=us-east-1/x", http.StatusBadRequest, "Region"},
		"Tenka's service": {native, http.MethodGet, lambda, http.StatusConflict, "does not own"},
		"no routes":       {nil, http.MethodGet, lambda, http.StatusConflict, "does not own"},
		"stopped":         {delegatedToEmulator(stopped), http.MethodGet, lambda, http.StatusBadGateway, "unavailable"},
		"refused":         {delegatedToEmulator(resourceEmulator(t, map[string]string{"GET /2015-03-31/functions": "403|secret detail"})), http.MethodGet, lambda, http.StatusBadGateway, "refused ListFunctions: TooManyRequestsException."},
		"refused query": {delegatedToEmulator(resourceEmulator(t, map[string]string{"ListRoles": "403|<R><Error><Code>AccessDenied</Code><Message>secret detail</Message></Error></R>"})),
			http.MethodGet, roles, http.StatusBadGateway, "refused ListRoles: AccessDenied."},
		"unusable code": {delegatedToEmulator(resourceEmulator(t, map[string]string{"ListRoles": "403|<R><Error><Code>secret detail</Code></Error></R>"})),
			http.MethodGet, roles, http.StatusBadGateway, "refused ListRoles."},
		"not JSON": {delegatedToEmulator(resourceEmulator(t, map[string]string{"GET /2015-03-31/functions": "<html>"})), http.MethodGet, lambda, http.StatusBadGateway, "invalid answer"},
	} {
		t.Run(name, func(t *testing.T) {
			status, answer := askResources(tc.routes, tc.method, tc.path)
			text, _ := answer["error"].(string)
			if status != tc.status || !strings.Contains(text, tc.text) || strings.Contains(text, "secret") || strings.Contains(text, "127.0.0.1") || answer["Items"] != nil {
				t.Fatalf("%d %v", status, answer)
			}
		})
	}
}

// An empty table must mean that nothing exists, and not that the answer had
// another form.
func TestEmulatorResourcesNeedAListInTheAnswer(t *testing.T) {
	for service, pages := range map[string]map[string]string{
		"cloudformation": {"DescribeStacks": `<R><DescribeStacksResult/></R>`},
		"iam":            {"ListRoles": `<R><ListRolesResult><IsTruncated>false</IsTruncated></ListRolesResult></R>`},
		"s3":             {"GET /?max-buckets=500": `<R><Owner/></R>`},
		"lambda":         {"GET /2015-03-31/functions": `{}`},
		"dynamodb":       {"ListTables": `{"TableNames":null}`},
		"cognito-idp":    {"ListUserPools": `{}`},
		"codebuild":      {"ListProjects": `{"projects":["bind"]}`, "BatchGetProjects": `{"projectsNotFound":["bind"]}`},
		"states":         {"ListStateMachines": `{}`},
		"logs":           {"DescribeLogGroups": `{}`},
	} {
		status, answer := askResources(delegatedToEmulator(resourceEmulator(t, pages)), http.MethodGet, EmulatorResourcesPath+service+"?region=us-east-1")
		if text, _ := answer["error"].(string); status != http.StatusBadGateway || !strings.Contains(text, "invalid answer") {
			t.Errorf("%s: %d %v", service, status, answer)
		}
	}
	status, answer := askResources(delegatedToEmulator(resourceEmulator(t, map[string]string{"ListProjects": `{}`})), http.MethodGet, EmulatorResourcesPath+"codebuild?region=us-east-1")
	if status != http.StatusBadGateway {
		t.Errorf("no project names: %d %v", status, answer)
	}
}

func TestEmulatorResourcesStopAtTheDisplayLimit(t *testing.T) {
	page := func(count int, next string) string {
		return `{"Functions":[` + strings.TrimSuffix(strings.Repeat(`{"FunctionName":"f"},`, count), ",") + `],"NextMarker":"` + next + `"}`
	}
	for name, tc := range map[string]struct {
		pages     map[string]string
		truncated bool
	}{
		"exactly":      {map[string]string{"GET /2015-03-31/functions": page(resourceItemLimit, "")}, false},
		"more to read": {map[string]string{"GET /2015-03-31/functions": page(resourceItemLimit, "n")}, true},
		"too many":     {map[string]string{"GET /2015-03-31/functions": page(300, "n"), "GET /2015-03-31/functions?Marker=n": page(300, "")}, true},
	} {
		status, answer := askResources(delegatedToEmulator(resourceEmulator(t, tc.pages)), http.MethodGet, EmulatorResourcesPath+"lambda?region=us-east-1")
		if items, _ := answer["Items"].([]any); status != http.StatusOK || len(items) != resourceItemLimit || answer["Truncated"] != tc.truncated {
			t.Errorf("%s: %d, %d items, truncated %v", name, status, len(items), answer["Truncated"])
		}
	}
}

func TestEmulatorResourcesSignForTheRegionOfTheService(t *testing.T) {
	for service, want := range map[string]string{"iam": "us-east-1", "s3": "us-east-1", "lambda": "eu-west-1"} {
		var scope string
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			scope = strings.Split(r.Header.Get("Authorization"), "/")[2]
		}))
		defer server.Close()
		emulator := &localEmulator{host: server.Listener.Addr().String(), key: "EMULATORONLY", secret: "synthetic", transport: server.Client().Transport.(*http.Transport)}
		askResources(delegatedToEmulator(emulator), http.MethodGet, EmulatorResourcesPath+service+"?region=eu-west-1")
		if scope != want {
			t.Errorf("%s is signed for %q", service, scope)
		}
	}
}

func TestEmulatorResourcesStopAtARepeatedToken(t *testing.T) {
	calls := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls++; calls > 2 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, `{"Functions":[],"NextMarker":"n"}`)
	}))
	defer server.Close()
	emulator := &localEmulator{host: server.Listener.Addr().String(), key: "EMULATORONLY", secret: "synthetic", transport: server.Client().Transport.(*http.Transport)}
	status, answer := askResources(delegatedToEmulator(emulator), http.MethodGet, EmulatorResourcesPath+"lambda?region=us-east-1")
	if status != http.StatusBadGateway || calls != 2 {
		t.Fatalf("%d %v after %d calls", status, answer, calls)
	}
}

func TestEmulatorResourcesRefuseAnAnswerOverTheLimit(t *testing.T) {
	const list = `{"Functions":[]}`
	for length, want := range map[int]int{routeObjectLimit: http.StatusOK, routeObjectLimit + 1: http.StatusBadGateway} {
		emulator := resourceEmulator(t, map[string]string{"GET /2015-03-31/functions": list + strings.Repeat(" ", length-len(list))})
		if status, _ := askResources(delegatedToEmulator(emulator), http.MethodGet, EmulatorResourcesPath+"lambda?region=us-east-1"); status != want {
			t.Errorf("%d bytes: %d", length, status)
		}
	}
}
