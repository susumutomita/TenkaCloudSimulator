package catalog

import (
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"unicode/utf8"
)

// Elastic network interfaces: addresses and security groups in a subnet that EC2
// created. An interface is a record. No instance can have it, because the
// instances of the simulator run in networks that a CloudFormation stack owns.
// https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/using-eni.html
const (
	eniKind = "networkInterface"
	// eniAddressLimit bounds the IPv4 and the IPv6 addresses of one interface;
	// AWS has a limit for each instance type.
	eniAddressLimit = 50
)

var eniResources = []*Resource{{
	Kind: eniKind, Shape: "NetworkInterface", ID: "hex:17:eni-", IDMember: "NetworkInterfaceId",
	ARN: "arn:{partition}:ec2:{region}:{account}:network-interface/{id}", Missing: "InvalidNetworkInterfaceID.NotFound",
	Limit: 1000, LimitCode: "NetworkInterfaceLimitExceeded", TagOnCreate: "CreateTags",
	Generate: map[string]any{"OwnerId": "$account", "InterfaceType": "interface", "RequesterManaged": false, "SourceDestCheck": true,
		"Status": "available", "Description": "", "Ipv6Native": false},
}}

var eniOps = []Op{
	{Name: "CreateNetworkInterface", Kind: Create, Resource: eniKind, AuthorizeEach: (*request).eniARNs,
		Accept: []string{"Groups", "PrivateIpAddress", "PrivateIpAddresses", "SecondaryPrivateIpAddressCount", "Ipv6Addresses", "Ipv6AddressCount"},
		Check: func(input map[string]any) error {
			if err := ec2Accepts(input, "CreateNetworkInterface", "SubnetId", "Description", "Groups", "PrivateIpAddress", "PrivateIpAddresses",
				"SecondaryPrivateIpAddressCount", "Ipv6Addresses", "Ipv6AddressCount", "ClientToken", "TagSpecifications"); err != nil {
				return err
			}
			return eniDescription(input["Description"])
		},
		Record: func(q *request, tx *sql.Tx, r *row) error {
			want, err := eniWanted(q.input)
			if err != nil {
				return err
			}
			return q.eniPlace(tx, r, crStrings(q.input["Groups"]), want)
		}},
	{Name: "DescribeNetworkInterfaces", Kind: List, Resource: eniKind, ListRequiresWildcard: true, Names: "NetworkInterfaceIds", Described: true,
		Handle: (*request).eniDescribe, Filters: map[string]string{
			"association.allocation-id": "Association.AllocationId", "association.association-id": "Association.AssociationId",
			"association.ip-owner-id": "Association.IpOwnerId", "association.public-ip": "Association.PublicIp",
			"addresses.association.owner-id": "PrivateIpAddresses[].Association.IpOwnerId", "addresses.association.public-ip": "PrivateIpAddresses[].Association.PublicIp",
			"addresses.primary": "PrivateIpAddresses[].Primary", "addresses.private-ip-address": "PrivateIpAddresses[].PrivateIpAddress",
			"private-ip-address": "PrivateIpAddresses[].PrivateIpAddress", "ipv6-addresses.ipv6-address": "Ipv6Addresses[].Ipv6Address",
			"availability-zone": "AvailabilityZone", "description": "Description", "group-id": "Groups[].GroupId", "interface-type": "InterfaceType",
			"mac-address": "MacAddress", "network-interface-id": "NetworkInterfaceId", "owner-id": "OwnerId", "requester-managed": "RequesterManaged",
			"source-dest-check": "SourceDestCheck", "status": "Status", "subnet-id": "SubnetId", "vpc-id": "VpcId"}},
	{Name: "DescribeNetworkInterfaceAttribute", Kind: Native, Handle: (*request).eniAttribute},
	{Name: "ModifyNetworkInterfaceAttribute", Kind: Update, Resource: eniKind, Lookup: "NetworkInterfaceId", By: "id", AuthorizeEach: (*request).eniARNs,
		Accept: []string{"Description", "SourceDestCheck", "Groups"}, Check: eniChange, Record: eniModify,
		Hide:   []string{"AssociatePublicIpAddress", "AssociatedSubnetIds", "ConnectionTrackingSpecification", "EnaSrdSpecification", "EnablePrimaryIpv6"},
		Answer: func(*request, row) map[string]any { return map[string]any{} }},
	{Name: "DeleteNetworkInterface", Kind: Delete, Resource: eniKind, Lookup: "NetworkInterfaceId", By: "id", Record: eniDelete},
}

var eniBounds = []string{
	"An elastic network interface keeps addresses, security groups and a MAC address in a subnet that EC2 created. It is a record: no instance can have one, so its status stays available and AttachNetworkInterface answers UnsupportedOperation, and no packet reaches its addresses. CreateNetworkInterface takes the lowest free IPv4 address outside the CIDR reservations and random IPv6 addresses, or the addresses of the request; an address that another interface or an EFS mount target of the subnet has answers InvalidIPAddress.InUse. It needs security groups, because a simulator VPC has no default one. Prefixes, connection tracking and other interface types are refused. A Region has at most 1,000 interfaces and an interface 50 addresses of each family, limits of the simulator.",
}

// ec2Accepts refuses the members of a request that the simulator does not act on.
func ec2Accepts(input map[string]any, operation string, members ...string) error {
	for _, member := range slices.Sorted(maps.Keys(input)) {
		if !slices.Contains(members, member) {
			return &fault{kind: "unsupported", message: member + " of " + operation + " is not supported by the simulator."}
		}
	}
	return nil
}

func eniDescription(value any) error {
	if text := dataText(value); utf8.RuneCountInString(text) > 255 || !xmlCharacters(text) {
		return invalid("A description has at most 255 characters.")
	}
	return nil
}

// eniARNs are the resources that the service authorization reference lists for
// CreateNetworkInterface and ModifyNetworkInterfaceAttribute.
func (q *request) eniARNs() []string {
	id := dataText(q.input["NetworkInterfaceId"])
	if id == "" {
		id = "*"
	}
	arns := append(q.ec2KindARNs("network-interface", id), q.ec2KindARNs("security-group", crStrings(q.input["Groups"])...)...)
	if subnet := dataText(q.input["SubnetId"]); subnet != "" {
		arns = append(arns, q.ec2KindARNs("subnet", subnet)...)
	}
	return arns
}

// eniAddresses are the addresses that a request asks for: given ones, and how
// many more to choose. The first IPv4 address is the primary one, and is chosen
// when it is "".
type eniAddresses struct {
	ipv4, ipv6         []string
	moreIPv4, moreIPv6 int64
}

func eniWanted(input map[string]any) (eniAddresses, error) {
	primary, want := dataText(input["PrivateIpAddress"]), eniAddresses{}
	for _, item := range erList(input["PrivateIpAddresses"]) {
		address := dataText(item["PrivateIpAddress"])
		if item["Primary"] != true {
			want.ipv4 = append(want.ipv4, address)
		} else if primary != "" {
			return want, ec2Refusal("InvalidParameterCombination", "Only one private IP address can be designated as primary.")
		} else {
			primary = address
		}
	}
	for _, item := range erList(input["Ipv6Addresses"]) {
		want.ipv6 = append(want.ipv6, dataText(item["Ipv6Address"]))
	}
	want.moreIPv4, _ = int64Of(input["SecondaryPrivateIpAddressCount"])
	want.moreIPv6, _ = int64Of(input["Ipv6AddressCount"])
	if want.moreIPv4 != 0 && len(want.ipv4) > 0 || want.moreIPv6 != 0 && len(want.ipv6) > 0 {
		return want, ec2Refusal("InvalidParameterCombination", "Send either the addresses or a count of addresses to choose, not both.")
	}
	want.ipv4 = append([]string{primary}, want.ipv4...)
	if want.moreIPv4 < 0 || want.moreIPv6 < 0 {
		return want, invalid("A count of addresses cannot be negative.")
	}
	if int64(len(want.ipv4))+want.moreIPv4 > eniAddressLimit || int64(len(want.ipv6))+want.moreIPv6 > eniAddressLimit {
		return want, &fault{kind: "limit", code: "PrivateIpAddressLimitExceeded", message: fmt.Sprintf("The simulator gives a network interface at most %d addresses of each family.", eniAddressLimit)}
	}
	return want, nil
}

// eniPlace completes a new interface: its subnet and security groups exist in one
// VPC that EC2 created, and its addresses are free.
func (q *request) eniPlace(tx *sql.Tx, r *row, groups []string, want eniAddresses) error {
	id := dataText(r.Document["SubnetId"])
	subnet, err := ec2Native(tx, q.region, "Subnet", id, "InvalidSubnetID.NotFound")
	if err != nil {
		return err
	}
	blocks, err := ec2SubnetBlocks(tx, q.region, id, subnet.CIDR)
	if err != nil {
		return err
	}
	used, err := ec2SubnetAddresses(tx, q.region, id)
	if err != nil {
		return err
	}
	reserved, err := subnetReservations(tx, q.region, id)
	if err != nil {
		return err
	}
	pool := addressPool{blocks: blocks, used: used}
	for _, reservation := range reserved {
		block, err := netip.ParsePrefix(dataText(reservation.Document["Cidr"]))
		if err != nil {
			return err
		}
		pool.reserved = append(pool.reserved, block)
	}
	ipv4, err := pool.take(blocks[:1], want.ipv4, want.moreIPv4, pool.lowestIPv4)
	if err != nil {
		return err
	}
	ipv6, err := pool.take(blocks[1:], want.ipv6, want.moreIPv6, pool.randomIPv6)
	if err != nil {
		return err
	}
	private, extended := make([]any, len(ipv4)), make([]any, len(ipv6))
	for i, address := range ipv4 {
		private[i] = map[string]any{"Primary": i == 0, "PrivateIpAddress": address}
	}
	for i, address := range ipv6 {
		extended[i] = map[string]any{"Ipv6Address": address, "IsPrimaryIpv6": false}
	}
	mac := make([]byte, 5)
	_, _ = rand.Read(mac)
	maps.Copy(r.Document, map[string]any{"VpcId": subnet.VPCID, "AvailabilityZone": subnet.AvailabilityZone, "PrivateIpAddress": ipv4[0],
		"PrivateIpAddresses": private, "Ipv6Addresses": extended,
		// 02 is the prefix of locally administered addresses, so it is no vendor's.
		"MacAddress": strings.ReplaceAll(fmt.Sprintf("02 % x", mac), " ", ":")})
	return q.eniSecure(tx, r, groups)
}

// eniSecure gives an interface its security groups. Neither they nor the subnet
// can be deleted before the interface.
func (q *request) eniSecure(tx *sql.Tx, r *row, groups []string) error {
	network, err := q.ec2Network()
	if err != nil {
		return err
	}
	if len(groups) == 0 {
		return ec2Refusal("MissingParameter", "The request must contain the parameter SecurityGroupId; a simulator VPC has no default security group.")
	}
	if len(groups) > 5 {
		return &fault{kind: "limit", code: "SecurityGroupsPerInterfaceLimitExceeded", message: "A network interface has at most 5 security groups."}
	}
	subnet := dataText(r.Document["SubnetId"])
	placement, err := network.Place(q.ctx, tx, q.region, dataText(r.Document["VpcId"]), []string{subnet}, groups)
	if err != nil {
		return ec2Problem(err)
	}
	wire := []any{}
	for _, group := range groups {
		wire = append(wire, map[string]any{"GroupId": group, "GroupName": placement.Groups[group]})
	}
	r.Document["Groups"] = wire
	return ec2Problem(network.Refer(q.ctx, tx, r.ARN, q.region, nil, append([]string{subnet}, groups...)))
}

// addressPool chooses addresses of one subnet.
type addressPool struct {
	blocks, reserved []netip.Prefix
	used             map[netip.Addr]bool
	next             netip.Addr // the first IPv4 address that lowestIPv4 has not seen
}

// take gives the wanted addresses, choosing where one is "", and more chosen ones.
// The blocks are those of one address family.
func (p *addressPool) take(blocks []netip.Prefix, wanted []string, more int64, choose func() (netip.Addr, bool)) ([]string, error) {
	// The given addresses come first, so that no choice takes one of them.
	given := make([]netip.Addr, len(wanted)+int(more))
	for i, text := range wanted {
		if text == "" {
			continue
		}
		address, err := netip.ParseAddr(text)
		if err != nil || address.Is4In6() || address.Zone() != "" {
			return nil, ec2Refusal("InvalidParameterValue", "%s is not an IP address.", clip(text))
		}
		if !slices.ContainsFunc(blocks, func(b netip.Prefix) bool { return b.Contains(address) && !ec2KeepsAddress(b, address) }) {
			return nil, invalid("The address %s is not an assignable address of the subnet.", address)
		}
		if p.used[address] {
			return nil, ec2Refusal("InvalidIPAddress.InUse", "The specified address %s is already in use.", address)
		}
		p.used[address], given[i] = true, address
	}
	out := make([]string, len(given))
	for i, address := range given {
		if !address.IsValid() {
			var free bool
			if address, free = choose(); !free {
				return nil, ec2Refusal("InsufficientFreeAddressesInSubnet", "The subnet does not contain enough free addresses to fulfill your request.")
			}
			p.used[address] = true
		}
		out[i] = address.String()
	}
	return out, nil
}

func (p *addressPool) free(block netip.Prefix, address netip.Addr) bool {
	return !p.used[address] && !ec2KeepsAddress(block, address) && !slices.ContainsFunc(p.reserved, func(r netip.Prefix) bool { return r.Contains(address) })
}

// lowestIPv4 goes on after the address that it gave before, and past a
// reservation at once: a subnet has up to 65,536 addresses.
func (p *addressPool) lowestIPv4() (netip.Addr, bool) {
	block := p.blocks[0]
	if !p.next.IsValid() {
		p.next = block.Addr()
	}
	for block.Contains(p.next) {
		address := p.next
		p.next = address.Next()
		if p.free(block, address) {
			return address, true
		}
		for _, reserved := range p.reserved {
			if reserved.Contains(address) {
				raw := reserved.Masked().Addr().As4()
				binary.BigEndian.PutUint32(raw[:], binary.BigEndian.Uint32(raw[:])|(1<<(32-reserved.Bits())-1))
				p.next = netip.AddrFrom4(raw).Next()
				break
			}
		}
	}
	return netip.Addr{}, false
}

func (p *addressPool) randomIPv6() (netip.Addr, bool) {
	for _, block := range p.blocks[1:] {
		for range 64 { // a repetition is rare, unless a reservation takes nearly all
			raw := block.Addr().As16()
			_, _ = rand.Read(raw[8:]) // the block of a subnet is /64 or larger
			if address := netip.AddrFrom16(raw); p.free(block, address) {
				return address, true
			}
		}
	}
	return netip.Addr{}, false
}

// ec2KeepsAddress reports the addresses that AWS keeps in every block of a
// subnet: the first four and the last one.
// https://docs.aws.amazon.com/vpc/latest/userguide/subnet-sizing.html
func ec2KeepsAddress(block netip.Prefix, address netip.Addr) bool {
	first := block.Masked().Addr()
	for range 4 {
		if address == first {
			return true
		}
		first = first.Next()
	}
	return !block.Contains(address.Next())
}

// ec2SubnetBlocks is the IPv4 block of a subnet and then its IPv6 block, if any.
func ec2SubnetBlocks(db querier, region, subnet, first string) ([]netip.Prefix, error) {
	blocks, err := ec2Prefixes([]string{first})
	if err != nil {
		return nil, err
	}
	added, err := ec2CIDRBlocksWhere(db, "region=? AND subnet=?", region, subnet)
	for _, b := range added {
		blocks = append(blocks, b.Block)
	}
	return blocks, err
}

// ec2SubnetAddresses is every address of a subnet that a network interface or an
// EFS mount target has.
func ec2SubnetAddresses(db querier, region, subnet string) (map[netip.Addr]bool, error) {
	interfaces, err := listRegion(db, ec2Model, region, eniKind)
	if err != nil {
		return nil, err
	}
	var texts []string
	for _, r := range interfaces {
		if r.Document["SubnetId"] == subnet {
			texts = append(append(texts, refValues(r.Document, "PrivateIpAddresses[].PrivateIpAddress")...), refValues(r.Document, "Ipv6Addresses[].Ipv6Address")...)
		}
	}
	if missing, err := ec2TableMissing(db, "aws_efs_mount_targets"); err != nil {
		return nil, err
	} else if !missing { // The server without Amazon EFS has no such table.
		targets, err := efsMTs(db, "region=? AND subnet=?", region, subnet)
		if err != nil {
			return nil, err
		}
		for _, m := range targets {
			texts = append(texts, m.IP)
		}
	}
	used := map[netip.Addr]bool{}
	for _, text := range texts {
		address, err := netip.ParseAddr(text)
		if err != nil {
			return nil, errors.New("a stored address of a subnet is damaged")
		}
		used[address] = true
	}
	return used, nil
}

// ec2AddressesUnused refuses to take a block from a subnet while an interface has
// an address of it.
func ec2AddressesUnused(db querier, region, subnet string, block netip.Prefix) error {
	used, err := ec2SubnetAddresses(db, region, subnet)
	for address := range used {
		if block.Contains(address) {
			return ec2Refusal("DependencyViolation", "The CIDR block %s has the address %s of a network interface.", block, address)
		}
	}
	return err
}

// ec2NamedRows authorizes a Describe operation of a kind and reads the resources
// that the request names, or all.
func (q *request) ec2NamedRows(member string) ([]row, error) {
	if err := q.authorizeAction("ec2:"+q.op.Name, "*"); err != nil {
		return nil, err
	}
	names := crStrings(q.input[q.op.Names])
	if _, paged := q.input["MaxResults"]; paged && len(names) > 0 {
		return nil, ec2Refusal("InvalidParameterCombination", "The parameter %s cannot be used with the parameter MaxResults", q.op.Names)
	}
	rows, err := listRegion(q.e.store.db, ec2Model, q.region, q.op.Resource)
	if err != nil {
		return nil, err
	}
	return ec2Named(rows, names, member, q.resource().Missing)
}

// ec2Named keeps the rows that a request names by one of their members, and
// refuses a name that no row has. Without names it keeps all.
func ec2Named(rows []row, names []string, member, missing string) ([]row, error) {
	for _, name := range names {
		if !slices.ContainsFunc(rows, func(r row) bool { return r.Document[member] == name }) {
			return nil, ec2Refusal(missing, "The %s '%s' does not exist.", member, clip(name))
		}
	}
	return slices.DeleteFunc(rows, func(r row) bool {
		return len(names) > 0 && !slices.Contains(names, dataText(r.Document[member]))
	}), nil
}

// eniDescribe lists the interfaces with their Elastic IP addresses. The address
// is the only record of an association, so the two listings cannot disagree.
func (q *request) eniDescribe() (map[string]any, error) {
	if err := q.authorizeAction("ec2:"+q.op.Name, "*"); err != nil {
		return nil, err
	}
	names := crStrings(q.input["NetworkInterfaceIds"])
	if _, paged := q.input["MaxResults"]; paged && len(names) > 0 {
		return nil, ec2Refusal("InvalidParameterCombination", "MaxResults cannot be used with network interface IDs.")
	}
	var rows, addresses []row
	err := q.readTogether(func(tx *sql.Tx) (err error) {
		if rows, err = listRegion(tx, ec2Model, q.region, eniKind); err == nil {
			addresses, err = listRegion(tx, ec2Model, q.region, elasticIPKind)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	if rows, err = ec2Named(rows, names, "NetworkInterfaceId", "InvalidNetworkInterfaceID.NotFound"); err != nil {
		return nil, err
	}
	for i := range rows {
		rows[i].Document["TagSet"] = q.renderTags("TagList", rows[i].Tags)
		for _, item := range erList(rows[i].Document["PrivateIpAddresses"]) {
			at := slices.IndexFunc(addresses, func(a row) bool {
				return a.Document["NetworkInterfaceId"] == rows[i].ID && a.Document["PrivateIpAddress"] == item["PrivateIpAddress"]
			})
			if at < 0 {
				continue
			}
			item["Association"] = map[string]any{"AllocationId": addresses[at].ID, "AssociationId": addresses[at].Document["AssociationId"],
				"PublicIp": addresses[at].Document["PublicIp"], "IpOwnerId": q.e.cfg.Account}
			if item["Primary"] == true {
				rows[i].Document["Association"] = item["Association"]
			}
		}
	}
	return q.ec2Page("NetworkInterfaces", rows)
}

func eniFind(db querier, region, id string) (row, error) {
	r, err := findBy(db, ec2Model, region, eniKind, "", id, "id")
	if errors.Is(err, sql.ErrNoRows) {
		err = ec2Refusal("InvalidNetworkInterfaceID.NotFound", "The networkInterface ID '%s' does not exist", clip(id))
	}
	return r, err
}

func (q *request) eniAttribute() (map[string]any, error) {
	if err := q.authorizeAction("ec2:"+q.op.Name, "*"); err != nil {
		return nil, err
	}
	r, err := eniFind(q.e.store.db, q.region, dataText(q.input["NetworkInterfaceId"]))
	if err != nil {
		return nil, err
	}
	out := map[string]any{"NetworkInterfaceId": r.ID}
	switch attribute := q.input["Attribute"]; attribute {
	case "description":
		out["Description"] = map[string]any{"Value": r.Document["Description"]}
	case "sourceDestCheck":
		out["SourceDestCheck"] = map[string]any{"Value": r.Document["SourceDestCheck"]}
	case "groupSet":
		out["Groups"] = r.Document["Groups"]
	case "attachment": // No interface has one.
	case nil:
		return nil, ec2Refusal("MissingParameter", "The request must contain the parameter Attribute.")
	default:
		return nil, &fault{kind: "unsupported", message: fmt.Sprintf("The attribute %v is not supported by the simulator.", attribute)}
	}
	return q.ec2Answer(out), nil
}

func eniChange(input map[string]any) error {
	if err := ec2Accepts(input, "ModifyNetworkInterfaceAttribute", "NetworkInterfaceId", "Description", "SourceDestCheck", "Groups"); err != nil {
		return err
	}
	if len(input) != 2 {
		return ec2Refusal("InvalidParameterCombination", "Specify exactly one attribute of the network interface.")
	}
	return eniDescription(lookupPath(input, "Description.Value"))
}

func eniModify(q *request, tx *sql.Tx, r *row) error {
	if err := eniOwn(*r); err != nil {
		return err
	}
	if groups, sent := q.input["Groups"]; sent {
		return q.eniSecure(tx, r, crStrings(groups))
	}
	for _, member := range []string{"Description", "SourceDestCheck"} {
		if _, sent := q.input[member]; !sent {
			continue
		}
		value := lookupPath(q.input, member+".Value")
		if value == nil {
			return ec2Refusal("MissingParameter", "The request must contain the parameter %s.Value.", member)
		}
		r.Document[member] = value
	}
	return nil
}

// eniOwn refuses a change of an interface that a service of AWS manages.
func eniOwn(r row) error {
	if r.Document["RequesterManaged"] == true {
		return ec2Refusal("OperationNotPermitted", "The network interface %s is managed by the resource that made it: %s.", r.ID, dataText(r.Document["Description"]))
	}
	return nil
}

func eniDelete(q *request, tx *sql.Tx, r *row) error {
	if err := eniOwn(*r); err != nil {
		return err
	}
	return q.eniForget(tx, *r)
}

// eniForget releases what an interface holds. Its Elastic IP addresses stay
// allocated, "to be used by another instance".
// https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/delete_eni.html
func (q *request) eniForget(tx *sql.Tx, r row) error {
	network, err := q.ec2Network()
	if err != nil {
		return err
	}
	addresses, err := elasticIPsOf(tx, r.Region, r.ID)
	if err != nil {
		return err
	}
	for _, address := range addresses {
		if err := elasticIPFree(tx, address); err != nil {
			return err
		}
	}
	return network.Refer(q.ctx, tx, r.ARN, r.Region, nil, nil)
}
