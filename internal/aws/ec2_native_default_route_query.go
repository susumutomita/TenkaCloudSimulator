package aws

import (
	"context"
	"encoding/xml"
	"maps"
	"net/netip"
	"slices"
	"strings"
)

const (
	ec2CreateNativeDefaultRoute  = "CreateRoute"
	ec2ReplaceNativeDefaultRoute = "ReplaceRoute"
	ec2DeleteNativeDefaultRoute  = "DeleteRoute"
	ec2NativeDefaultCIDR         = "0.0.0.0/0"
	EC2NativeIPv4RouteLimit      = 16
)

var ec2NativeDefaultRouteOperations = []string{ec2CreateNativeDefaultRoute, ec2ReplaceNativeDefaultRoute, ec2DeleteNativeDefaultRoute}

type ec2NativeDefaultRouteQuery struct {
	table, gateway string
	destination    netip.Prefix
	dryRun         bool
}

func (q ec2NativeDefaultRouteQuery) permissions(action, region string) [][2]string {
	return [][2]string{{"ec2:" + action, networkARN(region, "route-table", q.table)}}
}

func parseEC2NativeDefaultRoute(action string, fields map[string][]string) (ec2NativeDefaultRouteQuery, *ec2Failure) {
	var q ec2NativeDefaultRouteQuery
	if !slices.Contains(ec2NativeDefaultRouteOperations, action) {
		return q, ec2Invalid("UnsupportedOperation", "Only CreateRoute, ReplaceRoute and DeleteRoute are supported.")
	}
	var destination string
	for _, field := range slices.Sorted(maps.Keys(fields)) {
		values := fields[field]
		if len(values) != 1 {
			return q, ec2Invalid("InvalidParameterValue", "Each route parameter must be sent once.")
		}
		value := values[0]
		switch field {
		case "Action", "Version":
		case "RouteTableId":
			q.table = value
		case "DestinationCidrBlock":
			destination = value
		case "GatewayId", "TransitGatewayId", "VpcEndpointId":
			if action == ec2DeleteNativeDefaultRoute {
				return q, ec2Invalid("UnsupportedOperation", "DeleteRoute uses only the exact destination and route table.")
			}
			if value == "" {
				return q, ec2Invalid("MissingParameter", field+" must name a route target.")
			}
			if q.gateway != "" {
				return q, ec2Invalid("InvalidParameterCombination", "Send one of GatewayId, TransitGatewayId and VpcEndpointId.")
			}
			if ec2TransitGatewayID.MatchString(value) != (field == "TransitGatewayId") {
				return q, ec2Invalid("InvalidParameterValue", "TransitGatewayId must be a complete tgw- ID, and GatewayId names another gateway.")
			}
			if ec2FirewallEndpointID.MatchString(value) != (field == "VpcEndpointId") {
				return q, ec2Invalid("InvalidParameterValue", "VpcEndpointId must be a complete vpce- ID, and GatewayId names a gateway.")
			}
			q.gateway = value
		case "DryRun":
			if value != "false" && value != "true" {
				return q, ec2Invalid("InvalidParameterValue", "DryRun must be true or false.")
			}
			q.dryRun = value == "true"
		default:
			return q, ec2Invalid("UnsupportedOperation", "Only an IPv4 route to an internet gateway, a virtual private gateway, a transit gateway or a firewall endpoint is supported.")
		}
	}
	if q.table == "" || destination == "" || action != ec2DeleteNativeDefaultRoute && q.gateway == "" {
		return q, ec2Invalid("MissingParameter", "RouteTableId and DestinationCidrBlock are required. CreateRoute and ReplaceRoute also require GatewayId, TransitGatewayId or VpcEndpointId.")
	}
	if !ec2NativeRouteTableID.MatchString(q.table) {
		return q, ec2Invalid("InvalidRouteTableId.Malformed", "RouteTableId must be an rtb- ID.")
	}
	prefix, err := netip.ParsePrefix(destination)
	if err != nil || !prefix.Addr().Is4() {
		return q, ec2Invalid("InvalidParameterValue", "DestinationCidrBlock must be an IPv4 CIDR.")
	}
	q.destination = prefix.Masked()
	if action != ec2CreateNativeDefaultRoute && destination != q.destination.String() {
		return q, ec2Invalid("InvalidRoute.NotFound", "DeleteRoute and ReplaceRoute require the exact saved IPv4 CIDR.")
	}
	if action != ec2DeleteNativeDefaultRoute && !ec2InternetGatewayID.MatchString(q.gateway) && !ec2CatalogGatewayID.MatchString(q.gateway) {
		if strings.HasPrefix(q.gateway, "vgw-") {
			return q, ec2Invalid("InvalidVpnGatewayID.Malformed", "GatewayId must be a complete vgw- ID.")
		}
		if !strings.HasPrefix(q.gateway, "igw-") {
			return q, ec2Invalid("UnsupportedOperation", "This target is not an internet gateway or a virtual private gateway.")
		}
		return q, ec2Invalid("InvalidInternetGatewayId.Malformed", "GatewayId must be an igw- ID.")
	}
	return q, nil
}

type ec2NativeDefaultRouteResponse struct {
	XMLName   xml.Name
	XMLNS     string `xml:"xmlns,attr"`
	RequestID string `xml:"requestId"`
	Return    bool   `xml:"return"`
}

func (s *StackStore) executeEC2NativeDefaultRoute(ctx context.Context, action, region string, q ec2NativeDefaultRouteQuery) (*ec2NativeDefaultRouteResponse, error) {
	if q.dryRun {
		return nil, ec2Invalid("DryRunOperation", "The caller has the requested permission; DryRun changed nothing.")
	}
	if err := s.changeNativeDefaultRoute(ctx, region, q, action); err != nil {
		return nil, err
	}
	return &ec2NativeDefaultRouteResponse{XMLName: xml.Name{Local: action + "Response"}, Return: true}, nil
}
