package catalog

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
)

// The simulator evaluates one AWS managed rule, REQUIRED_TAGS, because its
// documented logic needs only the tags of a recorded configuration item.
// Custom Lambda rules need a function invocation and custom policy rules a
// Guard engine; neither exists here, so they are refused.
const configRequiredTags = "REQUIRED_TAGS"

// configRequiredTagsTypes is the "Resource Types" list of the "required-tags"
// page of the AWS Config Developer Guide.
var configRequiredTagsTypes = map[string]bool{
	"AWS::ACM::Certificate": true, "AWS::AutoScaling::AutoScalingGroup": true, "AWS::CloudFormation::Stack": true,
	"AWS::CodeBuild::Project": true, "AWS::DynamoDB::Table": true, "AWS::EC2::CustomerGateway": true, "AWS::EC2::Instance": true,
	"AWS::EC2::InternetGateway": true, "AWS::EC2::NetworkAcl": true, "AWS::EC2::NetworkInterface": true, "AWS::EC2::RouteTable": true,
	"AWS::EC2::SecurityGroup": true, "AWS::EC2::Subnet": true, "AWS::EC2::Volume": true, "AWS::EC2::VPC": true,
	"AWS::EC2::VPNConnection": true, "AWS::EC2::VPNGateway": true, "AWS::ElasticLoadBalancing::LoadBalancer": true,
	"AWS::ElasticLoadBalancingV2::LoadBalancer": true, "AWS::RDS::DBInstance": true, "AWS::RDS::DBSecurityGroup": true,
	"AWS::RDS::DBSnapshot": true, "AWS::RDS::DBSubnetGroup": true, "AWS::RDS::EventSubscription": true, "AWS::Redshift::Cluster": true,
	"AWS::Redshift::ClusterParameterGroup": true, "AWS::Redshift::ClusterSecurityGroup": true, "AWS::Redshift::ClusterSnapshot": true,
	"AWS::Redshift::ClusterSubnetGroup": true, "AWS::S3::Bucket": true,
}

// configRequiredTag is one tagNKey with the values tagNValue allows; no
// values means any value.
type configRequiredTag struct {
	key    string
	values []string
}

// configRequiredTagsParameters parses the InputParameters of REQUIRED_TAGS:
// a JSON object of strings named tag1Key to tag6Key and tag1Value to
// tag6Value. tag1Key is required, and a value needs its key.
func configRequiredTagsParameters(text string) ([]configRequiredTag, error) {
	bad := func(message string) ([]configRequiredTag, error) {
		return nil, Failure("InvalidParameterValueException", message)
	}
	parameters, err := configJSONObject(text)
	if err != nil {
		return bad("InputParameters must be one JSON object.")
	}
	names := make([]string, 0, len(parameters))
	for name := range parameters {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		number, isKey := strings.CutSuffix(strings.TrimPrefix(name, "tag"), "Key")
		if !isKey {
			number, _ = strings.CutSuffix(strings.TrimPrefix(name, "tag"), "Value")
		}
		if len(number) != 1 || number[0] < '1' || number[0] > '6' || name != "tag"+number+"Key" && name != "tag"+number+"Value" {
			return bad("Unknown parameter " + name + " for " + configRequiredTags + ": the parameters are tag1Key to tag6Key and tag1Value to tag6Value.")
		}
		if _, ok := parameters[name].(string); !ok {
			return bad("Parameter " + name + " must be a string.")
		}
	}
	var required []configRequiredTag
	for n := 1; n <= 6; n++ {
		prefix := "tag" + strconv.Itoa(n)
		key, hasKey := parameters[prefix+"Key"].(string)
		value, hasValue := parameters[prefix+"Value"].(string)
		if !hasKey || key == "" {
			if n == 1 || hasKey {
				return bad(prefix + "Key must name a tag key.")
			}
			if hasValue {
				return bad(prefix + "Value needs " + prefix + "Key.")
			}
			continue
		}
		tag := configRequiredTag{key: key}
		if hasValue {
			tag.values = strings.Split(value, ",")
		}
		required = append(required, tag)
	}
	return required, nil
}

// configRequiredTagsCompliance is NON_COMPLIANT when a required tag key is
// missing or carries a value outside its comma-separated list. Keys and
// values are compared exactly.
func configRequiredTagsCompliance(required []configRequiredTag, tags map[string]string) string {
	for _, tag := range required {
		value, ok := tags[tag.key]
		if !ok {
			return "NON_COMPLIANT"
		}
		allowed := len(tag.values) == 0
		for _, candidate := range tag.values {
			allowed = allowed || candidate == value
		}
		if !allowed {
			return "NON_COMPLIANT"
		}
	}
	return "COMPLIANT"
}

type configRuleScope struct {
	types            map[string]bool
	id, tagKey, tagV string
	hasTagValue      bool
}

func configScopeOf(document map[string]any) configRuleScope {
	scope, _ := document["Scope"].(map[string]any)
	s := configRuleScope{types: map[string]bool{}}
	list, _ := scope["ComplianceResourceTypes"].([]any)
	for _, item := range list {
		name, _ := item.(string)
		s.types[name] = true
	}
	s.id, _ = scope["ComplianceResourceId"].(string)
	s.tagKey, _ = scope["TagKey"].(string)
	s.tagV, s.hasTagValue = scope["TagValue"].(string)
	return s
}

// applies reports whether a resource can trigger the rule: a type the managed
// rule supports that the scope does not leave out.
func (s configRuleScope) applies(key configKey, tags map[string]string) bool {
	if !configRequiredTagsTypes[key.resourceType] || len(s.types) > 0 && !s.types[key.resourceType] || s.id != "" && s.id != key.id {
		return false
	}
	if s.tagKey != "" {
		value, ok := tags[s.tagKey]
		if !ok || s.hasTagValue && value != s.tagV {
			return false
		}
	}
	return true
}

// configRuleRevision changes exactly when a member that decides an
// evaluation changes, so tagging a rule does not re-evaluate it.
func configRuleRevision(document map[string]any) string {
	data, _ := json.Marshal([]any{document["Scope"], document["InputParameters"]})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// configEvaluate brings the stored evaluation of every rule in the Region up
// to date with the last recorded item of each live resource in its scope.
func configEvaluate(tx *sql.Tx, region string, now int64) error {
	rules, err := list(tx, configModel, region, configRuleKind, "")
	if err != nil || len(rules) == 0 {
		return err
	}
	type resource struct {
		key     configKey
		state   int64
		capture int64
		tags    map[string]string
	}
	var resources []resource
	rows, err := tx.Query(`SELECT r.resource_type, r.resource_id, i.state_id, i.capture_ms, i.tags FROM aws_config_resources r
 JOIN aws_config_items i ON i.state_id=r.latest_state WHERE r.region=? AND r.deleted_ms IS NULL ORDER BY r.rowid`, region)
	if err != nil {
		return err
	}
	for rows.Next() {
		var r resource
		var tags string
		if err := rows.Scan(&r.key.resourceType, &r.key.id, &r.state, &r.capture, &tags); err != nil {
			rows.Close()
			return err
		}
		if err := json.Unmarshal([]byte(tags), &r.tags); err != nil || r.tags == nil {
			rows.Close()
			return errors.New("AWS Config item tags are corrupt; preserved for explicit repair")
		}
		resources = append(resources, r)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, rule := range rules {
		parameters, _ := rule.Document["InputParameters"].(string)
		required, err := configRequiredTagsParameters(parameters)
		if err != nil {
			return errors.New("stored AWS Config rule " + rule.ARN + " has parameters this version cannot evaluate; preserved for explicit repair")
		}
		scope, revision := configScopeOf(rule.Document), configRuleRevision(rule.Document)
		type evaluated struct {
			state    int64
			revision string
		}
		current := map[configKey]evaluated{}
		rows, err := tx.Query(`SELECT resource_type, resource_id, state_id, revision FROM aws_config_evaluations WHERE rule_arn=?`, rule.ARN)
		if err != nil {
			return err
		}
		for rows.Next() {
			var key configKey
			var e evaluated
			if err := rows.Scan(&key.resourceType, &key.id, &e.state, &e.revision); err != nil {
				rows.Close()
				return err
			}
			current[key] = e
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		invoked := false
		for _, r := range resources {
			previous, known := current[r.key]
			if !scope.applies(r.key, r.tags) {
				if known {
					if _, err := tx.Exec(`DELETE FROM aws_config_evaluations WHERE rule_arn=? AND resource_type=? AND resource_id=?`, rule.ARN, r.key.resourceType, r.key.id); err != nil {
						return err
					}
				}
				continue
			}
			if known && previous.state == r.state && previous.revision == revision {
				continue
			}
			invoked = true
			if _, err := tx.Exec(`INSERT INTO aws_config_evaluations(rule_arn, region, resource_type, resource_id, compliance, state_id, revision, ordering_ms, recorded_ms) VALUES(?,?,?,?,?,?,?,?,?)
 ON CONFLICT(rule_arn, resource_type, resource_id) DO UPDATE SET compliance=excluded.compliance, state_id=excluded.state_id, revision=excluded.revision, ordering_ms=excluded.ordering_ms, recorded_ms=excluded.recorded_ms`,
				rule.ARN, region, r.key.resourceType, r.key.id, configRequiredTagsCompliance(required, r.tags), r.state, revision, r.capture, now); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(`UPDATE aws_config_rule_status SET started=1, invoked_ms=CASE WHEN ? THEN ? ELSE invoked_ms END WHERE rule_arn=?`, invoked, now, rule.ARN); err != nil {
			return err
		}
	}
	return nil
}

func configNoRule(name string) error {
	return &fault{kind: "notfound", code: "NoSuchConfigRuleException", message: "The ConfigRule '" + name + "' provided in the request is invalid. Please check the configRule name."}
}

// configRuleByName authorizes the rule ARN (or the rule ARN pattern when the
// name is unknown) before reporting whether the rule exists.
func (q *request) configRuleByName(name string) (row, error) {
	rule, err := findBy(q.e.store.db, configModel, q.region, configRuleKind, "", name, "name")
	if errors.Is(err, sql.ErrNoRows) {
		if err := q.authorize(q.formatARN(configRuleResource, "*", "*", nil)); err != nil {
			return row{}, err
		}
		return row{}, configNoRule(name)
	}
	if err != nil {
		return row{}, err
	}
	return rule, q.authorize(rule.ARN)
}

// configSameRule requires, inside the write transaction, the rule row the
// request authorized.
func configSameRule(tx *sql.Tx, authorized row) (row, error) {
	current, err := findARN(tx, configModel, authorized.ARN)
	if errors.Is(err, sql.ErrNoRows) || err == nil && current.Seq != authorized.Seq {
		return row{}, configNoRule(authorized.Name)
	}
	return current, err
}

// configRuleDocument validates a ConfigRule and returns the members stored
// for it, without its identity.
func configRuleDocument(input map[string]any) (map[string]any, error) {
	unsupported := func(message string) (map[string]any, error) {
		return nil, &fault{kind: "unsupported", message: message}
	}
	source, _ := input["Source"].(map[string]any)
	switch source["Owner"] {
	case "CUSTOM_LAMBDA":
		return unsupported("Custom Lambda rules are not implemented: the simulator does not invoke a rule function.")
	case "CUSTOM_POLICY":
		return unsupported("Custom policy rules are not implemented: the simulator has no Guard policy engine.")
	}
	if source["SourceIdentifier"] != configRequiredTags {
		return unsupported("The only managed rule the simulator evaluates is " + configRequiredTags + ".")
	}
	if details, _ := source["SourceDetails"].([]any); len(details) > 0 {
		return unsupported("SourceDetails is not supported for the managed rule " + configRequiredTags + ".")
	}
	if _, ok := source["CustomPolicyDetails"]; ok {
		return unsupported("CustomPolicyDetails applies to custom policy rules, which are not implemented.")
	}
	if _, ok := input["MaximumExecutionFrequency"]; ok {
		return unsupported("MaximumExecutionFrequency is not supported: " + configRequiredTags + " is triggered by configuration changes.")
	}
	if _, ok := input["CreatedBy"]; ok {
		return unsupported("CreatedBy is set only for service-linked rules, which the simulator does not have.")
	}
	if state, ok := input["ConfigRuleState"]; ok && state != "ACTIVE" {
		return nil, Failure("InvalidParameterValueException", "ConfigRuleState can only be ACTIVE in a request.")
	}
	if modes, ok := input["EvaluationModes"].([]any); ok {
		for _, item := range modes {
			if mode, _ := item.(map[string]any); mode["Mode"] != "DETECTIVE" {
				return unsupported("Proactive evaluation is not implemented; the only evaluation mode is DETECTIVE.")
			}
		}
		if len(modes) != 1 {
			return nil, Failure("InvalidParameterValueException", "EvaluationModes lists each mode once.")
		}
	}
	parameters, ok := input["InputParameters"].(string)
	if !ok {
		return nil, Failure("InvalidParameterValueException", configRequiredTags+" needs InputParameters with tag1Key.")
	}
	if _, err := configRequiredTagsParameters(parameters); err != nil {
		return nil, err
	}
	document := map[string]any{"Source": map[string]any{"Owner": "AWS", "SourceIdentifier": configRequiredTags},
		"InputParameters": parameters, "ConfigRuleState": "ACTIVE", "EvaluationModes": []any{map[string]any{"Mode": "DETECTIVE"}}}
	if description, ok := input["Description"]; ok {
		document["Description"] = description
	}
	if scope, ok := input["Scope"].(map[string]any); ok {
		types, _ := scope["ComplianceResourceTypes"].([]any)
		_, hasID := scope["ComplianceResourceId"]
		_, hasKey := scope["TagKey"]
		_, hasValue := scope["TagValue"]
		seen := map[string]bool{}
		for _, item := range types {
			name, _ := item.(string)
			if !configRequiredTagsTypes[name] || seen[name] {
				return nil, Failure("InvalidParameterValueException", "Resource type "+name+" is repeated or is not one "+configRequiredTags+" evaluates.")
			}
			seen[name] = true
		}
		switch {
		case hasValue && !hasKey:
			return nil, Failure("InvalidParameterValueException", "TagValue needs TagKey.")
		case hasID && len(types) != 1:
			return nil, Failure("InvalidParameterValueException", "ComplianceResourceId needs exactly one resource type in ComplianceResourceTypes.")
		case hasKey && (hasID || len(types) > 0):
			return unsupported("The simulator evaluates the three documented scope forms: resource types, one resource type with one resource ID, or a tag key with an optional value.")
		}
		if len(scope) > 0 {
			document["Scope"] = scope
		}
	}
	return document, nil
}

func (q *request) configPutRule() (map[string]any, error) {
	input, _ := q.input["ConfigRule"].(map[string]any)
	document, err := configRuleDocument(input)
	if err != nil {
		return nil, err
	}
	// A rule is named by ConfigRuleName, ConfigRuleArn or ConfigRuleId; every
	// identifier supplied must name the same rule.
	var existing *row
	identified := false
	for _, lookup := range []struct {
		member string
		find   func(string) (row, error)
	}{
		{"ConfigRuleName", func(v string) (row, error) {
			return findBy(q.e.store.db, configModel, q.region, configRuleKind, "", v, "name")
		}},
		{"ConfigRuleArn", func(v string) (row, error) {
			found, err := findARN(q.e.store.db, configModel, v)
			if err == nil && (found.Kind != configRuleKind || found.Region != q.region) {
				return row{}, sql.ErrNoRows
			}
			return found, err
		}},
		{"ConfigRuleId", func(v string) (row, error) {
			return findBy(q.e.store.db, configModel, q.region, configRuleKind, "", v, "id")
		}},
	} {
		value, ok := input[lookup.member].(string)
		if !ok {
			continue
		}
		found, err := lookup.find(value)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		missing := err != nil
		if identified && (missing != (existing == nil) || !missing && found.ARN != existing.ARN) || missing && lookup.member != "ConfigRuleName" {
			if err := q.authorize(q.formatARN(configRuleResource, "*", "*", nil)); err != nil {
				return nil, err
			}
			return nil, Failure("InvalidParameterValueException", "ConfigRuleName, ConfigRuleArn and ConfigRuleId must name the same existing rule; a new rule is named by ConfigRuleName only.")
		}
		if !missing {
			existing = &found
		}
		identified = true
	}
	name, named := input["ConfigRuleName"].(string)
	if existing == nil && !named {
		if err := q.authorize(q.formatARN(configRuleResource, "*", "*", nil)); err != nil {
			return nil, err
		}
		return nil, Failure("InvalidParameterValueException", "ConfigRuleName is required for a new rule.")
	}
	var target row
	if existing != nil {
		target = *existing
	} else {
		id, err := newID(configRuleResource.ID, name)
		if err != nil {
			return nil, err
		}
		target = row{Service: configModel, Region: q.region, Kind: configRuleKind, ID: id, Name: name, Tags: map[string]string{},
			ARN: q.formatARN(configRuleResource, id, name, nil)}
		if tags, ok := q.input["Tags"]; ok {
			target.Tags = q.tagsFrom("TagsList", tags)
		}
	}
	if err := q.authorize(target.ARN); err != nil {
		return nil, err
	}
	if existing == nil && len(target.Tags) > 0 {
		if err := q.authorizeAction(q.b.spec.IAMPrefix+":TagResource", target.ARN); err != nil {
			return nil, err
		}
	}
	document["ConfigRuleName"], document["ConfigRuleArn"], document["ConfigRuleId"] = target.Name, target.ARN, target.ID
	target.Document = document
	err = q.commit(func(tx *sql.Tx) error {
		if _, found, err := configRecorderIn(tx, q.region); err != nil || !found {
			if err != nil {
				return err
			}
			return &fault{kind: "notfound", code: "NoAvailableConfigurationRecorderException", message: "Configuration recorder is not available to put a config rule."}
		}
		if existing != nil {
			current, err := configSameRule(tx, target)
			if err != nil {
				return err
			}
			current.Document = document
			if err := updateRow(tx, current); err != nil {
				return err
			}
			return q.configSync(tx)
		}
		taken, err := nameTaken(tx, configModel, q.region, configRuleKind, "", target.Name)
		if err != nil {
			return err
		}
		if taken {
			return &fault{kind: "conflict", message: "A rule with this name was created concurrently; try your request again."}
		}
		count, err := countKind(tx, configModel, q.region, configRuleKind, "")
		if err != nil {
			return err
		}
		if count >= configRuleQuota {
			return &fault{kind: "limit", code: "MaxNumberOfConfigRulesExceededException", message: "Failed to add the AWS Config rule because the account already contains the maximum number of 1000 rules."}
		}
		if target.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		if err := insertRow(tx, target); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO aws_config_rule_status(rule_arn, activated_ms, started) VALUES(?,?,0)`, target.ARN, q.now().UnixMilli()); err != nil {
			return err
		}
		return q.configSync(tx)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// configRulesNamed authorizes with the "*" resource and returns the rules of
// the Region in creation order, or exactly the named ones.
func (q *request) configRulesNamed(db querier, member string) ([]row, error) {
	rules, err := list(db, configModel, q.region, configRuleKind, "")
	if err != nil {
		return nil, err
	}
	names, _ := q.input[member].([]any)
	if len(names) == 0 {
		return rules, nil
	}
	wanted := map[string]bool{}
	for _, item := range names {
		name, _ := item.(string)
		wanted[name] = true
	}
	kept := rules[:0:0]
	for _, rule := range rules {
		if wanted[rule.Name] {
			kept = append(kept, rule)
			delete(wanted, rule.Name)
		}
	}
	for _, item := range names {
		if name, _ := item.(string); wanted[name] {
			return nil, configNoRule(name)
		}
	}
	return kept, nil
}

// configRulePage is the simulator's page size for the rule lists whose
// official input has no limit member.
const configRulePage = 25

// configRuleWindow cuts one page out of rules, continuing after a rule's
// creation sequence number.
func (q *request) configRuleWindow(rules []row, limit int, after int64, scope string) ([]row, string) {
	start := sort.Search(len(rules), func(i int) bool { return rules[i].Seq > after })
	rules = rules[start:]
	if len(rules) <= limit {
		return rules, ""
	}
	return rules[:limit], pageToken(q.op.Name, q.region, scope, rules[limit-1].Seq)
}

func configNameScope(value any) string {
	names, _ := value.([]any)
	sorted := make([]string, 0, len(names))
	for _, item := range names {
		name, _ := item.(string)
		sorted = append(sorted, name)
	}
	sort.Strings(sorted)
	return strings.Join(sorted, "\x00")
}

func (q *request) configDescribeRules() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	filters, _ := q.input["Filters"].(map[string]any)
	mode, _ := filters["EvaluationMode"].(string)
	scope := configNameScope(q.input["ConfigRuleNames"]) + "\x01" + mode
	limit, after, err := q.configPage("", "NextToken", scope, configRulePage)
	if err != nil {
		return nil, err
	}
	rules, err := q.configRulesNamed(q.e.store.db, "ConfigRuleNames")
	if err != nil {
		return nil, err
	}
	if mode == "PROACTIVE" {
		rules = nil
	}
	page, next := q.configRuleWindow(rules, limit, after, scope)
	described := make([]any, 0, len(page))
	for _, rule := range page {
		described = append(described, rule.Document)
	}
	out := map[string]any{"ConfigRules": described}
	if next != "" {
		out["NextToken"] = next
	}
	return q.configProject(out)
}

func (q *request) configDeleteRule() (map[string]any, error) {
	name, _ := q.input["ConfigRuleName"].(string)
	authorized, err := q.configRuleByName(name)
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		current, err := configSameRule(tx, authorized)
		if err != nil {
			return err
		}
		return deleteRow(tx, current)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func (q *request) configStartEvaluation() (map[string]any, error) {
	names, _ := q.input["ConfigRuleNames"].([]any)
	if len(names) == 0 {
		// The model makes the list optional and does not say what AWS
		// evaluates without it. The simulator authorizes the request against
		// every rule ARN of the Region and then refuses it, so a caller
		// cannot use the once-per-minute slot without naming rules.
		if err := q.authorize(q.formatARN(configRuleResource, "*", "*", nil)); err != nil {
			return nil, err
		}
		return nil, Failure("InvalidParameterValueException", "The simulator needs ConfigRuleNames: name the rules to evaluate.")
	}
	seen := map[string]bool{}
	var authorized []row
	for _, item := range names {
		name, _ := item.(string)
		if seen[name] {
			continue
		}
		seen[name] = true
		rule, err := q.configRuleByName(name)
		if err != nil {
			return nil, err
		}
		authorized = append(authorized, rule)
	}
	now := q.now().UnixMilli()
	err := q.commit(func(tx *sql.Tx) error {
		for _, rule := range authorized {
			if _, err := configSameRule(tx, rule); err != nil {
				return err
			}
		}
		var last sql.NullInt64
		if err := tx.QueryRow(`SELECT max(started_ms) FROM aws_config_reevaluations WHERE region=?`, q.region).Scan(&last); err != nil {
			return err
		}
		if last.Valid && now-last.Int64 < configReevaluationInterval.Milliseconds() {
			return &fault{kind: "limit", code: "LimitExceededException", message: "StartConfigRulesEvaluation can be called once per minute in a Region."}
		}
		if _, err := tx.Exec(`INSERT INTO aws_config_reevaluations(region, started_ms) VALUES(?,?) ON CONFLICT(region) DO UPDATE SET started_ms=excluded.started_ms`, q.region, now); err != nil {
			return err
		}
		// The last known state is evaluated again: no new item is recorded
		// first, and every stored result of the named rules is replaced.
		for _, rule := range authorized {
			if _, err := tx.Exec(`UPDATE aws_config_evaluations SET revision='' WHERE rule_arn=?`, rule.ARN); err != nil {
				return err
			}
		}
		return configEvaluate(tx, q.region, now)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func (q *request) configEvaluationStatus() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	scope := configNameScope(q.input["ConfigRuleNames"])
	limit, after, err := q.configPage("Limit", "NextToken", scope, 50)
	if err != nil {
		return nil, err
	}
	statuses := []any{}
	next := ""
	err = q.commit(func(tx *sql.Tx) error {
		if err := q.configSync(tx); err != nil {
			return err
		}
		rules, err := q.configRulesNamed(tx, "ConfigRuleNames")
		if err != nil {
			return err
		}
		var page []row
		page, next = q.configRuleWindow(rules, limit, after, scope)
		for _, rule := range page {
			var activated int64
			var invoked sql.NullInt64
			var started bool
			if err := tx.QueryRow(`SELECT activated_ms, invoked_ms, started FROM aws_config_rule_status WHERE rule_arn=?`, rule.ARN).Scan(&activated, &invoked, &started); err != nil {
				return err
			}
			item := map[string]any{"ConfigRuleName": rule.Name, "ConfigRuleArn": rule.ARN, "ConfigRuleId": rule.ID,
				"FirstActivatedTime": configMillis(activated), "FirstEvaluationStarted": started}
			if invoked.Valid {
				item["LastSuccessfulInvocationTime"] = configMillis(invoked.Int64)
				item["LastSuccessfulEvaluationTime"] = configMillis(invoked.Int64)
			}
			statuses = append(statuses, item)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := map[string]any{"ConfigRulesEvaluationStatus": statuses}
	if next != "" {
		out["NextToken"] = next
	}
	return q.configProject(out)
}

// configComplianceTypes reads a ComplianceTypes filter. INSUFFICIENT_DATA is
// a rule-level result, so only rule lists can filter by it.
func (q *request) configComplianceTypes(ruleLevel bool) (map[string]bool, string, error) {
	list, _ := q.input["ComplianceTypes"].([]any)
	wanted := map[string]bool{}
	sorted := make([]string, 0, len(list))
	for _, item := range list {
		name, _ := item.(string)
		if name == "INSUFFICIENT_DATA" && !ruleLevel {
			return nil, "", Failure("InvalidParameterValueException", "INSUFFICIENT_DATA cannot be used as a ComplianceType for filtering results.")
		}
		if !wanted[name] {
			sorted = append(sorted, name)
		}
		wanted[name] = true
	}
	sort.Strings(sorted)
	return wanted, strings.Join(sorted, ","), nil
}

// configContributorCap is the simulator's cap on the non-compliant resource
// count DescribeComplianceByConfigRule reports for one rule.
const configContributorCap = 25

func (q *request) configComplianceByRule() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	wanted, filter, err := q.configComplianceTypes(true)
	if err != nil {
		return nil, err
	}
	scope := configNameScope(q.input["ConfigRuleNames"]) + "\x01" + filter
	limit, after, err := q.configPage("", "NextToken", scope, configRulePage)
	if err != nil {
		return nil, err
	}
	results := []any{}
	next := ""
	err = q.commit(func(tx *sql.Tx) error {
		if err := q.configSync(tx); err != nil {
			return err
		}
		rules, err := q.configRulesNamed(tx, "ConfigRuleNames")
		if err != nil {
			return err
		}
		type verdict struct {
			compliance map[string]any
		}
		verdicts := map[string]verdict{}
		kept := rules[:0:0]
		for _, rule := range rules {
			var total, failing int
			if err := tx.QueryRow(`SELECT count(*), coalesce(sum(compliance='NON_COMPLIANT'),0) FROM aws_config_evaluations WHERE rule_arn=?`, rule.ARN).Scan(&total, &failing); err != nil {
				return err
			}
			compliance := map[string]any{"ComplianceType": "COMPLIANT"}
			switch {
			case total == 0:
				compliance["ComplianceType"] = "INSUFFICIENT_DATA"
			case failing > 0:
				compliance["ComplianceType"] = "NON_COMPLIANT"
				compliance["ComplianceContributorCount"] = map[string]any{"CappedCount": int64(min(failing, configContributorCap)), "CapExceeded": failing > configContributorCap}
			}
			if len(wanted) > 0 && !wanted[compliance["ComplianceType"].(string)] {
				continue
			}
			kept, verdicts[rule.ARN] = append(kept, rule), verdict{compliance}
		}
		var page []row
		page, next = q.configRuleWindow(kept, limit, after, scope)
		for _, rule := range page {
			results = append(results, map[string]any{"ConfigRuleName": rule.Name, "Compliance": verdicts[rule.ARN].compliance})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := map[string]any{"ComplianceByConfigRules": results}
	if next != "" {
		out["NextToken"] = next
	}
	return q.configProject(out)
}

func configEvaluationResult(rule, resourceType, id, compliance string, ordering, recorded int64) map[string]any {
	return map[string]any{"ComplianceType": compliance, "ResultRecordedTime": configMillis(recorded), "ConfigRuleInvokedTime": configMillis(recorded),
		"EvaluationResultIdentifier": map[string]any{"OrderingTimestamp": configMillis(ordering),
			"EvaluationResultQualifier": map[string]any{"ConfigRuleName": rule, "ResourceType": resourceType, "ResourceId": id, "EvaluationMode": "DETECTIVE"}}}
}

func (q *request) configDetailsByRule() (map[string]any, error) {
	name, _ := q.input["ConfigRuleName"].(string)
	authorized, err := q.configRuleByName(name)
	if err != nil {
		return nil, err
	}
	wanted, filter, err := q.configComplianceTypes(false)
	if err != nil {
		return nil, err
	}
	scope := authorized.ARN + "\x01" + filter
	limit, after, err := q.configPage("Limit", "NextToken", scope, 10)
	if err != nil {
		return nil, err
	}
	results := []any{}
	var last int64
	more := false
	err = q.commit(func(tx *sql.Tx) error {
		if _, err := configSameRule(tx, authorized); err != nil {
			return err
		}
		if err := q.configSync(tx); err != nil {
			return err
		}
		rows, err := tx.Query(`SELECT id, resource_type, resource_id, compliance, ordering_ms, recorded_ms FROM aws_config_evaluations WHERE rule_arn=? AND id>? ORDER BY id`, authorized.ARN, after)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, ordering, recorded int64
			var resourceType, resourceID, compliance string
			if err := rows.Scan(&id, &resourceType, &resourceID, &compliance, &ordering, &recorded); err != nil {
				return err
			}
			if len(wanted) > 0 && !wanted[compliance] {
				continue
			}
			if len(results) == limit {
				more = true
				break
			}
			results, last = append(results, configEvaluationResult(authorized.Name, resourceType, resourceID, compliance, ordering, recorded)), id
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	out := map[string]any{"EvaluationResults": results}
	if more {
		out["NextToken"] = pageToken(q.op.Name, q.region, scope, last)
	}
	return q.configProject(out)
}

func (q *request) configDetailsByResource() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if _, ok := q.input["ResourceEvaluationId"]; ok {
		return nil, &fault{kind: "unsupported", message: "ResourceEvaluationId names a proactive evaluation, which the simulator does not implement."}
	}
	resourceType, hasType := q.input["ResourceType"].(string)
	resourceID, hasID := q.input["ResourceId"].(string)
	if !hasType || !hasID {
		return nil, Failure("InvalidParameterValueException", "ResourceType and ResourceId are both required.")
	}
	wanted, _, err := q.configComplianceTypes(false)
	if err != nil {
		return nil, err
	}
	// Every result is returned in one page, so no token is ever valid.
	if _, ok := q.input["NextToken"]; ok {
		return nil, &fault{kind: "token", message: "The specified next token is not valid."}
	}
	results := []any{}
	err = q.commit(func(tx *sql.Tx) error {
		if err := q.configSync(tx); err != nil {
			return err
		}
		// One query joins each evaluation with its rule, so a rule deleted
		// concurrently contributes nothing.
		rows, err := tx.Query(`SELECT c.name, e.compliance, e.ordering_ms, e.recorded_ms FROM aws_config_evaluations e
 JOIN aws_catalog_resources c ON c.arn=e.rule_arn WHERE e.region=? AND e.resource_type=? AND e.resource_id=? ORDER BY c.seq`, q.region, resourceType, resourceID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var ordering, recorded int64
			var rule, compliance string
			if err := rows.Scan(&rule, &compliance, &ordering, &recorded); err != nil {
				return err
			}
			if len(wanted) == 0 || wanted[compliance] {
				results = append(results, configEvaluationResult(rule, resourceType, resourceID, compliance, ordering, recorded))
			}
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return q.configProject(map[string]any{"EvaluationResults": results})
}
