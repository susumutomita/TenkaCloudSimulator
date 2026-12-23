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
	authorization, own := strings.CutPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=EMULATORONLY/")
	if !own {
		t.Errorf("signed by %q", authorization)
	}
	credential, rest, _ := strings.Cut(authorization, ", SignedHeaders=")
	signed, signature, _ := strings.Cut(rest, ", Signature=")
	scope := strings.Split(credential, "/")
	if len(scope) != 4 || scope[3] != "aws4_request" {
		t.Errorf("signed for %q", credential)
		return ""
	}
	// What has to be signed follows from the protocol, not from what the sender
	// chose to send.
	required := "host;x-amz-content-sha256;x-amz-date"
	switch media := r.Header.Get("Content-Type"); {
	case strings.HasPrefix(media, "application/x-amz-json-"):
		required = "content-type;" + required + ";x-amz-target"
	case media != "":
		required = "content-type;" + required
	}
	if signed != required {
		t.Errorf("signed %q, want %q", signed, required)
	}
	names := strings.Split(signed, ";")
	for _, name := range names {
		if name != "host" && r.Header.Get(name) == "" {
			t.Errorf("signed the header %q without sending it", name)
		}
	}
	if stamp, err := time.Parse("20060102T150405Z", r.Header.Get("X-Amz-Date")); err != nil || stamp.Format("20060102") != scope[0] {
		t.Errorf("signed for %s at %q", scope[0], r.Header.Get("X-Amz-Date"))
	}
	query := strings.ReplaceAll(r.URL.Query().Encode(), "+", "%20")
	sum := sha256.Sum256(body)
	if r.Header.Get("X-Amz-Content-Sha256") != hex.EncodeToString(sum[:]) {
		t.Errorf("another body than %s has the hash that was sent", body)
	}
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
// Each other request fails the test, and so do a page that nobody reads and one
// that is read twice. An answer can start with a status other than 200.
func resourceEmulator(t *testing.T, pages map[string]string) *localEmulator {
	t.Helper()
	unread := maps.Clone(pages)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request := wireForm(t, r)
		answer := pages[request]
		if _, ok := unread[request]; !ok {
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
	const arn = "arn:aws:cloudformation:us-east-1:000000000000:stack/"
	for service, tc := range map[string]struct {
		pages map[string]string
		want  []any
	}{
		"cloudformation": {map[string]string{
			askStacks: `<R><DescribeStacksResult><Stacks><member><StackId>` + arn + `library/1</StackId><StackName>library</StackName><StackStatus>CREATE_COMPLETE</StackStatus><CreationTime>` + day + `</CreationTime><Outputs><member><OutputValue>x</OutputValue></member></Outputs></member></Stacks><NextToken>p+2/=</NextToken></DescribeStacksResult></R>`,
			"cloudformation@us-east-1 Action=DescribeStacks&NextToken=p%2B2%2F%3D&Version=2010-05-15": `<R><DescribeStacksResult><Stacks><member><StackId>` + arn + `shelf/2</StackId><StackName>shelf</StackName><StackStatus>ROLLBACK_COMPLETE</StackStatus><Description>books</Description></member></Stacks></DescribeStacksResult></R>`,
		}, []any{
			map[string]any{"name": "library", "id": arn + "library/1", "status": "CREATE_COMPLETE", "created": day, "modified": "", "description": ""},
			map[string]any{"name": "shelf", "id": arn + "shelf/2", "status": "ROLLBACK_COMPLETE", "created": "", "modified": "", "description": "books"},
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
		// In another Region the same resources have its name in every request, ID
		// and ARN. Only a service without Regions is still asked in us-east-1.
		for _, region := range []string{"us-east-1", "eu-west-1"} {
			t.Run(service+" in "+region, func(t *testing.T) {
				move := func(text string) string {
					if region == "us-east-1" || service == "iam" || service == "s3" {
						return text
					}
					return strings.NewReplacer("us-east-1", region, region, "us-east-1").Replace(text)
				}
				pages := map[string]string{}
				for request, answer := range tc.pages {
					pages[move(request)] = move(answer)
				}
				var want []any
				rows, _ := json.Marshal(tc.want)
				_ = json.Unmarshal([]byte(move(string(rows))), &want)
				status, answer := askResources(delegatedToEmulator(resourceEmulator(t, pages)), http.MethodGet, EmulatorResourcesPath+service+"?region="+region)
				if status != http.StatusOK || !reflect.DeepEqual(answer, map[string]any{"Service": service, "Region": region, "Items": want, "Truncated": false}) {
					t.Fatalf("%d %v\nwant %v", status, answer, want)
				}
			})
		}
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
			{askStacks: `<R><DescribeStacksResult><Stacks><Stack><StackName>desk</StackName></Stack></Stacks></DescribeStacksResult></R>`},
			{askStacks: `<R><DescribeStacksResult><Stacks>invalid</Stacks></DescribeStacksResult></R>`},
			{askStacks: `<R><DescribeStacksResult><Stacks/></DescribeStacksResult></R><cut`},
			{askStacks: `<R><DescribeStacksResult><Stacks><!bad <member/>></Stacks></DescribeStacksResult></R>`},
			{askStacks: `<R><DescribeStacksResult><Stacks><member><StackId>arn:aws:cloudformation:us-east-1:000000000000:stack/x/1</StackId></member></Stacks></DescribeStacksResult></R>`},
			{askStacks: `<R><DescribeStacksResult><Stacks><member><StackName>x</StackName></member></Stacks></DescribeStacksResult></R>`}},
		"iam": {{askRoles: fmt.Sprintf(roles, `<Roles><Role><RoleName>desk</RoleName></Role></Roles>`)}, {askRoles: fmt.Sprintf(roles, `<Roles>invalid</Roles>`)},
			{askRoles: fmt.Sprintf(roles, `<Roles/>`) + `<cut`}, {askRoles: fmt.Sprintf(roles, `<Roles/>`) + `invalid`}, {askRoles: fmt.Sprintf(roles, `<Roles/>`) + `<R/>`},
			{askRoles: fmt.Sprintf(roles, `<IsTruncated>false</IsTruncated>`)}, {askRoles: fmt.Sprintf(roles, `<Roles/><IsTruncated>true</IsTruncated>`)},
			{askRoles: fmt.Sprintf(roles, `<Roles><member/></Roles>`)}},
		"s3": {{askBuckets: `<R><Buckets><member><Name>desk</Name></member></Buckets></R>`}, {askBuckets: `<R><Buckets>invalid</Buckets></R>`}, {askBuckets: `<R><Buckets/></R><cut`},
			{askBuckets: `<R><Owner/></R>`}, {askBuckets: `<R><Buckets><Bucket><Name/></Bucket></Buckets></R>`}},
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

// An identity that does not say where its resource is, or that names another
// resource than the one listed, is no reason to skip the row or to show it.
func TestEmulatorResourcesNeedTheIdentityOfTheResource(t *testing.T) {
	pool := func(id string) map[string]string {
		return map[string]string{askPools: `{"UserPools":[{"Id":"` + id + `","Name":"readers"}]}`}
	}
	named := func(name, arn, second string) map[string]string {
		return map[string]string{askLogGroups: `{"logGroups":[{"arn":"` + arn + `","logGroupArn":"` + second + `","logGroupName":"` + name + `"}]}`}
	}
	group := func(arn string) map[string]string {
		return map[string]string{askLogGroups: `{"logGroups":[{"arn":"` + arn + `","logGroupName":"/desk"}]}`}
	}
	project := func(arn string) map[string]string {
		return map[string]string{askProjects: `{"projects":["bind"]}`, askProject + `{"names":["bind"]}`: `{"projects":[{"name":"bind","arn":"` + arn + `"}]}`}
	}
	machine := func(arn string) map[string]string {
		return map[string]string{askMachines: `{"stateMachines":[{"name":"lending","stateMachineArn":"` + arn + `"}]}`}
	}
	stack := func(id string) map[string]string {
		return map[string]string{askStacks: `<R><DescribeStacksResult><Stacks><member><StackId>` + id + `</StackId><StackName>desk</StackName></member></Stacks></DescribeStacksResult></R>`}
	}
	const account = ":000000000000:"
	for service, answers := range map[string][]map[string]string{
		"cloudformation": {stack("desk"), stack("stack/desk/1"),
			stack("arn:aws:cloudformation:us-east-1" + account + "stack/desk"),
			stack("arn:aws:cloudformation:us-east-1" + account + "stack/desk/"),
			stack("arn:aws:cloudformation:us-east-1" + account + "stack/other/1"),
			stack("arn:aws:cloudformation:us-east-1" + account + "stack/desk/1/2"),
			stack("arn:aws:cloudformation:us-east-1" + account + "stack/desk/1 "),
			stack("arn:aws:cloudformation:us-east-1" + account + "stack/desk/1&#10;"),
			stack("arn:aws:cloudformation:us-east-1" + account + "stack/desk/1:part"),
			{askStacks: `<R><DescribeStacksResult><Stacks><member><StackId>arn:aws:cloudformation:us-east-1:000000000000:stack/desk/nested/1</StackId><StackName>desk/nested</StackName></member></Stacks></DescribeStacksResult></R>`},
			stack("arn:aws:cloudformation:us-west-2" + account + "stack/desk/1"),
			stack("arn:aws:cloudformation:us-east-1" + account + "changeSet/desk/1")},
		"cognito-idp": {pool("malformed"), pool("us-east-1"), pool("us-east-1_"), pool("_AbCdEf123"), pool("here_AbCdEf123"), pool("us-east-1_a/b")},
		"logs": {group("broken"), group("a:b:c:us-east-1:e"),
			group("arn:aws:logs:" + account + "log-group:/desk"),
			group("arn:aws:logs:here" + account + "log-group:/desk"),
			group("arn:aws:logs:us-east-1::log-group:/desk"),
			group("arn::logs:us-east-1" + account + "log-group:/desk"),
			group("arn: :logs:us-east-1" + account + "log-group:/desk"),
			group("arn:aws-cn:logs:us-east-1" + account + "log-group:/desk"),
			group("arn:other:logs:cn-north-1" + account + "log-group:/desk"),
			group("arn:awsome:logs:cn-north-1" + account + "log-group:/desk"),
			group("arn:aws:logs:cn-north-1" + account + "log-group:/desk"),
			group("arn:aws-cn:logs:us-gov-west-1" + account + "log-group:/desk"),
			group("arn:aws-cn:logs:us-east-2" + account + "log-group:/desk"),
			named("/desk:log-stream:run", "arn:aws:logs:us-east-1"+account+"log-group:/desk:log-stream:run", ""),
			named("/desk", "arn:aws:logs:us-east-1"+account+"log-group:/desk:*", "arn:aws:logs:us-west-2"+account+"log-group:/desk"),
			named("/desk", "arn:aws:logs:us-east-1"+account+"log-group:/desk:*", "arn:aws:logs:us-east-1"+account+"log-group:/shelf"),
			group("arn:aws-:logs:cn-north-1" + account + "log-group:/desk"),
			group("urn:aws:logs:us-east-1" + account + "log-group:/desk"),
			group("arn:aws:s3:us-east-1" + account + "log-group:/desk"),
			group("arn:aws:logs:us-east-1" + account + "log-group:/other:*"),
			group("arn:aws:logs:us-east-1" + account + "log-group:/desk:other")},
		"codebuild": {project("bad"), project("arn:aws:codebuild:us-east-1" + account + "project/other"),
			project("arn:aws:codebuild:us-west-2" + account + "project/other"),
			project("arn:aws-cn:codebuild:eu-west-1" + account + "project/bind"),
			project("arn:aws:codebuild:us-east-1" + account + "build/bind"),
			{askProjects: `{"projects":["bind/1"]}`, askProject + `{"names":["bind/1"]}`: `{"projects":[{"name":"bind/1","arn":"arn:aws:codebuild:us-east-1:000000000000:project/bind/1"}]}`}},
		"states": {machine("arn:aws:states:us-east-1" + account + "stateMachine:other"),
			machine("arn:aws:states:us-west-2" + account + "stateMachine:lending"),
			machine("arn:aws-cn:states:us-east-1" + account + "stateMachine:lending"),
			machine("arn:aws:states:us-east-1" + account + "activity:lending"),
			{askMachines: `{"stateMachines":[{"name":"lend\u0085ing","stateMachineArn":"arn:aws:states:us-east-1:000000000000:stateMachine:lend\u0085ing"}]}`},
			{askMachines: `{"stateMachines":[{"name":"lending:1","stateMachineArn":"arn:aws:states:us-east-1:000000000000:stateMachine:lending:1"}]}`}},
	} {
		for _, pages := range answers {
			status, answer := askResources(delegatedToEmulator(resourceEmulator(t, pages)), http.MethodGet, EmulatorResourcesPath+service+"?region=us-east-1")
			if text, _ := answer["error"].(string); status != http.StatusBadGateway || !strings.Contains(text, "invalid answer") {
				t.Errorf("%s with %v: %d %v", service, pages, status, answer)
			}
		}
	}
	// A resource of another Region is skipped, also of one that the simulator
	// does not offer. A log group's ARN can end without the wildcard.
	for service, tc := range map[string]struct {
		pages map[string]string
		rows  int
	}{
		"a pool elsewhere":      {pool("us-gov-west-1_AbCdEf123"), 0},
		"a project elsewhere":   {project("arn:aws-cn:codebuild:cn-north-1" + account + "project/bind"), 0},
		"a group with two ARNs": {named("/desk", "arn:aws:logs:us-east-1"+account+"log-group:/desk:*", "arn:aws:logs:us-east-1"+account+"log-group:/desk"), 1},
		"a machine of a team":   {map[string]string{askMachines: `{"stateMachines":[{"name":"貸出.v2+a","stateMachineArn":"arn:aws:states:us-east-1:000000000000:stateMachine:貸出.v2+a"},{"name":"👩\u200d💻-flow","stateMachineArn":"arn:aws:states:us-east-1:000000000000:stateMachine:👩\u200d💻-flow"}]}`}, 2},
		"a group in Ohio":       {group("arn:aws:logs:us-east-2" + account + "log-group:/desk"), 0},
		"a group elsewhere":     {group("arn:aws-us-gov:logs:us-gov-west-1" + account + "log-group:/desk"), 0},
		"a group without :*":    {group("arn:aws:logs:us-east-1" + account + "log-group:/desk"), 1},
	} {
		name := map[string]string{"a pool elsewhere": "cognito-idp", "a project elsewhere": "codebuild", "a group in Ohio": "logs", "a group with two ARNs": "logs", "a machine of a team": "states", "a group elsewhere": "logs", "a group without :*": "logs"}[service]
		status, answer := askResources(delegatedToEmulator(resourceEmulator(t, tc.pages)), http.MethodGet, EmulatorResourcesPath+name+"?region=us-east-1")
		if items, ok := answer["Items"].([]any); status != http.StatusOK || !ok || len(items) != tc.rows {
			t.Errorf("%s: %d %v", service, status, answer)
		}
	}
}

// The order of a page that has been read does not decide whether the list says
// that there is more.
func TestEmulatorResourcesDoNotCountAForeignResourceAsLeftOut(t *testing.T) {
	poolPage := func(regions []string, from int) string {
		pools := make([]string, len(regions))
		for i, region := range regions {
			pools[i] = fmt.Sprintf(`{"Id":"%s_%d","Name":"p"}`, region, from+i)
		}
		return `{"UserPools":[` + strings.Join(pools, ",") + `]}`
	}
	east := slices.Repeat([]string{"us-east-1"}, resourceItemLimit)
	for name, tc := range map[string]struct {
		regions   []string
		truncated bool
	}{
		"a foreign pool last":  {append(slices.Clone(east), "us-west-2"), false},
		"a foreign pool first": {append([]string{"us-west-2"}, east...), false},
		"one local pool more":  {append(slices.Clone(east), "us-east-1"), true},
	} {
		status, answer := askResources(delegatedToEmulator(resourceEmulator(t, map[string]string{askPools: poolPage(tc.regions, 0)})), http.MethodGet, EmulatorResourcesPath+"cognito-idp?region=us-east-1")
		if items, _ := answer["Items"].([]any); status != http.StatusOK || len(items) != resourceItemLimit || answer["Truncated"] != tc.truncated {
			t.Errorf("%s: %d, %d items, truncated %v", name, status, len(items), answer["Truncated"])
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
		described := make([]string, 0, to-from)
		for i := from; i < to; i++ {
			described = append(described, fmt.Sprintf(`{"arn":"arn:aws:codebuild:us-east-1:000000000000:project/n%d","name":"n%d"}`, i, i))
		}
		return strings.Join(described, ",")
	}
	tables := map[string]string{askTables: `{"TableNames":[` + names(0, resourceItemLimit+2) + `]}`}
	for i := range resourceItemLimit + 1 {
		table := fmt.Sprintf(`{"TableName":"n%d"}`, i)
		tables[askTable+table] = `{"Table":` + table + `}`
	}
	tables[askTable+`{"TableName":"n0"}`] = `400|{"__type":"ResourceNotFoundException"}`
	// One BatchGetProjects call takes at most 100 names.
	builds := map[string]string{
		askProjects: `{"projects":[` + names(0, resourceItemLimit+2) + `]}`,
		askProject + `{"names":[` + names(0, 100) + `]}`: `{"projects":[` + projects(1, 100) + `],"projectsNotFound":["n0"]}`,
		askProject + `{"names":["n500"]}`:                `{"projects":[` + projects(500, 501) + `]}`,
	}
	for from := 100; from < resourceItemLimit; from += 100 {
		builds[askProject+`{"names":[`+names(from, from+100)+`]}`] = `{"projects":[` + projects(from, from+100) + `]}`
	}
	for service, pages := range map[string]map[string]string{"dynamodb": tables, "codebuild": builds} {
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
		return `<member><StackId>arn:aws:cloudformation:us-east-1:000000000000:stack/` + name + `/1</StackId><StackName>` + name + `</StackName><StackStatus>CREATE_COMPLETE</StackStatus></member>`
	}
	routes := delegatedToEmulator(resourceEmulator(t, map[string]string{
		askStacks: `<R><DescribeStacksResult><Stacks>` + stack("done") + stack("failed") + stack("created") + stack("plain") + stack("west") + `</Stacks></DescribeStacksResult></R>`,
	}))
	routes.stacks = &routedStacks{plans: map[string]*routedPlan{
		"1": {region: "us-east-1", id: "arn:aws:cloudformation:us-east-1:000000000000:stack/done/1", created: "now"},
		"2": {region: "us-east-1", id: "arn:aws:cloudformation:us-east-1:000000000000:stack/failed/1", created: "now", failed: true},
		"3": {region: "us-east-1", id: "arn:aws:cloudformation:us-east-1:000000000000:stack/created/1"},
		"4": {region: "us-east-1", id: "arn:aws:cloudformation:us-east-1:000000000000:stack/missing/1", failed: true},
		"5": {region: "us-west-2", id: "arn:aws:cloudformation:us-east-1:000000000000:stack/west/1", failed: true},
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
}

// changeLocks are the lists that wait for a change, and the lock of the change.
var changeLocks = map[string]struct {
	empty string
	lock  func(*ServiceRoutes) *gate
}{
	"cloudformation": {`<R><DescribeStacksResult><Stacks/></DescribeStacksResult></R>`, func(r *ServiceRoutes) *gate { return &r.stacks.mu }},
	"cognito-idp":    {`{"UserPools":[]}`, func(r *ServiceRoutes) *gate { return &r.emulator.pools }},
}

// A call that changes a composite stack or a user pool holds the lock until the
// change is complete, so a list read in the meantime would show half of it.
func TestAListWaitsForAChange(t *testing.T) {
	for service, tc := range changeLocks {
		var reads atomic.Int32
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			reads.Add(1)
			_, _ = io.WriteString(w, tc.empty)
		}))
		defer server.Close()
		routes := delegatedToEmulator(&localEmulator{host: server.Listener.Addr().String(), key: "EMULATORONLY", secret: "synthetic", transport: server.Client().Transport.(*http.Transport)})
		routes.stacks = &routedStacks{}
		finish, err := tc.lock(routes).write(briefly(t))
		if err != nil {
			t.Fatal(err)
		}
		status := make(chan int, 1)
		go func() {
			code, _ := askResources(routes, http.MethodGet, EmulatorResourcesPath+service+"?region=us-east-1")
			status <- code
		}()
		select {
		case code := <-status:
			finish()
			t.Fatalf("%s: the list did not wait: %d", service, code)
		case <-time.After(50 * time.Millisecond):
		}
		if reads.Load() != 0 {
			t.Errorf("%s: the list was read during the change", service)
		}
		finish()
		select {
		case code := <-status:
			if code != http.StatusOK || reads.Load() != 1 {
				t.Errorf("%s: %d after %d reads", service, code, reads.Load())
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: no answer after the change", service)
		}
	}
}

// The result of a create can be lost. Its plan then has no ID, and the stack
// with its name in that Region may or may not have both parts.
func TestEmulatorResourcesDoNotCallAStackWithAnUnknownCreateComplete(t *testing.T) {
	stack := func(name string) string {
		return `<member><StackId>arn:aws:cloudformation:us-east-1:000000000000:stack/` + name + `/1</StackId><StackName>` + name + `</StackName><StackStatus>CREATE_COMPLETE</StackStatus></member>`
	}
	silent := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { breakConnection(w) }))
	defer silent.Close()
	lost := &localEmulator{host: silent.Listener.Addr().String(), key: "EMULATORONLY", secret: "synthetic", transport: silent.Client().Transport.(*http.Transport)}
	for _, action := range []string{"CreateStack", "CreateChangeSet"} {
		routes := delegatedToEmulator(resourceEmulator(t, map[string]string{
			askStacks: `<R><DescribeStacksResult><Stacks>` + stack("lost") + stack("west") + stack("plain") + `</Stacks></DescribeStacksResult></R>`,
		}))
		routes.stacks = &routedStacks{plans: map[string]*routedPlan{}}
		for region, name := range map[string]string{"us-east-1": "lost", "us-west-2": "west"} {
			if _, _, err := routes.stacks.create(t.Context(), lost, &routedPlan{region: region, name: name, creation: cfnFields(action, name)}); err == nil {
				t.Fatalf("%s of %s has an answer", action, name)
			}
		}
		_, answer := askResources(routes, http.MethodGet, EmulatorResourcesPath+"cloudformation?region=us-east-1")
		got := map[string]any{}
		items, _ := answer["Items"].([]any)
		for _, item := range items {
			got[item.(map[string]any)["name"].(string)] = item.(map[string]any)["status"]
		}
		if want := map[string]any{"lost": "INCOMPLETE", "west": "CREATE_COMPLETE", "plain": "CREATE_COMPLETE"}; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %v", action, got)
		}
	}
}

// Each row fits its own ID, but only one of them can be the stack whose status
// Tenka knows. Two user pools of one Region can have the same name.
func TestTwoStacksWithTheSameNameAreNoAnswer(t *testing.T) {
	page := func(rest string, ids ...string) string {
		var members strings.Builder
		for _, id := range ids {
			members.WriteString(`<member><StackId>arn:aws:cloudformation:us-east-1:000000000000:stack/desk/` + id + `</StackId><StackName>desk</StackName><StackStatus>CREATE_COMPLETE</StackStatus></member>`)
		}
		return `<R><DescribeStacksResult><Stacks>` + members.String() + `</Stacks>` + rest + `</DescribeStacksResult></R>`
	}
	const next = `<NextToken>s2</NextToken>`
	for name, pages := range map[string]map[string]string{
		"on one page":                 {askStacks: page("", "1", "2")},
		"on two pages":                {askStacks: page(next, "1"), `cloudformation@us-east-1 Action=DescribeStacks&NextToken=s2&Version=2010-05-15`: page("", "2")},
		"with the same ID":            {askStacks: page("", "1", "1")},
		"with the same ID, two pages": {askStacks: page(next, "1"), `cloudformation@us-east-1 Action=DescribeStacks&NextToken=s2&Version=2010-05-15`: page("", "1")},
	} {
		status, answer := askResources(delegatedToEmulator(resourceEmulator(t, pages)), http.MethodGet, EmulatorResourcesPath+"cloudformation?region=us-east-1")
		if text, _ := answer["error"].(string); status != http.StatusBadGateway || !strings.Contains(text, "invalid answer") {
			t.Errorf("%s: %d %v", name, status, answer)
		}
	}
	pools := map[string]string{askPools: `{"UserPools":[{"Id":"us-east-1_A","Name":"readers"},{"Id":"us-east-1_B","Name":"readers"}]}`}
	status, answer := askResources(delegatedToEmulator(resourceEmulator(t, pools)), http.MethodGet, EmulatorResourcesPath+"cognito-idp?region=us-east-1")
	if items, _ := answer["Items"].([]any); status != http.StatusOK || len(items) != 2 {
		t.Errorf("two pools with one name: %d %v", status, answer)
	}
}

// lockProbe tries to begin a change while the answer is written, as far as the
// client has read it.
type lockProbe struct {
	*httptest.ResponseRecorder
	lock   *gate
	locked bool
}

func (p *lockProbe) WriteHeader(status int) {
	soon, stop := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer stop()
	if release, err := p.lock.write(soon); err == nil {
		release()
	} else {
		p.locked = true
	}
	p.ResponseRecorder.WriteHeader(status)
}

// A console that reads slowly must not hold up the next change.
func TestAListIsAnsweredWithoutTheLock(t *testing.T) {
	for service, tc := range changeLocks {
		for page, want := range map[string]int{tc.empty: http.StatusOK, `403|`: http.StatusBadGateway} {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				status, text, refused := strings.Cut(page, "|")
				if refused {
					w.WriteHeader(http.StatusForbidden)
				} else {
					text = status
				}
				_, _ = io.WriteString(w, text)
			}))
			defer server.Close()
			routes := delegatedToEmulator(&localEmulator{host: server.Listener.Addr().String(), key: "EMULATORONLY", secret: "synthetic", transport: server.Client().Transport.(*http.Transport)})
			routes.stacks = &routedStacks{}
			w := &lockProbe{ResponseRecorder: httptest.NewRecorder(), lock: tc.lock(routes)}
			routes.ServeEmulatorResources(w, httptest.NewRequest(http.MethodGet, EmulatorResourcesPath+service+"?region=us-east-1", nil))
			if w.Code != want || w.locked {
				t.Errorf("%s: %d, locked %v", service, w.Code, w.locked)
			}
		}
	}
}

// The wait for a change counts toward the time for the list.
func TestAListStopsWaitingAtItsDeadline(t *testing.T) {
	limit := resourceDeadline
	resourceDeadline = 50 * time.Millisecond
	defer func() { resourceDeadline = limit }()
	type reply struct {
		code   int
		answer map[string]any
	}
	for service, tc := range changeLocks {
		routes := delegatedToEmulator(resourceEmulator(t, nil))
		routes.stacks = &routedStacks{}
		finish, err := tc.lock(routes).write(briefly(t))
		if err != nil {
			t.Fatal(err)
		}
		replies := make(chan reply, 1)
		go func() {
			code, answer := askResources(routes, http.MethodGet, EmulatorResourcesPath+service+"?region=us-east-1")
			replies <- reply{code, answer}
		}()
		select {
		case got := <-replies:
			finish()
			if got.code != http.StatusServiceUnavailable || got.answer["error"] != "Another request is using these resources. Try again later." {
				t.Errorf("%s: %d %v", service, got.code, got.answer)
			}
		case <-time.After(5 * time.Second):
			finish()
			t.Fatalf("%s: the list was still waiting after its deadline", service)
		}
	}
}

// A read that nobody waits for any more is no sign of another request.
func TestAListWithoutAnAskerIsNotBusy(t *testing.T) {
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	for service, tc := range changeLocks {
		for _, locked := range []bool{false, true} {
			routes := delegatedToEmulator(resourceEmulator(t, nil))
			routes.stacks = &routedStacks{}
			finish := func() {}
			if locked {
				var err error
				if finish, err = tc.lock(routes).write(briefly(t)); err != nil {
					t.Fatal(err)
				}
			}
			answered := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				w := httptest.NewRecorder()
				routes.ServeEmulatorResources(w, httptest.NewRequest(http.MethodGet, EmulatorResourcesPath+service+"?region=us-east-1", nil).WithContext(gone))
				answered <- w
			}()
			w := soon(t, service+", although nobody waits for the list", answered)
			finish()
			if w.Code != http.StatusBadGateway {
				t.Errorf("%s, in use %v: %d %s", service, locked, w.Code, w.Body)
			}
		}
	}
}

// The time for the list also covers the work on an answer that has arrived.
func TestAListThatIsReadTooLateIsNoAnswer(t *testing.T) {
	ctx, expire := context.WithCancel(t.Context())
	defer expire()
	present := resourceListings["lambda"]
	defer func() { resourceListings["lambda"] = present }()
	late := present
	late.page = func(resourceReader, string) ([]resourceItem, string, error) {
		expire()
		return namedItems([]string{"lend"}), "", nil
	}
	resourceListings["lambda"] = late
	w := httptest.NewRecorder()
	delegatedToEmulator(&localEmulator{}).ServeEmulatorResources(w, httptest.NewRequest(http.MethodGet, EmulatorResourcesPath+"lambda?region=us-east-1", nil).WithContext(ctx))
	if w.Code != http.StatusBadGateway {
		t.Errorf("%d %s", w.Code, w.Body)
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
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 2 {
			cancel()
			left(t, r)
			return
		}
		_, _ = io.WriteString(w, functionPage("a", 1, "a"))
	}))
	defer server.Close()
	routes := delegatedToEmulator(&localEmulator{host: server.Listener.Addr().String(), key: "EMULATORONLY", secret: "synthetic", transport: server.Client().Transport.(*http.Transport)})
	w := httptest.NewRecorder()
	routes.ServeEmulatorResources(w, httptest.NewRequestWithContext(leave, http.MethodGet, EmulatorResourcesPath+"lambda?region=us-east-1", nil))
	if n := calls.Load(); w.Code != http.StatusBadGateway || n != 2 {
		t.Errorf("%d after %d calls", w.Code, n)
	}
}

func TestEmulatorResourcesHaveOneDeadlineForAllPages(t *testing.T) {
	limit := resourceDeadline
	resourceDeadline = 200 * time.Millisecond
	defer func() { resourceDeadline = limit }()
	// The server can still answer the last request when the deadline ends the list.
	var calls atomic.Int64
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(20 * time.Millisecond)
		next := ""
		if call := calls.Add(1); call < 50 {
			next = fmt.Sprint("page", call)
		}
		_, _ = io.WriteString(w, functionPage("a", 1, next))
	}))
	defer server.Close()
	routes := delegatedToEmulator(&localEmulator{host: server.Listener.Addr().String(), key: "EMULATORONLY", secret: "synthetic", transport: server.Client().Transport.(*http.Transport)})
	status, _ := askResources(routes, http.MethodGet, EmulatorResourcesPath+"lambda?region=us-east-1")
	if n := calls.Load(); status != http.StatusBadGateway || n < 2 || n >= 50 {
		t.Errorf("%d after %d calls", status, n)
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
