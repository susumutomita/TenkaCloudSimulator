package aws

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

// roleCaller lets routes know a role and returns a function that sends signed
// requests as that role.
func roleCaller(t *testing.T, routes *ServiceRoutes) func(ctx context.Context, service, operation, body string) *httptest.ResponseRecorder {
	t.Helper()
	as := signer{"ExampleRole01", "synthetic-role-secret", "synthetic-only-session"}
	if routes.roles == nil {
		routes.roles = &emulatorRoleGrants{until: map[[32]byte]time.Time{}}
	}
	grantRole(t, routes, as, time.Now().Add(time.Hour))
	return func(ctx context.Context, service, operation, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		if !routes.ForwardEmulatorRole(w, roleRequest(ctx, as, service, operation, body, time.Now())) {
			t.Errorf("%s was not delegated", service)
		}
		return w
	}
}

func TestRoleRequestsBehindACompositeStackCanBeCancelled(t *testing.T) {
	backend, emulator := slowEmulator(t)
	routes := &ServiceRoutes{external: map[string]bool{"cloudformation": true, "cognito-idp": true}, emulator: emulator, stacks: &routedStacks{poolMFA: true, plans: map[string]*routedPlan{}}}
	send := roleCaller(t, routes)
	release, err := routes.stacks.mu.write(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	waiting := map[string][3]string{
		"a stack": {"cloudformation", "", cfnFields("DescribeStacks", "Other").Encode()}, "a pool": {"cognito-idp", "CreateUserPoolClient", `{"UserPoolId":"us-east-1_Other"}`},
	}
	for name, request := range waiting {
		ctx, cancel := context.WithCancel(t.Context())
		answered := make(chan *httptest.ResponseRecorder, 1)
		go func() { answered <- send(ctx, request[0], request[1], request[2]) }()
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
	if len(backend.calls) != 0 {
		t.Errorf("a cancelled request was sent: %v", backend.calls)
	}
	release()
	for name, request := range waiting {
		if w := send(t.Context(), request[0], request[1], request[2]); w.Code != http.StatusOK {
			t.Errorf("%s after the stack: %d %s", name, w.Code, w.Body)
		}
	}
}

// This also holds for a simulator without a type for Tenka.
func TestARoleCannotEndTheMFAOfAPoolUnderAnotherPolicy(t *testing.T) {
	f := newFakeEmulator(t)
	operatorCall(t, provisioningRoutes(t, f), createStack(testTemplate(testPool)))
	f.template = f.stack.Get("TemplateBody")
	f.objects["/templates/t.json"] = testTemplate(`"Pool":{"Type":"AWS::Cognito::UserPool","Properties":{"UserPoolName":"b"}}`)
	plain := testTemplate(`"Pool":{"Type":"AWS::Cognito::UserPool","Properties":{"UserPoolName":"b"}}`)
	remote := url.Values{"Action": {"UpdateStack"}, "StackName": {"s"}, "TemplateURL": {"https://s3.us-east-1.amazonaws.com/templates/t.json"}}
	for name, test := range map[string]struct {
		form   url.Values
		types  []string
		reason string
	}{
		"left out, no type": {updateStack(plain), nil, "no longer states the MFA policy"}, "left out, another type": {updateStack(plain), provision.Types[:1], "no longer states the MFA policy"},
		"an object": {remote, nil, "no longer states the MFA policy"}, "ended": {updateStack(strings.Replace(plain, `"UserPoolName":"b"`, `"MfaConfiguration":"OFF"`, 1)), nil, ""},
	} {
		send := roleCaller(t, typedRoutes(t, f, test.types))
		f.stack = nil
		if w := send(t.Context(), "cloudformation", "", test.form.Encode()); (w.Code == http.StatusOK) != (test.reason == "") || !strings.Contains(w.Body.String(), test.reason) || (f.stack != nil) != (test.reason == "") {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
}
