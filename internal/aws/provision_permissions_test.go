package aws

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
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
		kind, logical, action, field, resource, call string
		properties, old                              map[string]any
	}{
		"an MFA policy": {provision.MFAType, "PoolTenkaMfa", "cognito-idp:SetUserPoolMfaConfig", "UserPoolId", surveyPoolARN, "SetUserPoolMfaConfig", pool, nil},
		"tags":          {provision.TagsType, "ScaleTenkaTags", "application-autoscaling:TagResource", "Tags", surveyScale, "TagResource", tags("a"), nil},
		"removed tags":  {provision.TagsType, "ScaleTenkaTags", "application-autoscaling:UntagResource", "TagKeys", surveyScale, "UntagResource", tags("a"), tags("a", "b")},
	}
	stage := func(t *testing.T) (*fakeEmulator, *provisionChannel) {
		f := newFakeEmulator(t)
		f.more = func(w http.ResponseWriter, r *http.Request, operation string, _ url.Values, body []byte) bool {
			switch operation {
			case "DescribeScalableTargets":
				_, _ = fmt.Fprintf(w, `{"ScalableTargets":[{"ScalableTargetARN":%q}]}`, surveyScale)
			default:
				return f.tagging(w, operation, body)
			}
			return true
		}
		return f, deployChannel(t, f)
	}
	ask := func(t *testing.T, f *fakeEmulator, channel *provisionChannel, name string) customResponse {
		t.Helper()
		test := work[name]
		request := map[string]any{"RequestType": "Create", "ResponseURL": "https://" + f.server.Listener.Addr().String() + "/answer", "StackId": testStack, "RequestId": "r", "LogicalResourceId": test.logical, "ResourceType": test.kind, "ResourceProperties": test.properties}
		status := "CREATE_IN_PROGRESS"
		if test.old != nil {
			request["RequestType"], request["PhysicalResourceId"], request["OldResourceProperties"], status = "Update", surveyTarget+"|tags", test.old, "UPDATE_IN_PROGRESS"
			if f.tagged == nil {
				f.tagged = map[string]string{"a": "v", "b": "v"}
			}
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
		if err := channel.answer(t.Context(), "us-east-1", time.Now(), message); err != nil || len(f.answers) != 1 {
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
			key, service string
			roles        map[string]fakeRole
			reason       string
		}{
			"the operator":                          {"EmulatorOperator", "", nil, ""},
			"a role with the permission":            {deployKey, "", map[string]fakeRole{"deploy": deploy(true)}, ""},
			"a role without it":                     {deployKey, "", map[string]fakeRole{"deploy": deploy(false)}, test.action + " failed: " + test.field + ": the role that changes the stack is not allowed to do this"},
			"a service role with it":                {deployKey, stackRole, map[string]fakeRole{"deploy": deploy(false), "stack": service(true)}, ""},
			"a service role without it":             {deployKey, stackRole, map[string]fakeRole{"deploy": deploy(true), "stack": service(false)}, ": the service role of the stack is not allowed to do this"},
			"the operator with a poor service role": {"EmulatorOperator", stackRole, map[string]fakeRole{"stack": service(false)}, ": the service role of the stack is not allowed to do this"},
			"a limited session":                     {limitedKey, "", map[string]fakeRole{"deploy": deploy(true)}, "cannot be evaluated. Give the stack a service role"},
			"a limited session, but a service role": {limitedKey, stackRole, map[string]fakeRole{"stack": service(true)}, ""},
			"a session of another issuer":           {"ASIAUNKNOWN00001", "", map[string]fakeRole{"deploy": deploy(true)}, "cannot be evaluated. Give the stack a service role"},
			"an unknown caller":                     {"", "", nil, "the caller that changes the stack cannot be found"},
			"a role that is gone":                   {deployKey, "", nil, "the role that changes the stack cannot be found"},
			"a new role with the old name":          {deployKey, "", map[string]fakeRole{"deploy": {arn: deployRole, id: "AROADEPLOYROLE02"}}, "the role that changes the stack cannot be found"},
		} {
			f, channel := stage(t)
			f.serviceRole = subject.service
			f.roles = subject.roles
			if f.trail = startedBy(subject.key); subject.key == "" {
				f.trail = nil
			}
			got := ask(t, f, channel, name)
			if (subject.reason == "") != (got.Status == "SUCCESS") || !strings.Contains(got.Reason, subject.reason) || (f.called(test.call) == 1) != (subject.reason == "") {
				t.Errorf("%s of %s: %+v, %d calls", name, who, got, f.called(test.call))
			}
		}
	}
	// The rollback of a refused change asks for what is still there.
	for name, test := range work {
		f, channel := stage(t)
		f.mfa, f.tagged, f.trail = pool["MfaConfiguration"].(string), map[string]string{"a": "v"}, startedBy(deployKey)
		f.roles = map[string]fakeRole{"deploy": {arn: deployRole, id: "AROADEPLOYROLE01", allowed: func(string, string, map[string]string) bool { return false }}}
		if got := ask(t, f, channel, name); got.Status != "SUCCESS" || f.called(test.call) != 0 {
			t.Errorf("%s without a change: %+v, %d calls", name, got, f.called(test.call))
		}
	}
	// A change that is allowed in part does nothing.
	f, channel := stage(t)
	f.tagged, f.trail = map[string]string{"b": "v"}, startedBy(deployKey)
	f.roles = map[string]fakeRole{"deploy": {arn: deployRole, id: "AROADEPLOYROLE01", allowed: func(action, _ string, _ map[string]string) bool {
		return action != "application-autoscaling:TagResource"
	}}}
	if got := ask(t, f, channel, "removed tags"); got.Status != "FAILED" || f.called("UntagResource") != 0 {
		t.Errorf("allowed in part: %+v, %d calls", got, f.called("UntagResource"))
	}
	// Somebody replaces the role after Tenka has found it.
	f, channel = stage(t)
	next, all := f.more, func(string, string, map[string]string) bool { return true }
	f.trail, f.roles = startedBy(deployKey), map[string]fakeRole{"deploy": {arn: deployRole, id: "AROADEPLOYROLE01", allowed: all}}
	f.more = func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
		if operation == "GetRole" {
			f.roles["deploy"] = fakeRole{arn: deployRole, id: "AROADEPLOYROLE02", allowed: all}
		}
		return next(w, r, operation, form, body)
	}
	if got := ask(t, f, channel, "an MFA policy"); got.Status != "FAILED" || !strings.Contains(got.Reason, "the permissions of the role that changes the stack cannot be read") || f.called("SetUserPoolMfaConfig") != 0 {
		t.Errorf("a replaced role: %+v, %d calls", got, f.called("SetUserPoolMfaConfig"))
	}
	// CloudTrail does not tell which of two callers it was.
	for second, want := range map[string]string{"EmulatorOperator": "SUCCESS", deployKey: "SUCCESS", limitedKey: "FAILED"} {
		for _, keys := range [][]string{{deployKey, second}, {second, deployKey}} {
			f, channel := stage(t)
			f.trail = nil
			f.roles = map[string]fakeRole{"deploy": {arn: deployRole, id: "AROADEPLOYROLE01", allowed: func(string, string, map[string]string) bool { return true }}}
			for _, key := range keys {
				f.trail = append(f.trail, trailEvent{5, trailCall("ExecuteChangeSet", key, `"requestParameters":{"stackName":"s"}`)})
			}
			if got := ask(t, f, channel, "tags"); got.Status != want || (f.called("TagResource") == 1) != (want == "SUCCESS") {
				t.Errorf("one of %v: %+v", keys, got)
			}
		}
	}
	for name, unknown := range map[string]func(*fakeEmulator){
		"a refused call": func(f *fakeEmulator) { f.status["DescribeStacks"] = http.StatusBadRequest },
		"no stack":       func(f *fakeEmulator) { f.state = "" },
	} {
		f, channel := stage(t)
		unknown(f)
		if err := channel.allow(t.Context(), "us-east-1", customRequest{StackId: testStack}, "a:B", "Field", "*", nil); err == nil {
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
		f.more = func(w http.ResponseWriter, _ *http.Request, operation string, _ url.Values, body []byte) bool {
			switch operation {
			case "DescribeScalableTargets":
				_, _ = fmt.Fprintf(w, `{"ScalableTargets":[{"ScalableTargetARN":%q}]}`, surveyScale)
			default:
				return f.tagging(w, operation, body)
			}
			return true
		}
		f.resources = map[string]string{
			"Scale":          "<PhysicalResourceId>" + surveyTarget + "</PhysicalResourceId><ResourceType>AWS::ApplicationAutoScaling::ScalableTarget</ResourceType>",
			"ScaleTenkaTags": "<ResourceType>" + provision.TagsType + "</ResourceType><ResourceStatus>DELETE_IN_PROGRESS</ResourceStatus>",
		}
		channel := deployChannel(t, f)
		f.trail, f.tagged = startedBy(deployKey), map[string]string{"a": "v"}
		message, err := json.Marshal(sealed(map[string]any{"RequestType": "Delete", "ResponseURL": "https://" + f.server.Listener.Addr().String() + "/answer", "StackId": testStack, "RequestId": "r", "LogicalResourceId": "ScaleTenkaTags", "PhysicalResourceId": surveyTarget + "|tags", "ResourceType": provision.TagsType,
			"ResourceProperties": map[string]any{"Target": surveyTarget, "Tags": []any{map[string]string{"Key": "a", "Value": "v"}}}}))
		if err != nil {
			t.Fatal(err)
		}
		if err := channel.answer(t.Context(), "us-east-1", time.Now(), message); err != nil || len(f.answers) != 1 {
			t.Fatalf("%v %v", err, f.answers)
		}
		if got := f.answers[0]; (got.Status == "SUCCESS") != allowed || (f.called("UntagResource") == 1) != allowed || !allowed && !strings.Contains(got.Reason, "application-autoscaling:UntagResource failed: TagKeys: the role that changes the stack is not allowed to do this") {
			t.Errorf("allowed %v: %+v, %d calls", allowed, got, f.called("UntagResource"))
		}
	}
}
