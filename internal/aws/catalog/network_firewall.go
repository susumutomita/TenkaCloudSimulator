package catalog

import (
	"database/sql"
	"errors"
	"regexp"
	"slices"
	"strings"
)

// AWS Network Firewall firewalls are catalog rows of kind "firewall" served
// by the native handlers below. A firewall has an endpoint in each of its
// subnets that the native EC2 store holds (network_firewall_endpoints.go), and
// requests that the route tables send there get the answer of its policy
// (network_firewall_traffic.go). Without such a subnet it is stored
// configuration and stays PROVISIONING. Transit gateway-attached firewalls are
// refused.
const (
	nfModel = "network-firewall"
	// "Firewalls per account per Region: 5" on the Network Firewall quotas page.
	nfFirewallQuota      = 5
	nfFirewallKind       = "firewall"
	nfPolicyKind         = "firewallPolicy"
	nfStatusProvisioning = "PROVISIONING"
	nfStatusDeleting     = "DELETING"
	nfSyncPending        = "PENDING"
)

var (
	// The AzSubnet pattern of the official Attachment shape.
	nfSubnetID    = regexp.MustCompile(`^subnet-[0-9a-f]+$`)
	nfFirewallARN = regexp.MustCompile(`^arn:aws:network-firewall:([a-z0-9-]+):([0-9]{12}):firewall/([a-zA-Z0-9-]{1,128})$`)
)

// nfFirewallMembers are the stored members of the official Firewall shape,
// in the order they are returned.
var nfFirewallMembers = []string{"FirewallName", "FirewallArn", "FirewallPolicyArn", "VpcId", "SubnetMappings", "DeleteProtection",
	"SubnetChangeProtection", "FirewallPolicyChangeProtection", "Description", "FirewallId", "EncryptionConfiguration", "AvailabilityZoneChangeProtection"}

func networkFirewallFirewall(q *request) (map[string]any, error) {
	switch q.op.Name {
	case "CreateFirewall":
		return q.nfCreateFirewall()
	case "DescribeFirewall":
		return q.nfDescribeFirewall()
	case "ListFirewalls":
		return q.nfListFirewalls()
	case "DeleteFirewall":
		return q.nfDeleteFirewall()
	case "AssociateFirewallPolicy":
		return q.nfAssociatePolicy()
	case "AssociateSubnets", "DisassociateSubnets":
		return q.nfChangeSubnets()
	case "UpdateFirewallDescription", "UpdateFirewallDeleteProtection", "UpdateSubnetChangeProtection", "UpdateFirewallPolicyChangeProtection":
		return q.nfUpdateSetting()
	case "DescribeLoggingConfiguration":
		return q.nfDescribeLogging()
	case "UpdateLoggingConfiguration":
		return q.nfUpdateLogging()
	}
	return nil, errors.New("unknown network firewall operation")
}

func nfInvalid(message string) error {
	return &fault{kind: "validation", code: "InvalidRequestException", message: message}
}

func nfInvalidOperation(message string) error {
	return &fault{kind: "validation", code: "InvalidOperationException", message: message}
}

func nfNotFound(message string) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: message}
}

// nfText refuses control characters in stored free text, which the model's
// ^.*$ patterns do not exclude.
func nfText(member, value string) error {
	if strings.ContainsFunc(value, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return nfInvalid(member + " must not contain control characters.")
	}
	return nil
}

func (q *request) nfFirewallResource() *Resource { return q.b.spec.resource(nfFirewallKind) }

// nfTarget resolves the firewall ARN an operation names by FirewallName,
// FirewallArn or both, without reading the store, so authorization comes
// before any disclosure. An ARN of another Region or account names no
// firewall of this endpoint.
func (q *request) nfTarget() (string, error) {
	name, hasName := q.input["FirewallName"].(string)
	arn, hasARN := q.input["FirewallArn"].(string)
	switch {
	case hasName && hasARN:
		if arn != q.formatARN(q.nfFirewallResource(), "", name, nil) {
			return "", nfInvalid("FirewallName and FirewallArn name different firewalls.")
		}
		return arn, nil
	case hasName:
		return q.formatARN(q.nfFirewallResource(), "", name, nil), nil
	case hasARN:
		match := nfFirewallARN.FindStringSubmatch(arn)
		if match == nil || match[1] != q.region || match[2] != q.e.cfg.Account {
			return "", nfNotFound("The firewall " + arn + " does not exist.")
		}
		return arn, nil
	}
	return "", nfInvalid("You must specify the ARN or the name of the firewall.")
}

// nfFirewall reads a firewall of this Region by its ARN inside the
// transaction that uses it.
func (q *request) nfFirewall(db querier, arn string) (row, error) {
	// nfTarget has checked the Region and account of the firewall ARN form.
	r, err := findARN(db, nfModel, arn)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, nfNotFound("The firewall " + arn + " does not exist.")
	}
	return r, err
}

// nfPolicy requires an existing firewall policy of this Region and account.
func (q *request) nfPolicy(db querier, arn string, missing func(string) error) (row, error) {
	r, err := findARN(db, nfModel, arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (r.Kind != nfPolicyKind || r.Region != q.region) {
		return row{}, missing("The firewall policy " + arn + " does not exist.")
	}
	return r, err
}

// nfSubnets validates subnet mappings: subnet identifiers of the AzSubnet
// form, each named once.
func nfSubnets(value any) ([]any, error) {
	items, _ := value.([]any)
	seen := map[string]bool{}
	for _, item := range items {
		mapping := item.(map[string]any)
		id, _ := mapping["SubnetId"].(string)
		if !nfSubnetID.MatchString(id) {
			return nil, nfInvalid("SubnetId " + id + " is not a subnet identifier.")
		}
		if seen[id] {
			return nil, nfInvalid("The subnet " + id + " is named more than once.")
		}
		seen[id] = true
	}
	return items, nil
}

func (q *request) nfCreateFirewall() (map[string]any, error) {
	for _, member := range []string{"TransitGatewayId", "AvailabilityZoneMappings"} {
		if _, ok := q.input[member]; ok {
			return nil, nfInvalid("Transit gateway-attached firewalls are not supported by the simulator.")
		}
	}
	if types, _ := q.input["EnabledAnalysisTypes"].([]any); len(types) > 0 {
		return nil, nfInvalid("Traffic analysis is not supported by the simulator: no traffic is inspected.")
	}
	vpc, _ := q.input["VpcId"].(string)
	if vpc == "" {
		return nil, nfInvalid("A firewall needs a VpcId.")
	}
	subnets, err := nfSubnets(q.input["SubnetMappings"])
	if err != nil {
		return nil, err
	}
	if len(subnets) == 0 {
		return nil, nfInvalid("A firewall needs at least one subnet mapping.")
	}
	if err := networkFirewallEncryption(q.input); err != nil {
		return nil, err
	}
	description, _ := q.input["Description"].(string)
	if err := nfText("Description", description); err != nil {
		return nil, err
	}
	tags := map[string]string{}
	if value, ok := q.input["Tags"]; ok {
		tags = q.tagsFrom("TagList", value)
		for key, value := range tags {
			if err := errors.Join(nfText("Tag key", key), nfText("Tag value", value)); err != nil {
				return nil, nfInvalid("Tags must not contain control characters.")
			}
		}
		if len(tags) != len(value.([]any)) {
			return nil, nfInvalid("A tag key is named more than once.")
		}
		if err := networkFirewallTags(q.input); err != nil {
			return nil, err
		}
	}
	name := q.input["FirewallName"].(string)
	policyARN := q.input["FirewallPolicyArn"].(string)
	arn := q.formatARN(q.nfFirewallResource(), "", name, nil)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if err := q.authorize(policyARN); err != nil {
		return nil, err
	}
	// The service authorization reference lists AssociateFirewallPolicy and
	// TagResource as actions CreateFirewall also needs: the policy is
	// associated with the new firewall, and tags are written onto it.
	if err := q.authorizeAction("network-firewall:AssociateFirewallPolicy", policyARN); err != nil {
		return nil, err
	}
	if len(tags) > 0 {
		if err := q.authorizeAction("network-firewall:TagResource", arn); err != nil {
			return nil, err
		}
	}
	id, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	token, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	document := map[string]any{"FirewallName": name, "FirewallArn": arn, "FirewallId": id, "FirewallPolicyArn": policyARN, "VpcId": vpc,
		"SubnetMappings": subnets, "UpdateToken": token}
	// The API reference: "When you create a firewall, the operation
	// initializes this flag to TRUE" for each of the three protections.
	for _, member := range []string{"DeleteProtection", "SubnetChangeProtection", "FirewallPolicyChangeProtection"} {
		document[member] = true
		if value, ok := q.input[member].(bool); ok {
			document[member] = value
		}
	}
	for _, member := range []string{"Description", "EncryptionConfiguration", "AvailabilityZoneChangeProtection"} {
		if value, ok := q.input[member]; ok {
			document[member] = value
		}
	}
	r := row{Service: q.b.spec.Model, Region: q.region, Kind: nfFirewallKind, ID: id, Name: name, ARN: arn, Document: document, Tags: tags}
	err = q.commit(func(tx *sql.Tx) error {
		if _, err := q.nfPolicy(tx, policyARN, nfInvalid); err != nil {
			return err
		}
		taken, err := nameTaken(tx, r.Service, r.Region, r.Kind, "", name)
		if err != nil {
			return err
		}
		if taken {
			return nfInvalid("A firewall named " + name + " already exists.")
		}
		n, err := countKind(tx, r.Service, r.Region, r.Kind, "")
		if err != nil {
			return err
		}
		if n >= nfFirewallQuota {
			return &fault{kind: "limit", code: "LimitExceededException", message: "At most 5 firewalls exist per account and Region."}
		}
		if err := q.nfPlaceEndpoints(tx, &r); err != nil {
			return err
		}
		if r.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		return insertRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"Firewall": q.nfRender(r), "FirewallStatus": nfStatus(nfStatusProvisioning)}, nil
}

func nfStatus(status string) map[string]any {
	return map[string]any{"Status": status, "ConfigurationSyncStateSummary": nfSyncPending}
}

// nfRender returns the official Firewall structure of a stored firewall.
func (q *request) nfRender(r row) map[string]any {
	out := map[string]any{}
	for _, member := range nfFirewallMembers {
		if value, ok := r.Document[member]; ok {
			out[member] = value
		}
	}
	if _, ok := out["EncryptionConfiguration"]; !ok {
		// Documented default: data is encrypted with an AWS owned key.
		out["EncryptionConfiguration"] = map[string]any{"Type": "AWS_OWNED_KMS_KEY"}
	}
	// VPC endpoint associations are not implemented, so a firewall has none.
	out["NumberOfAssociations"] = 0
	if len(r.Tags) > 0 {
		out["Tags"] = q.renderTags("TagList", r.Tags)
	}
	return out
}

func (q *request) nfDescribeFirewall() (map[string]any, error) {
	arn, err := q.nfTarget()
	if err != nil {
		return nil, err
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	r, status, err := q.nfDescribeStatus(arn)
	if err != nil {
		return nil, err
	}
	return map[string]any{"UpdateToken": r.Document["UpdateToken"], "Firewall": q.nfRender(r), "FirewallStatus": status}, nil
}

func (q *request) nfListFirewalls() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	vpcs := []string{}
	for _, value := range anyList(q.input["VpcIds"]) {
		vpcs = append(vpcs, value.(string))
	}
	slices.Sort(vpcs)
	scope := strings.Join(slices.Compact(vpcs), ",")
	var after int64
	if token, ok := q.input["NextToken"].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, q.region, scope); !valid {
			return nil, nfInvalid("The NextToken is not valid for this request.")
		}
	}
	limit := -1
	if value, ok := Number(q.input["MaxResults"]); ok {
		limit = int(value)
	}
	rows, err := list(q.readStore(), q.b.spec.Model, q.region, nfFirewallKind, "")
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	items := []any{}
	for _, r := range rows {
		if r.Seq <= after || len(vpcs) > 0 && !slices.Contains(vpcs, dataText(r.Document["VpcId"])) {
			continue
		}
		if limit >= 0 && len(items) == limit {
			out["NextToken"] = pageToken(q.op.Name, q.region, scope, after)
			break
		}
		items = append(items, map[string]any{"FirewallName": r.Name, "FirewallArn": r.ARN})
		after = r.Seq
	}
	out["Firewalls"] = items
	return out, nil
}

// nfMutate authorizes the firewall named by the request, then reads it, checks
// the optional UpdateToken and applies change in one write transaction.
func (q *request) nfMutate(change func(tx *sql.Tx, r *row) error) (row, error) {
	arn, err := q.nfTarget()
	if err != nil {
		return row{}, err
	}
	if err := q.authorize(arn); err != nil {
		return row{}, err
	}
	if policy, ok := q.input["FirewallPolicyArn"].(string); ok && q.op.Name == "AssociateFirewallPolicy" {
		if err := q.authorize(policy); err != nil {
			return row{}, err
		}
	}
	if q.op.Name == "UpdateLoggingConfiguration" && len(refValues(q.input, "LoggingConfiguration.LogDestinationConfigs[].LogDestination.logGroup")) > 0 {
		if err := q.nfAuthorizeLogs(); err != nil {
			return row{}, err
		}
	}
	var result row
	err = q.commit(func(tx *sql.Tx) error {
		r, err := q.nfFirewall(tx, arn)
		if err != nil {
			return err
		}
		if supplied, ok := q.input["UpdateToken"].(string); ok && supplied != r.Document["UpdateToken"] {
			return &fault{kind: "stale", code: "InvalidTokenException", message: "The UpdateToken does not match the current version of the firewall; describe it again before retrying."}
		}
		if err := change(tx, &r); err != nil {
			return err
		}
		if q.op.Name != "DeleteFirewall" {
			token, err := newID("uuid", "")
			if err != nil {
				return err
			}
			// The logging configuration has no part in the UpdateToken.
			if q.op.Name != "UpdateLoggingConfiguration" {
				r.Document["UpdateToken"] = token
			}
			if err := q.nfPlaceEndpoints(tx, &r); err != nil {
				return err
			}
			if err := updateRow(tx, r); err != nil {
				return err
			}
		}
		result = r
		return nil
	})
	return result, err
}

func (q *request) nfDeleteFirewall() (map[string]any, error) {
	r, err := q.nfMutate(func(tx *sql.Tx, r *row) error {
		if r.Document["DeleteProtection"] == true {
			return nfInvalidOperation("The firewall is protected against deletion; set DeleteProtection to FALSE with UpdateFirewallDeleteProtection first.")
		}
		return deleteRow(tx, *r)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"Firewall": q.nfRender(r), "FirewallStatus": nfStatus(nfStatusDeleting)}, nil
}

func (q *request) nfAssociatePolicy() (map[string]any, error) {
	policyARN := q.input["FirewallPolicyArn"].(string)
	r, err := q.nfMutate(func(tx *sql.Tx, r *row) error {
		if r.Document["FirewallPolicyChangeProtection"] == true {
			return nfInvalidOperation("The firewall is protected against firewall policy changes; set FirewallPolicyChangeProtection to FALSE first.")
		}
		if _, err := q.nfPolicy(tx, policyARN, nfNotFound); err != nil {
			return err
		}
		r.Document["FirewallPolicyArn"] = policyARN
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"FirewallArn": r.ARN, "FirewallName": r.Name, "FirewallPolicyArn": policyARN, "UpdateToken": r.Document["UpdateToken"]}, nil
}

func (q *request) nfChangeSubnets() (map[string]any, error) {
	var add []any
	var remove []string
	if q.op.Name == "AssociateSubnets" {
		var err error
		if add, err = nfSubnets(q.input["SubnetMappings"]); err != nil {
			return nil, err
		}
	} else {
		for _, value := range anyList(q.input["SubnetIds"]) {
			if slices.Contains(remove, value.(string)) {
				return nil, nfInvalid("The subnet " + value.(string) + " is named more than once.")
			}
			remove = append(remove, value.(string))
		}
	}
	r, err := q.nfMutate(func(tx *sql.Tx, r *row) error {
		if r.Document["SubnetChangeProtection"] == true {
			return nfInvalidOperation("The firewall is protected against subnet association changes; set SubnetChangeProtection to FALSE first.")
		}
		current := anyList(r.Document["SubnetMappings"])
		has := func(id string) bool {
			return slices.ContainsFunc(current, func(item any) bool { return item.(map[string]any)["SubnetId"] == id })
		}
		for _, item := range add {
			if id := item.(map[string]any)["SubnetId"].(string); has(id) {
				return nfInvalid("The subnet " + id + " is already associated with the firewall.")
			}
		}
		for _, id := range remove {
			if !has(id) {
				return nfInvalid("The subnet " + id + " is not associated with the firewall.")
			}
		}
		next := []any{}
		for _, item := range current {
			if !slices.Contains(remove, item.(map[string]any)["SubnetId"].(string)) {
				next = append(next, item)
			}
		}
		next = append(next, add...)
		if len(next) == 0 {
			return nfInvalidOperation("A firewall keeps at least one subnet; delete the firewall instead.")
		}
		r.Document["SubnetMappings"] = next
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"FirewallArn": r.ARN, "FirewallName": r.Name, "SubnetMappings": r.Document["SubnetMappings"], "UpdateToken": r.Document["UpdateToken"]}, nil
}

// nfSettingMember maps each setting operation to the member it replaces.
var nfSettingMember = map[string]string{
	"UpdateFirewallDescription":            "Description",
	"UpdateFirewallDeleteProtection":       "DeleteProtection",
	"UpdateSubnetChangeProtection":         "SubnetChangeProtection",
	"UpdateFirewallPolicyChangeProtection": "FirewallPolicyChangeProtection",
}

func (q *request) nfUpdateSetting() (map[string]any, error) {
	member := nfSettingMember[q.op.Name]
	value, supplied := q.input[member]
	if text, ok := value.(string); ok {
		if err := nfText(member, text); err != nil {
			return nil, err
		}
	}
	r, err := q.nfMutate(func(tx *sql.Tx, r *row) error {
		if member == "Description" && !supplied {
			// "If you omit this setting, Network Firewall removes the description."
			delete(r.Document, member)
			return nil
		}
		r.Document[member] = value
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := map[string]any{"FirewallArn": r.ARN, "FirewallName": r.Name, "UpdateToken": r.Document["UpdateToken"]}
	if stored, ok := r.Document[member]; ok {
		out[member] = stored
	}
	return out, nil
}

// networkFirewallPolicyAssociations reports a firewall policy's
// NumberOfAssociations, the firewalls that use it, evaluated on read.
func networkFirewallPolicyAssociations(q *request) (map[string]any, error) {
	out, err := q.executeKind()
	if err != nil {
		return nil, err
	}
	response, _ := out["FirewallPolicyResponse"].(map[string]any)
	arn, _ := response["FirewallPolicyArn"].(string)
	var n int
	if err := q.readStore().QueryRow(`SELECT count(*) FROM aws_catalog_resources WHERE service=? AND region=? AND kind=?
		AND json_extract(document,'$.FirewallPolicyArn')=?`, q.b.spec.Model, q.region, nfFirewallKind, arn).Scan(&n); err != nil {
		return nil, err
	}
	copied := map[string]any{}
	for k, v := range response {
		copied[k] = v
	}
	copied["NumberOfAssociations"] = n
	out["FirewallPolicyResponse"] = copied
	return out, nil
}
