package aws

import (
	"strings"
	"testing"
)

// An interface takes only free addresses of its subnet, and keeps its subnet,
// security group, IPv6 block and internet gateway in place. An Elastic IP address
// is mapped to one private address at a time and outlives the interface.
func TestEC2AddressesBelongToTheirInterface(t *testing.T) {
	ok, refused := ec2Calls(t)
	created := ok("CreateVpc", "CidrBlock", "10.0.0.0/24", "AmazonProvidedIpv6CidrBlock", "true")
	vpc, v6 := ec2Element(t, created, "vpcId"), strings.TrimSuffix(ec2Element(t, created, "ipv6CidrBlock"), "/56")
	answer := ok("CreateSubnet", "VpcId", vpc, "CidrBlock", "10.0.0.0/28", "Ipv6CidrBlock", v6+"/64")
	subnet, block := ec2Element(t, answer, "subnetId"), ec2Element(t, answer, "associationId")
	group := ec2Element(t, ok("CreateSecurityGroup", "VpcId", vpc, "GroupName", "web", "GroupDescription", "web"), "groupId")
	ok("CreateSubnetCidrReservation", "SubnetId", subnet, "ReservationType", "explicit", "Cidr", "10.0.0.4/30")
	in := func(pairs ...string) []string {
		return append([]string{"SubnetId", subnet, "SecurityGroupId.1", group}, pairs...)
	}

	refused("MissingParameter", "CreateNetworkInterface", "SubnetId", subnet)
	refused("InvalidGroup.NotFound", "CreateNetworkInterface", "SubnetId", subnet, "SecurityGroupId.1", "sg-0123456789abcdef0")
	for _, bad := range []string{"10.0.0.3", "10.0.0.15", "10.0.0.16", "x"} {
		refused("InvalidParameterValue", "CreateNetworkInterface", in("PrivateIpAddress", bad)...)
	}
	// Each address belongs to the blocks of its own family.
	refused("InvalidParameterValue", "CreateNetworkInterface", in("PrivateIpAddress", v6+"5")...)
	refused("InvalidParameterValue", "CreateNetworkInterface", in("Ipv6Addresses.1.Ipv6Address", "10.0.0.5")...)
	named := ok("CreateNetworkInterface", in("PrivateIpAddress", "10.0.0.5", "Ipv6AddressCount", "1")...)
	if address := ec2Element(t, named, "ipv6Address"); !strings.HasPrefix(address, strings.TrimSuffix(v6, ":")) {
		t.Fatal(address, v6)
	}
	refused("InvalidIPAddress.InUse", "CreateNetworkInterface", in("PrivateIpAddress", "10.0.0.5")...)
	refused("InsufficientFreeAddressesInSubnet", "CreateNetworkInterface", in("SecondaryPrivateIpAddressCount", "7")...)
	chosen := ok("CreateNetworkInterface", in("SecondaryPrivateIpAddressCount", "1")...)
	if !strings.Contains(chosen, "10.0.0.8<") || !strings.Contains(chosen, "10.0.0.9<") { // outside the reservation
		t.Fatal(chosen)
	}
	first, second := ec2Element(t, named, "networkInterfaceId"), ec2Element(t, chosen, "networkInterfaceId")

	allocate := func() (id, address string) {
		out := ok("AllocateAddress", "Domain", "vpc")
		return ec2Element(t, out, "allocationId"), ec2Element(t, out, "publicIp")
	}
	a, addressA := allocate()
	b, addressB := allocate()
	refused("Gateway.NotAttached", "AssociateAddress", "AllocationId", a, "NetworkInterfaceId", first)
	gateway := ec2Element(t, ok("CreateInternetGateway"), "internetGatewayId")
	ok("AttachInternetGateway", "InternetGatewayId", gateway, "VpcId", vpc)
	association := ec2Element(t, ok("AssociateAddress", "AllocationId", a, "NetworkInterfaceId", first), "associationId")
	if again := ec2Element(t, ok("AssociateAddress", "AllocationId", a, "NetworkInterfaceId", first, "AllowReassociation", "false"), "associationId"); again != association {
		t.Fatal(again, association)
	}
	refused("Resource.AlreadyAssociated", "AssociateAddress", "AllocationId", a, "NetworkInterfaceId", second, "AllowReassociation", "false")
	refused("InvalidParameterValue", "AssociateAddress", "AllocationId", b, "NetworkInterfaceId", second, "PrivateIpAddress", "10.0.0.5")
	has := func(address, networkInterface string) {
		t.Helper()
		out := ok("DescribeNetworkInterfaces", "Filter.1.Name", "association.public-ip", "Filter.1.Value.1", address)
		if strings.Contains(out, "<networkInterfaceId>") != (networkInterface != "") || !strings.Contains(out, networkInterface) {
			t.Fatal(address, networkInterface, out)
		}
	}
	has(addressA, first)
	ok("AssociateAddress", "AllocationId", b, "NetworkInterfaceId", first) // takes the place of a
	has(addressB, first)
	has(addressA, "")
	refused("InvalidAssociationID.NotFound", "DisassociateAddress", "AssociationId", association)
	refused("InvalidIPAddress.InUse", "ReleaseAddress", "AllocationId", b)

	refused("DependencyViolation", "DetachInternetGateway", "InternetGatewayId", gateway, "VpcId", vpc)
	refused("DependencyViolation", "DisassociateSubnetCidrBlock", "AssociationId", block)
	refused("DependencyViolation", "DeleteSubnet", "SubnetId", subnet)
	refused("DependencyViolation", "DeleteSecurityGroup", "GroupId", group)
	refused("InvalidParameterCombination", "ModifyNetworkInterfaceAttribute", "NetworkInterfaceId", first, "Description.Value", "x", "SourceDestCheck.Value", "false")
	ok("ModifyNetworkInterfaceAttribute", "NetworkInterfaceId", first, "SourceDestCheck.Value", "false")
	if out := ok("DescribeNetworkInterfaceAttribute", "NetworkInterfaceId", first, "Attribute", "sourceDestCheck"); !strings.Contains(out, "<value>false</value>") {
		t.Fatal(out)
	}
	ok("DeleteNetworkInterface", "NetworkInterfaceId", first)
	ok("DetachInternetGateway", "InternetGatewayId", gateway, "VpcId", vpc)
	ok("DisassociateSubnetCidrBlock", "AssociationId", block)
	ok("ReleaseAddress", "AllocationId", b)
	refused("InvalidAllocationID.NotFound", "DescribeAddresses", "AllocationId.1", b)
	refused("InvalidAddress.NotFound", "DescribeAddresses", "PublicIp.1", addressB)
	ok("DeleteNetworkInterface", "NetworkInterfaceId", second)
	ok("DeleteSecurityGroup", "GroupId", group)
}
