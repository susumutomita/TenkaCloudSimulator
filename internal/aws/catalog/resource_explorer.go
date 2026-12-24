package catalog

import (
	"database/sql"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
)

var rePlaceholder = regexp.MustCompile(`\{[^}]*\}`)

//go:embed resource_arn_formats.txt
var reReferenceText string

// reReferenceFormats holds every resource ARN format of the AWS service
// authorization reference (service:resource part, each placeholder as *),
// whether the simulator implements the resource or not, so no new kind of a
// specification ever needs an entry here.
var reReferenceFormats = sync.OnceValue(func() map[string]bool {
	formats := map[string]bool{}
	for line := range strings.Lines(reReferenceText) {
		formats[strings.TrimSuffix(line, "\n")] = true
	}
	return formats
})

// Resource Explorer search reads the inventory of this team's simulator at
// request time. There is no indexer: a row exists in the answer exactly when
// it exists in aws_catalog_resources, or in a native store that
// Config.ResourceExplorerInventory reads, inside the request's read
// transaction.
// Which kinds it returns follows from the specifications (reType): a kind whose
// ARN template is a resource ARN format of the AWS service authorization
// reference (reReferenceFormats) is searched unless its specification says that
// its records live elsewhere (Resource.Unsearched), and a row whose resource no
// longer exists (Resource.Gone) is left out. Native services outside the
// catalog (S3, DynamoDB, IAM, EC2, Lambda and others) keep their own stores;
// the server reads them through Config.ResourceExplorerInventory, which may
// report only the types in ResourceExplorerNativeTypes.

// InventoryResource is one resource of a native store outside the catalog.
// Region is "" for a global resource (IAM).
type InventoryResource struct {
	ARN, ResourceType, Region string
	Tags                      map[string]string
}

// ResourceExplorerNativeTypes are the resource types a native inventory may
// report, spelled as on the official "Resource types you can search for with
// Resource Explorer" page.
var ResourceExplorerNativeTypes = []string{
	"apigateway:restapis", "cloudformation:stack", "cloudfront:distribution", "cloudwatch:alarm", "cognito-idp:userpool",
	"dynamodb:table", "ec2:internet-gateway", "ec2:network-acl", "ec2:route-table", "ec2:security-group", "ec2:snapshot", "ec2:subnet", "ec2:volume", "ec2:vpc",
	"elasticloadbalancing:loadbalancer/app", "elasticloadbalancing:loadbalancer/net", "elasticloadbalancing:targetgroup",
	"iam:instance-profile", "iam:policy", "iam:role", "kms:key", "lambda:function", "logs:log-group", "route53:hostedzone", "s3:bucket",
	"secretsmanager:secret", "sns:topic", "sqs:queue", "ssm:document", "ssm:parameter", "wafv2:webacl",
}

const (
	reModel          = "resource-explorer-2"
	reDefaultsSchema = `CREATE TABLE IF NOT EXISTS aws_resource_explorer_defaults(
 region TEXT PRIMARY KEY, view_arn TEXT NOT NULL)`
	// reResultLimit is the official cap on the results a Search can reach.
	reResultLimit = 1000
	// rePageSize is the simulator's page size when MaxResults is absent.
	rePageSize = 100
)

// reUnauthorized is the 401 the operation documents for a Region without a
// usable default view; one answer covers "none" and "not permitted".
func reUnauthorized() error {
	return &fault{kind: "denied", code: "UnauthorizedException", message: "The Region has no default view, or the principal may not search it."}
}

// reARN is the part of an ARN a query filters on.
type reARN struct{ service, region, account, resource string }

func parseREARN(arn string) (reARN, bool) {
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) != 6 || parts[0] != "arn" || parts[2] == "" || parts[5] == "" {
		return reARN{}, false
	}
	return reARN{parts[2], parts[3], parts[4], parts[5]}, true
}

// typeSegment is the resource type of an ARN resource part: the text before
// its first / or :.
func (a reARN) typeSegment() string {
	// Some services write the resource part as /type/id; the type is then the
	// first segment after the leading slash.
	resource := strings.TrimPrefix(a.resource, "/")
	if i := strings.IndexAny(resource, "/:"); i >= 0 {
		return resource[:i]
	}
	return resource
}

type reTypeEntry struct{ service, resourceType string }

// reKind is what the search needs to know about a kind it can return.
type reKind struct {
	resourceType string
	gone         func(*request, querier, row) (bool, error)
}

// reType is the resource type the search reports for a kind, or "" for a kind
// it never returns: an account or Region setting (Singleton), records that are
// not rows of the catalog table (Supplied, Unsearched), an object whose ARN is
// not a resource ARN format of its own service in the AWS service authorization
// reference (a zonal shift is known by its load balancer's ARN), a kind whose
// ARN carries the account right after the type, and a child kind whose first
// ARN segment equals its parent's, because the type would then be ambiguous.
func reType(spec *Service, res *Resource) string {
	arn, ok := parseREARN(res.ARN)
	segment := arn.typeSegment()
	if !ok || arn.service != spec.IAMPrefix || res.Singleton || res.Supplied != nil || res.Unsearched != "" ||
		!reReferenceFormats()[arn.service+":"+rePlaceholder.ReplaceAllString(arn.resource, "*")] ||
		segment == "" || strings.Contains(segment, "{") ||
		strings.HasPrefix(strings.TrimPrefix(arn.resource, "/"), segment+"/{account}/") {
		return ""
	}
	if parent := spec.resource(res.Parent); parent != nil {
		if parentARN, ok := parseREARN(parent.ARN); ok && parentARN.typeSegment() == segment {
			return ""
		}
	}
	return arn.service + ":" + segment
}

// reInventory derives, once, the kinds the search can report with their
// resource types, and the sorted list of all types.
func (e *Engine) reInventory() (map[[2]string]reKind, []reTypeEntry) {
	e.reOnce.Do(func() {
		e.reKinds = map[[2]string]reKind{}
		seen := map[string]bool{}
		for _, b := range e.bindings {
			for _, res := range b.spec.Resources {
				id := reType(b.spec, res)
				if id == "" {
					continue
				}
				e.reKinds[[2]string{b.spec.Model, res.Kind}] = reKind{id, res.Gone}
				if !seen[id] {
					seen[id] = true
					service, _, _ := strings.Cut(id, ":")
					e.reTypes = append(e.reTypes, reTypeEntry{service, id})
				}
			}
		}
		if e.cfg.ResourceExplorerInventory != nil {
			for _, id := range ResourceExplorerNativeTypes {
				if !seen[id] {
					seen[id] = true
					service, _, _ := strings.Cut(id, ":")
					e.reTypes = append(e.reTypes, reTypeEntry{service, id})
				}
			}
		}
		sort.Slice(e.reTypes, func(i, j int) bool { return e.reTypes[i].resourceType < e.reTypes[j].resourceType })
	})
	return e.reKinds, e.reTypes
}

// reViewChecks refuses view members the simulator would store but ignore.
func reViewChecks(input map[string]any) error {
	if filters, ok := input["Filters"].(map[string]any); ok {
		text, _ := filters["FilterString"].(string)
		if _, err := parseResourceQuery(text); err != nil {
			return err
		}
	}
	if list, ok := input["IncludedProperties"].([]any); ok {
		for _, item := range list {
			if property, _ := item.(map[string]any); property["Name"] != "tags" {
				return Failure("ValidationException", "The only included property the simulator can report is tags.")
			}
		}
	}
	return nil
}

func createViewChecks(input map[string]any) error {
	if err := accountScopeView(input); err != nil {
		return err
	}
	return reViewChecks(input)
}

// reSingleAggregator enforces one aggregator index per account, in the
// transaction that writes the new type.
func reSingleAggregator(tx *sql.Tx, index row) error {
	if index.Document["Type"] != "AGGREGATOR" {
		return nil
	}
	var others int
	if err := tx.QueryRow(`SELECT count(*) FROM aws_catalog_resources WHERE service=? AND kind='index' AND arn<>? AND json_extract(document,'$.Type')='AGGREGATOR'`, reModel, index.ARN).Scan(&others); err != nil {
		return err
	}
	if others > 0 {
		return &fault{kind: "conflict", message: "The account already has an aggregator index; demote it to LOCAL first."}
	}
	return nil
}

// reIndexes lists the indexes of every Region, keyed by Region.
func reIndexes(tx querier) (map[string]row, error) {
	rows, err := listKind(tx, reModel, "index")
	if err != nil {
		return nil, err
	}
	out := map[string]row{}
	for _, r := range rows {
		out[r.Region] = r
	}
	return out, nil
}

func sortedRegions(indexes map[string]row, keep func(row) bool) []any {
	var regions []string
	for region, index := range indexes {
		if keep(index) {
			regions = append(regions, region)
		}
	}
	sort.Strings(regions)
	out := make([]any, len(regions))
	for i, region := range regions {
		out[i] = region
	}
	return out
}

func (q *request) reProject(value map[string]any) (map[string]any, error) {
	enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	raw, ok := enc.project(q.official.Output, value, 0)
	if !ok {
		return nil, errors.New("cannot encode Resource Explorer output")
	}
	return raw.(map[string]any), nil
}

func (q *request) reGetIndex() (map[string]any, error) {
	if err := q.rejectUnconsumed(nil); err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	indexes, err := reIndexes(q.e.store.db)
	if err != nil {
		return nil, err
	}
	index, ok := indexes[q.region]
	if !ok {
		return nil, &fault{kind: "notfound", message: "This Region has no index."}
	}
	out := map[string]any{"Arn": index.ARN, "Type": index.Document["Type"], "State": index.Document["State"],
		"CreatedAt": index.Document["CreatedAt"], "LastUpdatedAt": index.Document["LastUpdatedAt"]}
	// Replication is a view of the stored indexes: a search through an
	// aggregator reads every Region that has an index.
	if index.Document["Type"] == "AGGREGATOR" {
		if from := sortedRegions(indexes, func(other row) bool { return other.Region != q.region }); len(from) > 0 {
			out["ReplicatingFrom"] = from
		}
	} else if to := sortedRegions(indexes, func(other row) bool { return other.Document["Type"] == "AGGREGATOR" }); len(to) > 0 {
		out["ReplicatingTo"] = to
	}
	if len(index.Tags) > 0 {
		tags := map[string]any{}
		for key, value := range index.Tags {
			tags[key] = value
		}
		out["Tags"] = tags
	}
	return q.reProject(out)
}

func (q *request) reSupportedTypes() (map[string]any, error) {
	if err := q.rejectUnconsumed(map[string]bool{"MaxResults": true, "NextToken": true}); err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	_, types := q.e.reInventory()
	var after int64
	if token, ok := q.input["NextToken"].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, q.region, ""); !valid || after > int64(len(types)) {
			return nil, invalid("Invalid NextToken for ListSupportedResourceTypes.")
		}
	}
	limit := int64(rePageSize)
	if count, ok := q.input["MaxResults"].(int64); ok {
		limit = count
	}
	end := min(after+limit, int64(len(types)))
	items := []any{}
	for _, t := range types[after:end] {
		items = append(items, map[string]any{"Service": t.service, "ResourceType": t.resourceType})
	}
	out := map[string]any{"ResourceTypes": items}
	if end < int64(len(types)) {
		out["NextToken"] = pageToken(q.op.Name, q.region, "", end)
	}
	return q.reProject(out)
}

func (q *request) reAssociateDefaultView() (map[string]any, error) {
	if err := q.rejectUnconsumed(map[string]bool{"ViewArn": true}); err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	arn, _ := q.input["ViewArn"].(string)
	err := q.commit(func(tx *sql.Tx) error {
		view, err := find(tx, reModel, q.region, "view", "", arn)
		if err != nil || view.ARN != arn {
			if err == nil || errors.Is(err, sql.ErrNoRows) {
				return &fault{kind: "notfound", message: "The view does not exist in this Region."}
			}
			return err
		}
		_, err = tx.Exec(`INSERT INTO aws_resource_explorer_defaults(region, view_arn) VALUES(?,?)
 ON CONFLICT(region) DO UPDATE SET view_arn=excluded.view_arn`, q.region, arn)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.reProject(map[string]any{"ViewArn": arn})
}

// reDefaultView returns the Region's default view ARN when that view still
// exists, otherwise "".
func (q *request) reDefaultView(db querier) (string, error) {
	var arn string
	err := db.QueryRow(`SELECT view_arn FROM aws_resource_explorer_defaults WHERE region=?`, q.region).Scan(&arn)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	view, err := find(db, reModel, q.region, "view", "", arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && view.ARN != arn {
		return "", nil
	}
	return arn, err
}

func (q *request) reGetDefaultView() (map[string]any, error) {
	if err := q.rejectUnconsumed(nil); err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	arn, err := q.reDefaultView(q.e.store.db)
	if err != nil {
		return nil, err
	}
	if arn == "" {
		return nil, &fault{kind: "notfound", message: "This Region has no default view."}
	}
	return q.reProject(map[string]any{"ViewArn": arn})
}

func (q *request) reDisassociateDefaultView() (map[string]any, error) {
	if err := q.rejectUnconsumed(nil); err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		result, err := tx.Exec(`DELETE FROM aws_resource_explorer_defaults WHERE region=?`, q.region)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n == 0 {
			if err != nil {
				return err
			}
			return &fault{kind: "notfound", message: "This Region has no default view."}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// reMatch is one inventory resource that passed the query.
// Catalog rows come first in creation order (seq > 0); native resources
// follow in ARN order (seq 0) and have no catalog service and kind.
type reMatch struct {
	resource reResource
	seq      int64
	kind     [2]string
}

// reNativeMatches reads the native stores in the caller's read transaction and
// keeps the resources the index covers and the query matches, in ARN order.
// A resource whose type is not a declared native type, whose ARN does not
// parse is an internal fault, not an answer; a repeated ARN is reported once.
func (q *request) reNativeMatches(tx *sql.Tx, regions map[string]bool, query reQuery, seen map[string]bool) ([]reMatch, error) {
	if q.e.cfg.ResourceExplorerInventory == nil {
		return nil, nil
	}
	listed, err := q.e.cfg.ResourceExplorerInventory(q.ctx, tx)
	if err != nil {
		return nil, err
	}
	sort.Slice(listed, func(i, j int) bool { return listed[i].ARN < listed[j].ARN })
	var matches []reMatch
	for _, item := range listed {
		parsed, valid := parseREARN(item.ARN)
		service, _, _ := strings.Cut(item.ResourceType, ":")
		if !valid || !slices.Contains(ResourceExplorerNativeTypes, item.ResourceType) || parsed.service != service {
			return nil, fmt.Errorf("native inventory reported an invalid resource %q", item.ARN)
		}
		// One ARN is reported once, so a repeat never takes a page slot.
		if seen[item.ARN] {
			continue
		}
		seen[item.ARN] = true
		region := item.Region
		if region == "" {
			region = "global"
		} else if !regions[region] {
			continue
		}
		account := parsed.account
		if account == "" {
			account = q.e.cfg.Account
		}
		resource := reResource{arn: item.ARN, service: service, resourceType: item.ResourceType, region: region, account: account, tags: item.Tags}
		if resource.tags == nil {
			resource.tags = map[string]string{}
		}
		if query.matches(resource) {
			matches = append(matches, reMatch{resource: resource})
		}
	}
	return matches, nil
}

// reNativeToken and reNativeAfter encode a page position inside the native
// part of a result: the last reported ARN.
func reNativeToken(op, region, scope, arn string) string {
	return pageDigest(op, region, scope) + "n" + base64.RawURLEncoding.EncodeToString([]byte(arn))
}

func reNativeAfter(text, op, region, scope string) (string, bool) {
	digest := pageDigest(op, region, scope)
	if len(text) < len(digest)+2 || text[:len(digest)] != digest || text[len(digest)] != 'n' {
		return "", false
	}
	arn, err := base64.RawURLEncoding.DecodeString(text[len(digest)+1:])
	if err != nil || len(arn) == 0 || reNativeToken(op, region, scope, string(arn)) != text {
		return "", false
	}
	return string(arn), true
}

// reInventoryRows reads, in the caller's read transaction, the resources the
// index of the called Region can answer with, in creation order.
func (q *request) reInventoryRows(tx *sql.Tx, regions map[string]bool, query reQuery, limit int) ([]reMatch, error) {
	kinds, _ := q.e.reInventory()
	rows, err := tx.Query(`SELECT service, kind, arn, tags, seq FROM aws_catalog_resources ORDER BY seq`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var matches []reMatch
	seen := map[string]bool{}
	for rows.Next() {
		var service, kind, arn, tagText string
		var seq int64
		if err := rows.Scan(&service, &kind, &arn, &tagText, &seq); err != nil {
			return nil, err
		}
		id := kinds[[2]string{service, kind}].resourceType
		parsed, valid := parseREARN(arn)
		if id == "" || !valid || parsed.service+":"+parsed.typeSegment() != id {
			continue
		}
		seen[arn] = true
		region := parsed.region
		if region == "" {
			region = "global"
		} else if !regions[region] {
			continue
		}
		tags := map[string]string{}
		if err := json.Unmarshal([]byte(tagText), &tags); err != nil || tags == nil {
			return nil, errors.New("catalog resource tags are corrupt; preserved for explicit repair")
		}
		account := parsed.account
		if account == "" {
			account = q.e.cfg.Account
		}
		resource := reResource{arn: arn, service: parsed.service, resourceType: id, region: region, account: account, tags: tags}
		if !query.matches(resource) {
			continue
		}
		matches = append(matches, reMatch{resource, seq, [2]string{service, kind}})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	live := matches[:0]
	for _, m := range matches {
		if gone := kinds[m.kind].gone; gone != nil {
			stored, err := findARN(tx, m.kind[0], m.resource.arn)
			if err != nil {
				return nil, err
			}
			if ended, err := gone(q, tx, stored); err != nil {
				return nil, err
			} else if ended {
				continue
			}
		}
		live = append(live, m)
	}
	matches = live
	native, err := q.reNativeMatches(tx, regions, query, seen)
	if err != nil {
		return nil, err
	}
	matches = append(matches, native...)
	if limit > 0 && len(matches) > limit+1 {
		matches = matches[:limit+1]
	}
	return matches, nil
}

// reSearch serves Search and ListResources.
func (q *request) reSearch() (map[string]any, error) {
	search := q.op.Name == "Search"
	consumed := map[string]bool{"MaxResults": true, "ViewArn": true, "NextToken": true, "Filters": !search, "QueryString": search}
	if err := q.rejectUnconsumed(consumed); err != nil {
		return nil, err
	}
	text, _ := q.input["QueryString"].(string)
	if filters, ok := q.input["Filters"].(map[string]any); ok {
		text, _ = filters["FilterString"].(string)
	}
	query, err := parseResourceQuery(text)
	if err != nil {
		return nil, err
	}
	// Authorize the named view before reading anything about it. Without a
	// ViewArn the Region's default view is used and every failure to reach it
	// is the one documented 401.
	arn, _ := q.input["ViewArn"].(string)
	explicit := arn != ""
	if explicit && !strings.HasPrefix(arn, "arn:") {
		return nil, invalid("ViewArn must be the ARN of a view.")
	}
	if !explicit {
		if arn, err = q.reDefaultView(q.e.store.db); err != nil {
			return nil, err
		}
		if arn == "" {
			return nil, reUnauthorized()
		}
	}
	if err := q.authorize(arn); err != nil {
		var denied *fault
		if !explicit && errors.As(err, &denied) && denied.kind == "denied" {
			return nil, reUnauthorized()
		}
		return nil, err
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	view, err := find(tx, reModel, q.region, "view", "", arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && view.ARN != arn {
		if !explicit {
			return nil, reUnauthorized()
		}
		return nil, &fault{kind: "notfound", message: "The view does not exist in this Region."}
	}
	if err != nil {
		return nil, err
	}
	filterText := ""
	if filters, ok := view.Document["Filters"].(map[string]any); ok {
		filterText, _ = filters["FilterString"].(string)
	}
	viewQuery, err := parseResourceQuery(filterText)
	if err != nil {
		return nil, Failure("ValidationException", "The view filter is outside the query subset the simulator can evaluate; update the view.")
	}
	tags := false
	if list, ok := view.Document["IncludedProperties"].([]any); ok {
		for _, item := range list {
			property, _ := item.(map[string]any)
			tags = tags || property["Name"] == "tags"
		}
	}
	if !tags && (query.usesTags() || viewQuery.usesTags()) {
		return nil, Failure("ValidationException", "Tag filters need a view that includes the tags property.")
	}
	indexes, err := reIndexes(tx)
	if err != nil {
		return nil, err
	}
	index, ok := indexes[q.region]
	if !ok {
		return nil, &fault{kind: "notfound", message: "This Region has no index to search."}
	}
	// A local index answers for its own Region. An aggregator answers for every
	// Region that has an index. Global resources come with any index.
	regions := map[string]bool{q.region: true}
	if index.Document["Type"] == "AGGREGATOR" {
		for region := range indexes {
			regions[region] = true
		}
	}
	// Only Search is limited to the first 1,000 results; ListResources pages
	// through every match.
	resultCap := 0
	if search {
		resultCap = reResultLimit
	}
	matches, err := q.reInventoryRows(tx, regions, reQuery{append(append([]reTerm{}, viewQuery.terms...), query.terms...)}, resultCap)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	complete := resultCap == 0 || len(matches) <= resultCap
	if resultCap > 0 {
		matches = matches[:min(len(matches), resultCap)]
	}
	scope := fmt.Sprintf("%s\x00%d\x00%d\x00%s", view.ARN, view.Seq, view.Generation, text)
	// A token continues after a catalog row (its seq) or, once the catalog
	// rows are exhausted, after a native resource (its ARN).
	var after int64
	afterARN := ""
	if token, ok := q.input["NextToken"].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, q.region, scope); !valid {
			if afterARN, valid = reNativeAfter(token, q.op.Name, q.region, scope); !valid {
				return nil, invalid("Invalid NextToken for this operation, Region, view and query.")
			}
		}
	}
	limit := rePageSize
	if count, ok := q.input["MaxResults"].(int64); ok {
		limit = int(count)
	}
	now := q.now().Format("2006-01-02T15:04:05.999999999Z07:00")
	resources, last := []any{}, reMatch{}
	tagData := map[int]any{}
	next := ""
	for _, m := range matches {
		if afterARN != "" && (m.seq > 0 || m.resource.arn <= afterARN) || afterARN == "" && m.seq > 0 && m.seq <= after {
			continue
		}
		if len(resources) == limit {
			if last.seq > 0 {
				next = pageToken(q.op.Name, q.region, scope, last.seq)
			} else {
				next = reNativeToken(q.op.Name, q.region, scope, last.resource.arn)
			}
			break
		}
		item := map[string]any{"Arn": m.resource.arn, "OwningAccountId": m.resource.account, "Region": m.resource.region,
			"ResourceType": m.resource.resourceType, "Service": m.resource.service, "LastReportedAt": now}
		if tags && len(m.resource.tags) > 0 {
			keys := make([]string, 0, len(m.resource.tags))
			for key := range m.resource.tags {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			data := make([]any, len(keys))
			for i, key := range keys {
				data[i] = map[string]any{"Key": key, "Value": m.resource.tags[key]}
			}
			// The official Data member is a document; the shared projector
			// accepts only an object there, so the list is set after projection.
			item["Properties"] = []any{map[string]any{"Name": "tags", "LastReportedAt": now, "Data": map[string]any{}}}
			tagData[len(resources)] = data
		}
		resources = append(resources, item)
		last = m
	}
	out := map[string]any{"Resources": resources, "ViewArn": view.ARN}
	if next != "" {
		out["NextToken"] = next
	}
	if search {
		out["Count"] = map[string]any{"TotalResources": int64(len(matches)), "Complete": complete}
	}
	projected, err := q.reProject(out)
	if err != nil {
		return nil, err
	}
	for i, data := range tagData {
		item := projected["Resources"].([]any)[i].(map[string]any)
		item["Properties"].([]any)[0].(map[string]any)["Data"] = data
	}
	return projected, nil
}
