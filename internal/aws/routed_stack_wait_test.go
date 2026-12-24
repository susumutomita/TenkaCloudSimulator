package aws

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

// slowStacks is a backend whose stack stays in progress until a test sets its
// status.
type slowStacks struct {
	mu            sync.Mutex
	status, stack string
	calls         map[string]int
	during        func(operation string) // runs before each answer
	failing       map[string]int         // operation to the number of calls that still fail
	cut           bool                   // a call that fails gets the start of a successful answer
}

func (s *slowStacks) set(status string) { s.mu.Lock(); defer s.mu.Unlock(); s.status = status }

func (s *slowStacks) called(operation string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[operation]
}

func (s *slowStacks) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	_, target, _ := strings.Cut(r.Header.Get("X-Amz-Target"), ".")
	action := r.PostForm.Get("Action") + target
	if s.during != nil {
		s.during(action)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls[action]++
	if s.failing[action]--; s.failing[action] >= 0 {
		if s.cut {
			w.Header().Set("Content-Length", "200")
			io.WriteString(w, map[bool]string{true: "{", false: "<" + action + "Response>"}[target != ""])
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	const policy = `{"MfaConfiguration":"ON","SoftwareTokenMfaConfiguration":{"Enabled":true}}`
	id, result := "<StackId>"+s.stack+"</StackId>", ""
	switch action {
	case "CreateChangeSet":
		result = id + "<Id>" + strings.Replace(s.stack, ":stack/Survey/", ":changeSet/Provision/", 1) + "</Id>"
	case "CreateStack":
		result = id
	case "DescribeStacks":
		// Every third read finds a backend that is busy, until the stack is gone.
		if s.calls[action]%3 == 2 && s.status != "DELETE_COMPLETE" {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, "<ErrorResponse><Error><Code>Throttling</Code></Error></ErrorResponse>")
			return
		}
		result = "<Stacks><member>" + id + "<StackName>Survey</StackName><StackStatus>" + s.status + "</StackStatus><Parameters><member><ParameterKey>Network</ParameterKey><ParameterValue>train</ParameterValue></member></Parameters></member></Stacks>"
	case "DescribeStackResources":
		resource := "<LogicalResourceId>Archive</LogicalResourceId><ResourceType>AWS::Logs::LogGroup</ResourceType><PhysicalResourceId>aws-waf-logs-training</PhysicalResourceId>"
		if s.calls["CreateStack"] != 0 {
			resource = "<LogicalResourceId>Survey</LogicalResourceId><ResourceType>AWS::Cognito::UserPool</ResourceType><PhysicalResourceId>us-east-1_Survey</PhysicalResourceId>"
		}
		result = "<StackResources><member>" + id + resource + "<ResourceStatus>CREATE_COMPLETE</ResourceStatus></member></StackResources>"
	case "DescribeStackEvents":
		result = "<StackEvents><member>" + id + "<LogicalResourceId>Survey</LogicalResourceId><PhysicalResourceId>" + s.stack + "</PhysicalResourceId><ResourceType>AWS::CloudFormation::Stack</ResourceType><ResourceStatus>" + s.status + "</ResourceStatus></member></StackEvents>"
	case "DeleteStack":
		s.status = "DELETE_COMPLETE"
	case "ListUserPoolClients":
		io.WriteString(w, `{"UserPoolClients":[]}`)
		return
	case "SetUserPoolMfaConfig", "GetUserPoolMfaConfig":
		io.WriteString(w, policy)
		return
	}
	fmt.Fprintf(w, "<%[1]sResponse><%[1]sResult>%[2]s</%[1]sResult></%[1]sResponse>", action, result)
}

func slowEmulator(t *testing.T) (*slowStacks, *localEmulator) {
	backend := &slowStacks{status: "CREATE_IN_PROGRESS", stack: "arn:aws:cloudformation:us-east-1:123456789012:stack/Survey/abc", calls: map[string]int{}, failing: map[string]int{}}
	server := httptest.NewTLSServer(backend)
	t.Cleanup(server.Close)
	emulator := &localEmulator{host: server.Listener.Addr().String(), key: "TEST" + rand.Text(), secret: rand.Text(), transport: server.Client().Transport.(*http.Transport)}
	return backend, emulator
}

// A resource can take minutes. The caller has a shorter limit, or leaves.
func TestCompositeStacksOutlastTheirCaller(t *testing.T) {
	for _, end := range []string{"CREATE_COMPLETE", "ROLLBACK_COMPLETE", "deleted"} {
		t.Run(end, func(t *testing.T) {
			backend, emulator := slowEmulator(t)
			rs := &routedStacks{edge: true, plans: map[string]*routedPlan{}}
			call := func(ctx context.Context, action string) (int, string) {
				t.Helper()
				form := cfnFields(action, "Survey")
				switch action {
				case "CreateChangeSet":
					form.Set("ChangeSetType", "CREATE")
					form.Set("TemplateBody", edgeTemplate)
				case "ListStacks", "DescribeStacks all":
					form.Del("StackName")
					form.Set("Action", strings.TrimSuffix(action, " all"))
				}
				if strings.HasSuffix(action, "ChangeSet") {
					form.Set("ChangeSetName", "Provision")
				}
				w := httptest.NewRecorder()
				if !rs.serve(ctx, w, emulator, "us-east-1", []byte(form.Encode())) {
					t.Fatalf("%s was not handled", action)
				}
				return w.Code, w.Body.String()
			}
			webACLs := func() string {
				w := httptest.NewRecorder()
				rs.serveEdge(t.Context(), w, "us-east-1", "ListWebACLs", []byte(`{"Scope":"CLOUDFRONT"}`))
				return w.Body.String()
			}
			if code, body := call(t.Context(), "CreateChangeSet"); code != http.StatusOK {
				t.Fatalf("%d %s", code, body)
			}
			short, stop := context.WithTimeout(t.Context(), 700*time.Millisecond)
			defer stop()
			if code, body := call(short, "ExecuteChangeSet"); code != http.StatusOK || short.Err() == nil || backend.called("DescribeStacks") < 2 {
				t.Fatalf("a stack in progress was refused: %d %s", code, body)
			}
			for action, want := range map[string]int{"DescribeStackEvents": 200, "GetTemplate": 200, "DescribeStackResources": 400, "ListStackResources": 400, "ExecuteChangeSet": 400, "ListStacks": 400, "DescribeStacks all": 400} {
				if code, body := call(t.Context(), action); code != want {
					t.Errorf("%s of a stack in progress: %d %s", action, code, body)
				}
			}
			code, body := call(t.Context(), "DescribeStacks")
			if strings.Contains(body, "<Code>Throttling</Code>") { // The backend is busy for one call.
				code, body = call(t.Context(), "DescribeStacks")
			}
			if code != http.StatusOK || !strings.Contains(body, "CREATE_IN_PROGRESS") {
				t.Fatalf("a stack in progress: %d %s", code, body)
			}
			if strings.Contains(webACLs(), "perimeter") || backend.called("ExecuteChangeSet") != 1 || backend.called("DeleteStack") != 0 {
				t.Errorf("web ACLs %s, calls %v", webACLs(), backend.calls)
			}
			if end == "deleted" {
				if code, body := call(t.Context(), "DeleteStack"); code != http.StatusOK || len(rs.plans) != 0 || backend.called("DeleteStack") != 1 {
					t.Errorf("%d %s, calls %v", code, body, backend.calls)
				}
				return
			}
			backend.set(end)
			// The caller leaves while Tenka finishes the stack.
			leaving, leave := context.WithCancel(t.Context())
			backend.during = func(operation string) {
				if operation == "DescribeStackResources" {
					leave()
				}
			}
			refused := ""
			for range 4 {
				if _, body := call(leaving, "DescribeStackEvents"); strings.Contains(body, "rollback requested") {
					refused = body
					break
				}
				if len(rs.plans) != 1 || leaving.Err() != nil {
					break
				}
			}
			backend.during = nil
			if end == "ROLLBACK_COMPLETE" {
				if refused == "" || len(rs.plans) != 0 || backend.called("DeleteStack") != 1 {
					t.Errorf("a failed stack was kept: calls %v", backend.calls)
				}
				return
			}
			if leaving.Err() == nil {
				t.Error("Tenka did not finish a complete stack")
			}
			published := false
			for range 2 {
				_, body := call(t.Context(), "DescribeStacks")
				published = published || strings.Contains(body, ":global/webacl/perimeter-train/")
			}
			if !published || !strings.Contains(webACLs(), "perimeter-train") || backend.called("ExecuteChangeSet") != 1 || backend.called("DeleteStack") != 0 {
				t.Errorf("the stack was not published: web ACLs %s, calls %v", webACLs(), backend.calls)
			}
		})
	}
}

// The emulator has finished the stack, but does not answer Tenka's own call. The
// stack stays, and nobody sees it as complete before Tenka has finished, too.
func TestACompositeStackSurvivesACallWithoutAnAnswer(t *testing.T) {
	for operation, template := range map[string]string{
		"DescribeStackResources": edgeTemplate, "DescribeStackResources of pools": totpPoolStack, "ListUserPoolClients": totpPoolStack, "SetUserPoolMfaConfig": totpPoolStack, "GetUserPoolMfaConfig": totpPoolStack,
	} {
		for _, cut := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, cut %v", operation, cut), func(t *testing.T) { surviveCallsWithoutAnAnswer(t, operation, template, cut) })
		}
	}
}

func surviveCallsWithoutAnAnswer(t *testing.T, operation, template string, cut bool) {
	backend, emulator := slowEmulator(t)
	backend.cut = cut
	rs := &routedStacks{edge: template == edgeTemplate, poolMFA: template == totpPoolStack, plans: map[string]*routedPlan{}}
	call := func(form url.Values) (int, string) {
		t.Helper()
		w := httptest.NewRecorder()
		if !rs.serve(t.Context(), w, emulator, "us-east-1", []byte(form.Encode())) {
			t.Fatalf("%s was not handled", form.Get("Action"))
		}
		return w.Code, w.Body.String()
	}
	backend.set("CREATE_COMPLETE")
	failing, _, _ := strings.Cut(operation, " ")
	backend.failing[failing] = 3
	create := cfnFields("CreateStack", "Survey")
	create.Set("TemplateBody", template)
	if template == edgeTemplate {
		create.Set("Action", "CreateChangeSet")
		create.Set("ChangeSetType", "CREATE")
		create.Set("ChangeSetName", "Provision")
	}
	if code, body := call(create); code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	if template == edgeTemplate {
		execute := cfnFields("ExecuteChangeSet", "Survey")
		execute.Set("ChangeSetName", "Provision")
		if code, body := call(execute); code != http.StatusOK {
			t.Fatalf("%d %s", code, body)
		}
	}
	pending := 0
	for polls := 0; ; polls++ {
		if polls == 20 {
			t.Fatalf("the stack is never complete, calls %v", backend.calls)
		}
		code, body := call(cfnFields([]string{"DescribeStackEvents", "DescribeStacks"}[polls%2], "Survey"))
		if code == http.StatusOK {
			if !strings.Contains(body, "CREATE_COMPLETE") || backend.called(failing) < 4 || rs.plans[backend.stack].created == "" {
				t.Errorf("published too early: %s, calls %v", body, backend.calls)
			}
			break
		}
		if !strings.Contains(body, "<Code>Throttling</Code>") {
			t.Errorf("%d %s", code, body)
		}
		if strings.Contains(body, "Tenka has not finished") {
			pending++
		}
	}
	if pending == 0 || backend.called("DeleteStack") != 0 {
		t.Errorf("%d answers without a decision, calls %v", pending, backend.calls)
	}
}

// The ID of a resource or of an operation names no stack. While a composite stack
// is not complete, a question with one could show a part of it.
func TestAnIDShowsNoUnfinishedStack(t *testing.T) {
	backend, emulator := slowEmulator(t)
	routes := &ServiceRoutes{external: map[string]bool{"cloudformation": true}, emulator: emulator, stacks: &routedStacks{edge: true, plans: map[string]*routedPlan{}}}
	asRole := roleSender(t, routes)
	operator := func(form url.Values) *httptest.ResponseRecorder { return operatorCall(t, routes, form) }
	callers := map[string]func(url.Values) *httptest.ResponseRecorder{"the operator": operator, "a role": func(form url.Values) *httptest.ResponseRecorder {
		return asRole(t.Context(), "cloudformation", "", form.Encode())
	}}
	question := func(id string) url.Values {
		return url.Values{"Action": {"DescribeStackResources"}, "Version": {"2010-05-15"}, "PhysicalResourceId": {id}}
	}
	events := url.Values{"Action": {"DescribeEvents"}, "Version": {"2010-05-15"}, "OperationId": {"one"}}
	change := url.Values{"Action": {"CreateChangeSet"}, "Version": {"2010-05-15"}, "StackName": {"Survey"}, "ChangeSetName": {"Provision"}, "ChangeSetType": {"CREATE"}, "TemplateBody": {edgeTemplate}}
	withheld := func(when string) {
		t.Helper()
		for name, ask := range callers {
			for _, id := range []string{"aws-waf-logs-training", "another"} {
				if w := ask(question(id)); w.Code < 400 || backend.called("DescribeStackResources") != 0 {
					t.Errorf("%s, %s asked for %s: %d %s", when, name, id, w.Code, w.Body)
				}
			}
			if w := ask(events); w.Code < 400 || backend.called("DescribeEvents") != 0 {
				t.Errorf("%s, %s asked for an operation: %d %s", when, name, w.Code, w.Body)
			}
		}
	}
	if w := operator(change); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	withheld("before the change set")
	execute := cfnFields("ExecuteChangeSet", "Survey")
	execute.Set("ChangeSetName", "Provision")
	short, stop := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer stop()
	routes.Forward(httptest.NewRecorder(), operatorRequest(short, "cloudformation", "", execute.Encode()))
	withheld("in progress")
	backend.set("CREATE_COMPLETE")
	for range 2 { // The backend can be busy for one call.
		operator(cfnFields("DescribeStacks", "Survey"))
	}
	for name, ask := range callers {
		inventory := backend.called("DescribeStackResources")
		if w := ask(question("aws-waf-logs-training")); w.Code < 400 || backend.called("DescribeStackResources") != inventory {
			t.Errorf("%s asked for a resource of the stack: %d %s", name, w.Code, w.Body)
		}
		for _, form := range []url.Values{question("another"), events} {
			if w := ask(form); w.Code != http.StatusOK {
				t.Errorf("%s asked for %v: %d %s", name, form, w.Code, w.Body)
			}
		}
	}
	// A deletion that has begun can have removed a part.
	for _, plan := range routes.stacks.plans {
		plan.failed = true
	}
	backend.mu.Lock()
	backend.calls = map[string]int{}
	backend.mu.Unlock()
	withheld("after a failed deletion")
}

// The router looks at a request, and the backend answers it later. A composite stack
// that begins in between would be in the answer, without the part of Tenka.
func TestNoCompositeStackBeginsDuringAnEarlierQuestion(t *testing.T) {
	for _, role := range []bool{false, true} {
		backend, emulator := slowEmulator(t)
		routes := &ServiceRoutes{external: map[string]bool{"cloudformation": true}, emulator: emulator, stacks: &routedStacks{edge: true, plans: map[string]*routedPlan{}}}
		asRole := roleSender(t, routes)
		arrived, free, answers := make(chan string, 8), make(chan struct{}), make(chan *httptest.ResponseRecorder, 2)
		release := sync.OnceFunc(func() { close(free) })
		t.Cleanup(release)
		backend.during = func(operation string) {
			arrived <- operation
			if operation == "DescribeStacks" {
				<-free
			}
		}
		operator := func(body string) {
			w := httptest.NewRecorder()
			routes.Forward(w, operatorRequest(t.Context(), "cloudformation", "", body))
			answers <- w
		}
		const every = "Action=DescribeStacks&Version=2010-05-15"
		if role {
			go func() { answers <- asRole(t.Context(), "cloudformation", "", every) }()
		} else {
			go operator(every)
		}
		if got := soon(t, "the question", arrived); got != "DescribeStacks" {
			t.Fatal(got)
		}
		change := url.Values{"Action": {"CreateChangeSet"}, "Version": {"2010-05-15"}, "StackName": {"Survey"}, "ChangeSetName": {"Provision"}, "ChangeSetType": {"CREATE"}, "TemplateBody": {edgeTemplate}}
		go operator(change.Encode())
		select {
		case operation := <-arrived:
			t.Errorf("a role %v: %s reached the backend during an earlier question", role, operation)
		case <-time.After(50 * time.Millisecond):
		}
		release()
		for range 2 {
			if w := soon(t, "an answer", answers); w.Code != http.StatusOK {
				t.Errorf("a role %v: %d %s", role, w.Code, w.Body)
			}
		}
		if backend.called("CreateChangeSet") != 1 || len(routes.stacks.plans) != 1 {
			t.Errorf("a role %v: calls %v", role, backend.calls)
		}
	}
}

// Tenka reads the template of a request before it sends the request. If a composite
// stack with the same name begins meanwhile, the request does not reach its part in
// the backend.
func TestARequestForAStackThatBeganDuringItsPreparationIsNotSent(t *testing.T) {
	for _, begins := range []bool{false, true} {
		for _, types := range [][]string{nil, provision.Types} {
			for _, role := range []bool{false, true} {
				f := newFakeEmulator(t)
				f.template, f.state = testTemplate(testPool), "UPDATE_COMPLETE"
				f.objects["/templates/t.json"] = testTemplate(testPool)
				routes := compositeRoutes(t, f, types)
				gate := func() func() {
					short, stop := context.WithTimeout(t.Context(), 5*time.Second)
					defer stop()
					release, err := routes.stacks.mu.write(short)
					if err != nil {
						t.Errorf("a role %v, types %v: the request keeps its place: %v", role, types, err)
						return func() {}
					}
					return release
				}
				f.more = func(_ http.ResponseWriter, _ *http.Request, operation string, _ url.Values, _ []byte) bool {
					if begins && operation == "GET /templates/t.json" {
						release := gate()
						routes.stacks.plans["new"] = &routedPlan{region: "us-east-1", name: "s", id: "new"}
						release()
					}
					return false
				}
				form := url.Values{"Action": {"UpdateStack"}, "Version": {"2010-05-15"}, "StackName": {"s"}, "TemplateURL": {"https://s3.us-east-1.amazonaws.com/templates/t.json"}}
				var w *httptest.ResponseRecorder
				if role {
					w = roleSender(t, routes)(t.Context(), "cloudformation", "", form.Encode())
				} else {
					w = operatorCall(t, routes, form)
				}
				if sent := f.called("UpdateStack") != 0; sent == begins || (w.Code == http.StatusOK) == begins || begins && !strings.Contains(w.Body.String(), "<Code>Throttling</Code>") {
					t.Errorf("begins %v, a role %v, types %v: %d %s, calls %v", begins, role, types, w.Code, w.Body, f.calls)
				}
				gate()()
			}
		}
	}
}

// blockedClient does not read its answer until free is closed.
type blockedClient struct {
	*httptest.ResponseRecorder
	writing chan struct{} // gets a value when the answer begins
	free    chan struct{}
}

func (c blockedClient) WriteHeader(status int) {
	c.writing <- struct{}{}
	<-c.free
	c.ResponseRecorder.WriteHeader(status)
}

func (c blockedClient) Write(data []byte) (int, error) {
	if c.Code == 0 {
		c.WriteHeader(http.StatusOK)
	}
	return c.ResponseRecorder.Write(data)
}

func TestASlowClientHoldsNobodyUp(t *testing.T) {
	for name, test := range map[string]struct {
		role                     bool
		service, operation, body string
		status                   int
	}{
		"a pool":                        {false, "cognito-idp", "GetUserPoolMfaConfig", `{"UserPoolId":"us-east-1_Other"}`, 200},
		"a pool for a role":             {true, "cognito-idp", "GetUserPoolMfaConfig", `{"UserPoolId":"us-east-1_Other"}`, 200},
		"a pool of an unfinished stack": {false, "cognito-idp", "CreateUserPoolClient", `{"UserPoolId":"us-east-1_Fenced"}`, 409},
		"another stack for a role":      {true, "cloudformation", "", cfnFields("DescribeStacks", "Other").Encode(), 200},
		"another stack":                 {false, "cloudformation", "", cfnFields("DescribeStackEvents", "Other").Encode(), 200},
		"a composite stack":             {false, "cloudformation", "", cfnFields("DescribeStacks", "Survey").Encode(), 200},
		"every stack":                   {false, "cloudformation", "", "Action=DescribeStacks&Version=2010-05-15", 400},
		"a refused change":              {false, "cloudformation", "", cfnFields("UpdateStack", "Survey").Encode(), 501},
		"a web ACL":                     {false, "wafv2", "ListWebACLs", `{"Scope":"CLOUDFRONT"}`, 200},
	} {
		backend, emulator := slowEmulator(t)
		backend.set("CREATE_COMPLETE")
		survey := &routedPlan{region: "us-east-1", name: "Survey", id: backend.stack, created: "2026-01-01T00:00:00Z"}
		fenced := &routedPlan{region: "us-east-1", name: "Fenced", id: "fenced", failed: true, poolMFA: map[string]string{"Pool": "ON"}, physical: map[string]string{"Pool": "us-east-1_Fenced"}}
		routes := &ServiceRoutes{external: map[string]bool{"cloudformation": true, "cognito-idp": true, "wafv2": true}, emulator: emulator, roles: &emulatorRoleGrants{},
			stacks: &routedStacks{edge: true, waf: true, poolMFA: true, plans: map[string]*routedPlan{backend.stack: survey, "fenced": fenced}}}
		as := signer{"ExampleRole01", "synthetic-role-secret", "synthetic-only-session"}
		grantRole(t, routes, as, time.Now().Add(time.Hour))
		client := blockedClient{&httptest.ResponseRecorder{Body: &bytes.Buffer{}}, make(chan struct{}, 1), make(chan struct{})}
		release := sync.OnceFunc(func() { close(client.free) })
		t.Cleanup(release)
		served := make(chan bool, 1)
		go func() {
			if test.role {
				served <- routes.ForwardEmulatorRole(client, roleRequest(t.Context(), as, test.service, test.operation, test.body, time.Now()))
			} else {
				served <- routes.Forward(client, operatorRequest(t.Context(), test.service, test.operation, test.body))
			}
		}()
		soon(t, name+": the answer", client.writing)
		short, stop := context.WithTimeout(t.Context(), 2*time.Second)
		defer stop()
		if _, unlock, err := (emulatorPools{emulator}).Reserve(short); err != nil {
			t.Errorf("%s: a sign-in waits for the client: %v", name, err)
		} else {
			unlock()
		}
		other := httptest.NewRecorder()
		if routes.Forward(other, operatorRequest(short, "cloudformation", "", cfnFields("DescribeStackEvents", "Survey").Encode())); other.Code != http.StatusOK {
			t.Errorf("%s: another request waits for the client: %d %s", name, other.Code, other.Body)
		}
		release()
		if !soon(t, name+": the end", served) || client.Code != test.status || client.Body.Len() == 0 {
			t.Errorf("%s: HTTP %d %s", name, client.Code, client.Body)
		}
	}
}

// The router and then the simulator itself see each request. The one that serves
// it also sends the only status.
func TestARequestForTheSimulatorGetsNoAnswerFromTheRouter(t *testing.T) {
	routes := &ServiceRoutes{external: map[string]bool{"cloudformation": true}, emulator: &localEmulator{}}
	w := httptest.NewRecorder()
	if routes.Forward(w, operatorRequest(t.Context(), "dynamodb", "ListTables", "{}")) {
		t.Error("the router took the request")
	}
	if w.WriteHeader(http.StatusTeapot); w.Code != http.StatusTeapot {
		t.Errorf("the router answered with HTTP %d", w.Code)
	}
}

// Nobody may add a client to a pool before its MFA policy is set.
func TestAPoolStackInProgressTakesNoClient(t *testing.T) {
	backend, emulator := slowEmulator(t)
	rs := &routedStacks{poolMFA: true, plans: map[string]*routedPlan{}}
	client := func() bool {
		return rs.poolAccess("us-east-1", []string{routeTargets["cognito-idp"] + "CreateUserPoolClient"}, []byte(`{"UserPoolId":"us-east-1_Survey"}`))
	}
	create := cfnFields("CreateStack", "Survey")
	create.Set("TemplateBody", totpPoolStack)
	short, stop := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer stop()
	w := httptest.NewRecorder()
	if !rs.serve(short, w, emulator, "us-east-1", []byte(create.Encode())) || w.Code != http.StatusOK || client() || backend.called("DeleteStack") != 0 {
		t.Fatalf("%d %s, client allowed: %v, calls %v", w.Code, w.Body, client(), backend.calls)
	}
	backend.set("CREATE_COMPLETE")
	for range 3 { // The backend can be busy.
		rs.serve(t.Context(), httptest.NewRecorder(), emulator, "us-east-1", []byte(cfnFields("DescribeStacks", "Survey").Encode()))
	}
	if !client() || backend.called("SetUserPoolMfaConfig") != 1 || backend.called("CreateStack") != 1 || backend.called("DeleteStack") != 0 {
		t.Errorf("client allowed: %v, calls %v", client(), backend.calls)
	}
}

// One stack holds the lock while Tenka prepares it. Other requests wait for it,
// but not longer than their callers.
func TestRequestsBehindACompositeStackCanBeCancelled(t *testing.T) {
	backend, emulator := slowEmulator(t)
	backend.set("CREATE_COMPLETE")
	entered, finish := make(chan struct{}, 1), make(chan struct{})
	release := sync.OnceFunc(func() { close(finish) })
	t.Cleanup(release)
	routes := &ServiceRoutes{external: map[string]bool{"cloudformation": true, "cognito-idp": true, "wafv2": true}, emulator: emulator}
	routes.stacks = &routedStacks{edge: true, waf: true, poolMFA: true, plans: map[string]*routedPlan{}, render: func(context.Context, string, string, []byte, stackInput) ([]byte, error) {
		entered <- struct{}{}
		<-finish
		return nil, nil
	}}
	forward := func(ctx context.Context, service, operation, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		if !routes.Forward(w, operatorRequest(ctx, service, operation, body)) {
			t.Errorf("%s was not delegated", service)
		}
		return w
	}
	change := url.Values{"Action": {"CreateChangeSet"}, "Version": {"2010-05-15"}, "StackName": {"Survey"}, "ChangeSetName": {"Provision"}, "ChangeSetType": {"CREATE"}, "TemplateBody": {edgeTemplate}}
	created := make(chan *httptest.ResponseRecorder, 1)
	go func() { created <- forward(t.Context(), "cloudformation", "", change.Encode()) }()
	select {
	case <-entered:
	case w := <-created:
		t.Fatalf("the stack was refused before Tenka prepared it: %d %s", w.Code, w.Body)
	case <-time.After(5 * time.Second):
		t.Fatal("Tenka does not prepare the stack")
	}
	waiting := map[string][3]string{
		"a stack": {"cloudformation", "", cfnFields("DescribeStacks", "Other").Encode()}, "a pool": {"cognito-idp", "CreateUserPoolClient", `{"UserPoolId":"us-east-1_Other"}`}, "a web ACL": {"wafv2", "ListWebACLs", `{"Scope":"CLOUDFRONT"}`},
	}
	for name, request := range waiting {
		ctx, cancel := context.WithCancel(t.Context())
		answered := make(chan *httptest.ResponseRecorder, 1)
		go func() { answered <- forward(ctx, request[0], request[1], request[2]) }()
		select {
		case w := <-answered:
			t.Errorf("%s did not wait: %d %s", name, w.Code, w.Body)
		case <-time.After(50 * time.Millisecond):
		}
		cancel()
		select {
		case w := <-answered:
			if w.Code < 400 || !strings.Contains(w.Body.String(), "Retry later") {
				t.Errorf("%s: %d %s", name, w.Code, w.Body)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("%s still waits after its caller left", name)
		}
	}
	if backend.called("DescribeStacks")+backend.called("CreateUserPoolClient") != 0 {
		t.Errorf("a cancelled request was sent: %v", backend.calls)
	}
	release()
	if w := soon(t, "the stack", created); w.Code != http.StatusOK {
		t.Fatalf("the stack was refused: %d %s", w.Code, w.Body)
	}
	for name, request := range waiting {
		if w := forward(briefly(t), request[0], request[1], request[2]); w.Code != http.StatusOK {
			t.Errorf("%s after the stack: %d %s", name, w.Code, w.Body)
		}
	}
}

// A request can wait twice for a composite stack and once for its preparation.
// The call to the emulator still has its own time after the longest waits.
func TestAnAdmittedCallHasItsWholeTime(t *testing.T) {
	backend, emulator := slowEmulator(t)
	backend.set("CREATE_COMPLETE")
	rs := &routedStacks{plans: map[string]*routedPlan{}}
	routes := &ServiceRoutes{external: map[string]bool{"cloudformation": true}, emulator: emulator, stacks: rs}
	ends := make(chan time.Time, 1)
	emulator.transport.Proxy = func(r *http.Request) (*url.URL, error) {
		end, _ := r.Context().Deadline()
		ends <- end
		short, stop := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer stop()
		if _, err := rs.mu.write(short); err == nil {
			t.Error("another stack begins during the call")
		}
		return nil, nil
	}
	start, w := time.Now(), httptest.NewRecorder()
	if !routes.Forward(w, operatorRequest(t.Context(), "cloudformation", "", cfnFields("DescribeStacks", "Other").Encode())) || w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if left := (<-ends).Sub(start) - 2*relayDeadline - provisionDeadline; left < relayDeadline {
		t.Errorf("the call has only %v after the longest waits", left)
	}
	if finish, err := rs.mu.write(briefly(t)); err != nil {
		t.Errorf("after the call: %v", err)
	} else {
		finish()
	}
}
