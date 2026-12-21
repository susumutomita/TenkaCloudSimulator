package aws

import (
	"crypto/rand"
	"encoding/json"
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
	for _, input := range []string{totpPoolStack, `{"Resources":{"Survey":{"Type":"AWS::Cognito::UserPool","Properties":{"MfaConfiguration":"ON","UserPoolName":"survey-members","EnabledMfas":["SOFTWARE_TOKEN_MFA"],"Policies":{"PasswordPolicy":{"MinimumLength":14}}}}}}`} {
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
	for _, s := range []string{
		"Resources: {}", strings.ReplaceAll(totpPoolStack, "SOFTWARE_TOKEN_MFA", "SMS_MFA"),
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
	for _, tc := range []struct {
		name, id string
		steps    []step
		pass     bool
	}{
		{"verified", pool, []step{check, enable, confirm}, true},
		{"region mismatch", "us-west-2_Example001", nil, false},
		{"missing pool", "", nil, false},
		{"existing client", pool, []step{{clients, `{"UserPoolClients":[{}]}`, 200}}, false},
		{"paged clients", pool, []step{{clients, `{"UserPoolClients":[],"NextToken":"more"}`, 200}}, false},
		{"ambiguous clients", pool, []step{{clients, `{"UserPoolClients":null}`, 200}}, false},
		{"issuer denied", pool, []step{check, {set, `{"message":"private failure detail"}`, 403}}, false},
		{"wrong mode", pool, []step{check, {set, strings.Replace(ack, "ON", "OPTIONAL", 1), 200}}, false},
		{"not persisted", pool, []step{check, enable, {get, strings.Replace(ack, "true", "false", 1), 200}}, false},
		{"ambiguous read", pool, []step{check, enable, {get, `{"MfaConfiguration":"OFF",` + ack[1:], 200}}, false},
		{"additional factor", pool, []step{check, enable, {get, `{"SmsMfaConfiguration":{},` + ack[1:], 200}}, false},
		{"wrong schema", pool, []step{check, enable, {get, `{}`, 200}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i := 0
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
				w.WriteHeader(step.status)
				io.WriteString(w, step.reply)
			}))
			e := &localEmulator{host: srv.Listener.Addr().String(), transport: srv.Client().Transport.(*http.Transport), key: "TEST" + rand.Text(), secret: rand.Text()}
			p := &routedPlan{region: region, id: stack, poolMFA: map[string]string{"Survey": "ON"}, physical: map[string]string{"Survey": tc.id}}
			err := p.configureMFA(t.Context(), e)
			e.transport.CloseIdleConnections()
			srv.Close()
			if (err == nil) != tc.pass || i != len(tc.steps) || strings.Contains(fmt.Sprint(err), "private failure detail") {
				t.Fatalf("verification result %v calls=%d", err, i)
			}
		})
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
					deletes <- true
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
				if p, err := rs.lookup(region, stack, ""); p == nil || err != nil || p.id != "" || !p.failed {
					t.Fatal("did not fence stack ARN")
				}
				if rs.poolAccess(region, []string{target + "CreateUserPoolClient"}, []byte(`{"UserPoolId":"us-east-1_NewPool"}`)) {
					t.Fatal("client before verified ownership")
				}
				return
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
