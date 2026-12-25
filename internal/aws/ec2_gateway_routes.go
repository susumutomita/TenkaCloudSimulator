package aws

import (
	"cmp"
	"context"
	"database/sql"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// Routes of native route tables to gateways and firewall endpoints that the
// catalog declares. The native store owns the tables, the destination rules and
// the route bound; the catalog owns the gateways and firewalls and keeps these
// routes beside them.

// ec2GatewayRouteLimit bounds these routes in one Region, as
// ec2NativeRouteTableRowLimit bounds the other members of the tables.
const ec2GatewayRouteLimit = 1000

var (
	ec2CatalogGatewayID   = regexp.MustCompile(`^(vgw|tgw|vpce)-[0-9a-f]{17}$`)
	ec2TransitGatewayID   = regexp.MustCompile(`^tgw-[0-9a-f]{17}$`)
	ec2FirewallEndpointID = regexp.MustCompile(`^vpce-[0-9a-f]{17}$`)
)

type ec2PropagatingVGW struct {
	Gateway string `xml:"gatewayId"`
}

// changeGatewayRoute creates or deletes a route to such a gateway. It reports
// false for a request about an internet gateway route, which its caller serves.
func changeGatewayRoute(ctx context.Context, tx *sql.Tx, region string, table EC2NetworkResource, q ec2NativeDefaultRouteQuery, create bool) (bool, error) {
	stored, err := catalog.EC2GatewayRoutes(tx, region)
	if err != nil {
		return false, err
	}
	route := catalog.EC2GatewayRoute{RouteTable: table.ID, VPC: table.VPCID, Destination: q.destination.String(), Gateway: q.gateway}
	inTable, exists := 0, false
	for _, other := range stored {
		if other.RouteTable == table.ID {
			inTable++
			exists = exists || other.Destination == route.Destination
		}
	}
	if !create {
		if !exists {
			return false, nil
		}
		return true, catalog.DeleteEC2GatewayRoute(tx, region, route)
	}
	native, err := nativeIPv4RoutesInRegion(ctx, tx, region)
	if err != nil {
		return false, err
	}
	if _, taken := native[nativeIPv4RouteKey{table.ID, q.destination}]; exists || taken {
		return false, ec2Invalid("RouteAlreadyExists", "This IPv4 destination already exists in this route table.")
	}
	if inTable+nativeIPv4RoutesForTable(native, table.ID) >= EC2NativeIPv4RouteLimit || len(stored) >= ec2GatewayRouteLimit {
		return false, ec2Invalid("RouteLimitExceeded", "The local IPv4 route-table bound has been reached.")
	}
	_, edge, err := edgeOfTable(tx, region, table.ID)
	if err != nil {
		return false, err
	}
	if !edge && !ec2CatalogGatewayID.MatchString(q.gateway) {
		return false, nil
	}
	vpc, err := networkRead(ctx, tx, region, table.VPCID)
	if err != nil {
		return false, err
	}
	blocks, err := nativeVPCBlocks(tx, vpc)
	if err != nil {
		return false, err
	}
	if edge && !edgeRoute(blocks, q.destination, q.gateway) {
		return false, ec2Invalid("InvalidParameterValue", "The route table is associated with an internet gateway, so it takes only routes from subnets of the VPC to firewall endpoints.")
	}
	// A firewall endpoint can take the traffic to a whole subnet of the VPC.
	subnet := false
	if ec2FirewallEndpointID.MatchString(q.gateway) {
		if subnet, err = wholeSubnet(ctx, tx, region, table.VPCID, q.destination); err != nil {
			return false, err
		}
	}
	for _, reserved := range append(blocks, reservedEC2RouteDestination) {
		if !subnet && reserved.Bits() <= q.destination.Bits() && reserved.Overlaps(q.destination) {
			return false, ec2Invalid("InvalidParameterValue", "The destination is inside "+reserved.String()+", which keeps its own route.")
		}
	}
	found, attached, err := catalog.EC2GatewayServes(tx, region, q.gateway, table.VPCID)
	if err != nil {
		return false, err
	}
	if !found && ec2TransitGatewayID.MatchString(q.gateway) {
		return false, ec2Invalid("InvalidTransitGatewayID.NotFound", "The transit gateway '"+q.gateway+"' does not exist, or has no attachment to the VPC of the route table.")
	}
	if !found && ec2FirewallEndpointID.MatchString(q.gateway) {
		return false, ec2Invalid("InvalidVpcEndpointId.NotFound", "The firewall endpoint '"+q.gateway+"' does not exist. A route can name only the endpoints that DescribeFirewall of AWS Network Firewall returns.")
	}
	if !found {
		return false, ec2Invalid("InvalidGatewayID.NotFound", "The gateway ID '"+q.gateway+"' does not exist.")
	}
	if !attached {
		return false, ec2Invalid("InvalidParameterValue", "The route table "+table.ID+" and the gateway "+q.gateway+" belong to different networks.")
	}
	return true, catalog.PutEC2GatewayRoute(tx, region, route)
}

// addGatewayRoutes adds these routes to the routes of their tables. A route is
// blackhole while its gateway is missing or not attached to the VPC.
func addGatewayRoutes(tx *sql.Tx, region string, byTable map[string][]ec2RouteRead) error {
	stored, err := catalog.EC2GatewayRoutes(tx, region)
	if err != nil {
		return err
	}
	states := map[[2]string]string{}
	for _, route := range stored {
		target := [2]string{route.Gateway, route.VPC}
		if states[target] == "" {
			_, attached, err := catalog.EC2GatewayServes(tx, region, route.Gateway, route.VPC)
			if err != nil {
				return err
			}
			states[target] = "blackhole"
			if attached {
				states[target] = "active"
			}
		}
		read := ec2RouteRead{CIDR: route.Destination, Gateway: route.Gateway, Origin: "CreateRoute", State: states[target]}
		if ec2TransitGatewayID.MatchString(route.Gateway) {
			read.Gateway, read.TransitGateway = "", route.Gateway
		}
		byTable[route.RouteTable] = append(byTable[route.RouteTable], read)
	}
	return nil
}

// releaseVPCGateways refuses to delete a VPC that a gateway of the catalog is
// attached to, and forgets the routes of its main route table, which goes with
// the VPC.
func releaseVPCGateways(tx *sql.Tx, vpc EC2NetworkResource) error {
	gateway, err := catalog.EC2GatewayUses(tx, vpc.Region, vpc.ID)
	if err != nil {
		return err
	}
	if gateway != "" {
		return ec2Invalid("DependencyViolation", "The vpc '"+vpc.ID+"' has dependencies and cannot be deleted: "+gateway+" is attached to it.")
	}
	return catalog.ForgetEC2RouteTable(tx, vpc.Region, vpc.MainRouteTableID)
}

// keepAttachedSubnet refuses to delete a subnet that a transit gateway
// attachment or a firewall endpoint uses.
func keepAttachedSubnet(tx *sql.Tx, region, subnet string) error {
	attachment, err := catalog.EC2SubnetAttachment(tx, region, subnet)
	if err == nil && attachment == "" {
		attachment, err = catalog.EC2SubnetFirewall(tx, region, subnet)
	}
	if err == nil && attachment != "" {
		err = ec2Invalid("DependencyViolation", "The subnet '"+subnet+"' has dependencies and cannot be deleted: "+attachment+" uses it.")
	}
	return err
}

// LocalEC2RouteTables reads the route tables of a VPC in the catalog's
// transaction, for its answer about where an address is sent.
func LocalEC2RouteTables(ctx context.Context, tx *sql.Tx, region, vpc string) ([]catalog.EC2RouteTable, error) {
	stored, err := describeEC2RouteTablesInSnapshot(ctx, tx, region)
	if err != nil {
		return nil, err
	}
	var tables []catalog.EC2RouteTable
	for _, item := range stored {
		if item.VPC != vpc {
			continue
		}
		table := catalog.EC2RouteTable{ID: item.ID}
		for _, association := range item.Associations {
			table.Main = table.Main || association.Main
			if association.Subnet != "" {
				table.Subnets = append(table.Subnets, association.Subnet)
			}
			if association.Gateway != "" {
				table.Gateways = append(table.Gateways, association.Gateway)
			}
		}
		for _, route := range item.Routes {
			if route.CIDR == "" {
				continue // the local route of an IPv6 block: the question is about IPv4 addresses
			}
			destination, err := netip.ParsePrefix(route.CIDR)
			if err != nil {
				return nil, err
			}
			table.Routes = append(table.Routes, catalog.EC2Route{Destination: destination, Target: cmp.Or(route.TransitGateway, route.Gateway), State: route.State})
		}
		tables = append(tables, table)
	}
	return tables, nil
}

// serveEC2Question answers a local question about EC2 state, which is a GET
// outside the EC2 API. It reports whether the request is one.
func (g *Gateway) serveEC2Question(w http.ResponseWriter, r *http.Request) bool {
	if !strings.HasPrefix(r.URL.Path, "/_") || g.CatalogOwns == nil || !g.CatalogOwns(r) {
		return false
	}
	if _, scoped := r.Context().Value(consoleInstanceBoundaryKey{}).(consoleInstanceBoundary); scoped {
		ec2Error(w, "UnauthorizedOperation", "This console session is limited to its own instance.", http.StatusForbidden)
		return true
	}
	g.Catalog.ServeHTTP(w, r)
	return true
}

func sortEC2Routes(routes []ec2RouteRead) {
	slices.SortFunc(routes, func(a, b ec2RouteRead) int {
		aPrefix, _ := netip.ParsePrefix(a.CIDR + a.IPv6)
		bPrefix, _ := netip.ParsePrefix(b.CIDR + b.IPv6)
		return aPrefix.Compare(bPrefix)
	})
}
