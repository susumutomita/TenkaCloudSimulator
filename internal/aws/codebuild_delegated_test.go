package aws

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func TestCodeBuildProjectRoutes(t *testing.T) {
	for _, tc := range []struct {
		flags []string
		want  string
	}{
		{[]string{"codebuild.projects=aws-emulator"}, "codebuild.projects requires codebuild=tenka"},
		{[]string{"iam.projects=aws-emulator"}, "invalid --aws-route signing service or backend"},
		{[]string{"codebuild.projects=tenka", "codebuild=tenka"}, "unsupported route group owner for codebuild.projects"},
		{[]string{"codebuild.projects=aws-emulator", "codebuild=tenka", "iam=tenka"}, "delegated CodeBuild projects require delegated IAM"},
		{[]string{"codebuild.projects=aws-emulator", "codebuild=aws-emulator", "iam=aws-emulator"}, "codebuild.projects requires codebuild=tenka"},
	} {
		if _, err := NewServiceRoutes(tc.flags, ""); err == nil || err.Error() != tc.want {
			t.Errorf("routes %v: got %v, want %s", tc.flags, err, tc.want)
		}
	}
	// Echo the target from the selected owner. No other operation should
	// reach that server even though they all have the same signing service.
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Amzn-RequestId", r.Header.Get("X-Amz-Target"))
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	r := &ServiceRoutes{external: map[string]bool{buildProjectGroup: true, "iam": true, "codebuild": false},
		emulator: &localEmulator{host: server.Listener.Addr().String(), transport: server.Client().Transport.(*http.Transport)}}
	defer r.Close()
	sig := sdkSignature{service: "codebuild", region: "us-east-1", key: "TCSIMOPERATOR", headers: "content-type;x-amz-target"}
	ctx := context.WithValue(context.Background(), routedSignatureKey{}, sig)
	for _, tc := range []struct{ op, owner string }{
		{"CreateProject", "aws-emulator"}, {"UpdateProject", "aws-emulator"}, {"DeleteProject", "aws-emulator"},
		{"ListProjects", "aws-emulator"}, {"BatchGetProjects", "aws-emulator"},
		{"StartBuild", "tenka"}, {"StopBuild", "tenka"}, {"BatchGetBuilds", "tenka"},
		{"ListBuilds", "tenka"}, {"ListBuildsForProject", "tenka"}, {"BatchDeleteBuilds", "tenka"},
	} {
		request := httptest.NewRequestWithContext(ctx, "POST", "/", nil)
		request.Header.Set("Content-Type", "application/x-amz-json-1.1")
		target := "CodeBuild_20161006." + tc.op
		request.Header.Set("X-Amz-Target", target)
		reply := httptest.NewRecorder()
		forwarded := r.Forward(reply, request)
		if forwarded != (tc.owner == "aws-emulator") || reply.Header().Get("X-Simulator-AWS-Backend") != tc.owner ||
			forwarded && (reply.Code != http.StatusOK || reply.Header().Get("X-Amzn-RequestId") != target) {
			t.Errorf("%s: expected %s, got %s (%d)", tc.op, tc.owner, reply.Header().Get("X-Simulator-AWS-Backend"), reply.Code)
		}
	}
}

func TestCodeBuildProjectOwnerRequiresOperator(t *testing.T) {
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
