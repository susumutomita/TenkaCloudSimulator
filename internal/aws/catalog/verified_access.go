package catalog

// AWS Verified Access, part of the EC2 API.
// https://docs.aws.amazon.com/verified-access/latest/ug/what-is-verified-access.html

var verifiedAccessResources = []*Resource{
	{Kind: "verifiedAccessInstance", Shape: "VerifiedAccessInstance", ARN: "arn:{partition}:ec2:{region}:{account}:verified-access-instance/{id}",
		IDMember: "VerifiedAccessInstanceId", ID: "hex:17:vai-", Missing: "InvalidVerifiedAccessInstanceId.NotFound", TagOnCreate: "CreateTags", Limit: 5,
		Aliases:  map[string]string{"FIPSEnabled": "FipsEnabled"},
		Generate: map[string]any{"CreationTime": "$now", "LastUpdatedTime": "$now", "FipsEnabled": false}},
}

var verifiedAccessOps = []Op{
	{Name: "CreateVerifiedAccessInstance", Kind: Create, Resource: "verifiedAccessInstance", Check: verifiedAccessInstanceInput},
	ec2Describe("DescribeVerifiedAccessInstances", "verifiedAccessInstance", "VerifiedAccessInstanceIds", map[string]string{"verified-access-instance-id": "VerifiedAccessInstanceId"}),
	{Name: "DeleteVerifiedAccessInstance", Kind: Delete, Resource: "verifiedAccessInstance", Lookup: "VerifiedAccessInstanceId", Accept: []string{"ClientToken"}},
}

func verifiedAccessInstanceInput(input map[string]any) error {
	if _, sent := input["CidrEndpointsCustomSubDomain"]; sent {
		return &fault{kind: "unsupported", message: "CidrEndpointsCustomSubDomain needs name servers that answer for the subdomain, which the simulator does not have."}
	}
	return nil
}
