package aws

import (
	"context"
	"database/sql"
	"net/netip"
	"regexp"
	"slices"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// Routes of native route tables to gateways that the catalog declares. The
// native store owns the tables, the destination rules and the route bound; the
// catalog owns the gateways and keeps these routes beside them.

// ec2GatewayRouteLimit bounds these routes in one Region, as
// ec2NativeRouteTableRowLimit bounds the other members of the tables.
const ec2GatewayRouteLimit = 1000

var ec2CatalogGatewayID = regexp.MustCompile(`^vgw-[0-9a-f]{17}$`)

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
	if !ec2CatalogGatewayID.MatchString(q.gateway) {
		return false, nil
	}
	vpc, err := networkRead(ctx, tx, region, table.VPCID)
	if err != nil {
		return false, err
	}
	cidr, err := netip.ParsePrefix(vpc.CIDR)
	if err != nil {
		return false, err
	}
	for _, reserved := range []netip.Prefix{cidr, reservedEC2RouteDestination} {
		if reserved.Bits() <= q.destination.Bits() && reserved.Overlaps(q.destination) {
			return false, ec2Invalid("InvalidParameterValue", "The destination is inside "+reserved.String()+", which keeps its own route.")
		}
	}
	found, attached, err := catalog.EC2GatewayServes(tx, region, q.gateway, table.VPCID)
	if err != nil {
		return false, err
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

func sortEC2Routes(routes []ec2RouteRead) {
	slices.SortFunc(routes, func(a, b ec2RouteRead) int {
		aPrefix, _ := netip.ParsePrefix(a.CIDR)
		bPrefix, _ := netip.ParsePrefix(b.CIDR)
		return aPrefix.Compare(bPrefix)
	})
}
