package aws

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

type childBuildKey struct{}
type childBuildScope struct {
	principal, parentARN, action string
	policy                       core.Policy
}

// BuildAuthorizer keeps IAM evaluation on the exact project ARNs resolved by
// the catalog. Only internally dispatched child calls carry this context.
func BuildAuthorizer(normal catalog.Authorizer) catalog.Authorizer {
	return func(ctx context.Context, principal, action, resource string) (string, error) {
		caller, ok := ctx.Value(childBuildKey{}).(childBuildScope)
		if !ok {
			return normal(ctx, principal, action, resource)
		}
		if principal != caller.principal || action != caller.action || resource == caller.parentARN {
			return "implicitDeny", nil
		}
		return core.Evaluate(caller.policy, action, resource), nil
	}
}

func (sdk workerSDK) childBuild(ctx context.Context, op workerRequest) (int, []byte) {
	if sdk.projects == nil || ctx.Value(childBuildKey{}) != nil {
		return denyWorkerCall()
	}
	return callBuildProject(ctx, sdk.projects, op.policy, op.Project, op.Region, op.Role, op.target, op.data)
}

func callBuildProject(ctx context.Context, handler http.Handler, policy core.Policy, parent, region, role, target string, data []byte) (int, []byte) {
	denied := []byte(`{"__type":"AccessDeniedException","message":"Local child build operation denied."}`)
	// A parent can select a project and override plaintext environment
	// variables. Never accept buildspec, source, role or runtime overrides.
	if !utf8.Valid(data) || !stsUniqueJSON(data) || parent == "" ||
		!(target == "CodeBuild_20161006.StartBuild" && iamTrustFields(data, "projectName", "environmentVariablesOverride") ||
			target == "CodeBuild_20161006.BatchGetBuilds" && iamTrustFields(data, "ids")) {
		return 403, denied
	}
	scope := childBuildScope{
		principal: strings.TrimPrefix(role, "arn:aws:iam::000000000000:role/"),
		parentARN: "arn:aws:codebuild:" + region + ":000000000000:project/" + parent,
		action:    "codebuild:" + strings.TrimPrefix(target, "CodeBuild_20161006."),
		policy:    policy,
	}
	call := context.WithValue(ctx, childBuildKey{}, scope)
	r, err := http.NewRequestWithContext(call, "POST", "http://simulator.invalid/", bytes.NewReader(data))
	if err != nil {
		return 403, denied
	}
	r.Header.Set("Content-Type", "application/x-amz-json-1.1")
	r.Header.Set("X-Amz-Target", target)
	r.Header.Set("X-Simulator-Region", region)
	r.Header.Set("X-Simulator-Principal", scope.principal)
	w := &capabilityResponse{header: make(http.Header)}
	handler.ServeHTTP(w, r)
	if w.exceeded || w.code == 0 || w.body.Len() == 0 {
		return 502, []byte(`{"__type":"InternalFailure","message":"Child build reply unavailable."}`)
	}
	if w.code == 403 {
		return 403, denied
	}
	return w.code, w.body.Bytes()
}
