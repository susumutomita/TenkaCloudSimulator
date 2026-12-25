package aws

import (
	"cmp"
	"database/sql"
	"net/netip"
	"slices"
	"strconv"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// The CIDR blocks that a native VPC or subnet has beside its first IPv4 block.
// The catalog keeps them and serves the operations that add and remove them.

type ec2CIDRState struct {
	State string `xml:"state"`
}

type ec2IPv4BlockRead struct {
	ID    string       `xml:"associationId"`
	Block string       `xml:"cidrBlock"`
	State ec2CIDRState `xml:"cidrBlockState"`
}

type ec2IPv6BlockRead struct {
	ID        string       `xml:"associationId"`
	Block     string       `xml:"ipv6CidrBlock"`
	State     ec2CIDRState `xml:"ipv6CidrBlockState"`
	Group     string       `xml:"networkBorderGroup,omitempty"`
	Pool      string       `xml:"ipv6Pool,omitempty"`
	Attribute string       `xml:"ipv6AddressAttribute"`
	Source    string       `xml:"ipSource"`
}

type ec2IPv6BlockSet struct {
	Items []ec2IPv6BlockRead `xml:"item"`
}

var ec2BlockAssociated = ec2CIDRState{"associated"}

func ec2IPv6Block(b catalog.EC2CIDRBlock, group, pool string) ec2IPv6BlockRead {
	return ec2IPv6BlockRead{b.ID, b.Block.String(), ec2BlockAssociated, group, pool, "public", "amazon"}
}

// nativeVPCBlocks is every IPv4 block of a VPC, its first block first.
func nativeVPCBlocks(tx *sql.Tx, vpc EC2NetworkResource) ([]netip.Prefix, error) {
	first, err := netip.ParsePrefix(vpc.CIDR)
	if err != nil {
		return nil, err
	}
	return catalog.EC2VPCBlocks(tx, vpc.Region, vpc.ID, first)
}

// insideBlock reports whether a range lies in one of the blocks.
func insideBlock(blocks []netip.Prefix, inner netip.Prefix) bool {
	return slices.ContainsFunc(blocks, func(b netip.Prefix) bool { return b.Bits() <= inner.Bits() && b.Contains(inner.Addr()) })
}

// ec2CatalogRefusal is the EC2 answer to a refusal of the catalog.
func ec2CatalogRefusal(err error) error {
	if code, message, status, ok := catalog.EC2ErrorCode(err); ok {
		return &ec2Failure{code, message, status}
	}
	return err
}

// ec2VPCRecord is a VPC with the blocks that were added to it and its DHCP
// option set, if it has one.
func ec2VPCRecord(v EC2NetworkResource, managedBy string, added []catalog.EC2CIDRBlock, options string) ec2VPCRead {
	out := ec2VPCRead{ID: v.ID, Owner: "000000000000", State: "available", CIDR: v.CIDR, DHCPOptions: cmp.Or(options, "default"), Tenancy: "default",
		IPv4: []ec2IPv4BlockRead{{catalog.EC2PrimaryCIDRAssociation(v.Region, v.ID), v.CIDR, ec2BlockAssociated}},
		Tags: ec2ReadTags(v.Tags), ManagedBy: managedBy}
	for _, b := range added {
		switch {
		case b.VPC != v.ID || b.Subnet != "":
		case b.Block.Addr().Is4():
			out.IPv4 = append(out.IPv4, ec2IPv4BlockRead{b.ID, b.Block.String(), ec2BlockAssociated})
		default:
			out.IPv6 = append(out.IPv6, ec2IPv6Block(b, v.Region, "Amazon"))
		}
	}
	return out
}

func (v ec2VPCRead) listed() ec2ListRow {
	facts := map[string][]string{"cidr": {v.CIDR}, "dhcp-options-id": {v.DHCPOptions}, "is-default": {"false"}, "owner-id": {v.Owner}, "state": {v.State}, "vpc-id": {v.ID}}
	for _, b := range v.IPv4 {
		addBlockFacts(facts, "cidr-block-association.", "cidr-block", b.ID, b.Block)
	}
	for _, b := range v.IPv6 {
		addBlockFacts(facts, "ipv6-cidr-block-association.", "ipv6-cidr-block", b.ID, b.Block)
		facts["ipv6-cidr-block-association.ipv6-pool"] = append(facts["ipv6-cidr-block-association.ipv6-pool"], b.Pool)
	}
	return ec2ListRow{id: v.ID, facts: facts, tags: ec2TagMap(v.Tags)}
}

func addBlockFacts(facts map[string][]string, prefix, member, id, block string) {
	facts[prefix+"association-id"] = append(facts[prefix+"association-id"], id)
	facts[prefix+member] = append(facts[prefix+member], block)
	facts[prefix+"state"] = append(facts[prefix+"state"], ec2BlockAssociated.State)
}

func ec2TagMap(tags []ec2Tag) map[string]string {
	out := make(map[string]string, len(tags))
	for _, tag := range tags {
		out[tag.Key] = tag.Value
	}
	return out
}

// complete adds what every subnet answers beside its stored settings.
func (s ec2SubnetRead) complete(region string, added []catalog.EC2CIDRBlock) ec2SubnetRead {
	s.ARN, s.Owner = networkARN(region, "subnet", s.ID), "000000000000"
	if s.AZ != "" {
		s.ZoneID = catalog.EC2ZoneID(region, s.AZ)
	}
	for _, b := range added {
		if b.Subnet == s.ID {
			s.IPv6.Items = append(s.IPv6.Items, ec2IPv6Block(b, "", ""))
		}
	}
	return s
}

func (s ec2SubnetRead) listed() ec2ListRow {
	facts := map[string][]string{"availability-zone": {s.AZ}, "availability-zone-id": {s.ZoneID}, "cidr-block": {s.CIDR}, "default-for-az": {"false"}, "ipv6-native": {"false"},
		"map-public-ip-on-launch": {strconv.FormatBool(s.PublicIPv4 != nil && *s.PublicIPv4)}, "owner-id": {s.Owner}, "state": {s.State}, "subnet-arn": {s.ARN}, "subnet-id": {s.ID}, "vpc-id": {s.VPC}}
	for _, b := range s.IPv6.Items {
		addBlockFacts(facts, "ipv6-cidr-block-association.", "ipv6-cidr-block", b.ID, b.Block)
	}
	return ec2ListRow{id: s.ID, facts: facts, tags: ec2TagMap(s.Tags)}
}

// localBlockRoutes are the local routes that AWS adds to every route table of a
// VPC for the blocks added to it.
func localBlockRoutes(vpc string, added []catalog.EC2CIDRBlock) []ec2RouteRead {
	var routes []ec2RouteRead
	for _, b := range added {
		if b.VPC != vpc || b.Subnet != "" {
			continue
		}
		route := ec2RouteRead{Gateway: "local", Origin: "CreateRouteTable", State: "active"}
		if b.Block.Addr().Is4() {
			route.CIDR = b.Block.String()
		} else {
			route.IPv6 = b.Block.String()
		}
		routes = append(routes, route)
	}
	return routes
}
