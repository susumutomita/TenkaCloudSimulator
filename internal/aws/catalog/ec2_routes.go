package catalog

import (
	"database/sql"
	"errors"
)

// Routes of native VPC route tables whose target is a gateway of this catalog,
// and the virtual private gateways that may propagate routes to a table. The
// route tables belong to the native EC2 network store. A route holds no state:
// whether its gateway still serves the VPC is answered when it is read.
const ec2RouteSchema = `CREATE TABLE IF NOT EXISTS aws_ec2_gateway_routes(
 region TEXT NOT NULL, route_table TEXT NOT NULL, destination TEXT NOT NULL,
 vpc TEXT NOT NULL, gateway TEXT NOT NULL,
 PRIMARY KEY(region, route_table, destination));
CREATE TABLE IF NOT EXISTS aws_ec2_route_propagation(
 region TEXT NOT NULL, route_table TEXT NOT NULL, gateway TEXT NOT NULL,
 PRIMARY KEY(region, route_table, gateway));`

// InitEC2Routes creates the tables on open, also in an existing database.
func InitEC2Routes(db *sql.DB) error { _, err := db.Exec(ec2RouteSchema); return err }

// EC2GatewayRoute is one stored route of a VPC route table.
type EC2GatewayRoute struct {
	RouteTable, VPC, Destination, Gateway string
}

// EC2GatewayRoutes lists the routes of a Region.
func EC2GatewayRoutes(tx *sql.Tx, region string) ([]EC2GatewayRoute, error) {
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
// deleted.
func ForgetEC2RouteTable(tx *sql.Tx, region, routeTable string) error {
	_, err := tx.Exec("DELETE FROM aws_ec2_gateway_routes WHERE region=? AND route_table=?", region, routeTable)
	if err != nil {
		return err
	}
	_, err = tx.Exec("DELETE FROM aws_ec2_route_propagation WHERE region=? AND route_table=?", region, routeTable)
	return err
}

// EC2GatewayServes reports whether a gateway exists and is attached to the VPC,
// as a route to it needs.
func EC2GatewayServes(db querier, region, gateway, vpc string) (exists, attached bool, err error) {
	found, err := findBy(db, ec2Model, region, vpnGatewayKind, "", gateway, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	return err == nil, err == nil && vpnGatewayVPC(found) == vpc, err
}

// EC2GatewayUses names the gateway that is attached to a VPC, or "". The native
// EC2 store refuses to delete a VPC that has one.
func EC2GatewayUses(db querier, region, vpc string) (string, error) {
	return attachedVPNGateway(db, region, vpc)
}
