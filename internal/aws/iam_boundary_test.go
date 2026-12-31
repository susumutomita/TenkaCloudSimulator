package aws

import (
	"context"
	"net/url"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func boundaryDocument(statements ...string) string {
	return `{"Version":"2012-10-17","Statement":[` + strings.Join(statements, ",") + `]}`
}

// The boundary limits what the policies of a role allow, and follows the default
// version of its policy.
func TestIAMRoleBoundaryLimitsWhatTheRoleMayDo(t *testing.T) {
	p := newManagedQueryProbe(t)
	limit := p.create("Limit")
	arn := url.Values{"PolicyArn": {limit.Arn}}
	wide := boundaryDocument(`{"Effect":"Allow","Action":"*","Resource":"*"}`)
	may := func(action, resource, want string) {
		t.Helper()
		got, err := p.gateway.Identities.DecisionContext(context.Background(), "Bounded", action, resource)
		if err != nil || got != want {
			t.Fatal(action, resource, got, want, err)
		}
	}
	const object, queue = "arn:aws:s3:::managed-query/key", "arn:aws:sqs:us-east-1:000000000000:jobs"

	p.call("CreateRole", "", url.Values{"RoleName": {"Bounded"}, "AssumeRolePolicyDocument": {lambdaServiceTrust}, "PermissionsBoundary": {limit.Arn}}, 200,
		"<PermissionsBoundary><PermissionsBoundaryType>Policy</PermissionsBoundaryType><PermissionsBoundaryArn>"+limit.Arn+"</PermissionsBoundaryArn></PermissionsBoundary>")
	p.call("GetRole", "", url.Values{"RoleName": {"Bounded"}}, 200, "<PermissionsBoundaryArn>"+limit.Arn)
	p.call("GetPolicy", "", arn, 200, "<PermissionsBoundaryUsageCount>1</PermissionsBoundaryUsageCount>")
	may("s3:GetObject", object, "implicitDeny") // a boundary grants nothing
	// A resource policy that names the role cannot allow this, also while the role has no policy.
	may("sqs:SendMessage", queue, core.BoundaryDeny)
	p.call("PutRolePolicy", "", url.Values{"RoleName": {"Bounded"}, "PolicyName": {"all"}, "PolicyDocument": {wide}}, 200, "")
	may("s3:GetObject", object, "allowed")
	may("sqs:SendMessage", queue, core.BoundaryDeny)

	p.call("CreatePolicyVersion", "", url.Values{"PolicyArn": {limit.Arn}, "PolicyDocument": {boundaryDocument(`{"Effect":"Allow","Action":"sqs:*","Resource":"*"}`)}, "SetAsDefault": {"true"}}, 200, "v2")
	may("s3:GetObject", object, core.BoundaryDeny)
	may("sqs:SendMessage", queue, "allowed")
	p.call("DeletePolicyVersion", "", url.Values{"PolicyArn": {limit.Arn}, "VersionId": {"v1"}}, 200, "")
	p.call("DeletePolicy", "", arn, 409, "DeleteConflict")

	p.call("DeleteRolePermissionsBoundary", "", url.Values{"RoleName": {"Bounded"}}, 200, "")
	p.call("DeleteRolePermissionsBoundary", "", url.Values{"RoleName": {"Bounded"}}, 404, "NoSuchEntity")
	may("s3:GetObject", object, "allowed")
	for boundary, code := range map[string]string{"": "InvalidInput", "arn:aws:iam::000000000000:policy/Missing": "NoSuchEntity", "arn:aws:iam::111111111111:policy/Limit": "InvalidInput"} {
		status := 400
		if code == "NoSuchEntity" {
			status = 404
		}
		p.call("PutRolePermissionsBoundary", "", url.Values{"RoleName": {"Bounded"}, "PermissionsBoundary": {boundary}}, status, code)
	}
	p.call("PutRolePermissionsBoundary", "", url.Values{"RoleName": {"Bounded"}, "PermissionsBoundary": {limit.Arn}}, 200, "")
	may("s3:GetObject", object, core.BoundaryDeny)
	p.call("DeleteRolePolicy", "", url.Values{"RoleName": {"Bounded"}, "PolicyName": {"all"}}, 200, "")
	may("s3:GetObject", object, core.BoundaryDeny)
	may("sqs:SendMessage", queue, "implicitDeny")
	p.call("DeleteRolePermissionsBoundary", "", url.Values{"RoleName": {"Bounded"}}, 200, "")
	may("s3:GetObject", object, "implicitDeny")
	p.call("PutRolePermissionsBoundary", "", url.Values{"RoleName": {"Bounded"}, "PermissionsBoundary": {limit.Arn}}, 200, "")
	p.call("DeleteRole", "", url.Values{"RoleName": {"Bounded"}}, 200, "")
	p.call("DeletePolicy", "", arn, 200, "")
}

// An organizer lets participants make roles only with a boundary, as in
// https://docs.aws.amazon.com/IAM/latest/UserGuide/access_policies_boundaries.html#access_policies_boundaries-delegate
func TestIAMRequestConditionsOfADelegatedRoleMaker(t *testing.T) {
	p := newManagedQueryProbe(t)
	limit, other := p.create("Limit"), p.create("Other")
	const roles = `"Resource":"arn:aws:iam::000000000000:role/team-*"`
	condition := `"Condition":{"StringEquals":{"iam:PermissionsBoundary":"` + limit.Arn + `"}`
	policy, err := core.ParsePolicy([]byte(boundaryDocument(
		`{"Effect":"Allow","Action":["iam:CreateRole","iam:PutRolePolicy"],`+roles+`,`+condition+`}}`,
		`{"Effect":"Allow","Action":["iam:AttachRolePolicy","iam:DetachRolePolicy"],`+roles+`,`+condition+`,"ArnEquals":{"iam:PolicyARN":["`+other.Arn+`"]}}}`)))
	if err != nil {
		t.Fatal(err)
	}
	if err = p.gateway.Roles.MutateIdentityPolicy(context.Background(), "participant", &policy, false); err != nil {
		t.Fatal(err)
	}
	create := func(name, boundary string, status int, want string) {
		t.Helper()
		in := url.Values{"RoleName": {name}, "AssumeRolePolicyDocument": {lambdaServiceTrust}}
		if boundary != "" {
			in.Set("PermissionsBoundary", boundary)
		}
		p.call("CreateRole", "participant", in, status, want)
	}
	create("team-role", "", 403, "AccessDenied")
	create("team-role", other.Arn, 403, "AccessDenied")
	create("elsewhere", limit.Arn, 403, "AccessDenied")
	create("team-role", limit.Arn, 200, limit.Arn)
	p.role("team-free")
	inline := func(role string) url.Values {
		return url.Values{"RoleName": {role}, "PolicyName": {"own"}, "PolicyDocument": {managedQueryAllow}}
	}
	p.call("PutRolePolicy", "participant", inline("team-role"), 200, "")
	p.call("PutRolePolicy", "participant", inline("team-free"), 403, "AccessDenied")
	p.call("AttachRolePolicy", "participant", url.Values{"RoleName": {"team-role"}, "PolicyArn": {limit.Arn}}, 403, "AccessDenied")
	p.call("AttachRolePolicy", "participant", url.Values{"RoleName": {"team-free"}, "PolicyArn": {other.Arn}}, 403, "AccessDenied")
	p.call("AttachRolePolicy", "participant", url.Values{"RoleName": {"team-role"}, "PolicyArn": {other.Arn}}, 200, "")
	p.call("DeleteRolePermissionsBoundary", "participant", url.Values{"RoleName": {"team-role"}}, 403, "AccessDenied")
}

const boundaryTemplate = `Resources:
  Limit:
    Type: AWS::IAM::ManagedPolicy
    Properties:
      ManagedPolicyName: stack-limit
      Description: What the roles of a team may do
      PolicyDocument:
        Version: '2012-10-17'
        Statement: [{Effect: Allow, Action: 's3:GetObject', Resource: '*'}]
Outputs:
  Limit: {Value: !Ref Limit}
  Same: {Value: !GetAtt Limit.PolicyArn}
`

func TestStackManagedPolicyIsAPolicyOfItsStack(t *testing.T) {
	p := newManagedQueryProbe(t)
	stacks, err := NewStackStore(p.gateway.Store.Database())
	if err != nil {
		t.Fatal(err)
	}
	const arn = "arn:aws:iam::000000000000:policy/stack-limit"
	for body, want := range map[string]string{
		strings.Replace(boundaryTemplate, "Description:", "Roles: [Someone]\n      Description:", 1):    "Unsupported managed policy property: Roles",
		strings.Replace(boundaryTemplate, "Description:", "Path: /team/\n      Description:", 1):        "root-path",
		strings.Replace(boundaryTemplate, "Effect: Allow", "Effect: Permit", 1):                         "",
		strings.Replace(boundaryTemplate, "ManagedPolicyName: stack-limit", "ManagedPolicyName: ''", 1): "ManagedPolicyName",
	} {
		if _, err := compileStack("us-east-1", "limits", body, nil, "CAPABILITY_NAMED_IAM"); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatal(want, err)
		}
	}
	if _, err = compileStack("us-east-1", "limits", boundaryTemplate, nil, "CAPABILITY_IAM"); err == nil {
		t.Fatal("a named policy needs CAPABILITY_NAMED_IAM")
	}
	record := cfnIAMCompile(t, boundaryTemplate)
	if record.Outputs["Limit"] != arn || record.Outputs["Same"] != arn {
		t.Fatal(record.Outputs)
	}
	if err = stacks.Create(record); err != nil {
		t.Fatal(err)
	}
	p.call("CreateRole", "", url.Values{"RoleName": {"Bounded"}, "AssumeRolePolicyDocument": {lambdaServiceTrust}, "PermissionsBoundary": {arn}}, 200, arn)
	second, err := compileStack("us-east-1", "second", boundaryTemplate, nil, "CAPABILITY_NAMED_IAM")
	if err != nil {
		t.Fatal(err)
	}
	if err = stacks.Create(second); err == nil {
		t.Fatal("two stacks own one policy")
	}
	if err = stacks.Delete(record.Region, record.ID); err == nil {
		t.Fatal("a policy in use as a boundary was deleted")
	}
	p.call("GetPolicy", "", url.Values{"PolicyArn": {arn}}, 200, "What the roles of a team may do")
	p.call("DeleteRole", "", url.Values{"RoleName": {"Bounded"}}, 200, "")
	// The stack keeps the name of a policy that someone else deletes.
	p.call("DeletePolicy", "", url.Values{"PolicyArn": {arn}}, 200, "")
	taken := url.Values{"PolicyName": {"Stack-Limit"}, "PolicyDocument": {managedQueryAllow}}
	p.call("CreatePolicy", "", taken, 409, "EntityAlreadyExists")
	if err = stacks.Delete(record.Region, record.ID); err != nil {
		t.Fatal(err)
	}
	p.call("GetPolicy", "", url.Values{"PolicyArn": {arn}}, 404, "NoSuchEntity")
	p.call("CreatePolicy", "", taken, 200, "")

	// A boundary that someone sets on the role of a stack does not stop its deletion,
	// with a policy or without one.
	for _, policies := range []string{"", `
      Policies: [{PolicyName: own, PolicyDocument: {Version: '2012-10-17', Statement: [{Effect: Allow, Action: ['s3:GetObject', 's3:PutObject'], Resource: '*'}]}}]
`} {
		role := cfnIAMCompile(t, strings.Replace(cfnProfileTemplate, "      RoleName: NativeRole\n", "      RoleName: NativeRole\n"+strings.TrimPrefix(policies, "\n"), 1))
		if err = stacks.Create(role); err != nil {
			t.Fatal(err)
		}
		p.call("PutRolePermissionsBoundary", "", url.Values{"RoleName": {"NativeRole"}, "PermissionsBoundary": {"arn:aws:iam::aws:policy/AmazonSSMManagedInstanceCore"}}, 200, "")
		p.call("GetPolicy", "", url.Values{"PolicyArn": {"arn:aws:iam::aws:policy/AmazonSSMManagedInstanceCore"}}, 200, "<PermissionsBoundaryUsageCount>1</PermissionsBoundaryUsageCount>")
		if err = stacks.Delete(role.Region, role.ID); err != nil {
			t.Fatal(err)
		}
	}
}
