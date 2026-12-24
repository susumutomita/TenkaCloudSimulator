package aws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// lifeBackend keeps one stack as the AWS Emulator does: a repeated creation
// returns the same IDs, a different one with the same names is refused, and a
// change set runs once. Every call can lose its answer, before or after the
// backend has carried it out.
type lifeBackend struct {
	t        *testing.T
	kind     string // of the client's creation: CreateChangeSet or CreateStack
	template string
	creation string                 // the creation that made the stack
	status   string                 // of the stack; empty without one
	lost     map[string]string      // operation to what happens to its next call
	calls    []string               // operation and stack
	owned    map[string]any         // logging configurations and MFA policies
	denied   string                 // the owner refuses a logging configuration of this web ACL
	budget   int                    // how many calls for Tenka's part still get an answer
	foreign  int                    // how many reads show the logging configuration of somebody else
	forgets  bool                   // a deleted stack is unknown at once
	during   func(operation string) // runs before each answer
}

const (
	lifeStack  = "arn:aws:cloudformation:us-east-1:123456789012:stack/Traffic/one"
	lifeChange = "arn:aws:cloudformation:us-east-1:123456789012:changeSet/New/one"
)

// lifeTemplate has web ACLs with logging configurations, or user pools.
func lifeTemplate(pools bool, count int) string {
	var body strings.Builder
	body.WriteString("Resources:\n")
	if !pools {
		body.WriteString("  Archive: {Type: AWS::Logs::LogGroup}\n")
	}
	for i := range count {
		if pools {
			fmt.Fprintf(&body, "  Item%d: {Type: AWS::Cognito::UserPool, Properties: {MfaConfiguration: 'ON', EnabledMfas: [SOFTWARE_TOKEN_MFA]}}\n", i)
		} else {
			fmt.Fprintf(&body, "  Item%[1]d: {Type: AWS::WAFv2::WebACL, Properties: {Scope: REGIONAL}}\n  Log%[1]d: {Type: AWS::WAFv2::LoggingConfiguration, Properties: {ResourceArn: !GetAtt Item%[1]d.Arn, LogDestinationConfigs: [!GetAtt Archive.Arn]}}\n", i)
		}
	}
	return body.String()
}

func newLife(t *testing.T, kind, template string) (*lifeBackend, *routedStacks, func(form url.Values) *httptest.ResponseRecorder) {
	b := &lifeBackend{t: t, kind: kind, template: template, lost: map[string]string{}, owned: map[string]any{}, budget: 1 << 20}
	server := httptest.NewTLSServer(b)
	t.Cleanup(server.Close)
	emulator := &localEmulator{host: server.Listener.Addr().String(), key: "LOCALTEST", secret: "test-only-synthetic-owner", transport: server.Client().Transport.(*http.Transport)}
	rs := &routedStacks{waf: true, poolMFA: true, plans: map[string]*routedPlan{}}
	return b, rs, func(form url.Values) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		if !rs.serve(t.Context(), w, emulator, "us-east-1", []byte(form.Encode())) {
			w.Code = 0 // The request goes to the backend as it is.
		}
		return w
	}
}

// ask is a request of the client by the names that it knows.
func (b *lifeBackend) ask(action string) url.Values {
	form := cfnFields(action, "Traffic")
	if strings.HasSuffix(action, "ChangeSet") {
		form.Set("ChangeSetName", "New")
	}
	if action == b.kind {
		form.Set("TemplateBody", b.template)
	}
	if action == "CreateChangeSet" {
		form.Set("ChangeSetType", "CREATE")
	}
	return form
}

// sent returns the calls that are no reads.
func (b *lifeBackend) sent() (changes []string) {
	for _, call := range b.calls {
		if !strings.HasPrefix(call, "Describe") && !strings.HasPrefix(call, "Get") && !strings.HasPrefix(call, "List") {
			changes = append(changes, call)
		}
	}
	return changes
}

func (b *lifeBackend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	form, _ := url.ParseQuery(string(body))
	_, target, _ := strings.Cut(r.Header.Get("X-Amz-Target"), ".")
	operation := form.Get("Action") + target
	b.calls = append(b.calls, strings.TrimSpace(operation+" "+form.Get("StackName")))
	if b.during != nil {
		b.during(operation)
	}
	fate := b.lost[operation]
	delete(b.lost, operation)
	answer := httptest.NewRecorder()
	if fate == "" || strings.HasPrefix(fate, "after") {
		if target != "" {
			if b.budget--; b.budget < 0 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			b.answerOwner(answer, operation, body)
		} else {
			b.answerStacks(answer, operation, form)
		}
	}
	switch _, how, _ := strings.Cut(fate, " "); how {
	case "cut":
		w.Header().Set("Content-Length", "2000")
		_, _ = io.WriteString(w, "<"+operation)
	case "unavailable":
		w.WriteHeader(http.StatusServiceUnavailable)
	case "failed":
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, "<ErrorResponse><Error><Code>InternalFailure</Code></Error></ErrorResponse>")
	case "unknown":
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, "<ErrorResponse><Error><Code>ChangeSetNotFound</Code><Message>ChangeSet ["+form.Get("ChangeSetName")+"] does not exist</Message></Error></ErrorResponse>")
	case "garbled":
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, "<html>")
	case "hollow":
		_, _ = io.WriteString(w, regexp.MustCompile("<StackStatus>.*</StackStatus>|<member>(<StackId>[^<]*</StackId>)?<LogicalResourceId>Item0.*?</member>").ReplaceAllString(answer.Body.String(), ""))
	case "accepted":
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write(answer.Body.Bytes())
	case "refused":
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, "<ErrorResponse><Error><Code>Throttling</Code><Message>Rate exceeded</Message></Error></ErrorResponse>")
	default:
		w.WriteHeader(answer.Code)
		_, _ = w.Write(answer.Body.Bytes())
	}
}

func (b *lifeBackend) answerStacks(w http.ResponseWriter, operation string, form url.Values) {
	refuse := func(code, message string) {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, "<ErrorResponse><Error><Code>%s</Code><Message>%s</Message></Error></ErrorResponse>", code, message)
	}
	stack, change := form.Get("StackName"), form.Get("ChangeSetName")
	result := "<StackId>" + lifeStack + "</StackId>"
	switch operation {
	case "CreateChangeSet", "CreateStack":
		if b.creation == "" {
			b.creation, b.status = form.Encode(), map[bool]string{true: stackInReview, false: "CREATE_COMPLETE"}[operation == "CreateChangeSet"]
		}
		if b.creation != form.Encode() || operation == "CreateStack" && !form.Has("ClientRequestToken") {
			refuse("AlreadyExistsException", "mismatch")
			return
		}
		if operation == "CreateChangeSet" {
			result += "<Id>" + lifeChange + "</Id>"
		}
	default:
		if b.status == "" {
			refuse("ValidationError", "Stack ["+stack+"] does not exist")
			return
		}
		if change != "" && b.creation == "" {
			refuse("ChangeSetNotFound", "ChangeSet ["+change+"] does not exist")
			return
		}
		named := stack == lifeStack || stack == "Traffic" || stack == "" && change == lifeChange // The ARN of a change set is enough.
		if !named || change != "" && change != lifeChange && change != "New" {
			b.t.Errorf("%s of another stack: %v", operation, form)
		}
	}
	switch operation {
	case "ExecuteChangeSet":
		if b.status != stackInReview {
			refuse("InvalidChangeSetStatus", "cannot be executed in its current execution status")
			return
		}
		b.status = "CREATE_COMPLETE"
	case "DescribeChangeSet":
	case "DescribeStacks":
		result = "<Stacks><member>" + result + "<StackName>Traffic</StackName><StackStatus>" + b.status + "</StackStatus></member></Stacks>"
	case "DescribeStackResources":
		id, rows := result, ""
		row := func(name, kind, physical string) {
			rows += "<member>" + id + "<LogicalResourceId>" + name + "</LogicalResourceId><ResourceType>" + kind + "</ResourceType><PhysicalResourceId>" + physical + "</PhysicalResourceId><ResourceStatus>CREATE_COMPLETE</ResourceStatus></member>"
		}
		for i := range strings.Count(b.template, "  Item") {
			name := fmt.Sprintf("Item%d", i)
			if strings.Contains(b.template, "UserPool") {
				row(name, routedPoolType, "us-east-1_"+name)
			} else {
				row(name, stackWebACL, fmt.Sprintf("%s|11111111-1111-4111-8111-%012d|REGIONAL", name, i))
			}
		}
		if strings.Contains(b.template, "Archive:") {
			row("Archive", "AWS::Logs::LogGroup", "aws-waf-logs-traffic")
		}
		if b.status == stackInReview {
			rows = ""
		}
		result = "<StackResources>" + rows + "</StackResources>"
	case "DeleteChangeSet":
		if b.creation = ""; b.status != stackInReview {
			b.t.Error("a change set that has run was deleted")
		}
	case "DeleteStack":
		if b.creation, b.status = "", "DELETE_COMPLETE"; b.forgets {
			b.status = ""
		}
	}
	fmt.Fprintf(w, "<%[1]sResponse><%[1]sResult>%[2]s</%[1]sResult></%[1]sResponse>", operation, result)
}

func (b *lifeBackend) answerOwner(w http.ResponseWriter, operation string, body []byte) {
	var in map[string]any
	_ = json.Unmarshal(body, &in)
	refuse := func(code string) {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"__type": code})
	}
	acl, pool := stringValue(in["ResourceArn"]), stringValue(in["UserPoolId"])
	switch operation {
	case "ListUserPoolClients":
		_, _ = io.WriteString(w, `{"UserPoolClients":[]}`)
	case "SetUserPoolMfaConfig", "GetUserPoolMfaConfig":
		if operation == "SetUserPoolMfaConfig" {
			b.owned[pool] = true
		}
		_, _ = io.WriteString(w, `{"MfaConfiguration":"ON","SoftwareTokenMfaConfiguration":{"Enabled":true}}`)
	case "PutLoggingConfiguration":
		config := object(in["LoggingConfiguration"])
		acl = stringValue(config["ResourceArn"])
		if b.denied != "" && strings.Contains(acl, "/"+b.denied+"/") {
			refuse("AccessDeniedException")
			return
		}
		b.owned[acl] = config
		_ = json.NewEncoder(w).Encode(in)
	case "GetLoggingConfiguration":
		if b.owned[acl] == nil {
			refuse("WAFNonexistentItemException")
			return
		}
		if b.foreign--; b.foreign >= 0 {
			_ = json.NewEncoder(w).Encode(map[string]any{"LoggingConfiguration": map[string]any{"ResourceArn": acl}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"LoggingConfiguration": b.owned[acl]})
	case "DeleteLoggingConfiguration":
		delete(b.owned, acl)
		_, _ = io.WriteString(w, "{}")
	default:
		b.t.Errorf("unexpected %s", operation)
	}
}

var lifeFates = []string{"before cut", "before unavailable", "after cut", "after unavailable"}

// The answer to an execution can get lost, whether the change set runs or not. The
// next request asks the emulator. The stack is then complete with Tenka's part, or
// it still waits for an execution. Nobody sees it without that part.
func TestAStackSurvivesAnExecutionWithoutAnAnswer(t *testing.T) {
	for _, pools := range []bool{false, true} {
		for _, fate := range lifeFates {
			for _, next := range []string{"DescribeStacks", "ExecuteChangeSet", "DescribeStackResources", "DeleteStack", "DeleteChangeSet"} {
				t.Run(fmt.Sprintf("pools %v, %s, then %s", pools, fate, next), func(t *testing.T) {
					b, rs, send := newLife(t, "CreateChangeSet", lifeTemplate(pools, 2))
					if w := send(b.ask("CreateChangeSet")); w.Code != http.StatusOK {
						t.Fatalf("%d %s", w.Code, w.Body)
					}
					b.lost["ExecuteChangeSet"] = fate
					if w := send(b.ask("ExecuteChangeSet")); w.Code < 500 || len(b.owned) != 0 {
						t.Fatalf("%d %s", w.Code, w.Body)
					}
					ran := strings.HasPrefix(fate, "after")
					b.calls = nil
					w := send(b.ask(next))
					switch {
					case next == "DeleteStack" || next == "DeleteChangeSet" && !ran:
						if w.Code != http.StatusOK || len(rs.plans)+len(b.owned) != 0 || !slices.Equal(b.sent(), []string{next + " " + lifeStack}) {
							t.Fatalf("%d %s, sent %v", w.Code, w.Body, b.sent())
						}
						return
					case next == "DeleteChangeSet":
						if w.Code != http.StatusBadRequest || slices.Contains(b.calls, "DeleteChangeSet "+lifeStack) {
							t.Fatalf("%d %s, calls %v", w.Code, w.Body, b.calls)
						}
					case w.Code != http.StatusOK:
						t.Fatalf("%d %s, calls %v", w.Code, w.Body, b.calls)
					}
					// A change set that has run is not executed again.
					if again := slices.Contains(b.calls, "ExecuteChangeSet "+lifeStack); again != (next == "ExecuteChangeSet" && !ran) {
						t.Errorf("executed again: %v, calls %v", again, b.calls)
					}
					if !ran && next != "ExecuteChangeSet" {
						if len(b.owned) != 0 || b.status != stackInReview {
							t.Errorf("a stack in review has %v", b.owned)
						}
						if w := send(b.ask("ExecuteChangeSet")); w.Code != http.StatusOK {
							t.Fatalf("a second execution: %d %s", w.Code, w.Body)
						}
					}
					if w := send(b.ask("DescribeStacks")); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "CREATE_COMPLETE") || len(b.owned) != 2 || rs.plans[lifeStack] == nil || slices.Contains(b.calls, "DeleteStack "+lifeStack) {
						t.Errorf("%d %s, Tenka's part %v, calls %v", w.Code, w.Body, b.owned, b.calls)
					}
				})
			}
		}
	}
}

// Whether a lost execution has begun is unknown until the emulator describes the
// stack. No further execution is sent before that, and none is confirmed. What an
// earlier look has shown does not count.
func TestAnExecutionIsRepeatedOnlyAfterALookAtTheStack(t *testing.T) {
	for _, fate := range lifeFates {
		b, _, send := newLife(t, "CreateChangeSet", lifeTemplate(false, 1))
		send(b.ask("CreateChangeSet"))
		b.lost["ExecuteChangeSet"] = fate
		send(b.ask("ExecuteChangeSet"))
		if strings.HasPrefix(fate, "before") {
			send(b.ask("DescribeStackResources"))
		}
		for _, silence := range []string{"before unavailable", "after hollow"} {
			b.calls, b.lost["DescribeStacks"] = nil, silence
			if w := send(b.ask("ExecuteChangeSet")); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "<Code>Throttling</Code>") || len(b.sent()) != 0 {
				t.Errorf("%s, %s: %d %s, sent %v", fate, silence, w.Code, w.Body, b.sent())
			}
		}
		if w := send(b.ask("ExecuteChangeSet")); w.Code != http.StatusOK || b.status != "CREATE_COMPLETE" {
			t.Errorf("%s: %d %s, calls %v", fate, w.Code, w.Body, b.calls)
		}
	}
	// The change set runs. That is the late answer to the first execution, and to no
	// other one.
	b, rs, send := newLife(t, "CreateChangeSet", lifeTemplate(false, 1))
	send(b.ask("CreateChangeSet"))
	b.lost["ExecuteChangeSet"] = "after cut"
	send(b.ask("ExecuteChangeSet"))
	b.calls, b.status = nil, "CREATE_IN_PROGRESS"
	for _, want := range []int{http.StatusOK, http.StatusBadRequest} {
		if w := send(b.ask("ExecuteChangeSet")); w.Code != want || len(b.sent()) != 0 || rs.plans[lifeStack].created != "" {
			t.Errorf("%d %s, want %d, sent %v", w.Code, w.Body, want, b.sent())
		}
	}
	// The late answer belongs to that one request. A different one gets its own answer
	// and leaves the late one.
	b, _, send = newLife(t, "CreateChangeSet", lifeTemplate(false, 1))
	send(b.ask("CreateChangeSet"))
	kept := b.ask("ExecuteChangeSet")
	kept.Set("DisableRollback", "true")
	if w := send(kept); w.Code != http.StatusBadRequest || b.status != stackInReview {
		t.Errorf("a first execution that keeps failed resources: %d %s, calls %v", w.Code, w.Body, b.calls)
	}
	b.lost["ExecuteChangeSet"] = "after cut"
	send(b.ask("ExecuteChangeSet"))
	b.calls = nil
	for name, change := range map[string]func(form url.Values){
		"keeps failed resources": func(form url.Values) { form.Set("DisableRollback", "true") },
		"names no change set":    func(form url.Values) { form.Del("ChangeSetName") },
		"has another token":      func(form url.Values) { form.Set("ClientRequestToken", "another") },
	} {
		form := b.ask("ExecuteChangeSet")
		change(form)
		if w := send(form); w.Code != http.StatusBadRequest || slices.Contains(b.calls, "ExecuteChangeSet "+lifeStack) {
			t.Errorf("an execution that %s: %d %s, calls %v", name, w.Code, w.Body, b.calls)
		}
	}
	exact := b.ask("ExecuteChangeSet")
	exact.Set("StackName", lifeStack)
	exact.Set("ChangeSetName", lifeChange)
	for _, want := range []int{http.StatusOK, http.StatusBadRequest} {
		if w := send(exact); w.Code != want || slices.Contains(b.calls, "ExecuteChangeSet "+lifeStack) {
			t.Errorf("%d %s, want %d, calls %v", w.Code, w.Body, want, b.calls)
		}
	}
}

// A list that leaves a resource out is no answer. The stack waits for a whole one. A
// resource with a condition can be missing in a whole list.
func TestAListWithoutAResourceChangesNothing(t *testing.T) {
	b, rs, send := newLife(t, "CreateChangeSet", "Conditions:\n  Never: !Equals [a, b]\n"+lifeTemplate(false, 2)+"  Extra: {Type: AWS::SNS::Topic, Condition: Never}\n")
	send(b.ask("CreateChangeSet"))
	b.lost["DescribeStackResources"] = "after hollow"
	if send(b.ask("ExecuteChangeSet")); rs.plans[lifeStack] == nil || rs.plans[lifeStack].failed || len(b.owned) != 0 {
		t.Fatalf("plans %v, Tenka's part %v, calls %v", rs.plans, b.owned, b.calls)
	}
	if w := send(b.ask("DescribeStacks")); w.Code != http.StatusOK || len(b.owned) != 2 {
		t.Errorf("%d %s, Tenka's part %v", w.Code, w.Body, b.owned)
	}
}

// Without an answer to its creation, the IDs of a stack are unknown. The next
// request by name repeats exactly the prepared creation, and goes on with the IDs
// that the emulator then returns. So nobody executes the reduced template alone.
func TestALostCreationIsRepeatedBeforeAnythingElse(t *testing.T) {
	for name, test := range map[string]struct {
		kind  string
		pools bool
		then  []string
	}{
		"web ACLs":     {"CreateChangeSet", false, []string{"CreateChangeSet", "ExecuteChangeSet", "DescribeStacks", "DeleteChangeSet", "DeleteStack"}},
		"pools":        {"CreateChangeSet", true, []string{"CreateChangeSet", "ExecuteChangeSet", "DescribeStacks", "DeleteChangeSet", "DeleteStack"}},
		"direct pools": {"CreateStack", true, []string{"CreateStack", "DescribeStacks", "DeleteStack"}},
	} {
		for _, fate := range lifeFates {
			for _, next := range test.then {
				for _, byARN := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s, %s, then %s, by ARN %v", name, fate, next, byARN), func(t *testing.T) {
						b, rs, send := newLife(t, test.kind, lifeTemplate(test.pools, 2))
						b.lost[test.kind] = fate
						if w := send(b.ask(test.kind)); w.Code < 500 {
							t.Fatalf("%d %s", w.Code, w.Body)
						}
						form := b.ask(next)
						if byARN && next != test.kind {
							form.Set("StackName", lifeStack)
							if form.Has("ChangeSetName") {
								form.Set("ChangeSetName", lifeChange)
							}
						}
						if len(rs.plans) != 1 || len(b.calls) != 1 {
							t.Fatalf("the creation was forgotten, calls %v", b.calls)
						}
						b.calls = nil
						if w := send(form); w.Code != http.StatusOK {
							t.Fatalf("%d %s, calls %v", w.Code, w.Body, b.calls)
						}
						if b.calls[0] != test.kind+" Traffic" || slices.ContainsFunc(b.calls[1:], func(call string) bool { return strings.HasSuffix(call, " Traffic") }) {
							t.Errorf("calls %v", b.calls)
						}
						if strings.HasPrefix(next, "Delete") {
							if len(rs.plans)+len(b.owned) != 0 {
								t.Errorf("plans %v, Tenka's part %v", rs.plans, b.owned)
							}
							return
						}
						if test.kind == "CreateChangeSet" && next != "ExecuteChangeSet" {
							if w := send(b.ask("ExecuteChangeSet")); w.Code != http.StatusOK {
								t.Fatalf("%d %s", w.Code, w.Body)
							}
						}
						if w := send(b.ask("DescribeStacks")); w.Code != http.StatusOK || rs.plans[lifeStack] == nil || len(b.owned) != 2 {
							t.Errorf("%d %s, Tenka's part %v", w.Code, w.Body, b.owned)
						}
					})
				}
			}
		}
	}
}

// Only the IDs or a clear refusal decide what became of a creation. Until then, or
// if the names belong to something else, no other request for the stack is sent.
func TestAnUnprovenStackIsNeitherUsedNorDeleted(t *testing.T) {
	const other = "arn:aws:cloudformation:us-east-1:123456789012:stack/Traffic/other"
	for _, action := range []string{"ExecuteChangeSet", "DescribeStacks", "DescribeChangeSet", "DeleteChangeSet", "DeleteStack", "UpdateStack"} {
		b, rs, send := newLife(t, "CreateChangeSet", lifeTemplate(false, 1))
		b.lost["CreateChangeSet"] = "before cut"
		send(b.ask("CreateChangeSet"))
		list := cfnFields("ListStacks", "")
		list.Del("StackName")
		if w := send(list); w.Code != http.StatusBadRequest {
			t.Errorf("the list of stacks: %d", w.Code)
		}
		for _, fate := range []string{"before cut", "after cut", "after unavailable"} {
			b.calls, b.lost["CreateChangeSet"] = nil, fate
			if w := send(b.ask(action)); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "<Code>Throttling</Code>") || len(rs.plans) != 1 || !slices.Equal(b.sent(), []string{"CreateChangeSet Traffic"}) {
				t.Errorf("%s, %s: %d %s, sent %v", action, fate, w.Code, w.Body, b.sent())
			}
		}
		// Meanwhile somebody else has used the names.
		b.calls, b.creation = nil, "another creation"
		if w := send(b.ask(action)); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "nothing of it exists") || len(rs.plans) != 0 || !slices.Equal(b.sent(), []string{"CreateChangeSet Traffic"}) {
			t.Errorf("%s with the names of another stack: %d %s, sent %v", action, w.Code, w.Body, b.sent())
		}
		if w := send(b.ask("DescribeStacks")); w.Code != 0 {
			t.Errorf("%s: the other stack is not free: %d %s", action, w.Code, w.Body)
		}
	}
	b, rs, send := newLife(t, "CreateStack", lifeTemplate(true, 1))
	b.lost["CreateStack"] = "after cut"
	send(b.ask("CreateStack"))
	// A list of all stacks asks nothing about one without an ID.
	all := cfnFields("DescribeStacks", "")
	all.Del("StackName")
	b.calls = nil
	if w := send(all); w.Code != http.StatusBadRequest || len(b.calls) != 0 || len(rs.plans) != 1 {
		t.Errorf("all stacks: %d %s, calls %v", w.Code, w.Body, b.calls)
	}
	// The emulator knows a stack by the token of its creation. A stack that has the
	// name and not the token belongs to somebody else.
	for _, action := range []string{"CreateStack", "DescribeStacks", "DeleteStack"} {
		b, rs, send := newLife(t, "CreateStack", lifeTemplate(true, 1))
		b.lost["CreateStack"] = "before cut"
		send(b.ask("CreateStack"))
		b.calls, b.creation, b.status = nil, "another creation", "CREATE_COMPLETE"
		if w := send(b.ask(action)); w.Code != http.StatusBadRequest || len(rs.plans) != 0 || !slices.Equal(b.sent(), []string{"CreateStack Traffic"}) {
			t.Errorf("%s with the name of another stack: %d %s, sent %v", action, w.Code, w.Body, b.sent())
		}
		if w := send(b.ask("DescribeStacks")); w.Code != 0 {
			t.Errorf("%s: the other stack is not free: %d %s", action, w.Code, w.Body)
		}
	}
	// The answer can name a stack that is not the one of the request.
	b, rs, send = newLife(t, "CreateChangeSet", lifeTemplate(false, 1))
	b.lost["CreateChangeSet"] = "after cut"
	send(b.ask("CreateChangeSet"))
	earlier := b.ask("DescribeStacks")
	earlier.Set("StackName", other)
	if w := send(earlier); w.Code != 0 || rs.plans[lifeStack] == nil || slices.Contains(b.calls, "DescribeStacks "+other) {
		t.Errorf("an earlier stack with this name: %d %s, plans %v", w.Code, w.Body, rs.plans)
	}
}

// A refusal of the only request for a stack is the end of it, also if another stack
// has its name. After a lost answer, a refusal says nothing about the first request.
func TestARefusedCreationHoldsOnlyWhatAnEarlierOneCanHaveMade(t *testing.T) {
	for _, kind := range []string{"CreateChangeSet", "CreateStack"} {
		b, rs, send := newLife(t, kind, lifeTemplate(true, 1))
		b.status, b.creation, b.lost[kind] = "CREATE_COMPLETE", "another creation", "before refused"
		if w := send(b.ask(kind)); w.Code != http.StatusBadRequest || len(rs.plans) != 0 || !slices.Equal(b.calls, []string{kind + " Traffic"}) {
			t.Errorf("%s: %d %s, plans %v, calls %v", kind, w.Code, w.Body, rs.plans, b.calls)
		}
		if w := send(b.ask("DescribeStacks")); w.Code != 0 {
			t.Errorf("%s: the other stack is not free: %d %s", kind, w.Code, w.Body)
		}
		// These answers do not say that the stack was refused.
		for _, fate := range []string{"after failed", "after garbled", "after accepted"} {
			b, rs, send = newLife(t, kind, lifeTemplate(true, 1))
			b.lost[kind] = fate
			if send(b.ask(kind)); len(rs.plans) != 1 || rs.plans[lifeStack] != nil {
				t.Errorf("%s, %s: plans %v, calls %v", kind, fate, rs.plans, b.calls)
			}
		}
		b, rs, send = newLife(t, kind, lifeTemplate(true, 1))
		b.lost[kind] = "after cut"
		send(b.ask(kind))
		b.lost[kind] = "before refused"
		if w := send(b.ask("DeleteStack")); !strings.Contains(w.Body.String(), "<Code>Throttling</Code>") || len(rs.plans) != 1 {
			t.Errorf("%s: %d %s, plans %v, calls %v", kind, w.Code, w.Body, rs.plans, b.calls)
		}
		if w := send(b.ask("DeleteStack")); w.Code != http.StatusOK || len(rs.plans) != 0 {
			t.Errorf("%s: %d %s, plans %v, calls %v", kind, w.Code, w.Body, rs.plans, b.calls)
		}
		// The emulator has nothing, and refuses the same request now. An empty stack
		// can remain from an earlier change set.
		b, rs, send = newLife(t, kind, lifeTemplate(true, 1))
		b.lost[kind] = "before cut"
		if kind == "CreateChangeSet" {
			b.status = stackInReview
		}
		send(b.ask(kind))
		b.lost[kind] = "before refused"
		if w := send(b.ask("DescribeStacks")); !strings.Contains(w.Body.String(), "nothing of it exists") || len(rs.plans) != 0 {
			t.Errorf("%s: %d %s, plans %v, calls %v", kind, w.Code, w.Body, rs.plans, b.calls)
		}
	}
}

// A deletion of the change set can lose its answer, too. The emulator then says
// that there is none, and the names are free.
func TestAChangeSetThatIsGoneFreesItsNames(t *testing.T) {
	b, rs, send := newLife(t, "CreateChangeSet", lifeTemplate(false, 1))
	send(b.ask("CreateChangeSet"))
	b.lost["DeleteChangeSet"] = "after cut"
	if w := send(b.ask("DeleteChangeSet")); w.Code < 500 || len(rs.plans) != 1 {
		t.Fatalf("%d %s, plans %v", w.Code, w.Body, rs.plans)
	}
	if send(b.ask("DeleteChangeSet")); len(rs.plans) != 0 {
		t.Errorf("plans %v, calls %v", rs.plans, b.calls)
	}
	if w := send(b.ask("CreateChangeSet")); w.Code != http.StatusOK {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	// After an execution without an answer, a change set can also be gone because it ran,
	// even since the last look. Only a stack that is still in review has not run it.
	for name, test := range map[string]struct {
		during func(b *lifeBackend) // the second deletion of the change set
		freed  bool
	}{
		"the stack is in review":  {func(*lifeBackend) {}, true},
		"the change set runs now": {func(b *lifeBackend) { b.creation, b.status = "it has run", "CREATE_COMPLETE" }, false},
		"nobody shows the stack":  {func(b *lifeBackend) { b.lost["DescribeStacks"] = "before unavailable" }, false},
	} {
		b, rs, send := newLife(t, "CreateChangeSet", lifeTemplate(false, 1))
		send(b.ask("CreateChangeSet"))
		b.lost["ExecuteChangeSet"], b.lost["DeleteChangeSet"] = "before cut", "after cut"
		send(b.ask("ExecuteChangeSet"))
		if w := send(b.ask("DeleteChangeSet")); w.Code < 500 || rs.plans[lifeStack] == nil {
			t.Fatalf("%s: %d %s, plans %v", name, w.Code, w.Body, rs.plans)
		}
		b.lost["DeleteChangeSet"] = "before unknown"
		b.during = func(operation string) {
			if operation == "DeleteChangeSet" {
				test.during(b)
			}
		}
		if send(b.ask("DeleteChangeSet")); (rs.plans[lifeStack] == nil) != test.freed {
			t.Errorf("%s: plans %v, calls %v", name, rs.plans, b.calls)
		}
		b.during = nil
		if b.status != stackInReview {
			if w := send(b.ask("DescribeStacks")); w.Code != http.StatusOK || len(b.owned) != 1 {
				t.Errorf("%s: %d %s, Tenka's part %v", name, w.Code, w.Body, b.owned)
			}
			continue
		}
		if send(b.ask("DeleteChangeSet")); len(rs.plans) != 0 {
			t.Errorf("%s: plans %v, calls %v", name, rs.plans, b.calls)
		}
		if w := send(b.ask("CreateChangeSet")); w.Code != http.StatusOK {
			t.Errorf("%s: the names are not free: %d %s", name, w.Code, w.Body)
		}
	}
}

// The creation of another stack got no answer, and it has the same name for its
// change set. An exact ARN of this stack is still about this stack.
func TestAnExactARNIsNotAboutAnUnconfirmedCreation(t *testing.T) {
	b, rs, send := newLife(t, "CreateChangeSet", lifeTemplate(false, 1))
	send(b.ask("CreateChangeSet"))
	other := b.ask("CreateChangeSet")
	other.Set("StackName", "Other")
	b.lost["CreateChangeSet"] = "before cut"
	if w := send(other); w.Code < 400 || len(rs.plans) != 2 {
		t.Fatalf("%d %s, plans %v", w.Code, w.Body, rs.plans)
	}
	b.calls = nil
	for _, action := range []string{"DescribeChangeSet", "ExecuteChangeSet"} {
		for _, stack := range []string{"", lifeStack} {
			form := cfnFields(action, stack)
			if stack == "" {
				form.Del("StackName")
			}
			form.Set("ChangeSetName", lifeChange)
			want := http.StatusOK
			if action == "ExecuteChangeSet" && stack != "" {
				want = http.StatusBadRequest // It has run.
			}
			if w := send(form); w.Code != want {
				t.Errorf("%s of stack %q: %d %s", action, stack, w.Code, w.Body)
			}
		}
	}
	if len(rs.plans) != 2 || slices.Contains(b.calls, "CreateChangeSet Other") {
		t.Errorf("plans %v, calls %v", rs.plans, b.calls)
	}
}

// A deletion of the stack can lose its answer, too. The stack stays hidden, and a
// repeated deletion ends when the emulator confirms it or knows no such stack.
func TestALostDeletionIsRepeatedUntilItIsConfirmed(t *testing.T) {
	for _, pools := range []bool{false, true} {
		for _, fate := range append([]string{"after accepted"}, lifeFates...) {
			for _, forgotten := range []bool{false, true} {
				b, rs, send := newLife(t, "CreateChangeSet", lifeTemplate(pools, 1))
				send(b.ask("CreateChangeSet"))
				send(b.ask("ExecuteChangeSet"))
				b.lost["DeleteStack"] = fate
				if w := send(b.ask("DeleteStack")); w.Code < 400 || rs.plans[lifeStack] == nil {
					t.Fatalf("%s: %d %s", fate, w.Code, w.Body)
				}
				list := cfnFields("ListStacks", "")
				list.Del("StackName")
				if send(b.ask("DescribeStacks")).Code < 400 || send(list).Code < 400 {
					t.Errorf("%s: a stack without its deletion was shown", fate)
				}
				b.forgets = forgotten
				if forgotten && b.status == "DELETE_COMPLETE" {
					b.status = ""
				}
				if send(b.ask("DeleteStack")); len(rs.plans) != 0 || !pools && len(b.owned) != 0 {
					t.Errorf("%s, forgotten %v: plans %v, calls %v", fate, forgotten, rs.plans, b.calls)
				}
			}
		}
	}
}

// A deletion that has begun stops the creation. No later request adds a part again.
func TestADeletionThatBeginsEndsTheCreation(t *testing.T) {
	for name, test := range map[string]struct {
		budget int
		sent   []string
		left   int // of Tenka's part
	}{
		"no answer to the deletion": {1 << 20, []string{"DeleteLoggingConfiguration", "DeleteStack " + lifeStack}, 0},
		"no answer about the logs":  {0, nil, 1}, // The stack goes only after Tenka's part.
	} {
		b, rs, send := newLife(t, "CreateChangeSet", lifeTemplate(false, 1))
		send(b.ask("CreateChangeSet"))
		b.budget = 2 // The configuration is written, but not confirmed.
		send(b.ask("ExecuteChangeSet"))
		b.budget, b.calls, b.lost["DeleteStack"] = test.budget, nil, "before cut"
		if w := send(b.ask("DeleteStack")); w.Code < 400 || len(b.owned) != test.left || !slices.Equal(b.sent(), test.sent) {
			t.Fatalf("%s: %d %s, Tenka's part %v, sent %v", name, w.Code, w.Body, b.owned, b.sent())
		}
		delete(b.lost, "DeleteStack")
		b.budget, b.calls = 1<<20, nil
		all := cfnFields("DescribeStacks", "")
		all.Del("StackName")
		if w := send(all); w.Code != http.StatusBadRequest || len(b.calls) != 0 {
			t.Errorf("%s: %d %s, calls %v", name, w.Code, w.Body, b.calls)
		}
		if w := send(b.ask("DeleteStack")); w.Code != http.StatusOK || len(rs.plans)+len(b.owned) != 0 {
			t.Errorf("%s: %d %s, Tenka's part %v", name, w.Code, w.Body, b.owned)
		}
	}
}

// The emulator confirms the deletion of a stack only later, or never. An answer that
// does not arrive is no confirmation, and an unknown stack is one.
func TestADeletionNeedsItsConfirmation(t *testing.T) {
	for _, pools := range []bool{false, true} {
		for name, test := range map[string]struct {
			after func(b *lifeBackend, look int) // before each look at the stack after its deletion
			want  int
		}{
			"no answer":        {func(b *lifeBackend, _ int) { b.lost["DescribeStacks"] = "before unavailable" }, http.StatusBadRequest},
			"a failure":        {func(b *lifeBackend, _ int) { b.status = "DELETE_FAILED" }, http.StatusBadRequest},
			"nothing happened": {func(b *lifeBackend, _ int) { b.status = "CREATE_COMPLETE" }, http.StatusBadRequest},
			"a later end": {func(b *lifeBackend, look int) {
				b.status = []string{"DELETE_IN_PROGRESS", "DELETE_COMPLETE"}[min(look, 1)]
			}, http.StatusOK},
			"an unknown stack": {func(b *lifeBackend, _ int) { b.status = "" }, http.StatusOK},
		} {
			b, rs, send := newLife(t, "CreateChangeSet", lifeTemplate(pools, 1))
			send(b.ask("CreateChangeSet"))
			send(b.ask("ExecuteChangeSet"))
			looks := -1
			b.during = func(operation string) {
				if operation == "DeleteStack" {
					looks = 0
				} else if operation == "DescribeStacks" && looks >= 0 {
					test.after(b, looks)
					looks++
				}
			}
			if w := send(b.ask("DeleteStack")); w.Code != test.want || (len(rs.plans) == 0) != (test.want == http.StatusOK) {
				t.Errorf("pools %v, %s: %d %s, plans %v", pools, name, w.Code, w.Body, rs.plans)
			}
			b.during = nil
			if len(rs.plans) == 0 {
				continue
			}
			if w := send(b.ask("DescribeStacks")); w.Code != http.StatusBadRequest {
				t.Errorf("pools %v, %s: a stack without its deletion was shown: %d %s", pools, name, w.Code, w.Body)
			}
			if w := send(b.ask("DeleteStack")); w.Code != http.StatusOK || len(rs.plans) != 0 {
				t.Errorf("pools %v, %s: %d %s, plans %v", pools, name, w.Code, w.Body, rs.plans)
			}
		}
	}
}

// Somebody else has changed the logging configuration after Tenka wrote it. Tenka
// removes nothing then, until the caller deletes the stack.
func TestAConfigurationOfSomebodyElseStopsTheRollback(t *testing.T) {
	b, rs, send := newLife(t, "CreateChangeSet", lifeTemplate(false, 1))
	send(b.ask("CreateChangeSet"))
	b.foreign = 1
	if w := send(b.ask("ExecuteChangeSet")); w.Code != http.StatusBadRequest || len(b.owned) != 1 || rs.plans[lifeStack] == nil || slices.ContainsFunc(b.calls, func(call string) bool { return strings.HasPrefix(call, "Delete") }) {
		t.Errorf("%d %s, Tenka's part %v, calls %v", w.Code, w.Body, b.owned, b.calls)
	}
	if w := send(b.ask("DeleteStack")); w.Code != http.StatusOK || len(rs.plans)+len(b.owned) != 0 {
		t.Errorf("%d %s, Tenka's part %v", w.Code, w.Body, b.owned)
	}
}

// CloudFormation reads the escapes of a template. So a factor with an escape is a part
// of Tenka, too, and the caller gets the own text back.
func TestAFactorWithAnEscapeIsAPartOfTenka(t *testing.T) {
	template := strings.Replace(lifeTemplate(true, 1), "SOFTWARE_TOKEN_MFA", `"SOFTWARE_TOKEN_MF\x41"`, 1)
	b, _, send := newLife(t, "CreateStack", template)
	if w := send(b.ask("CreateStack")); w.Code != http.StatusOK || len(b.owned) != 1 || strings.Contains(b.creation, "EnabledMfas") {
		t.Fatalf("%d %s, Tenka's part %v, sent %s", w.Code, w.Body, b.owned, b.creation)
	}
	if w := send(b.ask("GetTemplate")); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "<TemplateBody>"+xmlText(template)+"</TemplateBody>") {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

// CloudFormation knows a repeated creation by its token. A client that sends none
// asks for a new stack each time.
func TestACreationWithoutATokenIsNotRepeatedAfterItsAnswer(t *testing.T) {
	b, rs, send := newLife(t, "CreateStack", lifeTemplate(true, 1))
	send(b.ask("CreateStack"))
	b.calls = nil
	if w := send(b.ask("CreateStack")); w.Code != http.StatusBadRequest || len(b.calls) != 0 || !rs.plans[lifeStack].complete() {
		t.Errorf("%d %s, calls %v", w.Code, w.Body, b.calls)
	}
}

// A rollback deletes the stack, so the emulator must be able to deliver requests
// then, too. Until it can, Tenka's part and the stack stay, and nobody sees them.
func TestARollbackWaitsForItsQueue(t *testing.T) {
	b, rs, send := newLife(t, "CreateChangeSet", lifeTemplate(false, 2))
	b.denied = "Item1"
	served, asked := true, []string{}
	rs.expect = func(_ context.Context, _ string, form url.Values, _ []byte) error {
		if form.Get("Action") == "DeleteStack" {
			if asked = append(asked, form.Get("StackName")); !served {
				return errors.New("no queue")
			}
		}
		return nil
	}
	send(b.ask("CreateChangeSet"))
	served = false
	if w := send(b.ask("ExecuteChangeSet")); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "cleanup remains pending") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	untouched := func(when string) {
		t.Helper()
		if len(b.owned) != 1 || b.status != "CREATE_COMPLETE" || slices.ContainsFunc(b.calls, func(call string) bool { return strings.HasPrefix(call, "Delete") }) {
			t.Errorf("%s: Tenka's part %v, calls %v", when, b.owned, b.calls)
		}
	}
	untouched("the rollback")
	if w := send(b.ask("DescribeStacks")); w.Code != http.StatusBadRequest {
		t.Errorf("a stack without its rollback was shown: %d %s", w.Code, w.Body)
	}
	if w := send(b.ask("DeleteStack")); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "no queue") {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	untouched("a deletion")
	served = true
	if w := send(b.ask("DeleteStack")); w.Code != http.StatusOK || len(b.owned)+len(rs.plans) != 0 || b.status != "DELETE_COMPLETE" {
		t.Errorf("%d %s, Tenka's part %v, plans %v", w.Code, w.Body, b.owned, rs.plans)
	}
	if !slices.Equal(asked, []string{lifeStack, lifeStack, lifeStack}) {
		t.Errorf("asked for %v", asked)
	}
}

// The owners of web ACLs and user pools can be so slow that one request ends
// before Tenka has reached every item. Each request goes on where the last one
// stopped, and the stack is complete only after the last item.
func TestASlowCompositeStackFinishesOverSeveralRequests(t *testing.T) {
	for name, test := range map[string]struct {
		kind         string
		pools        bool
		count, calls int // of the items, and of the calls that one request can make
	}{
		"eight pools": {"CreateStack", true, 8, 7}, "a pool, two calls": {"CreateStack", true, 1, 2}, "a pool, one call": {"CreateStack", true, 1, 1}, "six logging configurations": {"CreateChangeSet", false, 6, 4},
		"a logging configuration without its last read": {"CreateChangeSet", false, 3, 2},
	} {
		b, rs, send := newLife(t, test.kind, lifeTemplate(test.pools, test.count))
		slowly := func(action string) *httptest.ResponseRecorder {
			b.budget = test.calls
			return send(b.ask(action))
		}
		if w := slowly(test.kind); w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body)
		}
		if test.kind == "CreateChangeSet" {
			slowly("ExecuteChangeSet")
		}
		requests := 0
		for ; rs.plans[lifeStack].created == ""; requests++ {
			if requests == 12 {
				t.Fatalf("%s: never complete, Tenka's part %d, calls %v", name, len(b.owned), b.calls)
			}
			if w := slowly("DescribeStacks"); w.Code == http.StatusOK && rs.plans[lifeStack].created == "" {
				t.Errorf("%s: shown too early: %s", name, w.Body)
			}
		}
		writes := 0
		for _, call := range b.calls {
			if call == "SetUserPoolMfaConfig" || call == "PutLoggingConfiguration" {
				writes++
			}
		}
		if requests == 0 || len(b.owned) != test.count || slices.Contains(b.calls, "DeleteStack "+lifeStack) {
			t.Errorf("%s: %d requests, Tenka's part %d, calls %v", name, requests, len(b.owned), b.calls)
		}
		if most := test.count + requests; writes > most {
			t.Errorf("%s: %d writes in %d requests", name, writes, requests)
		}
		b.budget = 1 << 20
		if w := send(b.ask("DeleteStack")); w.Code != http.StatusOK || len(rs.plans) != 0 || !test.pools && len(b.owned) != 0 {
			t.Errorf("%s: %d %s, Tenka's part %v", name, w.Code, w.Body, b.owned)
		}
	}
}

// Tenka can add resources to the delegated part. A stack with more than 100 there
// would be created, but nobody could describe all of it.
func TestTooManyPreparedResourcesAreRefusedBeforeTheCreation(t *testing.T) {
	for added, want := range map[int]int{98: http.StatusOK, 99: http.StatusBadRequest} {
		b, rs, send := newLife(t, "CreateChangeSet", lifeTemplate(false, 1)) // One log group and one web ACL are delegated.
		rs.render = func(_ context.Context, _, _ string, source []byte, _ stackInput) ([]byte, error) {
			for i := range added {
				source = fmt.Appendf(source, "  Added%d: {Type: AWS::SNS::Topic}\n", i)
			}
			return source, nil
		}
		if w := send(b.ask("CreateChangeSet")); w.Code != want || (len(b.calls) == 1) != (want == http.StatusOK) || want != http.StatusOK && !strings.Contains(w.Body.String(), "more than 100 resources") {
			t.Errorf("%d resources: %d %s, calls %v", added+2, w.Code, w.Body, b.calls)
		}
	}
}
