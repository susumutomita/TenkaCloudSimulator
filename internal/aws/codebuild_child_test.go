package aws

import (
	"context"
	"net/http"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func TestBuildAuthorizerUsesOnlyParentRole(t *testing.T) {
	policy, err := core.ParsePolicy([]byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["codebuild:StartBuild","codebuild:BatchGetBuilds"],"Resource":"arn:aws:codebuild:us-east-1:000000000000:project/worker-*"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	regular := 0
	authorize := BuildAuthorizer(func(context.Context, string, string, string) (string, error) {
		regular++
		return "allowed", nil
	})
	executions := 0
	const arn = "arn:aws:codebuild:us-east-1:000000000000:project/"
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		executions++
		if r.Header.Get("X-Simulator-Principal") != "team" || r.Header.Get("X-Simulator-Region") != "us-east-1" || r.Header.Get("Authorization") != "" {
			t.Fatal("wrong child caller")
		}
		for _, tc := range []struct{ principal, action, resource, want string }{
			{"team", "codebuild:StartBuild", arn + "worker-child", "allowed"},
			{"team", "codebuild:StartBuild", arn + "other", "implicitDeny"},
			{"team", "codebuild:StartBuild", arn + "worker-parent", "implicitDeny"},
			{"team", "codebuild:BatchGetBuilds", arn + "worker-child", "implicitDeny"},
			{core.Administrator, "codebuild:StartBuild", arn + "worker-child", "implicitDeny"},
		} {
			if got, err := authorize(r.Context(), tc.principal, tc.action, tc.resource); err != nil || got != tc.want {
				t.Fatalf("unexpected child decision %q: %v", got, err)
			}
		}
		w.WriteHeader(403)
		_, _ = w.Write([]byte("internal detail"))
	})
	for _, input := range []string{
		`{"projectName":"worker-child"}`,
		`{"projectName":"worker-child","sourceLocationOverride":"x"}`,
		`{"projectName":"worker-child","serviceRoleOverride":"team"}`,
		`{"projectName":"worker-child","buildspecOverride":"x"}`,
		`{"projectName":"worker-child","ProjectName":"worker-parent"}`,
		`{"projectName":"worker-child","projectName":"worker-parent"}`,
	} {
		status, data := callBuildProject(context.Background(), handler, policy, "worker-parent", "us-east-1",
			"arn:aws:iam::000000000000:role/team", "CodeBuild_20161006.StartBuild", []byte(input))
		if status != 403 || string(data) == "internal detail" {
			t.Fatal("unexpected dispatch result")
		}
	}
	if executions != 1 || regular != 0 {
		t.Fatal("unapproved dispatch or ambient authority")
	}
	_, _ = authorize(context.Background(), "any", "codebuild:StartBuild", "any")
	if regular != 1 {
		t.Fatal("ordinary user did not use its original IAM check")
	}
}

func TestBuildObjectScope(t *testing.T) {
	for _, path := range []string{"test-bucket/a.zip", "test-bucket/artifacts/a_1-b/result.json"} {
		if !buildObjectPath(path) {
			t.Fatalf("bad object path %q", path)
		}
	}
	for _, path := range []string{"test-bucket", "bad_bucket/a", "test-bucket/a//b", "test-bucket/a/../b", "test-bucket/a/./b", "test-bucket/a?b", "test-bucket/%20", "test-bucket/", "test-bucket/a\nb"} {
		if buildObjectPath(path) {
			t.Fatalf("admitted unsupported object path %q", path)
		}
	}
	routes := &ServiceRoutes{}
	for _, tc := range []struct{ target, frame string }{
		{"S3.PutObject", "test-bucket/key\napplication/json\n{}"},
		{"S3.PutObject", "test-bucket/key\ntext/html\nbody"},
		{"S3.HeadObject", "test-bucket/key\n"},
		{"S3.HeadObject", "test-bucket/key\nbody"},
		{"S3.GetObject", "test-bucket/key\n"},
		{"S3.GetObject", "test-bucket/key\nbody"},
		{"S3.GetObject", "test-bucket/key"},
		{"S3.DeleteObject", "test-bucket/key\n"},
	} {
		if status, _ := routes.buildObject(context.Background(), "us-east-1", core.Policy{}, tc.target, []byte(tc.frame)); status != 403 {
			t.Fatalf("unexpected %s decision %d", tc.target, status)
		}
	}
}
