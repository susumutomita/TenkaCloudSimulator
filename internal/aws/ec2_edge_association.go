package aws

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"net/netip"
	"slices"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// An edge association joins a native route table to the internet gateway of its
// VPC. The table then routes the traffic that enters the VPC there, which it can
// send to a firewall endpoint.
// https://docs.aws.amazon.com/vpc/latest/userguide/gateway-route-tables.html

func (a ec2NativeRouteAssociationAuthority) allowsGateway(action, region, table, gateway string) bool {
	return a.check != nil &&
		a.check("ec2:"+action, networkARN(region, "route-table", table)) &&
		a.check("ec2:"+action, networkARN(region, "internet-gateway", gateway))
}

// edgeAssociation finds the edge association that match selects.
func edgeAssociation(tx *sql.Tx, region string, match func(catalog.EC2EdgeAssociation) bool) (catalog.EC2EdgeAssociation, bool, error) {
	stored, err := catalog.EC2EdgeAssociations(tx, region)
	if i := slices.IndexFunc(stored, match); i >= 0 {
		return stored[i], true, err
	}
	return catalog.EC2EdgeAssociation{}, false, err
}

func edgeOfTable(tx *sql.Tx, region, table string) (catalog.EC2EdgeAssociation, bool, error) {
	return edgeAssociation(tx, region, func(a catalog.EC2EdgeAssociation) bool { return a.RouteTable == table })
}

func (s *StackStore) associateEdgeRouteTable(ctx context.Context, region string, q ec2NativeRouteAssociationQuery, a ec2NativeRouteAssociationAuthority) (string, error) {
	if !a.allowsGateway(ec2AssociateNativeRouteTable, region, q.table, q.gateway) {
		return "", deniedNativeRouteAssociation()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	table, err := readNativeRouteTable(ctx, tx, region, q.table)
	if err != nil {
		return "", err
	}
	inventory, err := readInternetGatewayInventory(ctx, tx, region)
	if err != nil {
		return "", err
	}
	if !slices.ContainsFunc(inventory.rows, func(gateway ec2InternetGateway) bool { return gateway.ID == q.gateway }) {
		return "", missingInternetGatewayID()
	}
	if link := inventory.links.byGateway[q.gateway]; link.ID == "" || link.VPCID != table.VPCID {
		return "", ec2Invalid("Gateway.NotAttached", "The internet gateway is not attached to the VPC of the route table.")
	}
	existing, found, err := edgeAssociation(tx, region, func(e catalog.EC2EdgeAssociation) bool { return e.Gateway == q.gateway })
	if err != nil {
		return "", err
	}
	if found && existing.RouteTable == q.table {
		return existing.ID, nil // a retry of the same association
	}
	if found {
		return "", ec2Invalid("Resource.AlreadyAssociated", "This internet gateway already has a different route table association.")
	}
	propagations, err := catalog.EC2RoutePropagations(tx, region)
	if err != nil {
		return "", err
	}
	stored, err := catalog.EC2GatewayRoutes(tx, region)
	if err != nil {
		return "", err
	}
	endpoints, err := catalog.EC2EndpointRoutes(tx, region)
	if err != nil {
		return "", err
	}
	vpc, err := networkRead(ctx, tx, region, table.VPCID)
	if err != nil {
		return "", err
	}
	blocks, err := nativeVPCBlocks(tx, vpc)
	if err != nil {
		return "", err
	}
	if len(endpoints[q.table]) > 0 || nativeIPv4RoutesForTable(inventory.routes, q.table) > 0 || len(propagations[q.table]) > 0 || slices.ContainsFunc(stored, func(r catalog.EC2GatewayRoute) bool {
		destination, err := netip.ParsePrefix(r.Destination)
		return r.RouteTable == q.table && (err != nil || !edgeRoute(blocks, destination, r.Gateway))
	}) {
		return "", ec2Invalid("InvalidParameterValue", "A route table for an internet gateway has only routes from subnets of the VPC to firewall endpoints, and no route propagation.")
	}
	var entropy [9]byte
	_, _ = rand.Read(entropy[:])
	edge := catalog.EC2EdgeAssociation{ID: "rtbassoc-" + hex.EncodeToString(entropy[:])[:17], RouteTable: q.table, VPC: table.VPCID, Gateway: q.gateway}
	if err := nativeRouteTableUnclaimed(ctx, tx, region, edge.ID); err != nil {
		return "", err
	}
	if err := catalog.PutEC2EdgeAssociation(tx, region, edge); err != nil {
		return "", err
	}
	return edge.ID, tx.Commit()
}

// edgeRoute reports whether the table of an internet gateway may have a route.
func edgeRoute(blocks []netip.Prefix, destination netip.Prefix, target string) bool {
	return strings.HasPrefix(target, "vpce-") && insideBlock(blocks, destination)
}

// disassociateEdge removes an edge association. It reports false for an ID that
// names none, which its caller looks up as a subnet association.
func disassociateEdge(tx *sql.Tx, region, id string, a ec2NativeRouteAssociationAuthority) (bool, error) {
	edge, found, err := edgeAssociation(tx, region, func(e catalog.EC2EdgeAssociation) bool { return e.ID == id })
	if err != nil || !found {
		return false, err
	}
	if !a.allowsGateway(ec2DisassociateNativeRouteTable, region, edge.RouteTable, edge.Gateway) {
		return false, deniedNativeRouteAssociation()
	}
	return true, catalog.DeleteEC2EdgeAssociation(tx, region, edge)
}

// wholeSubnet reports whether a destination is the block of a subnet of the VPC,
// the only destination inside a VPC that a route can have.
// https://docs.aws.amazon.com/vpc/latest/userguide/subnet-route-tables.html
func wholeSubnet(ctx context.Context, tx *sql.Tx, region, vpc string, destination netip.Prefix) (bool, error) {
	resources, err := networkList(ctx, tx, region, ec2NativeOwner)
	return slices.ContainsFunc(resources, func(r EC2NetworkResource) bool {
		return r.Kind == ec2RTSubnet && r.VPCID == vpc && r.CIDR == destination.String()
	}), err
}
