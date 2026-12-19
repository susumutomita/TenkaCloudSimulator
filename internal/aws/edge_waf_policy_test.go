package aws

import (
	"encoding/json"
	"maps"
	"strconv"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

type edgeTestMap = map[string]any

func edgeTestVisible() edgeTestMap {
	return edgeTestMap{"CloudWatchMetricsEnabled": true, "SampledRequestsEnabled": false, "MetricName": "Audit"}
}

func edgeTestACL(rules ...any) edgeTestMap {
	p := edgeTestMap{"Scope": "CLOUDFRONT", "DefaultAction": edgeTestMap{"Block": edgeTestMap{}}, "VisibilityConfig": edgeTestVisible()}
	if rules != nil {
		p["Rules"] = rules
	}
	return p
}

func edgeTestRule(i int, group string) edgeTestMap {
	id := strconv.Itoa(i)
	rule := edgeTestMap{"Name": "Rule" + id, "Priority": json.Number(id), "VisibilityConfig": edgeTestVisible()}
	if group == "" {
		rule["Action"] = edgeTestMap{"Count": edgeTestMap{}}
		rule["Statement"] = edgeTestMap{"RateBasedStatement": edgeTestMap{"AggregateKeyType": "IP", "Limit": json.Number("10")}}
	} else {
		rule["OverrideAction"] = edgeTestMap{"None": edgeTestMap{}}
		rule["Statement"] = edgeTestMap{"ManagedRuleGroupStatement": edgeTestMap{"Name": group, "VendorName": "AWS"}}
	}
	return rule
}

func requireEdgeRefusal(t *testing.T, p edgeTestMap) {
	t.Helper()
	if units, err := validateEdgeWebACL(p); err == nil || units != 0 {
		t.Fatalf("expected refusal without capacity, got %d, %v", units, err)
	}
}

func TestEdgeWebACLTaggedTemplate(t *testing.T) {
	const properties = `
Name: ExampleDistribution
Scope: CLOUDFRONT
Description: Traffic metrics for a public archive
DefaultAction: {Allow: {}}
VisibilityConfig: {MetricName: Archive, SampledRequestsEnabled: false, CloudWatchMetricsEnabled: true}
Tags: [{Key: Owner, Value: Records}]
DataProtectionConfig:
  DataProtections:
    - Field: {FieldType: SINGLE_HEADER, FieldKeys: [X-Record]}
      Action: SUBSTITUTION
    - Field: {FieldType: SINGLE_QUERY_ARGUMENT, FieldKeys: [record, edition]}
      Action: SUBSTITUTION
Rules:
  - Name: ObserveBadInputs
    Priority: 0
    Statement:
      ManagedRuleGroupStatement:
        VendorName: AWS
        Name: AWSManagedRulesKnownBadInputsRuleSet
        Version: Version_1.26
        RuleActionOverrides:
          - Name: PROPFIND_METHOD
            ActionToUse: {Count: {}}
    OverrideAction: {None: {}}
    VisibilityConfig: {MetricName: Inputs, SampledRequestsEnabled: false, CloudWatchMetricsEnabled: true}
  - Name: RequestsPerLocale
    Priority: 7
    Statement:
      RateBasedStatement:
        AggregateKeyType: CUSTOM_KEYS
        Limit: 800
        EvaluationWindowSec: 300
        CustomKeys:
          - IP: {}
          - Header:
              Name: Accept-Language
              TextTransformations: [{Priority: 0, Type: LOWERCASE}]
    Action: {Block: {}}
    VisibilityConfig: {MetricName: Locales, SampledRequestsEnabled: true, CloudWatchMetricsEnabled: true}
`
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(properties), &doc); err != nil {
		t.Fatal(err)
	}
	resolved, err := taggedYAML(&doc)
	if err != nil {
		t.Fatal(err)
	}
	p := resolved.(edgeTestMap)
	before, _ := json.Marshal(p)
	if units, err := validateEdgeWebACL(p); err != nil || units != 262 {
		t.Fatalf("template: %d, %v", units, err)
	}
	after, _ := json.Marshal(p)
	if string(before) != string(after) {
		t.Fatal("validation mutated properties")
	}
}

func TestEdgeWebACLCatalog(t *testing.T) {
	for _, tc := range []struct {
		group, version, override string
		want                     int
	}{
		{"AWSManagedRulesCommonRuleSet", "Version_1.22", "SizeRestrictions_BODY", 700},
		{"AWSManagedRulesAmazonIpReputationList", "", "AWSManagedReconnaissanceList", 25},
		{"AWSManagedRulesAnonymousIpList", "", "", 50},
		{"AWSManagedRulesAdminProtectionRuleSet", "", "AdminProtection_URIPATH", 100},
		{"AWSManagedRulesLinuxRuleSet", "Version_2.6", "LFI_HEADER", 200},
		{"AWSManagedRulesKnownBadInputsRuleSet", "Version_1.27", "ApacheMod_HTTP2", 200},
		{"AWSManagedRulesSQLiRuleSet", "Version_2.3", "SQLiExtendedPatterns_HEADER", 200},
		{"AWSManagedRulesSQLiRuleSet", "Version_2.0", "", 200},
		{"AWSManagedRulesCommonRuleSet", "Version_1.26", "", 0},
		{"AWSManagedRulesKnownBadInputsRuleSet", "Version_1.26", "ApacheMod_HTTP2", 0},
		{"AWSManagedRulesKnownBadInputsRuleSet", "Version_1.30", "", 0},
		{"AWSManagedRulesSQLiRuleSet", "Version_2.2", "", 0},
		{"AWSManagedRulesSQLiRuleSet", "Version_1.3", "SQLiExtendedPatterns_HEADER", 0},
		{"AWSManagedRulesAmazonIpReputationList", "Version_1.0", "", 0},
		{"AWSManagedRulesCommonRuleSet", "", "AWSManagedIPDDoSList", 0},
		{"AWSManagedRulesCommonRuleSet", "", "Unknown", 0},
		{"NotInCatalog", "", "", 0},
	} {
		t.Run(tc.group+"/"+tc.version+"/"+tc.override, func(t *testing.T) {
			r := edgeTestRule(1, tc.group)
			m := r["Statement"].(edgeTestMap)["ManagedRuleGroupStatement"].(edgeTestMap)
			if tc.version != "" {
				m["Version"] = tc.version
			}
			if tc.override != "" {
				m["RuleActionOverrides"] = []any{edgeTestMap{"Name": tc.override, "ActionToUse": edgeTestMap{"Count": edgeTestMap{}}}}
			}
			if units, err := validateEdgeWebACL(edgeTestACL(r)); units != tc.want || (err == nil) != (tc.want != 0) {
				t.Fatalf("unexpected catalog result: %d, %v", units, err)
			}
		})
	}
}

func TestEdgeWebACLSchema(t *testing.T) {
	if units, err := validateEdgeWebACL(edgeTestACL()); err != nil || units != 0 {
		t.Fatal("minimal valid ACL", err)
	}
	visibility := edgeTestVisible()
	visibility["SampledRequestsEnabled"] = "false"
	tag := edgeTestMap{"Key": "Owner", "Value": "Platform"}
	const group = "AWSManagedRulesCommonRuleSet"
	for name, value := range map[string]any{
		"Name": "bad name", "Scope": "REGIONAL", "Unsupported": true, "Description": strings.Repeat("x", 257),
		"DefaultAction": edgeTestMap{"Count": edgeTestMap{}}, "VisibilityConfig": visibility, "Rules": nil,
		"Tags": []any{tag, tag}, "DataProtectionConfig": edgeTestMap{"DataProtections": []any{}},
	} {
		t.Run(name, func(t *testing.T) {
			p := edgeTestACL()
			p[name] = value
			requireEdgeRefusal(t, p)
		})
	}
	for _, action := range []any{edgeTestMap{"Allow": nil}, edgeTestMap{"Allow": edgeTestMap{}, "Block": edgeTestMap{}}, edgeTestMap{"Allow": edgeTestMap{"Options": true}}} {
		p := edgeTestACL()
		p["DefaultAction"] = action
		requireEdgeRefusal(t, p)
	}
	for _, name := range []string{"All", "Default_Action", "x y", ""} {
		r := edgeTestRule(1, group)
		r["VisibilityConfig"].(edgeTestMap)["MetricName"] = name
		requireEdgeRefusal(t, edgeTestACL(r))
	}
	for _, bad := range []any{true, nil, "01", "-1", "2147483648", json.Number("1.0"), json.Number("1e2"), 1.2} {
		r := edgeTestRule(1, group)
		r["Priority"] = bad
		requireEdgeRefusal(t, edgeTestACL(r))
	}
	for _, k := range []string{"Name", "Priority"} {
		a, b := edgeTestRule(1, group), edgeTestRule(2, "")
		b[k] = a[k]
		requireEdgeRefusal(t, edgeTestACL(a, b))
	}
	override := edgeTestMap{"Name": "SizeRestrictions_BODY", "ActionToUse": edgeTestMap{"Count": edgeTestMap{}}}
	for _, v := range []edgeTestMap{
		{"VendorName": "Partner"}, {"Version": nil}, {"Version": ""}, {"ScopeDownStatement": edgeTestMap{}},
		{"RuleActionOverrides": []any{override, override}},
		{"RuleActionOverrides": []any{edgeTestMap{"Name": "SizeRestrictions_BODY", "ActionToUse": edgeTestMap{"Block": edgeTestMap{}}}}},
	} {
		r := edgeTestRule(1, group)
		maps.Copy(r["Statement"].(edgeTestMap)["ManagedRuleGroupStatement"].(edgeTestMap), v)
		requireEdgeRefusal(t, edgeTestACL(r))
	}
	r := edgeTestRule(1, group)
	r["Action"] = edgeTestMap{"Block": edgeTestMap{}}
	requireEdgeRefusal(t, edgeTestACL(r))
	delete(r, "OverrideAction")
	requireEdgeRefusal(t, edgeTestACL(r))
}

func TestEdgeWebACLDataProtection(t *testing.T) {
	field := func(kind string, keys ...any) edgeTestMap {
		return edgeTestMap{"Action": "SUBSTITUTION", "Field": edgeTestMap{"FieldType": kind, "FieldKeys": keys}}
	}
	for _, entries := range [][]any{
		{field("SINGLE_HEADER", "bad name")},
		{field("SINGLE_HEADER", "X-A"), field("SINGLE_HEADER", "x-a")},
		{field("SINGLE_QUERY_ARGUMENT", "q", "q")}, {field("SINGLE_QUERY_ARGUMENT", " ")},
		{field("SINGLE_QUERY_ARGUMENT", strings.Repeat("q", 65))}, {field("SINGLE_QUERY_ARGUMENT", true)},
		{field("SINGLE_HEADER")}, {field("SINGLE_COOKIE", "id")}, {field("SINGLE_QUERY_ARGUMENT", make([]any, 101)...)},
		{edgeTestMap{"Action": "HASH", "Field": field("SINGLE_HEADER", "x")["Field"]}},
		make([]any, 27),
	} {
		p := edgeTestACL()
		p["DataProtectionConfig"] = edgeTestMap{"DataProtections": entries}
		requireEdgeRefusal(t, p)
	}
}

func TestEdgeWebACLRateLimits(t *testing.T) {
	header := func(name, transform string) edgeTestMap {
		return edgeTestMap{"Header": edgeTestMap{"Name": name, "TextTransformations": []any{edgeTestMap{"Priority": json.Number("0"), "Type": transform}}}}
	}
	ip := edgeTestMap{"IP": edgeTestMap{}}
	locale := header("Accept-Language", "NONE")
	for _, v := range []edgeTestMap{
		{"Limit": "9"}, {"Limit": "2000000001"}, {"EvaluationWindowSec": "30"}, {"EvaluationWindowSec": false},
		{"CustomKeys": []any{ip, locale}}, {"AggregateKeyType": "FORWARDED_IP"}, {"ScopeDownStatement": edgeTestMap{}},
	} {
		r := edgeTestRule(1, "")
		maps.Copy(r["Statement"].(edgeTestMap)["RateBasedStatement"].(edgeTestMap), v)
		requireEdgeRefusal(t, edgeTestACL(r))
	}
	for _, keys := range [][]any{
		{ip}, {ip, ip}, {locale, header("accept-language", "LOWERCASE")}, {ip, header("x", "UNKNOWN")},
		{ip, header("a b", "NONE")}, {ip, edgeTestMap{"IP": nil}}, {ip, edgeTestMap{"QueryString": edgeTestMap{}}},
		{ip, locale, header("a", "NONE"), header("b", "NONE"), header("c", "NONE"), header("d", "NONE")},
	} {
		r := edgeTestRule(1, "")
		rate := r["Statement"].(edgeTestMap)["RateBasedStatement"].(edgeTestMap)
		rate["AggregateKeyType"], rate["CustomKeys"] = "CUSTOM_KEYS", keys
		requireEdgeRefusal(t, edgeTestACL(r))
	}
	for _, window := range []string{"60", "120", "300", "600"} {
		r := edgeTestRule(1, "")
		rate := r["Statement"].(edgeTestMap)["RateBasedStatement"].(edgeTestMap)
		rate["Limit"], rate["EvaluationWindowSec"] = json.Number("2000000000"), window
		if units, err := validateEdgeWebACL(edgeTestACL(r)); units != 2 || err != nil {
			t.Fatal("valid rate", err)
		}
		rate["AggregateKeyType"], rate["CustomKeys"] = "CUSTOM_KEYS", []any{ip, locale, header("x", "LOWERCASE")}
		if units, err := validateEdgeWebACL(edgeTestACL(r)); units != 92 || err != nil {
			t.Fatal("valid custom keys", err)
		}
		r["Action"] = edgeTestMap{"Allow": edgeTestMap{}}
		requireEdgeRefusal(t, edgeTestACL(r))
	}
	for group, count := range map[string]int{"": 11, "AWSManagedRulesAmazonIpReputationList": 51, "AWSManagedRulesCommonRuleSet": 8} {
		var rules []any
		for i := range count {
			rules = append(rules, edgeTestRule(i, group))
		}
		requireEdgeRefusal(t, edgeTestACL(rules...))
	}
}
