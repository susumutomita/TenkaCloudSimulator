package aws

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

const totpPoolStack = `AWSTemplateFormatVersion: '2010-09-09'
Resources:
  Survey:
    Type: AWS::Cognito::UserPool
    Properties:
      UserPoolName: survey-members
      MfaConfiguration: 'ON'
      EnabledMfas: [SOFTWARE_TOKEN_MFA]
      Policies:
        PasswordPolicy:
          MinimumLength: 14
Outputs:
  Reference:
    Value: !Ref Survey
`

func TestRoutedPoolMFAPlan(t *testing.T) {
	const literalPool = `{"Resources":{"Survey":{"Type":"AWS::Cognito::UserPool","Properties":{"MfaConfiguration":"ON","UserPoolName":"survey-members","EnabledMfas":["SOFTWARE_TOKEN_MFA"],"Policies":{"PasswordPolicy":{"MinimumLength":14}}}}}}`
	for _, input := range []string{totpPoolStack, literalPool} {
		for _, mode := range []string{"ON", "OPTIONAL"} {
			template := strings.Replace(input, "ON", mode, 1)
			rest, plan, err := planRoutedPoolMFA(template)
			if err != nil || len(plan) != 1 || plan["Survey"] != mode {
				t.Fatalf("request not preserved: %v", err)
			}
			var decoded map[string]any
			if yaml.Unmarshal([]byte(rest), &decoded) != nil {
				t.Fatal("unreadable delegated request")
			}
			props := object(object(object(decoded["Resources"])["Survey"])["Properties"])
			if len(props) != 2 || props["UserPoolName"] != "survey-members" || object(object(props["Policies"])["PasswordPolicy"])["MinimumLength"] != 14 {
				t.Fatal("unrelated properties changed")
			}
			if strings.HasPrefix(input, "{") && !json.Valid([]byte(rest)) {
				t.Fatal("JSON syntax changed")
			}
		}
	}
	// Another spelling of the same template has the same plan. A text about a pool or a
	// transform is neither.
	for name, spelled := range map[string]string{
		"a factor in JSON":    strings.Replace(literalPool, "SOFTWARE_TOKEN_MFA", `SOFTWARE_TOKEN_MF\u0041`, 1),
		"a type in JSON":      strings.Replace(literalPool, "AWS::Cognito::UserPool", `AWS::Cognito::UserPoo\u006c`, 1),
		"a description":       strings.Replace(literalPool, "{", `{"Description":"Fn::Transform and Transform",`, 1),
		"a factor in YAML":    strings.Replace(totpPoolStack, "SOFTWARE_TOKEN_MFA", `"SOFTWARE_TOKEN_MF\x41"`, 1),
		"a type in YAML":      strings.Replace(totpPoolStack, "AWS::Cognito::UserPool", `"AWS::Cognito::UserPoo\u006c"`, 1),
		"a comment in YAML":   totpPoolStack + "# Fn::Transform\n",
		"a description, YAML": "Description: Fn::Transform\n" + totpPoolStack,
	} {
		rest, plan, err := planRoutedPoolMFA(spelled)
		if err != nil || len(plan) != 1 || plan["Survey"] != "ON" || strings.Contains(rest, "EnabledMfas") || strings.Contains(rest, "MfaConfiguration") {
			t.Errorf("%s: plan %v, %v, sent %s", name, plan, err, rest)
		}
	}
	for _, s := range []string{
		"Resources: {}", strings.ReplaceAll(totpPoolStack, "SOFTWARE_TOKEN_MFA", "SMS_MFA"),
		"Description: a text about SOFTWARE_TOKEN_MFA and AWS::Cognito::UserPool\nMetadata: {A: &a 1, B: *a}\nResources: {}\n",
		strings.ReplaceAll(totpPoolStack, "AWS::Cognito::UserPool", "Other::Resource"),
	} {
		if rest, plan, err := planRoutedPoolMFA(s); err != nil || len(plan) != 0 || rest != s {
			t.Fatal("unrelated template claimed")
		}
	}
	for _, s := range []string{
		strings.Replace(totpPoolStack, "'ON'", "'OFF'", 1),
		strings.Replace(totpPoolStack, "'ON'", "!Ref Mode", 1),
		strings.Replace(totpPoolStack, "[SOFTWARE_TOKEN_MFA]", "[SOFTWARE_TOKEN_MFA, SMS_MFA]", 1),
		strings.Replace(totpPoolStack, "Properties:", "DeletionPolicy: Retain\n    Properties:", 1),
		strings.Replace(totpPoolStack, "Policies:", "DeletionProtection: ACTIVE\n      Policies:", 1),
		strings.Replace(totpPoolStack, "Policies:", "MfaConfiguration: OPTIONAL\n      Policies:", 1),
		strings.Replace(totpPoolStack, "Outputs:", "  Access:\n    Type: AWS::Cognito::UserPoolClient\nOutputs:", 1),
		"Transform: test\n" + totpPoolStack, totpPoolStack + "---\nResources: {}\n",
		totpPoolStack + "Metadata: {Fn::Transform: {Name: Synthetic}}\n", totpPoolStack + "Metadata: {A: !Transform {Name: Synthetic}}\n", totpPoolStack + "Metadata: {\"Fn::Transf\\x6frm\": {Name: Synthetic}}\n",
		"%YAML 1.2\n---\n" + totpPoolStack, totpPoolStack + strings.Repeat("#", stackIntrinsicStringBytes),
	} {
		if _, _, err := planRoutedPoolMFA(s); err == nil {
			t.Fatal("unverified pool or unsupported factor accepted")
		}
	}
}

func TestRoutedPoolMFAOwnership(t *testing.T) {
	const region = "us-east-1"
	const stack = "arn:aws:cloudformation:us-east-1:123456789012:stack/Survey/unique"
	const pool = "us-east-1_Example001"
	const ack = `{"MfaConfiguration":"ON","SoftwareTokenMfaConfiguration":{"Enabled":true}}`
	const empty = `{"UserPoolClients":[]}`
	const set = "SetUserPoolMfaConfig"
	const get = "GetUserPoolMfaConfig"
	const clients = "ListUserPoolClients"
	type step struct {
		operation, reply string
		status           int
	}
	check := step{clients, empty, 200}
	enable := step{set, ack, 200}
	confirm := step{get, ack, 200}
	type testCase struct {
		name, id string
		steps    []step
		want     error
	}
	cases := []testCase{
		{"verified", pool, []step{check, enable, confirm}, nil},
		{"region mismatch", "us-west-2_Example001", nil, errPoolMFA},
		{"missing pool", "", nil, errPoolMFA},
		{"existing client", pool, []step{{clients, `{"UserPoolClients":[{}]}`, 200}}, errPoolMFA},
		{"existing and more clients", pool, []step{{clients, `{"UserPoolClients":[{}],"NextToken":"more"}`, 200}}, errPoolMFA},
		{"wrong mode", pool, []step{check, {set, strings.Replace(ack, "ON", "OPTIONAL", 1), 200}}, errPoolMFA},
		{"not persisted", pool, []step{check, enable, {get, strings.Replace(ack, "true", "false", 1), 200}}, errPoolMFA},
		{"additional factor", pool, []step{check, enable, {get, `{"SmsMfaConfiguration":{},` + ack[1:], 200}}, errPoolMFA},
		{"issuer denied", pool, []step{check, {set, `{"__type":"com.example#NotAuthorizedException","message":"private failure detail"}`, 400}}, errPoolMFA},
		{"pool deleted", pool, []step{{clients, `{"__type":"ResourceNotFoundException"}`, 400}}, errPoolMFA},
		{"policy impossible", pool, []step{check, {set, `{"__type":"InvalidParameterException"}`, 400}}, errPoolMFA},
		// Some of these can be a real refusal. Without a complete statement about
		// the pool, the stack still stays, and the next request asks again.
		{"paged clients", pool, []step{{clients, `{"UserPoolClients":[],"NextToken":"more"}`, 200}}, errStackRunning},
		{"ambiguous clients", pool, []step{{clients, `{"UserPoolClients":null}`, 200}}, errStackRunning},
		{"ambiguous read", pool, []step{check, enable, {get, `{"MfaConfiguration":"OFF",` + ack[1:], 200}}, errStackRunning},
		{"no policy", pool, []step{check, enable, {get, `{"SoftwareTokenMfaConfiguration":{"Enabled":true}}`, 200}}, errStackRunning},
	}
	// Every call can end without an answer.
	for i, call := range []step{check, enable, confirm} {
		before := []step{check, enable, confirm}[:i:i]
		for name, reply := range map[string]step{
			"cut": {call.operation, "cut", 200}, "caller gone": {call.operation, "leave", 200}, "null": {call.operation, "null", 200}, "an empty object": {call.operation, "{}", 200}, "text": {call.operation, "x", 200},
			"too long": {call.operation, `{"UserPoolClients":[],"MfaConfiguration":"OFF"}` + strings.Repeat(" ", 64<<10), 200}, "refused without a reason": {call.operation, `{"message":"private failure detail"}`, 403},
			"busy": {call.operation, `{"__type":"TooManyRequestsException"}`, 400}, "failed": {call.operation, `{"__type":"ResourceNotFoundException"}`, 500}, "an error as a success": {call.operation, `{"__type":"X","UserPoolClients":[{}],"MfaConfiguration":"OFF"}`, 200},
			"an error in the header": {call.operation, "header", 200},
		} {
			cases = append(cases, testCase{call.operation + " " + name, pool, append(before, reply), errStackRunning})
		}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			i := 0
			ctx, leave := context.WithCancel(t.Context())
			defer leave()
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if i >= len(tc.steps) {
					t.Error("unexpected provider request")
					w.WriteHeader(500)
					return
				}
				step := tc.steps[i]
				i++
				var in map[string]any
				scope, err := parseScopedSignature(r, &ServiceRoutes{external: map[string]bool{"cognito-idp": true}}, true)
				if r.Method != "POST" || r.URL.Path != "/" || r.Header.Get("X-Amz-Target") != routeTargets["cognito-idp"]+step.operation || err != nil || scope.region != region || scope.service != "cognito-idp" || json.NewDecoder(r.Body).Decode(&in) != nil || in["UserPoolId"] != pool {
					t.Error("unbound operation")
				}
				if step.operation == set && (in["MfaConfiguration"] != "ON" || object(in["SoftwareTokenMfaConfiguration"])["Enabled"] != true || len(in) != 3) {
					t.Error("unexpected factors")
				}
				switch step.reply {
				case "leave":
					leave()
					left(t, r)
					return
				case "cut":
					w.Header().Set("Content-Length", "200")
					step.reply = "{"
				case "header":
					w.Header().Set("X-Amzn-Errortype", "ResourceNotFoundException:")
					step.reply = `{"UserPoolClients":[{}],"MfaConfiguration":"OFF"}`
				}
				w.WriteHeader(step.status)
				io.WriteString(w, step.reply)
			}))
			e := &localEmulator{host: srv.Listener.Addr().String(), transport: srv.Client().Transport.(*http.Transport), key: "TEST" + rand.Text(), secret: rand.Text()}
			p := &routedPlan{region: region, id: stack, poolMFA: map[string]string{"Survey": "ON"}, physical: map[string]string{"Survey": tc.id}}
			err := p.configureMFA(ctx, e)
			e.transport.CloseIdleConnections()
			srv.Close()
			if !errors.Is(err, tc.want) || (err == nil) != (tc.want == nil) || i != len(tc.steps) || strings.Contains(fmt.Sprint(err), "private failure detail") {
				t.Fatalf("verification result %v calls=%d", err, i)
			}
		})
	}
	// The time of a request can also end between two calls.
	ended, stop := context.WithCancel(t.Context())
	stop()
	for _, op := range []string{clients, set, get} {
		if _, err := (&localEmulator{host: "127.0.0.1:1"}).poolOperation(ended, region, op, map[string]any{"UserPoolId": pool}); !errors.Is(err, errPoolUnread) {
			t.Errorf("%s after the end: %v", op, err)
		}
	}
}

func TestRoutedPoolMFAStack(t *testing.T) {
	const region = "us-east-1"
	const stack = "arn:aws:cloudformation:us-east-1:123456789012:stack/Feedback/unique"
	const identity = "<StackId>" + stack + "</StackId>"
	const pool = "us-east-1_NewPool"
	const ack = `{"MfaConfiguration":"ON","SoftwareTokenMfaConfiguration":{"Enabled":true}}`
	const target = "AWSCognitoIdentityProviderService."
	for _, scenario := range []string{"success", "readback failed", "cleanup pending", "different stack", "unconfirmed deletion", "invalid XML", "unknown owner", "unavailable", "lost connection", "accepted only"} {
		t.Run(scenario, func(t *testing.T) {
			rs := &routedStacks{poolMFA: true, plans: map[string]*routedPlan{}}
			deletes := make(chan bool, 3)
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Header.Get("X-Amz-Target") {
				case target + "ListUserPoolClients":
					if scenario == "different stack" {
						t.Error("unexpected Cognito operation")
					}
					io.WriteString(w, `{"UserPoolClients":[]}`)
					return
				case target + "SetUserPoolMfaConfig":
					io.WriteString(w, ack)
					return
				case target + "GetUserPoolMfaConfig":
					if scenario == "success" {
						io.WriteString(w, ack)
					} else {
						io.WriteString(w, strings.Replace(ack, "ON", "OPTIONAL", 1))
					}
					return
				}
				if err := r.ParseForm(); err != nil {
					t.Error(err)
					w.WriteHeader(400)
					return
				}
				action := r.PostForm.Get("Action")
				name := r.PostForm.Get("StackName")
				if action != "CreateStack" && name != stack {
					t.Error("operation on unverified stack")
				}
				var result string
				switch action {
				case "CreateStack":
					body := r.PostForm.Get("TemplateBody")
					if name != "Feedback" || strings.Contains(body, "MfaConfiguration") || strings.Contains(body, "EnabledMfas") || !strings.Contains(body, "MinimumLength") {
						t.Error("unexpected provisioning request")
					}
					switch scenario {
					case "invalid XML":
						io.WriteString(w, "<invalid>")
						return
					case "lost connection":
						panic(http.ErrAbortHandler)
					case "unknown owner":
						result = strings.Replace(identity, "Feedback", "Other", 1)
					case "unavailable":
						w.WriteHeader(503)
						return
					case "accepted only":
						w.WriteHeader(202)
						return
					default:
						result = identity
					}
				case "DescribeStacks":
					state := "CREATE_COMPLETE"
					if len(deletes) > 0 {
						state = "DELETE_COMPLETE"
						if scenario == "unconfirmed deletion" && len(deletes) == 1 {
							state = "DELETE_FAILED"
						}
					}
					result = "<Stacks><member>" + identity + "<StackStatus>" + state + "</StackStatus></member></Stacks>"
				case "DescribeStackResources":
					id := identity
					if scenario == "different stack" {
						id = strings.Replace(id, "unique", "other", 1)
					}
					result = "<StackResources><member>" + id + "<LogicalResourceId>Survey</LogicalResourceId><ResourceType>AWS::Cognito::UserPool</ResourceType><PhysicalResourceId>" + pool + "</PhysicalResourceId><ResourceStatus>CREATE_COMPLETE</ResourceStatus></member></StackResources>"
				case "DeleteStack":
					report(t, "a deletion", deletes, true)
					if scenario == "cleanup pending" && len(deletes) == 1 {
						w.WriteHeader(503)
						return
					}
				default:
					t.Errorf("unexpected service call %s", action)
					w.WriteHeader(400)
					return
				}
				fmt.Fprintf(w, "<%[1]sResponse><%[1]sResult>%[2]s</%[1]sResult></%[1]sResponse>", action, result)
			}))
			defer srv.Close()
			e := &localEmulator{host: srv.Listener.Addr().String(), transport: srv.Client().Transport.(*http.Transport), key: "TEST" + rand.Text(), secret: rand.Text()}
			defer e.transport.CloseIdleConnections()
			call := func(action string, extra ...[2]string) *httptest.ResponseRecorder {
				t.Helper()
				q := cfnFields(action, "Feedback")
				if action == "CreateStack" {
					q.Set("TemplateBody", totpPoolStack)
				}
				for _, field := range extra {
					q.Set(field[0], field[1])
				}
				w := httptest.NewRecorder()
				if !rs.serve(t.Context(), w, e, region, []byte(q.Encode())) {
					t.Fatal("missed stack")
				}
				return w
			}
			for _, option := range [][2]string{
				{"DisableRollback", "true"},
				{"RoleARN", "arn:aws:iam::123456789012:role/survey"},
				{"TemplateURL", "https://example.invalid/template.json"},
				{"OnFailure", "DO_NOTHING"},
				{"ClientRequestToken", ""},
				{"ClientRequestToken", "-bad"},
				{"ClientRequestToken", "bad_token"},
				{"ClientRequestToken", strings.Repeat("a", 129)},
				{"UsePreviousTemplate", "true"},
				{"EnableTerminationProtection", "true"},
			} {
				if call("CreateStack", option).Code != http.StatusBadRequest {
					t.Errorf("expected a validation failure for %s", option[0])
				}
			}
			w := call("CreateStack")
			count := 1
			switch scenario {
			case "success":
				if w.Code != 200 || len(deletes) != 0 || call("DescribeStacks").Code != 200 || call("DescribeStackResources").Code != 200 || !strings.Contains(call("GetTemplate").Body.String(), "SOFTWARE_TOKEN_MFA") {
					t.Fatal("missing verified stack")
				}
				if p, err := rs.lookup(region, "Other", ""); p != nil || err != nil {
					t.Fatal("a direct creation captured an unrelated stack")
				}
				if call("DeleteStack").Code != 200 {
					t.Fatal("delete failed")
				}
			case "invalid XML", "unknown owner", "unavailable", "lost connection", "accepted only":
				if w.Code < 400 || len(rs.plans) != 1 || len(deletes) != 0 || call("DeleteStack").Code < 400 || call("DescribeStacks").Code < 400 {
					t.Fatal("adopted or forgot an uncertain create")
				}
				if p, err := rs.lookup(region, stack, ""); p == nil || err != nil || p.id != "" || p.complete() {
					t.Fatal("did not fence stack ARN")
				}
				if rs.poolAccess(region, []string{target + "CreateUserPoolClient"}, []byte(`{"UserPoolId":"us-east-1_NewPool"}`)) {
					t.Fatal("client before verified ownership")
				}
				return
			case "different stack":
				if w.Code != 200 || len(deletes) != 0 || !strings.Contains(call("DescribeStacks").Body.String(), "Tenka has not finished") {
					t.Fatal("resources of another stack decided about this one")
				}
				if call("DeleteStack").Code != 200 {
					t.Fatal("delete failed")
				}
			case "cleanup pending", "unconfirmed deletion":
				if w.Code == 200 || call("DescribeStacks").Code == 200 || len(rs.plans) != 1 || len(deletes) != 1 {
					t.Fatal("incomplete verification was published")
				}
				targets := []string{target + "CreateUserPoolClient"}
				for _, raw := range []string{`{}`, `{"UserPoolId":"us-east-1_NewPool"}`, `{"UserPoolId":"other","userPoolId":"us-east-1_NewPool"}`, `{"UserPoolId":"other","UserPoolId":"other"}`} {
					if rs.poolAccess(region, targets, []byte(raw)) {
						t.Error("failed pool visible")
					}
				}
				if !rs.poolAccess(region, targets, []byte(`{"UserPoolId":"us-east-1_Other"}`)) || rs.poolAccess(region, nil, nil) {
					t.Error("unexpected client visibility")
				}
				for _, op := range []string{"ListUserPools", "CreateUserPool", "InitiateAuth"} {
					if !rs.poolAccess(region, []string{target + op}, []byte(`{}`)) {
						t.Error("blocked unrelated operation")
					}
				}
				if call("DeleteStack").Code != 200 {
					t.Fatal("failed cleanup retry")
				}
				count = 2
			default:
				if w.Code == 200 {
					t.Fatal("unexpected success")
				}
			}
			if len(deletes) != count || len(rs.plans) != 0 {
				t.Fatal("cleanup mismatch")
			}
		})
	}
}
