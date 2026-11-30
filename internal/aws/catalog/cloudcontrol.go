package catalog

import "errors"

// Cloud Control's resources belong to registered type handlers. Its own actions
// have no resource ARN and its request tokens are not catalog resource keys.
var cloudControl = &Service{
	Model: "cloudcontrol", Title: "AWS Cloud Control API", IAMPrefix: "cloudformation", Issues: []int{132},
	Ops: []Op{
		{Name: "CreateResource", Kind: Create, Handle: cloudControlOperation},
		{Name: "GetResource", Kind: Read, Lookup: "Identifier", Handle: cloudControlOperation},
		{Name: "ListResources", Kind: List, Handle: cloudControlOperation},
		{Name: "UpdateResource", Kind: Update, Lookup: "Identifier", Handle: cloudControlOperation},
		{Name: "DeleteResource", Kind: Delete, Lookup: "Identifier", Handle: cloudControlOperation},
		{Name: "GetResourceRequestStatus", Kind: Read, Lookup: "RequestToken", Handle: cloudControlOperation},
		{Name: "ListResourceRequests", Kind: List, Handle: cloudControlOperation},
		{Name: "CancelResourceRequest", Kind: Update, Lookup: "RequestToken", Handle: cloudControlOperation},
	},
	Bounds: []string{
		"AWS::SSM::Parameter accepts explicitly named Standard String parameters. The native SSM API shares the same values and versions. ListResources returns identifiers. GetResource omits write-only properties.",
		"Create, update and delete persist asynchronous work and its final status. A client token is retained for 36 hours and finished requests for seven days. The local history holds at most 1024 requests per team. Request history is scoped to its submitting principal and Region.",
		"Update supports RFC 6902 test, add and replace on /Value. Other resource types, roles, type versions, tag operations and resource model filters are outside this local handler. Cloud Control actions require wildcard IAM permission as well as the native permissions used by the selected handler.",
	},
}

func cloudControlOperation(q *request) (map[string]any, error) {
	if q.e.cfg.CloudControl == nil {
		return nil, errors.New("Cloud Control handler is unavailable")
	}
	result, code, err := q.e.cfg.CloudControl(q.ctx, q.principal, q.region, q.op.Name, q.input)
	if err == nil {
		return result, nil
	}
	if code == "AccessDeniedException" {
		return nil, &fault{kind: "denied", message: "Cloud Control access denied."}
	}
	if code != "" {
		return nil, Failure(code, err.Error())
	}
	return nil, err
}
