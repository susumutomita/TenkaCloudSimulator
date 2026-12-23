package aws

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	routedTestACL   = "arn:aws:wafv2:us-east-1:123456789012:regional/webacl/TrafficAudit/12345678-1234-1234-1234-123456789abc"
	routedTestGroup = "arn:aws:logs:us-east-1:123456789012:log-group:aws-waf-logs-traffic"
)

func routedTestHeader(name string) any {
	return map[string]any{"SingleHeader": map[string]any{"Name": name}}
}

func routedTestWAFConfig() map[string]any {
	return map[string]any{
		"ResourceArn": routedTestACL, "LogDestinationConfigs": []any{routedTestGroup},
		"RedactedFields": []any{routedTestHeader("x-trace")},
	}
}

func TestRoutedWAFLoggingBounds(t *testing.T) {
	config := routedTestWAFConfig()
	if !validRoutedWAFLog("us-east-1", config) {
		t.Fatal("valid regional ACL rejected")
	}
	global := map[string]any{
		"ResourceArn":           strings.Replace(routedTestACL, ":regional/", ":global/", 1),
		"LogDestinationConfigs": []any{routedTestGroup + ":*"},
	}
	if !validRoutedWAFLog("us-east-1", global) {
		t.Fatal("valid global ACL or CloudFormation log group ARN rejected")
	}
	for _, region := range []string{"us-west-2", "unknown"} {
		cfg := map[string]any{
			"ResourceArn":           strings.Replace(stringValue(global["ResourceArn"]), "us-east-1", region, 1),
			"LogDestinationConfigs": []any{strings.Replace(routedTestGroup, "us-east-1", region, 1)},
		}
		if validRoutedWAFLog(region, cfg) {
			t.Errorf("invalid global region %s", region)
		}
	}
	fields := make([]any, 100)
	for i := range fields {
		fields[i] = routedTestHeader("x-traffic-" + strconv.Itoa(i))
	}
	if !validRoutedWAFRedactions(fields) || !validRoutedWAFRedactions([]any{routedTestHeader(strings.Repeat("x", 64))}) {
		t.Fatal("valid header boundary rejected")
	}
	for _, tc := range []struct {
		field string
		value any
	}{
		{"ResourceArn", nil},
		{"ResourceArn", strings.Replace(routedTestACL, "arn:aws:", "arn:aws-cn:", 1)},
		{"ResourceArn", strings.Replace(routedTestACL, "us-east-1", "eu-west-1", 1)},
		{"ResourceArn", strings.Replace(routedTestACL, "regional", "other", 1)},
		{"ResourceArn", strings.Replace(routedTestACL, "webacl", "rulegroup", 1)},
		{"ResourceArn", strings.Replace(routedTestACL, "TrafficAudit", "bad name", 1)},
		{"ResourceArn", routedTestACL + "/other"},
		{"ResourceArn", routedTestACL[:len(routedTestACL)-1]},
		{"LogDestinationConfigs", nil},
		{"LogDestinationConfigs", []any{routedTestGroup, routedTestGroup}},
		{"LogDestinationConfigs", []any{strings.Replace(routedTestGroup, "123456789012", "000000000000", 1)}},
		{"LogDestinationConfigs", []any{strings.Replace(routedTestGroup, "us-east-1", "us-west-2", 1)}},
		{"LogDestinationConfigs", []any{strings.Replace(routedTestGroup, "aws-waf-logs-", "", 1)}},
		{"LogDestinationConfigs", []any{routedTestGroup + ":log-stream:test"}},
		{"LogDestinationConfigs", []any{routedTestGroup + "*"}},
		{"LogDestinationConfigs", []any{routedTestGroup + strings.Repeat("x", 512)}},
		{"RedactedFields", []any{}},
		{"RedactedFields", append(fields, routedTestHeader("other"))},
		{"RedactedFields", []any{routedTestHeader("x-id"), routedTestHeader("X-ID")}},
		{"RedactedFields", []any{routedTestHeader("bad name")}},
		{"RedactedFields", []any{routedTestHeader(strings.Repeat("z", 65))}},
		{"RedactedFields", []any{map[string]any{"SingleHeader": map[string]any{"Name": "ok", "Other": true}}}},
		{"RedactedFields", []any{map[string]any{"UriPath": map[string]any{}}}},
		{"ManagedByFirewallManager", false},
		{"LoggingFilter", map[string]any{}},
	} {
		cfg := maps.Clone(config)
		cfg[tc.field] = tc.value
		if validRoutedWAFLog("us-east-1", cfg) {
			t.Errorf("invalid %s accepted", tc.field)
		}
	}
}

type routedWAFStep struct {
	op     string
	status int
	body   string
}

// Script the owner, checking every wire operation and forbidding extra calls.
func routedTestWAFOwner(t *testing.T, config map[string]any, steps ...routedWAFStep) *localEmulator {
	t.Helper()
	var count atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(count.Add(1)) - 1
		if i >= len(steps) {
			t.Error("unexpected extra WAF operation")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		step := steps[i]
		auth := r.Header.Get("Authorization")
		if r.Method != "POST" || r.RequestURI != "/" || r.Header.Get("Content-Type") != "application/x-amz-json-1.1" ||
			r.Header.Get("X-Amz-Target") != "AWSWAF_20190729."+step.op+"LoggingConfiguration" ||
			!strings.Contains(auth, "Credential=LOCALTEST/") || !strings.Contains(auth, "/us-east-1/wafv2/aws4_request") ||
			r.Header.Get("X-Amz-Security-Token") != "" || r.Header.Get("Cookie") != "" {
			t.Errorf("unexpected WAF request at step %d", i)
		}
		want := map[string]any{"ResourceArn": config["ResourceArn"]}
		if step.op == "Put" {
			want = map[string]any{"LoggingConfiguration": config}
		}
		var input map[string]any
		if json.NewDecoder(r.Body).Decode(&input) != nil || !reflect.DeepEqual(want, input) {
			t.Errorf("unexpected WAF operation body at step %d", i)
		}
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		w.WriteHeader(step.status)
		_, _ = io.WriteString(w, step.body)
	}))
	e := &localEmulator{host: server.Listener.Addr().String(), transport: server.Client().Transport.(*http.Transport),
		key: "LOCALTEST", secret: "test-only-synthetic-owner"}
	t.Cleanup(func() {
		e.transport.CloseIdleConnections()
		server.Close()
		if got := int(count.Load()); got != len(steps) {
			t.Errorf("WAF owner received %d requests, want %d", got, len(steps))
		}
	})
	return e
}

func TestRoutedWAFLoggingLifecycle(t *testing.T) {
	config := routedTestWAFConfig()
	current := maps.Clone(config)
	current["ManagedByFirewallManager"] = false
	current["LogType"] = "WAF_LOGS"
	current["LogScope"] = "CUSTOMER"
	wire, err := json.Marshal(map[string]any{"LoggingConfiguration": current})
	if err != nil {
		t.Fatal(err)
	}
	absent := routedWAFStep{"Get", 400, "{\"__type\":\"WAFNonexistentItemException\"}"}
	present := routedWAFStep{"Get", 200, string(wire)}
	put := routedWAFStep{"Put", 200, string(wire)}
	del := routedWAFStep{"Delete", 200, "{}"}
	busy := routedWAFStep{"Get", 400, "{\"__type\":\"ThrottlingException\"}"}
	denied := routedWAFStep{"Get", 403, "{\"__type\":\"AccessDeniedException\",\"message\":\"private-detail\"}"}
	changed := routedWAFStep{"Get", 200, strings.Replace(string(wire), "x-trace", "x-other", 1)}
	t.Run("a write without an answer stays an obligation", func(t *testing.T) {
		lost := routedWAFStep{"Put", 500, "{}"}
		owner := routedTestWAFOwner(t, config, present, busy, absent, lost, busy, present, changed, changed, present, del, absent)
		p := &routedPlan{region: "us-east-1"}
		for _, step := range []struct {
			want  error
			owned int
		}{
			{errRoutedWAFLogConflict, 0}, // It was there before the first write.
			{errStackRunning, 0}, {errStackRunning, 1}, {errStackRunning, 1}, {nil, 1}, {errRoutedWAFLogPending, 1},
		} {
			if err := p.createLog(t.Context(), owner, 0, config); !errors.Is(err, step.want) || len(p.owned) != step.owned {
				t.Fatalf("%v with %d obligations, want %v with %d", err, len(p.owned), step.want, step.owned)
			}
		}
		if err := p.cleanup(t.Context(), owner); !errors.Is(err, errRoutedWAFLogConflict) || len(p.owned) != 1 {
			t.Fatal("failed to keep changed resource fenced")
		}
		if err := p.cleanup(t.Context(), owner); err != nil || len(p.owned) != 0 {
			t.Fatal("cleanup did not finish after exact owner readback")
		}
	})
	t.Run("a second configuration of one web ACL is not the first one", func(t *testing.T) {
		owner := routedTestWAFOwner(t, config, absent, put, present, present)
		p := &routedPlan{region: "us-east-1"}
		if err := p.createLog(t.Context(), owner, 0, config); err != nil {
			t.Fatal(err)
		}
		if err := p.createLog(t.Context(), owner, 1, config); !errors.Is(err, errRoutedWAFLogConflict) || len(p.owned) != 1 {
			t.Fatal("adopted the configuration of another resource")
		}
	})
	t.Run("a write that did not arrive is sent again", func(t *testing.T) {
		owner := routedTestWAFOwner(t, config, absent, put, present)
		if sent, err := owner.createRoutedWAFLog(t.Context(), "us-east-1", config, true); err != nil || !sent {
			t.Fatal(sent, err)
		}
	})
	t.Run("optional fields and empty delete response", func(t *testing.T) {
		plain := routedTestWAFConfig()
		delete(plain, "RedactedFields")
		stored := maps.Clone(plain)
		stored["RedactedFields"] = []any{}
		data, err := json.Marshal(map[string]any{"LoggingConfiguration": stored})
		if err != nil {
			t.Fatal(err)
		}
		e := routedTestWAFOwner(t, plain, routedWAFStep{"Get", 200, string(data)}, routedWAFStep{"Delete", 200, ""}, absent)
		if err := e.deleteRoutedWAFLog(t.Context(), "us-east-1", plain); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("create read back refuse adoption and delete once", func(t *testing.T) {
		e := routedTestWAFOwner(t, config, absent, put, present, present, present, del, absent, absent)
		if sent, err := e.createRoutedWAFLog(t.Context(), "us-east-1", config, false); err != nil || !sent {
			t.Fatal(sent, err)
		}
		if sent, err := e.createRoutedWAFLog(t.Context(), "us-east-1", config, false); err == nil || sent {
			t.Fatal("adopted existing configuration")
		}
		for range 2 {
			if err := e.deleteRoutedWAFLog(t.Context(), "us-east-1", config); err != nil {
				t.Fatal(err)
			}
		}
	})
	for _, tc := range []struct {
		name  string
		want  error
		sent  bool
		steps []routedWAFStep
	}{
		{"read denied", errRoutedWAFLogOwner, false, []routedWAFStep{denied}},
		{"plain 404", errStackRunning, false, []routedWAFStep{{"Get", 404, "{}"}}},
		{"misleading failure text", errStackRunning, false, []routedWAFStep{{"Get", 400, "{\"message\":\"WAFNonexistentItemException\"}"}}},
		{"duplicate member", errStackRunning, false, []routedWAFStep{{"Get", 400, "{\"__type\":\"Denied\",\"__type\":\"WAFNonexistentItemException\"}"}}},
		{"absence with a configuration", errStackRunning, false, []routedWAFStep{{"Get", 400, strings.Replace(string(wire), "{", "{\"__type\":\"WAFNonexistentItemException\",", 1)}}},
		{"absence from a broken server", errStackRunning, false, []routedWAFStep{{"Get", 500, absent.body}}},
		{"absence of another namespace", errStackRunning, true, []routedWAFStep{{"Get", 400, "{\"__type\":\"local.wafv2#WAFNonexistentItemException\"}"}, {"Put", 502, ""}}},
		{"large error", errStackRunning, false, []routedWAFStep{{"Get", 400, strings.Repeat("z", (64<<10)+1)}}},
		{"empty success", errStackRunning, false, []routedWAFStep{{"Get", 200, "{}"}}},
		{"half an answer", errStackRunning, false, []routedWAFStep{{"Get", 200, string(wire[:len(wire)/2])}}},
		{"create denied", errRoutedWAFLogOwner, false, []routedWAFStep{absent, {"Put", 403, denied.body}}},
		{"create for a missing web ACL", errRoutedWAFLogOwner, false, []routedWAFStep{absent, {"Put", 400, absent.body}}},
		{"create without an answer", errStackRunning, true, []routedWAFStep{absent, {"Put", 503, ""}}},
		{"conflicting create response", errRoutedWAFLogConflict, false, []routedWAFStep{absent, {"Put", 200, changed.body}}},
		{"missing after create", errRoutedWAFLogVerify, true, []routedWAFStep{absent, put, absent}},
		{"changed after create", errRoutedWAFLogPending, true, []routedWAFStep{absent, put, changed}},
		{"denied after create", errRoutedWAFLogPending, true, []routedWAFStep{absent, put, denied}},
		{"no answer after create", errStackRunning, true, []routedWAFStep{absent, put, busy}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sent, err := routedTestWAFOwner(t, config, tc.steps...).createRoutedWAFLog(t.Context(), "us-east-1", config, false)
			if !errors.Is(err, tc.want) || sent != tc.sent || len(err.Error()) > 128 || strings.Contains(err.Error(), "private-detail") {
				t.Fatalf("%v, sent %v; want %v, sent %v", err, sent, tc.want, tc.sent)
			}
		})
	}
	for _, tc := range []struct {
		name  string
		steps []routedWAFStep
	}{
		{"changed redaction", []routedWAFStep{changed}},
		{"changed destination", []routedWAFStep{{"Get", 200, strings.Replace(present.body, routedTestGroup, routedTestGroup+"-other", 1)}}},
		{"different manager", []routedWAFStep{{"Get", 200, strings.Replace(present.body, "false", "true", 1)}}},
		{"different scope", []routedWAFStep{{"Get", 200, strings.Replace(present.body, "CUSTOMER", "SECURITY_LAKE", 1)}}},
		{"different log type", []routedWAFStep{{"Get", 200, strings.Replace(present.body, "WAF_LOGS", "OTHER", 1)}}},
		{"unowned settings", []routedWAFStep{{"Get", 200, strings.Replace(present.body, `"LogScope"`, `"LoggingFilter":{},"LogScope"`, 1)}}},
		{"delete denied", []routedWAFStep{present, {"Delete", 403, denied.body}}},
		{"delete ignored", []routedWAFStep{present, del, present}},
		{"delete not verified", []routedWAFStep{present, del, denied}},
		{"delete without an answer", []routedWAFStep{present, {"Delete", 200, "["}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := routedTestWAFOwner(t, config, tc.steps...).deleteRoutedWAFLog(t.Context(), "us-east-1", config)
			if err == nil || len(err.Error()) > 128 || strings.Contains(err.Error(), "private-detail") {
				t.Fatal("expected bounded failure")
			}
		})
	}
}

func TestALoggingFailureHasOneName(t *testing.T) {
	const missing = "WAFNonexistentItemException"
	for _, tc := range []struct {
		status  int
		headers []string
		reply   map[string]any
		want    string
	}{
		{400, []string{missing}, nil, missing},
		{404, []string{missing}, map[string]any{"__type": "local.wafv2#" + missing}, missing},
		{400, []string{"AccessDeniedException"}, map[string]any{"__type": missing}, ""},
		{400, []string{missing, missing}, nil, ""},
		{400, nil, map[string]any{"message": missing}, ""},
		{400, nil, map[string]any{"__type": missing, "LoggingConfiguration": map[string]any{}}, ""},
		{503, []string{missing}, nil, ""},
	} {
		if got := routedWAFLogFailure(&http.Response{StatusCode: tc.status, Header: http.Header{"X-Amzn-Errortype": tc.headers}}, tc.reply); got != tc.want {
			t.Errorf("%d %v %v: %q, want %q", tc.status, tc.headers, tc.reply, got, tc.want)
		}
	}
}

// A change needs several calls. All of them have the time of the request for the
// stack, and no shorter one.
func TestALoggingChangeHasTheTimeOfItsRequest(t *testing.T) {
	backend := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer backend.Close()
	e := &localEmulator{host: backend.Listener.Addr().String(), transport: backend.Client().Transport.(*http.Transport), key: "LOCALTEST", secret: "test-only-synthetic-owner"}
	ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
	defer cancel()
	want, _ := ctx.Deadline()
	calls := 0
	e.transport.Proxy = func(r *http.Request) (*url.URL, error) {
		calls++
		if end, _ := r.Context().Deadline(); !end.Equal(want) {
			t.Errorf("a call ends at %v, its request at %v", end, want)
		}
		return nil, nil
	}
	_, _ = e.createRoutedWAFLog(ctx, "us-east-1", routedTestWAFConfig(), false)
	_ = e.deleteRoutedWAFLog(ctx, "us-east-1", routedTestWAFConfig())
	if calls != 2 {
		t.Errorf("%d calls", calls)
	}
}

func TestRoutedWAFLoggingConcurrentChange(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) != 1 {
			t.Error("second mutation reached the owner")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		close(entered)
		select {
		case <-release:
			w.Header().Set("X-Amzn-Errortype", "WAFNonexistentItemException")
			w.WriteHeader(http.StatusBadRequest)
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	e := &localEmulator{host: server.Listener.Addr().String(), transport: server.Client().Transport.(*http.Transport),
		key: "LOCALTEST", secret: "test-only-synthetic-owner"}
	defer e.transport.CloseIdleConnections()
	done := make(chan error, 1)
	go func() {
		done <- e.deleteRoutedWAFLog(t.Context(), "us-east-1", routedTestWAFConfig())
	}()
	select {
	case err := <-done:
		t.Fatalf("first mutation ended before owner read: %v", err)
	case <-entered:
	}
	_, err := e.createRoutedWAFLog(t.Context(), "us-east-1", routedTestWAFConfig(), false)
	close(release)
	if first := <-done; first != nil || err == nil || calls.Load() != 1 {
		t.Fatal("overlapping requests were not isolated")
	}
}

// Every call to the owner of the web ACLs can stay without an answer, whether it
// was carried out or not. The stack waits, and the next request finishes it.
func TestARegionalStackSurvivesALoggingCallWithoutAnAnswer(t *testing.T) {
	const stack = "arn:aws:cloudformation:us-east-1:123456789012:stack/Traffic/one"
	const template = `Resources:
  First: {Type: AWS::WAFv2::WebACL, Properties: {Scope: REGIONAL}}
  Second: {Type: AWS::WAFv2::WebACL, Properties: {Scope: REGIONAL}}
  Archive: {Type: AWS::Logs::LogGroup}
  FirstLog: {Type: AWS::WAFv2::LoggingConfiguration, Properties: {ResourceArn: !GetAtt First.Arn, LogDestinationConfigs: [!GetAtt Archive.Arn]}}
  SecondLog: {Type: AWS::WAFv2::LoggingConfiguration, Properties: {ResourceArn: !GetAtt Second.Arn, LogDestinationConfigs: [!GetAtt Archive.Arn]}}
`
	row := func(id, kind, physical string) string {
		return "<member><StackId>" + stack + "</StackId><LogicalResourceId>" + id + "</LogicalResourceId><ResourceType>" + kind + "</ResourceType><PhysicalResourceId>" + physical + "</PhysicalResourceId><ResourceStatus>CREATE_COMPLETE</ResourceStatus></member>"
	}
	result := func(action, inner string) string {
		return "<" + action + "Response><" + action + "Result>" + inner + "</" + action + "Result></" + action + "Response>"
	}
	answers := map[string]string{
		"CreateChangeSet":  result("CreateChangeSet", "<StackId>"+stack+"</StackId><Id>arn:aws:cloudformation:us-east-1:123456789012:changeSet/New/one</Id>"),
		"ExecuteChangeSet": "<ExecuteChangeSetResponse/>",
		"DescribeStacks":   result("DescribeStacks", "<Stacks><member><StackName>Traffic</StackName><StackId>"+stack+"</StackId><StackStatus>CREATE_COMPLETE</StackStatus></member></Stacks>"),
		"DescribeStackResources": result("DescribeStackResources", "<StackResources>"+
			row("First", stackWebACL, "first|11111111-1111-4111-8111-111111111111|REGIONAL")+
			row("Second", stackWebACL, "second|22222222-2222-4222-8222-222222222222|REGIONAL")+
			row("Archive", "AWS::Logs::LogGroup", "aws-waf-logs-traffic")+"</StackResources>"),
		"DeleteStack": "<DeleteStackResponse/>",
	}
	for lost := range 6 {
		for _, carriedOut := range []bool{false, true} {
			for _, then := range []string{"DescribeStacks", "DeleteStack"} {
				t.Run(strconv.Itoa(lost)+" "+strconv.FormatBool(carriedOut)+" "+then, func(t *testing.T) {
					stored, calls, deletions := map[string]any{}, 0, 0
					backend := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						_, operation, waf := strings.Cut(r.Header.Get("X-Amz-Target"), "AWSWAF_20190729.")
						if !waf {
							action := r.FormValue("Action")
							if action == "DeleteStack" {
								deletions++
							}
							answer := answers[action]
							if deletions != 0 {
								answer = strings.Replace(answer, "CREATE_COMPLETE", "DELETE_COMPLETE", 1)
							}
							_, _ = io.WriteString(w, answer)
							return
						}
						calls++
						silent := calls == lost+1
						var in map[string]any
						_ = json.NewDecoder(r.Body).Decode(&in)
						acl := stringValue(in["ResourceArn"])
						reply := map[string]any{}
						if config := object(in["LoggingConfiguration"]); config != nil {
							acl = stringValue(config["ResourceArn"])
							if !silent || carriedOut {
								stored[acl] = config
							}
						}
						switch {
						case silent:
							w.WriteHeader(http.StatusServiceUnavailable)
						case operation == "DeleteLoggingConfiguration":
							delete(stored, acl)
						case stored[acl] == nil:
							w.WriteHeader(http.StatusBadRequest)
							reply["__type"] = "WAFNonexistentItemException"
						default:
							reply["LoggingConfiguration"] = stored[acl]
						}
						_ = json.NewEncoder(w).Encode(reply)
					}))
					defer backend.Close()
					e := &localEmulator{host: backend.Listener.Addr().String(), transport: backend.Client().Transport.(*http.Transport), key: "LOCALTEST", secret: "test-only-synthetic-owner"}
					rs := &routedStacks{waf: true, plans: map[string]*routedPlan{}}
					call := func(action string) string {
						fields := cfnFields(action, "Traffic")
						if strings.HasSuffix(action, "ChangeSet") {
							fields.Set("ChangeSetName", "New")
						}
						if action == "CreateChangeSet" {
							fields.Set("ChangeSetType", "CREATE")
							fields.Set("TemplateBody", template)
						}
						w := httptest.NewRecorder()
						if !rs.serve(t.Context(), w, e, "us-east-1", []byte(fields.Encode())) || w.Code != http.StatusOK {
							t.Fatalf("%s: %d %s, %d calls", action, w.Code, w.Body, calls)
						}
						return w.Body.String()
					}
					call("CreateChangeSet")
					call("ExecuteChangeSet")
					if p := rs.plans[stack]; p == nil || !p.running || p.failed || calls != lost+1 {
						t.Fatalf("%d calls, plan %+v", calls, p)
					}
					call(then)
					if then == "DescribeStacks" {
						if p := rs.plans[stack]; p == nil || p.running || p.created == "" || len(p.owned) != 2 || len(stored) != 2 || deletions != 0 {
							t.Fatalf("stored %v, %d deletions, plan %+v", stored, deletions, p)
						}
						call("DeleteStack")
					}
					if len(rs.plans)+len(stored) != 0 || deletions != 1 {
						t.Fatalf("stored %v, %d deletions, plans %v", stored, deletions, rs.plans)
					}
				})
			}
		}
	}
}
