package aws

import (
	"slices"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// An added block counts for the subnets, the routes, the listings and the
// deletion of its VPC, as the block that the VPC was created with does.
func TestEC2AddedCIDRBlocksServeSubnetsAndRoutes(t *testing.T) {
	_, call := ec2CatalogGateway(t, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"ec2:AssociateVpcCidrBlock","Resource":"arn:aws:ec2:us-east-1:000000000000:vpc/vpc-other"}]}`)
	const admin = core.Administrator
	refused := func(code, action string, pairs ...string) {
		t.Helper()
		if body := call(admin, 400, action, pairs...); !strings.Contains(body, "<Code>"+code+"</Code>") {
			t.Fatal(action, pairs, body)
		}
	}
	contains := func(body string, texts ...string) {
		t.Helper()
		for _, text := range texts {
			if !strings.Contains(body, text) {
				t.Fatalf("%s is missing in %s", text, body)
			}
		}
	}
	created := call(admin, 200, "CreateVpc", "CidrBlock", "10.70.0.0/24", "AmazonProvidedIpv6CidrBlock", "true")
	vpc, first, v6 := ec2Element(t, created, "vpcId"), ec2Element(t, created, "associationId"), ec2Element(t, created, "ipv6CidrBlock")
	call(admin, 200, "CreateVpc", "CidrBlock", "10.71.0.0/24")
	table := ec2Element(t, call(admin, 200, "CreateRouteTable", "VpcId", vpc), "routeTableId")

	call("builder", 403, "AssociateVpcCidrBlock", "VpcId", vpc, "CidrBlock", "10.70.1.0/24")
	call(admin, 412, "CreateSubnet", "VpcId", vpc, "CidrBlock", "10.70.0.0/25", "DryRun", "true")
	refused("InvalidSubnet.Range", "CreateSubnet", "VpcId", vpc, "CidrBlock", "10.70.1.0/25")
	block := ec2Element(t, call(admin, 200, "AssociateVpcCidrBlock", "VpcId", vpc, "CidrBlock", "10.70.1.0/24"), "associationId")
	for _, bad := range []string{"10.70.1.128/25", "192.168.0.0/24", "172.31.0.0/24", "10.0.0.0/8"} {
		refused("InvalidVpc.Range", "AssociateVpcCidrBlock", "VpcId", vpc, "CidrBlock", bad)
	}
	refused("ResourceLimitExceeded", "AssociateVpcCidrBlock", "VpcId", vpc, "AmazonProvidedIpv6CidrBlock", "true")

	// A table that is created now has the routes to both, and a repeated request
	// answers the same table after its tags changed. So does one for a network ACL.
	for _, one := range [][2]string{{"RouteTable", "routeTableId"}, {"NetworkAcl", "networkAclId"}} {
		request := []string{"VpcId", vpc, "ClientToken", "again", "TagSpecification.1.ResourceType", map[string]string{"RouteTable": "route-table", "NetworkAcl": "network-acl"}[one[0]],
			"TagSpecification.1.Tag.1.Key", "a", "TagSpecification.1.Tag.1.Value", "1"}
		id := ec2Element(t, call(admin, 200, "Create"+one[0], request...), one[1])
		call(admin, 200, "CreateTags", "ResourceId.1", id, "Tag.1.Key", "a", "Tag.1.Value", "2")
		again := call(admin, 200, "Create"+one[0], request...)
		contains(again, id, "<value>2</value>")
		if one[0] == "RouteTable" {
			contains(again, "10.70.0.0/24", "10.70.1.0/24", "<destinationIpv6CidrBlock>"+v6)
		}
		call(admin, 200, "Delete"+one[0], strings.ToUpper(one[1][:1])+one[1][1:], id)
	}

	inside := strings.Replace(v6, "::/56", "::/64", 1)
	answer := call(admin, 200, "CreateSubnet", "VpcId", vpc, "CidrBlock", "10.70.1.0/25", "Ipv6CidrBlock", inside)
	subnet, assigned := ec2Element(t, answer, "subnetId"), ec2Element(t, answer, "associationId")
	other := ec2Element(t, call(admin, 200, "CreateSubnet", "VpcId", vpc, "CidrBlock", "10.70.0.0/25"), "subnetId")
	refused("InvalidSubnet.Conflict", "AssociateSubnetCidrBlock", "SubnetId", other, "Ipv6CidrBlock", inside)
	refused("InvalidSubnet.Range", "AssociateSubnetCidrBlock", "SubnetId", other, "Ipv6CidrBlock", "2001:db9::/64")

	contains(call(admin, 200, "DescribeVpcs", "Filter.1.Name", "cidr-block-association.cidr-block", "Filter.1.Value.1", "10.70.1.*"), vpc, block, v6)
	contains(call(admin, 200, "DescribeSubnets", "SubnetId.1", subnet), inside, "<availabilityZoneId>use1-az1<")
	contains(call(admin, 200, "DescribeSubnets", "SubnetId.1", other), "<ipv6CidrBlockAssociationSet></ipv6CidrBlockAssociationSet>")
	if page := call(admin, 200, "DescribeSubnets", "Filter.1.Name", "vpc-id", "Filter.1.Value.1", "vpc-other"); strings.Contains(page, "<item>") {
		t.Fatal(page)
	}
	refused("InvalidVpcID.NotFound", "DescribeVpcs", "VpcId.1", "vpc-0123456789abcdef0")
	contains(call(admin, 200, "DescribeRouteTables", "RouteTableId.1", table), "10.70.0.0/24", "10.70.1.0/24", "<destinationIpv6CidrBlock>"+v6)
	refused("InvalidParameterValue", "DeleteRoute", "RouteTableId", table, "DestinationCidrBlock", "10.70.1.0/24")

	refused("DependencyViolation", "DisassociateVpcCidrBlock", "AssociationId", block)
	refused("OperationNotPermitted", "DisassociateVpcCidrBlock", "AssociationId", first)
	call(admin, 200, "DisassociateSubnetCidrBlock", "AssociationId", assigned)
	call(admin, 200, "AssociateSubnetCidrBlock", "SubnetId", other, "Ipv6CidrBlock", inside)
	call(admin, 200, "DeleteSubnet", "SubnetId", subnet)
	call(admin, 200, "DeleteSubnet", "SubnetId", other)
	call(admin, 200, "DisassociateVpcCidrBlock", "AssociationId", block)
	call(admin, 200, "DeleteRouteTable", "RouteTableId", table)
	call(admin, 200, "DeleteVpc", "VpcId", vpc)
	refused("InvalidVpcCidrBlockAssociationID.NotFound", "DisassociateVpcCidrBlock", "AssociationId", block)
}

// The offline repair reads a state file that only an older version has opened,
// which has none of the tables that later versions add.
func TestEC2NativeMainRepairReadsAStateOfAnOlderVersion(t *testing.T) {
	f, custom := legacyMainRepairFixture(t)
	db := f.store.Database()
	for _, table := range []string{"aws_ec2_gateway_routes", "aws_ec2_route_propagation", "aws_ec2_edge_associations", "aws_ec2_cidr_blocks"} {
		if _, err := db.Exec("DROP TABLE " + table); err != nil {
			t.Fatal(err)
		}
	}
	plan, err := PlanEC2NativeMainRouteRepair(t.Context(), db, repairRegion, repairVPC)
	if err != nil || plan.Status != "ready" || !slices.Equal(plan.CustomRouteTableIDs, []string{custom.ID}) {
		t.Fatal(plan, err)
	}
	allow := func() error { return nil }
	if done, err := ApplyEC2NativeMainRouteRepair(t.Context(), db, repairRegion, repairVPC, strings.Repeat("d", 64), allow, allow); err != nil || done.Status != "applied" {
		t.Fatal(done, err)
	}
}
