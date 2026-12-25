package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"slices"
)

// AWS Interconnect (interconnect): the connections that a team requests between
// a Direct Connect gateway and the network of a partner. AWS keeps a connection
// "requested" until it is accepted on the partner's portal. No partner exists
// here, so every connection stays there. docs/aws-interconnect.md lists every
// choice.
const (
	interconnectModel = "interconnect"
	// Quotas for AWS Interconnect, each for one Region:
	// https://docs.aws.amazon.com/interconnect/latest/userguide/quotas_for_aws_interconnect.html
	// The quota of 10 connections is never reached, because all of them are
	// requested.
	interconnectRequested   = 4
	interconnectPerProvider = 2
)

var interconnect = &Service{
	Model: interconnectModel, Title: "AWS Interconnect", IAMPrefix: "interconnect", Issues: []int{244}, NeverTaken: []string{"AttachPoint.arn"},
	Resources: []*Resource{
		{Kind: "connection", Shape: "Connection", Summary: "ConnectionSummary", ID: "alnum:8", IDPrefix: interconnectPrefix,
			ARN:       "arn:{partition}:interconnect:{region}:{account}:connection/{id}",
			ARNMember: "arn", IDMember: "id", Limit: interconnectRequested, TagOnCreate: "TagResource",
			Generate: map[string]any{"state": "requested", "ownerAccount": "$account", "sharedId": "$uuid", "activationKey": "$uuid", "description": "$name"}},
		{Kind: "environment", Shape: "Environment", IDMember: "environmentId", ID: "name", Supplied: interconnectSupplied,
			ARN: "arn:{partition}:interconnect:{region}:{account}:environment/{id}"},
	},
	Ops: []Op{
		{Name: "ListEnvironments", Kind: List, Resource: "environment", ListRequiresWildcard: true,
			Filters: map[string]string{"provider": "provider", "location": "location"}},
		{Name: "GetEnvironment", Kind: Read, Resource: "environment", Lookup: "id"},
		{Name: "ListAttachPoints", Kind: Query, Handle: interconnectAttachPoints},
		{Name: "CreateConnection", Kind: Create, Resource: "connection", Accept: []string{"remoteAccount"}, Record: interconnectConnect},
		{Name: "GetConnection", Kind: Read, Resource: "connection", Lookup: "identifier"},
		{Name: "ListConnections", Kind: List, Resource: "connection", ListRequiresWildcard: true,
			Filters: map[string]string{"state": "state", "environmentId": "environmentId", "provider": "provider", "attachPoint": "attachPoint"}},
		{Name: "UpdateConnection", Kind: Update, Resource: "connection", Lookup: "identifier", Fields: []string{"description"},
			Accept: []string{"clientToken"}, Replay: true, Check: interconnectResized},
		{Name: "DeleteConnection", Kind: Delete, Resource: "connection", Lookup: "identifier", Accept: []string{"clientToken"}, Set: map[string]any{"state": "deleting"}},
		{Name: "TagResource", Kind: Tag, Lookup: "arn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "arn"},
		// The service authorization reference gives this action no resource type.
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "arn", AuthorizeResource: func(*request, string) string { return "*" }},
	},
	Bounds: []string{
		"No circuit, router, BGP session or traffic exists, and no partner is contacted. AWS keeps a connection requested until it is accepted on the partner's portal. No partner accepts one here, so every connection stays requested and no other state is reached.",
		"The simulator has no environments of its own, because AWS does not publish their identifiers or the bandwidths that each one has. ListEnvironments, GetEnvironment and CreateConnection use the synthetic environments of the file that the operator names with --interconnect-environments-file. Without the file the list is empty. The simulator never opens an activationPageUrl.",
		"CreateConnection needs an environment of the Region that is not unavailable, one of its available bandwidths, and the ID of an existing Direct Connect gateway. attachPoint.arn is refused with ResourceNotFoundException, because its official pattern allows only the ARN of an AWS Interconnect connection, which is no attach point.",
		"activationKey and sharedId are random local values. No partner portal accepts the key. remoteAccount is checked for its form and is neither stored nor sent, because no operation returns it. A connection without a description has its ID as the description, because the model requires one in every answer. billingTier is left out. The last two are simulator choices.",
		"The documented quotas apply per Region: 4 requested connections, and 2 connections per provider. The quota of 10 connections is never reached, because all connections here are requested.",
		"UpdateConnection changes the description. A bandwidth is refused with InterconnectClientException, because the partner must agree to it. DeleteConnection answers deleting and the connection is gone at once. Its clientToken is not kept: a repeated deletion returns ResourceNotFoundException.",
		"ListAttachPoints lists the Direct Connect gateways of the account. CreateConnection and ListAttachPoints ask for no directconnect permission, because the service authorization reference names none. A connection does not stop the deletion of its gateway, which AWS does not document; the connection keeps the gateway ID.",
		"AcceptConnectionProposal and DescribeConnectionProposal need a key from the portal of a partner, and the partner availability search sends an address to partners. These five operations return UnknownOperationException with HTTP 501.",
		"IAM of the simulator refuses to store a policy with a condition on interconnect:RemoteAccount, aws:RequestTag or aws:TagKeys. It stores one with a condition on aws:ResourceTag, but does not compare the tags: a policy document with this condition in any statement allows no operation of this service.",
		"The simulator reads the AWS JSON 1.0 protocol, which boto3 uses. A request in the other protocol of the service, Smithy RPC v2 CBOR, gets UnknownOperationException with HTTP 501 in that protocol.",
	},
}

// InterconnectEnvironments is the validated content of the operator's file.
type InterconnectEnvironments struct{ records []map[string]any }

func interconnectSupplied(cfg *Config) []map[string]any {
	if cfg.Interconnect == nil {
		return nil
	}
	return cfg.Interconnect.records
}

// LoadInterconnectEnvironments reads and validates the operator's file. A file
// with any invalid content is refused whole: nothing is loaded from it.
func LoadInterconnectEnvironments(path string) (*InterconnectEnvironments, error) {
	const what = "Interconnect environments file"
	document, err := readOperatorDocument(what, path)
	if err != nil {
		return nil, err
	}
	data, err := parseInterconnectEnvironments(document)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	return data, nil
}

func parseInterconnectEnvironments(document map[string]any) (*InterconnectEnvironments, error) {
	model, err := loadModel(interconnectModel)
	if err != nil {
		return nil, err
	}
	items, ok := document["environments"].([]any)
	if !ok || len(document) != 1 {
		return nil, errors.New("the only member of the file is environments, a list (names are exact and case-sensitive)")
	}
	data, seen := &InterconnectEnvironments{}, map[any]bool{}
	for i, item := range items {
		at := fmt.Sprintf("environments[%d]", i)
		entry, _ := item.(map[string]any)
		region := dataText(entry["region"])
		delete(entry, "region")
		decoded, err := (&decoder{model: model}).decode("Environment", item, at, 0)
		if err != nil {
			return nil, err
		}
		record := decoded.(map[string]any)
		id := record["environmentId"]
		page, err := url.Parse(dataText(record["activationPageUrl"]))
		switch {
		case region == "":
			return nil, fmt.Errorf("%s: region must name the AWS Region of the environment", at)
		case seen[id]:
			return nil, fmt.Errorf("%s: %v is listed twice", at, id)
		// AWS shows the type Multicloud for a cloud service provider, and none for the other kind.
		case (record["type"] == "Multicloud") != (lookupPath(record, "provider.cloudServiceProvider") != nil):
			return nil, fmt.Errorf("%s: type must be Multicloud for a cloudServiceProvider, and something else for a lastMileProvider", at)
		case record["activationPageUrl"] != nil && (err != nil || page.Scheme != "https" || page.Host == ""):
			return nil, fmt.Errorf("%s: activationPageUrl must be an HTTPS URL", at)
		}
		for _, bandwidth := range interconnectBandwidths(record, "available") {
			if !slices.Contains(interconnectBandwidths(record, "supported"), bandwidth) {
				return nil, fmt.Errorf("%s: the available bandwidth %v is not in bandwidths.supported", at, bandwidth)
			}
		}
		seen[id], record[suppliedRegion] = true, region
		data.records = append(data.records, record)
	}
	return data, nil
}

// served reports an environment in a Region that the simulator does not have.
func (d *InterconnectEnvironments) served(regions []string) error {
	if d == nil {
		return nil
	}
	for _, record := range d.records {
		if region := dataText(record[suppliedRegion]); !slices.Contains(regions, region) {
			return fmt.Errorf("Interconnect environments file names Region %s, which the simulator does not serve", region)
		}
	}
	return nil
}

func interconnectBandwidths(environment map[string]any, which string) []any {
	list, _ := lookupPath(environment, "bandwidths."+which).([]any)
	return list
}

// interconnectEnvironment is the environment that the request names.
func (q *request) interconnectEnvironment() (map[string]any, error) {
	id := dataText(q.input["environmentId"])
	found, err := suppliedRow(q.current(q.b.spec.resource("environment"), nil), func(r row) bool { return r.ID == id })
	if errors.Is(err, sql.ErrNoRows) {
		return nil, q.missingResource("environment", id, fmt.Sprintf("The environment %s does not exist in this Region.", id))
	}
	return found.Document, err
}

// interconnectPrefix starts the ID of a connection: lmcc- to a last mile
// provider and mcc- to a cloud service provider.
func interconnectPrefix(q *request) string {
	if environment, err := q.interconnectEnvironment(); err == nil && lookupPath(environment, "provider.lastMileProvider") != nil {
		return "lmcc-"
	}
	return "mcc-"
}

// interconnectConnect checks a new connection against its environment, its
// gateway and the quota of its provider, and copies what the environment fixes.
func interconnectConnect(q *request, tx *sql.Tx, r *row) error {
	environment, err := q.interconnectEnvironment()
	if err != nil {
		return err
	}
	bandwidth := r.Document["bandwidth"]
	if environment["state"] == "unavailable" {
		return Failure("InterconnectClientException", "The environment is unavailable.")
	}
	if !slices.Contains(interconnectBandwidths(environment, "available"), bandwidth) {
		return Failure("InterconnectClientException", fmt.Sprintf("The bandwidth %v is not available in this environment.", bandwidth))
	}
	gateway := dataText(lookupPath(r.Document, "attachPoint.directConnectGateway"))
	if _, err := findBy(tx, "directconnect", globalScope, "gateway", "", gateway, "id"); errors.Is(err, sql.ErrNoRows) {
		return q.missingResource("attachPoint", gateway, "The attach point is not a Direct Connect gateway of this account.")
	} else if err != nil {
		return err
	}
	for _, member := range []string{"provider", "location", "type"} {
		r.Document[member] = environment[member]
	}
	rows, err := list(tx, interconnectModel, r.Region, r.Kind, "")
	if err != nil {
		return err
	}
	same := 0
	for _, other := range rows {
		if fmt.Sprint(other.Document["provider"]) == fmt.Sprint(environment["provider"]) {
			same++
		}
	}
	if same >= interconnectPerProvider {
		return &fault{kind: "limit", message: fmt.Sprintf("The AWS Interconnect quota allows at most %d connections per provider.", interconnectPerProvider)}
	}
	return nil
}

func interconnectResized(in map[string]any) error {
	return refuseMembers(in, "InterconnectClientException", "the partner must agree to another bandwidth, and the simulator has no partner.", "bandwidth")
}

// interconnectAttachPoints lists the gateways a connection can be attached to.
func interconnectAttachPoints(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if _, err := q.interconnectEnvironment(); err != nil {
		return nil, err
	}
	gateways, err := list(q.readStore(), "directconnect", globalScope, "gateway", "")
	if err != nil {
		return nil, err
	}
	points := []any{}
	for _, gateway := range gateways {
		points = append(points, map[string]any{"type": "DirectConnectGateway", "identifier": gateway.ID, "name": gateway.Document["directConnectGatewayName"]})
	}
	return q.incidentsPaged(points, "attachPoints")
}
