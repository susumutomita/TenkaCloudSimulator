// Copyright (c) 2026 TenkaCloudSimulator contributors
// SPDX-License-Identifier: MIT
package aws

import (
	"errors"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-resource-iam-role.html
func TestCFNInlineRoleWithPinnedPolicy(t *testing.T) {
	const template = `Resources:
  Writer:
    Type: AWS::IAM::Role
    Properties:
      RoleName: MetricsWriter
      AssumeRolePolicyDocument: ` + lambdaServiceTrust + `
      ManagedPolicyArns: ['` + iamLambdaInsightsARN + `']
      Policies: [{PolicyName: Read, PolicyDocument: ` + nativeReadPolicy + `}]
`
	const region = "us-east-1"
	const name = "MetricsWriter"
	compile := func(body string) (StackRecord, error) {
		return compileStack(region, "metrics", body, nil, "CAPABILITY_NAMED_IAM")
	}
	for _, bad := range []string{"arn:aws:iam::000000000000:policy/" + iamLambdaInsightsName, "arn:aws:iam::aws:policy/service-role/" + iamLambdaInsightsName} {
		if _, err := compile(strings.Replace(template, iamLambdaInsightsARN, bad, 1)); err == nil {
			t.Fatal("accepted a different policy owner or path")
		}
	}
	record, err := compile(template)
	if err != nil {
		t.Fatal(err)
	}
	if len(record.Resources) != 1 || record.Resources[0].NativeIAM == nil {
		t.Fatal("expected a native role")
	}
	db, err := core.New(t.TempDir() + "/iam.sqlite")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	stacks, err := NewStackStore(db.Database())
	if err != nil {
		t.Fatal(err)
	}
	roles, err := NewIAMRoleStore(db.Database())
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	denied := errors.New("missing role permission")
	check := func(actions string) func(string, string) error {
		policy, err := core.ParsePolicy([]byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Resource":"arn:aws:iam::000000000000:role/MetricsWriter","Action":[` + actions + `]}]}`))
		if err != nil {
			t.Fatal(err)
		}
		return func(action, resource string) error {
			if core.Evaluate(policy, action, resource) != "allowed" {
				return denied
			}
			return nil
		}
	}
	for _, actions := range []string{`"iam:CreateRole","iam:PutRolePolicy"`, `"iam:CreateRole","iam:AttachRolePolicy"`} {
		if err = stacks.createCheckedContext(ctx, record, check(actions)); !errors.Is(err, denied) {
			t.Fatal("missing role permission was not rejected", err)
		}
		if records, e := stacks.Records(region, ""); e != nil || len(records) != 0 {
			t.Fatal("denied stack was persisted", e)
		}
		if p, e := roles.ManagedPolicy(ctx, iamLambdaInsightsARN); e != nil || p.AttachmentCount != 0 {
			t.Fatal("unexpected attachment", e)
		}
	}
	create := check(`"iam:CreateRole","iam:PutRolePolicy","iam:AttachRolePolicy"`)
	split, err := NewStackStoreWithRoutes(db.Database(), &ServiceRoutes{external: map[string]bool{"iam": true}})
	if err != nil {
		t.Fatal(err)
	}
	if e := split.createCheckedContext(ctx, record, create); iamCode(e) != "NotImplemented" {
		t.Fatal("accepted an attachment with a different IAM owner", e)
	}
	if err = stacks.createCheckedContext(ctx, record, create); err != nil {
		t.Fatal(err)
	}
	records, err := stacks.Records(region, record.ID)
	if err != nil || len(records) != 1 || len(records[0].Resources) != 1 || records[0].Resources[0].NativeIAM == nil {
		t.Fatal("missing owned role", err)
	}
	generation := records[0].Resources[0].NativeIAM.Generation
	_, pins, err := roles.AttachedRolePolicies(ctx, name, "", 10, generation)
	if err != nil || generation == "" || len(pins) != 1 || pins[0].PolicyArn != iamLambdaInsightsARN {
		t.Fatal("wrong policy or role generation", err)
	}
	if _, _, e := roles.AttachedRolePolicies(ctx, name, "", 10, generation+"-old"); iamCode(e) != "NoSuchEntity" {
		t.Fatal("accepted a different role generation", e)
	}
	ids := core.NewIdentities(db)
	for _, tc := range []struct{ action, resource, want string }{
		{"s3:GetObject", "arn:aws:s3:::bucket/sample", "allowed"},
		{"logs:PutLogEvents", "arn:aws:logs:us-east-1:000000000000:log-group:/aws/lambda-insights:log-stream:test", "allowed"},
		{"logs:PutLogEvents", "arn:aws:logs:us-east-1:000000000000:log-group:/other:log-stream:test", "implicitDeny"},
	} {
		if got, e := ids.Decision(name, tc.action, tc.resource); e != nil || got != tc.want {
			t.Fatal(tc, got, e)
		}
	}
	remove := func(store *StackStore, actions string) error {
		authorize := check(actions)
		return store.deleteCheckedContext(ctx, region, record.ID, func(r StackRecord) error { return stackResourcePermissions(r, true, authorize) })
	}
	const allDelete = `"iam:DeleteRolePolicy","iam:DetachRolePolicy","iam:DeleteRole"`
	if e := remove(split, allDelete); iamCode(e) != "NotImplemented" {
		t.Fatal("accepted a detach with a different IAM owner", e)
	}
	if err = remove(stacks, `"iam:DeleteRolePolicy","iam:DeleteRole"`); !errors.Is(err, denied) {
		t.Fatal("missing detach permission was not rejected", err)
	}
	if _, current, e := roles.AttachedRolePolicies(ctx, name, "", 10, generation); e != nil || len(current) != 1 || current[0].PolicyArn != iamLambdaInsightsARN {
		t.Fatal("denied deletion changed the attachment", e)
	}
	if err = remove(stacks, allDelete); err != nil {
		t.Fatal(err)
	}
	if p, e := roles.ManagedPolicy(ctx, iamLambdaInsightsARN); e != nil || p.AttachmentCount != 0 {
		t.Fatal("expected retained policy without attachment", e)
	}
}
