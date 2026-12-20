// Copyright (c) 2026 TenkaCloudSimulator contributors
// SPDX-License-Identifier: MIT
package aws

import (
	"context"
	"net/url"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func TestNativeLambdaInsightsPolicyLifecycle(t *testing.T) {
	ctx := context.Background()
	db, _, stacks, _ := s3StackState(t)
	roles := &IAMRoleStore{db.Database()}
	version, err := roles.ManagedPolicyVersion(ctx, iamLambdaInsightsARN, "v1")
	if err != nil || version.Document != iamLambdaInsightsDocument || !version.IsDefaultVersion {
		t.Fatal(version, err)
	}
	if err := roles.DeleteManagedPolicy(ctx, iamLambdaInsightsARN); iamCode(err) != "UnmodifiableEntity" {
		t.Fatal("AWS-managed policy must stay immutable", err)
	}
	wrongARN := "arn:aws:iam::aws:policy/service-role/" + iamLambdaInsightsName
	if _, err := roles.ManagedPolicy(ctx, wrongARN); err == nil {
		t.Fatal("another path was accepted as an alias")
	}

	record := cfnIAMCompile(t, strings.Replace(ssmCoreCFNTemplate(), iamSSMCoreARN, iamLambdaInsightsARN, 1))
	if err := stacks.Create(record); err != nil {
		t.Fatal(err)
	}
	_, attached, err := roles.AttachedRolePolicies(ctx, "NativeRole", "", 1)
	if err != nil || len(attached) != 1 || attached[0].PolicyArn != iamLambdaInsightsARN {
		t.Fatal(attached, err)
	}
	const group = "arn:aws:logs:us-east-1:000000000000:log-group:"
	for _, tc := range []struct{ action, resource, want string }{
		{"logs:CreateLogGroup", group + "/aws/lambda-insights", "allowed"},
		{"logs:PutLogEvents", group + "/aws/lambda-insights:log-stream:sample", "allowed"},
		{"logs:PutLogEvents", group + "/other:log-stream:sample", "implicitDeny"},
		{"logs:DeleteLogGroup", group + "/aws/lambda-insights", "implicitDeny"},
		{"s3:GetObject", "arn:aws:s3:::test/sample", "implicitDeny"},
	} {
		if got, err := core.NewIdentities(db).Decision("NativeRole", tc.action, tc.resource); err != nil || got != tc.want {
			t.Fatalf("%s %s: got %s, want %s (%v)", tc.action, tc.resource, got, tc.want, err)
		}
	}
	if err := stacks.Delete(record.Region, record.ID); err != nil {
		t.Fatal(err)
	}
	policy, err := roles.ManagedPolicy(ctx, iamLambdaInsightsARN)
	if err != nil || policy.AttachmentCount != 0 {
		t.Fatal("stack deletion should remove only the attachment", policy, err)
	}
	if _, err := roles.ManagedPolicy(ctx, iamSSMCoreARN); err != nil {
		t.Fatal("adding a pin must preserve existing pins", err)
	}
}

func TestNativeLambdaInsightsPolicyExactARNAndAttachmentPagination(t *testing.T) {
	probe := newManagedQueryProbe(t)
	probe.role("Reader")
	local := probe.create(iamLambdaInsightsName)
	for _, arn := range []string{iamSSMCoreARN, iamLambdaInsightsARN, local.Arn} {
		probe.call("AttachRolePolicy", "", url.Values{"RoleName": {"Reader"}, "PolicyArn": {arn}}, 200, "AttachRolePolicyResponse")
	}
	fields := url.Values{"RoleName": {"Reader"}, "MaxItems": {"1"}}
	for _, arn := range []string{iamSSMCoreARN, iamLambdaInsightsARN, local.Arn} {
		body := probe.call("ListAttachedRolePolicies", "", fields, 200, arn)
		for _, other := range []string{iamSSMCoreARN, iamLambdaInsightsARN, local.Arn} {
			if other != arn && strings.Contains(body, other) {
				t.Fatal("unexpected attachment on single-item page", other)
			}
		}
		if arn != local.Arn {
			fields.Set("Marker", queryMarker(t, body, "ListAttachedRolePoliciesResult"))
		}
	}
	probe.call("GetPolicyVersion", "", url.Values{"PolicyArn": {iamLambdaInsightsARN}, "VersionId": {"v1"}}, 200, "<VersionId>v1</VersionId>")
	probe.call("GetPolicyVersion", "", url.Values{"PolicyArn": {iamLambdaInsightsARN}, "VersionId": {"v2"}}, 404, "NoSuchEntity")
}
