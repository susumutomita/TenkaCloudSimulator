package catalog

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

// xrayRule is a complete custom SamplingRule; a nil override removes a member.
func xrayRule(name string, overrides map[string]any) map[string]any {
	rule := map[string]any{
		"RuleName": name, "ResourceARN": "*", "Priority": 100, "FixedRate": 0.5, "ReservoirSize": 2,
		"ServiceName": "checkout", "ServiceType": "*", "Host": "*", "HTTPMethod": "GET", "URLPath": "/cart/*", "Version": 1,
	}
	for key, value := range overrides {
		if value == nil {
			delete(rule, key)
		} else {
			rule[key] = value
		}
	}
	return rule
}

func xrayRuleARN(region, name string) string {
	return "arn:aws:xray:" + region + ":000000000000:sampling-rule/" + name
}

// xrayRecords returns the SamplingRule of every record keyed by name, and the listed order.
func xrayRecords(t *testing.T, h *harness, region string) (map[string]map[string]any, []string) {
	t.Helper()
	listed := xrayCall(h, region, "/GetSamplingRules", map[string]any{})
	expect(t, listed, 200, "")
	if len(listed.body) != 1 {
		t.Fatalf("GetSamplingRules must return only SamplingRuleRecords: %s", listed.raw)
	}
	records := map[string]map[string]any{}
	order := []string{}
	for _, item := range listed.body["SamplingRuleRecords"].([]any) {
		record := item.(map[string]any)
		name := str(record["SamplingRule"].(map[string]any)["RuleName"])
		records[name] = record
		order = append(order, name)
	}
	return records, order
}

// xrayStoredRows counts the catalog rows of every service and reads the next catalog sequence.
func xrayStoredRows(t *testing.T, h *harness) (rows, next int) {
	t.Helper()
	if err := h.db.QueryRow("SELECT (SELECT count(*) FROM aws_catalog_resources), (SELECT next FROM aws_catalog_sequence WHERE id=1)").Scan(&rows, &next); err != nil {
		t.Fatal(err)
	}
	return rows, next
}

func TestXRayDefaultSamplingRuleAlwaysExistsAndIsBounded(t *testing.T) {
	h := xrayHarness(t)
	// AWS reports the Default rule's CreatedAt as the Unix epoch.
	epoch := json.Number("0")
	for _, region := range []string{"us-east-1", "ap-northeast-1"} {
		records, order := xrayRecords(t, h, region)
		want := map[string]any{
			"SamplingRule": map[string]any{
				"RuleName": "Default", "RuleARN": xrayRuleARN(region, "Default"), "ResourceARN": "*", "Priority": json.Number("10000"),
				"FixedRate": json.Number("0.05"), "ReservoirSize": json.Number("1"), "ServiceName": "*", "ServiceType": "*", "Host": "*",
				"HTTPMethod": "*", "URLPath": "*", "Version": json.Number("1"), "Attributes": map[string]any{},
			},
			"CreatedAt": epoch, "ModifiedAt": epoch,
		}
		if !reflect.DeepEqual(order, []string{"Default"}) || !reflect.DeepEqual(records["Default"], want) {
			t.Fatalf("%s Default rule %v", region, records["Default"])
		}
	}
	// The rule is built in: starting the service and listing it store nothing.
	if rows, next := xrayStoredRows(t, h); rows != 0 || next != 1 {
		t.Fatalf("an unused store must hold no catalog row and an untouched sequence, got %d rows and next %d", rows, next)
	}

	arn := xrayRuleARN("us-east-1", "Default")
	expect(t, xrayCall(h, "us-east-1", "/DeleteSamplingRule", map[string]any{"RuleName": "Default"}), 400, "InvalidRequestException")
	expect(t, xrayCall(h, "us-east-1", "/DeleteSamplingRule", map[string]any{"RuleARN": arn}), 400, "InvalidRequestException")
	expect(t, xrayCall(h, "us-east-1", "/CreateSamplingRule", map[string]any{"SamplingRule": xrayRule("Default", nil)}), 400, "InvalidRequestException")
	update := func(members map[string]any) reply {
		members["RuleName"] = "Default"
		return xrayCall(h, "us-east-1", "/UpdateSamplingRule", map[string]any{"SamplingRuleUpdate": members})
	}
	refused := []map[string]any{
		{"Priority": 5}, {"ResourceARN": "arn:aws:lambda:*"}, {"Host": "example.com"}, {"ServiceName": "a"}, {"ServiceType": "b"}, {"HTTPMethod": "GET"},
		{"URLPath": "/"}, {"Attributes": map[string]any{"k": "v"}}, {"SamplingRateBoost": map[string]any{"MaxRate": 0.5, "CooldownWindowMinutes": 1}},
		{"FixedRate": 0.2, "Priority": 5}, {"FixedRate": 1.5}, {"ReservoirSize": -1}, {},
	}
	for _, members := range refused {
		expect(t, update(members), 400, "InvalidRequestException")
	}
	// A Region addresses only its own Default rule.
	expect(t, xrayCall(h, "us-east-1", "/UpdateSamplingRule", map[string]any{
		"SamplingRuleUpdate": map[string]any{"RuleARN": xrayRuleARN("ap-northeast-1", "Default"), "FixedRate": 0.9}}), 400, "InvalidRequestException")
	if records, _ := xrayRecords(t, h, "us-east-1"); xrayNumber(t, records["Default"]["SamplingRule"].(map[string]any)["FixedRate"]) != 0.05 || records["Default"]["ModifiedAt"] != epoch {
		t.Fatalf("a refused update changed the Default rule: %v", records["Default"])
	}
	if rows, next := xrayStoredRows(t, h); rows != 0 || next != 1 {
		t.Fatalf("refused requests stored %d rows and moved the sequence to %d", rows, next)
	}

	// The first accepted update stores the rule; later updates change that row.
	h.now = h.now.Add(time.Hour)
	for step, rate := range []float64{0.25, 0.75} {
		h.now = h.now.Add(time.Minute)
		changed := update(map[string]any{"FixedRate": rate, "ReservoirSize": 7 + step})
		expect(t, changed, 200, "")
		rule := changed.body["SamplingRuleRecord"].(map[string]any)["SamplingRule"].(map[string]any)
		if xrayNumber(t, rule["FixedRate"]) != rate || xrayNumber(t, rule["ReservoirSize"]) != float64(7+step) || xrayNumber(t, rule["Priority"]) != 10000 || rule["RuleARN"] != arn {
			t.Fatalf("Default update %v", rule)
		}
		records, order := xrayRecords(t, h, "us-east-1")
		if !reflect.DeepEqual(order, []string{"Default"}) || !reflect.DeepEqual(records["Default"], changed.body["SamplingRuleRecord"]) ||
			records["Default"]["CreatedAt"] != epoch || xrayNumber(t, records["Default"]["ModifiedAt"]) != float64(h.now.Unix()) {
			t.Fatalf("stored Default rule %v", records["Default"])
		}
		if rows := opsRows(t, h, "xray"); rows != 1 {
			t.Fatalf("the Default rule must be one stored row after update %d, got %d", step+1, rows)
		}
	}
	// A stored Default rule keeps its bounds.
	for _, members := range refused {
		expect(t, update(members), 400, "InvalidRequestException")
	}
	expect(t, xrayCall(h, "us-east-1", "/DeleteSamplingRule", map[string]any{"RuleName": "Default"}), 400, "InvalidRequestException")
	expect(t, xrayCall(h, "us-east-1", "/CreateSamplingRule", map[string]any{"SamplingRule": xrayRule("Default", nil)}), 400, "InvalidRequestException")
	if records, _ := xrayRecords(t, h, "us-east-1"); xrayNumber(t, records["Default"]["SamplingRule"].(map[string]any)["FixedRate"]) != 0.75 {
		t.Fatalf("a refused request changed the stored Default rule: %v", records["Default"])
	}
	// The Default rule of another Region is a separate record.
	if records, _ := xrayRecords(t, h, "ap-northeast-1"); xrayNumber(t, records["Default"]["SamplingRule"].(map[string]any)["FixedRate"]) != 0.05 || records["Default"]["ModifiedAt"] != epoch {
		t.Fatalf("another Region's Default rule changed: %v", records["Default"])
	}
}

func TestXRaySamplingRuleLifecycleUsesTheOfficialRecordShape(t *testing.T) {
	h := xrayHarness(t)
	created := xrayCall(h, "us-east-1", "/CreateSamplingRule", map[string]any{
		"SamplingRule": xrayRule("orders", map[string]any{
			"Attributes":        map[string]any{"tier": "gold"},
			"SamplingRateBoost": map[string]any{"MaxRate": 0.75, "CooldownWindowMinutes": 10},
		}),
		"Tags": []any{map[string]any{"Key": "team", "Value": "a"}},
	})
	expect(t, created, 200, "")
	arn := xrayRuleARN("us-east-1", "orders")
	at := json.Number(fmt.Sprint(h.now.Unix()))
	want := map[string]any{
		"SamplingRule": map[string]any{
			"RuleName": "orders", "RuleARN": arn, "ResourceARN": "*", "Priority": json.Number("100"), "FixedRate": json.Number("0.5"),
			"ReservoirSize": json.Number("2"), "ServiceName": "checkout", "ServiceType": "*", "Host": "*", "HTTPMethod": "GET", "URLPath": "/cart/*",
			"Version": json.Number("1"), "Attributes": map[string]any{"tier": "gold"},
			// The boost is stored configuration and must come back unchanged.
			"SamplingRateBoost": map[string]any{"MaxRate": json.Number("0.75"), "CooldownWindowMinutes": json.Number("10")},
		},
		"CreatedAt": at, "ModifiedAt": at,
	}
	if len(created.body) != 1 || !reflect.DeepEqual(created.body["SamplingRuleRecord"], want) {
		t.Fatalf("created record %s", created.raw)
	}

	refusedCreates := []map[string]any{
		xrayRule("orders", nil),
		xrayRule("by-arn", map[string]any{"RuleARN": xrayRuleARN("us-east-1", "by-arn")}),
		xrayRule("", map[string]any{"RuleName": nil}),
		xrayRule("v2", map[string]any{"Version": 2}),
		xrayRule("has/slash", nil),
		xrayRule("star*", nil),
		xrayRule("zero", map[string]any{"Priority": 0}),
		xrayRule("high", map[string]any{"Priority": 10000}),
		xrayRule("rate", map[string]any{"FixedRate": 1.01}),
		xrayRule("reservoir", map[string]any{"ReservoirSize": -1}),
		xrayRule("no-host", map[string]any{"Host": nil}),
		xrayRule("boost", map[string]any{"SamplingRateBoost": map[string]any{"MaxRate": 0.5}}),
		xrayRule(strings.Repeat("n", 33), nil),
	}
	for _, rule := range refusedCreates {
		expect(t, xrayCall(h, "us-east-1", "/CreateSamplingRule", map[string]any{"SamplingRule": rule}), 400, "InvalidRequestException")
	}
	expect(t, xrayCall(h, "us-east-1", "/CreateSamplingRule", map[string]any{"SamplingRule": xrayRule("urgent", map[string]any{"Priority": 1})}), 200, "")
	expect(t, xrayCall(h, "us-east-1", "/CreateSamplingRule", map[string]any{"SamplingRule": xrayRule("audit", nil)}), 200, "")
	records, order := xrayRecords(t, h, "us-east-1")
	if want := []string{"urgent", "audit", "orders", "Default"}; !reflect.DeepEqual(order, want) {
		t.Fatalf("rules must be ordered by Priority and then RuleName: %v", order)
	}
	if !reflect.DeepEqual(records["audit"]["SamplingRule"].(map[string]any)["Attributes"], map[string]any{}) || records["audit"]["SamplingRule"].(map[string]any)["SamplingRateBoost"] != nil {
		t.Fatalf("a rule without attributes or boost %v", records["audit"])
	}
	expect(t, xrayCall(h, "us-east-1", "/GetSamplingRules", map[string]any{"NextToken": "page"}), 400, "InvalidRequestException")

	// A rule belongs to its Region.
	if _, order := xrayRecords(t, h, "ap-northeast-1"); !reflect.DeepEqual(order, []string{"Default"}) {
		t.Fatalf("another Region lists %v", order)
	}
	expect(t, xrayCall(h, "ap-northeast-1", "/UpdateSamplingRule", map[string]any{"SamplingRuleUpdate": map[string]any{"RuleARN": arn, "FixedRate": 0.1}}), 400, "InvalidRequestException")
	expect(t, xrayCall(h, "ap-northeast-1", "/DeleteSamplingRule", map[string]any{"RuleName": "orders"}), 400, "InvalidRequestException")
	// A sampling rule is not a group.
	expect(t, xrayCall(h, "us-east-1", "/GetGroup", map[string]any{"GroupARN": arn}), 400, "InvalidRequestException")
	expect(t, xrayCall(h, "us-east-1", "/DeleteGroup", map[string]any{"GroupARN": arn}), 400, "InvalidRequestException")
	if groups := xrayCall(h, "us-east-1", "/Groups", map[string]any{}); len(groups.body["Groups"].([]any)) != 0 {
		t.Fatalf("sampling rules were listed as groups: %s", groups.raw)
	}

	update := func(members map[string]any) reply {
		return xrayCall(h, "us-east-1", "/UpdateSamplingRule", map[string]any{"SamplingRuleUpdate": members})
	}
	refusedUpdates := []map[string]any{
		{"FixedRate": 0.1},
		{"RuleName": "orders", "RuleARN": arn, "FixedRate": 0.1},
		{"RuleName": "missing", "FixedRate": 0.1},
		{"RuleARN": xrayRuleARN("us-east-1", "missing"), "FixedRate": 0.1},
		{"RuleName": "orders"},
		{"RuleName": "orders", "Priority": 0},
		{"RuleName": "orders", "Priority": 10000},
		{"RuleName": "orders", "FixedRate": -0.1},
		{"RuleName": "orders", "FixedRate": 1.1},
		{"RuleName": "orders", "ReservoirSize": -1},
		{"RuleName": "orders", "URLPath": strings.Repeat("/", 129)},
		{"RuleName": "orders", "Version": 1},
	}
	for _, members := range refusedUpdates {
		expect(t, update(members), 400, "InvalidRequestException")
	}
	if records, _ := xrayRecords(t, h, "us-east-1"); !reflect.DeepEqual(records["orders"], want) {
		t.Fatalf("a refused update changed the rule: %v", records["orders"])
	}

	h.now = h.now.Add(time.Minute)
	changed := update(map[string]any{"RuleARN": arn, "Priority": 9999, "FixedRate": 1, "ReservoirSize": 0, "Host": "shop.example", "Attributes": map[string]any{"env": "dev"}})
	expect(t, changed, 200, "")
	rule := changed.body["SamplingRuleRecord"].(map[string]any)["SamplingRule"].(map[string]any)
	if xrayNumber(t, rule["Priority"]) != 9999 || xrayNumber(t, rule["FixedRate"]) != 1 || xrayNumber(t, rule["ReservoirSize"]) != 0 || rule["Host"] != "shop.example" ||
		!reflect.DeepEqual(rule["Attributes"], map[string]any{"env": "dev"}) || rule["ServiceName"] != "checkout" || rule["RuleARN"] != arn || rule["SamplingRateBoost"] == nil {
		t.Fatalf("updated rule %v", rule)
	}
	record := changed.body["SamplingRuleRecord"].(map[string]any)
	if record["CreatedAt"] != at || xrayNumber(t, record["ModifiedAt"]) != float64(h.now.Unix()) {
		t.Fatalf("update times %v", record)
	}
	expect(t, update(map[string]any{"RuleName": "orders", "ServiceType": "AWS::Lambda::Function"}), 200, "")
	records, order = xrayRecords(t, h, "us-east-1")
	if records["orders"]["SamplingRule"].(map[string]any)["ServiceType"] != "AWS::Lambda::Function" || !reflect.DeepEqual(order, []string{"urgent", "audit", "orders", "Default"}) {
		t.Fatalf("after update %v %v", order, records["orders"])
	}

	expect(t, xrayCall(h, "us-east-1", "/DeleteSamplingRule", map[string]any{}), 400, "InvalidRequestException")
	expect(t, xrayCall(h, "us-east-1", "/DeleteSamplingRule", map[string]any{"RuleName": "orders", "RuleARN": arn}), 400, "InvalidRequestException")
	deleted := xrayCall(h, "us-east-1", "/DeleteSamplingRule", map[string]any{"RuleARN": arn})
	expect(t, deleted, 200, "")
	if !reflect.DeepEqual(deleted.body["SamplingRuleRecord"], records["orders"]) {
		t.Fatalf("delete must return the deleted record: %s", deleted.raw)
	}
	expect(t, xrayCall(h, "us-east-1", "/DeleteSamplingRule", map[string]any{"RuleARN": arn}), 400, "InvalidRequestException")
	expect(t, xrayCall(h, "us-east-1", "/DeleteSamplingRule", map[string]any{"RuleName": "audit"}), 200, "")
	if _, order := xrayRecords(t, h, "us-east-1"); !reflect.DeepEqual(order, []string{"urgent", "Default"}) {
		t.Fatalf("after deletes %v", order)
	}
}

func TestXRaySamplingRuleLimitIsTwentyFiveCustomRulesPerRegion(t *testing.T) {
	h := xrayHarness(t)
	for i := 0; i < xrayMaxCustomRules; i++ {
		expect(t, xrayCall(h, "us-east-1", "/CreateSamplingRule", map[string]any{"SamplingRule": xrayRule(fmt.Sprintf("rule-%02d", i), nil)}), 200, "")
	}
	over := xrayCall(h, "us-east-1", "/CreateSamplingRule", map[string]any{"SamplingRule": xrayRule("one-too-many", nil)})
	expect(t, over, 400, "RuleLimitExceededException")
	// A name that is already taken is a duplicate, not a limit failure.
	expect(t, xrayCall(h, "us-east-1", "/CreateSamplingRule", map[string]any{"SamplingRule": xrayRule("rule-00", nil)}), 400, "InvalidRequestException")
	if _, order := xrayRecords(t, h, "us-east-1"); len(order) != xrayMaxCustomRules+1 {
		t.Fatalf("stored %d rules", len(order))
	}
	// The limit counts custom rules of one Region, and a deletion frees a slot.
	expect(t, xrayCall(h, "ap-northeast-1", "/CreateSamplingRule", map[string]any{"SamplingRule": xrayRule("one-too-many", nil)}), 200, "")
	expect(t, xrayCall(h, "us-east-1", "/DeleteSamplingRule", map[string]any{"RuleName": "rule-00"}), 200, "")
	expect(t, xrayCall(h, "us-east-1", "/CreateSamplingRule", map[string]any{"SamplingRule": xrayRule("one-too-many", nil)}), 200, "")
}

func TestXRaySamplingRulesUseTheSharedTagOperations(t *testing.T) {
	h := xrayHarness(t)
	expect(t, xrayCall(h, "us-east-1", "/CreateSamplingRule", map[string]any{
		"SamplingRule": xrayRule("orders", nil), "Tags": []any{map[string]any{"Key": "team", "Value": "a"}},
	}), 200, "")
	tags := func(arn string) any {
		listed := xrayCall(h, "us-east-1", "/ListTagsForResource", map[string]any{"ResourceARN": arn})
		expect(t, listed, 200, "")
		return listed.body["Tags"]
	}
	arn := xrayRuleARN("us-east-1", "orders")
	if got := tags(arn); !reflect.DeepEqual(got, []any{map[string]any{"Key": "team", "Value": "a"}}) {
		t.Fatalf("tags from create %v", got)
	}
	expect(t, xrayCall(h, "us-east-1", "/TagResource", map[string]any{"ResourceARN": arn, "Tags": []any{map[string]any{"Key": "env", "Value": "dev"}}}), 200, "")
	expect(t, xrayCall(h, "us-east-1", "/UntagResource", map[string]any{"ResourceARN": arn, "TagKeys": []any{"team"}}), 200, "")
	if got := tags(arn); !reflect.DeepEqual(got, []any{map[string]any{"Key": "env", "Value": "dev"}}) {
		t.Fatalf("tags after change %v", got)
	}
	// Tagging does not rewrite the rule.
	if records, _ := xrayRecords(t, h, "us-east-1"); records["orders"]["SamplingRule"].(map[string]any)["ServiceName"] != "checkout" {
		t.Fatalf("rule after tagging %v", records["orders"])
	}
	// The built-in Default rule refuses tags, whether or not an update has stored it.
	defaultARN := xrayRuleARN("us-east-1", "Default")
	for _, stored := range []bool{false, true} {
		if stored {
			expect(t, xrayCall(h, "us-east-1", "/UpdateSamplingRule", map[string]any{"SamplingRuleUpdate": map[string]any{"RuleName": "Default", "FixedRate": 0.5}}), 200, "")
		}
		calls := len(h.policy.calls)
		expect(t, xrayCall(h, "us-east-1", "/TagResource", map[string]any{"ResourceARN": defaultARN, "Tags": []any{map[string]any{"Key": "owner", "Value": "ops"}}}), 400, "InvalidRequestException")
		expect(t, xrayCall(h, "us-east-1", "/UntagResource", map[string]any{"ResourceARN": defaultARN, "TagKeys": []any{"owner"}}), 400, "InvalidRequestException")
		expect(t, xrayCall(h, "us-east-1", "/ListTagsForResource", map[string]any{"ResourceARN": defaultARN}), 400, "InvalidRequestException")
		if len(h.policy.calls) != calls {
			t.Fatalf("the refusal depends on the ARN alone and must not consult the policy: %v", h.policy.calls[calls:])
		}
	}
	var defaultTags string
	if err := h.db.QueryRow("SELECT tags FROM aws_catalog_resources WHERE service='xray' AND arn=?", defaultARN).Scan(&defaultTags); err != nil || defaultTags != "{}" {
		t.Fatalf("the stored Default rule must hold no tags, got %q (%v)", defaultTags, err)
	}
	expect(t, xrayCall(h, "us-east-1", "/ListTagsForResource", map[string]any{"ResourceARN": xrayRuleARN("us-east-1", "missing")}), 404, "ResourceNotFoundException")
	expect(t, xrayCall(h, "ap-northeast-1", "/ListTagsForResource", map[string]any{"ResourceARN": arn}), 404, "ResourceNotFoundException")

	many := []any{}
	for i := 0; i <= maxTagsPerResource; i++ {
		many = append(many, map[string]any{"Key": fmt.Sprintf("k%02d", i), "Value": "v"})
	}
	expect(t, xrayCall(h, "us-east-1", "/TagResource", map[string]any{"ResourceARN": arn, "Tags": many}), 400, "TooManyTagsException")
	expect(t, xrayCall(h, "us-east-1", "/CreateSamplingRule", map[string]any{"SamplingRule": xrayRule("crowded", nil), "Tags": many}), 400, "InvalidRequestException")
	if _, order := xrayRecords(t, h, "us-east-1"); !reflect.DeepEqual(order, []string{"orders", "Default"}) {
		t.Fatalf("a refused create stored a rule: %v", order)
	}
	// Deleting the rule removes its tags with it.
	expect(t, xrayCall(h, "us-east-1", "/DeleteSamplingRule", map[string]any{"RuleName": "orders"}), 200, "")
	expect(t, xrayCall(h, "us-east-1", "/ListTagsForResource", map[string]any{"ResourceARN": arn}), 404, "ResourceNotFoundException")
}

func TestXRaySamplingRuleOperationsAuthorizeTheRuleARN(t *testing.T) {
	h := xrayHarness(t)
	arn, blocked := xrayRuleARN("us-east-1", "orders"), xrayRuleARN("us-east-1", "blocked")
	expect(t, xrayCall(h, "us-east-1", "/CreateSamplingRule", map[string]any{"SamplingRule": xrayRule("orders", nil)}), 200, "")

	h.policy.deny["xray:CreateSamplingRule "+blocked] = true
	denied := xrayCall(h, "us-east-1", "/CreateSamplingRule", map[string]any{"SamplingRule": xrayRule("blocked", nil)})
	expect(t, denied, 403, "AccessDeniedException")
	if denied.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" {
		t.Fatalf("decision %v", denied.header)
	}
	// Authorization precedes the rule checks, so a denied caller is not told the request is invalid.
	expect(t, xrayCall(h, "us-east-1", "/CreateSamplingRule", map[string]any{"SamplingRule": xrayRule("blocked", map[string]any{"Version": 2})}), 403, "AccessDeniedException")
	expect(t, xrayCall(h, "us-east-1", "/CreateSamplingRule", map[string]any{"SamplingRule": xrayRule("allowed", nil)}), 200, "")
	h.policy.deny["xray:CreateSamplingRule "+xrayRuleARN("us-east-1", "*")] = true
	expect(t, xrayCall(h, "us-east-1", "/CreateSamplingRule", map[string]any{"SamplingRule": xrayRule("", map[string]any{"RuleName": nil})}), 403, "AccessDeniedException")

	// A denied caller cannot tell an existing rule from a missing one.
	for _, action := range []string{"UpdateSamplingRule", "DeleteSamplingRule"} {
		h.policy.deny["xray:"+action] = true
		replies := []reply{}
		for _, target := range []string{arn, xrayRuleARN("us-east-1", "missing")} {
			input := map[string]any{"RuleARN": target}
			if action == "UpdateSamplingRule" {
				input = map[string]any{"SamplingRuleUpdate": map[string]any{"RuleARN": target, "FixedRate": 0.1}}
			}
			r := xrayCall(h, "us-east-1", "/"+action, input)
			expect(t, r, 403, "AccessDeniedException")
			replies = append(replies, r)
		}
		if replies[0].raw != replies[1].raw {
			t.Fatalf("%s told an existing rule from a missing one: %s / %s", action, replies[0].raw, replies[1].raw)
		}
	}
	h.policy.deny["xray:GetSamplingRules"] = true
	expect(t, xrayCall(h, "us-east-1", "/GetSamplingRules", map[string]any{}), 403, "AccessDeniedException")
	h.policy.deny["xray:TagResource "+arn] = true
	expect(t, xrayCall(h, "us-east-1", "/TagResource", map[string]any{"ResourceARN": arn, "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}), 403, "AccessDeniedException")

	h.policy.deny = map[string]bool{}
	if records, order := xrayRecords(t, h, "us-east-1"); !reflect.DeepEqual(order, []string{"allowed", "orders", "Default"}) || xrayNumber(t, records["orders"]["SamplingRule"].(map[string]any)["FixedRate"]) != 0.5 {
		t.Fatalf("denied calls changed state: %v %v", order, records["orders"])
	}
	if listed := xrayCall(h, "us-east-1", "/ListTagsForResource", map[string]any{"ResourceARN": arn}); len(listed.body["Tags"].([]any)) != 0 {
		t.Fatalf("a denied tag was stored: %s", listed.raw)
	}

	h.policy.calls = nil
	expect(t, xrayCall(h, "us-east-1", "/UpdateSamplingRule", map[string]any{"SamplingRuleUpdate": map[string]any{"RuleName": "orders", "FixedRate": 0.1}}), 200, "")
	expect(t, xrayCall(h, "us-east-1", "/DeleteSamplingRule", map[string]any{"RuleARN": arn}), 200, "")
	expect(t, xrayCall(h, "us-east-1", "/GetSamplingRules", map[string]any{}), 200, "")
	want := []string{"simulator-admin xray:UpdateSamplingRule " + arn, "simulator-admin xray:DeleteSamplingRule " + arn, "simulator-admin xray:GetSamplingRules *"}
	if !reflect.DeepEqual(h.policy.calls, want) {
		t.Fatalf("authorization calls %v", h.policy.calls)
	}
}

func TestXRaySamplingRuleOperationsRefuseTheARNOfAnotherKind(t *testing.T) {
	h := xrayHarness(t)
	created := xrayCall(h, "us-east-1", "/CreateGroup", map[string]any{"GroupName": "errors", "FilterExpression": "fault = true"})
	expect(t, created, 200, "")
	groupARN := str(created.body["Group"].(map[string]any)["GroupARN"])
	read := func() string {
		got := xrayCall(h, "us-east-1", "/GetGroup", map[string]any{"GroupARN": groupARN})
		expect(t, got, 200, "")
		return got.raw
	}
	before := read()
	rows, next := xrayStoredRows(t, h)
	expect(t, xrayCall(h, "us-east-1", "/UpdateSamplingRule", map[string]any{"SamplingRuleUpdate": map[string]any{"RuleARN": groupARN, "FixedRate": 0.5}}), 400, "InvalidRequestException")
	expect(t, xrayCall(h, "us-east-1", "/DeleteSamplingRule", map[string]any{"RuleARN": groupARN}), 400, "InvalidRequestException")
	if got := read(); got != before {
		t.Fatalf("a group changed through a sampling rule operation:\n%s\n%s", before, got)
	}
	if r, n := xrayStoredRows(t, h); r != rows || n != next {
		t.Fatalf("rows %d,%d became %d,%d", rows, next, r, n)
	}
}
