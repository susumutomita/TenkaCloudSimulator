package catalog

import (
	"cmp"
	"database/sql"
	"maps"
	"slices"
	"strings"
	"time"
)

// EC2Tagged is a resource of the native stores with its tags.
type EC2Tagged struct {
	ID, Type string
	Tags     map[string]string
}

// ec2TagFilters are the documented filters of DescribeTags, beside tag:<key>.
var ec2TagFilters = map[string]string{"key": "Key", "resource-id": "ResourceId", "resource-type": "ResourceType", "value": "Value"}

var ec2TagOps = []Op{{Name: "DescribeTags", Kind: Native, Handle: (*request).ec2DescribeTags}}

// ec2DescribeTags lists every tag of the Region's EC2 resources, whichever store
// keeps the resource, by resource ID and key.
func (q *request) ec2DescribeTags() (map[string]any, error) {
	if err := q.authorizeAction("ec2:"+q.op.Name, "*"); err != nil {
		return nil, err
	}
	filters, _ := q.input["Filters"].([]any)
	if err := q.ec2ParseFilters(filters, ec2TagFilters); err != nil {
		return nil, err
	}
	if slices.ContainsFunc(q.filters, func(f EC2Filter) bool { return f.Name == "tag-key" }) {
		return nil, invalid("DescribeTags has no filter 'tag-key'; use key.")
	}
	network, err := q.ec2Network()
	if err != nil {
		return nil, err
	}
	var tagged []EC2Tagged
	// The filters run after this transaction, which other requests wait for.
	if err := q.readTogether(func(tx *sql.Tx) error {
		if tagged, err = network.Tags(q.ctx, tx, q.region); err != nil {
			return err
		}
		for _, res := range q.b.spec.Resources {
			rows, err := listRegion(tx, ec2Model, q.region, res.Kind)
			if err != nil {
				return err
			}
			for _, r := range rows {
				tagged = append(tagged, EC2Tagged{r.ID, res.ec2Type(), r.Tags})
			}
		}
		volumes, err := EBSVolumes(tx, q.region)
		if err != nil {
			return err
		}
		for _, v := range volumes {
			tagged = append(tagged, EC2Tagged{v.ID, "volume", v.Tags})
		}
		snapshots, err := EBSSnapshots(tx, q.region, time.Now())
		for _, s := range snapshots {
			tagged = append(tagged, EC2Tagged{s.ID, "snapshot", s.Tags})
		}
		return err
	}); err != nil {
		return nil, err
	}
	slices.SortFunc(tagged, func(a, b EC2Tagged) int { return strings.Compare(a.ID, b.ID) })
	var rows []row
	for _, resource := range tagged {
		for _, key := range slices.Sorted(maps.Keys(resource.Tags)) {
			value := resource.Tags[key]
			rows = append(rows, row{Tags: map[string]string{key: value}, Document: map[string]any{
				"Key": key, "ResourceId": resource.ID, "ResourceType": resource.Type, "Value": value}})
		}
	}
	return q.ec2Page("Tags", rows)
}

// ec2PageLimit is the largest page of the EC2 API, and the page of a request
// without MaxResults.
const ec2PageLimit = 1000

// ec2Page answers with one page of a list that is computed and not a stored
// kind: the rows that pass the filters. Its token holds a position in the list.
func (q *request) ec2Page(member string, rows []row) (map[string]any, error) {
	return q.ec2Pages([]string{member}, rows, func(row) string { return member })
}

// ec2Pages is ec2Page for an answer that has its rows in more than one member.
func (q *request) ec2Pages(members []string, rows []row, member func(row) string) (map[string]any, error) {
	limit, sent := q.input["MaxResults"].(int64)
	size, paged := q.b.model.shape(q.official.Input).Members["MaxResults"]
	if sent && q.b.model.shape(size.Shape).Min == nil && (limit < 5 || limit > ec2PageLimit) {
		return nil, invalid("MaxResults must be from 5 to %d.", ec2PageLimit)
	}
	if limit = cmp.Or(limit, ec2PageLimit); !paged {
		limit = int64(len(rows)) // DescribeAddresses has no pages
	}
	// Nobody waits for the rest of a long listing once the request is given up.
	rows = slices.DeleteFunc(rows, func(r row) bool { return q.ctx.Err() != nil || !q.ec2Selects(r) })
	if err := q.ctx.Err(); err != nil {
		return nil, err
	}
	request := maps.Clone(q.input)
	delete(request, "MaxResults")
	delete(request, "NextToken")
	scope, start := fingerprint(request, ""), int64(0)
	if token := dataText(q.input["NextToken"]); token != "" {
		after, valid := pageAfter(token, q.op.Name, q.region, scope)
		if !valid {
			return nil, &fault{kind: "token", message: "Invalid pagination token for this request."}
		}
		start = min(after, int64(len(rows)))
	}
	out, page := map[string]any{}, rows[start:]
	if int64(len(page)) > limit {
		page = page[:limit]
		out["NextToken"] = pageToken(q.op.Name, q.region, scope, start+limit)
	}
	for _, name := range members {
		out[name] = []any{}
	}
	for _, r := range page {
		out[member(r)] = append(out[member(r)].([]any), r.Document)
	}
	return q.ec2Answer(out), nil
}
