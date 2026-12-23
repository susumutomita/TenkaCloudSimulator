package aws

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// A request through an accepted interface endpoint reaches the local target
// behind the Network Load Balancer of the endpoint service, and only then.
func TestPrivateLinkEndpointReachesTheService(t *testing.T) {
	h := newELBHarness(t)
	h.gateway.Stacks = h.network.stacks
	call := ec2CatalogCaller(t, h.gateway)
	const admin = core.Administrator
	policy, err := core.ParsePolicy([]byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"ec2:CreateVpcEndpoint","Resource":["arn:aws:ec2:us-east-1:000000000000:vpc-endpoint/*","arn:aws:ec2:us-east-1:000000000000:vpc/*","arn:aws:ec2:us-east-1:000000000000:subnet/*"]}]}`))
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
	reach := func(endpoint string, status int, text string) {
		t.Helper()
		w := httptest.NewRecorder()
		h.gateway.ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1/_privatelink/us-east-1/"+endpoint+"/8443/hello?x=1", nil))
		if w.Code != status || !strings.Contains(w.Body.String()+w.Header().Get("X-Simulator-PrivateLink-Reason"), text) {
			t.Fatalf("want %d %s, got %d %s %v", status, text, w.Code, w.Body.String(), w.Header())
		}
	}

	alb := h.loadBalancer("web")
	h.ok("CreateListener", "LoadBalancerArn", alb.LoadBalancerArn, "Protocol", "HTTP", "Port", "80", "DefaultActions.member.1.Type", "fixed-response",
		"DefaultActions.member.1.FixedResponseConfig.StatusCode", "200", "DefaultActions.member.1.FixedResponseConfig.MessageBody", "behind the endpoint")
	nlb := elbDecode(t, h.ok("CreateLoadBalancer", "Name", "front", "Type", "network", "Scheme", "internal", "Subnets.member.1", h.network.a)).LoadBalancers[0].LoadBalancerArn
	group := elbDecode(t, h.ok("CreateTargetGroup", "Name", "to-web", "TargetType", "alb", "Protocol", "TCP", "Port", "80", "VpcId", h.network.vpc)).TargetGroups[0].TargetGroupArn
	h.ok("CreateListener", "LoadBalancerArn", nlb, "Protocol", "TCP", "Port", "8443", "DefaultActions.member.1.Type", "forward", "DefaultActions.member.1.TargetGroupArn", group)
	h.fail("InvalidTarget", 400, "RegisterTargets", "TargetGroupArn", group, "Targets.member.1.Id", nlb)
	h.ok("RegisterTargets", "TargetGroupArn", group, "Targets.member.1.Id", alb.LoadBalancerArn, "Targets.member.1.Port", "80")
	for i := range 5 {
		if n, err := h.gateway.RunELBHealthChecks(t.Context(), elbAt(time.Now().Add(time.Duration(i)*time.Minute)), 4); err != nil || n != 1 {
			t.Fatal("health check", n, err)
		}
	}
	has(h.ok("DescribeTargetHealth", "TargetGroupArn", group), alb.LoadBalancerArn, "<State>healthy</State>")
	h.fail("ResourceInUse", 400, "DeleteLoadBalancer", "LoadBalancerArn", alb.LoadBalancerArn)

	has(call(admin, 400, "CreateVpcEndpointServiceConfiguration", "NetworkLoadBalancerArn.1", alb.LoadBalancerArn), "is not a Network Load Balancer")
	made := call(admin, 200, "CreateVpcEndpointServiceConfiguration", "NetworkLoadBalancerArn.1", nlb)
	service, name := ec2Element(t, made, "serviceId"), ec2Element(t, made, "serviceName")
	has(made, "<acceptanceRequired>true</acceptanceRequired>", "<availabilityZoneSet><item>us-east-1a</item></availabilityZoneSet>", nlb)
	connect := []string{"VpcEndpointType", "Interface", "VpcId", h.network.vpc, "ServiceName", name, "SubnetId.1", h.network.a, "SecurityGroupId.1", h.network.group}
	has(call(admin, 400, "CreateVpcEndpoint", connect...), "<Code>InvalidServiceName</Code>")
	has(call(admin, 200, "ModifyVpcEndpointServicePermissions", "ServiceId", service, "AddAllowedPrincipals.1", "arn:aws:iam::000000000000:root"), "<principalType>Account</principalType>", "<return>true</return>")
	has(call(admin, 200, "DescribeVpcEndpointServicePermissions", "ServiceId", service), "<principal>arn:aws:iam::000000000000:root</principal>")
	has(call("builder", 403, "CreateVpcEndpoint", connect...), "<Code>UnauthorizedOperation</Code>")
	has(call(admin, 400, "CreateVpcEndpoint", append([]string{"SecurityGroupId.2", h.network.group}, connect...)...), "<Code>InvalidParameter</Code>", "twice")
	endpoint := call(admin, 200, "CreateVpcEndpoint", connect...)
	has(endpoint, "<state>pendingAcceptance</state>", "<groupName>elb-placement</groupName>")
	id := ec2Element(t, endpoint, "vpcEndpointId")
	reach(id, 503, "pendingAcceptance")

	ids := []string{"ServiceId", service, "VpcEndpointId.1", id}
	call(admin, 412, "AcceptVpcEndpointConnections", append([]string{"DryRun", "true"}, ids...)...)
	has(call(admin, 200, "AcceptVpcEndpointConnections", append([]string{"VpcEndpointId.2", "vpce-00000000000000000"}, ids...)...), "<resourceId>vpce-00000000000000000</resourceId>", "<code>InvalidVpcEndpointId.NotFound</code>")
	reach(id, 200, "behind the endpoint")
	has(call(admin, 200, "DescribeVpcEndpointConnections", "Filter.1.Name", "service-id", "Filter.1.Value.1", service), "<vpcEndpointState>available</vpcEndpointState>", "<vpcEndpointOwner>000000000000</vpcEndpointOwner>")
	has(call(admin, 200, "DescribeVpcEndpointServices", "ServiceName.1", name), "<serviceName>"+name+"</serviceName>", "<item>"+name+"</item>")
	has(call(admin, 200, "ModifyVpcEndpointServiceConfiguration", "ServiceId", service, "AcceptanceRequired", "false"), "<return>true</return>")

	has(call(admin, 400, "DeleteSubnet", "SubnetId", h.network.a), "DependencyViolation")
	has(call(admin, 400, "DeleteSecurityGroup", "GroupId", h.network.group), "DependencyViolation")
	h.fail("ResourceInUse", 400, "DeleteLoadBalancer", "LoadBalancerArn", nlb)
	has(call(admin, 200, "DeleteVpcEndpointServiceConfigurations", "ServiceId.1", service), "<code>ExistingVpcEndpointConnections</code>")
	call(admin, 200, "RejectVpcEndpointConnections", ids...)
	reach(id, 503, "rejected")
	has(call(admin, 200, "DeleteVpcEndpointServiceConfigurations", "ServiceId.1", service), "<unsuccessful></unsuccessful>")
	has(call(admin, 200, "DescribeVpcEndpointConnections"), "<vpcEndpointConnectionSet></vpcEndpointConnectionSet>")
	h.ok("DeleteLoadBalancer", "LoadBalancerArn", nlb)
	call(admin, 200, "DeleteVpcEndpoints", "VpcEndpointId.1", id)
	has(call(admin, 400, "DescribeVpcEndpoints", "VpcEndpointId.1", id), "<Code>InvalidVpcEndpointId.NotFound</Code>")
}
