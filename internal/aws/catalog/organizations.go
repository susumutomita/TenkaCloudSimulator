package catalog

import "errors"

var awsOrganizations = &Service{
	Model: "organizations", Title: "AWS Organizations", IAMPrefix: "organizations", Issues: []int{203},
	Resources: []*Resource{
		{Kind: "organization", Shape: "Organization", IDMember: "Id", ID: "name", Singleton: true, ARN: "arn:{partition}:organizations::{account}:organization/{id}", Limit: 1},
	}, Ops: []Op{
		{Name: "CreateOrganization", Kind: Create, Resource: "organization", Handle: organizationsWorkflow},
		{Name: "DescribeOrganization", Kind: Read, Resource: "organization", Handle: organizationsWorkflow},
		{Name: "DeleteOrganization", Kind: Delete, Resource: "organization", Handle: organizationsWorkflow},
		{Name: "ListRoots", Kind: List, Resource: "organization", Handle: organizationsWorkflow},
		{Name: "CreateOrganizationalUnit", Kind: Create, Resource: "organization", Handle: organizationsWorkflow},
		{Name: "DescribeOrganizationalUnit", Kind: Read, Resource: "organization", Lookup: "OrganizationalUnitId", Handle: organizationsWorkflow},
		{Name: "ListOrganizationalUnitsForParent", Kind: List, Resource: "organization", Handle: organizationsWorkflow},
		{Name: "DeleteOrganizationalUnit", Kind: Delete, Resource: "organization", Lookup: "OrganizationalUnitId", Handle: organizationsWorkflow},
		{Name: "CreateAccount", Kind: Create, Resource: "organization", Handle: organizationsWorkflow},
		{Name: "DescribeCreateAccountStatus", Kind: Read, Resource: "organization", Lookup: "CreateAccountRequestId", Handle: organizationsWorkflow},
		{Name: "ListAccounts", Kind: List, Resource: "organization", Handle: organizationsWorkflow},
		{Name: "DescribeAccount", Kind: Read, Resource: "organization", Lookup: "AccountId", Handle: organizationsWorkflow},
		{Name: "ListAccountsForParent", Kind: List, Resource: "organization", Handle: organizationsWorkflow},
		{Name: "ListParents", Kind: List, Resource: "organization", Handle: organizationsWorkflow},
		{Name: "ListChildren", Kind: List, Resource: "organization", Handle: organizationsWorkflow},
		{Name: "MoveAccount", Kind: Update, Resource: "organization", Lookup: "AccountId", Handle: organizationsWorkflow},
		{Name: "RemoveAccountFromOrganization", Kind: Delete, Resource: "organization", Lookup: "AccountId", Handle: organizationsWorkflow},
		{Name: "CreatePolicy", Kind: Create, Resource: "organization", Handle: organizationsWorkflow},
		{Name: "DescribePolicy", Kind: Read, Resource: "organization", Lookup: "PolicyId", Handle: organizationsWorkflow},
		{Name: "ListPolicies", Kind: List, Resource: "organization", Handle: organizationsWorkflow},
		{Name: "ListPoliciesForTarget", Kind: List, Resource: "organization", Handle: organizationsWorkflow},
		{Name: "ListTargetsForPolicy", Kind: List, Resource: "organization", Handle: organizationsWorkflow},
		{Name: "AttachPolicy", Kind: Update, Resource: "organization", Lookup: "PolicyId", Handle: organizationsWorkflow},
		{Name: "DetachPolicy", Kind: Update, Resource: "organization", Lookup: "PolicyId", Handle: organizationsWorkflow},
		{Name: "DeletePolicy", Kind: Delete, Resource: "organization", Lookup: "PolicyId", Handle: organizationsWorkflow},
	}, Bounds: []string{
		"One global ALL-features organization in us-east-1. The team management account is 000000000000. A native SQLite ledger records local account IDs, generation, membership and join/move/leave times. CreateAccount completes asynchronously. It creates no AWS subscription or cross-account IAM role. Explicit role names, billing access settings and tags are unsupported.",
		"The managed FullAWSAccess SCP initially attaches to every target. Up to 32 active members, 64 organizational units, five OU levels, 32 customer SCPs, five attachments per target, 256 account requests and 4,096 moves per organization. Page size 1–20. Paginated reads are scoped to the authenticated caller and query.",
		"The host may bind an existing exercise principal to a member address for DescribeOrganization and self DescribeAccount. These calls require IAM and SCP permission at the root, each OU and the account. Management is exempt. See docs/aws-organizations.md for the bounded SCP syntax and unsupported cross-service enforcement.",
	},
}

func organizationsWorkflow(q *request) (map[string]any, error) {
	if q.e.cfg.Organizations == nil {
		return nil, errors.New("Organizations provider is unavailable")
	}
	out, code, err := q.e.cfg.Organizations(q.ctx, q.principal, q.region, q.op.Name, q.input)
	if err == nil {
		return out, nil
	}
	if code == "" {
		return nil, err
	}
	if code == "AccessDeniedException" {
		return nil, &fault{kind: "denied", message: "Organizations access denied."}
	}
	return nil, Failure(code, err.Error())
}
