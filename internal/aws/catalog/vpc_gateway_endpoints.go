package catalog

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/netip"
	"slices"
	"strings"
)

// Gateway endpoints: the type of VPC endpoint that leads the subnets of chosen
// route tables to Amazon S3 or DynamoDB of the Region. The endpoint keeps its route
// tables, and their route to it is computed, so the two cannot disagree. No request
// passes an endpoint, and its policy is not evaluated.
// https://docs.aws.amazon.com/vpc/latest/privatelink/gateway-endpoints.html
const (
	gatewayEndpoint      = "Gateway"
	gatewayEndpointAll   = `{"Version":"2008-10-17","Statement":[{"Effect":"Allow","Principal":"*","Action":"*","Resource":"*"}]}`
	gatewayPolicyLimit   = 20480
	gatewayServicePrefix = "com.amazonaws."
)

// gatewayServices are the services with gateway endpoints. Each has a block of
// 203.0.113.0/24, a documentation block, in place of the public addresses of AWS.
var gatewayServices = map[string]netip.Prefix{
	"dynamodb": netip.MustParsePrefix("203.0.113.128/25"),
	"s3":       netip.MustParsePrefix("203.0.113.0/25"),
}

// awsPrefixListID is the prefix list of a service in a Region. It is computed, so
// every Region has it without a stored row.
func awsPrefixListID(region, service string) string {
	sum := sha256.Sum256([]byte("tenkacloud/ec2/prefix-list/v1\x00" + region + "\x00" + service))
	return "pl-" + hex.EncodeToString(sum[:])[:17]
}

// AWSPrefixListBlock is the block of the prefix list of a service, or "".
func AWSPrefixListBlock(region, id string) string {
	for service, block := range gatewayServices {
		if awsPrefixListID(region, service) == id {
			return block.String()
		}
	}
	return ""
}

var gatewayEndpointOps = []Op{
	{Name: "DescribePrefixLists", Kind: Native, Handle: (*request).awsPrefixLists, Filters: map[string]string{"prefix-list-id": "PrefixListId", "prefix-list-name": "PrefixListName"}},
}

var gatewayEndpointBounds = []string{
	"CreateVpcEndpoint makes gateway endpoints for com.amazonaws.<region>.s3 and .dynamodb. An endpoint is a record: it gives its route tables a route to the prefix list of the service, no request passes it, and its policy is stored but not evaluated. DescribePrefixLists answers the two lists with documentation blocks instead of the addresses of AWS; rules of security groups cannot name them, and DescribeVpcEndpointServices does not list the two services. A VPC cannot be deleted before its endpoints.",
}

func (q *request) awsPrefixLists() (map[string]any, error) {
	if err := q.authorizeAction("ec2:"+q.op.Name, "*"); err != nil {
		return nil, err
	}
	rows := []row{}
	for _, service := range []string{"dynamodb", "s3"} {
		id := awsPrefixListID(q.region, service)
		rows = append(rows, row{ID: id, Document: map[string]any{"PrefixListId": id, "PrefixListName": gatewayServicePrefix + q.region + "." + service, "Cidrs": []any{gatewayServices[service].String()}}})
	}
	rows, err := ec2Named(rows, crStrings(q.input["PrefixListIds"]), "PrefixListId", "InvalidPrefixListID.NotFound")
	if err != nil {
		return nil, err
	}
	return q.ec2Page("PrefixLists", rows)
}

func isGatewayEndpoint(r row) bool { return r.Document["VpcEndpointType"] == gatewayEndpoint }

func gatewayEndpointService(r row) string {
	name := dataText(r.Document["ServiceName"])
	return name[strings.LastIndex(name, ".")+1:]
}

func gatewayEndpointInput(input map[string]any) error {
	for _, member := range []string{"ServiceName", "VpcId"} {
		if dataText(input[member]) == "" {
			return ec2Refusal("MissingParameter", "The request must contain the parameter %s.", member)
		}
	}
	if err := ec2Accepts(input, "CreateVpcEndpoint with the type Gateway", "VpcEndpointType", "VpcId", "ServiceName", "PolicyDocument", "RouteTableIds", "ClientToken", "TagSpecifications"); err != nil {
		return err
	}
	return gatewayEndpointPolicy(input["PolicyDocument"])
}

func gatewayEndpointPolicy(sent any) error {
	if sent == nil {
		return nil
	}
	text := dataText(sent)
	var policy struct{ Statement []struct{ Effect string } }
	if len(text) > gatewayPolicyLimit || !uniqueGroupJSON([]byte(text)) || json.Unmarshal([]byte(text), &policy) != nil || len(policy.Statement) == 0 ||
		slices.ContainsFunc(policy.Statement, func(s struct{ Effect string }) bool { return s.Effect != "Allow" && s.Effect != "Deny" }) {
		return ec2Refusal("InvalidPolicyDocument", "PolicyDocument must be a JSON policy of at most %d characters with a list of statements, each with the Effect Allow or Deny.", gatewayPolicyLimit)
	}
	return nil
}

// gatewayEndpointPlace completes a new gateway endpoint.
func (q *request) gatewayEndpointPlace(tx *sql.Tx, r *row) error {
	region, service, _ := strings.Cut(strings.TrimPrefix(dataText(r.Document["ServiceName"]), gatewayServicePrefix), ".")
	if _, known := gatewayServices[service]; !known || region != q.region || r.Document["ServiceName"] != gatewayServicePrefix+region+"."+service {
		return ec2Refusal("InvalidServiceName", "The Vpc Endpoint Service '%s' does not exist as a gateway service.", clip(dataText(r.Document["ServiceName"])))
	}
	if _, err := ec2Native(tx, q.region, "VPC", dataText(r.Document["VpcId"]), "InvalidVpcID.NotFound"); err != nil {
		return err
	}
	r.Document["VpcEndpointType"], r.Document["State"] = gatewayEndpoint, plAvailable
	delete(r.Document, "RouteTableIds") // the request, before its checks
	if r.Document["PolicyDocument"] == nil {
		r.Document["PolicyDocument"] = gatewayEndpointAll
	}
	return q.gatewayEndpointTables(tx, r, crStrings(q.input["RouteTableIds"]), nil)
}

// gatewayEndpointReplace changes the policy and the route tables of an endpoint.
func (q *request) gatewayEndpointReplace(tx *sql.Tx, r *row) error {
	if err := ec2Accepts(q.input, "ModifyVpcEndpoint of a gateway endpoint", "VpcEndpointId", "ResetPolicy", "PolicyDocument", "AddRouteTableIds", "RemoveRouteTableIds"); err != nil {
		return err
	}
	policy, sent := q.input["PolicyDocument"]
	if q.input["ResetPolicy"] == true {
		if sent {
			return ec2Refusal("InvalidParameterCombination", "Send either ResetPolicy or PolicyDocument.")
		}
		policy, sent = gatewayEndpointAll, true
	}
	if sent {
		if err := gatewayEndpointPolicy(policy); err != nil {
			return err
		}
		r.Document["PolicyDocument"] = policy
	}
	return q.gatewayEndpointTables(tx, r, crStrings(q.input["AddRouteTableIds"]), crStrings(q.input["RemoveRouteTableIds"]))
}

// gatewayEndpointTables gives an endpoint its route tables. "You can't have
// multiple endpoint routes to the same service in a single route table".
func (q *request) gatewayEndpointTables(tx *sql.Tx, r *row, add, remove []string) error {
	tables, err := listedChange("route table", crStrings(r.Document["RouteTableIds"]), add, remove)
	if err != nil {
		return err
	}
	if len(tables) > ec2EachLimit {
		return &fault{kind: "limit", message: "The simulator allows at most 25 route tables of an endpoint."}
	}
	routes, err := EC2EndpointRoutes(tx, q.region)
	if err != nil {
		return err
	}
	edges, err := EC2EdgeAssociations(tx, q.region)
	if err != nil {
		return err
	}
	list := awsPrefixListID(q.region, gatewayEndpointService(*r))
	for _, id := range add {
		table, err := ec2Native(tx, q.region, "RouteTable", id, "InvalidRouteTableID.NotFound")
		if err != nil {
			return err
		}
		if table.VPCID != r.Document["VpcId"] {
			return invalid("The route table %s belongs to another VPC than the endpoint.", id)
		}
		if slices.ContainsFunc(edges, func(edge EC2EdgeAssociation) bool { return edge.RouteTable == id }) {
			return invalid("The route table %s is associated with an internet gateway, so it cannot have a route to an endpoint of a service.", id)
		}
		if slices.ContainsFunc(routes[id], func(route EC2EndpointRoute) bool { return route.PrefixList == list }) {
			return ec2Refusal("RouteAlreadyExists", "route table %s already has a route with destination-prefix-list-id %s", id, list)
		}
	}
	r.Document["RouteTableIds"] = toAny(tables)
	return nil
}

// EC2EndpointRoute is the route that a gateway endpoint gives its route tables.
type EC2EndpointRoute struct{ PrefixList, Endpoint string }

// EC2EndpointRoutes lists these routes of a Region by route table.
func EC2EndpointRoutes(db querier, region string) (map[string][]EC2EndpointRoute, error) {
	endpoints, err := gatewayEndpoints(db, region)
	out := map[string][]EC2EndpointRoute{}
	for _, r := range endpoints {
		for _, table := range crStrings(r.Document["RouteTableIds"]) {
			out[table] = append(out[table], EC2EndpointRoute{awsPrefixListID(region, gatewayEndpointService(r)), r.ID})
		}
	}
	return out, err
}

func gatewayEndpoints(db querier, region string) ([]row, error) {
	rows, err := listRegion(db, ec2Model, region, plEndpoint)
	return slices.DeleteFunc(rows, func(r row) bool { return !isGatewayEndpoint(r) }), err
}

// gatewayEndpointOf is a gateway endpoint of a VPC, or "".
func gatewayEndpointOf(db querier, region, vpc string) (string, error) {
	rows, err := gatewayEndpoints(db, region)
	for _, r := range rows {
		if r.Document["VpcId"] == vpc {
			return r.ID, nil
		}
	}
	return "", err
}

// forgetEndpointTable takes a deleted route table from the endpoints.
func forgetEndpointTable(tx *sql.Tx, region, table string) error {
	rows, err := gatewayEndpoints(tx, region)
	if err != nil {
		return err
	}
	for _, r := range rows {
		tables := crStrings(r.Document["RouteTableIds"])
		if !slices.Contains(tables, table) {
			continue
		}
		r.Document["RouteTableIds"] = toAny(slices.DeleteFunc(tables, func(id string) bool { return id == table }))
		if err := updateRow(tx, r); err != nil {
			return err
		}
	}
	return nil
}

// gatewayEndpointServiceOf is the service that a gateway endpoint leads to, or "".
func gatewayEndpointServiceOf(db querier, region, id string) (string, error) {
	r, err := findBy(db, ec2Model, region, plEndpoint, "", id, "id")
	if errors.Is(err, sql.ErrNoRows) || err == nil && !isGatewayEndpoint(r) {
		return "", nil
	}
	return dataText(r.Document["ServiceName"]), err
}
