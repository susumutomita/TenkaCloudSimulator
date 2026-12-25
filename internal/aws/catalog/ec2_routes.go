package catalog

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
)

// Routes of native VPC route tables whose target is a gateway or a firewall
// endpoint of this catalog, and IPv6 routes, the virtual private gateways that may propagate
// routes to a table, and the route table that an internet gateway uses for the
// traffic it brings into its VPC (an edge association). The route tables belong to the native EC2 network store. A route holds no state:
// whether its gateway still serves the VPC is answered when it is read.
const ec2RouteSchema = `CREATE TABLE IF NOT EXISTS aws_ec2_gateway_routes(
 region TEXT NOT NULL, route_table TEXT NOT NULL, destination TEXT NOT NULL,
 vpc TEXT NOT NULL, gateway TEXT NOT NULL,
 PRIMARY KEY(region, route_table, destination));
CREATE TABLE IF NOT EXISTS aws_ec2_route_propagation(
 region TEXT NOT NULL, route_table TEXT NOT NULL, gateway TEXT NOT NULL,
 PRIMARY KEY(region, route_table, gateway));
CREATE TABLE IF NOT EXISTS aws_ec2_edge_associations(
 region TEXT NOT NULL, gateway TEXT NOT NULL, route_table TEXT NOT NULL,
 vpc TEXT NOT NULL, id TEXT NOT NULL UNIQUE,
 PRIMARY KEY(region, gateway));`

// InitEC2Routes creates the tables on open, also in an existing database.
func InitEC2Routes(db *sql.DB) error {
	_, err := db.Exec(ec2RouteSchema + ec2CIDRSchema + ec2DHCPSchema)
	return err
}

// ec2TableMissing reports a table that a state file does not have because no
// version that makes it has opened the file. The offline repair of a main route
// table reads such a file: it has no rows of the kind.
func ec2TableMissing(db querier, table string) (missing bool, err error) {
	err = db.QueryRow("SELECT NOT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name=?)", table).Scan(&missing)
	return missing, err
}

// EC2GatewayRoute is one stored route of a VPC route table.
type EC2GatewayRoute struct {
	RouteTable, VPC, Destination, Gateway string
}

// EC2GatewayRoutes lists the routes of a Region.
func EC2GatewayRoutes(tx *sql.Tx, region string) ([]EC2GatewayRoute, error) {
	if missing, err := ec2TableMissing(tx, "aws_ec2_gateway_routes"); missing || err != nil {
		return nil, err
	}
	rows, err := tx.Query("SELECT route_table, vpc, destination, gateway FROM aws_ec2_gateway_routes WHERE region=? ORDER BY route_table, destination", region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EC2GatewayRoute
	for rows.Next() {
		var r EC2GatewayRoute
		if err := rows.Scan(&r.RouteTable, &r.VPC, &r.Destination, &r.Gateway); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// PutEC2GatewayRoute stores a route the native EC2 store has checked.
func PutEC2GatewayRoute(tx *sql.Tx, region string, r EC2GatewayRoute) error {
	return exactlyOne(tx.Exec("INSERT INTO aws_ec2_gateway_routes VALUES(?,?,?,?,?)", region, r.RouteTable, r.Destination, r.VPC, r.Gateway))
}

// DeleteEC2GatewayRoute removes one stored route.
func DeleteEC2GatewayRoute(tx *sql.Tx, region string, r EC2GatewayRoute) error {
	return exactlyOne(tx.Exec("DELETE FROM aws_ec2_gateway_routes WHERE region=? AND route_table=? AND destination=?", region, r.RouteTable, r.Destination))
}

// EC2RoutePropagations lists, by route table, the virtual private gateways
// that may propagate routes to it.
func EC2RoutePropagations(tx *sql.Tx, region string) (map[string][]string, error) {
	if missing, err := ec2TableMissing(tx, "aws_ec2_route_propagation"); missing || err != nil {
		return nil, err
	}
	rows, err := tx.Query("SELECT route_table, gateway FROM aws_ec2_route_propagation WHERE region=? ORDER BY route_table, gateway", region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var table, gateway string
		if err := rows.Scan(&table, &gateway); err != nil {
			return nil, err
		}
		out[table] = append(out[table], gateway)
	}
	return out, rows.Err()
}

// ForgetEC2RouteTable removes the routes and the propagation of a table that is
// deleted, and takes it from the gateway endpoints.
func ForgetEC2RouteTable(tx *sql.Tx, region, routeTable string) error {
	err := forgetEndpointTable(tx, region, routeTable)
	if err != nil {
		return err
	}
	_, err = tx.Exec("DELETE FROM aws_ec2_gateway_routes WHERE region=? AND route_table=?", region, routeTable)
	if err != nil {
		return err
	}
	if _, err = tx.Exec("DELETE FROM aws_ec2_route_propagation WHERE region=? AND route_table=?", region, routeTable); err != nil {
		return err
	}
	_, err = tx.Exec("DELETE FROM aws_ec2_edge_associations WHERE region=? AND route_table=?", region, routeTable)
	return err
}

// EC2EdgeAssociation joins an internet gateway to the route table for the
// traffic that enters the VPC through it.
type EC2EdgeAssociation struct{ ID, RouteTable, VPC, Gateway string }

// EC2EdgeAssociations lists the edge associations of a Region, at most one for
// each internet gateway.
func EC2EdgeAssociations(tx *sql.Tx, region string) ([]EC2EdgeAssociation, error) {
	if missing, err := ec2TableMissing(tx, "aws_ec2_edge_associations"); missing || err != nil {
		return nil, err
	}
	rows, err := tx.Query("SELECT id, route_table, vpc, gateway FROM aws_ec2_edge_associations WHERE region=? ORDER BY gateway", region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EC2EdgeAssociation
	for rows.Next() {
		var a EC2EdgeAssociation
		if err := rows.Scan(&a.ID, &a.RouteTable, &a.VPC, &a.Gateway); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// PutEC2EdgeAssociation stores an association the native EC2 store has checked.
func PutEC2EdgeAssociation(tx *sql.Tx, region string, a EC2EdgeAssociation) error {
	return exactlyOne(tx.Exec("INSERT INTO aws_ec2_edge_associations VALUES(?,?,?,?,?)", region, a.Gateway, a.RouteTable, a.VPC, a.ID))
}

// DeleteEC2EdgeAssociation removes one stored association.
func DeleteEC2EdgeAssociation(tx *sql.Tx, region string, a EC2EdgeAssociation) error {
	return exactlyOne(tx.Exec("DELETE FROM aws_ec2_edge_associations WHERE region=? AND gateway=? AND id=?", region, a.Gateway, a.ID))
}

// What the target of a route is to the VPC of the route table: a route can name
// a target that serves the VPC, and is active while it does. A peering connection
// serves its VPCs once it is accepted, and can be named before.
const (
	EC2TargetMissing = iota
	EC2TargetElsewhere
	EC2TargetPending
	EC2TargetActive
)

// EC2TargetState finds the target of a route. For a VPC, a transit gateway
// exists only through its attachment, as in the errors of AWS. A firewall
// endpoint is in the VPC of its firewall.
func EC2TargetState(db querier, region, target, vpc string) (int, error) {
	in := func(found string) (int, error) {
		if found == vpc {
			return EC2TargetActive, nil
		}
		return EC2TargetElsewhere, nil
	}
	read := func(kind string) (found row, exists bool, err error) {
		found, err = findBy(db, ec2Model, region, kind, "", target, "id")
		if errors.Is(err, sql.ErrNoRows) {
			return found, false, nil
		}
		return found, err == nil, err
	}
	of := func(kind string, vpcOf func(row) string) (int, error) {
		found, exists, err := read(kind)
		if err != nil || !exists {
			return EC2TargetMissing, err
		}
		return in(vpcOf(found))
	}
	switch kind, _, _ := strings.Cut(target, "-"); kind {
	case "tgw":
		if _, attached, err := transitVPCAttachment(db, region, target, vpc); err != nil || !attached {
			return EC2TargetMissing, err
		}
		return EC2TargetActive, nil
	case "vpce":
		endpoint, exists, err := nfFindEndpoint(db, region, target)
		if err != nil || !exists {
			return EC2TargetMissing, err
		}
		return in(endpoint.VPC)
	case "igw":
		found, exists, err := cwanReadEC2(db, region, target)
		if err != nil || !exists || found.Kind != "AWS::EC2::InternetGateway" {
			return EC2TargetMissing, err
		}
		links, err := ec2NativeRows(db, region, "VPCGatewayAttachment")
		if err != nil {
			return EC2TargetMissing, err
		}
		for _, link := range links {
			if link.GatewayID == target {
				return in(link.VPCID)
			}
		}
		return EC2TargetElsewhere, nil
	case "nat":
		return of(natGatewayKind, func(r row) string { return dataText(r.Document["VpcId"]) })
	case "eigw":
		return of(egressGatewayKind, egressGatewayVPC)
	case "pcx":
		found, exists, err := read(peeringKind)
		if err != nil || !exists {
			return EC2TargetMissing, err
		}
		pair := peeringVPCs(found)
		switch code := peeringStatus(found); {
		case code != peeringPending && code != peeringActive:
			return EC2TargetMissing, nil
		case !slices.Contains(pair[:], vpc):
			return EC2TargetElsewhere, nil
		case code == peeringPending:
			return EC2TargetPending, nil
		}
		return EC2TargetActive, nil
	}
	return of(vpnGatewayKind, vpnGatewayVPC)
}

// EC2GatewayUses names the virtual private gateway, the egress-only internet
// gateway, a gateway endpoint or the transit gateway attachment of a VPC, or "". The native EC2 store
// refuses to delete a VPC that has one.
func EC2GatewayUses(db querier, region, vpc string) (string, error) {
	gateway, err := attachedVPNGateway(db, region, vpc)
	if err != nil || gateway != "" {
		return gateway, err
	}
	egress, err := egressGatewayOf(db, region, vpc)
	if err != nil || egress != "" {
		return egress, err
	}
	endpoint, err := gatewayEndpointOf(db, region, vpc)
	if err != nil || endpoint != "" {
		return endpoint, err
	}
	attachment, _, err := transitVPCAttachment(db, region, "", vpc)
	return attachment.ID, err
}
