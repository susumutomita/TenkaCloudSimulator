package aws

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// wireForm is a request as the AWS Emulator receives it: the service and Region
// that it is signed for, then what the protocol of the service consists of.
func wireForm(t *testing.T, r *http.Request) string {
	t.Helper()
	body, err := io.ReadAll(r.Body)
	if err != nil {
		t.Error(err)
	}
	credential, rest, _ := strings.Cut(strings.TrimPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=EMULATORONLY/"), ", SignedHeaders=")
	signed, signature, _ := strings.Cut(rest, ", Signature=")
	scope := strings.Split(credential, "/")
	if len(scope) != 4 || scope[3] != "aws4_request" {
		t.Errorf("signed for %q", credential)
		return ""
	}
	names := strings.Split(signed, ";")
	for _, name := range names {
		if name != "host" && r.Header.Get(name) == "" {
			t.Errorf("signed the header %q without sending it", name)
		}
	}
	for _, name := range []string{"Content-Type", "X-Amz-Date", "X-Amz-Target"} {
		if r.Header.Get(name) != "" && !slices.Contains(names, strings.ToLower(name)) {
			t.Errorf("sent the header %q without signing it", name)
		}
	}
	query := strings.ReplaceAll(r.URL.Query().Encode(), "+", "%20")
	sum := sha256.Sum256(body)
	want := signatureMAC(sdkSignature{service: scope[2], region: scope[1], date: scope[0], scope: credential, headers: signed}, "synthetic",
		r.Header.Get("X-Amz-Date"), r.Method, r.URL.EscapedPath(), query, signedHeaderBlock(r, names), hex.EncodeToString(sum[:]))
	if hex.EncodeToString(want) != signature {
		t.Errorf("wrong signature of %s %s", r.Method, r.URL)
	}
	service, media, target := scope[2]+"@"+scope[1]+" ", r.Header.Get("Content-Type"), r.Header.Get("X-Amz-Target")
	version, isJSON := strings.CutPrefix(media, "application/x-amz-json-")
	switch {
	case isJSON && r.Method == http.MethodPost && r.RequestURI == "/":
		return service + version + " " + target + " " + string(body)
	case media == "application/x-www-form-urlencoded" && target == "" && r.Method == http.MethodPost && r.RequestURI == "/":
		return service + string(body)
	case media == "" && target == "" && r.Method == http.MethodGet && len(body) == 0:
		return service + r.RequestURI
	}
	t.Errorf("no protocol has %s %s with %q and %q", r.Method, r.RequestURI, media, target)
	return ""
}

// resourceEmulator answers the requests that pages names in their wire form.
// Each other request fails the test, and so does a page that nobody reads. An
// answer can start with a status other than 200.
func resourceEmulator(t *testing.T, pages map[string]string) *localEmulator {
	t.Helper()
	unread := maps.Clone(pages)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request := wireForm(t, r)
		answer, ok := pages[request]
		if !ok {
			t.Errorf("unexpected request %s", request)
		}
		delete(unread, request)
		if status, rest, found := strings.Cut(answer, "|"); found {
			w.Header().Set("X-Amzn-ErrorType", "TooManyRequestsException:http://internal.amazon.com/")
			w.WriteHeader(map[string]int{"400": 400, "403": 403, "500": 500}[status])
			answer = rest
		}
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(func() {
		server.Close()
		for request := range unread {
			t.Errorf("nobody asked for %s", request)
		}
	})
	return &localEmulator{host: server.Listener.Addr().String(), key: "EMULATORONLY", secret: "synthetic", transport: server.Client().Transport.(*http.Transport)}
}

// The first request for each list, in its wire form.
const (
	askStacks    = "cloudformation@us-east-1 Action=DescribeStacks&Version=2010-05-15"
	askRoles     = "iam@us-east-1 Action=ListRoles&Version=2010-05-08"
	askBuckets   = "s3@us-east-1 /?max-buckets=500"
	askFunctions = "lambda@us-east-1 /2015-03-31/functions"
	askTables    = "dynamodb@us-east-1 1.0 DynamoDB_20120810.ListTables {}"
	askTable     = "dynamodb@us-east-1 1.0 DynamoDB_20120810.DescribeTable "
	askPools     = `cognito-idp@us-east-1 1.1 AWSCognitoIdentityProviderService.ListUserPools {"MaxResults":60}`
	askProjects  = "codebuild@us-east-1 1.1 CodeBuild_20161006.ListProjects {}"
	askProject   = "codebuild@us-east-1 1.1 CodeBuild_20161006.BatchGetProjects "
	askMachines  = "states@us-east-1 1.0 AWSStepFunctions.ListStateMachines {}"
	askLogGroups = "logs@us-east-1 1.1 Logs_20140328.DescribeLogGroups {}"
)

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
			askStacks: `<R><DescribeStacksResult><Stacks><member><StackId>stack/library</StackId><StackName>library</StackName><StackStatus>CREATE_COMPLETE</StackStatus><CreationTime>` + day + `</CreationTime><Outputs><member><OutputValue>x</OutputValue></member></Outputs></member></Stacks><NextToken>p+2/=</NextToken></DescribeStacksResult></R>`,
			"cloudformation@us-east-1 Action=DescribeStacks&NextToken=p%2B2%2F%3D&Version=2010-05-15": `<R><DescribeStacksResult><Stacks><member><StackId>stack/shelf</StackId><StackName>shelf</StackName><StackStatus>ROLLBACK_COMPLETE</StackStatus><Description>books</Description></member></Stacks></DescribeStacksResult></R>`,
		}, []any{
			map[string]any{"name": "library", "id": "stack/library", "status": "CREATE_COMPLETE", "created": day, "modified": "", "description": ""},
			map[string]any{"name": "shelf", "id": "stack/shelf", "status": "ROLLBACK_COMPLETE", "created": "", "modified": "", "description": "books"},
		}},
		"iam": {map[string]string{
			askRoles: `<R><ListRolesResult><IsTruncated>true</IsTruncated><Marker>m2</Marker><Roles><member><RoleName>reader</RoleName><Path>/desk/</Path><CreateDate>` + day + `</CreateDate></member></Roles></ListRolesResult></R>`,
			"iam@us-east-1 Action=ListRoles&Marker=m2&Version=2010-05-08": `<R><ListRolesResult><IsTruncated>false</IsTruncated><Marker>stale</Marker><Roles><member><RoleName>writer</RoleName><Path>/</Path></member></Roles></ListRolesResult></R>`,
		}, []any{
			map[string]any{"name": "reader", "path": "/desk/", "created": day, "description": ""},
			map[string]any{"name": "writer", "path": "/", "created": "", "description": ""},
		}},
		"s3": {map[string]string{
			askBuckets: `<R><Buckets><Bucket><Name>books</Name><CreationDate>` + day + `</CreationDate><BucketRegion>us-east-1</BucketRegion></Bucket></Buckets><ContinuationToken>c 2</ContinuationToken></R>`,
			"s3@us-east-1 /?continuation-token=c%202&max-buckets=500": `<R><Buckets><Bucket><Name>covers</Name></Bucket></Buckets></R>`,
		}, []any{map[string]any{"name": "books", "region": "us-east-1", "created": day}, map[string]any{"name": "covers", "region": "", "created": ""}}},
		"lambda": {map[string]string{
			askFunctions: `{"Functions":[{"FunctionName":"lend","PackageType":"Zip","Runtime":"python3.13","MemorySize":256,"Timeout":30,"LastModified":"` + day + `","Environment":{"Variables":{"TOKEN":"private"}}}],"NextMarker":"n2"}`,
			"lambda@us-east-1 /2015-03-31/functions?Marker=n2": `{"Functions":[{"FunctionName":"print","PackageType":"Image"}]}`,
		}, []any{
			map[string]any{"name": "lend", "package": "Zip", "runtime": "python3.13", "memory": 256.0, "timeout": 30.0, "modified": day, "description": ""},
			map[string]any{"name": "print", "package": "Image", "runtime": "", "memory": nil, "timeout": nil, "modified": "", "description": ""},
		}},
		"dynamodb": {map[string]string{
			askTables: `{"TableNames":["books","gone"],"LastEvaluatedTableName":"gone"}`,
			`dynamodb@us-east-1 1.0 DynamoDB_20120810.ListTables {"ExclusiveStartTableName":"gone"}`: `{"TableNames":["loans"]}`,
			askTable + `{"TableName":"books"}`: `{"Table":{"TableName":"books","TableStatus":"ACTIVE","ItemCount":7,"CreationDateTime":` + seconds + `.5,"BillingModeSummary":{"BillingMode":"PAY_PER_REQUEST"}}}`,
			askTable + `{"TableName":"gone"}`:  `400|{"__type":"com.amazonaws.dynamodb.v20120810#ResourceNotFoundException"}`,
			askTable + `{"TableName":"loans"}`: `{"Table":{"TableName":"loans","TableStatus":"CREATING","ProvisionedThroughput":{"ReadCapacityUnits":5}}}`,
		}, []any{
			map[string]any{"name": "books", "status": "ACTIVE", "items": 7.0, "billing": "PAY_PER_REQUEST", "created": "2026-12-01T00:00:00.5Z"},
			map[string]any{"name": "loans", "status": "CREATING", "items": nil, "billing": "PROVISIONED", "created": ""},
		}},
		"cognito-idp": {map[string]string{
			askPools: `{"UserPools":[{"Id":"us-east-1_A","Name":"readers","CreationDate":` + seconds + `.123,"LastModifiedDate":` + seconds + `}],"NextToken":"u2"}`,
			`cognito-idp@us-east-1 1.1 AWSCognitoIdentityProviderService.ListUserPools {"MaxResults":60,"NextToken":"u2"}`: `{"UserPools":[{"Id":"us-west-2_C","Name":"western"},{"Id":"us-east-1_B","Name":"readers"}]}`,
		}, []any{
			map[string]any{"name": "readers", "id": "us-east-1_A", "created": "2026-12-01T00:00:00.123Z", "modified": day},
			map[string]any{"name": "readers", "id": "us-east-1_B", "created": "", "modified": ""},
		}},
		"codebuild": {map[string]string{
			askProjects: `{"projects":["gone","bind","cut","west"],"nextToken":"t2"}`,
			`codebuild@us-east-1 1.1 CodeBuild_20161006.ListProjects {"nextToken":"t2"}`: `{"projects":[]}`,
			askProject + `{"names":["gone","bind","cut","west"]}`:                        `{"projectsNotFound":["gone"],"projects":[{"arn":"arn:aws:codebuild:us-west-2:000000000000:project/west","name":"west"},{"arn":"arn:aws:codebuild:us-east-1:000000000000:project/cut","name":"cut","lastModified":` + seconds + `},{"arn":"arn:aws:codebuild:us-east-1:000000000000:project/bind","name":"bind","source":{"type":"S3"},"environment":{"image":"standard:7.0","environmentVariables":[{"name":"K","value":"private"}]},"created":` + seconds + `}]}`,
		}, []any{
			map[string]any{"name": "bind", "source": "S3", "image": "standard:7.0", "modified": "", "description": ""},
			map[string]any{"name": "cut", "source": "", "image": "", "modified": day, "description": ""},
		}},
		"states": {map[string]string{
			askMachines: `{"stateMachines":[{"name":"lending","type":"STANDARD","creationDate":` + seconds + `,"stateMachineArn":"arn:aws:states:us-east-1:000000000000:stateMachine:lending"}],"nextToken":"s2"}`,
			`states@us-east-1 1.0 AWSStepFunctions.ListStateMachines {"nextToken":"s2"}`: `{"stateMachines":[]}`,
		}, []any{map[string]any{"name": "lending", "type": "STANDARD", "created": day, "arn": "arn:aws:states:us-east-1:000000000000:stateMachine:lending"}}},
		"logs": {map[string]string{
			askLogGroups: `{"logGroups":[{"arn":"arn:aws:logs:us-east-1:000000000000:log-group:/desk:*","logGroupName":"/desk","retentionInDays":30,"storedBytes":0,"creationTime":` + seconds + `045}],"nextToken":"l2"}`,
			`logs@us-east-1 1.1 Logs_20140328.DescribeLogGroups {"nextToken":"l2"}`: `{"logGroups":[{"arn":"arn:aws:logs:eu-west-1:000000000000:log-group:/west:*","logGroupName":"/west"},{"arn":"arn:aws:logs:us-east-1:000000000000:log-group:/door:*","logGroupName":"/door"}]}`,
		}, []any{
			map[string]any{"name": "/desk", "retention": 30.0, "bytes": 0.0, "created": "2026-12-01T00:00:00.045Z"},
			map[string]any{"name": "/door", "retention": 0.0, "bytes": nil, "created": ""},
		}},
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
		"unknown Region":  {delegatedToEmulator(&localEmulator{}), http.MethodGet, EmulatorResourcesPath + "lambda?region=zz-invalid-9", http.StatusBadRequest, "Region"},
		"two Regions":     {delegatedToEmulator(&localEmulator{}), http.MethodGet, lambda + "&region=eu-west-1", http.StatusBadRequest, "Region"},
		"unreadable part": {delegatedToEmulator(&localEmulator{}), http.MethodGet, lambda + "&region=%zz", http.StatusBadRequest, "Region"},
		"Tenka's service": {native, http.MethodGet, lambda, http.StatusConflict, "does not own"},
		"no routes":       {nil, http.MethodGet, lambda, http.StatusConflict, "does not own"},
		"stopped":         {delegatedToEmulator(stopped), http.MethodGet, lambda, http.StatusBadGateway, "unavailable"},
		"refused":         {delegatedToEmulator(resourceEmulator(t, map[string]string{askFunctions: "403|secret detail"})), http.MethodGet, lambda, http.StatusBadGateway, "refused ListFunctions: TooManyRequestsException."},
		"refused query": {delegatedToEmulator(resourceEmulator(t, map[string]string{askRoles: "403|<R><Error><Code>AccessDenied</Code><Message>secret detail</Message></Error></R>"})),
			http.MethodGet, roles, http.StatusBadGateway, "refused ListRoles: AccessDenied."},
		"unusable code": {delegatedToEmulator(resourceEmulator(t, map[string]string{askRoles: "403|<R><Error><Code>secret detail</Code></Error></R>"})),
			http.MethodGet, roles, http.StatusBadGateway, "refused ListRoles."},
		"not JSON": {delegatedToEmulator(resourceEmulator(t, map[string]string{askFunctions: "<html>"})), http.MethodGet, lambda, http.StatusBadGateway, "invalid answer"},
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

// An empty table must mean that nothing exists, and a row must be a resource.
// Every other form of an answer is an error.
func TestEmulatorResourcesNeedACompleteAnswer(t *testing.T) {
	const roles, book, bind = `<R><ListRolesResult>%s</ListRolesResult></R>`, askTable + `{"TableName":"books"}`, askProject + `{"names":["bind"]}`
	for service, answers := range map[string][]map[string]string{
		"cloudformation": {{askStacks: `<R><DescribeStacksResult/></R>`},
			{askStacks: `<R><DescribeStacksResult><Stacks><member><StackId>stack/x</StackId></member></Stacks></DescribeStacksResult></R>`},
			{askStacks: `<R><DescribeStacksResult><Stacks><member><StackName>x</StackName></member></Stacks></DescribeStacksResult></R>`}},
		"iam": {{askRoles: fmt.Sprintf(roles, `<IsTruncated>false</IsTruncated>`)}, {askRoles: fmt.Sprintf(roles, `<Roles/><IsTruncated>true</IsTruncated>`)},
			{askRoles: fmt.Sprintf(roles, `<Roles><member/></Roles>`)}},
		"s3":     {{askBuckets: `<R><Owner/></R>`}, {askBuckets: `<R><Buckets><Bucket><Name/></Bucket></Buckets></R>`}},
		"lambda": {{askFunctions: `{}`}, {askFunctions: `{"Functions":[{}]}`}, {askFunctions: `{"Functions":[null]}`}},
		"dynamodb": {{askTables: `{"TableNames":null}`}, {askTables: `{"TableNames":[""]}`},
			{askTables: `{"TableNames":["books"]}`, book: `{}`}, {askTables: `{"TableNames":["books"]}`, book: `{"Table":{"TableName":"loans"}}`}},
		"cognito-idp": {{askPools: `{}`}, {askPools: `{"UserPools":[{"Id":"us-east-1_A"}]}`}, {askPools: `{"UserPools":[{"Name":"readers"}]}`}},
		"codebuild": {{askProjects: `{}`}, {askProjects: `{"projects":[""]}`},
			{askProjects: `{"projects":["bind"]}`, bind: `{"projectsNotFound":["bind"]}`},
			{askProjects: `{"projects":["bind"]}`, bind: `{"projects":[]}`},
			{askProjects: `{"projects":["bind"]}`, bind: `{"projects":[{"name":"other"}]}`},
			{askProjects: `{"projects":["bind"]}`, bind: `{"projects":[{"name":"bind"},{"name":"other"}]}`},
			{askProjects: `{"projects":["bind"]}`, bind: `{"projects":[{"name":"bind"}],"projectsNotFound":["bind"]}`},
			{askProjects: `{"projects":["bind"]}`, bind: `{"projects":[{"name":"bind"}]}`},
			{askProjects: `{"projects":["bind","bind"]}`, askProject + `{"names":["bind","bind"]}`: `{"projects":[{"name":"bind"},{"name":"other"}]}`}},
		"states": {{askMachines: `{}`}, {askMachines: `{"stateMachines":[{"name":"lending"}]}`}, {askMachines: `{"stateMachines":[{"stateMachineArn":"arn"}]}`}},
		"logs":   {{askLogGroups: `{}`}, {askLogGroups: `{"logGroups":[{"arn":"arn:aws:logs:us-east-1:000000000000:log-group::*"}]}`}, {askLogGroups: `{"logGroups":[{"logGroupName":"/desk"}]}`}},
	} {
		for _, pages := range answers {
			status, answer := askResources(delegatedToEmulator(resourceEmulator(t, pages)), http.MethodGet, EmulatorResourcesPath+service+"?region=us-east-1")
			if text, _ := answer["error"].(string); status != http.StatusBadGateway || !strings.Contains(text, "invalid answer") {
				t.Errorf("%s with %v: %d %v", service, pages, status, answer)
			}
		}
	}
}

// functionPage is a page of the function list. name begins the names on it.
func functionPage(name string, count int, next string) string {
	functions := make([]string, count)
	for i := range functions {
		functions[i] = fmt.Sprintf(`{"FunctionName":"%s%d"}`, name, i)
	}
	return `{"Functions":[` + strings.Join(functions, ",") + `],"NextMarker":"` + next + `"}`
}

func TestEmulatorResourcesStopAtTheDisplayLimit(t *testing.T) {
	const second = askFunctions + "?Marker=n"
	for name, tc := range map[string]struct {
		pages     map[string]string
		truncated bool
	}{
		"exactly":      {map[string]string{askFunctions: functionPage("a", resourceItemLimit, "")}, false},
		"more to read": {map[string]string{askFunctions: functionPage("a", resourceItemLimit, "n")}, true},
		"too many":     {map[string]string{askFunctions: functionPage("a", 300, "n"), second: functionPage("b", 201, "")}, true},
		"in two pages": {map[string]string{askFunctions: functionPage("a", 300, "n"), second: functionPage("b", 200, "")}, false},
	} {
		status, answer := askResources(delegatedToEmulator(resourceEmulator(t, tc.pages)), http.MethodGet, EmulatorResourcesPath+"lambda?region=us-east-1")
		if items, _ := answer["Items"].([]any); status != http.StatusOK || len(items) != resourceItemLimit || answer["Truncated"] != tc.truncated {
			t.Errorf("%s: %d, %d items, truncated %v", name, status, len(items), answer["Truncated"])
		}
	}
}

// A description that the console could not show must not cost a call, or fail
// the list. A deleted resource makes room for one more.
func TestEmulatorResourcesDescribeOnlyWhatTheyShow(t *testing.T) {
	names := func(from, to int) string {
		quoted := make([]string, 0, to-from)
		for i := from; i < to; i++ {
			quoted = append(quoted, fmt.Sprintf(`"n%d"`, i))
		}
		return strings.Join(quoted, ",")
	}
	projects := func(from, to int) string {
		const project = `{"arn":"arn:aws:codebuild:us-east-1:000000000000:project/n","name":`
		return project + strings.ReplaceAll(names(from, to), ",", `},`+project) + `}`
	}
	tables := map[string]string{askTables: `{"TableNames":[` + names(0, resourceItemLimit+2) + `]}`}
	for i := range resourceItemLimit + 1 {
		table := fmt.Sprintf(`{"TableName":"n%d"}`, i)
		tables[askTable+table] = `{"Table":` + table + `}`
	}
	tables[askTable+`{"TableName":"n0"}`] = `400|{"__type":"ResourceNotFoundException"}`
	for service, pages := range map[string]map[string]string{
		"dynamodb": tables,
		"codebuild": {
			askProjects: `{"projects":[` + names(0, resourceItemLimit+2) + `]}`,
			askProject + `{"names":[` + names(0, resourceItemLimit) + `]}`: `{"projects":[` + projects(1, resourceItemLimit) + `],"projectsNotFound":["n0"]}`,
			askProject + `{"names":["n500"]}`:                              `{"projects":[` + projects(500, 501) + `]}`,
		},
	} {
		status, answer := askResources(delegatedToEmulator(resourceEmulator(t, pages)), http.MethodGet, EmulatorResourcesPath+service+"?region=us-east-1")
		items, _ := answer["Items"].([]any)
		if status != http.StatusOK || len(items) != resourceItemLimit || answer["Truncated"] != true || items[resourceItemLimit-1].(map[string]any)["name"] != "n500" {
			t.Errorf("%s: %d, %d items, truncated %v, error %v", service, status, len(items), answer["Truncated"], answer["error"])
		}
	}
}

// The AWS Emulator keeps only its part of a composite stack. That part can be
// complete while Tenka still has to make or remove its own.
func TestEmulatorResourcesDoNotCallAnUnfinishedStackComplete(t *testing.T) {
	stack := func(name string) string {
		return `<member><StackId>stack/` + name + `</StackId><StackName>` + name + `</StackName><StackStatus>CREATE_COMPLETE</StackStatus></member>`
	}
	routes := delegatedToEmulator(resourceEmulator(t, map[string]string{
		askStacks: `<R><DescribeStacksResult><Stacks>` + stack("done") + stack("failed") + stack("created") + stack("plain") + stack("west") + `</Stacks></DescribeStacksResult></R>`,
	}))
	routes.stacks = &routedStacks{plans: map[string]*routedPlan{
		"1": {region: "us-east-1", id: "stack/done", created: "now"},
		"2": {region: "us-east-1", id: "stack/failed", created: "now", failed: true},
		"3": {region: "us-east-1", id: "stack/created"},
		"4": {region: "us-east-1", id: "stack/missing", failed: true},
		"5": {region: "us-west-2", id: "stack/west", failed: true},
	}}
	_, answer := askResources(routes, http.MethodGet, EmulatorResourcesPath+"cloudformation?region=us-east-1")
	got := map[string]any{}
	items, _ := answer["Items"].([]any)
	for _, item := range items {
		got[item.(map[string]any)["name"].(string)] = item.(map[string]any)["status"]
	}
	const complete, incomplete = "CREATE_COMPLETE", "INCOMPLETE"
	if want := map[string]any{"done": complete, "failed": incomplete, "created": incomplete, "plain": complete, "west": complete}; !reflect.DeepEqual(got, want) {
		t.Errorf("%v", got)
	}
	soon, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	if _, err := routes.stacks.mu.write(soon); err != nil {
		t.Error("the list kept the lock of the composite stacks")
	}
}

// A call that changes a composite stack holds the lock until the stack has
// both parts, so a list read in the meantime would show only one of them.
func TestAListOfStacksWaitsForAChange(t *testing.T) {
	var reads atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reads.Add(1)
		_, _ = io.WriteString(w, `<R><DescribeStacksResult><Stacks/></DescribeStacksResult></R>`)
	}))
	defer server.Close()
	routes := delegatedToEmulator(&localEmulator{host: server.Listener.Addr().String(), key: "EMULATORONLY", secret: "synthetic", transport: server.Client().Transport.(*http.Transport)})
	routes.stacks = &routedStacks{}
	finish, err := routes.stacks.mu.write(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// The time for a list ends the wait too.
	short, stop := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer stop()
	w := httptest.NewRecorder()
	routes.ServeEmulatorResources(w, httptest.NewRequestWithContext(short, http.MethodGet, EmulatorResourcesPath+"cloudformation?region=us-east-1", nil))
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "still changing") {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	status := make(chan int)
	go func() {
		code, _ := askResources(routes, http.MethodGet, EmulatorResourcesPath+"cloudformation?region=us-east-1")
		status <- code
	}()
	select {
	case <-status:
		t.Error("the list did not wait")
	case <-time.After(50 * time.Millisecond):
	}
	if reads.Load() != 0 {
		t.Error("the list was read during the change")
	}
	finish()
	if code := <-status; code != http.StatusOK || reads.Load() != 1 {
		t.Errorf("%d after %d reads", code, reads.Load())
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

// A token that comes back would lead through the same pages again.
func TestEmulatorResourcesStopAtARepeatedToken(t *testing.T) {
	page := func(token string) string { return askFunctions + "?Marker=" + token }
	for name, pages := range map[string]map[string]string{
		"at once":      {askFunctions: functionPage("a", 0, "a"), page("a"): functionPage("b", 0, "a")},
		"in a circle":  {askFunctions: functionPage("a", 1, "a"), page("a"): functionPage("b", 1, "b"), page("b"): functionPage("c", 1, "a")},
		"at the limit": {askFunctions: functionPage("a", 250, "a"), page("a"): functionPage("b", 250, "a")},
	} {
		status, answer := askResources(delegatedToEmulator(resourceEmulator(t, pages)), http.MethodGet, EmulatorResourcesPath+"lambda?region=us-east-1")
		if text, _ := answer["error"].(string); status != http.StatusBadGateway || !strings.Contains(text, "invalid answer") {
			t.Errorf("%s: %d %v", name, status, answer["error"])
		}
	}
}

func TestEmulatorResourcesEndWithTheRequest(t *testing.T) {
	leave, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls++; calls == 2 {
			cancel()
			<-r.Context().Done()
			return
		}
		_, _ = io.WriteString(w, functionPage("a", 1, "a"))
	}))
	defer server.Close()
	routes := delegatedToEmulator(&localEmulator{host: server.Listener.Addr().String(), key: "EMULATORONLY", secret: "synthetic", transport: server.Client().Transport.(*http.Transport)})
	w := httptest.NewRecorder()
	routes.ServeEmulatorResources(w, httptest.NewRequestWithContext(leave, http.MethodGet, EmulatorResourcesPath+"lambda?region=us-east-1", nil))
	if w.Code != http.StatusBadGateway || calls != 2 {
		t.Errorf("%d after %d calls", w.Code, calls)
	}
}

func TestEmulatorResourcesHaveOneDeadlineForAllPages(t *testing.T) {
	limit := resourceDeadline
	resourceDeadline = 200 * time.Millisecond
	defer func() { resourceDeadline = limit }()
	calls := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(20 * time.Millisecond)
		next := ""
		if calls++; calls < 50 {
			next = fmt.Sprint("page", calls)
		}
		_, _ = io.WriteString(w, functionPage("a", 1, next))
	}))
	defer server.Close()
	routes := delegatedToEmulator(&localEmulator{host: server.Listener.Addr().String(), key: "EMULATORONLY", secret: "synthetic", transport: server.Client().Transport.(*http.Transport)})
	if status, _ := askResources(routes, http.MethodGet, EmulatorResourcesPath+"lambda?region=us-east-1"); status != http.StatusBadGateway || calls == 50 {
		t.Errorf("%d after %d calls", status, calls)
	}
}

func TestEmulatorResourcesRefuseAnAnswerOverTheLimit(t *testing.T) {
	const list = `{"Functions":[]}`
	for length, want := range map[int]int{routeObjectLimit: http.StatusOK, routeObjectLimit + 1: http.StatusBadGateway} {
		emulator := resourceEmulator(t, map[string]string{askFunctions: list + strings.Repeat(" ", length-len(list))})
		if status, _ := askResources(delegatedToEmulator(emulator), http.MethodGet, EmulatorResourcesPath+"lambda?region=us-east-1"); status != want {
			t.Errorf("%d bytes: %d", length, status)
		}
	}
}
