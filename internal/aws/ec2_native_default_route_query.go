package aws

import (
	"context"
	"encoding/xml"
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"strings"
)

const (
	ec2CreateNativeDefaultRoute = "CreateRoute"
	ec2DeleteNativeDefaultRoute = "DeleteRoute"
	ec2ReplaceNativeRoute       = "ReplaceRoute"
	ec2NativeDefaultCIDR        = "0.0.0.0/0"
	EC2NativeIPv4RouteLimit     = 16
)

var ec2NativeDefaultRouteOperations = []string{ec2CreateNativeDefaultRoute, ec2DeleteNativeDefaultRoute, ec2ReplaceNativeRoute}

// ec2RouteTargets are the members that name the target of a route, with the form
// of their IDs and the documented code for another form. GatewayId also names an
// internet gateway, whose ID can be a short one.
var ec2RouteTargets = map[string]struct {
	id        *regexp.Regexp
	malformed string
}{
	"GatewayId":                   {regexp.MustCompile(`^(igw-[0-9a-f]{8}|(igw|vgw)-[0-9a-f]{17})$`), "InvalidInternetGatewayId.Malformed"},
	"TransitGatewayId":            {ec2TransitGatewayID, "InvalidParameterValue"},
	"VpcEndpointId":               {ec2FirewallEndpointID, "InvalidParameterValue"},
	"NatGatewayId":                {ec2NATGatewayID, "NatGatewayMalformed"},
	"EgressOnlyInternetGatewayId": {regexp.MustCompile(`^eigw-[0-9a-f]{17}$`), "InvalidEgressOnlyInternetGatewayId.Malformed"},
	"VpcPeeringConnectionId":      {regexp.MustCompile(`^pcx-[0-9a-f]{17}$`), "InvalidVpcPeeringConnectionId.Malformed"},
}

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
	var destination, family string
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
		case "DestinationCidrBlock", "DestinationIpv6CidrBlock":
			if destination != "" {
				return q, ec2Invalid("InvalidParameterCombination", "Send either DestinationCidrBlock or DestinationIpv6CidrBlock.")
			}
			destination, family = value, field
		case "DryRun":
			if value != "false" && value != "true" {
				return q, ec2Invalid("InvalidParameterValue", "DryRun must be true or false.")
			}
			q.dryRun = value == "true"
		default:
			target, known := ec2RouteTargets[field]
			if !known {
				return q, ec2Invalid("UnsupportedOperation", "The simulator does not support "+field+" of a route.")
			}
			if action == ec2DeleteNativeDefaultRoute {
				return q, ec2Invalid("UnsupportedOperation", "DeleteRoute uses only the exact destination and route table.")
			}
			if q.gateway != "" {
				return q, ec2Invalid("InvalidParameterCombination", "Send only one target of the route.")
			}
			if !target.id.MatchString(value) {
				return q, ec2RouteTargetMalformed(field, value, target.malformed)
			}
			q.gateway = value
		}
	}
	if q.table == "" || destination == "" || action != ec2DeleteNativeDefaultRoute && q.gateway == "" {
		return q, ec2Invalid("MissingParameter", "RouteTableId and a destination are required. CreateRoute and ReplaceRoute also require a target.")
	}
	if !ec2NativeRouteTableID.MatchString(q.table) {
		return q, ec2Invalid("InvalidRouteTableId.Malformed", "RouteTableId must be an rtb- ID.")
	}
	prefix, err := netip.ParsePrefix(destination)
	if err != nil || prefix.Addr().Is4In6() || prefix.Addr().Is4() != (family == "DestinationCidrBlock") {
		return q, ec2Invalid("InvalidParameterValue", family+" must be a CIDR block of its address family.")
	}
	q.destination = prefix.Masked()
	if action == ec2DeleteNativeDefaultRoute && destination != q.destination.String() {
		return q, ec2Invalid("InvalidRoute.NotFound", "DeleteRoute requires the exact saved CIDR.")
	}
	return q, nil
}

func ec2RouteTargetMalformed(field, value, code string) *ec2Failure {
	if field == "GatewayId" && strings.HasPrefix(value, "vgw-") {
		code = "InvalidVpnGatewayID.Malformed"
	} else if field == "GatewayId" && !strings.HasPrefix(value, "igw-") {
		return ec2Invalid("UnsupportedOperation", "GatewayId names an internet gateway or a virtual private gateway.")
	}
	return ec2Invalid(code, field+" is not a complete ID of its kind.")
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
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// A replacement is the deletion and the creation together, so it makes every
	// check of both and a refusal leaves the old route.
	if action != ec2CreateNativeDefaultRoute {
		if err := changeNativeDefaultRoute(ctx, tx, region, q, false); err != nil {
			return nil, err
		}
	}
	if action != ec2DeleteNativeDefaultRoute {
		if err := changeNativeDefaultRoute(ctx, tx, region, q, true); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &ec2NativeDefaultRouteResponse{XMLName: xml.Name{Local: action + "Response"}, Return: true}, nil
}
