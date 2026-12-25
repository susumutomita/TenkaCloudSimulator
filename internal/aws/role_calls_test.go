package aws

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	rolesKey    = "ASIAREPORTS"
	rolesSecret = "synthetic-key"
	rolesToken  = "synthetic-token"
	buildTarget = "CodeBuild_20161006."
	jsonOneOne  = "application/x-amz-json-1.1"
)

func issuedSession(key, session string, expires time.Time) []byte {
	return fmt.Appendf(nil, "<AssumeRoleResponse><AssumeRoleResult><AssumedRoleUser><AssumedRoleId>%s</AssumedRoleId></AssumedRoleUser><Credentials><AccessKeyId>%s</AccessKeyId><SecretAccessKey>%s</SecretAccessKey><SessionToken>%s</SessionToken><Expiration>%s</Expiration></Credentials></AssumeRoleResult></AssumeRoleResponse>",
		session, key, rolesSecret, rolesToken, expires.UTC().Format(time.RFC3339Nano))
}

// roleFront is a simulator that owns CodeBuild, in front of an emulator that
// owns the roles. The operator keeps no other way to answer.
func roleFront(t *testing.T) (*egressCloud, *ServiceRoutes, testOwner, func(*http.Request) (int, http.Header, string)) {
	t.Helper()
	c := newEgressCloud(t)
	routes := provisioningRoutes(t, c.fakeEmulator)
	routes.external["codebuild"] = false
	owner := testOwner{make(chan []string, 16), make(chan string, 16)}
	routes.roles = &emulatorRoleGrants{keep: true}
	routes.calls = newRoleCalls(routes.emulator, map[string]functionServer{"codebuild": owner})
	front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !routes.ForwardEmulatorRole(w, r) {
			http.Error(w, "not a role", http.StatusTeapot)
		}
	}))
	t.Cleanup(front.Close)
	if !routes.roles.remember([]byte("Action=AssumeRole&Version=2011-06-15&RoleArn=r&RoleSessionName=s&DurationSeconds=900&ExternalId=x"), issuedSession(rolesKey, egressTestSender, time.Now().Add(time.Hour)), false, time.Now()) {
		t.Fatal("no session")
	}
	return c, routes, owner, func(r *http.Request) (int, http.Header, string) { return deliver(t, front, r) }
}

func roleCall(key, secret, operation, target, body string) *http.Request {
	path, query, _ := strings.Cut(target, "?")
	return signedAs(key, secret, "codebuild", http.MethodPost, target, path, query, map[string]string{"X-Amz-Security-Token": rolesToken, "X-Amz-Target": operation, "Content-Type": jsonOneOne}, []byte(body))
}

func TestARoleUsesTenkasService(t *testing.T) {
	const project = "arn:aws:codebuild:us-east-1:000000000000:project/"
	c, _, owner, send := roleFront(t)
	c.locked(func() {
		c.allowed["codebuild:BatchGetBuilds "+project+"archive"] = true
		c.allowed["codebuild:ListBuilds *"] = true
	})
	status, header, body := send(roleCall(rolesKey, rolesSecret, buildTarget+"BatchGetBuilds", "/", `{"ids":["archive:1","archive:2"]}`))
	if status != http.StatusOK || body != `{"build":{}}` || header.Get("Content-Type") != jsonOneOne || header.Get("X-Simulator-AWS-Backend") != "tenka" {
		t.Error(status, header, body)
	}
	if got, want := <-owner.calls, []string{"us-east-1", egressTestRole, "codebuild", buildTarget + "BatchGetBuilds", `{"ids":["archive:1","archive:2"]}`}; !slices.Equal(got, want) {
		t.Errorf("the owner got %q", got)
	}
	if status, header, body := send(roleCall(rolesKey, rolesSecret, buildTarget+"ListBuilds", "/", `{}`)); status != http.StatusOK || len(<-owner.calls) != 5 || header.Get("Content-Type") != jsonOneOne {
		t.Error(status, header, body)
	}
	c.locked(func() { c.allowed["codebuild:StartBuild "+project+"archive"] = true })
	if status, _, body := send(roleCall(rolesKey, rolesSecret, buildTarget+"StartBuild", "/", `{"projectName":"archive"}`)); status != http.StatusOK || len(<-owner.calls) != 5 || <-owner.sessions != "reports-export" {
		t.Error("the owner doesn't learn who starts a build:", status, body)
	}
	if c.called("ListRoles") != 2 {
		t.Errorf("the role was looked up again: %d pages", c.called("ListRoles"))
	}
	for name, test := range map[string]struct{ operation, body, code, text string }{
		"another project":   {buildTarget + "BatchGetBuilds", `{"ids":["other:1"]}`, "AccessDeniedException", "User: " + egressTestARN + " is not authorized to perform: codebuild:BatchGetBuilds on resource: " + project + "other"},
		"one of two builds": {buildTarget + "BatchGetBuilds", `{"ids":["archive:1","other:1"]}`, "AccessDeniedException", project + "other"},
		"another operation": {buildTarget + "StopBuild", `{"id":"archive:1"}`, "AccessDeniedException", "codebuild:StopBuild on resource: " + project + "archive"},
		"two readings":      {buildTarget + "BatchGetBuilds", `{"ids":["other:1"],"IDs":["archive:1"]}`, "UnknownOperationException", "BatchGetBuilds"},
		"not offered":       {buildTarget + "ImportSourceCredentials", `{}`, "UnknownOperationException", "ImportSourceCredentials"},
		"no service":        {"BatchGetBuilds", `{"ids":["archive:1"]}`, "UnknownOperationException", "BatchGetBuilds"},
		"no build":          {buildTarget + "BatchGetBuilds", `{}`, "UnknownOperationException", "BatchGetBuilds"},
	} {
		status, header, body := send(roleCall(rolesKey, rolesSecret, test.operation, "/", test.body))
		var failure struct {
			Code    string `json:"__type"`
			Message string `json:"message"`
		}
		if json.Unmarshal([]byte(body), &failure) != nil || status != http.StatusBadRequest || header.Get("Content-Type") != jsonOneOne || failure.Code != test.code || !strings.Contains(failure.Message, test.text) {
			t.Errorf("%s: %d %s", name, status, body)
		}
	}
	role := c.roles["reports"]
	for name, test := range map[string]struct {
		change func(*fakeRole)
		text   string
	}{
		"a condition nobody can check": {func(r *fakeRole) { r.keys = []string{"codebuild:source"} }, "depend on codebuild:source, which TenkaCloud Simulator cannot determine."},
		"a new role with this name":    {func(r *fakeRole) { r.id = "AROATESTROLE0002" }, "is not the role of this session."},
	} {
		changed := role
		test.change(&changed)
		c.locked(func() { c.roles["reports"] = changed })
		if status, _, body := send(roleCall(rolesKey, rolesSecret, buildTarget+"BatchGetBuilds", "/", `{"ids":["archive:1"]}`)); status != http.StatusBadRequest || !strings.Contains(body, "AccessDeniedException") || !strings.Contains(body, test.text) {
			t.Errorf("%s: %d %s", name, status, body)
		}
	}
	c.locked(func() {
		c.roles["reports"] = role
		c.status["SimulatePrincipalPolicy"] = http.StatusInternalServerError
	})
	if status, _, body := send(roleCall(rolesKey, rolesSecret, buildTarget+"BatchGetBuilds", "/", `{"ids":["archive:1"]}`)); status != http.StatusInternalServerError || !strings.Contains(body, "InternalFailure") {
		t.Error("without a decision:", status, body)
	}
	if len(owner.calls) != 0 {
		t.Errorf("the owner served a refused request: %q", <-owner.calls)
	}
}

func TestOnlyTheRolesOwnSessionReachesTenka(t *testing.T) {
	const builds = `{"ids":["archive:1"]}`
	c, routes, owner, send := roleFront(t)
	c.locked(func() {
		c.allowed["codebuild:BatchGetBuilds arn:aws:codebuild:us-east-1:000000000000:project/archive"] = true
	})
	usual := func() *http.Request {
		return roleCall(rolesKey, rolesSecret, buildTarget+"BatchGetBuilds", "/", builds)
	}
	remember := func(key, session, extra string) func() *http.Request {
		if !routes.roles.remember([]byte("Action=AssumeRole&RoleArn=r"+extra), issuedSession(key, session, time.Now().Add(time.Hour)), false, time.Now()) {
			t.Fatal("no session for", key)
		}
		return func() *http.Request {
			return roleCall(key, rolesSecret, buildTarget+"BatchGetBuilds", "/", builds)
		}
	}
	now := time.Now()
	if !routes.roles.remember(nil, issuedSession("ASIAEXPIRED", egressTestSender, now.Add(-time.Minute)), false, now.Add(-time.Hour)) {
		t.Fatal("no expired session")
	}
	for name, test := range map[string]struct {
		request func() *http.Request
		code    string
	}{
		"another key": {func() *http.Request {
			return roleCall(rolesKey, "another", buildTarget+"BatchGetBuilds", "/", builds)
		}, "InvalidSignatureException"},
		"a changed body": {func() *http.Request {
			r := usual()
			r.Body = io.NopCloser(strings.NewReader(`{"ids":["archive:2"]}`))
			return r
		}, "InvalidSignatureException"},
		"an unsigned target": {func() *http.Request {
			r := signedAs(rolesKey, rolesSecret, "codebuild", http.MethodPost, "/", "/", "", map[string]string{"X-Amz-Security-Token": rolesToken, "Content-Type": jsonOneOne}, []byte(builds))
			r.Header.Set("X-Amz-Target", buildTarget+"BatchGetBuilds")
			return r
		}, "InvalidSignatureException"},
		"a path":  {func() *http.Request { r := usual(); r.URL.Path = "/builds"; return r }, "InvalidSignatureException"},
		"a query": {func() *http.Request { r := usual(); r.URL.RawQuery = "ids=other"; return r }, "InvalidSignatureException"},
		"a large body": {func() *http.Request {
			return roleCall(rolesKey, rolesSecret, buildTarget+"BatchGetBuilds", "/", strings.Repeat(" ", 1<<20)+builds)
		}, "RequestEntityTooLargeException"},
		"an unknown key": {func() *http.Request {
			return roleCall("ASIAUNKNOWN", rolesSecret, buildTarget+"BatchGetBuilds", "/", builds)
		}, "AccessDenied"},
		"an expired session": {func() *http.Request {
			return roleCall("ASIAEXPIRED", rolesSecret, buildTarget+"BatchGetBuilds", "/", builds)
		}, "AccessDenied"},
		"a session policy": {remember("ASIAPOLICY1", egressTestSender, "&Policy="+url.QueryEscape(`{"Statement":[]}`)), "AccessDeniedException"},
		"managed policies": {remember("ASIAPOLICY2", egressTestSender, "&PolicyArns.member.1.arn=arn:aws:iam::aws:policy/ReadOnlyAccess"), "AccessDeniedException"},
		"session tags":     {remember("ASIATAGGED1", egressTestSender, "&Tags.member.1.Key=team&Tags.member.1.Value=a"), "AccessDeniedException"},
		"no role ID":       {remember("ASIANOROLE1", "", ""), "AccessDeniedException"},
		"an unknown role":  {remember("ASIANOROLE2", "AROAUNKNOWNROLE1:reports", ""), "AccessDeniedException"},
	} {
		if status, _, body := send(test.request()); status < 400 || !strings.Contains(body, test.code) {
			t.Errorf("%s: %d %s", name, status, body)
		}
	}
	if len(owner.calls) != 0 || c.called("SimulatePrincipalPolicy") != 0 {
		t.Errorf("%d requests reached the owner, %d the policies", len(owner.calls), c.called("SimulatePrincipalPolicy"))
	}
	if status, _, body := send(usual()); status != http.StatusOK {
		t.Error("the usual request:", status, body)
	}
}

// The policy can leave single operations, or the whole service, with the AWS
// Emulator. It then receives the role's own signature.
func TestARoleReachesTheOwnerOfEachOperation(t *testing.T) {
	c, routes, owner, send := roleFront(t)
	request := func() *http.Request {
		return roleCall(rolesKey, rolesSecret, buildTarget+"CreateProject", "/", `{"name":"archive"}`)
	}
	if status, _, body := send(request()); status != http.StatusBadRequest || !strings.Contains(body, "does not offer CreateProject") || c.called("CreateProject") != 0 {
		t.Error("Tenka owns the projects:", status, body)
	}
	received := func(operation string) (found bool) {
		c.locked(func() { found = slices.Contains(c.calls, rolesKey+" "+operation) })
		return found
	}
	routes.external[buildProjectGroup] = true
	if status, header, body := send(request()); header.Get("X-Simulator-AWS-Backend") != "aws-emulator" || !received("CreateProject") {
		t.Error("the emulator owns the projects:", status, header, body)
	}
	if routes.groupDelegated("codebuild", "CreateProject") || routes.groupDelegated("codebuild", buildTarget+"StartBuild") || routes.groupDelegated("codepipeline", "CodePipeline_20150709.CreateProject") {
		t.Error("another operation left its service")
	}
	routes.external["codebuild"] = true
	if status, _, body := send(roleCall(rolesKey, rolesSecret, buildTarget+"BatchGetBuilds", "/", `{"ids":["archive:1"]}`)); !received("BatchGetBuilds") {
		t.Error("the emulator owns the service:", status, body)
	}
	delete(routes.external, buildProjectGroup)
	routes.external["codebuild"] = false
	routes.calls = nil
	if status, _, body := send(request()); status != http.StatusBadRequest || !strings.Contains(body, "does not serve signed codebuild") {
		t.Error("nobody owns the service:", status, body)
	}
	if len(owner.calls) != 0 {
		t.Errorf("Tenka served %q", <-owner.calls)
	}
}

// A session that comes from another one can carry its tags.
func TestALimitedSessionPassesItsLimitsOn(t *testing.T) {
	c, routes, owner, send := roleFront(t)
	routes.external["sts"] = true
	issued := make(chan []byte, 1)
	serve := c.more
	c.locked(func() {
		c.allowed["codebuild:BatchGetBuilds arn:aws:codebuild:us-east-1:000000000000:project/archive"] = true
		c.more = func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
			if operation == "AssumeRole" {
				_, _ = w.Write(<-issued)
				return true
			}
			return serve(w, r, operation, form, body)
		}
	})
	operator := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		signature, err := parseScopedSignature(r, routes, false)
		if err != nil {
			t.Error(err)
		}
		if !routes.Forward(w, r.WithContext(context.WithValue(r.Context(), routedSignatureKey{}, signature))) {
			t.Error("the operator's request was not relayed")
		}
	}))
	t.Cleanup(operator.Close)
	assume := func(by, key, extra string) {
		t.Helper()
		issued <- issuedSession(key, egressTestSender, time.Now().Add(time.Hour))
		request := func(secret, token string) *http.Request {
			headers := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
			if token != "" {
				headers["X-Amz-Security-Token"] = token
			}
			return signedAs(by, secret, "sts", http.MethodPost, "/", "/", "", headers, []byte("Action=AssumeRole&Version=2011-06-15&RoleArn=r&RoleSessionName=s"+extra))
		}
		status, body := 0, ""
		if by == "TCSIMOPERATOR" {
			status, _, body = deliver(t, operator, request("synthetic", ""))
		} else {
			status, _, body = send(request(rolesSecret, rolesToken))
		}
		if status != http.StatusOK {
			t.Fatal(key, status, body)
		}
	}
	assume(rolesKey, "ASIACHAINED1", "")
	assume(rolesKey, "ASIATAGGING1", "&Tags.member.1.Key=team&Tags.member.1.Value=a&TransitiveTagKeys.member.1=team")
	assume("ASIATAGGING1", "ASIACHAINED2", "")
	assume("ASIACHAINED2", "ASIACHAINED3", "")
	assume("TCSIMOPERATOR", "ASIAOPERATE1", "")
	assume("TCSIMOPERATOR", "ASIAOPERATE2", "&Policy="+url.QueryEscape(`{"Statement":[]}`))
	for key, want := range map[string]int{"ASIACHAINED1": 200, "ASIATAGGING1": 403, "ASIACHAINED2": 403, "ASIACHAINED3": 403, "ASIAOPERATE1": 200, "ASIAOPERATE2": 403} {
		if status, _, body := send(roleCall(key, rolesSecret, buildTarget+"BatchGetBuilds", "/", `{"ids":["archive:1"]}`)); status != want {
			t.Errorf("%s: %d %s", key, status, body)
		}
	}
	if len(owner.calls) != 2 {
		t.Errorf("%d requests reached the owner", len(owner.calls))
	}
}

func TestTheRoleOfASessionIsFound(t *testing.T) {
	page := "<ListRolesResponse><ListRolesResult><Roles><member><RoleId>AROAODDROLE00001</RoleId><Arn>odd</Arn></member></Roles><Marker>again</Marker></ListRolesResult></ListRolesResponse>"
	asked := 0
	calls := newRoleCalls(queryEmulator(t, func(url.Values) (int, string) { asked++; return http.StatusOK, page }), nil)
	for _, session := range []string{"AROAODDROLE00001:reports", "AROAUNKNOWNROLE1:reports"} {
		asked = 0
		if caller, err := calls.caller(t.Context(), "us-east-1", session); err == nil || asked != 2 {
			t.Errorf("%s: %+v after %d pages", session, caller, asked)
		}
	}
}

func TestServeOwnedConnectsWhatTenkaOwns(t *testing.T) {
	for name, tc := range map[string]struct {
		external map[string]bool
		others   bool
		want     bool
	}{
		"tenka":         {map[string]bool{"codebuild": false, "iam": true}, true, true},
		"the emulator":  {map[string]bool{"codebuild": true, "iam": true}, true, false},
		"no assignment": {map[string]bool{"iam": true}, false, false},
	} {
		routes := &ServiceRoutes{external: tc.external, others: tc.others, emulator: &localEmulator{transport: &http.Transport{}}, roles: &emulatorRoleGrants{}}
		routes.ServeOwned(http.NotFoundHandler(), "secret")
		if got := routes.calls.serves("codebuild"); got != tc.want || routes.roles.keep != tc.want || routes.calls.serves("s3") {
			t.Errorf("%s: serves %v, keeps keys %v", name, got, routes.roles.keep)
		}
		routes.Close()
	}
	without := &ServiceRoutes{external: map[string]bool{"codebuild": false}}
	without.ServeOwned(http.NotFoundHandler(), "secret")
	if without.calls.serves("codebuild") {
		t.Error("roles without an emulator")
	}
}

func TestCodeBuildResources(t *testing.T) {
	const prefix = "arn:aws:codebuild:us-east-1:000000000000:"
	for _, test := range []struct {
		operation, body string
		want            []string
	}{
		{"ListProjects", `{}`, []string{"*"}},
		{"ListBuilds", `{}`, []string{"*"}},
		{"ListBuildsForProject", `{"projectName":"a1"}`, []string{"a1"}},
		{"StartBuild", `{"projectName":"` + prefix + `project/a1"}`, []string{"a1"}},
		{"BatchGetProjects", `{"names":["a1","b1"]}`, []string{"a1", "b1"}},
		{"BatchGetBuilds", `{"ids":["a1:9","` + prefix + `build/b1:8"]}`, []string{"a1", "b1"}},
		{"RetryBuild", `{"id":"a1:9","ids":["b1:1"]}`, []string{"a1"}},
		{"StopBuild", `{"id":"a1:9"}`, []string{"a1"}},
		{"StartBuild", `{"projectName":"a1/../*"}`, nil},
		{"StartBuild", `{"projectName":"*"}`, nil},
		{"StartBuild", `{"projectName":["a1"]}`, nil},
		{"StartBuild", `{"projectname":"a1"}`, nil},
		{"StartBuild", `{"projectName":"arn:aws:codebuild:us-east-1:111111111111:project/a1"}`, nil},
		{"BatchGetProjects", `{"names":["a1",""]}`, nil},
		{"BatchGetProjects", `{"names":["a1",7]}`, nil},
		{"BatchGetProjects", `{"names":"a1"}`, nil},
		{"BatchGetProjects", `{}`, nil},
		{"DeleteProject", `{"name":"a1"}`, nil},
	} {
		want := slices.Clone(test.want)
		for i, name := range want {
			if name != "*" {
				want[i] = prefix + "project/" + name
			}
		}
		input, ok := roleInput([]byte(test.body))
		if got := codeBuildResources("us-east-1", "000000000000", test.operation, input); !ok || !slices.Equal(got, want) {
			t.Errorf("%s %s: %v", test.operation, test.body, got)
		}
	}
}

func TestARequestOfARoleHasOneReading(t *testing.T) {
	for body, want := range map[string]bool{
		`{}`:                        true,
		` {"a":{"b":1,"B":2}} `:     true,
		`{"ids":[],"sortOrder":""}`: true,
		``:                          false,
		`[]`:                        false,
		`"a"`:                       false,
		`{"a":1`:                    false,
		`{"a":}`:                    false,
		`{"a":1}{"a":2}`:            false,
		`{"a":1}]`:                  false,
		`{"a":1,"a":2}`:             false,
		`{"ids":1,"iDs":2}`:         false,
		`{"iDs":1,"ids":2}`:         false,
		`{"IDs":1}`:                 false,
		`{"\u0131ds":1}`:            false,
		`{"":1}`:                    false,
	} {
		if _, ok := roleInput([]byte(body)); ok != want {
			t.Errorf("%s: %v", body, ok)
		}
	}
}

func TestTheNumberOfRememberedSessionsIsLimited(t *testing.T) {
	now := time.Now()
	var grants emulatorRoleGrants
	session := func(i int, now time.Time) bool {
		return grants.remember(nil, issuedSession(fmt.Sprintf("ASIASESSION%d", i), egressTestSender, now.Add(time.Hour)), false, now)
	}
	for i := range 1024 {
		if !session(i, now) {
			t.Fatalf("session %d was refused", i)
		}
		if i == 0 && session(0, now) {
			t.Error("the same session was accepted twice")
		}
	}
	if session(1024, now) {
		t.Error("the limit does not hold")
	}
	if !session(1024, now.Add(2*time.Hour)) {
		t.Error("sessions that are over still count")
	}
}
