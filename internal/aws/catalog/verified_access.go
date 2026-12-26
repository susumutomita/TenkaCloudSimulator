package catalog

import (
	"database/sql"
	"errors"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// AWS Verified Access, part of the EC2 API: instances, trust providers, groups
// and endpoints. Their Cedar policies are in verified_access_policy.go. Nothing
// here contacts a trust provider or serves traffic.
// https://docs.aws.amazon.com/verified-access/latest/ug/what-is-verified-access.html
const (
	vaInstance = "verifiedAccessInstance"
	vaProvider = "verifiedAccessTrustProvider"
	vaGroup    = "verifiedAccessGroup"
	vaEndpoint = "verifiedAccessEndpoint"
)

// The default quotas of an account and Region are the limits.
// https://docs.aws.amazon.com/verified-access/latest/ug/verified-access-quotas.html
var verifiedAccessResources = []*Resource{
	{Kind: vaInstance, Shape: "VerifiedAccessInstance", ARN: "arn:{partition}:ec2:{region}:{account}:verified-access-instance/{id}",
		IDMember: "VerifiedAccessInstanceId", ID: "hex:17:vai-", Missing: "InvalidVerifiedAccessInstanceId.NotFound", TagOnCreate: "CreateTags", Limit: 5, InUse: "DependencyViolation",
		RefIDs:   map[string]string{"VerifiedAccessTrustProviders[].VerifiedAccessTrustProviderId": vaProvider},
		Aliases:  map[string]string{"FIPSEnabled": "FipsEnabled"},
		Generate: map[string]any{"CreationTime": "$now", "LastUpdatedTime": "$now", "FipsEnabled": false}},
	{Kind: vaProvider, Shape: "VerifiedAccessTrustProvider", ARN: "arn:{partition}:ec2:{region}:{account}:verified-access-trust-provider/{id}",
		IDMember: "VerifiedAccessTrustProviderId", ID: "hex:17:vatp-", Missing: "InvalidVerifiedAccessTrustProviderId.NotFound", TagOnCreate: "CreateTags", Limit: 15, InUse: "DependencyViolation",
		Generate: map[string]any{"CreationTime": "$now", "LastUpdatedTime": "$now", "SseSpecification": vaServiceKey}},
	{Kind: vaGroup, Shape: "VerifiedAccessGroup", ARN: "arn:{partition}:ec2:{region}:{account}:verified-access-group/{id}",
		IDMember: "VerifiedAccessGroupId", ID: "hex:17:vagr-", Missing: "InvalidVerifiedAccessGroupId.NotFound", TagOnCreate: "CreateTags", Limit: 10, InUse: "DependencyViolation",
		RefIDs: map[string]string{"VerifiedAccessInstanceId": vaInstance}, Beside: vaPolicyMembers, InitDocument: vaFirstPolicy,
		Generate: map[string]any{"CreationTime": "$now", "LastUpdatedTime": "$now", "Owner": "$account", "VerifiedAccessGroupArn": "$arn", "SseSpecification": vaServiceKey}},
	{Kind: vaEndpoint, Shape: "VerifiedAccessEndpoint", ARN: "arn:{partition}:ec2:{region}:{account}:verified-access-endpoint/{id}",
		IDMember: "VerifiedAccessEndpointId", ID: "hex:17:vae-", Missing: "InvalidVerifiedAccessEndpointId.NotFound", TagOnCreate: "CreateTags", Limit: 50,
		RefIDs: map[string]string{"VerifiedAccessGroupId": vaGroup}, Beside: vaPolicyMembers, InitDocument: vaFirstPolicy,
		// The endpoint never becomes active, because it never serves a request.
		Generate: map[string]any{"CreationTime": "$now", "LastUpdatedTime": "$now", "SseSpecification": vaServiceKey, "Status": map[string]any{"Code": "pending",
			"Message": "The simulator keeps this endpoint and evaluates its policies. It does not serve traffic."}}},
}

var vaServiceKey = map[string]any{"CustomerManagedKeyEnabled": false}

var (
	vaTouch  = []string{"LastUpdatedTime"}
	vaToken  = []string{"ClientToken"}
	vaGone   = map[string]any{"DeletionTime": "$now"}
	vaPolicy = []string{"PolicyEnabled", "PolicyDocument", "SseSpecification"}
)

var verifiedAccessOps = []Op{
	{Name: "CreateVerifiedAccessInstance", Kind: Create, Resource: vaInstance, Check: vaInstanceInput},
	ec2Describe("DescribeVerifiedAccessInstances", vaInstance, "VerifiedAccessInstanceIds", map[string]string{"verified-access-instance-id": "VerifiedAccessInstanceId"}),
	{Name: "ModifyVerifiedAccessInstance", Kind: Update, Resource: vaInstance, Lookup: "VerifiedAccessInstanceId", Accept: vaToken, Fields: []string{"Description"}, Touch: vaTouch, Check: vaInstanceInput},
	{Name: "DeleteVerifiedAccessInstance", Kind: Delete, Resource: vaInstance, Lookup: "VerifiedAccessInstanceId", Accept: vaToken, CheckDelete: vaDetached},

	{Name: "CreateVerifiedAccessTrustProvider", Kind: Create, Resource: vaProvider, Check: vaNewProvider},
	ec2Describe("DescribeVerifiedAccessTrustProviders", vaProvider, "VerifiedAccessTrustProviderIds", map[string]string{"verified-access-trust-provider-id": "VerifiedAccessTrustProviderId"}),
	{Name: "ModifyVerifiedAccessTrustProvider", Kind: Update, Resource: vaProvider, Lookup: "VerifiedAccessTrustProviderId", Accept: vaToken, Touch: vaTouch,
		Fields: []string{"Description", "OidcOptions", "NativeApplicationOidcOptions", "DeviceOptions", "SseSpecification"},
		Check:  func(input map[string]any) error { return vaDropSecrets(input, false) },
		Patch:  vaMerge("OidcOptions", "NativeApplicationOidcOptions", "DeviceOptions"),
		Merged: func(document, _ map[string]any) error { return vaProviderDocument(document) }, Record: (*request).vaProviderChanged},
	{Name: "DeleteVerifiedAccessTrustProvider", Kind: Delete, Resource: vaProvider, Lookup: "VerifiedAccessTrustProviderId", Accept: vaToken},
	{Name: "AttachVerifiedAccessTrustProvider", Kind: Native, Handle: func(q *request) (map[string]any, error) { return q.vaAttachment(vaAttach) }},
	{Name: "DetachVerifiedAccessTrustProvider", Kind: Native, Handle: func(q *request) (map[string]any, error) { return q.vaAttachment(vaDetach) }},

	{Name: "CreateVerifiedAccessGroup", Kind: Create, Resource: vaGroup, Check: vaPolicyInput, AuthorizeEach: (*request).vaARNs},
	vaWithin(ec2Describe("DescribeVerifiedAccessGroups", vaGroup, "VerifiedAccessGroupIds", map[string]string{"verified-access-group-id": "VerifiedAccessGroupId"}), "VerifiedAccessInstanceId"),
	{Name: "ModifyVerifiedAccessGroup", Kind: Update, Resource: vaGroup, Lookup: "VerifiedAccessGroupId", Accept: vaToken, Fields: []string{"Description", "VerifiedAccessInstanceId"}, Touch: vaTouch,
		AuthorizeEach: (*request).vaARNs, Record: (*request).vaGroupChanged},
	{Name: "GetVerifiedAccessGroupPolicy", Kind: Read, Resource: vaGroup, Lookup: "VerifiedAccessGroupId"},
	{Name: "ModifyVerifiedAccessGroupPolicy", Kind: Update, Resource: vaGroup, Edit: true, Lookup: "VerifiedAccessGroupId", Accept: vaToken, Fields: vaPolicy, Touch: vaTouch, Merged: vaPolicyDocument},
	{Name: "DeleteVerifiedAccessGroup", Kind: Delete, Resource: vaGroup, Lookup: "VerifiedAccessGroupId", Accept: vaToken, Set: vaGone},

	{Name: "CreateVerifiedAccessEndpoint", Kind: Create, Resource: vaEndpoint, Accept: []string{"EndpointDomainPrefix"}, Check: vaNewEndpoint, AuthorizeEach: (*request).vaARNs, Record: (*request).vaEndpointPlaced},
	vaWithin(ec2Describe("DescribeVerifiedAccessEndpoints", vaEndpoint, "VerifiedAccessEndpointIds", map[string]string{"verified-access-endpoint-id": "VerifiedAccessEndpointId"}), "VerifiedAccessInstanceId", "VerifiedAccessGroupId"),
	{Name: "ModifyVerifiedAccessEndpoint", Kind: Update, Resource: vaEndpoint, Lookup: "VerifiedAccessEndpointId", Accept: vaToken, Fields: []string{"Description", "VerifiedAccessGroupId", "LoadBalancerOptions"}, Touch: vaTouch,
		Patch: vaMerge("LoadBalancerOptions"), Merged: func(document, _ map[string]any) error { return vaEndpointDocument(document) },
		AuthorizeEach: (*request).vaARNs, Record: (*request).vaEndpointPlaced},
	{Name: "GetVerifiedAccessEndpointPolicy", Kind: Read, Resource: vaEndpoint, Lookup: "VerifiedAccessEndpointId"},
	{Name: "ModifyVerifiedAccessEndpointPolicy", Kind: Update, Resource: vaEndpoint, Edit: true, Lookup: "VerifiedAccessEndpointId", Accept: vaToken, Fields: vaPolicy, Touch: vaTouch, Merged: vaPolicyDocument},
	{Name: "DeleteVerifiedAccessEndpoint", Kind: Delete, Resource: vaEndpoint, Lookup: "VerifiedAccessEndpointId", Accept: vaToken, Record: (*request).vaEndpointFreed,
		Set: map[string]any{"DeletionTime": "$now", "Status": map[string]any{"Code": "deleted"}}},
}

// vaWithin lets a Describe operation select by the identifiers that its request
// has beside the filters.
func vaWithin(op Op, members ...string) Op {
	op.Accept = members
	op.Keep = func(input, document map[string]any) bool {
		return !slices.ContainsFunc(members, func(member string) bool { return input[member] != nil && input[member] != document[member] })
	}
	return op
}

// vaMerge keeps the options that a Modify request does not send.
func vaMerge(members ...string) func(previous, document map[string]any) error {
	return func(previous, document map[string]any) error {
		for _, member := range members {
			before, _ := previous[member].(map[string]any)
			sent, _ := document[member].(map[string]any)
			if before != nil && sent != nil {
				merged := maps.Clone(before)
				maps.Copy(merged, sent)
				document[member] = merged
			}
		}
		return nil
	}
}

// vaARNs are the resources that the service authorization reference lists for
// the operations on groups and endpoints: the resource itself and what the
// request names. There is no network interface, because none is created.
func (q *request) vaARNs() []string {
	own := "*"
	if q.op.Lookup != "" {
		own = dataText(q.input[q.op.Lookup])
	}
	arns := q.ec2KindARNs(q.resource().ec2Type(), own)
	for member, kind := range map[string]string{"VerifiedAccessInstanceId": "verified-access-instance", "VerifiedAccessGroupId": "verified-access-group"} {
		if id := dataText(q.input[member]); id != "" && member != q.op.Lookup {
			arns = append(arns, q.ec2KindARNs(kind, id)...)
		}
	}
	arns = append(arns, q.ec2KindARNs("subnet", vaStrings(q.input, "LoadBalancerOptions.SubnetIds[]")...)...)
	return append(arns, q.ec2KindARNs("security-group", vaStrings(q.input, "SecurityGroupIds[]")...)...)
}

// vaStrings reads the strings at a path of a document.
func vaStrings(document map[string]any, path string) []string { return refValues(document, path) }

func vaText(document map[string]any, path string) string { return dataText(lookupPath(document, path)) }

func vaMissing(member string) error {
	return &fault{kind: "validation", code: "MissingParameter", message: "The request must contain the parameter " + member + "."}
}

func vaInstanceInput(input map[string]any) error {
	if _, sent := input["CidrEndpointsCustomSubDomain"]; sent {
		return &fault{kind: "unsupported", message: "CidrEndpointsCustomSubDomain needs name servers that answer for the subdomain, which the simulator does not have."}
	}
	return nil
}

// vaDetached: "Before you can delete an instance, you must remove any associated
// trust providers or Verified Access groups." InUse covers the groups.
func vaDetached(_ querier, r row) error {
	if len(refItems(r.Document, "VerifiedAccessTrustProviders[]")) > 0 {
		return &fault{kind: "dependents", message: "Trust providers are attached to " + r.ID + "; detach them first."}
	}
	return nil
}

// vaKey refuses a customer managed key, because the simulator encrypts nothing
// with one here.
func vaKey(document map[string]any) error {
	if lookupPath(document, "SseSpecification.CustomerManagedKeyEnabled") == true || lookupPath(document, "SseSpecification.KmsKeyArn") != nil {
		return &fault{kind: "unsupported", message: "A customer managed key is not supported: the simulator does not encrypt Verified Access data with AWS KMS."}
	}
	return nil
}

func vaNewProvider(input map[string]any) error {
	if err := vaDropSecrets(input, true); err != nil {
		return err
	}
	return vaProviderDocument(input)
}

// vaDropSecrets removes the client secrets from a request before anything else
// sees it. The simulator contacts no identity provider, so it has no use for a
// secret: it is not stored, hashed or returned.
func vaDropSecrets(input map[string]any, needed bool) error {
	for _, member := range []string{"OidcOptions", "NativeApplicationOidcOptions"} {
		if options, sent := input[member].(map[string]any); sent {
			if needed && dataText(options["ClientSecret"]) == "" {
				return vaMissing(member + ".ClientSecret")
			}
			delete(options, "ClientSecret")
		}
	}
	return nil
}

// vaReference is what a policy reference name may be: the key of the trust data
// in the context of a policy.
var vaReference = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// vaProviderDocument checks a new or changed trust provider. The members that
// each type needs are those of the console procedures in the user guide.
// https://docs.aws.amazon.com/verified-access/latest/ug/user-trust.html
// https://docs.aws.amazon.com/verified-access/latest/ug/device-trust.html
func vaProviderDocument(document map[string]any) error {
	user, device := dataText(document["UserTrustProviderType"]), dataText(document["DeviceTrustProviderType"])
	oidc := document["OidcOptions"] != nil || document["NativeApplicationOidcOptions"] != nil
	switch reference := dataText(document["PolicyReferenceName"]); {
	case !vaReference.MatchString(reference) || vaRequestMembers[reference] != nil:
		return invalid("PolicyReferenceName needs 1 to 64 letters, digits, - or _, and cannot be http_request or tcp_flow, which hold the request itself.")
	case document["TrustProviderType"] == "user" && user == "":
		return vaMissing("UserTrustProviderType")
	case document["TrustProviderType"] == "device" && device == "":
		return vaMissing("DeviceTrustProviderType")
	case user != "" && (device != "" || document["DeviceOptions"] != nil) || device != "" && oidc || user == "iam-identity-center" && oidc:
		return invalid("The request has options of another type of trust provider.")
	case user == "oidc" && !oidc:
		return vaMissing("OidcOptions")
	case device != "" && vaText(document, "DeviceOptions.TenantId") == "":
		return vaMissing("DeviceOptions.TenantId")
	}
	addresses := []string{"DeviceOptions.PublicSigningKeyUrl"}
	for _, options := range []string{"OidcOptions", "NativeApplicationOidcOptions"} {
		if document[options] == nil {
			continue
		}
		needed := []string{options + ".Issuer", options + ".AuthorizationEndpoint", options + ".TokenEndpoint", options + ".UserInfoEndpoint"}
		if options == "NativeApplicationOidcOptions" {
			needed = append(needed, options+".PublicSigningKeyEndpoint")
		}
		addresses = append(addresses, needed...)
		for _, member := range append(needed, options+".ClientId", options+".Scope") {
			if vaText(document, member) == "" {
				return vaMissing(member)
			}
		}
		if !slices.Contains(strings.Fields(vaText(document, options+".Scope")), "openid") {
			return invalid("%s.Scope must contain openid.", options)
		}
	}
	for _, member := range addresses {
		text := vaText(document, member)
		address, err := url.Parse(text)
		if text != "" && (err != nil || len(text) > 2048 || address.Scheme != "https" || address.Hostname() == "" || address.User != nil) {
			return invalid("%s must be an https URL without a user name or password.", member)
		}
	}
	return vaKey(document)
}

// vaCondensed is how an instance describes a trust provider attached to it.
func vaCondensed(provider row) map[string]any {
	out := map[string]any{}
	for _, member := range []string{"VerifiedAccessTrustProviderId", "Description", "TrustProviderType", "UserTrustProviderType", "DeviceTrustProviderType"} {
		if value, set := provider.Document[member]; set {
			out[member] = value
		}
	}
	return out
}

func vaAttached(r row) []any {
	attached, _ := r.Document["VerifiedAccessTrustProviders"].([]any)
	return attached
}

// vaIs selects the entry of one trust provider.
func vaIs(id string) func(any) bool {
	return func(entry any) bool {
		provider, _ := entry.(map[string]any)
		return provider["VerifiedAccessTrustProviderId"] == id
	}
}

// vaProviderChanged keeps the description in the instances the same.
func (q *request) vaProviderChanged(tx *sql.Tx, r *row) error {
	instances, err := list(tx, ec2Model, q.region, vaInstance, "")
	if err != nil {
		return err
	}
	for _, instance := range instances {
		attached := vaAttached(instance)
		if i := slices.IndexFunc(attached, vaIs(r.ID)); i >= 0 {
			attached[i] = vaCondensed(*r)
			if err := updateRow(tx, instance); err != nil {
				return err
			}
		}
	}
	return nil
}

func vaAttach(tx *sql.Tx, instance, provider row) ([]any, error) {
	attached := vaAttached(instance)
	for _, id := range vaStrings(instance.Document, "VerifiedAccessTrustProviders[].VerifiedAccessTrustProviderId") {
		if id == provider.ID {
			return nil, &fault{kind: "conflict", message: provider.ID + " is already attached to " + instance.ID + "."}
		}
		other, err := findBy(tx, ec2Model, instance.Region, vaProvider, "", id, "id")
		if err != nil {
			return nil, err
		}
		if other.Document["PolicyReferenceName"] == provider.Document["PolicyReferenceName"] {
			return nil, invalid("%s has the same PolicyReferenceName, so a policy could not tell their trust data apart.", id)
		}
	}
	return append(attached, vaCondensed(provider)), nil
}

func vaDetach(_ *sql.Tx, instance, provider row) ([]any, error) {
	attached := vaAttached(instance)
	i := slices.IndexFunc(attached, vaIs(provider.ID))
	if i < 0 {
		return nil, &fault{kind: "conflict", message: provider.ID + " is not attached to " + instance.ID + "."}
	}
	return slices.Delete(attached, i, i+1), nil
}

// vaAttachment attaches a trust provider to an instance or detaches it. The
// reference lists both as resources of the operation.
func (q *request) vaAttachment(change func(tx *sql.Tx, instance, provider row) ([]any, error)) (map[string]any, error) {
	ids := map[string]string{vaInstance: dataText(q.input["VerifiedAccessInstanceId"]), vaProvider: dataText(q.input["VerifiedAccessTrustProviderId"])}
	for kind, id := range ids {
		if err := q.authorizeAction("ec2:"+q.op.Name, q.ec2KindARNs(q.b.spec.resource(kind).ec2Type(), id)[0]); err != nil {
			return nil, err
		}
	}
	rows := map[string]row{}
	err := q.commit(func(tx *sql.Tx) error {
		for _, kind := range []string{vaInstance, vaProvider} {
			r, err := findBy(tx, ec2Model, q.region, kind, "", ids[kind], "id")
			if errors.Is(err, sql.ErrNoRows) {
				return &fault{kind: "notfound", code: q.b.spec.resource(kind).Missing, message: "The " + q.b.spec.resource(kind).ec2Type() + " " + clip(ids[kind]) + " does not exist."}
			} else if err != nil {
				return err
			}
			rows[kind] = r
		}
		instance := rows[vaInstance]
		attached, err := change(tx, instance, rows[vaProvider])
		if err != nil {
			return err
		}
		instance.Document["VerifiedAccessTrustProviders"], instance.Document["LastUpdatedTime"] = attached, q.now().Format(time.RFC3339Nano)
		return updateRow(tx, instance)
	})
	if err != nil {
		return nil, err
	}
	return q.ec2Answer(map[string]any{"VerifiedAccessInstance": q.vaWire(rows[vaInstance]), "VerifiedAccessTrustProvider": q.vaWire(rows[vaProvider])}), nil
}

// vaWire is a resource with its tags, as a Describe operation returns it.
func (q *request) vaWire(r row) map[string]any {
	res := q.b.spec.resource(r.Kind)
	return q.responseDocument(res, r, res.Shape)
}

// vaGroupChanged moves the endpoints of a group to the instance of the group.
func (q *request) vaGroupChanged(tx *sql.Tx, r *row) error {
	endpoints, err := list(tx, ec2Model, q.region, vaEndpoint, "")
	if err != nil {
		return err
	}
	for _, endpoint := range endpoints {
		if endpoint.Document["VerifiedAccessGroupId"] == r.ID && endpoint.Document["VerifiedAccessInstanceId"] != r.Document["VerifiedAccessInstanceId"] {
			endpoint.Document["VerifiedAccessInstanceId"] = r.Document["VerifiedAccessInstanceId"]
			if err := updateRow(tx, endpoint); err != nil {
				return err
			}
		}
	}
	return nil
}

var (
	vaLabel  = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	vaDomain = regexp.MustCompile(`^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]{1,62}$`)
)

func vaNewEndpoint(input map[string]any) error {
	if prefix, sent := input["EndpointDomainPrefix"]; sent && !vaLabel.MatchString(dataText(prefix)) {
		return invalid("EndpointDomainPrefix must be one label of a DNS name.")
	}
	if err := vaPolicyInput(input); err != nil {
		return err
	}
	return vaEndpointDocument(input)
}

// vaEndpointDocument checks a new or changed endpoint.
// https://docs.aws.amazon.com/verified-access/latest/ug/create-load-balancer-endpoint.html
func vaEndpointDocument(document map[string]any) error {
	if document["EndpointType"] != "load-balancer" {
		return &fault{kind: "unsupported", message: "Only the endpoint type load-balancer is simulated; there is no local network interface, database or address range that an endpoint could name."}
	}
	for _, member := range []string{"NetworkInterfaceOptions", "RdsOptions", "CidrOptions"} {
		if document[member] != nil {
			return invalid("%s belongs to another endpoint type.", member)
		}
	}
	for _, path := range []string{"LoadBalancerOptions.LoadBalancerArn", "LoadBalancerOptions.Protocol"} {
		if vaText(document, path) == "" {
			return vaMissing(path)
		}
	}
	for _, path := range []string{"LoadBalancerOptions.SubnetIds[]", "SecurityGroupIds[]"} {
		if n := len(vaStrings(document, path)); n == 0 || n > ec2EachLimit {
			return invalid("%s needs 1 to %d identifiers.", strings.TrimSuffix(path, "[]"), ec2EachLimit)
		}
	}
	web, tcp := []string{"LoadBalancerOptions.Port", "ApplicationDomain", "DomainCertificateArn"}, []string{"LoadBalancerOptions.PortRanges"}
	needed, foreign := web, tcp
	if vaText(document, "LoadBalancerOptions.Protocol") == "tcp" {
		needed, foreign = tcp, web
	}
	for _, path := range needed {
		if lookupPath(document, path) == nil {
			return vaMissing(path)
		}
	}
	for _, path := range foreign {
		if lookupPath(document, path) != nil {
			return invalid("%s does not apply to the protocol %s.", path, vaText(document, "LoadBalancerOptions.Protocol"))
		}
	}
	ranges := refItems(document, "LoadBalancerOptions.PortRanges[]")
	if len(ranges) > ec2EachLimit {
		return invalid("At most %d port ranges are supported.", ec2EachLimit)
	}
	for _, item := range ranges {
		ports, _ := item.(map[string]any)
		from, hasFrom := Number(ports["FromPort"])
		to, hasTo := Number(ports["ToPort"])
		if !hasFrom || !hasTo || from > to {
			return invalid("A port range needs FromPort and ToPort, in this order.")
		}
	}
	if domain := document["ApplicationDomain"]; domain != nil && !vaDomain.MatchString(dataText(domain)) {
		return invalid("ApplicationDomain must be a DNS name.")
	}
	return vaKey(document)
}

// vaEndpointPlaced completes a new or changed endpoint: it belongs to the
// instance of its group and names an internal load balancer, with subnets and
// security groups of the same VPC.
func (q *request) vaEndpointPlaced(tx *sql.Tx, r *row) error {
	network, err := q.ec2Network()
	if err != nil {
		return err
	}
	group, err := findBy(tx, ec2Model, q.region, vaGroup, "", dataText(r.Document["VerifiedAccessGroupId"]), "id")
	if err != nil {
		return err
	}
	r.Document["VerifiedAccessInstanceId"] = group.Document["VerifiedAccessInstanceId"]
	arn := vaText(r.Document, "LoadBalancerOptions.LoadBalancerArn")
	balancer, err := network.LoadBalancer(q.ctx, tx, q.region, arn)
	var problem *EC2NetworkProblem
	if errors.As(err, &problem) {
		return invalid("%s", problem.Message)
	} else if err != nil {
		return err
	}
	if balancer.Scheme != "internal" || balancer.VPC == "" {
		return invalid("%s is not an internal load balancer in a VPC.", arn)
	}
	subnets, groups := vaStrings(r.Document, "LoadBalancerOptions.SubnetIds[]"), vaStrings(r.Document, "SecurityGroupIds[]")
	if _, err := network.Place(q.ctx, tx, q.region, balancer.VPC, subnets, groups); err != nil {
		return ec2Problem(err)
	}
	if certificate := dataText(r.Document["DomainCertificateArn"]); certificate != "" {
		if err := vaCertificate(tx, q.region, certificate, dataText(r.Document["ApplicationDomain"])); err != nil {
			return err
		}
	}
	if q.op.Kind == Create {
		prefix := dataText(q.input["EndpointDomainPrefix"])
		if prefix != "" {
			prefix += "."
		}
		r.Document["EndpointDomain"] = prefix + "edge-" + strings.TrimPrefix(r.ID, "vae-") + ".verified-access." + q.region + ".simulator.invalid"
	}
	return ec2Problem(network.Refer(q.ctx, tx, r.ARN, q.region, []string{arn}, slices.Concat(subnets, groups)))
}

func (q *request) vaEndpointFreed(tx *sql.Tx, r *row) error {
	network, err := q.ec2Network()
	if err != nil {
		return err
	}
	return network.Refer(q.ctx, tx, r.ARN, q.region, nil, nil)
}

// vaCertificate requires an issued certificate of AWS Certificate Manager in the
// same Region that covers the domain of the application.
func vaCertificate(tx *sql.Tx, region, arn, domain string) error {
	certificate, err := findARN(tx, "acm", arn)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err != nil || certificate.Kind != "certificate" || certificate.Region != region || certificate.Document["Status"] != "ISSUED" {
		return invalid("DomainCertificateArn does not name an issued certificate of AWS Certificate Manager in this Region.")
	}
	names := append(vaStrings(certificate.Document, "SubjectAlternativeNames[]"), dataText(certificate.Document["DomainName"]))
	_, parent, _ := strings.Cut(domain, ".")
	if !slices.ContainsFunc(names, func(name string) bool { return strings.EqualFold(name, domain) || strings.EqualFold(name, "*."+parent) }) {
		return invalid("The certificate does not cover the domain %s.", domain)
	}
	return nil
}

// vaCertificateUnused refuses deleting a certificate that an endpoint names.
func vaCertificateUnused(db querier, certificate row) error {
	endpoints, err := list(db, ec2Model, certificate.Region, vaEndpoint, "")
	if err != nil {
		return err
	}
	for _, endpoint := range endpoints {
		if endpoint.Document["DomainCertificateArn"] == certificate.ARN {
			return &fault{kind: "dependents", code: "ResourceInUseException", message: "The Verified Access endpoint " + endpoint.ID + " uses the certificate."}
		}
	}
	return nil
}
