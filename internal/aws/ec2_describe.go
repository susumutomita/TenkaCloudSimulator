package aws

import (
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// Which rows a native Describe operation answers: identifiers, filters and pages.

const ec2FilterLimit = 10

type ec2Filter struct {
	name   string
	values []*regexp.Regexp
	source []string
}

// ec2Selection is what a request asks of a listing.
type ec2Selection struct {
	ids        []string
	filters    []ec2Filter
	maxResults int
	token      string
}

// ec2ListRow is one resource as a listing sees it. A fact is the values that a
// filter can match; seq orders the rows and is the position of a page token.
type ec2ListRow struct {
	seq   int64
	id    string
	facts map[string][]string
	tags  map[string]string
}

var (
	ec2ListFilter = regexp.MustCompile(`^Filter\.([1-9][0-9]?)\.(?:(Name)|Value\.([1-9][0-9]{0,2}))$`)
	ec2ListID     = regexp.MustCompile(`^(VpcId|SubnetId)\.([1-9][0-9]{0,2})$`)
)

// ec2FilterMembers collects the numbered filter members of a request.
type ec2FilterMembers struct {
	names  map[int]string
	values map[int]map[int]string
}

func (m *ec2FilterMembers) take(key, value string) bool {
	match := ec2ListFilter.FindStringSubmatch(key)
	if match == nil {
		return false
	}
	if m.names == nil {
		m.names, m.values = map[int]string{}, map[int]map[int]string{}
	}
	n, _ := strconv.Atoi(match[1])
	if match[2] != "" {
		m.names[n] = value
		return true
	}
	i, _ := strconv.Atoi(match[3])
	if m.values[n] == nil {
		m.values[n] = map[int]string{}
	}
	m.values[n][i] = value
	return true
}

// parse checks the filters against the documented ones that a listing
// evaluates, beside tag:<key> and tag-key.
func (m ec2FilterMembers) parse(known []string) ([]ec2Filter, *ec2Failure) {
	if len(m.names) > ec2FilterLimit || len(m.values) > ec2FilterLimit {
		return nil, ec2Invalid("InvalidParameterValue", "At most 10 filters are supported.")
	}
	var filters []ec2Filter
	for i := 1; i <= max(len(m.names), len(m.values)); i++ {
		filter := ec2Filter{name: m.names[i]}
		if !slices.Contains(known, filter.name) && filter.name != "tag-key" && !strings.HasPrefix(filter.name, "tag:") {
			return nil, ec2Invalid("InvalidParameterValue", "Filters must be numbered from 1 without gaps and named "+strings.Join(known, ", ")+", tag-key or tag:<key>.")
		}
		for n := 1; n <= len(m.values[i]); n++ {
			value, found := m.values[i][n]
			if !found || strings.Contains(value, `\`) {
				return nil, ec2Invalid("InvalidParameterValue", "Filter values must be numbered from 1 without gaps; escaped wildcards are not supported.")
			}
			pattern := strings.NewReplacer(`\*`, `.*`, `\?`, `.`).Replace(regexp.QuoteMeta(value))
			compiled, err := regexp.Compile(`^(?s:` + pattern + `)$`)
			if err != nil {
				return nil, ec2Invalid("InvalidParameterValue", "A filter value is too long.")
			}
			filter.values = append(filter.values, compiled)
			filter.source = append(filter.source, value)
		}
		if len(filter.values) == 0 {
			return nil, ec2Invalid("InvalidParameterValue", "A filter needs a value.")
		}
		filters = append(filters, filter)
	}
	return filters, nil
}

func (r ec2ListRow) matches(filters []ec2Filter) bool {
	for _, filter := range filters {
		facts := r.facts[filter.name]
		if key, tagged := strings.CutPrefix(filter.name, "tag:"); tagged {
			value, set := r.tags[key]
			if !set {
				return false
			}
			facts = []string{value}
		} else if filter.name == "tag-key" {
			facts = slices.Collect(maps.Keys(r.tags))
		}
		if !slices.ContainsFunc(filter.values, func(p *regexp.Regexp) bool { return slices.ContainsFunc(facts, p.MatchString) }) {
			return false
		}
	}
	return true
}

// choose returns the positions of the requested rows and the next token. A
// token belongs to one scope and to the filters of its request.
func (q ec2Selection) choose(scope []string, limit int, now time.Time, rows []ec2ListRow) ([]int, string, error) {
	for _, filter := range q.filters {
		scope = append(append(scope, "filter", filter.name), filter.source...)
	}
	after := int64(0)
	if q.token != "" {
		var valid bool
		if after, valid = catalog.EBSTokenPosition(scope, q.token, now); !valid {
			return nil, "", ec2Invalid("InvalidNextToken", "The page token is expired or belongs to another request.")
		}
	}
	if q.maxResults != 0 {
		limit = min(limit, q.maxResults)
	}
	out := []int{}
	for i, row := range rows {
		if row.seq <= after || len(q.ids) > 0 && !slices.Contains(q.ids, row.id) || !row.matches(q.filters) {
			continue
		}
		if len(out) == limit {
			return out, catalog.EBSToken(scope, rows[out[limit-1]].seq, now.Add(time.Hour)), nil
		}
		out = append(out, i)
	}
	return out, "", nil
}

// ec2NetworkListing is a listing of VPCs or subnets.
type ec2NetworkListing struct {
	member, malformed, missing string
	id                         *regexp.Regexp
	filters                    []string
	aliases                    map[string]string // the other documented name of a filter
}

var ec2NetworkListings = map[string]ec2NetworkListing{
	"DescribeVpcs": {"VpcId", "InvalidVpcID.Malformed", "InvalidVpcID.NotFound", ec2VPCIDPattern, []string{
		"cidr", "cidr-block-association.association-id", "cidr-block-association.cidr-block", "cidr-block-association.state", "dhcp-options-id",
		"ipv6-cidr-block-association.association-id", "ipv6-cidr-block-association.ipv6-cidr-block", "ipv6-cidr-block-association.ipv6-pool", "ipv6-cidr-block-association.state",
		"is-default", "owner-id", "state", "vpc-id"},
		map[string]string{"cidr-block": "cidr", "isDefault": "is-default"}},
	"DescribeSubnets": {"SubnetId", "InvalidSubnetID.Malformed", "InvalidSubnetID.NotFound", ec2SubnetIDPattern, []string{
		"availability-zone", "availability-zone-id", "cidr-block", "default-for-az",
		"ipv6-cidr-block-association.association-id", "ipv6-cidr-block-association.ipv6-cidr-block", "ipv6-cidr-block-association.state",
		"ipv6-native", "map-public-ip-on-launch", "owner-id", "state", "subnet-arn", "subnet-id", "vpc-id"},
		map[string]string{"availabilityZone": "availability-zone", "availabilityZoneId": "availability-zone-id", "cidr": "cidr-block", "cidrBlock": "cidr-block", "defaultForAz": "default-for-az"}},
}

// parseEC2NetworkListing reads a DescribeVpcs or DescribeSubnets request.
func parseEC2NetworkListing(action string, fields map[string][]string) (ec2Request, *ec2Failure) {
	listing, q := ec2NetworkListings[action], ec2Request{}
	ids, filters := map[int]string{}, ec2FilterMembers{}
	for key, values := range fields {
		if len(values) != 1 {
			return q, ec2Invalid("InvalidParameterValue", "Parameter "+key+" must be sent once.")
		}
		value, match := values[0], ec2ListID.FindStringSubmatch(key)
		switch {
		case key == "Action" || key == "Version":
		case key == "DryRun":
			if value != "true" && value != "false" {
				return q, ec2Invalid("InvalidParameterValue", "DryRun must be true or false.")
			}
			q.dryRun = value == "true"
		case key == "MaxResults":
			size, failure := parseEC2GatewayMaxResults(value)
			if failure != nil {
				return q, failure
			}
			q.selection.maxResults = size
		case key == "NextToken":
			q.selection.token = value
		case match != nil && match[1] == listing.member:
			if !listing.id.MatchString(value) {
				return q, ec2Invalid(listing.malformed, "Invalid id: \""+value+"\".")
			}
			n, _ := strconv.Atoi(match[2])
			ids[n] = value
		case filters.take(key, value):
		default:
			return q, ec2Invalid("UnsupportedOperation", "Parameter "+key+" is not supported by local "+action+".")
		}
	}
	for i := 1; i <= len(ids); i++ {
		if ids[i] == "" {
			return q, ec2Invalid("InvalidParameterValue", listing.member+" must be numbered from 1 without gaps.")
		}
		q.selection.ids = append(q.selection.ids, ids[i])
	}
	for i, name := range filters.names {
		if official := listing.aliases[name]; official != "" {
			filters.names[i] = official
		}
	}
	var failure *ec2Failure
	q.selection.filters, failure = filters.parse(listing.filters)
	return q, failure
}

// chooseNetwork keeps the VPCs or subnets that the request selects.
func chooseNetwork[T interface{ listed() ec2ListRow }](q ec2Selection, action, region string, resources []T) ([]T, string, error) {
	rows := make([]ec2ListRow, len(resources))
	for i, r := range resources {
		rows[i] = r.listed()
		rows[i].seq = int64(i + 1)
	}
	for _, id := range q.ids {
		if !slices.ContainsFunc(rows, func(r ec2ListRow) bool { return r.id == id }) {
			return nil, "", ec2Invalid(ec2NetworkListings[action].missing, "The ID '"+id+"' does not exist")
		}
	}
	chosen, next, err := q.choose([]string{action, region}, 1000, time.Now(), rows)
	out := make([]T, 0, len(chosen))
	for _, i := range chosen {
		out = append(out, resources[i])
	}
	return out, next, err
}
