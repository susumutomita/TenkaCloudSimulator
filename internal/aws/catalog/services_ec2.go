package catalog

import "slices"

// ec2Networking declares the EC2 operations that the catalog engine serves. The
// AWS gateway serves the other implemented EC2 operations (VPCs, subnets,
// security groups, routes, volumes and snapshots) and hands these over, so one
// operation is declared in one place only. Each group of resources has its own
// file; a new group is one line in Resources and one in Ops.
var ec2Networking = &Service{
	Model: ec2Model, Title: "Amazon EC2 networking", IAMPrefix: "ec2", Issues: []int{247, 248, 291, 292},
	Resources: slices.Concat(verifiedAccessResources, privateLinkResources, vpnResources, transitGatewayResources, prefixListResources, dhcpOptionsResources, subnetReservationResources, eniResources, elasticIPResources, sgRuleResources, natGatewayResources, egressGatewayResources, peeringResources, flowLogResources),
	Ops:       slices.Concat(verifiedAccessOps, privateLinkOps, vpnOps, transitGatewayOps, ec2TagOps, vpcCIDROps, prefixListOps, dhcpOptionsOps, subnetReservationOps, eniOps, elasticIPOps, sgRuleOps, natGatewayOps, egressGatewayOps, peeringOps, flowLogOps, gatewayEndpointOps),
	Questions: []Question{{Path: ec2RoutePath, Op: "SearchTransitGatewayRoutes", Required: []string{"subnet", "destination"}, Answer: (*request).ec2Route}},
	Bounds: slices.Concat([]string{
		"These operations are declared here; the other EC2 operations that the simulator serves (VPCs, subnets, security groups, routes, EBS volumes and snapshots) are listed under ec2, and every remaining one returns UnsupportedOperation.",
		"CreateTags and DeleteTags also change the tags of these kinds, of at most 100 resources in one request: when one resource refuses the change, none is changed. DescribeTags lists the tags of every EC2 resource of the simulator; tag:<key> selects the tags with that key and value, not the other tags of their resources.",
		"AWS PrivateLink connects interface endpoints to endpoint services in front of local Network Load Balancers. An available endpoint carries requests on /_privatelink/{region}/{vpc-endpoint-id}/{port}/{path}; it has no network interface, no private DNS and no endpoint policy, and there are no endpoints of AWS services.",
		"AWS Verified Access stores instances, trust providers, groups and endpoints with their Cedar policies. It contacts no trust provider and serves no traffic, so an endpoint stays pending; the client secret of an OIDC provider is discarded. The operator can evaluate one described request against the policies of an endpoint with POST /_simulator/v1/verified-access/evaluations.",
		"DryRun of these operations makes every check of the request, commits nothing and answers DryRunOperation (HTTP 412).",
		"A request has at most 50 filters with 200 values together and 255 characters in a value, as in AWS, and at most 1,000 characters in its values with wildcards together, a limit of the simulator.",
	}, vpnBounds, transitGatewayBounds, vpcCIDRBounds, prefixListBounds, dhcpOptionsBounds, subnetReservationBounds, eniBounds, elasticIPBounds, sgRuleBounds, natGatewayBounds, egressGatewayBounds, peeringBounds, flowLogBounds, gatewayEndpointBounds),
}

// ec2Describe is a Describe operation of an EC2 kind. The service authorization
// reference gives these actions no resource type, so they are authorized on *.
func ec2Describe(name, resource, ids string, filters map[string]string) Op {
	return Op{Name: name, Kind: List, Resource: resource, Names: ids, Filters: filters, ListRequiresWildcard: true}
}
