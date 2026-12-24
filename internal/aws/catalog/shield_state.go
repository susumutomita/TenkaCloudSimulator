package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"sort"
	"time"
)

// AWS Shield Advanced subscription state, protections and protection groups.
// Nothing here observes traffic: no attack is ever detected or mitigated, and no
// response team member, e-mail address or telephone number is ever contacted.

const shieldSchema = `CREATE TABLE IF NOT EXISTS aws_shield_subscription(
	id INTEGER PRIMARY KEY CHECK(id=1),
	subscription_id TEXT NOT NULL,
	start_time INTEGER NOT NULL,
	auto_renew TEXT NOT NULL CHECK(auto_renew IN ('ENABLED','DISABLED')),
	proactive TEXT NOT NULL CHECK(proactive IN ('','ENABLED','DISABLED')),
	contacts TEXT NOT NULL,
	drt_role TEXT NOT NULL,
	drt_buckets TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS aws_shield_attacks(
	position INTEGER PRIMARY KEY,
	attack_id TEXT NOT NULL UNIQUE CHECK(attack_id GLOB 'synthetic-*'),
	document TEXT NOT NULL);`

const (
	// shieldTerm is the one-year commitment the DeleteSubscription
	// documentation names, in seconds.
	shieldTerm = 365 * 24 * 60 * 60
	// shieldRenewWindow is the last part of a term in which the UpdateSubscription
	// documentation allows AutoRenew to change.
	shieldRenewWindow = 30 * 24 * 60 * 60
	// shieldResourceQuota is the documented default quota of protected
	// resources per resource type.
	shieldResourceQuota = 1000
	// shieldGroupQuota and shieldMemberLimit are the documented default quotas of
	// protection groups per account and of Members in an ARBITRARY group.
	shieldGroupQuota  = 100
	shieldMemberLimit = 1000
	shieldBucketLimit = 10
	shieldDefaultPage = 20
)

// shieldTypes lists the ProtectedResourceType values in the order the
// subscription reports their limits.
var shieldTypes = []string{"CLOUDFRONT_DISTRIBUTION", "ROUTE_53_HOSTED_ZONE", "ELASTIC_IP_ALLOCATION", "CLASSIC_LOAD_BALANCER", "APPLICATION_LOAD_BALANCER", "GLOBAL_ACCELERATOR"}

var shieldARNTypes = []struct {
	pattern *regexp.Regexp
	kind    string
}{
	{regexp.MustCompile(`^arn:aws:cloudfront::(\d{12}):distribution/[A-Za-z0-9]+$`), "CLOUDFRONT_DISTRIBUTION"},
	{regexp.MustCompile(`^arn:aws:route53:::hostedzone/[A-Za-z0-9]+$`), "ROUTE_53_HOSTED_ZONE"},
	{regexp.MustCompile(`^arn:aws:ec2:[a-z0-9-]+:(\d{12}):eip-allocation/eipalloc-[0-9a-f]+$`), "ELASTIC_IP_ALLOCATION"},
	{regexp.MustCompile(`^arn:aws:elasticloadbalancing:[a-z0-9-]+:(\d{12}):loadbalancer/app/[A-Za-z0-9-]+/[0-9a-f]+$`), "APPLICATION_LOAD_BALANCER"},
	{regexp.MustCompile(`^arn:aws:elasticloadbalancing:[a-z0-9-]+:(\d{12}):loadbalancer/[A-Za-z0-9-]+$`), "CLASSIC_LOAD_BALANCER"},
	{regexp.MustCompile(`^arn:aws:globalaccelerator::(\d{12}):accelerator/[A-Za-z0-9-]+$`), "GLOBAL_ACCELERATOR"},
}

// shieldClassify names the resource type of a protectable resource ARN, or
// reports "" when the ARN has none of the documented formats. The account
// segment, where the ARN has one, is returned for the caller to compare.
func shieldClassify(arn string) (kind, account string) {
	for _, candidate := range shieldARNTypes {
		if m := candidate.pattern.FindStringSubmatch(arn); m != nil {
			if len(m) > 1 {
				account = m[1]
			}
			return candidate.kind, account
		}
	}
	return "", ""
}

// shieldSub is the single stored subscription of the team's account.
type shieldSub struct {
	id        string
	start     int64
	autoRenew string
	proactive string
	contacts  []any
	role      string
	buckets   []any
}

func shieldMissing(what string) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: what}
}

var errShieldNoSubscription = shieldMissing("The account has no Shield Advanced subscription.")

// shieldLoad reads the subscription, or errShieldNoSubscription.
func shieldLoad(db querier) (*shieldSub, error) {
	s := &shieldSub{}
	var contacts, buckets string
	err := db.QueryRow("SELECT subscription_id,start_time,auto_renew,proactive,contacts,drt_role,drt_buckets FROM aws_shield_subscription WHERE id=1").
		Scan(&s.id, &s.start, &s.autoRenew, &s.proactive, &contacts, &s.role, &buckets)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errShieldNoSubscription
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(contacts), &s.contacts); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(buckets), &s.buckets); err != nil {
		return nil, err
	}
	return s, nil
}

// shieldSave rewrites the mutable settings of the subscription.
func shieldSave(tx *sql.Tx, s *shieldSub) error {
	return exactlyOne(tx.Exec("UPDATE aws_shield_subscription SET start_time=?,auto_renew=?,proactive=?,contacts=?,drt_role=?,drt_buckets=? WHERE id=1",
		s.start, s.autoRenew, s.proactive, shieldJSON(s.contacts), s.role, shieldJSON(s.buckets)))
}

// shieldJSON encodes a list of decoded JSON values, which always encodes.
func shieldJSON(list []any) string {
	encoded, _ := json.Marshal(list)
	return string(encoded)
}

// term returns the start and end of the current commitment term. A
// subscription with AutoRenew ENABLED renews at the end of each term, so its
// term is the one that contains now; a subscription with AutoRenew DISABLED
// ends at the end of its first term.
func (s *shieldSub) term(now time.Time) (start, end int64) {
	start, end = s.start, s.start+shieldTerm
	if s.autoRenew == "ENABLED" && now.Unix() >= end {
		start += (now.Unix() - s.start) / shieldTerm * shieldTerm
		end = start + shieldTerm
	}
	return start, end
}

// shieldActive reports whether the subscription is in force at now.
func (s *shieldSub) active(now time.Time) bool {
	_, end := s.term(now)
	return now.Unix() < end
}

// shieldCurrent reads the subscription and refuses one whose single term has
// ended, because Shield Advanced is then no longer in force.
func (q *request) shieldCurrent(db querier) (*shieldSub, error) {
	s, err := shieldLoad(db)
	if err != nil {
		return nil, err
	}
	if !s.active(q.now()) {
		return nil, errShieldNoSubscription
	}
	return s, nil
}

// shieldAuthorize authorizes an operation that names no resource.
func (q *request) shieldAuthorize() error { return q.authorize("*") }

func (q *request) shieldARN(kind, id string) string {
	return "arn:aws:shield::" + q.e.cfg.Account + ":" + kind + "/" + id
}

// shieldResourceExists reports whether the protected resource exists in the
// native store of its type. Only these types are checked: a CloudFront
// distribution, a Route 53 hosted zone and an Application Load Balancer
// (through the provider hook) and a Global Accelerator standard accelerator.
func (q *request) shieldResourceExists(tx *sql.Tx, kind, arn string) (bool, error) {
	if kind != "GLOBAL_ACCELERATOR" {
		if q.e.cfg.ShieldResource == nil {
			return false, nil
		}
		return q.e.cfg.ShieldResource(q.ctx, tx, kind, arn)
	}
	r, err := findARN(tx, "globalaccelerator", arn)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && r.Kind == "accelerator", err
}

// shieldResourceFault is the InvalidResourceException of CreateProtection.
func shieldResourceFault(format string, args ...any) error {
	return &fault{kind: "validation", code: "InvalidResourceException", message: sprintf(format, args...)}
}

// shieldChecked refuses an ARN that does not name a protectable resource type,
// or names a type the simulator holds no native store for. It does not check
// the account: an ARN of another account is refused later because the native
// store holds no such resource.
func (q *request) shieldChecked(arn string) (string, error) {
	kind, _ := shieldClassify(arn)
	if kind == "" {
		return "", shieldResourceFault("ResourceArn does not name a CloudFront distribution, Route 53 hosted zone, Global Accelerator standard accelerator, Elastic IP allocation, Application Load Balancer or Classic Load Balancer.")
	}
	if kind == "ELASTIC_IP_ALLOCATION" || kind == "CLASSIC_LOAD_BALANCER" {
		return "", shieldResourceFault("The simulator holds no %s store to check the resource against, so it cannot be protected.", kind)
	}
	return kind, nil
}

// shieldProtectedARNs lists the resource ARNs of the existing protections.
func shieldProtections(db querier, region string) ([]row, error) {
	return list(db, "shield", region, "protection", "")
}

// shieldMembers computes the resources of a protection group from the
// protections that exist.
func shieldMembers(group row, protections []row) []any {
	out := []any{}
	pattern, _ := group.Document["Pattern"].(string)
	want, _ := group.Document["ResourceType"].(string)
	protected := map[string]bool{}
	for _, p := range protections {
		arn, _ := p.Document["ResourceArn"].(string)
		kind, _ := shieldClassify(arn)
		protected[arn] = true
		if pattern == "ALL" || pattern == "BY_RESOURCE_TYPE" && kind == want {
			out = append(out, arn)
		}
	}
	if pattern == "ARBITRARY" {
		members, _ := group.Document["Members"].([]any)
		for _, m := range members {
			if arn, _ := m.(string); protected[arn] {
				out = append(out, arn)
			}
		}
	}
	return out
}

// shieldPage selects one page of rows and the token that continues it.
func (q *request) shieldPage(rows []row, scope string) ([]row, string, error) {
	var after int64
	if token, sent := q.input["NextToken"].(string); sent {
		var ok bool
		if after, ok = pageAfter(token, q.op.Name, q.region, scope); !ok {
			return nil, "", &fault{kind: "token", code: "InvalidPaginationTokenException", message: "The NextToken does not belong to this request."}
		}
	}
	limit := shieldDefaultPage
	if size, sent := Number(q.input["MaxResults"]); sent {
		// The model allows 0 and documents no meaning for it; it is read as
		// "not sent", which gives the documented default page size.
		if limit = int(size); limit < 1 {
			limit = shieldDefaultPage
		}
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].Seq < rows[j].Seq })
	page := []row{}
	for _, r := range rows {
		if r.Seq <= after {
			continue
		}
		if len(page) == limit {
			return page, pageToken(q.op.Name, q.region, scope, page[len(page)-1].Seq), nil
		}
		page = append(page, r)
	}
	return page, "", nil
}

// shieldFilter reads the one value of an InclusionFilters list member.
func (q *request) shieldFilter(member string) (string, bool) {
	filters, _ := q.input["InclusionFilters"].(map[string]any)
	values, _ := filters[member].([]any)
	if len(values) != 1 {
		return "", false
	}
	text, _ := values[0].(string)
	return text, true
}

func sprintf(format string, args ...any) string { return invalid(format, args...).message }
