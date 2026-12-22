package aws

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

const (
	surveyPool    = "us-east-1_Survey1"
	surveyPoolARN = "arn:aws:cognito-idp:us-east-1:000000000000:userpool/" + surveyPool
	surveyTarget  = "service/tides/api|ecs:service:DesiredCount|ecs"
	surveyScale   = "arn:aws:application-autoscaling:us-east-1:000000000000:scalable-target/0a"
	deployRole    = "arn:aws:iam::000000000000:role/teams/deploy"
	stackRole     = "arn:aws:iam::000000000000:role/stack"
	deploySession = "AROADEPLOYROLE01:release"
)

// CloudFormation creates a resource with the permissions of the stack's service
// role or of the caller. What Tenka does for a stack needs the same ones.
func TestAStackNeedsThePermissionsForTheWorkOfTenka(t *testing.T) {
	pool := map[string]any{"UserPoolId": surveyPool, "MfaConfiguration": "OPTIONAL"}
	tags := func(keys ...string) map[string]any {
		var list []any
		for _, key := range keys {
			list = append(list, map[string]string{"Key": key, "Value": "v"})
		}
		return map[string]any{"Target": surveyTarget, "Tags": list}
	}
	work := map[string]struct {
		kind, logical, action, resource, call string
		properties, old                       map[string]any
	}{
		"an MFA policy": {provision.MFAType, "PoolTenkaMfa", "cognito-idp:SetUserPoolMfaConfig", surveyPoolARN, "SetUserPoolMfaConfig", pool, nil},
		"tags":          {provision.TagsType, "ScaleTenkaTags", "application-autoscaling:TagResource", surveyScale, "TagResource", tags("a"), nil},
		"removed tags":  {provision.TagsType, "ScaleTenkaTags", "application-autoscaling:UntagResource", surveyScale, "UntagResource", tags("a"), tags("a", "b")},
	}
	stage := func(t *testing.T) (*fakeEmulator, *provisionChannel) {
		f := newFakeEmulator(t)
		f.more = func(w http.ResponseWriter, r *http.Request, operation string, _ url.Values, _ []byte) bool {
			switch operation {
			case "DescribeScalableTargets":
				_, _ = fmt.Fprintf(w, `{"ScalableTargets":[{"ScalableTargetARN":%q}]}`, surveyScale)
			case "TagResource", "UntagResource":
				_, _ = fmt.Fprint(w, `{}`)
			default:
				return false
			}
			return true
		}
		channel := provisioningRoutes(t, f).provisioner.channel
		channel.patience = 0
		return f, channel
	}
	ask := func(t *testing.T, f *fakeEmulator, channel *provisionChannel, name, caller string) customResponse {
		t.Helper()
		test := work[name]
		properties := map[string]any{"TenkaCaller": caller}
		for key, value := range test.properties {
			properties[key] = value
		}
		if caller == "" {
			delete(properties, "TenkaCaller")
		}
		request := map[string]any{"RequestType": "Create", "ResponseURL": "https://" + f.server.Listener.Addr().String() + "/answer", "StackId": testStack, "RequestId": "r", "LogicalResourceId": test.logical, "ResourceType": test.kind, "ResourceProperties": properties}
		status := "CREATE_IN_PROGRESS"
		if test.old != nil {
			request["RequestType"], request["PhysicalResourceId"], request["OldResourceProperties"], status = "Update", surveyTarget+"|tags", test.old, "UPDATE_IN_PROGRESS"
		}
		f.resources = map[string]string{
			"Pool":       "<PhysicalResourceId>" + surveyPool + "</PhysicalResourceId><ResourceType>AWS::Cognito::UserPool</ResourceType>",
			"Scale":      "<PhysicalResourceId>" + surveyTarget + "</PhysicalResourceId><ResourceType>AWS::ApplicationAutoScaling::ScalableTarget</ResourceType>",
			test.logical: "<ResourceType>" + test.kind + "</ResourceType><ResourceStatus>" + status + "</ResourceStatus>",
		}
		f.answers = nil
		message, err := json.Marshal(sealed(request))
		if err != nil {
			t.Fatal(err)
		}
		defer channel.forget(message)
		if err := channel.answer(t.Context(), "us-east-1", testTopic, message); err != nil || len(f.answers) != 1 {
			t.Fatalf("%v %v", err, f.answers)
		}
		return f.answers[0]
	}
	for name, test := range work {
		// A role that may do everything but one thing, and one that may do only this
		// and what comes with it.
		role := func(arn, id string, allowed bool, forwarded, session string) fakeRole {
			return fakeRole{arn: arn, id: id, allowed: func(action, resource string, stated map[string]string) bool {
				if stated["aws:viaawsservice"] != "boolean "+forwarded || stated["aws:userid"] != "string "+id+":"+session {
					t.Errorf("%s: %s with %v", name, action, stated)
				}
				return allowed || action != test.action || resource != test.resource
			}}
		}
		deploy := func(allowed bool) fakeRole {
			return role(deployRole, "AROADEPLOYROLE01", allowed, "true", "release")
		}
		service := func(allowed bool) fakeRole {
			return role(stackRole, "AROASTACKROLE001", allowed, "false", "AWSCloudFormation")
		}
		for who, subject := range map[string]struct {
			caller, service string
			roles           map[string]fakeRole
			reason          string
		}{
			"the operator":                          {"", "", nil, ""},
			"a role with the permission":            {deploySession, "", map[string]fakeRole{"deploy": deploy(true)}, ""},
			"a role without it":                     {deploySession, "", map[string]fakeRole{"deploy": deploy(false)}, deployRole + " is not authorized to perform: " + test.action + " on resource: " + test.resource},
			"a service role with it":                {deploySession, stackRole, map[string]fakeRole{"deploy": deploy(false), "stack": service(true)}, ""},
			"a service role without it":             {deploySession, stackRole, map[string]fakeRole{"deploy": deploy(true), "stack": service(false)}, stackRole + " is not authorized"},
			"the operator with a poor service role": {"", stackRole, map[string]fakeRole{"stack": service(false)}, stackRole + " is not authorized"},
			"a limited session":                     {limitedSession, "", nil, "cannot evaluate the policies, tags or MFA of the session"},
			"a limited session, but a service role": {limitedSession, stackRole, map[string]fakeRole{"stack": service(true)}, ""},
			"a role that is gone":                   {deploySession, "", nil, "cannot find the role"},
			"a new role with the old name":          {deploySession, "", map[string]fakeRole{"deploy": {arn: deployRole, id: "AROADEPLOYROLE02"}}, "cannot find the role"},
		} {
			f, channel := stage(t)
			f.serviceRole = subject.service
			f.roles = subject.roles
			got := ask(t, f, channel, name, subject.caller)
			if (subject.reason == "") != (got.Status == "SUCCESS") || !strings.Contains(got.Reason, subject.reason) || (f.called(test.call) == 1) != (subject.reason == "") {
				t.Errorf("%s of %s: %+v, %d calls", name, who, got, f.called(test.call))
			}
		}
	}
	for name, unknown := range map[string]func(*fakeEmulator){
		"a refused call": func(f *fakeEmulator) { f.status["DescribeStacks"] = http.StatusBadRequest },
		"no stack":       func(f *fakeEmulator) { f.state = "" },
	} {
		f, channel := stage(t)
		unknown(f)
		if err := channel.allow(t.Context(), "us-east-1", customRequest{StackId: testStack}, "a:B", "*"); err == nil {
			t.Errorf("%s: the service role of the stack is unknown, and its work was allowed", name)
		}
	}
}

// A template can drop the tags of a target. The stack then deletes their
// resource, and its role must be allowed to remove them.
func TestARoleNeedsAPermissionToDropTags(t *testing.T) {
	for _, allowed := range []bool{true, false} {
		f := newFakeEmulator(t)
		f.template = testTemplate(`"Scale":{"Type":"AWS::ApplicationAutoScaling::ScalableTarget"}`)
		f.roles = map[string]fakeRole{"deploy": {arn: deployRole, id: "AROADEPLOYROLE01", allowed: func(action, resource string, _ map[string]string) bool {
			return allowed || action != "application-autoscaling:UntagResource" || resource != surveyScale
		}}}
		f.more = func(w http.ResponseWriter, _ *http.Request, operation string, _ url.Values, _ []byte) bool {
			switch operation {
			case "DescribeScalableTargets":
				_, _ = fmt.Fprintf(w, `{"ScalableTargets":[{"ScalableTargetARN":%q}]}`, surveyScale)
			case "UntagResource":
				_, _ = fmt.Fprint(w, `{}`)
			default:
				return false
			}
			return true
		}
		f.resources = map[string]string{
			"Scale":          "<PhysicalResourceId>" + surveyTarget + "</PhysicalResourceId><ResourceType>AWS::ApplicationAutoScaling::ScalableTarget</ResourceType>",
			"ScaleTenkaTags": "<ResourceType>" + provision.TagsType + "</ResourceType><ResourceStatus>DELETE_IN_PROGRESS</ResourceStatus>",
		}
		channel := provisioningRoutes(t, f).provisioner.channel
		channel.patience = 0
		message, err := json.Marshal(sealed(map[string]any{"RequestType": "Delete", "ResponseURL": "https://" + f.server.Listener.Addr().String() + "/answer", "StackId": testStack, "RequestId": "r", "LogicalResourceId": "ScaleTenkaTags", "PhysicalResourceId": surveyTarget + "|tags", "ResourceType": provision.TagsType,
			"ResourceProperties": map[string]any{"TenkaCaller": deploySession, "Target": surveyTarget, "Tags": []any{map[string]string{"Key": "a", "Value": "v"}}}}))
		if err != nil {
			t.Fatal(err)
		}
		if err := channel.answer(t.Context(), "us-east-1", testTopic, message); err != nil || len(f.answers) != 1 {
			t.Fatalf("%v %v", err, f.answers)
		}
		if got := f.answers[0]; (got.Status == "SUCCESS") != allowed || (f.called("UntagResource") == 1) != allowed || !allowed && !strings.Contains(got.Reason, deployRole+" is not authorized to perform: application-autoscaling:UntagResource") {
			t.Errorf("allowed %v: %+v, %d calls", allowed, got, f.called("UntagResource"))
		}
	}
}

// Tenka records who changes a stack, because the emulator does not tell it.
func TestATemplateNamesItsCaller(t *testing.T) {
	grant := roleGrant{signer: signer{key: "ASIAEXAMPLE", secret: "s", token: "t"}, session: deploySession}
	limited, unknown := grant, grant
	limited.limited, unknown.session = true, ""
	for name, test := range map[string]struct {
		caller stackCaller
		want   any
	}{
		"the operator":            {stackCaller{}, nil},
		"a role":                  {grant.stackCaller(), deploySession},
		"a limited session":       {limited.stackCaller(), limitedSession},
		"a session without an ID": {unknown.stackCaller(), limitedSession},
	} {
		f := newFakeEmulator(t)
		routes := provisioningRoutes(t, f)
		body, err := routes.provisioner.prepare(t.Context(), test.caller, "us-east-1", []byte(createStack(testTemplate(testPool)).Encode()))
		if err != nil {
			t.Fatal(err)
		}
		if f.stack, err = url.ParseQuery(string(body)); err != nil {
			t.Fatal(err)
		}
		if got := object(object(f.sent()["PoolTenkaMfa"])["Properties"])["TenkaCaller"]; got != test.want {
			t.Errorf("%s: %v", name, got)
		}
	}
	// The route of a role hands its session on.
	f := newFakeEmulator(t)
	routes := provisioningRoutes(t, f)
	f.secrets["ASIAEXAMPLE"] = rolesSecret
	if !routes.roles.remember([]byte("Action=AssumeRole&RoleArn=r&RoleSessionName=release"), issuedSession("ASIAEXAMPLE", deploySession, time.Now().Add(time.Hour)), false, time.Now()) {
		t.Fatal("no grant")
	}
	if w, _ := roleCall(t, routes, signer{"ASIAEXAMPLE", rolesSecret, rolesToken}, createStack(testTemplate(testPool)), 0); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if got := object(object(f.sent()["PoolTenkaMfa"])["Properties"])["TenkaCaller"]; got != deploySession {
		t.Errorf("the caller of the stack is %v", got)
	}
	if !slices.Contains(f.calls, "ASIAEXAMPLE CreateStack") {
		t.Errorf("%v", f.calls)
	}
}
