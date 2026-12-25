package catalog

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/netip"
	"slices"
)

// The CIDR blocks that AssociateVpcCidrBlock and AssociateSubnetCidrBlock add to
// native VPCs and subnets. The native store owns the VPCs, the subnets and their
// first IPv4 block; it reads these rows for its answers and forgets them with
// their VPC or subnet.
const ec2CIDRSchema = `CREATE TABLE IF NOT EXISTS aws_ec2_cidr_blocks(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 region TEXT NOT NULL, id TEXT NOT NULL, vpc TEXT NOT NULL, subnet TEXT NOT NULL, block TEXT NOT NULL,
 UNIQUE(region, id), UNIQUE(region, vpc, subnet, block));`

const (
	// https://docs.aws.amazon.com/vpc/latest/userguide/amazon-vpc-limits.html
	ec2VPCBlockLimit = 5
	ec2Associated    = "associated"
	ec2Disassociated = "disassociated"
)

var (
	ec2RFC1918 = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("172.16.0.0/12"), netip.MustParsePrefix("192.168.0.0/16")}
	// ec2ServiceRange and the RFC 1918 ranges can be added only beside a block of
	// the same range.
	ec2ServiceRange = netip.MustParsePrefix("198.19.0.0/16")
	// ec2NoVPCRanges are in no VPC: link-local, "this network", loopback and
	// multicast addresses, and the range that AWS keeps in 172.16.0.0/12.
	ec2NoVPCRanges = []netip.Prefix{netip.MustParsePrefix("169.254.0.0/16"), netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("224.0.0.0/4"), netip.MustParsePrefix("172.31.0.0/16")}
	ec2LowTen, ec2LowTens = netip.MustParsePrefix("10.0.0.0/16"), netip.MustParsePrefix("10.0.0.0/15")
	// ec2IPv6Pool is the documentation prefix, so a block of it is never routed.
	ec2IPv6Pool = netip.MustParsePrefix("2001:db8::/32")
)

var vpcCIDROps = []Op{
	{Name: "AssociateVpcCidrBlock", Kind: Native, Handle: (*request).ec2AssociateVPCBlock},
	{Name: "DisassociateVpcCidrBlock", Kind: Native, Handle: (*request).ec2DisassociateBlock},
	{Name: "AssociateSubnetCidrBlock", Kind: Native, Handle: (*request).ec2AssociateSubnetBlock},
	{Name: "DisassociateSubnetCidrBlock", Kind: Native, Handle: (*request).ec2DisassociateBlock},
}

var vpcCIDRBounds = []string{
	"AssociateVpcCidrBlock adds up to 4 IPv4 blocks to a VPC that EC2 created, by the rules of the VPC user guide, and one IPv6 /56 block. The IPv6 block comes from the documentation prefix 2001:db8::/32, so it is never routed; IPAM pools and address pools of your own are refused. A change is complete when it is answered: the state is associated or disassociated at once.",
	"AssociateSubnetCidrBlock gives a subnet one IPv6 block of the VPC, from /44 to /64 in steps of 4. These blocks are configuration: no instance gets an IPv6 address.",
}

// EC2CIDRBlock is one added block. Subnet is empty for a block of the VPC.
type EC2CIDRBlock struct {
	ID, VPC, Subnet string
	Block           netip.Prefix
}

// EC2CIDRBlocks lists the added blocks of a Region in the order they were added.
func EC2CIDRBlocks(db querier, region string) ([]EC2CIDRBlock, error) {
	if missing, err := ec2TableMissing(db, "aws_ec2_cidr_blocks"); missing || err != nil {
		return nil, err
	}
	return ec2CIDRBlocksWhere(db, "region=?", region)
}

func ec2CIDRBlocksWhere(db querier, where string, args ...any) ([]EC2CIDRBlock, error) {
	rows, err := db.Query("SELECT id, vpc, subnet, block FROM aws_ec2_cidr_blocks WHERE "+where+" ORDER BY seq", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EC2CIDRBlock
	for rows.Next() {
		var b EC2CIDRBlock
		var text string
		if err := rows.Scan(&b.ID, &b.VPC, &b.Subnet, &text); err != nil {
			return nil, err
		}
		if b.Block, err = netip.ParsePrefix(text); err != nil {
			return nil, errors.New("a stored CIDR block is damaged")
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// EC2VPCBlocks is every IPv4 block of a VPC, the block it was created with first.
func EC2VPCBlocks(db querier, region, vpc string, first netip.Prefix) ([]netip.Prefix, error) {
	added, err := ec2CIDRBlocksWhere(db, "region=? AND vpc=? AND subnet=''", region, vpc)
	blocks := []netip.Prefix{first}
	for _, b := range added {
		if b.Block.Addr().Is4() {
			blocks = append(blocks, b.Block)
		}
	}
	return blocks, err
}

// EC2VPCHasIPv6 reports whether a VPC has an IPv6 block.
func EC2VPCHasIPv6(db querier, region, vpc string) (bool, error) {
	blocks, err := EC2VPCIPv6Blocks(db, region, vpc)
	return len(blocks) > 0, err
}

// EC2VPCIPv6Blocks is every IPv6 block of a VPC.
func EC2VPCIPv6Blocks(db querier, region, vpc string) ([]netip.Prefix, error) {
	if missing, err := ec2TableMissing(db, "aws_ec2_cidr_blocks"); missing || err != nil {
		return nil, err
	}
	added, err := ec2CIDRBlocksWhere(db, "region=? AND vpc=? AND subnet=''", region, vpc)
	var blocks []netip.Prefix
	for _, b := range added {
		if b.Block.Addr().Is6() {
			blocks = append(blocks, b.Block)
		}
	}
	return blocks, err
}

// ForgetEC2Settings removes what the catalog keeps of a VPC or subnet that is
// deleted: its added blocks, its DHCP options, its peering connections and its
// flow logs.
func ForgetEC2Settings(tx *sql.Tx, region, resource string) error {
	if err := forgetFlowLogs(tx, region, resource); err != nil {
		return err
	}
	if err := forgetPeerings(tx, region, resource); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM aws_ec2_cidr_blocks WHERE region=? AND (vpc=? OR subnet=?)", region, resource, resource); err != nil {
		return err
	}
	_, err := tx.Exec("DELETE FROM aws_ec2_vpc_dhcp_options WHERE region=? AND vpc=?", region, resource)
	return err
}

// EC2PrimaryCIDRAssociation is the association ID of the block a VPC was created
// with. It is computed, so VPCs of earlier versions have one too.
func EC2PrimaryCIDRAssociation(region, vpc string) string {
	sum := sha256.Sum256([]byte("tenkacloud/ec2/vpc-cidr/v1\x00" + region + "\x00" + vpc))
	return "vpc-cidr-assoc-" + hex.EncodeToString(sum[:])[:17]
}

// AssociateEC2IPv6 gives a VPC its Amazon-provided block.
func AssociateEC2IPv6(tx *sql.Tx, region, vpc string) (EC2CIDRBlock, error) {
	added, err := EC2CIDRBlocks(tx, region)
	if err != nil {
		return EC2CIDRBlock{}, err
	}
	if slices.ContainsFunc(added, func(b EC2CIDRBlock) bool { return b.VPC == vpc && b.Subnet == "" && b.Block.Addr().Is6() }) {
		return EC2CIDRBlock{}, &fault{kind: "limit", message: "The VPC already has an Amazon-provided IPv6 CIDR block of this network border group."}
	}
	address := ec2IPv6Pool.Addr().As16()
	for range 16 { // a repetition among 2^24 blocks is rare
		_, _ = rand.Read(address[4:7])
		block := netip.PrefixFrom(netip.AddrFrom16(address), 56)
		if !slices.ContainsFunc(added, func(b EC2CIDRBlock) bool { return b.Block == block }) {
			return putEC2CIDRBlock(tx, region, EC2CIDRBlock{VPC: vpc, Block: block})
		}
	}
	return EC2CIDRBlock{}, errors.New("no free IPv6 block was found")
}

func putEC2CIDRBlock(tx *sql.Tx, region string, b EC2CIDRBlock) (EC2CIDRBlock, error) {
	kind := "vpc"
	if b.Subnet != "" {
		kind = "subnet"
	}
	b.ID = newID("hex:17:"+kind+"-cidr-assoc-", "")
	return b, exactlyOne(tx.Exec("INSERT INTO aws_ec2_cidr_blocks(region, id, vpc, subnet, block) VALUES(?,?,?,?,?)", region, b.ID, b.VPC, b.Subnet, b.Block.String()))
}

// AssociateEC2SubnetIPv6 gives a subnet of a VPC its IPv6 block.
func AssociateEC2SubnetIPv6(tx *sql.Tx, region, vpc, subnet, text string) (EC2CIDRBlock, error) {
	block, err := netip.ParsePrefix(text)
	if err != nil || !block.Addr().Is6() || block.Addr().Is4In6() || block.Bits() < 44 || block.Bits() > 64 || block.Bits()%4 != 0 {
		return EC2CIDRBlock{}, ec2Refusal("InvalidSubnet.Range", "Ipv6CidrBlock must be an IPv6 range from /44 to /64 in steps of 4.")
	}
	block = block.Masked()
	added, err := EC2CIDRBlocks(tx, region)
	if err != nil {
		return EC2CIDRBlock{}, err
	}
	inside := false
	for _, b := range added {
		if b.VPC != vpc {
			continue
		}
		switch {
		case b.Subnet == "":
			inside = inside || b.Block.Bits() <= block.Bits() && b.Block.Contains(block.Addr())
		case b.Subnet == subnet:
			return EC2CIDRBlock{}, &fault{kind: "limit", message: "A subnet has only one IPv6 CIDR block."}
		case b.Block.Overlaps(block):
			return EC2CIDRBlock{}, ec2Refusal("InvalidSubnet.Conflict", "The CIDR '%s' conflicts with another subnet.", block)
		}
	}
	if !inside {
		return EC2CIDRBlock{}, ec2Refusal("InvalidSubnet.Range", "The CIDR '%s' is not inside an IPv6 CIDR block of the VPC.", block)
	}
	return putEC2CIDRBlock(tx, region, EC2CIDRBlock{VPC: vpc, Subnet: subnet, Block: block})
}

// ec2BlockAdmitted checks a new IPv4 block against the blocks of the VPC.
// https://docs.aws.amazon.com/vpc/latest/userguide/vpc-cidr-blocks.html
func ec2BlockAdmitted(block netip.Prefix, blocks []netip.Prefix) error {
	refused := func(why string) error { return ec2Refusal("InvalidVpc.Range", "The CIDR '%s' %s.", block, why) }
	if block.Bits() < 16 || block.Bits() > 28 {
		return refused("is invalid. Use a netmask from /16 to /28")
	}
	if slices.ContainsFunc(blocks, block.Overlaps) {
		return refused("overlaps a CIDR block of the VPC")
	}
	if slices.ContainsFunc(ec2NoVPCRanges, block.Overlaps) {
		return refused("is in a range that no VPC can use")
	}
	for _, own := range append(slices.Clone(ec2RFC1918), ec2ServiceRange) {
		if own.Overlaps(block) && !slices.ContainsFunc(blocks, own.Overlaps) {
			return refused("is restricted. Use a CIDR block from the same private address range as the VPC, or a publicly routable one")
		}
	}
	if ec2LowTen.Overlaps(block) && slices.ContainsFunc(blocks, ec2LowTens.Overlaps) {
		return refused("is restricted, because the VPC has a CIDR block in 10.0.0.0/15")
	}
	return nil
}

func (q *request) ec2AssociateVPCBlock() (map[string]any, error) {
	id := dataText(q.input["VpcId"])
	if err := q.authorizeAction("ec2:"+q.op.Name, q.ec2ARNs("vpc/" + id)[0]); err != nil {
		return nil, err
	}
	if err := refuseMembers(q.input, "UnsupportedOperation", "the simulator has no IPAM pool and no IPv6 address pool of yours.",
		"Ipv4IpamPoolId", "Ipv4NetmaskLength", "Ipv6IpamPoolId", "Ipv6NetmaskLength", "Ipv6Pool", "Ipv6CidrBlock"); err != nil {
		return nil, err
	}
	provided, _ := q.input["AmazonProvidedIpv6CidrBlock"].(bool)
	text, given := q.input["CidrBlock"]
	if provided == given {
		return nil, ec2Refusal("InvalidParameterCombination", "Send either CidrBlock or AmazonProvidedIpv6CidrBlock=true.")
	}
	if group, sent := q.input["Ipv6CidrBlockNetworkBorderGroup"]; sent && (!provided || group != q.region) {
		return nil, invalid("Ipv6CidrBlockNetworkBorderGroup needs AmazonProvidedIpv6CidrBlock=true, and the only group is %s.", q.region)
	}
	var out map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		vpc, err := ec2Native(tx, q.region, "VPC", id, "InvalidVpcID.NotFound")
		if err != nil {
			return err
		}
		var added EC2CIDRBlock
		if provided {
			added, err = AssociateEC2IPv6(tx, q.region, id)
		} else {
			added, err = q.ec2AddIPv4(tx, id, vpc.Blocks, text)
		}
		if err == nil {
			out = q.ec2Answer(ec2BlockAnswer(q.region, added, ec2Associated))
		}
		return err
	})
	return out, err
}

func (q *request) ec2AddIPv4(tx *sql.Tx, vpc string, blocks []netip.Prefix, text any) (EC2CIDRBlock, error) {
	block, err := netip.ParsePrefix(dataText(text))
	if err != nil || !block.Addr().Is4() {
		return EC2CIDRBlock{}, invalid("CidrBlock must be an IPv4 CIDR block.")
	}
	block = block.Masked()
	if len(blocks) >= ec2VPCBlockLimit {
		return EC2CIDRBlock{}, &fault{kind: "limit", message: "A VPC has at most 5 IPv4 CIDR blocks."}
	}
	if err := ec2BlockAdmitted(block, blocks); err != nil {
		return EC2CIDRBlock{}, err
	}
	routes, err := ec2RouteDestinations(tx, q.region, vpc)
	if err != nil {
		return EC2CIDRBlock{}, err
	}
	for _, destination := range routes {
		if destination.Bits() > 0 && block.Bits() <= destination.Bits() && block.Overlaps(destination) {
			return EC2CIDRBlock{}, ec2Refusal("InvalidVpc.Range", "The CIDR '%s' is the same as or larger than the destination %s of a route of the VPC.", block, destination)
		}
	}
	peers, err := activePeers(tx, q.region, vpc)
	if err != nil {
		return EC2CIDRBlock{}, err
	}
	for _, id := range peers {
		if peer, _, err := cwanReadEC2(tx, q.region, id); err != nil {
			return EC2CIDRBlock{}, err
		} else if slices.ContainsFunc(peer.Blocks, block.Overlaps) {
			return EC2CIDRBlock{}, ec2Refusal("InvalidVpc.Range", "The CIDR '%s' overlaps a CIDR block of the peer VPC %s.", block, id)
		}
	}
	neighbors, err := directConnectNeighbors(tx, q.region, vpc)
	if err != nil {
		return EC2CIDRBlock{}, err
	}
	if overlap, err := directConnectOverlap(tx, []netip.Prefix{block}, neighbors); err != nil {
		return EC2CIDRBlock{}, err
	} else if overlap != "" {
		return EC2CIDRBlock{}, ec2Refusal("InvalidVpc.Range", "The CIDR '%s' is restricted by the Direct Connect gateway of the VPC: %s.", block, overlap)
	}
	return putEC2CIDRBlock(tx, q.region, EC2CIDRBlock{VPC: vpc, Block: block})
}

// ec2RouteDestinations is the IPv4 destination of every route that the route
// tables of a VPC keep, beside their local routes.
func ec2RouteDestinations(tx *sql.Tx, region, vpc string) ([]netip.Prefix, error) {
	var texts []string
	gateways, err := EC2GatewayRoutes(tx, region)
	if err != nil {
		return nil, err
	}
	for _, route := range gateways {
		if route.VPC == vpc {
			texts = append(texts, route.Destination)
		}
	}
	routes, err := ec2NativeRows(tx, region, "Route")
	if err != nil {
		return nil, err
	}
	for _, route := range routes {
		if route.VPCID == vpc {
			texts = append(texts, route.CIDR)
		}
	}
	return ec2Prefixes(texts)
}

func ec2Prefixes(texts []string) ([]netip.Prefix, error) {
	out := make([]netip.Prefix, len(texts))
	for i, text := range texts {
		var err error
		if out[i], err = netip.ParsePrefix(text); err != nil {
			return nil, errors.New("a stored EC2 network resource is damaged")
		}
	}
	return out, nil
}

// ec2NativeRows reads every VPC, subnet or route of the native store by its ID.
func ec2NativeRows(db querier, region, kind string) (map[string]cwanEC2, error) {
	rows, err := db.Query("SELECT id, document FROM aws_ec2_network_resources WHERE region=? AND kind=?", region, "AWS::EC2::"+kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]cwanEC2{}
	for rows.Next() {
		var id, document string
		var r cwanEC2
		if err := rows.Scan(&id, &document); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(document), &r); err != nil {
			return nil, errors.New("a stored EC2 network resource is damaged")
		}
		out[id] = r
	}
	return out, rows.Err()
}

func (q *request) ec2AssociateSubnetBlock() (map[string]any, error) {
	id := dataText(q.input["SubnetId"])
	if err := q.authorizeAction("ec2:"+q.op.Name, q.ec2ARNs("subnet/" + id)[0]); err != nil {
		return nil, err
	}
	if err := refuseMembers(q.input, "UnsupportedOperation", "the simulator has no IPAM pool.", "Ipv6IpamPoolId", "Ipv6NetmaskLength"); err != nil {
		return nil, err
	}
	var out map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		subnet, err := ec2Native(tx, q.region, "Subnet", id, "InvalidSubnetID.NotFound")
		if err != nil {
			return err
		}
		added, err := AssociateEC2SubnetIPv6(tx, q.region, subnet.VPCID, id, dataText(q.input["Ipv6CidrBlock"]))
		if err == nil {
			out = q.ec2Answer(ec2BlockAnswer(q.region, added, ec2Associated))
		}
		return err
	})
	return out, err
}

// ec2DisassociateBlock removes a block that no subnet uses. The request names
// only the association, so the resource of the authorization is the VPC or the
// subnet that has it.
func (q *request) ec2DisassociateBlock() (map[string]any, error) {
	id, subnets := dataText(q.input["AssociationId"]), q.op.Name == "DisassociateSubnetCidrBlock"
	kind, missing := "vpc", "InvalidVpcCidrBlockAssociationID.NotFound"
	if subnets {
		kind, missing = "subnet", "InvalidSubnetCidrBlockAssociationID.NotFound"
	}
	find := func(db querier) (EC2CIDRBlock, []EC2CIDRBlock, error) {
		added, err := EC2CIDRBlocks(db, q.region)
		i := slices.IndexFunc(added, func(b EC2CIDRBlock) bool { return b.ID == id && (b.Subnet != "") == subnets })
		if err != nil || i < 0 {
			return EC2CIDRBlock{}, added, err
		}
		return added[i], added, nil
	}
	known, _, err := find(q.e.store.db)
	if err != nil {
		return nil, err
	}
	owner := "*"
	if known.ID != "" {
		owner = known.VPC
		if subnets {
			owner = known.Subnet
		}
	}
	if err := q.authorizeAction("ec2:"+q.op.Name, q.ec2ARNs(kind + "/" + owner)[0]); err != nil {
		return nil, err
	}
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		block, added, err := find(tx)
		if err != nil {
			return err
		}
		if block != known || block.ID == "" {
			if vpcs, err := ec2NativeRows(tx, q.region, "VPC"); err != nil {
				return err
			} else if !subnets {
				for vpc := range vpcs {
					if EC2PrimaryCIDRAssociation(q.region, vpc) == id {
						return ec2Refusal("OperationNotPermitted", "The association %s is the CIDR block that the VPC was created with. It cannot be disassociated.", clip(id))
					}
				}
			}
			return ec2Refusal(missing, "The CIDR block association %s does not exist.", clip(id))
		}
		if subnets {
			if err = EC2SubnetUnreserved(tx, q.region, block.Subnet, block.Block); err == nil {
				err = ec2AddressesUnused(tx, q.region, block.Subnet, block.Block)
			}
		} else {
			err = ec2BlockUnused(tx, q.region, block, added)
		}
		if err != nil {
			return err
		}
		out = q.ec2Answer(ec2BlockAnswer(q.region, block, ec2Disassociated))
		return exactlyOne(tx.Exec("DELETE FROM aws_ec2_cidr_blocks WHERE region=? AND id=?", q.region, id))
	})
	return out, err
}

// ec2BlockUnused refuses to remove a block of a VPC that a subnet lies in.
func ec2BlockUnused(tx *sql.Tx, region string, block EC2CIDRBlock, added []EC2CIDRBlock) error {
	inUse := func(subnet string) error {
		return ec2Refusal("DependencyViolation", "The CIDR block %s is in use by the subnet %s.", block.Block, subnet)
	}
	for _, b := range added {
		if b.VPC == block.VPC && b.Subnet != "" && b.Block.Overlaps(block.Block) {
			return inUse(b.Subnet)
		}
	}
	subnets, err := ec2NativeRows(tx, region, "Subnet")
	if err != nil {
		return err
	}
	for id, subnet := range subnets {
		if own, err := netip.ParsePrefix(subnet.CIDR); subnet.VPCID == block.VPC && err != nil {
			return errors.New("a stored EC2 network resource is damaged")
		} else if subnet.VPCID == block.VPC && own.Overlaps(block.Block) {
			return inUse(id)
		}
	}
	return nil
}

// ec2BlockAnswer is the answer of a change of one block.
func ec2BlockAnswer(region string, b EC2CIDRBlock, state string) map[string]any {
	saved := map[string]any{"AssociationId": b.ID, "CidrBlock": b.Block.String(), "CidrBlockState": map[string]any{"State": state}}
	if b.Block.Addr().Is4() {
		return map[string]any{"VpcId": b.VPC, "CidrBlockAssociation": saved}
	}
	saved = map[string]any{"AssociationId": b.ID, "Ipv6CidrBlock": b.Block.String(), "Ipv6CidrBlockState": map[string]any{"State": state},
		"Ipv6AddressAttribute": "public", "IpSource": "amazon"}
	if b.Subnet != "" {
		return map[string]any{"SubnetId": b.Subnet, "Ipv6CidrBlockAssociation": saved}
	}
	saved["NetworkBorderGroup"], saved["Ipv6Pool"] = region, "Amazon"
	return map[string]any{"VpcId": b.VPC, "Ipv6CidrBlockAssociation": saved}
}
