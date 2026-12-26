package aws

import (
	"encoding/xml"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func sgRuleRequest(action, id, ipv4 string, port int) url.Values {
	return url.Values{
		"Action": {action}, "GroupId": {id},
		"IpPermissions.1.IpProtocol": {"tcp"}, "IpPermissions.1.FromPort": {fmt.Sprint(port)},
		"IpPermissions.1.ToPort": {fmt.Sprint(port)}, "IpPermissions.1.IpRanges.1.CidrIp": {ipv4},
	}
}

func createSGForRuleTest(t *testing.T, f ec2VPCFixture, vpc, name string) string {
	t.Helper()
	created := f.expect(f.call("", "us-east-1", nil, url.Values{
		"Action": {"CreateSecurityGroup"}, "VpcId": {vpc}, "GroupName": {name}, "GroupDescription": {"Detached rule fixture"},
	}), 200, "")
	var result ec2NativeSecurityGroupMutationResponse
	if err := xml.Unmarshal([]byte(created), &result); err != nil || result.GroupID == "" {
		t.Fatalf("create did not return a group: %v", err)
	}
	return result.GroupID
}

// withRules composes the catalog, which keeps the rules of the native groups.
func (f ec2VPCFixture) withRules() {
	f.t.Helper()
	f.g.Store = f.store
	ec2CatalogCaller(f.t, f.g)
}

// A refused request changes no rule, a named group or prefix list stays while a
// rule names it, and the quota counts what a prefix list can hold.
func TestEC2SecurityGroupRulesNameTheirSources(t *testing.T) {
	ok, refused := ec2Calls(t)
	vpc := ec2Element(t, ok("CreateVpc", "CidrBlock", "10.0.0.0/16"), "vpcId")
	group := func(vpc, name string) string {
		return ec2Element(t, ok("CreateSecurityGroup", "VpcId", vpc, "GroupName", name, "GroupDescription", name), "groupId")
	}
	web, db := group(vpc, "web"), group(vpc, "db")
	foreign := group(ec2Element(t, ok("CreateVpc", "CidrBlock", "10.1.0.0/16"), "vpcId"), "foreign")
	list := ec2Element(t, ok("CreateManagedPrefixList", "PrefixListName", "offices", "AddressFamily", "IPv4", "MaxEntries", "50"), "prefixListId")
	rule := func(group, protocol, from, to string, sources ...string) []string {
		pairs := []string{"GroupId", group, "IpPermissions.1.IpProtocol", protocol}
		if from != "" {
			pairs = append(pairs, "IpPermissions.1.FromPort", from, "IpPermissions.1.ToPort", to)
		}
		for i := 0; i < len(sources); i += 2 {
			pairs = append(pairs, "IpPermissions.1."+sources[i], sources[i+1])
		}
		return pairs
	}
	const in, out = "AuthorizeSecurityGroupIngress", "AuthorizeSecurityGroupEgress"
	rules := func(want int, filter ...string) string {
		t.Helper()
		answer := ok("DescribeSecurityGroupRules", append([]string{"Filter.1.Name", "group-id", "Filter.1.Value.1", db}, filter...)...)
		if got := strings.Count(answer, "<securityGroupRuleId>"); got != want {
			t.Fatalf("%d rules, want %d: %s", got, want, answer)
		}
		return answer
	}

	id := ec2Element(t, ok(in, append(rule(db, "6", "5432", "5432", "Groups.1.GroupId", web, "Groups.1.Description", "from web"),
		"TagSpecification.1.ResourceType", "security-group-rule", "TagSpecification.1.Tag.1.Key", "team", "TagSpecification.1.Tag.1.Value", "a")...), "securityGroupRuleId")
	ok(in, rule(db, "tcp", "5432", "5432", "IpRanges.1.CidrIp", "0.0.0.0/0", "Ipv6Ranges.1.CidrIpv6", "2001:DB8::/32")...)
	rules(1, "Filter.2.Name", "tag:team", "Filter.2.Value.1", "a")
	ok(in, rule(db, "icmpv6", "", "", "Groups.1.GroupId", db)...)
	ok(out, rule(db, "-1", "1", "2", "PrefixListIds.1.PrefixListId", list)...)
	answer := ok("DescribeSecurityGroups", "GroupId.1", db)
	for _, want := range []string{
		"<item><ipProtocol>tcp</ipProtocol><fromPort>5432</fromPort><toPort>5432</toPort><groups><item><userId>000000000000</userId><groupId>" + web + "</groupId><description>from web</description></item></groups>",
		"<ipv6Ranges><item><cidrIpv6>2001:db8::/32</cidrIpv6></item></ipv6Ranges>",
		"<ipPermissionsEgress><item><ipProtocol>-1</ipProtocol><ipRanges></ipRanges><prefixListIds><item><prefixListId>" + list,
	} {
		if !strings.Contains(answer, want) {
			t.Fatal(want, answer)
		}
	}

	refused("InvalidPermission.Duplicate", in, rule(db, "tcp", "5432", "5432", "IpRanges.1.CidrIp", "10.0.0.0/8", "IpRanges.2.CidrIp", "0.0.0.0/0")...)
	refused("InvalidGroup.NotFound", in, rule(db, "tcp", "1", "1", "Groups.1.GroupId", "sg-0123456789abcdef0")...)
	refused("InvalidParameter", in, rule(db, "tcp", "1", "1", "Groups.1.GroupId", foreign)...)
	refused("InvalidPrefixListID.NotFound", in, rule(db, "tcp", "1", "1", "PrefixListIds.1.PrefixListId", "pl-0123456789abcdef0")...)
	for _, bad := range [][]string{{"tcp", "", ""}, {"tcp", "2", "1"}, {"udp", "0", "65536"}, {"icmp", "-1", "0"}, {"256", "", ""}, {"tcp", "1", "1", "10.0.0.1/8"}} {
		refused("InvalidParameterValue", in, rule(db, bad[0], bad[1], bad[2], "IpRanges.1.CidrIp", append(bad, "10.0.0.0/8")[3])...)
	}
	refused("RulesPerSecurityGroupLimitExceeded", out, rule(db, "tcp", "1", "1", "PrefixListIds.1.PrefixListId", list)...)
	refused("RulesPerSecurityGroupLimitExceeded", "ModifyManagedPrefixList", "PrefixListId", list, "MaxEntries", "61")
	refused("DependencyViolation", "DeleteManagedPrefixList", "PrefixListId", list)
	refused("DependencyViolation", "DeleteSecurityGroup", "GroupId", web)
	rules(5)
	if got := ec2Element(t, ok("GetManagedPrefixListAssociations", "PrefixListId", list), "resourceId"); got != db {
		t.Fatal(got)
	}

	change := func(pairs ...string) []string {
		return append([]string{"GroupId", db, "SecurityGroupRule.1.SecurityGroupRuleId", id, "SecurityGroupRule.1.SecurityGroupRule.IpProtocol", "tcp",
			"SecurityGroupRule.1.SecurityGroupRule.FromPort", "5432", "SecurityGroupRule.1.SecurityGroupRule.ToPort", "5432"}, pairs...)
	}
	const source = "SecurityGroupRule.1.SecurityGroupRule."
	refused("InvalidPermission.Duplicate", "ModifySecurityGroupRules", change(source+"CidrIpv4", "0.0.0.0/0")...)
	refused("InvalidParameterValue", "ModifySecurityGroupRules", change(source+"CidrIpv4", "10.0.0.0/8", source+"CidrIpv6", "::/0")...)
	ok("ModifySecurityGroupRules", change(source+"CidrIpv4", "10.0.0.0/8")...)
	ok("UpdateSecurityGroupRuleDescriptionsIngress", "GroupId", db, "SecurityGroupRuleDescription.1.SecurityGroupRuleId", id, "SecurityGroupRuleDescription.1.Description", "first",
		"SecurityGroupRuleDescription.2.SecurityGroupRuleId", id, "SecurityGroupRuleDescription.2.Description", "last")
	if answer := ok("DescribeSecurityGroupRules", "SecurityGroupRuleId.1", id); !strings.Contains(answer, "<description>last</description>") {
		t.Fatal(answer)
	}
	ok("UpdateSecurityGroupRuleDescriptionsIngress", rule(db, "tcp", "5432", "5432", "IpRanges.1.CidrIp", "10.0.0.0/8", "IpRanges.1.Description", "inside")...)
	if answer := ok("DescribeSecurityGroupRules", "SecurityGroupRuleId.1", id); !strings.Contains(answer, "<cidrIpv4>10.0.0.0/8</cidrIpv4><description>inside</description>") || strings.Contains(answer, web) {
		t.Fatal(answer)
	}
	ok("DeleteSecurityGroup", "GroupId", web) // no rule names it any more

	refused("InvalidPermission.NotFound", "RevokeSecurityGroupEgress", "GroupId", db, "SecurityGroupRuleId.1", id)
	refused("InvalidPermission.NotFound", "RevokeSecurityGroupIngress", rule(db, "tcp", "5432", "5432", "IpRanges.1.CidrIp", "0.0.0.0/0", "IpRanges.2.CidrIp", "10.9.0.0/16")...)
	rules(5)
	ok("RevokeSecurityGroupIngress", "GroupId", db, "SecurityGroupRuleId.1", id)
	ok("RevokeSecurityGroupEgress", rule(db, "-1", "", "", "PrefixListIds.1.PrefixListId", list)...)
	rules(3)
	ok("DeleteManagedPrefixList", "PrefixListId", list)
	ok("DeleteSecurityGroup", "GroupId", db) // it names itself
	rules(0)
}

// A caller changes the rules of the groups that its policy names, and an earlier
// version's rules get IDs when the catalog opens the file.
func TestEC2SecurityGroupRulesAreAuthorizedAndAdopted(t *testing.T) {
	f := newEC2VPCFixture(t)
	const region, editor = "us-east-1", "sg-rule-editor"
	vpc := f.create("", url.Values{"CidrBlock": {"10.95.0.0/16"}})
	first, peer := createSGForRuleTest(t, f, vpc.ID, "first"), createSGForRuleTest(t, f, vpc.ID, "peer")
	if _, err := f.store.Database().Exec(`CREATE TABLE aws_ec2_native_security_group_rules(region TEXT, group_id TEXT, egress INTEGER, from_port INTEGER, to_port INTEGER, cidr TEXT);
		INSERT INTO aws_ec2_native_security_group_rules VALUES('us-east-1','` + first + `',0,443,443,'10.95.0.0/24'),('us-east-1','` + first + `',1,53,53,'10.95.0.0/24')`); err != nil {
		t.Fatal(err)
	}
	f.withRules()
	f.withRules() // a second start finds nothing to move
	policy, err := core.ParsePolicy([]byte(fmt.Sprintf(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["ec2:AuthorizeSecurityGroupIngress","ec2:RevokeSecurityGroupIngress","ec2:ModifySecurityGroupRules"],"Resource":%q}]}`,
		networkARN(region, "security-group", first))))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.g.Identities.Set(editor, policy); err != nil {
		t.Fatal(err)
	}
	f.expect(f.call(editor, region, nil, sgRuleRequest("RevokeSecurityGroupIngress", first, "10.95.0.0/24", 443)), 200, "")
	f.expect(f.call(editor, region, nil, sgRuleRequest("AuthorizeSecurityGroupEgress", first, "10.95.0.0/24", 80)), 403, "UnauthorizedOperation")
	f.expect(f.call(editor, region, nil, sgRuleRequest("AuthorizeSecurityGroupIngress", peer, "10.95.0.0/24", 80)), 403, "UnauthorizedOperation")
	tagged := sgRuleRequest("AuthorizeSecurityGroupIngress", first, "10.95.0.0/24", 80)
	tagged.Set("TagSpecification.1.ResourceType", "security-group-rule")
	tagged.Set("TagSpecification.1.Tag.1.Key", "team")
	f.expect(f.call(editor, region, nil, tagged), 403, "UnauthorizedOperation")
	left := f.expect(f.call("", region, nil, url.Values{"Action": {"DescribeSecurityGroupRules"}}), 200, "")
	id := ec2Element(t, left, "securityGroupRuleId")
	if strings.Count(left, "<securityGroupRuleId>") != 1 || !strings.Contains(left, "<isEgress>true</isEgress>") {
		t.Fatal(left)
	}
	modify := url.Values{"Action": {"ModifySecurityGroupRules"}, "GroupId": {first}, "SecurityGroupRule.1.SecurityGroupRuleId": {id},
		"SecurityGroupRule.1.SecurityGroupRule.IpProtocol": {"-1"}, "SecurityGroupRule.1.SecurityGroupRule.CidrIpv4": {"0.0.0.0/0"}}
	f.expect(f.call(editor, region, nil, modify), 403, "UnauthorizedOperation") // it needs the rule as well
	f.expect(f.call("", region, nil, modify), 200, "")
}
