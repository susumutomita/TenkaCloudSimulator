package aws

import (
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// ec2Calls is a gateway with the catalog's EC2 kinds, called as the administrator.
func ec2Calls(t *testing.T) (ok func(action string, pairs ...string) string, refused func(code, action string, pairs ...string)) {
	t.Helper()
	_, call := ec2CatalogGateway(t, `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Action":"*","Resource":"*"}]}`)
	return func(action string, pairs ...string) string {
			t.Helper()
			return call(core.Administrator, 200, action, pairs...)
		}, func(code, action string, pairs ...string) {
			t.Helper()
			if body := call(core.Administrator, 400, action, pairs...); !strings.Contains(body, "<Code>"+code+"</Code>") {
				t.Fatal(action, pairs, body)
			}
		}
}

// Every version of a prefix list keeps its own entries, and a refused change
// makes none.
func TestEC2PrefixListVersionsKeepTheirEntries(t *testing.T) {
	ok, refused := ec2Calls(t)
	list := ec2Element(t, ok("CreateManagedPrefixList", "PrefixListName", "offices", "AddressFamily", "IPv4", "MaxEntries", "2",
		"Entry.1.Cidr", "10.1.0.0/16", "Entry.1.Description", "first", "Entry.2.Cidr", "10.2.0.0/16"), "prefixListId")
	entries := func(version string) (out []string) {
		t.Helper()
		pairs := []string{"PrefixListId", list}
		if version != "" {
			pairs = append(pairs, "TargetVersion", version)
		}
		for _, part := range strings.Split(ok("GetManagedPrefixListEntries", pairs...), "<cidr>")[1:] {
			out = append(out, strings.TrimSuffix(strings.SplitN(part, "/16<", 2)[0], ".0.0"))
		}
		return out
	}
	expect := func(version, want string) {
		t.Helper()
		if got := strings.Join(entries(version), " "); got != want {
			t.Fatalf("version %q has %q, want %q", version, got, want)
		}
	}
	page := []string{"PrefixListId", list, "MaxResults", "1", "NextToken", ec2Element(t, ok("GetManagedPrefixListEntries", "PrefixListId", list, "MaxResults", "1"), "nextToken")}
	ok("GetManagedPrefixListEntries", page...)
	change := []string{"PrefixListId", list, "CurrentVersion", "1", "AddEntry.1.Cidr", "10.3.0.0/16"}
	refused("InvalidParameterValue", "ModifyManagedPrefixList", change...) // three entries of two
	refused("InvalidParameterCombination", "ModifyManagedPrefixList", append([]string{"MaxEntries", "3"}, change...)...)
	refused("InvalidParameterValue", "ModifyManagedPrefixList", "PrefixListId", list, "RemoveEntry.1.Cidr", "10.9.0.0/16")
	ok("ModifyManagedPrefixList", append(change, "RemoveEntry.1.Cidr", "10.1.0.0/16")...)
	refused("IncorrectState", "ModifyManagedPrefixList", change...)
	refused("InvalidNextToken", "GetManagedPrefixListEntries", page...) // the pages of version 1
	ok("ModifyManagedPrefixList", "PrefixListId", list, "PrefixListName", "branches")
	expect("1", "10.1 10.2")
	expect("2", "10.2 10.3")
	refused("InvalidParameterValue", "GetManagedPrefixListEntries", "PrefixListId", list, "TargetVersion", "3")
	refused("InvalidParameterValue", "RestoreManagedPrefixListVersion", "PrefixListId", list, "PreviousVersion", "2", "CurrentVersion", "2")
	ok("RestoreManagedPrefixListVersion", "PrefixListId", list, "PreviousVersion", "1", "CurrentVersion", "2")
	refused("InvalidParameterValue", "ModifyManagedPrefixList", "PrefixListId", list, "MaxEntries", "1")
	ok("RestoreManagedPrefixListVersion", "PrefixListId", list, "PreviousVersion", "1", "CurrentVersion", "3")
	expect("4", "10.1 10.2")
	expect("2", "10.2 10.3")
	ok("DeleteManagedPrefixList", "PrefixListId", list)
	refused("InvalidPrefixListID.NotFound", "DescribeManagedPrefixLists", "PrefixListId.1", list)
	refused("InvalidPrefixListId.Malformed", "DescribeManagedPrefixLists", "PrefixListId.1", "offices")
}

// A DHCP option set belongs to the VPCs that name it until they name another or
// are deleted, and cannot be deleted before.
func TestEC2DHCPOptionsStayWhileAVPCUsesThem(t *testing.T) {
	ok, refused := ec2Calls(t)
	for _, bad := range [][2]string{{"domain-name-servers", "10.0.0.2,AmazonProvidedDNS"}, {"netbios-node-type", "3"}, {"ntp-servers", "time.example.com"},
		{"ipv6-address-preferred-lease-time", "139"}, {"hostname", "x"}} {
		refused("InvalidParameterValue", "CreateDhcpOptions", "DhcpConfiguration.1.Key", bad[0], "DhcpConfiguration.1.Value.1", bad[1])
	}
	set := ec2Element(t, ok("CreateDhcpOptions", "DhcpConfiguration.1.Key", "domain-name-servers", "DhcpConfiguration.1.Value.1", "10.0.0.2, 10.0.0.3"), "dhcpOptionsId")
	vpcs := []string{}
	for _, cidr := range []string{"10.0.0.0/24", "10.0.1.0/24"} {
		vpcs = append(vpcs, ec2Element(t, ok("CreateVpc", "CidrBlock", cidr), "vpcId"))
		ok("AssociateDhcpOptions", "DhcpOptionsId", set, "VpcId", vpcs[len(vpcs)-1])
	}
	if using := ok("DescribeVpcs", "Filter.1.Name", "dhcp-options-id", "Filter.1.Value.1", set); strings.Count(using, "<vpcId>") != 2 {
		t.Fatal(using)
	}
	refused("InvalidDhcpOptionsID.NotFound", "AssociateDhcpOptions", "DhcpOptionsId", "dopt-0123456789abcdef0", "VpcId", vpcs[0])
	refused("InvalidDhcpOptionsId.Malformed", "AssociateDhcpOptions", "DhcpOptionsId", "none", "VpcId", vpcs[0])
	refused("DependencyViolation", "DeleteDhcpOptions", "DhcpOptionsId", set)
	ok("AssociateDhcpOptions", "DhcpOptionsId", "default", "VpcId", vpcs[0])
	refused("DependencyViolation", "DeleteDhcpOptions", "DhcpOptionsId", set)
	ok("DeleteVpc", "VpcId", vpcs[1])
	ok("DeleteDhcpOptions", "DhcpOptionsId", set)
}

// A CIDR reservation lies in its subnet, apart from the others of the VPC, and
// keeps the addresses of its subnet in place.
func TestEC2SubnetReservationsStayInTheirSubnet(t *testing.T) {
	ok, refused := ec2Calls(t)
	created := ok("CreateVpc", "CidrBlock", "10.0.0.0/24", "AmazonProvidedIpv6CidrBlock", "true")
	vpc, v6 := ec2Element(t, created, "vpcId"), strings.TrimSuffix(ec2Element(t, created, "ipv6CidrBlock"), "/56")
	answer := ok("CreateSubnet", "VpcId", vpc, "CidrBlock", "10.0.0.0/25", "Ipv6CidrBlock", v6+"/64")
	subnet, block := ec2Element(t, answer, "subnetId"), ec2Element(t, answer, "associationId")
	reserve := func(cidr string) []string {
		return []string{"SubnetId", subnet, "ReservationType", "prefix", "Cidr", cidr}
	}
	for _, bad := range []string{"10.0.0.128/28", "10.0.0.1/28", "2001:db9::/80", "x"} {
		refused("InvalidParameterValue", "CreateSubnetCidrReservation", reserve(bad)...)
	}
	four := ec2Element(t, ok("CreateSubnetCidrReservation", reserve("10.0.0.16/28")...), "subnetCidrReservationId")
	refused("InvalidSubnet.Conflict", "CreateSubnetCidrReservation", reserve("10.0.0.16/30")...)
	six := ec2Element(t, ok("CreateSubnetCidrReservation", reserve(v6+"/80")...), "subnetCidrReservationId")
	ipv4, ipv6, _ := strings.Cut(ok("GetSubnetCidrReservations", "SubnetId", subnet), "<subnetIpv6CidrReservationSet>")
	if strings.Contains(ipv4, six) || !strings.Contains(ipv4, four) || strings.Contains(ipv6, four) || !strings.Contains(ipv6, six) {
		t.Fatal(ipv4, ipv6)
	}
	refused("DependencyViolation", "DisassociateSubnetCidrBlock", "AssociationId", block)
	ok("DeleteSubnetCidrReservation", "SubnetCidrReservationId", six)
	ok("DisassociateSubnetCidrBlock", "AssociationId", block)
	refused("DependencyViolation", "DeleteSubnet", "SubnetId", subnet)
	ok("DeleteSubnetCidrReservation", "SubnetCidrReservationId", four)
	ok("DeleteSubnet", "SubnetId", subnet)
}
