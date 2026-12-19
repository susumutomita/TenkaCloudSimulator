package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"sort"
	"strings"
)

// AWS Firewall Manager policies. Only Shield Advanced policies over the two
// resource types that have a native store here are served; every other policy
// type and scope setting is refused before anything is stored.

const (
	fmsLoadBalancerType = "AWS::ElasticLoadBalancingV2::LoadBalancer"
	fmsDistributionType = "AWS::CloudFront::Distribution"
	// fmsScopeAccountQuota is the documented quota "Accounts in scope of a
	// Firewall Manager policy if you explicitly include and exclude
	// individual accounts".
	fmsScopeAccountQuota = 200
	// fmsPolicyPage is the simulator's page size for a ListPolicies request
	// that sends no MaxResults; the API reference states no default.
	fmsPolicyPage = 100
)

var fmsAccountID = regexp.MustCompile(`^[0-9]{12}$`)

func fmsInput(format string, args ...any) error {
	return Failure("InvalidInputException", sprintf(format, args...))
}

// fmsShieldData validates the ManagedServiceData of a Shield Advanced policy.
// The model's pattern ^((?!\\[nr]).)+ uses a lookahead that RE2 cannot
// compile. Its first rule, no line terminator, is restored here. Its second,
// no backslash followed by n or r, needs no check of its own: such a sequence
// can only stand inside a JSON string, and no member name or value accepted
// below contains a line break or a backslash.
func fmsShieldData(text string) error {
	if strings.ContainsAny(text, "\n\r") {
		return fmsInput("ManagedServiceData must not contain line breaks.")
	}
	decoder := json.NewDecoder(strings.NewReader(text))
	var data map[string]any
	if err := decoder.Decode(&data); err != nil || data == nil {
		return fmsInput("ManagedServiceData must be one JSON object.")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return fmsInput("ManagedServiceData must be one JSON object.")
	}
	// encoding/json keeps the last of two equal names, so a repeated member
	// would be judged by its last value and stored with both.
	if fmsRepeatsAMember(json.NewDecoder(strings.NewReader(text))) {
		return fmsInput("ManagedServiceData must name each member once.")
	}
	if data["type"] != "SHIELD_ADVANCED" {
		return fmsInput("ManagedServiceData type must be SHIELD_ADVANCED, the same as SecurityServicePolicyData Type.")
	}
	for key, value := range data {
		switch key {
		case "type":
		case "overrideCustomerWebaclClassic", "optimizeUnassociatedWebACL":
			enabled, ok := value.(bool)
			if !ok {
				return fmsInput("ManagedServiceData %s must be true or false.", key)
			}
			if enabled {
				return fmsInput("ManagedServiceData %s true is not supported: the simulator creates and associates no web ACL for a Shield Advanced policy.", key)
			}
		case "automaticResponseConfiguration":
			if err := fmsAutomaticResponse(value); err != nil {
				return err
			}
		default:
			return fmsInput("ManagedServiceData member %s is not part of the SHIELD_ADVANCED specification.", key)
		}
	}
	return nil
}

// fmsRepeatsAMember walks one JSON value, already known to be valid, and
// reports whether an object at any depth names a member twice.
func fmsRepeatsAMember(decoder *json.Decoder) bool {
	token, err := decoder.Token()
	if err != nil {
		return false
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return false
	}
	seen := map[string]bool{}
	for decoder.More() {
		if delim == '{' {
			key, _ := decoder.Token()
			name, _ := key.(string)
			if seen[name] {
				return true
			}
			seen[name] = true
		}
		if fmsRepeatsAMember(decoder) {
			return true
		}
	}
	_, _ = decoder.Token()
	return false
}

func fmsAutomaticResponse(value any) error {
	config, ok := value.(map[string]any)
	if !ok {
		return fmsInput("ManagedServiceData automaticResponseConfiguration must be an object.")
	}
	for key, item := range config {
		text, _ := item.(string)
		switch {
		case key == "automaticResponseStatus" && (text == "ENABLED" || text == "DISABLED"):
			return fmsInput("automaticResponseStatus %s is not supported: the simulator does not manage Shield Advanced automatic application layer DDoS mitigation. Use IGNORED.", text)
		case key == "automaticResponseStatus" && text == "IGNORED":
		case key == "automaticResponseAction" && (text == "BLOCK" || text == "COUNT"):
		default:
			return fmsInput("ManagedServiceData automaticResponseConfiguration has an invalid %s.", key)
		}
	}
	return nil
}

// fmsScopeAccounts lists the ACCOUNT entries of an IncludeMap or ExcludeMap.
func fmsScopeAccounts(value any) []string {
	scope, _ := value.(map[string]any)
	ids, _ := scope["ACCOUNT"].([]any)
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, dataText(id))
	}
	return out
}

func fmsCheckScope(member string, value any) error {
	scope, _ := value.(map[string]any)
	for key := range scope {
		if key != "ACCOUNT" {
			return fmsInput("%s key %s is not supported: the simulator evaluates policy scope by account ID only.", member, key)
		}
	}
	accounts := fmsScopeAccounts(value)
	for _, id := range accounts {
		if !fmsAccountID.MatchString(id) {
			return fmsInput("%s ACCOUNT entries must be 12-digit AWS account IDs.", member)
		}
	}
	if len(accounts) > fmsScopeAccountQuota {
		return &fault{kind: "limit", code: "LimitExceededException", message: sprintf("%s names more than %d accounts.", member, fmsScopeAccountQuota)}
	}
	return nil
}

// fmsCheckPolicy validates PutPolicy input against the bounded Shield Advanced
// policy, before authorization and before anything is read.
func fmsCheckPolicy(input map[string]any) error {
	policy, _ := input["Policy"].(map[string]any)
	data, _ := policy["SecurityServicePolicyData"].(map[string]any)
	if kind := dataText(data["Type"]); kind != "SHIELD_ADVANCED" {
		return fmsInput("Policy type %s is not supported: the simulator serves SHIELD_ADVANCED policies only.", kind)
	}
	if _, sent := data["PolicyOption"]; sent {
		return fmsInput("PolicyOption configures network ACL, Network Firewall and third-party firewall policies and is not supported.")
	}
	if text, sent := data["ManagedServiceData"].(string); sent {
		if err := fmsShieldData(text); err != nil {
			return err
		}
	}
	switch kind := dataText(policy["ResourceType"]); kind {
	case fmsLoadBalancerType, fmsDistributionType:
	default:
		return fmsInput("ResourceType %s is not supported: the simulator holds Application Load Balancers (%s) and CloudFront distributions (%s) only.", kind, fmsLoadBalancerType, fmsDistributionType)
	}
	for _, member := range []string{"ResourceTypeList", "ResourceTags", "ResourceSetIds"} {
		if list, _ := policy[member].([]any); len(list) > 0 {
			return fmsInput("%s is not supported: a simulator policy covers every resource of its one ResourceType.", member)
		}
	}
	if enabled, _ := policy["DeleteUnusedFMManagedResources"].(bool); enabled {
		return fmsInput("DeleteUnusedFMManagedResources is not available for Shield Advanced policies.")
	}
	if dataText(policy["PolicyStatus"]) == "OUT_OF_ADMIN_SCOPE" {
		return fmsInput("PolicyStatus OUT_OF_ADMIN_SCOPE cannot be set: the default administrator has full administrative scope.")
	}
	for _, member := range []string{"IncludeMap", "ExcludeMap"} {
		if err := fmsCheckScope(member, policy[member]); err != nil {
			return err
		}
	}
	_, hasID := policy["PolicyId"]
	_, hasToken := policy["PolicyUpdateToken"]
	if hasID != hasToken {
		return fmsInput("PolicyId and PolicyUpdateToken are sent together to update a policy, and both are omitted to create one.")
	}
	return nil
}

// fmsPolicyDocument builds the stored Policy from validated input. Optional
// members the caller omitted take their documented defaults.
func fmsPolicyDocument(policy map[string]any, id, token string) map[string]any {
	document := map[string]any{
		"PolicyId": id, "PolicyUpdateToken": token, "PolicyStatus": "ACTIVE",
		"DeleteUnusedFMManagedResources": false, "ResourceTagLogicalOperator": "AND",
	}
	for _, member := range []string{"PolicyName", "SecurityServicePolicyData", "ResourceType", "ResourceTypeList", "ResourceTags", "ExcludeResourceTags",
		"RemediationEnabled", "IncludeMap", "ExcludeMap", "ResourceSetIds", "PolicyDescription", "ResourceTagLogicalOperator"} {
		if value, sent := policy[member]; sent {
			document[member] = stored(value)
		}
	}
	return document
}

// fmsInScope reports whether the account is in the scope of the policy: an
// IncludeMap that names accounts decides alone, otherwise every account is
// in scope except those the ExcludeMap names.
func fmsInScope(document map[string]any, account string) bool {
	if included := fmsScopeAccounts(document["IncludeMap"]); len(included) > 0 {
		return slicesContains(included, account)
	}
	return !slicesContains(fmsScopeAccounts(document["ExcludeMap"]), account)
}

func slicesContains(list []string, item string) bool {
	for _, candidate := range list {
		if candidate == item {
			return true
		}
	}
	return false
}

func (q *request) fmsPolicyResource() *Resource { return q.b.spec.resource("policy") }

func (q *request) fmsPolicyARN(id string) string {
	return q.formatARN(q.fmsPolicyResource(), id, id, nil)
}

// fmsPolicy reads a policy of the request's Region by its PolicyId.
func (q *request) fmsPolicy(tx *sql.Tx, id string) (row, error) {
	r, err := findBy(tx, "fms", q.region, "policy", "", id, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, fmsMissing("The policy " + id + " does not exist in this Region.")
	}
	return r, err
}

func (q *request) fmsProject(value map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out, ok := enc.project(q.official.Output, value, 0)
	if !ok {
		return nil, errors.New("invalid Firewall Manager output")
	}
	return out.(map[string]any), nil
}

func fmsPutPolicy(q *request) (map[string]any, error) {
	policy, _ := q.input["Policy"].(map[string]any)
	if policy["ResourceType"] == fmsDistributionType && q.region != "us-east-1" {
		return nil, fmsInput("A policy for CloudFront distributions belongs to the Global Region: send it to us-east-1.")
	}
	id, updating := policy["PolicyId"].(string)
	var err error
	if !updating {
		if id, err = newID("uuid", ""); err != nil {
			return nil, err
		}
	}
	token, err := newID("alnum:32", "")
	if err != nil {
		return nil, err
	}
	arn := q.fmsPolicyARN(id)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	tags := map[string]string{}
	if value, sent := q.input["TagList"]; sent {
		tags = q.tagsFrom("TagList", value)
	}
	if len(tags) > 0 {
		if err := q.authorizeAction("fms:TagResource", arn); err != nil {
			return nil, err
		}
	}
	document := fmsPolicyDocument(policy, id, "1:"+token)
	err = q.commit(func(tx *sql.Tx) error {
		if _, err := q.fmsRequireAdmin(tx); err != nil {
			return err
		}
		r := row{Service: "fms", Region: q.region, Kind: "policy", ID: id, Name: dataText(document["PolicyName"]), ARN: arn, Tags: tags}
		if updating {
			if r, err = q.fmsPolicy(tx, id); err != nil {
				return err
			}
			if r.Document["PolicyUpdateToken"] != policy["PolicyUpdateToken"] {
				return fmsInput("PolicyUpdateToken does not match the current version of the policy. Read it again with GetPolicy.")
			}
			for key, value := range tags {
				r.Tags[key] = value
			}
		}
		if len(r.Tags) > maxTagsPerResource {
			return &fault{kind: "tags", message: sprintf("At most %d tags are supported per resource.", maxTagsPerResource)}
		}
		if active, err := q.fmsShieldActive(tx); err != nil {
			return err
		} else if !active {
			return fmsOperationFault("A Shield Advanced policy needs an active Shield Advanced subscription in the administrator account. Call Shield CreateSubscription first.")
		}
		r.Document = document
		if updating {
			if _, err := tx.Exec("UPDATE aws_catalog_resources SET name=? WHERE service='fms' AND arn=?", dataText(document["PolicyName"]), arn); err != nil {
				return err
			}
			err = updateRow(tx, r)
		} else {
			err = insertNewResource(tx, q.fmsPolicyResource(), &r, nil)
		}
		if err != nil || document["RemediationEnabled"] != true {
			return err
		}
		return q.fmsRemediate(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return q.fmsProject(map[string]any{"Policy": document, "PolicyArn": arn})
}

func fmsGetPolicy(q *request) (map[string]any, error) {
	id, _ := q.input["PolicyId"].(string)
	if err := q.authorize(q.fmsPolicyARN(id)); err != nil {
		return nil, err
	}
	var found row
	err := q.fmsRead(func(tx *sql.Tx) (err error) {
		if _, err = q.fmsRequireAdmin(tx); err != nil {
			return err
		}
		found, err = q.fmsPolicy(tx, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.fmsProject(map[string]any{"Policy": found.Document, "PolicyArn": found.ARN})
}

func fmsDeletePolicy(q *request) (map[string]any, error) {
	id, _ := q.input["PolicyId"].(string)
	if err := q.authorize(q.fmsPolicyARN(id)); err != nil {
		return nil, err
	}
	return nil, q.commit(func(tx *sql.Tx) error {
		if _, err := q.fmsRequireAdmin(tx); err != nil {
			return err
		}
		found, err := q.fmsPolicy(tx, id)
		if err != nil {
			return err
		}
		return deleteRow(tx, found)
	})
}

func fmsListPolicies(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	var after int64
	if token, sent := q.input["NextToken"].(string); sent {
		var ok bool
		if after, ok = pageAfter(token, q.op.Name, q.region, ""); !ok {
			return nil, &fault{kind: "token", message: "The NextToken does not belong to this request."}
		}
	}
	limit := fmsPolicyPage
	if size, sent := Number(q.input["MaxResults"]); sent {
		limit = int(size)
	}
	var rows []row
	err := q.fmsRead(func(tx *sql.Tx) (err error) {
		if _, err = q.fmsRequireAdmin(tx); err != nil {
			return err
		}
		rows, err = list(tx, "fms", q.region, "policy", "")
		return err
	})
	if err != nil {
		return nil, err
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].Seq < rows[j].Seq })
	out := map[string]any{}
	summaries := []any{}
	for _, r := range rows {
		if r.Seq <= after {
			continue
		}
		if len(summaries) == limit {
			out["NextToken"] = pageToken(q.op.Name, q.region, "", after)
			break
		}
		after = r.Seq
		data, _ := r.Document["SecurityServicePolicyData"].(map[string]any)
		summaries = append(summaries, map[string]any{
			"PolicyArn": r.ARN, "PolicyId": r.ID, "PolicyName": r.Document["PolicyName"], "ResourceType": r.Document["ResourceType"],
			"SecurityServiceType": data["Type"], "RemediationEnabled": r.Document["RemediationEnabled"],
			"DeleteUnusedFMManagedResources": r.Document["DeleteUnusedFMManagedResources"], "PolicyStatus": r.Document["PolicyStatus"],
		})
	}
	out["PolicyList"] = summaries
	return q.fmsProject(out)
}

// fmsTagging serves the tag operations. Lists and resource sets use the
// generic ones; a policy ARN is served here, so that it is authorized once and
// then refused unless the account is the default administrator in force, like
// every other policy operation.
func fmsTagging(q *request) (map[string]any, error) {
	arn, _ := q.input["ResourceArn"].(string)
	if !strings.Contains(arn, ":policy/") {
		return q.executeKind()
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	policy := func(tx *sql.Tx) (row, error) {
		if _, err := q.fmsRequireAdmin(tx); err != nil {
			return row{}, err
		}
		found, err := findARN(tx, "fms", arn)
		if errors.Is(err, sql.ErrNoRows) || err == nil && found.Region != q.region {
			return row{}, fmsMissing("The resource " + arn + " does not exist.")
		}
		return found, err
	}
	if q.op.Kind == ListTags {
		var found row
		err := q.fmsRead(func(tx *sql.Tx) (err error) {
			found, err = policy(tx)
			return err
		})
		if err != nil {
			return nil, err
		}
		return q.fmsProject(map[string]any{"TagList": q.renderTags("TagList", found.Tags)})
	}
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		found, err := policy(tx)
		if err != nil {
			return err
		}
		if list, sent := q.input["TagList"]; sent {
			for key, value := range q.tagsFrom("TagList", list) {
				found.Tags[key] = value
			}
		}
		keys, _ := q.input["TagKeys"].([]any)
		for _, key := range keys {
			delete(found.Tags, dataText(key))
		}
		if len(found.Tags) > maxTagsPerResource {
			return &fault{kind: "tags", message: sprintf("At most %d tags are supported per resource.", maxTagsPerResource)}
		}
		return updateRow(tx, found)
	})
}
