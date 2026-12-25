package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// Amazon EC2 speaks its own variant of the Query protocol (botocore "ec2").
// ec2Query turns a loaded EC2 model into the terms of the Query protocol, so
// the engine's one form decoder, descriptors and reference serve it too. This
// file holds the rest of what differs: the response and error envelopes, the
// error codes, and DryRun, Filters and TagSpecifications, which the EC2 API
// defines once for all of its operations.
//
// https://docs.aws.amazon.com/ec2/latest/devguide/ec2-api-permissions.html
// https://docs.aws.amazon.com/AWSEC2/latest/APIReference/errors-overview.html

const ec2Model = "ec2"

// ec2Query renames the shapes that requests use the way botocore's EC2
// serializer does: a member is queryName, or its locationName with an upper
// case first letter, and every list is flattened. A shape that a response uses
// as well (Tag) keeps its response names, and requests use a renamed copy.
func ec2Query(model *Model) {
	model.EC2, model.Metadata.Protocol = true, "query"
	if namespace := xmlNamespace(model); namespace != "" {
		model.Metadata.XMLNamespace = strings.TrimSuffix(namespace, "/") + "/"
	}
	answered := map[string]bool{}
	var answer func(string)
	answer = func(name string) {
		if name == "" || answered[name] {
			return
		}
		answered[name] = true
		for _, ref := range model.Shapes[name].references() {
			answer(ref.Shape)
		}
	}
	for _, op := range model.Operations {
		answer(op.Output)
	}
	official, renamed := maps.Clone(model.Shapes), map[string]string{}
	var rename func(string) string
	rename = func(name string) string {
		if own, done := renamed[name]; done || name == "" {
			return own
		}
		source, own := official[name], name
		if answered[name] {
			own += "Parameter"
		}
		renamed[name] = own
		shape := *source
		shape.LocationName = ""
		if source.Type == "list" {
			shape.Flattened = true
			shape.Member = &Member{Shape: rename(source.Member.Shape)}
		}
		if source.Members != nil {
			shape.Members = make(map[string]Member, len(source.Members))
		}
		for member, ref := range source.Members {
			key := ref.QueryName
			if key == "" {
				if key = ref.LocationName; key == "" {
					key = official[ref.Shape].LocationName
				}
				if key != "" {
					key = strings.ToUpper(key[:1]) + key[1:]
				}
			}
			ref.QueryName, ref.LocationName = "", key
			// Some EC2 operations document ClientToken as idempotent without the
			// trait that the model gives it on others.
			ref.IdempotencyTok = ref.IdempotencyTok || member == "ClientToken"
			ref.Shape = rename(ref.Shape)
			shape.Members[member] = ref
		}
		model.Shapes[own] = &shape
		return own
	}
	for _, op := range model.Operations {
		op.Input = rename(op.Input)
	}
}

// references lists the shapes a shape is made of.
func (s *Shape) references() []Member {
	refs := slices.Collect(maps.Values(s.Members))
	for _, ref := range []*Member{s.Member, s.Key, s.Value} {
		if ref != nil {
			refs = append(refs, *ref)
		}
	}
	return refs
}

// ec2Bound checks what the EC2 model cannot: it lists no errors, so every kind
// names the error of a missing resource, and a filter reads a stored member.
func ec2Bound(spec *Service, model *Model) error {
	for _, res := range spec.Resources {
		if res.Missing == "" {
			return fmt.Errorf("resource %s names no error for a missing resource", res.Kind)
		}
		if res.IDMember == "" || !strings.HasPrefix(res.ARN, "arn:{partition}:ec2:{region}:{account}:") {
			return fmt.Errorf("resource %s has no EC2 identifier or ARN", res.Kind)
		}
	}
	for _, op := range spec.Ops {
		for name, path := range op.Filters {
			res := spec.resource(op.Resource)
			if op.Kind != List || res == nil || !res.storable(model.shape(res.Shape), strings.TrimRight(strings.Split(path, ".")[0], "[]")) {
				return fmt.Errorf("operation %s filters %s by a member that is not stored", op.Name, name)
			}
		}
	}
	return nil
}

// ec2Codes are the EC2 error codes of the failure families. A fault that names
// its own code keeps it, because the EC2 model lists no errors to check it with.
var ec2Codes = map[string]string{
	"validation": "InvalidParameterValue", "unsupported": "UnsupportedOperation", "serialization": "InvalidRequest",
	"notfound": "InvalidParameterValue", "conflict": "IncorrectState", "dependents": "DependencyViolation", "stale": "IncorrectState",
	"limit": "ResourceLimitExceeded", "tags": "TagLimitExceeded", "mismatch": "IdempotentParameterMismatch", "token": "InvalidNextToken",
	"denied": "UnauthorizedOperation", "internal": "InternalError", "missing": "InvalidParameterValue",
}

func ec2Failure(f *fault) (string, int) {
	code, status := f.code, http.StatusBadRequest
	if code == "" {
		code = ec2Codes[f.kind]
	}
	switch code {
	case "UnauthorizedOperation":
		status = http.StatusForbidden
	case "DryRunOperation":
		status = http.StatusPreconditionFailed
	case "InternalError":
		status = http.StatusInternalServerError
	}
	return code, status
}

// EC2ErrorCode is the EC2 answer to an error of the catalog's EC2 kinds.
func EC2ErrorCode(err error) (code, message string, status int, ok bool) {
	var f *fault
	if !errors.As(err, &f) {
		return "", "", 0, false
	}
	code, status = ec2Failure(f)
	return code, f.message, status, true
}

// ec2MalformedIDs are the documented codes for an ID of another form.
var ec2MalformedIDs = []struct {
	members []string
	form    *regexp.Regexp
	code    string
}{
	{[]string{"PrefixListId", "PrefixListIds[]", "IpPermissions[].PrefixListIds[].PrefixListId", "SecurityGroupRules[].SecurityGroupRule.PrefixListId"}, regexp.MustCompile(`^pl-([0-9a-f]{8}|[0-9a-f]{17})$`), "InvalidPrefixListId.Malformed"},
	{[]string{"GroupId", "Groups[]", "IpPermissions[].UserIdGroupPairs[].GroupId", "SecurityGroupRules[].SecurityGroupRule.ReferencedGroupId"}, regexp.MustCompile(`^sg-([0-9a-f]{8}|[0-9a-f]{17})$`), "InvalidGroupId.Malformed"},
	{[]string{"SecurityGroupRuleIds[]", "SecurityGroupRules[].SecurityGroupRuleId", "SecurityGroupRuleDescriptions[].SecurityGroupRuleId"}, regexp.MustCompile(`^sgr-([0-9a-f]{8}|[0-9a-f]{17})$`), "InvalidSecurityGroupRuleId.Malformed"},
	{[]string{"NetworkInterfaceId", "NetworkInterfaceIds[]"}, regexp.MustCompile(`^eni-([0-9a-f]{8}|[0-9a-f]{17})$`), "InvalidNetworkInterfaceId.Malformed"},
	{[]string{"NatGatewayId", "NatGatewayIds[]"}, regexp.MustCompile(`^nat-([0-9a-f]{8}|[0-9a-f]{17})$`), "NatGatewayMalformed"},
	{[]string{"EgressOnlyInternetGatewayId", "EgressOnlyInternetGatewayIds[]"}, regexp.MustCompile(`^eigw-([0-9a-f]{8}|[0-9a-f]{17})$`), "InvalidEgressOnlyInternetGatewayId.Malformed"},
	{[]string{"VpcPeeringConnectionId", "VpcPeeringConnectionIds[]"}, regexp.MustCompile(`^pcx-([0-9a-f]{8}|[0-9a-f]{17})$`), "InvalidVpcPeeringConnectionId.Malformed"},
	{[]string{"PublicIps[]"}, regexp.MustCompile(`^[0-9]{1,3}(\.[0-9]{1,3}){3}$`), "InvalidAddress.Malformed"},
	{[]string{"DhcpOptionsId", "DhcpOptionsIds[]"}, regexp.MustCompile(`^(dopt-([0-9a-f]{8}|[0-9a-f]{17})|` + noDHCPOptions + `)$`), "InvalidDhcpOptionsId.Malformed"},
}

func ec2IDsWellFormed(input map[string]any) error {
	for _, kind := range ec2MalformedIDs {
		for _, member := range kind.members {
			for _, id := range refValues(input, member) {
				if !kind.form.MatchString(id) {
					return ec2Refusal(kind.code, "Invalid id: \"%s\"", clip(id))
				}
			}
		}
	}
	return nil
}

// ec2Execute runs one EC2 operation. A dry run makes the same checks inside the
// same transaction, which commitMutation then does not commit.
func (q *request) ec2Execute() (map[string]any, error) {
	q.dryRun, _ = q.input["DryRun"].(bool)
	delete(q.input, "DryRun")
	if err := ec2IDsWellFormed(q.input); err != nil {
		return nil, err
	}
	res := q.resource()
	if specifications, sent := q.input["TagSpecifications"].([]any); sent {
		if err := ec2TagSpecifications(res, specifications); err != nil {
			return nil, err
		}
	}
	// DescribeNatGateways and DescribeFlowLogs name their filters in the singular.
	if filters, sent := q.input["Filter"]; sent && q.op.Filters != nil {
		q.input["Filters"] = filters
		delete(q.input, "Filter")
	}
	if filters, sent := q.input["Filters"].([]any); sent && q.op.Filters != nil {
		if err := q.ec2ParseFilters(filters, q.op.Filters); err != nil {
			return nil, err
		}
	}
	out, err := q.execute()
	if err == nil && q.dryRun {
		return nil, ec2DryRun()
	}
	return out, err
}

// ec2Answer renders the output members that a handler returns, as output does for
// a generic operation.
func (q *request) ec2Answer(members map[string]any) map[string]any {
	enc, shape, out := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}, q.b.model.shape(q.official.Output), map[string]any{}
	for name, value := range members {
		if rendered, ok := enc.project(shape.Members[name].Shape, value, 0); ok {
			out[name] = rendered
		}
	}
	return out
}

func ec2DryRun() error {
	return &fault{kind: "missing", code: "DryRunOperation", message: "Request would have succeeded, but DryRun flag is set."}
}

// ec2Type is the resource type of a kind: the first part of its ARN's resource.
func (res *Resource) ec2Type() string {
	arn, _ := parseREARN(res.ARN)
	return arn.typeSegment()
}

// ec2TagSpecifications checks the tags of a create request: each specification
// names the type of the new resource, and the tags follow the tag restrictions.
// https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/Using_Tags.html#tag-restrictions
func ec2TagSpecifications(res *Resource, specifications []any) error {
	seen := map[string]bool{}
	for _, item := range specifications {
		specification, _ := item.(map[string]any)
		if kind, _ := specification["ResourceType"].(string); res == nil || kind != res.ec2Type() {
			return invalid("'%s' is not a valid taggable resource type for this operation.", clip(kind))
		}
		tags, _ := specification["Tags"].([]any)
		for _, item := range tags {
			tag, _ := item.(map[string]any)
			key, _ := tag["Key"].(string)
			value, _ := tag["Value"].(string)
			if err := ec2Tag(key, value); err != nil {
				return err
			}
			if seen[key] {
				return invalid("Tag key %q is specified more than once.", key)
			}
			seen[key] = true
		}
	}
	return nil
}

func ec2Tag(key, value string) error {
	if key == "" || utf8.RuneCountInString(key) > 128 || utf8.RuneCountInString(value) > 256 || strings.HasPrefix(strings.ToLower(key), "aws:") || !xmlCharacters(key) || !xmlCharacters(value) {
		return invalid("Tag keys have 1 to 128 characters and do not start with aws:, and tag values have at most 256 characters.")
	}
	return nil
}

// ec2ParseFilters reads the filters of a list request. paths names the stored
// member that each filter reads; a Describe operation declares them in Op.Filters.
func (q *request) ec2ParseFilters(filters []any, paths map[string]string) error {
	q.filters, q.filterPaths = nil, paths
	for _, item := range filters {
		filter, _ := item.(map[string]any)
		q.filters = append(q.filters, EC2Filter{Name: dataText(filter["Name"]), Values: refValues(filter, "Values[]")})
	}
	return ParseEC2Filters(q.filters, slices.Collect(maps.Keys(paths)))
}

// ec2Selects reports whether a stored resource passes every filter.
func (q *request) ec2Selects(r row) bool {
	return EC2Selected(q.filters, r.Tags, func(name string) (facts []string) {
		for _, value := range refItems(r.Document, q.filterPaths[name]) {
			facts = append(facts, fmt.Sprint(value))
		}
		return facts
	})
}

// Implements reports whether the catalog binds an operation of a model.
func (e *Engine) Implements(model, operation string) bool {
	for _, b := range e.bindings {
		if b.spec.Model == model {
			return b.ops[operation] != nil
		}
	}
	return false
}

// EC2TagType is the resource type of an EC2 identifier that the catalog issues,
// or "" for any other. CreateTags and DeleteTags are native operations that
// change the tags of these resources with ChangeEC2Tags.
func EC2TagType(id string) string {
	for _, res := range ec2Networking.Resources {
		if parts := strings.SplitN(res.ID, ":", 3); len(parts) == 3 && ec2Identifier.MatchString(strings.TrimPrefix(id, parts[2])) && strings.HasPrefix(id, parts[2]) {
			return res.ec2Type()
		}
	}
	return ""
}

var ec2Identifier = regexp.MustCompile(`^[0-9a-f]{17}$`)

// ChangeEC2Tags applies a checked change to the tags of a catalog EC2 resource in
// the caller's transaction.
func ChangeEC2Tags(tx *sql.Tx, region, arn string, change func(map[string]string)) error {
	r, err := findARN(tx, ec2Model, arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && r.Region != region {
		code := ""
		for _, res := range ec2Networking.Resources {
			if parsed, ok := parseREARN(arn); ok && parsed.typeSegment() == res.ec2Type() {
				code = res.Missing
			}
		}
		return &fault{kind: "notfound", code: code, message: "The resource " + arn[strings.LastIndex(arn, "/")+1:] + " does not exist."}
	}
	if err != nil {
		return err
	}
	old := maps.Clone(r.Tags)
	if change(r.Tags); maps.Equal(old, r.Tags) {
		return nil
	}
	if len(r.Tags) > maxTagsPerResource {
		return &fault{kind: "tags", message: fmt.Sprintf("At most %d tags are supported per resource.", maxTagsPerResource)}
	}
	return updateRow(tx, r)
}
