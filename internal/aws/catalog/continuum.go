package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"time"
)

// AWS Continuum for software supply chain (preview): deny policies, policy
// exceptions, and package decisions with their evidence. A decision is computed
// from them and from the operator's file (continuum_packages.go).

const (
	continuumModel = "continuum"
	// The baseline is the documented service-managed policy, with one rule.
	continuumManagedID   = "malicious"
	continuumManagedRule = "malicious-package"
	// Documented lifetimes: of a client token, a decision and an expired
	// exception, and the longest life of an exception from its creation.
	continuumTokenLife        = time.Hour
	continuumRetention        = 45 * 24 * time.Hour
	continuumExceptionLife    = 365 * 24 * time.Hour
	continuumActiveExceptions = 10
	// Simulator bounds, not AWS quotas.
	continuumKeptExceptions = 1000
	continuumKeptDecisions  = 10000
	continuumDecisionBytes  = 32 << 20
)

// continuumRegions are the simulator's Regions among those of the preview.
var continuumRegions = map[string]bool{"us-east-1": true, "us-west-2": true}

// continuumSchema keeps decisions apart from resources. No statement changes a
// decision: its row holds what was true when the package was evaluated. The
// checks tie the reason to the mode, from which both actions follow.
const continuumSchema = `CREATE TABLE IF NOT EXISTS aws_continuum_decisions(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, id TEXT NOT NULL UNIQUE,
 token TEXT NOT NULL, purl TEXT NOT NULL,
 mode TEXT NOT NULL CHECK(mode IN ('NONE','AUDIT','ENFORCE')),
 reason TEXT NOT NULL CHECK(reason IN ('NO_DENY_MATCH','POLICY_RULE_MATCHED','MALICIOUS_PACKAGE')),
 evidence TEXT NOT NULL, records INTEGER NOT NULL, bytes INTEGER NOT NULL, completed_ms INTEGER NOT NULL,
 CHECK((mode='NONE')=(reason='NO_DENY_MATCH')), CHECK(reason!='MALICIOUS_PACKAGE' OR mode='ENFORCE'));
CREATE INDEX IF NOT EXISTS aws_continuum_decisions_region ON aws_continuum_decisions(region,seq,bytes,completed_ms);
CREATE INDEX IF NOT EXISTS aws_continuum_decisions_token ON aws_continuum_decisions(region,token)`

var continuum = &Service{
	Model: continuumModel, Title: "AWS Continuum", IAMPrefix: "continuum", Issues: []int{267},
	Resources: []*Resource{
		// The kinds are the names of the members that hold their definitions.
		{Kind: "policy", Shape: "GetSupplyChainPolicyResponse", Summary: "PolicySummary", ID: "alnum:26", ARN: "arn:{partition}:continuum:{region}:{account}:supply-chain-policy/{id}",
			ARNMember: "arn", NameMember: "name", IDMember: "id", Limit: 1},
		{Kind: "exception", Shape: "GetSupplyChainPolicyExceptionResponse", Summary: "PolicyExceptionSummary", ID: "alnum:26", ARN: "arn:{partition}:continuum:{region}:{account}:supply-chain-policy-exception/{id}",
			ARNMember: "arn", NameMember: "name", IDMember: "id", Limit: continuumKeptExceptions, Gone: continuumGone},
	},
	Ops: []Op{
		{Name: "CreateSupplyChainPolicy", Kind: Create, Resource: "policy", Check: continuumPolicyInput, Handle: continuumCreate, Described: true},
		{Name: "GetSupplyChainPolicy", Kind: Read, Resource: "policy", Lookup: "id", Handle: continuumGet, Described: true},
		{Name: "ListSupplyChainPolicies", Kind: List, Resource: "policy", Handle: continuumListPolicies, Described: true,
			// The console lists what the team can change, not the baseline.
			Fixed: map[string]any{"policyType": "CUSTOMER_MANAGED"}},
		{Name: "UpdateSupplyChainPolicy", Kind: Update, Resource: "policy", Lookup: "id", Check: continuumPolicyInput, Handle: continuumUpdate, Described: true},
		{Name: "DeleteSupplyChainPolicy", Kind: Delete, Resource: "policy", Lookup: "id", Handle: continuumDelete, Described: true},
		{Name: "CreateSupplyChainPolicyException", Kind: Create, Resource: "exception", Check: continuumExceptionInput, Handle: continuumCreate, Described: true},
		{Name: "GetSupplyChainPolicyException", Kind: Read, Resource: "exception", Lookup: "id", Handle: continuumGet, Described: true},
		{Name: "ListSupplyChainPolicyExceptions", Kind: List, Resource: "exception", Handle: continuumListExceptions, Described: true},
		{Name: "UpdateSupplyChainPolicyException", Kind: Update, Resource: "exception", Lookup: "id", Check: continuumExceptionInput, Handle: continuumUpdate, Described: true},
		{Name: "DeleteSupplyChainPolicyException", Kind: Delete, Resource: "exception", Lookup: "id", Handle: continuumDelete, Described: true},
		{Name: "GetSupplyChainManagedPolicy", Kind: Native, Handle: continuumGetManaged},
		{Name: "CreatePackageDecision", Kind: Native, Check: continuumDecisionInput, Handle: continuumDecide},
		{Name: "GetPackageDecision", Kind: Native, Handle: continuumGetDecision},
		{Name: "ListPackageDecisions", Kind: Native, Handle: continuumListDecisions},
		{Name: "ListDecisionEvidence", Kind: Native, Handle: continuumListEvidence},
		{Name: "GetVulnerability", Kind: Native, Handle: continuumGetVulnerability},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"Only AWS Continuum for software supply chain is served. It is a preview release of AWS and can change; the operations follow botocore 1.45.8. Every other operation of AWS Continuum (environments, code scans, findings, issues and patches, penetration tests, integrations, collectors, private connections, target domains) answers HTTP 501 UnknownOperationException.",
		"The simulator has no vulnerability, malware or KEV data and contacts nothing. MALICIOUS, KEV and INSPECTOR_SEVERITY are read only from the file that the operator names with --continuum-package-file. A package that the file does not name has no information: only PACKAGE_IDENTITY rules can match it, ALLOW does not mean that it is safe, and GetVulnerability answers ResourceNotFoundException for an ID that the file does not have. The response header X-Simulator-Package-Records of CreatePackageDecision, also for a repeated client token, and of GetPackageDecision says how many records of the file covered the package when it was evaluated.",
		"A decision evaluates every rule of the malicious-package baseline and of the customer policy, and takes out only the rules that an active exception names for that package. The strongest remaining mode decides: ENFORCE denies, AUDIT reports DENY as the evaluated action and allows, and an unsuppressed baseline match gives the reason MALICIOUS_PACKAGE. The evidence keeps a suppressed match beside the exception that suppressed it. A decision never changes after later changes of policies, exceptions or the file.",
		"Package URLs of the types cargo, gem, golang, maven, npm, nuget and pypi with a version are evaluated; qualifiers and subpaths are ignored. Any other package URL, and a name or version that does not have the form of its ecosystem, is refused with ValidationException; for gem and maven only the characters of a version are checked. Names are compared exactly, except that pypi names are normalized (PEP 503), nuget and golang names have no case, and a maven name is group:artifact. Two spellings of one version are the same version; for gem and maven version is compared as text. A pypi version without a local version also matches its local versions, as in PEP 440: 2.0.0 matches 2.0.0+cpu. canonicalPurl is the package URL as it was sent. versionRange compares by the order of PEP 440 for pypi, where <4.0 matches 4.0rc1, and of Semantic Versioning for cargo, golang, npm and nuget; for gem and maven it is refused, because the simulator does not order their versions.",
		"Quotas as documented: one customer policy per Region, 5 rules, 20 conditions in a rule, 10 active exceptions per rule, an expiry up to 365 days after creation, 50 tags. The simulator keeps at most 1,000 exceptions per Region, with the expired ones: a new one then takes the place of the one that expired first. It keeps per Region the newest 10,000 decisions within 32 MiB; older decisions are removed, and their client tokens with them. Expired exceptions and decisions are deleted after 45 days. Request rates are not limited.",
		"A client token is recognized for one hour. CreatePackageDecision requires one, as AWS documents, and answers another package URL with the same token with ValidationException; the other creates answer ConflictException.",
		"A rule that has an active exception cannot be changed, as AWS documents; that the error is ConflictException is the simulator's choice, and so is that NOT_EQUALS matches a package whose severity is UNTRIAGED. The managed policy's name malicious-package-baseline, its description and managedBy continuum.amazonaws.com are the simulator's.",
		"The preview is available in US East (N. Virginia), US West (Oregon) and Europe (Frankfurt). The simulator serves us-east-1 and us-west-2 and refuses its other Regions with ValidationException. The hosts of the five decision operations start with data-, so an SDK client that uses the simulator endpoint needs inject_host_prefix=False.",
		"Creating a policy or exception with tags also needs continuum:TagResource, as the service authorization reference says; the user guide says that it does not. IAM condition keys such as aws:RequestTag are not evaluated.",
	},
}

func continuumPolicyInput(input map[string]any) error {
	policy := cpObject(input["policy"])
	seen := map[string]bool{}
	for i, item := range cpList(policy["rules"]) {
		rule, path := cpObject(item), fmt.Sprintf("policy/rules/%d", i)
		id := dataText(rule["ruleId"])
		if seen[id] {
			return continuumInvalid(path+"/ruleId", "The rule ID '%s' is used twice.", id)
		}
		seen[id] = true
		for j, condition := range cpList(cpObject(rule["denyWhen"])["allOf"]) {
			if err := continuumCondition(fmt.Sprintf("%s/denyWhen/allOf/%d", path, j), condition); err != nil {
				return err
			}
		}
	}
	return nil
}

func continuumExceptionInput(input map[string]any) error {
	exception := cpObject(input["exception"])
	rules := spStrings(exception["ruleIds"])
	slices.Sort(rules)
	if len(slices.Compact(slices.Clone(rules))) != len(rules) {
		return continuumInvalid("exception/ruleIds", "A rule ID is listed twice.")
	}
	_, err := continuumIdentify("exception/package", exception["package"])
	return err
}

func continuumDecisionInput(input map[string]any) error {
	if input["clientToken"] == nil {
		return continuumInvalid("clientToken", "clientToken is required.")
	}
	_, err := continuumPurl(dataText(input["purl"]))
	return err
}

// continuumBaseline is the malicious-package baseline of the account in this
// Region. It is served from code, so no request can change or delete it.
func (q *request) continuumBaseline() continuumPolicy {
	return continuumPolicy{id: continuumManagedID, baseline: true, arn: q.continuumManagedARN(continuumManagedID), document: map[string]any{
		"name": "malicious-package-baseline", "description": "Denies packages that are known to be malicious.",
		"rules": []any{map[string]any{"ruleId": continuumManagedRule, "enforcementMode": "ENFORCE",
			"denyWhen": map[string]any{"allOf": []any{map[string]any{"signal": "MALICIOUS", "operator": "PRESENT"}}}}}}}
}

func (q *request) continuumManagedARN(id string) string {
	return "arn:aws:continuum:" + q.region + ":" + q.e.cfg.Account + ":supply-chain-managed-policy/" + id
}

func (q *request) continuumOutput(out map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	projected, _ := enc.project(q.official.Output, out, 0)
	result, _ := projected.(map[string]any)
	return result, nil
}

func continuumMissing(id string) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: "No resource with the ID '" + id + "' exists in this account and Region."}
}

func continuumConflict(format string, args ...any) error {
	return &fault{kind: "conflict", code: "ConflictException", message: fmt.Sprintf(format, args...)}
}

// continuumExpiry is when a stored exception ends.
func continuumExpiry(r row) (time.Time, error) {
	return time.Parse(time.RFC3339Nano, dataText(cpObject(r.Document["exception"])["expiresAt"]))
}

func (q *request) continuumActive(r row) (bool, error) {
	ends, err := continuumExpiry(r)
	return ends.After(q.now()), err
}

// continuumGone hides an exception 45 days after its expiry. The next create
// deletes its row.
func continuumGone(q *request, _ querier, r row) (bool, error) {
	if r.Kind != "exception" {
		return false, nil
	}
	ends, err := continuumExpiry(r)
	return !ends.Add(continuumRetention).After(q.now()), err
}

// continuumView is a stored resource as its operations return it. The status
// is computed at each read, so it needs no background work to be right.
func (q *request) continuumView(r row) (map[string]any, error) {
	out := map[string]any{}
	for member, value := range r.Document {
		out[member] = value
	}
	if len(r.Tags) > 0 {
		out["tags"] = q.renderTags("TagMap", r.Tags)
	}
	if r.Kind == "exception" {
		active, err := q.continuumActive(r)
		if err != nil {
			return nil, err
		}
		if out["status"] = "EXPIRED"; active {
			out["status"] = "ACTIVE"
		}
	}
	return out, nil
}

// continuumFind reads a resource of the operation's kind by its ID.
func (q *request) continuumFind(db querier) (row, error) {
	id := dataText(q.input["id"])
	r, err := findARN(db, continuumModel, q.formatARN(q.resource(), id, "", nil))
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, continuumMissing(id)
	}
	if err != nil {
		return row{}, err
	}
	if gone, err := continuumGone(q, db, r); err != nil {
		return row{}, err
	} else if gone {
		return row{}, continuumMissing(id)
	}
	return r, nil
}

// continuumReplay answers a create whose client token was used within the
// last hour. Tags are not compared, as AWS documents.
func (q *request) continuumReplay(tx *sql.Tx, token, wanted string) (row, bool, error) {
	var previous, arn string
	err := tx.QueryRowContext(q.ctx, "SELECT fingerprint, arn FROM aws_catalog_idempotency WHERE service=? AND region=? AND operation=? AND token=? AND created>?",
		continuumModel, q.region, q.op.Name, token, q.now().Unix()-int64(continuumTokenLife/time.Second)).Scan(&previous, &arn)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, false, nil
	}
	if err != nil {
		return row{}, false, err
	}
	if previous != wanted {
		return row{}, false, continuumConflict("The client token was already used with a different request.")
	}
	r, err := findARN(tx, continuumModel, arn)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, false, continuumConflict("The client token was already used for a resource that no longer exists.")
	}
	return r, err == nil, err
}

func (q *request) continuumKeepToken(tx *sql.Tx, token, request, arn string) error {
	if err := q.purgeTokens(tx, continuumModel); err != nil {
		return err
	}
	var held int
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_catalog_idempotency").Scan(&held); err != nil {
		return err
	}
	if held >= maxIdempotencyRows {
		return &fault{kind: "limit", message: "The simulator client-token budget is exhausted."}
	}
	return exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_catalog_idempotency VALUES(?,?,?,?,?,?,?)", continuumModel, q.region, q.op.Name, token, request, arn, q.now().Unix()))
}

func continuumCreate(q *request) (map[string]any, error) {
	res := q.resource()
	id, now := newID(res.ID, ""), q.now()
	body := cpObject(stored(q.input[res.Kind]))
	r := row{Service: continuumModel, Region: q.region, Kind: res.Kind, ID: id, Name: dataText(body["name"]), ARN: q.formatARN(res, id, "", nil), Tags: map[string]string{}}
	r.Document = map[string]any{"id": id, "arn": r.ARN, res.Kind: body, "createdAt": stored(now), "updatedAt": stored(now)}
	if err := q.authorize(r.ARN); err != nil {
		return nil, err
	}
	if tags, sent := q.input["tags"]; sent {
		if r.Tags = q.tagsFrom("TagMap", tags); len(r.Tags) > maxTagsPerResource {
			return nil, continuumInvalid("tags", "At most %d tags are supported per resource.", maxTagsPerResource)
		}
		if err := q.authorizeAction("continuum:TagResource", r.ARN); err != nil {
			return nil, err
		}
	}
	token, request := dataText(q.input["clientToken"]), fingerprint(q.input, "clientToken", "tags")
	err := q.commit(func(tx *sql.Tx) error {
		if token != "" {
			if earlier, found, err := q.continuumReplay(tx, token, request); found || err != nil {
				r = earlier
				return err
			}
		}
		if err := q.continuumAdmit(tx, &r); err != nil {
			return err
		}
		var err error
		if r.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		if err := insertRow(tx, r); err != nil {
			return err
		}
		if token == "" {
			return nil
		}
		return q.continuumKeepToken(tx, token, request, r.ARN)
	})
	if err != nil {
		return nil, err
	}
	return q.continuumShow(r)
}

func (q *request) continuumShow(r row) (map[string]any, error) {
	view, err := q.continuumView(r)
	if err != nil {
		return nil, err
	}
	return q.continuumOutput(view)
}

// continuumAdmit checks a new resource, or the new content of a stored one,
// against the stored policies and exceptions.
func (q *request) continuumAdmit(tx *sql.Tx, r *row) error {
	if r.Kind == "policy" {
		if n, err := countKind(tx, continuumModel, q.region, "policy", ""); err != nil || r.Seq != 0 {
			return err
		} else if n > 0 {
			return invalid("You can have one customer managed policy in each Region. Delete the existing policy to create another one.")
		}
		return nil
	}
	exception := cpObject(r.Document["exception"])
	ends, err := continuumExpiry(*r)
	if err != nil {
		return err
	}
	created, err := time.Parse(time.RFC3339Nano, dataText(r.Document["createdAt"]))
	if err != nil {
		return err
	}
	if !ends.After(q.now()) || ends.After(created.Add(continuumExceptionLife)) {
		return continuumInvalid("exception/expiresAt", "expiresAt must be in the future and no later than 365 days after the exception was created.")
	}
	policy, err := q.continuumPolicy(tx, dataText(exception["policyArn"]))
	if err != nil {
		return err
	}
	r.Parent = policy.id
	rows, err := listRegion(tx, continuumModel, q.region, "exception")
	if err != nil {
		return err
	}
	kept, used, oldest, ended := 0, map[string]int{}, row{}, time.Time{}
	for _, other := range rows {
		gone, err := continuumGone(q, tx, other)
		if err != nil {
			return err
		}
		if gone {
			if err := deleteRow(tx, other); err != nil {
				return err
			}
			continue
		}
		active, err := q.continuumActive(other)
		if err != nil {
			return err
		}
		kept++
		if at, err := continuumExpiry(other); err != nil {
			return err
		} else if !active && (ended.IsZero() || at.Before(ended)) {
			oldest, ended = other, at
		}
		if active && other.Parent == policy.id && other.ID != r.ID {
			for _, rule := range spStrings(cpObject(other.Document["exception"])["ruleIds"]) {
				used[rule]++
			}
		}
	}
	// Only expired exceptions can fill the store: the rules of a Region allow
	// far fewer active ones. An expired one never stands in the way of a new one.
	if r.Seq == 0 && kept >= continuumKeptExceptions {
		if err := deleteRow(tx, oldest); err != nil {
			return err
		}
	}
	for _, rule := range spStrings(exception["ruleIds"]) {
		if policy.rule(rule) == nil {
			return continuumInvalid("exception/ruleIds", "The policy has no rule '%s'.", rule)
		}
		if used[rule] >= continuumActiveExceptions {
			return invalid("The rule '%s' already has %d active policy exceptions.", rule, continuumActiveExceptions)
		}
	}
	return nil
}

func (p continuumPolicy) rule(id string) map[string]any {
	for _, item := range cpList(p.document["rules"]) {
		if rule := cpObject(item); rule["ruleId"] == id {
			return rule
		}
	}
	return nil
}

// continuumPolicy returns the policy of this account and Region with an ARN.
func (q *request) continuumPolicy(db querier, arn string) (continuumPolicy, error) {
	if baseline := q.continuumBaseline(); arn == baseline.arn {
		return baseline, nil
	}
	r, err := findARN(db, continuumModel, arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (r.Kind != "policy" || r.Region != q.region) {
		return continuumPolicy{}, &fault{kind: "notfound", code: "ResourceNotFoundException", message: "The policy " + arn + " does not exist in this account and Region."}
	}
	return continuumPolicy{id: r.ID, arn: r.ARN, document: cpObject(r.Document["policy"])}, err
}

func continuumGet(q *request) (map[string]any, error) {
	if err := q.authorize(q.formatARN(q.resource(), dataText(q.input["id"]), "", nil)); err != nil {
		return nil, err
	}
	r, err := q.continuumFind(q.e.store.db)
	if err != nil {
		return nil, err
	}
	return q.continuumShow(r)
}

func continuumUpdate(q *request) (map[string]any, error) {
	res := q.resource()
	if err := q.authorize(q.formatARN(res, dataText(q.input["id"]), "", nil)); err != nil {
		return nil, err
	}
	var r row
	err := q.commit(func(tx *sql.Tx) error {
		var err error
		if r, err = q.continuumFind(tx); err != nil {
			return err
		}
		old, body := cpObject(r.Document[res.Kind]), cpObject(stored(q.input[res.Kind]))
		if res.Kind == "exception" {
			if active, err := q.continuumActive(r); err != nil {
				return err
			} else if !active {
				return continuumConflict("Expired policy exception '%s' cannot be updated. Create a new exception instead.", r.ID)
			}
			if body["policyArn"] != old["policyArn"] {
				return continuumInvalid("exception/policyArn", "The policy of an exception can't be changed.")
			}
		} else if err := q.continuumRules(tx, r, old, body); err != nil {
			return err
		}
		if body["name"] != old["name"] {
			return continuumInvalid(res.Kind+"/name", "The name can't be changed.")
		}
		r.Document[res.Kind], r.Document["updatedAt"] = body, stored(q.now())
		if err := q.continuumAdmit(tx, &r); err != nil {
			return err
		}
		return updateRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return q.continuumShow(r)
}

// continuumRules refuses to remove a rule, and to change one that an active
// exception names: the exception was granted for the rule as it is.
func (q *request) continuumRules(tx *sql.Tx, r row, old, body map[string]any) error {
	exceptions, err := q.continuumExceptions(tx)
	if err != nil {
		return err
	}
	for _, item := range cpList(old["rules"]) {
		rule := cpObject(item)
		id := dataText(rule["ruleId"])
		changed := continuumPolicy{document: body}.rule(id)
		if changed == nil {
			return continuumInvalid("policy/rules", "The rule '%s' is missing. Existing rules can't be removed.", id)
		}
		if !reflect.DeepEqual(changed, rule) && slices.ContainsFunc(exceptions, func(e continuumException) bool { return e.policy == r.ARN && slices.Contains(e.rules, id) }) {
			return continuumConflict("The rule '%s' has an active policy exception. Delete the exception, or wait until it expires, to change the rule.", id)
		}
	}
	return nil
}

func continuumDelete(q *request) (map[string]any, error) {
	if err := q.authorize(q.formatARN(q.resource(), dataText(q.input["id"]), "", nil)); err != nil {
		return nil, err
	}
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		r, err := q.continuumFind(tx)
		if err != nil {
			// Deleting an ID that does not exist succeeds, as AWS documents.
			return missingAs(err, nil)
		}
		if r.Kind == "policy" {
			if err := deleteChildren(tx, continuumModel, q.region, r.ID, []string{"exception"}); err != nil {
				return err
			}
		}
		return deleteRow(tx, r)
	})
}

func (q *request) continuumManagedView() map[string]any {
	baseline := q.continuumBaseline()
	return map[string]any{"id": baseline.id, "arn": baseline.arn, "managedBy": "continuum.amazonaws.com", "policy": baseline.document, "name": baseline.document["name"], "policyType": "SERVICE_MANAGED"}
}

func continuumGetManaged(q *request) (map[string]any, error) {
	id := dataText(q.input["id"])
	if err := q.authorize(q.continuumManagedARN(id)); err != nil {
		return nil, err
	}
	if id != continuumManagedID {
		return nil, continuumMissing(id)
	}
	return q.continuumOutput(q.continuumManagedView())
}

func continuumListPolicies(q *request) (map[string]any, error) {
	if err := q.authorize(q.formatARN(q.resource(), "*", "", nil)); err != nil {
		return nil, err
	}
	rows, err := listRegion(q.e.store.db, continuumModel, q.region, "policy")
	if err != nil {
		return nil, err
	}
	items, wanted := []spItem{}, dataText(q.input["policyType"])
	if wanted != "SERVICE_MANAGED" {
		for _, r := range rows {
			items = append(items, spItem{1, map[string]any{"policy": map[string]any{"id": r.ID, "arn": r.ARN, "name": r.Name, "policyType": "CUSTOMER_MANAGED",
				"createdAt": r.Document["createdAt"], "updatedAt": r.Document["updatedAt"]}}})
		}
	}
	if wanted != "CUSTOMER_MANAGED" {
		items = append(items, spItem{2, map[string]any{"managedPolicy": q.continuumManagedView()}})
	}
	return q.continuumPage(items, "policies")
}

func (q *request) continuumPage(items []spItem, member string) (map[string]any, error) {
	out := map[string]any{}
	if err := q.lwPage(items, fingerprint(q.input, "nextToken", "maxResults"), member, out); err != nil {
		return nil, err
	}
	return q.continuumOutput(out)
}

func continuumListExceptions(q *request) (map[string]any, error) {
	if err := q.authorize(q.formatARN(q.resource(), "*", "", nil)); err != nil {
		return nil, err
	}
	rows, err := listRegion(q.e.store.db, continuumModel, q.region, "exception")
	if err != nil {
		return nil, err
	}
	items := []spItem{}
	for _, r := range rows {
		gone, err := continuumGone(q, q.e.store.db, r)
		if err != nil {
			return nil, err
		}
		if gone {
			continue
		}
		view, err := q.continuumView(r)
		if err != nil {
			return nil, err
		}
		// A list entry holds these members beside the ID, not inside exception.
		for _, member := range []string{"name", "policyArn", "ruleIds", "expiresAt"} {
			view[member] = cpObject(view["exception"])[member]
		}
		items = append(items, spItem{r.Seq, view})
	}
	return q.continuumPage(items, "exceptions")
}

// continuumExceptions returns the exceptions that are active now.
func (q *request) continuumExceptions(tx *sql.Tx) ([]continuumException, error) {
	rows, err := listRegion(tx, continuumModel, q.region, "exception")
	if err != nil {
		return nil, err
	}
	var out []continuumException
	for _, r := range rows {
		active, err := q.continuumActive(r)
		if err != nil {
			return nil, err
		}
		if !active {
			continue
		}
		body := cpObject(r.Document["exception"])
		id, err := continuumIdentify("package", body["package"])
		if err != nil {
			return nil, fmt.Errorf("invalid stored policy exception %s: %s", r.ID, err)
		}
		out = append(out, continuumException{arn: r.ARN, policy: dataText(body["policyArn"]), rules: spStrings(body["ruleIds"]), identity: id})
	}
	return out, nil
}

// continuumStored is a decision as its row holds it.
type continuumStored struct {
	seq, completed, records               int64
	id, token, purl, mode, reason, detail string
}

const continuumColumns = "seq, id, token, purl, mode, reason, evidence, records, completed_ms"

func (d *continuumStored) scan(s scanner) error {
	return s.Scan(&d.seq, &d.id, &d.token, &d.purl, &d.mode, &d.reason, &d.detail, &d.records, &d.completed)
}

// view derives both actions from the mode: a match that no exception
// suppressed is evaluated as DENY, and only ENFORCE acts on it.
func (d continuumStored) view() map[string]any {
	evaluated, enforced := "DENY", "ALLOW"
	switch d.mode {
	case "NONE":
		evaluated = "ALLOW"
	case "ENFORCE":
		enforced = "DENY"
	}
	at := time.UnixMilli(d.completed)
	return map[string]any{"decisionId": d.id, "canonicalPurl": d.purl, "evaluatedAction": evaluated, "enforcementAction": enforced,
		"enforcementMode": d.mode, "reason": d.reason, "evaluatedAt": at, "completedAt": at}
}

// continuumFloor is the time after which a decision is still kept.
func (q *request) continuumFloor() int64 { return q.now().Add(-continuumRetention).UnixMilli() }

func continuumDecide(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	d := continuumStored{id: newID("alnum:26", ""), token: dataText(q.input["clientToken"]), purl: dataText(q.input["purl"]), completed: q.now().UnixMilli()}
	p, err := continuumPurl(d.purl)
	if err != nil {
		return nil, err
	}
	facts := q.e.cfg.ContinuumPackages.about(p)
	err = q.commit(func(tx *sql.Tx) error {
		earlier := continuumStored{}
		err := earlier.scan(tx.QueryRowContext(q.ctx, "SELECT "+continuumColumns+" FROM aws_continuum_decisions WHERE region=? AND token=? AND completed_ms>? ORDER BY seq DESC LIMIT 1",
			q.region, d.token, d.completed-continuumTokenLife.Milliseconds()))
		if err == nil {
			if earlier.purl != d.purl {
				return continuumInvalid("clientToken", "The client token was already used with a different package URL.")
			}
			d = earlier
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		policies := []continuumPolicy{q.continuumBaseline()}
		rows, err := listRegion(tx, continuumModel, q.region, "policy")
		if err != nil {
			return err
		}
		for _, r := range rows {
			policies = append(policies, continuumPolicy{id: r.ID, arn: r.ARN, document: cpObject(r.Document["policy"])})
		}
		exceptions, err := q.continuumExceptions(tx)
		if err != nil {
			return err
		}
		verdict, err := continuumEvaluate(p, facts, policies, exceptions)
		if err != nil {
			return fmt.Errorf("invalid stored supply chain policy: %s", err)
		}
		detail, err := json.Marshal(verdict.evidence)
		if err != nil {
			return err
		}
		d.mode, d.reason, d.detail, d.records = verdict.mode, verdict.reason, string(detail), int64(len(facts.ids))
		if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_continuum_decisions(region,id,token,purl,mode,reason,evidence,records,bytes,completed_ms) VALUES(?,?,?,?,?,?,?,?,?,?)",
			q.region, d.id, d.token, d.purl, d.mode, d.reason, d.detail, d.records, len(d.purl)+len(d.detail), d.completed)); err != nil {
			return err
		}
		_, err = tx.ExecContext(q.ctx, `DELETE FROM aws_continuum_decisions WHERE seq IN (SELECT seq FROM (
			SELECT seq, completed_ms, row_number() OVER newest AS place, sum(bytes) OVER newest AS size
			FROM aws_continuum_decisions WHERE region=? WINDOW newest AS (ORDER BY seq DESC)) WHERE place>? OR size>? OR completed_ms<=?)`,
			q.region, continuumKeptDecisions, continuumDecisionBytes, q.continuumFloor())
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.continuumDecision(d)
}

// continuumDecision answers one decision. The header tells an ALLOW without any
// record of the package from one about a package that the file knows.
func (q *request) continuumDecision(d continuumStored) (map[string]any, error) {
	q.w.Header().Set("X-Simulator-Package-Records", strconv.FormatInt(d.records, 10))
	return q.continuumOutput(d.view())
}

// continuumStoredDecision reads the decision that a request names.
func (q *request) continuumStoredDecision() (continuumStored, error) {
	d, id := continuumStored{}, dataText(q.input["decisionId"])
	if err := q.authorize("*"); err != nil {
		return d, err
	}
	err := d.scan(q.e.store.db.QueryRowContext(q.ctx, "SELECT "+continuumColumns+" FROM aws_continuum_decisions WHERE region=? AND id=? AND completed_ms>?", q.region, id, q.continuumFloor()))
	if errors.Is(err, sql.ErrNoRows) {
		return d, continuumMissing(id)
	}
	return d, err
}

func continuumGetDecision(q *request) (map[string]any, error) {
	d, err := q.continuumStoredDecision()
	if err != nil {
		return nil, err
	}
	return q.continuumDecision(d)
}

func continuumListEvidence(q *request) (map[string]any, error) {
	d, err := q.continuumStoredDecision()
	if err != nil {
		return nil, err
	}
	var evidence []map[string]any
	if err := json.Unmarshal([]byte(d.detail), &evidence); err != nil {
		return nil, fmt.Errorf("invalid stored decision evidence: %w", err)
	}
	items := []spItem{}
	for i, item := range evidence {
		items = append(items, spItem{int64(i + 1), item})
	}
	return q.continuumPage(items, "evidence")
}

// continuumListDecisions lists the newest decision first. completedAfter includes
// its time and completedBefore does not.
func continuumListDecisions(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	scope, limit := fingerprint(q.input, "nextToken", "maxResults"), int64(lwDefaultPage)
	if n, sent := q.input["maxResults"].(int64); sent {
		limit = n
	}
	from, until, below := q.continuumFloor()+1, int64(1<<62), int64(1<<62)
	if at, sent := q.input["completedAfter"].(time.Time); sent {
		from = max(from, at.UnixMilli())
	}
	if at, sent := q.input["completedBefore"].(time.Time); sent {
		until = at.UnixMilli()
	}
	if token, sent := q.input["nextToken"].(string); sent {
		var valid bool
		if below, valid = pageAfter(token, q.op.Name, q.region, scope); !valid {
			return nil, invalid("The next token does not match this request.")
		}
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT "+continuumColumns+" FROM aws_continuum_decisions WHERE region=? AND seq<? AND completed_ms>=? AND completed_ms<? ORDER BY seq DESC LIMIT ?", q.region, below, from, until, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	page, out, last := []any{}, map[string]any{}, int64(0)
	for rows.Next() {
		d := continuumStored{}
		if err := d.scan(rows); err != nil {
			return nil, err
		}
		if int64(len(page)) == limit {
			out["nextToken"] = pageToken(q.op.Name, q.region, scope, last)
			break
		}
		page, last = append(page, d.view()), d.seq
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out["decisions"] = page
	return q.continuumOutput(out)
}

func continuumGetVulnerability(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	id := dataText(q.input["vulnerabilityId"])
	if data := q.e.cfg.ContinuumPackages; data != nil {
		for _, v := range data.vulnerabilities {
			if v.id == id {
				return q.continuumOutput(v.record)
			}
		}
	}
	return nil, &fault{kind: "notfound", code: "ResourceNotFoundException", message: "The simulator has no information about the vulnerability '" + id + "'. It knows only the vulnerabilities in the operator's file."}
}
