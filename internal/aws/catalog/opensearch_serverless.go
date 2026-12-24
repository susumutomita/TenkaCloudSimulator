package catalog

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Amazon OpenSearch Serverless: collections of type SEARCH and the policies
// that open them. A collection row owns its indexes in the tables of
// opensearch.go, and opensearch_collection.go serves its endpoint. A policy is
// kept as the text that was sent; every request to an endpoint reads the
// stored policies, so a change holds from the next request on.

const (
	aossModel      = "opensearchserverless"
	aossCollection = "collection"
	aossEncryption = "encryptionPolicy"
	aossNetwork    = "networkPolicy"
	aossAccess     = "accessPolicy"
	// aossPolicyBytes is the AWS quota for the size of each kind of policy.
	aossPolicyBytes = 10240
	// aossMaxPolicies is the simulator's own limit for each kind: one request
	// to an endpoint evaluates all of them.
	aossMaxPolicies = 50
)

var openSearchServerless = &Service{
	Model: aossModel, Title: "Amazon OpenSearch Serverless", IAMPrefix: "aoss", Issues: []int{1095},
	Resources: []*Resource{
		{Kind: aossCollection, Shape: "CollectionDetail", Summary: "CollectionSummary", ID: "alnum:20",
			ARN:       "arn:{partition}:aoss:{region}:{account}:collection/{id}",
			ARNMember: "arn", NameMember: "name", IDMember: "id", Unique: true, Limit: 20, TagOnCreate: "TagResource",
			Generate:        map[string]any{"status": "ACTIVE", "kmsKeyArn": "auto", "createdDate": "$now", "lastModifiedDate": "$now"},
			ProjectResponse: aossView, CheckCreate: aossEncrypted},
		aossPolicyKind(aossEncryption, "SecurityPolicy"),
		aossPolicyKind(aossNetwork, "SecurityPolicy"),
		aossPolicyKind(aossAccess, "AccessPolicy"),
	},
	Ops: slices.Concat([]Op{
		{Name: "CreateCollection", Kind: Create, Resource: aossCollection, Element: "CreateCollectionDetail", Check: aossSearchOnly, AuthorizeResource: aossAnyResource},
		{Name: "BatchGetCollection", Kind: List, Resource: aossCollection, ListRequiresWildcard: true, Names: "ids", Failures: "collectionErrorDetails", Handle: aossCollections},
		{Name: "ListCollections", Kind: List, Resource: aossCollection, ListRequiresWildcard: true, DefaultPage: 20, Accept: []string{"collectionFilters"}, Keep: aossFiltered},
		{Name: "UpdateCollection", Kind: Update, Resource: aossCollection, Lookup: "id", By: "id", Element: "UpdateCollectionDetail",
			Fields: []string{"description"}, Accept: []string{"clientToken"}, Touch: []string{"lastModifiedDate"}, Replay: true},
		{Name: "DeleteCollection", Kind: Delete, Resource: aossCollection, Lookup: "id", By: "id", Element: "DeleteCollectionDetail",
			Accept: []string{"clientToken"}, Set: map[string]any{"status": "DELETING"}, Handle: openSearchDeleteDomain, Described: true},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn", Check: aossTaggable},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn", Check: aossTaggable},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn", Check: aossTaggable},
	},
		aossPolicyOps("SecurityPolicy", "SecurityPolicies", map[string]string{"encryption": aossEncryption, "network": aossNetwork}),
		aossPolicyOps("AccessPolicy", "AccessPolicies", map[string]string{"data": aossAccess})),
	Bounds: []string{
		"Collections of type SEARCH with a bounded local document store, and the encryption, network and data access policies that open them. No OpenSearch Compute Unit, shard, replica or dashboard exists. The types TIMESERIES and VECTORSEARCH, or no type, are refused with UnknownOperationException (HTTP 501), as is every operation that is not listed, including VPC endpoints, security configurations (SAML), lifecycle policies, account settings, GetPoliciesStats and the index operations of the control plane.",
		"CreateCollection needs an encryption policy whose rule matches the name and answers ValidationException without one. A collection is ACTIVE at once, because its endpoint then answers. standbyReplicas ENABLED is refused, since no replica exists. BatchGetCollection returns collectionEndpoint, a path on the local listener that names the Region and the collection ID; the ID is new for every collection. No dashboardEndpoint is returned.",
		"A network policy is deleted only after no rule matches a collection. A list filter for resources takes the forms collection/NAME and index/NAME/INDEX of the policies. A policy has at most 10240 bytes (the AWS quota) and exactly the documented members. Refused with ValidationException are KmsARN and AWSOwnedKey false (no document is encrypted with a local KMS key), AllowFromPublic false (it needs a VPC endpoint or an AWS service as the source, and neither exists), SAML principals and rules for model resources. The simulator keeps at most 50 policies of each kind and 20 collections per Region.",
		"A request to the endpoint is signed for aoss with the dummy TCSIM credentials or, like the requests of the local console, unsigned with the header X-Simulator-Service: aoss. It needs aoss:APIAccessAll on the collection ARN (HTTP 403), a network policy that opens the collection to public networks (HTTP 401) and a data access policy that grants the caller the permission of the operation on the index (HTTP 403). Served are PUT, GET, HEAD and DELETE /{index}, GET, PUT and POST /{index}/_mapping, PUT, GET and DELETE /{index}/_doc/{id}, and GET and POST /{index}/_search; everything else answers HTTP 501. Mappings, documents, search and their limits are those of the Amazon OpenSearch Service domains here.",
	},
}

func aossPolicyKind(kind, shape string) *Resource {
	return &Resource{Kind: kind, Shape: shape + "Detail", Summary: shape + "Summary", ID: "name",
		// AWS gives policies no ARN: this one only keys the row.
		ARN: "arn:{partition}:aoss:{region}:{account}:" + kind + "/{name}", NameMember: "name", Unique: true, Limit: aossMaxPolicies,
		Token: "policyVersion", TokenID: "alnum:20", Generate: map[string]any{"createdDate": "$now", "lastModifiedDate": "$now"},
		ProjectResponse: aossView, CheckCreate: aossCheckPolicy}
}

// aossPolicyOps binds the five operations of a family of policies. The member
// type tells the kind, and a policy name is unique within its type.
func aossPolicyOps(name, plural string, kinds map[string]string) []Op {
	token, match := []string{"clientToken"}, []string{"type"}
	ops := []Op{
		{Name: "Create" + name, Kind: Create},
		{Name: "Get" + name, Kind: Read, Lookup: "name", By: "name", Match: match},
		{Name: "List" + plural, Kind: List, DefaultPage: 20, Filters: map[string]string{"type": "type"}, Accept: []string{"resource"}, Handle: aossPolicies},
		{Name: "Update" + name, Kind: Update, Lookup: "name", By: "name", Match: match, Token: "policyVersion", Fields: []string{"description", "policy"},
			Accept: token, Touch: []string{"lastModifiedDate"}, Replay: true, CheckUpdate: func(db querier, _, next row) error { return aossCheckPolicy(db, next) }},
		{Name: "Delete" + name, Kind: Delete, Lookup: "name", By: "name", Match: match, Accept: token, CheckDelete: aossDetached},
	}
	for i := range ops {
		ops[i].Resource, ops[i].KindBy, ops[i].Kinds, ops[i].AuthorizeResource = kinds[slices.Sorted(maps.Keys(kinds))[0]], "type", kinds, aossAnyResource
	}
	return ops
}

// aossAnyResource: the service authorization reference gives a resource type
// only to the actions on one existing collection.
func aossAnyResource(*request, string) string { return "*" }

func aossTaggable(input map[string]any) error {
	if !strings.Contains(dataText(input["resourceArn"]), ":collection/") {
		return &fault{kind: "notfound", message: "Only collections can be tagged."}
	}
	return nil
}

func aossSearchOnly(input map[string]any) error {
	if kind := dataText(input["type"]); kind != "SEARCH" {
		return &fault{kind: "unimplemented", message: "The simulator implements collections of type SEARCH only; send type SEARCH. No vector engine and no time series storage exists."}
	}
	if input["standbyReplicas"] == "ENABLED" {
		return invalid("standbyReplicas ENABLED is not supported: the simulator has no replica. Omit it or send DISABLED.")
	}
	return nil
}

// aossView turns a stored document into the official output: dates in
// milliseconds and the policy as a JSON value.
func aossView(document map[string]any) {
	for _, member := range []string{"createdDate", "lastModifiedDate"} {
		if at, err := time.Parse(time.RFC3339Nano, dataText(document[member])); err == nil {
			document[member] = at.UnixMilli()
		}
	}
	if text, ok := document["policy"].(string); ok {
		document["policy"] = json.RawMessage(text)
	}
}

func aossFiltered(input, document map[string]any) bool {
	filters, _ := input["collectionFilters"].(map[string]any)
	for member, want := range filters {
		if document[member] != want {
			return false
		}
	}
	return true
}

// aossPolicies lists the policies with a rule for one of the resources of the
// request. A resource has the form it has in a rule, so the work is bounded by
// the stored patterns times the 1,000 values of the model, and it ends between
// two policies when the client is gone.
func aossPolicies(q *request) (map[string]any, error) {
	values, sent := q.input["resource"].([]any)
	if !sent {
		return q.executeKind()
	}
	var wanted [][]string
	for _, value := range values {
		text := dataText(value)
		if !aossNamed(strings.HasPrefix(text, "index/"), text) {
			return nil, invalid("Every resource must have the form collection/NAME or index/NAME/INDEX, where a name may be a prefix followed by *.")
		}
		wanted = append(wanted, strings.Split(text, "/"))
	}
	op := *q.op
	op.Keep = func(_, document map[string]any) bool {
		statements, err := aossDecode(dataText(document["policy"]))
		return err == nil && q.ctx.Err() == nil && slices.ContainsFunc(statements, func(s aossStatement) bool {
			return slices.ContainsFunc(s.Rules, func(rule aossRule) bool { return slices.ContainsFunc(wanted, rule.covers) })
		})
	}
	q.op = &op
	out, err := q.executeKind()
	return out, cmp.Or(err, q.ctx.Err())
}

// aossCollections serves BatchGetCollection, which names collections either by
// ID or by name, and adds the endpoint of the local document store.
func aossCollections(q *request) (map[string]any, error) {
	member := "ids"
	if _, ok := q.input["names"]; ok {
		member = "names"
	}
	wanted, _ := q.input[member].([]any)
	if len(q.input) != 1 || len(wanted) == 0 {
		return nil, invalid("Send either ids or names.")
	}
	op, single := *q.op, strings.TrimSuffix(member, "s")
	op.Names = member
	op.FailureItem = map[string]any{single: "$name", "errorCode": "NOT_FOUND", "errorMessage": "The specified Collection is not found."}
	op.Keep = func(_, document map[string]any) bool { return slices.Contains(wanted, document[single]) }
	q.op = &op
	out, err := q.executeKind()
	if base, ok := openSearchListener(q.ctx, q.tls); ok && err == nil {
		for _, item := range out["collectionDetails"].([]any) {
			detail := item.(map[string]any)
			detail["collectionEndpoint"] = base + aossPathPrefix + q.region + "/" + dataText(detail["id"])
		}
	}
	return out, err
}

// aossStatement is one statement of a policy; an encryption policy is a single
// one. Each kind of policy has only the members aossMembers lists for it.
type aossStatement struct {
	Description                  string
	Rules                        []aossRule
	Principal                    []string
	AWSOwnedKey, AllowFromPublic bool
	SourceVPCEs, SourceServices  []string
}

type aossRule struct {
	ResourceType         string
	Resource, Permission []string
	patterns             [][]string // the parts of every Resource
}

// aossDecode reads a policy document and splits the resources of its rules.
func aossDecode(text string) ([]aossStatement, error) {
	var statements []aossStatement
	if err := json.Unmarshal([]byte(aossList(text)), &statements); err != nil {
		return nil, err
	}
	for _, statement := range statements {
		for i := range statement.Rules {
			for _, resource := range statement.Rules[i].Resource {
				statement.Rules[i].patterns = append(statement.Rules[i].patterns, strings.Split(resource, "/"))
			}
		}
	}
	return statements, nil
}

// covers reports whether a resource of the rule matches the parts of a
// resource: the type, the collection and, for an index, the index. A part of a
// rule is a name or a prefix followed by *.
func (rule aossRule) covers(resource []string) bool {
	return slices.ContainsFunc(rule.patterns, func(pattern []string) bool {
		return slices.EqualFunc(pattern, resource, func(pattern, name string) bool {
			prefix, wildcard := strings.CutSuffix(pattern, "*")
			return pattern == name || wildcard && strings.HasPrefix(name, prefix)
		})
	})
}

// aossCovered reports whether a statement of the caller has a rule of this
// resource type for the resource. Policies only add permissions; none denies.
// Encryption and network policies name neither a permission nor a principal.
func aossCovered(statements []aossStatement, kind string, resource []string, permission string, caller func(principal string) bool) bool {
	return slices.ContainsFunc(statements, func(s aossStatement) bool {
		return (permission == "" || slices.ContainsFunc(s.Principal, caller)) && slices.ContainsFunc(s.Rules, func(rule aossRule) bool {
			granted := permission == "" || slices.Contains(rule.Permission, permission) || slices.Contains(rule.Permission, "aoss:*")
			return granted && rule.ResourceType == kind && rule.covers(resource)
		})
	})
}

// aossMembers lists the official members of a statement and of a rule.
var aossMembers = map[string][2][]string{
	aossEncryption: {{"Rules", "AWSOwnedKey", "KmsARN"}, {"ResourceType", "Resource"}},
	aossNetwork:    {{"Description", "Rules", "AllowFromPublic", "SourceVPCEs", "SourceServices"}, {"ResourceType", "Resource"}},
	aossAccess:     {{"Description", "Rules", "Principal"}, {"ResourceType", "Resource", "Permission"}},
}

// aossTypes lists the resource types of the rules and, for a data access
// policy, the permissions of each.
var aossTypes = map[string]map[string][]string{
	aossEncryption: {"collection": nil},
	aossNetwork:    {"collection": nil, "dashboard": nil},
	aossAccess: {
		"collection": {"aoss:CreateCollectionItems", "aoss:DeleteCollectionItems", "aoss:UpdateCollectionItems", "aoss:DescribeCollectionItems", "aoss:*"},
		"index":      {"aoss:ReadDocument", "aoss:WriteDocument", "aoss:CreateIndex", "aoss:DeleteIndex", "aoss:UpdateIndex", "aoss:DescribeIndex", "aoss:*"},
	},
}

var (
	aossPrincipal = regexp.MustCompile(`^arn:aws:iam::([0-9]{12}):(?:role|user)/[\w+=,.@-]{1,64}$`)
	// The developer guide's own patterns hold capital letters (MyCollection*),
	// which no collection name has.
	aossCollectionPattern = regexp.MustCompile(`^(?:[A-Za-z0-9-]{1,32}\*?|\*)$`)
)

// aossList gives every policy the form of a list of statements.
func aossList(text string) string {
	if strings.HasPrefix(strings.TrimSpace(text), "{") {
		return "[" + text + "]"
	}
	return text
}

// aossParse validates a policy document. A member or value that could not be
// evaluated as AWS documents it is refused, so no stored rule is skipped.
func aossParse(kind, account, text string) ([]aossStatement, error) {
	refuse := func(format string, args ...any) ([]aossStatement, error) {
		return nil, invalid("The policy is not valid: "+format, args...)
	}
	if len(text) > aossPolicyBytes {
		return refuse("it is larger than the quota of %d bytes.", aossPolicyBytes)
	}
	var items []any
	if !uniqueGroupJSON([]byte(text)) || json.Unmarshal([]byte(aossList(text)), &items) != nil || len(items) == 0 {
		return refuse("it must be one JSON document with at least one statement, and no object may repeat a member.")
	}
	if single := aossList(text) != text; single != (kind == aossEncryption) {
		return refuse("an encryption policy is one JSON object, a network or data access policy is a JSON array of objects.")
	}
	for _, item := range items {
		members, _ := item.(map[string]any)
		rules, _ := members["Rules"].([]any)
		if len(rules) == 0 {
			return refuse("every statement needs Rules, an array of at least one rule.")
		}
		for i, object := range append([]any{members}, rules...) {
			object, _ := object.(map[string]any)
			for member, value := range object {
				if value == nil || !slices.Contains(aossMembers[kind][min(i, 1)], member) {
					return refuse("the member %q is null or not a documented one at this place.", member)
				}
			}
		}
		_, access := members["AllowFromPublic"]
		_, key := members["KmsARN"]
		switch {
		case kind == aossEncryption && (key || members["AWSOwnedKey"] != true):
			return refuse("AWSOwnedKey must be true and KmsARN absent, because the simulator encrypts no document with a key of the local AWS KMS.")
		case kind == aossNetwork && !access:
			return refuse("AllowFromPublic is required.")
		case kind == aossNetwork && members["AllowFromPublic"] == false:
			return refuse("AllowFromPublic false needs SourceVPCEs or SourceServices, and the simulator has neither a VPC endpoint of OpenSearch Serverless nor an AWS service that reads a collection. A collection that no policy opens is closed already.")
		}
	}
	statements, err := aossDecode(text)
	if err != nil {
		return refuse("a member has a value of the wrong type.")
	}
	for _, statement := range statements {
		for _, principal := range statement.Principal {
			if named := aossPrincipal.FindStringSubmatch(principal); named == nil || named[1] != account {
				return refuse("the principal %q is not the ARN of an IAM role or user of account %s without a path. SAML identities are not supported, because the simulator has no SAML provider.", principal, account)
			}
		}
		if kind == aossAccess && len(statement.Principal) == 0 {
			return refuse("every statement needs at least one Principal.")
		}
		types := map[string]bool{}
		for _, rule := range statement.Rules {
			permissions, known := aossTypes[kind][rule.ResourceType]
			switch {
			case !known:
				return refuse("ResourceType %q is not supported in this kind of policy; the simulator has no machine learning model.", rule.ResourceType)
			case kind == aossAccess && types[rule.ResourceType]:
				return refuse("a statement holds at most one rule for each resource type.")
			case len(rule.Resource) == 0 || kind == aossAccess && len(rule.Permission) == 0:
				return refuse("a rule needs at least one Resource, and in a data access policy at least one Permission.")
			}
			types[rule.ResourceType] = true
			for _, permission := range rule.Permission {
				if !slices.Contains(permissions, permission) {
					return refuse("%q is not a permission on the resource type %s.", permission, rule.ResourceType)
				}
			}
			for _, resource := range rule.Resource {
				if !aossNamed(rule.ResourceType == "index", resource) {
					return refuse("the resource %q does not have the form collection/NAME, or index/NAME/INDEX in a rule for indexes, where a name may be a prefix followed by *.", resource)
				}
			}
		}
	}
	return statements, nil
}

// aossNamed checks the documented form of a resource in a rule.
func aossNamed(index bool, resource string) bool {
	parts := strings.Split(resource, "/")
	if !index {
		return len(parts) == 2 && parts[0] == "collection" && aossCollectionPattern.MatchString(parts[1])
	}
	if len(parts) != 3 || parts[0] != "index" || !aossCollectionPattern.MatchString(parts[1]) {
		return false
	}
	name, wildcard := strings.CutSuffix(parts[2], "*")
	return name == "" && wildcard || openSearchIndexName(name)
}

// aossStored returns the statements of the policies of one kind in a Region,
// except the one with the ARN except. A damaged policy grants nothing and does
// not stop the others. The policies are evaluated after the rows are closed, so
// that a request to an endpoint does not keep the database connection.
func aossStored(db querier, region, kind, except string) ([]aossStatement, error) {
	rows, err := db.Query(`SELECT arn, document FROM aws_catalog_resources WHERE service=? AND region=? AND kind=? AND parent=''`, aossModel, region, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var stored [][2]string
	for rows.Next() {
		var arn, text string
		if err := rows.Scan(&arn, &text); err != nil {
			return nil, err
		}
		if arn != except {
			stored = append(stored, [2]string{arn, text})
		}
	}
	if err := cmp.Or(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	var out []aossStatement
	for _, policy := range stored {
		var document map[string]any
		if json.Unmarshal([]byte(policy[1]), &document) != nil {
			continue
		}
		if statements, err := aossParse(kind, aossAccount(policy[0]), dataText(document["policy"])); err == nil {
			out = append(out, statements...)
		}
	}
	return out, nil
}

func aossAccount(arn string) string {
	if parts := strings.Split(arn, ":"); len(parts) > 4 {
		return parts[4]
	}
	return ""
}

// aossCheckPolicy validates a new or changed policy in its transaction.
func aossCheckPolicy(db querier, r row) error {
	statements, err := aossParse(r.Kind, aossAccount(r.ARN), dataText(r.Document["policy"]))
	if err != nil || r.Kind != aossEncryption {
		return err
	}
	others, err := aossStored(db, r.Region, r.Kind, r.ARN)
	if err != nil {
		return err
	}
	named := map[string]bool{}
	for _, rule := range statements[0].Rules {
		for _, resource := range rule.Resource {
			named[resource] = true
		}
	}
	for _, other := range others {
		for _, rule := range other.Rules {
			for _, resource := range rule.Resource {
				if named[resource] {
					return &fault{kind: "conflict", message: "The resource " + resource + " is already in another encryption policy."}
				}
			}
		}
	}
	return nil
}

// aossDetached refuses the deletion of a network policy that still matches a
// collection: "Before you can delete a network policy, you must detach it from
// all collections" (developer guide, "Network access").
func aossDetached(db querier, r row) error {
	statements, err := aossParse(r.Kind, aossAccount(r.ARN), dataText(r.Document["policy"]))
	if err != nil || r.Kind != aossNetwork {
		return nil // a damaged policy matches nothing
	}
	rows, err := db.Query(`SELECT name FROM aws_catalog_resources WHERE service=? AND region=? AND kind=? AND parent=''`, aossModel, r.Region, aossCollection)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		resource := []string{"collection", name}
		if aossCovered(statements, "collection", resource, "", nil) || aossCovered(statements, "dashboard", resource, "", nil) {
			return &fault{kind: "conflict", message: "The network policy still matches the collection " + name + "; delete the collection or change the rules first."}
		}
	}
	return rows.Err()
}

// aossEncrypted requires an encryption policy for a new collection. All of
// them select the AWS owned key, so the most specific rule needs no search.
func aossEncrypted(db querier, r row) error {
	policies, err := aossStored(db, r.Region, aossEncryption, "")
	if err == nil && !aossCovered(policies, "collection", []string{"collection", r.Name}, "", nil) {
		err = invalid("No matching security policy of encryption type found for collection name: %s. Please create security policy of encryption type for this collection.", r.Name)
	}
	return err
}

func aossFind(db querier, region, id string) (row, error) {
	r, err := findBy(db, aossModel, region, aossCollection, "", id, "id")
	if errors.Is(err, sql.ErrNoRows) {
		err = openSearchMissing("The collection %s does not exist.", id)
	}
	return r, err
}
