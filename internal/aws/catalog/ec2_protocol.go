package catalog

import (
	"context"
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

const (
	ec2Model = "ec2"
	// ec2FilterLimit bounds the filters of one request, and the values of one
	// filter; AWS refuses more than 200 values.
	ec2FilterLimit = 50
)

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

// ec2Execute runs one EC2 operation. A dry run makes the same checks inside the
// same transaction, which commitMutation then does not commit.
func (q *request) ec2Execute() (map[string]any, error) {
	q.dryRun, _ = q.input["DryRun"].(bool)
	delete(q.input, "DryRun")
	if specifications, sent := q.input["TagSpecifications"].([]any); sent {
		tagged := ebsTagKinds[q.op.Name]
		if res := q.resource(); res != nil {
			tagged = res.ec2Type()
		}
		if err := ec2TagSpecifications(tagged, specifications); err != nil {
			return nil, err
		}
	}
	if filters, sent := q.input["Filters"].([]any); sent && len(q.op.Filters) > 0 {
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
func ec2TagSpecifications(tagged string, specifications []any) error {
	seen := map[string]bool{}
	for _, item := range specifications {
		specification, _ := item.(map[string]any)
		if kind, _ := specification["ResourceType"].(string); tagged == "" || kind != tagged {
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

// ec2Filter is one Filter of a Describe request: a resource is selected when
// any of its values matches any pattern.
type ec2Filter struct {
	name, path string
	patterns   []*regexp.Regexp
}

// ec2ParseFilters checks the filters of a list request against the filter names
// that the operation evaluates, each with the stored member that it reads. A
// Describe operation declares them in Op.Filters; tag:<key> and tag-key read
// the tags.
// https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/Using_Filtering.html
func (q *request) ec2ParseFilters(filters []any, paths map[string]string) error {
	if len(filters) > ec2FilterLimit {
		return &fault{kind: "limit", code: "FilterLimitExceeded", message: fmt.Sprintf("At most %d filters are supported.", ec2FilterLimit)}
	}
	for _, item := range filters {
		filter, _ := item.(map[string]any)
		name, _ := filter["Name"].(string)
		values, _ := filter["Values"].([]any)
		path, known := paths[name]
		if !known && name != "tag-key" && (!strings.HasPrefix(name, "tag:") || name == "tag:") {
			return invalid("The filter '%s' is invalid or is not evaluated by the simulator; use %s, tag-key or tag:<key>.", clip(name), strings.Join(slices.Sorted(maps.Keys(paths)), ", "))
		}
		if len(values) == 0 || len(values) > ec2FilterLimit {
			return invalid("The filter '%s' needs 1 to %d values.", clip(name), ec2FilterLimit)
		}
		parsed := ec2Filter{name: name, path: path}
		for _, value := range values {
			text, _ := value.(string)
			if strings.Contains(text, `\`) {
				return invalid("Escaped wildcards in the filter '%s' are not supported by the simulator.", clip(name))
			}
			pattern, err := regexp.Compile(`^(?s:` + strings.NewReplacer(`\*`, `.*`, `\?`, `.`).Replace(regexp.QuoteMeta(text)) + `)$`)
			if err != nil {
				return invalid("The filter '%s' has a value that is too long.", clip(name))
			}
			parsed.patterns = append(parsed.patterns, pattern)
		}
		q.filters = append(q.filters, parsed)
	}
	return nil
}

// ec2Selects reports whether a stored resource passes every filter.
func (q *request) ec2Selects(r row) bool {
	for _, filter := range q.filters {
		var facts []string
		if key, tagged := strings.CutPrefix(filter.name, "tag:"); tagged {
			if value, set := r.Tags[key]; set {
				facts = append(facts, value)
			}
		} else if filter.name == "tag-key" {
			facts = slices.Collect(maps.Keys(r.Tags))
		} else {
			for _, value := range refItems(r.Document, filter.path) {
				facts = append(facts, fmt.Sprint(value))
			}
		}
		if !slices.ContainsFunc(filter.patterns, func(p *regexp.Regexp) bool { return slices.ContainsFunc(facts, p.MatchString) }) {
			return false
		}
	}
	return true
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
// change the tags of these resources with ChangeEC2Tag.
func EC2TagType(id string) string {
	for _, res := range ec2Networking.Resources {
		if parts := strings.SplitN(res.ID, ":", 3); len(parts) == 3 && ec2Identifier.MatchString(strings.TrimPrefix(id, parts[2])) && strings.HasPrefix(id, parts[2]) {
			return res.ec2Type()
		}
	}
	return ""
}

var ec2Identifier = regexp.MustCompile(`^[0-9a-f]{17}$`)

// ChangeEC2Tag sets one tag of a catalog EC2 resource, or deletes it. A deletion
// with a value deletes the tag only while it has that value.
func ChangeEC2Tag(ctx context.Context, db *sql.DB, region, arn, key string, value *string, remove bool) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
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
	old, set := r.Tags[key]
	if remove {
		if !set || value != nil && *value != old {
			return nil
		}
		delete(r.Tags, key)
	} else {
		if err := ec2Tag(key, *value); err != nil {
			return err
		}
		if r.Tags[key] = *value; len(r.Tags) > maxTagsPerResource {
			return &fault{kind: "tags", message: fmt.Sprintf("At most %d tags are supported per resource.", maxTagsPerResource)}
		}
	}
	if err := updateRow(tx, r); err != nil {
		return err
	}
	return tx.Commit()
}
