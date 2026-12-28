package aws

import (
	"context"
	"database/sql"
	"encoding/xml"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

const ec2SecurityGroupKind = "AWS::EC2::SecurityGroup"

type ec2SecurityGroupIPv4Range struct {
	CIDR        string `xml:"cidrIp"`
	Description string `xml:"description,omitempty"`
}

type ec2SecurityGroupIPv6Range struct {
	CIDR        string `xml:"cidrIpv6"`
	Description string `xml:"description,omitempty"`
}

type ec2SecurityGroupPrefixList struct {
	ID          string `xml:"prefixListId"`
	Description string `xml:"description,omitempty"`
}

type ec2SecurityGroupPair struct {
	Account     string `xml:"userId"`
	ID          string `xml:"groupId"`
	Description string `xml:"description,omitempty"`
}

// ec2SecurityGroupSources is a list that the answer leaves out when it is nil:
// encoding/xml writes the parent of an empty list, omitempty or not.
type ec2SecurityGroupSources[T any] struct {
	Items []T `xml:"item"`
}

func (s *ec2SecurityGroupSources[T]) with(item T) *ec2SecurityGroupSources[T] {
	if s == nil {
		s = &ec2SecurityGroupSources[T]{}
	}
	s.Items = append(s.Items, item)
	return s
}

// ec2SecurityGroupPermission has no ports when its protocol has none.
type ec2SecurityGroupPermission struct {
	Protocol    string                                               `xml:"ipProtocol"`
	FromPort    *int                                                 `xml:"fromPort"`
	ToPort      *int                                                 `xml:"toPort"`
	Groups      *ec2SecurityGroupSources[ec2SecurityGroupPair]       `xml:"groups"`
	Ranges      []ec2SecurityGroupIPv4Range                          `xml:"ipRanges>item"`
	IPv6Ranges  *ec2SecurityGroupSources[ec2SecurityGroupIPv6Range]  `xml:"ipv6Ranges"`
	PrefixLists *ec2SecurityGroupSources[ec2SecurityGroupPrefixList] `xml:"prefixListIds"`
}

type ec2SecurityGroupPermissionSet struct {
	Items []ec2SecurityGroupPermission `xml:"item"`
}

type ec2SecurityGroupRead struct {
	Owner       string                         `xml:"ownerId"`
	ID          string                         `xml:"groupId"`
	Name        string                         `xml:"groupName,omitempty"`
	Description string                         `xml:"groupDescription"`
	VPC         string                         `xml:"vpcId"`
	Ingress     []ec2SecurityGroupPermission   `xml:"ipPermissions>item"`
	Egress      *ec2SecurityGroupPermissionSet `xml:"ipPermissionsEgress,omitempty"`
	Tags        []ec2Tag                       `xml:"tagSet>item,omitempty"`
	Mode        string                         `xml:"simulatorSecurityGroupMode,omitempty"`
}

type ec2SecurityGroupSet struct {
	Items []ec2SecurityGroupRead `xml:"item"`
}

// Grouped element tags in the shared legacy envelope can emit empty sibling
// collections even for nil slices. The Query operation has only this set.
type ec2DescribeSecurityGroupsResponse struct {
	XMLName   xml.Name            `xml:"DescribeSecurityGroupsResponse"`
	XMLNS     string              `xml:"xmlns,attr"`
	RequestID string              `xml:"requestId"`
	Groups    ec2SecurityGroupSet `xml:"securityGroupInfo"`
}

// encoding/xml silently replaces characters outside the XML 1.0 Char
// production. Reject these local values instead of publishing changed text.
// Tab, LF and CR are allowed; encoding/xml writes their numeric references.
func ec2SecurityGroupXMLText(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r == '\t' || r == '\n' || r == '\r' ||
			r >= 0x20 && r <= 0xd7ff || r >= 0xe000 && r <= 0xfffd || r >= 0x10000 {
			continue
		}
		return false
	}
	return true
}

// readback answers with one permission for the rules of the same protocol and
// ports, as EC2 does.
func (g ec2NativeSecurityGroup) readback() ec2SecurityGroupRead {
	out := ec2SecurityGroupRead{
		ID: g.ID, Name: g.Name, Description: g.Description, VPC: g.VPCID, Owner: "000000000000",
		Tags: ec2ReadTags(g.Tags), Mode: "detached-config-only",
	}
	var egress []ec2SecurityGroupPermission
	for i, r := range g.rules {
		permissions := &out.Ingress
		if r.Egress {
			permissions = &egress
		}
		if at := slices.IndexFunc(g.rules[:i], func(p catalog.EC2SecurityGroupRule) bool {
			return p.Egress == r.Egress && p.Protocol == r.Protocol && p.From == r.From && p.To == r.To
		}); at < 0 {
			permission := ec2SecurityGroupPermission{Protocol: r.Protocol}
			if from, to := int(r.From), int(r.To); r.Protocol == "tcp" || r.Protocol == "udp" || strings.HasPrefix(r.Protocol, "icmp") {
				permission.FromPort, permission.ToPort = &from, &to
			}
			*permissions = append(*permissions, permission)
		}
		item := &(*permissions)[len(*permissions)-1] // the rules are in the order of their ports
		switch r.SourceMember() {
		case "CidrIpv4":
			item.Ranges = append(item.Ranges, ec2SecurityGroupIPv4Range{r.Source, r.Description})
		case "CidrIpv6":
			item.IPv6Ranges = item.IPv6Ranges.with(ec2SecurityGroupIPv6Range{r.Source, r.Description})
		case "PrefixListId":
			item.PrefixLists = item.PrefixLists.with(ec2SecurityGroupPrefixList{r.Source, r.Description})
		case "ReferencedGroupInfo":
			item.Groups = item.Groups.with(ec2SecurityGroupPair{out.Owner, r.Source, r.Description})
		}
	}
	if egress != nil {
		out.Egress = &ec2SecurityGroupPermissionSet{Items: egress}
	}
	return out
}

// ec2OwnedSecurityGroup runs in the same snapshot as the typed ownership
// lookup. Only the persisted ingress is returned because the trusted provider
// can update it without rewriting the original CloudFormation template.
func ec2OwnedSecurityGroup(ctx context.Context, tx *sql.Tx, stack StackRecord, resource StackResource) (ec2SecurityGroupRead, error) {
	const vpcKind = "AWS::EC2::VPC"
	var out ec2SecurityGroupRead
	g, err := networkRead(ctx, tx, stack.Region, resource.PhysicalID)
	if err != nil || g.Kind != ec2SecurityGroupKind || g.StackID != stack.ID ||
		g.VPCID != stringValue(resource.Properties["VpcId"]) ||
		g.Description != stringValue(resource.Properties["GroupDescription"]) || len(g.Description) == 0 || len(g.Description) > 255 {
		return out, fmt.Errorf("security group identity")
	}
	if _, err := networkParent(ctx, tx, g, g.VPCID, vpcKind); err != nil {
		return out, fmt.Errorf("security group VPC identity")
	}
	var owner string
	err = tx.QueryRowContext(ctx, `SELECT stack_id FROM aws_cfn_ownership WHERE namespace=? AND kind=? AND physical_id=?`,
		stackResourceNamespace(stack.Region, vpcKind), vpcKind, g.VPCID).Scan(&owner)
	if err != nil || owner != stack.ID {
		return out, fmt.Errorf("security group VPC ownership")
	}
	declarations := 0
	for _, member := range stack.Resources {
		if member.Type == vpcKind && member.PhysicalID == g.VPCID {
			declarations++
		}
	}
	if declarations != 1 || len(g.Ingress) > 60 || len(g.Tags) > 50 {
		return out, fmt.Errorf("security group bounds or parent declaration")
	}
	if !ec2SecurityGroupXMLText(g.ID) || !ec2SecurityGroupXMLText(g.VPCID) || !ec2SecurityGroupXMLText(g.Description) {
		return out, fmt.Errorf("security group data cannot be represented in XML")
	}
	for k, v := range g.Tags {
		if !ec2SecurityGroupXMLText(k) || !ec2SecurityGroupXMLText(v) {
			return out, fmt.Errorf("security group tags cannot be represented in XML")
		}
	}
	out = ec2SecurityGroupRead{
		Owner: "000000000000", ID: g.ID, VPC: g.VPCID, Description: g.Description, Tags: ec2ReadTags(g.Tags),
	}
	for _, rule := range g.Ingress {
		prefix, err := netip.ParsePrefix(rule.CIDR)
		cidr := err == nil && prefix.Addr().Is4() && prefix.Masked().String() == rule.CIDR && rule.Group == ""
		if !cidr && (rule.CIDR != "" || !elbGroupPattern.MatchString(rule.Group)) || !ec2SecurityGroupXMLText(rule.Description) ||
			rule.Protocol != "tcp" || rule.FromPort < 1 || rule.ToPort < rule.FromPort || rule.ToPort > 65535 {
			return ec2SecurityGroupRead{}, fmt.Errorf("invalid saved security group ingress")
		}
		permission := ec2SecurityGroupPermission{Protocol: rule.Protocol, FromPort: &rule.FromPort, ToPort: &rule.ToPort}
		if cidr {
			permission.Ranges = []ec2SecurityGroupIPv4Range{{rule.CIDR, rule.Description}}
		} else {
			permission.Groups = permission.Groups.with(ec2SecurityGroupPair{out.Owner, rule.Group, rule.Description})
		}
		out.Ingress = append(out.Ingress, permission)
	}
	return out, nil
}
