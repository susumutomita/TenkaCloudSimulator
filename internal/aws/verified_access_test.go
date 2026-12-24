package aws

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// The stored policies of a group and an endpoint decide about a request that the
// operator describes: both must allow it, and nothing else about the endpoint
// claims that it serves traffic.
func TestVerifiedAccessPoliciesDecideADescribedRequest(t *testing.T) {
	h := newELBHarness(t)
	h.gateway.Stacks = h.network.stacks
	call := ec2CatalogCaller(t, h.gateway)
	const admin = core.Administrator
	policy, err := core.ParsePolicy([]byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"ec2:CreateVerifiedAccessGroup","Resource":"arn:aws:ec2:us-east-1:000000000000:verified-access-group/*"}]}`))
	if err != nil || h.gateway.Identities.Set("builder", policy) != nil {
		t.Fatal("builder identity", err)
	}
	has := func(answer string, parts ...string) {
		t.Helper()
		for _, part := range parts {
			if !strings.Contains(answer, part) {
				t.Fatalf("no %s in %s", part, answer)
			}
		}
	}

	instance := ec2Element(t, call(admin, 200, "CreateVerifiedAccessInstance"), "verifiedAccessInstanceId")
	oidc := []string{"TrustProviderType", "user", "UserTrustProviderType", "oidc", "PolicyReferenceName", "idp", "OidcOptions.Issuer", "https://idp.example.com", "OidcOptions.AuthorizationEndpoint", "https://idp.example.com/authorize",
		"OidcOptions.TokenEndpoint", "https://idp.example.com/token", "OidcOptions.UserInfoEndpoint", "https://idp.example.com/me", "OidcOptions.ClientId", "app", "OidcOptions.Scope", "openid groups"}
	has(call(admin, 400, "CreateVerifiedAccessTrustProvider", oidc...), "<Code>MissingParameter</Code>", "ClientSecret")
	made := call(admin, 200, "CreateVerifiedAccessTrustProvider", append(oidc, "OidcOptions.ClientSecret", "synthetic-value", "ClientToken", "once")...)
	provider := ec2Element(t, made, "verifiedAccessTrustProviderId")
	attach := []string{"VerifiedAccessInstanceId", instance, "VerifiedAccessTrustProviderId", provider}
	has(call(admin, 200, "AttachVerifiedAccessTrustProvider", attach...), "<policyReferenceName>idp</policyReferenceName>", "<userTrustProviderType>oidc</userTrustProviderType>")
	has(call(admin, 200, "ModifyVerifiedAccessTrustProvider", "VerifiedAccessTrustProviderId", provider, "Description", "staff", "OidcOptions.ClientId", "app2", "OidcOptions.ClientSecret", "synthetic-value"), "<clientId>app2</clientId>", "<issuer>https://idp.example.com</issuer>")
	has(call(admin, 200, "DescribeVerifiedAccessInstances"), "<description>staff</description>")
	has(call(admin, 400, "DeleteVerifiedAccessTrustProvider", "VerifiedAccessTrustProviderId", provider), "<Code>DependencyViolation</Code>")
	var stored int
	if err := h.gateway.Store.Database().QueryRow("SELECT COUNT(*) FROM aws_catalog_resources WHERE document LIKE '%synthetic-value%' OR document LIKE '%ClientSecret%'").Scan(&stored); err != nil || stored != 0 {
		t.Fatal("the client secret is stored", stored, err)
	}

	has(call(admin, 400, "CreateVerifiedAccessGroup", "VerifiedAccessInstanceId", instance, "PolicyDocument", `permit(principal == User::"a", action, resource);`), "Statement 1 has a scope")
	has(call("builder", 403, "CreateVerifiedAccessGroup", "VerifiedAccessInstanceId", instance), "<Code>UnauthorizedOperation</Code>")
	group := ec2Element(t, call(admin, 200, "CreateVerifiedAccessGroup", "VerifiedAccessInstanceId", instance), "verifiedAccessGroupId")
	has(call(admin, 200, "GetVerifiedAccessGroupPolicy", "VerifiedAccessGroupId", group), "<policyEnabled>false</policyEnabled>")
	has(call(admin, 400, "ModifyVerifiedAccessGroupPolicy", "VerifiedAccessGroupId", group, "PolicyEnabled", "true"), "<Code>MissingParameter</Code>")

	public := elbDecode(t, h.ok("CreateLoadBalancer", "Name", "public", "Type", "network", "Subnets.member.1", h.network.a)).LoadBalancers[0].LoadBalancerArn
	front := elbDecode(t, h.ok("CreateLoadBalancer", "Name", "front", "Type", "network", "Scheme", "internal", "Subnets.member.1", h.network.a)).LoadBalancers[0].LoadBalancerArn
	create := func(balancer, protocol string) []string {
		return []string{"VerifiedAccessGroupId", group, "EndpointType", "load-balancer", "AttachmentType", "vpc", "SecurityGroupId.1", h.network.group, "EndpointDomainPrefix", "shell", "LoadBalancerOptions.LoadBalancerArn", balancer,
			"LoadBalancerOptions.Protocol", protocol, "LoadBalancerOptions.SubnetId.1", h.network.a, "LoadBalancerOptions.PortRange.1.FromPort", "22", "LoadBalancerOptions.PortRange.1.ToPort", "22"}
	}
	has(call(admin, 400, "CreateVerifiedAccessEndpoint", create(front, "https")...), "<Code>MissingParameter</Code>")
	has(call(admin, 400, "CreateVerifiedAccessEndpoint", create(public, "tcp")...), "is not an internal load balancer")
	made = call(admin, 200, "CreateVerifiedAccessEndpoint", create(front, "tcp")...)
	has(made, "<code>pending</code>", "does not serve traffic", "<endpointDomain>shell.edge-", "<verifiedAccessInstanceId>"+instance+"<")
	endpoint := ec2Element(t, made, "verifiedAccessEndpointId")

	decide := func(want, about string) *catalog.VerifiedAccessDecision {
		t.Helper()
		out, err := h.gateway.Catalog.(*catalog.Engine).EvaluateVerifiedAccess(t.Context(), catalog.VerifiedAccessRequest{Region: "us-east-1", EndpointID: endpoint, Context: json.RawMessage(about)})
		if err != nil && !strings.Contains(err.Error(), want) || err == nil && out.Decision != want {
			t.Fatalf("want %s, got %+v %v", want, out, err)
		}
		return out
	}
	const staff, guest = `{"tcp_flow":{"destination_port":22,"client_ip":"127.0.0.1"},"idp":{"groups":["ops"],"level":3}}`, `{"tcp_flow":{"destination_port":22},"idp":{"level":1}}`
	decide("DENY", staff)
	call(admin, 200, "ModifyVerifiedAccessGroupPolicy", "VerifiedAccessGroupId", group, "PolicyEnabled", "true", "PolicyDocument", "// Staff only.\npermit(principal, action, resource) when { context.idp.groups.contains(\"ops\") };\nforbid(principal, action, resource) when { context.tcp_flow.destination_port != 22 };")
	if out := decide("ALLOW", staff); out.Policies[0].Applied[0] != "statement 1" || out.Policies[1].Decision != "NOT_DEFINED" {
		t.Fatalf("%+v", out)
	}
	if out := decide("DENY", guest); len(out.Policies[0].Errors) != 1 {
		t.Fatalf("%+v", out)
	}
	call(admin, 200, "ModifyVerifiedAccessEndpointPolicy", "VerifiedAccessEndpointId", endpoint, "PolicyEnabled", "true", "PolicyDocument", "permit(principal, action, resource) when { context.idp.level > 3 };")
	decide("DENY", staff)
	decide("policy reference name", `{"tcp_flow":{},"other":{}}`)
	decide("tcp_flow is required", `{"idp":{}}`)

	h.fail("ResourceInUse", 400, "DeleteLoadBalancer", "LoadBalancerArn", front)
	has(call(admin, 400, "DeleteVerifiedAccessGroup", "VerifiedAccessGroupId", group), "<Code>DependencyViolation</Code>")
	has(call(admin, 200, "DeleteVerifiedAccessEndpoint", "VerifiedAccessEndpointId", endpoint), "<code>deleted</code>", "<deletionTime>")
	call(admin, 200, "DeleteVerifiedAccessGroup", "VerifiedAccessGroupId", group)
	has(call(admin, 400, "DeleteVerifiedAccessInstance", "VerifiedAccessInstanceId", instance), "detach them first")
	call(admin, 200, "DetachVerifiedAccessTrustProvider", attach...)
	call(admin, 200, "DeleteVerifiedAccessInstance", "VerifiedAccessInstanceId", instance)
	h.ok("DeleteLoadBalancer", "LoadBalancerArn", front)
}
