package catalog

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strings"
)

// The two ways to read routes: SearchTransitGatewayRoutes reads one transit
// gateway route table, and ec2RoutePath follows the stored route tables from a
// subnet to an address by longest prefix match.
// https://docs.aws.amazon.com/vpc/latest/userguide/VPC_Route_Tables.html#route-tables-priority
// https://docs.aws.amazon.com/vpc/latest/tgw/how-transit-gateways-work.html#tgw-route-evaluation-overview
const (
	ec2RoutePath = "/_ec2/route"
	// ec2RouteHops bounds the VPCs of one answer, so that route tables which
	// send an address in a circle end it.
	ec2RouteHops   = 8
	ec2RouteNotice = "Computed by a rule of this simulator from the stored route tables: no packet was sent. Only the way to the destination is followed, not the way back; security groups, network ACLs and whatever answers at the address are not evaluated. A route to a firewall endpoint goes on from the subnet of the endpoint; what the rules of the firewall decide is not in this answer. Where an attachment has no subnet in the Availability Zone that an address comes from, AWS picks one of its zones at random and this rule takes its first subnet."
)

// longestPrefix is the most specific of the routes that contain an address.
func longestPrefix[T any](routes []T, prefix func(T) netip.Prefix, address netip.Addr) (best T, found bool) {
	for _, route := range routes {
		if p := prefix(route); p.Contains(address) && (!found || p.Bits() > prefix(best).Bits()) {
			best, found = route, true
		}
	}
	return best, found
}

func (r transitRoute) block() netip.Prefix { return r.prefix }

// transitRouteFilters are the filters of SearchTransitGatewayRoutes that read a
// member of the route; the route-search ones compare its block.
var transitRouteFilters = map[string]string{
	"attachment.transit-gateway-attachment-id": "TransitGatewayAttachments[].TransitGatewayAttachmentId",
	"attachment.resource-id":                   "TransitGatewayAttachments[].ResourceId",
	"attachment.resource-type":                 "TransitGatewayAttachments[].ResourceType",
	"state":                                    "State", "type": "Type",
}

// transitRouteSearches answer whether a route is selected by one value of a
// route-search filter. The value is a block, or an address for the longest
// prefix match, whose route is best.
var transitRouteSearches = map[string]func(route, value, best netip.Prefix) bool{
	"route-search.exact-match":          func(route, value, _ netip.Prefix) bool { return route == value },
	"route-search.longest-prefix-match": func(route, _, best netip.Prefix) bool { return route == best },
	"route-search.subnet-of-match": func(route, value, _ netip.Prefix) bool {
		return route.Bits() >= value.Bits() && value.Contains(route.Addr())
	},
	"route-search.supernet-of-match": func(route, value, _ netip.Prefix) bool {
		return route.Bits() <= value.Bits() && route.Contains(value.Addr())
	},
}

func searchTransitRoutes(q *request) (map[string]any, error) {
	id := dataText(q.input["TransitGatewayRouteTableId"])
	if err := q.authorize(q.ec2ARNs("transit-gateway-route-table/" + id)[0]); err != nil {
		return nil, err
	}
	filters, _ := q.input["Filters"].([]any)
	searches, plain := map[string][]netip.Prefix{}, []any{}
	for _, item := range filters {
		filter, _ := item.(map[string]any)
		name := dataText(filter["Name"])
		if transitRouteSearches[name] == nil {
			if transitRouteFilters[name] == "" {
				return nil, invalid("The filter '%s' is invalid or is not evaluated by the simulator.", clip(name))
			}
			plain = append(plain, item)
			continue
		}
		values := refValues(filter, "Values[]")
		if len(values) == 0 || len(values) > ec2FilterValueLimit {
			return nil, invalid("The filter '%s' needs 1 to %d values.", name, ec2FilterValueLimit)
		}
		for _, value := range values {
			if address, err := netip.ParseAddr(value); err == nil && address.Is4() && name == "route-search.longest-prefix-match" {
				value = address.String() + "/32"
			}
			block, err := ec2CIDR("A value of "+name, value)
			if err != nil {
				return nil, err
			}
			searches[name] = append(searches[name], block)
		}
	}
	if err := q.ec2ParseFilters(plain, transitRouteFilters); err != nil {
		return nil, err
	}
	var routes []transitRoute
	if err := q.readTogether(func(tx *sql.Tx) error {
		table, err := transitRow(tx, q.region, transitTableKind, id)
		if err == nil {
			routes, err = transitRoutes(tx, table)
		}
		return err
	}); err != nil {
		return nil, err
	}
	limit := int64(1000)
	if asked, sent := q.input["MaxResults"].(int64); sent {
		limit = min(limit, asked)
	}
	found, more := []any{}, false
	for _, route := range routes {
		selected := q.ec2Selects(row{Document: route.document})
		for name, values := range searches {
			selected = selected && slices.ContainsFunc(values, func(value netip.Prefix) bool {
				best, _ := longestPrefix(routes, transitRoute.block, value.Addr())
				return transitRouteSearches[name](route.prefix, value, best.prefix)
			})
		}
		if !selected {
			continue
		}
		if more = int64(len(found)) == limit; more {
			break
		}
		found = append(found, route.document)
	}
	enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	shown, _ := enc.project(q.b.model.shape(q.official.Output).Members["Routes"].Shape, found, 0)
	return map[string]any{"Routes": shown, "AdditionalRoutesAvailable": more}, nil
}

// EC2RouteTable is a route table of a VPC as the native EC2 store holds it.
// Target is the gateway of a route, or "local". Gateways are the internet
// gateways that use the table for the traffic they bring into the VPC.
type EC2RouteTable struct {
	ID                string
	Main              bool
	Subnets, Gateways []string
	Routes            []EC2Route
}

type EC2Route struct {
	Destination   netip.Prefix
	Target, State string
}

func (r EC2Route) block() netip.Prefix { return r.Destination }

// ec2RouteStep is one route table that decided, with the route it chose.
type ec2RouteStep struct {
	VPC            string `json:"vpc,omitempty"`
	TransitGateway string `json:"transitGateway,omitempty"`
	RouteTable     string `json:"routeTable"`
	Destination    string `json:"destinationCidrBlock"`
	Target         string `json:"target"`
	State          string `json:"state"`
}

// ec2RouteAnswer is where the stored route tables send an address. Result is
// REACHED for a subnet of the simulator, LEAVES for an internet gateway, NONE
// when no route carries it on, and UNKNOWN when a route table is not recorded.
type ec2RouteAnswer struct {
	Subnet            string         `json:"subnet"`
	Destination       string         `json:"destination"`
	Result            string         `json:"result"`
	Reason            string         `json:"reason"`
	DestinationSubnet string         `json:"destinationSubnet,omitempty"`
	Steps             []ec2RouteStep `json:"steps"`
	Notice            string         `json:"notice"`
	// consulted are the transit gateway route tables that were read, also one
	// without a route to the address, which is in no step.
	consulted []string
	// told are the other Describe operations that tell what the answer tells.
	told []string
	// firewalls are the firewall endpoints on the way, in this order.
	firewalls []nfEndpoint
	// tables are the route tables of the VPCs that were read.
	tables map[string][]EC2RouteTable
}

func (a *ec2RouteAnswer) end(result, format string, args ...any) error {
	a.Result, a.Reason = result, fmt.Sprintf(format, args...)
	return nil
}

// ec2Route answers ec2RoutePath. It tells what these operations tell, so the
// caller needs all of them, SearchTransitGatewayRoutes on each transit gateway
// route table that was read for the answer, and DescribeFirewall on each
// firewall that the way goes through.
func (q *request) ec2Route(query url.Values) (any, error) {
	for _, action := range []string{"DescribeSubnets", "DescribeRouteTables", "DescribeTransitGatewayAttachments"} {
		if err := q.authorizeAction("ec2:"+action, "*"); err != nil {
			return nil, err
		}
	}
	if q.e.cfg.EC2RouteTables == nil {
		return nil, ec2Refusal("UnsupportedOperation", "This simulator holds no VPC route tables.")
	}
	destination, err := netip.ParseAddr(query.Get("destination"))
	if err != nil || !destination.Is4() {
		return nil, invalid("destination must be an IPv4 address.")
	}
	answer := &ec2RouteAnswer{Subnet: query.Get("subnet"), Destination: destination.String(), Steps: []ec2RouteStep{}, Notice: ec2RouteNotice}
	if err := q.readTogether(func(tx *sql.Tx) error { return q.followEC2Route(tx, answer, destination) }); err != nil {
		return nil, err
	}
	for _, action := range answer.told {
		if err := q.authorizeAction("ec2:"+action, "*"); err != nil {
			return nil, err
		}
	}
	for _, table := range answer.consulted {
		if err := q.authorizeAction("ec2:SearchTransitGatewayRoutes", q.ec2ARNs("transit-gateway-route-table/" + table)[0]); err != nil {
			return nil, err
		}
	}
	for _, endpoint := range answer.firewalls {
		if err := q.authorizeAction("network-firewall:DescribeFirewall", endpoint.Firewall.ARN); err != nil {
			return nil, err
		}
	}
	return answer, nil
}

func (q *request) followEC2Route(tx *sql.Tx, answer *ec2RouteAnswer, destination netip.Addr) error {
	source, found, err := cwanReadEC2(tx, q.region, answer.Subnet)
	if err != nil {
		return err
	}
	if !found || source.Kind != "AWS::EC2::Subnet" {
		return ec2Refusal("InvalidSubnetID.NotFound", "The subnet '%s' does not exist.", clip(answer.Subnet))
	}
	return q.walkEC2Route(tx, answer, source.VPCID, answer.Subnet, source.AvailabilityZone, destination)
}

// walkEC2Route follows an address from a subnet, or from an internet gateway
// with a route table of its own, and adds its steps to the answer. zone is where
// the address is: behind a transit gateway it is the zone of the subnet where
// the address came out, not the one of the source.
func (q *request) walkEC2Route(tx *sql.Tx, answer *ec2RouteAnswer, vpc, subnet, zone string, destination netip.Addr) error {
	for range ec2RouteHops {
		table, route, found, err := q.ec2VPCRoute(tx, answer, vpc, subnet, destination)
		if err != nil {
			return err
		}
		if table == "" {
			return answer.end("UNKNOWN", "No route table is recorded for %s in %s.", subnet, vpc)
		}
		if !found {
			return answer.end("NONE", "No route of %s contains the address.", table)
		}
		answer.Steps = append(answer.Steps, ec2RouteStep{VPC: vpc, RouteTable: table, Destination: route.Destination.String(), Target: route.Target, State: route.State})
		kind, _, _ := strings.Cut(route.Target, "-")
		switch {
		case route.State != "active":
			return answer.end("NONE", "The route is %s: its target does not serve %s.", route.State, vpc)
		case route.Target == "local":
			if answer.DestinationSubnet, err = ec2SubnetWith(tx, q.region, vpc, destination); err != nil {
				return err
			}
			if answer.DestinationSubnet == "" {
				return answer.end("NONE", "No subnet of %s contains the address.", vpc)
			}
			return answer.end("REACHED", "The address is in %s.", answer.DestinationSubnet)
		case kind == "igw":
			return answer.end("LEAVES", "The route leaves through an internet gateway; nothing behind it is evaluated.")
		case kind == "vgw":
			return answer.end("NONE", "The route ends at a virtual private gateway: every VPN tunnel is DOWN, no Direct Connect circuit exists, and nothing is forwarded.")
		case kind == "vpce":
			endpoint, exists, err := nfFindEndpoint(tx, q.region, route.Target)
			if err != nil {
				return err
			}
			if !exists {
				service, err := gatewayEndpointServiceOf(tx, q.region, route.Target)
				if err != nil {
					return err
				}
				if service == "" {
					return answer.end("NONE", "%s does not exist.", route.Target)
				}
				answer.told = append(answer.told, "DescribeVpcEndpoints")
				return answer.end("LEAVES", "The route leads to %s through a gateway endpoint; nothing behind it is evaluated.", service)
			}
			answer.firewalls = append(answer.firewalls, endpoint)
			subnet, zone = endpoint.Subnet, endpoint.Zone
			continue
		case kind == "nat":
			gateway, err := q.ec2Row(tx, natGatewayKind, route.Target)
			if err != nil {
				return err
			}
			answer.told = append(answer.told, "DescribeNatGateways")
			subnet = dataText(gateway.Document["SubnetId"])
			stored, _, err := cwanReadEC2(tx, q.region, subnet)
			if err != nil {
				return err
			}
			zone = stored.AvailabilityZone
			continue
		case kind == "pcx":
			// Only the subnets of the peer VPC: "VPC peering does not support
			// transitive peering relationships".
			connection, err := q.ec2Row(tx, peeringKind, route.Target)
			if err != nil {
				return err
			}
			answer.told = append(answer.told, "DescribeVpcPeeringConnections")
			peer := peeringOther(peeringVPCs(connection), vpc)
			if answer.DestinationSubnet, err = ec2SubnetWith(tx, q.region, peer, destination); err != nil {
				return err
			}
			if answer.DestinationSubnet == "" {
				return answer.end("NONE", "No subnet of the peer VPC %s contains the address, and a peering connection leads nowhere else.", peer)
			}
			return answer.end("REACHED", "The address is in %s of the peer VPC %s.", answer.DestinationSubnet, peer)
		case kind != "tgw":
			return answer.end("UNKNOWN", "The simulator does not follow a route to %s.", route.Target)
		}

		attachment, attached, err := transitVPCAttachment(tx, q.region, route.Target, vpc)
		if err != nil {
			return err
		}
		if !attached {
			return answer.end("NONE", "%s has no attachment to %s.", vpc, route.Target)
		}
		if entry, covered, err := ec2ZoneSubnet(tx, q.region, attachment, zone); err != nil {
			return err
		} else if covered != zone {
			return answer.end("NONE", "%s has no subnet in %s, so a resource there cannot reach the transit gateway (the attachment uses %s in %s).", attachment.ID, zone, entry, covered)
		}
		tables := refValues(attachment.Document, "Association.TransitGatewayRouteTableId")
		if len(tables) == 0 {
			return answer.end("NONE", "%s is associated with no transit gateway route table.", attachment.ID)
		}
		transit, err := transitRow(tx, q.region, transitTableKind, tables[0])
		if err != nil {
			return err
		}
		answer.consulted = append(answer.consulted, transit.ID)
		routes, err := transitRoutes(tx, transit)
		if err != nil {
			return err
		}
		next, found := longestPrefix(routes, transitRoute.block, destination)
		if !found {
			return transitNoRoute(tx, answer, transit)
		}
		target := strings.Join(refValues(next.document, "TransitGatewayAttachments[].TransitGatewayAttachmentId"), "")
		answer.Steps = append(answer.Steps, ec2RouteStep{TransitGateway: route.Target, RouteTable: transit.ID, Destination: next.prefix.String(), Target: target, State: dataText(next.document["State"])})
		if next.document["State"] != "active" {
			return answer.end("NONE", "The route of %s is a blackhole.", transit.ID)
		}
		exit, err := transitRow(tx, q.region, transitAttachmentKind, target)
		if err != nil {
			return err
		}
		vpc = dataText(exit.Document["VpcId"])
		if subnet, zone, err = ec2ZoneSubnet(tx, q.region, exit, zone); err != nil {
			return err
		}
	}
	return answer.end("NONE", "The route tables pass the address on more than %d times.", ec2RouteHops)
}

// transitNoRoute ends at a transit gateway route table without a route to the
// address, and names the Direct Connect gateway that could have brought one.
func transitNoRoute(tx *sql.Tx, answer *ec2RouteAnswer, table row) error {
	attachments, err := listRegion(tx, ec2Model, table.Region, transitAttachmentKind)
	if err != nil {
		return err
	}
	for _, attachment := range attachments {
		if attachment.Document["ResourceType"] == transitDirectConnect && slices.Contains(refValues(attachment.Document, "Propagations[]"), table.ID) {
			return answer.end("NONE", "No route of %s contains the address. The Direct Connect gateway of %s propagates to it but brings no route: no BGP session exists, and nothing is forwarded over Direct Connect.", table.ID, attachment.ID)
		}
	}
	return answer.end("NONE", "No route of %s contains the address.", table.ID)
}

// ec2VPCRoute chooses the route of a subnet or internet gateway to an address. A
// subnet without an association of its own uses the main route table, and every
// route table has the local routes of the VPC, also one that does not store them.
func (q *request) ec2VPCRoute(tx *sql.Tx, answer *ec2RouteAnswer, vpc, subnet string, destination netip.Addr) (table string, route EC2Route, found bool, err error) {
	network, _, err := cwanReadEC2(tx, q.region, vpc)
	if err != nil {
		return "", route, false, err
	}
	tables, read := answer.tables[vpc]
	if !read {
		if tables, err = q.e.cfg.EC2RouteTables(q.ctx, tx, q.region, vpc); err != nil {
			return "", route, false, err
		}
		if answer.tables == nil {
			answer.tables = map[string][]EC2RouteTable{}
		}
		answer.tables[vpc] = tables
	}
	at := slices.IndexFunc(tables, func(t EC2RouteTable) bool {
		return slices.Contains(t.Subnets, subnet) || slices.Contains(t.Gateways, subnet)
	})
	if at < 0 {
		at = slices.IndexFunc(tables, func(t EC2RouteTable) bool { return t.Main })
	}
	if at < 0 {
		return "", route, false, nil
	}
	routes := slices.Clone(tables[at].Routes)
	for _, block := range network.Blocks {
		routes = append(routes, EC2Route{block, "local", "active"})
	}
	route, found = longestPrefix(routes, EC2Route.block, destination)
	return tables[at].ID, route, found, nil
}

// ec2ZoneSubnet is the subnet of an attachment in the wanted Availability Zone,
// or the first subnet of an attachment without one there, and its zone.
func ec2ZoneSubnet(db querier, region string, attachment row, wanted string) (subnet, zone string, err error) {
	for _, id := range refValues(attachment.Document, "SubnetIds[]") {
		stored, _, err := cwanReadEC2(db, region, id)
		if err != nil || stored.AvailabilityZone == wanted {
			return id, wanted, err
		}
		if subnet == "" {
			subnet, zone = id, stored.AvailabilityZone
		}
	}
	return subnet, zone, nil
}

// ec2SubnetWith is the subnet of a VPC that contains an address, or "".
func ec2SubnetWith(db querier, region, vpc string, address netip.Addr) (string, error) {
	rows, err := db.Query("SELECT id, document FROM aws_ec2_network_resources WHERE region=? AND kind='AWS::EC2::Subnet' ORDER BY id", region)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var id, document string
		var subnet cwanEC2
		if err := rows.Scan(&id, &document); err != nil {
			return "", err
		}
		if err := json.Unmarshal([]byte(document), &subnet); err != nil {
			return "", err
		}
		if block, err := netip.ParsePrefix(subnet.CIDR); err == nil && subnet.VPCID == vpc && block.Contains(address) {
			return id, nil
		}
	}
	return "", rows.Err()
}
