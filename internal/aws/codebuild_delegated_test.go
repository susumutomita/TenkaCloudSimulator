package aws

import (
	"context"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func TestCodeBuildProjectOwnerRequiresOperator(t *testing.T) {
	for _, flags := range [][]string{
		{"codebuild.projects=aws-emulator"}, {"iam.projects=aws-emulator"},
		{"codebuild.projects=tenka", "codebuild=tenka"},
		{"codebuild.projects=aws-emulator", "codebuild=tenka", "iam=tenka"},
		{"codebuild.projects=aws-emulator", "codebuild=aws-emulator", "iam=aws-emulator"},
	} {
		if _, err := NewServiceRoutes(flags, ""); err == nil {
			t.Fatalf("accepted %v", flags)
		}
	}
	r := &ServiceRoutes{external: map[string]bool{buildProjectGroup: true, "iam": true, "codebuild": false}}
	ctx := context.Background()
	if _, err := r.BuildProjectReader()(ctx, "us-east-1", "sample-project"); err == nil {
		t.Fatal("unsigned project read")
	}
	for _, key := range []string{"TCSIMOPERATOR", "participant"} {
		ctx := context.WithValue(ctx, routedSignatureKey{}, sdkSignature{service: "codebuild", region: "us-east-1", key: key})
		request := httptest.NewRequestWithContext(ctx, "POST", "/", nil)
		request.Header.Set("Content-Type", "application/x-amz-json-1.1")
		request.Header.Set("X-Amz-Target", "CodeBuild_20161006.StartBuild")
		reply := httptest.NewRecorder()
		handled := r.Forward(reply, request)
		if key == "TCSIMOPERATOR" {
			if handled || reply.Header().Get("X-Simulator-AWS-Backend") != "tenka" {
				t.Fatal("execution routed away")
			}
			request.Header.Add("X-Amz-Target", "CodeBuild_20161006.DeleteProject")
			if !r.Forward(reply, request) || reply.Code != 403 {
				t.Fatal("ambiguous target accepted")
			}
		} else if !handled || reply.Code != 403 {
			t.Fatal("non-operator routed")
		}
	}
}

func TestCodeBuildRoleDocument(t *testing.T) {
	policy := &core.Policy{Version: "2012-10-17"}
	add := func(statement string) bool {
		return addBuildDocument(policy, url.PathEscape(`{"Version":"2012-10-17","Statement":`+statement+"}"))
	}
	if !add(`{"Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::example/*"}`) ||
		!add(`[{"Effect":"Deny","Action":["s3:Get*"],"Resource":["arn:aws:s3:::example/private/*"]}]`) ||
		!add(`{"Effect":"Allow","Action":"ssm:*","Resource":"*","Condition":{"Null":{"key":"false"}}}`) {
		t.Fatal("valid document rejected")
	}
	if core.Evaluate(*policy, "s3:GetObject", "arn:aws:s3:::example/input") != "allowed" ||
		core.Evaluate(*policy, "s3:GetObject", "arn:aws:s3:::example/private/input") != "explicitDeny" ||
		core.Evaluate(*policy, "ssm:GetParameter", "arn:aws:ssm:us-east-1:000000000000:parameter/name") != "implicitDeny" {
		t.Fatal("unexpected effective grants")
	}
	for _, stmt := range []string{
		`{"Effect":"Deny","Action":"*","Resource":"*","Condition":{"Null":{"key":"false"}}}`,
		`{"Effect":"Deny","NotAction":"iam:*","Resource":"*"}`,
		`{"Effect":"Deny","Effect":"Allow","Action":"*","Resource":"*"}`,
		`{"Effect":"Allow","Action":"*","Resource":"*","Principal":"*"}`,
		`{"Effect":"Allow","Action":"s3:GetObject"}`,
		`[]`,
	} {
		if add(stmt) {
			t.Fatal("invalid or unsupported document was accepted")
		}
	}
}
