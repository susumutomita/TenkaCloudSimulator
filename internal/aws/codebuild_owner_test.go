package aws

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const buildTrust = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"codebuild.amazonaws.com"},"Action":"sts:AssumeRole"}]}`

// buildOwner is the other owner of the projects, roles, objects and logs of the
// builds. answers replaces what it says to an operation.
type buildOwner struct {
	answers map[string]string
	asked   []string
	logs    []string
}

func (o *buildOwner) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	form, _ := url.ParseQuery(string(body))
	operation := form.Get("Action")
	if operation == "" {
		_, operation, _ = strings.Cut(r.Header.Get("X-Amz-Target"), ".")
	}
	if operation == "" {
		operation = r.Method + " " + r.URL.Path
	}
	o.asked = append(o.asked, operation)
	if strings.HasSuffix(r.Header.Get("X-Amz-Target"), "PutLogEvents") {
		var put struct{ LogEvents []struct{ Message string } }
		_ = json.Unmarshal(body, &put)
		for _, event := range put.LogEvents {
			o.logs = append(o.logs, event.Message)
		}
	}
	answer, ok := o.answers[operation]
	if status := 0; ok && strings.HasPrefix(answer, "!") {
		_, _ = fmt.Sscanf(answer, "!%d", &status)
		w.WriteHeader(status)
		answer = answer[4:]
	} else if !ok {
		w.WriteHeader(http.StatusNotFound)
	}
	_, _ = io.WriteString(w, answer)
}

func xmlEscaped(text string) string {
	var out bytes.Buffer
	_ = xml.EscapeText(&out, []byte(text))
	return out.String()
}

// The projects, roles, objects and logs of a build can belong to the other
// emulator. The build gets what its role allows there, and nothing when the
// role, an answer or the caller leaves a doubt.
func TestBuildsUseTheRoleObjectsAndLogsOfTheirOwner(t *testing.T) {
	state, err := core.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = state.Close() })
	store, err := NewCloudWatchLogsStore(state.Database())
	if err != nil {
		t.Fatal(err)
	}
	owner := &buildOwner{}
	server := httptest.NewTLSServer(owner)
	t.Cleanup(server.Close)
	routes := &ServiceRoutes{external: map[string]bool{buildProjectGroup: true, "codebuild": false, "iam": true, "logs": true, "s3": true},
		emulator: &localEmulator{host: server.Listener.Addr().String(), transport: server.Client().Transport.(*http.Transport), key: "test", secret: "test"}}
	reset := func() {
		*owner = buildOwner{answers: map[string]string{
			"GetRole":                  `<R><GetRoleResult><Role><Arn>arn:aws:iam::000000000000:role/builder</Arn><AssumeRolePolicyDocument>` + url.PathEscape(buildTrust) + `</AssumeRolePolicyDocument></Role></GetRoleResult></R>`,
			"ListRolePolicies":         `<R><ListRolePoliciesResult><IsTruncated>false</IsTruncated><PolicyNames><member>logs</member></PolicyNames></ListRolePoliciesResult></R>`,
			"ListAttachedRolePolicies": `<R><ListAttachedRolePoliciesResult><IsTruncated>false</IsTruncated><AttachedPolicies><member><PolicyArn>arn:aws:iam::000000000000:policy/source</PolicyArn></member></AttachedPolicies></ListAttachedRolePoliciesResult></R>`,
			"GetRolePolicy":            `<R><GetRolePolicyResult><RoleName>builder</RoleName><PolicyName>logs</PolicyName><PolicyDocument>` + xmlEscaped(`{"Version":"2012-10-17","Statement":{"Effect":"Allow","Action":"logs:*","Resource":"*"}}`) + `</PolicyDocument></GetRolePolicyResult></R>`,
			"GetPolicy":                `<R><GetPolicyResult><Policy><Arn>arn:aws:iam::000000000000:policy/source</Arn><DefaultVersionId>v2</DefaultVersionId></Policy></GetPolicyResult></R>`,
			"GetPolicyVersion":         `<R><GetPolicyVersionResult><PolicyVersion><VersionId>v2</VersionId><IsDefaultVersion>true</IsDefaultVersion><Document>` + xmlEscaped(`{"Version":"2012-10-17","Statement":{"Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::code/*"}}`) + `</Document></PolicyVersion></GetPolicyVersionResult></R>`,
			"BatchGetProjects":         `{"projects":[{"name":"site"}],"projectsNotFound":[]}`,
			"GET /code/site.zip":       "zip",
			"CreateLogGroup":           `!400{"__type":"ResourceAlreadyExistsException"}`, "CreateLogStream": `{}`, "PutLogEvents": `{}`,
		}}
	}
	const region, role = "us-east-1", "arn:aws:iam::000000000000:role/builder"
	operator := context.WithValue(t.Context(), routedSignatureKey{}, sdkSignature{service: "codebuild", region: region, key: "TCSIMOPERATOR"})
	inTx := func(do func(tx *sql.Tx)) {
		t.Helper()
		tx, err := state.Database().Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		do(tx)
	}
	source := func(ctx context.Context, bucket, key string) (data []byte, found bool) {
		t.Helper()
		inTx(func(tx *sql.Tx) {
			if data, found, err = routes.CodeBuildSource()(ctx, tx, region, role, bucket, key); err != nil {
				t.Fatal(err)
			}
		})
		return data, found
	}
	log := func(ctx context.Context, status string) bool {
		t.Helper()
		var deliver func(context.Context)
		inTx(func(tx *sql.Tx) {
			deliver, err = routes.CodeBuildLogs(store)(ctx, tx, catalog.BuildLogEvent{Region: region, Role: role, Group: "/builds/site", Stream: "1", Status: status})
			if err != nil {
				t.Fatal(err)
			}
		})
		if deliver != nil {
			deliver(ctx)
		}
		return deliver != nil
	}

	reset()
	if data, found := source(operator, "code", "site.zip"); !found || string(data) != "zip" {
		t.Fatalf("source %q %v after %v", data, found, owner.asked)
	}
	if project, err := routes.buildProjectReader()(operator, region, "site"); err != nil || project["name"] != "site" {
		t.Fatalf("project %v %v", project, err)
	}
	for _, status := range []string{"IN_PROGRESS", "SUCCEEDED"} {
		if !log(operator, status) {
			t.Fatal("no log event for", status)
		}
	}
	if want := []string{"Build IN_PROGRESS", "Build SUCCEEDED"}; !reflect.DeepEqual(owner.logs, want) {
		t.Fatalf("log events %v, want %v", owner.logs, want)
	}
	if _, found := source(operator, "other", "site.zip"); found {
		t.Fatal("the role read an object outside of its policy")
	}
	if _, found := source(t.Context(), "code", "site.zip"); found || log(t.Context(), "SUCCEEDED") {
		t.Fatal("a caller without the operator's signature reached the owner")
	}

	for name, answers := range map[string]map[string]string{
		"no role":           {"GetRole": "!404"},
		"not XML":           {"GetRole": "{"},
		"other trust":       {"GetRole": `<R><GetRoleResult><Role><Arn>` + role + `</Arn><AssumeRolePolicyDocument>` + strings.ReplaceAll(url.PathEscape(buildTrust), "codebuild", "lambda") + `</AssumeRolePolicyDocument></Role></GetRoleResult></R>`},
		"boundary":          {"GetRole": strings.Replace(owner.answers["GetRole"], "</Role>", "<PermissionsBoundary/></Role>", 1)},
		"more policies":     {"ListRolePolicies": strings.Replace(owner.answers["ListRolePolicies"], "false", "true", 1)},
		"other inline":      {"GetRolePolicy": strings.Replace(owner.answers["GetRolePolicy"], ">builder<", ">other<", 1)},
		"other version":     {"GetPolicyVersion": strings.Replace(owner.answers["GetPolicyVersion"], "v2", "v1", 1)},
		"no version":        {"GetPolicy": strings.Replace(owner.answers["GetPolicy"], "v2", "", 1)},
		"policy of AWS":     {"ListAttachedRolePolicies": strings.Replace(owner.answers["ListAttachedRolePolicies"], "iam::000000000000:", "iam::aws:", 1)},
		"unusable document": {"GetRolePolicy": strings.Replace(owner.answers["GetRolePolicy"], "2012-10-17", "2008-10-17", 1)},
	} {
		reset()
		for operation, answer := range answers {
			owner.answers[operation] = answer
		}
		if _, found := source(operator, "code", "site.zip"); found || log(operator, "IN_PROGRESS") || len(owner.logs) != 0 {
			t.Errorf("%s: the build used the role", name)
		}
	}
	for name, change := range map[string]struct{ operation, answer string }{
		"the object is gone": {"GET /code/site.zip", "!404"}, "no group": {"CreateLogGroup", `!400{"__type":"LimitExceededException"}`}, "no stream": {"CreateLogStream", "!500"},
	} {
		reset()
		owner.answers[change.operation] = change.answer
		if _, found := source(operator, "code", "site.zip"); found == strings.HasPrefix(change.operation, "GET") {
			t.Errorf("%s: source found %v", name, found)
		}
		if log(operator, "IN_PROGRESS"); (len(owner.logs) == 0) != strings.HasPrefix(change.operation, "Create") {
			t.Errorf("%s: log events %v", name, owner.logs)
		}
	}
	for answer, want := range map[string]error{
		`{"projects":[],"projectsNotFound":["site"]}`: sql.ErrNoRows, `{"projects":[],"projectsNotFound":[]}`: errProjectOwner, `{`: errProjectOwner, "!500": errProjectOwner,
	} {
		owner.answers["BatchGetProjects"] = answer
		if _, err := routes.buildProjectReader()(operator, region, "site"); !errors.Is(err, want) {
			t.Errorf("project answer %s: %v, want %v", answer, err, want)
		}
	}
}

// With its own roles, objects and logs the simulator applies the same rules in
// the transaction of the build.
func TestBuildsUseTheNativeRoleObjectsAndLogs(t *testing.T) {
	state, err := core.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = state.Close() })
	db := state.Database()
	store, err := NewCloudWatchLogsStore(db)
	if err != nil {
		t.Fatal(err)
	}
	roles, err := NewIAMRoleStore(db)
	if err != nil {
		t.Fatal(err)
	}
	const region = "us-east-1"
	for name, trust := range map[string]string{"builder": buildTrust, "reader": buildTrust, "bare": buildTrust, "other": strings.ReplaceAll(buildTrust, "codebuild", "lambda")} {
		if _, err := roles.Create(t.Context(), name, trust, "", 3600); err != nil {
			t.Fatal(err)
		}
	}
	for name, actions := range map[string]string{"builder": `["logs:*","s3:GetObject"]`, "reader": `"s3:GetObject"`, "other": `"*"`} {
		if _, err := db.Exec("INSERT INTO identity_policies(name,document) VALUES(?,?)", name, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":`+actions+`,"Resource":"*"}]}`); err != nil {
			t.Fatal(err)
		}
	}
	routes := &ServiceRoutes{external: map[string]bool{"codebuild": false, "iam": false, "logs": false, "s3": false}}
	log := func(role, status string) bool {
		t.Helper()
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		deliver, err := routes.CodeBuildLogs(store)(t.Context(), tx, catalog.BuildLogEvent{Region: region, Role: "arn:aws:iam::000000000000:role/" + role, Group: "/builds/site", Stream: "1", Status: status})
		if err != nil || tx.Commit() != nil {
			t.Fatal(err)
		}
		if deliver != nil {
			deliver(t.Context())
		}
		return deliver != nil
	}
	for _, role := range []string{"reader", "bare", "other", "missing", "not a name"} {
		if log(role, "IN_PROGRESS") {
			t.Errorf("the role %s wrote a log event", role)
		}
	}
	if !log("builder", "IN_PROGRESS") || !log("builder", "SUCCEEDED") {
		t.Fatal("the role could not write its log")
	}
	page, err := store.Events(t.Context(), region, "/builds/site", "1", LogsEventsQuery{StartFromHead: true, Limit: 10})
	if err != nil || len(page.Events) != 2 || page.Events[0].Message != "Build IN_PROGRESS" || page.Events[1].Message != "Build SUCCEEDED" {
		t.Fatalf("log events %v %v", page.Events, err)
	}
	if log("builder", "IN_PROGRESS") {
		t.Fatal("a second build wrote to the stream of the first")
	}
}
