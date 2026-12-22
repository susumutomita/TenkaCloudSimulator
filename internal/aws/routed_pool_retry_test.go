// SPDX-License-Identifier: MIT
package aws

import (
	"crypto/rand"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// https://docs.aws.amazon.com/AWSCloudFormation/latest/APIReference/API_CreateStack.html
func TestRoutedPoolCreateRetry(t *testing.T) {
	const stack = "arn:aws:cloudformation:us-east-1:123456789012:stack/Survey/session"
	const id = "<StackId>" + stack + "</StackId>"
	const token = "create00000000-0000-4000-8000-000000000000"
	const policy = `{"MfaConfiguration":"ON","SoftwareTokenMfaConfiguration":{"Enabled":true}}`
	const status = "<Stacks><member>" + id + "<StackName>Survey</StackName><StackStatus>CREATE_COMPLETE</StackStatus></member></Stacks>"
	const resources = "<StackResources><member>" + id + "<LogicalResourceId>Survey</LogicalResourceId><ResourceType>AWS::Cognito::UserPool</ResourceType><PhysicalResourceId>us-east-1_Survey</PhysicalResourceId><ResourceStatus>CREATE_COMPLETE</ResourceStatus></member></StackResources>"
	type step struct{ op, result string }
	steps := []step{
		{"DescribeStacks", "<Stacks/>"}, {"CreateStack", id}, {"DescribeStacks", status}, {"DescribeStackResources", resources},
		{"ListUserPoolClients", `{"UserPoolClients":[]}`}, {"SetUserPoolMfaConfig", policy}, {"GetUserPoolMfaConfig", policy},
		{"DescribeStacks", status}, {"DescribeStackResources", resources}, {"GetUserPoolMfaConfig", policy},
		{"DescribeStacks", status}, {"DescribeStackResources", resources}, {"GetUserPoolMfaConfig", strings.Replace(policy, "true", "false", 1)},
		{"DescribeStacks", status}, {"DescribeStackResources", strings.Replace(resources, "us-east-1_Survey", "us-east-1_Other", 1)},
	}
	var calls atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(calls.Add(1)) - 1
		if i >= len(steps) {
			t.Error("unexpected provider request")
			w.WriteHeader(500)
			return
		}
		next := steps[i]
		target := r.Header.Get("X-Amz-Target")
		if target != "" {
			body, err := io.ReadAll(r.Body)
			if err != nil || target != routeTargets["cognito-idp"]+next.op || !strings.Contains(string(body), `"UserPoolId":"us-east-1_Survey"`) {
				t.Error("unexpected pool operation")
			}
			if next.op == "SetUserPoolMfaConfig" && (!strings.Contains(string(body), `"MfaConfiguration":"ON"`) || !strings.Contains(string(body), `"SoftwareTokenMfaConfiguration":{"Enabled":true}`)) {
				t.Error("missing required software token MFA")
			}
			io.WriteString(w, next.result)
			return
		}
		if err := r.ParseForm(); err != nil || r.PostForm.Get("Action") != next.op {
			t.Error("unexpected stack operation")
			w.WriteHeader(400)
			return
		}
		name := r.PostForm.Get("StackName")
		switch i {
		case 0:
			if name != "" {
				t.Error("expected inventory before create")
			}
		case 1:
			if name != "Survey" || r.PostForm.Get("ClientRequestToken") != token {
				t.Error("wrong stack or request token")
			}
		default:
			if name != stack {
				t.Error("read by unverified stack name")
			}
		}
		fmt.Fprintf(w, "<%[1]sResponse><%[1]sResult>%[2]s</%[1]sResult></%[1]sResponse>", next.op, next.result)
	}))
	defer srv.Close()
	e := &localEmulator{host: srv.Listener.Addr().String(), transport: srv.Client().Transport.(*http.Transport), key: "TEST" + rand.Text(), secret: rand.Text()}
	defer e.transport.CloseIdleConnections()
	rs := &routedStacks{poolMFA: true, plans: map[string]*routedPlan{}}
	create := func(value, template string, wantOK bool, wantCalls int32) {
		t.Helper()
		q := cfnFields("CreateStack", "Survey")
		q.Set("ClientRequestToken", value)
		q.Set("TemplateBody", template)
		w := httptest.NewRecorder()
		if !rs.serve(t.Context(), w, e, "us-east-1", []byte(q.Encode())) || calls.Load() != wantCalls || (wantOK && (w.Code != 200 || !strings.Contains(w.Body.String(), id))) || (!wantOK && w.Code != 400) {
			t.Fatalf("status=%d calls=%d want success=%v calls=%d", w.Code, calls.Load(), wantOK, wantCalls)
		}
	}
	create(token, totpPoolStack, true, 7)
	create(token, strings.Replace(totpPoolStack, "'ON'", "'OPTIONAL'", 1), false, 7)
	create("different", totpPoolStack, false, 7)
	create(token, totpPoolStack, true, 10)
	create(token, totpPoolStack, false, 13)
	create(token, totpPoolStack, false, 15)
}

func TestRoutedPoolCreateNeedsUnambiguousInventory(t *testing.T) {
	const existing = "<Stacks><member><StackName>Survey</StackName><StackId>arn:aws:cloudformation:us-east-1:123456789012:stack/Survey/old</StackId></member></Stacks>"
	for _, tc := range []struct {
		name   string
		code   int
		result string
	}{
		{"existing", 200, existing},
		{"forbidden", 403, "<Stacks/>"},
		{"paged", 200, "<Stacks/><NextToken>more</NextToken>"},
		{"missing", 200, ""},
		{"duplicate", 200, "<Stacks/><Stacks/>"},
		{"unknown", 200, "<Stacks><member/></Stacks>"},
		{"invalid item", 200, "<Stacks><item/></Stacks>"},
		{"malformed", 200, "<Stacks>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) != 1 || r.ParseForm() != nil || r.PostForm.Get("Action") != "DescribeStacks" || r.PostForm.Has("StackName") {
					t.Error("unexpected operation on unconfirmed stack")
					w.WriteHeader(500)
					return
				}
				w.WriteHeader(tc.code)
				fmt.Fprintf(w, "<DescribeStacksResponse><DescribeStacksResult>%s</DescribeStacksResult></DescribeStacksResponse>", tc.result)
			}))
			defer srv.Close()
			e := &localEmulator{host: srv.Listener.Addr().String(), transport: srv.Client().Transport.(*http.Transport), key: "TEST" + rand.Text(), secret: rand.Text()}
			defer e.transport.CloseIdleConnections()
			rs := &routedStacks{poolMFA: true, plans: map[string]*routedPlan{}}
			q := cfnFields("CreateStack", "Survey")
			q.Set("ClientRequestToken", strings.Repeat("a", 128))
			q.Set("TemplateBody", totpPoolStack)
			w := httptest.NewRecorder()
			if !rs.serve(t.Context(), w, e, "us-east-1", []byte(q.Encode())) || w.Code != 400 || calls.Load() != 1 || len(rs.plans) != 0 {
				t.Fatal("unconfirmed stack name must stop before a provider write")
			}
		})
	}
}
