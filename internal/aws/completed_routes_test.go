package aws

import (
	"slices"
	"strings"
	"testing"
)

func TestCompleteRoutes(t *testing.T) {
	start := []string{"*=aws-emulator", "cloudfront.viewers=aws-emulator", "browser.endpoints=aws-emulator", "cloudformation.resources=tenka", "wafv2.cloudfront=tenka", "sts.assumed-roles=aws-emulator"}
	routes, types, completed, err := CompleteRoutes(start, true)
	if err != nil || !completed {
		t.Fatalf("completed %v: %v", completed, err)
	}
	if err := CheckServiceRoutes(routes); err != nil {
		t.Error(err)
	}
	for _, want := range []string{"*=aws-emulator", "codebuild=tenka", "cognito.federation=tenka", "sts.assumed-roles=aws-emulator"} {
		if !slices.Contains(routes, want) {
			t.Errorf("%v lacks %s", routes, want)
		}
	}
	for _, gone := range []string{"cloudformation.resources=tenka", "wafv2.cloudfront=tenka"} {
		if slices.Contains(routes, gone) {
			t.Errorf("%s would share its stacks with the resource types", gone)
		}
	}
	if !slices.Contains(types, "AWS::Cognito::UserPool") || !slices.Contains(types, "AWS::Lambda::Function") {
		t.Errorf("types: %v", types)
	}

	// The operator's own choice stays, with everything that depends on it.
	routes, _, _, err = CompleteRoutes(append(slices.Clone(start), "codebuild=aws-emulator"), true)
	if err != nil || !slices.Contains(routes, "codebuild=aws-emulator") || slices.Contains(routes, "codebuild=tenka") || CheckServiceRoutes(routes) != nil {
		t.Errorf("with an owner for CodeBuild: %v, %v", routes, err)
	}
	// So does one that rules out the names of distributions.
	routes, types, _, err = CompleteRoutes([]string{"*=aws-emulator", "cloudformation.resources=tenka", "s3=tenka"}, true)
	if err != nil || CheckServiceRoutes(routes) != nil || slices.Contains(types, "AWS::CloudFront::Distribution") || !slices.Contains(types, "AWS::Lambda::Function") {
		t.Errorf("with an owner for Amazon S3: %v, %v, %v", routes, types, err)
	}
	for _, other := range [][]string{nil, {"*=aws-emulator"}, {"cloudformation=aws-emulator", "cloudformation.resources=tenka"}} {
		if routes, types, completed, err := CompleteRoutes(other, true); completed || err != nil || types != nil || !slices.Equal(routes, other) {
			t.Errorf("%v became %v, %v", other, routes, err)
		}
	}
	if _, _, _, err := CompleteRoutes([]string{"*=aws-emulator", "cloudformation.resources=tenka", "tide=tenka"}, true); err == nil || !strings.Contains(err.Error(), "--aws-route") {
		t.Errorf("an unknown service: %v", err)
	}
}
