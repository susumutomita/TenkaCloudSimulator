package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
)

// EC2Network is what the catalog's EC2 kinds need of the native VPC and Elastic
// Load Balancing stores. Every function but Forward runs in the transaction of
// the caller; a refusal of the request is an *EC2NetworkProblem.
type EC2Network struct {
	// LoadBalancer describes one load balancer of the Region.
	LoadBalancer func(ctx context.Context, tx *sql.Tx, region, arn string) (EC2LoadBalancer, error)
	// Place checks that a VPC has the subnets, one per Availability Zone, and
	// the security groups.
	Place func(ctx context.Context, tx *sql.Tx, region, vpc string, subnets, groups []string) (EC2Placement, error)
	// Refer replaces the load balancers, subnets and security groups that a
	// catalog resource uses. None of them can be deleted while it uses them.
	Refer func(ctx context.Context, tx *sql.Tx, owner, region string, balancers, resources []string) error
	// Tags lists the tagged resources that the native network and instance stores
	// keep in a Region.
	Tags func(ctx context.Context, tx *sql.Tx, region string) ([]EC2Tagged, error)
	// Forward sends one request to a listener of a load balancer. When it wrote
	// nothing it returns the status and the reason.
	Forward func(w http.ResponseWriter, r *http.Request, region, balancer string, port int, path string) (int, string)
}

// EC2LoadBalancer is what an EC2 kind needs to know about a load balancer. Type
// is application or network, Scheme internal or internet-facing, and Zones maps
// its subnets to their zones.
type EC2LoadBalancer struct {
	Type, Scheme, VPC string
	Zones             map[string]string
}

// EC2Placement maps each subnet to its Availability Zone and each security group
// to its name.
type EC2Placement struct{ Zones, Groups map[string]string }

// EC2NetworkProblem refuses a request with an EC2 error code.
type EC2NetworkProblem struct{ Code, Message string }

func (p *EC2NetworkProblem) Error() string { return p.Message }

// ec2Network returns the native composition, or a refusal when there is none.
func (q *request) ec2Network() (*EC2Network, error) {
	if q.e.cfg.EC2 == nil {
		return nil, &fault{kind: "unsupported", message: "This simulator composition has no VPC and load balancer stores."}
	}
	return q.e.cfg.EC2, nil
}

func ec2Problem(err error) error {
	var problem *EC2NetworkProblem
	if errors.As(err, &problem) {
		return &fault{kind: "validation", code: problem.Code, message: problem.Message}
	}
	return err
}

// ec2KindARNs names resources of one kind, for the authorization of an
// operation that uses them: none without an ID.
func (q *request) ec2KindARNs(kind string, ids ...string) []string {
	arns := make([]string, 0, len(ids))
	for _, id := range ids {
		arns = append(arns, q.ec2ARNs(kind+"/"+id)...)
	}
	return arns
}

// ec2Row reads a resource of the Region that a request names.
func (q *request) ec2Row(db querier, kind, id string) (row, error) {
	r, err := findBy(db, ec2Model, q.region, kind, "", id, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return r, ec2Refusal(q.b.spec.resource(kind).Missing, "The %s '%s' does not exist.", kind, clip(id))
	} else if err != nil {
		return r, err
	}
	q.b.spec.resource(kind).advance(r, q.now())
	return r, nil
}

// listedChange adds values to a list and removes others. Adding a present value
// or removing an absent one is refused, so an answer never reports a change
// that did not happen.
func listedChange(what string, current, add, remove []string) ([]string, error) {
	next := slices.Clone(current)
	for _, value := range add {
		if slices.Contains(next, value) {
			return nil, invalid("The %s %s is already in use here.", what, clip(value))
		}
		next = append(next, value)
	}
	for _, value := range remove {
		i := slices.Index(next, value)
		if i < 0 || slices.Contains(add, value) {
			return nil, invalid("The %s %s is not in use here.", what, clip(value))
		}
		next = slices.Delete(next, i, i+1)
	}
	return next, nil
}

// ec2Listed applies the Add and Remove members of a Modify request to a list
// that keeps 1 to ec2EachLimit values.
func ec2Listed(what string, current, add, remove []string) ([]string, error) {
	next, err := listedChange(what, current, add, remove)
	if err != nil {
		return nil, err
	}
	if len(next) == 0 {
		return nil, invalid("At least one %s must remain.", what)
	}
	if len(next) > ec2EachLimit {
		return nil, &fault{kind: "limit", message: "The simulator allows at most 25 of " + what + "."}
	}
	return next, nil
}

// ec2EachLimit bounds the identifiers that one request names.
const ec2EachLimit = 25

// ec2Each changes every resource that a list member names, all in one
// transaction. As the EC2 API documents for these operations, a resource that
// cannot be changed is reported in Unsuccessful and the others are changed.
// change must refuse before it writes.
func (q *request) ec2Each(member string, res *Resource, change func(tx *sql.Tx, r row) error) (map[string]any, error) {
	var unsuccessful []any
	err := q.commit(func(tx *sql.Tx) (err error) {
		unsuccessful, err = ec2EachID(member, crStrings(q.input[member]), func(id string) error {
			r, err := findBy(tx, ec2Model, q.region, res.Kind, "", id, "id")
			if errors.Is(err, sql.ErrNoRows) {
				return &fault{kind: "notfound", code: res.Missing, message: "The " + res.ec2Type() + " " + clip(id) + " does not exist."}
			} else if err != nil {
				return err
			}
			return change(tx, r)
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.ec2Answer(map[string]any{"Unsuccessful": unsuccessful}), nil
}

// ec2EachID runs a change for every identifier and reports the refused ones.
func ec2EachID(member string, ids []string, change func(id string) error) ([]any, error) {
	if len(ids) == 0 || len(ids) > ec2EachLimit {
		return nil, invalid("%s needs 1 to %d identifiers.", member, ec2EachLimit)
	}
	unsuccessful := []any{}
	for _, id := range ids {
		err := change(id)
		var f *fault
		if errors.As(err, &f) {
			code, _ := ec2Failure(f)
			unsuccessful = append(unsuccessful, map[string]any{"ResourceId": id, "Error": map[string]any{"Code": code, "Message": f.message}})
		} else if err != nil {
			return nil, err
		}
	}
	return unsuccessful, nil
}

// ec2NewRow is a new resource of a kind that another operation than its own
// Create makes, with the members that the kind generates and the given ones.
func (q *request) ec2NewRow(res *Resource, members map[string]any) row {
	r := row{Service: ec2Model, Region: q.region, Kind: res.Kind, ID: newID(res.ID, ""), Tags: map[string]string{}, Document: map[string]any{}}
	r.Name, r.ARN = r.ID, q.formatARN(res, r.ID, r.ID, nil)
	for member, value := range res.Generate {
		r.Document[member] = q.generated(value, r, nil)
	}
	r.Document[res.IDMember] = r.ID
	maps.Copy(r.Document, members)
	return r
}

// ec2NewTags is the tags of a request that makes resources of a kind in a handler
// of its own, once the caller may give them.
func (q *request) ec2NewTags(res *Resource) (map[string]string, error) {
	tags := map[string]string{}
	if sent, ok := q.input["TagSpecifications"]; ok {
		tags = q.tagsFrom(q.b.model.shape(q.official.Input).Members["TagSpecifications"].Shape, sent)
	}
	if len(tags) > maxTagsPerResource {
		return nil, &fault{kind: "tags", message: fmt.Sprintf("At most %d tags are supported per resource.", maxTagsPerResource)}
	}
	if len(tags) == 0 {
		return tags, nil
	}
	return tags, q.authorizeAction("ec2:CreateTags", q.ec2ARNs(res.ec2Type() + "/*")[0])
}
