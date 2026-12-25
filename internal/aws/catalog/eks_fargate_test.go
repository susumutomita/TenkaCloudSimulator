package catalog

import (
	"strings"
	"testing"
)

func TestEKSFargateProfileLifecycle(t *testing.T) {
	h, policy := newEKSPolicyHarness(t)
	h.activeCluster("c", nil)
	const path = "/clusters/c/fargate-profiles"
	input := func(name string, selectors ...any) map[string]any {
		return map[string]any{"fargateProfileName": name, "podExecutionRoleArn": "arn:aws:iam::000000000000:role/pods", "subnets": []any{"subnet-a"},
			"selectors": selectors, "tags": map[string]any{"team": "a"}}
	}
	selector := map[string]any{"namespace": "dev-*", "labels": map[string]any{"tier": "w?b"}}

	for _, denied := range []string{"eks:CreateFargateProfile arn:aws:eks:us-east-1:000000000000:cluster/c", "iam:PassRole arn:aws:iam::000000000000:role/pods"} {
		policy.set(denied, "implicitDeny")
		expect(t, h.eks("POST", path, input("one", selector)), 403, "AccessDeniedException")
	}
	policy.set("", "")
	for _, refused := range [][]any{{}, {map[string]any{"labels": map[string]any{"a": "b"}}}, {map[string]any{"namespace": "Dev"}}} {
		expect(t, h.eks("POST", path, input("one", refused...)), 400, "InvalidParameterException")
	}
	expect(t, h.eks("POST", path, input("one", selector, selector, selector, selector, selector, selector)), 400, "ResourceLimitExceededException")

	created := h.eks("POST", path, input("one", selector))
	expect(t, created, 200, "")
	profile := created.body["fargateProfile"].(map[string]any)
	if arn := str(profile["fargateProfileArn"]); profile["status"] != "CREATING" || !strings.HasPrefix(arn, "arn:aws:eks:us-east-1:000000000000:fargateprofile/c/one/") || strings.Contains(created.raw, eksReadyAt) {
		t.Fatal(created.raw)
	}
	expect(t, h.eks("POST", path, input("one", selector)), 400, "InvalidRequestException")
	expect(t, h.eks("POST", path, input("two", selector)), 200, "")
	h.now = h.now.Add(eksSettle)
	if got := eksStatus(t, h.eks("GET", path+"/one", nil), "fargateProfile"); got != "ACTIVE" {
		t.Fatal(got)
	}
	if listed := h.eks("GET", path, nil); !strings.Contains(listed.raw, `["one","two"]`) {
		t.Fatal(listed.raw)
	}

	// One profile is deleted at a time, and no other is created meanwhile.
	expect(t, h.eks("DELETE", path+"/one", nil), 200, "")
	expect(t, h.eks("DELETE", path+"/two", nil), 400, "ClientException")
	expect(t, h.eks("POST", path, input("three", selector)), 400, "InvalidRequestException")
	expect(t, h.eks("DELETE", "/clusters/c", nil), 409, "ResourceInUseException")
	h.now = h.now.Add(eksSettle)
	expect(t, h.eks("GET", path+"/one", nil), 404, "ResourceNotFoundException")
	policy.set("eks:DescribeFargateProfile arn:aws:eks:us-east-1:000000000000:fargateprofile/c/one/*", "implicitDeny")
	expect(t, h.eks("GET", path+"/one", nil), 403, "AccessDeniedException")
}
