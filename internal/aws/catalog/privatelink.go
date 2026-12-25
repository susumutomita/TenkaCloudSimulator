package catalog

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// AWS PrivateLink, part of the EC2 API: endpoint services in front of local
// Network Load Balancers, the principals that may connect to them, and interface
// endpoints. The endpoint is the only record of a connection: accepting,
// rejecting and listing connections read and change the endpoint itself, so its
// two official descriptions cannot disagree.
// https://docs.aws.amazon.com/vpc/latest/privatelink/concepts.html
const (
	plService       = "vpcEndpointService"
	plPermission    = "vpcEndpointServicePermission"
	plEndpoint      = "vpcEndpoint"
	plPending       = "pendingAcceptance"
	plAvailable     = "available"
	plRejected      = "rejected"
	plTrafficPrefix = "/_privatelink/"
)

var privateLinkResources = []*Resource{
	{Kind: plService, Shape: "ServiceConfiguration", ARN: "arn:{partition}:ec2:{region}:{account}:vpc-endpoint-service/{id}",
		IDMember: "ServiceId", ID: "hex:17:vpce-svc-", Missing: "InvalidVpcEndpointServiceId.NotFound", TagOnCreate: "CreateTags", Limit: 20,
		Beside: []string{"Owner", "ServiceRegion", "VpcEndpointPolicySupported"},
		Generate: map[string]any{"ServiceState": "Available", "ServiceType": []any{map[string]any{"ServiceType": "Interface"}}, "SupportedIpAddressTypes": []any{"ipv4"},
			"AcceptanceRequired": true, "ManagesVpcEndpoints": false, "Owner": "$account", "ServiceRegion": "$region", "VpcEndpointPolicySupported": false}},
	{Kind: plPermission, Shape: "AllowedPrincipal", ARN: "arn:{partition}:ec2:{region}:{account}:vpc-endpoint-service-permission/{id}",
		IDMember: "ServicePermissionId", ID: "hex:17:vpce-svc-perm-", Missing: "InvalidParameterValue", Limit: 50,
		Parent: plService, ParentMember: "ServiceId"},
	{Kind: plEndpoint, Shape: "VpcEndpoint", ARN: "arn:{partition}:ec2:{region}:{account}:vpc-endpoint/{id}",
		IDMember: "VpcEndpointId", ID: "hex:17:vpce-", Missing: "InvalidVpcEndpointId.NotFound", TagOnCreate: "CreateTags", Limit: 50,
		// A connection names its service and itself; both stay with the endpoint.
		Beside: []string{"ServiceId", "VpcEndpointConnectionId", "VpcEndpointRegion"},
		Generate: map[string]any{"CreationTimestamp": "$now", "OwnerId": "$account", "IpAddressType": "ipv4", "PrivateDnsEnabled": false, "RequesterManaged": false,
			"ServiceRegion": "$region", "VpcEndpointRegion": "$region"},
		ProjectResponse: func(document map[string]any) {
			document["VpcEndpointOwner"], document["VpcEndpointState"] = document["OwnerId"], document["State"]
		}},
}

var privateLinkOps = []Op{
	{Name: "CreateVpcEndpointServiceConfiguration", Kind: Create, Resource: plService, Check: plServiceInput, Record: (*request).plServiceChanged},
	ec2Describe("DescribeVpcEndpointServiceConfigurations", plService, "ServiceIds", map[string]string{"service-name": "ServiceName", "service-id": "ServiceId",
		"service-state": "ServiceState", "supported-ip-address-types": "SupportedIpAddressTypes[]"}),
	{Name: "ModifyVpcEndpointServiceConfiguration", Kind: Update, Resource: plService, Lookup: "ServiceId", Fields: []string{"AcceptanceRequired"}, Accept: []string{"AddNetworkLoadBalancerArns", "RemoveNetworkLoadBalancerArns"},
		Record: (*request).plServiceChanged},
	{Name: "DeleteVpcEndpointServiceConfigurations", Kind: Delete, Resource: plService, Lookup: "ServiceIds", Handle: (*request).plDeleteServices, Described: true},
	{Name: "DescribeVpcEndpointServicePermissions", Kind: List, Resource: plPermission, Parent: "ServiceId", AuthorizeParent: true, Filters: map[string]string{"principal": "Principal", "principal-type": "PrincipalType"}},
	{Name: "ModifyVpcEndpointServicePermissions", Kind: Native, Handle: (*request).plModifyPermissions},
	{Name: "DescribeVpcEndpointServices", Kind: List, Resource: plService, Names: "ServiceNames", ListRequiresWildcard: true, Element: "ServiceDetail", ListValue: "ServiceName",
		Filters: map[string]string{"owner": "Owner", "service-name": "ServiceName", "service-region": "ServiceRegion", "service-type": "ServiceType[].ServiceType", "supported-ip-address-types": "SupportedIpAddressTypes[]"},
		Handle:  (*request).plServices},
	{Name: "CreateVpcEndpoint", Kind: Create, Resource: plEndpoint, Check: plEndpointInput, Accept: []string{"SecurityGroupIds"}, AuthorizeEach: (*request).plEndpointARNs, Record: (*request).plConnect},
	ec2Describe("DescribeVpcEndpoints", plEndpoint, "VpcEndpointIds", map[string]string{"ip-address-type": "IpAddressType", "service-name": "ServiceName", "service-region": "ServiceRegion",
		"vpc-id": "VpcId", "vpc-endpoint-id": "VpcEndpointId", "vpc-endpoint-state": "State", "vpc-endpoint-type": "VpcEndpointType"}),
	{Name: "ModifyVpcEndpoint", Kind: Update, Resource: plEndpoint, Lookup: "VpcEndpointId", Accept: []string{"AddSubnetIds", "RemoveSubnetIds", "AddSecurityGroupIds", "RemoveSecurityGroupIds", "PolicyDocument", "ResetPolicy", "AddRouteTableIds", "RemoveRouteTableIds"},
		Check: plEndpointChange, AuthorizeEach: (*request).plEndpointARNs, Record: (*request).plReplace},
	{Name: "DeleteVpcEndpoints", Kind: Delete, Resource: plEndpoint, Lookup: "VpcEndpointIds", Handle: (*request).plDeleteEndpoints, Described: true},
	{Name: "DescribeVpcEndpointConnections", Kind: List, Resource: plEndpoint, ListRequiresWildcard: true, Element: "VpcEndpointConnection",
		Filters: map[string]string{"ip-address-type": "IpAddressType", "service-id": "ServiceId", "vpc-endpoint-owner": "OwnerId", "vpc-endpoint-region": "VpcEndpointRegion",
			"vpc-endpoint-state": "State", "vpc-endpoint-id": "VpcEndpointId"},
		// A rejected endpoint outlives the service that rejected it.
		Keep:   func(_, document map[string]any) bool { return document["ServiceId"] != nil },
		Handle: (*request).plConnections},
	{Name: "AcceptVpcEndpointConnections", Kind: Native, Handle: func(q *request) (map[string]any, error) { return q.plDecide(plAvailable, plPending) }},
	{Name: "RejectVpcEndpointConnections", Kind: Native, Handle: func(q *request) (map[string]any, error) { return q.plDecide(plRejected, plPending, plAvailable) }},
}

func plServiceInput(input map[string]any) error {
	for member, reason := range map[string]string{
		"GatewayLoadBalancerArns": "the simulator has no Gateway Load Balancer",
		"PrivateDnsName":          "a private DNS name needs a verified public domain",
		"SupportedRegions":        "an endpoint reaches services of its own Region only",
	} {
		if _, sent := input[member]; sent {
			return &fault{kind: "unsupported", message: member + " is not supported: " + reason + "."}
		}
	}
	if types, sent := input["SupportedIpAddressTypes"]; sent && !slices.Equal(crStrings(types), []string{"ipv4"}) {
		return &fault{kind: "unsupported", message: "Only the ipv4 address type is simulated."}
	}
	if len(crStrings(input["NetworkLoadBalancerArns"])) == 0 {
		return &fault{kind: "validation", code: "MissingParameter", message: "The request must contain the parameter NetworkLoadBalancerArns."}
	}
	return nil
}

// plServiceChanged completes a new or changed endpoint service: its load
// balancers exist, are of type network and serve no other service, and the
// Availability Zones of the service are theirs.
func (q *request) plServiceChanged(tx *sql.Tx, r *row) error {
	network, err := q.ec2Network()
	if err != nil {
		return err
	}
	current := crStrings(r.Document["NetworkLoadBalancerArns"])
	add, remove := crStrings(q.input["AddNetworkLoadBalancerArns"]), crStrings(q.input["RemoveNetworkLoadBalancerArns"])
	if q.op.Kind == Create {
		current, add = nil, current
		name := "com.amazonaws.vpce." + q.region + "." + r.ID
		r.Name, r.Document["ServiceName"] = name, name
	}
	if len(remove) > 0 {
		if connected, err := plConnected(tx, *r); err != nil {
			return err
		} else if connected {
			return &fault{kind: "dependents", code: "ExistingVpcEndpointConnections", message: "Endpoints are connected to " + r.ID + "; its load balancers cannot be removed."}
		}
	}
	arns, err := ec2Listed("Network Load Balancer", current, add, remove)
	if err != nil {
		return err
	}
	zones := map[string]bool{}
	for _, arn := range arns {
		balancer, err := network.LoadBalancer(q.ctx, tx, q.region, arn)
		if err != nil {
			return ec2Problem(err)
		}
		if balancer.Type != "network" {
			return invalid("%s is not a Network Load Balancer.", clip(arn))
		}
		for _, zone := range balancer.Zones {
			zones[zone] = true
		}
	}
	r.Document["NetworkLoadBalancerArns"], r.Document["AvailabilityZones"] = toAny(arns), toAny(slices.Sorted(maps.Keys(zones)))
	return ec2Problem(network.Refer(q.ctx, tx, r.ARN, q.region, arns, nil))
}

// plEndpoints lists the endpoints connected to a service, or once connected to it.
func plEndpoints(tx *sql.Tx, service row) ([]row, error) {
	rows, err := list(tx, ec2Model, service.Region, plEndpoint, "")
	return slices.DeleteFunc(rows, func(r row) bool { return r.Document["ServiceId"] != service.ID }), err
}

func plConnected(tx *sql.Tx, service row) (bool, error) {
	rows, err := plEndpoints(tx, service)
	return slices.ContainsFunc(rows, func(r row) bool { return r.Document["State"] != plRejected }), err
}

func (q *request) plDeleteServices() (map[string]any, error) {
	if err := q.plAuthorize(q.ec2KindARNs("vpc-endpoint-service", crStrings(q.input["ServiceIds"])...)); err != nil {
		return nil, err
	}
	network, err := q.ec2Network()
	if err != nil {
		return nil, err
	}
	return q.ec2Each("ServiceIds", q.resource(), func(tx *sql.Tx, r row) error {
		endpoints, err := plEndpoints(tx, r)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(endpoints, func(e row) bool { return e.Document["State"] != plRejected }) {
			return &fault{kind: "dependents", code: "ExistingVpcEndpointConnections", message: "Endpoints are connected to " + r.ID + "; reject the connections or delete the endpoints first."}
		}
		for _, endpoint := range endpoints {
			delete(endpoint.Document, "ServiceId")
			if err := updateRow(tx, endpoint); err != nil {
				return err
			}
		}
		if err := deleteChildren(tx, ec2Model, r.Region, r.ID, []string{plPermission}); err != nil {
			return err
		}
		if err := network.Refer(q.ctx, tx, r.ARN, q.region, nil, nil); err != nil {
			return err
		}
		return deleteRow(tx, r)
	})
}

func (q *request) plAuthorize(arns []string) error {
	for _, arn := range arns {
		if err := q.authorizeAction("ec2:"+q.op.Name, arn); err != nil {
			return err
		}
	}
	return nil
}

// plPrincipal is a principal that can act in the simulator: everyone, the
// account, or a user or role of it.
var plPrincipal = regexp.MustCompile(`^(?:\*|arn:aws:iam::([0-9]{12}):(root|(?:user|role)/[\w+=,.@-]{1,64}))$`)

func (q *request) plPrincipalType(principal string) (string, error) {
	found := plPrincipal.FindStringSubmatch(principal)
	switch {
	case found == nil:
		return "", invalid("%s is not a supported principal; use *, or the ARN of the account root, a user or a role.", clip(principal))
	case principal == "*":
		return "All", nil
	case found[1] != q.e.cfg.Account:
		return "", &fault{kind: "unsupported", message: "The simulator has one account, " + q.e.cfg.Account + "; a principal of another account could never connect."}
	case found[2] == "root":
		return "Account", nil
	case strings.HasPrefix(found[2], "user/"):
		return "User", nil
	}
	return "Role", nil
}

func (q *request) plModifyPermissions() (map[string]any, error) {
	add, remove := crStrings(q.input["AddAllowedPrincipals"]), crStrings(q.input["RemoveAllowedPrincipals"])
	id := dataText(q.input["ServiceId"])
	if err := q.plAuthorize(q.ec2KindARNs("vpc-endpoint-service", id)); err != nil {
		return nil, err
	}
	if n := len(add) + len(remove); n == 0 || n > ec2EachLimit {
		return nil, invalid("Name 1 to %d principals to add or remove.", ec2EachLimit)
	}
	res := q.b.spec.resource(plPermission)
	added := []any{}
	err := q.commit(func(tx *sql.Tx) error {
		service, err := q.plServiceRow(tx, id)
		if err != nil {
			return err
		}
		for _, principal := range add {
			kind, err := q.plPrincipalType(principal)
			if err != nil {
				return err
			}
			if _, err := findBy(tx, ec2Model, q.region, plPermission, id, principal, "name"); err == nil {
				continue // It is allowed already.
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			permission := newID(res.ID, "")
			document := map[string]any{"ServicePermissionId": permission, "ServiceId": id, "Principal": principal, "PrincipalType": kind}
			r := row{Service: ec2Model, Region: q.region, Kind: plPermission, Parent: id, ID: permission, Name: principal, ARN: q.formatARN(res, permission, "", &service), Document: document, Tags: map[string]string{}}
			if err := insertNewResource(tx, res, &r, &service); err != nil {
				return err
			}
			added = append(added, document)
		}
		for _, principal := range remove {
			r, err := findBy(tx, ec2Model, q.region, plPermission, id, principal, "name")
			if errors.Is(err, sql.ErrNoRows) {
				return invalid("%s is not an allowed principal of %s.", clip(principal), id)
			} else if err != nil {
				return err
			}
			if err := deleteRow(tx, r); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.ec2Answer(map[string]any{"AddedPrincipals": added, "ReturnValue": true}), nil
}

func (q *request) plServiceRow(tx *sql.Tx, id string) (row, error) {
	service, err := findBy(tx, ec2Model, q.region, plService, "", id, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, &fault{kind: "notfound", code: "InvalidVpcEndpointServiceId.NotFound", message: "The VPC endpoint service " + clip(id) + " does not exist."}
	}
	return service, err
}

// plServices lists the endpoint services of the Region. The simulator has one
// account, which owns them all; no AWS service has a local endpoint.
func (q *request) plServices() (map[string]any, error) {
	out, err := q.list()
	var f *fault
	if errors.As(err, &f) && f.kind == "notfound" {
		f.code = "InvalidServiceName"
	}
	return out, err
}

func plEndpointInput(input map[string]any) error {
	if kind := input["VpcEndpointType"]; kind == nil || kind == gatewayEndpoint {
		return gatewayEndpointInput(input)
	}
	for member := range input {
		if !slices.Contains([]string{"VpcEndpointType", "VpcId", "ServiceName", "SubnetIds", "SecurityGroupIds", "IpAddressType", "PrivateDnsEnabled", "ClientToken", "TagSpecifications"}, member) {
			return &fault{kind: "unsupported", message: member + " of CreateVpcEndpoint is not supported by the simulator."}
		}
	}
	if input["VpcEndpointType"] != "Interface" {
		return &fault{kind: "unsupported", message: "Only the types Interface and Gateway of VpcEndpointType are simulated."}
	}
	if kind, sent := input["IpAddressType"]; sent && kind != "ipv4" {
		return &fault{kind: "unsupported", message: "Only the ipv4 address type is simulated."}
	}
	if input["PrivateDnsEnabled"] == true {
		return &fault{kind: "unsupported", message: "PrivateDnsEnabled needs the private DNS name of the service, which the simulator does not have."}
	}
	for _, member := range []string{"ServiceName", "SubnetIds", "SecurityGroupIds"} {
		if dataText(input[member]) == "" && len(crStrings(input[member])) == 0 {
			return &fault{kind: "validation", code: "MissingParameter", message: "The request must contain the parameter " + member + "; a simulator VPC has no default subnet or security group."}
		}
	}
	return nil
}

// plInterfaceMembers are the members that change an interface endpoint.
var plInterfaceMembers = []string{"VpcEndpointId", "AddSubnetIds", "RemoveSubnetIds", "AddSecurityGroupIds", "RemoveSecurityGroupIds"}

func plEndpointChange(input map[string]any) error {
	for member := range input {
		if !slices.Contains(append(plInterfaceMembers, "PolicyDocument", "ResetPolicy", "AddRouteTableIds", "RemoveRouteTableIds"), member) {
			return &fault{kind: "unsupported", message: member + " of ModifyVpcEndpoint is not supported by the simulator."}
		}
	}
	return nil
}

// plEndpointARNs are the resources that the service authorization reference
// lists for CreateVpcEndpoint and ModifyVpcEndpoint.
func (q *request) plEndpointARNs() []string {
	arns := q.ec2KindARNs("vpc-endpoint", "*")
	if id := dataText(q.input["VpcEndpointId"]); id != "" {
		arns = q.ec2KindARNs("vpc-endpoint", id)
	}
	if vpc := dataText(q.input["VpcId"]); vpc != "" {
		arns = append(arns, q.ec2KindARNs("vpc", vpc)...)
	}
	for _, member := range []string{"SubnetIds", "AddSubnetIds", "RemoveSubnetIds"} {
		arns = append(arns, q.ec2KindARNs("subnet", crStrings(q.input[member])...)...)
	}
	for _, member := range []string{"SecurityGroupIds", "AddSecurityGroupIds", "RemoveSecurityGroupIds"} {
		arns = append(arns, q.ec2KindARNs("security-group", crStrings(q.input[member])...)...)
	}
	for _, member := range []string{"RouteTableIds", "AddRouteTableIds", "RemoveRouteTableIds"} {
		arns = append(arns, q.ec2KindARNs("route-table", crStrings(q.input[member])...)...)
	}
	return arns
}

// plConnect makes a new endpoint request a connection to its service. "By
// default, your endpoint service is not available to service consumers": the
// caller must be an allowed principal.
func (q *request) plConnect(tx *sql.Tx, r *row) error {
	if kind := r.Document["VpcEndpointType"]; kind == nil || kind == gatewayEndpoint {
		return q.gatewayEndpointPlace(tx, r)
	}
	service, err := findBy(tx, ec2Model, q.region, plService, "", dataText(r.Document["ServiceName"]), "name")
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	allowed := false
	if err == nil {
		permissions, err := list(tx, ec2Model, q.region, plPermission, service.ID)
		if err != nil {
			return err
		}
		allowed = slices.ContainsFunc(permissions, func(p row) bool { return latticeCallerIs(p.Name, q.e.cfg.Account, q.principal) })
	}
	if !allowed {
		return &fault{kind: "notfound", code: "InvalidServiceName", message: "The Vpc Endpoint Service '" + clip(dataText(r.Document["ServiceName"])) + "' does not exist, or the caller is not one of its allowed principals."}
	}
	connection := newID("hex:17:vpce-con-", "")
	label := newID("alnum:8", "")
	r.Document["State"] = plAvailable
	if service.Document["AcceptanceRequired"] == true {
		r.Document["State"] = plPending
	}
	r.Document["ServiceId"], r.Document["VpcEndpointConnectionId"] = service.ID, connection
	r.Document["DnsEntries"] = []any{map[string]any{"DnsName": r.ID + "-" + label + "." + service.ID + "." + q.region + ".vpce.simulator.invalid"}}
	return q.plPlace(tx, r, service, crStrings(r.Document["SubnetIds"]), crStrings(q.input["SecurityGroupIds"]))
}

// plReplace changes the subnets and security groups of an endpoint.
func (q *request) plReplace(tx *sql.Tx, r *row) error {
	if isGatewayEndpoint(*r) {
		return q.gatewayEndpointReplace(tx, r)
	}
	if err := ec2Accepts(q.input, "ModifyVpcEndpoint of an interface endpoint", plInterfaceMembers...); err != nil {
		return err
	}
	if r.Document["State"] == plRejected {
		return &fault{kind: "conflict", code: "InvalidState", message: "The endpoint " + r.ID + " is rejected; delete it and create another."}
	}
	service, err := q.plServiceRow(tx, dataText(r.Document["ServiceId"]))
	if err != nil {
		return err
	}
	subnets, err := ec2Listed("subnet", crStrings(r.Document["SubnetIds"]), crStrings(q.input["AddSubnetIds"]), crStrings(q.input["RemoveSubnetIds"]))
	if err != nil {
		return err
	}
	var groups []string
	for _, id := range refItems(r.Document, "Groups[].GroupId") {
		groups = append(groups, dataText(id))
	}
	if groups, err = ec2Listed("security group", groups, crStrings(q.input["AddSecurityGroupIds"]), crStrings(q.input["RemoveSecurityGroupIds"])); err != nil {
		return err
	}
	return q.plPlace(tx, r, service, subnets, groups)
}

// plPlace puts an endpoint into subnets of its VPC, each in an Availability Zone
// of the service. It creates no network interface, so it reports none.
func (q *request) plPlace(tx *sql.Tx, r *row, service row, subnets, groups []string) error {
	network, err := q.ec2Network()
	if err != nil {
		return err
	}
	placement, err := network.Place(q.ctx, tx, q.region, dataText(r.Document["VpcId"]), subnets, groups)
	if err != nil {
		return ec2Problem(err)
	}
	zones := crStrings(service.Document["AvailabilityZones"])
	for _, subnet := range subnets {
		if !slices.Contains(zones, placement.Zones[subnet]) {
			return &fault{kind: "validation", code: "InvalidParameter", message: "The VPC endpoint service " + dataText(service.Document["ServiceName"]) + " does not support the availability zone of the subnet: " + subnet + "."}
		}
	}
	wire := []any{}
	for _, group := range groups {
		wire = append(wire, map[string]any{"GroupId": group, "GroupName": placement.Groups[group]})
	}
	r.Document["SubnetIds"], r.Document["Groups"] = toAny(subnets), wire
	return ec2Problem(network.Refer(q.ctx, tx, r.ARN, q.region, nil, slices.Concat(subnets, groups)))
}

func (q *request) plDeleteEndpoints() (map[string]any, error) {
	if err := q.plAuthorize(q.ec2KindARNs("vpc-endpoint", crStrings(q.input["VpcEndpointIds"])...)); err != nil {
		return nil, err
	}
	network, err := q.ec2Network()
	if err != nil {
		return nil, err
	}
	return q.ec2Each("VpcEndpointIds", q.resource(), func(tx *sql.Tx, r row) error {
		if err := network.Refer(q.ctx, tx, r.ARN, q.region, nil, nil); err != nil {
			return err
		}
		return deleteRow(tx, r)
	})
}

// plConnections describes endpoints as the owner of the service sees them. The
// tags of an endpoint are not tags of its connection.
func (q *request) plConnections() (map[string]any, error) {
	for _, filter := range q.filters {
		if strings.HasPrefix(filter.Name, "tag") {
			return nil, invalid("DescribeVpcEndpointConnections has no filter '%s'.", clip(filter.Name))
		}
	}
	out, err := q.list()
	items, _ := out["VpcEndpointConnections"].([]any)
	for _, item := range items {
		if connection, ok := item.(map[string]any); ok {
			delete(connection, "tagSet")
		}
	}
	return out, err
}

// plDecide accepts or rejects connections to one service. "The service provider
// can also reject a connection after it is available for use."
func (q *request) plDecide(next string, from ...string) (map[string]any, error) {
	id := dataText(q.input["ServiceId"])
	if err := q.plAuthorize(q.ec2KindARNs("vpc-endpoint-service", id)); err != nil {
		return nil, err
	}
	return q.ec2Each("VpcEndpointIds", q.b.spec.resource(plEndpoint), func(tx *sql.Tx, r row) error {
		service, err := q.plServiceRow(tx, id)
		if err != nil {
			return err
		}
		if r.Document["ServiceId"] != service.ID {
			return &fault{kind: "notfound", code: "InvalidVpcEndpointId.NotFound", message: "The endpoint " + r.ID + " is not connected to " + service.ID + "."}
		}
		if !slices.Contains(from, dataText(r.Document["State"])) {
			return &fault{kind: "conflict", code: "InvalidState", message: "The endpoint " + r.ID + " is " + dataText(r.Document["State"]) + "."}
		}
		r.Document["State"] = next
		return updateRow(tx, r)
	})
}

// IsPrivateLinkTraffic reports whether a request is for ServePrivateLink.
func IsPrivateLinkTraffic(r *http.Request) bool {
	return strings.HasPrefix(r.URL.Path, plTrafficPrefix)
}

// ServePrivateLink is the local data path of interface endpoints, on the
// simulator's own listener: /_privatelink/{region}/{vpc-endpoint-id}/{port}/{path}.
// The token of the simulator authenticates the caller. AWS defines no IAM action
// for the traffic of an interface endpoint: who may connect is decided when the
// endpoint is created and accepted.
func (e *Engine) ServePrivateLink(w http.ResponseWriter, r *http.Request) {
	refuse := func(status int, reason string) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Simulator-PrivateLink-Reason", reason)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(strconv.Itoa(status) + " " + http.StatusText(status) + "\n"))
	}
	parts := strings.SplitN(strings.TrimPrefix(r.URL.EscapedPath(), plTrafficPrefix), "/", 4)
	if len(parts) < 3 {
		refuse(http.StatusNotFound, "Use /_privatelink/{region}/{vpc-endpoint-id}/{port}/{path}.")
		return
	}
	port, err := strconv.Atoi(parts[2])
	selected := r.Header.Get("X-Simulator-Region")
	if err != nil || port < 1 || port > 65535 || strconv.Itoa(port) != parts[2] || selected != "" && selected != parts[0] || !slices.Contains(e.cfg.Regions, parts[0]) {
		refuse(http.StatusNotFound, "The port is not valid, or the Region is unknown or differs from the Region of the request.")
		return
	}
	balancer, status, reason := e.plRoute(r.Context(), parts[0], parts[1])
	if status == 0 {
		status, reason = e.cfg.EC2.Forward(w, r, parts[0], balancer, port, "/"+strings.Join(parts[3:], ""))
	}
	if status != 0 {
		refuse(status, reason)
	}
}

// plRoute reads, in one snapshot, the load balancer that an endpoint reaches: of
// those of its service, the first in an Availability Zone of the endpoint. AWS
// takes one of them at random.
func (e *Engine) plRoute(ctx context.Context, region, id string) (string, int, string) {
	const unreadable = "The endpoint state could not be read."
	if e.cfg.EC2 == nil {
		return "", http.StatusNotImplemented, "This simulator composition has no load balancers."
	}
	tx, err := e.store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", http.StatusInternalServerError, unreadable
	}
	defer tx.Rollback()
	endpoint, err := findBy(tx, ec2Model, region, plEndpoint, "", id, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return "", http.StatusNotFound, "The VPC endpoint does not exist in this Region."
	} else if err != nil {
		return "", http.StatusInternalServerError, unreadable
	}
	if isGatewayEndpoint(endpoint) {
		return "", http.StatusNotImplemented, "A gateway endpoint forwards nothing in the simulator."
	}
	if state := dataText(endpoint.Document["State"]); state != plAvailable {
		return "", http.StatusServiceUnavailable, "The VPC endpoint is " + state + ", not available."
	}
	service, err := findBy(tx, ec2Model, region, plService, "", dataText(endpoint.Document["ServiceId"]), "id")
	if err != nil {
		return "", http.StatusInternalServerError, unreadable
	}
	placement, err := e.cfg.EC2.Place(ctx, tx, region, dataText(endpoint.Document["VpcId"]), crStrings(endpoint.Document["SubnetIds"]), nil)
	if err != nil {
		return "", http.StatusInternalServerError, unreadable
	}
	zones := slices.Collect(maps.Values(placement.Zones))
	for _, arn := range crStrings(service.Document["NetworkLoadBalancerArns"]) {
		balancer, err := e.cfg.EC2.LoadBalancer(ctx, tx, region, arn)
		if err != nil {
			return "", http.StatusInternalServerError, unreadable
		}
		for _, zone := range balancer.Zones {
			if slices.Contains(zones, zone) {
				return arn, 0, ""
			}
		}
	}
	return "", http.StatusServiceUnavailable, "No load balancer of the service is in an Availability Zone of the endpoint."
}
