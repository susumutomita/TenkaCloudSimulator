package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

const configCertificate = "AWS::ACM::Certificate"

func newConfigTestOn(t *testing.T, db *sql.DB) *configTest {
	t.Helper()
	h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)}
	engine, err := New(db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, configServices)
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	return &configTest{h}
}

// certificate requests an ACM certificate in a Region and returns its ARN.
func (c *configTest) certificate(region, domain string, tags map[string]string) string {
	c.t.Helper()
	input := map[string]any{"DomainName": domain}
	if len(tags) > 0 {
		list := []any{}
		for key, value := range tags {
			list = append(list, map[string]any{"Key": key, "Value": value})
		}
		input["Tags"] = list
	}
	r := c.call(region, "acm", "RequestCertificate", input)
	expect(c.t, r, 200, "")
	return str(r.body["CertificateArn"])
}

func (c *configTest) tagCertificate(region, arn, key, value string) {
	c.t.Helper()
	expect(c.t, c.call(region, "acm", "AddTagsToCertificate", map[string]any{"CertificateArn": arn, "Tags": []any{map[string]any{"Key": key, "Value": value}}}), 200, "")
}

func configRule(name, parameters string, more map[string]any) map[string]any {
	rule := map[string]any{"ConfigRuleName": name, "Source": map[string]any{"Owner": "AWS", "SourceIdentifier": "REQUIRED_TAGS"}, "InputParameters": parameters}
	for key, value := range more {
		rule[key] = value
	}
	return map[string]any{"ConfigRule": rule}
}

// compliance returns "resourceId=COMPLIANCE" for every result of a rule, sorted.
func (c *configTest) compliance(rule string) string {
	c.t.Helper()
	out := []string{}
	for _, item := range c.ok("GetComplianceDetailsByConfigRule", map[string]any{"ConfigRuleName": rule, "Limit": 100})["EvaluationResults"].([]any) {
		result := item.(map[string]any)
		qualifier := result["EvaluationResultIdentifier"].(map[string]any)["EvaluationResultQualifier"].(map[string]any)
		out = append(out, str(qualifier["ResourceId"])+"="+str(result["ComplianceType"]))
	}
	sort.Strings(out)
	return strings.Join(out, " ")
}

func (c *configTest) ruleCompliance(rule string) map[string]any {
	c.t.Helper()
	list := c.ok("DescribeComplianceByConfigRule", map[string]any{"ConfigRuleNames": []any{rule}})["ComplianceByConfigRules"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["ConfigRuleName"] != rule {
		c.t.Fatalf("compliance of %s: %v", rule, list)
	}
	return list[0].(map[string]any)["Compliance"].(map[string]any)
}

func TestConfigRequiredTagsEvaluatesRecordedResources(t *testing.T) {
	c := newConfigTest(t)
	// A rule needs a recorder.
	expect(t, c.config("PutConfigRule", configRule("tags", `{"tag1Key":"CostCenter"}`, nil)), 400, "NoAvailableConfigurationRecorderException")
	tagged := c.certificate("us-east-1", "tagged.example.com", map[string]string{"CostCenter": "42", "env": "prod"})
	bare := c.certificate("us-east-1", "bare.example.com", nil)
	c.workGroup("us-east-1", "wg", nil)
	c.record("us-east-1", nil)
	recorded := c.now
	c.tick(time.Minute)
	created := c.now
	expect(t, c.config("PutConfigRule", configRule("tags", `{"tag1Key":"CostCenter"}`, map[string]any{"Description": "cost centers"})), 200, "")

	rules := c.ok("DescribeConfigRules", map[string]any{})["ConfigRules"].([]any)
	rule := rules[0].(map[string]any)
	arn, id := str(rule["ConfigRuleArn"]), str(rule["ConfigRuleId"])
	if len(rules) != 1 || !strings.HasPrefix(id, "config-rule-") || len(id) != len("config-rule-")+6 || arn != "arn:aws:config:us-east-1:000000000000:config-rule/"+id {
		t.Fatalf("rule identity %v", rule)
	}
	want := map[string]any{"ConfigRuleName": "tags", "ConfigRuleArn": arn, "ConfigRuleId": id, "Description": "cost centers", "ConfigRuleState": "ACTIVE",
		"InputParameters": `{"tag1Key":"CostCenter"}`, "Source": map[string]any{"Owner": "AWS", "SourceIdentifier": "REQUIRED_TAGS"},
		"EvaluationModes": []any{map[string]any{"Mode": "DETECTIVE"}}}
	if fmt.Sprint(rule) != fmt.Sprint(want) {
		t.Fatalf("rule %v\nwant %v", rule, want)
	}

	// The rule is evaluated when it is created, against the recorded items of
	// the resource types it supports. The work group is not one of them.
	// pair renders the expected results in the sorted order compliance uses.
	pair := func(bareResult, taggedResult string) string {
		out := []string{bare + "=" + bareResult, tagged + "=" + taggedResult}
		sort.Strings(out)
		return strings.Join(out, " ")
	}
	if got := c.compliance("tags"); got != pair("NON_COMPLIANT", "COMPLIANT") {
		t.Fatalf("first evaluation: %s", got)
	}
	result := c.ok("GetComplianceDetailsByConfigRule", map[string]any{"ConfigRuleName": "tags", "ComplianceTypes": []any{"COMPLIANT"}})["EvaluationResults"].([]any)[0].(map[string]any)
	identifier := result["EvaluationResultIdentifier"].(map[string]any)
	c.epoch(result["ResultRecordedTime"], created)
	c.epoch(result["ConfigRuleInvokedTime"], created)
	c.epoch(identifier["OrderingTimestamp"], recorded)
	if fmt.Sprint(identifier["EvaluationResultQualifier"]) != fmt.Sprint(map[string]any{"ConfigRuleName": "tags", "ResourceType": configCertificate, "ResourceId": tagged, "EvaluationMode": "DETECTIVE"}) ||
		len(result) != 4 || len(identifier) != 2 {
		t.Fatalf("evaluation result %v", result)
	}
	if got := c.ruleCompliance("tags"); fmt.Sprint(got) != fmt.Sprint(map[string]any{"ComplianceType": "NON_COMPLIANT", "ComplianceContributorCount": map[string]any{"CappedCount": json.Number("1"), "CapExceeded": false}}) {
		t.Fatalf("rule compliance %v", got)
	}
	status := c.ok("DescribeConfigRuleEvaluationStatus", map[string]any{"ConfigRuleNames": []any{"tags"}})["ConfigRulesEvaluationStatus"].([]any)[0].(map[string]any)
	c.epoch(status["FirstActivatedTime"], created)
	c.epoch(status["LastSuccessfulInvocationTime"], created)
	c.epoch(status["LastSuccessfulEvaluationTime"], created)
	if status["ConfigRuleName"] != "tags" || status["ConfigRuleArn"] != arn || status["ConfigRuleId"] != id || status["FirstEvaluationStarted"] != true || len(status) != 7 {
		t.Fatalf("evaluation status %v", status)
	}
	byResource := c.ok("GetComplianceDetailsByResource", map[string]any{"ResourceType": configCertificate, "ResourceId": bare})["EvaluationResults"].([]any)
	if len(byResource) != 1 || byResource[0].(map[string]any)["ComplianceType"] != "NON_COMPLIANT" {
		t.Fatalf("compliance of one resource %v", byResource)
	}

	// Fixing the tag is recorded as a new item and evaluated in the same pass;
	// an unchanged resource keeps its result and its timestamps.
	c.tick(time.Minute)
	c.tagCertificate("us-east-1", bare, "CostCenter", "7")
	c.tick(time.Minute)
	fixed := c.now
	if got := c.compliance("tags"); got != pair("COMPLIANT", "COMPLIANT") {
		t.Fatalf("after the fix: %s", got)
	}
	if got := c.ruleCompliance("tags"); fmt.Sprint(got) != "map[ComplianceType:COMPLIANT]" {
		t.Fatalf("rule compliance after the fix %v", got)
	}
	for _, item := range c.ok("GetComplianceDetailsByConfigRule", map[string]any{"ConfigRuleName": "tags"})["EvaluationResults"].([]any) {
		result := item.(map[string]any)
		qualifier := result["EvaluationResultIdentifier"].(map[string]any)["EvaluationResultQualifier"].(map[string]any)
		at := created
		if qualifier["ResourceId"] == bare {
			at = fixed
			c.epoch(result["EvaluationResultIdentifier"].(map[string]any)["OrderingTimestamp"], fixed)
		}
		c.epoch(result["ResultRecordedTime"], at)
	}
	c.epoch(c.ok("DescribeConfigRuleEvaluationStatus", map[string]any{})["ConfigRulesEvaluationStatus"].([]any)[0].(map[string]any)["LastSuccessfulInvocationTime"], fixed)

	// Updating the rule evaluates every resource again; tagging the rule does not.
	c.tick(time.Minute)
	updated := c.now
	expect(t, c.config("PutConfigRule", configRule("tags", `{"tag1Key":"CostCenter","tag1Value":"42,43"}`, nil)), 200, "")
	if got := c.compliance("tags"); got != pair("NON_COMPLIANT", "COMPLIANT") {
		t.Fatalf("after the rule update: %s", got)
	}
	described := c.ok("DescribeConfigRules", map[string]any{"ConfigRuleNames": []any{"tags"}})["ConfigRules"].([]any)[0].(map[string]any)
	if described["Description"] != nil || described["ConfigRuleArn"] != arn || described["InputParameters"] != `{"tag1Key":"CostCenter","tag1Value":"42,43"}` {
		t.Fatalf("PutConfigRule replaces the definition and keeps the identity: %v", described)
	}
	c.tick(time.Minute)
	expect(t, c.config("TagResource", map[string]any{"ResourceArn": arn, "Tags": []any{map[string]any{"Key": "owner", "Value": "audit"}}}), 200, "")
	c.compliance("tags")
	status = c.ok("DescribeConfigRuleEvaluationStatus", map[string]any{})["ConfigRulesEvaluationStatus"].([]any)[0].(map[string]any)
	c.epoch(status["LastSuccessfulInvocationTime"], updated)
	c.epoch(status["FirstActivatedTime"], created)
	// A described rule round-trips through PutConfigRule without a new evaluation.
	expect(t, c.config("PutConfigRule", map[string]any{"ConfigRule": described}), 200, "")
	c.epoch(c.ok("DescribeConfigRuleEvaluationStatus", map[string]any{})["ConfigRulesEvaluationStatus"].([]any)[0].(map[string]any)["LastSuccessfulInvocationTime"], updated)

	// A deleted resource loses its result.
	expect(t, c.call("us-east-1", "acm", "DeleteCertificate", map[string]any{"CertificateArn": bare}), 200, "")
	if got := c.compliance("tags"); got != tagged+"=COMPLIANT" {
		t.Fatalf("after a deletion: %s", got)
	}
	if got := c.ok("GetComplianceDetailsByResource", map[string]any{"ResourceType": configCertificate, "ResourceId": bare})["EvaluationResults"].([]any); len(got) != 0 {
		t.Fatalf("results of a deleted resource: %v", got)
	}

	// Deleting the rule removes its results and its status.
	expect(t, c.config("DeleteConfigRule", map[string]any{"ConfigRuleName": "tags"}), 200, "")
	for _, table := range []string{"aws_config_evaluations", "aws_config_rule_status"} {
		var rows int
		if err := c.db.QueryRow("SELECT count(*) FROM " + table).Scan(&rows); err != nil || rows != 0 {
			t.Fatalf("%s keeps %d rows of a deleted rule (%v)", table, rows, err)
		}
	}
	expect(t, c.config("DeleteConfigRule", map[string]any{"ConfigRuleName": "tags"}), 400, "NoSuchConfigRuleException")
	expect(t, c.config("GetComplianceDetailsByConfigRule", map[string]any{"ConfigRuleName": "tags"}), 400, "NoSuchConfigRuleException")
	expect(t, c.config("DescribeConfigRules", map[string]any{"ConfigRuleNames": []any{"tags"}}), 400, "NoSuchConfigRuleException")
	expect(t, c.config("DescribeComplianceByConfigRule", map[string]any{"ConfigRuleNames": []any{"tags"}}), 400, "NoSuchConfigRuleException")
	expect(t, c.config("DescribeConfigRuleEvaluationStatus", map[string]any{"ConfigRuleNames": []any{"tags"}}), 400, "NoSuchConfigRuleException")
	expect(t, c.config("StartConfigRulesEvaluation", map[string]any{"ConfigRuleNames": []any{"tags"}}), 400, "NoSuchConfigRuleException")
}

func TestConfigRequiredTagsParametersAndScopes(t *testing.T) {
	c := newConfigTest(t)
	both := c.certificate("us-east-1", "both.example.com", map[string]string{"CostCenter": "42", "Team": "data", "tier": "gold"})
	one := c.certificate("us-east-1", "one.example.com", map[string]string{"CostCenter": "43", "tier": "silver"})
	none := c.certificate("us-east-1", "none.example.com", map[string]string{"costcenter": "42"})
	c.record("us-east-1", nil)
	short := func(text string) string {
		return strings.NewReplacer(both, "both", one, "one", none, "none", "NON_COMPLIANT", "bad", "COMPLIANT", "ok").Replace(text)
	}
	n := 0
	evaluate := func(parameters string, more map[string]any) string {
		n++
		name := fmt.Sprint("rule", n)
		expect(t, c.config("PutConfigRule", configRule(name, parameters, more)), 200, "")
		fields := strings.Fields(short(c.compliance(name)))
		sort.Strings(fields)
		return strings.Join(fields, " ")
	}
	for name, test := range map[string]struct {
		parameters string
		more       map[string]any
		want       string
	}{
		"key only, compared exactly":         {`{"tag1Key":"CostCenter"}`, nil, "both=ok none=bad one=ok"},
		"one value":                          {`{"tag1Key":"CostCenter","tag1Value":"42"}`, nil, "both=ok none=bad one=bad"},
		"value list":                         {`{"tag1Key":"CostCenter","tag1Value":"41,43"}`, nil, "both=bad none=bad one=ok"},
		"values are not trimmed":             {`{"tag1Key":"CostCenter","tag1Value":"42, 43"}`, nil, "both=ok none=bad one=bad"},
		"every key is required":              {`{"tag1Key":"CostCenter","tag2Key":"Team"}`, nil, "both=ok none=bad one=bad"},
		"a later key alone decides":          {`{"tag1Key":"tier","tag6Key":"Team","tag6Value":"data"}`, nil, "both=ok one=bad none=bad"},
		"scope by type":                      {`{"tag1Key":"Team"}`, map[string]any{"Scope": map[string]any{"ComplianceResourceTypes": []any{configCertificate, "AWS::S3::Bucket"}}}, "both=ok none=bad one=bad"},
		"scope by a type without resources":  {`{"tag1Key":"Team"}`, map[string]any{"Scope": map[string]any{"ComplianceResourceTypes": []any{"AWS::S3::Bucket"}}}, ""},
		"scope by one resource":              {`{"tag1Key":"Team"}`, map[string]any{"Scope": map[string]any{"ComplianceResourceTypes": []any{configCertificate}, "ComplianceResourceId": one}}, "one=bad"},
		"scope by tag key":                   {`{"tag1Key":"Team"}`, map[string]any{"Scope": map[string]any{"TagKey": "tier"}}, "both=ok one=bad"},
		"scope by tag key and value":         {`{"tag1Key":"Team"}`, map[string]any{"Scope": map[string]any{"TagKey": "tier", "TagValue": "silver"}}, "one=bad"},
		"scope by a tag value nothing holds": {`{"tag1Key":"Team"}`, map[string]any{"Scope": map[string]any{"TagKey": "tier", "TagValue": "bronze"}}, ""},
		"empty scope":                        {`{"tag1Key":"Team"}`, map[string]any{"Scope": map[string]any{}}, "both=ok none=bad one=bad"},
	} {
		want := strings.Fields(test.want)
		sort.Strings(want)
		if got := evaluate(test.parameters, test.more); got != strings.Join(want, " ") {
			t.Errorf("%s: %s, want %s", name, got, test.want)
		}
	}
	// A resource that leaves the scope loses its result; one that enters gets one.
	expect(t, c.config("PutConfigRule", configRule("scoped", `{"tag1Key":"Team"}`, map[string]any{"Scope": map[string]any{"TagKey": "tier", "TagValue": "silver"}})), 200, "")
	expect(t, c.call("us-east-1", "acm", "RemoveTagsFromCertificate", map[string]any{"CertificateArn": one, "Tags": []any{map[string]any{"Key": "tier"}}}), 200, "")
	c.tagCertificate("us-east-1", none, "tier", "silver")
	if got := short(c.compliance("scoped")); got != "none=bad" {
		t.Fatalf("scope membership follows the recorded tags: %s", got)
	}
	// Rule-level compliance: no result is INSUFFICIENT_DATA, and the filter selects by it.
	scope := map[string]any{"Scope": map[string]any{"TagKey": "tier", "TagValue": "bronze"}}
	expect(t, c.config("PutConfigRule", configRule("empty", `{"tag1Key":"Team"}`, scope)), 200, "")
	expect(t, c.config("PutConfigRule", configRule("fine", `{"tag1Key":"CostCenter"}`, map[string]any{"Scope": map[string]any{"TagKey": "Team"}})), 200, "")
	if got := c.ruleCompliance("empty"); fmt.Sprint(got) != "map[ComplianceType:INSUFFICIENT_DATA]" {
		t.Fatalf("a rule without results: %v", got)
	}
	byType := func(types ...any) string {
		if types == nil {
			types = []any{}
		}
		names := []string{}
		for _, item := range c.ok("DescribeComplianceByConfigRule", map[string]any{"ConfigRuleNames": []any{"empty", "scoped", "fine"}, "ComplianceTypes": types})["ComplianceByConfigRules"].([]any) {
			names = append(names, str(item.(map[string]any)["ConfigRuleName"]))
		}
		return strings.Join(names, ",")
	}
	// Rules are listed in creation order: scoped, empty, fine.
	if a, b, d, e, f := byType("INSUFFICIENT_DATA"), byType("NON_COMPLIANT"), byType("NON_COMPLIANT", "INSUFFICIENT_DATA"), byType(), byType("COMPLIANT"); a != "empty" || b != "scoped" || d != "scoped,empty" || e != "scoped,empty,fine" || f != "fine" {
		t.Fatalf("ComplianceTypes filter: %q %q %q %q %q", a, b, d, e, f)
	}
	expect(t, c.config("PutConfigRule", configRule("exact", `{"tag1Key":"CostCenter"}`, nil)), 200, "")
	results := func(input map[string]any) int {
		return len(c.ok("GetComplianceDetailsByConfigRule", input)["EvaluationResults"].([]any))
	}
	if results(map[string]any{"ConfigRuleName": "exact", "ComplianceTypes": []any{"NON_COMPLIANT"}}) != 1 || results(map[string]any{"ConfigRuleName": "exact", "ComplianceTypes": []any{"COMPLIANT"}}) != 2 ||
		results(map[string]any{"ConfigRuleName": "exact", "ComplianceTypes": []any{"NOT_APPLICABLE"}}) != 0 {
		t.Fatal("GetComplianceDetailsByConfigRule filters by ComplianceTypes")
	}
	expect(t, c.config("GetComplianceDetailsByConfigRule", map[string]any{"ConfigRuleName": "exact", "ComplianceTypes": []any{"INSUFFICIENT_DATA"}}), 400, "InvalidParameterValueException")
	failing := func(types ...any) int {
		if types == nil {
			types = []any{}
		}
		return len(c.ok("GetComplianceDetailsByResource", map[string]any{"ResourceType": configCertificate, "ResourceId": both, "ComplianceTypes": types})["EvaluationResults"].([]any))
	}
	if all, bad, good := failing(), failing("NON_COMPLIANT"), failing("COMPLIANT"); bad != 1 || good == 0 || all != bad+good {
		t.Fatalf("GetComplianceDetailsByResource filters by ComplianceTypes: %d %d %d", all, bad, good)
	}
	for name, input := range map[string]map[string]any{
		"filter":        {"ResourceType": configCertificate, "ResourceId": both, "ComplianceTypes": []any{"INSUFFICIENT_DATA"}},
		"no id":         {"ResourceType": configCertificate},
		"no type":       {"ResourceId": both},
		"evaluation id": {"ResourceEvaluationId": "evaluation-1"},
		"token":         {"ResourceType": configCertificate, "ResourceId": both, "NextToken": "0123456789abcdef0123456789abcdef"},
	} {
		if r := c.config("GetComplianceDetailsByResource", input); r.status != 400 || r.code() != "InvalidParameterValueException" {
			t.Errorf("%s: want InvalidParameterValueException, got %d %s", name, r.status, r.raw)
		}
	}
}

func TestConfigRuleInputIsValidatedBeforeAnythingIsStored(t *testing.T) {
	c := newConfigTest(t)
	c.record("us-east-1", nil)
	expect(t, c.config("PutConfigRule", configRule("existing", `{"tag1Key":"a"}`, nil)), 200, "")
	existing := c.ok("DescribeConfigRules", map[string]any{})["ConfigRules"].([]any)[0].(map[string]any)
	source := func(members map[string]any) map[string]any {
		members["Owner"], members["SourceIdentifier"] = "AWS", "REQUIRED_TAGS"
		return members
	}
	rule := func(members map[string]any) map[string]any {
		out := map[string]any{"ConfigRuleName": "new", "Source": source(map[string]any{}), "InputParameters": `{"tag1Key":"a"}`}
		for key, value := range members {
			if value == nil {
				delete(out, key)
			} else {
				out[key] = value
			}
		}
		return map[string]any{"ConfigRule": out}
	}
	parameters := func(text string) map[string]any { return rule(map[string]any{"InputParameters": text}) }
	scope := func(members map[string]any) map[string]any { return rule(map[string]any{"Scope": members}) }
	for name, input := range map[string]map[string]any{
		"lambda rule":             rule(map[string]any{"Source": map[string]any{"Owner": "CUSTOM_LAMBDA", "SourceIdentifier": "arn:aws:lambda:us-east-1:000000000000:function:f"}}),
		"policy rule":             rule(map[string]any{"Source": map[string]any{"Owner": "CUSTOM_POLICY", "CustomPolicyDetails": map[string]any{"PolicyRuntime": "guard-2.x.x", "PolicyText": "rule a {}"}}}),
		"other managed rule":      rule(map[string]any{"Source": map[string]any{"Owner": "AWS", "SourceIdentifier": "S3_BUCKET_VERSIONING_ENABLED"}}),
		"no identifier":           rule(map[string]any{"Source": map[string]any{"Owner": "AWS"}}),
		"source details":          rule(map[string]any{"Source": source(map[string]any{"SourceDetails": []any{map[string]any{"EventSource": "aws.config", "MessageType": "ConfigurationItemChangeNotification"}}})}),
		"policy details":          rule(map[string]any{"Source": source(map[string]any{"CustomPolicyDetails": map[string]any{"PolicyRuntime": "guard-2.x.x", "PolicyText": "rule a {}"}})}),
		"frequency":               rule(map[string]any{"MaximumExecutionFrequency": "One_Hour"}),
		"created by":              rule(map[string]any{"CreatedBy": "securityhub.amazonaws.com"}),
		"state":                   rule(map[string]any{"ConfigRuleState": "EVALUATING"}),
		"proactive":               rule(map[string]any{"EvaluationModes": []any{map[string]any{"Mode": "PROACTIVE"}}}),
		"mode twice":              rule(map[string]any{"EvaluationModes": []any{map[string]any{"Mode": "DETECTIVE"}, map[string]any{"Mode": "DETECTIVE"}}}),
		"no modes":                rule(map[string]any{"EvaluationModes": []any{}}),
		"no parameters":           rule(map[string]any{"InputParameters": nil}),
		"not json":                parameters(`tag1Key=a`),
		"json array":              parameters(`["tag1Key"]`),
		"json null":               parameters(`null`),
		"text after the object":   parameters(`{"tag1Key":"a"}]`),
		"no tag1Key":              parameters(`{"tag2Key":"a"}`),
		"empty tag1Key":           parameters(`{"tag1Key":""}`),
		"empty later key":         parameters(`{"tag1Key":"a","tag3Key":""}`),
		"value without key":       parameters(`{"tag1Key":"a","tag2Value":"b"}`),
		"unknown parameter":       parameters(`{"tag1Key":"a","tag7Key":"b"}`),
		"zeroth tag":              parameters(`{"tag1Key":"a","tag0Key":"b"}`),
		"misspelt parameter":      parameters(`{"tag1Key":"a","tag1key":"b"}`),
		"prefixed parameter":      parameters(`{"tag1Key":"a","xtag2Key":"b"}`),
		"suffix only":             parameters(`{"tag1Key":"a","Key":"b"}`),
		"two digits":              parameters(`{"tag1Key":"a","tag12Key":"b"}`),
		"non-string value":        parameters(`{"tag1Key":"a","tag1Value":42}`),
		"non-string key":          parameters(`{"tag1Key":["a"]}`),
		"unsupported scope type":  scope(map[string]any{"ComplianceResourceTypes": []any{"AWS::Athena::WorkGroup"}}),
		"repeated scope type":     scope(map[string]any{"ComplianceResourceTypes": []any{configCertificate, configCertificate}}),
		"value without tag key":   scope(map[string]any{"TagValue": "v"}),
		"id without type":         scope(map[string]any{"ComplianceResourceId": "x"}),
		"id with two types":       scope(map[string]any{"ComplianceResourceId": "x", "ComplianceResourceTypes": []any{configCertificate, "AWS::S3::Bucket"}}),
		"tag with type":           scope(map[string]any{"TagKey": "k", "ComplianceResourceTypes": []any{configCertificate}}),
		"tag with id":             scope(map[string]any{"TagKey": "k", "ComplianceResourceTypes": []any{configCertificate}, "ComplianceResourceId": "x"}),
		"no name":                 rule(map[string]any{"ConfigRuleName": nil}),
		"blank name":              rule(map[string]any{"ConfigRuleName": "  "}),
		"new rule with an id":     rule(map[string]any{"ConfigRuleId": "config-rule-abcdef"}),
		"new rule with an arn":    rule(map[string]any{"ConfigRuleArn": "arn:aws:config:us-east-1:000000000000:config-rule/config-rule-abcdef"}),
		"unknown id alone":        rule(map[string]any{"ConfigRuleName": nil, "ConfigRuleId": "config-rule-abcdef"}),
		"id of another rule":      rule(map[string]any{"ConfigRuleName": "new", "ConfigRuleId": existing["ConfigRuleId"]}),
		"name with a foreign arn": rule(map[string]any{"ConfigRuleName": "existing", "ConfigRuleArn": "arn:aws:config:us-east-1:000000000000:config-rule/config-rule-abcdef"}),
		"arn of another kind":     rule(map[string]any{"ConfigRuleName": nil, "ConfigRuleArn": c.ok("DescribeConfigurationRecorders", map[string]any{})["ConfigurationRecorders"].([]any)[0].(map[string]any)["arn"]}),
	} {
		before := c.dump()
		r := c.config("PutConfigRule", input)
		if r.status != 400 || r.code() != "InvalidParameterValueException" || c.dump() != before {
			t.Errorf("%s: want 400 InvalidParameterValueException and no change, got %d %s: %s", name, r.status, r.code(), r.raw)
		}
	}
	// An existing rule is also named by its ARN or its ID alone.
	for _, identity := range []map[string]any{{"ConfigRuleName": nil, "ConfigRuleArn": existing["ConfigRuleArn"]}, {"ConfigRuleName": nil, "ConfigRuleId": existing["ConfigRuleId"]},
		{"ConfigRuleName": "existing", "ConfigRuleArn": existing["ConfigRuleArn"], "ConfigRuleId": existing["ConfigRuleId"]}} {
		identity["Description"] = fmt.Sprint(len(identity), identity["ConfigRuleId"] != nil)
		expect(t, c.config("PutConfigRule", rule(identity)), 200, "")
		got := c.ok("DescribeConfigRules", map[string]any{})["ConfigRules"].([]any)
		if len(got) != 1 || got[0].(map[string]any)["Description"] != identity["Description"] || got[0].(map[string]any)["ConfigRuleName"] != "existing" {
			t.Fatalf("update by %v: %v", identity, got)
		}
	}
	// The same rule ID in another Region is another namespace.
	c.record("ap-northeast-1", nil)
	expect(t, c.in("ap-northeast-1", "PutConfigRule", rule(map[string]any{"ConfigRuleName": nil, "ConfigRuleArn": existing["ConfigRuleArn"]})), 400, "InvalidParameterValueException")
	expect(t, c.in("ap-northeast-1", "PutConfigRule", rule(map[string]any{"ConfigRuleName": "existing"})), 200, "")
	if east, tokyo := c.ok("DescribeConfigRules", map[string]any{})["ConfigRules"].([]any), c.in("ap-northeast-1", "DescribeConfigRules", map[string]any{}).body["ConfigRules"].([]any); len(east) != 1 || len(tokyo) != 1 ||
		east[0].(map[string]any)["ConfigRuleArn"] == tokyo[0].(map[string]any)["ConfigRuleArn"] || !strings.Contains(str(tokyo[0].(map[string]any)["ConfigRuleArn"]), ":ap-northeast-1:") {
		t.Fatalf("rules are regional: %v %v", east, tokyo)
	}
	expect(t, c.in("ap-northeast-1", "DeleteConfigRule", map[string]any{"ConfigRuleName": "existing"}), 200, "")
	if east := c.ok("DescribeConfigRules", map[string]any{})["ConfigRules"].([]any); len(east) != 1 {
		t.Fatalf("deleting a rule in one Region removed the other's: %v", east)
	}
}

func TestConfigStartConfigRulesEvaluationRerunsOncePerMinute(t *testing.T) {
	c := newConfigTest(t)
	certificate := c.certificate("us-east-1", "a.example.com", nil)
	c.record("us-east-1", nil)
	recorded := c.now
	expect(t, c.config("PutConfigRule", configRule("one", `{"tag1Key":"a"}`, nil)), 200, "")
	expect(t, c.config("PutConfigRule", configRule("two", `{"tag1Key":"a"}`, nil)), 200, "")
	invoked := func(rule string) any {
		return c.ok("DescribeConfigRuleEvaluationStatus", map[string]any{"ConfigRuleNames": []any{rule}})["ConfigRulesEvaluationStatus"].([]any)[0].(map[string]any)["LastSuccessfulInvocationTime"]
	}
	c.tick(10 * time.Minute)
	// The certificate changes, but the recorder is stopped: the evaluation
	// runs again on the last recorded state, with a new result time.
	expect(t, c.config("StopConfigurationRecorder", map[string]any{"ConfigurationRecorderName": "default"}), 200, "")
	c.tagCertificate("us-east-1", certificate, "a", "1")
	first := c.now
	expect(t, c.config("StartConfigRulesEvaluation", map[string]any{"ConfigRuleNames": []any{"one", "one"}}), 200, "")
	if got := c.compliance("one"); got != certificate+"=NON_COMPLIANT" {
		t.Fatalf("StartConfigRulesEvaluation must not record a new state: %s", got)
	}
	result := c.ok("GetComplianceDetailsByConfigRule", map[string]any{"ConfigRuleName": "one"})["EvaluationResults"].([]any)[0].(map[string]any)
	c.epoch(result["ResultRecordedTime"], first)
	c.epoch(result["EvaluationResultIdentifier"].(map[string]any)["OrderingTimestamp"], recorded)
	c.epoch(invoked("one"), first)
	c.epoch(invoked("two"), recorded)

	// The documented limit is one call per minute, also for another rule,
	// and it holds for every later minute, not only the first.
	for round := 0; round < 3; round++ {
		c.tick(59*time.Second + 999*time.Millisecond)
		before := c.dump()
		for _, rule := range []string{"one", "two"} {
			if r := c.config("StartConfigRulesEvaluation", map[string]any{"ConfigRuleNames": []any{rule}}); r.status != 400 || r.code() != "LimitExceededException" || c.dump() != before {
				t.Fatalf("round %d: a second call within a minute: %d %s", round, r.status, r.raw)
			}
		}
		c.tick(time.Millisecond)
		at := c.now
		expect(t, c.config("StartConfigRulesEvaluation", map[string]any{"ConfigRuleNames": []any{"two"}}), 200, "")
		c.epoch(invoked("two"), at)
		c.epoch(invoked("one"), first)
	}
	// The limit is per Region.
	c.record("ap-northeast-1", nil)
	expect(t, c.in("ap-northeast-1", "PutConfigRule", configRule("one", `{"tag1Key":"a"}`, nil)), 200, "")
	expect(t, c.in("ap-northeast-1", "StartConfigRulesEvaluation", map[string]any{"ConfigRuleNames": []any{"one"}}), 200, "")
	// One missing rule refuses the whole request and starts nothing.
	c.tick(time.Hour)
	before := c.dump()
	if r := c.config("StartConfigRulesEvaluation", map[string]any{"ConfigRuleNames": []any{"one", "missing"}}); r.status != 400 || r.code() != "NoSuchConfigRuleException" || c.dump() != before {
		t.Fatalf("a missing rule: %d %s", r.status, r.raw)
	}
	expect(t, c.config("StartConfigRulesEvaluation", map[string]any{"ConfigRuleNames": []any{}}), 400, "InvalidParameterValueException")
}

func TestConfigRuleListsPageWithBoundTokens(t *testing.T) {
	c := newConfigTest(t)
	bad := c.certificate("us-east-1", "a.example.com", nil)
	_ = bad
	for i := 0; i < 28; i++ {
		c.certificate("us-east-1", fmt.Sprintf("c%02d.example.com", i), nil)
	}
	c.record("us-east-1", nil)
	for i := 0; i < 52; i++ {
		expect(t, c.config("PutConfigRule", configRule(fmt.Sprintf("rule-%02d", i), `{"tag1Key":"a"}`, nil)), 200, "")
	}
	// walk follows the continuation token and returns the size of every page.
	walk := func(op, list string, input map[string]any) ([]int, int) {
		sizes, total := []int{}, 0
		seen := map[string]bool{}
		for {
			body := c.ok(op, input)
			page := body[list].([]any)
			for _, item := range page {
				key := fmt.Sprint(item)
				if seen[key] {
					t.Fatalf("%s repeated %s", op, key)
				}
				seen[key] = true
			}
			sizes, total = append(sizes, len(page)), total+len(page)
			token := str(body["NextToken"])
			if token == "" {
				return sizes, total
			}
			input["NextToken"] = token
		}
	}
	for name, test := range map[string]struct {
		op, list string
		input    map[string]any
		want     string
	}{
		"rules, simulator page of 25":           {"DescribeConfigRules", "ConfigRules", map[string]any{}, "[25 25 2]"},
		"rules, detective filter":               {"DescribeConfigRules", "ConfigRules", map[string]any{"Filters": map[string]any{"EvaluationMode": "DETECTIVE"}}, "[25 25 2]"},
		"rules, proactive filter":               {"DescribeConfigRules", "ConfigRules", map[string]any{"Filters": map[string]any{"EvaluationMode": "PROACTIVE"}}, "[0]"},
		"compliance by rule":                    {"DescribeComplianceByConfigRule", "ComplianceByConfigRules", map[string]any{}, "[25 25 2]"},
		"compliance by rule, filtered":          {"DescribeComplianceByConfigRule", "ComplianceByConfigRules", map[string]any{"ComplianceTypes": []any{"COMPLIANT"}}, "[0]"},
		"evaluation status, default page of 50": {"DescribeConfigRuleEvaluationStatus", "ConfigRulesEvaluationStatus", map[string]any{}, "[50 2]"},
		"evaluation status, limit 0":            {"DescribeConfigRuleEvaluationStatus", "ConfigRulesEvaluationStatus", map[string]any{"Limit": 0}, "[50 2]"},
		"evaluation status, limit 20":           {"DescribeConfigRuleEvaluationStatus", "ConfigRulesEvaluationStatus", map[string]any{"Limit": 20}, "[20 20 12]"},
		"details, default page of 10":           {"GetComplianceDetailsByConfigRule", "EvaluationResults", map[string]any{"ConfigRuleName": "rule-00"}, "[10 10 9]"},
		"details, limit 0":                      {"GetComplianceDetailsByConfigRule", "EvaluationResults", map[string]any{"ConfigRuleName": "rule-00", "Limit": 0}, "[10 10 9]"},
		"details, limit 20":                     {"GetComplianceDetailsByConfigRule", "EvaluationResults", map[string]any{"ConfigRuleName": "rule-00", "Limit": 20, "ComplianceTypes": []any{"NON_COMPLIANT"}}, "[20 9]"},
	} {
		if sizes, _ := walk(test.op, test.list, test.input); fmt.Sprint(sizes) != test.want {
			t.Errorf("%s: pages %v, want %s", name, sizes, test.want)
		}
	}
	// More failing resources than the cap are reported as capped.
	if got := c.ruleCompliance("rule-00"); fmt.Sprint(got["ComplianceContributorCount"]) != "map[CapExceeded:true CappedCount:25]" {
		t.Fatalf("capped contributor count %v", got)
	}
	// A named list returns exactly the named rules, once each.
	named := c.ok("DescribeConfigRules", map[string]any{"ConfigRuleNames": []any{"rule-07", "rule-03", "rule-07"}})["ConfigRules"].([]any)
	if len(named) != 2 || named[0].(map[string]any)["ConfigRuleName"] != "rule-03" || named[1].(map[string]any)["ConfigRuleName"] != "rule-07" {
		t.Fatalf("named rules %v", named)
	}
	token := func(op string, input map[string]any) string { return str(c.ok(op, input)["NextToken"]) }
	rules := token("DescribeConfigRules", map[string]any{})
	details := token("GetComplianceDetailsByConfigRule", map[string]any{"ConfigRuleName": "rule-00"})
	for name, test := range map[string]struct {
		op    string
		input map[string]any
		code  string
	}{
		"rules, other filter":      {"DescribeConfigRules", map[string]any{"NextToken": rules, "Filters": map[string]any{"EvaluationMode": "DETECTIVE"}}, "InvalidNextTokenException"},
		"rules, other names":       {"DescribeConfigRules", map[string]any{"NextToken": rules, "ConfigRuleNames": []any{"rule-00"}}, "InvalidNextTokenException"},
		"rules, other operation":   {"DescribeComplianceByConfigRule", map[string]any{"NextToken": rules}, "InvalidNextTokenException"},
		"compliance, other filter": {"DescribeComplianceByConfigRule", map[string]any{"NextToken": token("DescribeComplianceByConfigRule", map[string]any{}), "ComplianceTypes": []any{"NON_COMPLIANT"}}, "InvalidNextTokenException"},
		"status, other names":      {"DescribeConfigRuleEvaluationStatus", map[string]any{"NextToken": token("DescribeConfigRuleEvaluationStatus", map[string]any{}), "ConfigRuleNames": []any{"rule-00"}}, "InvalidNextTokenException"},
		"details, other rule":      {"GetComplianceDetailsByConfigRule", map[string]any{"ConfigRuleName": "rule-01", "NextToken": details}, "InvalidNextTokenException"},
		"details, other filter":    {"GetComplianceDetailsByConfigRule", map[string]any{"ConfigRuleName": "rule-00", "NextToken": details, "ComplianceTypes": []any{"COMPLIANT"}}, "InvalidNextTokenException"},
		"details, garbage":         {"GetComplianceDetailsByConfigRule", map[string]any{"ConfigRuleName": "rule-00", "NextToken": "zz"}, "InvalidNextTokenException"},
	} {
		if r := c.config(test.op, test.input); r.status != 400 || r.code() != test.code {
			t.Errorf("%s: want %s, got %d %s", name, test.code, r.status, r.raw)
		}
	}
	expect(t, c.in("ap-northeast-1", "DescribeConfigRules", map[string]any{"NextToken": rules}), 400, "InvalidNextTokenException")
}

func TestConfigRuleQuotaIsCountedInTheWriteTransaction(t *testing.T) {
	c := newConfigTest(t)
	c.record("us-east-1", nil)
	c.record("ap-northeast-1", nil)
	// Fill the Region to one below the documented 1000 rules, as PutConfigRule stores them.
	tx, err := c.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < configRuleQuota-1; i++ {
		id := fmt.Sprintf("config-rule-f%05d", i)
		arn := "arn:aws:config:us-east-1:000000000000:config-rule/" + id
		document, _ := json.Marshal(map[string]any{"ConfigRuleName": id, "ConfigRuleArn": arn, "ConfigRuleId": id, "InputParameters": `{"tag1Key":"a"}`})
		if _, err := tx.Exec(`INSERT INTO aws_catalog_resources(service, region, kind, parent, id, name, arn, document, tags, seq, generation) VALUES('config','us-east-1','configRule','',?,?,?,?,'{}',?,1)`, id, id, arn, string(document), 100000+i); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO aws_config_rule_status(rule_arn, activated_ms, started) VALUES(?,0,0)`, arn); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	expect(t, c.config("PutConfigRule", configRule("last", `{"tag1Key":"a"}`, nil)), 200, "")
	before := c.dump()
	if r := c.config("PutConfigRule", configRule("over", `{"tag1Key":"a"}`, nil)); r.status != 400 || r.code() != "MaxNumberOfConfigRulesExceededException" || c.dump() != before {
		t.Fatalf("the 1001st rule: %d %s", r.status, r.raw)
	}
	// Updating at the quota and creating in another Region still work.
	expect(t, c.config("PutConfigRule", configRule("last", `{"tag1Key":"b"}`, nil)), 200, "")
	expect(t, c.in("ap-northeast-1", "PutConfigRule", configRule("over", `{"tag1Key":"a"}`, nil)), 200, "")
	expect(t, c.config("DeleteConfigRule", map[string]any{"ConfigRuleName": "last"}), 200, "")
	expect(t, c.config("PutConfigRule", configRule("over", `{"tag1Key":"a"}`, nil)), 200, "")
}

func TestConfigTagsOnRecorderAndRule(t *testing.T) {
	c := newConfigTest(t)
	c.record("us-east-1", nil)
	expect(t, c.config("PutConfigRule", map[string]any{"ConfigRule": configRule("tags", `{"tag1Key":"a"}`, nil)["ConfigRule"], "Tags": []any{map[string]any{"Key": "team", "Value": "audit"}}}), 200, "")
	rule := str(c.ok("DescribeConfigRules", map[string]any{})["ConfigRules"].([]any)[0].(map[string]any)["ConfigRuleArn"])
	recorder := str(c.ok("DescribeConfigurationRecorders", map[string]any{})["ConfigurationRecorders"].([]any)[0].(map[string]any)["arn"])
	tags := func(arn string) string {
		return fmt.Sprint(c.ok("ListTagsForResource", map[string]any{"ResourceArn": arn})["Tags"])
	}
	if tags(rule) != "[map[Key:team Value:audit]]" || tags(recorder) != "[]" {
		t.Fatalf("creation tags: %s %s", tags(rule), tags(recorder))
	}
	// A later PutConfigRule does not change tags.
	expect(t, c.config("PutConfigRule", map[string]any{"ConfigRule": configRule("tags", `{"tag1Key":"a"}`, nil)["ConfigRule"], "Tags": []any{map[string]any{"Key": "team", "Value": "other"}}}), 200, "")
	if tags(rule) != "[map[Key:team Value:audit]]" {
		t.Fatalf("PutConfigRule changed the tags of an existing rule: %s", tags(rule))
	}
	for _, arn := range []string{rule, recorder} {
		expect(t, c.config("TagResource", map[string]any{"ResourceArn": arn, "Tags": []any{map[string]any{"Key": "env", "Value": "prod"}}}), 200, "")
		expect(t, c.config("UntagResource", map[string]any{"ResourceArn": arn, "TagKeys": []any{"team"}}), 200, "")
		if tags(arn) != "[map[Key:env Value:prod]]" {
			t.Fatalf("tags of %s: %s", arn, tags(arn))
		}
		// Tags are regional like the resource.
		expect(t, c.in("ap-northeast-1", "ListTagsForResource", map[string]any{"ResourceArn": arn}), 400, "ResourceNotFoundException")
	}
	many := []any{}
	for i := 0; i < 51; i++ {
		many = append(many, map[string]any{"Key": fmt.Sprint("k", i), "Value": "v"})
	}
	expect(t, c.config("PutConfigRule", map[string]any{"ConfigRule": configRule("many", `{"tag1Key":"a"}`, nil)["ConfigRule"], "Tags": many}), 400, "")
	expect(t, c.config("DescribeConfigRules", map[string]any{"ConfigRuleNames": []any{"many"}}), 400, "NoSuchConfigRuleException")
	// The recorder's tags go with it.
	expect(t, c.config("StopConfigurationRecorder", map[string]any{"ConfigurationRecorderName": "default"}), 200, "")
	expect(t, c.config("DeleteConfigurationRecorder", map[string]any{"ConfigurationRecorderName": "default"}), 200, "")
	expect(t, c.config("ListTagsForResource", map[string]any{"ResourceArn": recorder}), 400, "ResourceNotFoundException")
}

func TestConfigUnboundOperationsAnswer501AndUnknownOnes400(t *testing.T) {
	c := newConfigTest(t)
	for _, op := range []string{"DescribeDeliveryChannelStatus", "DeliverConfigSnapshot", "SelectResourceConfig", "PutEvaluations", "PutExternalEvaluation", "DeleteEvaluationResults",
		"GetDiscoveredResourceCounts", "DescribeComplianceByResource", "GetComplianceSummaryByConfigRule", "GetComplianceSummaryByResourceType", "ListConfigurationRecorders",
		"PutConformancePack", "PutRemediationConfigurations", "PutConfigurationAggregator", "PutOrganizationConfigRule", "PutResourceConfig", "StartResourceEvaluation",
		"PutServiceLinkedConfigurationRecorder", "AssociateResourceTypes", "GetCustomRulePolicy"} {
		before := c.dump()
		if r := c.config(op, map[string]any{}); r.status != 501 || r.code() != "UnknownOperationException" || c.dump() != before {
			t.Errorf("%s: want 501 UnknownOperationException, got %d %s", op, r.status, r.raw)
		}
	}
	expect(t, c.config("RecordEverything", map[string]any{}), 400, "UnknownOperationException")
	bound := 0
	for _, op := range awsConfig.Ops {
		if op.Kind == Native {
			bound++
		}
	}
	if bound != 20 {
		t.Fatalf("the documentation names 20 native AWS Config operations, the specification binds %d", bound)
	}
}

// configPolicy is an authorizer that allows the listed "action resource"
// pairs (everything when allow is nil), explicitly denies one pair and
// implicitly denies the rest.
func configPolicy(allow map[string]bool, explicit string, calls *[]string) Authorizer {
	var mu sync.Mutex
	return func(_ context.Context, _, action, resource string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if calls != nil {
			*calls = append(*calls, action+" "+resource)
		}
		switch {
		case action+" "+resource == explicit:
			return "explicitDeny", nil
		case allow == nil || allow[action+" "+resource]:
			return "allowed", nil
		}
		return "implicitDeny", nil
	}
}

func TestConfigAuthorizesTheDocumentedActionsBeforeAnyDisclosureOrChange(t *testing.T) {
	c := newConfigTest(t)
	certificate := c.certificate("us-east-1", "a.example.com", nil)
	c.record("us-east-1", nil)
	expect(t, c.config("PutConfigRule", configRule("tags", `{"tag1Key":"a"}`, nil)), 200, "")
	recorder := str(c.ok("DescribeConfigurationRecorders", map[string]any{})["ConfigurationRecorders"].([]any)[0].(map[string]any)["arn"])
	rule := str(c.ok("DescribeConfigRules", map[string]any{})["ConfigRules"].([]any)[0].(map[string]any)["ConfigRuleArn"])
	const recorderPattern = "arn:aws:config:us-east-1:000000000000:configuration-recorder/"
	const rulePattern = "arn:aws:config:us-east-1:000000000000:config-rule/*"
	tag := []any{map[string]any{"Key": "k", "Value": "v"}}
	for name, test := range map[string]struct {
		op    string
		input map[string]any
		// checks are the exact "action resource" pairs, in order.
		checks []string
		// missing marks a request that is refused as not found once allowed.
		code string
	}{
		"put recorder, update":       {"PutConfigurationRecorder", map[string]any{"ConfigurationRecorder": map[string]any{"roleARN": configRole}, "Tags": tag}, []string{"config:PutConfigurationRecorder " + recorder, "iam:PassRole " + configRole}, ""},
		"describe recorders":         {"DescribeConfigurationRecorders", map[string]any{}, []string{"config:DescribeConfigurationRecorders " + recorder}, ""},
		"describe recorder by name":  {"DescribeConfigurationRecorders", map[string]any{"ConfigurationRecorderNames": []any{"default"}}, []string{"config:DescribeConfigurationRecorders " + recorder}, ""},
		"describe missing recorder":  {"DescribeConfigurationRecorders", map[string]any{"ConfigurationRecorderNames": []any{"other"}}, []string{"config:DescribeConfigurationRecorders " + recorderPattern + "other/*"}, "NoSuchConfigurationRecorderException"},
		"describe recorder by arn":   {"DescribeConfigurationRecorders", map[string]any{"Arn": recorder + "x"}, []string{"config:DescribeConfigurationRecorders " + recorder + "x"}, "NoSuchConfigurationRecorderException"},
		"recorder status":            {"DescribeConfigurationRecorderStatus", map[string]any{}, []string{"config:DescribeConfigurationRecorderStatus " + recorder}, ""},
		"start recorder":             {"StartConfigurationRecorder", map[string]any{"ConfigurationRecorderName": "default"}, []string{"config:StartConfigurationRecorder " + recorder}, ""},
		"start missing recorder":     {"StartConfigurationRecorder", map[string]any{"ConfigurationRecorderName": "other"}, []string{"config:StartConfigurationRecorder " + recorderPattern + "other/*"}, "NoSuchConfigurationRecorderException"},
		"stop recorder":              {"StopConfigurationRecorder", map[string]any{"ConfigurationRecorderName": "default"}, []string{"config:StopConfigurationRecorder " + recorder}, ""},
		"delete recorder":            {"DeleteConfigurationRecorder", map[string]any{"ConfigurationRecorderName": "default"}, []string{"config:DeleteConfigurationRecorder " + recorder}, ""},
		"put channel":                {"PutDeliveryChannel", map[string]any{"DeliveryChannel": map[string]any{"s3BucketName": "b2"}}, []string{"config:PutDeliveryChannel *"}, ""},
		"put channel, no bucket":     {"PutDeliveryChannel", map[string]any{"DeliveryChannel": map[string]any{}}, []string{"config:PutDeliveryChannel *"}, "NoSuchBucketException"},
		"describe channels":          {"DescribeDeliveryChannels", map[string]any{}, []string{"config:DescribeDeliveryChannels *"}, ""},
		"describe missing channel":   {"DescribeDeliveryChannels", map[string]any{"DeliveryChannelNames": []any{"x"}}, []string{"config:DescribeDeliveryChannels *"}, "NoSuchDeliveryChannelException"},
		"delete channel":             {"DeleteDeliveryChannel", map[string]any{"DeliveryChannelName": "default"}, []string{"config:DeleteDeliveryChannel *"}, "LastDeliveryChannelDeleteFailedException"},
		"history":                    {"GetResourceConfigHistory", map[string]any{"resourceType": configCertificate, "resourceId": certificate}, []string{"config:GetResourceConfigHistory *"}, ""},
		"history, unknown":           {"GetResourceConfigHistory", map[string]any{"resourceType": configCertificate, "resourceId": "x"}, []string{"config:GetResourceConfigHistory *"}, "ResourceNotDiscoveredException"},
		"discovered":                 {"ListDiscoveredResources", map[string]any{"resourceType": configCertificate}, []string{"config:ListDiscoveredResources *"}, ""},
		"batch get":                  {"BatchGetResourceConfig", map[string]any{"resourceKeys": []any{map[string]any{"resourceType": configCertificate, "resourceId": certificate}}}, []string{"config:BatchGetResourceConfig *"}, ""},
		"put rule, create":           {"PutConfigRule", configRule("fresh", `{"tag1Key":"a"}`, nil), nil, ""},
		"put rule, update":           {"PutConfigRule", map[string]any{"ConfigRule": configRule("tags", `{"tag1Key":"b"}`, nil)["ConfigRule"], "Tags": tag}, []string{"config:PutConfigRule " + rule}, ""},
		"put rule, bad identity":     {"PutConfigRule", configRule("tags", `{"tag1Key":"b"}`, map[string]any{"ConfigRuleId": "config-rule-zzzzzz"}), []string{"config:PutConfigRule " + rulePattern}, "InvalidParameterValueException"},
		"put rule, no name":          {"PutConfigRule", map[string]any{"ConfigRule": map[string]any{"Source": map[string]any{"Owner": "AWS", "SourceIdentifier": "REQUIRED_TAGS"}, "InputParameters": `{"tag1Key":"a"}`}}, []string{"config:PutConfigRule " + rulePattern}, "InvalidParameterValueException"},
		"describe rules":             {"DescribeConfigRules", map[string]any{}, []string{"config:DescribeConfigRules *"}, ""},
		"describe missing rule":      {"DescribeConfigRules", map[string]any{"ConfigRuleNames": []any{"x"}}, []string{"config:DescribeConfigRules *"}, "NoSuchConfigRuleException"},
		"delete rule":                {"DeleteConfigRule", map[string]any{"ConfigRuleName": "tags"}, []string{"config:DeleteConfigRule " + rule}, ""},
		"delete missing rule":        {"DeleteConfigRule", map[string]any{"ConfigRuleName": "x"}, []string{"config:DeleteConfigRule " + rulePattern}, "NoSuchConfigRuleException"},
		"start evaluation":           {"StartConfigRulesEvaluation", map[string]any{"ConfigRuleNames": []any{"tags"}}, []string{"config:StartConfigRulesEvaluation " + rule}, ""},
		"start evaluation, no names": {"StartConfigRulesEvaluation", map[string]any{}, []string{"config:StartConfigRulesEvaluation " + rulePattern}, "InvalidParameterValueException"},
		"start missing evaluation":   {"StartConfigRulesEvaluation", map[string]any{"ConfigRuleNames": []any{"tags", "x"}}, []string{"config:StartConfigRulesEvaluation " + rule, "config:StartConfigRulesEvaluation " + rulePattern}, "NoSuchConfigRuleException"},
		"evaluation status":          {"DescribeConfigRuleEvaluationStatus", map[string]any{}, []string{"config:DescribeConfigRuleEvaluationStatus *"}, ""},
		"compliance by rule":         {"DescribeComplianceByConfigRule", map[string]any{}, []string{"config:DescribeComplianceByConfigRule *"}, ""},
		"details by rule":            {"GetComplianceDetailsByConfigRule", map[string]any{"ConfigRuleName": "tags"}, []string{"config:GetComplianceDetailsByConfigRule " + rule}, ""},
		"details by missing rule":    {"GetComplianceDetailsByConfigRule", map[string]any{"ConfigRuleName": "x"}, []string{"config:GetComplianceDetailsByConfigRule " + rulePattern}, "NoSuchConfigRuleException"},
		"details by resource":        {"GetComplianceDetailsByResource", map[string]any{"ResourceType": configCertificate, "ResourceId": certificate}, []string{"config:GetComplianceDetailsByResource *"}, ""},
		"tag recorder":               {"TagResource", map[string]any{"ResourceArn": recorder, "Tags": tag}, []string{"config:TagResource " + recorder}, ""},
		"untag rule":                 {"UntagResource", map[string]any{"ResourceArn": rule, "TagKeys": []any{"k"}}, []string{"config:UntagResource " + rule}, ""},
		"list rule tags":             {"ListTagsForResource", map[string]any{"ResourceArn": rule}, []string{"config:ListTagsForResource " + rule}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			// Changes made by an allowed run are undone by copying the database back.
			snapshot := c.save()
			var calls []string
			recorded := configPolicy(nil, "", &calls)
			// A function of a test: the harness then sends each request once.
			c.restart(func(ctx context.Context, principal, action, resource string) (string, error) {
				return recorded(ctx, principal, action, resource)
			})
			if name == "put rule, create" {
				// The ARN of a new rule is generated, so it is read back.
				expect(t, c.config(test.op, test.input), 200, "")
				created := str(c.ok("DescribeConfigRules", map[string]any{"ConfigRuleNames": []any{"fresh"}})["ConfigRules"].([]any)[0].(map[string]any)["ConfigRuleArn"])
				if len(calls) < 1 || calls[0] != "config:PutConfigRule "+created {
					t.Fatalf("checks %v", calls)
				}
				expect(t, c.config("DeleteConfigRule", map[string]any{"ConfigRuleName": "fresh"}), 200, "")
				return
			}
			c.now = c.now.Add(2 * time.Minute)
			r := c.config(test.op, test.input)
			if test.code == "" && r.status != 200 || test.code != "" && (r.status != 400 || r.code() != test.code) {
				t.Fatalf("allowed: %d %s", r.status, r.raw)
			}
			if fmt.Sprint(calls) != fmt.Sprint(test.checks) {
				t.Fatalf("checked %v\nwant    %v", calls, test.checks)
			}
			// Restore, then deny each documented check in turn, implicitly and
			// explicitly: the answer is AccessDeniedException with HTTP 403
			// and nothing is stored, whether or not the target exists.
			c.restore(snapshot)
			for i := range test.checks {
				allow := map[string]bool{}
				for _, earlier := range test.checks[:i] {
					allow[earlier] = true
				}
				for _, explicit := range []string{"", test.checks[i]} {
					every := allow
					if explicit != "" {
						every = nil
					}
					c.restart(configPolicy(every, explicit, nil))
					before := c.dump()
					r := c.config(test.op, test.input)
					if r.status != 403 || r.code() != "AccessDeniedException" || c.dump() != before {
						t.Fatalf("denied %q (explicit %q): %d %s", test.checks[i], explicit, r.status, r.raw)
					}
				}
			}
		})
	}
}

// restore rewrites the catalog and AWS Config tables from the copy save kept.
func (c *configTest) restore(snapshot string) {
	c.t.Helper()
	if c.dump() == snapshot {
		return
	}
	saved, ok := configSnapshots[snapshot]
	if !ok {
		c.t.Fatal("no saved copy of this state")
	}
	tables := []string{"aws_config_evaluations", "aws_config_rule_status", "aws_config_items", "aws_config_resources", "aws_config_reevaluations",
		"aws_config_recorder_status", "aws_config_delivery_channels", "aws_catalog_resources"}
	tx, err := c.db.Begin()
	if err != nil {
		c.t.Fatal(err)
	}
	defer tx.Rollback()
	for _, table := range tables {
		if _, err := tx.Exec("DELETE FROM " + table); err != nil {
			c.t.Fatal(err)
		}
	}
	for i := len(tables) - 1; i >= 0; i-- {
		for _, values := range saved[tables[i]] {
			marks := strings.TrimSuffix(strings.Repeat("?,", len(values)), ",")
			if _, err := tx.Exec("INSERT INTO "+tables[i]+" VALUES("+marks+")", values...); err != nil {
				c.t.Fatal(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		c.t.Fatal(err)
	}
	if c.dump() != snapshot {
		c.t.Fatal("restore did not reproduce the saved state")
	}
}

var configSnapshots = map[string]map[string][][]any{}

// save keeps a copy of every table restore rewrites, keyed by the dump.
func (c *configTest) save() string {
	c.t.Helper()
	copyOf := map[string][][]any{}
	for _, table := range []string{"aws_config_evaluations", "aws_config_rule_status", "aws_config_items", "aws_config_resources", "aws_config_reevaluations",
		"aws_config_recorder_status", "aws_config_delivery_channels", "aws_catalog_resources"} {
		rows, err := c.db.Query("SELECT * FROM " + table + " ORDER BY rowid")
		if err != nil {
			c.t.Fatal(err)
		}
		columns, _ := rows.Columns()
		for rows.Next() {
			values := make([]any, len(columns))
			pointers := make([]any, len(columns))
			for i := range values {
				pointers[i] = &values[i]
			}
			if err := rows.Scan(pointers...); err != nil {
				c.t.Fatal(err)
			}
			copyOf[table] = append(copyOf[table], values)
		}
		rows.Close()
	}
	key := c.dump()
	configSnapshots[key] = copyOf
	return key
}

func TestConfigPassRoleAndTagOnCreateAreAuthorized(t *testing.T) {
	c := newConfigTest(t)
	tag := []any{map[string]any{"Key": "k", "Value": "v"}}
	put := map[string]any{"ConfigurationRecorder": map[string]any{"roleARN": configRole}}
	tagged := map[string]any{"ConfigurationRecorder": map[string]any{"roleARN": configRole}, "Tags": tag}
	var calls []string
	c.restart(configPolicy(nil, "", &calls))
	// The recorder ARN is generated, so only its shape can be asserted before creation.
	denyAll := func(input map[string]any, op string, denied ...string) {
		t.Helper()
		for _, action := range denied {
			for _, explicit := range []bool{false, true} {
				c.restart(func(_ context.Context, _, got, _ string) (string, error) {
					if got != action {
						return "allowed", nil
					}
					if explicit {
						return "explicitDeny", nil
					}
					return "implicitDeny", nil
				})
				before := c.dump()
				if r := c.config(op, input); r.status != 403 || r.code() != "AccessDeniedException" || c.dump() != before {
					t.Fatalf("%s without %s (explicit %v): %d %s", op, action, explicit, r.status, r.raw)
				}
			}
		}
	}
	denyAll(tagged, "PutConfigurationRecorder", "config:PutConfigurationRecorder", "iam:PassRole", "config:TagResource")
	// Without tags no TagResource permission is needed, and none is checked.
	c.restart(func(_ context.Context, _, action, _ string) (string, error) {
		calls = append(calls, action)
		if action == "config:TagResource" {
			return "explicitDeny", nil
		}
		return "allowed", nil
	})
	calls = nil
	expect(t, c.config("PutConfigurationRecorder", put), 200, "")
	if fmt.Sprint(calls) != "[config:PutConfigurationRecorder iam:PassRole]" {
		t.Fatalf("checks of an untagged creation: %v", calls)
	}
	// An update ignores Tags, so it needs no TagResource permission either.
	expect(t, c.config("PutConfigurationRecorder", tagged), 200, "")
	// The role is checked on every update too, with the new role as resource.
	calls = nil
	c.restart(configPolicy(nil, "iam:PassRole "+configRole+"-other", &calls))
	before := c.dump()
	if r := c.config("PutConfigurationRecorder", map[string]any{"ConfigurationRecorder": map[string]any{"roleARN": configRole + "-other"}}); r.status != 403 || c.dump() != before {
		t.Fatalf("passing another role: %d %s", r.status, r.raw)
	}
	c.restart(nil)
	expect(t, c.config("PutDeliveryChannel", map[string]any{"DeliveryChannel": map[string]any{"s3BucketName": "b"}}), 200, "")
	rule := map[string]any{"ConfigRule": configRule("tags", `{"tag1Key":"a"}`, nil)["ConfigRule"], "Tags": tag}
	denyAll(rule, "PutConfigRule", "config:PutConfigRule", "config:TagResource")
	c.restart(func(_ context.Context, _, action, _ string) (string, error) {
		if action == "config:TagResource" {
			return "implicitDeny", nil
		}
		return "allowed", nil
	})
	expect(t, c.config("PutConfigRule", configRule("untagged", `{"tag1Key":"a"}`, nil)), 200, "")
	expect(t, c.config("PutConfigRule", map[string]any{"ConfigRule": configRule("untagged", `{"tag1Key":"b"}`, nil)["ConfigRule"], "Tags": tag}), 200, "")
	// A second recorder name is disclosed as over the limit only to an authorized caller.
	c.restart(configPolicy(map[string]bool{}, "", nil))
	expect(t, c.config("PutConfigurationRecorder", map[string]any{"ConfigurationRecorder": map[string]any{"name": "second", "roleARN": configRole}}), 403, "AccessDeniedException")
}

func TestConfigRefusesARowReplacedAfterAuthorization(t *testing.T) {
	c := newConfigTest(t)
	c.record("us-east-1", nil)
	expect(t, c.config("PutConfigRule", configRule("tags", `{"tag1Key":"a"}`, nil)), 200, "")
	// swap replaces the authorized row with a new one of the same name while
	// the request is between its authorization and its transaction.
	swap := func(kind string) Authorizer {
		done := false
		return func(context.Context, string, string, string) (string, error) {
			if !done {
				done = true
				// A recorder is recognized by its ID, a rule by its creation sequence.
				if _, err := c.db.Exec(`UPDATE aws_catalog_resources SET id=CASE kind WHEN 'configRule' THEN id ELSE id||'x' END, seq=seq+1000 WHERE service='config' AND kind=?`, kind); err != nil {
					t.Fatal(err)
				}
			}
			return "allowed", nil
		}
	}
	for name, test := range map[string]struct {
		kind, op string
		input    map[string]any
		code     string
	}{
		"start recorder":  {configRecorderKind, "StartConfigurationRecorder", map[string]any{"ConfigurationRecorderName": "default"}, "NoSuchConfigurationRecorderException"},
		"stop recorder":   {configRecorderKind, "StopConfigurationRecorder", map[string]any{"ConfigurationRecorderName": "default"}, "NoSuchConfigurationRecorderException"},
		"delete recorder": {configRecorderKind, "DeleteConfigurationRecorder", map[string]any{"ConfigurationRecorderName": "default"}, "NoSuchConfigurationRecorderException"},
		"recorder status": {configRecorderKind, "DescribeConfigurationRecorderStatus", map[string]any{}, "NoSuchConfigurationRecorderException"},
		"update recorder": {configRecorderKind, "PutConfigurationRecorder", map[string]any{"ConfigurationRecorder": map[string]any{"roleARN": configRole}}, "ValidationException"},
		"delete rule":     {configRuleKind, "DeleteConfigRule", map[string]any{"ConfigRuleName": "tags"}, "NoSuchConfigRuleException"},
		"update rule":     {configRuleKind, "PutConfigRule", configRule("tags", `{"tag1Key":"b"}`, nil), "InvalidParameterValueException"},
		"start rule":      {configRuleKind, "StartConfigRulesEvaluation", map[string]any{"ConfigRuleNames": []any{"tags"}}, "NoSuchConfigRuleException"},
		"rule details":    {configRuleKind, "GetComplianceDetailsByConfigRule", map[string]any{"ConfigRuleName": "tags"}, "NoSuchConfigRuleException"},
	} {
		c.restart(swap(test.kind))
		r := c.config(test.op, test.input)
		after := c.dump()
		if r.status != 400 || r.code() != test.code {
			t.Errorf("%s: a replaced row must not be used: %d %s", name, r.status, r.raw)
		}
		// Nothing but the swap itself changed.
		c.restart(nil)
		if c.dump() != after {
			t.Errorf("%s: state changed after the refusal", name)
		}
	}
}

func TestConfigConcurrentRequestsNeverFailInternally(t *testing.T) {
	c := newConfigTest(t)
	c.certificate("us-east-1", "a.example.com", nil)
	c.record("us-east-1", nil)
	var wg sync.WaitGroup
	var mu sync.Mutex
	statuses := map[string]int{}
	run := func(op string, input func(i int) map[string]any) {
		for i := 0; i < 12; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				r := c.config(op, input(i))
				mu.Lock()
				defer mu.Unlock()
				statuses[fmt.Sprint(op, " ", r.status, " ", r.code())]++
				if r.status >= 500 {
					t.Errorf("%s: %d %s", op, r.status, r.raw)
				}
			}(i)
		}
	}
	run("PutConfigRule", func(int) map[string]any { return configRule("same", `{"tag1Key":"a"}`, nil) })
	run("PutConfigRule", func(i int) map[string]any { return configRule(fmt.Sprint("rule", i), `{"tag1Key":"a"}`, nil) })
	run("PutConfigurationRecorder", func(i int) map[string]any {
		return map[string]any{"ConfigurationRecorder": map[string]any{"roleARN": fmt.Sprint(configRole, i)}}
	})
	run("StopConfigurationRecorder", func(int) map[string]any { return map[string]any{"ConfigurationRecorderName": "default"} })
	run("StartConfigurationRecorder", func(int) map[string]any { return map[string]any{"ConfigurationRecorderName": "default"} })
	run("ListDiscoveredResources", func(int) map[string]any { return map[string]any{"resourceType": configCertificate} })
	run("DescribeComplianceByConfigRule", func(int) map[string]any { return map[string]any{} })
	run("StartConfigRulesEvaluation", func(int) map[string]any { return map[string]any{"ConfigRuleNames": []any{"same"}} })
	wg.Wait()
	rules := c.ok("DescribeConfigRules", map[string]any{})["ConfigRules"].([]any)
	if len(rules) != 13 {
		t.Fatalf("13 distinct rule names were put, %d rules exist: %v", len(rules), statuses)
	}
	var items, resources int
	if err := c.db.QueryRow(`SELECT (SELECT count(*) FROM aws_config_items), (SELECT count(*) FROM aws_config_resources)`).Scan(&items, &resources); err != nil || items != 1 || resources != 1 {
		t.Fatalf("one unchanged resource has one item: %d items, %d resources (%v)", items, resources, err)
	}
	// A recorder created by many callers at once exists once.
	fresh := newConfigTest(t)
	var created sync.WaitGroup
	codes := make([]string, 8)
	for i := range codes {
		created.Add(1)
		go func(i int) {
			defer created.Done()
			r := fresh.config("PutConfigurationRecorder", map[string]any{"ConfigurationRecorder": map[string]any{"name": fmt.Sprint("r", i), "roleARN": configRole}})
			codes[i] = fmt.Sprint(r.status, r.code())
		}(i)
	}
	created.Wait()
	won := 0
	for _, code := range codes {
		switch code {
		case "200":
			won++
		case "400MaxNumberOfConfigurationRecordersExceededException":
		default:
			t.Fatalf("concurrent creation answered %s", code)
		}
	}
	if got := fresh.ok("DescribeConfigurationRecorders", map[string]any{})["ConfigurationRecorders"].([]any); won != 1 || len(got) != 1 {
		t.Fatalf("%d creations succeeded and %d recorders exist", won, len(got))
	}
}

func TestConfigWritesAreAtomicUnderStorageFaults(t *testing.T) {
	for name, op := range map[string]func(c *configTest) reply{
		"start recorder": func(c *configTest) reply {
			return c.config("StartConfigurationRecorder", map[string]any{"ConfigurationRecorderName": "default"})
		},
		"put rule": func(c *configTest) reply { return c.config("PutConfigRule", configRule("new", `{"tag1Key":"b"}`, nil)) },
		"update recorder": func(c *configTest) reply {
			return c.config("PutConfigurationRecorder", map[string]any{"ConfigurationRecorder": map[string]any{"roleARN": configRole, "recordingGroup": map[string]any{"resourceTypes": []any{configCertificate}}}})
		},
		"history": func(c *configTest) reply {
			return c.config("ListDiscoveredResources", map[string]any{"resourceType": configCertificate})
		},
		"delete rule": func(c *configTest) reply {
			return c.config("DeleteConfigRule", map[string]any{"ConfigRuleName": "tags"})
		},
		"reevaluate": func(c *configTest) reply {
			return c.config("StartConfigRulesEvaluation", map[string]any{"ConfigRuleNames": []any{"tags"}})
		},
	} {
		t.Run(name, func(t *testing.T) {
			setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
				c := newConfigTestOn(t, db)
				first := c.certificate("us-east-1", "a.example.com", nil)
				c.record("us-east-1", nil)
				expect(t, c.config("PutConfigRule", configRule("tags", `{"tag1Key":"a"}`, nil)), 200, "")
				expect(t, c.config("StopConfigurationRecorder", map[string]any{"ConfigurationRecorderName": "default"}), 200, "")
				// Pending work for the pass: a changed, a deleted and a new resource.
				second := c.certificate("us-east-1", "b.example.com", nil)
				_ = second
				c.tagCertificate("us-east-1", first, "a", "1")
				c.workGroup("us-east-1", "wg", nil)
				if name != "start recorder" {
					expect(t, c.config("StartConfigurationRecorder", map[string]any{"ConfigurationRecorderName": "default"}), 200, "")
					c.certificate("us-east-1", "c.example.com", nil)
					expect(t, c.call("us-east-1", "acm", "DeleteCertificate", map[string]any{"CertificateArn": first}), 200, "")
				}
				c.tick(2 * time.Minute)
				return func(context.Context) error {
					if r := op(c); r.status != 200 {
						return errors.New(r.raw)
					}
					return nil
				}
			}
			sweepFaultsMode(t, faultAtomic, setup)
			sweepFaultsMode(t, faultRecover, setup)
		})
	}
}

// Rows of the previous release: stored queries and the retention
// configuration, written by the generic operations, are the only AWS Config
// rows it stored. They must load and work unchanged beside the new tables.
func TestConfigServesRowsWrittenByThePreviousRelease(t *testing.T) {
	c := newConfigTest(t)
	inject(t, c.db,
		`INSERT INTO aws_catalog_resources(service, region, kind, parent, id, name, arn, document, tags, seq, generation) VALUES
 ('config','us-east-1','storedQuery','','query-0123456789abcdef','buckets','arn:aws:config:us-east-1:000000000000:stored-query/buckets/query-0123456789abcdef',
  '{"Expression":"SELECT resourceId","QueryArn":"arn:aws:config:us-east-1:000000000000:stored-query/buckets/query-0123456789abcdef","QueryId":"query-0123456789abcdef","QueryName":"buckets"}','{"team":"audit"}',900,1),
 ('config','us-east-1','retentionConfiguration','','default','default','arn:aws:config:us-east-1:000000000000:retention-configuration/default',
  '{"Name":"default","RetentionPeriodInDays":90}','{}',901,2)`,
		`UPDATE aws_catalog_sequence SET next=902`)
	c.restart(nil)
	query := c.ok("GetStoredQuery", map[string]any{"QueryName": "buckets"})["StoredQuery"].(map[string]any)
	if query["Expression"] != "SELECT resourceId" || query["QueryId"] != "query-0123456789abcdef" {
		t.Fatalf("stored query of the previous release: %v", query)
	}
	retention := c.ok("DescribeRetentionConfigurations", map[string]any{})["RetentionConfigurations"].([]any)
	if fmt.Sprint(retention) != "[map[Name:default RetentionPeriodInDays:90]]" {
		t.Fatalf("retention configuration of the previous release: %v", retention)
	}
	if tags := fmt.Sprint(c.ok("ListTagsForResource", map[string]any{"ResourceArn": query["QueryArn"]})["Tags"]); tags != "[map[Key:team Value:audit]]" {
		t.Fatalf("tags of the previous release: %s", tags)
	}
	// Neither row is a recorder or a rule, and neither is recorded.
	c.workGroup("us-east-1", "wg", nil)
	c.record("us-east-1", nil)
	expect(t, c.config("PutConfigRule", configRule("tags", `{"tag1Key":"a"}`, nil)), 200, "")
	if rules := c.ok("DescribeConfigRules", map[string]any{})["ConfigRules"].([]any); len(rules) != 1 {
		t.Fatalf("rules %v", rules)
	}
	var items int
	if err := c.db.QueryRow(`SELECT count(*) FROM aws_config_items`).Scan(&items); err != nil || items != 1 {
		t.Fatalf("only the work group is recorded: %d items (%v)", items, err)
	}
	expect(t, c.config("DeleteStoredQuery", map[string]any{"QueryName": "buckets"}), 200, "")
	expect(t, c.config("DeleteRetentionConfiguration", map[string]any{"RetentionConfigurationName": "default"}), 200, "")
	// A stored rule this version cannot evaluate is reported, never repaired
	// or dropped, and start-up still succeeds.
	inject(t, c.db, `UPDATE aws_catalog_resources SET document=json_set(document,'$.InputParameters','{"other":"x"}') WHERE kind='configRule'`)
	before := c.dump()
	c.restart(nil)
	if r := c.config("DescribeComplianceByConfigRule", map[string]any{}); r.status != 500 || c.dump() != before {
		t.Fatalf("a rule this version cannot evaluate: %d %s", r.status, r.raw)
	}
	expect(t, c.config("DescribeConfigRules", map[string]any{}), 200, "")
	expect(t, c.config("DeleteConfigRule", map[string]any{"ConfigRuleName": "tags"}), 200, "")
	expect(t, c.config("DescribeComplianceByConfigRule", map[string]any{}), 200, "")
}

func TestConfigStartupStoresNoCatalogRow(t *testing.T) {
	c := newConfigTest(t)
	var rows int
	if err := c.db.QueryRow(`SELECT count(*) FROM aws_catalog_resources`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("a fresh store holds %d catalog rows (%v)", rows, err)
	}
}

// A StartConfigRulesEvaluation without rule names is authorized against the
// Region's rule ARNs and refused, so it cannot take the once-per-minute slot.
func TestConfigStartEvaluationWithoutNamesTakesNoSlot(t *testing.T) {
	c := newConfigTest(t)
	c.record("us-east-1", nil)
	expect(t, c.config("PutConfigRule", configRule("tags", `{"tag1Key":"a"}`, nil)), 200, "")
	before := c.dump()
	expect(t, c.config("StartConfigRulesEvaluation", map[string]any{}), 400, "InvalidParameterValueException")
	if c.dump() != before {
		t.Fatal("a refused evaluation without names changed state")
	}
	expect(t, c.config("StartConfigRulesEvaluation", map[string]any{"ConfigRuleNames": []any{"tags"}}), 200, "")
}

// A generated rule ID that is already stored is refused by the catalog's
// unique ARN with ResourceInUseException, not HTTP 500, and stores nothing.
func TestConfigNewRuleIDCollisionIsRefused(t *testing.T) {
	c := newConfigTest(t)
	c.record("us-east-1", nil)
	var before string
	c.restart(func(_ context.Context, _, action, resource string) (string, error) {
		if action == "config:PutConfigRule" && before == "" {
			// Store another rule under the ARN this request was authorized for.
			tx, err := c.db.Begin()
			if err != nil {
				return "", err
			}
			defer tx.Rollback()
			seq, err := nextSeq(tx)
			if err != nil {
				return "", err
			}
			taken := row{Service: configModel, Region: "us-east-1", Kind: configRuleKind, ID: "config-rule-taken0", Name: "other",
				ARN: resource, Tags: map[string]string{}, Document: map[string]any{"ConfigRuleName": "other"}, Seq: seq}
			if err := insertRow(tx, taken); err != nil {
				return "", err
			}
			if err := tx.Commit(); err != nil {
				return "", err
			}
			before = c.dump()
		}
		return "allowed", nil
	})
	expect(t, c.config("PutConfigRule", configRule("fresh", `{"tag1Key":"a"}`, nil)), 400, "ResourceInUseException")
	if before == "" || c.dump() != before {
		t.Fatal("a colliding rule ID stored something")
	}
}
